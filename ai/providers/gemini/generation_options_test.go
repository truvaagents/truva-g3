package gemini

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/core"
)

func TestGeminiClientOptionVocabulary(t *testing.T) {
	t.Setenv("TRUVAG3_GEMINI_REASONING_EFFORT", "high")
	t.Setenv("TRUVAG3_GEMINI_SERVICE_TIER", "flex")
	for _, opt := range []ai.AIOption{ai.WithReasoningEffort("typo"), ai.WithExtra("service_tier", "typo"), ai.WithExtra("service_tier", 3)} {
		_, err := ai.NewClient(ai.WithProvider("gemini"), ai.WithAPIKey("fixture"), opt)
		require.ErrorIs(t, err, core.ErrInvalidConfiguration)
		_, err = ai.NewRequestClient(ai.WithProvider("gemini"), ai.WithAPIKey("fixture"), opt)
		require.ErrorIs(t, err, core.ErrInvalidConfiguration)
		_, err = ai.NewChain(ai.ProviderEntry("primary", "gemini", ai.WithAPIKey("fixture"), opt))
		require.ErrorIs(t, err, core.ErrInvalidConfiguration)
	}
	for _, effort := range []string{"", "none", "max"} {
		config := &ai.AIConfig{APIKey: "fixture", Extra: map[string]any{"service_tier": "unspecified"}}
		ai.WithReasoningEffort(effort)(config)
		client, err := new(Factory).createClient(config)
		require.NoError(t, err)
		req := core.NewAIRequest("hello", "")
		req.Generation.Model = "gemini-4-neon"
		if effort != "" {
			_, err = client.prepareInvocation(t.Context(), req, false)
			require.ErrorIs(t, err, core.ErrAIRequestFeatureUnsupported)
			req.Generation.ReasoningEffort = core.OmitAIParameter[string]()
		}
		invocation, err := client.prepareInvocation(t.Context(), req, false)
		require.NoError(t, err)
		body := decodeGeminiPreparedBody(t, invocation.Request.Body)
		require.Equal(t, "unspecified", body["service_tier"])
		require.NotContains(t, preparedGenerationConfig(t, body), "thinkingConfig")
	}
}

