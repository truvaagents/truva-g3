package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type readAPIFunc func(context.Context, string, string, url.Values, any, any) (http.Header, error)

func (fn readAPIFunc) Do(ctx context.Context, method, path string, query url.Values, input, out any) (http.Header, error) {
	return fn(ctx, method, path, query, input, out)
}

func readJSON(out, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func readTool(api githubAPI, prefixes ...string) *repositoryTool {
	if len(prefixes) == 0 {
		prefixes = []string{"."}
	}
	p := repositoryProfile{ID: "course", Repository: "owner/course", RepositoryID: 123, Version: "policy", BaseBranch: "main", ReadPrefixes: prefixes}
	return &repositoryTool{config: toolConfig{Limits: defaultLimits()}, profiles: map[string]repositoryProfile{p.ID: p}, github: api}
}

var readCommit = strings.Repeat("a", 40)
var readTree = strings.Repeat("b", 40)
var readBlob = strings.Repeat("c", 40)

func TestResolveRevisionPinsCurrentDefaultBranch(t *testing.T) {
	const repo = "/repos/owner/course"
	const defaultRef = "refs/heads/release/current"
	var calls []string
	tool := readTool(readAPIFunc(func(_ context.Context, method, path string, _ url.Values, _ any, out any) (http.Header, error) {
		calls = append(calls, method+" "+path)
		switch path {
		case repo:
			return nil, readJSON(out, repositoryIdentity{ID: 123, FullName: "owner/course", DefaultBranch: "release/current"})
		case repo + "/git/ref/heads/release/current":
			return nil, readJSON(out, map[string]any{"ref": defaultRef, "object": map[string]string{"sha": readCommit, "type": "commit"}})
		case repo + "/commits/main", repo + "/commits/" + readCommit:
			return nil, readJSON(out, map[string]any{"sha": readCommit, "commit": map[string]any{"tree": map[string]string{"sha": readTree}}})
		default:
			return nil, fmt.Errorf("unexpected GitHub request %s %s", method, path)
		}
	}))
	for _, tc := range []struct {
		name, wantRef, wantCode string
		request                 resolveRevisionRequest
		wantCalls               []string
	}{
		{"explicit default branch", defaultRef, "", resolveRevisionRequest{ProfileID: "course", Repository: "OWNER/course", UseDefaultBranch: true},
			[]string{"GET " + repo, "GET " + repo + "/git/ref/heads/release/current", "GET " + repo + "/commits/" + readCommit}},
		{"legacy configured base", "main", "", resolveRevisionRequest{ProfileID: "course"}, []string{"GET " + repo, "GET " + repo + "/commits/main"}},
		{"immutable commit", "", "", resolveRevisionRequest{ProfileID: "course", Repository: "owner/course", SourceSHA: readCommit},
			[]string{"GET " + repo, "GET " + repo + "/commits/" + readCommit}},
		{"short commit", "", "INVALID_COMMIT_SHA", resolveRevisionRequest{ProfileID: "course", SourceSHA: readCommit[:12]}, nil},
		{"commit with branch", "", "INVALID_REF", resolveRevisionRequest{ProfileID: "course", Ref: "main", SourceSHA: readCommit}, nil},
		{"fork mismatch", "", "REPOSITORY_PROFILE_MISMATCH", resolveRevisionRequest{ProfileID: "course", Repository: "different-owner/course", UseDefaultBranch: true}, nil},
		{"conflicting selectors", "", "INVALID_REF", resolveRevisionRequest{ProfileID: "course", Ref: "tag", UseDefaultBranch: true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = nil
			got, err := tool.resolveRevision(invocationContext(t.Context()), tc.request)
			if strings.Join(calls, "\n") != strings.Join(tc.wantCalls, "\n") {
				t.Fatalf("GitHub calls = %v, want %v", calls, tc.wantCalls)
			}
			if tc.wantCode != "" {
				if readProblemCode(err) != tc.wantCode {
					t.Fatalf("error = %v, want %s", err, tc.wantCode)
				}
				return
			}
			r, ok := got.(revisionResult)
			if err != nil || !ok || r.Ref != tc.wantRef || r.RepositoryID != 123 || r.SourceSHA != readCommit || r.TreeSHA != readTree {
				t.Fatalf("revision = %#v, err = %v, want ref %q and pinned SHA", got, err, tc.wantRef)
			}
		})
	}
}

func TestInvocationReadReuseIsValidatedIsolatedAndBounded(t *testing.T) {
	size := 7
	entries := gitTree{SHA: readTree, Tree: []gitTreeEntry{{Path: "lesson.md", SHA: readBlob, Type: "blob", Mode: "100644", Size: &size}}}
	var calls []string
	tool := readTool(readBasicAPI(t, entries, gitBlob{}, &calls))
	p := tool.profiles["course"]
	ctx := invocationContext(context.Background())
	for range 2 {
		if err := tool.checkIdentity(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err := tool.rootTree(ctx, p, readCommit); err != nil {
			t.Fatal(err)
		}
		got, err := tool.tree(ctx, p, readTree)
		if err != nil || got.Tree[0].Path != "lesson.md" || *got.Tree[0].Size != 7 {
			t.Fatalf("cached immutable directory changed: %#v %v", got, err)
		}
		got.Tree[0].Path = "caller-edited"
		*got.Tree[0].Size = 999
	}
	if len(calls) != 3 {
		t.Fatalf("validated invocation reads were repeated: %#v", calls)
	}
	// Each invocation must establish identity before it may reuse immutable data.
	if err := tool.checkIdentity(invocationContext(context.Background()), p); err != nil || len(calls) != 4 {
		t.Fatalf("identity cache crossed invocation boundary: calls=%d error=%v", len(calls), err)
	}
	other := p
	other.RepositoryID++
	if err := tool.checkIdentity(ctx, other); readProblemCode(err) != "REPOSITORY_IDENTITY_CHANGED" || len(calls) != 5 {
		t.Fatalf("identity cache crossed repository boundary: %v", err)
	}
	tool.config.Limits.ResponseBytes = 1
	uncached := invocationContext(context.Background())
	for range 2 {
		if _, err := tool.tree(uncached, p, readTree); err != nil {
			t.Fatal(err)
		}
	}
	if uncached.Value(invocationKey{}).(*invocationBudget).treeBytes != 0 || len(calls) != 7 {
		t.Fatal("aggregate immutable cache bypassed the configured response-byte allowance")
	}
}

func TestInvocationDoesNotCacheFailedIdentityOrDirectoryValidation(t *testing.T) {
	calls := 0
	tool := readTool(readAPIFunc(func(_ context.Context, _ string, path string, _ url.Values, _ any, out any) (http.Header, error) {
		calls++
		if strings.Contains(path, "/git/trees/") {
			return nil, readJSON(out, gitTree{SHA: readTree, Truncated: calls == 1})
		}
		return nil, &githubError{Status: 503}
	}))
	p := tool.profiles["course"]
	ctx := invocationContext(context.Background())
	if _, err := tool.tree(ctx, p, readTree); readProblemCode(err) != "LISTING_INCOMPLETE" {
		t.Fatalf("truncated directory was accepted: %v", err)
	}
	if _, err := tool.tree(ctx, p, readTree); err != nil || calls != 2 {
		t.Fatalf("failed directory validation was cached: %v", err)
	}
	for range 2 {
		if err := tool.checkIdentity(ctx, p); err == nil {
			t.Fatal("failed identity request became successful")
		}
	}
	if calls != 4 {
		t.Fatal("failed identity check was cached")
	}
}

func readBasicAPI(t *testing.T, tree gitTree, blob gitBlob, calls *[]string) githubAPI {
	t.Helper()
	return readAPIFunc(func(_ context.Context, method, path string, _ url.Values, input, out any) (http.Header, error) {
		*calls = append(*calls, path)
		if method != http.MethodGet || input != nil {
			return nil, fmt.Errorf("unexpected write in read fixture")
		}
		var value any
		switch path {
		case "/repos/owner/course":
			value = repositoryIdentity{ID: 123, FullName: "owner/course"}
		case "/repos/owner/course/git/commits/" + readCommit:
			value = map[string]any{"sha": readCommit, "tree": map[string]any{"sha": readTree}}
		case "/repos/owner/course/git/trees/" + readTree:
			value = tree
		case "/repos/owner/course/git/blobs/" + readBlob:
			value = blob
		default:
			return nil, fmt.Errorf("unexpected read fixture request %s", path)
		}
		return nil, readJSON(out, value)
	})
}

func readProblemCode(err error) string {
	var problem *operationError
	if errors.As(err, &problem) {
		return problem.Problem.Code
	}
	return ""
}

func TestRepositoryReadPreservesExactUTF8AndHash(t *testing.T) {
	text := "\ufeff# Español\r\ne\u0301 y é; 📘; \ufffd\r\n"
	size := len(text)
	tree := gitTree{SHA: readTree, Tree: []gitTreeEntry{{Path: "lesson.md", SHA: readBlob, Type: "blob", Mode: "100644", Size: &size}}}
	blob := gitBlob{SHA: readBlob, Encoding: "base64", Size: size, Content: base64.StdEncoding.EncodeToString([]byte(text))}
	var calls []string
	tool := readTool(readBasicAPI(t, tree, blob, &calls))
	value, err := tool.readFile(context.Background(), readFileRequest{ProfileID: "course", SourceSHA: readCommit, Path: "lesson.md", ExpectedBlobSHA: readBlob})
	if err != nil {
		t.Fatal(err)
	}
	got := value.(fileResult)
	sum := sha256.Sum256([]byte(text))
	if got.Text != text || got.Size != len(text) || got.Hash != hex.EncodeToString(sum[:]) || got.BlobSHA != readBlob || got.SourceSHA != readCommit {
		t.Fatalf("exact source evidence changed: %#v", got)
	}
	for _, path := range calls {
		if strings.Contains(path, "/git/ref/") {
			t.Fatal("pinned read fell back to a mutable branch")
		}
	}
}

func TestRepositoryReadRejectsModeBeforeFetchingBlob(t *testing.T) {
	for _, entry := range []gitTreeEntry{{Path: "lesson.md", SHA: readBlob, Type: "blob", Mode: "120000"}, {Path: "lesson.md", SHA: readBlob, Type: "commit", Mode: "160000"}, {Path: "lesson.md", SHA: readBlob, Type: "tree", Mode: "040000"}} {
		var calls []string
		tool := readTool(readBasicAPI(t, gitTree{SHA: readTree, Tree: []gitTreeEntry{entry}}, gitBlob{}, &calls))
		_, err := tool.readFile(context.Background(), readFileRequest{ProfileID: "course", SourceSHA: readCommit, Path: "lesson.md"})
		if readProblemCode(err) != "UNSUPPORTED_GIT_MODE" {
			t.Fatalf("unsafe mode %s: %v", entry.Mode, err)
		}
		for _, path := range calls {
			if strings.Contains(path, "/git/blobs/") {
				t.Fatal("unsafe Git mode fetched blob bytes")
			}
		}
	}
}

func TestRepositoryReadRejectsTruncationAndBlobInconsistency(t *testing.T) {
	var calls []string
	tool := readTool(readBasicAPI(t, gitTree{SHA: readTree, Truncated: true}, gitBlob{}, &calls))
	if result, err := tool.listFiles(context.Background(), listFilesRequest{ProfileID: "course", SourceSHA: readCommit}); result != nil || readProblemCode(err) != "LISTING_INCOMPLETE" {
		t.Fatalf("truncated listing accepted: %#v %v", result, err)
	}
	entry := gitTreeEntry{Path: "lesson.md", SHA: readBlob, Type: "blob", Mode: "100644"}
	for _, blob := range []gitBlob{
		{SHA: readBlob, Encoding: "base64", Size: 1, Content: base64.StdEncoding.EncodeToString([]byte{0xff})},
		{SHA: readBlob, Encoding: "base64", Size: 1, Content: "not-base64"},
		{SHA: readBlob, Encoding: "base64", Size: 2, Content: base64.StdEncoding.EncodeToString([]byte("x"))},
		{SHA: strings.Repeat("d", 40), Encoding: "base64", Size: 0},
	} {
		calls = nil
		tool = readTool(readBasicAPI(t, gitTree{SHA: readTree, Tree: []gitTreeEntry{entry}}, blob, &calls))
		if result, err := tool.readFile(context.Background(), readFileRequest{ProfileID: "course", SourceSHA: readCommit, Path: "lesson.md"}); result != nil || err == nil {
			t.Fatal("inconsistent/binary blob accepted as complete text")
		}
	}
}

func TestRepositoryDirectoryScopeAndPageCoverage(t *testing.T) {
	root := gitTree{SHA: readTree, Tree: []gitTreeEntry{{Path: "docs", SHA: readBlob, Mode: "040000", Type: "tree"}, {Path: "docs-private", SHA: strings.Repeat("d", 40), Mode: "040000", Type: "tree"}, {Path: "secret.md", SHA: strings.Repeat("e", 40), Mode: "100644", Type: "blob"}}}
	var calls []string
	tool := readTool(readBasicAPI(t, root, gitBlob{}, &calls), "docs/es")
	value, err := tool.listFiles(context.Background(), listFilesRequest{ProfileID: "course", SourceSHA: readCommit})
	if err != nil {
		t.Fatal(err)
	}
	got := value.(directoryResult)
	if len(got.Entries) != 1 || got.Entries[0].Path != "docs" || !got.Complete {
		t.Fatalf("ancestor navigation exposed forbidden siblings: %#v", got)
	}
	before := len(calls)
	if _, err := tool.readFile(context.Background(), readFileRequest{ProfileID: "course", SourceSHA: readCommit, Path: "docs-private/file.md"}); readProblemCode(err) != "REPOSITORY_SCOPE_DENIED" {
		t.Fatal("path-prefix coincidence bypassed read scope")
	}
	if len(calls) != before {
		t.Fatal("forbidden file triggered an upstream read")
	}
	tool.profiles["course"] = repositoryProfile{ID: "course", Repository: "owner/course", RepositoryID: 123, Version: "policy", BaseBranch: "main", ReadPrefixes: []string{"."}}
	first, err := tool.listFiles(context.Background(), listFilesRequest{ProfileID: "course", SourceSHA: readCommit, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	page := first.(directoryResult)
	if !page.HasMore || page.Complete || page.Count != 2 || page.NextCursor == "" {
		t.Fatalf("first page coverage incorrect: %#v", page)
	}
	last, err := tool.listFiles(context.Background(), listFilesRequest{ProfileID: "course", Cursor: page.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	end := last.(directoryResult)
	if end.HasMore || end.Complete || end.Offset != 2 || end.Count != 1 {
		t.Fatalf("final page falsely claimed whole-directory coverage: %#v", end)
	}
}

func readPRFixture() githubPR {
	identity := &repositoryIdentity{ID: 123, FullName: "owner/course"}
	return githubPR{Number: 7, State: "open", Draft: true, URL: "https://github.com/owner/course/pull/7", ChangedFiles: 2, Head: prSide{Ref: "translation", SHA: strings.Repeat("c", 40), Repo: identity}, Base: prSide{Ref: "main", SHA: readCommit, Repo: identity}}
}

func readPRAPI(pr func() githubPR, files []githubChangedFile, fileCalls *int) githubAPI {
	return readAPIFunc(func(_ context.Context, method, path string, _ url.Values, input, out any) (http.Header, error) {
		if method != http.MethodGet || input != nil {
			return nil, fmt.Errorf("unexpected write")
		}
		switch path {
		case "/repos/owner/course":
			return nil, readJSON(out, repositoryIdentity{ID: 123, FullName: "owner/course"})
		case "/repos/owner/course/pulls/7":
			return nil, readJSON(out, pr())
		case "/repos/owner/course/pulls/7/files":
			*fileCalls++
			return nil, readJSON(out, files)
		default:
			return nil, fmt.Errorf("unexpected PR request %s", path)
		}
	})
}

func TestPullRequestCursorPinsBothComparisonSides(t *testing.T) {
	for _, change := range []string{"head sha", "head ref", "head repository", "base sha", "base ref", "base repository"} {
		t.Run(change, func(t *testing.T) {
			pr := readPRFixture()
			fileCalls := 0
			tool := readTool(readPRAPI(func() githubPR { return pr }, []githubChangedFile{{Filename: "one.md", Status: "added"}, {Filename: "two.md", Status: "added"}}, &fileCalls))
			value, err := tool.pullRequestChanges(context.Background(), changesRequest{ProfileID: "course", PRNumber: 7, PageSize: 1})
			if err != nil {
				t.Fatal(err)
			}
			first := value.(changesResult)
			if !first.HasMore || first.Complete || first.NextCursor == "" {
				t.Fatal("fixture did not paginate")
			}
			switch change {
			case "head sha":
				pr.Head.SHA = strings.Repeat("d", 40)
			case "head ref":
				pr.Head.Ref = "other"
			case "head repository":
				pr.Head.Repo = &repositoryIdentity{ID: 456, FullName: "fork/course"}
			case "base sha":
				pr.Base.SHA = strings.Repeat("e", 40)
			case "base ref":
				pr.Base.Ref = "release"
			case "base repository":
				pr.Base.Repo = &repositoryIdentity{ID: 456, FullName: "fork/course"}
			}
			before := fileCalls
			if _, err := tool.pullRequestChanges(context.Background(), changesRequest{ProfileID: "course", PRNumber: 7, Cursor: first.NextCursor}); err == nil {
				t.Fatal("changed comparison tuple reused a prior cursor")
			}
			if fileCalls != before {
				t.Fatal("changed tuple fetched another diff page")
			}
		})
	}
}

func TestMetadataOnlyChangesOmitPatchBytesWithoutDroppingFiles(t *testing.T) {
	pr := readPRFixture()
	pr.ChangedFiles = 90
	patch := "@@ -0,0 +1,2000 @@\n" + strings.Repeat("+value\n", 2000)
	files := make([]githubChangedFile, pr.ChangedFiles)
	for i := range files {
		files[i] = githubChangedFile{Filename: fmt.Sprintf("src/file%d.go", i), Status: "added", Additions: 2000, Patch: &patch}
	}
	files[0].Filename, files[0].PreviousFilename, files[0].Status = "new/package-lock.json", "old/package-lock.json", "renamed"
	var fileCalls int
	tool := readTool(readPRAPI(func() githubPR { return pr }, files, &fileCalls))
	request := changesRequest{ProfileID: "course", PRNumber: pr.Number, PageSize: 100}
	withPatches, err := tool.pullRequestChanges(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	defaultSize, err := json.Marshal(withPatches)
	if err != nil || len(defaultSize) <= 1<<20 || !withPatches.(changesResult).PatchComplete {
		t.Fatalf("default response did not preserve the large diff: %d bytes, %v", len(defaultSize), err)
	}
	request.MetadataOnly = true
	value, err := tool.pullRequestChanges(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	result := value.(changesResult)
	metadata, err := json.Marshal(result)
	if err != nil || len(metadata) >= 1<<20 || !result.Complete || result.RawCount != len(files) || len(result.Files) != len(files) || result.HasMore || result.PatchComplete {
		t.Fatalf("metadata response lost coverage or exceeded the limit: %d bytes, %v", len(metadata), err)
	}
	if result.PR.HeadSHA != pr.Head.SHA || result.PR.BaseSHA != pr.Base.SHA || result.Files[0].PreviousPath != files[0].PreviousFilename {
		t.Fatalf("metadata response lost pinned revisions or rename: %+v %+v", result.PR, result.Files[0])
	}
	for _, file := range result.Files {
		if file.Patch != nil || file.PatchAvailable || file.PatchComplete {
			t.Fatalf("metadata response included patch evidence for %s", file.Path)
		}
	}
}

func TestPullRequestRenameCannotExposeDeniedSourcePatch(t *testing.T) {
	pr := readPRFixture()
	pr.ChangedFiles = 1
	patch := "private source content"
	fileCalls := 0
	tool := readTool(readPRAPI(func() githubPR { return pr }, []githubChangedFile{{Filename: "docs/es/lesson.md", PreviousFilename: "private/lesson.md", Status: "renamed", Patch: &patch}}, &fileCalls), "docs/es")
	value, err := tool.pullRequestChanges(context.Background(), changesRequest{ProfileID: "course", PRNumber: 7})
	if err != nil {
		t.Fatal(err)
	}
	got := value.(changesResult)
	if len(got.Files) != 0 || !got.ScopeFiltered || got.RawCount != 1 || got.Complete || got.PatchComplete {
		t.Fatalf("denied rename source leaked or coverage overstated: %#v", got)
	}
}

func TestPullRequestChangesRejectUpstreamCapAndMidReadAdvance(t *testing.T) {
	pr := readPRFixture()
	pr.ChangedFiles = 3001
	fileCalls := 0
	tool := readTool(readPRAPI(func() githubPR { return pr }, nil, &fileCalls))
	if _, err := tool.pullRequestChanges(context.Background(), changesRequest{ProfileID: "course", PRNumber: 7}); readProblemCode(err) != "PR_CHANGES_INCOMPLETE" || fileCalls != 0 {
		t.Fatalf("upstream cap not detected before enumeration: %v", err)
	}
	pr = readPRFixture()
	pr.ChangedFiles = 1
	metadataCalls := 0
	tool.github = readPRAPI(func() githubPR {
		metadataCalls++
		copy := pr
		if metadataCalls > 1 {
			copy.Base.SHA = strings.Repeat("e", 40)
		}
		return copy
	}, []githubChangedFile{{Filename: "one.md", Status: "added"}}, &fileCalls)
	if result, err := tool.pullRequestChanges(context.Background(), changesRequest{ProfileID: "course", PRNumber: 7}); result != nil || readProblemCode(err) != "PR_COMPARISON_CHANGED" {
		t.Fatalf("mid-page advancement returned coherent diff: %#v %v", result, err)
	}
}

func TestPaginationRejectsForeignLinks(t *testing.T) {
	endpoint := "/repos/owner/course/pulls"
	for _, link := range []string{"http://api.github.com" + endpoint + "?page=2", "https://attacker.invalid" + endpoint + "?page=2", "https://secret@api.github.com" + endpoint + "?page=2", "https://api.github.com/repos/other/course/pulls?page=2", "https://api.github.com" + endpoint + "?page=2#fragment"} {
		if _, err := nextPage(http.Header{"Link": []string{"<" + link + ">; rel=\"next\""}}, endpoint); err == nil {
			t.Errorf("accepted unsafe pagination link %s", link)
		}
	}
	if more, err := nextPage(http.Header{"Link": []string{"<https://api.github.com" + endpoint + "?page=2>; rel=\"next\""}}, endpoint); err != nil || !more {
		t.Fatalf("valid pagination rejected: %v", err)
	}
}

func TestCompleteReadLimitDoesNotChangePublicationLimit(t *testing.T) {
	text := strings.Repeat("x", 70000)
	size := len(text)
	tree := gitTree{SHA: readTree, Tree: []gitTreeEntry{{Path: "lesson.md", SHA: readBlob, Type: "blob", Mode: "100644", Size: &size}}}
	blob := gitBlob{SHA: readBlob, Encoding: "base64", Size: size, Content: base64.StdEncoding.EncodeToString([]byte(text))}
	var calls []string
	tool := readTool(readBasicAPI(t, tree, blob, &calls))
	tool.config.Ext = defaultExtensionLimits()
	request := readFileRequest{ProfileID: "course", SourceSHA: readCommit, Path: "lesson.md"}
	if _, err := tool.readFile(context.Background(), request); readProblemCode(err) != "FILE_TOO_LARGE" {
		t.Fatal("default ceiling changed", err)
	}
	request.MaxBytes = 100000
	value, err := tool.readFile(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if value.(fileResult).Text != text || tool.config.Limits.FileBytes != 65536 {
		t.Fatal("complete data or publication limit changed")
	}
	request.MaxBytes = tool.config.Ext.RangeSourceBytes + 1
	if _, err := tool.readFile(context.Background(), request); readProblemCode(err) != "INVALID_READ_LIMIT" {
		t.Fatal("unbounded read allowed", err)
	}
}

// Three independently nested modules share a commit and root tree. A second
// sweep simulates related evidence reads or a resumed review against the same SHA.
func TestRepeatedReadsAcrossModules(t *testing.T) {
	root := gitTree{SHA: readTree}
	trees := map[string]gitTree{}
	blobs := map[string]gitBlob{}
	var paths []string
	for module := range 3 {
		name := fmt.Sprintf("module-%d", module)
		tree := gitTree{SHA: fmt.Sprintf("%040x", module+1)}
		root.Tree = append(root.Tree, gitTreeEntry{Path: name, SHA: tree.SHA, Mode: "040000", Type: "tree"})
		for f := range 12 {
			filename := fmt.Sprintf("file%d.go", f)
			content := fmt.Sprintf("// %s/%s", name, filename)
			sha := gitContentBlobSHA(content)
			blobs[sha] = gitBlob{SHA: sha, Encoding: "base64", Content: base64.StdEncoding.EncodeToString([]byte(content)), Size: len(content)}
			tree.Tree = append(tree.Tree, gitTreeEntry{Path: filename, SHA: sha, Mode: "100644", Type: "blob", Size: new(len(content))})
			paths = append(paths, name+"/"+filename)
		}
		trees[tree.SHA] = tree
	}
	trees[root.SHA] = root
	identity, commits, treeReads, blobReads := 0, 0, 0, 0
	id := int64(123)
	tool := readTool(readAPIFunc(func(_ context.Context, method, path string, _ url.Values, _ any, out any) (http.Header, error) {
		if method != http.MethodGet {
			t.Fatalf("unexpected method %s", method)
		}
		const repo = "/repos/owner/course"
		switch {
		case path == repo:
			identity++
			return nil, readJSON(out, repositoryIdentity{ID: id, FullName: "owner/course"})
		case path == repo+"/git/commits/"+readCommit:
			commits++
			return nil, readJSON(out, map[string]any{"sha": readCommit, "tree": map[string]string{"sha": readTree}})
		case strings.Contains(path, "/trees/"):
			treeReads++
			return nil, readJSON(out, trees[strings.TrimPrefix(path, repo+"/git/trees/")])
		case strings.Contains(path, "/blobs/"):
			blobReads++
			return nil, readJSON(out, blobs[strings.TrimPrefix(path, repo+"/git/blobs/")])
		}
		return nil, fmt.Errorf("unexpected read %s", path)
	}))
	for pass := range 2 {
		for _, p := range paths {
			if _, err := tool.readFile(invocationContext(t.Context()), readFileRequest{ProfileID: "course", SourceSHA: readCommit, Path: p}); err != nil {
				t.Fatal(err)
			}
		}
		if identity != (pass+1)*36 || commits != 1 || treeReads != 4 || blobReads != 36 {
			t.Fatalf("pass %d: identity=%d commit=%d trees=%d blobs=%d", pass, identity, commits, treeReads, blobReads)
		}
	}
	id++
	if _, err := tool.readFile(invocationContext(t.Context()), readFileRequest{ProfileID: "course", SourceSHA: readCommit, Path: paths[0]}); readProblemCode(err) != "REPOSITORY_IDENTITY_CHANGED" {
		t.Fatalf("cached read bypassed identity: %v", err)
	}
}
