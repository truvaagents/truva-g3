package anthropic

type claudeCapabilities struct {
	fast            bool // Direct Messages. Vertex additionally excludes Opus 5.5.
	defaultEffort   string
	thinkingOptOut  string
	maxOptOutEffort string
}

// Exact IDs published for both first-party Messages and Google-managed Vertex.
// See the Claude effort, thinking compatibility, and Google-managed Claude guides.
var claudeGenerationCapabilities = map[string]claudeCapabilities{
	"claude-fable-5":    {defaultEffort: "high"},
	"claude-fable-5-2":  {defaultEffort: "high", fast: true},
	"claude-opus-5-5":   {defaultEffort: "medium", fast: true},
	"claude-sonnet-5":   {defaultEffort: "high", thinkingOptOut: "disabled", maxOptOutEffort: "max"},
	"claude-sonnet-5-5": {defaultEffort: "high", thinkingOptOut: "between_tools", maxOptOutEffort: "high"},
	"claude-haiku-5-5":  {defaultEffort: "medium", thinkingOptOut: "disabled", maxOptOutEffort: "high"},
}

func knownClaudeEffort(value string) bool {
	switch value {
	case "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

func isHaiku45(model string) bool {
	return model == "claude-haiku-4-5" || model == "claude-haiku-4-5-20251001"
}

// Anthropic documents these effort levels for direct Messages and Google-managed
// Vertex. Thinking modes and Fast eligibility have independent contracts.
func (profile requestProfile) allowsEffort(level string, portable bool) bool {
	if !profile.custom {
		switch profile.semanticModel {
		case "claude-fable-5-1", "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7",
			"claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2":
			return knownClaudeEffort(level)
		case "claude-opus-4-6", "claude-sonnet-4-6", "claude-mythos-preview":
			return level != "xhigh" && knownClaudeEffort(level)
		case "claude-opus-4-5", "claude-opus-4-5-20251101":
			return level == "low" || level == "medium" || level == "high"
		}
	}
	if isHaiku45(profile.semanticModel) && !profile.custom {
		return false
	}
	_, reviewed := claudeGenerationCapabilities[profile.semanticModel]
	if !portable && (profile.custom || !reviewed) {
		return true // Preserve native extras on custom and unreviewed routes.
	}
	return reviewed && knownClaudeEffort(level)
}

func (capabilities claudeCapabilities) allowsThinkingMode(mode, effort string) bool {
	if mode == "adaptive" {
		return true
	}
	if mode == "" || mode != capabilities.thinkingOptOut {
		return false
	}
	if effort == "" {
		effort = capabilities.defaultEffort
	}
	return capabilities.maxOptOutEffort == "max" || (effort != "xhigh" && effort != "max")
}
