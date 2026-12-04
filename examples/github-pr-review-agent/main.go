package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	_ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
	_ "github.com/truvaagents/truva-g3/ai/providers/gemini"
	_ "github.com/truvaagents/truva-g3/ai/providers/openai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/memory"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("PR review agent failed: %v", err)
	}
}

func run() error {
	startupStart := time.Now()

	cfg, err := LoadReviewConfig()
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}

	// Set component type BEFORE telemetry init so service_type labels are correct.
	core.SetCurrentComponentType(core.ComponentTypeAgent)

	serviceName := "github-pr-review-agent"
	if cfg.Mode != "" {
		serviceName = fmt.Sprintf("github-pr-review-agent-%s", cfg.Mode)
	}
	if err := initTelemetry(serviceName); err != nil {
		return fmt.Errorf("initialize telemetry: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = telemetry.Shutdown(ctx)
	}()

	redisClient, err := connectRedis(cfg.Redis)
	if err != nil {
		return fmt.Errorf("connect redis: %w", err)
	}
	defer func() { _ = redisClient.Close() }()

	taskQueueConfig := orchestration.DefaultRedisTaskQueueConfig()
	taskQueueConfig.QueueKey = cfg.RedisKeyspace.Plain("tasks", "queue", "github-pr-review-agent")
	taskQueueConfig.ProcessingKey = cfg.RedisKeyspace.Plain("tasks", "processing", "github-pr-review-agent")
	webhooks := &webhookTasks{client: redisClient, keys: cfg.RedisKeyspace, maxAttempts: cfg.WebhookMaxAttempts}
	taskQueue := webhookTaskQueue{TaskQueue: orchestration.NewRedisTaskQueue(redisClient, &taskQueueConfig), webhooks: webhooks}
	taskStoreConfig := orchestration.DefaultRedisTaskStoreConfig()
	taskStoreConfig.KeyPrefix = cfg.RedisKeyspace.Plain("tasks")
	taskStore := webhookTaskStore{TaskStore: orchestration.NewRedisTaskStore(redisClient, &taskStoreConfig), webhooks: webhooks}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch cfg.Mode {
	case "api":
		return runAPIMode(ctx, cfg, redisClient, taskQueue, taskStore, startupStart)
	case "worker":
		return runWorkerMode(ctx, cfg, redisClient, taskQueue, taskStore, startupStart)
	default:
		return runEmbeddedMode(ctx, cfg, redisClient, taskQueue, taskStore, startupStart)
	}
}

func runAPIMode(
	ctx context.Context,
	cfg *ReviewConfig,
	redisClient redis.UniversalClient,
	taskQueue core.TaskQueue,
	taskStore core.TaskStore,
	startupStart time.Time,
) error {
	agent, err := NewPRReviewAgent(redisClient, taskQueue, taskStore, cfg, nil)
	if err != nil {
		return fmt.Errorf("create agent: %w", err)
	}

	fw, err := newFramework(agent, cfg, "github-pr-review-agent-api")
	if err != nil {
		return err
	}
	defer agent.HTTPClient.CloseIdleConnections()
	if err := wireTaskAPI(agent, taskQueue, taskStore); err != nil {
		return err
	}

	agent.Logger.Info("Starting review API", map[string]interface{}{
		"operation":  "review_api_start",
		"port":       cfg.Port,
		"startup_ms": time.Since(startupStart).Milliseconds(),
	})

	if err := fw.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("review framework: %w", err)
	}
	return nil
}

func runWorkerMode(
	ctx context.Context,
	cfg *ReviewConfig,
	redisClient redis.UniversalClient,
	taskQueue core.TaskQueue,
	taskStore core.TaskStore,
	startupStart time.Time,
) error {
	agent, err := NewPRReviewAgent(redisClient, taskQueue, taskStore, cfg, nil)
	if err != nil {
		return fmt.Errorf("create agent: %w", err)
	}
	defer agent.HTTPClient.CloseIdleConnections()

	fw, err := newFramework(agent, cfg, "github-pr-review-agent-worker")
	if err != nil {
		return err
	}

	memBackends := agent.setupSharedMemory()
	if memBackends != nil {
		defer memBackends.Close()
	}

	if err := agent.prepareOrchestration(); err != nil {
		return err
	}
	defer func() { _ = agent.closeOrchestration() }()
	fw.RegisterRunnable(&reviewWorkers{agent: agent})

	agent.Logger.Info("Starting review workers", map[string]interface{}{
		"operation":  "review_workers_start",
		"workers":    cfg.WorkerCount,
		"startup_ms": time.Since(startupStart).Milliseconds(),
	})

	if err := fw.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("review workers: %w", err)
	}
	return nil
}

