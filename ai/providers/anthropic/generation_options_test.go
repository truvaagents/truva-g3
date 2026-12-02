package anthropic

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
)

func testClaudeOutputConfig() map[string]interface{} {
	return map[string]interface{}{
		"format": map[string]interface{}{
			"type":   "json_schema",
			"schema": map[string]interface{}{"type": "object", "additionalProperties": false},
		},
	}
}

func TestClaudeEffortFormatPrecedenceAndCacheEligibility(t *testing.T) {
	client, err := (new(Factory)).createDirectClient(&ai.AIConfig{
		APIKey: "test-key", Model: "claude-sonnet-5-5", ReasoningEffort: "none", ReasoningEffortSet: true,
		Extra: map[string]interface{}{"output_config": testClaudeOutputConfig()},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, stream := range []bool{false, true} {
		req := core.NewAIRequest("hello", "fixture")
		req.Generation.MaxTokens = core.SetAIParameter(256)
		req.Generation.ResponseFormat = core.SetAIParameter("json")
		req.Generation.ReasoningEffort = core.SetAIParameter("max")
		invocation, err := client.prepareInvocation(t.Context(), req, stream)
		if err != nil {
			t.Fatal(err)
		}
		report := invocation.Request.Report
		body := decodePreparedBody(t, invocation.Request.Body)
		config := body["output_config"].(map[string]interface{})
		if config["effort"] != "max" || !isClaudeJSONSchema(config["format"]) || report.Stable ||
			report.EffectiveTemperature != core.OmitAIParameter[float32]() ||
			report.EffectiveMaxTokens != core.SetAIParameter(256) {
			t.Fatalf("body=%#v report=%#v", body, report)
		}
		req.Generation.ReasoningEffort = core.OmitAIParameter[string]()
		invocation, err = client.prepareInvocation(t.Context(), req, stream)
		if err != nil {
			t.Fatal(err)
		}
		config = decodePreparedBody(t, invocation.Request.Body)["output_config"].(map[string]interface{})
		if config["effort"] != nil || !isClaudeJSONSchema(config["format"]) {
			t.Fatalf("omission changed format: %#v", config)
		}
	}
}

func TestClaudeSchemaSuppliedByPolicy(t *testing.T) {
	client := NewClient("test-key", "", nil)
	req := core.NewAIRequest("hello", "")
	req.Generation.ResponseFormat = core.SetAIParameter("json")
	req.Generation.ReasoningEffort = core.SetAIParameter("low")
	if _, err := client.prepareInvocation(t.Context(), req, false); !errors.Is(err, core.ErrAIRequestFeatureUnsupported) {
		t.Fatalf("bare JSON error = %v", err)
	}
	req.Patches = []core.AIProviderPatch{{
		Name: "schema", Version: "1", Selector: core.AIProviderSelector{Provider: "anthropic"},
		Set: map[string]interface{}{"/output_config/format": testClaudeOutputConfig()["format"]},
	}}
	first, stable := client.RequestFingerprint(t.Context(), req)
	if !stable || first == "" {
		t.Fatal("versioned schema produced no stable identity")
	}
	req.Patches[0].Version = "2"
	if second, stable := client.RequestFingerprint(t.Context(), req); second == first || !stable {
		t.Fatal("schema version did not change stable identity")
	}
}

func TestClaudeRefusalRetainsUsageAndFinish(t *testing.T) {
	client := NewClient("test-key", "", nil)
	for _, stream := range []bool{false, true} {
		payload := `{"model":"claude-sonnet-5-5","content":[],"stop_reason":"refusal","usage":{"input_tokens":4,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":20,"speed":"fast","service_tier":"standard"}}`
		if stream {
			events := []string{
				`{"type":"message_start","message":{"usage":{"input_tokens":1,"output_tokens":3,"cache_creation_input_tokens":10,"cache_read_input_tokens":15,"speed":"fast","service_tier":"standard"}}}`,
				`{"type":"message_delta","usage":{"output_tokens":0,"cache_creation_input_tokens":0}}`,
				`{"type":"message_delta","usage":{"input_tokens":4,"cache_read_input_tokens":20}}`,
				`{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"speed":"fast"}}`,
				`{"type":"message_stop"}`,
			}
			payload = "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
		}
		client.HTTPClient = &http.Client{Transport: phase4RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Request: r}, nil
		})}
		var result *core.AIResult
		var err error
		req := core.NewAIRequest("hello", "")
		if stream {
			result, err = client.Stream(t.Context(), req, func(chunk core.StreamChunk) error {
				if chunk.FinishReason != "refusal" || chunk.Usage == nil || chunk.Usage.PromptTokens != 24 || chunk.Usage.CompletionTokens != 0 {
					t.Errorf("callback finish=%q usage=%v", chunk.FinishReason, chunk.Usage)
				}
				return nil
			})
		} else {
			result, err = client.Generate(t.Context(), req)
		}
		if err != nil || result.Response.FinishReason != "refusal" || result.Response.Content != "" ||
			result.Response.Usage.TotalTokens != 24 || result.Response.ServiceTier != "standard" ||
			result.UsageDetails == nil || result.UsageDetails.CachedInputTokens != 20 {
			t.Fatalf("stream=%t result=%#v err=%v", stream, result, err)
		}
	}
}

