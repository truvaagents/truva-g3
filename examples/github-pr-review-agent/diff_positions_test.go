package main

import (
	"strings"
	"testing"
)

func TestRelatedAnchorValidationAndPublication(t *testing.T) {
	patch := "@@ -1,3 +1,3 @@\n package order\n-old := total()\n+total := checkout(qty)\n return total\n"
	bundle := PRBundleManifest{
		HeadSHA: "head", MergeBaseSHA: "base",
		ChangedFiles: []ChangedFileEntry{{Path: "caller.go", Patch: &patch, SourceRead: true, BeforeRead: true,
			Source: "package order\ntotal := checkout(qty)\nreturn total\n", Before: "package order\nold := total()\nreturn total\n"}},
		ContextFiles: []ChangedFileEntry{{Path: "checkout.go", SourceRead: true, Source: "func checkout(qty int) int {\nreturn unitPrice\n}\n"}},
	}
	for _, test := range []struct {
		name   string
		modify func(*ReviewAnchor)
		inline bool
	}{
		{"added line in related caller", func(*ReviewAnchor) {}, true},
		{"deleted line", func(a *ReviewAnchor) { a.Side, a.Evidence = "LEFT", "total()" }, true},
		{"context line", func(a *ReviewAnchor) { a.Line, a.Evidence = 3, "return total" }, false},
		{"outside diff", func(a *ReviewAnchor) { a.Line = 90 }, false},
		{"unchanged file", func(a *ReviewAnchor) { a.Path, a.Evidence = "checkout.go", "return unitPrice" }, false},
		{"missing path", func(a *ReviewAnchor) { a.Path = "missing.go" }, false},
		{"quote on another line", func(a *ReviewAnchor) { a.Evidence = "return total" }, false},
		{"missing relationship", func(a *ReviewAnchor) { a.Rationale = " " }, false},
		{"missing evidence", func(a *ReviewAnchor) { a.Evidence = " " }, false},
		{"invalid side", func(a *ReviewAnchor) { a.Side = "right" }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			anchor := &ReviewAnchor{Path: "caller.go", Line: 2, Side: "RIGHT", Evidence: "checkout(qty)", Rationale: "The changed caller passes quantity into checkout, which omits it from the total."}
			test.modify(anchor)
			finding := ReviewFinding{Path: "checkout.go", Line: 2, Side: "RIGHT", Severity: "warning", Claim: "Total omits quantity", Evidence: "return unitPrice", Suggestion: "Multiply by qty", Inline: true, RelatedAnchor: anchor}
			verified, gaps := verifyEvidence(bundle, []ReviewFinding{finding})
			if len(verified) != 1 || len(gaps) != 0 || verified[0].Inline != test.inline || verified[0].Path != "checkout.go" || verified[0].Line != 2 {
				t.Fatalf("lost finding or accepted invalid anchor: %+v %+v", verified, gaps)
			}
			comments := BuildGitHubReviewComments(verified)
			if !test.inline {
				if len(comments) != 0 || verified[0].RelatedAnchor != nil || !strings.Contains(formatReviewSummary(ReviewTaskResult{Findings: verified}, "Verified review."), "checkout.go:2") {
					t.Fatal("invalid anchor did not fall back to summary")
				}
				return
			}
			if len(comments) != 1 || comments[0].Path != anchor.Path || comments[0].Line != anchor.Line || comments[0].Side != anchor.Side || !strings.Contains(comments[0].Body, "checkout.go:2") || !strings.Contains(comments[0].Body, anchor.Rationale) {
				t.Fatalf("inline comment lost actual location or rationale: %+v", comments)
			}
		})
	}
	// Existing in-diff findings take their own position even if the model proposes another.
	verified, _ := verifyEvidence(bundle, []ReviewFinding{{Path: "caller.go", Line: 2, Side: "RIGHT", Evidence: "checkout(qty)", Claim: "Direct finding", RelatedAnchor: &ReviewAnchor{Path: "missing.go", Line: 1, Side: "RIGHT"}}})
	if len(verified) != 1 || !verified[0].Inline || verified[0].RelatedAnchor != nil || BuildGitHubReviewComments(verified)[0].Path != "caller.go" {
		t.Fatal("direct inline behavior changed")
	}
	// Bounded source reads must identify the correct revision and one-based offset.
	bundle.ChangedFiles[0].SourceRead = false
	anchor := &ReviewAnchor{Path: "caller.go", Line: 2, Side: "RIGHT", Evidence: "checkout(qty)", Rationale: "Changed caller uses the affected checkout helper."}
	bundle.ObservedSources = []observedSource{{Path: "caller.go", Ref: "base", StartLine: 2, Text: "total := checkout(qty)"}}
	if relatedAnchorMappable(bundle, anchor) {
		t.Fatal("wrong revision accepted as anchor evidence")
	}
	bundle.ObservedSources[0].Ref = "head"
	if !relatedAnchorMappable(bundle, anchor) {
		t.Fatal("valid range source anchor rejected")
	}
	bundle.ObservedSources[0].StartLine = 3
	if relatedAnchorMappable(bundle, anchor) {
		t.Fatal("wrong range offset accepted")
	}
}

func TestRelatedAnchorMustHaveBeenObserved(t *testing.T) {
	finding := ReviewFinding{Path: "helper.go", Evidence: "return price", RelatedAnchor: &ReviewAnchor{Path: "caller.go", Evidence: "checkout(qty)"}}
	run := &investigationRun{initial: "return price"}
	verified, gaps := run.validateObserved([]ReviewFinding{finding})
	if len(verified) != 1 || len(gaps) != 0 || verified[0].RelatedAnchor != nil {
		t.Fatal("unobserved anchor was retained or supported finding was dropped")
	}
	run.sources = []observedSource{{Path: "caller.go", Text: "checkout(qty)"}}
	verified, gaps = run.validateObserved([]ReviewFinding{finding})
	if len(verified) != 1 || len(gaps) != 0 || verified[0].RelatedAnchor == nil {
		t.Fatal("observed anchor was discarded")
	}
}

func TestWindowDiffAnchorsRespectPromptBudgetAndOffsets(t *testing.T) {
	lines := make([]string, 220)
	for i := range lines {
		lines[i] = "// supporting source"
	}
	lines[149] = "total := checkout(qty)"
	patch := "@@ -150 +150 @@\n-old := total()\n+total := checkout(qty)\n"
	file := ChangedFileEntry{Path: "caller.go", Patch: &patch, SourceRead: true, Source: strings.Join(lines, "\n")}
	bundle := PRBundleManifest{HeadSHA: "head", MergeBaseSHA: "base"}
	windows, gaps := splitSourceWindows(bundle, file, 6500, 20)
	if len(windows) < 2 || len(gaps) != 0 {
		t.Fatalf("expected bounded windows: %d %+v", len(windows), gaps)
	}
	seen := false
	for _, window := range windows {
		prompt := BuildShardReviewPrompt(bundle, window, window.Context)
		if estimateTokens(prompt) > 6500 {
			t.Fatal("anchor context escaped existing prompt budget")
		}
		contains := strings.Contains(prompt, `"line":150,"side":"RIGHT","evidence":"total := checkout(qty)"`)
		if contains != (window.StartLine <= 150 && window.EndLine >= 150) {
			t.Fatalf("anchor lost original source offset or leaked outside window: %+v", window)
		}
		seen = seen || contains
	}
	if !seen {
		t.Fatal("changed-line anchor unavailable in its source window")
	}
}
