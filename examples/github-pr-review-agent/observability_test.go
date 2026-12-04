package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

type reviewProbeRedis struct {
	redis.UniversalClient
	calls atomic.Int32
	ping  func(context.Context) error
}

func (p *reviewProbeRedis) Ping(ctx context.Context) *redis.StatusCmd {
	p.calls.Add(1)
	if p.ping != nil {
		return redis.NewStatusResult("", p.ping(ctx))
	}
	return redis.NewStatusResult("PONG", nil)
}

func TestReviewLivenessAndBoundedReadiness(t *testing.T) {
	redisClient := &reviewProbeRedis{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: testConfig(), RedisClient: redisClient}
	rr := httptest.NewRecorder()
	a.handleHealth(rr, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rr.Code != 200 || redisClient.calls.Load() != 0 {
		t.Fatalf("liveness contacted Redis: HTTP %d, calls %d", rr.Code, redisClient.calls.Load())
	}
	a.Config.Mode = "api"
	a.Discovery = fixtureDiscovery{}
	rr = httptest.NewRecorder()
	a.handleReady(rr, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if rr.Code != 200 || redisClient.calls.Load() != 1 {
		t.Fatalf("API readiness should require Redis but no model: HTTP %d", rr.Code)
	}
	a.Config.Mode = ""
	rr = httptest.NewRecorder()
	a.handleReady(rr, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if rr.Code != 503 {
		t.Fatal("worker declared ready without orchestration")
	}

	// Simulate go-redis ignoring the command's deadline on a stalled socket.
	// Release it explicitly so this fixture also proves bounded cleanup.
	release, finished := make(chan struct{}), make(chan struct{})
	var finish sync.Once
	redisClient.ping = func(context.Context) error {
		defer finish.Do(func() { close(finished) })
		<-release
		return errors.New("unavailable")
	}
	a.Config.Mode, a.Config.ReadinessTimeout = "api", 20*time.Millisecond
	start := time.Now()
	rr = httptest.NewRecorder()
	a.handleReady(rr, httptest.NewRequest(http.MethodGet, "/ready", nil))
	stalledStatus := rr.Code
	stalledDuration := time.Since(start)
	calls := redisClient.calls.Load()
	rr = httptest.NewRecorder()
	a.handleReady(rr, httptest.NewRequest(http.MethodGet, "/ready", nil))
	overlappingCalls := redisClient.calls.Load()
	close(release)
	<-finished
	if stalledStatus != 503 || stalledDuration > time.Second {
		t.Fatal("stalled Redis escaped readiness budget")
	}
	if rr.Code != 503 || overlappingCalls != calls {
		t.Fatalf("second request during a stalled check returned HTTP %d and ran %d extra checks", rr.Code, overlappingCalls-calls)
	}
}

func TestReviewProbeAndQueueBudgetValidation(t *testing.T) {
	for _, test := range []struct {
		key, value string
		valid      bool
	}{
		{"TRUVAG3_PR_REVIEW_DEQUEUE_TIMEOUT", "0s", false},
		{"TRUVAG3_PR_REVIEW_DEQUEUE_TIMEOUT", "500ms", false},
		{"TRUVAG3_PR_REVIEW_DEQUEUE_TIMEOUT", "6s", false},
		{"TRUVAG3_PR_REVIEW_DEQUEUE_TIMEOUT", "1s", true},
		{"TRUVAG3_PR_REVIEW_READINESS_TIMEOUT", "0s", false},
		{"TRUVAG3_PR_REVIEW_READINESS_TIMEOUT", "3s", false},
		{"TRUVAG3_PR_REVIEW_READINESS_TIMEOUT", "invalid", false},
		{"TRUVAG3_PR_REVIEW_READINESS_TIMEOUT", "500ms", true},
	} {
		t.Run(test.key+"="+test.value, func(t *testing.T) {
			t.Setenv(test.key, test.value)
			_, err := LoadReviewConfig()
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v, error=%v", test.valid, err)
			}
		})
	}
}

type reviewCancellationQueue struct {
	core.TaskQueue
	tasks chan *core.Task
	acked chan string
}

func (q *reviewCancellationQueue) Dequeue(ctx context.Context, _ time.Duration) (*core.Task, error) {
	select {
	case task := <-q.tasks:
		return task, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (q *reviewCancellationQueue) Acknowledge(_ context.Context, id string) error {
	q.acked <- id
	return nil
}

func TestReviewWorkersCancelActiveReviewAndDiscussion(t *testing.T) {
	for _, taskType := range []string{"review_pr", commentTaskType} {
		t.Run(taskType, func(t *testing.T) {
			input := map[string]any{"owner": "owner", "repo": "repo", "pull_number": 1, "comment_id": "23", "comment_kind": "review_comment", "request_id": "retained-request", "conversation_id": "retained-conversation"}
			task := core.NewTaskWithTimeout("cancel-"+taskType, taskType, input, time.Minute)
			store := &fixtureStore{tasks: map[string]*core.Task{task.ID: task}}
			queue := &reviewCancellationQueue{tasks: make(chan *core.Task, 1), acked: make(chan string, 1)}
			queue.tasks <- task
			a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: testConfig(), TaskQueue: queue, TaskStore: store}
			a.AI = &fixtureAI{t: t}
			a.Discovery = fixtureDiscovery{service: &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "list_repository_profiles", Endpoint: "/profiles"}}}}
			initializeFixtureOrchestrator(t, a, false)
			started := make(chan struct{})
			client := &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
				if telemetry.GetBaggage(r.Context())["request_id"] != "retained-request" || core.GetConversationIDCandidate(r.Context()).Value != "retained-conversation" {
					t.Error("lifecycle bridge replaced retained task correlation")
				}
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			a.ToolClient = NewGitHubToolClient(client, a)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- (&reviewWorkers{agent: a}).Start(ctx) }()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("task did not start")
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("active task outlived Runnable cancellation")
			}
			if <-queue.acked != task.ID {
				t.Fatal("worker exited before settlement")
			}
			retained, err := store.Get(t.Context(), task.ID)
			if err != nil || retained.Status != core.TaskStatusFailed {
				t.Fatalf("cancelled task not settled: %+v %v", retained, err)
			}
		})
	}
}

