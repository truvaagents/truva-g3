package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/memory"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"

	// Import AI providers for auto-detection
	_ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
	_ "github.com/truvaagents/truva-g3/ai/providers/gemini"
	_ "github.com/truvaagents/truva-g3/ai/providers/openai"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("DevOps chat agent failed: %v", err)
	}
}

func run() error {
	// 1. Validate configuration (fail fast)
	if err := validateConfig(); err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}
	redisConnection, redisKeyspace, err := resolveRedisRuntime()
	if err != nil {
		return fmt.Errorf("redis configuration error: %w", err)
	}

	// 2. Set component type for service_type labeling in telemetry
	core.SetCurrentComponentType(core.ComponentTypeAgent)

	// 3. Initialize telemetry BEFORE creating agent/AI client (critical for AI spans)
	initTelemetry("devops-chat-agent")
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			log.Println("Telemetry shutdown did not complete")
		}
	}()

	// 4. Create agent AFTER telemetry is initialized
	agent, err := NewDevOpsChatAgent(redisConnection, redisKeyspace)
	if err != nil {
		return fmt.Errorf("create agent: %w", err)
	}
	defer agent.closeResources()
	// Install the host logger before any long-lived dependency captures it.
	middlewareConfig := &telemetry.TracingMiddlewareConfig{
		ExcludedPaths: []string{"/health", "/metrics", "/ready", "/live", "/api/capabilities"},
		RequestFilter: func(r *http.Request) bool {
			return r.Method != http.MethodGet || r.URL.Path != "/hitl/checkpoints"
		},
	}
	if err := agent.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		return fmt.Errorf("register liveness probe: %w", err)
	}
	framework, err := core.NewFramework(agent,
		core.WithName("devops-chat-agent"),
		core.WithPort(getPort()),
		core.WithNamespace(os.Getenv("NAMESPACE")),
		core.WithRedisConnection(redisConnection),
		core.WithDiscovery(true, "redis"),
		core.WithCORSDefaults(),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("devops-chat-agent", middlewareConfig)),
	)
	if err != nil {
		return fmt.Errorf("create framework: %w", err)
	}
	if err := agent.configureLoggingAndDebug(redisConnection, redisKeyspace); err != nil {
		return err
	}
	skillRegistry, skillClients, err := newSkillRegistry(agent.Logger)
	if err != nil {
		return fmt.Errorf("create skill registry: %w", err)
	}
	defer func() {
		if skillClients != nil {
			_ = skillClients.Close()
		}
	}()

	// 4a. Conditionally initialize HITL infrastructure
	hitlConfig := orchestration.DefaultConfig().HITL
	var hitl *HITLInfrastructure
	if hitlConfig.Enabled {
		hitlRedisClient, hitlErr := core.NewRedisUniversalClient(redisConnection)
		if hitlErr != nil {
			return fmt.Errorf("HITL Redis connection failed: %w", hitlErr)
		}
		defer func() { _ = hitlRedisClient.Close() }()
		hitl, hitlErr = SetupHITL(hitlRedisClient, redisKeyspace, "devops-chat-agent", agent.Logger, hitlConfig)
		if hitlErr != nil {
			return fmt.Errorf("HITL setup failed: %w", hitlErr)
		}
		defer func() { _ = hitl.Close() }()
		resumeConfig, configErr := orchestration.LoadResumeCoordinatorRuntimeConfigFromEnvironment(orchestration.DefaultResumeCoordinatorRuntimeConfig(), os.LookupEnv)
		if configErr != nil {
			return fmt.Errorf("HITL resume configuration failed: %w", configErr)
		}
		hitl.Resumer, hitlErr = orchestration.NewResumeCoordinator(hitl.CheckpointStore,
			orchestration.ResumeExecutorFunc(agent.executeApprovedCheckpoint), resumeConfig,
			orchestration.WithResumeLogger(agent.Logger))
		if hitlErr != nil {
			return fmt.Errorf("HITL resume setup failed: %w", hitlErr)
		}
		agent.Logger.Info("HITL enabled", map[string]any{
			"operation": "hitl_setup", "step_sensitive_capabilities": hitlConfig.StepSensitiveCapabilities,
		})
	}

	// 5a. Register HITL endpoints (before framework.Run starts serving)
	if hitl != nil {
		hitlHandler, handlerErr := orchestration.NewHITLHandler(
			hitl.Controller,
			hitl.CheckpointStore,
			orchestration.WithHITLHandlerLogger(agent.Logger),
			orchestration.WithHITLResumer(hitl.Resumer),
		)
		if handlerErr != nil {
			return fmt.Errorf("HITL handler setup failed: %w", handlerErr)
		}
		agent.RegisterHITLCapabilities(hitlHandler)
	}

	// 6. Setup shared agent memory (episodic events, investigation coordination, knowledge)
	// Phase 1 (Redis): episodic + coordination + activity signals + digest cache
	// Phase 2 (Qdrant + embeddings): knowledge search + extraction — requires WithEmbeddingClient
	var memBackends *memory.SharedBackends
	if redisClient, clientErr := core.NewRedisUniversalClient(redisConnection); clientErr != nil {
		agent.Logger.Warn("Shared memory Redis unavailable, running without cross-agent memory", map[string]interface{}{
			"operation":  "shared_memory_setup",
			"status":     "degraded",
			"error":      "redis shared memory startup failed",
			"error_type": "backend_startup",
		})
	} else {
		defer func() { _ = redisClient.Close() }()
		// Phase 2: create embedding client if configured (memory module can't import ai)
		var embedOpt memory.SharedBackendsOption
		embedder, embErr := ai.NewEmbeddingClient(ai.WithEmbeddingLogger(agent.Logger))
		if embErr == nil && embedder != nil {
			embedOpt = memory.WithEmbeddingClient(embedder)
		}

		opts := []memory.SharedBackendsOption{
			memory.WithAgentName("devops-chat-agent"),
			memory.WithDomain("infrastructure"),
			memory.WithRedisDeployment(redisKeyspace.Deployment()),
		}
		if embedOpt != nil {
			opts = append(opts, embedOpt)
		}

		memBackends, err = memory.NewSharedBackends(redisClient, agent.Logger, opts...)
		if err != nil {
			if errors.Is(err, core.ErrInvalidConfiguration) {
				return fmt.Errorf("shared memory configuration failed: %w", err)
			}
			agent.Logger.Warn("Shared memory setup failed, running without cross-agent memory", map[string]interface{}{
				"operation":  "shared_memory_setup",
				"status":     "degraded",
				"error":      "shared memory backend setup failed",
				"error_type": "backend_startup",
			})
		}
	}
	if memBackends != nil {
		defer memBackends.Close()
	}

	// Discovery-dependent initialization shares the framework's cancellation/drain.
	var memoryDeps *core.SharedMemoryDeps
	if memBackends != nil {
		memoryDeps = memBackends.ToDeps()
	}
	memoryHooks, activityCoord, hookErr := orchestration.BuildMemoryHooks(memoryDeps, agent.AI, agent.Logger)
	if hookErr != nil {
		return fmt.Errorf("configure memory hooks: %w", hookErr)
	}
	framework.RegisterRunnable(&chatOrchestratorInitializer{agent: agent, hitl: hitl,
		hitlConfig: hitlConfig, memoryHooks: memoryHooks, activityCoordinator: activityCoord, skillRegistry: skillRegistry})
	defer agent.stopOrchestrator()

	// Register scheduled endpoint BEFORE framework.Run() — HandleFunc rejects
	// registrations after the HTTP server starts. Orchestrator resolved lazily.
	if err := orchestration.RegisterScheduledEndpoint(agent.BaseAgent, func() orchestration.Orchestrator {
		if o := agent.GetOrchestrator(); o != nil {
			return o
		}
		return nil
	}); err != nil {
		agent.Logger.Warn("Failed to register scheduled endpoint", map[string]any{
			"operation": "register_scheduled_endpoint", "error_type": "registration_failed",
			"error": "could not register the scheduled endpoint",
		})
	}

	// 8. Emit startup metrics
	telemetry.Counter("devops_chat_agent.startup_total", "status", "success", "module", "devops-chat-agent")

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// 9b. Reflection Job: bridge episodic events to long-term knowledge
	// Layer 1 wiring — framework manages lifecycle via Runnable interface.
	// Returns nil when Phase 2 backends (Qdrant + embedder) are unavailable.
	if memBackends != nil {
		if reflectionJob, _ := memory.BuildReflectionJob(memBackends.ToDeps(), agent.AI, agent.Logger,
			memory.WithReflectionTelemetry(telemetry.GetTelemetryProvider())); reflectionJob != nil {
			framework.RegisterRunnable(reflectionJob)
		}
	}

	// 10. Run the framework
	agent.Logger.Info("Starting devops-chat-agent", map[string]interface{}{
		"operation": "startup", "port": getPort(),
	})
	if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("run framework: %w", err)
	}
	return nil
}

