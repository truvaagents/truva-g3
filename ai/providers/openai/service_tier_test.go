package openai

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
)

func TestNativeOpenAIServiceTiers(t *testing.T) {
	for _, tc := range []struct {
		model, tier, path, limit, surface string
	}{
		{"gpt-6.3-astra", "fast", "/v1/chat/completions", "max_completion_tokens", chatCompletionsSurface},
		{"gpt-6.2-sol", "fast", "/v1/chat/completions", "max_completion_tokens", chatCompletionsSurface},
		{"gpt-6.2-astra", "ultrafast", "/v1/responses", "max_output_tokens", responsesSurface},
		{"gpt-6.1-terra", "default", "/v1/chat/completions", "max_completion_tokens", chatCompletionsSurface},
	} {
		t.Run(tc.model, func(t *testing.T) {
			t.Setenv("TRUVAG3_OPENAI_SERVICE_TIER", tc.tier)
			t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", "low")
			calls := 0
			client, err := ai.NewRequestClient(
				ai.WithProviderAlias("openai"), ai.WithAPIKey("synthetic-key"), ai.WithModel(tc.model),
				ai.WithBaseURL("https://openai.example.test/v1"), ai.WithMaxRetries(0),
				ai.WithReasoningTokenMultiplier(1),
				ai.WithExtra("response_format", map[string]interface{}{"type": "json_schema", "json_schema": map[string]interface{}{
					"name": "answer", "schema": map[string]interface{}{"type": "object"},
				}}),
				ai.WithHTTPClient(&http.Client{Transport: gpt6Transport(func(r *http.Request) (*http.Response, error) {
					calls++
					require.Equal(t, tc.path, r.URL.Path)
					var body map[string]interface{}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					require.Equal(t, tc.tier, body["service_tier"])
					require.Equal(t, tc.model, body["model"])
					require.Equal(t, float64(160), body[tc.limit])
					require.NotContains(t, body, "temperature")
					text := `{"model":"` + tc.model + `","service_tier":"` + tc.tier + `","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`
					if tc.surface == responsesSurface {
						require.Equal(t, false, body["store"])
						require.Equal(t, "developer", body["input"].([]interface{})[0].(map[string]interface{})["role"])
						require.Equal(t, "low", body["reasoning"].(map[string]interface{})["effort"])
						format := body["text"].(map[string]interface{})["format"].(map[string]interface{})
						require.Equal(t, "json_schema", format["type"])
						require.Equal(t, "answer", format["name"])
						require.NotContains(t, body, "messages")
						require.NotContains(t, body, "stream_options")
						response := `{"model":"` + tc.model + `","service_tier":"ultrafast","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16,"output_tokens_details":{"reasoning_tokens":3}}}`
						text = response
						if body["stream"] == true {
							text = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
								"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"
						}
					} else {
						require.Equal(t, "low", body["reasoning_effort"])
						require.Contains(t, body, "response_format")
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(text)), Request: r}, nil
				})}),
			)
			require.NoError(t, err)
			request := core.NewAIRequest("tiny prompt", "tier-contract")
			request.Generation.SystemPrompt = core.SetAIParameter("developer guidance")
			request.Generation.MaxTokens = core.SetAIParameter(160)
			fingerprint, stable := client.(core.AIRequestFingerprinter).RequestFingerprint(t.Context(), request)
			require.False(t, stable, "the client supplied an unversioned native schema")
			require.Zero(t, calls)
			result, err := client.Generate(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, tc.surface, result.RequestReport.Surface)
			require.Equal(t, stable, result.RequestReport.Stable)
			require.Equal(t, fingerprint, result.RequestReport.Fingerprint)
			require.Equal(t, tc.tier, result.Response.ServiceTier)
			require.Equal(t, "ok", result.Response.Content)
			require.Equal(t, 160, result.RequestReport.EffectiveMaxTokens.Value)
			if tc.surface == responsesSurface {
				var output strings.Builder
				result, err = core.StreamAI(t.Context(), client, request, func(chunk core.StreamChunk) error {
					output.WriteString(chunk.Content)
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, "ok", output.String())
				require.Equal(t, "ultrafast", result.Response.ServiceTier)
				require.EqualValues(t, 3, result.UsageDetails.ReasoningTokens)
				require.Equal(t, 16, result.Response.Usage.TotalTokens)
			}
		})
	}
}