func runEmbeddedMode(
	ctx context.Context,
	cfg *ReviewConfig,
	redisClient redis.UniversalClient,
	taskQueue core.TaskQueue,
	taskStore core.TaskStore,
	startupStart time.Time,
) error {
	agent, err := NewPRReviewAgent(redisClient, taskQueue, taskStore, cfg, nil)
	if err != nil {
		return fmt.Errorf("create agent: %w", err)
	}

	fw, err := newFramework(agent, cfg, "github-pr-review-agent")
	if err != nil {
		return err
	}
	memBackends := agent.setupSharedMemory()
	if memBackends != nil {
		defer memBackends.Close()
	}
	defer agent.HTTPClient.CloseIdleConnections()
	if err := agent.prepareOrchestration(); err != nil {
		return err
	}
	defer func() { _ = agent.closeOrchestration() }()
	if err := wireTaskAPI(agent, taskQueue, taskStore); err != nil {
		return err
	}
	fw.RegisterRunnable(&reviewWorkers{agent: agent})

	agent.Logger.Info("Starting embedded reviewer", map[string]interface{}{
		"operation":  "review_embedded_start",
		"port":       cfg.Port,
		"workers":    cfg.WorkerCount,
		"startup_ms": time.Since(startupStart).Milliseconds(),
	})

	if err := fw.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("review framework: %w", err)
	}
	return nil
}

// setupSharedMemory runs only after the host/worker installs the configured logger.
// Optional memory fails open, but its internal runtime failures remain observable.
func (a *PRReviewAgent) setupSharedMemory() *memory.SharedBackends {
	backends, err := memory.NewSharedBackends(a.RedisClient, a.Logger,
		memory.WithAgentName(reviewerPosterID), memory.WithDomain("infrastructure"),
		memory.WithRedisDeployment(a.Config.RedisKeyspace.Deployment()), memory.WithKnowledgeDisabled())
	if err != nil {
		a.Logger.Warn("Shared memory unavailable", map[string]any{"operation": "shared_memory_setup", "status": "degraded", "error_type": "backend_startup"})
		return nil
	}
	a.Episodic = backends.ToDeps().Episodic
	return backends
}

// --- shared wiring helpers ---

func wireTaskAPI(agent *PRReviewAgent, taskQueue core.TaskQueue, taskStore core.TaskStore) error {
	taskAPI := orchestration.NewTaskAPIHandler(taskQueue, taskStore, agent.Logger)

	if err := agent.HandleFunc("/api/v1/tasks", agent.handleManualSubmit); err != nil {
		return fmt.Errorf("register task submit: %w", err)
	}
	if err := agent.HandleFunc("/api/v1/tasks/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") && r.Method == http.MethodPost {
			taskAPI.HandleCancel(w, r)
			return
		}
		if r.Method == http.MethodGet {
			taskAPI.HandleGetTask(w, r)
			return
		}
		http.NotFound(w, r)
	}); err != nil {
		return fmt.Errorf("register task handler: %w", err)
	}
	return nil
}

