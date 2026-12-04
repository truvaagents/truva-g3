package main

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

func TestProbeConfigOverridesAndValidation(t *testing.T) {
	for _, raw := range []string{"", "0", "-1s", "garbage", "999999999999h"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("TRUVAG3_READINESS_TIMEOUT", raw)
			if _, err := loadProbeConfig(); err == nil {
				t.Fatal("accepted invalid duration")
			}
		})
	}
	t.Setenv("TRUVAG3_READINESS_TIMEOUT", "25ms")
	config, err := loadProbeConfig()
	if err != nil {
		t.Fatal(err)
	}
	if defaultProbeConfig().Timeout != 2*time.Second || config.Timeout != 25*time.Millisecond {
		t.Fatal("incorrect default or override")
	}
	// Verify the configured budget controls the response even when a check stalls.
	release := make(chan struct{})
	defer close(release)
	agent := &TravelChatAgent{BaseAgent: core.NewBaseAgent("probe-test"), orchestrator: &orchestration.AIOrchestrator{}}
	agent.Discovery = core.NewMockDiscovery()
	handler := readinessHandler(agent, config.Timeout, func(context.Context) error { <-release; return nil })
	start := time.Now()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/ready", nil))
	if w.Code != 503 || time.Since(start) > time.Second {
		t.Fatal("configured deadline not enforced")
	}
}
