package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type stalledChatDiscovery struct {
	core.Discovery
	started, release chan struct{}
}

func (d *stalledChatDiscovery) Discover(context.Context, core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	close(d.started)
	<-d.release
	return nil, nil
}
func TestChatStartupRemainsLiveAndRejectsLatePublication(t *testing.T) {
	t.Setenv("TRUVAG3_SKILLS_ENABLED", "false")
	t.Setenv("TRUVAG3_SKILL_BINDINGS_JSON", "[]")
	t.Setenv("TRUVAG3_LLM_DEBUG_ENABLED", "false")
	t.Setenv("TRUVAG3_EXECUTION_DEBUG_STORE_ENABLED", "false")
	a := &DevOpsChatAgent{BaseAgent: core.NewBaseAgent("fixture")}
	a.AI = &sseFixtureAI{}
	d := &stalledChatDiscovery{started: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- a.InitializeOrchestrator(ctx, d, nil, orchestration.DefaultHITLConfig(), nil, nil, nil)
	}()
	var once sync.Once
	release := func() { once.Do(func() { close(d.release) }) }
	defer release()
	select {
	case <-d.started:
	case err := <-done:
		t.Fatalf("startup stopped early: %v", err)
	case <-time.After(time.Second):
		t.Fatal("startup did not reach discovery")
	}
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
		t.Fatal("liveness blocked")
	}
	cancel()
	a.stopOrchestrator()
	release()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if a.GetOrchestrator() != nil {
		t.Fatal("late instance published")
	}
}
func TestChatInitializerCancelsDiscoveryWait(t *testing.T) {
	a := &DevOpsChatAgent{BaseAgent: core.NewBaseAgent("fixture")}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- (&chatOrchestratorInitializer{agent: a}).Start(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("initializer escaped lifecycle")
	}
}
func TestChatDisabledDebugIgnoresUnusedRedisConfiguration(t *testing.T) {
	t.Setenv("REDIS_URL", "invalid-unused")
	cfg := orchestration.NewDefaultOrchestratorConfig()
	owner, err := configureChatDebugBackends(cfg, &core.NoOpLogger{})
	if err != nil || owner != nil {
		t.Fatalf("disabled feature accessed Redis: %v", err)
	}
}

func TestChatReadinessBudgetValidation(t *testing.T) {
	for _, value := range []string{"", "0s", "-1s", "3s", "bad", "20ms"} {
		_, err := chatReadinessTimeout(func(string) (string, bool) { return value, true })
		if (err == nil) != (value == "20ms") {
			t.Fatalf("value %q: %v", value, err)
		}
	}
}

type chatProbeRedis struct {
	redis.UniversalClient
	calls             atomic.Int32
	release, finished chan struct{}
}

func (p *chatProbeRedis) Ping(context.Context) *redis.StatusCmd {
	p.calls.Add(1)
	<-p.release
	close(p.finished)
	return redis.NewStatusResult("", errors.New("fixture stalled"))
}
func TestChatReadinessBoundsUncooperativeRedisAndLivenessAvoidsIO(t *testing.T) {
	probe := &chatProbeRedis{release: make(chan struct{}), finished: make(chan struct{})}
	wrapper, err := core.NewRedisClientWithClient(probe, "probe-fixture", &core.NoOpLogger{})
	if err != nil {
		t.Fatal(err)
	}
	a := &DevOpsChatAgent{BaseAgent: core.NewBaseAgent("fixture"), orchestrator: &orchestration.AIOrchestrator{}, sessionStore: &SessionStore{client: wrapper}, readinessTimeout: 20 * time.Millisecond}
	live := httptest.NewRecorder()
	a.handleHealth(live, httptest.NewRequest("GET", "/health", nil))
	if live.Code != 200 || probe.calls.Load() != 0 {
		t.Fatal("liveness used dependency")
	}
	start := time.Now()
	ready := httptest.NewRecorder()
	a.handleReady(ready, httptest.NewRequest("GET", "/ready", nil))
	again := httptest.NewRecorder()
	a.handleReady(again, httptest.NewRequest("GET", "/ready", nil))
	close(probe.release)
	<-probe.finished
	if ready.Code != 503 || again.Code != 503 || time.Since(start) > time.Second || probe.calls.Load() != 1 {
		t.Fatal("unbounded response or overlapping probes")
	}
}
