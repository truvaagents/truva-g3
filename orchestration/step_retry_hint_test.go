package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/codes"
)

func TestExecutorHonorsRetryHint(t *testing.T) {
	for _, tc := range []struct {
		name, header, hint string
		status, dispatches int
		deadline, wait     time.Duration
		refuse             bool
	}{
		{name: "body wins", header: "1", hint: "2s", status: 429, deadline: 3 * time.Second, dispatches: 2, wait: 2 * time.Second},
		{name: "header survives malformed body hint", header: "2", hint: "invalid", status: 503, dispatches: 2, wait: 2 * time.Second},
		{name: "long hint without deadline", hint: "1757", status: 429, dispatches: 1},
		{name: "long hint with long deadline", hint: "25m", status: 429, deadline: time.Hour, dispatches: 1},
		{name: "overflow wins", header: "2", hint: "9999999999999999999999s", status: 503, dispatches: 1},
		{name: "deadline equals hint", hint: "2s", status: 429, deadline: 2 * time.Second, dispatches: 1},
		{name: "explicit refusal wins", hint: "2s", status: 429, refuse: true, dispatches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				body := `{"success":false,"error":{"code":"FIXTURE","retryable":true,"details":{"retry_after":"` + tc.hint + `"}}}`
				if tc.refuse {
					body = strings.Replace(body, `"retryable":true`, `"retryable":false`, 1)
				}
				var calls int
				executor, plan := newCancellationTestExecutor(cancellationTestTransport(func(*http.Request) (*http.Response, error) {
					calls++
					if calls > 1 {
						return successfulCancellationResponse(), nil
					}
					return &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {tc.header}},
						Body: io.NopCloser(strings.NewReader(body))}, nil
				}), 1)
				executor.SetMaxAttempts(2)
				executor.maxHintWait = 30 * time.Second
				start := time.Now()
				var observed StepResult
				executor.SetOnStepComplete(func(_ int, _ int, _ RoutingStep, result StepResult) { observed = result })
				result, err := executor.Execute(ctx, plan)
				if err != nil || result == nil || len(result.Steps) != 1 {
					t.Fatalf("unexpected plan outcome: %+v, %v", result, err)
				}
				step := result.Steps[0]
				if calls != tc.dispatches || time.Since(start) != tc.wait || step.Dispatches[0].Response != body || step.RetryExhausted {
					t.Fatalf("unexpected dispatch result after %v: %+v", time.Since(start), step)
				}
				if !step.RetryNotBefore.Equal(observed.RetryNotBefore) {
					t.Fatal("completion callback lost the retry timestamp")
				}
				if tc.dispatches == 2 || tc.name == "overflow wins" {
					if !step.RetryNotBefore.IsZero() {
						t.Fatalf("unexpected retry timestamp: %v", step.RetryNotBefore)
					}
				} else if !step.RetryNotBefore.After(start) || !json.Valid(step.ToolError) {
					t.Fatalf("missing retained failure evidence: %+v", step)
				}
			})
		})
	}
}

