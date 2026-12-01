package main

import (
	"context"
	"errors"
	"strings"
)

var errPRChanged = errors.New("pull request changed during scan admission")

// The public selector asks the repository tool for its current comparison.
// An existing caller-supplied snapshot must satisfy the full pinned contract.
func (r reviewRequest) isPRSelector() bool {
	return githubName.MatchString(r.Owner) && githubName.MatchString(r.Repo) && r.PullNumber > 0 &&
		len(r.ProfileID) <= 200 && r.ProfileVersion == "" && r.HeadSHA == "" && r.MergeBaseSHA == "" &&
		r.ChangedFiles == nil && !r.InventoryIncomplete
}

type pullRequestChange struct {
	Path          string `json:"path"`
	PreviousPath  string `json:"previous_path"`
	Status        string `json:"status"`
	Patch         string `json:"patch"`
	PatchComplete bool   `json:"patch_complete"`
}

func (c pullRequestChange) evidence(budget int) changedFile {
	f := changedFile{Path: c.Path, PreviousPath: c.PreviousPath, Status: c.Status}
	patch := c.Patch
	if len(patch) > budget {
		// A patch hint may stop at a line boundary. Source reads supply the rest.
		patch = patch[:strings.LastIndexByte(patch[:budget], '\n')+1]
	} else {
		f.PatchComplete = c.PatchComplete && patch != ""
	}
	f.Patch = []byte(patch)
	return f
}

type pullRequestPage struct {
	profileIdentity
	PR struct {
		Number           int    `json:"number"`
		BaseRepository   string `json:"base_repository"`
		BaseRepositoryID int64  `json:"base_repository_id"`
		Head             string `json:"head_sha"`
		Base             string `json:"base_sha"`
	} `json:"pull_request"`
	MergeBase string              `json:"merge_base_sha"`
	Files     []pullRequestChange `json:"files"`
	Offset    *int                `json:"raw_returned_offset"`
	Count     *int                `json:"raw_returned_count"`
	Total     *int                `json:"upstream_changed_files"`
	Filtered  bool                `json:"scope_filtered"`
	More      bool                `json:"has_more"`
	Cursor    string              `json:"next_cursor"`
}

func (p pullRequestPage) valid(profile profileIdentity, number, offset int) bool {
	if p.profileIdentity != profile || p.PR.Number != number || p.PR.BaseRepositoryID != profile.RepositoryID ||
		!strings.EqualFold(p.PR.BaseRepository, profile.Repository) || !commitSHA.MatchString(p.PR.Head) ||
		!commitSHA.MatchString(p.PR.Base) || !commitSHA.MatchString(p.MergeBase) ||
		p.Files == nil || p.Offset == nil || p.Total == nil || p.Count == nil || *p.Offset != offset ||
		*p.Total < offset || *p.Count < len(p.Files) || *p.Count > *p.Total-offset || (!p.Filtered && *p.Count != len(p.Files)) {
		return false
	}
	if p.More {
		return *p.Count > 0 && *p.Count < *p.Total-offset && p.Cursor != ""
	}
	return *p.Count == *p.Total-offset
}

func (a *securityAgent) pinPullRequest(ctx context.Context, input *reviewRequest) error {
	profile, changesURL, err := a.resolveReviewProfile(ctx, input.Owner, input.Repo, input.ProfileID, "get_pull_request_changes")
	if err != nil {
		return err
	}
	params := map[string]any{"profile_id": profile.ID, "pull_request_number": input.PullNumber}
	// Request the tool's configured page size. Account for out-of-scope files
	// in raw offsets so a filtered page cannot make an incomplete scan look clean.
	input.ProfileID, input.ProfileVersion = profile.ID, profile.Version
	input.ChangedFiles = []changedFile{}
	var base string
	total, offset, remaining := -1, 0, maxPatchTotalBytes
	for {
		var page pullRequestPage
		if err := a.readMetadata(ctx, changesURL, params, &page); err != nil {
			return err
		}
		if !page.valid(profile, input.PullNumber, offset) {
			return errors.New("invalid pull request changes receipt")
		}
		if offset == 0 {
			input.HeadSHA, input.MergeBaseSHA, base, total = page.PR.Head, page.MergeBase, page.PR.Base, *page.Total
		} else if input.HeadSHA != page.PR.Head || input.MergeBaseSHA != page.MergeBase || base != page.PR.Base || total != *page.Total {
			return errPRChanged
		}
		for _, c := range page.Files {
			if len(input.ChangedFiles) == maxFiles {
				input.InventoryIncomplete = true
				break
			}
			f := c.evidence(min(remaining, maxPatchFileBytes))
			input.ChangedFiles = append(input.ChangedFiles, f)
			remaining -= len(f.Patch)
		}
		offset += *page.Count
		input.InventoryIncomplete = input.InventoryIncomplete || page.Filtered
		if !page.More {
			break
		}
		if offset >= maxFiles {
			input.InventoryIncomplete = true
			break
		}
		params["cursor"] = page.Cursor
	}
	if !input.valid() {
		return errors.New("repository returned an invalid review inventory")
	}
	return nil
}
