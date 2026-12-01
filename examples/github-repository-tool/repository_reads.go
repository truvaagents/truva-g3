package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

type identityResult struct {
	ProfileID      string `json:"profile_id"`
	ProfileVersion string `json:"profile_version"`
	Repository     string `json:"repository"`
	RepositoryID   int64  `json:"repository_id"`
}

func profileIdentity(p repositoryProfile) identityResult {
	return identityResult{p.ID, p.Version, p.Repository, p.RepositoryID}
}

type listFilesRequest struct {
	ProfileID string `json:"profile_id"`
	Path      string `json:"path,omitempty"`
	SourceSHA string `json:"source_commit_sha,omitempty"`
	PageSize  int    `json:"page_size,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}
type readFileRequest struct {
	ProfileID       string `json:"profile_id"`
	SourceSHA       string `json:"source_commit_sha"`
	Path            string `json:"path"`
	ExpectedBlobSHA string `json:"expected_blob_sha,omitempty"`
	MaxBytes        int    `json:"max_bytes,omitempty"`
}
type listPRRequest struct {
	ProfileID string `json:"profile_id"`
	PageSize  int    `json:"page_size,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}
type changesRequest struct {
	ProfileID    string `json:"profile_id"`
	PRNumber     int    `json:"pull_request_number"`
	PageSize     int    `json:"page_size,omitempty"`
	Cursor       string `json:"cursor,omitempty"`
	MetadataOnly bool   `json:"metadata_only,omitempty"`
}
type fileEntry struct {
	Path    string `json:"path"`
	Type    string `json:"type"`
	Mode    string `json:"mode"`
	BlobSHA string `json:"blob_sha,omitempty"`
	TreeSHA string `json:"tree_sha,omitempty"`
	Size    *int   `json:"size_bytes,omitempty"`
}
type directoryResult struct {
	identityResult
	SourceSHA  string      `json:"source_commit_sha"`
	Path       string      `json:"path"`
	Entries    []fileEntry `json:"entries"`
	Complete   bool        `json:"directory_complete"`
	HasMore    bool        `json:"has_more"`
	NextCursor string      `json:"next_cursor,omitempty"`
	Total      int         `json:"total_entries"`
	Offset     int         `json:"returned_offset"`
	Count      int         `json:"returned_count"`
}
type fileResult struct {
	identityResult
	SourceSHA string `json:"source_commit_sha"`
	Path      string `json:"path"`
	BlobSHA   string `json:"blob_sha"`
	Mode      string `json:"mode"`
	Size      int    `json:"size_bytes"`
	Hash      string `json:"content_sha256"`
	Text      string `json:"content_text"`
}
type pullRequestView struct {
	Number           int    `json:"number"`
	Title            string `json:"title"`
	Body             string `json:"body"`
	URL              string `json:"url"`
	State            string `json:"state"`
	Draft            bool   `json:"draft"`
	Merged           bool   `json:"merged"`
	HeadRepository   string `json:"head_repository"`
	HeadRepositoryID int64  `json:"head_repository_id"`
	HeadBranch       string `json:"head_branch"`
	HeadSHA          string `json:"head_sha"`
	BaseRepository   string `json:"base_repository"`
	BaseRepositoryID int64  `json:"base_repository_id"`
	BaseBranch       string `json:"base_branch"`
	BaseSHA          string `json:"base_sha"`
	UpdatedAt        string `json:"updated_at"`
}

func viewPR(p githubPR) pullRequestView {
	v := pullRequestView{Number: p.Number, Title: p.Title, Body: p.Body, URL: p.URL, State: p.State, Draft: p.Draft, Merged: p.Merged, HeadBranch: p.Head.Ref, HeadSHA: p.Head.SHA, BaseBranch: p.Base.Ref, BaseSHA: p.Base.SHA, UpdatedAt: p.UpdatedAt}
	if p.Head.Repo != nil {
		v.HeadRepository = p.Head.Repo.FullName
		v.HeadRepositoryID = p.Head.Repo.ID
	}
	if p.Base.Repo != nil {
		v.BaseRepository = p.Base.Repo.FullName
		v.BaseRepositoryID = p.Base.Repo.ID
	}
	return v
}

type pullRequestsResult struct {
	identityResult
	BaseBranch       string            `json:"base_branch"`
	RepositoryViewID string            `json:"repository_view_id,omitempty"`
	PRs              []pullRequestView `json:"pull_requests"`
	HasMore          bool              `json:"has_more"`
	NextCursor       string            `json:"next_cursor,omitempty"`
	Complete         bool              `json:"complete"`
	Offset           int               `json:"returned_offset"`
	Count            int               `json:"returned_count"`
}
type changedFileView struct {
	Path           string  `json:"path"`
	PreviousPath   string  `json:"previous_path,omitempty"`
	Status         string  `json:"status"`
	BlobSHA        string  `json:"blob_sha,omitempty"`
	Additions      int     `json:"additions"`
	Deletions      int     `json:"deletions"`
	Patch          *string `json:"patch,omitempty"`
	PatchAvailable bool    `json:"patch_available"`
	PatchComplete  bool    `json:"patch_complete"`
}

// patchComplete reports whether a patch holds every changed line of its file.
// GitHub omits the patch of binary files and very large diffs but still
// reports the file's full addition and deletion counts, so a patch whose own
// added and removed lines match those counts is complete. A missing patch is
// never complete, which also covers a pure rename that has nothing to compare.
func patchComplete(patch *string, additions, deletions int) bool {
	if patch == nil {
		return false
	}
	added, removed := 0, 0
	// GitHub's patch has hunks only, without file headers, so every line
	// starting with + or - outside a hunk header is a changed line. The
	// "\ No newline at end of file" marker is not.
	for _, line := range strings.Split(*patch, "\n") {
		switch {
		case strings.HasPrefix(line, "@@"):
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			removed++
		}
	}
	return added == additions && removed == deletions
}

type changesResult struct {
	identityResult
	PR            pullRequestView   `json:"pull_request"`
	MergeBaseSHA  string            `json:"merge_base_sha,omitempty"`
	Files         []changedFileView `json:"files"`
	HasMore       bool              `json:"has_more"`
	NextCursor    string            `json:"next_cursor,omitempty"`
	Complete      bool              `json:"complete"`
	RawOffset     int               `json:"raw_returned_offset"`
	RawCount      int               `json:"raw_returned_count"`
	Total         int               `json:"upstream_changed_files"`
	ScopeFiltered bool              `json:"scope_filtered"`
	PatchComplete bool              `json:"patches_complete"`
	Coverage      string            `json:"coverage"`
}

type pageCursor struct {
	Kind     string `json:"kind"`
	Profile  string `json:"profile"`
	Version  string `json:"version"`
	SHA      string `json:"sha,omitempty"`
	Path     string `json:"path,omitempty"`
	Offset   int    `json:"offset"`
	PageSize int    `json:"page_size"`
	PRNumber int    `json:"pr_number,omitempty"`
	Tuple    string `json:"tuple,omitempty"`
	Pattern  string `json:"pattern,omitempty"`
}

func encodeCursor(c pageCursor) string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}
func decodeCursor(value string, p repositoryProfile, kind string) (pageCursor, error) {
	var c pageCursor
	data, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return c, localError(400, "INVALID_CURSOR", "cursor is not valid base64url")
	}
	if err := decodeStrict(strings.NewReader(string(data)), len(data), &c); err != nil {
		return c, localError(400, "INVALID_CURSOR", "cursor is malformed")
	}
	if c.Kind != kind || c.Profile != p.ID || c.Version != p.Version || c.Offset < 0 || c.PageSize <= 0 {
		return c, localError(409, "PROFILE_CHANGED", "cursor does not match this profile or operation")
	}
	return c, nil
}

