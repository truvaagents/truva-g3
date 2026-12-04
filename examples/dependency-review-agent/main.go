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
	"syscall"
	"time"

	"github.com/truvaagents/truva-g3/ai"
	_ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
	_ "github.com/truvaagents/truva-g3/ai/providers/gemini"
	_ "github.com/truvaagents/truva-g3/ai/providers/openai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/orchestration/redisprovider"
	"github.com/truvaagents/truva-g3/telemetry"
)

const serviceName = "dependency-review-agent"

func main() {
	if err := run(); err != nil {
		log.Fatal(core.RedactSensitiveError(err))
	}
}

func run() error {
	port := 8398
	if raw, set := os.LookupEnv("PORT"); set {
		var err error
		port, err = strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return errors.New("PORT must be between 1 and 65535")
		}
	}
	connection, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
	if err != nil {
		return err
	}
	core.SetCurrentComponentType(core.ComponentTypeAgent)
	if err := configureReviewTracePrivacy(); err != nil {
		return err
	}
	cfg := telemetry.UseProfile(telemetry.ProfileProduction)
	cfg.ServiceName = serviceName
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
		cfg.Endpoint = endpoint
	}
	if err := telemetry.Initialize(cfg); err != nil {
		log.Print("dependency review telemetry initialization failed")
	} else {
		telemetry.EnableFrameworkIntegration(nil)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			log.Print("dependency review telemetry shutdown failed")
		}
	}()

	agent := newDependencyAgent()
	agent.limits, err = loadScanLimits(os.LookupEnv)
	if err != nil {
		return err
	}
	if err := agent.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}); err != nil {
		return fmt.Errorf("register liveness probe: %w", err)
	}
	framework, err := core.NewFramework(agent, core.WithName(serviceName), core.WithPort(port),
		core.WithNamespace(os.Getenv("NAMESPACE")), core.WithRedisConnection(connection), core.WithDiscovery(true, "redis"),
		core.WithMiddleware(telemetry.TracingMiddlewareWithConfig(serviceName, &telemetry.TracingMiddlewareConfig{
			ExcludedPaths: []string{"/health", "/live", "/ready", "/metrics", "/api/capabilities", reviewPath + "/schema", manifestReviewPath + "/schema", repositoryReviewPath + "/schema", comparisonPath + "/schema"},
		})))
	if err != nil {
		return err
	}
	if raw, ok := os.LookupEnv("TRUVAG3_DEPENDENCY_REVIEW_TIMEOUT"); ok {
		agent.reviewTimeout, err = time.ParseDuration(raw)
		if err != nil || agent.reviewTimeout <= 2*time.Second {
			return errors.New("TRUVAG3_DEPENDENCY_REVIEW_TIMEOUT must exceed the two-second completion reserve")
		}
	}
	if write := agent.Config.HTTP.WriteTimeout; write > 0 && agent.reviewTimeout >= write {
		return errors.New("the dependency review timeout must be shorter than the HTTP write timeout")
	}
	scanTTL := 7 * 24 * time.Hour
	if raw, ok := os.LookupEnv("TRUVAG3_DEPENDENCY_SCAN_TTL"); ok {
		scanTTL, err = time.ParseDuration(raw)
		if err != nil || scanTTL < time.Second {
			return errors.New("TRUVAG3_DEPENDENCY_SCAN_TTL must be at least one second")
		}
	}
	keyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		return err
	}
	scanRedis, err := core.NewRedisUniversalClient(connection)
	if err != nil {
		return err
	}
	defer func() { _ = scanRedis.Close() }()
	agent.scans = redisScanStore{client: scanRedis, ttl: scanTTL, prefix: keyspace.Plain("dependency-review-scans", os.Getenv("NAMESPACE"))}
	backends, err := redisprovider.NewDefaultBackends(agent.Logger, redisprovider.WithDefaultBackendRoles(
		redisprovider.ClientRoleSkills, redisprovider.ClientRoleExecution, redisprovider.ClientRoleLLMDebug))
	if err != nil {
		return err
	}
	defer func() {
		if err := backends.Close(); err != nil {
			agent.Logger.Warn("Dependency review backends did not close cleanly", map[string]any{"operation": "shutdown"})
		}
	}()
	binding := orchestration.SkillBinding{
		Namespace: "dependencies", Name: "dependency-review", Version: "published",
		Required: true, Activation: orchestration.SkillActivationAlways,
	}
	resolved, err := orchestration.ResolveOrchestratorConfig(orchestration.ConfigResolution{
		Environment: orchestration.EnvironmentStrict,
		Options: []orchestration.OrchestratorOption{
			orchestration.WithSkills(orchestration.SkillConfig{Enabled: true, Bindings: []orchestration.SkillBinding{binding}}),
			orchestration.WithSkillRegistry(backends.Backends().SkillRegistry()),
		},
	})
	if err != nil {
		return err
	}
	config := resolved.Config
	if !config.Skills.Enabled || len(config.Skills.Bindings) != 1 || config.Skills.Bindings[0] != binding {
		return errors.New("dependencies/dependency-review must remain the required always-active published skill")
	}
	configureDependencyOrchestration(config)
	if err := orchestration.WireOrchestratorBackends(config, backends.Backends()); err != nil {
		return err
	}
	client, err := newReviewAIClient(agent.Logger)
	if err != nil {
		return err
	}
	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancelCause(signals)
	defer cancel(nil)
	init := &initializer{agent: agent, config: config, client: client, namespace: os.Getenv("NAMESPACE"), cancelService: cancel}
	framework.RegisterRunnable(init)
	err = framework.Run(ctx)
	cancel(nil)
	init.wait()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return errors.Join(err, cause)
	}
	return err
}

func newReviewAIClient(logger core.Logger) (*ai.ChainClient, error) {
	options := []ai.ChainOption{ai.WithChainLogger(reviewDiagnosticLogger{logger}), ai.WithChainTelemetry(telemetry.GetTelemetryProvider())}
	if order := os.Getenv("TRUVAG3_DEPENDENCY_REVIEW_PROVIDER_CHAIN"); order != "" {
		aliases := strings.Split(order, ",")
		for i, alias := range aliases {
			aliases[i] = strings.TrimSpace(alias)
			if aliases[i] == "" {
				return nil, errors.New("TRUVAG3_DEPENDENCY_REVIEW_PROVIDER_CHAIN contains an empty provider alias")
			}
		}
		options = append(options, ai.WithProviderChain(aliases...))
	}
	return ai.NewChainClient(options...)
}

// Standalone reviewers suppress event attributes by default. The bundled
// manifests explicitly enable them for the Collector's review privacy policy.
func configureReviewTracePrivacy() error {
	if os.Getenv("OTEL_EVENT_ATTRIBUTE_COUNT_LIMIT") != "" {
		return nil
	}
	return os.Setenv("OTEL_EVENT_ATTRIBUTE_COUNT_LIMIT", "0")
}
