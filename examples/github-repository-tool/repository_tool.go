package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/truvaagents/truva-g3/core"
)

type repositoryTool struct {
	*core.BaseTool
	config       toolConfig
	profiles     map[string]repositoryProfile
	github       githubAPI
	publicGitHub githubAPI
	botUserID    int64
	store        publicationStore
	reviews      reviewJournal
	comments     commentJournal
	schemas      map[string]map[string]any
	listings     *treeListings
	objects      immutableObjects
	readiness    readinessProbe
}

func newRepositoryTool(config toolConfig, profiles []repositoryProfile, github githubAPI, store publicationStore) *repositoryTool {
	// Callers that build a config by hand get the extension defaults.
	if config.Ext == (extensionLimits{}) {
		config.Ext = defaultExtensionLimits()
	}
	t := &repositoryTool{BaseTool: core.NewTool(serviceName), config: config, profiles: make(map[string]repositoryProfile), github: github, store: store, schemas: make(map[string]map[string]any), listings: &treeListings{}}
	for _, profile := range profiles {
		t.profiles[profile.ID] = profile
	}
	t.registerCapabilities()
	return t
}

type profileView struct {
	FileModePaths []string `json:"file_mode_paths,omitempty"`
	ProfileID     string   `json:"profile_id"`
	Version       string   `json:"profile_version"`
	Repository    string   `json:"repository"`
	RepositoryID  int64    `json:"repository_id"`
	BaseBranch    string   `json:"base_branch"`
	ReadPrefixes  []string `json:"read_prefixes"`
	WritePrefixes []string `json:"write_prefixes"`
	DraftEnabled  bool     `json:"draft_pr_enabled"`
	RequireReview bool     `json:"require_review"`
	ReviewerID    string   `json:"reviewer_id,omitempty"`
	ReviewEnabled bool     `json:"pr_review_enabled"`
	AnonymousRead bool     `json:"anonymous_read,omitempty"`
	Limits        limits   `json:"limits"`
}
type profilesResult struct {
	Profiles []profileView `json:"profiles"`
}
type emptyRequest struct{}

func (t *repositoryTool) listProfiles(_ context.Context, _ emptyRequest) (any, error) {
	result := profilesResult{Profiles: []profileView{}}
	for _, p := range t.profiles {
		view := profileView{ProfileID: p.ID, Version: p.Version, Repository: p.Repository, RepositoryID: p.RepositoryID, BaseBranch: p.BaseBranch, ReadPrefixes: p.ReadPrefixes, WritePrefixes: p.WritePrefixes, FileModePaths: p.FileModePaths, DraftEnabled: p.AllowDraftPR, RequireReview: p.RequireReview, ReviewEnabled: p.AllowPRReview, AnonymousRead: p.AnonymousRead, Limits: t.config.Limits}
		if p.RequireReview {
			view.ReviewerID = t.config.ReviewerID
		}
		result.Profiles = append(result.Profiles, view)
	}
	sort.Slice(result.Profiles, func(i, j int) bool { return result.Profiles[i].ProfileID < result.Profiles[j].ProfileID })
	return result, nil
}

func (t *repositoryTool) githubFor(p repositoryProfile) githubAPI {
	if p.AnonymousRead {
		return t.publicGitHub
	}
	return t.github
}

func (t *repositoryTool) pinProfiles(ctx context.Context) error {
	for id, p := range t.profiles {
		var identity repositoryIdentity
		if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p), nil, nil, &identity); err != nil {
			return err
		}
		if identity.ID <= 0 || !strings.EqualFold(identity.FullName, p.Repository) {
			return localError(409, "REPOSITORY_IDENTITY_CHANGED", "GitHub did not confirm the configured repository identity")
		}
		if err := requirePublicRepository(p, identity); err != nil {
			return err
		}
		p.RepositoryID = identity.ID
		p.setVersion(t.config)
		t.profiles[id] = p
	}
	return nil
}

