package ai_test

import (
	"reflect"
	"testing"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/ai/requestpolicy"
)

var _ ai.ClientOption = ai.WithProvider("anthropic")

func TestPublicClientOptionCompatibility(t *testing.T) {
	integration := ai.ProviderIntegrationConfig{
		CompatibilityMode: requestpolicy.CompatibilityStrict,
	}
	if integration.CompatibilityMode != requestpolicy.CompatibilityStrict {
		t.Fatal("public integration configuration was not constructible with keyed fields")
	}

	// The explicit-effort presence field distinguishes an empty override
	// from a zero-value config inheriting its provider environment.
	var config ai.AIConfig
	ai.WithReasoningEffort("")(&config)
	if !config.ReasoningEffortSet || config.ReasoningEffort != "" {
		t.Fatal("the public option must preserve an explicit empty effort")
	}
	if fields := reflect.TypeOf(config).NumField(); fields != 20 {
		t.Fatalf("AIConfig field count = %d, want current shape of 20", fields)
	}
}
