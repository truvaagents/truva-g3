package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const finalSummaryMode = "final_summary"
const summaryModelCalls = 2
const maxSummaryPatchExcerpt = 2 << 10
const maxSummaryPatchEvidence = 24 << 10

var errSummaryBudget = errors.New("review inventory and verified report exceed the summary input budget")

func (a *PRReviewAgent) summarizeReview(ctx context.Context, bundle PRBundleManifest, analysis reviewAnalysis, result *ReviewTaskResult) {
	result.SummaryStatus, result.SummaryError = "unavailable", "generation_failed"
	budget := min(a.Config.MaxWholePRTokens, a.Config.ModelInputTokens-a.Config.OutputTokens-a.Config.TokenSafetyMargin-len(reviewInstructions))
	raw, err := reviewSummaryInput(bundle, *result, budget)
	if err != nil {
		if errors.Is(err, errSummaryBudget) {
			result.SummaryError = "summary_budget_exceeded"
		}
		return
	}
	run := &investigationRun{mode: finalSummaryMode, bundle: bundle, initial: string(raw), callBudget: analysis.callBudget}
	answer, err := a.investigate(ctx, run, "Summarize the current verified review. Enter final_summary mode. Plan a terminal empty plan. Write the review body without mentioning delivery or publication status. Return only a JSON object with a summary string.")
	if run.executionID != "" {
		result.OrchestrationIDs = append(result.OrchestrationIDs, run.executionID)
	}
	result.ModelCalls = int(analysis.callBudget.calls.Load())
	if err != nil {
		return
	}
	var output map[string]string
	if json.Unmarshal([]byte(answer), &output) != nil || len(output) != 1 || strings.TrimSpace(output["summary"]) == "" || len(output["summary"]) > 16<<10 {
		result.SummaryError = "invalid_summary"
		return
	}
	result.Summary = formatReviewSummary(*result, publicationText(strings.TrimSpace(output["summary"])))
	result.SummaryStatus, result.SummaryError = "ready", ""
}

type summaryChangedFile struct {
	Path           string          `json:"path"`
	PreviousPath   string          `json:"previous_path,omitempty"`
	Status         string          `json:"status"`
	Additions      int             `json:"additions"`
	Deletions      int             `json:"deletions"`
	HeadSourceRead bool            `json:"head_source_read,omitempty"`
	BaseSourceRead bool            `json:"merge_base_source_read,omitempty"`
	PreviewStatus  string          `json:"summary_preview_status"`
	PatchExcerpt   json.RawMessage `json:"untrusted_patch_excerpt"`
}

