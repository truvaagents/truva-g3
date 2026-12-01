package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const duplicateReviewMode = "prior_review_match"

type priorReviewEntry struct {
	ID       string `json:"entry_id"`
	PostID   int64  `json:"github_post_id"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Side     string `json:"side"`
	Commit   string `json:"commit"`
	Body     string `json:"body"`
	evidence string
}

var summaryFindingEntry = regexp.MustCompile(`(?m)^- ([^\n]+):([1-9][0-9]*) \((LEFT|RIGHT)\) — \*\*(?:Blocking|Warning|Info)\*\* — `)
var actualIssueLocation = regexp.MustCompile("(?m)^_Actual issue location:_ `([^\\n]+):([1-9][0-9]*)` \\((LEFT|RIGHT)\\)\\.")

func priorReviewEntries(bundle PRBundleManifest) []priorReviewEntry {
	const maxPriorEntries = 60
	entries := make([]priorReviewEntry, 0)
	add := func(postID int64, kind string, index int, path string, line int, side, commit, body string) {
		if len(entries) >= maxPriorEntries || line <= 0 || side != "RIGHT" || path == "" ||
			(commit != bundle.HeadSHA && commit != bundle.DirectHeadParent) || commit == "" ||
			publicationText(path) != path || publicationText(body) != body {
			return
		}
		_, bodyEvidence, ok := strings.Cut(body, "\n\n_Evidence:_ ")
		evidence, _, terminated := strings.Cut(bodyEvidence, "\n\n_Suggestion:_ ")
		evidence = strings.TrimSpace(evidence)
		if !ok || !terminated || evidence == "" || len(evidence) > 1500 || len(body) > 6000 {
			return
		}
		entries = append(entries, priorReviewEntry{
			ID: fmt.Sprintf("%s/%d/%d", kind, postID, index), PostID: postID,
			Path: path, Line: line, Side: side, Commit: commit, Body: body, evidence: evidence,
		})
	}
	for _, post := range bundle.Comments {
		if post.ID <= 0 || post.ConfirmedPoster != reviewerPosterID {
			continue
		}
		if post.Path != "" && post.ReviewID > 0 {
			path, line, side := post.Path, post.OriginalLine, post.Side
			if match := actualIssueLocation.FindStringSubmatch(post.Body); match != nil {
				path, side = match[1], match[3]
				line, _ = strconv.Atoi(match[2])
			}
			add(post.ID, "inline", 1, path, line, side, post.OriginalCommit, post.Body)
			continue
		}
		if post.Path != "" {
			continue
		}
		body, _, _ := strings.Cut(post.Body, "\n\n<!-- repository-tool-review:")
		matches := summaryFindingEntry.FindAllStringSubmatchIndex(body, maxPriorEntries)
		for i, entry := range matches {
			end := len(body)
			if i+1 < len(matches) {
				end = matches[i+1][0]
			}
			line, _ := strconv.Atoi(body[entry[4]:entry[5]])
			add(post.ID, "review", i+1, body[entry[2]:entry[3]], line, body[entry[6]:entry[7]], post.Commit, body[entry[0]:end])
		}
	}
	return entries
}

type repeatNomination struct {
	FindingID   int    `json:"finding_id"`
	EntryID     string `json:"entry_id"`
	Defect      string `json:"defect"`
	Consequence string `json:"consequence"`
}

func priorPathMatches(bundle PRBundleManifest, current, prior string, priorCommit string) bool {
	if current == prior {
		return true
	}
	return priorCommit == bundle.MergeBaseSHA && slices.ContainsFunc(bundle.ChangedFiles, func(file ChangedFileEntry) bool {
		return file.Status == "renamed" && file.Path == current && file.PreviousPath == prior
	})
}

func (a *PRReviewAgent) matchPriorReviews(ctx context.Context, bundle PRBundleManifest, verified []ReviewFinding, analysis *reviewAnalysis) ([]ReviewFinding, int) {
	entries := priorReviewEntries(bundle)
	if len(entries) == 0 || len(verified) == 0 || int64(a.Config.MaxModelCalls)-analysis.callBudget.calls.Load() < 2+summaryModelCalls {
		return verified, 0
	}
	current := make(map[int]ReviewFinding)
	for i, finding := range verified {
		if !finding.Sensitive && finding.Side == "RIGHT" && slices.ContainsFunc(entries, func(entry priorReviewEntry) bool {
			return priorPathMatches(bundle, finding.Path, entry.Path, entry.Commit)
		}) {
			current[i+1] = finding
		}
	}
	if len(current) == 0 {
		return verified, 0
	}
	raw, err := json.Marshal(map[string]any{"current_findings_by_id": current, "confirmed_prior_entries": entries})
	if err != nil || len(raw) > 64<<10 {
		return verified, 0
	}
	run := &investigationRun{mode: duplicateReviewMode, bundle: bundle, initial: string(raw), callBudget: analysis.callBudget}
	answer, err := a.investigate(ctx, run, "Match verified current findings to confirmed earlier review entries. Enter prior_review_match mode and plan a terminal empty plan. Return a JSON object with matches. Identify the same defect and consequence or leave the current finding unmatched.")
	if run.executionID != "" {
		analysis.repeatMatchID = run.executionID
	}
	var output struct {
		Matches []repeatNomination `json:"matches"`
	}
	if err != nil || len(answer) > 12<<10 || json.Unmarshal([]byte(answer), &output) != nil || len(output.Matches) > 20 {
		return verified, 0
	}
	return a.applyRepeatNominations(ctx, bundle, verified, entries, output.Matches)
}

func (a *PRReviewAgent) applyRepeatNominations(ctx context.Context, bundle PRBundleManifest, verified []ReviewFinding, entries []priorReviewEntry, nominations []repeatNomination) ([]ReviewFinding, int) {
	counts := make(map[int]int)
	uses := make(map[string]int)
	for _, match := range nominations {
		counts[match.FindingID]++
		uses[match.EntryID]++
	}
	hide := make(map[int]bool)
	for _, match := range nominations {
		if match.FindingID < 1 || match.FindingID > len(verified) || counts[match.FindingID] != 1 || uses[match.EntryID] != 1 ||
			strings.TrimSpace(match.Defect) == "" || strings.TrimSpace(match.Consequence) == "" {
			continue
		}
		i := slices.IndexFunc(entries, func(entry priorReviewEntry) bool { return entry.ID == match.EntryID })
		finding := verified[match.FindingID-1]
		if i < 0 || finding.Sensitive || finding.Side != "RIGHT" {
			continue
		}
		entry := entries[i]
		if !priorPathMatches(bundle, finding.Path, entry.Path, entry.Commit) {
			continue
		}
		// A single line can contain two unrelated expressions. Require the
		// current and prior excerpts to identify the same piece of source.
		currentQuote := strings.TrimSpace(finding.Evidence)
		sameExcerpt := strings.Contains(currentQuote, entry.evidence) || strings.Contains(entry.evidence, currentQuote)
		if currentQuote == "" || !sameExcerpt {
			continue
		}
		currentEvidence := a.repeatEvidenceAt(ctx, bundle, bundle.HeadSHA, finding.Path, finding.Line, entry.evidence)
		if currentEvidence == "" || currentEvidence != a.repeatEvidenceAt(ctx, bundle, entry.Commit, entry.Path, entry.Line, entry.evidence) {
			continue
		}
		hide[match.FindingID] = true
	}
	out := make([]ReviewFinding, 0, len(verified))
	for i, finding := range verified {
		if !hide[i+1] {
			out = append(out, finding)
		}
	}
	return out, len(hide)
}

func (a *PRReviewAgent) repeatEvidenceAt(ctx context.Context, bundle PRBundleManifest, commit, path string, line int, evidence string) string {
	for _, source := range bundle.ObservedSources {
		if source.Path == path && source.Ref == commit {
			if pinned := repeatEvidenceLines(source.Text, line-source.StartLine, evidence); pinned != "" {
				return pinned
			}
		}
	}
	for _, file := range append(slices.Clone(bundle.ChangedFiles), bundle.ContextFiles...) {
		if commit == bundle.HeadSHA && file.Path == path && file.SourceRead {
			return repeatEvidenceLines(file.Source, line-1, evidence)
		}
		if commit == bundle.MergeBaseSHA && file.dependencyPath(true) == path && file.BeforeRead {
			return repeatEvidenceLines(file.Before, line-1, evidence)
		}
	}
	if a.ToolClient == nil {
		return ""
	}
	text, ok := a.readPinnedEvidence(ctx, bundle.Profile, commit, ReviewFinding{Path: path, Line: line, Evidence: evidence})
	if !ok {
		return ""
	}
	return repeatEvidenceLines(text, 0, evidence)
}

// A fragment may still occur on a changed line. Compare the full pinned lines
// so that finding a fragment in both revisions cannot hide a changed finding.
func repeatEvidenceLines(source string, offset int, evidence string) string {
	if !findingQuoteOnLine(source, offset, evidence) {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n")
	end := offset + strings.Count(evidence, "\n") + 1
	if end > len(lines) {
		return ""
	}
	return strings.Join(lines[offset:end], "\n")
}