func (t *repositoryTool) profile(id string) (repositoryProfile, error) {
	p, ok := t.profiles[id]
	if !ok {
		return p, localError(400, "UNKNOWN_PROFILE", "profile_id must name a configured repository profile")
	}
	return p, nil
}
func requirePublicRepository(p repositoryProfile, actual repositoryIdentity) error {
	if p.AnonymousRead && (actual.Private == nil || *actual.Private) {
		return localError(403, "PUBLIC_REPOSITORY_REQUIRED", "anonymous reads require a public repository")
	}
	return nil
}

func (t *repositoryTool) checkIdentity(ctx context.Context, p repositoryProfile) error {
	cache, _ := ctx.Value(invocationKey{}).(*invocationBudget)
	key := immutableRepositoryKey(p)
	if cache != nil {
		cache.readsMu.Lock()
		checked := cache.identities[key]
		cache.readsMu.Unlock()
		if checked {
			return nil
		}
	}
	if _, err := t.readPinnedIdentity(ctx, p); err != nil {
		return err
	}
	if cache != nil {
		cache.readsMu.Lock()
		if cache.identities == nil {
			cache.identities = map[string]bool{}
		}
		cache.identities[key] = true
		cache.readsMu.Unlock()
	}
	return nil
}

func (t *repositoryTool) readPinnedIdentity(ctx context.Context, p repositoryProfile) (repositoryIdentity, error) {
	var actual repositoryIdentity
	if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p), nil, nil, &actual); err != nil {
		return repositoryIdentity{}, err
	}
	if actual.ID != p.RepositoryID {
		return repositoryIdentity{}, localError(409, "REPOSITORY_IDENTITY_CHANGED", "configured repository no longer has the pinned GitHub repository ID")
	}
	if err := requirePublicRepository(p, actual); err != nil {
		return repositoryIdentity{}, err
	}
	return actual, nil
}

