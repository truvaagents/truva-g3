package openai

import (
	"os"
	"testing"
)

func TestResolveModel(t *testing.T) {
	tests := []struct {
		name          string
		providerAlias string
		model         string
		expected      string
	}{
		// Vanilla OpenAI - Sol 6.1 default and Luna 6 fast tier.
		{"openai default", "openai", "default", "gpt-6.1-sol"},
		{"openai fast", "openai", "fast", "gpt-6-luna"},
		{"openai smart", "openai", "smart", "gpt-5.6-sol"},
		{"openai premium", "openai", "premium", "gpt-5.6-sol"},
		{"openai code", "openai", "code", "gpt-5.6-sol"},
		{"openai vision", "openai", "vision", "gpt-4.1"},
		{"openai pass-through", "openai", "gpt-4.1-nano", "gpt-4.1-nano"},

		// Empty provider alias defaults to openai
		{"empty alias fast", "", "fast", "gpt-6-luna"},
		{"empty alias smart", "", "smart", "gpt-5.6-sol"},

		// DeepSeek - V3.2 family
		{"deepseek fast", "openai.deepseek", "fast", "deepseek-chat"},
		{"deepseek smart", "openai.deepseek", "smart", "deepseek-reasoner"},
		{"deepseek code", "openai.deepseek", "code", "deepseek-chat"},
		{"deepseek pass-through", "openai.deepseek", "deepseek-v3.2", "deepseek-v3.2"},

		// Groq - gpt-oss family (smart/code/default) + Llama for fast
		{"groq fast", "openai.groq", "fast", "llama-3.1-8b-instant"},
		{"groq smart", "openai.groq", "smart", "openai/gpt-oss-120b"},
		{"groq code", "openai.groq", "code", "openai/gpt-oss-120b"},
		{"groq default", "openai.groq", "default", "openai/gpt-oss-120b"},

		// Together - current serverless recommendations
		{"together fast", "openai.together", "fast", "google/gemma-4-31B-it"},
		{"together smart", "openai.together", "smart", "moonshotai/Kimi-K3"},
		{"together code", "openai.together", "code", "moonshotai/Kimi-K3"},
		{"together default", "openai.together", "default", "deepseek-ai/DeepSeek-V4-Flash-0731"},

		// OpenRouter - concrete default/smart aliases and router pass-through
		{"openrouter default", "openai.openrouter", "default", "deepseek/deepseek-v4.1-flash-1214"},
		{"openrouter smart", "openai.openrouter", "smart", "z-ai/glm-5.3"},
		{"openrouter fast", "openai.openrouter", "fast", "openai/gpt-6-luna"},
		{"openrouter code", "openai.openrouter", "code", "openrouter/pareto-code"},
		{"openrouter auto pass-through", "openai.openrouter", "openrouter/auto", "openrouter/auto"},
		{"openrouter concrete pass-through", "openai.openrouter", "openai/gpt-5.6-sol", "openai/gpt-5.6-sol"},
		{"openrouter free variant pass-through", "openai.openrouter", "liquid/lfm-2.5-2.6b:free", "liquid/lfm-2.5-2.6b:free"},

		// xAI - Grok 2/3 family
		{"xai fast", "openai.xai", "fast", "grok-2"},
		{"xai smart", "openai.xai", "smart", "grok-3-beta"},
		{"xai code", "openai.xai", "code", "grok-3-mini-beta"},
		{"xai vision", "openai.xai", "vision", "grok-2-vision-latest"},

		// Qwen - Alibaba models
		{"qwen fast", "openai.qwen", "fast", "qwen-turbo"},
		{"qwen smart", "openai.qwen", "smart", "qwen-max"},
		{"qwen code", "openai.qwen", "code", "qwen3-coder-plus"},

		// Ollama - Local models
		{"ollama fast", "openai.ollama", "fast", "llama3.2:1b"},
		{"ollama smart", "openai.ollama", "smart", "llama3.2"},
		{"ollama code", "openai.ollama", "code", "codellama"},
		{"ollama default", "openai.ollama", "default", "llama3.2"},

		// Unknown provider - pass-through
		{"unknown provider", "openai.unknown", "smart", "smart"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ResolveModel(tt.providerAlias, tt.model)
			if result != tt.expected {
				t.Errorf("ResolveModel(%q, %q) = %q, want %q",
					tt.providerAlias, tt.model, result, tt.expected)
			}
		})
	}
}

