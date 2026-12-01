package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestPlanAndSummaryUseAdmittedPRArtifactScope(t *testing.T) {
	const manifest = "module/pom.xml"
	scope := &dependencyPRScope{Paths: map[string]bool{}, Companions: map[string][]string{}}
	scope.add(manifest)
	scan := &repositoryScan{
		PRScope: scope, ComparisonSHA: "base",
		Revisions: []revisionScan{
			{SHA: "head", Done: true, Files: []scanFile{
				{Path: "go.mod", Disposition: "outside_artifact_scope"},
				{Path: manifest, Disposition: "partial", Reason: advisoryCoverageGap},
			}},
			{SHA: "base", Done: true, Files: []scanFile{{Path: "go.mod", Disposition: "outside_artifact_scope"}}},
		},
		Manifests: []manifestReceipt{{SHA: "head", advisoryReceipt: advisoryReceipt{Path: manifest, ChecksComplete: true}}},
		RawReceipts: map[string]json.RawMessage{
			receiptKey("head", manifest): json.RawMessage(`{"contains_raw_advisory_response":true}`),
		},
	}
	pass := newDependencyPass(scan, nil)
	var planner struct {
		Scope struct {
			Paths      []string            `json:"changed_paths"`
			Companions map[string][]string `json:"companion_formats_by_directory"`
		} `json:"pr_artifact_scope"`
	}
	if err := json.Unmarshal(pass.planningContext(), &planner); err != nil {
		t.Fatal(err)
	}
	if len(planner.Scope.Paths) != 1 || planner.Scope.Paths[0] != manifest ||
		strings.Join(planner.Scope.Companions["module"], ",") != "cyclonedx-json" {
		t.Fatalf("planner did not receive the admitted scope: %+v", planner.Scope)
	}
	var summary struct {
		PRScope bool             `json:"pull_request_artifact_scope"`
		Report  repositoryReport `json:"application_review_snapshot"`
	}
	snapshot, err := pass.summarySnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(snapshot, &summary); err != nil {
		t.Fatal(err)
	}
	if !summary.PRScope || len(summary.Report.Comparisons) != 1 ||
		!bytes.Equal(summary.Report.Comparisons[0].Base, emptyAdvisories) ||
		string(summary.Report.Comparisons[0].Head) != "null" {
		t.Fatalf("snapshot confused verified absence and compacted raw evidence: %s", snapshot)
	}
}

func TestManifestScopeSeparatesExcludedPathsFromUncheckedArtifacts(t *testing.T) {
	scan := repositoryScan{Path: "pom.xml", Revisions: []revisionScan{{SHA: "head", Done: true,
		Files: []scanFile{{Path: "pom.xml", Disposition: "reviewed"}, {Path: "other/pom.xml", Disposition: "skipped"},
			{Path: "app.java", Disposition: "outside_artifact_scope"}, {Path: "README.md", Disposition: "skipped"}}}},
		Manifests: []manifestReceipt{{SHA: "head", advisoryReceipt: advisoryReceipt{Path: "pom.xml", ChecksComplete: true}}}}
	report := scan.report()
	if report.Counts["outside_artifact_scope"] != 3 || report.Counts["skipped"] != 0 || report.Counts["reviewed"] != 1 ||
		len(report.Gaps) != 1 || !strings.Contains(report.Gaps[0].Reason, "dependency graph") {
		t.Fatalf("unexpected manifest coverage: counts %v, gaps %v", report.Counts, report.Gaps)
	}
	scan.Revisions[0].Files[0].Disposition = "skipped"
	report = scan.report()
	if report.Counts["skipped"] != 1 || report.Counts["outside_artifact_scope"] != 3 || len(report.Gaps) != 2 {
		t.Fatalf("missed in-scope artifact: counts %v, gaps %v", report.Counts, report.Gaps)
	}
}

func TestSkippedDependencyArtifactCannotEstablishCoverage(t *testing.T) {
	head, blob := strings.Repeat("a", 40), strings.Repeat("b", 40)
	scan := &repositoryScan{Profile: profileIdentity{ID: "p", Version: "v", Repository: "org/repo", RepositoryID: 1}}
	revision := revisionScan{SHA: head}
	pass := newDependencyPass(scan, func() error { return nil })
	entries := []scanFile{{Path: "backend/go.mod", BlobSHA: blob, Mode: "100644"}, {Path: "frontend/package-lock.json", BlobSHA: blob, Mode: "120000"}, {Path: "frontend/package.json", BlobSHA: blob, Mode: "100644"}}
	raw, _ := json.Marshal(map[string]any{"profile_id": "p", "profile_version": "v", "repository": "org/repo", "repository_id": 1, "source_commit_sha": head, "path_prefix": ".", "returned_count": len(entries), "total_matches": len(entries), "entries": entries})
	if err := pass.acceptInventory(&revision, raw); err != nil {
		t.Fatal(err)
	}
	if revision.Files[1].Disposition != "partial" {
		t.Fatal("unread symlink was treated as out of scope")
	}
	revision.Files[0].Disposition = "reviewed"
	scan.Revisions = []revisionScan{revision}
	scan.Manifests = []manifestReceipt{{SHA: head, Blob: blob, advisoryReceipt: advisoryReceipt{Path: "backend/go.mod", Complete: true, Transitive: true}}}
	for _, disposition := range []string{"partial", "skipped"} {
		scan.Revisions[0].Files[1].Disposition = disposition // Includes pre-fix checkpoints.
		r := scan.report()
		if r.Coverage != "partial" || r.Status != "blocked" || len(r.Gaps) < 2 {
			t.Fatalf("unchecked frontend hidden by backend success: %+v", r)
		}
	}
}

