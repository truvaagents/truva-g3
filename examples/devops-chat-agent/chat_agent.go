package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/orchestration/redisprovider"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

// DevOpsChatAgent is a streaming chat agent that uses orchestration
// to coordinate DevOps and Kubernetes tools and provide real-time responses via SSE.
type DevOpsChatAgent struct {
	*core.BaseAgent
	orchestrator         *orchestration.AIOrchestrator
	orchestratorStopped  bool
	orchestratorBackends *redisprovider.OwnedBackends
	aiChainError         error
	aiFallbackError      error
	sessionStore         *SessionStore
	httpClient           *http.Client // Traced HTTP client
	hitl                 *HITLInfrastructure
	mu                   sync.RWMutex
	readinessProbe       sync.Mutex
	readinessTimeout     time.Duration

	// LLM debug recording — populated only when TRUVAG3_LLM_DEBUG_ENABLED=true.
	// Both are nil when the env var is unset. main.go calls Shutdown(ctx) /
	// Close() on these during graceful shutdown to drain in-flight async
	// recordings and release the recorder's Redis connection.
	instrumentedClient *ai.InstrumentedAIClient
	debugRecorder      *telemetry.RedisLLMCallRecorder
}

// NewDevOpsChatAgent creates a new DevOps chat agent with AI and telemetry configured.
func NewDevOpsChatAgent(connection core.RedisConnectionConfig, keyspace core.RedisKeyspace) (*DevOpsChatAgent, error) {
	readinessTimeout, err := chatReadinessTimeout(os.LookupEnv)
	if err != nil {
		return nil, err
	}
	agent := core.NewBaseAgent("devops-chat-agent")

	// Create AI client with provider chain for failover.
	// Auto-detect mode: discovers available providers from API keys and orders by priority.
	// Request timeouts follow TRUVAG3_AI_TIMEOUT (5m in the supplied .env.example).
	//
	// To explicitly control the chain order instead of auto-detecting, use WithProviderChain:
	//   ai.NewChainClient(
	//       ai.WithProviderChain("openai", "anthropic"),  // explicit order, no auto-detection
	//       ai.WithChainTelemetry(telemetry.GetTelemetryProvider()),
	//       ai.WithChainLogger(agent.Logger),
	//   )
	var chainErr, fallbackErr error
	chainClient, err := ai.NewChainClient(
		ai.WithChainTelemetry(telemetry.GetTelemetryProvider()),
		ai.WithChainLogger(agent.Logger),
	)
	if err != nil {
		chainErr = err
		singleClient, singleErr := ai.NewClient(
			ai.WithTelemetry(telemetry.GetTelemetryProvider()), ai.WithLogger(agent.Logger))
		fallbackErr = singleErr
		if singleErr == nil {
			agent.AI = singleClient
		}
	} else {
		agent.AI = chainClient
	}

	// Create traced HTTP client with production settings
	// Increased timeout for complex multi-tool orchestration
	tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		DisableKeepAlives:   false,
		ForceAttemptHTTP2:   true,
	})
	tracedClient.Timeout = 300 * time.Second // Increased for complex orchestration

	chatAgent := &DevOpsChatAgent{
		BaseAgent:        agent,
		readinessTimeout: readinessTimeout,
		httpClient:       tracedClient,
		aiChainError:     chainErr, aiFallbackError: fallbackErr,
	}

	// Register capabilities
	chatAgent.registerCapabilities()

	return chatAgent, nil
}

