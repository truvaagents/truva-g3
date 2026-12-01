package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type securityReportContextKey struct{}

type securityReportDelivery struct {
	hold             atomic.Bool
	text             string
	resumeID         string
	resumeCapability string
	mixed            bool
	modelSummary     bool
	missingReceipt   bool
	accepted         bool
	snapshots        map[string][]byte
	projected        map[string]bool
	reviewSteps      map[string]bool
}

type securityReportHook struct{ modelSummary bool }

func (securityReportHook) Name() string { return "verified-security-report" }

func isSecurityReportStep(step orchestration.StepResult) bool {
	switch step.AgentName {
	case "security-review-agent":
		return step.Capability == "review_repository_security" || step.Capability == "review_repository_file_security"
	case "dependency-review-agent":
		return step.Capability == "review_repository_dependencies" || step.Capability == "review_manifest_dependencies" || step.Capability == "review_pull_request_dependencies" || step.Capability == "compare_dependency_revisions"
	case "dependency-advisory-tool":
		return step.Capability == "check_manifest_advisories"
	}
	return false
}

func (securityReportHook) AfterSynthesis(ctx context.Context, _ *core.PipelineContext, response string) (string, error) {
	state, _ := ctx.Value(securityReportContextKey{}).(*securityReportDelivery)
	if state == nil || !state.hold.Load() {
		return response, nil
	}
	if state.modelSummary {
		text := strings.TrimSpace(response)
		if !state.projectedReview() || text == "" || len(text) > 64<<10 {
			return "The review was recorded, but the answer could not be generated.", nil
		}
		state.text, state.accepted = text, true
		return text, nil
	}
	if state.text == "" {
		state.text = "The security review did not return a verified report."
	}
	if state.mixed && strings.TrimSpace(response) != "" {
		state.text += "\n\n### Other requested results\n\n" + response
	}
	return state.text, nil
}

