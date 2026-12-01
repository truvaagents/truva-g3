package main

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

type ReviewConfig struct {
	Mode             string
	Port             int
	Redis            core.RedisConnectionConfig
	RedisKeyspace    core.RedisKeyspace
	Namespace        string
	WorkerCount      int
	TaskTimeout      time.Duration
	DequeueTimeout   time.Duration
	ReadinessTimeout time.Duration

	WebhookMaxAttempts int
	WebhookEnabled     bool
	WebhookSecret      string
	ReviewDrafts       bool

	DefaultPost                 bool
	AllowedRepos                AllowedRepoSet
	AllowRequestChanges         bool
	RequestChangesMinConfidence float64
	DryRun                      bool
	PostingDisabled             bool
	PostMinInterval             time.Duration

	ModelInputTokens      int
	OutputTokens          int
	TokenSafetyMargin     int
	WaitSeconds           int
	ReplayPollInterval    time.Duration
	MaxModelCalls         int
	MaxDependencyPasses   int
	MaxInvestigationSteps int
	MaxEvidenceReadBytes  int
	MaxFiles              int
	MaxSourceBytes        int
	ReplyBodyBytes        int
	MaxWholePRTokens      int
	MaxShardTokens        int
	HugePRTokenThreshold  int
	MaxParallelShards     int
	SkipGenerated         bool
	SkipLockfiles         bool

	ManifestModel string
	ShardModel    string
	MergeModel    string
}

type AllowedRepoSet map[string]struct{}

func (s AllowedRepoSet) Contains(fullName string) bool {
	_, ok := s[strings.ToLower(fullName)]
	return ok
}