func (t *repositoryTool) registerCapabilities() {
	registerToolCapability(t, "list_repository_profiles", "Lists configured GitHub repositories with permitted scope, policy versions, review requirements and limits. Use to select a repository profile before reading or publishing. Returns write_prefixes, the paths a draft pull request may change, and pr_review_enabled, true when reviews may be posted.", emptyRequest{}, profilesResult{}, serveCapability(t, "list_repository_profiles", t.listProfiles))
	registerToolCapability(t, "list_repository_files", "Lists one permitted repository directory at a pinned commit, returning entries and pagination coverage. Use to locate source or destination files.", listFilesRequest{}, directoryResult{}, serveCapability(t, "list_repository_files", t.listFiles))
	registerToolCapability(t, "read_repository_file", "Reads a complete regular UTF-8 file at an exact commit, returning preserved text and integrity hashes. Use for source files, dependency manifests and exact-content comparison.", readFileRequest{}, fileResult{}, serveCapability(t, "read_repository_file", t.readFile))
	registerToolCapability(t, "list_open_pull_requests", "Lists open PRs targeting the configured base, including drafts and manual work. Complete first-page results include repository_view_id when a durable journal is configured; partial views do not establish absence.", listPRRequest{}, pullRequestsResult{}, serveCapability(t, "list_open_pull_requests", t.listPullRequests))
	registerToolCapability(t, "get_pull_request_changes", "Reads PR metadata, the merge base its changes are measured from, and paginated changed-file evidence at pinned head/base revisions. Set metadata_only to omit patches when you only need changed paths and status. By default, patch_complete marks a patch that holds every changed line.", changesRequest{}, changesResult{}, serveCapability(t, "get_pull_request_changes", t.getPullRequestChanges))
	registerToolCapability(t, "create_draft_pull_request", "Publishes complete UTF-8 files as one commit and draft PR, with exact-content duplicate protection and configured review requirements. Returns publication details or existing-content conflict evidence.", publicationRequest{}, publicationResult{}, serveCapability(t, "create_draft_pull_request", t.publication))
	registerToolCapability(t, "reconcile_repository_publication", "Reconciles a recorded publication with GitHub, returning observed state or unresolved-outcome evidence. Uses the original publication key and performs no new GitHub writes.", reconciliationRequest{}, reconciliationResult{}, serveCapability(t, "reconcile_repository_publication", t.reconcileRepositoryPublication))
	registerToolCapability(t, "resolve_repository_revision", "Resolves a GitHub branch, tag or immutable commit in a configured repository. Pass the exact owner/repository to check the profile. Choose one of use_default_branch, ref or source_commit_sha. With no selector, resolve the configured base branch.", resolveRevisionRequest{}, revisionResult{}, serveCapability(t, "resolve_repository_revision", t.resolveRevision))
	registerToolCapability(t, "find_repository_files", "Finds files anywhere in a repository tree at a pinned commit, optionally under a directory and matching a file-name pattern. Use to locate dependency manifests, build files or sources by name in one call, without walking directories.", findFilesRequest{}, findFilesResult{}, serveCapability(t, "find_repository_files", t.findFiles))
	registerToolCapability(t, "read_repository_file_range", "Reads a line range of a text file at an exact commit, including files too large for a complete read, and marks the result partial. Use for lockfiles, large sources and the lines around a change under review.", readRangeRequest{}, rangeResult{}, serveCapability(t, "read_repository_file_range", t.readFileRange))
	registerToolCapability(t, "search_repository_text", "Searches repository files for literal text at a pinned commit and returns matching paths and lines with explicit scan coverage. Use to find where a symbol, setting or string is used; narrow with a directory or file-name pattern because the scan is bounded.", searchRequest{}, searchResult{}, serveCapability(t, "search_repository_text", t.searchText))
	registerToolCapability(t, "list_pull_request_comments", "Lists existing reviews, inline review comments and conversation comments on a pull request. Use before reviewing so findings already raised are not repeated.", listCommentsRequest{}, commentsResult{}, serveCapability(t, "list_pull_request_comments", t.listPullRequestComments))
	registerToolCapability(t, "create_pull_request_review", "Posts one grouped pull request review with optional inline comments as COMMENT or REQUEST_CHANGES, never APPROVE, on profiles that enable PR review. Use dry_run to validate head, scope and comment positions without posting; reusing the same review_key reconciles an earlier attempt and returns the review when confirmed.", createReviewRequest{}, createReviewResult{}, serveCapability(t, "create_pull_request_review", t.createPullRequestReview))
	registerToolCapability(t, "get_pull_request_comment_context", "Reads a canonical PR comment and thread, verifies durable outgoing identity, and returns reply eligibility. comment_kind is review_comment or issue_comment; poster_id identifies the logical agent. Pending writes block the thread. Conversation requests must start with /pr-review.", commentContextRequest{}, commentContextResult{}, serveCapability(t, "get_pull_request_comment_context", t.getCommentContext))
	registerToolCapability(t, "reply_to_pull_request_comment", "Posts an exact reply to an eligible canonical PR comment with durable outgoing identity and idempotency. Reuse reply_key and identical content to retrieve a receipt; unknown outcomes never resend. Requires current profile/head and source_fingerprint from get_pull_request_comment_context.", replyCommentRequest{}, replyCommentResult{}, serveCapability(t, "reply_to_pull_request_comment", t.replyToComment))
	registerToolCapability(t, "reconcile_pull_request_comment_reply", "Operator recovery only: records a known outgoing comment ID from original POST receipt or audit evidence for an uncertain reply_key. Never choose an ID by searching bodies or usernames. Reads GitHub and verifies exact pending body and parent; sends no GitHub writes.", reconcileReplyRequest{}, replyCommentResult{}, serveCapability(t, "reconcile_pull_request_comment_reply", t.reconcileCommentReply))
	registerToolCapability(t, "get_repository_publication_inputs", "Retrieves exact retained publication inputs and approval for a known publication key. Use to recover a prior candidate without reconstructing file text; retrieval performs no GitHub writes.", publicationInputsRequest{}, publicationInputsResult{}, serveCapability(t, "get_repository_publication_inputs", t.getPublicationInputs))
}

