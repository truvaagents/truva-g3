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
	"github.com/truvaagents/truva-g3/orchestration"
)

type reportAI struct {
	sseFixtureAI
	plan string
}

func (c *reportAI) GenerateResponse(_ context.Context, _ string, _ *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: c.plan}, nil
}

const reportStep = `{"step_id":"step-1","agent_name":"devops-chat-agent","instruction":"Inspect readiness","metadata":{"capability":"devops_operations","investigation_report":true,"parameters":{"query":"Inspect readiness"}}}`
const partialReceipt = `{"request_id":"child-1","outcome":"partial","coverage":{"summary":"Incomplete checks: get_trace.","total_steps":2,"successful_steps":1,"failed_steps":1,"dependency_skipped_steps":0,"satisfied_skipped_steps":0,"nonzero_command_exits":0,"gaps":["get_trace"]},"response":"**Partial investigation** — Incomplete checks: get_trace.\n\nPod ready."}`

func TestInvestigationDelegation(t *testing.T) {
	for _, tc := range []struct {
		name, extra, body string
		wantCalls         int32
		accept            bool
	}{
		{"standalone", "", partialReceipt, 1, true},
		{"older child", "", partialReceipt, 0, false},
		{"stream interrupted", "", partialReceipt, 1, false},
		{"8306 bytes", "", strings.Replace(partialReceipt, "Pod ready.", strings.Repeat("x", 8306-len("**Partial investigation** — Incomplete checks: get_trace.\n\n")), 1), 1, true},
		{"10114 bytes", "", strings.Replace(partialReceipt, "Pod ready.", strings.Repeat("x", 10114-len("**Partial investigation** — Incomplete checks: get_trace.\n\n")), 1), 1, true},
		{"hidden gap", "", strings.Replace(partialReceipt, "**Partial investigation**", "Healthy", 1), 1, false},
		{"sibling", `,{"step_id":"step-2","agent_name":"devops-chat-agent","instruction":"Notify","metadata":{"capability":"notify","parameters":{}}}`, partialReceipt, 0, false},
		{"dependent", `,{"step_id":"step-2","agent_name":"devops-chat-agent","instruction":"Notify","depends_on":["step-1"],"metadata":{"capability":"notify","parameters":{}}}`, partialReceipt, 0, false},
		{"invalid report", "", `{"response":"unsupported"}`, 1, false},
		{"question", "", `{"request_id":"child-1","clarification":{"question":"Which namespace?"},"response":"Which namespace?"}`, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, session, logger := newSSEAgentFixture(t, &sseFixtureAI{})
			var reports, other atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				if r.URL.Path == "/query/report" {
					var body struct {
						Data map[string]any `json:"data"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Data) != 1 || body.Data["query"] != "Inspect readiness" {
						t.Errorf("unexpected report input: %v %v", body, err)
					}
					n := reports.Add(1)
					fmt.Fprint(w, strings.Replace(tc.body, "child-1", fmt.Sprintf("child-%d", n), 1))
					return
				}
				other.Add(1)
				fmt.Fprint(w, `{"ok":true}`)
			}))
			defer server.Close()
			discovery := core.NewMockDiscovery()
			caps := []core.Capability{
				{Name: "devops_operations", Endpoint: "/query", Type: core.CapabilityOrchestrator},
				{Name: "notify", Endpoint: "/notify", Type: core.CapabilityTool},
			}
			if tc.name != "older child" {
				caps = append(caps, core.Capability{Name: reportCapability, Endpoint: "/query/report", Type: core.CapabilityOrchestrator, Internal: true})
			}
			err := discovery.Register(t.Context(), &core.ServiceInfo{ID: "devops", Name: devOpsAgent, Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeAgent, Capabilities: caps})
			if err != nil {
				t.Fatal(err)
			}
			client := &reportAI{plan: `{"terminal":false,"steps":[` + reportStep + tc.extra + `]}`}
			client.partial = tc.name == "stream interrupted"
			config := orchestration.NewDefaultOrchestratorConfig()
			config.CacheEnabled = false
			orch, err := orchestration.CreateResolvedOrchestrator(config, orchestration.OrchestratorDependencies{Discovery: discovery, AIClient: client, Logger: logger, PipelineHooks: []core.PipelineHook{investigationHook{}}})
			if err != nil {
				t.Fatal(err)
			}
			defer orch.Stop()
			if err = orch.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			agent.orchestrator = orch
			w := httptest.NewRecorder()
			err = agent.ProcessWithStreaming(t.Context(), session, "Inspect readiness", NewSSECallback(w, w))
			out := w.Body.String()
			if (err == nil) != tc.accept || reports.Load() != tc.wantCalls || other.Load() != 0 || strings.Contains(out, "retained answer") || strings.Contains(out, "event: done") != tc.accept {
				t.Fatalf("reports=%d other=%d err=%v stream=%s", reports.Load(), other.Load(), err, out)
			}
			history := agent.sessionStore.GetHistory(session)
			if tc.accept && (len(history) != 1 || history[0].Metadata["child_request_id"] != "child-1" || !strings.Contains(out, strings.ReplaceAll(history[0].Content, "\n", `\n`))) {
				t.Fatalf("history %v", history)
			}
			if tc.name == "standalone" {
				w = httptest.NewRecorder()
				err = agent.ProcessWithStreaming(t.Context(), session, "Inspect readiness again", NewSSECallback(w, w))
				messages := agent.sessionStore.GetHistory(session)
				if err != nil || reports.Load() != 2 || other.Load() != 0 || len(messages) != 2 || messages[1].Metadata["child_request_id"] != "child-2" {
					t.Fatalf("follow-up reports=%d other=%d history=%d err=%v", reports.Load(), other.Load(), len(messages), err)
				}
			}
			if !tc.accept && len(history) != 0 {
				t.Fatalf("withheld answer reached history: %v", history)
			}
		})
	}
}

func TestReportRoutingBoundaries(t *testing.T) {
	hook := investigationHook{}
	newPlan := func(t *testing.T) *orchestration.RoutingPlan {
		var step orchestration.RoutingStep
		if err := json.Unmarshal([]byte(reportStep), &step); err != nil {
			t.Fatal(err)
		}
		return &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{step}}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*orchestration.RoutingStep)
	}{
		{"direct internal", func(s *orchestration.RoutingStep) { s.Metadata["capability"] = reportCapability }},
		{"prior dependency", func(s *orchestration.RoutingStep) { s.ImplicitDeps = []string{"earlier"} }},
		{"session reuse", func(s *orchestration.RoutingStep) { s.Metadata["parameters"].(map[string]any)["session_id"] = "other" }},
		{"misplaced hint", func(s *orchestration.RoutingStep) { s.Metadata["parameters"].(map[string]any)[reportHint] = true }},
		{"derived query", func(s *orchestration.RoutingStep) {
			s.Metadata["parameters"].(map[string]any)["query"] = "{{step-0.result}}"
		}},
		{"wrong service", func(s *orchestration.RoutingStep) { s.AgentName = "different-agent" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPlan(t)
			tc.mutate(&p.Steps[0])
			ctx := context.WithValue(t.Context(), investigationContextKey{}, &investigationTurn{})
			if _, err := hook.AfterPlanning(ctx, nil, p); err == nil {
				t.Fatal("invalid route accepted")
			}
		})
	}
	p := newPlan(t)
	if _, err := hook.AfterPlanning(t.Context(), nil, p); err != nil || p.Steps[0].Metadata["capability"] != "devops_operations" {
		t.Fatal("buffered routing changed")
	}
	for _, suggested := range []bool{true, false} {
		turn := &investigationTurn{}
		ctx := context.WithValue(t.Context(), investigationContextKey{}, turn)
		p := newPlan(t)
		if !suggested {
			delete(p.Steps[0].Metadata, reportHint)
		}
		if _, err := hook.AfterPlanning(ctx, nil, p); err != nil || (turn.id != "") != suggested {
			t.Fatalf("first phase: %v", err)
		}
		later := newPlan(t)
		if suggested {
			delete(later.Steps[0].Metadata, reportHint)
		}
		if _, err := hook.AfterPlanning(ctx, nil, later); err == nil {
			t.Fatal("report was allowed to mix with another phase")
		}
	}
}
