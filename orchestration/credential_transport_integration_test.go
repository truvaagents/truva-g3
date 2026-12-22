//go:build integration

package orchestration_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type wireProvider struct {
	orchestration.CredentialProvider
	calls atomic.Int32
}

func (p *wireProvider) Authorize(ctx context.Context, r orchestration.CredentialRequest) (http.Header, error) {
	p.calls.Add(1)
	return p.CredentialProvider.Authorize(ctx, r)
}

// Use the public constructors and actual traced HTTP clients. No replacement
// round tripper sits between the executor and the server.
func wireCall(t *testing.T, kind string, server *httptest.Server, name string, provider orchestration.CredentialProvider) func(context.Context) error {
	t.Helper()
	addr := server.Listener.Addr().(*net.TCPAddr)
	service := &core.ServiceInfo{ID: "catalog", Name: "catalog", Type: core.ComponentTypeTool, Address: addr.IP.String(), Port: addr.Port}
	config := orchestration.CredentialConfig{Provider: provider, AllowedHeaders: []string{name}, RequiredHeaders: []string{name}}
	input := map[string]any{"q": "test"}
	if kind == "workflow" {
		executor, err := orchestration.NewWorkflowExecutorWithCredentials(nil, nil, config)
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			_, err := executor.CallService(ctx, service, "read", input)
			return err
		}
	}

	catalog := orchestration.NewAgentCatalogWithFixtures(map[string]*orchestration.AgentInfo{
		service.ID: {Registration: service, Capabilities: []orchestration.EnhancedCapability{{Name: "read", Endpoint: "/read"}}},
	})
	executor, err := orchestration.NewSmartExecutorWithCredentials(catalog, config)
	if err != nil {
		t.Fatal(err)
	}
	executor.SetMaxAttempts(3)
	return func(ctx context.Context) error {
		result, err := executor.Execute(ctx, &orchestration.RoutingPlan{PlanID: "test", Steps: []orchestration.RoutingStep{{
			StepID: "one", AgentName: service.Name, Metadata: map[string]any{"capability": "read", "parameters": input},
		}}})
		want := 1
		if errors.Is(err, orchestration.ErrExecutionAuthorityLost) || errors.Is(err, orchestration.ErrCredentialUnavailable) {
			want = 0
		}
		if result == nil || len(result.Steps) != 1 || result.Steps[0].DispatchCount != want || result.Success != (err == nil) {
			t.Fatalf("wrong SmartExecutor result, expected %d dispatches (error %v)", want, err)
		}
		return err
	}
}

func TestCredentialWireRenewal(t *testing.T) {
	for _, kind := range []string{"smart", "workflow"} {
		for name, provider := range syntheticProviders() {
			t.Run(kind+"/"+name, func(t *testing.T) {
				messages := make(chan string, 3)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					select {
					case messages <- r.Header.Get(name):
					default:
						t.Error("extra send")
					}
					_, _ = io.WriteString(w, `{"success":true}`)
				}))
				defer server.Close()
				call := wireCall(t, kind, server, name, provider)
				g := grant{owner: "alice", allowed: testRead(server.URL + "/read")}
				ctx := g.bind(t.Context())
				for _, minute := range []int{2, 8} {
					g.minute = minute
					if err := call(ctx); err != nil {
						t.Fatalf("minute %d: %v", minute, err)
					}
				}
				g.revoked = true
				if err := call(ctx); !errors.Is(err, orchestration.ErrExecutionAuthorityLost) {
					t.Fatalf("revocation: %v", err)
				}
				unavailable := wireCall(t, kind, server, "Authorization", broker{unavailable: true})
				g.revoked = false
				if err := unavailable(ctx); !errors.Is(err, orchestration.ErrCredentialUnavailable) {
					t.Fatalf("outage: %v", err)
				}
				if len(messages) != 2 {
					t.Fatalf("got %d sends for two approved calls", len(messages))
				}
				before, after := <-messages, <-messages
				if before == "" || after == "" || before == after {
					t.Fatal("expected exactly two sends with different credentials")
				}
				if name == "Authorization" && (before != "Bearer alice-0" || after != "Bearer alice-1") {
					t.Fatal("receiver did not get the current broker credential")
				}
			})
		}
	}
}

func TestCredentialWireNoReplay(t *testing.T) {
	for _, kind := range []string{"smart", "workflow"} {
		for _, key := range []string{"", "Idempotency-Key", "X-Idempotency-Key"} {
			for _, reuse := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/reuse=%t", kind, key, reuse), func(t *testing.T) {
					testDisconnect(t, kind, key, reuse)
				})
			}
		}
	}
}

func testDisconnect(t *testing.T, kind, key string, reuse bool) {
	var received, writes atomic.Int32
	var reused atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != `{"q":"test"}` || r.Method != http.MethodPost || r.Header.Get("Authorization") == "" {
			t.Error("incomplete protected POST")
		}
		if received.Add(1) == 1 && reuse {
			_, _ = io.WriteString(w, `{"success":true}`)
			return
		}
		if key != "" && r.Header.Get(key) != "test-key" {
			t.Error("missing idempotency header")
		}
		// The receiver has read the entire POST. Losing the response here
		// means a second request could duplicate an effect.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()
	p := &wireProvider{CredentialProvider: broker{}}
	call := wireCall(t, kind, server, "Authorization", p)
	g := grant{owner: "alice", allowed: testRead(server.URL + "/read")}
	ctx, cancel := context.WithTimeout(g.bind(t.Context()), 5*time.Second)
	defer cancel()
	if reuse {
		if err := call(ctx); err != nil {
			t.Fatalf("warm connection: %v", err)
		}
	}
	providers, requests := p.calls.Load(), received.Load()
	if key != "" {
		ctx = orchestration.WithPropagatedHeaders(ctx, map[string]string{key: "test-key"})
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn:      func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
		WroteRequest: func(httptrace.WroteRequestInfo) { writes.Add(1) },
	})
	if err := call(ctx); !errors.Is(err, orchestration.ErrDispatchUncertain) {
		t.Fatalf("expected uncertain dispatch, got %v", err)
	}
	if reused.Load() != reuse || p.calls.Load()-providers != 1 || writes.Load() != 1 || received.Load()-requests != 1 {
		t.Fatalf("reuse=%t provider=%d writes=%d server=%d", reused.Load(), p.calls.Load()-providers, writes.Load(), received.Load()-requests)
	}
}

func TestCredentialWireRedirects(t *testing.T) {
	for _, kind := range []string{"smart", "workflow"} {
		for _, status := range []int{301, 302, 303, 307, 308} {
			for _, other := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/other=%t", kind, status, other), func(t *testing.T) {
					var received atomic.Int32
					target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
					defer target.Close()
					location := "/next"
					if other {
						location = strings.Replace(target.URL, "127.0.0.1", "localhost", 1) + location
					}
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						received.Add(1)
						if r.URL.Path == "/read" {
							http.Redirect(w, r, location, status)
						}
					}))
					defer server.Close()
					p := &wireProvider{CredentialProvider: broker{}}
					g := grant{owner: "alice", allowed: testRead(server.URL + "/read")}
					call := wireCall(t, kind, server, "Authorization", p)
					if err := call(g.bind(t.Context())); !errors.Is(err, orchestration.ErrActionDenied) || p.calls.Load() != 1 || received.Load() != 1 {
						t.Fatalf("err=%v provider=%d requests=%d", err, p.calls.Load(), received.Load())
					}
				})
			}
		}
	}
}
