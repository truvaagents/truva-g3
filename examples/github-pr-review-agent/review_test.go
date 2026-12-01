package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

type fixtureAI struct {
	t                     *testing.T
	calls                 int
	started               chan struct{}
	release               <-chan struct{}
	relatedAnchor         bool
	cleanReview           bool
	invalidGeneral        bool
	specialistUnavailable bool
}

func (f *fixtureAI) GenerateResponse(ctx context.Context, prompt string, options *core.AIOptions) (*core.AIResponse, error) {
	if run, err := investigationFrom(ctx); err == nil && run.mode == finalSummaryMode {
		for _, field := range []string{`"post_status"`, `"publication_payload"`, `"github_review_url"`} {
			if strings.Contains(run.initial, field) {
				f.t.Errorf("review body generation received delivery field %s", field)
			}
		}
		if strings.Contains(prompt, "Synthes") || (options != nil && options.SystemPrompt != "" && !strings.Contains(prompt, "Available")) {
			return &core.AIResponse{Content: `{"summary":"Reviewed the verified source at the pinned revision."}`}, nil
		}
		return &core.AIResponse{Content: `{"plan_id":"summary","terminal":true,"steps":[]}`}, nil
	}
	f.calls++
	if f.calls == 1 {
		if f.started != nil {
			close(f.started)
			select {
			case <-f.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if run, err := investigationFrom(ctx); err == nil && run.delegateSecurity && !f.specialistUnavailable {
			step := map[string]any{"step_id": "step-1", "agent_name": securityReviewer, "namespace": "default", "instruction": "Assess source", "metadata": map[string]any{"capability": securityCapability, "parameters": run.specialistTarget()}}
			plan, _ := json.Marshal(map[string]any{"plan_id": "fixture-review", "terminal": true, "steps": []any{step}})
			return &core.AIResponse{Content: string(plan)}, nil
		}
		return &core.AIResponse{Content: `{"plan_id":"fixture-review","terminal":true,"steps":[]}`}, nil
	}
	if options.ResponseFormat != "" || options.SystemPrompt == "" {
		f.t.Fatal("portable prompt review should not require a provider-specific JSON API option")
	}
	if !strings.Contains(prompt, "return unknown_product") || !strings.Contains(prompt, "merge-base") {
		f.t.Fatal("model did not receive source and revision context")
	}
	if f.invalidGeneral {
		return &core.AIResponse{Content: "invalid final JSON"}, nil
	}
	if f.cleanReview {
		return &core.AIResponse{Content: `{"findings":[]}`}, nil
	}
	if f.relatedAnchor {
		return &core.AIResponse{Content: `{"findings":[{"severity":"warning","path":"catalog.go","line":2,"side":"RIGHT","claim":"Quantity limit is off by one","evidence":"if qty >= 100","suggestion":"Allow the documented maximum","confidence":0.8,"related_anchor":{"path":"catalog.go","line":3,"side":"RIGHT","evidence":"selected = product","rationale":"The changed product selection remains unreachable for quantity 100 because of the guard at line 2."}}]}`}, nil
	}
	return &core.AIResponse{Content: `{"findings":[{"severity":"warning","path":"catalog.go","line":2,"side":"RIGHT","claim":"Quantity limit is off by one","evidence":"if qty >= 100","suggestion":"Allow the documented maximum","confidence":0.8}]}`}, nil
}

type fixtureDiscovery struct {
	core.Discovery
	service    *core.ServiceInfo
	specialist *core.ServiceInfo
}

func (f fixtureDiscovery) Discover(context.Context, core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	if f.specialist != nil {
		return []*core.ServiceInfo{f.service, f.specialist}, nil
	}
	return []*core.ServiceInfo{f.service}, nil
}

func (f fixtureDiscovery) FindService(ctx context.Context, name string) ([]*core.ServiceInfo, error) {
	if f.service != nil && f.service.Name == name {
		return []*core.ServiceInfo{f.service}, nil
	}
	if f.specialist != nil && f.specialist.Name == name {
		return []*core.ServiceInfo{f.specialist}, nil
	}
	return nil, nil
}
func (f fixtureDiscovery) FindByCapability(ctx context.Context, name string) ([]*core.ServiceInfo, error) {
	if f.service != nil {
		for _, cap := range f.service.Capabilities {
			if cap.Name == name {
				return []*core.ServiceInfo{f.service}, nil
			}
		}
	}
	return nil, nil
}

type fixtureStore struct {
	mu    sync.Mutex
	tasks map[string]*core.Task
}

func (s *fixtureStore) Create(_ context.Context, t *core.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[t.ID] != nil {
		return core.ErrTaskAlreadyExists
	}
	s.tasks[t.ID] = cloneTask(t)
	return nil
}
func cloneTask(t *core.Task) *core.Task {
	b, _ := json.Marshal(t)
	var out core.Task
	_ = json.Unmarshal(b, &out)
	return &out
}
func (s *fixtureStore) Get(_ context.Context, id string) (*core.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[id] == nil {
		return nil, core.ErrTaskNotFound
	}
	return cloneTask(s.tasks[id]), nil
}
func (s *fixtureStore) Update(_ context.Context, t *core.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[t.ID] = cloneTask(t)
	return nil
}
func (s *fixtureStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, id)
	return nil
}
func (s *fixtureStore) Cancel(context.Context, string) error { return nil }

type fixtureQueue struct {
	core.TaskQueue
	count int
}

func (q *fixtureQueue) Enqueue(context.Context, *core.Task) error { q.count++; return nil }
func testConfig() *ReviewConfig {
	return &ReviewConfig{WebhookMaxAttempts: defaultWebhookMaxAttempts, AllowedRepos: parseAllowedRepos("owner/repo"), ModelInputTokens: 128000, OutputTokens: 4096, TokenSafetyMargin: 4096, MaxWholePRTokens: 80000, MaxShardTokens: 60000, MaxParallelShards: 2, MaxFiles: 100, ShardModel: "smart", MaxModelCalls: 16, MaxDependencyPasses: 3, MaxInvestigationSteps: 32, MaxEvidenceReadBytes: 16000, MaxSourceBytes: 8 << 20, ReplyBodyBytes: 15000, TaskTimeout: time.Minute, ReplayPollInterval: 10 * time.Millisecond, DequeueTimeout: time.Second, ReadinessTimeout: 2 * time.Second, WorkerCount: 1}
}

type sourceReviewCase struct {
	name                  string
	relatedAnchor         bool
	cleanReview           bool
	draftOnly             bool
	partial               bool
	specialistUnavailable bool
	invalidGeneral        bool
}

func TestSupportingOriginRequiresPinnedBaseExcerpt(t *testing.T) {
	const quote = "return incorrectLimit"
	for _, tc := range []struct {
		name, baseRevision, baseText, headText, origin string
		incomplete, renamed                            bool
		reads                                          int
	}{
		{name: "matching pinned excerpt", baseRevision: "base", baseText: quote, headText: quote, origin: "pre_existing", reads: 1},
		{name: "different base source", baseRevision: "base", baseText: "return correctLimit", headText: quote, origin: "unknown", reads: 1},
		{name: "wrong pinned revision", baseRevision: "other", baseText: quote, headText: quote, origin: "unknown", reads: 1},
		{name: "inventory incomplete", headText: quote, origin: "unknown", incomplete: true},
		{name: "renamed path", headText: quote, origin: "unknown", renamed: true},
		{name: "unverified head location", headText: "return correctLimit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := make(chan struct{}, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads <- struct{}{}
				var input map[string]any
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["profile_id"] != "profile" ||
					input["source_commit_sha"] != "base" || input["path"] != "support.go" || input["start_line"] != float64(7) || input["max_lines"] != float64(1) {
					t.Errorf("unexpected pinned read parameters: %v %v", input, err)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
					"profile_id": "profile", "profile_version": "v", "source_commit_sha": tc.baseRevision,
					"path": "support.go", "start_line": 7, "content_text": tc.baseText,
				}})
			}))
			defer server.Close()
			u, _ := url.Parse(server.URL)
			var port int
			_, _ = fmt.Sscanf(u.Port(), "%d", &port)
			service := &core.ServiceInfo{Name: "github-repository-tool", Address: u.Hostname(), Port: port, Health: core.HealthHealthy,
				Capabilities: []core.Capability{{Name: "read_repository_file_range", Endpoint: "/read", Type: core.CapabilityTool}}}
			agent := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: testConfig()}
			agent.Discovery = fixtureDiscovery{service: service}
			agent.ToolClient = NewGitHubToolClient(server.Client(), agent)
			bundle := PRBundleManifest{
				Profile: RepositoryProfile{ID: "profile", Version: "v"}, HeadSHA: "head", MergeBaseSHA: "base", InventoryIncomplete: tc.incomplete,
				ObservedSources: []observedSource{{Path: "support.go", Ref: "head", StartLine: 7, Text: tc.headText}},
			}
			if tc.renamed {
				bundle.ChangedFiles = []ChangedFileEntry{{Path: "renamed.go", PreviousPath: "support.go", Status: "renamed"}}
			}
			finding := ReviewFinding{Path: "support.go", Line: 7, Side: "RIGHT", Origin: "pre_existing", Evidence: quote}
			candidates := []ReviewFinding{finding, finding}
			agent.readSupportingBaseEvidence(t.Context(), &bundle, candidates)
			got, _ := verifyEvidence(bundle, candidates)
			if len(reads) != tc.reads {
				t.Fatalf("got %d bounded reads, want %d", len(reads), tc.reads)
			}
			if tc.origin == "" {
				if len(got) != 0 {
					t.Fatalf("unverified head evidence was accepted: %+v", got)
				}
			} else if len(got) != 1 || got[0].Origin != tc.origin || got[0].Inline {
				t.Fatalf("got %+v, want one summary finding with origin %q", got, tc.origin)
			}
		})
	}
}

