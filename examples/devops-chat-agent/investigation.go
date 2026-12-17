package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

var errDevOpsExecution = errors.New("DevOps execution did not complete all required steps")

const investigationKey = "investigation_report"
const readInstructions = `This turn is a read-only investigation. Use only these capabilities:
- devops-tool: get_pods, describe_resource, get_pod_logs
- devops-observability-tool: query_logs, query_logs_range, find_traces, get_trace
- prometheus-query-tool: query_metrics, query_range, get_targets
- system-utilities-tool: get_current_time, date_arithmetic
Never use kubectl_command, writes, notifications or other agents. Keep the requested time
window fixed. Report missing and unsupported checks. A nonzero exit_code is a failed check.
Describe only observed findings. Never infer health, safety or completion from missing evidence.`

type investigationKeyType struct{}
type investigationState struct {
	// Replaced between phases. Parallel step workers only read this map.
	admitted map[string]string
	outcome  string
	coverage *investigationCoverage
	text     string
}

func withInvestigation(ctx context.Context) context.Context {
	return context.WithValue(ctx, investigationKeyType{}, &investigationState{})
}
func investigation(ctx context.Context) *investigationState {
	state, _ := ctx.Value(investigationKeyType{}).(*investigationState)
	return state
}

type investigationGuard struct {
	budget orchestration.AgentInputProcessor
}

func (investigationGuard) Name() string                 { return "read-only-investigation" }
func (investigationGuard) RequireAfterPlanningSuccess() {}

func permittedRead(agent, cap string) bool {
	switch agent {
	case "devops-tool":
		return cap == "get_pods" || cap == "describe_resource" || cap == "get_pod_logs"
	case "devops-observability-tool":
		return cap == "query_logs" || cap == "query_logs_range" || cap == "get_trace" || cap == "find_traces"
	case "prometheus-query-tool":
		return cap == "query_range" || cap == "query_metrics" || cap == "get_targets"
	case "system-utilities-tool":
		return cap == "get_current_time" || cap == "date_arithmetic"
	}
	return false
}

func (investigationGuard) AfterPlanning(ctx context.Context, _ *core.PipelineContext, value any) (any, error) {
	state := investigation(ctx)
	if state == nil {
		return value, nil
	}
	plan, ok := value.(*orchestration.RoutingPlan)
	if !ok || plan == nil {
		return nil, errors.New("missing read-only plan")
	}
	admitted := make(map[string]string, len(plan.Steps))
	for _, step := range plan.Steps {
		cap, _ := step.Metadata["capability"].(string)
		if step.StepID == "" || admitted[step.StepID] != "" || !permittedRead(step.AgentName, cap) {
			return nil, errors.New("investigation plan contains an unsupported operation")
		}
		admitted[step.StepID] = step.AgentName + "/" + cap
	}
	state.admitted = admitted
	return plan, nil
}

func (g investigationGuard) ProcessInput(ctx context.Context, params map[string]any, step orchestration.ResultProcessorContext) (map[string]any, error) {
	if state := investigation(ctx); state != nil {
		key := state.admitted[step.StepID]
		// The default executor supplies the step ID and agent. Check the
		// capability too when supplied by a capability-aware executor.
		if !strings.HasPrefix(key, step.AgentName+"/") || (step.Capability != "" && key != step.AgentName+"/"+step.Capability) || params["data"] != nil {
			return nil, errors.New("unapproved investigation input")
		}
		if key == "devops-observability-tool/get_trace" && !validTraceTarget(params["trace_id"], telemetry.GetTraceContext(ctx).TraceID) {
			return nil, errors.New("trace lookup requires one target trace ID distinct from the current investigation")
		}
		if step.AgentName == "devops-tool" {
			for _, name := range []string{"namespace", "pod_name", "resource_type", "resource_name", "container"} {
				if raw, ok := params[name]; ok {
					v, ok := raw.(string)
					if !ok || strings.HasPrefix(v, "-") || strings.ContainsAny(v, " /\\\t\r\n") {
						return nil, fmt.Errorf("invalid investigation %s", name)
					}
				}
			}
		}
	}
	if g.budget != nil {
		return g.budget.ProcessInput(ctx, params, step)
	}
	return params, nil
}

