package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRepositoryQuestionsTrackTheirActualFileAndRequireEvidence(t *testing.T) {
	input := reviewRequest{HeadSHA: "head", repositoryInventory: map[string]string{"a.go": "a", "mvnw": "b"}}
	questions, gaps := repositoryQuestions(input, []json.RawMessage{json.RawMessage(`{"kind":"missing_evidence","path":"mvnw","question":"Does the wrapper verify the downloaded artifact?"}`)})
	if len(questions) != 1 || len(gaps) != 0 {
		t.Fatalf("lost question: %+v %v", questions, gaps)
	}
	scan := repositoryScan{ID: "scan", Scope: "source", InventoryDone: true, Files: []scanFile{{Path: "a.go", Disposition: "pending"}, {Path: "mvnw", Disposition: "pending"}}, Findings: []finding{}, Manifests: []scanManifest{}}
	if err := acceptSourceGroup(&scan, input, reviewResult{questions: questions}, []int{0}); err != nil {
		t.Fatal(err)
	}
	if scan.Files[0].Disposition != "reviewed" || scan.Files[1].Disposition != "pending" || len(scan.Gaps) != 0 {
		t.Fatalf("unrelated file marked partial: %+v", scan)
	}
	input.questions = scan.Questions
	resolution := questionResolution{ID: questions[0].ID, Answer: "The hash is checked before execution.", Path: "mvnw", Line: 1, Quote: "verify checksum"}
	if got := verifiedResolutions(input, []questionResolution{resolution}, nil); len(got) != 0 {
		t.Fatal("unverified answer closed question")
	}
	windows := []window{{Path: "mvnw", BlobSHA: "b", Revision: "head", Start: 1, End: 1, Total: 1, Text: "verify checksum"}}
	resolved := verifiedResolutions(input, []questionResolution{resolution}, windows)
	if err := acceptSourceGroup(&scan, input, reviewResult{RequestID: "second", resolutions: resolved, evidence: evidenceReferences(windows, "second")}, []int{1}); err != nil {
		t.Fatal(err)
	}
	if scan.Questions[0].Status != "resolved" || scan.report().Coverage != "complete" || len(scan.Evidence) != 1 {
		t.Fatalf("question remains open: %+v", scan.report())
	}
}

func TestNewQuestionGetsHostIDEvenWhenModelInventsOne(t *testing.T) {
	const path = "app.go"
	input := reviewRequest{repositoryInventory: map[string]string{path: "blob"},
		questions: []reviewQuestion{{ID: "other", Path: "different.go", Status: "pending"}}}
	limitation := json.RawMessage(`{"kind":"missing_evidence","path":"app.go","id":"other","question":"Who can access this API?"}`)
	got, gaps := repositoryQuestions(input, []json.RawMessage{limitation})
	if len(gaps) != 0 || len(got) != 1 || got[0].ID == "other" || len(got[0].ID) != 32 || got[0].Status != "pending" {
		t.Fatalf("new question lost or bound to an unrelated ID: %+v, %v", got, gaps)
	}
	again, _ := repositoryQuestions(input, []json.RawMessage{json.RawMessage(`{"kind":"missing_evidence","path":"app.go","question":"Who can access this API?"}`)})
	if len(again) != 1 || again[0] != got[0] {
		t.Fatalf("ID depends on model spelling: %+v, %+v", got, again)
	}
	input.questions = []reviewQuestion{{ID: "other", Path: path, Question: "Which clients can call it?", Status: "resolved"}}
	again, gaps = repositoryQuestions(input, []json.RawMessage{limitation})
	if len(again) != 0 || len(gaps) != 0 {
		t.Fatalf("restatement reopened a resolved question: %+v, %v", again, gaps)
	}
}

func TestBlockedQuestionsAndNoProgressStopContinuation(t *testing.T) {
	scan := repositoryScan{ID: "scan", Scope: "source", InventoryDone: true, Files: []scanFile{{Path: "a.go", Disposition: "pending"}}, Questions: []reviewQuestion{{ID: "q", Path: "a.go", Question: "Is the deployment protected?", Status: "pending"}}}
	for range 2 {
		_ = acceptSourceGroup(&scan, reviewRequest{}, reviewResult{}, []int{0})
	}
	if scan.Questions[0].Status != "blocked" || scan.report().ResumeID != "" || scan.report().Status != "blocked" {
		t.Fatalf("blocked question still resumable: %+v", scan.report())
	}
	limitations := []json.RawMessage{json.RawMessage(`{"kind":"missing_evidence","id":"q","path":"a.go","question":"Is the deployment protected?","blocked":true}`)}
	questions, gaps := repositoryQuestions(reviewRequest{questions: scan.Questions}, limitations)
	if len(questions) != 0 || len(gaps) != 0 || len(scan.report().Gaps) != 1 {
		t.Fatalf("retained blocker reported as a second gap: %v %v", questions, gaps)
	}
	scan.Files[0].Disposition = "pending"
	for range 3 {
		scan.finishPass(scan.progressDigest())
	}
	if scan.ReportRevision != 3 || scan.report().ResumeID != "" || scan.report().Status != "blocked" {
		t.Fatal("stalled scan is unbounded")
	}
}

