package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/orchestration"
)

type incidentOutcome struct {
	Status       string `json:"status"`
	Dispatches   int    `json:"dispatches"`
	Skipped      int    `json:"skipped"`
	Investigated bool   `json:"investigated"`
	Remediation  string `json:"remediation"`
	RecordKey    string `json:"record_key,omitempty"`
	Notified     bool   `json:"notified"`
}

func (w incidentOutcome) message() string {
	return fmt.Sprintf("Investigation %s. %d dispatches, %d skipped steps.", w.Status, w.Dispatches, w.Skipped)
}

var incidentKey = regexp.MustCompile(`^DEVOPS-[1-9][0-9]*$`)

// Task delivery, checkpoint finalization and the incident's business outcome
// are independent. Never issue another write while assessing a receipt.
func incidentWorkflow(ex *orchestration.ExecutionResult) (incidentOutcome, []string, []StepResultSummary) {
	out := incidentOutcome{Status: "incomplete", Remediation: "no_change_recorded"}
	tools := []string{}
	steps := []StepResultSummary{}
	if ex == nil {
		return out, tools, steps
	}
	var recordURL string
	var changes deploymentChanges
	for _, s := range ex.Steps {
		steps = append(steps, StepResultSummary{ToolName: s.AgentName, Success: s.Success, Skipped: s.Skipped, Duration: s.Duration.String()})
		if s.Skipped {
			out.Skipped++
			if !s.Success && s.AgentName == "devops-tool" {
				planned, _ := s.Metadata["planned_parameters"].(map[string]any)
				changes.blockedChange(s.Capability, planned)
			}
			continue
		}
		params := s.Parameters
		if n := len(s.Dispatches); n > 0 {
			params = s.Dispatches[n-1].Parameters
		}
		count := max(s.DispatchCount, len(s.Dispatches))
		out.Dispatches += count
		if count > 0 && !slices.Contains(tools, s.AgentName) {
			tools = append(tools, s.AgentName)
		}
		data, err := orchestration.SuccessfulToolData(s)
		if s.AgentName == "devops-tool" {
			if changes.observe(s, data, params) {
				out.Investigated = true
			}
			continue
		}
		if err != nil {
			continue
		}
		switch s.AgentName + "/" + s.Capability {
		case "prometheus-query-tool/query_metrics", "prometheus-query-tool/query_range", "devops-observability-tool/query_logs", "devops-observability-tool/query_logs_range":
			if hasObservations(data, params) {
				out.Investigated = true
			}
		case "jira-tool/create_issue", "jira-tool/update_issue":
			var issue struct {
				Key      string
				IssueKey string `json:"issue_key"`
				URL      string `json:"browse_url"`
			}
			if json.Unmarshal(data, &issue) != nil {
				continue
			}
			if s.Capability == "update_issue" {
				if params["issue_key"] != issue.IssueKey {
					continue
				}
				issue.Key = issue.IssueKey
			} else if params["project_key"] != "DEVOPS" {
				continue
			}
			if incidentKey.MatchString(issue.Key) {
				out.RecordKey, recordURL, out.Notified = issue.Key, issue.URL, false
			}
		case "slack-tool/send_message", "slack-tool/send_rich_message":
			var msg struct{ Timestamp, Text, Channel string }
			if out.RecordKey == "" || json.Unmarshal(data, &msg) != nil || msg.Timestamp == "" || msg.Channel == "" || params["channel"] != incidentChannel() {
				continue
			}
			if strings.HasPrefix(msg.Channel, "#") && msg.Channel != incidentChannel() {
				continue
			}
			var blocks []byte
			if s.Capability == "send_rich_message" {
				blocks, _ = json.Marshal(params["blocks"])
			}
			// update_issue returns only the key. Require a human-facing
			// link for that exact issue, including in Slack Block Kit.
			link := `https?://[^\s<>"|]+/browse/` + out.RecordKey
			if recordURL != "" {
				if !strings.HasSuffix(recordURL, "/browse/"+out.RecordKey) || (!strings.HasPrefix(recordURL, "https://") && !strings.HasPrefix(recordURL, "http://")) {
					continue
				}
				link = regexp.QuoteMeta(recordURL)
			}
			if regexp.MustCompile(link + `\b`).MatchString(msg.Text + " " + string(blocks)) {
				out.Notified = true
			}
		}
	}
	out.Remediation = changes.status()
	switch {
	case ex.ClarificationNeeded != nil:
		out.Status = "clarification"
	case !out.Investigated && out.RecordKey == "" && !ex.Success:
		out.Status = "failed"
	case out.Investigated && out.Notified && (out.Remediation == "no_change_recorded" || out.Remediation == "verified"):
		out.Status = "completed"
	}
	return out, tools, steps
}

