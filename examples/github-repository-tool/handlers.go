package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

func serveCapability[T any](tool *repositoryTool, name string, operation func(context.Context, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), tool.config.Limits.OperationTimeout)
		defer cancel()
		ctx = invocationContext(ctx)
		requestID := telemetry.GetBaggage(ctx)["request_id"]
		if requestID == "" {
			requestID = r.Header.Get("X-TruvaG3-Request-ID")
		}
		trace := telemetry.GetTraceContext(ctx)
		if trace.TraceID != "" {
			w.Header().Set("X-Trace-ID", trace.TraceID)
			w.Header().Set("X-Span-ID", trace.SpanID)
		}
		telemetry.SetSpanAttributes(ctx, attribute.String("truvag3.tool.name", serviceName), attribute.String("truvag3.capability", name))
		// request_id is the first attribute of every span event (tracing guide §11, pattern 6).
		telemetry.AddSpanEvent(ctx, "request_received", attribute.String("request_id", requestID), attribute.String("operation", name),
			attribute.String("method", r.Method), attribute.String("path", r.URL.Path))
		status := "failure"
		// outcome holds the disposition of a successful call, when the
		// capability reports one; it goes into the completion log and metrics.
		var outcome map[string]any
		tool.logInfo(ctx, "Processing repository capability", map[string]any{"operation": name, "request_id": requestID, "method": r.Method, "path": r.URL.Path})
		defer func() {
			duration := time.Since(start)
			fields := map[string]any{"operation": name, "request_id": requestID, "status": status, "duration_ms": duration.Milliseconds()}
			if budget, _ := ctx.Value(invocationKey{}).(*invocationBudget); budget != nil {
				fields["api_latency"] = time.Duration(budget.elapsed.Load()).String()
				fields["github_requests"] = budget.calls.Load()
				fields["github_request_limit"] = tool.config.Limits.GitHubRequests
			}
			for key, value := range outcome {
				fields[key] = value
			}
			tool.logInfo(ctx, "Repository capability completed", fields)
			// The context-aware emission adds the calling agent from baggage, so
			// usage can be broken down by caller. Duration is already recorded
			// per capability by RecordToolCall.
			telemetry.EmitWithContext(ctx, "repository.requests.total", 1, "capability", name, "status", status)
			telemetry.RecordToolCall(serviceName, name, float64(duration.Milliseconds()), status)
			telemetry.AddSpanEvent(ctx, "request_completed", attribute.String("request_id", requestID), attribute.String("operation", name), attribute.String("status", status))
		}()
		if r.Method != http.MethodPost {
			problem := localError(405, "METHOD_NOT_ALLOWED", "capabilities require POST")
			tool.observeFailure(ctx, name, requestID, problem, false)
			tool.sendError(ctx, w, problem)
			return
		}
		var request T
		if err := decodeStrict(r.Body, tool.config.Limits.RequestBytes, &request); err != nil {
			problem := localError(400, "INVALID_REQUEST", err.Error())
			tool.observeFailure(ctx, name, requestID, problem, true)
			tool.sendError(ctx, w, problem)
			return
		}
		tool.logReceived(ctx, name, requestID, request)
		telemetry.AddSpanEvent(ctx, "calling_repository_boundary", attribute.String("request_id", requestID), attribute.String("operation", name))
		result, err := operation(ctx, request)
		if err != nil {
			problem := classifyOperationError(err, name == "create_draft_pull_request" || name == "create_pull_request_review" || name == "reply_to_pull_request_comment")
			tool.observeFailure(ctx, name, requestID, problem, false)
			var upstream *githubError
			if errors.As(err, &upstream) {
				tool.sendUpstreamError(ctx, w, problem)
			} else {
				tool.sendError(ctx, w, problem)
			}
			return
		}
		outcome = tool.recordOutcome(ctx, name, result)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(core.ToolResponse{Success: true, Data: result}); err != nil {
			tool.logWarn(ctx, "Response encoding failed", map[string]any{"operation": name, "request_id": requestID, "error_type": "response_error"})
			return
		}
		status = "success"
	}
}

// observeFailure records a failure on the span, in metrics and in the log. An
// undecodable body and a failure on this side or at GitHub log at error level;
// a request the caller must change is a recoverable rejection at warn.
func (t *repositoryTool) observeFailure(ctx context.Context, name, requestID string, problem *operationError, decode bool) {
	message := problem.Problem.Message
	if len(message) > t.config.Limits.BodyBytes {
		message = "Diagnostic exceeds the configured body limit; inspect the operation code"
	}
	telemetry.RecordSpanError(ctx, errors.New(problem.Problem.Code+": "+message))
	telemetry.EmitWithContext(ctx, "repository.errors.total", 1, "capability", name, "code", problem.Problem.Code)
	fields := map[string]any{"operation": name, "request_id": requestID, "error_type": problem.Problem.Code, "error": message, "status_code": problem.Status}
	if decode || problem.Status >= http.StatusInternalServerError {
		t.logError(ctx, "Repository capability failed", fields)
	} else {
		t.logWarn(ctx, "Repository capability rejected", fields)
	}
}