func TestGeminiOutputFormatIdentityAndPrecedence(t *testing.T) {
	client := NewClient("fixture", "", nil)
	var calls int
	client.HTTPClient = &http.Client{Transport: geminiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		reply := `{"candidates":[{"content":{"parts":[{"text":"42"}]},"finishReason":"STOP"}]}`
		return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
	keys := make(map[string]string)
	for _, tc := range []struct {
		name, legacy, class string
		option              core.AIParameter[string]
	}{
		{"default", "", "text", core.InheritAIParameter[string]()},
		{"json", "", "json", core.SetAIParameter("json")},
		{"legacy MIME", "application/json", "json", core.InheritAIParameter[string]()},
		{"legacy enum", "text/x.enum", "enum", core.InheritAIParameter[string]()},
		{"explicit clear", "json", "text", core.SetAIParameter("")},
		{"omit", "json_object", "text", core.OmitAIParameter[string]()},
		{"override invalid legacy", "json_object", "json", core.SetAIParameter("json")},
		{"invalid legacy", "json_object", "", core.InheritAIParameter[string]()},
		{"invalid portable", "json", "", core.SetAIParameter("json_object")},
		{"native MIME in portable field", "", "", core.SetAIParameter("application/json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := core.NewAIRequestFromLegacy("fixture", "", &core.AIOptions{ResponseFormat: tc.legacy})
			req.Generation.ResponseFormat = tc.option
			key, stable := client.RequestFingerprint(t.Context(), req)
			before := calls
			result, err := client.Generate(t.Context(), req)
			if tc.class == "" {
				require.False(t, stable)
				require.ErrorIs(t, err, core.ErrAIRequestFeatureUnsupported)
				_, err = client.Stream(t.Context(), req, func(core.StreamChunk) error { return nil })
				require.ErrorIs(t, err, core.ErrAIRequestFeatureUnsupported)
				require.Equal(t, before, calls)
				return
			}
			require.NoError(t, err)
			require.True(t, stable)
			require.True(t, result.RequestReport.Stable)
			require.Equal(t, key, result.RequestReport.Fingerprint)
			if prior, ok := keys[tc.class]; ok {
				require.Equal(t, prior, key)
			}
			keys[tc.class] = key
		})
	}
	require.Len(t, keys, 3)
	require.NotEqual(t, keys["text"], keys["json"])
	require.NotEqual(t, keys["enum"], keys["json"])
	require.NotEqual(t, keys["text"], keys["enum"])

	req := core.NewAIRequest("fixture", "")
	req.Patches = []core.AIProviderPatch{{Name: "format", Version: "1", Selector: core.AIProviderSelector{Provider: "gemini"},
		Set: map[string]any{"/generationConfig/responseFormat/text/mimeType": "TEXT_PLAIN"}}}
	textKey, stable := client.RequestFingerprint(t.Context(), req)
	require.True(t, stable)
	req.Patches[0].Set["/generationConfig/responseFormat/text/mimeType"] = "APPLICATION_JSON"
	jsonKey, stable := client.RequestFingerprint(t.Context(), req)
	require.True(t, stable)
	require.NotEqual(t, textKey, jsonKey)
}

func TestGeminiFinalReasoningAndOutputBudgetByMethod(t *testing.T) {
	t.Setenv("TRUVAG3_GEMINI_REASONING_EFFORT", " minimal ")
	client, err := (new(Factory)).createClient(&ai.AIConfig{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, stream := range []bool{false, true} {
		request := core.NewAIRequest("hello", "")
		request.Generation.Model = "gemini-4-carbon"
		limit := 32_768
		if stream {
			limit = 65_536
		}
		request.Generation.MaxTokens = core.SetAIParameter(limit)
		request.Generation.ReasoningEffort = core.SetAIParameter("low")
		invocation, err := client.prepareInvocation(t.Context(), request, stream)
		if err != nil {
			t.Fatal(err)
		}
		report := invocation.Request.Report
		if report.EffectiveMaxTokens != core.SetAIParameter(limit) ||
			report.EffectiveTemperature != core.OmitAIParameter[float32]() {
			t.Fatalf("report = %#v", report)
		}
		request.Generation.ReasoningEffort = core.OmitAIParameter[string]()
		invocation, err = client.prepareInvocation(t.Context(), request, stream)
		if err != nil {
			t.Fatal(err)
		}
		config := preparedGenerationConfig(t, decodeGeminiPreparedBody(t, invocation.Request.Body))
		if config["thinkingConfig"] != nil {
			t.Fatalf("omission retained thinkingConfig: %#v", config)
		}
		request.Generation.MaxTokens = core.SetAIParameter(limit + 1)
		if _, err := client.prepareInvocation(t.Context(), request, stream); err == nil {
			t.Fatal("over-limit request was prepared")
		}
		request.Generation.Model = "gemini-4-neon"
		request.Generation.MaxTokens = core.SetAIParameter(65_536)
		request.Generation.ReasoningEffort = core.SetAIParameter("xhigh")
		if _, err := client.prepareInvocation(t.Context(), request, stream); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGeminiConfiguredTierAndSchemaPatch(t *testing.T) {
	t.Setenv("TRUVAG3_GEMINI_SERVICE_TIER", "flex")
	factory := new(Factory)
	client, err := factory.createClient(&ai.AIConfig{APIKey: "test", Model: "gemini-4-hydrogen"})
	if err != nil {
		t.Fatal(err)
	}
	request := core.NewAIRequest("hello", "")
	request.Patches = []core.AIProviderPatch{{
		Name: "schema", Version: "1", Selector: core.AIProviderSelector{Provider: "gemini"},
		Set: map[string]interface{}{"/generationConfig/responseFormat/text": map[string]interface{}{
			"mimeType": "APPLICATION_JSON",
			"schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
				"candidateCount": map[string]interface{}{"type": "integer"},
			}},
		}},
	}}
	for _, stream := range []bool{false, true} {
		invocation, err := client.prepareInvocation(t.Context(), request, stream)
		if err != nil {
			t.Fatal(err)
		}
		body := decodeGeminiPreparedBody(t, invocation.Request.Body)
		if body["service_tier"] != "flex" || !strings.Contains(string(invocation.Request.Body), `"candidateCount":{"type":"integer"}`) {
			t.Fatalf("wire body = %s", invocation.Request.Body)
		}
	}
	first, stable := client.RequestFingerprint(t.Context(), request)
	if !stable {
		t.Fatal("versioned schema disabled fingerprint")
	}
	request.Patches[0].Set["/service_tier"] = "priority"
	if second, stable := client.RequestFingerprint(t.Context(), request); !stable || second == first {
		t.Fatal("effective tier change did not affect fingerprint")
	}

	request.Patches[0].Set["/generationConfig/serviceTier"] = "priority"
	if _, err := client.prepareInvocation(t.Context(), request, false); err == nil {
		t.Fatal("nested service tier was prepared")
	}

	t.Setenv("TRUVAG3_GEMINI_SERVICE_TIER", "bad-input")
	if _, err := factory.createClient(&ai.AIConfig{APIKey: "test", Extra: map[string]interface{}{"service_tier": "standard"}}); !errors.Is(err, core.ErrInvalidConfiguration) {
		t.Fatalf("invalid tier environment error = %v", err)
	}
}

func TestGeminiStreamTrailingUsageAndFinish(t *testing.T) {
	client := NewClient("test-key", "", nil)
	client.HTTPClient = &http.Client{Transport: geminiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		events := []string{
			`{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"CONTINUATION"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2}}`,
			`{"usageMetadata":{"totalTokenCount":6,"serviceTier":"flex"},"modelVersion":"gemini-4-hydrogen"}`,
			"[DONE]",
		}
		return &http.Response{
			StatusCode: 200, Request: r, Header: http.Header{"X-Gemini-Service-Tier": []string{"standard"}},
			Body: io.NopCloser(strings.NewReader("data: " + strings.Join(events, "\n\ndata: ") + "\n\n")),
		}, nil
	})}
	request := core.NewAIRequest("hello", "")
	request.Generation.Model = "gemini-4-hydrogen"
	var final core.StreamChunk
	result, err := client.Stream(t.Context(), request, func(chunk core.StreamChunk) error {
		final = chunk
		return nil
	})
	if err != nil || result.Response.FinishReason != "CONTINUATION" || final.FinishReason != "CONTINUATION" ||
		result.Response.Usage.PromptTokens != 4 || result.Response.Usage.CompletionTokens != 2 ||
		final.Usage.TotalTokens != 6 || result.Response.ServiceTier != "flex" {
		t.Fatalf("result=%#v final=%#v err=%v", result, final, err)
	}
}

func TestGeminiNativeReroutePreservesExplicitModelID(t *testing.T) {
	native := NewClient("test", "", nil)
	custom := NewClient("test", "https://gemini.example/v1beta", nil)
	request := core.NewAIRequest("hello", "")
	request.Generation.Model = "gemini-3.5-flash"
	request.Generation.Temperature = core.SetAIParameter(float32(0))
	for _, stream := range []bool{false, true} {
		for _, item := range []struct {
			client *Client
			mode   core.AIParameterMode
		}{
			{native, core.AIParameterOmit},
			{custom, core.AIParameterSet},
		} {
			invocation, err := item.client.prepareInvocation(t.Context(), request, stream)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(invocation.Route.url.Path, "/gemini-3.5-flash:") ||
				invocation.Request.Report.ResolvedModel != request.Generation.Model ||
				invocation.Request.Report.EffectiveTemperature.Mode != item.mode {
				t.Fatalf("route=%s report=%#v", invocation.Route.url.Path, invocation.Request.Report)
			}
		}
	}
}

func TestGemini25FlashCutover(t *testing.T) {
	const model = "gemini-2.5-flash"
	native := NewClient("fixture", "", nil)
	custom := NewClient("fixture", "https://gemini.example/v1beta", nil)
	for _, stream := range []bool{false, true} {
		request := core.NewAIRequest("hello", "")
		request.Generation.Model = model
		request.Generation.Temperature = core.SetAIParameter(float32(0.5))
		request.Generation.ReasoningEffort = core.SetAIParameter("minimal")

		invocation, err := native.prepareInvocation(t.Context(), request, stream)
		require.NoError(t, err)
		require.Contains(t, invocation.Route.url.Path, "/"+model+":")
		require.Equal(t, model, invocation.Request.Report.ResolvedModel)
		config := preparedGenerationConfig(t, decodeGeminiPreparedBody(t, invocation.Request.Body))
		require.NotContains(t, config, "temperature")
		require.Equal(t, map[string]any{"thinkingLevel": "minimal"}, config["thinkingConfig"])

		_, err = custom.prepareInvocation(t.Context(), request, stream)
		require.ErrorIs(t, err, core.ErrAIRequestFeatureUnsupported)
		request.Generation.ReasoningEffort = core.OmitAIParameter[string]()
		invocation, err = custom.prepareInvocation(t.Context(), request, stream)
		require.NoError(t, err)
		config = preparedGenerationConfig(t, decodeGeminiPreparedBody(t, invocation.Request.Body))
		require.Equal(t, 0.5, config["temperature"])
	}
}

func TestGeminiStreamCandidateAndCompletion(t *testing.T) {
	const partial = `{"candidates":[{"index":0,"content":{"parts":[{"text":"first"}]}}]}`
	const other = `{"candidates":[{"index":1,"content":{"parts":[{"text":"other"}]},"finishReason":"MAX_TOKENS"}]}`
	const finished = `{"candidates":[{"index":1,"content":{"parts":[{"text":"ignored"}]}},{"index":0,"finishReason":"STOP"}]}`
	const trailer = `{"usageMetadata":{"totalTokenCount":9}}`
	for _, tc := range []struct {
		name         string
		events       []string
		text, finish string
		tokens       int
		err          error
	}{
		{"interleaved candidates", []string{other, partial, finished, other, trailer}, "first", "STOP", 9, nil},
		{"unfinished visible answer", []string{partial, other}, "first", "", 0, core.ErrStreamPartiallyCompleted},
		{"empty stream", nil, "", "", 0, io.ErrUnexpectedEOF},
		{"usage alone", []string{trailer}, "", "", 0, io.ErrUnexpectedEOF},
		{"usage and transport terminator", []string{trailer, "[DONE]"}, "", "", 0, io.ErrUnexpectedEOF},
		{"unspecified block and transport terminator", []string{`{"promptFeedback":{"blockReason":"BLOCK_REASON_UNSPECIFIED"}}`, "[DONE]"}, "", "", 0, io.ErrUnexpectedEOF},
		{"unfinished visible answer and transport terminator", []string{partial, "[DONE]"}, "first", "", 0, core.ErrStreamPartiallyCompleted},
		{"blocked prompt and transport terminator", []string{`{"promptFeedback":{"blockReason":"SAFETY"}}`, trailer, "[DONE]"}, "", "SAFETY", 9, nil},
		{"blocked prompt", []string{`{"promptFeedback":{"blockReason":"SAFETY"}}`, trailer}, "", "SAFETY", 9, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("fixture", "", nil)
			client.HTTPClient = &http.Client{Transport: geminiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				var body strings.Builder
				for _, event := range tc.events {
					body.WriteString("data: " + event + "\n\n")
				}
				return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(strings.NewReader(body.String()))}, nil
			})}
			req := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{Model: "gemini-2.5-flash", Extra: map[string]any{"candidateCount": 2}})
			var visible strings.Builder
			var terminals []core.StreamChunk
			result, err := client.Stream(t.Context(), req, func(chunk core.StreamChunk) error {
				visible.WriteString(chunk.Content)
				if !chunk.Delta {
					terminals = append(terminals, chunk)
				}
				return nil
			})
			if !errors.Is(err, tc.err) || visible.String() != tc.text {
				t.Fatalf("visible=%q error=%v", visible.String(), err)
			}
			if tc.err != nil && len(terminals) != 0 {
				t.Fatalf("terminal callbacks on interrupted stream: %v", terminals)
			}
			if tc.err == nil && (len(terminals) != 1 || terminals[0].FinishReason != tc.finish || terminals[0].Usage.TotalTokens != tc.tokens) {
				t.Fatalf("terminal callbacks=%v", terminals)
			}
			if tc.err == nil || tc.text != "" {
				if result.Response.Content != tc.text || result.Response.FinishReason != tc.finish || result.Response.Usage.TotalTokens != tc.tokens {
					t.Fatalf("response=%#v", result.Response)
				}
			}
		})
	}
}

