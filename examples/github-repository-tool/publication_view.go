package main

import (
	"context"
	"crypto/sha1" // #nosec G505 -- Git blob wire identifiers require SHA-1, not used for security.
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

func validRepositoryViewID(value string) bool {
	hexID, present := strings.CutPrefix(value, "repository-view_")
	if !present || len(hexID) != 64 || hexID != strings.ToLower(hexID) {
		return false
	}
	_, err := hex.DecodeString(hexID)
	return err == nil
}

// repositoryViewID identifies an observed, complete PR list, not semantic issue
// equivalence or a lock on GitHub. A journal generation also invalidates a view
// when another tool replica completed publication, even if a PR was then closed.
func repositoryViewID(p repositoryProfile, generation string, prs []pullRequestView) (string, error) {
	if generation == "" {
		return "", journalFailure(nil)
	}
	ordered := append([]pullRequestView(nil), prs...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Number < ordered[j].Number })
	for i, pr := range ordered {
		if pr.Number <= 0 || (i > 0 && ordered[i-1].Number == pr.Number) {
			return "", localError(409, "PR_LIST_CHANGED", "PR identities were repeated or invalid; begin a fresh inspection")
		}
	}
	payload, err := json.Marshal(struct {
		RepositoryID   int64             `json:"repository_id"`
		Repository     string            `json:"repository"`
		BaseBranch     string            `json:"base_branch"`
		ProfileVersion string            `json:"profile_version"`
		Generation     string            `json:"generation"`
		PRs            []pullRequestView `json:"pull_requests"`
	}{p.RepositoryID, strings.ToLower(p.Repository), p.BaseBranch, p.Version, generation, ordered})
	if err != nil {
		return "", err
	}
	return "repository-view_" + hashBytes(payload), nil
}

// collectOpenPRView reuses the ordinary paged read contract and its existing
// request/time budgets. Publication deliberately requires coverage within the
// operator's MaxPageSize bound; it never turns a partial list into absence.
func (t *repositoryTool) collectOpenPRView(ctx context.Context, p repositoryProfile) (pullRequestsResult, error) {
	value, err := t.listPullRequests(ctx, listPRRequest{ProfileID: p.ID, PageSize: t.config.Limits.MaxPageSize})
	if err != nil {
		return pullRequestsResult{}, err
	}
	view := value.(pullRequestsResult)
	if !view.Complete || view.HasMore || view.RepositoryViewID == "" {
		return view, localError(409, "REPOSITORY_VIEW_INCOMPLETE", "Publication requires a complete first-page PR inspection within MAX_LIST_PAGE_SIZE; inspect existing work or adjust the operator coverage limit")
	}
	return view, nil
}

