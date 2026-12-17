package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

// HandleQuery processes a natural language query using AI orchestration.
// This replaces the old hardcoded HandleTravelResearch workflow.
//
// The AI orchestrator dynamically decides which tools to call based on the query,
// executes them (in parallel where possible via DAG analysis), and synthesizes
// a final response.
//
// Progress is reported at multiple granularities:
//   - Planning phase: AI analyzing the request
//   - Per-tool progress: OnStepComplete callback reports each tool completion
//   - Synthesis phase: AI creating the final response
func (a *AsyncTravelAgent) HandleQuery(
	ctx context.Context,
	task *core.Task,
	reporter core.ProgressReporter,
) error {
	startTime := time.Now()
	planningStart := time.Now()

	// Parse query from input
	query, ok := task.Input["query"].(string)
	if !ok || query == "" {
		return fmt.Errorf("query field is required")
	}

	a.Logger.InfoWithContext(ctx, "Starting AI orchestration", map[string]interface{}{
		"task_id": task.ID,
		"query":   query,
	})

	// Report planning phase
	_ = reporter.Report(&core.TaskProgress{
		CurrentStep: 1,
		TotalSteps:  3, // Planning, Execution, Synthesis (will update after plan is known)
		StepName:    "Planning",
		Percentage:  5,
		Message:     "AI is analyzing request and planning tool calls...",
	})

	// Check if orchestrator is available
	if a.AI == nil {
		// Fallback: No orchestrator, return simple response
		a.Logger.WarnWithContext(ctx, "Orchestrator not available, using fallback", nil)
		task.Result = &QueryResult{
			Query:         query,
			Response:      "AI orchestration is not available. Please ensure an AI provider API key is configured.",
			ToolsUsed:     []string{},
			StepResults:   []StepResultSummary{},
			ExecutionTime: time.Since(startTime).String(),
			Confidence:    0.0,
			Metadata: map[string]interface{}{
				"mode":  "fallback",
				"error": "orchestrator_unavailable",
			},
		}
		return nil
	}

	if !a.orchestratorReady() {
		return fmt.Errorf("orchestrator is not initialized")
	}

	// Parallel steps may report completion concurrently.
	var progressMu sync.Mutex
	var firstStart, lastCompletion time.Time

	// Create orchestrator config with step callback for progress reporting
	config := orchestration.DefaultConfig()
	config.RoutingMode = orchestration.ModeAutonomous
	// Plan and synthesis token limits are read from env vars by DefaultConfig()
	// and stored in PlanAIOptions / SynthesisAIOptions.
	config.ExecutionOptions.TotalTimeout = 5 * time.Minute
	config.ExecutionOptions.StepTimeout = 2 * time.Minute
	config.EnableTelemetry = true

	// Set up step completion callback for per-tool progress
	config.ExecutionOptions.OnStepComplete = func(stepIndex, totalSteps int, step orchestration.RoutingStep, result orchestration.StepResult) {
		progressMu.Lock()
		defer progressMu.Unlock()
		lastCompletion = time.Now()
		if start := lastCompletion.Add(-result.Duration); firstStart.IsZero() || start.Before(firstStart) {
			firstStart = start
		}
		status := "completed"
		if result.Skipped {
			status = "skipped"
		} else if !result.Success {
			status = "failed"
		}

		// Emit per-tool metrics
		telemetry.Counter("async_orchestration.tool_calls", "tool", step.AgentName, "status", status)

		// Report progress to task API
		// Progress: 10% (planning done) + 85% distributed across tools + 5% (synthesis)
		percentage := 10 + int(float64(stepIndex+1)/float64(totalSteps)*85)
		_ = reporter.Report(&core.TaskProgress{
			CurrentStep: stepIndex + 2,  // +1 for planning step, +1 for 1-based indexing
			TotalSteps:  totalSteps + 2, // +2 for planning and synthesis steps
			StepName:    fmt.Sprintf("%s: %s", status, step.AgentName),
			Percentage:  float64(percentage),
			Message:     fmt.Sprintf("Tool %d/%d %s", stepIndex+1, totalSteps, status),
		})

		a.Logger.DebugWithContext(ctx, "Step completed", map[string]interface{}{
			"step_index":  stepIndex,
			"total_steps": totalSteps,
			"tool":        step.AgentName,
			"success":     result.Success,
			"duration":    result.Duration.String(),
		})
	}

	// Create a per-request orchestrator with the callback configured
	deps := orchestration.OrchestratorDependencies{
		Discovery: a.GetDiscovery(),
		AIClient:  a.AI,
		Logger:    a.Logger,
	}

	requestOrch, err := orchestration.CreateOrchestrator(config, deps)
	if err != nil {
		telemetry.Counter("async_orchestration.tasks", "status", "setup_failed")
		return fmt.Errorf("failed to create request orchestrator: %w", err)
	}
	defer requestOrch.Stop()

	// Start the orchestrator to initialize its catalog from discovery
	// This is required because each orchestrator has its own catalog instance
	if err := requestOrch.Start(ctx); err != nil {
		telemetry.Counter("async_orchestration.tasks", "status", "catalog_failed")
		return fmt.Errorf("failed to initialize request orchestrator catalog: %w", err)
	}

	// Execute orchestration (planning + tool execution happens here)
	synthesisStart := time.Now()
	response, execution, err := requestOrch.ProcessRequestWithExecution(ctx, query, map[string]interface{}{
		"task_id": task.ID,
		"mode":    "async",
	})
	if err != nil {
		telemetry.Counter("async_orchestration.tasks", "status", "failed")
		return fmt.Errorf("orchestration failed: %w", err)
	}

	// Callbacks are for progress. Use the final execution for skipped steps,
	// including dependencies that never produced a callback.
	progressMu.Lock()
	planningEnd, synthesisBegin := firstStart, lastCompletion
	progressMu.Unlock()
	var stepResults []StepResultSummary
	if !planningEnd.IsZero() {
		stepResults = append(stepResults, StepResultSummary{ToolName: "ai_planning", Success: true, Duration: max(0, planningEnd.Sub(planningStart)).String()})
	} else {
		synthesisBegin = synthesisStart
	}
	var counts ToolStepCounts
	tools := []string{}
	if execution != nil {
		for _, step := range execution.Steps {
			stepResults = append(stepResults, StepResultSummary{ToolName: step.AgentName, Success: step.Success, Skipped: step.Skipped, Duration: step.Duration.String()})
			if step.Skipped {
				counts.Skipped++
				continue
			}
			if step.Success {
				counts.Succeeded++
			} else {
				counts.Failed++
			}
			if step.DispatchCount > 0 && !slices.Contains(tools, step.AgentName) {
				tools = append(tools, step.AgentName)
			}
		}
	}
	stepResults = append(stepResults, StepResultSummary{ToolName: "ai_synthesis", Success: true, Duration: time.Since(synthesisBegin).String()})
	message := fmt.Sprintf("Tool steps: %d succeeded, %d failed, %d skipped", counts.Succeeded, counts.Failed, counts.Skipped)
	if response.Clarification != nil {
		message = "Clarification needed. " + message
	}
	_ = reporter.Report(&core.TaskProgress{
		CurrentStep: len(stepResults), TotalSteps: len(stepResults), StepName: "Complete", Percentage: 100, Message: message,
	})

	// Build result
	duration := time.Since(startTime)
	task.Result = &QueryResult{
		Query:         query,
		Response:      response.Response,
		ToolsUsed:     tools,
		ToolSteps:     counts,
		StepResults:   stepResults,
		ExecutionTime: duration.String(),
		Confidence:    response.Confidence,
		Metadata: map[string]interface{}{
			"request_id":  response.RequestID,
			"mode":        "ai_orchestrated",
			"duration_ms": duration.Milliseconds(),
		},
	}

	// Emit metrics
	telemetry.Counter("async_orchestration.tasks", "status", "completed")
	telemetry.Histogram("async_orchestration.duration_ms", float64(duration.Milliseconds()))
	telemetry.Histogram("async_orchestration.tools_per_query", float64(len(tools)))

	a.Logger.InfoWithContext(ctx, "AI orchestration completed", map[string]interface{}{
		"task_id":     task.ID,
		"query":       query,
		"tools_used":  len(tools),
		"duration_ms": duration.Milliseconds(),
		"confidence":  response.Confidence,
	})

	return nil
}

