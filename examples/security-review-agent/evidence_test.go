package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/orchestration"
)

func TestVerifiedFindingBindsSensitiveEvidenceToItsPhysicalLine(t *testing.T) {
	token := "ghp_" + strings.Repeat("A", 36)
	line := "  const key = \"" + token + "\""
	source := window{Revision: "head", Path: "app.go", Start: 1, End: 4, Text: "\n\n" + line + "\nreturn key"}
	input := reviewRequest{HeadSHA: "head"}
	f := finding{Severity: "warning", Path: source.Path, Side: "RIGHT", Line: 1, Confidence: .9,
		Claim: "Published value " + token, Evidence: strings.TrimSpace(line) + "\nreturn key", Suggestion: "Replace " + token}
	if _, ok := verifiedFinding(input, []window{source}, f); ok {
		t.Fatal("quote jumped over two blank lines")
	}
	f.Line = 3
	got, ok := verifiedFinding(input, []window{source}, f)
	raw, _ := json.Marshal(got)
	if !ok || !got.Sensitive || got.EvidenceLineHash != sourceLineDigest(line) || got.Evidence != "" || strings.Contains(string(raw), token) {
		t.Fatal("sensitive finding lost its verified location or retained private text")
	}
}

func TestNavigationCoverageRequiresAConnectedSequence(t *testing.T) {
	input := reviewRequest{Owner: "org", Repo: "repo", HeadSHA: "head", MergeBaseSHA: "base", ProfileID: "p", ProfileVersion: "v"}
	page := func(rev, from, next string, skipped int) orchestration.StepResult {
		data := map[string]any{"profile_id": "p", "profile_version": "v", "repository": "org/repo", "source_commit_sha": rev, "query": "lookup", "complete": next == "", "next_after_path": next, "files_skipped": skipped}
		raw, _ := json.Marshal(map[string]any{"success": true, "data": data})
		return orchestration.StepResult{AgentName: repositoryTool, Capability: "search_repository_text", Success: true, Parameters: map[string]any{"source_commit_sha": rev, "query": "lookup", "after_path": from}, Response: string(raw)}
	}
	first := page("head", "", "first.go", 0)
	last := page("head", "first.go", "", 0)
	for _, tc := range []struct {
		name  string
		pages []orchestration.StepResult
		want  string
	}{
		{"missing continuation", []orchestration.StepResult{first}, "partial"},
		{"out of order completion", []orchestration.StepResult{last, first}, "complete"},
		{"foreign revision", []orchestration.StepResult{first, page("base", "first.go", "", 0)}, "partial"},
		{"skipped source", []orchestration.StepResult{page("head", "", "", 1)}, "partial"},
		{"cursor loop", []orchestration.StepResult{first, page("head", "first.go", "first.go", 0)}, "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := verifyAssessment(input, "child", `{"findings":[],"limitations":[]}`, &orchestration.ExecutionResult{Success: true, Steps: tc.pages})
			if err != nil || result.Coverage != tc.want {
				t.Fatalf("coverage=%s, gaps=%v, err=%v", result.Coverage, result.Gaps, err)
			}
			if tc.want == "partial" && (len(result.Gaps) != 1 || result.Gaps[0].Path != navigationGapPath) {
				t.Fatalf("navigation gap was assigned to a source file: %v", result.Gaps)
			}
		})
	}
}

