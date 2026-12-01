package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

func TestEarlyDependencyResumePreservesIndependentReview(t *testing.T) {
	retryAt := time.Now().Add(time.Minute)
	id := strings.Repeat("a", 64)
	run := &investigationRun{delegateDependencies: true, maxDependencyPasses: 3,
		dependencyReceiptStep: "previous-pass",
		dependencyResult:      &dependencyAssessment{ResumeID: id, RetryAt: &retryAt}}
	ctx := context.WithValue(t.Context(), investigationContextKey{}, run)
	guard := investigationPlanGuard{}
	resume := orchestration.RoutingStep{StepID: "resume", AgentName: dependencyReviewer,
		Metadata: map[string]any{"capability": dependencyCapability, "parameters": map[string]any{"resume_id": id}}}
	read := orchestration.RoutingStep{StepID: "source", AgentName: "github-repository-tool", Metadata: map[string]any{"capability": "read_repository_file"}}
	dependent, indirect := read, read
	dependent.StepID, dependent.DependsOn = "needs-resume", []string{"resume"}
	indirect.StepID, indirect.DependsOn = "indirect", []string{"needs-resume"}
	plan := &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{indirect, dependent, resume, read}}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil || len(plan.Steps) != 1 || plan.Steps[0].StepID != read.StepID || run.dependencyStep != "" {
		t.Fatalf("independent source step was lost or early resume admitted: %+v %v", plan.Steps, err)
	}
	plan.Steps, plan.Terminal = []orchestration.RoutingStep{resume}, new(false)
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil || len(plan.Steps) != 0 || !*plan.Terminal {
		t.Fatalf("resume-only phase did not finish with the saved evidence: %+v %v", plan, err)
	}
	referenced := resume
	referenced.ImplicitDeps = []string{"previous-pass"}
	referenced.Metadata = map[string]any{"capability": dependencyCapability, "parameters": map[string]any{"resume_id": "{{previous-pass.response.data.resume_id}}"}}
	plan.Steps = []orchestration.RoutingStep{referenced, read}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil || len(plan.Steps) != 1 || plan.Steps[0].StepID != read.StepID {
		t.Fatalf("a reference to the saved resume ID blocked source work: %+v %v", plan.Steps, err)
	}
	foreign := resume
	foreign.Metadata = map[string]any{"capability": dependencyCapability, "parameters": map[string]any{"resume_id": "foreign"}}
	plan.Steps = []orchestration.RoutingStep{foreign}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err == nil {
		t.Fatal("foreign resume was treated as an admitted cooldown")
	}
	retryAt = time.Now().Add(-time.Second)
	plan.Steps = []orchestration.RoutingStep{resume}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil || run.dependencyStep != "resume" {
		t.Fatalf("eligible resume was not admitted: %v", err)
	}
}

func TestPublishedDraftKeepsIntroducedAdvisoryDetails(t *testing.T) {
	result := ReviewTaskResult{Status: "partial", DependencyReports: []DependencyReport{{Path: "pom.xml",
		Counts: map[string]int{"introduced": 1, "pre_existing": 1}, Changes: []DependencyChange{
			{Component: "org.example:new", Version: "1.0", IDs: []string{"TEST-new"}, Fixed: "1.1", Change: "introduced"},
			{Component: "org.example:existing", IDs: []string{"TEST-old"}, Change: "pre_existing"},
		}}}}
	low := DependencyReport{Path: "earlier/pom.xml"}
	for i := range 10 {
		low.Changes = append(low.Changes, DependencyChange{
			Component: "org.example:low", Version: "1.0", Severity: "LOW", IDs: []string{fmt.Sprintf("TEST-low-%02d", i)}, Change: "introduced",
		})
	}
	result.DependencyReports[0].Changes[0].Severity = "critical"
	result.DependencyReports = append([]DependencyReport{low}, result.DependencyReports...)
	result.Summary = formatReviewSummary(result, strings.Repeat("Overview text. ", 1100))
	body := renderPublication(PRBundleManifest{}, result).Body
	for _, expect := range []string{"Partial review.", "**Critical** — `org.example:new` at `1.0` in `pom.xml`", "TEST-new", "Fixed version `1.1`",
		"**Low**", "TEST-low-08", "1 more introduced matches are in the retained review."} {
		if !strings.Contains(body, expect) {
			t.Errorf("GitHub-ready body omitted %q", expect)
		}
	}
	if strings.Contains(body, "TEST-old") || strings.Contains(body, "TEST-low-09") || strings.Index(body, "TEST-new") > strings.Index(body, "TEST-low-00") {
		t.Fatal("the body must list the most severe introduced advisories first")
	}
	slices.Reverse(result.DependencyReports)
	slices.Reverse(result.DependencyReports[1].Changes)
	result.Summary = formatReviewSummary(result, strings.Repeat("Overview text. ", 1100))
	if renderPublication(PRBundleManifest{}, result).Body != body {
		t.Fatal("advisory rendering changed after reordering equivalent evidence")
	}
}

