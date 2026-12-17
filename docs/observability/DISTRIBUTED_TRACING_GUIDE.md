# Distributed Tracing and Log Correlation Guide

Request lifecycle changes emit `orchestrator.execution.lifecycle` on the live
request span. Request-owned activity renewal/removal emits
`activity.renewal.submitted` / `activity.cleanup.submitted` with bounded
`provider_error_observed`; nil from a fail-open coordinator does not prove backend
health. Renewal retains the request parent, not an already-ended announcement
hook. Exact effect payloads and lifecycle revisions remain in execution debug
records; they are not copied into span attributes.

Welcome to the complete guide on distributed tracing in TruvaG3! Think of this as your friendly mentor sitting next to you, explaining how to follow a request as it travels through your entire system. Grab a coffee, and let's dive in!

## Table of Contents

1. [What Is Distributed Tracing and Why Should You Care?](#1-what-is-distributed-tracing-and-why-should-you-care)
2. [The Problem Without Tracing](#2-the-problem-without-tracing)
3. [The Solution: Context Propagation](#3-the-solution-context-propagation)
4. [Understanding Trace IDs, Span IDs, and Parent Spans](#4-understanding-trace-ids-span-ids-and-parent-spans)
    - [Correlation Taxonomy](#correlation-taxonomy)
5. [Trace-Log Correlation: The Magic Glue](#5-trace-log-correlation-the-magic-glue)
6. [Implementation: Server-Side (TracingMiddleware)](#6-implementation-server-side-tracingmiddleware)
7. [Implementation: Client-Side (TracedHTTPClient)](#7-implementation-client-side-tracedhttpclient)
8. [Complete Example: Multi-Service Tracing](#8-complete-example-multi-service-tracing)
9. [Infrastructure Setup (Kubernetes)](#9-infrastructure-setup-kubernetes)
10. [Viewing Your Traces](#10-viewing-your-traces)
    - [Using request_id for Troubleshooting](#using-request_id-for-troubleshooting)
11. [Required Patterns for Framework-Level Tracing](#11-required-patterns-for-framework-level-tracing)
12. [Best Practices](#12-best-practices)
13. [Troubleshooting](#13-troubleshooting)
14. [Quick Reference](#14-quick-reference)
15. [LLM Telemetry in Orchestration (Automatic)](#15-llm-telemetry-in-orchestration-automatic)
16. [HITL Cross-Trace Correlation](#16-hitl-cross-trace-correlation)
17. [AI Module Distributed Tracing](#17-ai-module-distributed-tracing)
18. [Agent Skills Tracing](#18-agent-skills-tracing)

---

## 1. What Is Distributed Tracing and Why Should You Care?

Let me explain this with a story everyone can relate to.

### The Package Delivery Analogy

Imagine you order a gift online that needs to be assembled from parts made by different factories:

1. **Factory A** makes the electronics
2. **Factory B** makes the casing
3. **Factory C** does the assembly
4. **Shipping Center** packs and ships it

Now imagine your package never arrives. You call customer service, and they say:
- "Factory A says they sent their part on time"
- "Factory B has no record of your order"
- "Factory C says they never got anything"
- "Shipping says they have 10,000 packages and can't find yours"

**Nightmare, right?**

Now imagine if every package had a **tracking number** that followed it through every step:
- Factory A: "Package #12345 - electronics completed at 10:00 AM"
- Factory B: "Package #12345 - casing completed at 11:00 AM"
- Factory C: "Package #12345 - waiting for casing (still at Factory B!)"

**That tracking number is exactly what a Trace ID does for your requests!**

### Why This Matters for Your Applications

In a microservices architecture (like TruvaG3's tools and agents), a single user request might touch:
- 1 Agent (orchestrator)
- 5 Tools (weather, currency, geocoding, etc.)
- 2 Databases
- 1 External API

Without distributed tracing, when something goes wrong, you have:
- **6+ separate log files** with no way to connect them
- **No visibility** into which service caused the delay
- **Debugging nightmares** at 3 AM during an outage

With distributed tracing, you get:
- **One trace ID** connecting all logs across all services
- **Visual timeline** showing exactly where time was spent
- **Instant root cause analysis** - "Oh, the currency service took 5 seconds!"

---

## 2. The Problem Without Tracing

Let me show you what debugging looks like without distributed tracing.

### Scenario: User Request Is Slow

A user complains: "Getting weather and stock data takes forever!"

**Without tracing, your logs look like this:**

```
# research-agent logs
2024-01-01 10:00:00 INFO  Processing research request
2024-01-01 10:00:05 INFO  Research completed

# weather-tool logs
2024-01-01 10:00:01 INFO  Weather request received
2024-01-01 10:00:01 INFO  Weather response sent

# stock-tool logs
2024-01-01 10:00:02 INFO  Stock request received
2024-01-01 10:00:04 INFO  Stock response sent
```

**Questions you can't answer:**
- Which request in the agent logs corresponds to which tool calls?
- Was the 5-second delay in the agent or the tools?
- If there were 100 concurrent requests, which logs go together?

### The Correlation Challenge

The fundamental problem is: **logs from different services have no common identifier**.

```
Service A: "Started processing"      ← Which request?
Service B: "Database query slow"     ← Same request? Different request?
Service C: "Returned response"       ← No idea!
```

---

## 3. The Solution: Context Propagation

The solution is elegantly simple: propagate the active trace plus the
framework correlation identifiers needed to find related work.

### How It Works

```
┌─────────────────────────────────────────────────────────────────────┐
│                         USER REQUEST                                 │
│                    (no trace ID yet)                                │
└───────────────────────────┬─────────────────────────────────────────┘
                            │
                            ▼
┌─────────────────────────────────────────────────────────────────────┐
│                      RESEARCH AGENT                                  │
│                                                                      │
│  TracingMiddleware extracts OR generates:                           │
│  trace_id: abc123                                                   │
│  span_id: span-001                                                  │
│                                                                      │
│  Every log now includes: {"trace.trace_id": "abc123", ...}          │
└───────────────────────────┬─────────────────────────────────────────┘
                            │
          ┌─────────────────┼─────────────────┐
          │                 │                 │
          ▼                 ▼                 ▼
┌─────────────────┐ ┌─────────────────┐ ┌─────────────────┐
│  WEATHER TOOL   │ │  STOCK TOOL     │ │  CURRENCY TOOL  │
│                 │ │                 │ │                 │
│ HTTP Headers:   │ │ HTTP Headers:   │ │ HTTP Headers:   │
│ traceparent:    │ │ traceparent:    │ │ traceparent:    │
│ 00-abc123-...   │ │ 00-abc123-...   │ │ 00-abc123-...   │
│                 │ │                 │ │                 │
│ Logs include:   │ │ Logs include:   │ │ Logs include:   │
│ trace_id:abc123 │ │ trace_id:abc123 │ │ trace_id:abc123 │
└─────────────────┘ └─────────────────┘ └─────────────────┘
```

### The W3C Trace Context and Baggage Standards

TruvaG3 installs a composite OpenTelemetry propagator containing both
**W3C Trace Context** and **W3C Baggage**:

- Trace Context carries `traceparent` and `tracestate`, preserving the
  distributed trace.
- Baggage carries framework and application correlation values such as
  `request_id`, `original_request_id`, and the validated `conversation_id`.

```http
# Outgoing request from agent to tool
POST /api/capabilities/get_weather HTTP/1.1
Host: weather-tool:8080
traceparent: 00-abc123def456789-span001-01
tracestate: truvag3=research-agent
baggage: request_id=orch-123,conversation_id=chat-456
X-TruvaG3-Conversation-ID: chat-456
```

The explicit `X-TruvaG3-*` headers are a telemetry-independent framework
fallback used by orchestration receivers. They complement standard W3C
propagation; they do not replace it. In particular,
`X-TruvaG3-Conversation-ID` allows the canonical conversation identity to
reach a framework receiver even when OpenTelemetry HTTP propagation is not
initialized.

**The `traceparent` header contains:**
- `00` - Version (always 00)
- `abc123def456789` - **Trace ID** (same for ALL services in this request)
- `span001` - **Span ID** (unique to this specific operation)
- `01` - Flags (01 = sampled)

---

## 4. Understanding Trace IDs, Span IDs, and Parent Spans

Before we dive into implementation, let's understand the core concepts.

### The Family Tree Analogy

Think of a trace like a family tree:
- **Trace ID** = The family name (shared by everyone in the family)
- **Span ID** = Each person's unique ID
- **Parent Span ID** = Who is your parent

```
Trace ID: "Smith Family" (abc123)
│
├── Grandparent (span: A, parent: none)
│   ├── Parent (span: B, parent: A)
│   │   ├── Child 1 (span: C, parent: B)
│   │   └── Child 2 (span: D, parent: B)
│   └── Uncle (span: E, parent: A)
│       └── Cousin (span: F, parent: E)
```

### In Practice: A Research Request

```
Trace ID: fee30b72efcbefd21fddf9cd56d2c8c9
│
├── research-agent: HTTP POST /api/research (span: 1134)
│   ├── research-agent: call_weather_tool (span: 2245, parent: 1134)
│   │   └── weather-tool: HTTP POST /api/get_weather (span: 3356, parent: 2245)
│   │       └── weather-tool: fetch_api_data (span: 4467, parent: 3356)
│   │
│   ├── research-agent: call_stock_tool (span: 5578, parent: 1134)
│   │   └── stock-tool: HTTP POST /api/stock_quote (span: 6689, parent: 5578)
│   │
│   └── research-agent: aggregate_results (span: 7790, parent: 1134)
```

### What This Gives You

In Jaeger or Grafana, you see a beautiful timeline:

```
research-agent: HTTP POST /api/research ─────────────────────────────▶ 350ms
├─ call_weather_tool ─────────────────▶ 150ms
│  └─ weather-tool: HTTP POST ────────▶ 145ms
│     └─ fetch_api_data ─────▶ 100ms
│
├─ call_stock_tool ──────────────────▶ 180ms
│  └─ stock-tool: HTTP POST ──────────▶ 175ms
│
└─ aggregate_results ▶ 10ms
```

**Now you can instantly see:** The stock tool is the bottleneck (180ms vs 150ms for weather).

### Correlation Taxonomy

These identifiers answer different questions and must not be used
interchangeably:

| Identifier | Scope | Use it to answer |
|------------|-------|------------------|
| `request_id` | One orchestration execution/request. A top-level chat turn gets one ID; delegated and resumed executions get their own IDs. | “What happened in this execution?” |
| `original_request_id` | One request family, such as an interrupt plus its resume or a parent plus delegated execution. | “Which related executions belong to this causal request family?” |
| `parent_request_id` / `parent_step_id` | Optional immediate invoking execution and the step local to it, recorded on the child. | “Which execution and step directly delegated this run?” |
| `conversation_id` | Multiple top-level turns in one application conversation. Related resume/delegation executions inherit it. | “What happened across this multi-turn conversation?” |
| `trace_id` | One distributed trace. Synchronous delegation can remain in the same trace; a later HITL resume normally starts a new linked trace. | “Which spans participated in this distributed operation?” |

`session_id` is application-defined and intentionally absent from this
taxonomy. An application may map one chat-session UUID to
`conversation_id`, as the reference chat agents do, but a session may instead
represent authentication, browser state, or another lifecycle. The framework
therefore does not infer conversation identity from `session_id`.

Standard core HTTP servers capture caller request/step/root headers using
`IncomingCallMiddleware`, separate from current-context extraction and existing
HTTP span stamping. Managed orchestration consumes that envelope, assigns its
own request ID and clears inherited step/phase/plan context before hooks/model
calls. Exact baggage replacement either installs the selected identity or
removes its stale member; typed identity preserves recording and managed
request/root headers when baggage cannot fit. Custom HTTP hosts install the
same core middleware; in-process callers provide `WithIncomingCall` explicitly.

A single HTTP dispatch can produce several child execution records. When the
handler starts multiple runs with the same HTTP request context, each run gets
its own `request_id`. If valid caller information is present, the runs share a
`parent_request_id` and any recorded `parent_step_id`. Use those fields to
identify the caller and its step. Use timestamps or spans to see when each run
occurred. See [Run orchestration more than once in a handler](../building/AGENT_DEVELOPMENT_GUIDE.md#run-orchestration-more-than-once-in-a-handler).

For LLM-debug family attribution, nonempty root baggage retains precedence.
If absent, built-in writers accept the validated core typed root only when
the core current request matches the debug record's request; otherwise they
use the record's own ID. Managed entry stamps this root, and detached knowledge
extraction copies the matching typed identity onto its shutdown-owned context.
This does not increase baggage limits, infer relationships or retain the
request's cancellation/parent span in background work.

The child orchestration request span and start log expose non-empty parent
fields. Parent IDs are not added to baggage, metric labels or LLM interaction
payloads. `orchestrator.correlation.omitted` records `request_id` first, plus
bounded `field` and `reason`; it does not mark business execution failed.
HTTP spans retain incoming transport metadata. Managed orchestration writes
its execution identity on its own request span. If an application span
encloses several runs, use the child spans to find each execution ID.
All levels may share one trace, with their HTTP and step ancestry intact. The execution
store's scalar trace lookup returns only one member and is not a lineage query.
HITL resume restores checkpoint parentage while keeping its existing linked
trace behavior. Raw LLM payloads and completion facts remain request-local.

An LLM-debug request can include calls from a linked background trace, such as
asynchronous knowledge extraction. Built-in recorders retain each interaction's
optional `trace_id`, filling an omitted value from the recording context. The
debug record's aggregate trace is its first valid observed trace (with
absent/invalid backfill), not a guaranteed execution-main trace. Later calls do
not replace a valid aggregate. Use the execution record for the main trace and
the interaction for that call's trace. Legacy calls remain unknown; old
aggregates may contain a last-writer trace. Registry Viewer labels these
separately and links LLM Debug to the execution DAG without rewriting records.
No trace ID is added to metric dimensions or baggage by this recording change.
Viewer deduplication keeps the existing payload/duration/step/phase surrogate,
but preserves rows with two known valid different trace IDs rather than hiding
a distinct-trace call. Unknown legacy traces retain the earlier matching rule.

The updated orchestration call sites using `truncateTelemetryPreview` preserve
UTF-8 character boundaries for valid source text in bounded span previews.
This is not a guarantee for every historical preview helper. The limit counts
prefix bytes, followed by the existing
`...` suffix; a partial multi-byte character is excluded from that derived
preview. This avoids OTLP protobuf rejection of an entire batch. The original
model/tool payload and opt-in debug record remain unchanged. This is not
automatic sanitization of source strings that were already invalid UTF-8.

Automatic metric enrichment treats correlation and provider-observation names
as reserved even when an incoming baggage member is unmarked or carries
`truvag3_metric_label=true`. This includes request, request-family,
conversation, session, user, trace/span, checkpoint, plan/step, pass,
investigation-owner, and provider-request identifiers. The deny-list neither
declares every name to be canonical framework baggage nor adds it to the common
span-attribute set; each subsystem exposes an identifier only through its
documented context, log, span, or propagation contract. Bounded non-reserved
application baggage retains the generic property-controlled metric behavior.

---

## 5. Trace-Log Correlation: The Magic Glue

Distributed tracing shows you the *timeline*. But logs show you the *details*. **Trace-log correlation connects them.**

### The Problem: Searching Through Logs

Even with Jaeger showing you a slow span, you need to find the actual logs:

```bash
# Without correlation - good luck finding the right log!
grep "error" /var/log/stock-tool.log | head -100
# Returns 100 lines... which one is YOUR request?
```

### The Solution: Trace IDs in Every Log

With trace-log correlation, every log entry includes the trace ID:

```json
{
  "timestamp": "2024-01-01T10:00:02Z",
  "level": "info",
  "message": "Processing stock quote request",
  "trace.trace_id": "fee30b72efcbefd21fddf9cd56d2c8c9",
  "trace.span_id": "6689abcd1234",
  "symbol": "AAPL"
}
```

**Now you can search:**

```bash
# Find ALL logs for this specific request across ALL services
grep "fee30b72efcbefd21fddf9cd56d2c8c9" /var/log/*.log
```

### How TruvaG3 Implements This

When using the `TracingMiddleware`, you can extract trace information from the context and include it in your logs:

```go
// In your handler, extract trace context from the request
func (t *MyTool) handleRequest(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context()

    // Extract trace context for logging
    tc := telemetry.GetTraceContext(ctx)

    // Include in your logs
    log.Printf("Processing request trace_id=%s span_id=%s symbol=%s",
        tc.TraceID, tc.SpanID, req.Symbol)
}
```

For structured JSON logging, you can create a helper:

```go
// Helper to add trace context to log fields
func logWithTrace(ctx context.Context, msg string, fields map[string]interface{}) {
    tc := telemetry.GetTraceContext(ctx)
    fields["trace.trace_id"] = tc.TraceID
    fields["trace.span_id"] = tc.SpanID
    // Use your preferred JSON logger (zerolog, zap, etc.)
    jsonLog(msg, fields)
}
```

**The trace context is automatically propagated** via HTTP headers - you just need to include it in your logs for correlation!

---

## 6. Implementation: Server-Side (TracingMiddleware)

Now let's get practical. Here's how to add distributed tracing to your TruvaG3 tools and agents.

### What TracingMiddleware Does

The `TracingMiddleware` wraps your HTTP handlers and automatically:
1. **Extracts** trace context from incoming `traceparent` headers
2. **Extracts** W3C baggage when the composite propagator is initialized
3. **Creates** a new span for this request
4. **Validates and stamps** supported `X-TruvaG3-*` correlation headers on the server span
5. **Records** HTTP metrics (status codes, latency)
6. **Propagates** context to your handler code via `r.Context()`

### Basic Usage (Recommended)

```go
package main

import (
    "context"
    "log"
    "os"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

func main() {
    // 1. Initialize telemetry FIRST
    initTelemetry("weather-service")
    defer telemetry.Shutdown(context.Background())

    // 2. Create your tool
    tool := NewWeatherTool()

    // 3. Create framework WITH tracing middleware
    framework, err := core.NewFramework(tool,
        core.WithName("weather-service"),
        core.WithPort(8080),
        core.WithRedisURL(os.Getenv("REDIS_URL")),
        core.WithDiscovery(true, "redis"),

        // THIS IS THE KEY LINE - adds tracing middleware
        core.WithMiddleware(telemetry.TracingMiddleware("weather-service")),
    )
    if err != nil {
        log.Fatalf("Failed to create framework: %v", err)
    }

    // 4. Run
    ctx := context.Background()
    framework.Run(ctx)
}

func initTelemetry(serviceName string) {
    config := telemetry.UseProfile(telemetry.ProfileDevelopment)
    config.ServiceName = serviceName

    // Point to your OTEL Collector
    if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
        config.Endpoint = endpoint
    }

    if err := telemetry.Initialize(config); err != nil {
        log.Printf("Warning: Telemetry init failed: %v", err)
    }
}
```

### What Happens Under the Hood

When a request arrives:

```
Incoming Request
    │
    ▼
┌─────────────────────────────────────────────────────────────────┐
│ TracingMiddleware                                                │
│                                                                  │
│ 1. Check for traceparent header                                 │
│    - If present: Extract trace_id and parent_span_id            │
│    - If absent: Generate new trace_id                           │
│                                                                  │
│ 2. Create a new span for this request                           │
│    - Name: "HTTP POST /api/capabilities/get_weather"            │
│    - Parent: The extracted parent_span_id (if any)              │
│                                                                  │
│ 3. Add span to context                                          │
│    ctx = context.WithValue(ctx, spanKey, span)                  │
│                                                                  │
│ 4. Call your handler with enriched context                      │
│    next.ServeHTTP(w, r.WithContext(ctx))                        │
│                                                                  │
│ 5. When handler returns, end the span and record metrics        │
└─────────────────────────────────────────────────────────────────┘
    │
    ▼
Your Handler (receives ctx with trace info)
```

### Excluding Health Checks (Best Practice)

Health check endpoints are called frequently by Kubernetes. You don't want to trace them:

```go
// Use TracingMiddlewareWithConfig for more control
config := &telemetry.TracingMiddlewareConfig{
    ExcludedPaths: []string{"/health", "/metrics", "/ready", "/live", "/api/capabilities"},
}

framework, _ := core.NewFramework(tool,
    core.WithMiddleware(
        telemetry.TracingMiddlewareWithConfig("weather-service", config),
    ),
)
```

The capability catalog is also polled by agent discovery. Exclusions match the
exact path, so skipping `/api/capabilities` still records capability calls such
as `POST /api/capabilities/get_weather`.

### Custom Span Names

By default, span names are `HTTP GET /api/capabilities/get_weather`. You can customize:

```go
config := &telemetry.TracingMiddlewareConfig{
    SpanNameFormatter: func(operation string, r *http.Request) string {
        // Create more semantic names
        return fmt.Sprintf("%s %s", r.Method, getRoutePattern(r))
    },
}
```

---

## 7. Implementation: Client-Side (TracedHTTPClient)

Server-side tracing is only half the story. When your **agent calls a tool**, you need to **propagate the trace context** in the outgoing request.

### What TracedHTTPClient Does

The `NewTracedHTTPClient()` creates an HTTP client that automatically:
1. **Injects** W3C Trace Context and W3C Baggage into outgoing requests
2. **Creates** client-side spans for each HTTP call
3. **Records** request/response metrics
4. **Propagates** the trace context to downstream services

### Basic Usage

This example is from `examples/agent-with-telemetry/research_agent.go`:

```go
package main

import (
    "context"
    "net/http"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

type ResearchAgent struct {
    *core.BaseAgent
    httpClient *http.Client  // Traced HTTP client
}

func NewResearchAgent() (*ResearchAgent, error) {
    agent := core.NewBaseAgent("research-assistant-telemetry")

    // Create traced HTTP client with custom transport for production use
    // This is the ACTUAL pattern from agent-with-telemetry example
    tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
        MaxIdleConns:        100,              // Connection pool size
        MaxIdleConnsPerHost: 10,               // Per-host connection limit
        IdleConnTimeout:     90 * time.Second, // Keep-alive timeout
        DisableKeepAlives:   false,            // Enable connection reuse
        ForceAttemptHTTP2:   true,             // Use HTTP/2 when available
    })
    tracedClient.Timeout = 30 * time.Second

    return &ResearchAgent{
        BaseAgent:  agent,
        httpClient: tracedClient,
    }, nil
}

func (a *ResearchAgent) callWeatherTool(ctx context.Context, city string) (*Weather, error) {
    // Create request WITH CONTEXT - this is crucial!
    req, err := http.NewRequestWithContext(ctx, "POST",
        "http://weather-tool:8080/api/capabilities/get_weather",
        strings.NewReader(`{"location": "`+city+`"}`))
    if err != nil {
        return nil, err
    }
    req.Header.Set("Content-Type", "application/json")

    // The traced client automatically adds W3C trace and baggage headers.
    resp, err := a.httpClient.Do(req)
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()

    // Parse response...
    var weather Weather
    json.NewDecoder(resp.Body).Decode(&weather)
    return &weather, nil
}
```

### What Happens Under the Hood

```
Agent's httpClient.Do(req)
    │
    ▼
┌─────────────────────────────────────────────────────────────────┐
│ otelhttp.Transport (inside TracedHTTPClient)                    │
│                                                                  │
│ 1. Extract trace context from ctx                               │
│    trace_id: abc123, span_id: span-001                          │
│                                                                  │
│ 2. Create child span for this HTTP call                         │
│    Name: "HTTP POST weather-tool:8080"                          │
│    Parent: span-001                                              │
│    New span_id: span-002                                         │
│                                                                  │
│ 3. Inject W3C headers into request                              │
│    traceparent: 00-abc123-span002-01                            │
│    baggage: request_id=orch-123,...                             │
│                                                                  │
│ 4. Make the actual HTTP request                                 │
│                                                                  │
│ 5. When response returns, end span with status                  │
└─────────────────────────────────────────────────────────────────┘
    │
    ▼
Weather Tool receives the request with W3C trace context and baggage
```

### Important: Always Pass Context!

The trace propagation only works if you pass the context:

```go
// CORRECT - trace context propagates
req, _ := http.NewRequestWithContext(ctx, "POST", url, body)
resp, _ := client.Do(req)

// WRONG - trace context is lost!
req, _ := http.NewRequest("POST", url, body)  // No context!
resp, _ := client.Do(req)  // traceparent header won't be added
```

### Simple vs Production Client

For quick development, you can use the simpler form:

```go
// Simple form - uses default transport settings
client := telemetry.NewTracedHTTPClient(nil)
```

For production, use `NewTracedHTTPClientWithTransport` with custom settings (as shown in the agent-with-telemetry example above) to control connection pooling and timeouts.

---

## 8. Complete Example: Multi-Service Tracing

The best way to understand distributed tracing is to look at the **actual working examples** in the TruvaG3 repository.

> **Working Examples:**
> - Agent: `examples/agent-with-telemetry/` - Full agent with tracing
> - Tool: `examples/tool-example/` - Weather tool with tracing

### The Architecture

```
User Request
    │
    ▼
┌─────────────────────────────────────────────────────────────────┐
│ Research Agent (Port 8092)                                       │
│ See: examples/agent-with-telemetry/                             │
│                                                                  │
│ - TracingMiddleware (extracts/creates trace)                    │
│ - TracedHTTPClient (propagates trace to tools)                  │
└───────────────────────────────┬─────────────────────────────────┘
                                │
        ┌───────────────────────┼───────────────────────┐
        │                       │                       │
        ▼                       ▼                       ▼
┌───────────────┐       ┌───────────────┐       ┌───────────────┐
│ Weather Tool  │       │ Stock Tool    │       │ Currency Tool │
│ (Port 8080)   │       │ (Port 8082)   │       │ (Port 8094)   │
│               │       │               │       │               │
│ TracingMW     │       │ TracingMW     │       │ TracingMW     │
│               │       │               │       │               │
│ tool-example/ │       │ stock-market- │       │ currency-tool/│
│               │       │ tool/         │       │               │
└───────────────┘       └───────────────┘       └───────────────┘
```

### Agent Code (from examples/agent-with-telemetry/research_agent.go)

This is a **simplified version** of the actual code. See the full implementation for additional features like metric declarations, AI integration, and more.

```go
package main

import (
    "bytes"
    "context"
    "encoding/json"
    "log"
    "net/http"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

type ResearchAgent struct {
    *core.BaseAgent
    httpClient *http.Client
}

func NewResearchAgent() (*ResearchAgent, error) {
    agent := core.NewBaseAgent("research-assistant-telemetry")

    // Create traced HTTP client with production settings
    // This is the ACTUAL pattern from the example
    tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
        MaxIdleConns:        100,
        MaxIdleConnsPerHost: 10,
        IdleConnTimeout:     90 * time.Second,
        DisableKeepAlives:   false,
        ForceAttemptHTTP2:   true,
    })
    tracedClient.Timeout = 30 * time.Second

    researchAgent := &ResearchAgent{
        BaseAgent:  agent,
        httpClient: tracedClient,
    }

    // Register capabilities
    researchAgent.registerCapabilities()
    return researchAgent, nil
}

func (r *ResearchAgent) registerCapabilities() {
    r.RegisterCapability(core.Capability{
        Name:        "research_topic",
        Description: "Researches a topic using multiple tools",
        Handler:     r.handleResearchTopic,
    })
}

func (r *ResearchAgent) handleResearchTopic(w http.ResponseWriter, req *http.Request) {
    ctx := req.Context()  // Contains trace context from TracingMiddleware

    var request struct {
        Topic string `json:"topic"`
    }
    json.NewDecoder(req.Body).Decode(&request)

    log.Printf("Starting research for topic: %s", request.Topic)

    // Call tools - trace context propagates via TracedHTTPClient
    weather, _ := r.callTool(ctx, "http://weather-tool:8080/api/capabilities/get_weather",
        map[string]string{"location": "London"})

    stock, _ := r.callTool(ctx, "http://stock-tool:8082/api/capabilities/stock_quote",
        map[string]string{"symbol": "AAPL"})

    log.Printf("Research completed, called 2 tools")

    // Return combined results
    json.NewEncoder(w).Encode(map[string]interface{}{
        "weather": weather,
        "stock":   stock,
    })
}

func (r *ResearchAgent) callTool(ctx context.Context, url string, params interface{}) (interface{}, error) {
    body, _ := json.Marshal(params)

    // CRITICAL: Use NewRequestWithContext to propagate trace!
    req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
    if err != nil {
        return nil, err
    }
    req.Header.Set("Content-Type", "application/json")

    // TracedHTTPClient adds W3C trace and baggage headers automatically.
    resp, err := r.httpClient.Do(req)
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()

    var result interface{}
    json.NewDecoder(resp.Body).Decode(&result)
    return result, nil
}
```

### Agent Main (from examples/agent-with-telemetry/main.go)

```go
package main

import (
    "context"
    "log"
    "os"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

func main() {
    // Initialize telemetry BEFORE creating agent
    initTelemetry("research-assistant-telemetry")
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        telemetry.Shutdown(ctx)
    }()

    // Create agent
    agent, err := NewResearchAgent()
    if err != nil {
        log.Fatalf("Failed to create agent: %v", err)
    }

    // Create framework with tracing middleware
    framework, _ := core.NewFramework(agent,
        core.WithName("research-assistant-telemetry"),
        core.WithPort(8092),
        core.WithRedisURL(os.Getenv("REDIS_URL")),
        core.WithDiscovery(true, "redis"),

        // Add tracing middleware for incoming requests
        core.WithMiddleware(telemetry.TracingMiddleware("research-assistant-telemetry")),
    )

    ctx := context.Background()
    log.Println("Research Agent starting on port 8092...")
    framework.Run(ctx)
}

func initTelemetry(serviceName string) {
    env := os.Getenv("APP_ENV")
    if env == "" {
        env = "development"
    }

    var profile telemetry.Profile
    switch env {
    case "production", "prod":
        profile = telemetry.ProfileProduction
    case "staging", "stage":
        profile = telemetry.ProfileStaging
    default:
        profile = telemetry.ProfileDevelopment
    }

    config := telemetry.UseProfile(profile)
    config.ServiceName = serviceName

    if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
        config.Endpoint = endpoint
    }

    if err := telemetry.Initialize(config); err != nil {
        log.Printf("Warning: Telemetry init failed: %v", err)
    }
}
```

### Tool Code (from examples/tool-example/main.go)

```go
package main

import (
    "context"
    "log"
    "os"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

func main() {
    // Initialize telemetry
    initTelemetry("weather-service")
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        telemetry.Shutdown(ctx)
    }()

    // Create tool
    tool := NewWeatherTool()

    // Create framework with tracing middleware
    framework, _ := core.NewFramework(tool,
        core.WithName("weather-service"),
        core.WithPort(8080),
        core.WithRedisURL(os.Getenv("REDIS_URL")),
        core.WithDiscovery(true, "redis"),

        // Add tracing middleware - extracts trace from incoming requests
        core.WithMiddleware(telemetry.TracingMiddleware("weather-service")),
    )

    ctx := context.Background()
    log.Println("Weather Tool starting on port 8080...")
    framework.Run(ctx)
}

// initTelemetry follows the same pattern as the agent
func initTelemetry(serviceName string) {
    // ... same as agent example above
}
```

### The Result: Connected Traces

When you make a request to the agent:

```bash
curl -X POST http://localhost:8092/api/capabilities/research_topic \
  -H "Content-Type: application/json" \
  -d '{"topic": "weather and stocks"}'
```

**In Jaeger, you'll see ONE trace spanning all services:**

```
research-agent: HTTP POST /api/capabilities/research_topic ─────────────────▶ 450ms
├── research-agent: callTool(weather) ─────────────────────▶ 200ms
│   └── weather-service: HTTP POST /api/capabilities/get_weather ──▶ 195ms
│
└── research-agent: callTool(stock) ────────────────────────▶ 220ms
    └── stock-service: HTTP POST /api/capabilities/stock_quote ────▶ 215ms
```

**In your logs, every entry has the same trace ID:**

```json
// research-agent log
{"level":"info","message":"Starting research","trace.trace_id":"abc123","trace.span_id":"1111"}

// weather-service log
{"level":"info","message":"Fetching weather","trace.trace_id":"abc123","trace.span_id":"2222"}

// stock-service log
{"level":"info","message":"Getting stock quote","trace.trace_id":"abc123","trace.span_id":"3333"}
```

---

## 9. Infrastructure Setup (Kubernetes)

### Preserve emitting-instance identity

The telemetry provider emits `service.instance.id` on both trace and metric
resources. Its default is a UUID generated once per SDK lifetime. A non-empty
`telemetry.Config.ServiceInstanceID` / `WithServiceInstanceID` takes precedence
over `TRUVAG3_TELEMETRY_SERVICE_INSTANCE_ID`, then the generated default. Explicit
values must be unique across concurrent replicas; leave the setting absent for
automatic identity. No Kubernetes API permission is needed.

Preserve this resource attribute in backend series identity. The example
collector enables resource-to-telemetry conversion, yielding the Prometheus
label `service_instance_id`. Compute `rate` / `increase` per instance before
aggregating by `service_name`. Sharing a cumulative series across replicas can
look like repeated counter resets and inflate usage. This fix separates future
exports; it cannot correct historical collisions. The startup log's
`operation=telemetry_provider_initialize` includes `service_instance_id`; request
and trace correlation remain separate and unchanged.

For distributed tracing to work, you need a place to **collect** and **visualize** traces. Here's the recommended setup.

### Architecture Overview

```
┌─────────────────────────────────────────────────────────────────────┐
│                        Your Services                                 │
│                                                                      │
│  ┌──────────────┐  ┌──────────────┐  ┌──────────────┐              │
│  │   Agent      │  │ Weather Tool │  │ Stock Tool   │              │
│  └──────┬───────┘  └──────┬───────┘  └──────┬───────┘              │
│         │                 │                 │                        │
│         │ OTLP/HTTP       │ OTLP/HTTP       │ OTLP/HTTP             │
│         │ :4318           │ :4318           │ :4318                 │
│         └────────────────┬┴─────────────────┘                        │
│                          │                                           │
│                          ▼                                           │
│  ┌───────────────────────────────────────────────────────────────┐  │
│  │              OTEL Collector (otel-collector:4318)              │  │
│  │                                                                │  │
│  │  Receives traces → Batches them → Exports to backends         │  │
│  └─────────────────────────────┬─────────────────────────────────┘  │
│                                │                                     │
│              ┌─────────────────┴─────────────────┐                  │
│              │                                   │                  │
│              ▼                                   ▼                  │
│  ┌───────────────────┐               ┌───────────────────┐         │
│  │      Jaeger       │               │    Prometheus     │         │
│  │  (Trace Storage)  │               │  (Metric Storage) │         │
│  │   Port 16686 UI   │               │   Port 9090 UI    │         │
│  └───────────────────┘               └───────────────────┘         │
│              │                                   │                  │
│              └─────────────────┬─────────────────┘                  │
│                                │                                     │
│                                ▼                                     │
│  ┌───────────────────────────────────────────────────────────────┐  │
│  │                    Grafana (:3000)                             │  │
│  │                                                                │  │
│  │   - Trace visualization (via Jaeger datasource)               │  │
│  │   - Metrics dashboards (via Prometheus datasource)            │  │
│  │   - Correlated views (trace + metrics together)               │  │
│  └───────────────────────────────────────────────────────────────┘  │
└─────────────────────────────────────────────────────────────────────┘
```

### Environment Variables for Services

Every service that sends traces needs to know where the collector is:

```yaml
# In your Kubernetes deployment
env:
  - name: OTEL_EXPORTER_OTLP_ENDPOINT
    value: "http://otel-collector:4318"
  - name: APP_ENV
    value: "production"  # Selects safety/cardinality defaults, not trace sampling
```

### OTEL Collector Configuration

The collector receives traces from your services and forwards them to Jaeger:

```yaml
# otel-collector.yaml (ConfigMap)
receivers:
  otlp:
    protocols:
      http:
        endpoint: "0.0.0.0:4318"
      grpc:
        endpoint: "0.0.0.0:4317"

processors:
  batch:
    timeout: 1s
    send_batch_size: 1024

exporters:
  otlp/jaeger:
    endpoint: "jaeger-collector:4317"
    tls:
      insecure: true

service:
  pipelines:
    traces:
      receivers: [otlp]
      processors: [batch]
      exporters: [otlp/jaeger]
```

### Quick Start: Deploy Infrastructure

If you're using the TruvaG3 examples, the infrastructure is already defined:

```bash
# Apply the infrastructure
kubectl apply -f examples/k8-deployment/otel-collector.yaml
kubectl apply -f examples/k8-deployment/jaeger.yaml
kubectl apply -f examples/k8-deployment/prometheus.yaml
kubectl apply -f examples/k8-deployment/grafana.yaml

# Verify everything is running
kubectl get pods -n truvag3-examples
```

---

## 10. Viewing Your Traces

Once your infrastructure is set up, here's how to view and analyze traces.

### Accessing Jaeger UI

```bash
# Port-forward to access Jaeger locally
kubectl port-forward -n truvag3-examples svc/jaeger-query 16686:80

# Open in browser
open http://localhost:16686
```

### Finding a Trace

1. **Select your service** from the "Service" dropdown
2. **Click "Find Traces"**
3. **Click on a trace** to see the full timeline

### What to Look For

**Healthy Trace:**
```
research-agent: POST /research ─────────────────────────▶ 150ms
├── weather-tool: POST /weather ─────────▶ 50ms
└── stock-tool: POST /stock ─────────▶ 45ms
```

**Problem: Sequential calls that should be parallel:**
```
research-agent: POST /research ─────────────────────────────────────▶ 300ms
├── weather-tool: POST /weather ─────────▶ 50ms
│                                        (100ms gap - why?)
└── stock-tool: POST /stock                         ─────────▶ 45ms
```

**Problem: One slow service:**
```
research-agent: POST /research ─────────────────────────────────────▶ 5200ms
├── weather-tool: POST /weather ─▶ 50ms
└── stock-tool: POST /stock ──────────────────────────────────────▶ 5100ms
    └── database query ────────────────────────────────────────────▶ 5050ms
```

### Searching by Trace ID

If you have a trace ID from your logs:

```bash
# In Jaeger, paste the trace ID directly in the search box
# Or construct the URL:
http://localhost:16686/trace/fee30b72efcbefd21fddf9cd56d2c8c9
```

### Correlating with Logs

1. Find the problematic span in Jaeger
2. Note the `trace_id`
3. Search your logs:
   ```bash
   # Kubernetes logs
   kubectl logs -n truvag3-examples deployment/stock-tool | grep "fee30b72efcbefd21fddf9cd56d2c8c9"

   # Or in Grafana Loki
   {service_name="stock-tool"} | json | trace_id="fee30b72efcbefd21fddf9cd56d2c8c9"
   ```

### Using request_id for Troubleshooting

When you make an orchestration request, the API response includes a `request_id`:

```json
{
  "request_id": "orch-1765636433370038463",
  "response": "Here's the weather in Tokyo...",
  "tools_used": ["weather-tool", "currency-tool"],
  "confidence": 1.0
}
```

**The `request_id` is the primary key for troubleshooting one execution.** It
connects an API response to its execution record, distributed trace, and logs.
Use `conversation_id` when the question spans multiple top-level turns, and
`original_request_id` for an interrupt/resume or delegation family.

Buffered, native-streaming, simulated-streaming, and direct-plan entry points
all use the same format: `<RequestIDPrefix>-<unix-nanoseconds>`. The default
prefix is `orch`; set `OrchestratorConfig.RequestIDPrefix` in code when an
application needs a stable, low-cardinality prefix of its own.

#### How request_id Relates to Traces

The orchestrator sets `request_id` as a span attribute on the trace:

```go
span.SetAttribute("request_id", requestID)
```

This means you can search for traces using the `request_id` from your API response.

#### Finding Traces by request_id in Jaeger UI

1. Open Jaeger: `http://localhost:16686`
2. Select service: `travel-research-orchestration` (or your agent's service name)
3. In the **Tags** field, enter: `request_id=orch-1765636433370038463`
4. Click **Find Traces**
5. Click on the trace to see the full waterfall view

#### Finding Traces by request_id via CLI

```bash
# Search traces by request_id tag
curl -s "http://localhost:16686/api/traces?service=travel-research-orchestration&tags=%7B%22request_id%22%3A%22orch-1765636433370038463%22%7D" | jq '.data[0].traceID'

# Get the full trace once you have the trace_id
curl -s "http://localhost:16686/api/traces/cd41f5a1a12afa1158f3e666a340d543" | jq '.data[0]'
```

#### Direct URL to Trace

Once you know the trace_id, you can construct a direct URL:

```
http://localhost:16686/trace/<trace_id>
```

#### Searching Logs by request_id

The `request_id` also appears in all structured logs throughout the request lifecycle:

```bash
# Search pod logs
kubectl logs -n truvag3-examples deploy/travel-research-agent | grep "orch-1765636433370038463"

# Search across all pods
kubectl logs -n truvag3-examples -l app.kubernetes.io/part-of=truvag3 --all-containers | grep "orch-1765636433370038463"
```

#### What You'll See in the Trace

A typical orchestration trace shows the complete request flow:

```
HTTP POST /orchestrate/natural (15.87s)
└── orchestrator.process_request (15.87s)
    ├── orchestrator.build_prompt (1.4ms)
    ├── prompt-builder.build (0.1ms)
    ├── HTTP POST → geocode_location (594ms)
    ├── HTTP POST → get_current_weather (610ms)
    ├── HTTP POST → convert_currency (894ms)
    ├── HTTP POST → stock_quote (223ms)
    ├── HTTP POST → get_country_info (200ms)
    └── HTTP POST → search_news (200ms)
```

Each span shows:
- **Duration** (colored bars in the UI)
- **Tags** (click span to see `request_id`, `capability`, etc.)
- **Events** (including `error_analyzer.*` events if LLM error analysis occurred)

#### Troubleshooting Checklist

| What You Have | How to Find the Trace |
|---------------|----------------------|
| `request_id` from API response | Search Jaeger by tag: `request_id=<value>` |
| `conversation_id` from execution metadata | Search Jaeger by tag: `conversation_id=<value>` |
| `original_request_id` from a resume/delegation | Search Jaeger by tag: `original_request_id=<value>` |
| `trace_id` from logs | Direct URL: `http://localhost:16686/trace/<trace_id>` |
| Time range of issue | Filter by service + time in Jaeger UI |
| Error message | Search by tag: `error=true` |

### Using `conversation_id` Across Turns

When an application supplies a canonical `conversation_id`, orchestration
validates and persists it from the first turn even when no prior history
exists. It is available in execution metadata, LLM-debug metadata, validated
structured logs, the explicit framework header, and instrumented span
attributes. In the reference deployment, Registry Viewer reads the same value
from the versioned execution-debug and LLM-debug subspaces in shared Redis/Valkey DB 0.

In Jaeger, search a service with:

```
conversation_id=chat-456
```

A recording server span created by `TracingMiddleware` carries the explicit
conversation header as an attribute when the value is valid. Meaningful
framework child spans that call the common enrichment helpers also carry it,
but the framework does not promise identical attributes on every internal or
third-party span.

---

## 11. Required Patterns for Framework-Level Tracing

This section documents the **required patterns** used throughout the TruvaG3 framework for consistent distributed tracing. These patterns are implemented in [orchestrator.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/orchestrator.go) and [executor.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/executor.go).

### Pattern 1: Logger Nil Check

**Always check for nil before logging.** This ensures graceful degradation when logging is not configured.

```go
if o.logger != nil {
    o.logger.InfoWithContext(ctx, "Starting request processing", map[string]interface{}{
        "operation":      "process_request",
        "request_id":     requestID,
        "request_length": len(request),
    })
}
```

**Why this matters:**
- Components may run without a logger configured
- Prevents nil pointer panics in production
- Allows flexible deployment configurations

### Pattern 2: Operation Field in Every Log

**Every log entry MUST include an `operation` field.** This enables filtering and analysis across distributed systems.

```go
if o.logger != nil {
    o.logger.ErrorWithContext(ctx, "Plan generation failed", map[string]interface{}{
        "operation":   "plan_generation",  // REQUIRED
        "request_id":  requestID,
        "error":       err.Error(),
        "duration_ms": time.Since(startTime).Milliseconds(),
    })
}
```

**Standard operation values in orchestration:**
- `process_request` - Main request handling
- `plan_generation` - LLM plan creation
- `plan_execution` - Step execution
- `agent_discovery` - Finding agents in catalog
- `llm_call` - LLM API calls

### Pattern 3: Request ID Generation and Context Propagation

**Generate request_id early and propagate via context baggage.** This enables end-to-end request tracking.

```go
// Step 1: Generate unique request_id
requestID := generateRequestID()

// Step 2: Add to context baggage for downstream access
ctx = telemetry.WithBaggage(ctx, "request_id", requestID)

// Step 3: Set as span attribute
if span != nil {
    span.SetAttribute("request_id", requestID)
}

// Step 4: Include in all logs
if o.logger != nil {
    o.logger.InfoWithContext(ctx, "Starting request", map[string]interface{}{
        "operation":  "process_request",
        "request_id": requestID,  // Always include
    })
}
```

**Downstream retrieval:**

```go
// Any component can retrieve request_id from context baggage
var requestID string
if baggage := telemetry.GetBaggage(ctx); baggage != nil {
    requestID = baggage["request_id"]
}
```

### Framework Header Inventory

Header names are case-insensitive on the wire; documentation and new code use
the canonical `X-TruvaG3-*` spelling below. The executor sends these headers
when their source value is present:

| Header | Source | `core.ExtractRequestContext` | Tool-side server-span attribute |
|--------|--------|------------------------------|---------------------------------|
| `X-TruvaG3-Request-ID` | Matching managed correlation; otherwise W3C baggage `request_id` | `core.GetRequestID` | `request_id` |
| `X-TruvaG3-Original-Request-ID` | Matching managed correlation root; otherwise W3C baggage `original_request_id` | `core.GetOriginalRequestID` | `original_request_id` |
| `X-TruvaG3-Conversation-ID` | validated canonical core context | validated conversation candidate | validated `conversation_id` |
| `X-TruvaG3-Step-ID` | core step context | `core.GetStepID` | `step_id` |
| `X-TruvaG3-Phase-Number` | W3C baggage `phase_number` | `core.GetPhaseNumber` | `phase_number` |
| `X-TruvaG3-Plan-ID` | W3C baggage `plan_id` | `core.GetPlanID` | `plan_id` |
| `X-TruvaG3-Agent-Name` | W3C baggage `agent_name` | `core.GetAgentName` | `caller_agent_name` |
| `X-TruvaG3-Investigation-Owner` | W3C baggage `investigation_owner` | not extracted by this helper | not stamped by tracing middleware |

HITL webhook delivery separately uses `X-TruvaG3-Event`,
`X-TruvaG3-Checkpoint-ID`, and `X-TruvaG3-Request-ID`. Those webhook-control
headers are not the executor’s normal agent/tool call inventory.

### Conversation Correlation Is Optional and Fail-Open

`resolveConversationContext` is the orchestration-ingress authority. It
validates the selected identity and promotes it to metadata, core context, and
exact W3C baggage. The baggage member is marked with
`telemetry.WithMetricLabelEligibility(false)`.

If correlation is rejected, business execution continues without a
conversation identity. The framework increments the bounded
`orchestration.conversation_id.rejected.total` diagnostic counter using only
bounded `source`, `reason`, and `module` labels. Rejection does not record a
span exception, set error status, or require a DEBUG log.

### Common Span Attributes

The common span helpers mirror these baggage members when present:
`request_id`, `original_request_id`, `conversation_id`, `agent_name`,
`user_id`, `session_id`, and `ai.purpose`.

HTTP middleware validates the explicit conversation header before stamping the
server span. Baggage-sourced helpers propagate members as provided; normal
framework flows are safe because orchestration validates `conversation_id`
before adding it to baggage. Applications using generic baggage APIs are
responsible for validating values they add themselves.

Common enrichment is best-effort for meaningful framework child spans. Do not
require attribute parity on every third-party or internal span.

### Baggage Construction Limits

Both construction paths enforce 64 members, 128-byte keys, 512-byte values,
and an 8192-byte complete serialized W3C baggage value. The total includes
separators, encoding, and member properties.

Metric enrichment applies a separate centralized cardinality boundary.
`request_id`, `original_request_id`, `conversation_id`, `checkpoint_id`,
`user_id`, `session_id`, `trace_id`, `span_id`, `plan_id`, `step_id`, `pass_id`,
`investigation_owner`, and `provider_request_id` are never copied
automatically from baggage into metric labels. This does not remove or rewrite
an existing baggage member. Membership in this defensive deny-list does not
make a name framework-created baggage or a common span attribute; in
particular, framework AI code does not add `provider_request_id` to baggage.

`telemetry.WithBaggage` accepts multiple pairs, enforces the member cap for
each candidate as it is added, truncates overlong key/value input to the
per-item limits, and silently skips invalid or over-limit candidates.
`telemetry.WithBaggageExact` adds or replaces one member without truncation and
returns the original context plus a typed `BaggageExactError` if the complete
update is invalid or over limit.

### Pattern 4: telemetry.RecordSpanError for All Errors

**Record business-operation errors on the span for trace visibility.** This
makes failures visible in Jaeger. Optional correlation rejection is not a
business-operation failure and follows the fail-open rule above.

Preserve application-owned error content and its caller-visible error chain.
An application that requires sanitization installs its own transforming
logger, recorder or exporter explicitly; the framework does not infer which
payloads are sensitive. The AI module's existing
`providers.RecordObservationError` path records a derived exception and bounded
`ai.error_type` while marking the span failed. That is a legacy transformation
covered by the [Framework Design Principles' transitional exceptions](https://github.com/truvaagents/truva-g3/blob/main/FRAMEWORK_DESIGN_PRINCIPLES.md#payload-fidelity-and-application-data-ownership),
not a sanitization guarantee or a pattern to copy into new framework paths.

```go
agentInfo := e.findAgentByName(step.AgentName)
if agentInfo == nil {
    err := fmt.Errorf("agent %s not found in catalog", step.AgentName)

    // Record error on span FIRST (visible in Jaeger)
    telemetry.RecordSpanError(ctx, err)

    // Then log the error
    if e.logger != nil {
        e.logger.ErrorWithContext(ctx, "Agent not found in catalog", map[string]interface{}{
            "operation":  "agent_discovery",
            "step_id":    step.StepID,
            "agent_name": step.AgentName,
        })
    }
    return result
}
```

### Pattern 5: telemetry.Counter with Module Label

**Include the `module` label in all counter metrics.** This enables per-module metric analysis.

```go
telemetry.Counter("plan_generation.total",
    "module", telemetry.ModuleOrchestration,  // REQUIRED
    "status", "error",
)

// From orchestration/executor.go (success case)
telemetry.Counter("orchestration.hybrid_resolution.success",
    "capability", capability,
    "module", telemetry.ModuleOrchestration,  // REQUIRED
)
```

**Standard module constants:**
- `telemetry.ModuleOrchestration` - Orchestration module
- `telemetry.ModuleAI` - AI module
- `telemetry.ModuleResilience` - Resilience module
- `telemetry.ModuleCore` - Core module

### Pattern 6: request_id as First Span Attribute

**When calling `telemetry.AddSpanEvent()`, always put `request_id` as the first attribute.** This ensures consistent attribute ordering in Jaeger.

In this example, `utf8Preview` is an application-owned helper that limits prefix
bytes at a complete UTF-8 character boundary. It is not an exported telemetry
API. Orchestration uses its private `truncateTelemetryPreview` for this purpose;
plain byte slicing can make OTLP reject an otherwise valid batch.

```go
telemetry.AddSpanEvent(ctx, "llm.plan_generation.request",
    attribute.String("request_id", requestID),  // FIRST attribute
    attribute.String("prompt", utf8Preview(prompt, 2000)),
    attribute.Int("prompt_length", len(prompt)),
    attribute.Float64("temperature", 0.3),
    attribute.Int("max_tokens", 2000),
    attribute.Int("attempt", attempt),
)
```

### Redis/Valkey Adapter Boundary

Token-safe investigation cleanup emits the bounded
`memory.investigation.cleanup` outcome (`released`, `absent`, `not_owned`,
`unknown`) on the request trace. The enrichment hook's pending
`investigation_lease_cleanup:<ordinal>` effect is completed before terminal
execution recording, including failure/cancellation/suspension. Its diagnostic
data contains entity identity and observed outcome, not the private acquisition
ID. Legacy paths emit `memory.investigation.legacy_ownership`; they do not claim
token safety. Cleanup errors preserve the original request result. The optional
backend contract returns unknown errors to that owner rather than inventing
successful deletion.

The Redis/Valkey adapters added for the DB-0 cluster keyspace do not create a
span for every Redis command. They preserve the caller's `context.Context`, so
an existing request span remains correlated through command cancellation and
any context-aware diagnostic log, while higher-level discovery,
orchestration, HITL, memory, and hook spans remain the useful trace boundary.
Topology resolution, startup probes, and owned-client shutdown occur outside a
user request and therefore do not manufacture trace context.

Repairable projection failures—such as stale discovery cleanup, execution or
LLM-debug index updates, TTL extension, and schedule-index cleanup—remain
fail-open. They emit bounded logs but do not call `RecordSpanError`, because the
authoritative business operation succeeded. A Redis failure returned by the
authoritative adapter path remains the caller's responsibility to record on
the enclosing business span.

The same ownership rule applies to Redis-backed memory. Episodic memory,
activity, investigation, and digest operations that deliberately fail open do
not mark the active request span as failed; their enclosing memory hook records
the meaningful degraded business outcome. Distributed-lock operations return
their errors without also recording them in the adapter, so the reflection or
other maintenance workflow that owns the lock decision determines whether its
span failed. This avoids both false failures and duplicate exception events.

`TaskIndexReconciler` is low-level periodic projection maintenance. Successful
ticks intentionally create neither logs nor spans; a failure emits one bounded
non-context WARN. This follows the rule against tracing every internal
operation and prevents a framework-lifecycle context from being presented as a
user-request trace. Applications that need a trace for a larger maintenance
workflow should create one root span around that workflow rather than one per
Redis command.

The Registry Viewer's readiness check is an application-level exception, not a
framework adapter call. Concurrent HTTP waiters share one process-wide PING;
each waiter honors its own request deadline, while the coalesced PING is
detached and bounded by the Redis client's socket deadline. It emits no
request-scoped log or span, so no canceled request trace is retained or
misattributed to another waiter.

### Complete Error Handling Pattern

Here's the complete pattern combining all requirements:

```go
func (e *Executor) executeStep(ctx context.Context, step *Step) *StepResult {
    // Get request_id from context (propagated via baggage)
    var requestID string
    if baggage := telemetry.GetBaggage(ctx); baggage != nil {
        requestID = baggage["request_id"]
    }

    result, err := e.doWork(ctx, step)
    if err != nil {
        // 1. Record error on span (visible in Jaeger)
        telemetry.RecordSpanError(ctx, err)

        // 2. Add span event with request_id first
        telemetry.AddSpanEvent(ctx, "step.execution.error",
            attribute.String("request_id", requestID),
            attribute.String("step_id", step.StepID),
            attribute.String("error", err.Error()),
        )

        // 3. Emit counter metric with module label
        telemetry.Counter("orchestration.step.failed",
            "step_type", step.Type,
            "module", telemetry.ModuleOrchestration,
        )

        // 4. Log with nil check, operation field, and request_id
        if e.logger != nil {
            e.logger.ErrorWithContext(ctx, "Step execution failed", map[string]interface{}{
                "operation":  "step_execution",
                "request_id": requestID,
                "step_id":    step.StepID,
                "error":      err.Error(),
            })
        }

        return &StepResult{Success: false, Error: err.Error()}
    }

    return result
}
```

---

## 12. Best Practices

### DO

1. **Always pass context through your code:**
   ```go
   // GOOD
   result, err := processData(ctx, input)

   // BAD
   result, err := processData(input)  // Lost trace context!
   ```

2. **Include trace IDs in logs for correlation:**
   ```go
   // Extract trace context and include in logs
   tc := telemetry.GetTraceContext(ctx)
   log.Printf("Processing request trace_id=%s span_id=%s", tc.TraceID, tc.SpanID)
   ```

3. **Initialize telemetry early:**
   ```go
   func main() {
       initTelemetry("my-service")
       defer telemetry.Shutdown(context.Background())
       // ... rest of main
   }
   ```

4. **Exclude noisy endpoints:**
   ```go
   config := &telemetry.TracingMiddlewareConfig{
       ExcludedPaths: []string{"/health", "/metrics", "/ready"},
   }
   ```

5. **Reuse HTTP clients:**
   ```go
   // GOOD - create once
   client := telemetry.NewTracedHTTPClient(nil)

   // BAD - creates connection pool per request
   for _, url := range urls {
       client := telemetry.NewTracedHTTPClient(nil)  // Don't do this!
       client.Get(url)
   }
   ```

6. **Inject telemetry into components that create spans:**
   ```go
   // Enable orchestrators to create child spans linked to parent requests
   if provider := telemetry.GetTelemetryProvider(); provider != nil {
       orchestrator.SetTelemetry(provider)
   }
   ```

### DON'T

1. **Don't forget `context.Background()` for background tasks:**
   ```go
   // If you're starting a background goroutine, use a fresh context
   // Note: For custom spans, use OpenTelemetry's tracer directly:
   //   tracer := otel.Tracer("my-service")
   //   ctx, span := tracer.Start(context.Background(), "background-task")
   go func() {
       ctx := context.Background()
       // ... work with ctx
   }()
   ```

2. **Don't trace every internal operation:**
   ```go
   // For custom spans, use OpenTelemetry's tracer:
   tracer := otel.Tracer("my-service")

   // BAD - too noisy
   for i := 0; i < 1000; i++ {
       _, span := tracer.Start(ctx, "loop-iteration")
       doTinyThing()
       span.End()
   }

   // GOOD - trace meaningful operations
   ctx, span := tracer.Start(ctx, "process-batch")
   for i := 0; i < 1000; i++ {
       doTinyThing()
   }
   span.End()
   ```

3. **Don't forget to call `Shutdown()`:**
   ```go
   // BAD - traces may be lost
   func main() {
       telemetry.Initialize(config)
       runApp()
       // Exit without flushing!
   }

   // GOOD
   func main() {
       telemetry.Initialize(config)
       defer telemetry.Shutdown(context.Background())  // Flushes pending traces
       runApp()
   }
   ```

---

## 13. Troubleshooting

### Problem: Traces Not Appearing in Jaeger

**Symptoms:** Services are running, but no traces in Jaeger UI.

**Check 1: OTEL Collector connectivity**
```bash
# Check if collector is running
kubectl get pods -n truvag3-examples | grep otel-collector

# Check collector logs
kubectl logs -n truvag3-examples deployment/otel-collector
```

**Check 2: Service environment variables**
```bash
# Verify OTEL endpoint is set
kubectl exec -n truvag3-examples deployment/weather-tool -- env | grep OTEL
# Should show: OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
```

**Check 3: Telemetry initialization**
```bash
# Check service logs for telemetry initialization
kubectl logs -n truvag3-examples deployment/weather-tool | grep -i telemetry
# Should show: "Telemetry initialized for weather-service"
```

### Problem: Traces Are Disconnected

**Symptoms:** Traces appear, but agent and tools have separate traces (not connected).

**Cause:** Context not propagating between services.

**Fix 1: Use `NewRequestWithContext`**
```go
// WRONG
req, _ := http.NewRequest("POST", url, body)

// RIGHT
req, _ := http.NewRequestWithContext(ctx, "POST", url, body)
```

**Fix 2: Use `TracedHTTPClient`**
```go
// WRONG - regular http.Client doesn't inject headers
client := &http.Client{}

// RIGHT - traced client injects traceparent header
client := telemetry.NewTracedHTTPClient(nil)
```

### Problem: Logs Don't Have Trace IDs

**Symptoms:** Traces work, but logs don't show `trace.trace_id`.

**Cause:** Not extracting trace context from the request context.

**Fix:**
```go
// WRONG - no trace context in log
log.Printf("Processing request")

// RIGHT - extract and include trace ID
tc := telemetry.GetTraceContext(ctx)
log.Printf("Processing request trace_id=%s span_id=%s", tc.TraceID, tc.SpanID)
```

### Problem: Too Many Traces (Noisy)

**Symptoms:** Millions of traces, hard to find important ones.

**Current behavior:** The built-in tracer provider uses
`sdktrace.AlwaysSample()` for every telemetry profile. Selecting
`ProfileProduction` changes endpoint, cardinality and circuit-breaker defaults;
it does not reduce trace sampling. Its legacy `PIIRedaction` flag is configuration
data only; the metric/trace provider does not apply it as a sanitizer.

If trace-volume reduction is required, treat it as an explicit deployment or
framework design decision and validate that it preserves the investigation and
HITL traces your operators need. There is currently no sampling-rate field in
`telemetry.Config`.

**Reduce noise by excluding health endpoints:**
```go
config := &telemetry.TracingMiddlewareConfig{
    ExcludedPaths: []string{"/health", "/metrics", "/ready", "/live"},
}
```

### Problem: High Latency from Tracing

**Symptoms:** Service is slower after adding tracing.

**Check 1: Ensure collector is batching**
```yaml
# In otel-collector config
processors:
  batch:
    timeout: 1s
    send_batch_size: 1024  # Don't send one trace at a time!
```

**Check 2: Use async export (default)**
The telemetry module uses asynchronous export by default. If you've customized it, ensure you're not using synchronous export.

---

## 14. Quick Reference

### Adding Tracing to a New Service

```go
// 1. Initialize telemetry
telemetry.Initialize(telemetry.Config{
    ServiceName: "my-service",
    Endpoint:    os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
})
defer telemetry.Shutdown(context.Background())

// 2. Add TracingMiddleware to framework
framework, _ := core.NewFramework(component,
    core.WithMiddleware(telemetry.TracingMiddleware("my-service")),
)

// 3. Use TracedHTTPClient for outgoing calls
client := telemetry.NewTracedHTTPClient(nil)

// 4. Always pass context
req, _ := http.NewRequestWithContext(ctx, "POST", url, body)
resp, _ := client.Do(req)

// 5. Include trace ID in logs for correlation
tc := telemetry.GetTraceContext(ctx)
log.Printf("Message trace_id=%s span_id=%s", tc.TraceID, tc.SpanID)
```

### Environment Variables

| Variable | Description | Example |
|----------|-------------|---------|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTEL Collector endpoint | `http://otel-collector:4318` |
| `APP_ENV` | Application profile selection used by example initialization code | `production`, `development` |

### Key Types and Functions

| Type/Function | Purpose |
|---------------|---------|
| `telemetry.TracingMiddleware()` | Extracts trace from incoming requests |
| `telemetry.NewTracedHTTPClient()` | Injects trace into outgoing requests (simple form) |
| `telemetry.NewTracedHTTPClientWithTransport()` | Injects trace with custom transport (production) |
| `telemetry.GetTraceContext(ctx)` | Returns `TraceContext` struct with `.TraceID` and `.SpanID` |
| `telemetry.HasTraceContext(ctx)` | Returns true if context has valid trace info |
| `telemetry.AddSpanEvent(ctx, name, attrs...)` | Add named events to the current span |
| `telemetry.RecordSpanError(ctx, err)` | Record an error on the current span |
| `telemetry.SetSpanAttributes(ctx, attrs...)` | Add attributes to the current span |
| `telemetry.GetTelemetryProvider()` | Returns `core.Telemetry` for injecting into orchestrators |
| `telemetry.TracingMiddlewareConfig` | Configure path exclusions, span names |

### Telemetry Profiles

All profiles currently use 100% trace sampling through
`sdktrace.AlwaysSample()`. Their differences are operational defaults:

| Profile | Trace sampling | Other defaults |
|---------|----------------|----------------|
| `ProfileDevelopment` | 100% | Local endpoint, high cardinality limit, no circuit breaker |
| `ProfileStaging` | 100% | Staging endpoint, lower cardinality limit, circuit breaker |
| `ProfileProduction` | 100% | Production endpoint, strictest cardinality limits, circuit breaker |

Legacy `PIIRedaction`/`PIIPatterns` configuration fields are not consumed by the
metric/trace emission path. Sanitization is application-owned; selecting a
profile does not redact application payloads.

---

## 15. LLM Telemetry in Orchestration (Automatic)

When using the orchestration module, **LLM interactions are automatically traced** without any additional developer code. This gives you complete visibility into AI operations within Jaeger.

### What Gets Captured Automatically

The orchestration module emits span events for every LLM interaction:

| Event Name | Description | Key Attributes |
|------------|-------------|----------------|
| `llm.plan_generation.request` | AI prompt for routing plan creation | `prompt`, `prompt_length`, `temperature`, `max_tokens`, `model`¹ |
| `llm.plan_generation.response` | AI response for routing plan | `response`, `prompt_tokens`, `completion_tokens`, `total_tokens`, `duration_ms` |
| `llm.micro_resolution.request` | AI prompt for parameter binding | `capability`, `prompt`, `hint`, `model`¹ |
| `llm.micro_resolution.response` | AI response for parameter binding | `capability`, `response`, `duration_ms` |
| `llm.synthesis.request` | AI prompt for result synthesis | `original_request`, `prompt`, `step_count`, `temperature`, `max_tokens`, `model`¹ |
| `llm.synthesis.response` | AI response for synthesis | `response`, `prompt_tokens`, `completion_tokens`, `total_tokens`, `duration_ms` |
| `error_analyzer.llm_error_analysis_start` | Error analysis begins | `error_type`, `original_error`, `capability`, `tool_name` |
| `error_analyzer.llm_error_analysis_result` | Error analysis result | `reason`, `recoverable`, `suggested_changes`, `has_suggestions` |
| `error_analyzer.llm_error_analysis_retry` | Automatic retry with suggested fixes | `capability`, `original_params`, `suggested_changes`, `retry_count` |
| `contextual_re_resolution.start` | Layer 4 semantic retry begins | `step_id`, `capability`, `retry_count`, `http_status`, `source_data_keys`, `model`¹ |
| `contextual_re_resolution.complete` | Layer 4 semantic retry finished | `should_retry`, `analysis`, `corrected_params_count`, `duration_ms` |
| `contextual_re_resolution.error` | Layer 4 LLM call failed | `error`, `duration_ms` |
| `semantic_retry_applied` | Executor applies corrected parameters | `step_id`, `capability`, `analysis`, `corrected_params` |
| `result_trim.structural` | Structural trimming analysis begins | `request_id`, `step_id`, `agent_name`, `original_bytes`, `budget_bytes`, `keyword_count` |
| `result_trim.completed` | Per-step trimming outcome (emitted whenever a trim changed the result — `content_lost` **or** `trimmed_bytes` ≠ `original_bytes`; read the `content_lost` attribute, not the event's presence, to detect real loss) | `request_id`, `step_id`, `agent_name`, `method`, `content_lost`, `original_bytes`, `trimmed_bytes`, `fields_kept`, `fields_dropped`, `backfilled_count`\*, `threshold_skipped`\*, `budget_allocated`\*, `keywords`\*, `matched_paths`\*, `source_coverage_ratio`\*, `llm_input_bytes`\*, `segments_analyzed`\*, `segments_total`\*, `partial_coverage`\*, `combine_truncated`\* |
| `result_trim.synthesis` | Total bytes at synthesis start | `request_id`, `original_total_bytes`, `prompt_length`, `step_count` |
| `result_trim.micro_resolution` | Source data trimmed for parameter binding | `request_id`, `step_id`, `capability`, `original_bytes`, `trimmed_bytes`, `configured_budget_bytes`, `effective_budget_bytes` |
| `result_trim.agent_input` | Parameter trimmed before agent HTTP call | `request_id`, `step_id`, `agent_name`, `parameter_name`, `original_bytes`, `trimmed_bytes`, `budget_bytes` |
| `result_trim.semantic_retry` | Source data trimmed for Layer 4 retry | `request_id`, `step_id`, `capability`, `original_bytes`, `trimmed_bytes`, `configured_budget_bytes`, `effective_budget_bytes` |
| `result_distill.mapreduce_route` | A result was routed to map-reduce (vs the single call) | `request_id`, `step_id`, `original_bytes`, `estimated_tokens`, `reason` (`context` = over the token estimate / `threshold` = over `MapReduceThresholdBytes`) |
| `result_distill.stage1_complete` | Stage-1 structural pre-filter done | `request_id`, `step_id`, `original_bytes`, `prefiltered_bytes` |
| `result_distill.stage2_complete` | Stage-2 LLM distillation returned | `request_id`, `step_id`, `distilled_bytes`, `prompt_tokens`, `completion_tokens`, `total_tokens`, `duration_ms` |
| `result_distill.mapreduce_complete` | A map-reduce distillation finished | `request_id`, `step_id`, `chunks_total`, `chunks_completed`, `combined_bytes`, `llm_input_bytes`, `chunk_strategy` (`array`/`wrapper`/`lines`/`bytes`), `combine_truncated_reason`\* (`reduce_failed`/`over_context`) |
| `result_distill.cache_hit` | A supplied `DigestCache` served a prior distillation | `request_id`, `step_id`, `cached_bytes` |
| `result_distill.llm_failed` | A distill call failed and fell open to the structural floor | `request_id`, `step_id`, `error`, `duration_ms` |
| `llm.event_summarization.request` | Batched LLM call for step summaries | `request_id`, `step_count`, `prompt_length`, `model`¹ |
| `llm.event_summarization.response` | Summarization result | `request_id`, `response_length`, `model`¹ |
| `memory.event_summarization.outcome` | Built-in batch semantic coverage, distinct from provider completion | `request_id`, `outcome` (`complete`/`partial`/`fallback`/`llm_unavailable`/`parent_cancelled`/`summary_timeout`), `expected`, `accepted`, `batch_excluded`, `rejected_entries`, `rejected_entities`, `complete_array`, `truncated`, additive `entity_fields.*` counts |
| `orchestration.template.dependency_inclusion` | Successful template-source load outside `depends_on` | `request_id`, `reason` (`declared_prior_phase` or `undeclared_reference`), `step_id`, `referenced_step`; not a scheduler mutation or AI call |
| `memory.activity_compaction.outcome` | Non-empty digest usability after provider completion | `request_id`, `outcome` (`usable`/`fallback`), `digest_bytes` |
| `memory.episodic.read` | Read observation for the bounded recent-event window; legacy readers do not expose read health | `request_id`, `status` (`read_succeeded`/`read_failed`/`legacy_unobserved`), `returned_events`, `limit` |
| `memory.record.summary_coverage` | Recorder summary coverage, not durable-write confirmation | `request_id`, `source` (`builtin`/`custom`/`heuristic`), `eligible`, `summarized`, `fallback`; `entity_fields.*` only for observed built-in batches |
| `llm.activity_compaction.request` | Full activity compaction LLM call | `request_id`, `event_count`, `prompt_length` |
| `llm.activity_compaction.response` | Compaction result | `request_id`, `response_length` |
| `llm.activity_compaction.incremental_request` | Incremental digest update LLM call | `request_id`, `new_event_count`, `prompt_length` |
| `llm.activity_compaction.incremental_response` | Incremental update result | `request_id`, `response_length` |
| `activity.compaction.cache_decision` | Digest path for the bounded returned event window; finding an entry does not mean it was reused | `request_id`, `cache_hit`, `path`², `coverage` (`returned_window`/`limited_window`/`unknown`), `duration_ms` |
| `memory.enrichment.injected` | Memory context injected into planning prompt | `request_id`, `entities_found`, `context_chars` |
| `memory.record.events_written` | Events recorded after execution | `request_id`, `agent_name`, `events_recorded` |
| `memory.entity_extraction.completed` | Entity extraction outcome — emitted at both `MemoryEnrichmentHook.BeforePlanning` and `MemoryRecordHook.AfterExecution` (once per step at the record hook). Request metadata can supply or augment record entities independently of model summaries. | `request_id`, `step_id`³, `hook` (`enrichment`/`record`), `extractor_type` (`noop`/`llm`/`custom`/`none`), `source` (`llm_entities`/`explicit_metadata`/`request_metadata`/`request_and_step`/`none`), `entities_found` |
| `memory.reflection.entity_processed` | Reflection job successfully extracted ≥1 fragment for an entity. Added to the `memory.reflection_pass` parent span (see "Reflection Job Spans" below). | `pass_id`, `entity_type`, `entity_id`, `fragments` |
| `memory.reflection.llm_response` | Reflector LLM call completed for one entity. Added to the `memory.reflection` child span. | `request_id`, `response_length` |
| `user_memory.recall.identity` | Recall identity facts for user | `request_id`, `user_id`, `namespace` |
| `user_memory.enrichment.injected` | User profile injected into planning prompt | `request_id`, `user_id`, `facts_count`, `profile_chars` |
| `user_memory.extraction.llm_request` | LLM fact extraction from conversation | `request_id`, `user_id` |
| `user_memory.extraction.complete` | Extraction + reconciliation finished | `request_id`, `user_id`, `candidates`, `stored` |
| `user_memory.summary.llm_request` | Session summary LLM generation | `request_id`, `user_id` |
| `user_memory.summary.stored` | Session summary fact stored | `request_id`, `user_id` |
| `activity.coordination.complete` | Activity signals discovered and formatted | `request_id`, `signals_discovered`, `signals_shown` |
| `activity.cleanup.complete` | Direct `ActivityCleanupHook` submitted removal after synthesis; managed requests use the request owner's `activity.cleanup.submitted` event instead | `request_id` |
| `activity.renewal.submitted` / `activity.cleanup.submitted` | Managed request owner submitted a TTL renewal or removal; a nil provider error is not independent backend-health confirmation | `request_id`, `provider_error_observed` |
| `pipeline.short_circuit.decision` | A before-planning hook proposed a short-circuit and the framework accepted or rejected it | `request_id` first, hook name, bounded provenance kind, bounded reason, and status. Accepted decisions also mark the parent request span with `pipeline.short_circuit=true` |
| `orchestrator.streaming.fallback` | A caller requested streaming but the configured AI client lacked native streaming capability | `request_id` first and bounded `reason=client_streaming_unsupported` |
| `orchestrator.construction.rejected` | A public operation was rejected because a source-compatible convenience constructor produced a poisoned orchestrator | `request_id` first when available, bounded operation, and `reason=invalid_configuration`; paired with a sanitized span error and counter |
| `orchestrator.remediation.triggered` | Phase loop forced a remediation continuation after one or more steps were skipped because their template-referenced dependencies failed; the next phase runs even if the current plan marked itself terminal. Rare — at most once per orchestration. `has_failure_pattern` records whether a shared-error pattern summary was embedded into the remediation prompt. | `request_id`, `phase_number`, `plan_id`, `skipped_count`, `skipped_step_ids`, `has_failure_pattern` |
| `orchestrator.clarification_short_circuit` | Planner emitted `needs_user_input` and the phase loop terminated early instead of starting another phase. Conditional — only present on clarification turns. | `request_id`, `phase_number`, `question`, `missing_field_count`, `prior_completed_steps` |
| `orchestrator.synthesis.clarification_mode` | Synthesizer entered clarification mode and used the augmented system prompt to weave the planner's question into a conversational reply. Conditional — only on clarification turns. | `request_id`, `question`, `missing_field_count`, `has_partial_progress` |
| `orchestrator.terminal_synthesis.normalized` | Acceptance-time normalizer stripped a terminal synthesis pseudo-step and collapsed the plan toward a zero-step terminal plan (the framework synthesizes the final answer). NOT an error — no `RecordSpanError`. Paired counter: `orchestration.plan.terminal_synthesis_normalized`. | `request_id`, `plan_id`, `dropped_agent`, `dropped_capability`, `remaining_steps` |
| `orchestrator.plan_validation.exhausted` | Plan still failed validation after `MaxValidationRounds` regenerations; the phase fails explicitly rather than dispatching a known-bad plan. Paired with `RecordSpanError` and counter `orchestration.plan.validation_exhausted` (`error_type=plan_validation_exhausted`). | `request_id`, `phase_number`, `rounds` |
| `orchestrator.plan.normalized` | Generated-plan reserved numeric-index references and prior-phase dependencies were normalized before validation; application payloads are not semantically repaired | `request_id`, `phase_number`, `changes` |
| `orchestrator.plan_regeneration.selection` | Initial/no-accumulated-results regeneration reused the captured selection/prompt, or built a new selection when reuse was unavailable or invalidated. Continuation regeneration uses the request event below instead. | `request_id`, `selection_reused` |
| `llm.continuation_plan_regeneration.request` | Continuation regeneration is about to call the model; `selection_reused` records whether its selected prompt/catalog was reused | `request_id`, `prompt_length` (bytes), `phase_number`, `selection_reused`, bounded `validation_error`, optional `model` |
| `semantic_template_resolution` | Scoped semantic fallback inferred a non-null value from the referenced step's own output. This is inference, not exact binding; the inferred value itself is not an event attribute. | `request_id`, `step_id`, `param_name`, `source_step`, `original_template`, `binding_method=inferred` |
| `llm.hallucination_detected` | A generated plan named an unavailable agent. Initial planning and continuation emit different attribute sets. | Both: `request_id`, `hallucinated_agent`. Initial: `allowed_agent_count`, `hall_retry`, `max_hall_retries`, `attempt`. Continuation: `phase_number`. |
| `llm.hallucination_enhanced_retry_fallback` | Rebuilding enhanced tiered selection for an unavailable-agent retry failed; recovery uses the original prompt result. | `request_id`, `error`, `hallucinated_agent`, `hall_retry`, `fallback_reason=enhanced_tiered_selection_failed` |
| `llm.plan_generation.parse_error` | Initial/replacement plan decoding failed, including missing empty-plan intent | `request_id`, `error`, bounded `reason`, `attempt`, `will_retry`; unavailable-agent replacements also carry `hall_retry` and `retry_context=hallucination_recovery` |
| `llm.continuation_plan_generation.parse_error` | Continuation plan decoding failed before validation or dispatch | `request_id`, `error`, bounded `reason`, `attempt`, `will_retry`, `phase_number` |
| `llm.plan_generation.retry_parse_correction` | Replacement after an unavailable agent is about to receive the latest parse/intent feedback | `request_id`, bounded `reason`, `hall_retry` |
| `llm.plan_generation.retry_parse_exhausted` | Replacement parse/intent correction exhausted the unavailable-agent retry budget; paired counter `plan_generation.retry_parse_exhausted` | `request_id`, `reason`, `error`, `retries_exhausted` |
| `orchestrator.plan_validation.regeneration_parse_error` | Malformed regeneration spent a validation round; no malformed plan was dispatched | `request_id`, `phase_number`, `round`, `will_retry`, `error` |
| `parameter.binding.rejected` | Pre-dispatch binding rejected a parameter shape; paired counter `orchestration.parameter.binding_rejected` and `parameter_binding` error log | `request_id`, `step_id`, `reason=shape_mismatch`, `dispatch_count=0` |
| `failure_evidence.projected` | Failed-operation view was projected under its effective encoded byte budget; omitted views retain the existing failure markers | `request_id`, `step_id`, `effective_limit_bytes`, `raw_bytes`, `rendered_bytes`, `omitted` |
| `failure_evidence.policy_omitted` | Application input policy returned an error, so inputs for that attempt were omitted; ordinary policy denials do not emit this event | `request_id`, `step_id`, `attempt` |
| `hitl.notification.failed` | A framework-owned authoritative checkpoint was saved, but the application notification handler failed. The checkpoint remains durable and the request is not failed; this diagnostic intentionally does not record the raw handler error | `request_id` first, `checkpoint_id`, `original_request_id`, `error_type=notification` |
| `llm.tiered_selection.empty_recovered` | Tiered selector returned `[]`; defensive recovery used `prior_tool_ids` from phase context instead of the all-agents fallback, preserving tiered selection's token-saving purpose. Rare — only fires when the selector returns empty in a continuation phase. | `request_id`, `prior_count`, `attempt` |
| `llm.tiered_selection.validation_failed` | Parsed selection contains invalid exact IDs; bounded correction shares the existing attempt allowance and frozen catalog. Debug records carry the actual answer and correction prompt, once per call. | `request_id`, `attempt`, `accepted_count`, `rejected_count`, `will_retry` |
| `llm.tiered_selection.retained_subset` | Correction ended without a valid replacement; use the last validated nonempty subset while the caller is active. This is not provider-health failure accounting. | `request_id`, `selected_tool_count`, `reason` (`provider_error`, `empty_response`, `semantic_empty`, `parse_failed`, `feedback_unavailable`, `invalid_selection`) |
| `orchestrator.child_steps_extracted` | A retained, registered framework-delegation view includes observed child outcomes and omission counts. Failed effects may be uncertain; skipped steps were not dispatched. Custom receipts keep generic rendering. | `request_id`, `child_steps_found`, `child_steps_count`, `child_steps_omitted`, bounded `child_capabilities`, `step_id`, `agent_name` |
| `llm.tiered_selection.semantic_empty_phase1` | Phase 1 (or continuation without prior tools) saw a semantic-empty `[]` selector response; retries are short-circuited and the sentinel error is returned so `selectTools` falls back to all-agents after exactly one LLM call. Common for memory-recall and conversational queries. | `request_id`, `attempt` |

\* Conditionally present — only included when > 0 or non-empty.
¹ `model` attribute is only present when a model override is configured (via `With*Model()` or `TRUVAG3_*_MODEL` env var).
² `path` values: `full` (no reusable entry), `cached` (unchanged window),
`incremental` (all previous events remain unchanged and additions fit the
threshold), `full_recompact` (a compatible entry exists but events changed,
expired from the window, were displaced, the window policy changed, or additions
exceed the threshold),
and `raw_fallback` (failed/empty compaction; bounded current raw events are shown).
An incompatible view/AI fingerprint or cache TTL expiry yields `full`.
`cache_hit` records presence of a compatible decoded entry with window metadata, not reuse or mere
key existence. `coverage=limited_window` means the query bound was reached;
no coverage value certifies the whole retained history. Reuse requires a
successful observed read and a stable semantic fingerprint from the built-in
compactor. Independently implemented external compactors cannot opt into the
package-private fingerprint method and bypass reuse.
³ `step_id` is only present when emitted from the record hook (one event per step). The enrichment hook emits one event per request without `step_id` because enrichment runs once per request.

Entity `source` describes indexing provenance, not application success or
independently verified truth. At the record hook, `request_metadata` means the
configured request extractor supplied entities without step entities;
`request_and_step` means both sources contributed. These sources do not require
model summarization to succeed. Read/digest/renewal/cleanup effect IDs are listed
in the [pipeline hooks guide](../orchestration/PIPELINE_HOOKS_GUIDE.md#10-built-in-hooks-reference).

### Delegation views and partial cancellation evidence

Delegated continuation views reuse `result_trim.completed` with `step_id`,
`method=digest`, `content_lost`, original/encoded body byte counts and allocated
budget. The continuation budget event also reports `delegated_views`,
`retained_cost_bytes` and `protected_budget_overflow`; child facts and full framing
participate in delegated retention costs. Ordinary digest accounting remains
unchanged. These are derived views: raw responses, dispatches, binding values
and LLM debug evidence remain intact. `content_lost` includes actual prior
processor loss and omissions in this emitted view, not an unused intermediate
digest's hypothetical cuts.

Cancellation can now return observed partial results at existing joined
boundaries. Result metadata carries available `termination_reason` (`cancelled`
or `deadline`), `execution_error` and `context_cause`; it does not infer the
initiator of unknown cancellation. Individual successful calls remain successful,
the aggregate is unsuccessful, and the existing managed finalizer still owns
lifecycle classification. Returning those partial execution results does not
itself trigger synthesis, another terminal publisher or post-success hooks.
Direct-plan records still have no
managed lifecycle and use unsuccessful-result error retention.

### Clarification and application delivery evidence

A planner's `needs_user_input` ends its current turn with the existing
clarification termination reason; it is not an error or HITL waiting state.
`orchestrator.clarification_short_circuit` and
`orchestrator.synthesis.clarification_mode` describe that execution's question.
A child's event or phase-plan question does not establish that its parent asked
the user or that a browser received it. Preserve immediate parent/step links
and each execution's own request identity when inspecting this evidence.

The synthesis prompt's `<clarification_needed>` contains one JSON-encoded
object. JSON string escapes such as `\u003c` keep literal tag-like content
inside the data; these are not HTML entities. Raw LLM debug records retain that
exact model-facing prompt. JSON decoding the section once restores the original
structured fields. Model synthesis output, post-hook terminal response, raw
clarification and observed SSE bytes are
separate evidence and can differ in representation and wording.

Existing clarification metrics are:

| Metric | Type | Meaning |
|---|---|---|
| `orchestrator.clarification_turns` | Counter | Planner turns ending with a clarification |
| `orchestrator.clarification.missing_field` | Counter | One increment per reported missing field, using the existing `field` label |
| `orchestrator.clarification_turn.prior_phase_count` | Histogram | Phases preceding the question |
| `orchestrator.clarification_turn.prior_step_count` | Histogram | Step results accumulated before the question |
| `orchestrator.clarification_turn.latency_ms` | Histogram | Request duration at clarification completion |
| `orchestrator.synthesis.clarification_mode` | Counter | Built-in synthesis entered clarification mode |

These observations concern the producing execution. They do not confirm
parent escalation, task completion, notification delivery or a human answer.
Earlier failed steps retain their original outcomes. For field names and
caller ownership, see the [clarification contract](../reference/API_REFERENCE.md#clarification-outcomes-and-delegated-callers).

If an application's final SSE `done` write or flush fails after framework
completion, record the delivery error on the application operation with context,
execution `request_id`, `operation`, `error` and `duration_ms`. Keep the stored
framework lifecycle and its existing terminal log unchanged. Application failure
metrics replace application success for that delivery; no second framework
terminal event or fabricated retry/resume span is emitted. Successful local
write/flush is not a human acknowledgment. This delivery change adds no metric
dimensions; question text remains in response/debug evidence. The existing
per-field counter above is separate from application-delivery metrics.

### Dependency-Only Termination

Dependency-only fixed-point termination uses the existing
`orchestrator.forced_terminal` event with `request_id` first,
`reason=repeated_failed_dependencies`, `phase_number`, and the causal
`failed_dependencies` IDs. It marks the owning request span failed with a
bounded description. IDs are trace attributes, not metric labels. The exact
skipped-step reasons and planned inputs remain in the execution record;
Registry Viewer reads those records rather than reconstructing them from traces.

### Background-Job Spans

Most orchestration instrumentation in the table above is **span events** attached to a parent span that already exists for the user request. Meaningful instrumented background jobs are different: they run detached from any user request (no inbound HTTP call), so there is no pre-existing parent span to attach events to. Those jobs create dedicated root spans so each significant pass appears as a self-contained trace tree in Jaeger. Low-level storage maintenance such as `TaskIndexReconciler` remains failure-log-only, as described in the Redis/Valkey adapter boundary above.

The scheduler records metrics for every poll. It creates a `scheduler.tick`
span when it finds due schedules or when polling fails. The span uses the
poll's start timestamp so its duration includes lock acquisition and the due
lookup. The correlated failure log and span preserve the error returned by the
lock or schedule store. A separate `failure_class` identifies timeouts,
cancellations and other backend failures. Applications that require filtering
supply their own logger or exporter. A due tick provides its span ID to the
dispatched task for the executor's link.

In-tree background jobs that follow this pattern: `memory.ReflectionJob` (LLM-driven Tier 2→3 reflection — bridging episodic events to semantic knowledge; distinct from Tier 2 `compact` maintenance), `core.MemoryStoreSweeper` (periodic eviction of expired `*core.MemoryStore` entries), and `orchestration.CheckpointExpiryProcessor` (provider-neutral HITL expiry polling and delivery).

| Span Name | Created By | Typical Lifetime | Attributes |
|-----------|-----------|------------------|------------|
| `memory.reflection_pass` | `ReflectionJob.RunOnce` ([memory/reflection_job.go](https://github.com/truvaagents/truva-g3/blob/main/memory/reflection_job.go)) — root span covering one entire pass | Tens of seconds to a few minutes per pass, depending on how many entities qualify and how fast the LLM responds | `pass_id`, `domain`, `age_threshold` |
| `memory.reflection` | `LLMMemoryReflector.Reflect` ([memory/reflector.go](https://github.com/truvaagents/truva-g3/blob/main/memory/reflector.go)) — child span per entity processed in the pass | A few seconds per entity (one LLM call) | `request_id`, `entity_type`, `entity_id` |
| `memory.sweep_pass` | `MemoryStoreSweeper.runSweepPass` ([core/memory_store.go](https://github.com/truvaagents/truva-g3/blob/main/core/memory_store.go)) — root span covering one eviction-sweep tick. Created only when `WithMemoryStoreSweeperTelemetry` is set; otherwise the sweeper emits metrics + logs without spans | Sub-millisecond to a few milliseconds per pass for typical per-agent caches (~10³ entries) | `sweep_id`, `interval`, `deleted_count`, `duration_ms` |
| `hitl.expiry_scan` | `CheckpointExpiryProcessor.processBatch` ([orchestration/checkpoint_expiry_processor.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/checkpoint_expiry_processor.go)) — root span covering one bounded polling pass. Created through the optional provider supplied by `WithCheckpointExpiryTelemetry`; the no-op default keeps telemetry optional | Up to the processor's bounded scan timeout (currently 30 seconds) | `request_id` (`hitl-expiry-*`), `batch_limit`, `claimed_count`, `processed_count`, `failed_count`, `status`, `duration_ms` |
| `hitl.expiry_process` | `CheckpointExpiryProcessor.processCheckpoint` — one span per claimed checkpoint, created under the scan context and linked to the stored original request trace when its trace/span IDs are valid | Usually milliseconds plus callback delivery time | `request_id`, `original_request_id`, `checkpoint_id`, `original_trace_id`, `link.type=hitl_expiry`, `trigger=expiry_processor`, `status` |

**Span tree** for a pass that processes 3 entities:

```
memory.reflection_pass                           pass_id=reflect-19e210c3
│
├── memory.reflection  entity=pod/product-catalog-api
│   └── ai.chain.generate_response               (reflector LLM call)
│
├── memory.reflection  entity=pod/orch-1774585774
│   └── ai.chain.generate_response
│
└── memory.reflection  entity=pod/agent-with-human-approval
    └── ai.chain.generate_response
```

**Span events** on the tree above (visible in Jaeger's "Logs" tab when you click on the respective span — they are *not* separate tree nodes):

- On each `memory.reflection` span: one `memory.reflection.llm_response` event recording the LLM response length
- On the `memory.reflection_pass` span: one `memory.reflection.entity_processed` event per entity that produced ≥1 fragment (so 0 to N events per pass, where N is the entity count)

**Trace correlation with user requests**: `pass_id` is also injected into OTel baggage as `request_id`, so both the orchestration `request_id` filter in Jaeger and the `request_id` field in agent logs find reflection-pass traces alongside user-request traces. Reflection passes sort into the same timeline as user activity with IDs of the form `reflect-XXXXXXXX`. See [AGENT_MEMORY_USER_GUIDE.md — Long-Term Knowledge Retention](../memory-and-chat/AGENT_MEMORY_USER_GUIDE.md#long-term-knowledge-retention-the-reflection-job) for the broader context.

Checkpoint-expiry scans use the same convention with synthetic request IDs of
the form `hitl-expiry-*`. Scan logs and the `hitl.expiry_scan` root span carry
that ID. Each `hitl.expiry_process` span additionally carries the checkpoint's
request-family identifiers and an OTel link to the suspended request when the
stored trace context is valid. Backend error text is not placed on these spans
or framework logs; bounded sentinel errors mark failures, while provider-owned
diagnostics remain the place for backend-specific detail.

### What Developers See in Jaeger

When you click on an orchestration span in Jaeger and expand the **Logs** tab, you'll see detailed LLM interactions:

```
▼ llm.plan_generation.request
  prompt: "You are an AI orchestrator. Given available tools and a user request..."
  prompt_length: 2456
  temperature: 0.3
  max_tokens: 2000

▼ llm.plan_generation.response
  response: "Based on the user request, I recommend the following execution plan..."
  prompt_tokens: 1234
  completion_tokens: 456
  total_tokens: 1690
  duration_ms: 2341
```

The following illustrative diagnostic chain requires a correction-permitted
error and the executor's correction gates. The shipped `country-info-tool`
returns `retryable:false` for its local validation/not-found responses and therefore stops instead;
this is not a trace promised for that shipped response.

```
▼ error_analyzer.llm_error_analysis_start
  error_type: "invalid_parameter"
  original_error: "The country parameter '대한민국' is not a valid ISO country code"
  capability: "get_country_info"
  tool_name: "country-info-tool"

▼ error_analyzer.llm_error_analysis_result
  reason: "The country parameter '대한민국' is provided in Korean..."
  recoverable: true
  suggested_changes: {"country":"South Korea"}
  has_suggestions: true

▼ error_analyzer.llm_error_analysis_retry
  capability: "get_country_info"
  original_params: {"country":"대한민국"}
  suggested_changes: {"country":"South Korea"}
  retry_count: 1
```

For **semantic retry scenarios** (Layer 4), where computation is needed to fix
parameters, the same permission/gates apply. In particular, the shipped
`currency-tool`'s amount-validation error refuses retries; the trace below assumes
an explicit opt-in for that safely correctable error:

```
▼ error_analyzer.analysis_complete
  should_retry: false
  reason: "Cannot be fixed by modifying request parameters..."
  suggested_changes_count: 0

▼ contextual_re_resolution.start
  step_id: "step-5-convert_currency"
  capability: "convert_currency"
  retry_count: 0
  http_status: 400
  source_data_keys: 5

▼ contextual_re_resolution.complete
  should_retry: true
  analysis: "The amount should be 100 × 468.285 = 46828.5 USD"
  corrected_params_count: 3
  duration_ms: 1247

▼ semantic_retry_applied
  step_id: "step-5-convert_currency"
  capability: "convert_currency"
  corrected_params: {"from":"USD","to":"KRW","amount":46828.5}
```

For **result trimming scenarios**, where large step results are reduced before synthesis:

```
▼ result_trim.structural
  request_id: "abc-123"
  step_id: "step-1"
  agent_name: "devops-tool"
  original_bytes: 296000
  budget_bytes: 32768
  keyword_count: 4

▼ result_trim.completed
  request_id: "abc-123"
  step_id: "step-1"
  agent_name: "devops-tool"
  method: "structural"
  original_bytes: 296000
  trimmed_bytes: 31842
  fields_kept: 12
  fields_dropped: 47
  backfilled_count: 3
  keywords: "pods,status,namespace,running"
  matched_paths: "data.items[0].status,data.items[0].metadata.namespace"
```

For **shared memory scenarios**, you'll see pipeline hooks and LLM compaction as dedicated child spans:

Historical-view budgeting emits `memory.enrichment.view_bounded` with
`request_id`, `view_version` (`event-detail/v2-record-facts`), `event_format` (`named|tuple`),
`budget_bytes`, `context_bytes` and a bounded
`outcome=empty|complete|partial|budget_too_small`. Each nonempty section emits
`memory.enrichment.section_bounded` with `request_id`, closed `section` kind
(domain/entity/investigation/knowledge), and admitted/omitted/shortened/duplicate
counts. These events contain no event text or IDs. The existing structured hook
effect includes the same view report. `memory.enrichment.injected` retains
byte-valued `context_chars` for compatibility and adds explicit `context_bytes`,
`budget_bytes` and `view_outcome`. A complete view is not proof of complete
backend history or backend health.

```
▼ pipeline.hook.before_planning.memory-enrichment (2836ms)
  ▼ activity.compaction.cache_decision
    cache_hit: true
    path: "incremental"
    duration_ms: 2705

  ▼ memory.enrichment.injected
    entities_found: 0
    context_chars: 6424

  └─ orchestrator.activity_compaction_incremental (2704ms)  ← child span
       new_event_count: 4
       ▼ llm.activity_compaction.incremental_request
         prompt_length: 3193
       ▼ llm.activity_compaction.incremental_response
         response_length: 2006

▼ pipeline.hook.after_execution.memory-record (1545ms)
  ▼ memory.record.events_written
    events_recorded: 1

▼ pipeline.hook.before_planning.activity-announcement (2ms)
  ▼ activity.coordination.complete
    signals_discovered: 2
    signals_shown: 1
```

`AfterPlanningHook` invocations appear as
`pipeline.hook.after_planning.<hook-name>` after a phase reaches its final
validated planner-produced plan and before HITL or execution. Hook-returned plan
bodies are never span attributes or events. Accepted/rejected outcomes are
counted by `orchestration.pipeline.after_planning`; rejected mutations also
emit the bounded `after_planning_hook` WARN documented in the logging guide.
An ordinary rejection continues with the prior valid plan. A
`RequiredAfterPlanningHook` rejection records the same existing reason/status
labels, then marks the phase/request path failed with
`RequiredAfterPlanningError`; no downstream HITL or tool-execution span may
follow for that phase. The hook span starts before cloning and covers return-type
and plan validation. A clone failure therefore records a failed span as well as
the bounded rejection metric and warning, even though the callback did not run.
A phase that reuses a saved plan skips `AfterPlanning` and its hook span.
For a saved phase 3, inspect `orchestrator.phase.3`. The validation event
records the `plan_source` and `phase_number`.

| Saved plan source | Validation event on the phase span |
|---|---|
| `application_resume` (application-managed worker) | `orchestrator.resume.validation_skipped` |
| `hitl_resume` (human approval) | `hitl.resume.validation_skipped` |

For example, a worker resuming phase 3 can produce this event in Jaeger.
The IDs are illustrative.

```text
orchestrator.phase.3
└── orchestrator.resume.validation_skipped
    request_id   = orch-102
    plan_id      = plan-001
    phase_number = 3
    plan_source  = application_resume
```

This event identifies the saved plan. To determine which calls actually ran,
[compare the producing request IDs](../operations/DEV_TOOLS_GUIDE.md#which-steps-count-toward-elapsed-time)
on individual results.

### Pipeline-Hook Evidence: Traces vs Execution Debug

Pipeline-hook traces and execution-debug evidence answer different questions:

| Surface | Authoritative for | Payload policy |
|---------|-------------------|----------------|
| `pipeline.hook.<phase>.<hook-name>` spans | Request timing, causal placement, and whether the complete callback/validation boundary failed | Bounded span attributes and ordinary error observations; hook-returned plans and effect payloads are excluded |
| `StoredExecution.PipelineHooks` | Ordered invocation outcomes, recorded pipeline decisions, and the exact, versioned effects reported by each hook | Exact-fidelity, opt-in execution-debug data governed by the configured `ExecutionStore` |

On normal return, each hook span includes `pipeline.hook.failure_policy`,
`pipeline.hook.action`, and `pipeline.hook.reason`. These bounded attributes
match the execution record's `Decision` and do not require an execution-debug
store. For example, an optional callback error is `fail_open` / `continue` /
`hook_error`; a required after-planning callback error is `fail_closed` /
`terminate` / `hook_error`. Both spans record the callback error, but only the
second boundary stops the request. Required clone failure records invocation
status `skipped` with action `terminate`: the callback could not run.
Missing decision evidence means unknown, not success. A panic at a hook boundary
records `failed` with action `propagate_panic` and reason `panic`, then closes
that hook span before re-throwing the original value. Its ordinary error policy
is still recorded; a fail-open policy does not suppress panics. The shared
request boundary marks and closes the failed request span. A phase-loop panic
also closes the active phase span and cancels its timeout; a native-stream
AfterSynthesis panic closes the enclosing synthesis span. Earlier completed
phase evidence remains in the execution record. No new span family, metric, or
trace-based reconstruction is introduced. This contract covers the synchronous
hook boundary, not independent application goroutine panics or process exits.

For native streaming, the completed synthesis model call is recorded before
AfterSynthesis hooks run. A later hook panic therefore leaves a successful raw
`synthesis_streaming` interaction alongside a failed hook/request. Its debug
duration measures the model call and excludes subsequent hook work; it is not
evidence of a successfully delivered final application response.

The Registry Viewer reads `StoredExecution.PipelineHooks`; it does not query
Jaeger or another tracing backend to reconstruct hook cards. The effect-capture
path does not copy an effect's `Data` or `Error` into span attributes, span
events, or logs. This keeps distributed tracing useful for timing and causality
without turning it into an unbounded body store.

An `AfterPlanningHook` span remains open through clone, return-type, and plan
validation checks, so a rejected hook result cannot appear as a successful
span. Callback failures are also recorded on their phase span while the exact
failure remains available in the opt-in execution record.

For built-in hook provider calls, a fail-open provider error marks the active
span failed with a bounded `error_type` and a fixed exception message. Raw
provider text is not copied into ordinary trace attributes or events; the exact
value remains in the corresponding execution-debug effect. Custom hook
callback errors remain application-owned observations and are not silently
rewritten by the framework.

`KnowledgeExtractionHook` is asynchronous. Its scheduling callback remains on
the request's `pipeline.hook.after_synthesis.knowledge-extraction` span, while
the detached work starts a fresh
`pipeline.hook.async.knowledge-extraction` root span linked to that scheduling
span. The detached context copies bounded W3C baggage, including `request_id`,
onto the hook-owned shutdown context; it does not inherit request cancellation
or keep the ended request span as a parent. If trace context is absent, the
operation degrades to an unlinked root span. Exact model output, fragments, and
per-provider observations remain execution-debug effects rather than trace
attributes.

For **conversation-history preparation**, the orchestration request trace now includes a dedicated prepare span, and optionally a nested compaction span on Tier 2 paths:

```
▼ orchestrator.process_request (4821ms)
  ▼ conversation_history.prepare (37ms)
    request_id: "orch-123"
    original_request_id: "orch-123"
    path: "metadata_turns"  // metadata_text | metadata_turns | hook

    ▼ conversation_history.compact (24ms)  // only when Tier 2 runs
      request_id: "orch-123"
      original_request_id: "orch-123"
      prior_summary_chars: 812
      new_turns: 6
      result_chars: 391

  ▼ pipeline.hook.before_planning.memory-enrichment (2836ms)
  ▼ ai.chain.generate_response (planner call)
```

### Zero Developer Configuration Required

This telemetry is **built into the orchestration framework** at:
- [orchestration/orchestrator.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/orchestrator.go) - Plan generation, phase loop short-circuit, termination_reason classification
- [orchestration/micro_resolver.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/micro_resolver.go) - Parameter resolution
- [orchestration/synthesizer.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/synthesizer.go) - Result synthesis, clarification mode
- [orchestration/tiered_capability_provider.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/tiered_capability_provider.go) - Tiered tool selection, semantic-empty short-circuit
- [orchestration/error_analyzer.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/error_analyzer.go) - Error analysis and recovery
- [orchestration/contextual_re_resolver.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/contextual_re_resolver.go) - Semantic retry (Layer 4)
- [orchestration/structural_trimmer.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/structural_trimmer.go) - Result trimming analysis
- [orchestration/executor.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/executor.go) - Agent input trimming
- [orchestration/memory_hooks.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/memory_hooks.go) - Memory enrichment and recording
- [orchestration/activity_compactor.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/activity_compactor.go) - Activity compaction (full + incremental)
- [orchestration/event_summarizer.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/event_summarizer.go) - Event summarization
- [orchestration/activity_hooks.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/activity_hooks.go) - Activity coordination signals

**Developers don't need to add any code** to get LLM visibility. Simply:
1. Use the orchestration module as documented
2. Enable telemetry (as shown in this guide)
3. View traces in Jaeger

### Use Cases for LLM Telemetry

| Scenario | What to Look For |
|----------|------------------|
| Slow orchestration requests | Check `duration_ms` on LLM response events |
| High AI costs | Sum `total_tokens` across requests |
| Poor routing decisions | Read the `prompt` and `response` to understand AI reasoning |
| Failed parameter binding | Check `llm.micro_resolution.*` events |
| Error recovery debugging | Follow `error_analyzer.*` events for the full recovery chain |
| Semantic retry debugging | Follow `contextual_re_resolution.*` and `semantic_retry_applied` events |
| Prompt engineering | Export prompts from traces to analyze and improve |
| Result data loss debugging | Read `content_lost` on `result_trim.completed` — it is the **authoritative** loss signal (`true` = content was dropped; an explicit `false` = verified lossless). Do **not** infer loss from `original_bytes` vs `trimmed_bytes`: re-serialization (pretty→compact, annotations) shrinks bytes without losing content, so a byte drop is not proof of loss and equal bytes is not proof of none. For distillation coverage, check `source_coverage_ratio`, `partial_coverage`, and `segments_analyzed` vs `segments_total`, and follow the `result_distill.*` events (`mapreduce_route` → `stage1_complete`/`mapreduce_complete`). Use `result_trim.structural` to inspect keyword extraction. |

### Example: Debugging LLM Error Recovery

To analyze how the orchestrator recovered from an error:

1. Find the trace in Jaeger using `request_id` or time filter
2. Locate the span with `error_analyzer.*` events
3. Examine:
   - `error_analyzer.llm_error_analysis_start` - What error occurred
   - `error_analyzer.llm_error_analysis_result` - What the LLM suggested
   - `error_analyzer.llm_error_analysis_retry` - What parameters were retried
4. If the retry succeeded, you'll see a subsequent successful tool call span

This automatic visibility into AI decision-making makes debugging orchestration issues straightforward without instrumenting your own code.

---

## 16. HITL Cross-Trace Correlation

Human-in-the-Loop (HITL) flows cross an asynchronous boundary: the interrupt
trace normally ends while a human reviews the checkpoint, and a later resume
request starts a new trace. TruvaG3 links those traces while retaining two
different forms of correlation:

- `original_request_id` identifies the interrupt/resume request family.
- `conversation_id` identifies the broader multi-turn conversation and remains
  the same across unrelated top-level turns in that conversation.

### Framework-Owned Resume Contract

TruvaG3 uses **trace links** (not parent-child relationships) to connect resume traces to their original requests. This is the correct semantic model because:

1. Resume operations are causally related but not direct children of the paused operation
2. The original trace may have already ended
3. Resume can happen long after the original request

The HITL controller stores `OriginalTraceID`, `OriginalSpanID`, and
`OriginalRequestID` in `ExecutionCheckpoint`. Its framework-owned shallow
metadata copy also carries a valid canonical `conversation_id` when one is
present.

Application handlers call `ResumeCoordinator`; its executor receives the
restored context and calls the normal result-bearing processing path. For SSE,
use `ResumeWithExecutor` with a request-local callback. Do not load a checkpoint
and call `BuildResumeContext` as a replacement for acquiring ownership.

```go
executor := orchestration.ResumeExecutorFunc(func(
    ctx context.Context, checkpoint *orchestration.ExecutionCheckpoint,
) (*orchestration.ExecutionResult, error) {
    // Use the real terminal result; successful tool steps alone are not success.
    _, execution, err := orchestrator.ProcessRequestWithExecution(
        ctx, checkpoint.OriginalRequest, checkpoint.UserContext,
    )
    return execution, err
})
config, err := orchestration.LoadResumeCoordinatorRuntimeConfigFromEnvironment(
    orchestration.DefaultResumeCoordinatorRuntimeConfig(), os.LookupEnv,
)
if err != nil { return err }
coordinator, err := orchestration.NewResumeCoordinator(
    checkpointStore, executor, config, orchestration.WithResumeLogger(logger),
)
if err != nil { return err }

// At the request boundary:
_, err = coordinator.ResumeExecution(ctx, checkpointID)
return err
```

The coordinator calls `BuildResumeContext` exactly once after a successful
claim and owns its cleanup. The helper remains the single owner of the linked
`hitl.resume` span and correlation restoration. A rejected claim creates no
resume span; its rejection event belongs to the caller span, if present.
The claim occurs before span creation. The helper's existing
`hitl.trace_link_created` event comes first, followed by
`hitl.resume.claimed` (recorded after the acquisition), then execution and
terminal events.

Stored checkpoint lineage is authoritative. The migrated handlers do not
accept an HTTP header override for `original_request_id`. Internal attempt
and process-owner IDs belong only in structured logs and trace attributes,
never in metric labels or added baggage. Canonical conversation-ID validation
and the original trace link are unchanged.

`BuildResumeContext`:

1. validates that the checkpoint is resumable;
2. resolves `original_request_id`, falling back from
   `checkpoint.OriginalRequestID` to `checkpoint.RequestID`;
3. scrubs inherited conversation identity and restores only a valid
   checkpoint `conversation_id`;
4. places that conversation ID into exact, metric-ineligible W3C baggage
   before the resume span starts;
5. creates the linked `hitl.resume` span using the stored original trace/span;
6. sets `checkpoint_id`, `interrupt_point`, `request_id`,
   `original_request_id`, `link.type=hitl_resume`, and the validated
   `conversation_id` on that span;
7. propagates `original_request_id` and restores resume mode, plan, completed
   steps, pre-resolved parameters, request mode, and sanitized metadata.

An invalid or capacity-rejected checkpoint conversation ID is omitted and
increments the bounded rejection counter. It does not fail the resume or mark
the span as failed.

### Understanding Trace Links vs Parent-Child

In Jaeger, you'll see two types of trace relationships:

| Relationship | Visual | When to Use |
|--------------|--------|-------------|
| **Parent-Child** | Nested spans under parent | Synchronous operations within the same request |
| **Trace Link** | "References" section in span details | Async resumption, cross-request correlation |

```
Jaeger View:
┌─────────────────────────────────────────────────────────────────┐
│ Trace: 7a8b9c0d1e2f (hitl.resume - 2.5s)                       │
│                                                                 │
│ References: (click to view linked trace)                        │
│   └─ FOLLOWS_FROM: 1a2b3c4d5e6f (chat.process_request)         │
│                                                                 │
│ Tags:                                                           │
│   checkpoint_id: cp-abc123                                      │
│   original_request_id: req-xyz789                               │
│   conversation_id: chat-456                                     │
│   link.type: hitl_resume                                        │
└─────────────────────────────────────────────────────────────────┘
```

### Finding HITL Traces in Jaeger

**Method 1: Search by Original Request ID**
```
Service: agent-with-human-approval
Tags: original_request_id=req-xyz789
```

**Method 2: Search by Checkpoint ID**
```
Service: agent-with-human-approval
Tags: checkpoint_id=cp-abc123
```

**Method 3: Search the Whole Conversation**
```
Service: agent-with-human-approval
Tags: conversation_id=chat-456
```

**Method 4: Follow Links from Original Trace**
1. Find the original trace that created the checkpoint
2. Look for spans with `hitl_checkpoint_created` events
3. Note the `checkpoint_id`
4. Search for traces with that `checkpoint_id` tag

### Complete HITL Tracing Flow

```
┌─────────────────────────────────────────────────────────────────┐
│                     HITL Cross-Trace Correlation                 │
└─────────────────────────────────────────────────────────────────┘

TRACE A: Original Request (trace_id: aaa111)
├── chat.process_request (span_id: bbb222)
│   conversation_id: chat-456
│   request_id: req-xyz789
│   ├── orchestrator.process_request
│   │   ├── orchestrator.generate_plan
│   │   └── [HITL checkpoint created]
│   │       Event: hitl_checkpoint_created
│   │       Tags: checkpoint_id=cp-abc123
│   └── [Trace ends - waiting for approval]
│
│       [Human reviews and approves - minutes/hours later]
│
TRACE B: Resume Request (trace_id: ccc333)
├── hitl.resume (span_id: ddd444)
│   │   References: FOLLOWS_FROM trace_id=aaa111, span_id=bbb222
│   │   Tags: original_request_id=req-xyz789
│   │         checkpoint_id=cp-abc123
│   │         conversation_id=chat-456
│   │         link.type=hitl_resume
│   │   Baggage: original_request_id=req-xyz789
│   │            conversation_id=chat-456 (metric-ineligible)
│   │
│   ├── orchestrator.process_request  ← Baggage propagated
│   │   ├── HTTP POST → weather-tool  ← Baggage propagated
│   │   └── orchestrator.synthesize
│   └── [Response returned]
└─────────────────────────────────────────────────────────────────┘

In Jaeger:
- Find Trace A by request_id or time
- See "hitl_checkpoint_created" event with checkpoint_id
- Search for Trace B using checkpoint_id or original_request_id
- Search all turns and related executions using conversation_id
- Click "References" in Trace B to jump to Trace A
```

### Resume lifecycle observations

These observations belong to the coordinator, not an application-created
second resume span. Every new event places `request_id` first. Before the
executor creates its request ID, it is the incoming request ID if available;
later observations use the actual resumed execution ID. Stored
`original_request_id` and validated `conversation_id` remain separate.

| Event | Meaning |
|---|---|
| `hitl.resume.rejected` | Validation or claim rejection on the caller span; no execution started |
| `hitl.resume.claimed` | Durable claim acquired; recorded after the linked span is created |
| `hitl.resume.started` | Application executor starts; absent for saved-successor recovery |
| `hitl.resume.continued` | Parent-to-successor transition persisted |
| `hitl.resume.completed` | Successful terminal result and completion persisted |
| `hitl.resume.claim_lost` | Confirmed loss of ownership after claiming |
| `hitl.resume.failed` | Other settled failure, cancellation, deadline, or propagated panic |

Healthy renewal ticks are counter-only: no repeated logs or events.
Terminal failures mark the owning span as failed. The returned error retains
its original causes; these new diagnostic records use bounded descriptions,
not copied model/checkpoint/backend payloads.

| Counter | Closed labels in addition to `module=orchestration` | Emission |
|---|---|---|
| `orchestration.hitl.resume_attempt_total` | `outcome=claimed/in_progress/not_resumable/not_found/invalid_input/cancelled/deadline/failed` | Once when validation/claim settles |
| `orchestration.hitl.resume_renewal_total` | `outcome=succeeded/claim_lost/failed/cancelled`; `phase=periodic/finalization` | Once per actual renewal call, including the final renewal |
| `orchestration.hitl.resume_outcome_total` | `outcome=completed/continued/failed/cancelled/deadline/claim_lost/panic`; `stage=restore/recovery/execute/renew/release/finalize` | Once per acquired attempt after settlement; none for rejected claims |

A stopped timer without a call adds no renewal count. These are process-local
emission rules, not durable exactly-once accounting after crashes.
`RecordCheckpointStatus` / `orchestration.hitl.checkpoint_status_total`
counts only **successfully persisted human-command transitions**, after CAS.
It does not count failed CAS attempts, backend retries, or resume ownership
transitions. Expiry counters retain their separate semantics.

| Log operation | Level / status |
|---|---|
| `hitl_resume_claim` | INFO / `success` or expected `rejected`; backend failure ERROR / `error`; canceled/deadline WARN / `rejected` |
| `hitl_resume_start` | INFO / `success` (started, not completed) |
| `hitl_resume_continue` | INFO / `interrupted` after persistence |
| `hitl_resume_complete` | INFO / `success` after persistence |
| `hitl_resume_claim_lost` | ERROR / `error` |
| `hitl_resume_fail` | ERROR / `error`; cancellation/deadline alone WARN / `error` |

Log fields include `operation`, `status`, known request/original-request/
conversation IDs, `checkpoint_id`, `attempt_id`, and internal `owner`.
Terminal logs add numeric `duration_ms` and the selected `stage`/`outcome`.
Successor transitions add `successor_checkpoint_id`. None of these IDs enters
metric labels or new high-cardinality baggage.

Failure `error_type` is restricted to
`validation/claim/context_restore/execution/renewal/successor/finalization/claim_release/claim_lost/cancelled/deadline/panic`.
Expected rejection `reason` is
`invalid_input/in_progress/not_resumable/not_found`; successful and expected
state-rejection records omit failure diagnostics.

### Key Functions for HITL Tracing

| Function | Purpose |
|----------|---------|
| `orchestration.BuildResumeContext` | Validate the checkpoint, restore correlation/resume state, and create the linked resume span |
| `telemetry.StartLinkedSpan` | Low-level linked-span primitive used by the framework helper |
| `telemetry.GetTraceContext` | Capture the active trace/span IDs when creating a checkpoint |

### Best Practices for HITL Tracing

1. **Use the controller-created checkpoint** — It captures typed trace and
   request-lineage fields automatically.

2. **Use the coordinator-owned context** — `ResumeCoordinator` calls and cleans up `BuildResumeContext`; adapters use the
   returned context for resumed processing.

3. **Do not duplicate link or baggage setup** — The framework helper owns both.

4. **Choose the correct search key** — Use `checkpoint_id` or
   `original_request_id` for one resume family; use `conversation_id` across
   top-level turns.

5. **Treat missing trace context as graceful degradation** — The helper creates
   an unlinked root span when the stored original trace/span is absent.

---

## 17. AI Module Distributed Tracing

In addition to the orchestration module's LLM telemetry (which captures prompt/response events), the **AI module itself** emits distributed tracing spans for each AI request. These spans give you visibility into the actual AI API calls, including token usage, retry behavior, and HTTP-level details.

### Critical: Initialization Order

**The most common issue with AI tracing is initialization order.** The telemetry module MUST be initialized BEFORE creating the AI client.

```go
func main() {
    // ✅ CORRECT ORDER

    // 1. Set component type for service_type labeling
    core.SetCurrentComponentType(core.ComponentTypeAgent)

    // 2. Initialize telemetry BEFORE creating agent/AI client
    initTelemetry("my-agent")
    defer telemetry.Shutdown(context.Background())

    // 3. Create agent/AI client AFTER telemetry is initialized
    // The AI client will now receive the telemetry provider
    agent, err := NewMyAgent()  // Internally uses ai.WithTelemetry(telemetry.GetTelemetryProvider())
}
```

If you create the AI client before telemetry is initialized, `telemetry.GetTelemetryProvider()` returns `nil` and no AI spans will be captured.

### AI Spans Captured

When a response is available, logical `ai.generate` / `ai.stream` spans emit
the following bounded completion facts:

| Attribute | Meaning |
|---|---|
| `ai.response.content_source` | `final`, `reasoning_fallback`, or `mixed` when reported; otherwise `unknown` |
| `ai.response.finish_reported` | Whether the aggregate response has a nonempty `FinishReason` |
| `ai.response.token_limit_reached` | True for `length`, `max_tokens`, `max_output_tokens`, or Gemini `MAX_TOKENS` |
| `ai.response.content_bytes` | Byte length of `AIResponse.Content`, not characters or tokens |
| `ai.response.reasoning_bytes` | Byte length of the separate `AIResponse.ReasoningContent` channel |

Provider spans can record `ai.service_tier` for a recognized served tier.
Claude provider spans can also record `ai.speed` from the response usage.
These properties come from provider responses and remain outside metric labels.
OpenAI-wire, Gemini, and Claude adapters populate aggregate completion facts.
Use the provider's finish value to distinguish completion, refusal and output
limits. An unreported finish reason yields `finish_reported=false`. When the
call has no response, the logical span omits these response attributes.

Exact finish text and separate reasoning are preserved in opt-in LLM debug
records. The logical AI spans above use bounded flags, not raw reasoning or
finish text. Separately, orchestration's native synthesis span can emit exact
`synthesis.finish_reason`. These values do not belong in baggage or metric labels.
Truncation evidence does not itself declare application failure.

An interrupted native synthesis span is marked failed with a bounded
partial-stream exception and `synthesis.partial=true`.
`synthesis.interruption_reason` is `interrupted`, `cancelled` or
`deadline_exceeded`, classified from the returned error, not a guessed provider
finish reason. The exact cause is retained in the failed synthesis debug
interaction and response errors; it is not copied into this span exception.

When orchestration defers the generic AI recorder, its typed debug interaction
is authoritative: it copies these completion facts from that exact call's
response, including an available partial response on error. This does not emit
an additional logical call or token count. Validation-only audit interactions
are not additional provider completions.

When properly configured, the AI module emits these spans:

| Span Name | Description | Key Attributes |
|-----------|-------------|----------------|
| `ai.generate` | Logical normalized generation | `ai.provider`, `ai.model`, `ai.surface`, `ai.purpose`, token usage, policy adjustments |
| `ai.stream` | Logical normalized streaming call | Same normalized identity, usage, and policy attributes as `ai.generate` |
| `ai.chain.generate` / `ai.chain.stream` | Ordered provider failover | Shared success attributes `ai.chain.attempt`, `ai.chain.entry_name`, `ai.chain.successful_entry`, and `ai.chain.total_duration_ms`, plus bounded status, `ai.chain.abort_reason` for aborted calls, and `ai.chain.failover_reason`; recovered, aborted, and exhausted local route-resolution or invocation-viability failures use `route` rather than `unknown`. Provider-specific billing/quota failures use `provider_retryable`, including an `IsRetryable` HTTP 429; ordinary 429 responses remain `rate_limit`. Exhaustion classification comes from the final attempted error |
| `ai.chain.provider_attempt` / `ai.chain.stream_attempt` | One provider entry attempt | Stable non-secret entry name, attempt status/duration, retry marker, and sanitized bounded failure metadata; route failures use `ai.error_type=route` |
| `ai.generate_response` / `ai.stream_response` | Provider-local preparation and execution | Semantic provider/model, optional sanitized route identity, and provider-specific execution attributes. OpenRouter may additionally record bounded `ai.response.model` and `ai.provider_request_id` as described below |
| `ai.get_embeddings` | Bedrock Titan embedding operation | `ai.provider`, bounded Titan V1/V2 semantic family, `ai.text_length`, embedding dimensions, bounded error classification |
| `ai.invoke_model` | Direct Bedrock model invocation; a child of `ai.get_embeddings` for Titan embeddings | `ai.provider`, `ai.surface`, request/response lengths, bounded error classification; the embedding child carries only the bounded Titan V1/V2 semantic family, and raw SDK model/profile IDs are omitted |
| `ai.request.prepared` (event) | Single metadata-only evidence event for the effective orchestration request, including the no-report/provider-failure path | `request_id` first, purpose, requested/resolved model, report presence, adjustment count, policy stability, optional provider/surface/operation, and stable policy fingerprint. Prompt/system bodies, provider patches, credentials, and adjustment details are excluded |
| `ai.request.rejected` (event) | AI dispatch rejected before a provider call | `request_id` first, purpose, and bounded rejection reason such as `prompt_assembly`; prompt bodies and raw error text are excluded |
| `ai.http_attempt` | Each wire attempt; decode-aware adapters include response consumption | `ai.attempt`, `ai.max_retries`, `ai.is_retry`, `ai.attempt_status`, `ai.attempt_duration_ms`, real `http.status_code`; decode-aware failures add `ai.semantic_status_code`, `ai.retryable`, `ai.error_type`. Available usage is `ai.attempt_usage_available` and `ai.attempt_{prompt,completion,total}_tokens`, not additional logical token counters |

For a successful streaming chain, find the `ai.request.prepared` event
with `ai.request.operation=stream`. When `ai.request.policy_stable=true`,
the event includes `ai.request.policy_fingerprint` for the entire ordered
chain. The provider's `ai.stream` span describes a single entry, so its
fingerprint can differ even in a one-entry chain.

If the provider span reports a stable fingerprint but the event shows
`ai.request.policy_stable=false`, check that every entry and wrapper supports
[streaming preflight](../building/CUSTOM_AI_PROVIDER_GUIDE.md#implement-semantic-fingerprinting)
and returns a stable identity. Also check whether the selected entry's route
or policy changed between preflight and execution. Stability alone does not
indicate a cache hit.

For decoded attempts, `ai.attempt_duration_ms` includes response consumption and
body closure. On success it matches the successful attempt's `duration_ms` in
the `ai_http_success` Debug log or `ai_request_recovery` Info log; it does not
include earlier attempts or backoff waits. Transport-only attempts measure
through response headers. Failure/partial-stream attempts emit no success log.
These logs do not add spans or logical request/token counters.

Buffered OpenAI-wire decoding now retains the original reader/JSON cause behind
its stable message. Existing AI observations can therefore report `cancelled` or
`deadline` when those causes occur instead of losing them as generic decode
failures. The decoder exposes an observed non-EOF body-read failure separately:
it maps to existing `transport`; malformed/type-invalid/unfinished JSON at clean
EOF maps to `decode`. Context and partial-stream classifications retain precedence,
and response bytes and original causes stay intact. Compatible execution retains
an expired attempt context only when the error does not already carry it, keeping
the decoder's exact message in that case. Cancelled/expired attempts do not recover,
including a provider-call deadline while the outer caller is still active. OpenRouter's
eligible 408 errors preserve real/semantic status 408 and its bounded `timeout`
type, with `ai.retryable` reflecting caller/output eligibility. Their existing
chain flag produces `failover_reason=provider_retryable`; no new span, metric,
label or retry budget is introduced. A zero budget still produces one attempt.

Every operation span that returns an error is marked failed, including both an
outer embedding span and its invocation child when the invocation fails. This
is expected nested observability rather than duplicate logical
instrumentation. Provider-boundary exception messages are sanitized; the
original error remains available to the caller through `errors.Is` and
`errors.As`.

Provider-local spans distinguish the semantic model from a route-owned wire
deployment. A stable application-sanitized route identity may be attached as
`ai.request.route_identity`; raw route-owned deployment names,
publisher-model IDs, inference-profile IDs/ARNs, endpoint URLs, query values,
and credential scopes must not be recorded.

Provider-reported response identity is a separate, opt-in observation
contract. An adapter may expose it only through an explicit provider-scoped
allow-list that bounds and validates the value and whose tests prove that
sibling provider aliases cannot emit it. OpenRouter is currently the only
allowed adapter: a syntactically validated public model slug of at most 256
bytes may be recorded as `ai.response.model`, and an `X-Generation-Id` matching
`gen-[A-Za-z0-9_-]+` and bounded to 128 bytes may be recorded as
`ai.provider_request_id`. Invalid values are omitted.

Within traces, validated generation IDs can appear on owned `ai.http_attempt`
spans. The provider-local span receives response identity only when a response
object is available; it is not guaranteed on terminal errors with no response.
Response model remains on that provider span. Adapters opting into `ExecuteWithRetryDecoded` report
non-HTML decoded failures as `ai.attempt_status=decoded_error`, including real
HTTP errors as well as provider failures carried by HTTP 200. The original
`http.status_code` is preserved alongside the semantic status and retry
classification. Transport errors, HTML proxy errors and adapters using the
transport-only loop retain their other attempt-status classifications.
The same validated values may appear as `response_model` and
`provider_request_id` in structured successful-response logs. Framework code
does not add them to baggage or metric labels, the reference Loki configuration
does not promote them to stream labels, and deployments must preserve that
label-cardinality boundary. Neither identifier replaces framework
`request_id`.

Bedrock's public direct `InvokeModel` surface therefore omits `ai.model`. When
that operation is the child of `GetEmbeddings`, both spans record only the
bounded Titan V1 or V2 semantic family.

The AI layer reports provider token usage but does not derive or emit an
`ai.cost_usd` value. Provider prices, discounts, cached-token rules, and billing
semantics change independently of the framework, so an inferred currency value
would not be authoritative. Join token usage with the provider's billing export
when accurate cost reporting is required.

### Enabling AI Telemetry in Your Agent

When creating an AI client, pass the telemetry provider:

```go
import (
    "github.com/truvaagents/truva-g3/ai"
    "github.com/truvaagents/truva-g3/telemetry"
)

func NewMyAgent() (*MyAgent, error) {
    // Get telemetry provider (must be initialized first!)
    aiClient, err := ai.NewClient(
        ai.WithTelemetry(telemetry.GetTelemetryProvider()),
    )
    if err != nil {
        return nil, err
    }

    // Use the AI client in your agent
    return &MyAgent{aiClient: aiClient}, nil
}
```

`ai.NewClient` and `ai.NewRequestClient` always return the common instrumented
wrapper, even when telemetry is nil. Depend on `core.AIClient` and optional
capability interfaces rather than asserting the result to a concrete provider
client type. If an application wraps that factory-managed client with
`ai.NewInstrumentedClient` to add debug recording, the constructor collapses
the internal wrapper so one call does not create duplicate common spans.

Failover chains may still show nested logical AI spans because the chain and
each attempted entry are independently observable. That is intentional: the
outer operation represents the logical call, while child operations show which
entries were attempted.

### What You'll See in Jaeger

When you expand a trace containing AI operations, you'll see:

```
travel-research-orchestration: HTTP POST /orchestrate/natural (15.87s)
└── orchestrator.process_request (15.87s)
    ├── orchestrator.build_prompt (1.4ms)
    ├── ai.generate (2.34s)                             ← logical normalized call
    │   └── ai.generate_response (2.34s)                ← provider execution
    │       └── ai.http_attempt (2.33s)                 ← HTTP attempt/retry
    ├── HTTP POST → geocoding-tool (594ms)
    ├── HTTP POST → weather-tool-v2 (610ms)
    └── ai.generate (1.89s)
        └── ai.generate_response (1.89s)
            └── ai.http_attempt (1.88s)
```

### Troubleshooting: AI Spans Not Appearing

If you don't see `ai.generate`, provider execution, or `ai.http_attempt` spans:

1. **Check initialization order**: Telemetry MUST be initialized before creating the AI client
2. **Verify telemetry is enabled**: Check your logs for "Telemetry initialized successfully"
3. **Confirm AI client has telemetry**: Ensure you pass `ai.WithTelemetry(telemetry.GetTelemetryProvider())`
4. **Check exporter and collector health**: All built-in profiles currently
   use `sdktrace.AlwaysSample()`, so a missing span is not explained by profile
   sampling

### Framework-Driven Logger Propagation

**Important:** The TruvaG3 Framework automatically propagates the logger to the AI client when you register components. You don't need to manually call `ai.WithLogger()` - the Framework handles this during component registration in `core.NewFramework()`.

**How It Works:**

The Framework's `applyConfigToComponent()` function automatically:
1. Detects if the agent has an AI client (via the `AI` field on `BaseAgent`)
2. Checks if the AI client implements `SetLogger(Logger)`
3. Propagates the production logger to the AI client
4. The AI client wraps the logger with the `"framework/ai"` component prefix

**Root Cause of Silent AI Logs:**

If AI logs were silent (no output despite AI requests working), the cause is typically:
- AI client was created **before** telemetry was initialized
- The Framework hadn't yet propagated the production logger to the AI client
- AI client was still using the default `NoOpLogger`

**The Fix:**
Ensure telemetry is initialized BEFORE creating your agent/AI client (as shown in the initialization order above). The Framework will then automatically propagate the production logger.

**Example AI Module Log (after fix):**
```json
{
  "component": "framework/ai",
  "level": "DEBUG",
  "message": "AI HTTP request completed",
  "operation": "ai_http_success",
  "trace.span_id": "e75ad960517fa8fe",
  "trace.trace_id": "5b54aa1e7925acb809e77479b5797f5d"
}
```

### Working Examples

See these examples for production-ready AI telemetry patterns:

- `examples/agent-with-orchestration/` - Full orchestration with AI telemetry
- `examples/agent-with-telemetry/` - Agent with comprehensive telemetry

---

## 18. Agent Skills Tracing

Agent Skills tracing is automatic when the hosting agent supplies the same
telemetry dependency it already uses for orchestration. No example-specific
span code is required.

In Jaeger, a skill-enabled request can include:

| Span/event family | What it answers |
|---|---|
| `orchestrator.skills.pin_candidates` | Did request-start binding resolution and pinning succeed? |
| `skills.registry.*` | Which authoritative batch, manifest, or resource read ran, and how long did it take? |
| `orchestrator.skills.activate` | At which boundary did activation run and what bounded outcome occurred? |
| `orchestrator.skills.resolve_resources` | Did the boundary select and admit reference material? |
| `orchestrator.skills.projection` event | How many skills/resources and estimated tokens entered that prompt boundary? |
| `skills.store.*` / `skills.admin.*` | Which management/storage operation ran and whether it succeeded? |

Per-request trace attributes may include `skill.namespace`, `skill.name`,
`skill.version`, and `skill.resource`, so Jaeger can identify what was loaded.
These values are deliberately not metric labels. Instruction and resource
bodies, selector payloads, ETags, idempotency keys, credentials, and raw backend
details are never ordinary span attributes or events.

Use the Registry Viewer's execution **Skills** tab for the ordered body-free
candidate, activation, resource, load, projection, and diagnostic records; use
Jaeger for timing and distributed causality. LLM Debug remains the explicit
body-bearing surface for prompts sent to a model.

---

## Summary

Distributed tracing transforms debugging from guesswork into science. Here's what you've learned:

1. **The Problem:** Without tracing, logs from different services have no common identifier
2. **The Solution:** Trace IDs propagate through HTTP headers (W3C Trace Context)
3. **Server-Side:** `TracingMiddleware` extracts/creates traces for incoming requests
4. **Client-Side:** `TracedHTTPClient` propagates W3C Trace Context and Baggage to downstream services
5. **Log Correlation:** Extract trace IDs from context to include in your logs
6. **Conversation Correlation:** Use `conversation_id` across turns and `original_request_id` only for a resume/delegation family
7. **HITL Ownership:** Resume through `ResumeCoordinator`; the framework creates the trace link and restores validated correlation
8. **Infrastructure:** OTEL Collector + Jaeger + Grafana for collection and visualization

**Remember:** Tracing is like having GPS for your requests. You always know where they are, where they've been, and why they're stuck in traffic!

---

## Related Documentation

- [Telemetry Module README](https://github.com/truvaagents/truva-g3/blob/main/telemetry/README.md) - Metrics and configuration
- [Core Module README](https://github.com/truvaagents/truva-g3/blob/main/core/README.md) - Framework fundamentals
- [API Reference - Tracing Section](../reference/API_REFERENCE.md#distributed-tracing) - API details
- [Examples](https://github.com/truvaagents/truva-g3/tree/main/examples) - Working code samples

Happy tracing!

### Terminal evidence correlation and summary deadline outcomes

The existing `memory.event_summarization.outcome` event also includes
`summaries_shortened` and `summary_max_bytes`. These count bounded derived prose,
not lost steps or entity IDs. Raw model completions remain in debug records.
The memory-summary coverage object carries `summaries_shortened` as well.
Provider request reports record `wire-profile` / `reasoning-headroom-v1` scale
adjustments. Bounding added headroom records `wire-profile` /
`reasoning-headroom-ceiling-v1`, action `cap`; clamping an over-cap base in
Compatible mode retains `built-in-rule` / `model-output-ceiling@1`. A valid base
whose headroom is bounded is also accepted in Strict mode. Final post-policy
capacity validation remains in force.
Default-aware headroom uses `wire-profile` /
`model-default-reasoning-headroom-v1` instead of the effort-based rule. This
records a reviewed provider fact, not an inferred or transmitted effort setting.
It also changes the policy fingerprint, including token-count-free preflight.
`EffectiveMaxTokens` remains the actual post-policy wire budget. These changes
add no raw prompt or response text to ordinary telemetry.
Integral JSON-number budgets retain their original wire notation while the
effective report records their integer value. Active reasoning multiplier
changes also change `ai.request.policy_fingerprint`; this is expected cache
invalidation, not a new trace/metric event or an additional model call.

On a terminal execution result, `execution_request_id` identifies the request
that produced the record. On an individual step, it identifies the request that
produced that step. Restored steps keep their producing request IDs. A missing
ID leaves step ownership unknown.

After `ProcessRequestWithExecution`, use both returned values to find the
request ID, even when the response is nil. This helper uses `context` and
`github.com/truvaagents/truva-g3/orchestration`. Call it from the handler
before recording a failure.

```go
func evidenceContext(ctx context.Context, response *orchestration.OrchestratorResponse,
    execution *orchestration.ExecutionResult) (context.Context, error) {
    id, err := orchestration.ExecutionRequestID(response, execution)
    if err != nil || id == "" {
        return ctx, err
    }
    return orchestration.WithRequestID(ctx, id), nil
}
```

Conflicting IDs return an error. A missing ID leaves the context unchanged.
`WithRequestID` sets the value read by `orchestration.GetRequestID`. It does
not rewrite tracing baggage or assign the next orchestration's ID.

Builtin event summarization reports `summary_timeout`, `parent_cancelled`, or
`llm_unavailable` using the existing error counter, failed interaction and
`memory.event_summarization.outcome` event. Debug recording and any attributable
usage stay on the correlated parent span. Successful responses are parsed even at
the deadline; invocation-error content is not accepted as summary evidence.
