package main

import (
	"context"

	"github.com/truvaagents/truva-g3/core"
)

// Orchestration and model diagnostics can contain complete manifests, including
// inside nested arguments, errors or message text. Ordinary process logs carry
// operational fields only. Configured execution/debug stores own the evidence.
type reviewDiagnosticLogger struct{ sink core.Logger }

func (l reviewDiagnosticLogger) WithComponent(name string) core.Logger {
	if scoped, ok := l.sink.(core.ComponentAwareLogger); ok {
		return reviewDiagnosticLogger{scoped.WithComponent(name)}
	}
	return l
}

func diagnosticFields(fields map[string]any) map[string]any {
	safe := make(map[string]any)
	for key, value := range fields {
		switch key {
		case "operation", "request_id", "conversation_id", "original_request_id", "parent_request_id", "parent_step_id", "step_id", "plan_id", "capability", "agent_name", "phase", "provider", "model", "status", "error_type":
			if text, ok := value.(string); ok {
				safe[key] = text
			}
		case "duration_ms", "http_status", "attempt", "max_attempts", "step_count", "phase_number", "prompt_tokens", "completion_tokens", "total_tokens", "will_retry":
			switch value.(type) {
			case int, int32, int64, uint, uint64, float64, bool:
				safe[key] = value
			}
		}
	}
	return safe
}

const diagnosticMessage = "Dependency review runtime diagnostic"

func (l reviewDiagnosticLogger) Debug(_ string, fields map[string]any) {
	l.sink.Debug(diagnosticMessage, diagnosticFields(fields))
}

func (l reviewDiagnosticLogger) DebugWithContext(ctx context.Context, _ string, fields map[string]any) {
	l.sink.DebugWithContext(ctx, diagnosticMessage, diagnosticFields(fields))
}

func (l reviewDiagnosticLogger) Info(_ string, fields map[string]any) {
	l.sink.Info(diagnosticMessage, diagnosticFields(fields))
}

func (l reviewDiagnosticLogger) InfoWithContext(ctx context.Context, _ string, fields map[string]any) {
	l.sink.InfoWithContext(ctx, diagnosticMessage, diagnosticFields(fields))
}

func (l reviewDiagnosticLogger) Warn(_ string, fields map[string]any) {
	l.sink.Warn(diagnosticMessage, diagnosticFields(fields))
}

func (l reviewDiagnosticLogger) WarnWithContext(ctx context.Context, _ string, fields map[string]any) {
	l.sink.WarnWithContext(ctx, diagnosticMessage, diagnosticFields(fields))
}

func (l reviewDiagnosticLogger) Error(_ string, fields map[string]any) {
	l.sink.Error(diagnosticMessage, diagnosticFields(fields))
}

func (l reviewDiagnosticLogger) ErrorWithContext(ctx context.Context, _ string, fields map[string]any) {
	l.sink.ErrorWithContext(ctx, diagnosticMessage, diagnosticFields(fields))
}
