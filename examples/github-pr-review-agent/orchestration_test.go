package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

type fixtureReviewSkillRegistry struct{ manifest orchestration.SkillManifest }

type unavailableReviewSkillRegistry struct{ fixtureReviewSkillRegistry }

func (unavailableReviewSkillRegistry) ResolveCandidates(context.Context, []orchestration.SkillCandidateRequest) ([]orchestration.SkillCandidate, error) {
	return nil, fmt.Errorf("required skill registry unavailable")
}

func TestMissingRequiredReviewSkillStopsBeforeModel(t *testing.T) {
	model := &discussionAI{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: testConfig()}
	a.AI = model
	a.Discovery = fixtureDiscovery{service: &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Capabilities: []core.Capability{{Name: "read_repository_file", Endpoint: "/read"}}}}
	c := orchestration.NewDefaultOrchestratorConfig()
	if err := configureReviewOrchestrator(c, a.Config); err != nil {
		t.Fatal(err)
	}
	orchestration.WithSkills(reviewSkills())(c)
	orchestration.WithSkillRegistry(unavailableReviewSkillRegistry{})(c)
	a.orchConfig = c
	if err := a.initializeOrchestrator(t.Context(), a.GetDiscovery()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.closeOrchestration() })
	_, err := a.investigate(t.Context(), &investigationRun{initial: "initial source", callBudget: &modelCallBudget{}}, "Review this PR")
	if err == nil || model.calls != 0 {
		t.Fatalf("required skill failed open: %v model calls=%d", err, model.calls)
	}
}

func (r fixtureReviewSkillRegistry) ListMetadata(context.Context, orchestration.SkillMetadataFilter) ([]orchestration.SkillMetadata, error) {
	return []orchestration.SkillMetadata{r.metadata()}, nil
}

type investigativeFixtureAI struct {
	t            *testing.T
	calls        int
	head, source string
}

func (f *investigativeFixtureAI) GenerateResponse(_ context.Context, prompt string, _ *core.AIOptions) (*core.AIResponse, error) {
	f.calls++
	if strings.Contains(prompt, "reply_to_pull_request_comment") {
		f.t.Fatal("write capability leaked into investigation catalog")
	}
	step := func(id, capability string, params map[string]any, terminal bool) string {
		data, _ := json.Marshal(map[string]any{"plan_id": id, "terminal": terminal, "steps": []map[string]any{{"step_id": id, "agent_name": "github-repository-tool", "namespace": "default", "instruction": "Inspect supporting evidence", "metadata": map[string]any{"capability": capability, "parameters": params}}}})
		return string(data)
	}
	params := map[string]any{"profile_id": "p", "source_commit_sha": f.head}
	switch f.calls {
	case 1:
		if !strings.Contains(prompt, "Choose the investigation") {
			f.t.Fatal("required review skill was not projected into planning")
		}
		params["path"] = "caller.go"
		return &core.AIResponse{Content: step("read-caller", "read_repository_file", params, false)}, nil
	case 2:
		if !strings.Contains(prompt, "SOURCE_TAIL_MUST_REMAIN_VISIBLE") {
			f.t.Fatal("continuation shortened actual source")
		}
		params["query"] = "retry"
		return &core.AIResponse{Content: step("search-callers", "search_repository_text", params, true)}, nil
	case 3:
		if !strings.Contains(prompt, "SOURCE_TAIL_MUST_REMAIN_VISIBLE") || !strings.Contains(prompt, "host requested mode") {
			f.t.Fatal("synthesis lost source or required skill")
		}
		return &core.AIResponse{Content: `{"findings":[{"severity":"warning","path":"caller.go","line":2,"side":"RIGHT","claim":"Documented retry maximum is rejected","evidence":"if retries >= 100","suggestion":"Allow the documented maximum","confidence":0.9}]}`}, nil
	default:
		return nil, fmt.Errorf("unexpected model call %d", f.calls)
	}
}