func TestGeminiTypedSchemaRepresentations(t *testing.T) {
	type nativeObject map[string]any
	schema := map[string]string{"type": "string"}
	client := NewClient("fixture", "", nil)
	legacy := core.NewAIRequestFromLegacy("hello", "", &core.AIOptions{ResponseFormat: "json", Extra: map[string]any{"responseJsonSchema": schema}})
	patched := core.NewAIRequest("hello", "")
	patched.Patches = []core.AIProviderPatch{{
		Name: "typed-format", Version: "1", Selector: core.AIProviderSelector{Provider: "gemini"},
		Set: map[string]any{"/generationConfig/responseFormat": nativeObject{"text": nativeObject{"mimeType": "APPLICATION_JSON", "schema": schema}}},
	}}
	for _, req := range []*core.AIRequest{legacy, patched} {
		for _, stream := range []bool{false, true} {
			invocation, err := client.prepareInvocation(t.Context(), req, stream)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(invocation.Request.Body), `{"type":"string"}`) || invocation.Request.Report.Stable != (req == patched) {
				t.Fatalf("wire=%s stable=%t", invocation.Request.Body, invocation.Request.Report.Stable)
			}
		}
	}
	first, stable := client.RequestFingerprint(t.Context(), patched)
	require.True(t, stable)
	schema["type"] = "integer"
	sameVersion, stable := client.RequestFingerprint(t.Context(), patched)
	require.True(t, stable)
	require.Equal(t, first, sameVersion)
	patched.Patches[0].Version = "2"
	newVersion, stable := client.RequestFingerprint(t.Context(), patched)
	require.True(t, stable)
	require.NotEqual(t, first, newVersion)
}

