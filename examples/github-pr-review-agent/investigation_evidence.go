package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/truvaagents/truva-g3/orchestration"
)

type observedSource struct {
	Path      string `json:"path"`
	Ref       string `json:"ref"`
	StartLine int    `json:"start_line"`
	Text      string `json:"content_text"`
	Complete  bool   `json:"complete"`
}

type investigationInputGuard struct{ config *ReviewConfig }

func (guard investigationInputGuard) ProcessInput(ctx context.Context, params map[string]any, step orchestration.ResultProcessorContext) (map[string]any, error) {
	run, err := investigationFrom(ctx)
	if err != nil {
		return nil, err
	}
	if guard.config == nil || run.dispatches.Add(1) > int64(guard.config.MaxInvestigationSteps) {
		return nil, fmt.Errorf("investigation dispatch budget exhausted")
	}
	if step.AgentName == dependencyReviewer {
		run.mu.Lock()
		defer run.mu.Unlock()
		if !run.delegateDependencies || step.StepID != run.dependencyStep || run.stepCapabilities[step.StepID] != dependencyCapability || run.dependencyDispatched {
			return nil, fmt.Errorf("dependency review dispatch outside admitted scope")
		}
		expected := run.dependencyArguments()
		if !sameReviewArguments(params, expected) {
			return nil, fmt.Errorf("dependency specialist arguments must match the pinned request or last admitted resume ID")
		}
		run.dependencyDispatched = true
		run.dependencyPasses++
		return expected, nil
	}
	if step.AgentName == securityReviewer {
		run.mu.Lock()
		defer run.mu.Unlock()
		if !run.delegateSecurity || step.StepID != run.securityStep || run.stepCapabilities[step.StepID] != securityCapability || run.securityDispatched {
			return nil, fmt.Errorf("security review dispatch outside admitted scope")
		}
		expected := run.specialistTarget()
		if !sameReviewArguments(params, expected) {
			return nil, fmt.Errorf("security specialist arguments must match the pinned review target")
		}
		run.securityDispatched = true
		return run.securityArguments()
	}
	if _, ok := params["data"]; ok {
		return nil, fmt.Errorf("nested request envelope is not a scoped tool input")
	}
	if !run.approvedAgent(step.AgentName) {
		return nil, fmt.Errorf("review dispatch outside read-only tool scope")
	}
	if params["profile_id"] != run.bundle.Profile.ID {
		return nil, fmt.Errorf("review read profile does not match admitted repository")
	}
	ref, _ := params["source_commit_sha"].(string)
	if !run.allowedRef(ref) {
		return nil, fmt.Errorf("review reads require a pinned admitted revision")
	}
	run.mu.Lock()
	capability := run.stepCapabilities[step.StepID]
	run.mu.Unlock()
	if capability == "read_repository_file" {
		copyParams := make(map[string]any, len(params)+1)
		for k, v := range params {
			copyParams[k] = v
		}
		requested := guard.config.MaxEvidenceReadBytes
		if value, ok := params["max_bytes"]; ok {
			raw, _ := json.Marshal(value)
			var n int
			if err := json.Unmarshal(raw, &n); err != nil || n < 1 || n > requested {
				return nil, fmt.Errorf("complete read exceeds review evidence read budget; use bounded line ranges")
			}
			requested = n
		}
		copyParams["max_bytes"] = requested
		return copyParams, nil
	}
	return params, nil
}

func sameReviewArguments(actual, expected map[string]any) bool {
	// Canonical encoding treats a decoded JSON integer and a Go int alike.
	a, aErr := json.Marshal(actual)
	b, bErr := json.Marshal(expected)
	return aErr == nil && bErr == nil && bytes.Equal(a, b)
}

func (r *investigationRun) approvedAgent(name string) bool {
	return len(investigationCapabilities[name]) > 0
}