// checkPublicationView is called while the repository/base publication scope is
// held, before any new GitHub writes. Distinct implementations still require
// agent judgment: this guard recognizes exact target bytes and regular modes.
func (t *repositoryTool) checkPublicationView(ctx context.Context, p repositoryProfile, request publicationRequest, record *publicationRecord) (returnedErr error) {
	defer func() {
		if returnedErr == nil {
			return
		}
		problem := classifyOperationError(returnedErr, true)
		// Arbitrary malformed request text does not enter the span. Valid tokens
		// are fixed-size derived identities, never metric label values.
		viewID := ""
		if validRepositoryViewID(request.RepositoryViewID) {
			viewID = request.RepositoryViewID
		}
		telemetry.AddSpanEvent(ctx, "repository_view.rejected",
			attribute.String("request_id", telemetry.GetBaggage(ctx)["request_id"]),
			attribute.String("repository_view_id", viewID),
			attribute.String("error_code", problem.Problem.Code),
		)
	}()
	if !validRepositoryViewID(request.RepositoryViewID) {
		return localError(409, "REPOSITORY_VIEW_REQUIRED", "Use repository_view_id from a complete first-page list_open_pull_requests result before new publication")
	}
	view, err := t.collectOpenPRView(ctx, p)
	if err != nil {
		return err
	}
	if view.RepositoryViewID != request.RepositoryViewID {
		return localError(409, "REPOSITORY_VIEW_CHANGED", "The assessed PR view changed; inspect the complete current PR list and changes before reconsidering publication")
	}
	telemetry.AddSpanEvent(ctx, "repository_view.validated",
		attribute.String("request_id", telemetry.GetBaggage(ctx)["request_id"]),
		attribute.String("repository_view_id", view.RepositoryViewID),
		attribute.Int("pull_request_count", len(view.PRs)),
	)
	if len(request.Files) == 0 {
		return localError(400, "INVALID_REQUEST", "At least one candidate file is required for exact duplicate checking")
	}
	for _, pr := range view.PRs {
		if record != nil && record.CommitSHA != "" && pr.HeadRepositoryID == record.RepositoryID && strings.EqualFold(pr.HeadRepository, record.Repository) && pr.HeadBranch == record.Branch && pr.HeadSHA == record.CommitSHA {
			continue // Exact original branch+commit only; never a title/key guess.
		}
		if pr.BaseSHA != request.SourceSHA {
			continue // The deterministic comparison is only for the same pinned base.
		}
		if !shaPattern.MatchString(pr.HeadSHA) {
			return localError(409, "PR_CHANGES_INCOMPLETE", "An open PR has no verifiable head commit; exact duplicate coverage is unavailable")
		}
		value, err := t.pullRequestChanges(ctx, changesRequest{ProfileID: p.ID, PRNumber: pr.Number, PageSize: t.config.Limits.MaxPageSize})
		if err != nil {
			return err
		}
		changes := value.(changesResult)
		if !changes.Complete || changes.HasMore || changes.ScopeFiltered {
			return localError(409, "PR_CHANGES_INCOMPLETE", "Publication requires complete permitted changed-file evidence for each same-base open PR within MAX_LIST_PAGE_SIZE")
		}
		if !sameObservedPR(pr, changes.PR) {
			return localError(409, "REPOSITORY_VIEW_CHANGED", "An open PR changed after inspection; inspect its current state again")
		}
		matches, err := t.matchesCandidateFiles(ctx, p, request, changes)
		if err != nil {
			return err
		}
		// The changes reader pins head/base across its request. Refresh state too:
		// a closed PR is not an existing open remediation.
		after, err := t.getPR(ctx, p, pr.Number)
		if err != nil {
			return err
		}
		if !sameObservedPR(pr, viewPR(after)) {
			return localError(409, "REPOSITORY_VIEW_CHANGED", "An open PR changed during candidate comparison; inspect current work again")
		}
		if matches {
			telemetry.AddSpanEvent(ctx, "repository_content.duplicate_detected",
				attribute.String("request_id", telemetry.GetBaggage(ctx)["request_id"]),
				attribute.String("repository_view_id", view.RepositoryViewID),
				attribute.Int("pull_request_number", pr.Number),
				attribute.Int("candidate_file_count", len(request.Files)),
			)
			problem := localError(409, "EXISTING_REPOSITORY_CONTENT", "An open PR already contains every proposed target file with identical bytes and mode on this base; inspect and report the existing work")
			problem.Problem.Details = map[string]string{"pull_request_number": strconv.Itoa(pr.Number), "pull_request_url": pr.URL, "head_commit_sha": pr.HeadSHA, "base_commit_sha": pr.BaseSHA, "comparison": "exact_candidate_files"}
			problem.Data = map[string]any{"pull_request": pr, "comparison": "exact_candidate_files"}
			return problem
		}
	}
	return nil
}

func sameObservedPR(a, b pullRequestView) bool {
	return a == b
}

func gitContentBlobSHA(text string) string {
	hash := sha1.New() // #nosec G401 -- interoperability with Git's blob object identity.
	_, _ = fmt.Fprintf(hash, "blob %d\x00", len(text))
	_, _ = hash.Write([]byte(text))
	return hex.EncodeToString(hash.Sum(nil))
}

