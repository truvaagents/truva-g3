# DevOps Chat Agent

A streaming chat agent that demonstrates AI-powered orchestration of Kubernetes and infrastructure operations using the TruvaG3 framework. It provides real-time Server-Sent Events (SSE) responses by intelligently coordinating DevOps tools — `kubectl`, observability backends (logs/traces/metrics), incident tooling (Jira, Slack), and utility services — to investigate, diagnose, and remediate cluster issues. It also includes Human-in-the-Loop (HITL) gates for sensitive operations and cross-agent shared memory for episodic event recall.

## Table of Contents

- [How to Run This Example](#how-to-run-this-example)
  - [Prerequisites](#prerequisites)
  - [Quick Start (Recommended)](#quick-start-recommended)
  - [Step-by-Step Deployment](#step-by-step-deployment)
- [Required Tools and Agents](#required-tools-and-agents)
- [Architecture](#architecture)
- [API Reference](#api-reference)
- [Configuration](#configuration)
  - [Agent Skills](#agent-skills)
  - [OpenAI-Compatible Providers](#openai-compatible-providers)
- [Human-in-the-Loop (HITL)](#human-in-the-loop-hitl)
- [Shared Agent Memory](#shared-agent-memory)
- [Session Management](#session-management)
  - [Clarification and delivery outcomes](#clarification-and-delivery-outcomes)
- [Telemetry](#telemetry)
- [Project Structure](#project-structure)
- [Troubleshooting](#troubleshooting)

---

## How to Run This Example

Running this example locally is the best way to understand how the TruvaG3 framework orchestrates DevOps tools and coordinates multi-step infrastructure workflows. Follow the steps below to get this example running.

### Prerequisites

Before running this example in your local machine, ensure you have the following installed:

| Requirement | Version | macOS | Windows |
|-------------|---------|-------|---------|
| **Docker Desktop** | Latest | [Download](https://www.docker.com/products/docker-desktop/) | [Download](https://www.docker.com/products/docker-desktop/) |
| **Kind** | v0.20+ | `brew install kind` | `choco install kind` or [Download](https://kind.sigs.k8s.io/docs/user/quick-start/) |
| **kubectl** | v1.28+ | `brew install kubectl` | `choco install kubernetes-cli` or [Download](https://kubernetes.io/docs/tasks/tools/) |
| **Go** | 1.27.5+ | `brew install go` | `choco install golang` or [Download](https://golang.org/dl/) |
| **AI Provider API Key** | - | At least one: [OpenAI](https://platform.openai.com/api-keys), [Anthropic](https://console.anthropic.com/), [OpenRouter](https://openrouter.ai/settings/keys), [Groq](https://console.groq.com/keys), [Gemini](https://aistudio.google.com/apikey), or any [OpenAI-compatible](#openai-compatible-providers) provider | Same as macOS |

> **Note:** This agent serves as the backend for the [chat-ui](../chat-ui/) example (the DevOps view is at `http://chat.localhost/devops.html`). The chat-ui provides a web interface that connects to this agent's SSE streaming API. While the agent can be used standalone via its REST API, the chat-ui offers a convenient way to interact with it.

> **Important:** Deploy the [tools](#required-tools-and-agents) needed for your task. Cluster operations use devops-tool and observability tools; Jira and Slack are needed only for their respective workflows. For PR reviews alone, follow the [PR review stack setup](../github-pr-review-agent/README.md#how-to-run-this-example); that workflow does not require Jira, Slack or cluster-management tools.

### Quick Start (Recommended)

The fastest way to get everything running in your local:

```bash
cd examples/devops-chat-agent

# 1. Create .env from the example file (safe - won't overwrite existing)
[ ! -f .env ] && cp .env.example .env
```

**⚠️ STOP HERE** - Open `.env` in your editor and configure your API key(s):

```bash
# Open .env in your preferred editor
nano .env    # or: code .env / vim .env
```

At minimum, set ONE of these in your `.env` file (all three keys are already present and uncommented in `.env.example`, just blank — paste your value after the `=`):
- `OPENAI_API_KEY=sk-your-key`
- `ANTHROPIC_API_KEY=sk-ant-your-key`
- `GROQ_API_KEY=gsk_your-key`

> **Note:** Multiple providers enable automatic failover.

```bash
# 2. Deploy cluster, infrastructure, and the chat agent
./setup.sh full-deploy

# 3. Deploy the required tools (each tool has its own setup script).
#    Each line returns to examples/devops-chat-agent so the next `cd ../...`
#    resolves correctly. Run from the examples/devops-chat-agent directory.
cd ../devops-tool && ./setup.sh deploy && cd ../devops-chat-agent
cd ../devops-observability-tool && ./setup.sh deploy && cd ../devops-chat-agent
cd ../prometheus-query-tool && ./setup.sh deploy && cd ../devops-chat-agent
cd ../jira-tool && ./setup.sh deploy && cd ../devops-chat-agent
cd ../slack-tool && ./setup.sh deploy && cd ../devops-chat-agent
cd ../system-utilities-tool && ./setup.sh deploy && cd ../devops-chat-agent
```

**What `./setup.sh full-deploy` does:**
1. Creates a Kind Kubernetes cluster with NGINX Ingress Controller
2. Deploys infrastructure (Redis, Prometheus, Grafana, Jaeger, OTEL Collector)
3. Builds and loads the devops-chat-agent image
4. Recreates or updates agent-owned skills, then deploys the agent (this script does **not** deploy `chat-ui`)
5. Configures Ingress routes, verifies services, and prints their URLs

> **Note:** The URLs below use `*.localhost` ingress names. On systems that do not resolve these names, add the required hostnames to the hosts file as described in [Getting Started](../../GETTING_STARTED.md#verify-your-setup). Tools without ingress use their own setup script's forwarding command.

**What you need to do separately:**
- Deploy tools using each tool's setup script (Step 3 above).
- To add the web interface to a DevOps-only cluster, run `cd ../chat-ui && ./setup.sh rebuild`. This builds and loads the image before applying the manifest. The travel quickstart already deploys the UI when it runs on the same cluster.

Once complete, access the application at:

| Service | URL | Description |
|---------|-----|-------------|
| **Chat UI (DevOps)** | http://chat.localhost/devops.html | Web interface for DevOps chat |
| **Chat API** | http://devops-chat-agent.localhost | Backend REST/SSE API |
| **HITL Console** | http://chat.localhost/hitl.html | Approve / reject pending operations |
| **Jaeger** | http://jaeger.localhost | Distributed tracing |
| **Grafana** | http://grafana.localhost | Metrics dashboard (admin/admin) |
| **Prometheus** | http://prometheus.localhost | Metrics queries |

> **Note:** `chat.localhost/devops.html` and `chat.localhost/hitl.html` only resolve after the separate chat-ui deployment (see the bullet above). Running just `./setup.sh full-deploy` + the tools gives you a working Chat API at `devops-chat-agent.localhost` and the Jaeger / Grafana / Prometheus dashboards, but no web UI.

### Step-by-Step Deployment

If you prefer to understand each step or need more control, start at the
repository root. After Step 1, keep the terminal in `examples/devops-chat-agent`.

#### Step 1: Create the Kubernetes Cluster

```bash
cd examples/devops-chat-agent
./setup.sh cluster
```

This creates a Kind cluster named `truvag3-demo-<username>` with NGINX Ingress Controller support (ports 80/443 only).

#### Step 2: Deploy Infrastructure

```bash
./setup.sh infra
```

This deploys the shared infrastructure components:
- **Redis** - Service discovery, session storage, HITL checkpoints, and shared agent memory
- **OTEL Collector** - Telemetry aggregation
- **Prometheus** - Metrics storage
- **Jaeger** - Distributed tracing
- **Grafana** - Visualization dashboards
- **Loki** - Log backend queried by `devops-observability-tool` (Jaeger above doubles as the trace backend)

#### Step 3: Deploy the Tools (Important!)

**The devops-chat-agent requires tools to be deployed first.** Without tools, the agent has no capabilities to orchestrate.

Each tool has its own setup script:

```bash
# Run from examples/devops-chat-agent. Each line returns there before the next.
cd ../devops-tool && ./setup.sh deploy && cd ../devops-chat-agent                  # kubectl operations
cd ../devops-observability-tool && ./setup.sh deploy && cd ../devops-chat-agent    # query_logs / find_traces / get_trace
cd ../prometheus-query-tool && ./setup.sh deploy && cd ../devops-chat-agent        # metrics queries
cd ../jira-tool && ./setup.sh deploy && cd ../devops-chat-agent                    # ticket creation / comments
cd ../slack-tool && ./setup.sh deploy && cd ../devops-chat-agent                   # incident notifications
cd ../system-utilities-tool && ./setup.sh deploy && cd ../devops-chat-agent        # time, sleep, command execution
cd ../scheduler-tool && ./setup.sh deploy && cd ../devops-chat-agent               # scheduled investigations
cd ../agentic-memory-tool && ./setup.sh deploy && cd ../devops-chat-agent          # cross-agent memory access
```

> **Note:** The `k8-deployment` directory contains shared infrastructure (Redis, Prometheus, etc.), not tools.

#### Step 4: Deploy the Chat Agent

```bash
# Continue in examples/devops-chat-agent; preserve existing configuration.
if [ ! -f .env ]; then cp .env.example .env; fi
```

Edit `.env` and set a provider key before continuing. Leave unused providers
blank; remove the leading `#` when using a commented-out provider setting.

```bash
# Build the image and deploy in one step.
# (`./setup.sh deploy` runs build_docker → load_to_kind → deploy_k8s;
#  there is no separate "deploy only, skip build" subcommand.)
./setup.sh deploy
```

#### Step 5: Verify Ingress Routes

```bash
# Health check the agent
curl -s http://devops-chat-agent.localhost/health | jq .

# Sanity-check the other dashboards
curl -sI http://grafana.localhost | head -1
curl -sI http://jaeger.localhost | head -1
```

`./setup.sh full-deploy` runs `truvag3_verify_ingress` for these hosts automatically at the end of a full deploy. All services should be accessible via the `*.localhost` URLs listed above.

---

## Required Tools and Agents

The devops-chat-agent orchestrates multiple tools to answer operational queries. **These tools must be running for the agent to function.**

### Core Tools

| Tool | Purpose | Documentation |
|------|---------|---------------|
| **devops-tool** | `kubectl` operations: get/describe pods, deployments, services, nodes, configmaps; rollout restart; scale; delete | [README](../devops-tool/README.md) |
| **devops-observability-tool** | Loki log queries (`query_logs`) and Jaeger trace lookups (`find_traces`, `get_trace`) | [README](../devops-observability-tool/README.md) |
| **prometheus-query-tool** | PromQL queries against the in-cluster Prometheus | [README](../prometheus-query-tool/README.md) |
| **jira-tool** | Create tickets, add comments, search issues for incident documentation | [README](../jira-tool/README.md) |
| **slack-tool** | Post incident notifications to channels | [README](../slack-tool/README.md) |
| **system-utilities-tool** | `get_current_time`, `sleep`, `execute_command` for inspection and verification pauses | [README](../system-utilities-tool/README.md) |

### Optional Tools

These extend the agent's reach beyond the cluster:

| Tool | Purpose | Documentation |
|------|---------|---------------|
| **scheduler-tool** | Run scheduled DevOps queries (e.g., periodic health checks) | [README](../scheduler-tool/README.md) |
| **agentic-memory-tool** | Search cross-agent episodic events and long-term knowledge | [README](../agentic-memory-tool/README.md) |
| **weather-tool-v2** / **stock-market-tool** / **news-tool** | Demonstrate the agent's ability to handle general-utility queries alongside ops tasks | See respective READMEs |

### Related Agents

| Agent | Purpose | Documentation |
|-------|---------|---------------|
| **agent-with-human-approval** | Minimal HITL example | [README](../agent-with-human-approval/README.md) |
| **agent-with-orchestration** | Basic orchestration example | [README](../agent-with-orchestration/README.md) |
| **agent-with-telemetry** | Full observability example | [README](../agent-with-telemetry/README.md) |
| **event-driven-agent** | Agent that writes episodic events read by this agent via shared memory | [README](../event-driven-agent/README.md) |
| **qa-agent** | Sibling agent that delegates DevOps work to this one via the `devops_operations` capability | [README](../qa-agent/README.md) |

### Deploying Tools

Each tool has its own `setup.sh` script with similar commands:

```bash
# Example: Deploy devops-tool
cd examples/devops-tool
./setup.sh deploy       # Deploy to Kubernetes
./setup.sh run          # Run locally
./setup.sh help         # See all options
```

---

## Architecture

```
┌─────────────────────────────────────────────────────────────────────────┐
│                              User Browser                                │
│                  http://chat.localhost/devops.html                       │
└────────────────────────────────┬────────────────────────────────────────┘
                                 │ SSE Stream
                                 ▼
┌─────────────────────────────────────────────────────────────────────────┐
│                         devops-chat-agent                                │
│                          (Port 8357)                                     │
│  ┌──────────────┐  ┌──────────────┐  ┌───────────────────────────────┐  │
│  │   Session    │  │     SSE      │  │        AI Orchestrator        │  │
│  │    Store     │  │   Handler    │  │   (Plan → Execute → Synth)    │  │
│  │  (Redis DB0) │  │              │  │       + HITL gates            │  │
│  └──────────────┘  └──────────────┘  └───────────────┬───────────────┘  │
│  ┌──────────────────────────────────┐                │                  │
│  │      Shared Agent Memory         │                │                  │
│  │  (episodic / coordination /      │                │                  │
│  │   knowledge — Redis + Qdrant)    │                │                  │
│  └──────────────────────────────────┘                │                  │
└──────────────────────────────────────────────────────┼──────────────────┘
                                                       │
        ┌──────────────────┬──────────────────┬────────┴────────┬──────────────────┐
        ▼                  ▼                  ▼                 ▼                  ▼
┌───────────────┐ ┌─────────────────────┐ ┌──────────────┐ ┌────────────┐ ┌──────────────┐
│  devops-tool  │ │ devops-observa-     │ │ prometheus-  │ │ jira-tool  │ │  slack-tool  │
│   (kubectl)   │ │ bility-tool         │ │ query-tool   │ │            │ │              │
│               │ │ (Loki + Jaeger)     │ │              │ │            │ │              │
└───────────────┘ └─────────────────────┘ └──────────────┘ └────────────┘ └──────────────┘
```

### How It Works

1. **User sends a message** via the Chat UI or API
2. **Session store** retrieves conversation history from the versioned sessions subspace in Redis/Valkey DB 0
3. **Shared memory hooks** enrich the request with relevant episodic events (e.g., recent JIRA ticket for the same entity)
4. **AI Orchestrator** analyzes the query and plans which tools to call
5. **HITL gate** intercepts step-sensitive capabilities (rollout restart, scale deployment, delete pod by default) and pauses execution for human approval. Raw `kubectl_command` is **not** gated by default — add it to `TRUVAG3_HITL_STEP_SENSITIVE_CAPABILITIES` if you want the same protection.
6. **Tools are executed** (potentially in parallel) to gather data or take action
7. **AI synthesizes** a natural-language response from tool results
8. **Response streams** back to the user via SSE in real-time
9. **Conversation is saved** to the session and episodic events are persisted for future recall

### Data Isolation

| Data Type | Redis/Valkey Location | Key Pattern |
|-----------|------------------------|-------------|
| Service Registry | DB 0 registry subspace | `truvag3:v1:<deployment>:registry:*` |
| Shared Agent Memory (episodic + coordination) | DB 0 memory subspace | `truvag3:v1:<deployment>:memory:*` |
| Chat Sessions | DB 0 sessions subspace | `truvag3:v1:<deployment>:sessions:*` |
| HITL Checkpoints & Commands | DB 0 HITL subspace | `truvag3:v1:<deployment>:hitl:*` (cluster-tagged per agent name) |
| LLM Debug Records | DB 0 LLM-debug subspace | `truvag3:v1:<deployment>:llm-debug:*` |

---

## API Reference

### `POST /chat/stream`

Main streaming chat endpoint using Server-Sent Events.

**Request:**
```json
{
  "session_id": "optional-existing-session-id",
  "message": "Which pods in truvag3-examples are not Ready and what do their logs say?"
}
```

**SSE Events:**

| Event | Description | Data |
|-------|-------------|------|
| `session` | New session created (emitted when the caller omitted `session_id` or sent an expired one) | `{"id": "uuid"}` |
| `status` | Progress update | `{"step": "planning", "message": "..."}` |
| `step` | Tool execution complete | `{"step_id": "step_1", "tool": "devops-tool", "success": true, "duration_ms": 234}` |
| `chunk` | Response text chunk | `{"text": "The cluster..."}` |
| `checkpoint` | HITL gate hit — execution paused | `{"checkpoint_id": "...", "interrupt_point": "...", "current_step": {...}}` |
| `usage` | Token usage stats | `{"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150}` |
| `finish` | LLM finish reason | `{"reason": "stop"}` |
| `done` | Request complete | `{"request_id": "...", "tools_used": [...], "total_duration_ms": 1234}` |
| `error` | Error occurred | `{"code": "...", "message": "...", "retryable": true}` |

**Example with curl:**
```bash
curl -N -X POST http://devops-chat-agent.localhost/chat/stream \
  -H "Content-Type: application/json" \
  -d '{"message": "What is the cluster status?"}'
```

### `POST /query`

Non-streaming agent-as-tool endpoint (`devops_operations` capability). Other agents can discover this capability via Redis and delegate end-to-end DevOps tasks to this agent.

**Request:**
```json
{
  "query": "Restart the currency-tool deployment and verify the new pods come up Ready",
  "session_id": "optional-session-id"
}
```

A successful response includes `request_id`, `request`, `response`, `tools_used`,
`confidence`, `execution_time` and `metadata`. Steps and usage details are
conditional. A failed execution still fails the operation. Use the separate
report endpoint when an answer with gaps would be useful.

### Read-only investigations

Use `POST /query/report` for a standalone diagnostic question. The endpoint
accepts exactly one nonblank `query`, either directly or inside `data`. It has
no session or resume controls. With the agent and the [DevOps tool](../devops-tool/README.md)
running, try a pod check and a deliberately missing deployment.

```bash
curl -sS http://devops-chat-agent.localhost/query/report \
  -H 'Content-Type: application/json' \
  -d '{"query":"In truvag3-examples, list travel-chat-agent pods and describe the deployment no-such-demo-workload. Report each result."}' | jq .
```

Example response if the pod read succeeds and the description returns a
nonzero exit code. The request ID and answer are illustrative. Usage fields
are omitted here.

```json
{
  "request_id": "orch-123",
  "outcome": "partial",
  "response": "**Partial investigation** — 1 read returned evidence. Incomplete checks: describe_resource.\n\nA Travel pod was running. The deployment description was unavailable.",
  "coverage": {
    "summary": "1 read returned evidence. Incomplete checks: describe_resource.",
    "total_steps": 2,
    "successful_steps": 2,
    "failed_steps": 0,
    "dependency_skipped_steps": 0,
    "satisfied_skipped_steps": 0,
    "nonzero_command_exits": 1,
    "gaps": ["describe_resource"]
  }
}
```

| Result | What the caller can do |
|---|---|
| HTTP 200, `complete` | Show the observations for the checks run. A later identical read can cover an earlier failure. |
| HTTP 200, `partial` | Show the answer **with** the gaps. In this example both tool calls returned successfully, but only one command provided evidence. |
| HTTP 200, `clarification` with no `outcome` | Ask the question in `response`. Supply the missing context in a new query. |
| Non-2xx | Stop. Examples include invalid input (400), approval required (409) and no usable evidence (500). AI provider 4xx errors retain their HTTP status, including 429 for rate limits. Do not retry as an ordinary operation. |

The four step counts add up to `total_steps`. Nonzero command exits are a
subset of successful steps. An empty result or a clock lookup alone cannot
support a finding. For a time-based investigation, specify absolute timestamps.
When successful range reads share a verified interval, `coverage.window_start`
and `coverage.window_end` record it in UTC. Reuse it for follow-ups.
For Prometheus ranges, [the coverage check](investigation_outcome.go)
accepts RFC3339 timestamps and Unix seconds. For example, `1700000000.125`
and `2023-11-14T22:13:20.125Z` describe the same instant. For relative
inputs the check uses the absolute bounds returned by the tool.

For direct streaming, opt in explicitly on `POST /chat/stream`.

```bash
curl -N http://devops-chat-agent.localhost/chat/stream \
  -H 'Content-Type: application/json' \
  -d '{"message":"List travel-chat-agent pods in truvag3-examples.","options":{"investigation_report":true}}'
```

Progress events continue while the agent holds the answer for validation.
For a report, `done` includes `outcome` and `coverage`. Look up the child
`request_id` in Registry Viewer → Execution DAG to inspect individual failures.

The [report handler and required planning hook](investigation.go) allow typed
Kubernetes reads, log, trace and metric queries, and time helpers. They reject
generic commands, writes and other delegations. The internal capability
`devops_investigation_report` is hidden from planner suggestions. Protect the
HTTP route like other diagnostics. A report never authorizes a change.
If approval interrupts a report, the general resume handler refuses that saved
plan. Ordinary operations retain their existing approval flow.

### HITL Endpoints

| Endpoint | Method | Purpose |
|----------|--------|---------|
| `GET /hitl/checkpoints` | List pending checkpoints |
| `GET /hitl/checkpoints/{id}` | Inspect a single checkpoint |
| `POST /hitl/command` | Submit `approve` / `reject` / `edit` / `abort` decision |
| `POST /hitl/resume/{id}` | Resume execution after approval (SSE response) |
| `POST /hitl/auto-resume/{id}/stream` | Auto-resume for `expired_approved` checkpoints (SSE) |

### Session Endpoints

| Endpoint | Method | Purpose |
|----------|--------|---------|
| `POST /chat/session` | Create a new chat session |
| `GET /chat/session/{id}` | Get session metadata |
| `GET /chat/session/{id}/history` | Retrieve conversation history |
| `GET /chat/sessions` | List the caller's sessions |
| `POST /chat/session/{id}/title` | Update session title |
| `POST /chat/session/delete` | Delete a session |

### `POST /api/v1/scheduled`

Stateless one-shot orchestration endpoint mounted by `orchestration.RegisterScheduledEndpoint`. This is what the [scheduler-tool](../scheduler-tool/README.md) calls when a cron entry fires — it submits the saved natural-language query and the agent runs the full plan / execute / synthesize pipeline against the current cluster state. The response shape matches `POST /query`.

### `GET /health`

Process liveness only: returns `200` with `status`, `service`, and
`orchestrator_initialized`. It performs no discovery, model, or session-store
calls, so a failed dependency cannot trigger liveness restarts.

### `GET /ready`

Returns `200` only after orchestration initializes and the session-store probe
succeeds; otherwise returns `503`. `TRUVAG3_DEVOPS_CHAT_READINESS_TIMEOUT`
(default `2s`, positive and at most `2s`) bounds the response below the manifest's
three-second probe timeout. At most one underlying probe can remain in flight
when a Redis command ignores cancellation. The framework owns CORS for both
probe and chat routes.

Discovery-dependent orchestration initializes through a registered
`core.Runnable`. Shutdown cancels initialization, rejects late instances, drains
orchestrator/debug recordings, and releases owned clients. HTTP/runnable drain
timeouts report incomplete draining; they do not force active work to stop.
`TRUVAG3_HTTP_SHUTDOWN_TIMEOUT` also budgets owned recording drains. The manifest
allows 90 seconds for HTTP/runnable shutdown, recording drains and telemetry
flush; keep that budget aligned when overriding the shutdown settings.

Chat adapter metrics are `chat.requests.total` and `chat.request.duration_ms`,
labelled only by bounded `operation` and `status`. Declarations run before
telemetry initialization, and the owning HTTP/SSE adapter records each call once,
including early failure and failed final delivery. The source includes an OTLP
export fixture checking counter values and histogram observations.

### `GET /discover`

List available tools discovered by the orchestrator.

---

## Configuration

`TRUVAG3_DEVOPS_MODEL_REVIEW_SUMMARIES=true` opts this deployment into
model-written repository and dependency review reports. Each specialist's
latest verified report uses its own synthesis slot, and chat holds the answer
until validation completes. If a current check returns an unusable receipt or the required reports cannot fit, the live
request returns a reporting error and its verified results remain in the
execution record. The default uses the existing review renderer.

### Environment Variables

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `REDIS_URL` | Redis connection URL | - | Yes |
| `PORT` | HTTP server port | `8357` | Yes |
| `OPENAI_API_KEY` | OpenAI API key | - | Yes* |
| `ANTHROPIC_API_KEY` | Anthropic API key | - | Yes* |
| `GROQ_API_KEY` | Groq API key | - | Yes* |
| `APP_ENV` | Environment (development/staging/production) | `development` | No |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP endpoint for telemetry | - | No |
| `NAMESPACE` | Kubernetes namespace | `truvag3-examples` | No |
| `TRUVAG3_HITL_ENABLED` | Enable Human-in-the-Loop gates | `true` | No |
| `TRUVAG3_HITL_STEP_SENSITIVE_CAPABILITIES` | Comma-separated capability names that require approval | `rollout_restart,scale_deployment,delete_pod` | No |
| `TRUVAG3_HITL_DEFAULT_TIMEOUT` | How long to wait for a human decision | `5m` | No |
| `TRUVAG3_HITL_DEFAULT_ACTION` | What to do if the timer fires (`reject` / `approve`) | `reject` | No |
| `TRUVAG3_HITL_WEBHOOK_URL` | Internal webhook URL the controller calls when an interrupt fires | (derived from `PORT`) | No |
| `TRUVAG3_VECTOR_DB_URL` | Qdrant URL (enables long-term knowledge memory) | - | No |
| `TRUVAG3_EMBEDDING_BASE_URL` | Embedding endpoint (Ollama / OpenAI-compatible) | - | No |
| `TRUVAG3_LLM_DEBUG_ENABLED` | Enable LLM debug payload capture | `false` | No |
| `TRUVAG3_LLM_DEBUG_TTL` | TTL for successful debug records | `24h` | No |
| `TRUVAG3_LLM_DEBUG_ERROR_TTL` | TTL for error debug records | `168h` | No |
| `TRUVAG3_SKILLS_ENABLED` | Enable the framework skill runtime | `true` in this example | No |
| `TRUVAG3_SKILL_BINDINGS_JSON` | Complete replacement for the code binding list | (code bindings) | No |
| `TRUVAG3_REDIS_NAMESPACE` | Deployment namespace shared by all versioned Redis/Valkey subspaces | `default` | No |

*At least one AI provider key is required.

### Delegation timeouts

The agent keeps execution timeouts resolved by the framework from `.env` and
framework defaults. The supplied `.env.example` sets:

| Setting | Example value | Meaning |
| --- | --- | --- |
| `TRUVAG3_AI_TIMEOUT` | `5m` | AI-provider request timeout resolved by both chain and fallback client constructors |
| `TRUVAG3_ORCHESTRATION_TIMEOUT` | `20m` | Base outbound HTTP timeout, not an overall task deadline |
| `TRUVAG3_EXECUTION_STEP_TIMEOUT` | `14m` | Execution allowance added to the HITL allowance for delegated orchestrator calls |
| `TRUVAG3_HITL_DEFAULT_TIMEOUT` | `5m` | Approval allowance; also contributes to the delegated call deadline |
| `TRUVAG3_ITERATIVE_PHASE_TIMEOUT` | `21m` | Phase budget covering selection/planning and execution |
| `TRUVAG3_HTTP_WRITE_TIMEOUT` | `23m` | Server response-write budget |

With these settings:

| Boundary | Time available |
| --- | --- |
| Delegated orchestrator call | Up to **19 minutes**: `14m` execution + `5m` approval allowance |
| Planning before a full delegated call | Two minutes within the 21-minute phase; slower planning reduces execution time |
| Ordinary tool call | Shared HTTP timeout and the enclosing request deadline |
| Full server response | Write budget shared by all phases and response work |

An earlier caller deadline takes precedence. A socket write timeout does not
make execution durable or prove that remote changes were undone.

After a timeout-only configuration edit, use `./setup.sh rollout`. A code change
requires `./setup.sh rebuild`. Check the agent's `Orchestrator initialized
successfully` startup log (`operation=initialize_orchestrator`) for the resolved
`outbound_http_timeout`, `step_timeout`, `phase_timeout` and
`hitl_default_timeout` before retrying long work. Size the child agent's limits
and any ingress/client deadlines alongside these values; a timeout is not proof
that the downstream service is unhealthy.

If the connection closes unexpectedly, check whether the container restarted.
The [deployment](k8-deployment.yaml) limits each DevOps Chat container to
`400m` CPU and `512Mi` memory. Increasing a timeout cannot prevent a restart
caused by exceeding the memory limit.

### Agent Skills

The agent code explicitly binds five reusable packages:

- `devops/kubernetes-safety` — `always` and required; reinforces evidence-first
  Kubernetes investigation and preserves HITL authority for mutations.
- `devops/observability-investigation` — `auto`; adds log, trace, and metric
  correlation guidance only when the request needs it.
- `devops/infrastructure-change-documentation` — `auto`; produce concise
  change records and include links returned by incident systems.
- `security/dependency-vulnerability-report` — `auto`; guides vulnerability
  reports through the independent `dependency-review-agent` for repositories,
  manifests and revision comparisons. Named package/version queries can use
  `dependency-advisory-tool` directly. Combined repository requests invoke both
  security and dependency specialists; each owns its progress and coverage.
  Chat renders only the latest cumulative report per scan and retains the owning
  capability for continuation.
- `code-review/pull-request-review` — `auto`; guides pull request reviews and
  posts one grouped review only when the request asks to post. Needs
  [`github-repository-tool`](../github-repository-tool/)
  with `allow_pr_review` set on the profile. An explicit request to post invokes
  the reviewer under repository policy without an additional PR approval gate.

`setup.sh deploy`, `rebuild`, and `rollout` discover, validate, and
conditionally publish the JSON packages under
`skills/packages/<namespace>/<name>.json` through
`http://registry.localhost/api/v1/skills` before restarting the agent. This
automatic step is best-effort: an unavailable API or invalid package produces
a warning, but deployment continues. Existing content is updated with its
current ETag, so repeated setup runs are safe.
The same reconciliation is part of `full-deploy`, so an empty registry in a
new Kind cluster is rebuilt from the Git-authored packages.

To inspect or reconcile skills without building an image or restarting the
agent:

```bash
./setup.sh skills-check  # Read-only comparison with Git
./setup.sh skills-sync   # Create/update packages, then verify them
```

`skills-sync` skips unchanged content and publishes changes as a new immutable
version. It never clears the shared skill store.

| Setting | Purpose |
| --- | --- |
| `TRUVAG3_SKILLS_API_URL` | Setup-only override for the full management API URL ending in `/api/v1/skills` |
| `TRUVAG3_SKIP_SKILLS_SYNC=true` | Skip automatic deployment sync when the setup host cannot reach the API |
| `TRUVAG3_SKILL_BINDINGS_JSON` | Replace the complete default binding list; does not merge per replica |

Explicit `skills-sync` and `skills-check` commands remain strict. They return a
non-zero exit status on failure or drift, even when automatic sync is skipped.

Every request performs one batched binding resolution and pins exact versions.
Later phases re-evaluate activation/resource relevance but never switch the
pinned revision. Skills add guidance only: they do not grant a Kubernetes
capability or bypass plan/step approval. Inspect management state and body-free
execution evidence in the Registry Viewer **Skills** views.

### .env File

Copy `.env.example` to `.env` and configure your settings:

```bash
cp .env.example .env
```

The `.env.example` file contains comprehensive documentation for all options including:

- **AI Provider Keys** - Supports auto-detected provider-chain failover (OpenAI → Anthropic → OpenRouter → Gemini → Groq, then remaining configured compatible providers)
- **Model Aliases** - Override default/smart/fast model mappings per provider
- **Orchestration Settings** - Mode, capability matching thresholds
- **HITL Settings** - Sensitive capability list, timeouts, default action
- **Shared Memory** - Vector DB + embedding endpoint for Phase 2 knowledge retention
- **Telemetry Configuration** - Environment profiles and OTLP endpoints

Set a provider key in `.env`. Uncomment its entry if needed.

### OpenAI-Compatible Providers

Use a registered provider's dedicated credentials when available. For a custom
OpenAI-compatible gateway, set its URL and use model IDs that it serves. These
examples use the `default`, `smart`, and `fast` aliases across different phases.
Replace the corresponding assignments in your `.env`.

**Option 1: Configure an OpenAI-compatible endpoint**

```bash
# Example for a custom OpenAI-compatible endpoint
OPENAI_API_KEY=your-endpoint-key
OPENAI_BASE_URL=https://gateway.example.com/v1
TRUVAG3_OPENAI_MODEL_DEFAULT=your-gateway-model-id
TRUVAG3_OPENAI_MODEL_SMART=your-gateway-model-id
TRUVAG3_OPENAI_MODEL_FAST=your-gateway-model-id
```

**Option 2: Use dedicated environment variables**

```bash
# OpenRouter
OPENROUTER_API_KEY=your-key

# xAI (Grok)
XAI_API_KEY=your-key

# Together AI
TOGETHER_API_KEY=your-key

# Qwen (Alibaba)
QWEN_API_KEY=your-key

# Ollama auto-detection requires a loopback server. In Kind, localhost is the agent pod.
OLLAMA_BASE_URL=http://localhost:11434/v1
```

See `.env.example` for complete documentation of all supported providers.

---

## Human-in-the-Loop (HITL)

### Framework-owned resume

All resume routes use `orchestration.ResumeCoordinator`. The application
supplies its processing adapter; it no longer loads a checkpoint, builds a
resume context, or writes `completed` itself.

The coordinator claims durable approval, restores the saved plan/results/
parameters/skills, renews ownership during execution, and saves the real
terminal result. Concurrent ownership is a 409 `resume_in_progress`; ownership
lost after work started is the distinct `resume_claim_lost`.
Inspect execution evidence before retrying either an ambiguous failure or a
disconnected stream.

Only approve/reject/abort are supported by the default command endpoint.
Edit/skip/retry/respond return 400 `unsupported_command` before state changes.
The public checkpoint includes parent/successor navigation, not internal
attempt IDs, lease deadlines, reservations, or process owners. Application
payloads are preserved.

A second interruption saves the parent as `continued` before announcing its
successor. Final success requires a successful terminal execution **and**
successful checkpoint finalization. Synthesis or required-hook failure prevents
successful execution completion even when earlier tool steps succeeded. A late
SSE delivery failure after durable finalization is an application transport
failure; it leaves the checkpoint completed and does not authorize replay.

In this example's own `.env`:

```bash
TRUVAG3_HITL_RESUME_CLAIM_LEASE=30s
TRUVAG3_HITL_RESUME_CLEANUP_TIMEOUT=5s
```

The explicit startup loader reads these values. The lease accepts 3s–24h;
cleanup must be positive, ≤1m, and ≤lease/3. They are separate from the human
approval timeout and checkpoint storage TTL. Renewal does not extend retention.
Use `./setup.sh rollout` for configuration changes and `./setup.sh rebuild`
for source changes.

Streaming resume uses a request-local executor. Progress remains live, but
`done` and checkpoint events wait for durable finalization. A 200 SSE
handshake or a `finish` event is not completion. Before streaming starts,
errors use coded JSON; afterward they are error events with
`retryable: false`. HTTP/SSE disconnects cancel active work; bounded cleanup
can still save the outcome after execution settles.

### Approval behavior

This agent is HITL-enabled by default. Any plan step whose capability matches `TRUVAG3_HITL_STEP_SENSITIVE_CAPABILITIES` is intercepted before execution; the orchestrator emits a `checkpoint` SSE event, persists the checkpoint in the versioned DB 0 HITL subspace, and waits for a decision via the HITL endpoints.

### Default Sensitive Capabilities

| Capability | Why it's gated |
|------------|----------------|
| `rollout_restart` | Causes pod churn — capacity dips while new pods come up |
| `scale_deployment` | Resource impact, possible service degradation if scaled down |
| `delete_pod` | Forces eviction, can trigger cascading restarts |

> **Heads-up:** `kubectl_command` (raw `kubectl` execution via devops-tool) has the broadest blast radius of any capability the agent can call, but is **not** in the default list. If you're running this against a real cluster, consider adding it to `TRUVAG3_HITL_STEP_SENSITIVE_CAPABILITIES` so arbitrary `kubectl` commands require human approval.

Adjust the list via `TRUVAG3_HITL_STEP_SENSITIVE_CAPABILITIES` (comma-separated, no spaces). Set `TRUVAG3_HITL_ENABLED=false` to disable HITL entirely.

### Approval Flow

1. Plan reaches a sensitive step → orchestrator returns `ErrInterrupted`
2. SSE callback emits a `checkpoint` event with the `checkpoint_id`, the step about to run, and resolved parameters
3. Operator opens the HITL Console (`http://chat.localhost/hitl.html`), reviews the step, and clicks **Approve** or **Reject**
4. The decision is posted to `/hitl/command`; if approved, the UI calls `/hitl/resume/{id}` and the rest of the plan streams back in the same SSE channel
5. If no decision arrives within `TRUVAG3_HITL_DEFAULT_TIMEOUT`, the checkpoint expires and the configured `TRUVAG3_HITL_DEFAULT_ACTION` is applied

Checkpoints carry `original_request_id` and `original_trace_id` so a multi-gate plan stitches together cleanly in Jaeger.

---

## Shared Agent Memory

The agent participates in a cross-agent memory system that's useful for incident workflows:

| Layer | Backend | What it stores |
|-------|---------|----------------|
| **Episodic events** | Redis/Valkey DB 0 versioned memory/domain keys | Every significant action (rollout, scaling, JIRA ticket creation, Slack notification) is recorded with the entity it touched |
| **Coordination signals** | Redis/Valkey DB 0 cluster-tagged memory/domain keys | Real-time "currently investigating X" signals so two agents don't duplicate work |
| **Activity digest cache** | Redis/Valkey DB 0 versioned memory/domain digest key | Short-TTL summary of recent activity per entity |
| **Long-term knowledge** (Phase 2) | Qdrant + embeddings | Curated lessons extracted by the Reflection Job — failure patterns, runbooks, post-incident notes |

The agent runs with `domain = "infrastructure"` (set in `main.go`), so its memory keys live under `truvag3:v1:<deployment>:memory:infrastructure:*` in the same Redis/Valkey DB 0 used for service discovery.

Phase 1 (episodic + coordination) is always on when Redis is configured. Phase 2 (knowledge search and the Reflection Job) activates automatically when both `TRUVAG3_VECTOR_DB_URL` and `TRUVAG3_EMBEDDING_BASE_URL` are set in `.env`.

Memory hooks inject relevant prior events into the prompt as `<agent_memory>` so the planner doesn't recreate a JIRA ticket that already exists for the same pod. See [agentic-memory-tool](../agentic-memory-tool/README.md) for a tool view of the same data.

---

## Session Management

### Clarification and delivery outcomes

When the framework ends this turn with an input request, `/query` JSON and the
streaming `done` event include optional `clarification` with `question`,
`missing_fields` and `partial_progress`. Assistant history retains the same
object in metadata; the DevOps Chat UI shows expandable **Input requested**
details both live and after a reload. The synthesized answer remains readable
for text-only callers.

This ends the current invocation. A reply starts a new invocation through the
normal conversation flow; there is no HITL checkpoint or automatic resume. A
delegated child's question becomes a root question only if the parent planner
chooses that outcome within its existing planning and budget rules. Existing
failed-execution acceptance guards remain; this example does not deliver every
mixed failed-step/clarification outcome as successful HTTP/SSE completion.

If writing or flushing the final SSE event fails, the handler records an
application delivery failure with the execution request ID and failure metrics.
The framework's completed record stays completed, and generated assistant
history is retained with `delivery_status: "failed"`. Reload labels that content
as generated with failed live delivery. It is not proof that the original
browser received the response; the handler does not automatically rerun work.

HITL resume retains its durable terminal boundary: usage, finish and done frames
are buffered until the resume coordinator finalizes the checkpoint. Delivery
failure after that point is reported by the HTTP adapter and leaves the
checkpoint completed, so a second resume cannot repeat the approved work.

### Session storage

Sessions are stored in the versioned sessions subspace of Redis/Valkey DB 0 with the following characteristics:

| Property | Value |
|----------|-------|
| **TTL** | 48 hours of inactivity |
| **Max Messages** | 50 per session (sliding window) |
| **Storage** | Redis/Valkey DB 0 (`truvag3:v1:<deployment>:sessions:*`) |
| **Multi-pod Support** | Yes (shared Redis) |

### Session Flow

1. Client sends first message without `session_id`
2. Server creates session, stores in Redis, returns `session_id` via SSE
3. Client includes `session_id` in subsequent requests
4. Server retrieves history from Redis for conversation context
5. Session expires after 48 hours of inactivity (longer than travel-chat-agent's 30 minutes — DevOps investigations span hours or days, often paused for HITL approval)

---

## Telemetry

The agent includes comprehensive observability:

### Tracing (Jaeger)

- All requests traced with span events
- Tool execution timing
- HITL wait spans (`hitl.delegation.wait_started` → `hitl.delegation.wait_completed`)
- Error tracking and debugging
- Access at http://jaeger.localhost

### LLM Debug Payload Store

For debugging orchestration issues, enable the LLM Debug Store to capture complete prompts and responses (Jaeger truncates large payloads):

```bash
export TRUVAG3_LLM_DEBUG_ENABLED=true
```

This captures all LLM interactions at 6 recording sites (`plan_generation`, `correction`, `synthesis`, `synthesis_streaming`, `micro_resolution`, `semantic_retry`), plus background calls from the Reflection Job and Knowledge Extraction hooks. Records are stored in the versioned LLM-debug subspace of Redis/Valkey DB 0 with configurable TTL.

### Metrics (Prometheus/Grafana)

| Metric | Type | Description |
|--------|------|-------------|
| `chat.request.duration_ms` | Histogram | Request duration |
| `chat.requests` | Counter | Total requests |
| `chat.sessions.active` | Gauge | Active sessions |
| `chat.orchestration.tool_calls` | Counter | Tool calls by tool name |
| `devops_chat_agent.startup` | Counter | Startup events |

Access Grafana at http://grafana.localhost (admin/admin)

### Logging

Structured JSON logs with component attribution and trace context. Request-scoped logs include `trace.trace_id` and `trace.span_id` for distributed tracing:

```json
{
  "component": "agent/devops-chat-agent",
  "level": "INFO",
  "message": "Processing chat request",
  "operation": "process_chat",
  "service": "devops-chat-agent",
  "session_id": "f2fac72e-2691-4dd5-a57d-709582879663",
  "query_len": 62,
  "history_turns": 1,
  "timestamp": "2026-05-20T16:31:51Z",
  "trace.span_id": "0b319744acd226d5",
  "trace.trace_id": "445c352173a351de293d4d27416b0eb2"
}
```

---

## Project Structure

```
devops-chat-agent/
├── main.go              # Entry point and initialization (memory + HITL wiring)
├── skills.go            # Skills registry construction
├── chat_agent.go        # Agent with orchestration integration + DevOps prompt
├── sse_handler.go       # SSE streaming handler
├── session.go           # Redis-backed session management
├── handlers.go          # HTTP handlers (health, session, discover, query)
├── handlers_hitl.go     # HITL resume / auto-resume SSE handlers
├── hitl_setup.go        # HITL infrastructure (checkpoint store, controller, policy)
├── go.mod               # Go module definition
├── Dockerfile           # Production container image
├── Dockerfile.workspace # Development container with local modules
├── k8-deployment.yaml   # Kubernetes deployment manifest
├── skills/
│   └── packages/devops/ # Git-authored DevOps skill packages
├── setup.sh             # Build and deployment script
└── README.md            # This file
```

---

## Troubleshooting

### Common Issues

**1. "REDIS_URL is required" error**

Ensure Redis is running and `REDIS_URL` is set:
```bash
# Check if Redis is running
kubectl get pods -n truvag3-examples -l app=redis

# Or for local development
redis-cli ping
```

**2. "Orchestrator is initializing" error**

The orchestrator needs time to discover tools. Wait a few seconds and retry, then confirm tools are discoverable:
```bash
curl -s http://devops-chat-agent.localhost/discover | jq .
```

**3. No tools discovered**

Ensure tools are registered with Redis:
```bash
kubectl exec -n truvag3-examples deploy/redis -- redis-cli -n 0 \
  SSCAN 'truvag3:v1:default:registry:{default:registry}:index:all' 0 COUNT 100
```

**4. Plan hangs without responding**

It's probably waiting on HITL approval. Check pending checkpoints:
```bash
curl -s http://devops-chat-agent.localhost/hitl/checkpoints | jq .
# Or open the console:
open http://chat.localhost/hitl.html
```

Then either approve via the UI or:
```bash
curl -X POST http://devops-chat-agent.localhost/hitl/command \
  -H "Content-Type: application/json" \
  -d '{"checkpoint_id":"<ID>","type":"approve"}'
```

**5. Ingress route not reachable**

Check the ingress controller is running and the ingress resource exists:
```bash
# Check ingress controller
kubectl get pods -n ingress-nginx

# Check ingress routes
kubectl get ingress -n truvag3-examples

# Verify *.localhost resolves
curl -v http://devops-chat-agent.localhost/health
```

### Useful Commands

```bash
# View agent logs (also the quickest way to verify the pod is up)
./setup.sh logs

# Check ingress routes
kubectl get ingress -n truvag3-examples

# Check one known session record
kubectl exec -n truvag3-examples deploy/redis -- redis-cli -n 0 \
  GET 'truvag3:v1:default:sessions:<session-id>'

# Check pending HITL checkpoints
kubectl exec -n truvag3-examples deploy/redis -- redis-cli -n 0 \
  SMEMBERS 'truvag3:v1:default:hitl:{default:hitl:devops-chat-agent}:pending'

# Inspect shared episodic memory through Registry Viewer's Memory tab
open http://registry.localhost

# Test the API
./setup.sh test

# Pick up new .env / ConfigMap changes (restart only — no rebuild)
./setup.sh rollout

# Rebuild image with --no-cache and redeploy (use for code changes)
./setup.sh rebuild

# Full cleanup
./setup.sh cleanup-all
```

---

## Related Examples

- [chat-ui](../chat-ui/) - Web frontend (DevOps view at `/devops.html`, HITL console at `/hitl.html`)
- [agent-with-human-approval](../agent-with-human-approval/) - Minimal HITL example
- [agent-with-orchestration](../agent-with-orchestration/) - Basic orchestration example
- [agent-with-telemetry](../agent-with-telemetry/) - Full observability example
- [travel-chat-agent](../travel-chat-agent/) - Sister agent for travel / general-utility queries
- [devops-tool](../devops-tool/) - `kubectl` operations
- [devops-observability-tool](../devops-observability-tool/) - Loki / Jaeger queries
- [prometheus-query-tool](../prometheus-query-tool/) - PromQL queries
- [jira-tool](../jira-tool/) - Ticket management
- [slack-tool](../slack-tool/) - Incident notifications
- [agentic-memory-tool](../agentic-memory-tool/) - Cross-agent memory access

For infrastructure setup details, see [k8-deployment/README.md](../k8-deployment/README.md).


### Streaming connection lifecycle

| Streaming event | Behavior |
| --- | --- |
| Connection established | Send a comment heartbeat, then another every 20 seconds during quiet work. These are not chat events. |
| Frame writes | Serialize writes so frames do not overlap. |
| Write or flush fails | Cancel the request. Cleanup stops and waits for the heartbeat worker. |
| Resumed approval completes | Keep final notifications until completion is saved durably. Failed delivery does not automatically permit the completed action to run again. |
| Validation or claim fails before streaming | Return the normal JSON HTTP error. |

Heartbeats do not extend execution deadlines or guarantee recovery from a blocked
network write.

### Dedicated PR reviewer

Standalone source security scans use the public capabilities of
`security-review-agent`. For example, ask “Scan src/your-file on main in
your-org/your-repository for security issues” or “Run a security scan on PR 12 in
your-org/your-repository.” Replace the target with one authorized by the
repository tool. Both return findings and coverage in chat.

General PR review and posting requests delegate to
[GitHub PR Review Agent](../github-pr-review-agent/README.md). Deploy the reviewer
and its required tools before using the review skill. Its
[end-to-end setup](../github-pr-review-agent/README.md#first-review-and-publication)
covers a first draft, publication and how to verify the result on GitHub.

| Request | Capability selected by DevOps |
| --- | --- |
| Draft a review | `review_pull_request` |
| Review and post | `review_and_comment_pull_request` |
| Post a saved draft | `publish_pull_request_review` |

Review and comment assessments finish in the same call or return an explicit
error. The skill does not submit or poll asynchronous tasks. Raw
`create_pull_request_review` is excluded from the planner so DevOps does not
rewrite comments from shortened source context.

Existing same-backend sequencing instructions remain in place. PR review and
posting add no HITL-sensitive capabilities; other configured DevOps approval
rules still apply.
