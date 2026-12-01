package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/resilience"
	"github.com/truvaagents/truva-g3/telemetry"
)

// githubAPI is the mockable integration boundary; paths are application-owned.
type githubAPI interface {
	Do(context.Context, string, string, url.Values, any, any) (http.Header, error)
}

type invocationKey struct{}
type invocationBudget struct {
	calls   atomic.Int64
	elapsed atomic.Int64
	// Only successful, validated immutable reads and repository identity are
	// reusable. Branches, PR state, pagination and failures stay fresh.
	readsMu    sync.Mutex
	identities map[string]bool
	roots      map[string]string
	trees      map[string]gitTree
	treeBytes  int
}

func invocationContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, invocationKey{}, &invocationBudget{identities: map[string]bool{}, roots: map[string]string{}, trees: map[string]gitTree{}})
}

type githubError struct {
	Status         int
	RateLimited    bool
	SharedCooldown bool
	Wait           time.Duration
	Cause          error
	Write          bool
	// Message is GitHub's own short error text, bounded and kept only for
	// validation failures (422) where the caller needs to know what to correct.
	Message string
}

func (e *githubError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("GitHub returned status %d", e.Status)
	}
	return "GitHub request did not produce a confirmed response"
}
func (e *githubError) Unwrap() error { return e.Cause }

// githubWriteNotSent proves the operation stopped before handing the write
// to the HTTP client. Keep the cause for ordinary error mapping.
type githubWriteNotSent struct{ error }

func (e *githubWriteNotSent) Unwrap() error { return e.error }

type githubClient struct {
	client      *http.Client
	token       string
	app         *githubApp
	tokenExpiry time.Time
	baseURL     string
	limits      limits
	breaker     core.CircuitBreaker
	serial      chan struct{}
	lastWrite   time.Time
	quota       *githubQuotaStore
	quotaScope  string
}

func newGitHubClient(c toolConfig, breaker core.CircuitBreaker) *githubClient {
	client := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConns: 100, MaxIdleConnsPerHost: 10, IdleConnTimeout: 90 * time.Second})
	client.Timeout = c.Limits.GitHubTimeout
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &githubClient{client: client, token: c.Token, app: c.App, baseURL: "https://api.github.com", limits: c.Limits, breaker: breaker, serial: make(chan struct{}, 1)}
}

func (c *githubClient) Close() { c.client.CloseIdleConnections() }

func (c *githubClient) Do(ctx context.Context, method, apiPath string, query url.Values, input, out any) (headers http.Header, err error) {
	dispatched := false
	defer func() {
		if err != nil && method != http.MethodGet && !dispatched {
			err = &githubWriteNotSent{err}
		}
	}()
	if !strings.HasPrefix(apiPath, "/repos/") || strings.ContainsAny(apiPath, "?#") {
		return nil, fmt.Errorf("invalid internally constructed GitHub path")
	}
	if c.app == nil && c.token == "" && method != http.MethodGet {
		return nil, localError(403, "GITHUB_WRITE_REQUIRES_AUTHENTICATION", "GitHub writes require an authenticated client")
	}
	var payload []byte
	if input != nil {
		var err error
		payload, err = json.Marshal(input)
		if err != nil {
			return nil, fmt.Errorf("encode GitHub request: %w", err)
		}
		if len(payload) > c.limits.RequestBytes {
			return nil, localError(422, "UPSTREAM_REQUEST_TOO_LARGE", fmt.Sprintf("GitHub request received %d bytes; allowed %d", len(payload), c.limits.RequestBytes))
		}
	}
	var last error
	attempts := 1
	if method == http.MethodGet {
		attempts = c.limits.ReadAttempts
	}
	retry := resilience.NewRetryExecutor(&resilience.RetryConfig{MaxAttempts: attempts, BackoffFactor: 1})
	// The module owns the retry loop; GitHub cooldown and terminal classification
	// stay at this API boundary. Returning nil for a terminal result stops it.
	err = retry.Execute(ctx, "github_read", func() error {
		if last != nil {
			if budget, _ := ctx.Value(invocationKey{}).(*invocationBudget); budget != nil && budget.calls.Load() >= int64(c.limits.GitHubRequests) {
				return nil
			}
			var upstream *githubError
			if !errors.As(last, &upstream) || !safeReadRetry(upstream) {
				return nil
			}
			wait := upstream.Wait
			if wait <= 0 {
				wait = time.Second
			}
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
				return nil
			}
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
		headers, last = c.attempt(ctx, method, apiPath, query, payload, out, &dispatched)
		if last != nil && method == http.MethodGet {
			var upstream *githubError
			if errors.As(last, &upstream) && safeReadRetry(upstream) {
				return last
			}
		}
		return nil
	})
	// A failed invocation belongs to its caller's cancellation/deadline, not
	// an earlier HTTP failure retained for retry. A completed success remains
	// successful if cancellation races with its return.
	if err != nil || last != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return headers, contextErr
		}
	}
	if err != nil && last == nil {
		return headers, err
	}
	return headers, last
}

