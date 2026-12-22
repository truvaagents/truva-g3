package backendconformance

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/truvaagents/truva-g3/orchestration"
)

// CredentialFixture models a host that has authorized one specific POST and
// permits a second attempt with identical inputs. Bound must carry the host's
// verified execution binding. Valid checks a successful credential locally.
type CredentialFixture struct {
	Provider orchestration.CredentialProvider
	Bound    context.Context
	Request  orchestration.CredentialRequest
	Valid    func(orchestration.CredentialRequest, http.Header) bool
}

// RunCredentialProviderConformance checks authorization, isolation and
// cancellation without assuming a token format or contacting a receiver.
// The factory supplies fresh authority for each case. Use synthetic credentials.
func RunCredentialProviderConformance(t *testing.T, factory func(*testing.T) CredentialFixture) {
	t.Helper()
	t.Run("authorized attempts", func(t *testing.T) {
		f := factory(t)
		for attempt := 1; attempt <= 2; attempt++ {
			request := f.Request
			request.Attempt = attempt
			headers, err := f.Provider.Authorize(f.Bound, request)
			if err != nil || len(headers) == 0 || !f.Valid(request, headers) {
				t.Fatalf("no valid credential for attempt %d", attempt)
			}
		}
	})

	t.Run("identical concurrent calls with different decisions", func(t *testing.T) {
		f := factory(t)
		denied := f.Request
		denied.CallID += "-other"
		refused := make(chan bool, 1)
		go func() {
			h, err := f.Provider.Authorize(f.Bound, denied)
			refused <- len(h) == 0 && errors.Is(err, orchestration.ErrActionDenied)
		}()
		h, err := f.Provider.Authorize(f.Bound, f.Request)
		if !<-refused || err != nil || !f.Valid(f.Request, h) {
			t.Fatal("expected authorization for the bound call only")
		}
	})
	for _, tc := range []struct {
		name   string
		change func(*orchestration.CredentialRequest)
	}{
		{"missing binding", nil},
		{"other operation", func(r *orchestration.CredentialRequest) { r.Operation += ".other" }},
		{"other destination", func(r *orchestration.CredentialRequest) { r.URL = "https://other.invalid/" }},
		{"other method", func(r *orchestration.CredentialRequest) { r.Method = http.MethodDelete }},
		{"other body", func(r *orchestration.CredentialRequest) { r.BodySHA256[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := factory(t)
			ctx := f.Bound
			if tc.change == nil {
				ctx = t.Context()
			} else {
				tc.change(&f.Request)
			}
			headers, err := f.Provider.Authorize(ctx, f.Request)
			refused := errors.Is(err, orchestration.ErrActionDenied) || errors.Is(err, orchestration.ErrExecutionAuthorityLost)
			if len(headers) != 0 || !refused {
				t.Fatal("expected a typed refusal without credentials")
			}
		})
	}

	t.Run("cancelled", func(t *testing.T) {
		f := factory(t)
		ctx, cancel := context.WithCancel(f.Bound)
		cancel()
		if headers, err := f.Provider.Authorize(ctx, f.Request); err == nil || len(headers) != 0 {
			t.Fatal("cancelled acquisition must fail without credentials")
		}
	})
}
