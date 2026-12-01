// Package reviewcontract verifies exact-content approvals for draft PR publication.
package reviewcontract

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const approvalVersion = "repository-content-review/v1"

// File contains the full proposed text, its target precondition, and the source
// path against which it is reviewed at Candidate.SourceSHA. Null is an explicit
// new-target precondition, distinct from an omitted expected_blob_sha.
type File struct {
	Path            string          `json:"path"`
	SourcePath      string          `json:"source_path,omitempty"`
	ExpectedBlobSHA json.RawMessage `json:"expected_blob_sha"`
	ContentText     *string         `json:"content_text"`
	Mode            string          `json:"mode,omitempty"`
}

// Candidate includes every user-visible publication field; a publication key is
// a separate intent identity, not part of the review's content identity.
type Candidate struct {
	ProfileID      string `json:"profile_id"`
	ProfileVersion string `json:"profile_version"`
	SourceSHA      string `json:"source_commit_sha"`
	ReviewGoal     string `json:"review_goal"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	CommitMessage  string `json:"commit_message"`
	Files          []File `json:"files"`
}

// Approval attests an approved result from one reviewer execution. It is
// immutable, not a general write token. The tool separately validates current
// repository policy, base revision, scope, idempotency and file preconditions.
type Approval struct {
	Version           string `json:"version"`
	ReviewerID        string `json:"reviewer_id"`
	ReviewerRequestID string `json:"reviewer_request_id"`
	CandidateSHA256   string `json:"candidate_sha256"`
	Decision          string `json:"decision"`
	IssuedAt          string `json:"issued_at"`
	Signature         string `json:"signature"`
}

// CandidateHash canonicalizes protocol structure only. File strings are not
// trimmed, repaired, translated, newline-normalized, or Markdown-normalized.
// HTTP hosts own capacity limits before calling this bounded-in-memory helper.
func CandidateHash(candidate Candidate) (string, error) {
	for _, field := range []struct{ name, value string }{
		{"profile_id", candidate.ProfileID}, {"review_goal", candidate.ReviewGoal},
		{"title", candidate.Title}, {"body", candidate.Body}, {"commit_message", candidate.CommitMessage},
	} {
		if strings.TrimSpace(field.value) == "" || !utf8.ValidString(field.value) || strings.ContainsRune(field.value, 0) {
			return "", fmt.Errorf("%s must be nonempty valid UTF-8 text", field.name)
		}
	}
	if !validHex(candidate.ProfileVersion, sha256.Size) || !validHex(candidate.SourceSHA, 20) {
		return "", fmt.Errorf("profile_version and source_commit_sha must be full lowercase hashes")
	}
	if len(candidate.Files) == 0 {
		return "", fmt.Errorf("candidate files must be nonempty")
	}
	candidate.Files = append([]File(nil), candidate.Files...)
	seen := make(map[string]bool, len(candidate.Files))
	for i, file := range candidate.Files {
		if !validPath(file.Path) || !validPath(file.SourcePath) {
			return "", fmt.Errorf("each reviewed file needs relative canonical path and source_path")
		}
		if file.Mode != "" && file.Mode != "100644" && file.Mode != "100755" {
			return "", fmt.Errorf("candidate mode must identify a regular Git file")
		}
		if seen[file.Path] {
			return "", fmt.Errorf("duplicate candidate target path")
		}
		seen[file.Path] = true
		if file.ContentText == nil || !utf8.ValidString(*file.ContentText) || strings.ContainsRune(*file.ContentText, 0) {
			return "", fmt.Errorf("candidate content_text must be valid UTF-8 text, including an explicitly empty string")
		}
		raw := bytes.TrimSpace(file.ExpectedBlobSHA)
		if bytes.Equal(raw, []byte("null")) {
			candidate.Files[i].ExpectedBlobSHA = json.RawMessage("null")
			continue
		}
		var sha string
		if err := json.Unmarshal(raw, &sha); err != nil || !validHex(sha, 20) {
			return "", fmt.Errorf("expected_blob_sha must be present as null or a full lowercase Git blob SHA")
		}
		candidate.Files[i].ExpectedBlobSHA, _ = json.Marshal(sha)
	}
	sort.Slice(candidate.Files, func(i, j int) bool { return candidate.Files[i].Path < candidate.Files[j].Path })
	data, err := json.Marshal(struct {
		Version   string    `json:"version"`
		Candidate Candidate `json:"candidate"`
	}{approvalVersion, candidate})
	if err != nil {
		return "", fmt.Errorf("encode review candidate: %w", err)
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func validPath(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.HasPrefix(value, "../") &&
		!path.IsAbs(value) && path.Clean(value) == value && !strings.ContainsAny(value, "\\\x00\r\n") && utf8.ValidString(value)
}

func validHex(value string, size int) bool {
	if len(value) != size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// Sign is called only after the review host has validated an approved model
// result and its positive evidence against a successful framework execution.
func Sign(candidate Candidate, reviewerID, requestID string, privateKey ed25519.PrivateKey, now time.Time) (Approval, error) {
	var approval Approval
	if len(privateKey) != ed25519.PrivateKeySize {
		return approval, fmt.Errorf("review signing private key has invalid length")
	}
	digest, err := CandidateHash(candidate)
	if err != nil {
		return approval, err
	}
	approval = Approval{Version: approvalVersion, ReviewerID: reviewerID, ReviewerRequestID: requestID,
		CandidateSHA256: digest, Decision: "approved", IssuedAt: now.UTC().Format(time.RFC3339Nano)}
	if err := validateApproval(approval); err != nil {
		return Approval{}, err
	}
	payload, err := approvalPayload(approval)
	if err != nil {
		return Approval{}, err
	}
	approval.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(privateKey, payload))
	return approval, nil
}

// Verify rejects an approval for any other candidate, reviewer or decision.
// Approval freshness follows the immutable source/policy contract, not a TTL.
func Verify(candidate Candidate, approval Approval, reviewerID string, publicKey ed25519.PublicKey) error {
	if len(publicKey) != ed25519.PublicKeySize || reviewerID == "" || approval.ReviewerID != reviewerID {
		return fmt.Errorf("approval reviewer does not match configured trust")
	}
	if err := validateApproval(approval); err != nil {
		return err
	}
	digest, err := CandidateHash(candidate)
	if err != nil {
		return err
	}
	if digest != approval.CandidateSHA256 {
		return fmt.Errorf("approval does not match the exact candidate")
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(approval.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return fmt.Errorf("approval signature is invalid")
	}
	payload, err := approvalPayload(approval)
	if err != nil {
		return err
	}
	if !ed25519.Verify(publicKey, payload, signature) {
		return fmt.Errorf("approval signature did not verify")
	}
	return nil
}

func validateApproval(approval Approval) error {
	if approval.Version != approvalVersion || approval.Decision != "approved" || !validHex(approval.CandidateSHA256, sha256.Size) {
		return fmt.Errorf("approval version, decision or candidate hash is invalid")
	}
	for _, value := range []string{approval.ReviewerID, approval.ReviewerRequestID} {
		if strings.TrimSpace(value) == "" || len(value) > 256 || !utf8.ValidString(value) || strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("approval execution identity is invalid")
		}
	}
	if _, err := time.Parse(time.RFC3339Nano, approval.IssuedAt); err != nil {
		return fmt.Errorf("approval issue timestamp is invalid")
	}
	return nil
}

func approvalPayload(approval Approval) ([]byte, error) {
	// Exclude the signature rather than sign a recursively changing value.
	approval.Signature = ""
	data, err := json.Marshal(approval)
	if err != nil {
		return nil, fmt.Errorf("encode review approval: %w", err)
	}
	return data, nil
}

func ParsePublicKey(value string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(value))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("review public key must be base64-encoded Ed25519 public key bytes")
	}
	return ed25519.PublicKey(key), nil
}