func TestManagedInvestigationChoosesReadsContinuesAndVerifiesUnchangedSource(t *testing.T) {
	head := strings.Repeat("a", 40)
	source := "package caller\nif retries >= 100 { return }\n" + strings.Repeat("// supporting source\n", 40) + "// SOURCE_TAIL_MUST_REMAIN_VISIBLE\n"
	var reads, searches, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/capabilities" {
			_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "read_repository_file", "type": "tool", "endpoint": "/read"}, {"name": "search_repository_text", "type": "tool", "endpoint": "/search"}, {"name": "reply_to_pull_request_comment", "type": "tool", "endpoint": "/write"}})
			return
		}
		var params map[string]any
		_ = json.NewDecoder(r.Body).Decode(&params)
		if data, ok := params["data"].(map[string]any); ok {
			params = data
		}
		var data any
		switch r.URL.Path {
		case "/read":
			reads.Add(1)
			if params["profile_id"] != "p" || params["source_commit_sha"] != head || params["path"] != "caller.go" {
				t.Errorf("unpinned read: %+v", params)
			}
			data = map[string]any{"profile_id": "p", "profile_version": "v", "path": "caller.go", "source_commit_sha": head, "content_text": source, "size_bytes": len(source)}
		case "/search":
			searches.Add(1)
			data = map[string]any{"matches": []any{}, "complete": true}
		case "/write":
			writes.Add(1)
			w.WriteHeader(403)
			return
		default:
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	var port int
	_, _ = fmt.Sscanf(u.Port(), "%d", &port)
	svc := &core.ServiceInfo{Name: "github-repository-tool", Address: u.Hostname(), Port: port, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "read_repository_file", Endpoint: "/read", Type: core.CapabilityTool}, {Name: "search_repository_text", Endpoint: "/search", Type: core.CapabilityTool}, {Name: "reply_to_pull_request_comment", Endpoint: "/write", Type: core.CapabilityTool}}}
	model := &investigativeFixtureAI{t: t, head: head, source: source}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: testConfig()}
	a.AI = model
	a.Discovery = fixtureDiscovery{service: svc}
	initializeFixtureOrchestrator(t, a, true)
	store := &reviewSkillEvidenceStore{NoOpExecutionStore: orchestration.NewNoOpExecutionStore(), done: make(chan struct{})}
	a.GetOrchestrator().SetExecutionStore(store)
	bundle := PRBundleManifest{Profile: RepositoryProfile{ID: "p", Version: "v", Repository: "owner/repo"}, HeadSHA: head, MergeBaseSHA: strings.Repeat("b", 40)}
	run := &investigationRun{bundle: bundle, mode: "review", initial: "Review initial changed.go source; inspect supporting caller.go if needed.", callBudget: &modelCallBudget{}}
	text, err := a.investigate(t.Context(), run, "Investigate the pinned PR and return findings JSON.")
	if err != nil {
		t.Fatal(err)
	}
	findings, err := parseFindings(text)
	if err != nil {
		t.Fatal(err)
	}
	findings, gaps := run.validateObserved(findings)
	if len(gaps) != 0 {
		t.Fatal(gaps)
	}
	verified, rejections := verifyEvidence(run.evidenceBundle(), findings)
	if len(verified) != 1 || verified[0].Inline || len(rejections) != 0 || reads.Load() != 1 || searches.Load() != 1 || writes.Load() != 0 || model.calls != 3 || run.executionID == "" {
		t.Fatalf("orchestrated investigation contract: verified=%+v gaps=%+v reads=%d searches=%d writes=%d models=%d id=%s", verified, rejections, reads.Load(), searches.Load(), writes.Load(), model.calls, run.executionID)
	}
	select {
	case <-store.done:
	case <-time.After(time.Second):
		t.Fatal("terminal execution/skill evidence was not persisted")
	}
	store.mu.Lock()
	var stored orchestration.StoredExecution
	err = json.Unmarshal(store.last, &stored)
	store.mu.Unlock()
	if err != nil || stored.RequestID != run.executionID || stored.Skills == nil || len(stored.Skills.Candidates) != 1 {
		t.Fatalf("missing stored skill evidence: %+v %v", stored.Skills, err)
	}
	candidate := stored.Skills.Candidates[0]
	if candidate.Ref.Namespace != "code-review" || candidate.Ref.Name != "pr-review-investigation" || !candidate.Required || candidate.Resolved == nil || candidate.Resolved.Version != 1 || candidate.Resolved.ManifestHash == "" {
		t.Fatalf("skill identity/version/integrity was not pinned: %+v", candidate)
	}
	boundaries := map[orchestration.SkillPromptBoundary]bool{}
	for _, projection := range stored.Skills.Projections {
		if projection.TotalTokens > 0 && len(projection.SkillRefs) == 1 {
			boundaries[projection.Boundary] = true
		}
	}
	if !boundaries[orchestration.SkillBoundaryInitialPlanning] || !boundaries[orchestration.SkillBoundaryContinuation] || !boundaries[orchestration.SkillBoundarySynthesis] {
		t.Fatalf("missing multi-phase skill projections: %+v", stored.Skills.Projections)
	}
	bodyFree, _ := json.Marshal(stored.Skills)
	if strings.Contains(string(bodyFree), "Choose the investigation") || strings.Contains(string(bodyFree), "SOURCE_TAIL_MUST_REMAIN_VISIBLE") {
		t.Fatal("stored skill lifecycle evidence contains instructions or source")
	}
}

