package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
)

// General-purpose reads added for callers other than translation: resolving a
// named ref, locating files across the tree, reading part of a large file and
// bounded literal search. The original complete-file and one-directory reads
// are unchanged; each capability here is separate and labels partial results.

type resolveRevisionRequest struct {
	ProfileID        string `json:"profile_id"`
	Repository       string `json:"repository,omitempty"`
	Ref              string `json:"ref,omitempty"`
	UseDefaultBranch bool   `json:"use_default_branch,omitempty"`
	SourceSHA        string `json:"source_commit_sha,omitempty"`
}

type revisionResult struct {
	identityResult
	Ref         string `json:"ref"`
	SourceSHA   string `json:"source_commit_sha"`
	TreeSHA     string `json:"tree_sha"`
	CommittedAt string `json:"committed_at"`
}

// githubCommitView is the REST commit object returned for a named ref.
type githubCommitView struct {
	SHA    string `json:"sha"`
	Commit struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
		Committer struct {
			Date string `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

func (t *repositoryTool) resolveRevision(ctx context.Context, request resolveRevisionRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if request.Repository != "" && !strings.EqualFold(request.Repository, p.Repository) {
		return nil, localError(400, "REPOSITORY_PROFILE_MISMATCH", "profile_id must match the requested owner/repository")
	}
	if (request.UseDefaultBranch && request.Ref != "") ||
		(request.SourceSHA != "" && (request.UseDefaultBranch || request.Ref != "")) {
		return nil, localError(400, "INVALID_REF", "choose at most one of ref, use_default_branch or source_commit_sha")
	}

	ref := request.Ref
	pinnedSHA := request.SourceSHA
	switch {
	case pinnedSHA != "":
		if !shaPattern.MatchString(pinnedSHA) {
			return nil, localError(400, "INVALID_COMMIT_SHA", "source_commit_sha must be a full lowercase Git commit SHA")
		}
		if err := t.checkIdentity(ctx, p); err != nil {
			return nil, err
		}
	case request.UseDefaultBranch:
		actual, err := t.readPinnedIdentity(ctx, p)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(actual.FullName, p.Repository) {
			return nil, localError(409, "REPOSITORY_IDENTITY_CHANGED", "GitHub did not confirm the configured repository name")
		}
		p.BaseBranch = actual.DefaultBranch
		ref = "refs/heads/" + p.BaseBranch
		if !validRef(ref) || len(ref) > 255 {
			return nil, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned an invalid default branch")
		}
		pinnedSHA, err = t.branchSHA(ctx, p)
		if err != nil {
			return nil, err
		}
	default:
		if ref == "" {
			ref = p.BaseBranch
		}
		if !validRef(ref) || len(ref) > 255 {
			return nil, localError(400, "INVALID_REF", "ref must be a branch or tag name")
		}
		if err := t.checkIdentity(ctx, p); err != nil {
			return nil, err
		}
	}
	commitSelector := ref
	if pinnedSHA != "" {
		commitSelector = pinnedSHA
	}
	var commit githubCommitView
	if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/commits/"+escapedRef(commitSelector), nil, nil, &commit); err != nil {
		// GitHub answers an unknown ref with 422 "No commit found for SHA".
		var upstream *githubError
		if errors.As(err, &upstream) && (upstream.Status == http.StatusUnprocessableEntity || upstream.Status == http.StatusNotFound) {
			return nil, localError(404, "RESOURCE_NOT_FOUND_OR_INACCESSIBLE", "ref does not resolve to a commit in this repository")
		}
		return nil, err
	}
	if !shaPattern.MatchString(commit.SHA) || !shaPattern.MatchString(commit.Commit.Tree.SHA) || (pinnedSHA != "" && commit.SHA != pinnedSHA) {
		return nil, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned an unexpected commit identity")
	}
	return revisionResult{identityResult: profileIdentity(p), Ref: ref, SourceSHA: commit.SHA, TreeSHA: commit.Commit.Tree.SHA, CommittedAt: commit.Commit.Committer.Date}, nil
}

type findFilesRequest struct {
	ProfileID   string `json:"profile_id"`
	SourceSHA   string `json:"source_commit_sha"`
	PathPrefix  string `json:"path_prefix,omitempty"`
	NamePattern string `json:"name_pattern,omitempty"`
	PageSize    int    `json:"page_size,omitempty"`
	Cursor      string `json:"cursor,omitempty"`
}

type findFilesResult struct {
	identityResult
	SourceSHA     string      `json:"source_commit_sha"`
	PathPrefix    string      `json:"path_prefix"`
	NamePattern   string      `json:"name_pattern,omitempty"`
	Entries       []fileEntry `json:"entries"`
	Complete      bool        `json:"complete"`
	HasMore       bool        `json:"has_more"`
	NextCursor    string      `json:"next_cursor,omitempty"`
	Total         int         `json:"total_matches"`
	Offset        int         `json:"returned_offset"`
	Count         int         `json:"returned_count"`
	ScopeFiltered bool        `json:"scope_filtered,omitempty"`
}

// validateSelectors checks the optional directory prefix and file-name pattern
// shared by find and search.
func validateSelectors(p repositoryProfile, prefix, pattern string) (string, error) {
	if prefix == "" {
		prefix = "."
	}
	if err := validatePath(prefix, true); err != nil {
		return "", localError(400, "INVALID_PATH", "path_prefix: "+err.Error())
	}
	if !canList(prefix, p.ReadPrefixes) {
		return "", localError(403, "REPOSITORY_SCOPE_DENIED", "path_prefix is outside read_prefixes")
	}
	if pattern != "" {
		if len(pattern) > 128 || strings.Contains(pattern, "/") {
			return "", localError(400, "INVALID_PATTERN", "name_pattern matches the file name only: no slash, at most 128 bytes")
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return "", localError(400, "INVALID_PATTERN", "name_pattern is not a valid shell-style pattern")
		}
	}
	return prefix, nil
}

// recursiveFiles returns every regular or special blob below prefix that the
// profile may read and whose name matches pattern, sorted by path. It is one
// GitHub call for the subtree. A tree GitHub truncates is an error, never a
// partial listing presented as whole.
func (t *repositoryTool) recursiveFiles(ctx context.Context, p repositoryProfile, sourceSHA, prefix, pattern string) ([]gitTreeEntry, error) {
	files, err := t.listings.get(ctx, p, sourceSHA, prefix, func() ([]gitTreeEntry, error) {
		return t.loadRecursiveFiles(ctx, p, sourceSHA, prefix)
	})
	if err != nil {
		return nil, err
	}
	var matches []gitTreeEntry
	for _, file := range files {
		if !inScope(file.Path, p.ReadPrefixes) {
			continue
		}
		if pattern != "" {
			if match, _ := path.Match(pattern, path.Base(file.Path)); !match {
				continue
			}
		}
		matches = append(matches, file)
	}
	return matches, nil
}

func (t *repositoryTool) loadRecursiveFiles(ctx context.Context, p repositoryProfile, sourceSHA, prefix string) ([]gitTreeEntry, error) {
	root, err := t.rootTree(ctx, p, sourceSHA)
	if err != nil {
		return nil, err
	}
	subtree := root
	if prefix != "." {
		e, err := t.entry(ctx, p, root, prefix)
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, localError(404, "RESOURCE_NOT_FOUND_OR_INACCESSIBLE", "path_prefix does not exist at the requested revision")
		}
		if e.Type != "tree" || e.Mode != "040000" {
			return nil, localError(422, "UNSUPPORTED_GIT_MODE", "path_prefix is not a regular Git directory")
		}
		subtree = e.SHA
	}
	var tree gitTree
	if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/git/trees/"+subtree, url.Values{"recursive": {"1"}}, nil, &tree); err != nil {
		return nil, err
	}
	if tree.SHA != subtree {
		return nil, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub tree identity did not match")
	}
	if tree.Truncated {
		return nil, localError(409, "LISTING_INCOMPLETE", "GitHub truncated this tree; narrow path_prefix to list a smaller subtree completely")
	}
	if len(tree.Tree) > t.config.Ext.TreeEntries {
		return nil, localError(422, "LIMIT_EXCEEDED", fmt.Sprintf("tree has %d entries; allowed %d. Narrow path_prefix", len(tree.Tree), t.config.Ext.TreeEntries))
	}
	files := make([]gitTreeEntry, 0, len(tree.Tree))
	for _, entry := range tree.Tree {
		if entry.Type != "blob" {
			continue
		}
		full := entry.Path
		if prefix != "." {
			full = prefix + "/" + entry.Path
		}
		if validatePath(full, false) != nil || !shaPattern.MatchString(entry.SHA) {
			return nil, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned invalid tree entries")
		}
		if !inScope(full, p.ReadPrefixes) {
			continue
		}
		entry.Path = full
		files = append(files, entry)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func (t *repositoryTool) findFiles(ctx context.Context, request findFilesRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	prefix, err := validateSelectors(p, request.PathPrefix, request.NamePattern)
	if err != nil {
		return nil, err
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	size, err := t.pageSize(request.PageSize)
	if err != nil {
		return nil, err
	}
	offset := 0
	if request.Cursor != "" {
		c, err := decodeCursor(request.Cursor, p, "find")
		if err != nil {
			return nil, err
		}
		if c.SHA != request.SourceSHA || c.Path != prefix || c.Pattern != request.NamePattern || (request.PageSize != 0 && request.PageSize != c.PageSize) || c.PageSize > t.config.Limits.MaxPageSize {
			return nil, localError(400, "INVALID_CURSOR", "cursor conflicts with revision, path_prefix, name_pattern or page_size")
		}
		size, offset = c.PageSize, c.Offset
	}
	files, err := t.recursiveFiles(ctx, p, request.SourceSHA, prefix, request.NamePattern)
	if err != nil {
		return nil, err
	}
	if offset > len(files) {
		return nil, localError(400, "INVALID_CURSOR", "cursor exceeds this listing")
	}
	end := offset + min(size, len(files)-offset)
	result := findFilesResult{identityResult: profileIdentity(p), SourceSHA: request.SourceSHA, PathPrefix: prefix, NamePattern: request.NamePattern, Entries: []fileEntry{}, Complete: offset == 0 && end == len(files), HasMore: end < len(files), Total: len(files), Offset: offset, Count: end - offset}
	for _, entry := range files[offset:end] {
		result.Entries = append(result.Entries, fileEntry{Path: entry.Path, Type: entry.Type, Mode: entry.Mode, BlobSHA: entry.SHA, Size: entry.Size})
	}
	result.ScopeFiltered = !inScope(prefix, p.ReadPrefixes)
	if result.HasMore {
		result.NextCursor = encodeCursor(pageCursor{Kind: "find", Profile: p.ID, Version: p.Version, SHA: request.SourceSHA, Path: prefix, Pattern: request.NamePattern, Offset: end, PageSize: size})
	}
	return result, nil
}

type readRangeRequest struct {
	ProfileID       string `json:"profile_id"`
	SourceSHA       string `json:"source_commit_sha"`
	Path            string `json:"path"`
	StartLine       int    `json:"start_line,omitempty"`
	MaxLines        int    `json:"max_lines,omitempty"`
	ExpectedBlobSHA string `json:"expected_blob_sha,omitempty"`
}

type rangeResult struct {
	identityResult
	SourceSHA  string `json:"source_commit_sha"`
	Path       string `json:"path"`
	BlobSHA    string `json:"blob_sha"`
	Mode       string `json:"mode"`
	FileSize   int    `json:"file_size_bytes"`
	TotalLines int    `json:"total_lines"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	Text       string `json:"content_text"`
	Partial    bool   `json:"partial"`
	HasMore    bool   `json:"has_more"`
	RangeHash  string `json:"range_sha256"`
}

// splitLines returns the lines of text with their terminators preserved, so
// joining any run of them reproduces the original bytes exactly.
func splitLines(text string) []string {
	var lines []string
	for len(text) > 0 {
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			lines = append(lines, text)
			break
		}
		lines = append(lines, text[:i+1])
		text = text[i+1:]
	}
	return lines
}

