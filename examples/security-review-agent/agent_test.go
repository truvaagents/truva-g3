package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type localDiscovery struct {
	core.Discovery
	service  *core.ServiceInfo
	advisory *core.ServiceInfo
}

func (d localDiscovery) Discover(context.Context, core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	if d.advisory != nil {
		return []*core.ServiceInfo{d.service, d.advisory}, nil
	}
	return []*core.ServiceInfo{d.service}, nil
}

func (d localDiscovery) FindService(_ context.Context, name string) ([]*core.ServiceInfo, error) {
	if d.advisory != nil && d.advisory.Name == name {
		return []*core.ServiceInfo{d.advisory}, nil
	}
	if d.service != nil && d.service.Name == name {
		return []*core.ServiceInfo{d.service}, nil
	}
	return nil, nil
}

func (d localDiscovery) FindByCapability(ctx context.Context, _ string) ([]*core.ServiceInfo, error) {
	return d.FindService(ctx, repositoryTool)
}

type localSkill struct{ manifest orchestration.SkillManifest }

func (s localSkill) metadata() orchestration.SkillMetadata {
	return orchestration.SkillMetadata{Ref: s.manifest.Ref.Ref, DisplayName: s.manifest.DisplayName, Description: s.manifest.Description,
		Domains: s.manifest.Domains, PublishedVersion: s.manifest.Ref.Version, Status: orchestration.SkillPublicationPublished}
}

func (s localSkill) ListMetadata(context.Context, orchestration.SkillMetadataFilter) ([]orchestration.SkillMetadata, error) {
	return []orchestration.SkillMetadata{s.metadata()}, nil
}

func (s localSkill) ResolveCandidates(_ context.Context, reqs []orchestration.SkillCandidateRequest) ([]orchestration.SkillCandidate, error) {
	var out []orchestration.SkillCandidate
	for _, req := range reqs {
		out = append(out, orchestration.SkillCandidate{Ref: req.Ref, RequestedVersion: req.RequestedVersion,
			Status: orchestration.SkillCandidateResolved, Metadata: s.metadata(), Resolved: s.manifest.Ref})
	}
	return out, nil
}

func (s localSkill) GetManifest(context.Context, orchestration.SkillVersionRef) (orchestration.SkillManifest, error) {
	return s.manifest, nil
}
func (localSkill) GetResource(context.Context, orchestration.SkillResourceRef) (orchestration.SkillResource, error) {
	return orchestration.SkillResource{}, errors.New("fixture has no resources")
}

type localModel struct {
	recovering bool
	t          *testing.T
	calls      int
	input      reviewRequest
	synthesize func(context.Context) (*core.AIResponse, error)
}

func (m *localModel) GenerateResponse(ctx context.Context, prompt string, options *core.AIOptions) (*core.AIResponse, error) {
	if pass, _ := ctx.Value(repositoryPassKey{}).(*repositoryPass); pass != nil {
		return m.repositoryResponse(ctx, prompt, pass)
	}
	m.calls++
	phase := m.calls
	if m.recovering && phase >= 2 {
		if phase == 2 {
			return &core.AIResponse{Content: `{"terminal":true,"steps":[]}`}, nil
		}
		phase--
	}
	switch phase {
	case 1:
		if !strings.Contains(prompt, "read_repository_file") || strings.Contains(prompt, "create_pull_request_review") {
			m.t.Error("planning catalog must include the discovered read and exclude writes")
		}
		if !strings.Contains(prompt, "Compare access controls") || !strings.Contains(prompt, m.input.ProfileID) {
			m.t.Error("planning lost the required skill or profile")
		}
		revisions := []string{m.input.HeadSHA, m.input.MergeBaseSHA}
		if m.input.file != nil {
			revisions = revisions[:1]
			if !strings.Contains(prompt, "repository_file") || !strings.Contains(prompt, m.input.HeadSHA) || strings.Contains(prompt, `"pull_number":`) || strings.Contains(prompt, "resolve_repository_revision") {
				m.t.Error("file planning requires only the pinned file context and source read catalog")
			}
		} else if m.input.repositoryBatch != nil {
			revisions = revisions[:1]
			if !strings.Contains(prompt, "admitted paths") || !strings.Contains(prompt, "orders.go") {
				m.t.Error("repository planning lost the admitted batch")
			}
		} else if !strings.Contains(prompt, "+example_patch_marker") || strings.Contains(prompt, "patch_base64") {
			m.t.Error("managed planning lost the bound skill or pinned input")
		}
		var steps []orchestration.RoutingStep
		for index, rev := range revisions {
			steps = append(steps, orchestration.RoutingStep{StepID: fmt.Sprintf("step-%d", index+1), AgentName: repositoryTool, Namespace: "default",
				Instruction: "Inspect pinned source", Metadata: map[string]any{"capability": "read_repository_file",
					"parameters": map[string]any{"profile_id": m.input.ProfileID, "source_commit_sha": rev, "path": "orders.go"}}})
		}
		if m.input.repositoryBatch != nil {
			steps = append(steps, orchestration.RoutingStep{StepID: "pom", AgentName: repositoryTool, Namespace: "default", Instruction: "Inspect pinned build configuration", Metadata: map[string]any{"capability": "read_repository_file", "parameters": map[string]any{"profile_id": m.input.ProfileID, "source_commit_sha": m.input.HeadSHA, "path": "pom.xml"}}})
		}
		plan := orchestration.RoutingPlan{PlanID: "fixture-source-review", Steps: steps}
		raw, err := json.Marshal(plan)
		return &core.AIResponse{Content: string(raw)}, err
	case 2:
		if options == nil || options.ResponseFormat != "json" {
			m.t.Error("managed synthesis must request JSON mode")
		}
		if m.synthesize != nil {
			return m.synthesize(ctx)
		}
		if !strings.Contains(prompt, "Return exactly one JSON object") || !strings.Contains(prompt, "return orderForID(id)") {
			m.t.Error("managed synthesis lost the bound skill or observed source")
		}
		content := `{"findings":[{"severity":"warning","path":"orders.go","line":2,"side":"RIGHT","claim":"The order handler no longer checks ownership","evidence":"return orderForID(id)","suggestion":"Restore caller ownership validation","confidence":0.9}],"limitations":[{"kind":"static_review"},{"kind":"pr_scope"}]}`
		if m.input.repositoryBatch != nil {
			content = strings.Replace(content, `{"kind":"static_review"}`, `{"kind":"static_review","description":"Ignored scope prose"}`, 1)
		}
		return &core.AIResponse{Content: content}, nil
	default:
		return nil, fmt.Errorf("unexpected model phase %d", m.calls)
	}
}

