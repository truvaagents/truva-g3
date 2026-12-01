package main

import (
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/truvaagents/truva-g3/orchestration"
)

const navigationGapPath = "(navigation)"

// Pages from parallel steps can arrive out of order. Connect them by the
// provider's cursor within the same query, scope and immutable revision.
type navigationQuery struct {
	capability, revision, path, pattern, query string
	caseSensitive                              bool
}
type pageCursor struct {
	position string
	line     int
}
type navigationPage struct {
	next     pageCursor
	complete bool
	skipped  int
	skips    []navigationSkip
	excluded []string
}
type navigationHistory map[navigationQuery]map[pageCursor]navigationPage

type navigationSkip struct {
	Path     string `json:"path"`
	Reason   string `json:"reason"`
	Revision string `json:"revision,omitempty"`
}

func navigationRequest(input reviewRequest, step orchestration.StepResult) (navigationQuery, pageCursor, error) {
	param := func(key string) string {
		value, _ := step.Parameters[key].(string)
		return value
	}
	key := navigationQuery{
		capability: step.Capability, revision: param("source_commit_sha"), path: param("path_prefix"),
		pattern: param("name_pattern"), query: param("query"),
	}
	if !input.admitsRevision(key.revision) {
		return key, pageCursor{}, errors.New("navigation request does not use an admitted revision")
	}
	position := pageCursor{position: param("cursor")}
	switch step.Capability {
	case "search_repository_text":
		key.caseSensitive, _ = step.Parameters["case_sensitive"].(bool)
		position.position = param("after_path")
		if raw, ok := step.Parameters["after_line"]; ok {
			b, err := json.Marshal(raw)
			if err != nil || json.Unmarshal(b, &position.line) != nil || position.line < 0 {
				return key, position, errors.New("invalid search cursor")
			}
		}
		if key.query == "" || position.position == "" && position.line != 0 {
			return key, position, errors.New("invalid search selectors")
		}
	case "list_repository_files":
		key.path = param("path")
	case "find_repository_files":
	default:
		return key, position, errors.New("unknown navigation capability")
	}
	if key.path == "" {
		key.path = "."
	}
	return key, position, nil
}

func (history navigationHistory) expect(input reviewRequest, step orchestration.StepResult) bool {
	key, _, err := navigationRequest(input, step)
	if err != nil {
		return false
	}
	if history[key] == nil {
		history[key] = make(map[pageCursor]navigationPage)
	}
	return true
}

func (history navigationHistory) record(input reviewRequest, step orchestration.StepResult) error {
	data, err := orchestration.SuccessfulToolData(step)
	if err != nil {
		return err
	}
	var receipt struct {
		window
		Query        string            `json:"query"`
		Complete     *bool             `json:"complete"`
		More         *bool             `json:"has_more"`
		Skipped      int               `json:"files_skipped"`
		PathPrefix   string            `json:"path_prefix"`
		NamePattern  string            `json:"name_pattern"`
		NextCursor   string            `json:"next_cursor"`
		NextPath     string            `json:"next_after_path"`
		NextLine     int               `json:"next_after_line"`
		Case         *bool             `json:"case_sensitive"`
		AfterPath    *string           `json:"after_path"`
		AfterLine    *int              `json:"after_line"`
		SkippedFiles *[]navigationSkip `json:"skipped_files"`
		SkipsClipped *bool             `json:"skipped_files_truncated"`
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		return err
	}
	key, position, err := navigationRequest(input, step)
	if err != nil {
		return err
	}
	if receipt.ProfileID != input.ProfileID || receipt.ProfileVersion != input.ProfileVersion ||
		(input.repositoryID > 0 && receipt.RepositoryID != input.repositoryID) ||
		!strings.EqualFold(receipt.Repository, input.Owner+"/"+input.Repo) ||
		receipt.Revision != key.revision {
		return errors.New("navigation receipt identity differs from request")
	}
	var page navigationPage
	if step.Capability == "search_repository_text" {
		if receipt.Complete == nil || receipt.Query != key.query || key.query == "" {
			return errors.New("missing or mismatched search receipt")
		}
		if receipt.NextPath != "" && (!validPath(receipt.NextPath) || receipt.NextLine < 0) {
			return errors.New("invalid search continuation in receipt")
		}
		if receipt.NextPath != "" && (receipt.NextPath < position.position || receipt.NextPath == position.position &&
			(position.line == 0 || receipt.NextLine != 0 && receipt.NextLine <= position.line)) {
			return errors.New("search continuation did not advance")
		}
		page = navigationPage{complete: *receipt.Complete, skipped: receipt.Skipped, next: pageCursor{receipt.NextPath, receipt.NextLine}}
		if receipt.Skipped < 0 || (receipt.NextPath == "" && receipt.NextLine != 0) {
			return errors.New("invalid search coverage in receipt")
		}
		if receipt.PathPrefix != "" || receipt.Case != nil || receipt.AfterPath != nil ||
			receipt.AfterLine != nil || receipt.SkippedFiles != nil || receipt.SkipsClipped != nil {
			if receipt.PathPrefix != key.path || receipt.NamePattern != key.pattern ||
				receipt.Case == nil || *receipt.Case != key.caseSensitive ||
				receipt.AfterPath == nil || *receipt.AfterPath != position.position ||
				receipt.AfterLine == nil || *receipt.AfterLine != position.line ||
				receipt.SkippedFiles == nil || receipt.SkipsClipped == nil {
				return errors.New("search selectors or starting cursor differ from request")
			}
			if len(*receipt.SkippedFiles) > 20 || len(*receipt.SkippedFiles) > receipt.Skipped ||
				*receipt.SkipsClipped != (len(*receipt.SkippedFiles) < receipt.Skipped) {
				return errors.New("invalid skipped file accounting")
			}
			seen := make(map[string]bool)
			for _, skip := range *receipt.SkippedFiles {
				matches := key.pattern == ""
				if !matches {
					matches, _ = path.Match(key.pattern, path.Base(skip.Path))
				}
				if !validPath(skip.Path) || !matches || (key.path != "." && !strings.HasPrefix(skip.Path, key.path+"/")) ||
					skip.Path < position.position || skip.Path == position.position && position.line == 0 || seen[skip.Path] {
					return errors.New("invalid skipped search path")
				}
				switch skip.Reason {
				case "UNSUPPORTED_GIT_MODE", "UNSUPPORTED_TEXT", "FILE_TOO_LARGE", "FILE_TOO_LARGE_OR_INVALID":
				default:
					return errors.New("unknown skipped search reason")
				}
				seen[skip.Path] = true
				skip.Revision = receipt.Revision
				if input.excludesNavigationSkip(skip) {
					page.excluded = append(page.excluded, skip.Path)
				} else {
					page.skips = append(page.skips, skip)
				}
			}
			page.skipped -= len(*receipt.SkippedFiles)
		}
	} else {
		switch step.Capability {
		case "list_repository_files":
			if receipt.Path != key.path {
				return errors.New("listing path differs from request")
			}
		case "find_repository_files":
			if receipt.PathPrefix != key.path || receipt.NamePattern != key.pattern {
				return errors.New("file selectors differ from request")
			}
		default:
			return errors.New("unknown navigation capability")
		}
		if receipt.More == nil {
			return errors.New("missing listing continuation status")
		}
		page = navigationPage{complete: !*receipt.More, next: pageCursor{position: receipt.NextCursor}}
	}
	if history[key] == nil {
		history[key] = make(map[pageCursor]navigationPage)
	}
	previous, exists := history[key][position]
	if !exists || !previous.complete || page.complete && len(page.skips)+page.skipped < len(previous.skips)+previous.skipped {
		history[key][position] = page
	}
	return nil
}

