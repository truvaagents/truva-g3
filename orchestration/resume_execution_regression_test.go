package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestResumeExecutionPreservesAuthoritativeHooks(t *testing.T) {
	for _, restored := range []bool{false, true} {
		name := "fresh"
		if restored {
			name = "restored"
		}
		t.Run(name, func(t *testing.T) {
			for _, kind := range []core.PipelineShortCircuitKind{core.PipelineShortCircuitCache, core.PipelineShortCircuitAuthoritative} {
				t.Run(string(kind), func(t *testing.T) {
					var disabled bool
					hook := &decisionHook{name: "decision", decision: func(gate core.PipelineGate) (*core.PipelineShortCircuitDecision, error) {
						disabled = gate.ResponseCacheReadDisabled()
						return &core.PipelineShortCircuitDecision{Kind: kind, ShortCircuit: &core.PipelineShortCircuit{Response: "hook answer"}, CachedAgainst: gate.CacheVary()}, nil
					}}
					ctx := t.Context()
					if restored {
						var err error
						ctx, err = WithResumeState(ctx, ResumeState{Version: ResumeStateVersion})
						if err != nil {
							t.Fatal(err)
						}
						plan := validAfterPlanningContractPlan()
						plan.PhaseNumber = 1
						ctx = WithPlanOverride(ctx, plan)
					}
					client := &skillLifecycleAIClient{responses: []string{"new answer"}}
					o := resumeStateOrchestrator(t, nil, nil, client, hook)
					enrichment := &enrichmentHook{key: "context", value: "retained"}
					if restored && kind == core.PipelineShortCircuitCache {
						o.pipelineHooks = append(o.pipelineHooks, enrichment)
					} else {
						o.pipelineHooks = append([]core.PipelineHook{enrichment}, o.pipelineHooks...)
					}
					transport := resumeStateTool(t, o, `{"result":"done"}`)
					response, execution, err := o.ProcessRequestWithExecution(ctx, "request", nil)
					if err != nil || response == nil || execution == nil {
						t.Fatalf("run: %v", err)
					}
					if disabled != restored || hook.decisionCalls != 1 || response.Metadata["context"] != "retained" {
						t.Fatalf("hook behavior: disabled=%v response=%+v", disabled, response)
					}
					wantCalls := 0
					if restored && kind == core.PipelineShortCircuitCache {
						wantCalls = 1
					}
					if transport.GetCallCount() != wantCalls {
						t.Fatalf("calls=%d want %d", transport.GetCallCount(), wantCalls)
					}
					if wantCalls == 0 && (response.Response != "hook answer" || len(client.prompts) != 0) {
						t.Fatal("authoritative decision or fresh cache hit was ignored")
					}
				})
			}
		})
	}
}