func TestPRSearchSkipPreservesVerifiedFindings(t *testing.T) {
	const text = "return originalTotal"
	const artifact = "tools/wrapper.jar"
	input := reviewRequest{PullNumber: 1, Owner: "org", Repo: "repo", HeadSHA: "head", MergeBaseSHA: "base", ProfileID: "p", ProfileVersion: "v",
		ChangedFiles: []changedFile{{Path: "app.go", Status: "added"}}}
	read, _ := json.Marshal(map[string]any{"success": true, "data": map[string]any{
		"repository": "org/repo", "profile_id": "p", "profile_version": "v", "source_commit_sha": "head",
		"path": "app.go", "content_text": text, "size_bytes": len(text),
	}})
	steps := []orchestration.StepResult{
		{AgentName: repositoryTool, Capability: "read_repository_file", Success: true, Response: string(read),
			Parameters: map[string]any{"source_commit_sha": "head", "path": "app.go"}},
		{AgentName: repositoryTool, Capability: "search_repository_text", Success: true,
			Response:   `{"success":true,"data":{"repository":"org/repo","profile_id":"p","profile_version":"v","source_commit_sha":"head","query":"total","path_prefix":".","case_sensitive":false,"after_path":"","after_line":0,"complete":true,"next_after_path":"","next_after_line":0,"skipped_files":[{"path":"tools/wrapper.jar","reason":"UNSUPPORTED_TEXT"}],"files_skipped":1,"skipped_files_truncated":false}}`,
			Parameters: map[string]any{"source_commit_sha": "head", "query": "total"}},
	}
	const model = `{"findings":[{"path":"app.go","line":1,"side":"RIGHT","severity":"warning","confidence":0.9,"claim":"The changed function ignores its new input.","evidence":"return originalTotal","suggestion":"Include the input in the result."}],"limitations":[{"kind":"missing_evidence","path":"tools/wrapper.jar","question":"The search could not read this artifact."}]}`
	for _, fixture := range []struct {
		name, skipPath, want string
		changed, incomplete  bool
	}{
		{name: "unchanged artifact", skipPath: artifact, want: "complete"},
		{name: "unknown change inventory", skipPath: artifact, want: "partial", incomplete: true},
		{name: "changed artifact", skipPath: artifact, want: "partial", changed: true},
		{name: "unread source", skipPath: "tools/helper.go", want: "partial"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			review := input
			review.InventoryIncomplete = fixture.incomplete
			if fixture.changed {
				review.ChangedFiles = append(review.ChangedFiles, changedFile{Path: artifact, Status: "added"})
			}
			search := steps[1]
			search.Response = strings.ReplaceAll(search.Response, artifact, fixture.skipPath)
			result, err := verifyAssessment(review, "fixture", strings.ReplaceAll(model, artifact, fixture.skipPath),
				&orchestration.ExecutionResult{Success: true, Steps: []orchestration.StepResult{steps[0], search}})
			if err != nil || len(result.Findings) != 1 || result.Coverage != fixture.want {
				t.Fatalf("lost verified finding or wrong coverage: %+v %v", result, err)
			}
		})
	}
}

func TestRepositoryCitationRequiresUniqueQuoteInCompletePinnedFile(t *testing.T) {
	input := reviewRequest{HeadSHA: "head", repositoryBatch: map[string]string{"upload.py": "blob"}}
	quote := "body = request.stream.read()"
	f := finding{Path: "upload.py", Line: 1, Side: "RIGHT", Evidence: quote, Severity: "warning", Confidence: .9,
		Claim: "The upload reads the entire body into memory.", Suggestion: "Bound the amount of data read per request."}
	first := window{Path: f.Path, Revision: "head", BlobSHA: "blob", Start: 1, End: 2, Total: 3, Text: "def upload(request):\n    " + quote}
	last := window{Path: f.Path, Revision: "head", BlobSHA: "blob", Start: 3, End: 3, Total: 3, Text: "    return accept(body)"}
	got, ok := verifiedFinding(input, []window{last, first, first}, f)
	if !ok || got.Line != 2 || got.Evidence != quote {
		t.Fatalf("verified source did not resolve the line: %+v", got)
	}
	if _, ok := verifiedFinding(input, []window{first}, f); ok {
		t.Fatal("incomplete pinned source established a unique match")
	}
	last.Text = "    " + quote
	if _, ok := verifiedFinding(input, []window{first, last}, f); ok {
		t.Fatal("ambiguous quote changed the reported line")
	}
	input.repositoryBatch = nil
	last.Text = "    return accept(body)"
	if _, ok := verifiedFinding(input, []window{first, last}, f); ok {
		t.Fatal("PR finding was moved outside its reported anchor")
	}
}

