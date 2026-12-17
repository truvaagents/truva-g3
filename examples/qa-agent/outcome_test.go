package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	o "github.com/truvaagents/truva-g3/orchestration"
)

type fixtureAI struct{ plan string }

func (ai fixtureAI) GenerateResponse(_ context.Context, prompt string, _ *core.AIOptions) (*core.AIResponse, error) {
	if ai.plan != "" && !strings.Contains(prompt, "<execution_results>") && !strings.Contains(prompt, "SYNTHESIZE") {
		return &core.AIResponse{Content: ai.plan, FinishReason: "stop"}, nil
	}
	return &core.AIResponse{Content: "Fixture response.", FinishReason: "stop"}, nil
}

func TestQAWorkflowDelivery(t *testing.T) {
	for _, kind := range []string{"all_ok", "first", "ticket", "notification", "setup", "skipped", "empty", "assertion", "scheduled", "scheduled_empty", "wrong_key", "parallel", "update", "scheduled_update"} {
		t.Run(kind, func(t *testing.T) {
			var calls [3]atomic.Int32
			labels := []string{"first", "ticket", "notification"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				i := map[string]int{"/first": 0, "/ticket": 1, "/notification": 2}[r.URL.Path]
				calls[i].Add(1)
				if kind == labels[i] || (kind == "parallel" && i == 1) {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"success":false,"error":{"code":"MISSING_FIELD","message":"bad input fixture","retryable":false}}`)
					return
				}

				data := []string{`{"run_id":"r1","summary":{"total":2,"passed":1,"failed":1},"target_url":"https://fixture.invalid"}`, `{"key":"QA-11","browse_url":"https://fixture.invalid/browse/QA-11","id":"11","project_key":"QA"}`, `{"channel":"#qa-tests","timestamp":"1.0001","text":"Record QA-11 https://fixture.invalid/browse/QA-11","source":"fixture"}`}
				switch kind {
				case "assertion":
					data[0] = `{"run_id":"r1","target_url":"https://fixture.invalid","summary":{"total":1,"failed":1},"results":[{"test":"Checkout renders","status":"failed","duration_ms":190,"error":"Expected cart text missing"}]}`
				case "setup":
					data[0] = `{"run_id":"r1","target_url":"https://fixture.invalid","summary":{"total":1,"failed":1},"results":[{"test":"Playwright setup","status":"failed","duration_ms":0,"error":"SyntaxError"}]}`
				case "skipped":
					data[0] = `{"run_id":"r1","target_url":"https://fixture.invalid","summary":{"total":1,"skipped":1}}`
				case "wrong_key":
					data[1] = strings.ReplaceAll(data[1], "QA-11", "QA-22")
				case "empty", "scheduled_empty", "update", "scheduled_update":
					data[0] = `{"run_id":"r1","target_url":"https://fixture.invalid","summary":{"total":0,"failed":1}}`
				}
				fmt.Fprintf(w, `{"success":true,"data":%s}`, data[i])
			}))
			defer server.Close()
			disc := core.NewMockDiscovery()
			plan := &o.RoutingPlan{PlanID: "testplan", OriginalRequest: "fixture", Mode: o.ModeAutonomous, PhaseNumber: 1}
			for i, step := range []struct {
				agent, capability string
				params            map[string]any
			}{
				{"playwright-tool", "run_tests", map[string]any{"target_url": "https://fixture.invalid", "reuse_script_name": "fixture"}},
				{"jira-tool", "create_issue", map[string]any{"project_key": "QA", "summary": "fixture", "issue_type": "Task"}},
				{"slack-tool", "send_message", map[string]any{"channel": "#qa-tests", "text": "Record QA-11 https://fixture.invalid/browse/QA-11"}},
			} {
				if i == 1 && strings.HasSuffix(kind, "update") {
					step.capability = "update_issue"
					step.params = map[string]any{"issue_key": "QA-11", "description": "fixture results"}
				}
				err := disc.Register(t.Context(), &core.ServiceInfo{ID: step.agent, Name: step.agent, Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: []core.Capability{{Name: step.capability, Endpoint: "/" + labels[i]}}})
				if err != nil {
					t.Fatal(err)
				}
				deps := []string{}
				if i > 0 {
					deps = []string{fmt.Sprintf("step-%d", i)}
					if kind == "parallel" {
						deps = []string{"step-1"}
					}
				}
				plan.Steps = append(plan.Steps, o.RoutingStep{StepID: fmt.Sprintf("step-%d", i+1), AgentName: step.agent, Instruction: "perform " + step.capability, DependsOn: deps, Metadata: map[string]any{"capability": step.capability, "parameters": step.params}})
			}
			logger := &core.NoOpLogger{}
			config := o.NewDefaultOrchestratorConfig()
			config.CacheEnabled = false
			raw, err := json.Marshal(map[string]any{"steps": plan.Steps, "terminal": true})
			if err != nil {
				t.Fatal(err)
			}
			guard := newReportGuard(config.ResultTrim, logger)
			orch, err := o.CreateResolvedOrchestrator(config, o.OrchestratorDependencies{Discovery: disc, AIClient: fixtureAI{string(raw)}, Logger: logger, AgentInputProcessor: guard, PipelineHooks: []core.PipelineHook{guard}})
			if err != nil {
				t.Fatal(err)
			}
			defer orch.Stop()
			if err := orch.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if strings.HasPrefix(kind, "scheduled") {
				_, err := (scheduledQA{orch}).ProcessRequest(ctx, "fixture", nil)
				if err != nil {
					t.Fatal(err)
				}
				want := int32(1)
				if kind == "scheduled_empty" || kind == "scheduled_update" {
					want = 0
				}
				if calls[0].Load() != 1 || calls[1].Load() != want || calls[2].Load() != want {
					t.Fatalf("scheduled calls=%d,%d,%d", calls[0].Load(), calls[1].Load(), calls[2].Load())
				}
				return
			}
			base := core.NewBaseAgent("fixture-agent")
			base.Logger = logger
			base.AI = fixtureAI{}
			base.Discovery = disc
			path := "/query"
			body := `{"query":"fixture","request":"fixture"}`
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx)
			a := &QAAgent{BaseAgent: base, orchestrator: orch}
			a.handleQuery(w, r)
			var bodyResult struct {
				Success  bool
				Workflow qaOutcome
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &bodyResult) != nil || !bodyResult.Success {
				t.Fatalf("HTTP=%d %s", w.Code, w.Body)
			}
			out := bodyResult.Workflow
			if kind == "setup" || kind == "skipped" || kind == "empty" || kind == "update" {
				if out.Status != "failed" || calls[0].Load() != 1 || calls[1].Load() != 0 || calls[2].Load() != 0 {
					t.Fatalf("workflow=%+v, calls=%d,%d,%d", out, calls[0].Load(), calls[1].Load(), calls[2].Load())
				}
				return
			}
			if kind == "parallel" || kind == "wrong_key" {
				if out.Status != "partial" || out.Notified || calls[1].Load() != 1 || calls[2].Load() != 0 || (kind == "wrong_key" && out.RecordKey != "QA-22") {
					t.Fatalf("unverified Slack report: %+v calls=%v", out, calls[2].Load())
				}
				return
			}
			if kind == "assertion" {
				if out.Status != "completed" || out.Failed != 1 || calls[1].Load() != 1 || calls[2].Load() != 1 {
					t.Fatalf("lost assertion evidence: %+v", out)
				}
				return
			}
			want := map[string]string{"all_ok": "completed", "first": "failed", "ticket": "partial", "notification": "partial"}[kind]
			if out.Status != want || out.Notified != (kind == "all_ok") || (out.RecordKey == "QA-11") != (kind == "all_ok" || kind == "notification") || (out.Failed == 1) != (kind != "first") {
				t.Fatalf("workflow=%+v", out)
			}
			expected := [3]int32{1, 1, 1}
			if kind == "first" {
				expected[1] = 0
			}
			if kind == "first" || kind == "ticket" {
				expected[2] = 0
			}
			for i, want := range expected {
				if calls[i].Load() != want {
					t.Errorf("dispatch %d got %d want %d", i, calls[i].Load(), want)
				}
			}

		})
	}
}

func TestQAScopeAndClarification(t *testing.T) {
	ex := &o.ExecutionResult{Steps: []o.StepResult{
		{AgentName: "playwright-tool", Capability: "run_tests", Parameters: map[string]any{"target_url": "a"}},
		{AgentName: "playwright-tool", Capability: "run_tests", Success: true, Parameters: map[string]any{"target_url": "b"}, Response: `{"success":true,"data":{"target_url":"b","run_id":"2","summary":{"total":2,"failed":2}}}`},
		{AgentName: "jira-tool", Capability: "create_issue", Success: true, Parameters: map[string]any{"project_key": "QA"}, Response: `{"success":true,"data":{"project_key":"QA","key":"QA-1"}}`},
		{AgentName: "slack-tool", Capability: "send_message", Success: true, Parameters: map[string]any{"channel": "#qa-tests"}, Response: `{"success":true,"data":{"channel":"C1","timestamp":"1","text":"QA-1"}}`},
	}}
	if out := qaWorkflow(ex); out.Status != "partial" || !out.Notified {
		t.Fatalf("wrong target: %+v", out)
	}
	ex.Steps[0].Parameters["target_url"] = "b"
	if out := qaWorkflow(ex); out.Status != "completed" || out.Failed != 2 {
		t.Fatalf("recovered run: %+v", out)
	}
	ex.Steps[3].Response = `{"success":true,"data":{"channel":"C1","timestamp":"1","text":"QA-11"}}`
	if out := qaWorkflow(ex); out.Status != "partial" || out.Notified {
		t.Fatal("accepted another record")
	}
	ex.ClarificationNeeded = &o.ClarificationRequest{Question: "Which site?"}
	if qaWorkflow(ex).Status != "clarification" {
		t.Fatal("lost clarification")
	}
}

func TestReportGuardIsRequestScoped(t *testing.T) {
	seen := 0
	ctx := o.WithStepCallback(t.Context(), func(int, int, o.RoutingStep, o.StepResult) { seen++ })
	first := withRunEvidence(ctx)
	second := withRunEvidence(ctx)
	guard := reportGuard{}
	step := o.ResultProcessorContext{AgentName: "slack-tool", StepID: "send"}
	report := map[string]any{"channel": "#qa-tests", "text": "QA-1"}
	plan := &o.RoutingPlan{Steps: []o.RoutingStep{
		{AgentName: "slack-tool", StepID: "send", Metadata: map[string]any{"capability": "send_message"}},
		{AgentName: "slack-tool", StepID: "read", Metadata: map[string]any{"capability": "list_channels"}},
		{AgentName: "jira-tool", StepID: "create", Metadata: map[string]any{"capability": "create_issue"}},
	}}
	for _, request := range []context.Context{first, second} {
		if _, err := guard.AfterPlanning(request, nil, plan); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := guard.ProcessInput(first, nil, o.ResultProcessorContext{AgentName: "slack-tool", StepID: "read"}); err != nil {
		t.Fatal(err)
	}
	o.GetStepCallback(first)(0, 1, o.RoutingStep{}, o.StepResult{Success: true, AgentName: "playwright-tool", Capability: "run_tests", Parameters: map[string]any{"target_url": "target"}, Response: `{"success":true,"data":{"target_url":"target","run_id":"a","summary":{"total":1,"passed":1}}}`})
	if _, err := guard.ProcessInput(first, report, step); err == nil {
		t.Fatal("sent without Jira receipt")
	}
	if _, err := guard.ProcessInput(first, map[string]any{"project_key": "OTHER"}, o.ResultProcessorContext{AgentName: "jira-tool", StepID: "create"}); err == nil {
		t.Fatal("wrong Jira project")
	}
	o.GetStepCallback(first)(0, 1, o.RoutingStep{}, o.StepResult{Success: true, AgentName: "jira-tool", Capability: "create_issue", Parameters: map[string]any{"project_key": "QA"}, Response: `{"success":true,"data":{"key":"QA-1","project_key":"QA"}}`})
	// Reporting may continue in a later phase of the same request.
	if _, err := guard.AfterPlanning(first, nil, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := guard.ProcessInput(first, map[string]any{"channel": "#other", "text": "QA-1"}, step); err == nil {
		t.Fatal("wrong Slack channel")
	}
	if _, err := guard.ProcessInput(first, report, step); err != nil || seen != 2 {
		t.Fatal("lost successful run or previous callback")
	}
	if _, err := guard.ProcessInput(second, report, step); err == nil {
		t.Fatal("another request inherited permission")
	}
}

func TestRichReportReferences(t *testing.T) {
	record := qaRecord{Key: "QA-1", URL: "https://jira.invalid/browse/QA-1"}
	blocks := []map[string]any{{"type": "section", "text": map[string]string{"text": "<https://jira.invalid/browse/QA-1|QA-1>"}}}
	if !record.matches("Results", blocks, true) || record.matches("QA-11", blocks, true) || record.matches("QA-1", nil, false) || record.matches("Results", blocks, false) {
		t.Fatal("notification must include the returned link and only the current Jira key")
	}
}

func TestOnlyOneJiraCreatePerReport(t *testing.T) {
	ctx := withRunEvidence(t.Context())
	guard := reportGuard{}
	plan := &o.RoutingPlan{}
	for _, id := range []string{"first", "second"} {
		plan.Steps = append(plan.Steps, o.RoutingStep{StepID: id, AgentName: "jira-tool", Metadata: map[string]any{"capability": "create_issue"}})
	}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil {
		t.Fatal(err)
	}
	e := ctx.Value(evidenceKey{}).(*runEvidence)
	e.targets["https://fixture.invalid"] = true
	create := func(id string) error {
		_, err := guard.ProcessInput(ctx, map[string]any{"project_key": "QA", "summary": id}, o.ResultProcessorContext{AgentName: "jira-tool", StepID: id, Capability: "create_issue"})
		return err
	}
	// Both steps reach the guard before there is a Jira receipt.
	results := make(chan error, 2)
	for _, step := range plan.Steps {
		go func() { results <- create(step.StepID) }()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("expected exactly one admission, got %v and %v", first, second)
	}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil {
		t.Fatal(err)
	}
	if create("first") == nil {
		t.Fatal("another phase repeated an unconfirmed write")
	}
}
