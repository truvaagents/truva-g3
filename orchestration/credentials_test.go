package orchestration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

type testAuthorizer func(context.Context, CredentialRequest) (http.Header, error)

func (f testAuthorizer) Authorize(ctx context.Context, r CredentialRequest) (http.Header, error) {
	return f(ctx, r)
}

func testCredentials(f testAuthorizer) CredentialConfig {
	return CredentialConfig{Provider: f, AllowedHeaders: []string{"authorization", "DPoP"}, RequiredHeaders: []string{"Authorization"}}
}

func testProof(context.Context, CredentialRequest) (http.Header, error) {
	return http.Header{"Authorization": {"Bearer current"}}, nil
}

func protectedSmart(t *testing.T, n int, provider testAuthorizer, wire cancellationTestTransport) (*SmartExecutor, *RoutingPlan) {
	t.Helper()
	legacy, plan := newCancellationTestExecutor(nil, n)
	executor, err := NewSmartExecutorWithCredentials(legacy.catalog, testCredentials(provider))
	if err != nil {
		t.Fatal(err)
	}
	executor.credentials.transport = wire
	executor.SetMaxAttempts(3)
	executor.SetStepRetryBackoff(core.BackoffConfig{InitialDelay: time.Millisecond, MaxDelay: time.Millisecond, BackoffFactor: 1})
	return executor, plan
}

func TestCredentialConstruction(t *testing.T) {
	invalid := []CredentialConfig{{}, testCredentials(nil)}
	for _, name := range []string{"", "bad name", "x-truvag3-test", "Host", "traceparent", "Cookie", "Content-Type", "Proxy-Authorization", "DPOP"} {
		cfg := testCredentials(testProof)
		cfg.AllowedHeaders = append(cfg.AllowedHeaders, name)
		invalid = append(invalid, cfg)
	}
	for _, names := range [][]string{nil, {"unlisted"}, {"Authorization", "AUTHORIZATION"}} {
		cfg := testCredentials(testProof)
		cfg.RequiredHeaders = names
		invalid = append(invalid, cfg)
	}
	if got, err := NewSmartExecutorWithCredentials(nil, testCredentials(testProof)); got != nil || !errors.Is(err, ErrInvalidOrchestratorConfig) {
		t.Fatal("missing catalog accepted")
	}
	catalog := NewAgentCatalogWithFixtures(nil)
	for i, cfg := range invalid {
		if got, err := NewSmartExecutorWithCredentials(catalog, cfg); got != nil || !errors.Is(err, ErrInvalidOrchestratorConfig) {
			t.Errorf("case %d accepted", i)
		}
	}
	for _, factory := range []func(*OrchestratorConfig, OrchestratorDependencies) (*AIOrchestrator, error){CreateOrchestrator, CreateResolvedOrchestrator} {
		config := NewDefaultOrchestratorConfig()
		cfg := testCredentials(testProof)
		deps := OrchestratorDependencies{Discovery: NewMockDiscovery(), AIClient: &mockAIClientRemediationFlow{}, Credentials: &cfg}
		config.PropagatedHeaders = map[string]string{"dpop": "collision"}
		if o, err := factory(config, deps); err == nil || o != nil {
			t.Fatal("propagation collision accepted")
		}
		config.PropagatedHeaders = nil
		config.HITL.Enabled = true
		if o, err := factory(config, deps); err == nil || o != nil {
			t.Fatal("unbound approval accepted")
		}
		config.HITL.Enabled = false
		o, err := factory(config, deps)
		if err != nil || o.executor.credentials == nil {
			t.Fatalf("credential setup: %v", err)
		}
		cfg.Provider = nil
		cfg.AllowedHeaders[0] = "changed"
		cfg.RequiredHeaders[0] = "changed"
		headers, err := o.executor.credentials.authorize(t.Context(), CredentialRequest{})
		if err != nil || headers.Get("Authorization") != "Bearer current" {
			t.Fatal("policy aliases caller configuration")
		}
	}
}

