package main

import (
	"context"
	"encoding/json"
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

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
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
	serviceName := "event-driven-agent"
	if mode != "" {
		serviceName = fmt.Sprintf("event-driven-agent-%s", mode)
	}
	initTelemetry(serviceName)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			log.Println("Telemetry shutdown did not complete")
		}
	}()

	// 5. Resolve one Redis/Valkey topology and DB-0 keyspace for every role.
	redisResolution, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
	if err != nil {
		log.Fatalf("Failed to resolve Redis configuration: %v", err)
	}
	redisKeyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		log.Fatalf("Failed to resolve Redis namespace: %v", err)
	}
	redisClient, err := core.NewRedisUniversalClient(redisResolution)
	if err != nil {
		log.Fatalf("Failed to connect to Redis: %v", err)
	}
	defer func() { _ = redisClient.Close() }()
	fmt.Println("Connected to Redis") // Pre-framework: agent not created yet

	// 6. Create async task infrastructure
	// API and worker pods advertise different services, so use one explicit
	// deployment-scoped queue identity for both roles.
	taskQueueConfig := orchestration.DefaultRedisTaskQueueConfig()
	taskQueueConfig.QueueKey = redisKeyspace.Plain("tasks", "queue", "event-driven-agent")
	taskQueueConfig.ProcessingKey = redisKeyspace.Plain("tasks", "processing", "event-driven-agent")
	taskQueue := orchestration.NewRedisTaskQueue(redisClient, &taskQueueConfig)
	taskStoreConfig := orchestration.DefaultRedisTaskStoreConfig()
	taskStoreConfig.KeyPrefix = redisKeyspace.Plain("tasks")
	taskStore := orchestration.NewRedisTaskStore(redisClient, &taskStoreConfig)

	// 7. Switch on deployment mode
	port := getPort()
	switch mode {
	case "api":
		runAPIMode(redisResolution, redisKeyspace, redisClient, taskQueue, taskStore, port, startupStart)
	case "worker":
		runWorkerMode(redisKeyspace, redisClient, taskQueue, taskStore, port, startupStart)
	default:
		runEmbeddedMode(redisResolution, redisKeyspace, redisClient, taskQueue, taskStore, port, startupStart)
	}
}

// Advertise checkpoint reads so Registry Viewer can find HITL-enabled replicas.
func registerCheckpointReads(agent *core.BaseAgent, handler *orchestration.HITLHandler) {
	agent.RegisterCapability(core.Capability{
		Name: "hitl_checkpoints", Description: "List pending checkpoints",
		Endpoint: "/hitl/checkpoints", Internal: true, Handler: handler.HandleListCheckpoints,
	})
	agent.RegisterCapability(core.Capability{
		Name: "hitl_checkpoint", Description: "Get checkpoint by ID",
		Endpoint: "/hitl/checkpoints/{id}", Internal: true, Handler: handler.HandleGetCheckpoint,
	})
}

