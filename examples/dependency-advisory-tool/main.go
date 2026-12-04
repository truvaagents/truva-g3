package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("Dependency advisory tool stopped: %v", err)
	}
}

func run() error {
	// Validate configuration first
	config, err := loadConfig(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	if _, err = core.ResolveRedisConnectionConfig(nil, os.LookupEnv); err != nil {
		return fmt.Errorf("discovery configuration: %w", core.RedactSensitiveError(err))
	}

	// Create the tool FIRST so the component type is set for telemetry, then
	// initialize telemetry, then build the traced upstream client.
	tool := newAdvisoryTool(config, nil)
	initTelemetry()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			tool.Logger.Warn("Telemetry shutdown failed", map[string]any{"operation": "shutdown", "error": err.Error()})
		}
	}()
	client := newOSVClient(config)
	defer client.Close()
	tool.source = client
	mavenHTTP := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 4})
	mavenHTTP.Timeout = config.Limits.UpstreamTimeout
	mavenHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	defer mavenHTTP.CloseIdleConnections()
	tool.maven = mavenCentral(mavenHTTP, config.Limits.UpstreamRequests)

	framework, err := core.NewFramework(tool,
		core.WithMiddleware(toolProbes),
		core.WithName(serviceName),
		core.WithPort(config.Port),
		core.WithNamespace(os.Getenv("NAMESPACE")),

		// Discovery configuration (tools can register but not discover)
		core.WithDiscovery(true, "redis"),

		// Server-to-server callers only; this tool has no browser clients.
		core.WithCORS([]string{"*"}, true),

		core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),

		// Distributed tracing middleware — excludes health endpoints to reduce noise
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig(serviceName,
			&telemetry.TracingMiddlewareConfig{
				ExcludedPaths: []string{"/health", "/live", "/metrics", "/ready", "/api/capabilities"},
			},
		)),
	)
	if err != nil {
		return fmt.Errorf("create framework: %w", err)
	}

	tool.Logger.Info("Dependency advisory tool ready to start", map[string]any{
		"operation":                "startup",
		"port":                     config.Port,
		"private_module_prefixes":  len(config.PrivatePrefixes),
		"private_package_prefixes": len(config.PrivatePackages),
		"ecosystems":               len(supportedEcosystems),
		"manifest_types":           len(manifestKinds),
	})

	// Set up graceful shutdown
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("run framework: %w", err)
	}
	return nil
}

// initTelemetry sets up telemetry based on environment
func initTelemetry() {
	profile := telemetry.ProfileDevelopment
	switch os.Getenv("APP_ENV") {
	case "production", "prod":
		profile = telemetry.ProfileProduction
	case "staging", "stage", "qa":
		profile = telemetry.ProfileStaging
	}

	config := telemetry.UseProfile(profile)
	config.ServiceName = serviceName
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
		config.Endpoint = endpoint
	}

	if err := telemetry.Initialize(config); err != nil {
		// Use fmt before the framework logger is available
		fmt.Fprintln(os.Stderr, "Telemetry initialization failed; dependency advisory tool will continue without telemetry")
		return
	}

	// Enable framework integration so core components (registry, discovery)
	// emit metrics. Must be called after Initialize.
	telemetry.EnableFrameworkIntegration(nil)
}