func registerToolCapability(t *repositoryTool, name, description string, input, output any, handler http.HandlerFunc) {
	inputHints := typeSummary(reflect.TypeOf(input), true)
	for _, fields := range [][]core.FieldHint{inputHints.RequiredFields, inputHints.OptionalFields} {
		for i := range fields {
			fields[i].Description = repositoryInputDescription(name, fields[i].Name)
			if name == "search_repository_text" && fields[i].Name == "max_results" {
				fields[i].Description = fmt.Sprintf("Maximum matches to return, from 1 to %d. If omitted, uses %d.", t.config.Ext.SearchResults, t.config.Ext.SearchResults)
				fields[i].Example = strconv.Itoa(t.config.Ext.SearchResults)
			}
			if name == "create_pull_request_review" && fields[i].Name == "body" {
				fields[i].Example = "Security review by security-review-agent: 2 findings, details in the inline comments."
			}
		}
	}
	outputHints := typeSummary(reflect.TypeOf(output), false)
	capability := core.Capability{Name: name, Description: description, Type: core.CapabilityTool, InputTypes: []string{"json"}, OutputTypes: []string{"json"}, InputSummary: inputHints, OutputSummary: outputHints, Handler: handler}
	t.RegisterCapability(capability)
	schema := schemaForType(reflect.TypeOf(input))
	schema["$schema"] = "http://json-schema.org/draft-07/schema#"
	schema["title"] = name
	schema["description"] = description
	properties := schema["properties"].(map[string]any)
	if field, ok := properties["max_bytes"].(map[string]any); ok {
		field["minimum"] = 1
		field["maximum"] = t.config.Ext.RangeSourceBytes
	}
	if field, ok := properties["max_results"].(map[string]any); ok && name == "search_repository_text" {
		field["minimum"] = 1
		field["maximum"] = t.config.Ext.SearchResults
	}
	if field, ok := properties["page_size"].(map[string]any); ok {
		field["minimum"] = 1
		field["maximum"] = t.config.Limits.MaxPageSize
		if name == "list_pull_request_comments" {
			field["maximum"] = maxCommentPageSize
		}
	}
	if field, ok := properties["page"].(map[string]any); ok {
		field["minimum"] = 1
		field["maximum"] = maxCommentPage
	}
	if name == "create_draft_pull_request" {
		files := properties["files"].(map[string]any)
		files["minItems"] = 1
		files["maxItems"] = t.config.Limits.ChangeFiles
		item := files["items"].(map[string]any)
		fields := item["properties"].(map[string]any)
		fields["mode"] = map[string]any{"type": "string", "enum": []string{"100644", "100755"}, "description": "Optional regular Git mode for an exact file_mode_paths entry. Omission preserves existing mode or creates a non-executable file."}
		fields["expected_blob_sha"] = map[string]any{"type": []string{"string", "null"}, "pattern": "^[0-9a-f]{40}$", "description": "Required: null asserts path absence; a SHA asserts exact existing regular-file blob identity"}
		fields["content_text"] = map[string]any{"type": "string", "description": "Complete UTF-8 text, preserved exactly; byte limits are enforced at runtime"}
		fields["source_path"].(map[string]any)["description"] = "Pinned source path used by independent review; required for reviewed candidates and must be within read scope"
		properties["review_goal"].(map[string]any)["description"] = "Exact requested transformation and review criteria; required by review-enabled profiles and bound into the approval"
		approval := properties["review_approval"].(map[string]any)
		approval["description"] = "Signed approval returned by the trusted independent reviewer for this exact candidate; required by review-enabled profiles before fresh publication"
		properties["repository_view_id"].(map[string]any)["description"] = "Exact token returned only by a complete first-page list_open_pull_requests result; required for fresh writes, renewable without changing the immutable publication intent"
	}
	t.schemas["/api/capabilities/"+name+"/schema"] = schema
}