// recordOutcome reads the disposition a capability reports (draft PR
// publication, PR review, reconciliation) and records it as a metric and on
// the span. Read capabilities report none and record nothing. Dispositions
// are fixed words chosen by this tool, so the label stays bounded.
func (t *repositoryTool) recordOutcome(ctx context.Context, name string, result any) map[string]any {
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	var reported struct {
		Disposition string `json:"disposition"`
		Replayed    *bool  `json:"replayed"`
	}
	if json.Unmarshal(encoded, &reported) != nil || reported.Disposition == "" {
		return nil
	}
	disposition := reported.Disposition
	if len(disposition) > 64 {
		disposition = "other"
	}
	replayed := reported.Replayed != nil && *reported.Replayed
	telemetry.EmitWithContext(ctx, "repository.outcomes.total", 1, "capability", name, "disposition", disposition, "replayed", strconv.FormatBool(replayed))
	telemetry.SetSpanAttributes(ctx, attribute.String("repository.disposition", disposition), attribute.Bool("repository.replayed", replayed))
	return map[string]any{"disposition": disposition, "replayed": replayed}
}

// loggedRequestFields are the request fields that identify what was asked
// for. File content, review text, titles, bodies and approvals are never
// logged or put on spans.
var loggedRequestFields = []string{
	"profile_id", "profile_version", "source_commit_sha", "ref", "path", "path_prefix", "name_pattern",
	"poster_id", "comment_id", "comment_kind", "reply_key", "confirmed_comment_id", "pull_request_number", "start_line", "page", "page_size", "event", "dry_run", "publication_key", "review_key", "bundle_id",
}

// maxLoggedFieldBytes bounds one logged request value; paths and keys are short.
const maxLoggedFieldBytes = 256

// logReceived logs a request once it has been decoded and validated as JSON,
// and puts the same identifying fields on the span so a trace can be found by
// profile, commit or pull request.
func (t *repositoryTool) logReceived(ctx context.Context, name, requestID string, request any) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return
	}
	var all map[string]any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if decoder.Decode(&all) != nil {
		return
	}
	fields := map[string]any{"operation": name, "request_id": requestID}
	var attributes []attribute.KeyValue
	for _, key := range loggedRequestFields {
		switch value := all[key].(type) {
		case string:
			if value == "" {
				continue
			}
			if len(value) > maxLoggedFieldBytes {
				value = value[:maxLoggedFieldBytes]
			}
			fields[key] = value
			attributes = append(attributes, attribute.String("repository."+key, value))
		case float64:
			fields[key] = value
			attributes = append(attributes, attribute.Int64("repository."+key, int64(value)))
		case json.Number:
			if number, err := value.Int64(); err == nil {
				fields[key] = number
				attributes = append(attributes, attribute.Int64("repository."+key, number))
			}
		case bool:
			fields[key] = value
			attributes = append(attributes, attribute.Bool("repository."+key, value))
		}
	}
	if files, ok := all["files"].([]any); ok {
		fields["file_count"] = len(files)
		attributes = append(attributes, attribute.Int("repository.file_count", len(files)))
	}
	if comments, ok := all["comments"].([]any); ok {
		fields["comment_count"] = len(comments)
		attributes = append(attributes, attribute.Int("repository.comment_count", len(comments)))
	}
	t.logInfo(ctx, "Received repository request", fields)
	telemetry.SetSpanAttributes(ctx, attributes...)
}

// The logging helpers check for a missing logger, as the logging guide
// requires, so a tool built without one still serves requests.
func (t *repositoryTool) logInfo(ctx context.Context, message string, fields map[string]any) {
	if t.Logger != nil {
		t.Logger.InfoWithContext(ctx, message, fields)
	}
}

func (t *repositoryTool) logWarn(ctx context.Context, message string, fields map[string]any) {
	if t.Logger != nil {
		t.Logger.WarnWithContext(ctx, message, fields)
	}
}

func (t *repositoryTool) logError(ctx context.Context, message string, fields map[string]any) {
	if t.Logger != nil {
		t.Logger.ErrorWithContext(ctx, message, fields)
	}
}

func (t *repositoryTool) sendError(ctx context.Context, w http.ResponseWriter, problem *operationError) {
	t.writeFailure(ctx, w, problem)
}
func (t *repositoryTool) sendUpstreamError(ctx context.Context, w http.ResponseWriter, problem *operationError) {
	t.writeFailure(ctx, w, problem)
}
func (t *repositoryTool) writeFailure(ctx context.Context, w http.ResponseWriter, problem *operationError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(problem.Status)
	if err := json.NewEncoder(w).Encode(core.ToolResponse{Success: false, Data: problem.Data, Error: &problem.Problem}); err != nil {
		t.logWarn(ctx, "Error response encoding failed", map[string]any{"operation": "write_error", "error_type": "response_error", "error": err.Error()})
	}
}