func TestCredentialRefusalAndContainment(t *testing.T) {
	const secret = "must-never-escape"
	for _, tc := range []struct {
		name      string
		headers   http.Header
		err, want error
	}{
		{"missing", nil, nil, ErrActionDenied},
		{"optional only", http.Header{"DPoP": {"proof"}}, nil, ErrActionDenied},
		{"empty", http.Header{"authorization": {" "}}, nil, ErrActionDenied},
		{"newline", http.Header{"authorization": {"x\r\nadmin: true"}}, nil, ErrActionDenied},
		{"duplicate", http.Header{"Authorization": {"a"}, "authorization": {"b"}}, nil, ErrActionDenied},
		{"multiple", http.Header{"Authorization": {"a", "b"}}, nil, ErrActionDenied},
		{"undeclared", http.Header{"authorization": {"a"}, "X-Test": {"x"}}, nil, ErrActionDenied},
		{"panic", nil, nil, ErrCredentialUnavailable},
		{"unavailable", nil, errors.New(secret), ErrCredentialUnavailable},
		{"denial", http.Header{"Authorization": {"a"}}, fmt.Errorf("%s: %w", secret, ErrActionDenied), ErrActionDenied},
		{"authority", nil, fmt.Errorf("%s: %w", secret, ErrExecutionAuthorityLost), ErrExecutionAuthorityLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, sends := 0, 0
			e, p := protectedSmart(t, 1, func(context.Context, CredentialRequest) (http.Header, error) {
				calls++
				if tc.name == "panic" {
					panic(secret)
				}
				return tc.headers, tc.err
			}, func(*http.Request) (*http.Response, error) { sends++; return successfulCancellationResponse(), nil })
			e.SetOAuthToken("legacy")
			result, err := e.ExecuteStep(WithOAuthToken(t.Context(), "ctx-legacy"), p.Steps[0])
			if !errors.Is(err, tc.want) || calls != 1 || sends != 0 || result == nil || result.DispatchCount != 0 || result.Success {
				t.Fatalf("got %v, calls %d, sends %d, step %+v", err, calls, sends, result)
			}
			saved, _ := json.Marshal(result)
			if strings.Contains(string(saved)+err.Error(), secret) {
				t.Fatal("provider secret escaped")
			}
		})
	}
}

// Exercise the boundary in the default suite without replacing the process
// propagator. The integration tests also drive a real custom propagator.
func TestCredentialFinalHeaderConflict(t *testing.T) {
	for _, name := range []string{"authorization", "dPoP"} {
		t.Run(name, func(t *testing.T) {
			var sends int
			e, plan := protectedSmart(t, 1, testProof, func(*http.Request) (*http.Response, error) {
				sends++
				return successfulCancellationResponse(), nil
			})
			trace := e.credentials.client.Transport
			e.credentials.client.Transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Authorization") != "" {
					t.Error("trace transport received the credential")
				}
				injected := req.Clone(req.Context())
				injected.Header[name] = []string{"injected"}
				return trace.RoundTrip(injected)
			})
			step, err := e.ExecuteStep(t.Context(), plan.Steps[0])
			if !errors.Is(err, ErrActionDenied) || errors.Is(err, ErrDispatchUncertain) ||
				sends != 0 || step.DispatchCount != 0 || len(step.Dispatches) != 0 {
				t.Fatalf("collision: err=%v sends=%d step=%+v", err, sends, step)
			}
		})
	}
}

