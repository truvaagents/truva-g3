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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/baggage"
)

// advisorySource is the upstream boundary. Tests substitute an httptest server
// through the client's base URL rather than a second implementation.
type advisorySource interface {
	QueryBatch(ctx context.Context, queries []osvQuery) ([]osvBatchResult, error)
	Advisory(ctx context.Context, id string) (*osvRecord, error)
}

type osvPackage struct {
	Name      string `json:"name"`
	Ecosystem string `json:"ecosystem"`
}

type osvQuery struct {
	Package   osvPackage `json:"package"`
	Version   string     `json:"version"`
	PageToken string     `json:"page_token,omitempty"`
}

type osvBatchRequest struct {
	Queries []osvQuery `json:"queries"`
}

type osvVulnRef struct {
	ID       string `json:"id"`
	Modified string `json:"modified"`
}

type osvBatchResult struct {
	Vulns         []osvVulnRef `json:"vulns"`
	NextPageToken string       `json:"next_page_token"`
}

type osvBatchResponse struct {
	Results []osvBatchResult `json:"results"`
}

type osvEvent struct {
	Introduced   string `json:"introduced,omitempty"`
	Fixed        string `json:"fixed,omitempty"`
	LastAffected string `json:"last_affected,omitempty"`
	Limit        string `json:"limit,omitempty"`
}

type osvRange struct {
	Type   string     `json:"type"`
	Events []osvEvent `json:"events"`
}

type osvImport struct {
	Path    string   `json:"path"`
	Symbols []string `json:"symbols"`
}

// osvAffected keeps ecosystem_specific raw: its shape is defined per
// ecosystem and database, and a record that covers several ecosystems must not
// fail to decode because one entry uses a different shape.
type osvAffected struct {
	Package           osvPackage      `json:"package"`
	Ranges            []osvRange      `json:"ranges"`
	EcosystemSpecific json.RawMessage `json:"ecosystem_specific"`
}

// imports returns the Go import paths and symbols an affected entry names, or
// nil when the entry does not carry them in the Go vulnerability database form.
func (a osvAffected) imports() []osvImport {
	var specific struct {
		Imports []osvImport `json:"imports"`
	}
	if len(a.EcosystemSpecific) == 0 || json.Unmarshal(a.EcosystemSpecific, &specific) != nil {
		return nil
	}
	return specific.Imports
}

type osvSeverity struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}

type osvReference struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// osvRecord is the subset of the OSV schema this tool reports.
type osvRecord struct {
	ID               string          `json:"id"`
	Summary          string          `json:"summary"`
	Details          string          `json:"details"`
	Aliases          []string        `json:"aliases"`
	Modified         string          `json:"modified"`
	Published        string          `json:"published"`
	Withdrawn        string          `json:"withdrawn"`
	Severity         []osvSeverity   `json:"severity"`
	Affected         []osvAffected   `json:"affected"`
	References       []osvReference  `json:"references"`
	DatabaseSpecific json.RawMessage `json:"database_specific"`
}

// databaseString returns a string-valued database_specific field, or "" when
// the field is absent or has another type. The object is free-form per source.
func (r *osvRecord) databaseString(field string) string {
	var specific map[string]json.RawMessage
	if len(r.DatabaseSpecific) == 0 || json.Unmarshal(r.DatabaseSpecific, &specific) != nil {
		return ""
	}
	var value string
	if json.Unmarshal(specific[field], &value) != nil {
		return ""
	}
	return value
}

// upstreamError is a failed upstream call. Status is zero for transport
// failures. Its text follows the "status NNN" form core.ClassifyUpstreamError
// reads, and never includes an upstream response body.
type upstreamError struct {
	Status  int
	Message string
	cause   error
}

func (e *upstreamError) Error() string {
	if e.Status == 0 {
		return "OSV API request failed: " + e.Message
	}
	return fmt.Sprintf("OSV API returned status %d: %s", e.Status, e.Message)
}
func (e *upstreamError) Unwrap() error { return e.cause }

// errUpstreamBudget reports that the invocation's upstream-call allowance ran out.
var errUpstreamBudget = errors.New("upstream request allowance exhausted for this invocation")

type invocationKey struct{}

// invocationBudget counts upstream calls and time for one capability
// invocation. It also carries the request identity to the operation, and the
// operation's outcome back to the handler's completion log.
type invocationBudget struct {
	calls   atomic.Int64
	elapsed atomic.Int64

	// operation and requestID are set once by the handler before the
	// operation runs and only read afterwards.
	operation string
	requestID string

	mu      sync.Mutex
	outcome map[string]any
}

// note records fields the completion log should carry.
func (b *invocationBudget) note(fields map[string]any) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.outcome == nil {
		b.outcome = map[string]any{}
	}
	for key, value := range fields {
		b.outcome[key] = value
	}
}

// outcomeInto copies the recorded outcome into a log field map.
func (b *invocationBudget) outcomeInto(fields map[string]any) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, value := range b.outcome {
		fields[key] = value
	}
}

func invocationContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, invocationKey{}, &invocationBudget{})
}

func budgetFrom(ctx context.Context) *invocationBudget {
	budget, _ := ctx.Value(invocationKey{}).(*invocationBudget)
	return budget
}

// upstreamClock starts timing a wait on the advisory source and returns the
// function that stops it. It measures wall-clock time, so calls that run
// concurrently are counted once in the logged api_latency field.
func upstreamClock(ctx context.Context) func() {
	start := time.Now()
	return func() {
		if budget := budgetFrom(ctx); budget != nil {
			budget.elapsed.Add(int64(time.Since(start)))
		}
	}
}

