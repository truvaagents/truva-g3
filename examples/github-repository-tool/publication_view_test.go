package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Only Scope is used by the read-only view boundary. Other methods intentionally
// remain nil so an accidental journal mutation fails the test immediately.
type publicationViewStore struct {
	publicationStore
	reads   int
	change  bool
	failing bool
}

func (s *publicationViewStore) Scope(context.Context, repositoryProfile) (publicationScope, error) {
	s.reads++
	if s.failing {
		return publicationScope{}, fmt.Errorf("journal unavailable")
	}
	generation := strings.Repeat("a", 64)
	if s.change && s.reads > 1 {
		generation = strings.Repeat("b", 64)
	}
	return publicationScope{Generation: generation}, nil
}

type publicationViewAPI struct {
	prs          []githubPR
	files        []githubChangedFile
	headMode     string
	headBlob     string
	baseMode     string
	gets         int
	changeOnRead int
	closeOnRead  int
	moreFiles    bool
	calls        []string
}

func (a *publicationViewAPI) Do(_ context.Context, method, path string, _ url.Values, input, out any) (http.Header, error) {
	a.calls = append(a.calls, method+" "+path)
	if method != http.MethodGet || input != nil {
		return nil, fmt.Errorf("duplicate guard attempted a write")
	}
	var value any
	headers := http.Header{}
	switch path {
	case "/repos/owner/course":
		value = repositoryIdentity{ID: 123, FullName: "owner/course"}
	case "/repos/owner/course/pulls":
		value = a.prs
	case "/repos/owner/course/pulls/7":
		a.gets++
		pr := a.prs[0]
		if a.changeOnRead > 0 && a.gets >= a.changeOnRead {
			pr.Head.SHA = strings.Repeat("9", 40)
		}
		if a.closeOnRead > 0 && a.gets >= a.closeOnRead {
			pr.State = "closed"
		}
		value = pr
	case "/repos/owner/course/pulls/7/files":
		value = a.files
		if a.moreFiles {
			headers.Set("Link", `<https://api.github.com/repos/owner/course/pulls/7/files?page=2>; rel="next"`)
		}
	case "/repos/owner/course/git/commits/" + strings.Repeat("c", 40):
		value = map[string]any{"sha": strings.Repeat("c", 40), "tree": map[string]string{"sha": strings.Repeat("d", 40)}}
	case "/repos/owner/course/git/trees/" + strings.Repeat("d", 40):
		value = gitTree{SHA: strings.Repeat("d", 40), Tree: []gitTreeEntry{{Path: "es.md", Mode: a.headMode, Type: "blob", SHA: a.headBlob}}}
	case "/repos/owner/course/git/ref/heads/main":
		value = map[string]any{"ref": "refs/heads/main", "object": map[string]string{"type": "commit", "sha": readCommit}}
	case "/repos/owner/course/git/commits/" + readCommit:
		value = map[string]any{"sha": readCommit, "tree": map[string]string{"sha": strings.Repeat("e", 40)}}
	case "/repos/owner/course/git/trees/" + strings.Repeat("e", 40):
		entries := []gitTreeEntry{}
		if a.baseMode != "" {
			entries = append(entries, gitTreeEntry{Path: "es.md", Mode: a.baseMode, Type: "blob", SHA: strings.Repeat("f", 40)})
		}
		value = gitTree{SHA: strings.Repeat("e", 40), Tree: entries}
	default:
		return nil, fmt.Errorf("unexpected view read %s", path)
	}
	return headers, readJSON(out, value)
}

func publicationViewFixture(t *testing.T) (*repositoryTool, *publicationViewAPI, publicationRequest) {
	t.Helper()
	text := "# Español 📘\r\ne\u0301 y é\n"
	pr := readPRFixture()
	pr.ChangedFiles = 2
	api := &publicationViewAPI{prs: []githubPR{pr}, files: []githubChangedFile{{Filename: "es.md", Status: "added", SHA: gitContentBlobSHA(text)}, {Filename: "unrelated.md", Status: "modified", SHA: readBlob}}, headMode: "100644", headBlob: gitContentBlobSHA(text)}
	tool := readTool(api)
	tool.store = &publicationViewStore{}
	value, err := tool.listPullRequests(context.Background(), listPRRequest{ProfileID: "course"})
	if err != nil {
		t.Fatal(err)
	}
	request := publicationRequest{ProfileID: "course", SourceSHA: readCommit, RepositoryViewID: value.(pullRequestsResult).RepositoryViewID, Files: []proposedFile{{Path: "es.md", ContentText: &text, ExpectedBlobSHA: json.RawMessage("null")}}}
	return tool, api, request
}

