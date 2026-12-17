# TruvaG3 AI Module Architecture

**Version**: 1.30
**Module**: `github.com/truvaagents/truva-g3/ai`
**Purpose**: Production-grade AI provider abstraction with multi-provider support
**Audience**: Framework developers, application developers, operations teams

---

## Table of Contents

1. [Architecture Overview](#architecture-overview)
2. [Design Philosophy](#design-philosophy)
3. [Module Dependencies](#module-dependencies)
4. [Provider Registry System](#provider-registry-system)
5. [Provider Implementation Pattern](#provider-implementation-pattern)
6. [Chain Client (Failover)](#chain-client-failover)
7. [AI Agent and AI Tool](#ai-agent-and-ai-tool)
8. [Logging and Telemetry](#logging-and-telemetry)
9. [Configuration System](#configuration-system)
10. [Integration Patterns](#integration-patterns)
11. [Common Pitfalls](#common-pitfalls)
12. [Troubleshooting Guide](#troubleshooting-guide)

---

## Architecture Overview

### System Context

```
┌─────────────────────────────────────────────────────────────┐
│ Application Layer                                            │
│                                                             │
│  client, _ := ai.NewClient(ai.WithProvider("openai"))      │
│  response, _ := client.GenerateResponse(ctx, prompt, opts)  │
└─────────────────────────────────────────────────────────────┘
                         │
                         │ Uses factory pattern
                         ↓
┌─────────────────────────────────────────────────────────────┐
│ AI Module (github.com/truvaagents/truva-g3/ai)                 │
│                                                             │
│  ┌─────────────┐    ┌──────────────┐    ┌──────────────┐  │
│  │  Registry   │───>│ ProviderFactory│───>│ AIClient    │  │
│  │  (Global)   │    │ (Per Provider)│    │ (Per Call)  │  │
│  └─────────────┘    └──────────────┘    └──────────────┘  │
│         │                                                   │
│         │ Import-time registration via init()              │
└─────────────────────────────────────────────────────────────┘
                         │
                         │ Implements core.AIClient
                         ↓
┌─────────────────────────────────────────────────────────────┐
│ Provider Clients                                            │
│                                                             │
│  ┌──────────┐  ┌──────────┐  ┌──────────┐  ┌──────────┐  │
│  │ OpenAI   │  │Anthropic │  │  Gemini  │  │ Bedrock  │  │
│  │ Client   │  │  Client  │  │  Client  │  │  Client  │  │
│  └──────────┘  └──────────┘  └──────────┘  └──────────┘  │
│         │            │            │            │           │
│         └────────────┴────────────┴────────────┘           │
│                              │                             │
│                    All embed BaseClient                    │
└─────────────────────────────────────────────────────────────┘
                         │
                         │ HTTPS API calls
                         ↓
┌─────────────────────────────────────────────────────────────┐
│ External AI APIs                                            │
│                                                             │
│  OpenAI, Anthropic, Google Gemini, AWS Bedrock, etc.       │
└─────────────────────────────────────────────────────────────┘
```

### Key Components

| Component | Responsibility | Location |
|-----------|----------------|----------|
| `ProviderRegistry` | Global registry of provider factories | `registry.go` |
| `ProviderFactory` | Interface for provider creation | `registry.go` |
| `AIConfig` | Configuration options for clients | `provider.go` |
| `BaseClient` | Shared functionality (retry, logging) | `providers/base.go` |
| `ChainClient` | Multi-provider failover | `chain_client.go` |
| `circuitBreakerAIClient` | Application-injected, per-provider dependency-health protection | `circuit_breaker_client.go` |
| `requestpolicy.Engine` | Deterministic provider-request policy evaluation | `requestpolicy/` |
| `openaiwire.Codec` | Reusable OpenAI-compatible request/response translation | `providerkit/openaiwire/` |
| `AIAgent` | Agent with AI + discovery capabilities | `ai_agent.go` |
| `AITool` | Tool with AI capabilities (no discovery) | `ai_tool.go` |

### OpenAI Fast and Ultrafast Processing

The native adapter selects the wire surface before route resolution. Request
policy sees that surface and uses its native body paths.

```text
Precedence (highest first):
per-call legacy service_tier → client extra → TRUVAG3_OPENAI_SERVICE_TIER
                                  ↓
                    choose surface before routing
                      ├─ Standard/Fast → Chat Completions
                      └─ Ultrafast     → HTTP Responses
                                  ↓
                    resolve route → apply policy → validate → send
```

**Routing and construction rules**

| Contract | Enforcement |
|---|---|
| Ultrafast model set | GPT-6.2 Sol/Astra, GPT-6.1 Sol, GPT-6 Astra |
| Codec selection | Explicit `openaiwire.Config.ResponsesAPI`; Chat Completions codecs may use their own surface version for cache identity |
| Policy tier changes | Cannot cross the selected API-surface boundary |
| GPT-6.3 Astra | Uses Chat Completions for Standard and Fast. Rejects Flex and Ultrafast. |
| GPT-6.2 | Rejects Flex and `message.output_text.logprobs` in the final Responses `include` list |
| Factory validation | Invalid client tier/effort vocabulary returns `core.ErrInvalidConfiguration`, including chain construction |
| Environment defaults | Effort and tier are read once at construction; blank values inherit provider defaults |
| Explicit empty effort | `WithReasoningEffort("")` or `WithChainReasoningEffort("")` selects the model default |
| Final validation | Checks the effective combination after model and alias resolution |
| Compatible endpoint auto-detection | The selected provider alias owns model selection and defaults |
| Explicit base URL without alias | Retains the native OpenAI contract |

**Responses request mapping**

The profile is stateless and shares the native Chat Completions credentials,
replay rules, and SSE event limit. For example, a JSON request maps to these
body fields (excerpt):

```json
{
  "store": false,
  "input": [{"role": "developer", "content": "Return the requested JSON object."}],
  "text": {"format": {"type": "json_object"}},
  "max_output_tokens": 4000
}
```

System guidance becomes the leading developer message. The request report
records the effective `max_output_tokens` budget.

| Response content | Framework behavior |
|---|---|
| Final assistant text or refusal | Preserve in `Content` |
| Published reasoning summary | Preserve separately in `ReasoningContent` |
| Assistant message marked `commentary` | Exclude from the answer |
| Provider-reported tier | Populate `AIResponse.ServiceTier`, success log, and span |
| Exhausted output budget | Report `FinishReason=max_output_tokens` |

**Streaming invariants**

- Emit known final text in message order. When phase is unknown, wait for a
  completed item with an explicit phase or the terminal response.
- Use complete snapshots to recover missing suffixes. Reconcile reasoning
  summaries by output index and summary part, including pre-terminal snapshots.
- If a snapshot contradicts delivered text, preserve the partial answer and
  return `core.ErrStreamPartiallyCompleted`.
- Delivery on either answer or reasoning channel prevents retry and failover.

**Cache identity and scope**

The fingerprint includes the surface, effective requested tier, supported
effort, and output format. Plain text and JSON objects have distinct identities
on both native OpenAI surfaces. Native schema extras bypass AI-output caching;
versioned schema policy uses its policy version.

Tool-call lifecycles, multimodal input, background jobs, and provider-managed
conversations require a broader request/result contract. See the
[configuration examples](../docs/building/AI_PROVIDERS_SETUP_GUIDE.md#openai-fast-and-ultrafast-processing).

### Explicit OpenAI-Wire Token Budgets

The native OpenAI adapter recognizes GPT-6.3 Astra, GPT-6.2 Sol and Astra,
and GPT-6.1 Terra, including variants with a hyphenated suffix. Only the
exact IDs in the [model budget table](providers/openai/output_budget.go)
receive the 128,000-token ceiling. All four models use reasoning by default.
Of these four, only GPT-6.1 Terra accepts `reasoning_effort=none`.

Every `openaiwire.RequestProfile` declares both its token-field spelling and
its token-budget policy. `TokenBudgetExact` sends the portable maximum
unchanged. `TokenBudgetScaleForReasoning` is valid only with
`max_completion_tokens` and expands the value for an effective active
reasoning effort, including inherited client/chain defaults. Providers may also
set `ReasoningActiveByDefault` for a reviewed model contract: absent effective
effort then receives headroom without injecting effort on the wire. Unknown
defaults, native-extra-only reasoning controls, explicit
`OmitAIParameter[string]()` and `none` remain exact. Omission
suppresses codec-default inheritance before budget/sampling preparation, not
just during final wire-field removal. Verified OpenAI,
Azure OpenAI and supported OpenRouter reasoning profiles use scaling. A future compatible-provider
profile starts from exact semantics unless its upstream contract proves
otherwise.

Providers may supply `ReasoningHeadroomLimit` (zero = unknown, negative = invalid).
For a base budget within that reviewed capacity, the codec bounds only added
headroom before policy evaluation. This is budget translation, not a built-in
change to explicit caller intent. Over-cap base budgets still go through the
adapter's Compatible/Strict capacity policy. The adapter remains responsible for
final capacity validation after application policy; the codec owns no model table.
Active scaling with a known limit adds `reasoning-headroom-ceiling-v1=<limit>`
to the policy identity even for token-count-free preflight, and reports a
`wire-profile` / `reasoning-headroom-ceiling-v1` cap adjustment when needed.

The policy is included in the versioned prepared-wire profile identity
(`profile-v2`). Active scaling also includes
`reasoning-budget-v1:multiplier=<resolved value>`, including explicit 1x and
preflight requests without a token count. Changing the multiplier invalidates
AI-output caches on native OpenAI, supported OpenRouter and Azure v1 paths.
Model-default inference adds `model-default-reasoning-v1` to that identity;
non-scaling, unknown-default, `none` and explicit reasoning-omission paths do not
gain that multiplier identity. `AIRequestReport.EffectiveMaxTokens` is read from the final draft
after policy evaluation and therefore records the actual wire value, including
on later transport, provider-response, or decode failure paths that retain a
prepared request report.

Explicit-omission drafts additionally version their policy identity with
`reasoning-omission-v1`, preventing reuse of cached output prepared under the
old default-refill behavior. Active inherited/set effort additionally carries
the multiplier identity above.

Wire token validation, reviewed output ceilings and effective integer reports
share a checked numeric reader. Integral JSON numbers such as `1e3` and
`1000.0` are accepted and reported as 1000 without rewriting their wire
representation. Fractional, non-finite, string and out-of-Go-int-range values
are rejected for token limits; decimal JSON values are checked exactly rather
than rounded through float64. The draft API rejects multiplication overflow
unless a reviewed limit safely bounds added headroom.
The legacy map-only `BuildRequestBody` helper instead saturates at `math.MaxInt`
because it cannot return an error; this is not a model output ceiling.

### GPT-6 Family Compatibility and Developer Overrides

Native OpenAI Chat Completions supports the GPT-6 family for the module's
portable text/JSON generation and streaming contract. A side-effect-free
`internal/openaimodel` classifier is shared by capability lookup and wire-profile
selection, so Astra, Sol, Luna and hyphen-suffixed variant/snapshot IDs use the same
`max_completion_tokens` and reasoning/JSON handling. Capability rows declare
`MatchFamilyBoundary` to match the family name or a hyphen-delimited suffix;
the generic lookup has no GPT-6-specific branch. `ExactModel` takes precedence,
empty-prefix rows remain provider catch-alls, and longest matching prefix wins.

The exported compatibility helpers `BuildDraft` and `BuildRequestBody` also
recognize GPT-6 through `IsReasoningModel`: they select the reasoning token field,
budget policy and reasoning/sampling wire handling. This shared profile selection
is not a substitute for the native adapter's final model-contract validation.
The GPT-6 row opts in: it does not match `gpt-60` or vendor-prefixed IDs.
Existing GPT-5/o-series rows retain their legacy prefix matching.
It is a wire-contract classification, not proof that an arbitrary future ID
exists or that an account has access. Other providers' capability metadata
remains independent; native support does not imply OpenRouter availability.

The OpenAI catalog's general `default` now resolves to `gpt-6.1-sol` rather than
`gpt-5.6-terra`. This changes any call inheriting that alias, including planning
and synthesis; it is not an orchestration phase-routing change. Separately,
OpenAI's `fast` alias resolves to `gpt-6-luna`, and OpenRouter's `fast` resolves
to `openai/gpt-6-luna`. Other native OpenAI alias mappings are unchanged.
OpenRouter's separate default/smart catalog is described below. Developers can select
a concrete model with `ai.WithModel`, `AIOptions.Model` or `AIRequest.Generation.Model`, or map a
semantic alias using `TRUVAG3_OPENAI_MODEL_<ALIAS>`. Alias resolution retains its
existing environment-override precedence. Client options and presence-aware
`Set`/`Omit` values still control reasoning, output format and token budgets.
An existing explicit `none` effort is not silently repaired for the new default:
use a supported effort, explicitly omit it, or pin the prior model. Consumers
of the shared catalog, including Azure, resolve the same new default/fast models;
application endpoint resolvers remain responsible for deployment mappings.
Resolved model identity already participates in request fingerprints, so the
default change does not require a new global policy version.

The multiplier applies when a call sets or inherits an active reasoning
effort. Models with reviewed reasoning defaults also receive headroom when
effort is unset. They include native GPT-6 Astra, Sol, and Luna, GPT-6.1 Sol and
Terra, GPT-6.2 Sol and Astra, GPT-6.3 Astra, and OpenRouter's GPT-6 Luna and GPT-6.1 Sol.
In that case the adapter leaves the effort field unset. An explicit `none`,
an explicit omission, or effort supplied only through native extras keeps the
original budget. The adapter infers no default effort for other snapshots or Azure.

The default multiplier is three. The adapter enforces a 128,000-token
ceiling for the exact models listed above, plus native GPT-5.6 Sol and
OpenRouter GPT-5.6 Luna. The two GPT-5.6 models receive no extra tokens
when effort is unset.

Both policy modes cap the extra allowance. A base of 50,000 tokens with
a multiplier of 3 yields 128,000 tokens. If the base itself exceeds the
ceiling, Compatible mode reduces it and reports the adjustment. Strict
mode rejects an unacknowledged change to an explicit value. Final validation
also checks application patches.

Use `WithReasoningTokenMultiplier(1)` or `WithChainReasoningTokenMultiplier(1)`
to disable scaling. `AIRequestReport.EffectiveMaxTokens` records the final
value sent to the provider. The adapter does not calculate remaining context,
reserve visible output, or predict cost. Provider handling of over-limit
requests has not been tested live. See [GPT-6 token budgets](README.md#gpt-6-token-budgets).

The native provider wraps its codec draft with GPT-6 final validation, after
application rules, middleware and per-request patches. Its versioned contract
participates in the policy fingerprint. Developers may repair inherited native
settings at those seams; they cannot bypass the final provider contract:

- GPT-6 Astra, Sol, and Luna, GPT-6.1 Sol and Terra, GPT-6.2 Astra and Sol,
  and GPT-6.3 Astra accept `low`, `medium`, `high`, `xhigh`, and `max`.
  GPT-6 Sol, GPT-6 Luna, and GPT-6.1 Terra also accept `none`.
- Active/default reasoning rejects `temperature`, `top_p`, `logprobs` and
  `top_logprobs`. The existing codec omits inherited default temperature.
  Other incompatible native fields must be removed explicitly by the caller
  or its request policy. Case-variant restricted field names fail closed.
- GPT-6 Sol and GPT-6 Luna permit Chat Completions tool parameters with
  `reasoning_effort=none`. This adapter rejects native tool fields for GPT-6 Astra,
  GPT-6.1 Sol and Terra, GPT-6.2 Astra and Sol, and GPT-6.3 Astra. Framework orchestration
  uses JSON text generation for its plans and manages its own tool lifecycle.

These guards are provider-local. They change no `core` contract, orchestration
workflow, provider-chain order or application budget; alias migrations are
separately documented above.
The native-SDK/custom-client escape hatch remains available for surfaces the
built-in adapter does not implement. See the [GPT-6 migration contract](https://developers.openai.com/api/docs/guides/latest-model/gpt-6-astra.md#migration-quickstart)
and [agent-code examples](README.md#gpt-6-family-support).

Prompt caching remains a provider-native extra, not a portable field. For
migration from GPT-5.5 or earlier, use `prompt_cache_options.ttl: "30m"` instead
of `prompt_cache_retention`; the former is a minimum lifetime, not the latter's
maximum-retention policy. The adapter neither emits these fields by default
nor translates the old value. See [migration guidance](README.md#gpt-6-prompt-cache-migration).

Live verification on 2026-09-26 exercised Astra, Sol and Luna through the travel
agent with real OpenAI selection, JSON planning and streaming synthesis.
[Recorded execution identities and scope](README.md#gpt-6-verification-scope)
distinguish these successful smoke runs from mocked coverage of other effort,
override and rejection combinations. They do not certify native tool calling,
all effort settings, arbitrary future IDs or output-ceiling behavior.

### Scoped OpenRouter Compatibility and Default Adaptation

GPT-6.1 Sol is an explicit addition, not an expansion to arbitrary dotted GPT
versions. Native `gpt-6.1-sol` and all hyphen-suffixed variants/snapshots use the shared native
reasoning classifier, capability row and GPT-6 final validator. They accept
active reasoning efforts but not `none`; unrelated `gpt-6.1-*` and `gpt-6.10-*`
names remain unclassified. This also selects the existing reasoning wire profile
for matching semantic models in shared-codec consumers, including Azure v1;
it does not establish availability for a route-owned deployment.
The suffix matcher is not a date parser: `gpt-6.1-sol-pro` inherits these rules,
and the existing `gpt-6-sol-pro` match inherits original Sol's `none` allowance.
These are family-classification facts, not verification of either native ID's
endpoint/effort contract. The matcher is unchanged by this update. Separate
OpenRouter `-pro` listings do not inherit the exact routed Sol capability row.

OpenRouter independently declares the exact `openai/gpt-6.1-sol` model's
reasoning and JSON/schema capabilities. Its `openrouter-sol-6.1-sampling@1` rule
removes temperature using the existing Compatible/Strict policy semantics.
A routed final validator rejects unsupported effort and sampling/logprob
parameters, including policy reintroduction. Its `openrouter-sol-6.1-v3`
identity prevents cache reuse across this contract change. Validation accepts
JSON-equivalent typed and named string-keyed maps for a non-null `reasoning`
object, including named string efforts, without rewriting caller-owned data.
Null objects, invalid effort values and noncanonical recognized keys still fail.
The recognized sibling controls `enabled` and `exclude` require booleans;
`enabled:false` fails because reasoning is mandatory, while `exclude:true`
only hides returned reasoning. A standalone `max_tokens` accepts positive
integer JSON numbers and is passed through unchanged for OpenRouter to map to
effort; it is not a locally enforced reasoning-token ceiling. A final object
containing both `effort` and `max_tokens` fails, including conflicts formed by
client defaults or patches. Application policy may remove either control before
final validation. Other native extras remain provider-owned pass-through data.
Native tool-call
restrictions are not copied into the routed validator: OpenRouter owns upstream
API translation. The shared codec's pre-policy validation remains unchanged.

An inherited `none` is not silently translated into active reasoning. Applications
select a supported effort or explicitly omit effort through the presence-aware
request API. Native reasoning budgets still use the configured multiplier;
OpenRouter budget scaling and reviewed ceilings follow the budget contract above.
Apart from the separately documented
default/fast-alias and budget changes, chain order, retries and orchestration flow
are unchanged. Reviewed model-output ceilings do not replace application
responsibility for remaining context capacity and routed endpoint constraints.

OpenRouter's exact `openai/gpt-6-luna` capability row is independent of native
GPT-6 classification. Endpoint metadata reviewed on 2026-09-28 advertises
reasoning and selected endpoints advertise JSON/schema support. Required-parameter
routing filters unsuitable endpoints. A scoped `openrouter-luna-sampling@1`
built-in rule removes `/temperature`, using the existing request-policy engine,
Compatible/Strict semantics and adjustment reports. The fast-alias migration
reuses this rule without a new capability engine or reasoning-effort default.
Existing explicit model and non-empty `TRUVAG3_OPENROUTER_MODEL_FAST` overrides
retain precedence. This metadata/offline validation is
not a live inference or current ZDR-endpoint availability certification.

The codec validates both before policy evaluation and after it. Thus explicit
temperature with active reasoning can fail at draft construction before a rule
can remove it. The `none`-effort route reaches the sampling rule; inherited active
reasoning sampling is already omitted by the codec. Existing pre-policy guards
remain unchanged. The scoped sampling rule leaves native OpenAI and unmatched
routes unchanged and adds no rule identity to their policy fingerprints.
Separately, the codec surface version `openai-chat-completions-v2` and
`completion-v2` profile identity change fingerprints for adapters using that
codec; this release does not preserve their previous v1 identities.
Application rules/middleware still own optional routing
preferences; protected privacy and required-parameter settings remain enforced.

OpenAI-compatible and direct Azure (classic/v1) adapters classify only unsupported
**client-default** reasoning effort as normal adaptation: Debug logging and a
retained request adjustment, without a degraded warning/event/counter. Explicit
portable unsupported effort still fails; explicit omission is quiet; legacy
per-request effort and native-extra degradation retain their warning paths.
Azure now also records the omission adjustment. The shared degradation helper's
behavior is unchanged. This applies to generate, stream and fingerprint
preparation; it changes diagnostic counts intentionally, not provider retry or
failover policy.

### OpenAI-Compatible Decode and SSE Boundary

`providerkit/openaiwire` owns one bounded SSE parser for every compatible
provider. It handles comments, CRLF, multiline `data`, optional value
whitespace, `[DONE]`, terminal finish choices, and usage-only trailing chunks.
One event is limited by the resolved `AIConfig.SSEEventMaxBytes` value (1 MiB
by default); malformed, oversized, read-failed, or prematurely terminated
streams fail explicitly. A failure is joined with
`ErrStreamPartiallyCompleted` only after a final or reasoning channel has been
delivered. Either channel prevents same-provider replay and chain failover.

The compatible codec preserves provider finish reasons and separates answer
`Content` from `ReasoningContent` by default. Empty final text stays empty, even
when reasoning exists; a `length` finish is evidence, not an automatic domain
failure or an instruction to retry. `WithReasoningContentFallback(true)` (or
`WithChainReasoningContentFallback(true)`) explicitly restores the old buffered
substitution/stream concatenation, marked `reasoning_fallback` or `mixed`.
Direct codecs use `Config.ReasoningContentFallback`. Both modes retain separate
reasoning and exact finish facts and vary the response-policy cache fingerprint.
The stock surface is `openai-chat-completions-v2`; hosted/custom surfaces also
include the completion policy in their profile identity. This is a behavioral
option, not a new token limit. Other adapters can leave provenance unreported;
the framework treats that as unknown rather than inventing `stop`/`final`.

Logical AI spans expose bounded source, finish-reported/token-limit booleans and
channel byte counts. Raw finish reasons and reasoning belong only in opt-in
debug records, not logs, metric labels or baggage. The codec owns no retry,
telemetry or application-success policy.

Buffered and streaming in-band errors are decoded through narrow structural
DTOs. The codec retains only numeric `code` and a normalized `error_type`
candidate of at most 64 lowercase ASCII letters, digits, or underscores;
everything else becomes `unmapped`. Provider messages, flagged input, routing
metadata, and other network-controlled strings never cross the codec boundary.
Buffered choice-level errors return any partial content together with the
bounded `openaiwire.EndpointError`.

Buffered JSON-decoding failures retain their original reader/JSON cause through
`Unwrap`, while the outward message remains `decode OpenAI wire response`.
`errors.Is` can distinguish cancellation, deadline expiration and incomplete
reads; `errors.As` can inspect JSON syntax/type failures. The decode error also
exposes the narrow `ResponseBodyReadError() error` fact: a non-nil value is an
observed non-EOF reader failure; nil means no such evidence. Clean EOF with
unfinished JSON is a decoding failure, not proof of transport failure. A reader
failure and a simultaneous JSON error both remain inspectable. The common AI
observation helper maps this fact to existing `transport`/`decode` classifiers;
cancellation, deadline and partial-stream classifications retain precedence.
The codec adds no retry or telemetry policy. OpenAI-compatible execution joins an
expired attempt context only when the returned error does not already match it,
preserving the original decoder message when context identity is already present.
Ordered chain recovery stops on an error matching `context.Canceled` or
`context.DeadlineExceeded`, including the provider's own call deadline while the
outer caller is still active. This matches the existing pre-header timeout rule;
choosing recovery by outer-context state is a separate contract change. A successful decoded
response is not discarded solely because cancellation races its completion.

---

## Design Philosophy

### 1. Import-Driven Provider Registration

**The Design Decision**: Providers self-register via `init()` functions when their package is imported.

```go
// Application chooses which providers to include at compile time
import (
    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"     // Registers OpenAI
    _ "github.com/truvaagents/truva-g3/ai/providers/anthropic"  // Registers Anthropic
    // Don't import bedrock → not compiled in, smaller binary
)
```

**Benefits**:
- **Compile-time selection**: Only imported providers are included in binary
- **No runtime configuration**: Provider availability is determined at build time
- **Smaller binaries**: Unused providers don't bloat the executable
- **Clear dependencies**: `go.mod` shows exactly which providers are used

### 2. Factory Pattern for Client Creation

**The Design Decision**: Each provider implements `ProviderFactory` interface.

```go
type ProviderFactory interface {
    Create(config *AIConfig) core.AIClient
    DetectEnvironment() (priority int, available bool)
    Name() string
    Description() string
}
```

**Why Factory Pattern?**

| Pattern | Pros | Cons | TruvaG3 Choice |
|---------|------|------|---------------|
| Direct instantiation | Simple | Tight coupling | ❌ |
| Factory method | Flexible, testable | Slightly more code | ✅ Chosen |
| Dependency injection | Maximum flexibility | Complex setup | ❌ |

**Benefits**:
1. **Environment detection**: Auto-detect available providers
2. **Priority-based selection**: Choose best provider automatically
3. **Configuration injection**: Pass config at creation time
4. **Testability**: Easy to mock provider factories

### 3. Shared Base Client for Cross-Cutting Concerns

**The Design Decision**: All provider clients embed `BaseClient`.

```go
// providers/openai/client.go
type Client struct {
    *providers.BaseClient  // Embedded - provides retry, logging, defaults
    apiKey  string
    baseURL string
}
```

**What BaseClient Provides**:
- HTTP client with configurable timeout
- Exponential backoff retry logic
- Request/response logging
- Default value management
- Error handling utilities

### 4. Tool/Agent Separation with AI

**The Design Decision**: Maintain the framework's Tool/Agent distinction.

```
┌─────────────────────────────────────────────────────────────┐
│ AITool (Passive)                                            │
│ - Uses AI for capabilities                                  │
│ - NO discovery (cannot find other components)               │
│ - Example: Translation tool, Summarization tool             │
└─────────────────────────────────────────────────────────────┘

┌─────────────────────────────────────────────────────────────┐
│ AIAgent (Active)                                            │
│ - Uses AI for orchestration                                 │
│ - HAS discovery (can find and coordinate components)        │
│ - Example: Research agent, Planning agent                   │
└─────────────────────────────────────────────────────────────┘
```

This enforced distinction prevents architectural violations where tools accidentally become orchestrators.

### 5. Valuable, Not Mandatory

**The Design Decision**: The `ai` module should be the **best default path**, not a required abstraction wall.

TruvaG3 should support major providers out of the box, but developers must always retain two freedoms:

1. **Use the AI module for common portability and framework integration**
2. **Bypass the AI module and use a provider's native SDK directly when they need full control**

This means the AI module is intentionally designed as a convenience layer with strong defaults, not as the only allowed way to talk to an LLM provider.

**What this implies architecturally**:

- The framework should support major providers directly (`openai`, `anthropic`, `gemini`, `bedrock`, and key OpenAI-compatible aliases).
- The framework must not force developers to abandon `ai/` just because a provider shipped a new request field that TruvaG3 has not modeled yet.
- A developer who prefers the provider's native SDK should be able to plug that choice into TruvaG3 cleanly by supplying a compatible client or adapter.
- Framework-owned abstractions should focus on the stable common core, not on exhaustively normalizing every vendor-specific feature.

**Non-goal**:

- The AI module is **not** trying to become a perfect universal compatibility layer for every provider feature across time.

Instead, its job is to provide:

- a **portable core** for the common 80%
- **escape hatches** for provider-specific innovation
- a **clean exit path** for teams that want native SDK control

### 6. Portable Core, Provider Escape Hatches

**The Design Decision**: Separate the stable cross-provider surface from provider-specific extensions.

The AI module should expose a small portable core that TruvaG3 itself can rely on:

- model selection
- temperature
- max tokens
- system prompt
- reasoning intent
- response format / structured output intent

For the OpenAI-compatible shared codec, portable `ResponseFormat="json"` is
encoded as `response_format.type="json_object"`. The portable field rejects
native `json_object` and `json_schema` spellings; callers use provider-specific
`Extra["response_format"]` objects when they need those native forms. Native
extras remain byte-for-byte semantic input to the policy draft unless a
provider capability guard removes the field.

At the same time, it should preserve flexibility through escape hatches:

1. **Client-level provider extras and headers** for long-lived defaults
2. **Per-request provider extras and headers** for agent-specific or phase-specific parameters

This is the mechanism that prevents the framework from becoming obsolete every time a provider adds a new field.

**Principle**:

> A missing first-class TruvaG3 field or header must never force a developer to stop using the AI module.

If the provider supports an extra request field or a required request header and the developer wants to use it from agent code, the AI module should allow that via provider-specific extras/headers until or unless the capability becomes common enough to deserve first-class promotion.

### 7. Minimal Compatibility Responsibility

**The Design Decision**: The AI module should own only the minimum compatibility logic required to keep TruvaG3 safe and useful.

That means:

- It **should** protect users from obviously invalid provider/model combinations for the features TruvaG3 relies on heavily.
- It **should** translate a small number of semantic concepts that matter to the framework, such as reasoning intent or structured-output intent.
- It **should not** try to completely normalize every field or every vendor-specific feature.

The correct posture is:

- **thin compatibility guardrails**
- **best-effort portability**
- **clear logging when a requested feature is degraded or ignored**

not:

- full universal feature parity
- exhaustive modeling of the entire provider ecosystem

This keeps the module useful without over-committing the framework to an endless compatibility matrix.

---

## Module Dependencies

### Dependency Decision

```
Valid Dependencies:
┌─────────────────────────────────────────────────────────────┐
│  ai  →  core  +  telemetry                                  │
└─────────────────────────────────────────────────────────────┘
```

**Rationale**: The AI module is expanded to include telemetry for production visibility:

| Dependency | Purpose | Justification |
|------------|---------|---------------|
| `core` | Interfaces (AIClient, Logger) | Required foundation |
| `telemetry` | Metrics emission | Production observability |

**Why `ai` needs `telemetry`**:
1. **External API calls**: AI providers make external HTTP calls that need latency/error tracking
2. **Usage visibility**: Normalized token counts support capacity and efficiency analysis
3. **Failover tracking**: Chain client failovers need metrics
4. **Consistency**: Matches `resilience` and `orchestration` modules

### Import Structure

```go
// ai/client.go
import (
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"  // Allowed
)

// ai/providers/openai/client.go
import (
    "github.com/truvaagents/truva-g3/ai"
    "github.com/truvaagents/truva-g3/ai/providers"
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/telemetry"  // Allowed
)
```

---

## Provider Registry System

### Global Registry Architecture

```go
// registry.go
var registry = &ProviderRegistry{
    providers: make(map[string]ProviderFactory),
}

// Thread-safe registration
func Register(factory ProviderFactory) error {
    registry.mu.Lock()
    defer registry.mu.Unlock()

    if _, exists := registry.providers[factory.Name()]; exists {
        return fmt.Errorf("provider '%s' already registered", factory.Name())
    }
    registry.providers[factory.Name()] = factory
    return nil
}
```

### Provider Registration Flow

```
┌──────────────────────────────────────────────────────────────┐
│ Application Startup                                           │
│                                                              │
│ 1. Go runtime processes imports                              │
│ 2. Each provider's init() runs                               │
│ 3. init() calls ai.Register(&Factory{})                      │
│ 4. Factory stored in global registry                         │
└──────────────────────────────────────────────────────────────┘
          │
          ↓
┌──────────────────────────────────────────────────────────────┐
│ Provider Registration (e.g., openai/factory.go)              │
│                                                              │
│ func init() {                                                │
│     if err := ai.Register(&Factory{}); err != nil {          │
│         panic(err)  // Fail fast on registration error       │
│     }                                                        │
│ }                                                            │
└──────────────────────────────────────────────────────────────┘
          │
          ↓
┌──────────────────────────────────────────────────────────────┐
│ Client Creation                                              │
│                                                              │
│ client, _ := ai.NewClient(                                   │
│     ai.WithProvider("openai"),  // Lookup in registry        │
│ )                                                            │
│                                                              │
│ // Registry finds "openai" factory, calls factory.Create()   │
└──────────────────────────────────────────────────────────────┘
```

### Auto-Detection Logic

The detection system supports both simple providers and multi-sub-provider factories (e.g., OpenAI managing Groq, DeepSeek, etc.) via the optional `SubProviderEnumerator` interface:

```go
// Optional interface for factories managing multiple sub-providers
type SubProviderEnumerator interface {
    DetectAvailableAliases() []AliasAvailability
}

type AliasAvailability struct {
    Alias        string // Full alias: "openai.groq", "anthropic"
    ProviderName string // Base factory name: "openai", "anthropic"
    Priority     int    // Detection priority (higher = tried first)
}

// DetectAvailableProviders returns all available providers sorted by priority
func DetectAvailableProviders(logger core.Logger) []AliasAvailability {
    // For each registered factory:
    //   - If it implements SubProviderEnumerator → collect per-alias entries
    //   - Otherwise → use DetectEnvironment() as single entry
    // Returns sorted by priority descending, only available entries
}
```

The `detectBestProvider()` function delegates to `DetectAvailableProviders()` and returns the highest-priority result. This ensures single-client auto-detection and chain auto-detection share the same logic.

**Provider Priorities** (default):
| Provider | Alias | Priority | Detection Method |
|----------|-------|----------|------------------|
| OpenAI | `openai` | 1000 | `OPENAI_API_KEY` exists |
| Anthropic | `anthropic` | 900 | `ANTHROPIC_API_KEY` exists |
| OpenRouter | `openai.openrouter` | 850 | `OPENROUTER_API_KEY` exists |
| Gemini | `gemini` | 800 | `GOOGLE_API_KEY` or `GEMINI_API_KEY` exists |
| Groq | `openai.groq` | 700 | `GROQ_API_KEY` exists |
| DeepSeek | `openai.deepseek` | 600 | `DEEPSEEK_API_KEY` exists |
| xAI | `openai.xai` | 500 | `XAI_API_KEY` exists |
| Mistral | `openai.mistral` | 450 | `MISTRAL_API_KEY` exists |
| Qwen | `openai.qwen` | 400 | `QWEN_API_KEY` exists |
| Together | `openai.together` | 300 | `TOGETHER_API_KEY` exists |
| Bedrock | `bedrock` | 200 | AWS credentials available |
| Ollama | `openai.ollama` | 100 | `OLLAMA_BASE_URL` set and local server reachable |
| Mock | `mock` | 1 | Never auto-detected |

---

## Provider Implementation Pattern

### Factory Implementation

Providers register factories; constructors consume resolved configuration and
propagate the configured logger. The OpenAI-compatible factory implements the
error-capable `ValidatedProviderFactory` and `RequestProviderFactory` seams as
well as the legacy factory. This excerpt shows its entry points, not the full
configuration pipeline:

```go
// providers/openai/factory.go
package openai

type Factory struct{}

var _ ai.ValidatedProviderFactory = (*Factory)(nil)
var _ ai.RequestProviderFactory = (*Factory)(nil)

func (f *Factory) CreateValidated(config *ai.AIConfig) (core.AIClient, error) {
    return f.createClient(config)
}

func (f *Factory) Create(config *ai.AIConfig) core.AIClient {
    client, err := f.createClient(config)
    if err != nil {
        panic(fmt.Sprintf("create OpenAI client: %v", err))
    }
    return client
}
```

Root AI constructors use the error-capable seam when available. The legacy
`Create` signature cannot return an error and panics on invalid configuration;
it is not the recommended application entry point. In
[`providers/openai/factory.go`](providers/openai/factory.go), `createClient`
validates the endpoint, resolves alias-specific credentials without changing
environment variables, wraps a component-aware logger as `framework/ai` (or
uses a no-op logger), and applies resolved timeout, retry, telemetry, reasoning
and request settings. `CreateRequestClient` additionally installs application
policy and injected credential, endpoint and HTTP-client seams. Native OpenAI's
environment detection priority is 1000; priorities for aliases are declared in
the factory's `subProviders` table.

### Client Implementation

The direct provider constructor supplies baseline defaults; root AI constructors
and the factory apply application/environment configuration. The constructor and
legacy bridge below are excerpts from
[`providers/openai/client.go`](providers/openai/client.go). `Client` also owns
the request-policy and integration fields described in this document.

```go
// providers/openai/client.go
package openai

func NewClient(apiKey, baseURL, providerAlias string, logger core.Logger) *Client {
    if baseURL == "" {
        baseURL = "https://api.openai.com/v1"
    }
    base := providers.NewBaseClient(5*time.Minute, logger)
    base.ProviderName = "openai"
    base.DefaultModel = "default"
    return &Client{
        BaseClient:       base,
        apiKey:           apiKey,
        baseURL:          strings.TrimRight(baseURL, "/"),
        providerAlias:    providerAlias,
        requestPolicy:    newRequestPolicyEngine(),
        requestTimeout:   5 * time.Minute,
        sseEventMaxBytes: openaiwire.DefaultMaxSSEEventBytes,
    }
}

func (c *Client) GenerateResponse(ctx context.Context, prompt string, options *core.AIOptions) (*core.AIResponse, error) {
    result, err := c.Generate(ctx, core.NewAIRequestFromLegacy(prompt, "", options))
    if result != nil && result.Response != nil {
        return result.Response, err
    }
    return nil, err
}
```

`Generate` owns the provider span and request deadline, prepares call-local
route/policy/wire state, and executes the shared decoded-attempt loop. Legacy
calls use that same path rather than implementing a second transport or policy
pipeline. Metadata observations use the semantic provider/model identity;
provider-reported wire model data does not become a metric label.

### OpenAI-Compatible Providers (Provider Aliases)

The `ai` module supports OpenAI-compatible providers through aliases:

```go
// Usage
client, _ := ai.NewClient(
    ai.WithProviderAlias("openai.deepseek"),  // Uses DeepSeek API
    ai.WithModel("smart"),                     // Resolves to "deepseek-reasoner"
)
```

**Supported Aliases**:
| Alias | Base URL | API Key Env |
|-------|----------|-------------|
| `openai.openrouter` | `openrouter.ai/api/v1` | `OPENROUTER_API_KEY` |
| `openai.deepseek` | `api.deepseek.com` | `DEEPSEEK_API_KEY` |
| `openai.groq` | `api.groq.com/openai/v1` | `GROQ_API_KEY` |
| `openai.xai` | `api.x.ai/v1` | `XAI_API_KEY` |
| `openai.together` | `api.together.ai/v1` | `TOGETHER_API_KEY` |
| `openai.qwen` | `dashscope-intl.aliyuncs.com/...` | `QWEN_API_KEY` |
| `openai.ollama` | `localhost:11434/v1` | (none required) |

#### OpenRouter profile and invariants

`openai.openrouter` is a registered OpenAI-compatible alias. Built-in semantic
aliases are catalog-owned because their concrete mappings can change without
changing the architecture; the [provider catalog](providers/openai/modelcatalog/catalog.go)
and its contract tests are the source of truth. Exact OpenRouter model IDs pass
through unchanged. Router models remain capability-conservative unless the
catalog carries positive, offline-enforced evidence for the requested portable
feature.

The built-in OpenRouter `default` alias selects `deepseek/deepseek-v4.1-flash-1214`.
The `smart` alias selects `z-ai/glm-5.3`, `fast` selects `openai/gpt-6-luna`,
and `code` selects the `openrouter/pareto-code` router. Explicit model or
router selections and nonempty `TRUVAG3_OPENROUTER_MODEL_<ALIAS>` overrides
retain precedence.

The adapter looks up capabilities by resolved model ID. It declares JSON
object support for both DeepSeek Flash IDs, including the previous
`deepseek/deepseek-v4.1-flash`, and for `z-ai/glm-5.3`. It declares no
portable reasoning or JSON schema support for these three IDs. Token budgets,
privacy constraints, retries, and orchestration behavior are unchanged.

The built-in `default`, `smart`, and `fast` selections can produce stable
request fingerprints.
`code`, explicit router selections and router-valued overrides remain unstable.
A nonempty native `models` fallback list or another unstable entry prevents
cache reuse for the whole chain; an alias alone does not guarantee eligibility.
The resolved model already participates in the fingerprint, so this catalog
change needs no new global policy version.

The adapter always uses `max_completion_tokens` and
translates supported portable reasoning to `reasoning.effort`. Portable effort
activates the configured multiplier when nonempty and other than `none`;
reviewed exact Luna/Sol default reasoning also activates it without a wire effort.
Explicit omission and `none` retain exact budgeting. Unknown default reasoning
and native-extra-only reasoning are not inferred. Default inference changes
budget preparation only, not sampling or `require_parameters` routing rules.
Portable effort
preserves provider-native sibling controls such as `reasoning.exclude`. If
native and portable effort values conflict, the portable value wins and
`AIRequestReport.Adjustments` records the sanitized `/reasoning/effort`
override. Portable JSON becomes `response_format.type=json_object`.

Every OpenRouter request includes protected
`provider.data_collection="deny"` and `provider.zdr=true`. Portable reasoning
or response-format intent additionally requires
`provider.require_parameters=true`. Caller defaults, application middleware,
and per-request patches may add native routing fields, but a conflicting or
post-policy weakened protected value fails before transport. Noncanonical
case variants of protected provider members, `models`, `session_id`, or
structural top-level fields also fail before encoding; they cannot coexist with
the canonical member and bypass privacy, free-route, or cache-identity checks.
When present, canonical `models` must be an array on every OpenRouter route;
malformed scalar/object values fail post-policy validation and make the request
cache-ineligible rather than inheriting a stable fingerprint. Top-level
OpenRouter request `session_id` is a provider routing value, not framework
correlation baggage; it must be a valid UTF-8 string no longer than 256 Unicode
code points.

Non-2xx OpenRouter error envelopes retain `metadata.error_type` even when a
proxied OpenAI-shaped `code` arrives as a numeric string. Numeric and numeric-
string codes are accepted only as status candidates; malformed codes fall back
to the HTTP status without discarding the bounded canonical error type. Thus a
`permission_denied` guardrail response still normalizes to fail-fast status
400 rather than inheriting 403 chain-failover behavior.

The framework does not publish a built-in `free` semantic alias. Exact `:free`
IDs and an explicit `TRUVAG3_OPENROUTER_MODEL_FREE` override remain
pass-through escape hatches, but are experimental and never weaken the
mandatory privacy constraints. A free primary route rejects any non-free
native `models` fallback before transport, so an opt-in free request cannot
silently incur paid model inference. Route availability and capability evidence
belong to the
[provider contract snapshot](providers/openai/testdata/openrouter_contract_snapshot.json)
rather than this architecture.

---

## Chain Client (Failover)

### Architecture

```
┌─────────────────────────────────────────────────────────────┐
│ ChainClient                                                  │
│                                                             │
│  GenerateResponse(ctx, prompt, opts)                        │
│         │                                                   │
│         ├──→ Provider 1 (OpenAI) ────→ Success? Return     │
│         │         │                                        │
│         │         ↓ Failure (5xx)                          │
│         │                                                   │
│         ├──→ Provider 2 (Anthropic) ──→ Success? Return    │
│         │         │                                        │
│         │         ↓ Failure (5xx)                          │
│         │                                                   │
│         └──→ Provider 3 (Gemini) ────→ Success? Return     │
│                   │                                        │
│                   ↓ All failed                             │
│                                                             │
│              Return aggregated error                        │
└─────────────────────────────────────────────────────────────┘
```

### Usage

```go
// Explicit chain: providers are tried in the order specified
chain, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "openai.deepseek", "anthropic"),
    ai.WithChainLogger(logger),
)

// Uses OpenAI first, falls back to DeepSeek, then Anthropic
response, err := chain.GenerateResponse(ctx, prompt, opts)
```

### Explicit Heterogeneous Entries

`NewChain` is the request-aware construction path for independently configured
provider instances and application-local clients:

```go
chain, err := ai.NewChain(
    ai.ProviderEntry(
        "anthropic-primary",
        "anthropic",
        ai.WithModel("premium"),
        ai.WithCredentialSource(primaryCredentials),
        ai.WithEndpointResolver(primaryRoute),
        ai.WithRequestRules(primaryRules...),
    ),
    ai.ProviderEntry(
        "anthropic-backup",
        "anthropic",
        ai.WithModel("fast"),
        ai.WithCredentialSource(backupCredentials),
        ai.WithEndpointResolver(backupRoute),
    ),
    ai.ClientEntry("local-native-adapter", nativeClient),
)

result, err := chain.Generate(ctx, request)
```

Provider entries are framework-managed and are constructed through
`NewRequestClient`; therefore the selected factory must support request-aware
construction. OpenAI, Azure OpenAI, Anthropic, and Gemini support it directly. Bedrock
supports it when the application is compiled with the `bedrock` build tag.
Providers without a request-aware factory can still be supplied through
`ClientEntry` as legacy or application-local clients.
`ClientEntry` accepts any `core.AIClient`, including application-local
request-aware or native adapters.
Injected clients remain caller-owned: the chain invokes them but does not call
optional logger, telemetry, or lifecycle setters on them.

Entry names must be unique, stable, non-secret operator labels. They appear in
sanitized chain report adjustments, logs, and spans, but never as metric
dimensions. Every attempt receives a recursive `core.CloneAIRequest` snapshot,
so failed providers cannot mutate the request, legacy options, or provider
patches observed by a later entry. A provider report returned with either
success or failure is preserved and receives a chain adjustment containing the
entry name and attempt number.

`GenerateResponse` and `StreamResponse` remain compatible legacy adapters. For
chains built through `NewChain` or `NewChainClient`, they compile the legacy
prompt/options into a provider-neutral request and use the same request-aware
failover loop. A legacy-only entry is called only when it can represent the
request without dropping advanced semantics; otherwise the entry produces an
unsupported-capability failure and the chain may continue.

Request-aware streaming follows the same entry order. Failover is allowed only
before the application callback receives a chunk. Once any chunk is visible,
the chain returns that entry's partial result and error instead of switching
providers and corrupting stream semantics. Each attempt delegates request-aware
versus legacy capability adaptation to `core.StreamAI`, which is the single
owner of the same lossless representability rules used by `core.GenerateAI`.

### Auto-Detect Mode

When no `WithProviderChain` is specified, the chain client auto-detects available providers from the environment and orders them by priority:

```go
// Auto-detect: discovers providers from API keys in environment
chain, err := ai.NewChainClient(
    ai.WithChainLogger(logger),
)
// If ANTHROPIC_API_KEY and GROQ_API_KEY are set:
// → chain = ["anthropic" (900), "openai.groq" (700)]
```

**How auto-detect works**:
1. Calls `DetectAvailableProviders()` which checks all registered factories
2. Factories implementing `SubProviderEnumerator` (e.g., OpenAI) report each sub-provider individually
3. Results are sorted by priority (highest first) and used as the chain order
4. If no providers are detected, fails fast with: `"configuration error: no providers detected (check API keys)"`

**When to use auto-detect vs explicit chain**:
| Scenario | Recommendation |
|----------|----------------|
| Development / prototyping | Auto-detect — adapts to whatever keys are available |
| Staging | Auto-detect — mirrors production env vars |
| Production (deterministic order matters) | Explicit `WithProviderChain` — locks the failover order |
| Production (environment-driven) | Auto-detect — ops controls order via which keys are deployed |

### Failover Behavior

| Error Type | Behavior | Rationale |
|------------|----------|-----------|
| **Ordinary client errors (4xx except 401/402/403/429)** | Fail fast, no retry | A non-transient, non-provider-specific request error is expected to fail across providers |
| **Authentication errors (401)** | Try next provider | Credentials differ by provider |
| **Access errors (403)** | Try next provider | Access policy and model entitlement can differ by provider |
| **Payment required (402)** | Try next provider | Status alone is authoritative for provider/account billing exhaustion, even when the body is empty or unrecognized |
| **Transient proxy errors (4xx, `IsTransient`)** | Try next provider | Proxy/infra issue (e.g., Cloudflare), not a request problem |
| **Other provider-specific terminal errors (4xx, `IsRetryable`)** | Try next provider | Billing exhausted, account suspended, or similar — terminal on this provider but may succeed on a different one. For statuses other than 402, `BaseClient.HandleError` detects this from the narrow marker list (`credit balance`, `insufficient_quota`, `payment required`, and case/underscore variants); see [providers/base.go](providers/base.go) `billingExhaustedPhrases` for the authoritative list. |
| **Server errors (5xx)** | Try next provider | Provider-specific issue |
| **Rate limits (429)** | Try next provider | Provider at capacity |
| **Network errors** | Try next provider | Transient connectivity, except errors matching cancellation/deadline below |
| **Cancellation/deadline errors** | Stop the chain | Returned `context.Canceled` / `context.DeadlineExceeded` identity is authoritative, including an expired provider-call deadline while the outer context is active |

The two override flags (`IsTransient` and `IsRetryable`) are independent — see
godoc on `core.ProviderError` for the contract. Both bypass the fail-fast 4xx
classification, but they signal different conditions: `IsTransient` = "this
never reached the API" (proxy 4xx), `IsRetryable` = "the API gave a definitive
answer that may differ on a different provider" (billing/quota).
`IsRetryable` takes precedence over generic HTTP-status classification when the
chain derives the bounded `failover_reason`, so an `insufficient_quota` response
reported as HTTP 429 remains `provider_retryable`; an ordinary 429 remains
`rate_limit`. This bounded reason is the canonical operator-action signal on
both non-terminal failover and terminal exhaustion events. Operations whose
names say “failover” are emitted only when another entry actually remains.

Provider error bodies are internal classification input, never returned error
or observation text. Every HTTP provider reads at most 64 KiB through
`providers.ReadErrorBody`, using one additional byte only to detect overflow.
Read failure or overflow discards the captured bytes and falls back to
status-only classification. `HandleError` may inspect the bounded body for the
marker list above, but returned `core.ProviderError`, logs, spans, and debug
record errors never contain the body.

### Application-Composed Circuit Breakers

AI circuit breaking is provider-neutral and application-composed. The `ai`
module depends only on `core.CircuitBreaker`; it never imports the sibling
`resilience` implementation. `NewClient`, `NewRequestClient`, and
`ProviderEntry` accept `ai.WithCircuitBreaker`. Direct provider constructors
use `ai.NewCircuitBreakerClient`. `NewChainClient` accepts
`ai.WithChainCircuitBreakerFactory`, which invokes the application factory once
per requested entry with the entry name, provider alias, and
`ai.ShouldCountAICircuitBreakerFailure`.

The factory must return a fresh breaker for every invocation. Its stable state
key is the chain entry name (the provider alias for homogeneous
`NewChainClient` chains), and its lifetime is the lifetime of that materialized
entry/client. There is no process-global breaker registry and no state sharing
between providers. A factory error, typed-nil breaker, or nil direct dependency
fails construction. Omitting the option leaves the library client unprotected;
an application that makes external AI calls must compose the seam to satisfy
the framework reliability principle.

Construction order is logical instrumentation -> circuit breaker -> provider
client -> provider-local transport retries. Consequently one breaker execution
observes the final outcome of one logical provider-entry call, not every HTTP
attempt, and an open circuit is still recorded by the common AI instrumentation
before the chain moves to the next entry. The breaker does not install another
timeout; request contexts and provider timeouts remain authoritative.

The required health classifier counts transport failures, request deadlines,
HTTP 408/429, transient proxy failures, and provider 5xx responses. It excludes
configuration/not-found/state errors, unsupported request features, ordinary
4xx responses (including auth, access, billing, and guardrail/request errors),
caller cancellation, application callback errors, and any error joined with
`core.ErrStreamPartiallyCompleted`. The breaker sees a fixed safe wrapper that
retains `errors.Is`/`errors.As`; callers receive the original error. A breaker
rejection may fail over to the next entry. A post-output stream failure neither
counts against health nor permits replay/failover, preserving the chain's
commit-after-first-visible-chunk rule.

Deterministic local `requestpolicy.PolicyError` stages (`request-patch-validation`,
`mutation`, `compatibility`, `draft-validation`, `output-capacity`) match
`core.ErrInvalidConfiguration` through `errors.Is`, so caller-owned request
rejections do not degrade dependency health. The original policy stage, path and
wrapped cause remain available. Middleware and unknown extension-stage errors
are not automatically configuration errors: their underlying cancellation,
transport or explicit configuration identity still decides health classification.
This distinction changes neither provider retry nor chain failover policy.

Application composition examples belong in
[resilience/README.md](../resilience/README.md); this document defines the
dependency, lifecycle, ordering, and classification contracts they must obey.

### Per-Provider Retry Budget

The `ai/providers/openai` implementation and its registered aliases (including
OpenRouter) use the additive `ExecuteWithRetryDecoded` composition
seam: one existing base loop owns the budget for both transport and decoded API
failures. The provider supplies `ResponseAttemptDecoder`, returning result,
normalized error, an explicit **same-provider** retry decision and a normalized
semantic status. The codec remains decode-only. Legacy `ExecuteWithRetry` and
`ExecuteWithRetryPrepared` remain transport-only for non-adopting providers;
Azure, Anthropic and Gemini are not silently migrated to decoded retry behavior.
Injected transports retain caller ownership; credentials are prepared on each
attempt, while route, policy and serialized semantics are prepared once.

The new helper consumes/closes API response bodies, including streams, inside
the attempt. It retains only the terminal attempt's result, including partial
failure evidence; earlier content and token totals are not merged into success.
Available usage and sanitized response IDs are attempt-span observations, not
additional logical request/token metrics. Stream output or callback termination
prevents replay. Existing `ProviderError` chain flags retain their meanings.
Recognized transient error types may retry; a genuine status-only 429/500/502/503/504
may retry. OpenRouter additionally classifies a credible untyped HTTP or in-body
408 as `timeout`, preserving status 408 and enabling the existing bounded
same-provider/chain recovery signals. Its typed timeout with status 408 also keeps
408 rather than becoming 504. Terminal or unknown nonempty types, image-download failures, and a
synthetic fallback 500 do not grant new retry permission. A semantic 429/503 can
honor `Retry-After` without rewriting the actual HTTP status. Constructors retain
their defaults; consequently standalone/default heterogeneous OpenAI-compatible
entries now also cover eligible decoded failures without an option change.

The 408 rule is OpenRouter-local: other compatible aliases retain their existing
408 policy, and the shared status allowlist is unchanged. Caller cancellation,
caller/provider-call deadlines and delivered stream output stop recovery. Zero local retry
budget still means no same-provider retry; failover requires another chain entry.
Timeouts use the existing `IsRetryable` chain flag, so their bounded chain reason
is `provider_retryable`, while raw/semantic HTTP status still distinguishes 408.

Both base retry paths log first-attempt success as `ai_http_success` at Debug
and recovered success as `ai_request_recovery` at Info. Both include
`duration_ms` for the successful attempt, excluding previous attempts and
backoff. Decode-aware duration includes response consumption and closure and
matches the attempt span; transport-only duration ends at response headers.
Decoded errors and partial-stream failures do not emit success logs. These
metadata-only, context-correlated logs add no logical request/token counters.

**Compatibility change for OpenRouter:** this classifier also handles actual
non-HTML HTTP error responses. Unlike the former status-only loop, an unknown
nonempty error type stops same-provider retries even on HTTP 429/5xx, and untyped
501/505 are not retried. Known terminal types also take precedence over a
retryable-looking HTTP status. Other OpenAI-compatible aliases retain their
HTTP status-based retry policy, subject to terminal provider/account errors.
The outer chain failover policy is unchanged. Request-level regression coverage
is `TestOpenRouterHTTPRetryNarrowing`; this is a deliberate narrowing, not a
claim that every 5xx is transient.

Inside each provider, `BaseClient.ExecuteWithRetry` may retry transient errors
(5xx, 429, network, CDN) with exponential backoff. On exhausted JSON/API 429
or 5xx attempts, it returns the final response with its body open so the
provider-owned bounded decoder preserves the real status and classification.
Prior response bodies are closed. Transport failures and response formats that
cannot reach a provider API decoder return sanitized structured errors. When a
chain client sits above the provider, the provider-decoded error triggers
failover to the next provider. The retry count and its default depend on
whether the provider was created standalone or inside a chain.

**Single client (`ai.NewClient`)** — default `MaxRetries = 3`. Single clients have no failover layer below them, so in-provider retries are the only mechanism for absorbing transient blips (5xx, 429, network errors, brief CDN hiccups). The historical default of 3 is preserved.

**Chain client (`ai.NewChainClient`)** — default per-provider `MaxRetries = 0`.
Provider-local retries and ordered cross-provider failover are separate attempt
layers; defaulting the inner layer to zero avoids multiplying attempts before
failover. Neither layer substitutes for the separately composed per-entry
circuit breaker. Operators who want a provider to absorb a transient failure
before the chain moves on must opt in via `ai.WithChainMaxRetries(n)` or
`TRUVAG3_AI_RETRY_ATTEMPTS=n`.

**Configuration knobs:**

- **`ai.WithMaxRetries(n)`** — single-client option. Programmatic Go API; any non-negative integer is honored, including `0` (no retries).
- **`ai.WithChainMaxRetries(n)`** — chain option. Applies uniformly to every provider in the chain. Same semantics as `WithMaxRetries`; overrides the chain default of 0.
- **`TRUVAG3_AI_RETRY_ATTEMPTS`** — env var fallback for both client types. Per FRAMEWORK_DESIGN_PRINCIPLES §3.5 rule 3, env var values are guarded with `val > 0`. Zero, negative, and non-integer values are silently rejected and fall through to the appropriate default (3 for single, 0 for chain).
- **`AIConfig.RetryDelay` / `TRUVAG3_AI_RETRY_DELAY`** — positive explicit
  duration, then positive Go-duration environment value, then one second.
  Exponential backoff is the baseline. A valid `Retry-After` seconds or HTTP
  date value may increase it only for 429/503. Parsing saturates on overflow,
  and the earlier caller deadline or retry-wait cap prevents a late server
  delay from issuing an early retry. Every reusable `BaseClient` retry wait is
  capped by its positive HTTP-client timeout, or by the 180-second framework
  fallback when that timeout is disabled. The cap does not cancel the
  transport context attached to a successfully returned streaming body.

For every HTTP error status (`>=400`), a `text/html` response is treated as a
transient proxy/transport failure rather than decoded as a provider API
envelope. This cross-provider rule covers CDN and gateway pages at both 4xx and
5xx statuses; the body still remains bounded and excluded from observations.

**Precedence (highest to lowest):**

1. Explicit `WithMaxRetries(n)` / `WithChainMaxRetries(n)` — programmatic call, any non-negative integer including 0
2. `TRUVAG3_AI_RETRY_ATTEMPTS` env var — only positive integers honored
3. Default — `3` for single clients, `0` for chain clients

**To disable retries entirely on a single client**, use `ai.WithMaxRetries(0)` programmatically — the env var path cannot do this because the framework rule rejects `≤ 0`.

See [docs/reference/ENVIRONMENT_VARIABLES_GUIDE.md](../docs/reference/ENVIRONMENT_VARIABLES_GUIDE.md#ai-configuration) for the env var documentation.

### Metrics for Failover

When telemetry is initialized, the chain client should emit:

```go
// On failover
telemetry.Counter("ai.chain.failover",
    "module", telemetry.ModuleAI,
    "status", "attempted",
    "reason", "server_error")

// On complete failure
telemetry.Counter("ai.chain.exhausted",
    "module", telemetry.ModuleAI,
    "status", "exhausted",
    "reason", "rate_limit")
```

Chain entry names and from/to transitions are recorded on correlated logs and
spans, not metric labels. Entry names are application-defined and would create
unbounded time series if used as metric dimensions.

---

## AI Agent and AI Tool

### AIAgent (Active Orchestrator)

```go
type AIAgent struct {
    *core.BaseAgent               // Has discovery capability
    AI              core.AIClient // AI client for processing
}

// Can discover and coordinate other components
func (a *AIAgent) DiscoverAndOrchestrate(ctx context.Context, query string) (string, error) {
    // 1. Use AI to understand intent
    // 2. Discover available components via a.Discover()
    // 3. Use AI to plan component usage
    // 4. Execute plan
    // 5. Synthesize response
}
```

### AITool (Passive Service)

```go
type AITool struct {
    *core.BaseTool    // NO discovery capability
    aiClient core.AIClient
}

// Can only process requests, cannot discover
func (t *AITool) ProcessWithAI(ctx context.Context, input string) (string, error) {
    response, err := t.aiClient.GenerateResponse(ctx, input, nil)
    if err != nil {
        return "", err
    }
    return response.Content, nil
}
```

This is a simplified ownership example. The concrete `AITool.ProcessWithAI`
implementation also supplies its own model/options and emits correlated logs;
it does not discover or orchestrate other services.

### When to Use Each

| Component | Use Case | Example |
|-----------|----------|---------|
| **AIAgent** | Orchestration requiring discovery | Research agent coordinating multiple tools |
| **AITool** | Single-purpose AI capability | Translation tool, Summarization tool |
| **Raw AIClient** | Direct API access | Custom integration |

---

## Logging and Telemetry

### Logging Guidelines

**Where to Log** (all logging uses `core.Logger`):

| Location | Log Level | What to Log |
|----------|-----------|-------------|
| `client.go` | INFO | Client creation, provider selection |
| `registry.go` | INFO/DEBUG | Provider detection, auto-selection |
| `providers/*/factory.go` | INFO | Provider initialization |
| `providers/*/client.go` | INFO/DEBUG | Request/response, errors |
| `providers/base.go` | DEBUG/INFO/WARN | First-attempt success, retry recovery, retries and failures |
| `chain_client.go` | INFO/WARN | Failover events |
| `ai_agent.go` | INFO | Orchestration phases |

**Structured Log Fields**:

```go
// Standard fields for AI operations
logger.InfoWithContext(ctx, "AI request initiated", map[string]interface{}{
    "operation":     "ai_request",        // Operation type
    "provider":      "openai",            // Provider name
    "model":         "gpt-4",             // Semantic model, never a deployment
    "prompt_length": len(prompt),         // Input size
    "max_tokens":    1000,                // Token limit
})

logger.InfoWithContext(ctx, "AI response received", map[string]interface{}{
    "operation":         "ai_response",
    "provider":          "openai",
    "model":             "gpt-4", // Semantic model from the request report
    "prompt_tokens":     usage.PromptTokens,
    "completion_tokens": usage.CompletionTokens,
    "duration_ms":       duration.Milliseconds(),
    "status":            "success",
})
```

Provider request logs are request-scoped and therefore use the context-aware
logger methods. AI observation helpers also attach a nonempty `request_id` from
telemetry baggage with core request context as fallback, preserving correlation
when telemetry is disabled; the logger context supplies trace correlation when
available. Every log retains a stable `operation`; error logs also use a bounded
`error_type` and a sanitized `error` value. Provider clients never log
prompt text, system prompts, generated content, serialized request/response
bodies, credentials, credential scopes, complete endpoint URLs, query values,
or route-owned deployment/publisher-model identifiers. Prompt and response
lengths and token counts are safe metadata. The optional application-controlled
`LLMCallRecorder` is a separate debug-capture facility and is not permission for
provider/common logs to record content. `InstrumentedAIClient` sanitizes the
observation-only `LLMCallRecord.Error` string before calling a recorder; a
recorder stores that field verbatim and does not parse provider payloads.

### Telemetry Guidelines

**Metrics to Emit** (using `telemetry` module):

| Metric | Type | Labels | Purpose |
|--------|------|--------|---------|
| `ai.request.duration_ms` | Histogram | module, provider, status | Latency tracking |
| `ai.request.total` | Counter | module, provider, status | Logical request counts from the response-metric helper |
| `ai.tokens.used` | Counter | module, provider, type (`input` or `output`) | Reported token usage |
| `ai.chain.failover` | Counter | module, status/reason | Failover frequency; provider/entry identities remain in logs and spans |
| `ai.chain.attempt` | Counter | module, status | Chain-entry outcomes, separate from wire retries |

Metric labels are deliberately bounded. Semantic model identity belongs in
logs, reports, and spans, where it remains distinguishable from the wire
deployment. Neither semantic model strings nor provider-reported wire model,
deployment, route identity, credential scope, endpoint, request ID, or tenant
identity is added as a provider metric label. This also prevents an Azure
deployment or Vertex publisher-model ID returned in `AIResponse.Model` from
silently becoming a time-series dimension.

**Implementation Pattern**: provider completion uses the shared metadata helper
once for a successful logical response, not once per HTTP attempt. The helper
emits the unified request/token metrics as well as the context-aware response
log. Do not add a second set of counters around it. Failures remain visible in
failed spans and bounded error logs; the table is not a promise of a separate
`ai.request.errors` metric.

```go
// In the provider's successful-response completion path:
c.LogResponseMetadata(ctx, providers.ResponseObservation{
    Provider:      "openai",
    ProviderAlias: c.getProviderName(),
    SemanticModel: semanticModel,
    Usage:         response.Usage,
    Duration:      time.Since(started),
})
```

### Component Filtering

All AI module logs should use the `framework/ai` component:

```go
// In factory.go
if config.Logger != nil {
    if cal, ok := config.Logger.(core.ComponentAwareLogger); ok {
        config.Logger = cal.WithComponent("framework/ai")
    }
}
```

This enables filtering:
```bash
kubectl logs ... | jq 'select(.component == "framework/ai")'
```

---

## Configuration System

### Configuration Hierarchy

Priority order (highest to lowest):

```
1. Explicit options     → ai.WithAPIKey("sk-...")
2. Provider-specific    → OPENAI_API_KEY, ANTHROPIC_API_KEY, OPENROUTER_API_KEY
3. TRUVAG3 prefixed      → TRUVAG3_AI_PROVIDER
4. Defaults             → "auto" detection
```

### Configuration Options

```go
client, err := ai.NewClient(
    // Provider selection
    ai.WithProvider("openai"),           // Explicit provider
    ai.WithProviderAlias("openai.groq"), // OpenAI-compatible service

    // Credentials
    ai.WithAPIKey("sk-..."),             // API key
    ai.WithBaseURL("https://..."),       // Custom endpoint

    // Model configuration
    ai.WithModel("gpt-4"),               // Model selection
    ai.WithTemperature(0.7),             // Generation temperature
    ai.WithMaxTokens(1000),              // Token limit

    // Connection settings
    ai.WithTimeout(300 * time.Second),   // Explicit request timeout override
    ai.WithMaxRetries(3),                // Retry count

    // Observability
    ai.WithLogger(logger),               // Logger instance
)
```

### Request-Capable Construction

`NewRequestClient` is the additive construction path for presence-aware
`core.AIRequest` calls and provider request policies. Every existing
`AIOption` also satisfies `ClientOption`, so provider, model, retry, logging,
and telemetry configuration is shared with `NewClient`:

```go
requestClient, err := ai.NewRequestClient(
    ai.WithProvider("anthropic"),
    ai.WithModel("default"),
    ai.WithRequestRules(core.AIProviderPatch{
        Name:    "application-anthropic-sampling-policy",
        Version: "1",
        Selector: core.AIProviderSelector{
            Provider: "anthropic",
            Surface:  "messages",
            Model:    "claude-sonnet-5-*",
        },
        Remove: []string{"/temperature", "/top_p", "/top_k"},
    }),
    ai.WithCompatibilityMode(requestpolicy.CompatibilityStrict),
)
if err != nil {
    return err
}

request := core.NewAIRequest(prompt, "planning")
request.Generation.MaxTokens = core.SetAIParameter(4000)
result, err := requestClient.Generate(ctx, request)
```

Application rules must have stable `Name` and `Version` identities. Patch
`Set` values are JSON-native, and body paths use RFC 6901 JSON Pointer syntax.
`WithRequestMiddleware` accepts constrained middleware that may edit only the
provider draft exposed through `requestpolicy.RequestEditor`. Middleware must
be concurrency-safe; it produces a reusable policy fingerprint only when it
implements `requestpolicy.StableRequestMiddleware` and explicitly declares
stable semantics.

The built-in provider adapters can compute a policy and route fingerprint
before execution. This check is called preflight. Each method prepares an
isolated request without acquiring credentials or invoking the provider.
The operation can select different rules or routes, so use the matching
method for each call.

| Call | Optional interface | Preflight method |
|---|---|---|
| `Generate` | `core.AIRequestFingerprinter` | `RequestFingerprint` |
| `Stream` | `ai.StreamRequestFingerprinter` | `StreamRequestFingerprint` |

Instrumentation and circuit breakers delegate both methods without recording a call. The
instrumentation wrapper supplies a legacy adapter identity only for buffered
requests that the legacy client can represent faithfully.

The chain hashes each entry's name and fingerprint in failover order.
Streaming and buffered calls have separate identities. A successful call
gets a stable chain fingerprint only if every entry returned a stable
fingerprint for that operation and the selected entry's report matches its
preflight value. If any check fails, callers must bypass cache reads and
writes. An unstable fingerprint alone does not prevent execution.
See the [streaming regression test](providers/stream_fingerprint_test.go).

OpenRouter requests are fingerprint-unstable when their resolved model begins with
`openrouter/` or `~`, or when policy leaves a non-empty native `models` fallback
list. Thus one such OpenRouter entry makes the entire failover chain
cache-ineligible even when every other entry is a stable concrete
OpenAI/Anthropic model. An explicit concrete OpenRouter model outside those
dynamic forms remains eligible. Provider-local invocation viability checks that do not change
semantic policy or route identity run after fingerprint preparation. A
deterministic failure at that later boundary may therefore return a stable
request report and permit chain failover without disabling cache identity for
the healthy entry; a dynamic resolver failure remains fingerprint-unstable.

`NewRequestClient` never silently discards integration behavior. A legacy
factory may be used only when no integration options are supplied and its
client already implements `core.AIRequestClient`. OpenAI, Azure OpenAI,
Anthropic, and Gemini have built-in request adapters, and Bedrock provides one
behind its build tag. Providers without a request adapter return
`core.ErrAIRequestFeatureUnsupported`.

### Anthropic Cost-Focused Alias Refresh

The Anthropic catalog maps `fast` to `claude-haiku-5-5`, `smart`/`code`/`vision`
to `claude-opus-5-5`, and `premium` to `claude-fable-5-2`. Fable 5.2 matched
Fable 5 on the bounded travel evaluations and lowered their estimated cost.
Its standard input and output rates are $8 and $40 per million tokens.
`default` uses Sonnet 5, which accepts existing native disabled-thinking
requests. Sonnet 5.5 remains available by explicit model ID.
This is provider-owned configuration, not orchestration routing. Nonempty
environment overrides and explicit model pins retain precedence. Vertex Claude
resolvers receive the new semantic IDs; publisher/deployment mappings remain
application-owned. Bedrock and OpenRouter catalogs are independent and unchanged.

Haiku 5.5 joins the existing built-in sampling-omission table with a narrow
family-boundary prefix. Opus 5.5 already matches the Opus 5 rule. Policy order,
Compatible/Strict handling, application patch seams and request-report/log/span
adjustment reporting remain unchanged. Existing resolved-model and policy-rule
fingerprints represent the migration; the added built-in rule participates in
the policy identity only when it matches. Unrelated concrete model identities
are unchanged. No separate global identity bump is needed.
No new dependency, prompt transformation, retry behavior, budget multiplier,
effort default or native-tool lifecycle is introduced. Old Haiku 4.5 pins retain
their sampling behavior. Unknown model handling is unchanged.

Adaptive thinking and changed native extra contracts require adopter review;
exact configured budgets are not silently raised. See the
[migration and verification scope](README.md#anthropic-october-2026-alias-refresh).

### Gemini GenerateContent and Claude Messages controls

**Gemini model selection and routing**

| Concern | Contract |
|---|---|
| `default` alias | Stable `gemini-4-neon` |
| `fast` and `vision` aliases | `gemini-3.5-flash-lite` |
| Configured alias override | Takes precedence over the built-in mapping |
| Generation URL | Preserves the selected exact model ID |
| Verified Google-side reroute | Uses successor capabilities on the native endpoint |
| Custom route | Retains its exact-ID compatibility rules |
| Fingerprint | Includes the resolved model and dated capability snapshot identity |

The November 23 acceptance run verified a tool-assisted travel request and
bounded JSON extraction on Flash-Lite. A separate native vision check extracted
all four expected chart counts. Flash-Lite is Google's migration target for
2.5 Flash. [Neon model card](https://aistudio.google.com/docs/models/gemini-4-neon)

The dated capability snapshot distinguishes Google-side reroutes from endpoint
retirements. The native 2.5 Flash URL uses 3.5 Flash-Lite capabilities. The
2.5 Pro URL returned HTTP 404 in the December 2 probe and retains its exact-ID
rules. Gemini validates effort, tier, schema envelope, and method-specific
output limits after request policy. Both methods protect `store=false`.

| Model | Buffered REST output ceiling | Streaming ceiling |
|---|---:|---:|
| Gemini 4 Carbon/Argon | 32,768 | 65,536 |
| Gemini 4 Hydrogen/Neon | 65,536 | 65,536 |

**Gemini completion and replay**

```text
GenerateContent / streamGenerateContent
  ├─ candidate result → preserve finish value (including CONTINUATION)
  └─ prompt block     → preserve block reason and usage; end failover

streamGenerateContent
  → select candidate index zero → collect finish → collect trailing usage
```

The adapter performs one generation call. EOF or `[DONE]` before completion
returns an error. Failure after visible text, a prompt block, or the selected
candidate's finish returns the partial result with
`core.ErrStreamPartiallyCompleted`. The result retains the reason and usage
received so far and prevents replay even when the candidate has no text.
[Google limits](https://aistudio.google.com/docs/long-decode?generate-content=true) ·
[GenerateContent response](https://aistudio.google.com/api-reference/generate-content)

**Claude preparation and completion**

| Stage | Contract |
|---|---|
| Portable effort | Translate to `output_config.effort` for the reviewed route and exact semantic model |
| Vertex route | Keep the publisher/deployment ID separate from the semantic model |
| Per-call intent and fingerprint preparation | Work on request-local copies of defaults |
| Final draft validation | Check model-dependent thinking modes and known Fast restrictions |
| Constructor effort | Reject unknown portable values with `core.ErrInvalidConfiguration`. Check the model-specific subset after request policy. |
| Model-specific effort | Direct Messages and Google-managed Vertex validate the same levels for each reviewed semantic model. See the [Claude effort table](../docs/building/AI_PROVIDERS_SETUP_GUIDE.md#configure-claude-effort-and-fast-processing) for exact IDs and supported values. |
| Haiku 4.5 | Omit an inherited portable default and record the adjustment. An explicit nonempty per-call portable effort returns a feature error. |
| Unsupported effective effort or unresolved portable JSON | Return a request-feature error; the chain may try a compatible entry before output |
| Completed HTTP 200 refusal or token limit | Return finish reason and usage, including an empty answer; end failover |
| Successful stream | Require `message_stop` |
| Interrupted stream after text or stop reason | Preserve partial result and prevent failover |
| Token budget | Provider caps and reasoning defaults never increase the application's budget |

Prompt usage includes uncached input, cache writes, and cache reads. Usage
details retain cache-read tokens. Streaming replaces each cumulative counter
only when its field is present. Portable output omission removes the matching
sibling from `output_config`; request policy may supply a native schema.

**Shared observation and cache rules**

| Value | Destination or identity rule |
|---|---|
| Served tier | Adapter-normalized `AIResponse.ServiceTier`, provider log, and span |
| Claude served speed | Separate provider log/span field |
| Tier and speed | Excluded from metric labels |
| Effective effort and requested mode | Included in cache identity |
| Gemini text, JSON, enum output | Distinct cache identities. The legacy enum form pairs `text/x.enum` with `responseSchema`. |
| Schema in a versioned rule or patch | Uses that version in cache identity |
| Unversioned schema extras | Unstable preflight; bypass AI-output caching |
| Claude manual thinking budget | Bypass AI-output caching |

See the [provider configuration and schema examples](../docs/building/AI_PROVIDERS_SETUP_GUIDE.md#gemini-and-claude-generation-controls).

### Effective Request-Report Contract

The AI module owns population of provider-effective request evidence. Every
successfully prepared request-aware invocation must expose a sanitized
`core.AIRequestReport`, including when transport or provider execution later
fails. The report describes the logical provider request after built-in
compatibility rules, application rules, middleware, and per-request patches
have run. Orchestration and other consumers must not infer sent values by
interpreting provider-local adjustment paths.

For the portable fields currently consumed by framework debugging:

- `EffectiveTemperature=Set(value)` means that exact value was present in the
  final provider request, including an explicit zero;
- `EffectiveTemperature=Omit` means the final provider request contained no
  temperature field;
- `EffectiveMaxTokens` uses the same `Set`/`Omit` semantics for the provider's
  selected token-limit field; and
- `Inherit` means the adapter cannot report the final field reliably. It is not
  a synonym for absence and must not be used merely because policy changed the
  caller's requested value.

Provider drafts identify their provider-local logical paths through the shared
request-policy projection seam; `requestpolicy.Engine` reads those paths only
after final policy validation and populates the provider-neutral report. A
provider may use different wire names or nesting, but those details remain
inside its adapter. Reports must never contain prompts, system instructions,
raw bodies, credentials, endpoints, query values, or secret adjustment values.

Provider tests must cover exact sent values, explicit zero, removal by policy,
and any model behavior that routinely changes field presence—for example,
Anthropic adaptive-thinking sampling removal. OpenAI-compatible, Azure OpenAI,
Anthropic, Gemini, Bedrock, and every future request-aware provider are subject to this
contract. A provider-parity plan must name these report fields explicitly in
its implementation and verification scope.

Provider authors can add error-capable construction without breaking the
legacy `ProviderFactory` contract:

```go
type ValidatedProviderFactory interface {
    ProviderFactory
    CreateValidated(*AIConfig) (core.AIClient, error)
}

type RequestProviderFactory interface {
    ProviderFactory
    CreateRequestClient(
        *AIConfig,
        ProviderIntegrationConfig,
    ) (core.AIRequestClient, error)
}

type ProviderRequestTimeoutFactory interface {
    ProviderFactory
    DefaultRequestTimeout() time.Duration
}
```

Factories validate and wire configuration only. They do not invoke middleware
or take ownership of application-supplied lifecycle components. The timeout
interface is optional: providers that omit it retain 300 seconds. A positive
factory value applies only to an explicitly selected standalone provider when
the application did not supply a positive `WithTimeout` or `TRUVAG3_AI_TIMEOUT`. Auto-detected clients
and framework-managed chain entries retain the 300-second
framework default; caller-owned `ClientEntry` values remain untouched.

### Enterprise Credentials, Routing, and HTTP Transport

Request-capable providers may also accept application-owned credential,
endpoint, and HTTP transport integrations:

```go
client, err := ai.NewRequestClient(
    ai.WithProvider("anthropic"),
    ai.WithCredentialSource(credentials),
    ai.WithEndpointResolver(routes),
    ai.WithHTTPClient(httpClient),
)
```

`CredentialSource` receives only sanitized request identity plus trusted route
metadata and returns one complete authentication header. It is called after
semantic request policy for every transport attempt, allowing token rotation
without rebuilding the client. An injected credential source takes precedence
over the static provider API key. Credential values and credential scopes are
excluded from request reports, fingerprints, spans, and framework logs.

For simple dynamic headers, `WithAuthHeader(name, callback)` adapts a
concurrency-safe callback into a credential source. Applications that need to
invalidate cached credentials after early revocation should implement
`CredentialRejectionObserver`; Anthropic, Azure OpenAI, Gemini, and OpenAI notify it on
HTTP 401 and 403 before returning the original provider error. Observer
failures are diagnostic and do not replace that error. The providers do not
perform an immediate authentication retry because generation acceptance cannot
generally be proven from an auth response; ordinary provider retry and chain
failover semantics remain intact.

`EndpointResolver` runs after portable request identity and concrete semantic
model resolution, but before provider-draft construction and semantic request
policy. This is the normative order for every provider that accepts the shared
resolver, including Anthropic, Azure OpenAI, Gemini, and OpenAI. It lets a trusted route
supply a deployment or publisher-model identifier needed to construct
protected wire structure without treating that identifier as the semantic
model.

```text
snapshot and validate portable request identity
    -> resolve provider alias and concrete semantic model
    -> validate known semantic capabilities
    -> resolve deterministic endpoint route and deployment
    -> select an explicit, versioned wire profile
    -> build one provider-local policy draft
    -> apply rules, middleware, and per-request patches
    -> validate and encode immutable request semantics
    -> acquire credentials for each transport attempt
    -> send and decode
```

Basic portable-intent, model, and capability validation happens before route
resolution. Application rules, middleware, per-request patches, and final draft
validation happen after it. Consequently, a resolver can be invoked before a
later policy failure, and a route failure takes precedence when both routing
and a downstream policy stage would fail. A resolver receives no policy-edited
body or headers and must not depend on policy having executed.

AI-output caches may evaluate the resolver during fingerprint preflight and
again when a cache miss proceeds to provider execution, so resolver
implementations must be concurrency-safe, side-effect-free, and return a stable
route identity for the same semantic request. For HTTP-backed providers,
`ResolvedEndpoint.URL` is the complete HTTP endpoint. An SDK-native provider may
instead require `URL` to be nil and consume `Deployment` as an opaque SDK
destination. `RouteIdentity` must be a stable, non-secret identifier suitable
for a sanitized report and fingerprint. Resolver-owned URLs and query maps are
cloned before use. Query values, deployment names, and credential scopes are
available to transport/credential integration but are not reported. A
deployment affects an SDK input, body, or path only when an explicitly selected,
typed provider surface consumes it; generic OpenAI and Anthropic routes do not
silently reinterpret `Deployment` as their body model.

An injected `*http.Client` remains caller-owned. The provider shallow-copies
it, preserves its transport, redirect, cookie-jar, and timeout policies, and
uses `http.DefaultTransport` when its transport is nil. The framework request
timeout is a context deadline and does not overwrite the injected client's
timeout. The configured transport sees the final serialized body, route,
eligible application headers, and credential header, so mTLS and signing
transports compose normally.

Anthropic, Azure OpenAI, Gemini, and OpenAI support these HTTP integrations.
Gemini uses the GenerateContent `v1beta` profile, validates complete
`generateContent`/`streamGenerateContent?alt=sse` routes, and attaches static
or dynamic credentials as an attempt-local `x-goog-api-key` header. It never
places credentials in a URL. Every Gemini body pins protected top-level
`store=false`; provider extras and request policy cannot enable Google-side
request storage, background execution, or previous-interaction state. Exact
model capability rows determine thinking levels, token limits, and fields that
current Gemini families forbid; unknown pass-through IDs receive conservative
validation without prefix-based capability inference.

Bedrock
accepts request rules, middleware, and an SDK-destination endpoint resolver. A
Bedrock resolver supplies only the opaque Converse `modelId` through
`Deployment` and a sanitized route identity; it must return no URL, query, or
credential scope. Bedrock deliberately rejects credential sources, injected
HTTP clients, and request headers. AWS credentials, SigV4, service endpoint,
region, and transport remain owned by `aws.Config` and the AWS SDK.

### Reusable Codecs and Native SDK Drafts

Provider policy operates on a logical `requestpolicy.Draft`; it does not require
every provider to use the same transport or wire format. The draft is prepared
once per logical call, policy is applied once, and sync and stream execution are
derived from the resulting semantics.

Provider drafts keep semantic identity separate from wire identity. The
semantic model remains the input to capability lookup, policy selectors,
reports, and compatibility rules. An explicitly selected, versioned wire
profile decides whether a route-owned deployment is emitted as the protected
body model, placed only in the endpoint path, or ignored by that surface. Wire
profiles are selected by provider configuration or an exact provider alias,
never inferred from a hostname or arbitrary URL shape. Credentials remain
outside both profiles and drafts.

`ai/providerkit/openaiwire` is the public extension package for OpenAI-wire
adapters. It provides a Chat Completions codec and an explicit HTTP Responses
codec. Each codec owns:

- construction and validation of the policy-editable request draft;
- encoding the finalized request body;
- decoding synchronous responses and streaming events; and
- normalization of content, finish reasons, and token-usage details.

The codec does not own endpoint selection, credentials, retries, provider
identity, logging, or telemetry. The stock OpenAI provider composes those
concerns around the codec. Application-local and third-party enterprise adapters
may reuse the codec with their own routing and authentication without registering
as, or masquerading as, the stock OpenAI provider. To preserve the module
dependency direction, `providerkit/openaiwire` imports `core` and
`ai/requestpolicy` but never the root `ai` package.

The hosted-surface extension uses the same composition rule. Azure OpenAI
selects the explicit aliases `azureopenai.v1` and
`azureopenai.classic`. Google-hosted Claude selects `anthropic.vertex` and
reuses the Anthropic Messages semantics with a provider-local typed profile:
the publisher model is route-owned and omitted from the body,
`anthropic_version` is a protected body member, and the Google access token is
attached later through `CredentialSource`. These profiles are request-aware
only; Azure OpenAI additionally disables automatic environment selection and
requires an explicit endpoint resolver.

Bedrock demonstrates the non-HTTP form of the same contract. Its logical
`bedrock.Draft` is evaluated by the shared policy engine and then translated
directly into `bedrockruntime.ConverseInput` or
`bedrockruntime.ConverseStreamInput`. It does not serialize an artificial HTTP
JSON request merely to reuse request policy. The provider and its tests are
compiled only with the `bedrock` build tag; CI has a dedicated tagged build,
race-test, lint, and vulnerability-check path.

Bedrock also follows route-before-draft identity separation. The resolved
semantic model drives policy selectors, normalized results, logs, and request
reports. A resolver-owned deployment is the protected wire `ModelId` only and
may contain a foundation model, inference profile, application inference
profile, or provisioned-model identifier accepted by Converse. Raw wire IDs and
ARNs are excluded from reports, fingerprints, logs, and spans; the stable
sanitized route identity binds the policy fingerprint and may be recorded on the
provider-local span. Without a resolver, the direct route deliberately uses the
semantic model as the wire model and never silently adds a geographic or global
inference-profile prefix. Because the implicit Sonnet 5 default is documented
for direct in-region use only in `us-east-1`, request preparation outside that
region rejects an invocation that would use that implicit default after
per-request model selection. The route-classified viability check runs after
policy/report preparation, so it does not erase a deterministic fingerprint or
poison a failover chain's successful report. An explicit framework client
model, per-request model/profile, or endpoint resolver remains
application-owned and bypasses that guard. Direct package clients declare the
same intent with `Client.SetDefaultModel` during construction. Bedrock route
errors implement the exported, AI-local `AIRequestFailureReasoner` contract and
return `AIRequestFailureReasonRoute`. The chain accepts only exported bounded
reasons and never imports a provider package or inspects an error string.
Generate and streaming attempts, recoveries, aborts, and exhaustion therefore
report `error_type=route`, `failover_reason=route`, and bounded metric
`reason=route` consistently without exposing the raw route error. Caller
cancellation and deadlines retain precedence over a wrapped route marker.
Exhaustion classification comes from the final attempted error; the joined
error is reserved for the caller. A failed final entry emits only the terminal
exhaustion event, never a misleading “trying next” failover event.

One Bedrock-local, boundary-aware, case-insensitive family classifier selects
both sampling mutation and final validation. Sonnet 5 and Opus 4.7/4.8 remove
`temperature`, `top_p`, and `top_k`; Fable 5 removes inherited incompatible
temperature and `top_k` while preserving only `temperature=1` and `top_p` in
`[0.99,1)`. Converse common sampling belongs in `inference_config`.
Case-insensitive legacy `Extra` spellings are canonicalized but remain in
`additional_model_request_fields` while policy runs, so application rules,
middleware, or per-request patches can remove them or explicitly set the
canonical common field and remove the legacy copy. Case-insensitive duplicates
fail closed before policy; final validation rejects every unremediated Fable
temperature/top-p field in the additional container. JSON-decoder
`json.Number` values receive bounded validation in common inference fields.
The complete model-specific additional document is recursively validated
during final draft validation, before the policy report can be marked stable:
empty or malformed numbers, structs, `uintptr`, non-string map keys, cycles,
and non-finite floats fail locally with a path-qualified error. Valid
`json.Number` values are converted to Smithy document numbers immediately
before SDK translation; named signed and unsigned native numeric values remain
numeric. Cycle detection distinguishes legal overlapping slice views from true
recursive cycles.
Models exposed only through a different AWS surface, including the current
Mythos Messages surface, are not classified as Converse models. Resolver
implementations must preserve semantic equivalence: the semantic model drives
policy even when the protected wire deployment is an opaque profile or ARN.

Buffered Converse normalization rejects a reused text-block object before
concatenation. The reviewed SDK can retain the preceding union value for an
unrecognized or null-valued member; accepting it again would invent text. The
guard checks object identity, so distinct blocks with identical text retain
their content. A rejection follows the existing decode-error path: the prepared
request report remains available, and no successful response is recorded.
The provider-local `bedrock-converse-v6` identity invalidates earlier Bedrock
AI-output-cache fingerprints. Streaming retains its event-decoding path.

Provider factories may implement the additive
`ProviderRequestTimeoutFactory` contract when their documented operation
headroom differs from the framework's 300-second default. The root constructor
applies that factory default only to an explicitly selected standalone
provider when neither positive code nor `TRUVAG3_AI_TIMEOUT` overrides it;
Bedrock declares 60 minutes. Auto-detected clients and framework-managed
failover entries retain 300 seconds so a long provider default cannot stall
provider selection. Direct `bedrock.NewClient` construction also retains the
60-minute default, while caller-owned chain clients remain untouched. This
keeps provider-specific operation policy in the provider module while explicit
positive application configuration retains precedence. Zero and negative
durations mean unset; they do not request an unbounded provider call.

Root AI constructors (`NewClient`, `NewRequestClient`, `NewChainClient` and
managed `ProviderEntry` values) validate `TRUVAG3_AI_TIMEOUT` as a positive Go
duration. Positive code wins over environment, then the applicable default.
Invalid present environment values fail construction even with a code override.
Direct provider constructors/factory calls and injected clients remain caller-owned;
`core.Config.LoadFromEnv` does not populate this field. This total provider-call
deadline covers retries and streaming. Earlier caller, phase, auxiliary-stage
or injected HTTP-client deadlines still win. Token ceilings do not imply a
completion-time guarantee: no throughput-derived or idle-only deadline is added,
and deadline/cancellation failover remains unchanged.

The Bedrock-specific embedding helper defaults to Titan Text Embeddings V2
(`amazon.titan-embed-text-v2:0`, 1024 dimensions by default). The exported
`ModelTitanEmbedV1` constant exists only as an explicit migration pin for
1536-dimensional V1 stores. A per-call V1 pin discards inherited V2-only client
defaults, while V2 dimensions or normalization explicitly supplied on that
same call are rejected before SDK invocation (zero dimensions remains an
explicit omission). Boundary-aware recognition also covers recognizable V1
variants and foundation-model ARNs. The framework never mixes or migrates
vector-store dimensions implicitly. `WithoutEmbeddingNormalization` explicitly
omits an inherited V2 normalization setting for one call. Embedding spans use
only the bounded V1 or V2 semantic family and never a route-owned model ID or
ARN.

| Built-in provider | Policy surface | Request rules/middleware | HTTP integration seams |
|-------------------|----------------|--------------------------|------------------------|
| Anthropic and `anthropic.vertex` | Messages / Vertex publisher prediction | Yes | Yes |
| Azure OpenAI v1/classic | Profiled Chat Completions | Yes | Yes; resolver required |
| Native OpenAI | Chat Completions for Standard and Fast, HTTP Responses for Ultrafast | Yes | Yes |
| OpenAI-compatible aliases | Chat Completions via `openaiwire` | Yes | Yes |
| Bedrock (`bedrock` build tag) | Converse SDK draft | Yes | SDK destination resolver only; AWS SDK owns HTTP, credentials, signing, and region |
| Gemini | GenerateContent `v1beta` | Yes | Yes |

### Common Logical Instrumentation

Clients returned by `NewClient` and `NewRequestClient` are decorated by the
common `InstrumentedAIClient`. The decorator preserves the stable
`core.AIClient` surface, exposes the additive request capability, and creates
one logical parent span for each call:

```text
ai.generate or ai.stream
    └── provider-local preparation / execution span
        └── ai.http_attempt (one per transport attempt)
```

The logical span owns normalized duration, provider/model/surface identity,
token usage, and policy adjustment paths. It does not record
prompts, system prompts, generated content, serialized provider request or
response bodies, credentials, credential scopes, complete endpoint URLs, query
values, or route-owned deployments. Provider transports continue to own
network-attempt spans. A provider-local span may record the resolved semantic
model, bounded surface, sanitized stable route identity, status code, durations,
token counts, and a bounded error classification. Errors recorded on common or
provider-local spans use sanitized messages rather than raw provider response
material.

Orchestration emits exactly one `ai.request.prepared` event on its active phase
span for every effective invocation, including provider failures that return no
sanitized report. The event always contains bounded effective identity,
stability, adjustment count, and `ai.request.reported`; provider, alias,
surface, and operation are present only when a report exists, and the
fingerprint appears only when stable. It never contains prompt, body, endpoint,
or credential data. Providers return reports when preparation succeeded but do
not emit this orchestration-owned event themselves.

Because the registered-provider constructors return the common decorator,
code that needs a concrete provider type should construct that provider
directly. Ordinary framework code should depend on `core.AIClient` or
`core.AIRequestClient`.

### Environment Variable Reference

| Variable | Provider | Description |
|----------|----------|-------------|
| `OPENAI_API_KEY` | OpenAI | API key |
| `OPENAI_BASE_URL` | OpenAI | Custom endpoint |
| `ANTHROPIC_API_KEY` | Anthropic | API key |
| `GOOGLE_API_KEY` | Gemini | Preferred API key; wins when both Gemini variables are set |
| `GEMINI_API_KEY` | Gemini | Fallback API key |
| `AWS_REGION` | Bedrock | AWS region |
| `DEEPSEEK_API_KEY` | OpenAI.DeepSeek | API key |
| `GROQ_API_KEY` | OpenAI.Groq | API key |
| `XAI_API_KEY` | OpenAI.xAI | API key |
| `TOGETHER_API_KEY` | OpenAI.Together | API key |
| `QWEN_API_KEY` | OpenAI.Qwen | API key |

---

## Integration Patterns

### Pattern 1: Direct Client Usage

```go
import (
    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"
)

func main() {
    client, err := ai.NewClient(
        ai.WithProvider("openai"),
        ai.WithModel("gpt-4"),
    )
    if err != nil {
        log.Fatal(err)
    }

    response, err := client.GenerateResponse(ctx, "Hello!", nil)
}
```

### Pattern 2: With Framework Integration

```go
import (
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/ai"
    "github.com/truvaagents/truva-g3/telemetry"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"
)

func main() {
    // Initialize telemetry
    telemetry.Initialize(telemetry.UseProfile(telemetry.ProfileProduction))
    defer telemetry.Shutdown(context.Background())

    // Create agent with AI
    agent, err := ai.NewAIAgent("research-agent", os.Getenv("OPENAI_API_KEY"))
    if err != nil {
        log.Fatal(err)
    }

    // Create framework
    framework, err := core.NewFramework(agent,
        core.WithLogger(logger),
        core.WithDiscovery(true, "redis"),
    )

    // Run
    framework.Run(context.Background())
}
```

### Pattern 3: Multi-Provider with Failover

```go
import (
    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"
    _ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
)

func main() {
    // Option A: Explicit chain order
    chain, err := ai.NewChainClient(
        ai.WithProviderChain("openai", "anthropic"),
        ai.WithChainLogger(logger),
    )

    // Option B: Auto-detect from environment (discovers all available providers)
    chain, err := ai.NewChainClient(
        ai.WithChainLogger(logger),
    )

    if err != nil {
        log.Fatal(err)
    }

    // Automatically fails over if first provider is unavailable
    response, err := chain.GenerateResponse(ctx, prompt, nil)
}
```

---

## Common Pitfalls

### Pitfall 1: Forgetting Provider Import

**Problem**:
```go
import "github.com/truvaagents/truva-g3/ai"
// Missing: _ "github.com/truvaagents/truva-g3/ai/providers/openai"

client, err := ai.NewClient(ai.WithProvider("openai"))
// Error: provider 'openai' not registered
```

**Solution**:
```go
import (
    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"  // Add blank import
)
```

### Pitfall 2: Nil Logger in Factory

**Problem**:
```go
// In factory.go (BROKEN)
func (f *Factory) Create(config *ai.AIConfig) core.AIClient {
    var logger core.Logger  // Nil!
    return NewClient(apiKey, baseURL, config.ProviderAlias, logger)
}
```

**Symptom**: Silent failures, no logging from provider.

**Solution**:
```go
func (f *Factory) Create(config *ai.AIConfig) core.AIClient {
    logger := config.Logger
    if logger != nil {
        if cal, ok := logger.(core.ComponentAwareLogger); ok {
            logger = cal.WithComponent("framework/ai")
        }
    }
    return NewClient(apiKey, baseURL, config.ProviderAlias, logger)
}
```

### Pitfall 3: Missing Error Handling

**Problem**:
```go
client, _ := ai.NewClient()  // Ignoring error
response, _ := client.GenerateResponse(ctx, prompt, nil)  // Panic if client is nil
```

**Solution**:
```go
client, err := ai.NewClient()
if err != nil {
    log.Fatalf("Failed to create AI client: %v", err)
}

response, err := client.GenerateResponse(ctx, prompt, nil)
if err != nil {
    // Handle error appropriately
}
```

### Pitfall 4: Using Auto-Detection in Production

**For single clients** — auto-detection picks ONE provider, which could change if env vars change:
```go
// Potentially surprising in production - provider could change unexpectedly
client, _ := ai.NewClient()  // Uses auto-detection → picks single best provider
```

**Solution for single client**:
```go
// Explicit provider selection in production
client, _ := ai.NewClient(
    ai.WithProvider("openai"),  // Explicit
    ai.WithModel("gpt-4"),      // Explicit
)
```

**For chain clients** — auto-detection is safe because it builds a **failover list of ALL available providers**, which is the intended production use case:
```go
// Safe for production - builds failover chain from all available providers
chain, _ := ai.NewChainClient(ai.WithChainLogger(logger))
// All detected providers become failover targets, ordered by priority
```

Use explicit `WithProviderChain(...)` when you need deterministic ordering that doesn't change with environment.

---

## Troubleshooting Guide

### Issue: "provider not registered"

**Diagnostic**:
```go
// Check registered providers
providers := ai.ListProviders()
fmt.Printf("Registered providers: %v\n", providers)
```

**Common Causes**:
1. Missing blank import for provider package
2. Build tags excluding provider (e.g., `//go:build bedrock`)

**Solution**: Add blank import:
```go
import _ "github.com/truvaagents/truva-g3/ai/providers/openai"
```

### Issue: "no provider detected in environment"

**Diagnostic**:
```go
info := ai.GetProviderInfo()
for _, p := range info {
    fmt.Printf("%s: available=%v, priority=%d\n", p.Name, p.Available, p.Priority)
}
```

**Common Causes**:
1. API key environment variables not set
2. Using auto-detection with no configured providers

**Solution**: Set required environment variables or use explicit configuration.

### Issue: Silent Failures (No Logs)

**Diagnostic**:
```go
// Check if logger is being passed
client, _ := ai.NewClient(
    ai.WithLogger(myLogger),  // Ensure logger is passed
)
```

**Common Causes**:
1. Logger not passed to `NewClient`
2. Factory not propagating logger to client
3. A custom factory does not propagate the configured logger

**Solution**: Ensure logger propagation through factory chain.

### Issue: Chain Client Exhausts All Providers

**Diagnostic**: Check logs for failover sequence.

**Common Causes**:
1. All providers have same underlying issue (invalid API key)
2. Request is malformed (true 4xx client errors don't trigger failover; transient proxy 4xx errors with `IsTransient() == true` do)

**Solution**:
- Verify API keys for all providers in chain
- Check if error is client error (4xx) vs server error (5xx)

---

## Version History

| Version | Date | Changes |
|---------|------|---------|
| 1.30 | 2026-12-16 | Added native GPT-6.3 Astra support, changed the OpenRouter default to DeepSeek V4.1 Flash 1214, and separated streaming and buffered fingerprint checks. |
| 1.29 | 2026-11-23 | Document Gemini and Claude model aliases, reasoning and processing controls, structured output, streaming completion, and cache behavior. |
| 1.28 | 2026-11-21 | Add native OpenAI GPT-6.2 and GPT-6.1 Terra contracts, processing tiers, and stateless Ultrafast text streaming with separate reasoning summaries and reported tier metadata |
| 1.27 | 2026-11-03 | Reject ambiguous SDK-reused Bedrock text blocks through the existing decode-error/report path; preserve distinct repeated text and advance the provider-local cache identity to v6 |
| 1.26 | 2026-10-17 | Set only OpenRouter default/smart aliases to DeepSeek v4.1 Flash and GLM 5.3; declare independently reviewed exact GLM 5.3 JSON-object support only; document concrete-alias cache eligibility under existing rules; preserve fast/code, exact router pass-through, environment overrides and budget contracts |
| 1.25 | 2026-10-14 | Preserve buffered decoder and observed reader cause identity; distinguish clean-EOF JSON decoding from actual read failures; classify credible OpenRouter 408 for bounded recovery while retaining status; deduplicate expired attempt-context causes and document terminal provider-call deadlines and stream no-replay |
| 1.24 | 2026-10-11 | Classify deterministic local policy failures as caller configuration for breaker health, preserving middleware causes; clarify quota HTTP 429 same-provider stop versus chain failover |
| 1.23 | 2026-10-09 | Close decoded-success log parity gap with successful-attempt duration; preserve retry, payload and metric ownership; refresh provider factory/constructor examples against the request-aware implementation |
| 1.22 | 2026-10-08 | Bound derived reasoning headroom before Strict intent checks; retain over-cap base rejection and final capacity validation; add capacity-only native GPT-5.6 Sol and routed GPT-5.6 Luna rows; report/fingerprint the bounded-headroom contract |
| 1.21 | 2026-10-08 | Provider-reviewed default-reasoning budget fact with report/cache identity; root AI timeout environment wiring and fail-fast validation; effort, routing, caller deadlines and retry/failover contracts preserved |
| 1.20 | 2026-10-08 | Fingerprint active reasoning multipliers; unify exact numeric token validation/reporting; prevent legacy token-product overflow; preserve raw wire numeric representations |
| 1.19 | 2026-10-08 | General request default 5m; default reasoning multiplier 3x including supported OpenRouter effort; reviewed exact-model output ceilings through Compatible/Strict rules; explicit scaling, retry ownership and final-wire reporting preserved |
| 1.18 | 2026-10-07 | Cost-focused Anthropic Haiku 5.5 and Opus 5.5 aliases; reuse sampling policy for Haiku, preserve overrides and budgets, document Vertex mapping and adaptive-thinking migration |
| 1.17 | 2026-10-07 | Set native OpenAI and OpenRouter fast aliases to GPT-6 Luna; reuse existing compatibility policies, preserve explicit/environment overrides and budgets, cover shared Azure semantic resolution |
| 1.16 | 2026-10-07 | Change only OpenAI's general default alias to GPT-6.1 Sol; preserve other roles/providers, environment and concrete overrides, and document inherited-call/Azure semantic-resolution impact |
| 1.15 | 2026-10-07 | Native GPT-6.1 Sol family classification (hyphen-suffixed variants/snapshots) and independent exact OpenRouter contract; routed v3 guard preserves typed/named maps, validates reasoning siblings and rejects disabled reasoning/conflicting controls; preserve overrides, privacy, reports and unrelated provider behavior |
| 1.14 | 2026-10-05 | Respect explicit reasoning-effort omission before codec-default budget/sampling preparation; version only omission identities and preserve final-wire budget reporting |
| 1.13 | 2026-10-04 | Additive completion facts, separate final/reasoning channels by default, explicit legacy compatibility, response-policy fingerprints and reasoning-channel no-replay |
| 1.12 | 2026-09-30 | Opt-in decoded-attempt composition shares one provider retry budget; OpenAI-compatible adoption, transport-only adapter compatibility, per-attempt usage/status and stream no-replay boundaries |
| 1.11 | 2026-09-28 | Scoped OpenRouter Luna metadata/sampling compatibility using the existing policy engine; documented pre-policy validation boundary; inherited-default reasoning omission diagnostics and report parity for OpenAI-compatible and direct Azure adapters |
| 1.10 | 2026-09-26 | Added native GPT-6 family compatibility and post-policy validation, declarative family-boundary capability matching, developer overrides, token-ceiling limitations, prompt-cache migration guidance, and bounded three-model live-verification evidence |
| 1.9 | 2026-08-22 | Added the OpenRouter provider contract and priority, application-composed circuit breaking, explicit OpenAI-wire token/response/SSE boundaries, and shared retry, failover, error-sanitization, observability, and cache-identity hardening; corrected the Together endpoint |
| 1.8 | 2026-08-17 | Added Gemini's request-aware GenerateContent profile, static model-capability policy, HTTP integration seams, and corrected orchestration request-evidence semantics |
| 1.7 | 2026-07-23 | Exported the bounded route-failure marker, aligned terminal generate/stream observability and success attributes, removed last-entry failover logs, and moved Bedrock additional-document rejection before stable fingerprinting |
| 1.6 | 2026-07-23 | Split Bedrock semantic fingerprint preparation from invocation viability, made Fable legacy sampling policy-remediable and fail-closed, normalized Bedrock document numbers, added bounded route failover classification, direct-client model intent, and embedding override/semantic-family controls |
| 1.5 | 2026-07-23 | Aligned Bedrock family sampling classification, implicit-region validation, failover-safe timeout scoping, and Titan V1 migration support |
| 1.4 | 2026-07-22 | Added SDK-native Bedrock destination resolution, provider-specific default timeouts, semantic/wire model separation, and bounded route observability |
| 1.3 | 2026-07-22 | Approved route-before-draft hosted-provider lifecycle, semantic/wire identity separation, and bounded provider observability contracts |
| 1.2 | 2026-07-20 | Added request fingerprint delegation, chain composition, and orchestration cache-safety guidance |
| 1.1 | 2026-07-20 | Added request-aware provider status, reusable OpenAI wire codecs, and native Bedrock policy drafts |
| 1.0 | 2025-12-14 | Initial architecture documentation |

---

## Related Documentation

- [Framework Design Principles](../FRAMEWORK_DESIGN_PRINCIPLES.md) - Overall framework architecture
- [Core Module Architecture](../core/ARCHITECTURE.md) - Core module rules
- [Telemetry Architecture](../telemetry/ARCHITECTURE.md) - Telemetry patterns

---

**Remember**: The AI module abstracts away provider complexity while maintaining the framework's architectural principles. When in doubt, favor explicit configuration over auto-detection, and always propagate loggers through the factory chain for production visibility.
