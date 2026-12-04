package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("Service failed: %v", err)
	}
}

func run() error {
	probeSettings, err := loadProbeConfig()
	if err != nil {
		return err
	}
	// Validate configuration first
	if err := validateConfig(); err != nil {
		return fmt.Errorf("Configuration error: %w", err)
	}
	redisResolution, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
	if err != nil {
		return fmt.Errorf("Redis configuration error: %w", err)
	}
	redisKeyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		return fmt.Errorf("Redis namespace error: %w", err)
	}

	// Create playwright tool FIRST so component type is set for telemetry
	tool := NewPlaywrightTool()

	// Initialize telemetry AFTER tool creation
	initTelemetry("playwright-tool")
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			tool.Logger.Warn("Telemetry shutdown error", map[string]interface{}{
				"error": err.Error(),
			})
		}
	}()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	defer func() {
		if err := tool.closeTestStore(); err != nil {
			tool.Logger.WarnWithContext(ctx, "Test store shutdown error", map[string]interface{}{
				"operation": "test_store_shutdown", "error_type": "redis_close_error", "error": "test store close failed",
			})
		}
	}()

	// Initialize Redis store for test result indexing (best-effort)
	factory := func() (*TestStore, error) { return NewTestStore(redisResolution, redisKeyspace) }
	var recovery *testStoreRecovery
	store, err := factory()
	if ctx.Err() != nil {
		_ = store.Close()
		return nil
	}
	if err != nil {
		recovery = &testStoreRecovery{tool: tool, factory: factory}
	} else {
		if !tool.installTestStore(ctx, store) {
			_ = store.Close()
		}
	}

	// Get port configuration
	port := 8349
	if portStr := os.Getenv("PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			port = p
		}
	}

	// Framework handles all the complexity

	runtime := &browserRuntimeStartup{check: tool.browser.checkRuntime, timeout: probeSettings.Timeout}
	probes := toolProbes(probeSettings, runtime.ready)
	framework, err := core.NewFramework(tool,
		core.WithMiddleware(probes),
		core.WithName("playwright-tool"),
		core.WithPort(port),
		core.WithNamespace(os.Getenv("NAMESPACE")),

		// Discovery configuration
		core.WithRedisConnection(redisResolution),
		core.WithDiscovery(true, "redis"),

		// CORS for web access
		core.WithCORS([]string{"*"}, true),

		// Development mode
		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),

		// Distributed tracing middleware
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("playwright-tool",
			&telemetry.TracingMiddlewareConfig{
				ExcludedPaths: []string{"/health", "/live", "/metrics", "/ready", "/api/capabilities"},
			},
		)),
	)
	if err != nil {
		return fmt.Errorf("Failed to create framework: %w", err)
	}
	runtime.logger = tool.Logger
	runtime.interval = tool.Config.Discovery.RetryInterval
	framework.RegisterRunnable(runtime)
	if recovery != nil {
		// Register only after framework construction configures the logger.
		tool.Logger.WarnWithContext(ctx, "Test store initialization failed; background recovery enabled", map[string]interface{}{
			"operation": "test_store_initialize", "error_type": "redis_startup_error",
			"error": "test store initialization failed", "retry_seconds": testStoreRetryInterval.Seconds(),
		})
		recovery.onFailure = func(error) {
			tool.Logger.WarnWithContext(ctx, "Test store recovery attempt failed", map[string]interface{}{
				"operation": "test_store_recovery", "error_type": "redis_startup_error",
				"error": "test store initialization failed", "retry_seconds": testStoreRetryInterval.Seconds(),
			})
		}
		recovery.onRecovered = func() {
			tool.Logger.InfoWithContext(ctx, "Test store connection recovered", map[string]interface{}{
				"operation": "test_store_recovery", "service": "playwright-tool",
			})
		}
		framework.RegisterRunnable(recovery)
	}

	tool.Logger.Info("Playwright Tool Service Starting", map[string]interface{}{
		"service":  "playwright-tool",
		"port":     port,
		"s3_ready": tool.s3Ready,
		"store":    tool.testStore() != nil,
	})

	if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("run framework: %w", err)
	}
	return nil
}

// validateConfig validates all required configuration at startup
func validateConfig() error {
	if _, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv); err != nil {
		return fmt.Errorf("invalid Redis configuration: %w", err)
	}

	// S3 config is optional but warn if bucket not set
	s3Bucket := os.Getenv("S3_BUCKET")
	if s3Bucket == "" {
		fmt.Fprintln(os.Stderr, "Warning: S3_BUCKET not set - artifacts will not be persisted to S3")
	}

	if portStr := os.Getenv("PORT"); portStr != "" {
		if _, err := strconv.Atoi(portStr); err != nil {
			return fmt.Errorf("invalid PORT value: %v", err)
		}
	}

	return nil
}

// initTelemetry sets up telemetry based on environment
func initTelemetry(serviceName string) {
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
	config.ServiceName = serviceName

	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
		config.Endpoint = endpoint
	}

	if err := telemetry.Initialize(config); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Telemetry initialization failed: %v\n", err)
		fmt.Fprintln(os.Stderr, "Tool will continue without telemetry")
		return
	}

	telemetry.EnableFrameworkIntegration(nil)
	fmt.Printf("Telemetry initialized for %s\n", serviceName)
}