func TestPublicationViewExactCandidateReturnsExistingPRWithoutWrites(t *testing.T) {
	tool, api, request := publicationViewFixture(t)
	err := tool.checkPublicationView(context.Background(), tool.profiles["course"], request, nil)
	if readProblemCode(err) != "EXISTING_REPOSITORY_CONTENT" {
		t.Fatalf("identical bytes did not return existing work: %v", err)
	}
	problem := classifyOperationError(err, true)
	if problem.Problem.Retryable || problem.Problem.Details["pull_request_number"] != "7" || problem.Data == nil {
		t.Fatalf("existing PR feedback lost evidence: %#v", problem)
	}
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatalf("duplicate comparison wrote to GitHub: %s", call)
		}
	}
}

func TestPublicationExactDuplicateAndStaleViewRefuseAllGitHubWrites(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale=%t", stale), func(t *testing.T) {
			tool, api, request := publicationViewFixture(t)
			store, _ := testPublicationStore(t)
			tool.store = store
			tool.config.AuthorName, tool.config.AuthorEmail = "Course Publisher", "publisher@truvaagents.com"
			p := tool.profiles["course"]
			p.AllowDraftPR, p.WritePrefixes, p.BranchPrefix = true, []string{"."}, "content/"
			tool.profiles[p.ID] = p
			value, err := tool.listPullRequests(context.Background(), listPRRequest{ProfileID: p.ID})
			if err != nil {
				t.Fatal(err)
			}
			request.RepositoryViewID = value.(pullRequestsResult).RepositoryViewID
			request.ProfileVersion, request.PublicationKey = p.Version, "distinct-translation-request"
			request.Title, request.Body, request.CommitMessage = "Translate course", "Complete translated file", "docs: translate course"
			want := "EXISTING_REPOSITORY_CONTENT"
			if stale {
				api.prs[0].Title = "Updated after inspection"
				want = "REPOSITORY_VIEW_CHANGED"
			}
			out, err := tool.publication(context.Background(), request)
			if out != nil || readProblemCode(err) != want {
				t.Fatalf("expected %s, got %#v %v", want, out, err)
			}
			for _, call := range api.calls {
				if !strings.HasPrefix(call, "GET ") {
					t.Fatalf("refused publication mutated GitHub: %s", call)
				}
			}
			scope, err := store.Scope(context.Background(), p)
			if err != nil || scope.Pending != nil {
				t.Fatalf("read-only refusal retained a pending publication: %#v %v", scope, err)
			}
			record, err := store.Load(context.Background(), request.PublicationKey)
			if err != nil || record == nil || record.PRAttempted || record.PRNumber != 0 {
				t.Fatalf("refusal recorded a false publication attempt: %#v %v", record, err)
			}
		})
	}
}

func TestPublicationNineDistinctConcurrentKeysCreateOneDraftPR(t *testing.T) {
	tool, api, original := publicationFixture(t)
	var group sync.WaitGroup
	var successes atomic.Int32
	for index := range 9 {
		group.Add(1)
		go func() {
			defer group.Done()
			request := original
			request.PublicationKey = fmt.Sprintf("concurrent-translation-%d", index)
			out, err := tool.publication(context.Background(), request)
			if err == nil {
				if out == nil {
					t.Error("success without publication receipt")
				}
				successes.Add(1)
				return
			}
			code := readProblemCode(err)
			if code != "PUBLICATION_COORDINATION_PENDING" && code != "REPOSITORY_VIEW_CHANGED" {
				t.Errorf("unexpected concurrent refusal: %s %v", code, err)
			}
		}()
	}
	group.Wait()
	if successes.Load() != 1 || api.prPosts != 1 {
		t.Fatalf("distinct keys created duplicate effects: receipts=%d PR posts=%d", successes.Load(), api.prPosts)
	}
}

func TestPublicationDuplicateModeUsesPinnedExistingTargetMode(t *testing.T) {
	tool, api, request := publicationViewFixture(t)
	api.baseMode, api.headMode = "100755", "100755"
	request.Files[0].ExpectedBlobSHA = json.RawMessage(`"` + strings.Repeat("f", 40) + `"`)
	if err := tool.checkPublicationView(context.Background(), tool.profiles["course"], request, nil); readProblemCode(err) != "EXISTING_REPOSITORY_CONTENT" {
		t.Fatalf("matching executable mode was not recognized: %v", err)
	}
	api.headMode = "100644"
	if err := tool.checkPublicationView(context.Background(), tool.profiles["course"], request, nil); err != nil {
		t.Fatalf("different executable mode falsely counted as identical: %v", err)
	}
}

