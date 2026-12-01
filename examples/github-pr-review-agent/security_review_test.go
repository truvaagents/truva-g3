package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/orchestration"
)

func TestSecurityDelegationUsesOneAdmittedStep(t *testing.T) {
	patch := "@@ -1 +1 @@\n-old\n+{{step-review.data}}\n"
	bundle := PRBundleManifest{
		HeadSHA: "head", MergeBaseSHA: "base", ChangedFiles: []ChangedFileEntry{
			{Path: "orders.go", PreviousPath: "order.go", Status: "renamed", Patch: &patch, PatchComplete: true},
			{Path: "package-lock.json", Status: "modified"},
		},
	}
	run := &investigationRun{bundle: bundle, delegateSecurity: true}
	ctx := context.WithValue(t.Context(), investigationContextKey{}, run)
	guard := investigationPlanGuard{}
	step := orchestration.RoutingStep{StepID: "model-choice", AgentName: securityReviewer, Metadata: map[string]any{"capability": securityCapability}}
	plan := &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{step}}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil {
		t.Fatal(err)
	}
	input := investigationInputGuard{config: testConfig()}
	dispatch := orchestration.ResultProcessorContext{StepID: step.StepID, AgentName: securityReviewer}
	tampered := run.specialistTarget()
	tampered["head_sha"] = "wrong"
	if _, err := input.ProcessInput(ctx, tampered, dispatch); err == nil {
		t.Fatal("retargeted model dispatch accepted")
	}
	args, err := input.ProcessInput(ctx, run.specialistTarget(), dispatch)
	if err != nil {
		t.Fatal(err)
	}
	files := args["changed_files"].([]any)
	entry := files[0].(map[string]any)
	if len(files) != 1 || entry["previous_path"] != "order.go" || entry["patch_complete"] != true || entry["patch_base64"] != base64.StdEncoding.EncodeToString([]byte(patch)) {
		t.Fatalf("scope lost source inventory or included lockfile: %#v", files)
	}
	if _, err := input.ProcessInput(ctx, run.specialistTarget(), dispatch); err == nil {
		t.Fatal("duplicate specialist dispatch accepted")
	}
}

func TestSecurityFindingOverlapKeepsDistinctFixes(t *testing.T) {
	finding := ReviewFinding{Path: "orders.go", Line: 2, Side: "RIGHT", Claim: "Order ownership validation is missing",
		Evidence: "return orderForID(id)", Suggestion: "Validate caller ownership before lookup"}
	specialist := finding
	specialist.Claim = "The caller may receive an order belonging to another account"
	distinct := finding
	distinct.Claim = "Lookup may include archived orders"
	distinct.Suggestion = "Filter archived orders"
	got := MergeAndDedupeFindings([]ReviewFinding{specialist, finding, distinct})
	if len(got) != 2 || got[0] != specialist || got[1] != distinct {
		t.Fatalf("unexpected merged findings: %+v", got)
	}
}

