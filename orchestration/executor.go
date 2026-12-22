package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

// contextKey is a custom type for context keys to avoid collisions
type executorContextKey string

// Context keys for step execution
const (
	// dependencyResultsKey stores results from dependent steps for template interpolation
	dependencyResultsKey executorContextKey = "dependency_results"
	// planContextKey stores the current routing plan for HITL checks
	planContextKey executorContextKey = "routing_plan"
	// resolvedParamsKey stores resolved parameters for HITL checkpoint visibility
	resolvedParamsKey executorContextKey = "resolved_params"
	// preResolvedParamsKey stores parameters from checkpoint during resume
	// These parameters were approved by the user and should be used directly
	preResolvedParamsKey executorContextKey = "pre_resolved_params"
	// preResolvedStepIDKey stores the step ID that pre-resolved params are for
	// Only the step with matching ID should use the pre-resolved params
	preResolvedStepIDKey executorContextKey = "pre_resolved_step_id"
)

// Pre-compiled regex patterns for template substitution (performance optimization)
// Compiling once at package level avoids repeated compilation overhead
var (
	// stepOutputTemplatePattern matches {{stepId.fieldPath}} for step output references
	// Examples: {{geocode.latitude}}, {{weather.data.temp}}, {{country-info.data.currency.code}}
	// Note: Step IDs can contain hyphens (e.g., country-info), so we use [\w-]+ for the step ID
	stepOutputTemplatePattern = regexp.MustCompile(`\{\{([\w-]+)\.([\w-]+(?:\.[\w-]+)*)\}\}`)
)

// CorrectionCallback is called when validation feedback is needed (Layer 3).
// It requests the LLM to correct parameters based on type error feedback.
type CorrectionCallback func(
	ctx context.Context,
	step RoutingStep,
	originalParams map[string]interface{},
	errorMessage string,
	schema *EnhancedCapability,
) (map[string]interface{}, error)

// SmartExecutor handles intelligent execution of routing plans
type SmartExecutor struct {
	credentials    *credentialPolicy
	catalog        *AgentCatalog
	httpClient     *http.Client
	maxConcurrency int
	semaphore      chan struct{}

	// Observability (follows framework design principles)
	logger core.Logger // For structured logging

	// Layer 3: Validation Feedback configuration
	correctionCallback        CorrectionCallback // Callback to request LLM parameter correction
	validationFeedbackEnabled bool               // Enable/disable validation feedback (default: true)
	maxValidationRetries      int                // Maximum validation correction attempts (default: 2)

	// Hybrid Parameter Resolution (Phase 4: Auto-wiring + Micro-resolution)
	// When enabled, uses intelligent parameter binding instead of brittle template substitution
	hybridResolver      *HybridResolver // Hybrid resolver for parameter binding
	useHybridResolution bool            // Enable hybrid resolution (default: true when resolver is set)

	// Layer 3: LLM-based Error Analysis
	// When enabled, uses LLM to analyze errors and determine if they can be fixed
	// with different parameters, subject to the tool's declared retry permission.
	errorAnalyzer *ErrorAnalyzer // LLM-based error analyzer

	// Layer 4: Contextual Re-Resolution for Semantic Retry
	// When ErrorAnalyzer says "cannot fix" but source data exists,
	// this component can compute derived values using full context.
	contextualReResolver             *ContextualReResolver
	maxSemanticRetries               int  // Default: 2
	semanticRetryForIndependentSteps bool // Default: true - enable Layer 4 for steps without dependencies

	// Step completion callback for async progress reporting (v1 addition)
	// Called after each step completes to enable per-tool progress reporting.
	onStepComplete StepCompleteCallback

	// Retry configuration
	maxAttempts      int                // Maximum number of retry attempts (default: 2)
	stepRetryBackoff core.BackoffConfig // Exponential backoff for step retries
	maxHintWait      time.Duration

	// HITL (Human-in-the-Loop) support
	// When set, enables human oversight before/after step execution.
	//
	// Design note: Executor checks controller != nil, not config.HITL.Enabled.
	// The presence of a controller indicates HITL is active. The orchestrator
	// is responsible for only setting the controller when HITL is enabled in config.
	// This avoids coupling executor to OrchestratorConfig.
	interruptController InterruptController

	// OAuth Bearer token for outbound HTTP requests (from OrchestratorConfig).
	// Per-request tokens from context (WithOAuthToken) take priority.
	// Uses atomic.Value for thread safety: SetOAuthToken() may be called at runtime
	// by the agent's token refresh goroutine while callComponentWithBody() reads
	// concurrently from request-handling goroutines.
	oauthToken atomic.Value // stores string

	// Propagated headers for outbound HTTP requests (from OrchestratorConfig).
	// Per-request headers from context (WithPropagatedHeaders) take priority on key conflict.
	// Uses atomic.Value for thread safety (same pattern as oauthToken).
	propagatedHeaders atomic.Value // stores map[string]string

	// Agent input transform (Phase 8): transform resolved parameter values before the HTTP call.
	// Default is identity (fidelity-first); an opt-in byte-budget guard or a custom transform
	// (redact/validate/enrich/trim) can replace it. Never an LLM distiller — see AgentInputProcessor.
	agentInputProcessor AgentInputProcessor

	// Extended timeout for orchestrator capabilities (agent-as-tool delegation).
	// Orchestrator steps may block on HITL approval (15+ min). The standard HTTP
	// client timeout is too short for these calls. When set, a per-request context
	// with this deadline is used instead of the shared httpClient.Timeout.
	// Wired from config.HITL.DefaultTimeout + config.ExecutionOptions.StepTimeout,
	// or overridden via SetOrchestratorStepTimeout.
	orchestratorStepTimeout time.Duration

	// Post-orchestrator plan refinement.
	// When set, triggers a focused LLM call after orchestrator steps complete
	// to decide whether dependent steps should be skipped/modified.
	planRefiner *PlanRefiner
}

// NewSmartExecutor creates a new smart executor
func NewSmartExecutor(catalog *AgentCatalog) *SmartExecutor {
	backoff := core.DefaultBackoffConfig()
	resolver := configEnvResolver{mode: EnvironmentCompatible, lookup: os.LookupEnv}
	// The standalone compatibility constructor retains its historical allowance
	// for zero/negative delays (which make timers fire immediately). Canonical
	// orchestrator configuration intentionally validates positive delays.
	if value, set, _ := resolver.duration("TRUVAG3_STEP_RETRY_INITIAL_DELAY", false); set {
		backoff.InitialDelay = value
	}
	if value, set, _ := resolver.duration("TRUVAG3_STEP_RETRY_MAX_DELAY", false); set {
		backoff.MaxDelay = value
	}
	maxHintWait, _, _ := resolver.duration("TRUVAG3_STEP_RETRY_MAX_HINT_WAIT", true)
	maxAttempts := 3
	if value, set, _ := resolver.integer("TRUVAG3_STEP_RETRY_MAX_ATTEMPTS", 1); set {
		maxAttempts = value
	}
	timeout := defaultOutboundHTTPTimeout
	if value, set, _ := resolver.duration("TRUVAG3_ORCHESTRATION_TIMEOUT", true); set {
		timeout = value
	}
	emitConfigFallbackMetrics(resolver.diagnostics)
	return newSmartExecutor(catalog, 5, timeout, maxAttempts, backoff, maxHintWait)
}

// NewSmartExecutorWithCredentials constructs a SmartExecutor with application-owned
// authorization on every business call. Invalid declarations fail construction.
func NewSmartExecutorWithCredentials(catalog *AgentCatalog, config CredentialConfig) (*SmartExecutor, error) {
	policy, err := newCredentialPolicy(config, nil)
	if err != nil {
		return nil, err
	}
	if catalog == nil {
		return nil, fmt.Errorf("%w: protected calls require an agent catalog", ErrInvalidOrchestratorConfig)
	}
	e := NewSmartExecutor(catalog)
	policy.timeout = e.httpClient.Timeout
	e.credentials = policy
	return e, nil
}

// newSmartExecutor is the environment-free construction primitive used by the
// orchestrator. NewSmartExecutor remains the process-global compatibility
// adapter for applications that construct the executor directly.
func newSmartExecutor(
	catalog *AgentCatalog,
	maxConcurrency int,
	timeout time.Duration,
	maxAttempts int,
	backoff core.BackoffConfig,
	maxHintWait time.Duration,
) *SmartExecutor {
	// NewAIOrchestrator remains source compatible with callers that pass a
	// partial config struct. Preserve the executor's historical defaults when
	// those legacy inputs omit fields; fully resolved canonical configs have
	// already been validated before reaching this constructor.
	if maxConcurrency <= 0 {
		maxConcurrency = 5
	}
	if timeout <= 0 {
		timeout = defaultOutboundHTTPTimeout
	}
	if maxAttempts < 1 {
		maxAttempts = 3
	}
	if maxHintWait <= 0 {
		maxHintWait = defaultStepRetryMaxHintWait
	}
	if backoff.InitialDelay == 0 && backoff.MaxDelay == 0 && backoff.BackoffFactor == 0 && !backoff.JitterEnabled {
		backoff = core.DefaultBackoffConfig()
	}

	// Create a traced HTTP client that automatically propagates trace context
	// to downstream services via W3C TraceContext headers.
	// This enables distributed tracing across the orchestration workflow.
	// Per FRAMEWORK_DESIGN_PRINCIPLES.md, orchestration is allowed to import telemetry.
	tracedClient := telemetry.NewTracedHTTPClient(nil)

	tracedClient.Timeout = timeout

	e := &SmartExecutor{
		catalog:        catalog,
		maxConcurrency: maxConcurrency,
		semaphore:      make(chan struct{}, maxConcurrency),
		httpClient:     tracedClient,
		// Layer 3: Validation Feedback defaults
		validationFeedbackEnabled: true, // Enable by default for production reliability
		maxValidationRetries:      2,    // Up to 2 correction attempts
		// Retry defaults. 3 attempts = initial + 2 retries, enough to ride out
		// brief upstream blips without burning the orchestration budget.
		maxAttempts:      maxAttempts,
		stepRetryBackoff: backoff,
		maxHintWait:      maxHintWait,
	}
	return e
}

// SetMaxAttempts configures the maximum number of retry attempts for step execution.
// Set to 1 to disable retries (useful for tests). Default is 3.
// Also overridable via TRUVAG3_STEP_RETRY_MAX_ATTEMPTS env var.
func (e *SmartExecutor) SetMaxAttempts(max int) {
	if max < 1 {
		max = 1
	}
	e.maxAttempts = max
}

// SetStepRetryBackoff configures the backoff strategy for step retries.
// Default is core.DefaultBackoffConfig() (500ms initial, 10s max, 2x factor, jitter enabled).
// Also overridable via TRUVAG3_STEP_RETRY_INITIAL_DELAY and TRUVAG3_STEP_RETRY_MAX_DELAY env vars.
func (e *SmartExecutor) SetStepRetryBackoff(config core.BackoffConfig) {
	e.stepRetryBackoff = config
}

// SetCorrectionCallback sets the callback for Layer 3 validation feedback.
// The callback is called when a type-related error is detected, requesting the LLM
// to correct the parameters based on error feedback.
func (e *SmartExecutor) SetCorrectionCallback(cb CorrectionCallback) {
	e.correctionCallback = cb
}

// SetValidationFeedback configures Layer 3 validation feedback behavior.
// enabled: Whether to attempt LLM correction on type errors
// maxRetries: Maximum number of correction attempts (default: 2)
func (e *SmartExecutor) SetValidationFeedback(enabled bool, maxRetries int) {
	e.validationFeedbackEnabled = enabled
	if maxRetries > 0 {
		e.maxValidationRetries = maxRetries
	}
}

// SetHybridResolver configures the hybrid parameter resolver.
// When set, the executor uses intelligent auto-wiring and optional LLM micro-resolution
// instead of brittle template substitution for parameter binding between steps.
// This significantly improves reliability of multi-step workflows.
func (e *SmartExecutor) SetHybridResolver(resolver *HybridResolver) {
	e.hybridResolver = resolver
	e.useHybridResolution = resolver != nil
	if e.logger != nil && resolver != nil {
		e.logger.Info("Hybrid parameter resolution enabled", map[string]interface{}{
			"operation": "hybrid_resolver_configured",
		})
	}
}

// EnableHybridResolution enables or disables hybrid parameter resolution.
// Use this to temporarily disable hybrid resolution without removing the resolver.
func (e *SmartExecutor) EnableHybridResolution(enabled bool) {
	e.useHybridResolution = enabled && e.hybridResolver != nil
}

// SetErrorAnalyzer configures the LLM-based error analyzer.
// When set, the executor uses LLM to analyze errors and determine if they can be
// fixed with different parameters. This replaces the need for tools to set Retryable flags.
// See PARAMETER_BINDING_FIX.md for the complete design rationale.
func (e *SmartExecutor) SetErrorAnalyzer(analyzer *ErrorAnalyzer) {
	e.errorAnalyzer = analyzer
	if e.logger != nil && analyzer != nil {
		e.logger.Info("LLM error analyzer enabled", map[string]interface{}{
			"operation": "error_analyzer_configured",
		})
	}
}

// SetLogger sets the logger provider (follows framework design principles)
// The component is always set to "framework/orchestration" to ensure proper log attribution
// regardless of which agent or tool is using the orchestration module.
func (e *SmartExecutor) SetLogger(logger core.Logger) {
	if logger == nil {
		e.logger = &core.NoOpLogger{}
	} else {
		if cal, ok := logger.(core.ComponentAwareLogger); ok {
			e.logger = cal.WithComponent("framework/orchestration")
		} else {
			e.logger = logger
		}
	}
	// Propagate logger to hybrid resolver if configured (it will apply its own WithComponent)
	if e.hybridResolver != nil {
		e.hybridResolver.SetLogger(logger)
	}
	// Propagate logger to error analyzer if configured
	if e.errorAnalyzer != nil {
		e.errorAnalyzer.SetLogger(logger)
	}
	// Propagate logger to contextual re-resolver if configured
	if e.contextualReResolver != nil {
		e.contextualReResolver.SetLogger(logger)
	}
	// Propagate the logger to the plan refiner when configured.
	if e.planRefiner != nil {
		e.planRefiner.SetLogger(logger)
	}
}

// SetContextualReResolver configures Layer 4 semantic retry.
// When set, the executor can re-resolve parameters after failures using full context.
// This complements ErrorAnalyzer by providing source data for computation.
func (e *SmartExecutor) SetContextualReResolver(resolver *ContextualReResolver) {
	e.contextualReResolver = resolver
	if e.logger != nil && resolver != nil {
		e.logger.Info("Contextual re-resolver enabled for semantic retries", map[string]interface{}{
			"operation": "contextual_re_resolver_configured",
		})
	}
}

// SetMaxSemanticRetries sets the maximum number of semantic retry attempts.
// Default is 2. These retries are separate from regular retry attempts.
func (e *SmartExecutor) SetMaxSemanticRetries(max int) {
	if max < 0 {
		max = 0
	}
	e.maxSemanticRetries = max
}

// SetSemanticRetryForIndependentSteps enables/disables semantic retry for steps
// without dependencies. When true (default), Layer 4 runs even when source data
// from previous steps is empty. Controlled by TRUVAG3_SEMANTIC_RETRY_INDEPENDENT_STEPS.
func (e *SmartExecutor) SetSemanticRetryForIndependentSteps(enabled bool) {
	e.semanticRetryForIndependentSteps = enabled
}

// SetOnStepComplete sets the callback for step completion notifications.
// Used by async task handlers to receive per-step progress updates.
// The callback is invoked after each step completes (success or failure).
func (e *SmartExecutor) SetOnStepComplete(cb StepCompleteCallback) {
	e.onStepComplete = cb
}

// SetInterruptController sets the HITL interrupt controller.
// When set, enables human oversight before/after step execution.
func (e *SmartExecutor) SetInterruptController(controller InterruptController) {
	e.interruptController = controller
}

// SetAgentInputProcessor configures the transform applied to resolved tool/agent input parameters
// before the HTTP call (Phase 8). This is a data-flow seam (redact/validate/enrich/trim), not a
// prompt trim — see AgentInputProcessor. Pass identityAgentInputProcessor{} to disable.
func (e *SmartExecutor) SetAgentInputProcessor(processor AgentInputProcessor) {
	e.agentInputProcessor = processor
}

// safeInvokeStepCallback invokes a step callback with panic protection.
// If the callback panics, the panic is recovered and logged, preventing
// user callback errors from crashing the executor goroutine.
func (e *SmartExecutor) safeInvokeStepCallback(ctx context.Context, cb StepCompleteCallback, stepIndex, totalSteps int, step RoutingStep, result StepResult) {
	if cb == nil {
		return
	}

	defer func() {
		if r := recover(); r != nil {
			if e.logger != nil {
				e.logger.ErrorWithContext(ctx, "Step callback panicked", map[string]interface{}{
					"request_id":  observationRequestID(ctx),
					"error_type":  "callback_panic",
					"error":       "step callback panicked",
					"operation":   "step_callback",
					"step_id":     step.StepID,
					"step_index":  stepIndex,
					"total_steps": totalSteps,
					"panic":       fmt.Sprintf("%v", r),
				})
			}
			// Continue execution - don't let callback panic affect the executor
		}
	}()

	cb(stepIndex, totalSteps, step, result)
}

// collectSourceDataFromDependencies converts step results to a flat source data map.
// This is the same logic used by HybridResolver.collectSourceData.
// Returns map[string]interface{} suitable for LLM context.
func (e *SmartExecutor) collectSourceDataFromDependencies(ctx context.Context, dependsOn []string) map[string]interface{} {
	sourceData := make(map[string]interface{})

	// Get step results from context (stored by buildStepContext)
	stepResults := e.collectDependencyResults(ctx, dependsOn)

	// Convert each step result to flat key-value pairs
	for sourceID, result := range stepResults {
		if result == nil || result.Response == "" || !result.Success {
			continue
		}

		var parsed map[string]interface{}
		if err := json.Unmarshal([]byte(result.Response), &parsed); err != nil {
			if e.logger != nil {
				e.logger.WarnWithContext(ctx, "Failed to parse step response for source data", map[string]interface{}{
					"operation":  "step_source_decode",
					"request_id": observationRequestID(ctx),
					"step_id":    result.StepID,
					"error":      err.Error(),
				})
			}
			continue
		}

		sourceData[sourceID] = deserializeStringValues(parsed)
	}

	return sourceData
}

// Execute runs a routing plan and collects agent responses.
// This method orchestrates the execution of all steps in the plan,
// respecting dependencies and running steps in parallel where possible.
// It includes panic recovery for each step to ensure resilience.
func (e *SmartExecutor) Execute(ctx context.Context, plan *RoutingPlan) (*ExecutionResult, error) {
	if e.credentials != nil && len(GetCompletedSteps(ctx)) != 0 {
		telemetry.RecordSpanError(ctx, ErrActionDenied)
		return nil, ErrActionDenied
	}
	return e.executePlan(ctx, plan)
}

