package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMultilineCitationRecoveryAndRejectionScope(t *testing.T) {
	const quote = "\tif capped {\n\t\tdiscount = cap\n\t}"
	const source = "package sample\n" + quote + "\nreturn discount\n"
	for _, tc := range []struct {
		name, source, evidence string
		line                   int
	}{
		{"complete block", source, quote, 2},
		{"two line excerpt", source, "\tif capped {\n\t\tdiscount = cap", 2},
		{"crlf", strings.ReplaceAll(source, "\n", "\r\n"), quote, 2},
		{"ambiguous", source + quote, quote, 0},
		{"modified quote", source, strings.Replace(quote, "cap\n", "limit\n", 1), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := PRBundleManifest{HeadSHA: "head", ObservedSources: []observedSource{{Path: "sample.go", Ref: "head", StartLine: 1, Complete: true, Text: tc.source}}}
			candidates := []ReviewFinding{{Path: "sample.go", Line: 3, Side: "RIGHT", Evidence: tc.evidence}, {Path: "sample.go", Line: 5, Side: "RIGHT", Evidence: "return discount"}}
			findings, rejected := verifyEvidence(bundle, candidates)
			if tc.line != 0 {
				if len(findings) != 2 || len(rejected) != 0 || findings[0].Line != tc.line || findings[0].Inline {
					t.Fatalf("incorrect recovery: %+v %+v", findings, rejected)
				}
			} else {
				if len(findings) != 1 || len(rejected) != 1 || rejected[0].Line != 3 || rejected[0].Side != "RIGHT" {
					t.Fatalf("incorrect rejection: %+v %+v", findings, rejected)
				}
				result := ReviewTaskResult{Status: "partial", Findings: findings, RejectedFindings: rejected}
				raw, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), "skipped_files") || !strings.Contains(string(raw), `"evidence_status":"verified"`) {
					t.Fatalf("ambiguous public result: %s", raw)
				}
				summary, err := reviewSummaryInput(bundle, result, 8192)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(summary), `"rejected_findings"`) {
					t.Fatalf("rejection missing from summary: %s", summary)
				}
			}
			for _, finding := range findings {
				if finding.EvidenceStatus != "verified" {
					t.Fatal("host verification status missing")
				}
			}
		})
	}
	if _, ok := uniqueFindingLine([]string{source, "inserted\n" + source}, quote); ok {
		t.Fatal("conflicting full reads relocated")
	}
}