func (h securityReportHook) AfterExecution(ctx context.Context, _ *core.PipelineContext, result any) error {
	state, _ := ctx.Value(securityReportContextKey{}).(*securityReportDelivery)
	execution, ok := result.(*orchestration.ExecutionResult)
	if state == nil || !ok || execution == nil {
		return nil
	}
	state.modelSummary = h.modelSummary
	state.missingReceipt = false

	// A scan receipt is cumulative. Keep one latest snapshot for each scan,
	// while preserving independent scans and notices about failed attempts.
	type snapshot struct {
		text, resume, capability string
		revision                 uint64
		receipt                  chatReviewReceipt
		file                     pinnedFileReview
		sourceReport             []byte
		repositorySource         bool
		priorities               []chatReviewPriority
	}
	var selected []snapshot
	indices := map[string]int{}
	latestVerifiedFile := map[pinnedFileReview]int{}
	state.resumeID, state.resumeCapability, state.mixed = "", "", false
	if state.modelSummary {
		state.reviewSteps = make(map[string]bool)
	}
	for _, step := range execution.Steps {
		if !isSecurityReportStep(step) {
			state.mixed = true
			continue
		}
		state.hold.Store(true)
		var file pinnedFileReview
		if state.modelSummary {
			state.reviewSteps[step.StepID] = true
			if step.Skipped && step.Success {
				// Refinement can omit a satisfied step without a new dispatch.
				continue
			}
			file = pinnedFileReviewFor(step)
		}
		data, err := orchestration.SuccessfulToolData(step)
		if err != nil {
			selected = append(selected, snapshot{file: file, text: "A security check did not return a verified report. Previously verified results are retained below."})
			continue
		}
		if step.Capability == "check_manifest_advisories" {
			var manifest securityManifest
			text := "The advisory tool returned an unusable manifest receipt."
			if json.Unmarshal(data, &manifest) == nil && manifest.valid() {
				text = manifest.render()
			}
			entry := snapshot{text: text, receipt: verifiedChatReceipt(step, data, state.modelSummary && manifest.valid())}
			if manifest.valid() {
				entry.priorities = reviewPriorities(step.AgentName, step.StepID, data)
			}
			selected = append(selected, entry)
			continue
		}
		repo := step.Capability == "review_repository_security" || step.Capability == "review_repository_dependencies"
		text := renderSecurityReview(data, repo)
		if step.AgentName == "dependency-review-agent" {
			text = renderDependencyReview(data)
			repo = true
		}
		var identity struct {
			ScanID     string `json:"scan_id"`
			Repository string `json:"repository"`
			Commit     string `json:"source_commit_sha"`
			Path       string `json:"path"`
			ResumeID   string `json:"resume_id"`
			Revision   uint64 `json:"report_revision"`
		}
		valid := json.Unmarshal(data, &identity) == nil && (strings.HasPrefix(text, "## Security review of ") || strings.HasPrefix(text, "## Dependency review of "))
		if file.commit != "" && (!strings.EqualFold(identity.Repository, file.repository) || identity.Commit != file.commit || identity.Path != file.path) {
			valid = false
			text = "The security reviewer returned no usable receipt for the requested file and commit."
		}
		entry := snapshot{text: text, revision: identity.Revision, capability: step.Capability, file: file, receipt: verifiedChatReceipt(step, data, state.modelSummary && valid)}
		if valid {
			entry.priorities = reviewPriorities(step.AgentName, step.StepID, data)
			if step.AgentName == "security-review-agent" {
				entry.sourceReport, entry.repositorySource = data, repo
			}
		}
		if valid && reviewResumeID.MatchString(identity.ResumeID) {
			entry.resume = identity.ResumeID
		}
		if repo && valid && reviewResumeID.MatchString(identity.ScanID) {
			key := step.AgentName + "/" + identity.ScanID + "/" + identity.Repository + "/" + identity.Commit
			if i, exists := indices[key]; exists {
				// Old receipts lack revisions; execution order is their fallback.
				if entry.revision >= selected[i].revision {
					selected[i] = entry
				}
				continue
			}
			indices[key] = len(selected)
		}
		if file.commit != "" && entry.receipt.step != "" {
			latestVerifiedFile[file] = len(selected)
		}
		selected = append(selected, entry)
	}
	var reports []string
	var receipts []chatReviewReceipt
	var priorities []chatReviewPriority
	for _, entry := range selected {
		priorities = append(priorities, entry.priorities...)
	}
	if combined := renderCombinedPriorities(priorities); combined != "" {
		reports = append(reports, combined)
		for i := range selected {
			if selected[i].sourceReport != nil {
				selected[i].text = renderSourceReview(selected[i].sourceReport, selected[i].repositorySource, false)
			}
		}
	}
	resumable := 0
	for i, entry := range selected {
		// A later verified receipt for the same pinned file settles an earlier
		// failed attempt. Keep failures after the verified receipt and for other files.
		if entry.receipt.step == "" && latestVerifiedFile[entry.file] > i {
			continue
		}
		reports = append(reports, entry.text)
		if entry.receipt.step != "" {
			receipts = append(receipts, entry.receipt)
		} else {
			// The combined model answer requires a usable result for every
			// current check. Keep the failure notice and verified sibling facts.
			state.missingReceipt = true
		}
		if entry.resume != "" {
			resumable++
			state.resumeID, state.resumeCapability = entry.resume, entry.capability
		}
	}
	if resumable != 1 {
		state.resumeID, state.resumeCapability = "", "" // Multiple scans require an explicit selection.
	}
	state.text = strings.Join(reports, "\n\n")
	if state.modelSummary {
		state.prepareSnapshot(receipts)
	}
	return nil
}

const securityResumeMetadataKey = "security_review_resume_id"

func addSecurityResumeContext(metadata map[string]any, query string, history []Message) {
	if !strings.EqualFold(strings.TrimSpace(query), "continue") {
		return
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != "assistant" {
			continue
		}
		if id, ok := history[i].Metadata[securityResumeMetadataKey].(string); ok && reviewResumeID.MatchString(id) {
			capability, _ := history[i].Metadata["review_resume_capability"].(string)
			if capability == "" {
				capability = "review_repository_security"
			}
			metadata[core.EnrichmentRAGContext] = "The previous assistant reply returned a review through " + capability + " with resume_id " + id +
				". The user's continuation refers to that review."
		}
		return
	}
}