func TestRetryObservationsPreserveRequestIdentity(t *testing.T) {
	for _, carrier := range []string{"orchestration", "core", "baggage", "orchestration_precedence", "core_precedence"} {
		for _, decision := range []string{"deferred", "canceled"} {
			t.Run(carrier+"/"+decision, func(t *testing.T) {
				recorder := setupExecutorTestTracer(t)
				logger := &TestLogger{}
				const requestID = "retry-correlation-fixture"
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					switch carrier {
					case "orchestration":
						ctx = WithRequestID(ctx, requestID)
					case "core":
						ctx = core.WithRequestID(ctx, requestID)
					case "baggage":
						ctx = telemetry.WithBaggage(ctx, "request_id", requestID)
					case "orchestration_precedence":
						ctx = telemetry.WithBaggage(ctx, "request_id", "baggage-id")
						ctx = core.WithRequestID(ctx, "core-id")
						ctx = WithRequestID(ctx, requestID)
					case "core_precedence":
						ctx = telemetry.WithBaggage(ctx, "request_id", "baggage-id")
						ctx = core.WithRequestID(ctx, requestID)
					}
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					executor, plan := newCancellationTestExecutor(cancellationTestTransport(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusTooManyRequests,
							Header: http.Header{"Retry-After": {"5"}},
							Body:   io.NopCloser(strings.NewReader("quota unavailable"))}, nil
					}), 1)
					executor.SetLogger(logger)
					executor.SetMaxAttempts(2)
					executor.maxHintWait = time.Second
					if decision == "canceled" {
						executor.maxHintWait = 10 * time.Second
						timer := time.AfterFunc(time.Second, cancel)
						defer timer.Stop()
					}
					result, err := executor.Execute(ctx, plan)
					if decision == "canceled" && !errors.Is(err, context.Canceled) {
						t.Fatalf("expected cancellation, got %v", err)
					}
					if result == nil || len(result.Steps) != 1 || result.Steps[0].DispatchCount != 1 {
						t.Fatalf("expected one failed dispatch, got %+v", result)
					}
				})
				events := map[string]bool{}
				for _, span := range recorder.Ended() {
					for _, event := range span.Events() {
						if !strings.HasPrefix(event.Name, "step.retry.") {
							continue
						}
						events[event.Name] = true
						if len(event.Attributes) == 0 || event.Attributes[0].Key != "request_id" || event.Attributes[0].Value.AsString() != requestID {
							t.Errorf("%s lost the caller request ID: %v", event.Name, event.Attributes)
						}
					}
				}
				logs := map[string]bool{}
				for _, entry := range logger.GetLogs() {
					operation, _ := entry.Fields["operation"].(string)
					if operation == "step_retry" || operation == "retry_delay" {
						logs[operation] = true
						if entry.Fields["request_id"] != requestID {
							t.Errorf("%s lost the caller request ID: %v", operation, entry.Fields)
						}
					}
				}
				if !events["step.retry."+decision] || !logs["step_retry"] {
					t.Fatal("missing retry decision observations")
				}
				if decision == "canceled" && (!events["step.retry.backoff"] || !logs["retry_delay"]) {
					t.Fatal("missing wait observations before cancellation")
				}
			})
		}
	}
}

func TestTerminalFailureLogCarriesCoreRequestID(t *testing.T) {
	for _, tc := range []struct{ body, operation string }{
		{`{"success":false,"error":{"code":"UNAVAILABLE","retryable":true}}`, "agent_http_call_failed"},
		{`{"success":false,"error":{"code":"UNAVAILABLE","retryable":false}}`, "step_retry_stopped"},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			logger := &TestLogger{}
			executor, plan := newCancellationTestExecutor(cancellationTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}), 1)
			executor.SetLogger(logger)
			executor.SetMaxAttempts(1)
			const id = "terminal-test-request"
			if _, err := executor.Execute(core.WithRequestID(t.Context(), id), plan); err != nil {
				t.Fatal(err)
			}
			for _, entry := range logger.GetLogs() {
				if entry.Fields["operation"] == tc.operation && entry.Fields["request_id"] == id {
					return
				}
			}
			t.Fatalf("%s missing caller request ID", tc.operation)
		})
	}
}

func TestExecutorFinalizesCancellationDuringRetryWait(t *testing.T) {
	recorder := setupExecutorTestTracer(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(WithRequestID(t.Context(), "retry-fixture"))
		defer cancel()
		timer := time.AfterFunc(time.Second, cancel)
		defer timer.Stop()
		executor, plan := newCancellationTestExecutor(cancellationTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"5"}},
				Body: io.NopCloser(strings.NewReader("temporarily unavailable"))}, nil
		}), 1)
		executor.SetMaxAttempts(3)
		interrupts := &retryTestInterruptController{}
		executor.SetInterruptController(interrupts)
		result, err := executor.Execute(ctx, plan)
		if !errors.Is(err, context.Canceled) || result == nil || len(result.Steps) != 1 {
			t.Fatalf("unexpected cancellation: %+v, %v", result, err)
		}
		step := result.Steps[0]
		if step.DispatchCount != 1 || step.EndTime.IsZero() || step.Duration != time.Second ||
			step.RetryNotBefore.IsZero() || step.Dispatches[0].Response != "temporarily unavailable" {
			t.Fatalf("canceled retry did not retain its failed step: %+v", step)
		}
		if interrupts.called {
			t.Fatal("canceled retry reached post-step approval")
		}
	})
	observed := map[string]bool{}
	for _, span := range recorder.Ended() {
		if span.Name() != "orchestrator.step.step-1" {
			continue
		}
		if span.Status().Code != codes.Error {
			t.Fatal("canceled wait did not mark its failed step span")
		}
		for _, event := range span.Events() {
			if len(event.Attributes) != 0 && event.Attributes[0].Key == "request_id" &&
				event.Attributes[0].Value.AsString() == "retry-fixture" {
				observed[event.Name] = true
			}
		}
	}
	if !observed["step.retry.backoff"] || !observed["step.retry.canceled"] {
		t.Fatalf("missing correlated retry events: %v", observed)
	}
}

