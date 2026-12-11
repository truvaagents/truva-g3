package main

import (
	"testing"
	"time"
)

func TestRecoveryDurationExcludesHistoricalExecutions(t *testing.T) {
	previousMock := useMock
	useMock = true
	t.Cleanup(func() { useMock = previousMock })
	historicalStart := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	historicalEnd := historicalStart.Add(time.Second)
	currentStart := historicalStart.Add(time.Hour)
	currentEnd := currentStart.Add(2 * time.Second)
	for _, tc := range []struct {
		name                                             string
		oldOwner, currentOwner, oldSource, currentSource string
		checkpoint                                       bool
		wantWindow                                       bool
	}{
		{name: "first takeover", oldOwner: "original", currentOwner: "current", oldSource: "initial_generation", currentSource: "application_resume", wantWindow: true},
		{name: "repeated takeover", oldOwner: "previous-worker", currentOwner: "current", oldSource: "application_resume", currentSource: "application_resume", wantWindow: true},
		{name: "legacy saved outcome", currentOwner: "current", oldSource: "initial_generation", currentSource: "application_resume", wantWindow: true},
		{name: "all outcomes historical", oldOwner: "original", currentOwner: "previous-worker", oldSource: "initial_generation", currentSource: "application_resume"},
		{name: "legacy application recovery", oldSource: "initial_generation", currentSource: "application_resume"},
		{name: "legacy repeated recovery", oldSource: "application_resume", currentSource: "application_resume"},
		{name: "repeated HITL recovery", oldOwner: "previous-worker", currentOwner: "current", oldSource: "hitl_resume", currentSource: "hitl_resume", checkpoint: true, wantWindow: true},
		{name: "legacy HITL recovery", oldSource: "initial_generation", currentSource: "hitl_resume", checkpoint: true, wantWindow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execution := &StoredExecution{
				RequestID: "current",
				Plan:      &RoutingPlan{Steps: []RoutingStep{{StepID: "historical"}, {StepID: "current"}}},
				Result: &ExecutionResult{
					TotalDuration: int64(2 * time.Second),
					Steps: []StepResult{
						{StepID: "historical", Success: true, StartTime: &historicalStart, EndTime: &historicalEnd,
							Metadata: map[string]interface{}{"execution_request_id": tc.oldOwner, "plan_source": tc.oldSource}},
						{StepID: "current", Success: true, StartTime: &currentStart, EndTime: &currentEnd,
							Metadata: map[string]interface{}{"execution_request_id": tc.currentOwner, "plan_source": tc.currentSource}},
					},
				},
			}
			if tc.checkpoint {
				execution.Metadata = map[string]string{"resume_checkpoint_id": "checkpoint"}
			}
			start, end := executionObservationWindow(execution)
			if tc.wantWindow {
				if !start.Equal(currentStart) || !end.Equal(currentEnd) {
					t.Fatalf("window = %v to %v, want current worker only", start, end)
				}
			} else if !start.IsZero() || !end.IsZero() {
				t.Fatalf("historical/unknown ownership expanded window: %v to %v", start, end)
			}
			summary := summarizeExecution(execution)
			view := buildUnifiedView(execution)
			overview := buildExecutionDetailSection(t.Context(), execution, "overview")
			if overview["wall_clock_duration_ms"] != int64(2000) {
				t.Fatalf("overview charged historical downtime: %+v", overview)
			}
			if summary.WallClockDurationMs != 2000 || view.WallClockDurationMs != 2000 {
				t.Fatalf("downtime charged: summary=%d detail=%d", summary.WallClockDurationMs, view.WallClockDurationMs)
			}
			dag := computeDAG(execution)
			if len(dag.Nodes) != 2 || dag.Statistics.CompletedNodes != 2 || len(execution.Result.Steps) != 2 {
				t.Fatal("historical outcomes were removed from the execution DAG")
			}
		})
	}
}

func TestOwnedExecutionWindowIncludesLaterPhases(t *testing.T) {
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Second)
	execution := &StoredExecution{
		RequestID: "current",
		Result: &ExecutionResult{Steps: []StepResult{
			{StepID: "resumed", StartTime: &start, Metadata: map[string]interface{}{"execution_request_id": "current", "plan_source": "application_resume"}},
			{StepID: "continued", StartTime: &end, Metadata: map[string]interface{}{"execution_request_id": "current", "plan_source": "continuation_generation"}},
		}},
	}
	gotStart, gotEnd := executionObservationWindow(execution)
	if !gotStart.Equal(start) || !gotEnd.Equal(end) {
		t.Fatalf("current continuation phase lost: %v to %v", gotStart, gotEnd)
	}
}
