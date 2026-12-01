package main

import (
	"cmp"
	"maps"
	"slices"
)

// A checkpoint keeps only verified ranges and provider-issued navigation cursors.
// Source text is read at the pinned blob again when a new finding needs a citation.
type lineRange struct{ Start, End, Total int }
type nextPage struct {
	Capability, Path, Pattern, Query string
	CaseSensitive                    bool
	Position                         string
	Line                             int
}
type sourceRecovery struct {
	Paths                 []string
	Read                  map[string][]lineRange
	NextLine              map[string]int
	Pages                 []nextPage
	CompletedNavigation   []nextPage
	NavigationSkips       []navigationSkip
	TerminalNavigationGap bool
	Gaps                  []gap
	Blocked               map[string]bool
}

func (p nextPage) queryAt(sha string) navigationQuery {
	return navigationQuery{p.Capability, sha, p.Path, p.Pattern, p.Query, p.CaseSensitive}
}

func (p nextPage) parameters(input reviewRequest) map[string]any {
	out := map[string]any{"source_commit_sha": input.HeadSHA, "profile_id": input.ProfileID}
	switch p.Capability {
	case "search_repository_text":
		out["path_prefix"], out["query"], out["case_sensitive"] = p.Path, p.Query, p.CaseSensitive
		if p.Pattern != "" {
			out["name_pattern"] = p.Pattern
		}
		if p.Position != "" {
			out["after_path"], out["after_line"] = p.Position, p.Line
		}
	case "find_repository_files":
		out["path_prefix"] = p.Path
		if p.Pattern != "" {
			out["name_pattern"] = p.Pattern
		}
		if p.Position != "" {
			out["cursor"] = p.Position
		}
	default:
		out["path"] = p.Path
		if p.Position != "" {
			out["cursor"] = p.Position
		}
	}
	return out
}

func mergeReadRanges(read []lineRange) []lineRange {
	slices.SortFunc(read, func(a, b lineRange) int { return cmp.Compare(a.Start, b.Start) })
	merged := read[:0]
	for _, part := range read {
		n := len(merged)
		if n > 0 && part.Start <= merged[n-1].End+1 && part.Total == merged[n-1].Total {
			merged[n-1].End = max(merged[n-1].End, part.End)
		} else {
			merged = append(merged, part)
		}
	}
	return merged
}

func checkpointSource(input reviewRequest, windows []window, history navigationHistory, blockedPaths ...string) *sourceRecovery {
	next := &sourceRecovery{Read: make(map[string][]lineRange), NextLine: make(map[string]int)}
	starts := make(map[navigationQuery]pageCursor)
	completed := make(map[navigationQuery]bool)
	if previous := input.recovery; previous != nil {
		next.Blocked = maps.Clone(previous.Blocked)
		next.TerminalNavigationGap = previous.TerminalNavigationGap
		next.NavigationSkips = slices.Clone(previous.NavigationSkips)
		next.CompletedNavigation = slices.Clone(previous.CompletedNavigation)
		for _, page := range previous.CompletedNavigation {
			completed[page.queryAt(input.HeadSHA)] = true
		}
		for _, p := range previous.Pages {
			key := p.queryAt(input.HeadSHA)
			starts[key] = pageCursor{p.Position, p.Line}
			if history[key] == nil {
				history[key] = map[pageCursor]navigationPage{}
			}
		}
		for file, ranges := range previous.Read {
			next.Read[file] = slices.Clone(ranges)
		}
	}
	if next.Blocked == nil {
		next.Blocked = map[string]bool{}
	}
	for _, file := range blockedPaths {
		next.Blocked[file] = true
	}
	for _, w := range windows {
		if _, ok := input.repositoryBatch[w.Path]; ok {
			next.Read[w.Path] = append(next.Read[w.Path], lineRange{w.Start, w.End, w.Total})
		}
	}
	for _, file := range input.ChangedFiles {
		next.Paths = append(next.Paths, file.Path)
		if next.Blocked[file.Path] {
			continue
		}
		read := mergeReadRanges(next.Read[file.Path])
		next.Read[file.Path] = read
		switch {
		case len(read) == 0 || read[0].Start != 1:
			next.NextLine[file.Path] = 1
		case read[0].End < read[0].Total:
			next.NextLine[file.Path] = read[0].End + 1
		}
	}
	for key, pages := range history {
		cursor := starts[key]
		if completed[key] {
			if _, restarted := pages[pageCursor{}]; !restarted {
				continue
			}
			// A later partial lookup cannot undo a completed traversal.
			cursor = pageCursor{}
		}
		for seen := 0; ; seen++ {
			page, ok := pages[cursor]
			if !ok {
				if !completed[key] {
					next.Pages = append(next.Pages, nextPage{key.capability, key.path, key.pattern, key.query, key.caseSensitive, cursor.position, cursor.line})
				}
				break
			}
			if page.skipped != 0 {
				next.TerminalNavigationGap = true
			}
			for _, skip := range page.skips {
				if !slices.Contains(next.NavigationSkips, skip) {
					next.NavigationSkips = append(next.NavigationSkips, skip)
				}
			}
			if page.complete {
				if !completed[key] {
					next.CompletedNavigation = append(next.CompletedNavigation, nextPage{key.capability, key.path, key.pattern, key.query, key.caseSensitive, "", 0})
				}
				break
			}
			if page.next.position == "" {
				// The tool may run out of its request budget before reading
				// the first blob. Retry the same bounded page in a later pass.
				if !completed[key] {
					next.Pages = append(next.Pages, nextPage{key.capability, key.path, key.pattern, key.query, key.caseSensitive, cursor.position, cursor.line})
				}
				break
			}
			if seen >= len(pages) {
				next.TerminalNavigationGap = true
				break
			}
			cursor = page.next
		}
	}
	next.NavigationSkips = slices.DeleteFunc(next.NavigationSkips, func(skip navigationSkip) bool {
		if input.excludesNavigationSkip(skip) || coversFile(windows, skip.Path, skip.Revision) {
			return true
		}
		read := next.Read[skip.Path]
		return skip.Revision == input.HeadSHA && len(read) > 0 && read[0].Start == 1 && read[0].End == read[0].Total
	})
	if len(next.Pages) == 0 && len(next.NextLine) == 0 && !next.TerminalNavigationGap && len(next.NavigationSkips) == 0 {
		return nil
	}
	return next
}
