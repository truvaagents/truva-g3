package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

func (a *PRReviewAgent) HandlePullRequestReview(ctx context.Context, task *core.Task, reporter core.ProgressReporter) (err error) {
	startedAt := time.Now()
	requestID, _ := task.Input["request_id"].(string)
	if requestID == "" {
		requestID = task.ID
	}
	endSpan := func() {}
	defer func() {
		defer endSpan()
		telemetry.Histogram("github_pr_review.task_duration_ms", float64(time.Since(startedAt).Milliseconds()))
		if err != nil {
			a.recordTaskFailure(ctx, "review_pr", "PR review failed", err, map[string]any{
				"task_id":     task.ID,
				"request_id":  requestID,
				"duration_ms": time.Since(startedAt).Milliseconds(),
			})
			telemetry.Counter("github_pr_review.tasks_processed_total", "status", reviewOutcome(err), "decision", "")
		}
	}()
	ctx, err = restoreTaskParent(ctx, task.Input)
	if err != nil {
		return err
	}
	ctx, err = telemetry.WithBaggageExact(ctx, "request_id", requestID)
	if err != nil {
		return fmt.Errorf("restore request correlation: %w", err)
	}
	ctx, endSpan = startReviewSpan(ctx, "review.pull_request", task)
	input, err := ParseReviewPRInput(task.Input)
	if err != nil {
		return err
	}
	if !a.Config.AllowedRepos.Contains(input.Owner + "/" + input.Repo) {
		return fmt.Errorf("repository is not configured for review")
	}
	repositoryID, _ := task.Input["webhook_repository_id"].(string)
	if repositoryID != "" && task.Result != nil {
		return a.resumeWebhookDraft(ctx, task, input, repositoryID)
	}
	report(reporter, 1, 5, 5, "Reading PR", "Reading pinned changes and existing discussion")
	bundle, err := a.ToolClient.GetPRBundle(ctx, input)
	if err != nil {
		return err
	}
	if repositoryID != "" && fmt.Sprint(bundle.Profile.RepositoryID) != repositoryID {
		return fmt.Errorf("webhook repository identity differs from the review profile")
	}
	skipped, err := a.readReviewSources(ctx, &bundle)
	if err != nil {
		return err
	}
	recordReviewCoverage("source", skipped)
	report(reporter, 2, 5, 30, "Reviewing source", "Analyzing exact head and merge-base source")
	plan, omitted, err := a.PlanShards(ctx, bundle)
	if err != nil {
		return err
	}
	skipped = append(skipped, omitted...)
	recordReviewCoverage("planning", omitted)
	analysis, err := a.analyzeReviewShards(ctx, bundle, plan, input.ReviewFocus)
	if err != nil {
		return err
	}
	skipped = append(skipped, analysis.gaps...)
	if bundle.InventoryIncomplete {
		skipped = append(skipped, SkippedFile{"(dependencies)", "Dependency applicability is unknown for omitted changed paths."})
	}

	executionIDs := []string{}
	for _, run := range analysis.runs {
		if run == nil {
			continue
		}
		evidence := run.evidenceBundle()
		bundle.ObservedSources = append(bundle.ObservedSources, evidence.ObservedSources...)
		gaps := run.coverageGaps()
		skipped = append(skipped, gaps...)
		recordReviewCoverage("investigation", gaps)
		if run.executionID != "" {
			executionIDs = append(executionIDs, run.executionID)
		}
	}
	reports := reportsFromInvestigations(bundle, analysis.runs)
	for _, report := range reports {
		if dependencyCoverageIncomplete(report) {
			// The validated specialist report already carries graph and other
			// coverage gaps. Add only distinct comparison limitations here.
			if len(report.Limitations) == 0 && analysis.dependency != nil && slices.ContainsFunc(analysis.dependency.Gaps, func(gap SkippedFile) bool {
				return gap.Path == report.Path
			}) {
				continue
			}
			reasons := report.Limitations
			if len(reasons) == 0 {
				reasons = []string{"the available receipts do not establish complete dependency coverage"}
			}
			for _, reason := range reasons {
				if !slices.Contains(skipped, SkippedFile{report.Path, reason}) {
					skipped = append(skipped, SkippedFile{report.Path, reason})
				}
			}
			telemetry.Counter("github_pr_review.coverage_gaps_total", "stage", "dependencies")
		}
	}
	findings := analysis.findings
	var securityID string
	if analysis.security != nil {
		securityID = analysis.security.RequestID
		specialist, gaps := a.verifySecurityFindings(ctx, &bundle, analysis.security.Findings)
		skipped = append(skipped, gaps...)
		findings = append(specialist, findings...)
	}
	a.readSupportingBaseEvidence(ctx, &bundle, findings)
	verified, rejected := verifyEvidence(bundle, findings)
	recordDroppedFindings("verification", len(findings)-len(verified))
	for range rejected {
		telemetry.Counter("github_pr_review.coverage_gaps_total", "stage", "verification")
	}
	for _, finding := range verified {
		telemetry.Counter("github_pr_review.findings_total", "severity", finding.Severity, "stage", "verified")
	}
	verified, previouslyReported := a.matchPriorReviews(ctx, bundle, verified, &analysis)
	if analysis.repeatMatchID != "" {
		executionIDs = append(executionIDs, analysis.repeatMatchID)
	}
	recordDroppedFindings("prior_review_match", previouslyReported)
	result := ReviewTaskResult{
		SecurityReviewID:  securityID,
		Status:            "completed",
		Owner:             input.Owner,
		Repo:              input.Repo,
		PullNumber:        input.PullNumber,
		HeadSHA:           bundle.HeadSHA,
		Decision:          decideEvent(verified, a.Config),
		Findings:          verified,
		RejectedFindings:  rejected,
		SkippedFiles:      skipped,
		PostStatus:        "skipped",
		DependencyReports: reports,
	}
	if len(skipped) > 0 || len(rejected) > 0 {
		result.Status = "partial"
		result.Decision = "COMMENT"
	}
	result.OrchestrationIDs = executionIDs
	result.ModelCalls = analysis.modelCalls
	result.PreviouslyReportedFindings = previouslyReported
	a.summarizeReview(ctx, bundle, analysis, &result)
	if result.SummaryStatus == "ready" {
		result.Payload = renderPublication(bundle, result)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	task.Result = result
	// Save the exact draft before posting so a retry can reconcile the same
	// publication. After this handler returns, the queue worker or the
	// synchronous runner persists the task's final state.
	if err := a.TaskStore.Update(ctx, task); err != nil {
		return fmt.Errorf("retain draft: %w", err)
	}
	report(reporter, 4, 5, 90, "Publishing", "Applying configured posting policy")
	if a.ShouldPostReview(ctx, input, bundle, result) {
		if repositoryID != "" {
			if err := a.webhookTasks.renew(ctx, task.ID); err != nil {
				return err
			}
		}
		a.publishResult(ctx, &result, false)
	}
	task.Result = result
	telemetry.Counter("github_pr_review.tasks_processed_total", "status", result.Status, "decision", result.Decision)
	logStatus := "success"
	if result.Status == "partial" {
		logStatus = "partial"
	}
	a.Logger.InfoWithContext(ctx, "PR review completed", map[string]any{
		"operation":     "review_pr",
		"task_id":       task.ID,
		"request_id":    requestID,
		"status":        logStatus,
		"duration_ms":   time.Since(startedAt).Milliseconds(),
		"head_sha":      bundle.HeadSHA,
		"findings":      len(verified),
		"coverage_gaps": len(skipped),
		"post_status":   result.PostStatus,
	})
	if a.Episodic != nil {
		confidence := EventConfidence(result.Findings)
		if result.Status == "partial" {
			confidence = 0
		}
		if e := a.Episodic.RecordEvent(ctx, core.AgentEvent{
			AgentName:   "github-pr-review-agent",
			AgentDomain: "infrastructure",
			ActionType:  "review_completed",
			EntityType:  "pull_request",
			EntityID:    fmt.Sprintf("%s/%s#%d", input.Owner, input.Repo, input.PullNumber),
			Summary:     fmt.Sprintf("PR review: %d supported findings, publication %s", len(result.Findings), result.PostStatus),
			Outcome:     result.Status,
			Confidence:  confidence,
			TraceID:     telemetry.GetTraceContext(ctx).TraceID,
			RequestID:   task.ID,
			Scope:       core.ScopeSharedDomain,
			Metadata:    map[string]string{"task_id": task.ID, "head_sha": bundle.HeadSHA, "github_url": result.GitHubReviewURL},
		}); e != nil {
			a.Logger.WarnWithContext(ctx, "PR review memory event failed", map[string]any{
				"operation": "review_pr", "request_id": requestID, "status": "failure",
				"error_type": "memory_write_error", "error": "could not record review memory event",
			})
		}
	}
	report(reporter, 5, 5, 100, "Complete", "Review finished")
	return nil
}

func (a *PRReviewAgent) resumeWebhookDraft(ctx context.Context, task *core.Task, input ReviewPRInput, repositoryID string) error {
	raw, err := json.Marshal(task.Result)
	if err != nil {
		return err
	}
	var draft ReviewTaskResult
	if err := json.Unmarshal(raw, &draft); err != nil {
		return err
	}
	if draft.Owner != input.Owner || draft.Repo != input.Repo || draft.PullNumber != input.PullNumber || draft.HeadSHA != input.HeadSHA {
		return fmt.Errorf("retained review identity differs from webhook intent")
	}
	if draft.SummaryStatus != "ready" || draft.ReviewID > 0 || draft.PostStatus == "failed" || !input.PostReview {
		return nil
	}
	profile, err := a.ToolClient.ResolveProfile(ctx, input)
	if err != nil {
		return err
	}
	if fmt.Sprint(profile.RepositoryID) != repositoryID ||
		profile.ID != draft.Payload.ProfileID || profile.Version != draft.Payload.ProfileVersion ||
		draft.Payload.PullNumber != input.PullNumber || draft.Payload.CommitID != input.HeadSHA || draft.Payload.ReviewKey == "" {
		return fmt.Errorf("retained publication payload does not match the review profile")
	}
	// The repository tool reconciles this exact key before checking the live
	// head for a new write. An already-posted review survives a subsequent push.
	if a.ShouldPostReview(ctx, input, PRBundleManifest{Profile: profile, HeadSHA: input.HeadSHA}, draft) {
		if err := a.webhookTasks.renew(ctx, task.ID); err != nil {
			return err
		}
		// The retained draft may still say skipped if the first worker stopped
		// before saving its receipt. Treat a failed lookup as inconclusive.
		a.publishResult(ctx, &draft, true)
		task.Result = draft
	}
	return nil
}

func parseFindings(raw string) ([]ReviewFinding, error) {
	content := strings.TrimSpace(raw)
	if strings.HasPrefix(content, "```") {
		content = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(content, "```json"), "```"), "```"))
	}
	var findings []ReviewFinding
	if strings.HasPrefix(content, "{") {
		var wrapper struct {
			Findings json.RawMessage `json:"findings"`
		}
		if err := json.Unmarshal([]byte(content), &wrapper); err != nil {
			return nil, err
		}
		content = string(wrapper.Findings)
	}
	if !strings.HasPrefix(strings.TrimSpace(content), "[") {
		return nil, fmt.Errorf("expected explicit findings array")
	}
	if err := json.Unmarshal([]byte(content), &findings); err != nil {
		return nil, err
	}
	for _, finding := range findings {
		validSeverity := finding.Severity == "blocking" || finding.Severity == "warning" || finding.Severity == "info"
		validPosition := finding.Path != "" && finding.Line > 0 && (finding.Side == "LEFT" || finding.Side == "RIGHT")
		validContent := strings.TrimSpace(finding.Claim) != "" && strings.TrimSpace(finding.Evidence) != "" && strings.TrimSpace(finding.Suggestion) != ""
		validConfidence := !math.IsNaN(finding.Confidence) && !math.IsInf(finding.Confidence, 0) && finding.Confidence >= 0 && finding.Confidence <= 1
		if !validSeverity || !validPosition || !validContent || !validConfidence {
			return nil, fmt.Errorf("invalid structured finding")
		}
	}
	return findings, nil
}

