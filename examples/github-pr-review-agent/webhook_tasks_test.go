package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
)

func TestSignedWebhookPersistsBeforeReturningAccepted(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cfg := testConfig()
	cfg.WebhookEnabled, cfg.WebhookSecret = true, "fixture"
	agent := &PRReviewAgent{Config: cfg, BaseAgent: core.NewBaseAgent(reviewerPosterID)}
	body := `{"action":"opened","number":1,"pull_request":{"number":1,"head":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},"repository":{"id":13,"name":"repo","owner":{"login":"owner"}}}`
	signer := hmac.New(sha256.New, []byte(cfg.WebhookSecret))
	_, _ = signer.Write([]byte(body))
	signature := "sha256=" + hex.EncodeToString(signer.Sum(nil))
	deliver := func(delivery string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/webhook/github", strings.NewReader(body))
		request.Header.Set("X-GitHub-Delivery", delivery)
		request.Header.Set("X-GitHub-Event", "pull_request")
		request.Header.Set("X-Hub-Signature-256", signature)
		response := httptest.NewRecorder()
		agent.handleGitHubWebhook(response, request)
		return response
	}
	if response := deliver("first"); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing task store acknowledged the delivery: %d", response.Code)
	}
	agent.webhookTasks = &webhookTasks{client: client}
	deliveries := []string{"first", "first", "other"}
	responses := make(chan *httptest.ResponseRecorder, len(deliveries))
	for _, delivery := range deliveries {
		go func() { responses <- deliver(delivery) }()
	}
	var id string
	accepted := 0
	for range deliveries {
		response := <-responses
		var result map[string]string
		if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &result) != nil || result["task_id"] == "" {
			t.Fatalf("webhook admission = %d %s", response.Code, response.Body.String())
		}
		if result["status"] == "accepted" {
			accepted++
		}
		if id != "" && id != result["task_id"] {
			t.Fatalf("duplicate head returned another logical task: %q", result["task_id"])
		}
		id = result["task_id"]
	}
	if accepted != 1 {
		t.Fatalf("expected one new admission, got %d", accepted)
	}
	// A worker starting after the handler exits needs neither the original
	// HTTP goroutine nor a GitHub redelivery.
	restarted := &webhookTasks{client: client}
	task, err := restarted.claim(t.Context())
	if err != nil || task == nil || !strings.HasPrefix(task.ID, id+"/") {
		t.Fatalf("worker could not claim acknowledged task: %+v %v", task, err)
	}
}

