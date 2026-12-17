package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

// StreamCallback defines the interface for SSE event callbacks.
type StreamCallback interface {
	SendStatus(step, message string)
	SendStep(stepID, tool string, success bool, durationMs int64)
	SendChunk(text string)
	SendDone(requestID string, toolsUsed []string, totalDurationMs int64, result *orchestration.OrchestratorResponse)
	SendError(code, message string, retryable bool)
	SendUsage(promptTokens, completionTokens, totalTokens int)
	SendFinish(reason string)
	SendCheckpoint(checkpoint *orchestration.ExecutionCheckpoint)
}

// finalSSEDeliveryError describes application transport failure after the
// framework completed. It carries that execution's identity without rerunning
// work or changing its stored lifecycle.
type finalSSEDeliveryError struct {
	requestID string
	cause     error
}

func (e *finalSSEDeliveryError) Error() string {
	return fmt.Sprintf("deliver final SSE event: %v", e.cause)
}
func (e *finalSSEDeliveryError) Unwrap() error { return e.cause }

func (t *DevOpsChatAgent) recordFinalSSEDeliveryFailure(ctx context.Context, err *finalSSEDeliveryError, operation, sessionID string, elapsed time.Duration) {
	telemetry.SetSpanAttributes(ctx,
		attribute.String("request_id", err.requestID),
		attribute.String("operation", operation))
	telemetry.RecordSpanError(ctx, errors.New("final SSE delivery failed"))
	t.Logger.ErrorWithContext(ctx, "Final SSE delivery failed", map[string]interface{}{
		"operation": operation, "request_id": err.requestID, "session_id": sessionID,
		"status": "failure", "delivery_status": "failed", "error_type": "callback",
		"error": "could not write final SSE event", "duration_ms": elapsed.Milliseconds(),
	})
}