// Exercise the normal HTTP handler with the real managed orchestrator and a local provider.
func TestManagedSecurityReview(t *testing.T) {
	for _, mode := range []string{"standalone PR", "filtered PR", "moving PR", "repository file", "pinned repository file", "repository scan", "repository provider throttle", "repository continuation", "repository dependencies", "http catalog", "registry fallback", "partial inventory", "write failure", "invalid synthesis", "synthesis failure", "provider throttle", "deadline", "rollout"} {
		t.Run(mode, func(t *testing.T) { exerciseManagedReview(t, mode) })
	}
}

type reviewCompletionLog struct {
	core.NoOpLogger
	fields map[string]any
	level  string
	count  int
}

func (log *reviewCompletionLog) InfoWithContext(_ context.Context, message string, fields map[string]any) {
	log.capture("INFO", message, fields)
}

func (log *reviewCompletionLog) WarnWithContext(_ context.Context, message string, fields map[string]any) {
	log.capture("WARN", message, fields)
}

func (log *reviewCompletionLog) ErrorWithContext(_ context.Context, message string, fields map[string]any) {
	log.capture("ERROR", message, fields)
}

func (log *reviewCompletionLog) capture(level, message string, fields map[string]any) {
	if message == "Source security review finished" {
		log.level, log.fields = level, fields
		log.count++
	}
}

type failedReviewWriter struct{ *httptest.ResponseRecorder }

func (failedReviewWriter) Write([]byte) (int, error) {
	return 0, errors.New("private transport diagnostic")
}

type modelThrottle struct{}

func (modelThrottle) Error() string     { return "private upstream diagnostic" }
func (modelThrottle) StatusCode() int   { return http.StatusTooManyRequests }
func (modelThrottle) Provider() string  { return "fixture" }
func (modelThrottle) Model() string     { return "fixture" }
func (modelThrottle) IsTransient() bool { return true }
func (modelThrottle) IsRetryable() bool { return true }