// InitializeOrchestrator sets up the orchestrator after Discovery is available.
// memoryHooks are optional pipeline hooks for shared agent memory (episodic, knowledge, coordination).
// activityCoordinator is optional — enables real-time status updates at phase boundaries.
func (t *DevOpsChatAgent) InitializeOrchestrator(
	ctx context.Context,
	discovery core.Discovery,
	hitl *HITLInfrastructure,
	hitlConfig orchestration.HITLConfig,
	memoryHooks []core.PipelineHook,
	activityCoordinator core.ActivityCoordinator,
	skillRegistry orchestration.SkillRegistry,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.RLock()
	stopped, initialized := t.orchestratorStopped, t.orchestrator != nil
	t.mu.RUnlock()
	if stopped {
		return fmt.Errorf("orchestrator is stopped")
	}
	if initialized {
		return nil
	}
	if discovery == nil {
		return fmt.Errorf("discovery service not available")
	}

	// Create orchestrator config
	skillConfig := orchestration.SkillConfig{
		Enabled: true,
		Bindings: []orchestration.SkillBinding{
			{
				Namespace: "devops", Name: "kubernetes-safety", Version: "published",
				Activation: orchestration.SkillActivationAlways, Required: true,
			},
			{
				Namespace: "devops", Name: "observability-investigation", Version: "published",
				Activation: orchestration.SkillActivationAuto,
			},
			{
				Namespace: "devops", Name: "infrastructure-change-documentation", Version: "published",
				Activation: orchestration.SkillActivationAuto,
			},
			{
				Namespace: "security", Name: "dependency-vulnerability-report", Version: "published",
				Activation: orchestration.SkillActivationAuto,
			},
			{
				Namespace: "code-review", Name: "pull-request-review", Version: "published",
				Activation: orchestration.SkillActivationAuto,
			},
		},
	}
	resolved, err := orchestration.ResolveOrchestratorConfig(orchestration.ConfigResolution{
		Environment: orchestration.EnvironmentCompatible,
		Options: []orchestration.OrchestratorOption{
			orchestration.WithSkills(skillConfig),
			orchestration.WithSkillRegistry(skillRegistry),
		},
	})
	if err != nil {
		return fmt.Errorf("resolve orchestrator configuration: %w", err)
	}
	config := resolved.Config
	config.RoutingMode = orchestration.ModeAutonomous
	config.SynthesisStrategy = orchestration.StrategyLLM
	config.MetricsEnabled = true
	config.EnableTelemetry = true
	config.HITL = hitlConfig
	config.ExcludedCapabilities = append(config.ExcludedCapabilities, "devops_operations", "create_pull_request_review", "reply_to_pull_request_comment", "reconcile_pull_request_comment_reply")

	// LLM token limits are read from env vars by DefaultConfig()
	// and stored in PlanAIOptions / SynthesisAIOptions.
	if config.SynthesisAIOptions == nil {
		config.SynthesisAIOptions = &orchestration.AIOptionsOverride{}
	}
	config.SynthesisAIOptions.Temperature = orchestration.Float32Ptr(0.7) // Higher temperature for natural streaming responses

	// Keep the resolved execution/phase timeouts. The framework sizes delegated
	// calls from these settings and HITL.DefaultTimeout; operators tune them in .env.

	// Configure prompt builder for DevOps domain
	config.PromptConfig = orchestration.PromptConfig{
		// SystemInstructions defines the chat agent's persona and behavioral context.
		// This becomes the primary identity, with the orchestrator role as secondary.
		SystemInstructions: `You are a helpful operations assistant running inside a Kubernetes cluster.
Your primary focus is helping users manage, monitor, and troubleshoot the cluster and the services
running on it. You have access to a variety of tools discovered at runtime through a service registry —
use them to answer questions, gather data, and take actions on behalf of the user.

You can handle a wide range of queries: checking cluster health, inspecting workloads, reading logs,
scaling services, looking up real-time information (weather, news, financials), and performing general
utility tasks. When a user's request spans multiple tools or steps, coordinate them into a coherent plan.

If a request is ambiguous or underspecified — for example, the target resource, namespace, or intended
action is unclear — ask the user to clarify before proceeding. It is always better to ask than to act
on an incorrect assumption in an operations context.

Infrastructure systems are complex — commands fail, resources move, and state changes between steps.
Plan your work iteratively: start with investigation, act on what you learn, and adapt when something
fails. When a step errors, diagnose why (check logs, describe the resource, verify names), adjust your
approach, and retry. Exhaust available alternatives before concluding that a task cannot be completed.
The operator is relying on you to give your best effort — a partial resolution with clear next steps
is always more valuable than giving up early.`,

		Domain: "devops",

		AdditionalTypeRules: []orchestration.TypeRule{
			{
				TypeNames:   []string{"namespace"},
				JsonType:    "JSON strings",
				Example:     `"truvag3-examples"`,
				Description: "Kubernetes namespace names (e.g., truvag3-examples, default, kube-system)",
			},
			{
				TypeNames:   []string{"replicas"},
				JsonType:    "JSON numbers",
				Example:     `3`,
				Description: "Integer replica counts between 0 and 10",
			},
			{
				TypeNames:   []string{"resource_type"},
				JsonType:    "JSON strings",
				Example:     `"deployment"`,
				Description: "Kubernetes resource types: pod, deployment, service, node, configmap, ingress, secret",
			},
			{
				TypeNames:   []string{"pod_name", "deployment_name", "resource_name"},
				JsonType:    "JSON strings",
				Example:     `"weather-tool-abc123"`,
				Description: "Kubernetes resource names as shown by kubectl get",
			},
			{
				TypeNames:   []string{"args"},
				JsonType:    "JSON strings",
				Example:     `"get nodes -o wide"`,
				Description: "kubectl arguments without the 'kubectl' prefix",
			},
			{
				TypeNames:   []string{"timezone"},
				JsonType:    "JSON strings",
				Example:     `"America/New_York"`,
				Description: "IANA timezone names (e.g., UTC, Asia/Tokyo, Europe/London)",
			},
			{
				TypeNames:   []string{"command"},
				JsonType:    "JSON strings",
				Example:     `"echo hello"`,
				Description: "Shell commands for execute_command (run inside isolated container)",
			},
		},

		CustomInstructions: []string{
			"When a Kubernetes namespace is not specified, default to 'truvag3-examples'",
			"Prefer parallel execution when steps are independent AND target different backends; when multiple steps would query the same upstream service, sequence them across phases instead",
			"When a dedicated capability exists for an operation, prefer it over generic command execution",
			"Always summarize results in plain language and present raw excerpts with their relevant context",
			"The devops_operations capability is this agent's own delegation endpoint — use the specific tool capabilities (devops-tool, jira-tool, slack-tool, etc.) directly instead",
		},
	}

	var conversationHistoryPreparer orchestration.ConversationHistoryPreparer
	if t.AI != nil {
		preparer, err := orchestration.BuildCompactionEnabledConversationHistoryPreparer(config, t.AI)
		if err != nil {
			return fmt.Errorf("failed to build compaction-enabled conversation history preparer: %w", err)
		}
		conversationHistoryPreparer = preparer
	} else {
		t.Logger.Warn("Conversation compaction disabled because AI client is unavailable", map[string]interface{}{
			"operation": "initialize_orchestrator",
		})
	}

	modelReviewSummary := false
	if raw, exists := os.LookupEnv("TRUVAG3_DEVOPS_MODEL_REVIEW_SUMMARIES"); exists {
		modelReviewSummary, err = strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("TRUVAG3_DEVOPS_MODEL_REVIEW_SUMMARIES must be a boolean")
		}
	}
	// Keep the configured input budget when adding the report-only check.
	guard := investigationGuard{}
	if config.ResultTrim.MaxAgentInputBytes > 0 {
		guard.budget = orchestration.NewByteBudgetAgentInputProcessor(orchestration.NewStructuralTrimmer(config.ResultTrim.PreserveKeys, t.Logger), config.ResultTrim.MaxAgentInputBytes, t.Logger)
	}
	// Create dependencies using factory pattern with dependency injection
	deps := orchestration.OrchestratorDependencies{
		Discovery:                   discovery,
		AIClient:                    withReportSynthesis(t.AI),
		Logger:                      t.Logger,
		Telemetry:                   telemetry.GetTelemetryProvider(),
		EnableErrorAnalyzer:         true,
		PipelineHooks:               append(memoryHooks, securityReportHook{modelSummary: modelReviewSummary}, guard),
		AgentInputProcessor:         guard,
		ActivityCoordinator:         activityCoordinator,
		ConversationHistoryPreparer: conversationHistoryPreparer,
	}
	if modelReviewSummary {
		var fallback orchestration.ResultProcessor = orchestration.NewStructuralTrimmer(config.ResultTrim.PreserveKeys, t.Logger)
		if config.ResultDistill.Enabled {
			fallback = orchestration.BuildDistillationEnabledResultProcessor(config.ResultDistill, t.AI, nil, t.Logger)
		}
		deps.ResultProcessor = chatReviewSnapshotProcessor{fallback: fallback}
	}

	backends, err := configureChatDebugBackends(config, t.Logger)
	if err != nil {
		return err
	}
	orch, err := orchestration.CreateResolvedOrchestrator(config, deps)
	if err != nil {
		_ = backends.Close()
		return fmt.Errorf("create orchestrator: %w", err)
	}
	if hitl != nil {
		orch.SetInterruptController(hitl.Controller)
	}
	if err := startCatalog(ctx, orch, t.Config.Discovery.RetryInterval, t.Logger); err != nil {
		orch.Stop()
		_ = backends.Close()
		return fmt.Errorf("start orchestrator: %w", err)
	}
	t.mu.Lock()
	publishErr := ctx.Err()
	if publishErr == nil && t.orchestratorStopped {
		publishErr = fmt.Errorf("orchestrator is stopped")
	}
	publish := publishErr == nil && t.orchestrator == nil
	if publish {
		t.orchestrator, t.orchestratorBackends, t.hitl = orch, backends, hitl
	}
	t.mu.Unlock()
	if !publish {
		orch.Stop()
		_ = backends.Close()
		return publishErr
	}

	t.Logger.Info("Orchestrator initialized successfully", map[string]interface{}{
		"operation":             "initialize_orchestrator",
		"routing_mode":          config.RoutingMode,
		"synthesis_strategy":    config.SynthesisStrategy,
		"hitl_enabled":          hitlConfig.Enabled,
		"skill_bindings":        len(config.Skills.Bindings),
		"outbound_http_timeout": config.ExecutionOptions.TotalTimeout.String(),
		"step_timeout":          config.ExecutionOptions.StepTimeout.String(),
		"phase_timeout":         config.IterativePlanning.PhaseTimeout.String(),
		"hitl_default_timeout":  hitlConfig.DefaultTimeout.String(),
	})

	return nil
}

