package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

func TestThrottleRetainsWorkWithoutNoProgressPenalty(t *testing.T) {
	scan := &repositoryScan{ID: "scan", NoProgress: 2, Revisions: []revisionScan{{SHA: "head", Done: true,
		Files: []scanFile{{Path: "pom.xml", Disposition: "pending"}}}}}
	pass := newDependencyPass(scan, func() error { return nil })
	ended := time.Date(2026, time.November, 22, 12, 0, 0, 0, time.UTC)
	problem, err := json.Marshal(core.ToolError{Category: core.CategoryRateLimit, Code: "MAVEN_METADATA_RATE_LIMITED",
		Details: map[string]string{"retry_after": "48h"}})
	if err != nil {
		t.Fatal(err)
	}
	pass.recordStep(orchestration.RoutingStep{StepID: "check"}, orchestration.StepResult{ToolError: problem, EndTime: ended})
	if pass.err != nil || !pass.deferred {
		t.Fatalf("throttle was not recorded as deferred work: %v", pass.err)
	}
	scan.finishPass(pass.before, pass.deferred)
	cache := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := redisScanStore{client: client, prefix: "test", ttl: 7 * 24 * time.Hour}
	if err := store.acquire(t.Context(), scan.ID, "owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.save(t.Context(), scan.ID, "owner", scan); err != nil {
		t.Fatal(err)
	}
	restarted := redisScanStore{client: client, prefix: "test", ttl: store.ttl}
	saved, err := restarted.load(t.Context(), scan.ID)
	if err != nil {
		t.Fatal(err)
	}
	saved.finishPass(saved.progress(), true)
	report := saved.report()
	if saved.NoProgress != 2 || report.ResumeID != "scan" || report.Counts["pending"] != 1 ||
		report.RetryAt == nil || !report.RetryAt.Equal(ended.Add(48*time.Hour)) {
		t.Fatalf("unexpected pending report: %+v, no-progress count %d", report, saved.NoProgress)
	}
}

func TestManifestReadOverrideAcceptsBoundedEscapedReceipt(t *testing.T) {
	text := strings.Repeat("\"", (1<<20)+4096)
	sha, blob := strings.Repeat("a", 40), strings.Repeat("b", 40)
	profile := profileIdentity{ID: "p", Version: "v", Repository: "org/repo", RepositoryID: 1}
	scan := &repositoryScan{Profile: profile, Limits: scanLimits{ManifestBytes: 4 << 20},
		Revisions: []revisionScan{{SHA: sha, Done: true, Files: []scanFile{{Path: "package-lock.json", BlobSHA: blob, Disposition: "pending"}}}}}
	pass := newDependencyPass(scan, func() error { return nil })
	raw, _ := json.Marshal(map[string]any{
		"profile_id": profile.ID, "profile_version": profile.Version, "repository": profile.Repository, "repository_id": profile.RepositoryID,
		"source_commit_sha": sha, "path": "package-lock.json", "blob_sha": blob,
		"content_text": text, "size_bytes": len(text), "content_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(text))),
	})
	if len(raw) <= 2<<20 {
		t.Fatal("fixture did not cross the previous encoded receipt limit")
	}
	if err := pass.acceptRead(&scan.Revisions[0], "package-lock.json", raw); err != nil {
		t.Fatal(err)
	}
	if pass.reads[receiptKey(sha, "package-lock.json")].text != text {
		t.Fatal("complete decoded manifest did not survive read admission")
	}
	scan.Limits.ManifestBytes = 1 << 20
	pass = newDependencyPass(scan, func() error { return nil })
	if err := pass.acceptRead(&scan.Revisions[0], "package-lock.json", raw); err != nil || len(pass.reads) != 0 ||
		scan.Revisions[0].Files[0].Disposition != "partial" {
		t.Fatalf("oversized file was admitted or lost its coverage gap: %v", err)
	}
}

func TestComparisonRequiresCheckedOrProvenAbsentBaseline(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	checked := 1
	m := manifestReceipt{SHA: head, advisoryReceipt: advisoryReceipt{Path: "pom.xml", Complete: true, Checked: &checked, Findings: []advisoryFinding{{Component: "g:a", IDs: []string{"TEST-1"}}}}}
	scan := repositoryScan{ComparisonSHA: base, Revisions: []revisionScan{{SHA: head, Done: true}, {SHA: base}}, Manifests: []manifestReceipt{m}}
	findings, _ := compareReceipts(&scan, nil)
	if findings[0].Change != "comparison_incomplete" {
		t.Fatal("missing baseline treated as new vulnerability")
	}
	scan.Revisions[1].Done = true
	findings, pairs := compareReceipts(&scan, nil)
	if findings[0].Change != "introduced" || len(pairs[0].Base) == 0 {
		t.Fatal("verified absent manifest not handled")
	}
	scan.Revisions[1].Limited = true
	findings, _ = compareReceipts(&scan, nil)
	if findings[0].Change != "comparison_incomplete" {
		t.Fatal("filtered inventory established absence")
	}
}

