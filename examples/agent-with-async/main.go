// Package main implements an Async Travel Research Agent that demonstrates
// the TruvaG3 async task system for long-running operations.
//
// This agent showcases:
//   - Async task submission with HTTP 202 + polling pattern
//   - Background worker pool for task processing
//   - Multi-tool orchestration (5 tools: geocoding, weather, news, currency, stock)
//   - Progress reporting during execution
//   - Distributed tracing across async boundaries
//   - Task cancellation support
//
// Deployment Modes (TRUVAG3_MODE env var):
//
//	api      - HTTP server only, enqueues tasks (workers run separately)
//	worker   - Task processing only, minimal /health endpoint
//	<empty>  - Embedded mode: API + workers in same process (local dev)
//
// Production Architecture (TRUVAG3_MODE=api and TRUVAG3_MODE=worker):
//
//	┌─────────────────────────────┐     ┌─────────────────────────────┐
//	│ async-travel-agent-api      │     │ async-travel-agent-worker   │
//	│ (TRUVAG3_MODE=api)           │     │ (TRUVAG3_MODE=worker)        │
//	├─────────────────────────────┤     ├─────────────────────────────┤
//	│ • POST /api/v1/tasks        │     │ • GET /health               │
//	│ • GET /api/v1/tasks/:id     │     │ • BRPOP from Redis queue    │
//	│ • Scale: HTTP request rate  │     │ • Scale: Redis queue depth  │
//	└──────────────┬──────────────┘     └──────────────┬──────────────┘
//	               │         ┌─────────────────┐       │
//	               └────────>│     Redis       │<──────┘
//	                         │  Task Queue     │
//	                         └─────────────────┘
//
// Local Development Architecture (TRUVAG3_MODE= or unset):
//
//	┌─────────────────────────────────────────────────────────────────┐
//	│                    Async Travel Research Agent                   │
//	├─────────────────────────────────────────────────────────────────┤
//	│  HTTP API + Background Workers (same process)                    │
//	└─────────────────────────────────────────────────────────────────┘
//
// Environment Variables:
//
//	TRUVAG3_MODE                    - Deployment mode: api, worker, or empty
//	REDIS_URL                      - Redis connection URL (required)
//	PORT                           - HTTP server port (default: 8098)
//	WORKER_COUNT                   - Number of background workers (default: 3)
//	NAMESPACE                      - Kubernetes namespace for service discovery
//	OPENAI_API_KEY                 - OpenAI API key for AI synthesis
//	APP_ENV                        - Environment: development, staging, production
//	OTEL_EXPORTER_OTLP_ENDPOINT    - OpenTelemetry collector endpoint
//
// Example Usage:
//
//	# Submit a travel research task
//	curl -X POST http://localhost:8098/api/v1/tasks \
//	  -H "Content-Type: application/json" \
//	  -d '{"type":"travel_research","input":{"destination":"Tokyo, Japan"}}'
//
//	# Poll for status
//	curl http://localhost:8098/api/v1/tasks/{task_id}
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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"

	// Import AI providers for auto-detection
	_ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
	_ "github.com/truvaagents/truva-g3/ai/providers/gemini"
	_ "github.com/truvaagents/truva-g3/ai/providers/openai"
)

func asyncTravelTaskQueueConfig(keyspace core.RedisKeyspace) *orchestration.RedisTaskQueueConfig {
	return &orchestration.RedisTaskQueueConfig{
		QueueKey:      keyspace.Plain("tasks", "queue", "async-travel-agent"),
		ProcessingKey: keyspace.Plain("tasks", "processing", "async-travel-agent"),
	}
}

