package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

func TestPublicNPMComparison(t *testing.T) {
	const decl = `{"dependencies":{"is-number":"7.0.0"}}`
	const lock = `{"lockfileVersion":3,"packages":{"":{"dependencies":{"is-number":"7.0.0"}},"node_modules/is-number":{"version":"7.0.0"}}}`
	expanded := strings.Replace(decl, `"is-number":`, `"left-pad":"1.3.0","is-number":`, 1)
	synced := strings.Replace(strings.Replace(lock, decl, expanded, 1), `"node_modules/is-number":`, `"node_modules/left-pad":{"version":"1.3.0"},"node_modules/is-number":`, 1)
	module := func(declaration, packageLock, shrinkwrap string) map[string]string {
		files := map[string]string{"package.json": declaration, "package-lock.json": packageLock}
		if shrinkwrap != "" {
			files["npm-shrinkwrap.json"] = shrinkwrap
		}
		return files
	}
	rangeDecl := strings.Replace(decl, "7.0.0", "^7.0.0", 1)
	rangeLock := strings.Replace(lock, decl, rangeDecl, 1)
	bumped := strings.Replace(rangeLock, `"version":"7.0.0"`, `"version":"7.1.0"`, 1)
	original := module(decl, lock, "")
	updated := module(expanded, synced, "")
	for _, tc := range []struct {
		name       string
		base, head map[string]string
		stale      bool
		declReads  int
	}{
		{"new module with stale lock", nil, module(expanded, lock, ""), true, 1},
		{"existing module with stale lock", original, module(expanded, lock, ""), true, 2},
		{"synchronized", original, updated, false, 2},
		{"metadata only", original, module(strings.Replace(decl, "{", `{"name":"renamed",`, 1), lock, ""), false, 2},
		{"unchanged", original, original, false, 0},
		{"lock alone drops declared dependency", updated, module(expanded, lock, ""), true, 2},
		{"valid lock-only update", module(rangeDecl, rangeLock, ""), module(rangeDecl, bumped, ""), false, 2},
		{"stale shrinkwrap alongside synchronized lock", module(decl, lock, lock), module(expanded, synced, lock), true, 2},
		{"synchronized shrinkwrap alongside stale lock", module(decl, lock, lock), module(expanded, lock, synced), false, 2},
		{"removed shrinkwrap exposes stale lock", module(expanded, lock, synced), module(expanded, lock, ""), true, 2},
		{"valid shrinkwrap removal", module(expanded, synced, synced), updated, false, 2},
		{"added shrinkwrap supersedes lock", updated, module(expanded, synced, lock), true, 2},
		{"only inactive lock changed", module(expanded, synced, synced), module(expanded, lock, synced), false, 0},
	} {
		for _, operation := range []string{comparisonCapability, reviewCapability} {
			if operation == reviewCapability && tc.name == "unchanged" {
				continue // No changed artifact to review in a PR.
			}
			t.Run(tc.name+"/"+operation, func(t *testing.T) {
				head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
				profile := profileIdentity{ID: "p", Version: "v", Repository: "org/repo", RepositoryID: 7}
				caps := fixtureCapabilities()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/capabilities" {
						_ = json.NewEncoder(w).Encode(caps)
						return
					}
					if r.URL.Path == "/health" {
						return
					}
					params := map[string]any{}
					_ = json.NewDecoder(r.Body).Decode(&params)
					sha, _ := params["source_commit_sha"].(string)
					d := map[string]any{"profile_id": "p", "profile_version": "v", "repository": "org/repo", "repository_id": 7, "source_commit_sha": sha}
					files := maps.Clone(tc.base)
					if sha == head {
						files = maps.Clone(tc.head)
					}
					if files == nil {
						files = map[string]string{}
					}
					files["other/package.json"], files["other/package-lock.json"] = decl, lock
					blob := func(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content)))[:40] }
					switch r.URL.Path {
					case "/profiles":
						d = map[string]any{"profiles": []profileIdentity{profile}}
					case "/resolve":
						d["ref"] = ""
					case "/pr":
						changes := []map[string]string{}
						for _, name := range []string{"package.json", "package-lock.json", "npm-shrinkwrap.json"} {
							if tc.base[name] != tc.head[name] {
								changes = append(changes, map[string]string{"path": name})
							}
						}
						d["merge_base_sha"], d["files"] = base, changes
						d["raw_returned_offset"], d["raw_returned_count"], d["upstream_changed_files"] = 0, len(changes), len(changes)
						d["pull_request"] = map[string]any{"number": 3, "head_sha": head, "base_repository": profile.Repository, "base_repository_id": profile.RepositoryID}
					case "/inventory":
						entries := []scanFile{}
						for _, name := range slices.Sorted(maps.Keys(files)) {
							entries = append(entries, scanFile{Path: name, BlobSHA: blob(files[name]), Mode: "100644"})
						}
						d["entries"], d["total_matches"], d["returned_count"], d["path_prefix"] = entries, len(entries), len(entries), "."
					case "/read":
						name := params["path"].(string)
						if name == "other/package.json" || (operation == reviewCapability && strings.HasPrefix(name, "other/")) {
							t.Errorf("unexpected read of unchanged sibling %s", name)
						}
						content, ok := files[name]
						if !ok || params["expected_blob_sha"] != blob(content) {
							t.Error("unexpected or unpinned read")
						}
						d["path"], d["blob_sha"], d["content_text"], d["size_bytes"], d["content_sha256"] = name, blob(content), content, len(content), fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
					case "/advisories":
						content := params["manifest_text"].(string)
						if manifestType(params["manifest_path"].(string)) != "package-lock.json" || (content != lock && content != synced && content != rangeLock && content != bumped) {
							t.Error("unexpected advisory input")
						}
						rows := []componentCheck{{Ecosystem: "npm", Component: "is-number", Version: "7.0.0", AdvisoryIDs: []string{}}}
						if content == bumped {
							rows[0].Version = "7.1.0"
						}
						if content == synced {
							rows = append(rows, componentCheck{Ecosystem: "npm", Component: "left-pad", Version: "1.3.0", AdvisoryIDs: []string{}})
						}
						d = map[string]any{"manifest_path": params["manifest_path"], "source": "fixture", "components_checked": len(rows), "checked_components": rows, "component_inventory_complete": true, "complete": true, "advisory_checks_complete": true, "transitive_included": true, "findings": []any{}}
					default:
						t.Errorf("unexpected endpoint %s", r.URL.Path)
					}
					_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: d})
				}))
				t.Cleanup(server.Close)
				a, _ := managedFixture(t, server.URL, caps, "")
				request := reviewRequest{Owner: "org", Repo: "repo", HeadSHA: head, BaseSHA: base}
				if operation == reviewCapability {
					request.PullNumber = 3
				}
				out := invokeFixture(t, a, operation, request)
				for pass := 0; pass < 4 && out.ResumeID != ""; pass++ {
					out = invokeFixture(t, a, operation, reviewRequest{ResumeID: out.ResumeID})
				}
				if out.Counts["declaration_read"] != tc.declReads || out.ResumeID != "" || len(out.Manifests) == 0 || out.Manifests[0].CheckedComponents[0].Component != "is-number" {
					t.Fatalf("declaration reads or retained receipts: %+v", out)
				}
				if tc.stale {
					if out.Coverage != "partial" || len(out.Gaps) != 1 || out.Gaps[0].Path != "package.json" || (!strings.Contains(out.Gaps[0].Reason, "left-pad") || !strings.Contains(out.Gaps[0].Reason, head)) {
						t.Fatalf("missing specific structured gap: %+v", out)
					}
				} else if out.Coverage != "complete" || len(out.Gaps) > 0 {
					t.Fatalf("false coverage gap: %+v", out)
				}
			})
		}
	}
}

