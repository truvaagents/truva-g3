package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

func TestSecurityReportUsesStoredReceiptsTogether(t *testing.T) {
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	hook := securityReportHook{}
	steps := []orchestration.StepResult{
		{AgentName: "dependency-advisory-tool", Capability: "check_manifest_advisories", Success: true,
			Response: `{"success":true,"data":{"manifest_path":"pom.xml","source":"osv.dev","components_checked":3,"components_skipped":[{"name":"h2","reason":"inherited version"}],"finding_count":0,"findings":[]}}`},
		{AgentName: "security-review-agent", Capability: "review_repository_file_security", Success: true,
			Response: `{"success":true,"data":{"repository":"truvaagents/webappmedia","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","path":"Application.java","coverage":"complete","request_id":"this-run","findings":[]}}`},
	}
	if err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps}); err != nil {
		t.Fatal(err)
	}
	content, err := hook.AfterSynthesis(ctx, nil, "The POM wasn't checked and the source review was in an earlier run.")
	if err != nil || !state.hold.Load() || content != state.text {
		t.Fatalf("report was not retained: %q %v", content, err)
	}
	for _, want := range []string{"3 checked, 1 skipped", "File reviewed in this run", "this-run"} {
		if !strings.Contains(content, want) {
			t.Errorf("report missing %q: %s", want, content)
		}
	}
	if strings.Contains(content, "earlier run") {
		t.Fatalf("uncorroborated synthesis reached report: %s", content)
	}
}

type repoReviewFixtureModel struct {
	sseFixtureAI
	mixed          bool
	streamedPrompt string
}

func (m *repoReviewFixtureModel) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	steps := []orchestration.RoutingStep{{StepID: "scan", AgentName: "security-review-agent", Namespace: "default", Instruction: "Review organization repo", Metadata: map[string]any{"capability": "review_repository_security", "parameters": map[string]string{"owner": "truvaagents", "repo": "webappmedia"}}}}
	if m.mixed {
		steps = append(steps, orchestration.RoutingStep{StepID: "files", AgentName: "github-repository-tool", Namespace: "default", Instruction: "List changed files", Metadata: map[string]any{"capability": "get_pull_request_changes", "parameters": map[string]any{}}})
	}
	raw, err := json.Marshal(orchestration.RoutingPlan{Steps: steps, Terminal: new(true)})
	return &core.AIResponse{Content: string(raw)}, err
}

func (m *repoReviewFixtureModel) StreamResponse(ctx context.Context, prompt string, opts *core.AIOptions, callback core.StreamCallback) (*core.AIResponse, error) {
	m.streamedPrompt = prompt
	return m.sseFixtureAI.StreamResponse(ctx, prompt, opts, callback)
}

func TestSecurityReportStreamsTheSameTextWrittenToHistory(t *testing.T) {
	t.Run("pure report", func(t *testing.T) { verifyReportStream(t, false, false) })
	t.Run("mixed request", func(t *testing.T) { verifyReportStream(t, true, false) })
	t.Run("mixed model candidate", func(t *testing.T) { verifyReportStream(t, true, true) })
}