func TestScopedAdvisoryDeltaWithIncompleteDependencyGraph(t *testing.T) {
	head, base := "head", "base"
	fixture := advisoryFinding{Component: "example:library", Ecosystem: "Maven", Version: "1", IDs: []string{"TEST-1"}}
	for _, scenario := range []struct {
		name, want  string
		headMatches bool
		ledger      []componentCheck
		skipped     []map[string]string
	}{
		{"introduced", "introduced", true, []componentCheck{{Component: fixture.Component, Ecosystem: fixture.Ecosystem, Version: "2"}}, nil},
		{"resolved", "resolved", false, []componentCheck{{Component: fixture.Component, Ecosystem: fixture.Ecosystem, Version: "2"}}, nil},
		{"legacy receipt", "comparison_incomplete", true, nil, nil},
		{"unchecked head copy", "comparison_incomplete", false, []componentCheck{{Component: fixture.Component, Ecosystem: fixture.Ecosystem, Version: "2"}}, []map[string]string{{"name": fixture.Component}}},
		{"unchecked base copy", "comparison_incomplete", true, []componentCheck{{Component: fixture.Component, Ecosystem: fixture.Ecosystem, Version: "2"}}, []map[string]string{{"name": fixture.Component}}},
		{"unrelated skip", "resolved", false, []componentCheck{{Component: fixture.Component, Ecosystem: fixture.Ecosystem, Version: "2"}}, []map[string]string{{"name": "example:other"}}},
		{"known match with a skipped copy", "pre_existing", true, []componentCheck{{Component: fixture.Component, Ecosystem: fixture.Ecosystem, Version: "1", AdvisoryIDs: fixture.IDs}}, []map[string]string{{"name": fixture.Component}}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			match := advisoryReceipt{Path: "pom.xml", Findings: []advisoryFinding{fixture}}
			noMatch := advisoryReceipt{Path: "pom.xml", CheckedComponents: scenario.ledger, Skipped: scenario.skipped}
			if !scenario.headMatches {
				match, noMatch = noMatch, match
			}
			scan := repositoryScan{ComparisonSHA: base, Revisions: []revisionScan{{SHA: head}, {SHA: base}}, Manifests: []manifestReceipt{
				{SHA: head, advisoryReceipt: match}, {SHA: base, advisoryReceipt: noMatch},
			}}
			findings, pairs := compareReceipts(&scan, nil)
			if len(findings) != 1 || findings[0].Change != scenario.want || pairs[0].Counts[scenario.want] != 1 {
				t.Fatalf("wrong component comparison: %+v %+v", findings, pairs)
			}
		})
	}
}