func TestInvestigationRejectsWritesAndUnpinnedParameters(t *testing.T) {
	run := &investigationRun{bundle: PRBundleManifest{Profile: RepositoryProfile{ID: "p"}, HeadSHA: "head", MergeBaseSHA: "base"}, callBudget: &modelCallBudget{}}
	ctx := context.WithValue(t.Context(), investigationContextKey{}, run)
	guard := investigationPlanGuard{}
	for _, step := range []orchestration.RoutingStep{{AgentName: "devops-chat-agent", Metadata: map[string]any{"capability": "devops_operations"}}, {AgentName: "github-repository-tool", Metadata: map[string]any{"capability": "reply_to_pull_request_comment"}}} {
		if _, err := guard.AfterPlanning(ctx, nil, &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{step}}); err == nil {
			t.Fatal("unsafe plan admitted")
		}
	}
	input := investigationInputGuard{config: testConfig()}
	for _, params := range []map[string]any{{"profile_id": "other", "source_commit_sha": "head"}, {"profile_id": "p", "source_commit_sha": "moving-branch"}} {
		if _, err := input.ProcessInput(ctx, params, orchestration.ResultProcessorContext{AgentName: "github-repository-tool"}); err == nil {
			t.Fatal("unpinned resolved input admitted")
		}
	}
	if _, err := input.ProcessInput(ctx, map[string]any{"manifest_path": "go.mod", "manifest_type": "go.mod", "manifest_text": "invented manifest"}, orchestration.ResultProcessorContext{AgentName: "dependency-advisory-tool"}); err == nil {
		t.Fatal("unobserved manifest admitted")
	}
}

func TestInvestigationRoutingLabelCannotWidenDiscoveredNamespace(t *testing.T) {
	const namespace = "truvag3-examples"
	run := &investigationRun{}
	ctx := context.WithValue(t.Context(), investigationContextKey{}, run)
	guard := investigationPlanGuard{namespace: namespace}
	for _, label := range []string{"", "default", namespace} {
		plan := &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{{StepID: "read", AgentName: "github-repository-tool", Namespace: label, Metadata: map[string]any{"capability": "read_repository_file"}}}}
		if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil {
			t.Fatalf("native routing label %q refused: %v", label, err)
		}
		plan.Steps[0].Namespace = "foreign-namespace"
		if _, err := guard.AfterPlanning(ctx, nil, plan); err == nil {
			t.Fatal("foreign routing namespace admitted")
		}
	}
	services := []*core.ServiceInfo{
		{Name: "github-repository-tool", Metadata: map[string]any{"namespace": namespace}, Capabilities: []core.Capability{{Name: "read_repository_file"}}},
		{Name: "github-repository-tool", Metadata: map[string]any{"namespace": "default"}, Capabilities: []core.Capability{{Name: "read_repository_file"}}},
	}
	if got := filterInvestigationServices(services, namespace); len(got) != 1 || got[0].Metadata["namespace"] != namespace {
		t.Fatalf("routing label widened actual discovered service scope: %+v", got)
	}
}

