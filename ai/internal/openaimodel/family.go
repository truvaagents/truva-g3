// Package openaimodel holds side-effect-free OpenAI model-family recognition
// shared by capability metadata and wire-profile selection.
package openaimodel

import (
	"strings"

	"github.com/truvaagents/truva-g3/ai/internal/wirevalue"
)

// OutputFormatIdentity returns the bounded wire format used for cache identity.
// Schemas and opaque encodings need a versioned policy to identify their semantics.
func OutputFormatIdentity(value any, present bool) string {
	if !present {
		return "text"
	}
	fields, ok := wirevalue.Object(value)
	if !ok || len(fields) != 1 {
		return ""
	}
	format, _ := wirevalue.String(fields["type"])
	switch format {
	case "text", "json_object":
		return format
	default:
		return ""
	}
}

// ServiceTier returns a recognized processing tier safe to expose in telemetry.
func ServiceTier(value string) string {
	switch value {
	case "auto", "default", "fast", "priority", "flex", "scale", "ultrafast":
		return value
	default:
		return ""
	}
}

// IsGPT6 recognizes the GPT-6 family, including hyphen-suffixed variants and
// snapshots, without matching unrelated names such as gpt-60 or vendor/gpt-6-sol.
// This wire-profile classification does not certify a variant's availability.
func IsGPT6(model string) bool {
	return MatchesFamily(model, "gpt-6") || MatchesFamily(model, "gpt-6.1-sol") ||
		MatchesFamily(model, "gpt-6.1-terra") || IsGPT62(model) || IsGPT63Astra(model)
}

// IsGPT62 identifies the reviewed GPT-6.2 model families.
func IsGPT62(model string) bool {
	return MatchesFamily(model, "gpt-6.2-sol") || MatchesFamily(model, "gpt-6.2-astra")
}

// IsGPT63Astra keeps Astra's tier restrictions separate from GPT-6.2.
func IsGPT63Astra(model string) bool {
	return MatchesFamily(model, "gpt-6.3-astra")
}

// SupportsGPT6NoReasoning identifies GPT-6 variants documented to accept none.
// Unrecognized variants inherit only the common active-reasoning contract.
func SupportsGPT6NoReasoning(model string) bool {
	return MatchesFamily(model, "gpt-6-sol") || MatchesFamily(model, "gpt-6-luna") ||
		MatchesFamily(model, "gpt-6.1-terra")
}

// MatchesFamily matches a name exactly or at a hyphen-delimited family boundary.
// Names are case-insensitive and surrounding whitespace is ignored. An empty
// family never matches; capability-table catch-all rows are handled separately.
func MatchesFamily(model, family string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	family = strings.ToLower(strings.TrimSpace(family))
	if family == "" {
		return false
	}
	return normalized == family || strings.HasPrefix(normalized, family+"-")
}