func TestListingCoverageVerifiesSelectorsAndContinuation(t *testing.T) {
	input := reviewRequest{Owner: "org", Repo: "repo", HeadSHA: "head", ProfileID: "p", ProfileVersion: "v"}
	for _, capability := range []string{"find_repository_files", "list_repository_files"} {
		t.Run(capability, func(t *testing.T) {
			history := make(navigationHistory)
			record := func(cursor, next, returnedPath string) error {
				data := map[string]any{"repository": "org/repo", "profile_id": "p", "profile_version": "v", "source_commit_sha": "head", "has_more": next != "", "next_cursor": next}
				params := map[string]any{"source_commit_sha": "head", "cursor": cursor}
				if capability == "list_repository_files" {
					data["path"] = returnedPath
				} else {
					data["path_prefix"], data["name_pattern"], params["name_pattern"] = returnedPath, "*.go", "*.go"
				}
				raw, _ := json.Marshal(map[string]any{"success": true, "data": data})
				return history.record(input, orchestration.StepResult{AgentName: repositoryTool, Capability: capability, Success: true, Parameters: params, Response: string(raw)})
			}
			if err := record("", "page-two", "."); err != nil || history.complete() {
				t.Fatalf("first page claimed completion: %v", err)
			}
			if err := record("page-two", "", "elsewhere"); err == nil || history.complete() {
				t.Fatal("different listing path resolved original gap")
			}
			if err := record("page-two", "", "."); err != nil || !history.complete() {
				t.Fatalf("connected listing is incomplete: %v", err)
			}
		})
	}
}

func TestSearchCoverageUsesVerifiedScopeAndCursor(t *testing.T) {
	input := reviewRequest{Owner: "org", Repo: "repo", HeadSHA: "head", ProfileID: "p", ProfileVersion: "v",
		excludedNavigationPaths: map[string]string{"vendor/a.jar": "file type is outside the supported review scope"}}
	history := make(navigationHistory)
	record := func(after, next, returnedPattern string, complete bool, skips []navigationSkip) error {
		if skips == nil {
			skips = []navigationSkip{}
		}
		data := map[string]any{
			"repository": "org/repo", "profile_id": "p", "profile_version": "v", "source_commit_sha": "head",
			"query": "lookup", "path_prefix": ".", "name_pattern": returnedPattern, "case_sensitive": true,
			"after_path": after, "after_line": 0, "complete": complete, "next_after_path": next,
			"skipped_files": skips, "files_skipped": len(skips), "skipped_files_truncated": false,
		}
		raw, _ := json.Marshal(map[string]any{"success": true, "data": data})
		return history.record(input, orchestration.StepResult{AgentName: repositoryTool, Capability: "search_repository_text",
			Success: true, Response: string(raw), Parameters: map[string]any{"source_commit_sha": "head", "query": "lookup",
				"name_pattern": "*", "case_sensitive": true, "after_path": after}})
	}
	if err := record("z.go", "", "*", true, nil); err != nil || history.complete() {
		t.Fatalf("suffix alone should leave its missing prefix open: %v", err)
	}
	if err := record("", "m.go", "*", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := record("m.go", "", "*.go", true, nil); err == nil || history.complete() {
		t.Fatal("a mismatched selector closed the original search")
	}
	skips := []navigationSkip{{Path: "vendor/a.jar", Reason: "UNSUPPORTED_TEXT"},
		{Path: "z.go", Reason: "FILE_TOO_LARGE"}}
	if err := record("m.go", "", "*", true, skips); err != nil || history.complete() || len(history.missingPaths()) != 1 {
		t.Fatalf("expected only the in-scope skipped path to remain: %v, %+v", err, history.missingPaths())
	}
	history.clearReadSkips([]window{{Path: "z.go", Revision: "head", Start: 1, End: 10, Total: 10}})
	if !history.complete() {
		t.Fatal("the matching pinned read should close the remaining skip")
	}
}

func TestSourceCoverageJoinsOnlyContiguousVerifiedWindows(t *testing.T) {
	input := reviewRequest{Owner: "owner", Repo: "repo", ProfileID: "p", ProfileVersion: "v", HeadSHA: "head", MergeBaseSHA: "base", ChangedFiles: []changedFile{{Path: "app.go", Status: "added"}}}
	read := func(rev string, start, end, total int) orchestration.StepResult {
		data := map[string]any{"repository": "owner/repo", "profile_id": "p", "profile_version": "v", "source_commit_sha": rev, "path": "app.go", "start_line": start, "end_line": end, "total_lines": total, "content_text": strings.Repeat("line\n", end-start+1)}
		raw, _ := json.Marshal(map[string]any{"success": true, "data": data})
		return orchestration.StepResult{AgentName: repositoryTool, Capability: "read_repository_file_range", Success: true, Parameters: map[string]any{"source_commit_sha": rev, "path": "app.go", "start_line": start}, Response: string(raw)}
	}
	first := read("head", 1, 2, 4)
	for _, tc := range []struct {
		name   string
		second orchestration.StepResult
		want   string
	}{
		{"contiguous", read("head", 3, 4, 4), "complete"}, {"overlap", read("head", 2, 4, 4), "complete"},
		{"missing middle line", read("head", 4, 4, 4), "partial"}, {"different revision", read("base", 3, 4, 4), "partial"},
		{"different total", read("head", 3, 4, 5), "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := verifyAssessment(input, "id", `{"findings":[],"limitations":[]}`, &orchestration.ExecutionResult{Success: true, Steps: []orchestration.StepResult{tc.second, first}})
			if err != nil || got.Coverage != tc.want {
				t.Fatalf("coverage=%s gaps=%v err=%v", got.Coverage, got.Gaps, err)
			}
		})
	}
}

