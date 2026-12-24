package orchestration

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel"
	"golang.org/x/net/http/httpguts"
)

// CredentialRequest identifies an outbound action and its exact serialized input.
// CallID is unique per logical call. A plan or batch shares a random prefix,
// followed by "/" and the one-based position in the original input. The ID
// remains stable on retries. Neither the ID nor Operation is proof of approval.
// Attempt counts provider invocations from one, independently of network sends.
type CredentialRequest struct {
	_          struct{}
	CallID     string
	Attempt    int
	Operation  string // Registered service name + "." + capability or action.
	Method     string
	URL        string
	BodySHA256 [32]byte
}

// CredentialProvider authorizes one attempt against an application-verified
// binding in ctx. Implementations must check the resolved destination and inputs,
// handle concurrent use, honor cancellation and return only authentication
// headers. They own renewal and must never dispatch the business request.
// Return ErrActionDenied, ErrExecutionAuthorityLost or ErrCredentialUnavailable
// to identify the failure. Other errors and panics become ErrCredentialUnavailable.
// The executor copies headers on return. Do not mutate the returned map or slices.
type CredentialProvider interface {
	Authorize(context.Context, CredentialRequest) (http.Header, error)
}

// CredentialConfig opts an executor into per-attempt authorization. RequiredHeaders
// must be a nonempty subset of AllowedHeaders. Names are case insensitive.
// Both lists are copied at construction. The provider owns credential rotation.
// Use only authentication headers. Routing, framing, cookie and correlation
// headers are reserved, including fields declared by the trace propagator.
type CredentialConfig struct {
	Provider        CredentialProvider
	AllowedHeaders  []string
	RequiredHeaders []string
}

var (
	// ErrActionDenied stops the action and prevents substitution by a later plan.
	ErrActionDenied = errors.New("protected action denied")
	// ErrExecutionAuthorityLost stops new sends across the current execution.
	ErrExecutionAuthorityLost = errors.New("execution authority lost")
	// ErrCredentialUnavailable means the application could not supply credentials.
	ErrCredentialUnavailable = errors.New("credentials unavailable")
	// ErrDispatchUncertain means dispatch began but the outcome needs reconciliation.
	ErrDispatchUncertain = errors.New("protected dispatch outcome uncertain")
)

type credentialPolicy struct {
	provider          CredentialProvider
	allowed, required map[string]bool
	client            *http.Client
	transport         http.RoundTripper
	timeout           time.Duration
}

func newCredentialPolicy(config CredentialConfig, propagated map[string]string) (*credentialPolicy, error) {
	if isNilBackendValue(config.Provider) || len(config.RequiredHeaders) == 0 {
		return nil, fmt.Errorf("%w: Credentials requires Provider and RequiredHeaders", ErrInvalidOrchestratorConfig)
	}
	p := &credentialPolicy{provider: config.Provider, allowed: make(map[string]bool), required: make(map[string]bool)}
	for _, name := range config.AllowedHeaders {
		key := http.CanonicalHeaderKey(name)
		if !httpguts.ValidHeaderFieldName(name) || p.allowed[key] || reservedCredentialHeader(key) {
			return nil, fmt.Errorf("%w: invalid, duplicate or reserved Credentials.AllowedHeaders entry", ErrInvalidOrchestratorConfig)
		}
		p.allowed[key] = true
	}
	for _, name := range config.RequiredHeaders {
		key := http.CanonicalHeaderKey(name)
		if !p.allowed[key] || p.required[key] {
			return nil, fmt.Errorf("%w: Credentials.RequiredHeaders must be a unique subset of AllowedHeaders", ErrInvalidOrchestratorConfig)
		}
		p.required[key] = true
	}
	for _, name := range otel.GetTextMapPropagator().Fields() {
		if p.ownsHeader(name) {
			return nil, fmt.Errorf("%w: trace propagation conflicts with credential ownership", ErrInvalidOrchestratorConfig)
		}
	}
	if p.conflicts(propagated) {
		return nil, fmt.Errorf("%w: PropagatedHeaders conflicts with credential ownership", ErrInvalidOrchestratorConfig)
	}

	// Use a dedicated traced transport. Global transports may inject a second
	// credential or replay a request. HTTP/1 with a non-rewindable POST still
	// allows connection pooling without retrying an ambiguous write.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	p.transport = &http.Transport{
		Protocols: protocols, IdleConnTimeout: defaultOutboundHTTPTimeout,
	}
	p.client = telemetry.NewTracedHTTPClient(p)
	p.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	p.timeout = defaultOutboundHTTPTimeout
	return p, nil
}

