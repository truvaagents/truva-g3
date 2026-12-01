package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

const (
	reviewCapability     = "review_pull_request_security"
	reviewPath           = "/api/capabilities/" + reviewCapability
	defaultReviewTimeout = 4 * time.Minute
	maxFiles             = 100
	maxRequestBytes      = 256 << 10
	maxSourceBytes       = 32 << 10
	maxPatchFileBytes    = 4 << 10
	maxPatchTotalBytes   = 16 << 10
)

var (
	errNotReady = errors.New("security reviewer is not ready")
	githubName  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	commitSHA   = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

type changedFile struct {
	Path          string `json:"path"`
	PreviousPath  string `json:"previous_path,omitempty"`
	Status        string `json:"status"`
	Patch         []byte `json:"patch_base64,omitempty"`
	PatchComplete bool   `json:"patch_complete"`
}

type reviewRequest struct {
	file                    *fileReviewRequest // Present only when the separate file-review handler admits the request.
	repositoryID            int64
	namespace               string
	repositoryBatch         map[string]string
	repositoryInventory     map[string]string // Complete pinned inventory, including supporting files.
	excludedNavigationPaths map[string]string // Exclusions verified by the pinned inventory.
	excludedReads           map[string]string // Read steps refused by this repository pass's scope guard.
	questions               []reviewQuestion
	recovery                *sourceRecovery
	Owner                   string        `json:"owner"`
	Repo                    string        `json:"repo"`
	PullNumber              int           `json:"pull_number"`
	ProfileID               string        `json:"profile_id"`
	ProfileVersion          string        `json:"profile_version"`
	HeadSHA                 string        `json:"head_sha"`
	MergeBaseSHA            string        `json:"merge_base_sha"`
	ChangedFiles            []changedFile `json:"changed_files"`
	InventoryIncomplete     bool          `json:"inventory_incomplete,omitempty"`
}

func newSecurityAgent() *securityAgent {
	a := &securityAgent{BaseAgent: core.NewBaseAgent(serviceName), reviewTimeout: defaultReviewTimeout}
	a.repositoryHTTP = telemetry.NewTracedHTTPClient(nil)
	a.repositoryHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	a.RegisterCapability(core.Capability{
		Name: reviewCapability, Type: core.CapabilityOrchestrator, Handler: a.handleReview,
		Description: "Reviews the application security of changed pull request source at pinned revisions. For a read-only source security scan, supply owner, repo and pull_number. Returns findings and coverage synchronously to the caller.",
		InputTypes:  []string{"json"}, OutputTypes: []string{"json"},
		InputSummary: &core.SchemaSummary{RequiredFields: []core.FieldHint{
			{Name: "owner", Type: "string", Description: "GitHub repository owner"},
			{Name: "repo", Type: "string", Description: "GitHub repository name"},
			{Name: "pull_number", Type: "integer", Description: "Positive pull request number"},
		}, OptionalFields: []core.FieldHint{
			{Name: "profile_id", Type: "string", Description: "Repository profile if ambiguous or if supplying a complete pinned inventory"},
			{Name: "profile_version", Type: "string", Description: "For a caller-supplied inventory only, include profile version, head_sha, merge_base_sha and changed_files together"},
			{Name: "head_sha", Type: "string", Description: "Full commit SHA of the PR head"},
			{Name: "merge_base_sha", Type: "string", Description: "Full commit SHA of the merge base"},
			{Name: "changed_files", Type: "array", Description: "Up to 100 objects with path, status, and optional previous_path and bounded patch_base64 (UTF-8 unified diff) with patch_complete"},
			{Name: "inventory_incomplete", Type: "boolean", Description: "The caller omitted entries from its pinned inventory"},
		}},
		OutputSummary: reviewOutputSummary(false),
	})
	a.registerFileReview()
	a.registerRepositoryReview()
	a.RegisterCapability(core.Capability{Name: "health", Endpoint: "/health", Internal: true, Handler: func(w http.ResponseWriter, r *http.Request) {
		_ = httpJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}})
	a.RegisterCapability(core.Capability{Name: "ready", Endpoint: "/ready", Internal: true, Handler: func(w http.ResponseWriter, r *http.Request) {
		ready := a.ready(r.Context())
		status := http.StatusOK
		if !ready {
			status = http.StatusServiceUnavailable
		}
		_ = httpJSON(w, status, map[string]bool{"ready": ready})
	}})
	return a
}

func validPath(value string) bool {
	return value != "" && len(value) <= 512 && value != "." && value != ".." &&
		!strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "../") &&
		!strings.ContainsAny(value, "\\\x00\r\n") && path.Clean(value) == value
}

func decodeReview(r io.Reader, input any) error {
	decoder := json.NewDecoder(r)
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("expected one JSON object")
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if data, ok := fields["data"]; ok {
		if len(fields) != 1 {
			return errors.New("unexpected fields in agent request envelope")
		}
		raw = data
	}
	decoder = json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(input)
}