func LoadReviewConfig() (*ReviewConfig, error) {
	for _, name := range []string{
		"PORT",
		"WORKER_COUNT",
		"TRUVAG3_PR_REVIEW_MODEL_INPUT_TOKENS",
		"TRUVAG3_PR_REVIEW_OUTPUT_TOKENS",
		"TRUVAG3_PR_REVIEW_TOKEN_SAFETY_MARGIN",
		"TRUVAG3_PR_REVIEW_WAIT_SECONDS",
		"TRUVAG3_PR_REVIEW_MAX_FILES",
		"TRUVAG3_PR_REVIEW_MAX_SOURCE_BYTES",
		"TRUVAG3_PR_REVIEW_REPLY_BODY_BYTES",
		"TRUVAG3_PR_REVIEW_MAX_MODEL_CALLS",
		"TRUVAG3_PR_REVIEW_WEBHOOK_MAX_ATTEMPTS",
		"TRUVAG3_PR_REVIEW_MAX_DEPENDENCY_PASSES",
		"TRUVAG3_PR_REVIEW_MAX_INVESTIGATION_STEPS",
		"TRUVAG3_PR_REVIEW_MAX_EVIDENCE_READ_BYTES",
		"TRUVAG3_PR_REVIEW_MAX_WHOLE_PR_TOKENS",
		"TRUVAG3_PR_REVIEW_MAX_SHARD_TOKENS",
		"TRUVAG3_PR_REVIEW_HUGE_PR_TOKEN_THRESHOLD",
		"TRUVAG3_PR_REVIEW_MAX_PARALLEL_SHARDS",
	} {
		if value, present := os.LookupEnv(name); present {
			if _, err := strconv.Atoi(value); err != nil {
				return nil, fmt.Errorf("invalid integer configuration %s", name)
			}
		}
	}
	for _, name := range []string{
		"TRUVAG3_PR_REVIEW_WEBHOOK_ENABLED",
		"TRUVAG3_PR_REVIEW_REVIEW_DRAFTS",
		"TRUVAG3_PR_REVIEW_DEFAULT_POST",
		"TRUVAG3_PR_REVIEW_ALLOW_REQUEST_CHANGES",
		"TRUVAG3_PR_REVIEW_DRY_RUN",
		"TRUVAG3_PR_REVIEW_POSTING_DISABLED",
		"TRUVAG3_PR_REVIEW_SKIP_GENERATED",
		"TRUVAG3_PR_REVIEW_SKIP_LOCKFILES",
	} {
		if value, present := os.LookupEnv(name); present && value != "true" && value != "false" {
			return nil, fmt.Errorf("invalid boolean configuration %s", name)
		}
	}
	for _, name := range []string{
		"TRUVAG3_PR_REVIEW_TASK_TIMEOUT",
		"TRUVAG3_PR_REVIEW_REPLAY_POLL_INTERVAL",
		"TRUVAG3_PR_REVIEW_POST_MIN_INTERVAL",
		"TRUVAG3_PR_REVIEW_DEQUEUE_TIMEOUT",
		"TRUVAG3_PR_REVIEW_READINESS_TIMEOUT",
	} {
		if value, present := os.LookupEnv(name); present {
			if _, err := time.ParseDuration(value); err != nil {
				return nil, fmt.Errorf("invalid duration configuration %s", name)
			}
		}
	}

	if value, present := os.LookupEnv("TRUVAG3_PR_REVIEW_REQUEST_CHANGES_MIN_CONFIDENCE"); present {
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("invalid review confidence configuration")
		}
	}
	resolution, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("redis configuration: %w", err)
	}
	keyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		return nil, fmt.Errorf("redis namespace: %w", err)
	}
	cfg := &ReviewConfig{
		Mode:             os.Getenv("TRUVAG3_MODE"),
		Port:             envInt("PORT", 8382),
		Redis:            resolution,
		RedisKeyspace:    keyspace,
		Namespace:        os.Getenv("NAMESPACE"),
		WorkerCount:      envInt("WORKER_COUNT", 3),
		TaskTimeout:      envDuration("TRUVAG3_PR_REVIEW_TASK_TIMEOUT", 30*time.Minute),
		DequeueTimeout:   envDuration("TRUVAG3_PR_REVIEW_DEQUEUE_TIMEOUT", time.Second),
		ReadinessTimeout: envDuration("TRUVAG3_PR_REVIEW_READINESS_TIMEOUT", 2*time.Second),

		WebhookMaxAttempts: envInt("TRUVAG3_PR_REVIEW_WEBHOOK_MAX_ATTEMPTS", defaultWebhookMaxAttempts),
		WebhookEnabled:     envBool("TRUVAG3_PR_REVIEW_WEBHOOK_ENABLED", false),
		WebhookSecret:      os.Getenv("GITHUB_WEBHOOK_SECRET"),
		ReviewDrafts:       envBool("TRUVAG3_PR_REVIEW_REVIEW_DRAFTS", false),

		DefaultPost:                 envBool("TRUVAG3_PR_REVIEW_DEFAULT_POST", false),
		AllowedRepos:                parseAllowedRepos(os.Getenv("TRUVAG3_PR_REVIEW_ALLOWED_REPOS")),
		AllowRequestChanges:         envBool("TRUVAG3_PR_REVIEW_ALLOW_REQUEST_CHANGES", false),
		RequestChangesMinConfidence: envFloat("TRUVAG3_PR_REVIEW_REQUEST_CHANGES_MIN_CONFIDENCE", 0.90),
		DryRun:                      envBool("TRUVAG3_PR_REVIEW_DRY_RUN", true),
		PostingDisabled:             envBool("TRUVAG3_PR_REVIEW_POSTING_DISABLED", false),
		PostMinInterval:             envDuration("TRUVAG3_PR_REVIEW_POST_MIN_INTERVAL", time.Hour),

		ModelInputTokens:      envInt("TRUVAG3_PR_REVIEW_MODEL_INPUT_TOKENS", 128000),
		OutputTokens:          envInt("TRUVAG3_PR_REVIEW_OUTPUT_TOKENS", 4096),
		TokenSafetyMargin:     envInt("TRUVAG3_PR_REVIEW_TOKEN_SAFETY_MARGIN", 4096),
		WaitSeconds:           envInt("TRUVAG3_PR_REVIEW_WAIT_SECONDS", 20),
		ReplayPollInterval:    envDuration("TRUVAG3_PR_REVIEW_REPLAY_POLL_INTERVAL", 250*time.Millisecond),
		MaxEvidenceReadBytes:  envInt("TRUVAG3_PR_REVIEW_MAX_EVIDENCE_READ_BYTES", 16000),
		MaxInvestigationSteps: envInt("TRUVAG3_PR_REVIEW_MAX_INVESTIGATION_STEPS", 32),
		MaxModelCalls:         envInt("TRUVAG3_PR_REVIEW_MAX_MODEL_CALLS", 16),
		MaxDependencyPasses:   envInt("TRUVAG3_PR_REVIEW_MAX_DEPENDENCY_PASSES", 3),
		MaxFiles:              envInt("TRUVAG3_PR_REVIEW_MAX_FILES", 100),
		ReplyBodyBytes:        envInt("TRUVAG3_PR_REVIEW_REPLY_BODY_BYTES", 15000),
		MaxSourceBytes:        envInt("TRUVAG3_PR_REVIEW_MAX_SOURCE_BYTES", 8<<20),
		MaxWholePRTokens:      envInt("TRUVAG3_PR_REVIEW_MAX_WHOLE_PR_TOKENS", 80000),
		MaxShardTokens:        envInt("TRUVAG3_PR_REVIEW_MAX_SHARD_TOKENS", 60000),
		HugePRTokenThreshold:  envInt("TRUVAG3_PR_REVIEW_HUGE_PR_TOKEN_THRESHOLD", 500000),
		MaxParallelShards:     envInt("TRUVAG3_PR_REVIEW_MAX_PARALLEL_SHARDS", 4),
		SkipGenerated:         envBool("TRUVAG3_PR_REVIEW_SKIP_GENERATED", true),
		SkipLockfiles:         envBool("TRUVAG3_PR_REVIEW_SKIP_LOCKFILES", true),

		ManifestModel: envOrDefault("TRUVAG3_PR_REVIEW_MANIFEST_MODEL", "fast"),
		ShardModel:    envOrDefault("TRUVAG3_PR_REVIEW_SHARD_MODEL", "smart"),
		MergeModel:    envOrDefault("TRUVAG3_PR_REVIEW_MERGE_MODEL", "fast"),
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *ReviewConfig) Validate() error {
	if c.WebhookMaxAttempts < 1 {
		return fmt.Errorf("TRUVAG3_PR_REVIEW_WEBHOOK_MAX_ATTEMPTS must be positive")
	}
	// Both the investigation and the final summary need planning and synthesis.
	const minModelCalls = 2 + summaryModelCalls
	if c.MaxModelCalls < minModelCalls || c.MaxModelCalls > 64 {
		return fmt.Errorf("TRUVAG3_PR_REVIEW_MAX_MODEL_CALLS must be between %d and 64", minModelCalls)
	}
	if c.ReplayPollInterval <= 0 {
		return fmt.Errorf("synchronous replay poll interval must be positive")
	}
	if c.DequeueTimeout < time.Second || c.DequeueTimeout > 5*time.Second || c.ReadinessTimeout <= 0 || c.ReadinessTimeout > 2*time.Second {
		return fmt.Errorf("dequeue timeout must be between 1s and 5s; readiness timeout must be positive and at most 2s")
	}
	if c.Mode != "" && c.Mode != "api" && c.Mode != "worker" {
		return fmt.Errorf("invalid TRUVAG3_MODE %q; expected 'api', 'worker', or unset", c.Mode)
	}
	if c.MaxEvidenceReadBytes < 512 || c.MaxEvidenceReadBytes > 4<<20 {
		return fmt.Errorf("evidence read bytes must be between 512 and 4194304")
	}
	if c.MaxInvestigationSteps < 1 || c.MaxInvestigationSteps > 200 {
		return fmt.Errorf("investigation steps must be between 1 and 200")
	}
	if c.ReplyBodyBytes < 512 || c.ReplyBodyBytes > 15000 {
		return fmt.Errorf("reply body budget must be between 512 and 15000 bytes")
	}
	if c.ModelInputTokens <= c.OutputTokens+c.TokenSafetyMargin+4096 || c.OutputTokens < 1 || c.TokenSafetyMargin < 0 || c.MaxShardTokens < 4096 ||
		c.MaxWholePRTokens < 4096 ||
		c.WaitSeconds < 0 ||
		c.WaitSeconds > 120 ||
		c.MaxDependencyPasses < 1 ||
		c.MaxFiles > 1000 ||
		c.MaxSourceBytes > 32<<20 ||
		c.Port < 1 ||
		c.Port > 65535 ||
		math.IsNaN(c.RequestChangesMinConfidence) ||
		math.IsInf(c.RequestChangesMinConfidence, 0) ||
		c.MaxFiles < 1 ||
		c.MaxSourceBytes < 4096 ||
		c.MaxParallelShards < 1 ||
		c.MaxParallelShards > 16 ||
		c.TaskTimeout <= 0 ||
		c.RequestChangesMinConfidence < 0 ||
		c.RequestChangesMinConfidence > 1 {
		return fmt.Errorf("invalid review budgets, timeout, concurrency or confidence configuration")
	}
	if c.WorkerCount < 1 || c.WorkerCount > 64 {
		return fmt.Errorf("worker count must be between 1 and 64")
	}
	// Model aliases must be non-empty — they're passed verbatim to the AI
	// client's Model field. An empty Model can lead to silent fallbacks or
	// provider-specific surprises. Restore defaults if an operator set them
	// to empty in .env (e.g. `TRUVAG3_PR_REVIEW_SHARD_MODEL=`).
	if c.ManifestModel == "" {
		c.ManifestModel = "fast"
	}
	if c.ShardModel == "" {
		c.ShardModel = "smart"
	}
	if c.MergeModel == "" {
		c.MergeModel = "fast"
	}
	return nil
}

func parseAllowedRepos(csv string) AllowedRepoSet {
	set := AllowedRepoSet{}
	for _, r := range strings.Split(csv, ",") {
		r = strings.TrimSpace(r)
		if r != "" {
			set[strings.ToLower(r)] = struct{}{}
		}
	}
	return set
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(os.Getenv(key)) {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	default:
		return def
	}
}

func envFloat(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}