// validateConfig validates required configuration
func validateConfig() error {
	port, err := strconv.Atoi(os.Getenv("PORT"))
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("PORT must be an integer from 1 to 65535")
	}
	// At least one AI provider key is required
	if os.Getenv("OPENAI_API_KEY") == "" && os.Getenv("ANTHROPIC_API_KEY") == "" {
		log.Println("Warning: No AI provider API key found. Set OPENAI_API_KEY or ANTHROPIC_API_KEY")
	}

	return nil
}

// initTelemetry initializes OpenTelemetry with environment-aware configuration
func initTelemetry(serviceName string) {
	// Detect environment from APP_ENV variable
	env := os.Getenv("APP_ENV")
	if env == "" {
		env = "development" // Safe default
	}

	// Select the appropriate telemetry profile
	var profile telemetry.Profile
	switch env {
	case "production", "prod":
		profile = telemetry.ProfileProduction
	case "staging", "stage":
		profile = telemetry.ProfileStaging
	default:
		profile = telemetry.ProfileDevelopment
	}

	// Use the profile to get base configuration
	config := telemetry.UseProfile(profile)
	config.ServiceName = serviceName

	// Allow environment variables to override specific settings
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
		config.Endpoint = endpoint
	}

	// Initialize telemetry
	if err := telemetry.Initialize(config); err != nil {
		// IMPORTANT: Don't let telemetry failures crash your app!
		log.Println("Telemetry initialization failed; DevOps chat agent will continue without telemetry")
		return
	}

	// Enable framework integration - this allows core components (redis_registry, discovery)
	// to emit metrics like discovery.registrations, discovery.health_checks, etc.
	telemetry.EnableFrameworkIntegration(nil)

}

// getPort returns the server port from PORT environment variable.
// PORT is required - no default to avoid port conflicts between examples.
func getPort() int {
	port, _ := strconv.Atoi(os.Getenv("PORT")) // validated before resource creation
	return port
}
