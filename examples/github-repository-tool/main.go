package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/resilience"
	"github.com/truvaagents/truva-g3/telemetry"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("Repository tool stopped: %v", err)
	}
}

func run() error {
	config, err := loadConfig(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	connection, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
	if err != nil {
		return fmt.Errorf("discovery configuration: %w", core.RedactSensitiveError(err))
	}
	profiles, err := loadProfiles(config)
	if err != nil {
		return err
	}
	tool := newRepositoryTool(config, profiles, nil, nil)
	initTelemetry()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			tool.Logger.Warn("Telemetry shutdown failed", map[string]any{"operation": "shutdown"})
		}
	}()
	framework, err := core.NewFramework(tool,
		core.WithName(serviceName), core.WithPort(config.Port), core.WithNamespace(os.Getenv("NAMESPACE")),
		core.WithDiscovery(true, "redis"), core.WithCORSDefaults(), core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig(serviceName, &telemetry.TracingMiddlewareConfig{
			ExcludedPaths: []string{"/health", "/live", "/metrics", "/ready", "/api/capabilities"},
		}), tool.metadataMiddleware))
	if err != nil {
		return fmt.Errorf("create framework: %w", err)
	}
	breakerConfig := resilience.DefaultConfig()
	breakerConfig.Name = "github-repository-api"
	breakerConfig.ErrorClassifier = githubHealthError
	breakerConfig.Logger = tool.Logger
	breaker, err := resilience.NewCircuitBreaker(breakerConfig)
	if err != nil {
		return fmt.Errorf("GitHub circuit breaker: %w", err)
	}
	quotaRedis, err := core.NewRedisUniversalClient(connection)
	if err != nil {
		return fmt.Errorf("quota store: %w", core.RedactSensitiveError(err))
	}
	defer func() { _ = quotaRedis.Close() }()
	keyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		return err
	}
	quota := &githubQuotaStore{client: quotaRedis, prefix: keyspace.Plain(serviceName, "github-quota")}
	client := newGitHubClient(config, breaker)
	client.quota = quota
	scope := os.Getenv("REPOSITORY_TOOL_GITHUB_QUOTA_SCOPE")
	switch {
	case config.Token == "" && config.App == nil:
		client.quotaScope = "api.github.com:core:anonymous"
	case scope != "":
		client.quotaScope = "api.github.com:core:account:" + hashBytes([]byte(scope))
	case config.App != nil:
		client.quotaScope = "api.github.com:core:installation:" + config.App.installationID
	default:
		client.quotaScope = "api.github.com:core:credential:" + hashBytes([]byte(config.Token))
	}
	defer client.Close()
	tool.github = client
	tool.readiness.timeout = config.ReadinessTimeout
	tool.readiness.quota = func(ctx context.Context) error {
		// Reading the cooldown exercises the same permission required for GitHub
		// requests. An active cooldown is a valid answer from a healthy store.
		_, err := quota.remaining(ctx, client.quotaScope)
		return err
	}
	if slices.ContainsFunc(profiles, func(p repositoryProfile) bool { return p.AnonymousRead }) {
		breakerConfig.Name = "github-public-repository-api"
		publicBreaker, err := resilience.NewCircuitBreaker(breakerConfig)
		if err != nil {
			return fmt.Errorf("public GitHub circuit breaker: %w", err)
		}
		publicConfig := config
		publicConfig.Token = ""
		publicConfig.App = nil
		publicClient := newGitHubClient(publicConfig, publicBreaker)
		publicClient.quota, publicClient.quotaScope = quota, "api.github.com:core:anonymous"
		defer publicClient.Close()
		tool.publicGitHub = publicClient
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	startup, startupCancel := context.WithTimeout(invocationContext(ctx), config.Limits.OperationTimeout)
	if config.App != nil && slices.ContainsFunc(profiles, func(p repositoryProfile) bool { return p.AllowPRReview }) {
		tool.botUserID, err = client.botUserID(startup)
		if err != nil {
			startupCancel()
			return fmt.Errorf("resolve GitHub review bot: %w", err)
		}
	}
	err = tool.pinProfiles(startup)
	startupCancel()
	if err != nil {
		return fmt.Errorf("pin configured repositories: %w", classifyOperationError(err, false))
	}
	for _, profile := range profiles {
		// Draft PRs and review posting both keep their intents in the journal.
		if profile.AllowDraftPR || profile.AllowPRReview {
			store, err := newPublicationStore(config, tool.Logger)
			if err != nil {
				return fmt.Errorf("publication journal: %w", err)
			}
			defer func() {
				if closeErr := store.Close(); closeErr != nil {
					tool.Logger.Warn("Publication journal close failed", map[string]any{"operation": "shutdown"})
				}
			}()
			tool.store = store
			tool.reviews = store
			tool.comments = store
			tool.readiness.journal = store.CheckPolicy
			break
		}
	}
	tool.Logger.Info("GitHub repository tool ready to start", map[string]any{"operation": "startup", "port": config.Port, "profiles": len(profiles), "publication_enabled": tool.store != nil})
	if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("run framework: %w", err)
	}
	return nil
}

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
		fmt.Fprintln(os.Stderr, "Telemetry initialization failed; repository tool will continue without telemetry")
		return
	}
	telemetry.EnableFrameworkIntegration(nil)
}
