package anthropic

import (
	"context"
	"time"

	"github.com/truvaagents/truva-g3/ai/providers"
	"github.com/truvaagents/truva-g3/core"
)

func servedClaudeSpeed(value string) string {
	if value == "standard" || value == "fast" {
		return value
	}
	return ""
}

func servedClaudeTier(value string) string {
	switch value {
	case "standard", "priority", "batch":
		return value
	default:
		return ""
	}
}

func claudeResponse(content, model, finish string, usage Usage) *core.AIResponse {
	inputTokens := usage.InputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens
	response := &core.AIResponse{
		Content: content, Model: model, Provider: "anthropic",
		FinishReason: finish, ServiceTier: servedClaudeTier(usage.ServiceTier),
		Usage: core.TokenUsage{
			PromptTokens:     inputTokens,
			CompletionTokens: usage.OutputTokens,
			TotalTokens:      inputTokens + usage.OutputTokens,
		},
	}
	if content != "" {
		response.ContentSource = core.AIContentSourceFinal
	}
	return response
}

func resultWithUsage(prepared *preparedRequest, response *core.AIResponse, usage Usage) *core.AIResult {
	result := resultWithReport(prepared, response)
	if usage.CacheReadInputTokens != 0 || usage.OutputDetails != nil {
		result.UsageDetails = &core.AIUsageDetails{CachedInputTokens: int64(usage.CacheReadInputTokens)}
		if usage.OutputDetails != nil {
			result.UsageDetails.ReasoningTokens = usage.OutputDetails.ThinkingTokens
		}
	}
	return result
}

// A message_delta may omit a cumulative counter or explicitly report zero.
type streamUsageDelta struct {
	InputTokens              *int                `json:"input_tokens"`
	CacheCreationInputTokens *int                `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int                `json:"cache_read_input_tokens"`
	OutputTokens             *int                `json:"output_tokens"`
	ServiceTier              string              `json:"service_tier"`
	Speed                    string              `json:"speed"`
	OutputDetails            *OutputTokenDetails `json:"output_tokens_details"`
}

func mergeClaudeStreamUsage(usage *Usage, update *streamUsageDelta) {
	if update == nil {
		return
	}
	if update.InputTokens != nil {
		usage.InputTokens = *update.InputTokens
	}
	if update.CacheCreationInputTokens != nil {
		usage.CacheCreationInputTokens = *update.CacheCreationInputTokens
	}
	if update.CacheReadInputTokens != nil {
		usage.CacheReadInputTokens = *update.CacheReadInputTokens
	}
	if update.OutputTokens != nil {
		usage.OutputTokens = *update.OutputTokens
	}
	if speed := servedClaudeSpeed(update.Speed); speed != "" {
		usage.Speed = speed
	}
	if tier := servedClaudeTier(update.ServiceTier); tier != "" {
		usage.ServiceTier = tier
	}
	if update.OutputDetails != nil {
		usage.OutputDetails = update.OutputDetails
	}
}

func (c *Client) observeCompletedResponse(
	ctx context.Context,
	span core.Span,
	prepared *preparedRequest,
	response *core.AIResponse,
	reportedSpeed string,
	started time.Time,
) {
	speed := servedClaudeSpeed(reportedSpeed)
	if speed != "" {
		span.SetAttribute("ai.speed", speed)
	}
	if response.ServiceTier != "" {
		span.SetAttribute("ai.service_tier", response.ServiceTier)
	}
	c.LogResponseMetadata(ctx, providers.ResponseObservation{
		Provider:      "anthropic",
		ProviderAlias: c.observationAlias(),
		SemanticModel: prepared.Model,
		ServiceTier:   response.ServiceTier,
		Speed:         speed,
		Usage:         response.Usage,
		Duration:      time.Since(started),
	})
}
