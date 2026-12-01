package main

import (
	"context"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/orchestration"
)

func TestPRDeclarationCoverage(t *testing.T) {
	const lock = `{"lockfileVersion":3,"packages":{"":{"dependencies":{"example":"^1.0.0"}},"node_modules/example":{"version":"1.1.0"}}}`
	const declaration = `{"description":"updated","dependencies":{"example":"^1.0.0"}}`
	for _, tc := range []struct {
		name, decl, lock, checked string
		covered                   bool
	}{
		{"metadata edit", declaration, lock, "1.1.0", true},
		{"missing requirement", strings.Replace(declaration, `"example":`, `"other":"2.0.0","example":`, 1), lock, "1.1.0", false},
		{"updated lock", strings.ReplaceAll(declaration, "^1.0.0", "2.0.0"), strings.NewReplacer("^1.0.0", "2.0.0", "1.1.0", "2.0.0").Replace(lock), "2.0.0", true},
		{"unchecked version", declaration, lock, "1.0.0", false},
		{"incompatible installed version", declaration, strings.Replace(lock, "1.1.0", "2.0.0", 1), "2.0.0", false},
		{"unsupported override", strings.Replace(declaration, `"description":`, `"overrides":{"example":"2.0.0"},"description":`, 1), lock, "1.1.0", false},
		{"legacy receipt without root metadata", declaration, `{"lockfileVersion":1}`, "1.1.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := &dependencyPRScope{Paths: map[string]bool{}, Companions: map[string][]string{}}
			scope.add("package.json")
			receipt := advisoryReceipt{Path: "package-lock.json", Complete: true, ChecksComplete: true, Transitive: true, CheckedComponents: []componentCheck{{Component: "example", Version: tc.checked, Ecosystem: "npm"}}}
			digest, names := npmDeclarationEvidence(tc.decl)
			files := []scanFile{{Path: receipt.Path, Mode: "100644", BlobSHA: "blob", Disposition: "reviewed", NPMRequirements: checkedNPMRoot(tc.lock, receipt)}, {Path: "package.json", Mode: "100644", Disposition: "declaration_read", NPMRequirements: digest, NPMNames: names}}
			scan := repositoryScan{PRScope: scope, Revisions: []revisionScan{{SHA: "head", Done: true, Files: files}}, Manifests: []manifestReceipt{{SHA: "head", Blob: "blob", advisoryReceipt: receipt}}}
			report := scan.report()
			if (report.Coverage == "complete") != tc.covered || (!tc.covered && (len(report.Gaps) != 1 || report.Gaps[0].Path != "package.json")) {
				t.Fatalf("coverage %s gaps %+v", report.Coverage, report.Gaps)
			}
		})
	}
}

func TestDependencyScopeRefusalAndSkippedChecks(t *testing.T) {
	scan := &repositoryScan{Profile: profileIdentity{ID: "p"}, PRScope: &dependencyPRScope{}, Revisions: []revisionScan{{SHA: "head", Done: true, Files: []scanFile{{Path: "go.mod", Disposition: "outside_artifact_scope"}}}}}
	p := newDependencyPass(scan, nil)
	p.capabilities["read"] = "read_repository_file"
	params := map[string]any{"path": "go.mod", "source_commit_sha": "head", "profile_id": "p"}
	_, err := (reviewScope{}).ProcessInput(context.WithValue(t.Context(), passKey{}, p), params, orchestration.ResultProcessorContext{AgentName: repositoryTool, StepID: "read"})
	if err == nil {
		t.Fatal("out-of-scope read admitted")
	}
	refused := orchestration.StepResult{AgentName: repositoryTool, Capability: "read_repository_file", Parameters: params}
	if err := p.acceptStep("read", refused); err != nil {
		t.Fatal(err)
	}
	skip := orchestration.StepResult{Skipped: true, Metadata: map[string]any{"all_failed_dependencies": []string{"read"}}}
	if err := p.acceptStep("check", skip); err != nil || scan.PassError != "" {
		t.Fatalf("refused read created a gap: %s, %v", scan.PassError, err)
	}
	skip.Metadata["all_failed_dependencies"] = []string{"read", "other"}
	if err := p.acceptStep("mixed", skip); err != nil || scan.PassError == "" {
		t.Fatal("mixed failure lost")
	}
	refused.DispatchCount = 1
	if p.isExcludedFailure("read", refused) {
		t.Fatal("dispatched failure ignored")
	}
}