func reservedCredentialHeader(key string) bool {
	if key == "Authorization" {
		return false
	}
	switch key {
	case "Host", "Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
		"Cookie", "Cookie2", "Set-Cookie", "Via", "Forwarded", "Expect", "User-Agent", "Accept", "Accept-Encoding",
		"Idempotency-Key", "X-Idempotency-Key", "Traceparent", "Tracestate", "Baggage", "X-Http-Method-Override",
		"X-Http-Method", "X-Method-Override", "X-Original-Url", "X-Rewrite-Url":
		return true
	}
	return isReservedPropagationHeader(key) || strings.HasPrefix(key, "Content-") ||
		strings.HasPrefix(key, "X-Truvag3-") || strings.HasPrefix(key, "Proxy-") || strings.HasPrefix(key, "X-Forwarded-")
}

// Protected calls also exclude ambient Authorization when the provider
// uses a different header for its proof.
func (p *credentialPolicy) ownsHeader(name string) bool {
	key := http.CanonicalHeaderKey(name)
	return key == "Authorization" || p.allowed[key]
}

func (p *credentialPolicy) conflicts(headers map[string]string) bool {
	for name := range headers {
		key := http.CanonicalHeaderKey(name)
		// Idempotency keys are application metadata. A non-rewindable
		// protected body prevents the transport from replaying them.
		switch key {
		case "Idempotency-Key", "X-Idempotency-Key", "Accept", "Accept-Encoding", "User-Agent":
			continue
		}
		if p.ownsHeader(key) || reservedCredentialHeader(key) {
			return true
		}
	}
	return false
}

// Keep this state private to a single invocation. Never use model step IDs,
// caller-provided batch IDs or goroutine arrival order as authorization keys.
type credentialCallKey struct{}

type credentialCall struct {
	operation            string
	id                   string
	attempts, dispatches int
}

func newCredentialCalls(n int) []*credentialCall {
	prefix := uuid.NewString() + "/"
	calls := make([]*credentialCall, n)
	for i := range calls {
		calls[i] = &credentialCall{id: prefix + strconv.Itoa(i+1)}
	}
	return calls
}

type credentialRunKey struct{}
type credentialRun struct {
	mu      sync.Mutex
	failure error
	// This signal only interrupts acquisition and backoff. Dispatched
	// requests keep their own deadline and caller cancellation.
	revoked context.Context
	revoke  context.CancelFunc
}

func withCredentialRun(ctx context.Context) context.Context {
	revoked, revoke := context.WithCancel(context.Background())
	return context.WithValue(ctx, credentialRunKey{}, &credentialRun{revoked: revoked, revoke: revoke})
}

func credentialAuthorityLost(ctx context.Context) <-chan struct{} {
	if run, ok := ctx.Value(credentialRunKey{}).(*credentialRun); ok {
		return run.revoked.Done()
	}
	return nil
}

func credentialFailure(ctx context.Context) error {
	if run, ok := ctx.Value(credentialRunKey{}).(*credentialRun); ok {
		run.mu.Lock()
		defer run.mu.Unlock()
		return run.failure
	}
	return nil
}