func exerciseManagedReview(t *testing.T, mode string) {
	recovering := mode == "repository continuation"
	repositoryMode := mode == "repository dependencies" || mode == "repository scan" || mode == "repository provider throttle" || recovering
	input := reviewRequest{Owner: "owner", Repo: "repo", PullNumber: 5, ProfileID: "fixture-profile", ProfileVersion: "v1",
		HeadSHA: strings.Repeat("a", 40), MergeBaseSHA: strings.Repeat("b", 40), ChangedFiles: []changedFile{{Path: "orders.go", Status: "modified", Patch: []byte("@@ -1 +1 @@\n-old\n+example_patch_marker"), PatchComplete: true}}}
	input.InventoryIncomplete = mode == "partial inventory"
	if mode == "repository file" || mode == "pinned repository file" {
		input.file = &fileReviewRequest{Owner: "owner", Repo: "repo", Path: "orders.go"}
		input.MergeBaseSHA, input.ChangedFiles = "", nil
		if mode == "pinned repository file" {
			input.file.SourceCommitSHA = input.HeadSHA
		}
	}
	var reads, resolutions, inventories, manifests atomic.Int32
	if repositoryMode {
		input.repositoryBatch = map[string]string{"orders.go": strings.Repeat("c", 40)}
		input.MergeBaseSHA = ""
	}
	resumeCaps := []core.Capability{{Name: "read_repository_file_range", Endpoint: "/range", Type: core.CapabilityTool}, {Name: "search_repository_text", Endpoint: "/search", Type: core.CapabilityTool}}
	var pages atomic.Int32
	const pom = "<project/>"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		profile := profileIdentity{ID: input.ProfileID, Version: input.ProfileVersion, Repository: "owner/repo", RepositoryID: 17}
		switch r.URL.Path {
		case "/range", "/search":
			var params map[string]any
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
				t.Error(err)
				return
			}
			data := map[string]any{"repository": profile.Repository, "repository_id": profile.RepositoryID, "profile_id": profile.ID, "profile_version": profile.Version, "source_commit_sha": input.HeadSHA}
			if r.URL.Path == "/range" {
				reads.Add(1)
				if params["start_line"] != float64(2) || params["expected_blob_sha"] != input.repositoryBatch["orders.go"] {
					t.Errorf("incorrect resumed range: %v", params)
				}
				data["path"], data["blob_sha"], data["content_text"] = "orders.go", input.repositoryBatch["orders.go"], "return orderForID(id)"
				data["total_lines"], data["start_line"], data["end_line"] = 2, 2, 2
			} else {
				pages.Add(1)
				if params["after_path"] != "orders.go" || params["after_line"] != float64(1) || params["query"] != "order" || params["name_pattern"] != "*.go" {
					t.Errorf("incorrect resumed search: %v", params)
				}
				data["query"], data["complete"] = "order", true
			}
			_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: data})
			return
		case "/profiles":
			_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: map[string]any{"profiles": []profileIdentity{profile}}})
			return
		case "/changes":
			var params struct {
				ProfileID string `json:"profile_id"`
				Number    int    `json:"pull_request_number"`
				Cursor    string `json:"cursor"`
			}
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil || params.ProfileID != profile.ID || params.Number != input.PullNumber {
				t.Errorf("bad PR selector: %+v %v", params, err)
				return
			}
			resolutions.Add(1)
			page := map[string]any{"profile_id": profile.ID, "profile_version": profile.Version, "repository": profile.Repository, "repository_id": profile.RepositoryID,
				"pull_request":   map[string]any{"base_repository": profile.Repository, "base_repository_id": profile.RepositoryID, "number": params.Number, "head_sha": input.HeadSHA, "base_sha": input.MergeBaseSHA},
				"merge_base_sha": input.MergeBaseSHA, "raw_returned_count": 1, "raw_returned_offset": 0, "upstream_changed_files": 1,
				"files": []pullRequestChange{{Path: "orders.go", Status: "modified", Patch: string(input.ChangedFiles[0].Patch), PatchComplete: true}}}
			if mode == "filtered PR" || mode == "moving PR" {
				page["upstream_changed_files"] = 2
				switch params.Cursor {
				case "":
					page["files"], page["scope_filtered"], page["has_more"], page["next_cursor"] = []pullRequestChange{}, true, true, "page2"
				case "page2":
					page["raw_returned_offset"] = 1
					if mode == "moving PR" {
						page["merge_base_sha"] = strings.Repeat("c", 40)
					}
				default:
					t.Error("unexpected continuation cursor")
				}
			}
			_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: page})
			return
		case "/inventory":
			inventories.Add(1)
			var params map[string]any
			_ = json.NewDecoder(r.Body).Decode(&params)
			if params["source_commit_sha"] != input.HeadSHA || params["name_pattern"] != nil {
				t.Errorf("unexpected inventory selectors: %v", params)
			}
			_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: map[string]any{
				"profile_id": profile.ID, "profile_version": profile.Version, "repository": profile.Repository, "repository_id": profile.RepositoryID,
				"source_commit_sha": input.HeadSHA, "path_prefix": ".", "returned_offset": 0, "returned_count": 2, "total_matches": 2,
				"entries": []scanFile{{Path: "orders.go", Mode: "100644", BlobSHA: input.repositoryBatch["orders.go"]}, {Path: "pom.xml", Mode: "100644", BlobSHA: strings.Repeat("d", 40)}},
			}})
			return
		case "/advisories":
			manifests.Add(1)
			var params map[string]any
			_ = json.NewDecoder(r.Body).Decode(&params)
			if params["manifest_path"] != "pom.xml" || params["manifest_text"] != pom || params["resolve_maven"] != true {
				t.Errorf("bad manifest handoff: %v", params)
			}
			if manifests.Load() == 1 && mode != "repository dependencies" {
				_ = httpJSON(w, 429, core.ToolResponse{Error: &core.ToolError{Code: "RATE_LIMITED", Category: core.CategoryRateLimit, Details: map[string]string{"retry_after": "120"}}})
				return
			}
			_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: map[string]any{"manifest_path": "pom.xml", "source": "fixture", "components_checked": 0, "findings": []any{}}})
			return
		case "/resolve":
			var params map[string]any
			receiptRef, wantSHA := "refs/heads/release/default", ""
			if repositoryMode {
				if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
					t.Error(err)
				}
				ref := ""
				if resolutions.Add(1) == 1 && !recovering {
					ref = "refs/heads/main"
					if params["use_default_branch"] != true || params["source_commit_sha"] != nil {
						t.Errorf("new scan did not resolve the default branch: %v", params)
					}
				} else if params["source_commit_sha"] != input.HeadSHA || params["use_default_branch"] != nil {
					t.Errorf("resume re-resolved the branch: %v", params)
				}
				_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: revisionReceipt{profileIdentity: profile, Ref: ref, SHA: input.HeadSHA}})
				return
			}
			if mode == "pinned repository file" {
				receiptRef, wantSHA = "", input.HeadSHA
			}
			err := json.NewDecoder(r.Body).Decode(&params)
			actualRef, _ := params["ref"].(string)
			actualSHA, _ := params["source_commit_sha"].(string)
			usesDefault, _ := params["use_default_branch"].(bool)
			if err != nil || actualRef != "" || actualSHA != wantSHA || usesDefault != (wantSHA == "") || params["profile_id"] != profile.ID || params["repository"] != profile.Repository {
				t.Error("unexpected revision resolution", params, err)
			}
			resolutions.Add(1)
			_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: revisionReceipt{profileIdentity: profile, Ref: receiptRef, SHA: input.HeadSHA}})
			return
		}
		if r.URL.Path == "/api/capabilities" {
			if mode == "registry fallback" {
				http.NotFound(w, r)
				return
			}
			caps := []core.Capability{{Name: "read_repository_file", Endpoint: "/evidence-read"}, {Name: "create_pull_request_review", Endpoint: "/write"}}
			if repositoryMode {
				caps = append(caps, core.Capability{Name: repositoryInventory, Endpoint: "/inventory"}, core.Capability{Name: manifestCheck, Endpoint: "/advisories"})
			}
			if recovering {
				caps = append(caps, resumeCaps...)
			}
			_ = json.NewEncoder(w).Encode(caps)
			return
		}
		if r.URL.Path != "/evidence-read" {
			http.NotFound(w, r)
			return
		}
		reads.Add(1)
		var params map[string]any
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			t.Error(err)
			return
		}
		if repositoryMode && params["path"] == "pom.xml" {
			_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: map[string]any{
				"profile_id": profile.ID, "profile_version": profile.Version, "repository": profile.Repository, "repository_id": profile.RepositoryID,
				"source_commit_sha": input.HeadSHA, "path": "pom.xml", "blob_sha": strings.Repeat("d", 40), "size_bytes": len(pom),
				"content_text": pom, "content_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(pom))),
			}})
			return
		}
		if repositoryMode && params["expected_blob_sha"] != input.repositoryBatch["orders.go"] {
			t.Errorf("source input lost the inventory blob: %v", params)
		}
		source := "func lookup() Order {\nreturn orderForID(id)\n}\n"
		if params["source_commit_sha"] == input.MergeBaseSHA {
			source = "func lookup() Order {\nreturn orderForOwner(user, id)\n}\n"
		}
		if params["profile_id"] != input.ProfileID || params["max_bytes"] != float64(maxSourceBytes) {
			t.Errorf("repository input missed scope or limit: %v", params)
		}
		if err := httpJSON(w, http.StatusOK, core.ToolResponse{Success: true, Data: map[string]any{
			"profile_id": input.ProfileID, "profile_version": input.ProfileVersion, "repository": "owner/repo", "repository_id": profile.RepositoryID,
			"source_commit_sha": params["source_commit_sha"], "path": params["path"], "content_text": source, "size_bytes": len(source),
			"blob_sha": input.repositoryBatch["orders.go"],
		}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	service := &core.ServiceInfo{ID: "repository-fixture", Name: repositoryTool, Address: address.Hostname(), Port: port, Health: core.HealthHealthy,
		Capabilities: []core.Capability{{Name: "read_repository_file", Endpoint: "/evidence-read", Type: core.CapabilityTool}}}
	service.Capabilities = append(service.Capabilities, core.Capability{Name: "list_repository_profiles", Endpoint: "/profiles"}, core.Capability{Name: "resolve_repository_revision", Endpoint: "/resolve"}, core.Capability{Name: "get_pull_request_changes", Endpoint: "/changes"})
	raw, err := os.ReadFile("skills/packages/security/source-security-review.json")
	if err != nil {
		t.Fatal(err)
	}
	pack, err := orchestration.DecodeSkillPackageInputJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	ref := orchestration.SkillRef{Namespace: "security", Name: "source-security-review"}
	validator, err := orchestration.NewDefaultSkillPackageValidator(orchestration.DefaultSkillAuthoringLimits())
	if err != nil {
		t.Fatal(err)
	}
	if _, diagnostics, err := validator.Validate(t.Context(), ref, pack); err != nil {
		t.Fatalf("skill package cannot be published: %v %+v", err, diagnostics.Errors)
	}
	manifest := orchestration.SkillManifest{Ref: orchestration.SkillVersionRef{Ref: ref, Version: 1}, DisplayName: pack.DisplayName,
		Description: pack.Description, Domains: pack.Domains, Tags: pack.Tags, PlanningInstructions: pack.PlanningInstructions,
		ResponseInstructions: pack.ResponseInstructions, ToolHints: pack.ToolHints}
	manifest.Ref.ManifestHash, err = orchestration.ComputeSkillManifestHash(manifest)
	if err != nil {
		t.Fatal(err)
	}
	config := orchestration.NewDefaultOrchestratorConfig()
	configureSecurityOrchestration(config)
	orchestration.WithSkills(orchestration.SkillConfig{Enabled: true, Bindings: []orchestration.SkillBinding{{Namespace: ref.Namespace, Name: ref.Name, Version: "published", Required: true, Activation: orchestration.SkillActivationAlways}}})(config)
	orchestration.WithSkillRegistry(localSkill{manifest})(config)
	a := newSecurityAgent()
	log := &reviewCompletionLog{}
	a.Logger = log
	a.Discovery = localDiscovery{service: service}
	if recovering {
		service.Capabilities = append(service.Capabilities, resumeCaps...)
	}
	if repositoryMode {
		service.Capabilities = append(service.Capabilities, core.Capability{Name: repositoryInventory, Endpoint: "/inventory"})
		advisory := &core.ServiceInfo{ID: "advisory-fixture", Name: advisoryTool, Address: address.Hostname(), Port: port, Health: core.HealthHealthy,
			Capabilities: []core.Capability{{Name: manifestCheck, Endpoint: "/advisories"}}}
		a.Discovery = localDiscovery{service: service, advisory: advisory}
		a.scans = &fixtureScanStore{}
	}
	model := &localModel{t: t, input: input, recovering: recovering}
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	switch mode {
	case "provider throttle", "repository provider throttle":
		model.synthesize = func(context.Context) (*core.AIResponse, error) {
			return nil, fmt.Errorf("synthesis: %w", modelThrottle{})
		}
	case "synthesis failure":
		model.synthesize = func(context.Context) (*core.AIResponse, error) {
			return nil, errors.New("fixture synthesis unavailable")
		}
	case "invalid synthesis":
		model.synthesize = func(context.Context) (*core.AIResponse, error) {
			return &core.AIResponse{Content: "# Review\n\n```json\n{\"findings\":[],\"limitations\":[]}\n```"}, nil
		}
	case "rollout", "deadline":
		model.synthesize = func(ctx context.Context) (*core.AIResponse, error) {
			close(entered)
			<-ctx.Done()
			close(canceled)
			<-release
			return nil, ctx.Err()
		}
	}
	if mode == "deadline" {
		a.reviewTimeout = time.Second
	}
	lifetime, cancel := context.WithCancelCause(t.Context())
	init := &initializer{agent: a, config: config, client: model, cancelService: cancel}
	terminated := make(chan error, 1)
	go func() { terminated <- init.Start(lifetime) }()
	t.Cleanup(func() { cancel(nil); init.wait() })
	for deadline := time.Now().Add(3 * time.Second); a.currentOrchestrator() == nil; {
		select {
		case err := <-terminated:
			t.Fatalf("initialization failed: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("initializer never became ready")
		}
		time.Sleep(time.Millisecond)
	}
	body, _ := json.Marshal(map[string]any{"data": input})
	ctx, err := core.WithIncomingCall(t.Context(), core.IncomingCall{RequestID: "parent-review", StepID: "security-review"})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := reviewPath
	if mode == "standalone PR" || mode == "filtered PR" || mode == "moving PR" {
		body, _ = json.Marshal(map[string]any{"owner": input.Owner, "repo": input.Repo, "pull_number": input.PullNumber})
	}
	if input.file != nil {
		endpoint = fileReviewPath
		body, _ = json.Marshal(input.file)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	w := httptest.NewRecorder()
	switch mode {
	case "repository dependencies":
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, repositoryReviewPath, strings.NewReader(`{"owner":"owner","repo":"repo","scope":"dependencies"}`))
		a.serveReview(w, req, repositoryReviewCapability)
		full := decodeRepositoryFixture(t, w)
		if full.RequestID == "" || full.ResumeID != "" || len(full.Manifests) != 1 || len(full.Findings) != 0 || full.Counts["partial"] != 1 || full.Counts["skipped"] != 1 || model.calls < 4 || inventories.Load() != 1 || manifests.Load() != 1 {
			t.Fatalf("dependency workflow missed managed work: %+v (model calls %d)", full, model.calls)
		}
		return
	case "repository continuation":
		id := strings.Repeat("d", 64)
		state := repositoryScan{ID: id, CheckpointVersion: 1, Namespace: a.reads.namespace, Owner: "owner", Repo: "repo", Scope: "source", SHA: input.HeadSHA, Branch: "main", Profile: profileIdentity{ID: input.ProfileID, Version: input.ProfileVersion, Repository: "owner/repo", RepositoryID: 17}, InventoryDone: true, Files: []scanFile{{Path: "orders.go", Mode: "100644", BlobSHA: input.repositoryBatch["orders.go"], Disposition: "pending", Kind: "source"}}, Recovery: &sourceRecovery{Paths: []string{"orders.go"}, Read: map[string][]lineRange{"orders.go": {{1, 1, 2}}}, NextLine: map[string]int{"orders.go": 2}, Pages: []nextPage{{Capability: "search_repository_text", Path: ".", Pattern: "*.go", Query: "order", Position: "orders.go", Line: 1}}}}
		if err := a.scans.save(ctx, id, "", &state); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, repositoryReviewPath, strings.NewReader(fmt.Sprintf(`{"resume_id":%q}`, id)))
		a.serveReview(w, req, repositoryReviewCapability)
		full := decodeRepositoryFixture(t, w)
		if full.Coverage != "complete" || full.ResumeID != "" || full.Counts["reviewed"] != 1 || len(full.Findings) != 1 || reads.Load() != 1 || pages.Load() != 1 {
			t.Fatalf("incomplete checkpoint recovery: %+v (reads %d pages %d)", full, reads.Load(), pages.Load())
		}
		return
	case "repository scan", "repository provider throttle":
		first := httptest.NewRequestWithContext(ctx, http.MethodPost, repositoryReviewPath, strings.NewReader(`{"owner":"owner","repo":"repo"}`))
		a.serveReview(w, first, repositoryReviewCapability)
		partial := decodeRepositoryFixture(t, w)
		if partial.Coverage != "partial" || partial.ResumeID == "" || partial.Counts["pending"] != 2 {
			t.Fatalf("missing resumable result: %+v", partial)
		}
		if partial.RequestID == "" || partial.RetryAt == nil || partial.ErrorCode != "RATE_LIMITED" {
			t.Fatalf("missing managed throttle receipt: %+v", partial)
		}
		// Model a resumed scan that already published a finding in a previous pass.
		progress, err := a.scans.load(ctx, partial.ResumeID)
		if err != nil {
			t.Fatal(err)
		}
		progress.Findings = []finding{{Path: "old.go", Line: 1, Claim: "Previously verified finding", OriginRequestID: "prior-child"}}
		if err := a.scans.save(ctx, partial.ResumeID, "", progress); err != nil {
			t.Fatal(err)
		}
		retryBody := fmt.Sprintf(`{"resume_id":%q}`, partial.ResumeID)
		early := httptest.NewRecorder()
		a.serveReview(early, httptest.NewRequestWithContext(ctx, http.MethodPost, repositoryReviewPath, strings.NewReader(retryBody)), repositoryReviewCapability)
		saved := decodeRepositoryFixture(t, early)
		if len(saved.Findings) != 1 || saved.Findings[0].OriginRequestID != "prior-child" || saved.RequestID == partial.RequestID || saved.ResumeID != partial.ResumeID || saved.RequestID == "" || manifests.Load() != 1 || resolutions.Load() != 1 {
			t.Fatalf("cooldown lost progress or retried upstream: %+v", saved)
		}
		progress, err = a.scans.load(ctx, partial.ResumeID)
		if err != nil {
			t.Fatal(err)
		}
		progress.RetryAt = time.Now().Add(-time.Second)
		if err := a.scans.save(ctx, partial.ResumeID, "", progress); err != nil {
			t.Fatal(err)
		}
		w = httptest.NewRecorder()
		log.count = 0
		next := httptest.NewRequestWithContext(ctx, http.MethodPost, repositoryReviewPath, strings.NewReader(fmt.Sprintf(`{"resume_id":%q}`, partial.ResumeID)))
		a.serveReview(w, next, repositoryReviewCapability)
		full := decodeRepositoryFixture(t, w)
		if mode == "repository provider throttle" {
			if full.ErrorCode != "REVIEW_MODEL_RATE_LIMITED" || full.ResumeID != partial.ResumeID || full.Counts["pending"] != 2 || full.RequestID == "" {
				t.Fatalf("model throttle lost its cause or progress: %+v", full)
			}
			return
		}
		if full.ResumeID != "" || len(full.Findings) != 2 || len(full.Manifests) != 1 || full.RequestID == "" ||
			full.Findings[0].OriginRequestID != "prior-child" || full.Findings[1].OriginRequestID != full.RequestID || full.SHA != partial.SHA || inventories.Load() != 1 || resolutions.Load() != 2 || manifests.Load() != 2 {
			t.Fatalf("unexpected resumed report: %+v", full)
		}
		return
	case "rollout", "deadline":
		done := make(chan struct{})
		go func() { defer close(done); a.handleReview(w, r) }()
		// Always release the fixture model before cleanup joins the initializer.
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("synthesis never started")
		}
		if mode == "rollout" {
			cancel(nil)
		}
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("model did not observe cancellation")
		}
		if mode == "rollout" {
			select {
			case <-terminated:
				t.Fatal("resources released during active synthesis")
			default:
			}
		}
		close(release)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("handler did not return")
		}
	case "repository file", "pinned repository file":
		a.serveReview(w, r, fileReviewCapability)
	case "write failure":
		a.handleReview(failedReviewWriter{w}, r)
	default:
		a.handleReview(w, r)
	}
	if log.count != 1 || log.fields["parent_request_id"] != "parent-review" || log.fields["parent_step_id"] != "security-review" {
		t.Fatalf("expected one correlated completion log, got %d: %v", log.count, log.fields)
	}
	if mode == "write failure" {
		if log.level != "ERROR" || log.fields["http_status"] != http.StatusOK || log.fields["status"] != "delivery_failed" ||
			log.fields["error_type"] != "REVIEW_DELIVERY_FAILED" || log.fields["error"] != "security review response could not be written" {
			t.Fatalf("incorrect delivery failure: %s %v", log.level, log.fields)
		}
		return
	}
	var result struct {
		Success bool
		Data    reviewResult
		Error   *core.ToolError
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if mode == "moving PR" {
		if w.Code != 409 || result.Error == nil || result.Error.Code != "PR_COMPARISON_CHANGED" || reads.Load() != 0 || model.calls != 0 {
			t.Fatalf("unstable PR was admitted: %d %s", w.Code, w.Body.String())
		}
		return
	}
	if mode == "provider throttle" {
		if w.Code != http.StatusTooManyRequests || result.Success || result.Error == nil ||
			result.Error.Category != core.CategoryRateLimit || result.Error.Code != "REVIEW_MODEL_ERROR" ||
			strings.Contains(w.Body.String(), "private upstream diagnostic") || log.fields["request_id"] != result.Data.RequestID {
			t.Fatalf("incorrect model throttle response: %d %s %v", w.Code, w.Body.String(), log.fields)
		}
		return
	}
	wantStatus := map[string]int{"invalid synthesis": 502, "synthesis failure": 502, "deadline": 504, "rollout": 503}[mode]
	if wantStatus != 0 {
		if w.Code != wantStatus || result.Success || result.Error == nil || log.level != "ERROR" || log.fields["http_status"] != wantStatus ||
			log.fields["status"] != "failure" || log.fields["error_type"] != result.Error.Code || log.fields["error"] != result.Error.Message {
			t.Fatalf("incorrect failure response or log: %d %s %v", w.Code, w.Body.String(), log.fields)
		}
		if (mode == "invalid synthesis" || mode == "synthesis failure") && (result.Data.RequestID == "" || log.fields["request_id"] != result.Data.RequestID) {
			t.Fatalf("lost failed execution ID: %s %v", w.Body.String(), log.fields)
		}
		return
	}
	wantCoverage, wantOutcome := "complete", "success"
	wantGapsWithoutReads := 2 // One missing read at each revision.
	wantReads := int32(2)
	if input.file != nil {
		wantReads, wantGapsWithoutReads = 1, 1
		wantBranch := "release/default"
		if mode == "pinned repository file" {
			wantBranch = ""
		}
		if resolutions.Load() != 1 || log.fields["operation"] != fileReviewCapability || result.Data.SourceCommitSHA != input.HeadSHA || result.Data.HeadSHA != "" || result.Data.MergeBaseSHA != "" || result.Data.TargetFileComplete == nil || !*result.Data.TargetFileComplete || result.Data.Path != input.file.Path || result.Data.Branch != wantBranch || result.Data.Repository != "owner/repo" {
			t.Fatalf("incorrect file result or resolution count: %d %s", resolutions.Load(), w.Body.String())
		}
	}
	if mode == "standalone PR" && resolutions.Load() != 1 || mode == "filtered PR" && resolutions.Load() != 2 {
		t.Fatalf("unexpected PR page count %d", resolutions.Load())
	}
	if mode == "filtered PR" {
		wantCoverage, wantOutcome = "partial", "partial"
	}
	if input.InventoryIncomplete {
		wantCoverage, wantOutcome = "partial", "partial"
		wantGapsWithoutReads++
	}
	if log.level != "INFO" || log.fields["status"] != wantOutcome || log.fields["error"] != nil || log.fields["error_type"] != nil {
		t.Fatalf("incorrect completion log: %s %v", log.level, log.fields)
	}
	if w.Code != 200 || !result.Success || result.Data.RequestID == "" || result.Data.Coverage != wantCoverage || len(result.Data.Findings) != 1 || reads.Load() != wantReads {
		t.Fatalf("unexpected HTTP assessment: %d %s (reads=%d)", w.Code, w.Body.String(), reads.Load())
	}

	partial, err := verifyAssessment(input, "no-reads", `{"findings":[],"limitations":[]}`, &orchestration.ExecutionResult{Success: true})
	if input.file != nil && (partial.TargetFileComplete == nil || *partial.TargetFileComplete) {
		t.Fatalf("missing target read reported as complete: %+v", partial)
	}
	if err != nil || partial.Coverage != "partial" || len(partial.Gaps) != wantGapsWithoutReads {
		t.Fatalf("missing reads must yield partial verification: %+v %v", partial, err)
	}
}