func safeReadRetry(e *githubError) bool {
	return !e.Write && !e.SharedCooldown && (e.RateLimited || e.Status >= 500 || e.Status == 0)
}

func (c *githubClient) attempt(ctx context.Context, method, apiPath string, query url.Values, payload []byte, out any, dispatched *bool) (http.Header, error) {
	select {
	case c.serial <- struct{}{}:
		defer func() { <-c.serial }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if c.quota != nil {
		wait, err := c.quota.remaining(ctx, c.quotaScope)
		if err != nil {
			return nil, localError(503, "GITHUB_QUOTA_UNAVAILABLE", "shared GitHub quota could not be checked")
		}
		if wait > 0 {
			return nil, &githubError{Status: http.StatusTooManyRequests, RateLimited: true, SharedCooldown: true, Wait: wait}
		}
	}
	if budget, _ := ctx.Value(invocationKey{}).(*invocationBudget); budget != nil {
		if budget.calls.Load() >= int64(c.limits.GitHubRequests) {
			return nil, invocationCapacityError(budget.calls.Load(), c.limits.GitHubRequests, "github_request", 1)
		}
		budget.calls.Add(1)
	}
	write := method != http.MethodGet
	if write && !c.lastWrite.IsZero() {
		wait := time.Until(c.lastWrite.Add(time.Second))
		if wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	requestURL := c.baseURL + apiPath
	if len(query) > 0 {
		requestURL += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, requestURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("construct GitHub request: %w", err)
	}
	bearer, err := c.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	setGitHubHeaders(request, bearer)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	start := time.Now()
	var headers http.Header
	perform := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if write {
			c.lastWrite = time.Now()
		}
		*dispatched = true
		response, err := c.client.Do(request)
		if err != nil {
			return &githubError{Cause: err, Write: write}
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode == http.StatusUnauthorized && c.app != nil {
			// Force a new grant on the next request. Never replay a write.
			c.tokenExpiry = time.Time{}
		}
		headers = response.Header.Clone()
		body, err := io.ReadAll(io.LimitReader(response.Body, int64(c.limits.ResponseBytes)+1))
		if err != nil {
			return &githubError{Cause: err, Write: write}
		}
		if len(body) > c.limits.ResponseBytes {
			return localError(422, "UPSTREAM_RESPONSE_TOO_LARGE", fmt.Sprintf("GitHub response exceeds allowed %d bytes", c.limits.ResponseBytes))
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			var problem struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(body, &problem)
			rate := response.StatusCode == 429 || (response.StatusCode == 403 && (headers.Get("Retry-After") != "" || headers.Get("X-RateLimit-Remaining") == "0" || strings.Contains(strings.ToLower(problem.Message), "rate limit")))
			failure := &githubError{Status: response.StatusCode, RateLimited: rate, Wait: githubCooldown(headers, rate), Write: write}
			if rate && c.quota != nil && failure.Wait > 0 {
				if err := c.quota.extend(ctx, c.quotaScope, failure.Wait); err != nil {
					return localError(503, "GITHUB_QUOTA_UNAVAILABLE", "shared GitHub cooldown could not be recorded")
				}
			}
			if response.StatusCode == http.StatusUnprocessableEntity {
				failure.Message = githubValidationMessage(body)
			}
			return failure
		}
		if out != nil {
			if !utf8.Valid(body) || validJSONStrings(body) != nil {
				return localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned invalid Unicode JSON")
			}
			if err := json.Unmarshal(body, out); err != nil {
				return localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned an invalid JSON response")
			}
		}
		return nil
	}
	if c.breaker != nil {
		// The breaker can return on cancellation while its callback is still
		// running. Let the bounded HTTP request and quota store use the original
		// context, and wait for the callback before releasing the serial slot
		// or deciding whether a journaled write was sent.
		err = c.breaker.Execute(context.WithoutCancel(ctx), perform)
	} else {
		err = perform()
	}
	elapsed := time.Since(start)
	if budget, _ := ctx.Value(invocationKey{}).(*invocationBudget); budget != nil {
		budget.elapsed.Add(int64(elapsed))
	}
	recordRateLimit(headers)
	return headers, err
}

// rateLimitResourcePattern bounds the resource label to GitHub's own short
// lower-case names (core, search, graphql, …).
var rateLimitResourcePattern = regexp.MustCompile(`^[a-z_]{1,40}$`)

// recordRateLimit records the requests GitHub says remain for the token in
// the current window, so a falling budget is visible before calls start
// failing with GITHUB_RATE_LIMITED. The framework records gauge-like values as
// histograms: the buckets show how often the remaining budget was low.
func recordRateLimit(headers http.Header) {
	if headers == nil {
		return
	}
	remaining, err := strconv.ParseInt(headers.Get("X-RateLimit-Remaining"), 10, 64)
	if err != nil || remaining < 0 {
		return
	}
	resource := headers.Get("X-RateLimit-Resource")
	if !rateLimitResourcePattern.MatchString(resource) {
		resource = "unknown"
	}
	telemetry.Histogram("repository.github.rate_limit_remaining", float64(remaining), "resource", resource)
}

// githubValidationMessage extracts GitHub's message and error strings from a
// 422 body. The result is bounded and redacted; the raw body is never returned.
func githubValidationMessage(body []byte) string {
	var problem struct {
		Message string            `json:"message"`
		Errors  []json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &problem) != nil {
		return ""
	}
	parts := []string{problem.Message}
	for _, raw := range problem.Errors {
		var text string
		var detail struct {
			Message string `json:"message"`
			Field   string `json:"field"`
			Code    string `json:"code"`
		}
		switch {
		case json.Unmarshal(raw, &text) == nil:
			parts = append(parts, text)
		case json.Unmarshal(raw, &detail) == nil:
			parts = append(parts, strings.TrimSpace(detail.Field+" "+detail.Code+" "+detail.Message))
		}
	}
	message := core.RedactSensitiveText(strings.Join(parts, "; "))
	const max = 400
	if len(message) > max {
		message = strings.ToValidUTF8(message[:max], "")
	}
	return message
}

func githubCooldown(headers http.Header, rate bool) time.Duration {
	if seconds, err := strconv.ParseInt(headers.Get("Retry-After"), 10, 64); err == nil && seconds > 0 && seconds < int64((1<<63-1)/int64(time.Second)) {
		return time.Duration(seconds) * time.Second
	}
	if headers.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			wait := time.Until(time.Unix(reset, 0))
			if wait > 0 {
				return wait
			}
		}
	}
	if rate {
		return time.Minute
	}
	return 0
}

