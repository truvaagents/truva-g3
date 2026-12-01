package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

func renderDependencyReview(data []byte) string {
	var report struct {
		FindingsTruncated  bool           `json:"findings_truncated"`
		ManifestsTruncated bool           `json:"manifests_truncated"`
		FindingsTotal      int            `json:"findings_total"`
		ManifestsTotal     int            `json:"manifests_total"`
		Repository         string         `json:"repository"`
		Commit             string         `json:"source_commit_sha"`
		Base               string         `json:"merge_base_sha"`
		Coverage           string         `json:"coverage"`
		Status             string         `json:"status"`
		RequestID          string         `json:"request_id"`
		ResumeID           string         `json:"resume_id"`
		RetryAt            string         `json:"retry_at"`
		Counts             map[string]int `json:"counts"`
		Manifests          []struct {
			securityManifest
			SHA string `json:"source_commit_sha"`
		} `json:"manifests"`
		Gaps []struct {
			Path   string `json:"path"`
			Reason string `json:"reason"`
		} `json:"gaps"`
		Findings []struct {
			Component string   `json:"component"`
			Version   string   `json:"version"`
			Severity  string   `json:"severity"`
			Change    string   `json:"change"`
			IDs       []string `json:"advisory_ids"`
		} `json:"findings"`
	}
	if json.Unmarshal(data, &report) != nil || !reviewSHA.MatchString(report.Commit) || report.Repository == "" || (report.Coverage != "complete" && report.Coverage != "partial") || report.Manifests == nil || report.Findings == nil || (report.ResumeID != "" && !reviewResumeID.MatchString(report.ResumeID)) {
		return "The dependency reviewer returned an unusable review receipt."
	}
	var out strings.Builder
	fmt.Fprintf(&out, "## Dependency review of %s\n\nCommit `%s`. Coverage: **%s**. Status: **%s**.\n", reportText(report.Repository), report.Commit, report.Coverage, reportText(report.Status))
	if report.Base != "" {
		fmt.Fprintf(&out, "\nCompared with `%s`.\n", reportText(report.Base))
	}
	fmt.Fprintf(&out, "\nReview execution %s. Artifacts: %d reviewed, %d partial, %d pending.\n", reportText(report.RequestID), report.Counts["reviewed"], report.Counts["partial"], report.Counts["pending"])
	type limitation struct{ path, reason string }
	byRevision := make(map[limitation][]string)
	var limitations []limitation
	for _, m := range report.Manifests {
		fmt.Fprintf(&out, "\n%s\nRevision `%s`.\n", m.renderDetails(false), reportText(m.SHA))
		if !m.valid() {
			continue
		}
		for _, reason := range m.coverageNotes() {
			key := limitation{m.Path, reason}
			revisions, exists := byRevision[key]
			if !exists {
				limitations = append(limitations, key)
			}
			if !slices.Contains(revisions, m.SHA) {
				byRevision[key] = append(revisions, m.SHA)
			}
		}
	}
	for _, note := range limitations {
		fmt.Fprintf(&out, "\n- %s · %s Revisions: %s.", reportText(note.path), reportText(note.reason), reportText(strings.Join(byRevision[note], ", ")))
	}
	if report.Base != "" {
		for _, f := range report.Findings {
			fmt.Fprintf(&out, "\n- %s · %s %s · %s · %s", reportText(f.Change), reportText(f.Component), reportText(f.Version), reportText(f.Severity), reportText(strings.Join(f.IDs, ", ")))
		}
	}
	for _, gap := range report.Gaps {
		fmt.Fprintf(&out, "\n- Coverage gap at %s · %s", reportText(gap.Path), reportText(gap.Reason))
	}
	if report.FindingsTruncated || report.ManifestsTruncated {
		fmt.Fprintf(&out, "\n\nThis response shows a bounded selection from %d findings and %d manifest receipts. Review individual modules at the same commit for their details.", report.FindingsTotal, report.ManifestsTotal)
	}
	if report.ResumeID != "" {
		fmt.Fprintf(&out, "\n\nSay **continue** to resume. Resume ID `%s`.", report.ResumeID)
	}
	if report.RetryAt != "" {
		fmt.Fprintf(&out, "\nEarliest retry: %s.", reportText(report.RetryAt))
	}
	return strings.TrimSpace(out.String())
}
