package orchestration

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

type batchGrantKey struct{}

// The host approves only the second request of this particular batch. Release
// slot one after the second send so arrival order cannot determine eligibility.
type batchGrant struct {
	expected CredentialRequest
	sent     chan struct{}
	attempts chan CredentialRequest
}

type batchProvider struct{}

func (batchProvider) Authorize(ctx context.Context, req CredentialRequest) (http.Header, error) {
	grant, ok := ctx.Value(batchGrantKey{}).(*batchGrant)
	if !ok {
		return nil, ErrExecutionAuthorityLost
	}
	_, slot, _ := strings.Cut(req.CallID, "/")
	if slot == "1" {
		select {
		case <-grant.sent:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case grant.attempts <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	req.CallID = ""
	if slot != "2" || req != grant.expected {
		return nil, ErrActionDenied
	}
	return http.Header{"Authorization": {"Bearer approved"}}, nil
}

func TestCredentialBatchBindsByOriginalPosition(t *testing.T) {
	for _, id := range []string{"", "duplicate"} {
		t.Run("caller-ID-"+id, func(t *testing.T) {
			discovery := NewMockDiscovery()
			svc := &core.ServiceInfo{
				Name: "catalog", Address: "catalog.invalid", Port: 8080,
				Capabilities: []core.Capability{{Name: "read"}},
			}
			if err := discovery.Register(t.Context(), svc); err != nil {
				t.Fatal(err)
			}
			executor, err := NewWorkflowExecutorWithCredentials(discovery, nil, CredentialConfig{
				Provider: batchProvider{}, AllowedHeaders: []string{"Authorization"}, RequiredHeaders: []string{"Authorization"},
			})
			if err != nil {
				t.Fatal(err)
			}
			grant := &batchGrant{
				sent: make(chan struct{}), attempts: make(chan CredentialRequest, 2),
				expected: CredentialRequest{Method: http.MethodPost, URL: "http://catalog.invalid:8080/read", Operation: "catalog.read",
					Attempt: 1, BodySHA256: sha256.Sum256([]byte(`{"q":"test"}`))},
			}
			var sends atomic.Int32
			executor.credentials.transport = cancellationTestTransport(func(r *http.Request) (*http.Response, error) {
				if sends.Add(1) == 1 {
					close(grant.sent)
				}
				if r.Header.Get("Authorization") != "Bearer approved" {
					t.Error("dispatch without batch approval")
				}
				return successfulCancellationResponse(), nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			args := map[string]any{"q": "test"}
			got := executor.BatchCall(context.WithValue(ctx, batchGrantKey{}, grant), []ServiceCall{
				{ID: id, Type: CallTypeAgent, Target: "catalog", Action: "read", Inputs: args},
				{ID: id, Type: CallTypeCapability, Target: "read", Action: "read", Inputs: args},
			})
			if len(got) != 2 || got[0].Success || !errors.Is(got[0].Cause, ErrActionDenied) || !got[1].Success ||
				got[0].CallID != id || got[1].CallID != id || sends.Load() != 1 || len(grant.attempts) != 2 {
				t.Fatal("expected one approved send for the second slot only")
			}
			second, first := <-grant.attempts, <-grant.attempts
			prefix, _, _ := strings.Cut(second.CallID, "/")
			if prefix == "" || prefix == id || first.CallID != prefix+"/1" || second.CallID != prefix+"/2" {
				t.Fatal("batch IDs did not preserve original slot order")
			}
			first.CallID, second.CallID = "", ""
			if first != grant.expected || second != grant.expected {
				t.Fatal("batch request details differed from the approved action")
			}
		})
	}
}