type osvClient struct {
	baseURL string
	limits  limits
	http    *http.Client
}

// newOSVClient creates the traced upstream client. The traced transport gives
// every OSV call its own client span in the request trace.
func newOSVClient(c toolConfig) *osvClient {
	client := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
		MaxIdleConns:        20,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	})
	client.Timeout = c.Limits.UpstreamTimeout
	// A redirect would move the request to a host the operator did not configure.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &osvClient{baseURL: c.OSVBaseURL, limits: c.Limits, http: client}
}

func (c *osvClient) Close() { c.http.CloseIdleConnections() }

// QueryBatch returns one result per query, in query order, with every page of
// each query's matches collected. Queries are sent in groups no larger than
// the upstream batch limit.
func (c *osvClient) QueryBatch(ctx context.Context, queries []osvQuery) ([]osvBatchResult, error) {
	if len(queries) == 0 {
		return nil, nil
	}
	results := make([]osvBatchResult, 0, len(queries))
	for start := 0; start < len(queries); start += osvBatchQueryCap {
		group, err := c.queryGroup(ctx, queries[start:min(start+osvBatchQueryCap, len(queries))])
		if err != nil {
			return nil, err
		}
		results = append(results, group...)
	}
	return results, nil
}

// queryGroup sends at most osvBatchQueryCap queries and follows their pages.
func (c *osvClient) queryGroup(ctx context.Context, queries []osvQuery) ([]osvBatchResult, error) {
	results := make([]osvBatchResult, len(queries))
	pending := make([]int, len(queries))
	for i := range queries {
		pending[i] = i
	}
	tokens := make([]string, len(queries))
	for len(pending) > 0 {
		request := osvBatchRequest{Queries: make([]osvQuery, len(pending))}
		for i, index := range pending {
			request.Queries[i] = queries[index]
			request.Queries[i].PageToken = tokens[index]
		}
		var response osvBatchResponse
		if err := c.do(ctx, http.MethodPost, "/v1/querybatch", request, &response); err != nil {
			return nil, err
		}
		if len(response.Results) != len(pending) {
			return nil, &upstreamError{Status: http.StatusOK, Message: "batch result count does not match the query count"}
		}
		var next []int
		for i, index := range pending {
			page := response.Results[i]
			results[index].Vulns = append(results[index].Vulns, page.Vulns...)
			if page.NextPageToken != "" {
				// A repeated token would loop without progress.
				if page.NextPageToken == tokens[index] {
					return nil, &upstreamError{Status: http.StatusOK, Message: "pagination token did not advance"}
				}
				tokens[index] = page.NextPageToken
				next = append(next, index)
			}
		}
		pending = next
	}
	return results, nil
}

// Advisory fetches one full record. The ID is validated by the caller and
// escaped here.
func (c *osvClient) Advisory(ctx context.Context, id string) (*osvRecord, error) {
	var record osvRecord
	if err := c.do(ctx, http.MethodGet, "/v1/vulns/"+url.PathEscape(id), nil, &record); err != nil {
		return nil, err
	}
	if record.ID == "" {
		return nil, &upstreamError{Status: http.StatusOK, Message: "advisory record has no id"}
	}
	return &record, nil
}

func (c *osvClient) do(ctx context.Context, method, path string, input, out any) error {
	budget := budgetFrom(ctx)
	if budget != nil && budget.calls.Add(1) > int64(c.limits.UpstreamRequests) {
		return errUpstreamBudget
	}
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encode upstream request: %w", err)
		}
		body = bytes.NewReader(payload)
	}
	// The upstream span belongs to this trace, but OSV doesn't need internal
	// request, user, or conversation baggage.
	request, err := http.NewRequestWithContext(baggage.ContextWithoutBaggage(ctx), method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("create upstream request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "TruvaG3-"+serviceName)
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	// The endpoint label is one of two fixed values, never a request path.
	endpoint := "querybatch"
	if strings.HasPrefix(path, "/v1/vulns/") {
		endpoint = "vulns"
	}
	// Upstream latency, status codes and transport errors are recorded by the
	// traced HTTP client (http_client_request_duration_seconds). This counter
	// covers only what that metric cannot see: a 200 answer whose body is
	// oversized or is not the expected JSON.
	invalidResponse := func() {
		telemetry.Counter("advisory.api.errors.total", "api", "osv", "endpoint", endpoint, "error_type", "invalid_response")
	}
	response, err := c.http.Do(request)
	if err != nil {
		// The invocation's own cancellation or deadline is not an upstream fault.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return &upstreamError{Message: transportMessage(err), cause: err}
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(c.limits.UpstreamResponseBytes)+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return &upstreamError{Message: "response body could not be read", cause: err}
	}
	if len(data) > c.limits.UpstreamResponseBytes {
		invalidResponse()
		return &upstreamError{Status: http.StatusOK, Message: fmt.Sprintf("response exceeded the configured %d byte limit", c.limits.UpstreamResponseBytes)}
	}
	if response.StatusCode != http.StatusOK {
		return &upstreamError{Status: response.StatusCode, Message: http.StatusText(response.StatusCode)}
	}
	if err := json.Unmarshal(data, out); err != nil {
		invalidResponse()
		return &upstreamError{Status: http.StatusOK, Message: "response was not the expected JSON", cause: err}
	}
	return nil
}

// transportMessage classifies a transport failure without echoing the URL.
func transportMessage(err error) string {
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "request timed out"
	}
	return "transport failure"
}