// Only the phase coordinator may carry completed results across protected plans.
func (e *SmartExecutor) executePlan(ctx context.Context, plan *RoutingPlan) (*ExecutionResult, error) {
	var calls map[string]*credentialCall
	if e.credentials != nil {
		if e.unsupportedCredentialPath(ctx) {
			telemetry.RecordSpanError(ctx, ErrActionDenied)
			return nil, ErrActionDenied
		}
		ctx = withCredentialRun(ctx)
		ids := newCredentialCalls(len(plan.Steps))
		calls = make(map[string]*credentialCall, len(ids))
		for i, step := range plan.Steps {
			if step.StepID == "" || calls[step.StepID] != nil {
				telemetry.RecordSpanError(ctx, ErrActionDenied)
				return nil, ErrActionDenied
			}
			calls[step.StepID] = ids[i]
		}
	}
	startTime := time.Now()

	// Keep the existing baggage identity for result ownership.
	observationID := observationRequestID(ctx)
	var requestID string
	if baggage := telemetry.GetBaggage(ctx); baggage != nil {
		requestID = baggage["request_id"]
	}

	// Add span event for plan execution start
	telemetry.AddSpanEvent(ctx, "plan_execution_started",
		attribute.String("request_id", observationID),
		attribute.String("plan_id", plan.PlanID),
		attribute.Int("step_count", len(plan.Steps)),
	)

	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "Starting plan execution", map[string]interface{}{
			"request_id":      observationID,
			"operation":       "execute_plan",
			"plan_id":         plan.PlanID,
			"step_count":      len(plan.Steps),
			"max_concurrency": e.maxConcurrency,
		})
	}

	result := &ExecutionResult{
		PlanID:        plan.PlanID,
		Steps:         make([]StepResult, 0, len(plan.Steps)),
		Success:       true,
		TotalDuration: 0,
		Metadata:      make(map[string]interface{}),
	}

	// Create a map to store step results for dependency resolution
	stepResults := make(map[string]*StepResult)
	var resultsMutex sync.Mutex

	// Execute steps respecting dependencies
	executed := make(map[string]bool)

	// Pre-populate with completed steps from HITL checkpoint or iterative phases.
	// CRITICAL: Only mark steps as "executed" if they belong to the CURRENT plan.
	// Prior-phase steps are loaded into stepResults for template resolution but
	// must NOT be added to `executed` — otherwise the loop condition
	// `len(executed) < len(plan.Steps)` evaluates false and the phase is skipped.
	completedSteps := GetCompletedSteps(ctx)
	if completedSteps != nil {
		// Build lookup of step IDs in the current plan
		planStepIDs := make(map[string]bool, len(plan.Steps))
		for _, step := range plan.Steps {
			planStepIDs[step.StepID] = true
		}

		planRelevantCount := 0
		for _, stepID := range sortedCompletedStepIDs(completedSteps) {
			cachedResult := completedSteps[stepID]
			// Always make available for template resolution ({{step-N.response.data.field}})
			stepResults[stepID] = cachedResult

			if planStepIDs[stepID] {
				// A known terminal outcome in the saved plan must not be executed again.
				executed[stepID] = true
				result.Steps = append(result.Steps, *cachedResult)
				if !cachedResult.Success {
					result.Success = false
				}
				planRelevantCount++
				if e.logger != nil {
					operation := "application_resume_prepopulate"
					if _, hitlResume := IsResumeMode(ctx); hitlResume {
						operation = "hitl_resume_prepopulate"
					}
					e.logger.DebugWithContext(ctx, "Restored known step outcome", map[string]interface{}{
						"operation":  operation,
						"request_id": observationID,
						"plan_id":    plan.PlanID,
						"step_id":    stepID,
					})
				}
			} else if e.logger != nil {
				// Prior-phase step: available for template resolution only
				e.logger.DebugWithContext(ctx, "Completed step from prior phase (template resolution only)", map[string]interface{}{
					"operation":  "iterative_phase_context",
					"request_id": observationID,
					"plan_id":    plan.PlanID,
					"step_id":    stepID,
				})
			}
		}

		// Span event: pre-population summary
		telemetry.AddSpanEvent(ctx, "executor.prepopulation.summary",
			attribute.String("request_id", observationID),
			attribute.String("plan_id", plan.PlanID),
			attribute.Int("completed_steps_total", len(completedSteps)),
			attribute.Int("plan_relevant_count", planRelevantCount),
			attribute.Int("template_resolution_only", len(completedSteps)-planRelevantCount),
			attribute.Int("plan_steps_remaining", len(plan.Steps)-planRelevantCount),
		)

		if e.logger != nil {
			e.logger.InfoWithContext(ctx, "Executor pre-population complete", map[string]interface{}{
				"operation":                "executor_prepopulation",
				"request_id":               observationID,
				"plan_id":                  plan.PlanID,
				"completed_steps_total":    len(completedSteps),
				"plan_relevant_count":      planRelevantCount,
				"template_resolution_only": len(completedSteps) - planRelevantCount,
				"remaining_count":          len(plan.Steps) - planRelevantCount,
			})
		}
	}

	// Sub-phase detection: check if this phase has orchestrator steps with
	// dependent non-orchestrator steps.
	orchStepIDs, heldStepIDs, splitNeeded := e.requiresOrchestratorSplit(ctx, plan)
	refinementApplied := false

	if splitNeeded {
		if e.logger != nil {
			e.logger.InfoWithContext(ctx, "Orchestrator sub-phase split detected", map[string]interface{}{
				"operation":          "orchestrator_split_detected",
				"request_id":         observationID,
				"plan_id":            plan.PlanID,
				"orchestrator_steps": boolMapKeys(orchStepIDs),
				"held_steps":         boolMapKeys(heldStepIDs),
			})
		}
		telemetry.AddSpanEvent(ctx, "executor.orchestrator_split.detected",
			attribute.String("request_id", observationID),
			attribute.String("plan_id", plan.PlanID),
			attribute.Int("orchestrator_step_count", len(orchStepIDs)),
			attribute.Int("held_step_count", len(heldStepIDs)),
		)
		telemetry.Counter("orchestration.plan_refinement.total",
			"module", telemetry.ModuleOrchestration,
		)
	}

	for len(executed) < len(plan.Steps) {
		// Sweep for steps whose dependencies (explicit +
		// template-induced) failed in PRIOR iterations of this loop. Runs
		// sequentially before wg.Add — wg.Wait from the previous iteration
		// has already returned, so no goroutine is writing stepResults /
		// executed concurrently. Stable snapshot.
		//
		// Scope: this sweep catches cross-batch failures only. In-phase
		// races (step-A and step-B dispatched in the SAME readySteps batch,
		// step-B referencing step-A via template) are closed by dependency
		// validation at plan time (templates ⊆ depends_on for in-plan refs
		// forces serialization) and by the pre-dispatch unresolved-token guard.
		if skipped := e.skipStepsWithFailedDeps(ctx, plan, executed, stepResults, result, requestID); skipped > 0 {
			continue
		}

		// Evaluate the barrier before readiness: restored delegation outcomes can
		// satisfy it without a new batch. All previous batches have joined here.
		if splitNeeded && !refinementApplied {
			allOrchDone := true
			for orchID := range orchStepIDs {
				if !executed[orchID] {
					allOrchDone = false
					break
				}
			}

			if allOrchDone {
				if err := ctx.Err(); err != nil {
					return canceledExecutionSnapshot(ctx, result, startTime), err
				}
				// Collect orchestrator step results for the refinement prompt
				orchResults := make(map[string]*StepResult)
				resultsMutex.Lock()
				for orchID := range orchStepIDs {
					if r, ok := stepResults[orchID]; ok {
						orchResults[orchID] = r
					}
				}
				resultsMutex.Unlock()

				// Collect held steps not yet executed.
				// Prepopulation and joined batches leave no concurrent writers.
				var heldSteps []RoutingStep
				for _, step := range plan.Steps {
					if heldStepIDs[step.StepID] && !executed[step.StepID] {
						heldSteps = append(heldSteps, step)
					}
				}

				// Skip refinement if all orchestrator steps failed — no useful
				// sub-step data to inform decisions, and held steps will be
				// dependency-failed by the sweep on the next iteration.
				hasSuccessfulOrch := false
				for _, r := range orchResults {
					if r.Success {
						hasSuccessfulOrch = true
						break
					}
				}

				// Run refinement
				if e.planRefiner != nil && len(heldSteps) > 0 && hasSuccessfulOrch {
					refinementStart := time.Now()
					decisions, err := e.planRefiner.Refine(ctx, orchResults, heldSteps)
					refinementDuration := time.Since(refinementStart)

					telemetry.Histogram("orchestration.plan_refinement.duration_ms",
						float64(refinementDuration.Milliseconds()),
						"module", telemetry.ModuleOrchestration,
					)

					if err != nil {
						// Fail-open: execute all held steps unchanged
						if e.logger != nil {
							e.logger.WarnWithContext(ctx, "Plan refinement failed, executing held steps unchanged", map[string]interface{}{
								"operation":   "plan_refinement_fallback",
								"request_id":  observationID,
								"error":       err.Error(),
								"duration_ms": refinementDuration.Milliseconds(),
							})
						}
					} else {
						e.applyRefinementDecisions(ctx, plan, decisions, stepResults, executed, result, &resultsMutex, requestID)
					}
				}

				refinementApplied = true
				if err := ctx.Err(); err != nil {
					return canceledExecutionSnapshot(ctx, result, startTime), err
				}
				// Recheck completion and dependencies: refinement may have skipped
				// every held step or changed parameters before the next dispatch.
				continue
			}
		}

		// Find steps that can be executed (all dependencies met)
		readySteps := e.findReadySteps(ctx, plan, executed, stepResults)

		// Sub-phase gating: During Round 1, exclude held steps from dispatch.
		// Held steps wait until orchestrator steps complete and refinement runs.
		if splitNeeded && !refinementApplied {
			var ungated []RoutingStep
			for _, s := range readySteps {
				if !heldStepIDs[s.StepID] {
					ungated = append(ungated, s)
				}
			}
			readySteps = ungated
		}

		if len(readySteps) == 0 {
			if err := ctx.Err(); err != nil {
				return canceledExecutionSnapshot(ctx, result, startTime), err
			}
			// The top-of-iteration sweep (skipStepsWithFailedDeps)
			// has already marked any step with a failed explicit or
			// template-induced dependency as skipped. If we still reach here
			// with no ready steps, pending work cannot make progress. Previous
			// batches have joined; no running goroutine can release a dependency.
			return nil, fmt.Errorf("no executable steps found - check for circular dependencies")
		}

		if e.logger != nil {
			stepIDs := make([]string, len(readySteps))
			for i, step := range readySteps {
				stepIDs[i] = step.StepID
			}
			e.logger.DebugWithContext(ctx, "Executing steps in parallel", map[string]interface{}{
				"request_id":     observationID,
				"operation":      "parallel_execution",
				"plan_id":        plan.PlanID,
				"ready_steps":    stepIDs,
				"parallel_count": len(readySteps),
			})
		}

		// Execute ready steps in parallel
		var wg sync.WaitGroup
		for _, step := range readySteps {
			wg.Add(1)
			go func(s RoutingStep) {
				// Track when this step started for accurate timing
				stepStartTime := time.Now()

				// Acquire semaphore for concurrency control BEFORE setting up defer
				// This ensures the semaphore is always released even if panic occurs
				e.semaphore <- struct{}{}

				defer func() {
					// Always release semaphore first
					<-e.semaphore

					if r := recover(); r != nil {
						// Panic recovery mechanism for step execution.
						// Captures any panic that occurs during step execution and converts it
						// to a failed step result rather than crashing the entire workflow.
						// This ensures that one failing step doesn't break the entire execution.
						stackTrace := string(debug.Stack())
						errorMsg := fmt.Sprintf("step %s execution panic: %v", s.StepID, r)

						// Log panic with structured logging
						if e.logger != nil {
							e.logger.ErrorWithContext(ctx, "Step execution panicked", map[string]interface{}{
								"operation":  "step_execution_panic",
								"request_id": observationID,
								"error_type": "step_panic",
								"error":      "step execution panicked",
								"step_id":    s.StepID,
								"agent_name": s.AgentName,
								"panic":      fmt.Sprintf("%v", r),
								"stack":      string(stackTrace),
							})
						}

						// Store panic as a failed step result in the execution results.
						// Uses direct Lock/Unlock instead of defer to avoid potential deadlock
						// in nested defer statements during panic recovery.
						resultsMutex.Lock()

						panicResult := StepResult{
							StepID:    s.StepID,
							AgentName: s.AgentName,
							Namespace: s.Namespace,
							Success:   false,
							Error:     errorMsg,
							StartTime: stepStartTime, // Use the actual start time
							Duration:  time.Since(stepStartTime),
						}

						annotateStepExecution(&panicResult, requestID)
						stepResults[s.StepID] = &panicResult
						result.Steps = append(result.Steps, panicResult)
						executed[s.StepID] = true
						result.Success = false
						panicStepIndex := len(result.Steps) - 1 // Capture index while holding lock

						resultsMutex.Unlock() // Unlock immediately, no defer

						// Invoke step completion callbacks for panicked steps too.
						// This ensures UI receives step events even for failed steps,
						// keeping the progress panel count consistent with AgentsInvolved.
						e.safeInvokeStepCallback(ctx, e.onStepComplete, panicStepIndex, len(plan.Steps), s, panicResult)
						if ctxCallback := GetStepCallback(ctx); ctxCallback != nil {
							e.safeInvokeStepCallback(ctx, ctxCallback, panicStepIndex, len(plan.Steps), s, panicResult)
						}
					}
					wg.Done()
				}()

				// Build context for step execution.
				// Snapshot stepResults under lock so template interpolation reads a
				// stable dependency view while sibling goroutines keep executing.
				resultsMutex.Lock()
				stepResultsSnapshot := cloneStepResultsMap(stepResults)
				resultsMutex.Unlock()

				// Include plan in context for HITL checks.
				stepCtx := context.WithValue(ctx, planContextKey, plan)
				stepCtx, autoIncludes := e.buildStepContext(stepCtx, s, stepResultsSnapshot)

				// Execute the step
				if e.credentials != nil {
					stepCtx = context.WithValue(stepCtx, credentialCallKey{}, calls[s.StepID])
				}
				stepResult := e.executeStep(stepCtx, s)
				annotateStepExecution(&stepResult, requestID)

				// Persist template auto-include metadata for DAG visualization (Phase 12)
				if len(autoIncludes) > 0 {
					if stepResult.Metadata == nil {
						stepResult.Metadata = make(map[string]interface{})
					}
					stepResult.Metadata["template_auto_includes"] = autoIncludes
				}

				// Store result
				resultsMutex.Lock()
				stepResults[s.StepID] = &stepResult
				result.Steps = append(result.Steps, stepResult)
				executed[s.StepID] = true
				stepIndex := len(result.Steps) - 1 // Capture index while holding lock

				if !stepResult.Success {
					result.Success = false
				}
				resultsMutex.Unlock()

				// Invoke step completion callbacks (outside lock to avoid blocking)
				// This enables async task handlers to report per-tool progress.
				// Check both executor-level and context-level callbacks
				// Callbacks are wrapped with panic protection to prevent user callback
				// panics from crashing the executor goroutine.
				//
				// IMPORTANT: Skip callback for HITL-interrupted steps. When a step is
				// paused for human approval, it hasn't actually "failed" - it's just
				// waiting. Sending a failure callback would confuse the UI.
				isHITLInterrupt := stepResult.Metadata != nil && stepResult.Metadata["hitl_checkpoint"] != nil
				if isHITLInterrupt {
					if e.logger != nil {
						e.logger.DebugWithContext(ctx, "Skipping step callback for HITL-interrupted step", map[string]interface{}{
							"request_id":    observationID,
							"operation":     "hitl_step_callback_skip",
							"step_id":       s.StepID,
							"agent_name":    s.AgentName,
							"checkpoint_id": stepResult.Metadata["hitl_checkpoint_id"],
						})
					}
				} else {
					// Log callback invocation for debugging
					if e.logger != nil {
						hasExecutorCallback := e.onStepComplete != nil
						ctxCallback := GetStepCallback(ctx)
						hasCtxCallback := ctxCallback != nil
						e.logger.DebugWithContext(ctx, "Invoking step callbacks", map[string]interface{}{
							"request_id":            observationID,
							"operation":             "step_callback_invoke",
							"step_id":               s.StepID,
							"agent_name":            s.AgentName,
							"success":               stepResult.Success,
							"has_executor_callback": hasExecutorCallback,
							"has_context_callback":  hasCtxCallback,
						})
					}
					e.safeInvokeStepCallback(ctx, e.onStepComplete, stepIndex, len(plan.Steps), s, stepResult)
					// Also check for per-request callback from context
					if ctxCallback := GetStepCallback(ctx); ctxCallback != nil {
						e.safeInvokeStepCallback(ctx, ctxCallback, stepIndex, len(plan.Steps), s, stepResult)
					}
				}
			}(step)
		}

		// Wait for this batch to complete
		wg.Wait()

		// Join siblings before returning their evidence. Propagate the typed
		// refusal through the existing phase error path before any refinement,
		// correction or continuation can substitute another action.
		if e.credentials != nil {
			if err := credentialFailure(ctx); err != nil {
				result.Success = false
				result.TotalDuration = time.Since(startTime)
				result.Metadata["termination_reason"] = "protected_dispatch_stopped"
				result.Metadata["execution_error"] = err.Error()
				telemetry.RecordSpanError(ctx, err)
				return result, err
			}
		}

		completedSteps := len(executed)
		totalSteps := len(plan.Steps)

		// Span event: batch completion (visible in distributed traces)
		telemetry.AddSpanEvent(ctx, "executor.batch.completed",
			attribute.String("request_id", observationID),
			attribute.String("plan_id", plan.PlanID),
			attribute.Int("batch_size", len(readySteps)),
			attribute.Int("completed_steps", completedSteps),
			attribute.Int("total_steps", totalSteps),
			attribute.Float64("progress_percent", float64(completedSteps)/float64(totalSteps)*100),
		)

		if e.logger != nil {
			e.logger.DebugWithContext(ctx, "Execution batch completed", map[string]interface{}{
				"request_id":       observationID,
				"operation":        "batch_complete",
				"plan_id":          plan.PlanID,
				"completed_steps":  completedSteps,
				"total_steps":      totalSteps,
				"progress_percent": float64(completedSteps) / float64(totalSteps) * 100,
			})
		}

		// Check for HITL step-level interrupts
		// If any step in the batch was interrupted for human approval, propagate ErrInterrupted
		for _, stepResult := range result.Steps {
			if stepResult.Metadata != nil {
				if checkpoint, ok := stepResult.Metadata["hitl_checkpoint"].(*ExecutionCheckpoint); ok {
					// Collect completed steps (steps that finished successfully before the interrupt)
					completedStepResults := make([]StepResult, 0)
					for _, sr := range result.Steps {
						// Include only successful steps that are not the interrupted step
						if sr.Success && sr.StepID != stepResult.StepID {
							completedStepResults = append(completedStepResults, sr)
						}
					}

					// Update checkpoint with completed steps (if interrupt controller is available)
					if e.interruptController != nil && len(completedStepResults) > 0 &&
						!checkpointEnrichmentRequired(ctx) {
						if err := e.interruptController.UpdateCheckpointProgress(ctx, checkpoint.CheckpointID, completedStepResults); err != nil {
							if e.logger != nil {
								e.logger.WarnWithContext(ctx, "Failed to update checkpoint progress", map[string]interface{}{
									"request_id":      observationID,
									"operation":       "hitl_update_progress",
									"checkpoint_id":   checkpoint.CheckpointID,
									"completed_steps": len(completedStepResults),
									"error":           err.Error(),
								})
							}
							// Non-fatal: continue with interrupt even if update fails
						} else {
							// Update local checkpoint with completed steps for proper DAG visualization
							// (UpdateCheckpointProgress updates the store, but we need the local checkpoint
							// to have the data so it's included when storeExecutionAsync stores the execution)
							checkpoint.CompletedSteps = completedStepResults
							if checkpoint.StepResults == nil {
								checkpoint.StepResults = make(map[string]*StepResult)
							}
							for i := range completedStepResults {
								step := &completedStepResults[i]
								checkpoint.StepResults[step.StepID] = step
							}
						}
					} else if len(completedStepResults) > 0 {
						// The lifecycle coordinator will persist one authoritative
						// checkpoint. Keep current-batch progress local until then.
						checkpoint.CompletedSteps = completedStepResults
						if checkpoint.StepResults == nil {
							checkpoint.StepResults = make(map[string]*StepResult)
						}
						for i := range completedStepResults {
							step := &completedStepResults[i]
							checkpoint.StepResults[step.StepID] = step
						}
					}

					if e.logger != nil {
						e.logger.InfoWithContext(ctx, "Step-level HITL interrupt detected, returning ErrInterrupted", map[string]interface{}{
							"request_id":       observationID,
							"operation":        "hitl_step_interrupt_propagate",
							"checkpoint_id":    checkpoint.CheckpointID,
							"interrupted_step": stepResult.StepID,
							"completed_steps":  len(completedStepResults),
						})
					}

					// Add span event for step-level HITL propagation (visible in distributed traces)
					telemetry.AddSpanEvent(ctx, "hitl.step_interrupt.propagating",
						attribute.String("request_id", observationID),
						attribute.String("checkpoint_id", checkpoint.CheckpointID),
						attribute.String("interrupted_step", stepResult.StepID),
						attribute.String("interrupt_point", string(checkpoint.InterruptPoint)),
						attribute.Int("completed_steps", len(completedStepResults)),
						attribute.Int("total_steps", len(result.Steps)),
					)

					// Set span attributes for HITL context
					telemetry.SetSpanAttributes(ctx,
						attribute.Bool("hitl.interrupted", true),
						attribute.String("hitl.checkpoint_id", checkpoint.CheckpointID),
						attribute.String("hitl.interrupt_point", string(checkpoint.InterruptPoint)),
					)

					return nil, &ErrInterrupted{
						CheckpointID: checkpoint.CheckpointID,
						Checkpoint:   checkpoint,
					}
				}
			}
		}

		// Check for context cancellation
		select {
		case <-ctx.Done():
			return canceledExecutionSnapshot(ctx, result, startTime), ctx.Err()
		default:
		}
	}

	result.TotalDuration = time.Since(startTime)

	failedSteps := 0
	for _, step := range result.Steps {
		if !step.Success {
			failedSteps++
		}
	}

	// Add span event for plan execution completion
	telemetry.AddSpanEvent(ctx, "plan_execution_completed",
		attribute.String("request_id", observationID),
		attribute.String("plan_id", plan.PlanID),
		attribute.Bool("success", result.Success),
		attribute.Int("failed_steps", failedSteps),
		attribute.Int("total_steps", len(plan.Steps)),
		attribute.Int64("duration_ms", result.TotalDuration.Milliseconds()),
	)

	if e.logger != nil {
		e.logger.InfoWithContext(ctx, "Plan execution finished", map[string]interface{}{
			"request_id":   observationID,
			"operation":    "execute_plan_complete",
			"plan_id":      plan.PlanID,
			"success":      result.Success,
			"failed_steps": failedSteps,
			"total_steps":  len(plan.Steps),
			"duration_ms":  result.TotalDuration.Milliseconds(),
		})
	}

	return result, nil
}

// canceledExecutionSnapshot preserves facts already observed at an existing
// cancellation boundary. Execute calls it only between joined batches, so no
// executor worker can still append or mutate a step while the snapshot is made.
// Application-owned opaque metadata values retain their existing ownership;
// framework-owned mutable containers are copied without re-encoding payloads.
func canceledExecutionSnapshot(ctx context.Context, observed *ExecutionResult, startedAt time.Time) *ExecutionResult {
	snapshot := *observed
	snapshot.Success = false
	snapshot.TotalDuration = time.Since(startedAt)
	snapshot.Metadata = cloneInterfaceMap(observed.Metadata)
	if snapshot.Metadata == nil {
		snapshot.Metadata = make(map[string]interface{})
	}
	if err := ctx.Err(); err != nil {
		reason := "cancelled"
		if err == context.DeadlineExceeded {
			reason = "deadline"
		}
		snapshot.Metadata["termination_reason"] = reason
		snapshot.Metadata["execution_error"] = err.Error()
		if cause := context.Cause(ctx); cause != nil {
			snapshot.Metadata["context_cause"] = cause.Error()
		}
	}
	snapshot.Steps = make([]StepResult, len(observed.Steps))
	for index := range observed.Steps {
		snapshot.Steps[index] = cloneExecutionStepResult(observed.Steps[index])
	}
	return &snapshot
}

func cloneExecutionStepResult(source StepResult) StepResult {
	snapshot := source
	snapshot.Parameters = cloneInterfaceMap(source.Parameters)
	snapshot.Metadata = cloneInterfaceMap(source.Metadata)
	// These typed values are produced and owned by the executor, rather than
	// opaque application extensions. Their mutable containers need the same
	// isolation as the JSON-shaped maps copied above.
	if resolution, ok := source.Metadata["resolution"].(*ResolutionMetadata); ok && resolution != nil {
		copied := *resolution
		if resolution.Parameters != nil {
			copied.Parameters = make([]ParameterResolution, len(resolution.Parameters))
			for index, parameter := range resolution.Parameters {
				copied.Parameters[index] = parameter
				copied.Parameters[index].Value = cloneInterfaceValue(parameter.Value)
			}
		}
		if resolution.DependencyStepIDs != nil {
			copied.DependencyStepIDs = append(make([]string, 0, len(resolution.DependencyStepIDs)), resolution.DependencyStepIDs...)
		}
		snapshot.Metadata["resolution"] = &copied
	}
	if includes, ok := source.Metadata["template_auto_includes"].([]templateAutoInclude); ok && includes != nil {
		snapshot.Metadata["template_auto_includes"] = append(make([]templateAutoInclude, 0, len(includes)), includes...)
	}
	snapshot.ToolError = append(json.RawMessage(nil), source.ToolError...)
	if source.Dispatches != nil {
		snapshot.Dispatches = make([]StepDispatch, len(source.Dispatches))
		for index, dispatch := range source.Dispatches {
			snapshot.Dispatches[index] = dispatch
			snapshot.Dispatches[index].Parameters = cloneInterfaceMap(dispatch.Parameters)
		}
	}
	return snapshot
}

