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
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
)

func TestCommentWebhookSignatureGateAndStableCommentDedup(t *testing.T) {
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	queue := &fixtureQueue{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: queue}
	cache := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	a.webhookTasks = &webhookTasks{client: client}
	a.TaskStore = webhookTaskStore{TaskStore: store, webhooks: a.webhookTasks}
	a.Config.WebhookSecret = "fixture-secret"
	body := `{"action":"created","repository":{"full_name":"owner/repo"},"pull_request":{"number":1},"comment":{"id":11,"in_reply_to_id":10,"user":{"login":"untrusted"},"body":"untrusted"}}`
	send := func(event, body string, valid bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/webhook/github", strings.NewReader(body))
		r.Header.Set("X-GitHub-Event", event)
		mac := hmac.New(sha256.New, []byte(a.Config.WebhookSecret))
		_, _ = mac.Write([]byte(body))
		sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !valid {
			sig = "invalid"
		}
		r.Header.Set("X-Hub-Signature-256", sig)
		rr := httptest.NewRecorder()
		a.handleGitHubWebhook(rr, r)
		return rr
	}
	if got := send("pull_request_review_comment", body, true); got.Code != 503 || queue.count != 0 {
		t.Fatal("disabled hook admitted comment")
	}
	a.Config.WebhookEnabled = true
	if got := send("pull_request_review_comment", body, false); got.Code != 401 || queue.count != 0 {
		t.Fatal("unsigned comment admitted")
	}
	for range 2 {
		if got := send("pull_request_review_comment", body, true); got.Code != 202 {
			t.Fatalf("comment submit: %d %s", got.Code, got.Body.String())
		}
	}
	// A fresh worker can claim the persisted delivery even when no message
	// ever reached the ordinary task queue.
	restarted := &webhookTasks{client: client}
	task, err := restarted.claim(t.Context())
	if err != nil || task == nil || task.Type != commentTaskType || task.Input["body"] != nil || task.Input["user"] != nil {
		t.Fatalf("recover admitted reply: %+v, %v", task, err)
	}
	if next, err := restarted.claim(t.Context()); err != nil || next != nil {
		t.Fatalf("redelivery admitted a second worker: %+v, %v", next, err)
	}
	issue := `{"action":"created","repository":{"full_name":"owner/repo"},"issue":{"number":1},"comment":{"id":12}}`
	if got := send("issue_comment", issue, true); got.Code != 200 || queue.count != 0 {
		t.Fatal("regular issue processed as PR")
	}
	edited := strings.Replace(body, `"created"`, `"edited"`, 1)
	if got := send("pull_request_review_comment", edited, true); got.Code != 200 || queue.count != 0 {
		t.Fatal("edited event processed")
	}
}

func TestOwnOrPendingCommentNeverInvokesModel(t *testing.T) {
	for _, test := range []struct {
		origin, reason, wantStatus, wantReason string
		eligible, complete                     bool
	}{
		{origin: "automation", reason: "outgoing_comment", wantStatus: "skipped", wantReason: "outgoing_comment", complete: true},
		{origin: "pending", reason: "pending_write", wantStatus: "blocked", wantReason: "pending_write"},
		{origin: "external", reason: "incomplete_thread", wantStatus: "skipped", wantReason: "incomplete_thread", eligible: true},
		{origin: "human", reason: "addressed", wantStatus: "skipped", wantReason: "draft", eligible: true, complete: true},
	} {
		t.Run(test.wantReason, func(t *testing.T) {
			calls := 0
			transport := fixtureTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				var data any
				switch r.URL.Path {
				case "/list_repository_profiles":
					data = map[string]any{"profiles": []RepositoryProfile{{ID: "p", Repository: "owner/repo", ReviewEnabled: true}}}
				case "/get_pull_request_comment_context":
					thread := commentThread{Origin: test.origin, Reason: test.reason, Eligible: test.eligible, Complete: test.complete}
					thread.PR.Draft = true
					data = thread
				default:
					t.Fatalf("ineligible comment triggered source/model/publication: %s", r.URL.Path)
				}
				raw, _ := json.Marshal(map[string]any{"success": true, "data": data})
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})
			a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig()}
			a.Config.ReviewDrafts = false
			a.AI = &fixtureAI{t: t} // This fixture fails if called with a discussion prompt.
			svc := &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy}
			for _, name := range []string{"list_repository_profiles", "get_pull_request_comment_context"} {
				svc.Capabilities = append(svc.Capabilities, core.Capability{Name: name, Endpoint: "/" + name})
			}
			a.Discovery = fixtureDiscovery{service: svc}
			a.ToolClient = NewGitHubToolClient(&http.Client{Transport: transport}, a)
			task := core.NewTaskWithTimeout("response", commentTaskType, map[string]any{"owner": "owner", "repo": "repo", "pull_number": 1, "comment_id": 11, "comment_kind": "review_comment"}, time.Minute)
			if err := a.HandleCommentResponse(context.Background(), task, nil); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || a.AI.(*fixtureAI).calls != 0 {
				t.Fatal("ineligible comment reached model")
			}
			result, ok := task.Result.(commentResponseResult)
			if !ok || result.Status != test.wantStatus || result.Reason != test.wantReason || result.PostStatus != "skipped" {
				t.Fatalf("unexpected comment outcome: %+v", task.Result)
			}
		})
	}
}