func TestModuleGraphCoverageRequiresCheckedLocalArtifact(t *testing.T) {
	head, blob := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, name := range []string{"package-lock.json", "bom.json"} {
		t.Run(name, func(t *testing.T) {
			for _, scenario := range []string{"complete", "other module", "other revision", "wrong blob", "symlink", "pending", "partial", "unresolved", "truncated"} {
				t.Run(scenario, func(t *testing.T) {
					revision := revisionScan{SHA: head, Done: true, Files: []scanFile{{Path: "frontend/package.json", Mode: "100644", Disposition: "skipped"}, {Path: "frontend/" + name, BlobSHA: blob, Mode: "100644", Disposition: "reviewed"}}}
					m := manifestReceipt{SHA: head, Blob: blob, advisoryReceipt: advisoryReceipt{Path: "frontend/" + name, Complete: true, Transitive: true}}
					switch scenario {
					case "other module":
						m.Path, revision.Files[1].Path = "backend/"+name, "backend/"+name
					case "other revision":
						m.SHA = strings.Repeat("c", 40)
					case "wrong blob":
						m.Blob = strings.Repeat("c", 40)
					case "symlink":
						revision.Files[1].Mode = "120000"
					case "pending":
						revision.Files[1].Disposition = "pending"
					case "partial":
						m.Complete = false
					case "unresolved":
						m.Transitive = false
					case "truncated":
						m.Truncated = true
					}
					scan := repositoryScan{Revisions: []revisionScan{revision}, Manifests: []manifestReceipt{m}}
					got := scan.report()
					if (got.Coverage == "complete") != (scenario == "complete") {
						t.Fatalf("unexpected coverage: %+v", got)
					}
				})
			}
		})
	}
}

func TestPOMCoverageUsesVerifiedCompanion(t *testing.T) {
	sha, pom, sbom := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	const root = `"maven_project":{"group_id":"example","artifact_id":"service","version":"1.0"}`
	for _, tc := range []struct {
		name   string
		change func(*repositoryScan)
		want   bool
	}{
		{"matching artifact", func(*repositoryScan) {}, true},
		{"missing artifact", func(s *repositoryScan) { s.Manifests = s.Manifests[:1] }, false},
		{"other revision", func(s *repositoryScan) { s.Manifests[1].SHA = "other" }, false},
		{"wrong blob", func(s *repositoryScan) { s.Manifests[1].Blob = "other" }, false},
		{"different root", func(s *repositoryScan) {
			s.Manifests[1].Graph = json.RawMessage(strings.ReplaceAll(string(s.Manifests[1].Graph), "1.0", "0.9"))
		}, false},
		{"incomplete advisory fetch", func(s *repositoryScan) { s.Manifests[0].ChecksComplete = false }, false},
		{"skipped component", func(s *repositoryScan) { s.Manifests[0].Skipped = []map[string]string{{"name": "missing"}} }, false},
		{"truncated companion", func(s *repositoryScan) { s.Manifests[1].Truncated = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := repositoryScan{
				Revisions: []revisionScan{{SHA: sha, Done: true, Files: []scanFile{
					{Path: "pom.xml", Mode: "100644", BlobSHA: pom, Disposition: "partial", Reason: advisoryCoverageGap},
					{Path: "bom.json", Mode: "100644", BlobSHA: sbom, Disposition: "reviewed"},
				}}},
				Manifests: []manifestReceipt{
					{SHA: sha, Blob: pom, advisoryReceipt: advisoryReceipt{
						Path: "pom.xml", ChecksComplete: true, Graph: json.RawMessage(`{"basis":"declared_dependencies",` + root + `}`),
					}},
					{SHA: sha, Blob: sbom, advisoryReceipt: advisoryReceipt{
						Path: "bom.json", Complete: true, Transitive: true, Graph: json.RawMessage(`{"basis":"sbom_relationships",` + root + `}`),
					}},
				},
			}
			tc.change(&scan)
			result := scan.report()
			if got := result.Status == "complete" && result.Coverage == "complete" && len(result.Gaps) == 0; got != tc.want {
				t.Fatalf("wrong scope for check: %+v", result)
			}
			if tc.want && (result.Counts["reviewed"] != 2 || result.Manifests[0].CoverageScope != matchingSBOMScope || result.Manifests[0].Transitive) {
				t.Fatalf("missing companion scope or artifact limitation: %+v", result)
			}
		})
	}
}

func TestModernGoReportsRequirementsScope(t *testing.T) {
	scan := repositoryScan{
		Revisions: []revisionScan{{SHA: "head", Done: true, Files: []scanFile{
			{Path: "go.mod", Mode: "100644", Disposition: "partial", Reason: advisoryCoverageGap},
		}}},
		Manifests: []manifestReceipt{{SHA: "head", advisoryReceipt: advisoryReceipt{
			Path: "go.mod", ChecksComplete: true, Graph: json.RawMessage(`{"basis":"go_module_requirements","go_pruned_requirements":true}`),
		}}},
	}
	result := scan.report()
	if result.Coverage != "complete" || result.Manifests[0].CoverageScope != goRequirementsScope || len(result.Gaps) != 0 || result.Counts["reviewed"] != 1 {
		t.Fatalf("declared requirements check was not complete: %+v", result)
	}
	scan.Manifests[0].Graph = json.RawMessage(`{"basis":"go_module_requirements"}`)
	if result = scan.report(); result.Coverage != "partial" {
		t.Fatalf("old Go declaration claims transitive coverage: %+v", result)
	}
	scan.Manifests[0].Graph = json.RawMessage(`{"basis":"lockfile"}`)
	scan.Manifests[0].Complete, scan.Manifests[0].Transitive = true, true
	if result = scan.report(); result.Coverage != "partial" {
		t.Fatalf("legacy Go receipt still claims resolved coverage: %+v", result)
	}
}
