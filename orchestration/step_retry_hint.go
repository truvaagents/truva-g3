package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

// componentHTTPError retains response metadata without changing the error
// shown to direct callers or the recorded HTTP response.
type componentHTTPError struct {
	cause      error
	status     int
	retryAfter string
	receivedAt time.Time
}

func (e *componentHTTPError) Error() string { return e.cause.Error() }
func (e *componentHTTPError) Unwrap() error { return e.cause }

var unsignedRetryDuration = regexp.MustCompile(`^(?:(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:ns|us|µs|μs|ms|s|m|h))+$`)

// retryHintTime accepts only digit-only seconds for both sources. Durations
// belong to the structured tool error, and dates belong to the HTTP header.
func retryHintTime(value string, received time.Time, fromBody bool) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if strings.Trim(value, "0123456789") == "" {
		digits := strings.TrimLeft(value, "0")
		if digits == "" {
			return received, false
		}
		seconds, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || seconds > uint64(math.MaxInt64/int64(time.Second)) {
			return time.Time{}, true
		}
		return received.Add(time.Duration(seconds) * time.Second), false
	}
	if fromBody {
		if !unsignedRetryDuration.MatchString(value) {
			return time.Time{}, false
		}
		delay, err := time.ParseDuration(value)
		if err != nil {
			return time.Time{}, true
		}
		return received.Add(delay), false
	}
	date, _ := http.ParseTime(value)
	return date.UTC(), false
}

func componentRetryHint(err error, toolError json.RawMessage) (time.Time, bool) {
	var failure *componentHTTPError
	if !errors.As(err, &failure) || (failure.status != http.StatusTooManyRequests && failure.status != http.StatusServiceUnavailable) {
		return time.Time{}, false
	}
	var fields struct {
		Details struct {
			RetryAfter string `json:"retry_after"`
		} `json:"details"`
	}
	_ = json.Unmarshal(toolError, &fields)
	header, headerOverflow := retryHintTime(failure.retryAfter, failure.receivedAt, false)
	body, bodyOverflow := retryHintTime(fields.Details.RetryAfter, failure.receivedAt, true)
	if headerOverflow || bodyOverflow {
		return time.Time{}, true
	}
	if body.After(header) {
		return body, false
	}
	return header, false
}

func hintedRetryDelay(now time.Time, backoff, maxHintWait time.Duration, notBefore, deadline time.Time, hasDeadline, outOfRange bool) (time.Duration, bool) {
	if outOfRange {
		return 0, false
	}
	if !notBefore.After(now) {
		return backoff, true
	}
	next := now.Add(backoff)
	if notBefore.After(next) {
		next = notBefore
	}
	if next.After(now.Add(maxHintWait)) || (hasDeadline && !next.Before(deadline)) {
		return 0, false
	}
	return next.Sub(now), true
}

func continuationRetryHint(step *StepResult) string {
	if step.Success || step.RetryNotBefore.IsZero() {
		return ""
	}
	return "\n  Earliest retry for this step (UTC): " + step.RetryNotBefore.UTC().Format(time.RFC3339Nano)
}

// Direct executor callers can supply core context or W3C baggage. A managed
// orchestration's local request identity takes precedence when present.
func retryObservationRequestID(ctx context.Context) string {
	requestID := GetRequestID(ctx)
	if requestID == "" {
		requestID = core.GetRequestID(ctx)
	}
	if requestID == "" {
		requestID = telemetry.GetBaggage(ctx)["request_id"]
	}
	return requestID
}

func (e *SmartExecutor) recordStepRetryDecision(ctx context.Context, stepID, decision string) {
	requestID := retryObservationRequestID(ctx)
	telemetry.AddSpanEvent(ctx, "step.retry."+decision,
		attribute.String("request_id", requestID), attribute.String("step_id", stepID),
		attribute.String("decision", decision))
	if e.logger != nil {
		e.logger.DebugWithContext(ctx, "Step retry "+decision, map[string]interface{}{
			"operation": "step_retry", "request_id": requestID, "step_id": stepID, "decision": decision,
		})
	}
}