type securityManifest struct {
	CoverageScope  string `json:"coverage_scope"`
	ChecksComplete bool   `json:"advisory_checks_complete"`
	Graph          struct {
		Basis                string `json:"basis"`
		GoPrunedRequirements bool   `json:"go_pruned_requirements"`
	} `json:"dependency_graph"`
	Limitations    []string          `json:"limitations"`
	VersionSources map[string]string `json:"version_sources"`
	Path           string            `json:"manifest_path"`
	Source         string            `json:"source"`
	Complete       bool              `json:"complete"`
	Transitive     bool              `json:"transitive_included"`
	Checked        *int              `json:"components_checked"`
	Count          int               `json:"finding_count"`
	Truncated      bool              `json:"findings_truncated"`
	Skipped        []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Reason  string `json:"reason"`
	} `json:"components_skipped"`
	Findings []struct {
		Component string   `json:"component"`
		Version   string   `json:"version"`
		Severity  string   `json:"severity"`
		Fixed     string   `json:"fixed_version"`
		URL       string   `json:"url"`
		IDs       []string `json:"advisory_ids"`
	} `json:"findings"`
}

func (m securityManifest) valid() bool {
	return m.Source != "" && m.Path != "" && m.Checked != nil && *m.Checked >= 0 &&
		m.Count >= len(m.Findings) && (m.Truncated || m.Count == len(m.Findings))
}

func (m securityManifest) render() string {
	return m.renderDetails(true)
}

func (m securityManifest) coverageNotes() []string {
	var notes []string
	switch {
	case m.Graph.Basis == "go_module_requirements" && m.Graph.GoPrunedRequirements && m.ChecksComplete && !m.Truncated:
		notes = append(notes, "All direct and indirect module requirements listed in go.mod were checked. Build-specific dependency coverage was not verified.")
	case m.CoverageScope == "matching_sbom":
		notes = append(notes, "A matching SBOM supplied this module's dependency graph. Coverage applies to the recorded SBOM.")
	case !m.Transitive:
		notes = append(notes, "The available manifest does not establish transitive dependency coverage.")
	}
	for _, note := range m.Limitations {
		if !slices.Contains(notes, note) {
			notes = append(notes, note)
		}
	}
	return notes
}

func (m securityManifest) renderDetails(includeCoverage bool) string {
	var out strings.Builder
	fmt.Fprintf(&out, "### Dependency advisories for %s\n\n", reportText(m.Path))
	if !m.valid() {
		return out.String() + "The advisory receipt was incomplete."
	}
	fmt.Fprintf(&out, "%d checked, %d skipped, %d advisory matches. Source %s.\n", *m.Checked, len(m.Skipped), m.Count, reportText(m.Source))
	for _, f := range m.Findings {
		fmt.Fprintf(&out, "\n- %s · %s %s · %s", reportText(f.Severity), reportText(f.Component), reportText(f.Version), reportText(strings.Join(f.IDs, ", ")))
		if f.Fixed != "" {
			fmt.Fprintf(&out, " · Fixed in %s", reportText(f.Fixed))
		} else {
			out.WriteString(" · No fixed version reported for this affected range")
		}
		if advisory, err := url.Parse(f.URL); err == nil && advisory.Scheme == "https" && advisory.Hostname() != "" && advisory.User == nil {
			destination := strings.NewReplacer("(", "%28", ")", "%29", "<", "%3C", ">", "%3E", " ", "%20", "\\", "%5C").Replace(advisory.String())
			fmt.Fprintf(&out, " · [Advisory](%s)", destination)
		}
		if source := m.VersionSources[f.Component+":"+f.Version]; source != "" {
			fmt.Fprintf(&out, " · Version source: %s", reportText(source))
		}
	}
	if m.Truncated {
		out.WriteString("\n\nThe advisory tool truncated the match list.")
	}
	for _, s := range m.Skipped {
		fmt.Fprintf(&out, "\n- Skipped %s %s · %s", reportText(s.Name), reportText(s.Version), reportText(s.Reason))
	}
	if includeCoverage {
		for _, limitation := range m.coverageNotes() {
			fmt.Fprintf(&out, "\n- %s", reportText(limitation))
		}
	}
	return strings.TrimSpace(out.String())
}

var reviewSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
var reviewResumeID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func renderSecurityReview(data []byte, repository bool) string {
	return renderSourceReview(data, repository, true)
}

func renderSourceReview(data []byte, repository, includePriorities bool) string {
	var receipt struct {
		Repository     string         `json:"repository"`
		Commit         string         `json:"source_commit_sha"`
		Path           string         `json:"path"`
		Coverage       string         `json:"coverage"`
		RequestID      string         `json:"request_id"`
		ResumeID       string         `json:"resume_id"`
		RetryAt        string         `json:"retry_at"`
		ErrorCode      string         `json:"pass_error_code"`
		Counts         map[string]int `json:"counts"`
		Inventory      bool           `json:"inventory_complete"`
		PathsTruncated bool           `json:"paths_truncated"`
		Paths          []struct {
			Path        string `json:"path"`
			Disposition string `json:"disposition"`
			Reason      string `json:"reason"`
		} `json:"paths"`
		FindingsTruncated  bool `json:"findings_truncated"`
		ManifestsTruncated bool `json:"manifests_truncated"`
		Findings           []struct {
			Origin            string `json:"origin_request_id"`
			Path              string `json:"path"`
			Line              int    `json:"line"`
			Severity          string `json:"severity"`
			SecuritySeverity  string `json:"security_severity"`
			SeverityRationale string `json:"severity_rationale"`
			Claim             string `json:"claim"`
			Suggestion        string `json:"suggestion"`
		} `json:"findings"`
		Gaps []struct {
			Path   string `json:"path"`
			Reason string `json:"reason"`
		} `json:"gaps"`
		Manifests []securityManifest `json:"manifests"`
	}
	if json.Unmarshal(data, &receipt) != nil || !reviewSHA.MatchString(receipt.Commit) || receipt.Repository == "" ||
		(receipt.Coverage != "complete" && receipt.Coverage != "partial") || receipt.Findings == nil ||
		(repository && (receipt.Counts == nil || receipt.Manifests == nil)) ||
		(receipt.ResumeID != "" && !reviewResumeID.MatchString(receipt.ResumeID)) {
		return "The security reviewer returned an unusable review receipt."
	}
	var out strings.Builder
	fmt.Fprintf(&out, "## Security review of %s\n\nCommit `%s`. Coverage: **%s**.\n", reportText(receipt.Repository), receipt.Commit, receipt.Coverage)
	if receipt.RequestID != "" {
		fmt.Fprintf(&out, "\nCurrent review execution %s.\n", reportText(receipt.RequestID))
	}
	if receipt.ErrorCode != "" {
		fmt.Fprintf(&out, "\nPass outcome: %s.\n", reportText(receipt.ErrorCode))
	}
	if repository {
		fmt.Fprintf(&out, "\nPaths: %d reviewed, %d partial, %d skipped, %d pending.\n",
			receipt.Counts["reviewed"], receipt.Counts["partial"], receipt.Counts["skipped"], receipt.Counts["pending"])
		if !receipt.Inventory {
			out.WriteString("\nRepository inventory coverage is incomplete.\n")
		}
	} else {
		fmt.Fprintf(&out, "\nFile reviewed in this run: %s.\n", reportText(receipt.Path))
	}
	if len(receipt.Findings) == 0 {
		out.WriteString("\nNo verified source findings in the evidence reviewed so far.\n")
	}
	type action struct {
		rank int
		text string
	}
	var actions []action
	for _, f := range receipt.Findings {
		rank := 3
		switch f.SecuritySeverity {
		case "critical":
			rank = 0
		case "high":
			rank = 1
		case "medium":
			rank = 2
		}
		if f.SecuritySeverity == "" {
			switch f.Severity {
			case "blocking":
				rank = 0
			case "warning":
				rank = 2
			}
		}
		actions = append(actions, action{rank, fmt.Sprintf("%s:%d · %s", reportText(f.Path), f.Line, reportText(f.Suggestion))})
	}
	for _, m := range receipt.Manifests {
		if !m.valid() {
			continue
		}
		for _, f := range m.Findings {
			rank := 3
			switch strings.ToLower(f.Severity) {
			case "critical":
				rank = 0
			case "high":
				rank = 1
			case "moderate", "medium":
				rank = 2
			}
			actions = append(actions, action{rank, fmt.Sprintf("Review %s %s against %s and verify the deployed version.", reportText(f.Component), reportText(f.Version), reportText(strings.Join(f.IDs, ", ")))})
		}
	}
	if len(actions) > 0 && repository && includePriorities {
		sort.SliceStable(actions, func(i, j int) bool { return actions[i].rank < actions[j].rank })
		out.WriteString("\n### Fix first\n")
		for i, a := range actions[:min(3, len(actions))] {
			fmt.Fprintf(&out, "\n%d. %s", i+1, a.text)
		}
		out.WriteString("\n\n### Source findings\n")
	}
	for _, f := range receipt.Findings {
		claim := strings.TrimSpace(f.Claim)
		if !strings.HasSuffix(claim, ".") && !strings.HasSuffix(claim, "!") && !strings.HasSuffix(claim, "?") {
			claim += "."
		}
		fmt.Fprintf(&out, "\n- **%s** %s:%d · %s Suggested fix: %s",
			reportText(f.Severity), reportText(f.Path), f.Line, reportText(claim), reportText(f.Suggestion))
		if f.SecuritySeverity != "" {
			fmt.Fprintf(&out, " · Security impact: **%s**. %s", reportText(f.SecuritySeverity), reportText(f.SeverityRationale))
		}
		if f.Origin != "" {
			fmt.Fprintf(&out, " (Review %s)", reportText(f.Origin))
		}
	}
	for _, g := range receipt.Gaps {
		fmt.Fprintf(&out, "\n- Coverage gap at %s · %s", reportText(g.Path), reportText(g.Reason))
	}
	for _, m := range receipt.Manifests {
		out.WriteString("\n\n")
		out.WriteString(m.render())
	}
	if len(receipt.Paths) > 0 {
		out.WriteString("\n\n### File coverage\n")
		for _, file := range receipt.Paths {
			fmt.Fprintf(&out, "\n- %s · %s", reportText(file.Path), reportText(file.Disposition))
			if file.Reason != "" {
				fmt.Fprintf(&out, " · %s", reportText(file.Reason))
			}
		}
		if receipt.PathsTruncated {
			out.WriteString("\n\nPath counts include the full inventory. This response shows the first 120 entries.")
		}
	}
	if receipt.FindingsTruncated || receipt.ManifestsTruncated {
		out.WriteString("\n\nThis response includes a limited selection of findings or manifest receipts.")
	}
	if receipt.ResumeID != "" {
		fmt.Fprintf(&out, "\n\nSay **continue** to resume this scan at the same commit. Resume ID `%s`.", receipt.ResumeID)
	}
	if receipt.RetryAt != "" {
		fmt.Fprintf(&out, "\nEarliest retry: %s.", reportText(receipt.RetryAt))
	}
	return strings.TrimSpace(out.String())
}

func reportText(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	return strings.NewReplacer("\\", "\\\\", "<", "&lt;", ">", "&gt;", "`", "\\`", "[", "\\[", "]", "\\]", "*", "\\*", "_", "\\_", "|", "\\|").Replace(value)
}

func sendSecurityReport(callback StreamCallback, content string) {
	const chunkSize = 4096
	for len(content) > 0 {
		end := min(len(content), chunkSize)
		for end < len(content) && !utf8.RuneStart(content[end]) {
			end--
		}
		callback.SendChunk(content[:end])
		content = content[end:]
	}
}
