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

	"github.com/truvaagents/truva-g3/core"
)

func TestSynchronousFailureOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler core.TaskHandler
		status  int
		code    string
	}{
		{"handler", func(context.Context, *core.Task, core.ProgressReporter) error {
			return errors.New("source unavailable")
		}, 502, "REVIEW_EXECUTION_FAILED"},
		{"panic", func(context.Context, *core.Task, core.ProgressReporter) error { panic("test panic") }, 502, "REVIEW_EXECUTION_FAILED"},
		{"missing_result", func(context.Context, *core.Task, core.ProgressReporter) error { return nil }, 502, "REVIEW_EXECUTION_FAILED"},
		{"deadline", func(context.Context, *core.Task, core.ProgressReporter) error { return context.DeadlineExceeded }, 504, "REVIEW_DEADLINE_EXCEEDED"},
		{"cancelled", func(context.Context, *core.Task, core.ProgressReporter) error { return context.Canceled }, 408, "REVIEW_CANCELLED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fixtureStore{tasks: map[string]*core.Task{}}
			a := &PRReviewAgent{Config: testConfig(), TaskStore: store}
			task := core.NewTaskWithTimeout(tc.name, "review_pr", nil, time.Minute)
			if err := store.Create(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			out, err := a.runSynchronousTask(t.Context(), task, true, tc.handler)
			response := httptest.NewRecorder()
			writeSynchronousTask(t.Context(), response, out, err)
			if response.Code != tc.status || !strings.Contains(response.Body.String(), `"success":false`) || !strings.Contains(response.Body.String(), tc.code) {
				t.Fatalf("false success: %d %s", response.Code, response.Body.String())
			}
			retained, err := store.Get(t.Context(), task.ID)
			if err != nil || !retained.Status.IsTerminal() || retained.Error == nil {
				t.Fatalf("failure not retained: %+v %v", retained, err)
			}
		})
	}
}