func main() {
	startupStart := time.Now()

	// 1. Get deployment mode
	mode := os.Getenv("TRUVAG3_MODE") // "api", "worker", or "" (embedded)

	// 2. Validate configuration
	if err := validateConfig(); err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	// 3. Set component type for telemetry
	core.SetCurrentComponentType(core.ComponentTypeAgent)

	// 4. Initialize telemetry
	serviceName := "async-travel-agent"
	if mode != "" {
		serviceName = fmt.Sprintf("async-travel-agent-%s", mode)
	}
	initTelemetry(serviceName)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			log.Printf("Warning: Telemetry shutdown error: %v", err)
		}
	}()

	// 5. Resolve one Redis/Valkey topology and DB-0 keyspace for every role.
	redisResolution, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
	if err != nil {
		log.Fatalf("Failed to resolve Redis configuration: %v", err)
	}
	redisClient, err := core.NewRedisUniversalClient(redisResolution)
	if err != nil {
		log.Fatalf("Failed to connect to Redis: %v", err)
	}
	defer redisClient.Close()
	log.Println("Connected to Redis")
	keyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		log.Fatalf("Invalid Redis deployment namespace: %v", err)
	}

	// 6. Create async task infrastructure
	// API and worker pods advertise different Kubernetes services, so they must
	// not derive their shared work queue from TRUVAG3_K8S_SERVICE_NAME.
	taskQueue := orchestration.NewRedisTaskQueue(redisClient, asyncTravelTaskQueueConfig(keyspace))
	taskStoreConfig := orchestration.DefaultRedisTaskStoreConfig()
	taskStoreConfig.KeyPrefix = keyspace.Plain("tasks")
	taskStore := orchestration.NewRedisTaskStore(redisClient, &taskStoreConfig)

	// 7. Get port configuration
	port := 8098
	if portStr := os.Getenv("PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			port = p
		}
	}

	// 8. Run based on deployment mode
	switch mode {
	case "api":
		runAPIMode(redisResolution, redisClient, taskQueue, taskStore, port, startupStart)
	case "worker":
		runWorkerMode(keyspace, redisClient, taskQueue, taskStore, port, startupStart)
	default:
		runEmbeddedMode(redisResolution, redisClient, taskQueue, taskStore, port, startupStart)
	}
}

// runAPIMode runs HTTP API server only (no workers)
// Workers are deployed separately with TRUVAG3_MODE=worker
func runAPIMode(redisConnection core.RedisConnectionConfig, redisClient redis.UniversalClient, taskQueue *orchestration.RedisTaskQueue, taskStore *orchestration.RedisTaskStore, port int, startupStart time.Time) {
	probes, probeErr := loadProbeConfig()
	if probeErr != nil {
		log.Fatal(probeErr)
	}
	log.Println("Starting in API mode (HTTP server only, workers run separately)")

	// Create the agent
	agent, err := NewAsyncTravelAgent(redisClient)
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}
	if err := agent.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		log.Fatalf("Register liveness probe: %v", err)
	}
	if err := agent.HandleFunc("/ready", newReadinessHandler(probes, redisClient, func() bool {
		return true
	})); err != nil {
		log.Fatalf("Register readiness probe: %v", err)
	}

	// Create Task API handler
	taskAPI := orchestration.NewTaskAPIHandler(taskQueue, taskStore, agent.Logger)

	// Register task API handlers
	if err := agent.HandleFunc("/api/v1/tasks", taskAPI.HandleSubmit); err != nil {
		log.Fatalf("Failed to register task submit handler: %v", err)
	}
	if err := agent.HandleFunc("/api/v1/tasks/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") && r.Method == "POST" {
			taskAPI.HandleCancel(w, r)
		} else if r.Method == "GET" {
			taskAPI.HandleGetTask(w, r)
		}
	}); err != nil {
		log.Fatalf("Failed to register task handler: %v", err)
	}

	// Create framework (HTTP server only)
	framework, err := core.NewFramework(agent.BaseAgent,
		core.WithName("async-travel-agent-api"),
		core.WithPort(port),
		core.WithNamespace(os.Getenv("NAMESPACE")),
		core.WithRedisConnection(redisConnection),
		core.WithDiscovery(true, "redis"),
		core.WithCORS([]string{"*"}, true),
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("async-travel-agent-api", &telemetry.TracingMiddlewareConfig{
			ExcludedPaths: []string{"/health", "/live", "/ready", "/metrics", "/api/capabilities"},
		})),
	)
	if err != nil {
		log.Fatalf("Failed to create framework: %v", err)
	}

	// Log startup
	startupDuration := time.Since(startupStart)
	agent.Logger.Info("Async Travel Agent API started", map[string]interface{}{
		"mode":        "api",
		"port":        port,
		"ai_provider": getAIProviderStatus(),
		"startup_ms":  startupDuration.Milliseconds(),
	})

	// Graceful shutdown
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		agent.Logger.Info("Shutting down API gracefully", nil)
		appCancel()
	}()

	// Run framework (HTTP server)
	if err := framework.Run(appCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("Framework error: %v", err)
	}

	agent.Logger.Info("API shutdown complete", nil)
}

