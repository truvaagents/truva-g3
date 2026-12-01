package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Only these closed outcomes enter metric labels; raw errors and repository,
// model, request, conversation and skill identities stay out of time series.
func reviewOutcome(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "failure"
	}
}

func recordReviewCoverage(stage string, gaps []SkippedFile) {
	for range gaps {
		telemetry.Counter("github_pr_review.coverage_gaps_total", "stage", stage)
	}
}

func recordDroppedFindings(stage string, count int) {
	for range count {
		telemetry.Counter("github_pr_review.findings_dropped_total", "stage", stage)
	}
}

// Use an explicit observation message because task errors may wrap tool or
// provider payloads. The task result still carries its normal error details.
func (a *PRReviewAgent) recordTaskFailure(ctx context.Context, operation, message string, err error, fields map[string]any) {
	errorType := reviewTaskFailureType(err)
	telemetry.RecordSpanError(ctx, errors.New(errorType))
	fields["operation"] = operation
	fields["status"] = reviewOutcome(err)
	fields["error_type"] = errorType
	fields["error"] = message
	a.Logger.ErrorWithContext(ctx, message, fields)
}

func reviewTaskFailureType(err error) string {
	if outcome := reviewOutcome(err); outcome != "failure" {
		return outcome
	}
	var toolError *ToolCallError
	if errors.As(err, &toolError) {
		return "review_tool_failed"
	}
	return "review_task_failed"
}

// The shared worker stores and observes err.Error(). Give it a bounded message
// without losing cancellation semantics or exposing a downstream response.
func queuedReviewError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errors.New(reviewTaskFailureType(err))
	}
}

// An unsuccessful reconciliation must not turn an earlier confirmed receipt
// into an uncertain write. Record this attempt separately from retained state.
func (a *PRReviewAgent) observePublication(ctx context.Context, operation, kind, decision string) func(string, string) {
	start := time.Now()
	if decision != "COMMENT" && decision != "REQUEST_CHANGES" {
		decision = "none"
	}
	return func(outcome, retainedStatus string) {
		telemetry.Counter("github_pr_review.posts_attempted_total", "kind", kind, "outcome", outcome, "decision", decision)
		fields := map[string]any{
			"operation":       operation,
			"post_status":     retainedStatus,
			"attempt_outcome": outcome,
			"duration_ms":     time.Since(start).Milliseconds(),
			"status":          "success",
		}
		if outcome == "created" || outcome == "existing" {
			a.Logger.InfoWithContext(ctx, "PR publication attempt confirmed", fields)
		} else {
			fields["status"] = "failure"
			fields["error_type"] = "publication_attempt_unconfirmed"
			fields["error"] = "publication attempt did not confirm a GitHub receipt"
			a.Logger.WarnWithContext(ctx, "PR publication attempt unconfirmed", fields)
		}
	}
}

// Only queue consumption has an asynchronous trace link. Delegation stays a
// child of the live HTTP request, preserving the caller's trace and deadline.
func startReviewSpan(ctx context.Context, name string, task *core.Task) (context.Context, func()) {
	if task.Input["delivery_mode"] == "synchronous" {
		ctx, span := otel.Tracer("github-pr-review-agent").Start(ctx, name,
			trace.WithSpanKind(trace.SpanKindInternal),
			trace.WithAttributes(attribute.String("task.id", task.ID)))
		return ctx, func() { span.End() }
	}
	if strings.HasPrefix(task.ID, webhookTaskPrefix) {
		logicalID, _, _ := strings.Cut(task.ID, webhookAttemptSeparator)
		return telemetry.StartLinkedSpanWithOptions(ctx, name, task.TraceID, task.ParentSpanID,
			map[string]string{"task.id": task.ID, "task.logical_id": logicalID}, trace.SpanKindConsumer)
	}
	return telemetry.StartLinkedSpanWithOptions(ctx, name, task.TraceID, task.ParentSpanID,
		map[string]string{"task.id": task.ID}, trace.SpanKindConsumer)
}