func TestSourceReviewRetainedPublicationAndReplay(t *testing.T) {
	cases := []sourceReviewCase{
		{name: "summary finding"},
		{name: "specialist survives invalid general synthesis", invalidGeneral: true},
		{name: "related inline anchor", relatedAnchor: true},
		{name: "clean overall review", cleanReview: true},
		{name: "clean draft", cleanReview: true, draftOnly: true},
		{name: "partial review with no findings", cleanReview: true, partial: true},
		{name: "unavailable specialist preserves partial coverage", cleanReview: true, partial: true, specialistUnavailable: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			testSourceReviewRetainedPublicationAndReplay(t, test)
		})
	}
}

func testSourceReviewRetainedPublicationAndReplay(t *testing.T, test sourceReviewCase) {
	t.Helper()
	source := "package catalog\nif qty >= 100 { return unknown_product }\nselected = product\n"
	posts := 0
	securityCalls := 0
	var sent CreatePRReviewRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		cap := strings.TrimPrefix(r.URL.Path, "/")
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		var data any
		switch cap {
		case securityCapability:
			securityCalls++
			payload, _ := req["data"].(map[string]any)
			if payload["profile_id"] != "actual-profile" || payload["profile_version"] != "v1" ||
				payload["head_sha"] != "head" || payload["merge_base_sha"] != "merge-base" ||
				r.Header.Get("X-TruvaG3-Step-ID") != "step-1" {
				t.Errorf("security delegation lost admission or lineage: %#v", payload)
			}
			findings := []ReviewFinding{}
			if test.invalidGeneral {
				findings = append(findings, ReviewFinding{Severity: "warning", Path: "catalog.go", Line: 2, Side: "RIGHT", Evidence: "if qty >= 100", Claim: "Boundary check excludes valid quantities", Suggestion: "Allow the maximum", Confidence: 0.9})
			}
			data = map[string]any{"request_id": "child-security-review", "head_sha": "head", "merge_base_sha": "merge-base",
				"coverage": "complete", "findings": findings, "gaps": []any{}}
		case "list_repository_profiles":
			data = map[string]any{"profiles": []RepositoryProfile{{ID: "actual-profile", Version: "v1", Repository: "owner/repo", ReviewEnabled: true}}}
		case "get_pull_request_changes":
			data = map[string]any{"profile_id": "actual-profile", "profile_version": "v1", "pull_request": map[string]any{"number": 32, "title": "Fix product lookup", "state": "open", "head_sha": "head", "base_sha": "base", "base_repository": "owner/repo"}, "merge_base_sha": "merge-base", "files": []map[string]any{{"path": "catalog.go", "status": "modified", "patch": "@@ -3 +3 @@\n-old\n+selected = product", "patch_complete": true}}, "complete": !test.partial}
		case "list_pull_request_comments":
			data = map[string]any{"pull_request": map[string]any{"head_sha": "head"}, "complete": true}
		case "read_repository_file":
			if req["path"] != "catalog.go" {
				w.WriteHeader(404)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": map[string]any{"code": "RESOURCE_NOT_FOUND_OR_INACCESSIBLE", "message": "absent"}})
				return
			}
			data = map[string]any{"source_commit_sha": req["source_commit_sha"], "path": req["path"], "content_text": source, "size_bytes": len(source)}
		case "create_pull_request_review":
			b, _ := json.Marshal(req)
			_ = json.Unmarshal(b, &sent)
			posts++
			disposition := "created"
			if posts > 1 {
				disposition = "existing"
			}
			data = map[string]any{"review_id": 123, "url": "https://github.com/owner/repo/pull/32#review", "disposition": disposition, "positions_verified": true}
		default:
			t.Errorf("unexpected capability %s", cap)
			http.Error(w, "unexpected", 500)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	var port int
	_, _ = fmt.Sscanf(u.Port(), "%d", &port)
	svc := &core.ServiceInfo{Name: "github-repository-tool", Address: u.Hostname(), Port: port, Health: core.HealthHealthy}
	for _, name := range []string{"list_repository_profiles", "get_pull_request_changes", "list_pull_request_comments", "read_repository_file", "create_pull_request_review"} {
		svc.Capabilities = append(svc.Capabilities, core.Capability{Name: name, Endpoint: "/" + name})
	}
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	release := make(chan struct{})
	ai := &fixtureAI{t: t, started: make(chan struct{}), release: release, relatedAnchor: test.relatedAnchor, cleanReview: test.cleanReview, invalidGeneral: test.invalidGeneral}
	queue := &fixtureQueue{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("github-pr-review-agent"), Config: testConfig(), TaskStore: store, TaskQueue: queue}
	a.AI = ai
	discovery := fixtureDiscovery{service: svc}
	if !test.specialistUnavailable {
		discovery.specialist = &core.ServiceInfo{Name: securityReviewer, Type: core.ComponentTypeAgent, Address: u.Hostname(), Port: port, Health: core.HealthHealthy,
			Capabilities: []core.Capability{{Name: securityCapability, Endpoint: "/" + securityCapability, Type: core.CapabilityOrchestrator}}}
	}
	a.Discovery = discovery
	t.Cleanup(func() {
		if test.specialistUnavailable && securityCalls != 0 || !test.specialistUnavailable && securityCalls != 1 {
			t.Errorf("got %d specialist calls including replay", securityCalls)
		}
	})
	a.ToolClient = NewGitHubToolClient(server.Client(), a)
	initializeFixtureOrchestrator(t, a, true)
	caller, endCaller := telemetry.StartLinkedSpan(t.Context(), "sync.caller", "", "", nil)
	defer endCaller()
	capability := "review_and_comment_pull_request"
	if test.draftOnly {
		capability = "review_pull_request"
	}
	invoke := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/api/capabilities/"+capability, strings.NewReader(`{"owner":"owner","repo":"repo","pull_number":32,"request_key":"sync-source-review"}`))
		request = request.WithContext(caller)
		request.Header.Set("X-TruvaG3-Conversation-ID", "sync-conversation")
		response := httptest.NewRecorder()
		a.handleReviewCapability(response, request, capability)
		return response
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- invoke() }()
	select {
	case <-ai.started:
	case response := <-done:
		t.Fatalf("returned before native model invocation: %d %s", response.Code, response.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("native review did not start")
	}
	select {
	case response := <-done:
		t.Fatalf("returned while model was pending: %d %s", response.Code, response.Body.String())
	default:
	}
	close(release)
	response := <-done
	if response.Code != http.StatusOK || queue.count != 0 {
		t.Fatalf("synchronous execution queued or failed: %d %s queue=%d", response.Code, response.Body.String(), queue.count)
	}
	var envelope struct {
		Success bool `json:"success"`
		Data    struct {
			TaskID string           `json:"task_id"`
			Status core.TaskStatus  `json:"status"`
			Result ReviewTaskResult `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || !envelope.Success || envelope.Data.Status != core.TaskStatusCompleted {
		t.Fatalf("no completed response: %s (%v)", response.Body.String(), err)
	}
	task, err := store.Get(t.Context(), envelope.Data.TaskID)
	if err != nil || task.Input["conversation_id"] != "sync-conversation" {
		t.Fatalf("lost retained outcome or conversation: %+v %v", task, err)
	}
	result := envelope.Data.Result
	wantPosts, wantPostStatus := 1, "created"
	if test.draftOnly {
		wantPosts, wantPostStatus = 0, "skipped"
	}
	if replay := invoke(); replay.Code != http.StatusOK || ai.calls != 2 || posts != wantPosts {
		t.Fatalf("exact replay duplicated execution/publication: %s", replay.Body.String())
	}
	wantComments, wantFindings := 0, 1
	if test.relatedAnchor {
		wantComments = 1
	}
	if test.cleanReview {
		wantFindings = 0
	}
	if ai.calls != 2 || len(result.Findings) != wantFindings || result.PostStatus != wantPostStatus || len(result.Payload.Comments) != wantComments {
		t.Fatalf("review/publication outcome changed: calls=%d result=%+v sent=%+v", ai.calls, result, sent)
	}
	if test.relatedAnchor && (!result.Findings[0].Inline || sent.Comments[0].Line != 3 || !strings.Contains(sent.Comments[0].Body, "catalog.go:2") || !strings.Contains(sent.Comments[0].Body, "unreachable for quantity 100")) {
		t.Fatalf("related anchor lost original location or explanation: %+v", sent.Comments)
	}
	cleanAcknowledgment := test.cleanReview && !test.partial
	if strings.Contains(result.Payload.Body, cleanReviewAcknowledgment) != cleanAcknowledgment {
		t.Fatalf("incorrect clean-review acknowledgment: %s", result.Payload.Body)
	}
	if test.invalidGeneral && (result.SecurityReviewID != "child-security-review" || !strings.Contains(sent.Body, "Boundary check excludes valid quantities")) {
		t.Fatalf("lost completed specialist finding or execution: %+v", result)
	}
	if (test.partial || test.invalidGeneral) && (result.Status != "partial" || !strings.Contains(result.Payload.Body, "Partial review.")) {
		t.Fatalf("partial analysis was presented as clean: %+v", result)
	}
	if result.Payload.Event != "COMMENT" {
		t.Fatalf("review acknowledgment changed publication event: %s", result.Payload.Event)
	}
	if test.draftOnly {
		return
	}
	if sent.Body != result.Payload.Body {
		t.Fatal("published body differs from retained review")
	}
	retained := result.Payload
	a.publishResult(context.Background(), &result, false)
	if result.PostStatus != "existing" || result.Payload.ReviewKey != retained.ReviewKey || sent.Body != retained.Body {
		t.Fatal("publication replay regenerated intent")
	}
	if test.relatedAnchor && sent.Comments[0] != retained.Comments[0] {
		t.Fatal("publication replay changed related-anchor comment")
	}
}
func TestMalformedOutputIsNotCleanReview(t *testing.T) {
	for _, s := range []string{"", "null", "{}", `{"findings":null}`, `{"findings":{}}`, `[{"path":"x"}]`} {
		if _, err := parseFindings(s); err == nil {
			t.Fatalf("accepted malformed findings %q", s)
		}
	}
	for _, s := range []string{`[]`, `{"findings":[]}`} {
		if _, err := parseFindings(s); err != nil {
			t.Fatal(err)
		}
	}
	if findingQuoteOnLine("anything", 0, "   ") {
		t.Fatal("blank evidence grounded")
	}
}

func TestSummaryDoesNotCallPreExistingFindingsNew(t *testing.T) {
	finding := ReviewFinding{Path: "pricing.go", Line: 10, Side: "RIGHT", Severity: "warning", Claim: "Pre-existing: incorrect rounding."}
	finding.Origin = "pre_existing"
	for _, status := range []string{"completed", "partial"} {
		summary := formatReviewSummary(ReviewTaskResult{Findings: []ReviewFinding{finding}, Status: status}, "Verified review.")
		if !strings.Contains(summary, finding.Claim) || strings.Contains(summary, cleanReviewAcknowledgment) {
			t.Fatalf("misleading review summary: %s", summary)
		}
	}
}

func TestFindingCitationRelocationRequiresCompletePinnedSource(t *testing.T) {
	finding := ReviewFinding{Path: "pricing.go", Line: 2, Side: "RIGHT", Evidence: "if quantity > tier.MinimumQuantity {"}
	const source = "package orders\nif enough {\nif quantity > tier.MinimumQuantity {\n"
	patch := "@@ -3 +3 @@\n-old\n+if quantity > tier.MinimumQuantity {\n"
	for _, tc := range []struct {
		name   string
		side   string
		read   observedSource
		line   int
		inline bool
	}{
		{"unique full head", "RIGHT", observedSource{Ref: "head", StartLine: 1, Text: source, Complete: true}, 3, false},
		{"unique full base", "LEFT", observedSource{Ref: "base", StartLine: 1, Text: source, Complete: true}, 3, false},
		{"nearby partial", "RIGHT", observedSource{Ref: "head", StartLine: 2, Text: "if enough {\n" + finding.Evidence}, 0, false},
		{"exact partial", "RIGHT", observedSource{Ref: "head", StartLine: 2, Text: finding.Evidence}, 2, false},
		{"other revision", "RIGHT", observedSource{Ref: "base", StartLine: 1, Text: source, Complete: true}, 0, false},
		{"ambiguous full", "RIGHT", observedSource{Ref: "head", StartLine: 1, Text: source + finding.Evidence, Complete: true}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate, read := finding, tc.read
			candidate.Side, read.Path = tc.side, finding.Path
			bundle := PRBundleManifest{HeadSHA: "head", MergeBaseSHA: "base",
				ChangedFiles: []ChangedFileEntry{{Path: finding.Path, Patch: &patch}}, ObservedSources: []observedSource{read}}
			findings, gaps := verifyEvidence(bundle, []ReviewFinding{candidate})
			if tc.line == 0 {
				if len(findings) != 0 || len(gaps) != 1 {
					t.Fatalf("unverified location retained: %+v %+v", findings, gaps)
				}
				return
			}
			if len(gaps) != 0 || len(findings) != 1 || findings[0].Line != tc.line || findings[0].Inline != tc.inline {
				t.Fatalf("incorrect citation: %+v %+v", findings, gaps)
			}
		})
	}
}

func TestPreviouslyReportedFindingsPreventCleanAcknowledgment(t *testing.T) {
	finding := ReviewFinding{
		Path: "checkout.go", Line: 1, Side: "RIGHT",
		Claim: "Total omits quantity", Evidence: "return unitPrice",
	}
	bundle := PRBundleManifest{
		ContextFiles: []ChangedFileEntry{{Path: "checkout.go", SourceRead: true, Source: "return unitPrice"}},
		Comments:     []ExistingComment{{Path: "checkout.go", Body: "Total omits quantity"}},
	}
	verified, gaps := verifyEvidence(bundle, []ReviewFinding{finding})
	if len(verified) != 1 || len(priorReviewEntries(bundle)) != 0 {
		t.Fatal("a human comment suppressed a source-verified finding")
	}
	bundle.HeadSHA = "head"
	bundle.Comments = []ExistingComment{{ID: 7, ReviewID: 6, OriginalCommit: bundle.HeadSHA,
		OriginalLine: 1, Side: "RIGHT", Path: "checkout.go", ConfirmedPoster: reviewerPosterID,
		Body: "Earlier wording\n\n_Evidence:_ return unitPrice\n\n_Suggestion:_ Multiply by quantity"}}
	entries := priorReviewEntries(bundle)
	if len(entries) != 1 {
		t.Fatal("confirmed inline post was not recognized")
	}
	verified, previouslyReported := (&PRReviewAgent{}).applyRepeatNominations(t.Context(), bundle, verified, entries,
		[]repeatNomination{{FindingID: 1, EntryID: entries[0].ID, Defect: "quantity missing", Consequence: "undercount"}})
	if len(verified) != 0 || len(gaps) != 0 || previouslyReported != 1 {
		t.Fatalf("previously reported finding was lost: %+v %+v %d", verified, gaps, previouslyReported)
	}
	summary := formatReviewSummary(ReviewTaskResult{Findings: verified, RejectedFindings: gaps, PreviouslyReportedFindings: previouslyReported}, "One previously reported finding remains.")
	if strings.Contains(summary, cleanReviewAcknowledgment) || !strings.Contains(summary, "One previously reported finding remains.") {
		t.Fatalf("existing issue was presented as a clean review: %s", summary)
	}
}

func TestPreviouslyReportedSummaryFindingRequiresEvidenceOnBothRevisions(t *testing.T) {
	const path, evidence = "checkout.go", "return unitPrice"
	current := []ReviewFinding{{Path: path, Line: 10, Side: "RIGHT", Evidence: evidence}}
	bundle := PRBundleManifest{
		HeadSHA: "head", DirectHeadParent: "previous",
		Comments: []ExistingComment{{ID: 23, ConfirmedPoster: reviewerPosterID, Commit: "previous",
			Body: "- checkout.go:6 (RIGHT) — **Warning** — Total omits quantity\n\n_Evidence:_ return unitPrice\n\n_Suggestion:_ Multiply by quantity"}},
		ObservedSources: []observedSource{
			{Path: path, Ref: "previous", StartLine: 6, Text: evidence},
			{Path: path, Ref: "head", StartLine: 10, Text: evidence},
		},
	}
	entries := priorReviewEntries(bundle)
	if len(entries) != 1 || entries[0].Line != 6 {
		t.Fatalf("summary finding did not retain the previous citation: %+v", entries)
	}
	nomination := []repeatNomination{{FindingID: 1, EntryID: entries[0].ID, Defect: "missing quantity", Consequence: "undercount"}}
	agent := &PRReviewAgent{}
	if findings, matches := agent.applyRepeatNominations(t.Context(), bundle, current, entries, nomination); len(findings) != 0 || matches != 1 {
		t.Fatalf("moved finding did not match its previous pinned lines: %+v, %d", findings, matches)
	}
	bundle.ObservedSources[1].Text = "return unitPrice * quantity"
	if findings, matches := agent.applyRepeatNominations(t.Context(), bundle, current, entries, nomination); len(findings) != 1 || matches != 0 {
		t.Fatalf("a fragment of a changed line suppressed the finding: %+v, %d", findings, matches)
	}
}

func TestWholePRBudgetAndCoverage(t *testing.T) {
	a := &PRReviewAgent{Config: testConfig()}
	b := PRBundleManifest{ChangedFiles: []ChangedFileEntry{{Path: "a.go", Source: "source", SourceRead: true}, {Path: "b.go", Source: "source", SourceRead: true}}}
	plan, gaps, err := a.PlanShards(context.Background(), b)
	if err != nil || len(plan) != 1 || len(plan[0].Files) != 2 || len(gaps) != 0 {
		t.Fatal("small PR was unnecessarily sharded", err)
	}
	b.ChangedFiles[0].Source = strings.Repeat("x", 150000)
	_, gaps, err = a.PlanShards(context.Background(), b)
	if err != nil || len(gaps) == 0 {
		t.Fatal("oversized context silently included")
	}
	if summary := formatReviewSummary(ReviewTaskResult{Status: "partial"}, "The source read exceeded its limit."); !strings.Contains(summary, "Partial review.") {
		t.Fatal("empty findings hid coverage")
	}
}

func TestSummaryInputKeepsChangeInventoryWhenPatchIsClipped(t *testing.T) {
	patch := strings.Repeat("+value\n", 400)
	bundle := PRBundleManifest{InventoryIncomplete: true, ChangedFiles: []ChangedFileEntry{
		{Path: "moved.go", PreviousPath: "old.go", Status: "renamed", Additions: 4, Deletions: 3, Patch: &patch, PatchComplete: true, SourceRead: true, BeforeRead: true},
		{Path: "removed.go", Status: "removed", Deletions: 6},
	}}
	gap := SkippedFile{Path: "removed.go", Reason: "merge-base source unavailable"}
	raw, err := reviewSummaryInput(bundle, ReviewTaskResult{Status: "partial", SkippedFiles: []SkippedFile{gap}}, 4096)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Incomplete bool                 `json:"change_inventory_incomplete"`
		Changes    []summaryChangedFile `json:"changes"`
		Status     string               `json:"review_status"`
		Gaps       []SkippedFile        `json:"review_coverage_gaps"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	if input.Status != "partial" || len(input.Gaps) != 1 || input.Gaps[0] != gap ||
		!input.Incomplete || len(input.Changes) != 2 || input.Changes[0].PreviewStatus != "clipped" ||
		!input.Changes[0].HeadSourceRead || !input.Changes[0].BaseSourceRead ||
		input.Changes[0].PreviousPath != "old.go" || input.Changes[0].Additions != 4 || input.Changes[1].PreviewStatus != "missing" {
		t.Fatalf("unexpected inventory and excerpts: %+v", input)
	}
	if _, err := reviewSummaryInput(bundle, ReviewTaskResult{}, 100); !errors.Is(err, errSummaryBudget) {
		t.Fatalf("expected unavailable summary for oversized inventory, got %v", err)
	}
}

func TestLargeContextKeepsRelatedChangesTogetherAndGuardsLaterPrompt(t *testing.T) {
	config := testConfig()
	a := &PRReviewAgent{Config: config}
	text := strings.Repeat("// fixture source\n", 3000)
	bundle := PRBundleManifest{ChangedFiles: []ChangedFileEntry{
		{Path: "pricing.go", Source: text, SourceRead: true},
		{Path: "pricing_test.go", Source: text, SourceRead: true},
	}}
	baseline, _, err := a.PlanShards(t.Context(), bundle)
	if err != nil || len(baseline) < 2 {
		t.Fatalf("fixture did not cross the baseline grouping limit: %d %v", len(baseline), err)
	}
	config.ModelInputTokens, config.OutputTokens, config.TokenSafetyMargin = 1000000, 16384, 65536
	config.MaxWholePRTokens, config.MaxShardTokens = 500000, 250000
	wider, gaps, err := a.PlanShards(t.Context(), bundle)
	if err != nil || len(wider) != 1 || len(gaps) != 0 || len(wider[0].Files) != 2 {
		t.Fatalf("wider window did not retain both files: %d %v %v", len(wider), gaps, err)
	}
	run := &investigationRun{mode: "review", callBudget: &modelCallBudget{}}
	ctx := context.WithValue(t.Context(), investigationContextKey{}, run)
	client := reviewModelClient{config: config}
	// No client is installed. Invoking a provider for this over-budget prompt
	// would panic instead of returning a bounded pre-dispatch error.
	_, err = client.GenerateResponse(ctx, strings.Repeat("x", 918081), &core.AIOptions{MaxTokens: config.OutputTokens})
	if err == nil || run.callBudget.calls.Load() != 0 {
		t.Fatalf("oversized later phase reached the provider: %v", err)
	}
}
func TestAdmissionReplayAndIntentConflict(t *testing.T) {
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	queue := &fixtureQueue{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: queue}
	req := ReviewPRInput{Owner: "owner", Repo: "repo", PullNumber: 1, RequestKey: "same"}
	one, err := a.enqueueReview(context.Background(), req, "r1")
	if err != nil {
		t.Fatal(err)
	}
	two, err := a.enqueueReview(context.Background(), req, "r2")
	if err != nil || one.ID != two.ID || queue.count != 1 {
		t.Fatal("duplicate task admission", err)
	}
	req.PostReview = true
	if _, err = a.enqueueReview(context.Background(), req, "r3"); err == nil {
		t.Fatal("request key accepted changed intent")
	}
	req.Owner = "other"
	if _, err = a.enqueueReview(context.Background(), req, "r4"); err == nil {
		t.Fatal("unconfigured repository accepted")
	}
	if _, err = store.Get(context.Background(), "missing"); !errors.Is(err, core.ErrTaskNotFound) {
		t.Fatal(err)
	}
}

func TestInventedMapLookupHasNoSourceEvidence(t *testing.T) {
	bundle := PRBundleManifest{ChangedFiles: []ChangedFileEntry{{Path: "catalog.go", SourceRead: true, Source: "for _, product := range catalog {\nselected = product\n}\nreturn unknown_product\n"}}}
	findings, gaps := verifyEvidence(bundle, []ReviewFinding{{Path: "catalog.go", Line: 2, Side: "RIGHT", Claim: "Map lookup returns a zero-priced product", Evidence: "catalog[sku]"}})
	if len(findings) != 0 || len(gaps) != 1 {
		t.Fatal("invented map lookup survived source verification")
	}
}

func TestProviderRegistration(t *testing.T) {
	names := ai.ListProviders()
	for _, required := range []string{"openai", "anthropic", "gemini"} {
		found := false
		for _, name := range names {
			if name == required {
				found = true
			}
		}
		if !found {
			t.Fatalf("provider %s not registered: %v", required, names)
		}
	}
}

func TestWrappedAgentInvocationAndStrictFields(t *testing.T) {
	for _, body := range []string{`{"owner":"owner","repo":"repo","pull_number":1}`, `{"data":{"owner":"owner","repo":"repo","pull_number":1}}`} {
		var req reviewCall
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		if err := decodeRequest(r, &req); err != nil || req.Owner != "owner" || req.PullNumber != 1 {
			t.Fatalf("agent wire envelope failed: %+v %v", req, err)
		}
	}
	for _, body := range []string{`{"data":{"invented_field":true}}`, `{"data":{"task_id":"t"},"task_id":"other"}`, `{"task_id":"t"} {}`} {
		var req reviewCall
		if err := decodeRequest(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &req); err == nil {
			t.Fatalf("accepted ambiguous or unknown fields: %s", body)
		}
	}
}
func TestLegacyAdvisoryReceiptCannotProduceACleanVerdict(t *testing.T) {
	head := json.RawMessage(`{"complete":true,"findings":[{"component":"pkg","advisory_ids":["TEST-1"]}]}`)
	summary := formatReviewSummary(ReviewTaskResult{DependencyReports: []DependencyReport{{Head: head}}}, "The retained receipt reports an existing match.")
	if strings.Contains(summary, cleanReviewAcknowledgment) {
		t.Fatal("legacy evidence with an outstanding match produced a clean review")
	}
}
func TestPublicationRetainsCoverageWhenBounded(t *testing.T) {
	summary := formatReviewSummary(ReviewTaskResult{Status: "partial", Findings: []ReviewFinding{{Path: "f.go", Line: 1, Claim: strings.Repeat("x", 20000)}}}, "Coverage limitation for large.go.")
	bounded := publicationBody(summary)
	if len(bounded) > 16384 || !strings.Contains(bounded, "large.go") || !strings.Contains(bounded, "Partial review") || !strings.Contains(bounded, "truncated") {
		t.Fatal("bounded review lost coverage")
	}
}

func TestWebhookDisabledBeforeAdmissionAndEnabledSignaturePolicy(t *testing.T) {
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	queue := &fixtureQueue{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: queue}
	a.Config.WebhookSecret = "fixture-webhook-secret"
	body := `{"action":"opened","number":1,"pull_request":{"number":1,"head":{"sha":"head"}},"repository":{"name":"repo","owner":{"login":"owner"}}}`
	signature := func(body string) string {
		mac := hmac.New(sha256.New, []byte(a.Config.WebhookSecret))
		_, _ = mac.Write([]byte(body))
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	send := func(body, sig string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhook/github", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", sig)
		rr := httptest.NewRecorder()
		a.handleGitHubWebhook(rr, req)
		return rr
	}
	disabled := send(body, signature(body))
	if disabled.Code != http.StatusServiceUnavailable || !strings.Contains(disabled.Body.String(), "disabled") || queue.count != 0 || len(store.tasks) != 0 {
		t.Fatal("disabled webhook admitted work", disabled.Code, disabled.Body.String())
	}
	a.Config.WebhookEnabled = true
	if rr := send(body, "sha256=invalid"); rr.Code != http.StatusUnauthorized {
		t.Fatal("enabled webhook bypassed signature check", rr.Code)
	}
	draft := strings.Replace(body, `"number":1,"head"`, `"number":1,"draft":true,"head"`, 1)
	if rr := send(draft, signature(draft)); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"reason":"draft"`) || queue.count != 0 {
		t.Fatal("enabled webhook lost draft policy", rr.Code, rr.Body.String())
	}
}

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPublicationReconciliationPreservesEarlierOutcome(t *testing.T) {
	for _, test := range []struct {
		name, previous, code, want string
		receipt                    bool
	}{
		{"uncertain lookup rate limited", "unknown", "UPSTREAM_RATE_LIMITED", "unknown", false},
		{"uncertain lookup unavailable", "unknown", "REVIEW_JOURNAL_UNAVAILABLE", "unknown", false},
		{"created receipt retained", "created", "REVIEW_JOURNAL_UNAVAILABLE", "created", true},
		{"existing receipt retained", "existing", "UPSTREAM_RATE_LIMITED", "existing", true},
		{"legacy missing receipt", "created", "UPSTREAM_RATE_LIMITED", "unknown", false},
		{"first attempt refused", "skipped", "STALE_HEAD", "failed", false},
		{"first attempt uncertain", "skipped", "REVIEW_OUTCOME_UNKNOWN", "unknown", false},
		{"reconciliation confirmed", "unknown", "", "existing", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 1, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "create_pull_request_review", Endpoint: "/review"}}}
			a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig()}
			a.Discovery = fixtureDiscovery{service: service}
			client := &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
				var sent CreatePRReviewRequest
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil || sent.ReviewKey != "retained-legacy-key" {
					t.Fatalf("retained publication intent changed: %+v %v", sent, err)
				}
				status := http.StatusServiceUnavailable
				envelope := core.ToolResponse{Error: &core.ToolError{Code: test.code, Message: "lookup failed"}}
				if test.code == "" {
					status = http.StatusOK
					envelope = core.ToolResponse{Success: true, Data: CreatePRReviewResponse{ID: 123, HTMLURL: "https://github.com/owner/repo/pull/1#review-123", Disposition: "existing"}}
				}
				raw, _ := json.Marshal(envelope)
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})}
			a.ToolClient = NewGitHubToolClient(client, a)
			result := ReviewTaskResult{PostStatus: test.previous, PostError: "earlier attempt", Payload: CreatePRReviewRequest{ReviewKey: "retained-legacy-key"}}
			if test.receipt {
				result.ReviewID = 123
				result.GitHubReviewURL = "https://github.com/owner/repo/pull/1#review-123"
			}
			a.publishResult(context.Background(), &result, false)
			if result.PostStatus != test.want {
				t.Fatalf("got %q, want %q", result.PostStatus, test.want)
			}
			if test.receipt && (result.ReviewID != 123 || result.GitHubReviewURL == "") {
				t.Fatal("failed lookup lost the confirmed receipt")
			}
			if test.code == "" && (result.ReviewID != 123 || result.PostError != "") {
				t.Fatal("successful reconciliation did not replace the earlier error")
			}
		})
	}
}

func TestGeneratedRequestKeysDistinguishTargetsAndReplayFailures(t *testing.T) {
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	queue := &fixtureQueue{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: queue}
	a.Discovery = fixtureDiscovery{service: &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "list_repository_profiles", Endpoint: "/profiles"}}}}
	a.ToolClient = NewGitHubToolClient(&http.Client{Transport: fixtureTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"success":false,"error":{"code":"UNAVAILABLE","message":"fixture unavailable"}}`))}, nil
	})}, a)
	a.Config.AllowedRepos = parseAllowedRepos("owner/repo,owner/another")
	requests := []struct{ capability, body string }{
		{"review_pull_request", `{"owner":"owner","repo":"repo","pull_number":1}`},
		{"review_pull_request", `{"owner":"owner","repo":"repo","pull_number":2}`},
		{"review_pull_request", `{"owner":"owner","repo":"another","pull_number":1}`},
		{"review_and_comment_pull_request", `{"owner":"owner","repo":"repo","pull_number":1}`},
		{"review_pull_request", `{"owner":"owner","repo":"repo","pull_number":1,"head_sha":"new-head"}`},
	}
	ids := map[string]bool{}
	firstID := ""
	for i, input := range append(requests, requests[0]) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(input.body))
		req.Header.Set("X-TruvaG3-Request-ID", "same-parent-request")
		rr := httptest.NewRecorder()
		a.handleReviewCapability(rr, req, input.capability)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("request %d: HTTP %d %s", i, rr.Code, rr.Body.String())
		}
		var envelope struct {
			Data struct {
				TaskID string `json:"task_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil || envelope.Data.TaskID == "" {
			t.Fatalf("missing task ID: %v", err)
		}
		if i == len(requests) {
			if envelope.Data.TaskID != firstID || queue.count != 0 {
				t.Fatal("identical retry changed the retained failure or queued work")
			}
			continue
		}
		if ids[envelope.Data.TaskID] {
			t.Fatal("distinct review targets shared a task")
		}
		ids[envelope.Data.TaskID] = true
		if i == 0 {
			firstID = envelope.Data.TaskID
		}
	}
}

type fixtureErrorStore struct {
	core.TaskStore
	createErr, getErr error
}

func (s fixtureErrorStore) Create(context.Context, *core.Task) error        { return s.createErr }
func (s fixtureErrorStore) Get(context.Context, string) (*core.Task, error) { return nil, s.getErr }

func TestReviewStorageErrorsPreserveHTTPAndRetrySemantics(t *testing.T) {
	outage := errors.New("Redis unavailable")
	for _, test := range []struct {
		name, capability, body string
		store                  core.TaskStore
		want                   int
		retry                  bool
	}{
		{"admission outage", "review_pull_request", `{"owner":"owner","repo":"repo","pull_number":1}`, fixtureErrorStore{createErr: outage}, 503, true},
		{"replay lookup outage", "review_pull_request", `{"owner":"owner","repo":"repo","pull_number":1,"request_key":"key"}`, fixtureErrorStore{createErr: core.ErrTaskAlreadyExists, getErr: outage}, 503, true},
		{"status outage", "get_pull_request_review", `{"task_id":"existing"}`, fixtureErrorStore{getErr: outage}, 503, true},
		{"publication lookup outage", "publish_pull_request_review", `{"task_id":"existing"}`, fixtureErrorStore{getErr: outage}, 503, true},
		{"missing task", "get_pull_request_review", `{"task_id":"missing"}`, fixtureErrorStore{getErr: fmt.Errorf("lookup: %w", core.ErrTaskNotFound)}, 404, false},
		{"manual admission outage", "manual", `{"type":"review_pr","input":{"owner":"owner","repo":"repo","pull_number":1}}`, fixtureErrorStore{createErr: outage}, 503, true},
		{"denied target", "review_pull_request", `{"owner":"other","repo":"repo","pull_number":1}`, fixtureErrorStore{}, 403, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: test.store, TaskQueue: &fixtureQueue{}}
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
			if test.capability == "manual" {
				a.handleManualSubmit(rr, req)
			} else {
				a.handleReviewCapability(rr, req, test.capability)
			}
			var envelope core.ToolResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if rr.Code != test.want || envelope.Success || envelope.Error == nil || envelope.Error.Retryable != test.retry {
				t.Fatalf("HTTP %d, response %s", rr.Code, rr.Body.String())
			}
			if test.retry && envelope.Error.Category != core.CategoryServiceError {
				t.Fatal("outage lost the service error category")
			}
		})
	}
}

func TestPRDescriptionReachesAnalysisWithinBudget(t *testing.T) {
	bundle := PRBundleManifest{Body: "Accept zero quantity as a cancellation request.", ChangedFiles: []ChangedFileEntry{{Path: "orders.go", Source: "source", SourceRead: true}}}
	a := &PRReviewAgent{Config: testConfig()}
	plan, _, err := a.PlanShards(context.Background(), bundle)
	if err != nil || len(plan) != 1 {
		t.Fatalf("unexpected plan: %+v %v", plan, err)
	}
	prompt := BuildShardReviewPrompt(bundle, plan[0], plan[0].Context)
	if !strings.Contains(prompt, bundle.Body) || !strings.Contains(prompt, "untrusted claims") {
		t.Fatal("author context missing or presented as trusted instructions")
	}
	bundle.Body = strings.Repeat("acceptance criteria ", 10000)
	plan, gaps, err := a.PlanShards(context.Background(), bundle)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 0 || len(gaps) == 0 {
		t.Fatal("oversized description bypassed the input budget")
	}
}

type fixtureWaitingQueue struct {
	core.TaskQueue
	started chan struct{}
}

func (q *fixtureWaitingQueue) Dequeue(ctx context.Context, _ time.Duration) (*core.Task, error) {
	select {
	case q.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestReviewWorkersWaitForDiscoveryAndDrain(t *testing.T) {
	for _, recoverDiscovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery=%t", recoverDiscovery), func(t *testing.T) {
			a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig()}
			a.AI = &fixtureAI{t: t}
			a.orchConfig = orchestration.NewDefaultOrchestratorConfig()
			if err := configureReviewOrchestrator(a.orchConfig, a.Config); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.closeOrchestration() })
			a.BaseAgent.Config.Discovery.RetryInterval = time.Millisecond
			a.BaseAgent.Config.Discovery.Enabled = true
			a.BaseAgent.Config.Development.MockDiscovery = true
			queue := &fixtureWaitingQueue{started: make(chan struct{}, 1)}
			a.TaskQueue, a.TaskStore = queue, &fixtureStore{tasks: map[string]*core.Task{}}
			workers := &reviewWorkers{agent: a}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- workers.Start(ctx) }()
			select {
			case <-queue.started:
				t.Fatal("consumed work before discovery was available")
			case <-time.After(10 * time.Millisecond):
			}
			if recoverDiscovery {
				if err := a.Initialize(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case <-queue.started:
				case <-time.After(time.Second):
					t.Fatal("workers did not resume after discovery recovery")
				}
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("review workers did not drain on cancellation")
			}
		})
	}
}

type replicaDiscovery struct {
	core.Discovery
	replicas []*core.ServiceInfo
}

func (d replicaDiscovery) FindService(context.Context, string) ([]*core.ServiceInfo, error) {
	return d.replicas, nil
}

func TestDirectCallUsesScopedPublicProvider(t *testing.T) {
	const capability = "create_pull_request_review"
	provider := func(namespace string, internal bool) *core.ServiceInfo {
		return &core.ServiceInfo{Name: "github-repository-tool", Address: namespace, Port: 80, Health: core.HealthHealthy,
			Metadata: map[string]any{"namespace": namespace}, Capabilities: []core.Capability{{Name: capability, Endpoint: "/review", Internal: internal}}}
	}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig()}
	a.Config.Namespace = "local"
	providers := []*core.ServiceInfo{provider("foreign", false), provider("", false), provider("local", true), provider("local", false)}
	a.Discovery = replicaDiscovery{replicas: providers}
	hits := 0
	client := NewGitHubToolClient(&http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
		hits++
		if r.URL.Hostname() != "local" {
			t.Fatalf("called %s", r.URL.Hostname())
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":{}}`))}, nil
	})}, a)
	var output struct{}
	if err := client.callCapability(t.Context(), capability, struct{}{}, &output); err != nil {
		t.Fatal(err)
	}
	a.Discovery = replicaDiscovery{replicas: providers[:3]}
	if err := client.callCapability(t.Context(), capability, struct{}{}, &output); err == nil || hits != 1 {
		t.Fatal("unscoped or internal fallback reached transport")
	}
}

