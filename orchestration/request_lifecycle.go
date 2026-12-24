package orchestration

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

type responseDelivery uint8

const (
	deliverBuffered responseDelivery = iota
	deliverNativeStream
	deliverSimulatedStream
)

type requestRunInput struct {
	Request                string
	Metadata               map[string]interface{}
	Delivery               responseDelivery
	DeliveryFallbackReason string
	Callback               core.StreamCallback
}

type responseDeliveryState struct {
	ChunksDelivered int
	StreamCompleted bool
	PartialContent  bool
	StepResults     []StepResult
	FinishReason    string
}

type requestRunResult struct {
	Response            OrchestratorResponse
	Delivery            responseDeliveryState
	Execution           *ExecutionResult
	ResponseAvailable   bool
	FinalResponseSource string
}

type requestCorrelation struct {
	RequestID         string
	OriginalRequestID string
	ConversationID    string
	Parent            executionParent
}

type phaseRunState struct {
	Result             *phaseLoopResult
	LastPreparation    boundaryPreparation
	PreparationHistory []orchestrationBoundary
}

type orchestrationBoundary uint8

const (
	boundaryInitialPlanning orchestrationBoundary = iota
	boundaryContinuationPlanning
	boundaryRegeneration
	boundarySynthesis
	boundaryResume
)

// boundaryPreparation is a framework-owned, immutable view of the lifecycle
// facts available at a named orchestration boundary. Feature-specific state
// must remain outside this value and attach through a future narrow
// contributor seam.
type boundaryPreparation struct {
	Boundary orchestrationBoundary
	Snapshot executionRunSnapshot
}

type boundaryPreparer func(context.Context, orchestrationBoundary) (context.Context, error)
type boundaryPreparerContextKey struct{}
type executionRunSnapshotContextKey struct{}

// boundaryPreparationError distinguishes a lifecycle-boundary failure from an
// ordinary planner failure. Callers may preserve planner retries without
// retrying work that failed before the model boundary was reached.
type boundaryPreparationError struct {
	boundary orchestrationBoundary
	cause    error
}

func (err *boundaryPreparationError) Error() string {
	if err == nil || err.cause == nil {
		return "orchestration boundary preparation failed"
	}
	return err.cause.Error()
}

