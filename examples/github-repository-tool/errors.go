package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

type operationError struct {
	Status  int
	Problem core.ToolError
	Data    any
	cause   error
}

func (e *operationError) Error() string { return e.Problem.Message }
func (e *operationError) Unwrap() error { return e.cause }

func invocationCapacityError(used int64, limit int, stage string, remaining int) *operationError {
	problem := localError(422, "UPSTREAM_REQUEST_BUDGET", "The tool's local GitHub-call allowance is insufficient for this invocation, independently of GitHub rate limits. An operator can adjust REPOSITORY_TOOL_MAX_GITHUB_REQUESTS or reduce known work. Configuration changes also change the profile version: read current policy and obtain any required matching approval before a new publication intent; use the original key for read-only reconciliation of known effects.")
	problem.Problem.Category = core.CategoryServiceError
	problem.Problem.Details = map[string]string{"github_requests": strconv.FormatInt(used, 10), "github_request_limit": strconv.Itoa(limit), "failed_stage": stage, "known_remaining_requests": strconv.Itoa(remaining)}
	return problem
}
func localError(status int, code, message string) *operationError {
	category := core.CategoryInputError
	if status == 403 {
		category = core.CategoryAuthError
	}
	if status == 404 {
		category = core.CategoryNotFound
	}
	if status >= 500 {
		category = core.CategoryServiceError
	}
	return &operationError{Status: status, Problem: core.ToolError{Code: code, Message: message, Category: category, Retryable: false}}
}

func classifyOperationError(err error, write bool) *operationError {
	var local *operationError
	if errors.As(err, &local) {
		return local
	}
	var upstream *githubError
	if errors.As(err, &upstream) {
		info := core.ClassifyUpstreamError(err)
		result := &operationError{Status: info.HTTPStatus, Problem: core.ToolError{Code: info.Code, Category: info.Category, Message: core.RedactSensitiveText(err.Error()), Retryable: false}}
		switch {
		case upstream.RateLimited:
			result.Status = 429
			result.Problem.Code = "GITHUB_RATE_LIMITED"
			result.Problem.Category = core.CategoryRateLimit
			result.Problem.Retryable = !write
			result.Problem.Details = map[string]string{"retry_after": strconv.FormatInt(int64((upstream.Wait+time.Second-1)/time.Second), 10)}
		case upstream.Status == 404:
			result.Status = 404
			result.Problem.Code = "RESOURCE_NOT_FOUND_OR_INACCESSIBLE"
			result.Problem.Category = core.CategoryNotFound
		case upstream.Status == 401 || upstream.Status == 403:
			result.Status = 403
			result.Problem.Code = "GITHUB_ACCESS_DENIED"
			result.Problem.Category = core.CategoryAuthError
		case upstream.Status == 0 || upstream.Status >= 500:
			result.Status = 503
			result.Problem.Code = "GITHUB_UNAVAILABLE"
			result.Problem.Retryable = !write
		case upstream.Status >= 300 && upstream.Status < 400:
			result.Status = 409
			result.Problem.Code = "REPOSITORY_LOCATION_CHANGED"
			result.Problem.Message = "GitHub redirected this repository; operator identity verification is required"
		}
		return result
	}
	// Do returns the enclosing invocation error separately from upstream HTTP
	// timeouts. Keep provider-local transport failures on the GitHub path above.
	if errors.Is(err, context.Canceled) {
		problem := localError(http.StatusRequestTimeout, "OPERATION_CANCELLED", "The repository operation was cancelled before completion")
		problem.Problem.Category = core.CategoryServiceError
		return problem
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return localError(http.StatusGatewayTimeout, "OPERATION_DEADLINE", "The repository operation exceeded its invocation deadline")
	}
	return localError(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", fmt.Sprintf("Operation could not complete: %s", core.RedactSensitiveText(err.Error())))
}