func TestNativeOpenAIRejectsInvalidTierOrReasoning(t *testing.T) {
	for _, tc := range []struct {
		model, tier, effort string
	}{
		{"gpt-6.1-terra", "ultrafast", "low"},
		{"gpt-6.2-sol", "flex", "low"},
		{"gpt-6.3-astra", "flex", "low"},
		{"gpt-6.3-astra-snapshot", "flex", "low"},
		{"gpt-6.3-astra", "ultrafast", "low"},
		{"gpt-6.3-astra", "default", "none"},
		{"gpt-6.2-astra", "ultrafast", "none"},
	} {
		t.Run(tc.model+"/"+tc.tier, func(t *testing.T) {
			client, err := ai.NewRequestClient(ai.WithProviderAlias("openai"), ai.WithModel(tc.model),
				ai.WithAPIKey("synthetic-key"), ai.WithExtra("service_tier", tc.tier),
				ai.WithHTTPClient(&http.Client{Transport: gpt6Transport(func(*http.Request) (*http.Response, error) {
					t.Error("invalid combination reached transport")
					return nil, errors.New("unexpected transport")
				})}))
			require.NoError(t, err)
			request := core.NewAIRequest("tiny prompt", "tier-contract")
			request.Generation.ReasoningEffort = core.SetAIParameter(tc.effort)
			_, err = client.Generate(t.Context(), request)
			require.ErrorIs(t, err, core.ErrAIRequestFeatureUnsupported)
		})
	}
}

func TestGPT62ResponsesLogprobsIncludeAfterPolicy(t *testing.T) {
	const logprobs = "message.output_text.logprobs"
	const allowed = "reasoning.encrypted_content"
	for _, model := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
		for _, tc := range []struct {
			name    string
			initial any
			set     map[string]any
			remove  []string
			wantOK  bool
		}{
			{"client extra", []string{allowed, logprobs}, nil, nil, false},
			{"added by patch", []string{allowed}, map[string]any{"/include": []any{logprobs}}, nil, false},
			{"removed by patch", []string{logprobs}, nil, []string{"/include"}, true},
			{"permitted include", [1]string{allowed}, nil, nil, true},
			{"null include", nil, nil, nil, true},
		} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				attempts := 0
				client, err := ai.NewRequestClient(ai.WithProviderAlias("openai"), ai.WithAPIKey("fixture"),
					ai.WithModel(model), ai.WithReasoningEffort("low"), ai.WithExtra("service_tier", "ultrafast"),
					ai.WithExtra("include", tc.initial), ai.WithHTTPClient(&http.Client{Transport: gpt6Transport(func(r *http.Request) (*http.Response, error) {
						attempts++
						require.Equal(t, "/v1/responses", r.URL.Path)
						var body struct {
							Include []string `json:"include"`
							Stream  bool     `json:"stream"`
						}
						require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
						if tc.remove != nil || tc.initial == nil {
							require.Nil(t, body.Include)
						} else {
							require.Equal(t, []string{allowed}, body.Include)
						}
						reply := `{"status":"completed","output":[]}`
						if body.Stream {
							reply = "data: " + `{"type":"response.completed","response":` + reply + "}\n\n"
						}
						return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
					})}))
				require.NoError(t, err)
				req := core.NewAIRequest("fixture", "")
				if tc.set != nil || tc.remove != nil {
					req.Patches = []core.AIProviderPatch{{Name: "include", Version: "1", Selector: core.AIProviderSelector{Provider: "openai", Surface: responsesSurface}, Set: tc.set, Remove: tc.remove}}
				}
				_, generateErr := client.Generate(t.Context(), req)
				_, streamErr := core.StreamAI(t.Context(), client, req, func(core.StreamChunk) error { return nil })
				if tc.wantOK {
					require.NoError(t, generateErr)
					require.NoError(t, streamErr)
					require.Equal(t, 2, attempts)
				} else {
					require.ErrorIs(t, generateErr, core.ErrAIRequestFeatureUnsupported)
					require.ErrorIs(t, streamErr, core.ErrAIRequestFeatureUnsupported)
					require.Zero(t, attempts)
				}
			})
		}
	}
}