func TestResumeExecutionCountsStepsOnce(t *testing.T) {
	for name, limit := range map[string]int{"budget_exhausted": 2, "room_for_continuation": 3} {
		t.Run(name, func(t *testing.T) {
			firstPlan := validAfterPlanningContractPlan()
			terminal := false
			firstPlan.Terminal = &terminal
			firstPlan.ContinuationNote = "Continue with the final step."
			second := firstPlan.Steps[0]
			second.StepID = "step-2"
			second.DependsOn = []string{"step-1"}
			firstPlan.Steps = append(firstPlan.Steps, second)
			finalPlan := validAfterPlanningContractPlan()
			finalPlan.PlanID = "final-plan"
			finalPlan.Steps[0].StepID = "step-3"
			encode := func(plan *RoutingPlan) string {
				raw, err := json.Marshal(plan)
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
			newWorker := func(responses []string, hook core.PipelineHook) (*AIOrchestrator, *MockRoundTripper) {
				o := resumeStateOrchestrator(t, nil, nil, &skillLifecycleAIClient{responses: responses}, hook)
				o.config.IterativePlanning.Enabled = true
				o.config.IterativePlanning.MaxPhases = 3
				o.config.IterativePlanning.MaxTotalSteps = limit
				return o, resumeStateTool(t, o, `{"result":"done"}`)
			}
			responses := []string{encode(firstPlan), encode(finalPlan), "done"}
			if limit == 2 {
				responses = []string{encode(firstPlan), "done"}
			}
			baseline, baselineTransport := newWorker(responses, nil)
			_, complete, err := baseline.ProcessRequestWithExecution(t.Context(), "request", nil)
			if err != nil || complete == nil || !complete.Success || len(complete.Steps) != limit || baselineTransport.GetCallCount() != limit {
				t.Fatalf("baseline: %v %+v", err, complete)
			}
			hook := &resumeStateCaptureHook{}
			interrupted, firstTransport := newWorker([]string{encode(firstPlan)}, hook)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			completed := map[string]*StepResult{}
			interrupted.executor.SetOnStepComplete(func(_ int, _ int, step RoutingStep, result StepResult) {
				if result.Success {
					completed[step.StepID] = &result
					cancel()
				}
			})
			_, partial, err := interrupted.ProcessRequestWithExecution(ctx, "request", nil)
			if !errors.Is(err, context.Canceled) || partial == nil || firstTransport.GetCallCount() != 1 || len(completed) != 1 {
				t.Fatalf("interruption: %v %+v", err, partial)
			}
			restored, err := WithResumeState(t.Context(), hook.state)
			if err != nil {
				t.Fatal(err)
			}
			restored = WithCompletedSteps(WithPlanOverride(restored, hook.plan), completed)
			responses = []string{encode(finalPlan), "done"}
			if limit == 2 {
				responses = []string{"done"}
			}
			worker, transport := newWorker(responses, nil)
			_, recovered, err := worker.ProcessRequestWithExecution(restored, "request", nil)
			if err != nil || recovered == nil || !recovered.Success || len(recovered.Steps) != len(complete.Steps) || transport.GetCallCount() != limit-1 {
				t.Fatalf("recovered: %v %+v calls=%d", err, recovered, transport.GetCallCount())
			}
			wantForced := limit == 2
			if recovered.Metadata["forced_terminal"] != wantForced || complete.Metadata["forced_terminal"] != wantForced {
				t.Fatal("recovery changed step-budget enforcement")
			}
			for i, step := range recovered.Steps {
				if step.StepID != complete.Steps[i].StepID || step.Success != complete.Steps[i].Success {
					t.Fatalf("step %d differs: %+v", i, step)
				}
			}

		})
	}
}

func TestResumeExecutionTelemetryDistinguishesHITL(t *testing.T) {
	for _, hitl := range []bool{false, true} {
		source, event := "application_resume", "orchestrator.resume.validation_skipped"
		if hitl {
			source, event = "hitl_resume", "hitl.resume.validation_skipped"
		}
		t.Run(source, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() {
				if err := provider.Shutdown(context.Background()); err != nil {
					t.Error(err)
				}
			})
			plan := validAfterPlanningContractPlan()
			plan.PhaseNumber = 3
			pending := plan.Steps[0]
			pending.StepID = "step-2"
			plan.Steps = append(plan.Steps, pending)
			var ctx context.Context
			var err error
			if hitl {
				var end func()
				ctx, end, err = BuildResumeContext(t.Context(), &ExecutionCheckpoint{
					CheckpointID: "approved-checkpoint", RequestID: "original-request",
					Status: CheckpointStatusApproved, Plan: plan,
				})
				t.Cleanup(end)
			} else {
				ctx, err = WithResumeState(t.Context(), ResumeState{Version: ResumeStateVersion})
				if err == nil {
					ctx = WithPlanOverride(ctx, plan)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			o := resumeStateOrchestrator(t, nil, nil, &skillLifecycleAIClient{responses: []string{"done"}}, nil)
			logger := &resumeOutcomeLogger{}
			o.executor.logger = logger
			o.telemetry = skillOTelTestTelemetry{tracer: provider.Tracer("resume-regression")}
			resumeStateTool(t, o, `{"result":"done"}`)
			ctx = WithCompletedSteps(ctx, map[string]*StepResult{"step-1": {StepID: "step-1", Success: true, Response: "saved"}})
			_, execution, err := o.ProcessRequestWithExecution(ctx, "request", nil)
			if err != nil || execution == nil || len(execution.Steps) != 2 {
				t.Fatalf("execution: %v %+v", err, execution)
			}
			if execution.Steps[1].Metadata["plan_source"] != source {
				t.Fatalf("plan source = %v", execution.Steps[1].Metadata["plan_source"])
			}
			wantOperation := "application_resume_prepopulate"
			if hitl {
				wantOperation = "hitl_resume_prepopulate"
			}
			foundOperation := false
			for _, operation := range logger.operations {
				if operation == wantOperation {
					foundOperation = true
				}
				if operation == "hitl_resume_prepopulate" && !hitl {
					t.Fatal("ordinary recovery labelled HITL")
				}
			}
			if !foundOperation {
				t.Fatal("missing recovery log")
			}
			count := 0
			for _, span := range recorder.Ended() {
				for _, e := range span.Events() {
					if e.Name == "hitl.resume.validation_skipped" || e.Name == "orchestrator.resume.validation_skipped" {
						if span.Name() != "orchestrator.phase.3" {
							t.Fatalf("wrong phase span %q", span.Name())
						}
						phase := int64(0)
						for _, attr := range e.Attributes {
							if string(attr.Key) == "phase_number" {
								phase = attr.Value.AsInt64()
							}
						}
						if phase != 3 {
							t.Fatalf("event phase=%d", phase)
						}
						if e.Name != event {
							t.Fatalf("wrong event %q", e.Name)
						}
						if len(e.Attributes) == 0 || string(e.Attributes[0].Key) != "request_id" || e.Attributes[0].Value.AsString() == "" {
							t.Fatal("event lacks request correlation")
						}
						count++
					}
				}
			}
			if count != 1 {
				t.Fatalf("resume events = %d", count)
			}
		})
	}
}
