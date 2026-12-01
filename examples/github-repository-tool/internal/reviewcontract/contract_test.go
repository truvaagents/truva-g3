package reviewcontract

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testCandidate() Candidate {
	text := "# Español\n\n**texto** <a>\\n\t[1, 2, ]\n"
	return Candidate{ProfileID: "course", ProfileVersion: strings.Repeat("a", 64), SourceSHA: strings.Repeat("b", 40),
		ReviewGoal: "Translate the complete source into Spanish", Title: "Add Spanish course", Body: "Complete course translation", CommitMessage: "docs: add Spanish course",
		Files: []File{{Path: "es/README.md", SourcePath: "README.md", ExpectedBlobSHA: json.RawMessage("null"), ContentText: &text}}}
}

func testKeys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// This fixture was signed by the original v1 publisher's reviewer. A sign/verify
// round trip using only this package would miss a change to the wire format.
func TestExistingReviewerApproval(t *testing.T) {
	key, err := ParsePublicKey("O2onvM62pC1io6jQKm8Nc2UyFXcd4kOmOsBIoYtZ2ik=")
	if err != nil {
		t.Fatal(err)
	}
	approval := Approval{
		Version:           "repository-content-review/v1",
		ReviewerID:        "reviewer",
		ReviewerRequestID: "orch-review",
		CandidateSHA256:   "369c7ae29daffbfc1d71f6dfd7dc3f1db77fb6582fb03fb7ecf5911ca0b1c8cf",
		Decision:          "approved",
		IssuedAt:          "2026-09-21T14:13:20Z",
		Signature:         "CAdhzmt6lP1sKTTsLBbcajr79V7kU4/zmV66tmglKesN0B0uHE+3O4Q2v3U4dMn2XBudP4ZNqiasDF98y7wpDA==",
	}
	if err := Verify(testCandidate(), approval, "reviewer", key); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalExactContent(t *testing.T) {
	pub, priv := testKeys(t)
	candidate := testCandidate()
	approval, err := Sign(candidate, "reviewer", "orch-review", priv, time.Unix(1_790_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err = Verify(candidate, approval, "reviewer", pub); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Candidate){
		"text":         func(c *Candidate) { text := *c.Files[0].ContentText + " "; c.Files[0].ContentText = &text },
		"goal":         func(c *Candidate) { c.ReviewGoal += " abridged" },
		"title":        func(c *Candidate) { c.Title += " approved" },
		"body":         func(c *Candidate) { c.Body += " extra claim" },
		"commit":       func(c *Candidate) { c.CommitMessage += "!" },
		"source":       func(c *Candidate) { c.SourceSHA = strings.Repeat("c", 40) },
		"policy":       func(c *Candidate) { c.ProfileVersion = strings.Repeat("d", 64) },
		"profile":      func(c *Candidate) { c.ProfileID = "other" },
		"source path":  func(c *Candidate) { c.Files[0].SourcePath = "other.md" },
		"target path":  func(c *Candidate) { c.Files[0].Path = "es/other.md" },
		"mode":         func(c *Candidate) { c.Files[0].Mode = "100755" },
		"precondition": func(c *Candidate) { c.Files[0].ExpectedBlobSHA = json.RawMessage(`"` + strings.Repeat("e", 40) + `"`) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := candidate
			changed.Files = append([]File(nil), candidate.Files...)
			mutate(&changed)
			if Verify(changed, approval, "reviewer", pub) == nil {
				t.Fatal("changed candidate accepted")
			}
		})
	}
	otherPub, _ := testKeys(t)
	if Verify(candidate, approval, "reviewer", otherPub) == nil || Verify(candidate, approval, "other", pub) == nil {
		t.Fatal("incorrect trust accepted")
	}
	for _, field := range []string{"signature", "request", "decision", "issued", "version"} {
		changed := approval
		switch field {
		case "signature":
			changed.Signature = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
		case "request":
			changed.ReviewerRequestID = "other-request"
		case "decision":
			changed.Decision = "changes_requested"
		case "issued":
			changed.IssuedAt = "yesterday"
		case "version":
			changed.Version = "v2"
		}
		if Verify(candidate, changed, "reviewer", pub) == nil {
			t.Fatalf("changed approval %s accepted", field)
		}
	}
}

func TestCandidateCanonicalizationDoesNotMutate(t *testing.T) {
	candidate := testCandidate()
	other := candidate.Files[0]
	other.Path = "es/A.md"
	other.ExpectedBlobSHA = json.RawMessage("  null \n")
	candidate.Files = append(candidate.Files, other)
	before, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	one, err := CandidateHash(candidate)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(candidate)
	if !bytes.Equal(before, after) || string(candidate.Files[1].ExpectedBlobSHA) != "  null \n" {
		t.Fatal("caller data mutated")
	}
	candidate.Files[0], candidate.Files[1] = candidate.Files[1], candidate.Files[0]
	two, err := CandidateHash(candidate)
	if err != nil || one != two {
		t.Fatal("file order affected content identity", err)
	}
}

func TestCandidateInvalid(t *testing.T) {
	for name, mutate := range map[string]func(*Candidate){
		"empty":                func(c *Candidate) { c.Files = nil },
		"duplicate":            func(c *Candidate) { c.Files = append(c.Files, c.Files[0]) },
		"missing precondition": func(c *Candidate) { c.Files[0].ExpectedBlobSHA = nil },
		"missing text":         func(c *Candidate) { c.Files[0].ContentText = nil },
		"missing source":       func(c *Candidate) { c.Files[0].SourcePath = "" },
		"traversal":            func(c *Candidate) { c.Files[0].SourcePath = "../secret.md" },
		"invalid utf8":         func(c *Candidate) { text := string([]byte{255}); c.Files[0].ContentText = &text },
		"invalid sha":          func(c *Candidate) { c.SourceSHA = "branch-name" },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := testCandidate()
			mutate(&candidate)
			if _, err := CandidateHash(candidate); err == nil {
				t.Fatal("invalid candidate accepted")
			}
		})
	}
}

func TestKeyParsing(t *testing.T) {
	pub, _ := testKeys(t)
	if parsed, err := ParsePublicKey(base64.StdEncoding.EncodeToString(pub)); err != nil || !bytes.Equal(parsed, pub) {
		t.Fatal(err)
	}
	if _, err := ParsePublicKey("invalid"); err == nil {
		t.Fatal("invalid public key accepted")
	}
	if _, err := Sign(testCandidate(), "reviewer", "request", nil, time.Now()); err == nil {
		t.Fatal("invalid private key accepted")
	}
}

func FuzzCandidateStringFidelity(f *testing.F) {
	for _, value := range []string{"", "**bold**", "a<b", "[1, 2, ]", "español\n\t", "\\u1234", "```json\n{}\n```"} {
		f.Add(value)
	}
	f.Fuzz(func(t *testing.T, value string) {
		candidate := testCandidate()
		candidate.Files[0].ContentText = &value
		before := *candidate.Files[0].ContentText
		_, _ = CandidateHash(candidate)
		if *candidate.Files[0].ContentText != before {
			t.Fatal("candidate string mutated")
		}
	})
}