func (r *investigationRun) allowedRef(ref string) bool {
	if ref == "" {
		return false
	}
	for _, original := range r.originalRefs {
		if original != "" && original == ref {
			return true
		}
	}
	if ref == r.bundle.HeadSHA || ref == r.bundle.MergeBaseSHA || ref == r.bundle.BaseSHA {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sources {
		if s.Ref == ref {
			return true
		}
	}
	return false
}

func (r *investigationRun) capture(step orchestration.StepResult) {
	if step.AgentName == dependencyReviewer {
		r.captureDependencies(step)
		return
	}
	if step.AgentName == securityReviewer {
		r.captureSecurity(step)
		return
	}
	if !investigationCapabilities[step.AgentName][step.Capability] {
		r.addGap("(investigation)", "unexpected dispatched capability rejected")
		return
	}
	selector, scoped := evidenceSelector(step.Capability, step.Parameters)
	if !step.Success || step.Skipped {
		if scoped {
			r.recordReadFailure(selector)
		} else {
			r.addGap("(investigation)", step.AgentName+"/"+step.Capability+": read failed or skipped")
		}
		return
	}
	data, err := orchestration.SuccessfulToolData(step)
	if err != nil {
		r.addGap("(investigation)", "unverifiable tool result: "+err.Error())
		return
	}
	if step.Capability == "search_repository_text" && scoped {
		var search struct {
			ProfileID string `json:"profile_id"`
			Version   string `json:"profile_version"`
			SHA       string `json:"source_commit_sha"`
			Query     string `json:"query"`
			Complete  bool   `json:"complete"`
		}
		if json.Unmarshal(data, &search) == nil && search.Complete && search.ProfileID == r.bundle.Profile.ID &&
			search.Version == r.bundle.Profile.Version && search.SHA == selector.Ref && search.Query == selector.Query {
			r.mu.Lock()
			delete(r.readFailures, selector)
			r.mu.Unlock()
		}
		return
	}
	if step.Capability != "read_repository_file" && step.Capability != "read_repository_file_range" {
		return
	}
	var file struct {
		ProfileID string `json:"profile_id"`
		Version   string `json:"profile_version"`
		Path      string `json:"path"`
		Ref       string `json:"source_commit_sha"`
		Text      string `json:"content_text"`
		Size      int    `json:"size_bytes"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal(data, &file); err != nil || file.ProfileID != r.bundle.Profile.ID || file.Version != r.bundle.Profile.Version || file.Path == "" || !r.allowedRef(file.Ref) ||
		file.Ref != step.Parameters["source_commit_sha"] ||
		file.Path != step.Parameters["path"] {
		r.addGap("(investigation)", "source receipt identity did not match pinned request")
		return
	}
	full := step.Capability == "read_repository_file"
	if full && file.Size != len(file.Text) {
		r.addGap(file.Path, "complete source size mismatch")
		return
	}
	if full {
		file.StartLine = 1
	} else if file.StartLine < 1 || file.EndLine < file.StartLine-1 {
		r.addGap(file.Path, "invalid source line-range receipt")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolveReadObligations(file.Ref, file.Path, file.StartLine, file.EndLine, full)
	for _, source := range r.sources {
		if source.Path == file.Path && source.Ref == file.Ref && source.StartLine == file.StartLine && source.Text == file.Text {
			return
		}
	}
	r.sources = append(r.sources, observedSource{Path: file.Path, Ref: file.Ref, StartLine: file.StartLine, Text: file.Text, Complete: full})
}

func (r *investigationRun) addGap(path, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gaps = append(r.gaps, SkippedFile{path, reason})
}

func (r *investigationRun) evidenceBundle() PRBundleManifest {
	r.mu.Lock()
	defer r.mu.Unlock()
	bundle := r.bundle
	bundle.ObservedSources = append([]observedSource(nil), r.sources...)
	bundle.Gaps = append(append([]SkippedFile(nil), bundle.Gaps...), r.allGapsLocked()...)
	return bundle
}

func (r *investigationRun) validateObserved(findings []ReviewFinding) ([]ReviewFinding, []SkippedFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	valid := []ReviewFinding{}
	gaps := []SkippedFile{}
	for _, finding := range findings {
		if r.evidenceObserved(finding.Path, finding.Evidence) {
			if finding.RelatedAnchor != nil && !r.evidenceObserved(finding.RelatedAnchor.Path, finding.RelatedAnchor.Evidence) {
				finding.RelatedAnchor = nil
			}
			valid = append(valid, finding)
		} else {
			gaps = append(gaps, SkippedFile{finding.Path, "finding rejected: evidence was not observed by the investigation"})
		}
	}
	return valid, gaps
}

// Caller holds r.mu while inspecting the source observations.
func (r *investigationRun) evidenceObserved(path, evidence string) bool {
	if strings.TrimSpace(evidence) == "" {
		return false
	}
	raw, _ := json.Marshal(evidence)
	if strings.Contains(r.initial, evidence) || strings.Contains(r.initial, strings.Trim(string(raw), "\"")) {
		return true
	}
	for _, source := range r.sources {
		if source.Path == path && strings.Contains(source.Text, evidence) {
			return true
		}
	}
	return false
}

func reportsFromInvestigations(bundle PRBundleManifest, runs []*investigationRun) []DependencyReport {
	reports := []DependencyReport{}
	specialist := map[string]dependencyComparison{}
	baselinePaths := map[string]string{}
	for _, run := range runs {
		if run == nil {
			continue
		}
		run.mu.Lock()
		if run.dependencyResult != nil {
			for _, report := range run.dependencyResult.Comparisons {
				specialist[report.Path] = report
				if report.BasePath != "" {
					baselinePaths[report.BasePath] = report.Path
				}
			}
		}
		run.mu.Unlock()
	}
	used := map[string]bool{}
	for _, file := range bundle.ChangedFiles {
		if !file.hasManifest() {
			continue
		}
		report := DependencyReport{Path: file.Path}
		headPath, basePath := file.dependencyPath(false), file.dependencyPath(true)
		// Pair a renamed manifest's old base with its new head, rather than
		// interpreting the move as a removed and newly introduced dependency set.
		baseKey := basePath
		if renamed := baselinePaths[basePath]; renamed != "" {
			baseKey = renamed
		}
		// For additions and deletions the specialist may have verified that
		// the other revision contains no manifest at this path.
		if basePath == "" && verifiedManifestAbsence(specialist[headPath].Base) {
			baseKey = headPath
		}
		headKey := headPath
		if headPath == "" && verifiedManifestAbsence(specialist[baseKey].Head) {
			headKey = baseKey
		}
		for _, side := range []struct {
			key  string
			base bool
		}{{headKey, false}, {baseKey, true}} {
			key := side.key
			if comparison, ok := specialist[key]; ok {
				if side.base {
					report.Base, report.BaseScope = comparison.Base, comparison.BaseScope
				} else {
					report.Head, report.HeadScope = comparison.Head, comparison.HeadScope
				}
				if !used[key] {
					report.Limitations = append(report.Limitations, comparison.Limitations...)
					report.Changes, report.Counts = comparison.Changes, comparison.Counts
				}
				used[key] = true
			}
		}
		if len(report.Head) == 0 {
			report.Limitations = append(report.Limitations, "head advisory check not completed")
		}
		if len(report.Base) == 0 {
			report.Limitations = append(report.Limitations, "merge-base advisory check not completed")
		}
		reports = append(reports, report)
	}
	// A declaration-only change can require reviewing an unchanged lockfile.
	// Keep those verified specialist comparisons even without a changed anchor.
	paths := make([]string, 0, len(specialist))
	for path := range specialist {
		if !used[path] {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	for _, path := range paths {
		reports = append(reports, specialist[path].report())
	}
	return reports
}

// Resolver source views use the same exact-data contract as synthesis.
type exactSourceProcessor struct{}

func (exactSourceProcessor) ProcessForPrompt(_ context.Context, raw string, _ int, _ orchestration.ResultProcessorContext) string {
	return raw
}

func (r *investigationRun) coverageGaps() []SkippedFile {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.allGapsLocked()
}