// forwardStreamChunk keeps phase progress out of response text and propagates
// both delivery failures and cancellation to the orchestrator.
func forwardStreamChunk(ctx context.Context, callback StreamCallback, chunk core.StreamChunk) error {
	if chunk.Metadata != nil && chunk.Metadata["type"] == "phase_complete" {
		phase, _ := chunk.Metadata["phase"].(int)
		callback.SendStatus("phase_complete", fmt.Sprintf("Phase %d complete. Planning next phase...", phase))
	} else if chunk.Content != "" {
		callback.SendChunk(chunk.Content)
	}
	if delivery, ok := callback.(interface{ Err() error }); ok {
		if err := delivery.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// SSEHandler handles Server-Sent Events for chat streaming.
type SSEHandler struct {
	agent *DevOpsChatAgent
}

// NewSSEHandler creates a new SSE handler.
func NewSSEHandler(agent *DevOpsChatAgent) *SSEHandler {
	return &SSEHandler{agent: agent}
}

// ChatRequest represents an incoming chat request.
type ChatRequest struct {
	SessionID string                 `json:"session_id,omitempty"`
	Message   string                 `json:"message"`
	Options   map[string]interface{} `json:"options,omitempty"`
}

const sseHeartbeatInterval = 20 * time.Second

type sseHeartbeatTicker interface {
	C() <-chan time.Time
	Stop()
}

type realSSEHeartbeatTicker struct {
	*time.Ticker
}

func (t realSSEHeartbeatTicker) C() <-chan time.Time { return t.Ticker.C }

type sseHeartbeatTickerFactory func(time.Duration) sseHeartbeatTicker

// SSECallback implements StreamCallback for SSE responses.
type SSECallback struct {
	mu               sync.Mutex
	err              error
	w                http.ResponseWriter
	flusher          http.Flusher
	logger           core.Logger
	ctx              context.Context
	cancel           context.CancelFunc
	heartbeatMu      sync.Mutex
	heartbeatStopped bool
	heartbeatCancel  context.CancelFunc
	heartbeatDone    chan struct{}
}

// NewSSECallback creates a new SSE callback.
func NewSSECallback(w http.ResponseWriter, flusher http.Flusher) *SSECallback {
	return &SSECallback{w: w, flusher: flusher}
}

// NewSSECallbackWithLogger creates a new SSE callback with contextual logging.
func NewSSECallbackWithLogger(w http.ResponseWriter, flusher http.Flusher, logger core.Logger, ctx context.Context) *SSECallback {
	return &SSECallback{w: w, flusher: flusher, logger: logger, ctx: ctx}
}

func newManagedSSECallback(w http.ResponseWriter, flusher http.Flusher, logger core.Logger, ctx context.Context, cancel context.CancelFunc) *SSECallback {
	return &SSECallback{w: w, flusher: flusher, logger: logger, ctx: ctx, cancel: cancel}
}

// SendStatus sends a status update event.
func (c *SSECallback) SendStatus(step, message string) {
	c.sendEvent("status", map[string]interface{}{
		"step":    step,
		"message": message,
	})
}

// SendStep sends a step completion event.
func (c *SSECallback) SendStep(stepID, tool string, success bool, durationMs int64) {
	c.sendEvent("step", map[string]interface{}{
		"step_id":     stepID,
		"tool":        tool,
		"success":     success,
		"duration_ms": durationMs,
	})
}

// SendChunk sends a response text chunk.
func (c *SSECallback) SendChunk(text string) {
	c.sendEvent("chunk", map[string]interface{}{
		"text": text,
	})
}

// SendDone sends the completion event with execution context.
func (c *SSECallback) SendDone(requestID string, toolsUsed []string, totalDurationMs int64, result *orchestration.OrchestratorResponse) {
	data := map[string]interface{}{
		"request_id":        requestID,
		"tools_used":        toolsUsed,
		"total_duration_ms": totalDurationMs,
		"steps":             result.Steps,
	}
	if result.Usage != nil {
		data["usage"] = result.Usage
		data["usage_by_phase"] = result.UsageByPhase
	}
	if result.Clarification != nil {
		data["clarification"] = result.Clarification
	}
	if coverage, ok := result.Metadata[investigationKey].(*investigationCoverage); ok {
		if coverage != nil {
			data["coverage"] = coverage
			data["outcome"] = "complete"
			if coverage.incomplete() {
				data["outcome"] = "partial"
			}
		}
		delete(data, "steps")
	}
	c.sendEvent("done", data)
}

// SendError sends an error event.
func (c *SSECallback) SendError(code, message string, retryable bool) {
	c.sendEvent("error", map[string]interface{}{
		"code":      code,
		"message":   message,
		"retryable": retryable,
	})
}

// SendUsage sends token usage statistics.
func (c *SSECallback) SendUsage(promptTokens, completionTokens, totalTokens int) {
	c.sendEvent("usage", map[string]interface{}{
		"prompt_tokens":     promptTokens,
		"completion_tokens": completionTokens,
		"total_tokens":      totalTokens,
	})
}

// SendFinish sends the finish reason event.
func (c *SSECallback) SendFinish(reason string) {
	c.sendEvent("finish", map[string]interface{}{
		"reason": reason,
	})
}

// SendCheckpoint sends a HITL checkpoint event.
// This is sent when execution is paused for human approval.
func (c *SSECallback) SendCheckpoint(checkpoint *orchestration.ExecutionCheckpoint) {
	public := orchestration.CheckpointResponseFrom(checkpoint)
	if public == nil {
		return
	}
	data := map[string]interface{}{
		"checkpoint_id":   public.CheckpointID,
		"request_id":      public.RequestID,
		"interrupt_point": public.InterruptPoint,
		"expires_at":      public.ExpiresAt,
		"status":          public.Status,
	}

	if public.Decision != nil {
		data["reason"] = public.Decision.Reason
		data["message"] = public.Decision.Message
		if public.Decision.Metadata != nil {
			data["decision"] = map[string]interface{}{
				"reason":   public.Decision.Reason,
				"message":  public.Decision.Message,
				"priority": public.Decision.Priority,
				"metadata": public.Decision.Metadata,
			}
		}
	}

	if public.CurrentStep != nil {
		currentStepData := map[string]interface{}{
			"step_id":     public.CurrentStep.StepID,
			"agent_name":  public.CurrentStep.AgentName,
			"instruction": public.CurrentStep.Instruction,
			"namespace":   public.CurrentStep.Namespace,
		}
		if public.CurrentStep.Metadata != nil {
			currentStepData["metadata"] = public.CurrentStep.Metadata
		}
		data["current_step"] = currentStepData
	}

	if len(public.ResolvedParameters) > 0 {
		data["resolved_parameters"] = public.ResolvedParameters
	}

	if len(public.CompletedSteps) > 0 {
		completedSteps := make([]map[string]interface{}, len(public.CompletedSteps))
		for i, step := range public.CompletedSteps {
			completedSteps[i] = map[string]interface{}{
				"step_id":    step.StepID,
				"agent_name": step.AgentName,
				"success":    step.Success,
			}
		}
		data["completed_steps"] = completedSteps
	}

	if public.Plan != nil {
		steps := make([]map[string]interface{}, len(public.Plan.Steps))
		for i, step := range public.Plan.Steps {
			steps[i] = map[string]interface{}{
				"step_id":     step.StepID,
				"tool":        step.AgentName,
				"instruction": step.Instruction,
				"namespace":   step.Namespace,
			}
			if step.Metadata != nil {
				steps[i]["metadata"] = step.Metadata
			}
		}
		data["plan"] = map[string]interface{}{
			"plan_id":          public.Plan.PlanID,
			"original_request": public.Plan.OriginalRequest,
			"steps":            steps,
			"step_count":       len(steps),
		}
	}

	c.sendEvent("checkpoint", data)
}

// sendEvent sends a generic SSE event.
func (c *SSECallback) sendEvent(eventType string, data interface{}) {
	jsonData, err := json.Marshal(data)
	if err != nil {
		c.fail(err)
		return
	}
	_ = c.writeFrame(fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, jsonData))
}

func (c *SSECallback) fail(err error) {
	if err == nil {
		return
	}
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *SSECallback) writeFrame(frame string) error {
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	if c.ctx != nil && c.ctx.Err() != nil {
		c.err = c.ctx.Err()
		err := c.err
		c.mu.Unlock()
		return err
	}
	_, err := fmt.Fprint(c.w, frame)
	if err == nil {
		err = http.NewResponseController(c.w).Flush()
	}
	if err != nil {
		c.err = err
	}
	cancel := c.cancel
	c.mu.Unlock()
	if err != nil && cancel != nil {
		cancel()
	}
	return err
}

// StartHeartbeat establishes the stream with a comment and keeps it active until cancellation or cleanup.
func (c *SSECallback) StartHeartbeat() error {
	return c.startHeartbeat(sseHeartbeatInterval, func(interval time.Duration) sseHeartbeatTicker {
		return realSSEHeartbeatTicker{Ticker: time.NewTicker(interval)}
	})
}

func (c *SSECallback) startHeartbeat(interval time.Duration, factory sseHeartbeatTickerFactory) error {
	if interval <= 0 || factory == nil {
		return fmt.Errorf("invalid SSE heartbeat configuration")
	}
	c.heartbeatMu.Lock()
	defer c.heartbeatMu.Unlock()
	if c.heartbeatStopped || c.heartbeatDone != nil {
		return c.Err()
	}

	// Publish the lifecycle while holding its lock so concurrent cleanup cannot
	// miss a ticker being started. The worker never takes heartbeatMu.
	if err := c.writeFrame(": heartbeat\n\n"); err != nil {
		return err
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	heartbeatCtx, cancel := context.WithCancel(ctx)
	ticker := factory(interval)
	done := make(chan struct{})
	c.heartbeatCancel, c.heartbeatDone = cancel, done
	go func() {
		defer close(done)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C():
				if heartbeatCtx.Err() != nil {
					return
				}
				if err := c.writeFrame(": heartbeat\n\n"); err != nil {
					return
				}
			}
		}
	}()
	return nil
}