func TestQueuedInvestigationPreservesCallerAndEnforcesModelBudget(t *testing.T) {
	parent := core.IncomingCall{RequestID: "parent", StepID: "step-7", OriginalRequestID: "root"}
	ctx, err := core.WithIncomingCall(t.Context(), parent)
	if err != nil {
		t.Fatal(err)
	}
	input := map[string]any{}
	captureTaskParent(ctx, input)
	restored, err := restoreTaskParent(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := core.IncomingCallFromContext(restored); !ok || got != parent {
		t.Fatalf("queued parent lost: %+v", got)
	}
	config := testConfig()
	config.MaxModelCalls = 1
	model := &discussionAI{}
	client := reviewModelClient{client: model, config: config}
	run := &investigationRun{callBudget: &modelCallBudget{}}
	ctx = context.WithValue(t.Context(), investigationContextKey{}, run)
	if _, err := client.GenerateResponse(ctx, "bounded prompt", &core.AIOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GenerateResponse(ctx, "bounded prompt", &core.AIOptions{}); err == nil || model.calls != 1 {
		t.Fatal("per-task model budget exceeded")
	}
	config.ModelInputTokens = 10
	if _, err := client.GenerateResponse(ctx, strings.Repeat("x", 100), &core.AIOptions{}); err == nil || model.calls != 1 {
		t.Fatal("oversized exact source reached the model")
	}
}

func TestQueuedConversationPreservesIdentityAndHeaderRejection(t *testing.T) {
	for _, tc := range []struct {
		name, header, want string
	}{
		{"explicit header", "conversation-from-parent", "conversation-from-parent"},
		{"invalid explicit header", "invalid,header", ""},
		{"baggage fallback", "", "conversation-from-baggage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, err := telemetry.WithBaggageExact(t.Context(), "conversation_id", "conversation-from-baggage")
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
			if tc.header != "" {
				req.Header.Set("X-TruvaG3-Conversation-ID", tc.header)
			}
			input := map[string]any{}
			captureTaskParent(core.ExtractRequestContext(req.Context(), req), input)
			raw, _ := json.Marshal(input)
			var retained map[string]any
			if err := json.Unmarshal(raw, &retained); err != nil {
				t.Fatal(err)
			}
			worker := core.WithConversationID(ctx, "stale-worker-conversation")
			restored, err := restoreTaskParent(worker, retained)
			if err != nil || core.GetConversationID(restored) != tc.want {
				t.Fatalf("queued conversation: got %q, want %q: %v", core.GetConversationID(restored), tc.want, err)
			}
			if telemetry.GetBaggage(restored)["conversation_id"] != "" {
				t.Fatal("unrelated worker conversation baggage survived restoration")
			}
		})
	}
}
func (r fixtureReviewSkillRegistry) metadata() orchestration.SkillMetadata {
	return orchestration.SkillMetadata{Ref: r.manifest.Ref.Ref, DisplayName: r.manifest.DisplayName, Description: r.manifest.Description, Domains: r.manifest.Domains, PublishedVersion: r.manifest.Ref.Version, Status: orchestration.SkillPublicationPublished}
}
func (r fixtureReviewSkillRegistry) ResolveCandidates(_ context.Context, requests []orchestration.SkillCandidateRequest) ([]orchestration.SkillCandidate, error) {
	out := []orchestration.SkillCandidate{}
	for _, request := range requests {
		out = append(out, orchestration.SkillCandidate{Ref: request.Ref, RequestedVersion: request.RequestedVersion, Resolved: r.manifest.Ref, Status: orchestration.SkillCandidateResolved, Metadata: r.metadata()})
	}
	return out, nil
}
func (r fixtureReviewSkillRegistry) GetManifest(context.Context, orchestration.SkillVersionRef) (orchestration.SkillManifest, error) {
	return r.manifest, nil
}
func (r fixtureReviewSkillRegistry) GetResource(context.Context, orchestration.SkillResourceRef) (orchestration.SkillResource, error) {
	return orchestration.SkillResource{}, fmt.Errorf("fixture skill has no resource")
}

func initializeFixtureOrchestrator(t *testing.T, a *PRReviewAgent, skills bool) {
	t.Helper()
	c := orchestration.NewDefaultOrchestratorConfig()
	if err := configureReviewOrchestrator(c, a.Config); err != nil {
		t.Fatal(err)
	}
	if skills {
		data, err := os.ReadFile("skills/packages/code-review/pr-review-investigation.json")
		if err != nil {
			t.Fatal(err)
		}
		var pack orchestration.SkillPackageInput
		if err := json.Unmarshal(data, &pack); err != nil {
			t.Fatal(err)
		}
		manifest := orchestration.SkillManifest{Ref: orchestration.SkillVersionRef{Ref: orchestration.SkillRef{Namespace: "code-review", Name: "pr-review-investigation"}, Version: 1}, DisplayName: pack.DisplayName, Description: pack.Description, Domains: pack.Domains, Tags: pack.Tags, PlanningInstructions: pack.PlanningInstructions, ResponseInstructions: pack.ResponseInstructions, ToolHints: pack.ToolHints}
		hash, err := orchestration.ComputeSkillManifestHash(manifest)
		if err != nil {
			t.Fatal(err)
		}
		manifest.Ref.ManifestHash = hash
		orchestration.WithSkills(reviewSkills())(c)
		orchestration.WithSkillRegistry(fixtureReviewSkillRegistry{manifest})(c)
	}
	a.orchConfig = c
	if err := a.initializeOrchestrator(t.Context(), a.GetDiscovery()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.closeOrchestration() })
}

