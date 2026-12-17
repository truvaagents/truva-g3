package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/ai"
	"github.com/truvaagents/truva-g3/ai/providers"
	"github.com/truvaagents/truva-g3/ai/requestpolicy"
	"github.com/truvaagents/truva-g3/core"
)

const (
	// DefaultBaseURL is the default Anthropic API endpoint
	DefaultBaseURL = "https://api.anthropic.com/v1"
	// APIVersion is the required Anthropic API version header
	APIVersion = "2023-06-01"
)

// Client implements core.AIClient for Anthropic
type Client struct {
	*providers.BaseClient
	apiKey           string
	baseURL          string
	providerAlias    string
	defaultHeaders   map[string]string
	defaultExtra     map[string]interface{}
	defaultReasoning string
	requestPolicy    *requestpolicy.Engine
	credentialSource ai.CredentialSource
	endpointResolver ai.EndpointResolver
	requestTimeout   time.Duration
}

// NewClient creates a new Anthropic client with configuration
func NewClient(apiKey, baseURL string, logger core.Logger) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}

	base := providers.NewBaseClient(5*time.Minute, logger) // Generous request deadline; callers can override.
	base.ProviderName = "anthropic"
	// Use "default" alias so resolveModel() is always called, enabling env var overrides
	// The actual model is resolved at request-time via modelAliases["default"]
	// or TRUVAG3_ANTHROPIC_MODEL_DEFAULT env var
	base.DefaultModel = "default"
	base.DefaultMaxTokens = 1000

	return &Client{
		BaseClient:     base,
		apiKey:         apiKey,
		baseURL:        baseURL,
		providerAlias:  "anthropic",
		requestPolicy:  newRequestPolicyEngine(),
		requestTimeout: 5 * time.Minute,
	}
}

func (c *Client) observationAlias() string {
	if c.providerAlias == "" {
		return "anthropic"
	}
	return c.providerAlias
}

func (c *Client) observeError(
	ctx context.Context,
	span core.Span,
	operation string,
	fallback string,
	err error,
	duration time.Duration,
) {
	var invocationErr *integrationInvocationError
	if errors.As(err, &invocationErr) {
		switch invocationErr.stage {
		case "endpoint resolution":
			fallback = "route"
		case "credential acquisition", "credential validation":
			fallback = "credential"
		case "transport request":
			fallback = "transport"
		}
	}
	var policyErr *requestpolicy.PolicyError
	var featureErr *core.AIRequestFeatureError
	if errors.As(err, &policyErr) {
		fallback = "policy"
	} else if errors.As(err, &featureErr) {
		fallback = "invalid_request"
	}
	errorType := providers.RecordObservationError(span, err, fallback)
	c.LogErrorMetadata(ctx, providers.ErrorObservation{
		Operation:     operation,
		Provider:      "anthropic",
		ProviderAlias: c.observationAlias(),
		ErrorType:     errorType,
		Duration:      duration,
	})
}

// GenerateResponse preserves the legacy AIClient surface by adapting it to the
// request-aware path.
func (c *Client) GenerateResponse(ctx context.Context, prompt string, options *core.AIOptions) (*core.AIResponse, error) {
	result, err := c.Generate(ctx, core.NewAIRequestFromLegacy(prompt, "", options))
	if result != nil && result.Response != nil {
		return result.Response, err
	}
	return nil, err
}

// RequestFingerprint returns the stable policy-and-route identity used by
// AI-output caches. Preparation is call-local and does not acquire credentials
// or perform transport I/O.
func (c *Client) RequestFingerprint(ctx context.Context, request *core.AIRequest) (string, bool) {
	return c.requestFingerprint(ctx, request, false)
}

// StreamRequestFingerprint prepares the same policy and route as Stream without invoking the provider.
func (c *Client) StreamRequestFingerprint(ctx context.Context, request *core.AIRequest) (string, bool) {
	return c.requestFingerprint(ctx, request, true)
}

