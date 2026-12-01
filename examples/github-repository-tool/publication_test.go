package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type publicationAPI struct {
	mu             sync.Mutex
	base           string
	ref            string
	pr             *githubPR
	prPosts        int
	posts          int
	losePRResponse bool
	failPR         bool
	oldFile        bool
	oldText        string
	baseReads      int
	commits        []map[string]any
	trees          []map[string]any
}

// Exercise real request serialization, response decoding and hard-budget
// accounting without remote effects or the production one-second write pacing.
type publicationBudgetAPI struct{ client *githubClient }

type observedPRClaimStore struct{ publicationStore }

func (store observedPRClaimStore) ClaimPR(ctx context.Context, key, fingerprint string) (bool, error) {
	_, err := store.publicationStore.ClaimPR(ctx, key, fingerprint)
	return false, err
}

func TestPublicationLosingPRClaimKeepsReadOnlyRecovery(t *testing.T) {
	tool, api, request := publicationFixture(t)
	tool.store = observedPRClaimStore{tool.store}
	_, err := tool.publication(invocationContext(context.Background()), request)
	problem := classifyOperationError(err, true)
	if problem.Problem.Code != "PUBLICATION_OUTCOME_UNKNOWN" || problem.Problem.Details["retry_mode"] != "reconcile_only" || problem.Problem.Details["pr_state"] != "attempted_outcome_unconfirmed" || api.prPosts != 0 {
		t.Fatalf("losing monotonic claim advertised another write: %#v", problem)
	}
}

func (a publicationBudgetAPI) Do(ctx context.Context, method, path string, query url.Values, input, out any) (http.Header, error) {
	a.client.lastWrite = time.Time{}
	return a.client.Do(ctx, method, path, query, input, out)
}

func publicationBudgetFixture(t *testing.T, allowance int) (*repositoryTool, *publicationAPI, publicationRequest, *[]string) {
	t.Helper()
	tool, api, request := publicationFixture(t)
	for i := 1; i < 10; i++ {
		file := request.Files[0]
		file.Path = fmt.Sprintf("translations/lesson-%d.md", i)
		request.Files = append(request.Files, file)
	}
	identity := repositoryIdentity{ID: 17, FullName: "owner/course"}
	prs := make([]githubPR, 4)
	for i := range prs {
		prs[i] = githubPR{Number: 100 + i, URL: fmt.Sprintf("https://github.com/owner/course/pull/%d", 100+i), State: "open", Draft: true, Head: prSide{Ref: fmt.Sprintf("other-%d", i), SHA: fmt.Sprintf("%040x", i+1), Repo: &identity}, Base: prSide{Ref: "main", SHA: request.SourceSHA, Repo: &identity}, ChangedFiles: 1}
	}
	calls := []string{}
	client := clientFixture(t, func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		var input any
		if r.Body != nil {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if len(body) > 0 {
				if err := json.Unmarshal(body, &input); err != nil {
					return nil, err
				}
			}
		}
		var result any
		handled := false
		if r.Method == http.MethodGet && r.URL.Path == "/repos/owner/course/pulls" && r.URL.Query().Get("state") == "open" {
			result, handled = prs, true
		}
		for i, pr := range prs {
			endpoint := fmt.Sprintf("/repos/owner/course/pulls/%d", pr.Number)
			if r.Method == http.MethodGet && r.URL.Path == endpoint {
				result, handled = pr, true
			}
			if r.Method == http.MethodGet && r.URL.Path == endpoint+"/files" {
				result, handled = []githubChangedFile{{Filename: fmt.Sprintf("other-%d/README.md", i), Status: "added", SHA: strings.Repeat("d", 40)}}, true
			}
		}
		if !handled {
			_, err := api.Do(r.Context(), r.Method, r.URL.Path, r.URL.Query(), input, &result)
			if err != nil {
				var upstream *githubError
				if errors.As(err, &upstream) && upstream.Status != 0 {
					return fixtureHTTP(upstream.Status, `{}`, nil), nil
				}
				return nil, err
			}
		}
		body, err := json.Marshal(result)
		return fixtureHTTP(200, string(body), nil), err
	})
	tool.config.Limits.GitHubRequests, client.limits.GitHubRequests = allowance, allowance
	tool.github = publicationBudgetAPI{client}
	refreshPublicationView(t, tool, &request)
	calls = calls[:0]
	return tool, api, request, &calls
}

