package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/orchestration"
)

// Coverage counts logical steps. A nonzero exit is a subset of successful
// transports. It cannot serve as evidence that the command succeeded.
type investigationCoverage struct {
	Summary           string   `json:"summary"`
	Total             int      `json:"total_steps"`
	Successful        int      `json:"successful_steps"`
	Failed            int      `json:"failed_steps"`
	DependencySkipped int      `json:"dependency_skipped_steps"`
	SatisfiedSkipped  int      `json:"satisfied_skipped_steps"`
	Nonzero           int      `json:"nonzero_command_exits"`
	Gaps              []string `json:"gaps,omitempty"`
	WindowStart       string   `json:"window_start,omitempty"`
	WindowEnd         string   `json:"window_end,omitempty"`
}

func (c investigationCoverage) incomplete() bool { return len(c.Gaps) > 0 }

// Jaeger accepts 64-bit and 128-bit trace IDs. Reject collections and
// the trace of this investigation, even on a corrected dispatch.
func validTraceTarget(value any, current string) bool {
	id, ok := value.(string)
	if !ok || (len(id) != 16 && len(id) != 32) || strings.Trim(id, "0") == "" || strings.EqualFold(id, current) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func assessReads(ex *orchestration.ExecutionResult, currentTrace string) (investigationCoverage, error) {
	var c investigationCoverage
	if ex == nil {
		return c, errors.New("missing investigation execution")
	}
	c.Total = len(ex.Steps)
	var unresolved []orchestration.StepResult
	observed := 0
	multipleWindows := false
	for _, s := range ex.Steps {
		if !permittedRead(s.AgentName, s.Capability) {
			return c, errors.New("unexpected operation in investigation")
		}
		switch {
		case s.Skipped && s.Success:
			c.SatisfiedSkipped++
			continue
		case s.Skipped:
			c.DependencySkipped++
		case !s.Success:
			c.Failed++
		default:
			c.Successful++
		}
		if !s.Success {
			unresolved = append(unresolved, s)
			continue
		}
		if s.AgentName == "system-utilities-tool" {
			continue
		}
		data, err := orchestration.SuccessfulToolData(s)
		params := readParams(s)
		useful, nonzero := readObservation(s.Capability, data, params, currentTrace)
		if nonzero {
			c.Nonzero++
		}
		if err != nil || !useful {
			unresolved = append(unresolved, s)
			continue
		}
		observed++
		// Only a later read of the same resource with identical resolved
		// parameters can cover a gap. Keep the original failure in the counts.
		unresolved = slices.DeleteFunc(unresolved, func(prior orchestration.StepResult) bool {
			return !prior.Skipped && prior.AgentName == s.AgentName && prior.Capability == s.Capability && reflect.DeepEqual(readParams(prior), readParams(s))
		})
		if s.Capability == "query_range" || s.Capability == "query_logs_range" {
			start, _ := params["start"].(string)
			end, _ := params["end"].(string)
			if s.Capability == "query_range" {
				// Prometheus returns the absolute bounds it used for relative inputs.
				var bounds struct{ Start, End string }
				if json.Unmarshal(data, &bounds) == nil && (bounds.Start != "" || bounds.End != "") {
					start, end = bounds.Start, bounds.End
				}
			}
			from, e1 := rangeInstant(start, s.Capability)
			to, e2 := rangeInstant(end, s.Capability)
			if e1 != nil || e2 != nil || !from.Before(to) {
				multipleWindows = true
				continue
			}
			start, end = from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano)
			if c.WindowStart != "" && (start != c.WindowStart || end != c.WindowEnd) {
				multipleWindows = true
			}
			c.WindowStart, c.WindowEnd = start, end
		}
	}
	if observed == 0 {
		return c, errors.New("investigation returned no usable observations")
	}
	for _, s := range unresolved {
		if !slices.Contains(c.Gaps, s.Capability) {
			c.Gaps = append(c.Gaps, s.Capability)
		}
	}
	if multipleWindows {
		c.WindowStart, c.WindowEnd = "", ""
		c.Gaps = append(c.Gaps, "no single verified time window")
	}
	if forced, _ := ex.Metadata[orchestration.MetadataKeyForcedTerminal].(bool); forced {
		c.Gaps = append(c.Gaps, "execution limit reached")
	}
	if !ex.Success && c.Failed+c.DependencySkipped == 0 {
		return c, errors.New("investigation did not finish successfully")
	}
	c.Summary = "1 read returned evidence."
	if observed > 1 {
		c.Summary = fmt.Sprintf("%d reads returned evidence.", observed)
	}
	if c.WindowStart != "" {
		c.Summary += " Range queries: " + c.WindowStart + " to " + c.WindowEnd + "."
	}
	if c.incomplete() {
		c.Summary += " Incomplete checks: " + strings.Join(c.Gaps, ", ") + "."
	}
	return c, nil
}

