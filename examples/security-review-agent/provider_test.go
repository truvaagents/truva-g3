package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

// Exercise both HTTP adapters with fixture keys so a healthy primary and a
// retryable primary failure verify the actual routing and credential boundaries.
func TestReviewProviderOrderAndFallback(t *testing.T) {
	const assessment = `{"findings":[],"limitations":[]}`
	for _, primaryFails := range []bool{false, true} {
		calls := make(chan string, 8)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload struct {
				Model          string `json:"model"`
				ResponseFormat struct {
					Type string `json:"type"`
				} `json:"response_format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload.ResponseFormat.Type != "json_object" {
				t.Errorf("wanted json_object on %s, got %q", r.URL.Path, payload.ResponseFormat.Type)
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/router/chat/completions":
				calls <- "openrouter"
				if r.Header.Get("Authorization") != "Bearer router-fixture" || payload.Model != "deepseek/deepseek-v4.1-flash" {
					t.Error("OpenRouter received the wrong credential or model")
				}
			case "/native/chat/completions":
				calls <- "openai"
				if r.Header.Get("Authorization") != "Bearer native-fixture" || payload.Model != "gpt-6.1-sol" {
					t.Error("OpenAI received the wrong credential or model")
				}
				if primaryFails {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"code":503,"message":"provider unavailable"}}`)
					return
				}
			default:
				t.Errorf("unexpected provider path %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"findings\":[],\"limitations\":[]}"},"finish_reason":"stop"}]}`)
		}))
		t.Cleanup(server.Close)
		t.Setenv("TRUVAG3_SECURITY_REVIEW_PROVIDER_CHAIN", "openai,openai.openrouter")
		t.Setenv("OPENROUTER_API_KEY", "router-fixture")
		t.Setenv("OPENAI_API_KEY", "native-fixture")
		t.Setenv("OPENROUTER_BASE_URL", server.URL+"/router")
		t.Setenv("OPENAI_BASE_URL", server.URL+"/native")
		t.Setenv("TRUVAG3_OPENROUTER_MODEL_DEFAULT", "deepseek/deepseek-v4.1-flash")
		t.Setenv("TRUVAG3_OPENAI_MODEL_DEFAULT", "gpt-6.1-sol")
		t.Setenv("TRUVAG3_AI_RETRY_ATTEMPTS", "0")
		client, err := newReviewAIClient(&core.NoOpLogger{})
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.GenerateResponse(t.Context(), "Return a JSON assessment", &core.AIOptions{Model: "default", ResponseFormat: "json"})
		want := []string{"openai"}
		if primaryFails {
			want = append(want, "openrouter")
		}
		var got []string
		for range len(calls) {
			got = append(got, <-calls)
		}
		if err != nil || result == nil || result.Content != assessment || !slices.Equal(got, want) {
			t.Fatalf("primary failure=%v: calls=%v, want=%v, error=%v", primaryFails, got, want, err)
		}
	}
}
