package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

const (
	reportHint       = "investigation_report"
	reportCapability = "devops_investigation_report"
	devOpsAgent      = "devops-chat-agent"
)

var errInvalidReport = errors.New("DevOps did not return a valid investigation report")

// Only the interactive chat adapter creates this per-request state. A report
// can answer the user but must never unlock another operation.
type investigationContextKey struct{}
type investigationTurn struct {
	planned bool
	id      string
	report  *delegatedReport
}
type investigationHook struct{}

func (investigationHook) Name() string                 { return "standalone-devops-report" }
func (investigationHook) RequireAfterPlanningSuccess() {}

func (investigationHook) AfterPlanning(ctx context.Context, _ *core.PipelineContext, value any) (any, error) {
	p, ok := value.(*orchestration.RoutingPlan)
	if !ok || p == nil {
		return nil, errors.New("invalid Travel plan")
	}
	turn, _ := ctx.Value(investigationContextKey{}).(*investigationTurn)
	if turn != nil && turn.id != "" {
		return nil, errors.New("an investigation cannot schedule more work")
	}
	for i := range p.Steps {
		step := &p.Steps[i]
		if step.Metadata["capability"] == reportCapability {
			return nil, errors.New("report routing is application-owned")
		}
		params, _ := step.Metadata["parameters"].(map[string]any)
		if _, misplaced := params[reportHint]; misplaced && step.AgentName == devOpsAgent {
			return nil, errors.New("investigation_report is not a DevOps parameter")
		}
		hint, exists := step.Metadata[reportHint]
		if !exists {
			continue
		}
		delete(step.Metadata, reportHint)
		if turn == nil || hint == false {
			continue
		}
		query, _ := params["query"].(string)
		if hint != true || turn.planned || len(p.Steps) != 1 || p.NeedsUserInput != nil || step.StepID == "" ||
			len(step.DependsOn)+len(step.ImplicitDeps) != 0 || step.AgentName != devOpsAgent || step.Metadata["capability"] != "devops_operations" ||
			len(params) != 1 || strings.TrimSpace(query) == "" || strings.Contains(query, "{{") {
			return nil, errors.New("a read-only investigation must be a single stateless delegation")
		}
		// Required hooks run before dispatch. The framework revalidates the
		// replacement against discovery and stops if the child has not upgraded.
		step.Metadata["capability"] = reportCapability
		terminal := true
		p.Terminal = &terminal
		turn.id = step.StepID
	}
	if turn != nil {
		turn.planned = true
	}
	return p, nil
}

type delegatedReport struct {
	RequestID     string                              `json:"request_id"`
	Response      string                              `json:"response"`
	Outcome       string                              `json:"outcome"`
	Coverage      *reportCoverage                     `json:"coverage"`
	Clarification *orchestration.ClarificationRequest `json:"clarification"`
}
type reportCoverage struct {
	Summary           string   `json:"summary"`
	Total             int      `json:"total_steps"`
	Successful        int      `json:"successful_steps"`
	Failed            int      `json:"failed_steps"`
	DependencySkipped int      `json:"dependency_skipped_steps"`
	SatisfiedSkipped  int      `json:"satisfied_skipped_steps"`
	Nonzero           int      `json:"nonzero_command_exits"`
	Gaps              []string `json:"gaps,omitempty"`
	WindowStart       string   `json:"window_start,omitempty"`
	WindowEnd         string   `json:"window_end,omitempty"`
}

func (r delegatedReport) valid() bool {
	if strings.TrimSpace(r.RequestID) == "" || strings.TrimSpace(r.Response) == "" {
		return false
	}
	c := r.Coverage
	if r.Clarification != nil {
		return r.Outcome == "" && c == nil && r.Clarification.Question == r.Response
	}
	if c == nil || strings.TrimSpace(c.Summary) == "" || c.Total < 1 || c.Successful <= c.Nonzero || min(c.Failed, c.DependencySkipped, c.SatisfiedSkipped, c.Nonzero) < 0 ||
		c.Total != c.Successful+c.Failed+c.DependencySkipped+c.SatisfiedSkipped {
		return false
	}
	if c.WindowStart != "" || c.WindowEnd != "" {
		start, err1 := time.Parse(time.RFC3339, c.WindowStart)
		end, err2 := time.Parse(time.RFC3339, c.WindowEnd)
		if err1 != nil || err2 != nil || !start.Before(end) {
			return false
		}
	}
	for _, gap := range c.Gaps {
		if strings.TrimSpace(gap) == "" || !strings.Contains(c.Summary, gap) {
			return false
		}
	}
	switch r.Outcome {
	case "complete":
		return len(c.Gaps) == 0 && strings.HasPrefix(r.Response, "**Completed checks** — "+c.Summary+"\n\n")
	case "partial":
		return len(c.Gaps) > 0 && strings.HasPrefix(r.Response, "**Partial investigation** — "+c.Summary+"\n\n")
	}
	return false
}

func (investigationHook) AfterExecution(ctx context.Context, _ *core.PipelineContext, value any) error {
	turn, _ := ctx.Value(investigationContextKey{}).(*investigationTurn)
	if turn == nil || turn.id == "" {
		return nil
	}
	ex, ok := value.(*orchestration.ExecutionResult)
	if !ok || ex == nil || !ex.Success || len(ex.Steps) != 1 {
		return errInvalidReport
	}
	s := ex.Steps[0]
	if s.StepID != turn.id || s.AgentName != devOpsAgent || s.Capability != reportCapability || s.Skipped || !s.Success || len(s.Dispatches) != 1 || !s.Dispatches[0].Success {
		return errInvalidReport
	}
	var r delegatedReport
	if json.Unmarshal([]byte(s.Dispatches[0].Response), &r) != nil || !r.valid() {
		return errInvalidReport
	}
	turn.report = &r
	return nil
}

func (investigationHook) AfterSynthesis(ctx context.Context, _ *core.PipelineContext, answer string) (string, error) {
	turn, _ := ctx.Value(investigationContextKey{}).(*investigationTurn)
	if turn == nil || turn.id == "" {
		return answer, nil
	}
	if turn.report == nil {
		return errInvalidReport.Error(), nil
	}
	return turn.report.Response, nil
}