func immutableRepositoryKey(p repositoryProfile) string {
	return strings.ToLower(p.Repository) + ":" + strconv.FormatInt(p.RepositoryID, 10)
}
func (t *repositoryTool) branchSHA(ctx context.Context, p repositoryProfile) (string, error) {
	var ref gitReference
	if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/git/ref/heads/"+escapedRef(p.BaseBranch), nil, nil, &ref); err != nil {
		return "", err
	}
	if ref.Ref != "refs/heads/"+p.BaseBranch || ref.Object.Type != "commit" || !shaPattern.MatchString(ref.Object.SHA) {
		return "", localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned an unexpected branch identity")
	}
	return ref.Object.SHA, nil
}
func (t *repositoryTool) rootTree(ctx context.Context, p repositoryProfile, sha string) (string, error) {
	if !shaPattern.MatchString(sha) {
		return "", localError(400, "INVALID_COMMIT_SHA", "source_commit_sha must be a full lowercase Git commit SHA")
	}
	cache, _ := ctx.Value(invocationKey{}).(*invocationBudget)
	key := immutableRepositoryKey(p) + ":" + sha
	if cache != nil {
		cache.readsMu.Lock()
		root, found := cache.roots[key]
		cache.readsMu.Unlock()
		if found {
			return root, nil
		}
	}
	objectKey := authorizedObjectKey(ctx, p, "commit", sha)
	if root, ok := t.objects.get(objectKey); ok {
		return root, nil
	}
	var commit gitCommit
	if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/git/commits/"+sha, nil, nil, &commit); err != nil {
		return "", err
	}
	if commit.SHA != sha || !shaPattern.MatchString(commit.Tree.SHA) {
		return "", localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub commit identity did not match the requested revision")
	}
	if cache != nil {
		cache.readsMu.Lock()
		if cache.roots == nil {
			cache.roots = map[string]string{}
		}
		cache.roots[key] = commit.Tree.SHA
		cache.readsMu.Unlock()
	}
	t.objects.put(objectKey, commit.Tree.SHA, t.config.Limits.ResponseBytes)
	return commit.Tree.SHA, nil
}
func (t *repositoryTool) tree(ctx context.Context, p repositoryProfile, sha string) (gitTree, error) {
	cache, _ := ctx.Value(invocationKey{}).(*invocationBudget)
	key := immutableRepositoryKey(p) + ":" + sha
	if cache != nil {
		cache.readsMu.Lock()
		cached, found := cache.trees[key]
		cache.readsMu.Unlock()
		if found {
			return cloneGitTree(cached), nil
		}
	}
	var result gitTree
	objectKey := authorizedObjectKey(ctx, p, "tree", sha)
	if raw, ok := t.objects.get(objectKey); ok {
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			return gitTree{}, err
		}
		return result, nil
	}
	_, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/git/trees/"+sha, nil, nil, &result)
	if err != nil {
		return result, err
	}
	if result.SHA != sha {
		return result, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub tree identity did not match")
	}
	if result.Truncated {
		return result, localError(409, "LISTING_INCOMPLETE", "GitHub truncated this directory; no exhaustive listing is available")
	}
	seen := map[string]bool{}
	for _, entry := range result.Tree {
		if strings.Contains(entry.Path, "/") || validatePath(entry.Path, false) != nil || !shaPattern.MatchString(entry.SHA) || seen[entry.Path] {
			return result, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned invalid directory entries")
		}
		seen[entry.Path] = true
	}
	if cache != nil {
		// Reuse the configured response-byte allowance as an aggregate encoded
		// cache bound. A large directory can still be read without being retained;
		// caching never multiplies the response allowance by the request count.
		encoded, err := json.Marshal(result)
		if err != nil {
			return result, err
		}
		t.objects.put(objectKey, string(encoded), t.config.Limits.ResponseBytes)
		cache.readsMu.Lock()
		if cache.trees == nil {
			cache.trees = map[string]gitTree{}
		}
		if _, exists := cache.trees[key]; !exists && len(encoded) <= t.config.Limits.ResponseBytes-cache.treeBytes {
			cache.trees[key] = cloneGitTree(result)
			cache.treeBytes += len(encoded)
		}
		cache.readsMu.Unlock()
	}
	return result, nil
}