func TestClaudeManualThinkingBudgetBypassesCache(t *testing.T) {
	client := NewClient("test-key", "", nil)
	request := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{
		Model: "claude-sonnet-4-5-20250929", MaxTokens: 8192,
		Extra: map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 2048}},
	})
	if fingerprint, stable := client.RequestFingerprint(t.Context(), request); fingerprint != "" || stable {
		t.Fatalf("manual budget has a stable fingerprint %q", fingerprint)
	}
	invocation, err := client.prepareInvocation(t.Context(), request, false)
	if err != nil || !strings.Contains(string(invocation.Request.Body), `"budget_tokens":2048`) {
		t.Fatalf("manual budget was dropped during preparation: %+v, %v", invocation, err)
	}
}

func TestOutputConfigPreparationIsRequestLocal(t *testing.T) {
	type nativeConfig map[string]any
	client := NewClient("fixture", "", nil)
	client.defaultExtra = map[string]any{"output_config": nativeConfig(testClaudeOutputConfig())}
	for _, method := range []string{"generate", "stream"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			req := core.NewAIRequest("hello", "")
			req.Generation.ResponseFormat = core.OmitAIParameter[string]()
			client.RequestFingerprint(t.Context(), req)

			req = core.NewAIRequest("hello", "")
			req.Patches = []core.AIProviderPatch{{
				Name: "local-schema-edit", Version: "1", Selector: core.AIProviderSelector{Provider: "anthropic"},
				Set: map[string]any{"/output_config/format/schema/additionalProperties": true},
			}}
			edited, err := client.prepareInvocation(t.Context(), req, method == "stream")
			if err != nil || !strings.Contains(string(edited.Request.Body), `"additionalProperties":true`) {
				t.Fatalf("request-local schema edit failed: %v", err)
			}
			inherited := core.NewAIRequest("hello", "")
			inherited.Generation.ResponseFormat = core.SetAIParameter("json")
			next, err := client.prepareInvocation(t.Context(), inherited, method == "stream")
			if err != nil || !strings.Contains(string(next.Request.Body), `"additionalProperties":false`) ||
				next.Request.Report.Stable {
				t.Fatalf("client-default schema lost or marked cacheable: %v", err)
			}
		})
	}
}

func TestClaudeTypedOrEmptyOutputConfig(t *testing.T) {
	type nativeConfig map[string]any
	// The direct and custom routes both accept the typed native format. Its
	// presence must disable preflight even without portable format intent.
	for _, baseURL := range []string{"", "https://gateway.example/v1"} {
		client := NewClient("fixture", baseURL, nil)
		client.defaultExtra = map[string]any{"output_config": map[string]any{}}
		client.defaultReasoning = "low"
		for _, stream := range []bool{false, true} {
			empty, err := client.prepareInvocation(t.Context(), core.NewAIRequest("hello", ""), stream)
			if err != nil || !strings.Contains(string(empty.Request.Body), `"effort":"low"`) {
				t.Fatalf("empty output_config with client effort: %v", err)
			}
			req := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{Extra: map[string]any{
				"output_config": nativeConfig{"format": nativeConfig{"type": "json_schema", "schema": map[string]string{"type": "string"}}},
			}})
			if fingerprint, stable := client.RequestFingerprint(t.Context(), req); stable || fingerprint != "" {
				t.Fatal("unversioned typed schema produced a stable identity")
			}
			req.Generation.ResponseFormat = core.SetAIParameter("json")
			withSchema, err := client.prepareInvocation(t.Context(), req, stream)
			if err != nil || !strings.Contains(string(withSchema.Request.Body), `"schema":{"type":"string"}`) {
				t.Fatalf("typed native format rejected: %v", err)
			}
		}
	}
}

type encodedOutputConfig map[string]string

func (encodedOutputConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(testClaudeOutputConfig())
}

