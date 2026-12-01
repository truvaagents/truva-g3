package main

import (
	"context"
	"errors"
	"path"
	"slices"
)

type dependencyPRPage struct {
	profileIdentity
	MergeBase string `json:"merge_base_sha"`
	Files     []struct {
		Path     string `json:"path"`
		Previous string `json:"previous_path"`
		Status   string `json:"status"`
	} `json:"files"`
	PR struct {
		Number     int    `json:"number"`
		Repository string `json:"base_repository"`
		ID         int64  `json:"base_repository_id"`
		Head       string `json:"head_sha"`
	} `json:"pull_request"`
	HasMore  bool   `json:"has_more"`
	Cursor   string `json:"next_cursor"`
	Filtered bool   `json:"scope_filtered"`
	Offset   *int   `json:"raw_returned_offset"`
	Count    *int   `json:"raw_returned_count"`
	Total    *int   `json:"upstream_changed_files"`
}

type dependencyPRScope struct {
	Paths      map[string]bool
	Companions map[string][]string
	Incomplete bool
}

func (s *dependencyPRScope) add(file string) {
	kind := manifestType(file)
	formats := compatibleLocks(file)
	if kind != "" || len(formats) != 0 {
		s.Paths[file] = true
	}
	if kind == "pom.xml" {
		formats = []string{"cyclonedx-json"}
	} else if len(formats) != 0 {
		formats = append(formats, "cyclonedx-json")
	}
	if len(formats) > 0 {
		dir := path.Dir(file)
		s.Companions[dir] = append(s.Companions[dir], formats...)
	}
}

func (s *dependencyPRScope) includes(file string) bool {
	return s == nil || s.Paths[file] || slices.Contains(s.Companions[path.Dir(file)], manifestType(file))
}

// Read the same pinned change inventory for standalone and delegated PR
// reviews. The tree inventories still establish file/blob identity and absence.
func (a *dependencyAgent) readPRScope(ctx context.Context, endpoint string, scan *repositoryScan, input reviewRequest) (head, base string, err error) {
	const maxPages = 30
	scope := &dependencyPRScope{Paths: map[string]bool{}, Companions: map[string][]string{}}
	scan.PRScope = scope
	scan.Renames = map[string]string{}
	seenBase := map[string]bool{}
	profile := scan.Profile
	cursor, offset, total := "", 0, -1
	for pageNumber := range maxPages {
		var page dependencyPRPage
		params := map[string]any{
			"profile_id": profile.ID, "pull_request_number": input.PullNumber, "page_size": 100,
			"cursor": cursor, "metadata_only": true,
		}
		if e := a.readMetadata(ctx, endpoint, params, &page); e != nil {
			return "", "", e
		}
		if page.profileIdentity != profile || page.PR.Number != input.PullNumber || page.PR.Repository != profile.Repository ||
			page.PR.ID != profile.RepositoryID || !commitSHA.MatchString(page.PR.Head) || !commitSHA.MatchString(page.MergeBase) {
			return "", "", errors.New("invalid PR identity receipt")
		}
		if pageNumber == 0 {
			head, base = page.PR.Head, page.MergeBase
			if input.HeadSHA != "" && (input.HeadSHA != head || input.BaseSHA != base) {
				return "", "", errTargetChanged
			}
			if page.Total != nil {
				total = *page.Total
			}
		} else if page.PR.Head != head || page.MergeBase != base {
			return "", "", errTargetChanged
		}
		if page.Offset == nil || page.Count == nil || page.Total == nil || *page.Total != total ||
			*page.Offset != offset || *page.Count < len(page.Files) || *page.Count > total-offset {
			scope.Incomplete = true
		} else {
			offset += *page.Count
		}
		scope.Incomplete = scope.Incomplete || page.Filtered
		for _, file := range page.Files {
			if !validPath(file.Path) || (file.Previous != "" && !validPath(file.Previous)) {
				return "", "", errors.New("invalid path in PR dependency inventory")
			}
			scope.add(file.Path)
			if file.Previous != "" {
				scope.add(file.Previous)
			}
			if file.Status != "renamed" || !isManifest(file.Path) || !isManifest(file.Previous) {
				continue
			}
			if file.Path == file.Previous || scan.Renames[file.Path] != "" || seenBase[file.Previous] {
				return "", "", errors.New("invalid PR rename receipt")
			}
			scan.Renames[file.Path] = file.Previous
			seenBase[file.Previous] = true
		}
		if !page.HasMore {
			scope.Incomplete = scope.Incomplete || offset != total
			return head, base, nil
		}
		if page.Cursor == "" || page.Cursor == cursor {
			break
		}
		cursor = page.Cursor
	}
	scope.Incomplete = true
	return head, base, nil
}