func cloneGitTree(tree gitTree) gitTree {
	tree.Tree = append([]gitTreeEntry(nil), tree.Tree...)
	for i := range tree.Tree {
		if tree.Tree[i].Size != nil {
			size := *tree.Tree[i].Size
			tree.Tree[i].Size = &size
		}
	}
	return tree
}

func (t *repositoryTool) entry(ctx context.Context, p repositoryProfile, root, path string) (*gitTreeEntry, error) {
	parts := strings.Split(path, "/")
	current := root
	for i, part := range parts {
		tree, err := t.tree(ctx, p, current)
		if err != nil {
			return nil, err
		}
		var found *gitTreeEntry
		for _, e := range tree.Tree {
			if e.Path == part {
				copy := e
				found = &copy
				break
			}
		}
		if found == nil {
			return nil, nil
		}
		if i == len(parts)-1 {
			return found, nil
		}
		if found.Type != "tree" || found.Mode != "040000" {
			return nil, localError(422, "UNSUPPORTED_GIT_MODE", "an ancestor path is not a regular Git directory")
		}
		current = found.SHA
	}
	return nil, nil
}

func (t *repositoryTool) readBlob(ctx context.Context, p repositoryProfile, entry gitTreeEntry) (string, error) {
	return t.readBlobLimited(ctx, p, entry, t.config.Limits.FileBytes)
}

// readBlobLimited reads one regular text blob of at most max decoded bytes.
// Complete reads use the file ceiling; ranged reads pass their larger source ceiling.
func (t *repositoryTool) readBlobLimited(ctx context.Context, p repositoryProfile, entry gitTreeEntry, max int) (string, error) {
	if entry.Type != "blob" || (entry.Mode != "100644" && entry.Mode != "100755") {
		return "", localError(422, "UNSUPPORTED_GIT_MODE", "only regular Git text files can be read")
	}
	if entry.Size != nil && *entry.Size > max {
		return "", localError(422, "FILE_TOO_LARGE", fmt.Sprintf("file received %d bytes; allowed %d", *entry.Size, max))
	}
	objectKey := authorizedObjectKey(ctx, p, "blob", entry.SHA)
	if text, ok := t.objects.get(objectKey); ok {
		if len(text) > max {
			return "", localError(422, "FILE_TOO_LARGE", "cached blob exceeds this operation's size limit")
		}
		return text, nil
	}
	var blob gitBlob
	if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/git/blobs/"+entry.SHA, nil, nil, &blob); err != nil {
		return "", err
	}
	if blob.SHA != entry.SHA || blob.Encoding != "base64" || blob.Size < 0 || blob.Size > max {
		return "", localError(422, "FILE_TOO_LARGE_OR_INVALID", "GitHub blob identity, encoding or size is unsupported")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(blob.Content)
	if err != nil {
		return "", localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub blob content is not valid base64")
	}
	if len(decoded) != blob.Size {
		return "", localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub blob size does not match its content")
	}
	text := string(decoded)
	if err := validateText(text, max); err != nil {
		return "", localError(422, "UNSUPPORTED_TEXT", err.Error())
	}
	if gitContentBlobSHA(text) == entry.SHA {
		t.objects.put(objectKey, text, t.config.Limits.ResponseBytes)
	}
	return text, nil
}

