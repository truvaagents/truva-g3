package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

func delegationRecoveryExecutor(transport http.RoundTripper) (*SmartExecutor, *RoutingPlan) {
	catalog := &AgentCatalog{agents: map[string]*AgentInfo{
		"child-agent": {
			Registration: &core.ServiceRegistration{ID: "child-agent", Name: "child-agent", Address: "localhost", Port: 8080, Type: core.ComponentTypeAgent},
			Capabilities: []EnhancedCapability{{Name: "delegate", Endpoint: "/delegate", Type: core.CapabilityOrchestrator}},
		},
		"notification-tool": {
			Registration: &core.ServiceRegistration{ID: "notification-tool", Name: "notification-tool", Address: "localhost", Port: 8080, Type: core.ComponentTypeTool},
			Capabilities: []EnhancedCapability{{Name: "notify", Endpoint: "/notify", Type: core.CapabilityTool}},
		},
	}}
	executor := NewSmartExecutor(catalog)
	executor.SetMaxAttempts(1)
	executor.httpClient = &http.Client{Transport: transport}
	return executor, &RoutingPlan{PlanID: "delegation-recovery", PhaseNumber: 1, Steps: []RoutingStep{
		{StepID: "step-1", AgentName: "child-agent", Metadata: map[string]interface{}{"capability": "delegate", "parameters": map[string]interface{}{"request": "create ticket"}}},
		{StepID: "step-2", AgentName: "notification-tool", DependsOn: []string{"step-1"}, Metadata: map[string]interface{}{"capability": "notify", "parameters": map[string]interface{}{"ticket_id": "{{step-1.response.data.ticket_id}}"}}},
	}}
}