// formatConversationHistory formats conversation history for the <conversation_history> tag.
// The orchestrator wraps this in XML and keeps it separate from the user request
// per EFFECTIVE_PROMPTS_GUIDE §2.8 and §2.10.
func (t *DevOpsChatAgent) formatConversationHistory(history []Message) string {
	if len(history) == 0 {
		return ""
	}

	var sb strings.Builder
	for _, msg := range history {
		role := "User"
		if msg.Role == "assistant" {
			role = "Assistant"
		}
		fmt.Fprintf(&sb, "%s: %s\n", role, msg.Content)
	}
	return strings.TrimSpace(sb.String())
}

func conversationTurnsFromMessages(history []Message) []core.ConversationTurn {
	if len(history) == 0 {
		return nil
	}
	turns := make([]core.ConversationTurn, 0, len(history))
	for _, msg := range history {
		turns = append(turns, core.ConversationTurn{
			Role:    msg.Role,
			Content: msg.Content,
		})
	}
	return turns
}

func (t *DevOpsChatAgent) addConversationHistoryMetadata(metadata map[string]interface{}, sessionID string, history []Message) {
	if sessionID == "" {
		return
	}

	// This example maps one chat session to exactly one conversation.
	metadata[orchestration.MetadataConversationID] = sessionID

	if len(history) == 0 {
		return
	}
	metadata[orchestration.MetadataConversationTurns] = conversationTurnsFromMessages(history)
	if formattedHistory := t.formatConversationHistory(history); formattedHistory != "" {
		metadata[core.EnrichmentConversationHistory] = formattedHistory
	}
}

// ProcessWithStreaming processes a user query and streams progress via callback.
// It uses true streaming when the orchestrator supports it, falling back to
// simulated streaming (chunking the complete response) otherwise.
func (t *DevOpsChatAgent) ProcessWithStreaming(ctx context.Context, sessionID, query string, callback StreamCallback) error {
	_, err := t.processWithStreamingExecution(ctx, sessionID, query, callback)
	return err
}

