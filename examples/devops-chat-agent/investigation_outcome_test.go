package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/orchestration"
)

func fixtureRead(i int, exit int) orchestration.StepResult {
	body := fmt.Sprintf(`{"success":true,"data":{"exit_code":%d,"stdout":"pod-a Running"}}`, exit)
	return orchestration.StepResult{StepID: fmt.Sprintf("step-%d", i), AgentName: "devops-tool", Capability: "get_pods",
		Success: true, Response: body, DispatchCount: 1, Dispatches: []orchestration.StepDispatch{{Success: true, Response: body}}}
}

func TestInvestigationCoverage(t *testing.T) {
	for _, tc := range []struct{ good, skips int }{{46, 4}, {54, 1}} {
		ex := &orchestration.ExecutionResult{}
		for i := 0; i < tc.good; i++ {
			code := 0
			if i < 7 {
				code = 1
			}
			ex.Steps = append(ex.Steps, fixtureRead(i, code))
		}
		for i := 0; i < tc.skips+2; i++ {
			ex.Steps = append(ex.Steps, orchestration.StepResult{
				StepID: fmt.Sprintf("missing-%d", i), AgentName: "devops-observability-tool", Capability: "get_trace", Skipped: i >= 2})
		}
		c, err := assessReads(ex, "")
		if err != nil || c.Total != tc.good+tc.skips+2 || c.Successful != tc.good || c.Failed != 2 || c.DependencySkipped != tc.skips || c.Nonzero != 7 || !c.incomplete() || !strings.Contains(c.Summary, "get_trace") {
			t.Fatalf("%+v %v", c, err)
		}
	}
}

func TestInvestigationEvidence(t *testing.T) {
	good, bad := fixtureRead(1, 0), fixtureRead(2, 1)
	helper := orchestration.StepResult{AgentName: "system-utilities-tool", Capability: "get_current_time", Success: true}
	write := orchestration.StepResult{AgentName: "devops-tool", Capability: "rollout_restart"}
	failed := orchestration.StepResult{AgentName: "devops-tool", Capability: "get_pods"}
	missing := fixtureRead(2, 0)
	missing.Dispatches[0].Response = `{"success":true,"data":{"stdout":"no exit"}}`
	for _, tc := range []struct {
		name  string
		steps []orchestration.StepResult
		want  string
	}{
		{"complete", []orchestration.StepResult{good}, "complete"},
		{"all green with bad command", []orchestration.StepResult{good, bad}, "partial"},
		{"bad command alone", []orchestration.StepResult{bad}, "failed"},
		{"missing exit", []orchestration.StepResult{good, missing}, "partial"},
		{"helpers only", []orchestration.StepResult{helper, failed}, "failed"},
		{"all failed", []orchestration.StepResult{failed}, "failed"},
		{"mutation", []orchestration.StepResult{good, write}, "failed"},
		{"recovered identical read", []orchestration.StepResult{failed, good}, "complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := &orchestration.ExecutionResult{Steps: tc.steps, Success: true}
			c, err := assessReads(ex, "")
			got := "complete"
			if err != nil {
				got = "failed"
			} else if c.incomplete() {
				got = "partial"
			}
			if got != tc.want || !ex.Success {
				t.Fatalf("%s %+v %v", got, c, err)
			}
		})
	}
}

func TestReportGuards(t *testing.T) {
	guard := investigationGuard{}
	for _, cap := range []string{"scale_deployment", "rollout_restart", "kubectl_command", "unknown"} {
		ctx := withInvestigation(context.Background())
		plan := &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{{StepID: "a", AgentName: "devops-tool", Metadata: map[string]any{"capability": cap}}}}
		if _, err := guard.AfterPlanning(ctx, nil, plan); err == nil {
			t.Errorf("admitted %s", cap)
		}
		if _, err := guard.AfterPlanning(t.Context(), nil, plan); err != nil {
			t.Errorf("ordinary plan rejected %s", cap)
		}
	}
}

