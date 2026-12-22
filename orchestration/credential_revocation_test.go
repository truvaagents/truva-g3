package orchestration

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"go.opentelemetry.io/otel/trace"
)

func requireAuthorityLoss(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrExecutionAuthorityLost) || errors.Is(err, ErrCredentialUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, ErrDispatchUncertain) {
		t.Fatalf("expected only authority loss, got %v", err)
	}
}

type revocationSpan struct {
	trace.Span
	ctx      context.Context
	observed error
}

func (*revocationSpan) IsRecording() bool { return true }

func (s *revocationSpan) RecordError(error, ...trace.EventOption) {
	s.observed = credentialStop(s.ctx)
}

func TestCredentialRevocationPrecedesTelemetry(t *testing.T) {
	cfg := workflowCredentials(func(context.Context, CredentialRequest) (http.Header, error) {
		return nil, ErrExecutionAuthorityLost
	})
	e, err := NewWorkflowExecutorWithCredentials(nil, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := withCredentialRun(t.Context())
	span := &revocationSpan{Span: trace.SpanFromContext(ctx), ctx: ctx}
	service := &core.ServiceRegistration{Name: "catalog", Address: "catalog.test", Port: 80}
	_, err = e.CallService(trace.ContextWithSpan(ctx, span), service, "read", nil)
	requireAuthorityLoss(t, err)
	requireAuthorityLoss(t, span.observed)
}

func TestCredentialRevocationWakesSmartProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waiting := make(chan struct{})
		var sends atomic.Int32
		e, plan := protectedSmart(t, 2, func(ctx context.Context, req CredentialRequest) (http.Header, error) {
			if strings.HasSuffix(req.CallID, "/1") {
				close(waiting)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			<-waiting
			return nil, ErrExecutionAuthorityLost
		}, func(*http.Request) (*http.Response, error) {
			sends.Add(1)
			return successfulCancellationResponse(), nil
		})
		start := time.Now()
		result, err := e.Execute(t.Context(), plan)
		requireAuthorityLoss(t, err)
		if time.Since(start) != 0 || sends.Load() != 0 || len(result.Steps) != 2 {
			t.Fatalf("elapsed %v, sends %d, steps %d", time.Since(start), sends.Load(), len(result.Steps))
		}
	})
}

func TestCredentialRevocationCancelsAcquisitionOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopped := make(chan struct{})
		cfg := workflowCredentials(func(ctx context.Context, req CredentialRequest) (http.Header, error) {
			switch {
			case strings.HasSuffix(req.CallID, "/1"):
				<-ctx.Done()
				close(stopped)
				return nil, ctx.Err()
			case strings.HasSuffix(req.CallID, "/2"):
				// Revoke with one provider blocked and one HTTP request in flight.
				synctest.Wait()
				return nil, ErrExecutionAuthorityLost
			default:
				return testProof(ctx, req)
			}
		})
		e, err := NewWorkflowExecutorWithCredentials(workflowDiscovery(t), nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		e.credentials.timeout = time.Minute
		var sends atomic.Int32
		e.credentials.transport = cancellationTestTransport(func(r *http.Request) (*http.Response, error) {
			sends.Add(1)
			<-stopped
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			return successfulCancellationResponse(), nil
		})
		call := ServiceCall{Type: CallTypeAgent, Target: "catalog", Action: "read"}
		start := time.Now()
		results := e.BatchCall(t.Context(), []ServiceCall{call, call, call})
		requireAuthorityLoss(t, results[0].Cause)
		requireAuthorityLoss(t, results[1].Cause)
		if time.Since(start) != 0 || sends.Load() != 1 || !results[2].Success || results[2].Output["success"] != true {
			t.Fatalf("elapsed %v, sends %d, results %+v", time.Since(start), sends.Load(), results)
		}
	})
}

func TestCredentialRevocationInterruptsRetry(t *testing.T) {
	for _, kind := range []string{"smart", "workflow"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var acquisitions, sends atomic.Int32
				provider := func(ctx context.Context, req CredentialRequest) (http.Header, error) {
					acquisitions.Add(1)
					if strings.HasSuffix(req.CallID, "/2") {
						// Let the first call enter backoff after its 503.
						synctest.Wait()
						return nil, ErrExecutionAuthorityLost
					}
					return testProof(ctx, req)
				}
				wire := cancellationTestTransport(func(*http.Request) (*http.Response, error) {
					sends.Add(1)
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				})
				start := time.Now()
				if kind == "smart" {
					e, p := protectedSmart(t, 2, provider, wire)
					e.SetStepRetryBackoff(core.BackoffConfig{InitialDelay: time.Minute, MaxDelay: time.Minute, BackoffFactor: 1})
					_, err := e.Execute(t.Context(), p)
					requireAuthorityLoss(t, err)
				} else {
					e, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), NewInMemoryStateStore(), nil, workflowCredentials(provider))
					if err != nil {
						t.Fatal(err)
					}
					e.executor.credentials.transport = wire
					w := &WorkflowDefinition{Name: "retry", Steps: []WorkflowStepDefinition{
						{Name: "busy", Agent: "catalog", Action: "read", Retry: &RetryConfig{MaxAttempts: 2, InitialWait: time.Minute}},
						{Name: "revoked", Agent: "catalog", Action: "read"},
					}}
					_, err = e.ExecuteWorkflow(t.Context(), w, nil)
					requireAuthorityLoss(t, err)
				}
				// The workflow coordinator polls for completion every 100ms.
				if time.Since(start) >= time.Second || acquisitions.Load() != 2 || sends.Load() != 1 {
					t.Fatalf("elapsed %v, acquisitions %d, sends %d", time.Since(start), acquisitions.Load(), sends.Load())
				}
			})
		})
	}
}

func TestCredentialRevocationAfterProofBeforeHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		validated := make(chan struct{})
		cfg := workflowCredentials(func(ctx context.Context, req CredentialRequest) (http.Header, error) {
			if strings.HasSuffix(req.CallID, "/1") {
				return testProof(ctx, req)
			}
			<-validated
			return nil, ErrExecutionAuthorityLost
		})
		e, err := NewWorkflowExecutorWithCredentials(workflowDiscovery(t), nil, cfg)
		if err != nil {
			t.Fatal(err)
		}

		// The first proof passed validation. Let its peer revoke the run
		// before the traced transport reaches the final dispatch check.
		traced := e.credentials.client.Transport
		e.credentials.client.Transport = cancellationTestTransport(func(r *http.Request) (*http.Response, error) {
			close(validated)
			<-credentialAuthorityLost(r.Context())
			return traced.RoundTrip(r)
		})
		var sends atomic.Int32
		e.credentials.transport = cancellationTestTransport(func(*http.Request) (*http.Response, error) {
			sends.Add(1)
			return successfulCancellationResponse(), nil
		})

		calls := []ServiceCall{
			{ID: "validated", Type: CallTypeAgent, Target: "catalog", Action: "read"},
			{ID: "revoking", Type: CallTypeCapability, Target: "read", Action: "read"},
		}
		results := e.BatchCall(t.Context(), calls)
		if sends.Load() != 0 || len(results) != len(calls) {
			t.Fatalf("sends %d, results %d", sends.Load(), len(results))
		}
		for i, result := range results {
			requireAuthorityLoss(t, result.Cause)
			if result.CallID != calls[i].ID || result.Success || result.Output != nil || errors.Is(result.Cause, ErrActionDenied) {
				t.Fatalf("unexpected result for %s: %+v", calls[i].ID, result)
			}
		}
	})
}