// Parameter descriptions reach the built-in planner; nested schemas and example
// values alone do not. Keep calling requirements here, separate from routing prose.
func repositoryInputDescription(capability, field string) string {
	if field == "max_bytes" {
		return "Optional complete-file read ceiling in decoded bytes, bounded by the operator's range_source_bytes limit. Omit to use the normal file limit; does not change publication limits."
	}
	switch field {
	case "poster_id":
		return "Stable logical agent identity; separate from the GitHub login or numeric user ID. Reuse on retries."
	case "identify_poster":
		return "Optional logical reviewer identity to verify against the durable publication journal. Other discussion remains available as context."
	case "comment_id":
		return "Positive canonical GitHub comment ID on this PR."
	case "comment_kind":
		return "review_comment (inline review thread) or issue_comment (PR conversation)."
	case "source_fingerprint":
		return "Exact source_fingerprint from a complete eligible get_pull_request_comment_context snapshot; rejects changed discussion."
	case "reply_key":
		return "Stable key for this exact reply. Keep identical payload on retry; never change keys to bypass unknown outcomes."
	case "confirmed_comment_id":
		return "Operator-provided outgoing ID from original POST receipt or audit evidence, never inferred from body or author."
	case "profile_id":
		return "From list_repository_profiles."
	case "repository":
		return "Exact requested GitHub owner/repository. Must match profile_id."
	case "use_default_branch":
		return "Discover GitHub's current default branch. Omit ref and source_commit_sha when true."
	case "bundle_id":
		return "Optional immutable bundle_id returned by this capability; omit for the latest retained version of the same publication intent."
	case "profile_version":
		return "Current profile_version from profiles or reads."
	case "path":
		if capability == "list_repository_files" {
			return "Directory in read scope; default . (root)."
		}
		return "Repository-relative file in read scope."
	case "source_commit_sha":
		if capability == "resolve_repository_revision" {
			return "Full lowercase commit SHA to verify in this repository. Omit ref and use_default_branch."
		}
		if capability == "list_repository_files" {
			return "Full commit SHA; omit to pin base, then reuse the returned SHA."
		}
		if capability == "create_draft_pull_request" {
			return "Full source SHA; fresh writes require current base head."
		}
		return "Full immutable Git commit SHA."
	case "page_size":
		if capability == "list_open_pull_requests" {
			return "Up to limits.max_page_size; default limits.page_size. A complete first page is needed for repository_view_id."
		}
		if capability == "list_pull_request_comments" {
			return "Entries per list, 1 to 100 (GitHub's limit for these lists); default limits.page_size, capped at 100."
		}
		return "Up to limits.max_page_size; default limits.page_size."
	case "cursor":
		return "Returned next_cursor; keep selectors unchanged."
	case "metadata_only":
		return "Set true to omit patch text and patch coverage. Changed paths, rename metadata, pinned revisions and pagination are still returned. Default false."
	case "expected_blob_sha":
		return "Expected file blob SHA; mismatch rejects the read."
	case "pull_request_number":
		return "Positive PR number."
	case "publication_key":
		if capability == "get_repository_publication_inputs" {
			return "Original publication_key whose exact candidate and approval were retained; retrieval does not approve or publish them."
		}
		if capability == "reconcile_repository_publication" {
			return "Original publication_key from pending/uncertain result; observes without resending PR requests."
		}
		return "Reuse key and immutable candidate on retries; use reconcile_repository_publication for uncertain outcomes."
	case "ref":
		return "Branch or tag name. With no other selector, omitting ref uses the profile's base branch."
	case "path_prefix":
		return "Directory in read scope to limit the listing or search; default . (root)."
	case "name_pattern":
		return "Shell-style pattern for the file name only, such as go.mod or *.go; no slash."
	case "start_line":
		return "First line to return, 1-based; default 1."
	case "max_lines":
		return "Lines to return; default and ceiling come from tool configuration. Continue with start_line = end_line + 1 while has_more is true."
	case "query":
		return "Literal text to find on one line; not a regular expression."
	case "case_sensitive":
		return "Match case exactly; default false."
	case "max_results":
		return "Maximum matches to return, up to the configured ceiling."
	case "after_path":
		return "Resume a bounded search at this path; pass the returned next_after_path, together with next_after_line when one was returned."
	case "after_line":
		return "Resume inside after_path after this line; pass the returned next_after_line. Omit to resume after the whole file."
	case "page":
		return "1-based page of each comment list, at most 1000; default 1."
	case "head_commit_sha":
		return "Full head commit SHA the review was written against, from get_pull_request_changes; must be the PR's current head."
	case "event":
		return "COMMENT or REQUEST_CHANGES. APPROVE is rejected."
	case "review_key":
		return "Stable key for this exact review. Reuse the original key and identical content to reconcile an unconfirmed attempt. Choose a new key only for a separately intended review."
	case "comments":
		return "Inline comments: path, line, optional start_line and side (RIGHT new side, default; LEFT old side), body. Optional allow_source_reply permits source excerpts in replies to this exact comment. Lines must lie inside the PR diff."
	case "dry_run":
		return "true validates everything and returns without posting; default false."
	case "title":
		return "Human-readable draft PR title."
	case "body":
		if capability == "create_pull_request_review" {
			return "Review summary shown at the top of the review; name the reviewing agent."
		}
		return "Draft PR description of the requested changes."
	case "commit_message":
		return "Human-readable commit message."
	case "files":
		return "File objects: path, complete UTF-8 content_text, expected_blob_sha (null=new path, SHA=existing blob); pinned source_path required for reviewed candidates. Optional mode requires an exact file_mode_paths entry. Adds/updates only."
	case "repository_view_id":
		return "Current token from complete first-page list_open_pull_requests; required for fresh writes. Refresh changed/incomplete views."
	case "review_goal":
		return "Exact transformation/review criteria, bound into approval; required for fresh writes when require_review=true."
	case "review_approval":
		return "Reviewer's returned signed approval for exact candidate (files and PR metadata); pass unchanged. Required for fresh writes when require_review=true."
	default:
		return strings.ReplaceAll(field, "_", " ")
	}
}

