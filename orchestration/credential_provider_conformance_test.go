package orchestration_test

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/orchestration/backendconformance"
)

type bindingKey struct{}

// Only the test host creates these bindings. A grant can authorize an exact
// call or any fresh call matching the bound request within this execution.
type grant struct {
	owner   string
	allowed orchestration.CredentialRequest
	minute  int
	revoked bool
}

func (g *grant) bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, bindingKey{}, g)
}

func authorizeCall(ctx context.Context, r orchestration.CredentialRequest) (*grant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g, _ := ctx.Value(bindingKey{}).(*grant)
	if g == nil || g.revoked {
		return nil, orchestration.ErrExecutionAuthorityLost
	}
	expected := g.allowed
	if expected.CallID == "" {
		expected.CallID = r.CallID
	}
	expected.Attempt = r.Attempt
	if r != expected || r.CallID == "" || r.Attempt < 1 {
		return nil, orchestration.ErrActionDenied
	}
	return g, nil
}

// A simulated broker rotates five-minute access tokens under the same grant.
type broker struct{ unavailable bool }

func (b broker) Authorize(ctx context.Context, r orchestration.CredentialRequest) (http.Header, error) {
	g, err := authorizeCall(ctx, r)
	if err != nil {
		return nil, err
	}
	if b.unavailable {
		return nil, orchestration.ErrCredentialUnavailable
	}
	return http.Header{"Authorization": {fmt.Sprintf("Bearer %s-%d", g.owner, g.minute/5)}}, nil
}

// A local signer uses the final request digest without access to the request body.
type signer [32]byte

func (s signer) Authorize(ctx context.Context, r orchestration.CredentialRequest) (http.Header, error) {
	g, err := authorizeCall(ctx, r)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, s[:])
	fmt.Fprintf(mac, "%q %d %q %d %q %q %q %x", g.owner, g.minute, r.CallID, r.Attempt, r.Operation, r.Method, r.URL, r.BodySHA256)
	return http.Header{"X-Proof": {fmt.Sprintf("%x", mac.Sum(nil))}}, nil
}

func syntheticProviders() map[string]orchestration.CredentialProvider {
	var key signer
	rand.Read(key[:])
	return map[string]orchestration.CredentialProvider{"Authorization": broker{}, "X-Proof": key}
}

func testRead(url string) orchestration.CredentialRequest {
	return orchestration.CredentialRequest{
		Method: http.MethodPost, URL: url, Operation: "catalog.read",
		BodySHA256: sha256.Sum256([]byte(`{"q":"test"}`)),
	}
}

func TestCredentialProviderConformance(t *testing.T) {
	for name, provider := range syntheticProviders() {
		t.Run(name, func(t *testing.T) {
			backendconformance.RunCredentialProviderConformance(t, func(t *testing.T) backendconformance.CredentialFixture {
				r := testRead("https://catalog.invalid/read")
				r.CallID, r.Attempt = "turn/1", 1
				g := grant{owner: "alice", allowed: r}
				return backendconformance.CredentialFixture{
					Provider: provider, Bound: g.bind(t.Context()), Request: r,
					Valid: func(_ orchestration.CredentialRequest, h http.Header) bool {
						return len(h) == 1 && len(h.Values(name)) == 1 && h.Get(name) != ""
					},
				}
			})
		})
	}
}

func TestRenewableCredentialBinding(t *testing.T) {
	for name, provider := range syntheticProviders() {
		t.Run(name, func(t *testing.T) {
			g := grant{owner: "alice", allowed: testRead("https://catalog.invalid/read")}
			ctx := g.bind(t.Context())
			req := g.allowed
			req.CallID, req.Attempt = "turn/1", 1
			current := func(ctx context.Context) string {
				t.Helper()
				h, err := provider.Authorize(ctx, req)
				if err != nil || h.Get(name) == "" {
					t.Fatal("expected a current credential")
				}
				return h.Get(name)
			}

			g.minute = 2
			before := current(ctx)
			g.minute = 8
			req.Attempt = 2
			if before == current(ctx) {
				t.Fatal("credential did not change across the five-minute expiry")
			}
			other := g
			other.owner = "bob"
			if current(ctx) == current(other.bind(t.Context())) {
				t.Fatal("owners shared credentials")
			}
			g.revoked = true
			if h, err := provider.Authorize(ctx, req); len(h) != 0 || !errors.Is(err, orchestration.ErrExecutionAuthorityLost) {
				t.Fatal("revoked owner acquired credentials")
			}
		})
	}
}
