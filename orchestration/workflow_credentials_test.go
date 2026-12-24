package orchestration

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

type workflowProvider func(context.Context, CredentialRequest) (http.Header, error)

func (p workflowProvider) Authorize(ctx context.Context, req CredentialRequest) (http.Header, error) {
	return p(ctx, req)
}

func workflowCredentials(p workflowProvider) CredentialConfig {
	return CredentialConfig{Provider: p, AllowedHeaders: []string{"Authorization", "DPoP"}, RequiredHeaders: []string{"Authorization"}}
}

func workflowDiscovery(t *testing.T) *MockDiscovery {
	t.Helper()
	discovery := NewMockDiscovery()
	if err := discovery.Register(t.Context(), &core.ServiceRegistration{
		Name: "catalog", Health: core.HealthHealthy, Address: "catalog.invalid", Port: 8080,
		Capabilities: []core.Capability{{Name: "read"}},
	}); err != nil {
		t.Fatal(err)
	}
	return discovery
}

func protectedWorkflow() *WorkflowDefinition {
	return &WorkflowDefinition{
		Name:    "lookup",
		OnError: &ErrorHandler{Strategy: "continue"},
		Steps: []WorkflowStepDefinition{
			{Name: "x", Agent: "catalog", Action: "read", Retry: &RetryConfig{MaxAttempts: 3}},
			{Name: "y", Capability: "read", Action: "read", DependsOn: []string{"x"}, Inputs: map[string]any{"previous": "${steps.x.output}"}},
		},
	}
}

func TestWorkflowCredentialPrerequisites(t *testing.T) {
	d, store := workflowDiscovery(t), NewInMemoryStateStore()
	if _, err := NewWorkflowEngineWithCredentials(d, store, nil, CredentialConfig{}); !errors.Is(err, ErrInvalidOrchestratorConfig) {
		t.Fatalf("empty declaration: %v", err)
	}
	cfg := workflowCredentials(func(context.Context, CredentialRequest) (http.Header, error) {
		t.Error("authorization ran before prerequisite checks")
		return nil, ErrActionDenied
	})
	if _, err := NewWorkflowEngineWithCredentials(d, nil, nil, cfg); err == nil {
		t.Fatal("missing state store accepted")
	}
	var missingStore *InMemoryStateStore
	if _, err := NewWorkflowEngineWithCredentials(d, missingStore, nil, cfg); err == nil {
		t.Fatal("nil state store accepted")
	}
	var missingDiscovery *MockDiscovery
	if _, err := NewWorkflowEngineWithCredentials(missingDiscovery, store, nil, cfg); err == nil {
		t.Fatal("nil discovery accepted")
	}
	e, err := NewWorkflowEngineWithCredentials(d, store, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"require_approval", "validate_output"} {
		if _, err := e.ParseWorkflowYAML([]byte("name: check\nsteps:\n  - name: first\n    " + field + ": true")); !errors.Is(err, ErrActionDenied) {
			t.Fatalf("YAML %s: %v", field, err)
		}
	}
	for _, controller := range []InterruptController{nil, newMockInterruptController()} {
		e.SetInterruptController(controller)
		w := protectedWorkflow()
		w.Steps[1].RequireApproval = true
		if execution, err := e.ExecuteWorkflow(t.Context(), w, nil); execution != nil || !errors.Is(err, ErrActionDenied) {
			t.Fatalf("mandatory approval: execution=%v err=%v", execution, err)
		}
	}
	w := protectedWorkflow()
	w.Steps[0].Retry.MaxAttempts = 0
	if execution, err := e.ExecuteWorkflow(t.Context(), w, nil); execution != nil || err == nil {
		t.Fatal("accepted a retry policy that skips dispatch")
	}
}

func TestWorkflowCredentialFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		providerErr error
		status      int
		want        error
	}{
		{"denied", fmt.Errorf("private: %w", ErrActionDenied), 0, ErrActionDenied},
		{"revoked", ErrExecutionAuthorityLost, 0, ErrExecutionAuthorityLost},
		{"unavailable", errors.New("private"), 0, ErrCredentialUnavailable},
		{"unauthorized", nil, 401, ErrActionDenied},
		{"forbidden", nil, 403, ErrActionDenied},
		{"redirect", nil, 307, ErrActionDenied},
		{"body failed", nil, 200, ErrDispatchUncertain},
		{"decode failed", nil, 200, ErrDispatchUncertain},
		{"null", nil, 200, ErrDispatchUncertain},
		{"truncated 503", nil, 503, ErrDispatchUncertain},
		{"unexpected success", nil, 201, ErrDispatchUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var acquisitions, sends int
			cfg := workflowCredentials(func(context.Context, CredentialRequest) (http.Header, error) {
				acquisitions++
				return http.Header{"Authorization": {"sample"}}, tc.providerErr
			})
			e, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), NewInMemoryStateStore(), nil, cfg)
			if err != nil {
				t.Fatal(err)
			}
			e.executor.credentials.transport = cancellationTestTransport(func(*http.Request) (*http.Response, error) {
				sends++
				body := iotest.ErrReader(errors.New("private"))
				switch tc.name {
				case "decode failed":
					body = strings.NewReader("invalid")
				case "null":
					body = strings.NewReader("null")
				case "unexpected success":
					body = strings.NewReader("{}")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(body)}, nil
			})
			result, err := e.ExecuteWorkflow(t.Context(), protectedWorkflow(), nil)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private") || result.Status != ExecutionFailed || result.Steps["y"].Attempts != 0 {
				t.Fatalf("unexpected result %v error %v", result, err)
			}
			if acquisitions != 1 || sends != min(tc.status, 1) {
				t.Fatalf("acquisitions %d sends %d", acquisitions, sends)
			}
			if step := result.Steps["y"]; errors.Is(err, ErrActionDenied) && (step.Status != StepSkipped || step.Error != "") {
				t.Fatalf("dependent inherited its parent's denial: %+v", step)
			}
			if tc.status != 0 {
				var httpErr *componentHTTPError
				if !errors.As(err, &httpErr) || httpErr.status != tc.status {
					t.Fatalf("lost HTTP %d: %v", tc.status, err)
				}
			}
		})
	}
}

func TestWorkflowCredentialRetry(t *testing.T) {
	var calls []CredentialRequest
	cfg := workflowCredentials(func(ctx context.Context, req CredentialRequest) (http.Header, error) {
		calls = append(calls, req)
		if _, ok := ctx.Deadline(); !ok {
			t.Error("provider lacks deadline")
		}
		return http.Header{"Authorization": {fmt.Sprint(req.Attempt)}}, nil
	})
	e, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), NewInMemoryStateStore(), nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.SetOAuthToken("unused")
	e.SetPropagatedHeaders(map[string]string{"X-Tenant": "default"})
	ctx := WithPropagatedHeaders(WithOAuthToken(t.Context(), "unused"), map[string]string{"X-Tenant": "bound"})
	var sends int
	e.executor.credentials.transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
		sends++
		call := calls[sends-1]
		body, err := io.ReadAll(req.Body)
		if err != nil || call.Operation != "catalog.read" || req.Header.Get("Authorization") != fmt.Sprint(call.Attempt) || req.Header.Get("X-Tenant") != "bound" || sha256.Sum256(body) != call.BodySHA256 {
			t.Error("request or headers did not match the approved attempt")
		}
		if sends == 1 {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("busy"))}, nil
		}
		if sends == 3 && !strings.Contains(string(body), "previous\":{") {
			t.Error("missing previous output")
		}
		return successfulCancellationResponse(), nil
	})
	result, err := e.ExecuteWorkflow(ctx, protectedWorkflow(), nil)
	if err != nil || result.Status != ExecutionCompleted || len(calls) != 3 || sends != 3 {
		t.Fatalf("calls=%v result=%v err=%v", calls, result, err)
	}
	for id, want := range map[string]int{"x": 2, "y": 1} {
		if got := result.Steps[id].DispatchCount; got == nil || *got != want {
			t.Errorf("expected %d handoffs for %s", want, id)
		}
	}
	if calls[0].CallID != calls[1].CallID || calls[0].Attempt != 1 || calls[1].Attempt != 2 || calls[2].Attempt != 1 ||
		!strings.HasSuffix(calls[0].CallID, "/1") || !strings.HasSuffix(calls[2].CallID, "/2") {
		t.Fatalf("unstable binding: %v", calls)
	}
}

func TestWorkflowCredentialStepTimeoutDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := protectedWorkflow()
		w.Steps[0].Timeout = 3 * time.Second
		w.Steps[0].Retry.InitialWait = 2 * time.Second
		deadline := time.Now().Add(w.Steps[0].Timeout)
		var acquisitions, sends int
		cfg := workflowCredentials(func(ctx context.Context, req CredentialRequest) (http.Header, error) {
			acquisitions++
			if got, _ := ctx.Deadline(); !got.Equal(deadline) {
				t.Errorf("provider deadline %v, want %v", got, deadline)
			}
			time.Sleep(2 * time.Second) // Only one second remains for the send and retry wait.
			return testProof(ctx, req)
		})
		e, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), NewInMemoryStateStore(), nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		e.executor.credentials.timeout = time.Minute
		e.executor.credentials.transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
			sends++
			if got, _ := req.Context().Deadline(); !got.Equal(deadline) {
				t.Errorf("dispatch deadline %v, want %v", got, deadline)
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		})
		result, err := e.ExecuteWorkflow(t.Context(), w, nil)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDispatchUncertain) || result.Status != ExecutionFailed {
			t.Fatalf("expected step deadline during retry wait, got %v", err)
		}
		step := result.Steps["x"]
		if step.Status != StepFailed || step.EndTime == nil || !step.EndTime.Equal(deadline) {
			t.Fatalf("step did not fail at %v: %+v", deadline, step)
		}
		if acquisitions != 1 || sends != 1 || step.Attempts != 1 || result.Steps["y"].Attempts != 0 {
			t.Fatalf("acquisitions=%d sends=%d attempts=%d dependent attempts=%d", acquisitions, sends, step.Attempts, result.Steps["y"].Attempts)
		}
	})
}

func TestWorkflowCredentialDirectAndHealth(t *testing.T) {
	var acquisitions int
	cfg := workflowCredentials(func(context.Context, CredentialRequest) (http.Header, error) {
		acquisitions++
		return http.Header{"Authorization": {"sample"}}, nil
	})
	d := workflowDiscovery(t)
	e, err := NewWorkflowExecutorWithCredentials(d, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.credentials.transport = NewMockRoundTripper()
	if _, err := e.CallAgent(t.Context(), "catalog", "read", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CallCapability(t.Context(), "read", "read", nil); err != nil {
		t.Fatal(err)
	}
	svc := d.services["catalog"][0]
	if _, err := e.CallService(t.Context(), svc, "private%xx", nil); !errors.Is(err, ErrActionDenied) || strings.Contains(err.Error(), "private") {
		t.Fatalf("invalid URL not safely rejected: %v", err)
	}
	e.client.SetPropagatedHeaders(map[string]string{"dPoP": "collision"})
	if _, err := e.CallService(t.Context(), svc, "read", nil); !errors.Is(err, ErrActionDenied) {
		t.Fatalf("collision: %v", err)
	}
	results := e.BatchCall(t.Context(), []ServiceCall{{Type: CallTypeCapability, Target: "read", Action: "read"}})
	if len(results) != 1 || results[0].Success || !errors.Is(results[0].Cause, ErrActionDenied) {
		t.Fatalf("missing batch denial: %v", results)
	}
	e.client.httpClient.Transport = cancellationTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.Header.Get("DPoP") != "" || r.Header.Get("Authorization") != "" {
			t.Error("health check acquired protected headers")
		}
		return successfulCancellationResponse(), nil
	})
	if !e.HealthCheck(WithOAuthToken(t.Context(), "unused"), svc) || acquisitions != 2 {
		t.Fatalf("unexpected health or acquisition count %d", acquisitions)
	}
}

// Release in-flight requests and waiting providers after a failure is recorded.
type revokeStore struct {
	WorkflowStateStore
	release chan struct{}
}

func (s *revokeStore) UpdateStepExecution(ctx context.Context, workflowID, id string, step *StepExecution) error {
	if step.Status == StepFailed {
		select {
		case <-s.release:
		default:
			close(s.release)
		}
	}
	return s.WorkflowStateStore.UpdateStepExecution(ctx, workflowID, id, step)
}