type budgetTestClient struct{ calls int }

func (m *budgetTestClient) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	m.calls++
	return &core.AIResponse{}, nil
}

func TestReviewModelCallBudgetAllowsInvestigationAndSummary(t *testing.T) {
	const setting = "TRUVAG3_PR_REVIEW_MAX_MODEL_CALLS"
	for _, invalid := range []string{"1", "2", "3", "65"} {
		t.Setenv(setting, invalid)
		if _, err := LoadReviewConfig(); err == nil || !strings.Contains(err.Error(), setting) {
			t.Fatalf("accepted %s=%s: %v", setting, invalid, err)
		}
	}
	t.Setenv(setting, "4")
	cfg, err := LoadReviewConfig()
	if err != nil {
		t.Fatal(err)
	}
	model := &budgetTestClient{}
	client := reviewModelClient{client: model, config: cfg}
	run := &investigationRun{mode: "review", callBudget: &modelCallBudget{}}
	ctx := context.WithValue(t.Context(), investigationContextKey{}, run)
	for _, mode := range []string{"review", "review", finalSummaryMode, finalSummaryMode} {
		run.mode = mode
		if _, err := client.GenerateResponse(ctx, "bounded prompt", &core.AIOptions{}); err != nil {
			t.Fatalf("minimum budget failed in %s: %v", mode, err)
		}
	}
	if _, err := client.GenerateResponse(ctx, "bounded prompt", &core.AIOptions{}); err == nil || model.calls != 4 {
		t.Fatal("model call limit not enforced")
	}
}