type reviewCaptureLogger struct {
	core.NoOpLogger
	fields  map[string]any
	startup map[string]any
}

func (l *reviewCaptureLogger) Warn(_ string, fields map[string]any) { l.startup = fields }

func (l *reviewCaptureLogger) ErrorWithContext(_ context.Context, _ string, fields map[string]any) {
	l.fields = fields
}

type reviewBrokenWriter struct{ httptest.ResponseRecorder }

func (*reviewBrokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestReviewCompletionLogsFailedDelivery(t *testing.T) {
	logger := &reviewCaptureLogger{}
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID)}
	a.Logger = logger
	w, complete := a.observeReviewRequest(&reviewBrokenWriter{}, httptest.NewRequest(http.MethodPost, "/review", nil), "review_pull_request")
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued"})
	complete()
	if logger.fields["status"] != "failure" || logger.fields["error_type"] != "response_write_failed" || logger.fields["http_status"] != http.StatusAccepted {
		t.Fatalf("delivery failure logged as success: %+v", logger.fields)
	}
}

func TestQueuedReviewErrorKeepsDownstreamDetailsOutOfWorkerObservations(t *testing.T) {
	const downstreamPayload = "private dependency response"
	handler := withReviewLifecycle(t.Context(), func(context.Context, *core.Task, core.ProgressReporter) error {
		return fmt.Errorf("read repository: %w", &ToolCallError{Code: "REJECTED", Message: downstreamPayload})
	})
	if err := handler(t.Context(), &core.Task{}, nil); err == nil || err.Error() != "review_tool_failed" {
		t.Fatalf("unexpected worker error: %v", err)
	}
	if err := queuedReviewError(fmt.Errorf("%s: %w", downstreamPayload, context.DeadlineExceeded)); err != context.DeadlineExceeded {
		t.Fatalf("expected the deadline sentinel, got %v", err)
	}
}

