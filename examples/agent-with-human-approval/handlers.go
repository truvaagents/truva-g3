package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

// handleCreateSession creates a new chat session.
func (t *HITLChatAgent) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Handle CORS preflight
	if r.Method == http.MethodOptions {
		setCORSHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Only POST requests are supported", nil)
		return
	}

	// Parse optional metadata from request body
	var metadata map[string]interface{}
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&metadata); err != nil {
			metadata = nil
		}
	}

	// Create session
	userID := getUserID(r)
	session := t.sessionStore.Create(userID, metadata)

	t.Logger.InfoWithContext(ctx, "Session created", map[string]interface{}{
		"operation":  "create_session",
		"session_id": session.ID,
		"user_id":    userID,
	})

	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"session_id": session.ID,
		"created_at": session.CreatedAt,
		"expires_at": session.CreatedAt.Add(t.sessionStore.GetTTL()),
	})
}

// handleGetSession retrieves session information.
func (t *HITLChatAgent) handleGetSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Only GET requests are supported", nil)
		return
	}

	sessionID := extractPathParam(r.URL.Path, "/chat/session/")
	if sessionID == "" || strings.Contains(sessionID, "/") {
		writeError(w, http.StatusBadRequest, "Invalid session ID", nil)
		return
	}

	session := t.sessionStore.Get(sessionID)
	if session == nil {
		writeError(w, http.StatusNotFound, "Session not found or expired", nil)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"session_id":    session.ID,
		"created_at":    session.CreatedAt,
		"updated_at":    session.UpdatedAt,
		"message_count": len(session.Messages),
		"metadata":      session.Metadata,
	})
}

// handleGetHistory retrieves conversation history for a session.
func (t *HITLChatAgent) handleGetHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Only GET requests are supported", nil)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/chat/session/")
	path = strings.TrimSuffix(path, "/history")
	sessionID := path

	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "Session ID is required", nil)
		return
	}

	session := t.sessionStore.Get(sessionID)
	if session == nil {
		writeError(w, http.StatusNotFound, "Session not found or expired", nil)
		return
	}

	messages := t.sessionStore.GetHistory(sessionID)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"session_id": sessionID,
		"messages":   messages,
		"count":      len(messages),
	})
}

// registerHealthProbes leaves /health available for diagnostics.
func registerHealthProbes(agent *HITLChatAgent) error {
	config, err := loadProbeConfig()
	if err != nil {
		return err
	}
	if err := agent.HandleFunc("/live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		return err
	}

	var probe sync.Mutex
	readiness := http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Limit the backend work even if a Redis call outlives the HTTP timeout.
		if !probe.TryLock() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer probe.Unlock()

		if agent.GetDiscovery() == nil || agent.GetOrchestrator() == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if agent.sessionStore == nil || agent.sessionStore.client.HealthCheck(r.Context()) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}), config.Timeout, "readiness check timed out")
	return agent.HandleFunc("/ready", readiness.ServeHTTP)
}

// handleHealth returns health status with HITL and orchestrator metrics.
func (t *HITLChatAgent) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	health := map[string]interface{}{
		"status":    "healthy",
		"timestamp": time.Now().Unix(),
		"service":   "agent-with-human-approval",
	}

	// Check Redis/Discovery connection
	if discovery := t.GetDiscovery(); discovery != nil {
		_, err := discovery.Discover(ctx, core.DiscoveryFilter{})
		if err != nil {
			health["status"] = "degraded"
			health["redis"] = "unavailable"
			t.Logger.WarnWithContext(ctx, "Health check: Redis unavailable", map[string]interface{}{
				"error": err.Error(),
			})
		} else {
			health["redis"] = "healthy"
		}
	} else {
		health["redis"] = "not configured"
	}

	// Check orchestrator status
	orch := t.GetOrchestrator()
	if orch != nil {
		metrics := orch.GetMetrics()
		health["orchestrator"] = map[string]interface{}{
			"status":              "active",
			"total_requests":      metrics.TotalRequests,
			"successful_requests": metrics.SuccessfulRequests,
			"failed_requests":     metrics.FailedRequests,
			"average_latency_ms":  metrics.AverageLatency.Milliseconds(),
		}
	} else {
		health["orchestrator"] = "initializing"
	}

	// Check HITL status
	hitl := t.GetHITL()
	if hitl != nil {
		health["hitl"] = map[string]interface{}{
			"status":  "active",
			"enabled": true,
		}
	} else {
		health["hitl"] = "not configured"
	}

	// Check AI provider
	if t.AI != nil {
		health["ai_provider"] = "connected"
	} else {
		health["ai_provider"] = "not configured"
	}

	// Add session stats
	health["active_sessions"] = t.sessionStore.GetActiveSessionCount()

	statusCode := http.StatusOK
	if health["status"] == "degraded" || health["status"] == "unhealthy" {
		statusCode = http.StatusServiceUnavailable
	}

	setCORSHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(health)
}

