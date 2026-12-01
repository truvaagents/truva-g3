package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// One UTF-8 byte per token is a conservative portable ceiling, including code.
// The operator supplies the selected model's effective context limit.
func estimateTokens(text string) int { return len(text) }

func fileContext(f ChangedFileEntry) string {
	raw, _ := json.Marshal(struct {
		Path, PreviousPath, Status, Head, MergeBase string
		HeadComplete, MergeBaseComplete             bool
	}{f.Path, f.PreviousPath, f.Status, f.Source, f.Before, f.SourceRead, f.BeforeRead})
	return string(raw) + "\n"
}

func (a *PRReviewAgent) PlanShards(ctx context.Context, bundle PRBundleManifest) ([]ReviewShard, []SkippedFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	limit := min(a.Config.MaxShardTokens, a.Config.ModelInputTokens-a.Config.OutputTokens-a.Config.TokenSafetyMargin-len(reviewInstructions))
	wholeLimit := min(a.Config.MaxWholePRTokens, a.Config.ModelInputTokens-a.Config.OutputTokens-a.Config.TokenSafetyMargin-len(reviewInstructions))
	skipped := []SkippedFile{}
	files := []ChangedFileEntry{}
	for _, f := range bundle.ChangedFiles {
		if (f.IsGenerated && a.Config.SkipGenerated) || (f.Status != "removed" && !f.SourceRead) || (f.Status == "removed" && !f.BeforeRead) {
			skipped = append(skipped, SkippedFile{f.Path, "source unavailable or generated file excluded"})
			continue
		}
		files = append(files, f)
	}
	all := ReviewShard{Description: "whole pull request", Files: files}
	for _, f := range files {
		all.Context += fileContext(f)
	}
	if len(files) == 0 {
		return nil, skipped, nil
	}
	if estimateTokens(BuildShardReviewPrompt(bundle, all, all.Context)) <= wholeLimit {
		return []ReviewShard{all}, skipped, nil
	}
	plan := []ReviewShard{}
	current := ReviewShard{Description: "source group"}
	for _, f := range files {
		candidate := current
		candidate.Files = append(append([]ChangedFileEntry{}, current.Files...), f)
		candidate.Context += fileContext(f)
		if estimateTokens(BuildShardReviewPrompt(bundle, candidate, candidate.Context)) <= limit {
			current = candidate
			continue
		}
		if len(current.Files) > 0 {
			plan = append(plan, current)
			current = ReviewShard{Description: "source group"}
		}
		one := ReviewShard{Description: f.Path, Files: []ChangedFileEntry{f}, Context: fileContext(f)}
		if estimateTokens(BuildShardReviewPrompt(bundle, one, one.Context)) > limit {
			windows, omissions := splitSourceWindows(bundle, f, limit, a.Config.MaxModelCalls)
			plan = append(plan, windows...)
			skipped = append(skipped, omissions...)
			continue
		}
		current = one
	}
	if len(current.Files) > 0 {
		plan = append(plan, current)
	}
	if len(plan) > a.Config.MaxModelCalls {
		for _, sh := range plan[a.Config.MaxModelCalls:] {
			skipped = append(skipped, SkippedFile{sh.Description, "analysis call limit reached"})
		}
		plan = plan[:a.Config.MaxModelCalls]
	}
	if len(plan) > 1 {
		skipped = append(skipped, SkippedFile{"(cross-file)", "sharded analysis; interactions outside each source group are not fully reviewed"})
	}
	return plan, skipped, nil
}

func MergeAndDedupeFindings(in []ReviewFinding) []ReviewFinding {
	// Group by location first. Distinct defects on one line can have different fixes.
	type location struct {
		path, side string
		line       int
	}
	byLocation := make(map[location][]int)
	out := make([]ReviewFinding, 0, len(in))
	for _, f := range in {
		loc := location{f.Path, f.Side, f.Line}
		indices := byLocation[loc]
		index := slices.IndexFunc(indices, func(i int) bool { return sameSecurityFinding(out[i], f) })
		if index >= 0 {
			i := indices[index]
			out[i] = strongestFinding(out[i], f)
			continue
		}
		byLocation[loc] = append(indices, len(out))
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Line < out[j].Line
	})
	return out
}

func normalizeClaim(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// Retain complete lines and explicit original offsets. Windows overlap for local context.
func splitSourceWindows(bundle PRBundleManifest, file ChangedFileEntry, limit, maxWindows int) ([]ReviewShard, []SkippedFile) {
	head, base := strings.SplitAfter(file.Source, "\n"), strings.SplitAfter(file.Before, "\n")
	count := max(len(head), len(base))
	out := []ReviewShard{}
	gaps := []SkippedFile{}
	for start := 0; start < count; {
		if len(out) >= maxWindows {
			gaps = append(gaps, SkippedFile{file.Path, "additional source windows exceed analysis call limit"})
			break
		}
		end := min(count, start+128)
		var sh ReviewShard
		for {
			headText, baseText := "", ""
			if start < len(head) {
				headText = strings.Join(head[start:min(end, len(head))], "")
			}
			if start < len(base) {
				baseText = strings.Join(base[start:min(end, len(base))], "")
			}
			raw, _ := json.Marshal(struct {
				Path, Status    string
				StartLine       int
				Head, MergeBase string
			}{file.Path, file.Status, start + 1, headText, baseText})
			sh = ReviewShard{
				Description: fmt.Sprintf("%s lines %d-%d", file.Path, start+1, end),
				Files:       []ChangedFileEntry{file},
				Context:     string(raw),
				StartLine:   start + 1,
				EndLine:     end,
			}
			if estimateTokens(BuildShardReviewPrompt(bundle, sh, sh.Context)) <= limit {
				out = append(out, sh)
				break
			}
			if end == start+1 {
				gaps = append(gaps, SkippedFile{sh.Description, "single source line exceeds prompt budget"})
				break
			}
			end = start + max(1, (end-start)/2)
		}
		if end >= count {
			break
		}
		start = max(start+1, end-10)
	}
	return out, gaps
}

// Windowed prompts expose only the anchor candidates whose source is included.
// Their serialized size participates in the existing prompt-budget checks.
func windowDiffAnchors(file ChangedFileEntry, start, end int) []ReviewAnchor {
	anchors := []ReviewAnchor{}
	if file.Patch == nil {
		return anchors
	}
	head, base := strings.Split(file.Source, "\n"), strings.Split(file.Before, "\n")
	for position := range parseChangedPositions(*file.Patch) {
		if position.Line < start || position.Line > end {
			continue
		}
		lines := head
		if position.Side == "LEFT" {
			lines = base
		}
		if position.Line > len(lines) || strings.TrimSpace(lines[position.Line-1]) == "" {
			continue
		}
		anchors = append(anchors, ReviewAnchor{Path: file.Path, Line: position.Line, Side: position.Side, Evidence: lines[position.Line-1]})
	}
	sort.Slice(anchors, func(i, j int) bool {
		if anchors[i].Line != anchors[j].Line {
			return anchors[i].Line < anchors[j].Line
		}
		return anchors[i].Side < anchors[j].Side
	})
	return anchors
}
