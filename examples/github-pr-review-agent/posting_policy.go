package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

func (a *PRReviewAgent) ShouldPostReview(_ context.Context, input ReviewPRInput, bundle PRBundleManifest, result ReviewTaskResult) bool {
	postingEnabled := !a.Config.PostingDisabled && !a.Config.DryRun
	postingRequested := input.PostReview && bundle.Profile.ReviewEnabled
	repositoryAllowed := a.Config.AllowedRepos.Contains(input.Owner + "/" + input.Repo)
	headMatches := result.HeadSHA == bundle.HeadSHA
	decisionAllowed := result.Decision != "REQUEST_CHANGES" || a.Config.AllowRequestChanges
	return postingEnabled && postingRequested && repositoryAllowed && headMatches && decisionAllowed && result.SummaryStatus != "unavailable"
}

func renderPublication(bundle PRBundleManifest, result ReviewTaskResult) CreatePRReviewRequest {
	comments := BuildGitHubReviewComments(result.Findings)
	eligible := 0
	for _, finding := range result.Findings {
		if finding.Inline && publicationText(finding.Path) == finding.Path {
			eligible++
		}
	}
	body := publicationText(result.Summary)
	if eligible > len(comments) {
		body = fmt.Sprintf("%d additional findings are included in the review body or retained review task.\n\n", eligible-len(comments)) + body
	}
	req := CreatePRReviewRequest{
		PosterID:       reviewerPosterID,
		ProfileID:      bundle.Profile.ID,
		ProfileVersion: bundle.Profile.Version,
		PullNumber:     result.PullNumber,
		CommitID:       result.HeadSHA,
		Event:          result.Decision,
		Body:           publicationBody(body),
		Comments:       comments,
	}
	raw, _ := json.Marshal(req)
	digest := sha256.Sum256(raw)
	req.ReviewKey = "pr-review-" + hex.EncodeToString(digest[:])
	return req
}

func (a *PRReviewAgent) publishResult(ctx context.Context, result *ReviewTaskResult, recoveringDraft bool) {
	complete := a.observePublication(ctx, "publish_pull_request_review", "review", result.Decision)
	outcome := "unknown"
	defer func() { complete(outcome, result.PostStatus) }()
	receipt, err := a.ToolClient.CreatePRReview(ctx, result.Payload)
	if err != nil {
		var toolErr *ToolCallError
		refused := errors.As(err, &toolErr) && toolErr.Code != "REVIEW_OUTCOME_UNKNOWN"
		if refused {
			outcome = "failed"
		}
		// A failed reconciliation cannot disprove an earlier write or receipt.
		switch result.PostStatus {
		case "unknown":
		case "created", "existing":
			if result.ReviewID <= 0 || result.GitHubReviewURL == "" {
				result.PostStatus = "unknown"
			}
		default:
			result.PostStatus = "unknown"
			if refused && (!recoveringDraft || reviewWriteRefused(toolErr.Code)) {
				result.PostStatus = "failed"
			}
		}
		result.PostError = err.Error()
		if result.PostStatus == "unknown" && toolErr != nil && toolErr.Code == "REVIEW_JOURNAL_UNAVAILABLE" {
			result.PostError = "REVIEW_JOURNAL_UNAVAILABLE: publication could not be confirmed. Retry using the retained review."
		}
		return
	}
	result.PostStatus = receipt.Disposition
	outcome = receipt.Disposition
	result.GitHubReviewURL = receipt.HTMLURL
	result.ReviewID = receipt.ID
	result.PostError = ""
}

// The repository tool checks the journal before applying these rules to a
// new write. A service or lookup failure cannot settle a recovered draft.
func reviewWriteRefused(code string) bool {
	switch code {
	case "STALE_HEAD", "PR_NOT_OPEN", "PR_BASE_MISMATCH", "REVIEW_REJECTED":
		return true
	default:
		return false
	}
}

func MaxConfidence(findings []ReviewFinding) float64 {
	m := 0.0
	for _, f := range findings {
		if f.Confidence > m {
			m = f.Confidence
		}
	}
	return m
}

// EventConfidence returns the confidence value to attach to a shared-memory
// review event. For empty findings (clean review), 1.0 — high confidence in
// "nothing to flag." For non-empty, the highest per-finding confidence.
//
// Distinct from MaxConfidence because the posting gate semantics ("can a
// REQUEST_CHANGES proceed?") and the observability semantics ("how confident
// were we?") differ on the empty case: the gate must reject empty
// REQUEST_CHANGES, but operators reading the event should see "yes, we
// looked and found nothing."
func EventConfidence(findings []ReviewFinding) float64 {
	if len(findings) == 0 {
		return 1.0
	}
	return MaxConfidence(findings)
}

// AllFindingsHaveValidDiffPositions returns true iff every finding has a
// non-empty path, a positive line, and a side of LEFT or RIGHT. Evidence
// verification is responsible for making the line values match current diff
// positions; this check just guards against obviously-malformed entries.
func AllFindingsHaveValidDiffPositions(findings []ReviewFinding) bool {
	for _, f := range findings {
		if f.Path == "" || f.Line <= 0 {
			return false
		}
		if f.Side != "LEFT" && f.Side != "RIGHT" {
			return false
		}
	}
	return true
}

func BuildGitHubReviewComments(findings []ReviewFinding) []GitHubReviewComment {
	out := make([]GitHubReviewComment, 0, len(findings))
	for _, f := range findings {
		if !f.Inline || len(out) >= 30 {
			continue
		}
		path, line, side := f.Path, f.Line, f.Side
		if f.RelatedAnchor != nil {
			path, line, side = f.RelatedAnchor.Path, f.RelatedAnchor.Line, f.RelatedAnchor.Side
		}
		if publicationText(path) != path {
			continue
		}
		out = append(out, GitHubReviewComment{
			AllowSourceReply: !f.Sensitive && !privateFinding(f.Claim, f.Evidence, f.Suggestion),
			Path:             path,
			Line:             line,
			Side:             side,
			Body:             truncateString(publicationText(formatFindingBody(f)), 15000),
		})
	}
	return out
}

func formatFindingBody(f ReviewFinding) string {
	if f.Sensitive || privateFinding(f.Claim, f.Evidence, f.Suggestion) {
		return fmt.Sprintf("**%s** — %s\n\n_Suggestion:_ %s", severityLabel(f.Severity), privateClaim, privateFix)
	}
	// Single-line header + evidence/suggestion stacked below.
	// Keep it terse — GitHub review comments are scanned, not read.
	s := fmt.Sprintf("**%s** — %s", severityLabel(f.Severity), f.Claim)
	if f.Origin == "pre_existing" {
		s += " _(pre-existing)_"
	}
	if f.RelatedAnchor != nil {
		s += fmt.Sprintf("\n\n_Actual issue location:_ `%s:%d` (%s).\n\n_Relationship to this changed line:_ %s", f.Path, f.Line, f.Side, f.RelatedAnchor.Rationale)
	}
	if f.Evidence != "" {
		s += "\n\n" + "_Evidence:_ " + f.Evidence
	}
	if f.Suggestion != "" {
		s += "\n\n" + "_Suggestion:_ " + f.Suggestion
	}
	return s
}

func severityLabel(s string) string {
	switch s {
	case "blocking":
		return "Blocking"
	case "warning":
		return "Warning"
	case "info":
		return "Info"
	default:
		return s
	}
}

func publicationBody(summary string) string {
	if len(summary) <= 15000 {
		return summary
	}
	return truncateString(summary, 15000) + "\n\nReview details truncated; the complete review and dependency reports remain in the retained task."
}