// skipStepsWithFailedDeps marks any pending step whose dependencies have
// failed (explicit depends_on OR template-induced via {{step-X...}} refs in
// parameters) as skipped. Returns the number of steps skipped in this sweep.
//
// A step with depends_on: [] but parameters like
// {"origin": "{{step-1.response.data.iata_code}}"} was previously treated as
// ready by findReadySteps and dispatched with a literal template if step-1
// had failed. This sweep catches that case and skips the step before
// findReadySteps gets a chance to run it.
//
// Bounded enum `blocking_reason` is attached to both span events and
// counter labels so operators can distinguish the two failure modes in
// Prometheus (values: "explicit_dep" | "template_induced").
func (e *SmartExecutor) skipStepsWithFailedDeps(
	ctx context.Context,
	plan *RoutingPlan,
	executed map[string]bool,
	stepResults map[string]*StepResult,
	result *ExecutionResult,
	requestID string,
) int {
	skipped := 0
	for _, step := range plan.Steps {
		if executed[step.StepID] {
			continue
		}

		// Collect dependency sources. Explicit deps take precedence for
		// blocking_reason: a step that both explicitly depends on step-A and
		// template-references step-A is reported as explicit_dep (more actionable).
		//
		// Template-induced set is the union of two sources:
		//   - refs actually present in step.Metadata["parameters"] (authoritative:
		//     these are what the runtime will try to resolve)
		//   - step.ImplicitDeps declarations (validated for newly planned work;
		//     legacy/resumed plans can contain stale or missing entries).
		// Including both retains fail-closed behavior for plans that bypass
		// current plan validation.
		explicitSet := make(map[string]struct{}, len(step.DependsOn))
		for _, d := range step.DependsOn {
			explicitSet[d] = struct{}{}
		}

		actualTemplateRefs := collectReferencedStepIDs(step.Metadata["parameters"])
		templateRefSet := make(map[string]struct{}, len(actualTemplateRefs))
		for id := range actualTemplateRefs {
			templateRefSet[id] = struct{}{}
		}
		for _, d := range step.ImplicitDeps {
			templateRefSet[d] = struct{}{}
		}

		// Collect ALL failed deps — not just the first. A single step can
		// template-reference many failed upstreams; the failure-pattern analyzer
		// needs every one to build an accurate causal window. failedDep (the
		// first we see) is retained for the operator-facing error message
		// and the blocking_reason classification; allFailedDeps feeds the analyzer.
		//
		// Seen-set dedupes across explicit + template sources so a dep that
		// happens to be in both DependsOn and a template ref doesn't get
		// double-counted.
		var failedDep, blockingReason string
		seenFailed := make(map[string]struct{})
		var allFailedDeps []string
		recordFailed := func(dep, reason string) {
			if _, dup := seenFailed[dep]; dup {
				return
			}
			seenFailed[dep] = struct{}{}
			allFailedDeps = append(allFailedDeps, dep)
			if blockingReason == "" {
				failedDep = dep
				blockingReason = reason
			}
		}
		// Explicit deps first — their reason wins when both sources flag the
		// same dep (see TestExecuteStep_ExplicitFailedDepTakesPrecedence).
		for _, dep := range step.DependsOn {
			if res, ok := stepResults[dep]; ok && !res.Success {
				recordFailed(dep, blockingReasonExplicit)
			}
		}
		// Then template-induced deps (skip if already caught as explicit —
		// seenFailed dedupe handles it, but skipping the lookup is a small
		// efficiency win).
		for dep := range templateRefSet {
			if _, isExplicit := explicitSet[dep]; isExplicit {
				continue
			}
			if res, ok := stepResults[dep]; ok && !res.Success {
				recordFailed(dep, blockingReasonTemplate)
			}
		}

		if blockingReason == "" {
			continue
		}

		// Sort allFailedDeps for deterministic prompt + log output. The
		// templateRefSet loop above iterates a map (random order in Go), so
		// without this sort the per-dep enumeration in the remediation note
		// and the "additional failed upstreams" list in the skip error
		// string would vary between runs. failedDep itself is left as-is
		// (the first one recorded, deterministic for explicit-dep failures
		// via DependsOn slice iteration).
		sort.Strings(allFailedDeps)

		// Trace the skip event (Pattern 6: request_id is the first attribute).
		telemetry.AddSpanEvent(ctx, "executor.step.skipped_dependency",
			attribute.String("request_id", requestID),
			attribute.String("plan_id", plan.PlanID),
			attribute.String("step_id", step.StepID),
			attribute.String("agent_name", step.AgentName),
			attribute.String("failed_dependency", failedDep),
			attribute.String("blocking_reason", blockingReason),
		)
		telemetry.Counter("orchestration.step.skipped",
			"reason", "failed_dependency",
			"blocking_reason", blockingReason,
			"module", telemetry.ModuleOrchestration,
		)
		if e.logger != nil {
			// INFO: skip is an expected execution outcome when a dep fails
			// (see logging guide §3 — recoverable doesn't apply, nothing needs recovery).
			e.logger.InfoWithContext(ctx, "Step skipped due to failed dependency", map[string]interface{}{
				"operation":       "step_skip",
				"request_id":      requestID,
				"step_id":         step.StepID,
				"agent_name":      step.AgentName,
				"failed_dep":      failedDep,
				"blocking_reason": blockingReason,
				"error_type":      "failed_dependency",
			})
		}

		// Cause 2c (optional detail): enumerate every failed upstream when
		// more than one fired. Operator/log readability only — remediation reads
		// the structured allFailedDeps from Metadata, not this string. The
		// first dependency stays at its original position so existing operator
		// templateInducedSkipErrorPrefix parser (used only when Metadata is
		// absent on replayed/legacy StepResults) keeps working unchanged.
		errMsg := "skipped due to failed dependency: " + failedDep
		if len(allFailedDeps) > 1 {
			errMsg = "skipped due to failed dependencies: " + strings.Join(allFailedDeps, ", ")
		}
		if blockingReason == blockingReasonTemplate {
			// For legacy/resumed plans a declaration may lack a template.
			// Retain fail-closed behavior without inventing a parameter reference.
			dependencyDetail := "implicit_deps declares " + failedDep + " but that step failed"
			if _, referenced := actualTemplateRefs[failedDep]; referenced {
				dependencyDetail = "parameter references {{" + failedDep + "...}} but that step failed"
			}
			// Error string is for user/operator-facing readability. The
			// structured signal consumed by remediation is on Metadata below —
			// keeping both in lock-step avoids string-coupling (prefix
			// remains useful for operator diagnostics only).
			errMsg = templateInducedSkipErrorPrefix + " " + failedDep +
				" (" + dependencyDetail + ")"
			if len(allFailedDeps) > 1 {
				// allFailedDeps is sorted, so failedDep may not be at
				// position 0 anymore. Filter it out instead of slicing
				// [1:] to ensure exactly one mention of failedDep in the
				// output.
				others := make([]string, 0, len(allFailedDeps)-1)
				for _, d := range allFailedDeps {
					if d != failedDep {
						others = append(others, d)
					}
				}
				errMsg = templateInducedSkipErrorPrefix + " " + failedDep +
					" (" + dependencyDetail + "; additional failed upstreams: " +
					strings.Join(others, ", ") + ")"
			}
		}
		// decideRemediation reads StepResult.Metadata["blocking_reason"] and
		// ["failed_dependency"] to decide whether to trigger remediation.
		// Stamping structured metadata here (instead of having remediation
		// reverse-parse the error string) keeps the detection stable across
		// future error-message edits.
		//
		// The failure-pattern analyzer additionally reads all_failed_dependencies — the full set of
		// failed upstreams referenced by this step's templates. Needed so
		// one skipped step carrying N template-referenced failures
		// contributes N causal data points to the pattern analyzer (not
		// just the first one). Stored as []string so JSON round-trips.
		skipMeta := map[string]interface{}{
			metaKeyBlockingReason:        blockingReason,
			metaKeyFailedDependency:      failedDep,
			metaKeyAllFailedDependencies: allFailedDeps,
		}
		if params, ok := step.Metadata["parameters"]; ok {
			// No payload was resolved or sent: keep the planned input distinct
			// from StepResult.Parameters, which records dispatched parameters.
			skipMeta["planned_parameters"] = params
		}
		capability, _ := step.Metadata["capability"].(string)
		now := time.Now()
		skippedResult := StepResult{
			StepID:      step.StepID,
			AgentName:   step.AgentName,
			Capability:  capability,
			Instruction: step.Instruction,
			Namespace:   step.Namespace,
			Success:     false,
			Skipped:     true,
			SkipReason:  errMsg,
			Error:       errMsg,
			StartTime:   now,
			EndTime:     now,
			Duration:    0,
			Metadata:    skipMeta,
		}
		annotateStepExecution(&skippedResult, requestID)
		stepResults[step.StepID] = &skippedResult
		result.Steps = append(result.Steps, skippedResult)
		skippedStepIndex := len(result.Steps) - 1
		executed[step.StepID] = true
		result.Success = false
		skipped++

		// Invoke step completion callbacks for skipped steps too.
		e.safeInvokeStepCallback(ctx, e.onStepComplete, skippedStepIndex, len(plan.Steps), step, skippedResult)
		if ctxCallback := GetStepCallback(ctx); ctxCallback != nil {
			e.safeInvokeStepCallback(ctx, ctxCallback, skippedStepIndex, len(plan.Steps), step, skippedResult)
		}
	}
	return skipped
}

// findReadySteps identifies steps that can be executed.
// A step is ready when all its dependencies have been successfully executed.
// This enables parallel execution of independent steps.
func (e *SmartExecutor) findReadySteps(ctx context.Context, plan *RoutingPlan, executed map[string]bool, results map[string]*StepResult) []RoutingStep {
	var ready []RoutingStep

	for _, step := range plan.Steps {
		if executed[step.StepID] {
			continue
		}

		// Check if all dependencies are satisfied
		allDepsReady := true
		blockedBy := ""
		blockReason := ""

		for _, dep := range step.DependsOn {
			if !executed[dep] {
				allDepsReady = false
				blockedBy = dep
				blockReason = "not_executed"
				break
			}
			// Check if dependency was successful
			if result, ok := results[dep]; ok && !result.Success {
				// Skip steps whose dependencies failed
				allDepsReady = false
				blockedBy = dep
				blockReason = "failed"
				break
			}
		}

		if allDepsReady {
			ready = append(ready, step)
			if e.logger != nil {
				e.logger.DebugWithContext(ctx, "Step ready for execution", map[string]interface{}{
					"request_id":   observationRequestID(ctx),
					"operation":    "dependency_resolution",
					"step_id":      step.StepID,
					"agent_name":   step.AgentName,
					"dependencies": step.DependsOn,
					"status":       "ready",
				})
			}
		} else if e.logger != nil {
			e.logger.DebugWithContext(ctx, "Step blocked by dependency", map[string]interface{}{
				"request_id":   observationRequestID(ctx),
				"operation":    "dependency_resolution",
				"step_id":      step.StepID,
				"agent_name":   step.AgentName,
				"blocked_by":   blockedBy,
				"block_reason": blockReason,
				"dependencies": step.DependsOn,
				"status":       "blocked",
			})
		}
	}

	return ready
}

// templateAutoInclude records a template source loaded outside depends_on.
// Declared prior-phase sources are valid inputs, not repaired planner mistakes.
type templateAutoInclude struct {
	ReferencedStep string `json:"referenced_step"`
	Template       string `json:"template"`
	Reason         string `json:"reason"`
}

// buildStepContext creates context with dependency results for template interpolation.
// Returns the augmented context and any auto-included dependencies (for metadata tracking).
func (e *SmartExecutor) buildStepContext(ctx context.Context, step RoutingStep, results map[string]*StepResult) (context.Context, []templateAutoInclude) {
	// Add dependency results to context for template interpolation
	// Results are wrapped in a "response" key to match template syntax: {{stepId.response.field}}
	// This enables templates like {{step-1.response.data.id}} to resolve correctly
	deps := make(map[string]map[string]interface{})
	for _, depID := range step.DependsOn {
		if result, ok := results[depID]; ok && result != nil && result.Success && !result.Skipped && result.Response != "" {
			// Parse the JSON response to enable field access in templates
			var parsed map[string]interface{}
			if err := json.Unmarshal([]byte(result.Response), &parsed); err != nil {
				// Log parsing failure - this could indicate a non-JSON response from a tool
				if e.logger != nil {
					e.logger.WarnWithContext(ctx, "Failed to parse dependency response as JSON for template interpolation", map[string]interface{}{
						"operation":    "dependency_decode",
						"request_id":   observationRequestID(ctx),
						"step_id":      step.StepID,
						"dependency":   depID,
						"error":        err.Error(),
						"response_len": len(result.Response),
					})
				}
				// Continue without this dependency - templates referencing it will be unresolved
			} else {
				// Fix double-serialization: deserialize embedded JSON strings before wrapping.
				// Without this, json.Marshal in downstream re-serialization adds escape characters.
				// See LARGE_RESULT_DATA_MANAGEMENT.md §4.6 for root cause analysis.
				if deserialized, ok := deserializeStringValues(parsed).(map[string]interface{}); ok {
					parsed = deserialized
				}
				// Wrap parsed response in "response" key to match template syntax
				// Template: {{stepId.response.field}} -> deps[stepId]["response"][field]
				deps[depID] = map[string]interface{}{"response": parsed}
			}
		}
	}

	// Fix 10A: Scan step parameters for {{step-N...}} template references that may
	// not be listed in depends_on (LLM sometimes generates templates without declaring
	// the dependency). Auto-include referenced step results so template interpolation
	// succeeds without relying on error-recovery layers.
	var autoIncludes []templateAutoInclude
	if params, ok := step.Metadata["parameters"].(map[string]interface{}); ok {
		requestID := observationRequestID(ctx)
		// Collect all template strings from parameters, recursing into arrays and nested maps.
		templateStrings := collectTemplateStrings(params)
		for _, strVal := range templateStrings {
			matches := stepOutputTemplatePattern.FindAllStringSubmatch(strVal, -1)
			for _, match := range matches {
				if len(match) < 2 {
					continue
				}
				referencedStepID := match[1]
				// Skip if already included via depends_on
				if _, exists := deps[referencedStepID]; exists {
					continue
				}
				// Auto-include the referenced step's result
				if result, ok := results[referencedStepID]; ok && result != nil && result.Success && !result.Skipped && result.Response != "" {
					var parsed map[string]interface{}
					if err := json.Unmarshal([]byte(result.Response), &parsed); err == nil {
						// Fix double-serialization (see §4.6)
						if deserialized, ok := deserializeStringValues(parsed).(map[string]interface{}); ok {
							parsed = deserialized
						}
						deps[referencedStepID] = map[string]interface{}{"response": parsed}
						reason := "undeclared_reference"
						if slices.Contains(step.ImplicitDeps, referencedStepID) {
							reason = "declared_prior_phase"
						}
						autoIncludes = append(autoIncludes, templateAutoInclude{
							ReferencedStep: referencedStepID,
							Template:       strVal,
							Reason:         reason,
						})
						if e.logger != nil {
							fields := map[string]interface{}{
								"operation":       "template_dependency_auto_include",
								"request_id":      requestID,
								"step_id":         step.StepID,
								"referenced_step": referencedStepID,
								"template":        strVal,
								"reason":          reason,
							}
							if reason == "declared_prior_phase" {
								e.logger.DebugWithContext(ctx, "Loaded declared prior-phase template source", fields)
							} else {
								e.logger.WarnWithContext(ctx, "Auto-included step for template resolution (missing from depends_on)", fields)
							}
						}
						telemetry.AddSpanEvent(ctx, "orchestration.template.dependency_inclusion",
							attribute.String("request_id", requestID),
							attribute.String("reason", reason),
							attribute.String("step_id", step.StepID),
							attribute.String("referenced_step", referencedStepID))
						telemetry.Counter("orchestration.template.dependency_inclusion",
							"reason", reason, "module", telemetry.ModuleOrchestration)
						// Preserve the legacy inclusion total and its existing labels.
						// It counts source loads, not planner errors.
						telemetry.Counter("orchestration.template.auto_dependency",
							"step_id", step.StepID,
							"referenced_step", referencedStepID,
							"module", telemetry.ModuleOrchestration,
						)
					}
				}
			}
		}
	}

	return context.WithValue(ctx, dependencyResultsKey, deps), autoIncludes
}

func cloneStepResultsMap(results map[string]*StepResult) map[string]*StepResult {
	if len(results) == 0 {
		return nil
	}
	cloned := make(map[string]*StepResult, len(results))
	for stepID, result := range results {
		cloned[stepID] = result
	}
	return cloned
}

// collectDependencyResults extracts step results from context for the specified dependency IDs.
// This is used by hybrid parameter resolution to get the actual responses from dependent steps.
func (e *SmartExecutor) collectDependencyResults(ctx context.Context, dependsOn []string) map[string]*StepResult {
	results := make(map[string]*StepResult)

	// Get the raw dependency results from context (stored by buildStepContext)
	depData, ok := ctx.Value(dependencyResultsKey).(map[string]map[string]interface{})
	if !ok || depData == nil {
		return results
	}

	// Convert the wrapped response format back to StepResult format
	// buildStepContext stores: deps[stepID] = {"response": parsedJSON}
	// We need to convert this back for the hybrid resolver
	for _, depID := range dependsOn {
		if stepData, exists := depData[depID]; exists {
			if responseData, hasResponse := stepData["response"].(map[string]interface{}); hasResponse {
				// Marshal the response back to JSON for the StepResult
				responseJSON, err := json.Marshal(responseData)
				if err != nil {
					if e.logger != nil {
						e.logger.WarnWithContext(ctx, "Failed to marshal dependency response", map[string]interface{}{
							"operation":  "dependency_encode",
							"request_id": observationRequestID(ctx),
							"dependency": depID,
							"error":      err.Error(),
						})
					}
					continue
				}
				results[depID] = &StepResult{
					StepID:   depID,
					Success:  true,
					Response: string(responseJSON),
				}
			}
		}
	}

	return results
}

// WithResolvedParams adds resolved parameters to the context for HITL checkpoint visibility.
// This allows the HITL controller to include actual parameter values in the checkpoint,
// so users can see real values (e.g., amount: 15000) instead of templates.
func WithResolvedParams(ctx context.Context, params map[string]interface{}) context.Context {
	return context.WithValue(ctx, resolvedParamsKey, params)
}

// GetResolvedParams retrieves resolved parameters from context.
// Returns nil if no resolved parameters are set.
func GetResolvedParams(ctx context.Context) map[string]interface{} {
	if params, ok := ctx.Value(resolvedParamsKey).(map[string]interface{}); ok {
		return params
	}
	return nil
}

// WithPreResolvedParams adds pre-resolved parameters to the context for HITL resume.
// When resuming from a checkpoint, these are the parameters that were approved by the user.
// The executor will use these directly instead of re-resolving from dependencies.
// IMPORTANT: stepID specifies which step these params are for - only that step should use them.
//
// Usage (in agent/orchestrator resume path):
//
//	if checkpoint.ResolvedParameters != nil && checkpoint.CurrentStep != nil {
//	    ctx = WithPreResolvedParams(ctx, checkpoint.ResolvedParameters, checkpoint.CurrentStep.StepID)
//	}
func WithPreResolvedParams(ctx context.Context, params map[string]interface{}, stepID string) context.Context {
	ctx = context.WithValue(ctx, preResolvedParamsKey, params)
	ctx = context.WithValue(ctx, preResolvedStepIDKey, stepID)
	return ctx
}

// GetPreResolvedParams retrieves pre-resolved parameters from context.
// Returns nil if no pre-resolved parameters are set (not resuming from checkpoint).
func GetPreResolvedParams(ctx context.Context) map[string]interface{} {
	if params, ok := ctx.Value(preResolvedParamsKey).(map[string]interface{}); ok {
		return params
	}
	return nil
}

// GetPreResolvedStepID retrieves the step ID that pre-resolved params are for.
// Returns empty string if not set.
func GetPreResolvedStepID(ctx context.Context) string {
	if stepID, ok := ctx.Value(preResolvedStepIDKey).(string); ok {
		return stepID
	}
	return ""
}

// interpolateParameters substitutes template placeholders in parameters with values from dependency results.
// Templates use the format {{stepId.fieldPath}} where:
// collectTemplateStrings recursively extracts all string values from a parameter map,
// descending into slices and nested maps. This ensures template references like
// {{step-N.response.data.field}} are found regardless of nesting depth — e.g. when
// they appear inside a JSON array parameter value.
func collectTemplateStrings(v interface{}) []string {
	switch val := v.(type) {
	case string:
		return []string{val}
	case map[string]interface{}:
		var out []string
		for _, item := range val {
			out = append(out, collectTemplateStrings(item)...)
		}
		return out
	case []interface{}:
		var out []string
		for _, item := range val {
			out = append(out, collectTemplateStrings(item)...)
		}
		return out
	default:
		return nil
	}
}

// frameworkMacroPattern matches tokens that LOOK LIKE attempts at the framework's
// {{step-N.response.data.FIELD}} template syntax — specifically any {{step-...}}
// token. Tool-specific syntaxes (Prometheus's {{now}} / {{now-7d}}, Go-template
// payloads, JIRA wiki macros, Helm values) deliberately do NOT start with
// "step-" and pass through both macro validation and the pre-dispatch guard.
//
// Rationale: the framework must not arbitrate tool-specific template syntax it
// does not understand (framework-is-domain-agnostic, FRAMEWORK_DESIGN_PRINCIPLES).
// A tool that declares literal {{xyz}} as part of its input contract is free to
// do so; the framework only polices attempts at ITS OWN template form. Malformed
// framework attempts ({{step-99}}, {{step-1.foo}}, {{step- bad}}) are caught;
// unrelated literals like {{now}} travel through to the tool verbatim.
var frameworkMacroPattern = regexp.MustCompile(`\{\{step-[^{}]*\}\}`)

// collectReferencedStepIDs walks the parameter tree via collectTemplateStrings
// and returns the unique set of step IDs referenced by {{stepId.fieldPath}}
// templates. Single shared implementation used by:
//   - validateDependencyConsistency to verify templates ⊆ depends_on ∪ implicit_deps
//   - skipStepsWithFailedDeps to treat template-induced deps with the same
//     weight as explicit ones
//
// Keeping one implementation means validation and runtime see the same set of
// references (closes Issue 11 for both surfaces).
func collectReferencedStepIDs(v interface{}) map[string]struct{} {
	out := make(map[string]struct{})
	if v == nil {
		return out
	}
	for _, strVal := range collectTemplateStrings(v) {
		for _, m := range stepOutputTemplatePattern.FindAllStringSubmatch(strVal, -1) {
			if len(m) >= 2 {
				out[m[1]] = struct{}{}
			}
		}
	}
	return out
}

// paramsContainUnresolvedFrameworkMacro reports whether any leaf string value
// in the parameter tree still contains a framework-form {{step-...}} token.
// Recurses through maps and slices the same way collectTemplateStrings does
// (keeps runtime interpolation and pre-dispatch checks in lock-step).
//
// Scope: only framework-form tokens count as "unresolved" here. Tool-specific
// syntaxes like Prometheus's {{now}} / {{now-7d}} or Helm values travel through
// untouched — they are the tool's contract, not the framework's.
//
// Used to decide whether to invoke the semantic-fallback resolver.
func paramsContainUnresolvedFrameworkMacro(v interface{}) bool {
	for _, s := range collectTemplateStrings(v) {
		if frameworkMacroPattern.MatchString(s) {
			return true
		}
	}
	return false
}

// findUnresolvedFrameworkMacros returns the list of framework-form {{step-...}}
// tokens remaining in the parameter tree. Used by the pre-dispatch guard to
// produce an actionable error message listing exactly which framework templates
// failed to resolve. Tool-specific {{...}} syntax (e.g. {{now}}) is excluded.
func findUnresolvedFrameworkMacros(v interface{}) []string {
	var out []string
	for _, s := range collectTemplateStrings(v) {
		out = append(out, frameworkMacroPattern.FindAllString(s, -1)...)
	}
	return out
}

// templateInducedSkipErrorPrefix is written on StepResult.Error
// when it skips a step because a template-referenced step failed. Retained for
// operator-facing readability; remediation detection does
// NOT depend on this string (see meta keys below) — string edits here do not
// break the remediation pipeline.
const templateInducedSkipErrorPrefix = "skipped due to failed template dependency:"

// Metadata keys stamped on StepResult.Metadata when a step is skipped.
// Remediation reads these keys so detection is structured,
// not string-parsed.
//
// Value invariants:
//   - blocking_reason ∈ {"explicit_dep", "template_induced"} (bounded enum,
//     matches the blocking_reason telemetry label on the skip counter).
//   - failed_dependency is the step id of the first failed upstream step.
//     Retained for back-compat + operator readability (it's what appears in
//     the skip error message). For pattern analysis, see
//     metaKeyAllFailedDependencies.
//   - all_failed_dependencies is the COMPLETE set of failed upstream steps
//     referenced by the skipped step's templates or ImplicitDeps. Required
//     because a single skipped step can reference N failed upstreams, and
//     the failure-pattern analyzer must see all N to build an accurate causal
//     window. Stored as []string so JSON round-trips cleanly.
const (
	metaKeyBlockingReason        = "blocking_reason"
	metaKeyFailedDependency      = "failed_dependency"
	metaKeyAllFailedDependencies = "all_failed_dependencies"
	blockingReasonTemplate       = "template_induced"
	blockingReasonExplicit       = "explicit_dep"
)

// TemplateInducedSkip describes one step skipped because an upstream
// template-referenced dependency failed. Used to build the remediation
// continuation note fed back to the planner.
type TemplateInducedSkip struct {
	StepID     string
	AgentName  string
	Capability string
	// FailedDep is the FIRST failed upstream step id (retained for
	// operator-facing readability — this is what appears in the skip error
	// message and the telemetry span event).
	FailedDep string
	// FailedDepError is the error message from FailedDep's prior result —
	// used to render one line per skip in the remediation note.
	FailedDepError string
	// FailedDeps is the COMPLETE set of failed upstream step ids referenced
	// by this skipped step's templates or ImplicitDeps. When a single step
	// templates N failed upstreams, FailedDep captures one of them;
	// FailedDeps captures all N. summarizeUpstreamFailurePattern
	// reads this slice to build an accurate causal window. Populated from
	// StepResult.Metadata["all_failed_dependencies"]; falls back to a
	// single-element slice containing FailedDep for legacy StepResults
	// (pre-plural-metadata).
	FailedDeps []string
	// FailedDepsErrors maps each step id in FailedDeps to its prior error
	// string (when priorResults is available). Layer 3 (Cause 2b): the
	// remediation continuation note iterates FailedDeps and renders each
	// dep's error via this map so the planner sees the full causal set,
	// not just the first failure. Nil-safe — missing entries render as
	// the dep id alone.
	FailedDepsErrors map[string]string
}

