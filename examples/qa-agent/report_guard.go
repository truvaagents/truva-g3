package main

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

// Keep evidence local to one request, including its continuation phases.
type evidenceKey struct{}
type runEvidence struct {
	mu             sync.Mutex
	targets        map[string]bool
	planned        map[string]string
	pendingRuns    map[string]bool
	record         qaRecord
	createReserved bool
}

func withRunEvidence(ctx context.Context) context.Context {
	evidence := &runEvidence{targets: make(map[string]bool)}
	previous := orchestration.GetStepCallback(ctx)
	ctx = context.WithValue(ctx, evidenceKey{}, evidence)
	return orchestration.WithStepCallback(ctx, func(i, n int, step orchestration.RoutingStep, result orchestration.StepResult) {
		switch result.AgentName + "/" + result.Capability {
		case "playwright-tool/run_tests":
			params := dispatchedParams(result)
			target, _ := params["target_url"].(string)
			raw, err := orchestration.SuccessfulToolData(result)
			_, valid := executedRun(raw, target)
			evidence.mu.Lock()
			delete(evidence.pendingRuns, step.StepID)
			if !result.Skipped || !result.Success {
				evidence.targets[target] = err == nil && valid
				evidence.record = qaRecord{}
			}
			evidence.mu.Unlock()
		case "jira-tool/create_issue":
			raw, err := orchestration.SuccessfulToolData(result)
			if err == nil {
				evidence.mu.Lock()
				evidence.record = confirmedRecord(raw, dispatchedParams(result))
				evidence.mu.Unlock()
			}
		}
		if previous != nil {
			previous(i, n, step, result)
		}
	})
}

// Called with e.mu held. A parallel report must wait for all planned runs.
func (e *runEvidence) ready() bool {
	if len(e.pendingRuns) != 0 {
		return false
	}
	for _, valid := range e.targets {
		if !valid {
			return false
		}
	}
	return len(e.targets) > 0
}

type reportGuard struct {
	budget orchestration.AgentInputProcessor
}

func newReportGuard(cfg orchestration.ResultTrimConfig, logger core.Logger) reportGuard {
	var guard reportGuard
	if cfg.MaxAgentInputBytes > 0 {
		guard.budget = orchestration.NewByteBudgetAgentInputProcessor(orchestration.NewStructuralTrimmer(cfg.PreserveKeys, logger), cfg.MaxAgentInputBytes, logger)
	}
	return guard
}

func (reportGuard) Name() string                 { return "qa-reporting" }
func (reportGuard) RequireAfterPlanningSuccess() {}

// The input processor receives a step ID and tool name. Bind them to the
// validated capability for this phase instead of guessing from input fields.
func (reportGuard) AfterPlanning(ctx context.Context, _ *core.PipelineContext, value any) (any, error) {
	e, _ := ctx.Value(evidenceKey{}).(*runEvidence)
	plan, ok := value.(*orchestration.RoutingPlan)
	if e == nil || !ok || plan == nil {
		return nil, errors.New("missing QA reporting context or plan")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.planned = make(map[string]string)
	e.pendingRuns = make(map[string]bool)
	for _, step := range plan.Steps {
		capability, _ := step.Metadata["capability"].(string)
		if step.StepID == "" || e.planned[step.StepID] != "" {
			return nil, errors.New("QA plan requires unique step IDs")
		}
		e.planned[step.StepID] = step.AgentName + "/" + capability
		if e.planned[step.StepID] == "playwright-tool/run_tests" {
			e.pendingRuns[step.StepID] = true
		}
	}
	return plan, nil
}

func (g reportGuard) ProcessInput(ctx context.Context, params map[string]any, step orchestration.ResultProcessorContext) (map[string]any, error) {
	if g.budget != nil {
		var err error
		params, err = g.budget.ProcessInput(ctx, params, step)
		if err != nil {
			return nil, err
		}
	}
	if step.AgentName != "jira-tool" && step.AgentName != "slack-tool" {
		return params, nil
	}
	e, _ := ctx.Value(evidenceKey{}).(*runEvidence)
	if e == nil {
		return nil, errors.New("missing QA reporting evidence")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	key := e.planned[step.StepID]
	if !strings.HasPrefix(key, step.AgentName+"/") || (step.Capability != "" && key != step.AgentName+"/"+step.Capability) {
		return nil, errors.New("unrecognized QA reporting step")
	}
	switch key {
	case "jira-tool/get_issue", "jira-tool/search_issues", "jira-tool/lookup_user", "jira-tool/get_project",
		"jira-tool/list_boards", "jira-tool/list_sprints", "jira-tool/get_sprint_issues", "jira-tool/get_changelog",
		"slack-tool/list_channels", "slack-tool/search_messages":
		return params, nil
	case "jira-tool/create_issue":
		if e.ready() && params["project_key"] == "QA" && !e.createReserved && e.record.Key == "" {
			// Reserve before releasing the lock. A missing receipt cannot prove
			// that Jira did not create the issue, even in a later planning phase.
			e.createReserved = true
			return params, nil
		}
	case "slack-tool/send_message", "slack-tool/send_rich_message":
		text, _ := params["text"].(string)
		if e.ready() && params["channel"] == "#qa-tests" && e.record.matches(text, params["blocks"], key == "slack-tool/send_rich_message") {
			return params, nil
		}
	}
	return nil, errors.New("QA reporting requires an executed run, an allowed destination and the current Jira receipt for Slack")
}

// Scheduled requests enter through the framework's ProcessRequest interface.
type scheduledQA struct{ orchestration.Orchestrator }

func (q scheduledQA) ProcessRequest(ctx context.Context, request string, metadata map[string]any) (*orchestration.OrchestratorResponse, error) {
	return q.Orchestrator.ProcessRequest(withRunEvidence(ctx), request, metadata)
}
