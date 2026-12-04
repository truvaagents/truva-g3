# PROMPT — Build a TruvaG3 Streaming Agent (step-by-step)

This is an authoring scaffold, not a runnable agent. Implement the domain-specific
Go files before building or deploying it. Each step below is a self-contained
prompt; review the result before moving to the next step.

## Authority and references

**[AGENT_DEVELOPMENT_GUIDE.md](../../docs/building/AGENT_DEVELOPMENT_GUIDE.md)
supersedes this prompt and reference-example code.** Follow the current guide's
patterns and the specialist guides it references. If an example or snippet is
stale or conflicts with those contracts, identify the exact location in `plan.md`,
follow the documented current pattern, and report the discrepancy. Never copy a
known stale pattern merely to match a reference.

Read the nearest `AGENTS.md`. In addition to the Agent Development Guide, consult:

- [Framework Design Principles](../../FRAMEWORK_DESIGN_PRINCIPLES.md) and affected
  `core/`, `ai/`, `orchestration/` and `telemetry/ARCHITECTURE.md` contracts.
- [Distributed Tracing Guide](../../docs/observability/DISTRIBUTED_TRACING_GUIDE.md),
  [Logging Guide](../../docs/observability/LOGGING_IMPLEMENTATION_GUIDE.md) and
  telemetry architecture for metrics, profiles, exporters and bounded labels.
- [Effective Prompts](../../docs/building/EFFECTIVE_PROMPTS_GUIDE.md),
  [Tool Schema Discovery](../../docs/building/TOOL_SCHEMA_DISCOVERY_GUIDE.md),
  [environment configuration](../../docs/reference/ENVIRONMENT_VARIABLES_GUIDE.md)
  and [limits](../../docs/reference/LIMITS_CHEATSHEET.md).
- [Agent Skills](../../docs/orchestration/AGENT_SKILLS_GUIDE.md) when adding skills;
  [HITL](../../docs/orchestration/HUMAN_IN_THE_LOOP_USER_GUIDE.md) and
  [async orchestration](../../docs/orchestration/ASYNC_ORCHESTRATION_GUIDE.md) when used.

Reference implementations have different responsibilities:

- `examples/travel-chat-agent/`: streaming adapter, sessions and chat UI protocol.
- `examples/agent-with-orchestration/`: managed discovery initialization,
  synchronized orchestrator access, cancellation and shutdown.
- `examples/devops-chat-agent/`: public agent-as-tool capability, structured
  clarification and approval/resume integration when those features are needed.

The generated example must be portable: no imports or runtime file reads from
sibling examples. The shared `examples/k8-deployment/` helper is the exception.
Keep the design, actual-code conformance review and verification evidence in
`plan.md`. Documentation changes require human sign-off before commit.

---

## Step 1 — Define the domain and tool dependencies

Replace `<DOMAIN>` before using this prompt.

```text
Step 1 of 12: define a streaming chat agent for <DOMAIN>.

Describe its user problem, conversation patterns, supported actions and limits.
Identify the tools/capabilities it must discover at runtime. Inspect the current
registry/discovery API when available; distinguish deployed tools from missing
ones. Missing tools need their own my-tool/PROMPT.md workflow and must be deployed
before live verification; fixtures can support independent offline work.

Decide whether other agents must invoke this agent. Keep chat/session/health
endpoints Internal:true. If delegation is needed, expose a small domain-specific
CapabilityOrchestrator interface with complete input/output contracts. One public
entry point is the usual starting point, not an unconditional framework limit.

Do not write Go code. Summarize scope, dependencies and open decisions for review.
```

---

## Step 2 — Write the implementation and verification plan

```text
Step 2 of 12: create plan.md in this example folder.

Record:
- Domain, user flows, tool/capability dependencies and offline fixtures.
- Public vs internal capabilities, paths, input/output/schema contracts.
- Session persistence, history bounds, TTL and explicit mapping to conversation_id.
- Separate meanings of request_id, original_request_id, parent_request_id,
  parent_step_id, trace_id and conversation_id. Queued jobs must retain validated
  caller/conversation identity and supported trace links across the queue.
- Native AIOrchestrator planning/execution/continuation/synthesis; provider/model
  selection, phase options, timeouts and context/output/history limits.
- Optional skills: package identities, bindings, activation/required policy,
  provider ownership and setup publication. Publishing grants no authority.
- Optional HITL/async behavior, approval scope, resume and uncertain effects.
- A consistent identity across BaseAgent, framework logger name, pod app label,
  explicitly initialized telemetry ServiceName and OTEL_SERVICE_NAME.
- Health vs readiness, resources, configuration/secret ownership and deployment.
- Metrics to declare and emit: request count, duration and failures/outcomes with
  bounded dimensions. IDs, user text and repository paths are not metric labels.
- A conformance ledger: document/section, actual code location, finding, resolution,
  offline check and live evidence. Plan approval is not implementation approval.

Define the exact SSE contract using the current guide and intended UI. The travel
adapter currently uses session {id}, status {step,message}, step
{step_id,tool,success,duration_ms}, chunk {text}, usage, finish and done containing
request_id/tools_used/total_duration_ms. Error events carry code/message/retryable.
Copy actual field names, not this list's shorthand, and preserve structured
clarification in final SSE/JSON/history. Checkpoint events apply only with HITL.
A terminal error, approval suspension and successful completion are distinct;
'done' is not automatically proof of business success or publication.

Record configuration requirements and the planned failure/cancellation/lineage
checks. Review the plan before implementing.
```