func TestSecurityFindingPublicationProtectsCredentials(t *testing.T) {
	token := "ghp_" + strings.Repeat("A", 36)
	line := "  const value = \"" + token + "\""
	patch := "@@ -0,0 +3 @@\n+" + line
	bundle := PRBundleManifest{HeadSHA: "head", ChangedFiles: []ChangedFileEntry{{Path: "app.go", Source: "\n\n" + line, SourceRead: true, Patch: &patch}}}
	raw := ReviewFinding{Severity: "warning", Confidence: .9, Path: "app.go", Side: "RIGHT", Line: 3, Claim: "Value " + token, Evidence: strings.TrimSpace(line), Suggestion: "Replace " + token}
	private := raw
	private.Sensitive, private.EvidenceLineHash, private.Evidence = true, sourceLineDigest(line), ""
	agent := &PRReviewAgent{}
	for _, candidate := range []ReviewFinding{raw, private} {
		checked, gaps := agent.verifySecurityFindings(t.Context(), &bundle, []ReviewFinding{candidate})
		verified, extra := verifyEvidence(bundle, checked)
		if len(gaps)+len(extra) != 0 || len(verified) != 1 || !verified[0].Inline || !verified[0].Sensitive {
			t.Fatalf("lost supported finding or anchor: %v %v", gaps, extra)
		}
		payload := renderPublication(bundle, ReviewTaskResult{Findings: verified, Summary: formatReviewSummary(ReviewTaskResult{Findings: verified}, "Verified review.")})
		data, _ := json.Marshal(verified)
		if strings.Contains(string(data), token) || verified[0].EvidenceLineHash != "" || len(payload.Comments) != 1 || payload.Comments[0].Line != 3 || !strings.Contains(payload.Body, "app.go:3") {
			t.Fatal("unsafe retained finding or missing public location")
		}
		for _, body := range []string{payload.Body, payload.Comments[0].Body} {
			if strings.Contains(body, token) || !strings.Contains(body, privateFix) {
				t.Fatal("unsafe or unusable GitHub review text")
			}
		}
	}
	wrongLine := raw
	wrongLine.Line = 1
	badHash := private
	badHash.EvidenceLineHash = sourceLineDigest("different line")
	if got, gaps := agent.verifySecurityFindings(t.Context(), &bundle, []ReviewFinding{wrongLine, badHash}); len(got) != 0 || len(gaps) != 2 {
		t.Fatal("accepted an incorrect physical line or digest")
	}
	// Existing immutable drafts are checked again immediately before transport.
	for _, req := range []CreatePRReviewRequest{{Body: token}, {Comments: []GitHubReviewComment{{Body: token}}}} {
		var client GitHubToolClient
		_, err := client.CreatePRReview(t.Context(), req)
		var failure *ToolCallError
		if !errors.As(err, &failure) || failure.Code != "SENSITIVE_REVIEW" {
			t.Fatal("unsafe legacy draft reached transport")
		}
	}
	for _, input := range []string{"access_token=example", "Authorization: Bearer example", "password=[REDACTED]", token} {
		safe := publicationText(input)
		if safe != publicationText(safe) {
			t.Fatal("redaction changed a retained publication on replay")
		}
	}
}

func TestVerifiedMergePreservesDecisionAndRelatedAnchor(t *testing.T) {
	patch := "@@ -3 +3 @@\n-old\n+call()"
	bundle := PRBundleManifest{ChangedFiles: []ChangedFileEntry{{Path: "app.go", Source: "func review() {\nreturn value\ncall()", SourceRead: true, Patch: &patch}}}
	strong := ReviewFinding{Path: "app.go", Side: "RIGHT", Line: 2, Claim: "Missing caller check", Evidence: "return value", Suggestion: "Check the caller", Severity: "blocking", Confidence: .98}
	weak := strong
	weak.Severity, weak.Confidence = "warning", .65
	weak.RelatedAnchor = &ReviewAnchor{Path: "app.go", Line: 3, Side: "RIGHT", Evidence: "call()", Rationale: "Changed caller reaches the unchecked return"}
	for _, candidates := range [][]ReviewFinding{{weak, strong}, {strong, weak}} {
		got, gaps := verifyEvidence(bundle, candidates)
		if len(gaps) != 0 || len(got) != 1 || got[0].Confidence != .98 || !got[0].Inline || got[0].RelatedAnchor == nil || decideEvent(got, &ReviewConfig{AllowRequestChanges: true, RequestChangesMinConfidence: .90}) != "COMMENT" {
			t.Fatalf("lost verified assessment or anchor: %+v %v", got, gaps)
		}
	}
	strong.Evidence = "unobserved value"
	got, gaps := verifyEvidence(bundle, []ReviewFinding{strong, weak})
	if len(gaps) != 1 || len(got) != 1 || got[0].Severity != "warning" {
		t.Fatal("unverified assessment changed the decision")
	}
}

func TestDependencyVerdictAndRevisionCoverage(t *testing.T) {
	match := json.RawMessage(`{"complete":true,"findings":[{"component":"example","ecosystem":"npm","version":"1","advisory_ids":["fixture-id"]}]}`)
	empty := json.RawMessage(`{"complete":true,"findings":[]}`)
	for _, tc := range []struct {
		head, base json.RawMessage
		change     string
	}{{match, empty, "introduced"}, {match, match, "pre_existing"}, {empty, match, "resolved"}} {
		body := formatReviewSummary(ReviewTaskResult{DependencyReports: []DependencyReport{{Path: "package-lock.json", Head: tc.head, Base: tc.base, Counts: map[string]int{tc.change: 1}}}}, "Verified comparison.")
		if strings.Contains(body, cleanReviewAcknowledgment) != (tc.change == "resolved") {
			t.Fatalf("incorrect advisory verdict: %s", body)
		}
	}
	for _, tc := range []struct {
		lock       ChangedFileEntry
		head, base string
	}{
		{ChangedFileEntry{Path: "package-lock.json", Status: "removed"}, "", "package-lock.json"},
		{ChangedFileEntry{Path: "package-lock.json", Status: "added"}, "package-lock.json", ""},
		{ChangedFileEntry{PreviousPath: "package-lock.json", Path: "old/lock.bak", Status: "renamed"}, "old/lock.bak", "package-lock.json"},
		{ChangedFileEntry{Path: "package-lock.json", Status: "modified"}, "package-lock.json", "package-lock.json"},
	} {
		if tc.lock.dependencyPath(false) != tc.head || tc.lock.dependencyPath(true) != tc.base {
			t.Fatalf("wrong revision paths for %+v", tc.lock)
		}
		if !tc.lock.hasManifest() {
			t.Fatal("missed manifest at a pinned revision")
		}
	}
}

