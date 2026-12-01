package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type fixtureModel struct {
	calls      atomic.Int32
	t          *testing.T
	hiddenPath string
}

func (m *fixtureModel) GenerateResponse(ctx context.Context, prompt string, options *core.AIOptions) (*core.AIResponse, error) {
	n := m.calls.Add(1)
	p := ctx.Value(passKey{}).(*dependencyPass)
	if options != nil && options.ResponseFormat == "json" {
		if !strings.Contains(prompt, "application_review_snapshot") {
			m.t.Error("synthesis did not receive the verified snapshot")
		}
		return &core.AIResponse{Content: `{"summary":"Verified dependency evidence"}`}, nil
	}
	if m.hiddenPath != "" && n == 2 {
		if strings.Contains(prompt, m.hiddenPath) || !strings.Contains(prompt, "if remaining candidate paths are unavailable") {
			m.t.Error("continuation lost the fallback instruction or the fixture path was visible")
		}
		return &core.AIResponse{Content: `{"plan_id":"end-inventory-pass","terminal":true,"steps":[]}`}, nil
	}
	steps := []orchestration.RoutingStep{}
	for index, rev := range p.scan.Revisions {
		if n == 1 {
			steps = append(steps, orchestration.RoutingStep{StepID: fmt.Sprintf("inventory-%d", index), AgentName: repositoryTool, Namespace: "default", Instruction: "Read remaining inventory", Metadata: map[string]any{"capability": "find_repository_files", "parameters": map[string]any{"profile_id": p.scan.Profile.ID, "source_commit_sha": rev.SHA, "cursor": rev.Cursor}}})
		} else {
			for fi, entry := range rev.Files {
				if entry.Disposition != "pending" {
					continue
				}
				file := entry.Path
				if m.hiddenPath != "" && !strings.Contains(prompt, file) {
					m.t.Error("resume prompt lost the saved manifest path")
				}
				readID := fmt.Sprintf("read-%d-%d", index, fi)
				steps = append(steps, orchestration.RoutingStep{StepID: readID, AgentName: repositoryTool, Namespace: "default", Instruction: "Read exact artifact", Metadata: map[string]any{"capability": "read_repository_file", "parameters": map[string]any{"profile_id": p.scan.Profile.ID, "source_commit_sha": rev.SHA, "path": file}}})
				if isManifest(file) {
					steps = append(steps, orchestration.RoutingStep{StepID: "check-" + readID, AgentName: advisoryTool, Namespace: "default", Instruction: "Check exact dependencies", DependsOn: []string{readID}, Metadata: map[string]any{"capability": manifestCheck, "parameters": map[string]any{"manifest_path": file, "manifest_text": "{{" + readID + ".response.data.content_text}}"}}})
				}
			}
		}
	}
	if !strings.Contains(prompt, "dependency-review") || strings.Contains(prompt, "create_pull_request_review") {
		m.t.Error("planning lost skill or admitted catalog")
	}
	raw, err := json.Marshal(orchestration.RoutingPlan{Steps: steps, Terminal: new(n != 1)})
	return &core.AIResponse{Content: string(raw)}, err
}