func TestGeminiEnumSchemaPreparation(t *testing.T) {
	client := NewClient("fixture", "", nil)
	schema := map[string]any{"type": "STRING", "enum": []string{"YES", "NO"}}
	patch := core.AIProviderPatch{Name: "enum", Version: "1", Selector: core.AIProviderSelector{Provider: "gemini"}, Set: map[string]any{"/generationConfig/responseMimeType": "text/x.enum", "/generationConfig/responseSchema": schema}}
	patched := core.NewAIRequest("classify", "")
	patched.Patches = []core.AIProviderPatch{patch}
	raw := core.NewAIRequestFromLegacy("classify", "", &core.AIOptions{ResponseFormat: "text/x.enum", Extra: map[string]any{"responseSchema": schema}})
	for _, req := range []*core.AIRequest{patched, raw} {
		for _, stream := range []bool{false, true} {
			inv, err := client.prepareInvocation(t.Context(), req, stream)
			require.NoError(t, err)
			cfg := preparedGenerationConfig(t, decodeGeminiPreparedBody(t, inv.Request.Body))
			require.Equal(t, "text/x.enum", cfg["responseMimeType"])
			require.Equal(t, map[string]any{"type": "STRING", "enum": []any{"YES", "NO"}}, cfg["responseSchema"])
			require.Equal(t, req == patched, inv.Request.Report.Stable)
		}
	}
	key, stable := client.RequestFingerprint(t.Context(), patched)
	require.True(t, stable)
	patched.Patches[0].Version = "2"
	next, stable := client.RequestFingerprint(t.Context(), patched)
	require.True(t, stable)
	require.NotEqual(t, key, next)
	patch.Set["/generationConfig/responseJsonSchema"] = schema
	_, err := client.prepareInvocation(t.Context(), patched, false)
	require.Error(t, err)
	delete(patch.Set, "/generationConfig/responseSchema")
	_, err = client.prepareInvocation(t.Context(), patched, false)
	require.Error(t, err)
}
