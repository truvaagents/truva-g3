# Logging Implementation Guide

Request-owned activity renewal and cleanup log returned provider errors with
request context and bounded operation/error-type fields. A successful submission
is not logged as confirmed persistence. Exact signal queries and provider error
payloads belong in opted-in execution-debug effects, not ordinary log fields.

Welcome to the TruvaG3 logging guide! This document explains how to implement consistent, production-ready logging across your tools and agents. Think of this as your complete reference for doing logging the right way.

## Table of Contents

1. [Why This Guide Exists](#1-why-this-guide-exists)
2. [The Logger Interface](#2-the-logger-interface)
3. [Log Levels Explained](#3-log-levels-explained)
4. [Environment Configuration](#4-environment-configuration)
5. [Where to Use Each Logger Method](#5-where-to-use-each-logger-method)
6. [Agent Logging: Complete Example](#6-agent-logging-complete-example)
7. [Tool Logging: Complete Example](#7-tool-logging-complete-example)
8. [Handler Logging with Trace Correlation](#8-handler-logging-with-trace-correlation)
9. [HITL (Human-in-the-Loop) Request Tracing](#9-hitl-human-in-the-loop-request-tracing)
10. [Structured Logging: Field Naming Standards](#10-structured-logging-field-naming-standards)
11. [Required Patterns for Framework-Level Logging](#11-required-patterns-for-framework-level-logging)
12. [The Mixed Logging Problem](#12-the-mixed-logging-problem)
13. [Telemetry Integration](#13-telemetry-integration)
14. [Component-Aware Logging for Framework Modules](#14-component-aware-logging-for-framework-modules)
15. [Common Mistakes and How to Avoid Them](#15-common-mistakes-and-how-to-avoid-them)
16. [Quick Reference](#16-quick-reference)
17. [Manual Trace ID Extraction](#17-manual-trace-id-extraction)
18. [Agent Skills Logging](#18-agent-skills-logging)

---

## 1. Why This Guide Exists

In a distributed system with multiple agents and tools, logs are your primary debugging tool. Without consistent logging:

- You can't correlate requests across services
- You can't filter logs effectively in production
- You waste hours debugging issues that should take minutes

This guide ensures every TruvaG3 component logs in a consistent, useful way.

---

## 2. The Logger Interface

TruvaG3 uses a custom `Logger` interface defined in [`core/interfaces.go`](https://github.com/truvaagents/truva-g3/blob/main/core/interfaces.go) (search for `type Logger interface`). This design:

- **Avoids vendor lock-in** (not tied to zap, logrus, zerolog, etc.)
- **Is minimal and composable** (easy to test and mock)
- **Supports trace correlation** (via context-aware methods)

### The Interface Definition

```go
// From core/interfaces.go
type Logger interface {
    // Basic logging methods (no trace correlation)
    Info(msg string, fields map[string]interface{})
    Error(msg string, fields map[string]interface{})
    Warn(msg string, fields map[string]interface{})
    Debug(msg string, fields map[string]interface{})

    // Context-aware methods (with trace correlation)
    InfoWithContext(ctx context.Context, msg string, fields map[string]interface{})
    ErrorWithContext(ctx context.Context, msg string, fields map[string]interface{})
    WarnWithContext(ctx context.Context, msg string, fields map[string]interface{})
    DebugWithContext(ctx context.Context, msg string, fields map[string]interface{})
}
```

### Why Two Sets of Methods?

| Method Type | When to Use | Example Location |
|-------------|-------------|------------------|
| Basic (no context) | Startup, shutdown, background tasks | `main()`, init functions |
| WithContext | HTTP handlers, any request processing | Handler functions |

**The golden rule**: If you have access to `context.Context` from an HTTP request, use the `WithContext` methods. They enable trace-log correlation, which is essential for debugging in production.

### Default Logger Behavior

When you create a component with `core.NewBaseAgent()` or `core.NewTool()`, the Logger is initially set to `NoOpLogger` (a silent logger defined in [`core/interfaces.go`](https://github.com/truvaagents/truva-g3/blob/main/core/interfaces.go) — search for `type NoOpLogger`). The framework replaces this with a `ProductionLogger` when you call `core.NewFramework()`.

Create the framework host before passing its logger to long-lived helpers.
Otherwise, those helpers keep the original silent logger. A worker without a
framework HTTP host must configure its logger explicitly. If it uses
`core.NewProductionLogger`, enable the production logger's metrics/context
bridge with `EnableMetrics()` after telemetry initialization, before creating
component-scoped child loggers. This also enables trace IDs in context-aware
logs. Pass the configured logger to the worker, coordinator, and AI client.

---

## 3. Log Levels Explained

Template-source inclusion distinguishes declared prior-phase data from missing
declarations: `operation=template_dependency_auto_include` with
`reason=declared_prior_phase` is Debug; `reason=undeclared_reference` retains
Warn. Both remain in execution metadata and traces. The legacy
`orchestration.template.auto_dependency` counter counts inclusions, not errors;
the additive `orchestration.template.dependency_inclusion` counter uses bounded
`reason` and `module` labels, with no step identifiers.

TruvaG3 uses four standard log levels, from most to least verbose:

| Level | When to Use | Example |
|-------|-------------|---------|
| **DEBUG** | Detailed flow information for troubleshooting | "Executing step 3 of workflow" |
| **INFO** | Significant events, lifecycle changes | "Request completed successfully" |
| **WARN** | Unexpected but recoverable situations | "Retrying request (attempt 2/3)" |
| **ERROR** | Failures that need attention | "Failed to connect to database" |

### Level Hierarchy

```
DEBUG (0) → INFO (1) → WARN (2) → ERROR (3)
```

> **Source**: [`core/config.go`](https://github.com/truvaagents/truva-g3/blob/main/core/config.go) (`LogLevel` constants)

When you set `TRUVAG3_LOG_LEVEL=INFO`, you see INFO, WARN, and ERROR logs. DEBUG logs are hidden.

### Production Recommendations

| Environment | Recommended Level |
|-------------|-------------------|
| Development | DEBUG |
| Staging | INFO |
| Production | INFO (or WARN for high-volume services) |

---

## 4. Environment Configuration

TruvaG3 logging is configured through environment variables:

### Core Environment Variables

| Variable | Values | Default | Description |
|----------|--------|---------|-------------|
| `TRUVAG3_LOG_LEVEL` | debug, info, warn, error | info | Minimum level to log |
| `TRUVAG3_LOG_FORMAT` | json, text | json | Output format |
| `TRUVAG3_DEBUG` | true, false | false | Enable debug mode |

> **Source**: [`core/config.go`](https://github.com/truvaagents/truva-g3/blob/main/core/config.go) (`LoggingConfig struct`)

### Format Behavior

The framework's `ProductionLogger` uses the format from configuration (defaults to JSON).

The telemetry module's `TelemetryLogger` has additional auto-detection logic:

```go
// From telemetry/logger.go
if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
    format = "json" // Use JSON in K8s for log aggregation
}
```

**Recommendation**: For consistency, explicitly set `TRUVAG3_LOG_FORMAT`:
- **Production/Kubernetes**: `json` (for log aggregation tools like Loki, ELK)
- **Local development**: `text` (human-readable)

### Output Format Examples

**Text format (local development):**
```
2024-01-15T10:30:45Z [INFO] [weather-service] Processing weather request lat=35.67 lon=139.65
```

**JSON format (production/K8s):**
```json
{
  "timestamp": "2024-01-15T10:30:45Z",
  "level": "INFO",
  "service": "weather-service",
  "component": "framework",
  "message": "Processing weather request",
  "lat": 35.67,
  "lon": 139.65
}
```

---

## 5. Where to Use Each Logger Method

This is the most important section. Understanding when to use each method prevents the inconsistencies that make debugging difficult.

### Decision Tree

```
Are you in a function that received context.Context from an HTTP request?
├── YES → Use WithContext methods
│         t.Logger.InfoWithContext(ctx, "message", fields)
│
└── NO → Use basic methods
         t.Logger.Info("message", fields)
```

### Specific Locations

| Location | Method to Use | Why |
|----------|---------------|-----|
| `main()` startup | `Info()` / `Error()` | No request context exists yet |
| `initTelemetry()` | `Info()` / `Error()` | Background initialization |
| HTTP handler | `InfoWithContext()` | Request context available for tracing |
| Background goroutine | `Info()` / `Error()` | No request context |
| Graceful shutdown | `Info()` | No request context |

---

## 6. Agent Logging: Complete Example

Here's a complete, correctly-implemented agent with proper logging at every level.

### main.go (Startup Logging)

```go
package main

import (
    "context"
    "errors"
    "fmt"
    "log"  // main reports failure after run's deferred cleanup
    "os"
    "os/signal"
    "strconv"
    "syscall"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

func main() {
    if err := run(); err != nil {
        log.Fatalf("Agent failed: %v", err)
    }
}

func run() error {
    // 1. Validate configuration first (fail fast)
    if err := validateConfig(); err != nil {
        return fmt.Errorf("configuration: %w", err)
    }

    // 2. Initialize telemetry BEFORE creating agent
    initTelemetry("my-research-agent")
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        if err := telemetry.Shutdown(ctx); err != nil {
            // Use standard log because we're shutting down
            log.Printf("Warning: Telemetry shutdown error: %v", err)
        }
    }()

    // 3. Create agent
    agent, err := NewResearchAgent()
    if err != nil {
        return fmt.Errorf("create agent: %w", err)
    }

    // 4. Get port configuration
    port := 8080
    if portStr := os.Getenv("PORT"); portStr != "" {
        if p, err := strconv.Atoi(portStr); err == nil {
            port = p
        }
    }

    // 5. Create framework
    framework, err := core.NewFramework(agent,
        core.WithName("my-research-agent"),
        core.WithPort(port),
        core.WithNamespace(os.Getenv("NAMESPACE")),
        core.WithRedisURL(os.Getenv("REDIS_URL")),
        core.WithDiscovery(true, "redis"),
        core.WithCORS([]string{"*"}, true),
        core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
        core.WithMiddleware(telemetry.TracingMiddleware("my-research-agent")),
    )
    if err != nil {
        return fmt.Errorf("create framework: %w", err)
    }

    // 6. Log startup information using the agent's Logger
    // At this point, framework has configured the agent's Logger
    agent.Logger.Info("Agent starting", map[string]interface{}{
        "id":           agent.GetID(),
        "name":         agent.GetName(),
        "port":         port,
        "capabilities": len(agent.Capabilities),
    })

    // 7. Set up graceful shutdown
    ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer cancel()

    // 8. Run the framework
    if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
        return fmt.Errorf("run framework: %w", err)
    }

    agent.Logger.Info("Shutdown completed", nil)
    return nil
}
```

### research_agent.go (Agent Definition)

```go
package main

import (
    "github.com/truvaagents/truva-g3/ai"
    "github.com/truvaagents/truva-g3/core"
)

type ResearchAgent struct {
    *core.BaseAgent
}

func NewResearchAgent() (*ResearchAgent, error) {
    agent := core.NewBaseAgent("my-research-agent")

    // Auto-configure AI client
    aiClient, err := ai.NewClient()
    if err != nil {
        // Log warning but continue - AI is optional
        agent.Logger.Warn("AI client creation failed, some features limited", map[string]interface{}{
            "error": err.Error(),
        })
    } else {
        agent.AI = aiClient
        agent.Logger.Info("AI client configured", map[string]interface{}{
            "provider": "auto-detected",
        })
    }

    researchAgent := &ResearchAgent{
        BaseAgent: agent,
    }

    // Register capabilities
    researchAgent.registerCapabilities()

    agent.Logger.Info("Research agent created", map[string]interface{}{
        "capabilities": len(agent.Capabilities),
    })

    return researchAgent, nil
}

func (r *ResearchAgent) registerCapabilities() {
    r.RegisterCapability(core.Capability{
        Name:        "research_topic",
        Description: "Research a topic using available tools",
        Endpoint:    "/api/capabilities/research_topic",
        InputTypes:  []string{"json"},
        OutputTypes: []string{"json"},
        Handler:     r.handleResearchTopic,
    })

    r.Logger.Debug("Registered capability", map[string]interface{}{
        "name":     "research_topic",
        "endpoint": "/api/capabilities/research_topic",
    })
}
```

### handlers.go (Request Handlers - WITH Context)

```go
package main

import (
    "context"
    "encoding/json"
    "net/http"
    "time"
)

type ResearchRequest struct {
    Topic string `json:"topic"`
}

type ResearchResponse struct {
    Topic     string      `json:"topic"`
    Results   interface{} `json:"results"`
    Duration  string      `json:"duration"`
    RequestID string      `json:"request_id,omitempty"`
}

// handleResearchTopic processes research requests
// IMPORTANT: Always use WithContext methods in handlers!
func (r *ResearchAgent) handleResearchTopic(w http.ResponseWriter, req *http.Request) {
    startTime := time.Now()
    ctx := req.Context()  // Get context from request

    // Log request start WITH CONTEXT (enables trace correlation)
    r.Logger.InfoWithContext(ctx, "Processing research request", map[string]interface{}{
        "method": req.Method,
        "path":   req.URL.Path,
    })

    // Parse request
    var request ResearchRequest
    if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
        r.Logger.ErrorWithContext(ctx, "Failed to decode request", map[string]interface{}{
            "error": err.Error(),
        })
        http.Error(w, "Invalid request format", http.StatusBadRequest)
        return
    }

    // Validate request
    if request.Topic == "" {
        r.Logger.WarnWithContext(ctx, "Empty topic in request", nil)
        http.Error(w, "Topic is required", http.StatusBadRequest)
        return
    }

    r.Logger.DebugWithContext(ctx, "Request validated", map[string]interface{}{
        "topic": request.Topic,
    })

    // Perform research (your business logic here)
    results, err := r.performResearch(ctx, request.Topic)
    if err != nil {
        r.Logger.ErrorWithContext(ctx, "Research failed", map[string]interface{}{
            "topic": request.Topic,
            "error": err.Error(),
        })
        http.Error(w, "Research failed", http.StatusInternalServerError)
        return
    }

    // Build response
    response := ResearchResponse{
        Topic:    request.Topic,
        Results:  results,
        Duration: time.Since(startTime).String(),
    }

    // Log successful completion WITH CONTEXT
    r.Logger.InfoWithContext(ctx, "Research completed", map[string]interface{}{
        "topic":       request.Topic,
        "duration_ms": time.Since(startTime).Milliseconds(),
        "status":      "success",
    })

    // Send response
    w.Header().Set("Content-Type", "application/json")
    json.NewEncoder(w).Encode(response)
}

func (r *ResearchAgent) performResearch(ctx context.Context, topic string) (interface{}, error) {
    // Log internal operations with context for tracing
    r.Logger.DebugWithContext(ctx, "Starting tool discovery", map[string]interface{}{
        "topic": topic,
    })

    // ... your research logic here ...

    return nil, nil
}
```

---

## 7. Tool Logging: Complete Example

Tools follow the same patterns as agents. Here's a weather tool example:

### main.go

```go
package main

import (
    "context"
    "errors"
    "fmt"
    "log"
    "os"
    "os/signal"
    "strconv"
    "syscall"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

func main() {
    if err := run(); err != nil {
        log.Fatalf("Tool failed: %v", err)
    }
}

func run() error {
    if err := validateConfig(); err != nil {
        return fmt.Errorf("configuration: %w", err)
    }

    initTelemetry("weather-tool")
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        if err := telemetry.Shutdown(ctx); err != nil {
            log.Printf("Warning: Telemetry shutdown error: %v", err)
        }
    }()

    tool := NewWeatherTool()

    port := 8080
    if portStr := os.Getenv("PORT"); portStr != "" {
        if p, err := strconv.Atoi(portStr); err == nil {
            port = p
        }
    }

    framework, err := core.NewFramework(tool,
        core.WithName("weather-tool"),
        core.WithPort(port),
        core.WithNamespace(os.Getenv("NAMESPACE")),
        core.WithRedisURL(os.Getenv("REDIS_URL")),
        core.WithDiscovery(true, "redis"),
        core.WithCORS([]string{"*"}, true),
        core.WithMiddleware(telemetry.TracingMiddleware("weather-tool")),
    )
    if err != nil {
        return fmt.Errorf("create framework: %w", err)
    }

    // Use tool's Logger after framework is created
    tool.Logger.Info("Weather tool starting", map[string]interface{}{
        "port":         port,
        "capabilities": len(tool.Capabilities),
    })

    ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer cancel()

    if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
        return fmt.Errorf("run framework: %w", err)
    }
    return nil
}
```

### weather_tool.go

```go
package main

import (
    "github.com/truvaagents/truva-g3/core"
)

type WeatherTool struct {
    *core.BaseTool
}

func NewWeatherTool() *WeatherTool {
    tool := core.NewTool("weather-tool")

    weatherTool := &WeatherTool{
        BaseTool: tool,
    }

    weatherTool.registerCapabilities()

    return weatherTool
}

func (w *WeatherTool) registerCapabilities() {
    w.RegisterCapability(core.Capability{
        Name:        "get_weather",
        Description: "Get current weather for coordinates",
        Endpoint:    "/api/capabilities/get_weather",
        InputTypes:  []string{"json"},
        OutputTypes: []string{"json"},
        Handler:     w.handleGetWeather,
        InputSummary: &core.SchemaSummary{
            RequiredFields: []core.FieldHint{
                {Name: "lat", Type: "number", Example: "35.6762", Description: "Latitude"},
                {Name: "lon", Type: "number", Example: "139.6503", Description: "Longitude"},
            },
        },
    })
}
```

### handlers.go

```go
package main

import (
    "encoding/json"
    "net/http"
    "time"
)

type WeatherRequest struct {
    Lat float64 `json:"lat"`
    Lon float64 `json:"lon"`
}

type WeatherResponse struct {
    Temperature float64 `json:"temperature"`
    Condition   string  `json:"condition"`
    Location    string  `json:"location"`
}

// handleGetWeather processes weather requests
func (w *WeatherTool) handleGetWeather(rw http.ResponseWriter, req *http.Request) {
    startTime := time.Now()
    ctx := req.Context()

    // Always use WithContext in handlers
    w.Logger.InfoWithContext(ctx, "Processing weather request", map[string]interface{}{
        "method": req.Method,
        "path":   req.URL.Path,
    })

    var request WeatherRequest
    if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
        w.Logger.ErrorWithContext(ctx, "Failed to decode request", map[string]interface{}{
            "error": err.Error(),
        })
        http.Error(rw, "Invalid request", http.StatusBadRequest)
        return
    }

    w.Logger.DebugWithContext(ctx, "Fetching weather data", map[string]interface{}{
        "lat": request.Lat,
        "lon": request.Lon,
    })

    // Fetch weather data (your implementation)
    response := WeatherResponse{
        Temperature: 22.5,
        Condition:   "Sunny",
        Location:    "Tokyo, Japan",
    }

    w.Logger.InfoWithContext(ctx, "Weather request completed", map[string]interface{}{
        "lat":         request.Lat,
        "lon":         request.Lon,
        "duration_ms": time.Since(startTime).Milliseconds(),
    })

    rw.Header().Set("Content-Type", "application/json")
    json.NewEncoder(rw).Encode(response)
}
```

---

## 8. Handler Logging with Trace Correlation

The `WithContext` methods enable trace-log correlation. Here's how it works:

### How Trace Correlation Works

1. **TracingMiddleware** extracts/creates trace context from incoming requests
2. **Context** carries the trace ID and span ID through your code
3. **WithContext methods** enrich telemetry-enabled logs from that context

> **Source**: Trace context extraction is handled by [`telemetry/trace_context.go`](https://github.com/truvaagents/truva-g3/blob/main/telemetry/trace_context.go) and [`telemetry/framework_integration.go`](https://github.com/truvaagents/truva-g3/blob/main/telemetry/framework_integration.go)

### What Your Logs Look Like

**Without trace correlation (bad):**
```
10:00:00 [INFO] [weather-service] Processing weather request
10:00:00 [INFO] [weather-service] Processing weather request  <- Which is which?
10:00:01 [ERROR] [weather-service] Request failed             <- Which request?
```

**With trace correlation (good):**
```
10:00:00 [INFO] [weather-service] [req=abc123] Processing weather request
10:00:00 [INFO] [weather-service] [req=def456] Processing weather request
10:00:01 [ERROR] [weather-service] [req=abc123] Request failed  <- Clear!
```

### JSON Output with Trace Context

When using JSON format (production), trace context appears as **top-level fields** per the [OpenTelemetry specification](https://github.com/open-telemetry/opentelemetry-specification/blob/main/specification/compatibility/logging_trace_context.md):

```json
{
  "timestamp": "2024-01-15T10:00:00Z",
  "level": "INFO",
  "service": "weather-tool",
  "component": "tool/weather",
  "message": "Processing weather request",
  "trace_id": "abc123def456789012345678901234",
  "span_id": "1234567890abcdef",
  "lat": 35.67,
  "lon": 139.65
}
```

> **Design Principle**: TruvaG3 uses standard OpenTelemetry field names (`trace_id`, `span_id`) at the root level for vendor-agnostic compatibility with any OTel-compliant observability backend (SigNoz, Grafana Loki, Datadog, Elastic, etc.).

For a telemetry-enabled `ProductionLogger`, context-aware JSON output includes
the W3C baggage map plus `trace_id` and `span_id`. That is how a validated
`conversation_id` becomes a top-level structured field without every call
site adding it manually. Explicit log fields are applied afterward and may
override an automatically enriched key, so framework code should not reuse
reserved correlation names for unrelated values.

Text output intentionally retains its existing request-oriented prefix and
adds only `[req=<request_id>]`; it does not render the complete baggage map.
Detached or non-context logging cannot depend on automatic enrichment and must
carry any captured correlation fields explicitly.

---

## 9. HITL (Human-in-the-Loop) Request Tracing

HITL workflows present a unique logging challenge: one interrupted execution
and its later resume span multiple HTTP requests with different `request_id`
values. That request family is narrower than a multi-turn conversation.

### Correlation Taxonomy

| Identifier | Scope | Logging use |
|------------|-------|-------------|
| `request_id` | One orchestration execution/request | Required on request-scoped framework logs |
| `original_request_id` | One interrupt/resume or delegation request family | Follow causally related execution siblings |
| `conversation_id` | Multiple top-level turns in one application conversation | Troubleshoot the complete multi-turn interaction |
| `trace_id` | One distributed trace | Join logs to the span waterfall |

`checkpoint_id` narrows an HITL investigation to one checkpoint. An
application `session_id` remains generic: a reference chat agent may map its
session UUID to `conversation_id`, but the framework does not assign that
meaning to every session. Registry Viewer reads the validated conversation
value from the versioned DB 0 execution-debug and LLM-debug subspaces; it does not infer the value from
session metadata.

### The Challenge: Multiple Requests, One Request Family

```
┌─────────────────────────────────────────────────────────────────────────┐
│ HITL REQUEST FAMILY                                                      │
├─────────────────────────────────────────────────────────────────────────┤
│                                                                          │
│  Request 1 (Parent)         Request 2 (Child/Resume)                    │
│  ─────────────────          ──────────────────────                      │
│  request_id: "req-abc123"   request_id: "req-def456"  ← DIFFERENT!     │
│  trace_id: "trace-111"      trace_id: "trace-222"     ← DIFFERENT!     │
│                                                                          │
│  [User sends query]         [After human approval]                       │
│       ↓                           ↓                                      │
│  [Plan generated]           [Resume from checkpoint]                     │
│       ↓                           ↓                                      │
│  [HITL interrupt]           [Plan executes]                              │
│       ↓                           ↓                                      │
│  [Checkpoint created]       [Result returned]                            │
│       ↓                                                                  │
│  [ErrInterrupted returned]                                               │
│                                                                          │
│  HOW DO WE CORRELATE THESE TWO REQUESTS?                                │
│  Answer: original_request_id = "req-abc123" (same for both!)            │
│  Broader thread: conversation_id = "chat-456"                           │
│                                                                          │
└─────────────────────────────────────────────────────────────────────────┘
```

### The Two Correlation Axes

| Field | Initial request | Resume request | Purpose |
|-------|-----------------|----------------|---------|
| `request_id` | `req-abc123` | `req-def456` | Unique per execution |
| `original_request_id` | `req-abc123` | `req-abc123` | Same within this request family |
| `conversation_id` | `chat-456` | `chat-456` | Same across this and other turns in the conversation |
| `trace_id` | `trace-111` | `trace-222` | Unique per distributed trace |
| `checkpoint_id` | `cp-xyz789` | `cp-xyz789` | Identifies the checkpoint |

Use `original_request_id` to troubleshoot the interrupt and resume together.
Use `conversation_id` when the investigation spans other top-level turns.

### Framework-Owned Resume Correlation

The HITL controller stores the original request, trace, and span IDs in
`ExecutionCheckpoint`, together with a framework-owned shallow metadata copy.
`ResumeCoordinator` owns attempts; its lower-level `orchestration.BuildResumeContext` helper restores
`original_request_id`, validates and restores `conversation_id`, marks that
baggage member metric-ineligible, creates the linked `hitl.resume` span, and
restores plan/resume state.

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

### Resume operation and metric contract

The coordinator uses context-aware logging, including bounded detached cleanup
while the resume span is still open. It uses `framework/orchestration` when
the injected logger supports component scoping; custom and NoOp loggers remain
supported. It does not copy application errors or checkpoint bodies into new
diagnostic log fields.

The fixed event, log-operation, metric-name, label, and emission-count tables
are in [Resume lifecycle observations](DISTRIBUTED_TRACING_GUIDE.md#resume-lifecycle-observations).
`RecordCheckpointStatus` now counts only a human-command transition whose
expected-status CAS succeeded, not an attempted or rejected transition.
Resume claim/renew/release/finalize and expiry keep their separate counters.

### Logging Fields for HITL

When logging in HITL-related code, include these fields:

| Field | Required | Description |
|-------|----------|-------------|
| `request_id` | **YES** for request-scoped logs | Current execution's unique ID |
| `original_request_id` | For HITL/delegation | Links one causal request family |
| `conversation_id` | When validated conversation context exists | Links multiple top-level turns |
| `checkpoint_id` | For HITL | Identifies the interrupt/resume checkpoint |
| `interrupted` | For HITL | Boolean indicating if this request was interrupted |

For a plan-level approval, look for the following fields in
[`DefaultInterruptController.CheckPlanApproval`](https://github.com/truvaagents/truva-g3/blob/v0.7.1/orchestration/hitl_controller.go).
This excerpt runs after the checkpoint has been saved.

```go
if c.logger != nil {
    c.logger.InfoWithContext(ctx, "Plan approval interrupt triggered", map[string]interface{}{
        "operation":     "hitl_plan_approval_complete",
        "checkpoint_id": checkpoint.CheckpointID,
        "request_id":    requestID,
        "reason":        decision.Reason,
        "priority":      decision.Priority,
    })
}
```

The checkpoint ID connects the interrupt to the command and coordinator logs.
`ExecutionCheckpoint.OriginalRequestID` preserves the request family. The
checkpoint carries the validated conversation ID separately in its metadata.

### Filtering Logs by `original_request_id`

Use this field to see one HITL request family:

#### JSON Format (with jq)

```bash
# Find all logs for one interrupt/resume family
kubectl logs -n truvag3-examples -l app=agent-with-human-approval | \
  jq 'select(.original_request_id == "req-abc123" or .request_id == "req-abc123")'

# Show the request-family timeline
kubectl logs -n truvag3-examples -l app=agent-with-human-approval | \
  jq 'select(.original_request_id == "req-abc123")' | \
  jq -s 'sort_by(.timestamp) | .[] | {timestamp, operation, request_id, message}'

# Show every logged turn in the broader conversation
kubectl logs -n truvag3-examples -l app=agent-with-human-approval | \
  jq 'select(.conversation_id == "chat-456")'
```

#### Grafana Loki (LogQL)

```logql
# One HITL request family
{service_name="agent-with-human-approval"}
  | original_request_id="req-abc123"

# All top-level turns and related executions in the conversation
{service_name="agent-with-human-approval"}
  | conversation_id="chat-456"

# Plan approval interrupts
{k8s_namespace_name="truvag3-examples"}
  | operation="hitl_plan_approval_complete"

# Successful resume for a checkpoint
{k8s_namespace_name="truvag3-examples"}
  | checkpoint_id="cp-xyz789"
  | operation="hitl_resume_complete"
```

### Example: Complete HITL Request-Family Logs

Follow one plan from interruption through approval to completion. These
illustrative JSON excerpts show selected fields. The saved-plan entry requires
DEBUG logging. The coordinator includes the original request and conversation
IDs when available in tracing context.

```json
[
  {
    "level": "INFO",
    "message": "Plan approval interrupt triggered",
    "operation": "hitl_plan_approval_complete",
    "request_id": "req-abc123",
    "checkpoint_id": "cp-xyz789"
  },
  {
    "level": "INFO",
    "message": "Command processed",
    "operation": "hitl_command_processed",
    "checkpoint_id": "cp-xyz789",
    "command_type": "approve",
    "should_resume": true
  },
  {
    "level": "DEBUG",
    "message": "Skipping planner validation and conflict check for saved plan",
    "operation": "hitl_resume_skip_validation",
    "request_id": "req-def456",
    "plan_id": "plan-001",
    "plan_source": "hitl_resume",
    "phase_number": 1,
    "plan_step_count": 3,
    "executed_step_ids": 0
  },
  {
    "level": "INFO",
    "message": "HITL resume lifecycle",
    "operation": "hitl_resume_complete",
    "checkpoint_id": "cp-xyz789",
    "request_id": "req-def456",
    "original_request_id": "req-abc123",
    "conversation_id": "chat-456",
    "outcome": "completed",
    "status": "success"
  }
]
```

The resumed request has a new ID, `req-def456`. Its `original_request_id`
points back to `req-abc123`. Filtering on the conversation alone can also
return unrelated turns.

### Example: A replacement worker reuses a result

For [application-managed recovery](../orchestration/AGENT_SKILLS_GUIDE.md#application-managed-recovery-without-a-human-approval),
look for `application_resume_skip_validation` followed by a DEBUG entry like
this one from the executor.

```json
{
  "level": "DEBUG",
  "message": "Restored known step outcome",
  "operation": "application_resume_prepopulate",
  "request_id": "orch-102",
  "plan_id": "plan-001",
  "step_id": "step-1"
}
```

Here `orch-102` loaded a saved outcome for `step-1`. To find which request
originally ran that step, check its [execution metadata](../operations/DEV_TOOLS_GUIDE.md#which-steps-count-toward-elapsed-time).

### DAG Visualization: Conversation vs Request Family

Registry Viewer uses the two keys at different levels:

- `conversation_id` groups top-level turns into a conversation unit and powers
  the chronological timeline.
- `original_request_id` nests resume/delegation executions beneath the
  appropriate top-level turn.

```
Conversation chat-456
├─ Turn 1: req-abc123 (interrupted)
│  └─ Related resume: req-def456 (original_request_id=req-abc123)
└─ Turn 2: req-ghi789
```

### Detached Execution-Storage Logging

`storeExecutionAsync` captures correlation before launching the goroutine,
retains context values with `context.WithoutCancel`, applies a bounded timeout,
and uses a non-context logger with explicit captured fields:

```go
bag := telemetry.GetBaggage(ctx)
traceID := telemetry.GetTraceContext(ctx).TraceID
conversationID := core.GetConversationID(ctx)
if core.ValidateConversationID(conversationID) !=
    core.ConversationIDValidationNone {
    conversationID = ""
}
originalRequestID := requestID
if bag != nil && bag["original_request_id"] != "" {
    originalRequestID = bag["original_request_id"]
}

go func() {
    storeCtx, cancel := context.WithTimeout(
        context.WithoutCancel(ctx),
        5*time.Second,
    )
    defer cancel()

    stored := &StoredExecution{
        RequestID:         requestID,
        OriginalRequestID: originalRequestID,
        TraceID:           traceID,
        // ... immutable values captured before the goroutine
    }

    if storeErr := store.Store(storeCtx, stored); storeErr != nil {
        if o.logger != nil {
            fields := map[string]interface{}{
                "operation":   "execution_store",
                "request_id":  requestID,
                "interrupted": checkpoint != nil,
                "error_type":  "store_write",
                "error":       safeExecutionStoreError(storeErr),
            }
            if traceID != "" {
                fields["trace_id"] = traceID
            }
            if conversationID != "" {
                fields["conversation_id"] = conversationID
            }
            o.logger.Warn(
                "Failed to store execution for DAG visualization",
                fields,
            )
        }
    }
}()
```

`safeExecutionStoreError` emits a bounded message and never exposes a Redis
URL, credentials, payload, or raw backend error. The non-context logger avoids
depending on a canceled request while the explicitly captured correlation
fields retain troubleshooting value.

Failures while cloning or serializing the immutable execution snapshot use
`error_type=marshal`; only failures returned by `ExecutionStore.Store` use
`error_type=store_write`. This prevents a framework serialization defect from
being misdiagnosed as a storage-backend outage.

Execution-store index and TTL failures use the same sanitized-error rule with
bounded `error_type=index_write` and `error_type=ttl_update`. Observation error
text must not include Redis connection material, payloads, or raw conversation
identifiers.

### HITL Logging Checklist

When implementing HITL-related logging:

- [ ] Include `request_id` in all logs (current request's unique ID)
- [ ] Include `original_request_id` for the interrupt/resume request family
- [ ] Preserve validated `conversation_id` independently across turns
- [ ] Include `checkpoint_id` when creating or resuming from checkpoints
- [ ] Include `interrupted: true` when storing interrupted executions
- [ ] Call `ResumeCoordinator`; its executor uses the supplied context, without duplicating link construction
- [ ] Use non-context logging methods in background goroutines
- [ ] Log both the interrupt (parent) and resume (child) with matching `original_request_id`

### Reference Implementation: agent-with-human-approval

The [`examples/agent-with-human-approval`](https://github.com/truvaagents/truva-g3/tree/main/examples/agent-with-human-approval) directory contains the reference implementation for HITL logging patterns. Key files to study:

| File | Purpose |
|------|---------|
| [`handlers.go`](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-with-human-approval/handlers.go) | Thin routes delegating to coordinator-backed sync/SSE adapters |
| [`handlers_auto_resume.go`](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-with-human-approval/handlers_auto_resume.go) | Expiry-triggered resume through the same coordinator |
| [`hitl_setup.go`](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-with-human-approval/hitl_setup.go) | HITL controller and checkpoint store setup with expiry callbacks |

**Key patterns demonstrated:**

1. **Framework-owned attempt lifecycle** with `ResumeCoordinator`
2. **Typed checkpoint lineage** with an optional trusted header override
3. **Framework-owned linked span and validated conversation restoration**
4. **Direct logging of bounded correlation fields**

To run the example and observe the logging:

```bash
cd examples/agent-with-human-approval
./setup.sh deploy

# Port forward and test
kubectl port-forward -n truvag3-examples svc/agent-with-human-approval 8352:8352

# Send a request that triggers HITL
curl -X POST http://localhost:8352/api/sse/chat \
  -H "Content-Type: application/json" \
  -d '{"message": "transfer $15000 to savings", "session_id": "test-session"}'

# View logs with HITL correlation
kubectl logs -n truvag3-examples -l app=agent-with-human-approval --since=5m | \
  jq 'select(.operation | startswith("hitl"))'
```

---

## 10. Structured Logging: Field Naming Standards

Consistent field names make log searching and filtering much easier.

### Service Identity Contract (Loki `service_name`)

When your app emits a log line, two fields carry identity:

- **`service`** — the string your application writes in the JSON body. Set at framework
  construction time from `cfg.Name`, which is configured via `core.WithName("…")` in
  your `main.go` (or the `TRUVAG3_AGENT_NAME` env var if you prefer env-based config).
  See [core/config.go](https://github.com/truvaagents/truva-g3/blob/main/core/config.go). Shown in every log line for
  human readability.
- **`service_name`** — an indexed Loki stream label derived from the pod's
  `metadata.labels.app` value by the cluster-wide OTel log collector (via the
  `k8sattributes` processor). This is what you filter on in LogQL:
  `{service_name="your-tool"}`.

**The `service_name` label does not come from your log body.** It comes from the pod
manifest. If the pod `app:` label does not match the string you emit in the `service`
field, a LogQL filter on `service_name` and a grep on the log body's `service` field
will return different sets of records for the same pod.

The convention: **pod `app:` label == `core.WithName(...)` (log body `service` field)
== `OTEL_SERVICE_NAME` (SDK traces/metrics `service.name`)**, all set to the tool/agent
name. Core resolves `cfg.Telemetry.ServiceName` to `cfg.Name` when unset;
application bootstrap must pass that resolved name into telemetry initialization.
Direct `telemetry.Initialize(Config)` / `NewOTelProvider` construction does not
read `OTEL_SERVICE_NAME` automatically.

Check the current manifest, environment template and initialization code together.
If bootstrap passes an environment name that differs from the pod label, logs
land under the pod-label identity while traces and metrics land under the supplied
SDK identity. New examples should follow the aligned convention from the start. See
[TOOL_DEVELOPMENT_GUIDE.md §8 — Observability Identity](../building/TOOL_DEVELOPMENT_GUIDE.md#8-step-6-add-deployment-files)
for the deployment-side rule.

**Resource attributes Loki indexes as stream labels** (filterable with `{key="value"}`):

| Label | Source | Example |
|-------|--------|---------|
| `service_name` | pod label `app` | `hotel-tool` |
| `k8s_pod_name` | pod metadata | `hotel-tool-7f6fc48496-vhfhh` |
| `k8s_namespace_name` | pod metadata | `truvag3-examples` |
| `k8s_deployment_name` | owner-reference walk (pod → replicaset → deployment) | `hotel-tool` |
| `deployment_environment` | collector `resource` processor | `development` |

**Additional resource attributes attached to each record** (available as structured
metadata — filterable with `| key="value"` pipe syntax, not `{key="value"}`):

| Attribute | Source | Example |
|-----------|--------|---------|
| `k8s_node_name` | pod metadata | `truvag3-demo-kind-control-plane` |

Application fields such as `trace_id`, `span_id`, `request_id`,
`original_request_id`, `conversation_id`, `checkpoint_id`, `operation`, and
`level` are not indexed Loki stream labels in the reference deployment. The
logs collector parses the application JSON into record attributes; Loki exposes
them as structured metadata. Filter after selecting a bounded stream:

```logql
{service_name="travel-chat-agent"}
  | conversation_id="chat-456"
```

For one span within a trace, use both identifiers:

```logql
{k8s_namespace_name="truvag3-examples"}
  | trace_id="<trace-id>"
  | span_id="<span-id>"
```

Do not put `trace_id` or `span_id` inside the stream selector: that can return
no records even when the logs are present. `| json` is needed only for a
different ingestion pipeline that retains JSON solely in the log body, not for
these already-parsed reference-deployment fields.

This description is specific to
`examples/k8-deployment/otel-collector-logs.yaml` and the supplied Loki
configuration. External deployments may choose a different label policy, but
high-cardinality correlation values should not be promoted to stream labels.

### Standard Field Names

Use these field names across all your services:

| Field Name | Type | Description | Example |
|------------|------|-------------|---------|
| `operation` | string | The operation being performed | "research_topic", "get_weather" |
| `request_id` | string | One orchestration execution/request | "orch-1785207229452819002" |
| `original_request_id` | string | HITL/delegation request-family root | "orch-1785207229452819002" |
| `parent_request_id` / `parent_step_id` | string | Optional immediate delegation caller and its local step on the child request-start log; distinct from root and checkpoint lineage | "orch-parent" / "step-18" |
| `conversation_id` | string | Optional validated multi-turn conversation identity; high-cardinality and metric-ineligible in framework flows | "chat-456" |
| `trace_id` | string | Active W3C trace identity | "5b54aa1e7925acb809e77479b5797f5d" |
| `span_id` | string | Active W3C span identity | "e75ad960517fa8fe" |
| `checkpoint_id` | string | HITL checkpoint identity | "cp-abc123" |
| `status` | string | Bounded result status defined by the operation; terminal request records may also use `partial` or `interrupted`, while diagnostics may use `fallback`, `accepted`, or `rejected` | "success", "error", "retry", "partial", "interrupted", "fallback" |
| `error` | string | Error text selected by the log owner; avoid copying arbitrary external bodies and apply an explicit application sanitizer when policy requires it | "connection refused" |
| `error_type` | string | Bounded error classification for filtering and alerting. AI observations use `ai/providers.NormalizeObservationErrorType` as authoritative: `invalid_request`, `route`, `policy`, `credential`, `transport`, `provider_client`, `provider_rate_limit`, `provider_server`, `decode`, `callback`, `partial_stream`, `cancelled`, `deadline`, or `unknown` | "timeout", "validation", "provider_rate_limit", "store_write" |
| `response_model` | string | Optional provider-reported public model identity admitted by an explicit provider-scoped validation contract. OpenRouter currently emits it with a 256-byte limit. Route-owned identities and metric or stream labels exclude this field. | "anthropic/claude-opus-5-5" |
| `provider_request_id` | string | Optional provider-reported request identity admitted by an explicit provider-scoped validation contract; currently OpenRouter `X-Generation-Id` matching `gen-[A-Za-z0-9_-]+` and bounded to 128 bytes, distinct from framework `request_id`, and not a metric or stream label | "gen-1234" |
| `store_operation` | string | Bounded backend sub-operation when `operation` identifies the overall store | "list_metadata" |
| `service_tier` | string | Optional served tier recognized and reported by the provider adapter | "ultrafast", "flex", "standard" |
| `speed` | string | Optional processing speed reported by Claude in usage metadata | "standard", "fast" |
| `duration_ms` | number | Operation duration in milliseconds | 125 |
| `method` | string | HTTP method | "GET", "POST" |
| `path` | string | Request path | "/api/capabilities/get_weather" |
| `topic` | string | Research topic | "Tokyo weather" |
| `tool_name` | string | Tool being called | "weather-tool" |
| `capability` | string | Capability being invoked | "get_weather" |

### Good vs Bad Field Names

Managed orchestration clears inherited current step/phase/plan context at entry
and logs the receiving execution's request ID. The start log includes non-empty
`parent_request_id` / `parent_step_id` separately. Incomplete optional transport
correlation logs `operation=incoming_call_context`, `status=omitted`,
`error_type=invalid_correlation` and bounded field/reason classifications under
`framework/core`. Exact baggage rejection or root conflict logs
`operation=execution_correlation` with the same omission/error classification.
Both diagnostics use fixed error text and omit raw rejected IDs/headers. A
standalone resume helper without a logger still emits the bounded correlation
span event. These fields provide navigation; they do not authenticate callers
or create additional metric dimensions.

```go
// BAD - inconsistent naming
logger.Info("Request", map[string]interface{}{
    "time_taken": duration,     // Should be duration_ms
    "err": err.Error(),         // Should be error
    "api": "weather",           // Vague
})

// GOOD - consistent naming
logger.Info("Request completed", map[string]interface{}{
    "duration_ms": duration.Milliseconds(),
    "error":       err.Error(),
    "tool_name":   "weather-tool",
    "capability":  "get_weather",
})
```

---

## 11. Required Patterns for Framework-Level Logging

This section documents **required patterns** that MUST be followed when implementing logging in TruvaG3 framework modules. These patterns are used throughout [orchestrator.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/orchestrator.go) and [executor.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/executor.go).

### Pattern 1: Logger Nil Check (REQUIRED)

**Always check for nil before calling any logger method.** This is non-negotiable for framework code.

```go
// From orchestration/orchestrator.go
if o.logger != nil {
    o.logger.InfoWithContext(ctx, "Starting request processing", map[string]interface{}{
        "operation":      "process_request",
        "request_id":     requestID,
        "request_length": len(request),
    })
}

// From orchestration/executor.go
if e.logger != nil {
    e.logger.ErrorWithContext(ctx, "Agent not found in catalog", map[string]interface{}{
        "operation":  "agent_discovery",
        "step_id":    step.StepID,
        "agent_name": step.AgentName,
    })
}
```

**Why this is required:**
- Components may be instantiated without a logger
- Prevents nil pointer panics in production
- Framework design allows optional logging
- Enables graceful degradation

### Pattern 2: Operation Field (REQUIRED)

**Every log entry MUST include an `operation` field.** This is critical for log filtering and analysis.

```go
// From orchestration/orchestrator.go
if o.logger != nil {
    o.logger.ErrorWithContext(ctx, "Plan generation failed", map[string]interface{}{
        "operation":   "plan_generation",  // REQUIRED - describes what operation failed
        "request_id":  requestID,
        "error":       err.Error(),
        "duration_ms": time.Since(startTime).Milliseconds(),
    })
}

// From orchestration/orchestrator.go
if o.logger != nil {
    o.logger.InfoWithContext(ctx, "Plan generated successfully", map[string]interface{}{
        "operation":          "plan_generation",  // Same operation, different message
        "request_id":         requestID,
        "plan_id":            plan.PlanID,
        "step_count":         len(plan.Steps),
        "generation_time_ms": time.Since(startTime).Milliseconds(),
    })
}
```

**Standard operation values:**

For OpenAI-compatible and direct Azure clients, an unsupported reasoning effort
inherited solely from the client default is normal adaptation. It logs at Debug
with `operation=ai_request`, `status=adapted`, `source=client-default` and bounded
`reason=unsupported_model_capability`, retaining the request adjustment. It does
not emit `ai.translation.degraded` or increment the degraded warning counter.
Legacy per-request effort/native extras still use the warning path; explicit
portable unsupported intent still fails. Do not interpret this intentional drop
in default-only warnings as lost provider attempts. Semantic memory-summary
outcomes likewise complement, rather than redefine, provider-completion metrics;
the existing hook effect contains coverage, not a promise of durable persistence.

Claude Haiku 4.5 uses the same Debug adaptation record when it omits an
inherited effort. Its request report records the removal at `/output_config/effort`.
A nonempty portable per-call effort returns an unsupported-feature error.

The development-stage Redis cleanup retired `redis_configuration_notice` and
`redis_client_compatibility` together with their deprecated configuration paths.
Removed settings now return bounded construction errors instead of advisory
warnings. Startup/shutdown remains non-request work; this removal does not
change request correlation or caller-owned span-error handling.

| Module | Operation | Description |
|--------|-----------|-------------|
| orchestration | `process_request` | Main request handling |
| orchestration | `process_request_complete` | Exactly one terminal buffered-turn record for each successfully started request lifecycle. Carries `success`, bounded `status` (`success` / `partial` / `error` / `interrupted`), `termination_reason`, `duration_ms`, and compatibility `total_duration_ms`. Error completion is emitted at ERROR with `error_type=request_failed`; interruption remains INFO |
| orchestration | `streaming_complete` | Exactly one terminal streaming-turn record for each successfully started request lifecycle, with field and severity parity with `process_request_complete` |
| orchestration | `plan_generation` | LLM plan creation |
| orchestration | `application_resume_skip_validation` / `hitl_resume_skip_validation` | DEBUG when a phase reuses a saved plan. Inspect `plan_source`, `plan_id` and `phase_number` to identify the recovery path. |
| orchestration | `application_resume_prepopulate` / `hitl_resume_prepopulate` | DEBUG when a saved step outcome belongs to the restored plan. `step_id` identifies the result the executor reused. |
| orchestration | `plan_validation` | Plan structural validation |
| orchestration | `execute_plan` | DEBUG at the start of execution. Locate a plan by `plan_id` and check its `step_count`. |
| orchestration | `phase_execution` | Phase completion or failure. Use `request_id` and `phase` to locate the phase. |
| orchestration | `step_retry_stopped` | INFO when a component explicitly forbids retry. Fields: `request_id`, `step_id`, `http_status`, `reason=component_retry_forbidden`. This is a structured log operation, not a span event; it stops all same-step retries, including parameter correction |
| orchestration | `parameter_binding` | ERROR when pre-dispatch binding rejects a parameter shape. Fields: `request_id`, `step_id`, `error_type=shape_mismatch`, application-owned error text, `dispatch_count=0`; paired with trace event `parameter.binding.rejected` |
| orchestration | `agent_discovery` | Finding agents |
| orchestration | `llm_call` | LLM API calls |
| orchestration | `conversation_history` | Shared conversation-history preparation and compaction lifecycle. Used by the metadata ingress path and the optional `ConversationHistoryHook` adapter. Success logs include `path`, token estimates, and `duration_ms`; degraded paths use bounded `error_type` values such as `count_tokens`, `compaction`, `watermark_mismatch`, `preparation`, or `session_read` |
| orchestration | `orchestrator_construction_fallback` | Canonical/compatibility configuration used a documented safe fallback. WARN with bounded `variable`, `reason`, `action`, and `status=fallback`; raw environment values are excluded |
| orchestration | `orchestrator_construction_rejection` | A public operation reached a compatibility orchestrator whose construction had failed. ERROR with `requested_operation`, `status=rejected`, `error_type=preparation`, request correlation when available, and a bounded error string |
| orchestration | `streaming_fallback` | Caller requested streaming but the effective AI client reported no native streaming support. WARN with request correlation, `status=fallback`, and bounded `reason=client_streaming_unsupported` |
| orchestration | `pipeline_short_circuit_decision` | WARN diagnostic for a rejected provenance-aware decision or an accepted legacy short-circuit when reserved cache dimensions exist. Carries request ID, hook, bounded kind/reason/status. Accepted modern decisions are intentionally trace/metric-only to avoid routine log volume |
| orchestration | `before_planning_hook` / `after_execution_hook` / `after_synthesis_hook` | A phase callback returned an error and the fail-open runner continued. WARN with `request_id`, hook name, exact hook error, and bounded `error_type=hook_error` |
| orchestration | `after_planning_hook` | An after-planning hook error, wrong return type, clone failure, or invalid mutation was rejected. WARN with request ID, hook, and bounded reason (`clone_failed`, `hook_error`, `invalid_type`, or `invalid_plan`). An ordinary hook retains the last valid plan; a `RequiredAfterPlanningHook` emits the same bounded rejection evidence and then returns a typed failure before HITL or execution. Accepted mutations are metric/span-only |
| orchestration | `knowledge_extraction` | Detached knowledge-extraction work. Context-aware WARN/INFO records run under the linked async span, carry `request_id`, and use bounded error types such as `llm_unavailable`, `parse_failure`, `embedding`, and `knowledge_store` |
| orchestration | `clarification_short_circuit` | Phase loop terminated early because the planner emitted `needs_user_input` |
| orchestration | `synthesis_clarification_mode` | Synthesizer entered clarification mode and used the augmented system prompt |
| orchestration | `result_distill` | Result distillation lifecycle (Stage-1 pre-filter → Stage-2 LLM distill). Success logs carry `original_bytes` / `distilled_bytes` / `duration_ms`; failures use `error_type: compaction` and fall open to the structural floor |
| orchestration | `result_distill.mapreduce` | Map-reduce distillation of an oversized result (chunk → reduce); logs carry `chunks` and `step_id` |
| orchestration | `result_distill.config_normalization` | A non-positive distill config field was backfilled to its default at construction (warn) |
| orchestration | `result_distill.config_advisory` | Advisory warning about the distill configuration (e.g. an unbounded compaction fan-out with the deadline disabled); emitted once per assembled stack |
| orchestration | `empty_fallback_to_prior` | Tiered selector returned `[]` in a continuation phase; recovered using `prior_tool_ids` from phase context instead of the all-agents fallback |
| orchestration | `semantic_empty_phase1` | Phase 1 (or continuation without prior tools) saw a semantic-empty selector response; retries short-circuited and the caller falls back to all-agents after a single LLM call |
| orchestration | `remediation_trigger` | Phase loop forced a remediation continuation because one or more steps were skipped on a template-induced dependency failure; the next phase runs even if the current plan marked itself terminal. WARN level. Fields: `phase_number`, `plan_id`, `skipped_count`, `skipped_step_ids`, `error_type=template_induced_skip` |
| orchestration | `remediation_failure_pattern` | Diagnostic for the shared-error pattern analyzer that runs alongside `remediation_trigger`. Lets operators answer "did the pattern line make it into the remediation prompt, and if not, why not?" without re-running the computation. DEBUG level. Fields: `phase_number`, `emitted` (bool). When emitted: `total_failed`, `dominant_count`. When rejected: `reject_reason` (bounded enum: `insufficient_failures`, `no_majority_error`) |
| orchestration | `terminal_synthesis_normalization` | Acceptance-time normalizer removed a terminal "synthesis pseudo-step" (agent absent from catalog + capability registered nowhere + every param leaf a satisfiable step-output template) so the framework synthesizer produces the answer; the plan becomes a zero-step terminal plan when that was its only step. WARN level. Fields: `request_id`, `plan_id`, dropped `step_id`/`agent_name`/`capability`, `remaining_steps`. Counter: `orchestration.plan.terminal_synthesis_normalized` |
| orchestration | `checkpoint_enrichment` | Authoritative HITL checkpoint enrichment/save failure. WARN with `status=error`, bounded `reason`, `error_type=preparation` for an unsupported enrichment path or `store_write` for an authoritative save failure, and a sanitized error |
| orchestration | `hitl_notify_interrupt` | Non-fatal failure of an application interrupt handler after the checkpoint is durable. WARN with request/checkpoint-family correlation, `status=error`, `error_type=notification`, and the bounded error `interrupt notification failed`; raw handler errors are not logged by the framework-owned authoritative-save path |
| orchestration | `hitl_expiry_scan` | One provider-neutral HITL expiry polling pass. INFO when work was attempted or the pass is partial, DEBUG for an empty successful pass, and WARN on claim failure. Carries synthetic `request_id=hitl-expiry-*`, `status`, `duration_ms`, and bounded batch counts; claim failures use `error_type=claim` |
| orchestration | `hitl_expiry_claim_release` | Failure to release an expiry claim after processing. WARN with `status=error`, `error_type=claim_release`, checkpoint correlation, and a sanitized backend error; the enclosing scan completes with `status=partial` |
| orchestration | `hitl_expiry_processor` | Per-checkpoint expiry decision and persistence. INFO records the chosen action/status; a missing legacy `RequestMode` emits a WARN fallback diagnostic with bounded `reason=request_mode_missing`; persistence failures use `status=error` and `error_type=store_write` |
| orchestration | `hitl_expiry_callback` | Recovered panic from application expiry callback delivery. ERROR with `status=error`, `error_type=callback_panic`, checkpoint correlation, and a bounded error string |
| ai | `ai_request` | AI provider calls |
| ai | `chain_failover` | Chain client failed over to the next provider after a transient (proxy/CDN) 4xx error classified via `core.ProviderError.IsTransient()`. Indicates an infrastructure hiccup, not a request problem; usually self-resolves on the next provider |
| ai | `chain_failover_retryable` | A generate-chain entry failed over to the next provider after a billing/quota terminal error classified via `core.ProviderError.IsRetryable()` (e.g. Anthropic credit balance exhausted, OpenAI insufficient_quota). Includes `failover_reason=provider_retryable`. **Compatibility cost signal for non-terminal generate attempts only**—terminal and streaming signals use the operations below |
| ai | `ai_chain_provider_failed` | A generate-chain entry failed and another entry remains. Includes stable non-secret `entry_name`, attempt metadata, sanitized error fields, and bounded `failover_reason`; provider route-resolution or invocation-viability failures use `route`, while billing/quota failures use `provider_retryable` |
| ai | `ai_chain_stream_failover` | A streaming-chain entry failed before emitting output and another entry remains. Includes stable non-secret `entry_name`, attempt metadata, sanitized error fields, and bounded `failover_reason`; route failures use `route`, while billing/quota failures use `provider_retryable` |
| ai | `ai_chain_exhausted` / `ai_chain_stream_exhausted` | Every entry failed. Emitted once at ERROR level with the final attempted error's sanitized `error_type` and bounded `failover_reason`; the joined caller error is not used for classification. A final billing/quota failure uses `failover_reason=provider_retryable` and does not emit a misleading “trying next” operation |
| resilience | `circuit_breaker` | Circuit breaker state |
| resilience | `retry_attempt` | Retry operations |
| core | `framework_register_runnable` | A `core.Runnable` was registered with the framework via `Framework.RegisterRunnable`. Emitted once per registration, before `Run` is called |
| core | `framework_runnable_start` | `Framework.Run` is about to launch all registered runnables in parallel goroutines. Emitted once per `Run`, skipped when no runnables are registered |
| core | `framework_runnable_exit` | A registered runnable's `Start` method returned. Emitted at INFO level on clean exit (returned `nil` or `context.Canceled`), or at ERROR level with `error_type=runnable_exit` on any other error |
| core | `framework_runnable_drain` | Runnable drain lifecycle event. Emitted in three contexts: (1) INFO when draining begins after the HTTP server stops, (2) INFO when all runnables exit cleanly within the drain budget, (3) WARN with `error_type=runnable_drain_timeout` when the drain budget (`TRUVAG3_FRAMEWORK_RUNNABLE_DRAIN_TIMEOUT`, default `10s`) is exceeded |
| core | `redis_client_connect` / `redis_client_close` / `redis_health_check` | Redis-client lifecycle and explicit health checks. These records are scoped to `framework/core`; request-scoped health checks carry `request_id` and `duration_ms`; failures use fixed text and bounded `error_type=backend` |
| core | `redis_discovery_initialize` / `redis_registry_initialize` | Agent/tool Redis discovery startup. Carries topology mode and bounded startup status, never seed addresses or credentials |
| core | `discovery_index_cleanup` | Fail-open removal of stale members from a Redis discovery index. WARN with request correlation, bounded counts, and `error_type=index_write`; the authoritative discovery result remains successful |
| core | `redis_registry_retry_configuration` | Retry startup was rejected before the background loop because topology configuration was invalid. WARN with `status=rejected`, request correlation when available, and bounded `error_type=invalid_configuration` |
| orchestration | `execution_store_initialize` / `llm_debug_store_initialize` | Startup summaries for opt-in Redis debug stores. Include mode, seed count, DB, and retention policy without addresses or credentials. Direct and provider-created stores scope component-aware loggers to `framework/orchestration` |
| orchestration | `execution_store_index` / `execution_store_conversation_index` / `execution_store_trace_index` / `execution_store_projection_ttl` / `llm_debug_recent_index` | Fail-open debug projection maintenance. Carries `request_id`, a bounded index/TTL classification, sanitized error text, and retry duration where applicable; exact debug bodies are not logged |
| orchestration | `execution_store_retry` / `llm_debug_store_retry` / `execution_store_compression` / `llm_debug_interaction_decode` / `llm_debug_orphan_cleanup` | Redis debug-store retry, encoding, and maintenance diagnostics. Request work uses context-aware logging and explicit request correlation; detached orphan cleanup uses a bounded non-context record. Retry and decode failures use fixed error text and bounded classifications rather than Redis or stored payload text |
| orchestration | `schedule_create` / `schedule_update` / `schedule_delete` / `schedule_load` / `schedule_index_cleanup` | Request-correlated schedule lifecycle plus malformed-record and stale-index diagnostics. Failure observations are bounded and exclude stored JSON and backend error text |
| orchestration | `task_create` / `task_get` / `task_update` / `task_delete` / `task_cancel` | Request-correlated task lifecycle. Backend and serialization failures use fixed messages and bounded error types; task payloads and Redis error text are excluded |
| orchestration | `task_index_reconcile` | Failure-only background log for bounded task projection repair. Uses the non-context logger, fixed error text, `error_type=index_reconcile`, and `duration_ms`; successful periodic passes are silent |
| memory | `memory_enrichment` | `MemoryEnrichmentHook.BeforePlanning` lifecycle — covers recent-events query failures (`error_type=episodic_recent_read`), entity-keyed history query failures (`error_type=episodic_read`), digest cache decisions (DEBUG-level path tracking), and enrichment with `entities_found`, `context_bytes`, `budget_bytes`, `view_outcome` at INFO level. Legacy `context_chars` also counts bytes. A too-small view budget emits a DEBUG diagnostic; raw event payloads are not logged. |
| memory | `memory_record` | `MemoryRecordHook.AfterExecution` lifecycle — covers per-step event recording. INFO on successful batch (`events_recorded` count), WARN on summarizer failure (`error_type=summarizer_error`), WARN on episodic write failure (`error_type=episodic_write`) for both entity-indexed and entity-less events, WARN on investigation release failure (`error_type=release`) |
| memory | `investigation_acquire` / `investigation_cleanup` | Managed token-safe ownership failures use WARN with request correlation and bounded `ownership_unknown`; raw provider errors and private acquisition IDs are excluded. Exact optional effect errors remain in governed execution debug. Legacy name-owned recording release remains separate |
| memory | `record_event` / `query_events` / `delete_events` / `digest_cache` / `distributed_lock` / `activity_*` / `*_investigation_*` | Redis memory-adapter diagnostics. Carry request/entity correlation, fixed error text, and bounded classifications; raw Redis errors and payloads are excluded. All component-aware loggers are scoped to `framework/memory` |
| memory | `shared_backends_setup` / `shared_backends_shutdown` | Non-request startup/shutdown summaries for the shared memory bundle. Optional-backend degradation uses fixed diagnostics without Redis, vector-store, or credential-bearing error text |
| telemetry | `llm_debug_recorder_initialize` / `llm_debug_recorder_retry` / `llm_debug_recent_index` | Redis LLM-recorder startup, authoritative-write retry, and fail-open recent-index maintenance. The recorder scopes component-aware loggers to `framework/telemetry`; request work is correlated and bounded, while startup remains non-contextual and credential-free |
| registry-viewer | `viewer_mode_selection` / `viewer_redis_close` / `viewer_telemetry_initialize` / `viewer_telemetry_shutdown` / `viewer_skills_backend_close` | Registry Viewer startup/shutdown lifecycle. Uses fixed status/error values and excludes Redis endpoints, credentials, and exporter/backend error text |
| registry-viewer | `viewer_execution_index_cleanup` / `viewer_execution_index_maintenance` / `viewer_execution_analytics` | Request-triggered reads and cleanup of confirmed-missing execution projections. Uses the viewer's structured logger with request context, a bounded stage/error type, and no index key, stored body, or backend error text |
| memory | `reflection_job` | Outer reflection-job lifecycle — just two log lines: "Reflection job started" (once at registration) and "Reflection job stopping (context cancelled)" (once at shutdown). Does not cover any individual pass |
| memory | `reflection_pass` | One reflection pass. Covers pass start/completion, distributed-lock acquire/skip outcomes, entity-discovery errors, per-fragment embed and knowledge-store errors. Per-entity reflector events (including the per-entity LLM call outcome) are logged under `operation=reflect` instead |
| core | `memory_sweeper` | Outer `*core.MemoryStoreSweeper` lifecycle — INFO at start, INFO at clean shutdown on ctx cancellation, WARN with `error_type=runnable_exit` if `Start` returned without ctx being cancelled (defensive, fires alongside the `memory.sweeper.unexpected_exits` counter). Does not cover any individual pass |
| core | `memory_sweep_pass` | One eviction-sweep pass over a `*core.MemoryStore`. INFO when at least one entry was deleted (`deleted_count > 0`) with `sweep_id`, `deleted_count`, `duration_ms`, and `status=success`; DEBUG with `sweep_id`, `deleted_count=0`, and `duration_ms` (no `status` field) when nothing expired. `sweep_id` is also propagated as `request_id` so log/trace correlation matches user-request flows |
| memory | `reflect` | Inner `LLMMemoryReflector.Reflect` call — per-entity logging. Emits: "knowledge fragments generated" on success, "insufficient events, skipping" when below the `MIN_EVENTS` threshold, and WARN-level errors for episodic read failures (`error_type=episodic_read`), LLM call failures (`llm_unavailable`), and response parse failures (`parse_failure`) |
| memory | `compact` | Inner `LLMMemoryReflector.Compact` call — Tier 2 maintenance that groups old events into digest events inside the episodic stream. Distinct from `reflection_pass`, which is the Tier 2 → Tier 3 bridge into Qdrant. Not invoked by `ReflectionJob.RunOnce` in the current wiring; call it explicitly if you want periodic compaction |
| scheduled-executor | `executor_start` | Worker goroutine pool started. Emitted once per `Worker.Start`, at INFO level, with `worker_count`, `queue_name`, and `max_retries` fields |
| scheduled-executor | `executor_stop` | Worker draining on ctx cancellation. Emitted once per `Worker.Start` exit, at INFO level |
| scheduled-executor | `executor_consume` | Consumer returned a transient error (Redis transport glitch, etc.). Emitted at WARN level with `error_type=consume_error` |
| scheduled-executor | `executor_dispatch` | One dispatch of a scheduled task to a target agent's `/api/v1/scheduled` endpoint. Error sub-types: `invalid_task_type`, `missing_target_agent`, `unknown_target_agent`, `target_not_agent`, `marshal_error`, `agent_error`, `max_retries_exhausted`, `dlq_write_failure`, `ack_failure` |
| scheduled-executor | `scheduled_task_handle` | Agent-side receipt of a scheduled task via `/api/v1/scheduled`. Emitted by `orchestration.RegisterScheduledEndpoint`. Includes `request_id`, `schedule_id`, `task_id`, `status`, and `duration_ms` |

For AI billing, hard-quota, and account-action alerts, select
`component=framework/ai` and `failover_reason=provider_retryable` across
`chain_failover_retryable`, `ai_chain_provider_failed`,
`ai_chain_stream_failover`, `ai_chain_exhausted`, and
`ai_chain_stream_exhausted`. Do not alert only on
`operation=chain_failover_retryable`: that compatibility operation applies only
to a non-terminal generate attempt with another entry to try. The bounded
reason remains present when the final or only entry fails and the chain emits
the terminal exhaustion operation instead.

### Pattern 3: Request ID Propagation (REQUIRED)

**Include `request_id` in all logs within a request context.** This enables request tracing.

```go
// From orchestration/orchestrator.go

// Step 1: Generate request_id at the entry point
requestID := generateRequestID()

// Step 2: Add to context baggage for downstream components
ctx = telemetry.WithBaggage(ctx, "request_id", requestID)

// Step 3: Include in all logs
if o.logger != nil {
    o.logger.InfoWithContext(ctx, "Starting request processing", map[string]interface{}{
        "operation":      "process_request",
        "request_id":     requestID,  // ALWAYS include
        "request_length": len(request),
    })
}
```

**Retrieving request_id in downstream components:**

```go
// In any component that receives the context
func (c *Component) doWork(ctx context.Context) error {
    // Retrieve request_id from context baggage
    requestID := ""
    if baggage := telemetry.GetBaggage(ctx); baggage != nil {
        requestID = baggage["request_id"]
    }

    if c.logger != nil {
        c.logger.InfoWithContext(ctx, "Doing work", map[string]interface{}{
            "operation":  "do_work",
            "request_id": requestID,
        })
    }
    // ...
}
```

### Complete Logging Pattern

Here's the complete pattern that combines all requirements:

```go
// Complete pattern from framework code
func (o *Orchestrator) ProcessRequest(ctx context.Context, request string) (*Response, error) {
    startTime := time.Now()

    // Generate request_id
    requestID := generateRequestID()
    ctx = telemetry.WithBaggage(ctx, "request_id", requestID)

    // Log start with nil check + operation + request_id
    if o.logger != nil {
        o.logger.InfoWithContext(ctx, "Starting request processing", map[string]interface{}{
            "operation":      "process_request",
            "request_id":     requestID,
            "request_length": len(request),
        })
    }

    result, err := o.doWork(ctx, request)
    if err != nil {
        // Error logging with all required fields
        if o.logger != nil {
            o.logger.ErrorWithContext(ctx, "Request processing failed", map[string]interface{}{
                "operation":   "process_request",
                "request_id":  requestID,
                "error":       err.Error(),
                "duration_ms": time.Since(startTime).Milliseconds(),
            })
        }
        return nil, err
    }

    // Success logging with all required fields
    if o.logger != nil {
        o.logger.InfoWithContext(ctx, "Request processing completed", map[string]interface{}{
            "operation":   "process_request",
            "request_id":  requestID,
            "status":      "success",
            "duration_ms": time.Since(startTime).Milliseconds(),
        })
    }

    return result, nil
}
```

### Logging Checklist for New Code

Before submitting code, verify:

- [ ] All logger calls wrapped in `if logger != nil { ... }`
- [ ] Every log has an `operation` field
- [ ] Request-scoped logs include `request_id`
- [ ] Error logs include an `error` field; use `err.Error()` only when the error is safe to log, otherwise use a sanitized derivative
- [ ] Error logs include `error_type` for classification (used as Prometheus metric label)
- [ ] Duration-sensitive operations include `duration_ms`
- [ ] Using `WithContext` methods for request handlers
- [ ] Using standard field names (see table above)

Errors crossing an external-service or AI-provider boundary may contain response
bodies, endpoint query values, credential diagnostics, or other application
data. Prefer bounded classifications such as `error_type`, provider, and status
code instead of copying an arbitrary body into a framework-owned log.

`core.RedactSensitiveText` and `core.RedactSensitiveError` are optional, lossy
primitives. An adopter or subsystem may call them explicitly after choosing
that fidelity trade-off; they are not automatically installed at every logging,
trace, or persistence boundary. When chosen, `RedactSensitiveError` preserves
`errors.Is` and `errors.As` through `Unwrap`.

Buffered OpenAI-wire failures carry an optional `ResponseBodyReadError() error`
fact. The shared AI observation helper records `transport` for an observed
non-EOF reader failure and `decode` for JSON syntax/type failure or incomplete JSON
at clean EOF. Cancellation, deadline and partial-stream classifications retain
precedence. These are existing bounded `error_type` values; raw body/read-error
text is not added to logs, and retry decisions are unchanged. An expired provider
call timeout is terminal to the chain even when the outer caller is still active.

The AI module currently uses `providers.SanitizedObservationError` on selected
provider observation paths, and a few orchestration, skills, and backend paths
also transform errors. These are legacy exceptions pending the framework-wide
payload-fidelity audit. They are not complete coverage and applications must
not rely on them as a security boundary. Built-in debug stores preserve the
values supplied to them; adopters own classification, access control, and any
required sanitization policy.

### Delegation and Clarification Delivery Logging

Delegated continuation rendering logs bounded observed child outcome counts
under `operation=continuation_child_extraction`, with request/step/agent
correlation and omitted counts. It does not emit raw child responses. Selector
correction reuses `operation=tiered_selection`; `status=retained_subset` and a
fixed `reason` explain recovery without adding a provider-health error. Exact
selection feedback and responses remain in opt-in LLM debug records, one per
actual call. Cancellation partial-result handoff reuses the existing phase error
and terminal publisher; it adds no second terminal log or synthetic success.

`operation=clarification_short_circuit` records the producing execution's
question decision; `operation=synthesis_clarification_mode` records its
clarification-aware synthesis. These do not establish that a parent asked its
caller, that an SSE client received the question, or that the business task is
complete. Use the child's own request ID and immediate parent/step fields to
locate the decision.

An application that fails to write or flush its final SSE completion records
that transport error on its own operation, with `request_id`, `operation`,
`error` and `duration_ms`, and reports application failure rather than success.
The framework's existing completion log and persisted lifecycle remain evidence
of execution completion. Keep generated response/history metadata distinct from
observed live delivery; a transport failure is not permission to repeat effects.
The DevOps example implements this distinction, including deferred terminal
frames after HITL coordinator finalization. Other adapters need their own
pass-through and delivery handling; it is not added automatically by the token
callback. See the [agent guide](../building/AGENT_DEVELOPMENT_GUIDE.md#8-step-5-add-sse-streaming-streaming-agents-only).

### Pipeline-Hook Evidence Logging Boundary

Pipeline-hook effect capture does not create a second log stream. The
framework records ordinary callback failures once through the phase runner,
using a context-aware WARN with `operation`, `request_id`, `hook`, exact
application-owned error text, and bounded `error_type=hook_error`. Built-in
hooks retain their documented operation-specific logs. Exact structured effect
payloads are written only through the opt-in `ExecutionStore` and are not
expanded into log fields.

Event-summary completion logs additionally carry bounded `entity_fields` counts
for retained summaries: observed, missing, empty, valid, invalid, mixed and
accepted/rejected entities. These are parser-shape observations, not raw entities,
summary text or backend-write confirmations. Existing completion/batch-success
meanings remain unchanged; custom summarizers have no built-in parse observation.

A panic at a synchronous hook boundary is not logged as an optional-hook WARN.
The existing request completion operation records one ERROR with
`termination_reason=panic`, `status=error`, and `error_type=request_failed`,
using request correlation and duration fields. Its message stays bounded; exact
panic evidence belongs to the hook execution record and hook span. The original
panic continues to the application's existing recovery boundary. This adds no
duplicate hook-error log stream and does not change normal returned-error logs.
Native-stream error completion retains the count of chunks passed to the stream
callback before the failure, using the same counting convention as successful
streaming completion. This is not an acknowledgement of client consumption.

Built-in fail-open provider warnings carry a bounded `error_type` but do not
copy raw provider error text or body-bearing effect data into the ordinary log.
The matching execution-debug effect retains the exact provider observation.
This is a provider-boundary classification, not a transformation of the
application-owned hook callback error described above.

The asynchronous `KnowledgeExtractionHook` starts a linked root span on its
hook-owned shutdown context and copies request baggage before it logs. Its
`WithContext` records therefore retain `trace_id`, `span_id`, and `request_id`
without inheriting request cancellation. The supplied logger is component
scoped to `framework/orchestration` when it supports
`core.ComponentAwareLogger`.

Late effect snapshots reuse the existing detached execution recorder. Storage
failures continue to use a non-context WARN with explicitly captured
`request_id`, optional trace/conversation/checkpoint correlation, the
`execution_store` operation, and bounded `error_type`; effect bodies are never
logged. This is the same detached-storage contract documented in the HITL
section above.

### Redis/Valkey Backend Logging Boundary

Redis and Valkey topology resolution, client construction, and shutdown occur
outside a user request, so those paths use the basic logger methods. Their
records expose only bounded topology facts such as mode, seed count, DB, and
the validated keyspace prefix. They never expose seed addresses, URLs,
credentials, TLS material, or raw environment values. Startup failures retain
their original causes through `Unwrap`, but framework-owned log fields use
fixed text and bounded `error_type` values.

Request-driven adapter diagnostics use `WithContext`, preserve the supplied
context for the Redis command, and include `request_id`. Advisory projection
failures—discovery cleanup, execution/LLM debug indexes and TTLs, schedule
cleanup, and fail-open memory coordination—log a bounded WARN without changing
the authoritative result. Raw Redis errors, stored payloads, and full Redis
keys are not ordinary log fields.

These adapter diagnostics do not authorize callers to replace errors returned
by injected backends. For example, the scheduler keeps the original lock/store
error in its log's `error` field and in the failure span, alongside a bounded
`failure_class`. Applications can supply a filtering logger or exporter when
needed.

`TaskIndexReconciler` is application-lifecycle maintenance rather than a user
request. It uses the non-context logger, emits only a bounded failure record,
and keeps successful periodic passes silent. This avoids inventing request
correlation or retaining a trace context across ticks.

---

## 12. The Mixed Logging Problem

A common mistake is mixing Go's standard `log` package with the framework's Logger.

### The Problem

```go
func main() {
    // Creates standard log output - not integrated with framework
    log.Println("Starting agent...")

    agent := NewAgent()

    // Creates framework log output - different format, no correlation
    agent.Logger.Info("Agent created", nil)
}
```

This creates inconsistent output:

```
2024/01/15 10:00:00 Starting agent...                          <- Standard log format
2024-01-15T10:00:01Z [INFO] [my-agent] Agent created          <- Framework format
```

### The Solution

Use the component's Logger for application operations after framework creation.
Return lifecycle errors from `run() error` so its deferred cleanup can finish;
the outer `main` may then use `log.Fatalf` to report a nonzero exit. Do not call
it from a shutdown goroutine or from a function whose defers still own resources.
Before resources exist, standard logging remains acceptable for fatal startup
errors:

```go
func main() {
    // BEFORE framework - standard log is acceptable for fatal errors
    if err := validateConfig(); err != nil {
        log.Fatalf("Configuration error: %v", err)
    }

    agent := NewAgent()
    framework, err := core.NewFramework(agent, ...)
    if err != nil {
        log.Fatalf("Framework creation failed: %v", err)
    }

    // AFTER framework - use component Logger exclusively
    agent.Logger.Info("Starting agent", map[string]interface{}{
        "port": port,
    })
}
```

---

## 13. Telemetry Integration

Logging integrates with TruvaG3's telemetry system for metrics and tracing.

### Three-Layer Observability

TruvaG3's `ProductionLogger` (defined in [`core/config.go`](https://github.com/truvaagents/truva-g3/blob/main/core/config.go) — search for `type ProductionLogger`) implements three layers:

1. **Layer 1 - Console Output**: Always works, immediate visibility
2. **Layer 2 - Metrics Emission**: When telemetry is initialized
3. **Layer 3 - Trace Context**: When using `WithContext` methods

### Enabling Telemetry

Initialize telemetry before creating your component:

```go
func main() {
    // Initialize telemetry FIRST
    initTelemetry("my-service")
    defer telemetry.Shutdown(context.Background())

    // Create component - Logger will auto-integrate with telemetry
    agent := NewAgent()
    framework, _ := core.NewFramework(agent, ...)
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
        log.Printf("Warning: Telemetry initialization failed: %v", err)
        // Continue without telemetry - graceful degradation
    }
}
```

### Metric Emission from Logs

Decode-aware AI provider retries reuse the existing `ai_request_retry`,
`ai_request_retry_wait`, `ai_request_recovery` and `ai_request_final_failure`
operations. HTTP-200 decoded errors are classified independently of the real
HTTP status. Retry logs contain bounded error classification, attempt counts and
delay, not prompts, response bodies or credentials. Both retry paths emit one
`ai_http_success` Debug log for a first-attempt success, with `status_code` and
`duration_ms`, or one `ai_request_recovery` Info log after a successful retry,
with `successful_attempt`, `total_attempts` and `duration_ms`. The duration is
for the successful attempt only, excluding earlier attempts and retry waits.
For decoded attempts it includes response consumption and body closure and
matches that attempt span's duration; transport-only attempts end at response
headers. A decoded error or partial-stream failure does not emit a success log.
Earlier failed content remains failure evidence. These context-aware logs
preserve request/trace correlation without adding response payloads.
Available attempt usage and validated response IDs live on owned attempt spans,
not additional logical request/token counters or metric labels. This applies to
adapters adopting the shared decoded-attempt loop; it does not change other
providers' transport-only contracts or the common logical instrumentation layer.

Unsupported reasoning effort inherited from a client/chain default is a Debug
adaptation in OpenAI-compatible and direct Azure clients, with its request
adjustment retained. It does not increment degraded-translation warning metrics
or add the degraded event. Explicit unsupported options and legacy native-extra
paths retain their existing error/warning behavior; this distinction does not
change provider routing or retry budgets.

Reviewed model-default reasoning headroom is recorded in the existing request
report as `source=wire-profile`, `rule=model-default-reasoning-headroom-v1`.
It changes the policy fingerprint and effective token maximum without adding
an effort field, a degraded-translation warning, a new metric label or a raw
payload log. Multiplier 1 preserves exact budgets and emits no scale adjustment.
Bounding added headroom uses the same metadata-only report surface with
`source=wire-profile`, `rule=reasoning-headroom-ceiling-v1`, `action=cap`.
It is distinct from the `built-in-rule` / `model-output-ceiling@1` adjustment
for an over-cap base budget in Compatible mode. No additional warning/metric
is emitted for ordinary headroom bounding; effective wire limits stay visible
in the existing request report.

When telemetry is enabled, framework logs emit
`truvag3.framework.operations`. Labels have two sources:

1. `ProductionLogger.emitFrameworkMetric` always adds `level`, `service`, and
   `component`, then allowlists only these explicit log fields:
   `operation`, `status`, `error_type`, `service_type`, and `provider`.
2. Context-aware emission appends every W3C baggage member that is
   metric-eligible.

The five explicit fields are therefore not a closed list of all possible
labels. Non-reserved application baggage is metric-eligible unless the member
carries the framework’s exclusion property. High-cardinality correlation
baggage is always excluded from automatic metric enrichment:
`request_id`, `original_request_id`, `conversation_id`, `checkpoint_id`,
`user_id`, `session_id`, `trace_id`, `span_id`, `plan_id`, `step_id`, `pass_id`,
`investigation_owner`, and `provider_request_id`. An incoming or locally
created `truvag3_metric_label=true` property cannot override this deny-list.
The deny-list is defensive for arbitrary application or incoming baggage; it
does not declare every name to be canonical framework baggage. Exclusion does
not remove an existing baggage member or prevent a subsystem from emitting its
documented structured log or span fields. Framework AI code does not add
`provider_request_id` to baggage. Applications remain responsible for labels
they pass explicitly to a metric API.

```go
// Canonical conversation correlation remains available to logs, spans, and
// propagation but is excluded from metric labels.
ctx, err := telemetry.WithBaggageExact(
    ctx,
    "conversation_id",
    conversationID,
    telemetry.WithMetricLabelEligibility(false),
)
if err != nil {
    // Treat optional correlation rejection as fail-open.
}

agent.Logger.ErrorWithContext(ctx, "Request failed", map[string]interface{}{
    "operation": "get_weather",
    "error_type": "timeout",
})

// The emitted metric includes operation and error_type, but no correlation IDs:
// truvag3.framework.operations{level="ERROR", service="my-agent", operation="get_weather", error_type="timeout"}
```

The orchestration ingress performs this exact construction after validating
the canonical ID. A rejected optional conversation ID increments the bounded
`orchestration.conversation_id.rejected.total` counter; it does not require a
DEBUG log, record a span error, or change the business result.

### Baggage Construction Limits

Both baggage construction paths enforce the same limits:

| Limit | Value |
|-------|------:|
| Members | 64 |
| Key length | 128 bytes |
| Value length | 512 bytes |
| Complete serialized W3C baggage value | 8192 bytes |

The total is the serialized wire value, including separators, encoding, and
member properties.

- `telemetry.WithBaggage` accepts multiple key/value pairs. It applies the
  64-member cap to each candidate as it is added, truncates overlong key/value
  input to its per-item limits, and silently skips invalid or over-limit
  candidates.
- `telemetry.WithBaggageExact` adds or replaces one member without truncation.
  It either returns the updated context or returns the original context plus a
  typed `BaggageExactError`.

---

## 14. Component-Aware Logging for Framework Modules

TruvaG3 uses a component-based logging architecture that separates framework-level logs from agent/tool-level logs. This section explains how this segregation works and how to use it effectively.

### Understanding Log Segregation

Every log message in TruvaG3 includes a `component` field that identifies the source of the log. Components are organized into categories:

| Category | Format | Examples |
|----------|--------|----------|
| Framework modules | `framework/<module>` | `framework/core`, `framework/orchestration`, `framework/resilience`, `framework/ai` |
| Agents | `agent/<name>` | `agent/travel-research-agent`, `agent/research-agent-telemetry` |
| Tools | `tool/<name>` | `tool/weather-service`, `tool/currency-service` |

This separation makes it easy to filter and analyze logs by origin.

### Real-World Example Logs

Here are actual logs from a deployed `research-agent-telemetry` agent in a Kubernetes cluster, showing how components are segregated:

**Framework Core Logs** (service discovery operations):
```json
{
  "component": "framework/core",
  "level": "INFO",
  "message": "Starting service discovery",
  "service": "research-agent-telemetry",
  "timestamp": "2025-12-12T20:24:41Z"
}

{
  "component": "framework/core",
  "level": "INFO",
  "message": "Service discovery completed",
  "service": "research-agent-telemetry",
  "services_checked": 11,
  "services_found": 11,
  "timestamp": "2025-12-12T20:24:41Z"
}
```

**Agent Handler Logs** (your application code):
```json
{
  "component": "agent/research-agent-telemetry",
  "level": "INFO",
  "message": "AI-powered tool+capability selection (1 call, 50% cost savings)",
  "capability": "current_weather",
  "tool": "weather-service",
  "topic": "weather in Tokyo",
  "timestamp": "2025-12-12T20:25:06Z"
}

{
  "component": "agent/research-agent-telemetry",
  "level": "INFO",
  "message": "Tool call completed",
  "capability": "current_weather",
  "tool": "weather-service",
  "success": true,
  "timestamp": "2025-12-12T20:25:07Z"
}

{
  "component": "agent/research-agent-telemetry",
  "level": "INFO",
  "message": "Research topic completed",
  "processing_time": "3.04614971s",
  "tools_used": 1,
  "topic": "weather in Tokyo",
  "timestamp": "2025-12-12T20:25:07Z"
}
```

Notice how:
- Framework infrastructure logs show `"component": "framework/core"`
- Application-level logs show `"component": "agent/research-agent-telemetry"`
- Both share the same `service` field for correlation

### How Logging Works in Agents and Tools

When you create an agent or tool and pass a logger to framework modules, each module automatically identifies itself in log output. Here's how it flows:

```go
// Your agent passes its logger to the orchestrator
orchestrator := orchestration.NewAIOrchestrator(aiClient, catalogConfig, logger)

// Inside the orchestrator, the logger is wrapped with the framework component
// Logs will show "component": "framework/orchestration" instead of your agent's name
```

**Example: What your logs look like**

When your `travel-research-agent` calls the orchestration module:

```json
// Agent-level log (your code)
{
  "message": "Starting travel research request",
  "component": "agent/travel-research-agent",
  "topic": "Paris trip"
}

// Framework-level log (orchestration module)
{
  "message": "Auto-wiring parameters for step",
  "component": "framework/orchestration",
  "step": "get_weather",
  "params_resolved": 2
}

// Framework-level log (resilience module)
{
  "message": "Circuit breaker state change",
  "component": "framework/resilience",
  "state": "closed"
}
```

### AI Module Logger Propagation

The AI module (`ai/` package) requires special attention for logging because it operates independently from agents but needs the same production logger for trace correlation.

**How the Framework Propagates the Logger:**

When you register an agent with the Framework (`core.NewFramework()`), the Framework automatically:

1. Detects if the agent's `BaseAgent.AI` field contains an AI client
2. Checks if the AI client implements `SetLogger(Logger)` via interface detection
3. Propagates the production logger to the AI client
4. The AI client wraps the logger with `"framework/ai"` component prefix

**Implementation Details:**

```go
// core/agent.go - applyConfigToComponent() function
// Propagate logger to AI client if it exists
if base.AI != nil {
    if loggable, ok := base.AI.(interface{ SetLogger(Logger) }); ok {
        loggable.SetLogger(base.Logger)
    }
}
```

```go
// ai/providers/base.go - SetLogger method
func (b *BaseClient) SetLogger(logger core.Logger) {
    if logger == nil {
        b.Logger = &core.NoOpLogger{}
    } else if cal, ok := logger.(core.ComponentAwareLogger); ok {
        b.Logger = cal.WithComponent("framework/ai")  // Creates "framework/ai" prefix
    } else {
        b.Logger = logger
    }
}
```

**Why This Matters:**

Without this propagation, AI module logs would be silent (using `NoOpLogger`). This caused issues where:
- AI requests worked correctly but produced no logs
- Trace IDs weren't being captured for AI operations
- Debugging AI-related issues was difficult

**Result: AI Module Logs with Trace Correlation:**

```json
{
  "timestamp": "2024-01-15T10:00:00Z",
  "level": "DEBUG",
  "service": "my-agent",
  "component": "framework/ai",
  "message": "AI HTTP request completed",
  "operation": "ai_http_success",
  "trace_id": "5b54aa1e7925acb809e77479b5797f5d",
  "span_id": "e75ad960517fa8fe"
}
```

**Critical: Initialization Order**

For AI logging to work correctly, telemetry must be initialized BEFORE creating your agent:

```go
func main() {
    // 1. Set component type
    core.SetCurrentComponentType(core.ComponentTypeAgent)

    // 2. Initialize telemetry BEFORE agent creation
    initTelemetry("my-agent")

    // 3. Create agent AFTER telemetry (Framework propagates logger automatically)
    agent, err := NewMyAgent()

    // 4. Create and start Framework
    framework, _ := core.NewFramework(agent)
    framework.Start()
}
```

### Using Logging in Your Agents

When building agents, use the `Logger` from `BaseAgent` for all your application logs:

```go
type MyAgent struct {
    *core.BaseAgent
}

func (a *MyAgent) handleRequest(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context()

    // Your agent logs use your agent's component name automatically
    a.Logger.InfoWithContext(ctx, "Processing request", map[string]interface{}{
        "path": r.URL.Path,
    })

    // When you use framework modules (orchestration, resilience, etc.),
    // their logs will show "framework/<module>" as the component
    result, err := a.orchestrator.ExecuteWorkflow(ctx, workflow)

    // Your completion log uses your agent's component name
    a.Logger.InfoWithContext(ctx, "Request completed", map[string]interface{}{
        "status": "success",
    })
}
```

### Using Logging in Your Tools

Tools work the same way as agents:

```go
type WeatherTool struct {
    *core.BaseTool
}

func (t *WeatherTool) handleGetWeather(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context()

    // Tool logs show "tool/weather-tool" as the component
    t.Logger.InfoWithContext(ctx, "Fetching weather data", map[string]interface{}{
        "lat": lat,
        "lon": lon,
    })
}
```

### Filtering Logs by Component

In production, you can filter logs to focus on specific components. These commands work with the deployed examples in Kubernetes.

#### Quick Component Count

Get a summary of which components are logging:

```bash
# Count logs by component in the last 60 seconds
kubectl logs -n truvag3-examples -l app=research-agent-telemetry --since=60s 2>&1 | \
  grep -oP '"component":"[^"]*"' | sort | uniq -c

# Example output:
#   5 "component":"agent/research-agent-telemetry"
#  15 "component":"framework/core"
```

#### JSON Format Filtering (with jq)

**Show only framework logs:**
```bash
kubectl logs -n truvag3-examples -l app=my-agent | jq 'select(.component | startswith("framework/"))'
```

**Show only your agent/tool logs (hide framework noise):**
```bash
kubectl logs -n truvag3-examples -l app=research-agent-telemetry | \
  jq 'select(.component | startswith("agent/") or startswith("tool/"))'
```

**Show specific framework module logs:**
```bash
# Core module (discovery, registry)
kubectl logs -n truvag3-examples -l app=my-agent | jq 'select(.component == "framework/core")'

# Orchestration module
kubectl logs -n truvag3-examples -l app=my-agent | jq 'select(.component == "framework/orchestration")'

# Resilience module (retries, circuit breakers)
kubectl logs -n truvag3-examples -l app=my-agent | jq 'select(.component == "framework/resilience")'

# AI module
kubectl logs -n truvag3-examples -l app=my-agent | jq 'select(.component == "framework/ai")'
```

**Filter by component AND log level:**
```bash
# Only errors from orchestration
kubectl logs -n truvag3-examples -l app=my-agent | \
  jq 'select(.component == "framework/orchestration" and .level == "ERROR")'

# Warnings from any framework module
kubectl logs -n truvag3-examples -l app=my-agent | \
  jq 'select(.component | startswith("framework/") and .level == "WARN")'
```

**Extract specific fields for analysis:**
```bash
# Show timestamp, component, and message only
kubectl logs -n truvag3-examples -l app=research-agent-telemetry | \
  jq '{timestamp, component, message}'
```

#### Using grep for Text-Format Logs

When JSON parsing isn't available, use grep:

```bash
# Framework logs
kubectl logs -n truvag3-examples -l app=my-agent | grep '"component":"framework/'

# Agent logs
kubectl logs -n truvag3-examples -l app=my-agent | grep '"component":"agent/'

# Tool logs
kubectl logs -n truvag3-examples -l app=my-agent | grep '"component":"tool/'

# Specific component
kubectl logs -n truvag3-examples -l app=my-agent | grep '"component":"framework/orchestration"'
```

#### Grafana Loki (LogQL)

If using Grafana Loki for log aggregation:

```logql
# One service's logs
{service_name="hotel-tool"}

# All agents' handler logs
{k8s_namespace_name="truvag3-examples"} | component =~ "agent/.*"

# Framework orchestration errors from a specific agent
{service_name="travel-chat-agent"} | component="framework/orchestration" | level="ERROR"

# All tool logs with slow responses (>1 second)
{k8s_namespace_name="truvag3-examples"} | component =~ "tool/.*" | duration_ms > 1000

# Trace a request across all components using trace_id
{k8s_namespace_name="truvag3-examples"} | trace_id="<trace-id>"

# Restrict the same trace to one span
{k8s_namespace_name="truvag3-examples"} | trace_id="<trace-id>" | span_id="<span-id>"

# One orchestration execution
{k8s_namespace_name="truvag3-examples"} | request_id="orch-1776904450804389754"

# All turns and related executions in a conversation
{k8s_namespace_name="truvag3-examples"} | conversation_id="chat-456"

# One interrupt/resume or delegation request family
{k8s_namespace_name="truvag3-examples"} | original_request_id="orch-1776904450804389754"

# One HITL checkpoint
{service_name="agent-with-human-approval"} | checkpoint_id="cp-abc123"
```

**Why `{service_name="…"}` and `{k8s_namespace_name="…"}`?** These are the indexed
stream labels Loki actually exposes for this pipeline. `service_name` comes from the
pod's `app:` label (set per-record by `k8sattributes`), and `k8s_namespace_name` comes
from pod metadata. Filtering by either is cheap. The old `{namespace="…"}` idiom does
not work — that label is not indexed. Correlation fields use structured-metadata
filters after the selector; the collector already parsed the application JSON.

### Identifying Log Origins

When debugging, the `component` field tells you exactly where the log came from:

| Component | Origin | Example Log Messages |
|-----------|--------|----------------------|
| `agent/<name>` | Your agent's code (handlers, business logic) | "Processing research request", "Research topic completed" |
| `tool/<name>` | Your tool's code (capability handlers) | "Fetching weather data", "Tool call completed" |
| `framework/core` | Core infrastructure (discovery, registry, config) | "Service discovery completed", "Starting service discovery" |
| `framework/orchestration` | Orchestration (auto-wiring, execution, planning) | "Building execution plan", "Workflow execution complete" |
| `framework/resilience` | Resilience patterns (retries, circuit breakers) | "Retry attempt 2/3", "Circuit breaker opened" |
| `framework/ai` | AI module (LLM calls, prompts) | "AI request completed", "Token usage logged" |

### Sample Log Output Analysis

Here's a complete request flow from a deployed `research-agent-telemetry` showing how components are segregated:

```
20:24:41 [INFO] [framework/core] Starting service discovery
20:24:41 [INFO] [framework/core] Service discovery completed (11 services found)
20:25:06 [INFO] [agent/research-agent-telemetry] AI-powered tool+capability selection (1 call, 50% cost savings)
20:25:06 [INFO] [agent/research-agent-telemetry] Calling AI-selected tool+capability
20:25:07 [INFO] [agent/research-agent-telemetry] AI-generated payload successfully
20:25:07 [INFO] [agent/research-agent-telemetry] Calling tool with intelligent retry enabled
20:25:07 [INFO] [agent/research-agent-telemetry] Tool call completed (success)
20:25:07 [INFO] [agent/research-agent-telemetry] Research topic completed (3.04s)
```

From this log:
- Lines with `[framework/core]` are infrastructure operations (discovery, registry)
- Lines with `[agent/research-agent-telemetry]` are your application's business logic
- The request took 3.04 seconds total, with AI selection and tool execution

### Testing Component Logging

To verify component-aware logging is working in your deployment:

```bash
# 1. Port forward to your agent
kubectl port-forward -n truvag3-examples svc/research-agent-telemetry 8092:8092 &

# 2. Make a test request
curl -s -X POST http://localhost:8092/api/capabilities/research_topic \
  -H "Content-Type: application/json" \
  -d '{"topic":"weather in Tokyo","use_ai":false}'

# 3. Check logs for component field
kubectl logs -n truvag3-examples -l app=research-agent-telemetry --since=60s | \
  grep -oP '"component":"[^"]*"' | sort | uniq -c

# Expected output should show both framework and agent components:
#   5 "component":"agent/research-agent-telemetry"
#  15 "component":"framework/core"
```

### The ComponentAwareLogger Interface

The component segregation is powered by the `ComponentAwareLogger` interface defined in [`core/interfaces.go`](https://github.com/truvaagents/truva-g3/blob/main/core/interfaces.go):

```go
// ComponentAwareLogger extends Logger with component context support
type ComponentAwareLogger interface {
    Logger
    // WithComponent returns a new logger with the specified component
    WithComponent(component string) Logger
}
```

The framework's `ProductionLogger` implements this interface, so component segregation works automatically when you use TruvaG3's standard logging setup.

### For Framework Module Developers

**Key Pattern**: Every framework module's `SetLogger` method should wrap the logger with `WithComponent("framework/<module>")`:

```go
func (x *MyComponent) SetLogger(logger core.Logger) {
    if logger == nil {
        x.logger = &core.NoOpLogger{}
    } else {
        if cal, ok := logger.(core.ComponentAwareLogger); ok {
            x.logger = cal.WithComponent("framework/mymodule")
        } else {
            x.logger = logger
        }
    }
}
```

---

## 15. Common Mistakes and How to Avoid Them

### Mistake 1: Using Basic Methods in Handlers

```go
// BAD - loses trace correlation
func (r *Agent) handleRequest(w http.ResponseWriter, req *http.Request) {
    r.Logger.Info("Processing request", nil)  // No context!
}

// GOOD - enables trace correlation
func (r *Agent) handleRequest(w http.ResponseWriter, req *http.Request) {
    ctx := req.Context()
    r.Logger.InfoWithContext(ctx, "Processing request", nil)
}
```

### Mistake 2: Logging Sensitive Data

```go
// BAD - exposes secrets
logger.Info("API call", map[string]interface{}{
    "api_key": apiKey,  // NEVER log secrets!
    "password": pwd,
})

// GOOD - safe logging
logger.Info("API call", map[string]interface{}{
    "provider": "openai",
    "has_key": apiKey != "",  // Boolean is safe
})
```

### Mistake 3: Turning Correlation Fields into Metric Labels

```go
// BAD - explicitly creates one metric series per conversation
telemetry.Counter(
    "conversation.request",
    "conversation_id", conversationID,
)

// GOOD - preserve correlation for context-aware JSON logs and spans while
// excluding it from context-aware metric labels.
ctx, err := telemetry.WithBaggageExact(
    ctx,
    "conversation_id",
    conversationID,
    telemetry.WithMetricLabelEligibility(false),
)
if err != nil {
    // Optional correlation is fail-open.
}

logger.InfoWithContext(ctx, "Request", map[string]interface{}{
    "operation":   "get_weather",
    "status":      "success",
    "duration_ms": 125,
})
```

High-cardinality identifiers are useful structured log fields. The problem is
promoting them to metric or Loki stream labels.

### Mistake 4: Not Logging Errors Properly

```go
// BAD - loses error context
if err != nil {
    logger.Error("Failed", nil)
    return err
}

// GOOD - includes error details
if err != nil {
    logger.ErrorWithContext(ctx, "Operation failed", map[string]interface{}{
        "operation": "fetch_data",
        "error": err.Error(),
        "error_type": fmt.Sprintf("%T", err),
    })
    return err
}
```

### Mistake 5: Forgetting to Log Success

```go
// BAD - only logs failures
func (r *Agent) handleRequest(w http.ResponseWriter, req *http.Request) {
    ctx := req.Context()

    result, err := doWork()
    if err != nil {
        r.Logger.ErrorWithContext(ctx, "Failed", map[string]interface{}{"error": err.Error()})
        return
    }

    // Where's the success log?
    json.NewEncoder(w).Encode(result)
}

// GOOD - logs both success and failure
func (r *Agent) handleRequest(w http.ResponseWriter, req *http.Request) {
    ctx := req.Context()
    startTime := time.Now()

    r.Logger.InfoWithContext(ctx, "Processing request", nil)

    result, err := doWork()
    if err != nil {
        r.Logger.ErrorWithContext(ctx, "Request failed", map[string]interface{}{
            "error": err.Error(),
            "duration_ms": time.Since(startTime).Milliseconds(),
        })
        return
    }

    r.Logger.InfoWithContext(ctx, "Request completed", map[string]interface{}{
        "duration_ms": time.Since(startTime).Milliseconds(),
        "status": "success",
    })

    json.NewEncoder(w).Encode(result)
}
```

---

## 16. Quick Reference

### Environment Variables

| Variable | Values | Default |
|----------|--------|---------|
| `TRUVAG3_LOG_LEVEL` | debug, info, warn, error | info |
| `TRUVAG3_LOG_FORMAT` | json, text | json |
| `TRUVAG3_DEBUG` | true, false | false |

### Method Selection

| Situation | Method |
|-----------|--------|
| HTTP handler | `InfoWithContext(ctx, ...)` |
| Startup/shutdown | `Info(...)` |
| Background task | `Info(...)` |
| Any error | `ErrorWithContext(ctx, ...)` or `Error(...)` |

### Standard Fields

| Field | Required | Use For |
|-------|----------|---------|
| `operation` | **YES** | What action is being performed (MUST be in every log) |
| `request_id` | **YES** | Request identifier (for request-scoped logs) |
| `original_request_id` | HITL/delegation | One causal request family |
| `conversation_id` | When available | Multiple top-level turns; validated and metric-ineligible in framework flows |
| `trace_id` / `span_id` | Automatic in context-aware JSON | Log-to-trace correlation |
| `checkpoint_id` | HITL | One checkpoint |
| `error` | On errors | Error message chosen by the log owner; do not copy arbitrary external bodies, and apply explicit application sanitization when required |
| `duration_ms` | Recommended | How long it took |
| `status` | Recommended | success, error, retry |
| `method` | For HTTP | HTTP method |
| `path` | For HTTP | Request path |

### Logging Checklist

**Required (Framework Code):**
- [ ] Logger nil checks: `if logger != nil { ... }`
- [ ] `operation` field in every log entry
- [ ] `request_id` in all request-scoped logs

**Required (Application Code):**
- [ ] Using `WithContext` methods in all HTTP handlers
- [ ] `error` field for error logs (`err.Error()` only when safe; otherwise use a sanitized derivative)
- [ ] Logging both success and failure paths

**Recommended:**
- [ ] Including `duration_ms` for operations
- [ ] Using consistent field names
- [ ] Not logging sensitive data
- [ ] Using appropriate log levels
- [ ] Initializing telemetry before creating components

---

## 17. Manual Trace ID Extraction

For advanced use cases where you need direct access to trace IDs (e.g., including them in API responses or external logging systems), use `telemetry.GetTraceContext()`:

```go
import "github.com/truvaagents/truva-g3/telemetry"

func (a *MyAgent) handleRequest(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context()

    // Extract trace context for manual use
    tc := telemetry.GetTraceContext(ctx)

    // Include in response headers for client correlation
    if tc.TraceID != "" {
        w.Header().Set("X-Trace-ID", tc.TraceID)
    }

    // Or include in structured logs manually
    a.Logger.InfoWithContext(ctx, "Processing", map[string]interface{}{
        "trace_id": tc.TraceID,  // Usually automatic via WithContext
        "span_id":  tc.SpanID,
    })
}
```

> **Note**: The `WithContext` methods automatically include trace correlation. Manual extraction is only needed for special cases like response headers or external system integration.

For complete distributed tracing setup including infrastructure (Jaeger, OTEL Collector), client-side propagation, and trace visualization, see **[DISTRIBUTED_TRACING_GUIDE.md](DISTRIBUTED_TRACING_GUIDE.md)**.

## 18. Agent Skills Logging

Skills use the same application-injected `core.Logger` as orchestration and
the included backend adapters. The canonical orchestrator and included Redis
backend preset scope a component-aware logger to `framework/orchestration`.
Hosts that construct `SkillAdminHandler` or `redisprovider.SkillStore` directly
should pass an equivalently component-scoped logger.

Runtime success paths remain primarily trace/metric evidence. Bounded warning
records use operations such as `skills_pin_candidates`, `skills_activate`,
`skills_resolve_resources`, `skills_registry_resolve_candidates`,
`skills_registry_load_manifest`, `skills_registry_load_resource`, and
`skill_store`. Administrative requests use `skills_admin_<operation>` and carry
the request ID already established by the handler.

Runtime failures use the closed classifications `llm_unavailable`, `timeout`,
`integrity`, `validation`, `backend_read`, or `framework`; the operation name
remains in `operation`. Unknown external error text is redacted before it is
logged and does not become an `error_type` label.

Skill-store failure records keep `operation=skill_store`, carry the bounded
attempted action in `store_operation`, and classify the failure independently
with `error_type=store_read|store_write|unmarshal|integrity`. For example, a
failed metadata lookup uses `store_operation=list_metadata` and
`error_type=store_read`; operation names must not be placed in `error_type`.

Skill logs may contain bounded operation, boundary, phase, outcome, diagnostic
code, duration, cache result, and exact non-secret identity fields. They must
not contain instruction/resource bodies, complete packages, selector prompts or
responses, ETags, idempotency keys, Redis URLs, credentials, or raw environment
values. Backend errors pass through the shared redaction boundary before
logging. Skill names and versions are diagnostic fields, never metric labels.

---

## Summary

1. **Use the framework's Logger**, not Go's standard `log` package (except for fatal startup errors)
2. **Always use `WithContext` methods** in HTTP handlers for trace correlation
3. **Be consistent with field names** across all services
4. **Log both success and failure** with duration metrics
5. **Use the right correlation scope**: request, request family, conversation, or trace
6. **Keep `conversation_id` out of metrics and Loki stream labels** while retaining it in structured logs and spans
7. **Resume HITL through `ResumeCoordinator`** instead of rebuilding links or baggage in handlers
8. **Initialize telemetry first** to enable all three observability layers

Following these guidelines ensures your logs are useful in production, easy to search, and properly correlated across your distributed system.

---

## See Also

- **[DISTRIBUTED_TRACING_GUIDE.md](DISTRIBUTED_TRACING_GUIDE.md)** - Complete guide for distributed tracing setup, including TracingMiddleware, TracedHTTPClient, Jaeger/OTEL infrastructure, and trace visualization
- **[orchestration/hitl_interfaces.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/hitl_interfaces.go)** - HITL interfaces including `ExecutionCheckpoint` with `OriginalRequestID` field
- **[telemetry/trace_context.go](https://github.com/truvaagents/truva-g3/blob/main/telemetry/trace_context.go)** - Source for `GetTraceContext()`, `AddSpanEvent()`, `RecordSpanError()`
- **[core/config.go](https://github.com/truvaagents/truva-g3/blob/main/core/config.go)** - ProductionLogger implementation and `WithComponent()` method
- **[core/interfaces.go](https://github.com/truvaagents/truva-g3/blob/main/core/interfaces.go)** - Logger interface and `ComponentAwareLogger` interface definitions

### Bounded event-summary failures

Successful `event_summarization` logs include `summaries_shortened` and
`summary_max_bytes` when applying the separate stored-summary prose limit.
Counts describe derived text only; structured entity IDs remain exact.

The existing `event_summarization` operation distinguishes `summary_timeout`
(child deadline), `parent_cancelled`, and `llm_unavailable`. Logs keep request ID,
duration and step count; existing debug records retain the attributable request
report and failure evidence. No request ID is added as a metric label. Timeout
fallback is recorder-owned; a cancelled parent prevents fallback writes.