func (t *repositoryTool) matchesCandidateFiles(ctx context.Context, p repositoryProfile, request publicationRequest, changes changesResult) (bool, error) {
	files := make(map[string]changedFileView, len(changes.Files))
	for _, file := range changes.Files {
		if _, found := files[file.Path]; found {
			return false, localError(409, "PR_CHANGES_INCOMPLETE", "Changed-file listing repeated a path")
		}
		files[file.Path] = file
	}
	for _, file := range request.Files {
		if file.ContentText == nil {
			return false, localError(400, "INVALID_REQUEST", "Candidate content_text must be present for exact comparison")
		}
		observed, found := files[file.Path]
		if !found {
			return false, nil
		}
		if observed.Status != "added" && observed.Status != "modified" {
			return false, localError(409, "PR_CHANGES_UNSUPPORTED", "A candidate target has a renamed, removed or unsupported PR status; inspect existing changes before publication")
		}
		if !shaPattern.MatchString(observed.BlobSHA) {
			return false, localError(409, "PR_CHANGES_INCOMPLETE", "A candidate target has no verifiable Git blob identity")
		}
		if observed.BlobSHA != gitContentBlobSHA(*file.ContentText) {
			return false, nil
		}
	}
	// Blob IDs do not encode mode. Confirm regular-file modes at the immutable
	// PR head and candidate base only after every proposed byte identity matches.
	trees := publicationTrees{tool: t, profile: p, roots: map[string]string{}, trees: map[string]gitTree{}}
	for _, file := range request.Files {
		expected, err := expectedSHA(file.ExpectedBlobSHA)
		if err != nil {
			return false, err
		}
		mode := "100644"
		if expected != nil {
			base, err := trees.entry(ctx, request.SourceSHA, file.Path)
			if err != nil {
				return false, err
			}
			if base == nil || base.Type != "blob" || (base.Mode != "100644" && base.Mode != "100755") || base.SHA != *expected {
				return false, localError(409, "FILE_PRECONDITION_FAILED", "Candidate base file does not match its regular-file expectation")
			}
			mode = base.Mode
		}
		if file.Mode != "" {
			mode = file.Mode
		}
		head, err := trees.entry(ctx, changes.PR.HeadSHA, file.Path)
		if err != nil {
			return false, err
		}
		if head == nil || head.Type != "blob" || (head.Mode != "100644" && head.Mode != "100755") {
			return false, localError(409, "PR_CHANGES_UNSUPPORTED", "An identically hashed target is not a regular file at the PR head")
		}
		if head.SHA != files[file.Path].BlobSHA {
			return false, localError(409, "PR_CHANGES_INCOMPLETE", "Changed-file blob does not match the pinned PR tree")
		}
		if head.Mode != mode {
			return false, nil
		}
	}
	return true, nil
}

// Per-comparison immutable tree caching avoids one repeated GitHub request per
// sibling file. Existing API request/response/time limits still govern reads.
type publicationTrees struct {
	tool    *repositoryTool
	profile repositoryProfile
	roots   map[string]string
	trees   map[string]gitTree
}

func (v *publicationTrees) entry(ctx context.Context, commit, path string) (*gitTreeEntry, error) {
	root, found := v.roots[commit]
	if !found {
		var err error
		root, err = v.tool.rootTree(ctx, v.profile, commit)
		if err != nil {
			return nil, err
		}
		v.roots[commit] = root
	}
	parts := strings.Split(path, "/")
	for i, part := range parts {
		tree, found := v.trees[root]
		if !found {
			var err error
			tree, err = v.tool.tree(ctx, v.profile, root)
			if err != nil {
				return nil, err
			}
			v.trees[root] = tree
		}
		var selected *gitTreeEntry
		for _, item := range tree.Tree {
			if item.Path == part {
				copy := item
				selected = &copy
				break
			}
		}
		if selected == nil || i == len(parts)-1 {
			return selected, nil
		}
		if selected.Type != "tree" || selected.Mode != "040000" {
			return nil, localError(409, "PR_CHANGES_UNSUPPORTED", "A target ancestor is not a regular Git directory")
		}
		root = selected.SHA
	}
	return nil, nil
}