---

## Step 3 — Read the governing guide and its dependencies

```text
Step 3 of 12: read AGENT_DEVELOPMENT_GUIDE.md end-to-end for the streaming path.
Read the applicable specialist documents listed in this prompt and follow the
nearest AGENTS.md. The Agent Development Guide supersedes this prompt.

Summarize the concrete patterns from §§4–7 (struct, orchestrator, capabilities,
handlers), §§8–9 (SSE/sessions), §10 (managed lifecycle), §11 (deployment/skills),
§§12–14 (logging/tracing/metrics/testing), and §15 when approval is needed.

Identify conflicting or stale snippets explicitly. The managed Runnable lifecycle,
validated correlation, bounded metrics and current specialist contracts take
precedence over older illustrative snippets. Record remaining ambiguities rather
than silently copying them. Do not write code yet.
```

---

## Step 4 — Study the applicable reference patterns

```text
Step 4 of 12: study travel-chat-agent main/agent/SSE/session/handler files,
setup.sh, manifests, Dockerfiles, .env.example and README.
Also study agent-with-orchestration's managed initializer, synchronized getter,
stop guard and shutdown order. If delegated or HITL-enabled, study the relevant
DevOps capabilities and approval/resume delivery code by symbol, not line number.

Map each planned file and feature to its guide section and reference symbol.
Call out stale reference behavior: do not copy an unjoined discovery goroutine,
context.Background for managed startup, or session/request IDs as metric labels.
Explain domain-specific replacements. Do not add cross-example dependencies.
```

---

## Step 5 — Implement the agent and lifecycle

```text
Step 5 of 12: implement main.go, the agent, SSE adapter, sessions and handlers.
Use the deployment skeleton here and rename my-streaming-agent consistently.
Keep placeholder port 8391 until Step 10. Select matching framework module pins
from the current working reference, generate go.sum with go mod tidy, and verify
both release and local-source builds; do not bake local replace paths into the
portable release module.

Follow the guide's actual lifecycle and framework interfaces:
- Embed BaseAgent and create the AI chain/provider through framework factories.
  Import the intended provider adapters. Native AIOrchestrator owns planning,
  tool execution, continuation and synthesis; it must actually invoke the AI
  client and runtime-discovered capabilities.
- Initialize in order: component type -> telemetry -> agent/AI -> framework and
  configured logger -> owned runtime backends -> registered Runnable -> Run(ctx).
  Set the telemetry config's ServiceName and collector endpoint explicitly, call
  telemetry.Initialize and telemetry.EnableFrameworkIntegration, then construct AI.
  Set config.Name to the canonical agent name, enable config.MetricsEnabled and
  config.EnableTelemetry, and inject the configured
  logger/telemetry into AI/orchestration/backends. Propagate configuration failures.
- The Runnable waits cancellably for GetDiscovery(), follows the configured retry
  interval and starts the orchestrator with its lifecycle context. Publish only a
  successfully started instance through a mutex-protected accessor. Guard against
  late initialization after shutdown. Return 503 for execution/readiness while
  unavailable; keep liveness available.
- After Framework.Run drains HTTP and Runnables, stop the orchestrator and close
  application-owned clients/backends. Flush telemetry with a bounded context.
  Meaningful background jobs use Runnable, not unmanaged startup goroutines.
- Use ResolveOrchestratorConfig with strict environment resolution and
  CreateResolvedOrchestrator. Compose enabled execution/LLM debug storage through
  provider-neutral backends (the included redisprovider.NewDefaultBackends plus
  WireOrchestratorBackends, or a custom provider), retaining client ownership.
  Resolve typed configuration through supported interfaces. Keep numeric tuning
  in documented environment settings; use PromptConfig for identity/universal
  behavior and explicitly bound skills for reusable procedures.
- Use WithCORSDefaults for the local browser example and explicit tracing
  middleware. Reuse traced HTTP clients with bounded transport/timeouts; close
  idle connections. Do not replace framework headers or cancellation contexts.
- Map a validated application session to conversation_id intentionally. Pass
  r.Context() to managed orchestration, preserving IncomingCall. A child creates
  its own request ID and retains parent/step/root facts. If adding a queue, retain
  validated identity and trace links and clear stale worker context on restore.
  Do not invent parent edges from shared trace/root IDs. Use supported HITL
  coordinator/BuildResumeContext lifecycle if implementing approval/resume.
- Implement application-owned `GET /live` and `GET /ready` before deploying.
  Keep liveness process-only. Check required dependencies for the role within
  a response budget shorter than the manifest timeout. See
  [the development guide](../../docs/building/AGENT_DEVELOPMENT_GUIDE.md#health-and-readiness-handlers-both-agent-types).
- Register chat/session/health/readiness endpoints Internal:true. Public domain
  orchestration capabilities use CapabilityOrchestrator and complete schemas.
  Exclude the agent's own public capabilities from its investigation catalog so
  public delegation remains available to peers without recursive self-calls.
- Declare metrics in package init before telemetry.Initialize. Use counter names
  ending in .total or _total with the current name-routed emitter, and verify
  their exported instrument types. Record bounded request outcomes and
  durations, including failures, exactly once at their owning boundary. Keep
  request/session/conversation/trace/user IDs and raw errors out of labels.
- Use context-aware structured logging in handlers and jobs. Emit operation,
  duration_ms and truthful status/error_type; put IDs in logs/spans, not metrics.
  Normal logs must not contain credentials or whole source/conversation bodies.
- The SSE adapter validates before writing 200, handles Flusher/write/flush errors,
  cancels downstream work on disconnect, joins heartbeats and preserves framework
  clarification/outcome evidence. Delivery failure must not be reported as success.
- For skills, author complete skills/packages/<namespace>/<name>.json packages,
  bind them explicitly, inject a provider-neutral registry and own its clients.
  Use the setup helpers already wired here; replicas do not publish at startup.

Run goimports and applicable example build/vet/test/lint/vulnerability checks.
Use GOWORK=off for the portable build. For local-source verification, use an
explicit temporary workspace containing this generated module and required
framework modules; do not assume the repository workspace includes a new agent.
Record exact commands/results and unresolved gates in plan.md. Do not deploy.
```

