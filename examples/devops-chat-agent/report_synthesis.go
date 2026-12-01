package main

import (
	"context"
	"errors"

	"github.com/truvaagents/truva-g3/core"
)

// Planning and ordinary synthesis use the configured client. Only the typed
// synthesis operation can consume a report prepared from this request's receipts.
type reportSynthesisClient struct{ core.AIClient }

func (c reportSynthesisClient) RequestFingerprint(ctx context.Context, r *core.AIRequest) (string, bool) {
	if candidate, _ := reviewSynthesisCandidate(ctx, r); candidate {
		return "", false
	}
	if localReport(ctx, r) != nil || mixedReportRequest(ctx, r) != r {
		return "", false
	}
	if fp, ok := c.AIClient.(core.AIRequestFingerprinter); ok {
		return fp.RequestFingerprint(ctx, r)
	}
	return "", false
}

func localReport(ctx context.Context, r *core.AIRequest) *core.AIResult {
	state, _ := ctx.Value(securityReportContextKey{}).(*securityReportDelivery)
	if r == nil || r.Purpose != "synthesis" || state == nil || !state.hold.Load() || state.mixed || state.text == "" {
		return nil
	}
	return &core.AIResult{Response: &core.AIResponse{Content: state.text, Provider: "local", Model: "verified-report", FinishReason: "stop"},
		RequestReport: &core.AIRequestReport{Provider: "local", ResolvedModel: "verified-report", Purpose: "synthesis", Surface: "local_renderer"}}
}

func (c reportSynthesisClient) Generate(ctx context.Context, r *core.AIRequest) (*core.AIResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if candidate, err := reviewSynthesisCandidate(ctx, r); candidate {
		if err != nil {
			return nil, err
		}
		result, err := core.GenerateAI(ctx, c.AIClient, r)
		return completeReviewAnswer(result, err)
	}
	if result := localReport(ctx, r); result != nil {
		return result, nil
	}
	return core.GenerateAI(ctx, c.AIClient, mixedReportRequest(ctx, r))
}

func mixedReportRequest(ctx context.Context, r *core.AIRequest) *core.AIRequest {
	state, _ := ctx.Value(securityReportContextKey{}).(*securityReportDelivery)
	if r == nil || r.Purpose != "synthesis" || state == nil || !state.hold.Load() || !state.mixed {
		return r
	}
	copy := *r
	copy.Prompt += "\nThe application separately presents the verified security review. Answer the rest of the user's request from the other operation results. Omit the security report from this section."
	return &copy
}

// Advertise native streaming only for clients that already support it.
type streamingReportClient struct{ reportSynthesisClient }

func (c streamingReportClient) Stream(ctx context.Context, r *core.AIRequest, cb core.StreamCallback) (*core.AIResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if candidate, err := reviewSynthesisCandidate(ctx, r); candidate {
		if err != nil {
			return nil, err
		}
		result, err := core.StreamAI(ctx, c.AIClient, r, cb)
		return completeReviewAnswer(result, err)
	}
	if result := localReport(ctx, r); result != nil {
		if err := cb(core.StreamChunk{Content: result.Response.Content}); err != nil {
			return nil, err
		}
		return result, nil
	}
	return core.StreamAI(ctx, c.AIClient, mixedReportRequest(ctx, r), cb)
}

func completeReviewAnswer(result *core.AIResult, err error) (*core.AIResult, error) {
	if err == nil && result != nil && result.Response != nil && result.Response.FinishReason == "length" {
		return result, errors.New("review answer reached its completion allowance")
	}
	return result, err
}
func withReportSynthesis(client core.AIClient) core.AIClient {
	if client == nil {
		return nil
	}
	c := reportSynthesisClient{client}
	if legacy, ok := client.(core.StreamingAIClient); ok {
		if legacy.SupportsStreaming() {
			return streamingReportClient{c}
		}
		return c
	}
	if _, ok := client.(core.StreamingAIRequestClient); ok {
		return streamingReportClient{c}
	}
	return c
}