func TestPublicationTenFilesFourPRsUsesBoundedCachedReads(t *testing.T) {
	tool, api, request, calls := publicationBudgetFixture(t, 250)
	ctx := invocationContext(context.Background())
	value, err := tool.publication(ctx, request)
	if err != nil || value.(publicationResult).PR.Number != 7 {
		t.Fatalf("ten-file publication did not complete: %#v %v", value, err)
	}
	if len(*calls) != 38 || ctx.Value(invocationKey{}).(*invocationBudget).calls.Load() != 38 {
		t.Fatalf("expected 38 actual HTTP attempts, got %d: %#v", len(*calls), *calls)
	}
	identityReads, treeReads := 0, 0
	for _, call := range *calls {
		if call == "GET /repos/owner/course" {
			identityReads++
		}
		if strings.Contains(call, "/git/trees/") {
			treeReads++
		}
	}
	if identityReads != 1 || treeReads != 1 || api.baseReads != 2 || api.prPosts != 1 {
		t.Fatalf("immutable reuse changed freshness or effects: identity=%d tree=%d base=%d PRposts=%d", identityReads, treeReads, api.baseReads, api.prPosts)
	}
	before := len(*calls)
	if _, err := tool.publication(invocationContext(context.Background()), request); err != nil || api.prPosts != 1 {
		t.Fatalf("confirmed replay created another PR: %v", err)
	}
	for _, call := range (*calls)[before:] {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatalf("confirmed replay attempted a write: %s", call)
		}
	}
}

func TestPublicationBudgetPreflightStopsBeforeRemoteEffects(t *testing.T) {
	tool, api, request, calls := publicationBudgetFixture(t, 37)
	out, err := tool.publication(invocationContext(context.Background()), request)
	problem := classifyOperationError(err, true)
	if out != nil || problem.Problem.Code != "UPSTREAM_REQUEST_BUDGET" || problem.Problem.Retryable || problem.Problem.Category != "SERVICE_ERROR" {
		t.Fatalf("known-insufficient allowance was not refused as local capacity: %#v %v", out, err)
	}
	if problem.Problem.Details["github_requests"] != "21" || problem.Problem.Details["known_remaining_requests"] != "17" || problem.Problem.Details["branch_state"] != "allocated_not_confirmed" || problem.Problem.Details["commit_state"] != "not_confirmed" {
		t.Fatalf("preflight omitted accurate used/remaining/effect evidence: %#v", problem.Problem.Details)
	}
	for _, call := range *calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatalf("preflight failed after a write: %s", call)
		}
	}
	if api.posts != 0 || api.ref != "" {
		t.Fatal("known-insufficient allowance left remote effects")
	}
	record, err := tool.store.Load(context.Background(), request.PublicationKey)
	if err != nil || record == nil || record.CommitSHA != "" || record.PRAttempted {
		t.Fatalf("preflight wrote false journal effect markers: %#v %v", record, err)
	}
	// This injected-helper check changes accounting in place without recomputing
	// policy. It verifies same-key mechanics only; a real rollout changes the
	// profile version and is covered by the separate cutover regression.
	tool.config.Limits.GitHubRequests = 250
	tool.github.(publicationBudgetAPI).client.limits.GitHubRequests = 250
	if _, err := tool.publication(invocationContext(context.Background()), request); err != nil || api.prPosts != 1 {
		t.Fatalf("same pre-PR key did not complete with sufficient allowance: %v", err)
	}
}

