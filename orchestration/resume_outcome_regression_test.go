package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

type resumeOutcomeLogger struct {
	core.NoOpLogger
	operations []string
}

func (l *resumeOutcomeLogger) DebugWithContext(_ context.Context, _ string, fields map[string]interface{}) {
	if operation, ok := fields["operation"].(string); ok {
		l.operations = append(l.operations, operation)
	}
}

func restoreOutcomeFixture(t *testing.T, plan *RoutingPlan, results map[string]*StepResult) context.Context {
	t.Helper()
	ctx, err := WithResumeState(t.Context(), ResumeState{Version: ResumeStateVersion})
	if err != nil {
		t.Fatal(err)
	}
	return WithCompletedSteps(WithPlanOverride(ctx, plan), results)
}

func TestResumePreservesFailedAndSkippedOutcomes(t *testing.T) {
	plan := validAfterPlanningContractPlan()
	dependent := plan.Steps[0]
	dependent.StepID = "step-2"
	dependent.DependsOn = []string{"step-1"}
	plan.Steps = append(plan.Steps, dependent)
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	hook := &resumeStateCaptureHook{}
	first := resumeStateOrchestrator(t, nil, nil, &skillLifecycleAIClient{responses: []string{string(raw)}}, hook)
	transport := resumeStateTool(t, first, `{"error":"invalid request"}`)
	transport.SetResponse("http://localhost:8080/process", http.StatusBadRequest, `{"error":"invalid request"}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	saved := map[string]*StepResult{}
	first.executor.SetOnStepComplete(func(_ int, _ int, step RoutingStep, result StepResult) {
		saved[step.StepID] = &result
		if step.StepID == "step-1" {
			cancel()
		}
	})
	_, partial, err := first.ProcessRequestWithExecution(ctx, "request", nil)
	if !errors.Is(err, context.Canceled) || partial == nil || len(saved) != 1 || saved["step-1"].Success || transport.GetCallCount() != 1 {
		t.Fatalf("failed-step interruption: %v %+v calls=%d", err, partial, transport.GetCallCount())
	}
	originalID := saved["step-1"].Metadata[MetadataKeyExecutionRequestID]
	if originalID == nil || originalID == "" || originalID != partial.Metadata[MetadataKeyExecutionRequestID] {
		t.Fatal("callback did not carry its producing execution identity")
	}
	// Round-trip the known failure exactly as an application's durable record.
	raw, err = json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		worker := resumeStateOrchestrator(t, nil, nil, &skillLifecycleAIClient{responses: []string{"failed as recorded"}}, nil)
		calls := resumeStateTool(t, worker, `{"result":"must not retry"}`)
		callbackCount := 0
		worker.executor.SetOnStepComplete(func(_ int, _ int, _ RoutingStep, result StepResult) {
			callbackCount++
			if !result.Skipped || result.Metadata[MetadataKeyExecutionRequestID] == nil {
				t.Error("dependency skip lacks execution identity")
			}
		})
		_, execution, runErr := worker.ProcessRequestWithExecution(restoreOutcomeFixture(t, hook.plan, saved), "request", nil)
		if runErr != nil || execution == nil || execution.Success || calls.GetCallCount() != 0 || len(execution.Steps) != 2 {
			t.Fatalf("attempt %d replayed or lost failure: err=%v result=%+v calls=%d", attempt, runErr, execution, calls.GetCallCount())
		}
		if !execution.Steps[1].Skipped || execution.Steps[0].Metadata[MetadataKeyExecutionRequestID] != originalID {
			t.Fatal("failed/dependent outcomes changed")
		}
		if attempt == 0 && callbackCount != 1 || attempt == 1 && callbackCount != 0 {
			t.Fatalf("new callbacks=%d on attempt=%d", callbackCount, attempt)
		}
		for i := range execution.Steps {
			step := execution.Steps[i]
			saved[step.StepID] = &step
		}
	}
}

func TestResumeRestoresStableResultAndSynthesisOrder(t *testing.T) {
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for attempt := 0; attempt < 12; attempt++ {
		plan := validAfterPlanningContractPlan()
		plan.PhaseNumber = 1
		template := plan.Steps[0]
		plan.Steps = nil
		saved := map[string]*StepResult{}
		wantOrder := []string{"step-1", "step-2", "step-3", "step-4"}
		for i := 4; i >= 1; i-- {
			id := fmt.Sprintf("step-%d", i)
			step := template
			step.StepID = id
			plan.Steps = append(plan.Steps, step)
			// Equal times for steps 2 and 3 exercise the StepID tiebreaker.
			seconds := i
			if i == 3 {
				seconds = 2
			}
			saved[id] = &StepResult{StepID: id, AgentName: "agent", Success: true, Response: id, StartTime: start.Add(time.Duration(seconds) * time.Second)}
		}
		worker := resumeStateOrchestrator(t, nil, nil, &skillLifecycleAIClient{}, nil)
		worker.synthesizer.SetStrategy(StrategySimple)
		calls := resumeStateTool(t, worker, `{"result":"must not call"}`)
		ctx := restoreOutcomeFixture(t, plan, saved)
		response, result, err := worker.ProcessRequestWithExecution(ctx, "request", nil)
		if err != nil || response == nil || result == nil || calls.GetCallCount() != 0 {
			t.Fatalf("restore: %v", err)
		}
		ids := []string{}
		for _, step := range result.Steps {
			ids = append(ids, step.StepID)
		}
		if !reflect.DeepEqual(ids, wantOrder) || response.Response != "agent: step-1\n\nagent: step-2\n\nagent: step-3\n\nagent: step-4" {
			t.Fatalf("unstable restoration: %v %q", ids, response.Response)
		}
		// The executor's public result also preserves the same saved order.
		direct, err := worker.executor.Execute(ctx, plan)
		if err != nil {
			t.Fatal(err)
		}
		for i, step := range direct.Steps {
			if step.StepID != wantOrder[i] {
				t.Fatalf("executor restored order: %+v", direct.Steps)
			}
		}
	}
}

func TestStepExecutionIdentityDoesNotMutateInputMetadata(t *testing.T) {
	original := map[string]interface{}{"custom": "kept", MetadataKeyExecutionRequestID: "caller-value"}
	result := StepResult{Metadata: original}
	annotateStepExecution(&result, "current")
	if original[MetadataKeyExecutionRequestID] != "caller-value" || result.Metadata[MetadataKeyExecutionRequestID] != "current" || result.Metadata["custom"] != "kept" {
		t.Fatal("metadata ownership violated")
	}
	unknown := StepResult{}
	annotateStepExecution(&unknown, "")
	if unknown.Metadata != nil {
		t.Fatal("invented execution identity")
	}
}