func TestSecurityReviewRejectedOrCanceled(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		a := newSecurityAgent()
		log := &reviewCompletionLog{}
		a.Logger = log
		ctx, cancel := context.WithCancel(t.Context())
		if canceled {
			cancel()
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, reviewPath, strings.NewReader("{}"))
		w := httptest.NewRecorder()
		a.handleReview(w, r)
		cancel()
		if log.count != 1 {
			t.Fatalf("expected one completion, got %d", log.count)
		}
		if canceled {
			if log.level != "INFO" || log.fields["status"] != "canceled" || log.fields["http_status"] != nil || w.Body.Len() != 0 {
				t.Fatalf("unexpected cancellation: %s %v", log.level, log.fields)
			}
		} else if w.Code != http.StatusBadRequest || log.level != "WARN" || log.fields["error_type"] != "INVALID_REVIEW_REQUEST" {
			t.Fatalf("unexpected rejection: %d %s %v", w.Code, log.level, log.fields)
		}
	}
}

func TestSecurityScopeRejectsWriteAndForeignRevision(t *testing.T) {
	service := &core.ServiceInfo{Name: repositoryTool, Metadata: map[string]any{"namespace": "review"},
		Capabilities: []core.Capability{{Name: "read_repository_file"}, {Name: "create_pull_request_review"}}}
	discovery := readDiscovery{Discovery: localDiscovery{service: service}, namespace: "review"}
	services, err := discovery.FindService(t.Context(), repositoryTool)
	if err != nil || len(services) != 1 || len(services[0].Capabilities) != 1 {
		t.Fatalf("unexpected source discovery: %+v %v", services, err)
	}
	discovery.Discovery = localDiscovery{}
	if services, err := discovery.FindService(t.Context(), repositoryTool); err != nil || len(services) != 0 {
		t.Fatalf("missing provider produced a registration: %+v %v", services, err)
	}
	run := &sourceReview{input: reviewRequest{ProfileID: "p", HeadSHA: "head", MergeBaseSHA: "base"}, capabilities: map[string]string{"read": "read_repository_file"}}
	ctx := context.WithValue(t.Context(), reviewContextKey{}, run)
	scope := reviewScope{}
	plan := &orchestration.RoutingPlan{Steps: []orchestration.RoutingStep{
		{StepID: "write", AgentName: repositoryTool, Metadata: map[string]any{"capability": "create_pull_request_review"}},
	}}
	if _, err := scope.AfterPlanning(ctx, nil, plan); err == nil {
		t.Fatal("write passed the required plan guard")
	}
	if _, err := scope.ProcessInput(ctx, map[string]any{"profile_id": "p", "source_commit_sha": "other"},
		orchestration.ResultProcessorContext{StepID: "read", AgentName: repositoryTool}); err == nil {
		t.Fatal("foreign revision passed the dispatch guard")
	}
}