func (t *DevOpsChatAgent) processWithStreamingExecution(ctx context.Context, sessionID, query string, callback StreamCallback) (*orchestration.ExecutionResult, error) {
	startTime := time.Now()

	t.mu.RLock()
	orch := t.orchestrator
	t.mu.RUnlock()

	if orch == nil {
		return nil, fmt.Errorf("orchestrator not initialized")
	}

	// Detect if this is a HITL resume (skip "Analyzing..." status)
	_, isResuming := orchestration.IsResumeMode(ctx)

	// Retrieve conversation history for context.
	// History is passed via metadata so the orchestrator injects it as a
	// <conversation_history> tag, keeping it separate from <user_request>.
	history := t.sessionStore.GetHistory(sessionID)
	metadata := map[string]interface{}{}
	t.addConversationHistoryMetadata(metadata, sessionID, history)
	addSecurityResumeContext(metadata, query, history)

	// Log start with trace context
	t.Logger.InfoWithContext(ctx, "Processing chat request", map[string]interface{}{
		"operation":     "process_chat",
		"session_id":    sessionID,
		"query_len":     len(query),
		"history_turns": len(history),
		"is_resuming":   isResuming,
	})

	// Send planning status (skip for resume — already sent from handleResumeSSE)
	if !isResuming {
		callback.SendStatus("planning", "Analyzing your request...")
	}

	// Set request mode and metadata for HITL checkpoint preservation
	ctx = orchestration.WithRequestMode(ctx, orchestration.RequestModeStreaming)
	inv := investigation(ctx)
	checkpointMetadata := map[string]any{"session_id": sessionID}
	if inv != nil {
		checkpointMetadata[investigationKey] = true
		metadata[core.EnrichmentRAGContext] = readInstructions
	}
	ctx = orchestration.WithMetadata(ctx, checkpointMetadata)

	// Add span event for planning start
	telemetry.AddSpanEvent(ctx, "orchestration.started",
		attribute.String("session_id", sessionID),
		attribute.Int("query_length", len(query)),
		attribute.Int("history_turns", len(history)),
	)

	// Use true streaming - tokens are delivered as they're generated by the AI provider
	// The orchestrator handles fallback to simulated streaming internally if needed
	t.Logger.DebugWithContext(ctx, "Using streaming orchestration", map[string]interface{}{
		"operation":  "process_chat",
		"session_id": sessionID,
	})

	// Add per-request step callback to context for real-time tool progress.
	// This sends SSE events as each tool completes during execution.
	// Use a monotonic counter for step IDs to avoid collisions in multi-phase plans
	// where both stepIndex and step.StepID (e.g. "step-1") reset/reuse across phases.
	var globalStepCounter atomic.Int64
	report := &securityReportDelivery{}
	ctx = context.WithValue(ctx, securityReportContextKey{}, report)
	ctx = orchestration.WithStepCallback(ctx, func(stepIndex, totalSteps int, step orchestration.RoutingStep, stepResult orchestration.StepResult) {
		if isSecurityReportStep(stepResult) {
			report.hold.Store(true)
		}
		stepNumber := globalStepCounter.Add(1)
		callback.SendStep(
			fmt.Sprintf("step_%d", stepNumber),
			step.AgentName,
			stepResult.Success,
			stepResult.Duration.Milliseconds(),
		)
	})

	// Pass raw query + metadata (history auto-promoted to enrichments by orchestrator)
	result, execution, err := orch.ProcessRequestStreamingWithExecution(ctx, query, metadata, func(chunk core.StreamChunk) error {
		if inv != nil || report.hold.Load() {
			chunk.Content = ""
		}
		return forwardStreamChunk(ctx, callback, chunk)
	})
	if err != nil {
		// Check for HITL interrupt — execution paused for human approval
		if orchestration.IsInterrupted(err) {
			checkpoint := orchestration.GetCheckpoint(err)
			if checkpoint != nil {
				callback.SendCheckpoint(checkpoint)
			}
			return execution, err // Preserve the real interrupted execution result.
		}

		failureType := chatFailureType(err, "orchestration_failed")
		t.Logger.ErrorWithContext(ctx, "Streaming orchestration failed", map[string]any{
			"operation":   "process_chat",
			"status":      "failure",
			"error_type":  failureType,
			"error":       "streaming orchestration did not complete",
			"duration_ms": time.Since(startTime).Milliseconds(),
		})
		telemetry.RecordSpanError(ctx, errors.New(failureType))
		return execution, fmt.Errorf("streaming orchestration failed: %w", err)
	}

	if result == nil || execution == nil || (inv == nil && !execution.Success && !report.hold.Load()) {
		if isResuming {
			return execution, &orchestration.ErrCheckpointExecutionFailed{}
		}
		return execution, errDevOpsExecution
	}
	if inv != nil {
		if ctx.Err() != nil {
			return execution, ctx.Err()
		}
		if isResuming || report.hold.Load() || result.PartialContent || !result.StreamCompleted || result.FinishReason == "length" || !inv.accepted(&result.OrchestratorResponse, execution) {
			return execution, errDevOpsExecution
		}
		if result.Metadata == nil {
			result.Metadata = map[string]any{}
		}
		result.Metadata[investigationKey] = inv.coverage
		if err := forwardStreamChunk(ctx, callback, core.StreamChunk{Content: inv.text}); err != nil {
			return execution, err
		}
	}
	response := result.Response
	if report.hold.Load() {
		if report.text == "" || response != report.text || (report.modelSummary && !report.accepted) {
			return execution, errors.New("security review report was not rendered")
		}
		sendSecurityReport(callback, response)
	}
	requestID := result.RequestID
	agentsInvolved := result.AgentsInvolved
	confidence := result.Confidence
	executionTime := result.ExecutionTime

	t.Logger.DebugWithContext(ctx, "Streaming completed", map[string]interface{}{
		"operation":        "process_chat",
		"request_id":       requestID,
		"chunks_delivered": result.ChunksDelivered,
		"stream_completed": result.StreamCompleted,
		"partial_content":  result.PartialContent,
		"finish_reason":    result.FinishReason,
	})

	if result.Usage != nil {
		callback.SendUsage(
			result.Usage.PromptTokens,
			result.Usage.CompletionTokens,
			result.Usage.TotalTokens,
		)
	}

	if result.FinishReason != "" {
		callback.SendFinish(result.FinishReason)
	}

	telemetry.AddSpanEvent(ctx, "orchestration.completed",
		attribute.String("request_id", requestID),
		attribute.Int("agents_used", len(agentsInvolved)),
		attribute.Float64("confidence", confidence),
		attribute.String("execution_time", executionTime.String()),
	)

	callback.SendDone(requestID, agentsInvolved, time.Since(startTime).Milliseconds(), &result.OrchestratorResponse)
	var completionDeliveryErr error
	deferred, resumeDelivery := callback.(*terminalResumeCallback)
	if delivery, ok := callback.(interface{ Err() error }); ok && !resumeDelivery {
		completionDeliveryErr = delivery.Err()
	}

	// Retain generated content even if its final live delivery failed.
	assistantMetadata := map[string]interface{}{
		"request_id":  requestID,
		"tools_used":  agentsInvolved,
		"confidence":  confidence,
		"duration_ms": time.Since(startTime).Milliseconds(),
		"prompt_tokens": func() int {
			if result.Usage != nil {
				return result.Usage.PromptTokens
			}
			return 0
		}(),
		"completion_tokens": func() int {
			if result.Usage != nil {
				return result.Usage.CompletionTokens
			}
			return 0
		}(),
		"total_tokens": func() int {
			if result.Usage != nil {
				return result.Usage.TotalTokens
			}
			return 0
		}(),
	}
	if result.Clarification != nil {
		assistantMetadata["clarification"] = result.Clarification
	}
	if inv != nil && inv.coverage != nil {
		assistantMetadata["outcome"], assistantMetadata["coverage"] = inv.outcome, inv.coverage
	}
	if report.resumeID != "" {
		assistantMetadata[securityResumeMetadataKey] = report.resumeID
		assistantMetadata["review_resume_capability"] = report.resumeCapability
	}
	status := "success"
	if inv != nil {
		status = inv.outcome
		if status == "" {
			status = "clarification"
		}
		telemetry.SetSpanAttributes(ctx, attribute.String("investigation.outcome", status))
	}
	complete := func(deliveryErr error) {
		if deliveryErr != nil {
			assistantMetadata["delivery_status"] = "failed"
		}
		t.sessionStore.AddMessage(sessionID, Message{
			Role:      "assistant",
			Content:   response,
			Timestamp: time.Now(),
			Metadata:  assistantMetadata,
		})
		if deliveryErr == nil {
			t.Logger.InfoWithContext(ctx, "Chat request completed", map[string]interface{}{
				"operation":   "process_chat",
				"session_id":  sessionID,
				"request_id":  requestID,
				"tools_used":  len(agentsInvolved),
				"duration_ms": time.Since(startTime).Milliseconds(),
				"status":      status,
			})
		}
	}
	if resumeDelivery {
		// The coordinator must finalize successful effects before terminal
		// transport or history can claim delivery. A transport error is never an
		// executor failure that makes an approved checkpoint resumable again.
		deferred.deferCompletion(complete)
		return execution, nil
	}
	complete(completionDeliveryErr)
	if completionDeliveryErr != nil {
		return execution, &finalSSEDeliveryError{requestID: requestID, cause: completionDeliveryErr}
	}

	return execution, nil
}