func TestNativeTierPolicyAndCacheIdentity(t *testing.T) {
	client := NewClient("synthetic-key", "", "openai", nil)
	client.defaultExtra = map[string]interface{}{"service_tier": "ultrafast"}
	request := core.NewAIRequest("prompt", "cache-contract")
	request.Generation.Model = "gpt-6.2-sol"
	identities := map[string]bool{}
	for _, tier := range []string{"ultrafast", "fast", "default"} {
		for _, effort := range []string{"low", "high"} {
			perCall := core.NewAIRequestFromLegacy(request.Prompt, request.Purpose, &core.AIOptions{Extra: map[string]interface{}{"service_tier": tier}})
			perCall.Generation.Model = request.Generation.Model
			client.ReasoningEffort = effort
			fingerprint, stable := client.RequestFingerprint(t.Context(), perCall)
			require.True(t, stable)
			require.NotEmpty(t, fingerprint)
			identities[fingerprint] = true
		}
	}
	require.Len(t, identities, 6)
	for _, set := range []map[string]interface{}{
		{"/service_tier": "fast"}, {"/store": true}, {"/previous_response_id": "synthetic"},
		{"/max_output_tokens": 128001}, {"/tools": []interface{}{}},
	} {
		request.Patches = []core.AIProviderPatch{{Name: "invalid-route", Version: "1",
			Selector: core.AIProviderSelector{ProviderAlias: "openai", Surface: responsesSurface}, Set: set}}
		fingerprint, stable := client.RequestFingerprint(t.Context(), request)
		require.False(t, stable)
		require.Empty(t, fingerprint)
	}
}

