# `<AGENT NAME>` — a TruvaG3 Streaming Agent

> **Template scaffold.** This README is a placeholder. After your coding
> agent populates the agent from [`PROMPT.md`](PROMPT.md), replace this
> file with a real description. This directory has no application Go code yet;
> build/deploy commands refuse it until main.go is implemented. The
> [Agent Development Guide](../../docs/building/AGENT_DEVELOPMENT_GUIDE.md) governs
> implementation and supersedes prompt/reference directions. Use these as writing references:
>
> - Canonical streaming chat: [`examples/travel-chat-agent/README.md`](../travel-chat-agent/README.md)
> - Streaming + public capability (agent-as-tool): [`examples/devops-chat-agent/README.md`](../devops-chat-agent/README.md)

---

## What this agent does

`<one-paragraph description — what task does this chat agent help users
accomplish, and which tools does it orchestrate?>`

## Tools this agent orchestrates

| Tool | Purpose |
|------|---------|
| `<tool_1>` | `<what it provides>` |
| `<tool_2>` | `<what it provides>` |

## How to run

```bash
# 1. Configure an AI provider key (REQUIRED — agent will fail without one)
cp .env.example .env
# Edit .env, uncomment + fill ONE of OPENAI_API_KEY / ANTHROPIC_API_KEY / OPENROUTER_API_KEY / GROQ_API_KEY / GEMINI_API_KEY

# 2. After implementation: cold-start deployment (cluster + infra + agent)
./setup.sh full-deploy
# Or, if cluster + infra are already up:
# ./setup.sh deploy

# 3. Verify read-only behavior; run model/SSE validation explicitly per PROMPT.md.
./setup.sh test
# Add/deploy your chat UI page/card separately when needed.
```

## Endpoints

| Endpoint | Purpose |
|----------|---------|
| `POST /chat/session` | Create a new chat session |
| `POST /chat/stream` | SSE streaming chat |
| `GET /health` | Liveness probe |
| `GET /ready` | Discovery/orchestrator readiness |
| `GET /api/capabilities` | Capability discovery |

## Required reading for contributors

- [`docs/building/AGENT_DEVELOPMENT_GUIDE.md`](../../docs/building/AGENT_DEVELOPMENT_GUIDE.md) (esp. §5 Streaming Agent, §8 SSE Streaming, §9 Session Management)
- [`docs/building/TOOL_SCHEMA_DISCOVERY_GUIDE.md`](../../docs/building/TOOL_SCHEMA_DISCOVERY_GUIDE.md) (only if exposing a public capability for other agents to call)
- [`docs/observability/DISTRIBUTED_TRACING_GUIDE.md`](../../docs/observability/DISTRIBUTED_TRACING_GUIDE.md)
- [`docs/observability/LOGGING_IMPLEMENTATION_GUIDE.md`](../../docs/observability/LOGGING_IMPLEMENTATION_GUIDE.md)

## Scaffold observability and lifecycle contract

The guide's managed Runnable waits for discovery and owns cancellable orchestrator
startup; HTTP/runnable drain precedes backend/client closure and telemetry flush.
Use native AIOrchestrator, configured logger/telemetry, traced HTTP and explicit
session/conversation/delegation identity. Preserve these identities through queues
and use the supported resume contract when adding HITL.

Declare bounded request/outcome and duration metrics. Identifiers belong in
logs/spans, not metric labels. The pod exports over OTLP to the collector;
Prometheus scraping is disabled. `/health` remains live while `/ready` waits for
usable orchestration. Match pod app, logger service and initialized SDK identity.

Execution DAG and LLM debug stores are separate from telemetry. The env template
enables execution records for local inspection; full model payload capture is
opt-in. Inject/own the enabled storage dependencies and verify actual records,
metrics, logs and traces after implementation. Environment flags alone do not
prove observability works.

Setup prepares optional agent-owned skill packages on full-deploy/deploy/rebuild/
rollout. `./setup.sh skills-sync` and `skills-check` provide strict reconciliation;
no package directory is a no-op. Bind each package explicitly at runtime.
`./setup.sh test` checks health/readiness/catalog/CORS and makes no model calls.

The scaffold does not yet have a runnable agent or runtime observability evidence.
Keep an implementation and validation record while building the generated agent.

Offline scaffold checks (no provider or cluster access):

```bash
python3 tests/setup_test.py
bash -n setup.sh
```