func TestPublicationWriteFailureMergesDiagnosticsWithoutChangingOriginal(t *testing.T) {
	for _, kind := range []string{"local capacity", "GitHub cooldown"} {
		t.Run(kind, func(t *testing.T) {
			tool, api, request := publicationFixture(t)
			baseAPI := tool.github
			sentinel := errors.New("original write failure")
			var original error
			wantField, wantValue := "known_remaining_requests", "1"
			if kind == "local capacity" {
				problem := invocationCapacityError(250, 250, "github_request", 1)
				problem.cause = sentinel
				original = problem
			} else {
				original = &githubError{Status: 429, RateLimited: true, Wait: time.Minute, Write: true, Cause: sentinel}
				wantField, wantValue = "retry_after", "60"
			}
			tool.github = readAPIFunc(func(ctx context.Context, method, path string, query url.Values, input, out any) (http.Header, error) {
				if method == http.MethodPost && strings.HasSuffix(path, "/git/blobs") {
					return nil, original
				}
				return baseAPI.Do(ctx, method, path, query, input, out)
			})
			_, err := tool.publication(invocationContext(context.Background()), request)
			problem := classifyOperationError(err, true)
			if !errors.Is(err, sentinel) || problem.Problem.Retryable || problem.Problem.Details[wantField] != wantValue || problem.Problem.Details["publication_key"] != request.PublicationKey || problem.Problem.Details["failed_stage"] != "create_blob" || api.posts != 0 {
				t.Fatalf("write failure lost original diagnostics or effect identity: %#v %v", problem, err)
			}
			if source, ok := original.(*operationError); ok && (len(source.Problem.Details) != 4 || source.Problem.Details["failed_stage"] != "github_request" || source.Problem.Details["publication_key"] != "") {
				t.Fatalf("error decoration mutated original diagnostic map: %#v", source.Problem.Details)
			}
		})
	}
}

func TestPublicationFailurePreservesErrorAndKnownEffects(t *testing.T) {
	tool, api, request := publicationFixture(t)
	baseAPI := tool.github
	sentinel := errors.New("connection reset during final PR lookup")
	tool.github = readAPIFunc(func(ctx context.Context, method, path string, query url.Values, input, out any) (http.Header, error) {
		if api.ref != "" && method == http.MethodGet && strings.HasSuffix(path, "/pulls") {
			return nil, &githubError{Cause: sentinel}
		}
		return baseAPI.Do(ctx, method, path, query, input, out)
	})
	_, err := tool.publication(invocationContext(context.Background()), request)
	problem := classifyOperationError(err, true)
	if !errors.Is(err, sentinel) || problem.Problem.Retryable || problem.Problem.Details["commit_state"] != "journaled" || problem.Problem.Details["branch_state"] != "confirmed" || problem.Problem.Details["commit_sha"] != api.ref || problem.Problem.Details["failed_stage"] != "find_publication_pr" || problem.Problem.Details["pr_state"] != "not_attempted" || problem.Problem.Details["new_blob_objects_confirmed"] != "1" || problem.Problem.Details["new_tree_sha"] == "" || problem.Data == nil {
		t.Fatalf("post-write failure lost identity/effects: %#v %v", problem, err)
	}
	if api.prPosts != 0 {
		t.Fatal("failed lookup was followed by a PR POST")
	}
}

