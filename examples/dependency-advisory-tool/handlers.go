package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

// operationError is a failure with its tool HTTP status already decided.
type operationError struct {
	Status  int
	Problem core.ToolError
	cause   error
	// decode marks a request body that could not be decoded, which the
	// handler checklist logs at error level.
	decode bool
}

func (e *operationError) Error() string { return e.Problem.Message }
func (e *operationError) Unwrap() error { return e.cause }

// localError describes a failure decided by this tool. Local errors refuse
// same-step retry: the request must change before it can succeed.
func localError(status int, code, message string) *operationError {
	category := core.CategoryInputError
	switch {
	case status == http.StatusNotFound:
		category = core.CategoryNotFound
	case status >= 500:
		category = core.CategoryServiceError
	}
	return &operationError{Status: status, Problem: core.ToolError{Code: code, Message: message, Category: category, Retryable: false}}
}

func (e *operationError) withDetails(details map[string]string) *operationError {
	e.Problem.Details = details
	return e
}

// classifyOperationError maps any operation failure to its response. Upstream
// failures start from core.ClassifyUpstreamError and are then narrowed to this
// tool's codes. Every capability is read-only, so transient upstream failures
// permit an unchanged retry.
func classifyOperationError(err error) *operationError {
	var local *operationError
	if errors.As(err, &local) {
		return local
	}
	var throttle *mavenThrottle
	if errors.As(err, &throttle) {
		return &operationError{Status: http.StatusTooManyRequests, cause: err, Problem: core.ToolError{
			Code: "MAVEN_METADATA_RATE_LIMITED", Message: throttle.Error(), Category: core.CategoryRateLimit, Retryable: true,
			Details: map[string]string{
				"retry_after": throttle.remainingSeconds(time.Now()), "retry_after_source": throttle.source,
			},
		}}
	}
	var upstream *upstreamError
	if errors.As(err, &upstream) {
		info := core.ClassifyUpstreamError(err)
		result := &operationError{Status: info.HTTPStatus, cause: err, Problem: core.ToolError{
			Code: info.Code, Category: info.Category, Retryable: info.Retryable,
			Message: core.RedactSensitiveText(err.Error()),
		}}
		switch {
		case upstream.Status == http.StatusTooManyRequests:
			result.Status, result.Problem.Code = http.StatusTooManyRequests, "ADVISORY_SOURCE_RATE_LIMITED"
			result.Problem.Category, result.Problem.Retryable = core.CategoryRateLimit, true
		case upstream.Status == 0 || upstream.Status == http.StatusRequestTimeout || upstream.Status >= 500:
			result.Status, result.Problem.Code = http.StatusServiceUnavailable, "ADVISORY_SOURCE_UNAVAILABLE"
			result.Problem.Category, result.Problem.Retryable = core.CategoryServiceError, true
		case upstream.Status == http.StatusOK:
			result.Status, result.Problem.Code = http.StatusBadGateway, "ADVISORY_SOURCE_INVALID_RESPONSE"
			result.Problem.Category, result.Problem.Retryable = core.CategoryServiceError, false
		default:
			// The request passed local validation, so a remaining upstream 3xx/4xx
			// is a contract mismatch between this tool and the source, not caller input.
			result.Status, result.Problem.Code = http.StatusBadGateway, "ADVISORY_SOURCE_REJECTED"
			result.Problem.Category, result.Problem.Retryable = core.CategoryServiceError, false
		}
		return result
	}
	switch {
	case errors.Is(err, errUpstreamBudget):
		return localError(http.StatusUnprocessableEntity, "UPSTREAM_REQUEST_BUDGET",
			"The tool's upstream-call allowance for one invocation was exhausted. Reduce the number of components or ask the operator to raise ADVISORY_TOOL_MAX_UPSTREAM_REQUESTS.")
	case errors.Is(err, context.DeadlineExceeded):
		return localError(http.StatusGatewayTimeout, "OPERATION_DEADLINE", "The advisory check exceeded its invocation deadline")
	case errors.Is(err, context.Canceled):
		problem := localError(http.StatusRequestTimeout, "OPERATION_CANCELLED", "The advisory check was cancelled before completion")
		problem.Problem.Category = core.CategoryServiceError
		return problem
	}
	return localError(http.StatusInternalServerError, "INTERNAL_ERROR", "The advisory check failed unexpectedly: "+core.RedactSensitiveText(bounded(err.Error())))
}

