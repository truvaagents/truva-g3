package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

const unavailableSummary = `{"summary_status":"unavailable"}`
const maxDependencySnapshotBytes = 256 << 10

func (p *dependencyPass) summarySnapshot() ([]byte, error) {
	report := p.scan.report()
	// Artifact accounting replaces the raw advisory receipts. Keep the small
	// inventory proof when a comparison side has no manifest to check.
	for i := range report.Comparisons {
		if !bytes.Equal(report.Comparisons[i].Head, emptyAdvisories) {
			report.Comparisons[i].Head = nil
		}
		if !bytes.Equal(report.Comparisons[i].Base, emptyAdvisories) {
			report.Comparisons[i].Base = nil
		}
	}
	if len(report.Comparisons) > 0 {
		report.Findings = nil
	}
	type artifactAccounting struct {
		Path, SHA, Source, CheckedAt, CoverageScope string
		Checked, Matches, Skipped                   int
		ChecksComplete, GraphComplete, Truncated    bool
	}
	accounting := make([]artifactAccounting, 0, len(report.Manifests))
	for _, m := range report.Manifests {
		checked := 0
		if m.Checked != nil {
			checked = *m.Checked
		}
		accounting = append(accounting, artifactAccounting{
			Path: m.Path, SHA: m.SHA, Source: m.Source, CheckedAt: m.CheckedAt, CoverageScope: m.CoverageScope,
			Checked: checked, Matches: m.Count, Skipped: len(m.Skipped), ChecksComplete: m.ChecksComplete,
			GraphComplete: m.Transitive, Truncated: m.Truncated || m.CheckedComponentsTruncated,
		})
	}
	report.Manifests = nil
	return json.Marshal(map[string]any{
		"application_review_snapshot": report,
		"artifact_accounting":         accounting,
		"pull_request_artifact_scope": p.scan.PRScope != nil,
	})
}

type dependencySummaryProcessor struct{ fallback orchestration.ResultProcessor }

func (s dependencySummaryProcessor) ProcessForPrompt(ctx context.Context, raw string, budget int, step orchestration.ResultProcessorContext) string {
	p, _ := ctx.Value(passKey{}).(*dependencyPass)
	if p == nil {
		return s.fallback.ProcessForPrompt(ctx, raw, budget, step)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.snapshotSteps[step.StepID] && len(p.snapshot) > 0 && len(p.snapshot) <= budget && (p.snapshotStep == "" || p.snapshotStep == step.StepID) {
		p.snapshotStep = step.StepID
		p.projected = true
		orchestration.CaptureResultTrimMetadata(ctx, orchestration.ResultTrimMetadata{
			Method: "review_snapshot", OriginalBytes: len(raw), TrimmedBytes: len(p.snapshot), ContentLost: true, BudgetAllocated: budget,
		})
		return string(p.snapshot)
	}
	return s.fallback.ProcessForPrompt(ctx, raw, budget, step)
}

type dependencySummaryClient struct{ core.AIClient }

func (c dependencySummaryClient) Generate(ctx context.Context, request *core.AIRequest) (*core.AIResult, error) {
	if request.Purpose == "synthesis" {
		p, _ := ctx.Value(passKey{}).(*dependencyPass)
		if p == nil || !p.finalized || !p.projected {
			return nil, errors.New("dependency synthesis snapshot unavailable")
		}
	}
	result, err := core.GenerateAI(ctx, c.AIClient, request)
	if err == nil && request.Purpose == "synthesis" && result != nil && result.Response != nil && result.Response.FinishReason == "length" {
		return result, errors.New("dependency summary reached its completion allowance")
	}
	return result, err
}

func (c dependencySummaryClient) RequestFingerprint(ctx context.Context, request *core.AIRequest) (string, bool) {
	if client, ok := c.AIClient.(core.AIRequestFingerprinter); ok {
		return client.RequestFingerprint(ctx, request)
	}
	return "", false
}

func (reviewScope) AfterExecution(ctx context.Context, _ *core.PipelineContext, value any) error {
	p, _ := ctx.Value(passKey{}).(*dependencyPass)
	if p == nil {
		return errors.New("missing dependency pass")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.scan.RequestID = orchestration.GetRequestID(ctx)
	p.scan.SummaryStatus, p.scan.SummaryError = "unavailable", "summary_budget_exceeded"
	if p.deferred {
		p.scan.SummaryError = "upstream_rate_limited"
	}
	p.scan.Summary = ""
	p.scan.finishPass(p.before, p.deferred)
	if p.err = p.save(); p.err != nil {
		return p.err
	}
	p.finalized = true
	if p.deferred {
		return nil // Deferred work has no current verified receipt to summarize.
	}
	snapshot, err := p.summarySnapshot()
	if err != nil || len(snapshot) > maxDependencySnapshotBytes {
		return err
	}
	p.snapshot = snapshot
	p.snapshotSteps = map[string]bool{}
	if result, ok := value.(*orchestration.ExecutionResult); ok {
		for _, step := range result.Steps {
			if step.Success && !step.Skipped {
				p.snapshotSteps[step.StepID] = true
			}
		}
	}
	return nil
}

func (reviewScope) AfterSynthesis(ctx context.Context, _ *core.PipelineContext, response string) (string, error) {
	p, _ := ctx.Value(passKey{}).(*dependencyPass)
	if p == nil || !p.finalized || !p.projected {
		return unavailableSummary, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var answer map[string]string
	if json.Unmarshal([]byte(response), &answer) != nil || len(answer) != 1 || strings.TrimSpace(answer["summary"]) == "" || len(answer["summary"]) > 16<<10 {
		p.scan.SummaryError = "invalid_summary"
		return unavailableSummary, nil
	}
	p.scan.Summary, p.scan.SummaryStatus, p.scan.SummaryError = strings.TrimSpace(answer["summary"]), "ready", ""
	if p.err = p.save(); p.err != nil {
		p.scan.Summary, p.scan.SummaryStatus, p.scan.SummaryError = "", "unavailable", "summary_persistence_failed"
		return unavailableSummary, nil
	}
	return response, nil
}
