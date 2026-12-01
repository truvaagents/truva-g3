package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type stalledReviewDiscovery struct {
	core.Discovery
	started, release chan struct{}
}

func (d *stalledReviewDiscovery) Discover(context.Context, core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	close(d.started)
	<-d.release
	return nil, nil
}

func TestReviewInitializationDoesNotBlockHealthOrPublishAfterStop(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "stop"}[stop], func(t *testing.T) {
			a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: testConfig(), orchConfig: orchestration.NewDefaultOrchestratorConfig()}
			a.AI = &fixtureAI{t: t}
			d := &stalledReviewDiscovery{started: make(chan struct{}), release: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- a.initializeOrchestrator(ctx, d) }()
			<-d.started
			var once sync.Once
			release := func() { once.Do(func() { close(d.release) }) }
			defer release()
			probe := make(chan int, 1)
			go func() {
				w := httptest.NewRecorder()
				a.handleHealth(w, httptest.NewRequest("GET", "/health", nil))
				probe <- w.Code
			}()
			select {
			case code := <-probe:
				if code != 200 {
					t.Fatal(code)
				}
			case <-time.After(time.Second):
				t.Fatal("health blocked by initialization")
			}
			if stop {
				if err := a.closeOrchestration(); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			release()
			err := <-done
			if err == nil || a.GetOrchestrator() != nil {
				t.Fatalf("late instance published: %v", err)
			}
			if !stop && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

func TestReviewDisabledDebugDoesNotComposeUnusedRoles(t *testing.T) {
	server := miniredis.RunT(t)
	t.Setenv("REDIS_URL", "redis://"+server.Addr())
	t.Setenv("TRUVAG3_EXECUTION_DEBUG_STORE_ENABLED", "false")
	t.Setenv("TRUVAG3_LLM_DEBUG_ENABLED", "false")
	t.Setenv("TRUVAG3_LLM_DEBUG_REDIS_DB", "1")
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: testConfig()}
	if err := a.prepareOrchestration(); err != nil {
		t.Fatal(err)
	}
	defer a.closeOrchestration()
	if a.orchDebugBackends != nil || a.orchConfig.LLMDebugStore != nil || a.orchConfig.ExecutionStoreBackend != nil {
		t.Fatal("disabled debug storage composed")
	}
}

type memoryFailureLogger struct {
	core.NoOpLogger
	warnings chan string
}

func (l *memoryFailureLogger) WarnWithContext(_ context.Context, _ string, fields map[string]interface{}) {
	if kind, _ := fields["error_type"].(string); kind != "" {
		l.warnings <- kind
	}
}
func TestReviewMemoryRuntimeFailureUsesConfiguredLogger(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	defer client.Close()
	cfg := testConfig()
	keyspace, err := core.NewRedisKeyspace("memory-logger-fixture")
	if err != nil {
		t.Fatal(err)
	}
	cfg.RedisKeyspace = keyspace
	a := &PRReviewAgent{BaseAgent: core.NewBaseAgent(reviewerPosterID), Config: cfg, RedisClient: client}
	logger := &memoryFailureLogger{warnings: make(chan string, 10)}
	a.Logger = logger
	backends := a.setupSharedMemory()
	if backends == nil {
		t.Fatal("memory unavailable")
	}
	defer backends.Close()
	server.SetError("ERR injected write failure")
	if err := a.Episodic.RecordEvent(t.Context(), core.AgentEvent{AgentName: reviewerPosterID, AgentDomain: "infrastructure", ActionType: "review_completed", Scope: core.ScopeSharedDomain}); err != nil {
		t.Fatal(err)
	}
	select {
	case kind := <-logger.warnings:
		if kind != "stream_write" {
			t.Fatal(kind)
		}
	case <-time.After(time.Second):
		t.Fatal("memory failure disappeared into silent logger")
	}
}