func TestWrapperAndConfigurationEligibility(t *testing.T) {
	for _, p := range []string{"mvnw", "mvnw.cmd", "gradlew", "gradlew.bat", ".gitignore", ".dockerignore"} {
		if scanKind(p) != "source" {
			t.Errorf("missed %s", p)
		}
	}
	if scanKind("maven-wrapper.jar") != "other" {
		t.Fatal("binary was treated as source")
	}
}

func TestSeverityRequiresASeparateImpactRationale(t *testing.T) {
	f := finding{Path: "a.go", Line: 1, Side: "RIGHT", Severity: "warning", SecuritySeverity: "high", Claim: "Missing control", Evidence: "unsafe()", Suggestion: "Check authorization"}
	input := reviewRequest{HeadSHA: "head"}
	windows := []window{{Path: "a.go", Revision: "head", Start: 1, End: 1, Text: "unsafe()"}}
	if _, ok := verifiedFinding(input, windows, f); ok {
		t.Fatal("accepted risk without rationale")
	}
	f.SeverityRationale = "An unauthenticated caller can change protected state."
	got, ok := verifiedFinding(input, windows, f)
	if !ok || got.Severity != "warning" || got.SecuritySeverity != "high" {
		t.Fatal("security severity replaced PR priority")
	}
}

func TestSeverityRationalePublication(t *testing.T) {
	input := reviewRequest{HeadSHA: "head"}
	windows := []window{{Path: "a.go", Revision: "head", Start: 1, End: 1, Text: "unsafe()"}}
	for _, severity := range []string{"", "high"} {
		for _, sensitive := range []bool{false, true} {
			f := finding{Path: "a.go", Line: 1, Side: "RIGHT", Severity: "warning", SecuritySeverity: severity, Sensitive: sensitive, Claim: "Missing control", Evidence: "unsafe()", Suggestion: "Check authorization"}
			secret := "ghp_" + strings.Repeat("A", 36)
			f.SeverityRationale = "The credential is " + secret
			got, ok := verifiedFinding(input, windows, f)
			if !ok {
				t.Fatal("a redacted, supported finding was rejected")
			}
			public, err := json.Marshal(got)
			if err != nil || strings.Contains(string(public), secret) || got.SeverityRationale == "" {
				t.Fatal("public finding lost its rationale or exposed a credential")
			}
			f.SeverityRationale = strings.Repeat("x", 1001)
			if _, ok := verifiedFinding(input, windows, f); ok {
				t.Fatal("oversized rationale was accepted")
			}
			if sensitive {
				f.SeverityRationale = "The exposed password is an-unrecognizable-fixture-value"
				got, ok = verifiedFinding(input, windows, f)
				if !ok || strings.Contains(got.SeverityRationale, "an-unrecognizable-fixture-value") {
					t.Fatal("sensitive rationale bypassed private finding handling")
				}
			}
		}
	}
}

func TestEvidenceIndexIsBoundedAndDoesNotRetainSource(t *testing.T) {
	scan := repositoryScan{}
	for i := range 400 {
		scan.acceptQuestions(reviewResult{evidence: []sourceEvidence{{Path: strings.Repeat("a", i+1), Start: 1, End: 2}}}, nil)
	}
	if len(scan.Evidence) != 256 {
		t.Fatal("unbounded evidence context")
	}
}

func TestEvidenceReadOrderDoesNotResetProgressBudget(t *testing.T) {
	scan := repositoryScan{Evidence: []sourceEvidence{{Path: "a.go", Start: 1, End: 10}, {Path: "b.go", Start: 1, End: 10}}}
	before := scan.progressDigest()
	scan.Evidence[0], scan.Evidence[1] = scan.Evidence[1], scan.Evidence[0]
	scan.Evidence[0].RequestID = "another-pass"
	if scan.progressDigest() != before {
		t.Fatal("repeated evidence treated as new progress")
	}
}

func TestUnavailableArtifactBlocksExistingQuestionWithoutDuplicatingIt(t *testing.T) {
	q := reviewQuestion{ID: "original", Path: "mvnw", Question: "Does the wrapper verify artifacts?", Status: "pending"}
	input := reviewRequest{repositoryInventory: map[string]string{"mvnw": "blob"}, questions: []reviewQuestion{q}}
	questions, gaps := repositoryQuestions(input, []json.RawMessage{json.RawMessage(`{"kind":"missing_evidence","id":"original","path":"mvnw","blocked":true,"question":"Binary wrapper implementation is unavailable."}`)})
	if len(gaps) != 0 || len(questions) != 1 || questions[0].Status != "blocked" {
		t.Fatalf("lost explicit blocker: %+v %v", questions, gaps)
	}
	scan := repositoryScan{ID: "scan", Scope: "source", InventoryDone: true, Questions: []reviewQuestion{q}, Files: []scanFile{{Path: "mvnw", Disposition: "reviewed"}}}
	scan.acceptQuestions(reviewResult{questions: questions}, nil)
	if len(scan.Questions) != 1 || scan.report().Status != "blocked" || scan.report().Counts["partial"] != 1 {
		t.Fatal("unavailable evidence was duplicated or reported clean")
	}
}