func (investigationGuard) AfterExecution(ctx context.Context, _ *core.PipelineContext, value any) error {
	s := investigation(ctx)
	if s == nil {
		return nil
	}
	ex, ok := value.(*orchestration.ExecutionResult)
	if !ok || ex == nil {
		return errors.New("missing investigation evidence")
	}
	if ex.ClarificationNeeded != nil {
		s.text = ex.ClarificationNeeded.Question
		return nil
	}
	coverage, err := assessReads(ex, telemetry.GetTraceContext(ctx).TraceID)
	if err != nil {
		return err
	}
	s.coverage = &coverage
	s.outcome = "complete"
	if coverage.incomplete() {
		s.outcome = "partial"
	}
	return nil
}

func (investigationGuard) AfterSynthesis(ctx context.Context, _ *core.PipelineContext, answer string) (string, error) {
	s := investigation(ctx)
	if s == nil {
		return answer, nil
	}
	if s.coverage == nil {
		if s.text != "" {
			return s.text, nil
		}
		return "The investigation did not produce a supported report.", nil
	}
	if strings.TrimSpace(answer) == "" {
		return "", errors.New("empty investigation answer")
	}
	label := "Completed checks"
	if s.outcome == "partial" {
		label = "Partial investigation"
	}
	s.text = "**" + label + "** — " + s.coverage.Summary + "\n\n" + answer
	return s.text, nil
}

// Hooks that render text are optional framework extensions. Require the actual
// accepted answer here even if a hook failed open.
func (s *investigationState) accepted(result *orchestration.OrchestratorResponse, ex *orchestration.ExecutionResult) bool {
	if result == nil || ex == nil || len(result.Errors) != 0 || s.text == "" || s.text != result.Response {
		return false
	}
	id, err := orchestration.ExecutionRequestID(result, ex)
	if err != nil || id == "" || id != result.RequestID {
		return false
	}
	if result.Clarification != nil {
		return s.coverage == nil && s.text == result.Clarification.Question
	}
	return s.coverage != nil && s.outcome != ""
}

func (t *DevOpsChatAgent) registerInvestigation() {
	t.RegisterCapability(core.Capability{
		Name:         "devops_investigation_report",
		Endpoint:     "/query/report",
		Type:         core.CapabilityOrchestrator,
		Internal:     true,
		Description:  "Stateless read-only investigation. Report coverage never authorizes an action.",
		InputTypes:   []string{"json"},
		OutputTypes:  []string{"json"},
		Handler:      t.handleInvestigation,
		InputSummary: &core.SchemaSummary{RequiredFields: []core.FieldHint{{Name: "query", Type: "string", Description: "Investigation scope, checks and time window"}}},
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "request_id", Type: "string", Description: "Child request ID"},
				{Name: "response", Type: "string", Description: "Investigation answer or question"},
			},
			OptionalFields: []core.FieldHint{
				{Name: "outcome", Type: "string", Description: "complete or partial for reports"},
				{Name: "coverage", Type: "object", Description: "Observations and gaps"},
				{Name: "clarification", Type: "object", Description: "Missing input"},
				{Name: "usage", Type: "object", Description: "Total model usage"},
				{Name: "usage_by_phase", Type: "object", Description: "Model usage by phase"},
			},
		},
	})
}

// Exactly one query, either direct or inside the standard data wrapper.
func investigationQuery(r io.Reader) (string, error) {
	decoder := json.NewDecoder(r)
	var query string
	invalid := errors.New("expected a single nonblank query")
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return "", invalid
	}
	field, err := decoder.Token()
	if err != nil {
		return "", invalid
	}
	wrapped := field == "data"
	if wrapped {
		open, err = decoder.Token()
		if err != nil || open != json.Delim('{') {
			return "", invalid
		}
		field, err = decoder.Token()
		if err != nil {
			return "", invalid
		}
	}
	if field != "query" || decoder.Decode(&query) != nil || strings.TrimSpace(query) == "" {
		return "", invalid
	}
	close, err := decoder.Token()
	if err != nil || close != json.Delim('}') {
		return "", invalid
	}
	if wrapped {
		close, err = decoder.Token()
		if err != nil || close != json.Delim('}') {
			return "", invalid
		}
	}
	if _, err = decoder.Token(); err != io.EOF {
		return "", invalid
	}
	return query, nil
}