func jsonType(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeFor[json.RawMessage]() {
		return "string or null"
	}
	switch t.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int64, reflect.Int32:
		return "integer"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Struct, reflect.Map:
		return "object"
	default:
		return "string"
	}
}

func typeSummary(t reflect.Type, input bool) *core.SchemaSummary {
	summary := &core.SchemaSummary{}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.Anonymous {
			embedded := typeSummary(field.Type, input)
			summary.RequiredFields = append(summary.RequiredFields, embedded.RequiredFields...)
			summary.OptionalFields = append(summary.OptionalFields, embedded.OptionalFields...)
			continue
		}
		tag := strings.Split(field.Tag.Get("json"), ",")
		if tag[0] == "" || tag[0] == "-" {
			continue
		}
		hint := core.FieldHint{Name: tag[0], Type: jsonType(field.Type), Description: strings.ReplaceAll(tag[0], "_", " ")}
		if input {
			hint.Example = fieldExample(tag[0])
			if hint.Type == "string or null" {
				hint.Type = "string"
			}
		}
		if len(tag) > 1 && tag[1] == "omitempty" {
			summary.OptionalFields = append(summary.OptionalFields, hint)
		} else {
			summary.RequiredFields = append(summary.RequiredFields, hint)
		}
	}
	return summary
}