func (a *publicationAPI) Do(_ context.Context, method, path string, _ url.Values, input, out any) (http.Header, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if method == http.MethodPost {
		a.posts++
	}
	identity := repositoryIdentity{ID: 17, FullName: "owner/course"}
	var result any
	switch {
	case method == http.MethodGet && path == "/repos/owner/course":
		result = identity
	case method == http.MethodGet && strings.HasSuffix(path, "/git/ref/heads/main"):
		a.baseReads++
		result = map[string]any{"ref": "refs/heads/main", "object": map[string]string{"type": "commit", "sha": a.base}}
	case method == http.MethodGet && strings.Contains(path, "/git/ref/heads/"):
		if a.ref == "" {
			return nil, &githubError{Status: 404}
		}
		result = map[string]any{"ref": "refs/heads/" + strings.Split(path, "/git/ref/heads/")[1], "object": map[string]string{"type": "commit", "sha": a.ref}}
	case method == http.MethodGet && strings.Contains(path, "/git/commits/"):
		result = map[string]any{"sha": a.base, "tree": map[string]string{"sha": strings.Repeat("b", 40)}}
	case method == http.MethodGet && strings.Contains(path, "/git/trees/"):
		entries := []gitTreeEntry{}
		if a.oldFile {
			size := len(a.oldText)
			entries = append(entries, gitTreeEntry{Path: "README.md", Mode: "100644", Type: "blob", SHA: strings.Repeat("d", 40), Size: &size})
		}
		result = gitTree{SHA: strings.Repeat("b", 40), Tree: entries}
	case method == http.MethodGet && strings.Contains(path, "/git/blobs/"):
		result = gitBlob{SHA: strings.Repeat("d", 40), Content: base64.StdEncoding.EncodeToString([]byte(a.oldText)), Encoding: "base64", Size: len(a.oldText)}
	case method == http.MethodPost && strings.HasSuffix(path, "/git/blobs"):
		result = map[string]string{"sha": strings.Repeat("c", 40)}
	case method == http.MethodPost && strings.HasSuffix(path, "/git/trees"):
		a.trees = append(a.trees, publicationMap(input))
		result = map[string]string{"sha": strings.Repeat("e", 40)}
	case method == http.MethodPost && strings.HasSuffix(path, "/git/commits"):
		a.commits = append(a.commits, publicationMap(input))
		result = map[string]string{"sha": strings.Repeat("f", 40)}
	case method == http.MethodPost && strings.HasSuffix(path, "/git/refs"):
		body := publicationMap(input)
		if a.ref != "" {
			return nil, &githubError{Status: 422, Write: true}
		}
		a.ref = body["sha"].(string)
		result = map[string]any{"ref": body["ref"], "object": map[string]string{"type": "commit", "sha": a.ref}}
	case method == http.MethodGet && strings.HasSuffix(path, "/pulls"):
		prs := []githubPR{}
		if a.pr != nil {
			prs = append(prs, *a.pr)
		}
		result = prs
	case method == http.MethodGet && strings.HasSuffix(path, "/pulls/7"):
		if a.pr == nil {
			return nil, &githubError{Status: 404}
		}
		result = *a.pr
	case method == http.MethodPost && strings.HasSuffix(path, "/pulls"):
		a.prPosts++
		if a.failPR {
			return nil, &githubError{Status: 503, Write: true}
		}
		body := publicationMap(input)
		a.pr = &githubPR{Number: 7, Title: body["title"].(string), Body: body["body"].(string), URL: "https://github.com/owner/course/pull/7", State: "open", Draft: body["draft"].(bool), Head: prSide{Ref: body["head"].(string), SHA: a.ref, Repo: &identity}, Base: prSide{Ref: body["base"].(string), SHA: a.base, Repo: &identity}}
		if a.losePRResponse {
			return nil, &githubError{Write: true, Cause: fmt.Errorf("connection lost after upstream acceptance")}
		}
		result = *a.pr
	default:
		return nil, fmt.Errorf("unexpected fake API operation: %s %s", method, path)
	}
	if out != nil {
		encoded, _ := json.Marshal(result)
		if err := json.Unmarshal(encoded, out); err != nil {
			return nil, err
		}
	}
	return http.Header{}, nil
}

func publicationMap(input any) map[string]any {
	encoded, _ := json.Marshal(input)
	var result map[string]any
	_ = json.Unmarshal(encoded, &result)
	return result
}

func publicationFixture(t *testing.T) (*repositoryTool, *publicationAPI, publicationRequest) {
	t.Helper()
	store, _ := testPublicationStore(t)
	config := toolConfig{Limits: defaultLimits(), AuthorName: "Course Publisher", AuthorEmail: "publisher@truvaagents.com"}
	p := repositoryProfile{ID: "course", Repository: "owner/course", RepositoryID: 17, Version: "policy-one", BaseBranch: "main", ReadPrefixes: []string{"."}, WritePrefixes: []string{"."}, AllowDraftPR: true, BranchPrefix: "content/"}
	api := &publicationAPI{base: strings.Repeat("a", 40)}
	tool := newRepositoryTool(config, []repositoryProfile{p}, api, store)
	text := "Texto completo\r\n```go\nfmt.Println(\"example\")\n```\n"
	request := publicationRequest{ProfileID: p.ID, ProfileVersion: p.Version, PublicationKey: "one-request", SourceSHA: api.base, Title: "Translate requested content", Body: "Preserve code and explain layout.", CommitMessage: "docs: add requested translation", Files: []proposedFile{{Path: "translations/README.md", ExpectedBlobSHA: json.RawMessage("null"), ContentText: &text}}}
	refreshPublicationView(t, tool, &request)
	return tool, api, request
}