// collectTemplateInducedSkips scans a phase's StepResult list and returns one
// entry per step skipped because of a template-induced failed dependency. Used
// to decide whether remediation should be triggered
// and to build the planner-facing note.
//
// Detection is structured, not string-coupled: the skip sweep stamps
// metaKeyBlockingReason + metaKeyFailedDependency on StepResult.Metadata; this
// function reads those directly. The legacy string-prefix fallback exists so
// StepResults produced by older framework versions (or hand-constructed in
// tests / replay tools) still surface for remediation.
//
// The failed-dep error is resolved from priorResults when available so the
// planner sees the full upstream context, not just the skip shell.
func collectTemplateInducedSkips(
	phaseSteps []StepResult,
	priorResults map[string]*StepResult,
) []TemplateInducedSkip {
	var out []TemplateInducedSkip
	for _, s := range phaseSteps {
		if s.Success {
			continue
		}

		var failedDep string
		var allFailedDeps []string
		matched := false

		// When metadata is present it is AUTHORITATIVE — the string fallback
		// is consulted only when metadata is absent. This ensures a
		// StepResult whose metadata says blocking_reason=explicit_dep is
		// never reported as template-induced even if the error string
		// happens to look template-shaped.
		if metaReason, hasMeta := s.Metadata[metaKeyBlockingReason].(string); hasMeta {
			if metaReason == blockingReasonTemplate {
				matched = true
				if dep, ok := s.Metadata[metaKeyFailedDependency].(string); ok {
					failedDep = dep
				}
				// Plural key carries the full causal set. Go's JSON
				// unmarshal produces []interface{} for JSON arrays; tests
				// that build fixtures in-memory may pass []string directly.
				// Handle both.
				switch v := s.Metadata[metaKeyAllFailedDependencies].(type) {
				case []string:
					allFailedDeps = v
				case []interface{}:
					allFailedDeps = make([]string, 0, len(v))
					for _, e := range v {
						if dep, ok := e.(string); ok && dep != "" {
							allFailedDeps = append(allFailedDeps, dep)
						}
					}
				}
			}
		} else if strings.HasPrefix(s.Error, templateInducedSkipErrorPrefix) {
			// Legacy fallback for pre-structured-metadata StepResults
			// (replays / hand-constructed test fixtures / older data).
			matched = true
			tail := strings.TrimSpace(strings.TrimPrefix(s.Error, templateInducedSkipErrorPrefix))
			if idx := strings.IndexAny(tail, " \t"); idx > 0 {
				failedDep = tail[:idx]
			} else {
				failedDep = tail
			}
		}
		if !matched {
			continue
		}

		// If the plural list is absent, synthesize it from the singular
		// failedDep so downstream consumers can always treat FailedDeps as
		// the authoritative set.
		if len(allFailedDeps) == 0 && failedDep != "" {
			allFailedDeps = []string{failedDep}
		}

		skip := TemplateInducedSkip{
			StepID:     s.StepID,
			AgentName:  s.AgentName,
			Capability: s.Capability,
			FailedDep:  failedDep,
			FailedDeps: allFailedDeps,
		}
		if priorResults != nil {
			if skip.FailedDep != "" {
				if prior, ok := priorResults[skip.FailedDep]; ok && prior != nil {
					skip.FailedDepError = prior.Error
				}
			}
			// Layer 3: resolve per-dep errors for the FULL failed-dep set so
			// the remediation note can render every cause, not just the first.
			for _, dep := range skip.FailedDeps {
				prior, ok := priorResults[dep]
				if !ok || prior == nil || prior.Error == "" {
					continue
				}
				if skip.FailedDepsErrors == nil {
					skip.FailedDepsErrors = make(map[string]string, len(skip.FailedDeps))
				}
				skip.FailedDepsErrors[dep] = prior.Error
			}
		}
		out = append(out, skip)
	}
	return out
}

// ─── Upstream-failure-pattern analyzer ──────────────────────────────────────

// FailurePattern describes recurring characteristics across the set of failed
// upstream steps that caused the current phase's template-induced skips. It
// surfaces "upstream is persistently unavailable" evidence to the planner
// during remediation. A nil pattern means no strong signal —
// remediation note omits the summary (§4.5 slim).
type FailurePattern struct {
	// TotalFailed is the number of distinct failed upstream steps considered
	// (the skips' FailedDep set, deduplicated). Scoped to CAUSAL failures,
	// NOT the whole orchestration history.
	TotalFailed int
	// DominantCount is how many of TotalFailed share DominantErrorSample.
	DominantCount int
	// DominantAttribution is the "agent/capability" pair that a strict
	// majority of dominant-error failures targeted, or empty when the
	// failures spread across multiple attribution keys. Renderer surfaces
	// the multi-key case as "across multiple agents/capabilities" — a
	// stronger persistent-outage signal than a single-key failure. Falls
	// back to agent-only attribution when Capability is empty (e.g. resume
	// paths).
	DominantAttribution string
	// DominantErrorSample is the classification-length-capped error
	// signature. Renderer truncates further to the display-length cap
	// with trailing "…" for the prompt line.
	DominantErrorSample string
	// RetriesExhaustedOnAll is true when every failure consumed its full
	// retry budget as reported by StepResult.RetryExhausted. Read from the
	// authoritative executor bit rather than inferred from Attempts, which
	// doesn't know per-step budget (orchestrator capabilities cap at 1).
	RetriesExhaustedOnAll bool
	// AttributionKinds counts the distinct attribution keys ("agent" or
	// "agent/capability") among the dominant-error failures. Lets the
	// renderer distinguish three cases:
	//   - AttributionKinds >= 2 AND DominantAttribution == "" → genuine
	//     multi-agent outage (stronger persistent-outage signal — surface
	//     "across multiple agents/capabilities")
	//   - AttributionKinds == 1 AND DominantAttribution set → single-key
	//     attribution — surface "against <key>"
	//   - AttributionKinds == 0 → no attribution data (every failure had
	//     empty AgentName, e.g. resume paths) — emit no attribution phrase,
	//     neither "against X" nor "multi"
	AttributionKinds int
}

// FailurePatternConfig is the small value object threaded through
// decideRemediation so the decision layer stays free of the full
// *OrchestratorConfig. executePhaseLoop copies the three fields once per
// phase.
type FailurePatternConfig struct {
	// MinFailures is the minimum distinct failed-step count required to
	// treat the data as a pattern (default: 2).
	MinFailures int
	// SignatureLen caps error-signature length for CLASSIFICATION (default: 120).
	SignatureLen int
	// DisplayLen caps signature length in the RENDERED prompt line (default: 80).
	DisplayLen int
}

// summarizeUpstreamFailurePattern returns (pattern, rejectReason). Exactly
// one of (pattern != nil) or (rejectReason != "") is non-zero. Callers that
// want the pattern consume pattern; callers that want the DEBUG diagnostic
// consume rejectReason.
//
// Scoping: the analyzer considers ONLY the prior-phase steps named by the
// current skips' FailedDeps set — the FULL set of failed upstreams that
// caused remediation to fire. A single skipped step can reference N failed
// upstreams via templates; the skip sweep records all N on
// StepResult.Metadata[all_failed_dependencies] and collectTemplateInducedSkips
// surfaces them on TemplateInducedSkip.FailedDeps. Deduplicating the union
// across all skips gives the accurate causal window — what unrelated older
// failures or the flat allStepResults scan would miss.
//
// Strict majority: the dominant error must appear in strictly MORE than half
// of the failed steps. A 50/50 split returns nil with reason "no_majority_error".
//
// Thresholds come from FailurePatternConfig (env-overridable via
// TRUVAG3_FAILURE_PATTERN_* per FRAMEWORK_DESIGN_PRINCIPLES §5), not from
// package-level constants — keeps the helper pure and unit-testable.
func summarizeUpstreamFailurePattern(
	skips []TemplateInducedSkip,
	priorResults map[string]*StepResult,
	minFailures int,
	signatureLen int,
) (*FailurePattern, string) {
	// Build the causal window as the union of every skip's FailedDeps.
	// Dedupe: one upstream step may be referenced by multiple skips, and
	// a single skip's FailedDeps may list the same dep more than once if
	// the plan templated it in multiple param fields.
	seen := make(map[string]bool)
	var failedSteps []*StepResult
	for _, s := range skips {
		// Walk the full FailedDeps list when populated; fall back to the
		// singular FailedDep so this path still works for legacy/
		// hand-constructed skips that don't carry the plural field.
		deps := s.FailedDeps
		if len(deps) == 0 && s.FailedDep != "" {
			deps = []string{s.FailedDep}
		}
		for _, dep := range deps {
			if dep == "" || seen[dep] {
				continue
			}
			seen[dep] = true
			r, ok := priorResults[dep]
			if !ok || r == nil || r.Success {
				continue
			}
			failedSteps = append(failedSteps, r)
		}
	}
	if len(failedSteps) < minFailures {
		return nil, "insufficient_failures"
	}

	type tally struct {
		count int
		// Attribution keys: "agent/capability", falling back to just
		// "agent" when Capability is empty.
		attributions map[string]int
	}
	byErr := make(map[string]*tally)
	retriesExhausted := 0
	for _, r := range failedSteps {
		if r.RetryExhausted {
			retriesExhausted++
		}
		sig := firstLine(r.Error)
		if len(sig) > signatureLen {
			sig = sig[:signatureLen]
		}
		t := byErr[sig]
		if t == nil {
			t = &tally{attributions: make(map[string]int)}
			byErr[sig] = t
		}
		t.count++
		if r.AgentName != "" {
			key := r.AgentName
			if r.Capability != "" {
				key = r.AgentName + "/" + r.Capability
			}
			t.attributions[key]++
		}
	}

	failed := len(failedSteps)
	var dominantSig string
	var dominantT *tally
	for sig, t := range byErr {
		if dominantT == nil || t.count > dominantT.count {
			dominantSig, dominantT = sig, t
		}
	}
	// Strict majority: dominantCount*2 must STRICTLY exceed failed. The
	// comparison dominantCount*2 <= failed catches both equal-share (e.g.
	// 2/2 split on 4 failures) and minority-share cases.
	if dominantT.count*2 <= failed {
		return nil, "no_majority_error"
	}

	var dominantAttribution string
	var attrCount int
	for a, c := range dominantT.attributions {
		if c > attrCount {
			dominantAttribution, attrCount = a, c
		}
	}
	// Same strict-majority gate for attribution. When empty, renderer
	// appends "across multiple agents/capabilities" — a stronger signal
	// than a single-key failure.
	if attrCount*2 <= dominantT.count {
		dominantAttribution = ""
	}

	return &FailurePattern{
		TotalFailed:           failed,
		DominantCount:         dominantT.count,
		DominantAttribution:   dominantAttribution,
		DominantErrorSample:   dominantSig,
		RetriesExhaustedOnAll: retriesExhausted == failed,
		AttributionKinds:      len(dominantT.attributions),
	}, ""
}

// firstLine returns s up to the first newline, or s itself if none. Used by
// the pattern analyzer and the remediation-note renderer to keep multi-line
// upstream errors from unbalancing the continuation prompt.
func firstLine(s string) string {
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		return s[:nl]
	}
	return s
}

// truncateRunes returns s capped at maxBytes (with the ellipsis "…" appended)
// without splitting a UTF-8 codepoint. When the byte cap falls in the middle
// of a multi-byte codepoint, we back up to the previous rune boundary so the
// output is always valid UTF-8 — important because tool errors can contain
// non-ASCII content (locale-dependent error messages, JSON bodies with
// unicode strings) and a malformed-UTF-8 truncation could confuse the LLM
// or downstream log consumers. maxBytes <= 0 returns s unchanged.
func truncateRunes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	// Back up to the start of the rune containing byte index maxBytes.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// RemediationReason is a bounded-enum telemetry label describing why the
// gate did or didn't fire. Typed so tests and dashboards can reference named
// constants instead of stringly-typed matches.
type RemediationReason string

const (
	RemediationTriggered         RemediationReason = "triggered"
	RemediationAlreadyAttempted  RemediationReason = "already_attempted"
	RemediationIterativeDisabled RemediationReason = "iterative_disabled"
	RemediationMaxPhases         RemediationReason = "max_phases"
	RemediationMaxSteps          RemediationReason = "max_steps"
	RemediationNoTemplateSkips   RemediationReason = "no_template_skips"
)

// RemediationDecision is the outcome of the remediation gate, returned by
// decideRemediation so executePhaseLoop can apply the decision in one place
// and tests can exercise the gate without spinning up the full phase loop.
type RemediationDecision struct {
	// Trigger is true when executePhaseLoop should force another phase to
	// give the planner a chance to adapt to the upstream failure.
	Trigger bool
	// Note is the continuation note the next-phase planner will see. Empty
	// unless Trigger is true.
	Note string
	// SkipIDs carries the step IDs of the template-induced skips that drove
	// the decision. Populated so the executePhaseLoop emit site can stamp
	// telemetry without rescanning phaseResult.Steps — keeps the telemetry
	// invariant (emitted IDs = IDs the gate acted on) obvious from the code.
	SkipIDs []string
	// Reason describes why the gate did or did not fire. Bounded enum.
	Reason RemediationReason
	// Pattern carries upstream-failure-pattern analysis when the gate
	// fires. Nil when the analyzer didn't find a strong signal (insufficient
	// failures, mixed errors, 50/50 split). Exposed on the decision struct
	// so executePhaseLoop can stamp telemetry without recomputing.
	Pattern *FailurePattern
	// PatternRejectReason carries the analyzer's bounded-enum reason when
	// Pattern is nil but the gate fired anyway (e.g. gate saw one
	// template-induced skip — enough to trigger remediation but below
	// MinFailures for the pattern analyzer). Lets the DEBUG log report
	// "why didn't the pattern fire?" without recomputing.
	PatternRejectReason string
}

// SkipCount returns the number of template-induced skips recorded on the
// decision. Small convenience to avoid `len(d.SkipIDs)` at emit sites.
func (d RemediationDecision) SkipCount() int { return len(d.SkipIDs) }

// decideRemediation evaluates the remediation gate. Separating decision from application
// keeps the gate testable in isolation (no AI client, HTTP mocks, or phase-loop
// state required) and makes the reason the gate did-or-didn't fire observable
// via Reason for telemetry.
//
// Semantics:
//   - Fires at most once per orchestration (remediationAttempted guards).
//   - Requires iterative planning enabled (otherwise there is no "next phase"
//     to route the remediation into).
//   - Requires phase and step budget remaining.
//   - Requires at least one template-induced skip in the current phase.
//
// When the gate fires, the failure-pattern analyzer runs against
// the causal failed upstream steps and its result is carried on
// RemediationDecision.Pattern / .PatternRejectReason for the caller's
// telemetry + continuation-note rendering.
func decideRemediation(
	remediationAttempted, iterativeEnabled bool,
	phaseCount, maxPhases, totalSteps, maxTotalSteps int,
	phaseSteps []StepResult,
	priorResults map[string]*StepResult,
	patternCfg FailurePatternConfig,
) RemediationDecision {
	if remediationAttempted {
		return RemediationDecision{Reason: RemediationAlreadyAttempted}
	}
	if !iterativeEnabled {
		return RemediationDecision{Reason: RemediationIterativeDisabled}
	}
	if phaseCount >= maxPhases {
		return RemediationDecision{Reason: RemediationMaxPhases}
	}
	if totalSteps >= maxTotalSteps {
		return RemediationDecision{Reason: RemediationMaxSteps}
	}
	skips := collectTemplateInducedSkips(phaseSteps, priorResults)
	if len(skips) == 0 {
		return RemediationDecision{Reason: RemediationNoTemplateSkips}
	}
	skipIDs := make([]string, len(skips))
	for i, s := range skips {
		skipIDs[i] = s.StepID
	}
	pattern, rejectReason := summarizeUpstreamFailurePattern(
		skips, priorResults,
		patternCfg.MinFailures, patternCfg.SignatureLen,
	)
	return RemediationDecision{
		Trigger:             true,
		Note:                buildRemediationContinuationNote(skips, pattern, patternCfg.DisplayLen),
		SkipIDs:             skipIDs,
		Reason:              RemediationTriggered,
		Pattern:             pattern,
		PatternRejectReason: rejectReason,
	}
}

// buildRemediationContinuationNote renders the continuation note fed back
// to the planner when one or more steps were skipped because their upstream
// template-referenced dependencies failed. The note is intentionally slim per
// EFFECTIVE_PROMPTS_GUIDE §4.5 (continuations should get shorter, not longer),
// uses positive directives per §2.4, and is delimited by an
// <upstream_failures> XML wrapper per §2.10 / §8.5 check 8 so the planner
// reads it as one cohesive section nested inside the orchestrator's outer
// <previous_note> tag.
//
// The planner sees this in the continuation prompt and has two clean options:
//  1. Propose an alternative plan using different agents/capabilities.
//  2. Return a plan with terminal:true and steps:[] so the synthesizer tells
//     the user the upstream service is unavailable.
//
// Without this, a template-induced skip would be a dead-end termination — the user would
// never get an adaptive response to an upstream outage.
//
// When a non-nil pattern is supplied, the note embeds a one-line upstream-failure
// summary between the skip list and the (a)/(b) options so the LLM has
// concrete evidence to decide whether the outage is persistent (bias toward
// option b) vs transient (option a still worth trying).
//
// Prompt-injection note: FailedDepError is sourced from prior StepResult.Error
// which originates in the framework's own executor (HTTP error bodies, Go
// error strings). Tool errors may echo caller-controlled values. Truncated and single-lined so a
// verbose or noisy upstream cannot unbalance the continuation prompt.
func buildRemediationContinuationNote(
	skips []TemplateInducedSkip,
	pattern *FailurePattern,
	displayLen int,
) string {
	if len(skips) == 0 {
		return ""
	}
	// Wrap the note body in an <upstream_failures> XML tag per
	// EFFECTIVE_PROMPTS_GUIDE §2.10 (XML boundaries for every major section)
	// and §8.5 check 8. The opening/closing tags delimit the failure-context
	// block from surrounding continuation-prompt sections; the planner reads
	// it as one cohesive "what happened upstream + what to do" unit. Nested
	// inside the orchestrator's outer <previous_note> wrapper.
	var sb strings.Builder
	sb.WriteString("<upstream_failures>\n")
	sb.WriteString("Prior phase had step(s) skipped because their upstream dependencies failed. ")
	sb.WriteString("Details:\n")
	// errFor returns a single-line, length-bounded error string for a failed
	// upstream step, or "" if no error is recorded for that step. The 240-char
	// cap matches the existing single-dep limit and keeps the continuation
	// prompt size predictable when an upstream emits a verbose HTTP body.
	errFor := func(s TemplateInducedSkip, dep string) string {
		msg := s.FailedDepsErrors[dep]
		if msg == "" && dep == s.FailedDep {
			// Legacy fallback: pre-plural fixtures (and tests) only set
			// FailedDepError on the singular FailedDep.
			msg = s.FailedDepError
		}
		if msg == "" {
			return ""
		}
		return truncateRunes(firstLine(msg), 240)
	}
	for _, s := range skips {
		target := s.StepID
		if s.Capability != "" {
			target = fmt.Sprintf("%s (%s)", s.StepID, s.Capability)
		}
		// Layer 3 (Cause 2b): render every failed upstream, not just the first.
		// FailedDeps is the authoritative set; fall back to FailedDep for
		// hand-built fixtures that bypass collectTemplateInducedSkips.
		deps := s.FailedDeps
		if len(deps) == 0 && s.FailedDep != "" {
			deps = []string{s.FailedDep}
		}
		switch len(deps) {
		case 0:
			fmt.Fprintf(&sb, "- %s skipped because an upstream dependency failed\n", target)
		case 1:
			upstream := deps[0]
			if msg := errFor(s, deps[0]); msg != "" {
				upstream = fmt.Sprintf("%s failed: %s", deps[0], msg)
			}
			fmt.Fprintf(&sb, "- %s skipped because %s\n", target, upstream)
		default:
			fmt.Fprintf(&sb, "- %s skipped because the following upstream steps failed:\n", target)
			for _, dep := range deps {
				if msg := errFor(s, dep); msg != "" {
					fmt.Fprintf(&sb, "    - %s: %s\n", dep, msg)
				} else {
					fmt.Fprintf(&sb, "    - %s\n", dep)
				}
			}
		}
	}

	// Pattern summary. One line between the skip list and the (a)/(b)
	// options so the planner reads it right before deciding. Omitted when
	// pattern is nil so the note stays slim on the common case (single
	// failure, mixed errors, 50/50 split).
	if pattern != nil {
		sb.WriteString("Upstream failure pattern: ")
		fmt.Fprintf(&sb, "%d of %d prior steps failed",
			pattern.DominantCount, pattern.TotalFailed)
		if pattern.DominantAttribution != "" {
			// Single-key attribution — safe to name it. Granularity is
			// agent/capability so we don't overstate the blast radius on a
			// multi-capability agent.
			fmt.Fprintf(&sb, " against %s", pattern.DominantAttribution)
		} else if pattern.AttributionKinds >= 2 {
			// Genuine multi-key attribution (stronger persistent-outage
			// signal). Distinct from "no attribution data" — the zero-agent
			// case (AttributionKinds == 0) emits no attribution phrase at
			// all, avoiding a misleading "multi" claim.
			sb.WriteString(" across multiple agents/capabilities")
		}
		if pattern.DominantErrorSample != "" {
			display := truncateRunes(pattern.DominantErrorSample, displayLen)
			fmt.Fprintf(&sb, " with the same error (%q)", display)
		}
		if pattern.RetriesExhaustedOnAll {
			sb.WriteString(", retries exhausted")
		}
		sb.WriteString(".\n")
	}

	sb.WriteString("Propose a materially different approach. ")
	sb.WriteString("If no viable alternative exists, return `{\"terminal\": true, \"steps\": []}` so the user is told the upstream service is unavailable.")
	sb.WriteString("\n</upstream_failures>")
	return sb.String()
}

//   - stepId: The ID of a dependent step whose result should be used
//   - fieldPath: Dot-separated path to a field in the step's JSON response (e.g., "latitude" or "data.temp")
//
// Example: {"lat": "{{geocode.latitude}}"} becomes {"lat": 35.6762} after geocode step completes
func (e *SmartExecutor) interpolateParameters(
	ctx context.Context,
	params map[string]interface{},
	depResults map[string]map[string]interface{},
) map[string]interface{} {
	if params == nil {
		return nil
	}

	// INFO: Log the start of template interpolation with available context
	if e.logger != nil {
		availableSteps := getDepResultKeys(depResults)
		templateParams := make([]string, 0)
		for key, value := range params {
			if strVal, ok := value.(string); ok && stepOutputTemplatePattern.MatchString(strVal) {
				templateParams = append(templateParams, key)
			}
		}
		if len(templateParams) > 0 {
			e.logger.InfoWithContext(ctx, "Template interpolation starting", map[string]interface{}{
				"request_id":           observationRequestID(ctx),
				"operation":            "template_interpolation_start",
				"param_count":          len(params),
				"template_params":      templateParams,
				"available_dep_steps":  availableSteps,
				"available_step_count": len(availableSteps),
			})
		}
	}

	interpolated := make(map[string]interface{})
	for key, value := range params {
		interpolated[key] = e.interpolateValue(ctx, value, depResults)
	}

	return interpolated
}

// interpolateValue recursively interpolates templates in values.
// Handles strings, arrays, and nested maps to ensure templates are resolved
// at all levels of the parameter structure.
func (e *SmartExecutor) interpolateValue(ctx context.Context, value interface{}, depResults map[string]map[string]interface{}) interface{} {
	switch v := value.(type) {
	case string:
		// Direct string - substitute templates
		return e.substituteTemplates(ctx, v, depResults)

	case []interface{}:
		// Array - recursively interpolate each element
		result := make([]interface{}, len(v))
		for i, elem := range v {
			result[i] = e.interpolateValue(ctx, elem, depResults)
		}
		return result

	case map[string]interface{}:
		// Nested map - recursively interpolate each value
		result := make(map[string]interface{})
		for k, val := range v {
			result[k] = e.interpolateValue(ctx, val, depResults)
		}
		return result

	default:
		// Other types (numbers, bools, nil) - return as-is
		return value
	}
}

