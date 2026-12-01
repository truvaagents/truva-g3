package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

var (
	errAsyncTaskPending = errors.New("this intent is already owned by an asynchronous submission; inspect it through the task API")
	errTaskSettlement   = errors.New("could not durably retain the synchronous outcome")
	errMissingResult    = errors.New("review completed without a result")
)

// A delegated invocation owns its work in the caller's context. The task store
// is retained state for exact replay/publication, not a background submission.
func (a *PRReviewAgent) runSynchronousTask(ctx context.Context, task *core.Task, created bool, handler core.TaskHandler) (out *core.Task, runErr error) {
	if !created {
		return a.awaitSynchronousReplay(ctx, task)
	}
	out = task
	defer func() {
		panicked := recover() != nil
		if panicked {
			runErr = errors.New("synchronous review handler panicked")
		}
		if runErr == nil {
			runErr = ctx.Err()
		}
		if runErr == nil {
			runErr = validSynchronousResult(task.Result)
		}
		now := time.Now()
		task.CompletedAt = &now
		task.Status = core.TaskStatusCompleted
		if runErr != nil {
			code := core.TaskErrorCodeHandlerError
			task.Status = core.TaskStatusFailed
			if panicked {
				code = core.TaskErrorCodePanic
			} else if errors.Is(runErr, context.Canceled) {
				code, task.Status, task.CancelledAt = core.TaskErrorCodeCancelled, core.TaskStatusCancelled, &now
			} else if errors.Is(runErr, context.DeadlineExceeded) {
				code = core.TaskErrorCodeTimeout
			}
			task.Error = &core.TaskError{Code: code, Message: truncateString(core.RedactSensitiveText(runErr.Error()), 2048)}
		}
		// Preserve the outcome after a disconnected caller, using the existing
		// Redis write budget. Never report successful completion without retention.
		budget := a.Config.Redis.WriteTimeout
		if budget <= 0 {
			budget = core.DefaultRedisConnectionConfig().WriteTimeout
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
		if err := a.TaskStore.Update(cleanup, task); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("%w: %w", errTaskSettlement, err))
		}
	}()
	if err := ctx.Err(); err != nil {
		return task, err
	}
	now := time.Now()
	task.Status, task.StartedAt = core.TaskStatusRunning, &now
	if err := a.TaskStore.Update(ctx, task); err != nil {
		return task, err
	}
	return task, handler(ctx, task, nil)
}

func (a *PRReviewAgent) awaitSynchronousReplay(ctx context.Context, task *core.Task) (*core.Task, error) {
	if err := ctx.Err(); err != nil {
		return task, err
	}
	if !task.Status.IsTerminal() && task.Input["delivery_mode"] != "synchronous" {
		return task, errAsyncTaskPending
	}
	ticker := time.NewTicker(a.Config.ReplayPollInterval)
	defer ticker.Stop()
	for !task.Status.IsTerminal() {
		select {
		case <-ctx.Done():
			return task, ctx.Err()
		case <-ticker.C:
			latest, err := a.TaskStore.Get(ctx, task.ID)
			if err != nil {
				return task, err
			}
			task = latest
		}
	}
	return task, synchronousTaskError(task)
}

func validSynchronousResult(result any) error {
	raw, err := json.Marshal(result)
	if err != nil || string(raw) == "null" {
		return errMissingResult
	}
	return nil
}

func synchronousTaskError(task *core.Task) error {
	if task.Status == core.TaskStatusCompleted {
		return validSynchronousResult(task.Result)
	}
	if task.Error != nil {
		switch task.Error.Code {
		case core.TaskErrorCodeTimeout:
			return fmt.Errorf("%w: %s", context.DeadlineExceeded, task.Error.Message)
		case core.TaskErrorCodeCancelled:
			return fmt.Errorf("%w: %s", context.Canceled, task.Error.Message)
		default:
			return task.Error
		}
	}
	return fmt.Errorf("review did not complete: %s", task.Status)
}

func writeSynchronousTask(ctx context.Context, w http.ResponseWriter, task *core.Task, err error) {
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = synchronousTaskError(task)
	}
	if err == nil && task.Type == commentTaskType {
		err = restoreCommentTaskResult(task)
	}
	data := map[string]any{"task_id": task.ID, "status": task.Status, "result": task.Result}
	if err == nil {
		writeJSON(w, http.StatusOK, core.ToolResponse{Success: true, Data: data})
		return
	}
	status, code := http.StatusBadGateway, "REVIEW_EXECUTION_FAILED"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		status, code = http.StatusGatewayTimeout, "REVIEW_DEADLINE_EXCEEDED"
	case errors.Is(err, context.Canceled):
		status, code = http.StatusRequestTimeout, "REVIEW_CANCELLED"
	case errors.Is(err, errAsyncTaskPending):
		status, code = http.StatusConflict, "ASYNC_REVIEW_IN_PROGRESS"
	case errors.Is(err, errTaskSettlement):
		status, code = http.StatusServiceUnavailable, "REVIEW_OUTCOME_NOT_RETAINED"
	}
	telemetry.RecordSpanError(ctx, errors.New(code))
	// A retry must reconcile the same intent, especially if a publication
	// already happened. These errors never authorize blind re-execution.
	problem := &core.ToolError{Code: code, Category: core.CategoryServiceError, Message: truncateString(core.RedactSensitiveText(err.Error()), 2048), Retryable: false}
	writeJSON(w, status, core.ToolResponse{Success: false, Data: data, Error: problem})
}

// Administrative status reads have a different contract from delegated work.
func synchronousOutputSummary(result string) *core.SchemaSummary {
	return &core.SchemaSummary{RequiredFields: []core.FieldHint{
		{Name: "task_id", Type: "string", Description: "Retained outcome identifier for exact replay or explicit publication"},
		{Name: "status", Type: "string", Description: "Always completed on success"},
		{Name: "result", Type: "object", Description: result},
	}}
}

func asynchronousOutputSummary() *core.SchemaSummary {
	return &core.SchemaSummary{
		RequiredFields: []core.FieldHint{
			{Name: "task_id", Type: "string", Description: "Asynchronous task identifier"},
			{Name: "status", Type: "string", Description: "Current task status, which may be queued or running"},
		},
		OptionalFields: []core.FieldHint{{Name: "result", Type: "object", Description: "Available after completion"}},
	}
}
