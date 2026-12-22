//go:build integration

package orchestration_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Exercise the real traced client even when a propagator omits a field from Fields.
type b3Propagator struct {
	propagation.TraceContext
	advertise           bool
	proofHeader         string
	injectedBeforeProof atomic.Bool
}

func (p *b3Propagator) Fields() []string {
	fields := p.TraceContext.Fields()
	if p.advertise {
		return append(fields, "X-B3-TraceId")
	}
	return fields
}

func (p *b3Propagator) Inject(ctx context.Context, carrier propagation.TextMapCarrier) {
	p.injectedBeforeProof.Store(carrier.Get(p.proofHeader) == "")
	p.TraceContext.Inject(ctx, carrier)
	carrier.Set("X-B3-TraceId", "synthetic-trace")
}

type traceProofProvider struct {
	header string
	calls  atomic.Int32
}

func (p *traceProofProvider) Authorize(context.Context, orchestration.CredentialRequest) (http.Header, error) {
	p.calls.Add(1)
	return http.Header{p.header: {"synthetic-proof"}}, nil
}

func TestCredentialTracingHeaderOwnership(t *testing.T) {
	// The initial OTel global delegates permanently to the first registration.
	// Keep that delegate inert and restore the original after these serial cases.
	original := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	t.Cleanup(func() { otel.SetTextMapPropagator(original) })

	for _, kind := range []string{"smart", "workflow"} {
		for _, tc := range []struct {
			name      string
			advertise bool
			required  string
			optional  string
			want      error
		}{
			{"advertised proof", true, "x-b3-traceid", "", orchestration.ErrInvalidOrchestratorConfig},
			{"advertised optional", true, "Authorization", "x-b3-traceid", orchestration.ErrInvalidOrchestratorConfig},
			{"overwrite proof", false, "x-b3-traceid", "", orchestration.ErrActionDenied},
			{"inject omitted optional", false, "Authorization", "x-b3-traceid", orchestration.ErrActionDenied},
			{"independent trace and proof", true, "X-Proof", "", nil},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				propagator := &b3Propagator{advertise: tc.advertise, proofHeader: tc.required}
				otel.SetTextMapPropagator(propagator)
				provider := &traceProofProvider{header: tc.required}
				cfg := orchestration.CredentialConfig{
					Provider: provider, AllowedHeaders: []string{tc.required}, RequiredHeaders: []string{tc.required},
				}
				if tc.optional != "" {
					cfg.AllowedHeaders = append(cfg.AllowedHeaders, tc.optional)
				}

				var connections, requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					incoming := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
					if trace.SpanContextFromContext(incoming).TraceID() != (trace.TraceID{1}) || r.Header.Get("X-B3-TraceId") != "synthetic-trace" ||
						r.Header.Get("X-TruvaG3-Request-ID") != "local-request" || r.Header.Get("X-TruvaG3-Original-Request-ID") != "root-request" ||
						r.Header.Get("X-Proof") != "synthetic-proof" {
						t.Error("expected both trace headers and the provider proof")
					}
					_, _ = io.WriteString(w, `{"success":true}`)
				}))
				defer server.Close()

				wantSends := 0
				if tc.want == nil {
					wantSends = 1
				}
				call, err := tracingCall(t, kind, server, cfg, wantSends)
				if tc.want == orchestration.ErrInvalidOrchestratorConfig {
					if !errors.Is(err, tc.want) || provider.calls.Load() != 0 || requests.Load() != 0 {
						t.Fatalf("construction error=%v provider=%d requests=%d", err, provider.calls.Load(), requests.Load())
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
					TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2},
				}))
				ctx = telemetry.WithBaggage(ctx, "request_id", "local-request", "original_request_id", "root-request")
				ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
					GetConn: func(string) { connections.Add(1) },
				})
				err = call(ctx)
				if !propagator.injectedBeforeProof.Load() {
					t.Fatal("expected trace injection before attaching provider headers")
				}
				if got := provider.calls.Load(); got > 1 || (tc.want == nil && got != 1) {
					t.Fatalf("unexpected provider call count %d", got)
				}
				if !errors.Is(err, tc.want) || errors.Is(err, orchestration.ErrDispatchUncertain) ||
					int(connections.Load()) != wantSends || int(requests.Load()) != wantSends {
					t.Fatalf("error=%v connections=%d requests=%d, want %v and %d sends", err, connections.Load(), requests.Load(), tc.want, wantSends)
				}
			})
		}
	}
}

func tracingCall(t *testing.T, kind string, server *httptest.Server, cfg orchestration.CredentialConfig, wantSends int) (func(context.Context) error, error) {
	t.Helper()
	addr := server.Listener.Addr().(*net.TCPAddr)
	service := &core.ServiceInfo{ID: "catalog", Name: "catalog", Type: core.ComponentTypeTool, Address: addr.IP.String(), Port: addr.Port}
	if kind == "workflow" {
		executor, err := orchestration.NewWorkflowExecutorWithCredentials(nil, nil, cfg)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			_, err := executor.CallService(ctx, service, "read", map[string]any{})
			return err
		}, nil
	}

	catalog := orchestration.NewAgentCatalogWithFixtures(map[string]*orchestration.AgentInfo{
		service.ID: {Registration: service, Capabilities: []orchestration.EnhancedCapability{{Name: "read", Endpoint: "/read"}}},
	})
	executor, err := orchestration.NewSmartExecutorWithCredentials(catalog, cfg)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		step, err := executor.ExecuteStep(ctx, orchestration.RoutingStep{
			StepID: "one", AgentName: service.Name, Metadata: map[string]any{"capability": "read"},
		})
		if step == nil || step.DispatchCount != wantSends || len(step.Dispatches) != wantSends || step.Success != (err == nil) {
			t.Errorf("expected %d smart dispatches and matching history, got error %v", wantSends, err)
		}
		return err
	}, nil
}