func TestCredentialProofOnlyExcludesBearer(t *testing.T) {
	var acquisitions, sends int
	cfg := CredentialConfig{
		Provider: testAuthorizer(func(context.Context, CredentialRequest) (http.Header, error) {
			acquisitions++
			return http.Header{"X-Proof": {"signed"}}, nil
		}),
		AllowedHeaders: []string{"X-Proof"}, RequiredHeaders: []string{"X-Proof"},
	}
	wire := cancellationTestTransport(func(r *http.Request) (*http.Response, error) {
		sends++
		if values := r.Header.Values("X-Proof"); len(values) != 1 || values[0] != "signed" {
			t.Error("missing or duplicate proof")
		}
		for name := range r.Header {
			if strings.EqualFold(name, "Authorization") {
				t.Error("proof-only request included a bearer header")
			}
		}
		return successfulCancellationResponse(), nil
	})

	legacy, plan := newCancellationTestExecutor(nil, 1)
	smart, err := NewSmartExecutorWithCredentials(legacy.catalog, cfg)
	if err != nil {
		t.Fatal(err)
	}
	workflow, err := NewWorkflowExecutorWithCredentials(workflowDiscovery(t), nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	smart.SetOAuthToken("legacy-default")
	workflow.client.SetOAuthToken("legacy-default")
	smart.credentials.transport, workflow.credentials.transport = wire, wire
	for _, ctx := range []context.Context{t.Context(), WithOAuthToken(t.Context(), "legacy-user")} {
		if _, err := smart.ExecuteStep(ctx, plan.Steps[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := workflow.CallAgent(ctx, "catalog", "read", nil); err != nil {
			t.Fatal(err)
		}
	}
	if acquisitions != 4 || sends != 4 {
		t.Fatalf("expected one proof and send per call, got %d proofs and %d sends", acquisitions, sends)
	}

	// Authorization stays reserved even when absent from AllowedHeaders.
	trace := smart.credentials.client.Transport
	smart.credentials.client.Transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
		injected := req.Clone(req.Context())
		injected.Header["aUtHoRiZaTiOn"] = []string{"Bearer unexpected"}
		return trace.RoundTrip(injected)
	})
	step, err := smart.ExecuteStep(t.Context(), plan.Steps[0])
	if !errors.Is(err, ErrActionDenied) || step == nil || step.DispatchCount != 0 || acquisitions != 5 || sends != 4 {
		t.Fatalf("late bearer conflict: err=%v step=%+v proofs=%d sends=%d", err, step, acquisitions, sends)
	}
}

func TestCredentialPreconditions(t *testing.T) {
	for _, mode := range []string{"defaults", "context", "approval", "resume", "saved", "pre-resolved", "canceled", "ambiguous", "invalid-url", "route", "header", "marshal"} {
		t.Run(mode, func(t *testing.T) {
			var calls, sends atomic.Int32
			e, p := protectedSmart(t, 1, func(ctx context.Context, r CredentialRequest) (http.Header, error) {
				calls.Add(1)
				return testProof(ctx, r)
			}, func(*http.Request) (*http.Response, error) {
				sends.Add(1)
				return successfulCancellationResponse(), nil
			})
			ctx := t.Context()
			switch mode {
			case "defaults":
				e.SetPropagatedHeaders(map[string]string{"Dpop": "reserved"})
			case "context":
				ctx = WithPropagatedHeaders(ctx, map[string]string{"aUtHoRiZaTiOn": "legacy"})
			case "approval":
				e.SetInterruptController(&cancellationHITLController{})
			case "resume":
				ctx = WithResumeMode(ctx, "saved")
			case "saved":
				ctx = WithCompletedSteps(ctx, map[string]*StepResult{"step-1": {Success: true}})
			case "pre-resolved":
				ctx = WithPreResolvedParams(ctx, map[string]any{"q": "approved"}, "step-1")
			case "canceled":
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			case "ambiguous":
				p.Steps = append(p.Steps, p.Steps[0])
			case "route":
				ctx = WithPropagatedHeaders(ctx, map[string]string{"x-HTTP-Method-override": "DELETE"})
			case "header":
				p.Steps[0].StepID = "bad\nheader"
			case "invalid-url":
				e.catalog.agents["test-tool"].Registration.Address = "user:pw@localhost"
			case "marshal":
				p.Steps[0].Metadata["parameters"] = map[string]any{"bad": make(chan int)}
			}
			result, err := e.Execute(ctx, p)
			if err == nil || calls.Load() != 0 || sends.Load() != 0 {
				t.Fatalf("err %v calls %d sends %d", err, calls.Load(), sends.Load())
			}
			if result != nil {
				for _, step := range result.Steps {
					if step.DispatchCount != 0 {
						t.Fatal("local error counted as dispatch")
					}
				}
			}
		})
	}
}

func TestCredentialAttemptAndDispatch(t *testing.T) {
	for _, denyRetry := range []bool{false, true} {
		t.Run(fmt.Sprintf("deny-retry-%t", denyRetry), func(t *testing.T) {
			var requests []CredentialRequest
			var deadline time.Time
			var proof http.Header
			sends := 0
			e, p := protectedSmart(t, 1, func(ctx context.Context, r CredentialRequest) (http.Header, error) {
				requests = append(requests, r)
				deadline, _ = ctx.Deadline()
				if denyRetry && r.Attempt == 2 {
					return nil, ErrActionDenied
				}
				proof = http.Header{"Authorization": {fmt.Sprintf("current-%d", r.Attempt)}, "DPOP": {"signed"}}
				return proof, nil
			}, func(r *http.Request) (*http.Response, error) {
				sends++
				proof["Authorization"][0] = "aliased"
				body, _ := io.ReadAll(r.Body)
				req := requests[len(requests)-1]
				limit, ok := r.Context().Deadline()
				if !ok || !deadline.Equal(limit) || req.BodySHA256 != sha256.Sum256(body) || !strings.HasPrefix(string(body), `{"data":`) ||
					req.Operation != "test-tool.observe" || req.URL != r.URL.String() || req.Method != http.MethodPost || req.CallID == "" ||
					r.GetBody != nil || r.Header.Get("Authorization") != fmt.Sprintf("current-%d", sends) || r.Header.Get("DPoP") != "signed" ||
					r.Header.Get("X-Extra") != "turn" || r.Header.Get("X-TruvaG3-Step-ID") != "step-1" {
					t.Errorf("attempt %d changed request or proof", sends)
				}
				resp := successfulCancellationResponse()
				if sends == 1 {
					resp.StatusCode = 503
				}
				return resp, nil
			})
			e.catalog.agents["test-tool"].Registration.Type = core.ComponentTypeAgent
			e.SetHTTPTimeout(time.Second)
			e.SetOAuthToken("legacy")
			e.SetPropagatedHeaders(map[string]string{"X-Extra": "default"})
			ctx := WithPropagatedHeaders(WithOAuthToken(t.Context(), "stale"), map[string]string{"X-Extra": "turn"})
			result, err := e.ExecuteStep(ctx, p.Steps[0])
			if len(requests) != 2 || requests[0].CallID != requests[1].CallID || requests[0].Attempt != 1 || requests[1].Attempt != 2 ||
				result == nil || result.DispatchCount != sends || len(result.Dispatches) != sends {
				t.Fatalf("requests %+v, step %+v err %v", requests, result, err)
			}
			if denyRetry && (sends != 1 || !errors.Is(err, ErrActionDenied)) || !denyRetry && (sends != 2 || err != nil || !result.Success) {
				t.Fatalf("sends %d err %v", sends, err)
			}
		})
	}
}

func TestCredentialCorrectionRequiresFreshAuthorization(t *testing.T) {
	const original = `{"value":"original"}`
	const corrected = `{"value":"corrected"}`
	const refusal = `{"success":false,"error":{"code":"INVALID","retryable":true}}`
	var requests []CredentialRequest
	var sends int
	e, plan := protectedSmart(t, 1, func(ctx context.Context, req CredentialRequest) (http.Header, error) {
		requests = append(requests, req)
		if req.BodySHA256 != sha256.Sum256([]byte(original)) {
			return nil, ErrActionDenied
		}
		return testProof(ctx, req)
	}, func(req *http.Request) (*http.Response, error) {
		sends++
		body, err := io.ReadAll(req.Body)
		if err != nil || string(body) != original {
			t.Errorf("unexpected dispatch: %s, err=%v", body, err)
		}
		return &http.Response{StatusCode: http.StatusUnprocessableEntity, Body: io.NopCloser(strings.NewReader(refusal))}, nil
	})
	ai := newMockAIClientWithResponse(map[string]any{
		"should_retry": true, "suggested_changes": map[string]any{"value": "corrected"},
	})
	e.SetErrorAnalyzer(NewErrorAnalyzer(ai, nil))
	// A correction has a separate budget but still needs its own proof.
	e.SetMaxAttempts(1)
	plan.Steps[0].Metadata["parameters"] = map[string]any{"value": "original"}
	step, err := e.ExecuteStep(t.Context(), plan.Steps[0])
	if !errors.Is(err, ErrActionDenied) || step == nil || step.Success || len(ai.calls) != 1 || len(requests) != 2 {
		t.Fatalf("expected denial after one correction, got err=%v analyses=%d requests=%+v", err, len(ai.calls), requests)
	}
	first, second := requests[0], requests[1]
	if first.CallID == "" || second.CallID != first.CallID || first.Attempt != 1 || second.Attempt != 2 ||
		second.BodySHA256 != sha256.Sum256([]byte(corrected)) {
		t.Fatalf("unexpected authorization attempts: %+v", requests)
	}
	if sends != 1 || step.DispatchCount != 1 || len(step.Dispatches) != 1 ||
		step.Dispatches[0].Parameters["value"] != "original" || step.Dispatches[0].Response != refusal {
		t.Fatalf("expected only the original 422 dispatch, got sends=%d records=%+v", sends, step.Dispatches)
	}
}

func TestCredentialAuthorityLossIsRunLocal(t *testing.T) {
	var calls, sends atomic.Int32
	e, p := protectedSmart(t, 4, func(ctx context.Context, r CredentialRequest) (http.Header, error) {
		if calls.Add(1) == 1 {
			return nil, ErrExecutionAuthorityLost
		}
		return testProof(ctx, r)
	}, func(*http.Request) (*http.Response, error) {
		sends.Add(1)
		return successfulCancellationResponse(), nil
	})
	e.SetMaxConcurrency(1)
	if result, err := e.Execute(t.Context(), p); !errors.Is(err, ErrExecutionAuthorityLost) || result.Success || calls.Load() != 1 || sends.Load() != 0 {
		t.Fatalf("queued work escaped: %v calls %d sends %d", err, calls.Load(), sends.Load())
	}
	if result, err := e.Execute(t.Context(), p); err != nil || !result.Success || sends.Load() != 4 {
		t.Fatalf("independent turn: %v sends %d", err, sends.Load())
	}
}

func TestCredentialCancellationAtHandoff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e, p := protectedSmart(t, 1, func(context.Context, CredentialRequest) (http.Header, error) {
		cancel()
		return http.Header{"Authorization": {"temporary"}}, nil
	}, func(*http.Request) (*http.Response, error) { t.Fatal("sent after cancellation"); return nil, nil })
	if _, err := e.ExecuteStep(ctx, p.Steps[0]); !errors.Is(err, context.Canceled) {
		t.Fatalf("handoff: %v", err)
	}
}