func (t *repositoryTool) readFileRange(ctx context.Context, request readRangeRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if err = validatePath(request.Path, false); err != nil {
		return nil, localError(400, "INVALID_PATH", err.Error())
	}
	if !inScope(request.Path, p.ReadPrefixes) {
		return nil, localError(403, "REPOSITORY_SCOPE_DENIED", "file is outside read_prefixes")
	}
	start := request.StartLine
	if start == 0 {
		start = 1
	}
	maxLines := request.MaxLines
	if maxLines == 0 {
		maxLines = t.config.Ext.RangeLines
	}
	if start < 1 || maxLines < 1 || maxLines > t.config.Ext.RangeLines {
		return nil, localError(400, "INVALID_RANGE", fmt.Sprintf("start_line must be at least 1 and max_lines between 1 and %d", t.config.Ext.RangeLines))
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	root, err := t.rootTree(ctx, p, request.SourceSHA)
	if err != nil {
		return nil, err
	}
	entry, err := t.entry(ctx, p, root, request.Path)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, localError(404, "RESOURCE_NOT_FOUND_OR_INACCESSIBLE", "file does not exist at the requested revision")
	}
	if request.ExpectedBlobSHA != "" && request.ExpectedBlobSHA != entry.SHA {
		return nil, localError(409, "FILE_PRECONDITION_FAILED", "expected_blob_sha does not match this file")
	}
	text, err := t.readBlobLimited(ctx, p, *entry, t.config.Ext.RangeSourceBytes)
	if err != nil {
		return nil, err
	}
	lines := splitLines(text)
	if start > len(lines) && (start != 1 || len(lines) != 0) {
		return nil, localError(400, "INVALID_RANGE", fmt.Sprintf("start_line %d is beyond the file's %d lines", start, len(lines)))
	}
	end := min(start-1+maxLines, len(lines))
	var selected strings.Builder
	last := start - 1
	for i := start - 1; i < end; i++ {
		// The returned text keeps to the complete-read byte ceiling.
		if selected.Len()+len(lines[i]) > t.config.Limits.FileBytes {
			break
		}
		selected.WriteString(lines[i])
		last = i + 1
	}
	if last == start-1 && len(lines) > 0 {
		return nil, localError(422, "LINE_TOO_LARGE", fmt.Sprintf("line %d alone exceeds the allowed %d bytes", start, t.config.Limits.FileBytes))
	}
	content := selected.String()
	return rangeResult{identityResult: profileIdentity(p), SourceSHA: request.SourceSHA, Path: request.Path, BlobSHA: entry.SHA, Mode: entry.Mode,
		FileSize: len(text), TotalLines: len(lines), StartLine: start, EndLine: last, Text: content,
		Partial: start != 1 || last != len(lines), HasMore: last < len(lines), RangeHash: hashBytes([]byte(content))}, nil
}