func TestDependencyDelegationRetainsLatestPinnedReceipt(t *testing.T) {
	run := &investigationRun{delegateDependencies: true, bundle: PRBundleManifest{Owner: "org", Repo: "repo", PullNumber: 3, HeadSHA: strings.Repeat("a", 40), MergeBaseSHA: strings.Repeat("b", 40), Profile: RepositoryProfile{ID: "p", Version: "v"}}}
	run.dependencyStep = "model-initial"
	id := strings.Repeat("c", 64)
	result := dependencyAssessment{RequestID: "child1", ScanID: id, ResumeID: id, Revision: 1, Repository: "org/repo", ProfileID: "p", ProfileVersion: "v", SHA: run.bundle.HeadSHA, BaseSHA: run.bundle.MergeBaseSHA, Coverage: "partial", Comparisons: []dependencyComparison{}}
	raw, _ := json.Marshal(map[string]any{"success": true, "data": result})
	run.captureDependencies(orchestration.StepResult{StepID: run.dependencyStep, AgentName: dependencyReviewer, Capability: dependencyCapability, Success: true, Response: string(raw)})
	if run.dependencyArguments()["resume_id"] != id {
		t.Fatal("continuation did not reuse exact scan")
	}
	run.dependencyStep = "model-resume"
	result.SHA = strings.Repeat("d", 40)
	result.Revision = 2
	raw, _ = json.Marshal(map[string]any{"success": true, "data": result})
	run.captureDependencies(orchestration.StepResult{StepID: run.dependencyStep, AgentName: dependencyReviewer, Capability: dependencyCapability, Success: true, Response: string(raw)})
	if run.dependencyResult.Revision != 1 {
		t.Fatal("retargeted receipt replaced pinned result")
	}
}

func TestSpecialistComparisonsSurviveDeclarationChangesAndRenames(t *testing.T) {
	head := json.RawMessage(`{"complete":true,"findings":[],"source":"head"}`)
	base := json.RawMessage(`{"complete":true,"findings":[],"source":"base"}`)
	run := &investigationRun{dependencyResult: &dependencyAssessment{Comparisons: []dependencyComparison{
		{Path: "package-lock.json", Head: head, Base: base},
		{Path: "new/go.mod", Head: head},
		{Path: "old/go.mod", Base: base},
	}}}
	bundle := PRBundleManifest{ChangedFiles: []ChangedFileEntry{
		{Path: "package.json", Status: "modified"},
		{Path: "new/go.mod", PreviousPath: "old/go.mod", Status: "renamed"},
	}}
	reports := reportsFromInvestigations(bundle, []*investigationRun{run})
	if len(reports) != 2 || reports[0].Path != "new/go.mod" || string(reports[0].Base) != string(base) || string(reports[0].Head) != string(head) || reports[1].Path != "package-lock.json" {
		t.Fatalf("lost or mispaired specialist evidence: %+v", reports)
	}
	for _, report := range reports {
		if dependencyCoverageIncomplete(report) {
			t.Fatalf("complete specialist evidence was downgraded: %+v", report)
		}
	}
}

