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

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

const (
	reviewCapability           = "review_pull_request_dependencies"
	manifestReviewCapability   = "review_manifest_dependencies"
	repositoryReviewCapability = "review_repository_dependencies"
	comparisonCapability       = "compare_dependency_revisions"
	reviewPath                 = "/api/capabilities/" + reviewCapability
	manifestReviewPath         = "/api/capabilities/" + manifestReviewCapability
	repositoryReviewPath       = "/api/capabilities/" + repositoryReviewCapability
	comparisonPath             = "/api/capabilities/" + comparisonCapability
	defaultReviewTimeout       = 4 * time.Minute
	maxSourceBytes             = 32768
)

var (
	errNotReady = errors.New("dependency reviewer is not ready")
	githubName  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	commitSHA   = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

type reviewRequest struct {
	Owner      string `json:"owner,omitempty"`
	Repo       string `json:"repo,omitempty"`
	ProfileID  string `json:"profile_id,omitempty"`
	Path       string `json:"path,omitempty"`
	Branch     string `json:"branch,omitempty"`
	SHA        string `json:"source_commit_sha,omitempty"`
	HeadSHA    string `json:"head_sha,omitempty"`
	BaseSHA    string `json:"merge_base_sha,omitempty"`
	PullNumber int    `json:"pull_number,omitempty"`
	ResumeID   string `json:"resume_id,omitempty"`
}

func (r reviewRequest) valid(operation string) bool {
	if r.ResumeID != "" {
		copy := r
		copy.ResumeID = ""
		return len(r.ResumeID) == 64 && strings.Trim(r.ResumeID, "0123456789abcdef") == "" && copy == (reviewRequest{})
	}
	if !githubName.MatchString(r.Owner) || !githubName.MatchString(r.Repo) || len(r.ProfileID) > 200 {
		return false
	}
	switch operation {
	case manifestReviewCapability:
		return validPath(r.Path) && r.PullNumber == 0 && r.HeadSHA == "" && r.BaseSHA == "" && (r.SHA == "" || commitSHA.MatchString(r.SHA)) && (r.SHA == "" || r.Branch == "") && len(r.Branch) <= 200
	case reviewCapability:
		return r.PullNumber > 0 && r.Path == "" && r.Branch == "" && r.SHA == "" && ((r.HeadSHA == "" && r.BaseSHA == "") || (commitSHA.MatchString(r.HeadSHA) && commitSHA.MatchString(r.BaseSHA)))
	case comparisonCapability:
		return commitSHA.MatchString(r.HeadSHA) && commitSHA.MatchString(r.BaseSHA) && r.Path == "" && r.Branch == "" && r.SHA == "" && r.PullNumber == 0
	default:
		return r.Path == "" && r.HeadSHA == "" && r.BaseSHA == "" && r.PullNumber == 0 && (r.SHA == "" || commitSHA.MatchString(r.SHA)) && (r.SHA == "" || r.Branch == "") && len(r.Branch) <= 200
	}
}
func newDependencyAgent() *dependencyAgent {
	a := &dependencyAgent{BaseAgent: core.NewBaseAgent(serviceName), reviewTimeout: defaultReviewTimeout}
	a.repositoryHTTP = telemetry.NewTracedHTTPClient(nil)
	a.repositoryHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, capability := range dependencyReviewCapabilities() {
		capability.Handler = func(w http.ResponseWriter, r *http.Request) {
			a.serveReview(w, r, capability.Name)
		}
		a.RegisterCapability(capability)
	}
	a.RegisterCapability(core.Capability{Name: "health", Endpoint: "/health", Internal: true, Handler: func(w http.ResponseWriter, r *http.Request) { _ = httpJSON(w, 200, map[string]bool{"healthy": true}) }})
	a.RegisterCapability(core.Capability{Name: "ready", Endpoint: "/ready", Internal: true, Handler: func(w http.ResponseWriter, r *http.Request) {
		code := 200
		ready := a.ready(r.Context())
		if !ready {
			code = 503
		}
		_ = httpJSON(w, code, map[string]bool{"ready": ready})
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

type reviewCompletion struct {
	operation    string
	requestID    string
	reportReused bool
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
		"operation": c.operation, "status": c.outcome, "duration_ms": duration,
	}
	if c.reportReused {
		fields["report_request_id"] = c.requestID
	} else if c.requestID != "" {
		fields["request_id"] = c.requestID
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
	const message = "Dependency review finished"
	switch {
	case c.outcome == "delivery_failed" || c.httpStatus >= http.StatusInternalServerError:
		logger.ErrorWithContext(ctx, message, fields)
	case c.httpStatus >= http.StatusBadRequest:
		logger.WarnWithContext(ctx, message, fields)
	default:
		logger.InfoWithContext(ctx, message, fields)
	}
}

func (a *dependencyAgent) serveReview(w http.ResponseWriter, r *http.Request, operation string) {
	ctx, cancel := context.WithTimeout(r.Context(), a.reviewTimeout)
	defer cancel()
	orch, done := a.admitReview(cancel)
	if done != nil {
		defer done()
	}
	completion := reviewCompletion{operation: operation, outcome: "failure"}
	defer completion.record(ctx, a.Logger, time.Now())
	reply := func(code int, value core.ToolResponse) {
		completion.httpStatus = code
		if httpJSON(w, code, value) != nil {
			completion.outcome = "delivery_failed"
			telemetry.RecordSpanError(ctx, errors.New("review delivery failed"))
		}
	}
	fail := func(code int, name, message string, category core.ErrorCategory) {
		completion.errorType, completion.errorMessage = name, message
		telemetry.RecordSpanError(ctx, errors.New(message))
		reply(code, core.ToolResponse{Error: &core.ToolError{Code: name, Message: message, Category: category}})
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		fail(405, "METHOD_NOT_ALLOWED", "Use POST", core.CategoryInputError)
		return
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		if http.NewResponseController(w).SetReadDeadline(time.Now()) != nil {
			_ = r.Body.Close()
		}
	})
	var input reviewRequest
	err := decodeReview(http.MaxBytesReader(w, r.Body, 64<<10), &input)
	if !stop() {
		<-stopped
	}
	var tooLarge *http.MaxBytesError
	if ctx.Err() != nil {
		fail(504, "REVIEW_TIMEOUT", "Review deadline exceeded", core.CategoryServiceError)
		return
	}
	if errors.As(err, &tooLarge) {
		fail(413, "REQUEST_TOO_LARGE", "Request exceeds byte limit", core.CategoryInputError)
		return
	}
	if err != nil || !input.valid(operation) {
		fail(400, "INVALID_REVIEW_REQUEST", "Supply the operation's repository selector, or a resume_id by itself", core.CategoryInputError)
		return
	}
	if orch == nil {
		fail(503, "REVIEW_UNAVAILABLE", "Dependency reviewer is not ready", core.CategoryServiceError)
		return
	}
	report, err := a.review(ctx, orch, input, operation)
	completion.requestID, completion.reportReused = report.RequestID, report.Reused
	if err != nil {
		var upstream *core.ToolError
		if errors.As(err, &upstream) {
			code := 502
			if upstream.Category == core.CategoryRateLimit {
				code = 429
			}
			completion.errorType, completion.errorMessage = upstream.Code, upstream.Message
			telemetry.RecordSpanError(ctx, errors.New(upstream.Message))
			reply(code, core.ToolResponse{Error: upstream})
			return
		}
		code, name, message := 502, "REVIEW_FAILED", "A required review operation failed"
		switch {
		case errors.Is(err, errProfileMissing):
			code, name, message = 404, "PROFILE_NOT_FOUND", err.Error()
		case errors.Is(err, errProfileSelection):
			code, name, message = 400, "AMBIGUOUS_PROFILE", err.Error()
		case errors.Is(err, errScanMissing):
			code, name, message = 404, "SCAN_NOT_FOUND", err.Error()
		case errors.Is(err, errScanBusy):
			code, name, message = 409, "SCAN_BUSY", err.Error()
		case errors.Is(err, errTargetChanged):
			code, name, message = 409, "TARGET_CHANGED", err.Error()
		case ctx.Err() != nil:
			code, name, message = 504, "REVIEW_TIMEOUT", "Review deadline exceeded"
		}
		fail(code, name, message, core.CategoryServiceError)
		return
	}
	completion.outcome = report.Coverage
	reply(200, core.ToolResponse{Success: true, Data: report})
}
func httpJSON(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(data)
}
