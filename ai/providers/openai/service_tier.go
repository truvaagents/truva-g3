package openai

import (
	"errors"

	"github.com/truvaagents/truva-g3/ai/internal/openaimodel"
	"github.com/truvaagents/truva-g3/ai/providerkit/openaiwire"
	"github.com/truvaagents/truva-g3/ai/requestpolicy"
	"github.com/truvaagents/truva-g3/core"
)

// Native request policy belongs to the OpenAI adapter. Other providers can
// reuse the wire codec with their own capability and cache contracts.
type nativeDraft struct {
	*openaiwire.Draft
	chatFormat string
}

func (d *nativeDraft) PolicyFingerprintIdentity() string {
	identity := d.Draft.PolicyFingerprintIdentity()
	if identity == "" {
		return ""
	}
	if d.Info().Surface == chatCompletionsSurface {
		if d.chatFormat == "" {
			return ""
		}
		identity += ":output-format=" + d.chatFormat
	}
	if tier, ok := d.Body()["service_tier"].(string); ok && validateServiceTierValue(tier) == nil {
		identity += ":service-tier=" + tier
	}
	effort, _ := d.Get(d.effortPath())
	if value, ok := effort.(string); ok && knownReasoningEffort(value) {
		identity += ":reasoning-effort=" + value
	}
	return identity
}

// The client can serve several models. Validate the vocabulary at construction
// and the model-specific subset after per-request model and policy resolution.
func knownReasoningEffort(value string) bool {
	switch value {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

func (d *nativeDraft) effortPath() string {
	if d.Info().Surface == responsesSurface {
		return "/reasoning/effort"
	}
	return "/reasoning_effort"
}

func (d *nativeDraft) Validate() error {
	if err := d.Draft.Validate(); err != nil {
		return err
	}
	return validatePreparedServiceTier(d.Draft)
}

func supportsUltrafast(model string) bool {
	return openaimodel.IsGPT62(model) || openaimodel.MatchesFamily(model, "gpt-6.1-sol") ||
		openaimodel.MatchesFamily(model, "gpt-6-astra")
}

func validateServiceTierValue(value interface{}) error {
	if tier, ok := value.(string); ok && openaimodel.ServiceTier(tier) != "" {
		return nil
	}
	return &core.AIRequestFeatureError{ClientType: "*openai.Client", Feature: "service_tier"}
}

func validatePreparedServiceTier(draft *openaiwire.Draft) error {
	var err error
	tier, present := draft.Get("/service_tier")
	switch {
	case containsNonCanonicalKey(draft.Body(), "service_tier"):
		err = errors.New("use the canonical service_tier field")
	case draft.Info().Surface == responsesSurface && tier != "ultrafast":
		err = errors.New("the selected Responses route requires service_tier ultrafast")
	case draft.Info().Surface == chatCompletionsSurface && tier == "ultrafast":
		err = errors.New("select Ultrafast in client or legacy request options before routing")
	case present:
		err = validateServiceTierValue(tier)
		model := draft.Info().ResolvedModel
		if err == nil && tier == "flex" && (openaimodel.IsGPT62(model) || openaimodel.IsGPT63Astra(model)) {
			err = &core.AIRequestFeatureError{ClientType: "*openai.Client", Feature: "service_tier.flex"}
		}
	}
	if err != nil {
		return &requestpolicy.PolicyError{Stage: "openai-service-tier", Path: "/service_tier", Err: err}
	}
	return nil
}
