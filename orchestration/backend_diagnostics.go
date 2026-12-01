package orchestration

import (
	"context"
	"errors"
	"net"
)

// classifyBackendDiagnostic returns a bounded category without changing the error.
func classifyBackendDiagnostic(err error, fallback string) string {
	var networkError net.Error
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &networkError) && networkError.Timeout():
		return "timeout"
	default:
		return fallback
	}
}