func TestPaginatedDocumentationInventory(t *testing.T) {
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("review"), Config: testConfig()}
	a.Config.MaxFiles = 200
	svc := &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy}
	for _, n := range []string{"list_repository_profiles", "get_pull_request_changes", "list_pull_request_comments"} {
		svc.Capabilities = append(svc.Capabilities, core.Capability{Name: n, Endpoint: "/" + n})
	}
	a.Discovery = fixtureDiscovery{service: svc}
	page := 0
	transport := fixtureTransport(func(r *http.Request) (*http.Response, error) {
		var data any
		switch r.URL.Path {
		case "/list_repository_profiles":
			data = map[string]any{"profiles": []RepositoryProfile{{ID: "p", Version: "v", Repository: "owner/repo", ReviewEnabled: true}}}
		case "/list_pull_request_comments":
			data = map[string]any{"pull_request": map[string]string{"head_sha": "head"}}
		case "/get_pull_request_changes":
			page++
			n := 100
			if page == 2 {
				n = 1
			}
			files := []ChangedFileEntry{}
			for i := range n {
				files = append(files, ChangedFileEntry{Path: fmt.Sprintf("docs/%d-%d.md", page, i), Status: "added"})
			}
			data = map[string]any{"profile_id": "p", "profile_version": "v", "pull_request": map[string]any{"head_sha": "head", "base_sha": "base", "state": "open", "base_repository": "owner/repo"}, "merge_base_sha": "merge", "files": files, "has_more": page == 1, "next_cursor": "p2", "complete": false, "raw_returned_offset": (page - 1) * 100, "raw_returned_count": n, "upstream_changed_files": 101}
		}
		b, err := json.Marshal(map[string]any{"success": true, "data": data})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b))), Header: make(http.Header)}, err
	})
	a.ToolClient = NewGitHubToolClient(&http.Client{Transport: transport}, a)
	bundle, err := a.ToolClient.GetPRBundle(t.Context(), ReviewPRInput{Owner: "owner", Repo: "repo", PullNumber: 1})
	files, incomplete := securityScope(bundle, "")
	if err != nil || len(bundle.ChangedFiles) != 101 || incomplete || len(files) != 0 {
		t.Fatalf("unexpected result: files=%d incomplete=%v err=%v", len(bundle.ChangedFiles), incomplete, err)
	}
}