type failedCatalog struct{ localDiscovery }

func (failedCatalog) Discover(context.Context, core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	return nil, errors.New("catalog unavailable")
}

func TestInitialCatalogFailureStopsService(t *testing.T) {
	a := newSecurityAgent()
	a.Discovery = failedCatalog{}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	config := orchestration.NewDefaultOrchestratorConfig()
	configureSecurityOrchestration(config)
	init := &initializer{agent: a, config: config, client: &localModel{t: t}, cancelService: cancel}
	err := init.Start(ctx)
	if err == nil || !strings.Contains(err.Error(), "catalog unavailable") || !errors.Is(context.Cause(ctx), err) || a.currentOrchestrator() != nil {
		t.Fatalf("service failed to propagate startup error: %v (cause %v)", err, context.Cause(ctx))
	}
	init.wait()
}

func TestReviewDeadlineInterruptsRequestBody(t *testing.T) {
	a := newSecurityAgent()
	a.reviewTimeout = 30 * time.Millisecond
	reader, writer := io.Pipe()
	defer writer.Close()
	r := httptest.NewRequest(http.MethodPost, reviewPath, reader)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); a.handleReview(w, r) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("request budget did not interrupt body read")
	}
	if w.Code != http.StatusGatewayTimeout || !strings.Contains(w.Body.String(), "REVIEW_TIMEOUT") {
		t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
	}
}