// runAPIMode runs HTTP API server only (no workers)
// Workers are deployed separately with TRUVAG3_MODE=worker
func runAPIMode(redisConnection core.RedisConnectionConfig, redisKeyspace core.RedisKeyspace, redisClient redis.UniversalClient, taskQueue *orchestration.RedisTaskQueue, taskStore *orchestration.RedisTaskStore, port int, startupStart time.Time) {
	probes, probeErr := loadProbeConfig()
	if probeErr != nil {
		log.Fatal(probeErr)
	}
	log.Println("Starting in API mode (HTTP server only, workers run separately)")

	// Create the agent
	agent, err := NewEventDrivenAgent(redisClient, redisKeyspace)
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}
	if err := agent.HandleFunc("/live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		log.Fatalf("Register liveness probe: %v", err)
	}
	if err := agent.HandleFunc("/ready", newReadinessHandler(probes, redisClient, func() bool {
		return true
	})); err != nil {
		log.Fatalf("Register readiness probe: %v", err)
	}

	// Construct the host before helpers capture the initially no-op agent logger.
	fw, err := core.NewFramework(agent.BaseAgent,
		core.WithName("event-driven-agent-api"),
		core.WithPort(port),
		core.WithNamespace(os.Getenv("NAMESPACE")),
		core.WithRedisConnection(redisConnection),
		core.WithDiscovery(true, "redis"),
		core.WithCORS([]string{"*"}, true),
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("event-driven-agent",
			&telemetry.TracingMiddlewareConfig{
				ExcludedPaths: []string{"/health", "/metrics", "/ready", "/live", "/api/capabilities"},
			},
		)),
	)
	if err != nil {
		log.Fatalf("Failed to create framework: %v", err)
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

	// HITL endpoint registration (query + command + resume — no orchestrator needed)
	// The worker creates checkpoints in the shared DB-0 HITL keyspace; the API surfaces them to the UI.
	hitlConfig := orchestration.DefaultConfig().HITL
	var hitl *HITLInfrastructure
	if hitlConfig.Enabled {
		hitl, err = SetupHITL(redisClient, redisKeyspace, "event-driven-agent", agent.Logger, hitlConfig)
		if err != nil {
			agent.Logger.Error("HITL setup failed", map[string]interface{}{
				"operation": "startup",
				"error":     err.Error(),
			})
			os.Exit(1)
		}
		defer func() { _ = hitl.Close() }()

		hitlHandler, handlerErr := orchestration.NewHITLHandler(
			hitl.Controller,
			hitl.CheckpointStore,
			orchestration.WithHITLHandlerLogger(agent.Logger),
		)
		if handlerErr != nil {
			log.Fatalf("HITL handler setup failed: %v", handlerErr)
		}

		// Query endpoints (UI polling)
		registerCheckpointReads(agent.BaseAgent, hitlHandler)
		// Approval/rejection commands (publishes to Redis Pub/Sub → worker's WaitForCommand)
		if err := agent.HandleFunc("/hitl/command", hitlHandler.HandleCommand); err != nil {
			log.Fatalf("Failed to register HITL command handler: %v", err)
		}

		// Resume endpoint — enqueues a resume task for the worker (Option B: no orchestrator on API)
		if err := agent.HandleFunc("/hitl/resume/", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed, use POST", http.StatusMethodNotAllowed)
				return
			}

			// Extract checkpoint ID from path: /hitl/resume/{checkpoint_id}
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
			if len(parts) != 3 || parts[2] == "" {
				http.Error(w, "checkpoint_id required in path", http.StatusBadRequest)
				return
			}
			checkpointID := parts[2]

			// Load and validate checkpoint
			cp, loadErr := hitl.CheckpointStore.LoadCheckpoint(r.Context(), checkpointID)
			if loadErr != nil {
				writeHITLResumeError(w, loadErr)
				return
			}

			// This read is queue admission only, never ownership. The worker claims
			// the current durable status after dequeue; duplicate tasks cannot
			// execute concurrently. Pending/edited/terminal checkpoints are rejected.
			if !orchestration.IsResumableStatus(cp.Status) && cp.Status != orchestration.CheckpointStatusResuming {
				writeHITLResumeError(w, &orchestration.ErrCheckpointNotResumable{CheckpointID: checkpointID, Status: cp.Status})
				return
			}

			// Create resume task for worker to pick up
			traceContext := telemetry.GetTraceContext(r.Context())
			resumeTask := &core.Task{
				ID:     "hitl-resume-" + uuid.NewString(),
				Type:   "hitl_resume",
				Status: core.TaskStatusQueued,
				Input: map[string]interface{}{
					"checkpoint_id":  checkpointID,
					"request_id":     cp.RequestID,
					"approved_by":    r.Header.Get("X-User-ID"),
					"trace_id":       cp.OriginalTraceID,
					"parent_span_id": cp.OriginalSpanID,
				},
				CreatedAt:    time.Now(),
				TraceID:      traceContext.TraceID,
				ParentSpanID: traceContext.SpanID,
			}

			if enqErr := admitResumeTask(r.Context(), taskQueue, taskStore, resumeTask); enqErr != nil {
				agent.Logger.ErrorWithContext(r.Context(), "Failed to admit HITL resume task", map[string]interface{}{
					"operation": "hitl_resume_enqueue", "checkpoint_id": checkpointID,
					"task_id": resumeTask.ID, "error": enqErr.Error(),
				})
				http.Error(w, "failed to admit resume task",
					http.StatusInternalServerError)
				return
			}
			orchestration.EmitTaskSubmitted(r.Context(), resumeTask)

			agent.Logger.InfoWithContext(r.Context(), "HITL resume task enqueued", map[string]interface{}{
				"operation":     "hitl_resume_enqueue",
				"checkpoint_id": checkpointID,
				"task_id":       resumeTask.ID,
				"approved_by":   r.Header.Get("X-User-ID"),
			})

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status":  "enqueued",
				"task_id": resumeTask.ID,
				"message": "Resume task enqueued for worker processing",
			})
		}); err != nil {
			log.Fatalf("Failed to register HITL resume handler: %v", err)
		}

		// The webhook acknowledgment capability is registered by the agent in
		// both API-only and embedded mode.

		agent.Logger.Info("HITL endpoints registered (API mode)", map[string]interface{}{
			"endpoints": []string{"/hitl/checkpoints", "/hitl/checkpoints/{id}", "/hitl/command", "/hitl/resume/{id}", "/internal/hitl-webhook"},
		})
	}

	// Log startup
	startupDuration := time.Since(startupStart)
	agent.Logger.Info("Event-Driven Agent API started", map[string]interface{}{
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

	// Register scheduled endpoint before Run — HandleFunc rejects after server starts.
	if err := orchestration.RegisterScheduledEndpoint(agent.BaseAgent, func() orchestration.Orchestrator {
		if o := agent.GetOrchestrator(); o != nil {
			return o
		}
		return nil
	}); err != nil {
		agent.Logger.Warn("Failed to register scheduled endpoint", map[string]interface{}{"error": err.Error()})
	}

	// Run framework (HTTP server)
	if err := fw.Run(appCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("Framework error: %v", err)
	}

	agent.Logger.Info("API shutdown complete", nil)
}

// runWorkerMode runs task workers only with minimal health endpoint
// API is deployed separately with TRUVAG3_MODE=api
func runWorkerMode(redisKeyspace core.RedisKeyspace, redisClient redis.UniversalClient, taskQueue *orchestration.RedisTaskQueue, taskStore *orchestration.RedisTaskStore, port int, startupStart time.Time) {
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

	defaultWorkerConfig := orchestration.DefaultTaskWorkerConfig()
	defaultWorkerConfig.WorkerCount = workerCount
	defaultWorkerConfig.ShutdownTimeout = 60 * time.Second

	workerPool := orchestration.NewTaskWorkerPool(taskQueue, taskStore, &defaultWorkerConfig)

	// Create the agent for task handling
	agent, err := NewEventDrivenAgent(redisClient, redisKeyspace)
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}
	// This mode has no framework HTTP host to install a logger. Configure one
	// before the worker, HITL coordinator, and memory helpers borrow it.
	workerConfig, err := core.NewConfig(
		core.WithName("event-driven-agent-worker"),
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
	)
	if err != nil {
		log.Fatalf("Failed to configure worker logging: %v", err)
	}
	agent.Config = workerConfig
	agent.Logger = core.NewProductionLogger(workerConfig.Logging, workerConfig.Development, workerConfig.Name)
	if production, ok := agent.Logger.(*core.ProductionLogger); ok {
		// Telemetry is already initialized. A directly constructed logger is not
		// registered by NewFramework, so enable its metrics/context bridge here.
		production.EnableMetrics()
	}
	if scoped, ok := agent.Logger.(core.ComponentAwareLogger); ok {
		agent.Logger = scoped.WithComponent("agent/event-driven-agent")
	}
	if loggable, ok := agent.AI.(interface{ SetLogger(core.Logger) }); ok {
		loggable.SetLogger(agent.Logger)
	}
	skillRegistry, skillClients, err := newSkillRegistry(agent.Logger)
	if err != nil {
		log.Fatalf("Failed to create skill registry: %v", err)
	}
	defer func() {
		if skillClients != nil {
			_ = skillClients.Close()
		}
	}()

	// Register task handlers
	if err := workerPool.RegisterHandler("alert_investigation", agent.HandleAlertInvestigation); err != nil {
		log.Fatalf("Failed to register alert_investigation handler: %v", err)
	}
	if err := workerPool.RegisterHandler("hitl_resume", agent.HandleHITLResumeTask); err != nil {
		log.Fatalf("Failed to register hitl_resume handler: %v", err)
	}
	workerPool.SetLogger(agent.Logger)

	discovery, err := core.NewRedisDiscoveryWithClient(redisClient, redisKeyspace, 30*time.Second)
	if err != nil {
		log.Fatalf("Create worker discovery: %v", err)
	}
	// HITL configuration from environment variables
	hitlConfig := orchestration.DefaultConfig().HITL
	var hitl *HITLInfrastructure
	if hitlConfig.Enabled {
		hitl, err = SetupHITL(redisClient, redisKeyspace, "event-driven-agent", agent.Logger, hitlConfig)
		if err != nil {
			agent.Logger.Error("HITL setup failed", map[string]interface{}{
				"operation": "startup",
				"error":     err.Error(),
			})
			os.Exit(1)
		}
		defer func() { _ = hitl.Close() }()
	}

	// Setup shared agent memory
	memBackends, memErr := setupMemoryBackends(redisClient, redisKeyspace, agent)
	if memErr != nil {
		if errors.Is(memErr, core.ErrInvalidConfiguration) {
			log.Fatalf("Shared memory configuration failed: %v", memErr)
		}
		agent.Logger.Warn("Shared memory setup failed, running without cross-agent memory", map[string]interface{}{
			"error": memErr.Error(),
		})
	}
	if memBackends != nil {
		defer memBackends.Close()
	}
	var memoryDeps *core.SharedMemoryDeps
	if memBackends != nil {
		memoryDeps = memBackends.ToDeps()
	}
	memoryHooks, activityCoord, hookErr := orchestration.BuildMemoryHooks(memoryDeps, agent.AI, agent.Logger)
	if hookErr != nil {
		log.Fatalf("Configure memory hooks: %v", hookErr)
	}

	readiness := newReadinessHandler(probes, redisClient, func() bool { return agent.GetOrchestrator() != nil })
	// Start minimal health server for K8s probes
	healthServer := &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ready":
				readiness(w, r)
			case "/live":
				w.WriteHeader(http.StatusOK)
			case "/health":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"status":"healthy","mode":"worker","workers":%d}`, workerCount)
			case "/metrics":
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "# Metrics exported via OTLP to OTel Collector\n# Worker mode: %d workers\n", workerCount)
			default:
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
	agent.Logger.Info("Event-Driven Agent Worker started", map[string]interface{}{
		"mode":         "worker",
		"worker_count": workerCount,
		"ai_provider":  getAIProviderStatus(),
		"startup_ms":   startupDuration.Milliseconds(),
	})

	// Graceful shutdown
	workerCtx, workerCancel := context.WithCancel(context.Background())

	// Reflection Job: bridge episodic events to long-term knowledge.
	// Worker mode has no core.Framework, so we run the Runnable in a goroutine
	// directly tied to workerCtx. Shutdown is driven by ctx cancellation.
	// Returns nil when Phase 2 backends (Qdrant + embedder) are unavailable.
	if reflectionJob, _ := memory.BuildReflectionJob(memBackends.ToDeps(), agent.AI, agent.Logger); reflectionJob != nil {
		go func() {
			if err := reflectionJob.Start(workerCtx); err != nil && !errors.Is(err, context.Canceled) {
				agent.Logger.Error("Reflection job exited with error", map[string]interface{}{
					"operation":  "worker_reflection",
					"error":      err.Error(),
					"error_type": "runnable_exit",
				})
			}
		}()
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		agent.Logger.Info("Shutting down worker gracefully", nil)

		// Stop health server
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := healthServer.Shutdown(shutdownCtx); err != nil {
			log.Println("Health server shutdown did not complete")
		}

		// Stop workers
		workerCancel()
	}()

	if err := agent.InitializeOrchestrator(workerCtx, discovery, hitl, hitlConfig, memoryHooks, activityCoord, skillRegistry); err != nil {
		if workerCtx.Err() == nil {
			log.Fatalf("Initialize worker orchestrator: %v", err)
		}
		return
	}
	defer agent.GetOrchestrator().Stop()

	// Start alert queue consumer (bridges alert queue → task queue)
	consumer := NewAlertQueueConsumer(redisClient, agent.alertQueueKey(), taskQueue, agent.Logger)
	go func() {
		if err := consumer.Start(workerCtx); err != nil && !errors.Is(err, context.Canceled) {
			agent.Logger.Error("Alert queue consumer error", map[string]interface{}{
				"error": err.Error(),
			})
		}
	}()

	// Run worker pool (blocking)
	if err := workerPool.Start(workerCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Worker pool error: %v", err)
	}

	agent.Logger.Info("Worker shutdown complete", nil)
}

// runEmbeddedMode runs both API and workers in the same process
// This is the default for local development
func runEmbeddedMode(redisConnection core.RedisConnectionConfig, redisKeyspace core.RedisKeyspace, redisClient redis.UniversalClient, taskQueue *orchestration.RedisTaskQueue, taskStore *orchestration.RedisTaskStore, port int, startupStart time.Time) {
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

	defaultWorkerConfig := orchestration.DefaultTaskWorkerConfig()
	defaultWorkerConfig.WorkerCount = workerCount
	defaultWorkerConfig.ShutdownTimeout = 60 * time.Second

	workerPool := orchestration.NewTaskWorkerPool(taskQueue, taskStore, &defaultWorkerConfig)

	// Create the agent
	agent, err := NewEventDrivenAgent(redisClient, redisKeyspace)
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}
	if err := agent.HandleFunc("/live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		log.Fatalf("Register liveness probe: %v", err)
	}
	if err := agent.HandleFunc("/ready", newReadinessHandler(probes, redisClient, func() bool {
		return agent.GetOrchestrator() != nil
	})); err != nil {
		log.Fatalf("Register readiness probe: %v", err)
	}

	skillRegistry, skillClients, err := newSkillRegistry(agent.Logger)
	if err != nil {
		log.Fatalf("Failed to create skill registry: %v", err)
	}
	defer func() {
		if skillClients != nil {
			_ = skillClients.Close()
		}
	}()

	// Register task handlers
	if err := workerPool.RegisterHandler("alert_investigation", agent.HandleAlertInvestigation); err != nil {
		log.Fatalf("Failed to register alert_investigation handler: %v", err)
	}
	if err := workerPool.RegisterHandler("hitl_resume", agent.HandleHITLResumeTask); err != nil {
		log.Fatalf("Failed to register hitl_resume handler: %v", err)
	}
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

	// HITL configuration from environment variables
	hitlConfig := orchestration.DefaultConfig().HITL
	var hitl *HITLInfrastructure
	if hitlConfig.Enabled {
		hitl, err = SetupHITL(redisClient, redisKeyspace, "event-driven-agent", agent.Logger, hitlConfig)
		if err != nil {
			agent.Logger.Error("HITL setup failed", map[string]interface{}{
				"operation": "startup",
				"error":     err.Error(),
			})
			os.Exit(1)
		}
		defer func() { _ = hitl.Close() }()

		// Register HITL API routes for approval/rejection via HTTP
		hitlHandler, handlerErr := orchestration.NewHITLHandler(
			hitl.Controller,
			hitl.CheckpointStore,
			orchestration.WithHITLHandlerLogger(agent.Logger),
		)
		if handlerErr != nil {
			log.Fatalf("HITL handler setup failed: %v", handlerErr)
		}
		if err := agent.HandleFunc("/hitl/command", hitlHandler.HandleCommand); err != nil {
			log.Fatalf("Failed to register HITL command handler: %v", err)
		}
		registerCheckpointReads(agent.BaseAgent, hitlHandler)
		if err := agent.HandleFunc("/hitl/resume/", agent.HandleHITLResume); err != nil {
			log.Fatalf("Failed to register HITL resume handler: %v", err)
		}
		agent.Logger.Info("HITL API routes registered", map[string]interface{}{
			"endpoints": []string{"/hitl/command", "/hitl/checkpoints", "/hitl/checkpoints/{id}", "/hitl/resume/{id}"},
		})
	}

	// Create framework
	fw, err := core.NewFramework(agent.BaseAgent,
		core.WithName("event-driven-agent"),
		core.WithPort(port),
		core.WithNamespace(os.Getenv("NAMESPACE")),
		core.WithRedisConnection(redisConnection),
		core.WithDiscovery(true, "redis"),
		core.WithCORS([]string{"*"}, true),
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
		// Distributed tracing middleware — excludes health endpoints to reduce noise
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("event-driven-agent",
			&telemetry.TracingMiddlewareConfig{
				ExcludedPaths: []string{"/health", "/metrics", "/ready", "/live", "/api/capabilities"},
			},
		)),
	)
	if err != nil {
		log.Fatalf("Failed to create framework: %v", err)
	}

	// Setup shared agent memory (before orchestrator init)
	memBackends, memErr := setupMemoryBackends(redisClient, redisKeyspace, agent)
	if memErr != nil {
		if errors.Is(memErr, core.ErrInvalidConfiguration) {
			log.Fatalf("Shared memory configuration failed: %v", memErr)
		}
		agent.Logger.Warn("Shared memory setup failed, running without cross-agent memory", map[string]interface{}{
			"error": memErr.Error(),
		})
	}
	if memBackends != nil {
		defer memBackends.Close()
	}

	// Initialize AI orchestrator in background (Discovery is set during framework.Run())
	var memoryDeps *core.SharedMemoryDeps
	if memBackends != nil {
		memoryDeps = memBackends.ToDeps()
	}
	memoryHooks, activityCoord, hookErr := orchestration.BuildMemoryHooks(memoryDeps, agent.AI, agent.Logger)
	if hookErr != nil {
		log.Fatalf("Configure memory hooks: %v", hookErr)
	}

	// Start worker pool in background
	workerCtx, workerCancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		discovery := waitForDiscovery(workerCtx, agent.GetDiscovery)
		if discovery == nil {
			return
		}
		if err := agent.InitializeOrchestrator(workerCtx, discovery, hitl, hitlConfig, memoryHooks, activityCoord, skillRegistry); err != nil {
			if workerCtx.Err() == nil {
				log.Fatalf("Initialize embedded orchestrator: %v", err)
			}
			return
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

	// Start alert queue consumer (bridges alert queue → task queue)
	consumer := NewAlertQueueConsumer(redisClient, agent.alertQueueKey(), taskQueue, agent.Logger)
	go func() {
		if err := consumer.Start(workerCtx); err != nil && !errors.Is(err, context.Canceled) {
			agent.Logger.Error("Alert queue consumer error", map[string]interface{}{
				"error": err.Error(),
			})
		}
	}()

	// Log startup
	startupDuration := time.Since(startupStart)
	agent.Logger.Info("Event-Driven Agent started (embedded)", map[string]interface{}{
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

	// Reflection Job: bridge episodic events to long-term knowledge.
	// Layer 1 wiring — framework manages lifecycle via Runnable interface.
	// Returns nil when Phase 2 backends (Qdrant + embedder) are unavailable.
	if reflectionJob, _ := memory.BuildReflectionJob(memBackends.ToDeps(), agent.AI, agent.Logger); reflectionJob != nil {
		fw.RegisterRunnable(reflectionJob)
	}

	// Register scheduled endpoint before Run — HandleFunc rejects after server starts.
	if err := orchestration.RegisterScheduledEndpoint(agent.BaseAgent, func() orchestration.Orchestrator {
		if o := agent.GetOrchestrator(); o != nil {
			return o
		}
		return nil
	}); err != nil {
		agent.Logger.Warn("Failed to register scheduled endpoint", map[string]interface{}{"error": err.Error()})
	}

	// Run framework
	if err := fw.Run(appCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("Framework error: %v", err)
	}

	// Wait for worker pool cleanup
	<-workerDone
	if orchestrator := agent.GetOrchestrator(); orchestrator != nil {
		orchestrator.Stop()
	}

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

func getPort() int {
	portStr := os.Getenv("PORT")
	if portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			return p
		}
	}
	return 8372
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
	log.Println("Telemetry initialized")
}

// setupMemoryBackends creates shared memory backends using NewSharedBackends + Phase 2 embedding.
// Used by both worker and embedded modes to avoid duplication.
func setupMemoryBackends(redisClient redis.UniversalClient, keyspace core.RedisKeyspace, agent *EventDrivenAgent) (*memory.SharedBackends, error) {
	// Phase 2: create embedding client if configured (memory module can't import ai)
	var embedOpt memory.SharedBackendsOption
	embedder, err := ai.NewEmbeddingClient(ai.WithEmbeddingLogger(agent.Logger))
	if err == nil && embedder != nil {
		embedOpt = memory.WithEmbeddingClient(embedder)
	}

	opts := []memory.SharedBackendsOption{
		memory.WithAgentName("event-driven-agent"),
		memory.WithDomain("infrastructure"),
		memory.WithRedisDeployment(keyspace.Deployment()),
	}
	if embedOpt != nil {
		opts = append(opts, embedOpt)
	}

	return memory.NewSharedBackends(redisClient, agent.Logger, opts...)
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