// StopHeartbeat stops and joins the request-owned worker. Concurrent callers
// all wait for that same worker, and a stopped callback cannot restart it.
func (c *SSECallback) StopHeartbeat() {
	c.heartbeatMu.Lock()
	defer c.heartbeatMu.Unlock()
	c.heartbeatStopped = true
	if c.heartbeatCancel != nil {
		c.heartbeatCancel()
	}
	if c.heartbeatDone != nil {
		<-c.heartbeatDone
	}
}

// Err exposes delivery failure to the normal orchestration callback.
func (c *SSECallback) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if c.ctx != nil {
		return c.ctx.Err()
	}
	return nil
}

// ServeHTTP handles the SSE streaming endpoint.
func (h *SSEHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The framework owns CORS policy. A preflight is not a chat attempt.
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}
	ctx := r.Context()
	startTime := time.Now()
	outcome := "failure"
	defer func() {
		if outcome == "failure" {
			outcome = chatFailureType(ctx.Err(), outcome)
		}
		recordChatOutcome(startTime, "chat_stream", outcome)
	}()

	// Add span event for request received
	telemetry.AddSpanEvent(ctx, "request_received",
		attribute.String("method", r.Method),
		attribute.String("path", r.URL.Path),
		attribute.String("operation", "chat_stream"),
	)

	// Log with trace context
	h.agent.Logger.InfoWithContext(ctx, "SSE stream started", map[string]interface{}{
		"operation": "chat_stream",
		"method":    r.Method,
		"path":      r.URL.Path,
	})

	// Check if SSE is supported
	flusher, ok := w.(http.Flusher)
	if !ok {
		h.agent.Logger.ErrorWithContext(ctx, "SSE not supported", map[string]interface{}{
			"operation": "chat_stream",
		})
		telemetry.RecordSpanError(ctx, fmt.Errorf("SSE not supported by response writer"))
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Disable Nginx buffering

	// Only accept POST requests
	if r.Method != http.MethodPost {
		callback := NewSSECallback(w, flusher)
		callback.SendError("method_not_allowed", "Only POST requests are supported", false)
		return
	}

	// Parse request
	var req ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.agent.Logger.ErrorWithContext(ctx, "Failed to decode request", map[string]interface{}{
			"operation": "chat_stream",
			"error":     err.Error(),
		})
		telemetry.RecordSpanError(ctx, err)
		callback := NewSSECallback(w, flusher)
		callback.SendError("invalid_request", "Invalid JSON request body", false)
		return
	}

	// Validate request
	if req.Message == "" {
		callback := NewSSECallback(w, flusher)
		callback.SendError("validation_error", "Message is required", false)
		return
	}

	if option, ok := req.Options[investigationKey]; ok {
		enabled, valid := option.(bool)
		if !valid {
			NewSSECallback(w, flusher).SendError("validation_error", "investigation_report must be a boolean", false)
			return
		}
		if enabled {
			ctx = withInvestigation(ctx)
		}
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	callback := newManagedSSECallback(w, flusher, h.agent.Logger, streamCtx, cancelStream)
	defer func() {
		cancelStream()
		callback.StopHeartbeat()
	}()
	if err := callback.StartHeartbeat(); err != nil {
		return
	}

	// Extract user ID from header (canonicalized — see getUserID)
	userID := getUserID(r)

	// Create or get session
	sessionID := req.SessionID
	if sessionID == "" {
		session := h.agent.sessionStore.Create(userID, nil)
		sessionID = session.ID

		// Send session event
		callback.sendEvent("session", map[string]interface{}{
			"id": sessionID,
		})
	}

	// Validate session exists
	session := h.agent.sessionStore.Get(sessionID)
	if session == nil {
		// Create new session if not found
		session = h.agent.sessionStore.Create(userID, nil)
		sessionID = session.ID

		callback.sendEvent("session", map[string]interface{}{
			"id": sessionID,
		})
	}

	// Store user message
	h.agent.sessionStore.AddMessage(sessionID, Message{
		Role:      "user",
		Content:   req.Message,
		Timestamp: time.Now(),
	})

	// Add span event for processing start
	telemetry.AddSpanEvent(ctx, "processing_started",
		attribute.String("session_id", sessionID),
		attribute.Int("message_length", len(req.Message)),
	)

	// Check if orchestrator is available
	if h.agent.GetOrchestrator() == nil {
		h.agent.Logger.WarnWithContext(ctx, "Orchestrator not available", map[string]interface{}{
			"operation":  "chat_stream",
			"session_id": sessionID,
		})
		callback.SendError("service_unavailable", "Orchestrator is initializing, please try again", true)
		return
	}

	// Process with streaming
	if err := h.agent.ProcessWithStreaming(streamCtx, sessionID, req.Message, callback); err != nil {
		// Check for HITL interrupt — checkpoint already sent via callback.SendCheckpoint()
		if orchestration.IsInterrupted(err) {
			outcome = "awaiting_approval"
			h.agent.Logger.InfoWithContext(ctx, "Execution paused for HITL approval", map[string]interface{}{
				"operation":  "chat_stream",
				"session_id": sessionID,
			})
			return
		}

		outcome = chatFailureType(err, "failure")
		var deliveryErr *finalSSEDeliveryError
		if errors.As(err, &deliveryErr) {
			h.agent.recordFinalSSEDeliveryFailure(ctx, deliveryErr, "chat_stream", sessionID, time.Since(startTime))
			return
		}
		failureType := chatFailureType(err, "orchestration_failed")
		telemetry.RecordSpanError(ctx, errors.New(failureType))
		fields := map[string]any{
			"operation":   "chat_stream",
			"status":      outcome,
			"session_id":  sessionID,
			"error_type":  failureType,
			"error":       "chat orchestration did not complete",
			"duration_ms": time.Since(startTime).Milliseconds(),
		}
		h.agent.Logger.ErrorWithContext(ctx, "Stream processing failed", fields)
		if callback.Err() == nil {
			callback.SendError("processing_failed", err.Error(), true)
		}
		return
	}

	durationMs := time.Since(startTime).Milliseconds()
	outcome = "success"
	if inv := investigation(streamCtx); inv != nil && inv.outcome != "" {
		outcome = inv.outcome
	}

	// Add completion span event
	telemetry.AddSpanEvent(ctx, "stream_completed",
		attribute.String("session_id", sessionID),
		attribute.Int64("duration_ms", durationMs),
	)

	h.agent.Logger.InfoWithContext(ctx, "SSE stream completed", map[string]interface{}{
		"operation":   "chat_stream",
		"session_id":  sessionID,
		"duration_ms": durationMs,
		"status":      outcome,
	})
}
