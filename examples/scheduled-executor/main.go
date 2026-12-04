// Package main — scheduled-executor wiring.
//
// This is the ONLY file in the executor binary that imports a vendor SDK
// (go-redis). It connects Redis, builds the scheduler backends, constructs
// the AgentCatalog, and wires the vendor-neutral Worker with interface-typed
// deps.

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

const (
	defaultPort = 9011
	serviceName = "scheduled-executor"
)

func main() {
	probeSettings, err := loadProbeConfig()
	if err != nil {
		log.Fatal(err)
	}
	if err := validateConfig(); err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	core.SetCurrentComponentType(core.ComponentTypeAgent)

	initTelemetry(serviceName)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			log.Printf("Warning: Telemetry shutdown error: %v", err)
		}
	}()

	// Create the BaseAgent (needs Discovery for target-agent resolution).
	agent := core.NewBaseAgent(serviceName)

	// Resolve the shared Redis/Valkey topology and deployment namespace.
	redisResolution, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
	if err != nil {
		log.Fatalf("Redis configuration error: %v", err)
	}
	redisKeyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		log.Fatalf("Redis namespace error: %v", err)
	}
	redisClient, err := core.NewRedisUniversalClient(redisResolution)
	if err != nil {
		log.Fatalf("Redis connection failed: %v", err)
	}
	defer redisClient.Close()

	var probe sync.Mutex
	readiness := http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !probe.TryLock() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer probe.Unlock()
		if agent.GetDiscovery() == nil || redisClient.Ping(r.Context()).Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}), probeSettings.Timeout, "readiness check timed out")
	if err := agent.HandleFunc("/ready", readiness.ServeHTTP); err != nil {
		log.Fatalf("Register readiness probe: %v", err)
	}

	// Build scheduler backends (producer + consumer from same Redis).
	backends, err := orchestration.NewRedisSchedulerBackends(
		redisClient,
		orchestration.WithRedisSchedulerKeyspace(redisKeyspace),
	)
	if err != nil {
		log.Fatalf("Failed to create scheduler backends: %v", err)
	}

	// Create the framework with full agent configuration.
	port := resolvePort()
	if err := agent.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		log.Fatalf("Register liveness probe: %v", err)
	}
	framework, err := core.NewFramework(agent,
		core.WithName(serviceName),
		core.WithPort(port),
		core.WithNamespace(os.Getenv("NAMESPACE")),
		core.WithRedisConnection(redisResolution),
		core.WithDiscovery(true, "redis"),
		core.WithCORS([]string{"*"}, true),
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig(serviceName, &telemetry.TracingMiddlewareConfig{
			ExcludedPaths: []string{"/health", "/live", "/metrics", "/ready", "/api/capabilities"},
		})),
	)
	if err != nil {
		log.Fatalf("Failed to create framework: %v", err)
	}

	// Resolve target agents through the agent's discovery client after the
	// framework initializes it during Run().
	catalog := newDiscoveryCatalog(agent)

	// Traced HTTP client for outbound POSTs to target agents.
	tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		DisableKeepAlives:   false,
		ForceAttemptHTTP2:   true,
	})
	// No http.Client.Timeout: per-request context.WithTimeout in worker.postOnce
	// (driven by DispatchTimeout / TRUVAG3_EXECUTOR_DISPATCH_TIMEOUT) is the sole authority.

	// Build the worker.
	worker, err := NewWorker(ExecutorDeps{
		Consumer:   backends.TaskConsumer,
		HTTPClient: tracedClient,
		Catalog:    catalog,
		Logger:     agent.Logger,
	})
	if err != nil {
		log.Fatalf("NewWorker: %v", err)
	}

	// Register the worker as a Runnable.
	framework.RegisterRunnable(worker)

	// Periodic catalog refresh (10s cadence, matching the DAG executor).
	refresher := &catalogRefresher{catalog: catalog, logger: agent.Logger}
	framework.RegisterRunnable(refresher)

	// Graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	agent.Logger.Info("Scheduled executor starting", map[string]interface{}{
		"operation": "executor_startup",
		"port":      port,
	})

	if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("Framework error: %v", err)
	}
}