// serveCapability is the single handler path for every capability: request
// identity, span enrichment, strict decoding, the operation, error mapping,
// metrics and the completion log.
func serveCapability[T any](tool *advisoryTool, name string, operation func(context.Context, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), tool.config.Limits.OperationTimeout)
		defer cancel()
		ctx = invocationContext(ctx)

		requestID := telemetry.GetBaggage(ctx)["request_id"]
		if requestID == "" {
			requestID = r.Header.Get("X-TruvaG3-Request-ID")
		}
		if trace := telemetry.GetTraceContext(ctx); trace.TraceID != "" {
			w.Header().Set("X-Trace-ID", trace.TraceID)
			w.Header().Set("X-Span-ID", trace.SpanID)
		}
		telemetry.SetSpanAttributes(ctx,
			attribute.String("truvag3.tool.name", serviceName),
			attribute.String("truvag3.capability", name),
		)
		telemetry.AddSpanEvent(ctx, "request_received",
			attribute.String("request_id", requestID),
			attribute.String("operation", name),
		)
		invocation := budgetFrom(ctx)
		invocation.operation, invocation.requestID = name, requestID
		tool.logInfo(ctx, "Processing advisory capability", map[string]any{
			"operation": name, "request_id": requestID, "method": r.Method, "path": r.URL.Path,
		})

		status := "error"
		defer func() {
			duration := time.Since(start)
			fields := map[string]any{
				"operation": name, "request_id": requestID, "status": status, "duration_ms": duration.Milliseconds(),
				"api_latency": time.Duration(invocation.elapsed.Load()).String(), "upstream_requests": invocation.calls.Load(),
			}
			// What the operation found: ecosystem, counts and completeness.
			invocation.outcomeInto(fields)
			tool.logInfo(ctx, "Advisory capability completed", fields)
			telemetry.RecordToolCall(serviceName, name, float64(duration.Milliseconds()), status)
			telemetry.AddSpanEvent(ctx, "request_completed",
				attribute.String("request_id", requestID),
				attribute.String("operation", name),
				attribute.String("status", status),
			)
		}()

		if r.Method != http.MethodPost {
			tool.fail(ctx, w, name, requestID, localError(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "capabilities require POST"))
			return
		}
		var request T
		if err := decodeStrict(r.Body, tool.config.Limits.RequestBytes, &request); err != nil {
			problem := localError(http.StatusBadRequest, "INVALID_REQUEST", err.Error())
			problem.decode = true
			tool.fail(ctx, w, name, requestID, problem)
			return
		}
		telemetry.AddSpanEvent(ctx, "calling_advisory_source",
			attribute.String("request_id", requestID),
			attribute.String("operation", name),
		)
		result, err := operation(ctx, request)
		if err != nil {
			tool.fail(ctx, w, name, requestID, classifyOperationError(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(core.ToolResponse{Success: true, Data: result}); err != nil {
			telemetry.RecordSpanError(ctx, errors.New("advisory response write failed"))
			telemetry.Counter("advisory.errors.total", "capability", name, "code", "RESPONSE_WRITE_FAILED")
			tool.logWarn(ctx, "Response encoding failed", map[string]any{
				"operation": name, "request_id": requestID, "status": "failure",
				"error_type": "response_write_failed", "error": "could not write advisory response",
			})
			return
		}
		status = "success"
	}
}

// fail records a failure on the span, in metrics and in the log, then writes
// the error envelope with its HTTP status set first.
func (t *advisoryTool) fail(ctx context.Context, w http.ResponseWriter, name, requestID string, problem *operationError) {
	// Response messages can contain caller values (for example a package name).
	// Keep them in the response and use only the bounded code in observations.
	code := problem.Problem.Code
	telemetry.RecordSpanError(ctx, errors.New(code))
	telemetry.Counter("advisory.errors.total", "capability", name, "code", code)
	fields := map[string]any{
		"operation": name, "request_id": requestID, "error_type": code,
		"error": code, "status": "failure", "status_code": problem.Status,
	}
	// An undecodable body and a failure on this side or upstream need
	// attention; a request the caller must change is a recoverable rejection.
	if problem.decode || problem.Status >= http.StatusInternalServerError {
		t.logError(ctx, "Advisory capability failed", fields)
	} else {
		t.logWarn(ctx, "Advisory capability rejected", fields)
	}
	t.writeFailure(ctx, w, requestID, problem)
}

func (t *advisoryTool) writeFailure(ctx context.Context, w http.ResponseWriter, requestID string, problem *operationError) {
	w.Header().Set("Content-Type", "application/json")
	if delay := problem.Problem.Details["retry_after"]; problem.Status == http.StatusTooManyRequests && delay != "" {
		w.Header().Set("Retry-After", delay)
	}
	// The orchestrator judges step success by HTTP status alone.
	w.WriteHeader(problem.Status)
	if err := json.NewEncoder(w).Encode(core.ToolResponse{Success: false, Error: &problem.Problem}); err != nil {
		t.logWarn(ctx, "Error response encoding failed", map[string]any{
			"operation": "write_error", "request_id": requestID, "status": "failure",
			"error_type": "response_write_failed", "error": "could not write advisory error response",
		})
	}
}

// The logging helpers check for a missing logger, as the logging guide
// requires, so a tool built without one still serves requests.
func (t *advisoryTool) logInfo(ctx context.Context, message string, fields map[string]any) {
	if t.Logger != nil {
		t.Logger.InfoWithContext(ctx, message, fields)
	}
}

func (t *advisoryTool) logWarn(ctx context.Context, message string, fields map[string]any) {
	if t.Logger != nil {
		t.Logger.WarnWithContext(ctx, message, fields)
	}
}

func (t *advisoryTool) logError(ctx context.Context, message string, fields map[string]any) {
	if t.Logger != nil {
		t.Logger.ErrorWithContext(ctx, message, fields)
	}
}

// received logs a request once its input has been validated and puts its
// business context on the span, so a trace can be found by ecosystem or file
// type. Fields carry counts and format names, never package names.
func (t *advisoryTool) received(ctx context.Context, fields map[string]any, attributes ...attribute.KeyValue) {
	invocation := budgetFrom(ctx)
	if invocation == nil {
		return
	}
	entry := map[string]any{"operation": invocation.operation, "request_id": invocation.requestID}
	for key, value := range fields {
		entry[key] = value
	}
	t.logInfo(ctx, "Received advisory request", entry)
	telemetry.SetSpanAttributes(ctx, attributes...)
}

// maxJSONNestingDepth bounds recursive validation. It is a wire-format
// invariant, not an application capacity setting.
const maxJSONNestingDepth = 32

// decodeStrict decodes exactly one JSON object into dst, rejecting oversize
// bodies, invalid UTF-8, duplicate keys, unknown fields and trailing data. A
// silently dropped or overridden field would hide a mis-bound plan.
func decodeStrict(reader io.Reader, max int, dst any) error {
	data, err := io.ReadAll(io.LimitReader(reader, int64(max)+1))
	if err != nil {
		return fmt.Errorf("read JSON request: %w", err)
	}
	if len(data) > max {
		return fmt.Errorf("JSON request exceeds the allowed %d bytes", max)
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("JSON request is not valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := checkDuplicateKeys(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("request must contain exactly one JSON value")
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	return nil
}

func checkDuplicateKeys(decoder *json.Decoder, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if depth >= maxJSONNestingDepth {
		return fmt.Errorf("JSON request is nested deeper than %d levels", maxJSONNestingDepth)
	}
	if delim == '{' {
		seen := map[string]bool{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return fmt.Errorf("invalid JSON request: %w", err)
			}
			key, _ := keyToken.(string)
			if seen[key] {
				return fmt.Errorf("JSON request repeats the field %s", strconv.Quote(bounded(key)))
			}
			seen[key] = true
			if err := checkDuplicateKeys(decoder, depth+1); err != nil {
				return err
			}
		}
	} else {
		for decoder.More() {
			if err := checkDuplicateKeys(decoder, depth+1); err != nil {
				return err
			}
		}
	}
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	return nil
}