func TestClaudeCustomSchemaEncoding(t *testing.T) {
	client := NewClient("fixture", "https://gateway.example/v1", nil)
	req := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{Extra: map[string]any{"output_config": encodedOutputConfig{}}})
	prepared, err := client.prepareInvocation(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prepared.Request.Body), `"type":"json_schema"`) || prepared.Request.Report.Stable {
		t.Fatalf("custom schema lost or cacheable: body=%s stable=%t", prepared.Request.Body, prepared.Request.Report.Stable)
	}
}

func TestClaudeFastAvailabilityByModelAndRoute(t *testing.T) {
	for _, tc := range []struct {
		model          string
		direct, vertex bool
	}{
		{"claude-sonnet-5", false, false},
		{"claude-sonnet-5-5", false, false},
		{"claude-haiku-5-5", false, false},
		{"claude-fable-5", false, false},
		{"claude-fable-5-2", true, true},
		{"claude-opus-5-5", true, false},
		{"claude-mythos-5-2", true, true},
		{"unreviewed-model", true, true},
	} {
		resolver := &vertexTestResolver{projectID: "fixture", location: "global", routeIdentity: "dated-fixture",
			publisherModels: map[string]string{tc.model: tc.model + "@20260701"}}
		hosted := newVertexConcreteClient(t, tc.model, resolver, &phase4CredentialSource{}, nil)
		for _, route := range []struct {
			client  *Client
			allowed bool
		}{{NewClient("fixture", "", nil), tc.direct}, {hosted, tc.vertex}, {NewClient("fixture", "https://custom.example/v1", nil), true}} {
			request := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{Model: tc.model, Extra: map[string]any{"speed": "fast"}})
			for _, stream := range []bool{false, true} {
				_, err := route.client.prepareInvocation(t.Context(), request, stream)
				if route.allowed && err != nil || !route.allowed && !errors.Is(err, core.ErrInvalidConfiguration) {
					t.Errorf("model=%s alias=%s stream=%t allowed=%t: %v", tc.model, route.client.observationAlias(), stream, route.allowed, err)
				}
			}
		}
	}
}

func TestClaudeEffortByModelAndRoute(t *testing.T) {
	for _, tc := range []struct {
		model, effort string
		valid         bool
	}{
		{"claude-fable-5-1", "", true},
		{"claude-fable-5-1", "xhigh", true},
		{"claude-mythos-5", "", true},
		{"claude-mythos-5", "xhigh", true},
		{"claude-mythos-5", "max", true},
		{"claude-mythos-5-1", "", true},
		{"claude-mythos-5-1", "xhigh", true},
		{"claude-mythos-5-1", "max", true},
		{"claude-mythos-5-2", "", true},
		{"claude-mythos-5-2", "xhigh", true},
		{"claude-mythos-5-2", "max", true},
		{"claude-mythos-preview", "", true},
		{"claude-mythos-preview", "max", true},
		{"claude-mythos-preview", "xhigh", false},
		{"claude-opus-4-5", "", true},
		{"claude-opus-4-5", "low", true},
		{"claude-opus-4-5", "max", false},
		{"claude-opus-4-5", "xhigh", false},
		{"claude-opus-4-5-20251101", "", true},
		{"claude-opus-4-5-20251101", "medium", true},
		{"claude-opus-4-5-20251101", "max", false},
		{"claude-opus-4-5-20251101", "xhigh", false},
		{"claude-opus-4-6", "", true},
		{"claude-opus-4-6", "max", true},
		{"claude-opus-4-6", "xhigh", false},
		{"claude-opus-4-7", "", true},
		{"claude-opus-4-7", "xhigh", true},
		{"claude-opus-4-8", "", true},
		{"claude-opus-4-8", "xhigh", true},
		{"claude-opus-5", "", true},
		{"claude-opus-5", "max", true},
		{"claude-sonnet-4-6", "", true},
		{"claude-sonnet-4-6", "max", true},
		{"claude-sonnet-4-6", "xhigh", false},
		{"unreviewed", "low", false},
	} {
		publisherModel := tc.model
		if tc.model == "claude-opus-4-5" || tc.model == "claude-opus-4-5-20251101" {
			publisherModel = "claude-opus-4-5@20251101"
		}
		resolver := &vertexTestResolver{
			projectID: "fixture", location: "global", routeIdentity: "effort-test",
			publisherModels: map[string]string{tc.model: publisherModel},
		}
		direct := NewClient("fixture", "", nil)
		vertex := newVertexConcreteClient(t, tc.model, resolver, &phase4CredentialSource{}, nil)
		for _, client := range []*Client{direct, vertex} {
			label := client.observationAlias() + "/" + tc.model + "/" + tc.effort
			t.Run(label, func(t *testing.T) {
				client.defaultReasoning = "high"
				req := core.NewAIRequest("hello", "")
				req.Generation.Model = tc.model
				effort := tc.effort
				if effort == "" {
					effort = "high"
				} else {
					req.Generation.ReasoningEffort = core.SetAIParameter(effort)
				}
				for _, stream := range []bool{false, true} {
					inv, err := client.prepareInvocation(t.Context(), req, stream)
					if !tc.valid {
						if !errors.Is(err, core.ErrAIRequestFeatureUnsupported) {
							t.Fatalf("stream=%v: expected unsupported effort, got %v", stream, err)
						}
						continue
					}
					if err != nil {
						t.Fatalf("stream=%v: %v", stream, err)
					}
					body := decodePreparedBody(t, inv.Request.Body)
					output, _ := body["output_config"].(map[string]any)
					if output["effort"] != effort {
						t.Fatalf("stream=%v: effort=%v, want %s", stream, output["effort"], effort)
					}
				}
			})
		}
	}
}