func TestWorkflowCredentialDenialSkipsUntouchedSteps(t *testing.T) {
	for _, strategy := range []string{"fail", "continue"} {
		t.Run(strategy, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &revokeStore{NewInMemoryStateStore(), make(chan struct{})}
				var acquisitions, sends atomic.Int32
				cfg := workflowCredentials(func(context.Context, CredentialRequest) (http.Header, error) {
					acquisitions.Add(1)
					return http.Header{"Authorization": {"sample"}}, nil
				})
				e, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), store, nil, cfg)
				if err != nil {
					t.Fatal(err)
				}
				// Occupy every worker before returning a single 403. The other
				// four calls finish only after the denial has been recorded.
				allSending := make(chan struct{})
				var denied string
				e.executor.credentials.transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
					switch sends.Add(1) {
					case 1:
						denied = strings.TrimPrefix(req.URL.Path, "/")
						<-allSending
						return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
					case 5:
						close(allSending)
					}
					<-store.release
					return successfulCancellationResponse(), nil
				})
				w := &WorkflowDefinition{Name: "branches", OnError: &ErrorHandler{Strategy: strategy}}
				for i := range 7 {
					root := fmt.Sprint(i)
					w.Steps = append(w.Steps,
						WorkflowStepDefinition{Name: root, Agent: "catalog", Action: root},
						WorkflowStepDefinition{Name: root + "-child", Agent: "catalog", Action: "read", DependsOn: []string{root}},
						WorkflowStepDefinition{Name: root + "-leaf", Agent: "catalog", Action: "read", DependsOn: []string{root + "-child"}},
					)
				}
				execution, err := e.ExecuteWorkflow(t.Context(), w, nil)
				var failure *componentHTTPError
				if !errors.Is(err, ErrActionDenied) || !errors.As(err, &failure) || failure.status != http.StatusForbidden ||
					execution.Status != ExecutionFailed || acquisitions.Load() != 5 || sends.Load() != 5 {
					t.Fatalf("error=%v acquisitions=%d sends=%d", err, acquisitions.Load(), sends.Load())
				}
				completed := 0
				for id, step := range execution.Steps {
					node := execution.DAG.GetNode(id)
					switch {
					case id == denied:
						if step.Status != StepFailed || node.Status != NodeFailed || step.Attempts != 1 || !strings.Contains(step.Error, "403") {
							t.Fatalf("lost denial: %+v", step)
						}
					case step.Status == StepCompleted:
						completed++
						if node.Status != NodeCompleted || len(node.Dependencies) != 0 || step.Attempts != 1 || step.Output["success"] != true {
							t.Fatalf("lost in-flight evidence: %+v", step)
						}
					default:
						if step.Status != StepSkipped || node.Status != NodeSkipped || step.Attempts != 0 || step.Error != "" || step.StartTime != nil {
							t.Fatalf("incorrect disposition of untouched step: %+v", step)
						}
					}
				}
				if completed != 4 {
					t.Fatalf("completed %d independently authorized calls, want 4", completed)
				}
			})
		})
	}
}