// substituteTemplates replaces template placeholders with actual values from step results.
// Supports patterns like {{stepId.field}} and {{stepId.nested.field}}.
// If the entire string is a single template that resolves to a non-string value (e.g., number),
// the actual type is preserved rather than converting to string.
//
// Template Resolution Rules:
//   - Templates referencing non-existent steps are left unchanged (logged as warning)
//   - Templates referencing non-existent fields are left unchanged (logged as warning)
//   - Numeric values (float64, int) are preserved when template is the entire string
//   - Complex types (maps, slices) are converted to string representation
func (e *SmartExecutor) substituteTemplates(
	ctx context.Context,
	template string,
	depResults map[string]map[string]interface{},
) interface{} {
	// Use pre-compiled regex for performance (avoids re-compilation on each call)
	matches := stepOutputTemplatePattern.FindAllStringSubmatch(template, -1)
	if len(matches) == 0 {
		return template // No templates found, return as-is
	}

	// INFO: Log template detection with original template and available dependencies
	if e.logger != nil {
		templateRefs := make([]string, len(matches))
		for i, m := range matches {
			templateRefs[i] = m[0]
		}
		e.logger.InfoWithContext(ctx, "Template substitution starting", map[string]interface{}{
			"request_id":      observationRequestID(ctx),
			"operation":       "template_substitution_start",
			"original_value":  template,
			"templates_found": templateRefs,
			"template_count":  len(matches),
			"available_steps": getDepResultKeys(depResults),
		})
	}

	// Special case: if the entire string is a single template, preserve the value's type
	// This allows numeric values to remain as numbers instead of being converted to strings
	// Critical for parameters like latitude/longitude that must be numbers, not strings
	if len(matches) == 1 && matches[0][0] == template {
		stepID := matches[0][1]
		fieldPath := matches[0][2]

		// Use case-insensitive lookup for step ID (LLMs sometimes use uppercase)
		stepData, actualStepID, stepExists := findStepDataCaseInsensitive(depResults, stepID)
		if !stepExists {
			// Step not found in dependencies - this is likely a configuration error
			if e.logger != nil {
				e.logger.WarnWithContext(ctx, "TEMPLATE RESOLUTION FAILED: Step not found", map[string]interface{}{
					"request_id":        observationRequestID(ctx),
					"operation":         "template_step_not_found",
					"template":          template,
					"requested_step_id": stepID,
					"available_steps":   getDepResultKeys(depResults),
					"resolution_status": "failed",
					"failure_reason":    "step_not_in_dependencies",
					"hint":              "Check if the step is in depends_on array and has completed successfully",
				})
			}
			return template
		}

		// INFO: Log if case normalization was applied
		if actualStepID != stepID && e.logger != nil {
			e.logger.InfoWithContext(ctx, "Template step ID normalized (case-insensitive)", map[string]interface{}{
				"request_id":         observationRequestID(ctx),
				"operation":          "case_normalization_applied",
				"original_step_id":   stepID,
				"normalized_step_id": actualStepID,
				"template":           template,
			})
		}

		// Normalize field path - add "response." prefix if missing (LLMs sometimes omit it)
		normalizedPath, pathNormalized := normalizeFieldPath(fieldPath)
		if pathNormalized && e.logger != nil {
			e.logger.InfoWithContext(ctx, "Template field path normalized (added response prefix)", map[string]interface{}{
				"request_id":      observationRequestID(ctx),
				"operation":       "path_normalization_applied",
				"original_path":   fieldPath,
				"normalized_path": normalizedPath,
				"template":        template,
			})
		}

		value := extractFieldValue(stepData, normalizedPath)
		if value == nil {
			// Field not found in step response - provide detailed debugging info
			if e.logger != nil {
				// Get a sample of the step data structure for debugging
				stepDataSample := describeStepDataStructure(stepData)
				e.logger.WarnWithContext(ctx, "TEMPLATE RESOLUTION FAILED: Field not found", map[string]interface{}{
					"request_id":          observationRequestID(ctx),
					"operation":           "template_field_not_found",
					"template":            template,
					"step_id":             actualStepID,
					"requested_path":      normalizedPath,
					"available_fields":    getFieldKeys(stepData),
					"step_data_structure": stepDataSample,
					"resolution_status":   "failed",
					"failure_reason":      "field_path_not_found",
					"hint":                "Check if the field path matches the actual response structure",
				})
			}
			return template
		}

		// INFO: Log successful resolution
		if e.logger != nil {
			e.logger.InfoWithContext(ctx, "TEMPLATE RESOLVED SUCCESSFULLY", map[string]interface{}{
				"request_id":        observationRequestID(ctx),
				"operation":         "template_resolution_success",
				"template":          template,
				"step_id":           actualStepID,
				"field_path":        normalizedPath,
				"resolved_value":    value,
				"resolved_type":     fmt.Sprintf("%T", value),
				"resolution_status": "success",
			})
		}

		// A whole-value reference is a typed binding, not string interpolation.
		// The schema-aware dispatch boundary decides compatibility before coercion.
		return cloneGeneratedValue(value)
	}

	// Multiple templates or template is part of a larger string - substitute as strings
	result := template
	resolvedCount := 0
	failedCount := 0

	for _, match := range matches {
		fullMatch := match[0]
		stepID := match[1]
		fieldPath := match[2]

		// Use case-insensitive lookup for step ID (LLMs sometimes use uppercase)
		stepData, actualStepID, stepExists := findStepDataCaseInsensitive(depResults, stepID)
		if !stepExists {
			failedCount++
			if e.logger != nil {
				e.logger.WarnWithContext(ctx, "TEMPLATE RESOLUTION FAILED: Step not found (multi-template)", map[string]interface{}{
					"request_id":        observationRequestID(ctx),
					"operation":         "template_step_not_found",
					"template":          fullMatch,
					"requested_step_id": stepID,
					"available_steps":   getDepResultKeys(depResults),
					"resolution_status": "failed",
				})
			}
			continue // Leave template unresolved
		}

		// Log if case normalization was applied
		if actualStepID != stepID && e.logger != nil {
			e.logger.InfoWithContext(ctx, "Template step ID normalized (case-insensitive)", map[string]interface{}{
				"request_id":         observationRequestID(ctx),
				"operation":          "case_normalization_applied",
				"original_step_id":   stepID,
				"normalized_step_id": actualStepID,
				"template":           fullMatch,
			})
		}

		// Normalize field path - add "response." prefix if missing
		normalizedPath, pathNormalized := normalizeFieldPath(fieldPath)
		if pathNormalized && e.logger != nil {
			e.logger.InfoWithContext(ctx, "Template field path normalized (added response prefix)", map[string]interface{}{
				"request_id":      observationRequestID(ctx),
				"operation":       "path_normalization_applied",
				"original_path":   fieldPath,
				"normalized_path": normalizedPath,
				"template":        fullMatch,
			})
		}

		value := extractFieldValue(stepData, normalizedPath)
		if value != nil {
			resolvedCount++
			resolvedStr := fmt.Sprintf("%v", value)
			result = strings.Replace(result, fullMatch, resolvedStr, 1)

			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "TEMPLATE RESOLVED SUCCESSFULLY (multi-template)", map[string]interface{}{
					"request_id":        observationRequestID(ctx),
					"operation":         "template_resolution_success",
					"template":          fullMatch,
					"step_id":           actualStepID,
					"field_path":        normalizedPath,
					"resolved_value":    resolvedStr,
					"resolution_status": "success",
				})
			}
		} else {
			failedCount++
			if e.logger != nil {
				e.logger.WarnWithContext(ctx, "TEMPLATE RESOLUTION FAILED: Field not found (multi-template)", map[string]interface{}{
					"request_id":        observationRequestID(ctx),
					"operation":         "template_field_not_found",
					"template":          fullMatch,
					"step_id":           actualStepID,
					"field_path":        normalizedPath,
					"available_fields":  getFieldKeys(stepData),
					"resolution_status": "failed",
				})
			}
		}
	}

	// INFO: Log final substitution summary
	if e.logger != nil {
		e.logger.InfoWithContext(ctx, "Template substitution completed", map[string]interface{}{
			"request_id":      observationRequestID(ctx),
			"operation":       "template_substitution_complete",
			"original_value":  template,
			"final_value":     result,
			"total_templates": len(matches),
			"resolved_count":  resolvedCount,
			"failed_count":    failedCount,
			"all_resolved":    failedCount == 0,
		})
	}

	return result
}

// resolveUnresolvedTemplatesWithLLM resolves parameters that still contain unresolved {{...}} templates
// using LLM semantic inference. This handles cases where template path doesn't exist in source data.
// Example: {{step-2.response.data.country.currency}} fails when geocoding returns country:"France"
// (a string) instead of country:{currency:"EUR"}. The LLM can infer "EUR" from "France".
func (e *SmartExecutor) resolveUnresolvedTemplatesWithLLM(
	ctx context.Context,
	params map[string]interface{},
	depResults map[string]map[string]interface{},
	stepID string,
) map[string]interface{} {
	if params == nil || e.hybridResolver == nil {
		return params
	}
	result := cloneParameterMap(params)
	for name, value := range result {
		result[name] = e.resolveScopedTemplateValue(ctx, value, name, depResults, stepID)
	}
	return result
}