func TestClaudeHaiku45InheritedEffort(t *testing.T) {
	client := NewClient("fixture", "", nil)
	client.defaultReasoning = "low"
	for _, model := range []string{"claude-haiku-4-5", "claude-haiku-4-5-20251001"} {
		for _, stream := range []bool{false, true} {
			req := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{Model: model, Extra: map[string]any{"output_config": testClaudeOutputConfig()}})
			inv, err := client.prepareInvocation(t.Context(), req, stream)
			if err != nil {
				t.Fatal(err)
			}
			cfg := decodePreparedBody(t, inv.Request.Body)["output_config"].(map[string]any)
			if _, sent := cfg["effort"]; sent || !isClaudeJSONSchema(cfg["format"]) {
				t.Fatalf("output_config=%v", cfg)
			}
			found := false
			for _, a := range inv.Request.Report.Adjustments {
				if a.Source == "portable-default" && a.Path == "/output_config/effort" && a.Action == "remove" {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing inherited effort adjustment: %+v", inv.Request.Report.Adjustments)
			}
			req.Generation.ReasoningEffort = core.SetAIParameter("low")
			if _, err := client.prepareInvocation(t.Context(), req, stream); !errors.Is(err, core.ErrAIRequestFeatureUnsupported) {
				t.Fatalf("explicit effort: %v", err)
			}
			legacy := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{Model: model, ReasoningEffort: "low"})
			if _, err := client.prepareInvocation(t.Context(), legacy, stream); !errors.Is(err, core.ErrAIRequestFeatureUnsupported) {
				t.Fatalf("legacy explicit effort: %v", err)
			}
		}
	}
}

func TestClaudeClientEffortVocabulary(t *testing.T) {
	provider, key, typo := ai.WithProvider("anthropic"), ai.WithAPIKey("fixture"), ai.WithReasoningEffort("hgh")
	if _, err := ai.NewClient(provider, key, typo); !errors.Is(err, core.ErrInvalidConfiguration) {
		t.Fatalf("legacy construction: %v", err)
	}
	if _, err := ai.NewRequestClient(provider, key, typo); !errors.Is(err, core.ErrInvalidConfiguration) {
		t.Fatalf("request construction: %v", err)
	}
	if _, err := ai.NewChain(ai.ProviderEntry("claude", "anthropic", key, typo)); !errors.Is(err, core.ErrInvalidConfiguration) {
		t.Fatalf("chain: %v", err)
	}
	for _, level := range []string{"", "none", "minimal", "high", "max"} {
		if _, err := ai.NewRequestClient(provider, key, ai.WithReasoningEffort(level)); err != nil {
			t.Fatalf("portable %q: %v", level, err)
		}
	}
}

func TestClaudeOlderModelCustomRouteRetainsNativeEffort(t *testing.T) {
	client := NewClient("fixture", "https://gateway.example/v1", nil)
	req := core.NewAIRequest("hello", "")
	req.Generation.Model = "claude-opus-4-8"
	req.Generation.ReasoningEffort = core.SetAIParameter("high")
	if _, err := client.prepareInvocation(t.Context(), req, false); !errors.Is(err, core.ErrAIRequestFeatureUnsupported) {
		t.Fatalf("custom gateway portable effort: %v", err)
	}

	req = core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{
		Model: "claude-opus-4-8",
		Extra: map[string]any{"output_config": map[string]any{"effort": "gateway-specific"}},
	})
	inv, err := client.prepareInvocation(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	body := decodePreparedBody(t, inv.Request.Body)
	output, _ := body["output_config"].(map[string]any)
	if output["effort"] != "gateway-specific" {
		t.Fatalf("custom gateway effort=%v", output["effort"])
	}
}