func hasObservations(raw json.RawMessage, params map[string]any) bool {
	var data struct {
		Query   string
		Samples []struct{ Value *float64 }
		Series  []struct{ Values []struct{ Value *float64 } }
		Streams []struct{ Entries []struct{ Line string } }
	}
	if json.Unmarshal(raw, &data) != nil || data.Query == "" || data.Query != params["query"] {
		return false
	}
	for _, sample := range data.Samples {
		if sample.Value != nil {
			return true
		}
	}
	for _, series := range data.Series {
		for _, sample := range series.Values {
			if sample.Value != nil {
				return true
			}
		}
	}
	for _, stream := range data.Streams {
		for _, entry := range stream.Entries {
			if strings.TrimSpace(entry.Line) != "" {
				return true
			}
		}
	}
	return false
}

// Only a successful command and a later check of the same workload can
// establish remediation. Arbitrary writes remain unverified.
type deploymentChanges struct {
	blocked         map[plannedChange]bool
	pending         map[string]time.Time
	scaled          map[string]scaleChange
	failed, unknown bool
}

type scaleChange struct {
	replicas int
	finished time.Time
}

// Parallel steps are recorded in completion order. A read already in flight
// when the write finished could have observed the previous state.
func observedAfter(start, finished time.Time) bool {
	return !finished.IsZero() && start.After(finished)
}

var restartCommand = regexp.MustCompile(`^kubectl rollout restart deployment/([\w.-]+) -n ([\w.-]+)$`)
var scaleCommand = regexp.MustCompile(`^kubectl scale deployment ([\w.-]+) --replicas ([0-9]+) -n ([\w.-]+)$`)
var rolloutCheck = regexp.MustCompile(`^kubectl rollout status deployment/([\w.-]+)(?: --timeout=\S+)? (?:-n|--namespace) ([\w.-]+)(?: --timeout=\S+)?$`)

// Only a later accepted write for the same target and desired state
// can supersede a restart or scale blocked by a failed dependency.
type plannedChange struct{ capability, namespace, name, replicas string }

func plannedDeployment(capability string, params map[string]any) plannedChange {
	ns, _ := params["namespace"].(string)
	name, _ := params["deployment_name"].(string)
	change := plannedChange{capability: capability, namespace: ns, name: name}
	if capability == "scale_deployment" {
		change.replicas = fmt.Sprint(params["replicas"])
	}
	return change
}

func (c *deploymentChanges) blockedChange(capability string, params map[string]any) {
	switch capability {
	case "rollout_restart", "scale_deployment":
		if c.blocked == nil {
			c.blocked = make(map[plannedChange]bool)
		}
		c.blocked[plannedDeployment(capability, params)] = true
	case "kubectl_command":
		if !kubectlRead("", params) {
			c.unknown = true
		}
	}
}

// Failures can lack command output. Use resolved arguments only to identify
// reads, never as proof that a command ran or a deployment changed.
func kubectlRead(command string, params map[string]any) bool {
	args := strings.TrimPrefix(command, "kubectl ")
	if args == "" {
		args, _ = params["args"].(string)
		switch argv := params["argv"].(type) {
		case []string:
			args = strings.Join(argv, " ")
		case []any:
			var words []string
			for _, v := range argv {
				word, ok := v.(string)
				if !ok {
					return false
				}
				words = append(words, word)
			}
			args = strings.Join(words, " ")
		}
	}
	fields := strings.Fields(args)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "get", "describe", "logs", "top":
		return true
	case "rollout":
		return len(fields) > 1 && fields[1] == "status"
	}
	return false
}