func TestCommentAnswerRequiresPinnedCurrentEvidence(t *testing.T) {
	sources := []commentSource{{Path: "service.go", Ref: "old", Text: "selected = catalog[0]"}, {Path: "service.go", Ref: "head", Text: "selected = product"}}
	for _, test := range []struct {
		answer commentAnswer
		ok     bool
	}{
		{commentAnswer{Assessment: "fixed", Body: "Fixed.", Evidence: []commentEvidence{{Path: "service.go", Ref: "head", Quote: "selected = product"}}}, true},
		{commentAnswer{Assessment: "fixed", Body: "Fixed."}, false},
		{commentAnswer{Assessment: "still_present", Body: "Still present.", Evidence: []commentEvidence{{Path: "service.go", Ref: "old", Quote: "selected = catalog[0]"}}}, false},
		{commentAnswer{Assessment: "fixed", Body: "Fixed.", Evidence: []commentEvidence{{Path: "service.go", Ref: "head", Quote: "invented source statement"}}}, false},
		{commentAnswer{Assessment: "cannot_verify", Body: "I could not read enough source."}, true},
	} {
		if err := validateCommentAnswer(test.answer, sources, "head"); (err == nil) != test.ok {
			t.Fatalf("evidence validation: %+v %v", test.answer, err)
		}
	}
}