func githubHealthError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var upstream *githubError
	return errors.As(err, &upstream) && !upstream.Write && !upstream.RateLimited && (upstream.Status >= 500 || upstream.Status == 0)
}

func repoPath(p repositoryProfile) string {
	parts := strings.Split(p.Repository, "/")
	return "/repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1])
}
func escapedRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

type gitTreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size *int   `json:"size,omitempty"`
}
type gitTree struct {
	SHA       string         `json:"sha"`
	Tree      []gitTreeEntry `json:"tree"`
	Truncated bool           `json:"truncated"`
}
type gitCommit struct {
	SHA     string `json:"sha"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Tree struct {
		SHA string `json:"sha"`
	} `json:"tree"`
}
type gitReference struct {
	Ref    string `json:"ref"`
	Object struct {
		SHA  string `json:"sha"`
		Type string `json:"type"`
	} `json:"object"`
}
type gitBlob struct {
	SHA      string `json:"sha"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
	Size     int    `json:"size"`
}
type repositoryIdentity struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Private       *bool  `json:"private"`
	DefaultBranch string `json:"default_branch"`
}
type prSide struct {
	Ref  string              `json:"ref"`
	SHA  string              `json:"sha"`
	Repo *repositoryIdentity `json:"repo"`
}
type githubPR struct {
	Number       int    `json:"number"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	URL          string `json:"html_url"`
	State        string `json:"state"`
	Draft        bool   `json:"draft"`
	Merged       bool   `json:"merged"`
	Head         prSide `json:"head"`
	Base         prSide `json:"base"`
	UpdatedAt    string `json:"updated_at"`
	ChangedFiles int    `json:"changed_files"`
}
type githubChangedFile struct {
	Filename         string  `json:"filename"`
	PreviousFilename string  `json:"previous_filename"`
	Status           string  `json:"status"`
	SHA              string  `json:"sha"`
	Additions        int     `json:"additions"`
	Deletions        int     `json:"deletions"`
	Patch            *string `json:"patch"`
}

func setGitHubHeaders(request *http.Request, token string) {
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	request.Header.Set("User-Agent", "TruvaG3-github-repository-tool")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
}
