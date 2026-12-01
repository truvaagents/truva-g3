package main

import (
	"context"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

type capturedDebug struct {
	core.NoOpLogger
	ctx    context.Context
	msg    string
	fields map[string]any
}

func (c *capturedDebug) DebugWithContext(ctx context.Context, msg string, fields map[string]any) {
	c.ctx, c.msg, c.fields = ctx, msg, fields
}

func TestDependencyDiagnosticsKeepMetadataAndDropPayloads(t *testing.T) {
	sink := &capturedDebug{}
	logger := reviewDiagnosticLogger{sink}.WithComponent("framework/orchestration")
	const secret = "synthetic manifest content"
	ctx := t.Context()
	logger.DebugWithContext(ctx, secret, map[string]any{"operation": "call_tool", "request_id": "fixture", "duration_ms": 42, "parameters": map[string]any{"manifest_text": secret}, "error": secret})
	if sink.ctx != ctx || sink.msg == secret || len(sink.fields) != 3 || sink.fields["request_id"] != "fixture" || sink.fields["duration_ms"] != 42 || sink.fields["operation"] != "call_tool" {
		t.Fatalf("unexpected diagnostic: %q %+v", sink.msg, sink.fields)
	}
}