// runWorkerMode runs task workers only with minimal health endpoint
// API is deployed separately with TRUVAG3_MODE=api
func runWorkerMode(keyspace core.RedisKeyspace, redisClient redis.UniversalClient, taskQueue *orchestration.RedisTaskQueue, taskStore *orchestration.RedisTaskStore, port int, startupStart time.Time) {
	probes, probeErr := loadProbeConfig()
	if probeErr != nil {
		log.Fatal(probeErr)
	}
	log.Println("Starting in Worker mode (task processing only, API runs separately)")

	// Create worker pool configuration
	workerCount := 3
	if wc := os.Getenv("WORKER_COUNT"); wc != "" {
		if w, err := strconv.Atoi(wc); err == nil && w > 0 {
			workerCount = w
		}
	}

	workerConfig := &orchestration.TaskWorkerConfig{
		WorkerCount:        workerCount,
		DequeueTimeout:     30 * time.Second,
		ShutdownTimeout:    60 * time.Second,
		DefaultTaskTimeout: 10 * time.Minute,
	}

	workerPool := orchestration.NewTaskWorkerPool(taskQueue, taskStore, workerConfig)

	// Create the agent for task handling
	agent, err := NewAsyncTravelAgent(redisClient)
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}

	// Standalone mode has no Framework.Run to apply the worker configuration.
	config, err := core.NewConfig(core.WithName("async-travel-agent-worker"))
	if err != nil {
		log.Fatalf("Configure worker: %v", err)
	}
	agent.Config = config
	agent.Logger = core.NewProductionLogger(config.Logging, config.Development, config.Name)

	// Register task handlers
	workerPool.RegisterHandler("query", agent.HandleQuery)
	workerPool.RegisterHandler("travel_research", agent.HandleLegacyTravelResearch)
	workerPool.SetLogger(agent.Logger)

	// Standalone workers use the same discovery for initialization and queries.
	discovery, err := core.NewRedisDiscoveryWithClient(redisClient, keyspace, 0)
	if err != nil {
		log.Fatalf("Create worker discovery: %v", err)
	}
	agent.Discovery = discovery
	defer agent.stopOrchestrator()

	readiness := newReadinessHandler(probes, redisClient, func() bool { return agent.AI == nil || agent.orchestratorReady() })
	// Start minimal health server for K8s probes
	healthServer := &http.Server{
		Addr: fmt.Sprintf(":%d", port),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ready" {
				readiness(w, r)
			} else if r.URL.Path == "/live" {
				w.WriteHeader(http.StatusOK)
			} else if r.URL.Path == "/health" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, `{"status":"healthy","mode":"worker","workers":%d}`, workerCount)
			} else if r.URL.Path == "/metrics" {
				// Metrics are sent via OTLP to the collector
				// This endpoint returns minimal info for Prometheus annotation compatibility
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, "# Metrics exported via OTLP to OTel Collector\n# Worker mode: %d workers\n", workerCount)
			} else {
				http.NotFound(w, r)
			}
		}),
	}

	// Start health server in background
	go func() {
		agent.Logger.Info("Starting health server", map[string]interface{}{"port": port})
		if err := healthServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("Health server error: %v", err)
		}
	}()

	// Log startup
	startupDuration := time.Since(startupStart)
	agent.Logger.Info("Async Travel Agent Worker started", map[string]interface{}{
		"mode":         "worker",
		"worker_count": workerCount,
		"ai_provider":  getAIProviderStatus(),
		"startup_ms":   startupDuration.Milliseconds(),
	})

	// Graceful shutdown
	workerCtx, workerCancel := context.WithCancel(context.Background())

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		agent.Logger.Info("Shutting down worker gracefully", nil)

		// Stop health server
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		healthServer.Shutdown(shutdownCtx)

		// Stop workers
		workerCancel()
	}()

	if err := agent.InitializeOrchestrator(workerCtx, discovery); err != nil {
		if workerCtx.Err() == nil {
			log.Fatalf("Initialize worker orchestrator: %v", err)
		}
		return
	}

	// Run worker pool (blocking)
	if err := workerPool.Start(workerCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Worker pool error: %v", err)
	}

	agent.Logger.Info("Worker shutdown complete", nil)
}

