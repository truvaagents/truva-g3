package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

func TestRepositoryDispatchGuards(t *testing.T) {
	p := &repositoryPass{scan: &repositoryScan{Scope: "dependencies", Profile: profileIdentity{ID: "p"}, SHA: "sha", InventoryDone: true}, capabilities: map[string]string{"check": manifestCheck, "read": "read_repository_file"}, manifests: map[string]string{"pom.xml": "exact original bytes\n"}, checking: map[string]bool{}}
	request := map[string]any{"manifest_path": "pom.xml", "manifest_text": "model replacement", "resolve_maven": false}
	params, err := p.prepareInput(request, orchestration.ResultProcessorContext{StepID: "check", AgentName: advisoryTool})
	if err != nil || params["manifest_text"] != "exact original bytes\n" || params["resolve_maven"] != true {
		t.Fatalf("manifest transfer lost verified bytes: %v %v", params, err)
	}
	if request["manifest_text"] != "model replacement" {
		t.Fatal("input was mutated")
	}
	for _, file := range []string{"pom.xml", "unknown.xml"} {
		if _, err := p.prepareInput(map[string]any{"manifest_path": file}, orchestration.ResultProcessorContext{StepID: "check", AgentName: advisoryTool}); err == nil {
			t.Fatalf("unverified or repeated manifest accepted: %s", file)
		}
	}
	if _, err := p.prepareInput(map[string]any{"profile_id": "p", "source_commit_sha": "other"}, orchestration.ResultProcessorContext{StepID: "read", AgentName: repositoryTool}); err == nil {
		t.Fatal("foreign revision accepted")
	}
	if _, err := p.validatePlan(&orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{{AgentName: repositoryTool, Metadata: map[string]any{"capability": "create_pull_request_review"}}}}); err == nil {
		t.Fatal("write operation admitted")
	}
}

func TestRepositoryScopeRefusalDoesNotObscureCoverage(t *testing.T) {
	scan := &repositoryScan{SHA: "head", Profile: profileIdentity{ID: "profile"}, InventoryDone: true,
		Files: []scanFile{{Path: "guide.md", Disposition: "skipped"}, {Path: "app.go", Kind: "source", Disposition: "reviewed"}}}
	pass := repositoryPass{scan: scan, capabilities: map[string]string{"read-guide": "read_repository_file"}}
	params := map[string]any{"profile_id": "profile", "source_commit_sha": "head", "path": "guide.md"}
	_, err := pass.prepareInput(params, orchestration.ResultProcessorContext{StepID: "read-guide", AgentName: repositoryTool})
	if err == nil {
		t.Fatal("scope guard admitted an excluded path")
	}
	refused := orchestration.StepResult{StepID: "read-guide", AgentName: repositoryTool, Capability: "read_repository_file", Parameters: params}
	upstream := refused
	upstream.DispatchCount = 1
	unverified := refused
	unverified.StepID = "unrecognized"
	failed := orchestration.StepResult{AgentName: repositoryTool, Capability: "read_repository_file_range",
		Parameters: map[string]any{"source_commit_sha": "head", "path": "app.go"}}
	for _, tc := range []struct {
		name  string
		steps []orchestration.StepResult
		want  string
	}{
		{"host exclusion", []orchestration.StepResult{refused}, "complete"},
		{"actual tool failure", []orchestration.StepResult{upstream}, "partial"},
		{"unverified refusal", []orchestration.StepResult{unverified}, "partial"},
		{"additional failed read", []orchestration.StepResult{refused, failed}, "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execution := orchestration.ExecutionResult{Success: false, Steps: tc.steps}
			result, err := verifyAssessment(pass.sourceInput(), "review", `{"findings":[],"limitations":[]}`, &execution)
			if err != nil || result.Coverage != tc.want {
				t.Fatalf("coverage %s, gaps %v, error %v", result.Coverage, result.Gaps, err)
			}
		})
	}
}