func reviewSummaryInput(bundle PRBundleManifest, result ReviewTaskResult, budget int) ([]byte, error) {
	// These fields are already source-verified and deduplicated. Reduce raw
	// receipts to their factual accounting and canonical classifications.
	dependencies := append([]DependencyReport(nil), result.DependencyReports...)
	for i, report := range dependencies {
		var head, base advisorySnapshot
		_ = json.Unmarshal(report.Head, &head)
		_ = json.Unmarshal(report.Base, &base)
		head.Findings, base.Findings = nil, nil
		dependencies[i].Head, _ = json.Marshal(head)
		dependencies[i].Base, _ = json.Marshal(base)
	}
	// The same text can become a draft or a published review. Delivery state
	// and retained publication details belong to the task response only.
	input := struct {
		Owner                      string               `json:"owner"`
		Repo                       string               `json:"repo"`
		PullNumber                 int                  `json:"pull_number"`
		HeadSHA                    string               `json:"head_sha"`
		Status                     string               `json:"review_status"`
		Findings                   []ReviewFinding      `json:"findings"`
		PreviouslyReportedFindings int                  `json:"previously_reported_findings,omitempty"`
		RejectedFindings           []FindingRejection   `json:"rejected_findings,omitempty"`
		SkippedFiles               []SkippedFile        `json:"review_coverage_gaps"`
		DependencyReports          []DependencyReport   `json:"dependency_reports,omitempty"`
		InventoryIncomplete        bool                 `json:"change_inventory_incomplete"`
		Changes                    []summaryChangedFile `json:"changes"`
	}{
		Owner: result.Owner, Repo: result.Repo, PullNumber: result.PullNumber, HeadSHA: result.HeadSHA,
		Status: result.Status, Findings: result.Findings, PreviouslyReportedFindings: result.PreviouslyReportedFindings,
		RejectedFindings: result.RejectedFindings, SkippedFiles: result.SkippedFiles, DependencyReports: dependencies,
		InventoryIncomplete: bundle.InventoryIncomplete,
		Changes:             make([]summaryChangedFile, len(bundle.ChangedFiles)),
	}
	for i, file := range bundle.ChangedFiles {
		status := "missing"
		if file.Patch != nil && *file.Patch != "" {
			status = "omitted"
		}
		input.Changes[i] = summaryChangedFile{
			Path: file.Path, PreviousPath: file.PreviousPath, Status: file.Status, Additions: file.Additions,
			Deletions: file.Deletions, HeadSourceRead: file.SourceRead, BaseSourceRead: file.BeforeRead, PreviewStatus: status,
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	if len(raw) > budget {
		return nil, errSummaryBudget
	}
	remaining := min(budget-len(raw), maxSummaryPatchEvidence)
	for i, file := range bundle.ChangedFiles {
		if input.Changes[i].PreviewStatus == "missing" || remaining <= 0 {
			continue
		}
		text := truncateString(*file.Patch, maxSummaryPatchExcerpt)
		status := "clipped"
		if file.PatchComplete && text == *file.Patch {
			status = "complete"
		}
		encoded, err := json.Marshal(text)
		if err != nil {
			return nil, err
		}
		// Each preview replaces a JSON null and the original status string.
		cost := len(encoded) - len("null") + len(status) - len("omitted")
		if cost > remaining {
			continue
		}
		input.Changes[i].PreviewStatus = status
		input.Changes[i].PatchExcerpt = encoded
		remaining -= cost
	}
	return json.Marshal(input)
}

func formatReviewSummary(result ReviewTaskResult, summary string) string {
	var text strings.Builder
	if result.Status == "partial" {
		text.WriteString("Partial review.\n\n")
	} else if len(result.Findings) == 0 && len(result.RejectedFindings) == 0 && result.PreviouslyReportedFindings == 0 && !hasOutstandingAdvisories(result.DependencyReports) {
		text.WriteString(cleanReviewAcknowledgment + "\n\n")
	}
	// Keep introduced advisory details ahead of the prose so publication's
	// body limit cannot omit them when the model writes a long overview.
	appendIntroducedAdvisories(&text, result.DependencyReports)
	text.WriteString(summary)
	for _, f := range result.Findings {
		fmt.Fprintf(&text, "\n\n- %s:%d (%s) — %s", f.Path, f.Line, f.Side, formatFindingBody(f))
	}
	return publicationText(text.String())
}

func appendIntroducedAdvisories(text *strings.Builder, reports []DependencyReport) {
	const maxMatches = 10
	type match struct {
		path string
		DependencyChange
	}
	var matches []match
	for _, report := range reports {
		for _, change := range report.Changes {
			if change.Change == "introduced" {
				matches = append(matches, match{path: report.Path, DependencyChange: change})
			}
		}
	}
	if len(matches) == 0 {
		return
	}
	slices.SortStableFunc(matches, func(a, b match) int {
		aRank, _ := advisorySeverity(a.Severity)
		bRank, _ := advisorySeverity(b.Severity)
		return cmp.Or(cmp.Compare(aRank, bRank), cmp.Compare(a.path, b.path),
			cmp.Compare(a.Component, b.Component), cmp.Compare(a.Version, b.Version), slices.Compare(a.IDs, b.IDs))
	})
	text.WriteString("### Introduced dependency advisory matches\n\n")
	for _, change := range matches[:min(maxMatches, len(matches))] {
		_, severity := advisorySeverity(change.Severity)
		fmt.Fprintf(text, "- **%s** — %s at %s in %s", severity, advisoryCode(change.Component), advisoryCode(change.Version), advisoryCode(change.path))
		if len(change.IDs) > 0 {
			fmt.Fprintf(text, " — %s", advisoryCode(change.IDs[0]))
		}
		if change.Fixed != "" {
			fmt.Fprintf(text, ". Fixed version %s", advisoryCode(change.Fixed))
		}
		text.WriteByte('\n')
	}
	if len(matches) > maxMatches {
		fmt.Fprintf(text, "\n%d more introduced matches are in the retained review.\n", len(matches)-maxMatches)
	}
	text.WriteByte('\n')
}

// Use the advisory source's severity order across all reviewed manifests.
func advisorySeverity(label string) (int, string) {
	switch strings.ToUpper(strings.TrimSpace(label)) {
	case "CRITICAL":
		return 0, "Critical"
	case "HIGH":
		return 1, "High"
	case "MODERATE", "MEDIUM":
		return 2, "Moderate"
	case "LOW":
		return 3, "Low"
	default:
		return 4, "Unknown severity"
	}
}

func advisoryCode(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	value = strings.ReplaceAll(value, "`", "'")
	return "`" + truncateString(value, 180) + "`"
}

func verifiedFindingOrigin(bundle PRBundleManifest, finding ReviewFinding, changedLine bool) string {
	if finding.Side != "RIGHT" || (finding.Origin != "pre_existing" && finding.Origin != "introduced") {
		return "unknown"
	}
	basePath := finding.Path
	baseQuote := strings.TrimSpace(finding.BaseEvidence)
	if finding.Origin == "pre_existing" && baseQuote == "" {
		baseQuote = finding.Evidence
	}
	for _, file := range bundle.ChangedFiles {
		if file.Path != finding.Path {
			continue
		}
		if finding.Origin == "introduced" && changedLine && file.Status == "added" {
			return "introduced"
		}
		if finding.Origin == "introduced" && baseQuote == strings.TrimSpace(finding.Evidence) {
			// Identical excerpts do not show which behavior the edit introduced.
			return "unknown"
		}
		if file.PreviousPath != "" {
			basePath = file.PreviousPath
		}
		if file.BeforeRead && baseQuote != "" && strings.Contains(file.Before, baseQuote) &&
			(finding.Origin == "pre_existing" || changedLine) {
			return finding.Origin
		}
		break
	}
	for _, source := range bundle.ObservedSources {
		if source.Ref == bundle.MergeBaseSHA && source.Path == basePath && baseQuote != "" &&
			strings.Contains(source.Text, baseQuote) && (finding.Origin == "pre_existing" || changedLine) {
			return finding.Origin
		}
	}
	return "unknown"
}