func (input reviewRequest) excludesNavigationSkip(skip navigationSkip) bool {
	// A pinned search can encounter an unchanged artifact outside the PR's
	// source scope. Require a complete change inventory and a verified text
	// rejection before excluding it. Oversize or changed files remain gaps.
	if input.PullNumber > 0 && !input.InventoryIncomplete && skip.Reason == "UNSUPPORTED_TEXT" &&
		scanKind(skip.Path) == "other" && !slices.ContainsFunc(input.ChangedFiles, func(file changedFile) bool {
		return file.Path == skip.Path || file.PreviousPath == skip.Path
	}) {
		return true
	}
	if skip.Revision != input.HeadSHA {
		return false
	}
	switch input.excludedNavigationPaths[skip.Path] {
	case "Git entry is not a regular file":
		return skip.Reason == "UNSUPPORTED_GIT_MODE"
	case "file type is outside the supported review scope", "excluded by the requested review scope":
		return true
	}
	return false
}

func (history navigationHistory) excludedPaths() map[string]bool {
	paths := make(map[string]bool)
	for _, pages := range history {
		for _, page := range pages {
			for _, file := range page.excluded {
				paths[file] = true
			}
		}
	}
	return paths
}

func (history navigationHistory) clearReadSkips(windows []window) {
	for _, pages := range history {
		for cursor, page := range pages {
			if len(page.skips) == 0 {
				continue
			}
			unread := page.skips[:0]
			for _, skip := range page.skips {
				if !coversFile(windows, skip.Path, skip.Revision) {
					unread = append(unread, skip)
				}
			}
			page.skips = unread
			pages[cursor] = page
		}
	}
}

func (history navigationHistory) missingPaths() []gap {
	var gaps []gap
	for _, pages := range history {
		cursor := pageCursor{}
		for range len(pages) {
			page, ok := pages[cursor]
			if !ok {
				break
			}
			for _, skip := range page.skips {
				issue := skip.coverageGap()
				if !slices.Contains(gaps, issue) {
					gaps = append(gaps, issue)
				}
			}
			if page.complete || page.next.position == "" {
				break
			}
			cursor = page.next
		}
	}
	return gaps
}

func (skip navigationSkip) coverageGap() gap {
	return gap{skip.Path, "Pinned search left this path unread at " + skip.Revision + " (" + skip.Reason + ")."}
}

func (history navigationHistory) complete() bool {
	return !history.hasIncompleteNavigation(true)
}

func (history navigationHistory) hasUnreadPages() bool {
	return history.hasIncompleteNavigation(false)
}

func (history navigationHistory) hasIncompleteNavigation(includeNamedSkips bool) bool {
	for _, pages := range history {
		cursor := pageCursor{}
		// A valid traversal ends within the number of distinct pages received.
		for seen := 0; ; seen++ {
			page, ok := pages[cursor]
			if !ok || seen >= len(pages) || page.skipped != 0 || includeNamedSkips && len(page.skips) != 0 {
				return true
			}
			if page.complete {
				break
			}
			if page.next.position == "" {
				return true
			}
			cursor = page.next
		}
	}
	return false
}
