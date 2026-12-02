package openai

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/truvaagents/truva-g3/ai/internal/openaimodel"
	"github.com/truvaagents/truva-g3/ai/requestpolicy"
	"github.com/truvaagents/truva-g3/core"
)

// Model-specific API restrictions belong to the native provider, not every
// endpoint that happens to speak the OpenAI wire protocol. Validate after
// application policy so developers can repair inherited native parameters.
type gpt6Draft struct {
	*nativeDraft
}

func (d *gpt6Draft) PolicyFingerprintIdentity() string {
	identity := d.nativeDraft.PolicyFingerprintIdentity()
	if identity == "" {
		return ""
	}
	if d.Info().Surface == responsesSurface {
		return identity + "|gpt6-responses-v1"
	}
	return identity + "|gpt6-chat-v1"
}

func (d *gpt6Draft) Validate() error {
	if err := d.nativeDraft.Validate(); err != nil {
		return err
	}
	for _, name := range []string{"reasoning_effort", "temperature", "top_p", "top_logprobs", "logprobs", "tools", "tool_choice", "functions", "function_call"} {
		if containsNonCanonicalKey(d.Body(), name) {
			return d.parameterError(name, "use the canonical lowercase field name")
		}
	}
	effort := ""
	effortPath := d.effortPath()
	if value, present := d.Get(effortPath); present {
		var ok bool
		effort, ok = value.(string)
		if !ok || !validGPT6Effort(d.Info().ResolvedModel, effort) {
			return d.parameterError(effortPath[1:], "select a reasoning effort supported by the model")
		}
	}
	if effort != "none" {
		for _, name := range []string{"temperature", "top_p", "top_logprobs", "logprobs"} {
			if _, present := d.Get("/" + name); present {
				return d.parameterError(name, "remove sampling/logprob controls when reasoning is active")
			}
		}
	}
	if d.Info().Surface == responsesSurface && openaimodel.IsGPT62(d.Info().ResolvedModel) {
		if err := d.validateResponsesInclude(); err != nil {
			return err
		}
	}
	if d.Info().Surface == responsesSurface || effort != "none" || openaimodel.MatchesFamily(d.Info().ResolvedModel, "gpt-6.1-terra") {
		for _, name := range []string{"tools", "tool_choice", "functions", "function_call"} {
			if _, present := d.Get("/" + name); present {
				return d.parameterError(name, "this request profile cannot run native tools")
			}
		}
	}
	return nil
}

func (d *gpt6Draft) validateResponsesInclude() error {
	if containsNonCanonicalKey(d.Body(), "include") {
		return d.parameterError("include", "use the canonical lowercase field name")
	}
	value, exists := d.Get("/include")
	if !exists {
		return nil
	}
	// Extras and policy patches can carry typed slices, arrays or JSON values.
	// Check the same representation that the request encoder sends.
	raw, err := json.Marshal(value)
	var fields []string
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		return d.parameterError("include", "supply an array of Responses include values or null")
	}
	if slices.Contains(fields, "message.output_text.logprobs") {
		return d.parameterError("include", "remove message.output_text.logprobs for GPT-6.2")
	}
	return nil
}

func validGPT6Effort(model, effort string) bool {
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
		return true
	case "none":
		return openaimodel.SupportsGPT6NoReasoning(model)
	default:
		return false
	}
}

func (d *gpt6Draft) parameterError(name, guidance string) error {
	stage, feature := "gpt6-chat-contract", "gpt6.chat_completions."
	if d.Info().Surface == responsesSurface {
		stage, feature = "gpt6-responses-contract", "gpt6.responses."
	}
	return &requestpolicy.PolicyError{
		Stage: stage,
		Path:  "/" + name,
		Err: fmt.Errorf("%s: %w", guidance, &core.AIRequestFeatureError{
			ClientType: "*openai.Client",
			Feature:    feature + name,
		}),
	}
}