// handleDiscover shows available tools and their capabilities.
func (t *HITLChatAgent) handleDiscover(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	t.Logger.InfoWithContext(ctx, "Discovering components", map[string]interface{}{
		"path": r.URL.Path,
	})

	discovery := t.GetDiscovery()
	if discovery == nil {
		writeError(w, http.StatusServiceUnavailable, "Service discovery not configured", nil)
		return
	}

	allComponents, err := discovery.Discover(ctx, core.DiscoveryFilter{})
	if err != nil {
		t.Logger.ErrorWithContext(ctx, "Discovery failed", map[string]interface{}{
			"error": err.Error(),
		})
		writeError(w, http.StatusServiceUnavailable, "Discovery failed", err)
		return
	}

	tools := make([]*core.ServiceInfo, 0)
	agents := make([]*core.ServiceInfo, 0)

	for _, component := range allComponents {
		switch component.Type {
		case core.ComponentTypeTool:
			tools = append(tools, component)
		case core.ComponentTypeAgent:
			if component.ID != t.GetID() {
				agents = append(agents, component)
			}
		}
	}

	response := map[string]interface{}{
		"discovery_summary": map[string]interface{}{
			"total_components": len(allComponents),
			"tools":            len(tools),
			"agents":           len(agents),
			"discovery_time":   time.Now().Format(time.RFC3339),
		},
		"tools":  tools,
		"agents": agents,
	}

	writeJSON(w, http.StatusOK, response)
}

// handleResumeSSE handles SSE streaming resume after HITL approval.
// This is a custom endpoint that returns SSE instead of JSON.
func (t *HITLChatAgent) handleResumeSSE(w http.ResponseWriter, r *http.Request) {
	t.serveResumeSSE(w, r, extractPathParam(r.URL.Path, "/hitl/resume/"), false)
}
func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept, X-User-ID, X-Truvag3-Original-Request-ID")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
}

// getUserID extracts the user ID from the X-User-ID header and canonicalizes
// it (lowercase + trim) so session identity and user memory share one bucket
// regardless of header casing. Uses the framework's canonical form so the app
// edge and the user memory hooks can never disagree.
func getUserID(r *http.Request) string {
	return orchestration.NormalizeUserIDLowercaseTrim(r.Header.Get("X-User-ID"))
}

// writeJSON writes a JSON response with CORS headers.
func writeJSON(w http.ResponseWriter, statusCode int, data interface{}) {
	setCORSHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(data)
}

// writeError writes an error response with CORS headers.
func writeError(w http.ResponseWriter, statusCode int, message string, err error) {
	response := map[string]interface{}{
		"error":   message,
		"status":  statusCode,
		"success": false,
	}
	if err != nil {
		response["details"] = err.Error()
	}
	setCORSHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(response)
}

// extractPathParam extracts a path parameter from a URL path.
func extractPathParam(path, prefix string) string {
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	param := strings.TrimPrefix(path, prefix)
	if idx := strings.Index(param, "/"); idx != -1 {
		param = param[:idx]
	}
	return param
}

