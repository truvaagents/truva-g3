# TruvaG3 Tool Development Guide

This guide provides a comprehensive, step-by-step tutorial for developing tools in the TruvaG3 framework. Tools are passive components that expose capabilities to agents and can interact with external APIs to provide real-world functionality.

## Using this guide with scaffolds

Use this guide with the nearest `AGENTS.md`, framework design principles and
the specialist guides linked below. Scaffold prompts and reference examples
are supporting material; verify the specific pattern being copied against
current contracts. Complete the [before implementation checklist](#before-implementation-checklist)
before creating a tool or making a significant change to its capabilities or
execution. Review the code before live deployment or testing, and
record findings and check results in the tool's `plan.md`.

## Table of Contents

- [Before implementation checklist](#before-implementation-checklist)

1. [Understanding Tools in TruvaG3](#1-understanding-tools-in-truvag3)
2. [Project Structure](#2-project-structure)
3. [Step 1: Create the Tool Struct](#3-step-1-create-the-tool-struct)
4. [Step 2: Implement External API Client](#4-step-2-implement-external-api-client)
5. [Step 3: Register Capabilities](#5-step-3-register-capabilities)
6. [Step 4: Implement Handlers](#6-step-4-implement-handlers)
7. [Step 5: Create the Main Entry Point](#7-step-5-create-the-main-entry-point)
8. [Step 6: Add Deployment Files](#8-step-6-add-deployment-files)
9. [Testing Your Tool](#9-testing-your-tool)
10. [Best Practices](#10-best-practices)
11. [Troubleshooting](#11-troubleshooting)
12. [Advanced Telemetry](#12-advanced-telemetry)

---

## Before implementation checklist

Record decisions, applicable source sections and planned checks in `plan.md`.
Mark inapplicable items **N/A** with a reason. A checked planning item is not
evidence that the implementation works. Tools do not need an orchestrator,
agent skill bindings, an AI provider, background jobs or custom metrics merely
to satisfy this checklist.

### Decisions to record

- [ ] **Read the required guides and interface rules.** Read the nearest `AGENTS.md`, this guide,
  [Framework Design Principles](https://github.com/truvaagents/truva-g3/blob/main/FRAMEWORK_DESIGN_PRINCIPLES.md) and affected
  module `ARCHITECTURE.md` files. Consult the
  [schema](TOOL_SCHEMA_DISCOVERY_GUIDE.md),
  [distributed tracing](../observability/DISTRIBUTED_TRACING_GUIDE.md),
  [logging](../observability/LOGGING_IMPLEMENTATION_GUIDE.md),
  [metrics](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#metric-type-mapping),
  [configuration](../reference/ENVIRONMENT_VARIABLES_GUIDE.md) and
  [limits](../reference/LIMITS_CHEATSHEET.md) contracts. For tools exposing
  framework backends, also consult the owning module and
  [backend composition guide](../orchestration/ORCHESTRATION_BACKEND_PORTABILITY_GUIDE.md).
- [ ] **Define capability and result contracts.** Specify routes/methods,
  visibility, descriptions, input/output summaries and schemas. Match handler
  validation to those contracts, including request size and field bounds.
  Define HTTP status, structured error and `Retryable` semantics; distinguish
  valid empty results from unavailable or incomplete evidence. Identify whether
  each capability wraps an external API, a framework interface or local work.
- [ ] **Decide external-effect and failure behavior.** For writes, define the
  application's authorization, idempotency and retry rules, plus evidence of a
  confirmed or uncertain result. Correlation headers are not authorization.
  Set time limits for dependency calls and limits for response size, pages and retries.
  Reuse framework error classification where applicable; avoid retries that
  duplicate a side effect. Make optional-backend, cache and fallback behavior
  explicit. State the source and completeness of cached or reduced results.
- [ ] **Plan startup and shutdown.** Identify who creates and closes each client,
  transport, cache and backend connection. Set the component type and declare
  metrics before telemetry starts. Initialize telemetry before clients, and give
  helpers the configured logger before they use it. Use `core.Runnable` for
  background jobs. Test cancellation of dependency calls. Finish work before
  closing resources and flushing telemetry. Allow enough HTTP, worker and pod
  shutdown time; a timeout does not forcibly stop handlers.
- [ ] **Plan distributed tracing and correlation.** Install incoming tracing
  middleware, use traced HTTP clients for external HTTP calls, and pass
  `r.Context()` to requests and backend methods. Preserve W3C trace/baggage and
  supported caller correlation without inventing a new orchestration identity
  for a tool call. Identify expected server/client spans, error observations and
  any asynchronous links. Decide what data may enter span attributes/events.
- [ ] **Plan logging and metrics.** Use context-aware logging for requests.
  Record operation, status, error type, correlation IDs and `duration_ms` once
  when each operation ends, including failed response writes. Use a limited set
  of error categories. Keep credentials and full request/response bodies out of
  ordinary logs and spans. Call `RecordToolCall` from the handler; it is not
  automatic. Add custom metrics only for facts not already measured. Specify
  who records them, their units and labels, and how to check their exported type.
  See [Custom Metrics](#custom-metrics).
- [ ] **Resolve configuration, probes and deployment.** Reuse supported keys
  and resolvers, document precedence and validate tool-owned values. Externalize
  operational budgets while preserving documented fixed limits and zero/disable
  semantics. Align framework name, pod `app` and telemetry service identity.
  Keep liveness process-only; choose readiness based on the dependencies required
  to accept work. Expose an application-owned readiness endpoint. Use the
  example's `setup.sh` and shared helpers, check supported verbs with `help`, and
  keep the example portable. For browser clients, verify the required CORS
  methods/headers and distinguish local development from production policy.
- [ ] **Allocate the next example port.** Check the shared
  [port allocation table](https://github.com/truvaagents/truva-g3/blob/main/examples/README.md#ports) and choose the highest
  allocated example port plus one. Do not skip numbers or reuse an assigned
  port. Add the new row in the same change, and align the code default,
  `.env.example`, Dockerfiles, Kubernetes ports/probes, setup commands and README.
- [ ] **Check references and plan acceptance evidence.** Verify the current APIs
  and relevant code in chosen examples; an example can have a valid capability
  while its startup or observability needs correction. Record conflicts and
  resolutions. Map each applicable acceptance row below to its intended code
  owner and focused success/failure/cancellation checks. Reuse existing fixtures
  and helper suites; separate offline evidence from live calls and external writes.

### Evidence to collect

| Area | Acceptance evidence to plan before coding | Contract reference |
| --- | --- | --- |
| Capabilities and errors | Match advertised schemas to accepted input/output; cover malformed/oversized input, missing fields, valid empty data and unavailable dependencies. Check HTTP status and explicit retry permission together. | [Capabilities §5](#5-step-3-register-capabilities); [error handling](#error-handling); [ToolError contract](https://github.com/truvaagents/truva-g3/blob/main/core/tool_error.go) |
| External effects, when present | Verify duplicate requests and uncertain outcomes follow the chosen policy. A failed response write must not be treated as permission to repeat a completed mutation. | [Framework error principles](https://github.com/truvaagents/truva-g3/blob/main/FRAMEWORK_DESIGN_PRINCIPLES.md#error-handling-principles); [upstream error handling](#upstream-error-handling) |
| Lifecycle | Cancel active handlers/jobs and check dependency-call termination and resource cleanup order. Exercise startup failure cleanup and record drain-timeout behavior. | [Core resource management](https://github.com/truvaagents/truva-g3/blob/main/core/ARCHITECTURE.md#resource-management); [component lifecycle](https://github.com/truvaagents/truva-g3/blob/main/FRAMEWORK_DESIGN_PRINCIPLES.md#component-lifecycle-rules) |
| Distributed tracing | Exercise the incoming middleware and actual outbound client/backend path with a known trace and caller context. Check span parentage, propagated headers and failure observations; an external service need not itself support tracing. | [Tracing §§6–7](../observability/DISTRIBUTED_TRACING_GUIDE.md); [baggage contract](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#baggage-correlation-contract) |
| Logging and response delivery | Capture correlated completion logs for success, validation/upstream failure, cancellation and local write failure. Check logger injection, field names and payload exclusions; a successful local write does not prove the caller received the result. | [Logging §§2, 10–11](../observability/LOGGING_IMPLEMENTATION_GUIDE.md); [handler checklist](#handler-checklist) |
| Metrics, when enabled | Verify actual exported types, counter deltas and duration observations, including failed calls. Check one accounting owner per metric, bounded labels and units; declare custom instruments before initialization when used. Custom domain metrics may be N/A. | [Custom Metrics](#custom-metrics); [metric type mapping](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#metric-type-mapping); [RecordToolCall](https://github.com/truvaagents/truva-g3/blob/main/telemetry/unified_metrics.go) |
| Liveness and readiness | Prove liveness avoids dependency I/O. Verify the chosen readiness condition and stall any probed dependency to check the response deadline, including clients that ignore command-context cancellation. | [Deployment/probes §8](#8-step-6-add-deployment-files); [BaseTool endpoints](https://github.com/truvaagents/truva-g3/blob/main/core/tool.go) |
| Configuration and deployment | Check invalid explicit values, effective settings, secret handling, service identity and probe/drain budgets. Validate changed setup paths and browser preflight when applicable. | [Configuration](../reference/ENVIRONMENT_VARIABLES_GUIDE.md); [limits](../reference/LIMITS_CHEATSHEET.md); [examples instructions](https://github.com/truvaagents/truva-g3/blob/main/examples/AGENTS.md) |

Follow the repository's required gates for the code being changed; this checklist
does not require a new test suite for every tool. Before live deployment/testing,
review actual code against the mapped contracts and record code references,
offline results and unresolved findings in `plan.md`. After any planned live
validation, add the observed runtime evidence before claiming completion.
Explicitly mark checks not run; compilation or a successful response alone does
not establish tracing, logging, metric export or lifecycle conformance.

---

## 1. Understanding Tools in TruvaG3

### What is a Tool?

In TruvaG3, a **Tool** is a passive component that:
- Registers one or more **capabilities** that can be discovered and invoked by agents
- Cannot discover or invoke other components (this is what makes it "passive")
- Typically wraps external APIs or provides specialized functionality
- Handles HTTP requests for its registered capabilities

### Tools vs Agents

| Aspect | Tool | Agent |
|--------|------|-------|
| Discovery | Can register, cannot discover | Can both register and discover |
| Orchestration | Cannot orchestrate | Can orchestrate other components |
| Purpose | Provide specific capabilities | Coordinate and execute complex tasks |
| External APIs | Primary use case | May use tools that wrap APIs |

### Architecture Overview

```
┌─────────────────────────────────────────────────────────────┐
│                      TruvaG3 Framework                        │
│  ┌─────────────────────────────────────────────────────┐    │
│  │                    Your Tool                         │    │
│  │  ┌─────────────┐  ┌─────────────┐  ┌─────────────┐  │    │
│  │  │ Capability 1│  │ Capability 2│  │ Capability N│  │    │
│  │  └──────┬──────┘  └──────┬──────┘  └──────┬──────┘  │    │
│  │         │                │                │         │    │
│  │         └────────────────┼────────────────┘         │    │
│  │                          │                          │    │
│  │                   ┌──────▼──────┐                   │    │
│  │                   │ API Client  │                   │    │
│  │                   └──────┬──────┘                   │    │
│  └──────────────────────────┼──────────────────────────┘    │
│                             │                                │
└─────────────────────────────┼────────────────────────────────┘
                              │
                              ▼
                    ┌─────────────────┐
                    │  External API   │
                    │  (e.g., Finnhub,│
                    │   OpenWeather)  │
                    └─────────────────┘
```

---

## 2. Project Structure

A well-organized tool follows this directory structure:

```
examples/your-tool/
├── main.go              # Entry point, framework configuration
├── your_tool.go         # Tool struct, capability registration
├── handlers.go          # HTTP handlers for capabilities
├── api_client.go        # External API client implementation
├── go.mod               # Go module definition
├── go.sum               # Dependency checksums
├── .env.example         # Environment variable documentation and defaults
├── Dockerfile           # Container build instructions (standalone)
├── Dockerfile.workspace # Development container (builds from truvag3 root)
├── k8-deployment.yaml   # Kubernetes deployment manifest
├── setup.sh             # Full lifecycle: cluster, build, deploy, test, clean
└── README.md            # Tool documentation (optional)
```

### File Responsibilities

| File | Purpose |
|------|---------|
| `main.go` | Configuration validation, telemetry initialization, framework setup, graceful shutdown |
| `your_tool.go` | Tool struct definition, capability registration with InputSummary |
| `handlers.go` | Request/response handling, logging, telemetry events, error handling |
| `api_client.go` | External API communication, HTTP client configuration, response parsing |
| `.env.example` | Documents all environment variables with descriptions, defaults, and setup instructions. Copied to `.env` for local development. Used by `setup.sh` to create K8s ConfigMaps. |

---

## 3. Step 1: Create the Tool Struct

The tool struct is the foundation of your implementation. It embeds `*core.BaseTool` and holds any tool-specific dependencies.

### Basic Structure

```go
// your_tool.go
package main

import (
    "github.com/truvaagents/truva-g3/core"
    "os"
)

// YourTool wraps an external API and exposes capabilities
type YourTool struct {
    *core.BaseTool
    apiKey          string
    maxRequestBytes int64
    client          *YourAPIClient // External API client
}

// NewYourTool creates and initializes the tool
func NewYourTool(limits ToolLimits) *YourTool {
    apiKey := os.Getenv("YOUR_API_KEY")

    tool := &YourTool{
        BaseTool:        core.NewTool("your-tool"),
        apiKey:          apiKey,
        client:          NewYourAPIClient(apiKey, limits),
        maxRequestBytes: limits.RequestBytes,
    }

    // Register all capabilities
    tool.registerCapabilities()
    return tool
}
```

### Key Points

1. **Embed `*core.BaseTool`**: This provides access to:
   - `Logger` - Context-aware logging
   - `Memory` - Caching with TTL support
   - `RegisterCapability()` - Capability registration method

2. **Store API credentials**: Read from environment variables, never hardcode

3. **Initialize external client**: Create your API client in the constructor

4. **Register capabilities**: Call a dedicated method to keep code organized

---

## 4. Step 2: Implement External API Client

The API client handles all communication with external services. This separation keeps your handlers clean and makes testing easier.

> **Note:** You can either create a separate API client file (like `finnhub_client.go` in stock-market-tool) or embed HTTP calls directly in handlers (like weather-tool-v2). A separate client is recommended for complex APIs with multiple endpoints.

### Client Structure with Distributed Tracing

**RECOMMENDED:** Use `telemetry.NewTracedHTTPClientWithTransport()` to create HTTP clients that automatically propagate trace context. This creates a child span for every outgoing HTTP call, giving you end-to-end visibility in Jaeger — including calls to external APIs where you can see latency, status codes, and URLs even though the external service won't propagate the trace further.

> For comprehensive details on HTTP client tracing, including what happens under the hood and troubleshooting tips, see [DISTRIBUTED_TRACING_GUIDE.md - Section 7: Client-Side TracedHTTPClient](../observability/DISTRIBUTED_TRACING_GUIDE.md#7-implementation-client-side-tracedhttpclient).

```go
// api_client.go
package main

import (
    "context"
    "encoding/json"
    "fmt"
    "io"
    "net/http"
    "net/url"
    "time"

    "github.com/truvaagents/truva-g3/telemetry"
)

// YourAPIClient handles communication with the external API
type YourAPIClient struct {
    apiKey           string
    baseURL          string
    httpClient       *http.Client
    maxResponseBytes int64
}

// NewYourAPIClient creates a configured API client with distributed tracing
func NewYourAPIClient(apiKey string, limits ToolLimits) *YourAPIClient {
    // Use telemetry.NewTracedHTTPClientWithTransport for automatic trace propagation
    // This creates a child span for every outgoing HTTP call, providing visibility
    // into external API latency, status codes, and URLs in Jaeger
    tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
        MaxIdleConns:        100,
        MaxIdleConnsPerHost: 10,
        IdleConnTimeout:     90 * time.Second,
    })
    tracedClient.Timeout = limits.UpstreamTimeout

    return &YourAPIClient{
        apiKey:           apiKey,
        baseURL:          "https://api.example.com",
        httpClient:       tracedClient,
        maxResponseBytes: limits.ResponseBytes,
    }
}
```

### Alternative: Simple Traced Client

For simpler use cases, use `telemetry.NewTracedHTTPClient(nil)`:

```go
// Simple form - uses default transport settings
httpClient := telemetry.NewTracedHTTPClient(nil)
```

### API Request Method

```go
// GetData fetches data from the external API
func (c *YourAPIClient) GetData(ctx context.Context, param string) (*APIResponse, error) {
    endpoint, err := url.Parse(c.baseURL + "/endpoint")
    if err != nil {
        return nil, fmt.Errorf("invalid upstream endpoint")
    }
    query := endpoint.Query()
    query.Set("param", param)
    endpoint.RawQuery = query.Encode()

    req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
    if err != nil {
        return nil, fmt.Errorf("create upstream request: %w", err)
    }
    // Use the upstream's documented authentication scheme. This example
    // uses a header so credentials never enter a traced URL.
    req.Header.Set("Authorization", "Bearer "+c.apiKey)
    req.Header.Set("Accept", "application/json")

    resp, err := c.httpClient.Do(req)
    if err != nil {
        return nil, fmt.Errorf("upstream transport: %w", err)
    }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        // ClassifyUpstreamError recognizes this status form. Do not copy the
        // upstream body into an error: it may contain credentials or user data.
        return nil, fmt.Errorf("upstream status %d", resp.StatusCode)
    }
    body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
    if err != nil {
        return nil, fmt.Errorf("read upstream response: %w", err)
    }
    if int64(len(body)) > c.maxResponseBytes {
        return nil, fmt.Errorf("upstream response exceeds configured byte limit")
    }
    var result APIResponse
    if err := json.Unmarshal(body, &result); err != nil {
        return nil, fmt.Errorf("invalid upstream JSON")
    }

    return &result, nil
}
```

`ToolLimits` is loaded in [Step 5](#7-step-5-create-the-main-entry-point).
This single-result API has no pagination. For a paginated API, also bound the
page count and aggregate bytes, and report whether results are complete.
Log safe failure categories rather than raw errors, URLs or response bodies;
see the [logging disclosure contract](../observability/LOGGING_IMPLEMENTATION_GUIDE.md#logging-checklist-for-new-code).

### Response Structs

```go
// APIResponse represents the external API response
type APIResponse struct {
    Data      string  `json:"data"`
    Timestamp int64   `json:"timestamp"`
    // Add fields matching the external API response
}
```

### Best Practices for API Clients

1. **Always use context**: Pass `context.Context` to support cancellation and tracing
2. **Configure timeouts**: Set appropriate timeouts on the HTTP client
3. **Handle errors gracefully**: Wrap errors with context using `fmt.Errorf("...: %w", err)`
4. **Close response bodies**: Always `defer resp.Body.Close()` after checking for errors
5. **Check status codes**: Don't assume success - verify the HTTP status

---

## 5. Step 3: Register Capabilities

Capabilities define what your tool can do. Each capability has a name, description, handler, and schema information for AI payload generation.

### Understanding the 3-Phase AI Payload Generation

TruvaG3 uses a progressive enhancement approach for AI to generate correct payloads:

| Phase | Mechanism | What it provides | When to Use |
|-------|-----------|----------|-------------|
| Phase 1 | Description only | Natural-language guidance | Simplest capabilities |
| Phase 2 | Field hints (InputSummary) | Field names, types and examples | **Recommended for most tools** |
| Phase 3 | Full JSON Schema validation | Machine-checkable structure | Complex nested structures |

**Start with `InputSummary` for field guidance; add JSON Schema for structural validation.** Neither establishes semantic correctness or a guaranteed accuracy rate.

### Capability Registration with InputSummary

```go
// your_tool.go (continued)
func (t *YourTool) registerCapabilities() {
    // Capability with required fields only
    t.RegisterCapability(core.Capability{
        Name:        "get_data",
        Description: "Retrieves data for a given identifier. Required: id (unique identifier string).",
        InputTypes:  []string{"json"},
        OutputTypes: []string{"json"},
        Handler:     t.handleGetData,

        // Phase 2: Field hints for AI payload generation
        InputSummary: &core.SchemaSummary{
            RequiredFields: []core.FieldHint{
                {
                    Name:        "id",
                    Type:        "string",
                    Example:     "abc123",
                    Description: "Unique identifier for the resource",
                },
            },
        },
    })

}
```

For a search capability, implement `handleSearchData` and then add this
registration inside `registerCapabilities`. Its advertised limits must match
the handler's validation:

```go
// Capability with required and optional fields
t.RegisterCapability(core.Capability{
    Name:        "search_data",
    Description: "Searches for data matching criteria. Required: query (search term). Optional: limit (max results, default 10), from_date and to_date (YYYY-MM-DD format).",
    InputTypes:  []string{"json"},
    OutputTypes: []string{"json"},
    Handler:     t.handleSearchData,

    InputSummary: &core.SchemaSummary{
        RequiredFields: []core.FieldHint{
            {
                Name:        "query",
                Type:        "string",
                Example:     "technology",
                Description: "Search query term",
            },
        },
        OptionalFields: []core.FieldHint{
            {
                Name:        "limit",
                Type:        "integer",
                Example:     "10",
                Description: "Maximum number of results to return",
            },
            {
                Name:        "from_date",
                Type:        "string",
                Example:     "2024-01-01",
                Description: "Start date in YYYY-MM-DD format",
            },
            {
                Name:        "to_date",
                Type:        "string",
                Example:     "2024-01-31",
                Description: "End date in YYYY-MM-DD format",
            },
        },
    },
})
```

### InputSummary Components

```go
// From core module - reference structure
type SchemaSummary struct {
    RequiredFields []FieldHint `json:"required_fields,omitempty"`
    OptionalFields []FieldHint `json:"optional_fields,omitempty"`
}

type FieldHint struct {
    Name        string `json:"name"`        // Field name in JSON
    Type        string `json:"type"`        // string, integer, number, boolean, array, object
    Example     string `json:"example"`     // Example value (always as string)
    Description string `json:"description"` // What this field does
}
```

### OutputSummary — Declaring What Your Tool Returns

While `InputSummary` tells the orchestrator what fields your tool **accepts**, `OutputSummary` tells it what fields your tool **returns**. This enables the orchestrator to:

1. **Validate template references** — When a DAG plan references `{{step-1.response.data.analysis}}`, the orchestrator checks that `analysis` is a declared output field of the producing step's capability. Hallucinated field names are caught before execution.
2. **Render return fields in LLM prompts** — `FormatForLLM()` emits one compact `Return Fields: name:type, ...` line when fields exist, including when no top-level return type is set. Field descriptions and examples remain in catalog/API metadata; the built-in planner view does not render them. A `Returns: type - description` line is emitted only when the top-level return type exists. Display delimiters/control characters in field names/types are quoted without changing stored schema values.

```go
// Capability with both InputSummary and OutputSummary
t.RegisterCapability(core.Capability{
    Name:        "query_metrics",
    Description: "Executes an instant PromQL query against Prometheus.",
    InputTypes:  []string{"json"},
    OutputTypes: []string{"json"},
    Handler:     t.handleQueryMetrics,

    InputSummary: &core.SchemaSummary{
        RequiredFields: []core.FieldHint{
            {Name: "query", Type: "string", Example: "up",
                Description: "PromQL expression"},
        },
    },

    // Declare what this capability returns
    OutputSummary: &core.SchemaSummary{
        RequiredFields: []core.FieldHint{
            {Name: "query", Type: "string", Description: "The PromQL query that was executed"},
            {Name: "result_type", Type: "string", Description: "Result type: vector, scalar, string, or matrix"},
            {Name: "samples", Type: "array", Description: "List of metric samples with labels, timestamp, and value"},
            {Name: "source", Type: "string", Description: "Data source identifier"},
        },
        OptionalFields: []core.FieldHint{
            {Name: "warnings", Type: "array", Description: "Prometheus query warnings"},
        },
    },
})
```

**Guidelines for OutputSummary:**

| Guideline | Details |
|-----------|---------|
| **Match your response struct** | Field names must exactly match the JSON tags in your response struct |
| **Required vs Optional** | Required = always present in every response. Optional = conditionally present (use `omitempty` fields) |
| **Use `Example` for numeric types** | Documents value ranges in metadata/API (e.g., `Example: "0"` for exit codes). The built-in compact planner catalog omits example values; put essential semantics in the capability/input description or explicit agent guidance. |
| **Top-level fields only** | Declare the top-level JSON keys. Nested object structures are not yet validated |
| **No available output fields = field-check passthrough** | Validation uses catalog `Returns.Fields`, which may come from the HTTP catalog or `OutputSummary` enrichment. Omitting `OutputSummary` does not disable existing catalog fields. Only when no usable fields are available is the field-name check skipped; known-step and dependency validation still apply. |

### Writing Effective Descriptions

The capability description serves two critical purposes:
1. **Tool Selection** - Helps the LLM choose the right capability for a user query
2. **Payload Generation** - Guides the LLM to generate correct JSON payloads

#### The Description Formula

A well-structured description follows this pattern:

```
[WHAT it does] + [WHEN to use it] + [WHAT it returns] + [Required fields] + [Optional fields]
```

#### Description Guidelines

| Element | Purpose | Example |
|---------|---------|---------|
| **WHAT it does** | Core functionality | "Searches the web for general information" |
| **WHEN to use** | Differentiates from other capabilities | "when no specialized tool exists" |
| **Use cases** | Helps LLM match user queries | "Use for: destination recommendations, product comparisons" |
| **WHAT it returns** | Sets expectations | "Returns: titles, snippets, URLs with relevance scores" |
| **Required fields** | Must-have inputs | "Required: query (search terms)" |
| **Optional fields** | With defaults | "Optional: max_results (1-10, default 5)" |

#### Good vs Bad Descriptions

**Good Description (for LLM selection):**
```go
Description: "Searches the web for general information when no specialized tool exists. " +
             "Use for: destination recommendations, product comparisons, how-to guides, current events. " +
             "Returns: titles, snippets, URLs with relevance scores. " +
             "Required: query (search terms). Optional: max_results (1-10, default 5)."
```

**Why it works:**
- **WHEN to use**: "when no specialized tool exists" helps LLM decide between this and specialized tools
- **Use cases**: Lists concrete query types the capability handles
- **Returns**: Sets expectations about output format
- **Fields**: Clear required/optional with defaults

**Bad Description:**
```go
Description: "Gets stock data"
```

**Why it fails:**
- Too vague about what data is returned
- Doesn't explain when to use this vs other capabilities
- No field information for payload generation

#### Special Case: Pipeline/Utility Capabilities

Some capabilities are designed to be used AFTER other tools in orchestration pipelines. Make this explicit:

```go
Description: "Extracts named entities and fields from unstructured text using AI. " +
             "Use AFTER web_search or other tools to parse their output into structured JSON. " +
             "Example: extract destination names from search results to pass to weather tool. " +
             "Required: content (text to parse), extract_fields (field names like 'destination_names')."
```

**Key elements for pipeline capabilities:**
- "Use AFTER [tool]" - Indicates sequencing
- Concrete example showing the pipeline flow
- What it transforms (unstructured text → structured JSON)

#### Capability Selection in Practice

When an LLM receives a user query like "Find beach destinations and their weather", it evaluates all available capabilities. Your descriptions should help it:

1. **Match query intent** → "destination recommendations" matches user query
2. **Understand sequencing** → web_search first, then extract, then weather tool
3. **Know what's returned** → Helps plan subsequent steps

```
User Query: "Find beach destinations and their weather"

LLM sees capabilities:
├── web_search: "...destination recommendations...Returns: titles, snippets, URLs..."
│   → MATCH: "beach destinations"
├── extract_structured_data: "...Use AFTER web_search...extract destination names..."
│   → MATCH: Need to extract destination names for weather lookup
├── weather.current_weather: "Gets current weather...Required: location..."
│   → MATCH: Need weather for each destination
└── stock.stock_quote: "Gets stock price..."
    → NO MATCH: Not relevant to query
```

#### Tiered Selection and the `Summary` Field

In deployments with 20+ tools, the orchestrator uses **tiered selection** — an LLM call that receives only lightweight summaries (not full descriptions or schemas) to decide which tools are relevant. This means the quality and conciseness of your summary directly affects whether your tool gets selected.

**How summaries are derived:** Each capability has an optional `Summary` field. If set, it's used as-is. If not, `GetSummary()` auto-extracts the **first 2 sentences** of `Description`. No character-limit truncation is applied — but only those first 2 sentences reach the selection LLM.

```go
// Option A: Let the framework auto-extract from Description.
// The first 2 sentences MUST convey what the capability does.
Description: "Converts between currencies using live exchange rates. " +
             "Supports 150+ currencies including crypto. " +
             "Required: from_currency, to_currency, amount."
// Summary sent to selection LLM: "Converts between currencies using live exchange rates. Supports 150+ currencies including crypto."

// Option B: Set an explicit Summary for precise control.
Summary: "Converts between currencies using live exchange rates for 150+ currencies including crypto.",
Description: "Converts between currencies using live exchange rates. " +
             "Supports 150+ currencies including crypto. " +
             "Required: from_currency (ISO 4217 code), to_currency (ISO 4217 code), amount (number)."
```

**Practical guidance:**
- **Front-load your descriptions** — put the most distinctive information in the first 2 sentences since that's what the selection LLM sees.
- **Set explicit `Summary`** when the auto-extracted sentences don't capture the key differentiator (e.g., when the first sentence is generic).
- Keep summaries concise but specific enough to distinguish your capability from similar ones in the catalog.
- **Verify your summaries after writing descriptions.** The `extractFirstSentences` function in `orchestration/catalog.go` splits on `.`, `!`, or `?` characters. After writing a description, mentally extract the first 2 sentences and ask: "Would an LLM choose this capability over similar ones based on these sentences alone?" If not, either reword the first 2 sentences or set an explicit `Summary`.

---

## 6. Step 4: Implement Handlers

Handlers process incoming requests, call the external API, and return responses. They must include proper logging and telemetry for observability.

### Request/Response Types

```go
// handlers.go
package main

// Request types - match your InputSummary definitions
type GetDataRequest struct {
    ID string `json:"id"`
}

type SearchDataRequest struct {
    Query    string `json:"query"`
    Limit    int    `json:"limit,omitempty"`
    FromDate string `json:"from_date,omitempty"`
    ToDate   string `json:"to_date,omitempty"`
}

// Response types - what your capability returns
// These field names must match your OutputSummary declarations
type GetDataResponse struct {
    ID        string `json:"id"`
    Data      string `json:"data"`
    Timestamp int64  `json:"timestamp"`
    Source    string `json:"source"`
}
```

> **Tip:** Your response struct's JSON tags are the source of truth for `OutputSummary` field names. When you add or rename a response field, update your `OutputSummary` to match.

### Handler Implementation Pattern

```go
// handlers.go
package main

import (
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "strings"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
    "go.opentelemetry.io/otel/attribute"
)

func (t *YourTool) handleGetData(w http.ResponseWriter, r *http.Request) {
    ctx, started := r.Context(), time.Now()
    requestID := telemetry.GetBaggage(ctx)["request_id"]
    if requestID == "" {
        requestID = r.Header.Get("X-TruvaG3-Request-ID")
    }
    status, errorType := "error", ""
    defer func() {
        if ctx.Err() != nil && status != "success" {
            errorType = "cancelled"
        }
        duration := time.Since(started).Milliseconds()
        telemetry.RecordToolCall("your-tool", "get_data", float64(duration), status)
        fields := map[string]interface{}{
            "operation": "get_data", "request_id": requestID,
            "status": status, "duration_ms": duration,
        }
        if errorType != "" {
            fields["error_type"] = errorType
            fields["error"] = errorType // Bounded classification, never raw payloads.
            telemetry.RecordSpanError(ctx, fmt.Errorf("%s", errorType))
            if errorType == "invalid_request" || errorType == "cancelled" {
                t.Logger.WarnWithContext(ctx, "get_data rejected", fields)
            } else {
                t.Logger.ErrorWithContext(ctx, "get_data failed", fields)
            }
        } else {
            t.Logger.InfoWithContext(ctx, "get_data completed", fields)
        }
    }()

    // One response writer observes local delivery errors on every path.
    send := func(code int, response core.ToolResponse) {
        w.Header().Set("Content-Type", "application/json")
        w.WriteHeader(code)
        if err := json.NewEncoder(w).Encode(response); err != nil {
            errorType = "response_write"
            return // Headers may be committed; never send a second response.
        }
        if response.Success {
            status = "success"
        }
    }
    failInput := func(code int, message string) {
        errorType = "invalid_request"
        send(code, core.ToolResponse{Success: false, Error: &core.ToolError{
            Code: "INVALID_REQUEST", Message: message,
            Category: core.CategoryInputError, Retryable: false,
        }})
    }

    if r.Method != http.MethodPost {
        w.Header().Set("Allow", http.MethodPost)
        failInput(http.StatusMethodNotAllowed, "Only POST supported")
        return
    }
    telemetry.AddSpanEvent(ctx, "request_received",
        attribute.String("operation", "get_data"),
        attribute.String("request_id", requestID))
    r.Body = http.MaxBytesReader(w, r.Body, t.maxRequestBytes)
    body, err := io.ReadAll(r.Body)
    if err != nil {
        var tooLarge *http.MaxBytesError
        if errors.As(err, &tooLarge) {
            failInput(http.StatusRequestEntityTooLarge, "Request exceeds byte limit")
        } else {
            failInput(http.StatusBadRequest, "Cannot read request")
        }
        return
    }
    var req GetDataRequest
    if err := json.Unmarshal(body, &req); err != nil {
        failInput(http.StatusBadRequest, "Invalid JSON request")
        return
    }
    req.ID = strings.TrimSpace(req.ID)
    if req.ID == "" {
        failInput(http.StatusBadRequest, "ID is required")
        return
    }

    telemetry.AddSpanEvent(ctx, "calling_external_api",
        attribute.String("request_id", requestID))
    data, err := t.client.GetData(ctx, req.ID)
    if err != nil || data == nil {
        if err == nil {
            err = fmt.Errorf("upstream returned no data")
        }
        info := core.ClassifyUpstreamError(err)
        errorType = "upstream_error"
        send(info.HTTPStatus, core.ToolResponse{Success: false, Error: &core.ToolError{
            Code: info.Code, Message: "Upstream data request failed",
            Category: info.Category, Retryable: info.Retryable,
        }})
        return
    }
    send(http.StatusOK, core.ToolResponse{Success: true, Data: GetDataResponse{
        ID: req.ID, Data: data.Data, Timestamp: data.Timestamp, Source: "External API",
    }})
}
```

> **CRITICAL: Always call `rw.WriteHeader(status)` before encoding error responses.**
>
> If you omit `WriteHeader()`, Go defaults to HTTP 200. The orchestrator determines step
> success **solely from the HTTP status code** — it does not parse the response body for
> `"success": false`. This means a tool that returns HTTP 200 with
> `core.ToolResponse{Success: false, Error: ...}` will be treated as a **successful step**,
> breaking error routing (resilience retries, LLM error analysis) and causing the DAG
> visualization to show failed steps as green/completed.
>
> Use a shared response writer (such as `send` above) or `core.HTTPStatusForCategory()` to set
> the correct HTTP status code. See [core/tool_error.go](https://github.com/truvaagents/truva-g3/blob/main/core/tool_error.go) for the
> category-to-status mapping (e.g., `CategoryServiceError` → 503).

### Handler Checklist

Use this while implementing the contracts recorded in the
[before implementation checklist](#before-implementation-checklist).

`BaseTool` servers capture the incoming caller's request/step/root headers
automatically in the separate `core.IncomingCall` slot. A custom HTTP server
can compose `core.IncomingCallMiddleware(logger)` explicitly. Inspect it with
`core.IncomingCallFromContext` when caller correlation is needed; this does not
start an orchestration execution or authenticate the caller. Invalid optional
envelopes emit a bounded warning and leave application processing available.
Legacy `ExtractRequestContext` remains an explicit current-context helper for
non-orchestrating handlers that intentionally record under the invoking request.

For each applicable handler:

- [ ] Derive work from `r.Context()` and record start time. Preserve trace,
  baggage and supported caller identity through dependency calls; do not replace
  the request context with `context.Background()`.
- [ ] Obtain the invoking request ID from baggage, with the supported header
  fallback when needed. Keep correlation separate from authorization.
- [ ] Use the configured logger's context-aware methods, with nil guards where
  logging is optional. Include `operation` and available `request_id`; log only
  approved, non-secret metadata, not every validated request field.
- [ ] Enforce the advertised method, input schema and request/field limits.
  Handle malformed JSON and validation failures before calling dependencies.
- [ ] Pass context and bounded budgets to external HTTP or backend calls.
  Use the traced HTTP client for HTTP calls and close response bodies. Add
  domain events only where they explain work beyond existing HTTP spans.
- [ ] Classify upstream failures using the original error before applying the
  application's observation/response disclosure policy. For external HTTP
  errors use `ClassifyUpstreamError` with a compatible status-bearing error;
  for interface-backed tools use their documented error mapping. Set the
  correct HTTP status and structured error before encoding the response.
- [ ] Set retry permission deliberately for the identified condition and its
  side effects. Do not turn every failure into a retryable 5xx response.
- [ ] Record safe failure details on spans and logs with bounded `error_type`.
  Distinguish invalid input, dependency failure, timeout and cancellation;
  redact or omit sensitive text where the error is handled. Do not assume the
  framework removes sensitive data automatically.
- [ ] Set JSON content type and return the documented success shape
  (`core.ToolResponse` is the standard envelope). Report optional-backend or
  fallback limitations when they change the meaning of the result.
- [ ] Observe encode/write errors on success and error responses; observe flush
  errors if streaming. Once a response is partially written, record the failure
  without trying to replace it with another HTTP status. Keep any confirmed
  external effect separate from response delivery failure.
- [ ] Record terminal `operation`, `status`, `duration_ms` and available
  `request_id` on every exit path. Record local delivery success only after the
  write succeeds; this does not guarantee receipt by the caller.
- [ ] Account for each call once through `telemetry.RecordToolCall`, including
  early failures, at one owning handler/wrapper. Add only the chosen custom
  outcome/domain metrics, with fixed labels and verified instrument names.
  Keep request, trace, session and resource IDs out of metric labels.

Step 4 centralizes completion logging, tool-call metrics and response-write
observation. Adapt its limits and retry mapping to your capability. The
[dependency-advisory tool's handler](https://github.com/truvaagents/truva-g3/blob/main/examples/dependency-advisory-tool/handlers.go)
is another reference for deferred call accounting; inspect the relevant path
before reusing it.

> **Want More?** For advanced telemetry features including custom metrics (Counter, Histogram, Gauge), log-trace correlation via `GetTraceContext()`, span enrichment with `SetSpanAttributes()`, and unified metrics, see [Section 12: Advanced Telemetry](#12-advanced-telemetry).

### Logging Guidelines

Use the appropriate log level:

| Level | When to Use | Example |
|-------|-------------|---------|
| `Debug` | Detailed debugging info | "Cache key generated: data:abc123" |
| `Info` | Normal operations | "Processing request", "Request completed" |
| `Warn` | Recoverable issues | "API failed, using fallback" |
| `Error` | Errors requiring attention | "Failed to decode request" |

Always use the `WithContext` variants for trace correlation:

```go
// Good - includes trace context
t.Logger.InfoWithContext(ctx, "Processing request", map[string]interface{}{
    "operation": "get_data",
    "id":        req.ID,
})

// Bad - loses trace correlation
t.Logger.Info("Processing request", map[string]interface{}{
    "operation": "get_data",
    "id":        req.ID,
})
```

### Standard Log Fields

Use consistent field names across your tool. The `operation` field is **required** in every log entry:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `operation` | string | **Yes** | The capability/operation name (e.g., "get_data") |
| `request_id` | string | In handlers | Upstream request ID for correlation |
| `status` | string | Completion logs | "success", "failure", "partial" |
| `error` | string | Error logs | Error message if applicable |
| `error_type` | string | Error logs | Category: "validation_error", "api_error", "decode_error" |
| `duration_ms` | int64 | Completion logs | Total handler duration from request received to response sent |
| `api_latency` | string | HTTP API calls only | External HTTP API call duration (e.g., `"537.2ms"`). **Not used** for tools backed by Go interfaces (e.g., Redis clients, framework interfaces) — only for tools that make outbound HTTP requests to external services. Track separately from `duration_ms` with a dedicated `apiStartTime`. |

> **Reference:** For complete logging standards including startup logging and the mixed logging problem, see [LOGGING_IMPLEMENTATION_GUIDE.md](../observability/LOGGING_IMPLEMENTATION_GUIDE.md).

---

## 7. Step 5: Create the Main Entry Point

The main.go file handles configuration, initialization, and graceful shutdown.

### Complete Main Implementation

```go
// main.go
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
        // run has already executed its deferred cleanup.
        log.Fatalf("Tool failed: %v", err)
    }
}

func run() error {
    // 1. Validate application limits and resolve shared Redis configuration.
    limits, err := loadToolLimits()
    if err != nil {
        return err
    }
    if os.Getenv("YOUR_API_KEY") == "" {
        return fmt.Errorf("YOUR_API_KEY is required")
    }
    port, err := positiveIntEnv("PORT", 8080)
    if err != nil || port > 65535 {
        return fmt.Errorf("PORT must be an integer from 1 to 65535")
    }
    redisResolution, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
    if err != nil {
        return fmt.Errorf("resolve Redis topology: %w", err)
    }

    // 2. Set identity, then initialize telemetry before creating clients.
    core.SetCurrentComponentType(core.ComponentTypeTool)
    if err := initTelemetry("your-tool"); err != nil {
        return fmt.Errorf("initialize telemetry: %w", err)
    }
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        if err := telemetry.Shutdown(ctx); err != nil {
            log.Printf("Warning: Telemetry shutdown error: %v", err)
        }
    }()

    // 3. Create dependencies after telemetry is ready.
    tool := NewYourTool(limits)
    defer tool.client.httpClient.CloseIdleConnections()

    // 4. Create the framework with options
    framework, err := core.NewFramework(tool,
        // Core configuration
        core.WithName("your-tool"),
        core.WithPort(port),
        core.WithNamespace(os.Getenv("NAMESPACE")),

        // Discovery configuration (tools can register but not discover)
        core.WithRedisConnection(redisResolution),
        core.WithDiscovery(true, "redis"),

        // Local browser-facing development; restrict production CORS separately.
        core.WithCORSDefaults(),

        // Development mode from environment
        core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),

        // Distributed tracing middleware for context propagation
        core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("your-tool",
            &telemetry.TracingMiddlewareConfig{ExcludedPaths: []string{
                "/health", "/ready", "/live", "/metrics", "/api/capabilities",
            }})),
    )
    if err != nil {
        return fmt.Errorf("create framework: %w", err)
    }

    // 5. Use the configured logger after framework construction.
    tool.Logger.Info("Your Tool Service starting", map[string]interface{}{
        "operation": "tool_start", "port": port,
    })

    // 6. Set up graceful shutdown
    ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer cancel()

    // 7. Run the framework (blocking call)
    if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
        return fmt.Errorf("run framework: %w", err)
    }
    // Built-in HTTP draining is joined here. Deferred dependency/telemetry
    // cleanup now runs; do not os.Exit from a separate shutdown goroutine.
    return nil
}

// Tool-owned limits; these keys belong to this tutorial, not framework config.
type ToolLimits struct {
    RequestBytes, ResponseBytes int64
    UpstreamTimeout             time.Duration
}

func loadToolLimits() (ToolLimits, error) {
    requestBytes, err := positiveIntEnv("TRUVAG3_YOUR_TOOL_REQUEST_BYTES", 64<<10)
    if err != nil {
        return ToolLimits{}, err
    }
    responseBytes, err := positiveIntEnv("TRUVAG3_YOUR_TOOL_RESPONSE_BYTES", 1<<20)
    if err != nil {
        return ToolLimits{}, err
    }
    timeout := 30 * time.Second
    if value, set := os.LookupEnv("TRUVAG3_YOUR_TOOL_UPSTREAM_TIMEOUT"); set {
        timeout, err = time.ParseDuration(value)
        if err != nil || timeout <= 0 {
            return ToolLimits{}, fmt.Errorf("TRUVAG3_YOUR_TOOL_UPSTREAM_TIMEOUT must be a positive duration")
        }
    }
    return ToolLimits{int64(requestBytes), int64(responseBytes), timeout}, nil
}

func positiveIntEnv(key string, fallback int) (int, error) {
    value, set := os.LookupEnv(key)
    if !set {
        return fallback, nil
    }
    n, err := strconv.Atoi(value)
    if err != nil || n <= 0 {
        return 0, fmt.Errorf("%s must be a positive integer", key)
    }
    return n, nil
}

// initTelemetry sets up telemetry based on environment
func initTelemetry(serviceName string) error {
    // Determine environment profile
    env := os.Getenv("APP_ENV")
    if env == "" {
        env = "development"
    }

    var profile telemetry.Profile
    switch env {
    case "production", "prod":
        profile = telemetry.ProfileProduction
    case "staging", "stage", "qa":
        profile = telemetry.ProfileStaging
    default:
        profile = telemetry.ProfileDevelopment
    }

    // Create config from profile
    config := telemetry.UseProfile(profile)
    config.ServiceName = serviceName

    // Override endpoint from environment if set
    if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
        config.Endpoint = endpoint
    }

    // Initialize telemetry
    if err := telemetry.Initialize(config); err != nil {
        return err
    }

    // Enable framework integration so core components (redis_registry,
    // discovery) emit metrics. Must be called AFTER Initialize().
    telemetry.EnableFrameworkIntegration(nil)

    return nil
}
```

Copy the tool-owned defaults into your `.env.example` so developers can tune
budgets without editing code. The loader rejects empty or malformed values, zero
and negative numbers. These are tutorial/application settings, not built-in
framework keys.

```dotenv
TRUVAG3_YOUR_TOOL_REQUEST_BYTES=65536
TRUVAG3_YOUR_TOOL_RESPONSE_BYTES=1048576
TRUVAG3_YOUR_TOOL_UPSTREAM_TIMEOUT=30s
```

### Framework Options Reference

| Option | Purpose | Example |
|--------|---------|---------|
| `WithName(name)` | Service name for registration | `WithName("stock-service")` |
| `WithPort(port)` | HTTP server port (int) | `WithPort(8080)` |
| `WithNamespace(ns)` | Namespace for multi-tenant setups | `WithNamespace(os.Getenv("NAMESPACE"))` |
| `WithRedisURL(url)` | Redis connection for discovery | `WithRedisURL("redis://localhost:6379")` |
| `WithDiscovery(enable, type)` | Enable capability discovery | `WithDiscovery(true, "redis")` |
| `WithCORSDefaults()` | Permissive CORS for local browser-facing development | `WithCORSDefaults()` |
| `WithDevelopmentMode(bool)` | Enable development mode | `WithDevelopmentMode(true)` |
| `WithMiddleware(mw)` | Add HTTP middleware | `WithMiddleware(telemetry.TracingMiddleware("svc"))` |

`WithCORS` sets origins and credentials only; it does not expand the default
allowed methods/headers. `WithCORSDefaults` supplies the local example's browser
defaults. For production, configure explicit origins, methods and headers needed
by the caller. Verify preflight against that policy. See
[core/config.go](https://github.com/truvaagents/truva-g3/blob/main/core/config.go) for the actual option behavior.

The main example creates a simple tool before telemetry because `NewTool` sets
the component type. If a constructor captures the telemetry provider or emits
metrics, first call `core.SetCurrentComponentType(core.ComponentTypeTool)`,
initialize telemetry, then construct those dependencies. When using
`DeclareMetrics`, declare in package `init()` before initialization. The logger
starts as `NoOpLogger`: create helpers that capture it after `NewFramework`, or
explicitly update their logger. A telemetry initialization warning is degraded
operation, not evidence that export is working; record the chosen failure policy.

---

## 8. Step 6: Add Deployment Files

### go.mod

Use Go **1.27.5 or newer** for workspace and standalone builds.

Pin published versions of `core` and `telemetry` in the tool module so that the tool also builds outside the repository.

```gomod
module github.com/truvaagents/truva-g3/examples/your-tool

go 1.27.5

require (
    github.com/truvaagents/truva-g3/core v0.7.1
    github.com/truvaagents/truva-g3/telemetry v0.7.1
    go.opentelemetry.io/otel v1.47.0
)
```

After adding the tool imports, verify the published dependencies from the
new tool module.

```bash
GOWORK=off go mod tidy
GOWORK=off go list -m github.com/truvaagents/truva-g3/core
GOWORK=off go build -mod=readonly ./...
```

With the pins above, the second command should show `v0.7.1`. A copied
example may use a different version. Commit the resulting `go.mod` and
`go.sum`. Use a local Go workspace when developing against framework sources.
The workspace image below selects the copied modules during its build.

### Dockerfile (standalone)

For publishing to a container registry. Copies the tool directory only — no local module references.

```dockerfile
FROM golang:1.27.5-alpine AS builder

RUN apk add --no-cache git make gcc musl-dev ca-certificates

WORKDIR /app

COPY go.mod go.sum ./
COPY *.go ./

# Configure Go to fetch from GitHub and ignore workspace
ENV GOWORK=off
ENV CGO_ENABLED=0
ENV GOOS=linux
ENV GONOSUMDB=github.com/truvaagents/truva-g3/*

RUN go mod download && go mod verify

RUN go build -a -installsuffix cgo \
    -ldflags '-w -s -extldflags "-static"' \
    -o your-tool .

FROM alpine:latest
RUN apk --no-cache add ca-certificates tzdata

WORKDIR /app
RUN addgroup -g 1001 -S appgroup && \
    adduser -u 1001 -S appuser -G appgroup

COPY --from=builder /app/your-tool .
RUN chown appuser:appgroup /app/your-tool
USER appuser

ENV PORT=8080
EXPOSE ${PORT}
ENTRYPOINT ["./your-tool"]
```

### Dockerfile.workspace (for development)

Builds from the repository root with local `core/` and `telemetry/` modules.
Let `setup.sh` select the runtime, build context and Kind image-loading steps.

```bash
# From examples/your-tool, after cluster setup:
./setup.sh help
./setup.sh rebuild
```

```dockerfile
# Workspace Dockerfile for your-tool
# Selected by setup.sh for a workspace build; build context is the repository root.

FROM golang:1.27.5-alpine AS builder

RUN apk add --no-cache git make gcc musl-dev ca-certificates

WORKDIR /app

# Copy the local modules used by this workspace build
COPY core/ ./core/
COPY telemetry/ ./telemetry/

# Copy the tool
COPY examples/your-tool/ ./examples/your-tool/

WORKDIR /app/examples/your-tool

# Configure Go build
ENV GOWORK=off
ENV CGO_ENABLED=0
ENV GOOS=linux
ENV GONOSUMDB=github.com/truvaagents/truva-g3/*

# Select local sources only inside the workspace image.
RUN go mod edit -replace=github.com/truvaagents/truva-g3/core=/app/core \
    -replace=github.com/truvaagents/truva-g3/telemetry=/app/telemetry
RUN go mod tidy && go mod download

# Build the binary with optimizations
ARG TARGETARCH=arm64
RUN go build -a -installsuffix cgo \
    -ldflags '-w -s -extldflags "-static"' \
    -o your-tool .

FROM alpine:latest
RUN apk --no-cache add ca-certificates tzdata

WORKDIR /app
RUN addgroup -g 1001 -S appgroup && \
    adduser -u 1001 -S appuser -G appgroup

COPY --from=builder /app/examples/your-tool/your-tool .
RUN chown appuser:appgroup /app/your-tool && \
    chmod +x /app/your-tool
USER appuser

ENV PORT=8080
EXPOSE ${PORT}
ENTRYPOINT ["./your-tool"]
```

### k8-deployment.yaml

Define the Service before the Deployment. The Service gets ready endpoints
when matching pods become ready; resource ordering alone does not establish
readiness. The setup script waits for rollout completion.

Environment variables are split into three categories:
1. **`envFrom` (ConfigMap):** User-configurable vars from `.env` (APP_ENV, DEV_MODE, log settings). Created by `setup.sh` using the shared `setup-env-lib.sh` helpers. Marked `optional: true` so pods start even without the ConfigMap.
2. **`env` (inline):** Infrastructure vars that are K8s-internal (PORT, NAMESPACE, REDIS_URL, OTEL endpoint). These never change per-user.
3. **`env` (secretKeyRef):** API keys from K8s Secrets (created by `setup.sh`).

```yaml
# Note: Secrets and ConfigMaps are created by setup.sh from .env file
# Run ./setup.sh deploy to deploy with proper API keys
---
apiVersion: v1
kind: Service
metadata:
  name: your-tool-service
  namespace: truvag3-examples
  labels:
    app: your-tool
    component: tool
spec:
  selector:
    app: your-tool
  ports:
    - name: http
      port: 80
      targetPort: 8080
      protocol: TCP
  type: ClusterIP

---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: your-tool
  namespace: truvag3-examples
  labels:
    app: your-tool
    component: tool
spec:
  replicas: 2
  selector:
    matchLabels:
      app: your-tool
  template:
    metadata:
      labels:
        app: your-tool
        component: tool
    spec:
      containers:
      - name: your-tool
        image: your-tool:latest
        imagePullPolicy: Never  # For local Kind cluster
        ports:
        - containerPort: 8080
          name: http
        # User-configurable env vars from .env via setup.sh
        envFrom:
        - configMapRef:
            name: your-tool-env-config
            optional: true  # Created by setup.sh from .env values
        # Infrastructure env vars (K8s-internal, not from .env)
        env:
        - name: PORT
          value: "8080"
        - name: NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
        - name: REDIS_URL
          value: "redis://redis.truvag3-examples:6379"
        # Redis Registration Resilience (handles Redis startup race conditions)
        - name: TRUVAG3_DISCOVERY_RETRY
          value: "true"
        - name: TRUVAG3_DISCOVERY_RETRY_INTERVAL
          value: "30s"
        # Secrets (API keys — replace with your tool's keys)
        - name: YOUR_API_KEY
          valueFrom:
            secretKeyRef:
              name: your-tool-secrets
              key: YOUR_API_KEY
        # K8s identity
        - name: TRUVAG3_K8S_SERVICE_PORT
          value: "80"
        - name: TRUVAG3_K8S_POD_NAME
          valueFrom:
            fieldRef:
              fieldPath: metadata.name
        # Enables startup observability-identity drift check (optional but recommended)
        - name: TRUVAG3_K8S_POD_APP_LABEL
          valueFrom:
            fieldRef:
              fieldPath: metadata.labels['app']
        # Telemetry endpoint (K8s-internal address)
        - name: OTEL_EXPORTER_OTLP_ENDPOINT
          value: "http://otel-collector.truvag3-examples:4318"
        resources:
          requests:
            cpu: "50m"
            memory: "50Mi"
          limits:
            cpu: "100m"
            memory: "128Mi"
        livenessProbe:
          httpGet:
            path: /live
            port: 8080
          initialDelaySeconds: 10
          periodSeconds: 30
        readinessProbe:
          httpGet:
            path: /ready
            port: 8080
          initialDelaySeconds: 5
          periodSeconds: 10
          timeoutSeconds: 3
```

#### Application-owned probes

The tool implements both endpoints. A tool that validates its configuration
and prepares its clients and capability handlers before serving can answer both
probes using local state. Attach the middleware through `core.WithMiddleware(toolProbes)`
when constructing its HTTP server.

```go
func toolProbes(next http.Handler) http.Handler {
    probes := http.NewServeMux()
    respondOK := func(w http.ResponseWriter, _ *http.Request) {
        w.WriteHeader(http.StatusOK)
    }
    probes.HandleFunc("GET /live", respondOK)
    probes.HandleFunc("GET /ready", respondOK)
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path == "/live" || r.URL.Path == "/ready" {
            probes.ServeHTTP(w, r)
            return
        }
        next.ServeHTTP(w, r)
    })
}
```

For a tool that requires a datastore, put a bounded check on `/ready` and keep
`/live` local. Scheduler uses one PING on the same Redis client that backs its
schedule store. GitHub Repository also checks journal policy when writes are
enabled. Use a response deadline shorter than Kubernetes' timeout and permit
one outstanding check per replica. A datastore client can take longer to finish
its operation than the HTTP handler takes to return 503.

The datastore-backed reference tools resolve `TRUVAG3_READINESS_TIMEOUT` once
at startup (default `2s`; invalid, empty or nonpositive values fail startup).
The setting belongs to each example. Keep the Kubernetes timeout above it.
Stateless tools with immediate local responses do not need this knob.

```go
// Scheduler-style wiring, after creating the application's Redis client.
probeSettings, err := loadProbeConfig()
if err != nil { return err }
probes := toolProbes(probeSettings, func(ctx context.Context) error {
    return redisClient.Ping(ctx).Err()
})
framework, err := core.NewFramework(tool, core.WithMiddleware(probes))
if err != nil { return err }
```

Copy the local [configuration loader](https://github.com/truvaagents/truva-g3/blob/main/examples/scheduler-tool/probe_config.go)
and [bounded middleware](https://github.com/truvaagents/truva-g3/blob/main/examples/scheduler-tool/probes.go) together for
this variant; its `toolProbes` signature differs from the stateless helper above.
Preserve your other framework options when adding the middleware.

Playwright initializes its browser runtime through an application-owned
`core.Runnable`. Each attempt uses the readiness budget; failures retry at the
configured discovery retry interval (`TRUVAG3_DISCOVERY_RETRY_INTERVAL`, default
`30s`). Readiness remains 503 until a check succeeds, then uses cached success.
Shutdown cancels initialization. Failures log a bounded category without raw
command output. This checks local prerequisites and never launches a browser
or calls a public API.

A Redis connection used solely for service registration, an optional store, and
the upstream API of a stateless wrapper do not need an active probe. Observe
upstream errors on real requests. Keep capability calls and any writes out of
the probe path. [Currency Tool](https://github.com/truvaagents/truva-g3/blob/main/examples/currency-tool/probes.go),
[Scheduler Tool](https://github.com/truvaagents/truva-g3/blob/main/examples/scheduler-tool/probes.go), and
[GitHub Repository Tool](https://github.com/truvaagents/truva-g3/blob/main/examples/github-repository-tool/readiness.go).

#### Observability Identity: Pick One Name and Use It Everywhere

**Before you write any code for a new tool, decide on the one canonical name and use
it mechanically in every place the tool's identity appears.** Do not shorten it in
one file "for readability", do not change its casing, do not pluralize it in YAML
but not in Go. Consistency beats cleverness.

Places the name must appear identically:

- **Directory name**: `examples/your-tool/`
- **Go code**: `core.WithName("your-tool")` and the `initTelemetry("your-tool")` helper call
- **K8s manifest**, in every resource:
  - `Deployment.metadata.name: your-tool`
  - `Service.metadata.name: your-tool-service` (only this one takes the `-service` suffix)
  - Pod template `metadata.labels.app: your-tool`
  - Service `spec.selector.app: your-tool`
  - Container name: `your-tool`
  - ConfigMap / Secret names that reference the tool: `your-tool-env-config`, `your-tool-secrets`
- **Environment**: If your deployment sets `OTEL_SERVICE_NAME`, use `your-tool`.
  This tutorial explicitly sets `telemetry.Config.ServiceName` in `initTelemetry`;
  do not rely on an environment variable to override that assignment.

Picking one name upfront and applying it uniformly makes the three-string alignment
below a natural consequence of how you typed the YAML, rather than something you
have to check. A real past example: one tool in this repo was created with
`core.WithName("stock-market-tool")` in Go but `name: stock-tool` in the K8s manifest
— and that latent drift stayed invisible until the logs pipeline started deriving
identity from the pod label, at which point the disagreement surfaced as an
observability bug. Don't do that.

##### The three-string alignment rule (enforced by the pipeline)

Three places in your deployment declare your tool's identity. Keep them in sync — the
shared observability pipeline assumes they agree. (State of existing examples in the
repo: roughly two-thirds align or correctly leave `OTEL_SERVICE_NAME` unset; a handful
of older `.env.example` files still drift — see
[LOGGING_IMPLEMENTATION_GUIDE.md §10](../observability/LOGGING_IMPLEMENTATION_GUIDE.md#10-structured-logging-field-naming-standards)
for the audit. New tools should follow the convention below from the start.)

| Where | Declares | Consumed by |
|-------|----------|-------------|
| Pod template `metadata.labels.app` | Canonical K8s identity | `service_name` label in **Loki**, plus `k8s.deployment.name` and related K8s resource attributes |
| `core.WithName("…")` functional option in `main.go` (or `TRUVAG3_AGENT_NAME` env var, if used) | Framework's `cfg.Name` | The `service` field in the JSON log body; service registration name in Redis discovery |
| `TRUVAG3_TELEMETRY_SERVICE_NAME` / `OTEL_SERVICE_NAME` env var (falls back to `cfg.Name` if unset — see [core/config.go:831-836](https://github.com/truvaagents/truva-g3/blob/main/core/config.go#L831-L836)) | `cfg.Telemetry.ServiceName` | `service.name` resource on **Jaeger** traces and **Prometheus** metrics (SDK-exported) |

All three **must equal the same string** (typically the tool name). If they drift, you
get split-brain observability: Loki labels one name, Jaeger another, the log body says
a third. Debugging a failing request becomes a manual join across mismatched identities.

In the YAML above, that means `metadata.labels.app: your-tool` on the Deployment, the
Service selector, and the pod template — and, if you set `OTEL_SERVICE_NAME` as an env
var, it should also say `your-tool`. The log body `service` field is driven by
`core.WithName("your-tool")` in `main.go`; leave it consistent.

> **Important: pod `app:` label is the Loki source of truth.** The cluster-wide OTel
> log pipeline derives `service_name` in Loki from the pod's `app:` label (via the
> `k8sattributes` processor), **not** from whatever string your application prints
> in its log body. Omitting the label lands your logs under `unknown_service`. Misaligning
> the label against `OTEL_SERVICE_NAME` means a Loki filter by `service_name` and a
> Jaeger filter by `service.name` won't return the same set of records. See
> [examples/k8-deployment/OBSERVABILITY.md](https://github.com/truvaagents/truva-g3/blob/main/examples/k8-deployment/OBSERVABILITY.md)
> for the pipeline details.

##### Recommended: let the framework catch drift at startup

Add this env entry to your pod template so the framework can detect
identity drift when the container boots:

```yaml
env:
- name: TRUVAG3_K8S_POD_APP_LABEL
  valueFrom:
    fieldRef:
      fieldPath: metadata.labels['app']
```

At startup, the framework compares this label against `cfg.Name` (set by
`core.WithName`) and `cfg.Telemetry.ServiceName` (set by `OTEL_SERVICE_NAME`).
If any disagree, it logs a WARN describing the mismatch — for example, a pod
with `app: stock-tool` but `OTEL_SERVICE_NAME=stock-service` produces:

```
WARN Observability identity drift detected at startup
  pod_app_label=stock-tool
  framework_name=stock-market-tool
  telemetry_service_name=stock-service
  drift_details=[framework name "stock-market-tool" ... differs from pod app label "stock-tool" ...; telemetry service name "stock-service" ... differs from pod app label "stock-tool" ...]
```

The check never fails startup and becomes a no-op when the env var is unset,
so it's safe to omit from older manifests. New tools should include it as
cheap insurance against silent drift.

#### Environment Variable Categories

| Category | Variables | Source | Purpose |
|----------|-----------|--------|---------|
| **envFrom (ConfigMap)** | `APP_ENV`, `DEV_MODE`, `TRUVAG3_LOG_LEVEL`, `TRUVAG3_LOG_FORMAT` | `.env` → ConfigMap via `setup.sh` | User-configurable, varies per environment |
| **env (inline)** | `PORT`, `NAMESPACE`, `REDIS_URL`, `TRUVAG3_DISCOVERY_RETRY*`, `TRUVAG3_K8S_*`, `OTEL_EXPORTER_OTLP_ENDPOINT` | Hardcoded in YAML | K8s infrastructure, same for all users |
| **env (secretKeyRef)** | `YOUR_API_KEY` (tool-specific) | K8s Secret via `setup.sh` | Sensitive credentials |

### setup.sh

A comprehensive setup script should support the full development lifecycle. See [examples/stock-market-tool/setup.sh](https://github.com/truvaagents/truva-g3/blob/main/examples/stock-market-tool/setup.sh) for a reference implementation; confirm supported verbs with `./setup.sh help`.

**Shared Library:** All setup scripts source [`examples/k8-deployment/setup-env-lib.sh`](https://github.com/truvaagents/truva-g3/blob/main/examples/k8-deployment/setup-env-lib.sh) — the single source of truth for deployment helpers. Source it from your tool's `setup.sh`:

```bash
EXAMPLES_DIR="$(dirname "$SCRIPT_DIR")"
source "$EXAMPLES_DIR/k8-deployment/setup-env-lib.sh"
```

The library exposes these helpers (read [setup-env-lib.sh](https://github.com/truvaagents/truva-g3/blob/main/examples/k8-deployment/setup-env-lib.sh) for full argument docs):

**Cluster lifecycle:**

| Helper | Purpose |
|---|---|
| `truvag3_check_prerequisites` | Verify `go`, `docker`, `kind`, `kubectl` are installed (optional convenience; most setup scripts skip it) |
| `truvag3_create_cluster [cluster_name]` | Create a Kind cluster wired for NGINX Ingress (ports 80/443). **Idempotent** — reuses an existing cluster of the same name |
| `truvag3_setup_infra [namespace]` | Deploy shared infra: Ingress controller, Redis, Prometheus, Grafana, Jaeger, Loki, OTel Collector, Metrics Server, and Ingress routes (idempotent — checks before deploying) |
| `truvag3_delete_cluster [cluster_name]` | Tear down the Kind cluster (used by `clean-all`) |

**Build & image loading:**

| Helper | Purpose |
|---|---|
| `truvag3_load_env <env_file_path>` | Source a `.env` file (exports vars); auto-bootstraps from a sibling `.env.example` on a fresh checkout |
| `truvag3_build_docker <image> <dockerfile> <context> [--no-cache]` | Build a Docker image; the `--no-cache` argument or `DOCKER_NO_CACHE=true` env var forces a fresh build |
| `truvag3_load_to_kind <image> [cluster_name]` | Side-load a built image into the Kind cluster. Auto-detects cluster from `kubectl` context, falling back to `$CLUSTER_NAME` |

**Kubernetes resources (created from `.env`):**

| Helper | Purpose |
|---|---|
| `truvag3_create_configmap <name> <ns> <env_file> [extra_vars…]` | Builds a ConfigMap from framework settings and curated configuration in `.env`. Pass only non-secret tool settings as extras. The helper skips the setup-only provider selector and Redis data-node and Sentinel ACL credentials. Supply credentials a pod needs through its Secret. |
| `truvag3_create_tool_secret <name> <ns> <KEY1> [KEY2…]` | Secret containing only the specified env-var keys (use for tool API keys, e.g. `FINNHUB_API_KEY`). Does **not** include AI provider keys |
| `truvag3_create_secret <name> <ns> [extra_keys…]` | Secret containing the configured standard AI-provider credentials (OpenAI, Anthropic, OpenRouter, Groq, DeepSeek, xAI, Mistral, Qwen, Together, Gemini/Google, and AWS), plus any extras you append. Set setup-only `TRUVAG3_SETUP_AI_PROVIDER` to restrict the Secret to one supported provider during an isolated deployment. Use this only if your tool actually calls an LLM — most tools should use `truvag3_create_tool_secret` instead |

**Service access:**

| Helper | Purpose |
|---|---|
| `truvag3_forward <svc> <local_port> <svc_port> [ns]` | Foreground port-forward with auto-reconnect on disconnect (Ctrl+C to stop) |
| `truvag3_forward_all <svc:lp:sp> [svc:lp:sp…]` | Port-forwards every additional service in the background, then runs the first one in the foreground with auto-reconnect; Ctrl+C stops all of them |

**Common commands:** Confirm the chosen script's actual verbs with
`./setup.sh help`; they are not uniform across examples.

| Command | Purpose |
|---------|---------|
| `cluster` | Create Kind cluster with port mappings |
| `infra` | Deploy infrastructure (Redis + monitoring) |
| `full-deploy` | Cold start: cluster + shared infrastructure + deployment |
| `build` | Build Go binary locally (`GOWORK=off go build`) |
| `run` | Build and run locally |
| `docker-build` | Build Docker image (workspace mode from truvag3 root) |
| `deploy` | Build, load to Kind, create secrets + ConfigMap, apply manifests |
| `rebuild` | Rebuild with `--no-cache` and redeploy |
| `test` | Run API tests against deployed tool |
| `forward` | Port forward the service only |
| `forward-all` | Port forward service + Grafana + Prometheus + Jaeger |
| `logs` | View tool logs |
| `status` | Check deployment status |
| `rollout` | Refresh configuration and restart; use `rebuild` for code/assets |
| `clean` | Remove tool deployment only |
| `clean-all` | Delete entire Kind cluster |

Start from the current [tool scaffold setup script](https://github.com/truvaagents/truva-g3/blob/main/examples/my-tool/setup.sh)
and adapt the tool identity, credentials, manifest paths and capability smoke
checks. Reuse shared build/load/environment helpers so runtime selection and
configuration handling stay consistent. The historical inline shell example
has been removed because it hardcoded Docker, duplicated deployment steps and
omitted the supported lifecycle/help paths; it was not a portable setup template.
Review the resulting script against the checklist rather than treating the
reference as automatically conformant.

---

## 9. Testing Your Tool

Execute the applicable checks from the
[before implementation checklist](#before-implementation-checklist) and retain
code references, results and limitations in `plan.md`. Use focused offline
fixtures for upstream failures, cancellation, response writes and telemetry
exports. Live smoke checks below supplement those checks; they do not replace
failure-path verification.

### Local Testing

Follow [Getting Started](https://github.com/truvaagents/truva-g3/blob/main/GETTING_STARTED.md) for runtime/cluster
prerequisites. Prepare `.env` from `.env.example` if needed, without overwriting
existing configuration, and configure the external-service credentials this
tool requires. A tool does not need an AI key unless its implementation uses AI.

```bash
cd examples/your-tool
./setup.sh help
```

Use the setup script's supported deployment commands: typically `full-deploy`
for a cold cluster and shared infrastructure, then `deploy` for subsequent
examples. Use `rebuild` after code/assets change and `rollout` for configuration
changes where supported. Do not hand-run container build/load/manifest steps.

Some tools also support `./setup.sh run` for a local process, including the
[tool scaffold](https://github.com/truvaagents/truva-g3/blob/main/examples/my-tool/setup.sh) and
[stock-market tool](https://github.com/truvaagents/truva-g3/blob/main/examples/stock-market-tool/setup.sh). Check `help`
before choosing it and configure its local dependencies. Offline build/fixture
checks need no deployment or external API call; use the repository's applicable
gates without running `go mod tidy` merely to start an example.

For a deployed example, substitute its actual ingress and capability routes:

```bash
# Process liveness
curl http://your-tool.localhost/health

# Capability schema
curl http://your-tool.localhost/api/capabilities/get_data/schema

# Read-only fixture/test input appropriate for this capability
curl -X POST http://your-tool.localhost/api/capabilities/get_data \
  -H "Content-Type: application/json" \
  -d '{"id": "test123"}'
```

If the tool implements `/ready`, check it separately and verify its behavior
when a required dependency is unavailable. For local `run` mode use the actual
listening port instead of the cluster ingress.

#### Standalone Redis

If your local process needs Redis and you do not already have an instance,
start one bound to loopback. Set `REDIS_URL=redis://localhost:6379` in the
example's environment before running its supported local command.

```bash
docker run -d -p 127.0.0.1:6379:6379 redis:8.2.8-alpine
```

### Verifying Discovery Registration

Open Registry Viewer at `http://registry.localhost` in the local example
cluster. Verify the tool's service identity, namespace, advertised address and
capabilities, and compare the discovered schema with the handler contract.
Use the deployment's documented discovery API or keyspace for scripted checks.
An unversioned Redis key may describe a different registry layout.
In the shared Kind stack, list services with the Registry Viewer API.

```bash
curl -fsS http://registry.localhost/api/services
```

### Testing with Tracing

The example `full-deploy` path provisions the shared observability stack. Check
the configured service name and OTLP HTTP endpoint. Tool pods in this stack use
`http://otel-collector:4318`. For a tool running on your host, set
`OTEL_EXPORTER_OTLP_ENDPOINT` to a reachable OTLP/HTTP URL.
See the [tracing guide](../observability/DISTRIBUTED_TRACING_GUIDE.md) for other
deployment topologies.

- Invoke a capability through an agent or a fixture supplying known trace and
  caller headers. In `http://jaeger.localhost`, verify the tool's server span,
  any external HTTP child span and retained caller correlation. The third-party
  API does not have to export spans for its local client span to be visible.
- Exercise a failure and check its span/log classification. Use the same request
  or trace ID to find correlated logs; verify secrets and full payloads are absent.
- When metrics are enabled, compare exported call counts/durations and any
  chosen domain metrics before and after the exercise. Check actual types and
  label values, not just declaration metadata or dashboard presence. The example
  stack exports through OTLP; a pod `/metrics` endpoint is not implied.

Record execution/trace references and observations separately from offline
fixtures. If a live check was not run, state that explicitly.

---

## 10. Best Practices

### Code Organization

1. **Keep files focused**: Each file should have a single responsibility
2. **Use consistent naming**: `your_tool.go`, `handlers.go`, `api_client.go`
3. **Group related capabilities**: Register related capabilities together

### Error Handling

1. **Classify at the failure boundary; share the response writer.** Local input
   errors use an explicit status and `ToolError`. HTTP upstream errors can use
   `core.ClassifyUpstreamError` when their error contains a status code. Backend
   interface errors need an explicit mapping because they have no HTTP status.
   Observe the write result and record one completion, as in Step 4.
2. **Always set HTTP status codes for errors**: Call `rw.WriteHeader(status)` before encoding any `core.ToolResponse{Success: false, ...}`. Omitting this causes Go to default to HTTP 200, which makes the orchestrator treat the step as successful.
3. **Define fallback semantics**: Return cached or degraded data only when the
   capability contract allows it, with provenance/freshness or coverage limits.
   Keep mock data in an explicit test/demo mode; an unavailable required source
   is not an empty successful result.
4. **Log errors with context**: Include relevant identifiers in error logs
5. **Record errors on spans**: Use `telemetry.RecordSpanError(ctx, err)` for visibility

#### Check what the command actually returned

A command runner can finish its job and return a failed command. Document
which field the caller must inspect. The [DevOps tool](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-tool/handlers.go)
returns the command's exit code alongside its output. Its
[argument validator](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-tool/kubectl_executor.go) checks
the final argument list. Use `argv` for an argument with spaces.

```json
{
  "argv": ["get", "pods", "-o", "jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}"],
  "namespace": "truvag3-examples"
}
```

Send this body to `POST /api/capabilities/kubectl_command`. Check
`data.exit_code == 0` before using the output. The
[report evaluator](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-chat-agent/investigation_outcome.go)
applies that check to **typed** reads such as `get_pods`. It excludes generic
commands because that capability can also change resources.

#### Upstream Error Handling

Distinguish input errors from service failures before choosing a retry
policy. For example, the [Prometheus client](https://github.com/truvaagents/truva-g3/blob/main/examples/prometheus-query-tool/prometheus_client.go)
preserves the HTTP status and error type. The
[query handlers](https://github.com/truvaagents/truva-g3/blob/main/examples/prometheus-query-tool/handlers.go) map a
duplicate-label execution error (422) to HTTP 400 with `retryable: false`.
A 422 timeout maps to retryable HTTP 502. The following handler fragment
adapts the example's `sendUpstreamError` to return the write error. Use
`encoding/json`, `net/http` and `github.com/truvaagents/truva-g3/core`.

```go
// Application helper. Call once, after classifying the upstream failure.
func writeQueryError(rw http.ResponseWriter, message string, info core.UpstreamErrorInfo) error {
    rw.Header().Set("Content-Type", "application/json")
    rw.WriteHeader(info.HTTPStatus)
    return json.NewEncoder(rw).Encode(core.ToolResponse{
        Success: false,
        Error: &core.ToolError{
            Code: info.Code, Message: message,
            Category: info.Category, Retryable: info.Retryable,
        },
    })
}
```

When implementing your own response writer, check the encoding error as
shown in Step 4. Verify the upstream call count as well as the status and
retry flag. The [query tests](https://github.com/truvaagents/truva-g3/blob/main/examples/prometheus-query-tool/query_error_test.go)
use a local HTTP server for both instant and range reads.

For a condition your tool has identified as safely correctable, opt in explicitly
at that condition's handler (not for every 4xx):

```go
// This branch has already identified a correctable input-validation failure.
errorType = "invalid_input"
send(http.StatusBadRequest, core.ToolResponse{
    Success: false,
    Error: &core.ToolError{
        Code: "INVALID_INPUT", Category: core.CategoryInputError,
        Message:   "The supplied value does not match the documented input format",
        Retryable: true,
        Details:   map[string]string{"hint": "Supply the required format described by the capability"},
    },
})
```

Permission is not a retry guarantee: terminal statuses, approved/exact bindings,
capability type, correction configuration and budgets still apply. The generic
`failInput` closure above deliberately refuses correction for local input errors.

The orchestrator first honors explicit retry refusal. Eligible non-transient 4xx errors can reach parameter correction; 408/429/5xx can trigger unchanged-input step retry; 401/403/405 stop immediately. `ClassifyUpstreamError` returns `Retryable:false` for recognized upstream input errors, so those stop before correction unless the tool deliberately grants permission for a specific correctable condition. Misreporting a 400 as 502 can cause repeated unchanged requests rather than correction.

```go
// Within Step 4's handler, preserve upstream classification and return safe text.
info := core.ClassifyUpstreamError(err)
errorType = "upstream_error"
send(info.HTTPStatus, core.ToolResponse{Success: false, Error: &core.ToolError{
    Code: info.Code, Category: info.Category, Retryable: info.Retryable,
    Message: "Upstream data request failed",
}})
```

`ClassifyUpstreamError` extracts the HTTP status from error messages (handles `"status 400"`, `"error 400"`, `"code: 429"`, etc.) and maps it to the correct tool response. See [API Reference](../reference/API_REFERENCE.md#classifyupstreamerror) for the full classification mapping.

> **Important: Error Message Format Contract**
>
> `ClassifyUpstreamError` uses the regex `(?:status|error|code)[:\s]+(\d{3})` to extract upstream HTTP status codes. Include one of those keywords followed by a colon/space and the three-digit status. Without a match it returns retryable 502/SERVICE_ERROR, which permits unchanged retry; it cannot recognize an input failure from prose alone.
>
> ```go
> // ✅ CORRECT — these all match the regex:
> fmt.Errorf("API error 429: rate limit exceeded")      // "error 429" matches
> fmt.Errorf("API returned status %d", code)  // "status 400" matches
> fmt.Errorf("API error (status %d)", code)   // "status 400" matches
>
> // ❌ WRONG — these will NOT match:
> fmt.Errorf("rate limit exceeded (429)")    // "exceeded" is not a keyword
> fmt.Errorf("invalid API key")              // no status code at all
> fmt.Errorf("country not found")            // no status code at all
> ```
>
> For business logic errors (HTTP 200 but empty/invalid data), use the same pattern:
> `fmt.Errorf("API error 404: invalid symbol or no data available")` — the classifier returns HTTP 400 with retry refusal. Grant correction permission only if the tool can distinguish a safely correctable input from a genuine absence of data.

### Performance

1. **Configure HTTP client timeouts**: Prevent hanging requests
2. **Use connection pooling**: Configure `MaxIdleConns` and `MaxIdleConnsPerHost`
3. **Cache responses**: Use `Memory.Set()` for frequently accessed data
4. **Use context cancellation**: Pass context to all API calls

### Security

1. **Never log sensitive data**: Don't log API keys or credentials
2. **Validate input**: Check for empty/invalid values before processing
3. **Use environment variables**: Never hardcode credentials
4. **Set appropriate timeouts**: Prevent resource exhaustion

### Observability

1. **Add span events at key points**:
   - Request received
   - Before external API call
   - After successful completion

2. **Use consistent log fields**: Follow the standard field naming conventions

3. **Include timing information**: Log API latencies for performance monitoring

4. **Measure what the framework cannot see**: outcomes, domain results and which agent is calling. Call counts, latency and upstream HTTP status are already recorded. See [Custom Metrics](#custom-metrics)

### Framework-Aware Design

Before adding capabilities to your tool, understand what the orchestration layer already provides. This prevents duplicating functionality and keeps tools simple.

**Key Principle:** Tools expose bounded capabilities: external API calls, backend access or deterministic domain work such as parsing an artifact. Agents own capability discovery, planning and cross-step interpretation. Do not reimplement those orchestration responsibilities inside a tool.

#### What the Orchestrator Already Provides

The orchestrator's **Intelligent Parameter Binding** system handles data flow between steps automatically:

| Layer | Function | Example |
|-------|----------|---------|
| **Layer 1: Auto-Wiring** | Exact field name matching, type coercion | `{"city": "Paris"}` → `city` parameter |
| **Layer 2: Micro-Resolution** | LLM extracts parameters from source data | Search results → extracts destination names for weather lookup |
| **Layer 3: Error Analyzer** | Diagnoses if errors are fixable | "Invalid format" → suggests transformation |
| **Layer 4: Contextual Re-Resolution** | Computes derived values post-failure | Country name → derives currency code |

#### Common Anti-Pattern: Data Extraction Capabilities

**Don't do this** - adding a capability like `extract_structured_data` to parse data between steps:

```go
// ANTI-PATTERN: This duplicates Layer 2 functionality
t.RegisterCapability(core.Capability{
    Name:        "extract_structured_data",
    Description: "Extracts named entities from text using AI...",
    Handler:     t.handleExtract,  // Uses AI to parse output
})
```

**Why it's wrong:**
1. Layer 2 (Micro-Resolution) already does this automatically
2. Adds unnecessary LLM call and latency
3. Increases tool complexity
4. Tool now requires AI client initialization

**Do this instead** - let the orchestrator handle it:

```go
// CORRECT: Single capability, pure API wrapper
t.RegisterCapability(core.Capability{
    Name:        "web_search",
    Description: "Searches the web for information...",
    Handler:     t.handleSearch,  // Pure HTTP API call
})
// Data extraction between steps is handled by orchestrator's Layer 2
```

#### Before Adding AI to Your Tool, Ask:

1. **Is this data transformation between steps?** → Orchestrator Layer 2 handles it
2. **Is this error recovery/retry logic?** → Orchestrator Layers 3-4 handle it
3. **Is this capability selection?** → Orchestrator planner handles it
4. **Is this calling an external API?** → ✅ This belongs in a tool

#### Telemetry Implications

Use the same startup order for HTTP-only and AI-backed tools:

```go
core.SetCurrentComponentType(core.ComponentTypeTool)
if err := initTelemetry("your-tool"); err != nil {
    return err
}
tool := NewYourTool(limits) // Traced clients capture initialized providers.
```

Create helpers that retain a logger after `core.NewFramework` installs the
configured tool logger, or explicitly inject that logger before serving work.

### Tools Backed by Framework Interfaces

Not all tools wrap external HTTP APIs. Some tools expose **framework interfaces** as capabilities — for example, a tool that reads from `core.EpisodicMemory` or `core.SharedKnowledge` backed by Redis/Qdrant. These tools differ from HTTP-API tools in several ways:

| Aspect | HTTP API Tool | Interface-Backed Tool |
|--------|--------------|----------------------|
| **API client file** | `api_client.go` — traced HTTP client | `*_backends.go` — Go interface constructors |
| **HTTP client** | `telemetry.NewTracedHTTPClientWithTransport(...)` | Not needed |
| **Error mapping** | `ClassifyUpstreamError` for an HTTP status | Explicit status/category for backend failures |
| **`api_latency` field** | Yes — track upstream HTTP call duration | No — only `duration_ms` for total handler duration |
| **Trace propagation** | `http.NewRequestWithContext(ctx, ...)` | Context passed to interface methods directly |

**Handler checklist differences for interface-backed tools:**
- Skip "Add span event before external API call" — replace with "Add span event before backend query"
- Map interface errors explicitly; use 503 for a temporarily unavailable required backend and choose `Retryable` for the actual condition.
- Skip `api_latency` in logs — interface calls don't have separate upstream timing
- Keep the applicable handler checks: context/correlation, configured logging,
  response delivery, `RecordToolCall` and meaningful domain span events. Custom
  counters/histograms remain a deliberate choice, not a requirement of this backend type.

**Example:** [examples/agentic-memory-tool](https://github.com/truvaagents/truva-g3/tree/main/examples/agentic-memory-tool) — reads from `core.EpisodicMemory`, `core.SharedKnowledge`, and `core.InvestigationCoordinator` interfaces. Uses `sendError` for all backend failures. No traced HTTP client.

### Graceful Degradation for Optional Backends

An optional backend may enrich a result without being necessary to produce it.
Only return a successful degraded result when the capability contract explicitly
allows one. Keep an unavailable source distinguishable from a completed search
that found nothing.

```go
// Inside a handler with Step 4's send closure and completion accounting.
if optionalKnowledge == nil {
    send(http.StatusOK, core.ToolResponse{Success: true, Data: map[string]interface{}{
        "fragments": []string{},
        "coverage":  "unavailable",
        "reason":    "Optional knowledge backend is not configured",
    }})
    return
}
```

For a required backend, return a structured failure with the appropriate HTTP
status. Set `Retryable: false` when retrying cannot repair missing configuration;
reserve retry permission for transient failures. Do not substitute mock data or
report complete coverage when evidence was unavailable.

### Reference Implementations

The framework ships reference tools whose relevant patterns you can inspect:

| Tool | Type | Capabilities | Pattern |
|---|---|---|---|
| [`examples/stock-market-tool/`](https://github.com/truvaagents/truva-g3/tree/main/examples/stock-market-tool) | HTTP API tool | 4 (stock data) | Traced HTTP client, API key secret, upstream error classification |
| [`examples/scheduler-tool/`](https://github.com/truvaagents/truva-g3/tree/main/examples/scheduler-tool) | Interface-backed tool | 5 (schedule CRUD) | Framework interfaces (`ScheduleStore`, `TaskDispatcher`), leader-elected `Runnable`, distributed lock |
| [`examples/playwright-tool/`](https://github.com/truvaagents/truva-g3/tree/main/examples/playwright-tool) | Script execution tool | 3 (browser automation) | Script directory, S3 artifact storage, security context |

> **Note**: [`examples/scheduled-executor/`](https://github.com/truvaagents/truva-g3/tree/main/examples/scheduled-executor) is a `core.BaseAgent`, not a `BaseTool` -- it needs Discovery access for target-agent resolution. It's documented in the [Agent Development Guide](AGENT_DEVELOPMENT_GUIDE.md) and the [Scheduled Tasks Guide](../orchestration/SCHEDULED_TASKS_GUIDE.md).

---

## 11. Troubleshooting

### Tool Not Registering

**Symptoms:** Capability not appearing in registry

**Solutions:**
1. Check Redis connection: `redis-cli ping`
2. Verify REDIS_URL is correct
3. Check logs for registration errors
4. Ensure `WithDiscovery(true, "redis")` is set

### External API Failures

**Symptoms:** Always returning fallback/mock data

**Solutions:**
1. Verify API key is set and valid
2. Check network connectivity to external API
3. Look for rate limiting errors in logs
4. Verify API endpoint URLs are correct

### Missing Traces in Jaeger

**Symptoms:** No traces appearing for requests

**Solutions:**
1. Verify OTEL_EXPORTER_OTLP_ENDPOINT is set
2. Check that `TracingMiddleware` is added to framework
3. Verify Jaeger/OTEL collector is running
4. Check for telemetry initialization errors in logs

### Context Not Propagating

**Symptoms:** Log entries missing trace IDs

**Solutions:**
1. Ensure using `r.Context()` in handlers
2. Use `WithContext` logging methods
3. Pass context through to API client methods
4. Verify middleware order (tracing should be first)

---

## 12. Advanced Telemetry

This section covers advanced telemetry capabilities that enhance observability beyond the basic patterns shown in earlier sections. While the basic patterns (span events, error recording) are sufficient for most tools, these advanced features provide deeper insights for production debugging and performance analysis.

### Custom Metrics

The telemetry module provides three metric types for tracking tool performance and business metrics. Before adding one, check what the framework already records, then choose a name that maps to the instrument you intend.

#### What the Framework Already Records

Reuse these existing instruments instead of defining duplicates. HTTP
measurements come from the installed tracing middleware and traced client.
`tool.call.*` measurements require an explicit `telemetry.RecordToolCall` at
the owning handler/wrapper; `BaseTool` does not add that call for you. The
Prometheus names below are those of the reference deployment, whose collector
adds the `truvag3_` prefix.

| Metric (Prometheus series) | Recorded by | Main labels | Answers |
|---|---|---|---|
| `tool.call.total`, `tool.call.duration_ms` (`truvag3_tool_call_total`, `truvag3_tool_call_duration_ms`) | `telemetry.RecordToolCall` in your handler ([Unified Metrics API](#unified-metrics-api)) | `module`, `tool_name`, `status` | Calls, failures and latency per capability |
| `http.server.request.duration` (`truvag3_http_server_request_duration_seconds`) | The tracing middleware ([Distributed Tracing Guide §6](../observability/DISTRIBUTED_TRACING_GUIDE.md#6-implementation-server-side-tracingmiddleware)) | `http_request_method`, `http_response_status_code` | Inbound requests and the status codes returned |
| `http.client.request.duration` (`truvag3_http_client_request_duration_seconds`) | The traced HTTP client ([§4](#4-step-2-implement-external-api-client), [Distributed Tracing Guide §7](../observability/DISTRIBUTED_TRACING_GUIDE.md#7-implementation-client-side-tracedhttpclient)) | `server_address`, `http_request_method`, `http_response_status_code`, `error_type` | Each external API's latency, status codes and transport errors |

Do not add a custom metric that repeats one of these:

- A request duration per capability repeats `tool.call.duration_ms`.
- A request counter by capability and status repeats `tool.call.total`, unless it also records the calling agent (see [Attributing Metrics to the Calling Agent](#attributing-metrics-to-the-calling-agent)).
- An external API latency histogram, or an error counter keyed by HTTP status, repeats `http.client.request.duration`.

#### What a Tool Should Add

Custom domain metrics are optional. Add them when they answer a useful question
the existing measurements cannot answer:

- **Outcomes.** Success and failure say whether a call worked, not what it did. A capability that creates, changes or finds something should count its result by a fixed outcome word: a publication that `created` a pull request, found `existing` content or was a `dry_run`; a search that returned results or none.
- **Domain results.** Counts the response carries, such as findings by severity or items returned.
- **The calling agent.** The framework's tool-call metrics do not say who called. A tool-owned counter can (see [Attributing Metrics to the Calling Agent](#attributing-metrics-to-the-calling-agent)).
- **Upstream conditions an HTTP status does not show.** For example, a `200` response whose body is unusable, or the rate-limit budget an API reports in its response headers.
- **Your own error codes.** They say more than the HTTP status.

Keep every label to a small fixed set of values: capability names, error codes, outcome words. Never use identifiers, names taken from the request, or free text as labels (see [High Cardinality Labels](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#pitfall-4-high-cardinality-labels)).

When using `telemetry.DeclareMetrics`, declare in package `init()` before
`telemetry.Initialize` processes declarations. Identify which function records
each metric. Declaration `Type`, unit and bucket metadata do not by themselves
prove the exported instrument or its configuration; verify exports as described
in [Metric Type Mapping](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#metric-type-mapping).

#### Metric Names Decide the Instrument

The function you call does not choose the instrument. `telemetry.Counter` and `telemetry.Histogram` both hand the name and value to the telemetry provider, which picks the OpenTelemetry instrument from the metric name ([`RecordMetric` in telemetry/otel.go](https://github.com/truvaagents/truva-g3/blob/main/telemetry/otel.go)). It checks only how the name starts and ends, and the first matching row wins:

| Name starts or ends with | Recorded as |
|---|---|
| `duration`, `latency`, `time` | Histogram |
| `count`, `total`, `errors`, `success` | Counter |
| Anything else | Histogram |

In practice:

- End every counter name in `.total` (or `.errors`). `telemetry.Counter("tool.cache.hits")` is recorded as a histogram of the value 1, not as a counter.
- Do not end a histogram name in one of the counter words, or its values are added to a counter instead of forming a distribution.
- Start every name with your tool's own prefix (`tool.` in these examples). The start of the name is checked too: `timeouts.total` begins with `time`, so it is recorded as a histogram.
- Names ending in `duration_ms` or `size_bytes` match no row and are histograms, as intended.
- `telemetry.Gauge` values are recorded as histograms as well.

#### Counter Metrics

Use counters for event counts (errors, outcomes, cache lookups):

```go
// Add at the point the capability knows its outcome; use a fixed vocabulary.
telemetry.Counter("tool.outcomes.total", "capability", "get_data", "outcome", "found")
telemetry.Counter("tool.cache.lookups.total", "capability", "get_data", "result", "miss")
// In a classified error branch:
telemetry.Counter("tool.errors.total", "capability", "get_data", "error_type", "invalid_input")
```

#### Histogram Metrics

Use histograms for value distributions. Call latency per capability is already recorded by `RecordToolCall`, and external API latency by the traced HTTP client, so do not add histograms for either:

```go
// items and responseData are the capability's result and encoded payload.
telemetry.Histogram("tool.response.items", float64(len(items)), "capability", "get_data")
telemetry.Histogram("tool.response.size_bytes", float64(len(responseData)), "capability", "get_data")
```

#### Gauge Metrics

Use `telemetry.Gauge` to sample values such as queue depth. For the names below the exporter records histogram observations. A labeled call also emits an unlabeled observation. Query the intended label set when computing sample statistics. A histogram cannot report the latest value. [Telemetry metric routing](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#metric-type-mapping)

```go
func (t *YourTool) updatePoolMetrics() {
    // Track connection pool size
    telemetry.Gauge("tool.connections.active",
        float64(t.pool.ActiveConnections()),
        "pool", "http_client",
    )

    // Track queue depth
    telemetry.Gauge("tool.queue.depth",
        float64(t.requestQueue.Len()),
        "capability", "get_data",
    )
}
```

#### Attributing Metrics to the Calling Agent

`Counter` and `Histogram` take no context, so they do not infer which agent made the call. `telemetry.EmitWithContext` records the same metric and adds the request's eligible [baggage](#baggage-propagation) members as labels. When an agent's orchestrator calls a tool, these include the calling agent (`agent_name`) and the plan phase (`phase_number`). Request, conversation, plan and step identifiers are never added ([Baggage Construction Limits](../observability/DISTRIBUTED_TRACING_GUIDE.md#baggage-construction-limits)).

```go
// Counted by capability and status, and by the calling agent when there is one
telemetry.EmitWithContext(ctx, "tool.requests.total", 1,
    "capability", "get_data",
    "status", status,
)
```

Three things to know when using it:

- **The name still decides the instrument.** For a counter name, the value is added to the counter as a whole number: pass `1` to count one event, or a count to add several.
- **Every eligible baggage member becomes a label.** This includes any your own code adds with `telemetry.WithBaggage`, and a baggage member replaces a label of the same name. Only add baggage members whose values come from a small fixed set.
- **`RecordToolCall` takes no context.** `tool.call.*` is therefore not broken down by caller, which is why a tool-owned request counter is worth adding.

**Caveat:** If you don't use custom metrics, you'll miss:
- What each call did, beyond success and failure (outcomes)
- Which agents use the tool
- Business-level metrics (conversion rates, data volumes)
- Alerting based on application-specific thresholds

> **Reference:** For complete metrics API details, see [telemetry/README.md - Section 3: The Three Types of Metrics](https://github.com/truvaagents/truva-g3/blob/main/telemetry/README.md#3-the-three-types-of-metrics-and-when-to-use-each).

### Log-Trace Correlation with GetTraceContext

Extract trace context to include in external logging systems or API responses:

```go
// Add to the Step 4 handler before send writes headers.
tc := telemetry.GetTraceContext(ctx)
if tc.TraceID != "" {
    w.Header().Set("X-Trace-ID", tc.TraceID)
    w.Header().Set("X-Span-ID", tc.SpanID)
}
// WithContext logging already carries trace correlation. If an error response
// needs a support reference, add tc.TraceID to ToolError.Details; keep the
// non-2xx HTTP status and observe delivery through the same send closure.
```

**Caveat:** If you don't use GetTraceContext:
- Clients cannot easily locate traces for their specific requests
- Support tickets lack trace correlation information
- External logging systems cannot link to Jaeger traces

> **Reference:** For complete trace correlation patterns, see [DISTRIBUTED_TRACING_GUIDE.md - Section 5: Trace-Log Correlation](../observability/DISTRIBUTED_TRACING_GUIDE.md#5-trace-log-correlation-the-magic-glue).

### Span Enrichment with SetSpanAttributes

Add business context to spans for better trace analysis:

```go
import (
    "github.com/truvaagents/truva-g3/telemetry"
    "go.opentelemetry.io/otel/attribute"
)

func (t *YourTool) handleGetData(rw http.ResponseWriter, r *http.Request) {
    ctx := r.Context()

    // Add business context to the span
    telemetry.SetSpanAttributes(ctx,
        attribute.String("truvag3.tool.name", "your-tool"),
        attribute.String("truvag3.capability", "get_data"),
        attribute.String("request.id", req.ID),
        attribute.Bool("cache.hit", cacheHit),
        attribute.Int("retry.count", retryCount),
    )

    // Add data source information
    telemetry.SetSpanAttributes(ctx,
        attribute.String("data.source", "external_api"),
        attribute.String("api.version", "v2"),
        attribute.Int("response.items", len(results)),
    )
}
```

**Caveat:** If you don't use SetSpanAttributes:
- Traces lack business context for filtering
- Cannot search traces by business identifiers
- Debugging requires correlating multiple data sources manually

> **Reference:** For attribute naming conventions and best practices, see [DISTRIBUTED_TRACING_GUIDE.md - Section 11: Required Patterns](../observability/DISTRIBUTED_TRACING_GUIDE.md#11-required-patterns-for-framework-level-tracing).

### Unified Metrics API

For standardized tool metrics that integrate with dashboards:

```go
import "github.com/truvaagents/truva-g3/telemetry"

func (t *YourTool) handleGetData(rw http.ResponseWriter, r *http.Request) {
    startTime := time.Now()
    ctx := r.Context()

    // ... process request ...

    // Record standardized tool call metric
    // This integrates with pre-built Grafana dashboards
    status := "success"
    if err != nil { status = "error" }
    telemetry.RecordToolCall("your-tool", "get_data",
        float64(time.Since(startTime).Milliseconds()), status)
}
```

`RecordToolCall` records `tool.call.total` and `tool.call.duration_ms`, labelled with `module` (the first argument, your tool's name), `tool_name` (the capability) and `status`. Call it when a request fails as well as when it succeeds, as the example does, or error rates computed from it are wrong.

The unified metrics ensure consistency across all tools and enable:
- Pre-built Grafana dashboards
- Cross-tool comparisons
- SLA monitoring

**Caveat:** If you don't use RecordToolCall:
- Your tool won't appear in unified dashboards
- Cross-tool performance comparisons are impossible
- SLA calculations exclude your tool

### Baggage Propagation

Pass custom key-value pairs through the entire request chain:

```go
import "github.com/truvaagents/truva-g3/telemetry"

func (t *YourTool) handleGetData(rw http.ResponseWriter, r *http.Request) {
    ctx := r.Context()

    // Read baggage from upstream (set by agent or another tool)
    baggage := telemetry.GetBaggage(ctx)
    requestID := baggage["request_id"]
    userTier := baggage["user_tier"]

    t.Logger.InfoWithContext(ctx, "Processing request", map[string]interface{}{
        "request_id": requestID,
        "user_tier":  userTier,
    })

    // Add your own baggage for downstream services
    ctx = telemetry.WithBaggage(ctx, "data_source", "external_api")
    ctx = telemetry.WithBaggage(ctx, "cache_status", "miss")

    // Pass enriched context to external calls
    req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
    // ... TracedHTTPClient will propagate baggage in headers
}
```

**Caveat:** If you don't use baggage propagation:
- Correlation across service boundaries is limited to trace IDs
- Business context (user tier, feature flags) must be passed explicitly
- Request routing decisions cannot be based on upstream context

> **Reference:** For baggage implementation details, see [telemetry/README.md - Section 5: Progressive Disclosure](https://github.com/truvaagents/truva-g3/blob/main/telemetry/README.md#5-progressive-disclosure-from-simple-to-advanced).

### When to Use Advanced Telemetry

| Feature | Use When | Skip When |
|---------|----------|-----------|
| Custom Metrics | The capability has outcomes or results beyond success and failure, or you need alerting on specific thresholds | Call counts, latency and HTTP status are enough: the framework already records them |
| GetTraceContext | Exposing trace IDs to clients/external systems | All tracing is internal |
| SetSpanAttributes | Rich business context aids debugging | Simple request/response flows |
| RecordToolCall | Tool should appear in unified dashboards | Tool is internal/temporary |
| Baggage Propagation | Cross-service context is needed | Tool has no downstream dependencies |

### Extending the Handler with Trace Context

Keep the single completion owner in [Step 4](#6-step-4-implement-handlers).
Add these lines before writing the response when callers need a trace ID:

```go
tc := telemetry.GetTraceContext(ctx)
if tc.TraceID != "" {
    w.Header().Set("X-Trace-ID", tc.TraceID)
}
telemetry.SetSpanAttributes(ctx,
    attribute.String("truvag3.tool.name", "your-tool"),
    attribute.String("truvag3.capability", "get_data"),
)
```

If caller attribution is needed, add `EmitWithContext` to that handler's deferred
completion block. Do not add another `RecordToolCall`: Step 4 already owns it.
A successful response write records local delivery, not proof that the caller
received the result. Never retry a completed mutation merely because its response
could not be written.

---

## Quick Reference: File Templates

### Minimal Tool Implementation

This is a capability-registration sketch, not a conformant deployment template.
It omits error handling, bounded decoding, signal-driven shutdown and
observability. Use §§3–9 and the checklists when implementing a runnable tool.

```go
// main.go
package main

import (
    "context"
    "encoding/json"
    "net/http"
    "os"
    "strconv"

    "github.com/truvaagents/truva-g3/core"
)

type MinimalTool struct {
    *core.BaseTool
}

func main() {
    tool := &MinimalTool{BaseTool: core.NewTool("minimal")}

    tool.RegisterCapability(core.Capability{
        Name:        "hello",
        Description: "Returns a greeting. Required: name (string).",
        InputTypes:  []string{"json"},
        OutputTypes: []string{"json"},
        Handler: func(w http.ResponseWriter, r *http.Request) {
            var req struct{ Name string `json:"name"` }
            json.NewDecoder(r.Body).Decode(&req)

            w.Header().Set("Content-Type", "application/json")
            response := core.ToolResponse{
                Success: true,
                Data: map[string]string{
                    "message": "Hello, " + req.Name,
                },
            }
            json.NewEncoder(w).Encode(response)
        },
        InputSummary: &core.SchemaSummary{
            RequiredFields: []core.FieldHint{
                {Name: "name", Type: "string", Example: "World", Description: "Name to greet"},
            },
        },
    })

    port := 8080
    if p, err := strconv.Atoi(os.Getenv("PORT")); err == nil {
        port = p
    }

    framework, _ := core.NewFramework(tool,
        core.WithPort(port),
        core.WithRedisURL(os.Getenv("REDIS_URL")),
        core.WithDiscovery(true, "redis"),
    )

    framework.Run(context.Background())
}
```

### Response Types

TruvaG3 provides standard response structures for consistency:

```go
// core.ToolResponse wraps successful and error responses
type ToolResponse struct {
    Success bool        `json:"success"`
    Data    interface{} `json:"data,omitempty"`
    Error   *ToolError  `json:"error,omitempty"`
}

// core.ToolError provides structured error information
type ToolError struct {
    Code      string        `json:"code"`      // Error code (e.g., "INVALID_REQUEST", "API_ERROR")
    Message   string        `json:"message"`   // Human-readable message
    Category  ErrorCategory `json:"category"`  // Classification for orchestrator routing
    Retryable bool          `json:"retryable"` // Permission for policy-eligible same-step retries
    Details   map[string]string `json:"details,omitempty"` // Additional context (e.g., "retry_after", "hint")
}
```

**Note:** Raw JSON success responses can be consumed without `core.ToolResponse`. Structured retry permission is recognized only in an error envelope with `success:false` and an object-valued `error`; a top-level `retryable` field in arbitrary JSON is not that contract.

`Retryable:false` stops all executor-local retries, including unchanged transient
retries and semantic correction. The field has no `omitempty`: leaving it unset
in Go still emits an explicit refusal. Set true when retry is safe; this permits,
but does not force, the executor's status- and budget-dependent retry policy.
Transient HTTP 408/429/5xx retries preserve admitted inputs. Eligible
non-transient 4xx may receive a corrected request, but are never resent unchanged.
Supply useful bounded correction hints where appropriate. Later planner recovery
is separate and is not guaranteed when iterative planning is disabled or its
budget is exhausted.

**Error responses:** Classify local and upstream failures separately, then use one response writer that observes delivery errors. See [Step 4: Implement Handlers](#6-step-4-implement-handlers) for the implementation pattern and [Best Practices: Error Handling](#error-handling) for when to use which.

---

## See Also

### Core Documentation
- [TOOL_SCHEMA_DISCOVERY_GUIDE.md](TOOL_SCHEMA_DISCOVERY_GUIDE.md) - Deep dive into AI payload generation
- [core/README.md](https://github.com/truvaagents/truva-g3/blob/main/core/README.md) - Framework architecture reference

### Telemetry & Observability
- [DISTRIBUTED_TRACING_GUIDE.md](../observability/DISTRIBUTED_TRACING_GUIDE.md) - Complete tracing implementation
  - [Section 6: Server-Side TracingMiddleware](../observability/DISTRIBUTED_TRACING_GUIDE.md#6-implementation-server-side-tracingmiddleware)
  - [Section 7: Client-Side TracedHTTPClient](../observability/DISTRIBUTED_TRACING_GUIDE.md#7-implementation-client-side-tracedhttpclient)
  - [Section 11: Required Patterns for Framework-Level Tracing](../observability/DISTRIBUTED_TRACING_GUIDE.md#11-required-patterns-for-framework-level-tracing)
  - [Section 14: Quick Reference](../observability/DISTRIBUTED_TRACING_GUIDE.md#14-quick-reference)
- [LOGGING_IMPLEMENTATION_GUIDE.md](../observability/LOGGING_IMPLEMENTATION_GUIDE.md) - Logging patterns and standards
  - [Section 5: Where to Use Each Logger Method](../observability/LOGGING_IMPLEMENTATION_GUIDE.md#5-where-to-use-each-logger-method)
  - [Section 7: Tool Logging Complete Example](../observability/LOGGING_IMPLEMENTATION_GUIDE.md#7-tool-logging-complete-example)
  - [Section 8: Handler Logging with Trace Correlation](../observability/LOGGING_IMPLEMENTATION_GUIDE.md#8-handler-logging-with-trace-correlation)
  - [Section 10: Structured Logging Field Naming Standards](../observability/LOGGING_IMPLEMENTATION_GUIDE.md#10-structured-logging-field-naming-standards)
- [telemetry/README.md](https://github.com/truvaagents/truva-g3/blob/main/telemetry/README.md) - Telemetry module API reference

### Reference Implementations

| Tool | Key Features | HTTP Client Tracing |
|------|--------------|---------------------|
| [examples/stock-market-tool](https://github.com/truvaagents/truva-g3/tree/main/examples/stock-market-tool) | Separate API client file (`finnhub_client.go`), mock data fallback, Finnhub integration | Plain `http.Client` (external API) |
| [examples/weather-tool-v2](https://github.com/truvaagents/truva-g3/tree/main/examples/weather-tool-v2) | Embedded HTTP calls in handlers, `core.ToolResponse` wrapper, coordinate validation | `otelhttp.NewTransport()` |
| [examples/agent-with-telemetry](https://github.com/truvaagents/truva-g3/tree/main/examples/agent-with-telemetry) | **Recommended pattern**: `telemetry.NewTracedHTTPClientWithTransport()` | Traced client (for TruvaG3 service calls) |

> **Best Practice:** Use `telemetry.NewTracedHTTPClient*()` when your tool calls other TruvaG3 services. Use plain `http.Client` when calling external third-party APIs.