func readParams(s orchestration.StepResult) map[string]any {
	if n := len(s.Dispatches); n > 0 {
		return s.Dispatches[n-1].Parameters
	}
	return s.Parameters
}

// Decode only fields used to establish a positive observation. For example,
// empty log streams do not establish that a service had no incidents.
func readObservation(capability string, data json.RawMessage, params map[string]any, currentTrace string) (useful, nonzero bool) {
	var d struct {
		Query   string
		TraceID string `json:"trace_id"`
		Exit    *int   `json:"exit_code"`
		Output  string `json:"stdout"`
		Streams []struct{ Entries []struct{ Line string } }
		Spans   []struct {
			ID string `json:"span_id"`
		}
		Traces []struct {
			ID string `json:"trace_id"`
		}
		Series    []struct{ Values []struct{ Value *float64 } }
		Samples   []struct{ Value *float64 }
		Targets   []struct{ Health string } `json:"active_targets"`
		Warnings  []string
		Truncated bool
	}
	if json.Unmarshal(data, &d) != nil || d.Truncated || len(d.Warnings) > 0 {
		return false, false
	}
	switch capability {
	case "query_metrics", "query_range", "query_logs", "query_logs_range":
		query, _ := params["query"].(string)
		if strings.TrimSpace(query) == "" || strings.TrimSpace(query) != strings.TrimSpace(d.Query) {
			return false, false
		}
	}
	switch capability {
	case "get_pods", "describe_resource", "get_pod_logs":
		if d.Exit == nil {
			return false, false
		}
		return *d.Exit == 0 && strings.TrimSpace(d.Output) != "", *d.Exit != 0
	case "query_logs_range", "query_logs":
		for _, stream := range d.Streams {
			for _, entry := range stream.Entries {
				if strings.TrimSpace(entry.Line) != "" {
					return true, false
				}
			}
		}
	case "get_trace":
		id, _ := params["trace_id"].(string)
		return validTraceTarget(id, currentTrace) && strings.EqualFold(d.TraceID, id) && len(d.Spans) > 0 && d.Spans[0].ID != "", false
	case "find_traces":
		for _, candidate := range d.Traces {
			if validTraceTarget(candidate.ID, currentTrace) {
				return true, false
			}
		}
	case "query_range":
		for _, series := range d.Series {
			if len(series.Values) > 0 && series.Values[0].Value != nil {
				return true, false
			}
		}
	case "query_metrics":
		return len(d.Samples) > 0 && d.Samples[0].Value != nil, false
	case "get_targets":
		return len(d.Targets) > 0 && d.Targets[0].Health != "", false
	}
	return false, false
}

// Prometheus permits fractional Unix seconds. Keep decimal precision when
// comparing the same instant with an RFC3339 timestamp. Loki uses different
// epoch units, so do not infer seconds for log queries.
func rangeInstant(value, capability string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err == nil || capability != "query_range" {
		return parsed, err
	}
	whole, fraction, decimal := strings.Cut(value, ".")
	seconds, parseErr := strconv.ParseInt(whole, 10, 64)
	if parseErr != nil || seconds < -62135596800 || seconds > 253402300799 {
		return time.Time{}, err
	}
	var nanos int64
	if decimal {
		if len(fraction) == 0 || len(fraction) > 9 || strings.Trim(fraction, "0123456789") != "" {
			return time.Time{}, err
		}
		nanos, parseErr = strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
		if parseErr != nil {
			return time.Time{}, err
		}
		if strings.HasPrefix(whole, "-") {
			nanos = -nanos
		}
	}
	return time.Unix(seconds, nanos).UTC(), nil
}
