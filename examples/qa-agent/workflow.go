package main

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/truvaagents/truva-g3/orchestration"
)

type qaOutcome struct {
	Status    string `json:"status"`
	RunID     string `json:"run_id,omitempty"`
	Passed    int    `json:"passed"`
	Failed    int    `json:"failed"`
	Skipped   int    `json:"skipped"`
	RecordKey string `json:"record_key,omitempty"`
	Notified  bool   `json:"notified"`
}

var qaKey = regexp.MustCompile(`^QA-[1-9][0-9]*$`)

// Only the current execution can establish follow-up. A failed assertion
// counts as a test that ran. A skipped test or an HTTP failure does not.
func qaWorkflow(ex *orchestration.ExecutionResult) qaOutcome {
	out := qaOutcome{Status: "not_run"}
	if ex == nil {
		return out
	}
	var record qaRecord
	attempted := false
	// A later successful read of a different target cannot repair the gap.
	missing := make(map[string]bool)
	for _, step := range ex.Steps {
		if step.Skipped {
			continue
		}
		attempted = true
		params := dispatchedParams(step)
		target, _ := params["target_url"].(string)
		if step.AgentName == "playwright-tool" && step.Capability == "run_tests" {
			missing[target] = true
		}
		raw, err := orchestration.SuccessfulToolData(step)
		if err != nil {
			continue
		}
		switch step.AgentName + "/" + step.Capability {
		case "playwright-tool/run_tests":
			run, valid := executedRun(raw, target)
			if !valid {
				continue
			}
			s := run.Summary
			delete(missing, target)
			record = qaRecord{}
			out = qaOutcome{RunID: run.ID, Passed: s.Passed, Failed: s.Failed, Skipped: s.Skipped}
		case "jira-tool/create_issue":
			if issue := confirmedRecord(raw, params); issue.Key != "" {
				record = issue
				out.RecordKey, out.Notified = issue.Key, false
			}
		case "slack-tool/send_message", "slack-tool/send_rich_message":
			var msg struct{ Channel, Timestamp, Text string }
			if out.RecordKey == "" || json.Unmarshal(raw, &msg) != nil || msg.Timestamp == "" || msg.Channel == "" || params["channel"] != "#qa-tests" {
				continue
			}
			// Slack responds with a channel ID. The resolved request names the channel.
			if strings.HasPrefix(msg.Channel, "#") && msg.Channel != "#qa-tests" {
				continue
			}
			if record.matches(msg.Text, params["blocks"], step.Capability == "send_rich_message") {
				out.Notified = true
			}
		}
	}
	switch {
	case ex.ClarificationNeeded != nil:
		out.Status = "clarification"
	case len(missing) == 0 && out.RunID != "" && out.RecordKey != "" && out.Notified:
		out.Status = "completed"
	case out.RunID != "" || out.RecordKey != "":
		out.Status = "partial"
	case attempted:
		out.Status = "failed"
	}
	return out
}

type qaRun struct {
	ID      string `json:"run_id"`
	Target  string `json:"target_url"`
	Summary struct{ Total, Passed, Failed, Skipped int }
	Results []struct {
		Test, Status string
		Duration     int64 `json:"duration_ms"`
		Error        string
	}
}

// The same evidence must authorize follow-up and support the final outcome.
func executedRun(raw json.RawMessage, target string) (qaRun, bool) {
	var run qaRun
	if json.Unmarshal(raw, &run) != nil || run.ID == "" || target == "" || run.Target != target {
		return run, false
	}
	s := run.Summary
	if s.Passed < 0 || s.Failed < 0 || s.Skipped < 0 || s.Total <= s.Skipped || s.Passed+s.Failed+s.Skipped != s.Total {
		return run, false
	}
	// Older Playwright tools synthesized a failed case on reporter setup errors.
	if len(run.Results) == 1 && s.Total == 1 && s.Failed == 1 {
		only := run.Results[0]
		if only.Test == "Playwright setup" && only.Status == "failed" && only.Duration == 0 && only.Error != "" {
			return run, false
		}
	}
	return run, true
}

func dispatchedParams(step orchestration.StepResult) map[string]any {
	if n := len(step.Dispatches); n > 0 {
		return step.Dispatches[n-1].Parameters
	}
	return step.Parameters
}

type qaRecord struct {
	Key     string
	Project string `json:"project_key"`
	URL     string `json:"browse_url"`
}

func confirmedRecord(raw json.RawMessage, params map[string]any) qaRecord {
	var issue qaRecord
	if json.Unmarshal(raw, &issue) != nil || !qaKey.MatchString(issue.Key) || issue.Project != "QA" || params["project_key"] != "QA" {
		return qaRecord{}
	}
	return issue
}

var qaReference = regexp.MustCompile(`\bQA-[0-9]+\b`)

func (issue qaRecord) matches(text string, blocks any, rich bool) bool {
	if issue.Key == "" {
		return false
	}
	if rich {
		raw, err := json.Marshal(blocks)
		if err != nil {
			return false
		}
		text += " " + string(raw)
	}
	keys := qaReference.FindAllString(text, -1)
	for _, key := range keys {
		if key != issue.Key {
			return false
		}
	}
	return len(keys) > 0 && (issue.URL == "" || strings.Contains(text, issue.URL))
}