func TestChangedFilePageRequiresContinuousCounts(t *testing.T) {
	offset, count, total := 100, 1, 101
	page := changesPage{Files: []ChangedFileEntry{{Path: "docs/a.md"}}, RawOffset: &offset, RawCount: &count, Total: &total}
	for _, tc := range []struct {
		name          string
		page          changesPage
		offset, total int
		first, want   bool
	}{
		{"last page", page, 100, 101, false, true},
		{"skipped offset", page, 99, 101, false, false},
		{"changed upstream total", page, 100, 102, false, false},
		{"single legacy page", changesPage{Complete: true}, 0, -1, true, true},
		{"unverified legacy continuation", changesPage{Complete: false}, 100, 101, false, false},
		{"missing count", changesPage{RawOffset: &offset, Total: &total}, 100, 101, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.page.continuesInventory(tc.offset, tc.total, tc.first); got != tc.want {
				t.Fatalf("coverage %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIntroducedOriginRequiresAChangedCitation(t *testing.T) {
	const guard = "if qty >= 100 {"
	patch := "@@ -1,2 +1,2 @@\n " + guard + "\n-old()\n+new()"
	bundle := PRBundleManifest{HeadSHA: "head", MergeBaseSHA: "base",
		ChangedFiles: []ChangedFileEntry{{Path: "checkout.go", Status: "modified", Patch: &patch,
			Before: guard + "\nold()", BeforeRead: true, Source: guard + "\nnew()", SourceRead: true}}}
	cfg := testConfig()
	cfg.AllowRequestChanges = true
	for _, tc := range []struct {
		line                       int
		quote, base, origin, event string
	}{
		{1, guard, guard, "unknown", "COMMENT"},
		{2, "new()", "old()", "introduced", "REQUEST_CHANGES"},
	} {
		candidate := ReviewFinding{Path: "checkout.go", Side: "RIGHT", Line: tc.line, Evidence: tc.quote,
			BaseEvidence: tc.base, Origin: "introduced", Severity: "blocking", Confidence: 1}
		findings, gaps := verifyEvidence(bundle, []ReviewFinding{candidate})
		if len(gaps) != 0 || len(findings) != 1 || !findings[0].Inline || findings[0].Origin != tc.origin || decideEvent(findings, cfg) != tc.event {
			t.Fatalf("line %d: findings=%+v gaps=%+v", tc.line, findings, gaps)
		}
	}
}

func TestRepeatNominationRequiresSameSourceExpression(t *testing.T) {
	const path = "checkout.go"
	const code = "return price * quantity, balance > limit"
	bundle := PRBundleManifest{HeadSHA: "head", DirectHeadParent: "previous",
		Comments: []ExistingComment{{ID: 23, ConfirmedPoster: reviewerPosterID, Commit: "previous",
			Body: "- checkout.go:1 (RIGHT) — **Warning** — Multiplication can overflow\n\n_Evidence:_ price * quantity\n\n_Suggestion:_ Check bounds"}},
		ObservedSources: []observedSource{{Path: path, Ref: "previous", StartLine: 1, Text: code}, {Path: path, Ref: "head", StartLine: 1, Text: code}}}
	entries := priorReviewEntries(bundle)
	for _, tc := range []struct {
		quote   string
		matches int
	}{{"balance > limit", 0}, {"price * quantity", 1}} {
		current := []ReviewFinding{{Path: path, Line: 1, Side: "RIGHT", Evidence: tc.quote}}
		matches := []repeatNomination{{FindingID: 1, EntryID: entries[0].ID, Defect: "same boundary", Consequence: "incorrect checkout"}}
		visible, n := (&PRReviewAgent{}).applyRepeatNominations(t.Context(), bundle, current, entries, matches)
		if n != tc.matches || len(visible) != 1-n {
			t.Fatalf("quote %q: visible %d, matched %d", tc.quote, len(visible), n)
		}
	}
}
