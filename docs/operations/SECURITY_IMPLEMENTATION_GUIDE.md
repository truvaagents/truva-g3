# Security Implementation Guide

Imagine you're adding an agent to a reporting app. Alice already uses the
app to look up stock prices. Now she'd like the agent to write reports for
her. Alice can read the price of ABC, but she can't place a trade. The same
rules should apply when the agent acts on her behalf.

We'll follow Alice from sign-in to her first price lookup. Then we'll give
the agent a longer task and see how to keep checking Alice's permissions
as it works.

## Table of Contents

- [A typical security setup](#a-typical-security-setup)
  - [How Alice signs in](#how-alice-signs-in)
  - [How the agent gets a price](#how-the-agent-gets-a-price)
  - [Open-source examples](#open-source-examples)
- [Why does the second lookup fail?](#why-does-the-second-lookup-fail)
- [How does the agent get a new token?](#how-does-the-agent-get-a-new-token)
- [Run a local example](#run-a-local-example)
  - [First, try the example that comes with TruvaG3](#first-try-the-example-that-comes-with-truvag3)
  - [Now watch what reaches the tool](#now-watch-what-reaches-the-tool)
- [How the example works](#how-the-example-works)
  - [Step 1. Tell the agent what this user can do](#step-1-tell-the-agent-what-this-user-can-do)
  - [Step 2. Check what the agent is about to send](#step-2-check-what-the-agent-is-about-to-send)
  - [Step 3. Return the header the tool expects](#step-3-return-the-header-the-tool-expects)
  - [Try it yourself](#try-it-yourself)
- [Wire an existing agent](#wire-an-existing-agent)
  - [When the agent starts](#when-the-agent-starts)
  - [When a user asks a question](#when-a-user-asks-a-question)
- [What should replace the test clock?](#what-should-replace-the-test-clock)
  - [Who owns renewal during a long request?](#who-owns-renewal-during-a-long-request)
  - [Can I just refresh the browser session?](#can-i-just-refresh-the-browser-session)
  - [What if the report runs tomorrow?](#what-if-the-report-runs-tomorrow)
- [Authorize the resolved call](#authorize-the-resolved-call)
  - [What if two calls look identical?](#what-if-two-calls-look-identical)
  - [Choose headers and protect the connection](#choose-headers-and-protect-the-connection)
- [Handle failures](#handle-failures)
  - [My provider never runs](#my-provider-never-runs)
  - [My provider ran, but the tool saw nothing](#my-provider-ran-but-the-tool-saw-nothing)
  - [My tool returned 401 or 403](#my-tool-returned-401-or-403)
  - [Which error should my application handle?](#which-error-should-my-application-handle)
- [Before you enable a credential provider](#before-you-enable-a-credential-provider)

---

## A typical security setup

In this example, Alice uses a browser. Your **reporting app** runs on a
server and includes the agent. An **identity service** signs Alice in and
issues tokens. A separate **quote tool** knows the stock prices and decides
which requests it will accept.

**Where does TruvaG3 fit?** It runs inside the reporting app. We'll use
its orchestration package for the call from the agent to the quote tool.
Your app handles sign-in, sessions and token renewal. The quote tool
checks each incoming request.

Read each diagram from top to bottom. Each column stands for one part
of the system. Follow the arrows to see how Alice signs in, then watch
which credential travels with each request.

```text
1. Alice signs in

  Alice's           Reporting app          Identity            Quote tool
  browser         (runs the agent)          service
     |    Open the app    |                    |                    |
     |------------------->|                    |                    |
     |    Go to sign-in   |                    |                    |
     |<-------------------|                    |                    |
     |             Alice signs in              |                    |
     |---------------------------------------->|                    |
     |   Redirect back with a one-time code    |                    |
     |<----------------------------------------|                    |
     |  Return with code  |                    |                    |
     |------------------->|                    |                    |
     |                    |     Redeem code    |                    |
     |                    |------------------->|                    |
     |                    | ID + access tokens |                    |
     |                    |<-------------------|                    |
     | Set session cookie |                    |                    |
     |<-------------------|                    |                    |

2. Alice asks for the price of ABC

  Alice's           Reporting app          Identity            Quote tool
  browser         (runs the agent)          service
     |  Question + cookie |                    |                    |
     |------------------->|                    |                    |
     |                    |         Read ABC + access token         |
     |                    |---------------------------------------->|
     |                    |              Price of ABC               |
     |                    |<----------------------------------------|
     |   Show the price   |                    |                    |
     |<-------------------|                    |                    |
```

### How Alice signs in

1. Alice opens the reporting app. The app sends her browser to the identity
   service, where she signs in.
2. The browser brings a one-time code back to the app. The app exchanges
   that code directly with the identity service for tokens. The
   **ID token** tells the app who signed in. The **access token** lets the
   app request quotes on Alice's behalf.
3. The app verifies the ID token and starts a **session** for Alice. It
   keeps the tokens on the server. It gives the browser a **session cookie**
   so the app can recognize Alice on her next request.

If you've used [OpenID Connect](https://openid.net/specs/openid-connect-core-1_0.html#CodeFlowAuth),
you may recognize this as the authorization code flow. The app uses
[Proof Key for Code Exchange (PKCE)](https://www.rfc-editor.org/rfc/rfc9700.html#section-2.1.1)
to tie the code to the request that started sign-in. The app also sets
[`Secure` and `HttpOnly`](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html#secure-attribute)
on its cookie so the browser sends it only over HTTPS and keeps it out
of reach of page scripts.

### How the agent gets a price

Alice asks, “What's the price of ABC?”

Her browser sends the question and the cookie to the reporting app. The
app finds Alice's session, checks that she may read ABC and asks the agent
to get the price. In this setup the network encrypts traffic between the
app and the tool. The agent sends the access token in the HTTP
`Authorization` header. Keep the token out of the model's prompt and
the browser cookie out of the tool request.

The quote tool makes its own checks. In this setup the identity service
issues a signed access token. The tool [checks the signature, issuer and expiry](https://www.rfc-editor.org/rfc/rfc9068.html#section-4).
It also checks the [audience](https://www.rfc-editor.org/rfc/rfc9700.html#section-2.3),
which identifies the service the token is meant for. A token meant only for
a calendar tool would fail this check.

Finally, the tool checks whether Alice may read ABC. If she can, it returns
the price to the agent and the app shows it to Alice.

**The session and the access token have separate lifetimes.** Suppose the
app keeps Alice signed in for two hours, while each access token lasts
five minutes. Alice can keep using the app without signing in each time.
If someone copies the token, its [short lifetime](https://www.rfc-editor.org/rfc/rfc6750.html#section-5.3)
limits how long they can use it. We chose these times for the example.
A quick lookup finishes well within both.

### Open-source examples

You can use the services you already have. Here are a few ways to build
the setup above with open-source software.

| Part of the setup | One way to implement it |
| --- | --- |
| Sign-in and token issuance | [Keycloak](https://www.keycloak.org/securing-apps/oidc-layers) can sign Alice in and issue an access token intended for the quote tool. |
| Go web application | [go-oidc](https://github.com/coreos/go-oidc) can verify the ID token. [Go's OAuth 2.0 package](https://pkg.go.dev/golang.org/x/oauth2) can exchange the code and request a new access token. |
| Permission checks | You can keep the rules in your code or ask [Open Policy Agent](https://www.openpolicyagent.org/docs) whether Alice may read ABC. The app and tool enforce the answer. |
| Connection between the app and tool | [Istio](https://istio.io/latest/docs/concepts/security/) can use certificates to let each service verify the other's identity and encrypt traffic between them (mutual TLS). The tool still checks Alice's permissions. |

These projects are optional. You won't need to install any of them to run
the example in this guide. For a concrete setup, see
[Renew access for an agent with Keycloak, Istio and OPA](./SECURITY_KEYCLOAK_ISTIO_IMPLEMENTATION_GUIDE.md).

## Why does the second lookup fail?

Now Alice asks the agent for a report.

> “Look up the price of ABC. Before you finish the report, check the price
> again so I have the latest number.”

Suppose the app gets a fresh access token when the report starts. It
gives the agent that token once. Every quote lookup in this report then
uses the same copy.

```text
Minute 0    The report starts. Alice is signed in.
Minute 2    The tool accepts the token and returns the price.
Minute 5    The token expires while the agent writes the report.
Minute 8    The agent sends the same token. The tool replies 401 Unauthorized.
```

Alice is still signed in. She still has permission to read ABC. So why
does the tool [reject the request](https://www.rfc-editor.org/rfc/rfc6750.html#section-3.1)?
The tool only sees the expired access token. It never sees Alice's browser
session.

Here's how this happens in TruvaG3.
[`orchestration.WithOAuthToken`](https://github.com/truvaagents/truva-g3/blob/main/orchestration/orchestrator.go)
stores a token string in the request's Go context. By default, the
executor reads that string for each call. Even if the app renews
Alice's token in its session store, the report still has the original
string.

Let's change when the agent gets its token. We'll also see what happens
if Alice loses permission while the report is in progress.

## How does the agent get a new token?

You give TruvaG3 a [`CredentialProvider`](https://github.com/truvaagents/truva-g3/blob/main/orchestration/credentials.go).
It's a Go interface with one method, `Authorize`. You implement that
method in your reporting app, alongside the agent.

The executor is the part of TruvaG3 that sends the request. Once you
configure a provider, the executor prepares the exact tool call and asks
`Authorize` for the headers to send. We'll call this a **protected call**.
The browser and quote tool work as before.

At minute 8, your provider checks whether Alice can still read ABC.
If she can, it reuses a valid token or asks the identity service for a
new one. It returns an `Authorization` header. TruvaG3
checks the header and sends the request.

```text
Your agent asks for the price of ABC
    |
    v
TruvaG3 prepares the request
    |
    v
Your provider checks permission  ---- denied ----> Stop here
    |
    | allowed
    v
Your provider returns a header with a current token
    |
    v
TruvaG3 sends the request to the quote tool
    |
    v
The tool checks the token and returns the price
```

The agent gets the right token **before** it makes the second lookup.
It doesn't have to wait for a 401 and try again. You can reuse the same
provider across several agents.

**When can you skip this?** [Passing a token through](./OAUTH_SECURITY_GUIDE.md#scenario-1-user-token-pass-through)
may be enough if it lasts for the whole task, is meant for the receiving
tool and permits the requested action. Use a provider when the task can
outlive the token or you need to check each call separately.

## Run a local example

You'll need Go 1.27.5 or newer, a copy of the framework that includes
`orchestration/credentials.go` and a terminal that can run Go tests.
If you're new to the project, the [Getting Started guide](../getting-started.md)
introduces agents and tools.

We'll start after Alice has signed in. The test supplies her permissions,
simulates the token service and runs a quote tool on your computer. It
uses a test clock so you can see minute 8 without waiting eight minutes.
You won't need a browser session, a model, Kubernetes or real credentials.

### First, try the example that comes with TruvaG3

From the repository root, run the following command.

```bash
(cd orchestration && go test -count=1 -run '^ExampleCredentialProvider$' -v .)
```

Look for `--- PASS: ExampleCredentialProvider`. The
[example](https://github.com/truvaagents/truva-g3/blob/main/orchestration/credentials_example_test.go)
calls `Authorize` directly to check that an allowed lookup gets a header.
It then calls the workflow executor to check that a trade is refused
before any network request leaves the process.

### Now watch what reaches the tool

Let's give the agent a real HTTP server to call on your computer. The
server plays the role of the quote tool. It returns made-up prices, counts
every request and expects a different test token on the second lookup.
We'll use the [workflow executor](https://github.com/truvaagents/truva-g3/blob/main/orchestration/workflow_executor.go)
directly. We supply the tool's address, so `CallService` doesn't need
discovery. Passing `nil` for the logger turns off logging for this
executor. It sends real HTTP requests to the local server. The clock
and the tokens are simulated.

Run these commands from the repository root. Keep the same terminal open
so you can use `$demo` again.

```bash
cd orchestration
demo=$(mktemp -d)
printf '%s\n' "$demo/quote_test.go"
```

Open the file path printed above in your editor. Copy the complete example
below into that new file and save it. We'll walk through the important parts
after you run it.

<details>
<summary>Complete example for quote_test.go</summary>

```go
package security_test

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

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/orchestration"
)

type grantKey struct{}

type quoteGrant struct {
    readURL      string
    currentToken func(context.Context, orchestration.CredentialRequest) (string, error)
}

type quoteProvider struct{}

func (quoteProvider) Authorize(
    ctx context.Context, call orchestration.CredentialRequest,
) (http.Header, error) {
    grant, ok := ctx.Value(grantKey{}).(quoteGrant)
    if !ok || grant.currentToken == nil {
        return nil, orchestration.ErrExecutionAuthorityLost
    }

    abc := sha256.Sum256([]byte(`{"symbol":"ABC"}`))
    if call.CallID == "" || call.Attempt < 1 ||
        call.Operation != "quotes.read" || call.Method != http.MethodPost ||
        call.URL != grant.readURL || call.BodySHA256 != abc {
        return nil, orchestration.ErrActionDenied
    }

    token, err := grant.currentToken(ctx, call)
    if err != nil {
        return nil, err
    }
    if token == "" {
        return nil, orchestration.ErrCredentialUnavailable
    }
    return http.Header{"Authorization": {"Bearer " + token}}, nil
}

func credentials() orchestration.CredentialConfig {
    return orchestration.CredentialConfig{
        Provider:        quoteProvider{},
        AllowedHeaders:  []string{"Authorization"},
        RequiredHeaders: []string{"Authorization"},
    }
}

func TestQuoteAccess(t *testing.T) {
    // The local tool expects a different test token on its second request.
    var received atomic.Int32
    tool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        n := received.Add(1)
        want := fmt.Sprintf("Bearer demo-%d", n)
        if r.Method != http.MethodPost || r.URL.Path != "/read" ||
            r.Header.Get("Authorization") != want {
            http.Error(w, "unexpected request", http.StatusForbidden)
            return
        }
        w.Header().Set("Content-Type", "application/json")
        _, _ = fmt.Fprintf(w, `{"symbol":"ABC","price":%d}`, 100+n)
    }))
    defer tool.Close()

    addr := tool.Listener.Addr().(*net.TCPAddr)
    service := &core.ServiceRegistration{
        Name: "quotes", Address: addr.IP.String(), Port: addr.Port,
    }
    executor, err := orchestration.NewWorkflowExecutorWithCredentials(nil, nil, credentials())
    if err != nil {
        t.Fatal(err)
    }

    // Only the test controls time. Real applications check with their issuer.
    var minute atomic.Int32
    grant := quoteGrant{
        readURL: tool.URL + "/read",
        currentToken: func(ctx context.Context, call orchestration.CredentialRequest) (string, error) {
            if err := ctx.Err(); err != nil {
                return "", err
            }
            now := minute.Load()
            if now >= 9 {
                return "", orchestration.ErrExecutionAuthorityLost
            }
            if now >= 5 {
                return "demo-2", nil
            }
            return "demo-1", nil
        },
    }
    ctx := context.WithValue(t.Context(), grantKey{}, grant)

    steps := []struct {
        minute    int32
        action    string
        symbol    string
        wantErr   error
        wantCalls int32
    }{
        {2, "read", "ABC", nil, 1},
        {8, "read", "ABC", nil, 2},
        {8, "trade", "ABC", orchestration.ErrActionDenied, 2},
        {9, "read", "ABC", orchestration.ErrExecutionAuthorityLost, 2},
    }
    for _, step := range steps {
        minute.Store(step.minute)
        input := map[string]any{"symbol": step.symbol}
        result, err := executor.CallService(ctx, service, step.action, input)
        if !errors.Is(err, step.wantErr) {
            t.Fatalf("minute %d, expected %v, got %v", step.minute, step.wantErr, err)
        }
        got := received.Load()
        if got != step.wantCalls {
            t.Fatalf("expected %d calls to the tool, got %d", step.wantCalls, got)
        }
        var outcome string
        if err == nil {
            price, ok := result["price"].(float64)
            if !ok || result["symbol"] != step.symbol || price != float64(100+got) {
                t.Fatal("unexpected quote")
            }
            outcome = fmt.Sprintf("price %.0f", price)
        } else {
            outcome = step.wantErr.Error() // Print only the known error category.
        }
        t.Logf("minute %d | %s %s | %s | tool calls %d",
            step.minute, step.action, step.symbol, outcome, got)
    }
}
```

</details>

Back in your terminal, run the test.

```bash
go test -race -count=1 -run '^TestQuoteAccess$' -v "$demo/quote_test.go"
```

You should see these lines, along with Go's file names and line numbers.

```text
minute 2 | read ABC | price 101 | tool calls 1
minute 8 | read ABC | price 102 | tool calls 2
minute 8 | trade ABC | protected action denied | tool calls 2
minute 9 | read ABC | execution authority lost | tool calls 2
--- PASS: TestQuoteAccess
```

**Why does the count stop at two?**

- The tool returned 101 at minute 2 and 102 at minute 8. It checked for
  `demo-1` on the first call and `demo-2` on the second. Both checks passed.
- Alice can read a price but has no permission to trade. The provider
  stopped the trade before the tool received it.
- At minute 9, the test simulates Alice losing access. The provider
  returns an error before the tool receives another request.

The test shows that the executor asks for credentials on each call.
Our test clock chooses which token to return. In a real app, your code
decides whether it can renew an expired token or must stop because Alice
lost access.

## How the example works

Look for `executor.CallService` near the end of `quote_test.go`. That's
the line that asks TruvaG3 to call the tool. Each row in `steps` makes a
separate call. That's why the test can try the last lookup after the trade
was denied. In a single protected workflow, a denial stops new steps.

How does TruvaG3 decide whether to send each request? It calls the one
method in this interface, defined in the `orchestration` package.

```go
type CredentialProvider interface {
    Authorize(context.Context, CredentialRequest) (http.Header, error)
}
```

You don't need to declare this interface yourself. Your `quoteProvider`
already implements it. Let's walk through what that method does.

### Step 1. Tell the agent what this user can do

Alice may look up ABC as often as needed for this report. We call that
permission a **grant**.

```go
type grantKey struct{}

type quoteGrant struct {
    readURL      string
    currentToken func(context.Context, orchestration.CredentialRequest) (string, error)
}
```

`readURL` is the address of the tool we trust. `currentToken` is the
function we call to get a token for this user. Both belong to our example
application. In the test, the function looks at the clock. In your app,
it can ask your own token service.

In Go, a context travels with a request as it passes from one function to
another. We use it to carry Alice's grant.

```go
ctx := context.WithValue(t.Context(), grantKey{}, grant)
```

Why put it there? Two people can ask the same agent for a report at the
same time. Each request has its own context, so each lookup uses the right
person's grant. Our provider uses `grantKey{}` to find that grant in the
context. We defined the key type in our app.

### Step 2. Check what the agent is about to send

Look at `quoteProvider.Authorize`. TruvaG3 passes it two things. The
context tells us whose grant to use. The `CredentialRequest` tells us
what the agent is about to do.

First, find Alice's grant. If it's missing, stop here.

```go
grant, ok := ctx.Value(grantKey{}).(quoteGrant)
if !ok || grant.currentToken == nil {
    return nil, orchestration.ErrExecutionAuthorityLost
}
```

Now compare the call with what Alice is allowed to do.

```go
abc := sha256.Sum256([]byte(`{"symbol":"ABC"}`))
if call.CallID == "" || call.Attempt < 1 ||
    call.Operation != "quotes.read" || call.Method != http.MethodPost ||
    call.URL != grant.readURL || call.BodySHA256 != abc {
    return nil, orchestration.ErrActionDenied
}
```

`CallService` joins the service name (`quotes`) and the action (`read`)
to form `quotes.read`. It sends a `POST` to `/read` with the inputs
encoded as JSON. That still leaves one question. **Which stock?**

`BodySHA256` is a fingerprint of the exact JSON the agent is about to send.
We compare it with the fingerprint of `{"symbol":"ABC"}`. Asking for XYZ
changes that fingerprint, even when the tool, address and operation are
identical. The provider also checks that the request goes to our trusted
address using HTTP `POST`. We'll come back to `CallID` and `Attempt`
[when we look at simultaneous calls](#authorize-the-resolved-call).

### Step 3. Return the header the tool expects

Only now does our provider ask for a token.

```go
token, err := grant.currentToken(ctx, call)
if err != nil {
    return nil, err
}
if token == "" {
    return nil, orchestration.ErrCredentialUnavailable
}
return http.Header{"Authorization": {"Bearer " + token}}, nil
```

The tool expects the word `Bearer` followed by a space and the token in
the HTTP `Authorization` header. Your code returns the complete header.
The executor copies and checks the headers, then sends the request.
Return a fresh header map for each call and leave it unchanged after
returning it. Let the executor send the tool request.

### Try it yourself

What happens if the agent asks for a different stock while the user can
still read ABC? In `steps`, add this row just **before** the minute 9 row.

```go
{8, "read", "XYZ", orchestration.ErrActionDenied, 2},
```

Save the file and run the same `go test` command again. You should see
one extra line.

```text
minute 8 | read XYZ | protected action denied | tool calls 2
```

Alice can still read ABC. The change from ABC to XYZ alone was enough to
stop the call. That's why checking the tool name alone would miss an
important part of the user's permission.

## Wire an existing agent

You now have a provider that works with a test tool. Where would you put
it in your own agent?

The [Travel chat agent](https://github.com/truvaagents/truva-g3/tree/main/examples/travel-chat-agent)
shows where to make two changes. Open
[chat_agent.go](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/chat_agent.go)
and look for `InitializeOrchestrator` and `ProcessQuery`. The Travel
example in **this framework repository** creates an orchestrator and
passes it a request context. It doesn't configure a credential provider.
The [Travel deployment on GKE](./SECURITY_KEYCLOAK_ISTIO_IMPLEMENTATION_GUIDE.md#how-the-travel-agent-uses-this-setup)
uses a separate implementation with opt-in renewal for a single message.

The snippets below use our quote example to show what to add at those
two points. They assume you already have an agent. If you're starting
from scratch, see the [Agent Development Guide](../building/AGENT_DEVELOPMENT_GUIDE.md#initializeorchestrator-method).

### When the agent starts

Start with a file called `provider.go` in the same Go package as your
agent. That way the handler and the provider can share the private
`grantKey` and `quoteGrant` types.

From the example, take the types, the `Authorize` method and the
`credentials` helper. Use the same `context`, `crypto/sha256`, `net/http`
and `orchestration` imports. Leave the test server and clock in the test.
Replace the ABC rule with the operations, addresses and inputs your
application allows.

The `credentials` helper in our example tells TruvaG3 which headers the
provider may supply and which ones must be present.

```go
func credentials() orchestration.CredentialConfig {
    return orchestration.CredentialConfig{
        Provider:        quoteProvider{},
        AllowedHeaders:  []string{"Authorization"},
        RequiredHeaders: []string{"Authorization"},
    }
}
```

Why list `Authorization` twice? `AllowedHeaders` says the provider may
set that header. `RequiredHeaders` says to stop the call if it's missing.
A provider that also sends an optional proof could list that second header
only in `AllowedHeaders`.

Add the configuration to `deps` where you already set up discovery and
the model client. This helper uses the `orchestration` import from the
example and assumes you've already resolved your agent's configuration.

```go
func newAgent(
    config *orchestration.OrchestratorConfig,
    deps orchestration.OrchestratorDependencies,
) (*orchestration.AIOrchestrator, error) {
    cfg := credentials()
    deps.Credentials = &cfg
    return orchestration.CreateResolvedOrchestrator(config, deps)
}
```

Travel uses `CreateOrchestrator`. You can keep that constructor and add
the same two lines just before calling it. Check the returned error before
starting the agent. Keep your existing shutdown code.

**If your agent needs this protection, always set `deps.Credentials`.**
Leaving it empty selects the default token behavior. An invalid provider
configuration returns an error matching `ErrInvalidOrchestratorConfig`.

### When a user asks a question

When Alice asks for a report, her browser sends two different kinds of
information. The sign-in cookie lets your app find her authenticated
session. A chat ID tells it which conversation she wants to open. Even
someone who knows Alice's chat ID must still prove they can access it.

**First, check sign-in.** In [the sign-in flow](#how-alice-signs-in),
your app verified Alice's ID token and created a server-side session.
For this example, it set an opaque session ticket in a cookie called
`__Host-session` with `Secure`, `HttpOnly`, `Path=/` and no `Domain`.
Use your application's existing cookie and protect these POST routes
against cross-site request forgery before calling the handlers.

Add these helpers to `provider.go` alongside `grantKey` and `quoteGrant`.
They use `context` and `net/http`. You supply two lookups.

- `lookupSession(ctx, ticket)` returns a session value and a boolean.
  Reject unknown, expired or revoked tickets. The session's `userID` is
  your stable, unique account ID, established at sign-in.
- `grantFor(ctx, session)` returns a `quoteGrant` and a boolean. Check
  the user's current permissions for this report. Bind `currentToken` to
  this exact session and recheck access for each proposed call. If either
  lookup fails, return false and stop. Never fall back to a shared token.

```go
func requestAccess(r *http.Request) (string, quoteGrant, bool) {
    cookies := r.CookiesNamed("__Host-session")
    if len(cookies) != 1 || cookies[0].Value == "" {
        return "", quoteGrant{}, false
    }
    session, ok := lookupSession(r.Context(), cookies[0].Value)
    if !ok || session.userID == "" {
        return "", quoteGrant{}, false
    }
    grant, ok := grantFor(r.Context(), session)
    if !ok || grant.currentToken == nil {
        return "", quoteGrant{}, false
    }
    return session.userID, grant, true
}

func withGrant(ctx context.Context, grant quoteGrant) context.Context {
    return context.WithValue(ctx, grantKey{}, grant)
}
```

If trusted middleware already verified the session, read its result
from the request context instead. Never construct a grant from
`X-User-ID`, a chat ID, browser-supplied metadata or the model's plan.
A gateway that supplies identity must strip caller-supplied identity
headers and authenticate itself to your app. Block direct access that
could bypass those checks.

**Next, pass the grant into the agent.** Here's where the helpers fit
in the [Agent Development Guide](../building/AGENT_DEVELOPMENT_GUIDE.md#verify-the-caller-before-running-a-tool).
For your own agent, replace the quote-specific grant and policy with
the operations your application allows.

| Handler | Check before doing work | Attach the grant |
| --- | --- | --- |
| [JSON](../building/AGENT_DEVELOPMENT_GUIDE.md#non-streaming-handler-processrequest) | Call `requestAccess(r)` and stop if it fails. | Set `ctx = withGrant(ctx, grant)` immediately before `orch.ProcessRequestWithExecution(ctx, req.Request, req.Metadata)`. |
| [Streaming](../building/AGENT_DEVELOPMENT_GUIDE.md#sse-handler) | Call `requestAccess(r)` before opening the stream. Verify that the signed-in user owns any supplied chat ID before reading history or saving a message. | Set `ctx = withGrant(ctx, grant)` just before `ProcessWithStreaming`. It passes that context to `ProcessRequestStreamingWithExecution`. |

Travel's `ProcessQuery` already passes `metadata` to `ProcessRequest`.
Keep that argument when switching to `ProcessRequestWithExecution`.
Travel's `ProcessWithStreaming` already uses the streaming version.

Set up the provider **once per agent** and supply the verified grant
**once per request**. The executor calls `Authorize` before each attempt
to contact a tool or another agent. Several calls can run at once. Keep
each user's grant in the request context and protect any shared token
cache against concurrent access.

If several agents need the same rules, move the provider and grant types
into a shared Go package. Export a helper to build the configuration and
another to attach a verified grant to a context. The context key can
stay private.

## What should replace the test clock?

First decide which service holds Alice's refresh token. If your web
application owns the session, it can renew the token itself. If a sign-in
proxy owns the session, your application needs a way to ask for the
current access token. In both cases, `currentToken` should follow these
steps for every attempt.

1. Check that Alice can still read ABC. If her grant expired or was
   revoked, return `orchestration.ErrExecutionAuthorityLost`.
2. If you have a valid access token for Alice and this tool, reuse it.
   Otherwise, your app can ask the identity service for a new one. If
   the app received an [OAuth refresh token](https://www.rfc-editor.org/rfc/rfc6749.html#section-1.5),
   keep it on the server and send it only to the identity service. Only
   the access token goes to the quote tool.
3. Pass `ctx` to your token service so that it can stop if the request
   times out or the user cancels it. Check the grant again before you
   return the token.

When a provider returns `ErrExecutionAuthorityLost`, TruvaG3 signals
other credential checks and retry waits in the same run to stop. Your
code must honor `ctx.Done()` for that to work. Requests already sent
keep their own deadlines and can still finish. Check their results.

If your app learns about a revocation outside `Authorize`, it can cancel
the parent context. That also interrupts requests in progress. Check with
the receiver before repeating any action whose outcome is unknown.

TruvaG3 calls your code when it needs a credential. It doesn't start a
background refresh timer. If your login service requires renewal while
the agent is idle, your application handles that too.

### Who owns renewal during a long request?

Imagine the sign-in proxy keeps the refresh token. Alice's report is
still running, so her tab makes a small authenticated request every
minute. The proxy can renew the access token on one of those requests.
The gateway asks a service called a **credential broker** to verify
the new access token and link it to Alice's existing session. The
agent never receives the refresh token.

Before planning, the agent opens the report with the broker. It gets
a temporary reference called a handle. At minute 8, `currentToken`
presents that handle and the exact call. The broker checks the agent's
identity, Alice's session and the report deadline before returning a
current access token. The destination still checks whether Alice may
perform the requested operation. Renewing a token doesn't extend the
report deadline. If Alice signs out, revoke the binding and stop issuing
credentials.

The [companion tutorial](./SECURITY_KEYCLOAK_ISTIO_IMPLEMENTATION_GUIDE.md)
walks through this setup, including a second tool, a permission change
and a test that distinguishes a rejected request from a blocked send.
You can use a different identity service or keep renewal in your own
app without changing the framework interface.

### Can I just refresh the browser session?

A new browser session can help with the next request. The report already
in progress still has its original Go context. Updating a shared token
with `SetOAuthToken` also leaves a token in that context unchanged.

Once you configure a provider, protected calls use its headers. They ignore
`WithOAuthToken`, `SetOAuthToken`, `OAuthToken` and `TRUVAG3_OAUTH_TOKEN`.
For a shared service token on the default path, see
[Runtime Token Refresh](./OAUTH_SECURITY_GUIDE.md#runtime-token-refresh).

### What if the report runs tomorrow?

A [scheduled task](../orchestration/SCHEDULED_TASKS_GUIDE.md) arrives
as a new request. The [scheduled endpoint](https://github.com/truvaagents/truva-g3/blob/main/orchestration/scheduled_endpoint.go)
passes that request's context to `ProcessRequest`. It has no copy of
Alice's original browser context.

Your application must check that Alice still authorizes the scheduled
work and attach a verified grant to the new context. In our example,
`quoteProvider` returns `ErrExecutionAuthorityLost` if that grant is
missing. Saving today's token won't establish permission for tomorrow.

## Authorize the resolved call

The model may decide which tools it needs only after it starts writing the
report. That's why you check the user's permission at the start and then
check the exact request again in `Authorize`.

### What if two calls look identical?

Imagine Alice has permission for **one** paid quote. The planner asks for
the same price twice at the same time. Both requests have the same address
and body. How do you tell them apart?

TruvaG3 assigns each call a distinct `CallID` before starting parallel work.
Your application can record which call used Alice's permission. Check and
record that decision in one operation so two calls can't both claim it.
If you can't tell which call is allowed, deny it. An ID by itself says
nothing about what Alice may do.

In a workflow batch, `CredentialRequest.CallID` is generated by the
executor. The `CallID` on each result echoes the ID you supplied to
`BatchCall`. The [batch test](https://github.com/truvaagents/truva-g3/blob/main/orchestration/credential_batch_test.go)
shows how the provider distinguishes two calls even if the supplied IDs
are the same.

When a retry is allowed, the executor keeps the same `CallID` and
increments `Attempt`, starting at 1. Check the actual request every time.
For example, a corrected stock symbol needs a fresh decision. A provider
refusal counts as an attempt and stops the call before dispatch.

### Choose headers and protect the connection

If your tools use signed requests, your provider can return a proof header.
Declare its name in both header lists. `CredentialRequest` gives your
signer a fingerprint of the body. If your signer needs the raw body or
other request headers, this interface cannot supply them.

Give each header one owner. Keep provider headers out of the headers you
forward from a caller. Also check the headers your tracing library writes.
For example, if tracing sets `X-B3-TraceId`, choose a different name for
your proof. Return one nonblank value per header with no extra spaces
around it. To change the names, create a new executor.

Both the [smart executor](https://github.com/truvaagents/truva-g3/blob/main/orchestration/executor.go)
and the [workflow executor](https://github.com/truvaagents/truva-g3/blob/main/orchestration/workflow_executor.go)
build `http://` URLs. The example uses made-up tokens on your computer.
**Adding a provider does not encrypt the connection.** Before using real
credentials, verify how your deployment protects traffic and checks the
receiving service's identity. A service mesh with mutual TLS is one option.

Protected calls use a dedicated HTTP transport. The executor checks for
header conflicts after tracing runs, then attaches the provider's headers.
Changes to `http.DefaultTransport` and proxy environment variables won't
configure this transport.

Each receiving tool or agent must verify the credential and check access.
An agent that calls another tool needs its own verified grant. Keep
credentials out of prompts, saved plans, logs and tool responses, including
error messages.

## Handle failures

**Did the tool receive a request?** Start there. Sending a second request
could repeat an action the tool already completed.

### My provider never runs

Check that you set `deps.Credentials` before creating the orchestrator.
Then check which service you're calling. The built-in smart and workflow
executors use the provider when they call agents and tools. Model calls,
service discovery, health checks and your own HTTP clients use separate
settings.

### My provider ran, but the tool saw nothing

Check the operation, URL, HTTP method and exact JSON. For instance,
`{"symbol":"ABC"}` and `{"symbol": "ABC"}` have different fingerprints
because the second has an extra space. A smart executor calling another
agent can also wrap the input in `data`. Check the actual format before
calculating the expected fingerprint.

If the input matches, check for a missing required header or a conflict
with tracing. Both can stop a call before it leaves the agent.

### My tool returned 401 or 403

A service or gateway refused the request. Check who issued the token,
which service it was meant for and what it permits. On the protected
path, a 401, 403 or 3xx response stops the call with `ErrActionDenied`.
The executor won't follow a redirect. The orchestrator stops planning
so the model can't substitute another tool after a denial.

### Which error should my application handle?

Use `errors.Is` with the errors in `orchestration`. Your provider can
return the first three. If it panics or returns an unrecognized error,
TruvaG3 reports `ErrCredentialUnavailable`. Also check for
`context.Canceled` and `context.DeadlineExceeded` if the request stopped
while waiting for credentials.

| Error | What to do |
| --- | --- |
| `ErrActionDenied` | Check the action and the headers. A local refusal can happen before any send. A 401, 403 or redirect means an HTTP response came back. |
| `ErrExecutionAuthorityLost` | Stop the run. Pending credential checks and retry waits are cancelled. Check the results of calls already sent. |
| `ErrCredentialUnavailable` | Check the token service and the deadline. Your application decides whether it is safe to try again. |
| `ErrDispatchUncertain` | The executor handed the request to the HTTP transport and couldn't confirm the outcome. Check the receiver before sending again. |

More than one error can apply. For example, Alice can lose access while a
previous call still has an unknown outcome. Keep both facts. For smart
calls, `StepResult.DispatchCount` counts handoffs to the HTTP transport.
For a protected workflow, read `StepExecution.DispatchCount` alongside
`Attempts`. If the first call returns HTTP 503 and the provider denies the
retry, you'll see two attempts and one dispatch. A count of zero means
the executor made no handoff. A nil count means the record has no
measurement, as with older workflows. A positive count alone cannot tell
you whether the tool ran. Check the receiver before trying again.
For a batch of workflow calls, check `ServiceCallResult.Cause` on each result.
See [protected call failures](../orchestration/ERROR_HANDLING_GUIDE.md#protected-call-failures).

**What should the caller see?** The Agent Development Guide shows
[one way to map failures to JSON and streaming events](../building/AGENT_DEVELOPMENT_GUIDE.md#report-a-protected-call-failure).
Both handlers call `orchestration.ExecutionRequestID` with the response
and execution record before handling errors. A failed call can still have
a `request_id` even when there is no response. Use it to find the run.
A separate `trace_id` can link several runs. Either ID may be absent.

Check for an uncertain outcome before offering a new sign-in or a retry.
Never automatically repeat a request after `ErrDispatchUncertain`, even
if Alice has since signed in again.

## Before you enable a credential provider

Check how your agent handles approvals, workflows, cached answers and tool
responses.

- **Human approval.** Keep required reviews in place. The orchestrator
  rejects `HITL.Enabled` together with `deps.Credentials` at startup.
  A protected `SmartExecutor` also rejects an interrupt controller,
  resume mode, a plan override, pre-resolved parameters or completed
  steps supplied by the application.
  See [human approval limits](../orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md#protected-execution).
- **Workflows.** Use `NewWorkflowEngineWithCredentials` with discovery and a
  state store. Protected workflows reject `RequireApproval`, `ValidateOutput`
  and nested `parallel` steps. A denial stops new steps even with `continue`.
  Steps already running can finish. Untouched steps are marked skipped. See
  [protected workflow calls](../orchestration/ORCHESTRATION_MODES_GUIDE.md#65-protected-workflow-calls).
- **Cached answers.** For protected runs the orchestrator disables response
  cache reads before planning. A hook can still make an explicit policy
  decision. Review [your own hooks](../orchestration/PIPELINE_HOOKS_GUIDE.md#protected-requests)
  for other ways to return or store answers.
- **Tool responses.** Both executors expect a JSON object. A workflow call
  requires HTTP 200. A smart call accepts any 2xx status with a JSON object.
  For example, an empty 204 response leaves the outcome uncertain in both.

For exact field names and constructors, see the
[API reference](../reference/API_REFERENCE.md#per-call-credentials).
When you're ready to test your provider, the
[provider tests](https://github.com/truvaagents/truva-g3/blob/main/orchestration/credential_provider_conformance_test.go)
show how to try both a token service and a signer. The
[HTTP tests](https://github.com/truvaagents/truva-g3/blob/main/orchestration/credential_transport_integration_test.go)
check what actually reaches the tool.
