package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

var (
	errRepositoryNotAllowed = errors.New("repository is not configured for review")
	errReviewIntentConflict = errors.New("request_key belongs to different review intent")
)

// registerCapabilities exposes synchronous review operations to other agents.
// Webhooks and health remain internal; the manual task API uses the same admission path.
func (a *PRReviewAgent) registerCapabilities() {
	a.registerCommentCapabilities()
	for _, name := range []string{"review_pull_request", "review_and_comment_pull_request", "get_pull_request_review", "publish_pull_request_review"} {
		capName := name
		summary := &core.SchemaSummary{}
		desc := ""
		if name == "review_pull_request" || name == "review_and_comment_pull_request" {
			desc = "Reviews a GitHub PR synchronously using exact source and returns a completed draft without publishing. " +
				"Use for review-only requests; for a fresh review with publication, use review_and_comment_pull_request. " +
				"Required: owner, repo, pull_number. Optional: profile_id, head_sha, request_key. " +
				"Waits for completion or returns an explicit failure; no polling is required."
			if name == "review_and_comment_pull_request" {
				desc = "Reviews a GitHub PR and publishes the review in one synchronous invocation under repository policy, including an overall COMMENT acknowledgment when the review is complete and clean. " +
					"Use for a fresh review-and-post request; returns the completed analysis and final publication outcome. " +
					"Required: owner, repo, pull_number. Optional: profile_id, head_sha, request_key. " +
					"Use only when posting is requested."
			}
			summary.RequiredFields = []core.FieldHint{
				{Name: "owner", Type: "string", Description: "GitHub repository owner"},
				{Name: "repo", Type: "string", Description: "Repository name"},
				{Name: "pull_number", Type: "integer", Description: "Positive PR number"},
			}
			summary.OptionalFields = []core.FieldHint{
				{Name: "review_focus", Type: "string", Description: "Set to security to request the source security specialist explicitly"},
				{Name: "profile_id", Type: "string", Description: "Actual configured repository profile ID"},
				{Name: "head_sha", Type: "string", Description: "Expected exact head SHA"},
				{Name: "request_key", Type: "string", Description: "Stable caller request key for exact request replay"},
			}
		} else {
			summary.RequiredFields = []core.FieldHint{{Name: "task_id", Type: "string", Description: "Task ID returned by review capability"}}
			desc = "Returns retained PR review progress, content and publication receipt. Required: task_id."
			if name == "publish_pull_request_review" {
				desc = "Publishes or reconciles an already retained PR review by task ID without running a new review or regenerating comments. " +
					"Use for requested publication of an existing draft or reconciliation of an uncertain publication; for a fresh review-and-post request, use review_and_comment_pull_request. " +
					"Required: task_id. Use only when posting is requested."
			}
		}
		capType := core.CapabilityTool
		if name == "review_pull_request" || name == "review_and_comment_pull_request" {
			capType = core.CapabilityOrchestrator
		}
		output := synchronousOutputSummary("Completed review including findings, coverage, post_status and any confirmed receipt")
		if name == "get_pull_request_review" {
			output = asynchronousOutputSummary()
		}
		a.RegisterCapability(core.Capability{
			Name:          name,
			Description:   desc,
			Endpoint:      "/api/capabilities/" + name,
			Type:          capType,
			InputTypes:    []string{"json"},
			OutputTypes:   []string{"json"},
			InputSummary:  summary,
			OutputSummary: output,
			Internal:      a.Config.Mode == "api" || name == "get_pull_request_review",
			Handler:       func(w http.ResponseWriter, r *http.Request) { a.handleReviewCapability(w, r, capName) },
		})
	}

	a.RegisterCapability(core.Capability{
		Name:        "github_webhook",
		Description: "Internal endpoint for GitHub pull_request webhooks.",
		Endpoint:    "/webhook/github",
		Handler:     a.handleGitHubWebhook,
		Internal:    true,
	})

	a.RegisterCapability(core.Capability{Name: "ready", Description: "Internal readiness endpoint", Endpoint: "/ready", Handler: a.handleReady, Internal: true})
	a.RegisterCapability(core.Capability{
		Name:        "health",
		Description: "Internal health endpoint.",
		Endpoint:    "/health",
		Handler:     a.handleHealth,
		Internal:    true,
	})
}

