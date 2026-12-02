# AI-Powered Payload Generation Guide

Use capability descriptions and field hints to help an agent construct tool
payloads. Validate requests in the tool handler; AI output and discovery metadata
do not enforce a tool's input contract by themselves.

This guide describes the current source checkout. It distinguishes framework APIs
from application-owned generation, schema fetching, validation, and dispatch.
For provider configuration, see the [AI provider setup guide](AI_PROVIDERS_SETUP_GUIDE.md).

## 📚 Table of Contents

- [The three phases](#-the-solution-3-phase-progressive-enhancement)
- [Descriptions](#-phase-1-description-based-generation-always-present)
- [Field hints](#-phase-2-field-hint-based-generation-recommended)
- [Schema validation](#-phase-3-schema-based-validation-optional)
- [Tool implementation](#️-implementation-guide-for-tool-developers)
- [Agent implementation](#-implementation-guide-for-agent-developers)
- [Runtime flow](#️-how-it-works-under-the-hood)
- [Performance](#-performance-characteristics)
- [Best practices](#-best-practices)
- [Common patterns](#-common-patterns-and-solutions)
- [Troubleshooting](#-troubleshooting)

## 🎯 What Is This and Why Should You Care?

A request such as “weather in London” does not tell an agent whether a tool expects
`location`, `city`, or `place`. Publish the input contract with the capability so
the agent can use the tool's actual field names.

## 🔍 The Problem We're Solving

Tool descriptions, discovery metadata, AI-generated JSON, and server-side
validation serve different purposes. A successful model call can still produce
an invalid payload. Valid JSON alone does not establish required fields, types,
enums, authorization, or business rules.

## 🚀 The Solution: 3-Phase Progressive Enhancement

| Phase | Framework support | Application responsibility |
|---|---|---|
| 1: Description | `core.Capability.Description` is available through discovery | Describe the capability and use that description in prompts |
| 2: Field hints | `InputSummary` and `OutputSummary` carry `core.FieldHint` metadata | Publish accurate fields; choose the information included in custom prompts |
| 3: Schema validation | An input summary creates a schema endpoint; `core.SchemaCache` can store fetched schemas | Fetch schemas, invoke a validator, and decide how validation failures affect dispatch |

`TRUVAG3_VALIDATE_PAYLOADS` is used by examples that implement a validation path.
Setting it does not install a validator or make every framework tool call validate.
The built-in orchestrator has its own planning and execution checks; this guide's
custom payload generator is not that orchestrator.

## 📝 Phase 1: Description-Based Generation (Always Present)

### How to Write Great Phase 1 Descriptions

State the action and the exact field names. Describe defaults only when the
handler actually applies them.

```go
capability := core.Capability{
    Name: "current_weather",
    Description: "Returns demonstration weather data for a location. " +
        "Required: location (city name). " +
        "Optional: units (metric/imperial, default: metric).",
    InputTypes:  []string{"json"},
    OutputTypes: []string{"json"},
}
```

This is a metadata fragment. The complete tool below also supplies the HTTP handler.
Descriptions guide generation; they do not guarantee correct output.

## 🎯 Phase 2: Field-Hint-Based Generation (Recommended)

### The SchemaSummary and FieldHint Structs

Use these public types from `core`; do not redefine them in your application.
`Example` is a **string**, including for boolean, numeric, object, and array hints.

```go
summary := &core.SchemaSummary{
    RequiredFields: []core.FieldHint{
        {Name: "location", Type: "string", Example: "London", Description: "City name"},
    },
    OptionalFields: []core.FieldHint{
        {Name: "units", Type: "string", Example: "metric", Description: "metric or imperial"},
    },
}
```

### Agent Usage - Phase 2

The built-in planner catalog renders input field names, types, requiredness, and
descriptions. It does **not** render `FieldHint.Example`. Output fields use compact
`name:type` hints; rich output descriptions and examples remain metadata.

The custom prompt builder in the agent implementation below includes input
examples explicitly. That behavior belongs to the builder, not automatically to
every framework prompt.

### Step 2b: Add Output Schema (OutputSummary)

`OutputSummary` describes response fields. The orchestrator uses this metadata
when checking output paths referenced by DAG plans. It does not validate a
handler's response body against a JSON Schema. Keep the summary aligned with the
actual response, including any envelope such as `data` or `result`.

```go
output := &core.SchemaSummary{
    RequiredFields: []core.FieldHint{
        {Name: "temperature", Type: "number", Description: "Temperature in the requested units"},
    },
}
```

## 🔒 Phase 3: Schema-Based Validation (Optional)

### Tool Implementation - Phase 3

For a capability with a non-nil `InputSummary`, registration creates a GET schema
endpoint at `<capability.Endpoint>/schema`. With the default capability path:

```text
GET /api/capabilities/current_weather/schema
```

The generated document uses JSON Schema draft-07, with an object root,
`properties`, required field names when present, and `additionalProperties: false`.
Each property contains the hint's `type`, optional description, and optional
`examples` string array. It also includes the capability title and description.

The summary cannot represent enum constraints, numeric bounds, nested properties,
or array item schemas. Writing those restrictions in a description does not create
schema keywords. Enforce them in the handler and, when needed, an application-owned
schema and validator. A generated schema endpoint does not activate request validation.

### Agent Implementation - Phase 3

An agent that validates before dispatch must:

1. Read the selected capability's `SchemaEndpoint` from discovery.
2. Fetch the schema through its HTTP client, preserving the request context and
   applying its timeout and authentication policy.
3. Optionally cache it using `core.SchemaCache.Get` and `Set`.
4. Run a JSON Schema validator and decide whether failures block dispatch.

The [research agent's schema helpers](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-example/orchestration.go)
illustrate fetching and caching. Its validator checks required fields and unexpected
keys only; it does not implement full JSON Schema type, format, or nested validation.
The example continues without validation when schema fetching fails. The stricter
helper below demonstrates a different, explicit application policy.

### Environment Variables - Phase 3

For an application implementing the flag, such as the research agent:

```bash
export TRUVAG3_VALIDATE_PAYLOADS=true
# Optional schema caching requires a reachable Redis/Valkey backend.
export REDIS_URL=redis://localhost:6379
```

Redis is needed for `core.NewSchemaCache`, not for JSON Schema validation itself.
Use the framework's Redis connection configuration for topology and DB-0 rules;
see the [environment guide](../reference/ENVIRONMENT_VARIABLES_GUIDE.md).

### Schema Cache Options

Given a framework-configured `redisClient`, choose a TTL and prefix:

```go
cache := core.NewSchemaCache(redisClient,
    core.WithTTL(1*time.Hour),
    core.WithPrefix("myapp:schema:"),
)
```

Defaults are a 24-hour TTL and the literal `truvag3:schema:` prefix. Entries are
keyed by prefix, tool name, and capability name. The schema cache does not derive
its prefix automatically from a Redis keyspace or namespace. Supply `WithPrefix`
when deployments must isolate entries. The application owns and closes the Redis
client; the cache interface has no `Close` method.

### Schema Cache Statistics

```go
stats := cache.Stats()
```

`hits`, `misses`, and `total_lookups` are process-local counters. `hit_rate` is
included only after at least one lookup. Redis errors and corrupt cached JSON
count as misses. Entries are shared through Redis; the counters are not shared
across replicas. Cache hits still perform Redis I/O and decode JSON.

## 🛠️ Implementation Guide for Tool Developers

### Complete Tool Example

This example returns **mock weather**, validates `location` and `units` in the
handler, and publishes input and output hints. The development telemetry profile
is illustrative; use your deployment's profile and exporter configuration in a
real application. The framework supplies discovery configuration from its normal
environment settings.

```go
package main

import (
    "context"
    "encoding/json"
    "log"
    "os"
    "os/signal"
    "syscall"
    "time"
    "net/http"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

type WeatherTool struct {
    *core.BaseTool
}

func NewWeatherTool() *WeatherTool {
    tool := &WeatherTool{
        BaseTool: core.NewTool("weather-service"),
    }
    tool.registerCapabilities()
    return tool
}

func (w *WeatherTool) registerCapabilities() {
    // Register metadata and a handler; validation stays in the handler.
    w.RegisterCapability(core.Capability{
        Name: "current_weather",

        // Phase 1: Clear description
        Description: "Returns demonstration weather data for a location. " +
                     "Required: location (city name). " +
                     "Optional: units (metric/imperial, default: metric).",

        InputTypes:  []string{"json"},
        OutputTypes: []string{"json"},
        Handler:     w.handleCurrentWeather,

        // Phase 2: Field hints
        InputSummary: &core.SchemaSummary{
            RequiredFields: []core.FieldHint{
                {
                    Name:        "location",
                    Type:        "string",
                    Example:     "London",
                    Description: "City name",
                },
            },
            OptionalFields: []core.FieldHint{
                {
                    Name:        "units",
                    Type:        "string",
                    Example:     "metric",
                    Description: "Temperature unit: metric or imperial",
                },
            },
        },

        // Output schema: Declares what fields this capability returns
        // Used by the orchestrator to validate referenced output paths in DAG plans.
        OutputSummary: &core.SchemaSummary{
            RequiredFields: []core.FieldHint{
                {Name: "location", Type: "string", Description: "Requested location"},
                {Name: "temperature", Type: "number", Description: "Current temperature"},
                {Name: "units", Type: "string", Description: "Temperature units (metric/imperial)"},
                {Name: "condition", Type: "string", Description: "Weather condition description"},
            },
        },
        // Phase 3: Schema endpoint auto-generated by framework
    })
}

func (w *WeatherTool) handleCurrentWeather(writer http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        writer.Header().Set("Allow", http.MethodPost)
        http.Error(writer, "Use POST", http.StatusMethodNotAllowed)
        return
    }
    var req struct {
        Location string `json:"location"`
        Units    string `json:"units"`
    }

    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        http.Error(writer, "Invalid request", http.StatusBadRequest)
        return
    }

    if req.Location == "" {
        http.Error(writer, "location is required", http.StatusBadRequest)
        return
    }

    // Default units
    if req.Units == "" {
        req.Units = "metric"
    }

    if req.Units != "metric" && req.Units != "imperial" {
        http.Error(writer, "units must be metric or imperial", http.StatusBadRequest)
        return
    }
    temperature := 22.0
    if req.Units == "imperial" {
        temperature = 71.6
    }

    // Mock weather data; no weather API is called.
    response := map[string]interface{}{
        "location":    req.Location,
        "temperature": temperature,
        "units":       req.Units,
        "condition":   "Partly cloudy",
    }

    writer.Header().Set("Content-Type", "application/json")
    if err := json.NewEncoder(writer).Encode(response); err != nil {
        w.Logger.ErrorWithContext(r.Context(), "Weather response encoding failed", map[string]any{
            "operation": "current_weather",
        })
    }
}

func main() {
    if err := run(); err != nil {
        log.Fatal(err)
    }
}

func run() error {
    config := telemetry.UseProfile(telemetry.ProfileDevelopment)
    config.ServiceName = "weather-service"
    if err := telemetry.Initialize(config); err != nil {
        return err
    }
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        if err := telemetry.Shutdown(ctx); err != nil {
            log.Print("Telemetry shutdown failed")
        }
    }()

    tool := NewWeatherTool()
    framework, err := core.NewFramework(tool,
        core.WithPort(8080),
        core.WithMiddleware(telemetry.TracingMiddleware("weather-service")),
    )
    if err != nil {
        return err
    }
    ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer cancel()
    return framework.Run(ctx)
}
```

## 🤖 Implementation Guide for Agent Developers

This section guides you through implementing the 3-phase approach in your AI agents.

### Step 1: Basic Agent Setup

The fragments in Steps 1–4 belong in one application package. They show
construction, discovery, payload generation, and validation wiring. Register
your application's HTTP capabilities separately and initialize telemetry at
its composition root, as in the tool example above. For an end-to-end agent,
see the linked example at the end of this section.

```go
package main

import (
    "context"
    "encoding/json"
    "fmt"
    "os"

    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"
)

type ResearchAgent struct {
    *core.BaseAgent
    aiClient core.AIClient
}

func NewResearchAgent() *ResearchAgent {
    return &ResearchAgent{
        BaseAgent: core.NewBaseAgent("research-agent"),
    }
}
```

### Step 2: Tool Discovery

Discover tools and their capabilities:

```go
func (a *ResearchAgent) discoverTools(ctx context.Context) ([]*core.ServiceInfo, error) {
    // Discover all available tools (gets Phase 1 + Phase 2 data)
    tools, err := a.Discover(ctx, core.DiscoveryFilter{Type: core.ComponentTypeTool})
    if err != nil {
        return nil, fmt.Errorf("tool discovery failed: %w", err)
    }

    // Each tool has capabilities with:
    // - Phase 1: Description
    // - Phase 2: InputSummary (if provided)

    a.Logger.InfoWithContext(ctx, "Discovered tools", map[string]interface{}{
        "operation": "discover_research_tools",
        "count":     len(tools),
    })

    return tools, nil
}
```

### Step 3: AI Payload Generation (Phase 1 + 2)

Generate payloads using AI with automatic phase selection:

```go
func (a *ResearchAgent) generatePayloadWithAI(ctx context.Context, userRequest string, capability *core.Capability) (map[string]interface{}, error) {
    var prompt string

    if capability == nil {
        return nil, fmt.Errorf("capability is required")
    }

    // Automatic phase selection
    if capability.InputSummary != nil {
        // Phase 2: Use field hints
        prompt = a.buildPhase2Prompt(userRequest, capability)
        a.Logger.DebugWithContext(ctx, "Using Phase 2 payload generation", map[string]interface{}{
            "operation": "generate_tool_payload",
            "capability": capability.Name,
        })
    } else {
        // Phase 1: Fall back to the description
        prompt = a.buildPhase1Prompt(userRequest, capability)
        a.Logger.DebugWithContext(ctx, "Using Phase 1 payload generation", map[string]interface{}{
            "operation": "generate_tool_payload",
            "capability": capability.Name,
        })
    }

    // Generate payload with AI
    response, err := a.aiClient.GenerateResponse(ctx, prompt, &core.AIOptions{
        ReasoningEffort: "low",
        ResponseFormat:  "json",
        MaxTokens:       512,
    })
    if err != nil {
        return nil, fmt.Errorf("AI generation failed: %w", err)
    }

    // Native OpenAI uses "stop" for Chat Completions and "completed" for Responses.
    if response == nil || (response.FinishReason != "stop" && response.FinishReason != "completed") {
        return nil, fmt.Errorf("tool payload generation did not complete")
    }
    if response.ContentSource != core.AIContentSourceFinal {
        return nil, fmt.Errorf("tool payload must come from final answer content")
    }
    var payload map[string]interface{}
    if err := json.Unmarshal([]byte(response.Content), &payload); err != nil {
        return nil, fmt.Errorf("failed to parse AI payload: %w", err)
    }
    if payload == nil {
        return nil, fmt.Errorf("tool payload must be a JSON object")
    }
    return payload, nil
}

// Phase 1 prompt builder
func (a *ResearchAgent) buildPhase1Prompt(userRequest string, capability *core.Capability) string {
    return fmt.Sprintf(`You are a JSON payload generator for tool APIs.

Tool Capability: %s
Description: %s

User Request: %s

Generate ONLY a valid JSON object (no markdown, no explanation):`,
        capability.Name, capability.Description, userRequest)
}

// Phase 2 prompt builder
func (a *ResearchAgent) buildPhase2Prompt(userRequest string, capability *core.Capability) string {
    prompt := fmt.Sprintf(`Generate a JSON payload for calling a tool capability.

Tool Capability: %s
Description: %s

Required fields:
`, capability.Name, capability.Description)

    for _, field := range capability.InputSummary.RequiredFields {
        prompt += fmt.Sprintf("  - %s (%s): %s", field.Name, field.Type, field.Description)
        if field.Example != "" {
            prompt += fmt.Sprintf(" [example: %s]", field.Example)
        }
        prompt += "\n"
    }

    if len(capability.InputSummary.OptionalFields) > 0 {
        prompt += "\nOptional fields:\n"
        for _, field := range capability.InputSummary.OptionalFields {
            prompt += fmt.Sprintf("  - %s (%s): %s", field.Name, field.Type, field.Description)
            if field.Example != "" {
                prompt += fmt.Sprintf(" [example: %s]", field.Example)
            }
            prompt += "\n"
        }
    }

    prompt += fmt.Sprintf(`
User Request: %s

Generate ONLY a valid JSON object using the exact field names shown above:`, userRequest)

    return prompt
}
```

### Step 4: Runtime Wiring and Optional Validation

Create the framework host before constructing the AI client so it receives the
installed logger. Initialize telemetry in the application entry point, as in
the tool example. The schema cache is optional; attach it with a Redis client that
the application owns. This example uses the framework's DB 0 Redis/Valkey
connection configuration and closes the cache client after shutdown.

```go
func runResearchAgent(ctx context.Context, agent *ResearchAgent, profile core.RedisConnectionConfig) error {
    framework, err := core.NewFramework(agent,
        core.WithPort(8090),
        core.WithRedisConnection(profile),
        core.WithMiddleware(telemetry.TracingMiddleware("research-agent")),
    )
    if err != nil {
        return err
    }

    // Build the AI client after NewFramework has installed the agent's logger.
    // Initialize telemetry in main before calling this function.
    // OPENAI_API_KEY configures the linked provider.
    agent.aiClient, err = ai.NewClient(
        ai.WithProviderAlias("openai"),
        ai.WithModel("default"),
        ai.WithLogger(agent.Logger),
        ai.WithTelemetry(telemetry.GetTelemetryProvider()),
    )
    if err != nil {
        return err
    }

    if os.Getenv(core.EnvValidatePayloads) == "true" {
        redisClient, err := core.NewRedisUniversalClient(profile)
        if err != nil {
            agent.Logger.WarnWithContext(ctx, "Schema cache unavailable", map[string]any{
                "operation": "initialize_schema_cache",
            })
        } else {
            defer redisClient.Close()
            agent.SchemaCache = core.NewSchemaCache(redisClient)
        }
    }
    return framework.Run(ctx)
}
```

The cache stores schemas; attaching it does not perform validation. Fetch the
selected capability's schema through your HTTP client, optionally reuse it via
`agent.SchemaCache.Get/Set`, and pass it to your JSON Schema validator before
dispatch. This helper makes the application-owned validation step explicit:

```go
type PayloadValidator func(payload, schema map[string]interface{}) error

func (a *ResearchAgent) prepareValidatedPayload(
    ctx context.Context,
    userRequest string,
    capability *core.Capability,
    schema map[string]interface{},
    validate PayloadValidator,
) (map[string]interface{}, error) {
    payload, err := a.generatePayloadWithAI(ctx, userRequest, capability)
    if err != nil {
        return nil, err
    }
    if os.Getenv(core.EnvValidatePayloads) == "true" {
        if schema == nil || validate == nil {
            return nil, fmt.Errorf("schema and validator are required when validation is enabled")
        }
        if err := validate(payload, schema); err != nil {
            return nil, fmt.Errorf("payload validation failed: %w", err)
        }
    }
    return payload, nil
}
```

This helper fails if requested validation cannot run. The application chooses
that policy and owns tool selection, schema fetching, HTTP dispatch, and
response handling.

### Complete Agent Example

See the [research agent](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-example/README.md) for a runnable
application. Its [schema helper](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-example/orchestration.go)
checks required fields and unexpected keys; it is not a complete JSON Schema
validator. Use a full validator when types, formats, or nested constraints
must be enforced.


## ⚙️ How It Works Under the Hood

For the custom agent above, the application owns this sequence:

```text
Discover tools → select a capability → build a prompt → call the model
    → check completion → parse a JSON object
    → optionally fetch/cache a schema and validate
    → dispatch through the application's HTTP client → handle the response
```

Discovery supplies metadata. It neither generates the payload nor sends the tool
request. Pass the incoming request context through generation, schema fetching,
and dispatch. Initialize telemetry in the application composition root and use
context-aware logging inside request paths.

## 📊 Performance Characteristics

Measure payload accuracy, token use, schema-fetch latency, Redis latency, and
validation time with your model and workload. This guide does not establish a
benchmark or an accuracy guarantee.

| Operation | Cost to account for |
|---|---|
| Larger descriptions and hints | Discovery payload size and prompt tokens |
| Model generation | Provider latency, input/output tokens, selected service tier |
| Schema cache miss | Schema HTTP request, JSON decoding, and optional Redis write |
| Schema cache hit | Redis read and JSON decoding |
| Validation | Validator setup/execution and schema complexity |

Cache expiry, Redis errors, deployments with different prefixes, and schema
changes can cause additional fetches. A cache hit has nonzero cost.

## 🎓 Best Practices

- Make metadata match the handler's real input and response shapes.
- Validate in the tool handler even when an agent validates before dispatch.
- Treat model completion status, JSON parsing, schema validation, and business
  validation as separate checks. Structured output support does not remove all
  failure paths; see the [prompting guide](EFFECTIVE_PROMPTS_GUIDE.md).
- Keep provider policy and configuration in the AI module; applications consume
  `core.AIClient` or `core.AIRequestClient` rather than constructing provider HTTP bodies.
- Initialize telemetry before constructing long-lived clients. Propagate context
  and use operation fields without logging prompts, payloads, or credentials.

## 🔧 Common Patterns and Solutions

### Pattern 1: Complex Nested Objects

A hint with `Type: "object"` declares only the top-level type. It cannot express
nested required fields. Supply a richer application-owned schema and validator,
and validate the nested object in the tool handler.

### Pattern 2: Array Inputs

`Type: "array"` does not describe item types or item counts. Document those
constraints for the agent and enforce them in the handler.

### Pattern 3: Enum Values

A description such as “metric or imperial” guides the model. It is not an `enum`
constraint in the generated schema. The complete weather handler above enforces
that rule explicitly.

### Pattern 4: Multi-Tenant Schema Caching

Use separate, stable cache prefixes when tool names can refer to different
schemas in different tenants. All replicas sharing a schema cache must agree on
the prefix. A cache prefix is naming isolation, not an authorization boundary.

### Pattern 5: Conditional Validation

The application decides which calls require validation and whether a missing
schema blocks a call. The helper above rejects missing schemas or validators
when its validation flag is enabled. Keep this policy explicit.

## 🐛 Troubleshooting

| Symptom | Check |
|---|---|
| Wrong field names | Ensure `InputSummary` matches the handler and the prompt builder actually consumes it |
| Cache always misses | Verify Redis connectivity, TTL, prefix, tool/capability names, and schema write errors |
| Invalid values pass validation | Check whether the validator supports the needed keywords and whether the schema contains those constraints |
| Model output is truncated or not JSON | Inspect the completion status before parsing; choose provider-supported output controls and budgets |
| Schema endpoint is missing | Confirm registration supplied a non-nil `InputSummary`; use the discovered `SchemaEndpoint` |
| Validation flag has no effect | Confirm the application implements and invokes a validation path; the flag alone is insufficient |

## 📝 Summary

Descriptions and hints guide generation. Schema endpoints and caches provide
building blocks for application-owned validation. Tool handlers remain
responsible for their input contracts.

### Next Steps

- [Tool development](TOOL_DEVELOPMENT_GUIDE.md)
- [Agent development](AGENT_DEVELOPMENT_GUIDE.md)
- [Research agent example](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-example/README.md)
- [Distributed tracing](../observability/DISTRIBUTED_TRACING_GUIDE.md)
- [Logging](../observability/LOGGING_IMPLEMENTATION_GUIDE.md)