func TestReviewCandidateUsesVerifiedSnapshotAndHoldsRejectedAnswer(t *testing.T) {
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	raw := `{"success":true,"data":{"repository":"truvaagents/webappmedia","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","path":"Application.java","coverage":"complete","request_id":"current-child","findings":[]}}`
	step := orchestration.StepResult{StepID: "current", AgentName: "security-review-agent", Capability: "review_repository_file_security", Success: true, Response: raw}
	hook := securityReportHook{modelSummary: true}
	if err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: []orchestration.StepResult{step}}); err != nil {
		t.Fatal(err)
	}
	processor := chatReviewSnapshotProcessor{fallback: orchestration.NewStructuralTrimmer(nil, nil)}
	request := &core.AIRequest{Purpose: "synthesis", Prompt: processor.ProcessForPrompt(ctx, raw, 64, orchestration.ResultProcessorContext{StepID: step.StepID})}
	if candidate, err := reviewSynthesisCandidate(ctx, request); !candidate || err == nil {
		t.Fatal("synthesis dispatched without the snapshot")
	}
	if out, err := hook.AfterSynthesis(ctx, nil, "unverified narrative"); err != nil || state.accepted || strings.Contains(out, "unverified narrative") {
		t.Fatalf("unverified report accepted: %q %v", out, err)
	}
	request.Prompt = processor.ProcessForPrompt(ctx, raw, len(raw), orchestration.ResultProcessorContext{StepID: step.StepID})
	if candidate, err := reviewSynthesisCandidate(ctx, request); !candidate || err != nil || !strings.Contains(request.Prompt, "current-child") {
		t.Fatalf("candidate lost current child evidence: %v", err)
	}
	encoded, err := json.Marshal(request.Prompt)
	if err != nil {
		t.Fatal(err)
	}
	request.Prompt = "<agent_responses>\n" + string(encoded) + "\n</agent_responses>"
	if candidate, err := reviewSynthesisCandidate(ctx, request); !candidate || err != nil {
		t.Fatalf("candidate rejected a skill-encoded receipt: %v", err)
	}
	request.Prompt = "<agent_responses></agent_responses>"
	if candidate, err := reviewSynthesisCandidate(ctx, request); !candidate || err == nil {
		t.Fatal("candidate accepted a prompt with no review receipt")
	}
	const answer = "The current file review completed without findings."
	if out, err := hook.AfterSynthesis(ctx, nil, answer); err != nil || !state.accepted || out != answer || state.text != out {
		t.Fatalf("accepted model answer changed before delivery: %q %v", out, err)
	}
}

func TestReviewCandidateUsesSeparateSlotsForCurrentSpecialists(t *testing.T) {
	const dependency = `{"success":true,"data":{"manifest_path":"pom.xml","source":"osv.dev","components_checked":3,"components_skipped":[],"finding_count":0,"findings":[]}}`
	const source = `{"success":true,"data":{"repository":"org/repo","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","path":"service.go","coverage":"complete","request_id":"current-child","findings":[]}}`
	steps := []orchestration.StepResult{
		{StepID: "dependency", AgentName: "dependency-advisory-tool", Capability: "check_manifest_advisories", Success: true, Response: dependency},
		{StepID: "source", AgentName: "security-review-agent", Capability: "review_repository_file_security", Success: true, Response: source},
	}
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	if err := (securityReportHook{modelSummary: true}).AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps}); err != nil {
		t.Fatal(err)
	}
	processor := chatReviewSnapshotProcessor{fallback: orchestration.NewStructuralTrimmer(nil, nil)}
	var prompt strings.Builder
	for index, step := range steps {
		slot := len(state.snapshots[step.StepID])
		prompt.WriteString(processor.ProcessForPrompt(ctx, step.Response, slot, orchestration.ResultProcessorContext{StepID: step.StepID}))
		_, err := reviewSynthesisCandidate(ctx, &core.AIRequest{Purpose: "synthesis", Prompt: prompt.String()})
		if (err == nil) != (index == len(steps)-1) {
			t.Fatalf("dispatch decision with %d projected receipts: %v", index+1, err)
		}
	}
	if !strings.Contains(prompt.String(), "current-child") || !strings.Contains(prompt.String(), `"components_checked":3`) {
		t.Fatal("snapshot omitted one specialist's current evidence")
	}
}

