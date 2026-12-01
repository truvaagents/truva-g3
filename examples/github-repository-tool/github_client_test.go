package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/truvaagents/truva-g3/resilience"
)

type githubRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn githubRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func clientFixture(t *testing.T, trip githubRoundTripFunc) *githubClient {
	t.Helper()
	client := newGitHubClient(toolConfig{Token: "fixture-token", Limits: defaultLimits()}, nil)
	client.client.Transport = trip
	t.Cleanup(client.Close)
	return client
}

func fixtureHTTP(status int, body string, headers http.Header) *http.Response {
	if headers == nil {
		headers = make(http.Header)
	}
	return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}
}

func TestGitHubBreakerSettlesDispatchBeforeWriteClassification(t *testing.T) {
	t.Run("breaker rejects before dispatch", func(t *testing.T) {
		cfg := resilience.DefaultConfig()
		cfg.ErrorClassifier = githubHealthError
		breaker, err := resilience.NewCircuitBreaker(cfg)
		if err != nil {
			t.Fatal(err)
		}
		breaker.ForceOpen()
		client := clientFixture(t, func(*http.Request) (*http.Response, error) {
			t.Error("open breaker allowed a GitHub write")
			return nil, errors.New("unexpected transport call")
		})
		client.breaker = breaker
		_, err = client.Do(t.Context(), http.MethodPost, "/repos/owner/course/pulls/1/reviews", nil, nil, nil)
		if err == nil || !reviewNotSent(err) {
			t.Fatalf("breaker refusal must release the reservation: %v", err)
		}
	})

	t.Run("cancellation during dispatch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			release := make(chan struct{})
			client := clientFixture(t, func(req *http.Request) (*http.Response, error) {
				close(started)
				<-req.Context().Done()
				<-release
				return nil, req.Context().Err()
			})
			cfg := resilience.DefaultConfig()
			cfg.ErrorClassifier = githubHealthError
			breaker, err := resilience.NewCircuitBreaker(cfg)
			if err != nil {
				t.Fatal(err)
			}
			client.breaker = breaker
			completed := make(chan error, 1)
			go func() {
				_, err := client.Do(ctx, http.MethodPost, "/repos/owner/course/pulls/1/reviews", nil, nil, nil)
				completed <- err
			}()
			<-started
			cancel()
			synctest.Wait()
			if len(completed) != 0 || len(client.serial) != 1 {
				t.Error("client returned or released its slot before the transport settled")
			}
			close(release)
			if err := <-completed; !errors.Is(err, context.Canceled) || reviewNotSent(err) {
				t.Fatalf("cancelled in-flight write must retain uncertainty: %v", err)
			}
		})
	})
}

func TestGitHubPostFailureIsNotRetried(t *testing.T) {
	calls := 0
	client := clientFixture(t, func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.Scheme != "https" || request.URL.Host != "api.github.com" || request.Header.Get("Authorization") != "Bearer fixture-token" || request.Header.Get("X-GitHub-Api-Version") == "" {
			t.Fatal("GitHub request lost its fixed origin/authentication contract")
		}
		return fixtureHTTP(500, `{"message":"private upstream details"}`, nil), nil
	})
	_, err := client.Do(invocationContext(context.Background()), http.MethodPost, "/repos/owner/course/pulls", nil, map[string]any{"draft": true}, nil)
	var upstream *githubError
	if calls != 1 || !errors.As(err, &upstream) || upstream.Status != 500 || !upstream.Write {
		t.Fatalf("uncertain POST retry/status: calls=%d error=%v", calls, err)
	}
	if strings.Contains(err.Error(), "private upstream details") {
		t.Fatal("upstream response body leaked through diagnostic")
	}
}

func TestGitHubDoesNotFollowCredentialBearingRedirects(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		calls := 0
		client := clientFixture(t, func(request *http.Request) (*http.Response, error) {
			calls++
			if request.URL.Host != "api.github.com" {
				t.Fatal("credentials were sent to a redirected origin")
			}
			return fixtureHTTP(302, "", http.Header{"Location": []string{"https://attacker.invalid/capture"}}), nil
		})
		_, err := client.Do(invocationContext(context.Background()), method, "/repos/owner/course", nil, nil, nil)
		var upstream *githubError
		if calls != 1 || !errors.As(err, &upstream) || upstream.Status != 302 {
			t.Fatalf("redirect followed or misreported: calls=%d error=%v", calls, err)
		}
	}
}