func (c *Client) requestFingerprint(ctx context.Context, request *core.AIRequest, stream bool) (string, bool) {
	invocation, err := c.prepareInvocation(ctx, request, stream)
	if err != nil || invocation == nil || invocation.Request == nil || invocation.Request.Report == nil {
		return "", false
	}
	report := invocation.Request.Report
	return report.Fingerprint, report.Stable && report.Fingerprint != ""
}

// Generate generates a response using Anthropic's native Messages API.
func (c *Client) Generate(ctx context.Context, request *core.AIRequest) (result *core.AIResult, err error) {
	started := time.Now()
	ctx, cancel := c.withRequestTimeout(ctx)
	defer cancel()
	ctx, span := c.StartSpan(ctx, "ai.generate_response")
	defer func() { c.finishProviderSpan(ctx, span, "ai_request", started, result, err) }()
	span.SetAttribute("ai.provider", "anthropic")
	span.SetAttribute("ai.provider_alias", c.observationAlias())
	if request == nil {
		return nil, errors.New("anthropic AI request is nil")
	}
	prompt := request.Prompt
	span.SetAttribute("ai.prompt_length", len(prompt))

	invocation, err := c.prepareInvocation(ctx, request, false)
	if err != nil {
		prepared := preparedFromInvocation(invocation)
		c.recordRequestPreparation(ctx, span, prepared)
		return resultWithReport(prepared, nil), err
	}
	prepared, route := invocation.Request, invocation.Route
	c.recordRequestPreparation(ctx, span, prepared)

	span.SetAttribute("ai.model", prepared.Model)
	span.SetAttribute("ai.surface", prepared.Report.Surface)
	span.SetAttribute("ai.request.route_identity", route.identity)
	if c.credentialSource == nil && c.apiKey == "" {
		return resultWithReport(prepared, nil), errors.New("anthropic API key not configured")
	}

	c.LogRequestMetadata(ctx, providers.RequestObservation{
		Provider:      "anthropic",
		ProviderAlias: c.observationAlias(),
		SemanticModel: prepared.Model,
		PromptLength:  len(prompt),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, route.url.String(), bytes.NewReader(prepared.Body))
	if err != nil {
		return resultWithReport(prepared, nil), fmt.Errorf("failed to create request: %w", err)
	}

	req.Header = prepared.Headers.Clone()

	credentialRequest := c.credentialRequest(prepared, route)
	resp, err := c.executeWithCredential(ctx, req, credentialRequest)
	if err != nil {
		return resultWithReport(prepared, nil), fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close() // Error can be safely ignored as we've read the body
	}()
	c.observeCredentialRejection(ctx, credentialRequest, resp.StatusCode)

	if resp.StatusCode != http.StatusOK {
		body, _ := providers.ReadErrorBody(resp.Body)
		apiErr := c.HandleError(resp.StatusCode, body, "Anthropic", prepared.Model)
		span.SetAttribute("http.status_code", resp.StatusCode)
		return resultWithReport(prepared, nil), apiErr
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resultWithReport(prepared, nil), fmt.Errorf("failed to read response: %w", err)
	}

	var anthropicResp AnthropicResponse
	if err := json.Unmarshal(body, &anthropicResp); err != nil {
		return resultWithReport(prepared, nil), fmt.Errorf("failed to parse response: %w", err)
	}

	var content strings.Builder
	for _, item := range anthropicResp.Content {
		if item.Type == "text" {
			content.WriteString(item.Text)
		}
	}
	if content.Len() == 0 {
		switch anthropicResp.StopReason {
		case "refusal", "max_tokens", "model_context_window_exceeded":
			// A completed refusal or limit can leave no visible answer.
		default:
			return resultWithReport(prepared, nil), errors.New("no text content in Anthropic response")
		}
	}
	response := claudeResponse(content.String(), anthropicResp.Model, anthropicResp.StopReason, anthropicResp.Usage)
	c.observeCompletedResponse(ctx, span, prepared, response, anthropicResp.Usage.Speed, started)
	return resultWithUsage(prepared, response, anthropicResp.Usage), nil
}

// StreamResponse preserves the legacy StreamingAIClient surface by adapting it
// to the request-aware path.
func (c *Client) StreamResponse(ctx context.Context, prompt string, options *core.AIOptions, callback core.StreamCallback) (*core.AIResponse, error) {
	result, err := c.Stream(ctx, core.NewAIRequestFromLegacy(prompt, "", options), callback)
	if result != nil && result.Response != nil {
		return result.Response, err
	}
	return nil, err
}

// Stream implements request-aware streaming for Anthropic's Messages API.
func (c *Client) Stream(
	ctx context.Context,
	request *core.AIRequest,
	callback core.StreamCallback,
) (result *core.AIResult, err error) {
	started := time.Now()
	ctx, cancel := c.withRequestTimeout(ctx)
	defer cancel()
	ctx, span := c.StartSpan(ctx, "ai.stream_response")
	defer func() { c.finishProviderSpan(ctx, span, "ai_stream", started, result, err) }()
	span.SetAttribute("ai.provider", "anthropic")
	span.SetAttribute("ai.provider_alias", c.observationAlias())
	span.SetAttribute("ai.streaming", true)
	if request == nil {
		return nil, errors.New("anthropic AI request is nil")
	}
	if callback == nil {
		return nil, errors.New("anthropic stream callback is nil")
	}
	prompt := request.Prompt
	span.SetAttribute("ai.prompt_length", len(prompt))

	invocation, err := c.prepareInvocation(ctx, request, true)
	if err != nil {
		prepared := preparedFromInvocation(invocation)
		c.recordRequestPreparation(ctx, span, prepared)
		return resultWithReport(prepared, nil), err
	}
	prepared, route := invocation.Request, invocation.Route
	c.recordRequestPreparation(ctx, span, prepared)

	span.SetAttribute("ai.model", prepared.Model)
	span.SetAttribute("ai.surface", prepared.Report.Surface)
	span.SetAttribute("ai.request.route_identity", route.identity)
	if c.credentialSource == nil && c.apiKey == "" {
		return resultWithReport(prepared, nil), errors.New("anthropic API key not configured")
	}

	// Log request
	c.LogRequestMetadata(ctx, providers.RequestObservation{
		Provider:      "anthropic",
		ProviderAlias: c.observationAlias(),
		SemanticModel: prepared.Model,
		PromptLength:  len(prompt),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, route.url.String(), bytes.NewReader(prepared.Body))
	if err != nil {
		return resultWithReport(prepared, nil), fmt.Errorf("failed to create request: %w", err)
	}

	req.Header = prepared.Headers.Clone()

	credentialRequest := c.credentialRequest(prepared, route)
	resp, err := c.executeWithCredential(ctx, req, credentialRequest)
	if err != nil {
		return resultWithReport(prepared, nil), fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	c.observeCredentialRejection(ctx, credentialRequest, resp.StatusCode)

	// Handle error responses
	if resp.StatusCode != http.StatusOK {
		body, _ := providers.ReadErrorBody(resp.Body)
		apiErr := c.HandleError(resp.StatusCode, body, "Anthropic", prepared.Model)
		span.SetAttribute("http.status_code", resp.StatusCode)
		return resultWithReport(prepared, nil), apiErr
	}

	reader := bufio.NewReader(resp.Body)
	var content strings.Builder
	model := prepared.Model
	var usage Usage
	var finishReason string
	chunkIndex := 0
	currentResponse := func() *core.AIResponse {
		return claudeResponse(content.String(), model, finishReason, usage)
	}
	streamFailure := func(cause error) (*core.AIResult, error) {
		if content.Len() == 0 && finishReason == "" {
			return resultWithReport(prepared, nil), cause
		}
		span.SetAttribute("ai.stream_partial", true)
		return resultWithUsage(prepared, currentResponse(), usage), errors.Join(core.ErrStreamPartiallyCompleted, cause)
	}

stream:
	for {
		if ctx.Err() != nil {
			return streamFailure(ctx.Err())
		}
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return streamFailure(fmt.Errorf("error reading Anthropic stream: %w", readErr))
		}
		line = strings.TrimSpace(line)
		data, isData := strings.CutPrefix(line, "data:")
		if !isData {
			if readErr != nil {
				return streamFailure(io.ErrUnexpectedEOF)
			}
			continue
		}

		var event struct {
			StreamEvent
			CumulativeUsage *streamUsageDelta `json:"usage"`
		}
		if decodeErr := json.Unmarshal([]byte(strings.TrimSpace(data)), &event); decodeErr != nil {
			return streamFailure(fmt.Errorf("parse Anthropic stream event: %w", decodeErr))
		}

		switch event.Type {
		case "message_start":
			if event.Message != nil {
				if event.Message.Model != "" {
					model = event.Message.Model
				}
				finishReason = event.Message.StopReason
				if event.Message.Usage != nil {
					usage = *event.Message.Usage
				}
			}
		case "content_block_delta":
			if event.Delta != nil && event.Delta.Text != "" {
				content.WriteString(event.Delta.Text)
				callbackErr := callback(core.StreamChunk{
					Content: event.Delta.Text,
					Delta:   true,
					Index:   chunkIndex,
					Model:   model,
				})
				chunkIndex++
				if callbackErr != nil {
					span.SetAttribute("ai.stream_stopped_by_callback", true)
					span.SetAttribute("ai.stream_status", "callback_stop")
					return resultWithUsage(prepared, currentResponse(), usage), callbackErr
				}
			}
		case "message_delta":
			if event.Delta != nil && event.Delta.StopReason != "" {
				finishReason = event.Delta.StopReason
			}
			mergeClaudeStreamUsage(&usage, event.CumulativeUsage)
		case "message_stop":
			break stream
		case "error":
			return streamFailure(errors.New("anthropic stream returned an error event"))
		}
		if readErr != nil {
			return streamFailure(io.ErrUnexpectedEOF)
		}
	}
	if finishReason == "" {
		return streamFailure(io.ErrUnexpectedEOF)
	}
	response := currentResponse()
	callbackErr := callback(core.StreamChunk{
		Index:        chunkIndex,
		FinishReason: finishReason,
		Model:        model,
		Usage:        &response.Usage,
	})
	if callbackErr != nil {
		span.SetAttribute("ai.stream_stopped_by_callback", true)
		span.SetAttribute("ai.stream_status", "callback_stop")
	}
	span.SetAttribute("ai.chunks_sent", chunkIndex)
	c.observeCompletedResponse(ctx, span, prepared, response, usage.Speed, started)
	return resultWithUsage(prepared, response, usage), callbackErr
}

func preparedFromInvocation(invocation *preparedInvocation) *preparedRequest {
	if invocation == nil {
		return nil
	}
	return invocation.Request
}

func (c *Client) finishProviderSpan(
	ctx context.Context,
	span core.Span,
	operation string,
	started time.Time,
	result *core.AIResult,
	err error,
) {
	defer span.End()
	duration := time.Since(started)
	span.SetAttribute("ai.duration_ms", duration.Milliseconds())
	if err != nil {
		span.SetAttribute("ai.status", "error")
		c.observeError(ctx, span, operation, "provider_client", err, duration)
		return
	}
	span.SetAttribute("ai.status", "success")
	if result == nil || result.Response == nil {
		return
	}
	span.SetAttribute("ai.prompt_tokens", result.Response.Usage.PromptTokens)
	span.SetAttribute("ai.completion_tokens", result.Response.Usage.CompletionTokens)
	span.SetAttribute("ai.total_tokens", result.Response.Usage.TotalTokens)
	span.SetAttribute("ai.response_length", len(result.Response.Content))
}

// SupportsStreaming returns true as Anthropic supports native streaming
func (c *Client) SupportsStreaming() bool {
	return true
}

func resultWithReport(prepared *preparedRequest, response *core.AIResponse) *core.AIResult {
	if response == nil && (prepared == nil || prepared.Report == nil) {
		return nil
	}
	result := &core.AIResult{Response: response}
	if prepared != nil {
		result.RequestReport = prepared.Report
	}
	return result
}

var _ core.AIRequestClient = (*Client)(nil)
var _ core.StreamingAIRequestClient = (*Client)(nil)
