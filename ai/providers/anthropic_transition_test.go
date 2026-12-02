package providers_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/ai"
	_ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
	"github.com/truvaagents/truva-g3/core"
)

type claudeTransitionTransport func(*http.Request) (*http.Response, error)

func (transport claudeTransitionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestClaudeChainInterruptedStream(t *testing.T) {
	const refused = "data: " + `{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":4}}` + "\n\n"
	const text = "data: " + `{"type":"content_block_delta","delta":{"text":"answer"}}` + "\n\n"
	const ended = "data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}` + "\n\n"
	const stop = "data: " + `{"type":"message_stop"}`
	for _, tc := range []struct {
		name, events, finish, answer string
		fallback, terminals          int
		err                          error
	}{
		{"refusal before malformed trailer", refused + "data: {\n\n", "refusal", "", 0, 0, core.ErrStreamPartiallyCompleted},
		{"refusal before EOF", refused, "refusal", "", 0, 0, core.ErrStreamPartiallyCompleted},
		{"answer missing message_stop", text + ended, "end_turn", "answer", 0, 0, core.ErrStreamPartiallyCompleted},
		{"complete without trailing newline", text + ended + stop, "end_turn", "answer", 0, 1, nil},
		{"malformed before outcome", "data: {\n\n", "end_turn", "answer", 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := func(name, payload string, count *int) ai.ChainEntry {
				return ai.ProviderEntry(name, "anthropic", ai.WithAPIKey("fixture"), ai.WithMaxRetries(0),
					ai.WithHTTPClient(&http.Client{Transport: claudeTransitionTransport(func(req *http.Request) (*http.Response, error) {
						(*count)++
						return &http.Response{Request: req, StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload))}, nil
					})}))
			}
			var primary, fallback, terminals int
			chain, err := ai.NewChain(entry("primary", tc.events, &primary), entry("fallback", text+ended+stop, &fallback))
			if err != nil {
				t.Fatal(err)
			}
			var visible strings.Builder
			result, err := chain.Stream(t.Context(), core.NewAIRequest("hello", ""), func(chunk core.StreamChunk) error {
				visible.WriteString(chunk.Content)
				if !chunk.Delta {
					terminals++
				}
				return nil
			})
			if !errors.Is(err, tc.err) || primary != 1 || fallback != tc.fallback || terminals != tc.terminals ||
				visible.String() != tc.answer || result == nil || result.Response == nil ||
				result.Response.Content != tc.answer || result.Response.FinishReason != tc.finish || result.Response.Usage.CompletionTokens != 4 {
				t.Fatalf("result=%+v err=%v attempts=%d/%d terminals=%d visible=%q", result, err, primary, fallback, terminals, visible.String())
			}
		})
	}
}

func TestClaudeChainSkipsIncompatibleEffortAndKeepsCompletedResult(t *testing.T) {
	for _, finish := range []string{"refusal", "max_tokens", "model_context_window_exceeded"} {
		t.Run(finish, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				rejected, attempted, fallback := 0, 0, 0
				entry := func(name, effort string, calls *int) ai.ChainEntry {
					return ai.ProviderEntry(name, "anthropic",
						ai.WithAPIKey("fixture-key"), ai.WithModel("claude-opus-5-5"), ai.WithMaxRetries(0),
						ai.WithReasoningEffort(effort),
						ai.WithHTTPClient(&http.Client{Transport: claudeTransitionTransport(func(req *http.Request) (*http.Response, error) {
							(*calls)++
							body := fmt.Sprintf(`{"model":"claude-opus-5-5","content":[{"type":"thinking"}],"stop_reason":%q,"usage":{"input_tokens":2,"output_tokens":1}}`, finish)
							if stream {
								body = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":2}}}\n\n" +
									fmt.Sprintf("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":1}}\n\n", finish) +
									"data: {\"type\":\"message_stop\"}\n\n"
							}
							return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
						})}),
					)
				}
				chain, err := ai.NewChain(entry("incompatible", "none", &rejected),
					entry("completed", "low", &attempted), entry("unused", "low", &fallback))
				if err != nil {
					t.Fatal(err)
				}
				request := core.NewAIRequest("hello", "fixture")
				if _, stable := chain.RequestFingerprint(t.Context(), request); stable {
					t.Fatal("chain with unpreparable entry was marked stable")
				}
				var result *core.AIResult
				if stream {
					result, err = chain.Stream(t.Context(), request, func(core.StreamChunk) error { return nil })
				} else {
					result, err = chain.Generate(t.Context(), request)
				}
				if err != nil || result.Response.FinishReason != finish || result.Response.Usage.TotalTokens != 3 || rejected != 0 || attempted != 1 || fallback != 0 {
					t.Fatalf("stream=%t result=%#v err=%v attempts=%d/%d/%d", stream, result, err, rejected, attempted, fallback)
				}
			}
		})
	}
}

func TestClaudeChainKeepsHaiku45WithInheritedEffort(t *testing.T) {
	primary, fallback := 0, 0
	entry := func(name, model string, calls *int) ai.ChainEntry {
		return ai.ProviderEntry(name, "anthropic", ai.WithAPIKey("fixture"), ai.WithModel(model), ai.WithReasoningEffort("high"),
			ai.WithHTTPClient(&http.Client{Transport: claudeTransitionTransport(func(req *http.Request) (*http.Response, error) {
				(*calls)++
				body := `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`
				return &http.Response{Request: req, StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}))
	}
	chain, err := ai.NewChain(entry("primary", "claude-haiku-4-5", &primary), entry("fallback", "claude-opus-5", &fallback))
	if err != nil {
		t.Fatal(err)
	}
	req := core.NewAIRequest("hello", "")
	if _, err = chain.Generate(t.Context(), req); err != nil || primary != 1 || fallback != 0 {
		t.Fatalf("inherited effort: attempts=%d/%d err=%v", primary, fallback, err)
	}
	req.Generation.ReasoningEffort = core.SetAIParameter("high")
	if _, err = chain.Generate(t.Context(), req); err != nil || primary != 1 || fallback != 1 {
		t.Fatalf("explicit effort: attempts=%d/%d err=%v", primary, fallback, err)
	}
}