func TestResumeCompletedDelegationRunsDependentTool(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("refinement_%t", enabled), func(t *testing.T) {
			var delegationCalls, toolCalls atomic.Int32
			transport := cancellationTestTransport(func(request *http.Request) (*http.Response, error) {
				body := `{"success":true,"data":{"ticket_id":"saved-ticket-42"}}`
				switch request.URL.Path {
				case "/delegate":
					delegationCalls.Add(1)
				case "/notify":
					toolCalls.Add(1)
					var parameters map[string]interface{}
					if err := json.NewDecoder(request.Body).Decode(&parameters); err != nil {
						return nil, err
					}
					if parameters["ticket_id"] != "saved-ticket-42" {
						return nil, fmt.Errorf("saved delegation result not resolved: %v", parameters)
					}
					body = `{"success":true}`
				default:
					return nil, fmt.Errorf("unexpected path %s", request.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			first, plan := delegationRecoveryExecutor(transport)
			if enabled {
				first.SetPlanRefiner(NewPlanRefiner(&refinementMockAIClient{responses: []string{`{"decisions":[{"step_id":"step-2","action":"execute"}]}`}}, nil))
			}
			ctx, cancel := context.WithCancel(telemetry.WithBaggage(t.Context(), "request_id", "first-worker"))
			defer cancel()
			saved := map[string]*StepResult{}
			first.SetOnStepComplete(func(_ int, _ int, step RoutingStep, result StepResult) {
				saved[step.StepID] = &result
				cancel()
			})
			partial, err := first.Execute(ctx, plan)
			if !errors.Is(err, context.Canceled) || partial == nil || len(saved) != 1 || !saved["step-1"].Success || delegationCalls.Load() != 1 || toolCalls.Load() != 0 {
				t.Fatalf("first worker: result=%+v err=%v saved=%v calls=%d/%d", partial, err, saved, delegationCalls.Load(), toolCalls.Load())
			}
			// A new worker reads serialized state, not the first executor's maps.
			raw, err := json.Marshal(struct {
				Plan      *RoutingPlan
				Completed map[string]*StepResult
			}{plan, saved})
			if err != nil {
				t.Fatal(err)
			}
			var restored struct {
				Plan      *RoutingPlan
				Completed map[string]*StepResult
			}
			if err := json.Unmarshal(raw, &restored); err != nil {
				t.Fatal(err)
			}
			second, _ := delegationRecoveryExecutor(transport)
			refinement := &refinementMockAIClient{responses: []string{`{"decisions":[{"step_id":"step-2","action":"execute"}]}`}}
			if enabled {
				second.SetPlanRefiner(NewPlanRefiner(refinement, nil))
			}
			resumeCtx := WithCompletedSteps(telemetry.WithBaggage(t.Context(), "request_id", "replacement-worker"), restored.Completed)
			result, err := second.Execute(resumeCtx, restored.Plan)
			if err != nil || result == nil || !result.Success || len(result.Steps) != 2 {
				t.Fatalf("replacement failed: result=%+v err=%v delegation_calls=%d tool_calls=%d", result, err, delegationCalls.Load(), toolCalls.Load())
			}
			if delegationCalls.Load() != 1 || toolCalls.Load() != 1 {
				t.Fatalf("want one delegation and one tool across both workers, got %d/%d", delegationCalls.Load(), toolCalls.Load())
			}
			if result.Steps[0].Metadata[MetadataKeyExecutionRequestID] != "first-worker" || result.Steps[1].Metadata[MetadataKeyExecutionRequestID] != "replacement-worker" {
				t.Fatal("recovery changed producing execution identity")
			}
			if enabled && (len(refinement.calls) != 1 || !strings.Contains(refinement.calls[0], "Step step-1 (child-agent.delegate) — SUCCESS:")) {
				t.Fatalf("refinement did not consume the saved delegation result exactly once: %v", refinement.calls)
			}
		})
	}
}

func TestResumeDelegationRefinementDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, response, wantTicket     string
		refineErr                      error
		failed, allSaved, wantSkip     bool
		wantToolCalls, wantRefinements int
	}{
		{name: "modify", response: `{"decisions":[{"step_id":"step-2","action":"modify","reason":"use updated ticket","new_parameters":{"ticket_id":"updated-ticket"}}]}`, wantTicket: "updated-ticket", wantToolCalls: 1, wantRefinements: 1},
		{name: "skip", response: `{"decisions":[{"step_id":"step-2","action":"skip","reason":"already notified"}]}`, wantSkip: true, wantRefinements: 1},
		{name: "refiner unavailable", refineErr: errors.New("provider unavailable"), wantTicket: "saved-ticket-42", wantToolCalls: 1, wantRefinements: 1},
		{name: "failed delegation", failed: true, wantSkip: true},
		{name: "all outcomes saved", allSaved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			executor, plan := delegationRecoveryExecutor(cancellationTestTransport(func(request *http.Request) (*http.Response, error) {
				calls.Add(1)
				if request.URL.Path != "/notify" {
					return nil, fmt.Errorf("replayed delegation")
				}
				var parameters map[string]interface{}
				if err := json.NewDecoder(request.Body).Decode(&parameters); err != nil {
					return nil, err
				}
				if parameters["ticket_id"] != tc.wantTicket {
					return nil, fmt.Errorf("wrong parameters: %v", parameters)
				}
				return successfulCancellationResponse(), nil
			}))
			saved := map[string]*StepResult{"step-1": {StepID: "step-1", AgentName: "child-agent", Success: !tc.failed, Response: `{"success":true,"data":{"ticket_id":"saved-ticket-42"}}`}}
			if tc.failed {
				saved["step-1"].Error = "delegation failed"
			}
			if tc.allSaved {
				saved["step-2"] = &StepResult{StepID: "step-2", Success: true}
			}
			client := &refinementMockAIClient{responses: []string{tc.response}, errors: []error{tc.refineErr}}
			executor.SetPlanRefiner(NewPlanRefiner(client, nil))
			result, err := executor.Execute(WithCompletedSteps(t.Context(), saved), plan)
			if err != nil || result == nil || len(result.Steps) != 2 || result.Success == tc.failed || result.Steps[1].Skipped != tc.wantSkip {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if int(calls.Load()) != tc.wantToolCalls || len(client.calls) != tc.wantRefinements {
				t.Fatalf("tool calls=%d refinement calls=%d, want %d/%d", calls.Load(), len(client.calls), tc.wantToolCalls, tc.wantRefinements)
			}
		})
	}
}