func (t *repositoryTool) pageSize(requested int) (int, error) {
	if requested == 0 {
		return t.config.Limits.PageSize, nil
	}
	if requested < 1 || requested > t.config.Limits.MaxPageSize {
		return 0, localError(400, "INVALID_PAGE_SIZE", fmt.Sprintf("page_size must be between 1 and %d", t.config.Limits.MaxPageSize))
	}
	return requested, nil
}

func (t *repositoryTool) listFiles(ctx context.Context, request listFilesRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	if request.Path == "" {
		request.Path = "."
	}
	if err = validatePath(request.Path, true); err != nil {
		return nil, localError(400, "INVALID_PATH", err.Error())
	}
	if !canList(request.Path, p.ReadPrefixes) {
		return nil, localError(403, "REPOSITORY_SCOPE_DENIED", "directory is outside read_prefixes")
	}
	size, err := t.pageSize(request.PageSize)
	if err != nil {
		return nil, err
	}
	offset := 0
	if request.Cursor != "" {
		c, err := decodeCursor(request.Cursor, p, "files")
		if err != nil {
			return nil, err
		}
		if c.Path != request.Path || (request.SourceSHA != "" && c.SHA != request.SourceSHA) || (request.PageSize != 0 && request.PageSize != c.PageSize) || c.PageSize > t.config.Limits.MaxPageSize {
			return nil, localError(400, "INVALID_CURSOR", "cursor conflicts with path, revision or page_size")
		}
		request.SourceSHA = c.SHA
		size = c.PageSize
		offset = c.Offset
	}
	if request.SourceSHA == "" {
		request.SourceSHA, err = t.branchSHA(ctx, p)
		if err != nil {
			return nil, err
		}
	}
	root, err := t.rootTree(ctx, p, request.SourceSHA)
	if err != nil {
		return nil, err
	}
	directory := root
	if request.Path != "." {
		e, err := t.entry(ctx, p, root, request.Path)
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, localError(404, "RESOURCE_NOT_FOUND_OR_INACCESSIBLE", "directory does not exist at the requested revision")
		}
		if e.Type != "tree" || e.Mode != "040000" {
			return nil, localError(422, "UNSUPPORTED_GIT_MODE", "path is not a regular Git directory")
		}
		directory = e.SHA
	}
	tree, err := t.tree(ctx, p, directory)
	if err != nil {
		return nil, err
	}
	entries := make([]fileEntry, 0, len(tree.Tree))
	for _, entry := range tree.Tree {
		path := entry.Path
		if request.Path != "." {
			path = request.Path + "/" + path
		}
		if !inScope(path, p.ReadPrefixes) && (entry.Type != "tree" || !canList(path, p.ReadPrefixes)) {
			continue
		}
		view := fileEntry{Path: path, Type: entry.Type, Mode: entry.Mode, Size: entry.Size}
		switch entry.Type {
		case "tree":
			view.TreeSHA = entry.SHA
		case "blob":
			view.BlobSHA = entry.SHA
		}
		entries = append(entries, view)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if offset > len(entries) {
		return nil, localError(400, "INVALID_CURSOR", "cursor exceeds this directory")
	}
	end := offset + min(size, len(entries)-offset)
	result := directoryResult{identityResult: profileIdentity(p), SourceSHA: request.SourceSHA, Path: request.Path, Entries: entries[offset:end], Complete: offset == 0 && end == len(entries), HasMore: end < len(entries), Total: len(entries), Offset: offset, Count: end - offset}
	if result.HasMore {
		result.NextCursor = encodeCursor(pageCursor{Kind: "files", Profile: p.ID, Version: p.Version, SHA: request.SourceSHA, Path: request.Path, Offset: end, PageSize: size})
	}
	return result, nil
}