func TestDependencyCoveragePreservesSpecialistEvidenceOnBothRevisions(t *testing.T) {
	complete := json.RawMessage(`{"complete":true,"findings":[]}`)
	absence := json.RawMessage(`{"complete":true,"findings":[],"source":"verified_inventory","components_checked":0}`)
	pom := json.RawMessage(`{"complete":false,"advisory_checks_complete":true,"findings":[]}`)
	for _, test := range []struct {
		name, status string
		comparison   dependencyComparison
		partial      bool
	}{
		{"SBOM companion", "modified", dependencyComparison{Path: "pom.xml", Head: pom, Base: pom, HeadScope: "matching_sbom", BaseScope: "matching_sbom"}, false},
		{"added", "added", dependencyComparison{Path: "package-lock.json", Head: complete, Base: absence}, false},
		{"removed", "removed", dependencyComparison{Path: "package-lock.json", Head: absence, Base: complete}, false},
		{"unverified absence", "added", dependencyComparison{Path: "package-lock.json", Head: complete, Base: complete}, true},
		{"unchecked companion", "modified", dependencyComparison{Path: "pom.xml", Head: pom, Base: pom, HeadScope: "matching_sbom"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			bundle := PRBundleManifest{ChangedFiles: []ChangedFileEntry{{Path: test.comparison.Path, Status: test.status}}}
			run := &investigationRun{dependencyResult: &dependencyAssessment{Comparisons: []dependencyComparison{test.comparison}}}
			reports := reportsFromInvestigations(bundle, []*investigationRun{run})
			if len(reports) != 1 || dependencyCoverageIncomplete(reports[0]) != test.partial {
				t.Fatalf("unexpected coverage: %+v", reports)
			}
		})
	}
}

func TestDependencySpecialistWireBaselineSurvivesPRRendering(t *testing.T) {
	run := &investigationRun{delegateDependencies: true, dependencyStep: "dependency-review-1", bundle: PRBundleManifest{Owner: "org", Repo: "repo", HeadSHA: strings.Repeat("a", 40), MergeBaseSHA: strings.Repeat("b", 40), Profile: RepositoryProfile{ID: "p", Version: "v"}}}
	// Literal public JSON prevents a shared test struct from hiding a wire-name
	// mismatch between the independently deployed specialist and coordinator.
	response := `{"success":true,"data":{"request_id":"child","scan_id":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","report_revision":1,"repository":"org/repo","profile_id":"p","profile_version":"v","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","merge_base_sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","coverage":"complete","comparisons":[{"path":"new/go.mod","base_path":"old/go.mod","head":{"complete":true,"findings":[],"source":"head"},"base":{"complete":true,"findings":[],"source":"baseline"}}]}}`
	run.captureDependencies(orchestration.StepResult{StepID: run.dependencyStep, AgentName: dependencyReviewer, Capability: dependencyCapability, Success: true, Response: response})
	if run.dependencyResult == nil {
		t.Fatal("valid specialist receipt rejected")
	}
	run.bundle.ChangedFiles = []ChangedFileEntry{{Path: "new/go.mod", PreviousPath: "old/go.mod", Status: "renamed"}}
	reports := reportsFromInvestigations(run.bundle, []*investigationRun{run})
	if len(reports) != 1 || !strings.Contains(string(reports[0].Base), "baseline") || len(reports[0].Limitations) != 0 {
		t.Fatalf("lost wire baseline or duplicated renamed pair: %+v", reports)
	}
}

type dependencyCoordinatorAI struct {
	calls, planningCalls int
	target               map[string]any
	resumeID             string
}

func (m *dependencyCoordinatorAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	m.calls++
	if m.calls < m.planningCalls {
		args := m.target
		if m.calls > 1 {
			args = map[string]any{"resume_id": m.resumeID}
		}
		steps := []map[string]any{{"step_id": fmt.Sprintf("step-%d", m.calls), "agent_name": dependencyReviewer, "namespace": "default", "instruction": "Check pinned dependency evidence", "metadata": map[string]any{"capability": dependencyCapability, "parameters": args}}}
		wire, _ := json.Marshal(map[string]any{"plan_id": "coordinator", "terminal": false, "steps": steps})
		return &core.AIResponse{Content: string(wire)}, nil
	}
	if m.calls == m.planningCalls {
		return &core.AIResponse{Content: `{"plan_id":"coordinator","terminal":true,"steps":[]}`}, nil
	}
	return &core.AIResponse{Content: `{"findings":[]}`}, nil
}

func TestManagedPRInvestigationDelegatesAndResumesDependencyReview(t *testing.T) {
	t.Run("completes within budget", func(t *testing.T) { exerciseManagedDependencyContinuation(t, 2, false) })
	t.Run("retains work at budget", func(t *testing.T) { exerciseManagedDependencyContinuation(t, 3, true) })
}