func (a *PRReviewAgent) handleHealth(w http.ResponseWriter, r *http.Request) {
	status := map[string]interface{}{
		"status":           "healthy",
		"operation":        "health",
		"mode":             defaultString(a.Config.Mode, "embedded"),
		"redis_configured": a.RedisClient != nil,
		"ai":               a.AI != nil,
		"orchestrator":     a.GetOrchestrator() != nil,
		"workers":          a.Config.WorkerCount,
	}
	writeJSON(w, http.StatusOK, status)
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func defaultString(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// --- Cross-handler helpers ---------------------------------------------------
// These mirror the github-tool pattern (gold standard from the tracing+logging
// guide audit). Kept agent-local so the agent's helpers can evolve
// independently of the tool's.

// requestID returns the cross-component correlation ID. Resolution order:
//  1. W3C baggage member "request_id" (preferred — survives gRPC + HTTP hops).
//  2. X-TruvaG3-Request-ID header (legacy / direct callers).
//  3. OTel trace ID (last-ditch correlation; always available when traced).
func requestID(r *http.Request) string {
	if bag := telemetry.GetBaggage(r.Context()); bag != nil {
		if id := bag["request_id"]; id != "" {
			return id
		}
	}
	if id := r.Header.Get("X-TruvaG3-Request-ID"); id != "" {
		return id
	}
	return telemetry.GetTraceContext(r.Context()).TraceID
}

// markReceived emits the request_received span event AND sets baseline span
// attributes (truvag3.agent.name + truvag3.capability + request_id) so every
// agent span is searchable in Jaeger by agent/capability/request_id without
// per-handler boilerplate.
func markReceived(ctx context.Context, capability, reqID string) {
	telemetry.SetSpanAttributes(ctx,
		attribute.String("truvag3.agent.name", "github-pr-review-agent"),
		attribute.String("truvag3.capability", capability),
		attribute.String("request_id", reqID),
	)
	telemetry.AddSpanEvent(ctx, "request_received",
		attribute.String("request_id", reqID),
		attribute.String("truvag3.capability", capability),
	)
}

type reviewResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	writeErr    error
}

func (w *reviewResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *reviewResponseWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(body)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.writeErr = err
	}
	return n, err
}

func (a *PRReviewAgent) observeReviewRequest(w http.ResponseWriter, r *http.Request, operation string) (http.ResponseWriter, func()) {
	start := time.Now()
	reqID := requestID(r)
	markReceived(r.Context(), operation, reqID)
	response := &reviewResponseWriter{ResponseWriter: w, status: http.StatusOK}
	a.Logger.InfoWithContext(r.Context(), "Review request received", map[string]any{
		"operation": operation, "request_id": reqID,
	})
	return response, func() {
		status := "success"
		if response.status >= http.StatusBadRequest || response.writeErr != nil {
			status = "failure"
		}
		fields := map[string]any{
			"operation": operation, "request_id": reqID, "status": status,
			"http_status": response.status, "duration_ms": time.Since(start).Milliseconds(),
		}
		if response.writeErr != nil {
			fields["error_type"] = "response_write_failed"
			fields["error"] = "could not write review response"
			telemetry.RecordSpanError(r.Context(), errors.New("review response write failed"))
		} else if response.status >= http.StatusBadRequest {
			fields["error_type"] = "http_rejection"
			fields["error"] = http.StatusText(response.status)
		}
		telemetry.AddSpanEvent(r.Context(), "request_completed",
			attribute.String("request_id", reqID), attribute.String("status", status),
			attribute.Int("http.response.status_code", response.status))
		switch {
		case response.writeErr != nil || response.status >= http.StatusInternalServerError:
			a.Logger.ErrorWithContext(r.Context(), "Review request completed", fields)
		case response.status >= http.StatusBadRequest:
			a.Logger.WarnWithContext(r.Context(), "Review request completed", fields)
		default:
			a.Logger.InfoWithContext(r.Context(), "Review request completed", fields)
		}
	}
}

// recordWebhookError consolidates the three things that must happen on every
// webhook validation/decode failure: span error, structured log, HTTP response.
// (Worker-side handlers don't write HTTP responses — they just return error
// from the task handler — so they don't use this helper.)
func (a *PRReviewAgent) recordWebhookError(ctx context.Context, w http.ResponseWriter,
	operation, errType, message string, status int, reqID string, err error) {
	telemetry.RecordSpanError(ctx, err)
	a.Logger.WarnWithContext(ctx, operation+": "+errType, map[string]interface{}{
		"operation":  operation,
		"error_type": errType,
		"error":      err.Error(),
		"request_id": reqID,
	})
	http.Error(w, message, status)
}

type reviewCall struct {
	ReviewPRInput
	TaskID string `json:"task_id,omitempty"`
}

// Agent dispatch wraps arguments in data; direct HTTP clients send flat JSON.
func decodeRequest(r *http.Request, out any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 65537))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("request must contain one JSON object")
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	if data, ok := envelope["data"]; ok {
		if len(envelope) != 1 {
			return fmt.Errorf("agent data envelope contains unexpected fields")
		}
		raw = data
	}
	fields := json.NewDecoder(bytes.NewReader(raw))
	fields.DisallowUnknownFields()
	return fields.Decode(out)
}