func TestAssessmentRequiresBothArrays(t *testing.T) {
	for _, output := range []string{
		`{"limitations":[]}`,
		`{"findings":null,"limitations":[]}`,
		`{"findings":[]}`,
		`{"findings":[],"limitations":null}`,
		`{"findings":[],"limitations":"incomplete evidence"}`,
	} {
		if _, err := verifyAssessment(reviewRequest{}, "child", output, &orchestration.ExecutionResult{Success: true}); err == nil {
			t.Errorf("accepted invalid assessment %s", output)
		}
	}
	result, err := verifyAssessment(reviewRequest{}, "child", `{"findings":[],"limitations":["incomplete evidence"]}`, &orchestration.ExecutionResult{Success: true})
	if err != nil || result.Coverage != "partial" || len(result.Gaps) != 1 {
		t.Fatalf("reported limitation should produce a coverage gap: %+v, %v", result, err)
	}
}

func TestBasicValidationIsPublicSource(t *testing.T) {
	w := window{Path: "app.go", Revision: "head", Start: 1, End: 1, Text: "return qty * unitPrice // basic validation missing"}
	f := finding{Severity: "warning", Path: w.Path, Line: 1, Side: "RIGHT", Claim: "Missing basic validation allows negative quantities", Evidence: "return qty * unitPrice", Suggestion: "Validate the quantity", Confidence: .9}
	got, ok := verifiedFinding(reviewRequest{HeadSHA: "head"}, []window{w}, f)
	if !ok || got.Sensitive || got.Claim != f.Claim {
		t.Fatalf("incorrect classification: %+v", got)
	}
}

func TestRangesWithDifferentBlobIDsCannotCompleteOneFile(t *testing.T) {
	windows := []window{
		{Path: "app.go", Revision: "head", BlobSHA: "one", Start: 1, End: 2, Total: 4},
		{Path: "app.go", Revision: "head", BlobSHA: "two", Start: 3, End: 4, Total: 4},
	}
	if coversFile(windows, "app.go", "head") {
		t.Fatal("merged mismatched blob receipts")
	}
}