func TestResolveModelEnvOverride(t *testing.T) {
	tests := []struct {
		name          string
		providerAlias string
		model         string
		envKey        string
		envValue      string
		expected      string
	}{
		{
			name:          "OpenAI env override",
			providerAlias: "openai",
			model:         "smart",
			envKey:        "TRUVAG3_OPENAI_MODEL_SMART",
			envValue:      "gpt-4-turbo",
			expected:      "gpt-4-turbo",
		},
		{
			name:          "DeepSeek env override",
			providerAlias: "openai.deepseek",
			model:         "code",
			envKey:        "TRUVAG3_DEEPSEEK_MODEL_CODE",
			envValue:      "deepseek-coder-v2",
			expected:      "deepseek-coder-v2",
		},
		{
			name:          "Groq env override",
			providerAlias: "openai.groq",
			model:         "fast",
			envKey:        "TRUVAG3_GROQ_MODEL_FAST",
			envValue:      "llama-3.2-90b",
			expected:      "llama-3.2-90b",
		},
		{
			name:          "OpenRouter env override",
			providerAlias: "openai.openrouter",
			model:         "default",
			envKey:        "TRUVAG3_OPENROUTER_MODEL_DEFAULT",
			envValue:      "openai/gpt-5.6-sol",
			expected:      "openai/gpt-5.6-sol",
		},
		{
			name:          "xAI env override",
			providerAlias: "openai.xai",
			model:         "smart",
			envKey:        "TRUVAG3_XAI_MODEL_SMART",
			envValue:      "grok-3",
			expected:      "grok-3",
		},
		{
			name:          "Custom alias via env",
			providerAlias: "openai",
			model:         "experimental",
			envKey:        "TRUVAG3_OPENAI_MODEL_EXPERIMENTAL",
			envValue:      "gpt-5-preview",
			expected:      "gpt-5-preview",
		},
		{
			name:          "Ollama env override",
			providerAlias: "openai.ollama",
			model:         "default",
			envKey:        "TRUVAG3_OLLAMA_MODEL_DEFAULT",
			envValue:      "mistral:7b",
			expected:      "mistral:7b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Setenv(tt.envKey, tt.envValue)
			defer os.Unsetenv(tt.envKey)

			result := ResolveModel(tt.providerAlias, tt.model)
			if result != tt.expected {
				t.Errorf("ResolveModel(%q, %q) with env = %q, want %q",
					tt.providerAlias, tt.model, result, tt.expected)
			}
		})
	}
}

func TestResolveModelEnvOverrideTakesPriority(t *testing.T) {
	// Set env var override - should override the hardcoded alias
	os.Setenv("TRUVAG3_OPENAI_MODEL_FAST", "gpt-4-turbo")
	defer os.Unsetenv("TRUVAG3_OPENAI_MODEL_FAST")

	result := ResolveModel("openai", "fast")
	expected := "gpt-4-turbo"
	if result != expected {
		t.Errorf("env override should take priority over hardcoded alias: got %q, want %q", result, expected)
	}
}

func TestResolveModelPreservesMutableModelAliasesCompatibility(t *testing.T) {
	original := ModelAliases["openai"]["smart"]
	t.Cleanup(func() { ModelAliases["openai"]["smart"] = original })
	ModelAliases["openai"]["smart"] = "runtime-model"
	if got := ResolveModel("openai", "smart"); got != "runtime-model" {
		t.Fatalf("ResolveModel runtime alias = %q", got)
	}
}