func TestWorkflowCredentialStopWhileQueued(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstSend := make(chan struct{})
	store := &revokeStore{NewInMemoryStateStore(), make(chan struct{})}
	var sends, acquires atomic.Int32
	cfg := workflowCredentials(func(ctx context.Context, req CredentialRequest) (http.Header, error) {
		switch acquires.Add(1) {
		case 1:
		case 2:
			select {
			case <-firstSend:
				return nil, ErrExecutionAuthorityLost
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		default:
			select {
			case <-store.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return http.Header{"Authorization": {"sample"}}, nil
	})
	e, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), store, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.executor.credentials.transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
		if sends.Add(1) == 1 {
			close(firstSend)
		}
		select {
		case <-store.release:
			return successfulCancellationResponse(), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	w := &WorkflowDefinition{Name: "siblings"}
	for i := range 12 {
		w.Steps = append(w.Steps, WorkflowStepDefinition{Name: fmt.Sprint(i), Agent: "catalog", Action: "read"})
	}
	result, err := e.ExecuteWorkflow(ctx, w, nil)
	completed := 0
	for _, step := range result.Steps {
		if step.Status == StepCompleted {
			completed++
		}
	}
	if !errors.Is(err, ErrExecutionAuthorityLost) || sends.Load() != 1 || acquires.Load() > 5 || completed != 1 {
		t.Fatalf("sends=%d acquisitions=%d completed=%d err=%v", sends.Load(), acquires.Load(), completed, err)
	}
}

func TestWorkflowCredentialCancellationDuringDispatch(t *testing.T) {
	cfg := workflowCredentials(func(context.Context, CredentialRequest) (http.Header, error) {
		return http.Header{"Authorization": {"sample"}}, nil
	})
	e, err := NewWorkflowEngineWithCredentials(workflowDiscovery(t), NewInMemoryStateStore(), nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var sends int
	e.executor.credentials.transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
		sends++
		cancel()
		return nil, req.Context().Err()
	})
	result, err := e.ExecuteWorkflow(ctx, protectedWorkflow(), nil)
	if step := result.Steps["x"]; step.DispatchCount == nil || *step.DispatchCount != 1 || step.Status != StepFailed || !strings.Contains(step.Error, ErrDispatchUncertain.Error()) || step.EndTime == nil {
		t.Fatalf("lost step outcome: %+v", step)
	}
	if sends != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, ErrDispatchUncertain) {
		t.Fatalf("lost cancellation or dispatch uncertainty: sends=%d err=%v", sends, err)
	}
}

func TestWorkflowCredentialLegacyRetry(t *testing.T) {
	for _, status := range []int{401, 403, 503} {
		e := NewWorkflowEngine(workflowDiscovery(t), NewInMemoryStateStore(), nil)
		var sends int
		e.executor.client.httpClient.Transport = cancellationTestTransport(func(*http.Request) (*http.Response, error) {
			sends++
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
		})
		w := protectedWorkflow()
		w.OnError = nil
		result, err := e.ExecuteWorkflow(t.Context(), w, nil)
		if result.Steps["x"].DispatchCount != nil {
			t.Error("legacy count should be absent")
		}
		if err == nil || sends != 3 {
			t.Fatalf("legacy status %d sends=%d err=%v", status, sends, err)
		}
	}
}

func TestWorkflowCredentialApplicationError(t *testing.T) {
	e, err := NewWorkflowExecutorWithCredentials(workflowDiscovery(t), nil, testCredentials(testProof))
	if err != nil {
		t.Fatal(err)
	}
	e.credentials.transport = cancellationTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("temporary application error"))}, nil
	})
	_, err = e.CallAgent(t.Context(), "catalog", "read", nil)
	var failure *componentHTTPError
	if !errors.As(err, &failure) || failure.status != 503 || !strings.Contains(err.Error(), "temporary application error") || isCredentialFailure(err) {
		t.Fatalf("lost application response: %v", err)
	}
}

func TestLegacyWorkflowDrainsAcceptedCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := NewWorkflowEngine(workflowDiscovery(t), NewInMemoryStateStore(), nil)
		started, finish := make(chan struct{}), make(chan struct{})
		e.executor.client.httpClient.Transport = cancellationTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/fail" {
				<-started
				return &http.Response{StatusCode: 500, Body: http.NoBody}, nil
			}
			close(started)
			select {
			case <-req.Context().Done():
				t.Error("a sibling failure cancelled an accepted legacy call")
				return nil, req.Context().Err()
			case <-finish:
				return successfulCancellationResponse(), nil
			}
		})
		w := &WorkflowDefinition{Name: "legacy", Steps: []WorkflowStepDefinition{
			{Name: "slow", Agent: "catalog", Action: "read"},
			{Name: "failed", Agent: "catalog", Action: "fail"},
		}}
		done := make(chan error, 1)
		go func() {
			_, err := e.ExecuteWorkflow(t.Context(), w, nil)
			done <- err
		}()
		<-started
		synctest.Wait()
		close(finish)
		if err := <-done; err == nil {
			t.Fatal("expected workflow failure")
		}
	})
}