func TestExplicitPublicationModeScopeAndDuplicate(t *testing.T) {
	tool, _, request := publicationFixture(t)
	profile := tool.profiles[request.ProfileID]
	file := &request.Files[0]
	file.Mode = "100755"
	if err := tool.validatePublication(request, profile); readProblemCode(err) != "REPOSITORY_SCOPE_DENIED" {
		t.Fatalf("default mode permission: %v", err)
	}
	profile.FileModePaths = []string{file.Path}
	if err := tool.validatePublication(request, profile); err != nil {
		t.Fatal(err)
	}
	file.Mode = "120000"
	if err := tool.validatePublication(request, profile); readProblemCode(err) != "INVALID_GIT_MODE" {
		t.Fatalf("symlink mode: %v", err)
	}
	observed, api, pending := publicationViewFixture(t)
	pending.Files[0].Mode = "100755"
	if err := observed.checkPublicationView(context.Background(), observed.profiles["course"], pending, nil); err != nil {
		t.Fatalf("non-executable head matched: %v", err)
	}
	api.headMode = "100755"
	if err := observed.checkPublicationView(context.Background(), observed.profiles["course"], pending, nil); readProblemCode(err) != "EXISTING_REPOSITORY_CONTENT" {
		t.Fatalf("executable head did not match: %v", err)
	}
}

func TestPublicationViewRequiresFreshCompleteToken(t *testing.T) {
	for _, test := range []struct{ name, token, code string }{
		{"missing", "", "REPOSITORY_VIEW_REQUIRED"},
		{"malformed", "repository-view_bad", "REPOSITORY_VIEW_REQUIRED"},
		{"stale", "repository-view_" + strings.Repeat("0", 64), "REPOSITORY_VIEW_CHANGED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tool, _, request := publicationViewFixture(t)
			request.RepositoryViewID = test.token
			if err := tool.checkPublicationView(context.Background(), tool.profiles["course"], request, nil); readProblemCode(err) != test.code {
				t.Fatalf("view precondition: %v", err)
			}
		})
	}
	tool, api, request := publicationViewFixture(t)
	api.prs[0].Title = "human changed title after assessment"
	if err := tool.checkPublicationView(context.Background(), tool.profiles["course"], request, nil); readProblemCode(err) != "REPOSITORY_VIEW_CHANGED" {
		t.Fatalf("changed observed state accepted: %v", err)
	}
}

func TestPublicationViewDistinguishesUnrelatedBytesModesAndBase(t *testing.T) {
	for _, name := range []string{"different bytes", "different mode", "different base", "original branch and commit"} {
		t.Run(name, func(t *testing.T) {
			tool, api, request := publicationViewFixture(t)
			var record *publicationRecord
			switch name {
			case "different bytes":
				text := "Different translation"
				request.Files[0].ContentText = &text
			case "different mode":
				api.headMode = "100755"
			case "different base":
				request.SourceSHA = strings.Repeat("8", 40)
			case "original branch and commit":
				record = &publicationRecord{Repository: "owner/course", RepositoryID: 123, Branch: api.prs[0].Head.Ref, CommitSHA: api.prs[0].Head.SHA}
			}
			if err := tool.checkPublicationView(context.Background(), tool.profiles["course"], request, record); err != nil {
				t.Fatalf("unrelated candidate refused: %v", err)
			}
		})
	}
}

func TestPublicationViewFailsClosedOnIncompleteAndChangedEvidence(t *testing.T) {
	for _, test := range []struct{ name, code string }{
		{"changes exceed bound", "PR_CHANGES_INCOMPLETE"},
		{"changed comparison", "PR_COMPARISON_CHANGED"},
		{"closed after comparison", "REPOSITORY_VIEW_CHANGED"},
		{"unsupported status", "PR_CHANGES_UNSUPPORTED"},
		{"unsupported mode", "PR_CHANGES_UNSUPPORTED"},
		{"scope filtered", "PR_CHANGES_INCOMPLETE"},
		{"inconsistent blob", "PR_CHANGES_INCOMPLETE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tool, api, request := publicationViewFixture(t)
			switch test.name {
			case "changes exceed bound":
				tool.config.Limits.MaxPageSize = 1
			case "changed comparison":
				api.changeOnRead = 2
			case "closed after comparison":
				api.closeOnRead = 3
			case "unsupported status":
				api.files[0].Status = "renamed"
			case "unsupported mode":
				api.headMode = "120000"
			case "scope filtered":
				p := tool.profiles["course"]
				p.ReadPrefixes = []string{"es.md"}
				tool.profiles[p.ID] = p
			case "inconsistent blob":
				api.headBlob = strings.Repeat("8", 40)
			}
			if err := tool.checkPublicationView(context.Background(), tool.profiles["course"], request, nil); readProblemCode(err) != test.code {
				t.Fatalf("expected %s, got %v", test.code, err)
			}
		})
	}
}