func writeReviewError(ctx context.Context, w http.ResponseWriter, status int, err error) {
	message := truncateString(core.RedactSensitiveText(err.Error()), 2048)
	problem := &core.ToolError{Code: "REVIEW_REQUEST_FAILED", Message: message, Category: core.CategoryInputError}
	switch status {
	case http.StatusNotFound:
		problem.Code = "REVIEW_TASK_NOT_FOUND"
		problem.Category = core.CategoryNotFound
	case http.StatusForbidden:
		problem.Code = "REVIEW_NOT_ALLOWED"
		problem.Category = core.CategoryAuthError
	case http.StatusConflict:
		problem.Code = "REVIEW_CONFLICT"
	case http.StatusServiceUnavailable:
		problem.Code = "REVIEW_UNAVAILABLE"
	}
	if status >= http.StatusInternalServerError {
		problem.Category = core.CategoryServiceError
		problem.Retryable = status == http.StatusServiceUnavailable
	}
	telemetry.RecordSpanError(ctx, errors.New(problem.Code))
	writeJSON(w, status, core.ToolResponse{Success: false, Error: problem})
}

func writeAdmissionError(ctx context.Context, w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, errRepositoryNotAllowed):
		status = http.StatusForbidden
	case errors.Is(err, errReviewIntentConflict):
		status = http.StatusConflict
	}
	writeReviewError(ctx, w, status, err)
}

func writeTask(w http.ResponseWriter, task *core.Task) {
	status := http.StatusOK
	if !task.Status.IsTerminal() {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{
		"success": true,
		"data":    map[string]any{"task_id": task.ID, "status": task.Status, "progress": task.Progress, "result": task.Result, "error": task.Error},
	})
}

func (a *PRReviewAgent) enqueueReview(ctx context.Context, input ReviewPRInput, reqID string) (*core.Task, error) {
	task, _, err := a.admitReview(ctx, input, reqID, true)
	return task, err
}

func (a *PRReviewAgent) admitReview(ctx context.Context, input ReviewPRInput, reqID string, asynchronous bool) (*core.Task, bool, error) {
	if !a.Config.AllowedRepos.Contains(input.Owner + "/" + input.Repo) {
		return nil, false, errRepositoryNotAllowed
	}
	raw, _ := json.Marshal(input)
	id := uuid.NewString()
	if input.RequestKey != "" {
		sum := sha256.Sum256([]byte("pr-review:" + input.RequestKey))
		id = "pr-review-" + hex.EncodeToString(sum[:])
	}
	var values map[string]any
	_ = json.Unmarshal(raw, &values)
	values["request_id"] = reqID
	if !asynchronous {
		values["delivery_mode"] = "synchronous"
	}
	captureTaskParent(ctx, values)
	task := core.NewTaskWithTimeout(id, "review_pr", values, a.Config.TaskTimeout)
	tc := telemetry.GetTraceContext(ctx)
	task.SetTraceContext(tc.TraceID, tc.SpanID)
	if err := a.TaskStore.Create(ctx, task); err != nil {
		if !errors.Is(err, core.ErrTaskAlreadyExists) {
			return nil, false, fmt.Errorf("create review task: %w", err)
		}
		prior, err := a.TaskStore.Get(ctx, id)
		if err != nil {
			return nil, false, fmt.Errorf("read existing review task: %w", err)
		}
		parsed, err := ParseReviewPRInput(prior.Input)
		if err != nil {
			return nil, false, fmt.Errorf("decode existing review task: %w", err)
		}
		old, _ := json.Marshal(parsed)
		if prior.Type != "review_pr" || string(old) != string(raw) {
			return nil, false, errReviewIntentConflict
		}
		return prior, false, nil
	}
	if asynchronous {
		if err := a.TaskQueue.Enqueue(ctx, task); err != nil {
			_ = a.TaskStore.Delete(context.WithoutCancel(ctx), id)
			return nil, false, fmt.Errorf("enqueue review task: %w", err)
		}
	}
	return task, true, nil
}