func TestCredentialStopsPlanning(t *testing.T) {
	for _, denial := range []string{"local", "401", "403", "second-phase", "none"} {
		t.Run(denial, func(t *testing.T) {
			discovery := NewMockDiscovery()
			svc := &core.ServiceRegistration{ID: "flight-1", Name: "flight-tool", Address: "localhost", Port: 8080,
				Capabilities: []core.Capability{{Name: "search_airports"}, {Name: "search_flights"}}}
			if err := discovery.Register(t.Context(), svc); err != nil {
				t.Fatal(err)
			}
			var calls []CredentialRequest
			sends := 0
			cfg := testCredentials(func(ctx context.Context, r CredentialRequest) (http.Header, error) {
				calls = append(calls, r)
				if denial == "local" || (denial == "second-phase" && len(calls) == 2) {
					return nil, ErrActionDenied
				}
				return testProof(ctx, r)
			})
			ai := &mockAIClientRemediationFlow{}
			o, err := CreateResolvedOrchestrator(NewDefaultOrchestratorConfig(), OrchestratorDependencies{Discovery: discovery, AIClient: ai, Credentials: &cfg})
			if err != nil {
				t.Fatal(err)
			}
			o.catalog.agents = map[string]*AgentInfo{svc.ID: {Registration: svc, Capabilities: []EnhancedCapability{{Name: "search_airports", Endpoint: "/api/airports"}, {Name: "search_flights", Endpoint: "/api/flights"}}}}
			o.executor.credentials.transport = cancellationTestTransport(func(r *http.Request) (*http.Response, error) {
				sends++
				resp := successfulCancellationResponse()
				resp.Body = io.NopCloser(strings.NewReader(`{"success":true,"data":{"iataCode":"JFK"}}`))
				if denial == "401" {
					resp.StatusCode = 401
				}
				if denial == "403" {
					resp.StatusCode = 403
				}
				return resp, nil
			})
			_, err = o.ProcessRequest(t.Context(), "find flights from NYC", nil)
			if denial == "none" {
				if err != nil || sends != 2 || len(calls) != 2 || calls[0].CallID == calls[1].CallID {
					t.Fatalf("second phase: err %v sends %d calls %+v", err, sends, calls)
				}
				return
			}
			wantPlans, wantSends := 1, 1
			if denial == "local" {
				wantSends = 0
			}
			if denial == "second-phase" {
				wantPlans = 2
			}
			if !errors.Is(err, ErrActionDenied) || sends != wantSends || len(calls) != wantPlans || ai.planningCalls != wantPlans || ai.synthCalls != 0 {
				t.Fatalf("err %v calls %d sends %d plans %d synth %d", err, len(calls), sends, ai.planningCalls, ai.synthCalls)
			}
		})
	}
}