func TestOpenPRTokensOnlyAuthorizeCompleteFirstPage(t *testing.T) {
	tool, api, _ := publicationViewFixture(t)
	other := api.prs[0]
	other.Number = 8
	api.prs = append(api.prs, other)
	value, err := tool.listPullRequests(context.Background(), listPRRequest{ProfileID: "course", PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	first := value.(pullRequestsResult)
	if first.Complete || !first.HasMore || first.RepositoryViewID != "" {
		t.Fatalf("partial page authorized publication: %#v", first)
	}
	value, err = tool.listPullRequests(context.Background(), listPRRequest{ProfileID: "course", Cursor: first.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	last := value.(pullRequestsResult)
	if last.Complete || last.HasMore || last.RepositoryViewID != "" {
		t.Fatalf("last page authorized unobserved earlier state: %#v", last)
	}
	zeroCursor := encodeCursor(pageCursor{Kind: "pulls", Profile: "course", Version: "policy", PageSize: 100})
	value, err = tool.listPullRequests(context.Background(), listPRRequest{ProfileID: "course", Cursor: zeroCursor})
	if err != nil || value.(pullRequestsResult).RepositoryViewID != "" {
		t.Fatalf("caller-crafted offset-zero cursor authorized publication: %#v %v", value, err)
	}
	tool.config.Limits.MaxPageSize = 1
	if _, err := tool.collectOpenPRView(context.Background(), tool.profiles["course"]); readProblemCode(err) != "REPOSITORY_VIEW_INCOMPLETE" {
		t.Fatalf("bounded incomplete listing accepted: %v", err)
	}
	tool.store = nil
	if value, err := tool.listPullRequests(context.Background(), listPRRequest{ProfileID: "course"}); err != nil || value.(pullRequestsResult).RepositoryViewID != "" || !value.(pullRequestsResult).Complete {
		t.Fatalf("read-only profile stopped listing without journal: %v %#v", err, value)
	}
}

func TestOpenPRViewDetectsJournalChangeAndUnavailableStore(t *testing.T) {
	for _, change := range []bool{true, false} {
		tool, _, _ := publicationViewFixture(t)
		tool.store = &publicationViewStore{change: change, failing: !change}
		_, err := tool.listPullRequests(context.Background(), listPRRequest{ProfileID: "course"})
		want := "REPOSITORY_VIEW_CHANGED"
		if !change {
			want = "PUBLICATION_STORE_UNAVAILABLE"
		}
		if readProblemCode(err) != want {
			t.Fatalf("expected %s, got %v", want, err)
		}
	}
}

func TestRepositoryViewIDIsStableSortedAndPolicyScoped(t *testing.T) {
	p := readTool(nil).profiles["course"]
	first := viewPR(readPRFixture())
	second := first
	second.Number++
	a, err := repositoryViewID(p, "generation", []pullRequestView{first, second})
	if err != nil || !validRepositoryViewID(a) {
		t.Fatalf("invalid token: %s %v", a, err)
	}
	b, err := repositoryViewID(p, "generation", []pullRequestView{second, first})
	if err != nil || a != b {
		t.Fatal("PR listing order changed stable view")
	}
	for _, mutate := range []func(*repositoryProfile, *string){
		func(p *repositoryProfile, _ *string) { p.Version += "changed" },
		func(p *repositoryProfile, _ *string) { p.RepositoryID++ },
		func(p *repositoryProfile, _ *string) { p.BaseBranch += "changed" },
		func(_ *repositoryProfile, g *string) { *g += "changed" },
	} {
		copy, generation := p, "generation"
		mutate(&copy, &generation)
		value, err := repositoryViewID(copy, generation, []pullRequestView{first, second})
		if err != nil || value == a {
			t.Fatal("changed publication scope retained token")
		}
	}
	if _, err := repositoryViewID(p, "generation", []pullRequestView{first, first}); readProblemCode(err) != "PR_LIST_CHANGED" {
		t.Fatalf("duplicate PR identity accepted: %v", err)
	}
}
