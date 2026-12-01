package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/orchestration"
)

const dependencyReviewer = "dependency-review-agent"
const dependencyCapability = "review_pull_request_dependencies"

type dependencyAssessment struct {
	InventoryComplete    bool                   `json:"inventory_complete"`
	Counts               map[string]int         `json:"counts"`
	ComparisonsTruncated bool                   `json:"comparisons_truncated"`
	RetryAt              *time.Time             `json:"retry_at,omitempty"`
	RequestID            string                 `json:"request_id"`
	ScanID               string                 `json:"scan_id"`
	ResumeID             string                 `json:"resume_id"`
	Revision             uint64                 `json:"report_revision"`
	Repository           string                 `json:"repository"`
	ProfileID            string                 `json:"profile_id"`
	ProfileVersion       string                 `json:"profile_version"`
	SHA                  string                 `json:"source_commit_sha"`
	BaseSHA              string                 `json:"merge_base_sha"`
	Coverage             string                 `json:"coverage"`
	Comparisons          []dependencyComparison `json:"comparisons"`
	Gaps                 []SkippedFile          `json:"gaps"`
}

// The specialist's public wire contract uses "base". The final PR report uses
// "merge_base"; keep that translation explicit at this boundary.
type dependencyComparison struct {
	Path        string             `json:"path"`
	BasePath    string             `json:"base_path,omitempty"`
	Head        json.RawMessage    `json:"head"`
	Base        json.RawMessage    `json:"base"`
	Limitations []string           `json:"limitations,omitempty"`
	HeadScope   string             `json:"head_scope,omitempty"`
	BaseScope   string             `json:"base_scope,omitempty"`
	Changes     []DependencyChange `json:"changes,omitempty"`
	Counts      map[string]int     `json:"counts,omitempty"`
}

func (c dependencyComparison) report() DependencyReport {
	return DependencyReport{Path: c.Path, Head: c.Head, Base: c.Base, Limitations: c.Limitations, HeadScope: c.HeadScope, BaseScope: c.BaseScope, Changes: c.Changes, Counts: c.Counts}
}

func dependencyChanges(bundle PRBundleManifest) bool {
	return slices.ContainsFunc(bundle.ChangedFiles, func(f ChangedFileEntry) bool {
		return f.hasManifest() || len(compatibleLocks(f.Path)) > 0 || len(compatibleLocks(f.PreviousPath)) > 0
	})
}
func (a *PRReviewAgent) dependencyAvailable(ctx context.Context) bool {
	if a.BaseAgent == nil || a.GetDiscovery() == nil {
		return false
	}
	services, err := (investigationDiscovery{Discovery: a.GetDiscovery(), namespace: a.Config.Namespace}).FindService(ctx, dependencyReviewer)
	return err == nil && len(services) > 0
}
func (r *investigationRun) dependencyArguments() map[string]any {
	if r.dependencyResult != nil && r.dependencyResult.ResumeID != "" {
		return map[string]any{"resume_id": r.dependencyResult.ResumeID}
	}
	return map[string]any{"owner": r.bundle.Owner, "repo": r.bundle.Repo, "pull_number": r.bundle.PullNumber, "profile_id": r.bundle.Profile.ID, "head_sha": r.bundle.HeadSHA, "merge_base_sha": r.bundle.MergeBaseSHA}
}

func (r *investigationRun) canPlanDependency() bool {
	if !r.delegateDependencies || r.dependencyStopped || r.dependencyDispatched || r.dependencyPasses >= r.maxDependencyPasses {
		return false
	}
	result := r.dependencyResult
	return result == nil || (result.ResumeID != "" && (result.RetryAt == nil || !time.Now().Before(*result.RetryAt)))
}

// The planning hook runs before parameter binding. Recognize the literal
// resume ID and the framework's reference to the receipt that supplied it.
func (r *investigationRun) isCurrentDependencyResume(params map[string]any) bool {
	if len(params) != 1 {
		return false
	}
	resume, _ := params["resume_id"].(string)
	return resume == r.dependencyResult.ResumeID ||
		(r.dependencyReceiptStep != "" && resume == "{{"+r.dependencyReceiptStep+".response.data.resume_id}}")
}

func (r *investigationRun) captureDependencies(step orchestration.StepResult) {
	data, err := orchestration.SuccessfulToolData(step)
	if err != nil || !step.Success || step.Skipped {
		r.addGap("(dependency review)", "dependency specialist did not complete its pass")
		return
	}
	var result dependencyAssessment
	if json.Unmarshal(data, &result) != nil || result.RequestID == "" || result.Repository != r.bundle.Owner+"/"+r.bundle.Repo || result.ProfileID != r.bundle.Profile.ID || result.ProfileVersion != r.bundle.Profile.Version || result.SHA != r.bundle.HeadSHA || result.BaseSHA != r.bundle.MergeBaseSHA || (result.Coverage != "complete" && result.Coverage != "partial") || result.Comparisons == nil || len(result.ScanID) != 64 || strings.Trim(result.ScanID, "0123456789abcdef") != "" || (result.ResumeID != "" && result.ResumeID != result.ScanID) {
		r.addGap("(dependency review)", "specialist receipt does not match pinned scope")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.delegateDependencies || step.StepID != r.dependencyStep || step.Capability != dependencyCapability {
		return
	}
	if previous := r.dependencyResult; previous != nil && (result.ScanID != previous.ScanID || result.Revision <= previous.Revision) {
		r.gaps = append(r.gaps, SkippedFile{"(dependency review)", "specialist continuation did not advance its report revision"})
		return
	}
	if result.ComparisonsTruncated {
		result.Gaps = append(result.Gaps, SkippedFile{"(dependency review)", "Specialist comparison report was truncated; omitted modules require targeted review."})
	}
	coolingDown := result.RetryAt != nil && time.Now().Before(*result.RetryAt)
	if previous := r.dependencyResult; previous != nil && result.ResumeID != "" && !coolingDown && !dependencyProgress(previous, &result) {
		r.dependencyStopped = true
		result.Gaps = append(result.Gaps, SkippedFile{"(dependency review)", "The specialist returned remaining work without making verified progress."})
	}
	r.dependencyResult = &result
	r.dependencyReceiptStep = step.StepID
	r.dependencyDispatched = false
}

func dependencyProgress(previous, current *dependencyAssessment) bool {
	return current.InventoryComplete && !previous.InventoryComplete ||
		current.Counts["reviewed"] > previous.Counts["reviewed"] ||
		current.Counts["partial"] > previous.Counts["partial"] ||
		current.Counts["pending"] != previous.Counts["pending"] ||
		current.Counts["skipped"] > previous.Counts["skipped"] ||
		current.Counts["outside_artifact_scope"] > previous.Counts["outside_artifact_scope"] ||
		len(current.Comparisons) > len(previous.Comparisons)
}
