# OAuth & Custom Header Propagation Guide

Choose how your agent authenticates calls to other agents and tools. Most
examples below use the default bearer token path. If work can outlive the
token, start with the [Security Implementation Guide](./SECURITY_IMPLEMENTATION_GUIDE.md).

> **Reference Example**
>
> The Travel agent shows where to supply dependencies. The OAuth changes
> below are illustrative. The agent does not enable a credential provider.
> - **Agent**: [`examples/travel-chat-agent/`](https://github.com/truvaagents/truva-g3/tree/main/examples/travel-chat-agent)
> - **Frontend**: [`examples/chat-ui/index.html`](https://github.com/truvaagents/truva-g3/blob/main/examples/chat-ui/index.html)
>
> See `InitializeOrchestrator` in [chat_agent.go](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/chat_agent.go).

---

## Table of Contents

- [What Problem Does This Solve?](#what-problem-does-this-solve)
- [Quick Start](#quick-start)
- [Core Concepts](#core-concepts)
- [Credentials for long-running calls](#credentials-for-long-running-calls)
- [Scenario 1: User Token Pass-Through](#scenario-1-user-token-pass-through)
- [Scenario 2: Machine-to-Machine (M2M) Authentication](#scenario-2-machine-to-machine-m2m-authentication)
- [Custom Header Propagation](#custom-header-propagation)
- [Configuration Reference](#configuration-reference)
- [Security Architecture](#security-architecture)
- [Adding OAuth to the Travel Chat Agent](#adding-oauth-to-the-travel-chat-agent)
- [Runtime Token Refresh](#runtime-token-refresh)
- [Workflow Engine Support](#workflow-engine-support)
- [Troubleshooting](#troubleshooting)
- [Production Deployment](#production-deployment)
- [Summary](#summary)

---

## What Problem Does This Solve?

The built-in executors call agents and tools over HTTP. A typical request without authentication looks like this.

```
POST /process HTTP/1.1
Host: weather-tool:8080
Content-Type: application/json
X-TruvaG3-Request-ID: orch-1768510279883440759

{"query": "weather in Tokyo"}
```

Suppose the weather tool now requires an access token. Your agent has
to decide whose permission to use. A nightly forecast might run under
the service's own identity. A request for Alice's private travel plans
needs Alice's permission.

A bearer token lets whoever holds it use the permissions it carries.
**Keep token values out of source code, checked-in configuration, shell
commands and logs.** Obtain them at runtime. Send them only to intended
recipients over HTTPS or an equivalently protected connection. See
[OAuth bearer token safeguards](https://www.rfc-editor.org/rfc/rfc6750.html#section-5.3).

Here is the same request with authentication and tenant information.
The token is redacted. The tenant comes from the application's verified
account information.

```http
POST /process HTTP/1.1
Host: weather-tool:8080
Content-Type: application/json
Authorization: Bearer [redacted]
X-Tenant-ID: tenant-42
X-Correlation-ID: req-abc-123
X-TruvaG3-Request-ID: orch-1768510279883440759

{"query": "weather in Tokyo"}
```

### When Should You Use This?

**OAuth Bearer Token** - use when:
- Your tools/services require JWT or opaque OAuth tokens
- You're integrating with an identity provider (Keycloak, Auth0, Okta, etc.)
- Services sit behind an API gateway that validates Bearer tokens
- You need service-to-service authentication using `client_credentials` grant

**Custom Header Propagation** - use when:
- Multi-tenant routing via `X-Tenant-ID`
- Distributed tracing across non-OpenTelemetry services via `X-Correlation-ID`
- Audit logging with `X-Request-Source` or `X-User-ID`
- Any custom metadata that downstream services need to see

You don't need both - use whichever applies to your setup. They work independently and together.

---

## Quick Start

### Prerequisites

Before adding OAuth or header propagation, you should have:
- A working TruvaG3 agent with an orchestrator
  - For **streaming agents**: See the [Chat Agent Guide](../memory-and-chat/CHAT_AGENT_GUIDE.md)
  - For **non-streaming agents**: See [`examples/agent-with-orchestration/`](https://github.com/truvaagents/truva-g3/tree/main/examples/agent-with-orchestration)
- At least one tool registered in your service mesh
- An AI provider API key

### Choose who can make the call

| Who is calling? | Where does the credential come from? |
| --- | --- |
| A signed-in user, for a short request | [Verify the user's token](#scenario-1-user-token-pass-through) and attach it only to that request. |
| A service running a shared task | [Obtain a service token](#scenario-2-machine-to-machine-m2m-authentication) from your OAuth client or inject it through a secret manager at startup. |
| A caller whose permissions or token may change during the task | [Use a credential provider](#credentials-for-long-running-calls) to check each outbound attempt. |

The default executor can send the same token to every tool it calls.
Use this approach only if you control which tools the agent can reach
and the token is intended for all of them. If the weather and booking
tools need different tokens, use a provider that checks the destination.

**Before using real credentials**, check how your deployment
[protects the connection](./SECURITY_IMPLEMENTATION_GUIDE.md#choose-headers-and-protect-the-connection).
Both built-in executors construct `http://` URLs. Verify that your
deployment encrypts traffic and authenticates the receiving service,
for example through a service mesh enforcing mutual TLS. Use synthetic
credentials for local tests.

### Try a service call

For a service that requires authentication, have your deployment inject
a short-lived access token as `TRUVAG3_OAUTH_TOKEN`. The
[Kubernetes example](#kubernetes-secrets-for-tokens) shows how to reference
a Secret by name. The value is the access token alone. The executor adds
the `Bearer` prefix.

In your agent's startup function, use this fragment before constructing
the orchestrator. It assumes the function returns an error and imports
`errors`, `strings` and `github.com/truvaagents/truva-g3/orchestration`.

```go
resolved := orchestration.DefaultConfigWithDiagnostics()
if resolved.Err != nil {
    return resolved.Err
}
config := resolved.Config
if strings.TrimSpace(config.OAuthToken) == "" {
    return errors.New("service access token is missing")
}
// Pass config to orchestration.CreateOrchestrator with your existing dependencies.
```

To test the guard, start the agent locally with `TRUVAG3_OAUTH_TOKEN`
unset. Expect the startup error above before any tool call. Then inject
a synthetic credential that your test tool accepts and request the
forecast. Check the result without printing the header.

For a user-facing handler, leave the shared default unset and follow
[Scenario 1](#scenario-1-user-token-pass-through).

---

## Core Concepts

### Two-Layer Resolution

With no credential provider, OAuth tokens and custom headers support two layers of configuration.

```
Layer 1: Config/Instance Level (default for all requests)
    ↓
Layer 2: Context/Per-Request Level (overrides Layer 1)
```

```
                    ┌──────────────────────────┐
                    │   Incoming HTTP Request   │
                    │   Verified user token X   │
                    │  X-Tenant-ID: tenant-42   │
                    └───────────┬──────────────┘
                                │
                    ┌───────────▼──────────────┐
                    │     Your HTTP Handler     │
                    │                           │
                    │  ctx = WithOAuthToken(    │  ← Per-request (Layer 2)
                    │    r.Context(), token)    │
                    │  ctx = WithPropagated     │
                    │    Headers(ctx, headers)  │
                    └───────────┬──────────────┘
                                │
                    ┌───────────▼──────────────┐
                    │      Orchestrator         │
                    │                           │
                    │  config.OAuthToken        │  ← Config default (Layer 1)
                    │  config.PropagatedHeaders │
                    └───────────┬──────────────┘
                                │
                    ┌───────────▼──────────────┐
                    │       Executor            │
                    │                           │
                    │  Merges Layer 1 + Layer 2 │
                    │  Context wins on conflict │
                    └───────────┬──────────────┘
                                │
              ┌─────────────────┼─────────────────┐
              ▼                 ▼                  ▼
        ┌──────────┐     ┌──────────┐      ┌──────────┐
        │ Tool A   │     │ Tool B   │      │ Tool C   │
        │          │     │          │      │          │
        │ Auth: X  │     │ Auth: X  │      │ Auth: X  │
        │ Tenant:42│     │ Tenant:42│      │ Tenant:42│
        └──────────┘     └──────────┘      └──────────┘
```

**Why two layers?**

- **Layer 1 (Config)** holds shared service credentials and headers. Refresh service credentials before they expire.
- **Layer 2 (Context)** is for per-user tokens, per-request correlation IDs, or any header that varies by request. It overrides Layer 1 on key conflict.

### Header Injection Order

The default smart executor applies these headers in order. Context values override configuration for the same custom key.

| Order | Header | Source | Can Override? |
|-------|--------|--------|---------------|
| 1 | `Content-Type: application/json` | Framework | No (reserved) |
| 2 | `Authorization: Bearer ...` | OAuth (context or config) | No (reserved) |
| 3 | Config propagated headers | `config.PropagatedHeaders` | Yes (by step 4) |
| 4 | Context propagated headers | `WithPropagatedHeaders(ctx)` | Yes (wins) |
| 5 | `X-TruvaG3-Request-ID` | Framework tracing | No (reserved) |
| 6 | `X-TruvaG3-Step-ID` | Framework tracing | No (reserved) |

Framework headers (steps 1, 2, 5, 6) are **protected** - propagated headers cannot override them. This prevents accidental breakage of authentication or distributed tracing.

### Thread Safety

The built-in executors use `atomic.Value` for their runtime token and header defaults. You can safely perform these operations.

- Call `SetOAuthToken(token)` from a refresh goroutine while requests are in flight.
- Call `SetPropagatedHeaders(headers)` without stopping the orchestrator.
- Use `WithOAuthToken(ctx, token)` and `WithPropagatedHeaders(ctx, headers)` to derive a separate context for each request.

---

## Credentials for long-running calls

A user starts a turn with a five-minute access token. A tool call at minute
two succeeds. At minute eight the token in that Go context has expired.
Refreshing the browser session or calling `SetOAuthToken` does not replace a
token already in the context. Use an application-owned `CredentialProvider`
when a new call needs a current credential.

### Wire the provider once

Set `OrchestratorDependencies.Credentials` during construction. The
[Security Implementation Guide](./SECURITY_IMPLEMENTATION_GUIDE.md)
walks through the provider, startup wiring and a local HTTP receiver.
Protected calls ignore context and default bearer tokens. Omit the
dependency only where the default behavior is intended.

### Bind each call to the verified user

Pass the verified grant through the execution context. Your provider
[checks the resolved call](./SECURITY_IMPLEMENTATION_GUIDE.md#authorize-the-resolved-call)
and handles renewal. A later scheduled run needs its own authority.

### Check receiver and signing requirements

Review [credential headers and connection security](./SECURITY_IMPLEMENTATION_GUIDE.md#choose-headers-and-protect-the-connection)
and [credential provider requirements](./SECURITY_IMPLEMENTATION_GUIDE.md#before-you-enable-a-credential-provider)
before enabling protection. For rejected credentials or an uncertain outcome,
follow the [protected failure rules](../orchestration/ERROR_HANDLING_GUIDE.md#protected-call-failures).

---

## Scenario 1: User Token Pass-Through

Alice asks your agent for a forecast. Your authentication layer has
verified her access token. Can the agent pass it to the weather tool?
Only if the token is also intended for that tool and grants the requested
access. A token meant only for the agent must stay there. See
[OAuth audience restrictions](https://www.rfc-editor.org/rfc/rfc9700.html#section-4.10.2).

### Step 1: Verify the token before starting work

After CORS preflight and sign-in checks, use this middleware to decide
whether the agent can call the tools on the signed-in user's behalf.
It uses `net/http`, `strings` and the `orchestration` package.

Your application supplies `verifyForTools`. It must validate the access
token, check its issuer, expiry, audience and permissions, and confirm
that it belongs to the signed-in user. Return the raw access token only
on success. Reading a header or removing its prefix does not verify it.

```go
func requireUserToken(next http.Handler, verifyForTools func(*http.Request) (string, bool)) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        token, ok := verifyForTools(r)
        if !ok || strings.TrimSpace(token) == "" {
            http.Error(w, "Access denied", http.StatusForbidden)
            return
        }
        ctx := orchestration.WithOAuthToken(r.Context(), token)
        next.ServeHTTP(w, r.WithContext(ctx))
    })
}
```

### Step 2: Keep the token scoped to this request

Pass the updated `r.Context()` through the handler to the orchestrator.
Keep the user's token out of shared configuration and runtime setters.
A later request from another user can use the same agent instance.

Test a missing or rejected credential. The handler should return 403
without calling the tool. This check matters because
`WithOAuthToken(ctx, "")` leaves the context unchanged. Continuing could
let a call use a shared service token. The tool must also enforce its
own access checks.

### How It Works Internally

The [smart executor](https://github.com/truvaagents/truva-g3/blob/main/orchestration/executor.go)
looks for a nonempty token on the request context first, then checks
its shared default. It adds the `Bearer` prefix when building the
`Authorization` header. With neither token set, it omits the header.

---

## Scenario 2: Machine-to-Machine (M2M) Authentication

For a nightly forecast, the agent can use its own service identity.
Its OAuth client requests an access token with the `client_credentials`
grant. Only the access token goes to the weather tool.

```
Your Agent                     OAuth Provider
     │                              │
     │── client_credentials grant ──│
     │                              │
     │←──── access_token ──────────│
     │                              │
     │── Bearer access_token ──→ Tools
```

### Option A: Inject a service token at startup

Follow the [service call example](#try-a-service-call) if your deployment
supplies a token. Plan for rotation. Updating the Secret alone won't
change a running process's environment.

### Option B: Obtain the token from your OAuth client

If your application manages renewal, use its OAuth client to request a
short-lived token for the intended tools. Keep the client credentials in
your secret manager. The following fragment goes in the startup function
from the [quick start](#try-a-service-call). Keep the lines through
`config := resolved.Config` and replace the check for a missing service
token with the code below.

Here `ctx` is the startup context. Your application supplies
`fetchClientCredentialsToken(ctx)`, which returns the access token,
its remaining lifetime as a `time.Duration`, and an error. Use a bounded
request to your trusted issuer and reject unusable responses.

```go
token, remaining, err := fetchClientCredentialsToken(ctx)
if err != nil || strings.TrimSpace(token) == "" || remaining <= 0 {
    return errors.New("could not obtain a service access token")
}
config.OAuthToken = token
```

### Option C: Update the shared token while the agent runs

If your OAuth client can renew the token, follow
[Runtime Token Refresh](#runtime-token-refresh). `SetOAuthToken` updates
the default for subsequent token lookups. It cannot change a request
already sent or replace a token supplied in the request context.

---

## Custom Header Propagation

Use custom headers for non-secret metadata such as a correlation ID.
They can reach every tool in a run. Keep credentials out of these maps.

### Config-Level Headers (Instance Defaults)

Set headers that apply to every request from this orchestrator instance:

```go
config := orchestration.DefaultConfig()
config.PropagatedHeaders = map[string]string{
    "X-Tenant-ID":      "tenant-42",
    "X-Request-Source":  "travel-agent",
    "X-Environment":    "production",
}
```

### Per-Request Headers (Context Override)

Use tenant and user IDs from your verified session. In this handler
fragment, your application has already checked `tenantID` and generated
`correlationID`. A client-supplied identity header alone is insufficient.

```go
ctx := orchestration.WithPropagatedHeaders(r.Context(), map[string]string{
    "X-Tenant-ID":      tenantID,
    "X-Correlation-ID": correlationID,
})
```

### Adding a Single Header

Keep the headers above and add a feature flag before calling the orchestrator.

```go
ctx = orchestration.AddPropagatedHeader(ctx, "X-Feature-Flag", "new-pricing-v2")
```

### Runtime Header Update

Update config-level headers at runtime (thread-safe):

```go
// Dynamically update propagated headers without restart
orchestrator.SetPropagatedHeaders(map[string]string{
    "X-Tenant-ID":     "tenant-42",
    "X-Environment":   "canary",     // Changed!
    "X-Canary-Weight": "10",         // New!
})
```

---

## Configuration Reference

### Environment Variables

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `TRUVAG3_OAUTH_TOKEN` | string | `""` (empty) | Default M2M bearer token. A context token takes priority. Protected calls ignore this setting. |

> **Note**: Custom headers don't have env vars because Go maps don't map cleanly to a single environment variable. Set them programmatically via `config.PropagatedHeaders`.

### OrchestratorConfig Fields

```go
type OrchestratorConfig struct {
    // ... other fields ...

    // OAuth Bearer Token for service-to-service authentication.
    // Per-request tokens set via WithOAuthToken(ctx) take priority.
    // When neither is set, no Authorization header is sent (backward compatible).
    //
    // Env: TRUVAG3_OAUTH_TOKEN (default: empty)
    OAuthToken string `json:"-"`

    // PropagatedHeaders defines custom headers to inject into all outbound HTTP calls.
    // Per-request headers set via WithPropagatedHeaders(ctx) override on key conflict.
    //
    // No env var. Set programmatically:
    //   config.PropagatedHeaders = map[string]string{"X-Tenant-ID": tenantID}
    PropagatedHeaders map[string]string `json:"-"`
}
```

Both fields are omitted by `json.Marshal`. Never log the full configuration.

### Context Functions

| Function | Description |
|----------|-------------|
| `WithOAuthToken(ctx, token)` | Attach a per-request Bearer token to context |
| `GetOAuthToken(ctx)` | Retrieve the Bearer token from context |
| `WithPropagatedHeaders(ctx, headers)` | Attach per-request custom headers to context |
| `AddPropagatedHeader(ctx, key, value)` | Add a single header (merges with existing) |
| `GetPropagatedHeaders(ctx)` | Retrieve custom headers from context |

### Runtime Setters on AIOrchestrator

| Method | Description |
|--------|-------------|
| `SetOAuthToken(token)` | Update M2M token at runtime (thread-safe) |
| `SetPropagatedHeaders(headers)` | Update config-level headers at runtime (thread-safe) |

### Runtime Setters on WorkflowEngine

| Method | Description |
|--------|-------------|
| `SetOAuthToken(token)` | Update M2M token for workflow executor (thread-safe) |
| `SetPropagatedHeaders(headers)` | Update config-level headers for workflow executor (thread-safe) |

---

## Security Architecture

### Reserved Header Protection

The default path skips the following reserved names in propagated headers.
Protected calls reject propagated credential headers, `Authorization`,
cookies, content and tracing headers, proxy and connection controls, and
routing overrides. Applications can propagate `Idempotency-Key` and
`X-Idempotency-Key` as metadata. Providers cannot set them.

| Reserved Header | Why It's Protected |
|----------------|-------------------|
| `Authorization` | OAuth Bearer token (set by executor's OAuth logic) |
| `Content-Type` | Always `application/json` (set by executor) |
| `X-Truvag3-Request-Id` | Distributed tracing correlation (set by executor) |
| `X-Truvag3-Step-Id` | Step-level correlation for telemetry (set by executor) |
| `X-Workflow-Id` | Workflow correlation (set by workflow executor) |
| `X-Step-Id` | Workflow step correlation (set by workflow executor) |

Matching is **case-insensitive** via `http.CanonicalHeaderKey`. So `authorization`, `AUTHORIZATION`, and `Authorization` are all treated as reserved.

### Why Reserved Headers Matter

The executor owns content type and correlation. Passing `Authorization`
as a custom header cannot replace the executor's credential. The default
path skips that header. Protected calls reject it before invoking the
provider.

### Token Serialization Safety

`OAuthToken` and `PropagatedHeaders` use the `json:"-"` tag.
`json.Marshal(config)` omits them. Formatting a struct for a log or
copying a token into a prompt, error or metadata can still expose it.
Keep these values out of logs, spans and execution records. Report
a fixed error category and check only whether a credential was present.

### Thread-Safe Token Storage

Tokens and headers are stored using `atomic.Value`, which provides lock-free reads:

```go
// SmartExecutor struct (executor.go)
type SmartExecutor struct {
    oauthToken        atomic.Value // stores string
    propagatedHeaders atomic.Value // stores map[string]string
    // ...
}
```

Setter methods make **defensive copies** to prevent external mutation:

```go
func (e *SmartExecutor) SetPropagatedHeaders(headers map[string]string) {
    cpy := make(map[string]string, len(headers))
    for k, v := range headers {
        cpy[k] = v
    }
    e.propagatedHeaders.Store(cpy) // Atomic store of the copy
}
```

This means you can safely mutate the map you passed in after calling `SetPropagatedHeaders` - it won't affect the stored copy.

---

## Adding OAuth to the Travel Chat Agent

Imagine Alice opens Travel chat and asks about Tokyo. You want the
weather tool to check Alice's permissions. Use a user credential for
this flow and leave the shared service token unset.

### Step 1: Check the agent configuration

In [`InitializeOrchestrator`](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/chat_agent.go),
Travel calls `ResolveOrchestratorConfig` with `EnvironmentCompatible`.
That can load `TRUVAG3_OAUTH_TOKEN`. For a user-only deployment, add this
guard immediately after `config := resolved.Config`. The file already
imports `fmt`.

```go
if config.OAuthToken != "" {
    return fmt.Errorf("unexpected shared service token in user-only Travel configuration")
}
```

### Step 2: Protect the chat route

If every reachable tool is an intended recipient of the same token, wrap
the streaming handler with [`requireUserToken`](#step-1-verify-the-token-before-starting-work).
Authenticate before opening the stream. Check chat ownership using the
verified user identity before reading history or writing a message.
The sample's `getUserID(r)` alone cannot establish ownership. See the
[Agent Development Guide's SSE handler](../building/AGENT_DEVELOPMENT_GUIDE.md#sse-handler)
for the order of those checks.

In [`SSEHandler.ServeHTTP`](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/sse_handler.go),
`ctx` comes from `r.Context()`. Travel derives `streamCtx` from it and
passes that to `ProcessWithStreaming`. Keep that chain intact. For
different tool audiences or a trip search that may outlast the token,
[wire a credential provider](./SECURITY_IMPLEMENTATION_GUIDE.md#wire-an-existing-agent)
instead of forwarding the same token.

### Step 3: Verify the browser path

If the browser supplies `Authorization`, check that your CORS preflight
allows it for the intended origin. Travel uses `core.WithCORSDefaults()`
in [`main.go`](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/main.go)
and also sets headers in the SSE handler. Check the effective preflight
response. CORS does not authenticate the user.

Try an allowed request, then a request with the credential missing.
The second request must stop before any session change or tool call.

---

## Runtime Token Refresh

For a shared M2M token on the default path, use a `core.Runnable` so the framework
owns startup, cancellation and shutdown. Per-user renewal belongs in the
[application provider](./SECURITY_IMPLEMENTATION_GUIDE.md#wire-an-existing-agent).

Obtain the first service token before accepting requests. The refresher
requests a new token after 80% of the remaining lifetime has elapsed. Supply the same OAuth client function as in
[Option B](#option-b-obtain-the-token-from-your-oauth-client). Put the
refresher in your agent package with imports for `context`, `strings`, `time`,
`github.com/truvaagents/truva-g3/core` and
`github.com/truvaagents/truva-g3/orchestration`.

```go
type tokenRefresher struct {
    fetch        func(context.Context) (string, time.Duration, error)
    firstWait    time.Duration
    orchestrator *orchestration.AIOrchestrator
    logger       core.Logger
}

func (r *tokenRefresher) Start(ctx context.Context) error {
    wait := r.firstWait
    for {
        if wait > 0 {
            timer := time.NewTimer(wait)
            select {
            case <-ctx.Done():
                timer.Stop()
                return nil
            case <-timer.C:
            }
        }

        token, expiresIn, err := r.fetch(ctx)
        if ctx.Err() != nil {
            return nil
        }
        if err != nil || strings.TrimSpace(token) == "" || expiresIn <= 0 {
            r.logger.Error("Token refresh failed", map[string]interface{}{
                "operation":  "oauth_token_refresh",
                "status":     "error",
                "error_type": "upstream",
                "error":      "could not renew service credential",
            })
            wait = 30 * time.Second
            continue
        }

        r.orchestrator.SetOAuthToken(token)
        r.logger.Info("OAuth token refreshed", map[string]interface{}{
            "operation":  "oauth_token_refresh",
            "status":     "success",
            "expires_in": expiresIn.String(),
        })

        wait = time.Duration(float64(expiresIn) * 0.8)
        if wait <= 0 {
            wait = 30 * time.Second
        }
    }
}
```

In your startup code, register the refresher **before** calling
`framework.Run`. Here `orch` is the orchestrator you created with the
initial token, `remaining` is its remaining lifetime from Option B and
`logger` is your agent's `core.Logger`.

```go
framework.RegisterRunnable(&tokenRefresher{
    fetch:        fetchClientCredentialsToken,
    firstWait:    time.Duration(float64(remaining) * 0.8),
    orchestrator: orch,
    logger:       logger,
})
```

A failed refresh leaves the previous default in place. This example
retries the token request after 30 seconds. The setter has no expiry
check. If your application must stop calls as soon as a credential
expires, enforce that check in a [credential provider](#credentials-for-long-running-calls).

---

## Workflow Engine Support

Use `NewWorkflowEngineWithCredentials` to [protect workflow steps](../orchestration/ORCHESTRATION_MODES_GUIDE.md#65-protected-workflow-calls). The examples below use the default workflow client.

### Service workflows

`NewWorkflowEngine` reads `TRUVAG3_OAUTH_TOKEN` when it creates its HTTP
client. If your application obtains the service token itself, use this
fragment in an error-returning startup function after the successful
[OAuth client call](#option-b-obtain-the-token-from-your-oauth-client).
Use a dedicated service engine and update it when the token rotates.

```go
engine := orchestration.NewWorkflowEngine(discovery, stateStore, logger)
engine.SetOAuthToken(token)
```

### User workflows

Use a separate engine with no service default and keep
`TRUVAG3_OAUTH_TOKEN` unset. After [verifying the user's token](#step-1-verify-the-token-before-starting-work),
pass the updated request context to the engine. The following line
belongs in the wrapped handler with your workflow and inputs.

```go
result, err := engine.ExecuteWorkflow(r.Context(), workflow, inputs)
```

On the default path, both `CallService` and `HealthCheck` look for a
context token first and then a shared token. Health checks never invoke
a credential provider. They skip headers declared by the provider, so a
probe can still send a bearer token from the context or shared default
if the provider does not own `Authorization`.

---

## Troubleshooting

### "My tools still return 401 Unauthorized"

For a protected call, check the returned authorization scheme and destination against the grant. The framework will not replay the call after a 401. For the default bearer path, use these checks.

1. **Check the token source.** `orchestration.GetOAuthToken(ctx) != ""`
   checks only the per-request token. For a service call, check that
   startup loaded the expected secret. Record only a presence flag.
2. **Check the format.** The default executor adds the `Bearer` prefix.
   Supply only the raw access token. A credential provider returns the
   complete header value, including the scheme.
3. **Check the recipient.** Confirm that the issuer intended the token for
   this service and that it has not expired. Keep the token out of logs
   and troubleshooting tickets.

### "My custom headers aren't reaching downstream tools"

1. **Check for reserved headers.** The default path skips propagated `Authorization`, `Content-Type` and framework correlation headers. Protected calls reject collisions with declared credential headers before invoking the provider.

2. **Check that context is passed through.** Make sure the context with headers is the same context used in `ProcessRequest` or `ProcessRequestStreaming`:
   ```go
   // Wrong - ctx without headers
   ctx := context.Background()
   result, err := orch.ProcessRequest(ctx, request, nil)

   // Right - ctx with headers
   ctx := orchestration.WithPropagatedHeaders(r.Context(), headers)
   result, err := orch.ProcessRequest(ctx, request, nil)
   ```

3. **Verify on the receiving side without logging header values.** Log only the
   presence of expected fields:
   ```go
   func handleProcess(w http.ResponseWriter, r *http.Request) {
       logger.Debug("Expected request headers present", map[string]interface{}{
           "has_authorization": r.Header.Get("Authorization") != "",
           "has_tenant_id":    r.Header.Get("X-Tenant-ID") != "",
           "has_request_id":   r.Header.Get("X-Truvag3-Request-Id") != "",
       })
       // ...
   }
   ```

### "Config-level headers are being overridden unexpectedly"

This is by design. Context-level headers override config-level headers on key conflict. If you set `X-Tenant-ID: tenant-A` in config and `X-Tenant-ID: tenant-B` in context, `tenant-B` wins.

To debug, inspect header names rather than values:
```go
ctxHeaders := orchestration.GetPropagatedHeaders(ctx)
headerNames := make([]string, 0, len(ctxHeaders))
for name := range ctxHeaders {
    headerNames = append(headerNames, name)
}
logger.Debug("Context headers", map[string]interface{}{
    "header_names": headerNames,
})
```

### "I set Authorization in PropagatedHeaders but it's ignored"

Use `WithOAuthToken(ctx, token)` or `config.OAuthToken` on the default path. On a protected executor, declare `Authorization` in the provider configuration and return it from `Authorize`.

---

## Production Deployment

### Kubernetes Secrets for Tokens

For a dedicated service workload, have your secret manager provision
`oauth-credentials` in the workload's namespace with an `access-token`
key. Reference it only in the container that needs it. This fragment
belongs under the container in the Deployment.

```yaml
env:
  - name: TRUVAG3_OAUTH_TOKEN
    valueFrom:
      secretKeyRef:
        name: oauth-credentials
        key: access-token
```

Keep the actual value out of manifests and command arguments. Limit
access to the Secret and enable encryption at rest. See
[Kubernetes Secret good practices](https://kubernetes.io/docs/concepts/security/secrets-good-practices/).

### Token Rotation Strategy

Use short-lived access tokens. A running container
[keeps the environment value it started with](https://kubernetes.io/docs/tasks/inject-data-application/distribute-credentials-secure/#define-container-environment-variables-using-secret-data).
If you rely on injection at startup, replace the pods after rotation
and before the old token expires. For frequent rotation, let your
OAuth client renew the service token and [update the executor](#runtime-token-refresh).

### Multi-Tenant Header Propagation

This example assumes a trusted gateway authenticates the user, checks
tenant membership and replaces any client-supplied `X-Tenant-ID`.
Use it only if callers cannot bypass that gateway. Otherwise derive
the tenant from the verified session inside your application.

```go
func tenantMiddleware(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        tenantID := r.Header.Get("X-Tenant-ID")
        if tenantID == "" {
            http.Error(w, "X-Tenant-ID required", http.StatusBadRequest)
            return
        }

        ctx := orchestration.WithPropagatedHeaders(r.Context(), map[string]string{
            "X-Tenant-ID": tenantID,
        })

        next.ServeHTTP(w, r.WithContext(ctx))
    })
}
```

### Monitoring

- **Tool rejections.** A 401 can mean a missing, expired or otherwise invalid credential. Check the intended audience and the tool's authentication policy.
- **Token renewal.** The refresher logs each success and failure. Watch for repeated failures before the current token expires.
- **Header presence.** Record whether each expected header arrived at the tool. Never log its value.

---

## Summary

| Feature | Env Var | Config Field | Context Function | Runtime Setter |
|---------|---------|-------------|-----------------|----------------|
| Default bearer token | `TRUVAG3_OAUTH_TOKEN` | `config.OAuthToken` | `WithOAuthToken(ctx, token)` | `orch.SetOAuthToken(token)` |
| Protected agent and tool calls | None | `OrchestratorDependencies.Credentials` | Application-owned binding | Provider manages renewal |
| Custom Headers | N/A | `config.PropagatedHeaders` | `WithPropagatedHeaders(ctx, map)` | `orch.SetPropagatedHeaders(map)` |
| Single Header | N/A | N/A | `AddPropagatedHeader(ctx, k, v)` | N/A |

With no token, headers or credential provider, the executor sends no `Authorization` or custom headers.

For questions or issues, check the source code in [`orchestration/orchestrator.go`](https://github.com/truvaagents/truva-g3/blob/main/orchestration/orchestrator.go) and [`orchestration/executor.go`](https://github.com/truvaagents/truva-g3/blob/main/orchestration/executor.go), or open an issue on the repository.