// handleListSessions lists sessions for a user with pagination.
func (t *HITLChatAgent) handleListSessions(w http.ResponseWriter, r *http.Request) {
	// Handle CORS preflight
	if r.Method == http.MethodOptions {
		setCORSHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Only GET requests are supported", nil)
		return
	}

	userID := getUserID(r)
	if userID == "" {
		writeError(w, http.StatusBadRequest, "X-User-ID header is required", nil)
		return
	}

	// Parse pagination params
	offset := 0
	limit := 20
	if v := r.URL.Query().Get("offset"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 && parsed <= 50 {
			limit = parsed
		}
	}

	sessions, total, err := t.sessionStore.List(userID, offset, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list sessions", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sessions": sessions,
		"total":    total,
	})
}

// handleDeleteSession deletes a chat session.
func (t *HITLChatAgent) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	// Handle CORS preflight
	if r.Method == http.MethodOptions {
		setCORSHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Only POST requests are supported", nil)
		return
	}

	var body struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	if body.SessionID == "" {
		writeError(w, http.StatusBadRequest, "session_id is required", nil)
		return
	}

	session := t.sessionStore.Get(body.SessionID)
	if session == nil {
		writeError(w, http.StatusNotFound, "Session not found or expired", nil)
		return
	}

	t.sessionStore.Delete(body.SessionID)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok": true,
	})
}

// handleUpdateTitle updates the title of a session.
func (t *HITLChatAgent) handleUpdateTitle(w http.ResponseWriter, r *http.Request) {
	// Handle CORS preflight
	if r.Method == http.MethodOptions {
		setCORSHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPut {
		writeError(w, http.StatusMethodNotAllowed, "Only PUT requests are supported", nil)
		return
	}

	// Extract session ID from URL path: /chat/session/{id}/title
	path := strings.TrimPrefix(r.URL.Path, "/chat/session/")
	path = strings.TrimSuffix(path, "/title")
	sessionID := path

	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "Session ID is required", nil)
		return
	}

	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	if body.Title == "" {
		writeError(w, http.StatusBadRequest, "Title is required", nil)
		return
	}

	if err := t.sessionStore.UpdateTitle(sessionID, body.Title); err != nil {
		writeError(w, http.StatusNotFound, "Session not found or expired", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok": true,
	})
}

// ============================================================================
// Non-Streaming (Sync) HITL Endpoints
// ============================================================================
// These endpoints provide JSON request/response for programmatic access to HITL.
// Use these for non-browser clients, API integrations, or testing.

// ChatSyncRequest represents the request body for POST /chat.
// Aligned with OrchestrationRequest from agent-with-orchestration for API consistency.
type ChatSyncRequest struct {
	// Request is the natural language query (required)
	Request string `json:"request"`

	// SessionID for conversation continuity (optional, chat-specific)
	SessionID string `json:"session_id,omitempty"`

	// Metadata provides additional context passed to orchestrator
	Metadata map[string]interface{} `json:"metadata,omitempty"`
}

