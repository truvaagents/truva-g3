package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func movedManifestScan() repositoryScan {
	head, base, blob := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	finding := advisoryFinding{Component: "pkg", Ecosystem: "npm", Version: "1", IDs: []string{"TEST-1"}}
	h := manifestReceipt{SHA: head, Blob: blob, advisoryReceipt: advisoryReceipt{Path: "new/package-lock.json", Complete: true, Transitive: true, Findings: []advisoryFinding{finding}}}
	b := manifestReceipt{SHA: base, Blob: blob, advisoryReceipt: advisoryReceipt{Path: "old/package-lock.json", Complete: true, Transitive: true, Findings: []advisoryFinding{finding}}}
	scan := repositoryScan{ComparisonSHA: base, Revisions: []revisionScan{
		{SHA: head, Done: true, Files: []scanFile{{Path: h.Path, BlobSHA: blob, Mode: "100644", Disposition: "reviewed"}}},
		{SHA: base, Done: true, Files: []scanFile{{Path: b.Path, BlobSHA: blob, Mode: "100644", Disposition: "reviewed"}}},
	}, Manifests: []manifestReceipt{h, b}, RawReceipts: map[string]json.RawMessage{}}
	for _, m := range scan.Manifests {
		scan.RawReceipts[receiptKey(m.SHA, m.Path)], _ = json.Marshal(m.advisoryReceipt)
	}
	return scan
}

func TestDependencyComparisonPairsVerifiedRenames(t *testing.T) {
	for _, scenario := range []string{"identical blob", "PR rename with changes", "pending head"} {
		t.Run(scenario, func(t *testing.T) {
			scan := movedManifestScan()
			if scenario == "PR rename with changes" {
				scan.Revisions[0].Files[0].BlobSHA = strings.Repeat("d", 40)
				scan.Renames = map[string]string{"new/package-lock.json": "old/package-lock.json"}
			}
			if scenario == "pending head" {
				scan.Manifests = scan.Manifests[1:]
				delete(scan.RawReceipts, receiptKey(scan.Revisions[0].SHA, "new/package-lock.json"))
			}
			findings, pairs := compareReceipts(&scan, nil)
			if len(pairs) != 1 || pairs[0].Path != "new/package-lock.json" || pairs[0].BasePath != "old/package-lock.json" || len(pairs[0].Base) == 0 || len(findings) != 1 {
				t.Fatalf("rename evidence was not paired: %+v %+v", pairs, findings)
			}
			want := "pre_existing"
			if scenario == "pending head" {
				want = "comparison_incomplete"
			}
			if findings[0].Change != want {
				t.Fatalf("move was misclassified: %+v", findings)
			}
		})
	}
}

func TestAmbiguousMovesDoNotInventIntroducedOrResolvedFindings(t *testing.T) {
	for _, scenario := range []string{"different blobs", "duplicate blobs", "filtered inventory", "filtered head only", "unfinished base only"} {
		t.Run(scenario, func(t *testing.T) {
			scan := movedManifestScan()
			switch scenario {
			case "different blobs":
				scan.Revisions[0].Files[0].BlobSHA = strings.Repeat("d", 40)
			case "duplicate blobs":
				extra := scan.Revisions[0].Files[0]
				extra.Path = "another/package-lock.json"
				scan.Revisions[0].Files = append(scan.Revisions[0].Files, extra)
			case "filtered inventory":
				scan.Revisions[0].Limited, scan.Revisions[1].Limited = true, true
			case "filtered head only":
				scan.Revisions[0].Limited = true
			case "unfinished base only":
				scan.Revisions[1].Done = false
			}
			r := scan.report()
			if r.Coverage != "partial" {
				t.Fatal("uncertain comparison reported complete")
			}
			for _, f := range r.Findings {
				if f.Change != "comparison_incomplete" {
					t.Fatalf("unverified move classified %s", f.Change)
				}
			}
		})
	}
}

func TestCopiedManifestDoesNotConsumeExistingBaseline(t *testing.T) {
	scan := movedManifestScan()
	old := scan.Revisions[1].Files[0]
	scan.Revisions[0].Files = append(scan.Revisions[0].Files, old)
	current := scan.Manifests[1]
	current.SHA = scan.Revisions[0].SHA
	scan.Manifests = append(scan.Manifests, current)
	findings, _ := compareReceipts(&scan, nil)
	changes := map[string]string{}
	for _, f := range findings {
		changes[f.Manifest] = f.Change
	}
	if changes["new/package-lock.json"] != "introduced" || changes["old/package-lock.json"] != "pre_existing" {
		t.Fatalf("copy was mistaken for a rename: %+v", changes)
	}
}
