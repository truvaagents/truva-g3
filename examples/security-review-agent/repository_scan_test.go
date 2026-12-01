package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type fixtureScanStore struct {
	data []byte
}

func (*fixtureScanStore) acquire(context.Context, string, string, time.Duration) error { return nil }
func (*fixtureScanStore) release(context.Context, string, string)                      {}
func (s *fixtureScanStore) load(_ context.Context, id string) (*repositoryScan, error) {
	var value repositoryScan
	if json.Unmarshal(s.data, &value) != nil || value.ID != id {
		return nil, errScanMissing
	}
	return &value, nil
}
func (s *fixtureScanStore) save(_ context.Context, _, _ string, scan *repositoryScan) error {
	data, err := json.Marshal(scan)
	s.data = data
	return err
}

func decodeRepositoryFixture(t *testing.T, w *httptest.ResponseRecorder) repositoryReport {
	t.Helper()
	var response struct {
		Success bool
		Data    repositoryReport
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || !response.Success {
		t.Fatalf("unexpected repository response %d: %s", w.Code, w.Body.String())
	}
	return response.Data
}

func TestRedisScanStorePersistsAcrossInstancesAndRejectsCompetingOwner(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := redisScanStore{client: client, prefix: "fixture", ttl: time.Minute}
	next := redisScanStore{client: client, prefix: "fixture", ttl: time.Minute}
	ctx := t.Context()
	if err := store.acquire(ctx, "scan", "first", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := next.acquire(ctx, "scan", "second", time.Second); !errors.Is(err, errScanBusy) {
		t.Fatalf("competing claim: %v", err)
	}
	state := &repositoryScan{ID: "scan", SHA: strings.Repeat("a", 40)}
	if err := store.save(ctx, "scan", "first", state); err != nil {
		t.Fatal(err)
	}
	store.release(ctx, "scan", "first")
	if err := next.acquire(ctx, "scan", "second", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.save(ctx, "scan", "first", state); !errors.Is(err, errScanStore) {
		t.Fatalf("stale save: %v", err)
	}
	got, err := next.load(ctx, "scan")
	if err != nil || got.SHA != state.SHA {
		t.Fatalf("lost saved revision: %+v %v", got, err)
	}
	server.FastForward(time.Minute)
	if _, err := next.load(ctx, "scan"); !errors.Is(err, errScanMissing) {
		t.Fatalf("expired scan: %v", err)
	}
}

func TestSourceResumeUsesVerifiedRangesAndOriginalSelector(t *testing.T) {
	input := reviewRequest{ProfileID: "profile", HeadSHA: "head", repositoryBatch: map[string]string{"a.go": "blob"}, ChangedFiles: []changedFile{{Path: "a.go"}}}
	key := navigationQuery{capability: "search_repository_text", revision: "head", path: "module", pattern: "*.go", query: "lookup", caseSensitive: true}
	cursor := pageCursor{"module/a.go", 12}
	history := navigationHistory{key: {pageCursor{}: {next: cursor}}}
	first := checkpointSource(input, []window{{Path: "a.go", Start: 1, End: 5, Total: 8}}, history)
	if first == nil || first.NextLine["a.go"] != 6 || len(first.Pages) != 1 {
		t.Fatalf("lost pending evidence: %+v", first)
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &input.recovery); err != nil {
		t.Fatal(err)
	}
	steps := input.recovery.plan(input)
	if len(steps) != 2 {
		t.Fatalf("resume steps: %+v", steps)
	}
	params := steps[1].Metadata["parameters"].(map[string]any)
	if params["source_commit_sha"] != "head" || params["path_prefix"] != "module" || params["name_pattern"] != "*.go" || params["case_sensitive"] != true || params["after_path"] != cursor.position || params["after_line"] != cursor.line {
		t.Fatalf("lost selector: %v", params)
	}
	next := checkpointSource(input, []window{{Path: "a.go", Start: 6, End: 8, Total: 8}}, navigationHistory{key: {cursor: {complete: true}}})
	if next != nil {
		t.Fatalf("completed work still pending: %+v", next)
	}
}

func TestSearchSkipPreservesFileCoverageAcrossResume(t *testing.T) {
	input := reviewRequest{HeadSHA: "head", repositoryBatch: map[string]string{"a.go": "blob", "b.py": "blob"}, ChangedFiles: []changedFile{{Path: "a.go"}, {Path: "b.py"}}}
	key := navigationQuery{capability: "search_repository_text", revision: input.HeadSHA, path: ".", query: "lookup"}
	scan := repositoryScan{Scope: "source", InventoryDone: true, Files: []scanFile{
		{Path: "a.go", Disposition: "pending"}, {Path: "b.py", Disposition: "pending"},
	}}
	group := []int{0, 1}
	first := checkpointSource(input, []window{{Path: "a.go", Start: 1, End: 3, Total: 3}}, navigationHistory{key: {{}: {complete: true, skipped: 1}}})
	if first == nil || first.NextLine["b.py"] != 1 || !first.TerminalNavigationGap {
		t.Fatalf("missing saved read or navigation limitation: %+v", first)
	}
	if err := acceptSourceGroup(&scan, input, reviewResult{recovery: first}, group); err != nil {
		t.Fatal(err)
	}
	if report := scan.report(); len(report.Gaps) != 1 || report.Gaps[0].Path != navigationGapPath || report.Counts["pending"] != 2 {
		t.Fatalf("pending report lost its search limitation: %+v", report)
	}
	// This also exercises the saved TerminalNavigationGap field used by existing scans.
	raw, err := json.Marshal(scan.Recovery)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &input.recovery); err != nil {
		t.Fatal(err)
	}
	last := checkpointSource(input, []window{{Path: "b.py", Start: 1, End: 3, Total: 3}}, nil)
	if err := acceptSourceGroup(&scan, input, reviewResult{recovery: last}, group); err != nil {
		t.Fatal(err)
	}
	report := scan.report()
	if report.Coverage != "partial" || len(report.Gaps) != 1 || report.Counts["reviewed"] != 2 || report.Counts["partial"] != 0 || report.ResumeID != "" {
		t.Fatalf("search skip was duplicated or assigned to a verified file: %+v", report)
	}
}

func TestDeclarationNeedsModuleLocalDependencyEvidence(t *testing.T) {
	scan := repositoryScan{Scope: "dependencies", InventoryDone: true, Files: []scanFile{{Path: "app/package.json", Kind: "source", Disposition: "skipped"}}}
	if r := scan.report(); r.Coverage != "partial" || r.Counts["partial"] != 1 || len(r.Gaps) != 2 {
		t.Fatalf("unsupported declaration presented as covered: %+v", r)
	}
	scan.Manifests = []scanManifest{{Path: "other/package-lock.json", Checked: new(1), Complete: true}}
	if r := scan.report(); r.Coverage != "partial" {
		t.Fatal("unrelated lockfile satisfied dependency coverage")
	}
	scan.Manifests[0].Path = "app/package-lock.json"
	if r := scan.report(); r.Coverage != "complete" || scan.Files[0].Disposition != "skipped" {
		t.Fatalf("module evidence lost or checkpoint mutated: %+v", r)
	}
}