func TestRangeCoverage(t *testing.T) {
	rangeStep := func(id int, start, end string) orchestration.StepResult {
		step := fixtureRead(id, 0)
		step.AgentName, step.Capability = "prometheus-query-tool", "query_range"
		step.Dispatches[0].Parameters = map[string]any{"start": start, "end": end, "query": "vector(7)"}
		step.Dispatches[0].Response = `{"success":true,"data":{"query":"vector(7)","series":[{"values":[{"value":7}]}]}}`
		return step
	}
	epoch := rangeStep(1, "1700000000.125", "1700000060")
	relative := rangeStep(2, "now-1m", "now")
	relative.Dispatches[0].Response = strings.Replace(relative.Dispatches[0].Response, `"series"`, `"start":"2023-11-14T22:13:20.125Z","end":"2023-11-14T22:14:20Z","series"`, 1)
	ranges := &orchestration.ExecutionResult{Success: true, Steps: []orchestration.StepResult{epoch, relative}}
	coverage, err := assessReads(ranges, "")
	if err != nil || coverage.incomplete() || coverage.WindowStart != "2023-11-14T22:13:20.125Z" || coverage.WindowEnd != "2023-11-14T22:14:20Z" {
		t.Fatalf("absolute bounds: %+v %v", coverage, err)
	}
	for _, invalid := range []string{"now", "NaN", "1700000000.5.1", "1700000000000", "1700000060"} {
		ranges.Steps[0] = rangeStep(1, invalid, "1700000060")
		if c, e := assessReads(ranges, ""); e != nil || !c.incomplete() {
			t.Fatalf("invalid window %q: %+v %v", invalid, c, e)
		}
	}
	first := rangeStep(1, "2026-12-13T14:51:07Z", "2026-12-13T15:21:07Z")
	second := rangeStep(2, "2026-12-13T08:51:07-06:00", "2026-12-13T09:21:07-06:00")
	ex := &orchestration.ExecutionResult{Success: true, Steps: []orchestration.StepResult{first, second}}
	c, err := assessReads(ex, "")
	if err != nil || c.incomplete() || c.WindowStart != "2026-12-13T14:51:07Z" || c.WindowEnd != "2026-12-13T15:21:07Z" || !strings.Contains(c.Summary, c.WindowStart) {
		t.Fatalf("%+v %v", c, err)
	}
	ex.Steps[1].Dispatches[0].Parameters["end"] = "2026-12-13T15:22:07Z"
	c, err = assessReads(ex, "")
	if err != nil || !c.incomplete() || c.WindowStart != "" || c.WindowEnd != "" {
		t.Fatalf("%+v %v", c, err)
	}
	ex.Steps[0].Success = false
	ex.Success = false
	if c, err = assessReads(ex, ""); err != nil || !c.incomplete() {
		t.Fatalf("different window recovered an earlier failure: %+v %v", c, err)
	}
}

func TestInvestigationCheckpointAndResolvedInput(t *testing.T) {
	agent := &DevOpsChatAgent{}
	checkpoint := &orchestration.ExecutionCheckpoint{UserContext: map[string]any{investigationKey: true}}
	if _, _, err := agent.executeApprovedCheckpointResponse(t.Context(), checkpoint); err != errInvestigationResume {
		t.Fatalf("resume returned %v", err)
	}
	guard := investigationGuard{}
	ctx := withInvestigation(t.Context())
	plan := &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{{StepID: "step-1", AgentName: "devops-tool", Metadata: map[string]any{"capability": "get_pods"}}}}
	if _, err := guard.AfterPlanning(ctx, nil, plan); err != nil {
		t.Fatal(err)
	}
	step := orchestration.ResultProcessorContext{StepID: "step-1", AgentName: "devops-tool"}
	if _, err := guard.ProcessInput(ctx, map[string]any{"namespace": "default"}, step); err != nil {
		t.Fatal(err)
	}
	if _, err := guard.ProcessInput(ctx, map[string]any{"namespace": "--help"}, step); err == nil {
		t.Fatal("admitted a flag")
	}
	step.Capability = "rollout_restart"
	if _, err := guard.ProcessInput(ctx, nil, step); err == nil {
		t.Fatal("admitted an operation outside the approved plan")
	}
}

func TestTraceObservations(t *testing.T) {
	const self = "11111111111111111111111111111111"
	const target = "22222222222222222222222222222222"
	body := []byte(`{"trace_id":"22222222222222222222222222222222","spans":[{"span_id":"span"}]}`)
	for _, id := range []any{nil, self, []any{target, self}, "invalid", "0000000000000000", "3333333333333333", target} {
		useful, _ := readObservation("get_trace", body, map[string]any{"trace_id": id}, self)
		if useful != (id == target) {
			t.Errorf("lookup %v accepted=%v", id, useful)
		}
	}
	if useful, _ := readObservation("find_traces", []byte(`{"traces":[{"trace_id":"11111111111111111111111111111111"}]}`), nil, self); useful {
		t.Fatal("the investigation itself counted as evidence")
	}
	if useful, _ := readObservation("query_metrics", []byte(`{"query":"different","samples":[{"value":7}]}`), map[string]any{"query": "requested"}, self); useful {
		t.Fatal("mismatched metric query counted as evidence")
	}
}