type boundedHTTPBody struct {
	reader *strings.Reader
	read   int
	closed bool
}

func (body *boundedHTTPBody) Read(dst []byte) (int, error) {
	n, err := body.reader.Read(dst)
	body.read += n
	return n, err
}
func (body *boundedHTTPBody) Close() error { body.closed = true; return nil }

func TestGitHubEnforcesEncodedRequestAndResponseBounds(t *testing.T) {
	body := &boundedHTTPBody{reader: strings.NewReader(strings.Repeat("x", 100))}
	calls := 0
	client := clientFixture(t, func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body}, nil
	})
	client.limits.RequestBytes = 16
	if _, err := client.Do(invocationContext(context.Background()), http.MethodPost, "/repos/owner/course/git/blobs", nil, map[string]string{"content": strings.Repeat("x", 50)}, nil); err == nil || calls != 0 {
		t.Fatalf("oversized outbound request was sent: calls=%d error=%v", calls, err)
	}
	client.limits.ResponseBytes = 8
	if _, err := client.Do(invocationContext(context.Background()), http.MethodGet, "/repos/owner/course", nil, nil, nil); readProblemCode(err) != "UPSTREAM_RESPONSE_TOO_LARGE" {
		t.Fatalf("oversized response was not rejected: %v", err)
	}
	if body.read != 9 || !body.closed {
		t.Fatalf("body not bounded and closed: bytes=%d closed=%t", body.read, body.closed)
	}
}

func TestGitHubRejectsLossyUnicodeResponses(t *testing.T) {
	for _, body := range []string{"{\"text\":\"\xff\"}", `{"text":"\ud800"}`, `{"text":"\udfff"}`} {
		client := clientFixture(t, func(*http.Request) (*http.Response, error) { return fixtureHTTP(200, body, nil), nil })
		var result struct {
			Text string `json:"text"`
		}
		if _, err := client.Do(invocationContext(context.Background()), http.MethodGet, "/repos/owner/course", nil, nil, &result); readProblemCode(err) != "UPSTREAM_INVALID_RESPONSE" {
			t.Fatalf("lossy Unicode response accepted: %v", err)
		}
	}
}

type failingHTTPBody struct {
	err    error
	closed bool
}

func (body *failingHTTPBody) Read([]byte) (int, error) { return 0, body.err }
func (body *failingHTTPBody) Close() error             { body.closed = true; return nil }

func TestGitHubBodyReadFailureRetainsTransportCauseAndWriteSafety(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		body := &failingHTTPBody{err: io.ErrUnexpectedEOF}
		calls := 0
		client := clientFixture(t, func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body}, nil
		})
		var dispatched bool
		_, err := client.attempt(invocationContext(context.Background()), method, "/repos/owner/course", nil, nil, nil, &dispatched)
		var upstream *githubError
		if !errors.As(err, &upstream) || !errors.Is(err, io.ErrUnexpectedEOF) || upstream.Status != 0 || !body.closed || calls != 1 {
			t.Fatalf("body-read failure lost its transport identity: method=%s error=%v", method, err)
		}
		if safeReadRetry(upstream) != (method == http.MethodGet) {
			t.Fatalf("body-read retry classification lost write safety for %s", method)
		}
	}
}