// Initialize is process-wide. Run the real export check in a child so other
// fixtures cannot change its registry, provider factory or telemetry lifecycle.
func TestReviewMetricExportsAndFallbackTracing(t *testing.T) {
	const child = "TRUVAG3_REVIEW_OBSERVABILITY_TEST_CHILD"
	if os.Getenv(child) != "true" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReviewMetricExportsAndFallbackTracing$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"=true")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("export regression: %v\n%s", err, output)
		}
		return
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasSuffix(key, "_API_KEY") || strings.HasSuffix(key, "_BASE_URL") || strings.HasPrefix(key, "TRUVAG3_AI_") {
			t.Setenv(key, "")
		}
	}
	t.Setenv("TRUVAG3_LLM_DEBUG_ENABLED", "false")
	var mu sync.Mutex
	metrics := map[string]*metricspb.Metric{}
	spans := map[string]bool{}
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/metrics":
			var request collectormetrics.ExportMetricsServiceRequest
			if err := proto.Unmarshal(raw, &request); err != nil {
				t.Error(err)
			}
			for _, resource := range request.ResourceMetrics {
				for _, scope := range resource.ScopeMetrics {
					for _, metric := range scope.Metrics {
						metrics[metric.Name] = metric
					}
				}
			}
		case "/v1/traces":
			var request collectortrace.ExportTraceServiceRequest
			if err := proto.Unmarshal(raw, &request); err != nil {
				t.Error(err)
			}
			for _, resource := range request.ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						spans[span.Name] = true
						if span.Name == "review.pull_request" && (span.Kind != tracepb.Span_SPAN_KIND_INTERNAL || len(span.Links) != 0 || len(span.ParentSpanId) == 0) {
							t.Error("synchronous review lost parent-child tracing or emitted an async link")
						}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collector.Close()
	cfg := telemetry.UseProfile(telemetry.ProfileDevelopment)
	cfg.ServiceName, cfg.Endpoint = "github-pr-review-agent", collector.URL
	if err := telemetry.Initialize(cfg); err != nil {
		t.Fatal(err)
	}

	factory := &reviewFallbackFactory{}
	if err := ai.Register(factory); err != nil {
		t.Fatal(err)
	}
	agent, err := NewPRReviewAgent(nil, nil, nil, testConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.HTTPClient.CloseIdleConnections()
	if factory.calls != 2 || !factory.fallbackTelemetry {
		t.Fatal("fallback AI construction lost telemetry")
	}
	logger := &reviewCaptureLogger{}
	agent.Logger = logger
	agent.reportAIInitialization()
	if logger.startup["operation"] != "review_ai_initialize" || logger.startup["chain_error"] == nil {
		t.Fatal("fallback diagnostic was lost before configured logging")
	}
	if _, err := agent.AI.GenerateResponse(t.Context(), "fixture", nil); err != nil {
		t.Fatal(err)
	}
	ctx, end := telemetry.StartLinkedSpan(t.Context(), "review.transport_fixture", "", "", nil)
	ctx, err = telemetry.WithBaggageExact(ctx, "request_id", "retained-request")
	if err != nil {
		t.Fatal(err)
	}
	ctx, err = core.WithIncomingCall(ctx, core.IncomingCall{
		RequestID: "parent-request", OriginalRequestID: "root-request", StepID: "parent-step",
	})
	if err != nil {
		t.Fatal(err)
	}
	parentTrace := telemetry.GetTraceContext(ctx).TraceID
	agent.Discovery = fixtureDiscovery{service: &core.ServiceInfo{Name: "github-repository-tool", Address: "fixture", Port: 80, Health: core.HealthHealthy, Capabilities: []core.Capability{{Name: "read_repository_file", Endpoint: "/read"}}}}
	httpClient := telemetry.NewTracedHTTPClient(fixtureTransport(func(r *http.Request) (*http.Response, error) {
		parts := strings.Split(r.Header.Get("traceparent"), "-")
		if len(parts) != 4 || parts[1] != parentTrace || !strings.Contains(r.Header.Get("baggage"), "request_id=retained-request") || r.Header.Get("X-TruvaG3-Request-ID") != "retained-request" {
			t.Error("outbound tool request lost trace or request correlation")
		}
		if r.Header.Get("X-TruvaG3-Original-Request-ID") != "root-request" || r.Header.Get("X-TruvaG3-Agent-Name") != reviewerPosterID {
			t.Error("outbound tool request lost its root or caller identity")
		}
		if r.Header.Get("X-TruvaG3-Step-ID") != "" || r.Header.Get("X-TruvaG3-Phase-Number") != "" {
			t.Error("handler-owned read inherited a planner step or phase")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"success":true,"data":{"path":"fixture"}}`))}, nil
	}))
	defer httpClient.CloseIdleConnections()
	agent.ToolClient = NewGitHubToolClient(httpClient, agent)
	var read json.RawMessage
	if err := agent.ToolClient.callCapability(ctx, "read_repository_file", map[string]any{}, &read); err != nil {
		t.Fatal(err)
	}
	end()

	// These fixture workflows exercise the real pipeline and publication seams.
	t.Run("review", TestSourceReviewRetainedPublicationAndReplay)
	t.Run("discussion", TestHumanFollowupDraftRetainsExactPayloadAndPublishesOnce)
	t.Run("publication reconciliation", TestPublicationReconciliationPreservesEarlierOutcome)
	client := reviewModelClient{client: reviewFailureAI{}, config: testConfig()}
	ctx = context.WithValue(t.Context(), investigationContextKey{}, &investigationRun{callBudget: &modelCallBudget{}})
	if _, err := client.GenerateResponse(ctx, "fixture", nil); err == nil {
		t.Fatal("error fixture succeeded")
	}
	recordReviewCoverage("verification", []SkippedFile{{Path: "private/path", Reason: "arbitrary error"}})
	recordDroppedFindings("verification", 1)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := telemetry.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"comment_responses_total", "tasks_processed_total", "shards_reviewed_total", "findings_total", "coverage_gaps_total", "posts_attempted_total", "provider_errors_total", "findings_dropped_total"} {
		metric := metrics["github_pr_review."+name]
		if metric == nil || metric.GetSum() == nil || !metric.GetSum().IsMonotonic {
			t.Errorf("%s is not a monotonic counter: %v", name, metric)
			continue
		}
		var total int64
		for _, point := range metric.GetSum().DataPoints {
			total += point.GetAsInt()
			for _, field := range point.Attributes {
				switch field.Key {
				case "status", "post_status", "severity", "stage", "kind", "outcome", "decision":
				default:
					t.Errorf("unbounded domain label: %s", field.Key)
				}
			}
		}
		if total < 1 {
			t.Errorf("%s has no actual observations", name)
		}
	}
	for _, name := range []string{"task_duration_ms", "comment_response_duration_ms"} {
		if metric := metrics["github_pr_review."+name]; metric == nil || metric.GetHistogram() == nil {
			t.Errorf("%s is not a histogram", name)
		}
	}
	if !spans["ai.generate"] || !spans["orchestrator.skills.pin_candidates"] {
		t.Fatalf("missing AI/skill traces: %v", spans)
	}
}

type reviewFailureAI struct{}

func (reviewFailureAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return nil, errors.New("fixture provider failure")
}

type reviewFallbackFactory struct {
	calls             int
	fallbackTelemetry bool
}

func (*reviewFallbackFactory) Name() string                      { return "review-fixture" }
func (*reviewFallbackFactory) Description() string               { return "Offline fallback regression" }
func (*reviewFallbackFactory) DetectEnvironment() (int, bool)    { return 1000000, true }
func (*reviewFallbackFactory) Create(*ai.AIConfig) core.AIClient { return reviewFixtureResponseAI{} }
func (f *reviewFallbackFactory) CreateValidated(cfg *ai.AIConfig) (core.AIClient, error) {
	f.calls++
	if f.calls == 1 {
		return nil, fmt.Errorf("fixture chain initialization failure")
	}
	f.fallbackTelemetry = cfg.Telemetry != nil
	return reviewFixtureResponseAI{}, nil
}

type reviewFixtureResponseAI struct{}

func (reviewFixtureResponseAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: "fixture"}, nil
}

// Retain exactly the snapshot the runtime sends, independently of its later
// mutations. This verifies body-free skill evidence, not just prompt strings.
type reviewSkillEvidenceStore struct {
	*orchestration.NoOpExecutionStore
	mu   sync.Mutex
	last json.RawMessage
	done chan struct{}
	once sync.Once
}

func (s *reviewSkillEvidenceStore) Store(_ context.Context, execution *orchestration.StoredExecution) error {
	raw, err := json.Marshal(execution)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.last = raw
	s.mu.Unlock()
	if execution.FinalResponse != nil {
		s.once.Do(func() { close(s.done) })
	}
	return nil
}