func newWorkerPool(
	lifecycle context.Context,
	agent *PRReviewAgent,
	cfg *ReviewConfig,
	taskQueue core.TaskQueue,
	taskStore core.TaskStore,
) (*orchestration.TaskWorkerPool, error) {
	workerConfig := &orchestration.TaskWorkerConfig{
		WorkerCount: cfg.WorkerCount,
		// Redis blocking reads need a short poll even when the client does not
		// interrupt an in-progress socket read on context cancellation.
		DequeueTimeout:     cfg.DequeueTimeout,
		ShutdownTimeout:    60 * time.Second,
		DefaultTaskTimeout: cfg.TaskTimeout,
	}
	pool := orchestration.NewTaskWorkerPool(taskQueue, taskStore, workerConfig)
	if err := pool.RegisterHandler(commentTaskType, withReviewLifecycle(lifecycle, agent.withWebhookLease(lifecycle, agent.HandleCommentResponse))); err != nil {
		return nil, fmt.Errorf("register comment response handler: %w", err)
	}
	if err := pool.RegisterHandler("review_pr", withReviewLifecycle(lifecycle, agent.withWebhookLease(lifecycle, agent.HandlePullRequestReview))); err != nil {
		return nil, fmt.Errorf("register review_pr handler: %w", err)
	}
	pool.SetLogger(agent.Logger)
	return pool, nil
}

func newFramework(agent *PRReviewAgent, cfg *ReviewConfig, name string) (*core.Framework, error) {
	if err := agent.BaseAgent.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		return nil, fmt.Errorf("register liveness probe: %w", err)
	}
	fw, err := core.NewFramework(agent.BaseAgent,
		core.WithName(name),
		core.WithPort(cfg.Port),
		core.WithNamespace(cfg.Namespace),
		core.WithRedisConnection(cfg.Redis),
		core.WithDiscovery(true, "redis"),
		core.WithCORSDefaults(),
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("github-pr-review-agent",
			&telemetry.TracingMiddlewareConfig{
				ExcludedPaths: []string{"/health", "/live", "/metrics", "/ready", "/api/capabilities"},
			},
		)),
	)
	if err != nil {
		return nil, fmt.Errorf("create framework: %w", err)
	}
	agent.reportAIInitialization()
	return fw, nil
}

// reviewWorkers waits for discovery recovery before consuming queued reviews.
type reviewWorkers struct {
	agent *PRReviewAgent
}

func (w *reviewWorkers) Start(ctx context.Context) error {
	interval := w.agent.BaseAgent.Config.Discovery.RetryInterval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for w.agent.GetDiscovery() == nil {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := w.agent.initializeOrchestrator(ctx, w.agent.GetDiscovery()); err != nil {
		return err
	}
	pool, err := newWorkerPool(ctx, w.agent, w.agent.Config, w.agent.TaskQueue, w.agent.TaskStore)
	if err != nil {
		return err
	}
	return pool.Start(ctx)
}

// The shared task runtime creates a fresh linked trace for a dequeued task.
// Bridge only lifecycle cancellation into that task context: its timeout,
// trace, retained caller and conversation remain owned by the task/request.
func withReviewLifecycle(lifecycle context.Context, handler core.TaskHandler) core.TaskHandler {
	return func(ctx context.Context, task *core.Task, reporter core.ProgressReporter) error {
		ctx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(lifecycle, cancel)
		defer stop()
		defer cancel()
		if lifecycle.Err() != nil {
			cancel()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return queuedReviewError(handler(ctx, task, reporter))
	}
}

// --- bootstrap helpers ---

func initTelemetry(serviceName string) error {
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
	if err := configureReviewTracePrivacy(); err != nil {
		return err
	}
	config := telemetry.UseProfile(profile)
	config.ServiceName = serviceName
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
		config.Endpoint = endpoint
	}
	if err := telemetry.Initialize(config); err != nil {
		return err
	}
	telemetry.EnableFrameworkIntegration(nil)
	return nil
}

func connectRedis(connection core.RedisConnectionConfig) (redis.UniversalClient, error) {
	return core.NewRedisUniversalClient(connection)
}

// Standalone reviewers suppress event attributes by default. The bundled
// manifests explicitly enable them for the Collector's review privacy policy.
func configureReviewTracePrivacy() error {
	if os.Getenv("OTEL_EVENT_ATTRIBUTE_COUNT_LIMIT") != "" {
		return nil
	}
	return os.Setenv("OTEL_EVENT_ATTRIBUTE_COUNT_LIMIT", "0")
}