type retryTestInterruptController struct {
	mockInterruptController
	called bool
}

func (i *retryTestInterruptController) CheckOnError(context.Context, RoutingStep, error, int) (*ExecutionCheckpoint, error) {
	i.called = true
	return nil, nil
}

func TestRetryHintBoundariesAndConfiguration(t *testing.T) {
	now := time.Date(2026, time.November, 23, 12, 0, 0, 0, time.UTC)
	date := now.Add(30 * time.Second)
	if parsed, overflow := retryHintTime(date.Format(http.TimeFormat), now, false); overflow || !parsed.Equal(date) {
		t.Fatalf("HTTP date parsed as %s, overflow=%v", parsed, overflow)
	}
	if delay, allowed := hintedRetryDelay(now, time.Second, 30*time.Second, date, time.Time{}, false, false); !allowed || delay != 30*time.Second {
		t.Fatalf("wait equal to cap returned %v, %v", delay, allowed)
	}
	t.Setenv("TRUVAG3_STEP_RETRY_MAX_HINT_WAIT", "12s")
	if got := NewSmartExecutor(nil).maxHintWait; got != 12*time.Second {
		t.Fatalf("standalone hint cap = %v", got)
	}
	configInput := func(value string) ConfigResolution {
		return ConfigResolution{Environment: EnvironmentStrict, LookupEnv: func(key string) (string, bool) {
			return value, key == "TRUVAG3_STEP_RETRY_MAX_HINT_WAIT"
		}}
	}
	resolved, err := ResolveOrchestratorConfig(configInput("12s"))
	if err != nil || resolved.Config.ExecutionOptions.StepRetryMaxHintWait != 12*time.Second {
		t.Fatalf("canonical hint cap did not resolve: %v", err)
	}
	t.Setenv("TRUVAG3_STEP_RETRY_MAX_HINT_WAIT", "0s")
	if _, err := ResolveOrchestratorConfig(configInput("0s")); err == nil {
		t.Fatal("invalid explicit cap accepted in strict mode")
	}
	if got := NewSmartExecutor(nil).maxHintWait; got != defaultStepRetryMaxHintWait {
		t.Fatalf("compatibility fallback hint cap = %v", got)
	}
}

func TestContinuationIncludesRetryHintInEveryFailureView(t *testing.T) {
	stamp := time.Date(2026, time.November, 23, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		structured bool
		bounded    bool
	}{
		{name: "plain"},
		{name: "structured", structured: true},
		{name: "bounded", structured: true, bounded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orch := newDigestTestOrchestrator(32768)
			orch.config.FailedOperationView.Disabled = !tc.bounded
			step := &StepResult{StepID: "step-1", AgentName: "a", Error: "rate limited", RetryNotBefore: stamp}
			if tc.structured {
				step.ToolError = json.RawMessage(`{"code":"RATE_LIMITED","details":{"retry_after":"60"}}`)
			}
			result, err := orch.buildContinuationPrompt(t.Context(), "next", map[string]*StepResult{step.StepID: step}, []string{step.StepID}, "continue", 2)
			if err != nil {
				t.Fatal(err)
			}
			hint := continuationRetryHint(step)
			if !strings.Contains(result.Prompt, "Earliest retry for this step (UTC): "+stamp.Format(time.RFC3339)) {
				t.Fatal("continuation omitted the UTC retry time")
			}
			withHint := stepRenderCost(step, "", tc.bounded)
			step.RetryNotBefore = time.Time{}
			if withHint-stepRenderCost(step, "", tc.bounded) != len(hint) {
				t.Fatal("continuation budget did not account for the entire hint")
			}
		})
	}
}