type cancelledDelegationRefiner struct {
	core.AIClient
	cancel context.CancelFunc
	calls  int
}

func (c *cancelledDelegationRefiner) GenerateResponse(ctx context.Context, _ string, _ *core.AIOptions) (*core.AIResponse, error) {
	c.calls++
	c.cancel()
	return nil, ctx.Err()
}

func TestResumeDelegationCancellationDoesNotDispatch(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("before_refinement_%t", before), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			transport := NewMockRoundTripper()
			executor, plan := delegationRecoveryExecutor(transport)
			client := &cancelledDelegationRefiner{cancel: cancel}
			executor.SetPlanRefiner(NewPlanRefiner(client, nil))
			if before {
				cancel()
			}
			result, err := executor.Execute(WithCompletedSteps(ctx, map[string]*StepResult{"step-1": {StepID: "step-1", Success: true}}), plan)
			if !errors.Is(err, context.Canceled) || result == nil || result.Success || len(result.Steps) != 1 || transport.GetCallCount() != 0 {
				t.Fatalf("cancelled recovery dispatched or lost saved outcome: result=%+v err=%v calls=%d", result, err, transport.GetCallCount())
			}
			wantCalls := 1
			if before {
				wantCalls = 0
			}
			if client.calls != wantCalls {
				t.Fatalf("refinement calls=%d, want %d", client.calls, wantCalls)
			}
		})
	}
}

func TestDelegationDependencyCycleStillFails(t *testing.T) {
	transport := NewMockRoundTripper()
	executor, plan := delegationRecoveryExecutor(transport)
	plan.Steps[0].DependsOn = []string{"step-2"}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := executor.Execute(ctx, plan)
	if err == nil || !strings.Contains(err.Error(), "circular dependencies") || transport.GetCallCount() != 0 {
		t.Fatalf("cycle not rejected: err=%v calls=%d", err, transport.GetCallCount())
	}
}

// The barrier must also wait for delegations that still need to run. Cover a
// fresh plan and a partially restored plan through the same joined-batch path.
func TestDelegationBarrierWaitsForPendingDelegations(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(fmt.Sprintf("partially_restored_%t", restored), func(t *testing.T) {
			var delegationCalls, toolCalls atomic.Int32
			wantDelegations := int32(2)
			if restored {
				wantDelegations = 1
			}
			client := &refinementMockAIClient{responses: []string{`{"decisions":[{"step_id":"step-2","action":"execute"}]}`}}
			executor, plan := delegationRecoveryExecutor(cancellationTestTransport(func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/delegate":
					if len(client.calls) != 0 {
						return nil, errors.New("refinement ran before pending delegation")
					}
					delegationCalls.Add(1)
				case "/notify":
					toolCalls.Add(1)
					if delegationCalls.Load() != wantDelegations || len(client.calls) != 1 {
						return nil, errors.New("tool passed unfinished delegation barrier")
					}
				default:
					return nil, fmt.Errorf("unexpected path %s", request.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":{"ticket_id":"saved-ticket-42"}}`))}, nil
			}))
			executor.SetPlanRefiner(NewPlanRefiner(client, nil))
			plan.Steps[1].DependsOn = []string{"step-1", "step-3"}
			plan.Steps = append(plan.Steps, RoutingStep{StepID: "step-3", AgentName: "child-agent", Metadata: map[string]interface{}{"capability": "delegate", "parameters": map[string]interface{}{"request": "check ticket"}}})
			ctx := t.Context()
			if restored {
				ctx = WithCompletedSteps(ctx, map[string]*StepResult{"step-1": {StepID: "step-1", Success: true, Response: `{"success":true,"data":{"ticket_id":"saved-ticket-42"}}`}})
			}
			result, err := executor.Execute(ctx, plan)
			if err != nil || result == nil || !result.Success || len(result.Steps) != 3 || delegationCalls.Load() != wantDelegations || toolCalls.Load() != 1 || len(client.calls) != 1 {
				t.Fatalf("barrier result=%+v err=%v delegations=%d tools=%d refinements=%d", result, err, delegationCalls.Load(), toolCalls.Load(), len(client.calls))
			}
		})
	}
}
