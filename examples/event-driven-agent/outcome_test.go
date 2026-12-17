package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
	o "github.com/truvaagents/truva-g3/orchestration"
)

type fixtureAI struct{}

func (fixtureAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: "Fixture response.", FinishReason: "stop"}, nil
}

type fixtureProgress struct{ final string }

func (p *fixtureProgress) Report(e *core.TaskProgress) error {
	if e.Percentage == 100 {
		p.final = e.Message
	}
	return nil
}
func TestIncidentWorkflowDelivery(t *testing.T) {
	t.Setenv("TRUVAG3_SLACK_CHANNEL_INCIDENTS", "#incidents")
	for _, kind := range []string{"all_ok", "missing_link", "first", "ticket", "notification"} {
		t.Run(kind, func(t *testing.T) {
			var calls [3]atomic.Int32
			labels := []string{"first", "ticket", "notification"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				i := map[string]int{"/first": 0, "/ticket": 1, "/notification": 2}[r.URL.Path]
				calls[i].Add(1)
				if kind == labels[i] {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"success":false,"error":{"code":"MISSING_FIELD","message":"bad input fixture","retryable":false}}`)
					return
				}

				data := []string{`{"query":"up","result_type":"vector","samples":[{"value":1}]}`, `{"key":"DEVOPS-11","browse_url":"https://fixture.invalid/browse/DEVOPS-11","id":"11","project_key":"DEVOPS"}`, `{"channel":"#incidents","timestamp":"1.0001","text":"Record DEVOPS-11 https://fixture.invalid/browse/DEVOPS-11","source":"fixture"}`}
				if kind == "missing_link" {
					data[2] = `{"channel":"C12","timestamp":"1.0","text":"Record DEVOPS-11"}`
				}
				fmt.Fprintf(w, `{"success":true,"data":%s}`, data[i])
			}))
			defer server.Close()
			disc := core.NewMockDiscovery()
			plan := &o.RoutingPlan{PlanID: "testplan", OriginalRequest: "fixture", Mode: o.ModeAutonomous, PhaseNumber: 1}
			for i, step := range []struct {
				agent, capability string
				params            map[string]any
			}{
				{"prometheus-query-tool", "query_metrics", map[string]any{"query": "up"}},
				{"jira-tool", "create_issue", map[string]any{"project_key": "DEVOPS", "summary": "fixture", "issue_type": "Task"}},
				{"slack-tool", "send_message", map[string]any{"channel": "#incidents", "text": "Record DEVOPS-11 https://fixture.invalid/browse/DEVOPS-11"}},
			} {
				err := disc.Register(t.Context(), &core.ServiceInfo{ID: step.agent, Name: step.agent, Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: []core.Capability{{Name: step.capability, Endpoint: "/" + labels[i]}}})
				if err != nil {
					t.Fatal(err)
				}
				deps := []string{}
				if i > 0 {
					deps = []string{fmt.Sprintf("step-%d", i)}
				}
				plan.Steps = append(plan.Steps, o.RoutingStep{StepID: fmt.Sprintf("step-%d", i+1), AgentName: step.agent, Instruction: "perform " + step.capability, DependsOn: deps, Metadata: map[string]any{"capability": step.capability, "parameters": step.params}})
			}
			logger := &core.NoOpLogger{}
			config := o.NewDefaultOrchestratorConfig()
			config.CacheEnabled = false
			orch, err := o.CreateResolvedOrchestrator(config, o.OrchestratorDependencies{Discovery: disc, AIClient: fixtureAI{}, Logger: logger})
			if err != nil {
				t.Fatal(err)
			}
			defer orch.Stop()
			if err := orch.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx := o.WithPlanOverride(t.Context(), plan)
			base := core.NewBaseAgent("fixture-agent")
			base.Logger = logger
			base.AI = fixtureAI{}
			base.Discovery = disc
			redisSrv := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: redisSrv.Addr()})
			defer client.Close()
			ks, _ := core.NewRedisKeyspace("audit")
			a := &EventDrivenAgent{BaseAgent: base, orchestrator: orch, redisClient: client, redisKeyspace: ks}
			task := core.NewTask("id", "investigate", map[string]any{"alert_json": `{"labels":{"alertname":"fixture","severity":"critical","instance":"fixture"},"fingerprint":"fixture"}`})
			p := &fixtureProgress{}
			if err = client.Set(ctx, a.alertDedupKey("fixture"), "1", 0).Err(); err != nil {
				t.Fatal(err)
			}
			err = a.HandleAlertInvestigation(ctx, task, p)
			if err != nil {
				t.Fatal(err)
			}
			row := task.Result.(map[string]any)
			out := row["workflow"].(incidentOutcome)
			want := map[string]string{"all_ok": "completed", "missing_link": "incomplete", "first": "failed", "ticket": "incomplete", "notification": "incomplete"}[kind]
			skipped := map[string]int{"first": 2, "ticket": 1}[kind]
			if row["status"] != want || out.Notified != (kind == "all_ok") || out.Skipped != skipped || out.Dispatches != 3-skipped || p.final != out.message() || len(row["tools_used"].([]string)) != out.Dispatches {
				t.Fatalf("result=%+v message=%s", row, p.final)
			}
			if client.Exists(ctx, a.alertDedupKey("fixture")).Val() != 0 {
				t.Fatal("dedup key not released")
			}
			expected := [3]int32{1, 1, 1}
			if kind == "first" {
				expected[1] = 0
			}
			if kind == "first" || kind == "ticket" {
				expected[2] = 0
			}
			for i, want := range expected {
				if calls[i].Load() != want {
					t.Errorf("dispatch %d got %d want %d", i, calls[i].Load(), want)
				}
			}

		})
	}
}

func TestRemediationNeedsMatchingPostcondition(t *testing.T) {
	receipt := func(command, stdout string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"command": command, "exit_code": 0, "stdout": stdout})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	var changes deploymentChanges
	now := time.Unix(100, 0)
	observe := func(capability string, data json.RawMessage, params map[string]any) {
		now = now.Add(time.Second)
		changes.observe(o.StepResult{Capability: capability, StartTime: now, EndTime: now}, data, params)
	}
	observe("kubectl_command", json.RawMessage(`{"command":"kubectl get pods --namespace demo","exit_code":1,"stderr":"forbidden"}`), nil)
	observe("kubectl_command", nil, map[string]any{"argv": []any{"get", "pods"}})
	if changes.status() != "no_change_recorded" {
		t.Fatalf("read marked as remediation: %s", changes.status())
	}
	params := map[string]any{"namespace": "demo", "deployment_name": "web", "replicas": 2}
	observe("rollout_restart", receipt("kubectl rollout restart deployment/web -n demo", "deployment.apps/web restarted"), params)
	observe("kubectl_command", receipt("kubectl rollout status deployment/web --namespace demo", "deployment \"web\" successfully rolled out\nprogressing"), nil)
	if changes.status() != "unverified" {
		t.Fatal("nonterminal line accepted")
	}
	for _, ns := range []string{"other", "demo"} {
		observe("kubectl_command", receipt("kubectl rollout status deployment/web --namespace "+ns, "Waiting for deployment \"web\" rollout to finish...\n"+`deployment "web" successfully rolled out`+"\n"), nil)
		if (changes.status() == "verified") != (ns == "demo") {
			t.Errorf("namespace=%s status=%s", ns, changes.status())
		}
	}
	observe("scale_deployment", receipt("kubectl scale deployment web --replicas 2 -n demo", "deployment.apps/web scaled"), params)
	for _, generation := range []int{1, 2} {
		state := fmt.Sprintf(`{"kind":"Deployment","metadata":{"namespace":"demo","name":"web","generation":2},"spec":{"replicas":2},"status":{"observedGeneration":%d,"replicas":2,"readyReplicas":2,"updatedReplicas":2,"availableReplicas":2}}`, generation)
		if generation == 2 {
			changes.checkScale(state, time.Unix(99, 0))
			if changes.status() != "unverified" {
				t.Fatal("overlapping replica check accepted")
			}
		}
		observe("kubectl_command", receipt("kubectl get deployment web -o json -n demo", state), nil)
		if (changes.status() == "verified") != (generation == 2) {
			t.Errorf("generation=%d status=%s", generation, changes.status())
		}
	}
	observe("rollout_restart", nil, params)
	if changes.status() != "failed" {
		t.Fatal("failed command counted as verified")
	}
}

func TestIncidentUpdateReceipt(t *testing.T) {
	t.Setenv("TRUVAG3_SLACK_CHANNEL_INCIDENTS", "#ops")
	ex := &o.ExecutionResult{Success: true, Steps: []o.StepResult{
		{Success: true, AgentName: "jira-tool", Capability: "update_issue", Parameters: map[string]any{"issue_key": "DEVOPS-1"}, Response: `{"success":true,"data":{"issue_key":"DEVOPS-1"}}`},
		{Success: true, AgentName: "slack-tool", Capability: "send_message", Parameters: map[string]any{"channel": "#ops"}, Response: `{"success":true,"data":{"channel":"C1","timestamp":"1","text":"https://jira.invalid/browse/DEVOPS-11"}}`},
	}}
	out, _, _ := incidentWorkflow(ex)
	if out.Notified {
		t.Fatal("accepted link for another record")
	}
	ex.Steps[1].Response = `{"success":true,"data":{"channel":"C1","timestamp":"1","text":"https://jira.invalid/browse/DEVOPS-1"}}`
	out, _, _ = incidentWorkflow(ex)
	if !out.Notified || out.Status != "incomplete" {
		t.Fatalf("missing investigation: %+v", out)
	}
}

func TestBlockedRemediation(t *testing.T) {
	t.Setenv("TRUVAG3_SLACK_CHANNEL_INCIDENTS", "#incidents")
	params := map[string]any{"namespace": "demo", "deployment_name": "web"}
	ex := &o.ExecutionResult{Steps: []o.StepResult{
		{Success: true, AgentName: "prometheus-query-tool", Capability: "query_metrics", Parameters: map[string]any{"query": "up"}, Response: `{"success":true,"data":{"query":"up","samples":[{"value":1}]}}`},
		{AgentName: "devops-tool", Capability: "rollout_restart", Skipped: true, Metadata: map[string]any{"planned_parameters": params}},
		{Success: true, AgentName: "jira-tool", Capability: "create_issue", Parameters: map[string]any{"project_key": "DEVOPS"}, Response: `{"success":true,"data":{"key":"DEVOPS-1"}}`},
		{Success: true, AgentName: "slack-tool", Capability: "send_message", Parameters: map[string]any{"channel": "#incidents"}, Response: `{"success":true,"data":{"channel":"C1","timestamp":"1","text":"https://jira.invalid/browse/DEVOPS-1"}}`},
	}}
	out, _, _ := incidentWorkflow(ex)
	if out.Status != "incomplete" || out.Remediation != "blocked" || !out.Notified {
		t.Fatalf("blocked=%+v", out)
	}
	ex.Steps[1].Success = true
	out, _, _ = incidentWorkflow(ex)
	if out.Status != "completed" || out.Remediation != "no_change_recorded" {
		t.Fatalf("refinement=%+v", out)
	}
	ex.Steps[1].Success = false
	ex.Steps = append(ex.Steps, o.StepResult{Success: true, AgentName: "devops-tool", Capability: "rollout_restart", Parameters: params, Response: `{"success":true,"data":{"command":"kubectl rollout restart deployment/web -n demo","exit_code":0,"stdout":"deployment.apps/web restarted"}}`},
		o.StepResult{Success: true, AgentName: "devops-tool", Capability: "kubectl_command", Response: `{"success":true,"data":{"command":"kubectl rollout status deployment/web --namespace demo","exit_code":0,"stdout":"deployment \"web\" successfully rolled out"}}`})
	ex.Steps[4].EndTime = time.Unix(100, 0)
	ex.Steps[5].EndTime = time.Unix(102, 0)
	for _, start := range []time.Time{{}, time.Unix(99, 0)} {
		ex.Steps[5].StartTime = start
		out, _, _ = incidentWorkflow(ex)
		if out.Remediation != "unverified" || out.Status == "completed" {
			t.Fatalf("premature rollout confirmation: %+v", out)
		}
	}
	ex.Steps[5].StartTime = time.Unix(101, 0)
	out, _, _ = incidentWorkflow(ex)
	if out.Status != "completed" || out.Remediation != "verified" {
		t.Fatalf("recovery=%+v", out)
	}
}
