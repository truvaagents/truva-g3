package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type investigationAI struct {
	sseFixtureAI
	plan string
	err  error
}

type investigationProviderError int

func (e investigationProviderError) StatusCode() int { return int(e) }
func (investigationProviderError) Provider() string  { return "fixture" }
func (investigationProviderError) Model() string     { return "fixture-model" }
func (investigationProviderError) IsTransient() bool { return false }
func (investigationProviderError) IsRetryable() bool { return false }
func (investigationProviderError) Error() string     { return "private provider detail" }

func (c *investigationAI) GenerateResponse(_ context.Context, prompt string, _ *core.AIOptions) (*core.AIResponse, error) {
	if c.err != nil {
		return nil, c.err
	}
	if strings.Contains(prompt, "<execution_results>") || strings.Contains(prompt, "SYNTHESIZE") {
		return &core.AIResponse{Content: "A pod was observed."}, nil
	}
	return &core.AIResponse{Content: c.plan}, nil
}

func TestInvestigationRequest(t *testing.T) {
	for _, body := range []string{`{}`, `{"query":" " }`, `{"query":"a","query":"b"}`, `{"query":"a","session_id":"x"}`, `{"data":{"query":"x"},"query":"y"}`, `{"data":{"query":"x","mode":"operation"}}`, `{"query":"x"}{}`} {
		if _, err := investigationQuery(strings.NewReader(body)); err == nil {
			t.Error(body)
		}
	}
	for _, body := range []string{`{"query":"x"}`, `{"data":{"query":"x"}}`} {
		if s, err := investigationQuery(strings.NewReader(body)); err != nil || s != "x" {
			t.Error(body)
		}
	}
}

func TestInvestigationHandlers(t *testing.T) {
	agent, session, logger := newSSEAgentFixture(t, &sseFixtureAI{})
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/pods":
			fmt.Fprint(w, fixtureRead(1, 0).Response)
		case "/describe":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"success":false,"error":{"message":"missing deployment","retryable":false}}`)
		default:
			writes.Add(1)
			fmt.Fprint(w, `{"success":true}`)
		}
	}))
	defer server.Close()
	discovery := core.NewMockDiscovery()
	err := discovery.Register(t.Context(), &core.ServiceInfo{ID: "devops", Name: "devops-tool", Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: []core.Capability{
		{Name: "get_pods", Endpoint: "/pods"}, {Name: "describe_resource", Endpoint: "/describe"}, {Name: "rollout_restart", Endpoint: "/write"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const plan = `{"terminal":true,"steps":[{"step_id":"step-1","agent_name":"devops-tool","instruction":"Read pods","metadata":{"capability":"get_pods","parameters":{"namespace":"default"}}},{"step_id":"step-2","agent_name":"devops-tool","instruction":"Inspect deployment","metadata":{"capability":"describe_resource","parameters":{"resource_type":"deployment","resource_name":"missing"}}}]}`
	client := &investigationAI{plan: plan}
	config := orchestration.NewDefaultOrchestratorConfig()
	config.CacheEnabled = false
	guard := investigationGuard{}
	orch, err := orchestration.CreateResolvedOrchestrator(config, orchestration.OrchestratorDependencies{Discovery: discovery, AIClient: client, Logger: logger, PipelineHooks: []core.PipelineHook{securityReportHook{}, guard}, AgentInputProcessor: guard})
	if err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()
	if err = orch.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	agent.orchestrator = orch
	agent.registerInvestigation()
	request := func(report bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/query/report", strings.NewReader(`{"data":{"query":"inspect"}}`))
		if report {
			agent.handleInvestigation(w, r)
		} else {
			agent.handleQuery(w, r)
		}
		return w
	}
	w := request(true)
	if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, `"outcome":"partial"`) || !strings.Contains(body, `"failed_steps":1`) || strings.Contains(body, `"steps":`) {
		t.Fatalf("%d: %s", w.Code, body)
	}
	w = request(false)
	if w.Code != 500 || strings.Contains(w.Body.String(), "resume executor") {
		t.Fatalf("legacy status %d %s", w.Code, w.Body.String())
	}
	stream := func() string {
		out := httptest.NewRecorder()
		NewSSEHandler(agent).ServeHTTP(out, httptest.NewRequest("POST", "/chat/stream", strings.NewReader(`{"session_id":"`+session+`","message":"inspect","options":{"investigation_report":true}}`)))
		return out.Body.String()
	}
	if body := stream(); !strings.Contains(body, "event: done") || !strings.Contains(body, "Partial investigation") || !strings.Contains(body, `"outcome":"partial"`) {
		t.Fatal(body)
	}
	client.partial = true
	if body := stream(); strings.Contains(body, "event: done") || strings.Contains(body, "retained answer") {
		t.Fatalf("incomplete stream: %s", body)
	}
	client.plan = strings.Replace(plan, "describe_resource", "rollout_restart", 1)
	if w = request(true); w.Code == 200 || writes.Load() != 0 {
		t.Fatalf("write accepted %d %d", w.Code, writes.Load())
	}
	client.plan = `{"steps":[],"needs_user_input":{"question":"Which namespace?","missing_fields":["namespace"]}}`
	w = request(true)
	if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, `"clarification"`) || !strings.Contains(body, "Which namespace?") || strings.Contains(body, `"outcome"`) {
		t.Fatalf("clarification: %d %s", w.Code, body)
	}
	client.plan = `{"terminal":true,"steps":[]}`
	if w = request(true); w.Code == 200 {
		t.Fatal("accepted report with no evidence")
	}
	if w = request(false); w.Code != 200 {
		t.Fatalf("legacy zero step: %d %s", w.Code, w.Body.String())
	}
	for _, code := range []int{http.StatusBadRequest, http.StatusTooManyRequests} {
		client.err = fmt.Errorf("planning: %w", investigationProviderError(code))
		w = request(true)
		if w.Code != code || strings.Contains(w.Body.String(), "private provider detail") || !strings.Contains(w.Body.String(), `"outcome":"failed"`) {
			t.Fatalf("provider %d: %d %s", code, w.Code, w.Body.String())
		}
	}
}