// refreshableCatalog is the subset of the resolver cache the refresher needs.
type refreshableCatalog interface {
	Refresh(ctx context.Context) error
	GetAgentsCount() int
}

// discoveryCatalog is a small discovery-backed cache for target-agent
// resolution. It reads through BaseAgent.Discover so it can be created before
// Framework.Run and still pick up discovery once initialization completes.
type discoveryCatalog struct {
	agent  *core.BaseAgent
	mu     sync.RWMutex
	agents map[string]*core.ServiceInfo
}

func newDiscoveryCatalog(agent *core.BaseAgent) *discoveryCatalog {
	return &discoveryCatalog{
		agent:  agent,
		agents: make(map[string]*core.ServiceInfo),
	}
}

func (c *discoveryCatalog) Refresh(ctx context.Context) error {
	services, err := c.agent.Discover(ctx, core.DiscoveryFilter{Type: core.ComponentTypeAgent})
	if err != nil {
		return err
	}

	agents := make(map[string]*core.ServiceInfo, len(services))
	for _, service := range services {
		if service == nil || service.Name == "" {
			continue
		}
		agents[service.Name] = service
	}

	c.mu.Lock()
	c.agents = agents
	c.mu.Unlock()
	return nil
}

func (c *discoveryCatalog) FindByName(name string) *core.ServiceInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.agents[name]
}

func (c *discoveryCatalog) GetAgentsCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.agents)
}

// catalogRefresher is a core.Runnable that periodically refreshes the
// discovery-backed resolver cache.
type catalogRefresher struct {
	catalog  refreshableCatalog
	logger   core.Logger
	interval time.Duration // default 10s; tests use shorter
}

func (r *catalogRefresher) Start(ctx context.Context) error {
	interval := r.interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			refreshStart := time.Now()
			err := r.catalog.Refresh(ctx)
			elapsed := time.Since(refreshStart)

			status := "success"
			if err != nil {
				status = "failure"
			}
			telemetry.Counter("truvag3.scheduled_executor.catalog_refresh_total",
				"status", status,
				"trigger", "periodic",
				"module", "scheduled-executor",
			)
			telemetry.Histogram("truvag3.scheduled_executor.catalog_refresh_duration_ms",
				float64(elapsed.Milliseconds()),
				"status", status,
				"trigger", "periodic",
				"module", "scheduled-executor",
			)

			if err != nil {
				if r.logger != nil {
					r.logger.Warn("Periodic catalog refresh failed", map[string]interface{}{
						"operation":  "executor_catalog_refresh",
						"error":      err.Error(),
						"error_type": "catalog_refresh_error",
					})
				}
				continue
			}
			telemetry.Gauge("truvag3.scheduled_executor.catalog_agents_known",
				float64(r.catalog.GetAgentsCount()),
				"module", "scheduled-executor",
			)
		}
	}
}

func validateConfig() error {
	if _, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv); err != nil {
		return fmt.Errorf("invalid Redis configuration: %w", err)
	}
	return nil
}

func resolvePort() int {
	if p := os.Getenv("PORT"); p != "" {
		port := 0
		if _, err := fmt.Sscanf(p, "%d", &port); err == nil && port > 0 {
			return port
		}
	}
	return defaultPort
}

func initTelemetry(svcName string) {
	env := os.Getenv("APP_ENV")
	if env == "" {
		env = "development"
	}
	var profile telemetry.Profile
	switch env {
	case "production", "prod":
		profile = telemetry.ProfileProduction
	case "staging", "stage", "qa":
		profile = telemetry.ProfileStaging
	default:
		profile = telemetry.ProfileDevelopment
	}
	config := telemetry.UseProfile(profile)
	config.ServiceName = svcName
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
		config.Endpoint = endpoint
	}
	if err := telemetry.Initialize(config); err != nil {
		log.Printf("Warning: Telemetry initialization failed: %v", err)
		return
	}
	telemetry.EnableFrameworkIntegration(nil)
}
