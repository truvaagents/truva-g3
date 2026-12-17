package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/truvaagents/truva-g3/core"
	o "github.com/truvaagents/truva-g3/orchestration"
)

type fixtureAI struct{}

func (fixtureAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: "Fixture response.", FinishReason: "stop"}, nil
}

func TestFreshChatExecution(t *testing.T) {
	for _, kind := range []string{"success", "mixed", "failed", "synthesis_error", "resume_disconnect", "resume_ok"} {
		t.Run(kind, func(t *testing.T) {
			var okCalls, errCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if kind == "failed" || kind == "mixed" && r.URL.Path == "/b" {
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
			err := disc.Register(t.Context(), &core.ServiceInfo{ID: "fixture", Name: "fixture-tool", Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: []core.Capability{{Name: "create_issue", Endpoint: "/a"}, {Name: "send_message", Endpoint: "/b"}}})
			if err != nil {
				t.Fatal(err)
			}
			plan := &o.RoutingPlan{PlanID: "testplan", OriginalRequest: "fixture", Mode: o.ModeAutonomous, PhaseNumber: 1}
			for i, cap := range []string{"create_issue", "send_message"} {
				plan.Steps = append(plan.Steps, o.RoutingStep{StepID: fmt.Sprintf("step-%d", i+1), AgentName: "fixture-tool", Instruction: "perform " + cap, Metadata: map[string]any{"capability": cap, "parameters": map[string]any{}}})
			}
			logger := &core.NoOpLogger{}
			config := o.NewDefaultOrchestratorConfig()
			config.CacheEnabled = false
			resume := strings.HasPrefix(kind, "resume_")
			if resume {
				config.HITL.Enabled = true
				config.HITL.RequirePlanApproval = true
				config.HITL.DefaultTimeout = time.Hour
				plan.Steps = plan.Steps[:1]
			}
			var ai core.AIClient = fixtureAI{}
			if kind == "synthesis_error" {
				config.SynthesisStrategy = o.StrategyLLM
				ai = failingStream{}
			}
			orch, err := o.CreateResolvedOrchestrator(config, o.OrchestratorDependencies{Discovery: disc, AIClient: ai, Logger: logger})
			if err != nil {
				t.Fatal(err)
			}
			defer orch.Stop()

			ctx := o.WithPlanOverride(t.Context(), plan)
			base := core.NewBaseAgent("fixture-agent")
			base.Logger = logger
			base.AI = fixtureAI{}
			base.Discovery = disc
			path := "/chat"
			body := `{"request":"fixture"}`
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx)
			redis := miniredis.RunT(t)
			cfg := core.DefaultRedisConnectionConfig()
			cfg.Addrs = []string{redis.Addr()}
			keys, _ := core.NewRedisKeyspace("audit")
			store, err := NewSessionStore(cfg, keys, time.Minute, 10, logger)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			a := &HITLChatAgent{BaseAgent: base, orchestrator: orch, sessionStore: store}
			if resume {
				cpStore, err := o.NewRedisCheckpointStore(o.WithCheckpointRedisURL("redis://" + redis.Addr()))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = cpStore.Close() }()
				controller := o.NewInterruptController(o.NewRuleBasedPolicy(config.HITL), cpStore, o.NewNoOpInterruptHandler())
				orch.SetInterruptController(controller)
				resumer, err := o.NewResumeCoordinator(cpStore, o.ResumeExecutorFunc(a.executeApprovedCheckpoint), o.DefaultResumeCoordinatorRuntimeConfig())
				if err != nil {
					t.Fatal(err)
				}
				a.hitl = &HITLInfrastructure{CheckpointStore: cpStore, Controller: controller, Resumer: resumer}
			}
			if err := orch.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if resume {
				session := store.Create("", nil)
				_, err := a.processWithStreamingExecution(ctx, session.ID, "fixture", NewSSECallback(w, w))
				if !o.IsInterrupted(err) || okCalls.Load() != 0 {
					t.Fatalf("expected approval before dispatch, got %v", err)
				}
				id := o.GetCheckpoint(err).CheckpointID
				if _, err := a.hitl.Controller.ProcessCommand(t.Context(), &o.Command{Type: o.CommandApprove, CheckpointID: id}); err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				var stream http.ResponseWriter = rec
				if kind == "resume_disconnect" {
					stream = &lostStream{ResponseRecorder: rec}
				}
				request := func() *http.Request { return httptest.NewRequest("POST", "/hitl/resume/"+id, nil) }
				a.serveResumeSSE(stream, request(), id, false)
				cp, err := a.hitl.CheckpointStore.LoadCheckpoint(t.Context(), id)
				if err != nil || cp.Status != o.CheckpointStatusCompleted {
					t.Fatalf("checkpoint after delivery: %+v err=%v", cp, err)
				}
				for _, frame := range []string{"event: chunk", "event: done"} {
					if strings.Contains(rec.Body.String(), frame) != (kind == "resume_ok") {
						t.Fatalf("unexpected stream %s", rec.Body)
					}
				}
				replay := httptest.NewRecorder()
				a.serveResumeSSE(replay, request(), id, false)
				history := store.GetHistory(session.ID)
				if len(history) != 1 || history[0].Content == "" || (history[0].Metadata["delivery_status"] == "failed") != (kind == "resume_disconnect") {
					t.Fatalf("unexpected history after replay: %+v", history)
				}
				if replay.Code != http.StatusConflict || okCalls.Load() != 1 {
					t.Fatalf("replay HTTP=%d dispatches=%d", replay.Code, okCalls.Load())
				}
				return
			}
			if kind != "synthesis_error" {
				a.handleChatSync(w, r)
			}
			sw := httptest.NewRecorder()
			sr := httptest.NewRequest("POST", "/chat/stream", strings.NewReader(`{"message":"fixture"}`)).WithContext(ctx)
			NewSSEHandler(a).ServeHTTP(sw, sr)
			sse := sw.Body.String()
			if kind == "synthesis_error" {
				if okCalls.Load() != 2 || !strings.Contains(sse, "before first token") || !strings.Contains(sse, `"retryable":false`) || strings.Contains(sse, "event: done") {
					t.Fatalf("unsafe synthesis error: %s", sse)
				}
				return
			}
			ok := kind == "success"
			if (w.Code == 200) != ok || strings.Contains(w.Body.String()+sse, "resume executor") || strings.Contains(sse, "event: done") != ok || strings.Contains(sse, "Fixture response.") != ok || strings.Contains(sse, "event: error") == ok {
				t.Fatalf("HTTP=%d %s SSE=%s", w.Code, w.Body, sse)
			}
			if !ok && (!strings.Contains(w.Body.String(), errChatExecution.Error()) || !strings.Contains(sse, errChatExecution.Error())) {
				t.Fatal("missing execution error")
			}
			if okCalls.Load()+errCalls.Load() != 4 {
				t.Fatal("unexpected dispatch count")
			}
			if !ok && !strings.Contains(sse, `"retryable":false`) {
				t.Fatal("execution failure offered a replay")
			}
			if ok {
				lost := &lostStream{ResponseRecorder: httptest.NewRecorder()}
				err := a.ProcessWithStreaming(ctx, "broken-stream", "fixture", NewSSECallback(lost, lost))
				if !errors.Is(err, core.ErrStreamPartiallyCompleted) || strings.Contains(lost.Body.String(), "event: done") {
					t.Fatalf("delivery error=%v stream=%s", err, lost.Body)
				}
			}
		})
	}
	if _, ok := chatExecutionError(true).(*o.ErrCheckpointExecutionFailed); !ok {
		t.Fatal("resume lost checkpoint classification")
	}
}

type lostStream struct{ *httptest.ResponseRecorder }

func (w *lostStream) Write(data []byte) (int, error) {
	if strings.Contains(string(data), "event: chunk") {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(data)
}

type failingStream struct{ fixtureAI }

func (failingStream) SupportsStreaming() bool { return true }
func (failingStream) StreamResponse(context.Context, string, *core.AIOptions, core.StreamCallback) (*core.AIResponse, error) {
	return nil, errors.New("fixture failure before first token")
}

func TestChatRetryAfterDispatch(t *testing.T) {
	err := errors.New("transient failure")
	if !chatRetryable(nil, err) {
		t.Fatal("lost pre-dispatch retry")
	}
	for _, step := range []o.StepResult{{DispatchCount: 1}, {Dispatches: []o.StepDispatch{{}}}, {Success: true}} {
		if chatRetryable(&o.ExecutionResult{Steps: []o.StepResult{step}}, err) {
			t.Fatal("offered replay after possible action")
		}
	}
}
