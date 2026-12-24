package orchestration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type credentialTraceLogger struct {
	TestLogger
	closeSpan trace.SpanContext
}

func (l *credentialTraceLogger) WarnWithContext(ctx context.Context, msg string, fields map[string]any) {
	if fields["operation"] == "component_response_close" {
		l.closeSpan = trace.SpanContextFromContext(ctx)
	}
	l.TestLogger.WarnWithContext(ctx, msg, fields)
}

type failingCredentialClose struct{ io.ReadCloser }

func (b failingCredentialClose) Close() error {
	_ = b.ReadCloser.Close()
	return errors.New("private close detail")
}

func checkCredentialLogs(t *testing.T, logger *TestLogger, expected ...string) {
	t.Helper()
	for _, entry := range logger.GetLogs() {
		op, _ := entry.Fields["operation"].(string)
		if op == "" || entry.Fields["request_id"] != "request-test" {
			t.Errorf("missing correlation for %q", entry.Message)
		}
		text := fmt.Sprint(entry.Message, entry.Fields)
		if strings.Contains(text, "private") {
			t.Error("private value in log")
		}
	}
	for _, op := range expected {
		if len(logger.GetLogsByOperation(op)) != 1 {
			t.Errorf("expected one %s log", op)
		}
	}
}

func TestCredentialDispatchLogCorrelation(t *testing.T) {
	for _, tc := range []struct {
		name, op string
		agent    bool
	}{{"tool", "call_tool", false}, {"agent", "call_agent_service", true}} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := setupExecutorTestTracer(t)
			logger := &credentialTraceLogger{}
			executor, plan := protectedSmart(t, 1, func(context.Context, CredentialRequest) (http.Header, error) {
				return http.Header{"Authorization": {"Bearer private-proof"}}, nil
			}, func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("X-TruvaG3-Request-ID") != "request-test" {
					t.Error("wire request ID mismatch")
				}
				res := successfulCancellationResponse()
				res.Body = failingCredentialClose{res.Body}
				return res, nil
			})
			if tc.agent {
				executor.catalog.agents["test-tool"].Registration.Type = core.ComponentTypeAgent
			}
			executor.SetLogger(logger)
			ctx := telemetry.WithBaggage(t.Context(), "request_id", "request-test")
			r, err := executor.Execute(ctx, plan)
			if err != nil || !r.Success {
				t.Fatalf("step failed: %v", err)
			}
			checkCredentialLogs(t, &logger.TestLogger, "agent_http_call", tc.op, "component_http_request", "component_response_close", "agent_http_response")
			if !logger.closeSpan.IsValid() {
				t.Fatal("response-close warning lost its span")
			}
			for _, span := range recorder.Ended() {
				if !strings.HasPrefix(span.Name(), "orchestrator.step.") {
					continue
				}
				if len(span.Events()) == 0 || strings.Contains(fmt.Sprint(span.Events(), span.Attributes()), "private") {
					t.Error("missing step events or private diagnostic on span")
				}
				if !span.SpanContext().Equal(logger.closeSpan) {
					t.Error("warning outside step span")
				}
				for _, ev := range span.Events() {
					if len(ev.Attributes) == 0 || ev.Attributes[0].Key != "request_id" || ev.Attributes[0].Value.AsString() != "request-test" {
						t.Errorf("%s missing leading request_id", ev.Name)
					}
				}
				return
			}
			t.Error("step span missing")
		})
	}
}

func TestWorkflowCredentialDispatchAccounting(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		status, deny, attempts, sends int
	}{
		{"local denial", 0, 1, 1, 0}, {"receiver denial", 403, 0, 1, 1}, {"denial after retry", 503, 2, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: server.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			space, err := core.NewRedisKeyspace("dispatch")
			if err != nil {
				t.Fatal(err)
			}
			store, err := NewRedisStateStoreWithClient(client, space, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			logger := &TestLogger{}
			engine, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), store, logger, workflowCredentials(func(_ context.Context, req CredentialRequest) (http.Header, error) {
				if req.Attempt == tc.deny {
					return nil, fmt.Errorf("private diagnostic: %w", ErrActionDenied)
				}
				return http.Header{"Authorization": {"Bearer private-proof"}}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			sends := 0
			engine.executor.credentials.transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
				sends++
				if req.Header.Get("X-TruvaG3-Request-ID") != "request-test" {
					t.Error("wire request ID mismatch")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("busy"))}, nil
			})
			w := protectedWorkflow()
			w.Steps[0].Retry.InitialWait = time.Millisecond
			ctx := telemetry.WithBaggage(t.Context(), "request_id", "request-test")
			recorder := setupExecutorTestTracer(t)
			ctx, end := telemetry.StartChildSpan(ctx, "review.workflow")
			result, err := engine.ExecuteWorkflow(ctx, w, nil)
			end()
			if !errors.Is(err, ErrActionDenied) || sends != tc.sends {
				t.Fatalf("sends=%d error=%v", sends, err)
			}
			checkCredentialLogs(t, logger, "workflow_execution_start", "workflow_step_start", "workflow_step_stopped")
			if entry := logger.GetLogsByOperation("workflow_step_stopped"); len(entry) != 1 || entry[0].Fields["dispatch_count"] != sends || entry[0].Fields["attempts"] != tc.attempts {
				t.Error("workflow log lost attempt or handoff count")
			}
			spans := recorder.Ended()
			if len(spans) == 0 {
				t.Fatal("missing workflow span")
			}
			span := spans[len(spans)-1]
			if span.Status().Code != codes.Error || strings.Contains(fmt.Sprint(span.Events()), "private") {
				t.Error("expected sanitized error span")
			}
			failureSeen := false
			for _, ev := range span.Events() {
				if ev.Name == "workflow_step_failed" {
					failureSeen = true
				}
				if !strings.HasPrefix(ev.Name, "workflow_") {
					continue
				}
				if len(ev.Attributes) == 0 || ev.Attributes[0].Key != "request_id" || ev.Attributes[0].Value.AsString() != "request-test" {
					t.Errorf("%s missing leading request_id", ev.Name)
				}
			}
			if !failureSeen {
				t.Error("missing step failure event")
			}
			verify := func(r *WorkflowExecution) {
				t.Helper()
				x, y := r.Steps["x"], r.Steps["y"]
				if x.Error == "" || x.Attempts != tc.attempts || x.DispatchCount == nil || *x.DispatchCount != sends || y.DispatchCount == nil || *y.DispatchCount != 0 || y.Status != StepSkipped {
					t.Errorf("wrong counts or status: x=%+v y=%+v", x, y)
				}
			}
			verify(result)
			saved, err := store.GetExecution(ctx, result.WorkflowID, result.ID)
			if err != nil {
				t.Fatal(err)
			}
			verify(saved)
			if len(saved.Errors) != 1 || errors.Is(saved.Errors[0], ErrActionDenied) {
				t.Fatal("stored execution should retain one opaque error")
			}
			if err := store.UpdateStepExecution(ctx, saved.WorkflowID, saved.ID, saved.Steps["x"]); err != nil {
				t.Fatal(err)
			}
			listed, err := store.ListExecutions(ctx, saved.WorkflowID)
			if err != nil || len(listed) != 1 || len(listed[0].Errors) != 1 {
				t.Fatalf("lost failed workflow: %v", err)
			}
			verify(listed[0])
		})
	}
}