func TestMalformedManifestNeverReachesAdvisoryProvider(t *testing.T) {
	scan := &repositoryScan{Profile: profileIdentity{ID: "p", Version: "v", Repository: "org/repo", RepositoryID: 1}, SHA: strings.Repeat("a", 40), Files: []scanFile{{Path: "pom.xml", Kind: "manifest", Disposition: "pending", BlobSHA: strings.Repeat("b", 40)}}}
	p := &repositoryPass{scan: scan, manifests: map[string]string{}, checking: map[string]bool{}, capabilities: map[string]string{"check": manifestCheck}}
	raw, _ := json.Marshal(core.ToolResponse{Success: true, Data: map[string]any{"profile_id": "p", "profile_version": "v", "repository": "org/repo", "repository_id": 1, "source_commit_sha": scan.SHA, "path": "pom.xml", "blob_sha": scan.Files[0].BlobSHA, "content_text": "<project/>", "size_bytes": 10, "content_sha256": "wrong"}})
	err := p.acceptStep(orchestration.StepResult{Success: true, AgentName: repositoryTool, Capability: "read_repository_file", Parameters: map[string]any{"path": "pom.xml"}, Response: string(raw)})
	if err == nil || len(p.manifests) != 0 {
		t.Fatal("malformed manifest was admitted")
	}
	if _, err = p.prepareInput(map[string]any{"manifest_path": "pom.xml"}, orchestration.ResultProcessorContext{StepID: "check", AgentName: advisoryTool}); err == nil {
		t.Fatal("unverified manifest became dispatchable")
	}
}

func TestPRAndFilePlansCannotDispatchAdvisoryChecks(t *testing.T) {
	ctx := context.WithValue(t.Context(), reviewContextKey{}, &sourceReview{capabilities: map[string]string{}})
	_, err := (reviewScope{}).AfterPlanning(ctx, nil, &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{{AgentName: advisoryTool, Metadata: map[string]any{"capability": manifestCheck}}}})
	if err == nil {
		t.Fatal("repository-only capability escaped into source review")
	}
}

func TestInventoryPaginationUsesProviderDefaults(t *testing.T) {
	for _, cursor := range []string{"", "saved-cursor"} {
		p := &repositoryPass{scan: &repositoryScan{Profile: profileIdentity{ID: "p"}, SHA: "sha", Cursor: cursor}, capabilities: map[string]string{"inventory": repositoryInventory}}
		params, err := p.prepareInput(map[string]any{"profile_id": "p", "source_commit_sha": "sha", "cursor": cursor, "page_size": 1000}, orchestration.ResultProcessorContext{StepID: "inventory", AgentName: repositoryTool})
		if err != nil || params["cursor"] != cursor {
			t.Fatalf("inventory cursor lost: %v %v", params, err)
		}
		if _, supplied := params["page_size"]; supplied {
			t.Fatal("model page size overrides the provider default or saved cursor")
		}
	}
}

func TestFilenameNavigationCannotReplacePinnedInventory(t *testing.T) {
	p := &repositoryPass{scan: &repositoryScan{Profile: profileIdentity{ID: "p"}, SHA: "sha", InventoryDone: true, Files: []scanFile{{Path: "orders.go", Kind: "source", Disposition: "pending"}}}, capabilities: map[string]string{}, save: func() error { return nil }}
	plan := &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{
		{StepID: "go", AgentName: repositoryTool, Metadata: map[string]any{"capability": repositoryInventory}},
		{StepID: "xml", AgentName: repositoryTool, Metadata: map[string]any{"capability": repositoryInventory}},
	}}
	if _, err := p.validatePlan(plan); err != nil {
		t.Fatalf("independent source navigation rejected: %v", err)
	}
	params, err := p.prepareInput(map[string]any{"profile_id": "p", "source_commit_sha": "sha", "name_pattern": "*.go", "page_size": 1000}, orchestration.ResultProcessorContext{StepID: "go", AgentName: repositoryTool})
	if err != nil || params["name_pattern"] != "*.go" {
		t.Fatalf("filtered navigation rejected: %v %v", params, err)
	}
	result := orchestration.StepResult{Success: true, AgentName: repositoryTool, Parameters: params, Response: `{"success":true,"data":{"files":[{"path":"other.go"}]}}`}
	p.recordStep(t.Context(), plan.Steps[0], result)
	if p.err != nil || len(p.scan.Files) != 1 || p.scan.Files[0].Path != "orders.go" {
		t.Fatalf("navigation replaced the pinned inventory: %+v %v", p.scan.Files, p.err)
	}
	if len(p.steps) != 1 || p.steps[0].Capability != repositoryInventory {
		t.Fatal("navigation receipt was not retained for assessment verification")
	}
	p.scan.InventoryDone = false
	if _, err := p.validatePlan(plan); err == nil {
		t.Fatal("concurrent inventory pages admitted before inventory completion")
	}
}