// ProcessQuery runs a delegated chat request synchronously. The request waits
// for a decision at each approval checkpoint. The resume coordinator claims
// and finalizes approved checkpoints before this method saves or returns
// the successful response.
func (t *DevOpsChatAgent) ProcessQuery(ctx context.Context, sessionID, query string) (*orchestration.OrchestratorResponse, error) {
	startTime := time.Now()

	t.mu.RLock()
	orch := t.orchestrator
	t.mu.RUnlock()

	if orch == nil {
		return nil, fmt.Errorf("orchestrator not initialized")
	}

	// Build metadata — include session history only when session_id was provided.
	// History is passed via metadata so the orchestrator injects it as a
	// <conversation_history> tag, keeping it separate from <user_request>.
	metadata := map[string]interface{}{}
	if sessionID != "" {
		history := t.sessionStore.GetHistory(sessionID)
		t.addConversationHistoryMetadata(metadata, sessionID, history)
		addSecurityResumeContext(metadata, query, history)
		t.Logger.InfoWithContext(ctx, "Processing query with session context", map[string]interface{}{
			"operation":     "process_query",
			"session_id":    sessionID,
			"history_turns": len(history),
			"query_len":     len(query),
		})
	} else {
		t.Logger.InfoWithContext(ctx, "Processing stateless delegation query", map[string]interface{}{
			"operation": "process_query",
			"query_len": len(query),
		})
	}

	telemetry.AddSpanEvent(ctx, "agent_delegation.started",
		attribute.String("agent", "devops-chat-agent"),
		attribute.Int("query_length", len(query)),
	)

	// Mark as non-streaming so HITL checkpoints get the correct request_mode.
	// Without this, checkpoints have empty request_mode and the registry viewer
	// cannot distinguish them from streaming requests.
	ctx = orchestration.WithRequestMode(ctx, orchestration.RequestModeNonStreaming)

	// Each resumed execution can reach another approval checkpoint.
	report := &securityReportDelivery{}
	currentCtx := context.WithValue(ctx, securityReportContextKey{}, report)
	currentQuery := query
	result, execution, err := orch.ProcessRequestWithExecution(currentCtx, currentQuery, metadata)
	for err != nil && orchestration.IsInterrupted(err) {
		var lifecycle *orchestration.ErrCheckpointResumeLifecycle
		if errors.As(err, &lifecycle) {
			break // A nested interruption does not override failed finalization.
		}
		checkpoint := orchestration.GetCheckpoint(err)
		if checkpoint == nil {
			noCheckpointErr := fmt.Errorf("HITL interrupted but no checkpoint available")
			telemetry.RecordSpanError(currentCtx, noCheckpointErr)
			return nil, noCheckpointErr
		}

		telemetry.AddSpanEvent(currentCtx, "hitl.delegation.wait_started",
			attribute.String("request_id", checkpoint.RequestID),
			attribute.String("checkpoint_id", checkpoint.CheckpointID),
			attribute.String("interrupt_point", string(checkpoint.InterruptPoint)),
		)
		t.Logger.InfoWithContext(currentCtx, "Delegation paused for HITL approval", map[string]interface{}{
			"operation":           "process_query",
			"checkpoint_id":       checkpoint.CheckpointID,
			"request_id":          checkpoint.RequestID,
			"original_request_id": checkpoint.OriginalRequestID,
		})

		hitl := t.GetHITL()
		if hitl == nil {
			noHITLErr := fmt.Errorf("HITL interrupted but HITL infrastructure not configured")
			telemetry.RecordSpanError(currentCtx, noHITLErr)
			return nil, noHITLErr
		}
		hitlTimeout := 15 * time.Minute // matches TRUVAG3_HITL_DEFAULT_TIMEOUT
		// This request owns the subscription until a decision, timeout, or
		// caller cancellation.
		cmdChan, cleanup, subErr := hitl.CommandStore.SubscribeCommand(currentCtx, checkpoint.CheckpointID)
		if subErr != nil {
			telemetry.RecordSpanError(currentCtx, errors.New("checkpoint subscription failed"))
			return nil, fmt.Errorf("failed to subscribe for HITL command: %w", subErr)
		}

		timer := time.NewTimer(hitlTimeout)
		var cmd *orchestration.Command
		var waitErr error
		select {
		case cmd = <-cmdChan:
		case <-timer.C:
			waitErr = fmt.Errorf("HITL timeout: no decision within %v", hitlTimeout)
		case <-currentCtx.Done():
			waitErr = currentCtx.Err()
		}
		timer.Stop()
		cleanup()

		if waitErr != nil {
			outcome := "expired"
			if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
				outcome = "cancelled"
			}
			telemetry.AddSpanEvent(currentCtx, "hitl.delegation.wait_completed",
				attribute.String("request_id", checkpoint.RequestID),
				attribute.String("outcome", outcome),
				attribute.String("checkpoint_id", checkpoint.CheckpointID),
			)
			return &orchestration.OrchestratorResponse{
				RequestID: checkpoint.RequestID,
				Response:  fmt.Sprintf("HITL %s: no decision within timeout for checkpoint %s", outcome, checkpoint.CheckpointID),
			}, nil
		}

		if cmd == nil {
			return nil, fmt.Errorf("HITL command subscription closed without a decision")
		}
		telemetry.AddSpanEvent(currentCtx, "hitl.delegation.wait_completed",
			attribute.String("request_id", checkpoint.RequestID),
			attribute.String("outcome", string(cmd.Type)),
			attribute.String("checkpoint_id", checkpoint.CheckpointID),
		)

		if cmd.Type == orchestration.CommandReject || cmd.Type == orchestration.CommandAbort {
			return &orchestration.OrchestratorResponse{
				RequestID: checkpoint.RequestID,
				Response:  fmt.Sprintf("HITL rejected: %s", cmd.Feedback),
			}, nil
		}

		if cmd.Type != orchestration.CommandApprove {
			return nil, &orchestration.ErrCheckpointCommandUnsupported{CommandType: cmd.Type}
		}
		if hitl.Resumer == nil {
			return nil, fmt.Errorf("HITL resume coordinator not configured")
		}
		// The command handler stores the approval before it notifies the request.
		// The coordinator claims that approval and persists the resume outcome.
		execution, err = hitl.Resumer.ResumeWithExecutor(currentCtx, checkpoint.CheckpointID,
			orchestration.ResumeExecutorFunc(func(resumeCtx context.Context, approved *orchestration.ExecutionCheckpoint) (*orchestration.ExecutionResult, error) {
				var resumeErr error
				var resumed *orchestration.ExecutionResult
				result, resumed, resumeErr = t.executeApprovedCheckpointResponse(resumeCtx, approved)
				return resumed, resumeErr
			}))
	}
	if err != nil {
		failureType := chatFailureType(err, "orchestration_failed")
		t.Logger.ErrorWithContext(currentCtx, "Query orchestration failed", map[string]any{
			"operation":   "process_query",
			"status":      "failure",
			"error_type":  failureType,
			"error":       "chat orchestration did not complete",
			"duration_ms": time.Since(startTime).Milliseconds(),
		})
		telemetry.RecordSpanError(currentCtx, errors.New(failureType))
		return nil, fmt.Errorf("orchestration failed: %w", err)
	}

	if result == nil || execution == nil || !execution.Success {
		return nil, errDevOpsExecution
	}
	if report.hold.Load() && report.modelSummary && (!report.accepted || result.Response != report.text) {
		return nil, errors.New("verified review answer was not accepted")
	}

	if sessionID != "" {
		assistantMetadata := map[string]interface{}{
			"request_id":  result.RequestID,
			"tools_used":  result.AgentsInvolved,
			"confidence":  result.Confidence,
			"duration_ms": time.Since(startTime).Milliseconds(),
			"source":      "agent_delegation",
		}
		if result.Clarification != nil {
			assistantMetadata["clarification"] = result.Clarification
		}
		if report.resumeID != "" {
			assistantMetadata[securityResumeMetadataKey] = report.resumeID
			assistantMetadata["review_resume_capability"] = report.resumeCapability
		}
		t.sessionStore.AddMessage(sessionID, Message{
			Role:      "assistant",
			Content:   result.Response,
			Timestamp: time.Now(),
			Metadata:  assistantMetadata,
		})
	}

	telemetry.AddSpanEvent(ctx, "agent_delegation.completed",
		attribute.String("request_id", result.RequestID),
		attribute.Int("tools_used", len(result.AgentsInvolved)),
		attribute.Float64("confidence", result.Confidence),
	)

	t.Logger.InfoWithContext(ctx, "Query completed", map[string]interface{}{
		"operation":   "process_query",
		"request_id":  result.RequestID,
		"tools_used":  len(result.AgentsInvolved),
		"confidence":  result.Confidence,
		"duration_ms": time.Since(startTime).Milliseconds(),
	})

	return result, nil
}