type searchRequest struct {
	ProfileID     string `json:"profile_id"`
	SourceSHA     string `json:"source_commit_sha"`
	Query         string `json:"query"`
	PathPrefix    string `json:"path_prefix,omitempty"`
	NamePattern   string `json:"name_pattern,omitempty"`
	CaseSensitive bool   `json:"case_sensitive,omitempty"`
	MaxResults    int    `json:"max_results,omitempty"`
	AfterPath     string `json:"after_path,omitempty"`
	AfterLine     int    `json:"after_line,omitempty"`
}

type searchMatch struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	LineText string `json:"line_text"`
}

type skippedSearchFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type searchResult struct {
	identityResult
	SourceSHA     string              `json:"source_commit_sha"`
	Query         string              `json:"query"`
	PathPrefix    string              `json:"path_prefix"`
	NamePattern   string              `json:"name_pattern"`
	CaseSensitive bool                `json:"case_sensitive"`
	AfterPath     string              `json:"after_path"`
	AfterLine     int                 `json:"after_line"`
	Matches       []searchMatch       `json:"matches"`
	MatchCount    int                 `json:"match_count"`
	Candidates    int                 `json:"candidate_files"`
	FilesScanned  int                 `json:"files_scanned"`
	FilesSkipped  int                 `json:"files_skipped"`
	SkippedFiles  []skippedSearchFile `json:"skipped_files"`
	SkipsClipped  bool                `json:"skipped_files_truncated"`
	BytesScanned  int                 `json:"bytes_scanned"`
	Complete      bool                `json:"complete"`
	NextAfterPath string              `json:"next_after_path,omitempty"`
	NextAfterLine int                 `json:"next_after_line,omitempty"`
}