// getDepResultKeys returns the step IDs available in dependency results (for logging)
func getDepResultKeys(m map[string]map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// getFieldKeys returns the field names available in a step result (for logging)
func getFieldKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// describeStepDataStructure returns a string description of the step data structure for debugging.
// This helps developers understand what fields are actually available when template resolution fails.
// Example output: "response{data{lat,lon,location}}"
func describeStepDataStructure(data map[string]interface{}) string {
	if data == nil {
		return "nil"
	}
	return describeMapStructure(data, 0)
}

// describeMapStructure recursively describes a map structure up to 3 levels deep
func describeMapStructure(m map[string]interface{}, depth int) string {
	if depth > 3 {
		return "..."
	}

	keys := make([]string, 0, len(m))
	for k, v := range m {
		if nested, ok := v.(map[string]interface{}); ok {
			keys = append(keys, k+"{"+describeMapStructure(nested, depth+1)+"}")
		} else {
			keys = append(keys, k)
		}
	}
	return strings.Join(keys, ",")
}

// extractFieldValue extracts a value from a nested map using a dot-separated path.
// For example, extractFieldValue(data, "location.lat") returns data["location"]["lat"]
// Supports array indexing: extractFieldValue(data, "samples.0.value") returns data["samples"][0]["value"]
func extractFieldValue(data map[string]interface{}, fieldPath string) interface{} {
	parts := strings.Split(fieldPath, ".")
	current := interface{}(data)

	for _, part := range parts {
		switch v := current.(type) {
		case map[string]interface{}:
			current = v[part]
		case []interface{}:
			idx, err := strconv.Atoi(part)
			if err != nil || idx < 0 || idx >= len(v) {
				return nil
			}
			current = v[idx]
		default:
			return nil
		}
	}

	return current
}

// findStepDataCaseInsensitive finds step data using case-insensitive lookup.
// LLMs sometimes generate uppercase step IDs (e.g., "COUNTRY-INFO" instead of "country-info").
// This function tries exact match first, then falls back to case-insensitive match.
// Returns the step data and the actual key that matched (for logging).
func findStepDataCaseInsensitive(depResults map[string]map[string]interface{}, stepID string) (map[string]interface{}, string, bool) {
	// Try exact match first
	if data, exists := depResults[stepID]; exists {
		return data, stepID, true
	}

	// Try case-insensitive match
	lowerStepID := strings.ToLower(stepID)
	for key, data := range depResults {
		if strings.ToLower(key) == lowerStepID {
			return data, key, true
		}
	}

	return nil, "", false
}

// normalizeFieldPath ensures the field path starts with "response." if it doesn't already.
// LLMs sometimes omit the "response" prefix (e.g., "data.currency" instead of "response.data.currency").
// The executor wraps step results in {"response": ...}, so we need to add the prefix.
// Returns the normalized path and whether normalization was applied.
func normalizeFieldPath(fieldPath string) (string, bool) {
	// If path already starts with "response.", no change needed
	if strings.HasPrefix(strings.ToLower(fieldPath), "response.") {
		return fieldPath, false
	}

	// Add "response." prefix
	return "response." + fieldPath, true
}

// executeStep executes a single routing step
func (e *SmartExecutor) executeStep(ctx context.Context, step RoutingStep) StepResult {
	startTime := time.Now()

	requestID := observationRequestID(ctx)
	// Per-step span for the executor — bridges the gap in Jaeger between the
	// phase span and the tool's HTTP server span. Span name includes the
	// step_id so each step shows up distinctly in the flame graph.
	stepCtx, endStepSpan := telemetry.StartChildSpan(ctx, "orchestrator.step."+step.StepID,
		attribute.String("step_id", step.StepID),
		attribute.String("step.agent_name", step.AgentName),
		attribute.String("step.namespace", step.Namespace),
	)
	if cap, ok := step.Metadata["capability"].(string); ok && cap != "" {
		telemetry.SetSpanAttributes(stepCtx, attribute.String("step.capability", cap))
	}
	ctx = stepCtx

	// Add span event for step execution start
	telemetry.AddSpanEvent(ctx, "step_execution_started",
		attribute.String("request_id", requestID),
		attribute.String("step_id", step.StepID),
		attribute.String("agent_name", step.AgentName),
	)

	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "Starting step execution", map[string]interface{}{
			"request_id": requestID,
			"operation":  "step_execution_start",
			"step_id":    step.StepID,
			"agent_name": step.AgentName,
		})
	}

	result := StepResult{
		StepID:      step.StepID,
		AgentName:   step.AgentName,
		Namespace:   step.Namespace,
		Instruction: step.Instruction,
		StartTime:   startTime,
		Attempts:    0,
	}

	// Stamp final outcome on the step span just before it ends. result is
	// populated by the body below; closure captures by reference. End covers
	// every return path — including the early returns for missing agents.
	defer func() {
		telemetry.SetSpanAttributes(ctx,
			attribute.Bool("step.success", result.Success),
			attribute.Int("step.attempts", result.Attempts),
			attribute.Int("step.dispatch_count", result.DispatchCount),
			attribute.Int64("step.duration_ms", time.Since(startTime).Milliseconds()),
		)
		if !result.Success && result.Error != "" {
			telemetry.SetSpanAttributes(ctx, attribute.String("step.error", result.Error))
		}
		endStepSpan()
	}()

	capability, capabilityErr := stepCapabilityName(step)
	if capabilityErr != nil {
		telemetry.RecordSpanError(ctx, capabilityErr)
		if e.logger != nil {
			fields := map[string]interface{}{
				"step_id":    step.StepID,
				"agent_name": step.AgentName,
				"operation":  "step_validation",
				"error":      capabilityErr.Error(),
			}
			if requestID != "" {
				fields["request_id"] = requestID
			}
			e.logger.WarnWithContext(ctx, "Step capability metadata rejected", fields)
		}
		result.Error = capabilityErr.Error()
		result.EndTime = time.Now()
		result.Duration = time.Since(startTime)
		return result
	}
	result.Capability = capability
	var call *credentialCall
	if e.credentials != nil {
		call, _ = ctx.Value(credentialCallKey{}).(*credentialCall)
		err := credentialStop(ctx)
		if call == nil || e.unsupportedCredentialPath(ctx) {
			err = ErrActionDenied
		}
		if err != nil {
			result.Error = stopCredentials(ctx, err).Error()
			telemetry.RecordSpanError(ctx, err)
			result.EndTime = time.Now()
			result.Duration = time.Since(startTime)
			return result
		}
		call.operation = step.AgentName + "." + capability
	}

	// =========================================================================
	// PHASE 1: Agent Discovery (before HITL to ensure valid agent)
	// =========================================================================
	// Get agent info from catalog FIRST - no point asking for approval if agent doesn't exist
	agentInfo := e.findAgentByName(step.AgentName)
	if agentInfo == nil {
		err := fmt.Errorf("agent %s not found in catalog", step.AgentName)
		telemetry.RecordSpanError(ctx, err)
		if e.logger != nil {
			e.logger.ErrorWithContext(ctx, "Agent not found in catalog", map[string]interface{}{
				"request_id": requestID,
				"error_type": "agent_not_found",
				"error":      err.Error(),
				"operation":  "agent_discovery",
				"step_id":    step.StepID,
				"agent_name": step.AgentName,
			})
		}
		result.Success = false
		result.Error = err.Error()
		result.EndTime = time.Now()
		result.Duration = time.Since(startTime)
		return result
	}

	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "Agent discovered successfully", map[string]interface{}{
			"request_id":    requestID,
			"operation":     "agent_discovery",
			"step_id":       step.StepID,
			"agent_name":    step.AgentName,
			"agent_id":      agentInfo.Registration.ID,
			"agent_address": e.logDestination(agentInfo.Registration.Address),
		})
	}

	// =========================================================================
	// PHASE 2: Parameter Extraction (before HITL to have params for approval)
	// =========================================================================
	// Extract parameters; capability identity was validated before discovery.
	var parameters map[string]interface{}

	if params, ok := step.Metadata["parameters"].(map[string]interface{}); ok {
		parameters = cloneParameterMap(params)
	}

	// =========================================================================
	// PHASE 3: Parameter Resolution (before HITL to show resolved values)
	// =========================================================================
	// Check if pre-resolved parameters exist (resuming from HITL checkpoint).
	// IMPORTANT: Only use pre-resolved params for the SPECIFIC step that was interrupted.
	// Other steps should resolve their params normally to avoid using wrong parameters.
	preResolved := GetPreResolvedParams(ctx)
	preResolvedStepID := GetPreResolvedStepID(ctx)
	usePreResolved := len(preResolved) > 0 && preResolvedStepID == step.StepID

	if usePreResolved {
		if e.logger != nil {
			e.logger.InfoWithContext(ctx, "Using pre-resolved parameters from HITL checkpoint", map[string]interface{}{
				"request_id":           requestID,
				"operation":            "hitl_resume_params",
				"step_id":              step.StepID,
				"pre_resolved_step_id": preResolvedStepID,
				"pre_resolved":         preResolved,
				"original_params":      parameters,
			})
		}
		telemetry.AddSpanEvent(ctx, "hitl.resume.using_approved_params",
			attribute.String("request_id", requestID),
			attribute.String("step_id", step.StepID),
			attribute.Int("param_count", len(preResolved)),
		)
		// Use pre-resolved params directly - these are what the user approved
		parameters = cloneParameterMap(preResolved)

		// Track user-provided parameters in resolution metadata (Phase 8)
		if result.Metadata == nil {
			result.Metadata = make(map[string]interface{})
		}
		result.Metadata["resolution"] = &ResolutionMetadata{
			Parameters:        make([]ParameterResolution, 0, len(preResolved)),
			UserProvidedCount: len(preResolved),
		}
		for k, v := range preResolved {
			if resMeta, ok := result.Metadata["resolution"].(*ResolutionMetadata); ok {
				resMeta.Parameters = append(resMeta.Parameters, ParameterResolution{
					Name:      k,
					Layer:     "user_provided",
					MatchType: "hitl_approved",
					Value:     v,
				})
			}
		}
	} else {
		// Exact references take precedence, including prior-phase step results.
		bindingSources, _ := ctx.Value(dependencyResultsKey).(map[string]map[string]interface{})
		parameters = e.interpolateParameters(ctx, parameters, bindingSources)
		originalParams, _ := step.Metadata["parameters"].(map[string]interface{})
		if result.Metadata == nil {
			result.Metadata = make(map[string]interface{})
		}
		result.Metadata["bindings"] = parameterBindingEvidence(originalParams, parameters)
		// Normal flow: resolve parameters from dependencies
		// Parameter Resolution: Hybrid auto-wiring OR legacy template interpolation
		// When hybrid resolution is enabled, it uses intelligent name-matching and optional LLM
		// micro-resolution instead of brittle template substitution.

		if e.logger != nil {
			e.logger.InfoWithContext(ctx, "Hybrid resolution check", map[string]interface{}{
				"operation":             "hybrid_resolution_check",
				"request_id":            requestID,
				"step_id":               step.StepID,
				"depends_on_count":      len(step.DependsOn),
				"use_hybrid_resolution": e.useHybridResolution,
				"hybrid_resolver_set":   e.hybridResolver != nil,
				"will_use_hybrid":       len(step.DependsOn) > 0 && e.useHybridResolution && e.hybridResolver != nil,
			})
		}
		if len(step.DependsOn) > 0 && e.useHybridResolution && e.hybridResolver != nil {
			// Phase 4: Hybrid Parameter Resolution (preferred)
			// Get the capability schema for target parameter types
			capabilityForResolution := e.findCapabilitySchema(agentInfo, capability)
			capabilityForResolution = missingParameterCapability(capabilityForResolution, parameters)
			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "findCapabilitySchema result", map[string]interface{}{
					"operation":      "capability_schema_lookup",
					"request_id":     requestID,
					"step_id":        step.StepID,
					"capability":     capability,
					"schema_found":   capabilityForResolution != nil,
					"agent_name":     step.AgentName,
					"agent_info_nil": agentInfo == nil,
					"agent_cap_count": func() int {
						if agentInfo != nil {
							return len(agentInfo.Capabilities)
						}
						return 0
					}(),
				})
			}
			if capabilityForResolution != nil {
				// Collect step results from dependencies
				stepResultsMap := e.collectDependencyResults(ctx, step.DependsOn)

				// Pass step instruction for ordinal resolution context (e.g., "first", "second", "third")
				resolutionResult, err := e.hybridResolver.ResolveParameters(ctx, stepResultsMap, capabilityForResolution, step.StepID, step.Instruction)
				if err != nil {
					if e.logger != nil {
						e.logger.WarnWithContext(ctx, "Hybrid resolution failed, falling back to template interpolation", map[string]interface{}{
							"request_id": requestID,
							"operation":  "hybrid_resolution_fallback",
							"step_id":    step.StepID,
							"error":      err.Error(),
						})
					}
					// Fall through to template interpolation below
				} else if resolutionResult != nil && len(resolutionResult.Parameters) > 0 {
					// Merge resolved parameters with original parameters
					// Replace template strings with resolved values, preserve hardcoded values
					if parameters == nil {
						parameters = make(map[string]interface{})
					}
					for key, val := range resolutionResult.Parameters {
						_, exists := parameters[key]
						if !exists {
							// Key doesn't exist, add resolved value
							parameters[key] = val
						}
						// Otherwise, preserve the existing hardcoded value
					}

					if e.logger != nil {
						e.logger.InfoWithContext(ctx, "HYBRID RESOLUTION APPLIED", map[string]interface{}{
							"request_id":      requestID,
							"operation":       "hybrid_parameter_resolution",
							"step_id":         step.StepID,
							"capability":      capability,
							"resolved_params": resolutionResult.Parameters,
							"final_params":    parameters,
						})
					}

					// Add telemetry for hybrid resolution success
					telemetry.AddSpanEvent(ctx, "hybrid_resolution_applied",
						attribute.String("request_id", requestID),
						attribute.String("step_id", step.StepID),
						attribute.String("capability", capability),
						attribute.Int("resolved_count", len(resolutionResult.Parameters)),
					)
					telemetry.Counter("orchestration.hybrid_resolution.success",
						"capability", capability,
						"module", telemetry.ModuleOrchestration,
					)

					// Store resolution metadata for research analytics (Phase 8)
					if resolutionResult.Metadata != nil {
						if result.Metadata == nil {
							result.Metadata = make(map[string]interface{})
						}
						result.Metadata["resolution"] = resolutionResult.Metadata
					}
				}
			}
		}

		// Legacy: Template interpolation (fallback when hybrid resolution is disabled or unavailable)
		// This enables templates like {{geocode.latitude}} to be replaced with actual values.
		//
		// Interpolation is always attempted, even with empty
		// depResults. This matters for step with {{step-X.*}} references and
		// depends_on: [] — previously the whole code path was gated off, hiding
		// the unresolved template from observability and letting the literal
		// string reach HTTP dispatch. With the gate removed, interpolation is a
		// no-op when there are no deps (leaves the template intact), the
		// semantic-fallback resolver gets a chance to run, and any remaining
		// {{...}} tokens will be caught by the pre-dispatch guard.
		depResults, _ := ctx.Value(dependencyResultsKey).(map[string]map[string]interface{})
		if depResults == nil {
			depResults = map[string]map[string]interface{}{}
		}
		interpolated := e.interpolateParameters(ctx, parameters, depResults)
		if interpolated != nil {
			if e.logger != nil {
				e.logger.DebugWithContext(ctx, "Template parameters interpolated", map[string]interface{}{
					"request_id":   requestID,
					"operation":    "parameter_interpolation",
					"step_id":      step.StepID,
					"original":     parameters,
					"interpolated": interpolated,
					"dep_count":    len(depResults),
				})
			}
			parameters = interpolated
		}

		// Semantic fallback runs whenever framework-form {{step-...}} tokens
		// remain, even with empty deps. It is effective only when sourceData can
		// be derived from dependency results; the pre-dispatch guard remains the
		// safety net for zero-dependency cases. Tool-specific syntaxes ({{now}},
		// {{now-7d}}, Helm
		// values, etc.) are intentionally skipped here — they aren't the
		// framework's to resolve.
		if e.hybridResolver != nil && e.useHybridResolution && paramsContainUnresolvedFrameworkMacro(parameters) {
			parameters = e.resolveUnresolvedTemplatesWithLLM(ctx, parameters, depResults, step.StepID)
		}
		if bindings, ok := result.Metadata["bindings"].(map[string]interface{}); ok {
			for key, entry := range bindings {
				binding := entry.(map[string]interface{})
				if binding["method"] == "unresolved" && !paramsContainUnresolvedFrameworkMacro(map[string]interface{}{key: parameters[key]}) {
					binding["method"] = "inferred"
				}
				binding["value"] = cloneGeneratedValue(parameters[key])
			}
		}
	} // End of else block for normal parameter resolution (non-resume path)

	// =========================================================================
	// PHASE 4: Type Coercion (before HITL to show coerced values)
	// =========================================================================
	// Layer 2: Schema-Based Type Coercion
	// Coerce parameters to match capability schema types.
	// This fixes LLM-generated parameters that have incorrect types (e.g., "35.6" instead of 35.6).
	// The schema is obtained from the tool's InputSummary via the catalog.
	capabilitySchema := e.findCapabilitySchema(agentInfo, capability)
	if bindingErr := validateExactBindingShapes(parameters, capabilitySchema, result.Metadata, usePreResolved); bindingErr != nil {
		result.Parameters = cloneParameterMap(parameters)
		result.Success = false
		result.Error = bindingErr.Error()
		result.EndTime = time.Now()
		result.Metadata["failure_kind"] = "binding_shape_mismatch"
		result.Metadata["dispatch_count"] = 0
		telemetry.RecordSpanError(ctx, bindingErr)
		telemetry.AddSpanEvent(ctx, "parameter.binding.rejected",
			attribute.String("request_id", requestID), attribute.String("step_id", step.StepID),
			attribute.String("reason", "shape_mismatch"), attribute.Int("dispatch_count", 0))
		telemetry.Counter("orchestration.parameter.binding_rejected", "module", telemetry.ModuleOrchestration, "reason", "shape_mismatch")
		if e.logger != nil {
			e.logger.ErrorWithContext(ctx, "Exact binding is incompatible with capability input", map[string]interface{}{
				"operation": "parameter_binding", "request_id": requestID, "step_id": step.StepID,
				"error_type": "shape_mismatch", "error": bindingErr.Error(), "dispatch_count": 0,
			})
		}
		return result
	}

	// INFO: Diagnostic log to understand coercion entry point
	if e.logger != nil {
		schemaParams := 0
		if capabilitySchema != nil {
			schemaParams = len(capabilitySchema.Parameters)
		}
		e.logger.InfoWithContext(ctx, "TYPE COERCION CHECK", map[string]interface{}{
			"request_id":            requestID,
			"operation":             "type_coercion_entry",
			"step_id":               step.StepID,
			"capability":            capability,
			"parameters":            parameters,
			"schema_found":          capabilitySchema != nil,
			"schema_param_count":    schemaParams,
			"will_attempt_coercion": capabilitySchema != nil && schemaParams > 0,
		})
	}

	if !usePreResolved && capabilitySchema != nil && len(capabilitySchema.Parameters) > 0 {
		coerced, coercionLog := coerceParameterTypes(parameters, capabilitySchema.Parameters)
		if len(coercionLog) > 0 {
			// Telemetry: Add span event for distributed tracing visibility
			// This allows operators to see coercion events in trace visualization tools
			telemetry.AddSpanEvent(ctx, "type_coercion_applied",
				attribute.String("request_id", requestID),
				attribute.Int("coercions_count", len(coercionLog)),
				attribute.String("capability", capability),
				attribute.String("step_id", step.StepID),
			)

			// Telemetry: Record metric for monitoring dashboards
			// Enables tracking coercion frequency across the system
			telemetry.Counter("orchestration.type_coercion.applied",
				"capability", capability,
				"module", telemetry.ModuleOrchestration,
			)

			// Structured logging - INFO level for visibility
			// This includes both type coercions (string->number) and object field extractions (map->string)
			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "TYPE COERCION APPLIED", map[string]interface{}{
					"request_id":     requestID,
					"operation":      "type_coercion",
					"step_id":        step.StepID,
					"capability":     capability,
					"coercions":      coercionLog,
					"coercion_count": len(coercionLog),
				})
			}
		}
		parameters = coerced
	}

	// =========================================================================
	// PHASE 5: Store resolved params in context and StepResult
	// =========================================================================
	// Context storage: allows HITL checkpoints to see actual parameter values
	// StepResult storage: enables "View Request" in DAG visualization (Phase 7)
	ctx = WithResolvedParams(ctx, parameters)
	result.Parameters = parameters

	// =========================================================================
	// PHASE 5b: Agent Input Trimming (trim large param values before HTTP call)
	// =========================================================================
	// After full parameter resolution, apply the agent-input transform to the dispatched copy.
	// NOTE: result.Parameters retains the full resolved values (for DAG viz and HITL); only the
	// local `parameters` sent over HTTP below is transformed. Default is identity (fidelity-first).
	if e.agentInputProcessor != nil {
		transformed, aiErr := e.agentInputProcessor.ProcessInput(ctx, parameters, ResultProcessorContext{
			StepID:      step.StepID,
			AgentName:   step.AgentName,
			Instruction: step.Instruction,
		})
		if aiErr != nil {
			// Fail CLOSED: a transform (e.g. a PII redactor) that errors must abort dispatch
			// rather than send untransformed data downstream. Observe, then mark the step failed and
			// skip the HTTP call (per the executor's per-step error path). Error handling order per
			// DISTRIBUTED_TRACING_GUIDE.md Pattern 4: RecordSpanError → SpanEvent → Metrics → Log.
			telemetry.RecordSpanError(ctx, aiErr)
			telemetry.AddSpanEvent(ctx, "result_trim.agent_input_failed",
				attribute.String("request_id", requestID),
				attribute.String("step_id", step.StepID),
				attribute.String("agent_name", step.AgentName),
				attribute.String("error", aiErr.Error()),
			)
			if registry := core.GetGlobalMetricsRegistry(); registry != nil {
				registry.Counter("orchestration.result_trim.agent_input_failed", "module", telemetry.ModuleOrchestration, "agent_name", step.AgentName)
			}
			if e.logger != nil {
				e.logger.ErrorWithContext(ctx, "Agent input processing failed; aborting dispatch (fail-closed)", map[string]interface{}{
					"error_type": "agent_input",
					"operation":  "result_trim_agent_input_failed",
					"request_id": requestID,
					"step_id":    step.StepID,
					"agent_name": step.AgentName,
					"error":      aiErr.Error(),
				})
			}
			result.Success = false
			result.Error = fmt.Sprintf("agent input processing failed: %v", aiErr)
			result.EndTime = time.Now()
			return result
		}
		parameters = transformed
	}

	// =========================================================================
	// PHASE 6: HITL Pre-step approval check (NOW has resolved params!)
	// =========================================================================
	// If interrupt controller is set and policy triggers, pause for human approval.
	// Note: We check controller != nil (not config.HITL.Enabled) - see struct field comment.
	// Parameters are now fully resolved, so checkpoint will contain actual values.
	if e.interruptController != nil {
		// Get plan from context for HITL checks
		var plan *RoutingPlan
		if p, ok := ctx.Value(planContextKey).(*RoutingPlan); ok {
			plan = p
		}

		checkpoint, err := e.interruptController.CheckBeforeStep(ctx, step, plan)
		if err != nil {
			if e.logger != nil {
				e.logger.WarnWithContext(ctx, "HITL pre-step check failed, continuing execution", map[string]interface{}{
					"request_id": requestID,
					"operation":  "hitl_pre_step_check",
					"step_id":    step.StepID,
					"agent_name": step.AgentName,
					"error":      err.Error(),
				})
			}
			// Non-fatal: continue if HITL check fails (graceful degradation)
		} else if checkpoint != nil {
			// Step requires human approval - return interrupt result
			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "Step execution interrupted for human approval", map[string]interface{}{
					"request_id":          requestID,
					"operation":           "hitl_pre_step_interrupt",
					"step_id":             step.StepID,
					"agent_name":          step.AgentName,
					"checkpoint_id":       checkpoint.CheckpointID,
					"resolved_params":     parameters,
					"has_resolved_params": checkpoint.ResolvedParameters != nil,
				})
			}
			telemetry.AddSpanEvent(ctx, "hitl.step.interrupted",
				attribute.String("request_id", requestID),
				attribute.String("step_id", step.StepID),
				attribute.String("checkpoint_id", checkpoint.CheckpointID),
			)
			result.Success = false
			result.Error = fmt.Sprintf("HITL: awaiting approval (checkpoint: %s)", checkpoint.CheckpointID)
			result.EndTime = time.Now()
			result.Duration = time.Since(startTime)
			// Store checkpoint info in metadata for Execute() to detect and propagate
			result.Metadata = map[string]interface{}{
				"hitl_checkpoint_id":   checkpoint.CheckpointID,
				"hitl_interrupt_point": string(checkpoint.InterruptPoint),
				"hitl_checkpoint":      checkpoint, // Full checkpoint for ErrInterrupted
			}
			return result
		}
	}

	// =========================================================================
	// Fail-fast pre-dispatch guard
	// =========================================================================
	// Last-mile check that refuses to dispatch a step whose parameters still
	// contain framework-form {{step-...}} tokens. Positioned AFTER HITL so a
	// human reviewer has a chance to correct unresolved parameters before the
	// guard fires. If no HITL controller is configured, this is the only
	// safety net left before the HTTP call.
	//
	// Scope: we only inspect framework-form {{step-...}} tokens. Tool-specific
	// syntaxes ({{now}} in Prometheus, Helm values, etc.) pass through — the
	// framework doesn't arbitrate tool input contracts it doesn't understand.
	//
	// Any firing is a defect — either plan validation has a bug, the failed-
	// dependency skip sweep missed a template-induced failure, or the
	// regeneration budget was exhausted on a genuinely difficult plan.
	if unresolved := findUnresolvedFrameworkMacros(parameters); len(unresolved) > 0 {

		err := fmt.Errorf(
			"step %s refusing to dispatch: %d unresolved framework template(s) remain in parameters: %s — "+
				"this indicates either a prior-phase dependency failure (template's source step never "+
				"produced the referenced field) or a plan defect that slipped past validation "+
				"(depends_on missing, or macro not of the form {{stepId.fieldPath}})",
			step.StepID, len(unresolved), strings.Join(unresolved, ", "))

		// Tracing Pattern 4: mark the span failed — Jaeger "errors only" filter matches.
		telemetry.RecordSpanError(ctx, err)
		// Tracing Pattern 6: request_id is the first attribute.
		telemetry.AddSpanEvent(ctx, "step.unresolved_template_guard",
			attribute.String("request_id", requestID),
			attribute.String("step_id", step.StepID),
			attribute.String("capability", capability),
			attribute.String("unresolved", strings.Join(unresolved, ",")),
		)
		// Tracing Pattern 5: Counter with module label and bounded error_type.
		// `capability` is low-hundreds per deployment; error_type is a fixed string.
		telemetry.Counter("orchestration.step.unresolved_template_guard",
			"capability", capability,
			"error_type", "unresolved_template",
			"module", telemetry.ModuleOrchestration,
		)
		if e.logger != nil {
			// ERROR level: any firing means a bad plan got past every validator.
			e.logger.ErrorWithContext(ctx, "Step refusing to dispatch: unresolved framework templates", map[string]interface{}{
				"operation":  "unresolved_template_guard",
				"request_id": requestID,
				"step_id":    step.StepID,
				"capability": capability,
				"error":      err.Error(),
				"error_type": "unresolved_template",
				"unresolved": strings.Join(unresolved, ","),
			})
		}

		result.Success = false
		result.Error = err.Error()
		result.EndTime = time.Now()
		result.Duration = time.Since(startTime)
		return result
	}

	// =========================================================================
	// PHASE 7: Find capability endpoint
	// =========================================================================
	// Find the capability endpoint
	endpoint := e.findCapabilityEndpoint(agentInfo, capability)
	if endpoint == "" {
		err := fmt.Errorf("capability %s not found for agent %s", capability, step.AgentName)
		telemetry.RecordSpanError(ctx, err)
		if e.logger != nil {
			e.logger.ErrorWithContext(ctx, "Capability endpoint not found", map[string]interface{}{
				"request_id": requestID,
				"error_type": "capability_not_found",
				"error":      err.Error(),
				"operation":  "capability_resolution",
				"step_id":    step.StepID,
				"agent_name": step.AgentName,
				"capability": capability,
				"available_capabilities": func() []string {
					caps := make([]string, len(agentInfo.Capabilities))
					for i, cap := range agentInfo.Capabilities {
						caps[i] = cap.Name
					}
					return caps
				}(),
			})
		}
		result.Success = false
		result.Error = err.Error()
		result.EndTime = time.Now()
		result.Duration = time.Since(startTime)
		return result
	}

	// Build the request URL
	url := fmt.Sprintf("http://%s:%d%s",
		agentInfo.Registration.Address,
		agentInfo.Registration.Port,
		endpoint)

	// Execute with retry logic including Layer 3 validation feedback
	maxAttempts := e.maxAttempts
	if maxAttempts < 1 {
		maxAttempts = 3 // Fallback default if not set
	}
	// Orchestrator capabilities must not be retried — retrying a multi-step DAG
	// duplicates side effects (JIRA tickets, Slack notifications, pod restarts).
	if capabilitySchema != nil && capabilitySchema.Type == core.CapabilityOrchestrator {
		maxAttempts = 1
	}
	validationRetries := 0
	previousErrors := []string{} // Layer 4: tracks error history for semantic retry
	// Exact references and approved input cannot be changed by local correction.
	protected := make(map[string]interface{})
	if bindings, ok := result.Metadata["bindings"].(map[string]interface{}); ok {
		for key, entry := range bindings {
			if entry.(map[string]interface{})["method"] == "exact" {
				protected[key] = cloneGeneratedValue(parameters[key])
			}
		}
	}
	if usePreResolved {
		protected = cloneParameterMap(parameters)
	}

	retryCanceled := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		result.Attempts = attempt
		if validationErr := validateDispatchParameters(parameters, capabilitySchema); validationErr != nil {
			result.Error = validationErr.Error()
			telemetry.RecordSpanError(ctx, validationErr)
			break
		}
		result.Parameters = cloneParameterMap(parameters)
		isTransientErrorDetected := false // Reset for each attempt - tracks if LLM identified transient error

		if e.logger != nil {
			e.logger.DebugWithContext(ctx, "Preparing HTTP call to agent", map[string]interface{}{
				"request_id":   requestID,
				"operation":    "agent_http_call",
				"step_id":      step.StepID,
				"agent_name":   step.AgentName,
				"attempt":      attempt,
				"max_attempts": maxAttempts,
				"url":          e.logDestination(url),
				"capability":   capability,
			})
		}

		// Enrich context with step_id for header propagation to agents
		ctx = core.WithStepID(ctx, step.StepID)

		// Orchestrator capabilities need an extended timeout for HITL wait.
		// The child's ProcessQuery blocks on Redis SUBSCRIBE until the human approves.
		// Without this, the parent's httpClient.Timeout (TotalTimeout) kills the connection
		// before the human can respond, and the child's resume result is lost.
		callCtx := ctx
		if capabilitySchema != nil && capabilitySchema.Type == core.CapabilityOrchestrator && e.orchestratorStepTimeout > 0 {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, e.orchestratorStepTimeout)
			defer cancel()
		}

		// Make the HTTP request based on component type
		// Tools expect raw parameters, agents expect wrapped {"data": ...} format
		var response, responseBody string
		var err error
		if agentInfo.Registration.Type == core.ComponentTypeAgent {
			// Agents expect {"data": {...}} wrapper
			response, responseBody, err = e.callAgentService(callCtx, url, parameters)
		} else {
			// Tools expect raw parameters (default for backward compatibility)
			response, responseBody, err = e.callTool(callCtx, url, parameters)
		}
		if call != nil && call.dispatches == result.DispatchCount {
			// Preparation or authorization failed before the HTTP handoff.
			if !isCredentialFailure(err) {
				err = stopCredentials(ctx, ErrActionDenied)
				telemetry.RecordSpanError(ctx, err)
			}
			result.Error = err.Error()
			break
		}
		result.DispatchCount++
		dispatch := StepDispatch{Number: result.DispatchCount, Parameters: cloneParameterMap(parameters), Response: responseBody, Success: err == nil}
		if err != nil {
			dispatch.Error = err.Error()
		}
		result.Dispatches = append(result.Dispatches, dispatch)
		if call != nil && isCredentialFailure(err) {
			result.Error = err.Error()
			break
		}
		if err == nil {
			if e.logger != nil {
				e.logger.DebugWithContext(ctx, "Agent HTTP call successful", map[string]interface{}{
					"request_id":      requestID,
					"operation":       "agent_http_response",
					"step_id":         step.StepID,
					"agent_name":      step.AgentName,
					"attempt":         attempt,
					"response_length": len(response),
				})
			}
			result.Success = true
			// A StepResult describes the terminal attempt, not its retry
			// history. Clear an earlier attempt's error before publishing a
			// successful result so consumers never receive Success=true and a
			// stale failure at the same time.
			result.Error = ""
			result.ToolError = nil
			result.RetryNotBefore = time.Time{}
			result.Response = response

			// Aggregate child orchestrator's token usage into parent accumulator
			if capabilitySchema != nil && capabilitySchema.Type == core.CapabilityOrchestrator && responseBody != "" {
				var orchResp struct {
					Usage *core.TokenUsage `json:"usage"`
				}
				if json.Unmarshal([]byte(responseBody), &orchResp) == nil && orchResp.Usage != nil {
					core.RecordTokenUsage(ctx, "delegation:"+step.AgentName, *orchResp.Usage)
				}
			}

			break
		}

		// Structured errors and dispatch records retain the original payload.
		// The following legacy text transformation is not a lifecycle-wide
		// sanitization guarantee; application data protection is adopter-owned.
		result.ToolError = componentError(responseBody)
		notBefore, hintOverflow := componentRetryHint(err, result.ToolError)
		result.RetryNotBefore = notBefore
		status := extractHTTPStatusFromError(err)
		responseBody = core.RedactSensitiveText(responseBody)
		err = sanitizeExecutionError(err)
		// Preserve the sanitized component failure before any analyzer or
		// non-retryable branch can exit the loop. Several intentional 4xx
		// guards (including stale HITL decision bases) stop before the legacy
		// retry block below; leaving Error empty makes downstream callbacks
		// unable to classify the authoritative tool outcome.
		result.Error = err.Error()
		policy := componentRetryPolicy(dispatch.Response)
		if policy != nil && !*policy {
			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "Component forbids retry; stopping step", map[string]interface{}{
					"operation": "step_retry_stopped", "step_id": step.StepID,
					"request_id":  requestID,
					"http_status": status, "reason": "component_retry_forbidden",
				})
			}
			break
		}
		// Classify before every correction path. Transport failures and transient
		// HTTP failures retry the admitted payload; they are not evidence that
		// the caller's parameters are wrong. HITL inputs remain immutable.
		correctionAllowed := !usePreResolved && status >= 400 && status < 500 && !transientHTTPStatus(status)
		if terminalHTTPStatus(status) || (usePreResolved && nonTransientClientError(status)) {
			break
		}
		// Layer 3: LLM-based Error Analysis (Phase 4 Enhancement)
		// When ErrorAnalyzer is configured, use LLM to determine if error can be fixed
		// with different parameters when correction is permitted. An explicit
		// retryable:false in a recognized failed-response envelope has already stopped the retry loop.
		// HTTP Status Routing:
		//   - Other non-transient 4xx → LLM Error Analyzer, subject to correction gates
		//   - 408, 429, 5xx      → Executor retry loop (same payload + exponential backoff)
		//   - 401, 403, 405      → Fail immediately (auth/permission issues)
		isOrchestrator := capabilitySchema != nil && capabilitySchema.Type == core.CapabilityOrchestrator
		if correctionAllowed && e.errorAnalyzer != nil && e.errorAnalyzer.IsEnabled() && !isOrchestrator && validationRetries < e.maxValidationRetries {
			httpStatus := extractHTTPStatusFromError(err)

			// Build error analysis context
			errCtx := &ErrorAnalysisContext{
				HTTPStatus:            httpStatus,
				ErrorResponse:         responseBody,
				OriginalRequest:       parameters,
				UserQuery:             step.Instruction,
				CapabilityName:        capability,
				CapabilityDescription: "",
				StepID:                step.StepID,
			}
			if capabilitySchema != nil {
				errCtx.CapabilityDescription = capabilitySchema.Description
			}

			// Analyze error with LLM
			analysisResult, analysisErr := e.errorAnalyzer.AnalyzeError(ctx, errCtx)

			if analysisErr != nil {
				if e.logger != nil {
					e.logger.WarnWithContext(ctx, "LLM error analysis failed", map[string]interface{}{
						"request_id":  requestID,
						"operation":   "error_analysis_failed",
						"step_id":     step.StepID,
						"capability":  capability,
						"http_status": httpStatus,
						"error":       analysisErr.Error(),
					})
				}
				// Fall through to legacy error handling
			} else if analysisResult == nil {
				// The analyzer returns nil for transient statuses. Current correction
				// gates exclude those statuses, so this legacy branch is unreachable;
				// retries are owned by this executor, not the resilience module.
				if e.logger != nil {
					e.logger.DebugWithContext(ctx, "Error delegated to resilience module", map[string]interface{}{
						"request_id":  requestID,
						"operation":   "resilience_delegation",
						"step_id":     step.StepID,
						"capability":  capability,
						"http_status": httpStatus,
					})
				}
				// Fall through to the executor's status and retry-budget checks.
			} else if analysisResult.ShouldRetry {
				// LLM determined this error is retryable
				// This handles both:
				// 1. Parameter changes needed (SuggestedChanges non-empty)
				// 2. Transient errors where retry with same params may work (SuggestedChanges empty)
				validationRetries++

				// Telemetry: Add span event for LLM error analysis
				// Include error details and suggested changes for complete visibility in distributed traces
				suggestedChangesJSON, _ := json.Marshal(analysisResult.SuggestedChanges)
				telemetry.AddSpanEvent(ctx, "llm_error_analysis_retry",
					attribute.String("request_id", requestID),
					attribute.String("step_id", step.StepID),
					attribute.String("capability", capability),
					attribute.Int("http_status", httpStatus),
					attribute.String("reason", analysisResult.Reason),
					attribute.String("error_message", err.Error()),
					attribute.String("error_response", truncateTelemetryPreview(responseBody, 500)),
					attribute.String("suggested_changes", string(suggestedChangesJSON)),
					attribute.Int("suggested_changes_count", len(analysisResult.SuggestedChanges)),
				)
				telemetry.Counter("orchestration.error_analysis.retry",
					"capability", capability,
					"http_status", fmt.Sprintf("%d", httpStatus),
					"module", telemetry.ModuleOrchestration,
				)

				// Log appropriately based on whether we have parameter changes
				hasChanges := len(analysisResult.SuggestedChanges) > 0
				if e.logger != nil {
					if hasChanges {
						e.logger.InfoWithContext(ctx, "LLM error analysis suggests retry with parameter changes", map[string]interface{}{
							"request_id":        requestID,
							"operation":         "error_analysis_retry",
							"step_id":           step.StepID,
							"capability":        capability,
							"http_status":       httpStatus,
							"reason":            analysisResult.Reason,
							"suggested_changes": analysisResult.SuggestedChanges,
							"validation_retry":  validationRetries,
						})
					} else {
						e.logger.InfoWithContext(ctx, "LLM error analysis suggests retry with same parameters (transient)", map[string]interface{}{
							"request_id":       requestID,
							"operation":        "error_analysis_retry_same_params",
							"step_id":          step.StepID,
							"capability":       capability,
							"http_status":      httpStatus,
							"reason":           analysisResult.Reason,
							"is_transient":     analysisResult.IsTransientError,
							"validation_retry": validationRetries,
						})
					}
				}

				corrected := cloneParameterMap(parameters)
				if corrected == nil {
					corrected = make(map[string]interface{})
				}
				for key, val := range analysisResult.SuggestedChanges {
					corrected[key] = cloneGeneratedValue(val)
				}
				if capabilitySchema != nil {
					corrected, _ = coerceParameterTypes(corrected, capabilitySchema.Parameters)
				}
				if !validParameterCorrection(parameters, corrected, protected) || validateDispatchParameters(corrected, capabilitySchema) != nil {
					if !transientHTTPStatus(status) {
						break
					}
				} else {
					parameters = corrected
					attempt-- // Corrected-input budget is distinct from regular retries.
					continue
				}
			} else if !analysisResult.ShouldRetry {
				// LLM determined this error is not fixable
				if e.logger != nil {
					e.logger.InfoWithContext(ctx, "LLM error analysis: not retryable", map[string]interface{}{
						"request_id":  requestID,
						"operation":   "error_analysis_no_retry",
						"step_id":     step.StepID,
						"capability":  capability,
						"http_status": httpStatus,
						"reason":      analysisResult.Reason,
					})
				}

				telemetry.AddSpanEvent(ctx, "llm_error_analysis_no_retry",
					attribute.String("request_id", requestID),
					attribute.String("step_id", step.StepID),
					attribute.String("reason", analysisResult.Reason),
				)
				telemetry.Counter("orchestration.error_analysis.no_retry",
					"capability", capability,
					"http_status", fmt.Sprintf("%d", httpStatus),
					"module", telemetry.ModuleOrchestration,
				)

				// ============================================================
				// LAYER 4: Contextual Re-Resolution (Semantic Retry)
				// ErrorAnalyzer said "cannot fix" but it lacks source data.
				// Try ContextualReResolver which has BOTH error AND source data.
				// For independent steps (no dependencies), sourceData will be empty
				// but the LLM still has UserQuery, ErrorResponse, and Capability schema.
				// ============================================================
				if e.contextualReResolver != nil && validationRetries < e.maxSemanticRetries {
					// Collect source data from dependencies (may be empty for independent steps)
					sourceData := e.collectSourceDataFromDependencies(ctx, append(append([]string(nil), step.DependsOn...), step.ImplicitDeps...))

					// Check if semantic retry for independent steps is enabled
					// When disabled, skip Layer 4 for steps without dependencies (old behavior)
					if len(sourceData) == 0 && !e.semanticRetryForIndependentSteps {
						if e.logger != nil {
							e.logger.DebugWithContext(ctx, "Skipping semantic retry for independent step (disabled by config)", map[string]interface{}{
								"operation":  "semantic_retry_skip",
								"request_id": requestID,
								"step_id":    step.StepID,
								"capability": capability,
							})
						}
						// Skip to transient error handling below
					} else {
						// Track if this is an independent step for telemetry
						isIndependentStep := len(sourceData) == 0

						// Build execution context with full trajectory
						execCtx := &ExecutionContext{
							UserQuery:       step.Instruction,
							SourceData:      sourceData, // May be empty {} for independent steps
							StepID:          step.StepID,
							Capability:      capabilitySchema,
							AttemptedParams: parameters,
							ErrorResponse:   responseBody,
							HTTPStatus:      httpStatus,
							RetryCount:      validationRetries,
							PreviousErrors:  previousErrors,
						}

						reResult, reErr := e.contextualReResolver.ReResolve(ctx, execCtx)
						if reErr == nil && reResult != nil && reResult.ShouldRetry && len(reResult.CorrectedParameters) > 0 {
							corrected := cloneParameterMap(reResult.CorrectedParameters)
							if capabilitySchema != nil {
								corrected, _ = coerceParameterTypes(corrected, capabilitySchema.Parameters)
							}
							validCorrection := validParameterCorrection(parameters, corrected, protected) && validateDispatchParameters(corrected, capabilitySchema) == nil
							if !validCorrection && !transientHTTPStatus(status) {
								break
							}
							if validCorrection {
								validationRetries++
								previousErrors = append(previousErrors, responseBody)

								// Telemetry: Record semantic retry
								correctedJSON, _ := json.Marshal(reResult.CorrectedParameters)
								telemetry.AddSpanEvent(ctx, "semantic_retry_applied",
									attribute.String("request_id", requestID),
									attribute.String("step_id", step.StepID),
									attribute.String("capability", capability),
									attribute.String("analysis", reResult.Analysis),
									attribute.String("corrected_params", string(correctedJSON)),
									attribute.Bool("independent_step", isIndependentStep),
								)

								// Separate metric for independent step retries
								if isIndependentStep {
									telemetry.Counter("orchestration.semantic_retry.independent_step",
										"capability", capability,
										"module", telemetry.ModuleOrchestration,
									)
								}

								telemetry.Counter("orchestration.semantic_retry.applied",
									"capability", capability,
									"module", telemetry.ModuleOrchestration,
								)

								if e.logger != nil {
									e.logger.InfoWithContext(ctx, "SEMANTIC RETRY: Applying corrected parameters", map[string]interface{}{
										"request_id":           requestID,
										"operation":            "semantic_retry_applied",
										"step_id":              step.StepID,
										"capability":           capability,
										"analysis":             reResult.Analysis,
										"corrected_parameters": reResult.CorrectedParameters,
										"semantic_retry_count": validationRetries,
										"independent_step":     isIndependentStep,
									})
								}

								// Update resolution metadata with semantic retry count (Phase 8)
								if result.Metadata != nil {
									if resMeta, ok := result.Metadata["resolution"].(*ResolutionMetadata); ok {
										resMeta.SemanticRetryCount = validationRetries
									}
								}

								// Replace parameters and retry
								parameters = corrected
								attempt-- // Don't count as regular retry
								continue  // Go back to HTTP call with new params
							}
						}

						// Re-resolution failed or said don't retry
						if reErr != nil && e.logger != nil {
							e.logger.WarnWithContext(ctx, "Semantic retry failed", map[string]interface{}{
								"request_id":       requestID,
								"operation":        "semantic_retry_failed",
								"step_id":          step.StepID,
								"error":            reErr.Error(),
								"independent_step": isIndependentStep,
							})
						}
					}
				}
				// END LAYER 4

				// ============================================================
				// Legacy transient-status branch. Current correctionAllowed gates
				// exclude transient HTTP statuses before entering this analyzer path.
				// Retry routing is status-based, not granted by the model's assessment.
				// ============================================================
				if transientHTTPStatus(httpStatus) {
					isTransientErrorDetected = true // Flag to skip isNonRetryableToolError check below
					if e.logger != nil {
						e.logger.InfoWithContext(ctx, "Transient error detected, continuing with resilience retry", map[string]interface{}{
							"request_id":  requestID,
							"operation":   "transient_error_resilience_retry",
							"step_id":     step.StepID,
							"capability":  capability,
							"http_status": httpStatus,
							"reason":      analysisResult.Reason,
							"attempt":     attempt,
						})
					}
					telemetry.AddSpanEvent(ctx, "transient_error_resilience_retry",
						attribute.String("request_id", requestID),
						attribute.String("step_id", step.StepID),
						attribute.String("capability", capability),
						attribute.Int("http_status", httpStatus),
						attribute.String("reason", analysisResult.Reason),
						attribute.Int("attempt", attempt),
					)
					telemetry.Counter("orchestration.transient_error.resilience_retry",
						"capability", capability,
						"http_status", fmt.Sprintf("%d", httpStatus),
						"module", telemetry.ModuleOrchestration,
					)
					// Don't break - continue to regular retry with exponential backoff
					// (the code below handles waiting and retry logic)
				} else {
					// Break out of retry loop - neither ErrorAnalyzer nor ContextualReResolver could fix
					// and this is not a transient error
					break
				}
			}
		}

		// Legacy Layer 3: Check if this is an error that could be fixed by LLM
		// (fallback when ErrorAnalyzer is not configured)
		// Triggers on:
		// 1. Type-related errors (string patterns like "cannot unmarshal", "type mismatch")
		// 2. Tool errors with Retryable: true (structured ToolResponse.Error.Retryable)
		// Candidate detection remains subject to correctionAllowed and the other caller gates.
		if correctionAllowed && !isOrchestrator && !terminalHTTPStatus(status) && e.errorAnalyzer == nil && e.validationFeedbackEnabled && e.correctionCallback != nil &&
			validationRetries < e.maxValidationRetries && shouldAttemptAICorrection(err, responseBody) {

			validationRetries++

			// Telemetry: Add span event for validation feedback attempt
			// Include error details for complete visibility in distributed traces
			telemetry.AddSpanEvent(ctx, "validation_feedback_started",
				attribute.String("request_id", requestID),
				attribute.String("step_id", step.StepID),
				attribute.String("capability", capability),
				attribute.Int("validation_retry", validationRetries),
				attribute.String("error_type", "type_mismatch"),
				attribute.String("error_message", err.Error()),
				attribute.String("error_response", truncateTelemetryPreview(responseBody, 500)),
			)

			// Telemetry: Record metric for monitoring dashboards
			telemetry.Counter("orchestration.validation_feedback.attempts",
				"capability", capability,
				"module", telemetry.ModuleOrchestration,
			)

			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "Type error detected, requesting LLM correction", map[string]interface{}{
					"request_id":       requestID,
					"operation":        "validation_feedback",
					"step_id":          step.StepID,
					"capability":       capability,
					"validation_retry": validationRetries,
					"max_retries":      e.maxValidationRetries,
					"error":            err.Error(),
				})
			}

			// Request correction from LLM via callback
			correctedParams, corrErr := e.correctionCallback(ctx, step, cloneParameterMap(parameters), err.Error(), capabilitySchema)
			if corrErr == nil && correctedParams != nil {
				correctedParams = cloneParameterMap(correctedParams)
				if capabilitySchema != nil {
					correctedParams, _ = coerceParameterTypes(correctedParams, capabilitySchema.Parameters)
				}
				if validParameterCorrection(parameters, correctedParams, protected) && validateDispatchParameters(correctedParams, capabilitySchema) == nil {
					// Telemetry: Record successful correction with corrected parameters
					// Serialize corrected params for visibility in distributed traces
					correctedParamsJSON, _ := json.Marshal(correctedParams)
					telemetry.AddSpanEvent(ctx, "validation_feedback_success",
						attribute.String("request_id", requestID),
						attribute.String("step_id", step.StepID),
						attribute.Int("retries_used", validationRetries),
						attribute.String("corrected_params", truncateTelemetryPreview(string(correctedParamsJSON), 500)),
					)
					telemetry.Counter("orchestration.validation_feedback.success",
						"capability", capability,
						"module", telemetry.ModuleOrchestration,
					)

					if e.logger != nil {
						e.logger.DebugWithContext(ctx, "Parameters corrected by LLM", map[string]interface{}{
							"request_id": requestID,
							"operation":  "validation_feedback_success",
							"step_id":    step.StepID,
							"capability": capability,
							"new_params": correctedParams,
						})
					}

					// Update parameters and retry without incrementing attempt count
					parameters = correctedParams
					attempt-- // Retry with corrected parameters (don't count as regular retry)
					continue
				}
				if !transientHTTPStatus(status) {
					break
				}
			}

			// Correction failed
			telemetry.AddSpanEvent(ctx, "validation_feedback_failed",
				attribute.String("request_id", requestID),
				attribute.String("step_id", step.StepID),
				attribute.String("reason", "llm_correction_failed"),
			)
			telemetry.Counter("orchestration.validation_feedback.failed",
				"capability", capability,
				"reason", "llm_correction_failed",
				"module", telemetry.ModuleOrchestration,
			)

			if e.logger != nil {
				e.logger.WarnWithContext(ctx, "LLM parameter correction failed", map[string]interface{}{
					"request_id": requestID,
					"operation":  "validation_feedback_failed",
					"step_id":    step.StepID,
					"capability": capability,
					"error":      fmt.Sprint(corrErr),
				})
			}
		}

		// Check if error is explicitly non-retryable - don't waste retries on permanent errors
		// This prevents blind retries when a tool explicitly says "don't retry"
		// (e.g., LOCATION_NOT_FOUND, INVALID_SYMBOL, COUNTRY_NOT_FOUND)
		// Transient HTTP retries are separate from corrected-input permission;
		// a model's claim of transience cannot override the HTTP classification.
		if !transientHTTPStatus(status) && !isTransientErrorDetected && isNonRetryableToolError(responseBody) {
			// Telemetry: Record that we stopped early due to non-retryable error
			telemetry.AddSpanEvent(ctx, "non_retryable_error_detected",
				attribute.String("request_id", requestID),
				attribute.String("step_id", step.StepID),
				attribute.String("capability", capability),
				attribute.Int("attempt", attempt),
			)
			telemetry.Counter("orchestration.non_retryable_errors",
				"capability", capability,
				"module", telemetry.ModuleOrchestration,
			)

			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "Non-retryable error detected, stopping retries", map[string]interface{}{
					"request_id": requestID,
					"operation":  "non_retryable_error",
					"step_id":    step.StepID,
					"capability": capability,
					"attempt":    attempt,
					"error":      err.Error(),
				})
			}

			// Break out of retry loop - no point retrying with same parameters
			break
		}

		// Permission to correct never permits an unchanged non-transient 4xx.
		if nonTransientClientError(status) {
			break
		}
		var retryDelay time.Duration
		willRetry := attempt < maxAttempts && ctx.Err() == nil
		if willRetry {
			deadline, hasDeadline := ctx.Deadline()
			retryDelay, willRetry = hintedRetryDelay(time.Now(), e.stepRetryBackoff.Delay(attempt), e.maxHintWait,
				notBefore, deadline, hasDeadline, hintOverflow)
			if !willRetry {
				e.recordStepRetryDecision(ctx, step.StepID, "deferred")
			}
		}
		if e.logger != nil {
			logData := map[string]interface{}{
				"operation":    "agent_http_call_failed",
				"error_type":   "component_http",
				"request_id":   requestID,
				"step_id":      step.StepID,
				"agent_name":   step.AgentName,
				"attempt":      attempt,
				"max_attempts": maxAttempts,
				"error":        err.Error(),
				"will_retry":   willRetry,
			}
			if attempt == maxAttempts {
				e.logger.ErrorWithContext(ctx, "Agent HTTP call failed after all retries", logData)
			} else {
				e.logger.DebugWithContext(ctx, "Agent HTTP call failed", logData)
			}
		}
		if ctx.Err() != nil {
			retryCanceled = true
			break
		}
		if !willRetry {
			break
		}

		strategy := "exponential"
		if notBefore.After(time.Now()) {
			strategy = "server_hint"
		}
		// Span event for retry backoff visibility in Jaeger (Pattern 6: request_id first)

		telemetry.AddSpanEvent(ctx, "step.retry.backoff",
			attribute.String("request_id", requestID),
			attribute.String("step_id", step.StepID),
			attribute.String("agent_name", step.AgentName),
			attribute.Int("attempt", attempt),
			attribute.Int64("delay_ms", retryDelay.Milliseconds()),
			attribute.String("strategy", strategy),
		)

		if e.logger != nil {
			e.logger.DebugWithContext(ctx, "Waiting before retry", map[string]interface{}{
				"operation":  "retry_delay",
				"request_id": requestID,
				"step_id":    step.StepID,
				"agent_name": step.AgentName,
				"attempt":    attempt,
				"delay_ms":   retryDelay.Milliseconds(),
				"backoff":    strategy,
			})
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-credentialAuthorityLost(ctx):
			timer.Stop()
			retryCanceled = true
		case <-timer.C:
		}
		if retryCanceled || ctx.Err() != nil {
			retryCanceled = true
			break
		}
	}

	if retryCanceled {
		e.recordStepRetryDecision(ctx, step.StepID, "canceled")
	}
	result.EndTime = time.Now()
	result.Duration = time.Since(startTime)

	// Stamp RetryExhausted when the retry loop exits without a successful
	// attempt. This is the authoritative signal the failure-pattern
	// failure-pattern analyzer reads — distinct from Attempts because
	// maxAttempts varies per step (orchestrator capabilities cap at 1;
	// tools default to 3).
	if !result.Success && result.Attempts >= maxAttempts && (call == nil || credentialFailure(ctx) == nil) {
		result.RetryExhausted = true
	}

	// HITL: Post-step checks
	if e.interruptController != nil && !retryCanceled {
		if result.Success {
			// Post-step output validation check
			checkpoint, hitlErr := e.interruptController.CheckAfterStep(ctx, step, &result)
			if hitlErr != nil {
				if e.logger != nil {
					e.logger.WarnWithContext(ctx, "HITL post-step check failed", map[string]interface{}{
						"request_id": requestID,
						"operation":  "hitl_post_step_check",
						"step_id":    step.StepID,
						"agent_name": step.AgentName,
						"error":      hitlErr.Error(),
					})
				}
				// Non-fatal: continue if HITL check fails
			} else if checkpoint != nil {
				// Output requires validation - return interrupt result
				if e.logger != nil {
					e.logger.InfoWithContext(ctx, "Step output requires validation", map[string]interface{}{
						"request_id":    requestID,
						"operation":     "hitl_post_step_interrupt",
						"step_id":       step.StepID,
						"agent_name":    step.AgentName,
						"checkpoint_id": checkpoint.CheckpointID,
					})
				}
				telemetry.AddSpanEvent(ctx, "hitl.step.output_validation",
					attribute.String("request_id", requestID),
					attribute.String("step_id", step.StepID),
					attribute.String("checkpoint_id", checkpoint.CheckpointID),
				)
				result.Success = false
				result.Error = fmt.Sprintf("HITL: awaiting output validation (checkpoint: %s)", checkpoint.CheckpointID)
			}
		} else {
			// Error escalation check for failed steps
			checkpoint, hitlErr := e.interruptController.CheckOnError(ctx, step, fmt.Errorf("%s", result.Error), result.Attempts)
			if hitlErr != nil {
				if e.logger != nil {
					e.logger.WarnWithContext(ctx, "HITL error escalation check failed", map[string]interface{}{
						"request_id": requestID,
						"operation":  "hitl_error_escalation_check",
						"step_id":    step.StepID,
						"agent_name": step.AgentName,
						"error":      hitlErr.Error(),
					})
				}
				// Non-fatal: continue if HITL check fails
			} else if checkpoint != nil {
				// Error escalated to human
				if e.logger != nil {
					e.logger.InfoWithContext(ctx, "Step error escalated for human review", map[string]interface{}{
						"request_id":    requestID,
						"operation":     "hitl_error_escalation",
						"step_id":       step.StepID,
						"agent_name":    step.AgentName,
						"checkpoint_id": checkpoint.CheckpointID,
						"attempts":      result.Attempts,
					})
				}
				telemetry.AddSpanEvent(ctx, "hitl.step.error_escalated",
					attribute.String("request_id", requestID),
					attribute.String("step_id", step.StepID),
					attribute.String("checkpoint_id", checkpoint.CheckpointID),
					attribute.Int("attempts", result.Attempts),
				)
				result.Error = fmt.Sprintf("HITL: error escalated (checkpoint: %s) - original error: %s", checkpoint.CheckpointID, result.Error)
			}
		}
	}

	// Add span event for step completion
	telemetry.AddSpanEvent(ctx, "step_execution_completed",
		attribute.String("request_id", requestID),
		attribute.String("step_id", step.StepID),
		attribute.String("agent_name", step.AgentName),
		attribute.Bool("success", result.Success),
		attribute.Int64("duration_ms", result.Duration.Milliseconds()),
	)

	// Record error on span if step failed
	if !result.Success && result.Error != "" {
		telemetry.RecordSpanError(ctx, fmt.Errorf("step %s failed: %s", step.StepID, result.Error))
	}

	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "Step execution completed", map[string]interface{}{
			"request_id":  requestID,
			"operation":   "step_execution_complete",
			"step_id":     step.StepID,
			"agent_name":  step.AgentName,
			"success":     result.Success,
			"duration_ms": result.Duration.Milliseconds(),
			"error":       result.Error,
		})
	}

	return result
}