func TestWebhookTaskRecoversExpiredAttemptAndRetainsDraft(t *testing.T) {
	server := miniredis.RunT(t)
	now := time.Now()
	server.SetTime(now)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	admission := &webhookTasks{client: client}
	restarted := &webhookTasks{client: client}
	queue := webhookTaskQueue{webhooks: restarted}
	ctx := t.Context()
	logicalID := webhookTaskPrefix + strings.Repeat("a", 64)
	task := core.NewTaskWithTimeout(logicalID, "review_pr", map[string]any{"head_sha": strings.Repeat("b", 40)}, time.Minute)
	if got, err := admission.admit(ctx, task, "first"); !got || err != nil {
		t.Fatalf("admit: %t %v", got, err)
	}
	for _, delivery := range []string{"first", "second"} {
		if got, err := admission.admit(ctx, task, delivery); got || err != nil {
			t.Fatalf("duplicate: %t %v", got, err)
		}
	}
	old, err := restarted.claim(ctx)
	if err != nil || old == nil || !strings.HasPrefix(old.ID, logicalID+"/") {
		t.Fatalf("first claim: %+v %v", old, err)
	}
	old.Status = core.TaskStatusRunning
	old.Result = map[string]any{"publication_payload": map[string]any{"review_key": "stable", "body": "exact draft"}}
	if err := restarted.update(ctx, old); err != nil {
		t.Fatal(err)
	}
	if task, err := admission.claim(ctx); task != nil || err != nil {
		t.Fatalf("another attempt claimed an active lease: %+v %v", task, err)
	}
	server.SetTime(now.Add(webhookLease + time.Second))
	current, err := admission.claim(ctx)
	if err != nil || current == nil || current.ID == old.ID {
		t.Fatalf("expired lease was not recovered: %+v %v", current, err)
	}
	draft := current.Result.(map[string]any)["publication_payload"].(map[string]any)
	if draft["review_key"] != "stable" || draft["body"] != "exact draft" {
		t.Fatalf("changed publication payload: %+v", draft)
	}
	old.Status, old.Result = core.TaskStatusCompleted, nil
	if err := restarted.update(ctx, old); !errors.Is(err, errWebhookLeaseLost) {
		t.Fatalf("expired worker changed logical state: %v", err)
	}
	if err := queue.Acknowledge(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	current.Status = core.TaskStatusCompleted
	current.Result = map[string]any{"status": "partial", "publication_payload": draft}
	if err := admission.update(ctx, current); err != nil {
		t.Fatal(err)
	}
	saved, err := restarted.get(ctx, logicalID)
	if err != nil || saved.ID != logicalID || saved.Status != core.TaskStatusCompleted {
		t.Fatalf("logical result: %+v %v", saved, err)
	}
	server.SetTime(now.Add(2*webhookLease + 2*time.Second))
	if task, err := admission.claim(ctx); task != nil || err != nil {
		t.Fatalf("completed partial review was retried: %+v %v", task, err)
	}
}

func TestWebhookTaskCancellationFencesAnActiveAttempt(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	w := &webhookTasks{client: client}
	ctx := context.Background()
	id := webhookTaskPrefix + strings.Repeat("c", 64)
	if _, err := w.admit(ctx, core.NewTaskWithTimeout(id, "review_pr", nil, time.Minute), "cancel"); err != nil {
		t.Fatal(err)
	}
	task, err := w.claim(ctx)
	if err != nil || task == nil {
		t.Fatalf("claim: %+v %v", task, err)
	}
	if err := w.cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := w.renew(ctx, task.ID); !errors.Is(err, errWebhookLeaseLost) {
		t.Fatalf("cancelled lease renewal: %v", err)
	}
	if err := w.update(ctx, task); !errors.Is(err, errWebhookLeaseLost) {
		t.Fatalf("cancelled attempt saved progress: %v", err)
	}
}

// The repository tool consults its journal before checking the current head
// for new sends. Recovery must give it the retained payload to make that choice.
func TestRecoveredReviewUsesJournalBeforeHeadFreshness(t *testing.T) {
	db := miniredis.RunT(t)
	now := time.Now()
	db.SetTime(now)
	client := redis.NewClient(&redis.Options{Addr: db.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	a := &PRReviewAgent{Config: testConfig(), BaseAgent: core.NewBaseAgent("reviewer"), webhookTasks: &webhookTasks{client: client}}
	input := ReviewPRInput{Owner: "owner", Repo: "repo", PullNumber: 1, HeadSHA: "old", PostReview: true}
	payload := CreatePRReviewRequest{ProfileID: "p", ProfileVersion: "v1", PullNumber: 1, CommitID: "old", ReviewKey: "exact-key", Body: "retained body", Event: "COMMENT"}
	task := core.NewTaskWithTimeout(webhookTaskPrefix+"fixture", "review_pr", nil, time.Minute)
	task.Result = ReviewTaskResult{Owner: "owner", Repo: "repo", PullNumber: 1, HeadSHA: "old", SummaryStatus: "ready", PostStatus: "skipped", Decision: "COMMENT", Payload: payload}
	if _, err := a.webhookTasks.admit(t.Context(), task, "event"); err != nil {
		t.Fatal(err)
	}
	claimed, err := a.webhookTasks.claim(t.Context())
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v", err)
	}
	svc := &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy}
	for _, name := range []string{"list_repository_profiles", "get_pull_request_changes", "create_pull_request_review"} {
		svc.Capabilities = append(svc.Capabilities, core.Capability{Name: name, Endpoint: "/" + name})
	}
	a.Discovery = fixtureDiscovery{service: svc}
	var attempts int
	var toolError string
	a.ToolClient = NewGitHubToolClient(&http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
		envelope := core.ToolResponse{Success: true}
		status := 200
		switch r.URL.Path {
		case "/list_repository_profiles":
			envelope.Data = map[string]any{"profiles": []RepositoryProfile{{ID: "p", Version: "v1", RepositoryID: 17, Repository: "owner/repo", ReviewEnabled: true}}}
		case "/create_pull_request_review":
			attempts++
			var sent CreatePRReviewRequest
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil || !reflect.DeepEqual(sent, payload) {
				t.Fatalf("changed retained payload: %+v %v", sent, err)
			}
			if toolError != "" {
				status = http.StatusConflict
				message := "refused by journal or current PR state"
				if toolError == "REVIEW_JOURNAL_UNAVAILABLE" {
					status = http.StatusServiceUnavailable
					message = "The durable review journal is unavailable, so no review was posted"
				}
				envelope = core.ToolResponse{Error: &core.ToolError{Code: toolError, Message: message}}
			} else {
				envelope.Data = CreatePRReviewResponse{ID: 51, HTMLURL: "https://example.com/reviews/51", Disposition: "existing"}
			}
		default:
			t.Fatalf("agent tried to check head before consulting the journal: %s", r.URL.Path)
		}
		raw, _ := json.Marshal(envelope)
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}, a)
	for _, tc := range []struct{ code, want string }{
		{"STALE_HEAD", "failed"},
		{"PR_NOT_OPEN", "failed"},
		{"REVIEW_OUTCOME_UNKNOWN", "unknown"},
		{"", "existing"},
	} {
		claimed.Result = task.Result
		toolError = tc.code
		if err := a.resumeWebhookDraft(t.Context(), claimed, input, "17"); err != nil {
			t.Fatal(err)
		}
		got := claimed.Result.(ReviewTaskResult)
		if got.PostStatus != tc.want || (tc.want == "existing" && got.ReviewID != 51) {
			t.Fatalf("journal result: %+v", got)
		}
	}
	claimed.Result = task.Result
	toolError = "REVIEW_JOURNAL_UNAVAILABLE"
	if err := a.resumeWebhookDraft(t.Context(), claimed, input, "17"); err != nil {
		t.Fatal(err)
	}
	if got := claimed.Result.(ReviewTaskResult); got.PostStatus != "unknown" || !strings.Contains(got.PostError, "publication could not be confirmed") {
		t.Fatalf("journal outage settled an interrupted publication: %+v", got)
	}
	if err := a.webhookTasks.update(t.Context(), claimed); err != nil {
		t.Fatal(err)
	}
	db.SetTime(now.Add(webhookLease + time.Second))
	claimed, err = a.webhookTasks.claim(t.Context())
	if err != nil || claimed == nil {
		t.Fatalf("claim after lease expiry: %v", err)
	}
	toolError = ""
	if err := a.resumeWebhookDraft(t.Context(), claimed, input, "17"); err != nil {
		t.Fatal(err)
	}
	if got := claimed.Result.(ReviewTaskResult); got.PostStatus != "existing" || got.ReviewID != 51 || got.PostError != "" {
		t.Fatalf("healthy journal did not reconcile the original publication: %+v", got)
	}
	a.Config.PostingDisabled = true
	claimed.Result = task.Result
	if err := a.resumeWebhookDraft(t.Context(), claimed, input, "17"); err != nil || attempts != 6 {
		t.Fatalf("disabled policy called journal write route: %d, %v", attempts, err)
	}
}

