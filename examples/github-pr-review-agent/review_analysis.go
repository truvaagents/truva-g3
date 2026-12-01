package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/truvaagents/truva-g3/telemetry"
)

type reviewAnalysis struct {
	findings      []ReviewFinding
	runs          []*investigationRun
	modelCalls    int
	callBudget    *modelCallBudget
	repeatMatchID string
	gaps          []SkippedFile
	security      *securityAssessment
	dependency    *dependencyAssessment
}

func (r *investigationRun) specialistTarget() map[string]any {
	b := r.bundle
	return map[string]any{"owner": b.Owner, "repo": b.Repo, "pull_number": b.PullNumber,
		"profile_id": b.Profile.ID, "head_sha": b.HeadSHA, "merge_base_sha": b.MergeBaseSHA}
}

func (r *investigationRun) specialistInstructions() string {
	if !r.delegateDependencies && !r.delegateSecurity {
		return "\nThis source group does not coordinate specialist work."
	}
	steps := ""
	target, _ := json.Marshal(r.specialistTarget())
	if r.delegateSecurity {
		steps += "\nPlan one " + securityReviewer + "/" + securityCapability + " call with exactly these arguments: " + string(target) + ". The host attaches the verified changed-file inventory at dispatch."
	} else {
		steps += "\nSource security delegation is outside this group's admitted scope."
	}
	if r.delegateDependencies {
		steps += "\nPlan one initial " + dependencyReviewer + "/" + dependencyCapability + " call with exactly these arguments: " + string(target) +
			". Consider the returned progress in the next phase. If work remains and the pass budget permits, send only the latest resume_id as the argument. The host defers a resume during a cooldown. Keep independent source work separate from the resume. " +
			fmt.Sprintf("At most %d dependency passes are allowed.", r.maxDependencyPasses)
	} else {
		steps += "\nDo not plan dependency review. This group's scope admits no dependency specialist call."
	}
	return steps
}

