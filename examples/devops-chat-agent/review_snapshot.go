package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type chatReviewReceipt struct {
	step string
	data json.RawMessage
}

type pinnedFileReview struct {
	namespace, repository, path, commit, profile string
}

// A moving branch or an incomplete request cannot identify a prior check
// precisely enough to supersede its failure.
func pinnedFileReviewFor(step orchestration.StepResult) pinnedFileReview {
	if step.AgentName != "security-review-agent" || step.Capability != "review_repository_file_security" {
		return pinnedFileReview{}
	}
	owner, _ := step.Parameters["owner"].(string)
	repo, _ := step.Parameters["repo"].(string)
	path, _ := step.Parameters["path"].(string)
	commit, _ := step.Parameters["source_commit_sha"].(string)
	profile, _ := step.Parameters["profile_id"].(string)
	branch := step.Parameters["branch"]
	if owner == "" || repo == "" || path == "" || !reviewSHA.MatchString(commit) || (branch != nil && branch != "") {
		return pinnedFileReview{}
	}
	return pinnedFileReview{namespace: step.Namespace, repository: strings.ToLower(owner + "/" + repo), path: path, commit: commit, profile: profile}
}

func verifiedChatReceipt(step orchestration.StepResult, data json.RawMessage, valid bool) chatReviewReceipt {
	if !valid {
		return chatReviewReceipt{}
	}
	// The projection keeps cumulative findings, totals and material gaps
	// within each report's result slot. Raw receipts remain in the execution.
	var report map[string]json.RawMessage
	if json.Unmarshal(data, &report) != nil {
		return chatReviewReceipt{}
	}
	delete(report, "checked_components")
	delete(report, "summary")
	var resumeID string
	_ = json.Unmarshal(report["resume_id"], &resumeID)
	delete(report, "resume_id")
	delete(report, "scan_id")
	delete(report, "resumable")
	// The chat keeps continuation tokens in session metadata. Synthesis only
	// needs to know whether the specialist actually offered continuation.
	if reviewResumeID.MatchString(resumeID) {
		report["resumable"] = json.RawMessage("true")
	}
	if step.Capability == "review_repository_security" {
		var paths []map[string]json.RawMessage
		if json.Unmarshal(report["paths"], &paths) == nil {
			var limitations []map[string]json.RawMessage
			for _, path := range paths {
				if string(path["disposition"]) != `"reviewed"` {
					limitations = append(limitations, path)
				}
			}
			delete(report, "paths")
			report["paths_with_limitations"], _ = json.Marshal(limitations)
		}
	}
	if step.AgentName == "dependency-review-agent" {
		var manifests []map[string]json.RawMessage
		if json.Unmarshal(report["manifests"], &manifests) == nil {
			for _, manifest := range manifests {
				delete(manifest, "checked_components")
				delete(manifest, "version_sources")
			}
			report["manifests"], _ = json.Marshal(manifests)
		}
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return chatReviewReceipt{}
	}
	return chatReviewReceipt{step: step.StepID, data: raw}
}

func (s *securityReportDelivery) prepareSnapshot(receipts []chatReviewReceipt) {
	s.snapshots = make(map[string][]byte, len(receipts))
	s.projected = make(map[string]bool, len(receipts))
	for _, receipt := range receipts {
		// The prompt already identifies the step. Keep the envelope small so even
		// a short receipt can fit an allocation equal to its original byte size.
		s.snapshots[receipt.step], _ = json.Marshal(map[string]json.RawMessage{"review_snapshot": receipt.data})
	}
}

func (s *securityReportDelivery) projectedReview() bool {
	return !s.missingReceipt && len(s.snapshots) > 0 && len(s.projected) == len(s.snapshots)
}

type chatReviewSnapshotProcessor struct{ fallback orchestration.ResultProcessor }

func (p chatReviewSnapshotProcessor) ProcessForPrompt(ctx context.Context, raw string, budget int, step orchestration.ResultProcessorContext) string {
	state, _ := ctx.Value(securityReportContextKey{}).(*securityReportDelivery)
	if state == nil || !state.modelSummary || !state.reviewSteps[step.StepID] {
		return p.fallback.ProcessForPrompt(ctx, raw, budget, step)
	}

	projection, current := state.snapshots[step.StepID]
	if !current {
		projection = []byte(`{"review_receipt":"Use the latest verified snapshot. This earlier or unsuccessful step does not establish additional coverage."}`)
	}
	if len(projection) == 0 || len(projection) > budget {
		return p.fallback.ProcessForPrompt(ctx, raw, budget, step)
	}
	if current {
		state.projected[step.StepID] = true
	}
	orchestration.CaptureResultTrimMetadata(ctx, orchestration.ResultTrimMetadata{
		Method: "review_snapshot", OriginalBytes: len(raw), TrimmedBytes: len(projection), ContentLost: true, BudgetAllocated: budget,
	})
	return string(projection)
}

func reviewSynthesisCandidate(ctx context.Context, request *core.AIRequest) (bool, error) {
	state, _ := ctx.Value(securityReportContextKey{}).(*securityReportDelivery)
	if request == nil || request.Purpose != "synthesis" || state == nil || !state.modelSummary || !state.hold.Load() {
		return false, nil
	}
	if state.missingReceipt {
		return true, errors.New("a specialist check did not return a verified review receipt")
	}
	if !state.projectedReview() {
		return true, errors.New("verified review snapshot exceeds synthesis allocation or is unavailable")
	}
	// With an active skill, the framework encodes each tool result as a JSON
	// string before putting it into the prompt. Both forms carry the same receipt.
	if !strings.Contains(request.Prompt, `"review_snapshot"`) && !strings.Contains(request.Prompt, `\"review_snapshot\"`) {
		return true, errors.New("verified review snapshot is missing from the synthesis prompt")
	}
	return true, nil
}