func (t *repositoryTool) readFile(ctx context.Context, request readFileRequest) (any, error) {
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
	maxBytes := t.config.Limits.FileBytes
	if request.MaxBytes != 0 {
		if request.MaxBytes < 1 || request.MaxBytes > t.config.Ext.RangeSourceBytes {
			return nil, localError(400, "INVALID_READ_LIMIT", "max_bytes must be positive and within the configured range_source_bytes ceiling")
		}
		maxBytes = request.MaxBytes
	}
	text, err := t.readBlobLimited(ctx, p, *entry, maxBytes)
	if err != nil {
		return nil, err
	}
	return fileResult{identityResult: profileIdentity(p), SourceSHA: request.SourceSHA, Path: request.Path, BlobSHA: entry.SHA, Mode: entry.Mode, Size: len(text), Hash: hashBytes([]byte(text)), Text: text}, nil
}

func nextPage(headers http.Header, endpoint string) (bool, error) {
	for _, part := range strings.Split(headers.Get("Link"), ",") {
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		left, right := strings.Index(part, "<"), strings.Index(part, ">")
		if left < 0 || right <= left {
			return false, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub pagination Link is malformed")
		}
		u, err := url.Parse(part[left+1 : right])
		if err != nil || u.Scheme != "https" || u.Host != "api.github.com" || u.Path != endpoint || u.Fragment != "" || u.User != nil {
			return false, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub pagination Link escaped the configured endpoint")
		}
		return true, nil
	}
	return false, nil
}

func (t *repositoryTool) getPR(ctx context.Context, p repositoryProfile, number int) (githubPR, error) {
	var result githubPR
	_, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/pulls/"+strconv.Itoa(number), nil, nil, &result)
	if err != nil {
		return result, err
	}
	if result.Number != number || result.Base.Repo == nil || result.Base.Repo.ID != p.RepositoryID {
		return result, localError(409, "PUBLICATION_STATE_CONFLICT", "pull request repository identity does not match")
	}
	return result, nil
}
func prTuple(p githubPR) string {
	bytes, _ := json.Marshal(struct{ Head, Base prSide }{p.Head, p.Base})
	return hashBytes(bytes)
}

