package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type stalledSessionCheck struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (d *stalledSessionCheck) check(_ context.Context) error {
	if d.calls.Add(1) == 1 {
		close(d.started)
		// Simulate a Redis operation that does not honor request cancellation.
		<-d.release
	}
	return nil
}

func TestReadinessBoundsStalledSessionCheck(t *testing.T) {
	session := &stalledSessionCheck{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(session.release) })
	t.Cleanup(release)

	agent := &TravelChatAgent{BaseAgent: core.NewBaseAgent("travel-chat-agent")}
	agent.Discovery = core.NewMockDiscovery()

	handler := readinessHandler(agent, 75*time.Millisecond, session.check)
	probe := func() int {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
		return response.Code
	}
	if status := probe(); status != http.StatusServiceUnavailable || session.calls.Load() != 0 {
		t.Fatalf("uninitialized readiness got HTTP %d, session store calls %d", status, session.calls.Load())
	}
	agent.orchestrator = &orchestration.AIOrchestrator{}

	result := make(chan int, 1)
	go func() { result <- probe() }()
	select {
	case <-session.started:
	case <-time.After(2 * time.Second):
		t.Fatal("readiness did not start its session store check")
	}
	select {
	case status := <-result:
		if status != http.StatusServiceUnavailable {
			t.Fatalf("stalled readiness got HTTP %d", status)
		}
	case <-time.After(time.Second):
		t.Fatal("readiness stayed blocked past the response timeout")
	}
	if status := probe(); status != http.StatusServiceUnavailable || session.calls.Load() != 1 {
		t.Fatalf("overlapping readiness got HTTP %d, session store calls %d", status, session.calls.Load())
	}

	release()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if status := probe(); status == http.StatusOK {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("readiness did not recover after session store responded")
}

type recoveringCatalog struct {
	core.Discovery
	calls atomic.Int32
}

func (d *recoveringCatalog) Discover(_ context.Context, _ core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	if d.calls.Add(1) == 1 {
		return nil, errors.New("catalog temporarily unavailable")
	}
	return nil, nil
}

func TestCatalogStartupRecoversAfterFirstReadFails(t *testing.T) {
	discovery := &recoveringCatalog{}
	orchestrator, err := orchestration.CreateOrchestrator(orchestration.DefaultConfig(), orchestration.OrchestratorDependencies{
		Discovery: discovery,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer orchestrator.Stop()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := startCatalog(ctx, orchestrator, 10*time.Millisecond, &core.NoOpLogger{}); err != nil {
		t.Fatal(err)
	}
	if got := discovery.calls.Load(); got < 2 {
		t.Fatalf("catalog started after %d calls, wanted a retry", got)
	}
}