func (err *boundaryPreparationError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

func withBoundaryPreparer(ctx context.Context, prepare boundaryPreparer) context.Context {
	return context.WithValue(ctx, boundaryPreparerContextKey{}, prepare)
}

func withExecutionRunSnapshot(ctx context.Context, snapshot executionRunSnapshot) context.Context {
	return context.WithValue(ctx, executionRunSnapshotContextKey{}, snapshot)
}

func prepareOrchestrationBoundary(ctx context.Context, boundary orchestrationBoundary) (context.Context, error) {
	prepare, _ := ctx.Value(boundaryPreparerContextKey{}).(boundaryPreparer)
	if prepare == nil {
		return ctx, nil
	}
	prepared, err := prepare(ctx, boundary)
	if err != nil {
		return prepared, &boundaryPreparationError{boundary: boundary, cause: err}
	}
	return prepared, nil
}

func executionRunSnapshotFromContext(ctx context.Context) executionRunSnapshot {
	snapshot, _ := ctx.Value(executionRunSnapshotContextKey{}).(executionRunSnapshot)
	return snapshot
}

// phaseCoordinator owns the named phase lifecycle. The implementation remains
// delegated to the characterized phase loop while extraction proceeds along
// lifecycle facts rather than feature-specific callbacks.
type phaseCoordinator struct {
	orchestrator *AIOrchestrator
}

func (c phaseCoordinator) Run(
	ctx context.Context,
	state *executionRunState,
	progress phaseProgressFn,
) (*phaseLoopResult, error) {
	phaseProjections := make(map[int]*skillPromptProjection)
	ctx = withBoundaryPreparer(ctx, func(boundaryCtx context.Context, boundary orchestrationBoundary) (context.Context, error) {
		preparation, err := c.prepareBoundary(boundaryCtx, boundary, state)
		if err != nil {
			return boundaryCtx, err
		}
		if c.orchestrator.skillRuntime == nil || isSkillFreeCheckpointResume(boundaryCtx) {
			return boundaryCtx, nil
		}
		skillState, found := state.skillState()
		if !found {
			return boundaryCtx, newSkillDomainError(ErrSkillIntegrity, "read execution skill state", SkillRef{})
		}
		switch boundary {
		case boundaryInitialPlanning:
			boundaryCtx, skillState, err = c.orchestrator.skillRuntime.prepareInitialBoundary(
				boundaryCtx,
				skillState,
				state.Input.Request,
				state.Pipeline.Enrichments,
				max(preparation.Snapshot.PhaseNumber, 1),
			)
			if projection, found := skillPromptProjectionFromContext(boundaryCtx); found {
				phaseProjections[max(preparation.Snapshot.PhaseNumber, 1)] = projection
			}
		case boundaryContinuationPlanning:
			var projection *skillPromptProjection
			boundaryCtx, skillState, projection, err = c.orchestrator.skillRuntime.prepareContinuationBoundary(
				boundaryCtx, skillState, state.Input.Request, state.Pipeline.Enrichments,
				preparation.Snapshot, SkillBoundaryContinuation,
			)
			if projection != nil {
				phaseProjections[max(preparation.Snapshot.PhaseNumber, 1)] = projection
			}
		case boundaryRegeneration:
			projection := phaseProjections[max(preparation.Snapshot.PhaseNumber, 1)]
			if projection == nil {
				return boundaryCtx, newSkillDomainError(ErrSkillIntegrity, "reuse regeneration projection", SkillRef{})
			}
			boundaryCtx, err = c.orchestrator.skillRuntime.reuseSkillProjection(
				boundaryCtx, &skillState, projection, SkillBoundaryRegeneration,
			)
		case boundaryResume:
			var projection *skillPromptProjection
			boundaryCtx, skillState, projection, err = c.orchestrator.skillRuntime.prepareContinuationBoundary(
				boundaryCtx, skillState, state.Input.Request, state.Pipeline.Enrichments,
				preparation.Snapshot, SkillBoundaryResume,
			)
			if projection != nil {
				phaseProjections[max(preparation.Snapshot.PhaseNumber, 1)] = projection
			}
		case boundarySynthesis:
			boundaryCtx, skillState, _, err = c.orchestrator.skillRuntime.prepareSynthesisBoundary(
				boundaryCtx, skillState, state.Input.Request, preparation.Snapshot,
			)
		}
		state.setSkillState(skillState)
		if holder, ok := skillExecutionHolderFromContext(boundaryCtx); ok {
			holder.Store(skillState)
		}
		debug := skillState.Debug
		state.Debug.Skills = &debug
		boundaryCtx = withSkillExecutionState(boundaryCtx, skillState)
		if err != nil {
			return boundaryCtx, err
		}
		return boundaryCtx, nil
	})
	state.Context = ctx
	result, err := c.orchestrator.executePhaseLoop(
		ctx,
		state.Input.Request,
		state.Correlation.RequestID,
		state.StartedAt,
		state.Span,
		state.Pipeline,
		progress,
		func(partial *phaseLoopResult) { state.Phase.Result = partial },
	)
	var preparationErr *boundaryPreparationError
	if err != nil && errors.As(err, &preparationErr) {
		// Preserve the boundary contributor's debug snapshot together with
		// any already-admitted work. A later boundary can fail after earlier
		// phases completed; this terminal publisher must not erase them.
		var plan *RoutingPlan
		var executionResult *ExecutionResult
		if result != nil {
			plan, executionResult = result.LastPlan, result.CombinedResult
		}
		if executionResult == nil {
			executionResult = &ExecutionResult{Success: false, TotalDuration: time.Since(state.StartedAt)}
		}
		c.orchestrator.storeTerminalExecutionAsync(
			state.Context,
			state.Input.Request,
			state.Correlation.RequestID,
			plan,
			executionResult,
			nil,
		)
	}
	return result, err
}

func (c phaseCoordinator) prepareBoundary(
	ctx context.Context,
	boundary orchestrationBoundary,
	state *executionRunState,
) (boundaryPreparation, error) {
	if err := ctx.Err(); err != nil {
		return boundaryPreparation{}, err
	}
	preparation := boundaryPreparation{
		Boundary: boundary,
		Snapshot: executionRunSnapshotFromContext(ctx),
	}
	state.Phase.LastPreparation = preparation
	state.Phase.PreparationHistory = append(state.Phase.PreparationHistory, boundary)
	return preparation, nil
}

// synthesisCoordinator owns the synthesis lifecycle boundary and delegates
// only the response-delivery choice. It is deliberately provider- and
// feature-neutral.
type synthesisCoordinator struct {
	orchestrator *AIOrchestrator
}

func (c synthesisCoordinator) Run(state *executionRunState) (*requestRunResult, error) {
	state.Context = withExecutionRunSnapshot(state.Context, state.Snapshot())
	var err error
	state.Context, err = prepareOrchestrationBoundary(state.Context, boundarySynthesis)
	if err != nil {
		return nil, err
	}
	if c.orchestrator.skillRuntime != nil && state.Phase.Result != nil {
		c.orchestrator.storeExecutionAsync(
			state.Context,
			state.Input.Request,
			state.Correlation.RequestID,
			state.Phase.Result.LastPlan,
			state.Phase.Result.CombinedResult,
			nil,
		)
	}

	switch state.Input.Delivery {
	case deliverBuffered:
		response, err := c.orchestrator.synthesizeBuffered(state)
		if response == nil {
			return nil, err
		}
		return &requestRunResult{Response: *response, FinalResponseSource: FinalResponseSourceAfterSynthesisHooks}, err
	case deliverNativeStream:
		response, err := c.orchestrator.synthesizeNativeStreaming(state)
		if response == nil {
			return nil, err
		}
		source := ""
		if response.StreamCompleted {
			source = FinalResponseSourceAfterSynthesisHooks
		}
		return &requestRunResult{
			Response:            response.OrchestratorResponse,
			FinalResponseSource: source,
			Delivery: responseDeliveryState{
				ChunksDelivered: response.ChunksDelivered,
				StreamCompleted: response.StreamCompleted,
				PartialContent:  response.PartialContent,
				StepResults:     response.StepResults,
				FinishReason:    response.FinishReason,
			},
		}, err
	case deliverSimulatedStream:
		response, err := c.orchestrator.synthesizeBuffered(state)
		if response == nil {
			return nil, err
		}
		deliveryState, deliveryErr := deliverUTF8Chunks(response.Response, state.Input.Callback)
		if deliveryErr != nil {
			response.Errors = append(response.Errors, "stream callback stopped delivery")
		}
		return &requestRunResult{Response: *response, Delivery: deliveryState, FinalResponseSource: FinalResponseSourceAfterSynthesisHooks}, errors.Join(err, deliveryErr)
	default:
		return nil, ErrInvalidOrchestratorConfig
	}
}

type usageState struct {
	Accumulator *core.AggregatedTokenUsage
}

type executionDebugState struct {
	Skills *SkillExecutionDebug
}

// executionRunState is the request-local lifecycle owner. Feature-specific
// state is typed and request-scoped; provider clients and content bodies never
// attach to this aggregate.
type executionRunState struct {
	Input                 requestRunInput
	Context               context.Context
	StartedAt             time.Time
	Correlation           requestCorrelation
	Pipeline              *core.PipelineContext
	Phase                 phaseRunState
	Usage                 usageState
	Debug                 executionDebugState
	SkillState            *SkillExecutionState
	Recorder              *executionRecorder
	Resources             *executionResources
	Span                  core.Span
	completionLogged      bool
	completionReason      string
	spanFailed            bool
	streamChunksDelivered int
	postExecutionStarted  bool
}

func (s *executionRunState) setSkillState(state SkillExecutionState) {
	if s == nil {
		return
	}
	copy := cloneSkillExecutionState(state)
	s.SkillState = &copy
}

func (s *executionRunState) skillState() (SkillExecutionState, bool) {
	if s == nil || s.SkillState == nil {
		return SkillExecutionState{}, false
	}
	return cloneSkillExecutionState(*s.SkillState), true
}

func (s *executionRunState) Snapshot() executionRunSnapshot {
	if s == nil {
		return executionRunSnapshot{}
	}
	if s.Phase.Result == nil || s.Phase.Result.CombinedResult == nil {
		return executionRunSnapshot{Correlation: s.Correlation}
	}
	results := make(map[string]*StepResult, len(s.Phase.Result.CombinedResult.Steps))
	ids := make([]string, 0, len(s.Phase.Result.CombinedResult.Steps))
	for index := range s.Phase.Result.CombinedResult.Steps {
		step := s.Phase.Result.CombinedResult.Steps[index]
		stepCopy := step
		results[step.StepID] = &stepCopy
		ids = append(ids, step.StepID)
	}
	snapshot := newExecutionRunSnapshot(s.Phase.Result.CombinedResult.PhaseCount, results, ids, "")
	snapshot.Correlation = s.Correlation
	return snapshot
}

// supportsNativeStreaming preserves dynamic capability checks exposed by
// wrappers while also accepting request-aware streaming-only clients.
func supportsNativeStreaming(client core.AIClient) bool {
	if legacy, ok := client.(core.StreamingAIClient); ok {
		return legacy.SupportsStreaming()
	}
	_, requestAware := client.(core.StreamingAIRequestClient)
	return requestAware
}

// ProcessRequest is the buffered adapter over the shared request runner.
func (o *AIOrchestrator) ProcessRequest(
	ctx context.Context,
	request string,
	metadata map[string]interface{},
) (*OrchestratorResponse, error) {
	response, _, err := o.ProcessRequestWithExecution(ctx, request, metadata)
	return response, err
}

// ProcessRequestWithExecution returns the actual terminal execution alongside
// the application response and error. A partial execution can accompany a nil
// response; no result is invented when execution never produced one.
func (o *AIOrchestrator) ProcessRequestWithExecution(
	ctx context.Context, request string, metadata map[string]interface{},
) (*OrchestratorResponse, *ExecutionResult, error) {
	result, err := o.runRequest(ctx, requestRunInput{
		Request: request, Metadata: metadata, Delivery: deliverBuffered,
	})
	if result == nil {
		return nil, nil, err
	}
	if !result.ResponseAvailable {
		return nil, result.Execution, err
	}
	response := result.Response
	return &response, result.Execution, err
}

// ProcessRequestStreaming selects delivery capability before creating request
// correlation. Simulated delivery therefore does not recursively create a
// second request lifecycle.
func (o *AIOrchestrator) ProcessRequestStreaming(
	ctx context.Context,
	request string,
	metadata map[string]interface{},
	callback core.StreamCallback,
) (*StreamingOrchestratorResponse, error) {
	response, _, err := o.ProcessRequestStreamingWithExecution(ctx, request, metadata, callback)
	return response, err
}

// ProcessRequestStreamingWithExecution uses the same request lifecycle and
// preserves its terminal execution, including synthesis and delivery failures.
func (o *AIOrchestrator) ProcessRequestStreamingWithExecution(
	ctx context.Context, request string, metadata map[string]interface{}, callback core.StreamCallback,
) (*StreamingOrchestratorResponse, *ExecutionResult, error) {
	delivery := deliverSimulatedStream
	fallbackReason := "strategy_non_llm"
	if o.config.SynthesisStrategy == StrategyLLM && supportsNativeStreaming(o.aiClient) {
		delivery = deliverNativeStream
		fallbackReason = ""
	} else if o.config.SynthesisStrategy == StrategyLLM {
		fallbackReason = "client_streaming_unsupported"
	}
	result, err := o.runRequest(ctx, requestRunInput{
		Request: request, Metadata: metadata, Delivery: delivery,
		DeliveryFallbackReason: fallbackReason, Callback: callback,
	})
	if result == nil {
		return nil, nil, err
	}
	if !result.ResponseAvailable {
		return nil, result.Execution, err
	}
	return &StreamingOrchestratorResponse{
		OrchestratorResponse: result.Response,
		ChunksDelivered:      result.Delivery.ChunksDelivered,
		StreamCompleted:      result.Delivery.StreamCompleted,
		PartialContent:       result.Delivery.PartialContent,
		StepResults:          result.Delivery.StepResults,
		FinishReason:         result.Delivery.FinishReason,
	}, result.Execution, err
}

func (o *AIOrchestrator) runRequest(ctx context.Context, input requestRunInput) (runResult *requestRunResult, runErr error) {
	protected := o.executor != nil && o.executor.credentials != nil
	if protected && (o.executor.unsupportedCredentialPath(ctx) || len(GetCompletedSteps(ctx)) != 0) {
		telemetry.RecordSpanError(ctx, ErrActionDenied)
		return nil, ErrActionDenied
	}
	state, err := o.beginRequestRun(ctx, input)
	if err != nil {
		return nil, err
	}
	defer state.Span.End()
	defer o.releaseExecutionRecorder(state.Correlation.RequestID)
	state.Resources = &executionResources{timeout: o.config.executionCleanupTimeout, context: state.Context, logger: o.logger}
	state.Context = context.WithValue(state.Context, executionResourcesKey{}, state.Resources)
	state.Context = context.WithValue(state.Context, executionLifecycleKey{}, &executionLifecycle{observation: ExecutionLifecycleObservation{State: RequestLifecycleRunning, Revision: 1, ObservedAt: state.StartedAt.UTC()}})
	defer func() {
		if value := recover(); value != nil {
			state.Resources.close(state.Context, o.config.executionCleanupTimeout, o.logger)
			// Named return values are not assigned while a panic unwinds. Use
			// the phase coordinator's last diagnostic state before propagating.
			state.completionReason = "panic"
			o.settleRequestLifecycle(state, nil, errors.New("orchestration request panic"))
			o.finishRequestExecution(state, nil, errors.New("orchestration request panic"))
			o.ensureTerminalPipelineHookSnapshot(state, fmt.Errorf("orchestration request panic: %v", value))
			o.publishSettledLifecycle(state)
			recordRunSpanFailure(state)
			o.completeFailedRun(state, nil)
			panic(value)
		}
		state.Resources.close(state.Context, o.config.executionCleanupTimeout, o.logger)
		o.settleRequestLifecycle(state, runResult, runErr)
		runResult = o.finishRequestExecution(state, runResult, runErr)
		if runErr != nil {
			o.ensureTerminalPipelineHookSnapshot(state, runErr)
		}
		o.publishSettledLifecycle(state)
		if runErr != nil && !IsInterrupted(runErr) {
			recordRunSpanFailure(state)
		}
		if !state.completionLogged {
			o.completeFailedRun(state, runErr)
		}
	}()

	gate := newPipelineGate(nil, false)
	if o.skillRuntime != nil {
		var skillState SkillExecutionState
		var cacheContext SkillCacheContext
		var pinErr error
		skillRuntimeActive := !isSkillFreeCheckpointResume(state.Context)
		if checkpointState, priorCacheContext, ok := checkpointSkillStateFromContext(state.Context); ok &&
			!checkpointHasEffectiveSkillState(checkpointState, priorCacheContext) {
			// Explicitly empty compatibility snapshots are causal evidence that
			// this suspended execution was skill-free. Do not attach bindings that
			// were added after the checkpoint was created.
			skillRuntimeActive = false
			state.Context = withSkillFreeCheckpointResume(state.Context)
		} else if ok {
			skillState, cacheContext, pinErr = o.skillRuntime.ResumeCandidates(
				state.Context, checkpointState, priorCacheContext,
			)
		} else if skillRuntimeActive {
			skillState, cacheContext, pinErr = o.skillRuntime.PinCandidates(state.Context)
		}
		if skillRuntimeActive {
			if pinErr != nil {
				state.completionReason = "skill_candidate_pinning_failed"
				if skillState.Pinned != nil {
					holder := newSkillExecutionStateHolder(skillState, cacheContext)
					state.Context = withSkillExecutionHolder(state.Context, holder)
					state.Context = withSkillExecutionState(state.Context, skillState)
					state.setSkillState(skillState)
					debug := skillState.Debug
					state.Debug.Skills = &debug
					o.storeTerminalExecutionAsync(
						state.Context, state.Input.Request, state.Correlation.RequestID,
						nil, nil, nil,
					)
				}
				return nil, pinErr
			}
			holder := newSkillExecutionStateHolder(skillState, cacheContext)
			state.Context = withSkillExecutionHolder(state.Context, holder)
			state.Context = withSkillExecutionState(state.Context, skillState)
			state.setSkillState(skillState)
			debug := skillState.Debug
			state.Debug.Skills = &debug
			gate = newPipelineGate(
				map[string]string{reservedSkillCacheDimension: cacheContext.Fingerprint},
				!cacheContext.ResponseCacheEligible,
			)
			// Persist request-start evidence before hooks can short-circuit the run.
			o.storeExecutionAsync(
				state.Context, state.Input.Request, state.Correlation.RequestID,
				nil, nil, nil,
			)
		}
	} else if checkpointState, priorCacheContext, ok := checkpointSkillStateFromContext(state.Context); ok &&
		checkpointHasEffectiveSkillState(checkpointState, priorCacheContext) {
		state.completionReason = "skill_binding_revoked"
		diagnostic := SkillDiagnostic{
			Code: "skill_binding_revoked", Boundary: SkillBoundaryResume,
			Action: "resume_failed",
		}
		checkpointState.Diagnostics = append(checkpointState.Diagnostics, diagnostic)
		checkpointState.Debug.Diagnostics = append(checkpointState.Debug.Diagnostics, diagnostic)
		cacheContext := SkillCacheContext{}
		if priorCacheContext != nil {
			cacheContext = *priorCacheContext
		}
		holder := newSkillExecutionStateHolder(checkpointState, cacheContext)
		state.Context = withSkillExecutionHolder(state.Context, holder)
		state.Context = withSkillExecutionState(state.Context, checkpointState)
		state.setSkillState(checkpointState)
		debug := checkpointState.Debug
		state.Debug.Skills = &debug
		o.storeTerminalExecutionAsync(
			state.Context, state.Input.Request, state.Correlation.RequestID,
			nil, nil, nil,
		)
		return nil, newSkillDomainError(ErrSkillUnavailable, "resume with skills disabled", SkillRef{})
	}
	// A cached answer cannot complete pending work in a saved plan. Keep hooks
	// running for enrichment and authoritative policy decisions.
	// The application binding has no framework-owned cache identity.
	if protected || GetPlanOverride(state.Context) != nil {
		gate.cacheReadDisabled = true
	}
	state.Context = withResumeStateCapture(state.Context, state.SkillState != nil)
	decision, err := o.runBeforePlanningHooks(
		state.Context,
		state.Pipeline,
		gate,
		reservedSkillCacheDimension,
	)
	if err != nil {
		state.completionReason = "before_planning_failed"
		// No plan was admitted, but the request failed. Preserve that outcome
		// so the existing recorder selects error retention, including rewrites
		// from effects that finish after this boundary.
		o.storeTerminalExecutionAsync(
			state.Context,
			state.Input.Request,
			state.Correlation.RequestID,
			nil,
			&ExecutionResult{Success: false, TotalDuration: time.Since(state.StartedAt)},
			nil,
		)
		return nil, fmt.Errorf("before-planning pipeline contract: %w", err)
	}
	if decision != nil {
		totalUsage, usageByPhase := state.Usage.Accumulator.Snapshot()
		response := o.buildShortCircuitResponse(
			state.Correlation.RequestID,
			input.Request,
			state.Pipeline.Metadata,
			state.Pipeline,
			decision.shortCircuit,
			state.StartedAt,
			&totalUsage,
			usageByPhase,
		)
		if input.Delivery == deliverBuffered {
			executionResult := &ExecutionResult{
				Success:       true,
				TotalDuration: time.Since(state.StartedAt),
			}
			result := &requestRunResult{Response: *response, Execution: executionResult, FinalResponseSource: FinalResponseSourceBeforePlanningShortCircuit}
			o.completeRun(state, result)
			return result, nil
		}
		deliveryState, callbackErr := deliverUTF8Chunks(response.Response, input.Callback)
		if callbackErr != nil {
			response.Errors = append(response.Errors, "stream callback stopped delivery")
		}
		executionResult := &ExecutionResult{
			Success:       callbackErr == nil && !deliveryState.PartialContent,
			TotalDuration: time.Since(state.StartedAt),
		}
		result := &requestRunResult{Response: *response, Delivery: deliveryState, Execution: executionResult, FinalResponseSource: FinalResponseSourceBeforePlanningShortCircuit}
		o.completeRun(state, result)
		return result, callbackErr
	}
	state.Context = core.WithPipelineEnrichments(state.Context, state.Pipeline.Enrichments)

	var progress phaseProgressFn
	if input.Delivery == deliverNativeStream {
		progress = func(phaseNumber, stepsInPhase int) {
			_ = input.Callback(core.StreamChunk{
				Content: fmt.Sprintf("Phase %d complete (%d steps). Planning next phase...", phaseNumber, stepsInPhase),
				Metadata: map[string]interface{}{
					"type": "phase_complete", "phase": phaseNumber, "terminal": false,
				},
			})
		}
	}
	coordinator := phaseCoordinator{orchestrator: o}
	state.Phase.Result, err = coordinator.Run(state.Context, state, progress)
	if err != nil {
		state.completionReason = "execution_failed"
		if IsInterrupted(err) {
			state.completionReason = "interrupted"
		}
		return nil, err
	}

	state.postExecutionStarted = true
	o.runAfterExecutionHooks(state.Context, state.Pipeline, state.Phase.Result.CombinedResult)
	o.markRunSynthesizing(state)

	result, err := (synthesisCoordinator{orchestrator: o}).Run(state)
	if result == nil {
		state.completionReason = "synthesis_failed"
		return nil, err
	}
	o.completeRun(state, result)
	return result, err
}

// executionWithRequestID attributes a terminal result to its owning request
// segment without modifying a phase snapshot's metadata. Nested application
// values retain their existing reference semantics.
func executionWithRequestID(base *ExecutionResult, requestID string) *ExecutionResult {
	if base == nil {
		return nil
	}
	terminal := *base
	terminal.Metadata = make(map[string]interface{}, len(base.Metadata)+1)
	for key, value := range base.Metadata {
		terminal.Metadata[key] = value
	}
	terminal.Metadata[MetadataKeyExecutionRequestID] = requestID
	return &terminal
}

// finishRequestExecution is the single terminal-result boundary for response
// adapters and debug persistence. It never mutates the admitted phase result.
func (o *AIOrchestrator) finishRequestExecution(state *executionRunState, result *requestRunResult, runErr error) *requestRunResult {
	var base *ExecutionResult
	var plan *RoutingPlan
	if result != nil {
		result.ResponseAvailable = true
		base = result.Execution
	}
	if state.Phase.Result != nil {
		plan = state.Phase.Result.LastPlan
		if base == nil {
			base = state.Phase.Result.CombinedResult
		}
	}
	if base == nil {
		return result
	}
	if result == nil {
		result = &requestRunResult{}
	}
	terminal := executionWithRequestID(base, state.Correlation.RequestID)
	terminal.TotalDuration = time.Since(state.StartedAt)
	if runErr != nil || result.Delivery.PartialContent || len(result.Response.Errors) != 0 {
		terminal.Success = false
	}
	result.Execution = terminal
	if !state.postExecutionStarted && (state.completionReason == "execution_failed" || state.completionReason == "interrupted") {
		if holder, ok := pipelineHookExecutionHolderFromContext(state.Context); ok && holder.HasTerminalPublisher() {
			// The phase boundary already published its failed/interrupted result.
			// Return that same observed duration with its admitted-work evidence.
			terminal.TotalDuration = base.TotalDuration
			return result
		}
	}
	if result.ResponseAvailable && result.FinalResponseSource != "" {
		// An application response can be known even if its delivery fails.
		// Preserve the response while keeping execution success false.
		o.storeExecutionWithFinalResponseSourceAsync(state.Context, state.Input.Request, state.Correlation.RequestID, plan, terminal, result.Response.Response, result.FinalResponseSource)
	} else {
		o.storeTerminalExecutionAsync(state.Context, state.Input.Request, state.Correlation.RequestID, plan, terminal, GetCheckpoint(runErr))
	}
	return result
}

// ensureTerminalPipelineHookSnapshot closes the uncommon error paths that end
// before the phase loop has enough state to write its own terminal record. It
// is deliberately limited to requests that actually observed a hook and have
// not already installed a richer terminal publisher.
func (o *AIOrchestrator) ensureTerminalPipelineHookSnapshot(
	state *executionRunState,
	runErr error,
) {
	if state == nil || o.executionStore == nil || runErr == nil {
		return
	}
	holder, ok := pipelineHookExecutionHolderFromContext(state.Context)
	if !ok || !holder.HasExecutions() || holder.HasTerminalPublisher() {
		return
	}

	var plan *RoutingPlan
	var result *ExecutionResult
	if state.Phase.Result != nil {
		plan = state.Phase.Result.LastPlan
		if state.Phase.Result.CombinedResult != nil {
			failedResult := *state.Phase.Result.CombinedResult
			failedResult.Success = false
			result = &failedResult
		}
	}
	var checkpoint *ExecutionCheckpoint
	if IsInterrupted(runErr) {
		checkpoint = GetCheckpoint(runErr)
	} else if result == nil {
		result = &ExecutionResult{Success: false, TotalDuration: time.Since(state.StartedAt)}
	}
	o.storeTerminalExecutionAsync(
		state.Context,
		state.Input.Request,
		state.Correlation.RequestID,
		plan,
		result,
		checkpoint,
	)
}

func checkpointHasEffectiveSkillState(
	state SkillExecutionState,
	cacheContext *SkillCacheContext,
) bool {
	if cacheContext != nil &&
		(cacheContext.Fingerprint != "" || cacheContext.ResponseCacheEligible) {
		return true
	}
	if len(state.ActiveSkills) != 0 || len(state.UnavailableContent) != 0 ||
		len(state.ResourceSelections) != 0 || len(state.Diagnostics) != 0 {
		return true
	}
	if state.Debug.BindingSource != "" || state.Debug.BindingFingerprint != "" ||
		state.Debug.BudgetFingerprint != "" || state.Debug.CacheFingerprint != "" ||
		state.Debug.RuntimePolicy != (SkillRuntimePolicyDebug{}) ||
		len(state.Debug.Candidates) != 0 || len(state.Debug.Activations) != 0 ||
		len(state.Debug.ResourceSelections) != 0 || len(state.Debug.ContentLoads) != 0 ||
		len(state.Debug.Projections) != 0 || len(state.Debug.Diagnostics) != 0 {
		return true
	}
	if state.Pinned == nil {
		return false
	}
	pinned := state.Pinned
	return len(pinned.EffectiveBindings) != 0 || len(pinned.Candidates) != 0 ||
		len(pinned.TrustedExplicitActivations) != 0 || len(pinned.TrustedResourceRequests) != 0 ||
		len(pinned.ExpectedCapabilities) != 0 || len(pinned.DomainOutcomes) != 0 ||
		pinned.CacheFingerprint != "" || pinned.DebugProvenance != (SkillDebugProvenance{})
}

func (o *AIOrchestrator) beginRequestRun(ctx context.Context, input requestRunInput) (*executionRunState, error) {
	if err := o.rejectIfConstructionFailed(ctx, "process_request"); err != nil {
		return nil, err
	}
	startedAt := time.Now()
	requestID := o.newRequestID()
	reportResumeRequestID(ctx, requestID)
	ctx, correlation := o.beginExecutionCorrelation(ctx, requestID)

	if _, resumed := IsResumeMode(ctx); resumed {
		// BuildResumeContext restores checkpoint metadata into context. Hooks
		// run again for this segment and need that identity before acquisition;
		// explicit adapter metadata keeps its existing precedence.
		input.Metadata = mergeMetadata(cloneMetadata(GetMetadata(ctx)), input.Metadata)
	}
	ctx, conversationID, metadata := o.resolveConversationContext(ctx, input.Metadata)
	correlation.ConversationID = conversationID
	ctx = withRequestCorrelation(ctx, correlation)
	input.Metadata = metadata
	if o.config.Name != "" {
		ctx = telemetry.WithBaggage(ctx, "agent_name", o.config.Name)
	}
	ctx = withCheckpointMetadata(ctx, metadata, conversationID)

	originalRequestID := correlation.OriginalRequestID

	// The enclosing span belongs to the transport or application. A handler
	// can run several executions under it, each with its own request identity.
	spanName := "orchestrator.process_request"
	if input.Delivery != deliverBuffered {
		spanName = "orchestrator.process_request_streaming"
	}
	var span core.Span = &core.NoOpSpan{}
	if o.telemetry != nil {
		ctx, span = o.telemetry.StartSpan(ctx, spanName)
	}
	span.SetAttribute("request_id", requestID)
	span.SetAttribute("request_length", len(input.Request))
	span.SetAttribute("streaming", input.Delivery != deliverBuffered)
	if conversationID != "" {
		span.SetAttribute(MetadataConversationID, conversationID)
	}
	span.SetAttribute("original_request_id", originalRequestID)
	if correlation.Parent.RequestID != "" {
		span.SetAttribute("parent_request_id", correlation.Parent.RequestID)
		if correlation.Parent.StepID != "" {
			span.SetAttribute("parent_step_id", correlation.Parent.StepID)
		}
	}

	if o.logger != nil {
		fields := map[string]interface{}{
			"operation":      "process_request",
			"request_id":     requestID,
			"request_length": len(input.Request),
			"metadata_keys":  getMapKeys(metadata),
			"delivery":       input.Delivery.String(),
		}
		if correlation.Parent.RequestID != "" {
			fields["parent_request_id"] = correlation.Parent.RequestID
			if correlation.Parent.StepID != "" {
				fields["parent_step_id"] = correlation.Parent.StepID
			}
		}
		o.logger.InfoWithContext(ctx, "Starting request processing", fields)
	}
	if o.telemetry != nil {
		o.telemetry.RecordMetric("orchestrator.requests.total", 1, map[string]string{
			"module": telemetry.ModuleOrchestration,
			"mode":   string(o.config.RoutingMode),
		})
	}
	if input.DeliveryFallbackReason == "client_streaming_unsupported" {
		if o.logger != nil {
			o.logger.WarnWithContext(ctx, "AI client does not support streaming, using simulated streaming", map[string]interface{}{
				"operation":  "streaming_fallback",
				"request_id": requestID,
				"status":     "fallback",
				"reason":     input.DeliveryFallbackReason,
			})
		}
		telemetry.AddSpanEvent(ctx, "orchestrator.streaming.fallback",
			attribute.String("request_id", requestID),
			attribute.String("reason", input.DeliveryFallbackReason),
		)
	}
	ctx, accumulator := core.WithTokenUsageAccumulator(ctx)
	if o.executionStore != nil {
		ctx = withPipelineHookExecutionHolder(ctx, newPipelineHookExecutionHolder(&o.executionWg))
	}
	pctx := &core.PipelineContext{Request: input.Request, Metadata: metadata, Enrichments: make(map[string]interface{})}
	prepareKnownEnrichments(ctx, metadata, pctx.Enrichments, o.conversationHistoryPreparer)

	return &executionRunState{
		Input:       input,
		Context:     ctx,
		StartedAt:   startedAt,
		Correlation: correlation,
		Pipeline:    pctx,
		Usage:       usageState{Accumulator: accumulator},
		Recorder:    o.executionRecorderFor(requestID),
		Span:        span,
	}, nil
}

func (d responseDelivery) String() string {
	switch d {
	case deliverBuffered:
		return "buffered"
	case deliverNativeStream:
		return "native_stream"
	case deliverSimulatedStream:
		return "simulated_stream"
	default:
		return "unknown"
	}
}

func (o *AIOrchestrator) markRunSynthesizing(state *executionRunState) {
	if o.activityCoordinator == nil {
		return
	}
	if err := updateExecutionActivity(state.Context, o.activityCoordinator, state.Correlation.RequestID, "synthesizing"); err != nil && o.logger != nil {
		o.logger.WarnWithContext(state.Context, "Failed to update activity status", map[string]interface{}{
			"operation": "activity_status_update", "request_id": state.Correlation.RequestID,
			"status": "synthesizing", "error": err.Error(),
		})
	}
}

func (o *AIOrchestrator) completeRun(state *executionRunState, result *requestRunResult) {
	if state == nil || result == nil {
		return
	}
	state.completionLogged = true
	result.Response.ExecutionTime = time.Since(state.StartedAt)
	success := !result.Delivery.PartialContent && len(result.Response.Errors) == 0
	o.updateMetrics(result.Response.ExecutionTime, success)
	o.addToHistory(&result.Response)

	terminationReason := "completed"
	if result.Response.Clarification != nil {
		terminationReason = "clarification"
		telemetry.Histogram("orchestrator.clarification_turn.latency_ms",
			float64(result.Response.ExecutionTime.Milliseconds()),
			"module", telemetry.ModuleOrchestration,
		)
	} else if state.Phase.Result != nil && state.Phase.Result.ForcedTerminal {
		terminationReason = "forced_terminal"
	} else if result.Delivery.PartialContent {
		terminationReason = "partial"
	}

	operation := "process_request_complete"
	message := "Request processing completed"
	latencyOperation := "process_request"
	if state.Input.Delivery != deliverBuffered {
		operation = "streaming_complete"
		message = "Streaming request completed"
		latencyOperation = "process_request_streaming"
	}
	phaseCount := 0
	if state.Phase.Result != nil && state.Phase.Result.CombinedResult != nil {
		phaseCount = state.Phase.Result.CombinedResult.PhaseCount
	}
	status := "success"
	if result.Delivery.PartialContent {
		status = "partial"
	} else if !success {
		status = "error"
	}
	durationMs := result.Response.ExecutionTime.Milliseconds()
	state.Span.SetAttribute("status", status)
	state.Span.SetAttribute("termination_reason", terminationReason)
	state.Span.SetAttribute("duration_ms", durationMs)
	if status == "error" {
		recordRunSpanFailure(state)
	}
	if o.logger != nil {
		fields := map[string]interface{}{
			"operation": operation, "request_id": state.Correlation.RequestID,
			"success": success, "status": status,
			"duration_ms": durationMs, "total_duration_ms": durationMs,
			"termination_reason": terminationReason, "phase_count": phaseCount,
			"chunks_delivered": result.Delivery.ChunksDelivered,
		}
		if status == "error" {
			fields["error"] = "orchestration response completed with errors"
			fields["error_type"] = "request_failed"
			o.logger.ErrorWithContext(state.Context, message, fields)
		} else {
			o.logger.InfoWithContext(state.Context, message, fields)
		}
	}
	if o.telemetry != nil {
		status := "failure"
		if success {
			status = "success"
			o.telemetry.RecordMetric("orchestrator.requests.success", 1, map[string]string{
				"module": telemetry.ModuleOrchestration,
				"mode":   string(o.config.RoutingMode),
			})
		}
		o.telemetry.RecordMetric("orchestrator.latency_ms", float64(result.Response.ExecutionTime.Milliseconds()), map[string]string{
			"module": telemetry.ModuleOrchestration, "operation": latencyOperation, "status": status,
		})
	}
}

func (o *AIOrchestrator) completeFailedRun(state *executionRunState, runErr error) {
	if state == nil || state.completionLogged {
		return
	}
	state.completionLogged = true
	duration := time.Since(state.StartedAt)
	o.updateMetrics(duration, false)
	operation := "process_request_complete"
	message := "Request processing completed"
	latencyOperation := "process_request"
	if state.Input.Delivery != deliverBuffered {
		operation = "streaming_complete"
		message = "Streaming request completed"
		latencyOperation = "process_request_streaming"
	}
	reason := state.completionReason
	if reason == "" {
		reason = "failed"
	}
	phaseCount := 0
	if state.Phase.Result != nil && state.Phase.Result.CombinedResult != nil {
		phaseCount = state.Phase.Result.CombinedResult.PhaseCount
	}
	status := "error"
	if IsInterrupted(runErr) {
		status = "interrupted"
	}
	durationMs := duration.Milliseconds()
	state.Span.SetAttribute("status", status)
	state.Span.SetAttribute("termination_reason", reason)
	state.Span.SetAttribute("duration_ms", durationMs)
	if o.logger != nil {
		fields := map[string]interface{}{
			"operation": operation, "request_id": state.Correlation.RequestID,
			"success": false, "status": status,
			"duration_ms": durationMs, "total_duration_ms": durationMs,
			"termination_reason": reason, "phase_count": phaseCount,
			"chunks_delivered": state.streamChunksDelivered,
		}
		if status == "error" {
			fields["error"] = "orchestration request failed"
			fields["error_type"] = "request_failed"
			o.logger.ErrorWithContext(state.Context, message, fields)
		} else {
			o.logger.InfoWithContext(state.Context, message, fields)
		}
	}
	if o.telemetry != nil {
		o.telemetry.RecordMetric("orchestrator.latency_ms", float64(duration.Milliseconds()), map[string]string{
			"module": telemetry.ModuleOrchestration, "operation": latencyOperation, "status": "failure",
		})
	}
}

func requestFailureReason(state *executionRunState) string {
	if state == nil || state.completionReason == "" {
		return "failed"
	}
	return state.completionReason
}

func recordRunSpanFailure(state *executionRunState) {
	if state == nil || state.Span == nil || state.spanFailed {
		return
	}
	state.spanFailed = true
	state.Span.RecordError(fmt.Errorf("orchestration request failed: %s", requestFailureReason(state)))
	state.Span.SetAttribute("error_type", "request_failed")
}

const simulatedStreamChunkBytes = 50

func deliverUTF8Chunks(content string, callback core.StreamCallback) (responseDeliveryState, error) {
	state := responseDeliveryState{FinishReason: "stop"}
	deliveredBytes := 0
	for deliveredBytes < len(content) {
		end := utf8SafeChunkEnd(content, deliveredBytes, simulatedStreamChunkBytes)
		chunk := core.StreamChunk{
			Content: content[deliveredBytes:end],
			Delta:   true,
			Index:   state.ChunksDelivered,
		}
		state.ChunksDelivered++
		deliveredBytes = end
		if err := callback(chunk); err != nil {
			state.PartialContent = true
			state.FinishReason = "cancelled"
			return state, err
		}
	}

	final := core.StreamChunk{Delta: false, Index: state.ChunksDelivered, FinishReason: "stop"}
	if err := callback(final); err != nil {
		state.PartialContent = true
		state.FinishReason = "cancelled"
		return state, err
	}
	state.StreamCompleted = true
	return state, nil
}

func utf8SafeChunkEnd(content string, start, targetBytes int) int {
	end := start + targetBytes
	if end >= len(content) {
		return len(content)
	}
	for end > start && !utf8.RuneStart(content[end]) {
		end--
	}
	if end == start {
		_, size := utf8.DecodeRuneInString(content[start:])
		return start + size
	}
	return end
}
