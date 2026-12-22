# TruvaG3 Orchestration Module

Multi-agent coordination with AI-driven orchestration and declarative workflows.

## Table of Contents

1. [What Does This Module Do?](#1-what-does-this-module-do)
2. [Quick Start](#2-quick-start)
3. [How It Works](#3-how-it-works)
   - [Credentials for long-running calls](#credentials-for-long-running-calls)
4. [AI Orchestration in Detail](#4-ai-orchestration-in-detail)
   - [LLM-Generated Execution Plan Structure](#llm-generated-execution-plan-structure)
5. [Workflow Engine in Detail](#5-workflow-engine-in-detail)
6. [When to Use Each Mode](#6-when-to-use-each-mode)
7. [Async Tasks for Long-Running Operations](#7-async-tasks-for-long-running-operations)
8. [Human-in-the-Loop (HITL) Approval](#8-human-in-the-loop-hitl-approval)
9. [Architecture & Design Decisions](#9-architecture--design-decisions)
10. [How Everything Fits Together](#10-how-everything-fits-together)
11. [Performance & Caching](#11-performance--caching-explained)
12. [Monitoring & Metrics](#12-monitoring--metrics---know-whats-happening)
13. [Configuration](#13-configuration)
14. [Usage Patterns](#14-usage-patterns)
15. [Requirements](#15-requirements)
16. [Scaling to Hundreds of Agents](#16-scaling-to-hundreds-of-agents---capability-provider-architecture)
17. [Performance Considerations](#17-performance-considerations)
18. [Streaming Support](#18-streaming-support)
    - [Clarification Requests](#clarification-requests)
    - [Following a delegated question](#following-a-delegated-question)
19. [Potential Enhancements](#19-potential-enhancements)
20. [API Reference](#20-api-reference)
21. [Best Practices & Tips](#21-best-practices--tips)
22. [Production-Ready Enhancements](#22-production-ready-enhancements)
23. [Agent Skills](#23-agent-skills)
24. [Summary](#24-summary---what-youve-learned)

## 1. What Does This Module Do?

Think of this module as the **conductor of an orchestra**. Just like a conductor coordinates musicians to create beautiful music, this module coordinates multiple agents to accomplish complex tasks.

It provides two powerful ways to orchestrate agents and tools:

1. **AI Orchestration** - Tell it what you want in natural language, and AI figures out which tools and agents to call
2. **Workflow Engine** - Define step-by-step "recipes" that execute reliably every time
3. **Memory Pipeline Hooks** - Shared agent memory (`BuildMemoryHooks`) for cross-agent visibility, and per-user memory (`BuildUserMemoryHooks`) for personal assistant personalization

### Real-World Analogy: The Coffee Shop

Imagine running a coffee shop with different workers:
- **Barista** - Makes coffee (like a data processing tool)
- **Cashier** - Takes orders (like an API gateway tool)
- **Baker** - Makes pastries (like a report generator tool)

The orchestration module ensures:
1. The cashier takes the order
2. The barista and baker work **in parallel** (no waiting!)
3. Everything comes together for the customer

That's exactly how it coordinates your tools and agents!

## 2. Quick Start

### Installation

```go
import "github.com/truvaagents/truva-g3/orchestration"
```

### Two Ways to Orchestrate

#### Option 1: AI-Driven (Natural Language)
```go
// Just describe what you want in plain English
response, _ := orchestrator.ProcessRequest(ctx,
    "Analyze Tesla stock and summarize recent news",
    nil,
)

// Behind the scenes:
// 1. AI reads your request
// 2. Looks at available tools and agents (stock-tool, news-tool, analyzer-agent)
// 3. Creates an execution plan
// 4. Calls components in the right order
// 5. Combines results into a coherent response
```

#### Option 2: Workflow (Predictable Recipes)
```yaml
# Define exact steps like a recipe
name: analyze-stock
steps:
  - name: get-price          # Step 1: Get the data
    tool: stock-tool         # Using a tool (passive component)
    action: fetch_price
    
  - name: get-news           # Step 2: Get news (parallel with step 1!)
    tool: news-tool          # Another tool
    action: fetch_latest
    
  - name: analyze            # Step 3: Analyze everything
    agent: ai-analyzer       # Using an agent (active orchestrator)
    action: analyze
    inputs:
      price: ${steps.get-price.output}  # Use output from step 1
      news: ${steps.get-news.output}    # Use output from step 2
    depends_on: [get-price, get-news]   # Wait for both
```

## 3. How It Works

### The Two Orchestration Modes Explained

#### 1. AI Orchestration - The Smart Assistant
**How it works:** Like having a smart assistant who understands your request and figures out what to do.

```
Your Request: "Analyze Apple stock"
     ↓
1. AI understands: "User wants stock analysis"
     ↓
2. AI checks available components: "I have stock-price tool, news tool, and analyzer agent"
     ↓
3. AI creates plan: "First get price and news from tools, then analyze with agent"
     ↓
4. Executes plan: Calls tools and agents in parallel where possible
     ↓
5. AI synthesizes: Combines all responses into one answer
     ↓
Your Response: "Apple stock is up 3% today. Based on news about..."
```

#### 2. Workflow Engine - The Recipe Book
**How it works:** Like following a recipe - same steps every time, predictable results.

```
Workflow: Daily Report
     ↓
1. Read recipe: "Get sales, inventory, and customers"
     ↓
2. Execute in parallel: All three can run at once!
     ↓
3. Wait for dependencies: Report generator waits for all data
     ↓
4. Variable substitution: ${steps.sales.output} becomes actual data
     ↓
5. Return outputs: Structured result every time
```

### 🔧 Core Components Explained

| Component | What It Does | Real-World Analogy |
|-----------|--------------|-------------------|
| **Component Catalog** | Keeps track of all available tools and agents and what they can do | Like a phone book of workers and their skills |
| **Smart Executor** | Runs multiple tool/agent calls in parallel when possible | Like a project manager coordinating team members |
| **AI Synthesizer** | Combines responses from multiple tools and agents into one answer | Like an editor combining reporter stories into one article |
| **Workflow Engine** | Executes predefined step-by-step processes | Like a factory assembly line |
| **DAG Scheduler** | Figures out what can run in parallel | Like a smart scheduler who knows task dependencies |
| **Routing Cache** | Remembers recent decisions to speed things up | Like remembering phone numbers instead of looking them up |

### Credentials for long-running calls

A turn can outlive its access token. If a token expires after five minutes,
a quote lookup at minute eight needs a current credential. Configure a
`CredentialProvider` once on the orchestrator. The framework asks it for
authentication headers just before each tool or agent call. Your application
chooses how to renew credentials and when to deny access.

Try the [working Go example](credentials_example_test.go) with Go 1.27.5 or
later. From the repository root, run

```bash
cd orchestration
go test -count=1 -run '^ExampleCredentialProvider$' -v .
```

Expect `PASS`. The example tests a synthetic quote credential directly and
asks a real workflow executor to trade using a read-only grant. The executor
returns `ErrActionDenied` before sending anything. No cluster, token or model
key is needed.

For an existing orchestrator, add the same `CredentialConfig` to
`OrchestratorDependencies.Credentials` before calling
`CreateResolvedOrchestrator`. Pass each verified user's grant through the
execution context under an application-private key. Check the operation,
destination, method and body digest for each `CallID`. Cancel the context if
the grant is revoked. Each nested agent must verify its own incoming request.

If you omit `Credentials`, the existing bearer token rules apply. Once
enabled, the provider owns every declared header, including optional ones.
Remove conflicting propagated headers. See the [Security Implementation Guide](../docs/operations/SECURITY_IMPLEMENTATION_GUIDE.md)
and [failure handling](../docs/orchestration/ERROR_HANDLING_GUIDE.md#protected-call-failures).

## 4. AI Orchestration in Detail

### Step-by-Step: How AI Processes Your Request

#### Example: "Get me a comprehensive analysis of Tesla"

**Step 1: Understanding (Natural Language → Intent)**
```javascript
You say: "Get me a comprehensive analysis of Tesla"
          ↓
AI understands: {
  "intent": "analyze_company",
  "target": "Tesla",
  "scope": "comprehensive"
}
```

**Step 2: Discovery (Finding the Right Workers)**
```javascript
AI checks catalog:
✓ financial-tool     -> can get financials
✓ news-tool         -> can get news
✓ sentiment-agent    -> can analyze sentiment
✓ technical-agent    -> can do technical analysis

AI decides: "I'll use both tools and agents!"
```

**Step 3: Smart Planning (Creating Execution Order)**
```javascript
AI creates plan:
1. [Parallel Group 1]
   - financial-tool: get_financials("TSLA")
   - news-tool: get_recent_news("Tesla")
   
2. [Parallel Group 2] 
   - sentiment-agent: analyze(news_data)
   - technical-agent: analyze(financial_data)
   
3. [Final Step]
   - Synthesize all results into coherent analysis
```

**Step 4: Synthesis (Making Sense of Everything)**
```javascript
Tool and agent responses:
- Financial Tool: "Revenue $96B, up 35% YoY..."
- News Tool: "Tesla announces new factory..."
- Sentiment Agent: "72% positive sentiment..."
- Technical Agent: "RSI 65, bullish trend..."
          ↓
AI combines into:
"Tesla shows strong growth with $96B revenue (+35% YoY).
Recent factory announcement drives positive sentiment (72%).
Technical indicators suggest continued bullish trend.
Recommendation: Strong Buy"
```

### LLM-Generated Execution Plan Structure

When the AI orchestrator processes a natural language request, the LLM generates a **DAG-based execution plan** in JSON format. This plan defines which tools/agents to call, their parameters, and dependencies between steps.

#### JSON Plan Structure

```json
{
  "plan_id": "travel-plan-1766115892559988547",
  "steps": [
    {
      "step_id": "step-1",
      "agent_name": "stock-service",
      "capability": "stock_quote",
      "description": "Get TSLA stock quote to calculate funds",
      "parameters": {"symbol": "TSLA"},
      "depends_on": []
    },
    {
      "step_id": "step-2",
      "agent_name": "country-info-tool",
      "capability": "get_country_info",
      "description": "Get Switzerland currency info",
      "parameters": {"country": "Switzerland"},
      "depends_on": []
    },
    {
      "step_id": "step-3",
      "agent_name": "currency-tool",
      "capability": "convert_currency",
      "description": "Convert USD to CHF using step-1 & step-2 data",
      "parameters": {
        "from": "USD",
        "to": "{{step-2.response.data.currency.code}}",
        "amount": "{{step-1.response.data.price}}"
      },
      "depends_on": ["step-1", "step-2"]
    },
    {
      "step_id": "step-4",
      "agent_name": "geocoding-tool",
      "capability": "geocode_location",
      "description": "Get Zurich coordinates for weather lookup",
      "parameters": {"location": "Zurich"},
      "depends_on": []
    },
    {
      "step_id": "step-5",
      "agent_name": "weather-tool-v2",
      "capability": "get_current_weather",
      "description": "Get Zurich weather using coordinates from step-4",
      "parameters": {
        "lat": "{{step-4.response.data.lat}}",
        "lon": "{{step-4.response.data.lon}}"
      },
      "depends_on": ["step-4"]
    },
    {
      "step_id": "step-6",
      "agent_name": "news-tool",
      "capability": "search_news",
      "description": "Search news about Zurich",
      "parameters": {"query": "Zurich", "max_results": 5},
      "depends_on": []
    }
  ]
}
```

#### Key Fields

| Field | Description |
|-------|-------------|
| `plan_id` | Unique identifier for the execution plan |
| `step_id` | Unique identifier for each step (used in `depends_on` references) |
| `agent_name` | The tool/agent to call (discovered via Redis) |
| `capability` | The specific capability/action to invoke |
| `parameters` | Input parameters, may include template references |
| `depends_on` | Array of step IDs that must complete before this step runs |

#### Template References

Parameters can reference outputs from previous steps using the template syntax:
- `{{step-N.response.data.field}}` - Access nested field from step N's response
- At execution time, templates are resolved with actual values from completed steps

#### DAG Visualization: Parallel Execution Groups

The executor analyzes `depends_on` to determine which steps can run in parallel:

```
┌─────────────────────────────────────────────────────────────────────┐
│  PARALLEL GROUP 1 (4 independent steps - no dependencies)          │
├─────────────────────────────────────────────────────────────────────┤
│                                                                     │
│  ┌─────────────┐  ┌─────────────────┐  ┌──────────────┐  ┌───────┐ │
│  │   step-1    │  │     step-2      │  │    step-4    │  │step-6 │ │
│  │ stock_quote │  │ get_country_info│  │geocode_location│ │ news │ │
│  │  (TSLA)     │  │  (Switzerland)  │  │   (Zurich)   │  │       │ │
│  └──────┬──────┘  └────────┬────────┘  └──────┬───────┘  └───────┘ │
│         │                  │                  │                     │
└─────────┼──────────────────┼──────────────────┼─────────────────────┘
          │                  │                  │
          ▼                  ▼                  ▼
┌─────────────────────────────────────────────────────────────────────┐
│  PARALLEL GROUP 2 (2 dependent steps - wait for dependencies)      │
├─────────────────────────────────────────────────────────────────────┤
│                                                                     │
│  ┌───────────────────────────────┐    ┌──────────────────────────┐ │
│  │           step-3              │    │         step-5           │ │
│  │     convert_currency          │    │   get_current_weather    │ │
│  │  depends_on: [step-1, step-2] │    │   depends_on: [step-4]   │ │
│  │                               │    │                          │ │
│  │  amount: {{step-1...price}}   │    │  lat: {{step-4...lat}}   │ │
│  │  to: {{step-2...currency}}    │    │  lon: {{step-4...lon}}   │ │
│  └───────────────────────────────┘    └──────────────────────────┘ │
│                                                                     │
└─────────────────────────────────────────────────────────────────────┘
                              │
                              ▼
                    ┌─────────────────┐
                    │    RESPONSE     │
                    │  (all 6 steps   │
                    │   aggregated)   │
                    └─────────────────┘
```

**Execution Flow:**
1. **Group 1**: Steps 1, 2, 4, 6 execute concurrently (no dependencies)
2. **Group 2**: Steps 3, 5 execute concurrently after their dependencies complete
3. **Response**: All results are aggregated and optionally synthesized by AI

#### Intelligent Error Recovery

When a step fails (e.g., wrong parameters, validation errors), the executor uses a **4-layer error recovery system**:

| Layer | Component | Trigger | Capability |
|-------|-----------|---------|------------|
| **Layer 1** | Auto-Wirer | Before execution | Exact name matching, type coercion |
| **Layer 2** | Micro-Resolver | Before execution | LLM extracts values from source data |
| **Layer 3** | Error Analyzer | Eligible 4xx without explicit retry refusal; correction gates pass | LLM suggests parameter corrections |
| **Layer 4** | Semantic Retry | No explicit retry refusal, correction gates pass, Layer 3 cannot fix, source data available | LLM computes derived values with full context |

**Example: Layer 4 Semantic Retry in Action**

This is a hypothetical opt-in walkthrough, not the shipped `currency-tool`'s
behavior. Its amount-validation error currently sends `retryable:false`, which
stops all same-step retries. The flow below requires `retryable:true` for that
safely correctable error and the executor's correction gates to permit it.

```
User: "Sell 100 Tesla shares and convert to EUR"

Step 1: stock_quote("TSLA") → {price: 468.285}

Step 3: convert_currency({amount: 0}) → HTTP 400 "amount must be > 0"
        ↓
Layer 3: ErrorAnalyzer says "cannot fix - don't know the amount"
        ↓
Layer 4: ContextualReResolver sees:
         - User query: "sell 100 shares"
         - Source data: {price: 468.285}
         - Computes: 100 × 468.285 = 46,828.50
        ↓
Retry:  convert_currency({amount: 46828.5}) → HTTP 200 ✓
```

> 📖 **Full Details**: See [LLM-First Hybrid Parameter Resolution](#22-production-ready-enhancements) for the complete 4-layer architecture.

#### Observing Plans in Jaeger

The execution plan and its execution are fully traced in Jaeger:

1. **Find the trace**: Use the `request_id` from your API response to search in Jaeger
2. **Plan generation span**: Look for `orchestrator.plan` span with attributes:
   - `plan_steps`: Number of steps in the plan
   - `ai.tokens_used`: Tokens consumed by LLM for planning
   - `ai.model`: Model used (e.g., `gpt-4o-mini`)
3. **Step execution spans**: Each `executor.step.*` span shows:
   - `step_id`: Which step executed
   - `agent_name`: Tool/agent called
   - `capability`: Action invoked
   - `duration`: Execution time
   - `status`: Success/failure
4. **Parallel execution**: Steps in the same group will have overlapping timestamps

**Example Jaeger URL:**
```
http://localhost:16686/trace/<trace_id>
```

**Key Metrics from Trace:**
| Metric | Where to Find |
|--------|---------------|
| Plan generation time | `orchestrator.plan` span duration |
| Total execution time | Root span duration |
| Per-step latency | Individual `executor.step.*` spans |
| LLM token usage | `ai.tokens_used` attribute |
| Parallelization efficiency | Compare overlapping step timestamps |

### Setting Up AI Orchestration

```go
// Step 1: Set up discovery (the registry for tools and agents)
// Set environment: export REDIS_URL="redis://localhost:6379"
discovery := core.NewRedisDiscovery(os.Getenv("REDIS_URL"))  // e.g., "redis://localhost:6379"

// Step 2: Set up AI (the brain)
aiClient, _ := ai.NewClient(
    ai.WithProvider("openai"),
    ai.WithAPIKey(apiKey),
)

// Step 3: Create orchestrator with dependencies
deps := orchestration.OrchestratorDependencies{
    Discovery: discovery,  // Required: Agent/tool discovery
    AIClient:  aiClient,   // Required: LLM for routing decisions
    // Optional dependencies (can be nil):
    // CircuitBreaker: cb,  // For sophisticated resilience
    // Logger: logger,      // For structured logging
    // Telemetry: telemetry,// For observability
}

config := orchestration.DefaultConfig()
config.CacheEnabled = true  // Remember recent decisions
config.ExecutionOptions.MaxConcurrency = 10  // Run up to 10 tools/agents at once

orchestrator, err := orchestration.CreateOrchestrator(config, deps)
if err != nil {
    log.Fatal(err)
}

// Step 4: Start the orchestrator
orchestrator.Start(ctx)

// Step 5: Just ask questions!
response, _ := orchestrator.ProcessRequest(ctx,
    "What's the weather and traffic like in NYC?",
    nil,
)
fmt.Println(response.Response)
// Output: "Current NYC weather is 72°F and sunny. 
//          Traffic is moderate with 25 min delays on I-95..."
```

#### Quick Start with Simple Orchestrator

```go
// For rapid prototyping - zero configuration required!
orchestrator := orchestration.CreateSimpleOrchestrator(discovery, aiClient)

// That's it! Start using immediately
response, _ := orchestrator.ProcessRequest(ctx,
    "Analyze Apple stock performance",
    nil,
)
```

## 5. Workflow Engine in Detail

### How Workflows Work - The Smart Recipe Executor

#### Understanding DAG Execution (It's Simpler Than It Sounds!)

**DAG = Directed Acyclic Graph** - Fancy words for "tasks with dependencies"

Think of it like cooking dinner:
```yaml
steps:
  - name: boil-water        # Can start immediately
  - name: chop-vegetables   # Can also start immediately (parallel!)
  - name: cook-pasta
    depends_on: [boil-water]  # Must wait for water
  - name: make-sauce
    depends_on: [chop-vegetables]  # Must wait for veggies
  - name: combine-dish
    depends_on: [cook-pasta, make-sauce]  # Waits for both
```

The workflow engine automatically figures out:
```
[boil-water]  [chop-vegetables]  <- These run in parallel!
      ↓              ↓
[cook-pasta]   [make-sauce]       <- These also run in parallel!
      \            /
       [combine-dish]             <- This waits for both
```

### Three Powerful Discovery Methods

#### 1. Direct Component Discovery
```yaml
steps:
  - name: get-price
    tool: stock-price-tool  # "I want THIS specific tool"
    action: fetch_price
```

#### 2. Capability-Based Discovery  
```yaml
steps:
  - name: analyze-text
    capability: sentiment_analysis  # "I need ANY component that can do this"
    action: analyze
    # Engine finds available tools/agents: sentiment-tool-v1, sentiment-agent-v2, etc.
    # Picks the best one (healthy, lowest load)
```

#### 3. Dynamic Component Discovery
```yaml
# No hardcoded URLs needed!
# Workflow says: "I need financial-advisor-agent" or "I need stock-price-tool"
# Discovery returns: "It's at http://10.0.0.5:8080" 
# But if it moves to http://10.0.0.9:9090, workflow still works!
```

### Complete Workflow Example: Investment Analysis

```yaml
name: investment-analysis
version: "1.0"
description: Analyze a stock for investment decisions

inputs:
  symbol:
    type: string
    required: true
    description: Stock symbol (e.g., AAPL, TSLA)

steps:
  # Phase 1: Gather Data (all run in parallel!)
  - name: get-price
    tool: market-data-tool     # Tool for data fetching
    action: fetch_price
    inputs:
      symbol: ${inputs.symbol}
    timeout: 5s
    
  - name: get-news
    capability: news_aggregation  # Find ANY news tool or agent
    action: fetch_recent
    inputs:
      query: ${inputs.symbol}
      limit: 10
    
  - name: get-sentiment
    tool: social-sentiment-tool  # Tool for sentiment data
    action: analyze
    inputs:
      symbol: ${inputs.symbol}
    retry:  # Handle flaky services
      max_attempts: 3
      backoff: exponential
      initial_wait: 1s
    
  # Phase 2: Analysis (waits for data, then parallel)
  - name: technical-analysis
    agent: technical-analyzer    # Agent for complex analysis
    action: analyze_technicals
    inputs:
      price_data: ${steps.get-price.output}
    depends_on: [get-price]
    
  - name: news-analysis
    agent: ai-news-analyzer      # Agent for intelligent analysis
    action: analyze_impact
    inputs:
      articles: ${steps.get-news.output}
      sentiment: ${steps.get-sentiment.output}
    depends_on: [get-news, get-sentiment]
    
  # Phase 3: Generate Report (waits for all analysis)
  - name: final-report
    agent: ai-advisor           # Agent for orchestration and synthesis
    action: generate_recommendation
    inputs:
      price: ${steps.get-price.output}
      technical: ${steps.technical-analysis.output}
      news_impact: ${steps.news-analysis.output}
    depends_on: [technical-analysis, news-analysis]

outputs:
  recommendation: ${steps.final-report.output.action}  # BUY/SELL/HOLD
  confidence: ${steps.final-report.output.confidence}   # 0-100%
  report: ${steps.final-report.output.summary}

on_error:
  strategy: continue  # Keep going even if one service fails
```

### Using Workflows in Code

```go
// Step 1: Validate and consume the provider-neutral workflow capability.
requirements, err := orchestration.RequirementsForFeatures(
    nil,
    orchestration.BackendFeatureWorkflow,
)
if err != nil {
    log.Fatal(err)
}
if err := backends.ValidateFor(requirements); err != nil {
    log.Fatal(err)
}
engine := orchestration.NewWorkflowEngine(discovery, backends.Workflow(), logger)

// Step 2: Load your workflow (from file or string)
yamlData, _ := os.ReadFile("investment-analysis.yaml")
workflow, _ := engine.ParseWorkflowYAML(yamlData)

// Step 3: Execute with inputs
inputs := map[string]interface{}{
    "symbol": "AAPL",
}

execution, err := engine.ExecuteWorkflow(ctx, workflow, inputs)
if err != nil {
    log.Printf("Workflow failed: %v", err)
    return
}

// Step 4: Use the results!
fmt.Printf("Recommendation: %s\n", execution.Outputs["recommendation"])
fmt.Printf("Confidence: %.0f%%\n", execution.Outputs["confidence"])
fmt.Printf("Analysis: %s\n", execution.Outputs["report"])

// Step 5: Check what happened (optional)
for stepName, step := range execution.Steps {
    fmt.Printf("Step %s: %s (took %v)\n", 
        stepName, step.Status, step.EndTime.Sub(*step.StartTime))
}
```

`backends` is created once by application bootstrap. New workflow/runtime code
should consume the narrow `WorkflowStateStore` returned by `backends.Workflow()`,
not construct Redis itself. `StateStore` is an alias for that workflow-scoped
contract. Direct Redis composition uses
`NewRedisStateStoreWithClient(client, keyspace, ttl)`; the obsolete
`NewRedisStateStore` constructor is removed.

### How Variables Work - Data Flow Between Steps

```yaml
# Variables let steps share data, like passing ingredients in cooking!

steps:
  - name: step-one
    tool: data-fetcher          # Tool fetches data
    action: get_data
    # This step produces output
    
  - name: step-two
    agent: processor            # Agent processes data
    action: process
    inputs:
      data: ${steps.step-one.output}  # Uses output from step-one!
      # At runtime, this becomes the actual data
    depends_on: [step-one]

# You can also use:
# ${inputs.fieldName}           - Input parameters
# ${steps.stepName.output}      - Full output object
# ${steps.stepName.output.field} - Specific field from output
```

## 5.1 When to Use the Orchestration Module

Use this module when you need capabilities beyond basic tool/agent coordination:

| Capability | Without Orchestration | With Orchestration |
|------------|----------------------|-------------------|
| Tool discovery | Manual HTTP calls | Automatic via registry |
| Error handling | Fail or basic retry | AI analyzes eligible errors and proposes corrections within permission/budget gates |
| Multi-tool workflows | Custom coordination code | Declarative YAML or AI-planned |
| Parameter generation | Manual payload construction | **LLM-generated from natural language** |
| Retry logic | Simple exponential backoff | Bounded unchanged retries or eligible semantic correction |

### Key Features You Get

1. **Intelligent Error Recovery (Layer 4 Semantic Retry)**
   - LLM analyzes eligible non-transient input errors, subject to correction gates
   - Can correct parameters when the response does not explicitly refuse retries
   - Retries corrected inputs within the correction and attempt budgets
   - A location correction such as "Flower Mound, TX" → "Flower Mound, US" is
     hypothetical: the shipped weather tool's input-error responses use
     `retryable:false` and stop same-step correction and resends. A standard Go
     `ToolError` serializes an unset `Retryable` as false; custom envelopes can
     omit the field and retain bounded status-based compatibility.

2. **AI-Powered Orchestration**
   - Natural language request processing
   - Dynamic tool/agent selection
   - Intelligent parameter binding

3. **Workflow Engine**
   - Declarative YAML workflows
   - Parallel and sequential execution
   - Template variable interpolation

> **Note**: If your agent only needs basic tool calls without intelligent retry, you can use `core` directly. For smarter error recovery, use this module.

## 6. When to Use Each Mode

### Use AI Orchestration When:
- Processing natural language requests
- Tool/agent selection needs to be dynamic
- Tasks require intelligent routing decisions
- Exploring new tool and agent combinations

### Use Workflows When:
- Processes are well-defined and repeatable
- You need guaranteed execution order
- Predictable performance is important
- Avoiding LLM costs for routine tasks

## 7. Async Tasks for Long-Running Operations

### The Problem: When AI Takes Too Long

Imagine you walk into a restaurant and order a slow-cooked brisket. The waiter doesn't make you stand at the counter for 6 hours waiting—they give you a ticket number and tell you they'll let you know when it's ready.

The same principle applies to AI orchestration. When your workflow involves:
- Multiple tool calls executed in sequence or parallel
- AI reasoning that takes 30+ seconds
- External API calls with unpredictable latency
- Complex research tasks spanning several services

...the HTTP connection might timeout before you get results. Your client is left wondering: "Did it fail? Is it still running?"

### The Solution: HTTP 202 + Polling Pattern

TruvaG3 provides an async task system that works like that restaurant ticket:

```
┌─────────────────────────────────────────────────────────────────────┐
│                     Async Task Flow                                 │
├─────────────────────────────────────────────────────────────────────┤
│                                                                     │
│   1. Client submits task    →  HTTP 202 + Task ID (instant)        │
│   2. Worker processes task  →  Background (takes as long as needed) │
│   3. Client polls status    →  GET /tasks/{id} (progress updates)   │
│   4. Task completes         →  Results available in response        │
│                                                                     │
└─────────────────────────────────────────────────────────────────────┘
```

The framework provides two components:
- **TaskAPIHandler**: Accepts task submissions, returns HTTP 202 immediately
- **TaskWorkerPool**: Processes tasks in background with configurable concurrency

### When to Use Async Tasks

| Scenario | Sync (Regular HTTP) | Async (Task System) |
|----------|---------------------|---------------------|
| Single tool call (< 5s) | ✅ | Overkill |
| Multi-tool orchestration (< 30s) | ✅ | Optional |
| Complex AI research (30s - 5min) | ⚠️ Risky | ✅ Recommended |
| Batch processing or pipelines | ❌ Timeout likely | ✅ Required |

### Quick Example

```go
// Register an async-capable handler
workerPool.RegisterHandler("research", func(ctx context.Context, task *core.Task, reporter core.ProgressReporter) error {
    // Report progress as you go
    reporter.Report(&core.TaskProgress{
        CurrentStep: 1,
        TotalSteps:  3,
        Message:     "Calling weather service...",
    })

    // Use orchestrator for AI-driven tool selection
    response, err := orchestrator.ProcessRequest(ctx, task.Input["query"].(string), nil)
    if err != nil {
        return err
    }

    task.Result = response
    return nil
})
```

📖 **For complete implementation details, deployment patterns, and production configuration, see the [Async Orchestration Guide](../docs/orchestration/ASYNC_ORCHESTRATION_GUIDE.md).**

## 8. Human-in-the-Loop (HITL) Approval

For sensitive operations, the orchestration module supports pausing execution and waiting for human approval before proceeding.

Keep mandatory approval controls in place. The built-in executors cannot
combine [per-call credentials](#credentials-for-long-running-calls) with
[human approval](../docs/orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md#protected-execution).

### When to Use HITL

| Scenario | HITL Recommended |
|----------|------------------|
| Read-only queries (weather, stock prices) | ❌ No |
| Financial transactions (transfers, payments) | ✅ Yes |
| Data modifications (delete, bulk update) | ✅ Yes |
| Sensitive API calls (external integrations) | ✅ Yes |
| AI-generated execution plans | Optional (configurable) |

### Quick Start

```go
// 1. Validate and select the provider-neutral HITL capabilities assembled at
// application bootstrap (see Application Wiring above).
requirements, _ := orchestration.RequirementsForFeatures(
    nil,
    orchestration.BackendFeatureCrossInstanceHITL,
    orchestration.BackendFeatureHITLResume,
)
if err := backends.ValidateFor(requirements); err != nil {
    return err
}
checkpointStore := backends.Checkpoints()
commandStore := backends.Commands()

// 2. Create webhook handler to notify your approval system.
handler := orchestration.NewWebhookInterruptHandler(
    "https://your-service/hitl/webhook",
    commandStore,
)

// 3. Define policy: which operations need approval
policy := orchestration.NewRuleBasedPolicy(orchestration.HITLConfig{
    RequirePlanApproval:   true,                     // Approve all AI plans
    SensitiveCapabilities: []string{"transfer_funds", "delete_account"},
    SensitiveAgents:       []string{"payment-service"},
    DefaultTimeout:        5 * time.Minute,
    DefaultAction:         orchestration.CommandReject, // Reject on timeout
})

// 4. Create controller and attach to orchestrator
controller := orchestration.NewInterruptController(policy, checkpointStore, handler)
orchestrator := orchestration.NewAIOrchestrator(config, discovery, aiClient)
orchestrator.SetInterruptController(controller)

// 5. Resume ownership is separate from interruption policy.
resumer, err := orchestration.NewResumeCoordinator(
    backends.CheckpointResume(),
    orchestration.ResumeExecutorFunc(func(ctx context.Context, cp *orchestration.ExecutionCheckpoint) (*orchestration.ExecutionResult, error) {
        _, execution, err := orchestrator.ProcessRequestWithExecution(ctx, cp.OriginalRequest, cp.UserContext)
        return execution, err
    }),
    orchestration.DefaultResumeCoordinatorRuntimeConfig(),
)
if err != nil { return err }
httpHandler, err := orchestration.NewHITLHandler(
    controller, checkpointStore, orchestration.WithHITLResumer(resumer),
)
if err != nil { return err }
httpHandler.RegisterRoutes(mux)
```

### Four Interrupt Points

HITL can pause execution at different stages:

| Interrupt Point | Triggered When | Use Case |
|-----------------|----------------|----------|
| `plan_generated` | AI generates a plan | Approve overall strategy |
| `before_step` | Before each tool call | Approve individual operations |
| `after_step` | Reserved, not an active gate | Future output validation |
| `on_error` | Errors exceed retry threshold | Human escalation |

### Approval Flow

```
1. Execution reaches checkpoint → Creates ExecutionCheckpoint
2. Webhook notification sent to your system
3. Human reviews and responds:
   POST /hitl/command
   {"checkpoint_id": "...", "type": "approve"} // or "reject", "abort"
4. Resume execution:
   POST /hitl/resume/{checkpoint_id}
5. Coordinator claims ownership, invokes the adapter, and saves its real outcome
```

Only saved terminal success becomes HTTP 200 or SSE `done`. A second
interruption saves a parent-to-successor `continued` relationship before
returning JSON 202 or an SSE checkpoint event. Concurrent owners receive 409
`resume_in_progress`; ownership lost during work is the distinct
`resume_claim_lost`. Neither implies safe automatic retry.

SSE uses a request-local executor and `ProcessRequestStreamingWithExecution`.
HTTP/SSE disconnects cancel active work; accepted tasks use independent worker
contexts. Bounded detached cleanup follows settlement. The coordinator borrows
its dependencies and has no persistent background worker or `Close()`.
Explicit startup configuration may load
`TRUVAG3_HITL_RESUME_CLAIM_LEASE` (30s) and
`TRUVAG3_HITL_RESUME_CLEANUP_TIMEOUT` (5s). Neither changes checkpoint retention.

### Auto-Resume on Timeout

Configure automatic behavior when humans don't respond:

```bash
# Enable the lifecycle-owned expiry Runnable
export TRUVAG3_HITL_EXPIRY_ENABLED=true
export TRUVAG3_HITL_EXPIRY_INTERVAL=10s

# Default action on timeout: approve, reject, or abort
export TRUVAG3_HITL_DEFAULT_ACTION=reject
```

📖 **For complete HITL documentation including multi-pod deployment, metrics, and troubleshooting, see the [Human-in-the-Loop User Guide](../docs/orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md).**

## 8.1 Scheduled Task Execution

The `orchestration/` package ships the provider-neutral consumer contracts and
scheduled endpoint helper. The optional Redis provider supplies BRPOP and
Streams adapters; new applications expose them through
`OrchestrationBackends`, while `SchedulerBackends` remains a compatibility
convenience bundle.

**One-line agent integration:**

```go
orchestration.RegisterScheduledEndpoint(agent.BaseAgent, orchestratorFn)
```

This mounts `/api/v1/scheduled` on the agent. The centralized `scheduled-executor` service dispatches scheduled tasks to this endpoint when they fire.

**New interfaces in `core/`:** `TaskConsumer` + `TaskHandle` (borrow-then-settle pattern). Contract testing via `core/conformance/RunTaskConsumerConformance`.

📖 **For the full story -- architecture, delivery semantics, observability, troubleshooting, and extending to non-Redis backends -- see the [Scheduled Tasks Guide](../docs/orchestration/SCHEDULED_TASKS_GUIDE.md).**

## 9. Architecture & Design Decisions

### Why Orchestration Doesn't Import the AI Module

**Critical Design Decision**: The orchestration module uses `core.AIClient` interface instead of importing the `ai` module directly. This is intentional and follows the framework's "Zero Framework Dependencies" principle.

#### The Dependency Injection Pattern

```go
// ❌ NEVER DO THIS - Violates architectural principles
// orchestration/orchestrator.go
import "github.com/truvaagents/truva-g3/ai"  // FORBIDDEN: Module importing module

// ✅ THIS IS CORRECT - Interface-based dependency injection
import "github.com/truvaagents/truva-g3/core"  // Only import core

type AIOrchestrator struct {
    aiClient core.AIClient  // Uses interface from core, NOT ai module
}

func NewAIOrchestrator(config *OrchestratorConfig, discovery core.Discovery, aiClient core.AIClient) *AIOrchestrator {
    // AIClient is INJECTED as parameter, not created internally
    return &AIOrchestrator{
        aiClient: aiClient,  // Dependency injection
    }
}
```

#### How Applications Wire Everything Together

The application layer is responsible for creating both the AI client and orchestrator:

```go
// main.go - Application wires components together
import (
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/ai"            // App imports ai
    "github.com/truvaagents/truva-g3/orchestration" // App imports orchestration
)

func main() {
    // Step 1: Create AI client (from ai module)
    aiClient, _ := ai.NewClient(
        ai.WithProvider("openai"),
        ai.WithAPIKey(os.Getenv("OPENAI_API_KEY")),
    )

    // Step 2: Pass AI client to orchestrator (dependency injection)
    orchestrator := orchestration.CreateSimpleOrchestrator(discovery, aiClient)

    // The orchestrator now has AI capabilities WITHOUT importing ai module!
}
```

Storage and coordination use the same composition rule. The orchestration
package defines provider-neutral capabilities; the included Redis preset is
selected explicitly at the application boundary:

```go
ownedBackends, err := redisprovider.NewDefaultBackends(
    logger,
    redisprovider.WithDefaultBackendProviderOptions(
        redisprovider.WithNamespace("travel-chat-agent"),
    ),
)
if err != nil {
    log.Fatal(err)
}
defer ownedBackends.Close()
backends := ownedBackends.Backends()

config := orchestration.NewDefaultOrchestratorConfig()
config.ExecutionStore.Enabled = true
config.LLMDebug.Enabled = true
if err := orchestration.WireOrchestratorBackends(config, backends); err != nil {
    log.Fatal(err)
}

deps := orchestration.OrchestratorDependencies{
    Discovery: discovery,
    AIClient:  aiClient,
    Logger:    logger,
}

requirements, err := orchestration.RequirementsForFeatures(
    config,
    orchestration.BackendFeatureWorkflow,
)
if err != nil {
    log.Fatal(err)
}
if err := backends.ValidateFor(requirements); err != nil {
    log.Fatal(err)
}

orchestrator, err := orchestration.CreateResolvedOrchestrator(config, deps)
if err != nil {
    log.Fatal(err)
}
engine := orchestration.NewWorkflowEngine(discovery, backends.Workflow(), logger)
```

Applications register every value returned by `backends.Runnables()` with
`core.Framework` before calling `Run`, and close their clients only after the
framework stops. `NewDefaultBackends` returns the explicit ownership handle
shown above and delegates to the separately callable client configuration,
owned-client, provider-option, and preset constructors. The preset constructs
adapters but does not start goroutines or close application-owned clients. A
non-Redis provider supplies the same root options and getters, so runtime
consumers do not change.

Runnable composition is additive. Checkpoint expiry is a typed capability:
validation requires persistence, an expired-checkpoint source, and its runnable
processor. Checkpoint dependency options must precede an explicit processor;
the reverse order fails construction instead of silently replacing the
processor. The Redis preset constructs any missing default processor only after
the final dependencies are known. Provider-owned
retention can be configured with `redisprovider.WithLLMDebugRetention` and
`redisprovider.WithCheckpointTTL`.

In-tree skill-enabled agents and Registry Viewer use the Redis preset directly.
They call `NewDefaultBackends` with
`WithDefaultBackendRoles(ClientRoleSkills)`, so a skills-only process neither
creates nor advertises unrelated backend groups while client ownership remains
explicit.

#### Benefits of This Design

1. **True Modularity**: Orchestration can work with ANY implementation of `core.AIClient`:
   ```go
   // Use ai module's implementation
   aiClient := ai.NewClient(...)

   // OR use a custom implementation
   aiClient := mycompany.NewCustomAIClient(...)

   // OR use a mock for testing
   aiClient := &MockAIClient{}

   // Orchestration doesn't care - just uses the interface
   orchestrator := orchestration.NewAIOrchestrator(config, discovery, aiClient)
   ```

2. **No Circular Dependencies**: Modules only import core, never each other:
   ```
   orchestration → core ← ai
   telemetry    → core ← resilience
   ui           → core

   (No direct connections between optional modules)
   ```

3. **Testing Isolation**: Test orchestration without the ai module:
   ```go
   // orchestration/factory_test.go
   func TestOrchestrator(t *testing.T) {
       aiClient := NewMockAIClient()  // Mock implementation
       orchestrator := CreateSimpleOrchestrator(discovery, aiClient)
       // Test orchestration logic without real AI calls
   }
   ```

4. **Provider Flexibility**: Switch AI providers without touching orchestration code:
   ```go
   // Today: Using OpenAI
   aiClient := ai.NewClient(ai.WithProvider("openai"))

   // Tomorrow: Switch to Anthropic
   aiClient := ai.NewClient(ai.WithProvider("anthropic"))

   // Next week: Use your private LLM
   aiClient := mycompany.PrivateLLMClient()

   // Orchestration code remains unchanged!
   ```

   All framework-owned orchestration calls are dispatched through
   `core.GenerateAI` or `core.StreamAI` with a stable, non-secret `Purpose`.
   Request-aware clients therefore receive presence-aware intent and sanitized
   reports, while legacy clients continue to work when the request is
   losslessly representable. Orchestration still depends only on Core; it does
   not import provider packages.

#### The Dependency Flow

```
┌──────────────┐     ┌──────────────┐     ┌──────────────┐
│     core     │     │     core     │     │     core     │
│              │     │              │     │              │
│ Defines:     │     │ Defines:     │     │ Defines:     │
│ - AIClient   │     │ - Discovery  │     │ - Telemetry  │
│   interface  │     │   interface  │     │   interface  │
└──────▲───────┘     └──────▲───────┘     └──────▲───────┘
       │                    │                    │
       ├────────────────────┼────────────────────┤
       │                    │                    │
┌──────┴───────┐     ┌──────┴───────┐     ┌──────┴───────┐
│      ai      │     │orchestration │     │  telemetry   │
│              │     │              │     │              │
│ Implements:  │     │    Uses:     │     │ Implements:  │
│ - AIClient   │     │ - AIClient   │     │ - Telemetry  │
└──────────────┘     │ - Discovery  │     └──────────────┘
                     └──────────────┘

Note: orchestration NEVER imports ai or telemetry directly!
```

#### Comparison with Telemetry Pattern

This follows the exact same pattern as telemetry integration:

| Aspect | Telemetry Pattern | AI Pattern |
|--------|------------------|------------|
| **Interface** | `core.Telemetry` | `core.AIClient` |
| **Implementation** | `telemetry` module | `ai` module |
| **Usage** | Components have `Telemetry` field | Orchestrator has `AIClient` field |
| **Initialization** | App calls `telemetry.Initialize()` | App creates `ai.NewClient()` |
| **Injection** | Set via `SetTelemetry()` | Pass via constructor |

#### Summary

This design is a textbook example of the **Dependency Inversion Principle**:
- High-level modules (orchestration) depend on abstractions (`core.AIClient`)
- Not on concrete implementations (`ai` module)
- This maintains architectural purity and enables true modularity

## 10. How Everything Fits Together

### The Orchestra Metaphor - Complete Picture

The orchestration module offers **two modes** - the application chooses which to use:

```
                    ┌─────────────────────────────────────────────┐
                    │          🎭 User Request                     │
                    │     "Analyze Tesla and recommend action"     │
                    └──────────────────┬──────────────────────────┘
                                       │
                         ┌─────────────┴─────────────┐
                         │   Application chooses     │
                         │   which mode to use       │
                         └─────────────┬─────────────┘
                                       │
          ┌────────────────────────────┴────────────────────────────┐
          │                                                         │
          ▼                                                         ▼
┌──────────────────────┐                              ┌──────────────────────┐
│  🤖 AI Orchestrator  │                              │  📋 Workflow Engine  │
│  ProcessRequest()    │                              │  ExecuteWorkflow()   │
│                      │                              │                      │
│  "I'll figure out    │                              │  "I'll follow the    │
│   what to call"      │                              │   predefined recipe" │
└──────────┬───────────┘                              └──────────┬───────────┘
           │                                                     │
           ▼                                                     │
┌──────────────────────┐                                         │
│  🧠 LLM Planner      │                                         │
│                      │                                         │
│  Generates DAG-based │                                         │
│  execution plan      │                                         │
└──────────┬───────────┘                                         │
           │                                                     │
           └────────────────────┬────────────────────────────────┘
                                │
                      ┌─────────▼──────────┐
                      │   🎯 Executor      │ (The Stage Manager)
                      │                    │
                      │ Calls agents in    │
                      │ parallel when      │
                      │ possible           │
                      └─────────┬──────────┘
                                │
               ┌────────────────┼────────────────┐
               │                │                │
          ┌────▼───┐       ┌────▼───┐       ┌────▼───┐
          │  Tool  │       │  Tool  │       │ Agent  │ (The Musicians)
          │   A    │       │   B    │       │   C    │
          └────┬───┘       └────┬───┘       └────┬───┘
               │                │                │
               └────────────────┼────────────────┘
                                │
                      ┌─────────▼──────────┐
                      │  🎨 Synthesizer    │ (The Editor)
                      │                    │
                      │ Combines all       │
                      │ responses into     │
                      │ one answer         │
                      └─────────┬──────────┘
                                │
                      ┌─────────▼──────────┐
                      │   📜 Response      │
                      │                    │
                      │ "Tesla: BUY        │
                      │  Confidence: 85%   │
                      │  Reasons: ..."     │
                      └────────────────────┘
```

**Key difference:**
- **AI Orchestrator**: LLM dynamically generates the execution plan based on discovered capabilities
- **Workflow Engine**: Uses a predefined workflow definition (no LLM planning step)

### How Components Work Together

| Component | Role | Real-World Analogy |
|-----------|------|-------------------|
| **Discovery Service** | Finds where tools and agents live | Like DNS for your components |
| **Component Catalog** | Knows what each tool/agent can do | Like LinkedIn profiles for components |
| **Routing Cache** | Remembers recent decisions | Like muscle memory |
| **Executor** | Runs tools and agents efficiently | Like a project manager |
| **State Store** | Tracks workflow progress | Like a progress tracker |

## 11. Performance & Caching Explained

Keep protected answers out of shared caches. See the
[protected hook restrictions](../docs/orchestration/PIPELINE_HOOKS_GUIDE.md#protected-requests).

### Why Caching Matters - The Restaurant Analogy

Imagine a restaurant where:
- **Without cache**: Every order requires calling suppliers to check prices (slow!)
- **With cache**: The menu has today's prices ready (fast!)

### Two Smart Caching Strategies

#### 1. Time-Based Cache (SimpleCache)
**How it works**: Like milk with an expiration date
```go
// "Remember this for 5 minutes"
cache.Set("tesla-analysis", result, 5*time.Minute)

// Later...
if cached := cache.Get("tesla-analysis"); cached != nil {
    return cached  // Instant response!
}
```

#### 2. LRU Cache (Least Recently Used)
**How it works**: Like a small notebook - when full, erase the oldest unused notes
```go
// Cache holds 100 most recent items
lruCache := NewLRUCache(100)

// Automatically removes least-used items when full
lruCache.Set("apple-data", data)  // Might remove "old-company-data"
```

### AI-Output Cache Safety

The result-distillation, conversation-summary, and activity-digest caches also
include the stable, secret-free AI policy and route fingerprint when a
request-aware client supplies one. Changes to provider surface, resolved model,
rules, deterministic middleware, or semantic route therefore miss old entries.
If the fingerprint is unstable, these caches bypass reads and writes instead of
serving output whose generation semantics cannot be reproduced.

For a heterogeneous `ai.NewChain`, the chain is treated as one semantically
interchangeable logical service. A cache hit may return output previously
produced by a different chain entry than the one that would win now. Only put
providers in the same chain when their answers are acceptable substitutes.

### Configuring Cache for Your Needs

```go
config := orchestration.DefaultConfig()

// For frequently changing data (stock prices)
config.CacheEnabled = true
config.CacheTTL = 1 * time.Minute  // Short cache

// For stable data (company profiles)
config.CacheEnabled = true  
config.CacheTTL = 1 * time.Hour  // Long cache

// For real-time critical systems
config.CacheEnabled = false  // No cache, always fresh
```

## 12. Monitoring & Metrics - Know What's Happening

### Understanding Your System's Health

Think of metrics like your car's dashboard - they tell you if everything's running smoothly!

#### Key Metrics Explained

| Metric | What It Tells You | Why You Care |
|--------|------------------|--------------|
| **Total Requests** | How busy is your system? | Capacity planning |
| **Success Rate** | Are things working? | System health |
| **Average Latency** | How fast are responses? | User experience |
| **Component Failures** | Which tools/agents are struggling? | Troubleshooting |
| **Cache Hit Rate** | Is caching helping? | Performance tuning |

### Using Metrics in Practice

```go
// Get current metrics
metrics := orchestrator.GetMetrics()

// Check system health
successRate := float64(metrics.SuccessfulRequests) / float64(metrics.TotalRequests) * 100
if successRate < 95 {
    alert("Success rate below 95%!")
}

// Monitor performance
if metrics.AverageLatency > 5*time.Second {
    alert("System is slow!")
}

// Track specific workflows
fmt.Printf("Investment Analysis Workflow:\n")
fmt.Printf("  Executions: %d\n", metrics.WorkflowExecutions["investment-analysis"])
fmt.Printf("  Avg Duration: %v\n", metrics.WorkflowAvgDuration["investment-analysis"])
```

### Debugging with Metrics

```go
// When things go wrong, metrics help you find the problem:
if metrics.ComponentCallsFailed > 10 {
    // Check which tools/agents are failing
    for component, failures := range metrics.ComponentFailures {
        if failures > 5 {
            fmt.Printf("Component %s is having issues (%d failures)\n", component, failures)
        }
    }
}
```

## 13. Configuration

### Dependency-only continuation safety

For generated plans, orchestration derives `implicit_deps` from prior-phase
step IDs referenced in parameter templates. The planner may omit that field;
if it supplies a valid partial list, normalization fills the rest. Same-phase
or unreferenced declarations are rejected. After normalization, the list must
match exactly. Prior observations used
only to inform planning are not dependencies. Numeric bracket indices inside
framework step templates are normalized to the canonical dot form before the
full validation gauntlet. Surplus declarations and unsupported template syntax
still cause bounded correction. Model-only normalization does not apply to
caller/hook plans. Hook-modified plans still pass the shared validation gauntlet,
which now rejects same-phase or surplus `implicit_deps`; hook authors must supply
valid declarations. Approved HITL checkpoint restoration is a separate path.

Structural correction reuses the phase's selected capability prompt, with
bounded feedback about rejected output and prior errors. New phases and genuine
discovery misses can reselect capabilities. If validation rounds are exhausted,
the request remains failed; returned and stored execution records retain only
admitted steps with `termination_reason=plan_validation_exhausted` and
`execution_request_id` metadata. A tool invocation in the rejected plan never
appears as an executed step.

Validation rounds are an upper bound. A regenerated continuation that still
conflicts with previously executed step IDs returns an error immediately rather
than using every outer validation round. Fresh empty model plans without
explicit `terminal:true` or a nonempty clarification question are plan-decode
errors: ordinary initial/continuation generation uses the configured plan-parse
budget, initial unknown-agent replacements share the hallucination budget, and
validation regeneration spends validation rounds. They are not silently accepted
as no work. Direct plans and approved checkpoints
retain their existing contract.

If two consecutive phases do no work because every step is dependency-skipped
on the same failed ancestors, orchestration stops a non-terminal continuation
and synthesizes the accumulated evidence. Actual tool attempts, including
polling, reset this check. The execution records `ForcedTerminal` and result
metadata `termination_reason=repeated_failed_dependencies`; failed history
is never rewritten as success. Registry Viewer distinguishes skipped steps
from attempted failures. Planned inputs on skipped results are available in
`Metadata.planned_parameters`, not the dispatched `Parameters` field.

Dependency skips are not submitted to episodic-memory summarization or recording;
actual failed attempts still are. Skip evidence remains in execution records,
and existing memories are unchanged. Successful refinement-satisfied steps
retain their completed classification in Registry Viewer.

### Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `TRUVAG3_ORCHESTRATION_TIMEOUT` | `20m` | HTTP client timeout for tool/agent calls. Uses Go duration format. |
| `TRUVAG3_OAUTH_TOKEN` | (empty) | Default bearer token for agent and tool calls. `WithOAuthToken(ctx, token)` takes priority. [Protected calls](#credentials-for-long-running-calls) ignore both. |
| *(no env var)* | N/A | Custom header propagation via `config.PropagatedHeaders` (config-level) or `WithPropagatedHeaders(ctx, headers)` (per-request). Context headers override config headers on key conflict. Reserved headers (`Authorization`, `Content-Type`, `X-TruvaG3-*`) are protected. |
| `TRUVAG3_TIERED_RESOLUTION_ENABLED` | `true` | Enable tiered capability resolution for LLM token optimization. Automatically selects relevant tools before plan generation. |
| `TRUVAG3_TIERED_MIN_TOOLS` | `20` | Minimum tool count to trigger tiered resolution. Below this threshold, all tools are sent directly. |
| `TRUVAG3_LLM_DEBUG_ENABLED` | `false` | Enable LLM debug payload capture for production debugging |
| `TRUVAG3_LLM_DEBUG_TTL` | `72h` | Base TTL for successful debug records; longer lineage floors are preserved |
| `TRUVAG3_LLM_DEBUG_ERROR_TTL` | `72h` | Base TTL for error debug records; HITL or investigation retention may extend it |
| `TRUVAG3_EXECUTION_DEBUG_CONVERSATION_QUERY_LIMIT` | `1000` | Maximum records returned by `ListByConversationID` |
| `TRUVAG3_EXECUTION_DEBUG_INDEX_SCAN_LIMIT` | `5000` | Maximum conversation-index members inspected by one lookup, including stale entries |
| `TRUVAG3_EXECUTION_STORE_WRITE_TIMEOUT` | `5s` | Per-write timeout for ordered execution-debug persistence |
| `TRUVAG3_EXECUTION_CLEANUP_TIMEOUT` | `5s` | Joined, cancellation-independent request-resource cleanup bound. Invalid explicit values fail resolution in both config modes; error-returning factories reject before bootstrap, while legacy errorless constructors reject `Start`/execution. `WithExecutionCleanupTimeout(d)` overrides valid environment values. |
| `TRUVAG3_HITL_EXPIRY_CLAIM_LEASE` | `30s` | Lease for an atomic expired-checkpoint claim across replicas |
| `TRUVAG3_ITERATIVE_PLANNING_ENABLED` | `true` | Enable multi-phase iterative planning. When enabled, the LLM planner can generate partial plans that execute in phases. Uses a tiered approach: Phase 1 discovers, Phase 2+ acts on results with context-aware tool re-selection. |
| `TRUVAG3_ITERATIVE_MAX_PHASES` | `20` | Maximum planning phases per request. Most queries need at most 2. |
| `TRUVAG3_ITERATIVE_MAX_TOTAL_STEPS` | `200` | Maximum total steps across all phases. Prevents runaway plan generation. |
| `TRUVAG3_ITERATIVE_PHASE_TIMEOUT` | `25m` | Maximum duration for a single phase (plan generation + execution). Prevents a single continuation phase from hanging. |
| `TRUVAG3_ITERATIVE_MAX_VALIDATION_ROUNDS` | `4` | Maximum regenerations after the first validation failure. Malformed replacements consume a round; provider/boundary failures and persistent step-ID conflicts can stop earlier. |
| `TRUVAG3_ITERATIVE_REGENERATION_FEEDBACK_MAX_BYTES` | `16384` | Maximum encoded correction context added to one phase's selected prompt. Effective value must be > 0 when validated. Earlier rejected output is summarized or omitted with a marker if needed. |
| `TRUVAG3_STEP_RETRY_INITIAL_DELAY` | `500ms` | Initial backoff delay for step retries. Go duration format. Exponential backoff doubles this per attempt. |
| `TRUVAG3_STEP_RETRY_MAX_DELAY` | `10s` | Maximum backoff delay for step retries. Delay is capped at this value regardless of attempt count. |
| `TRUVAG3_FAILURE_PATTERN_MIN_FAILURES` | `2` | Minimum distinct failed upstream steps required before the remediation continuation prompt embeds a shared-error pattern summary. Raise to make the analyzer more conservative. |
| `TRUVAG3_FAILURE_PATTERN_SIGNATURE_LEN` | `120` | Max chars of each step's error used to bucket failures into a shared signature. |
| `TRUVAG3_FAILURE_PATTERN_DISPLAY_LEN` | `80` | Max chars of the shared error rendered into the remediation prompt (trailing `…` appended on truncation). |
| `TRUVAG3_SHARED_MEMORY_SUMMARIZER_MODEL` | `""` | Model for event summarization and activity compaction LLM calls. Supports aliases (`fast`, `smart`). |
| `TRUVAG3_SHARED_MEMORY_ENRICHMENT_SUMMARY_MAX_TOKENS` | `500` | Requested digest length. Built-in full/incremental compaction supplies 5× this target as `AIOptions.MaxTokens` (2500 by default), before provider reasoning scaling. A selected built-in compactor rejects targets above `math.MaxInt / 5` at hook construction and before direct non-empty calls. Custom compactors keep their own generation rules; the final enrichment view has a separate byte budget. |
| `TRUVAG3_SHARED_MEMORY_COMPACTION_RAW_LIMIT` | `200` | Max events fetched before compaction. |
| `TRUVAG3_SHARED_MEMORY_DIGEST_CACHE_TTL` | `5m` | Cached digest expiry. Next request after TTL does full recompaction. |
| `TRUVAG3_SHARED_MEMORY_DIGEST_INCREMENTAL_THRESHOLD` | `20` | New events above this trigger full recompaction instead of incremental update. |
| `TRUVAG3_ACTIVITY_SIGNAL_TTL` | `5m` | Activity coordination signal expiry. |
| `TRUVAG3_ACTIVITY_SIGNAL_MAX_IN_PROMPT` | `10` | Max activity signals in `<agent_coordination>` prompt section. |

```bash
# Example: Allow 5 minutes for AI-heavy workflows
export TRUVAG3_ORCHESTRATION_TIMEOUT=5m

# Example: Enable LLM debug capture
export TRUVAG3_LLM_DEBUG_ENABLED=true

# Example: Configure iterative planning
export TRUVAG3_ITERATIVE_PLANNING_ENABLED=true
export TRUVAG3_ITERATIVE_MAX_PHASES=3

# Example: Tune step retry backoff (exponential, context-aware)
export TRUVAG3_STEP_RETRY_INITIAL_DELAY=500ms
export TRUVAG3_STEP_RETRY_MAX_DELAY=10s

# Example: Configure shared memory compaction
export TRUVAG3_SHARED_MEMORY_SUMMARIZER_MODEL=fast
export TRUVAG3_SHARED_MEMORY_DIGEST_CACHE_TTL=10m
```

### Programmatic Configuration

Prefer starting from deterministic defaults and changing only owned values.
Pass the result to `CreateResolvedOrchestrator`, or use
`ResolveOrchestratorConfig` when environment layering is intentional. Field
assignments preserve required defaults, including validation-round and
regeneration-feedback limits.

```go
config := orchestration.NewDefaultOrchestratorConfig()
// Stable, low-cardinality prefix; generated IDs use <prefix>-<unix-nanoseconds>.
config.RequestIDPrefix = "travel"
config.RoutingMode = orchestration.ModeAutonomous
config.SynthesisStrategy = orchestration.StrategyLLM
config.CapabilityProviderType = "default" // Or "service"
config.EnableFallback = true
config.EnableTieredResolution = true
config.TieredResolution.MinToolsForTiering = 20
config.PromptConfig.SystemInstructions = `You are a helpful assistant.
Prioritize accuracy and provide practical recommendations.`

config.IterativePlanning.Enabled = true
config.IterativePlanning.MaxPhases = 5
config.IterativePlanning.MaxTotalSteps = 200
config.IterativePlanning.PhaseTimeout = 180 * time.Second
// Retain the default MaxValidationRounds and RegenerationFeedbackMaxBytes.
config.ExecutionOptions.MaxConcurrency = 5
config.ExecutionOptions.StepTimeout = 120 * time.Second // Delegation allowance
config.ExecutionOptions.TotalTimeout = 5 * time.Minute // Base HTTP timeout; may enlarge
config.ExecutionOptions.RetryAttempts = 2 // Total attempts, when retry policy permits
config.OAuthToken = os.Getenv("TRUVAG3_OAUTH_TOKEN")
config.PropagatedHeaders = map[string]string{"X-Tenant-ID": "tenant-42"}
config.HistorySize = 100
config.CacheEnabled = true
config.CacheTTL = 5 * time.Minute
```

`ExecutionOptions.RetryDelay`, `CircuitBreaker`, `FailureThreshold` and
`RecoveryTimeout` remain legacy fields; `SmartExecutor` does not consume them.
Configure retry timing with `WithStepRetryBackoff` (or `SetStepRetryBackoff` on a
direct executor): defaults are 500ms initial delay, 10s maximum, multiplier 2 and
jitter. A capability-service circuit breaker is a separate discovery concern.
For the interaction between HTTP, delegation and phase budgets, see
[Execution Limits](../docs/reference/LIMITS_CHEATSHEET.md#execution-limits).

## 14. Usage Patterns

The orchestration module supports various usage patterns as demonstrated in the documentation above. Refer to the code examples in this README for implementation guidance.

Continuation prompts use readable bounded answers/questions for registered,
validated framework delegation envelopes, with generic output paths and factual
child outcomes. Custom receipts keep ordinary digests. The existing floor and
soft aggregate budgets still apply; encoded delegated framing/detail count before
retention. Raw responses and template binding values remain unchanged.

Tiered selection corrects invalid exact capability IDs within its existing
attempt allowance and frozen catalog. A fully valid replacement replaces the
set; a failed correction retains the last usable subset while the caller remains
active. This may add calls for mixed valid/invalid answers. The existing
`TRUVAG3_ITERATIVE_REGENERATION_FEEDBACK_MAX_BYTES` also bounds its added section.
Direct provider users configure the same limit before use through
`SetRegenerationFeedbackMaxBytes` (zero restores the default; negative values
fail). Pass the value from `ResolveOrchestratorConfig` to preserve environment
policy and code precedence; the setter does not read environment variables.
See the [API reference](../docs/reference/API_REFERENCE.md#tieredcapabilityconfig).
The internal selector returns cancellation; public `GetCapabilities` retains
its existing full-catalog/nil-error fallback, with the caller context still
cancelled.

When execution is cancelled at an existing joined boundary, error-returning
managed APIs can return the observed partial `ExecutionResult` alongside the
context error. Its aggregate is unsuccessful even if individual steps succeeded.
The phase handoff preserves restored results once; no synthesis or after-execution
hook runs merely because partial evidence is available. Available cause metadata
is recorded without changing lifecycle ownership or direct-plan error retention.

## 15. Requirements

- **A `core.Discovery` implementation** - Redis is the included default, not a runtime requirement
- **Backend implementations for enabled orchestration features** - The included Redis preset is optional and selected by application composition
- **OpenAI API Key** - For AI orchestration (or compatible LLM)
- **Running Components** - Tools and agents registered with discovery

## 16. Scaling to Hundreds of Agents - Capability Provider Architecture

### The Problem: Token Overflow at Scale

When you have hundreds or thousands of agents and tools, sending ALL their capabilities to the LLM causes:
- **Token limit overflow** (even with 1M+ token models)  
- **Increased costs** (more tokens = more money)
- **Slower responses** (processing huge contexts)

### The Solution: Smart Capability Discovery

The orchestration module provides three strategies:

#### 1. Default Provider (Small Scale: < 20 tools)
```go
// Sends ALL capabilities to LLM (original behavior)
config := orchestration.DefaultConfig()
config.CapabilityProviderType = "default"
config.EnableTieredResolution = false  // Disable tiering for small deployments

// Simple, no external dependencies, perfect for getting started
```

#### 2. Tiered Resolution (Medium Scale: 20-100 tools) - **Default**

A 2-phase approach that reduces LLM token usage by 50-75% without external services.

**How it works:**
1. **Phase 1 (Tier 1)**: Send lightweight tool summaries to LLM for tool selection
2. **Phase 2 (Tier 2)**: Fetch full schemas only for selected tools
3. **Phase 3 (Tier 3)**: Generate execution plan with focused context

```go
// Enabled by default for optimal token usage
config := orchestration.DefaultConfig()
// EnableTieredResolution: true (default)
// TieredResolution.MinToolsForTiering: 20 (default)
// TieredResolution.SelectionMaxTokens: 20000 (default)

// Or configure explicitly
config.EnableTieredResolution = true
config.TieredResolution = orchestration.TieredCapabilityConfig{
    MinToolsForTiering: 25,  // Custom threshold (default: 20)
}
```

**Environment configuration:**
```bash
export TRUVAG3_TIERED_RESOLUTION_ENABLED=true
export TRUVAG3_TIERED_MIN_TOOLS=20
export TRUVAG3_TIERED_SELECTION_MAX_TOKENS=20000
```

The selection output allowance is per call, including continuation selection.
It leaves room for reasoning models and is a ceiling rather than a target
response length. Set a lower or higher positive value through the environment,
`TieredCapabilityConfig.SelectionMaxTokens`, or
`WithTieredSelectionMaxTokens(n)`; explicit code settings take precedence over
the environment. Provider reasoning headroom and model output ceilings still
apply. Skill-selection and retry budgets are separate and unchanged.

**Token savings (example: 50 tools, user needs 3):**
| Approach | Total Tokens | Savings |
|----------|--------------|---------|
| All tools | ~13,000 | - |
| Tiered | ~6,500 | **50%** |

**Context-aware Phase 2+ re-selection:** During [multi-phase iterative planning](#environment-variables), the tiered provider automatically detects phase context and builds a continuation selection prompt that includes prior tools used, the planner's continuation note, and a compact result summary. This enables differentiated tool discovery across phases — e.g., Phase 1 selects search/discovery tools while Phase 2 selects weather/currency tools based on Phase 1 results.

#### 3. Service Provider (Large Scale: 100s-1000s of agents)

**Kubernetes (Recommended):** Use environment variable for the endpoint:
```bash
export TRUVAG3_CAPABILITY_SERVICE_URL="http://capability-service:8080"
```

```go
// Uses external RAG service for semantic search
// Endpoint is read from TRUVAG3_CAPABILITY_SERVICE_URL environment variable
config := orchestration.DefaultConfig()
config.CapabilityProviderType = "service"
config.CapabilityService = orchestration.ServiceCapabilityConfig{
    // Endpoint: automatically loaded from TRUVAG3_CAPABILITY_SERVICE_URL
    TopK:      20,       // Return top 20 most relevant agents
    Threshold: 0.7,      // Minimum relevance score
    Timeout:   10 * time.Second,
}
config.EnableFallback = true  // Fall back to default if service fails

deps := orchestration.OrchestratorDependencies{
    Discovery: discovery,
    AIClient:  aiClient,
}

orchestrator, _ := orchestration.CreateOrchestrator(config, deps)
```

> **Note:** If `TRUVAG3_CAPABILITY_SERVICE_URL` is not set and `CapabilityService.Endpoint` is empty, `CreateOrchestrator` returns an error. See [factory.go:79](factory.go#L79).

### How Service Provider Works

```
User Request: "Analyze customer sentiment"
         ↓
1. Query RAG Service with semantic search
         ↓
2. Service returns ONLY relevant agents:
   - sentiment-analyzer (score: 0.95)
   - text-processor (score: 0.88)
   - emotion-detector (score: 0.85)
         ↓
3. Send only these 3 to LLM (not all 1000!)
         ↓
4. LLM makes decision with focused context
```

### Production Configuration with Resilience

```go
// For production: Add circuit breaker and monitoring
import "github.com/truvaagents/truva-g3/resilience"

// Create circuit breaker for the external service
cb, _ := resilience.NewCircuitBreaker(&resilience.CircuitBreakerConfig{
    Name:           "capability-service",
    ErrorThreshold: 0.5,
    VolumeThreshold: 10,
    SleepWindow:    30 * time.Second,
})

// Create logger for observability
logger := myapp.NewLogger()

// Configure with full resilience
config := orchestration.DefaultConfig()
config.CapabilityProviderType = "service"
config.CapabilityService = orchestration.ServiceCapabilityConfig{
    Endpoint:  "http://capability-service:8080",
    TopK:      50,  // More results for production
    Threshold: 0.8, // Higher quality threshold
}
config.EnableFallback = true  // Graceful degradation

deps := orchestration.OrchestratorDependencies{
    Discovery:      discovery,
    AIClient:       aiClient,
    CircuitBreaker: cb,      // Optional: Sophisticated resilience
    Logger:         logger,  // Optional: Structured logging
}

orchestrator, _ := orchestration.CreateOrchestrator(config, deps)
```

### Environment-Based Configuration

```bash
# Configure via environment variables
export TRUVAG3_CAPABILITY_SERVICE_URL="http://capability-service:8080"
export TRUVAG3_CAPABILITY_TOP_K="30"
export TRUVAG3_CAPABILITY_THRESHOLD="0.75"

# The orchestrator auto-configures when these are set
```

### Three Layers of Resilience

The service provider includes built-in resilience:

1. **Circuit Breaker** (if injected) - Prevents cascading failures
2. **Retry Logic** (built-in) - Capability-service fetches allow 3 retries after the initial call, with waits of 2s, 4s and 6s. This is separate from the executor's step-attempt budget.
3. **Fallback Provider** (configurable) - Falls back to default provider

### When to Use Each Provider

| Scenario | Provider | Why |
|----------|----------|-----|
| **Development/Testing** | Default (tiered disabled) | Simple, fast iteration |
| **< 20 tools** | Default (tiered disabled) | Overhead not worth it |
| **20-100 tools** | Tiered (default) | 50-75% token savings, no external dependencies |
| **100s-1000s agents** | Service | Semantic search scales better |
| **Production critical** | Service + Circuit Breaker | Maximum resilience |

## 17. Performance Considerations

1. **Workflow Execution** - DAG-based execution with automatic parallelization
2. **Caching** - Use routing cache to reduce redundant LLM calls
3. **Discovery** - Component catalog refreshes every 10 seconds by default
4. **Concurrency** - Default 25 parallel tool/agent calls, configurable via `MaxConcurrency`
5. **Timeouts** - Configure appropriate timeouts for your use case
6. **Capability Provider** - Use service provider for 100s+ agents to avoid token overflow

## 18. Streaming Support

The orchestration module supports real-time streaming of AI responses, enabling SSE/WebSocket chat interfaces and lower time-to-first-token UX.

### ProcessRequestStreaming

Stream orchestration results token-by-token as the AI generates them:

```go
func (o *AIOrchestrator) ProcessRequestStreaming(
    ctx context.Context,
    query string,
    metadata map[string]interface{},
    callback core.StreamCallback,
) (*StreamingOrchestratorResponse, error)
```

The shared request lifecycle uses a legacy `core.StreamingAIClient`'s
`SupportsStreaming()` result to choose native delivery. A request-aware-only
`core.StreamingAIRequestClient` is also eligible without that legacy method.
Otherwise it uses simulated delivery, emits `streaming_fallback`, and chunks
on UTF-8 rune boundaries rather than splitting multibyte characters.

### Basic Streaming Example

```go
// Stream orchestration results
result, err := orchestrator.ProcessRequestStreaming(ctx,
    "Analyze Tesla stock and recommend action",
    nil, // Auto-discover tools
    func(chunk core.StreamChunk) error {
        if chunk.Content != "" {
            fmt.Print(chunk.Content) // Print each token as it arrives
        }
        return nil
    },
)

if err != nil {
    log.Printf("Streaming failed: %s", core.RedactSensitiveText(err.Error()))
    return
}

fmt.Printf("\n\nCompleted in %v\n", result.ExecutionTime)
```

### Streaming with SSE (Chat Agent)

```go
func (h *ChatHandler) HandleStream(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context()
    flusher := w.(http.Flusher)

    // Set SSE headers
    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")

    var req ChatRequest
    json.NewDecoder(r.Body).Decode(&req)

    // Stream with per-step callbacks for real-time progress
    ctx = orchestration.WithStepCallback(ctx,
        func(stepIndex, totalSteps int, step orchestration.RoutingStep, stepResult orchestration.StepResult) {
            // Send SSE event for each tool completion
            data, _ := json.Marshal(map[string]interface{}{
                "event":      "step",
                "step_id":    stepIndex,
                "tool":       step.AgentName,
                "success":    stepResult.Success,
                "duration_ms": stepResult.Duration.Milliseconds(),
            })
            fmt.Fprintf(w, "event: step\ndata: %s\n\n", data)
            flusher.Flush()
        },
    )

    // Stream the AI response
    result, err := h.orchestrator.ProcessRequestStreaming(ctx, req.Message, nil,
        func(chunk core.StreamChunk) error {
            if chunk.Content != "" {
                data, _ := json.Marshal(map[string]string{"text": chunk.Content})
                fmt.Fprintf(w, "event: chunk\ndata: %s\n\n", data)
                flusher.Flush()
            }
            return nil
        },
    )

    if err != nil {
        fmt.Fprint(w, "event: error\ndata: request processing failed\n\n")
        return
    }

    // Send completion event
    fmt.Fprintf(w, "event: done\ndata: {\"request_id\": \"%s\"}\n\n", result.RequestID)
}
```

> **Note:** This is a simplified example. For a production implementation with conversation history, session management, and proper error handling, see the [Chat Agent Implementation Guide](../docs/memory-and-chat/CHAT_AGENT_GUIDE.md). For the dedicated Tier 1 / Tier 2 / Layer 3 conversation-history reference, see the [Conversation History Guide](../docs/memory-and-chat/CONVERSATION_HISTORY_GUIDE.md).

### StreamingOrchestratorResponse

The response includes both standard orchestration fields and streaming-specific metadata:

Native partial-stream delivery preserves received text and available usage but
does not retry or count as success. `PartialContent=true` and
`StreamCompleted=false` accompany the original error in `Errors`. Its delivery
`FinishReason` distinguishes `cancelled`, `deadline_exceeded` and `interrupted`
using the returned error chain. Provider finish evidence remains unchanged in
the failed synthesis debug record.

```go
type StreamingOrchestratorResponse struct {
    OrchestratorResponse              // Embedded base response (see below)

    // Streaming-specific fields
    ChunksDelivered int               // Number of chunks delivered
    StreamCompleted bool              // Whether streaming completed successfully
    PartialContent  bool              // True if response is partial due to error
    StepResults     []StepResult      // Detailed results from each execution step
    FinishReason    string            // Why streaming stopped
}

type OrchestratorResponse struct {
    RequestID       string                    // Unique request identifier
    OriginalRequest string                    // The original user query
    Response        string                    // Complete accumulated response
    RoutingMode     RouterMode                // Routing mode used
    ExecutionTime   time.Duration             // Total execution time
    AgentsInvolved  []string                  // Tools/agents used
    Metadata        map[string]interface{}    // Additional metadata
    Errors          []string                  // Any errors encountered
    Confidence      float64                   // Orchestration confidence
    Steps           []StepResult              // Individual step results

    // Aggregated token usage across all LLM calls in this request
    Usage           *core.TokenUsage          // Total prompt + completion tokens
    UsageByPhase    map[string]core.TokenUsage // Breakdown by orchestration phase

    // Set when the planner determines it needs information from its caller to
    // continue (e.g., "What are your travel dates?"). The natural-language
    // question is also woven into Response by the synthesizer; this structured
    // field is provided for sophisticated UI consumers (quick-reply chips,
    // form prompts, etc.). Nil for normal completions.
    Clarification   *ClarificationRequest     // Structured clarification request
}
```

The `UsageByPhase` map keys correspond to orchestration phases: `planning`, `correction`, `synthesis`, `micro_resolution`, `schema_mapping`, `distillation`, `semantic_retry`, `error_analysis`, `tiered_selection`.

#### Clarification Requests

When the planner determines that progress depends on information its caller must
provide — for example, *"What are your travel dates?"* in a multi-step trip
planner — the orchestrator supplies a structured question and asks synthesis to
include it in the natural-language answer. The caller can be a person, another
agent, or an unattended application:

1. **`Response`** — the synthesizer weaves the question into the natural-language reply, so simple chat agents can forward it as-is without any code changes.
2. **`Clarification`** — a structured field for UI consumers that want to render quick-reply chips, form fields, or other affordances:

```go
type ClarificationRequest struct {
    Question        string   // Natural-language question to surface
    MissingFields   []string // Optional structured field names (e.g., ["travel_dates", "destination_cities"])
    PartialProgress string   // Optional one-line description of work already gathered
}
```

When `Clarification` is set, the orchestrator has ended the current turn because
additional caller input is needed. A later answer re-enters through
`ProcessRequest` as a fresh invocation. Clarification creates no HITL checkpoint,
waiting worker or special resume protocol; the caller owns conversation and task
state. Earlier failed steps retain their recorded outcomes.

The clarification plan short-circuits before HITL approval and execution of that
plan's steps; earlier phases remain recorded. Clarification is an outcome,
not an error by itself. It does not reset failed steps to successful: the
combined `ExecutionResult.Success` remains false if a prior step failed.

For a delegated agent, its parent is the caller. The parent can use information
already supplied, retrieve more evidence, ask its own caller, or finish with a
limitation. Another planning phase depends on the existing terminal, iterative
and budget rules. A child's question is not automatically copied to the root
response; terminal parents can retain it only as child evidence and prose.

Synthesis receives the three clarification fields as one JSON object inside
`<clarification_needed>`, encoded with Go's standard `encoding/json` HTML-safe
escaping. For example, a literal `<` inside a question is represented as
`\u003c`, rather than an HTML entity or a second nested JSON string. One JSON
decode restores the original field values. Both buffered and native-streaming
synthesis use this representation, with skills enabled or disabled. Typed
results, stored records and raw model responses retain their original values;
debug capture stores the actual encoded model prompt.

#### Following a delegated question

Suppose a parent delegates a report request and the child needs the reporting
period. The same child-owned question appears under different names at each
framework boundary:

| Boundary | Field | Meaning |
| --- | --- | --- |
| Child model plan | `needs_user_input` | The planner's request for caller input |
| Child execution result | `clarification_needed` | The recorded outcome of the child's phase loop |
| Child framework response | `clarification` | The structured question returned to the caller |
| Parent continuation prompt | Bounded preview of child `clarification` | Evidence for the parent's next planning decision, when continuation is available |

The structured portion of a child response can contain:

```json
{
  "clarification": {
    "question": "Which reporting period should I use?",
    "missing_fields": ["reporting_period"],
    "partial_progress": "The report source has been identified."
  }
}
```

If the original request already supplied the period, the parent can delegate a
fresh request containing it. If the answer can be retrieved, the parent can plan
the relevant tool call. When only its caller can decide, the parent can emit its
own `needs_user_input`. An unattended caller instead applies its configured
task/notification policy; the framework supplies no default notification channel
or automatic waiting worker. These are planner/application decisions, not
executor retries or automatic escalation.

The readable parent view applies to successful dispatches whose registered
orchestrator capability returned a valid framework response envelope. Custom
receipts retain the ordinary result view. Previews and child outcome lists are
bounded and can omit text. The derived view does not replace the executor-held
response used for template binding; raw dispatch evidence is a separate record.
Missing root `clarification` does not establish
that no child requested input. See
[continuation view limits](../docs/reference/LIMITS_CHEATSHEET.md#continuation-prompt-limits).

Text-only consumers can forward `response.Response`. Consumers needing a
structured outcome also pass through `clarification` in their JSON/SSE envelope
and optional history metadata. A successful framework turn does not establish
that an HTTP client received the final frame. Adapters must observe their own
write/flush failures; this delivery error does not rewrite an already completed
framework execution.

The DevOps Chat example passes this object through buffered responses, the SSE
`done` event and assistant history; this is an adapter implementation, not a
guarantee that every example/custom SSE envelope already forwards it. Its
existing unsuccessful-execution guard still applies, so a mixed failure plus
clarification is not automatically delivered as a successful response. For
adapter responsibilities, see the
[Agent Development Guide](../docs/building/AGENT_DEVELOPMENT_GUIDE.md).

### Step Callbacks for Real-Time Progress

Use `WithStepCallback` to receive notifications as each tool completes:

```go
ctx = orchestration.WithStepCallback(ctx,
    func(stepIndex, totalSteps int, step orchestration.RoutingStep, result orchestration.StepResult) {
        log.Printf("Step %d/%d: %s completed in %v",
            stepIndex+1, totalSteps,
            step.AgentName, result.Duration)
    },
)
```

### When to Use Streaming

| Scenario | Regular `ProcessRequest` | Streaming `ProcessRequestStreaming` |
|----------|-------------------------|-------------------------------------|
| API backend | ✅ Simpler | ❌ Overkill |
| Chat UI | ⚠️ Poor UX | ✅ Real-time feedback |
| Long-running queries | ⚠️ User waits | ✅ Immediate feedback |
| Progress indicators | ❌ No visibility | ✅ Per-step updates |

**For a complete production example** with SSE streaming, session management, and conversation history, see the [Chat Agent Implementation Guide](../docs/memory-and-chat/CHAT_AGENT_GUIDE.md). For conversation-history-specific guidance and advanced overrides, see the [Conversation History Guide](../docs/memory-and-chat/CONVERSATION_HISTORY_GUIDE.md).

## 19. Potential Enhancements

These features are not yet implemented but could be added:
- Visual workflow designer UI
- Distributed workflow execution across nodes
- WebSocket transport for bidirectional streaming
- Workflow versioning and migration tools
- Custom capability provider implementations (e.g., GraphQL-based)

## 20. API Reference

### Core Types
- `Orchestrator` - Main orchestration interface
- `WorkflowEngine` - Workflow execution engine
- `OrchestratorConfig` - Configuration structure
- `OrchestratorDependencies` - Dependency injection container
- `CapabilityProvider` - Interface for capability discovery
- `ServiceCapabilityConfig` - Configuration for service-based provider
- `WorkflowDefinition` - YAML workflow structure
- `ExecutionResult` - Execution results
- `ResumeState` - Versioned skill snapshot for application-managed recovery; plan, completed results and ownership remain application-managed
- `StreamingOrchestratorResponse` - Streaming response with accumulated content and metadata
- `StepCompleteCallback` - Callback type accepted by `WithStepCallback` for [per-step progress](#step-callbacks-for-real-time-progress) and [recording outcomes](../docs/orchestration/AGENT_SKILLS_GUIDE.md#step-3-record-completed-work)
- `LLMDebugStore` - Interface for LLM debug payload storage
- `LLMDebugRetentionPreserver` - Optional late/cross-process retention-floor capability
- `LLMInteraction` - Single LLM call record with `SourceComponent`, `CallDescription` and optional per-call `TraceID` attribution; legacy missing traces remain unknown
- `LLMDebugRecordSummary` - Lightweight summary with `SourceComponents` for agent name listing
- `LLMCallRecorderAdapter` - Bridges `LLMDebugStore` to `telemetry.LLMCallRecorder`
- `ExecutionStore` - Required request-oriented execution persistence contract
- `StoredExecution` - DAG evidence, including provider-neutral pipeline-hook invocation outcomes and the optional terminal application response
- `PipelineHookExecution` - Ordered request-local hook phase, invocation outcome, recorded pipeline decisions, timing, sequence, plan phase, and failure evidence
- `FinalResponseSourceAfterSynthesisHooks` / `FinalResponseSourceBeforePlanningShortCircuit` - Source labels for terminal application responses
- `ErrExecutionRecordNotFound` - Typed absence for optional execution evidence
- `ConversationExecutionLister` - Optional capability for bounded chronological conversation lookup
- `IndexTTLManager` - Optional `StorageProvider` capability for extending conversation-index TTL
- `KeyTTLManager` - Atomic minimum-retention extension and TTL-preserving value rewrites
- `ExecutionStorageProvider` - Required composite provider contract: `StorageProvider` + `KeyTTLManager`
- `ExecutionStoreConfig` - Includes conversation query and stale-index scan limits
- `OrchestrationBackends` - Provider-neutral bundle of optional storage and coordination capabilities
- `BackendRequirements` / `BackendFeature` - Effective capability requirements and validation inputs
- `ConfigResolution` / `ConfigResolutionResult` - Explicit defaults/environment/code resolution contract

### Key Functions
- `CaptureResumeState(ctx)` - Copy skill state from an initialized pipeline-hook context
- `WithResumeState(ctx, state)` - Restore skill state on a fresh host context without granting approval or ownership; compose with `WithPlanOverride` and `WithCompletedSteps` after validating the execution record. See [ordinary recovery](../docs/orchestration/AGENT_SKILLS_GUIDE.md#application-managed-recovery-without-a-human-approval).
- `CreateOrchestrator(config, deps)` - Create orchestrator with dependencies
- `CreateResolvedOrchestrator(config, deps)` - Canonical environment-free, error-returning constructor
- `CreateOrchestratorFromEnvironment(deps, opts...)` - Strict environment resolution followed by canonical construction
- `ResolveOrchestratorConfig(input)` - Resolve explicit layers and bounded fallback diagnostics
- `CreateSimpleOrchestrator(discovery, aiClient)` - Quick start orchestrator
- `CreateOrchestratorWithOptions(deps, opts...)` - Create with option functions
- `NewAIOrchestrator(config, discovery, aiClient)` - Low-level orchestrator creation
- `NewWorkflowEngine(discovery, stateStore, logger)` - Create workflow engine
- `ProcessRequest(ctx, request, metadata)` - Process natural language request
- `ProcessRequestStreaming(ctx, query, metadata, callback)` - Stream orchestration response with real-time tokens
- `ExecutePlan(ctx, plan)` - Execute pre-defined routing plan (raw results, no synthesis)
- `ExecutePlanWithSynthesis(ctx, plan, originalRequest)` - Workflow-mode plan execution and synthesis with DAG storage; it does not run pipeline hooks or store a governed final response
- `WithStepCallback(ctx, callback)` - Add per-request step completion callback
- `ExecuteWorkflow(ctx, workflow, inputs)` - Execute defined workflow
- `ParseWorkflowYAML(data)` - Parse workflow from YAML
- `NewLLMCallRecorderAdapter(store)` - Bridge `LLMDebugStore` to `telemetry.LLMCallRecorder`
- `ExecutionConversationID(execution)` - Read canonical conversation metadata
- `ExecutionSummaryConversationID(summary)` - Read canonical conversation metadata from a summary
- `NewOrchestrationBackends(options...)` - Compose provider-neutral backend capabilities directly
- `RequirementsForFeatures(config, features...)` - Derive and validate feature capability requirements

Prefer the error-returning constructors and check their errors before serving.
`DefaultConfigWithDiagnostics()` preserves fatal resolution errors in `Err`,
with `Config == nil`; check `Err` before using its fields. The legacy
`DefaultConfig()` retains fatal errors on a non-executable config rather than
replacing valid settings with defaults. `NewAIOrchestrator` cannot return an
error through its signature, so invalid configuration produces an inert instance
whose `Start` and execution methods reject it. See the
[configuration contract](../docs/reference/API_REFERENCE.md#canonical-orchestrator-construction).

### Conversation-aware execution stores

Conversation identity is canonical metadata, not a new field on
`StoredExecution`:

```go
if lister, ok := store.(orchestration.ConversationExecutionLister); ok {
    turns, err := lister.ListByConversationID(ctx, conversationID, 50)
    // turns are chronological and bounded by ExecutionStoreConfig
}
```

Do conversation-listing capability discovery with a type assertion. The NoOp
store does not claim conversation lookup support.

Provider-backed execution stores require `ExecutionStorageProvider`, which
composes the base `StorageProvider` operations with `KeyTTLManager`'s atomic
minimum-retention operations. This makes lineage promotion and
rewrite-with-retention preservation compile-time requirements. Providers may
additionally implement `IndexTTLManager` to extend conversation-index
retention. Without it, bounded lazy cleanup removes stale membership as
records expire. Execution record metadata is the source of truth and the
hashed conversation index is only an accelerator.

`MetadataConversationID` should be supplied whenever a conversation exists,
including the first turn when `MetadataConversationTurns` is empty. It is
separate from application `session_id`; an application may intentionally map
the same opaque UUID to both concepts.

`ExecutionStore.ExtendTTL` extends the requested execution and every available
record in its existing request/root retention chain with cycle protection;
immediate `parent_request_id` links do not add retention edges. A missing requested execution returns
`ErrExecutionRecordNotFound`. If only a later ancestor has expired, the method
returns success after extending the available chain and does not recreate the
missing record. Non-positive direct Redis TTL options are normalized to the
framework defaults after all options are applied.

### Delegated execution lineage

Managed request entry points capture the immediate caller from core's separate
incoming-call context and create their own execution identity. Stored execution
records and summaries expose optional `parent_request_id` / `parent_step_id`;
`original_request_id` keeps the request-family root. A step ID is local to its
parent request, and one step can have several child executions. Parent links
remain useful when the parent fails before retaining a child response. Legacy
records without these fields have unknown immediate parentage.

Standard core HTTP servers install incoming-call capture automatically. Custom
hosts compose `core.IncomingCallMiddleware(logger)`, and explicit in-process
delegation uses `core.WithIncomingCall`, checking its error. The harness clears
inherited current step/phase/plan identity before hooks/model calls and preserves
each child's LLM-debug ownership. Exact baggage rejection removes stale values;
typed managed identity still supplies existing request/root dispatch headers.
Root/header conflicts omit optional parentage with a bounded diagnostic.

HITL checkpoints and public checkpoint responses expose the same optional pair,
separately from checkpoint/resume lineage. Supported `BuildResumeContext` uses
checkpoint-owned root/parent facts, including parent absence, ahead of approval
transport metadata. Upgrade participating checkpoint writers together: an older
writer can discard additive fields on rewrite. Direct `ExecutePlan` and
`ExecutePlanWithSynthesis` retain their separate API behavior and do not capture
managed parentage from an unrelated inherited context.

This adds no model calls or per-family aggregate statistics. Existing root TTL
promotion can apply when a previously missing root is resolved; immediate
parent fields introduce no ancestor retention. `CreatedAt` is snapshot-write
time. `GetByTraceID` returns one last-mapped execution, while Jaeger retains the
distributed span graph. Consumers enumerate relationships using stored parent
facts and bounded record/index reads rather than the scalar trace lookup.

### Terminal response evidence

The normal buffered and native-streaming `ProcessRequest` paths persist the
response produced after `AfterSynthesis` hooks in
`StoredExecution.FinalResponse`. The corresponding
`FinalResponseSource` is `FinalResponseSourceAfterSynthesisHooks`. This is the
application-level outcome evidence; the synthesis interaction in the LLM debug
store remains the model's pre-hook draft.

An accepted `BeforePlanning` short-circuit is also a successful terminal
application outcome. It is stored as a zero-step successful result with source
`FinalResponseSourceBeforePlanningShortCircuit`, so execution lists and hook
diagnostics remain accurate even though planning never ran.

For native streaming, emitted tokens precede `AfterSynthesis`; the stored value
is the post-hook response object and may differ from the text already streamed
to the client.

`ExecutePlanWithSynthesis` intentionally has a narrower workflow-mode contract:
it executes a supplied plan and synthesizes the result, but it does not invoke
the pipeline-hook chain and does not currently populate `FinalResponse`.
Historical records also omit the field. Consumers must not substitute the raw
synthesis response when post-hook evidence is absent.

### Configuration Options
- `WithCapabilityProvider(type, url)` - Configure capability provider type and URL
- `WithTelemetry(enabled)` - Enable/disable telemetry
- `WithFallback(enabled)` - Enable/disable fallback provider

## 21. Best Practices & Tips

### The Journey from Prototype to Production

#### Phase 1: Exploration (Use AI Orchestration)
```go
// Start with natural language - let AI figure it out
response := orchestrator.ProcessRequest(ctx, 
    "analyze this company and tell me if I should invest", nil)
```

#### Phase 2: Pattern Recognition
```
// After a few runs, you notice the pattern:
// 1. Always fetches financials
// 2. Always checks news
// 3. Always runs sentiment analysis
// 4. Always generates report
```

#### Phase 3: Production (Create Workflow)
```yaml
# Now codify the pattern into a reliable workflow
name: investment-analysis
steps:
  - name: get-financials
  - name: check-news  
  - name: sentiment-analysis
  - name: generate-report
# Faster, cheaper, predictable!
```

### Golden Rules

1. **🎯 Start Simple**: Use AI mode to explore, then optimize with workflows
2. **🔍 Use Discovery**: Never hardcode agent URLs - let discovery find them
3. **⚡ Cache Smartly**: Cache stable data long, volatile data short
4. **📊 Monitor Everything**: If you can't measure it, you can't improve it
5. **🔄 Handle Failures**: Always configure retries and timeouts
6. **🚀 Think Parallel**: Design workflows to maximize parallelism

## 22. Production-Ready Enhancements

### LLM-First Hybrid Parameter Resolution

In multi-step workflows, parameters must flow between tools automatically. The orchestration module uses a **four-layer resolution system** where LLM handles all semantic understanding:

| Layer | Strategy | When Used | Cost |
|-------|----------|-----------|------|
| **Layer 1: Auto-Wiring** | Exact name match, case-insensitive match, type coercion | Always (first) | Free |
| **Layer 2: Micro-Resolution** | LLM extracts parameters via function calling | When Layer 1 leaves required params unmapped | 1 LLM call |
| **Layer 3: Error Analysis** | LLM analyzes eligible tool errors and suggests corrections | Non-transient 4xx with correction permission, mutable inputs and remaining budget | 1 LLM call |
| **Layer 4: Semantic Retry** | LLM computes parameters from full execution context | When Layer 3 says "cannot fix" but source data exists | 1 LLM call |

**How it works:**

```
Step 1 completes → Output: {"latitude": "48.85", "country": "France"}

┌─────────────────────────────────────────────────────────────┐
│ Layer 1: Auto-Wiring (instant, free)                        │
│   • Exact match: lat ← lat ✓                                │
│   • Type coercion: "48.85" → 48.85                          │
│   • Nested extraction: {code: "EUR"} → "EUR"                │
│                                                             │
│   NOTE: No semantic aliases - framework is domain-agnostic  │
└─────────────────────────────────────────────────────────────┘
         │
         ▼ (if required params still missing)
┌─────────────────────────────────────────────────────────────┐
│ Layer 2: Micro-Resolution (LLM call)                        │
│   • LLM understands "latitude" means "lat"                  │
│   • LLM infers "France" uses "EUR" currency                 │
│   • Guaranteed type safety via JSON schema                  │
└─────────────────────────────────────────────────────────────┘
         │
         ▼ (if tool call fails with correctable error)
┌─────────────────────────────────────────────────────────────┐
│ Layer 3: Error Analysis (LLM call)                          │
│   • Analyzes error: "City 'Tokio' not found"                │
│   • Suggests fix: {"city": "Tokyo"}                         │
│   • Retries with corrected parameters                       │
└─────────────────────────────────────────────────────────────┘
```

**Key Design Principle:** The framework contains **no domain-specific knowledge** (weather, currency, etc.). All semantic understanding is delegated to the LLM.

**Disabling LLM Layers:**
```go
// Disable Layer 2: Micro-resolution (auto-wiring only)
resolver := NewHybridResolver(aiClient, logger,
    WithMicroResolution(false))

// Disable Layer 3: Error Analysis (no LLM-based error recovery)
analyzer := NewErrorAnalyzer(aiClient, logger,
    WithErrorAnalysisEnabled(false))

// Runtime toggle for Layer 3
analyzer.Enable(false)  // Disable
analyzer.Enable(true)   // Re-enable
```

**Error Handling by HTTP Status:**

| Status | Handler | Action |
|--------|---------|--------|
| 400, 404, 409, 422 | Eligible LLM correction → Semantic Retry | Explicit false stops first; only valid permitted corrections can retry |
| 408, 429, 5xx | Executor retry loop | Same payload + backoff, unless explicit false stops retries |
| 401, 403, 405 | Neither | Fail immediately |

**Observability:**
- Span events: `llm.micro_resolution.*`, `error_analyzer.*`
- All LLM calls are traced in Jaeger with prompts, responses, and token usage

### Layer 4: Semantic Retry (Contextual Re-Resolution)

**The Problem Solved:** When Layer 3 (Error Analysis) determines "this error cannot be fixed with different parameters" but the source data to compute the correct value actually exists, standard retry gives up. Semantic Retry uses the full execution trajectory to compute the correct parameters.

**Hypothetical opt-in example:** The shipped `currency-tool` sends
`retryable:false` for this amount error and therefore stops. This walkthrough
assumes a tool explicitly permits correction for it and all correction gates pass.
```
User: "Sell 100 Tesla shares and convert proceeds to EUR"

Step 1 (stock-tool): Returns {symbol: "TSLA", price: 468.285}
Step 2 (currency-tool): Called with {amount: 0} ← Layer 1/2 couldn't compute this!
        ↓
Tool returns 400: "amount must be greater than 0"
        ↓
Layer 3 (Error Analysis): "Cannot fix - don't know what amount should be"
        ↓
🆕 Layer 4 (Semantic Retry): Has access to:
   • User query: "Sell 100 Tesla shares..."
   • Source data: {price: 468.285}
   • Failed params: {amount: 0}

   LLM computes: 100 × 468.285 = 46828.5
        ↓
Retries with: {amount: 46828.5} ✅ SUCCESS!
```

**How It Works:**
```
┌─────────────────────────────────────────────────────────────┐
│ Layer 4: Semantic Retry (enabled by default)                 │
│                                                              │
│   Triggers when:                                             │
│   • Eligible 4xx error permits input correction              │
│   • Layer 3 says "cannot fix"                                │
│   • Source data exists from dependent steps                  │
│                                                              │
│   The LLM receives:                                          │
│   • User's original query (intent)                           │
│   • All source data from previous steps                      │
│   • Failed parameters and error message                      │
│   • Target capability schema                                 │
│                                                              │
│   Returns:                                                   │
│   • should_retry: true/false                                 │
│   • corrected_parameters: computed values                    │
│   • analysis: explanation of the fix                         │
└─────────────────────────────────────────────────────────────┘
```

**Configuration:**
```go
config := orchestration.DefaultConfig()

// Semantic retry is enabled by default
config.SemanticRetry.Enabled = true                   // Default: true
config.SemanticRetry.MaxAttempts = 2                  // Default: 2
config.SemanticRetry.EnableForIndependentSteps = true // Default: true

// Disable for cost-sensitive deployments
config.SemanticRetry.Enabled = false

// Disable only for independent steps (revert to old behavior)
config.SemanticRetry.EnableForIndependentSteps = false
```

**Environment Variables:**
```bash
# Enable/disable semantic retry (default: true)
export TRUVAG3_SEMANTIC_RETRY_ENABLED=true

# Maximum retry attempts (default: 2)
export TRUVAG3_SEMANTIC_RETRY_MAX_ATTEMPTS=2

# Enable for independent steps - steps without dependencies (default: true)
export TRUVAG3_SEMANTIC_RETRY_INDEPENDENT_STEPS=true
```

**When Semantic Retry Activates:**

All rows below are subject to tool correction permission and the configured
budget. Explicit `retryable:false` disables all same-step retries (including when
emitted by a Go zero value). Missing policy retains status-based handling; it
does not permit unchanged non-transient 4xx retries. Corrections cannot replace
exact-bound or HITL-approved values. Inspect `dispatch_count`/`dispatches` for
physical requests, not just the regular-retry `attempts` counter.

| Condition | Layer 4 Activates? |
|-----------|-------------------|
| Tool returns 400 + Layer 3 says "cannot fix" | ✅ Yes |
| Tool returns 408/429/5xx | ❌ No (executor's unchanged-input retry, subject to permission/budget) |
| Tool returns 401 (auth error) | ❌ No (not retryable) |
| Layer 3 successfully corrects | ❌ No (already fixed) |
| Independent step with an eligible non-transient 4xx | ✅ Yes (uses user query + error context) |
| Independent step + `EnableForIndependentSteps=false` | ❌ No (disabled by config) |

**Observability:**
- Span events: `contextual_re_resolution.start`, `contextual_re_resolution.complete`
- Span attributes: `independent_step` (bool) indicating step had no dependencies
- Metrics: `orchestration.semantic_retry.success`, `orchestration.semantic_retry.cannot_fix`, `orchestration.semantic_retry.independent_step`
- Full visibility in Jaeger traces

**Key Insight:** Semantic Retry succeeds where static rules fail because it has access to:
1. **User intent** - understands what computation is needed
2. **Source data** - has the values to compute from
3. **Error context** - knows exactly what went wrong

This is the **same reasoning a human developer would apply** when debugging a failed API call, now automated by the framework.

### LLM Debug Payload Store

The orchestration module captures complete LLM request/response payloads for production debugging. Unlike Jaeger spans which truncate large payloads, the debug store preserves full prompts and responses.

**Key Features:**
- **Complete Payload Visibility**: No truncation or framework-inferred
  redaction of prompts or responses
- **Request Correlation**: Query by the stable prefix-aware `request_id` carried
  across logs, traces, and execution records
- **Root Attribution**: Nonempty root baggage takes precedence; a validated
  typed core root is the fallback only for a matching current request.
  Managed entry and detached knowledge extraction preserve that identity
  even when the root cannot fit bounded baggage
- **Typed Recording Families**: core orchestration calls include `plan_generation`, `correction`, `synthesis`, `synthesis_streaming`, `micro_resolution`, `semantic_retry`, `tiered_selection`, and `hallucination_detection`; optional memory/compaction features add their own types, and `ai.InstrumentedAIClient` contributes `agent_llm_call`
- **Effective Request Evidence**: request-aware calls record sanitized requested/effective model and sampling intent plus bounded provider adjustments; prompt/system bodies remain in the existing debug payload fields and are never copied into metrics or preparation reports
- **Source Attribution**: `SourceComponent` field identifies which agent/component made each LLM call; `SourceComponents` on summaries provides per-record agent name listing
- **Three-Layer Resilience**: Built-in retry → optional circuit breaker → NoOp fallback
- **Provider Tracking**: Captures the normalized provider identity returned by the selected client (for example `openai`, `anthropic`, `gemini`, `azureopenai`, `bedrock`, or a custom provider name)
- **Atomic Storage and Retention**: One request-local Redis operation appends
  the interaction, updates metadata and preserves any longer or persistent TTL
  from final execution, HITL, lineage or investigation retention. The recent
  index is a separate advisory projection with bounded maintenance
- **Adopter-Owned Protection**: Built-in writers preserve exact application
  and model payloads. Applications that require sanitization must supply it
  through their logger, telemetry pipeline, store, recorder, middleware, or
  processing hooks
- **Lineage Retention**: Final execution recording promotes current and root
  LLM evidence through a non-displayable retention floor. Late agent-pod and
  orchestrator writes inherit it atomically without creating an empty record

**Configuration:**
```bash
# Enable debug capture (disabled by default)
export TRUVAG3_LLM_DEBUG_ENABLED=true

# TTL for records (default: 72h for both success and errors)
export TRUVAG3_LLM_DEBUG_TTL=72h
export TRUVAG3_LLM_DEBUG_ERROR_TTL=72h

# Optional deployment namespace shared by the debug writer and viewer
export TRUVAG3_REDIS_NAMESPACE=production
```

**Programmatic Configuration:**
```go
ownedBackends, err := redisprovider.NewDefaultBackends(
    logger,
    redisprovider.WithDefaultBackendRoles(redisprovider.ClientRoleLLMDebug),
)
if err != nil {
    log.Fatal(err)
}
defer ownedBackends.Close()

config := orchestration.NewDefaultOrchestratorConfig()
config.LLMDebug.Enabled = true
if err := orchestration.WireOrchestratorBackends(config, ownedBackends.Backends()); err != nil {
    log.Fatal(err)
}
deps := orchestration.OrchestratorDependencies{
    Discovery: discovery,
    AIClient:  aiClient,
    Logger:    logger,
}
orchestrator, err := orchestration.CreateResolvedOrchestrator(config, deps)
```

To use another backend, assign `config.LLMDebugStore` directly before canonical
construction. `CreateOrchestratorWithOptions(..., WithLLMDebug(true))` remains a
compatibility path with the historical Redis bootstrap.

**Agent-Side LLM Recording:**

Agents can record their own LLM calls to the same debug store without importing the orchestration module. This uses `telemetry.RedisLLMCallRecorder` + `ai.InstrumentedAIClient`:

```go
// In agent main.go
recorder, _ := telemetry.NewRedisLLMCallRecorder()
aiClient := ai.NewInstrumentedClient(baseClient, recorder,
    ai.WithComponentName("my-agent"),
)
```

The orchestrator propagates `X-TruvaG3-Request-ID` and `X-TruvaG3-Step-ID` headers to agents during plan execution. Agents extract these via `core.ExtractRequestContext()` in their HTTP handlers, which enables `InstrumentedAIClient` to correlate recordings back to the orchestration request.

`telemetry.RedisLLMCallRecorder` is a persistence-format twin of
`orchestration.RedisLLMDebugStore`. Both preserve exact payloads and apply the
same atomic minimum-retention rules, so either writer can append to a shared
request record without reducing retention already promoted by the other. Both
also consult the same request-scoped retention-floor key, so the guarantee does
not depend on which process writes first. Enabling either built-in writer is an
informed opt-in: the adopter owns access control, encryption, retention, and
any required sanitization.

**LLMCallRecorderAdapter:**

When the orchestrator's `LLMDebugStore` already exists and you want to reuse the same Redis connection (instead of creating a separate `RedisLLMCallRecorder`), use the adapter:

```go
debugStore := orchestrator.GetLLMDebugStore()
recorder := orchestration.NewLLMCallRecorderAdapter(debugStore)
aiClient := ai.NewInstrumentedClient(baseClient, recorder)
```

### Result Trimming Pipeline

The orchestration module automatically trims large step results before they are embedded in LLM synthesis prompts. This prevents token budget overflow and ensures the LLM receives the most relevant data.

**Architecture:**

The `ResultProcessor` interface defines the trimming contract. It is pluggable — inject a custom implementation via `OrchestratorDependencies.ResultProcessor`, or use the built-in `StructuralTrimmer` (default).

```
Step Results → ResultProcessor.ProcessForPrompt() → Trimmed Results → Synthesis Prompt
                        │
          ┌─────────────┼─────────────────┐
          │             │                 │
   StructuralTrimmer  LLMDistiller    Custom
   (default)          (opt-in)        (user)
```

**How StructuralTrimmer Works:**

1. **Keyword extraction** — Extracts query-relevant keywords from the step instruction
2. **Field inventory** — Recursively enumerates all JSON fields with sizes (arrays >1024B are decomposed into sub-fields)
3. **Relevance scoring** — Scores each field by keyword match (path + content preview) and size efficiency
4. **Greedy selection** — Selects fields by relevance/size ratio within the byte budget
5. **Multi-field backfill** — Recovers dropped string fields using a fractional knapsack over remaining budget (Phase 4A)
6. **Relevance-ordered output** — Serializes selected fields highest-relevance-first to exploit LLM primacy bias (Phase 4C)

**Key Features:**

| Feature | Description |
|---------|-------------|
| Content-aware scoring | Analyzes first 500 chars of string values for keyword matches (Phase 4B) |
| Minimum relevance threshold | 0.3 floor prevents backfilling irrelevant fields like `metadata.uid` (Phase 4D) |
| JSON-in-string handling | Pre-parses stringified JSON (e.g., kubectl stdout) before field inventory |
| Budget allocation | Multi-result scenarios use `BudgetAllocator` for proportional distribution with redistribution |
| Observability | `result_trim.completed` span event captures trim metadata per step (Phase 4E) |

**Configuration:**

```bash
export TRUVAG3_RESULT_TRIM_ENABLED=true                    # Enable/disable (default: true)
export TRUVAG3_RESULT_TRIM_MAX_BYTES=65536                 # Per-result max (default: 64 KiB)
export TRUVAG3_RESULT_TRIM_MAX_TOTAL_BYTES=196608          # Total synthesis results (default: 192 KiB)
export TRUVAG3_RESULT_TRIM_MAX_MICRO_BYTES=65536           # Micro-resolution source data max (default: 64KB)
export TRUVAG3_RESULT_TRIM_MAX_AGENT_INPUT_BYTES=0         # Agent HTTP parameter max (default: 0 = no cap, fidelity-first)
export TRUVAG3_RESULT_TRIM_SCHEMA_MAPPING_THRESHOLD=16384  # Schema-mapping threshold (default: 16KB; 0 disables)
```

> For struct details and metadata reference, see [API_REFERENCE.md](../docs/reference/API_REFERENCE.md#resulttrimconfig).
> For trim span events in Jaeger, see [DISTRIBUTED_TRACING_GUIDE.md](../docs/observability/DISTRIBUTED_TRACING_GUIDE.md#15-llm-telemetry-in-orchestration-automatic).

### Comprehensive Logging System
The orchestration module now includes production-grade logging for all operations:

- **Workflow Execution Logging**: Track every step of workflow execution with structured logs
- **AI Decision Logging**: Capture AI orchestrator decisions and reasoning
- **Component Interaction Logging**: Log all tool and agent interactions
- **Error Context Logging**: Detailed error information with full context

#### Logging Examples:
```go
// Workflow step execution
logger.InfoWithContext(ctx, "Executing workflow step", map[string]interface{}{
    "workflow": "data-analysis",
    "step": "fetch-data",
    "attempt": 1,
})

// AI orchestration decision
logger.DebugWithContext(ctx, "AI selected components", map[string]interface{}{
    "query": "analyze Tesla stock",
    "selected_tools": []string{"stock-fetcher", "analyzer"},
    "confidence": 0.95,
})

// Error with context
logger.ErrorWithContext(ctx, "Workflow step failed", map[string]interface{}{
    "workflow": "report-generation",
    "step": "pdf-export",
    "error": core.RedactSensitiveText(err.Error()),
    "retry_count": 3,
})
```

### Enhanced Service Discovery
- **Improved Registry Performance**: Optimized component lookup and caching
- **Better Error Recovery**: Automatic retry on transient discovery failures
- **Detailed Metrics**: Track discovery latency and success rates

### Internal Capability Flag

Capabilities can be marked as "internal" to exclude them from the LLM planning catalog while keeping them HTTP-callable. This prevents self-referential orchestration bugs where an orchestrator agent might recursively call itself.

**Problem Solved:**
When an orchestrator agent registers its `orchestrate_natural` capability, the LLM might include it in execution plans, causing recursive self-calls with 400 errors. The `Internal` flag prevents this by filtering internal capabilities from the catalog sent to the LLM.

**Usage:**
```go
// Mark orchestration capabilities as internal to prevent LLM from calling them
agent.RegisterCapability(core.Capability{
    Name:        "orchestrate_natural",
    Description: "Process natural language requests with AI orchestration",
    Endpoint:    "/orchestrate/natural",
    Internal:    true,  // Exclude from LLM catalog
    Handler:     handleOrchestration,
})
```

**Key Behaviors:**
| Behavior | Internal: true | Internal: false (default) |
|----------|----------------|---------------------------|
| HTTP callable | ✅ Yes | ✅ Yes |
| In LLM catalog | ❌ No | ✅ Yes |
| In `FormatForLLM()` output | ❌ No | ✅ Yes |

**When to Use `Internal: true`:**
- Orchestration endpoints (prevent recursive planning)
- Admin/maintenance endpoints
- Deprecated capabilities (still accessible but hidden from AI)
- Health check or metrics endpoints

**Backward Compatibility:**
- `Internal` defaults to `false` (Go zero value)
- Existing capabilities without the field remain public
- No changes required for existing tool/agent code

### Workflow Engine Improvements
- **Parallel Step Execution**: Execute independent steps concurrently
- **Step Timeout Configuration**: Set timeouts per workflow step
- **Conditional Branching**: Support for if/else logic in workflows
- **Error Handling Strategies**: Configure retry, skip, or fail strategies per step

### Cross-Agent Shared Memory (Pipeline Hooks)

The orchestration module provides five built-in pipeline hooks for cross-agent shared memory. These hooks run automatically during orchestration phases, giving agents awareness of what other agents have done and are currently doing.

When execution debugging is enabled, each invocation is recorded in
`StoredExecution.PipelineHooks`. The record belongs only to that orchestration
request and is persisted through the configured `ExecutionStore`; consumers do
not need Jaeger or another tracing backend to determine which hooks ran.
Invocation status describes the callback return only. Versioned effect records
separately show what the hook attempted and the outcome reported by its
producer—success, partial success, failure, skipped, or pending. Asynchronous
hooks announce a pending effect before returning and later update that same
effect ID. Exact `BeforePlanning` enrichment changes are captured automatically.
The five built-ins also report activity signals/context, memory context,
episodic submissions, knowledge fragments, and cleanup calls. A reported
success is not an independent durability attestation; fail-open memory backends
may retain stronger failure detail only in their logs.

**Hook execution order:**

| # | Hook | Stage | Purpose |
|---|------|-------|---------|
| 1 | `ActivityAnnouncementHook` | BeforePlanning | Announces this agent's activity, injects other agents' signals into `<agent_coordination>` |
| 2 | `MemoryEnrichmentHook` | BeforePlanning | Queries episodic events, compacts into digest, searches knowledge — injects into `<agent_memory>` |
| 3 | `MemoryRecordHook` | AfterExecution | Records structured events for each step with LLM-powered summaries |
| 4 | `KnowledgeExtractionHook` | AfterSynthesis | Extracts reusable knowledge from synthesis and stores in vector DB |
| 5 | `ActivityCleanupHook` | AfterSynthesis | Returns without cleanup in managed requests, where the outer request owner joins renewal and submits removal on every exit; direct hook use submits removal here |

**Key components:**

- **`LLMActivityCompactor`** — Defaults to digesting up to 200 raw events with a 500-token prompt target and a 2500-token generation allowance. Supports incremental updates via `UpdateDigest()`. Checks positive, representable 5× budgets before AI invocation; invalid incremental calls preserve the previous digest alongside the error. Empty-event calls remain no-ops.
- **`LLMEventSummarizer`** — Generates one-sentence factual summaries AND identifies domain entities for each execution step, extracting key identifiers (ticket IDs, pod names, etc.) from tool responses. Returns `core.StepSummary` with `Summary` (string) and `Entities` ([]EntityRef) fields.
- **`DigestCache`** — Caches compacted digests in Redis to avoid redundant LLM calls. Cache hit → 0ms; incremental update → 0.3-1s; full compaction → 5-10s.
- **`ActivityCoordinator`** — Transient Redis signals with TTL for real-time agent coordination (what agents are currently working on).
- **`NoOpEntityExtractor` / `LLMEntityExtractor`** — see "Entity Extraction" subsection below.

Wire via `memory.NewSharedBackends()` + `orchestration.BuildMemoryHooks()` — see [Agent Memory User Guide](../docs/memory-and-chat/AGENT_MEMORY_USER_GUIDE.md) for the complete pattern. See [ADDING_CONTEXT_TO_YOUR_AGENT_GUIDE.md](../docs/building/ADDING_CONTEXT_TO_YOUR_AGENT_GUIDE.md) for building custom hooks.

#### Entity Extraction

`MemoryEnrichmentHook` and `MemoryRecordHook` use an `EntityExtractor` to identify which domain entities each event/step operated on. Entities are then used as index keys for fast retrieval (e.g., "show me everything about `pod product-catalog-api`"). The framework ships two implementations:

| Extractor | When used | What it does |
|---|---|---|
| **`NoOpEntityExtractor`** | Default for the enrichment hook. Default for both hooks when no `AIClient` is wired. | Honors explicit `metadata["entity_type"]`/`entity_id` or multi-entity `metadata["entities"]`. Performs no extraction of its own. |
| **`LLMEntityExtractor`** | Default for the record hook when an `AIClient` is wired. | Reads entities the `EventSummarizer` LLM identifies as a side effect of summarization (the LLM emits `entities` alongside the summary in a single call — zero additional LLM round-trips). Falls through to explicit metadata if `llm_entities` is absent. |

**Auto-default selection** by `BuildMemoryHooks`:
- Record hook: `LLMEntityExtractor` when `aiClient != nil`, `NoOpEntityExtractor` otherwise.
- Enrichment hook: always `NoOpEntityExtractor`. Pre-planning, the summarizer hasn't run yet, so `LLMEntityExtractor` would always silently return nothing — making `NoOpEntityExtractor` the explicit default removes ambiguity. Pre-planning collision avoidance is handled by `ActivityCoordinator` (which has zero dependency on entity extraction).

**Per-hook overrides** for fine-grained control:
- `WithMemoryEntityExtractor(e)` — overrides BOTH hooks (shorthand)
- `WithBuilderRecordEntityExtractor(e)` — overrides record hook only
- `WithBuilderRecordRequestEntityExtractor(e)` — adds recording-only request entities; does not change enrichment or investigation claims
- `WithBuilderEnrichmentEntityExtractor(e)` — overrides enrichment hook only

Custom domain-specific extractors implement the `EntityExtractor` interface (a single `ExtractEntities(text, metadata) []Entity` method). The framework treats `Entity{Type, ID}` as an opaque key — domain semantics are entirely the application's responsibility.

## 23. Agent Skills

Skills are reusable, versioned instruction packages that an agent developer
explicitly makes eligible. They complement tools: a tool performs an action,
while a skill tells orchestration how to plan, choose supporting reference
material, and present an answer. Skills do not grant permissions or make an
unregistered capability callable. The feature is disabled by default; with it
disabled or with no bindings, agents need no skill registry and preserve their
ordinary prompt and lifecycle behavior.

Configure bindings in code and inject a provider-neutral registry:

```go
config := orchestration.NewDefaultOrchestratorConfig()
config.Skills.Enabled = true
config.Skills.Bindings = []orchestration.SkillBinding{
    {
        Namespace:  "travel",
        Name:       "weather-assessment",
        Version:    "published",
        Activation: orchestration.SkillActivationAuto,
    },
}
config.SkillRegistry = skillRegistry // application-composed implementation

orch, err := orchestration.CreateResolvedOrchestrator(config, deps)
```

`TRUVAG3_SKILL_BINDINGS_JSON` can replace the complete code-owned binding list
for a deployment. It is not additive. Every request resolves all bindings in
one batch, pins exact immutable versions, then progressively loads only active
instructions and boundary-relevant resources. Publishing a new version needs
no Pub/Sub: a `published` binding sees it on the next request, while a numeric
binding and an in-flight request keep their pinned versions.

The default activation selector uses strict JSON and one bounded correction retry.
Resource selector v2 also accepts a complete outer JSON/unlabelled fence and
retries a child-attempt timeout within the same two-attempt ceiling. Its optional
`SkillConfig.Limits.ResourceSelectionAttemptTimeout` is configured through
`TRUVAG3_SKILL_RESOURCE_SELECTION_ATTEMPT_TIMEOUT` (default `0s`: inherit parent).
Parent cancellation stays terminal; omission is diagnosed and required selected
content still fails closed. Both selectors intentionally do not
set a provider-native response-format value. Their AI-option overrides accept
only model and reasoning effort; use a custom resolver when a deployment needs
a provider-specific structured-output protocol.

Trusted host code may use `WithSkillExpectedCapabilities` to attach bounded,
request-local selection hints. The normalized values are pinned for the whole
execution and never grant a capability or tool; V1 does not infer them from
user text or generated plans. `WithSkillTokenCounter` installs an advisory
runtime counter for prompt admission. Invalid counter results fall back to the
framework heuristic with a bounded diagnostic, and custom counter behavior
needs `SkillConfig.RuntimePolicyID` only to remain response-cache eligible.
Cached-answer reuse is also eligible without a policy ID when the runtime uses
no custom skill components and explicitly pins both selector models. Otherwise
skills execute normally and only the response-cache short-circuit is bypassed.

The framework also provides `NewSkillAdminHandler`, a provider-neutral HTTP
handler for schema discovery, deterministic validation, optional authoring
advice, publication, version history, and guarded deletion. A host chooses the
storage adapter and owns endpoint exposure and authorization. The included
Redis adapter lives in `orchestration/redisprovider`; orchestration runtime code
for skills does not depend on Redis. Pre-existing legacy Redis implementations
for other orchestration concerns remain a separate portability activity.

Start with the [Agent Skills Guide](../docs/orchestration/AGENT_SKILLS_GUIDE.md)
for the authoring-to-operations walkthrough. See also
[Agent Skills V1 in the architecture](ARCHITECTURE.md#agent-skills-v1), the
[API reference](../docs/reference/API_REFERENCE.md#agent-skills), and the
[environment reference](../docs/reference/ENVIRONMENT_VARIABLES_GUIDE.md#agent-skills-configuration).

## 24. Summary - What You've Learned

### This Module Gives You Two Superpowers:

#### 1. **AI Orchestration** - The Smart Assistant
- Understands natural language
- Figures out which tools and agents to call
- Adapts to available components
- Perfect for exploration and dynamic tasks

#### 2. **Workflow Engine** - The Reliable Machine
- Follows exact recipes
- Maximizes parallelism automatically
- Handles failures gracefully
- Perfect for production and repeated tasks

### Remember the Coffee Shop

Just like a coffee shop needs someone to:
- Take orders (orchestrator)
- Coordinate workers (executor)
- Ensure quality (synthesizer)
- Serve customers (response)

This module does the same for your tools and agents!

### Quick Decision Guide

**Choose AI Orchestration when:**
- You're exploring what's possible
- Requirements change frequently
- You want natural language interface
- Flexibility is more important than speed

**Choose Workflows when:**
- You know exactly what needs to happen
- You need predictable performance
- You want to minimize costs (no LLM calls)
- Reliability is critical

### The Power of Both

The real magic happens when you use both:
1. **Explore** with AI orchestration
2. **Discover** patterns that work
3. **Codify** into workflows
4. **Deploy** with confidence

---

**🎉 Congratulations!** You now understand how to conduct your component orchestra. Whether you choose AI's flexibility or workflows' reliability (or both!), you have the tools to build powerful multi-agent systems with both passive tools and active agents.

### Terminal correlation and summary deadlines

`ProcessRequest*WithExecution` terminal results expose their owning request/segment
through `ExecutionResult.Metadata[MetadataKeyExecutionRequestID]`, including failure
when the response is nil. Stored terminal results use the same ID; older records
may omit it. Do not substitute a parent request or case ID when it is unavailable.

`BuildMemoryHooks` accepts `TRUVAG3_SHARED_MEMORY_EVENT_SUMMARIZER_TIMEOUT` (default
`2m`, positive Go duration). Direct composition uses `WithSummarizerTimeout`.
The builtin AI invocation alone is bounded; child timeout falls back to heuristic
events, while parent cancellation stops writes. For direct batch tuning, use the
existing `WithSummarizerMaxStepsPerBatch` (default 20); uncovered steps retain
heuristic summaries. This option is not a builder environment setting.