// handleChatSync handles non-streaming chat requests with HITL support.
// POST /chat
//
// Request body (aligned with OrchestrationRequest):
//
//	{
//	  "request": "What is the stock price of AAPL?",
//	  "session_id": "optional-session-id",
//	  "metadata": {"user_id": "123"}
//	}
//
// Response (normal completion):
//
//	{
//	  "request_id": "awhl-123",
//	  "session_id": "sess-456",
//	  "response": "The current price of AAPL is...",
//	  "tools_used": ["stock-market-tool"],
//	  "confidence": 0.95,
//	  "interrupted": false,
//	  "duration_ms": 1234
//	}
//
// Response (HITL interrupt):
//
//	{
//	  "request_id": "awhl-123",
//	  "session_id": "sess-456",
//	  "interrupted": true,
//	  "checkpoint": {
//	    "checkpoint_id": "cp-abc123",
//	    "plan": {...},
//	    "decision": {...}
//	  },
//	  "duration_ms": 500
//	}
func (t *HITLChatAgent) handleChatSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	startTime := time.Now()

	// Add span event for Jaeger visibility (standard pattern across all handlers)
	telemetry.AddSpanEvent(ctx, "request_received",
		attribute.String("method", r.Method),
		attribute.String("path", r.URL.Path),
		attribute.String("operation", "chat_sync"),
	)

	// Handle CORS
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Only POST requests are supported", nil)
		return
	}

	// Parse request
	var req ChatSyncRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Logger.ErrorWithContext(ctx, "Failed to decode chat sync request", map[string]interface{}{
			"error": err.Error(),
		})
		telemetry.RecordSpanError(ctx, err)
		writeError(w, http.StatusBadRequest, "Invalid request format", err)
		return
	}

	if req.Request == "" {
		writeError(w, http.StatusBadRequest, "Request field is required", nil)
		return
	}

	// Get or create session
	userID := getUserID(r)
	sessionID := req.SessionID
	if sessionID == "" {
		session := t.sessionStore.Create(userID, nil)
		sessionID = session.ID
	} else {
		// Verify session exists
		if t.sessionStore.Get(sessionID) == nil {
			// Create new session with the provided ID
			session := t.sessionStore.Create(userID, nil)
			sessionID = session.ID
		}
	}

	// Add span event
	telemetry.AddSpanEvent(ctx, "chat.sync.started",
		attribute.String("session_id", sessionID),
		attribute.Int("request_length", len(req.Request)),
	)

	// Store user message in session
	t.sessionStore.AddMessage(sessionID, Message{
		Role:      "user",
		Content:   req.Request,
		Timestamp: time.Now(),
	})

	t.Logger.InfoWithContext(ctx, "Processing sync chat request", map[string]interface{}{
		"operation":      "chat_sync",
		"session_id":     sessionID,
		"request_length": len(req.Request),
	})

	// Process the request (pass metadata to ProcessSync)
	response, err := t.ProcessSync(ctx, sessionID, req.Request, req.Metadata)
	if err != nil {
		t.Logger.ErrorWithContext(ctx, "Sync chat processing failed", map[string]interface{}{
			"operation":   "chat_sync",
			"session_id":  sessionID,
			"error":       err.Error(),
			"duration_ms": time.Since(startTime).Milliseconds(),
		})
		telemetry.RecordSpanError(ctx, err)
		writeError(w, http.StatusInternalServerError, "Chat processing failed", err)
		return
	}

	// Add completion span event
	telemetry.AddSpanEvent(ctx, "chat.sync.completed",
		attribute.String("session_id", sessionID),
		attribute.Bool("interrupted", response.Interrupted),
		attribute.Int64("duration_ms", response.DurationMs),
	)

	t.Logger.InfoWithContext(ctx, "Sync chat request completed", map[string]interface{}{
		"operation":   "chat_sync",
		"session_id":  sessionID,
		"request_id":  response.RequestID,
		"interrupted": response.Interrupted,
		"duration_ms": response.DurationMs,
	})

	// For initial requests, original_request_id == request_id (start of conversation)
	response.OriginalRequestID = response.RequestID

	writeJSON(w, http.StatusOK, response)
}

// handleResumeSyncJSON handles non-streaming resume after HITL approval.
// POST /hitl/resume-sync/{id}
//
// This endpoint resumes execution after a checkpoint has been approved
// and returns a JSON response (not SSE).
//
// Response (normal completion):
//
//	{
//	  "request_id": "awhl-123",
//	  "session_id": "sess-456",
//	  "response": "The current price of AAPL is...",
//	  "tools_used": ["stock-market-tool"],
//	  "confidence": 0.95,
//	  "interrupted": false,
//	  "duration_ms": 1234
//	}
//
// Response (step-level HITL interrupt):
//
//	{
//	  "request_id": "awhl-123",
//	  "session_id": "sess-456",
//	  "interrupted": true,
//	  "checkpoint": {...},
//	  "duration_ms": 500
//	}
func (t *HITLChatAgent) handleResumeSyncJSON(w http.ResponseWriter, r *http.Request) {
	t.serveResumeSync(w, r)
}

func sessionIDFromCheckpoint(metadata map[string]interface{}) string {
	if conversationID, ok := metadata[orchestration.MetadataConversationID].(string); ok &&
		core.ValidateConversationID(conversationID) == core.ConversationIDValidationNone {
		return conversationID
	}
	if sessionID, ok := metadata["session_id"].(string); ok && sessionID != "" {
		return sessionID
	}
	return ""
}