---

## Step 6 — Review actual code against the Agent Development Guide

```text
Step 6 of 12: audit the actual changed code, not only plan.md, against every
applicable Agent Development Guide section and affected ARCHITECTURE.md files.
Check lifecycle, native orchestration, configured dependency injection, schema,
SSE delivery/cancellation, session/conversation identity, logging, metrics,
configuration/limits, skills and optional approval/async contracts.

For each item record document/section, code location, finding and fix/evidence.
Report stale guidance or example discrepancies. Resolve violations before live
deployment. A successful compile alone is not conformance evidence.
```

---

## Step 7 — Vet capability and schema contracts

```text
Step 7 of 12: apply TOOL_SCHEMA_DISCOVERY_GUIDE.md.
Verify runtime-discovered tool descriptions, field hints and typed response paths
used by the agent. Keep schema/executor validation rather than inventing fields
or treating synthesized text as a write receipt.

For each public agent capability, verify its concise Description/Summary,
complete InputSummary and OutputSummary and resolvable JSON Schema. Automatic
schema generation is supported; a custom SchemaEndpoint is not mandatory.
If there is no public capability, record that the public-interface audit does
not apply; tool consumption and internal HTTP validation still apply.
```

---

## Step 8 — Vet distributed tracing and execution identity

```text
Step 8 of 12: apply DISTRIBUTED_TRACING_GUIDE.md and telemetry architecture.
Verify explicit server tracing middleware, traced outbound transports, injected
AI/orchestrator telemetry and complete span lifetimes. Exclude routine probes.
Use guide-defined request/step/phase/parent/root fields and structured error events.
SSE spans last through actual delivery; cancellation propagates to tool/model work.

Verify same-session turns share the intentionally mapped conversation ID while
managed requests retain their own IDs. Test delegated parent/step/root identity;
when queue/HITL is used, test the supported restoration path. Sync calls propagate
W3C trace context; async/resumed work may have separate linked traces. Do not force
one trace ID across those boundaries or fabricate lineage.

Use appropriate offline recording/fixture checks now. Live Jaeger and Registry
Viewer verification belongs to Step 12, after code review and port allocation.
```

---

## Step 9 — Vet logging, metrics and stored debug evidence