func fieldExample(name string) string {
	switch name {
	case "poster_id":
		return "Stable logical agent identity; separate from the GitHub login or numeric user ID. Reuse on retries."
	case "comment_id":
		return "Positive canonical GitHub comment ID on this PR."
	case "comment_kind":
		return "review_comment (inline review thread) or issue_comment (PR conversation)."
	case "source_fingerprint":
		return "Exact source_fingerprint from a complete eligible get_pull_request_comment_context snapshot; rejects changed discussion."
	case "reply_key":
		return "Stable key for this exact reply. Keep identical payload on retry; never change keys to bypass unknown outcomes."
	case "confirmed_comment_id":
		return "Operator-provided outgoing ID from original POST receipt or audit evidence, never inferred from body or author."
	case "profile_id":
		return "networking-course"
	case "path":
		return "README.md"
	case "page_size":
		return "100"
	case "ref":
		return "main"
	case "path_prefix":
		return "."
	case "name_pattern":
		return "go.mod"
	case "start_line", "page":
		return "1"
	case "after_line":
		return "120"
	case "max_lines":
		return "200"
	case "query":
		return "http.ListenAndServe"
	case "case_sensitive", "dry_run":
		return "false"
	case "max_results":
		return "20"
	case "after_path":
		return "internal/server/http.go"
	case "head_commit_sha":
		return strings.Repeat("a", 40)
	case "event":
		return "COMMENT"
	case "review_key":
		return "security-review-pr-12-head-aaaaaaa"
	case "comments":
		return `[{"path":"service.go","line":42,"side":"RIGHT","body":"Explain the concern and the suggested change."}]`
	case "pull_request_number":
		return "1"
	case "source_commit_sha", "expected_blob_sha":
		return strings.Repeat("a", 40)
	case "profile_version":
		return strings.Repeat("b", 64)
	case "publication_key":
		return "caller-stable-translation-request-001"
	case "title":
		return "Add requested translation"
	case "body":
		return "Translate the requested source while preserving technical examples."
	case "commit_message":
		return "docs: add requested translation"
	case "files":
		return `[{"path":"translations/requested-language/README.md","source_path":"README.md","expected_blob_sha":null,"content_text":"Complete translated text"}]`
	case "review_goal":
		return "Translate the requested source completely while preserving technical meaning, examples and deliberate link behavior"
	case "review_approval":
		return `{"version":"repository-content-review/v1","reviewer_id":"github-translation-review-agent","reviewer_request_id":"review-request-001","candidate_sha256":"<hash returned by reviewer>","decision":"approved","issued_at":"<review timestamp>","signature":"<signature returned by reviewer>"}`
	default:
		return ""
	}
}

func schemaForType(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	kind := jsonType(t)
	if t == reflect.TypeFor[json.RawMessage]() {
		return map[string]any{"type": []string{"string", "null"}}
	}
	result := map[string]any{"type": kind}
	if t.Kind() == reflect.Slice {
		result["items"] = schemaForType(t.Elem())
	}
	if t.Kind() == reflect.Struct {
		properties := map[string]any{}
		required := []string{}
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.Anonymous {
				embedded := schemaForType(field.Type)
				for name, schema := range embedded["properties"].(map[string]any) {
					properties[name] = schema
				}
				if names, ok := embedded["required"].([]string); ok {
					required = append(required, names...)
				}
				continue
			}
			tag := strings.Split(field.Tag.Get("json"), ",")
			if tag[0] == "" || tag[0] == "-" {
				continue
			}
			properties[tag[0]] = schemaForType(field.Type)
			if len(tag) == 1 {
				required = append(required, tag[0])
			}
		}
		result["properties"] = properties
		result["additionalProperties"] = false
		if len(required) > 0 {
			result["required"] = required
		}
	}
	return result
}

// Operational endpoints and richer schemas are served outside the agent's
// capability catalog. BaseTool owns registration and dispatch of capabilities.
func (t *repositoryTool) metadataMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/ready" {
			t.readiness.ServeHTTP(w, r)
			return
		}
		if schema, ok := t.schemas[r.URL.Path]; ok {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(schema); err != nil {
				t.logWarn(r.Context(), "Schema response could not be encoded", map[string]any{"operation": "schema", "error": err.Error()})
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}