// findAgentByName finds agent info by name
func (e *SmartExecutor) findAgentByName(name string) *AgentInfo {
	agents := e.catalog.GetAgents()
	for _, agent := range agents {
		if agent.Registration.Name == name {
			return agent
		}
	}
	return nil
}

// findCapabilityEndpoint finds the endpoint for a capability
func (e *SmartExecutor) findCapabilityEndpoint(agent *AgentInfo, capabilityName string) string {
	for _, cap := range agent.Capabilities {
		if cap.Name == capabilityName {
			return cap.Endpoint
		}
	}
	// Default endpoint if not specified
	return fmt.Sprintf("/api/%s", capabilityName)
}

// findCapabilitySchema returns the capability schema for type coercion.
// This is used by Layer 2 (Schema-Based Type Coercion) to get parameter type information.
func (e *SmartExecutor) findCapabilitySchema(agentInfo *AgentInfo, capabilityName string) *EnhancedCapability {
	if agentInfo == nil {
		return nil
	}
	for i := range agentInfo.Capabilities {
		if agentInfo.Capabilities[i].Name == capabilityName {
			return &agentInfo.Capabilities[i]
		}
	}
	return nil
}

// requiresOrchestratorSplit scans plan steps for orchestrator-type capabilities
// with dependent non-orchestrator steps. When detected, the executor must split
// execution into sub-phases: orchestrator steps first, then a refinement LLM call,
// then remaining steps (modified/skipped per refinement).
func (e *SmartExecutor) requiresOrchestratorSplit(ctx context.Context, plan *RoutingPlan) (orchStepIDs map[string]bool, heldStepIDs map[string]bool, needed bool) {
	orchStepIDs = make(map[string]bool)
	heldStepIDs = make(map[string]bool)

	// Pass 1: Identify orchestrator steps by looking up capability type
	for _, step := range plan.Steps {
		capName, _ := step.Metadata["capability"].(string)
		if capName == "" {
			continue
		}
		agentInfo := e.findAgentByName(step.AgentName)
		if agentInfo == nil {
			continue
		}
		capSchema := e.findCapabilitySchema(agentInfo, capName)
		if capSchema != nil && capSchema.Type == core.CapabilityOrchestrator {
			orchStepIDs[step.StepID] = true
		}
	}

	if len(orchStepIDs) == 0 {
		return orchStepIDs, heldStepIDs, false
	}

	// Pass 2: Find non-orchestrator steps that DIRECTLY depend on any orchestrator step.
	// Transitive holding is not needed: if step-2 depends on orch step-1 and step-3
	// depends on step-2, step-3 is implicitly held because findReadySteps won't
	// dispatch it until step-2 completes (which is held until refinement runs).
	for _, step := range plan.Steps {
		if orchStepIDs[step.StepID] {
			continue
		}
		for _, dep := range step.DependsOn {
			if orchStepIDs[dep] {
				heldStepIDs[step.StepID] = true
				break
			}
		}
	}

	needed = len(heldStepIDs) > 0
	return orchStepIDs, heldStepIDs, needed
}

// boolMapKeys extracts keys from a bool map for logging.
func boolMapKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// coerceParameterTypes converts string values to their expected types based on schema.
// This is the core of Layer 2 (Schema-Based Type Coercion) which fixes LLM-generated
// parameters that have incorrect types (e.g., "35.6" instead of 35.6).
// Returns the coerced parameters and a log of coercions performed for debugging.
func coerceParameterTypes(params map[string]interface{}, schema []Parameter) (map[string]interface{}, []string) {
	if params == nil || len(schema) == 0 {
		return params, nil
	}

	// Build schema lookup: parameter name -> expected type
	schemaMap := make(map[string]string)
	for _, p := range schema {
		schemaMap[p.Name] = strings.ToLower(p.Type)
	}

	result := make(map[string]interface{})
	var coercionLog []string

	for key, value := range params {
		expectedType, hasSchema := schemaMap[key]
		if !hasSchema {
			result[key] = value
			continue
		}
		// Literal or bound strings already satisfy a string contract. In
		// particular, JSON-looking application text is not a request to extract
		// an ID. Semantic map extraction remains in the resolver/coerceValue.
		if _, isString := value.(string); isString && expectedType == "string" {
			result[key] = value
			continue
		}

		coerced, wasCoerced := coerceValue(value, expectedType)
		result[key] = coerced

		if wasCoerced {
			coercionLog = append(coercionLog, fmt.Sprintf("%s: %T(%v) -> %T(%v)",
				key, value, value, coerced, coerced))
		}
	}

	return result, coercionLog
}

// coerceValue attempts to convert a value to the expected type.
// Returns the coerced value and whether coercion was performed.
// Supported type conversions:
//   - string -> float64/number: "35.6" -> 35.6
//   - string -> int64/integer: "42" -> 42
//   - string -> bool/boolean: "true" -> true
//   - map -> string: {"code":"EUR","name":"Euro"} -> "EUR" (smart field extraction)
func coerceValue(value interface{}, expectedType string) (interface{}, bool) {
	// Handle string values
	if strVal, isString := value.(string); isString {
		return coerceStringValue(strVal, expectedType)
	}

	// Handle map values - smart field extraction when string is expected
	if mapVal, isMap := value.(map[string]interface{}); isMap {
		if expectedType == "string" {
			if extracted, _, ok := extractPrimaryField(mapVal); ok {
				return extracted, true // Return extracted value and mark as coerced
			}
			// If extraction failed, try JSON serialization as fallback
			// This preserves the original behavior of converting maps to JSON strings
		}
		// For non-string expected types, return map as-is
		return value, false
	}

	// Other non-string types, return as-is
	return value, false
}

// coerceStringValue handles coercion of string values to expected types.
func coerceStringValue(strVal string, expectedType string) (interface{}, bool) {
	switch expectedType {
	case "number", "float64", "float", "double":
		if f, err := strconv.ParseFloat(strVal, 64); err == nil {
			return f, true
		}

	case "integer", "int", "int64", "int32":
		if i, err := strconv.ParseInt(strVal, 10, 64); err == nil {
			return i, true
		}

	case "boolean", "bool":
		if b, err := strconv.ParseBool(strVal); err == nil {
			return b, true
		}

	case "string":
		// Check if this is a JSON object string that we should extract a field from
		// This handles cases where template substitution converted a complex object to JSON
		// e.g., '{"code":"EUR","name":"Euro"}' -> we want to extract "EUR"
		if strings.HasPrefix(strVal, "{") && strings.HasSuffix(strVal, "}") {
			var parsed map[string]interface{}
			if err := json.Unmarshal([]byte(strVal), &parsed); err == nil {
				if extracted, _, ok := extractPrimaryField(parsed); ok {
					return extracted, true
				}
			}
		}
		// Already a string, no coercion needed
		return strVal, false
	}

	// Coercion failed or not applicable, return original
	return strVal, false
}