// analyzeReviewShards bounds parallel investigation and collects each group's outcome.
func (a *PRReviewAgent) analyzeReviewShards(ctx context.Context, bundle PRBundleManifest, shards []ReviewShard, focus string) (reviewAnalysis, error) {
	files, incomplete := securityScope(bundle, focus)
	securityRequired := len(files) > 0 || incomplete || focus == "security"
	dependencyRequired := dependencyChanges(bundle)
	delegateDependencies := dependencyRequired && a.dependencyAvailable(ctx)
	delegate := securityRequired && a.securityAvailable(ctx)
	if (securityRequired || dependencyRequired) && len(shards) == 0 {
		shards = []ReviewShard{{Description: "Source security review"}}
	}
	findingsByShard := make([][]ReviewFinding, len(shards))
	runs := make([]*investigationRun, len(shards))
	shardErrors := make([]error, len(shards))
	callBudget := &modelCallBudget{}
	parallelSlots := make(chan struct{}, a.Config.MaxParallelShards)
	var workers sync.WaitGroup

	for index, shard := range shards {
		if ctx.Err() != nil {
			break
		}
		workers.Add(1)
		go func(index int, shard ReviewShard) {
			defer workers.Done()
			defer func() {
				telemetry.Counter("github_pr_review.shards_reviewed_total", "status", reviewOutcome(shardErrors[index]))
			}()

			select {
			case parallelSlots <- struct{}{}:
			case <-ctx.Done():
				shardErrors[index] = ctx.Err()
				return
			}
			defer func() { <-parallelSlots }()

			prompt := BuildShardReviewPrompt(bundle, shard, shard.Context)
			promptTokens := estimateTokens(prompt) + len(reviewInstructions)
			reservedTokens := a.Config.OutputTokens + a.Config.TokenSafetyMargin
			if promptTokens+reservedTokens > a.Config.ModelInputTokens {
				shardErrors[index] = fmt.Errorf("assembled prompt exceeds model budget")
				return
			}

			run := &investigationRun{
				bundle:               bundle,
				initial:              reviewInstructions + "\n" + prompt,
				mode:                 "review",
				callBudget:           callBudget,
				delegateDependencies: delegateDependencies && index == 0,
				maxDependencyPasses:  a.Config.MaxDependencyPasses,
				delegateSecurity:     delegate && index == 0,
				securityFocus:        focus,
			}
			runs[index] = run
			request := fmt.Sprintf(
				"Review %s/%s PR #%d at head %s, merge base %s, profile %s. "+
					"Investigate supporting callers/contracts/tests as needed, compare changed dependency manifests at both revisions, "+
					"and return only the findings JSON specified by the host and bound skill.",
				bundle.Owner, bundle.Repo, bundle.PullNumber, bundle.HeadSHA, bundle.MergeBaseSHA, bundle.Profile.ID,
			)
			request += run.specialistInstructions()
			response, err := a.investigate(ctx, run, request)
			if err == nil {
				findingsByShard[index], err = parseFindings(response)
			}
			if err == nil {
				var rejected []SkippedFile
				findingsByShard[index], rejected = run.validateObserved(findingsByShard[index])
				recordDroppedFindings("observed", len(rejected))
				for _, gap := range rejected {
					run.addGap(gap.Path, gap.Reason)
				}
			}
			shardErrors[index] = err
		}(index, shard)
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return reviewAnalysis{}, err
	}

	analysis := reviewAnalysis{runs: runs, modelCalls: int(callBudget.calls.Load()), callBudget: callBudget}
	if securityRequired {
		if delegate && runs[0] != nil {
			analysis.security = runs[0].securityResult
		}
		switch {
		case analysis.security == nil:
			analysis.gaps = append(analysis.gaps, SkippedFile{"(security review)", "security specialist did not complete an assessment"})
		case analysis.security.Coverage == "partial":
			analysis.gaps = append(analysis.gaps, analysis.security.Gaps...)
			analysis.gaps = append(analysis.gaps, SkippedFile{"(security review)", "specialist reported partial coverage"})
		}
	}
	if dependencyRequired {
		var dependencyGaps []SkippedFile
		if delegateDependencies && len(runs) > 0 && runs[0] != nil && runs[0].dependencyResult != nil {
			result := runs[0].dependencyResult
			analysis.dependency = result
			dependencyGaps = append(dependencyGaps, result.Gaps...)
			// The specialist checks companion artifacts at both pinned
			// revisions, including unchanged files outside the diff.
			if result.Coverage == "partial" && len(result.Gaps) == 0 && result.ResumeID == "" {
				dependencyGaps = append(dependencyGaps, SkippedFile{"(dependency review)", "specialist reported partial coverage"})
			}
			if result.ResumeID != "" {
				reason := "Verified dependency checks remain pending."
				if result.RetryAt != nil {
					reason = "The dependency reviewer reported throttling. The pending checks can resume at " + result.RetryAt.UTC().Format(time.RFC3339) + "."
				}
				dependencyGaps = append(dependencyGaps, SkippedFile{"(dependency review)", reason})
			}
		} else {
			dependencyGaps = append(dependencyGaps, SkippedFile{"(dependency review)", "Independent dependency specialist did not complete an assessment."})
		}
		recordReviewCoverage("dependencies", dependencyGaps)
		analysis.gaps = append(analysis.gaps, dependencyGaps...)
	}
	successfulShards := 0
	var firstFailure error
	for index, err := range shardErrors {
		if err != nil {
			if firstFailure == nil {
				firstFailure = err
			}
			analysis.gaps = append(analysis.gaps, SkippedFile{shards[index].Description, "analysis failed: " + err.Error()})
			telemetry.Counter("github_pr_review.coverage_gaps_total", "stage", "analysis")
			continue
		}
		successfulShards++
		analysis.findings = append(analysis.findings, findingsByShard[index]...)
	}
	// A completed scanner comparison is an independent review result. Keep
	// its findings and the shard gaps even when general synthesis failed.
	if len(shards) > 0 && successfulShards == 0 && analysis.security == nil && analysis.dependency == nil {
		return reviewAnalysis{}, fmt.Errorf("all review model calls failed: %w", firstFailure)
	}
	return analysis, nil
}