func TestCredentialResponseCache(t *testing.T) {
	cfg := testCredentials(testProof)
	cache := &decisionHook{name: "cache", decision: func(gate core.PipelineGate) (*core.PipelineShortCircuitDecision, error) {
		if !gate.ResponseCacheReadDisabled() {
			t.Error("cache not disabled")
		}
		return &core.PipelineShortCircuitDecision{Kind: core.PipelineShortCircuitCache, ShortCircuit: &core.PipelineShortCircuit{Response: "cached"}}, nil
	}}
	for _, legacy := range []bool{false, true} {
		var policy core.PipelineHook = &decisionHook{name: "policy", decision: func(core.PipelineGate) (*core.PipelineShortCircuitDecision, error) {
			return &core.PipelineShortCircuitDecision{Kind: core.PipelineShortCircuitAuthoritative, ShortCircuit: &core.PipelineShortCircuit{Response: "policy"}}, nil
		}}
		if legacy {
			policy = &allStagesHook{name: "legacy", shortCircuit: &core.PipelineShortCircuit{Response: "stale"}}
		}
		o, err := CreateResolvedOrchestrator(NewDefaultOrchestratorConfig(), OrchestratorDependencies{Discovery: NewMockDiscovery(), AIClient: &mockAIClientRemediationFlow{}, Credentials: &cfg, PipelineHooks: []core.PipelineHook{cache, policy}})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := o.ProcessRequest(t.Context(), "test", nil)
		if legacy && !errors.Is(err, ErrActionDenied) || !legacy && (err != nil || resp.Response != "policy") {
			t.Fatalf("legacy %t: %v, %v", legacy, resp, err)
		}
		if _, err = o.ProcessRequest(WithPlanOverride(t.Context(), &RoutingPlan{}), "test", nil); !errors.Is(err, ErrActionDenied) {
			t.Fatalf("resume %v", err)
		}
	}
}