// HandleLegacyTravelResearch provides backwards compatibility for existing clients
// that use the old "travel_research" task type with structured input.
//
// It converts the structured TravelResearchInput into a natural language query
// and delegates to HandleQuery.
//
// Deprecated: Use "query" task type with natural language input instead.
func (a *AsyncTravelAgent) HandleLegacyTravelResearch(
	ctx context.Context,
	task *core.Task,
	reporter core.ProgressReporter,
) error {
	// Extract destination from legacy input
	destination, ok := task.Input["destination"].(string)
	if !ok || destination == "" {
		return fmt.Errorf("destination is required for legacy travel_research tasks")
	}

	// Build a natural language query from structured input
	query := fmt.Sprintf("I want to travel to %s.", destination)

	// Check for optional fields
	if homeCurrency, ok := task.Input["home_currency"].(string); ok && homeCurrency != "" {
		query += fmt.Sprintf(" My home currency is %s.", homeCurrency)
	}

	if travelDays, ok := task.Input["travel_days"].(float64); ok && travelDays > 0 {
		query += fmt.Sprintf(" I plan to stay for %d days.", int(travelDays))
	}

	if includeNews, ok := task.Input["include_news"].(bool); ok && includeNews {
		query += " Include recent news about the destination."
	}

	if includeStocks, ok := task.Input["include_stocks"].(bool); ok && includeStocks {
		query += " Include travel sector market news."
	}

	query += " Please provide weather forecast, exchange rates, and any relevant travel information."

	a.Logger.InfoWithContext(ctx, "Converting legacy travel_research to query", map[string]interface{}{
		"task_id":     task.ID,
		"destination": destination,
		"query":       query,
	})

	// Replace input with natural language query
	task.Input = map[string]interface{}{
		"query": query,
	}

	// Delegate to HandleQuery
	return a.HandleQuery(ctx, task, reporter)
}
