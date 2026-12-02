package providers_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/ai"
	_ "github.com/truvaagents/truva-g3/ai/providers/gemini"
	"github.com/truvaagents/truva-g3/core"
)

type geminiTransitionRoundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip geminiTransitionRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func geminiTransitionHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: geminiTransitionRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/v1beta/models/gemini-3.7-flash:generateContent" {
			t.Fatalf("Gemini request path = %q", request.URL.Path)
		}
		if request.Header.Get("x-goog-api-key") != "transition-key" {
			t.Fatalf("Gemini authentication header was not applied")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5},"modelVersion":"gemini-3.7-flash"}`,
			)),
			Request: request,
		}, nil
	})}
}

func TestRegisteredGeminiUsesRequestAwareClientAndChainContracts(t *testing.T) {
	legacy, err := ai.NewClient(
		ai.WithProvider("gemini"),
		ai.WithAPIKey("transition-key"),
		ai.WithModel("gemini-3.7-flash"),
	)
	if err != nil {
		t.Fatalf("construct legacy Gemini client: %v", err)
	}
	if _, ok := legacy.(core.AIRequestClient); !ok {
		t.Fatalf("legacy constructor returned %T without the additive request contract", legacy)
	}

	requestClient, err := ai.NewRequestClient(
		ai.WithProvider("gemini"),
		ai.WithAPIKey("transition-key"),
		ai.WithBaseURL("https://gemini.example/v1beta"),
		ai.WithModel("gemini-3.7-flash"),
		ai.WithMaxRetries(0),
		ai.WithHTTPClient(geminiTransitionHTTPClient(t)),
	)
	if err != nil {
		t.Fatalf("construct request-aware Gemini client: %v", err)
	}
	request := core.NewAIRequest("hello", "transition-proof")
	request.Generation.Model = "gemini-3.7-flash"
	fingerprinter, ok := requestClient.(core.AIRequestFingerprinter)
	if !ok {
		t.Fatalf("request constructor returned %T without fingerprinting", requestClient)
	}
	preflight, stable := fingerprinter.RequestFingerprint(t.Context(), request)
	if !stable || preflight == "" {
		t.Fatalf("Gemini preflight fingerprint = %q, stable=%t", preflight, stable)
	}
	result, err := requestClient.Generate(t.Context(), request)
	if err != nil {
		t.Fatalf("request-aware Gemini generate: %v", err)
	}
	if result == nil || result.Response == nil || result.Response.Content != "ok" ||
		result.RequestReport == nil || result.RequestReport.Fingerprint != preflight {
		t.Fatalf("request-aware Gemini result = %#v", result)
	}

	chain, err := ai.NewChain(ai.ProviderEntry(
		"gemini-primary",
		"gemini",
		ai.WithAPIKey("transition-key"),
		ai.WithBaseURL("https://gemini.example/v1beta"),
		ai.WithModel("gemini-3.7-flash"),
		ai.WithMaxRetries(0),
		ai.WithHTTPClient(geminiTransitionHTTPClient(t)),
	))
	if err != nil {
		t.Fatalf("construct Gemini request-aware chain entry: %v", err)
	}
	chainFingerprint, stable := chain.RequestFingerprint(t.Context(), request)
	if !stable || chainFingerprint == "" {
		t.Fatalf("Gemini chain fingerprint = %q, stable=%t", chainFingerprint, stable)
	}
	result, err = chain.Generate(t.Context(), request)
	if err != nil {
		t.Fatalf("Gemini chain generate: %v", err)
	}
	if result == nil || result.Response == nil || result.Response.Content != "ok" ||
		result.RequestReport == nil || result.RequestReport.Fingerprint != chainFingerprint {
		t.Fatalf("Gemini chain result = %#v", result)
	}
}

func TestGeminiPromptBlockDoesNotFailOver(t *testing.T) {
	const block = `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":17,"totalTokenCount":17}}`
	for _, tc := range []struct {
		name    string
		payload string
		stream  bool
		wantErr error
	}{
		{"buffered", block, false, nil},
		{"streamed", "data: " + block + "\n\n", true, nil},
		{"interrupted after block", "data: " + block + "\n\ndata: {\n\n", true, core.ErrStreamPartiallyCompleted},
		{"interrupted after candidate safety finish", "data: " +
			`{"candidates":[{"index":0,"finishReason":"SAFETY"}],"usageMetadata":{"totalTokenCount":17}}` +
			"\n\ndata: {\n\n", true, core.ErrStreamPartiallyCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := &http.Client{Transport: geminiTransitionRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.payload)), Request: r}, nil
			})}
			fallback := &http.Client{Transport: geminiTransitionRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("fallback received a prompt already blocked by Gemini")
				return nil, nil
			})}
			chain, err := ai.NewChain(
				ai.ProviderEntry("primary", "gemini", ai.WithAPIKey("fixture"), ai.WithMaxRetries(0), ai.WithHTTPClient(primary)),
				ai.ProviderEntry("fallback", "gemini", ai.WithAPIKey("fixture"), ai.WithMaxRetries(0), ai.WithHTTPClient(fallback)),
			)
			if err != nil {
				t.Fatal(err)
			}
			request := core.NewAIRequest("fixture", "")
			var result *core.AIResult
			if tc.stream {
				result, err = chain.Stream(t.Context(), request, func(chunk core.StreamChunk) error {
					if tc.wantErr != nil {
						t.Fatal("interrupted stream emitted a successful terminal callback")
					}
					if chunk.FinishReason != "SAFETY" || chunk.Usage == nil || chunk.Usage.TotalTokens != 17 {
						t.Errorf("terminal chunk: %+v", chunk)
					}
					return nil
				})
			} else {
				result, err = chain.Generate(t.Context(), request)
			}
			if !errors.Is(err, tc.wantErr) || result == nil || result.Response == nil ||
				result.Response.Content != "" || result.Response.FinishReason != "SAFETY" || result.Response.Usage.TotalTokens != 17 {
				t.Fatalf("result=%+v error=%v", result, err)
			}
		})
	}
}