func isCredentialFailure(err error) bool {
	return errors.Is(err, ErrActionDenied) || errors.Is(err, ErrExecutionAuthorityLost) ||
		errors.Is(err, ErrCredentialUnavailable) || errors.Is(err, ErrDispatchUncertain) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func stopCredentials(ctx context.Context, err error) error {
	if run, ok := ctx.Value(credentialRunKey{}).(*credentialRun); ok {
		run.mu.Lock()
		defer run.mu.Unlock()
		if errors.Is(err, ErrExecutionAuthorityLost) {
			run.revoke()
		}
		if run.failure == nil {
			run.failure = err
		} else {
			// Revocation does not erase an in-flight call's uncertain outcome.
			// Retain each distinct terminal cause once, even under fan-out.
			for _, kind := range []error{ErrExecutionAuthorityLost, ErrDispatchUncertain, ErrCredentialUnavailable, context.DeadlineExceeded, ErrActionDenied} {
				if errors.Is(err, kind) && !errors.Is(run.failure, kind) {
					run.failure = errors.Join(run.failure, err)
					break
				}
			}
		}
	}
	return err
}

// Independently admitted peers may finish a batch after a single action denial.
// An execution-wide failure also stops peers waiting for their own credentials.
func credentialStop(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return credentialPeerFailure(credentialFailure(ctx))
}

// A queued peer has no receiver status or uncertain effect of its own.
func credentialPeerFailure(err error) error {
	switch {
	case errors.Is(err, ErrExecutionAuthorityLost):
		return ErrExecutionAuthorityLost
	case errors.Is(err, ErrCredentialUnavailable):
		return ErrCredentialUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrDispatchUncertain), errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		return nil
	}
}

// Only framework-owned errors leave this boundary. Even wrapped errors and
// panic values from a provider can contain credentials.
func (p *credentialPolicy) authorize(ctx context.Context, input CredentialRequest) (headers http.Header, err error) {
	defer func() {
		if recover() != nil {
			headers, err = nil, ErrCredentialUnavailable
		}
	}()
	run, _ := ctx.Value(credentialRunKey{}).(*credentialRun)
	if run != nil {
		wait, cancel := context.WithCancel(ctx)
		defer cancel()
		unlink := context.AfterFunc(run.revoked, cancel)
		defer unlink()
		if run.revoked.Err() != nil {
			return nil, ErrExecutionAuthorityLost
		}
		ctx = wait
	}
	provided, err := p.provider.Authorize(ctx, input)
	if run != nil && run.revoked.Err() != nil {
		return nil, ErrExecutionAuthorityLost
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrExecutionAuthorityLost):
			return nil, ErrExecutionAuthorityLost
		case errors.Is(err, ErrActionDenied):
			return nil, ErrActionDenied
		default:
			return nil, ErrCredentialUnavailable
		}
	}
	headers = make(http.Header, len(provided))
	for name, values := range provided {
		key := http.CanonicalHeaderKey(name)
		if !p.allowed[key] || headers[key] != nil || len(values) != 1 ||
			strings.TrimSpace(values[0]) == "" || strings.TrimSpace(values[0]) != values[0] ||
			!httpguts.ValidHeaderFieldValue(values[0]) {
			return nil, ErrActionDenied
		}
		headers.Set(key, values[0])
	}
	for key := range p.required {
		if headers[key] == nil {
			return nil, ErrActionDenied
		}
	}
	return headers, nil
}

type credentialHandoffKey struct{}
type credentialHandoff struct {
	call  *credentialCall
	proof http.Header
}

// RoundTrip runs inside the tracing transport, after propagation. Check the
// actual headers even if a custom propagator did not advertise all its fields.
// Attach the proof to a private copy only at the final transport boundary.
func (p *credentialPolicy) RoundTrip(req *http.Request) (*http.Response, error) {
	handoff, ok := req.Context().Value(credentialHandoffKey{}).(credentialHandoff)
	if !ok {
		_ = req.Body.Close()
		return nil, ErrActionDenied
	}
	for name := range req.Header {
		if p.ownsHeader(name) {
			_ = req.Body.Close()
			return nil, ErrActionDenied
		}
	}
	out := req.Clone(req.Context())
	for name, values := range handoff.proof {
		out.Header[name] = values
	}
	if err := credentialStop(req.Context()); err != nil {
		_ = req.Body.Close()
		return nil, err
	}
	handoff.call.dispatches++
	return p.transport.RoundTrip(out)
}

type credentialResponseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *credentialResponseBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// send is the sole protected handoff for both executors. The same deadline
// covers credential acquisition, dispatch and reading the response.
func (p *credentialPolicy) send(req *http.Request, body []byte, operation string, call *credentialCall, defaults map[string]string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(req.Context(), p.timeout)
	fail := func(err error) (*http.Response, error) {
		// A recording span can call application code. Publish the stop
		// before that callback can delay revocation for a waiting peer.
		_ = stopCredentials(ctx, err)
		telemetry.RecordSpanError(ctx, err)
		cancel()
		return nil, err
	}
	if err := credentialStop(ctx); err != nil {
		return fail(err)
	}
	if call == nil || req.URL.User != nil || req.URL.Hostname() == "" || req.URL.RawQuery != "" || req.URL.Fragment != "" ||
		req.Method != http.MethodPost || len(body) == 0 || req.Body == nil || req.Body == http.NoBody {
		return fail(ErrActionDenied)
	}
	for _, headers := range []map[string]string{defaults, GetPropagatedHeaders(ctx)} {
		if p.conflicts(headers) {
			return fail(ErrActionDenied)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
	}
	for key, values := range req.Header {
		if !httpguts.ValidHeaderFieldName(key) || len(values) != 1 || !httpguts.ValidHeaderFieldValue(values[0]) || p.ownsHeader(key) {
			return fail(ErrActionDenied)
		}
	}
	call.attempts++
	proof, err := p.authorize(ctx, CredentialRequest{
		CallID: call.id, Attempt: call.attempts, Operation: operation,
		Method: req.Method, URL: req.URL.String(), BodySHA256: sha256.Sum256(body),
	})
	if err != nil && errors.Is(err, ErrExecutionAuthorityLost) {
		return fail(err)
	}
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	if err != nil {
		return fail(err)
	}
	req = req.WithContext(context.WithValue(ctx, credentialHandoffKey{}, credentialHandoff{call: call, proof: proof}))
	req.GetBody = nil
	before := call.dispatches
	resp, err := p.client.Do(req)
	if err != nil {
		if call.dispatches == before {
			if stop := credentialStop(ctx); stop != nil {
				return fail(stop)
			}
			return fail(ErrActionDenied)
		}
		return fail(ErrDispatchUncertain)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		(resp.StatusCode >= 300 && resp.StatusCode < 400) {
		_ = resp.Body.Close()
		return fail(&componentHTTPError{status: resp.StatusCode, cause: fmt.Errorf("%w (HTTP %d)", ErrActionDenied, resp.StatusCode)})
	}
	resp.Body = &credentialResponseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// The executor cannot verify that a saved approval or resumed call identity
// covers the resolved inputs. Reject these paths before requesting credentials.
func (e *SmartExecutor) unsupportedCredentialPath(ctx context.Context) bool {
	_, resume := IsResumeMode(ctx)
	return e.interruptController != nil || resume || GetPlanOverride(ctx) != nil || GetPreResolvedParams(ctx) != nil
}

// Do not put a raw destination into logs before protected URL validation.
func (e *SmartExecutor) logDestination(value string) string {
	if e.credentials != nil {
		return "[protected]"
	}
	return value
}

func uncertainComponentResponse(ctx context.Context, status int) error {
	err := stopCredentials(ctx, &componentHTTPError{status: status, cause: ErrDispatchUncertain})
	telemetry.RecordSpanError(ctx, err)
	return err
}