// runEmbeddedMode runs both API and workers in the same process
// This is the default for local development
func runEmbeddedMode(redisConnection core.RedisConnectionConfig, redisClient redis.UniversalClient, taskQueue *orchestration.RedisTaskQueue, taskStore *orchestration.RedisTaskStore, port int, startupStart time.Time) {
	probes, probeErr := loadProbeConfig()
	if probeErr != nil {
		log.Fatal(probeErr)
	}
	log.Println("Starting in Embedded mode (API + workers in same process)")

	// Create worker pool configuration
	workerCount := 3
	if wc := os.Getenv("WORKER_COUNT"); wc != "" {
		if w, err := strconv.Atoi(wc); err == nil && w > 0 {
			workerCount = w
		}
	}

	workerConfig := &orchestration.TaskWorkerConfig{
		WorkerCount:        workerCount,
		DequeueTimeout:     30 * time.Second,
		ShutdownTimeout:    60 * time.Second,
		DefaultTaskTimeout: 10 * time.Minute,
	}

	workerPool := orchestration.NewTaskWorkerPool(taskQueue, taskStore, workerConfig)

	// Create the agent
	agent, err := NewAsyncTravelAgent(redisClient)
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}
	if err := agent.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		log.Fatalf("Register liveness probe: %v", err)
	}
	if err := agent.HandleFunc("/ready", newReadinessHandler(probes, redisClient, func() bool {
		return agent.AI == nil || agent.orchestratorReady()
	})); err != nil {
		log.Fatalf("Register readiness probe: %v", err)
	}

	// Register task handlers
	workerPool.RegisterHandler("query", agent.HandleQuery)
	workerPool.RegisterHandler("travel_research", agent.HandleLegacyTravelResearch)
	workerPool.SetLogger(agent.Logger)

	// Create Task API handler
	taskAPI := orchestration.NewTaskAPIHandler(taskQueue, taskStore, agent.Logger)

	// Register task API handlers
	if err := agent.HandleFunc("/api/v1/tasks", taskAPI.HandleSubmit); err != nil {
		log.Fatalf("Failed to register task submit handler: %v", err)
	}
	if err := agent.HandleFunc("/api/v1/tasks/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") && r.Method == "POST" {
			taskAPI.HandleCancel(w, r)
		} else if r.Method == "GET" {
			taskAPI.HandleGetTask(w, r)
		}
	}); err != nil {
		log.Fatalf("Failed to register task handler: %v", err)
	}

	// Create framework
	framework, err := core.NewFramework(agent.BaseAgent,
		core.WithName("async-travel-agent"),
		core.WithPort(port),
		core.WithNamespace(os.Getenv("NAMESPACE")),
		core.WithRedisConnection(redisConnection),
		core.WithDiscovery(true, "redis"),
		core.WithCORS([]string{"*"}, true),
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("async-travel-agent", &telemetry.TracingMiddlewareConfig{
			ExcludedPaths: []string{"/health", "/live", "/ready", "/metrics", "/api/capabilities"},
		})),
	)
	if err != nil {
		log.Fatalf("Failed to create framework: %v", err)
	}

	// Start worker pool in background
	workerCtx, workerCancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if agent.AI != nil {
			discovery := waitForDiscovery(workerCtx, agent.GetDiscovery)
			if discovery == nil {
				return
			}
			if err := agent.InitializeOrchestrator(workerCtx, discovery); err != nil {
				if workerCtx.Err() == nil {
					log.Fatalf("Initialize embedded orchestrator: %v", err)
				}
				return
			}
		}
		agent.Logger.Info("Starting worker pool", map[string]interface{}{
			"worker_count": workerCount,
		})
		if err := workerPool.Start(workerCtx); err != nil && !errors.Is(err, context.Canceled) {
			agent.Logger.Error("Worker pool error", map[string]interface{}{
				"error": err.Error(),
			})
		}
	}()

	// Log startup
	startupDuration := time.Since(startupStart)
	agent.Logger.Info("Async Travel Agent started (embedded)", map[string]interface{}{
		"mode":         "embedded",
		"port":         port,
		"worker_count": workerCount,
		"ai_provider":  getAIProviderStatus(),
		"startup_ms":   startupDuration.Milliseconds(),
	})

	// Graceful shutdown
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		agent.Logger.Info("Shutting down gracefully", nil)

		// Stop accepting new tasks
		workerCancel()

		// Wait for workers to finish (with timeout)
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer shutdownCancel()

		select {
		case <-workerDone:
			agent.Logger.Info("Worker pool stopped", nil)
		case <-shutdownCtx.Done():
			agent.Logger.Warn("Worker shutdown timeout", nil)
		}

		appCancel()
	}()

	// Run framework
	if err := framework.Run(appCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("Framework error: %v", err)
	}

	// Wait for worker pool cleanup
	<-workerDone
	agent.stopOrchestrator()
	agent.Logger.Info("Shutdown complete", nil)
}