type probeDiscovery struct {
	localDiscovery
	check func(context.Context, string) ([]*core.ServiceInfo, error)
}

func (d probeDiscovery) FindService(ctx context.Context, name string) ([]*core.ServiceInfo, error) {
	return d.check(ctx, name)
}

func TestReadinessTracksRequiredProviderAndBoundsStalls(t *testing.T) {
	a := newSecurityAgent()
	var state atomic.Int32
	var providerStatus atomic.Int32
	providerStatus.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("unexpected probe path %q", r.URL.Path)
		}
		w.WriteHeader(int(providerStatus.Load()))
	}))
	defer server.Close()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	discovery := probeDiscovery{check: func(ctx context.Context, name string) ([]*core.ServiceInfo, error) {
		switch state.Load() {
		case 0:
			return nil, nil
		case 1:
			return []*core.ServiceInfo{{Name: repositoryTool, Address: u.Hostname(), Port: port, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "read_repository_file", Endpoint: "/read"}}}}, nil
		case 2:
			return nil, errors.New("registry unavailable")
		default:
			entered <- struct{}{}
			<-release
			return nil, ctx.Err()
		}
	}}
	a.Discovery = discovery
	cfg := orchestration.NewDefaultOrchestratorConfig()
	configureSecurityOrchestration(cfg)
	life, cancel := context.WithCancelCause(t.Context())
	i := &initializer{agent: a, config: cfg, client: &localModel{t: t}, cancelService: cancel}
	go func() { _ = i.Start(life) }()
	defer func() { close(release); cancel(nil); i.wait() }()
	for deadline := time.Now().Add(2 * time.Second); a.currentOrchestrator() == nil; {
		if time.Now().After(deadline) {
			t.Fatal("initializer did not start")
		}
		time.Sleep(time.Millisecond)
	}
	code := func(ctx context.Context, path string) int {
		for _, cap := range a.GetCapabilities() {
			if cap.Endpoint == path {
				w := httptest.NewRecorder()
				cap.Handler(w, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
				return w.Code
			}
		}
		t.Fatalf("missing %s", path)
		return 0
	}
	for _, tc := range []struct {
		state int32
		want  int
	}{{0, 503}, {1, 200}, {2, 503}, {1, 200}} {
		state.Store(tc.state)
		if got := code(t.Context(), "/ready"); got != tc.want {
			t.Fatalf("state=%d got=%d", tc.state, got)
		}
	}
	providerStatus.Store(http.StatusServiceUnavailable)
	if code(t.Context(), "/ready") != 503 {
		t.Fatal("stale healthy registration masked unavailable process")
	}
	state.Store(3)
	for range 2 {
		ctx, stop := context.WithTimeout(t.Context(), 40*time.Millisecond)
		got := code(ctx, "/ready")
		stop()
		if got != 503 {
			t.Fatal("stalled discovery declared ready")
		}
	}
	if len(entered) != 1 || code(t.Context(), "/health") != 200 {
		t.Fatal("stalled probes multiplied lookups or affected liveness")
	}
}

