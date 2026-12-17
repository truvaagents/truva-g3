package ai

import (
	"context"

	"github.com/truvaagents/truva-g3/core"
)

// AIClient is the interface for AI/LLM clients
// This re-exports the core interface for convenience
type AIClient interface {
	GenerateResponse(ctx context.Context, prompt string, options *core.AIOptions) (*core.AIResponse, error)
}

// StreamRequestFingerprinter optionally exposes the secret-free policy and
// route identity that Stream will report. Like core.AIRequestFingerprinter,
// preflight must not acquire credentials or perform network I/O. Callers must
// bypass caching if this capability is absent or stable is false.
type StreamRequestFingerprinter interface {
	StreamRequestFingerprint(context.Context, *core.AIRequest) (fingerprint string, stable bool)
}

// Re-export streaming types for convenience
// Consumers can import from ai module instead of directly from core
type (
	StreamChunk       = core.StreamChunk
	StreamCallback    = core.StreamCallback
	StreamingAIClient = core.StreamingAIClient
)