func refreshPublicationView(t *testing.T, tool *repositoryTool, request *publicationRequest) {
	t.Helper()
	value, err := tool.listPullRequests(context.Background(), listPRRequest{ProfileID: request.ProfileID, PageSize: tool.config.Limits.MaxPageSize})
	if err != nil {
		t.Fatal(err)
	}
	request.RepositoryViewID = value.(pullRequestsResult).RepositoryViewID
	if !validRepositoryViewID(request.RepositoryViewID) {
		t.Fatal("fixture could not establish a complete repository view")
	}
}

func TestPublicationOneCommitDraftAndReplayAfterBaseProfileChange(t *testing.T) {
	tool, api, request := publicationFixture(t)
	result, err := tool.publication(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	receipt := result.(publicationResult)
	if receipt.Disposition != "created" || !receipt.PR.Draft || receipt.CommitSHA != strings.Repeat("f", 40) || api.prPosts != 1 {
		t.Fatalf("unexpected publication receipt: %#v", receipt)
	}
	if len(api.commits) != 1 || len(api.trees) != 1 || api.trees[0]["base_tree"] != strings.Repeat("b", 40) {
		t.Fatal("publication did not preserve the base tree with one commit")
	}
	commit := api.commits[0]
	if got := commit["parents"].([]any); len(got) != 1 || got[0] != request.SourceSHA {
		t.Fatalf("unexpected commit parents: %#v", got)
	}
	if commit["author"].(map[string]any)["date"] != commit["committer"].(map[string]any)["date"] {
		t.Fatal("author/committer metadata is not stable")
	}
	baseReads := api.baseReads
	api.base = strings.Repeat("9", 40)
	p := tool.profiles["course"]
	p.Version = "policy-two"
	p.AllowDraftPR = false
	tool.profiles[p.ID] = p
	api.pr.Title = "Human edited the title"
	api.pr.Draft = false
	api.pr.State = "closed"
	api.pr.Merged = true
	result, err = tool.publication(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	replay := result.(publicationResult)
	if replay.Disposition != "existing" || !replay.Replayed || replay.PR.Draft || !replay.PR.Merged || replay.ProfileVersion != "policy-one" || api.prPosts != 1 || api.baseReads != baseReads {
		t.Fatalf("replay changed external effects or required new-base validation: %#v", replay)
	}
}

func TestPublicationConcurrentReplicasMakeAtMostOnePRPost(t *testing.T) {
	tool, api, request := publicationFixture(t)
	var group sync.WaitGroup
	for range 20 {
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := tool.publication(context.Background(), request)
			if err != nil {
				var problem *operationError
				if !errorsAsPublication(err, &problem) || (problem.Problem.Code != "PUBLICATION_OUTCOME_UNKNOWN" && problem.Problem.Code != "PUBLICATION_COORDINATION_PENDING") {
					t.Errorf("unexpected concurrent result: %v", err)
				}
			}
		}()
	}
	group.Wait()
	if api.prPosts != 1 {
		t.Fatalf("PR POST count=%d, expected one", api.prPosts)
	}
	if _, err := tool.publication(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if api.prPosts != 1 {
		t.Fatal("replay submitted another PR")
	}
}

func errorsAsPublication(err error, dst **operationError) bool {
	p, ok := err.(*operationError)
	if ok {
		*dst = p
	}
	return ok
}

func TestPublicationReconcilesLostSuccessfulResponse(t *testing.T) {
	tool, api, request := publicationFixture(t)
	api.losePRResponse = true
	if _, err := tool.publication(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.publication(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if api.prPosts != 1 {
		t.Fatalf("lost response caused %d PR POSTs", api.prPosts)
	}
}

func TestPublicationUnknownAttemptNeverResends(t *testing.T) {
	tool, api, request := publicationFixture(t)
	api.failPR = true
	for range 2 {
		_, err := tool.publication(context.Background(), request)
		problem, ok := err.(*operationError)
		if !ok || problem.Problem.Code != "PUBLICATION_OUTCOME_UNKNOWN" || problem.Problem.Retryable || problem.Problem.Details["retry_mode"] != "reconcile_only" {
			t.Fatalf("uncertain response lacks safe recovery: %#v", err)
		}
	}
	if api.prPosts != 1 {
		t.Fatalf("ambiguous failed response caused %d PR POSTs", api.prPosts)
	}
	record, err := tool.store.Load(context.Background(), request.PublicationKey)
	if err != nil || !record.PRAttempted {
		t.Fatalf("attempt marker lost: %#v %v", record, err)
	}
}

func TestPublicationCrashBeforeSendIsExplicitUnknown(t *testing.T) {
	tool, api, request := publicationFixture(t)
	p := tool.profiles[request.ProfileID]
	fingerprint, err := canonicalPublication(request, p.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	record := &publicationRecord{Key: request.PublicationKey, Fingerprint: fingerprint, ProfileID: p.ID, ProfileVersion: p.Version, Repository: p.Repository, RepositoryID: p.RepositoryID, BaseBranch: p.BaseBranch, BaseSHA: request.SourceSHA, Branch: "content/crash"}
	if _, err = tool.store.Create(context.Background(), record, 10); err != nil {
		t.Fatal(err)
	}
	if err = tool.store.SetCommit(context.Background(), record.Key, fingerprint, strings.Repeat("f", 40)); err != nil {
		t.Fatal(err)
	}
	if _, err = tool.store.ClaimPR(context.Background(), record.Key, fingerprint); err != nil {
		t.Fatal(err)
	}
	// A new review policy must not turn historical uncertain outcomes into
	// fresh writes, or prevent their read-only reconciliation without a proof.
	p.RequireReview = true
	p.Version = "new-review-policy"
	tool.profiles[p.ID] = p
	_, err = tool.publication(context.Background(), request)
	problem, ok := err.(*operationError)
	if !ok || problem.Problem.Code != "PUBLICATION_OUTCOME_UNKNOWN" || api.posts != 0 {
		t.Fatalf("crash gap attempted new writes: %#v, posts %d", err, api.posts)
	}
}

func TestPublicationRejectsChangedIntentAndUnsafePathsBeforeEffects(t *testing.T) {
	t.Run("changed intent", func(t *testing.T) {
		tool, api, request := publicationFixture(t)
		if _, err := tool.publication(context.Background(), request); err != nil {
			t.Fatal(err)
		}
		before := api.posts
		request.Title = "Different intent"
		_, err := tool.publication(context.Background(), request)
		if p, ok := err.(*operationError); !ok || p.Problem.Code != "IDEMPOTENCY_CONFLICT" || api.posts != before {
			t.Fatalf("changed intent accepted: %v", err)
		}
	})
	for _, path := range []string{"../README.md", ".github/workflows/automation.yml", "/absolute.md", ".git/config"} {
		t.Run(path, func(t *testing.T) {
			tool, api, request := publicationFixture(t)
			request.Files[0].Path = path
			if _, err := tool.publication(context.Background(), request); err == nil || api.posts != 0 {
				t.Fatalf("unsafe path accepted: %s", path)
			}
		})
	}
}

func TestPublicationRejectsAllAncestorConflictsBeforeReservation(t *testing.T) {
	for _, paths := range [][]string{
		{"docs", "docs-note.md", "docs/readme.md"},
		{"docs/readme.md", "docs-note.md", "docs"},
		{"docs/guide", "docs/guide-notes.md", "docs/guide/readme.md"},
		{"docs/readme.md", "docs/readme.md"},
	} {
		t.Run(strings.Join(paths, ","), func(t *testing.T) {
			tool, api, request := publicationFixture(t)
			file := request.Files[0]
			request.Files = nil
			for _, path := range paths {
				file.Path = path
				request.Files = append(request.Files, file)
			}
			_, err := tool.publication(context.Background(), request)
			if problem, ok := err.(*operationError); !ok || problem.Problem.Code != "CONFLICTING_PATHS" {
				t.Fatalf("conflicting paths were not rejected: %v", err)
			}
			record, err := tool.store.Load(context.Background(), request.PublicationKey)
			if err != nil || record != nil || api.posts != 0 || api.baseReads != 0 {
				t.Fatalf("path conflict reserved a key or reached publication effects: %#v, %v, posts %d, base reads %d", record, err, api.posts, api.baseReads)
			}
		})
	}
	t.Run("sibling prefix is not an ancestor", func(t *testing.T) {
		tool, _, request := publicationFixture(t)
		file := request.Files[0]
		request.Files = nil
		for _, path := range []string{"docs", "docs-note.md", "docs2/readme.md"} {
			file.Path = path
			request.Files = append(request.Files, file)
		}
		if err := tool.validatePublication(request, tool.profiles[request.ProfileID]); err != nil {
			t.Fatalf("independent sibling paths were rejected: %v", err)
		}
	})
}

func TestPublicationExactBlobPreconditionsAndNoop(t *testing.T) {
	t.Run("new path must be absent", func(t *testing.T) {
		tool, api, request := publicationFixture(t)
		api.oldFile = true
		api.oldText = "original"
		request.Files[0].Path = "README.md"
		_, err := tool.publication(context.Background(), request)
		if p, ok := err.(*operationError); !ok || p.Problem.Code != "FILE_PRECONDITION_FAILED" || api.posts != 0 {
			t.Fatalf("existing path overwritten: %v", err)
		}
	})
	t.Run("omitted expectation", func(t *testing.T) {
		tool, api, request := publicationFixture(t)
		request.Files[0].ExpectedBlobSHA = nil
		if _, err := tool.publication(context.Background(), request); err == nil || api.posts != 0 {
			t.Fatal("omitted expectation accepted")
		}
	})
	t.Run("same blob with new Git mode", func(t *testing.T) {
		tool, api, request := publicationFixture(t)
		file := &request.Files[0]
		file.Path, file.Mode = "README.md", "100755"
		file.ExpectedBlobSHA, _ = json.Marshal(strings.Repeat("d", 40))
		api.oldFile, api.oldText = true, *file.ContentText
		profile := tool.profiles[request.ProfileID]
		profile.FileModePaths = []string{file.Path}
		tool.profiles[request.ProfileID] = profile
		if _, err := tool.publication(context.Background(), request); err != nil {
			t.Fatal(err)
		}
		if len(api.trees) != 1 {
			t.Fatalf("created %d trees", len(api.trees))
		}
		entries, ok := api.trees[0]["tree"].([]any)
		if !ok || len(entries) != 1 {
			t.Fatalf("unexpected Git tree: %#v", api.trees[0])
		}
		entry := entries[0].(map[string]any)
		if entry["path"] != file.Path || entry["mode"] != file.Mode || api.prPosts != 1 {
			t.Fatalf("unexpected published entry %#v, PRs %d", entry, api.prPosts)
		}
	})
	t.Run("all noop", func(t *testing.T) {
		tool, api, request := publicationFixture(t)
		api.oldFile = true
		api.oldText = *request.Files[0].ContentText
		request.Files[0].Path = "README.md"
		request.Files[0].ExpectedBlobSHA, _ = json.Marshal(strings.Repeat("d", 40))
		_, err := tool.publication(context.Background(), request)
		if p, ok := err.(*operationError); !ok || p.Problem.Code != "NO_CHANGES" || api.posts != 0 {
			t.Fatalf("no-op published: %v", err)
		}
	})
	t.Run("stale base", func(t *testing.T) {
		tool, api, request := publicationFixture(t)
		api.base = strings.Repeat("9", 40)
		_, err := tool.publication(context.Background(), request)
		if p, ok := err.(*operationError); !ok || p.Problem.Code != "STALE_BASE" || api.posts != 0 {
			t.Fatalf("stale base published: %v", err)
		}
	})
}

func TestPublicationPreconditionFailureDoesNotPoisonStableKey(t *testing.T) {
	tool, api, request := publicationFixture(t)
	api.base = strings.Repeat("9", 40)
	if _, err := tool.publication(context.Background(), request); err == nil {
		t.Fatal("stale request unexpectedly succeeded")
	}
	record, err := tool.store.Load(context.Background(), request.PublicationKey)
	if err != nil || record != nil || api.posts != 0 {
		t.Fatalf("precondition failure reserved an intent or mutated GitHub: %#v %v", record, err)
	}
	request.SourceSHA = api.base
	if _, err := tool.publication(context.Background(), request); err != nil {
		t.Fatalf("corrected request under untouched stable key was refused: %v", err)
	}
	if api.prPosts != 1 {
		t.Fatalf("corrected request posted %d PRs", api.prPosts)
	}
}
