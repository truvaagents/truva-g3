package anthropic

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/truvaagents/truva-g3/ai/internal/wirevalue"
	"github.com/truvaagents/truva-g3/core"
)

type anthropicOutputConfig struct {
	value                  interface{}
	exists                 bool
	portableEffort         bool
	portableFormat         string
	conflictingEffort      bool
	unversionedSchema      bool
	omittedInheritedEffort bool
}

func resolveOutputConfig(
	model, defaultEffort string,
	clientExtras map[string]interface{},
	options *core.AIOptions,
	generation core.AIGenerationOptions,
) (anthropicOutputConfig, error) {
	config := anthropicOutputConfig{portableFormat: options.ResponseFormat}
	switch generation.ResponseFormat.Mode {
	case core.AIParameterSet:
		config.portableFormat = generation.ResponseFormat.Value
	case core.AIParameterOmit:
		config.portableFormat = ""
	}

	clientValue, clientExists := clientExtras["output_config"]
	callValue, callExists := options.Extra["output_config"]
	clientFields, _ := wirevalue.Object(clientValue)
	callFields, callIsObject := wirevalue.Object(callValue)
	config.value, config.exists = clientValue, clientExists
	if callExists {
		config.value, config.exists = callValue, true
		if callIsObject {
			fields := make(map[string]any, len(clientFields)+len(callFields))
			maps.Copy(fields, clientFields)
			maps.Copy(fields, callFields)
			config.value = fields
		}
	}
	fields, _ := wirevalue.Object(config.value)
	_, hasFormat := fields["format"]
	// Custom endpoints can send opaque native extras with unknown schema semantics.
	opaque := config.exists && fields == nil && config.value != nil
	config.unversionedSchema = hasFormat || opaque

	// Explicit portable call options override inherited native fields.
	// Per-call native effort overrides a portable client default.
	// Resolve an explicit blank before applying policy.
	effort := defaultEffort
	_, hasNativeCallEffort := callFields["effort"]
	_, hasNativeEffort := fields["effort"]
	usePortable := effort != "" && !hasNativeEffort
	if options.ReasoningEffort != "" {
		effort, usePortable = options.ReasoningEffort, true
	}
	if generation.ReasoningEffort.Mode == core.AIParameterSet {
		effort, usePortable = generation.ReasoningEffort.Value, true
	}
	if generation.ReasoningEffort.Mode == core.AIParameterOmit || !usePortable {
		return config, nil
	}
	if isHaiku45(model) && generation.ReasoningEffort.Mode == core.AIParameterInherit && options.ReasoningEffort == "" {
		config.omittedInheritedEffort = true
		return config, nil
	}
	if opaque {
		return config, fmt.Errorf("%w: anthropic output_config must be an object to set portable effort", core.ErrInvalidConfiguration)
	}
	if fields == nil {
		fields = make(map[string]interface{})
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		delete(fields, "effort")
	} else {
		callEffort, _ := wirevalue.String(callFields["effort"])
		config.conflictingEffort = hasNativeCallEffort && callEffort != effort
		config.portableEffort = true
		fields["effort"] = effort
	}
	config.value, config.exists = fields, len(fields) > 0
	return config, nil
}

func (d *anthropicDraft) validateOutputConfig() error {
	if d.output.conflictingEffort {
		return errors.New("anthropic portable effort conflicts with explicit output_config.effort")
	}
	capabilities, known := claudeGenerationCapabilities[d.profile.semanticModel]
	value, exists := d.Get("/output_config")
	fields, isObject := wirevalue.Object(value)
	if exists && !isObject && !d.profile.custom {
		return errors.New("anthropic output_config must be an object")
	}
	effort, hasEffort := fields["effort"]
	level, _ := wirevalue.String(effort)
	if hasEffort && !d.profile.allowsEffort(level, d.output.portableEffort) {
		return &core.AIRequestFeatureError{ClientType: "*anthropic.Client", Feature: "generation.reasoning_effort"}
	}
	if thinking, exists := d.Get("/thinking/type"); exists && known && !d.profile.custom {
		mode, _ := wirevalue.String(thinking)
		if !capabilities.allowsThinkingMode(mode, level) {
			return errors.New("anthropic thinking.type is incompatible with the selected model and effort")
		}
	}
	format, hasFormat := fields["format"]
	if d.output.portableFormat != "" && (d.output.portableFormat != "json" || !isClaudeJSONSchema(format)) {
		return &core.AIRequestFeatureError{ClientType: "*anthropic.Client", Feature: "generation.response_format"}
	}
	if hasFormat && !d.profile.custom && !isClaudeJSONSchema(format) {
		return errors.New("anthropic output_config.format requires type json_schema and a schema object")
	}
	speed, _ := d.Get("/speed")
	if value, _ := wirevalue.String(speed); value == "fast" && !d.profile.custom {
		if known && !capabilities.fast {
			return fmt.Errorf("%w: anthropic Fast mode is unavailable for %s", core.ErrInvalidConfiguration, d.profile.semanticModel)
		}
		if d.profile.modelField == modelInRoute && d.profile.semanticModel == "claude-opus-5-5" {
			return fmt.Errorf("%w: anthropic Fast mode is unavailable for Opus 5.5 on Vertex", core.ErrInvalidConfiguration)
		}
		tier, _ := d.Get("/service_tier")
		if value, _ := wirevalue.String(tier); value == "priority" {
			return fmt.Errorf("%w: anthropic Fast mode is incompatible with Priority Tier", core.ErrInvalidConfiguration)
		}
	}
	return nil
}

func isClaudeJSONSchema(format interface{}) bool {
	fields, ok := wirevalue.Object(format)
	formatType, _ := wirevalue.String(fields["type"])
	if !ok || formatType != "json_schema" {
		return false
	}
	schema, ok := wirevalue.Object(fields["schema"])
	return ok && len(schema) > 0
}
