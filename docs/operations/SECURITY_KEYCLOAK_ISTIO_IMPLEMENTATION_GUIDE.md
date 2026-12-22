# Renew access for an agent with Keycloak, Istio and OPA

Alice asks for a report on ABC. Your agent reads today's price, spends
six minutes analyzing it, then asks a second tool for price history.
Alice signed in once. Her first access token lasted five minutes.
What can the agent present to the second tool? And what happens if Alice
loses access to price history while the report is running?

We'll build on the [Security Implementation Guide](./SECURITY_IMPLEMENTATION_GUIDE.md).
Here the browser's sign-in proxy renews the token. A small service called
a **credential broker** checks whether the agent can still act for Alice.
The agent asks it for a current access token just before each call.
The receiving service checks Alice's permission again.

We'll use a small reporting app to explain how the pieces fit together.
The [Travel walkthrough](#how-the-travel-agent-uses-this-setup) shows how
the same idea works in a Google Kubernetes Engine (GKE) deployment.
The names, addresses and prices in the reporting app are examples.

There are two ways to follow along.

- **On your laptop**, run the [Go exercise](#build-the-reporting-agent) and
  [policy tests](#test-the-policy). The Go exercise uses two real HTTP
  receivers, a simulated login and a clock you can advance. It needs no
  credentials, model or cluster.
- **In a test cluster**, follow the sections in order. You'll need a
  Kubernetes namespace you control, Istio in ambient mode with the Gateway
  API, Keycloak, OAuth2 Proxy with Redis, and Open Policy Agent (OPA) with
  the Envoy plugin. You'll also need permission to configure the mesh and
  a way to deploy your own services. Use test users and synthetic prices.

TruvaG3 supplies the [credential interface](https://github.com/truvaagents/truva-g3/blob/main/orchestration/credentials.go)
and the executors. The gateway, session store, broker, policy data and
workload authentication belong to your application. This guide specifies
their contracts and gives configuration examples. It assumes you operate
those services. The framework's example scripts don't install this stack.

## Table of contents

- [Follow one report](#follow-one-report)
- [How the Travel agent uses this setup](#how-the-travel-agent-uses-this-setup)
  - [What did the cluster test show?](#what-did-the-cluster-test-show)
- [Set up a test user in Keycloak](#set-up-a-test-user-in-keycloak)
- [Keep the browser session current](#keep-the-browser-session-current)
- [Connect the agent to a broker](#connect-the-agent-to-a-broker)
- [Build the reporting agent](#build-the-reporting-agent)
  - [Move the provider into your application](#move-the-provider-into-your-application)
  - [Call the execution API from Go](#call-the-execution-api-from-go)
- [Register a tool safely](#register-a-tool-safely)
- [Route requests through a waypoint](#route-requests-through-a-waypoint)
- [Check permissions with OPA](#check-permissions-with-opa)
  - [Write the policy](#write-the-policy)
  - [Test the policy](#test-the-policy)
- [Verify a fifteen-minute report](#verify-a-fifteen-minute-report)
  - [What evidence should I collect?](#what-evidence-should-i-collect)
- [Diagnose a failed call](#diagnose-a-failed-call)

## Follow one report

A **workload** is a running application, such as the Travel agent.
Its identity tells the broker which application is calling. Alice's
identity tells it who asked for the work.

A **turn** is the work your agent does for one user request. A **handle**
is a random reference to that work. The broker keeps the information
behind the handle. Only the authenticated agent that opened the turn
can use it.

**Who renews Alice's token?**

OAuth2 Proxy handles sign-in and keeps Alice's refresh token in a
server-side session in Redis. The arrows show who makes each request,
starting with Alice's browser.

```text
┌───────────────────┐                  ┌───────────────────┐
│  Alice's browser  │─ HTTPS + cookie →│   NGINX gateway   │
└───────────────────┘                  └─────────┬─────────┘
                                                 │ Check session
                                                 ↓
┌───────────────────┐                  ┌───────────────────┐
│   OAuth2 Proxy    │←── Check cookie ─│  Session bridge   │
└─────────┬─────────┘                  └─────────┬─────────┘
          │ Renew if due                         │ Bind token
          ↓                                      ↓
┌───────────────────┐                  ┌───────────────────┐
│     Keycloak      │                  │ Credential broker │
└───────────────────┘                  └───────────────────┘
```

1. NGINX asks the **session bridge** to check the browser cookie.
   The bridge asks OAuth2 Proxy for Alice's current access token.
2. If renewal is due, OAuth2 Proxy uses the refresh token with Keycloak
   before returning the access token to the bridge.
3. The bridge sends the access token to the broker. The broker verifies
   it and ties the browser session to Alice's record in a separate
   application session store. NGINX returns any new cookie to the browser.

For the initial chat request, NGINX forwards the verified access token
and a private session reference to the reporting agent. Later browser
check-ins update the token for the **same session**. The report keeps
its original handle and deadline.

**Who decides whether the agent can call a tool?**

Before planning the report, the agent opens a turn through the private
execution API. The API and broker verify the calling workload. The
broker checks Alice's session and returns a handle with a fixed deadline.

```text
┌───────────────────┐                  ┌───────────────────┐
│  Reporting agent  │── 1. Get token ─→│   Execution API   │
└─────────┬─────────┘                  └─────────┬─────────┘
          │                                      │ Check turn
          │                                      ↓
          │ 2. Call tool               ┌───────────────────┐
          │    with token              │ Credential broker │
          │                            └───────────────────┘
          ↓
┌───────────────────┐                  ┌───────────────────┐
│  Istio waypoint   │── 3. Allowed? ──→│        OPA        │
└─────────┬─────────┘                  └───────────────────┘
          │ 4. Forward only if allowed
          ↓
┌───────────────────┐
│ Quotes or History │
└───────────────────┘
```

1. **Get a token.** Before each attempt, TruvaG3 calls `Authorize`.
   The agent's provider sends the handle and proposed call through the
   execution API. If the checks pass, the broker returns the current
   access token through the API.
2. **Call the tool.** The agent sends the request with that token.
   The request passes through an Istio waypoint, a proxy in front of
   the tool.
3. **Check permission.** The waypoint checks the calling workload's
   identity and asks OPA whether Alice can perform this operation.
4. **Forward only if allowed.** If Alice loses access to History while
   the report runs, the waypoint can block the second call even though
   the first call to Quotes succeeded.

When the report ends, the agent closes the turn. A new sign-in,
another agent or a scheduled job needs its own authorization.

You can authenticate workloads directly at the broker instead of running
a separate API. Keep the same checks in either design. The agent briefly
handles an access token. This bearer retains the privileges Keycloak
issued. Binding a request at the broker cannot narrow the token itself.
The agent never needs Alice's password, browser cookie or refresh token.

## How the Travel agent uses this setup

Imagine you ask Travel for information about Canada and then Japan.
If the first part takes five minutes, the agent may need a new access
token for the second lookup. Here's how you can follow a single message
through the GKE example.

First, the operator enables `TRUVAG3_RENEWABLE_TOOLS=true` on Travel
after configuring authenticated discovery, the execution API and the
session bridge. Both the execution API and broker must recognize
Travel's service account and its exact Kubernetes UID. This setting
belongs to the example application. TruvaG3 doesn't read it.

1. Chat UI checks `GET /agent/chat/sessions`. If the response advertises
   `renewable_tools: true`, you can select **Renew access for this message**.
   The UI sends `authorization_mode: "renewable_tools"` on
   `POST /agent/chat/stream`. Without that choice, the message uses
   ordinary chat. A message can't grant itself access by setting a flag.
2. The gateway authenticates the request and forwards it to Travel's
   `/chat/stream` handler. Travel takes the verified session reference
   from its private request context. It opens a turn before planning and
   runs a separate orchestrator with credentials enabled and answer
   caching disabled. It uses the same Registry as ordinary chat.
3. While that stream is open, the browser checks the session every minute.
   If the proxy renews Alice's access token, the bridge binds the new
   assertion to the same session. A refreshed cookie can have a new value
   while the original application deadline stays fixed.
4. The broker checks the turn and call binding. The waypoint and OPA
   decide whether the user may call the resolved destination. Travel
   doesn't keep a list of which tools each user may call. A downstream
   agent must obtain authorization for its own calls.

If you have the separate `truva-g3-examples-gcp` checkout, these are
the files to open. All paths in this table start at its root. You can
follow the rest of the tutorial without that checkout.

| Question | Where to look |
| --- | --- |
| How are the realm, role claims and mesh policies built? | `k8-deployment/gke/infra/identity_realm.py` sets the initial lifetimes. `infra/authorization.py` under the same GKE directory defines `identity_intent`, `policy_data` and `mesh_policies`. `infra/mesh.py` prepares the ambient mesh. |
| How does the browser renew a session? | `k8-deployment/gke/security_browser.py` builds the proxy arguments. `security_execution_gateway.py` in that directory handles cookie rotation and session forwarding. `chat-ui/index.html` contains `newRenewableTurn`. |
| How does the agent start work? | `travel-chat-agent/renewable_chat.go` creates and selects the protected engine. `travel-chat-agent/internal/interactive/provider.go` opens, authorizes and closes the turn. |
| Who checks the session and workload? | Under `security-task-delegation/internal/`, see `sessionbridge/bridge.go`, `executionapi/interactive.go`, `durableauth/interactive.go` and `durableauth/interactive_cache.go`. |
| How do I prepare a deployment? | Read `docs/REBUILD_GKE.md` and `docs/RENEWABLE_TRAVEL.md`. Use `k8-deployment/gke/infra/setup.sh` for infrastructure. Run `./setup-gke.sh help` in the application directory for image preparation. The image script doesn't roll out workloads. |

### What did the cluster test show?

One signed-in Travel message took **320.58 seconds**. Here is the
sequence to look for if you repeat the exercise in your test environment.

| Step | Tool call | What to check |
| --- | --- | --- |
| 1 | Country Info, `get_country_info` for Canada | The response includes Ottawa. |
| 2–4 | System Utilities, `sleep` three times with `duration_seconds` set to 100 | Each wait starts after the previous step finishes. The tool allows at most 120 seconds per call. |
| 5 | Country Info, `get_country_info` for Japan | The response includes Tokyo. In the recorded run this call began more than 300 seconds after the first lookup finished. |
| 6–7 | Currency, `convert_currency` for 100 CAD to JPY, then Geocoding, `geocode_location` for Tokyo | Both return fresh results in the same turn. |

In Registry Viewer, open **Execution DAG** and compare the times in
**Step Details**. Check that the waits ran in sequence. Three parallel
waits wouldn't test renewal. Match the tool requests to the authorization
decisions and receiver responses by request ID.

In the recorded run each of the seven tool requests matched an OPA
allow and a successful HTTP response. The session
deadline stayed fixed as the browser cookie rotated. The count of
cookie bindings for that session grew from one to four.

This run showed that a single request could continue past the five-minute
token lifetime. The evidence contained no raw tokens, so it couldn't
identify the exact token used for each call. The [fifteen-minute test](#verify-a-fifteen-minute-report)
below also checks denial and expiry. Those are separate checks.

## Set up a test user in Keycloak

We'll use `reports` for both the test realm and the Kubernetes namespace.
Replace the example DNS names throughout. Use HTTPS with trusted
certificates. Start with a dedicated realm so you can change token
lifetimes without affecting other clients.

1. Create an OpenID Connect client named `report-web` for OAuth2 Proxy.
   Enable client authentication and the standard authorization code flow.
   Set the redirect URI to `https://reports.example.org/oauth2/callback`.
   Keep the client secret in the proxy's secret store. Disable direct
   password grants and implicit flow.
2. Create a resource client named `report-tools` for the two read tools.
   Create a client role called `report-reader` and assign it to Alice.
   Limit the web client's role scope to the roles the report needs.
   In a client scope attached to `report-web`, add a **User Client Role**
   mapper for `report-tools`. Set the token claim name to `roles`, use
   a multivalued string and include it in the access token. The policy
   below maps this role to permissions for the two tools.
3. In `report-web`'s dedicated client scope, add an Audience mapper for
   `report-tools` to the access token only. Keep `report-web` as the
   browser client's audience where required by the proxy. The tool will
   check the audience (`aud`), the requesting client (`azp`) and the
   role. A token issued just for signing in to the web app must fail.
4. Use a five-minute access token lifetime. The reference realm uses a
   30-minute idle limit and a two-hour maximum session lifetime. Check
   client-specific limits too. The turn ends after 15 minutes or at the
   original application session deadline, whichever comes first. This
   example needs no offline access.

Use Keycloak's client scope evaluation to check Alice's role mapping.
Then verify a token from an actual test login inside the trusted service.
Check that `iss` identifies the realm, `azp` is `report-web`, `aud`
includes `report-tools` and the top-level `roles` array contains
`report-reader`. The session check also needs a stable subject and
session identity. Verify issuance and expiry times, an RS256 signature
and `typ=Bearer` in the payload. Keep tokens out of logs and external
decoders. A nested client role alone won't satisfy the policy below.

See [Keycloak's session and audience settings](https://www.keycloak.org/docs/latest/server_admin/)
and [OAuth2 Proxy's Keycloak client setup](https://oauth2-proxy.github.io/oauth2-proxy/configuration/providers/keycloak_oidc/).

## Keep the browser session current

NGINX handles the browser request. It makes an internal authentication
subrequest to the session bridge. OAuth2 Proxy answers the bridge on
a private HTTPS listener in the same Pod. It doesn't proxy the chat
request to the agent.

These are **partial proxy arguments** for the lab. Supply the client and
cookie secrets, allowlisted users, TLS certificate and key, and restricted
Redis connection separately. Use a trusted certificate for the loopback
listener and verify it from the bridge.

```text
--provider=keycloak-oidc
--oidc-issuer-url=https://login.example.org/realms/reports
--client-id=report-web
--redirect-url=https://reports.example.org/oauth2/callback
--code-challenge-method=S256
--scope=openid profile email
--session-store-type=redis
--cookie-secure=true
--cookie-httponly=true
--cookie-refresh=2m
--cookie-expire=8h
--cookie-samesite=lax
--set-xauthrequest=true
--pass-access-token=true
--pass-authorization-header=false
--set-authorization-header=false
--pass-user-headers=false
--pass-basic-auth=false
--http-address=
--https-address=127.0.0.1:4443
--upstream=static://202
```

Pass the entire scope value as one argument. Route the login and callback
paths to the proxy. Keep the authentication check private. With
[Redis session storage](https://oauth2-proxy.github.io/oauth2-proxy/configuration/session_storage/),
the browser holds a ticket. The eight-hour cookie setting doesn't grant
eight hours of application access. A shorter server-side limit still
wins. The two-minute refresh interval is evaluated on incoming requests.
It doesn't wake a sleeping browser or refresh an open chat stream.

Here's what the gateway has to do on each protected request.

1. The bridge sends the cookie to the proxy's internal auth endpoint.
   Together, [the two proxy options](https://oauth2-proxy.github.io/oauth2-proxy/configuration/overview/)
   `--set-xauthrequest` and `--pass-access-token` give the bridge the
   access token in the `X-Auth-Request-Access-Token` **response** header.
2. The bridge sends the assertion and digests of the current and any
   replacement session cookie to the broker. The broker validates the
   assertion and session. On success the bridge returns the token,
   `X-Truvag3-App-Session` reference and any rotated cookie to NGINX.
3. NGINX forwards the replacement `Set-Cookie` to the browser. For the
   authorized chat route it builds a fresh `Authorization: Bearer …`
   header and sets the private session header. Discard client-supplied
   identity and authorization headers. Never expose the token or session
   reference in a browser response.

**Why does Travel fetch a stylesheet?** Its `GET /executions.css` route
already passes through authentication and cookie rotation. The UI
expects HTTP 200 and `text/css`, rejects redirects, disables caching and
aborts the stream if a check takes longer than 15 seconds. Serving that
file directly from a cache would defeat the check.

For the reporting app, we'll use a dedicated `GET /session/pulse`
instead. Implement it behind the same authenticated route checks.
Return HTTP 204 with `Cache-Control: no-store` only after binding succeeds.
Keep a one-minute interval and a 15-second timeout. Pick one
response contract for your UI and gateway.

For example, add this helper to the JavaScript module that starts the
report. Pass it the same `AbortController` you use for the streaming
request. In your stream handler, call `const stop = startPulses(controller)`
when the report begins and call `stop()` in a `finally` block. The
gateway must also bind the initial request, before the first pulse.

```js
function startPulses(controller) {
  let stopped = false
  let timer
  async function tick() {
    if (stopped || controller.signal.aborted) return
    try {
      const response = await fetch('/session/pulse', {
        credentials: 'same-origin', cache: 'no-store', redirect: 'error',
        signal: AbortSignal.any([controller.signal, AbortSignal.timeout(15000)])
      })
      if (response.status !== 204) throw new Error('Session check failed')
    } catch {
      if (!stopped) controller.abort()
      return
    }
    if (!stopped) timer = setTimeout(tick, 60000)
  }
  timer = setTimeout(tick, 60000)
  return () => {
    stopped = true
    clearTimeout(timer)
  }
}
```

Use a browser with [AbortSignal.any](https://developer.mozilla.org/en-US/docs/Web/API/AbortSignal/any_static)
and [AbortSignal.timeout](https://developer.mozilla.org/en-US/docs/Web/API/AbortSignal/timeout_static)
support.
A successful pulse tells the UI the gateway responded. The broker still
checks the binding on every acquisition. For this exercise, reject a
binding that is 150 seconds old or older. Pause the pulses to test a suspended
browser. The broker must stop issuing credentials even if the model is
still working.

## Connect the agent to a broker

The following private operations are an **application protocol**. Use
your existing internal API or implement these operations. Keep them off
public ingress. Encrypt every hop, authenticate both ends and never put
handles, session references or assertions in URLs or trace baggage.

| Who calls whom | What the service must do |
| --- | --- |
| Bridge → broker, `bind` | Verify the assertion and protected session record. Record binding digests and timing. Update active turns only for the same owner and session. Preserve the session deadline. |
| Agent → execution API, `open` | Supply the original user assertion and trusted session reference. Check them against the latest binding. Return an unguessable handle, subject and fixed deadline. |
| Agent → execution API, `authorize` | Supply the handle and all six fields of `CredentialRequest`. Check the workload, live session and call binding. Return the matching handle, subject, deadline, current access token and expiry. |
| Agent → execution API, `close` | Invalidate only that workload's turn. Make repeated closes safe. Enforce expiry even if close fails. |

The agent sends `POST /internal/v1/interactive/turn` with `version: 1`
and an `action`. For `open` add `app_session_reference` in the body
and the original access token in `X-Truvag3-Requester-Authorization`
with the `Bearer` prefix. Omit that header for `authorize` and `close`.
For `close` the only additional body field is `turn`. All three use
`Authorization` for the workload token.

**How do you know it's the agent?** Mount a Kubernetes service account
token bound to the Pod. Use the broker's audience and reread the token
for each API call. The execution API asks the broker's `/v2/actor/self`
operation to authenticate the caller. The broker uses
[Kubernetes TokenReview](https://kubernetes.io/docs/reference/kubernetes-api/authentication-resources/token-review-v1/).
The API checks the account name, account UID and Pod UID. It uses
**its own** workload token for `/v2/interactive/turn` and relays the
verified caller identity. The broker checks the configured caller and
binds the turn to the originating Pod. Never take that identity from
browser headers or agent JSON.

**What stays in memory?** The provider keeps the handle, owner and
deadline in a private context. The broker keeps recent binding digests
and timestamps, plus the current assertion for active turns. The
protected application session record is separate from the proxy's
Redis session. The reference broker runs as one serving replica.
A restart loses its open turns. Stop the report if this happens.

**What does the broker check?** The first attempt must target a valid
internal endpoint. The broker records the operation, method, exact URL
and body digest against the call ID. A retry must match them and supply
the next attempt number. Before returning a bearer the broker rechecks
the assertion and protected session, including concurrent rotation,
logout and closure. It requires more than ten seconds of remaining
token and turn lifetime. The agent also checks that the returned token
has more than five seconds left. These checks allow for time in transit.

Travel supports internal Kubernetes Service addresses on port 80 and
simple paths, including custom paths. It rejects query strings and
fragments. A call ID keeps retries consistent. It grants no permission.
OPA decides tool access at the destination. The reporting exercise
adds a narrower rule in the provider to demonstrate how to restrict
input to ABC and two trusted URLs.

**How do you stop access?** Revoke the application session before
clearing the browser cookie on gateway logout. Check that session on
every acquisition. An older signed token may retain a removed role
until expiry. If a permission change must apply sooner, propagate it
to the enforcing service and verify when it takes effect. Don't assume
a logout in another browser immediately reached the broker. Cancelling
a turn cannot undo an operation that already ran.

## Build the reporting agent

Start with a deterministic agent so you know exactly when each tool
should run. The Go test below calls the real `WorkflowExecutor`. It
simulates the browser, gateway and broker in one process. The first tool
returns today's quote. The second returns yesterday's price. Both accept
only a read of ABC.

You'll need Go 1.27.5 or later and a framework checkout containing
`orchestration/credentials.go`. In a terminal at the repository root, run

```bash
cd orchestration
lab=$(mktemp -d)
printf '%s\n' "$lab/report_test.go"
```

Save the following file at the printed path. The `access` function is
the boundary you replace with the execution API client. The test uses
two loopback addresses and made-up tokens. Never use real tokens over
unprotected HTTP.

<details>
<summary>Complete report_test.go</summary>

```go
package report_test

import (
    "context"
    "crypto/sha256"
    "errors"
    "fmt"
    "net"
    "net/http"
    "net/http/httptest"
    "sync/atomic"
    "testing"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/orchestration"
)

type turnKey struct{}

type turn struct {
    handle, owner string
    deadline      time.Time
}

type reply struct {
    binding turn
    token   string
    expires time.Time
}

type provider struct {
    now    func() time.Time
    routes map[string]string // immutable, from trusted application configuration
    access func(context.Context, string, orchestration.CredentialRequest) (reply, error)
}

func (p provider) Authorize(ctx context.Context, c orchestration.CredentialRequest) (http.Header, error) {
    t, ok := ctx.Value(turnKey{}).(turn)
    if !ok || t.handle == "" || t.owner == "" || !p.now().Before(t.deadline) {
        return nil, orchestration.ErrExecutionAuthorityLost
    }
    url, allowed := p.routes[c.Operation]
    abc := sha256.Sum256([]byte(`{"symbol":"ABC"}`))
    if !allowed || c.URL != url || c.Method != http.MethodPost ||
        c.CallID == "" || c.Attempt < 1 || c.BodySHA256 != abc {
        return nil, orchestration.ErrActionDenied
    }
    r, err := p.access(ctx, t.handle, c)
    if err != nil {
        return nil, err
    }
    if err := ctx.Err(); err != nil {
        return nil, err
    }
    if r.binding.handle != t.handle || r.binding.owner != t.owner ||
        !r.binding.deadline.Equal(t.deadline) || !p.now().Before(t.deadline) {
        return nil, orchestration.ErrExecutionAuthorityLost
    }
    if r.token == "" || !r.expires.After(p.now().Add(5*time.Second)) {
        return nil, orchestration.ErrCredentialUnavailable
    }
    return http.Header{"Authorization": {"Bearer " + r.token}}, nil
}

func (p provider) config() orchestration.CredentialConfig {
    return orchestration.CredentialConfig{
        Provider: p, AllowedHeaders: []string{"Authorization"},
        RequiredHeaders: []string{"Authorization"},
    }
}

func TestReport(t *testing.T) {
    var received, executed, minute atomic.Int32
    var revoked atomic.Bool
    start := time.Now()
    at := func(m int32) time.Time { return start.Add(time.Duration(m) * time.Minute) }
    now := func() time.Time { return at(minute.Load()) }
    routes := make(map[string]string)
    tool := func(name, expected string, price int) *core.ServiceRegistration {
        server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            received.Add(1)
            if r.Method != "POST" || r.URL.RequestURI() != "/read" ||
                r.Header.Get("Authorization") != "Bearer "+expected {
                t.Error("wrong method, route or credential")
                w.WriteHeader(http.StatusUnauthorized)
                return
            }
            if revoked.Load() {
                w.WriteHeader(http.StatusForbidden)
                return
            }
            executed.Add(1)
            w.Header().Set("Content-Type", "application/json")
            _, _ = fmt.Fprintf(w, `{"price":%d}`, price)
        }))
        t.Cleanup(server.Close)
        routes[name+".read"] = server.URL + "/read"
        addr := server.Listener.Addr().(*net.TCPAddr)
        return &core.ServiceRegistration{Name: name, Address: addr.IP.String(), Port: addr.Port}
    }
    quotes := tool("quotes", "test-first", 101)
    history := tool("history", "test-next", 99)

    // Simulated open and bind. Only the test driver changes the current reply.
    opened := turn{handle: "test-turn", owner: "alice", deadline: at(15)}
    current := reply{binding: opened, token: "test-first", expires: at(5)}
    p := provider{now: now, routes: routes, access: func(
        ctx context.Context, handle string, c orchestration.CredentialRequest,
    ) (reply, error) {
        if err := ctx.Err(); err != nil {
            return reply{}, err
        }
        if handle != opened.handle || !now().Before(opened.deadline) {
            return reply{}, orchestration.ErrExecutionAuthorityLost
        }
        return current, nil
    }}
    exec, err := orchestration.NewWorkflowExecutorWithCredentials(nil, nil, p.config())
    if err != nil {
        t.Fatal(err)
    }
    ctx := context.WithValue(t.Context(), turnKey{}, opened)
    check := func(m int32, service *core.ServiceRegistration, want error, hits, runs int32, price float64) {
        t.Helper()
        minute.Store(m)
        result, err := exec.CallService(ctx, service, "read", map[string]any{"symbol": "ABC"})
        if !errors.Is(err, want) || received.Load() != hits || executed.Load() != runs {
            t.Fatalf("unexpected decision or counts at minute %d", m)
        }
        if want == nil && result["price"] != price {
            t.Fatalf("unexpected result at minute %d", m)
        }
        t.Logf("minute %d | requests %d | tool operations %d", m, hits, runs)
    }
    check(2, quotes, nil, 1, 1, 101)
    // A pulse at 7:30 bound a new five-minute token to the same turn.
    current = reply{binding: opened, token: "test-next", expires: at(12).Add(30*time.Second)}
    check(8, history, nil, 2, 2, 99)
    minute.Store(10)
    revoked.Store(true)
    check(12, history, orchestration.ErrActionDenied, 3, 2, 0)
    // Independent boundary check. Never retry the denied action in a real report.
    check(15, quotes, orchestration.ErrExecutionAuthorityLost, 3, 2, 0)
}
```

</details>

Run it from the same terminal.

```bash
go test -race -count=1 -run '^TestReport$' -v "$lab/report_test.go"
```

Expected output, with file locations omitted

```text
minute 2 | requests 1 | tool operations 1
minute 8 | requests 2 | tool operations 2
minute 12 | requests 3 | tool operations 2
minute 15 | requests 3 | tool operations 2
```

The second tool accepts only the new credential. At minute 12 the
simulated receiver refuses the call before its business logic runs. At
minute 15 the provider blocks a separate probe before any HTTP handoff.
The exercise makes individual calls to check both boundaries. An agent
must stop the denied action. Don't ask its model for another route.

### Move the provider into your application

Copy `turnKey`, `turn`, `reply` and `provider` with its methods into your
agent package (called `report` below). Keep the test receivers,
simulated clock and test binding in the test. The provider file needs
`context`, `crypto/sha256`, `net/http`, `time` and the orchestration import
from the test. Use `time.Now`, an immutable map of approved destinations
and a concurrency-safe `access` method on your private API client.
Replace the hardcoded ABC rule with your own verified input policy.

For the client, make a bounded HTTPS POST to the fixed execution API
address. Use the workload token to authenticate the call. Send the
handle and all six fields from `CredentialRequest`. Encode the 32-byte
digest as 64 lowercase hex digits. For example, these are the JSON field
names for an application-owned `authorize` request and its success reply.
The angle brackets mark placeholders.

```json
{
  "version": 1, "action": "authorize", "turn": "<opaque handle>",
  "call_id": "<CallID>", "attempt": 1, "operation": "history.read",
  "method": "POST", "url": "http://history.reports.svc.cluster.local:80/read",
  "body_sha256": "<hex digest>"
}
```

```json
{
  "version": 1, "turn": "<same handle>", "subject": "<same owner>",
  "deadline": "<original RFC3339 deadline>",
  "access_token": "<current access token>", "expires_at": "<RFC3339 expiry>"
}
```

Travel checks that the handle is 64 lowercase hexadecimal characters
and verifies the owner and deadline when opening the turn. The test
uses a short stand-in for that handle. Keep the wire format and
validation rules of your own broker consistent.

Use the incoming context, a trusted API certificate and a short timeout.
Reject redirects, oversized or malformed replies and unexpected fields.
Close the response body. Map the verified response to `reply`. Map a
refused action to `ErrActionDenied`, a revoked or unknown turn to
`ErrExecutionAuthorityLost` and a failed credential service to
`ErrCredentialUnavailable`. Keep raw responses out of errors. The
execution API must authenticate the agent even when it presents a handle.

For a model-driven agent, [wire the provider at startup](./SECURITY_IMPLEMENTATION_GUIDE.md#when-the-agent-starts).
Use `cfg := p.config()` in place of `cfg := credentials()`. In the
[request handler](./SECURITY_IMPLEMENTATION_GUIDE.md#when-a-user-asks-a-question),
call `open` first. Check the returned subject against the authenticated
user and reject a deadline later than either applicable limit. Pass
`context.WithValue(ctx, turnKey{}, opened)` with that deadline to
`ProcessRequest`. On return, cancel that context and close the handle
with a separate, bounded cleanup context. Keep handles out of model
metadata. Don't silently switch to an ordinary executor if opening fails.

### Call the execution API from Go

Here is the client side of that contract. To try it, put this code in
`relay.go` in the **same package** as the provider. It assumes a
Pod-bound token mounted at the path below with audience `report-execution`.
Configure the broker to expect that same audience. Travel uses its
existing delegation audience and token mount. The example assumes the API's
certificate chains to a trusted root in the agent container.

Merge this Pod spec fragment into the agent workload. Keep the rest of
your container settings and mount the token only in the agent. Give
the broker permission to create TokenReviews. Neither the agent nor
the API needs that permission for this flow.

```yaml
spec:
  serviceAccountName: report-agent
  containers:
    - name: report-agent
      volumeMounts:
        - name: execution-identity
          mountPath: /var/run/report-identity
          readOnly: true
  volumes:
    - name: execution-identity
      projected:
        sources:
          - serviceAccountToken:
              audience: report-execution
              expirationSeconds: 600
              path: token
```

The private relay returns HTTP 401 for lost execution authority, 403
for a denied action and 503 when the service is unavailable. A 401 or
403 from the **tool** arrives after dispatch and
[stops the action](./SECURITY_IMPLEMENTATION_GUIDE.md#my-tool-returned-401-or-403).

```go
package report

import (
    "bytes"
    "context"
    "encoding/hex"
    "encoding/json"
    "io"
    "net/http"
    "os"
    "strings"
    "time"

    "github.com/truvaagents/truva-g3/orchestration"
    "github.com/truvaagents/truva-g3/telemetry"
)

var executionAPI = newExecutionClient()

func newExecutionClient() *http.Client {
    client := telemetry.NewTracedHTTPClient(&http.Transport{})
    client.Timeout = 3 * time.Second
    client.CheckRedirect = func(*http.Request, []*http.Request) error {
        return http.ErrUseLastResponse
    }
    return client
}

func access(ctx context.Context, handle string, c orchestration.CredentialRequest) (reply, error) {
    unavailable := orchestration.ErrCredentialUnavailable
    raw, err := os.ReadFile("/var/run/report-identity/token")
    if err != nil {
        return reply{}, unavailable
    }
    identity := strings.TrimSpace(string(raw))
    if identity == "" {
        return reply{}, unavailable
    }
    body, err := json.Marshal(map[string]any{
        "version": 1, "action": "authorize", "turn": handle, "call_id": c.CallID,
        "attempt": c.Attempt, "operation": c.Operation, "method": c.Method,
        "url": c.URL, "body_sha256": hex.EncodeToString(c.BodySHA256[:]),
    })
    if err != nil {
        return reply{}, unavailable
    }
    const endpoint = "https://execution.reports.svc.cluster.local:8443/internal/v1/interactive/turn"
    req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
    if err != nil {
        return reply{}, unavailable
    }
    req.GetBody = nil
    req.Header.Set("Cache-Control", "no-store")
    req.Header.Set("Content-Type", "application/json")
    req.Header.Set("Authorization", "Bearer "+identity)
    res, err := executionAPI.Do(req)
    if err != nil {
        return reply{}, unavailable
    }
    defer res.Body.Close()
    switch res.StatusCode {
    case http.StatusForbidden:
        return reply{}, orchestration.ErrActionDenied
    case http.StatusUnauthorized:
        return reply{}, orchestration.ErrExecutionAuthorityLost
    case http.StatusOK:
        // Validate the response below.
    default:
        return reply{}, unavailable
    }
    const limit = 32 << 10
    buf, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
    if err != nil || len(buf) > limit {
        return reply{}, unavailable
    }
    var out struct {
        Version  int       `json:"version"`
        Handle   string    `json:"turn"`
        Owner    string    `json:"subject"`
        Deadline time.Time `json:"deadline"`
        Token    string    `json:"access_token"`
        Expires  time.Time `json:"expires_at"`
    }
    dec := json.NewDecoder(bytes.NewReader(buf))
    dec.DisallowUnknownFields()
    if dec.Decode(&out) != nil || dec.Decode(new(any)) != io.EOF || out.Version != 1 {
        return reply{}, unavailable
    }
    return reply{
        binding: turn{handle: out.Handle, owner: out.Owner, deadline: out.Deadline},
        token: out.Token, expires: out.Expires,
    }, nil
}
```

Set `p := provider{now: time.Now, routes: routes, access: access}` at
startup. The only bearer sent by this method identifies
the workload. The bearer returned to the executor identifies the user.
The provider checks the returned owner, handle, deadline and token
freshness before handing it to the executor. The broker must perform
the full session and signature checks described earlier. A status code
alone is meaningful only on this authenticated channel.

This file implements only the agent's acquisition call. Your trusted
gateway and execution service must implement `bind`, `open`, `authorize`
and `close`. The client uses TruvaG3 tracing. Configure your propagator
to add only safe correlation fields. Reserve `Authorization` for the
workload token. Travel uses a dedicated transport that trusts the
execution API certificate authority and bypasses ordinary middleware.
If you use the traced client above, verify that its propagator never
adds credentials, cookies or session metadata.

## Register a tool safely

For a first deployment, use two internal Kubernetes Services named
`quotes` and `history` in `reports`. Each exposes a port named `http`
on 80, targeting port 8080 on its own Pods. Give both sets of Pods the
label `report-tool: "true"`. Use different selectors for the two Services.
Each tool accepts `POST /read`, validates the caller and ABC input, and
returns a JSON object such as `{"price":101}` with HTTP 200. Reject other
methods, symbols and paths before reading business data.

| Registered name | Address advertised to the agent | Port | Action passed to `CallService` | Provider operation |
| --- | --- | --- | --- | --- |
| `quotes` | `quotes.reports.svc.cluster.local` | 80 | `read` | `quotes.read` |
| `history` | `history.reports.svc.cluster.local` | 80 | `read` | `history.read` |

The [workflow executor](https://github.com/truvaagents/truva-g3/blob/main/orchestration/workflow_executor.go)
forms `http://address:port/action`. Use the exact resulting URLs in
`routes`. Real agents can discover different capability paths. For
example, [Country Info](https://github.com/truvaagents/truva-g3/blob/main/examples/country-info-tool/country_tool.go)
uses `registerCapabilities` with `get_country_info` and a
[handler](https://github.com/truvaagents/truva-g3/blob/main/examples/country-info-tool/handlers.go).
For a framework tool, follow the [Tool Development Guide](../building/TOOL_DEVELOPMENT_GUIDE.md).
Match the actual registered route in the provider and policies. Don't
assume every tool uses `/read`.

For example, Travel can discover the logical operation
`country-info-tool.get_country_info`. Its Kubernetes Service is
`country-info-tool-service` and the HTTP path is
`/api/capabilities/get_country_info`. The role permission for that route
is `country.info.read`. Keep these three names distinct when you compare
a provider request, Registry metadata and an OPA decision.

The [Travel example in the framework repository](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/chat_agent.go)
shows discovery and request handling in `InitializeOrchestrator` and
`ProcessQuery`. To explore the ordinary example separately, follow
[Getting Started](../getting-started.md) for the tool dependencies,
set a model key in `examples/travel-chat-agent/.env` and run
`./setup.sh full-deploy` there for a cold start or `./setup.sh deploy`
on an existing example cluster. That example doesn't configure this
broker or mesh.

**Discovery tells you where a tool says it lives.** Before admitting a
new tool, a trusted operator must verify its Service, workload identity,
route, expected audience, policy and waypoint enrollment. Publish these
as reviewed destination data. Then refresh discovery. In this small
example rebuild the provider's immutable route map when that data changes.
Larger installations can use an authenticated, versioned catalog and
let OPA manage per-tool permissions. Never create a trusted entry from
a model's proposed URL or from unverified registration data.

## Route requests through a waypoint

Both TruvaG3 executors build `http://` tool URLs. Real bearer tokens
need a protected path. In this deployment, Istio's ambient data plane
encrypts traffic between workloads using mutual TLS. The waypoint
handles HTTP checks. Keep the tools private, block unprotected paths
and verify the mesh **before** sending any real credentials.

Use a dedicated test namespace, with no other traffic or overlapping
allow policies. Deploy the agent there with the `report-agent` account.
Use a version of `istioctl` that matches your mesh. Start with the
tool Deployments scaled to zero. Check the context before changing
any labels. Run these commands only in your isolated lab.
They configure the lab's mesh resources, independently of the example
scripts.

```bash
kubectl config current-context
kubectl label namespace reports istio.io/dataplane-mode=ambient
istioctl waypoint apply -n reports --name reports-waypoint --for service
kubectl wait -n reports --for=condition=Programmed gateway/reports-waypoint --timeout=120s
kubectl label -n reports service quotes history istio.io/use-waypoint=reports-waypoint
kubectl get -n reports service quotes history -L istio.io/use-waypoint
kubectl get -n reports pods -l gateway.networking.k8s.io/gateway-name=reports-waypoint \
  -o custom-columns=NAME:.metadata.name,ACCOUNT:.spec.serviceAccountName
```

Both Services should list `reports-waypoint`. Verify the actual account
in the last column. The policies below assume the account is
`reports-waypoint` and the mesh trust domain is `cluster.local`. Replace
these values if necessary. Deploying a waypoint creates the proxy.
[Enrollment](https://istio.io/latest/docs/ambient/usage/waypoint/)
selects the requests that go through it. These labels cover calls from
the in-mesh agent to the Services. Direct Pod traffic and ingress need
separate consideration.

Save the following as `tool-guard.yaml`. The node's ambient proxy,
called **ztunnel**, sees the waypoint as the peer. Require mutual TLS
and deny connections to the tool Pods from any other identity. Keep
HTTP method and path checks at the waypoint. See
[ambient network policy](https://istio.io/latest/docs/ambient/usage/l4-policy/).

```yaml
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: report-tools
  namespace: reports
spec:
  selector:
    matchLabels:
      report-tool: "true"
  mtls:
    mode: STRICT
---
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: report-tools-require-waypoint
  namespace: reports
spec:
  selector:
    matchLabels:
      report-tool: "true"
  action: DENY
  rules:
    - from:
        - source:
            notPrincipals: ["cluster.local/ns/reports/sa/reports-waypoint"]
```

This lab keeps the waypoint in the tools' namespace. The GKE scripts
also support a waypoint in a separate namespace. In that case the
enrollment needs `istio.io/use-waypoint-namespace` as well as
`istio.io/use-waypoint`. The Gateway must accept the selected namespaces
and the workload policy must identify the waypoint's actual namespace
and service account.

Use a dedicated waypoint. Limit who can attach other Services to it or
change Service selectors, accounts and policy. Don't expose the tools
through an alternate Service or public gateway. Check readiness probes
separately. Don't add a broad exception for probe traffic.

## Check permissions with OPA

The waypoint knows the original agent's mesh identity. OPA checks the
user's signed access token and current permissions. The tool still
validates its input and enforces resource-level access to ABC. The
waypoint policy below doesn't inspect a request body.

1. Run the [OPA Envoy plugin](https://www.openpolicyagent.org/docs/envoy)
   behind a private gRPC Service, `opa.authz.svc.cluster.local:9191`.
   Configure `plugins.envoy_ext_authz_grpc.addr` as `:9191` and its
   `path` as `reports/allow`. Disable dry run. Protect this service with
   mutual TLS, allow only the waypoint as a caller and keep the OPA
   management API private. Disable raw decision logging or mask the
   entire authorization input before export.
2. Merge the following `meshConfig` fragment into your Istio settings.
   Preserve existing providers. Check your installed version's support
   for [external authorization](https://istio.io/latest/docs/tasks/security/authorization/authz-custom/)
   on waypoints. If the generated proxy lacks the authorization filter,
   keep the tools offline.

```yaml
meshConfig:
  extensionProviders:
    - name: reports-opa
      envoyExtAuthzGrpc:
        service: opa.authz.svc.cluster.local
        port: 9191
        timeout: 1s
        failOpen: false
        clearRouteCache: false
        statusOnError: "503"
```

Save these resources as `tool-access.yaml`. Attach them to the destination
[Services at the waypoint](https://istio.io/latest/docs/ambient/usage/l7-features/).
The first resource checks the JSON Web Token (JWT) and preserves it for
the external check. [RequestAuthentication](https://istio.io/latest/docs/reference/config/security/request_authentication/)
alone permits requests without a token. The `ALLOW` rules therefore
require a verified request principal and match each Service's host,
method and path. The `CUSTOM` policy asks OPA to authorize the user.

This lab also limits callers to the `report-agent` workload. That's a
choice for the two-tool exercise. The shared GKE environment supports
dynamic discovery across admitted participants. It doesn't require a
new caller-to-tool rule for each pair.

```yaml
apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: report-tokens
  namespace: reports
spec:
  targetRefs:
    - {group: "", kind: Service, name: quotes}
    - {group: "", kind: Service, name: history}
  jwtRules:
    - issuer: https://login.example.org/realms/reports
      audiences: ["report-tools"]
      jwksUri: https://login.example.org/realms/reports/protocol/openid-connect/certs
      fromHeaders:
        - name: Authorization
          prefix: "Bearer "
      forwardOriginalToken: true
---
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: read-quotes
  namespace: reports
spec:
  targetRefs:
    - {group: "", kind: Service, name: quotes}
  action: ALLOW
  rules:
    - from:
        - source:
            principals: ["cluster.local/ns/reports/sa/report-agent"]
            requestPrincipals: ["*"]
      to:
        - operation:
            hosts: ["quotes.reports.svc.cluster.local", "quotes.reports.svc.cluster.local:80"]
            methods: ["POST"]
            paths: ["/read"]
---
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: read-history
  namespace: reports
spec:
  targetRefs:
    - {group: "", kind: Service, name: history}
  action: ALLOW
  rules:
    - from:
        - source:
            principals: ["cluster.local/ns/reports/sa/report-agent"]
            requestPrincipals: ["*"]
      to:
        - operation:
            hosts: ["history.reports.svc.cluster.local", "history.reports.svc.cluster.local:80"]
            methods: ["POST"]
            paths: ["/read"]
---
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: check-report-user
  namespace: reports
spec:
  targetRefs:
    - {group: "", kind: Service, name: quotes}
    - {group: "", kind: Service, name: history}
  action: CUSTOM
  provider:
    name: reports-opa
  rules:
    - {}
```

### Write the policy

Create a directory named `policy`. Put the following Rego policy in
`policy/reports.rego`. Rego is OPA's policy language. The Envoy plugin
supplies the HTTP request. OPA checks the exact host, method and path,
then [verifies the token](https://www.openpolicyagent.org/docs/policy-reference/builtins/tokens)
and checks the user's roles against the permission for that route.
We'll use the operation names as permissions in this lab. In the GKE
policy, a route can require several permissions, each granted by a role.

```rego
package reports

import rego.v1

default allow := false

destinations := {
    "quotes.reports.svc.cluster.local": "quotes.read",
    "history.reports.svc.cluster.local": "history.read",
}

allow if {
    req := input.attributes.request.http
    req.method == "POST"
    req.path == "/read"
    operation := destinations[trim_suffix(lower(req.host), ":80")]
    [scheme, token] := split(req.headers.authorization, " ")
    lower(scheme) == "bearer"
    data.trust.valid_until > time.now_ns() / 1000000000
    [unverified, _, _] := io.jwt.decode(token)
    is_string(unverified.kid)
    unverified.kid != ""
    keys := [key | some key in data.trust.jwks.keys; key.kid == unverified.kid]
    count(keys) == 1
    [valid, header, claims] := io.jwt.decode_verify(token, {
        "cert": json.marshal({"keys": keys}),
        "iss": "https://login.example.org/realms/reports",
        "aud": "report-tools",
        "alg": "RS256",
    })
    valid
    header.typ == "JWT"
    permitted(claims, operation)
}

permitted(claims, operation) if {
    claims.typ == "Bearer"
    claims.azp == "report-web"
    is_string(claims.sub)
    claims.sub != ""
    is_array(data.entitlements.disabled_subjects)
    not claims.sub in data.entitlements.disabled_subjects
    now := time.now_ns() / 1000000000
    is_number(claims.iat)
    is_number(claims.exp)
    claims.iat <= now + 30
    claims.exp > now
    claims.exp > claims.iat
    claims.exp - claims.iat <= 300
    is_array(claims.roles)
    every role in claims.roles { role in data.entitlements.client_roles[claims.azp] }
    some role in claims.roles
    operation in data.entitlements.role_permissions[role]
}
```

Load two trusted data sources into OPA through your authenticated
configuration channel.

- `data.trust.jwks` holds the public JSON Web Key Set from the realm's
  [certificate endpoint](https://www.keycloak.org/securing-apps/oidc-layers)
  at `/realms/reports/protocol/openid-connect/certs`. Fetch it over
  verified HTTPS. The key loader sets `data.trust.valid_until` in Unix
  seconds after a verified refresh. Refresh before expiry and on key
  rotation. An expired snapshot must deny access. The unverified key
  ID only selects a candidate from this trusted set.
- `data.entitlements` holds your permission policy. In the following
  example the client can issue only the `report-reader` role. That role
  permits both reads. Keep the policy separate from the token so that
  you can withdraw a permission from a role without waiting for a new
  login.

```json
{
  "entitlements": {
    "client_roles": {"report-web": ["report-reader"]},
    "role_permissions": {"report-reader": ["quotes.read", "history.read"]},
    "disabled_subjects": []
  }
}
```

Removing `history.read` from this role affects **everyone with that
role**. Use an isolated test realm and a dedicated test role. To block
one subject across all routes, the lab also checks `disabled_subjects`.
Removing a role only in Keycloak may leave an existing token valid until
refresh or expiry. Verify that each policy replica has received the
change before measuring a denial. The broker's session check and OPA's
role check answer different questions.

### Test the policy

With the [OPA 1.x CLI](https://www.openpolicyagent.org/docs/policy-testing),
save this file as `policy/reports_test.rego`. These unit tests isolate the
permission decision. The first two supply claims **after** verification.
They don't prove that Keycloak or the waypoint is configured correctly.

```rego
package reports_test

import rego.v1
import data.reports

claims := {
    "typ": "Bearer", "azp": "report-web", "sub": "alice",
    "iat": 950, "exp": 1250, "roles": ["report-reader"],
}

policy := {
    "client_roles": {"report-web": ["report-reader"]},
    "role_permissions": {"report-reader": ["quotes.read"]},
    "disabled_subjects": [],
}

test_authorized_quote if {
    reports.permitted(claims, "quotes.read")
        with time.now_ns as 1000000000000
        with data.entitlements as policy
}

test_withdrawn_history if {
    not reports.permitted(claims, "history.read")
        with time.now_ns as 1000000000000
        with data.entitlements as policy
}

test_missing_credential if {
    not reports.allow with input as {"attributes": {"request": {"http": {
        "host": "quotes.reports.svc.cluster.local:80", "method": "POST",
        "path": "/read", "headers": {},
    }}}}
}
```

Run these commands from the directory containing `policy`.

```bash
opa check --strict policy
opa test -v policy
```

Expect three passing tests. Deploy only the production rule and trusted
data to the plugin. Keep the tools offline while you load the mesh
settings. From the directory containing both policy files, check the
rules against the test cluster before deploying them.

```bash
kubectl apply --dry-run=server -f tool-guard.yaml -f tool-access.yaml
istioctl analyze -n reports tool-guard.yaml tool-access.yaml
```

Apply both files through your deployment process and wait for policy
propagation. Inspect the waypoint's listeners and routes with
`istioctl proxy-config`. Verify both destinations use the external
authorization filter and that it receives the bearer over the protected
gRPC channel. Never dump request headers to check this. Use decision
counts. Confirm there is no other policy allowing an unintended caller.
Start the two tools with synthetic data. Before admitting Alice, test
the wrong service account, direct Pod access, an absent or invalid token,
a wrong audience, an unknown host and an unavailable OPA. Each must
produce **zero business operations**. Check a valid request too.

## Verify a fifteen-minute report

Use a fresh test session for the report. Check that the original access
token expires before the second call. Make sure the agent, proxy,
request and stream timeouts allow the test to run. An authorization
deadline doesn't increase any of these timeouts.

For repeatable timing, run a test handler using the same provider,
execution API and deployed tools. Open one turn. Use `CallService` at
the offsets below, waiting on a timer that also watches `ctx.Done()`.
Leave the browser's pulse active. You can substitute a slow model later.
The local test advances its own clock and doesn't exercise these services.

| Time since opening | Action | What to verify |
| --- | --- | --- |
| 0 | Alice signs in and starts the report. | One turn opens. Its deadline is the earlier of the session deadline and minute 15. Record the original token's expiry as a time, without copying the token. |
| 2 minutes | Read ABC through `quotes`. | One allow decision, one tool operation and one result. |
| 5 minutes | Let the original token expire. | Confirm the gateway has bound a newer verified token to the same subject and session. The turn deadline is unchanged. |
| 8 minutes | Read ABC through `history`. | One new allow and one result after the original expiry. Confirm the newer assertion was used. No new sign-in or turn. |
| 10 minutes | Remove `history.read` from the lab's dedicated `report-reader` role in OPA data. | Verify the new revision at each policy replica. Keep `quotes.read` intact. |
| 12 minutes | Ask for history again. | With the example policy, expect an OPA denial at the waypoint before business logic runs. The history operation count stays at one. End the denied action. |
| 15 minutes | Check the original deadline. | A still-open turn expires. A completed turn is already closed. Neither may produce another dispatch. |

**Test expiry independently.** A report that stopped at minute 12 can't
prove expiration at minute 15. In a separate run, leave the permission
in place, keep the session current and wait for the fixed deadline.
Check the broker's expiry decision and the cancelled agent context.
Any later acquisition must yield no credential. The broker may stop
issuing credentials slightly before the deadline because of its safety
margin. Expect zero additional tool requests. Never reopen the earlier denied turn.

For the same reason, run logout, missing pulse, broker outage and invalid
workload tests separately. Confirm normal success before each fault.
On logout verify revocation in the application store. On a missed pulse
wait past the freshness limit. On a broker outage verify that the
provider returns a bounded failure without falling back to an older
token. On a changed Pod identity verify that the original handle fails.

### What evidence should I collect?

Use the [Distributed Tracing Guide](../observability/DISTRIBUTED_TRACING_GUIDE.md)
and [Logging Implementation Guide](../observability/LOGGING_IMPLEMENTATION_GUIDE.md).
Keep the request context through your provider. Use the framework's
structured logger with `operation` and `request_id` and include safe
`error_type` and `error` fields on failure. Let tracing add the trace and
span IDs. Use separate spans for the gateway and broker checks. A browser
pulse is a separate HTTP request.

Compare the agent's dispatch count, waypoint decisions and the receiver's
business counter. A denial before transport gives zero handoffs. An HTTP
403 can give one handoff and zero business operations. Read
[dispatch counts](./SECURITY_IMPLEMENTATION_GUIDE.md#which-error-should-my-application-handle)
from the step record when running a workflow. The direct `CallService`
exercise uses receiver counters instead.

For renewal, compare verified issuance and expiry times and record whether
owner, session and deadline matched. Keep bearer values, cookies,
authorization headers, raw claims, session references, handles and
request bodies out of logs, traces, metrics and test output. Use
low-cardinality labels such as the operation and outcome for counters.

## Diagnose a failed call

| Symptom | First check |
| --- | --- |
| Login works, but the first tool refuses the token | Check `aud`, `azp`, the access token role mapper and the exact Service host. Verify the gateway sent the access token. |
| The stream lives but renewal stops | Check the pulse status, proxy refresh interval, Redis session and successful rebind. A cached response can't renew the session. |
| A newly registered tool is refused | Compare its actual operation, port, path and body digest with the approved route. Check enrollment, service policy and OPA data. |
| A policy test passes but traffic bypasses OPA | Stop the test. Inspect the selected Service, waypoint listener, external authorization filter, alternate routes and direct Pod guard. |
| A 403 appears after a permission change | Check whether the request reached the tool operation. Surface the denial and stop. |
| A connection fails after dispatch | Treat `ErrDispatchUncertain` as an unknown outcome. Reconcile with the receiver before deciding what to do next. |

When you're done, stop the pulse, close the test turns, invalidate the
test sessions and withdraw the test grants. Stop the test tools before
removing their policies. Restore only the test settings you added. Keep
shared mesh providers and other users' sessions intact.

For a report that must run after Alice leaves, read
[What if the report runs tomorrow?](./SECURITY_IMPLEMENTATION_GUIDE.md#what-if-the-report-runs-tomorrow)
before choosing a background authorization design.
