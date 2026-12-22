# TruvaG3 Agent Development Guide

This guide provides a comprehensive, step-by-step tutorial for developing **agents** in the TruvaG3 framework. Agents are active components that use AI-powered orchestration to coordinate multiple tools and provide intelligent responses to natural language queries.

## Using this guide with scaffolds

This guide governs agent implementation. The prompts under `examples/my-*/`
and reference-example code are supporting material and do not override it.
Follow the specialist guides linked here for their tracing, logging, metrics,
schema, skills, configuration, limits and approval contracts. Report stale or
contradictory snippets instead of copying them. Review actual changed code
against these documents and affected module architecture before deployment;
record code locations, findings, resolutions and verification in `plan.md`.
A plan review or successful live response alone does not prove that the code
follows these guides.
Complete the [before implementation checklist](#before-implementation-checklist)
before writing agent code.

## Table of Contents

- [Before implementation checklist](#before-implementation-checklist)

1. [Understanding Agents in TruvaG3](#1-understanding-agents-in-truvag3)
2. [Choosing Your Agent Type](#2-choosing-your-agent-type)
3. [Project Structure](#3-project-structure)
4. [Step 1: Create the Agent Struct](#4-step-1-create-the-agent-struct)
5. [Step 2: Configure the Orchestrator](#5-step-2-configure-the-orchestrator)
   - [Initialize the orchestrator and choose how to authorize calls](#initializeorchestrator-method)
   - [Optional: Enable Agent Skills](#optional-enable-agent-skills)
6. [Step 3: Register Capabilities](#6-step-3-register-capabilities)
7. [Step 4: Implement Handlers](#7-step-4-implement-handlers)
   - [Run orchestration more than once in a handler](#run-orchestration-more-than-once-in-a-handler)
   - [Verify the caller before running a tool](#verify-the-caller-before-running-a-tool)
   - [Non-streaming handler](#non-streaming-handler-processrequest)
   - [Report a protected call failure](#report-a-protected-call-failure)
8. [Step 5: Add SSE Streaming (Streaming Agents Only)](#8-step-5-add-sse-streaming-streaming-agents-only)
   - [SSE handler](#sse-handler)
9. [Step 6: Add Session Management (Chat Agents Only)](#9-step-6-add-session-management-chat-agents-only)
10. [Step 7: Create the Main Entry Point](#10-step-7-create-the-main-entry-point)
   - [Background Jobs: `core.Runnable` and `framework.RegisterRunnable`](#background-jobs-corerunnable-and-frameworkregisterrunnable)
11. [Step 8: Add Deployment Files](#11-step-8-add-deployment-files)
   - [Agent-owned skill packages](#agent-owned-skill-packages)
12. [Logging and Observability](#12-logging-and-observability)
13. [Distributed Tracing](#13-distributed-tracing)
14. [Testing Your Agent](#14-testing-your-agent)
   - [Test Agent Skills](#test-agent-skills)
15. [Adding Human-in-the-Loop (HITL) Approval](#15-adding-human-in-the-loop-hitl-approval)
   - 15.1 [When to Use HITL](#151-when-to-use-hitl)
   - 15.2 [Resume Context: The Critical Contract](#152-resume-context-the-critical-contract)
   - 15.3 [Common Pitfall: Manual Context Setup](#153-common-pitfall-manual-context-setup)
16. [Best Practices](#16-best-practices)
17. [Troubleshooting](#17-troubleshooting)
18. [Quick Reference](#18-quick-reference)

---

## Before implementation checklist

Use this checklist before creating an agent or changing how it runs. Record
choices and planned checks in `plan.md`. Mark items that do not apply as **N/A**
and explain why.

Checking a planning item does not prove that the code works. Verify the code
before deployment. Use only the features the agent needs; skills, HITL, queues,
separate API/worker deployments and new test suites are not required for every agent.

### Decisions to record

- [ ] **Read the required guides and interface rules.** Read the nearest `AGENTS.md`, this guide,
  [Framework Design Principles](https://github.com/truvaagents/truva-g3/blob/main/FRAMEWORK_DESIGN_PRINCIPLES.md) and affected
  module `ARCHITECTURE.md` files. Consult the
  [tracing](../observability/DISTRIBUTED_TRACING_GUIDE.md),
  [logging](../observability/LOGGING_IMPLEMENTATION_GUIDE.md),
  [metrics](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#metric-type-mapping),
  [prompting](EFFECTIVE_PROMPTS_GUIDE.md),
  [schema](TOOL_SCHEMA_DISCOVERY_GUIDE.md),
  [configuration](../reference/ENVIRONMENT_VARIABLES_GUIDE.md) and
  [limits](../reference/LIMITS_CHEATSHEET.md) contracts. Add the
  [skills](../orchestration/AGENT_SKILLS_GUIDE.md),
  [backend composition](../orchestration/ORCHESTRATION_BACKEND_PORTABILITY_GUIDE.md),
  [async](../orchestration/ASYNC_ORCHESTRATION_GUIDE.md),
  [scheduling](../orchestration/SCHEDULED_TASKS_GUIDE.md) and
  [HITL](../orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md) guides when applicable.
  If your agent makes authenticated calls to tools or other agents, read
  the [Security Implementation Guide](../operations/SECURITY_IMPLEMENTATION_GUIDE.md)
  before deciding how to verify users and renew credentials.
- [ ] **Decide who can approve each action.** Which calls need a person's
  approval? Which need a [current credential for each attempt](#initializeorchestrator-method)?
  The built-in orchestrator can't combine its approval checkpoints
  with a credential provider. If a task requires both, review the
  [approval limits](#151-when-to-use-hitl) before choosing your design.
  Keep mandatory approvals in place.
- [ ] **Choose how the agent runs.** Identify the entry points: HTTP JSON,
  server-sent events (SSE), webhooks, queues, scheduled work or calls from other
  agents. For queued work, choose one process or separate API and worker
  processes. List the backends each process needs and who closes their clients.
  Distinguish jobs run by the agent from requests sent by the scheduled executor.
- [ ] **Define capability and result contracts.** List public versus internal
  capabilities, input/output schemas and self-delegation exclusions. Define
  acceptance, completion, clarification and approval outcomes as applicable.
  Decide which failed checks allow a [partial report](#deliver-a-diagnostic-report-when-some-checks-fail)
  and which must block dependent actions. A synchronous delegated capability
  must return its completed outcome or an explicit failure. Reserve HTTP 202
  task receipts for a documented asynchronous submission contract. Do not switch a synchronous call
  to polling after a short wait. For external writes, define the application's
  authorization policy, retry/idempotency rules and evidence of completion. Decide how to
  reconcile an uncertain result without blindly repeating the action; these
  application decisions are not guarantees supplied by prompts or skills.
- [ ] **Plan startup and shutdown.** Identify who creates and closes each client
  and backend. Declare metrics before telemetry starts; initialize telemetry before
  AI clients. Give helpers the configured logger before they use it, including in
  workers without a framework server. Keep startup diagnostics until they can be
  logged. Check primary and fallback provider paths. Use `core.Runnable` for
  background jobs. Test that cancellation reaches the operations doing the work.
  Define the shutdown order: finish or record task outcomes, stop orchestration,
  close backends, then flush telemetry. Allow enough HTTP, worker and pod shutdown
  time. A shutdown timeout does not prove that active work stopped.
- [ ] **Resolve configuration, identity and limits.** Use the documented
  configuration resolver, precedence and validation mode; validate agent-owned
  settings and reuse existing keys before adding new ones. Document tunable
  provider/model, input/output, dependency-call and readiness budgets. Preserve
  documented fixed limits and zero/disable semantics. Align framework logger,
  pod `app` and telemetry service identity. Distinguish request, original request,
  parent invocation/step, task, trace, session and conversation IDs across HTTP
  and queues; keep these IDs out of metric labels.
- [ ] **Decide which procedures belong in skills.** Skills are optional. Keep
  stable identity and universal behavior in `PromptConfig`, and request/tool
  data separate from instructions. For skill-owned procedures, specify identities,
  explicit bindings, activation/required policy, registry ownership and setup
  publication. `required` controls failure when a bound candidate cannot be
  resolved, even before activation, and when required active content cannot be
  loaded; it does not force activation. `always` controls activation. Account
  for the deployment override of the
  complete binding list. Verify loading and projection through the actual
  orchestration runtime (fixtures can exercise it); publication alone does not
  prove attachment or authority. Enable stored execution or LLM debug evidence
  deliberately, with the corresponding backends and retention policy.
- [ ] **Plan a portable deployment.** Use the example's `setup.sh` and shared
  helpers; confirm its supported verbs with `help`. Keep the example independent
  of sibling examples. For browser clients, include the CORS and SSE delivery
  contracts. For owned skills, cover every supported deploy/rebuild/rollout path:
  automatic preparation warns on failure, while explicit `skills-sync` and
  `skills-check` remain strict. Match management and runtime datastore settings.
- [ ] **Allocate the next example port.** Check the shared
  [port allocation table](https://github.com/truvaagents/truva-g3/blob/main/examples/README.md#ports) and choose the highest
  allocated example port plus one. Do not skip numbers or reuse an assigned
  port. Add the new row in the same change, and align the code default,
  `.env.example`, Dockerfiles, Kubernetes ports/probes, setup commands and README.
- [ ] **Check reference freshness.** Check the current framework APIs used by
  the chosen patterns. Record stale snippets, conflicting instructions and
  runtime assumptions in `plan.md`, with the governing contract and resolution.
  An example can demonstrate a valid domain feature while its lifecycle or
  observability scaffolding needs correction; assess the specific code copied.
  Test cancellation where the work runs, and check the actual exported metric types.
- [ ] **Define the acceptance evidence.** Map each applicable contract to its
  intended code owner/location and a focused check using the matrix below.
  Plan success, failure and cancellation cases, with offline fixtures separated
  from live provider calls and external writes. Reuse framework instrumentation
  and existing checks; add application observations only at boundaries it owns.

### Evidence to collect

| Area | Acceptance evidence to plan before coding | Contract reference |
| --- | --- | --- |
| Lifecycle | Cancel active work. Check that handlers stop and task outcomes are recorded before backends close. Test shutdown timeouts and cancellation of underlying operations. | [Core resource management](https://github.com/truvaagents/truva-g3/blob/main/core/ARCHITECTURE.md#resource-management); [backend ownership §11](../orchestration/ORCHESTRATION_BACKEND_PORTABILITY_GUIDE.md#11-handle-ownership-and-background-work) |
| Metrics | Check exported metric types, counter changes and durations. Identify which function records each metric. Use a limited set of label values and explicit units. Custom domain metrics are optional. | [Metric type mapping](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#metric-type-mapping); [this guide §12](#12-logging-and-observability) |
| Tracing and delegation | Test configured primary/fallback providers and HTTP/queue paths. Verify caller and conversation IDs. A fresh root has no parent; each child's `parent_request_id` and `parent_step_id` match its immediate caller and invoking step. Keep replay keys in their documented field. Check links for workers that start a separate trace. | [Correlation taxonomy](../observability/DISTRIBUTED_TRACING_GUIDE.md#correlation-taxonomy) · [AI tracing](../observability/DISTRIBUTED_TRACING_GUIDE.md#17-ai-module-distributed-tracing) · [Async tracing](../orchestration/ASYNC_ORCHESTRATION_GUIDE.md#8-distributed-tracing-across-async-boundaries) |
| Registry Viewer, when used | Confirm Root and L1 labels on parent/child executions. Enable execution and LLM debug storage on the agent being checked; set access and retention. In a fresh run, follow the first Planning node in Full Flow to its LLM Calls card. | [Delegated execution navigation](https://github.com/truvaagents/truva-g3/blob/main/examples/registry-viewer-app/README.md#delegated-execution-navigation) · [LLM debug storage](https://github.com/truvaagents/truva-g3/blob/main/examples/registry-viewer-app/README.md#llm-debug-storage) |
| Logging and delivery | Check correlated completion logs for success and failure, with `operation`, `status` and `duration_ms`. Server failures need `ERROR` logs, safe error text and an `error_type` from a limited set of categories. Test write/flush failure separately from completed external actions. Keep credentials and full source/prompt bodies out of ordinary logs and spans. | [Logging checklist](../observability/LOGGING_IMPLEMENTATION_GUIDE.md#logging-checklist-for-new-code) · [SSE delivery](#8-step-5-add-sse-streaming-streaming-agents-only) |
| Liveness and readiness | Prove `/live` avoids dependency I/O. Check only dependencies required by the process role in `/ready`. Stall a dependency and verify the response respects its deadline, including clients that ignore command-context cancellation. | [Handlers and probes](#7-step-4-implement-handlers); [Core shutdown limits](https://github.com/truvaagents/truva-g3/blob/main/core/ARCHITECTURE.md#resource-management) |
| Skills, when used | Verify Git package/publication agreement, effective binding, pinned version/hash and phase-appropriate projection. Test the activation and resource selection modes you use, required-content failures, and version pinning after worker recovery or human approval. Keep skill instruction bodies out of stored lifecycle evidence. | [Skills guide](../orchestration/AGENT_SKILLS_GUIDE.md) · [Worker recovery](../orchestration/AGENT_SKILLS_GUIDE.md#application-managed-recovery-without-a-human-approval) |
| Capability outcomes and external effects | Check schemas, self-call exclusions and task acceptance versus completion. Pass valid and unusable results through the caller's parser and verify the reported outcome. For partial reports, check that the caller shows gaps and blocks actions with unmet prerequisites. Test retries and uncertain writes, plus approval and resume when enabled. | [Capabilities](#6-step-3-register-capabilities) · [Async responsibilities](../orchestration/ASYNC_ORCHESTRATION_GUIDE.md#48-framework-vs-developer-responsibilities) · [HITL](#15-adding-human-in-the-loop-hitl-approval) |
| Configuration and deployment | Check effective precedence, invalid explicit values, selected backend roles, service identity and probe/drain budgets. Validate the setup paths being changed; use the documented skills-specific precedence and publication rules. | [Configuration](../reference/ENVIRONMENT_VARIABLES_GUIDE.md); [limits](../reference/LIMITS_CHEATSHEET.md); [examples instructions](https://github.com/truvaagents/truva-g3/blob/main/examples/AGENTS.md) |

Use focused fixtures and existing framework/helper checks.
Follow the repository's required gates for the code being changed. Before live
deployment/testing, review the actual implementation against the mapped
contracts and record code references, offline results and unresolved findings
in `plan.md`. After any planned live validation, add the observed runtime
evidence before claiming completion; mark checks that were not run explicitly.
Compilation, configuration flags and a successful response do not establish
these acceptance behaviors.

---

## 1. Understanding Agents in TruvaG3

### What is an Agent?

In TruvaG3, an **Agent** is an active component that:
- Uses AI-powered orchestration to coordinate multiple tools
- Processes natural language requests and generates execution plans
- Can discover other components via service discovery (Redis)
- Synthesizes results from multiple tool calls into coherent responses
- Optionally streams responses in real-time via SSE

### Agents vs Tools

| Aspect | Tool | Agent |
|--------|------|-------|
| Base type | `*core.BaseTool` | `*core.BaseAgent` |
| Discovery | Can register, **cannot** discover | Can both register **and** discover |
| Orchestration | Cannot orchestrate | Orchestrates other components via AI |
| AI client | Rarely needed | **Required** for orchestration |
| Purpose | Provide specific capabilities (API wrapper) | Coordinate tools, process natural language |
| Imports | `core`, `telemetry` | `core`, `telemetry`, `ai`, `orchestration` |
| Example | weather-tool, currency-tool | travel-chat-agent, devops-chat-agent |

### Architecture Overview

```
┌──────────────────────────────────────────────────────────────────────┐
│                          Your Agent                                   │
│                                                                       │
│  ┌──────────────────────────────────────────────────────────────────┐ │
│  │                    AI Orchestrator                                │ │
│  │  ┌──────────┐  ┌──────────┐  ┌───────────┐  ┌──────────────┐   │ │
│  │  │ Planner  │  │ Executor │  │ Synthesizer│  │ Error Recovery│   │ │
│  │  │ (LLM)   │→│ (DAG)    │→│ (LLM)      │  │ (4-Layer)    │   │ │
│  │  └──────────┘  └──────────┘  └───────────┘  └──────────────┘   │ │
│  └──────────────────────────────────────────────────────────────────┘ │
│                                │                                      │
│  ┌──────────────┐   ┌──────────▼──────────┐   ┌──────────────────┐  │
│  │ Session Store│   │  Service Discovery  │   │  SSE Handler     │  │
│  │ (DB 0 keys)  │   │  (DB 0 keys)        │   │  (Streaming)     │  │
│  └──────────────┘   └─────────────────────┘   └──────────────────┘  │
│                                │                                      │
└────────────────────────────────┼──────────────────────────────────────┘
                                 │
            ┌────────────────────┼────────────────────┐
            │                    │                    │
       ┌────▼───┐          ┌────▼───┐          ┌────▼───┐
       │  Tool  │          │  Tool  │          │  Tool  │
       │weather │          │currency│          │ devops │
       └────────┘          └────────┘          └────────┘
```

---

## 2. Choosing Your Agent Type

TruvaG3 supports two agent patterns. Choose based on your use case:

### Non-Streaming Agent (Request/Response)

**Use when:** Building API backends, batch processing, or server-to-server orchestration.

```
Client → POST /orchestrate/natural → Agent → Orchestrator → Tools → JSON Response
```

- The handler below uses `ProcessRequestWithExecution` to get the response and the execution record in one call.
- Standard HTTP JSON request/response
- Simpler to implement
- **Reference implementation:** `examples/agent-with-orchestration`

### Streaming Agent (SSE Chat)

**Use when:** Building chat UIs, real-time dashboards, or interactive experiences.

```
Client → POST /chat/stream → Agent → Orchestrator → Tools → SSE Events (streaming)
```

- The handler below uses `ProcessRequestStreamingWithExecution` to stream chunks and get the execution record when the call ends.
- Server-Sent Events (SSE) for real-time delivery
- Per-step progress callbacks for tool completion events
- Session management with conversation history
- **Reference implementation:** `examples/travel-chat-agent`

### Feature Comparison

| Feature | Non-Streaming | Streaming |
|---------|--------------|-----------|
| Response delivery | Complete JSON | Token-by-token SSE |
| Time to first byte | After full processing | Immediate (planning status) |
| Step progress | In final response | Real-time SSE events |
| Conversation history | Optional | Typically required |
| Session management | Optional | Typically required |
| Agent skills | Optional | Optional |
| Implementation complexity | Lower | Higher |
| Files needed | 3-4 Go files | 4-5 Go files |

---

## 3. Project Structure

### Non-Streaming Agent

```
examples/your-agent/
├── main.go              # Entry point, telemetry, framework setup, orchestrator init
├── your_agent.go        # Agent struct, AI client, orchestrator config, capability registration
├── handlers.go          # HTTP handlers for orchestration and utility endpoints
├── go.mod               # Go module with ai, core, orchestration, telemetry dependencies
├── .env                 # Environment variables (API keys, Redis URL, port)
├── Dockerfile           # Standalone container build
├── Dockerfile.workspace # Development container (builds from truvag3 root)
├── k8-deployment.yaml   # Kubernetes deployment manifest
├── skills/packages/    # Optional reviewable skill packages grouped by namespace
└── setup.sh             # Full lifecycle: build, deploy, test, clean
```

### Streaming Agent (Chat)

```
examples/your-chat-agent/
├── main.go              # Entry point, telemetry, framework setup, orchestrator init
├── chat_agent.go        # Agent struct, AI client, orchestrator config, streaming logic
├── sse_handler.go       # SSE handler, StreamCallback interface, SSE event formatting
├── session.go           # Redis-backed session store, conversation history management
├── handlers.go          # REST handlers for session CRUD, health, discovery
├── go.mod               # Go module with ai, core, orchestration, telemetry dependencies
├── .env                 # Environment variables (API keys, Redis URL, port)
├── Dockerfile           # Standalone container build
├── Dockerfile.workspace # Development container (builds from truvag3 root)
├── k8-deployment.yaml   # Kubernetes deployment manifest
├── skills/packages/    # Optional reviewable skill packages grouped by namespace
└── setup.sh             # Full lifecycle: build, deploy, test, clean
```

### File Responsibilities

| File | Non-Streaming | Streaming |
|------|--------------|-----------|
| `main.go` | Config validation, telemetry init, framework setup, managed deferred initialization, graceful shutdown | Same |
| `*_agent.go` | Agent struct, AI chain client, orchestrator config with PromptConfig, capability registration | Same + `ProcessWithStreaming()` method, conversation context formatting |
| `handlers.go` | `handleNaturalOrchestration()`, `handleHealth()`, `handleDiscover()`, helper functions | Session CRUD handlers, health, discover, helper functions |
| `sse_handler.go` | N/A | `StreamCallback` interface, `SSECallback` impl, `SSEHandler.ServeHTTP()` |
| `session.go` | N/A | `SessionStore` (Redis-backed), `Session`/`Message` types, conversation history |
| `skills/packages/` | Optional skill package source grouped as `<namespace>/<name>.json` | Same |

---

## 4. Step 1: Create the Agent Struct

The agent struct embeds `*core.BaseAgent` and holds the orchestrator, HTTP client, and any domain-specific state.

### Non-Streaming Agent

```go
// your_agent.go
package main

import (
    "context"
    "fmt"
    "net/http"
    "sync"
    "time"

    "github.com/truvaagents/truva-g3/ai"
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/orchestration"
    "github.com/truvaagents/truva-g3/orchestration/redisprovider"
    "github.com/truvaagents/truva-g3/telemetry"
)

type YourAgent struct {
    *core.BaseAgent
    orchestrator         *orchestration.AIOrchestrator
    orchestratorStopped  bool
    orchestratorBackends *redisprovider.OwnedBackends
    httpClient           *http.Client
    maxRequestBytes      int64
    mu                   sync.RWMutex
}

// Register metric instruments before main initializes telemetry.
func init() {
    telemetry.DeclareMetrics("your-agent", telemetry.ModuleConfig{
        Metrics: []telemetry.MetricDefinition{
            {
                Name:    "orchestration.request.duration_ms",
                Type:    "histogram",
                Help:    "Orchestration request duration in milliseconds",
                Labels:  []string{"status"},
                Unit:    "milliseconds",
                Buckets: []float64{100, 500, 1000, 5000, 10000, 30000},
            },
            {
                Name:   "orchestration.requests.total",
                Type:   "counter",
                Help:   "Number of orchestration requests",
                Labels: []string{"status"},
            },
        },
    })
}

func NewYourAgent() (*YourAgent, error) {
    requestBytes, err := positiveIntEnv("TRUVAG3_YOUR_AGENT_REQUEST_BYTES", 64<<10)
    if err != nil {
        return nil, err
    }
    agent := core.NewBaseAgent("your-agent")

    // Create AI client with provider chain for automatic failover
    // Provider chain: OpenAI (primary) → Anthropic (backup)
    chainClient, err := ai.NewChainClient(
        ai.WithProviderChain("openai", "anthropic"),
        ai.WithChainTelemetry(telemetry.GetTelemetryProvider()),
        ai.WithChainLogger(agent.Logger),
    )
    if err != nil {
        return nil, fmt.Errorf("configure AI provider chain: %w", err)
    }
    agent.AI = chainClient

    // Create traced HTTP client for distributed tracing propagation
    tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
        MaxIdleConns:        100,
        MaxIdleConnsPerHost: 10,
        IdleConnTimeout:     90 * time.Second,
        ForceAttemptHTTP2:   true,
    })
    tracedClient.Timeout = 300 * time.Second

    yourAgent := &YourAgent{
        BaseAgent:       agent,
        httpClient:      tracedClient,
        maxRequestBytes: int64(requestBytes),
    }

    yourAgent.registerCapabilities()
    return yourAgent, nil
}
```

### Streaming Chat Agent

```go
// chat_agent.go
package main

import (
    "context"
    "fmt"
    "net/http"
    "sync"
    "time"

    "github.com/truvaagents/truva-g3/ai"
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/orchestration"
    "github.com/truvaagents/truva-g3/orchestration/redisprovider"
    "github.com/truvaagents/truva-g3/telemetry"
    "go.opentelemetry.io/otel/attribute"
)

type YourChatAgent struct {
    *core.BaseAgent
    orchestrator         *orchestration.AIOrchestrator
    orchestratorStopped  bool
    orchestratorBackends *redisprovider.OwnedBackends
    sessionStore         *SessionStore
    httpClient           *http.Client
    maxRequestBytes      int64
    mu                   sync.RWMutex
}

// Register metric instruments before main initializes telemetry.
func init() {
    telemetry.DeclareMetrics("your-chat-agent", telemetry.ModuleConfig{
        Metrics: []telemetry.MetricDefinition{
            {
                Name:    "chat.request.duration_ms",
                Type:    "histogram",
                Help:    "Chat request duration in milliseconds",
                Labels:  []string{"status"},
                Unit:    "milliseconds",
                Buckets: []float64{100, 500, 1000, 2000, 5000, 10000, 30000},
            },
            {
                Name:   "chat.requests.total",
                Type:   "counter",
                Help:   "Number of chat requests",
                Labels: []string{"status"},
            },
        },
    })
}

func NewYourChatAgent() (*YourChatAgent, error) {
    requestBytes, err := positiveIntEnv("TRUVAG3_YOUR_AGENT_REQUEST_BYTES", 64<<10)
    if err != nil {
        return nil, err
    }
    agent := core.NewBaseAgent("your-chat-agent")

    // AI client with auto-detect chain (discovers providers from available API keys)
    // For explicit ordering, add: ai.WithProviderChain("openai", "anthropic", "openai.groq")
    chainClient, err := ai.NewChainClient(
        ai.WithChainTelemetry(telemetry.GetTelemetryProvider()),
        ai.WithChainLogger(agent.Logger),
        ai.WithChainTimeout(240*time.Second), // Extended for reasoning models
    )
    if err != nil {
        return nil, fmt.Errorf("configure AI provider chain: %w", err)
    }
    agent.AI = chainClient

    // Traced HTTP client (same pattern)
    tracedClient := telemetry.NewTracedHTTPClientWithTransport(&http.Transport{
        MaxIdleConns:        100,
        MaxIdleConnsPerHost: 10,
        IdleConnTimeout:     90 * time.Second,
        ForceAttemptHTTP2:   true,
    })
    tracedClient.Timeout = 300 * time.Second

    chatAgent := &YourChatAgent{
        BaseAgent:       agent,
        maxRequestBytes: int64(requestBytes),
        httpClient:      tracedClient,
    }

    chatAgent.registerCapabilities()
    return chatAgent, nil
}
```

### Thread-Safe Orchestrator Access

The request and scheduling examples later in this guide call
`GetOrchestrator()`. Define the matching getter on the agent type so those
callers do not race with background initialization:

```go
func (a *YourAgent) GetOrchestrator() *orchestration.AIOrchestrator {
    a.mu.RLock()
    defer a.mu.RUnlock()
    return a.orchestrator
}

func (a *YourChatAgent) GetOrchestrator() *orchestration.AIOrchestrator {
    a.mu.RLock()
    defer a.mu.RUnlock()
    return a.orchestrator
}
```

In a real agent, include only the method for that agent's concrete type.

### Key Points

1. **Embed `*core.BaseAgent`**: Provides `Logger`, `AI`, `Discovery`, `RegisterCapability()`, and `GetID()`
2. **AI provider chain**: Use `ai.NewChainClient()` for ordered failover; the chain can contain a single configured provider
3. **Traced HTTP client**: Always use `telemetry.NewTracedHTTPClientWithTransport()` for trace context propagation to downstream tools
4. **Mutex protection**: The orchestrator is initialized asynchronously, so protect access with `sync.RWMutex`
5. **Declare metrics**: Call `telemetry.DeclareMetrics()` in package `init()` before telemetry initialization; verify exported instrument types and values
6. **Optional memory fields**: `BaseAgent` has two optional fields — `ConversationMemory` (session-scoped history) and `SemanticMemory` (cross-session similarity search). Set them when your agent needs conversation context or long-term knowledge retrieval. See [Adding Context to Your Agent](ADDING_CONTEXT_TO_YOUR_AGENT_GUIDE.md) for implementation patterns

`NewBaseAgent` starts with a `NoOpLogger`. `NewFramework` installs the configured
logger and updates standard AI clients through `SetLogger`. The non-streaming
constructor returns AI configuration errors instead of silently changing its
provider policy. If you choose a fallback, retain its diagnostic and report it
after logger injection, as `PRReviewAgent.reportAIInitialization` does in
[review_agent.go](https://github.com/truvaagents/truva-g3/blob/main/examples/github-pr-review-agent/review_agent.go).
Construct other long-lived helpers after logger injection, or update their
logger explicitly. Workers without a framework host need explicit logger setup.

### AI Client Configuration

The code above uses `ai.NewChainClient()` for multi-provider failover. Key concepts:

- **Provider aliases**: One-line identifiers (`"openai"`, `"anthropic"`, `"openai.groq"`, `"openai.ollama"`) that auto-resolve base URL + API key env var
- **Model aliases**: Portable names (`"default"`, `"fast"`, `"smart"`, `"premium"`, `"code"`, `"vision"`) that resolve per provider. Override a mapping at runtime when needed: `TRUVAG3_OPENAI_MODEL_SMART=gpt-6.2-sol`
- **Explicit vs auto-detect chain**: Use `ai.WithProviderChain("openai", "anthropic")` for deterministic order, or omit for auto-detection from available API keys
- **Reasoning-capable models**: Reasoning and visible output share the completion cap. Scaling profiles offer a configurable multiplier (default 3x), not a reserved reasoning allowance; follow provider guidance and measure truncation rather than coupling application code to a model family name

> **Reference:** [AI_PROVIDERS_SETUP_GUIDE.md](AI_PROVIDERS_SETUP_GUIDE.md) for provider/model alias tables, failover behavior, K8s secrets/ConfigMaps, and operational scenarios.

---

## 5. Step 2: Configure the Orchestrator

The orchestrator is initialized **after** the framework starts (because it needs Discovery, which connects to Redis during `framework.Run()`). A registered `core.Runnable` waits cancellably for `GetDiscovery()` and starts it with the framework lifecycle context; see Step 7. Do not copy an unmanaged initializer goroutine from an older example.

### InitializeOrchestrator Method

**What if the user's token expires while your agent is working?** Suppose
your DevOps agent checks the health of a cluster, then looks up logs.
The user's token might expire between those calls. A credential provider
lets your application check the user's access and supply a current token
before each attempt.

The startup example below uses the default authentication path. To follow
the [protected handler examples](#verify-the-caller-before-running-a-tool),
make two changes.

1. **At startup**, set `deps.Credentials` to a pointer to your
   `orchestration.CredentialConfig` when you build `deps` in the method
   below. Do this before calling `CreateResolvedOrchestrator`.
2. **For each request**, [your handler](#7-step-4-implement-handlers)
   verifies who the user is and what they can do.
   Pass those permissions (the user's **grant**) in the Go context you
   give to `ProcessRequestWithExecution` or `ProcessRequestStreamingWithExecution`.

[Wire an existing agent](../operations/SECURITY_IMPLEMENTATION_GUIDE.md#wire-an-existing-agent)
shows both changes in Go and explains how to keep each user's grant private.

**Does a person have to approve the action?** The orchestrator rejects
`deps.Credentials` together with `HITL.Enabled` at startup. Read
[§15.1](#151-when-to-use-hitl) before choosing this configuration.

```go
// your_agent.go (continued)

func (a *YourAgent) InitializeOrchestrator(ctx context.Context, discovery core.Discovery) error {
    if err := ctx.Err(); err != nil {
        return err
    }
    // Hold the state lock only for inspection/publication, never backend I/O.
    // Health handlers use this same mutex through GetOrchestrator().
    a.mu.RLock()
    stopped, initialized := a.orchestratorStopped, a.orchestrator != nil
    a.mu.RUnlock()
    if stopped {
        return fmt.Errorf("orchestrator is stopped")
    }
    if initialized {
        return nil
    }
    if discovery == nil {
        return fmt.Errorf("discovery service not available")
    }

    // 1. Build code defaults; resolve environment once below.
    config := orchestration.NewDefaultOrchestratorConfig()
    config.Name = "your-agent" // match BaseAgent, framework, pod and telemetry identity
    config.RoutingMode = orchestration.ModeAutonomous     // AI-driven, no workflow
    config.SynthesisStrategy = orchestration.StrategyLLM  // LLM synthesizes results
    config.MetricsEnabled = true
    config.EnableTelemetry = true

    // 2. Phase-specific LLM configuration
    config.PlanAIOptions = &orchestration.AIOptionsOverride{
        MaxTokens: orchestration.IntPtr(15000),
    }
    config.SynthesisAIOptions = &orchestration.AIOptionsOverride{
        MaxTokens:   orchestration.IntPtr(5000),
        Temperature: orchestration.Float32Ptr(0.5),  // 0.5 for non-streaming, 0.7 for more natural streaming
    }

    // 3. Execution timeouts
    config.ExecutionOptions.TotalTimeout = 5 * time.Minute
    config.ExecutionOptions.StepTimeout = 120 * time.Second

    // 4. Configure PromptConfig for your domain
    config.PromptConfig = orchestration.PromptConfig{
        // SystemInstructions: The agent's persona and behavioral context.
        // This becomes the primary identity for the LLM planner and synthesizer.
        SystemInstructions: `You are a helpful DevOps assistant.
You help users manage Kubernetes clusters, check system status, and troubleshoot issues.
Provide clear, actionable information and warn about potentially destructive operations.`,

        // Domain helps the LLM understand the context
        Domain: "devops",

        // Domain-specific type rules for correct JSON generation
        AdditionalTypeRules: []orchestration.TypeRule{
            {
                TypeNames:   []string{"namespace"},
                JsonType:    "JSON strings",
                Example:     `"default"`,
                Description: "Kubernetes namespace names",
            },
            {
                TypeNames:   []string{"replicas", "replica_count"},
                JsonType:    "JSON integers",
                Example:     `3`,
                Description: "Number of pod replicas (0-10)",
            },
        },

        // Custom instructions guide the LLM planner
        CustomInstructions: []string{
            "Prefer parallel execution when steps are independent",
            "Use the smallest discovered capability set that fully satisfies the request",
            "Preserve dependency order when a step consumes an earlier step's output",
        },
    }

    // 5. Create dependencies with dependency injection
    deps := orchestration.OrchestratorDependencies{
        Discovery:           discovery,
        AIClient:            a.AI,
        Logger:              a.Logger,
        Telemetry:           telemetry.GetTelemetryProvider(),
        EnableErrorAnalyzer: true, // Enable LLM-based error analysis (Layer 3)
    }

    // 6. Resolve configuration and explicitly compose enabled debug storage.
    // Called after core.NewFramework has installed the configured logger.
    resolved, err := orchestration.ResolveOrchestratorConfig(orchestration.ConfigResolution{
        Base: config, Environment: orchestration.EnvironmentStrict,
    })
    if err != nil {
        return fmt.Errorf("resolve orchestrator configuration: %w", err)
    }
    backends, err := configureDebugBackends(resolved.Config, a.Logger)
    if err != nil {
        return fmt.Errorf("configure orchestration backends: %w", err)
    }
    orch, err := orchestration.CreateResolvedOrchestrator(resolved.Config, deps)
    if err != nil {
        _ = backends.Close()
        return fmt.Errorf("failed to create orchestrator: %w", err)
    }
    if err := orch.Start(ctx); err != nil {
        orch.Stop()
        _ = backends.Close()
        return fmt.Errorf("failed to start orchestrator: %w", err)
    }
    // Stop/cancellation or a competing initializer may have won during setup.
    a.mu.Lock()
    publishErr := ctx.Err()
    if publishErr == nil && a.orchestratorStopped {
        publishErr = fmt.Errorf("orchestrator is stopped")
    }
    publish := publishErr == nil && a.orchestrator == nil
    if publish {
        a.orchestrator, a.orchestratorBackends = orch, backends
    }
    a.mu.Unlock()
    if !publish {
        orch.Stop()
        _ = backends.Close()
        return publishErr // nil when another initializer already published
    }
    a.Logger.InfoWithContext(ctx, "Orchestrator initialized", map[string]interface{}{
        "operation": "orchestrator_initialize",
        "routing_mode": resolved.Config.RoutingMode,
    })
    return nil
}

// Compose only enabled debug stores that were not explicitly injected.
// A nil owner means no Redis clients were needed; OwnedBackends.Close is nil-safe.
func configureDebugBackends(
    config *orchestration.OrchestratorConfig,
    logger core.Logger,
) (*redisprovider.OwnedBackends, error) {
    var roles []redisprovider.ClientRole
    if config.ExecutionStore.Enabled && config.ExecutionStoreBackend == nil {
        roles = append(roles, redisprovider.ClientRoleExecution)
    }
    if config.LLMDebug.Enabled && config.LLMDebugStore == nil {
        roles = append(roles, redisprovider.ClientRoleLLMDebug)
    }
    if len(roles) == 0 {
        return nil, nil
    }
    backends, err := redisprovider.NewDefaultBackends(logger,
        redisprovider.WithDefaultBackendRoles(roles...),
    )
    if err != nil {
        return nil, err
    }
    if err := orchestration.WireOrchestratorBackends(config, backends.Backends()); err != nil {
        _ = backends.Close()
        return nil, err
    }
    return backends, nil
}

// Invoke after Framework.Run has drained HTTP and Runnables.
func (a *YourAgent) stopOrchestrator() {
    a.mu.Lock()
    a.orchestratorStopped = true
    orch, backends := a.orchestrator, a.orchestratorBackends
    a.orchestrator, a.orchestratorBackends = nil, nil
    a.mu.Unlock()
    if orch != nil {
        orch.Stop()
    }
    if backends != nil {
        _ = backends.Close()
    }
}
```

Use the same initializer/stop pattern on the streaming agent's concrete type.
The Runnable in Step 7 passes its `ctx` to this method. Backend construction
and orchestrator startup run outside the state mutex, so probe handlers can
inspect initialization state without waiting for that work. The final locked
check prevents a late initializer from publishing after shutdown. The snippet
composes the included Redis/Valkey execution and LLM-debug roles only when
enabled and not already injected: a debug flag alone is not a backend.
If skills are enabled, inject their registry as described
below, or include the skills role in the application-owned backend composition.
Keep writer/reader topology and namespace aligned. Custom providers can replace
these primitives through the documented interfaces. Numeric values above are
illustrative code defaults; strict environment resolution applies configured
limits before construction.

`AIOrchestrator.Stop()` currently cancels its internal context; it is not a join
barrier for all background work or active requests. Settle application-tracked
handlers/tasks before releasing their dependencies, and handle a framework
drain timeout explicitly. The snippet shows ownership and cleanup order, not
an application-specific active-work barrier.

Request JSON mode for planning separately from synthesis:

```go
config.PlanAIOptions.ResponseFormat = orchestration.StringPtr("json")
// Leave SynthesisAIOptions.ResponseFormat unset for a Markdown answer.
```

This is a preference: an adapter may omit it for models without declared JSON
support. An explicitly required unsupported format fails instead. Inspect the
effective request on primary and fallback routes; JSON mode does not replace
plan validation. See [AI provider compatibility](../reference/API_REFERENCE.md#ai-module).

### PromptConfig Tips

`PromptConfig` is the most important configuration — it controls how the LLM plans and synthesizes:
- **SystemInstructions**: Define persona in first sentence, state what agent does, include constraints. Keep to 3-5 sentences
- **CustomInstructions**: Keep short, agent-specific guidance that applies to every request here. Use one clear decision per instruction
- **AdditionalTypeRules**: Teach LLM domain-specific JSON types (e.g., namespace names, replica counts)

Use an agent skill instead of `CustomInstructions` when procedural guidance is
reusable, versioned, relevant only to some requests, or large enough to benefit
from loading resources only when needed. Keep the agent's identity and universal
behavior in `SystemInstructions`. Skills guide planning and responses; they do
not register, authorize, or hardcode tool endpoints. The orchestrator continues
to discover capabilities at runtime.

> **See also:** [docs/orchestration/LLM_PLANNING_PROMPT_GUIDE.md](../orchestration/LLM_PLANNING_PROMPT_GUIDE.md) for full PromptConfig documentation.

### Optional: Enable Agent Skills

Skills are disabled by default. Enabling them is an explicit application choice
with two separate parts. The same integration applies to request/response,
streaming, asynchronous, and event-driven agents that use orchestration; the
agent's delivery mode does not change the skill lifecycle.

1. The application startup code (the composition root) creates a provider-backed
   implementation of the provider-neutral `orchestration.SkillRegistry`
   interface. Keep the registry and any provider-client owner alive for the
   orchestrator's lifetime, and close owned clients during application shutdown.
2. The agent supplies the complete set of skill bindings through code or
   deployment environment configuration.

When the effective skill runtime is inactive—because the binding list is empty,
or because skills are disabled without a required binding—no skill registry is
required, no selector or registry calls run, and no skill sections are added to
prompts. Disabling skills while retaining a `Required: true` binding is invalid
configuration and fails startup.

The following replaces the configuration-resolution and construction portions
of the earlier example. For this path, initialize the earlier `config` value
with `orchestration.NewDefaultOrchestratorConfig()`, apply the ordinary fields
shown above, reuse `configureDebugBackends`, and let
`ResolveOrchestratorConfig` perform the one selected environment-resolution
pass. `EnvironmentStrict` rejects malformed orchestration environment settings
that the resolver reads; it is not a blanket validation of every environment
key. Skills have their own precedence and inactive-setting rules, described in
[Skills §9.1](../orchestration/AGENT_SKILLS_GUIDE.md#91-configuration-precedence).

The `skillRegistry` argument comes from the application startup code; it is not
created by `WithSkills`. The included Redis/Valkey composition and a custom
provider example are shown separately in the Agent Skills Guide. See
[the included provider](../orchestration/AGENT_SKILLS_GUIDE.md#64-compose-the-included-redisvalkey-registry)
and
[custom storage adapters](../orchestration/AGENT_SKILLS_GUIDE.md#9121-integrate-an-existing-custom-storage-adapter).

```go
func createSkillEnabledOrchestrator(
    config *orchestration.OrchestratorConfig,
    deps orchestration.OrchestratorDependencies,
    skillRegistry orchestration.SkillRegistry,
) (*orchestration.AIOrchestrator, *redisprovider.OwnedBackends, error) {
    skillConfig := orchestration.SkillConfig{
        Enabled: true,
        Bindings: []orchestration.SkillBinding{
            {
                Namespace:  "travel",
                Name:       "weather-assessment",
                Version:    "published",
                Activation: orchestration.SkillActivationAuto,
                Required:   false,
            },
        },
    }

    resolved, err := orchestration.ResolveOrchestratorConfig(
        orchestration.ConfigResolution{
            Base:        config,
            Environment: orchestration.EnvironmentStrict,
            Options: []orchestration.OrchestratorOption{
                orchestration.WithSkills(skillConfig),
                orchestration.WithSkillRegistry(skillRegistry),
            },
        },
    )
    if err != nil {
        return nil, nil, fmt.Errorf("resolve orchestrator configuration: %w", err)
    }

    backends, err := configureDebugBackends(resolved.Config, deps.Logger)
    if err != nil {
        return nil, nil, fmt.Errorf("configure orchestration backends: %w", err)
    }
    orch, err := orchestration.CreateResolvedOrchestrator(resolved.Config, deps)
    if err != nil {
        _ = backends.Close()
        return nil, nil, fmt.Errorf("create orchestrator: %w", err)
    }
    return orch, backends, nil
}
```

The helper creates the orchestrator but does not start it. Follow the earlier
`InitializeOrchestrator` example:

1. Call `orch.Start(ctx)` before making the instance available to handlers.
2. Keep the returned backend owner alive while orchestration uses it.
3. Stop the orchestrator before closing its backends. Clean up both if startup
   fails or another initializer has already installed an instance.

The supplied skill registry has a separate owner. Keep it alive until the
orchestrator stops.

| Skill setting | Meaning |
| --- | --- |
| `always` | Activate on requests that reach skill preparation. |
| `auto` | Let the activation policy choose. A required skill may still remain inactive. |
| `explicit` | Require activation by trusted application code. |
| `Required: true` | Fail if the binding cannot be resolved, even before activation. Also fail if required active content cannot be loaded. |
| `published` version | Resolve to one exact revision at request start and keep it for that execution. |

`required` controls failure behavior; it does not mean `always`.

Either environment-enabled resolution mode lets deployment configuration
replace the code-owned binding list. Skill environment values are validated
strictly in both `EnvironmentCompatible` and `EnvironmentStrict`.
`EnvironmentStrict` additionally rejects malformed non-skill orchestration
environment values instead of applying compatible fallbacks. For example,
place the complete JSON array on one line in the agent's `.env` file:

```bash
TRUVAG3_SKILLS_ENABLED=true
TRUVAG3_SKILL_BINDINGS_JSON='[{"namespace":"travel","name":"weather-assessment","version":"published","activation":"auto","required":false}]'
```

`TRUVAG3_SKILL_BINDINGS_JSON` replaces the complete code list; it never appends
or merges. This keeps all replicas in a Kubernetes Deployment on the same
binding configuration. There is no V1 API for changing the bindings of one
running replica. An empty array is an explicit deployment-owned binding list
with no skills:

```bash
TRUVAG3_SKILL_BINDINGS_JSON='[]'
```

---

## 6. Step 3: Register Capabilities

Agent capabilities define the HTTP endpoints your agent exposes. Mark generic
orchestration, chat and utility endpoints `Internal: true` so they are excluded
from LLM tool selection. Public domain capabilities intended for delegation
are the explicit exception described below; exclude self-delegation for those
capabilities as well.

### Non-Streaming Agent Capabilities

```go
func (a *YourAgent) registerCapabilities() {
    // Primary endpoint: Natural language orchestration
    a.RegisterCapability(core.Capability{
        Name: "orchestrate_natural",
        Description: "Process natural language requests using AI-powered orchestration. " +
            "Required: request (natural language query). " +
            "Optional: metadata (object).",
        Endpoint:    "/orchestrate/natural",
        InputTypes:  []string{"json"},
        OutputTypes: []string{"json"},
        Handler:     a.handleNaturalOrchestration,
        Internal:    true, // CRITICAL: Prevents recursive self-calls
        InputSummary: &core.SchemaSummary{
            RequiredFields: []core.FieldHint{
                {
                    Name:        "request",
                    Type:        "string",
                    Example:     "What is the cluster status?",
                    Description: "Natural language request to process",
                },
            },
            OptionalFields: []core.FieldHint{
                {
                    Name:        "metadata",
                    Type:        "object",
                    Example:     `{"namespace": "production"}`,
                    Description: "Additional context and preferences",
                },
            },
        },
    })

    // Utility: Health check with orchestrator status
    a.RegisterCapability(core.Capability{
        Name:        "health",
        Description: "Health check with orchestrator status and metrics",
        Endpoint:    "/health",
        InputTypes:  []string{},
        OutputTypes: []string{"json"},
        Handler:     a.handleHealth,
        Internal:    true,
    })

}
```

### Streaming Chat Agent Capabilities

```go
func (a *YourChatAgent) registerCapabilities() {
    // SSE streaming chat endpoint
    a.RegisterCapability(core.Capability{
        Name:        "chat_stream",
        Description: "SSE streaming chat endpoint",
        Endpoint:    "/chat/stream",
        Handler:     NewSSEHandler(a).ServeHTTP,
        Internal:    true,
    })

    // Session management + health + discover — all Internal: true
    a.RegisterCapability(core.Capability{Name: "create_session", Endpoint: "/chat/session", Handler: a.handleCreateSession, Internal: true})
    a.RegisterCapability(core.Capability{Name: "get_session", Endpoint: "/chat/session/{id}", Handler: a.handleGetSession, Internal: true})
    a.RegisterCapability(core.Capability{Name: "get_history", Endpoint: "/chat/session/{id}/history", Handler: a.handleGetHistory, Internal: true})
    a.RegisterCapability(core.Capability{Name: "list_sessions", Endpoint: "/chat/sessions", Handler: a.handleListSessions, Internal: true})
    a.RegisterCapability(core.Capability{Name: "update_title", Endpoint: "/chat/session/{id}/title", Handler: a.handleUpdateTitle, Internal: true})
    a.RegisterCapability(core.Capability{Name: "delete_session", Endpoint: "/chat/session/delete", Handler: a.handleDeleteSession, Internal: true})
    a.RegisterCapability(core.Capability{Name: "health", Endpoint: "/health", Handler: a.handleHealth, Internal: true})
    a.RegisterCapability(core.Capability{Name: "discover", Endpoint: "/discover", Handler: a.handleDiscover, Internal: true})
}
```

### Why `Internal: true` is Critical

```
Without Internal: true:
  User: "Check cluster status"
  LLM Plan: step-1: your-agent.orchestrate_natural("Check cluster status")  ← RECURSIVE!

With Internal: true:
  User: "Check cluster status"
  LLM Plan: step-1: devops-tool.get_cluster_status()  ← Correct!
```

The `Internal` flag excludes capabilities from the LLM's tool catalog while keeping them callable via HTTP. This prevents the orchestrator from planning steps that call itself.

### When to Use `Internal: false` (Agent-as-Tool)

For multi-agent hierarchies, expose domain-specific capabilities with `Internal: false` so other agents can orchestrate your agent. Orchestration endpoints (`/orchestrate/*`, `/chat/stream`) remain `Internal: true`.

```go
// Exposed to other agents' LLM planners
a.RegisterCapability(core.Capability{
    Name:        "research_topic",
    Description: "Researches a topic using multiple tools and returns a synthesized report. " +
                 "Required: topic (research subject). Optional: depth (brief/standard/deep).",
    Endpoint:    "/research",
    Type:        core.CapabilityOrchestrator, // Extended timeout for nested orchestration + HITL
    InputTypes:  []string{"json"},
    OutputTypes: []string{"json"},
    Handler:     a.handleResearch,
    Internal:    false, // Visible to other agents
    InputSummary: &core.SchemaSummary{ /* same FieldHint pattern as above */ },
})

// Orchestration endpoint stays internal
a.RegisterCapability(core.Capability{
    Name: "orchestrate_natural", Endpoint: "/orchestrate/natural",
    Handler: a.handleNaturalOrchestration, Internal: true,
})
```

Set `Type: core.CapabilityOrchestrator` on capabilities that perform nested
orchestration (their own planning → execution → synthesis cycle). Such calls
receive a context deadline of `HITL.DefaultTimeout + ExecutionOptions.StepTimeout`
to accommodate a child's approval wait. Plain tools should leave `Type` empty;
they use the shared HTTP-client timeout and enclosing context deadlines, without
a separate `StepTimeout` deadline. Orchestrator construction raises that shared
client timeout, and the phase loop raises its phase budget, when the delegation
allowance is larger. Earlier parent deadlines and the child's server timeout
still apply. See [Execution Limits](../reference/LIMITS_CHEATSHEET.md#execution-limits)
when sizing a complete synchronous request.

Capabilities with `Internal: false` enter the orchestrator's tiered tool selection, where only lightweight summaries (not full descriptions) are sent to the LLM. Front-load your `Description` or set an explicit `Summary` field — see [TOOL_DEVELOPMENT_GUIDE.md — Tiered Selection and the Summary Field](TOOL_DEVELOPMENT_GUIDE.md#tiered-selection-and-the-summary-field).

Exclude the agent's own public capability names from its local orchestrator
catalog using `config.ExcludedCapabilities` (for example, `"research_topic"`).
This exclusion does not alter registration, so other agents can still discover
the capability. It is a capability-name filter, not an authenticated caller or
service-identity check.

### Deliver a diagnostic report when some checks fail

A diagnostic answer can be useful when a log lookup fails. A later step that
changes a deployment still needs verified prerequisites. Give these callers
separate contracts. A successful HTTP response can release dependent steps.

The [DevOps agent](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-chat-agent/investigation.go) registers
a separate report handler. This registration excerpt uses the existing
`github.com/truvaagents/truva-g3/core` import and the application's
`*DevOpsChatAgent` receiver. See `registerInvestigation` for the field hints.

```go
t.RegisterCapability(core.Capability{
    Name:        "devops_investigation_report",
    Endpoint:    "/query/report",
    Type:        core.CapabilityOrchestrator,
    Internal:    true,
    Description: "Stateless read-only investigation. Report coverage never authorizes an action.",
    InputTypes:  []string{"json"},
    OutputTypes: []string{"json"},
    Handler:     t.handleInvestigation,
})
```

1. Enforce the allowed reads on the server. `Internal` controls planner
   visibility. The [required planning hook](../orchestration/PIPELINE_HOOKS_GUIDE.md)
   can reject a mixed plan before execution. Check resolved arguments and
   enforce restrictions again in each tool.
2. Evaluate the actual results. The [DevOps evaluator](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-chat-agent/investigation_outcome.go)
   calls `orchestration.SuccessfulToolData` and checks the typed payload.
   It keeps nonzero command exits and missing evidence visible. A failed run,
   interrupted approval or incomplete stream cannot become a successful report.
3. Limit consumption to a standalone turn. The [Travel hook](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/investigation.go)
   checks the delegation and validates the child response. The streaming
   adapter waits for the accepted text before publishing it. No dependent
   action can run on the strength of that response.

With DevOps and the Prometheus query tool deployed, try a constant expression
that reads no application metrics.

```bash
curl -sS http://devops-chat-agent.localhost/query/report \
  -H 'Content-Type: application/json' \
  -d '{"query":"Run only query_metrics with vector(7). Report the synthetic value."}' \
  | jq '{request_id, outcome, coverage, response}'
```

For one successful read, expect `complete` and a value of 7. See the
[report examples](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-chat-agent/README.md#read-only-investigations)
for a partial response, clarification and errors. These outcomes belong to the
example. The framework retains the original execution and step results.

### Writing Effective Capability Descriptions

The LLM uses descriptions to select tools and generate JSON payloads. TruvaG3 uses 3-phase progressive enhancement:

| Phase | Purpose | What You Provide |
|-------|---------|------------------|
| Phase 1 | Capability selection | Clear `Description`/`Summary` |
| Phase 2 | Argument and result field guidance | `InputSummary` and `OutputSummary` |
| Phase 3 | Configured structural validation | Resolvable schema, including automatic generation where supported |

These layers improve guidance and validation; they do not promise a fixed model
accuracy rate or prove semantic correctness.

**Description formula:** `[Action] [what it does]. Required: [fields]. Optional: [fields with defaults].`

**InputSummary** (shown in the non-streaming example above) gives the AI exact field names, types, and examples. FieldHint tips:
- **Name**: Exact JSON field name your handler expects
- **Type**: Standard JSON types: `"string"`, `"number"`, `"boolean"`, `"object"`, `"array"`
- **Example**: Realistic value showing format (e.g., `"2026-04-15"`, `"JFK"`)
- **Description**: Meaning + constraints (e.g., `"0-10"` for replica count)

> **Reference:** [TOOL_SCHEMA_DISCOVERY_GUIDE.md](TOOL_SCHEMA_DISCOVERY_GUIDE.md) for the complete 3-phase approach including Phase 3 JSON Schema validation.

---

## 7. Step 4: Implement Handlers

Standard `BaseAgent` servers automatically capture caller request/step/root
headers into `core.IncomingCall`, separate from current execution identity.
Pass `r.Context()` to orchestration as in the examples below: the harness
consumes incoming facts, assigns its own request ID and isolates local
step/phase/plan context. There is no per-agent lineage implementation to add.
For custom HTTP hosts, compose `core.IncomingCallMiddleware(logger)(handler)`;
for explicit in-process delegation, use `core.WithIncomingCall` with the
invoking execution and optional local step, checking its validation error.
Incoming facts provide correlation and do not authenticate the caller.

If a handler hands work to a queue, the incoming request context does not travel
with the task automatically. Retain the validated caller and conversation facts
and supported trace linkage explicitly, restore them on the consumer before
managed orchestration, and clear unrelated worker context. Where transport
conversation headers are consumed outside managed ingress, use
`core.ExtractRequestContext` and the documented validation/precedence contract;
an invalid explicit header must not reveal a lower-priority identity. Preserve
optional absence rather than guessing membership from the root ID or history.

### Run orchestration more than once in a handler

A caller can plan one capability step, and the receiving handler can run its
own `AIOrchestrator` twice while serving that step. In this example, the
handler starts an investigation, verifies its findings, then supplies the
instruction and evidence for a summary. Self-delegation rules apply when a
planner dispatches a registered capability.

```go
func investigateAndSummarize(
    r *http.Request, orch *orchestration.AIOrchestrator, investigationRequest string,
    verify func(*orchestration.OrchestratorResponse) ([]byte, error),
) (*orchestration.OrchestratorResponse, error) {
    ctx := r.Context()
    investigation, _, err := orch.ProcessRequestWithExecution(ctx, investigationRequest, nil)
    if err != nil {
        return nil, err
    }

    // The application's verifier returns JSON with the verified findings and coverage gaps.
    verifiedJSON, err := verify(investigation)
    if err != nil {
        return nil, err
    }

    instruction, metadata := buildVerifiedSummaryRequest(verifiedJSON)
    summary, _, err := orch.ProcessRequestWithExecution(ctx, instruction, metadata)
    return summary, err
}

func buildVerifiedSummaryRequest(verifiedJSON []byte) (string, map[string]any) {
    const instruction = "Summarize the verified review. Plan a terminal run with no steps. " +
        "Return a JSON object with one summary string."
    return instruction, map[string]any{core.EnrichmentRAGContext: string(verifiedJSON)}
}
```

`buildVerifiedSummaryRequest` is a helper for this example. In the runnable PR
reviewer, the [review pipeline calls `summarizeReview`](https://github.com/truvaagents/truva-g3/blob/main/examples/github-pr-review-agent/review_pipeline.go#L161)
after verification. [`summarizeReview`](https://github.com/truvaagents/truva-g3/blob/main/examples/github-pr-review-agent/analysis_summary.go#L20)
builds the evidence and supplies the summary instruction. [`investigate`](https://github.com/truvaagents/truva-g3/blob/main/examples/github-pr-review-agent/orchestration_runtime.go#L451)
passes both to the orchestrator. The [review skill](https://github.com/truvaagents/truva-g3/blob/main/examples/github-pr-review-agent/skills/packages/code-review/pr-review-investigation.json#L25)
guides the model once that run starts.

Reuse the HTTP request context so both runs respect the caller's deadline and
cancellation. Each run gets its own `request_id`. When the context carries valid
caller information, both runs record the same `parent_request_id` and, if
provided, the same `parent_step_id`. With execution recording enabled and both
parent IDs recorded, Registry Viewer can show both runs under one caller step.
Use timestamps or spans to see the order in which the runs occurred.
See [Correlation Taxonomy](../observability/DISTRIBUTED_TRACING_GUIDE.md#correlation-taxonomy).

### Verify the caller before running a tool

Imagine Alice signs in and starts a chat. Bob sends the same chat ID
with `X-User-ID: Alice`. Anyone can type that header. How do you tell
whose request it is?

Use your application's sign-in session to identify the caller. A chat ID
only selects a conversation. Check that the conversation belongs to the
signed-in user before you read its history or add a message.

The [JSON](#non-streaming-handler-processrequest) and [streaming](#sse-handler)
handlers below show the protected version of the agent from [Step 2](#initializeorchestrator-method).
They use two **application helpers** from the
[Security Implementation Guide](../operations/SECURITY_IMPLEMENTATION_GUIDE.md#when-a-user-asks-a-question).

- `requestAccess(r)` checks the sign-in session and looks up the user's
  permissions for this request. Implement the session and permission
  lookups for your application. Never trust a user ID or permissions in
  a message, header or request metadata.
- `withGrant(ctx, grant)` passes those verified permissions to your
  credential provider. It preserves the request deadline and trace.

Configure `deps.Credentials` before using these examples. The context
alone won't enable per-call checks. If your agent uses the default token
path, keep the sign-in and ownership checks and omit the provider-specific
grant handling.

### Non-Streaming Handler (ProcessRequest)

What if the tool receives a request but the connection drops before you
get a response? You'll want to find the same call in the tool's records.
Use `ProcessRequestWithExecution` here. It gives you the execution record
when one exists, even if the normal response is missing.

Both handlers below use `CallIDs` and `executionIDs` from this example.
Put them in `handlers.go`. The request ID identifies this run. The trace
ID can help you find related work across services. One trace can contain
several runs.

```go
// handlers.go
package main

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "strings"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/orchestration"
    "github.com/truvaagents/truva-g3/telemetry"
    "go.opentelemetry.io/otel/attribute"
)

// CallIDs belongs to this application. Both fields are optional.
type CallIDs struct {
    RequestID string
    TraceID   string
}

func executionIDs(ctx context.Context, response *orchestration.OrchestratorResponse,
    execution *orchestration.ExecutionResult) CallIDs {
    ids := CallIDs{TraceID: telemetry.GetTraceContext(ctx).TraceID}
    id, err := orchestration.ExecutionRequestID(response, execution)
    if err != nil {
        // Conflicting or malformed IDs. Preserve the original call error.
        telemetry.RecordSpanError(ctx, err)
        return ids
    }
    ids.RequestID = id
    return ids
}

func (ids CallIDs) addTo(fields map[string]any) {
    if ids.RequestID != "" {
        fields["request_id"] = ids.RequestID
    }
    if ids.TraceID != "" {
        fields["trace_id"] = ids.TraceID
    }
}

// OrchestrationResponse is the JSON response for non-streaming requests.
type OrchestrationResponse struct {
    RequestID     string                              `json:"request_id,omitempty"`
    Request       string                              `json:"request"`
    Response      string                              `json:"response"`
    ToolsUsed     []string                            `json:"tools_used"`
    ExecutionTime string                              `json:"execution_time"`
    Confidence    float64                             `json:"confidence"`
    Metadata      map[string]interface{}              `json:"metadata,omitempty"`
    Clarification *orchestration.ClarificationRequest `json:"clarification,omitempty"`
}

func (a *YourAgent) handleNaturalOrchestration(w http.ResponseWriter, r *http.Request) {
    started, ctx := time.Now(), r.Context()
    outcome, errorType := "failure", ""
    ids := CallIDs{TraceID: telemetry.GetTraceContext(ctx).TraceID}
    defer func() {
        if outcome == "failure" && ctx.Err() != nil {
            outcome, errorType = "cancelled", "cancelled"
        }
        duration := time.Since(started).Milliseconds()
        telemetry.Counter("orchestration.requests.total", "status", outcome)
        telemetry.Histogram("orchestration.request.duration_ms", float64(duration), "status", outcome)
        fields := map[string]interface{}{
            "operation": "natural_orchestration",
            "status": outcome, "duration_ms": duration,
        }
        ids.addTo(fields)
        if errorType != "" {
            fields["error_type"], fields["error"] = errorType, errorType
            telemetry.RecordSpanError(ctx, fmt.Errorf("%s", errorType))
            if errorType == "invalid_request" || errorType == "cancelled" {
                a.Logger.WarnWithContext(ctx, "Orchestration request ended", fields)
            } else {
                a.Logger.ErrorWithContext(ctx, "Orchestration request failed", fields)
            }
        } else {
            a.Logger.InfoWithContext(ctx, "Orchestration request completed", fields)
        }
    }()
    fail := func(code int, kind, message string) {
        errorType = kind
        if err := writeError(w, code, message); err != nil {
            errorType = "response_write"
        }
    }

    if r.Method != http.MethodPost {
        w.Header().Set("Allow", http.MethodPost)
        fail(http.StatusMethodNotAllowed, "invalid_request", "Only POST supported")
        return
    }
    telemetry.AddSpanEvent(ctx, "request_received",
        attribute.String("operation", "natural_orchestration"))
    r.Body = http.MaxBytesReader(w, r.Body, a.maxRequestBytes)
    body, err := io.ReadAll(r.Body)
    if err != nil {
        var tooLarge *http.MaxBytesError
        if errors.As(err, &tooLarge) {
            fail(http.StatusRequestEntityTooLarge, "invalid_request", "Request exceeds byte limit")
        } else {
            fail(http.StatusBadRequest, "invalid_request", "Cannot read request")
        }
        return
    }
    var req struct {
        Request  string                 `json:"request"`
        Metadata map[string]interface{} `json:"metadata,omitempty"`
    }
    if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Request) == "" {
        fail(http.StatusBadRequest, "invalid_request", "A JSON request with a non-empty request field is required")
        return
    }
    orch := a.GetOrchestrator()
    if orch == nil {
        fail(http.StatusServiceUnavailable, "initializing", "Orchestrator initializing")
        return
    }
    _, grant, ok := requestAccess(r)
    if !ok {
        fail(http.StatusForbidden, "access_denied", "Access denied")
        return
    }
    telemetry.AddSpanEvent(ctx, "orchestration_started",
        attribute.Int("request_bytes", len(req.Request)))
    ctx = withGrant(ctx, grant)
    result, execution, err := orch.ProcessRequestWithExecution(ctx, req.Request, req.Metadata)
    ids = executionIDs(ctx, result, execution)
    if err != nil {
        // Check protected failures before the AI provider fallback.
        if status, code, message := protectedFailure(err); status != 0 {
            errorType = code
            body := map[string]any{
                "success": false, "status": status, "code": code,
                "error": message, "retryable": false,
            }
            ids.addTo(body)
            if err := writeJSON(w, status, body); err != nil {
                errorType = "response_write"
            }
            return
        }
        var pe core.ProviderError
        if errors.As(err, &pe) && pe.StatusCode() >= 400 && pe.StatusCode() < 500 {
            // Preserve the provider status, but never echo its raw body.
            fail(pe.StatusCode(), "provider_error", "AI provider rejected the request")
        } else {
            fail(http.StatusInternalServerError, "orchestration_error", "Orchestration failed")
        }
        return
    }
    response := &OrchestrationResponse{
        RequestID: ids.RequestID, Request: req.Request, Response: result.Response,
        ToolsUsed: result.AgentsInvolved, ExecutionTime: time.Since(started).String(),
        Confidence: result.Confidence, Metadata: result.Metadata, Clarification: result.Clarification,
    }
    if err := writeJSON(w, http.StatusOK, response); err != nil {
        errorType = "response_write"
        return // A response may be partially written; do not send another.
    }
    outcome = "success"
    if result.Clarification != nil {
        outcome = "clarification"
    }
    telemetry.AddSpanEvent(ctx, "orchestration_completed",
        attribute.String("request_id", ids.RequestID), attribute.String("status", outcome))
}
```

This handler's metrics describe the adapter outcome. A successful local write
does not prove that the client consumed the response or that every business
operation succeeded. Preserve the framework's terminal/partial/approval facts
in the application result contract. The deferred completion block owns metrics
and logs for validation, orchestration and local delivery failures.

### Report a protected call failure

Suppose the agent asks a tool to generate a report and the connection
drops. Did the tool start the job? A retry could create a second report.
If the provider refused the call before it left the agent, you know
that attempt never reached the tool.

Put this helper in `handlers.go` so both handlers can use it. It uses
`errors`, `net/http` and `orchestration` from the imports above. These
response codes are choices for this example API.

```go
func protectedFailure(err error) (int, string, string) {
    switch {
    case errors.Is(err, orchestration.ErrDispatchUncertain):
        return http.StatusBadGateway, "dispatch_uncertain", "Outcome unknown. Check the result before trying again."
    case errors.Is(err, orchestration.ErrExecutionAuthorityLost):
        return http.StatusForbidden, "authority_lost", "Permission to continue has ended."
    case errors.Is(err, orchestration.ErrActionDenied):
        return http.StatusForbidden, "action_denied", "This action is not allowed."
    case errors.Is(err, orchestration.ErrCredentialUnavailable):
        return http.StatusServiceUnavailable, "credential_unavailable", "Credentials are unavailable."
    default:
        return 0, "", ""
    }
}
```

- **Check sign-in separately.** This example uses a browser session and
  returns 403 when access is refused. If your API authenticates callers
  with bearer tokens, reject missing or invalid credentials before running
  the agent with [HTTP 401 and a matching `WWW-Authenticate` challenge](https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.2).
  A user's permission to run a task can end before the session expires.
  A tool's 401 alone doesn't tell you that the user's sign-in expired.
- **Never replay an uncertain call automatically.** Configure clients and
  proxies to avoid automatic retries, even on 502 or 503. The JSON flag
  only helps clients that read it.
- **Check uncertainty first.** One call can lose its response while the
  run loses permission to continue. Stop new work and preserve both
  outcomes for investigation. The helper picks one safe message for the
  user. See [how to interpret the dispatch count](../orchestration/ERROR_HANDLING_GUIDE.md#protected-call-failures).

**How do I find the call?** Suppose the JSON error or streaming event
contains `request_id: "orch-123"`. Look for that value in the agent's logs
and in the tool's incoming `X-TruvaG3-Request-ID` header. A run can make
several calls. Match the step and operation, then check the tool's record
of what it actually did. A local denial can have a request ID even though
the tool received nothing.

If a protected call fails before the orchestrator returns a run ID, you
may get only a `trace_id` or neither ID. The examples omit unavailable IDs
from error responses. If the response and record disagree, the handler
reports the conflict on the span and leaves out `request_id`. Never
substitute an incoming caller's ID or a trace ID for this run's ID.
[Trace and request IDs](../observability/DISTRIBUTED_TRACING_GUIDE.md#correlation-taxonomy)
help you investigate. They don't prove that a tool ran or that a retry is safe.

### Error Propagation: Why This Pattern Matters

The `core.ProviderError` check above is not just cosmetic — it's the final link in a chain that starts inside the AI provider layer and flows through the ChainClient and orchestrator:

```
AI Provider (e.g., OpenAI returns 429 Rate Limit)
  ↓  providerError{StatusCode: 429, Provider: "openai", Model: "gpt-5.6-sol"}
ChainClient.isClientError() — inspects via errors.As()
  ↓  429 excluded from client errors → tries next provider (Anthropic)
  ↓  Anthropic also fails → error propagates up
Orchestrator — wraps with fmt.Errorf("...: %w", err)
  ↓  ProviderError preserved through %w chain
Your Handler — errors.As(err, &pe) finds the ProviderError
  ↓  Surfaces pe.StatusCode() = 429 as HTTP response
```

**Critical rule: always use `%w` when wrapping errors.** This preserves `core.ProviderError` through the wrapping chain so every layer can inspect it:

```go
// CORRECT — preserves core.ProviderError
return fmt.Errorf("streaming orchestration failed: %w", err)

// WRONG — destroys the type, errors.As() won't find ProviderError
return fmt.Errorf("failed: %s", err)   // string conversion
return errors.New(err.Error())          // new error, original type lost
```

If you break the `%w` chain:
- **ChainClient** can't classify the error → defaults to failover (safe but wastes API calls for true client errors like malformed prompts)
- **Your handler** can't extract the status → returns 500 for what was actually a 400 (misleading to callers, breaks client retry logic)
- **LLM debug store** can't extract provider/model → error records have empty metadata

> **Reference:** [AI_PROVIDERS_SETUP_GUIDE.md — How Errors Propagate Through the Stack](AI_PROVIDERS_SETUP_GUIDE.md#how-errors-propagate-through-the-stack) for the complete error flow diagram.

### Streaming Handler (ProcessWithStreaming)

The chat agent loads conversation history and calls the orchestrator.
Its `ProcessWithStreaming` method returns the [IDs from the JSON example](#non-streaming-handler-processrequest)
alongside the error. That lets the SSE handler report the same IDs even
if the stream stops before the final `done` event.

```go
// chat_agent.go (continued)

// addConversationHistoryMetadata passes raw turns to orchestration.
// The framework builds <conversation_history> before planning and reuses
// the prepared value across continuation and synthesis phases.
// This example intentionally maps its application session UUID to the
// framework conversation ID; applications may choose a different mapping.
func (a *YourChatAgent) addConversationHistoryMetadata(
    metadata map[string]interface{},
    sessionID string,
    history []Message,
) map[string]interface{} {
    if metadata == nil {
        metadata = make(map[string]interface{})
    }
    // This example deliberately maps one session UUID to one conversation.
    if sessionID != "" {
        metadata[orchestration.MetadataConversationID] = sessionID
    }
    if len(history) == 0 {
        return metadata
    }

    turns := make([]core.ConversationTurn, 0, len(history))
    for _, msg := range history {
        turns = append(turns, core.ConversationTurn{
            Role:    msg.Role,
            Content: msg.Content,
        })
    }

    metadata[orchestration.MetadataConversationTurns] = turns
    return metadata
}

// Conversation identity is set before the history guard so the first turn is
// correlated even when no earlier messages exist.

// ProcessWithStreaming processes a query and streams progress via SSE callback.
func (a *YourChatAgent) ProcessWithStreaming(
    ctx context.Context, sessionID, query string, callback StreamCallback,
) (CallIDs, error) {
    startTime := time.Now()

    a.mu.RLock()
    orch := a.orchestrator
    a.mu.RUnlock()

    if orch == nil {
        return CallIDs{TraceID: telemetry.GetTraceContext(ctx).TraceID}, fmt.Errorf("orchestrator not initialized")
    }

    // 1. Load conversation history for context continuity
    history := a.sessionStore.GetHistory(sessionID)
    metadata := a.addConversationHistoryMetadata(nil, sessionID, history)

    // 2. Log with trace context
    a.Logger.InfoWithContext(ctx, "Processing chat request", map[string]interface{}{
        "operation":     "process_chat",
        "session_id":    sessionID,
        "history_turns": len(history),
    })

    // 3. Send planning status to client
    callback.SendStatus("planning", "Analyzing your request...")

    // 4. Add span event
    telemetry.AddSpanEvent(ctx, "orchestration.started",
        attribute.String("session_id", sessionID),
        attribute.Int("history_turns", len(history)),
    )

    // 5. Attach per-step callback for real-time tool progress
    ctx = orchestration.WithStepCallback(ctx,
        func(stepIndex, totalSteps int, step orchestration.RoutingStep, stepResult orchestration.StepResult) {
            callback.SendStep(
                step.StepID,
                step.AgentName,
                stepResult.Success,
                stepResult.Duration.Milliseconds(),
            )
        },
    )

    // 6. Stream the orchestration response
    result, execution, err := orch.ProcessRequestStreamingWithExecution(ctx, query, metadata,
        func(chunk core.StreamChunk) error {
            // Phase-complete chunks are progress indicators, not content
            if chunk.Metadata != nil && chunk.Metadata["type"] == "phase_complete" {
                phaseNum, _ := chunk.Metadata["phase"].(int)
                callback.SendStatus("phase_complete",
                    fmt.Sprintf("Phase %d complete. Planning next phase...", phaseNum))
                return callback.Err()
            }
            // Forward content chunks to SSE
            if chunk.Content != "" {
                callback.SendChunk(chunk.Content)
            }
            return callback.Err()
        },
    )
    var response *orchestration.OrchestratorResponse
    if result != nil {
        response = &result.OrchestratorResponse
    }
    ids := executionIDs(ctx, response, execution)
    if err != nil {
        // The SSE handler logs the failure with these IDs.
        return ids, fmt.Errorf("streaming orchestration failed: %w", err)
    }
    if result == nil {
        return ids, fmt.Errorf("streaming orchestration returned no response")
    }

    // Native interruption can return partial output with a nil Go error.
    // Preserve it as partial history and leave this example's success path.
    if result.PartialContent || !result.StreamCompleted || len(result.Errors) > 0 {
        partialMetadata := map[string]interface{}{
            "request_id":       ids.RequestID,
            "partial_content":  result.PartialContent,
            "stream_completed": result.StreamCompleted,
            "finish_reason":    result.FinishReason,
            "errors":           result.Errors,
        }
        if result.Clarification != nil {
            partialMetadata["clarification"] = result.Clarification
        }
        a.sessionStore.AddMessage(sessionID, Message{
            Role: "assistant", Content: result.Response,
            Timestamp: time.Now(), Metadata: partialMetadata,
        })
        return ids, core.ErrStreamPartiallyCompleted
    }

    // 7. Send token usage stats
    if result.Usage != nil {
        callback.SendUsage(
            result.Usage.PromptTokens,
            result.Usage.CompletionTokens,
            result.Usage.TotalTokens,
        )
    }

    // 8. Send finish reason if available
    if result.FinishReason != "" {
        callback.SendFinish(result.FinishReason)
    }

    // 9. Add completion span event
    telemetry.AddSpanEvent(ctx, "orchestration.completed",
        attribute.String("request_id", ids.RequestID),
        attribute.Int("agents_used", len(result.AgentsInvolved)),
        attribute.Float64("confidence", result.Confidence),
    )

    // 10. Send completion event
    callback.SendDone(ids.RequestID, result.AgentsInvolved,
        time.Since(startTime).Milliseconds(), &result.OrchestratorResponse)

    // 11. Store assistant response in session history
    assistantMetadata := map[string]interface{}{
        "request_id":      ids.RequestID,
        "tools_used":      result.AgentsInvolved,
        "delivery_failed": callback.Err() != nil,
    }
    if result.Clarification != nil {
        assistantMetadata["clarification"] = result.Clarification
    }
    a.sessionStore.AddMessage(sessionID, Message{
        Role:      "assistant",
        Content:   result.Response,
        Timestamp: time.Now(),
        Metadata:  assistantMetadata,
    })

    if err := callback.Err(); err != nil {
        return ids, fmt.Errorf("stream response delivery failed: %w", err)
    }

    // 12. Log completion
    a.Logger.InfoWithContext(ctx, "Chat request completed", map[string]interface{}{
        "operation":   "process_chat",
        "session_id":  sessionID,
        "request_id":  ids.RequestID,
        "tools_used":  len(result.AgentsInvolved),
        "duration_ms": time.Since(startTime).Milliseconds(),
        "status":      "success",
    })

    return ids, nil
}
```

Tier 1 conversation-history protection is automatic once your agent passes raw turns in metadata and constructs the managed orchestrator with its resolved configuration. If you want Tier 2 recursive compaction, use the Layer 2 helper and inject the resulting preparer:

```go
config := resolved.Config // the same effective configuration used for construction
preparer, err := orchestration.BuildCompactionEnabledConversationHistoryPreparer(
    config,
    a.AI,
    orchestration.WithConversationSummaryCache(myCache),   // optional override
    orchestration.WithConversationCompactor(myCompactor),  // optional override
)
if err != nil {
    return fmt.Errorf("failed to build conversation history preparer: %w", err)
}

deps := orchestration.OrchestratorDependencies{
    Discovery:                   discovery,
    AIClient:                    a.AI,
    Logger:                      a.Logger,
    Telemetry:                   telemetry.GetTelemetryProvider(),
    ConversationHistoryPreparer: preparer,
}
```

That helper creates the default cache and LLM compactor for you, then applies any supplied overrides last, so you can customize one concern without dropping to full direct construction.

For a dedicated walkthrough of Tier 1 defaults, Tier 2 recursive compaction, and full Layer 3 construction, see [CONVERSATION_HISTORY_GUIDE.md](../memory-and-chat/CONVERSATION_HISTORY_GUIDE.md).

### Health and Readiness Handlers (Both Agent Types)

The application owns its probe handlers and the deployment chooses their paths
and budgets. Use `/live` for process liveness and for the startup probe when one
is needed. Check local initialization and the backends required by the role in
`/ready`. Reserve `/health` for diagnostics.

```go
// Diagnostic endpoint retained by the capability registrations in Step 3.
// For YourChatAgent, use the same method with that receiver type.
func (a *YourAgent) handleHealth(w http.ResponseWriter, r *http.Request) {
    if err := writeJSON(w, http.StatusOK, map[string]interface{}{
        "status": "healthy",
        "orchestrator_initialized": a.GetOrchestrator() != nil,
        "ai_configured": a.AI != nil,
    }); err != nil {
        a.Logger.ErrorWithContext(r.Context(), "Diagnostic response write failed", map[string]interface{}{
            "operation": "health_response", "error_type": "response_write",
        })
    }
}

// Register once before Framework.Run. The caller supplies the application
// readiness budget and a check for the backend this role needs.
func (a *YourAgent) registerProbes(
    budget time.Duration,
    checkBackend func(context.Context) error,
) error {
    if err := a.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
        w.WriteHeader(http.StatusOK)
    }); err != nil {
        return err
    }

    var inFlight sync.Mutex
    ready := http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if !inFlight.TryLock() {
            w.WriteHeader(http.StatusServiceUnavailable)
            return
        }
        defer inFlight.Unlock()

        if a.GetOrchestrator() == nil || checkBackend(r.Context()) != nil {
            w.WriteHeader(http.StatusServiceUnavailable)
            return
        }
        w.WriteHeader(http.StatusOK)
    }), budget, "readiness check timed out")
    return a.HandleFunc("GET /ready", ready.ServeHTTP)
}
```

Load the application budget once at startup. Add `fmt`, `os`, and `time`
to this file's imports (`registerProbes` also uses `context`, `net/http`, and `sync`).

```go
// probeConfig belongs to this application; it does not configure Core.
type probeConfig struct{ Timeout time.Duration }

func defaultProbeConfig() probeConfig { return probeConfig{Timeout: 2 * time.Second} }

func loadProbeConfig() (probeConfig, error) {
	config := defaultProbeConfig()
	if raw, set := os.LookupEnv("TRUVAG3_READINESS_TIMEOUT"); set {
		duration, err := time.ParseDuration(raw)
		if err != nil || duration <= 0 {
			return probeConfig{}, fmt.Errorf("TRUVAG3_READINESS_TIMEOUT must be a positive Go duration")
		}
		config.Timeout = duration
	}
	return config, nil
}
```

In Travel Chat the backend check is a Redis PING through the session store's
existing client. An API that only enqueues work checks its queue backend and
can serve before its separate worker has initialized. A worker that requires
an orchestrator waits for initialization before consuming tasks. [Travel Chat
probes](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/handlers.go) and [Async Travel
roles](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-with-async/main.go).

```yaml
livenessProbe:
  httpGet:
    path: /live
    port: http
  periodSeconds: 30
  timeoutSeconds: 5
readinessProbe:
  httpGet:
    path: /ready
    port: http
  periodSeconds: 10
  timeoutSeconds: 3
```

Set `TRUVAG3_READINESS_TIMEOUT=2s` in the application environment. Invalid or
nonpositive durations fail startup. Keep Kubernetes' timeout greater than this
setting when changing either value. This is an example-owned setting, not a
Core option. With a two-second application budget, Kubernetes has an extra second to
receive the response. The mutex stays held until the underlying check returns,
even if the HTTP response has already timed out. Exclude successful probe traffic
from request tracing. During a required backend outage, confirm that `/live`
stays available and `/ready` recovers after the backend returns. Exercise the
role's actual request or task after recovery.

A transient initial catalog failure needs the same recovery path as a later
outage. Validate configuration before retrying catalog startup. Run bounded
attempts with an interval and cancellation from the application's lifecycle.
Publish the orchestrator only after a successful start and stop it after HTTP
drains. [Travel Chat startup](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/orchestrator_startup.go).

```go
// Helper functions

func writeJSON(w http.ResponseWriter, statusCode int, data interface{}) error {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(statusCode)
    return json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, statusCode int, message string) error {
    // The caller supplies safe text; raw upstream errors are not public details.
    return writeJSON(w, statusCode, map[string]interface{}{
        "error": message, "status": statusCode, "success": false,
    })
}
```

---

## 8. Step 5: Add SSE Streaming (Streaming Agents Only)

### StreamCallback Interface

Define a clean interface for SSE event types:

When an orchestrated turn returns `response.Clarification`, preserve that
optional object in the adapter's buffered JSON and final SSE event, and in
assistant-message metadata if history must restore the outcome. It is additional
input requested by this turn, not a HITL approval or an automatically resumable
task. A parent agent may handle a delegated question itself; root escalation
depends on its own planning and termination rules. An unattended application
owns any notification, retained task state and later trigger.

Keep these boundaries distinct when implementing an agent-as-tool:

| Boundary | Clarification field | Responsibility |
|---|---|---|
| Model routing plan | `needs_user_input` | Request input with a nonblank question; the phase loop ends before executing that plan |
| Framework execution result | `clarification_needed` | Retain the question alongside earlier step evidence |
| Framework response | `clarification` | Return the structured object alongside the synthesized conversational answer |
| Application JSON / final SSE / assistant history | Adapter-owned envelope | Copy the optional object explicitly so live clients and history reload can display it |

A delegated child's caller is its immediate parent. Given another planning
phase, the parent can answer from existing context, fetch missing facts through
available capabilities, or ask its own caller. The framework does not copy a
child's question into a terminal parent's root response. A child's request ID
and parent/step links identify who requested input; a shared trace alone does
not establish who delivered it to the user. Prior failures stay failures, and
clarification ends a turn without establishing completion of the business task.
See [Clarification outcomes and delegated callers](../reference/API_REFERENCE.md#clarification-outcomes-and-delegated-callers)
for the shared type, a child-response example and unattended caller policy.

The DevOps example's successful-response path still requires
`execution.Success=true`. A turn containing failed earlier work and a question
can remain visible in framework/Viewer evidence without being delivered by that
adapter. Supporting this mixed outcome requires an explicit adapter contract.

Observe errors from the final completion frame as well as content chunks. For
callbacks exposing `Err() error`, inspect it immediately after `SendDone` and
before reporting application success. Keep a completed response in history
under the existing store policy, marking failed live delivery separately. Record
the error on the owning application span/log with the execution request ID and
existing failure metrics. A broken stream cannot carry a reliable second error
frame; automatic reruns can repeat completed effects. Framework completion and
transport delivery are distinct evidence. See the DevOps chat example for this
pass-through and final-frame error pattern. The response-aware interface below
is application-owned, not a change to `core.StreamCallback` or universal field
coverage for all examples. The sender below retains write/flush failures; use
the DevOps implementation for its complete error/history and HITL adapters.

For HITL resume, a callback may buffer terminal frames until durable coordinator
finalization. Observe their actual write/flush outcome after that boundary.
Returning a transport-only error as an executor failure after completed effects
can leave an approved checkpoint eligible for another attempt. The DevOps resume
adapter defers terminal usage/finish/done and once-only history completion; its
late delivery failure does not change the coordinator's completed checkpoint.

```go
// sse_handler.go
package main

import (
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "sync"
    "time"

    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/orchestration"
    "github.com/truvaagents/truva-g3/telemetry"
)

// StreamCallback defines the interface for SSE event delivery.
type StreamCallback interface {
    SendStatus(step, message string)
    SendStep(stepID, tool string, success bool, durationMs int64)
    SendChunk(text string)
    SendDone(requestID string, toolsUsed []string, totalDurationMs int64, response *orchestration.OrchestratorResponse)
    SendError(code, message string, retryable bool, ids CallIDs)
    SendUsage(promptTokens, completionTokens, totalTokens int)
    SendFinish(reason string)
    Err() error // First local encoding, write or flush failure.
}
```

### SSECallback Implementation

```go
// SSECallback implements StreamCallback for HTTP SSE responses.
type SSECallback struct {
    w   http.ResponseWriter
    mu  sync.Mutex
    err error
}

func NewSSECallback(w http.ResponseWriter) *SSECallback {
    return &SSECallback{w: w}
}

func (c *SSECallback) Err() error {
    c.mu.Lock()
    defer c.mu.Unlock()
    return c.err
}

func (c *SSECallback) SendStatus(step, message string) {
    c.sendEvent("status", map[string]interface{}{"step": step, "message": message})
}

func (c *SSECallback) SendStep(stepID, tool string, success bool, durationMs int64) {
    c.sendEvent("step", map[string]interface{}{
        "step_id": stepID, "tool": tool, "success": success, "duration_ms": durationMs,
    })
}

func (c *SSECallback) SendChunk(text string) {
    c.sendEvent("chunk", map[string]interface{}{"text": text})
}

func (c *SSECallback) SendDone(requestID string, toolsUsed []string, totalDurationMs int64, response *orchestration.OrchestratorResponse) {
    data := map[string]interface{}{
        "request_id": requestID, "tools_used": toolsUsed, "total_duration_ms": totalDurationMs,
    }
    if response != nil && response.Clarification != nil {
        data["clarification"] = response.Clarification
    }
    c.sendEvent("done", data)
}

func (c *SSECallback) SendError(code, message string, retryable bool, ids CallIDs) {
    data := map[string]any{"code": code, "message": message, "retryable": retryable}
    ids.addTo(data)
    c.sendEvent("error", data)
}

func (c *SSECallback) SendUsage(promptTokens, completionTokens, totalTokens int) {
    c.sendEvent("usage", map[string]interface{}{
        "prompt_tokens": promptTokens, "completion_tokens": completionTokens, "total_tokens": totalTokens,
    })
}

func (c *SSECallback) SendFinish(reason string) {
    c.sendEvent("finish", map[string]interface{}{"reason": reason})
}

func (c *SSECallback) sendEvent(eventType string, data interface{}) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if c.err != nil {
        return
    }
    jsonData, err := json.Marshal(data)
    if err == nil {
        _, err = fmt.Fprintf(c.w, "event: %s\ndata: %s\n\n", eventType, jsonData)
    }
    if err == nil {
        err = http.NewResponseController(c.w).Flush()
    }
    c.err = err
}
```

### SSE Handler

Use the same [access checks](#verify-the-caller-before-running-a-tool)
and [error helper](#report-a-protected-call-failure) as the JSON handler.
Check sign-in and chat ownership before sending the first event. Once
the stream starts, send one `error` event with `retryable: false` for a
protected failure. You can't change the HTTP status at that point.

```go
type SSEHandler struct {
    agent *YourChatAgent
}

func NewSSEHandler(agent *YourChatAgent) *SSEHandler {
    return &SSEHandler{agent: agent}
}

type ChatRequest struct {
    SessionID string                 `json:"session_id,omitempty"`
    Message   string                 `json:"message"`
    Options   map[string]interface{} `json:"options,omitempty"`
}

func (h *SSEHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
    ctx, started := r.Context(), time.Now()
    callback := NewSSECallback(w)
    ids := CallIDs{TraceID: telemetry.GetTraceContext(ctx).TraceID}
    outcome, errorType := "failure", "invalid_request"
    defer func() {
        if callback.Err() != nil {
            outcome, errorType = "failure", "response_write"
        }
        if ctx.Err() != nil && outcome == "failure" {
            outcome, errorType = "cancelled", "cancelled"
        }
        recordChatOutcome(started, outcome) // §12: one owner for this metric pair.
        fields := map[string]interface{}{
            "operation": "chat_stream", "status": outcome,
            "duration_ms": time.Since(started).Milliseconds(),
        }
        ids.addTo(fields)
        if outcome == "failure" || outcome == "cancelled" {
            fields["error_type"], fields["error"] = errorType, errorType
            telemetry.RecordSpanError(ctx, fmt.Errorf("%s", errorType))
            h.agent.Logger.ErrorWithContext(ctx, "Chat request failed", fields)
        } else {
            h.agent.Logger.InfoWithContext(ctx, "Chat request completed", fields)
        }
    }()
    // Framework CORS middleware owns preflights and origin policy.
    if r.Method != http.MethodPost {
        w.Header().Set("Allow", http.MethodPost)
        if err := writeError(w, http.StatusMethodNotAllowed, "Only POST supported"); err != nil {
            errorType = "response_write"
        }
        return
    }
    userID, grant, ok := requestAccess(r)
    if !ok || userID == "" {
        errorType = "access_denied"
        if err := writeError(w, http.StatusForbidden, "Access denied"); err != nil {
            errorType = "response_write"
        }
        return
    }

    // Bound and decode exactly one JSON value before opening the stream.
    r.Body = http.MaxBytesReader(w, r.Body, h.agent.maxRequestBytes)
    body, err := io.ReadAll(r.Body)
    var req ChatRequest
    if err != nil || json.Unmarshal(body, &req) != nil || req.Message == "" {
        if err := writeError(w, http.StatusBadRequest, "A valid chat message is required"); err != nil {
            errorType = "response_write"
        }
        return
    }

    sessionID := req.SessionID
    if sessionID != "" {
        session := h.agent.sessionStore.Get(sessionID)
        if session == nil || session.UserID != userID {
            errorType = "chat_unavailable"
            if err := writeError(w, http.StatusNotFound, "Chat unavailable"); err != nil {
                errorType = "response_write"
            }
            return
        }
    }

    // Check readiness before creating a chat or saving a message.
    if h.agent.GetOrchestrator() == nil {
        errorType = "initializing"
        if err := writeError(w, http.StatusServiceUnavailable, "Orchestrator initializing"); err != nil {
            errorType = "response_write"
        }
        return
    }

    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")
    w.Header().Set("X-Accel-Buffering", "no")
    if sessionID == "" {
        session := h.agent.sessionStore.Create(userID, nil)
        if session == nil || session.ID == "" || session.UserID != userID {
            errorType = "chat_unavailable"
            callback.SendError(errorType, "Chat unavailable", false, ids)
            return
        }
        sessionID = session.ID
        callback.sendEvent("session", map[string]interface{}{"id": sessionID})
        if callback.Err() != nil {
            return
        }
    }

    // Store the message only after checking ownership.
    h.agent.sessionStore.AddMessage(sessionID, Message{
        Role:      "user",
        Content:   req.Message,
        Timestamp: time.Now(),
    })

    // Assign to the same ids variable that the deferred log reads.
    errorType = "processing_failed"
    ctx = withGrant(ctx, grant)
    ids, err = h.agent.ProcessWithStreaming(ctx, sessionID, req.Message, callback)
    if err != nil {
        if callback.Err() != nil {
            return
        } // Broken transport: no second error frame.
        if status, code, message := protectedFailure(err); status != 0 {
            errorType = code
            callback.SendError(code, message, false, ids)
        } else if errors.Is(err, core.ErrStreamPartiallyCompleted) {
            callback.SendError("stream_incomplete", "Stream ended with partial results", false, ids)
        } else {
            callback.SendError("processing_failed", "Chat processing failed", false, ids)
        }
        return
    }
    // ProcessWithStreaming sent its final frame; the defer checks its delivery.
    outcome = "success"
}
```

Only an empty `session_id` starts a new chat. A missing chat and a chat
owned by someone else both return 404. Apply the same ownership check to
history, listing, rename and delete routes. In a shared store, scope reads
and writes to the verified owner and chat ID together. Never reuse a chat
ID for another owner.

### SSE Event Protocol

The SSE protocol used by TruvaG3 streaming agents:

| Event | When | Data Fields |
|-------|------|-------------|
| `session` | New session created | `id` |
| `status` | Planning/phase transitions | `step`, `message` |
| `step` | Tool call completed | `step_id`, `tool`, `success`, `duration_ms` |
| `chunk` | AI token generated | `text` |
| `usage` | Token usage stats | `prompt_tokens`, `completion_tokens`, `total_tokens` |
| `finish` | AI finish reason | `reason` |
| `done` | This turn's completion | `request_id`, `tools_used`, `total_duration_ms`, optional `clarification` |
| `error` | Error occurred | `code`, `message`, `retryable`, optional `request_id` and `trace_id` |

---

## 9. Step 6: Add Session Management (Chat Agents Only)

For streaming chat agents, use a Redis-backed session store to persist conversation history across requests. This is what enables multi-turn conversations where the LLM understands references to previous messages.

### Session and Message Types

```go
// session.go
package main

type Session struct {
    ID        string                 `json:"id"`
    UserID    string                 `json:"user_id"`
    Title     string                 `json:"title"`
    CreatedAt time.Time              `json:"created_at"`
    UpdatedAt time.Time              `json:"updated_at"`
    Messages  []Message              `json:"messages"`
    Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

type Message struct {
    ID        string                 `json:"id"`
    Role      string                 `json:"role"` // "user" or "assistant"
    Content   string                 `json:"content"`
    Timestamp time.Time              `json:"timestamp"`
    Metadata  map[string]interface{} `json:"metadata,omitempty"`
}
```

### SessionStore

```go
// SessionStore provides Redis/Valkey-backed session management in the
// versioned DB-0 sessions subspace.
type SessionStore struct {
    client      *core.RedisClient
    ttl         time.Duration
    maxMessages int
    logger      core.Logger
}

func NewSessionStore(connection core.RedisConnectionConfig, keyspace core.RedisKeyspace, ttl time.Duration, maxMessages int, logger core.Logger) (*SessionStore, error) {
    client, err := core.NewRedisClientWithConnection(core.RedisClientConnectionOptions{
        Connection: connection,
        Namespace:  keyspace.Plain("sessions"),
        Logger:     logger,
    })
    if err != nil {
        return nil, fmt.Errorf("failed to create Redis client for sessions: %w", err)
    }
    return &SessionStore{client: client, ttl: ttl, maxMessages: maxMessages, logger: logger}, nil
}
```

### Key SessionStore Methods

| Method | Purpose |
|--------|---------|
| `Create(userID, metadata)` | Create new session, add to user index |
| `Get(sessionID)` | Retrieve session by ID |
| `AddMessage(sessionID, msg)` | Append message, auto-title from first user message, trim to sliding window |
| `GetHistory(sessionID)` | Get full conversation history for context |
| `List(userID, offset, limit)` | Paginated session list with lazy cleanup of expired entries |
| `UpdateTitle(sessionID, title)` | Update session title |
| `Delete(sessionID)` | Remove session and index entry |

**Key design points:** shared DB 0 with a versioned deployment/session namespace, sliding window of 50 messages, and auto-titling from the first user message (57 chars + "..."). See `examples/travel-chat-agent/session.go` for complete implementation.

---

## 10. Step 7: Create the Main Entry Point

The `main.go` follows a precise initialization order that's critical for telemetry and orchestrator setup.

### Complete main.go

The numbered comments below show the **critical initialization order** — telemetry must come before agent creation (for AI spans), and discovery-dependent initialization belongs to a registered Runnable (after `framework.Run()` enables Discovery).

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

    // Import AI providers for auto-detection
    _ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"
)

func main() {
    if err := run(); err != nil {
        // run has already executed its deferred cleanup.
        log.Fatalf("Agent failed: %v", err)
    }
}

func run() error {
    // 1. Validate the application port. Agent-owned request limits are loaded
    // in NewYourAgent; provider construction validates provider configuration.
    port, err := positiveIntEnv("PORT", 8080)
    if err != nil || port > 65535 {
        return fmt.Errorf("PORT must be an integer from 1 to 65535")
    }

    // 2. Set component type for telemetry service_type labels
    core.SetCurrentComponentType(core.ComponentTypeAgent)

    // 3. Initialize telemetry BEFORE creating agent (critical for AI spans)
    if err := initTelemetry("your-agent"); err != nil {
        return fmt.Errorf("initialize telemetry: %w", err)
    }
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        telemetry.Shutdown(ctx)
    }()

    // 4. Create agent AFTER telemetry
    agent, err := NewYourAgent()
    if err != nil {
        return fmt.Errorf("create agent: %w", err)
    }

    defer agent.httpClient.CloseIdleConnections()

    redisResolution, err := core.ResolveRedisConnectionConfig(nil, os.LookupEnv)
    if err != nil {
        return fmt.Errorf("resolve Redis topology: %w", err)
    }

    // 5. Create framework and install the configured component logger.
    middlewareConfig := &telemetry.TracingMiddlewareConfig{
        ExcludedPaths: []string{"/health", "/metrics", "/ready", "/live", "/api/capabilities"},
    }

    framework, err := core.NewFramework(agent,
        core.WithName("your-agent"),
        core.WithPort(port),
        core.WithNamespace(os.Getenv("NAMESPACE")),
        core.WithRedisConnection(redisResolution),
        core.WithDiscovery(true, "redis"),
        core.WithCORSDefaults(),
        core.WithDevelopmentMode(os.Getenv("DEV_MODE") == "true"),
        core.WithMiddleware(telemetry.TracingMiddlewareWithConfig("your-agent", middlewareConfig)),
    )
    if err != nil {
        return fmt.Errorf("create framework: %w", err)
    }

    // Configure probes before Run. Resolve discovery inside the check because
    // Framework.Run initializes it after this wiring step.
    probeSettings, err := loadProbeConfig()
    if err != nil { return err }
    if err := agent.registerProbes(probeSettings.Timeout, func(ctx context.Context) error {
        discovery := agent.GetDiscovery()
        if discovery == nil { return fmt.Errorf("discovery is initializing") }
        _, err := discovery.FindService(ctx, agent.GetName())
        return err
    }); err != nil { return err }

    // 6. Register the application's discovery-dependent initializer.
    framework.RegisterRunnable(&orchestratorInitializer{agent: agent})
    defer agent.stopOrchestrator() // after HTTP and runnable draining

    // 7. Graceful shutdown
    ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
    defer cancel()

    // 8. Run framework (blocking)
    agent.Logger.Info("Starting agent", map[string]interface{}{
        "operation": "agent_start", "port": port,
    })
    if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
        return fmt.Errorf("run framework: %w", err)
    }
    // Built-in HTTP draining is complete (or returned its timeout error).
    // Deferred cleanup of application-owned clients/telemetry runs afterwards.
    return nil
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

func initTelemetry(serviceName string) error {
    profile := telemetry.ProfileDevelopment
    switch os.Getenv("APP_ENV") {
    case "production", "prod":
        profile = telemetry.ProfileProduction
    case "staging":
        profile = telemetry.ProfileStaging
    }
    config := telemetry.UseProfile(profile)
    config.ServiceName = serviceName // match pod app and framework logger name
    if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); endpoint != "" {
        config.Endpoint = endpoint
    }
    if err := telemetry.Initialize(config); err != nil {
        return err
    }
    telemetry.EnableFrameworkIntegration(nil)
    return nil
}

// See examples/travel-chat-agent/main.go for configuration helpers, and
// examples/agent-with-orchestration for the managed initializer and lifecycle.
```

For the streaming variant, use `NewYourChatAgent`, the `your-chat-agent` service
identity and the same initializer on that concrete type. Create its session store
**after** `core.NewFramework` installs the logger and **before** `Run` serves requests:

```go
// Inside the streaming run(), with agent and redisResolution already created.
keyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
if err != nil {
    return err
}
agent.sessionStore, err = NewSessionStore(redisResolution, keyspace, 48*time.Hour, 50, agent.Logger)
if err != nil {
    return err
}
defer agent.sessionStore.client.Close() // after Run drains request handlers
// Replace the non-streaming probe registration above with this one; do not
// register the same routes twice. Define registerProbes on YourChatAgent too.
probeSettings, err := loadProbeConfig()
if err != nil { return err }
if err := agent.registerProbes(probeSettings.Timeout, agent.sessionStore.client.HealthCheck); err != nil {
    return err
}
```

The retention/window above are example defaults. Expose your selected budgets
in application configuration; the session-store implementation remains owned by
the example (see Step 6).

When discovery retry is enabled, `BaseAgent.Initialize` can return before Redis
becomes available. The initializer waits without blocking liveness. Readiness
and execution return 503 until the orchestrator is published. Use the Travel
Chat catalog startup loop to recover if the first catalog read fails.

```go
// Add to main.go; InitializeOrchestrator and stopOrchestrator are in Step 2.
type orchestratorInitializer struct{ agent *YourAgent }

func (r *orchestratorInitializer) Start(ctx context.Context) error {
    interval := r.agent.Config.Discovery.RetryInterval
    if interval <= 0 {
        interval = core.DefaultConfig().Discovery.RetryInterval
    }
    ticker := time.NewTicker(interval)
    defer ticker.Stop()
    for {
        if err := ctx.Err(); err != nil {
            return err
        }
        if discovery := r.agent.GetDiscovery(); discovery != nil {
            return r.agent.InitializeOrchestrator(ctx, discovery)
        }
        select {
        case <-ctx.Done():
            return ctx.Err()
        case <-ticker.C:
        }
    }
}
```

`PORT` and `TRUVAG3_YOUR_AGENT_REQUEST_BYTES` are application settings in this
tutorial (defaults: 8080 and 65,536 bytes). Document them in your `.env.example`;
they are not additional framework settings. Choose request limits for your
capability's payload and keep streamed endpoints bounded as well.

Use `GetDiscovery()` for runtime reads; direct `Discovery` assignment is for
configuration before initialization. Stop the application-owned orchestrator
after `Framework.Run` returns, and guard against a late initializer publishing
after cleanup has begun. The complete implementation is in
[agent-with-orchestration/research_agent.go](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-with-orchestration/research_agent.go).
This pattern requires the framework release containing `GetDiscovery` and the
joined HTTP lifecycle; local workspace builds can use the implementation before
that release is published.

`WithCORSDefaults()` is convenient for local browser-facing examples because
it accepts the headers used by the reference chat UI. For production, restrict
origins and configure only the methods and headers your application needs; do
not treat the permissive development default as a production security policy.

### Background Jobs: `core.Runnable` and `framework.RegisterRunnable`

Some agents need to do work in the background, parallel to serving HTTP requests — periodic tasks, queue consumers, expiry processors, scheduled jobs. Don't hand-roll a goroutine in `main.go` and try to manage its lifecycle by hand. Use `core.Runnable` instead.

A `Runnable` is anything that satisfies a single-method interface ([core/interfaces.go](https://github.com/truvaagents/truva-g3/blob/main/core/interfaces.go)):

```go
type Runnable interface {
    Start(ctx context.Context) error
}
```

Implement `Start(ctx)`, register the instance with the framework, and the framework starts it in a goroutine alongside the HTTP server, drains it on shutdown, and emits structured lifecycle logs under the `framework_register_runnable`, `framework_runnable_start`, `framework_runnable_exit`, and `framework_runnable_drain` operations (see [LOGGING_IMPLEMENTATION_GUIDE.md](../observability/LOGGING_IMPLEMENTATION_GUIDE.md)).

**Minimal example — a periodic background job:**

```go
type MyJob struct {
    interval time.Duration
    logger   core.Logger
}

func (j *MyJob) Start(ctx context.Context) error {
    ticker := time.NewTicker(j.interval)
    defer ticker.Stop()
    j.logger.Info("MyJob started", map[string]interface{}{
        "operation": "my_job",
        "interval":  j.interval.String(),
    })
    for {
        select {
        case <-ticker.C:
            // Do work. Log errors internally; don't propagate them
            // unless they're truly fatal — fail-open keeps the job running.
            _ = j.runOnce(ctx)
        case <-ctx.Done():
            j.logger.Info("MyJob stopping (context cancelled)", map[string]interface{}{
                "operation": "my_job",
            })
            return nil
        }
    }
}
```

**Wire it up in `main.go` after creating the framework but before `framework.Run`:**

```go
job := &MyJob{interval: 1 * time.Hour, logger: agent.Logger}
framework.RegisterRunnable(job)

// framework.Run now starts the HTTP server AND the runnable in parallel,
// and drains the runnable on ctx cancel.
if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
    return fmt.Errorf("run framework: %w", err)
}
```

That's the entire wiring. **Three lines instead of the goroutine + waitgroup + defer-stop dance you'd otherwise write.** The framework handles all of:

- Starting the runnable in a goroutine
- Logging when it starts and when it exits
- Distinguishing clean exit (`nil` or `context.Canceled`) from runtime error (everything else, logged at ERROR with `error_type=runnable_exit`)
- Draining all registered runnables after the HTTP server stops, with a configurable timeout
- Logging a warning if the drain timeout fires (`error_type=runnable_drain_timeout`)

**The contract you must honour:**

1. **Long-running `Start(ctx)` methods block until cancellation.** A one-shot initializer may return after setup. The interface has no `Stop()` method; cancellation drives shutdown of ongoing work.
2. **You must respond to `ctx.Done()` within `TRUVAG3_FRAMEWORK_RUNNABLE_DRAIN_TIMEOUT`** (default `10s`, raise via env var if your job needs a longer grace period). Buggy runnables that ignore ctx will leak goroutines until process exit — Go provides no mechanism for forcibly terminating them.
3. **Return `nil` on graceful shutdown, return an error on startup or runtime failure.** `context.Canceled` is treated as clean exit.
4. **Don't call `Start` yourself.** The framework calls it exactly once per registered runnable when `Run(ctx)` is invoked.
5. **Register before `Run`.** Calling `RegisterRunnable` after `Run` has started is undefined behaviour.

**Reference implementation:** [`memory.ReflectionJob`](https://github.com/truvaagents/truva-g3/blob/main/memory/reflection_job.go) is the in-tree reference `core.Runnable` — a periodic background job that distills episodic events into long-term knowledge. It's registered in the `devops-chat-agent`, `qa-agent`, and `event-driven-agent` examples (the `event-driven-agent` also shows the worker-mode pattern where the runnable is started in a goroutine tied directly to the worker context, since worker mode has no `core.Framework` instance). See [AGENT_MEMORY_USER_GUIDE.md — Long-Term Knowledge Retention](../memory-and-chat/AGENT_MEMORY_USER_GUIDE.md#long-term-knowledge-retention-the-reflection-job) for the conceptual overview and [examples/devops-chat-agent/main.go](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-chat-agent/main.go) for the production wiring.

**Use cases that should be a `Runnable`:**

- Periodic jobs (every interval, do X)
- Queue consumers (block on a channel or external queue, process messages)
- Schedulers (look up the next due item, sleep until then, run it)
- Expiry processors (sweep expired entries from a store)
- Lease renewal loops
- Health-driven reconciliation loops

**Use cases that should NOT be a Runnable:**

- Per-request work — use a handler
- Short request-local concurrency — join it before returning. Work that must outlive a request needs an application-owned, bounded lifecycle (for example, the async task queue with a registered consumer); do not detach untracked work with `context.Background()`
- One-shot startup tasks that do not depend on framework discovery — call them synchronously before `framework.Run`. Discovery-dependent orchestrator startup uses the registered initializer
- One-shot shutdown tasks — defer them in `main.go`

### Receiving Scheduled Tasks

If your agent needs to receive tasks scheduled for the future (e.g., "check this service again in 1 hour"), wire the scheduled endpoint **before** `framework.Run()`:

```go
// Lazy orchestrator resolution — supports async init
if err := orchestration.RegisterScheduledEndpoint(agent.BaseAgent, func() orchestration.Orchestrator {
    if o := agent.GetOrchestrator(); o != nil {
        return o
    }
    return nil
}); err != nil {
    agent.Logger.Warn("Failed to register scheduled endpoint", map[string]interface{}{"operation": "scheduled_endpoint_register", "error": err.Error()})
}
```

This mounts `/api/v1/scheduled` on your agent. When a scheduled task fires, the centralized `scheduled-executor` POSTs to this endpoint with the instruction, and your agent's orchestrator plans and executes it using whatever tools are available.

> **Note**: This is different from Runnables. A Runnable is a background job your agent owns end-to-end (like a periodic sweep). Receiving scheduled tasks is an HTTP endpoint where work arrives from the external `scheduled-executor` service. Use Runnables for agent-internal periodic work; use `RegisterScheduledEndpoint` for receiving externally-scheduled tasks.

For the full story on scheduling -- architecture, delivery semantics, observability, troubleshooting, and writing custom backends -- see the [Scheduled Tasks Guide](../orchestration/SCHEDULED_TASKS_GUIDE.md).

---

## 11. Step 8: Add Deployment Files

### go.mod

Use Go **1.27.5 or newer** for workspace and standalone builds.

The basic orchestration agent in this guide directly depends on four framework
modules: `ai`, `core`, `orchestration`, and `telemetry`.

```gomod
module github.com/truvaagents/truva-g3/examples/your-agent

go 1.27.5

require (
    github.com/google/uuid v1.6.0
    github.com/truvaagents/truva-g3/ai v0.7.1
    github.com/truvaagents/truva-g3/core v0.7.1
    github.com/truvaagents/truva-g3/orchestration v0.7.1
    github.com/truvaagents/truva-g3/telemetry v0.7.1
    go.opentelemetry.io/otel v1.47.0
)

// Use an explicit local workspace for source builds; keep release modules portable.
```

Those are the minimum framework modules for this orchestration example.
`memory` is optional, but an agent that directly uses memory APIs or registers
`memory.ReflectionJob` must add the matching module:

```gomod
require github.com/truvaagents/truva-g3/memory v0.7.1
```

After adding your imports, run these commands in the new agent module to
verify the published dependencies independently of the repository workspace.

```bash
GOWORK=off go mod tidy
GOWORK=off go list -m github.com/truvaagents/truva-g3/orchestration
GOWORK=off go build -mod=readonly ./...
```

With the pins above, the second command should show `v0.7.1`. Commit the
resulting `go.mod` and `go.sum`. For source development, use a temporary
workspace or the setup workspace Dockerfile to select local modules.

### .env

```bash
# Required: Redis for service discovery and session storage
REDIS_URL=redis://localhost:6379

# Required: HTTP server port (see examples/README.md for port allocation)
PORT=8357

# Application-owned HTTP JSON body limit (bytes)
TRUVAG3_YOUR_AGENT_REQUEST_BYTES=65536

# AI Provider (auto-detected — set at least one)
OPENAI_API_KEY=sk-...
# ANTHROPIC_API_KEY=sk-ant-...

# Optional: Model alias overrides (pattern: TRUVAG3_{PROVIDER}_MODEL_{ALIAS})
# These override the portable model aliases (default, fast, smart, premium, code, vision)
# without requiring code changes. See AI_PROVIDERS_SETUP_GUIDE.md for full reference.
# TRUVAG3_OPENAI_MODEL_DEFAULT=gpt-6.2-sol
# TRUVAG3_OPENAI_MODEL_FAST=gpt-6-luna
# TRUVAG3_OPENAI_MODEL_SMART=gpt-6.2-astra
# TRUVAG3_ANTHROPIC_MODEL_DEFAULT=claude-sonnet-5-5
# TRUVAG3_GEMINI_MODEL_DEFAULT=gemini-3.5-flash-lite

# Telemetry
APP_ENV=development
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318

# Debug
DEV_MODE=true
TRUVAG3_LOG_LEVEL=debug
```

### Streaming Chat Agent .env Checklist

Streaming chat agents that serve a frontend (e.g., `chat-ui`) require additional environment variables beyond the basics. Use this checklist when creating a new agent to avoid missing configuration:

| Variable | Required | Default | Purpose |
|----------|----------|---------|---------|
| `REDIS_URL` or structured `TRUVAG3_REDIS_*` | One topology | — | Resolve discovery/session/backend topology consistently; do not combine URL shorthand with structured cluster/Sentinel settings |
| `PORT` | Yes | — | HTTP server port ([port allocation](https://github.com/truvaagents/truva-g3/blob/main/examples/README.md)) |
| AI provider key(s) | Yes (at least one) | — | `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, `GROQ_API_KEY`, etc. |
| `TRUVAG3_CORS_HEADERS` | Only for a custom header policy | `WithCORSDefaults()` allows all headers | Used only when an explicit option does not overwrite it; preserve the headers actually used by the UI, such as `Accept` and, for local demos, `X-User-ID` |
| `TRUVAG3_SYNTHESIS_MAX_TOKENS` | Recommended | `30000` | Max output tokens for LLM synthesis. Reasoning and visible text share this cap |
| `TRUVAG3_EXECUTION_DEBUG_STORE_ENABLED` | Recommended | `false` | Stores orchestration DAGs in the versioned DB 0 execution-debug subspace for [Registry Viewer](https://github.com/truvaagents/truva-g3/tree/main/examples/registry-viewer-app) inspection |
| `TRUVAG3_LLM_DEBUG_ENABLED` | Recommended | `false` | Stores LLM request/response payloads for debugging |
| `DEV_MODE` | No | `false` | Enables verbose logging |
| `TRUVAG3_LOG_LEVEL` | No | `info` | Log verbosity: `debug`, `info`, `warn`, `error` |
| `TRUVAG3_DEBUG` | No | `false` | Enables debug mode (sets log level to `debug`) |
| `APP_ENV` | No | `development` | Telemetry profile: `development`, `staging`, `production` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | No | — | OpenTelemetry collector for tracing/metrics |
| `TRUVAG3_{PROVIDER}_MODEL_{ALIAS}` | No | Provider default | Model alias overrides (e.g., `TRUVAG3_OPENAI_MODEL_DEFAULT=gpt-5.6-terra`) |

**Common mistakes:**
- Restrictive custom CORS headers — `WithCORSDefaults()` already allows the local UI headers. An explicit override must still allow the headers your UI sends. Allowing a header such as `X-User-ID` doesn't verify its value.
- Low `TRUVAG3_SYNTHESIS_MAX_TOKENS` — the default is 30000 shared output tokens; explicit smaller budgets can truncate complex responses
- Missing `TRUVAG3_EXECUTION_DEBUG_STORE_ENABLED` — without this, the Registry Viewer's "Execution DAG" tab shows no data, making orchestration debugging harder

Core applies environment settings before functional options. Consequently,
`TRUVAG3_CORS_HEADERS` does **not** override `WithCORSDefaults()` in the entry
point above. For a restricted policy, deliberately replace those permissive
defaults with the intended origin, header and method settings (or apply an
explicit option afterward). `WithCORS(...)` alone sets origins and credentials;
it does not supply the browser header/method policy. Validate the actual UI
preflight against the effective configuration. See
[Core configuration precedence](../reference/ENVIRONMENT_VARIABLES_GUIDE.md#configuration-priority).

### Dockerfile.workspace, k8-deployment.yaml, setup.sh

Follow the same patterns as tools. See [TOOL_DEVELOPMENT_GUIDE.md - Step 6: Add Deployment Files](TOOL_DEVELOPMENT_GUIDE.md#8-step-6-add-deployment-files) for templates — including the **Observability Identity** subsection that covers the three-way alignment rule between pod `app:` label, `OTEL_SERVICE_NAME`, and the logger's service field. Agents are subject to the same rule.

Key differences for agents:

| Aspect | Tool | Agent |
|--------|------|-------|
| COPY in Dockerfile | `core/`, `telemetry/` | `ai/`, `core/`, `orchestration/`, `resilience/`, `telemetry/`; add `memory/` when the agent imports that module |
| K8s `component` label | `tool` | `agent` |
| K8s resource limits | Lower (50m-100m CPU) | Higher (100m-500m CPU) — AI calls are compute-intensive |
| Secrets | Tool-specific API keys | AI provider API keys |

#### Agent-owned skill packages

For a skill-enabled example, keep each reviewable package at:

```text
skills/packages/<namespace>/<skill-name>.json
```

Source files in Git are the deployable definition, and the published store is
the runtime source read by agent replicas. The store is derived state because
setup can reconstruct it from the reviewed packages. Source the shared
`k8-deployment/setup-env-lib.sh` as other examples do, then add thin wrappers
to the agent's `setup.sh`:

```bash
prepare_skills() {
    truvag3_prepare_agent_skills "$SCRIPT_DIR/skills/packages"
}

sync_skills() {
    truvag3_sync_agent_skills "$SCRIPT_DIR/skills/packages"
}

check_skills() {
    truvag3_check_agent_skills "$SCRIPT_DIR/skills/packages"
}
```

Call `prepare_skills` after shared infrastructure is ready and before creating
or restarting the workload in every state-changing deployment path, including
`full-deploy`, `deploy`, `rebuild`, and `rollout`. It is best-effort: it warns
when validation or the management API is unavailable but does not block the
agent deployment. Expose `skills-sync` and `skills-check` as explicit setup
commands; those commands are strict so operators and continuous integration
can detect publication failures or drift.

The helper discovers every valid package automatically and skips publication
when the published content is already equivalent. A missing or empty package
directory is a successful no-op, so a reusable setup scaffold can include this
integration before an agent owns any skills.

Use `TRUVAG3_SKILLS_API_URL` when the management API is not available at the
local example default, `http://registry.localhost/api/v1/skills`. On a setup
host that intentionally cannot reach the API, set
`TRUVAG3_SKIP_SKILLS_SYNC=true` to skip only the automatic deployment attempt.
The explicit `skills-sync` and `skills-check` commands ignore this switch and
remain strict. These variables control the example setup process; they do not
configure the orchestrator's runtime skill selection.

The management API writer and the agent's `SkillRegistry` reader must address
the same logical data store. With the included adapter, keep the Redis/Valkey
topology and `TRUVAG3_REDIS_NAMESPACE` aligned between the management host and
every skill-enabled agent. Setup synchronization uses the HTTP management API;
it must not write provider keys directly.

After this one-time setup integration, adding another skill needs only a new
package file and a matching runtime binding. Do not add one shell command per
package. Removing a source file does not automatically delete a published
revision; remove the agent binding and use the management lifecycle when
deletion is intentional. See
[examples/AGENTS.md](https://github.com/truvaagents/truva-g3/blob/main/examples/AGENTS.md#agent-owned-skills)
for the repository rules and the
[Agent Skills Guide](../orchestration/AGENT_SKILLS_GUIDE.md#3-quick-start) for
the full authoring, publication, runtime, and troubleshooting lifecycle.

---

## 12. Logging and Observability

### The Logger Interface

Every agent gets a `Logger` from `core.BaseAgent`. It provides both basic and context-aware methods:

```go
a.Logger.InfoWithContext(ctx, "message", fields)  // In handlers (includes trace_id, span_id)
a.Logger.Info("message", fields)                   // Startup/shutdown only (no request context)
// Also: Warn, Error, Debug — each has a WithContext variant
```

### When to Use Each Level

| Level | When | Example |
|-------|------|---------|
| `Debug` | Bounded internal state and classifications | `"Streaming stats"`, `"Capability selection"` |
| `Info` | Normal operations, request lifecycle | `"Processing request"`, `"Request completed"` |
| `Warn` | Recoverable issues, degraded operation | `"Discovery not available"`, `"AI fallback activated"` |
| `Error` | Failures requiring attention | `"Orchestration failed"`, `"Redis unavailable"` |

### Standard Log Fields

Use consistent field names across all handlers:

| Field | Type | When | Description |
|-------|------|------|-------------|
| `operation` | string | Every log | The capability name (e.g., `"process_chat"`, `"natural_orchestration"`) |
| `session_id` | string | Chat agents | Session identifier |
| `request_id` | string | When the orchestrator returns an ID | Identifies the run, including a failed run |
| `status` | string | Completion | `"success"` or `"failure"` |
| `duration_ms` | int64 | Completion | Operation duration in milliseconds |
| `error` | string | Error logs | Error message |
| `tools_used` | int/[]string | Completion | Number or list of tools invoked |

### Context-Aware Logging Pattern

**Always use `WithContext` in handlers** for automatic trace-log correlation:

```go
// GOOD — trace_id and span_id are automatically injected
a.Logger.InfoWithContext(ctx, "Processing request", map[string]interface{}{
    "operation":  "process_chat",
    "session_id": sessionID,
})

// BAD — loses trace correlation
a.Logger.Info("Processing request", map[string]interface{}{
    "operation":  "process_chat",
    "session_id": sessionID,
})
```

When logs include trace context, you can search in your log aggregator (Loki, CloudWatch) by `trace_id` and jump directly to the corresponding Jaeger trace.

### Metrics and debug evidence

Custom domain metrics are optional; reuse framework instrumentation for the
boundaries it owns. When adding metrics, declare them in package `init()` before
`telemetry.Initialize`, then create AI clients after initialization. The current emission API routes instrument types by
metric-name prefix/suffix; `Type` declaration metadata alone does not control
emission. For counters, use an application prefix that does not match a timing
pattern and end the name in `.total` or `_total`. Timing matches take precedence:
`duration.total` still emits a histogram. Retain explicit duration units in names
(for example `_ms`) and verify the exported types and deltas. See the exact
[metric type mapping](https://github.com/truvaagents/truva-g3/blob/main/telemetry/ARCHITECTURE.md#metric-type-mapping).
Use counters for request outcomes and
histograms for duration with explicit units in their names and bounded labels such as `status`,
`operation` or a configured capability name. Do not label metrics with request,
session, conversation, trace, user or checkpoint IDs, raw errors or arbitrary
input. Put correlation IDs in logs/spans and preserve the framework's
metric-ineligible conversation baggage. Explicit metric labels remain the
application's responsibility, even when a framework enrichment boundary filters
reserved names.

For the declared chat counter/histogram, an adapter can use:

```go
func recordChatOutcome(start time.Time, outcome string) {
    switch outcome {
    case "success", "failure", "cancelled", "clarification", "awaiting_approval":
    default:
        outcome = "failure"
    }
    telemetry.Counter("chat.requests.total", "status", outcome)
    telemetry.Histogram("chat.request.duration_ms", float64(time.Since(start).Milliseconds()), "status", outcome)
}
```

At the owning handler initialize `outcome := "failure"` and defer a closure that
calls `recordChatOutcome(start, outcome)`. Set the final outcome from actual
execution **and** delivery; set success only after the terminal write/flush
succeeds. Put this accounting at one layer, not in both the agent and adapter.

Record application success/failure at its actual boundary, including SSE
write/flush failure; framework execution success does not prove successful client
delivery. Keep application metrics distinct from automatic framework measurements.
The example manifests export via OTLP to the collector, which forwards metrics
to Prometheus; do not assume a pod `/metrics` endpoint exists. Verify actual
metric deltas and collector routing during live checks.

Execution DAG storage and body-bearing LLM debug storage are separate opt-ins.
Canonical resolved construction needs injected enabled backends, as shown in
Step 2. Enablement without persistence is not verification. Keep ordinary
logs/spans free of full prompts, conversation/source bodies and credentials;
LLM debug capture, access control and retention are deliberate operator choices.

### Environment Configuration

| Variable | Default | Description |
|----------|---------|-------------|
| `TRUVAG3_LOG_LEVEL` | `info` | Log level: `debug`, `info`, `warn`, `error` |
| `TRUVAG3_LOG_FORMAT` | `json` | Output format: `json` or `text` (auto-detects `json` in K8s) |
| `TRUVAG3_DEBUG` | `false` | Enable debug mode (sets level to `debug`) |

### Key Rules

1. **`WithContext` in handlers**, basic methods in startup/shutdown only
2. **Always include `operation` field** — your primary filter key
3. **Never log API keys** — use `"has_key": apiKey != ""` instead
4. **Log both success and failure** with `duration_ms`
5. **Init telemetry before AI clients** — clients capture the telemetry provider at construction; initializing it later does not instrument an already-created client
6. **Keep `log.Fatalf` in the outer `main` after `run` returns** so deferred cleanup executes. Use the configured `agent.Logger` after framework construction; handlers/jobs return or record errors instead of terminating the process

Logs auto-include a `component` field (`agent/<name>`, `framework/orchestration`, `framework/ai`) for filtering. With telemetry enabled, logs auto-emit Prometheus metrics using `operation`, `status`, `error_type` as labels.

> **Reference:** [LOGGING_IMPLEMENTATION_GUIDE.md](../observability/LOGGING_IMPLEMENTATION_GUIDE.md) for component filtering, metric emission, HITL tracing, and production recipes.

---

## 13. Distributed Tracing

Tracing is handled by three layers — all already shown in the code above:

1. **Server-side** — `TracingMiddlewareWithConfig` in `main.go` extracts/creates trace context
2. **Client-side** — `TracedHTTPClientWithTransport` propagates trace context to downstream tools
3. **Manual enrichment** — `telemetry.AddSpanEvent()` and `telemetry.RecordSpanError()` add business context to spans

**Key APIs for handlers:**

```go
// Add span events at key lifecycle points
telemetry.AddSpanEvent(ctx, "orchestration.started", attribute.String("session_id", sessionID))

// Record errors on spans (appears as red in Jaeger)
telemetry.RecordSpanError(ctx, err)

// Record metrics for dashboards
telemetry.RecordRequest(telemetry.ModuleOrchestration, "natural_request", durationMs, "success")
```

**Critical init order** (already shown in `main.go`): `SetCurrentComponentType` → `initTelemetry` → `NewAgent`. If reversed, AI calls won't generate spans.

> **Reference:** [DISTRIBUTED_TRACING_GUIDE.md](../observability/DISTRIBUTED_TRACING_GUIDE.md) for Jaeger setup, cross-service correlation, span event patterns, and troubleshooting.

---

## 14. Testing Your Agent

Execute the applicable checks recorded in the
[before implementation checklist](#before-implementation-checklist) and retain
their results in `plan.md`. The request examples below supplement those checks.

### Prerequisites and deployment

Prepare the example's `.env` from `.env.example` when needed and configure a
supported AI provider. Follow [Getting Started](https://github.com/truvaagents/truva-g3/blob/main/GETTING_STARTED.md) for
container-runtime and cluster prerequisites. Deploy examples through their
`setup.sh`; do not assume a generic `run` command exists.

```bash
cd examples/your-agent
./setup.sh help
```

Use `./setup.sh full-deploy` for a cold start, or `./setup.sh deploy` when the
cluster and shared infrastructure already exist. Deploy required tools through
their own setup scripts. After code/assets change, use `./setup.sh rebuild`;
for configuration-only changes use `./setup.sh rollout`, where those verbs are
supported. The setup scripts own image loading, manifests and rollout waits.

The shared stack includes Redis, the OpenTelemetry Collector, and Jaeger.
If you run an agent on your host and need a separate Redis instance, see
[Standalone Redis](TOOL_DEVELOPMENT_GUIDE.md#standalone-redis).

The requests below use the illustrative ingress `your-agent.localhost`;
substitute the chosen example's actual ingress and registered routes. Offline
builds and fixture checks do not require deployment or a provider call.

The curl commands below target **local demo endpoints**. Some examples
use `X-User-ID` to label test data. It proves nothing about who sent
the request. For the protected handlers in this guide, use your
application's normal signed-in client instead.

### Test Non-Streaming Agent

```bash
# Health check
curl http://your-agent.localhost/health | jq .

# Discover tools
curl http://your-agent.localhost/discover | jq .

# Natural language orchestration
curl -X POST http://your-agent.localhost/orchestrate/natural \
  -H "Content-Type: application/json" \
  -d '{"request": "What is the cluster status?"}'
```

### Test Streaming Agent

```bash
# Create session
curl -X POST http://your-agent.localhost/chat/session \
  -H "Content-Type: application/json" \
  -H "X-User-ID: test-user" | jq .

# SSE streaming chat
curl -N -X POST http://your-agent.localhost/chat/stream \
  -H "Content-Type: application/json" \
  -H "X-User-ID: test-user" \
  -d '{"message": "What pods are running in the default namespace?"}'

# Get conversation history
curl http://your-agent.localhost/chat/session/{session_id}/history | jq .
```

**Try two signed-in users.** Give Alice and Bob permission to start
their own chats. Create a chat as Alice. As Bob, submit Alice's chat ID
with `X-User-ID: Alice`. Expect 404, no chat events,
no new messages and no tool calls. Try a signed-out request with that
header alone. Expect rejection before any chat lookup. Then confirm
Alice can still open her chat.

**Check a failed call.** Have a local test tool return HTTP 403.
Compare its incoming `X-TruvaG3-Request-ID` with the JSON error or SSE
`error` event and the handler's completion log. All three should agree.
Then deny the call in the provider. You should see no request at the tool.
If the stream itself breaks, use the server logs because the client may
never receive the error event.

### Test Agent Skills

For a skill-enabled Kubernetes example, verify both deployment state and
runtime behavior:

```bash
# Confirm that every Git-authored package matches the published representation.
./setup.sh skills-check
```

Then send at least one request that should activate each `auto` skill and one
nearby request that should not. Confirm that `always` skills activate on every
ordinary request that reaches skill preparation, and test trusted application
activation separately for any `explicit` binding. If the agent uses multi-phase
planning or HITL, also exercise continuation or resume and verify that the exact
version stays pinned while boundary-relevant resources are selected again.

When stored execution evidence is enabled, open **Registry Viewer → Executions**,
choose the request, and open its **Skills** tab. Verify the ordered Pin,
Activate, Select resources, Load, and Project records. Use the LLM Calls or LLM
Debug view only when you need to inspect the effective prompt; execution skill
records deliberately exclude instruction and resource bodies. In Jaeger,
verify the skill lifecycle spans and selector calls under the same request
trace. The full evidence setup and expected fields are documented in
[Agent Skills Guide §13](../orchestration/AGENT_SKILLS_GUIDE.md#13-observability).

### Viewing Traces

In the local example cluster, open Jaeger at `http://jaeger.localhost`.
If the error includes a `trace_id`, look up that trace directly. Otherwise,
search by service and operation (for example, `POST /chat/stream`) around
the time of the failure. Use `request_id` to find the run in the agent logs.
A trace will appear in Jaeger only if it was collected and exported.

---

## 15. Adding Human-in-the-Loop (HITL) Approval

If your agent performs high-stakes operations (deployments, ticket creation, sending messages, financial transactions), you should add HITL checkpoints that pause execution and wait for human approval before proceeding.

### 15.1 When to Use HITL

Add HITL approval when your agent's tools can:
- **Modify external systems** — Kubernetes rollouts, database writes, API calls with side effects
- **Send communications** — Slack messages, emails, ticket creation
- **Incur costs** — Cloud resource provisioning, paid API calls
- **Make irreversible changes** — Data deletion, production deployments

**Check your configuration first.** Imagine your agent can read the
health of a deployment and restart it. A fresh token for the health
check doesn't tell you whether a person approved the restart.

`TRUVAG3_HITL_ENABLED=true` turns on `HITL.Enabled`. If you also set
`deps.Credentials` in [Step 2](#initializeorchestrator-method),
the orchestrator fails to start with
`orchestration.ErrInvalidOrchestratorConfig`. Keep required approvals in
place. If the same action needs both controls, the built-in executors
[can't combine them](../orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md#protected-execution).
Don't remove either requirement to make startup succeed.

For an agent using built-in HITL without a per-call provider, mark the
sensitive capabilities in your `.env` file.

```bash
TRUVAG3_HITL_ENABLED=true
TRUVAG3_HITL_STEP_SENSITIVE_CAPABILITIES=rollout_restart,scale_deployment,send_message,create_ticket

# Required when multiple HITL-enabled agents share the same Redis instance.
# Without it, agents share a single pending-checkpoint index and the registry
# viewer's HITL list will show duplicate rows. K8s manifests set this via the
# Deployment env; for local dev with more than one HITL agent, set it explicitly.
# See HUMAN_IN_THE_LOOP_USER_GUIDE.md#agent-isolation for the full mechanism.
TRUVAG3_AGENT_NAME=my-agent
```

The orchestrator will automatically pause before executing any step that uses a sensitive capability, creating a checkpoint that stores the full execution state (plan, completed steps, resolved parameters). At construction, the framework logs a startup `WARN HITL checkpoint store using shared key prefix` if no isolating identifier was supplied — treat that log line as a configuration error, not noise.

### 15.2 Resume Context: The Critical Contract

Use this flow when a human has approved a checkpoint. For a worker restart
between tool calls, use the [application-managed recovery walkthrough](../orchestration/AGENT_SKILLS_GUIDE.md#application-managed-recovery-without-a-human-approval).

Managed requests using lease-aware shared memory release investigation handles
when a segment suspends or otherwise exits. `BuildResumeContext` restores
checkpoint metadata; the shared request runner passes it to pre-planning hooks
with explicit adapter metadata taking precedence. Those hooks acquire fresh
ownership for the resumed segment. Keep acquisition handles private rather than
placing them in checkpoint metadata. Direct hook or `ExecutePlan*` composition
does not supply this lifecycle. The joined cleanup bound defaults to 5s and is
configurable with `TRUVAG3_EXECUTION_CLEANUP_TIMEOUT` /
`WithExecutionCleanupTimeout`; explicit invalid values fail construction through
error-returning factories. Legacy errorless helpers preserve the failure and
reject `Start`/execution instead of silently using defaults. Prefer
`CreateOrchestratorFromEnvironment` or `CreateResolvedOrchestrator` and check the
returned error before serving requests.

Resume through `ResumeCoordinator`. It claims the approved checkpoint,
restores context, renews ownership during work, and saves the actual terminal
outcome. The application supplies its normal processing adapter:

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

For streaming, call `ResumeWithExecutor` with a request-local callback and
`ProcessRequestStreamingWithExecution`. Forward progress, but send `done`
or a new checkpoint only after the coordinator finalizes. Before SSE headers,
return the status/code from `HITLErrorResponse`; afterward send an error event
with `retryable: false`. Never infer success from a nil error alone.

HTTP/SSE work follows caller cancellation. Accepted tasks use their worker
context independently of the submitting HTTP request. A failed task is not
automatically re-enqueued; inspect effects before an explicit retry.

The coordinator calls the following context helper once; applications do not
call it a second time or use it to bypass claims.

`BuildResumeContext` ([hitl_helpers.go](https://github.com/truvaagents/truva-g3/blob/main/orchestration/hitl_helpers.go)) sets up the full resume contract in a single call:

| What it sets | Why it matters |
|---|---|
| `WithResumeMode(ctx, checkpointID)` | Prevents re-triggering the same checkpoint |
| `WithPlanOverride(ctx, plan)` | Reuses the stored plan (step IDs must match for skip logic) |
| `WithCompletedSteps(ctx, results)` | Skips already-executed steps |
| `WithPreResolvedParams(ctx, params, stepID)` | Uses the human-approved parameter values |
| `WithRequestMode(ctx, mode)` | Preserves streaming/non-streaming expiry behavior |
| Linked `hitl.resume` span | Links the resumed execution to the original trace; the returned cleanup function must be called |
| Validated conversation context | Restores canonical `conversation_id` to core context, checkpoint metadata, and metric-ineligible W3C Baggage when present |
| `WithMetadata(ctx, userContext)` | Preserves session metadata (session ID, user info, etc.) |

It also validates that the checkpoint has a resumable status (`approved` or `expired_approved`), returning an error for terminal or pending checkpoints.

### 15.3 Common Pitfall: Manual Context Setup

Do **not** manually call individual `With*` helpers in your resume handler:

```go
// BAD — fragile, will drift as the framework evolves
ctx = orchestration.WithResumeMode(ctx, checkpointID)
// Missing WithPlanOverride → orchestrator replans from scratch
// Missing WithCompletedSteps → orchestrator re-executes already-completed steps
// Missing WithPreResolvedParams → human-approved parameter values are ignored
// Missing WithRequestMode, WithMetadata → expiry behavior and session context lost
```

The orchestrator's `executePhaseLoop` checks `GetPlanOverride(ctx)` and `GetCompletedSteps(ctx)` to restore accumulated phase state. If `WithPlanOverride` is absent, the orchestrator triggers a fresh LLM planning call and generates a new plan with different step IDs. If `WithCompletedSteps` is absent, the executor sees no previously completed work and re-runs every step. Either omission causes a full or partial replay of work that already ran. Missing `WithPreResolvedParams` is subtler — the approved parameter values are silently dropped and the orchestrator substitutes AI-generated values instead.

This is a **context drift** problem: as the framework grows the resume contract (from 3 to 6 context values), any manual `With*` call list becomes stale without a compiler error or test failure to warn you. `BuildResumeContext` is the single source of truth and automatically applies the full contract as it evolves.

> **Deep dive:** For the complete HITL setup — checkpoint stores, expiry callbacks, SSE streaming integration, status lifecycle, and configuration reference — see [HUMAN_IN_THE_LOOP_USER_GUIDE.md](../orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md).
>
> **Reference implementations:**
> - [examples/agent-with-human-approval](https://github.com/truvaagents/truva-g3/tree/main/examples/agent-with-human-approval) — Streaming SSE agent with approval checkpoints and auto-resume timeouts
> - [examples/event-driven-agent](https://github.com/truvaagents/truva-g3/tree/main/examples/event-driven-agent) — Event-driven async agent with webhook ingestion and HITL approval

---

## 16. Best Practices

1. **Orchestration endpoints `Internal: true`** — `/orchestrate/*` and `/chat/stream` must be internal to prevent recursive self-calls. Domain-specific endpoints may use `Internal: false` for multi-agent hierarchies
2. **Separate prompt responsibilities** — keep identity and universal behavior in `PromptConfig`; use explicitly bound skills for conditional, reusable, or versioned procedures
3. **Deferred orchestrator init** — use a registered `core.Runnable` that waits cancellably for `GetDiscovery()`; publish the started orchestrator through a synchronized accessor
4. **Check orchestrator availability** before processing — return 503 if still initializing
5. **Surface AI provider errors correctly** — Use `errors.As(err, &pe)` with `core.ProviderError` to extract the real HTTP status from AI provider errors. Return the original status code (e.g., 400, 429) instead of wrapping everything as 500. See the handler example in [Step 4](#7-step-4-implement-handlers)
6. **Extended AI timeouts** — 240s+ for reasoning models; cap session history at ~50 messages
7. **Never log API keys** — use env vars for all credentials, restrict CORS in production
8. **Backend role isolation** — use one Redis/Valkey DB 0 and the versioned deployment/subsystem keyspaces; keep the topology and `TRUVAG3_REDIS_NAMESPACE` aligned across management and runtime readers
9. **Keep skill eligibility explicit** — publishing a package does not grant access; bind every skill the agent may use through code or deployment configuration

---

## 17. Troubleshooting

| Problem | Symptoms | Check |
|---------|----------|-------|
| **Orchestrator not initializing** | Health shows `"orchestrator": "initializing"` | Redis connectivity (`redis-cli ping`), `REDIS_URL` format, AI provider key |
| **Recursive self-calls** | Agent calling its own endpoints | Keep generic orchestration/chat endpoints internal and exclude self-delegation; public domain capabilities remain the explicit agent-as-tool exception |
| **AI 4xx errors returned as 500** | Client sees 500 for provider bad-request/rate-limit | Add `core.ProviderError` check with `errors.As()` before generic 500 — see [Step 4](#7-step-4-implement-handlers) |
| **No AI providers** | `"no providers detected"` on startup | API key env vars set, blank import present (`_ ".../ai/providers/openai"`) |
| **Wrong model** | Logs show unexpected model name | Check `env \| grep TRUVAG3_` for alias overrides |
| **Skill is not selected** | Request succeeds without expected skill guidance | Check that the package is published, namespace/name match the binding, skills are enabled, and the binding activation mode matches the request |
| **Skill setup warns during deploy** | Agent deploys but package reconciliation did not complete | Run `./setup.sh skills-check`, then use strict `./setup.sh skills-sync` after repairing API reachability or package validation |
| **No traces in Jaeger** | Requests succeed, no traces | `OTEL_EXPORTER_OTLP_ENDPOINT` set, init order correct, `TracingMiddleware` added |
| **Missing trace_id in logs** | Logs lack `trace_id`/`span_id` | Use `WithContext` methods, `ctx` from `r.Context()` |
| **SSE events not arriving** | Connection opens, no events | `http.Flusher` supported, `X-Accel-Buffering: no` for Nginx, `flusher.Flush()` called |

> **See also:** [AI_PROVIDERS_SETUP_GUIDE.md](AI_PROVIDERS_SETUP_GUIDE.md) for AI provider troubleshooting, [DISTRIBUTED_TRACING_GUIDE.md](../observability/DISTRIBUTED_TRACING_GUIDE.md) for trace debugging.

---

## 18. Quick Reference

### Minimal Lifecycle Wiring

Use the agent and framework construction from Step 7 above. After registering
the HTTP capabilities and before calling `Run`, add the managed initializer:

```go
// Fragment inside run(); agent and framework have already been constructed.
framework.RegisterRunnable(&orchestratorInitializer{agent: agent})
defer agent.stopOrchestrator()

ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer cancel()
if err := framework.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
    return fmt.Errorf("run framework: %w", err)
}
return nil
```

`orchestratorInitializer` and `stopOrchestrator` are application types/methods,
defined in the complete
[agent-with-orchestration implementation](https://github.com/truvaagents/truva-g3/blob/main/examples/agent-with-orchestration/research_agent.go).
The initializer uses the framework discovery retry interval and `GetDiscovery()`;
handlers use a synchronized orchestrator accessor and return HTTP 503 while it
is unavailable. Cleanup runs after HTTP draining and prevents a late initializer
from publishing an orchestrator. This keeps startup recovery, request handling,
and shutdown consistent with the lifecycle described in Step 7.

### Environment Variables Reference

| Variable | Required | Description |
|----------|----------|-------------|
| `REDIS_URL` | Yes | Redis connection URL |
| `PORT` | Yes | HTTP server port |
| `OPENAI_API_KEY` | One AI key required | OpenAI API key |
| `ANTHROPIC_API_KEY` | One AI key required | Anthropic API key |
| `TRUVAG3_CORS_HEADERS` | Custom CORS policy only | Applied before functional options; `WithCORSDefaults()` overwrites it with `*`. Preserve the UI headers when configuring a restricted policy |
| `TRUVAG3_SYNTHESIS_MAX_TOKENS` | No | Max tokens for synthesis (default: 30000; reasoning and final output share the cap) |
| `TRUVAG3_EXECUTION_DEBUG_STORE_ENABLED` | No | Store orchestration DAGs in the versioned DB 0 execution-debug subspace for Registry Viewer |
| `TRUVAG3_LLM_DEBUG_ENABLED` | No | Store LLM request/response payloads for debugging |
| `DEV_MODE` | No | Enable verbose logging |
| `TRUVAG3_LOG_LEVEL` | No | `debug`, `info`, `warn`, `error` |
| `TRUVAG3_DEBUG` | No | Enable debug mode (sets level to `debug`) |
| `APP_ENV` | No | `development`, `staging`, `production` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | No | OpenTelemetry collector endpoint |
| `TRUVAG3_PLAN_MAX_TOKENS` | No | Max tokens for planning (default: 20000) |
| `TRUVAG3_{PROVIDER}_MODEL_{ALIAS}` | No | Override model alias (e.g., `TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-sol`) |
| `TRUVAG3_SKILLS_ENABLED` | No | Enable skill processing; the effective binding list must also be nonempty |
| `TRUVAG3_SKILL_BINDINGS_JSON` | No | Replace the complete code-owned skill binding list with deployment configuration |
| `TRUVAG3_REDIS_NAMESPACE` | No | Select the deployment namespace for all versioned DB 0 keys; management and runtime must use the same value |
| `TRUVAG3_SKILLS_API_URL` | No | Setup-only override for the Skills management API base URL |
| `TRUVAG3_SKIP_SKILLS_SYNC` | No | Setup-only `true` switch that skips automatic best-effort synchronization; strict commands ignore it |

For additional AI provider keys (`GROQ_API_KEY`, `DEEPSEEK_API_KEY`, `GEMINI_API_KEY`), base URL overrides, and Ollama setup, see [AI_PROVIDERS_SETUP_GUIDE.md](AI_PROVIDERS_SETUP_GUIDE.md). For the full streaming chat agent .env checklist, see [Step 8: Streaming Chat Agent .env Checklist](#streaming-chat-agent-env-checklist).

---

## See Also

### Core Documentation
- [Security Implementation Guide](../operations/SECURITY_IMPLEMENTATION_GUIDE.md) - Check what a user can do and supply a current credential before each agent or tool call.
- [orchestration/README.md](https://github.com/truvaagents/truva-g3/blob/main/orchestration/README.md) - Orchestration module reference
- [docs/orchestration/LLM_PLANNING_PROMPT_GUIDE.md](../orchestration/LLM_PLANNING_PROMPT_GUIDE.md) - PromptConfig deep dive
- [TOOL_DEVELOPMENT_GUIDE.md](TOOL_DEVELOPMENT_GUIDE.md) - Tool development (counterpart to this guide)
- [TOOL_SCHEMA_DISCOVERY_GUIDE.md](TOOL_SCHEMA_DISCOVERY_GUIDE.md) - 3-phase AI payload generation (descriptions, field hints, schema validation)
- [AI_PROVIDERS_SETUP_GUIDE.md](AI_PROVIDERS_SETUP_GUIDE.md) - Provider aliases, model aliases, failover behavior, K8s secrets/ConfigMaps, operational scenarios
- [AGENT_SKILLS_GUIDE.md](../orchestration/AGENT_SKILLS_GUIDE.md) - Skill authoring, explicit binding, provider composition, progressive loading, operations, and troubleshooting

### Advanced Features
- [Keycloak, Istio and OPA tutorial](../operations/SECURITY_KEYCLOAK_ISTIO_IMPLEMENTATION_GUIDE.md) - Follow a report that outlasts its first access token and see how each tool call is authorized.
- [HUMAN_IN_THE_LOOP_USER_GUIDE.md](../orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md) - Complete HITL guide: checkpoint stores, expiry callbacks, `BuildResumeContext`, status lifecycle, and configuration
- [ASYNC_ORCHESTRATION_GUIDE.md](../orchestration/ASYNC_ORCHESTRATION_GUIDE.md) - Async task system: HTTP 202 + polling, worker pools, task handlers, progress reporting, HITL integration

### Telemetry & Observability
- [DISTRIBUTED_TRACING_GUIDE.md](../observability/DISTRIBUTED_TRACING_GUIDE.md) - Complete distributed tracing guide
- [LOGGING_IMPLEMENTATION_GUIDE.md](../observability/LOGGING_IMPLEMENTATION_GUIDE.md) - Logging patterns and standards
- [telemetry/README.md](https://github.com/truvaagents/truva-g3/blob/main/telemetry/README.md) - Telemetry module API reference

### Reference Implementations

Reference code can lag the contracts above. In particular, travel-chat-agent's
current startup still contains an unmanaged discovery initializer and its chat
metric declaration includes a session-ID label. Use its SSE/session protocol
patterns, but use Step 7's managed Runnable lifecycle and Step 12's bounded
metric-label rules when generating a new agent. Report such drift in the new
agent's conformance ledger; it does not override this guide.

The DevOps chat example now uses managed initialization in
[lifecycle.go](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-chat-agent/lifecycle.go), bounded probes and
package-initialized metric declarations with matching adapter emitters. Its
[main.go](https://github.com/truvaagents/truva-g3/blob/main/examples/devops-chat-agent/main.go) installs configured logging
before the debug and memory helpers capture it. Its fixtures exercise startup
cancellation and actual metric exports. Assess the specific copied path; these
checks do not certify every legacy adapter in the example.

| Agent | Type | Key Features |
|-------|------|--------------|
| [examples/travel-chat-agent](https://github.com/truvaagents/truva-g3/tree/main/examples/travel-chat-agent) | Streaming | SSE streaming, session management, conversation history, multi-phase planning |
| [examples/agent-with-orchestration](https://github.com/truvaagents/truva-g3/tree/main/examples/agent-with-orchestration) | Non-streaming | Natural language + workflow orchestration, predefined DAGs, AI synthesis toggle |
| [examples/agent-with-human-approval](https://github.com/truvaagents/truva-g3/tree/main/examples/agent-with-human-approval) | Streaming + HITL | Human approval checkpoints, auto-resume timeouts, approval audit trail |
| [examples/event-driven-agent](https://github.com/truvaagents/truva-g3/tree/main/examples/event-driven-agent) | Async + HITL | Webhook ingestion, alert dedup, async task queue, HITL approval for high-stakes ops |