func TestManagedPublicDependencyOperations(t *testing.T) {
	for _, operation := range []string{repositoryReviewCapability, manifestReviewCapability, reviewCapability, comparisonCapability} {
		t.Run(operation, func(t *testing.T) { exerciseReview(t, operation, false, "") })
	}
	t.Run("PR rename with edits", func(t *testing.T) { exerciseReview(t, reviewCapability, true, "") })
	t.Run("manifest omitted from continuation preview", func(t *testing.T) {
		// An explicit revision comparison has no PR artifact scope to expose the hidden path.
		exerciseReview(t, comparisonCapability, false, "modules/package-lock.json")
	})
}
func exerciseReview(t *testing.T, operation string, renamed bool, hiddenPath string) {
	t.Helper()
	head, base, blob := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	profile := profileIdentity{ID: "p", Version: "v", Repository: "org/repo", RepositoryID: 7}
	manifestText := `<project><dependencies><dependency><groupId>x</groupId><artifactId>y</artifactId><version>1</version></dependency></dependencies></project>` + strings.Repeat(" ", 8192)
	if hiddenPath != "" {
		// A JSON lockfile with insignificant whitespace must reach the tool
		// byte for byte through both discovery and the executor's input checks.
		manifestText = "{\n  \"lockfileVersion\": 3, \"packages\": {}\n}\n"
	}
	var advisoryCalls atomic.Int32
	var inventoryCalls atomic.Int32
	caps := fixtureCapabilities()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			_ = json.NewEncoder(w).Encode(caps)
			return
		}
		if r.URL.Path == "/health" {
			w.WriteHeader(200)
			return
		}
		var params map[string]any
		_ = json.NewDecoder(r.Body).Decode(&params)
		data := map[string]any{"profile_id": profile.ID, "profile_version": profile.Version, "repository": profile.Repository, "repository_id": profile.RepositoryID, "source_commit_sha": params["source_commit_sha"]}
		file, revisionBlob := "pom.xml", blob
		if hiddenPath != "" {
			file = hiddenPath
		}
		if renamed {
			file = "old/pom.xml"
			if params["source_commit_sha"] == head {
				file, revisionBlob = "new/pom.xml", strings.Repeat("d", 40)
			}
		}
		switch r.URL.Path {
		case "/profiles":
			data = map[string]any{"profiles": []profileIdentity{profile}}
		case "/resolve":
			if params["repository"] != profile.Repository {
				t.Error("wrong target identity")
			}
			if params["source_commit_sha"] == nil {
				data["source_commit_sha"], data["ref"] = head, "refs/heads/main"
			} else {
				data["ref"] = ""
			}
		case "/pr":
			if params["metadata_only"] != true {
				t.Error("dependency admission requested unnecessary patch text")
			}
			data["merge_base_sha"] = base
			data["raw_returned_offset"], data["raw_returned_count"], data["upstream_changed_files"] = 0, 1, 1
			data["files"] = []map[string]string{{"path": file, "status": "modified"}}
			data["pull_request"] = map[string]any{"number": 3, "head_sha": head, "base_repository": profile.Repository, "base_repository_id": profile.RepositoryID}
			if renamed {
				data["files"] = []map[string]string{{"path": "new/pom.xml", "previous_path": "old/pom.xml", "status": "renamed"}}
			}
		case "/inventory":
			inventoryCalls.Add(1)
			var entries []scanFile
			if hiddenPath != "" {
				for _, path := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
					entries = append(entries, scanFile{Path: path, BlobSHA: blob, Mode: "100644"})
				}
			}
			entries = append(entries, scanFile{Path: file, BlobSHA: revisionBlob, Mode: "100644"})
			data["path_prefix"], data["entries"], data["returned_count"], data["total_matches"] = ".", entries, len(entries), len(entries)
		case "/read":
			if params["expected_blob_sha"] != revisionBlob || params["path"] != file {
				t.Error("read lost blob binding")
			}
			data["path"], data["blob_sha"], data["content_text"], data["size_bytes"], data["content_sha256"] = file, revisionBlob, manifestText, len(manifestText), fmt.Sprintf("%x", sha256.Sum256([]byte(manifestText)))
		case "/advisories":
			advisoryCalls.Add(1)
			if params["manifest_text"] != manifestText || params["resolve_maven"] != (hiddenPath == "") {
				t.Error("scanner did not receive exact verified text")
			}
			data = map[string]any{"manifest_path": params["manifest_path"], "source": "fixture", "components_checked": 1, "finding_count": 1, "complete": false, "transitive_included": false, "findings": []advisoryFinding{{Component: "x:y", Version: "1", Severity: "HIGH", IDs: []string{"TEST-1"}}}}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: data})
	}))
	t.Cleanup(server.Close)
	a, model := managedFixture(t, server.URL, caps, hiddenPath)
	input := reviewRequest{Owner: "org", Repo: "repo"}
	expected := int32(1)
	switch operation {
	case manifestReviewCapability:
		input.Path = "pom.xml"
	case reviewCapability:
		input.PullNumber = 3
		expected = 2
	case comparisonCapability:
		input.HeadSHA, input.BaseSHA = head, base
		expected = 2
	}
	invoke := func(input reviewRequest) repositoryReport { return invokeFixture(t, a, operation, input) }
	result := invoke(input)
	wantRevision, wantCalls := uint64(1), int32(3)
	if hiddenPath != "" {
		if result.Status != "more_work" || result.ResumeID == "" || result.Counts["pending"] != 2 || advisoryCalls.Load() != 0 {
			t.Fatalf("expected a resumable pass with saved inventory: %+v", result)
		}
		for _, revision := range []string{head, base} {
			if !slices.Contains(result.Gaps, gap{hiddenPath, "Dependency check pending at " + revision + "."}) {
				t.Fatalf("pending manifest missing for %s: %+v", revision, result.Gaps)
			}
		}
		// Poll through the public capability while Maven is cooling down.
		// Expiry must then allow the same pending work to finish.
		setRetryAt := func(retry time.Time) {
			t.Helper()
			id := result.ScanID
			if err := a.scans.acquire(t.Context(), id, "fixture", time.Minute); err != nil {
				t.Fatal(err)
			}
			defer a.scans.release(t.Context(), id, "fixture")
			scan, err := a.scans.load(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			scan.RetryAt = retry
			if err := a.scans.save(t.Context(), id, "fixture", scan); err != nil {
				t.Fatal(err)
			}
		}
		deadline := time.Now().UTC().Add(time.Minute)
		setRetryAt(deadline)
		previousCalls := model.calls.Load()
		polled := invoke(reviewRequest{ResumeID: result.ResumeID})
		if !polled.Reused || polled.RetryAt == nil || !polled.RetryAt.Equal(deadline) || polled.Revision != result.Revision ||
			polled.RequestID != result.RequestID || polled.Summary != result.Summary || polled.SummaryStatus != result.SummaryStatus ||
			polled.SummaryError != result.SummaryError || model.calls.Load() != previousCalls || advisoryCalls.Load() != 0 {
			t.Fatalf("cooldown poll changed the report or dispatched work: %+v", polled)
		}
		setRetryAt(time.Now().UTC().Add(-time.Second))
		firstID := result.RequestID
		result = invoke(reviewRequest{ResumeID: result.ResumeID})
		if result.Reused || result.RequestID == firstID {
			t.Fatal("resumed pass has no distinct managed execution")
		}
		wantRevision, wantCalls = 2, 3
	}
	if (result.SummaryStatus == "ready") != (hiddenPath == "") || result.RequestID == "" || result.Revision != wantRevision || result.ResumeID != "" || result.Coverage != "partial" || inventoryCalls.Load() != expected || advisoryCalls.Load() != expected || model.calls.Load() != wantCalls {
		t.Fatalf("unexpected managed result: %+v calls=%d inventories=%d advisories=%d", result, model.calls.Load(), inventoryCalls.Load(), advisoryCalls.Load())
	}
	saved, err := a.scans.load(t.Context(), result.ScanID)
	if err != nil || saved.RequestID != result.RequestID || len(saved.RawReceipts) != int(expected) {
		t.Fatalf("durable result lost: %v", err)
	}
	if expected == 2 && (len(result.Findings) != 1 || result.Findings[0].Change != "pre_existing") {
		t.Fatal("identical advisory incorrectly classified as introduced")
	}
	if renamed && (len(result.Comparisons) != 1 || result.Comparisons[0].BasePath != "old/pom.xml" || saved.Renames["new/pom.xml"] != "old/pom.xml") {
		t.Fatal("pinned rename was lost in the public result or durable checkpoint")
	}
}

