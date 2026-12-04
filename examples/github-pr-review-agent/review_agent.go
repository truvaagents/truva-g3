package main

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/memory"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/orchestration/redisprovider"
	"github.com/truvaagents/truva-g3/telemetry"
)

type PRReviewAgent struct {
	readinessInFlight sync.Mutex
	*core.BaseAgent

	orchMu            sync.RWMutex
	orch              *orchestration.AIOrchestrator
	orchConfig        *orchestration.OrchestratorConfig
	orchBackends      *redisprovider.OwnedBackends
	orchDebugBackends *redisprovider.OwnedBackends
	orchClosed        bool
	aiChainError      error
	aiFallbackError   error

	Config       *ReviewConfig
	ToolClient   *GitHubToolClient
	HTTPClient   *http.Client
	RedisClient  redis.UniversalClient
	TaskQueue    core.TaskQueue
	TaskStore    core.TaskStore
	webhookTasks *webhookTasks

	// Episodic is the optional shared-memory write surface. Captured from
	// SharedBackends.ToDeps().Episodic at construction so handlers can call
	// RecordEvent directly without re-resolving every call. Nil when shared
	// memory is unavailable; handlers must nil-check.
	Episodic core.EpisodicMemory
}

// Declare before main initializes telemetry. Constructors run after Initialize,
// when it is too late for DeclareMetrics to pre-register these instruments.
func init() { declareMetrics() }

// Counter names end in _total because the current telemetry emission API routes
// by name. Declaration metadata alone does not control the emitted type.
func declareMetrics() {
	telemetry.DeclareMetrics("github-pr-review-agent", telemetry.ModuleConfig{
		Metrics: []telemetry.MetricDefinition{
			{
				Name:   "github_pr_review.comment_responses_total",
				Type:   "counter",
				Help:   "Comment response outcomes, including ignored and blocked events.",
				Labels: []string{"status", "post_status"},
			},
			{Name: "github_pr_review.comment_response_duration_ms", Type: "histogram", Help: "PR comment response duration.", Unit: "milliseconds"},
			{Name: "github_pr_review.tasks_processed_total", Type: "counter",
				Help: "Review tasks completed by status.", Labels: []string{"status", "decision"}},
			{Name: "github_pr_review.task_duration_ms", Type: "histogram",
				Help: "End-to-end review task duration.", Unit: "milliseconds"},
			{Name: "github_pr_review.shards_reviewed_total", Type: "counter",
				Help: "Shards reviewed by status.", Labels: []string{"status"}},
			{Name: "github_pr_review.findings_total", Type: "counter",
				Help: "Verified findings by severity.", Labels: []string{"severity", "stage"}},
			{Name: "github_pr_review.coverage_gaps_total", Type: "counter",
				Help: "Reported coverage gaps by stage; entries can refer to the same file.", Labels: []string{"stage"}},
			{Name: "github_pr_review.posts_attempted_total", Type: "counter",
				Help: "Review and follow-up publication attempts by outcome.", Labels: []string{"kind", "outcome", "decision"}},
			{Name: "github_pr_review.provider_errors_total", Type: "counter",
				Help: "Logical AI calls returning errors after provider retries/failover.", Labels: []string{"status"}},
			{Name: "github_pr_review.findings_dropped_total", Type: "counter",
				Help: "Findings rejected or duplicated during evidence verification.", Labels: []string{"stage"}},
		},
	})
}

func NewPRReviewAgent(
	redisClient redis.UniversalClient,
	taskQueue core.TaskQueue,
	taskStore core.TaskStore,
	cfg *ReviewConfig,
	memBackends *memory.SharedBackends, // may be nil; handlers nil-check
) (*PRReviewAgent, error) {
	base := core.NewBaseAgent("github-pr-review-agent")

	chainClient, err := ai.NewChainClient(
		ai.WithChainTelemetry(telemetry.GetTelemetryProvider()),
		ai.WithChainLogger(base.Logger),
	)
	var chainErr, fallbackErr error
	if err != nil {
		singleClient, serr := ai.NewClient(
			ai.WithTelemetry(telemetry.GetTelemetryProvider()),
			ai.WithLogger(base.Logger),
		)
		if serr == nil {
			base.AI = singleClient
		}
		// BaseAgent still has a NoOpLogger here. Retain diagnostics for the
		// configured logger installed by the framework/worker bootstrap.
		chainErr, fallbackErr = err, serr
	} else {
		base.AI = chainClient
	}

	tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	})
	tracedClient.Timeout = 60 * time.Second

	agent := &PRReviewAgent{
		BaseAgent:       base,
		Config:          cfg,
		HTTPClient:      tracedClient,
		RedisClient:     redisClient,
		TaskQueue:       taskQueue,
		TaskStore:       taskStore,
		aiChainError:    chainErr,
		aiFallbackError: fallbackErr,
	}
	if store, ok := taskStore.(webhookTaskStore); ok {
		agent.webhookTasks = store.webhooks
	}

	// Tool client resolves Discovery lazily at call time, since
	// BaseAgent.Discovery is nil until framework.Run() populates it.
	agent.ToolClient = NewGitHubToolClient(tracedClient, agent)

	// Capture Episodic from the memory backends if available. Handlers
	// nil-check before writing — review correctness never depends on memory.
	if memBackends != nil {
		agent.Episodic = memBackends.ToDeps().Episodic
	}

	if agent.AI == nil && cfg.Mode != "api" {
		tracedClient.CloseIdleConnections()
		return nil, fmt.Errorf("configure review worker AI: %w", fallbackErr)
	}
	agent.registerCapabilities()
	return agent, nil
}

func (a *PRReviewAgent) reportAIInitialization() {
	if a.aiChainError == nil {
		return
	}
	if a.aiFallbackError == nil {
		a.Logger.Warn("Review AI using single-provider fallback", map[string]any{"operation": "review_ai_initialize", "chain_error": core.RedactSensitiveText(a.aiChainError.Error())})
	} else {
		// API-only mode legitimately has no provider. Worker construction fails
		// rather than starting a replica that cannot perform its required work.
		a.Logger.Info("Review API has no local AI runtime", map[string]any{"operation": "review_ai_initialize", "mode": a.Config.Mode})
	}
}