func TestCredentialFailureDuringDispatch(t *testing.T) {
	for _, mode := range []string{"disconnect", "unreadable", "invalid", "null", "denied"} {
		t.Run(mode, func(t *testing.T) {
			sends := 0
			e, p := protectedSmart(t, 1, testProof, func(*http.Request) (*http.Response, error) {
				sends++
				resp := successfulCancellationResponse()
				switch mode {
				case "disconnect":
					return nil, errors.New("private transport failure")
				case "unreadable":
					resp.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
				case "null":
					resp.Body = io.NopCloser(strings.NewReader("null"))
				case "invalid":
					resp.Body = io.NopCloser(strings.NewReader("partial"))
				case "denied":
					resp.StatusCode = http.StatusForbidden
					resp.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
				}
				return resp, nil
			})
			step, err := e.ExecuteStep(t.Context(), p.Steps[0])
			want := ErrDispatchUncertain
			if mode == "denied" {
				want = ErrActionDenied
			}
			if !errors.Is(err, want) || strings.Contains(err.Error(), "private") || step == nil || sends != 1 || step.DispatchCount != 1 || step.Success {
				t.Fatalf("sends %d, result %+v err %v", sends, step, err)
			}
			var response *componentHTTPError
			if mode != "disconnect" && (!errors.As(err, &response) || (mode == "denied" && response.status != 403) || (mode != "denied" && response.status != 200)) {
				t.Fatalf("missing response status: %v", err)
			}
		})
	}
}

