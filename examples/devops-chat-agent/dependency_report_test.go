package main

import (
	"context"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

func TestDependencyLimitationsSurviveRenderingAndStreaming(t *testing.T) {
	const limitation = "Go release comes from the declared minimum, not the actual build toolchain."
	const response = `{"success":true,"data":{"repository":"org/repo","source_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","request_id":"child","coverage":"complete","status":"complete","findings":[],"manifests":[{"manifest_path":"go.mod","source":"osv","components_checked":1,"finding_count":1,"complete":true,"transitive_included":true,"findings":[{"component":"example.org/library","version":"v1.0.0","advisory_ids":["TEST-1"],"url":"https://example.org/advisories/TEST-1"}],"limitations":["Go release comes from the declared minimum, not the actual build toolchain.","Advisory matches do not establish runtime reachability."]}]}}`
	state := &securityReportDelivery{}
	ctx := context.WithValue(t.Context(), securityReportContextKey{}, state)
	hook := securityReportHook{}
	steps := []orchestration.StepResult{{AgentName: "dependency-review-agent", Capability: "review_repository_dependencies", Success: true, Response: response}}
	if err := hook.AfterExecution(ctx, nil, &orchestration.ExecutionResult{Steps: steps}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(state.text, limitation) || !strings.Contains(state.text, "runtime reachability") {
		t.Fatal("authoritative qualifications were discarded")
	}
	if !strings.Contains(state.text, "No fixed version reported for this affected range · [Advisory](https://example.org/advisories/TEST-1)") {
		t.Fatal("missing remediation status or advisory link")
	}
	client := streamingReportClient{reportSynthesisClient{}}
	var streamed strings.Builder
	result, err := client.Stream(ctx, &core.AIRequest{Purpose: "synthesis"}, func(chunk core.StreamChunk) error {
		streamed.WriteString(chunk.Content)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := hook.AfterSynthesis(ctx, nil, result.Response.Content)
	if err != nil || stored != streamed.String() || !strings.Contains(stored, limitation) {
		t.Fatal("streamed and stored reports lost their shared limitations")
	}
}