func (r reviewRequest) valid() bool {
	if !githubName.MatchString(r.Owner) || !githubName.MatchString(r.Repo) || r.PullNumber < 1 ||
		r.ProfileID == "" || len(r.ProfileID) > 200 || r.ProfileVersion == "" || len(r.ProfileVersion) > 200 ||
		!commitSHA.MatchString(r.HeadSHA) || !commitSHA.MatchString(r.MergeBaseSHA) ||
		r.ChangedFiles == nil || len(r.ChangedFiles) > maxFiles {
		return false
	}
	patchBytes := 0
	for _, file := range r.ChangedFiles {
		patchBytes += len(file.Patch)
		if len(file.Patch) > maxPatchFileBytes || patchBytes > maxPatchTotalBytes || !utf8.Valid(file.Patch) || (file.PatchComplete && len(file.Patch) == 0) {
			return false
		}
		if !validPath(file.Path) || (file.PreviousPath != "" && !validPath(file.PreviousPath)) {
			return false
		}
		switch file.Status {
		case "added", "removed", "modified", "renamed", "copied", "changed", "unchanged":
		default:
			return false
		}
	}
	return true
}

type reviewCompletion struct {
	operation    string
	requestID    string
	httpStatus   int
	outcome      string
	errorType    string
	errorMessage string
}

// Record the HTTP outcome after the response write, including a delivery failure
// when the underlying review succeeded.
func (c *reviewCompletion) record(ctx context.Context, logger core.Logger, start time.Time) {
	duration := time.Since(start).Milliseconds()
	telemetry.RecordRequest(telemetry.ModuleAgent, c.operation, float64(duration), c.outcome)
	if logger == nil {
		return
	}
	fields := map[string]any{
		"operation": c.operation, "status": c.outcome, "duration_ms": duration, "request_id": c.requestID,
	}
	if c.httpStatus != 0 {
		fields["http_status"] = c.httpStatus
	}
	if parent, ok := core.IncomingCallFromContext(ctx); ok {
		fields["parent_request_id"], fields["parent_step_id"] = parent.RequestID, parent.StepID
	}
	if c.errorType != "" {
		fields["error_type"], fields["error"] = c.errorType, c.errorMessage
	}
	const message = "Source security review finished"
	switch {
	case c.outcome == "delivery_failed" || c.httpStatus >= http.StatusInternalServerError:
		logger.ErrorWithContext(ctx, message, fields)
	case c.httpStatus >= http.StatusBadRequest:
		logger.WarnWithContext(ctx, message, fields)
	default:
		logger.InfoWithContext(ctx, message, fields)
	}
}

func (a *securityAgent) handleReview(w http.ResponseWriter, r *http.Request) {
	a.serveReview(w, r, reviewCapability)
}

