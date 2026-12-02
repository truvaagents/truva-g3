package gemini

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/truvaagents/truva-g3/core"
)

const maxGeminiResponseBytes = 16 << 20

type decodedResponse struct {
	Response     *core.AIResponse
	UsageDetails *core.AIUsageDetails
}

type decodedStreamEvent struct {
	Text         string
	FinishReason string
	Usage        *streamUsageMetadata
	ModelVersion string
}

type promptFeedback struct {
	BlockReason string `json:"blockReason"`
}

func (feedback promptFeedback) blockReason() string {
	if feedback.BlockReason == "BLOCK_REASON_UNSPECIFIED" {
		return ""
	}
	return feedback.BlockReason
}

type profileStreamDecoder interface {
	Next(context.Context) (decodedStreamEvent, error)
}

type normalizedUsage struct {
	Input       int
	Output      int
	Total       int
	CachedInput int
	Reasoning   int
	ServiceTier string
}

func normalizedUsageFromGemini(usage UsageMetadata) normalizedUsage {
	return normalizedUsage{
		Input:       usage.PromptTokenCount,
		Output:      usage.CandidatesTokenCount,
		Total:       usage.TotalTokenCount,
		CachedInput: usage.CachedContentTokenCount,
		Reasoning:   usage.ThoughtsTokenCount,
		ServiceTier: servedGeminiTier(usage.ServiceTier),
	}
}

func (usage normalizedUsage) coreUsage() (core.TokenUsage, *core.AIUsageDetails) {
	return core.TokenUsage{
		PromptTokens:     usage.Input,
		CompletionTokens: usage.Output,
		TotalTokens:      usage.Total,
	}, &core.AIUsageDetails{
		CachedInputTokens: int64(usage.CachedInput),
		ReasoningTokens:   int64(usage.Reasoning),
	}
}

func (profile wireProfile) decodeBuffered(body io.Reader, requestedModel string) (*decodedResponse, error) {
	if profile != selectedWireProfile {
		return nil, errors.New("unsupported Gemini wire profile")
	}
	limited := io.LimitReader(body, maxGeminiResponseBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read Gemini response: %w", err)
	}
	if len(data) > maxGeminiResponseBytes {
		return nil, errors.New("gemini response exceeds the supported size")
	}
	var response struct {
		GeminiResponse
		PromptFeedback promptFeedback `json:"promptFeedback"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("decode Gemini response: %w", err)
	}
	var content strings.Builder
	finishReason := response.PromptFeedback.blockReason()
	if len(response.Candidates) == 0 {
		if finishReason == "" {
			return nil, errors.New("no candidates in Gemini response")
		}
	} else {
		candidate := response.Candidates[0]
		finishReason = candidate.FinishReason
		for _, part := range candidate.Content.Parts {
			if !part.Thought {
				content.WriteString(part.Text)
			}
		}
		if content.Len() == 0 && (finishReason == "" || finishReason == "STOP") {
			return nil, errors.New("no text content in Gemini response")
		}
	}
	model := response.ModelVersion
	if model == "" {
		model = requestedModel
	}
	usage := normalizedUsageFromGemini(response.UsageMetadata)
	tokens, details := usage.coreUsage()
	return &decodedResponse{
		Response: &core.AIResponse{
			Content:       content.String(),
			ContentSource: geminiContentSource(content.Len()),
			FinishReason:  finishReason,
			ServiceTier:   usage.ServiceTier,
			Model:         model,
			Provider:      "gemini",
			Usage:         tokens,
		},
		UsageDetails: details,
	}, nil
}

type generateContentStreamDecoder struct {
	scanner   *bufio.Scanner
	completed bool
}

func (profile wireProfile) newStreamDecoder(body io.Reader) (profileStreamDecoder, error) {
	if profile != selectedWireProfile {
		return nil, errors.New("unsupported Gemini wire profile")
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), maxGeminiResponseBytes)
	return &generateContentStreamDecoder{scanner: scanner}, nil
}

func (decoder *generateContentStreamDecoder) Next(ctx context.Context) (decodedStreamEvent, error) {
	for {
		select {
		case <-ctx.Done():
			return decodedStreamEvent{}, ctx.Err()
		default:
		}

		if !decoder.scanner.Scan() {
			if err := decoder.scanner.Err(); err != nil {
				return decodedStreamEvent{}, fmt.Errorf("read Gemini stream: %w", err)
			}
			break
		}
		line := strings.TrimSpace(decoder.scanner.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		if len(data) > maxGeminiResponseBytes {
			return decodedStreamEvent{}, errors.New("gemini stream event exceeds the supported size")
		}
		var chunk struct {
			Candidates     []StreamCandidate    `json:"candidates"`
			Usage          *streamUsageMetadata `json:"usageMetadata"`
			ModelVersion   string               `json:"modelVersion"`
			PromptFeedback promptFeedback       `json:"promptFeedback"`
		}
		if decodeErr := json.Unmarshal([]byte(data), &chunk); decodeErr != nil {
			return decodedStreamEvent{}, fmt.Errorf("decode Gemini stream event: %w", decodeErr)
		}
		event := decodedStreamEvent{Usage: chunk.Usage, ModelVersion: chunk.ModelVersion}
		// Even after the selected candidate finishes, the request can report usage.
		if decoder.completed {
			return event, nil
		}
		if reason := chunk.PromptFeedback.blockReason(); len(chunk.Candidates) == 0 && reason != "" {
			event.FinishReason = reason
			decoder.completed = true
			return event, nil
		}
		for _, candidate := range chunk.Candidates {
			if candidate.Index != 0 {
				continue
			}
			for _, part := range candidate.Content.Parts {
				if !part.Thought {
					event.Text += part.Text
				}
			}
			if candidate.FinishReason != "" && candidate.FinishReason != "FINISH_REASON_UNSPECIFIED" {
				event.FinishReason = candidate.FinishReason
				decoder.completed = true
			}
			break
		}
		return event, nil
	}
	if !decoder.completed {
		return decodedStreamEvent{}, io.ErrUnexpectedEOF
	}
	return decodedStreamEvent{}, io.EOF
}

type streamUsageMetadata struct {
	Input       *int   `json:"promptTokenCount"`
	Output      *int   `json:"candidatesTokenCount"`
	Total       *int   `json:"totalTokenCount"`
	CachedInput *int   `json:"cachedContentTokenCount"`
	Reasoning   *int   `json:"thoughtsTokenCount"`
	ServiceTier string `json:"serviceTier"`
}

func (usage *normalizedUsage) mergeStreamUsage(event *streamUsageMetadata) {
	if event == nil {
		return
	}
	for _, count := range []struct {
		current  *int
		reported *int
	}{
		{&usage.Input, event.Input},
		{&usage.Output, event.Output},
		{&usage.Total, event.Total},
		{&usage.CachedInput, event.CachedInput},
		{&usage.Reasoning, event.Reasoning},
	} {
		if count.reported != nil {
			*count.current = *count.reported
		}
	}
	if tier := servedGeminiTier(event.ServiceTier); tier != "" {
		usage.ServiceTier = tier
	}
}

func geminiContentSource(length int) core.AIContentSource {
	if length > 0 {
		return core.AIContentSourceFinal
	}
	return ""
}