func exerciseManagedDependencyContinuation(t *testing.T, expectedPasses int, pending bool) {
	t.Helper()
	head, base, scan := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64)
	calls := 0
	capability := core.Capability{Name: dependencyCapability, Type: core.CapabilityOrchestrator, Endpoint: "/review"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			_ = json.NewEncoder(w).Encode([]core.Capability{capability})
			return
		}
		if r.URL.Path != "/review" {
			t.Errorf("unexpected dispatch: %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		calls++
		var params map[string]any
		_ = json.NewDecoder(r.Body).Decode(&params)
		if wrapped, ok := params["data"].(map[string]any); ok {
			params = wrapped
		}
		if calls == 1 && (params["head_sha"] != head || params["merge_base_sha"] != base || params["owner"] != "org" || params["repo"] != "repo") {
			t.Errorf("unpinned delegation: %+v", params)
		}
		if calls > 1 && (len(params) != 1 || params["resume_id"] != scan) {
			t.Errorf("continuation retargeted: %+v", params)
		}
		result := dependencyAssessment{RequestID: fmt.Sprintf("child-%d", calls), ScanID: scan, Revision: uint64(calls), Repository: "org/repo", ProfileID: "p", ProfileVersion: "v", SHA: head, BaseSHA: base, Coverage: "complete", Comparisons: []dependencyComparison{{Path: "go.mod", Head: json.RawMessage(`{"complete":true,"findings":[]}`), Base: json.RawMessage(`{"complete":true,"findings":[]}`)}}}
		if pending || calls < expectedPasses {
			result.ResumeID, result.Coverage = scan, "partial"
			result.Counts = map[string]int{"reviewed": calls, "pending": expectedPasses + 1 - calls}
			result.Gaps = []SkippedFile{{Path: "go.mod", Reason: "Dependency check pending at " + head + "."}}
		}
		_ = json.NewEncoder(w).Encode(core.ToolResponse{Success: true, Data: result})
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(endpoint.Port())
	discovery := core.NewMockDiscovery()
	config := testConfig()
	_ = discovery.Register(t.Context(), &core.ServiceInfo{ID: dependencyReviewer, Name: dependencyReviewer, Type: core.ComponentTypeAgent, Address: endpoint.Hostname(), Port: port, Health: core.HealthHealthy, Metadata: map[string]any{"namespace": config.Namespace}, Capabilities: []core.Capability{capability}})
	model := &dependencyCoordinatorAI{planningCalls: expectedPasses + 1, resumeID: scan, target: map[string]any{"owner": "org", "repo": "repo", "pull_number": 3, "profile_id": "p", "head_sha": head, "merge_base_sha": base}}
	agent := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: config}
	agent.AI, agent.Discovery = model, discovery
	initializeFixtureOrchestrator(t, agent, true)
	run := &investigationRun{delegateDependencies: true, maxDependencyPasses: 3, mode: "review", callBudget: &modelCallBudget{}, bundle: PRBundleManifest{Owner: "org", Repo: "repo", PullNumber: 3, HeadSHA: head, MergeBaseSHA: base, Profile: RepositoryProfile{ID: "p", Version: "v"}}}
	_, err := agent.investigate(t.Context(), run, "Review pinned dependency changes")
	if err != nil || calls != expectedPasses || model.calls != expectedPasses+2 || run.dependencyResult == nil || run.dependencyResult.Revision != uint64(expectedPasses) || run.executionID == "" {
		t.Fatalf("delegated run failed: err=%v calls=%d model=%d result=%+v", err, calls, model.calls, run.dependencyResult)
	}
	if pending {
		if run.dependencyResult.ResumeID != scan || run.dependencyResult.Coverage != "partial" || len(run.dependencyResult.Gaps) != 1 || run.dependencyResult.Gaps[0].Path != "go.mod" {
			t.Fatalf("budget exhaustion lost remaining work: %+v", run.dependencyResult)
		}
	} else if run.dependencyResult.ResumeID != "" || run.dependencyResult.Coverage != "complete" {
		t.Fatalf("completed comparison retained pending work: %+v", run.dependencyResult)
	}
}
