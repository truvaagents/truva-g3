package main

import (
	"encoding/json"
	"slices"
	"strings"
)

// Each run already pins the repository and profile. Keep the remaining
// selectors in the key so unrelated coverage cannot clear a failed read.
type readObligation struct {
	Capability string `json:"-"`
	Ref        string `json:"source_commit_sha"`
	Path       string `json:"path"`
	Prefix     string `json:"path_prefix"`
	Pattern    string `json:"name_pattern"`
	Query      string `json:"query"`
	ExactCase  bool   `json:"case_sensitive"`
	AfterPath  string `json:"after_path"`
	AfterLine  int    `json:"after_line"`
	Start      int    `json:"start_line"`
	Lines      int    `json:"max_lines"`
}

func evidenceSelector(capability string, args map[string]any) (readObligation, bool) {
	selector := readObligation{Capability: capability}
	raw, err := json.Marshal(args)
	if err != nil || json.Unmarshal(raw, &selector) != nil || selector.Ref == "" {
		return selector, false
	}
	switch capability {
	case "search_repository_text":
		if selector.Prefix == "" {
			selector.Prefix = "."
		}
		return selector, selector.Query != ""
	case "read_repository_file":
		return selector, selector.Path != ""
	case "read_repository_file_range":
		if selector.Start == 0 {
			selector.Start = 1
		}
		return selector, selector.Path != "" && selector.Start > 0
	default:
		return selector, false
	}
}

func (r *investigationRun) recordReadFailure(selector readObligation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.readFailures == nil {
		r.readFailures = make(map[readObligation]SkippedFile)
	}
	location := selector.Path
	if location == "" {
		location = "(investigation)"
	}
	r.readFailures[selector] = SkippedFile{location, selector.Capability + ": read failed or skipped"}
}

func (r *investigationRun) resolveReadObligations(ref, file string, first, last int, full bool) {
	for failed := range r.readFailures {
		if failed.Ref != ref || failed.Path != file {
			continue
		}
		switch {
		case full && (failed.Capability == "read_repository_file" || failed.Capability == "read_repository_file_range"):
			delete(r.readFailures, failed)
		case failed.Capability == "read_repository_file_range" && failed.Lines > 0 && failed.Start >= first && failed.Start <= last &&
			failed.Lines-1 <= last-failed.Start:
			delete(r.readFailures, failed)
		}
	}
}

func (r *investigationRun) allGapsLocked() []SkippedFile {
	gaps := append([]SkippedFile(nil), r.gaps...)
	for _, gap := range r.readFailures {
		gaps = append(gaps, gap)
	}
	slices.SortFunc(gaps, func(a, b SkippedFile) int {
		if order := strings.Compare(a.Path, b.Path); order != 0 {
			return order
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return slices.Compact(gaps)
}