func TestGitHubReadCooldownDoesNotExceedDeadline(t *testing.T) {
	calls := 0
	client := clientFixture(t, func(*http.Request) (*http.Response, error) {
		calls++
		return fixtureHTTP(429, `{"message":"rate limit"}`, http.Header{"Retry-After": []string{"60"}}), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := client.Do(invocationContext(ctx), http.MethodGet, "/repos/owner/course", nil, nil, nil)
	var upstream *githubError
	if calls != 1 || !errors.As(err, &upstream) || !upstream.RateLimited || upstream.Wait != time.Minute {
		t.Fatalf("cooldown evidence lost: calls=%d error=%v", calls, err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("read waited beyond its enclosing deadline")
	}
}

func TestGitHubExhaustedBudgetDoesNotWaitForCooldown(t *testing.T) {
	var calls atomic.Int32
	client := clientFixture(t, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return fixtureHTTP(429, `{"message":"rate limit"}`, http.Header{"Retry-After": []string{"1"}}), nil
	})
	client.limits.GitHubRequests = 1
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	completed := make(chan error, 1)
	go func() {
		_, err := client.Do(invocationContext(ctx), http.MethodGet, "/repos/owner/course", nil, nil, nil)
		completed <- err
	}()
	select {
	case err := <-completed:
		if err == nil || calls.Load() != 1 {
			t.Fatalf("exhausted read budget retried: calls=%d error=%v", calls.Load(), err)
		}
	case <-time.After(250 * time.Millisecond):
		cancel()
		<-completed
		t.Fatal("exhausted request budget still waited for retry cooldown")
	}
}

func TestGitHubInvocationBudgetCountsOnlyDispatchedAttempts(t *testing.T) {
	calls := 0
	client := clientFixture(t, func(*http.Request) (*http.Response, error) { calls++; return fixtureHTTP(200, `{}`, nil), nil })
	client.limits.GitHubRequests = 1
	ctx := invocationContext(context.Background())
	if _, err := client.Do(ctx, http.MethodGet, "/repos/owner/course", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(ctx, http.MethodGet, "/repos/owner/course", nil, nil, nil); readProblemCode(err) != "UPSTREAM_REQUEST_BUDGET" {
		t.Fatalf("request budget was not enforced: %v", err)
	}
	if calls != 1 || ctx.Value(invocationKey{}).(*invocationBudget).calls.Load() != 1 {
		t.Fatal("budget counter does not match dispatched requests")
	}
}

func TestAnonymousProfileUsesPublicClientForPinnedReads(t *testing.T) {
	config := toolConfig{Token: "fixture-token", Limits: defaultLimits()}
	auth := newGitHubClient(config, nil)
	defer auth.Close()
	config.Token = ""
	public := newGitHubClient(config, nil)
	defer public.Close()

	anonProfile := repositoryProfile{ID: "public", Repository: "owner/public", BaseBranch: "master", AnonymousRead: true}
	authProfile := repositoryProfile{ID: "auth", Repository: "org/private", BaseBranch: "main"}
	tool := newRepositoryTool(config, []repositoryProfile{anonProfile, authProfile}, auth, nil)
	tool.publicGitHub = public
	var publicRequests, authRequests int
	public.client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		publicRequests++
		if r.Header.Get("Authorization") != "" || r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/repos/owner/public") {
			t.Errorf("public request used the wrong method, repository or authorization")
		}
		body := `{"id":1,"full_name":"owner/public","private":false}`
		if strings.Contains(r.URL.Path, "/commits/") {
			sha := strings.Repeat("a", 40)
			body = `{"sha":"` + sha + `","commit":{"tree":{"sha":"` + sha + `"}}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	auth.client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		authRequests++
		if r.Header.Get("Authorization") != "Bearer fixture-token" || r.URL.Path != "/repos/org/private" {
			t.Errorf("authenticated profile did not use its credential and repository")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":2,"full_name":"org/private","private":true}`))}, nil
	})
	if err := tool.pinProfiles(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.resolveRevision(t.Context(), resolveRevisionRequest{ProfileID: "public", Ref: "refs/heads/master"}); err != nil {
		t.Fatal(err)
	}
	if _, err := public.Do(t.Context(), http.MethodPost, "/repos/owner/public/pulls", nil, nil, nil); err == nil {
		t.Fatal("anonymous client accepted a write")
	}
	if publicRequests != 3 || authRequests != 1 {
		t.Fatalf("unexpected GitHub dispatches: public %d, authenticated %d", publicRequests, authRequests)
	}
}

func TestAnonymousProfileRequiresVerifiedPublicVisibility(t *testing.T) {
	p := repositoryProfile{AnonymousRead: true}
	for _, private := range []*bool{nil, new(true)} {
		if err := requirePublicRepository(p, repositoryIdentity{Private: private}); err == nil {
			t.Fatal("anonymous profile accepted an unverified or private repository")
		}
	}
}
