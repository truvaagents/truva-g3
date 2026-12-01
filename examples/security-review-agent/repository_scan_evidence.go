package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/truvaagents/truva-g3/core"
)

func acceptInventory(scan *repositoryScan, data []byte) error {
	var page struct {
		profileIdentity
		SHA    string     `json:"source_commit_sha"`
		Prefix string     `json:"path_prefix"`
		Filter string     `json:"name_pattern"`
		Offset int        `json:"returned_offset"`
		Count  int        `json:"returned_count"`
		Total  int        `json:"total_matches"`
		More   bool       `json:"has_more"`
		Next   string     `json:"next_cursor"`
		Files  []scanFile `json:"entries"`
		Scoped bool       `json:"scope_filtered"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return err
	}
	if page.profileIdentity != scan.Profile || page.SHA != scan.SHA || page.Prefix != "." || page.Filter != "" ||
		page.Offset != len(scan.Files) || page.Count != len(page.Files) || page.Count > 1000 || page.Files == nil ||
		page.Total < page.Offset+page.Count || (page.Offset != 0 && page.Total != scan.InventoryTotal) ||
		page.More != (page.Offset+page.Count < page.Total) || page.More != (page.Next != "") ||
		(page.More && (page.Next == scan.Cursor || page.Count == 0)) {
		return errors.New("repository inventory page does not match its pinned request")
	}
	var previous string
	if len(scan.Files) > 0 {
		previous = scan.Files[len(scan.Files)-1].Path
	}
	for i := range page.Files {
		file := &page.Files[i]
		if !validPath(file.Path) || file.Path <= previous || !commitSHA.MatchString(file.BlobSHA) {
			return errors.New("repository inventory contains an invalid or repeated file")
		}
		previous = file.Path
		file.Kind = scanKind(file.Path)
		if scan.Scope == "source" && isBuildManifest(file.Path) {
			file.Kind = "source"
		}
		file.Disposition, file.Reason = "pending", ""
		switch {
		case file.Mode != "100644" && file.Mode != "100755":
			file.Disposition, file.Reason = "skipped", "Git entry is not a regular file"
		case file.Kind == "other":
			file.Disposition, file.Reason = "skipped", "file type is outside the supported review scope"
		case (file.Kind == "manifest" && scan.Scope == "source") || (file.Kind == "source" && scan.Scope == "dependencies"):
			file.Disposition, file.Reason = "skipped", "excluded by the requested review scope"
		}
	}
	remaining := max(0, scan.Limits.effective().InventoryFiles-len(scan.Files))
	if len(page.Files) > remaining {
		scan.Files = append(scan.Files, page.Files[:remaining]...)
		scan.InventoryDone, scan.InventoryLimited = true, true
		scan.Gaps = append(scan.Gaps, gap{"(inventory)", "Inventory exceeded the configured file limit."})
		return nil
	}
	scan.Files = append(scan.Files, page.Files...)
	scan.InventoryTotal, scan.Cursor, scan.InventoryDone = page.Total, page.Next, !page.More
	if page.Scoped && !scan.InventoryLimited {
		scan.InventoryLimited = true
		scan.Gaps = append(scan.Gaps, gap{"(inventory)", "The configured profile limits which repository paths may be read."})
	}
	return nil
}

func verifiedManifest(scan *repositoryScan, file scanFile, data []byte) (string, error) {
	var receipt struct {
		profileIdentity
		SHA  string  `json:"source_commit_sha"`
		Path string  `json:"path"`
		Blob string  `json:"blob_sha"`
		Hash string  `json:"content_sha256"`
		Size *int    `json:"size_bytes"`
		Text *string `json:"content_text"`
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		return "", err
	}
	if len(data) > 1<<20 || receipt.profileIdentity != scan.Profile || receipt.SHA != scan.SHA || receipt.Path != file.Path ||
		receipt.Blob != file.BlobSHA || receipt.Text == nil || receipt.Size == nil || *receipt.Size != len(*receipt.Text) {
		return "", errors.New("manifest receipt does not match the pinned inventory")
	}
	digest := sha256.Sum256([]byte(*receipt.Text))
	if receipt.Hash != hex.EncodeToString(digest[:]) {
		return "", errors.New("manifest content digest does not match its receipt")
	}

	return *receipt.Text, nil
}

func acceptManifest(scan *repositoryScan, file *scanFile, data []byte) error {
	var result scanManifest
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if result.Path != file.Path || result.Source == "" || result.Checked == nil || *result.Checked < 0 ||
		result.MatchCount < len(result.Findings) || (!result.Truncated && result.MatchCount != len(result.Findings)) {
		return errors.New("advisory receipt does not match the manifest check")
	}
	scan.Manifests = append(scan.Manifests, result)
	goRequirementsChecked := result.Graph.Basis == "go_module_requirements" && result.Graph.GoPrunedRequirements && result.ChecksComplete && len(result.Skipped) == 0
	if (result.Complete || goRequirementsChecked) && !result.Truncated {
		file.Disposition = "reviewed"
	} else {
		file.Disposition, file.Reason = "partial", "advisory result reports incomplete dependency coverage"
	}
	return nil
}

func acceptSourceGroup(scan *repositoryScan, input reviewRequest, result reviewResult, group []int) error {
	for _, f := range result.Findings {
		f.OriginRequestID = result.RequestID
		if !slices.ContainsFunc(scan.Findings, func(previous finding) bool {
			return previous.Path == f.Path && previous.Line == f.Line && (previous.Claim == f.Claim || (previous.Suggestion == f.Suggestion && previous.Evidence == f.Evidence))
		}) {
			scan.Findings = append(scan.Findings, f)
		}
	}
	scan.Recovery = result.recovery
	if result.rateLimited {
		return &core.ToolError{Code: "GITHUB_RATE_LIMITED", Category: core.CategoryRateLimit,
			Details: map[string]string{"retry_after": strconv.Itoa(result.retryAfter)}}
	}
	// A search receipt can report skipped entries without naming the paths.
	// Retain that limitation even when this batch still has pages or ranges to read.
	if result.recovery != nil && result.recovery.TerminalNavigationGap {
		result.Gaps = append(result.Gaps, gap{navigationGapPath, "Repository search or listing reported skipped or unavailable evidence."})
	}
	for _, issue := range result.Gaps {
		if issue.Path == navigationGapPath && !slices.Contains(scan.Gaps, issue) {
			scan.Gaps = append(scan.Gaps, issue)
		}
	}
	if result.recovery != nil {
		for _, skip := range result.recovery.NavigationSkips {
			result.Gaps = append(result.Gaps, skip.coverageGap())
		}
		if len(result.recovery.Pages) > 0 || len(result.recovery.NextLine) > 0 {
			for _, index := range group {
				scan.Files[index].Reason = "Source investigation has saved unread ranges or navigation pages."
			}
			scan.acceptQuestions(result, group)
			return nil
		}
		scan.Recovery = nil
	}
	for _, index := range group {
		file := &scan.Files[index]
		file.Disposition, file.Reason = "reviewed", ""
		if file.DependencyGap != "" {
			file.Disposition, file.Reason = "partial", file.DependencyGap
		}
		for _, issue := range result.Gaps {
			if issue.Path == file.Path || issue.Path == "(investigation)" {
				file.Disposition, file.Reason = "partial", issue.Reason
				break
			}
		}
	}
	scan.Gaps = slices.DeleteFunc(scan.Gaps, func(g gap) bool {
		return slices.ContainsFunc(group, func(i int) bool { return scan.Files[i].Path == g.Path })
	})
	for _, issue := range result.Gaps {
		if issue.Path != navigationGapPath {
			scan.Gaps = append(scan.Gaps, issue)
		}
	}
	scan.acceptQuestions(result, group)
	return nil
}

func (r reviewRequest) repositoryPrompt() ([]byte, error) {
	var paths []string
	for _, file := range r.ChangedFiles {
		paths = append(paths, file.Path)
	}
	payload := map[string]any{"review_mode": "repository", "repository": r.Owner + "/" + r.Repo, "profile_id": r.ProfileID,
		"profile_version": r.ProfileVersion, "source_commit_sha": r.HeadSHA, "paths": paths}
	if r.recovery != nil {
		var pages []map[string]any
		for _, p := range r.recovery.Pages {
			pages = append(pages, map[string]any{"capability": p.Capability, "parameters": p.parameters(r)})
		}
		payload["remaining_pages"], payload["next_unread_lines"], payload["verified_ranges"] = pages, r.recovery.NextLine, r.recovery.Read
	}
	return json.Marshal(payload)
}