func (t *DevOpsChatAgent) handleInvestigation(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		return
	}
	start := time.Now()
	status := "failure"
	ctx := r.Context()
	defer func() { recordChatOutcome(start, "investigation", status) }()
	send := func(code int, body map[string]any) {
		if err := writeJSON(w, code, body); err != nil {
			status = "failure"
			telemetry.RecordSpanError(ctx, err)
			t.Logger.ErrorWithContext(ctx, "Investigation delivery failed", map[string]any{"status": status, "operation": "investigation", "error_type": "response_write", "request_id": body["request_id"]})
		}
	}
	fail := func(code int, message, id string) {
		body := map[string]any{"success": false, "outcome": "failed", "error": message}
		if id != "" {
			body["request_id"] = id
		}
		send(code, body)
	}
	if r.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "POST required", "")
		return
	}
	query, err := investigationQuery(r.Body)
	if err != nil {
		fail(http.StatusBadRequest, err.Error(), "")
		return
	}
	orch := t.GetOrchestrator()
	if orch == nil {
		fail(http.StatusServiceUnavailable, "Orchestrator initializing", "")
		return
	}
	ctx = withInvestigation(orchestration.WithRequestMode(ctx, orchestration.RequestModeNonStreaming))
	ctx = orchestration.WithMetadata(ctx, map[string]any{investigationKey: true})
	result, ex, err := orch.ProcessRequestWithExecution(ctx, query, map[string]any{core.EnrichmentRAGContext: readInstructions})
	id, _ := orchestration.ExecutionRequestID(result, ex)
	telemetry.SetSpanAttributes(ctx, attribute.String("request_id", id))
	s := investigation(ctx)
	if orchestration.IsInterrupted(err) {
		status = "awaiting_approval"
		fail(http.StatusConflict, "Investigation requires approval", id)
		return
	}
	if err != nil || ctx.Err() != nil || !s.accepted(result, ex) {
		var provider core.ProviderError
		if errors.As(err, &provider) && provider.StatusCode() >= 400 && provider.StatusCode() < 500 {
			status = "provider_error"
			telemetry.RecordSpanError(ctx, errors.New("investigation provider rejected the request"))
			t.Logger.WarnWithContext(ctx, "Investigation provider rejected the request", map[string]any{
				"operation": "investigation", "status": status, "request_id": id,
				"status_code": provider.StatusCode(), "provider": provider.Provider(),
				"model": provider.Model(), "duration_ms": time.Since(start).Milliseconds(),
			})
			fail(provider.StatusCode(), "AI provider rejected the investigation request", id)
			return
		}
		status = chatFailureType(errors.Join(err, ctx.Err()), "failure")
		telemetry.RecordSpanError(ctx, errors.New("investigation did not produce an accepted report"))
		t.Logger.ErrorWithContext(ctx, "Investigation failed", map[string]any{
			"operation": "investigation", "status": status, "error_type": "report_unavailable", "request_id": id,
			"duration_ms": time.Since(start).Milliseconds(),
		})
		code := http.StatusInternalServerError
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = http.StatusGatewayTimeout
		}
		fail(code, "Investigation could not substantiate a report", id)
		return
	}
	body := map[string]any{"request_id": id, "response": s.text}
	if result.Clarification != nil {
		status = "clarification"
		body["clarification"] = result.Clarification
	} else {
		status = s.outcome
		body["outcome"], body["coverage"] = status, s.coverage
	}
	if result.Usage != nil {
		body["usage"], body["usage_by_phase"] = result.Usage, result.UsageByPhase
	}
	send(http.StatusOK, body)
	if status == "failure" {
		return
	}
	telemetry.SetSpanAttributes(ctx, attribute.String("investigation.outcome", status))
	t.Logger.InfoWithContext(ctx, "Investigation response", map[string]any{"operation": "investigation", "request_id": id, "status": status, "duration_ms": time.Since(start).Milliseconds()})
}