func TestCredentialLossAtConcurrentHandoff(t *testing.T) {
	// The first callback releases the other provider only after revocation
	// was observed. Its apparently successful proof must never be sent.
	pending, revoked := make(chan struct{}), make(chan struct{})
	var sends atomic.Int32
	e, p := protectedSmart(t, 2, func(ctx context.Context, r CredentialRequest) (http.Header, error) {
		if strings.HasSuffix(r.CallID, "/1") {
			close(pending)
			select {
			case <-revoked:
				return testProof(ctx, r)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		select {
		case <-pending:
			return nil, ErrExecutionAuthorityLost
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, func(*http.Request) (*http.Response, error) {
		sends.Add(1)
		return successfulCancellationResponse(), nil
	})
	e.SetOnStepComplete(func(_ int, _ int, step RoutingStep, _ StepResult) {
		if step.StepID == "step-2" {
			close(revoked)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := e.Execute(ctx, p)
	if !errors.Is(err, ErrExecutionAuthorityLost) || len(result.Steps) != 2 || sends.Load() != 0 || ctx.Err() != nil {
		t.Fatalf("handoff: %v, sends %d", err, sends.Load())
	}
}

func TestCredentialConcurrentFailures(t *testing.T) {
	uncertain := &componentHTTPError{status: 200, cause: ErrDispatchUncertain}
	for _, order := range [][]error{{uncertain, ErrExecutionAuthorityLost}, {ErrExecutionAuthorityLost, uncertain}} {
		ctx := withCredentialRun(t.Context())
		_ = stopCredentials(ctx, &componentHTTPError{status: 403, cause: ErrActionDenied})
		if err := credentialStop(ctx); err != nil {
			t.Fatalf("denial of one action blocked an independent peer: %v", err)
		}
		for _, failure := range order {
			_ = stopCredentials(ctx, failure)
			peer := credentialStop(ctx)
			var status *componentHTTPError
			if peer == nil || errors.Is(peer, ErrDispatchUncertain) || errors.As(peer, &status) {
				t.Fatalf("unsent peer inherited another action's outcome: %v", peer)
			}
		}
		err := credentialFailure(ctx)
		if !errors.Is(err, ErrDispatchUncertain) || !errors.Is(err, ErrExecutionAuthorityLost) || credentialStop(ctx) != ErrExecutionAuthorityLost {
			t.Fatalf("missing terminal cause: %v", err)
		}
	}
}
