package orchestration_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

// The application binds its verified grant to the turn using a private key.
// The grant allows repeated reads of the same quote.
type quoteGrantKey struct{}
type quoteGrant func(ctx context.Context, callID string) (string, error)

type quoteProvider struct{}

func (quoteProvider) Authorize(ctx context.Context, call orchestration.CredentialRequest) (http.Header, error) {
	issue, ok := ctx.Value(quoteGrantKey{}).(quoteGrant)
	if !ok || issue == nil {
		return nil, orchestration.ErrExecutionAuthorityLost
	}
	if call.CallID == "" || call.Operation != "quotes.read" ||
		call.Method != http.MethodPost || call.URL != "http://quotes.invalid:8080/read" ||
		call.BodySHA256 != sha256.Sum256([]byte(`{"symbol":"ABC"}`)) {
		return nil, orchestration.ErrActionDenied
	}
	token, err := issue(ctx, call.CallID)
	if err != nil || token == "" {
		return nil, orchestration.ErrCredentialUnavailable
	}
	return http.Header{"Authorization": {"Bearer " + token}}, nil
}

func ExampleCredentialProvider() {
	config := orchestration.CredentialConfig{
		Provider:        quoteProvider{},
		AllowedHeaders:  []string{"Authorization"},
		RequiredHeaders: []string{"Authorization"},
	}
	executor, err := orchestration.NewWorkflowExecutorWithCredentials(core.NewMockDiscovery(), &core.NoOpLogger{}, config)
	if err != nil {
		fmt.Println(err)
		return
	}

	// A real issuer rechecks the grant and returns a current credential for this call.
	grant := quoteGrant(func(ctx context.Context, callID string) (string, error) {
		return "sample-" + callID, ctx.Err()
	})
	ctx := context.WithValue(context.Background(), quoteGrantKey{}, grant)

	// Exercise the provider in isolation. Executors normally fill in these fields.
	headers, err := config.Provider.Authorize(ctx, orchestration.CredentialRequest{
		CallID: "example/1", Attempt: 1, Operation: "quotes.read",
		Method: http.MethodPost, URL: "http://quotes.invalid:8080/read",
		BodySHA256: sha256.Sum256([]byte(`{"symbol":"ABC"}`)),
	})
	fmt.Println("read credential available", err == nil && headers.Get("Authorization") != "")

	// Call the executor with an unauthorized action. No HTTP request leaves the process.
	service := &core.ServiceInfo{Name: "quotes", Address: "quotes.invalid", Port: 8080}
	_, err = executor.CallService(ctx, service, "trade", map[string]any{"symbol": "ABC"})
	fmt.Println("trade denied", errors.Is(err, orchestration.ErrActionDenied))

	// Output:
	// read credential available true
	// trade denied true
}