func (t *repositoryTool) listPullRequests(ctx context.Context, request listPRRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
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
		c, err := decodeCursor(request.Cursor, p, "pulls")
		if err != nil {
			return nil, err
		}
		if c.PageSize > t.config.Limits.MaxPageSize || (request.PageSize != 0 && request.PageSize != c.PageSize) {
			return nil, localError(400, "INVALID_CURSOR", "cursor conflicts with page_size")
		}
		size = c.PageSize
		offset = c.Offset
	}
	result := pullRequestsResult{identityResult: profileIdentity(p), BaseBranch: p.BaseBranch, PRs: []pullRequestView{}, Offset: offset}
	var generation string
	if request.Cursor == "" && t.store != nil {
		scope, err := t.store.Scope(ctx, p)
		if err != nil {
			return nil, journalFailure(nil)
		}
		generation = scope.Generation
	}
	endpoint := repoPath(p) + "/pulls"
	position := offset
	for len(result.PRs) < size {
		var page []githubPR
		headers, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint, url.Values{"state": {"open"}, "base": {p.BaseBranch}, "per_page": {"100"}, "page": {strconv.Itoa(position/100 + 1)}}, nil, &page)
		if err != nil {
			return nil, err
		}
		more, err := nextPage(headers, endpoint)
		if err != nil {
			return nil, err
		}
		skip := position % 100
		if skip > len(page) {
			return nil, localError(409, "PR_LIST_CHANGED", "pull request pagination changed; begin a fresh inspection")
		}
		take := min(size-len(result.PRs), len(page)-skip)
		for _, pr := range page[skip : skip+take] {
			if pr.Base.Repo == nil || pr.Base.Repo.ID != p.RepositoryID || pr.Base.Ref != p.BaseBranch || pr.State != "open" {
				return nil, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned an unexpected PR in this query")
			}
			result.PRs = append(result.PRs, viewPR(pr))
		}
		position += take
		result.HasMore = skip+take < len(page) || more
		if !result.HasMore || take == 0 {
			break
		}
	}
	result.Count = len(result.PRs)
	result.Complete = offset == 0 && !result.HasMore
	if result.HasMore {
		result.NextCursor = encodeCursor(pageCursor{Kind: "pulls", Profile: p.ID, Version: p.Version, Offset: position, PageSize: size})
	}
	if result.Complete && request.Cursor == "" && t.store != nil {
		scope, err := t.store.Scope(ctx, p)
		if err != nil {
			return nil, journalFailure(nil)
		}
		if generation != scope.Generation {
			return nil, localError(409, "REPOSITORY_VIEW_CHANGED", "Publication state changed during PR discovery; inspect the complete current list again")
		}
		result.RepositoryViewID, err = repositoryViewID(p, generation, result.PRs)
		if err != nil {
			return nil, err
		}
	}
	telemetry.AddSpanEvent(ctx, "repository_view.observed",
		attribute.String("request_id", telemetry.GetBaggage(ctx)["request_id"]),
		attribute.String("repository_view_id", result.RepositoryViewID),
		attribute.Bool("complete", result.Complete),
		attribute.Int("pull_request_count", result.Count),
	)
	return result, nil
}

func (t *repositoryTool) pullRequestChanges(ctx context.Context, request changesRequest) (any, error) {
	if request.PRNumber <= 0 {
		return nil, localError(400, "INVALID_PR_NUMBER", "pull_request_number must be a positive integer")
	}
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	pr, err := t.getPR(ctx, p, request.PRNumber)
	if err != nil {
		return nil, err
	}
	tuple := prTuple(pr)
	size, err := t.pageSize(request.PageSize)
	if err != nil {
		return nil, err
	}
	offset := 0
	if request.Cursor != "" {
		c, err := decodeCursor(request.Cursor, p, "changes")
		if err != nil {
			return nil, err
		}
		if c.PRNumber != request.PRNumber || c.Tuple != tuple {
			return nil, localError(409, "PR_COMPARISON_CHANGED", "PR head/base changed since the previous page")
		}
		if c.PageSize > t.config.Limits.MaxPageSize || (request.PageSize != 0 && c.PageSize != request.PageSize) {
			return nil, localError(400, "INVALID_CURSOR", "cursor conflicts with page_size")
		}
		offset = c.Offset
		size = c.PageSize
	}
	if pr.ChangedFiles > 3000 {
		return nil, localError(409, "PR_CHANGES_INCOMPLETE", "GitHub caps changed-file enumeration at 3000; this PR exceeds that coverage")
	}
	result := changesResult{identityResult: profileIdentity(p), PR: viewPR(pr), Files: []changedFileView{}, RawOffset: offset, Total: pr.ChangedFiles, Coverage: "page"}
	position := offset
	endpoint := repoPath(p) + "/pulls/" + strconv.Itoa(request.PRNumber) + "/files"
	for result.RawCount < size {
		var page []githubChangedFile
		headers, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint, url.Values{"per_page": {"100"}, "page": {strconv.Itoa(position/100 + 1)}}, nil, &page)
		if err != nil {
			return nil, err
		}
		more, err := nextPage(headers, endpoint)
		if err != nil {
			return nil, err
		}
		skip := position % 100
		if skip > len(page) {
			return nil, localError(409, "PR_CHANGES_INCOMPLETE", "PR pagination no longer matches its metadata")
		}
		take := min(size-result.RawCount, len(page)-skip)
		for _, file := range page[skip : skip+take] {
			if validatePath(file.Filename, false) != nil || (file.PreviousFilename != "" && validatePath(file.PreviousFilename, false) != nil) {
				return nil, localError(422, "UNSUPPORTED_GIT_PATH", "PR contains an unsupported Git path")
			}
			if !inScope(file.Filename, p.ReadPrefixes) || (file.PreviousFilename != "" && !inScope(file.PreviousFilename, p.ReadPrefixes)) {
				result.ScopeFiltered = true
				continue
			}
			view := changedFileView{
				Path: file.Filename, PreviousPath: file.PreviousFilename, Status: file.Status,
				BlobSHA: file.SHA, Additions: file.Additions, Deletions: file.Deletions,
			}
			if !request.MetadataOnly {
				view.Patch = file.Patch
				view.PatchAvailable = file.Patch != nil
				view.PatchComplete = patchComplete(file.Patch, file.Additions, file.Deletions)
			}
			result.Files = append(result.Files, view)
		}
		position += take
		result.RawCount += take
		result.HasMore = skip+take < len(page) || more
		if !result.HasMore || take == 0 {
			break
		}
	}
	after, err := t.getPR(ctx, p, request.PRNumber)
	if err != nil {
		return nil, err
	}
	if prTuple(after) != tuple || after.ChangedFiles != pr.ChangedFiles {
		return nil, localError(409, "PR_COMPARISON_CHANGED", "PR head/base changed while reading its changes")
	}
	if !result.HasMore && position != pr.ChangedFiles {
		return nil, localError(409, "PR_CHANGES_INCOMPLETE", "enumerated changed files do not cover GitHub PR metadata")
	}
	result.Complete = offset == 0 && !result.HasMore && !result.ScopeFiltered
	if result.Complete {
		result.Coverage = "complete_permitted_file_listing"
	}
	result.PatchComplete = result.Complete && !request.MetadataOnly
	for _, file := range result.Files {
		result.PatchComplete = result.PatchComplete && file.PatchComplete
	}
	if result.HasMore {
		result.NextCursor = encodeCursor(pageCursor{Kind: "changes", Profile: p.ID, Version: p.Version, Offset: position, PageSize: size, PRNumber: request.PRNumber, Tuple: tuple})
	}
	return result, nil
}