func (a *PRReviewAgent) handleReviewCapability(w http.ResponseWriter, r *http.Request, name string) {
	r = r.WithContext(core.ExtractRequestContext(r.Context(), r))
	w, complete := a.observeReviewRequest(w, r, name)
	defer complete()
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if r.Method != http.MethodPost {
		writeReviewError(r.Context(), w, 405, fmt.Errorf("POST required"))
		return
	}
	if a.Config.Mode == "api" && name != "get_pull_request_review" {
		writeReviewError(r.Context(), w, http.StatusServiceUnavailable, fmt.Errorf("synchronous capabilities are served by review workers, not the asynchronous API"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.Config.TaskTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	var req reviewCall
	if err := decodeRequest(r, &req); err != nil {
		writeReviewError(r.Context(), w, 400, err)
		return
	}
	if name == "get_pull_request_review" || name == "publish_pull_request_review" {
		if req.TaskID == "" {
			writeReviewError(r.Context(), w, 400, fmt.Errorf("task_id required"))
			return
		}
		task, err := a.TaskStore.Get(r.Context(), req.TaskID)
		if err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, core.ErrTaskNotFound) {
				status = http.StatusNotFound
			}
			writeReviewError(r.Context(), w, status, err)
			return
		}
		if task.Type != "review_pr" {
			writeReviewError(r.Context(), w, 400, fmt.Errorf("not a PR review task"))
			return
		}
		if name == "publish_pull_request_review" {
			if task.Status != core.TaskStatusCompleted {
				writeReviewError(r.Context(), w, 409, fmt.Errorf("review has not completed"))
				return
			}
			raw, _ := json.Marshal(task.Result)
			var result ReviewTaskResult
			if err := json.Unmarshal(raw, &result); err != nil {
				writeReviewError(r.Context(), w, 500, err)
				return
			}
			if a.Config.DryRun || a.Config.PostingDisabled || !a.Config.AllowedRepos.Contains(result.Owner+"/"+result.Repo) ||
				(result.Decision == "REQUEST_CHANGES" && !a.Config.AllowRequestChanges) {
				writeReviewError(r.Context(), w, 403, fmt.Errorf("posting disabled by policy"))
				return
			}
			if result.Payload.ProfileID == "" || result.Payload.CommitID != result.HeadSHA {
				writeReviewError(r.Context(), w, 409, fmt.Errorf("retained payload missing or inconsistent"))
				return
			}
			a.publishResult(r.Context(), &result, false)
			task.Result = result
			if err := a.saveCompletedPublication(r.Context(), task); err != nil {
				writeReviewError(r.Context(), w, 503, err)
				return
			}
		}
		if name == "get_pull_request_review" {
			writeTask(w, task)
		} else {
			writeSynchronousTask(r.Context(), w, task, nil)
		}
		return
	}
	req.PostReview = name == "review_and_comment_pull_request"
	raw, _ := json.Marshal(req.ReviewPRInput)
	var values map[string]any
	_ = json.Unmarshal(raw, &values)
	input, err := ParseReviewPRInput(values)
	if err != nil {
		writeReviewError(r.Context(), w, 400, err)
		return
	}
	if input.RequestKey == "" && requestID(r) != "" {
		intent, _ := json.Marshal(struct {
			RequestID  string
			Capability string
			Input      ReviewPRInput
		}{requestID(r), name, input})
		sum := sha256.Sum256(intent)
		input.RequestKey = hex.EncodeToString(sum[:])
	}
	task, created, err := a.admitReview(r.Context(), input, requestID(r), false)
	if err != nil {
		writeAdmissionError(r.Context(), w, err)
		return
	}
	task, err = a.runSynchronousTask(r.Context(), task, created, a.HandlePullRequestReview)
	writeSynchronousTask(r.Context(), w, task, err)
}

func (a *PRReviewAgent) handleManualSubmit(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(core.ExtractRequestContext(r.Context(), r))
	w, complete := a.observeReviewRequest(w, r, "submit_review_task")
	defer complete()
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if r.Method != http.MethodPost {
		writeReviewError(r.Context(), w, 405, fmt.Errorf("POST required"))
		return
	}
	var req struct {
		Type    string         `json:"type"`
		Input   map[string]any `json:"input"`
		Timeout string         `json:"timeout,omitempty"`
	}
	if err := decodeRequest(r, &req); err != nil {
		writeReviewError(r.Context(), w, 400, err)
		return
	}
	if req.Type != "review_pr" || req.Timeout != "" {
		writeReviewError(r.Context(), w, 400, fmt.Errorf("type must be review_pr; timeout is configured on the service"))
		return
	}
	input, err := ParseReviewPRInput(req.Input)
	if err != nil {
		writeReviewError(r.Context(), w, 400, err)
		return
	}
	task, err := a.enqueueReview(r.Context(), input, requestID(r))
	if err != nil {
		writeAdmissionError(r.Context(), w, err)
		return
	}
	writeTask(w, task)
}

func (a *PRReviewAgent) handleReady(w http.ResponseWriter, r *http.Request) {
	if a.GetDiscovery() == nil || (a.Config.Mode != "api" && (a.AI == nil || a.GetOrchestrator() == nil)) {
		writeJSON(w, 503, map[string]string{"status": "not_ready"})
		return
	}
	if a.RedisClient == nil || !a.readinessInFlight.TryLock() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.Config.ReadinessTimeout)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		err := a.RedisClient.Ping(ctx).Err()
		a.readinessInFlight.Unlock()
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil && ctx.Err() == nil {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
			return
		}
	case <-ctx.Done():
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
}