func TestNativeResponsesSchemaCacheEligibility(t *testing.T) {
	const response = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"{}"}]}]}`
	schema := map[string]any{"type": "object"}
	format := map[string]any{"type": "json_schema", "name": "answer", "schema": schema}
	for _, tc := range []struct {
		name   string
		extra  map[string]any
		patch  bool
		stable bool
	}{
		{"translated schema", map[string]any{"response_format": map[string]any{
			"type": "json_schema", "json_schema": map[string]any{"name": "answer", "schema": schema},
		}}, false, false},
		{"native schema", map[string]any{"text": map[string]any{"format": format}}, false, false},
		{"opaque native format", map[string]any{"text": json.RawMessage(`{"format":{"type":"json_schema","name":"answer","schema":{"type":"object"}}}`)}, false, false},
		{"versioned schema", nil, true, true},
		{"plain JSON", map[string]any{"text": map[string]any{"format": map[string]any{"type": "json_object"}}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client, err := ai.NewRequestClient(ai.WithProviderAlias("openai"), ai.WithModel("gpt-6.2-astra"),
				ai.WithAPIKey("fixture"), ai.WithMaxRetries(0), ai.WithExtra("service_tier", "ultrafast"),
				ai.WithHTTPClient(&http.Client{Transport: gpt6Transport(func(r *http.Request) (*http.Response, error) {
					calls++
					var body struct {
						Text struct {
							Format map[string]any `json:"format"`
						} `json:"text"`
					}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					require.NotEmpty(t, body.Text.Format)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response)), Request: r}, nil
				})}),
			)
			require.NoError(t, err)
			req := core.NewAIRequestFromLegacy("Return JSON", "cache-contract", &core.AIOptions{Extra: tc.extra})
			if tc.patch {
				req.Patches = []core.AIProviderPatch{{
					Name: "answer-schema", Version: "1", Selector: core.AIProviderSelector{Provider: "openai", Surface: responsesSurface},
					Set: map[string]any{"/text/format": format},
				}}
			}
			preflight, stable := client.(core.AIRequestFingerprinter).RequestFingerprint(t.Context(), req)
			require.Equal(t, tc.stable, stable)
			require.Equal(t, tc.stable, preflight != "")
			require.Zero(t, calls)
			result, err := client.Generate(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Equal(t, tc.stable, result.RequestReport.Stable)
			require.Equal(t, preflight, result.RequestReport.Fingerprint)
		})
	}
}

func TestNativeOutputFormatCacheIdentity(t *testing.T) {
	for _, tier := range []string{"fast", "ultrafast"} {
		t.Run(tier, func(t *testing.T) {
			client, err := ai.NewRequestClient(ai.WithProviderAlias("openai"), ai.WithModel("gpt-6.2-astra"),
				ai.WithAPIKey("fixture"), ai.WithExtra("service_tier", tier))
			require.NoError(t, err)
			fingerprint := func(extra map[string]any) string {
				req := core.NewAIRequestFromLegacy("Return JSON", "cache-contract", &core.AIOptions{Extra: extra})
				key, stable := client.(core.AIRequestFingerprinter).RequestFingerprint(t.Context(), req)
				require.True(t, stable)
				require.NotEmpty(t, key)
				return key
			}
			plain := fingerprint(map[string]any{"response_format": map[string]any{"type": "text"}})
			object := fingerprint(map[string]any{"response_format": map[string]any{"type": "json_object"}})
			require.NotEqual(t, plain, object)
			require.NotEqual(t, fingerprint(nil), object)
			path := "/response_format"
			schema := map[string]any{"name": "answer", "schema": map[string]any{"type": "object"}}
			format := map[string]any{"type": "json_schema", "json_schema": schema}
			if tier == "ultrafast" {
				require.Equal(t, object, fingerprint(map[string]any{"text": map[string]any{"format": map[string]any{"type": "json_object"}}}))
				path = "/text/format"
				format = map[string]any{"type": "json_schema", "name": "answer", "schema": schema["schema"]}
			}
			req := core.NewAIRequest("Return JSON", "cache-contract")
			req.Patches = []core.AIProviderPatch{{Name: "schema", Version: "1", Selector: core.AIProviderSelector{ProviderAlias: "openai"}, Set: map[string]any{path: format}}}
			fp := client.(core.AIRequestFingerprinter)
			v1, stable := fp.RequestFingerprint(t.Context(), req)
			require.True(t, stable)
			req.Patches[0].Version = "2"
			v2, stable := fp.RequestFingerprint(t.Context(), req)
			require.True(t, stable)
			require.NotEqual(t, v1, v2)
		})
	}
}

func TestNativeOpenAIConstructionRejectsInvalidDefaults(t *testing.T) {
	const bad = "private-invalid-value"
	for _, tc := range []struct {
		name, envTier, envEffort string
		option                   ai.AIOption
	}{
		{"effort-environment", "", bad, nil},
		{"tier-environment", bad, "", nil},
		{"invalid-effort-with-override", "", bad, ai.WithReasoningEffort("low")},
		{"invalid-tier-with-override", bad, "", ai.WithExtra("service_tier", "default")},
		{"effort-option", "", "low", ai.WithReasoningEffort(bad)},
		{"tier-option", "default", "", ai.WithExtra("service_tier", bad)},
		{"tier-type", "", "", ai.WithExtra("service_tier", 5)},
		{"tier-spelling", "", "", ai.WithExtra("Service_Tier", "fast")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TRUVAG3_OPENAI_SERVICE_TIER", tc.envTier)
			t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", tc.envEffort)
			options := []ai.AIOption{ai.WithProviderAlias("openai"), ai.WithAPIKey("synthetic")}
			if tc.option != nil {
				options = append(options, tc.option)
			}
			legacy, err := ai.NewClient(options...)
			require.ErrorIs(t, err, core.ErrInvalidConfiguration)
			require.Nil(t, legacy)
			require.NotContains(t, err.Error(), bad)
			requestOptions := make([]ai.ClientOption, 0, len(options))
			for _, option := range options {
				requestOptions = append(requestOptions, option)
			}
			client, err := ai.NewRequestClient(requestOptions...)
			require.ErrorIs(t, err, core.ErrInvalidConfiguration)
			require.Nil(t, client)
			require.NotContains(t, err.Error(), bad)
		})
	}
}

func TestNativeOpenAIDefaultScopeAndPrecedence(t *testing.T) {
	t.Setenv("TRUVAG3_OPENAI_SERVICE_TIER", "ultrafast")
	t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", "high")
	config := &ai.AIConfig{ProviderAlias: "openai", APIKey: "synthetic"}
	ai.WithExtra("service_tier", "default")(config)
	ai.WithReasoningEffort("")(config)
	client, err := (&Factory{}).createClient(config)
	require.NoError(t, err)
	require.Empty(t, client.ReasoningEffort)
	require.Equal(t, "default", client.defaultExtra["service_tier"])

	// Later environment changes apply only to newly constructed clients.
	t.Setenv("TRUVAG3_OPENAI_SERVICE_TIER", "fast")
	t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", "medium")
	request := core.NewAIRequestFromLegacy("prompt", "", &core.AIOptions{
		Model: "gpt-6.2-sol", Extra: map[string]interface{}{"service_tier": "ultrafast"},
	})
	request.Generation.ReasoningEffort = core.SetAIParameter("low")
	invocation, err := client.prepareInvocation(t.Context(), request, false)
	require.NoError(t, err)
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(invocation.Request.Body, &body))
	require.Equal(t, "ultrafast", body["service_tier"])
	require.Equal(t, map[string]interface{}{"effort": "low"}, body["reasoning"])
	config = &ai.AIConfig{ProviderAlias: "openai", APIKey: "synthetic"}
	inherited, err := (&Factory{}).createClient(config)
	require.NoError(t, err)
	t.Setenv("TRUVAG3_OPENAI_SERVICE_TIER", "bad")
	t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", "bad")
	require.Equal(t, "medium", inherited.ReasoningEffort)
	require.Equal(t, "fast", inherited.defaultExtra["service_tier"])
	_, err = ai.NewChainClient(ai.WithProviderChain("openai.ollama", "openai"))
	require.ErrorIs(t, err, core.ErrInvalidConfiguration)
	other, err := (&Factory{}).createClient(&ai.AIConfig{ProviderAlias: "openai.ollama"})
	require.NoError(t, err)
	require.Empty(t, other.ReasoningEffort)
	require.NotContains(t, other.defaultExtra, "service_tier")
}

func TestNativeOpenAIChainCanSelectModelDefaultEffort(t *testing.T) {
	t.Setenv("TRUVAG3_OPENAI_SERVICE_TIER", "")
	t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", "high")
	request := core.NewAIRequest("prompt", "")
	request.Generation.Model = "gpt-6.2-sol"
	fingerprint := func(options ...ai.ChainOption) string {
		client, err := ai.NewChainClient(append([]ai.ChainOption{ai.WithProviderChain("openai")}, options...)...)
		require.NoError(t, err)
		value, stable := client.RequestFingerprint(t.Context(), request)
		require.True(t, stable)
		return value
	}
	inherited := fingerprint()
	modelDefault := fingerprint(ai.WithChainReasoningEffort(""))
	require.NotEqual(t, inherited, modelDefault)
	t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", "")
	require.Equal(t, modelDefault, fingerprint())
}

func TestCompatibleEndpointDetectionKeepsNativeDefaultsScoped(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("GROQ_API_KEY", "synthetic")
	t.Setenv("TRUVAG3_OPENAI_SERVICE_TIER", "ultrafast")
	t.Setenv("TRUVAG3_OPENAI_REASONING_EFFORT", "high")
	factory := &Factory{}
	client, err := factory.createClient(&ai.AIConfig{Provider: "openai"})
	require.NoError(t, err)
	require.Equal(t, "openai.groq", client.getProviderName())
	require.Empty(t, client.ReasoningEffort)
	require.NotContains(t, client.defaultExtra, "service_tier")

	client, err = factory.createClient(&ai.AIConfig{Provider: "openai", BaseURL: "https://gateway.example.test/v1", APIKey: "synthetic"})
	require.NoError(t, err)
	require.Equal(t, "openai", client.getProviderName())
	require.Equal(t, "high", client.ReasoningEffort)
	require.Equal(t, "ultrafast", client.defaultExtra["service_tier"])
}

func TestResponsesEffortOmissionPreservesNativeSummary(t *testing.T) {
	client := NewClient("synthetic-key", "", "openai", nil)
	client.ReasoningEffort = "high"
	client.defaultExtra = map[string]interface{}{"service_tier": "ultrafast", "reasoning": map[string]interface{}{"summary": "auto", "effort": "low"}}
	request := core.NewAIRequest("prompt", "omit-effort")
	request.Generation.Model = "gpt-6.2-astra"
	request.Generation.MaxTokens = core.SetAIParameter(100)
	request.Generation.ReasoningEffort = core.OmitAIParameter[string]()
	invocation, err := client.prepareInvocation(t.Context(), request, false)
	require.NoError(t, err)
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(invocation.Request.Body, &body))
	require.Equal(t, map[string]interface{}{"summary": "auto"}, body["reasoning"])
	require.Equal(t, float64(100), body["max_output_tokens"])
	require.Equal(t, "low", client.defaultExtra["reasoning"].(map[string]interface{})["effort"])
}

func TestUltrafastCustomRouteAndCredentialIdentity(t *testing.T) {
	endpoint, err := url.Parse("https://gateway.example.test/native")
	require.NoError(t, err)
	resolver := &capturingEndpointResolver{endpoint: endpoint}
	credential := &capturingCredentialSource{}
	calls := 0
	client, err := ai.NewRequestClient(ai.WithProviderAlias("openai"), ai.WithModel("gpt-6.2-sol"),
		ai.WithExtra("service_tier", "ultrafast"), ai.WithEndpointResolver(resolver), ai.WithCredentialSource(credential),
		ai.WithHTTPClient(&http.Client{Transport: gpt6Transport(func(r *http.Request) (*http.Response, error) {
			calls++
			require.Equal(t, endpoint.String(), r.URL.String())
			require.Equal(t, "Bearer dynamic", r.Header.Get("Authorization"))
			const body = `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"service_tier":"default","usage":{"output_tokens":16}}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}))
	require.NoError(t, err)
	request := core.NewAIRequest("prompt", "route-contract")
	fingerprint, stable := client.(core.AIRequestFingerprinter).RequestFingerprint(t.Context(), request)
	require.True(t, stable)
	require.Equal(t, responsesSurface, resolver.request.Surface)
	require.Empty(t, credential.request.Surface)
	require.Zero(t, calls)
	result, err := client.Generate(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, responsesSurface, credential.request.Surface)
	require.Equal(t, "enterprise-route-v1", credential.request.RouteIdentity)
	require.Equal(t, fingerprint, result.RequestReport.Fingerprint)
	require.Equal(t, "default", result.Response.ServiceTier)
	require.Equal(t, "max_output_tokens", result.Response.FinishReason)
	require.Equal(t, 16, result.Response.Usage.CompletionTokens)
	require.Equal(t, 1, calls)
}