func verifyReportStream(t *testing.T, mixed, candidate bool) {
	t.Helper()
	agent, session, logger := newSSEAgentFixture(t, &sseFixtureAI{})
	capability := core.Capability{Name: "review_repository_security", Endpoint: "/scan", Type: core.CapabilityOrchestrator}
	files := core.Capability{Name: "get_pull_request_changes", Endpoint: "/files", Type: core.CapabilityTool}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode([]core.Capability{capability, files})
		case "/files":
			_, _ = w.Write([]byte(`{"success":true,"data":{"files":[{"path":"service.go"}]}}`))
		case "/scan":
			_, _ = w.Write([]byte(`{"success":true,"data":{"repository":"truvaagents/webappmedia","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","coverage":"partial","findings":[],"manifests":[],"counts":{"pending":1},"inventory_complete":true,"resume_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","summary":"` + strings.Repeat("Prior narrative. ", 40) + `"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	addr, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(addr.Port())
	if err != nil {
		t.Fatal(err)
	}
	discovery := core.NewMockDiscovery()
	err = discovery.Register(t.Context(), &core.ServiceInfo{ID: "fixture-security", Name: "security-review-agent", Type: core.ComponentTypeAgent,
		Address: addr.Hostname(), Port: port, Health: core.HealthHealthy, Metadata: map[string]any{"namespace": "default"}, Capabilities: []core.Capability{capability}})
	if err != nil {
		t.Fatal(err)
	}
	config := orchestration.NewDefaultOrchestratorConfig()
	config.SynthesisStrategy = orchestration.StrategyLLM
	config.CapabilityProviderType = "default"
	config.RoutingMode = orchestration.ModeAutonomous
	config.EnableTelemetry, config.MetricsEnabled, config.CacheEnabled = false, false, false
	if mixed {
		if err := discovery.Register(t.Context(), &core.ServiceInfo{ID: "fixture-files", Name: "github-repository-tool", Type: core.ComponentTypeTool, Address: addr.Hostname(), Port: port, Health: core.HealthHealthy, Metadata: map[string]any{"namespace": "default"}, Capabilities: []core.Capability{files}}); err != nil {
			t.Fatal(err)
		}
	}
	fixtureModel := &repoReviewFixtureModel{mixed: mixed}
	deps := orchestration.OrchestratorDependencies{Discovery: discovery,
		AIClient: withReportSynthesis(fixtureModel), Logger: logger, PipelineHooks: []core.PipelineHook{securityReportHook{modelSummary: candidate}}}
	if candidate {
		deps.ResultProcessor = chatReviewSnapshotProcessor{fallback: orchestration.NewStructuralTrimmer(config.ResultTrim.PreserveKeys, logger)}
	}
	orch, err := orchestration.CreateResolvedOrchestrator(config, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := orch.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = orch.Shutdown(context.Background()) })
	agent.orchestrator = orch
	writer := newSSETestResponseWriter()
	request := httptest.NewRequest(http.MethodPost, "/chat/stream", strings.NewReader(`{"session_id":"`+session+`","message":"Review truvaagents/webappmedia"}`))
	NewSSEHandler(agent).ServeHTTP(writer, request)
	body, _ := writer.snapshot()
	var delivered strings.Builder
	for frame := range strings.SplitSeq(body, "\n\n") {
		if raw, ok := strings.CutPrefix(frame, "event: chunk\ndata: "); ok {
			var chunk struct {
				Content string `json:"text"`
			}
			if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
				t.Fatal(err)
			}
			delivered.WriteString(chunk.Content)
		}
	}
	if (!mixed && fixtureModel.streamCalls != 0) || (mixed && fixtureModel.streamCalls != 1) {
		t.Fatalf("verified report invoked streaming provider %d times", fixtureModel.streamCalls)
	}
	history := agent.sessionStore.GetHistory(session)
	if candidate {
		prompt := strings.Join(strings.Fields(fixtureModel.streamedPrompt), "")
		for _, want := range []string{`"review_snapshot"`, `"pending":1`, `"resumable":true`, "service.go"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("candidate prompt missing %q", want)
			}
		}
		if strings.Contains(prompt, `"resume_id"`) || strings.Contains(prompt, strings.Repeat("b", 64)) {
			t.Error("candidate prompt included a continuation token")
		}
		if len(history) != 2 || delivered.String() != "retained answer" || delivered.String() != history[1].Content {
			t.Fatalf("model candidate delivery differed from stored text:\n%s\n%+v", body, history)
		}
		return
	}
	if len(history) != 2 || !strings.Contains(delivered.String(), "1 pending") ||
		delivered.String() != history[1].Content || strings.Contains(delivered.String(), "retained answer") != mixed || strings.Contains(delivered.String(), "Other requested results") != mixed {
		t.Fatalf("wrong stream or history:\n%s\n%+v", body, history)
	}
}

func TestMixedRequestRetainsOtherResults(t *testing.T) {
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	hook := securityReportHook{}
	err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: []orchestration.StepResult{
		{AgentName: "dependency-advisory-tool", Capability: "check_manifest_advisories", Success: true, Response: `{"success":true,"data":{"manifest_path":"pom.xml","source":"osv","components_checked":1,"finding_count":1,"version_sources":{"org:lib:1":"parent BOM"},"findings":[{"component":"org:lib","version":"1","severity":"HIGH"}]}}`},
		{AgentName: "github-repository-tool", Capability: "list_pull_request_changed_files", Success: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := &core.AIRequest{Purpose: "synthesis", Prompt: "review and list changes"}
	if localReport(ctx, req) != nil || mixedReportRequest(ctx, req) == req {
		t.Fatal("mixed request lost model synthesis")
	}
	text, err := hook.AfterSynthesis(ctx, nil, "Changed file: service.go")
	if err != nil || !strings.Contains(text, "parent BOM") || !strings.Contains(text, "Changed file: service.go") {
		t.Fatalf("lost requested results: %s", text)
	}
}

func TestMixedReviewPrioritiesKeepBothSpecialistsAndOrdinaryOutput(t *testing.T) {
	const source = `{"success":true,"data":{"repository":"org/repo","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","path":"service.go","coverage":"complete","request_id":"source-child","findings":[{"path":"service.go","line":11,"severity":"warning","security_severity":"medium","claim":"Unbounded input","suggestion":"Bound the request"}]}}`
	const advisory = `{"success":true,"data":{"repository":"org/repo","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","coverage":"partial","status":"blocked","request_id":"dependency-child","manifests":[],"findings":[{"component":"org:lib","version":"1","severity":"critical","advisory_ids":["TEST-1"],"fixed_version":"2"},{"component":"org:resolved","version":"1","severity":"high","advisory_ids":["TEST-2"],"change":"resolved"}]}}`
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	hook := securityReportHook{}
	err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: []orchestration.StepResult{
		{AgentName: "security-review-agent", Capability: "review_repository_file_security", Success: true, Response: source},
		{AgentName: "dependency-review-agent", Capability: "review_repository_dependencies", Success: true, Response: advisory},
		{AgentName: "github-repository-tool", Capability: "list_repository_profiles", Success: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := hook.AfterSynthesis(ctx, nil, "Ordinary result included.")
	if err != nil {
		t.Fatal(err)
	}
	dependency := strings.Index(text, "**Dependency · critical** org:lib")
	sourceFinding := strings.Index(text, "**Source · medium** service.go:11")
	if dependency < 0 || sourceFinding < dependency || !strings.Contains(text, "source-child") ||
		!strings.Contains(text, "dependency-child") || !strings.Contains(text, "Ordinary result included.") ||
		strings.Contains(text, "org:resolved") {
		t.Fatalf("mixed report lost priorities or attribution: %s", text)
	}
}

func TestRepositoryReportPrioritizesAcrossEvidenceAndPreservesCredentialMeaning(t *testing.T) {
	data := []byte(`{"repository":"org/repo","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","coverage":"partial","counts":{"reviewed":1},"request_id":"latest","findings":[{"path":"settings.properties","line":1,"severity":"warning","origin_request_id":"first-child","claim":"The password setting at this location is empty.","suggestion":"Require a nonempty password."},{"path":"config","line":3,"severity":"info","claim":"Potential credential exposure at the cited source location.","suggestion":"Inspect the cited source privately. Remove any exposed credential and rotate it.","evidence":"fixture-private-value"}],"manifests":[{"manifest_path":"pom.xml","components_checked":1,"source":"osv","finding_count":1,"findings":[{"component":"org:sample","version":"1","severity":"HIGH","advisory_ids":["OSV-example"]}]}]}`)
	rendered := renderSecurityReview(data, true)
	for _, want := range []string{"1. Review org:sample", "2. settings.properties:1", "is empty", "first-child", "latest", "rotate it"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(rendered, "fixture-private-value") {
		t.Fatal("raw sensitive evidence was rendered")
	}
	if !strings.Contains(rendered, "is empty. Suggested fix") || strings.Contains(rendered, ".. Suggested fix") {
		t.Fatal("claim punctuation was rendered incorrectly")
	}
}

func TestLatestCumulativeReceiptClearsObsoleteResume(t *testing.T) {
	id := strings.Repeat("b", 64)
	receipt := func(revision int, pending int, resume string) orchestration.StepResult {
		data := map[string]any{"scan_id": id, "report_revision": revision, "repository": "org/repo", "source_commit_sha": strings.Repeat("a", 40), "coverage": "partial", "findings": []any{}, "manifests": []any{}, "counts": map[string]int{"pending": pending}, "inventory_complete": true, "resume_id": resume}
		raw, _ := json.Marshal(map[string]any{"success": true, "data": data})
		return orchestration.StepResult{AgentName: "security-review-agent", Capability: "review_repository_security", Success: true, Response: string(raw)}
	}
	for _, steps := range [][]orchestration.StepResult{{receipt(1, 5, id), receipt(2, 0, "")}, {receipt(2, 0, ""), receipt(1, 5, id)}} {
		state := &securityReportDelivery{resumeID: id}
		ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
		if err := (securityReportHook{}).AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps}); err != nil {
			t.Fatal(err)
		}
		if state.resumeID != "" || strings.Count(state.text, "## Security review of") != 1 || strings.Contains(state.text, "5 pending") || strings.Contains(state.text, "Say **continue**") {
			t.Fatalf("stale receipt survived: %s", state.text)
		}
	}
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	steps := []orchestration.StepResult{receipt(1, 5, id), {AgentName: "security-review-agent", Capability: "review_repository_security", Success: false}}
	_ = (securityReportHook{}).AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps})
	if state.resumeID != id || !strings.Contains(state.text, "did not return a verified report") || !strings.Contains(state.text, "5 pending") {
		t.Fatal("failed continuation discarded earlier verified progress")
	}
}

func TestUnusableCurrentSpecialistWithholdsCombinedCandidate(t *testing.T) {
	const manifest = `{"success":true,"data":{"manifest_path":"pom.xml","source":"osv.dev","components_checked":3,"components_skipped":[],"finding_count":0,"findings":[]}}`
	steps := []orchestration.StepResult{
		{StepID: "deps", AgentName: "dependency-advisory-tool", Capability: "check_manifest_advisories", Success: true, Response: manifest},
		{StepID: "source", AgentName: "security-review-agent", Capability: "review_repository_file_security", Success: true, Response: `{"success":true,"data":{}}`},
	}
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	hook := securityReportHook{modelSummary: true}
	if err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps}); err != nil {
		t.Fatal(err)
	}
	processor := chatReviewSnapshotProcessor{fallback: orchestration.NewStructuralTrimmer(nil, nil)}
	var prompt strings.Builder
	for _, step := range steps {
		prompt.WriteString(processor.ProcessForPrompt(ctx, step.Response, 2048, orchestration.ResultProcessorContext{StepID: step.StepID}))
	}
	if candidate, err := reviewSynthesisCandidate(ctx, &core.AIRequest{Purpose: "synthesis", Prompt: prompt.String()}); !candidate || err == nil {
		t.Fatal("allowed combined synthesis without a current source receipt")
	}
	const misleading = "Both checks finished cleanly."
	if answer, err := hook.AfterSynthesis(ctx, nil, misleading); err != nil || state.accepted || answer == misleading || !strings.Contains(state.text, "pom.xml") || !strings.Contains(state.text, "unusable") {
		t.Fatalf("missing receipt was not surfaced with verified sibling facts: %q, %q", answer, state.text)
	}
	// A satisfied step skipped by plan refinement carries no new receipt.
	// The successful advisory result alone can still support its own answer.
	steps[1].Skipped, steps[1].Success = true, true
	if err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps}); err != nil {
		t.Fatal(err)
	}
	projected := processor.ProcessForPrompt(ctx, steps[0].Response, 2048, orchestration.ResultProcessorContext{StepID: steps[0].StepID})
	if candidate, err := reviewSynthesisCandidate(ctx, &core.AIRequest{Purpose: "synthesis", Prompt: projected}); !candidate || err != nil {
		t.Fatalf("satisfied refinement step blocked the verified outcome: %v", err)
	}
}

func TestCandidateRecoversVerifiedPinnedFileReview(t *testing.T) {
	const commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const receipt = `{"success":true,"data":{"repository":"org/repo","source_commit_sha":"` + commit + `","path":"service.go","coverage":"complete","request_id":"recovered-child","findings":[]}}`
	target := map[string]any{"owner": "org", "repo": "repo", "path": "service.go", "source_commit_sha": commit, "profile_id": "primary"}
	for _, tc := range []struct {
		name, response, path, profile string
		failureLast, recovered        bool
	}{
		{name: "same pinned file", response: receipt, path: "service.go", profile: "primary", recovered: true},
		{name: "different file", response: strings.ReplaceAll(receipt, "service.go", "other.go"), path: "other.go", profile: "primary"},
		{name: "different profile", response: receipt, path: "service.go", profile: "other"},
		{name: "unusable replacement", response: `{"success":true,"data":{}}`, path: "service.go", profile: "primary"},
		{name: "wrong receipt revision", response: strings.ReplaceAll(receipt, commit, strings.Repeat("b", 40)), path: "service.go", profile: "primary"},
		{name: "later attempt failed", response: receipt, path: "service.go", profile: "primary", failureLast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := orchestration.StepResult{StepID: "first", AgentName: "security-review-agent", Capability: "review_repository_file_security", Namespace: "default", Parameters: target, Error: "temporary service outage"}
			retry := failed
			retry.StepID, retry.Success, retry.Response, retry.Error = "retry", true, tc.response, ""
			retry.Parameters = map[string]any{"owner": "org", "repo": "repo", "path": tc.path, "source_commit_sha": commit, "profile_id": tc.profile}
			steps := []orchestration.StepResult{failed, retry}
			if tc.failureLast {
				steps[0], steps[1] = steps[1], steps[0]
			}
			state := &securityReportDelivery{}
			ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
			hook := securityReportHook{modelSummary: true}
			if err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps}); err != nil {
				t.Fatal(err)
			}
			processor := chatReviewSnapshotProcessor{fallback: orchestration.NewStructuralTrimmer(nil, nil)}
			prompt := processor.ProcessForPrompt(ctx, retry.Response, 2048, orchestration.ResultProcessorContext{StepID: retry.StepID})
			candidate, err := reviewSynthesisCandidate(ctx, &core.AIRequest{Purpose: "synthesis", Prompt: prompt})
			if !candidate || (err == nil) != tc.recovered {
				t.Fatalf("candidate %v, synthesis error %v, want recovered %v", candidate, err, tc.recovered)
			}
			if tc.recovered && (!strings.Contains(prompt, "recovered-child") || strings.Contains(state.text, "did not return a verified report")) {
				t.Fatal("accepted synthesis did not use the replacement receipt")
			}
		})
	}
}
