package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/orchestration/redisprovider"
	"github.com/truvaagents/truva-g3/telemetry"
)

// Declarations precede telemetry initialization. Only metrics with an emission
// owner are declared; framework instruments already cover orchestration calls.
func init() {
	telemetry.DeclareMetrics("devops-chat-agent", telemetry.ModuleConfig{Metrics: []telemetry.MetricDefinition{
		{Name: "chat.requests.total", Type: "counter", Help: "Chat adapter outcomes", Labels: []string{"status", "operation"}},
		{Name: "chat.request.duration_ms", Type: "histogram", Help: "Chat adapter duration in milliseconds", Unit: "milliseconds", Labels: []string{"status", "operation"}},
	}})
}

// The upper bound keeps the response below the manifest's three-second probe timeout.
func chatReadinessTimeout(lookup func(string) (string, bool)) (time.Duration, error) {
	value, present := lookup("TRUVAG3_DEVOPS_CHAT_READINESS_TIMEOUT")
	if !present {
		return 2 * time.Second, nil
	}
	timeout, err := time.ParseDuration(value)
	if err != nil || timeout <= 0 || timeout > 2*time.Second {
		return 0, fmt.Errorf("TRUVAG3_DEVOPS_CHAT_READINESS_TIMEOUT must be positive and at most 2s")
	}
	return timeout, nil
}

func recordChatOutcome(start time.Time, operation, outcome string) {
	telemetry.Counter("chat.requests.total", "status", outcome, "operation", operation)
	telemetry.Histogram("chat.request.duration_ms", float64(time.Since(start).Milliseconds()), "status", outcome, "operation", operation)
}

// Keep provider, tool, and datastore error payloads out of application logs and
// span errors. Lower layers own their provider-specific diagnostics.
func chatFailureType(err error, fallback string) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return fallback
	}
}

func (a *DevOpsChatAgent) configureLoggingAndDebug(connection core.RedisConnectionConfig, keyspace core.RedisKeyspace) error {
	// The wrapped Core Redis client also captures its logger; create it after DI.
	store, err := NewSessionStore(connection, keyspace, 48*time.Hour, 50, a.Logger)
	if err != nil {
		return fmt.Errorf("create session store: %w", err)
	}
	a.sessionStore = store
	if a.aiChainError != nil {
		a.Logger.Warn("AI chain unavailable; single-provider fallback attempted", map[string]interface{}{
			"operation": "ai_initialize", "fallback_available": a.aiFallbackError == nil,
			"error": core.RedactSensitiveText(a.aiChainError.Error()),
		})
	}
	if os.Getenv("TRUVAG3_LLM_DEBUG_ENABLED") != "true" || a.AI == nil {
		return nil
	}
	recorder, err := telemetry.NewRedisLLMCallRecorder(telemetry.WithRecorderLogger(a.Logger), telemetry.WithRecorderKeyspace(keyspace))
	if err != nil {
		a.Logger.Warn("Agent-side LLM debug recording unavailable", map[string]interface{}{"operation": "ai_initialize", "error_type": "recorder_startup"})
		return nil
	}
	a.debugRecorder = recorder
	a.instrumentedClient = ai.NewInstrumentedClient(a.AI, recorder, ai.WithComponentName("devops-chat-agent"), ai.WithInstrumentedLogger(a.Logger), ai.WithInstrumentedTelemetry(telemetry.GetTelemetryProvider()))
	a.AI = a.instrumentedClient
	return nil
}

func configureChatDebugBackends(config *orchestration.OrchestratorConfig, logger core.Logger) (*redisprovider.OwnedBackends, error) {
	var roles []redisprovider.ClientRole
	if config.ExecutionStore.Enabled && config.ExecutionStoreBackend == nil {
		roles = append(roles, redisprovider.ClientRoleExecution)
	}
	if config.LLMDebug.Enabled && config.LLMDebugStore == nil {
		roles = append(roles, redisprovider.ClientRoleLLMDebug)
	}
	if len(roles) == 0 {
		return nil, nil
	}
	owner, err := redisprovider.NewDefaultBackends(logger, redisprovider.WithDefaultBackendRoles(roles...))
	if err != nil {
		return nil, fmt.Errorf("configure chat debug backends: %w", err)
	}
	if err := orchestration.WireOrchestratorBackends(config, owner.Backends()); err != nil {
		_ = owner.Close()
		return nil, err
	}
	return owner, nil
}

type chatOrchestratorInitializer struct {
	agent               *DevOpsChatAgent
	hitl                *HITLInfrastructure
	hitlConfig          orchestration.HITLConfig
	memoryHooks         []core.PipelineHook
	activityCoordinator core.ActivityCoordinator
	skillRegistry       orchestration.SkillRegistry
}

func (r *chatOrchestratorInitializer) Start(ctx context.Context) error {
	interval := time.Second
	if r.agent.Config != nil && r.agent.Config.Discovery.RetryInterval > 0 {
		interval = r.agent.Config.Discovery.RetryInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for r.agent.GetDiscovery() == nil {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := r.agent.InitializeOrchestrator(ctx, r.agent.GetDiscovery(), r.hitl, r.hitlConfig, r.memoryHooks, r.activityCoordinator, r.skillRegistry); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	<-ctx.Done()
	return nil
}

// Reuse the framework's configured shutdown budget for owned recording drains.
func (a *DevOpsChatAgent) shutdownBudget() time.Duration {
	if a.Config != nil && a.Config.HTTP.ShutdownTimeout > 0 {
		return a.Config.HTTP.ShutdownTimeout
	}
	return core.DefaultConfig().HTTP.ShutdownTimeout
}

func (a *DevOpsChatAgent) stopOrchestrator() {
	a.mu.Lock()
	a.orchestratorStopped = true
	orch, backends := a.orchestrator, a.orchestratorBackends
	a.orchestrator, a.orchestratorBackends = nil, nil
	a.mu.Unlock()
	if orch != nil {
		ctx, cancel := context.WithTimeout(context.Background(), a.shutdownBudget())
		defer cancel()
		if err := orch.Shutdown(ctx); err != nil {
			a.Logger.Warn("Orchestrator recordings did not drain", map[string]interface{}{"operation": "shutdown", "error_type": "orchestrator_drain"})
		}
	}
	if err := backends.Close(); err != nil {
		a.Logger.Warn("Orchestrator backend close failed", map[string]interface{}{"operation": "shutdown", "error_type": "backend_close"})
	}
}

func (a *DevOpsChatAgent) closeResources() {
	a.stopOrchestrator()
	if a.instrumentedClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), a.shutdownBudget())
		defer cancel()
		if err := a.instrumentedClient.Shutdown(ctx); err != nil {
			a.Logger.Warn("Agent debug recorder did not drain", map[string]interface{}{"operation": "shutdown", "error_type": "recorder_drain"})
		}
	}
	if a.debugRecorder != nil {
		_ = a.debugRecorder.Close()
	}
	if a.sessionStore != nil {
		_ = a.sessionStore.Close()
	}
	if a.httpClient != nil {
		a.httpClient.CloseIdleConnections()
	}
}