func verifyEvidence(bundle PRBundleManifest, findings []ReviewFinding) ([]ReviewFinding, []FindingRejection) {
	verified := []ReviewFinding{}
	gaps := []FindingRejection{}
	files := append([]ChangedFileEntry{}, bundle.ChangedFiles...)
	files = append(files, bundle.ContextFiles...)
	for _, finding := range findings {
		var completeSources []string
		ref := bundle.HeadSHA
		if finding.Side == "LEFT" {
			ref = bundle.MergeBaseSHA
		}
		var patch *string
		for _, file := range files {
			switch {
			case finding.Side == "LEFT" && file.dependencyPath(true) == finding.Path:
				if file.BeforeRead {
					completeSources = append(completeSources, file.Before)
				}
				if file.Path == finding.Path && file.Patch != nil {
					patch = file.Patch
				}
			case finding.Side != "LEFT" && file.Path == finding.Path:
				if file.SourceRead {
					completeSources = append(completeSources, file.Source)
				}
				if file.Patch != nil {
					patch = file.Patch
				}
			}
		}
		locationVerified := false
		for _, observed := range bundle.ObservedSources {
			if observed.Path != finding.Path || observed.Ref != ref || observed.StartLine < 1 {
				continue
			}
			if observed.Complete && observed.StartLine == 1 {
				completeSources = append(completeSources, observed.Text)
			}
			locationVerified = locationVerified || findingQuoteOnLine(observed.Text, finding.Line-observed.StartLine, finding.Evidence)
		}
		for _, source := range completeSources {
			locationVerified = locationVerified || findingQuoteOnLine(source, finding.Line-1, finding.Evidence)
		}
		relocated := !locationVerified
		if relocated {
			line, ok := uniqueFindingLine(completeSources, finding.Evidence)
			if !ok {
				gaps = append(gaps, FindingRejection{Path: finding.Path, Line: finding.Line, Side: finding.Side, Reason: "This candidate was rejected because its quoted evidence could not be located unambiguously. Findings in the accepted findings list remain verified."})
				continue
			}
			finding.Line, finding.RelatedAnchor = line, nil
		}
		inline := !relocated && patch != nil && findingMappable(finding, parseValidPositions(*patch))
		// GitHub permits inline comments on unchanged context. Only an actual
		// edit at the citation can support an introduced finding.
		changed := inline && finding.Origin == "introduced" && findingMappable(finding, parseChangedPositions(*patch))
		finding.Origin = verifiedFindingOrigin(bundle, finding, changed)
		finding.EvidenceLineHash = ""
		anchor := finding.RelatedAnchor
		if anchor != nil && (inline || !relatedAnchorMappable(bundle, anchor) ||
			publicationText(anchor.Path) != anchor.Path || privateFinding(anchor.Rationale, anchor.Evidence, "")) {
			finding.RelatedAnchor = nil
		}
		finding.Inline = inline || finding.RelatedAnchor != nil
		if publicationText(finding.Path) != finding.Path {
			gaps = append(gaps, FindingRejection{Path: "(sensitive path)", Reason: "finding location withheld"})
			continue
		}
		if finding.Sensitive || privateFinding(finding.Claim, finding.Evidence, finding.Suggestion) || publicationText(finding.BaseEvidence) != finding.BaseEvidence {
			finding.Sensitive = true
			finding.Claim, finding.Evidence, finding.Suggestion = privateClaim, "", privateFix
			finding.BaseEvidence = ""
			finding.RelatedAnchor = nil
			finding.Inline = inline
		}
		finding.EvidenceStatus = "verified"
		verified = append(verified, finding)
	}
	return MergeAndDedupeFindings(verified), gaps
}