func TestDurableScanLeaseAndNoProgress(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := redisScanStore{client: client, prefix: "test", ttl: time.Minute}
	ctx := t.Context()
	scan := &repositoryScan{ID: strings.Repeat("c", 64), Revisions: []revisionScan{{SHA: strings.Repeat("a", 40)}}}
	if err := store.acquire(ctx, scan.ID, "first", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.save(ctx, scan.ID, "other", scan); err == nil {
		t.Fatal("nonowner replaced progress")
	}
	if err := store.save(ctx, scan.ID, "first", scan); err != nil {
		t.Fatal(err)
	}
	restarted := redisScanStore{client: client, prefix: "test", ttl: time.Minute}
	loaded, err := restarted.load(ctx, scan.ID)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		loaded.finishPass(loaded.progress(), false)
	}
	if loaded.report().Status != "blocked" || loaded.report().ResumeID != "" {
		t.Fatal("stalled scan can resume indefinitely")
	}
	server.FastForward(2 * time.Second)
	if err := restarted.acquire(ctx, scan.ID, "second", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.save(ctx, scan.ID, "first", scan); err == nil {
		t.Fatal("expired lease replaced newer owner")
	}
}

func TestLargeInventoryStopsAtConfiguredBound(t *testing.T) {
	scan := &repositoryScan{Profile: profileIdentity{ID: "p", Version: "v", Repository: "org/repo", RepositoryID: 1}, Limits: scanLimits{InventoryFiles: 2}}
	revision := revisionScan{SHA: strings.Repeat("a", 40)}
	pass := newDependencyPass(scan, func() error { return nil })
	raw, _ := json.Marshal(map[string]any{"profile_id": "p", "profile_version": "v", "repository": "org/repo", "repository_id": 1, "source_commit_sha": revision.SHA, "path_prefix": ".", "returned_offset": 0, "returned_count": 3, "total_matches": 3, "entries": []scanFile{{Path: "a/pom.xml", BlobSHA: revision.SHA, Mode: "100644"}, {Path: "b/pom.xml", BlobSHA: revision.SHA, Mode: "100644"}, {Path: "c/pom.xml", BlobSHA: revision.SHA, Mode: "100644"}}})
	if err := pass.acceptInventory(&revision, raw); err != nil {
		t.Fatal(err)
	}
	if len(revision.Files) != 2 || !revision.Limited || !revision.Done {
		t.Fatal("inventory bound not respected")
	}
}

func TestPRDependencyScopePrioritizesChangedModuleAndItsCompanion(t *testing.T) {
	profile := profileIdentity{ID: "p", Version: "v", Repository: "org/repo", RepositoryID: 1}
	scan := &repositoryScan{Profile: profile, PRScope: &dependencyPRScope{Paths: map[string]bool{}, Companions: map[string][]string{}}}
	scan.PRScope.add("z-changed/pom.xml")
	head := strings.Repeat("a", 40)
	blob := strings.Repeat("b", 40)
	revision := revisionScan{SHA: head}
	pass := newDependencyPass(scan, func() error { return nil })
	var entries []scanFile
	for i := range 20 {
		entries = append(entries, scanFile{Path: fmt.Sprintf("other-%02d/pom.xml", i), BlobSHA: blob, Mode: "100644"})
	}
	entries = append(entries, scanFile{Path: "z-changed/bom.json", BlobSHA: blob, Mode: "100644"}, scanFile{Path: "z-changed/pom.xml", BlobSHA: blob, Mode: "100644"})
	for _, page := range []struct{ start, end int }{{0, 20}, {20, len(entries)}} {
		payload := map[string]any{"profile_id": profile.ID, "profile_version": profile.Version, "repository": profile.Repository,
			"repository_id": profile.RepositoryID, "source_commit_sha": head, "path_prefix": ".", "returned_offset": page.start,
			"returned_count": page.end - page.start, "total_matches": len(entries), "entries": entries[page.start:page.end]}
		if page.end < len(entries) {
			payload["has_more"], payload["next_cursor"] = true, "next-page"
		}
		raw, _ := json.Marshal(payload)
		if err := pass.acceptInventory(&revision, raw); err != nil {
			t.Fatal(err)
		}
	}
	if !revision.Done || len(revision.Files) != len(entries) {
		t.Fatal("bounded inventory lost the late changed module")
	}
	for _, f := range revision.Files {
		want := "outside_artifact_scope"
		if strings.HasPrefix(f.Path, "z-changed/") {
			want = "pending"
		}
		if f.Disposition != want {
			t.Fatalf("%s has disposition %q, want %q", f.Path, f.Disposition, want)
		}
	}
}

func TestAdvisoryGraphDigestMustMatchRead(t *testing.T) {
	scan := &repositoryScan{RawReceipts: map[string]json.RawMessage{}}
	pass := newDependencyPass(scan, func() error { return nil })
	key := receiptKey("head", "pom.xml")
	pass.reads[key] = verifiedManifest{digest: "expected"}
	pass.checking[key] = true
	err := pass.acceptAdvisory(key, []byte(`{"manifest_path":"pom.xml","source":"osv","components_checked":1,"finding_count":0,"findings":[],"dependency_graph":{"content_sha256":"tampered","resolved":false}}`))
	if err == nil {
		t.Fatal("accepted graph receipt for different bytes")
	}
}

func TestUnresolvedModuleRemainsVisibleAlongsideCheckedModule(t *testing.T) {
	revision := revisionScan{SHA: "head", Done: true, Files: []scanFile{{Path: "frontend/package.json", Disposition: "skipped"}, {Path: "backend/go.mod", Disposition: "reviewed"}}}
	scan := repositoryScan{Revisions: []revisionScan{revision}, Manifests: []manifestReceipt{{SHA: "head", advisoryReceipt: advisoryReceipt{Path: "backend/go.mod", Complete: true, Transitive: true}}}}
	report := scan.report()
	if report.Coverage != "partial" || len(report.Gaps) != 1 || report.Gaps[0].Path != "frontend/package.json" {
		t.Fatalf("unresolved module hidden by a checked module: %+v", report)
	}
	revision.Files = append(revision.Files, scanFile{Path: "frontend/package-lock.json", Disposition: "pending"})
	if gaps := scan.missingArtifactGaps(revision); len(gaps) != 1 {
		t.Fatal("inventory without a checked receipt established coverage")
	}
}