// extractPrimaryField attempts to extract a primary/identifier field from a map.
// This handles the common case where LLM resolves a template to a complex object
// (e.g., {"code":"EUR","name":"Euro","symbol":"€"}) but the downstream tool
// expects just the identifier (e.g., "EUR").
//
// Extraction priority (based on common API conventions):
//  1. Single-field maps: use the only field (unambiguous)
//  2. "code" field: common for currencies, countries, statuses
//  3. "id" field: common for identifiers
//  4. "value" field: common for value wrappers
//  5. "name" field: common for labels/names
//  6. "key" field: common for key-value pairs
//
// Returns the extracted value, the field name used, and whether extraction succeeded.
// Only extracts string values to avoid type confusion.
func extractPrimaryField(m map[string]interface{}) (string, string, bool) {
	if len(m) == 0 {
		return "", "", false
	}

	// Priority 1: Single-field maps are unambiguous
	if len(m) == 1 {
		for k, v := range m {
			if strVal, ok := v.(string); ok {
				return strVal, k, true
			}
		}
	}

	// Priority 2-6: Try common identifier fields in order of priority
	priorityFields := []string{"code", "id", "value", "name", "key"}
	for _, field := range priorityFields {
		if v, exists := m[field]; exists {
			if strVal, ok := v.(string); ok {
				return strVal, field, true
			}
		}
	}

	// Also check case-insensitive matches (LLMs sometimes use different cases)
	lowerMap := make(map[string]interface{})
	for k, v := range m {
		lowerMap[strings.ToLower(k)] = v
	}
	for _, field := range priorityFields {
		if v, exists := lowerMap[field]; exists {
			if strVal, ok := v.(string); ok {
				return strVal, field, true
			}
		}
	}

	return "", "", false
}

// isTypeRelatedError detects errors that can be corrected by requesting the LLM to fix parameters.
// This is used by Layer 3 (Validation Feedback) to detect:
// - Type errors (e.g., string instead of number)
// - Validation errors (e.g., "must be greater than 0", "is required")
// - Value constraint errors (e.g., "out of range", "invalid format")
// When these errors are detected, the orchestrator will ask the AI to analyze
// the error and generate corrected parameters.
func isTypeRelatedError(err error, responseBody string) bool {
	// Type-related error patterns (original Layer 3)
	typeErrorPatterns := []string{
		"cannot unmarshal string into",
		"cannot unmarshal number into",
		"cannot unmarshal bool into",
		"json: cannot unmarshal",
		"type mismatch",
		"invalid type",
		"expected number",
		"expected string",
		"expected boolean",
		"expected integer",
		"expected float",
		"invalid value",
	}

	// Validation error patterns (enhanced - catches business logic validation)
	validationErrorPatterns := []string{
		"must be greater than",
		"must be less than",
		"must be positive",
		"must be non-negative",
		"must be at least",
		"must be at most",
		"is required",
		"missing required",
		"cannot be empty",
		"cannot be zero",
		"cannot be null",
		"cannot be negative",
		"invalid format",
		"out of range",
		"invalid_request", // Common API error code
		"bad request",
		"validation failed",
		"constraint violation",
	}

	errStr := strings.ToLower(err.Error() + " " + responseBody)

	// Check type error patterns
	for _, pattern := range typeErrorPatterns {
		if strings.Contains(errStr, strings.ToLower(pattern)) {
			return true
		}
	}

	// Check validation error patterns
	for _, pattern := range validationErrorPatterns {
		if strings.Contains(errStr, strings.ToLower(pattern)) {
			return true
		}
	}

	return false
}

// shouldAttemptAICorrection determines if an error should trigger LLM-powered correction.
// This identifies candidates for the legacy callback, subject to caller eligibility gates:
// 1. Type-related errors: Pattern matching for common type mismatches
// 2. Structured Retryable errors: Parse ToolResponse and check Error.Retryable flag
//
// A positive result does not override HTTP status, retry policy, HITL approval, or retry budgets.
func shouldAttemptAICorrection(err error, responseBody string) bool {
	// Strategy 1: Check for type-related error patterns (legacy support)
	if isTypeRelatedError(err, responseBody) {
		return true
	}

	// Strategy 2: Check for structured ToolResponse with Retryable=true
	if isRetryableToolError(responseBody) {
		return true
	}

	return false
}

// isRetryableToolError parses the response body as a ToolResponse and checks
// if the error is marked as retryable. The caller separately decides whether
// HTTP status and execution policy permit correction.
//
// Expected format:
//
//	{
//	  "success": false,
//	  "error": {
//	    "code": "INVALID_CURRENCY",
//	    "message": "Currency not found",
//	    "retryable": true,
//	    ...
//	  }
//	}
func isRetryableToolError(responseBody string) bool {
	policy := componentRetryPolicy(responseBody)
	return policy != nil && *policy
}

// isNonRetryableToolError parses the response body as a ToolResponse and checks
// if the error is explicitly marked as non-retryable (retryable: false).
// This is used to prevent blind retries when a tool indicates the error cannot
// be fixed by retrying with the same input.
//
// Examples of non-retryable errors:
//   - LOCATION_NOT_FOUND: Location doesn't exist, retrying won't help
//   - INVALID_SYMBOL: Stock symbol is invalid, no point retrying
//   - COUNTRY_NOT_FOUND: Country doesn't exist in the database
//
// Returns true if the response explicitly has success:false AND retryable:false
func isNonRetryableToolError(responseBody string) bool {
	policy := componentRetryPolicy(responseBody)
	return policy != nil && !*policy
}

// extractHTTPStatusFromError extracts the HTTP status code from an error message.
// The error format from callComponentWithBody is: "component returned status %d: %s"
// Returns the HTTP status code, or 0 if it cannot be extracted.
func extractHTTPStatusFromError(err error) int {
	if err == nil {
		return 0
	}
	var failure *componentHTTPError
	if errors.As(err, &failure) {
		return failure.status
	}

	errStr := err.Error()

	// Pattern: "component returned status XXX:"
	statusPattern := regexp.MustCompile(`status (\d{3})`)
	matches := statusPattern.FindStringSubmatch(errStr)
	if len(matches) >= 2 {
		status, parseErr := strconv.Atoi(matches[1])
		if parseErr == nil {
			return status
		}
	}

	return 0
}

// sanitizeExecutionError protects the observable error message while retaining
// the original cause for in-process errors.Is/errors.As control flow. The
// lifecycle intentionally serializes only the sanitized message when the error
// is normalized into StepResult and persisted execution state.
func sanitizeExecutionError(err error) error {
	return core.RedactSensitiveError(err)
}

// ============================================================================
// Component HTTP Call Functions
// ============================================================================
// These functions implement the HTTP communication layer for tools and agents.
// Tools and agents have different request format expectations:
//   - Tools: expect raw parameters {"location": "Tokyo", "units": "metric"}
//   - Agents: expect parameters wrapped in "data" field {"data": {...params...}}
//
// Architecture:
//   callTool()        → callComponentWithBody() (shared HTTP logic)
//   callAgentService() → callComponentWithBody() (shared HTTP logic)
// ============================================================================

// callComponentWithBody is the shared HTTP logic for calling any component (tool or agent).
// It handles request creation, tracing, response reading, and error handling.
// The body parameter should already be marshaled JSON with the correct format.
// Returns: (successResponse, errorResponseBody, error)
func (e *SmartExecutor) callComponentWithBody(ctx context.Context, url string, body []byte) (string, string, error) {
	// Log request details at DEBUG level
	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "HTTP request to component", map[string]interface{}{
			"request_id":  observationRequestID(ctx),
			"operation":   "component_http_request",
			"url":         e.logDestination(url),
			"method":      "POST",
			"body_length": len(body),
		})
	}

	// Create request.
	// #nosec G704 -- component URL is resolved from trusted registry/discovery state.
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		if e.credentials != nil {
			telemetry.RecordSpanError(ctx, ErrActionDenied)
			return "", "", stopCredentials(ctx, ErrActionDenied)
		}
		return "", "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	defaults := e.getPropagatedHeaders()
	if e.credentials == nil {
		// OAuth Bearer token: per-request context token takes priority over configured token.
		// Scenario 1 (user pass-through): token set via WithOAuthToken(ctx, token)
		// Scenario 2 (M2M): token set via OrchestratorConfig.OAuthToken / TRUVAG3_OAUTH_TOKEN
		if token := GetOAuthToken(ctx); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else if configToken := e.getOAuthToken(); configToken != "" {
			req.Header.Set("Authorization", "Bearer "+configToken)
		}

		// Propagated headers: config defaults first, then context overrides.
		// Reserved headers (Authorization, Content-Type, X-TruvaG3-*) are skipped
		// to prevent accidental override of framework-managed headers.
		for _, headers := range []map[string]string{defaults, GetPropagatedHeaders(ctx)} {
			for k, v := range headers {
				if !isReservedPropagationHeader(k) {
					req.Header.Set(k, v)
				}
			}
		}
	}

	// Propagate orchestration context as explicit framework headers. The traced
	// HTTP client also propagates W3C baggage; these headers are the
	// telemetry-independent fallback for framework receivers.
	setOutboundRequestIDs(ctx, req)
	if conversationID := conversationIDForOutboundHeader(ctx); conversationID != "" {
		req.Header.Set("X-TruvaG3-Conversation-ID", conversationID)
	}
	if stepID := core.GetStepID(ctx); stepID != "" {
		req.Header.Set("X-TruvaG3-Step-ID", stepID)
	}
	// Propagate agent name so tools can identify the requesting agent.
	// Used by schedule_task to default target_agent to the calling agent.
	if baggage := telemetry.GetBaggage(ctx); baggage != nil {
		if agentName := baggage["agent_name"]; agentName != "" {
			req.Header.Set("X-TruvaG3-Agent-Name", agentName)
		}
	}
	// Propagate phase number for agent-side LLM debug recording.
	// Agents use this to tag their LLM calls with the correct phase.
	if baggage := telemetry.GetBaggage(ctx); baggage != nil {
		if phaseNum := baggage["phase_number"]; phaseNum != "" {
			req.Header.Set("X-TruvaG3-Phase-Number", phaseNum)
		}
	}
	// Propagate plan_id and original_request_id so tool-side spans can be
	// joined back to the orchestrator plan and the original (non-resume)
	// request without log correlation. Read by the tool framework's
	// TracingMiddleware and stamped onto the tool's server span.
	if baggage := telemetry.GetBaggage(ctx); baggage != nil {
		if planID := baggage["plan_id"]; planID != "" {
			req.Header.Set("X-TruvaG3-Plan-ID", planID)
		}
	}
	// Propagate investigation owner for nested agent delegation.
	// When a parent orchestrator delegates to a child orchestrator agent,
	// the child's MemoryEnrichmentHook uses this header to skip claiming
	// the same entity (the parent already holds the investigation claim).
	if baggage := telemetry.GetBaggage(ctx); baggage != nil {
		if owner := baggage["investigation_owner"]; owner != "" {
			req.Header.Set("X-TruvaG3-Investigation-Owner", owner)
		}
	}

	var resp *http.Response
	if e.credentials != nil {
		call, _ := ctx.Value(credentialCallKey{}).(*credentialCall)
		if call == nil {
			telemetry.RecordSpanError(ctx, ErrActionDenied)
			return "", "", stopCredentials(ctx, ErrActionDenied)
		}
		resp, err = e.credentials.send(req, body, call.operation, call, defaults)
	} else {
		// #nosec G704 -- component URL is resolved from trusted registry/discovery state.
		resp, err = e.httpClient.Do(req)
	}
	if err != nil {
		return "", "", fmt.Errorf("request failed: %w", err)
	}
	receivedAt := time.Now().UTC()
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && e.logger != nil {
			e.logger.WarnWithContext(ctx, "Error closing response body", map[string]interface{}{
				"operation":  "component_response_close",
				"request_id": observationRequestID(ctx),
				"url":        e.logDestination(url),
				"error":      "response body close failed",
				"error_type": "response_close",
			})
		}
	}()

	// Read response body (always, even on error - needed for type error detection)
	respBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		if e.credentials != nil {
			return "", "", uncertainComponentResponse(ctx, resp.StatusCode)
		}
		return "", "", &componentHTTPError{cause: fmt.Errorf("failed to read response body: %w", readErr),
			status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After"), receivedAt: receivedAt}
	}
	respBodyStr := string(respBody)

	// Check status code — any 2xx is success.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", respBodyStr, &componentHTTPError{cause: fmt.Errorf("component returned status %d: %s", resp.StatusCode, respBodyStr),
			status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After"), receivedAt: receivedAt}
	}

	// Parse successful response
	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil || (e.credentials != nil && result == nil) {
		if e.credentials != nil {
			return "", "", uncertainComponentResponse(ctx, resp.StatusCode)
		}
		return "", respBodyStr, fmt.Errorf("failed to decode response: %w", err)
	}

	responseBytes, err := json.Marshal(result)
	if err != nil {
		return "", respBodyStr, fmt.Errorf("failed to marshal response: %w", err)
	}

	return string(responseBytes), respBodyStr, nil
}

func conversationIDForOutboundHeader(ctx context.Context) string {
	coreCandidate := core.GetConversationIDCandidate(ctx)
	if coreCandidate.Present {
		if coreCandidate.RejectionReason != core.ConversationIDValidationNone {
			return ""
		}
		if core.ValidateConversationID(coreCandidate.Value) != core.ConversationIDValidationNone {
			return ""
		}
		return coreCandidate.Value
	}

	conversationID := telemetry.GetBaggage(ctx)[MetadataConversationID]
	if core.ValidateConversationID(conversationID) != core.ConversationIDValidationNone {
		return ""
	}
	return conversationID
}

// callTool sends an HTTP request to a tool with raw parameters.
// Tools expect flat JSON: {"location": "Tokyo", "units": "metric"}
// This is the standard format for all TruvaG3 tools.
func (e *SmartExecutor) callTool(ctx context.Context, url string, parameters map[string]interface{}) (string, string, error) {
	// Tools receive raw parameters directly
	body, err := json.Marshal(parameters)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal tool parameters: %w", err)
	}

	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "Calling tool with raw parameters", map[string]interface{}{
			"request_id": observationRequestID(ctx),
			"operation":  "call_tool",
			"url":        e.logDestination(url),
			"parameters": parameters,
		})
	}

	return e.callComponentWithBody(ctx, url, body)
}

// callAgentService sends an HTTP request to an agent with wrapped parameters.
// Agents expect parameters wrapped in a "data" field: {"data": {...params...}}
// This wrapper format is expected by BaseAgent handlers in the core module.
func (e *SmartExecutor) callAgentService(ctx context.Context, url string, parameters map[string]interface{}) (string, string, error) {
	// Agents expect parameters wrapped in a "data" field
	wrapped := map[string]interface{}{"data": parameters}
	body, err := json.Marshal(wrapped)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal agent parameters: %w", err)
	}

	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "Calling agent with wrapped parameters", map[string]interface{}{
			"request_id": observationRequestID(ctx),
			"operation":  "call_agent_service",
			"url":        e.logDestination(url),
			"parameters": parameters,
			"wrapped":    true,
		})
	}

	return e.callComponentWithBody(ctx, url, body)
}

// ExecuteStep executes a single routing step (interface method).
// SmartExecutor requires metadata.capability to be a nonblank string; parameters
// may be omitted. Invalid capability identity fails before resolution or dispatch.
func (e *SmartExecutor) ExecuteStep(ctx context.Context, step RoutingStep) (*StepResult, error) {
	if e.credentials != nil {
		if e.unsupportedCredentialPath(ctx) || len(GetCompletedSteps(ctx)) != 0 {
			telemetry.RecordSpanError(ctx, ErrActionDenied)
			return nil, ErrActionDenied
		}
		ctx = context.WithValue(withCredentialRun(ctx), credentialCallKey{}, newCredentialCalls(1)[0])
	}
	result := e.executeStep(ctx, step)
	if e.credentials != nil {
		if err := credentialFailure(ctx); err != nil {
			return &result, err
		}
	}
	if !result.Success {
		return nil, fmt.Errorf("%s", result.Error)
	}
	return &result, nil
}

// SetMaxConcurrency sets the maximum number of parallel executions
func (e *SmartExecutor) SetMaxConcurrency(max int) {
	e.maxConcurrency = max
	// Recreate semaphore with new size
	e.semaphore = make(chan struct{}, max)
}

// SetHTTPTimeout sets the HTTP client timeout for outbound tool/agent calls.
// This allows the orchestrator to propagate config.ExecutionOptions.TotalTimeout.
func (e *SmartExecutor) SetHTTPTimeout(timeout time.Duration) {
	if timeout > 0 {
		e.httpClient.Timeout = timeout
		if e.credentials != nil {
			e.credentials.timeout = timeout
		}
	}
}

// SetOrchestratorStepTimeout sets the extended timeout for orchestrator capability calls.
// Orchestrator capabilities may block on HITL approval, requiring a longer timeout
// than the standard HTTP client timeout. This timeout is used as a per-request context
// deadline, overriding the shared httpClient.Timeout for orchestrator steps only.
func (e *SmartExecutor) SetOrchestratorStepTimeout(timeout time.Duration) {
	if timeout > 0 {
		e.orchestratorStepTimeout = timeout
	}
}

// SetPlanRefiner configures post-orchestrator plan refinement.
// When set, the executor detects orchestrator steps with dependent non-orchestrator
// steps and triggers a refinement LLM call after orchestrator steps complete.
// Pass nil to disable.
func (e *SmartExecutor) SetPlanRefiner(refiner *PlanRefiner) {
	e.planRefiner = refiner
}

// applyRefinementDecisions processes refinement decisions for held steps.
// SKIP: marks step completed with Skipped=true, invokes callbacks.
// MODIFY: updates step metadata in the plan before normal dispatch.
// EXECUTE: no-op — step dispatches normally.
func (e *SmartExecutor) applyRefinementDecisions(
	ctx context.Context,
	plan *RoutingPlan,
	decisions []RefinementDecision,
	stepResults map[string]*StepResult,
	executed map[string]bool,
	result *ExecutionResult,
	resultsMutex *sync.Mutex,
	requestID string,
) {
	decisionMap := make(map[string]*RefinementDecision, len(decisions))
	for i := range decisions {
		decisionMap[decisions[i].StepID] = &decisions[i]
	}

	for i := range plan.Steps {
		step := &plan.Steps[i]
		decision, ok := decisionMap[step.StepID]
		if !ok {
			continue
		}

		switch decision.Action {
		case RefinementSkip:
			capName, _ := step.Metadata["capability"].(string)
			skippedResult := StepResult{
				StepID:      step.StepID,
				AgentName:   step.AgentName,
				Capability:  capName,
				Namespace:   step.Namespace,
				Instruction: step.Instruction,
				Response:    fmt.Sprintf("Skipped: %s", decision.Reason),
				Success:     true, // Skipped = successful (orchestrator did the work)
				Skipped:     true,
				SkipReason:  decision.Reason,
				StartTime:   time.Now(),
				EndTime:     time.Now(),
				Duration:    0,
			}

			resultsMutex.Lock()
			annotateStepExecution(&skippedResult, requestID)
			stepResults[step.StepID] = &skippedResult
			result.Steps = append(result.Steps, skippedResult)
			skippedStepIndex := len(result.Steps) - 1
			executed[step.StepID] = true
			resultsMutex.Unlock()

			// Invoke callbacks so UI receives step events
			e.safeInvokeStepCallback(ctx, e.onStepComplete, skippedStepIndex, len(plan.Steps), *step, skippedResult)
			if ctxCallback := GetStepCallback(ctx); ctxCallback != nil {
				e.safeInvokeStepCallback(ctx, ctxCallback, skippedStepIndex, len(plan.Steps), *step, skippedResult)
			}

			telemetry.AddSpanEvent(ctx, "executor.step.skipped_by_refinement",
				attribute.String("request_id", requestID),
				attribute.String("step_id", step.StepID),
				attribute.String("agent_name", step.AgentName),
				attribute.String("skip_reason", decision.Reason),
			)
			telemetry.Counter("orchestration.plan_refinement.steps_skipped",
				"module", telemetry.ModuleOrchestration,
			)

			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "Step skipped by plan refinement", map[string]interface{}{
					"operation":   "step_skipped_by_refinement",
					"request_id":  requestID,
					"plan_id":     plan.PlanID,
					"step_id":     step.StepID,
					"agent_name":  step.AgentName,
					"skip_reason": decision.Reason,
				})
			}

		case RefinementModify:
			// Guard against nil Metadata (defensive — planner always populates, but be safe)
			if step.Metadata == nil {
				step.Metadata = make(map[string]interface{})
			}
			// Preserve original capability for audit in execution store
			if decision.NewCapability != "" {
				step.Metadata["original_capability"] = step.Metadata["capability"]
				step.Metadata["capability"] = decision.NewCapability
				step.Metadata["modified_by"] = "plan_refinement"
			}
			if decision.NewParameters != nil {
				step.Metadata["original_parameters"] = step.Metadata["parameters"]
				step.Metadata["parameters"] = decision.NewParameters
			}
			telemetry.Counter("orchestration.plan_refinement.steps_modified",
				"module", telemetry.ModuleOrchestration,
			)
			if e.logger != nil {
				e.logger.InfoWithContext(ctx, "Step modified by plan refinement", map[string]interface{}{
					"operation":      "step_modified_by_refinement",
					"request_id":     requestID,
					"plan_id":        plan.PlanID,
					"step_id":        step.StepID,
					"new_capability": decision.NewCapability,
					"reason":         decision.Reason,
				})
			}

		case RefinementExecute:
			// No-op — step dispatches normally in Round 2
		}
	}
}

// SetOAuthToken sets the default Bearer token for outbound HTTP requests.
// Per-request tokens set via WithOAuthToken(ctx) take priority.
// Executors constructed with credentials ignore both token sources.
//
// Thread-safe: may be called at runtime from a token refresh goroutine
// while requests are in flight. Uses atomic.Value for lock-free reads.
func (e *SmartExecutor) SetOAuthToken(token string) {
	e.oauthToken.Store(token)
}

// getOAuthToken returns the configured default Bearer token (thread-safe).
func (e *SmartExecutor) getOAuthToken() string {
	if v := e.oauthToken.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// SetPropagatedHeaders sets the default custom headers for outbound HTTP requests.
// Per-request headers set via WithPropagatedHeaders(ctx) override these on key conflict.
// Protected sends reject collisions with declared authentication headers.
//
// Thread-safe: defensive copy prevents external mutation after storing.
func (e *SmartExecutor) SetPropagatedHeaders(headers map[string]string) {
	cpy := make(map[string]string, len(headers))
	for k, v := range headers {
		cpy[k] = v
	}
	e.propagatedHeaders.Store(cpy)
}

// getPropagatedHeaders returns the configured default custom headers (thread-safe).
func (e *SmartExecutor) getPropagatedHeaders() map[string]string {
	if v := e.propagatedHeaders.Load(); v != nil {
		return v.(map[string]string)
	}
	return nil
}

// SimpleExecutor is kept for backward compatibility
type SimpleExecutor struct {
	*SmartExecutor
}

// NewExecutor creates a new executor (backward compatibility)
func NewExecutor() *SimpleExecutor {
	// Create a traced HTTP client for distributed tracing support
	tracedClient := telemetry.NewTracedHTTPClient(nil)
	tracedClient.Timeout = 30 * time.Second

	return &SimpleExecutor{
		SmartExecutor: &SmartExecutor{
			maxConcurrency: 5,
			semaphore:      make(chan struct{}, 5),
			httpClient:     tracedClient,
		},
	}
}

// Record ownership before persistence callbacks run. Restored outcomes keep
// their original owner, even across multiple worker takeovers.
func annotateStepExecution(result *StepResult, requestID string) {
	if requestID == "" {
		return
	}
	metadata := cloneInterfaceMap(result.Metadata)
	if metadata == nil {
		metadata = make(map[string]interface{})
	}
	metadata[MetadataKeyExecutionRequestID] = requestID
	result.Metadata = metadata
}