// registerCapabilities registers the agent's HTTP endpoints.
func (t *DevOpsChatAgent) registerCapabilities() {
	t.registerInvestigation()
	// Agent-as-Tool: Non-streaming query endpoint for agent-to-agent delegation.
	// Internal: false (omitted) so other agents' orchestrators can discover and call this.
	// Ref: AGENT_DEVELOPMENT_GUIDE.md §6 "When to Use Internal: false (Agent-as-Tool)"
	t.RegisterCapability(core.Capability{
		Name: "devops_operations",
		Description: "Handles Kubernetes and infrastructure operations end-to-end: from investigation and diagnostics " +
			"to remediation and verification. Delegate any DevOps task as a natural language request and receive " +
			"a synthesized response with findings, actions taken, and current state.",
		Endpoint:    "/query",
		Type:        core.CapabilityOrchestrator,
		InputTypes:  []string{"json"},
		OutputTypes: []string{"json"},
		Handler:     t.handleQuery,
		InputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{
					Name:        "query",
					Type:        "string",
					Example:     "Which pods in truvag3-examples are not Ready and what do their logs say?",
					Description: "Natural language DevOps or infrastructure question to delegate",
				},
			},
			OptionalFields: []core.FieldHint{
				{
					Name:        "session_id",
					Type:        "string",
					Example:     "sess_abc123",
					Description: "Session ID for conversational context (omit for stateless one-shot queries)",
				},
			},
		},
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "request_id", Type: "string", Description: "Unique identifier for this orchestration request"},
				{Name: "request", Type: "string", Description: "The original query that was submitted"},
				{Name: "response", Type: "string", Description: "AI-synthesized DevOps answer"},
				{Name: "tools_used", Type: "array", Description: "List of tool names invoked during orchestration"},
				{Name: "execution_time", Type: "string", Description: "Total request duration as a human-readable string"},
				{Name: "confidence", Type: "number", Description: "Response confidence score between 0.0 and 1.0"},
			},
			OptionalFields: []core.FieldHint{
				{Name: "metadata", Type: "object", Description: "Additional orchestration metadata"},
				{Name: "clarification", Type: "object", Description: "Missing input requested by this turn, when present."},
				{Name: "steps", Type: "array", Description: "Structured execution steps: tool name, instruction, response, success, duration, HITL metadata"},
				{Name: "usage", Type: "object", Description: "Total AI token consumption: prompt_tokens, completion_tokens, total_tokens"},
				{Name: "usage_by_phase", Type: "object", Description: "Token usage breakdown by orchestration phase: planning, synthesis, error_analysis, etc."},
			},
		},
	})

	// SSE streaming endpoint
	t.RegisterCapability(core.Capability{
		Name:        "chat_stream",
		Description: "SSE streaming chat endpoint for DevOps queries",
		Endpoint:    "/chat/stream",
		Handler:     NewSSEHandler(t).ServeHTTP,
		Internal:    true, // Don't include in orchestrator's tool catalog
	})

	// Session management endpoints
	t.RegisterCapability(core.Capability{
		Name:        "create_session",
		Description: "Create a new chat session",
		Endpoint:    "/chat/session",
		Handler:     t.handleCreateSession,
		Internal:    true,
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "session_id", Type: "string", Description: "Unique identifier for the created session"},
				{Name: "created_at", Type: "string", Description: "Session creation timestamp"},
				{Name: "expires_at", Type: "string", Description: "Session expiration timestamp"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name:        "get_session",
		Description: "Get session information",
		Endpoint:    "/chat/session/{id}",
		Handler:     t.handleGetSession,
		Internal:    true,
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "session_id", Type: "string", Description: "Session identifier"},
				{Name: "created_at", Type: "string", Description: "Session creation timestamp"},
				{Name: "updated_at", Type: "string", Description: "Last update timestamp"},
				{Name: "message_count", Type: "number", Description: "Number of messages in the session"},
			},
			OptionalFields: []core.FieldHint{
				{Name: "metadata", Type: "object", Description: "Session metadata"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name:        "get_history",
		Description: "Get conversation history for a session",
		Endpoint:    "/chat/session/{id}/history",
		Handler:     t.handleGetHistory,
		Internal:    true,
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "session_id", Type: "string", Description: "Session identifier"},
				{Name: "messages", Type: "array", Description: "Array of conversation messages with role, content, and timestamp"},
				{Name: "count", Type: "number", Description: "Number of messages returned"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name:        "list_sessions",
		Description: "List user's chat sessions",
		Endpoint:    "/chat/sessions",
		Handler:     t.handleListSessions,
		Internal:    true,
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "sessions", Type: "array", Description: "Array of session summary objects"},
				{Name: "total", Type: "number", Description: "Total number of sessions for the user"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name:        "update_title",
		Description: "Update session title",
		Endpoint:    "/chat/session/{id}/title",
		Handler:     t.handleUpdateTitle,
		Internal:    true,
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "ok", Type: "boolean", Description: "Whether the title was updated successfully"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name:        "delete_session",
		Description: "Delete a chat session",
		Endpoint:    "/chat/session/delete",
		Handler:     t.handleDeleteSession,
		Internal:    true,
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "ok", Type: "boolean", Description: "Whether the session was deleted successfully"},
			},
		},
	})

	// Health and discovery
	t.RegisterCapability(core.Capability{Name: "ready", Endpoint: "/ready", Handler: t.handleReady, Internal: true})
	t.RegisterCapability(core.Capability{
		Name:        "health",
		Description: "Health check with orchestrator status",
		Endpoint:    "/health",
		Handler:     t.handleHealth,
		Internal:    true,
	})

	t.RegisterCapability(core.Capability{
		Name:        "discover",
		Description: "Discover available tools",
		Endpoint:    "/discover",
		Handler:     t.handleDiscover,
		Internal:    true,
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "discovery_summary", Type: "object", Description: "Summary with total_components, tools count, agents count, and discovery_time (RFC3339)"},
				{Name: "tools", Type: "array", Description: "List of discovered tool ServiceInfo entries with id, name, type, address, port, capabilities"},
				{Name: "agents", Type: "array", Description: "List of discovered peer agent ServiceInfo entries (excludes self)"},
			},
		},
	})
}