func TestExpiredWebhookAttemptsBecomeTerminal(t *testing.T) {
	s := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: s.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	w := &webhookTasks{client: client, maxAttempts: 2}
	now := time.Now()
	s.SetTime(now)
	ctx := t.Context()
	id := webhookTaskPrefix + "exhausted"
	task := core.NewTaskWithTimeout(id, "review_pr", nil, time.Minute)
	if _, err := w.admit(ctx, task, "delivery"); err != nil {
		t.Fatal(err)
	}
	// An orderly restart releases its lease before expiry and leaves the full
	// crash allowance available to the next worker.
	released, err := w.claim(ctx)
	if err != nil || released == nil {
		t.Fatalf("claim for graceful release: %v", err)
	}
	_, token, _ := strings.Cut(released.ID, webhookAttemptSeparator)
	if err := releaseWebhook.Run(ctx, client, w.stateKeys(), id, token).Err(); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		attempt, err := w.claim(ctx)
		if err != nil || attempt == nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		attempt.Result = "retained draft"
		if err := w.update(ctx, attempt); err != nil {
			t.Fatal(err)
		}
		now = now.Add(webhookLease + time.Second)
		s.SetTime(now)
	}
	if attempt, err := w.claim(ctx); err != nil || attempt != nil {
		t.Fatalf("exhausted claim: %v %v", attempt, err)
	}
	saved, err := w.get(ctx, id)
	if err != nil || saved.Status != core.TaskStatusFailed || saved.Result != "retained draft" || saved.CompletedAt == nil || saved.Error == nil || saved.Error.Code != "WEBHOOK_ATTEMPTS_EXHAUSTED" {
		t.Fatalf("terminal record: %+v %v", saved, err)
	}
	if admitted, err := w.admit(ctx, task, "redelivery"); err != nil || admitted {
		t.Fatal("redelivery restarted exhausted task")
	}
	if attempt, err := w.claim(ctx); err != nil || attempt != nil {
		t.Fatal("terminal task reclaimed")
	}
}