func TestScopeNotesAndUnresolvedQuestions(t *testing.T) {
	files := []changedFile{{Path: "app.go"}}
	parse := func(raw string) ([]gap, error) {
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			t.Fatal(err)
		}
		return assessmentGaps(files, items, false)
	}
	gaps, err := parse(`[{"kind":"static_review"},{"kind":"pr_scope"},{"kind":"missing_evidence","path":"app.go","question":"Which component verifies ownership?"}]`)
	if err != nil || len(gaps) != 1 || gaps[0].Path != "app.go" || strings.Contains(gaps[0].Reason, "ownership") {
		t.Fatalf("unexpected public gap: %+v %v", gaps, err)
	}
	gaps, err = assessmentGaps(files, []json.RawMessage{
		json.RawMessage(`{"kind":"missing_evidence","path":"app.go","question":"Which component verifies ownership?"}`),
		json.RawMessage(`{"kind":"missing_evidence","path":"app.go","question":"Is password=sample-fixture-value deployed?"}`),
	}, true)
	if err != nil || len(gaps) != 2 || gaps[0].Reason != "Which component verifies ownership?" || strings.Contains(gaps[1].Reason, "sample-fixture-value") {
		t.Fatalf("unexpected file-review questions: %+v %v", gaps, err)
	}
	for _, raw := range []string{
		`[{"kind":"unknown"}]`,
		`[{"kind":"missing_evidence","path":"app.go"}]`,
		`[{"kind":"missing_evidence","path":"foreign.go","question":"missing caller"}]`,
		`[{"kind":"pr_scope","question":"missing evidence"}]`,
		`[{"kind":"static_review","unknown":"missing evidence"}]`,
	} {
		if _, err := parse(raw); err == nil {
			t.Errorf("accepted malformed limitation %s", raw)
		}
	}
}

func TestFileFindingRequiresTargetAndPinnedRevision(t *testing.T) {
	input := reviewRequest{file: &fileReviewRequest{Path: "target.go"}, HeadSHA: "pinned"}
	f := finding{Severity: "warning", Path: "target.go", Line: 1, Evidence: "return qty", Claim: "Quantity is unchecked", Suggestion: "Validate the range", Confidence: .9}
	for _, tc := range []struct {
		path, revision, side string
		want                 bool
	}{
		{"target.go", "pinned", "", true}, {"target.go", "pinned", "RIGHT", true}, {"target.go", "pinned", "LEFT", false},
		{"support.go", "pinned", "", false}, {"target.go", "other", "", false},
	} {
		f.Path, f.Side = tc.path, tc.side
		w := window{Path: tc.path, Revision: tc.revision, Start: 1, End: 1, Text: "return qty"}
		got, ok := verifiedFinding(input, []window{w}, f)
		if ok != tc.want || (ok && got.Side != "") {
			t.Errorf("unexpected verification for %+v: %+v, %v", tc, got, ok)
		}
	}
	if input.admitsRevision("") || input.admitsRevision("main") {
		t.Fatal("file review admitted an unpinned read")
	}
}

func TestFileReviewRejectsNonBranchSelectorsAndUnsafePaths(t *testing.T) {
	for _, branch := range []string{"refs/tags/v1", "main~1", "../main", "a//b", "main\n", "a.lock/test", "-bad"} {
		if (fileReviewRequest{Owner: "o", Repo: "r", Path: "pkg/file.go", Branch: branch}).valid() {
			t.Errorf("accepted %q", branch)
		}
	}
	for _, path := range []string{"../file.go", "/file.go", "bad\tpath"} {
		if (fileReviewRequest{Owner: "o", Repo: "r", Path: path}).valid() {
			t.Errorf("accepted %q", path)
		}
	}
	if !(fileReviewRequest{Owner: "o", Repo: "r", Path: "pkg/file.go", Branch: "release/v1"}).valid() {
		t.Fatal("rejected nested branch")
	}
}

func TestEmptyPasswordEvidencePreservesMeaning(t *testing.T) {
	line := "spring.datasource.password="
	input := reviewRequest{HeadSHA: "head", file: &fileReviewRequest{Path: "application.properties"}}
	f := finding{Severity: "warning", Path: input.file.Path, Line: 1, Claim: "A hardcoded password is exposed", Evidence: line, Suggestion: "Rotate password", Sensitive: true}
	got, ok := verifiedFinding(input, []window{{Revision: "head", Path: f.Path, Start: 1, End: 1, Text: line}}, f)
	if !ok || got.Sensitive || got.Evidence != line || !strings.Contains(got.Claim, "empty") || strings.Contains(strings.ToLower(got.Suggestion), "rotate") {
		t.Fatalf("empty assignment misrepresented: %+v", got)
	}
}
