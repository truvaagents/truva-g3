package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	o "github.com/truvaagents/truva-g3/orchestration"
)

type fixtureAI struct{}

func (fixtureAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: "Fixture response.", FinishReason: "stop"}, nil
}

type fixtureProgress struct{ final string }

func (p *fixtureProgress) Report(e *core.TaskProgress) error {
	if e.Percentage == 100 {
		p.final = e.Message
	}
	return nil
}

func TestParallelToolOutcomes(t *testing.T) {
	for _, kind := range []string{"success", "mixed", "failed", "skipped"} {
		t.Run(kind, func(t *testing.T) {
			var okCalls, errCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if kind == "failed" || kind == "skipped" || kind == "mixed" && r.URL.Path == "/b" {
					errCalls.Add(1)
					w.WriteHeader(400)
					fmt.Fprint(w, `{"success":false,"error":{"code":"MISSING_FIELD","message":"missing","retryable":false}}`)
				} else {
					okCalls.Add(1)
					fmt.Fprint(w, `{"success":true,"data":{"value":7}}`)
				}
			}))
			defer server.Close()
			disc := core.NewMockDiscovery()
			err := disc.Register(t.Context(), &core.ServiceInfo{ID: "fixture", Name: "fixture-tool", Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: []core.Capability{{Name: "lookup_a", Endpoint: "/a"}, {Name: "lookup_b", Endpoint: "/b"}}})
			if err != nil {
				t.Fatal(err)
			}
			plan := &o.RoutingPlan{PlanID: "testplan", OriginalRequest: "fixture", Mode: o.ModeAutonomous, PhaseNumber: 1}
			for i, cap := range []string{"lookup_a", "lookup_b"} {
				plan.Steps = append(plan.Steps, o.RoutingStep{StepID: fmt.Sprintf("step-%d", i+1), AgentName: "fixture-tool", Instruction: "read a fixture", Metadata: map[string]any{"capability": cap, "parameters": map[string]any{}}})
			}
			if kind == "skipped" {
				plan.Steps[1].DependsOn = []string{"step-1"}
			}
			logger := &core.NoOpLogger{}
			config := o.NewDefaultOrchestratorConfig()
			config.CacheEnabled = false
			orch, err := o.CreateResolvedOrchestrator(config, o.OrchestratorDependencies{Discovery: disc, AIClient: fixtureAI{}, Logger: logger})
			if err != nil {
				t.Fatal(err)
			}
			defer orch.Stop()
			if err := orch.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx := o.WithPlanOverride(t.Context(), plan)
			base := core.NewBaseAgent("fixture-agent")
			base.Logger = logger
			base.AI = fixtureAI{}
			base.Discovery = disc
			a := &AsyncTravelAgent{BaseAgent: base, orchestrator: orch}
			task := core.NewTask("id", "query", map[string]any{"query": "fixture"})
			p := &fixtureProgress{}
			err = a.HandleQuery(ctx, task, p)
			if err != nil {
				t.Fatal(err)
			}
			result := task.Result.(*QueryResult)
			failed := map[string]int{"success": 0, "mixed": 1, "failed": 2, "skipped": 1}[kind]
			skipped := 0
			if kind == "skipped" {
				skipped = 1
				if !result.StepResults[2].Skipped {
					t.Fatal("missing skip")
				}
			}
			succeeded := 2 - failed - skipped
			if result.ToolSteps != (ToolStepCounts{Succeeded: succeeded, Failed: failed, Skipped: skipped}) || len(result.ToolsUsed) != 1 || len(result.StepResults) != 4 || p.final != fmt.Sprintf("Tool steps: %d succeeded, %d failed, %d skipped", succeeded, failed, skipped) || int(errCalls.Load()) != failed || int(okCalls.Load()) != succeeded {
				t.Fatalf("result=%+v message=%s", result, p.final)
			}
		})
	}
}