func (c *deploymentChanges) observe(step orchestration.StepResult, raw json.RawMessage, params map[string]any) bool {
	capability := step.Capability
	var cmd struct {
		Command, Stdout, Stderr string
		Exit                    *int `json:"exit_code"`
	}
	ok := json.Unmarshal(raw, &cmd) == nil && cmd.Exit != nil && *cmd.Exit == 0 && strings.TrimSpace(cmd.Stderr) == "" && strings.TrimSpace(cmd.Stdout) != ""
	switch capability {
	case "get_cluster_status", "get_pods", "get_pod_logs", "describe_resource":
		return ok
	case "kubectl_command":
		if kubectlRead(cmd.Command, params) {
			if !ok || cmd.Command == "" {
				return false
			}
			if strings.HasPrefix(cmd.Command, "kubectl rollout status ") {
				if match := rolloutCheck.FindStringSubmatch(cmd.Command); match != nil {
					stdout := strings.TrimSpace(cmd.Stdout)
					last := stdout[strings.LastIndexByte(stdout, '\n')+1:]
					if last == fmt.Sprintf("deployment %q successfully rolled out", match[1]) {
						key := match[2] + "/" + match[1]
						if observedAfter(step.StartTime, c.pending[key]) {
							delete(c.pending, key)
						}
					}
				}
				return false
			}
			if strings.HasPrefix(cmd.Command, "kubectl get ") {
				c.checkScale(cmd.Stdout, step.StartTime)
			}
			return true
		}
	case "scale_deployment":
		if match := scaleCommand.FindStringSubmatch(cmd.Command); ok && match != nil && match[1] == params["deployment_name"] && fmt.Sprint(params["replicas"]) == match[2] && matchesNamespace(params, match[3]) {
			replicas, err := strconv.Atoi(match[2])
			if err == nil {
				if c.scaled == nil {
					c.scaled = map[string]scaleChange{}
				}
				delete(c.blocked, plannedDeployment(capability, params))
				c.scaled[match[3]+"/"+match[1]] = scaleChange{replicas: replicas, finished: step.EndTime}
				return false
			}
		}
	case "rollout_restart":
		if match := restartCommand.FindStringSubmatch(cmd.Command); ok && match != nil && match[1] == params["deployment_name"] && matchesNamespace(params, match[2]) {
			if c.pending == nil {
				c.pending = map[string]time.Time{}
			}
			delete(c.blocked, plannedDeployment(capability, params))
			c.pending[match[2]+"/"+match[1]] = step.EndTime
			return false
		}
	}
	if !ok {
		c.failed = true
	} else {
		c.unknown = true
	}
	return false
}

func (c deploymentChanges) status() string {
	switch {
	case c.failed:
		return "failed"
	case len(c.blocked) > 0:
		return "blocked"
	case c.unknown || len(c.pending) > 0 || len(c.scaled) > 0:
		return "unverified"
	case c.pending != nil || c.scaled != nil:
		return "verified"
	default:
		return "no_change_recorded"
	}
}

func matchesNamespace(params map[string]any, ns string) bool {
	requested, _ := params["namespace"].(string)
	return requested == "" || requested == ns
}

// Use the observed Deployment generation and replica counts, not the scale
// acknowledgement. Kubernetes omits zero counts when scaling down to zero.
func (c *deploymentChanges) checkScale(stdout string, started time.Time) {
	if len(c.scaled) == 0 {
		return
	}
	var deployment struct {
		Kind     string
		Metadata struct {
			Name, Namespace string
			Generation      int64
		}
		Spec   struct{ Replicas *int }
		Status struct {
			ObservedGeneration                                          int64
			Replicas, ReadyReplicas, UpdatedReplicas, AvailableReplicas int
		}
	}
	if json.Unmarshal([]byte(stdout), &deployment) != nil || deployment.Kind != "Deployment" || deployment.Spec.Replicas == nil {
		return
	}
	key := deployment.Metadata.Namespace + "/" + deployment.Metadata.Name
	change, found := c.scaled[key]
	if !found || !observedAfter(started, change.finished) {
		return
	}
	desired := change.replicas
	status := deployment.Status
	if deployment.Metadata.Generation > 0 && status.ObservedGeneration == deployment.Metadata.Generation && *deployment.Spec.Replicas == desired && status.Replicas == desired && status.ReadyReplicas == desired && status.UpdatedReplicas == desired && status.AvailableReplicas == desired {
		delete(c.scaled, key)
	}
}
