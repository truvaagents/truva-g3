package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckpointReadsUseDiscoveryAndRecordedOwner(t *testing.T) {
	var hits, unrelatedHits atomic.Int32
	supported := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == hitlCheckpointCollection+"/cp-resolved" {
			_, _ = w.Write([]byte(`{"checkpoint_id":"cp-resolved","status":"approved"}`))
			return
		}
		_, _ = w.Write([]byte(`{"checkpoints":[{"checkpoint_id":"cp-pending","status":"pending"}]}`))
	}))
	defer supported.Close()
	unrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unrelatedHits.Add(1)
		http.NotFound(w, r)
	}))
	defer unrelated.Close()

	service := func(name, serverURL string, capabilities ...Capability) ServiceInfo {
		t.Helper()
		u, err := url.Parse(serverURL)
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil {
			t.Fatal(err)
		}
		return ServiceInfo{Name: name, Type: "agent", Address: u.Hostname(), Port: port, Capabilities: capabilities}
	}
	previous := servicesCache.Load()
	t.Cleanup(func() { servicesCache.Store(previous) })
	previousMock := useMock
	t.Cleanup(func() { useMock = previousMock })
	useMock = false
	servicesCache.Store(&servicesCacheEntry{
		services: []ServiceInfo{
			service("no-hitl", unrelated.URL),
			service("hitl", supported.URL, Capability{Endpoint: hitlCheckpointCollection, Internal: true},
				Capability{Endpoint: hitlCheckpointDetail, Internal: true}),
			service("legacy-hitl", supported.URL),
		},
		expires: time.Now().Add(time.Minute),
	})

	checkpoints, err := getAgentHITLCheckpointSummaries(t.Context())
	if err != nil || len(checkpoints) != 1 || checkpoints[0].CheckpointID != "cp-pending" {
		t.Fatalf("pending checkpoints = %v, err = %v", checkpoints, err)
	}
	requestCheckpoints, err := getAgentHITLCheckpointsByRequestID(t.Context(), "review")
	if err != nil || len(requestCheckpoints) != 1 {
		t.Fatalf("request checkpoints = %v, err = %v", requestCheckpoints, err)
	}
	if cp, err := getAgentHITLCheckpoint(t.Context(), "cp-resolved"); err != nil || cp.Status != "approved" {
		t.Fatalf("resolved checkpoint = %v, err = %v", cp, err)
	}
	loadExecutionHITLSection(t.Context(), &StoredExecution{AgentName: "no-hitl", RequestID: "review"})
	_, current, warnings := loadExecutionHITLSection(t.Context(), &StoredExecution{
		AgentName: "legacy-hitl", RequestID: "review",
		Metadata: map[string]string{"resume_checkpoint_id": "cp-resolved"},
	})
	if len(warnings) != 0 || checkpointByID(current, "cp-resolved") == nil {
		t.Fatalf("legacy execution checkpoints = %v, warnings = %v", current, warnings)
	}
	if got := unrelatedHits.Load(); got != 0 {
		t.Errorf("unrelated agent received %d checkpoint requests", got)
	}
	if got := hits.Load(); got != 5 {
		t.Errorf("HITL endpoint received %d requests, want 5", got)
	}
}
