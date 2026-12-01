package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type chatReviewPriority struct {
	kind string
	text string
	rank int
}

func reviewPriorities(agent, stepID string, raw []byte) []chatReviewPriority {
	var report struct {
		RequestID string `json:"request_id"`
		Findings  []struct {
			Path       string   `json:"path"`
			Line       int      `json:"line"`
			Origin     string   `json:"origin_request_id"`
			Component  string   `json:"component"`
			Version    string   `json:"version"`
			IDs        []string `json:"advisory_ids"`
			Fixed      string   `json:"fixed_version"`
			Change     string   `json:"change"`
			Suggestion string   `json:"suggestion"`
			Severity   string   `json:"severity"`
			Impact     string   `json:"security_severity"`
		} `json:"findings"`
	}
	if json.Unmarshal(raw, &report) != nil {
		return nil
	}
	var priorities []chatReviewPriority
	for _, finding := range report.Findings {
		origin := report.RequestID
		if finding.Origin != "" {
			origin = finding.Origin
		}
		if origin == "" {
			origin = stepID
		}
		switch {
		case agent == "security-review-agent" && finding.Path != "" && finding.Line > 0 && finding.Suggestion != "":
			severity := finding.Impact
			if severity == "" {
				severity = finding.Severity
			}
			priorities = append(priorities, chatReviewPriority{"source", fmt.Sprintf("**Source · %s** %s:%d · %s (%s)",
				reportText(severity), reportText(finding.Path), finding.Line, reportText(finding.Suggestion), reportText(origin)), reviewPriorityRank(severity)})
		case finding.Component != "" && finding.Version != "" && len(finding.IDs) > 0 && finding.Change != "resolved":
			text := fmt.Sprintf("**Dependency · %s** %s %s · %s",
				reportText(finding.Severity), reportText(finding.Component), reportText(finding.Version),
				reportText(strings.Join(finding.IDs, ", ")))
			if finding.Fixed != "" {
				text += " · Fixed in " + reportText(finding.Fixed)
			}
			priorities = append(priorities, chatReviewPriority{"dependency", text + " (" + reportText(origin) + ")", reviewPriorityRank(finding.Severity)})
		}
	}
	return priorities
}

func reviewPriorityRank(severity string) int {
	switch strings.ToLower(severity) {
	case "critical":
		return 0
	case "high", "blocking":
		return 1
	case "moderate", "medium", "warning":
		return 2
	case "low", "info":
		return 3
	default:
		return 4
	}
}

func renderCombinedPriorities(items []chatReviewPriority) string {
	hasSource, hasDependencies := false, false
	for _, priority := range items {
		hasSource = hasSource || priority.kind == "source"
		hasDependencies = hasDependencies || priority.kind == "dependency"
	}
	if !hasSource || !hasDependencies {
		return ""
	}
	slices.SortStableFunc(items, func(a, b chatReviewPriority) int { return a.rank - b.rank })
	var text strings.Builder
	text.WriteString("## Review priorities")
	seen := make(map[string]bool)
	for _, item := range items {
		if seen[item.text] {
			continue
		}
		seen[item.text] = true
		text.WriteString("\n" + strconv.Itoa(len(seen)) + ". " + item.text)
		if len(seen) >= 6 {
			break
		}
	}
	return text.String()
}
