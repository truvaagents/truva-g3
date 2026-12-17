package providers

import "testing"

func TestModelCapabilitiesMatchingModes(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		row         ModelCapabilities
		want        bool
	}{
		{"catch-all", "anything", ModelCapabilities{}, true},
		{"family-name", "nova", ModelCapabilities{ModelPrefix: "nova", MatchFamilyBoundary: true}, true},
		{"family-snapshot", " NOVA-FAST-2026-09-26 ", ModelCapabilities{ModelPrefix: "nova", MatchFamilyBoundary: true}, true},
		{"family-neighbor", "nova2", ModelCapabilities{ModelPrefix: "nova", MatchFamilyBoundary: true}, false},
		{"family-vendor-prefix", "vendor/nova", ModelCapabilities{ModelPrefix: "nova", MatchFamilyBoundary: true}, false},
		{"exact-case", "NOVA", ModelCapabilities{ModelPrefix: "nova", ExactModel: true}, true},
		{"exact-no-suffix", "nova-fast", ModelCapabilities{ModelPrefix: "nova", ExactModel: true}, false},
		{"exact-precedence", "nova-fast", ModelCapabilities{ModelPrefix: "nova", ExactModel: true, MatchFamilyBoundary: true}, false},
		{"legacy-prefix", "nova2", ModelCapabilities{ModelPrefix: "nova"}, true},
		{"legacy-whitespace", " nova", ModelCapabilities{ModelPrefix: "nova"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.row.matchesModel(tc.model); got != tc.want {
				t.Fatalf("matchesModel(%q) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

func TestLookupModelCapabilities_FamilyBoundaryIsOptIn(t *testing.T) {
	for _, model := range []string{"gpt-6", "gpt-6-sol", " GPT-6-LUNA ", "gpt-6-astra-2026-09-26"} {
		caps := LookupModelCapabilities("openai", model)
		if caps.ModelPrefix != "gpt-6" || !caps.MatchFamilyBoundary || caps.ReasoningStyle != "openai" {
			t.Fatalf("family row did not override catch-all for %q: %+v", model, caps)
		}
	}
	for _, model := range []string{"gpt-60", "gpt-6ish", "vendor/gpt-6-sol"} {
		if caps := LookupModelCapabilities("openai", model); caps.ModelPrefix != "" || caps.ReasoningStyle != "" {
			t.Fatalf("family row leaked to %q: %+v", model, caps)
		}
	}
	// Compatibility only: legacy prefix matches do not assert these models exist.
	for _, model := range []string{"gpt-50", "o10", "o30", "o40"} {
		caps := LookupModelCapabilities("openai", model)
		if caps.MatchFamilyBoundary || caps.ReasoningStyle != "openai" {
			t.Fatalf("legacy prefix behavior changed for %q: %+v", model, caps)
		}
	}
}

func TestLookupModelCapabilities_LongestPrefixWins(t *testing.T) {
	caps := LookupModelCapabilities("openai.groq", "gpt-oss-120b")
	if !caps.SupportsJSONMode {
		t.Fatal("expected gpt-oss groq model to support JSON mode")
	}
}

// Groq serves the gpt-oss family under the canonical OpenAI-namespaced ID
// (openai/gpt-oss-120b). The matcher uses strings.HasPrefix, so the slashed
// form does not match the bare "gpt-oss" prefix — there is a dedicated
// "openai/gpt-oss" capability row, and this test guards it against
// accidental removal (the alias map currently resolves smart/code/default
// for openai.groq to this slashed ID).
func TestLookupModelCapabilities_GroqGPTOSS_SlashedID(t *testing.T) {
	caps := LookupModelCapabilities("openai.groq", "openai/gpt-oss-120b")
	if !caps.SupportsJSONMode {
		t.Fatal("expected openai/gpt-oss-120b to support JSON mode (slashed-name capability row missing?)")
	}
	if !caps.SupportsJSONSchema {
		t.Fatal("expected openai/gpt-oss-120b to support JSON schema")
	}
	if !caps.SupportsHeaderPassthrough {
		t.Fatal("expected openai/gpt-oss-120b to support header passthrough")
	}
}

func TestLookupModelCapabilities_UnknownAliasDefaultsConservative(t *testing.T) {
	caps := LookupModelCapabilities("openai.custom", "custom-model")
	if caps.ProviderAlias != "openai.custom" {
		t.Fatalf("expected provider alias to be preserved, got %q", caps.ProviderAlias)
	}
	if caps.ReasoningStyle != "" {
		t.Fatalf("expected unknown alias reasoning style to be empty, got %q", caps.ReasoningStyle)
	}
	if caps.SupportsJSONMode {
		t.Fatal("expected unknown alias to default to conservative JSON handling")
	}
}

func TestLookupModelCapabilities_DeepSeekReasonerMatch(t *testing.T) {
	caps := LookupModelCapabilities("openai.deepseek", "deepseek-reasoner")
	if caps.ReasoningStyle != "deepseek" {
		t.Fatalf("expected deepseek reasoning style, got %q", caps.ReasoningStyle)
	}
	if !caps.SupportsJSONMode {
		t.Fatal("expected deepseek-reasoner to support JSON mode")
	}
}

func TestLookupModelCapabilities_AnthropicClaudePrefixMatch(t *testing.T) {
	caps := LookupModelCapabilities("anthropic", "claude-sonnet-4-5-20250929")
	if caps.ReasoningStyle != "anthropic" {
		t.Fatalf("expected anthropic reasoning style, got %q", caps.ReasoningStyle)
	}
}

func TestLookupModelCapabilities_NativeOpenAICatchAll(t *testing.T) {
	caps := LookupModelCapabilities("openai", "gpt-4.1-2025-04-14")
	if caps.ProviderAlias != "openai" {
		t.Fatalf("expected provider alias openai, got %q", caps.ProviderAlias)
	}
	if caps.ModelPrefix != "" {
		t.Fatalf("expected catch-all model prefix, got %q", caps.ModelPrefix)
	}
	if !caps.SupportsJSONMode {
		t.Fatal("expected native openai catch-all to support JSON mode")
	}
}

func TestLookupModelCapabilities_GeminiPrefixMatch(t *testing.T) {
	caps := LookupModelCapabilities("gemini", "gemini-2.5-pro")
	if caps.ReasoningStyle != "gemini" {
		t.Fatalf("expected gemini reasoning style, got %q", caps.ReasoningStyle)
	}
	if !caps.SupportsJSONSchema {
		t.Fatal("expected gemini to support JSON schema")
	}
}

func TestLookupModelCapabilities_CaseInsensitiveMatching(t *testing.T) {
	caps := LookupModelCapabilities("openai.deepseek", "DEEPSEEK-REASONER")
	if caps.ReasoningStyle != "deepseek" {
		t.Fatalf("expected deepseek reasoning style for case-insensitive match, got %q", caps.ReasoningStyle)
	}
}

func TestLookupModelCapabilities_OpenRouterVerifiedConcreteModel(t *testing.T) {
	caps := LookupModelCapabilities("openai.openrouter", "OPENAI/GPT-5.6-LUNA")
	if !caps.ExactModel || caps.ReasoningStyle != "openai" ||
		!caps.SupportsJSONMode || !caps.SupportsJSONSchema ||
		!caps.SupportsHeaderPassthrough {
		t.Fatalf("OpenRouter capabilities for concrete fast model = %#v", caps)
	}
}

func TestLookupModelCapabilities_OpenRouterVerifiedJSONModels(t *testing.T) {
	for _, model := range []string{"deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash-1214", "z-ai/glm-5.3-flash", "z-ai/glm-5.3"} {
		caps := LookupModelCapabilities("openai.openrouter", model)
		if !caps.ExactModel || !caps.SupportsJSONMode || caps.SupportsJSONSchema || caps.ReasoningStyle != "" {
			t.Fatalf("incorrect capability scope for %s: %+v", model, caps)
		}
		if LookupModelCapabilities("openai.openrouter", model+"-unverified").SupportsJSONMode {
			t.Fatal("exact model contract leaked to an unverified name")
		}
	}
}

func TestLookupModelCapabilities_OpenRouterSimilarAndUnverifiedModelsStayConservative(t *testing.T) {
	for _, model := range []string{
		"openrouter/auto",
		"openrouter/auto:nitro",
		"openrouter/auto-beta",
		"openrouter/auto:nitro-extra",
		"openrouter/pareto-code",
		"openrouter/free",
		"openai/gpt-5.6-sol",
	} {
		caps := LookupModelCapabilities("openai.openrouter", model)
		if caps.ExactModel || caps.ReasoningStyle != "" || caps.SupportsJSONMode || caps.SupportsJSONSchema {
			t.Fatalf("unverified OpenRouter model %q received positive capabilities: %#v", model, caps)
		}
		if !caps.SupportsHeaderPassthrough {
			t.Fatalf("OpenRouter fallback for %q must preserve header passthrough", model)
		}
	}
}