// maxMatchLineBytes bounds one returned line; long lines are cut on a UTF-8 boundary.
const maxMatchLineBytes = 300

// searchText is a bounded literal scan at a pinned commit. GitHub's code search
// covers only the default branch and cannot be pinned, so this reads candidate
// files one by one inside the invocation's request allowance and reports
// exactly what it covered.
func (t *repositoryTool) searchText(ctx context.Context, request searchRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(request.Query) == "" || len(request.Query) > 256 || strings.ContainsAny(request.Query, "\n\r") || validateText(request.Query, 256) != nil {
		return nil, localError(400, "INVALID_QUERY", "query must be one line of literal text, at most 256 bytes")
	}
	prefix, err := validateSelectors(p, request.PathPrefix, request.NamePattern)
	if err != nil {
		return nil, err
	}
	if request.AfterPath != "" {
		if err := validatePath(request.AfterPath, false); err != nil {
			return nil, localError(400, "INVALID_PATH", "after_path: "+err.Error())
		}
	}
	if request.AfterLine < 0 || (request.AfterLine > 0 && request.AfterPath == "") {
		return nil, localError(400, "INVALID_REQUEST", "after_line continues inside after_path and must be given together with it")
	}
	maxResults := request.MaxResults
	if maxResults == 0 {
		maxResults = t.config.Ext.SearchResults
	}
	if maxResults < 1 || maxResults > t.config.Ext.SearchResults {
		return nil, localError(400, "INVALID_REQUEST", fmt.Sprintf("max_results must be between 1 and %d", t.config.Ext.SearchResults))
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	files, err := t.recursiveFiles(ctx, p, request.SourceSHA, prefix, request.NamePattern)
	if err != nil {
		return nil, err
	}
	needle := request.Query
	if !request.CaseSensitive {
		needle = strings.ToLower(needle)
	}
	result := searchResult{identityResult: profileIdentity(p), SourceSHA: request.SourceSHA, Query: request.Query, Matches: []searchMatch{}, Complete: true}
	result.PathPrefix, result.NamePattern, result.CaseSensitive = prefix, request.NamePattern, request.CaseSensitive
	result.AfterPath, result.AfterLine = request.AfterPath, request.AfterLine
	result.SkippedFiles = []skippedSearchFile{}
	budgetExhausted := false
	for _, file := range files {
		// A continuation resumes inside after_path when after_line is given,
		// and after it otherwise.
		resumeLine := 0
		if request.AfterPath != "" {
			if file.Path < request.AfterPath || (file.Path == request.AfterPath && request.AfterLine == 0) {
				continue
			}
			if file.Path == request.AfterPath {
				resumeLine = request.AfterLine
			}
		}
		result.Candidates++
		// Stop cleanly at a bound and tell the caller where to resume.
		if budgetExhausted || result.FilesScanned >= t.config.Ext.SearchFiles || len(result.Matches) >= maxResults {
			result.Complete = false
			continue
		}
		text, err := t.readBlob(ctx, p, file)
		if err != nil {
			var local *operationError
			if errors.As(err, &local) {
				if local.Problem.Code == "UPSTREAM_REQUEST_BUDGET" {
					// Later cached files cannot move the cursor past this unread blob.
					result.Complete = false
					budgetExhausted = true
					continue
				}
				// Oversize, binary or non-regular files are not searchable text.
				if local.Status == 422 {
					result.FilesSkipped++
					if len(result.SkippedFiles) < 20 {
						result.SkippedFiles = append(result.SkippedFiles, skippedSearchFile{file.Path, local.Problem.Code})
					} else {
						result.SkipsClipped = true
					}
					result.NextAfterPath, result.NextAfterLine = file.Path, 0
					continue
				}
			}
			return nil, err
		}
		result.FilesScanned++
		result.BytesScanned += len(text)
		// With no line position the file is finished; a stop inside it below
		// records the last line returned so nothing in between is lost.
		result.NextAfterPath, result.NextAfterLine = file.Path, 0
		lastReturned := resumeLine
		for number, line := range splitLines(text) {
			if number+1 <= resumeLine {
				continue
			}
			haystack := line
			if !request.CaseSensitive {
				haystack = strings.ToLower(line)
			}
			if !strings.Contains(haystack, needle) {
				continue
			}
			if len(result.Matches) >= maxResults {
				result.Complete = false
				// Every line up to this unreturned match has been examined.
				result.NextAfterLine = max(lastReturned, number)
				break
			}
			lastReturned = number + 1
			shown := strings.TrimRight(line, "\r\n")
			if len(shown) > maxMatchLineBytes {
				shown = strings.ToValidUTF8(shown[:maxMatchLineBytes], "")
			}
			result.Matches = append(result.Matches, searchMatch{Path: file.Path, Line: number + 1, LineText: shown})
		}
	}
	result.MatchCount = len(result.Matches)
	if result.Complete {
		result.NextAfterPath, result.NextAfterLine = "", 0
	}
	return result, nil
}
