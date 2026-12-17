package providers_test

import (
	"net/http"
	"testing"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/ai/providers/openai"
	"github.com/truvaagents/truva-g3/core"
)

func TestChainStreamPolicyFingerprint(t *testing.T) {
	for _, tc := range []struct{ alias, model string }{
		{"openai", "gpt-6.3-astra"},
		{"openai.openrouter", "deepseek/deepseek-v4.1-flash-1214"},
	} {
		t.Run(tc.alias, func(t *testing.T) {
			client := openai.NewClient("fixture", "", tc.alias, &core.NoOpLogger{})
			calls := 0
			client.HTTPClient = &http.Client{Transport: observationRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return observationResponse(r, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}

data: [DONE]

`), nil
			})}
			chain, err := ai.NewChain(ai.ClientEntry(tc.alias, ai.NewInstrumentedClient(client, nil)))
			if err != nil {
				t.Fatal(err)
			}
			request := core.NewAIRequest("hello", "synthesis")
			request.Generation.Model = tc.model
			buffered, stable := chain.RequestFingerprint(t.Context(), request)
			if !stable || buffered == "" {
				t.Fatal("expected stable buffered fingerprint")
			}
			base, stable := chain.StreamRequestFingerprint(t.Context(), request)
			if !stable || base == "" || base == buffered {
				t.Fatalf("stream fingerprint = %q, stable=%t, buffered=%q", base, stable, buffered)
			}
			request.Patches = []core.AIProviderPatch{{
				Name: "stream-only", Version: "1",
				Selector:   core.AIProviderSelector{ProviderAlias: tc.alias, Operation: "stream"},
				SetHeaders: map[string]string{"X-Stream-Policy": "fixture"},
			}}
			want, stable := chain.StreamRequestFingerprint(t.Context(), request)
			if !stable || want == "" || want == base {
				t.Fatalf("stream-only rule did not change identity: %q, stable=%t", want, stable)
			}
			if got, ok := chain.RequestFingerprint(t.Context(), request); !ok || got != buffered || calls != 0 {
				t.Fatalf("buffered fingerprint = %q, stable=%t, preflight calls=%d", got, ok, calls)
			}
			result, err := chain.Stream(t.Context(), request, func(core.StreamChunk) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 || result.Response.Content != "ok" {
				t.Fatalf("calls=%d response=%v", calls, result.Response)
			}
			if report := result.RequestReport; report == nil || !report.Stable || report.Fingerprint != want {
				t.Fatalf("stream report = %+v", report)
			}
		})
	}
}
