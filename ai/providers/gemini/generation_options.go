package gemini

import (
	"errors"
	"fmt"

	"github.com/truvaagents/truva-g3/ai/internal/wirevalue"
	"github.com/truvaagents/truva-g3/core"
)

func servedGeminiTier(value string) string {
	switch value {
	case "standard", "flex", "priority":
		return value
	default:
		return ""
	}
}

func geminiProcessingTier(value any) (string, error) {
	tier, ok := wirevalue.String(value)
	if !ok || (tier != "unspecified" && servedGeminiTier(tier) == "") {
		return "", fmt.Errorf("%w: gemini service_tier must be standard, flex, priority, or unspecified", core.ErrInvalidConfiguration)
	}
	return tier, nil
}

func (draft *geminiDraft) validateProcessingTier() error {
	value, exists := draft.Get("/service_tier")
	if !exists {
		return nil
	}
	tier, err := geminiProcessingTier(value)
	if err != nil {
		return err
	}
	if (tier == "flex" || tier == "priority") &&
		draft.capabilities.InputTokenLimit > 0 && !draft.capabilities.SupportsProcessingTiers {
		return fmt.Errorf("%w: gemini model %q does not support the requested service_tier", core.ErrInvalidConfiguration, draft.capabilities.ModelID)
	}
	return nil
}

func (draft *geminiDraft) validateResponseFormat() error {
	const generation = "/generationConfig"
	format, hasFormat := draft.Get(generation + "/responseFormat")
	if hasFormat {
		fields, ok := wirevalue.Object(format)
		if !ok {
			return errors.New("gemini responseFormat must be an object")
		}
		for key := range fields {
			if normalizedFieldName(key) == "text" && key != "text" {
				return errors.New("gemini responseFormat.text must use canonical spelling")
			}
		}
	}
	text, hasText := draft.Get(generation + "/responseFormat/text")
	legacyValue, hasMIME := draft.Get(generation + "/responseMimeType")
	legacyMIME, _ := wirevalue.String(legacyValue)
	legacySchema, hasLegacySchema := draft.Get(generation + "/responseSchema")
	jsonSchema, hasJSONSchema := draft.Get(generation + "/responseJsonSchema")
	if hasText {
		if hasMIME || hasLegacySchema || hasJSONSchema {
			return errors.New("gemini responseFormat.text conflicts with legacy text format fields")
		}
		config, ok := wirevalue.Object(text)
		if !ok {
			return errors.New("gemini responseFormat.text must be an object")
		}
		for key := range config {
			if normalizedFieldName(key) == "mimetype" && key != "mimeType" {
				return errors.New("gemini responseFormat.text.mimeType must use canonical spelling")
			}
			if normalizedFieldName(key) == "schema" && key != "schema" {
				return errors.New("gemini responseFormat.text.schema must use canonical spelling")
			}
		}
		mimeValue, hasMime := config["mimeType"]
		mime, _ := wirevalue.String(mimeValue)
		if hasMime && mime != "APPLICATION_JSON" && mime != "TEXT_PLAIN" && mime != "MIME_TYPE_UNSPECIFIED" {
			return errors.New("gemini responseFormat.text.mimeType is invalid")
		}
		if schema, exists := config["schema"]; exists {
			if _, ok := wirevalue.Object(schema); !ok || mime != "APPLICATION_JSON" {
				return errors.New("gemini responseFormat.text.schema requires a JSON object and APPLICATION_JSON")
			}
		}
	}
	if hasLegacySchema && hasJSONSchema {
		return errors.New("gemini responseSchema and responseJsonSchema are mutually exclusive")
	}
	if hasLegacySchema {
		if _, ok := wirevalue.Object(legacySchema); !ok || (legacyMIME != "application/json" && legacyMIME != "text/x.enum") {
			return errors.New("gemini responseSchema requires an object and responseMimeType application/json or text/x.enum")
		}
	}
	if hasJSONSchema {
		if _, ok := wirevalue.Object(jsonSchema); !ok || legacyMIME != "application/json" {
			return errors.New("gemini responseJsonSchema requires a JSON object and application/json")
		}
	}
	return nil
}