func findingQuoteOnLine(source string, offset int, quote string) bool {
	lines := strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n")
	if offset < 0 || offset >= len(lines) {
		return false
	}
	quote = strings.Trim(strings.TrimRight(strings.ReplaceAll(quote, "\r\n", "\n"), "\n"), " \t")
	if !strings.Contains(quote, "\n") {
		return quote != "" && strings.Contains(lines[offset], quote)
	}
	return quoteStartsOnLine(lines, offset, quote)
}

// Relocation requires the same unique complete excerpt in every complete pinned read.
func uniqueFindingLine(sources []string, evidence string) (int, bool) {
	quote := strings.TrimSpace(strings.ReplaceAll(evidence, "\r\n", "\n"))
	if quote == "" {
		return 0, false
	}
	var location int
	for _, source := range sources {
		var matched int
		lines := strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n")
		for i := range lines {
			end := i + 1 + strings.Count(quote, "\n")
			if end <= len(lines) && strings.TrimSpace(strings.Join(lines[i:end], "\n")) == quote {
				if matched != 0 {
					return 0, false
				}
				matched = i + 1
			}
		}
		if matched == 0 || (location != 0 && location != matched) {
			return 0, false
		}
		location = matched
	}
	return location, location != 0
}

func decideEvent(findings []ReviewFinding, cfg *ReviewConfig) string {
	if cfg.AllowRequestChanges {
		for _, f := range findings {
			if f.Origin == "introduced" && f.Severity == "blocking" && f.Confidence >= cfg.RequestChangesMinConfidence {
				return "REQUEST_CHANGES"
			}
		}
	}
	return "COMMENT"
}

const cleanReviewAcknowledgment = "Review completed. The reviewed changes look good, with no actionable issues found."

func ParseReviewPRInput(values map[string]any) (ReviewPRInput, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return ReviewPRInput{}, err
	}
	var input ReviewPRInput
	if err = json.Unmarshal(raw, &input); err != nil {
		return input, err
	}
	if input.Owner == "" || input.Repo == "" || strings.ContainsAny(input.Owner+input.Repo, "/\\ \t\r\n") || input.PullNumber <= 0 {
		return input, fmt.Errorf("owner, repo and positive integer pull_number are required")
	}
	if input.ReviewDepth != "" && input.ReviewDepth != "standard" {
		return input, fmt.Errorf("review_depth supports only standard")
	}
	if input.ReviewFocus != "" && input.ReviewFocus != "security" {
		return input, fmt.Errorf("review_focus supports only security")
	}
	if len(input.RequestKey) > 128 {
		return input, fmt.Errorf("request_key exceeds 128 bytes")
	}
	return input, nil
}

func report(r core.ProgressReporter, step, total, pct int, name, message string) {
	if r != nil {
		_ = r.Report(&core.TaskProgress{CurrentStep: step, TotalSteps: total, StepName: name, Percentage: float64(pct), Message: message})
	}
}
