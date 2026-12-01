package main

import (
	"testing"

	"github.com/truvaagents/truva-g3/orchestration"
)

func TestCompleteEquivalentSearchClearsObligation(t *testing.T) {
	run := &investigationRun{bundle: PRBundleManifest{HeadSHA: "head", MergeBaseSHA: "base", Profile: RepositoryProfile{ID: "p", Version: "v"}}}
	failed := orchestration.StepResult{AgentName: "github-repository-tool", Capability: "search_repository_text",
		Parameters: map[string]any{"source_commit_sha": "head", "query": "sample", "max_results": 60}}
	run.capture(failed)
	if len(run.coverageGaps()) != 1 {
		t.Fatal("failed search lost its coverage gap")
	}
	done := orchestration.StepResult{AgentName: failed.AgentName, Capability: failed.Capability, Success: true,
		Parameters: map[string]any{"source_commit_sha": "head", "query": "sample", "max_results": 50, "case_sensitive": true},
		Response:   `{"success":true,"data":{"profile_id":"p","profile_version":"v","source_commit_sha":"head","query":"sample","complete":true}}`}
	run.capture(done)
	if len(run.coverageGaps()) != 1 {
		t.Fatal("a different case selector cleared the obligation")
	}
	delete(done.Parameters, "case_sensitive")
	run.capture(done)
	if len(run.coverageGaps()) != 0 {
		t.Fatal("the complete equivalent search did not clear the obligation")
	}
}