func TestCommentCapabilitiesPublicationPolicyAndTypedTasks(t *testing.T) {
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: &fixtureQueue{}}
	a.registerCommentCapabilities()
	if len(a.GetCapabilities()) != 3 {
		t.Fatal("missing callable response capabilities")
	}
	task := core.NewTaskWithTimeout("wrong", "review_pr", nil, time.Minute)
	_ = store.Create(context.Background(), task)
	for _, name := range []string{"get_pull_request_comment_response", "publish_pull_request_comment_response"} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"task_id":"wrong"}`))
		rr := httptest.NewRecorder()
		a.handleCommentCapability(rr, r, name)
		if rr.Code != 400 {
			t.Fatalf("cross-task access: %s %d", name, rr.Code)
		}
	}
	task = core.NewTaskWithTimeout("draft", commentTaskType, nil, time.Minute)
	task.Status = core.TaskStatusCompleted
	task.Result = commentResponseResult{Input: commentInput{Owner: "owner", Repo: "repo"}, Payload: commentPublication{ReplyKey: "draft"}}
	_ = store.Create(context.Background(), task)
	for _, gate := range []string{"dry_run", "kill_switch"} {
		a.Config.DryRun = gate == "dry_run"
		a.Config.PostingDisabled = gate == "kill_switch"
		rr := httptest.NewRecorder()
		a.handleCommentCapability(rr, httptest.NewRequest("POST", "/", strings.NewReader(`{"task_id":"draft"}`)), "publish_pull_request_comment_response")
		if rr.Code != 403 {
			t.Fatalf("%s bypassed", gate)
		}
	}
}

func TestCommentUnknownReceiptCannotBeDowngraded(t *testing.T) {
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig()}
	client := &http.Client{Transport: fixtureTransport(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("offline") })}
	svc := &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "reply_to_pull_request_comment", Endpoint: "/reply"}}}
	a.Discovery = fixtureDiscovery{service: svc}
	a.ToolClient = NewGitHubToolClient(client, a)
	result := commentResponseResult{PostStatus: "unknown"}
	a.publishComment(context.Background(), &result)
	if result.PostStatus != "unknown" {
		t.Fatal("lost unknown-outcome state")
	}
}

type discussionAI struct {
	calls   int
	private bool
}

func (f *discussionAI) GenerateResponse(_ context.Context, prompt string, options *core.AIOptions) (*core.AIResponse, error) {
	f.calls++
	if f.calls == 1 {
		return &core.AIResponse{Content: `{"plan_id":"fixture-discussion","terminal":true,"steps":[{"step_id":"read-current-root","agent_name":"github-repository-tool","instruction":"Read the current finding location","metadata":{"capability":"read_repository_file","parameters":{"profile_id":"profile","source_commit_sha":"head","path":"catalog.go"}}}]}`}, nil
	}
	if !strings.Contains(prompt, "selected = product") || !strings.Contains(options.SystemPrompt, "untrusted") {
		return nil, fmt.Errorf("missing source or trust boundary")
	}
	if f.private {
		return &core.AIResponse{Content: `{"assessment":"still_present","body":"The current value is fixture-opaque-value.","evidence":[{"path":"catalog.go","ref":"head","quote":"selected = product // fixture-opaque-value"}]}`}, nil
	}
	return &core.AIResponse{Content: `{"assessment":"fixed","body":"The current lookup now selects the matching product.","evidence":[{"path":"catalog.go","ref":"head","quote":"selected = product"}]}`}, nil
}

func TestHumanFollowupDraftRetainsExactPayloadAndPublishesOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		private bool
	}{{"authorized ordinary thread", false}, {"private or legacy thread", true}} {
		t.Run(tc.name, func(t *testing.T) { testHumanFollowup(t, tc.private) })
	}
}

func testHumanFollowup(t *testing.T, private bool) {
	t.Helper()
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	model := &discussionAI{private: private}
	posts := 0
	var sent commentPublication
	transport := fixtureTransport(func(r *http.Request) (*http.Response, error) {
		var data any
		switch r.URL.Path {
		case "/list_repository_profiles":
			data = map[string]any{"profiles": []RepositoryProfile{{ID: "profile", Version: "v1", Repository: "owner/repo", ReviewEnabled: true}}}
		case "/get_pull_request_comment_context":
			var thread commentThread
			thread.AllowSourceReply = !private
			thread.ProfileID, thread.ProfileVersion = "profile", "v1"
			thread.PR.HeadSHA = "head"
			thread.Source = threadComment{ID: 11, AuthorID: 42, Body: "Is this fixed?", InReplyToID: 10}
			thread.Root = threadComment{ID: 10, Path: "catalog.go", CommitSHA: "old", Body: "Incorrect selection"}
			thread.Thread = []threadComment{thread.Root, thread.Source}
			thread.Eligible, thread.Complete, thread.Origin, thread.Fingerprint = true, true, "external", "exact-discussion"
			data = thread
		case "/get_pull_request_changes":
			data = map[string]any{"profile_id": "profile", "profile_version": "v1", "pull_request": map[string]any{"number": 1, "state": "open", "head_sha": "head", "base_sha": "base", "base_repository": "owner/repo"}, "merge_base_sha": "old", "files": []ChangedFileEntry{{Path: "catalog.go", Status: "modified"}}, "complete": true}
		case "/list_pull_request_comments":
			data = map[string]any{"pull_request": map[string]any{"head_sha": "head"}, "complete": true}
		case "/read_repository_file":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if wrapped, ok := req["data"].(map[string]any); ok {
				req = wrapped
			}
			text := "selected = product"
			if private {
				text += " // fixture-opaque-value"
			}
			if req["source_commit_sha"] == "old" {
				text = "selected = catalog[0]"
			}
			data = map[string]any{"profile_id": "profile", "profile_version": "v1", "path": req["path"], "source_commit_sha": req["source_commit_sha"], "content_text": text, "size_bytes": len(text)}
		case "/reply_to_pull_request_comment":
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Fatal(err)
			}
			posts++
			data = commentReceipt{CommentID: 100, AuthorID: 42, Author: "shared-human-account", PosterID: reviewerPosterID, URL: "https://github.com/owner/repo/pull/1#discussion_r100", Disposition: "created"}
		default:
			t.Fatalf("unexpected capability: %s", r.URL.Path)
		}
		raw, _ := json.Marshal(map[string]any{"success": true, "data": data})
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: &fixtureQueue{}}
	a.AI = model
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			w.WriteHeader(404)
			return
		}
		response, err := transport.RoundTrip(r)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer response.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	defer bridge.Close()
	u, _ := url.Parse(bridge.URL)
	var port int
	_, _ = fmt.Sscanf(u.Port(), "%d", &port)
	svc := &core.ServiceInfo{Name: "github-repository-tool", Address: u.Hostname(), Port: port, Health: core.HealthHealthy}
	for _, name := range []string{"list_repository_profiles", "get_pull_request_comment_context", "get_pull_request_changes", "list_pull_request_comments", "read_repository_file", "reply_to_pull_request_comment"} {
		svc.Capabilities = append(svc.Capabilities, core.Capability{Name: name, Endpoint: "/" + name})
	}
	a.Discovery = fixtureDiscovery{service: svc}
	a.ToolClient = NewGitHubToolClient(&http.Client{Transport: transport}, a)
	initializeFixtureOrchestrator(t, a, true)
	draft := httptest.NewRecorder()
	a.handleCommentCapability(draft, httptest.NewRequest("POST", "/", strings.NewReader(`{"owner":"owner","repo":"repo","pull_number":1,"comment_id":11,"comment_kind":"review_comment"}`)), "respond_to_pull_request_comment")
	var envelope struct {
		Success bool `json:"success"`
		Data    struct {
			TaskID string                `json:"task_id"`
			Status core.TaskStatus       `json:"status"`
			Result commentResponseResult `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(draft.Body.Bytes(), &envelope); err != nil || draft.Code != 200 || !envelope.Success || envelope.Data.Status != core.TaskStatusCompleted || a.TaskQueue.(*fixtureQueue).count != 0 {
		t.Fatalf("synchronous response contract: %d %s (%v)", draft.Code, draft.Body.String(), err)
	}
	task, err := store.Get(t.Context(), envelope.Data.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	result := envelope.Data.Result
	if private && (strings.Contains(draft.Body.String(), "fixture-opaque-value") || !strings.Contains(result.Payload.Body, "catalog.go") || result.Status != "still_present") {
		t.Fatal("private draft disclosed source or lost its verified location and status")
	}
	if !private && (result.Status != "fixed" || !strings.Contains(result.Payload.Body, "selected = product")) {
		t.Fatal("ordinary reply lost its evidence")
	}
	if posts != 0 || model.calls != 2 || result.PayloadJSON == "" {
		t.Fatalf("draft contract: %+v calls=%d posts=%d", result, model.calls, posts)
	}
	task.Status = core.TaskStatusCompleted
	_ = store.Update(context.Background(), task)
	rr := httptest.NewRecorder()
	a.handleCommentCapability(rr, httptest.NewRequest("POST", "/", strings.NewReader(`{"task_id":"`+task.ID+`"}`)), "publish_pull_request_comment_response")
	if rr.Code != 200 || posts != 1 || model.calls != 2 || sent.Body != result.Payload.Body || sent.Fingerprint != "exact-discussion" || sent.PosterID != reviewerPosterID {
		t.Fatalf("retained publication: status=%d posts=%d body=%s", rr.Code, posts, rr.Body.String())
	}
}