```text
Step 9 of 12: apply LOGGING_IMPLEMENTATION_GUIDE.md and telemetry architecture.
Check context-aware JSON logs, operation/status/duration/error_type conventions,
configured component loggers, severity, success/failure coverage and safe payload
handling. Loki service_name derives from the pod app label; align it with the
framework/telemetry identity. Do not assume metric/trace exporters sanitize data.

Verify declared request/duration/failure metrics are emitted, carry units and
bounded dimensions, and do not double-count native framework measurements as
application success. Never attach session/request/trace/conversation IDs, raw
errors or user-controlled text as labels, even if an older example does so.
This example pushes telemetry over OTLP to the collector; Prometheus scraping
is disabled on the pod. Verify the collector-to-Prometheus path, not an assumed
/metrics endpoint.

Execution DAG storage and body-bearing LLM debug recording are distinct opt-ins.
Document and wire the configured backends, namespace, retention and cleanup.
Enabling telemetry is not proof that an execution/debug record was persisted.
Keep normal logs/spans body-free; LLM payload recording needs deliberate opt-in.
Record findings and fixes in plan.md before deployment.
```

---

## Step 10 — Allocate and align the service port

```text
Step 10 of 12: consult examples/README.md's current allocation table and choose
the next allocated port after the highest value. Add the new agent's row.
Replace placeholder 8391 consistently in setup.sh, both Dockerfiles, manifest,
.env.example and README. Align names, service target port and readiness path.

The scaffold uses ClusterIP plus *.localhost ingress. Do not invent a NodePort
or a registry column that does not exist. If NodePort is specifically required,
choose and validate a free value in Kubernetes' configured NodePort range.
Report the chosen port and any explicit exposure decision.
```

---

## Step 11 — Final conformance and failure-path review

```text
Step 11 of 12: compare actual implementation with the governing guide and the
applicable reference patterns. Resolve accidental differences and justify
intentional domain differences in plan.md. Guide contracts supersede copying a
reference file verbatim.

Close the conformance ledger for all affected architecture and specialist guides.
Include meaningful checks for initialization/unavailability, provider/tool errors,
SSE disconnect/write failure, shutdown/drain, schema, identity and configured
limits. Include skills, delegation, queues and HITL only when implemented.
Review source/debug fidelity and approval/write receipts wherever relevant.
Run the required checks appropriate to the changed modules and report any open
checks explicitly. Do not deploy until actual-code conformance has been reviewed.
```

---

## Step 12 — Deploy and verify the real behavior

```text
Step 12 of 12: verify the implemented agent through its setup.sh.

1. Use full-deploy only for a cold cluster; use deploy when cluster/infra already
   exist. Never hand-run container build, Kind image loading or kubectl apply.
   Confirm setup.sh help first. After changes use rollout for config only and
   rebuild for code/assets. Preserve unrelated workloads.
2. Check rollout, /live and /ready, registry identity, discovered dependencies
   and public capability schemas. Run ./setup.sh test for non-model smoke checks.
3. If skills are authored, run skills-sync then skills-check. Confirm runtime
   selection, exact revision/hash verification and projection in execution data.
4. Check CORS preflight for Content-Type, Accept and X-User-ID from chat.localhost;
   the effective allowed-header set must include them (it need not be '*').
5. Explicitly run a representative /chat/stream request with a real provider key
   and relevant deployed tools. Match the declared SSE fields with the intended
   UI; verify usage, terminal outcome, structured clarification when applicable,
   history reload and disconnect/error behavior. This is a paid/model test,
   separate from deployment and ./setup.sh test. Add chat UI integration explicitly
   if required; full-deploy here does not provision a domain-specific chat page.
6. Inspect actual Jaeger traces, declared metric deltas and correlated JSON logs.
   In Loki use {service_name="<agent-name>"}; IDs are log/span fields, not labels.
   Inspect actual exported metric names and collector routing rather than guessing
   /metrics availability or assuming telemetry configuration proves delivery.
7. With execution debug enabled, verify real managed execution/step/phase records
   in Registry Viewer. If delegated, verify parent/step/root metadata and Root/L1
   labels where ancestry is recorded. For same-session turns verify conversation
   grouping; for queue/HITL verify preserved identity and supported trace links.
   Missing historical evidence must stay explicit, not be backfilled by a UI guess.
8. With explicit LLM debug opt-in, inspect actual provider/model/options and exact
   recorded prompts/responses. Keep that payload surface separate from normal logs.
9. Record successful and failed checks, concrete request/trace/execution IDs and
   remaining limitations in plan.md. Fix defects and rerun only relevant checks.

A healthy pod, a synthesized answer or a transport 'done' event alone does not
prove tool success, complete coverage, publication or guide conformance.
```

---

## Done

Keep `plan.md` as the implementation, conformance and verification record.
Report the implemented behavior, checks performed, stale guidance encountered
and outstanding limitations. Do not automatically commit documentation.