// getPullRequestChanges serves get_pull_request_changes: the changes plus the
// merge base an agent needs to read each file as it was before the pull
// request. Internal callers such as the publication view use
// pullRequestChanges directly and spend no request on the merge base.
func (t *repositoryTool) getPullRequestChanges(ctx context.Context, request changesRequest) (any, error) {
	value, err := t.pullRequestChanges(ctx, request)
	if err != nil {
		return nil, err
	}
	result := value.(changesResult)
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	result.MergeBaseSHA = t.mergeBase(ctx, p, result.PR.BaseSHA, result.PR.HeadSHA)
	return result, nil
}

// mergeBase returns the commit a pull request's changes are measured from.
// GitHub diffs a pull request from the merge base of its base and head, which
// differs from base_sha once the base branch has moved on. The comparison's
// second page carries the merge base without the changed files, so the call
// stays small whatever the pull request's size. The merge base adds to the
// result rather than gating it: when GitHub cannot provide one, the field is
// left out and the changes are still returned.
func (t *repositoryTool) mergeBase(ctx context.Context, p repositoryProfile, baseSHA, headSHA string) string {
	if !shaPattern.MatchString(baseSHA) || !shaPattern.MatchString(headSHA) {
		return ""
	}
	var comparison struct {
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	endpoint := repoPath(p) + "/compare/" + baseSHA + "..." + headSHA
	if _, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint, url.Values{"per_page": {"1"}, "page": {"2"}}, nil, &comparison); err != nil {
		t.logWarn(ctx, "Pull request merge base unavailable", map[string]any{"operation": "get_pull_request_changes", "error_type": "merge_base_unavailable", "error_code": classifyOperationError(err, false).Problem.Code})
		return ""
	}
	if !shaPattern.MatchString(comparison.MergeBaseCommit.SHA) {
		return ""
	}
	return comparison.MergeBaseCommit.SHA
}