func TestComparisonKeepsLockEvidenceAcrossInventoryPasses(t *testing.T) {
	const lock = `{"lockfileVersion":3,"packages":{"":{"dependencies":{"pkg":"1.0.0"}},"node_modules/pkg":{"version":"1.0.0"}}}`
	const decl = `{"dependencies":{"pkg":"1.0.0"}}`
	scan := repositoryScan{Operation: comparisonCapability, ComparisonSHA: "base", RawReceipts: map[string]json.RawMessage{}, Revisions: []revisionScan{
		{SHA: "head", Done: true, Files: []scanFile{{Path: "package-lock.json", BlobSHA: "lock", Mode: "100644", Disposition: "pending"}, {Path: "package.json", BlobSHA: "decl", Mode: "100644", Disposition: "outside_artifact_scope"}}},
		{SHA: "base"},
	}}
	p := newDependencyPass(&scan, nil)
	key := receiptKey("head", "package-lock.json")
	p.reads[key] = verifiedManifest{text: lock, blob: "lock"}
	p.checking[key] = true
	raw := []byte(`{"manifest_path":"package-lock.json","source":"fixture","components_checked":1,"checked_components":[{"component":"pkg","ecosystem":"npm","version":"1.0.0","advisory_ids":[]}],"complete":true,"advisory_checks_complete":true,"transitive_included":true,"findings":[]}`)
	if err := p.acceptAdvisory(key, raw); err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(scan)
	if err != nil {
		t.Fatal(err)
	}
	var resumed repositoryScan
	if err := json.Unmarshal(stored, &resumed); err != nil {
		t.Fatal(err)
	}
	resumed.Revisions[1].Done = true
	if !resumed.admitNPMCompanions() || resumed.Revisions[0].Files[1].Disposition != "pending" {
		t.Fatal("saved declaration was not admitted when base inventory finished")
	}
	entry := &resumed.Revisions[0].Files[1]
	entry.NPMRequirements, entry.NPMNames = npmDeclarationEvidence(decl)
	entry.Disposition = "declaration_read"
	if out := resumed.report(); out.Coverage != "complete" || len(out.Manifests) != 1 {
		t.Fatalf("lost verified lock evidence: %+v", out)
	}
}