func TestSynchronousConcurrentReplayWaitsWithoutRedispatch(t *testing.T) {
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	queue := &fixtureQueue{}
	a := &PRReviewAgent{Config: testConfig(), TaskStore: store, TaskQueue: queue}
	input := ReviewPRInput{Owner: "owner", Repo: "repo", PullNumber: 1, RequestKey: "concurrent"}
	first, created, err := a.admitReview(t.Context(), input, "first", false)
	if err != nil || !created {
		t.Fatal(err)
	}
	second, created, err := a.admitReview(t.Context(), input, "second", false)
	if err != nil || created {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := a.runSynchronousTask(t.Context(), first, true, func(_ context.Context, task *core.Task, _ core.ProgressReporter) error {
			close(started)
			<-release
			task.Result = map[string]any{"summary": "complete"}
			return nil
		})
		done <- err
	}()
	<-started
	replay := make(chan error, 1)
	go func() {
		out, err := a.runSynchronousTask(t.Context(), second, false, func(context.Context, *core.Task, core.ProgressReporter) error {
			return errors.New("duplicate dispatch")
		})
		if err == nil && (out.Status != core.TaskStatusCompleted || out.Result == nil) {
			err = errors.New("replay returned pending result")
		}
		replay <- err
	}()
	select {
	case err := <-replay:
		t.Fatalf("replay returned before completion: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-replay; err != nil {
		t.Fatal(err)
	}
	if queue.count != 0 {
		t.Fatal("synchronous work was enqueued")
	}
}

func TestSynchronousCancellationStopsHandlerAndRetainsOutcome(t *testing.T) {
	store := &fixtureStore{tasks: map[string]*core.Task{}}
	a := &PRReviewAgent{Config: testConfig(), TaskStore: store}
	task := core.NewTaskWithTimeout("cancel", "review_pr", nil, time.Minute)
	_ = store.Create(t.Context(), task)
	ctx, cancel := context.WithCancel(t.Context())
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := a.runSynchronousTask(ctx, task, true, func(ctx context.Context, _ *core.Task, _ core.ProgressReporter) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	retained, err := store.Get(t.Context(), task.ID)
	if err != nil || retained.Status != core.TaskStatusCancelled {
		t.Fatalf("lost cancelled outcome: %+v %v", retained, err)
	}
}

type settlementFailureStore struct{ *fixtureStore }

func (s settlementFailureStore) Update(ctx context.Context, task *core.Task) error {
	if task.Status.IsTerminal() {
		return errors.New("store unavailable")
	}
	return s.fixtureStore.Update(ctx, task)
}

func TestSynchronousSettlementFailureNeverReturnsSuccess(t *testing.T) {
	store := settlementFailureStore{&fixtureStore{tasks: map[string]*core.Task{}}}
	a := &PRReviewAgent{Config: testConfig(), TaskStore: store}
	task := core.NewTaskWithTimeout("settlement", "review_pr", nil, time.Minute)
	_ = store.Create(t.Context(), task)
	out, err := a.runSynchronousTask(t.Context(), task, true, func(_ context.Context, task *core.Task, _ core.ProgressReporter) error {
		task.Result = map[string]any{"summary": "done"}
		return nil
	})
	rr := httptest.NewRecorder()
	writeSynchronousTask(t.Context(), rr, out, err)
	if rr.Code != 503 || !strings.Contains(rr.Body.String(), "REVIEW_OUTCOME_NOT_RETAINED") {
		t.Fatal(rr.Code, rr.Body.String())
	}
}

func TestSynchronousDiscoveryRolesAndDraftReplay(t *testing.T) {
	for _, mode := range []string{"embedded", "worker", "api"} {
		t.Run(mode, func(t *testing.T) {
			store := &fixtureStore{tasks: map[string]*core.Task{}}
			a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: &fixtureQueue{}}
			a.Config.Mode = mode
			a.registerCapabilities()
			for _, cap := range a.Capabilities {
				admin := strings.HasPrefix(cap.Name, "get_pull_request_")
				if strings.Contains(cap.Endpoint, "/api/capabilities/") && cap.Internal != (mode == "api" || admin) {
					t.Fatalf("wrong discovery visibility: %s", cap.Name)
				}
				if cap.Name != "review_pull_request" {
					continue
				}
				if !admin && mode != "api" && len(cap.OutputSummary.RequiredFields) != 3 {
					t.Fatal("missing required completed result schema")
				}
				input := ReviewPRInput{Owner: "owner", Repo: "repo", PullNumber: 1, RequestKey: "draft"}
				task, _, err := a.admitReview(t.Context(), input, "seed", false)
				if err != nil {
					t.Fatal(err)
				}
				task.Status, task.Result = core.TaskStatusCompleted, ReviewTaskResult{PostStatus: "skipped"}
				_ = store.Update(t.Context(), task)
				rr := httptest.NewRecorder()
				cap.Handler(rr, httptest.NewRequest(http.MethodPost, cap.Endpoint, strings.NewReader(`{"owner":"owner","repo":"repo","pull_number":1,"request_key":"draft","post_review":true}`)))
				want := http.StatusOK
				if mode == "api" {
					want = http.StatusServiceUnavailable
				}
				if rr.Code != want {
					t.Fatalf("draft coercion or role failed: %d %s", rr.Code, rr.Body.String())
				}
			}
		})
	}
}

func TestAsyncSubmissionAndSyncConflictStayDistinct(t *testing.T) {
	store, queue := &fixtureStore{tasks: map[string]*core.Task{}}, &fixtureQueue{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent("reviewer"), Config: testConfig(), TaskStore: store, TaskQueue: queue}
	rr := httptest.NewRecorder()
	a.handleManualSubmit(rr, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(`{"type":"review_pr","input":{"owner":"owner","repo":"repo","pull_number":1,"request_key":"async"}}`)))
	if rr.Code != 202 || queue.count != 1 {
		t.Fatal(rr.Code, rr.Body.String(), queue.count)
	}
	var envelope struct {
		Data struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &envelope)
	task, err := store.Get(t.Context(), envelope.Data.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.runSynchronousTask(t.Context(), task, false, nil)
	rr = httptest.NewRecorder()
	writeSynchronousTask(t.Context(), rr, out, err)
	if rr.Code != 409 || queue.count != 1 || !strings.Contains(rr.Body.String(), "ASYNC_REVIEW_IN_PROGRESS") {
		t.Fatal(rr.Code, rr.Body.String())
	}
}

func TestSynchronousReplayPollIntervalValidation(t *testing.T) {
	for _, value := range []string{"0s", "-1s", "invalid", ""} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("TRUVAG3_PR_REVIEW_REPLAY_POLL_INTERVAL", value)
			if _, err := LoadReviewConfig(); err == nil {
				t.Fatal("invalid explicit replay interval accepted")
			}
		})
	}
	t.Setenv("TRUVAG3_PR_REVIEW_REPLAY_POLL_INTERVAL", "500ms")
	cfg, err := LoadReviewConfig()
	if err != nil || cfg.ReplayPollInterval != 500*time.Millisecond {
		t.Fatalf("positive replay interval rejected: %+v %v", cfg, err)
	}
}