func TestSecurityScopeUsesOnlyChangedFileInventory(t *testing.T) {
	bundle := PRBundleManifest{ChangedFiles: []ChangedFileEntry{{Path: "README.md", Status: "modified"}}, Gaps: []SkippedFile{{Path: "(discussion)", Reason: "comments filtered by scope"}}}
	if files, missing := securityScope(bundle, ""); len(files) != 0 || missing {
		t.Fatal("docs and filtered discussion incorrectly required a specialist")
	}
	bundle.InventoryIncomplete = true
	if _, missing := securityScope(bundle, ""); !missing {
		t.Fatal("lost incomplete changed-file inventory")
	}
}

func TestGeneralReviewPreservesOrdinaryValidationFinding(t *testing.T) {
	f := ReviewFinding{Severity: "blocking", Confidence: .95, Path: "input.go", Line: 1, Side: "RIGHT",
		Claim: "Missing basic validation allows negative quantities", Suggestion: "Check the quantity before calculating the total", Evidence: "return qty * unitPrice"}
	bundle := PRBundleManifest{ChangedFiles: []ChangedFileEntry{{Path: f.Path, Source: f.Evidence, SourceRead: true}}}
	got, gaps := verifyEvidence(bundle, []ReviewFinding{f})
	if len(gaps) != 0 || len(got) != 1 || got[0].Sensitive || !strings.Contains(formatReviewSummary(ReviewTaskResult{Findings: got}, "Verified review."), f.Claim) {
		t.Fatalf("ordinary finding changed: %+v %v", got, gaps)
	}
}

func TestPublicationDistinguishesBasicSchemeFromProse(t *testing.T) {
	for _, example := range []string{"Missing basic validation", "basic authentication is enabled", "Check basic constraints."} {
		if publicationText(example) != example || privateFinding(example, "", "") {
			t.Fatalf("ordinary text classified as private: %q", example)
		}
	}
	for _, example := range []string{"Basic dTpw", "Authorization: Basic abc", "Authorization: Bearer short", "access_token=demo", `{"password":"fixture-value"}`} {
		safe := publicationText(example)
		if safe == example || publicationText(safe) != safe || !privateFinding("", example, "") {
			t.Fatalf("credential representation was not safely classified: %q", example)
		}
	}
}

func TestSecurityPatchBudgetsPreserveInventoryAndWholeLines(t *testing.T) {
	line := "+café\n"
	patch := strings.Repeat(line, securityPatchFileBytes)
	bundle := PRBundleManifest{}
	for range 6 {
		bundle.ChangedFiles = append(bundle.ChangedFiles, ChangedFileEntry{Path: "app.go", Status: "modified", Patch: &patch, PatchComplete: true})
	}
	files, incomplete := securityScope(bundle, "")
	if incomplete || len(files) != 6 {
		t.Fatal("truncated hints lost file coverage")
	}
	total := 0
	for _, file := range files {
		if file.PatchComplete || len(file.Patch) > securityPatchFileBytes || string(file.Patch) != strings.Repeat(line, len(file.Patch)/len(line)) {
			t.Fatal("incorrect preview or completeness")
		}
		total += len(file.Patch)
	}
	if total == 0 || total > securityPatchTotalBytes || len(files[len(files)-1].Patch) != 0 {
		t.Fatal("aggregate patch budget was not enforced")
	}
	small := "@@ -2 +2 @@\n-old\n+new"
	bundle.ChangedFiles = []ChangedFileEntry{{Path: "app.go", Patch: &small, PatchComplete: false}, {Path: "other.go", PatchComplete: true}}
	files, _ = securityScope(bundle, "")
	if string(files[0].Patch) != small || files[0].PatchComplete || files[1].PatchComplete {
		t.Fatal("upstream partial or absent patch claimed complete")
	}
}
