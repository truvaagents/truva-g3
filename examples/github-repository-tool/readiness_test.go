package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
)

func TestReadinessChecksOnlyRequiredBackends(t *testing.T) {
	tool := newRepositoryTool(toolConfig{}, nil, nil, nil)
	tool.readiness.timeout = time.Second
	handler := tool.metadataMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	status := func(path string) int {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code
	}
	if got := status("/ready"); got != http.StatusServiceUnavailable {
		t.Fatalf("uninitialized readiness = %d", got)
	}
	quotaCalls, journalCalls := 0, 0
	var quotaErr, journalErr error
	tool.readiness.quota = func(context.Context) error { quotaCalls++; return quotaErr }
	if got := status("/ready"); got != http.StatusOK {
		t.Fatalf("read-only readiness = %d", got)
	}
	tool.readiness.journal = func(context.Context) error { journalCalls++; return journalErr }
	if got := status("/ready"); got != http.StatusOK {
		t.Fatalf("write-enabled readiness = %d", got)
	}
	journalErr = errors.New("journal unavailable")
	if got := status("/ready"); got != http.StatusServiceUnavailable {
		t.Fatalf("failed journal readiness = %d", got)
	}
	quotaErr = errors.New("quota unavailable")
	if got := status("/ready"); got != http.StatusServiceUnavailable {
		t.Fatalf("failed quota readiness = %d", got)
	}
	if got := status("/health"); got != http.StatusNoContent || quotaCalls != 4 || journalCalls != 2 {
		t.Fatalf("unexpected dependency calls or liveness routing: %d, quota=%d, journal=%d", got, quotaCalls, journalCalls)
	}
}

func TestReadinessBoundsStalledRedis(t *testing.T) {
	backend := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: backend.Addr(), ReadTimeout: 5 * time.Second})
	defer client.Close()
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	backend.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		if strings.EqualFold(command, "pttl") {
			<-release
		}
		return false
	})
	store := githubQuotaStore{client: client, prefix: "readiness-test"}
	calls := make(chan struct{}, 2)
	probe := readinessProbe{
		timeout: 30 * time.Millisecond,
		quota: func(ctx context.Context) error {
			calls <- struct{}{}
			_, err := store.remaining(ctx, "test")
			return err
		},
	}
	for range 2 {
		response := make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			probe.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
			response <- w.Code
		}()
		select {
		case status := <-response:
			if status != http.StatusServiceUnavailable {
				t.Fatalf("stalled readiness = %d", status)
			}
		case <-time.After(time.Second):
			t.Fatal("readiness waited for a stalled command")
		}
	}
	if got := len(calls); got != 1 {
		t.Fatalf("got %d concurrent probes for stalled Redis", got)
	}
}