func validateConfig() error {
	if _, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv); err != nil {
		return fmt.Errorf("invalid Redis configuration: %w", err)
	}
	return nil
}

func getAIProviderStatus() string {
	providers := []struct {
		name   string
		envVar string
	}{
		{"OpenAI", "OPENAI_API_KEY"},
		{"Anthropic", "ANTHROPIC_API_KEY"},
		{"Groq", "GROQ_API_KEY"},
	}
	for _, p := range providers {
		if os.Getenv(p.envVar) != "" {
			return p.name
		}
	}
	return "None"
}

func initTelemetry(serviceName string) {
	env := os.Getenv("APP_ENV")
	if env == "" {
		env = "development"
	}

	var profile telemetry.Profile
	switch env {
	case "production", "prod":
		profile = telemetry.ProfileProduction
	case "staging":
		profile = telemetry.ProfileStaging
	default:
		profile = telemetry.ProfileDevelopment
	}

	config := telemetry.UseProfile(profile)
	config.ServiceName = serviceName

	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
		config.Endpoint = endpoint
	}

	if err := telemetry.Initialize(config); err != nil {
		log.Printf("Warning: Telemetry init failed: %v", err)
		return
	}

	telemetry.EnableFrameworkIntegration(nil)
	log.Printf("Telemetry initialized: %s (%s)", serviceName, env)
}

func newReadinessHandler(config probeConfig, client redis.UniversalClient, initialized func() bool) http.HandlerFunc {
	var probe sync.Mutex
	handler := http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Limit the backend work even if a Redis call outlives the HTTP timeout.
		if !probe.TryLock() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer probe.Unlock()
		if !initialized() || client.Ping(r.Context()).Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}), config.Timeout, "readiness check timed out")
	return handler.ServeHTTP
}
