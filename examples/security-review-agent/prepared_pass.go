package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

type deferredPassKey struct{}

// A recorded cooldown prevents new review work. Return saved progress with a
// managed identity so callers can correlate this deferred invocation.
func (reviewScope) BeforePlanningDecision(ctx context.Context, _ *core.PipelineContext, _ core.PipelineGate) (*core.PipelineShortCircuitDecision, error) {
	report, ok := ctx.Value(deferredPassKey{}).(repositoryReport)
	if !ok {
		return nil, nil
	}
	report.RequestID = telemetry.GetBaggage(ctx)["request_id"]
	raw, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	return &core.PipelineShortCircuitDecision{Kind: core.PipelineShortCircuitAuthoritative, ShortCircuit: &core.PipelineShortCircuit{Source: repositoryReviewCapability, Response: string(raw)}}, nil
}

func recordDeferredPass(ctx context.Context, orch *orchestration.AIOrchestrator, scan *repositoryScan) (repositoryReport, error) {
	report := scan.report()
	report.RequestID = ""
	ctx = context.WithValue(ctx, deferredPassKey{}, report)
	response, execution, err := orch.ProcessRequestWithExecution(ctx, "Return the verified repository review progress for "+scan.Profile.Repository, nil)
	if err != nil {
		return report, err
	}
	report.RequestID, err = orchestration.ExecutionRequestID(response, execution)
	if err == nil && report.RequestID == "" {
		err = errors.New("repository pass has no managed execution identity")
	}
	return report, err
}
