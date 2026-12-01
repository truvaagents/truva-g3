package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestGitHubCooldownSharedAcrossClients(t *testing.T) {
	cache := miniredis.RunT(t)
	db := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	t.Cleanup(func() { _ = db.Close() })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1757")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(server.Close)
	lim := defaultLimits()
	lim.ReadAttempts = 1
	quota := &githubQuotaStore{client: db, prefix: "fixture"}
	client := func(scope string) *githubClient {
		c := newGitHubClient(toolConfig{Limits: lim}, nil)
		c.baseURL, c.quota, c.quotaScope = server.URL, quota, scope
		t.Cleanup(c.Close)
		return c
	}
	a, b, unaffected := client("shared"), client("shared"), client("other")
	for _, c := range []*githubClient{a, b} {
		_, err := c.Do(t.Context(), http.MethodGet, "/repos/example/repo", nil, nil, nil)
		if p := classifyOperationError(err, false); p.Status != 429 || p.Problem.Code != "GITHUB_RATE_LIMITED" || p.Problem.Details["retry_after"] != "1757" {
			t.Fatalf("wrong throttle outcome: %+v", p)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("shared client dispatched %d calls", calls.Load())
	}
	if _, err := unaffected.Do(t.Context(), http.MethodGet, "/repos/example/repo", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	cache.FastForward(1757 * time.Second)
	if _, err := b.Do(t.Context(), http.MethodGet, "/repos/example/repo", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("wanted 3 upstream calls, got %d", calls.Load())
	}
}