type traceFixtureModel struct{}

func (traceFixtureModel) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: "synthetic-private-answer", Usage: core.TokenUsage{TotalTokens: 17}}, nil
}

func TestSynthesisTraceRecordsUsageWithoutSource(t *testing.T) {
	t.Setenv("OTEL_EVENT_ATTRIBUTE_COUNT_LIMIT", "")
	if err := configureReviewTracePrivacy(); err != nil {
		t.Fatal(err)
	}
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer func() { _ = provider.Shutdown(context.Background()) }()
	ctx, span := provider.Tracer("fixture").Start(t.Context(), "source-review")
	model := orchestration.NewAISynthesizer(traceFixtureModel{})
	got, err := model.Synthesize(ctx, "review changes", &orchestration.ExecutionResult{Success: true, Steps: []orchestration.StepResult{{StepID: "read", Success: true, Response: "synthetic-private-source"}}})
	span.End()
	if err != nil || got != "synthetic-private-answer" {
		t.Fatalf("synthesis failed: %v", err)
	}
	recorded := recorder.Ended()[0]
	var sawRequest, sawResponse, sawTokens bool
	for _, event := range recorded.Events() {
		if len(event.Attributes) != 0 {
			t.Fatalf("recorded source-bearing event attributes on %s", event.Name)
		}
		sawRequest = sawRequest || event.Name == "llm.synthesis.request"
		sawResponse = sawResponse || event.Name == "llm.synthesis.response"
	}
	for _, attr := range recorded.Attributes() {
		if strings.Contains(attr.Value.String(), "synthetic-private") {
			t.Fatalf("source in span attribute %s", attr.Key)
		}
		sawTokens = sawTokens || (attr.Key == "synthesis.total_tokens" && attr.Value.AsInt64() == 17)
	}
	if !sawRequest || !sawResponse || !sawTokens {
		t.Fatal("synthesis timing events or usage missing")
	}
}

func TestReviewPatchValidation(t *testing.T) {
	input := reviewRequest{Owner: "owner", Repo: "repo", PullNumber: 1, ProfileID: "p", ProfileVersion: "v",
		HeadSHA: strings.Repeat("a", 40), MergeBaseSHA: strings.Repeat("b", 40)}
	for _, tc := range []struct {
		name     string
		patch    []byte
		complete bool
		files    int
		valid    bool
	}{
		{"inventory only", nil, false, 1, true},
		{"missing complete patch", nil, true, 1, false},
		{"invalid UTF-8", []byte{0xff}, false, 1, false},
		{"per file limit", []byte(strings.Repeat("x", maxPatchFileBytes+1)), false, 1, false},
		{"at total limit", []byte(strings.Repeat("x", maxPatchFileBytes)), true, maxPatchTotalBytes / maxPatchFileBytes, true},
		{"over total limit", []byte(strings.Repeat("x", maxPatchFileBytes)), false, maxPatchTotalBytes/maxPatchFileBytes + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := input
			for i := range tc.files {
				request.ChangedFiles = append(request.ChangedFiles, changedFile{Path: fmt.Sprintf("file%d.go", i), Status: "added", Patch: tc.patch, PatchComplete: tc.complete})
			}
			if request.valid() != tc.valid {
				t.Errorf("valid() should return %v", tc.valid)
			}
		})
	}
}

func TestFileReviewChecksProfileBeforeAcceptingRevision(t *testing.T) {
	profile := profileIdentity{ID: "first", Version: "v1", Repository: "org/repo", RepositoryID: 19}
	second := profile
	second.ID = "second"
	for _, tc := range []struct {
		name, requestedProfile string
		changeIdentity         bool
		wantErr                bool
		wantResolutions        int
	}{
		{"ambiguous", "", false, true, 0},
		{"unknown profile", "unknown", false, true, 0},
		{"repository changed", "first", true, true, 1},
		{"selected profile", "second", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resolutions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/profiles":
					_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: map[string]any{"profiles": []profileIdentity{profile, second}}})
				case "/resolve":
					resolutions.Add(1)
					var params map[string]string
					if err := json.NewDecoder(r.Body).Decode(&params); err != nil || params["profile_id"] != tc.requestedProfile || params["ref"] != "refs/heads/feature/test" {
						t.Errorf("unexpected selector %v, %v", params, err)
					}
					repoID := profile.RepositoryID
					if tc.changeIdentity {
						repoID++
					}
					_ = httpJSON(w, 200, core.ToolResponse{Success: true, Data: map[string]any{"repository_id": repoID, "repository": profile.Repository, "profile_id": params["profile_id"], "profile_version": profile.Version, "ref": params["ref"], "source_commit_sha": strings.Repeat("a", 40)}})
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
				}
			}))
			defer server.Close()
			address, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(address.Port())
			if err != nil {
				t.Fatal(err)
			}
			a := newSecurityAgent()
			a.reads = readDiscovery{Discovery: localDiscovery{service: &core.ServiceInfo{Name: repositoryTool, Address: address.Hostname(), Port: port, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "list_repository_profiles", Endpoint: "/profiles"}, {Name: "resolve_repository_revision", Endpoint: "/resolve"}}}}}
			input := reviewRequest{file: &fileReviewRequest{Owner: "ORG", Repo: "repo", Path: "file.go", Branch: "feature/test", ProfileID: tc.requestedProfile}}
			err = a.pinFileReview(t.Context(), &input)
			if (err != nil) != tc.wantErr || int(resolutions.Load()) != tc.wantResolutions || (err != nil && input.HeadSHA != "") {
				t.Fatalf("result %v, resolutions %d, head %q", err, resolutions.Load(), input.HeadSHA)
			}
		})
	}
}