func (a *securityAgent) serveReview(w http.ResponseWriter, r *http.Request, operation string) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), a.reviewTimeout)
	defer cancel()
	orch, finish := a.admitReview(cancel)
	if finish != nil {
		defer finish()
	}
	completion := reviewCompletion{operation: operation, outcome: "failure"}
	defer completion.record(ctx, a.Logger, start)

	reply := func(code int, response core.ToolResponse, outcome string) {
		completion.httpStatus = code
		if httpJSON(w, code, response) != nil {
			completion.outcome = "delivery_failed"
			completion.errorType = "REVIEW_DELIVERY_FAILED"
			completion.errorMessage = "security review response could not be written"
			telemetry.RecordSpanError(ctx, errors.New(completion.errorMessage))
			return
		}
		completion.outcome = outcome
	}
	failProblem := func(code int, problem *core.ToolError) {
		completion.errorType, completion.errorMessage = problem.Code, problem.Message
		telemetry.RecordSpanError(ctx, errors.New(problem.Message))
		response := core.ToolResponse{Error: problem}
		if completion.requestID != "" {
			response.Data = map[string]string{"request_id": completion.requestID}
		}
		reply(code, response, "failure")
	}
	fail := func(code int, errorCode, message string, category core.ErrorCategory) {
		failProblem(code, &core.ToolError{Code: errorCode, Message: message, Category: category})
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST", core.CategoryInputError)
		return
	}
	// A request context alone does not interrupt an in-progress body read.
	readStopped := make(chan struct{})
	stopRead := context.AfterFunc(ctx, func() {
		defer close(readStopped)
		if http.NewResponseController(w).SetReadDeadline(time.Now()) != nil {
			_ = r.Body.Close()
		}
	})
	body := http.MaxBytesReader(w, r.Body, maxRequestBytes)
	var input reviewRequest
	var repositoryInput repositoryReviewRequest
	var err error
	var valid bool
	invalidMessage := "expected owner, repo and pull_number, optionally with a complete pinned review context"
	switch operation {
	case repositoryReviewCapability:
		err = decodeReview(body, &repositoryInput)
		valid = repositoryInput.valid()
		invalidMessage = "expected owner and repo with an optional scope, or a resume ID by itself"
	case fileReviewCapability:
		input.file = new(fileReviewRequest)
		err = decodeReview(body, input.file)
		valid = input.file.valid()
		invalidMessage = "expected a repository owner, name, relative file path and at most one branch or commit SHA"
	default:
		err = decodeReview(body, &input)
		valid = input.valid() || input.isPRSelector()
	}
	if !stopRead() {
		<-readStopped
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(r.Context().Err(), context.Canceled):
		completion.outcome = "canceled"
		return
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		fail(http.StatusGatewayTimeout, "REVIEW_TIMEOUT", "security review exceeded its deadline", core.CategoryServiceError)
		return
	case errors.Is(ctx.Err(), context.Canceled):
		fail(http.StatusServiceUnavailable, "REVIEW_UNAVAILABLE", "security reviewer is shutting down", core.CategoryServiceError)
		return
	case errors.As(err, &tooLarge):
		fail(http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", "security review request exceeds its byte limit", core.CategoryInputError)
		return
	case err != nil || !valid:
		fail(http.StatusBadRequest, "INVALID_REVIEW_REQUEST", invalidMessage, core.CategoryInputError)
		return
	}
	var result any
	var coverage string
	if operation == repositoryReviewCapability {
		var report repositoryReport
		report, err = a.reviewRepository(ctx, orch, repositoryInput)
		result, coverage, completion.requestID = report, report.Coverage, report.RequestID
	} else {
		if orch != nil && input.file != nil {
			err = a.pinFileReview(ctx, &input)
		} else if orch != nil && input.isPRSelector() {
			err = a.pinPullRequest(ctx, &input)
		}
		var assessment reviewResult
		if err == nil {
			assessment, err = assess(ctx, orch, input)
		}
		result, coverage, completion.requestID = assessment, assessment.Coverage, assessment.RequestID
	}
	var rateLimit *core.ToolError
	var provider core.ProviderError
	switch {
	case errors.Is(r.Context().Err(), context.Canceled):
		completion.outcome = "canceled"
		return
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		fail(http.StatusGatewayTimeout, "REVIEW_TIMEOUT", "security review exceeded its deadline", core.CategoryServiceError)
	case errors.Is(err, errNotReady), errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		fail(http.StatusServiceUnavailable, "REVIEW_UNAVAILABLE", "security reviewer is not ready", core.CategoryServiceError)
	case errors.Is(err, errProfileMissing):
		fail(http.StatusBadRequest, "INVALID_PROFILE", errProfileMissing.Error(), core.CategoryInputError)
	case errors.Is(err, errProfileSelection):
		fail(http.StatusBadRequest, "INVALID_PROFILE", "select one configured profile for this repository using profile_id", core.CategoryInputError)
	case errors.Is(err, errScanBusy):
		fail(http.StatusConflict, "REVIEW_IN_PROGRESS", errScanBusy.Error(), core.CategoryServiceError)
	case errors.Is(err, errScanMissing):
		fail(http.StatusNotFound, "REVIEW_EXPIRED", errScanMissing.Error(), core.CategoryNotFound)
	case errors.Is(err, errScanStore):
		fail(http.StatusServiceUnavailable, "REVIEW_PROGRESS_UNAVAILABLE", errScanStore.Error(), core.CategoryServiceError)
	case errors.Is(err, errPRChanged):
		fail(http.StatusConflict, "PR_COMPARISON_CHANGED", "pull request changed while resolving its scan context. Retry the scan", core.CategoryServiceError)
	case errors.Is(err, errResourceMissing) && operation == reviewCapability:
		fail(http.StatusNotFound, "PR_NOT_FOUND", "pull request was not found or is inaccessible", core.CategoryInputError)
	case errors.Is(err, errResourceMissing) && input.file != nil && input.file.SourceCommitSHA != "":
		fail(http.StatusNotFound, "REVISION_NOT_FOUND", "the pinned commit was not found or is inaccessible", core.CategoryInputError)
	case errors.Is(err, errResourceMissing):
		fail(http.StatusNotFound, "BRANCH_NOT_FOUND", "repository branch was not found or is inaccessible", core.CategoryInputError)
	case errors.As(err, &rateLimit) && rateLimit.Category == core.CategoryRateLimit:
		failProblem(http.StatusTooManyRequests, rateLimit)
	case errors.As(err, &provider) && provider.StatusCode() >= 400 && provider.StatusCode() <= 599:
		category := core.CategoryServiceError
		if provider.StatusCode() == http.StatusTooManyRequests {
			category = core.CategoryRateLimit
		}
		fail(provider.StatusCode(), "REVIEW_MODEL_ERROR", "the model provider could not complete the security review", category)
	case err != nil:
		fail(http.StatusBadGateway, "REVIEW_FAILED", "security review could not produce a verified assessment", core.CategoryServiceError)
	default:
		outcome := "success"
		if coverage == "partial" {
			outcome = "partial"
		}
		reply(http.StatusOK, core.ToolResponse{Success: true, Data: result}, outcome)
	}
}

func httpJSON(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(data)
}