func fixtureCapabilities() []core.Capability {
	return []core.Capability{{Name: "list_repository_profiles", Endpoint: "/profiles"}, {Name: "resolve_repository_revision", Endpoint: "/resolve"}, {Name: "get_pull_request_changes", Endpoint: "/pr"}, {Name: "find_repository_files", Endpoint: "/inventory", Type: core.CapabilityTool}, {Name: "read_repository_file", Endpoint: "/read", Type: core.CapabilityTool, OutputSummary: &core.SchemaSummary{RequiredFields: []core.FieldHint{{Name: "content_text", Type: "string"}}}}, {Name: manifestCheck, Endpoint: "/advisories", Type: core.CapabilityTool}, {Name: "create_pull_request_review", Endpoint: "/write", Type: core.CapabilityTool}}
}

func managedFixture(t *testing.T, endpoint string, caps []core.Capability, hiddenPath string) (*dependencyAgent, *fixtureModel) {
	t.Helper()
	address, _ := url.Parse(endpoint)
	port, _ := strconv.Atoi(address.Port())
	discovery := core.NewMockDiscovery()
	for _, name := range []string{repositoryTool, advisoryTool} {
		if err := discovery.Register(t.Context(), &core.ServiceInfo{ID: name, Name: name, Type: core.ComponentTypeTool, Address: address.Hostname(), Port: port, Health: core.HealthHealthy, Metadata: map[string]any{"namespace": "default"}, Capabilities: caps}); err != nil {
			t.Fatal(err)
		}
	}
	config := orchestration.NewDefaultOrchestratorConfig()
	configureDependencyOrchestration(config)
	raw, err := os.ReadFile("skills/packages/dependencies/dependency-review.json")
	if err != nil {
		t.Fatal(err)
	}
	pack, err := orchestration.DecodeSkillPackageInputJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	ref := orchestration.SkillRef{Namespace: "dependencies", Name: "dependency-review"}
	validator, _ := orchestration.NewDefaultSkillPackageValidator(orchestration.DefaultSkillAuthoringLimits())
	if _, diag, err := validator.Validate(t.Context(), ref, pack); err != nil {
		t.Fatalf("invalid skill %v %+v", err, diag)
	}
	manifest := orchestration.SkillManifest{Ref: orchestration.SkillVersionRef{Ref: ref, Version: 1}, DisplayName: pack.DisplayName, Description: pack.Description, Domains: pack.Domains, PlanningInstructions: pack.PlanningInstructions, ResponseInstructions: pack.ResponseInstructions, ToolHints: pack.ToolHints}
	manifest.Ref.ManifestHash, err = orchestration.ComputeSkillManifestHash(manifest)
	if err != nil {
		t.Fatal(err)
	}
	orchestration.WithSkills(orchestration.SkillConfig{Enabled: true, Bindings: []orchestration.SkillBinding{{Namespace: ref.Namespace, Name: ref.Name, Version: "published", Required: true, Activation: orchestration.SkillActivationAlways}}})(config)
	orchestration.WithSkillRegistry(localSkill{manifest})(config)
	model := &fixtureModel{t: t, hiddenPath: hiddenPath}
	a := newDependencyAgent()
	a.Discovery = discovery
	a.reads = readDiscovery{Discovery: discovery, namespace: "default"}
	store := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: store.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	a.scans = redisScanStore{client: client, prefix: "test", ttl: time.Hour}
	orch, err := orchestration.CreateResolvedOrchestrator(config, orchestration.OrchestratorDependencies{Discovery: a.reads, AIClient: dependencySummaryClient{model}, ResultProcessor: dependencySummaryProcessor{orchestration.NewStructuralTrimmer(config.ResultTrim.PreserveKeys, nil)}, AgentInputProcessor: reviewScope{}, PipelineHooks: []core.PipelineHook{reviewScope{}}})
	if err != nil {
		t.Fatal(err)
	}
	orch.SetCapabilityProvider(reviewCapabilityCatalog{discovery: a.reads})
	if err := orch.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { orch.Stop() })
	a.orchestrator, a.lifetime = orch, t.Context()
	return a, model
}

func invokeFixture(t *testing.T, a *dependencyAgent, operation string, input reviewRequest) repositoryReport {
	t.Helper()
	body, _ := json.Marshal(input)
	writer := httptest.NewRecorder()
	a.serveReview(writer, httptest.NewRequestWithContext(t.Context(), "POST", "/review", strings.NewReader(string(body))), operation)
	var result struct {
		Success bool
		Data    repositoryReport
	}
	if err := json.Unmarshal(writer.Body.Bytes(), &result); err != nil || writer.Code != 200 || !result.Success {
		t.Fatalf("unexpected response: %s (%v)", writer.Body.String(), err)
	}
	return result.Data
}