func TestFileReviewRejectsWrongOwnerAndSurfacesMetadataThrottle(t *testing.T) {
	for _, tc := range []struct {
		owner, code string
		status      int
		wantCalls   int32
	}{
		{owner: "fork", code: "INVALID_PROFILE", status: http.StatusBadRequest},
		{owner: "original", code: "GITHUB_RATE_LIMITED", status: http.StatusTooManyRequests, wantCalls: 1},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var revisions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/profiles":
					profiles := []profileIdentity{{ID: "repo", Version: "v1", Repository: "original/project", RepositoryID: 19}}
					_ = httpJSON(w, http.StatusOK, core.ToolResponse{Success: true, Data: map[string]any{"profiles": profiles}})
				case "/resolve":
					revisions.Add(1)
					problem := &core.ToolError{Code: "GITHUB_RATE_LIMITED", Category: core.CategoryRateLimit, Retryable: true,
						Details: map[string]string{"retry_after": "1757", "unrelated": "upstream-only"}}
					_ = httpJSON(w, http.StatusTooManyRequests, core.ToolResponse{Error: problem})
				default:
					t.Errorf("unexpected metadata endpoint %s", r.URL.Path)
				}
			}))
			defer server.Close()
			address, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(address.Port())
			if err != nil {
				t.Fatal(err)
			}
			a := newSecurityAgent()
			a.lifetime, a.orchestrator = t.Context(), &orchestration.AIOrchestrator{}
			a.reads = readDiscovery{Discovery: localDiscovery{service: &core.ServiceInfo{
				Name: repositoryTool, Address: address.Hostname(), Port: port, Health: core.HealthHealthy,
				Capabilities: []core.Capability{{Name: "list_repository_profiles", Endpoint: "/profiles"}, {Name: "resolve_repository_revision", Endpoint: "/resolve"}},
			}}}
			body := fmt.Sprintf(`{"owner":%q,"repo":"project","profile_id":"repo","path":"file.go"}`, tc.owner)
			w := httptest.NewRecorder()
			a.serveReview(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, fileReviewPath, strings.NewReader(body)), fileReviewCapability)
			var response core.ToolResponse
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || response.Error == nil || response.Error.Code != tc.code || revisions.Load() != tc.wantCalls {
				t.Fatalf("status=%d response=%+v revision calls=%d", w.Code, response.Error, revisions.Load())
			}
			if w.Code == http.StatusTooManyRequests && (!response.Error.Retryable || response.Error.Category != core.CategoryRateLimit ||
				response.Error.Details["retry_after"] != "1757" || len(response.Error.Details) != 1) {
				t.Fatalf("invalid rate-limit error: %+v", response.Error)
			}
		})
	}
}

// A deterministic provider exercises the real planner, executor, receipt guard,
// synthesis and HTTP handler without an external model.
func (m *localModel) repositoryResponse(ctx context.Context, prompt string, p *repositoryPass) (*core.AIResponse, error) {
	m.calls++

	if telemetry.GetBaggage(ctx)["ai.purpose"] == "synthesis" {
		if !strings.Contains(prompt, "findings contains source-code and configuration vulnerabilities only") {
			m.t.Error("repository synthesis lost the source/advisory output contract")
		}
		if m.synthesize != nil {
			return m.synthesize(ctx)
		}
		content := `{"findings":[],"limitations":[]}`
		if len(p.group) > 0 {
			content = `{"findings":[{"severity":"warning","path":"orders.go","line":2,"side":"RIGHT","claim":"The order handler no longer checks ownership","evidence":"return orderForID(id)","suggestion":"Restore caller ownership validation","confidence":0.9}],"limitations":[]}`
		}
		return &core.AIResponse{Content: content}, nil
	}
	if !strings.Contains(prompt, "find_repository_files") || (p.scan.Scope != "source" && !strings.Contains(prompt, "check_manifest_advisories")) {
		m.t.Error("repository planning lost the discovered inventory or advisory catalog")
	}
	var steps []orchestration.RoutingStep
	add := func(agent, capability string, params map[string]any) {
		steps = append(steps, orchestration.RoutingStep{StepID: fmt.Sprintf("phase-%d-step-%d", m.calls, len(steps)+1), AgentName: agent, Namespace: "default", Instruction: "Inspect repository evidence", Metadata: map[string]any{"capability": capability, "parameters": params}})
	}
	selector := func(file string) map[string]any {
		return map[string]any{"profile_id": p.scan.Profile.ID, "source_commit_sha": p.scan.SHA, "path": file}
	}
	terminal := false
	switch {
	case !p.scan.InventoryDone:
		add(repositoryTool, repositoryInventory, map[string]any{"profile_id": p.scan.Profile.ID, "source_commit_sha": p.scan.SHA, "cursor": p.scan.Cursor})
	case p.scan.Recovery != nil:
		input := p.sourceInput()
		input.namespace = "default"
		steps = p.scan.Recovery.plan(input)
		terminal = true
	case len(p.scan.Manifests) == 0:
		if _, ok := p.manifests["pom.xml"]; !ok {
			add(repositoryTool, "read_repository_file", selector("pom.xml"))
		} else {
			add(advisoryTool, manifestCheck, map[string]any{"manifest_path": "pom.xml", "manifest_text": "model-modified text must be replaced"})
			terminal = p.scan.Scope == "dependencies"
		}
	default:
		for _, file := range []string{"orders.go", "pom.xml"} {
			add(repositoryTool, "read_repository_file", selector(file))
		}
		terminal = true
	}
	raw, err := json.Marshal(orchestration.RoutingPlan{Steps: steps, Terminal: &terminal})
	return &core.AIResponse{Content: string(raw)}, err
}

// Fixture planner output for a persisted source continuation.
func (r *sourceRecovery) plan(input reviewRequest) []orchestration.RoutingStep {
	var steps []orchestration.RoutingStep
	add := func(capability string, params map[string]any) {
		if len(steps) < (scanLimits{}).effective().SourceFiles {
			steps = append(steps, orchestration.RoutingStep{StepID: fmt.Sprintf("resume-%d", len(steps)+1), AgentName: repositoryTool, Namespace: input.namespace,
				Instruction: "Read outstanding evidence from the pinned repository checkpoint", Metadata: map[string]any{"capability": capability, "parameters": params}})
		}
	}
	for _, file := range slices.Sorted(maps.Keys(r.NextLine)) {
		if _, ok := input.repositoryBatch[file]; ok && r.NextLine[file] > 0 {
			add("read_repository_file_range", map[string]any{"profile_id": input.ProfileID, "source_commit_sha": input.HeadSHA, "path": file, "start_line": r.NextLine[file]})
		}
	}
	for _, page := range r.Pages {
		add(page.Capability, page.parameters(input))
	}
	return steps
}