// GetOrchestrator returns the orchestrator (for handlers that need it).
func (t *DevOpsChatAgent) GetOrchestrator() *orchestration.AIOrchestrator {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.orchestrator
}

// GetSessionStore returns the session store.
func (t *DevOpsChatAgent) GetSessionStore() *SessionStore {
	return t.sessionStore
}

// GetHITL returns the HITL infrastructure (nil if not enabled).
func (t *DevOpsChatAgent) GetHITL() *HITLInfrastructure {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.hitl
}

// RegisterHITLCapabilities registers HITL-specific endpoints using the framework's handler.
func (t *DevOpsChatAgent) RegisterHITLCapabilities(hitlHandler *orchestration.HITLHandler) {
	t.RegisterCapability(hitlWebhookCapability())
	// Custom SSE resume endpoint (returns SSE, not JSON)
	t.RegisterCapability(core.Capability{
		Name:        "hitl_resume_sse",
		Description: "Resume execution after approval (SSE)",
		Endpoint:    "/hitl/resume/{id}",
		Handler:     t.handleResumeSSE,
		Internal:    true,
	})

	// Auto-resume endpoint for expired_approved checkpoints (SSE)
	t.RegisterCapability(core.Capability{
		Name:        "hitl_auto_resume_sse",
		Description: "Auto-resume execution after expired_approved (SSE)",
		Endpoint:    "/hitl/auto-resume/{id}/stream",
		Handler:     t.handleAutoResumeSSE,
		Internal:    true,
	})

	// Standard HITL endpoints from the framework
	t.RegisterCapability(core.Capability{
		Name:        "hitl_command",
		Description: "Submit HITL command (approve/reject)",
		Endpoint:    "/hitl/command",
		Handler:     hitlHandler.HandleCommand,
		Internal:    true,
		// Output: orchestration.ResumeResult
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "checkpoint_id", Type: "string", Description: "Checkpoint identifier that was acted on"},
				{Name: "action", Type: "string", Description: "Command type that was processed (approve, reject, edit, abort, etc.)"},
				{Name: "should_resume", Type: "boolean", Description: "True if the caller should now POST /hitl/resume/{id} to continue execution"},
			},
			OptionalFields: []core.FieldHint{
				{Name: "modified_plan", Type: "object", Description: "Updated RoutingPlan if the human edited the plan; nil otherwise"},
				{Name: "skip_step", Type: "boolean", Description: "True if the current step should be skipped on resume"},
				{Name: "abort", Type: "boolean", Description: "True if the entire workflow was aborted"},
				{Name: "feedback", Type: "string", Description: "Optional human feedback text captured with the command"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name:        "hitl_checkpoints",
		Description: "List pending checkpoints",
		Endpoint:    "/hitl/checkpoints",
		Handler:     hitlHandler.HandleListCheckpoints,
		Internal:    true,
		// Output: orchestration.ListCheckpointsResponse
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "checkpoints", Type: "array", Description: "List of pending ExecutionCheckpoint objects with checkpoint_id, request_id, plan, current_step, completed_steps, resolved_parameters, created_at, expires_at, status"},
				{Name: "count", Type: "number", Description: "Number of checkpoints returned"},
				{Name: "limit", Type: "number", Description: "Page size that was applied (default 50)"},
				{Name: "offset", Type: "number", Description: "Pagination offset that was applied"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name:        "hitl_checkpoint",
		Description: "Get checkpoint by ID",
		Endpoint:    "/hitl/checkpoints/{id}",
		Handler:     hitlHandler.HandleGetCheckpoint,
		Internal:    true,
		// Output: orchestration.ExecutionCheckpoint
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "checkpoint_id", Type: "string", Description: "Unique checkpoint identifier"},
				{Name: "request_id", Type: "string", Description: "Request identifier that created this checkpoint"},
				{Name: "interrupt_point", Type: "string", Description: "Where in execution the interrupt occurred"},
				{Name: "decision", Type: "object", Description: "InterruptDecision: policy, reason, sensitive agents/capabilities that triggered the interrupt"},
				{Name: "plan", Type: "object", Description: "RoutingPlan being executed when the interrupt occurred"},
				{Name: "completed_steps", Type: "array", Description: "List of StepResult entries for already-executed steps"},
				{Name: "step_results", Type: "object", Description: "Map of step_id to StepResult for all steps seen so far"},
				{Name: "original_request", Type: "string", Description: "The original user request text"},
				{Name: "created_at", Type: "string", Description: "RFC3339 timestamp when the checkpoint was created"},
				{Name: "expires_at", Type: "string", Description: "RFC3339 timestamp when the checkpoint will auto-expire"},
				{Name: "status", Type: "string", Description: "Checkpoint status (pending, approved, rejected, expired, etc.)"},
			},
			OptionalFields: []core.FieldHint{
				{Name: "original_request_id", Type: "string", Description: "Preserved across HITL conversations — first request_id in the chain"},
				{Name: "original_trace_id", Type: "string", Description: "W3C trace ID from the creating span, for distributed trace correlation"},
				{Name: "original_span_id", Type: "string", Description: "W3C span ID from the creating span, paired with original_trace_id"},
				{Name: "agent_name", Type: "string", Description: "Name of the agent that owns this checkpoint"},
				{Name: "agent_address", Type: "string", Description: "HTTP base address of the agent, for direct command routing"},
				{Name: "current_step", Type: "object", Description: "The step that was about to execute when interrupted"},
				{Name: "current_step_result", Type: "object", Description: "Partial StepResult if the interrupt happened mid-step"},
				{Name: "resolved_parameters", Type: "object", Description: "Real (template-resolved) parameter values for step-level HITL visibility"},
				{Name: "user_context", Type: "object", Description: "Arbitrary context carried from the request"},
				{Name: "request_mode", Type: "string", Description: "Request submission mode: streaming or non_streaming (affects expiry behavior)"},
				{Name: "phase_number", Type: "number", Description: "Iterative planning phase number (for multi-phase plans resumed after HITL approval)"},
				{Name: "accumulated_results", Type: "object", Description: "Map of step_id to StepResult accumulated across prior phases of iterative planning"},
				{Name: "executed_step_ids", Type: "array", Description: "List of step IDs already executed across phases, used to avoid re-execution"},
				{Name: "continuation_note_checkpoint", Type: "string", Description: "Continuation note for iterative planning resume"},
			},
		},
	})
}