func TestCommentTaskPreservesOpaqueIntegerID(t *testing.T) {
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: &fixtureStore{tasks: map[string]*core.Task{}}, TaskQueue: &fixtureQueue{}}
	input := commentInput{Owner: "owner", Repo: "repo", PullNumber: 1, CommentID: 9007199254740993, Kind: "review_comment"}
	task, _, err := a.admitComment(context.Background(), input, "opaque-id", false, "")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := a.TaskStore.Get(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseCommentInput(loaded.Input)
	if err != nil || parsed.CommentID != input.CommentID {
		t.Fatalf("comment ID rounded by task JSON: %+v %v", parsed, err)
	}
	payload := commentPublication{commentToolRequest: commentToolRequest{CommentID: input.CommentID}, ReplyKey: task.ID}
	receipt := commentReceipt{CommentID: 9007199254740995, AuthorID: 9007199254740997, PosterID: reviewerPosterID}
	payloadJSON, _ := json.Marshal(payload)
	receiptJSON, _ := json.Marshal(receipt)
	task.Status = core.TaskStatusCompleted
	task.Result = commentResponseResult{Input: input, Payload: payload, Receipt: receipt, PayloadJSON: string(payloadJSON), ReceiptJSON: string(receiptJSON)}
	_ = a.TaskStore.Update(context.Background(), task)
	rr := httptest.NewRecorder()
	a.handleCommentCapability(rr, httptest.NewRequest("POST", "/", strings.NewReader(`{"task_id":"`+task.ID+`"}`)), "get_pull_request_comment_response")
	var response struct {
		Data struct {
			Result commentResponseResult `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || response.Data.Result.Input.CommentID != input.CommentID || response.Data.Result.Receipt.AuthorID != receipt.AuthorID || response.Data.Result.Receipt.CommentID != receipt.CommentID || response.Data.Result.Payload.CommentID != input.CommentID {
		t.Fatalf("retained IDs rounded on retrieval: %s %v", rr.Body.String(), err)
	}
	// The same durable decode boundary is used by synchronous exact replays.
	loaded, err = a.TaskStore.Get(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.runSynchronousTask(t.Context(), loaded, false, nil)
	rr = httptest.NewRecorder()
	writeSynchronousTask(t.Context(), rr, out, err)
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || rr.Code != 200 || response.Data.Result.Input.CommentID != input.CommentID || response.Data.Result.Receipt.AuthorID != receipt.AuthorID || response.Data.Result.Receipt.CommentID != receipt.CommentID || response.Data.Result.Payload.CommentID != input.CommentID {
		t.Fatalf("retained IDs rounded on synchronous replay: %s %v", rr.Body.String(), err)
	}
}

type interruptedCommentStore struct {
	*fixtureStore
	interrupted bool
}

func (s *interruptedCommentStore) Create(ctx context.Context, task *core.Task) error {
	if err := s.fixtureStore.Create(ctx, task); err != nil {
		return err
	}
	if !s.interrupted {
		s.interrupted = true
		return errors.New("interrupted after reserving the task ID")
	}
	return nil
}

func TestInterruptedCommentDeliveryRecoversExactReply(t *testing.T) {
	db := miniredis.RunT(t)
	now := time.Now()
	db.SetTime(now)
	client := redis.NewClient(&redis.Options{Addr: db.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	webhooks := &webhookTasks{client: client}
	store := webhookTaskStore{TaskStore: &interruptedCommentStore{fixtureStore: &fixtureStore{tasks: map[string]*core.Task{}}}, webhooks: webhooks}
	a := &PRReviewAgent{Config: testConfig(), BaseAgent: core.NewBaseAgent("reviewer"), webhookTasks: webhooks, TaskStore: store}
	input := commentInput{Owner: "owner", Repo: "repo", Kind: "review_comment", PullNumber: 1, CommentID: 9007199254740993, PostReply: true}
	if _, _, err := a.admitComment(t.Context(), input, "first", true, "delivery"); err == nil {
		t.Fatal("unconfirmed admission succeeded")
	}
	if orphan, err := webhooks.claim(t.Context()); err != nil || orphan != nil {
		t.Fatalf("work appeared before durable admission: %+v %v", orphan, err)
	}
	task, created, err := a.admitComment(t.Context(), input, "retry", true, "delivery")
	if err != nil || !created {
		t.Fatalf("recover admission: %v", err)
	}
	first, err := webhooks.claim(t.Context())
	if err != nil || first == nil {
		t.Fatalf("claim: %v", err)
	}
	key := commentReplyKey(first.ID)
	if key != commentReplyKey(task.ID) || !strings.HasPrefix(key, "pr-comment-") {
		t.Fatalf("unstable reply key %q", key)
	}
	payload := commentPublication{commentToolRequest: commentToolRequest{ProfileID: "profile", PullNumber: 1, CommentID: input.CommentID, Kind: input.Kind, PosterID: reviewerPosterID}, ProfileVersion: "one", HeadSHA: "old", Fingerprint: "fingerprint", Body: "retained reply", ReplyKey: key}
	raw, _ := json.Marshal(payload)
	first.Status = core.TaskStatusRunning
	first.Result = commentResponseResult{Input: input, ReplyPolicyChecked: true, Payload: payload, PayloadJSON: string(raw), PostStatus: "skipped"}
	if err := store.Update(t.Context(), first); err != nil {
		t.Fatal(err)
	}

	// GitHub accepted the first attempt before its worker saved the receipt.
	// The replacement worker can only replay the same key and exact payload.
	db.SetTime(now.Add(webhookLease + time.Second))
	second, err := webhooks.claim(t.Context())
	if err != nil || second == nil || second.ID == first.ID {
		t.Fatalf("reclaim: %+v, %v", second, err)
	}
	var replays int
	svc := &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy}
	for _, name := range []string{"list_repository_profiles", "reply_to_pull_request_comment"} {
		svc.Capabilities = append(svc.Capabilities, core.Capability{Name: name, Endpoint: "/" + name})
	}
	a.Discovery = fixtureDiscovery{service: svc}
	a.ToolClient = NewGitHubToolClient(&http.Client{Transport: fixtureTransport(func(req *http.Request) (*http.Response, error) {
		var data any
		switch req.URL.Path {
		case "/list_repository_profiles":
			data = map[string]any{"profiles": []RepositoryProfile{{ID: "profile", Version: "one", Repository: "owner/repo", ReviewEnabled: true}}}
		case "/reply_to_pull_request_comment":
			var sent commentPublication
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil || sent != payload {
				t.Fatalf("altered replay: %+v %v", sent, err)
			}
			replays++
			data = commentReceipt{CommentID: 9007199254740995, AuthorID: 12, PosterID: reviewerPosterID, Disposition: "existing", URL: "https://example.com/comment"}
		default:
			t.Fatalf("recovered reply triggered fresh analysis: %s", req.URL.Path)
		}
		body, _ := json.Marshal(core.ToolResponse{Success: true, Data: data})
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}, a)
	if err := a.HandleCommentResponse(t.Context(), second, nil); err != nil {
		t.Fatal(err)
	}
	if replays != 1 || second.Result.(commentResponseResult).PostStatus != "existing" {
		t.Fatalf("missing replay receipt: %+v", second.Result)
	}
	second.Status = core.TaskStatusCompleted
	if err := store.Update(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	replay, created, err := a.admitComment(t.Context(), input, "new-delivery", true, "other")
	if err != nil || created || replay.Status != core.TaskStatusCompleted {
		t.Fatalf("redelivery restarted a completed reply: %v", err)
	}
	legacy, err := store.Get(t.Context(), key)
	if err != nil || legacy.ID != replay.ID || restoreCommentTaskResult(legacy) != nil || legacy.Result.(commentResponseResult).Receipt.CommentID != 9007199254740995 {
		t.Fatalf("original ID lost the exact receipt: %v", err)
	}
}
