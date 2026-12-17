# AI Providers Setup Guide

Use this guide to choose a provider, configure model aliases and generation
options, and set up failover. It describes the source checkout. Native OpenAI
Ultrafast, the Gemini Neon default, and the Claude effort and Fast controls
are available from `ai/v0.7.0`.
[AI module changelog](https://github.com/truvaagents/truva-g3/blob/main/ai/CHANGELOG.md)

## Table of Contents

- [Developer workflow](#developer-workflow)
- [Configuration map](#configuration-map)
- [Why This Guide Exists](#why-this-guide-exists)
- [The Two Types of AI Clients](#the-two-types-of-ai-clients)
  - [Single Client: The Simple Path](#single-client-the-simple-path)
  - [Chain Client: Production-Grade Resilience](#chain-client-production-grade-resilience)
  - [When to Use Which](#when-to-use-which)
- [Provider Aliases: The Clean Way to Configure](#provider-aliases-the-clean-way-to-configure)
  - [What Problem Do They Solve?](#what-problem-do-they-solve)
  - [Complete Provider Alias Reference](#complete-provider-alias-reference)
  - [How Auto-Configuration Works](#how-auto-configuration-works)
- [Model Aliases: Portable Model Names](#model-aliases-portable-model-names)
  - [The Model Name Problem](#the-model-name-problem)
  - [Standard Model Aliases](#standard-model-aliases)
  - [Environment Variable Overrides](#environment-variable-overrides)
  - [How Model Resolution Works](#how-model-resolution-works)
- [Understanding Failover Behavior](#understanding-failover-behavior)
  - [How Chain Client Decides to Failover](#how-chain-client-decides-to-failover)
  - [Why Authentication Errors Allow Failover](#why-authentication-errors-allow-failover)
  - [The Options Isolation Problem (And How We Solved It)](#the-options-isolation-problem-and-how-we-solved-it)
- [Operational Scenarios](#operational-scenarios)
  - [Scenario 1: Local Development with Ollama](#scenario-1-local-development-with-ollama)
  - [Scenario 2: Development with Cloud Providers](#scenario-2-development-with-cloud-providers)
  - [Scenario 3: Staging Environment](#scenario-3-staging-environment)
  - [Scenario 4: Production with High Availability](#scenario-4-production-with-high-availability)
  - [Scenario 5: Cost-Optimized Production](#scenario-5-cost-optimized-production)
  - [Scenario 6: Privacy-First Deployment](#scenario-6-privacy-first-deployment)
  - [Scenario 7: Multi-Region Deployment](#scenario-7-multi-region-deployment)
- [Kubernetes Deployment](#kubernetes-deployment)
  - [Managing API Keys with Secrets](#managing-api-keys-with-secrets)
  - [Managing Model Aliases with ConfigMaps](#managing-model-aliases-with-configmaps)
  - [Same Image, Different Behavior](#same-image-different-behavior)
  - [Rolling Updates Without Downtime](#rolling-updates-without-downtime)
- [Troubleshooting Common Issues](#troubleshooting-common-issues)
  - [Issue 1: "No Providers Available" Error](#issue-1-no-providers-available-error)
  - [Issue 2: Wrong Model Being Used](#issue-2-wrong-model-being-used)
  - [Issue 3: Failover Not Working](#issue-3-failover-not-working)
  - [Issue 4: Model Not Found After Failover](#issue-4-model-not-found-after-failover)
  - [Issue 5: Unexpected Provider Being Used](#issue-5-unexpected-provider-being-used)
  - [Issue 6: Ollama Is Configured but Cloud Providers Still Win](#issue-6-ollama-is-configured-but-cloud-providers-still-win)
  - [Issue 7: Concrete Model Name Breaks Chain Failover](#issue-7-concrete-model-name-breaks-chain-failover)
  - [Issue 8: Streaming Text Arrives but the Request Does Not Finish Immediately](#issue-8-streaming-text-arrives-but-the-request-does-not-finish-immediately)
- [Debugging and Observability](#debugging-and-observability)
  - [Enabling Debug Logging](#enabling-debug-logging)
  - [Understanding AI Module Logs](#understanding-ai-module-logs)
  - [Tracing AI Requests in Jaeger](#tracing-ai-requests-in-jaeger)
- [Advanced Configuration](#advanced-configuration)
  - [Portable Fields vs Provider-Specific Escape Hatches](#portable-fields-vs-provider-specific-escape-hatches)
  - [Stream answers and handle partial results](#stream-answers-and-handle-partial-results)
  - [Request-Aware and Custom Integrations](#request-aware-and-custom-integrations)
  - [OpenAI Fast and Ultrafast processing](#openai-fast-and-ultrafast-processing)
  - [Gemini and Claude generation controls](#gemini-and-claude-generation-controls)
  - [AWS Bedrock SDK-Native Routing](#aws-bedrock-sdk-native-routing)
  - [Anthropic Sampling Compatibility](#anthropic-sampling-compatibility)
  - [Request Timeouts](#request-timeouts)
  - [Reasoning Model Support](#reasoning-model-support)
  - [Wire the client into an agent](#wire-the-client-into-an-agent)
  - [Orchestration Model Overrides](#orchestration-model-overrides)
- [Quick Reference](#quick-reference)
  - [Environment Variable Cheat Sheet](#environment-variable-cheat-sheet)
  - [Decision Tree: Which Client Type?](#decision-tree-which-client-type)
  - [Error Classification Reference](#error-classification-reference)

---

## Developer workflow

For native OpenAI, Gemini, and Claude, follow this path. Advanced enterprise
integration stays in the linked guide; you do not need to implement a provider
to use the options below.

| Step | What to do | Example or reference |
|---|---|---|
| 1. Register and authenticate | Blank-import the provider package; set its key in the process environment. A Go client does not load `.env` automatically. | [Single client](#single-client-the-simple-path), [provider aliases](#complete-provider-alias-reference) |
| 2. Choose the model | Use a portable alias for failover or a concrete ID for a specific provider. Check example `.env` pins before assuming a framework default. | [Model aliases](#standard-model-aliases) |
| 3. Set generation defaults | Choose effort, output budget, and processing tier independently. A model alias named `fast` is not Fast processing. | [OpenAI](#openai-fast-and-ultrafast-processing), [Gemini and Claude](#gemini-and-claude-generation-controls) |
| 4. Make a request | Set the prompt and system instruction; add JSON or a versioned schema when needed. Check completion before parsing. | [Request-aware calls](#request-aware-and-custom-integrations), [Claude schema function](#claude-json-from-request-to-parsed-answer), [Gemini schema](CUSTOM_AI_PROVIDER_GUIDE.md#versioned-schema-patches) |
| 5. Stream or use failover | Keep partial responses on interruption; scope native settings to their provider. | [Streaming](#stream-answers-and-handle-partial-results), [entry-specific chain](#configure-claude-effort-and-fast-processing) |
| 6. Integrate and deploy | Inject the configured client into orchestration; use the example's `setup.sh`. | [Agent wiring](#wire-the-client-into-an-agent), [travel-agent configuration](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/README.md#ai-provider-settings) |

### Supported scope

These adapters expose text/JSON generation, streaming, model selection,
provider-specific generation controls, usage/completion facts, and the
request-policy integrations documented below. The common request is a prompt
plus generation options; it is not the provider's full SDK.

| Need | Framework path or boundary |
|---|---|
| Discover and call framework tools | The orchestration module owns planning and HTTP tool dispatch; a model's native function-calling API is a separate integration |
| Provider-native tools, multimodal input, managed conversations or background jobs | The common text request/result contract does not implement these lifecycles; an accepted native extra does not establish end-to-end support |
| Embeddings for retrieval | A separate OpenAI-compatible `ai.NewEmbeddingClient` API; generation provider selection does not configure embeddings. See the [embedding API](https://github.com/truvaagents/truva-g3/blob/main/ai/README.md#provider-capabilities) |
| Claude on Google-managed Vertex | Existing `anthropic.vertex` request-aware profile with explicit endpoint/credentials; [hosted setup](CUSTOM_AI_PROVIDER_GUIDE.md). Live verification is unavailable in this workspace |
| Provider prompt caching versus framework AI-output caching | Different mechanisms; [prompt caching](EFFECTIVE_PROMPTS_GUIDE.md#5-prompt-caching-differences) and [output-cache identity](CUSTOM_AI_PROVIDER_GUIDE.md#ai-output-caches) |

## Configuration map

Use this map to locate the supported knobs. Model-specific validation still
applies; a typed field does not imply every model accepts it. The source contracts
are [client options](https://github.com/truvaagents/truva-g3/blob/main/ai/provider.go)
and [request options](https://github.com/truvaagents/truva-g3/blob/main/core/ai_request.go).

| Concern | Client/deployment setting | Per-request setting and details |
|---|---|---|
| Provider, key, base URL | `WithProviderAlias`, `WithAPIKey`, `WithBaseURL`; provider environment variables | Provider selection belongs to the client/chain. Enterprise hooks own dynamic credentials and routing |
| Model | `WithModel`; `TRUVAG3_<PROVIDER>_MODEL_<ALIAS>` | `AIOptions.Model` or `Generation.Model` |
| System instruction | Set it on the request | `AIOptions.SystemPrompt` or presence-aware `Generation.SystemPrompt` |
| Sampling | `WithTemperature` on compatible models | `Generation.Temperature`, `TopP`, `TopK`; native extras in the legacy API. Modern reasoning models may reject or remove these fields |
| Output budget | `WithMaxTokens` | `AIOptions.MaxTokens` or `Generation.MaxTokens`; [budget and headroom rules](#reasoning-shares-the-output-budget) |
| Reasoning effort | `WithReasoningEffort`; OpenAI/Gemini effort environment defaults | `AIOptions.ReasoningEffort` or `Generation.ReasoningEffort`; use the model's supported vocabulary |
| Output format | Native defaults through `WithExtra`, where supported | Portable `ResponseFormat="json"`; provider schemas through versioned patches. Claude JSON requires a schema |
| Processing tier or speed | OpenAI/Gemini tier environment defaults or `WithExtra`; Claude `speed` extra | Legacy per-call `Extra`, or a scoped patch where route selection permits it; [one-call examples](#change-processing-for-one-call) |
| Native body fields and headers | `WithExtra`, `WithHeaders` | Legacy `Extra`/`Headers`, or request patch `Set`/`Remove`/`SetHeaders`/`RemoveHeaders`; protected routing/auth fields cannot be overridden |
| Timeouts and retries | `WithTimeout`, `WithMaxRetries`; `TRUVAG3_AI_TIMEOUT`, `TRUVAG3_AI_RETRY_ATTEMPTS`, `TRUVAG3_AI_RETRY_DELAY` | Caller context can shorten the deadline. Retry delay defaults to one second; [timeout/retry behavior](#request-timeouts) |
| Streaming event size | `TRUVAG3_AI_SSE_EVENT_MAX_BYTES` (default 1 MiB) | Bounds a complete SSE event on supporting HTTP adapters, not the total response |
| Reasoning headroom | `WithReasoningTokenMultiplier`; `TRUVAG3_AI_REASONING_TOKEN_MULTIPLIER` | Scaling profiles only; `1` keeps the requested output cap exact. Gemini/Claude use their native shared output budgets |
| Reasoning as answer fallback | `WithReasoningContentFallback` for compatible codecs | Inspect `ContentSource`; final-answer and reasoning channels are separate. It is not a reasoning-effort control |
| Logs and traces | `WithLogger`, `WithTelemetry` | Pass the incoming context to generation/streaming; inspect `AIResult.RequestReport` and `UsageDetails` |
| Circuit breaking and failover | `WithCircuitBreaker`, `WithChainCircuitBreakerFactory`; `NewChain`/`NewChainClient` | Breakers are application-composed, not automatically enabled. See [chain APIs](../reference/API_REFERENCE.md#newchainclient) |
| HTTP transport | `WithHTTPClient` on supporting request-aware adapters | Inject a caller-owned client for transport instrumentation or tests; its deadlines can shorten the framework timeout |
| Request policy | `WithRequestRules`, `WithRequestMiddleware`, `WithCompatibilityMode` | `AIRequest.Patches`; [policy order, protected fields and Strict mode](CUSTOM_AI_PROVIDER_GUIDE.md#policy-order-and-protected-fields) |
| Credential/route integration | `WithCredentialSource`, `WithAuthHeader`, `WithEndpointResolver` | [Enterprise integration walkthrough](CUSTOM_AI_PROVIDER_GUIDE.md#4-scenario-1-add-enterprise-credentials-and-routing) |

`RetryDelay` and `SSEEventMaxBytes` also have programmatic fields on `ai.AIConfig`,
set through an `ai.AIOption`; there are no dedicated `WithRetryDelay` or
`WithSSEEventMaxBytes` functions. For the normal deployment path, use their
listed environment variables. Claude has no dedicated effort/speed environment
variables in these factories; use client options or provider-scoped patches.

## Why This Guide Exists

In a production system, AI integration is rarely as simple as "call OpenAI and hope for the best." You need to handle:

- **Provider outages**: What happens when OpenAI is down?
- **Budget exhaustion**: What happens when your API quota or spending limit is reached?
- **Cost management**: How do you use cheaper models in development?
- **API key rotation**: How do you change keys without redeploying?
- **Regional routing**: How do you route traffic to regional endpoints (e.g., EU data residency)?

Without a clear strategy, you end up with:
- Hardcoded API keys (security nightmare)
- No failover (single point of failure)
- Different code paths for different environments (maintenance nightmare)

This guide ensures every TruvaG3 deployment handles AI providers in a consistent, production-ready way.

---

## The Two Types of AI Clients

TruvaG3 provides two ways to connect to AI providers. Understanding when to use each is the first decision you'll make.

### Single Client: The Simple Path

A Single Client connects directly to one provider. It's the simplest approach and works great when you don't need failover.

```go
import (
    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"
    "github.com/truvaagents/truva-g3/core"
)

func newDetectedClient() (core.AIClient, error) {
    return ai.NewClient()
}

func newGroqClient() (core.AIClient, error) {
    return ai.NewClient(
        ai.WithProviderAlias("openai.groq"),
        ai.WithModel("smart"),
    )
}
```

**Behind the scenes**, when you call `ai.NewClient()` without arguments:
1. The module checks registered providers in priority order
2. Each provider's `DetectEnvironment()` method checks for API keys
3. The first available provider wins
4. You get a configured client without writing any configuration

**When Single Client makes sense:**
- Development and testing
- Simple applications where downtime is acceptable
- When you're locked into one provider (e.g., enterprise agreement)
- Background jobs where latency isn't critical

### Chain Client: Production-Grade Resilience

A Chain Client tries multiple providers in order until one succeeds. It's the production-ready approach for systems that can't afford downtime.

```go
import (
    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/openai"
    _ "github.com/truvaagents/truva-g3/ai/providers/anthropic"
)

// Option 1: Explicit chain — you control the order
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "anthropic", "openai.groq"),
)

// Option 2: Auto-detect — discovers providers from environment variables
// Builds chain in priority order from whatever API keys are available
client, err := ai.NewChainClient(
    ai.WithChainLogger(logger),
)
// With OPENAI_API_KEY + ANTHROPIC_API_KEY + OPENROUTER_API_KEY +
// GROQ_API_KEY set:
// → chain = ["openai" (1000), "anthropic" (900),
//            "openai.openrouter" (850), "openai.groq" (700)]

// Use it exactly like a single client
response, err := client.GenerateResponse(ctx, "Analyze this data...", nil)
```

**Behind the scenes**, when you make a request:
1. Chain Client tries Provider 1 (OpenAI)
2. If it fails with a retryable error, it tries Provider 2 (Anthropic)
3. If that fails too, it tries Provider 3 (OpenRouter)
4. It then tries Provider 4 (Groq)
5. Returns the first successful response
6. If all fail, returns one joined error containing every annotated entry
   failure (entry name and attempt number)

**Auto-detect provider priorities** (when no explicit chain is specified):

| Provider | Alias | Priority |
|----------|-------|----------|
| OpenAI | `openai` | 1000 |
| Anthropic | `anthropic` | 900 |
| OpenRouter | `openai.openrouter` | 850 |
| Gemini | `gemini` | 800 |
| Groq | `openai.groq` | 700 |
| DeepSeek | `openai.deepseek` | 600 |
| xAI | `openai.xai` | 500 |
| Mistral | `openai.mistral` | 450 |
| Qwen | `openai.qwen` | 400 |
| Together | `openai.together` | 300 |
| Bedrock | `bedrock` | 200 |
| Ollama | `openai.ollama` | 100 |

Bedrock participates only in binaries built with `-tags bedrock`. Ollama
auto-detection requires an explicitly configured loopback `OLLAMA_BASE_URL`
whose `/models` endpoint responds; use an explicit alias for a remote Ollama
endpoint.

**The key insight**: Each provider in the chain resolves model aliases independently. When you pass `Model: "smart"`, OpenAI resolves it to `gpt-5.6-sol`, Anthropic resolves it to `claude-opus-5-5`, and Groq resolves it to `openai/gpt-oss-120b`. You don't need different code for different providers.

### When to Use Which

| Situation | Recommended | Why |
|-----------|-------------|-----|
| Local development | Single Client | Simpler, faster iteration |
| Staging/testing | Chain Client (auto-detect) | Mirrors production env vars, tests failover |
| Production API | Chain Client | High availability is essential |
| Production (deterministic order) | Chain Client (explicit) | Locks failover order regardless of env changes |
| Production (ops-driven) | Chain Client (auto-detect) | Ops controls chain via which API keys are deployed |
| Background processing | Either | Depends on retry strategy |
| Cost-sensitive batch jobs | Chain Client (explicit) | Try cheap providers first in specific order |
| Compliance-restricted | Single Client | May not be allowed to send data to multiple providers |

**The golden rule**: If you'd lose money or users when AI is down, use Chain Client.

---

## Provider Aliases: The Clean Way to Configure

### What Problem Do They Solve?

Before provider aliases, configuring an OpenAI-compatible service looked like this:

```go
// The old, messy way
client, _ := ai.NewClient(
    ai.WithProvider("openai"),
    ai.WithBaseURL("https://api.groq.com/openai/v1"),  // Have to remember this
    ai.WithAPIKey(os.Getenv("GROQ_API_KEY")),          // Different env var
    ai.WithModel("openai/gpt-oss-120b"),               // Provider-specific model
)
```

Every new provider meant remembering URLs, env vars, and model names. And if Groq changed their URL? You'd have to update every project.

**With provider aliases**, it's one line:

```go
// The clean way
client, _ := ai.NewClient(ai.WithProviderAlias("openai.groq"))
```

The framework knows that `openai.groq` means:
- Use `GROQ_API_KEY` for authentication
- Connect to `https://api.groq.com/openai/v1`
- Use Groq's model naming conventions

### Complete Provider Alias Reference

| Alias | Type | Service | Credential configuration | Base URL / route configuration | Default URL |
|-------|------|---------|-----------------|------------------|-------------|
| `openai` | Native | OpenAI | `OPENAI_API_KEY` | `OPENAI_BASE_URL` | `https://api.openai.com/v1` |
| `anthropic` | Native | Anthropic Claude | `ANTHROPIC_API_KEY` | `ANTHROPIC_BASE_URL` | `https://api.anthropic.com/v1` |
| `gemini` | Native request-aware GenerateContent | Google Gemini | `GOOGLE_API_KEY` then `GEMINI_API_KEY` | `GEMINI_BASE_URL` or `EndpointResolver` | `https://generativelanguage.googleapis.com/v1beta` |
| `azureopenai.v1` | Hosted request-aware profile | Azure OpenAI v1 | `CredentialSource`, `WithAuthHeader`, or Azure `WithAPIKey` | Required `EndpointResolver` | Route-owned |
| `azureopenai.classic` | Hosted request-aware profile | Azure OpenAI classic | `CredentialSource`, `WithAuthHeader`, or Azure `WithAPIKey` | Required `EndpointResolver` | Route-owned |
| `anthropic.vertex` | Hosted request-aware profile | Claude on Vertex AI | Google `CredentialSource` or `WithAuthHeader` | Required `EndpointResolver` | Route-owned |
| `bedrock` | Native SDK | AWS Bedrock | AWS SDK default configuration or `WithAWSCredentials` | AWS region/configuration plus optional SDK-destination `EndpointResolver` | Region-owned |
| `openai.groq` | OpenAI-compatible | Groq | `GROQ_API_KEY` | `GROQ_BASE_URL` | `https://api.groq.com/openai/v1` |
| `openai.openrouter` | OpenAI-compatible | OpenRouter | `OPENROUTER_API_KEY` | `OPENROUTER_BASE_URL` | `https://openrouter.ai/api/v1` |
| `openai.deepseek` | OpenAI-compatible | DeepSeek | `DEEPSEEK_API_KEY` | `DEEPSEEK_BASE_URL` | `https://api.deepseek.com` |
| `openai.xai` | OpenAI-compatible | xAI Grok | `XAI_API_KEY` | `XAI_BASE_URL` | `https://api.x.ai/v1` |
| `openai.mistral` | OpenAI-compatible | Mistral | `MISTRAL_API_KEY` | `MISTRAL_BASE_URL` | `https://api.mistral.ai/v1` |
| `openai.qwen` | OpenAI-compatible | Alibaba Qwen | `QWEN_API_KEY` | `QWEN_BASE_URL` | `https://dashscope-intl.aliyuncs.com/compatible-mode/v1` |
| `openai.together` | OpenAI-compatible | Together AI | `TOGETHER_API_KEY` | `TOGETHER_BASE_URL` | `https://api.together.ai/v1` |
| `openai.ollama` | OpenAI-compatible | Ollama (local) | _(none)_ | `OLLAMA_BASE_URL` | `http://localhost:11434/v1` |

Gemini sends the key in the `x-goog-api-key` header. Google AI Studio issues
authorization keys by default. Restricted Standard keys continue to work
under Google's current policy. [Gemini API-key guide](https://aistudio.google.com/docs/api-key)

The `gemini` alias calls the Gemini Developer API. The `anthropic.vertex`
alias runs Claude on Google Cloud and uses a Google bearer token plus a
resolver that supplies the project, location and publisher model.

The Azure and Vertex aliases are request-aware-only, never auto-detected, and
do not accept a static base URL. Their resolver and credential recipes are in
[CUSTOM_AI_PROVIDER_GUIDE.md](CUSTOM_AI_PROVIDER_GUIDE.md#choose-a-hosted-cloud-recipe).
Bedrock is build-tagged and SDK-native: its optional resolver selects an AWS
`modelId`, not an HTTP endpoint. See
[AWS Bedrock SDK-Native Routing](#aws-bedrock-sdk-native-routing).

### OpenRouter configuration

For auto-detection, a `.env` file needs only the key:

```bash
OPENROUTER_API_KEY=...
# Optional; omit to use https://openrouter.ai/api/v1
# OPENROUTER_BASE_URL=https://openrouter.ai/api/v1
```

OpenRouter has priority 850, immediately after Anthropic. If both
`OPENROUTER_API_KEY` and `TOGETHER_API_KEY` are present, an auto-detected
single client or chain tries OpenRouter first. Use an explicit provider chain
when environment presence should not determine order.

Adding `OPENROUTER_API_KEY` can change an unpinned `ai.NewClient()` or
`ai.NewRequestClient()` selection. When neither OpenAI nor Anthropic is
available, OpenRouter is selected ahead of Gemini and every remaining
provider. Use `ai.WithProviderAlias("openai.openrouter")` when provider
identity must be stable.

An OpenRouter model selection may be either a framework alias or an exact
OpenRouter model slug. The built-in mappings and their independent environment
overrides are:

| Framework selection | Built-in OpenRouter model | Environment override |
|---|---|---|
| `default` or an unspecified model | `deepseek/deepseek-v4.1-flash-1214` | `TRUVAG3_OPENROUTER_MODEL_DEFAULT` |
| `smart` | `z-ai/glm-5.3` | `TRUVAG3_OPENROUTER_MODEL_SMART` |
| `fast` | `openai/gpt-6-luna` | `TRUVAG3_OPENROUTER_MODEL_FAST` |
| `code` | `openrouter/pareto-code` | `TRUVAG3_OPENROUTER_MODEL_CODE` |

Leave `TRUVAG3_OPENROUTER_MODEL_DEFAULT` unset to use the framework default,
[DeepSeek V4.1 Flash 1214](https://openrouter.ai/deepseek/deepseek-v4.1-flash-1214).
To keep the previous model, set
`TRUVAG3_OPENROUTER_MODEL_DEFAULT=deepseek/deepseek-v4.1-flash`.

Set only the aliases you want to change. For example, this `.env` pins GPT as
the application default, uses Kimi K3 for `smart` and `code`, and uses Gemini
for `fast`:

```bash
OPENROUTER_API_KEY=...
TRUVAG3_OPENROUTER_MODEL_DEFAULT=openai/gpt-5.6-sol
TRUVAG3_OPENROUTER_MODEL_SMART=moonshotai/kimi-k3
TRUVAG3_OPENROUTER_MODEL_FAST=google/gemini-3.5-flash-lite
TRUVAG3_OPENROUTER_MODEL_CODE=moonshotai/kimi-k3
```

Model mappings are non-secret configuration: the same variables may live in a
local `.env`, a Kubernetes ConfigMap, or a Deployment `env` stanza. Keep only
`OPENROUTER_API_KEY` in a Secret.

These variables alter OpenRouter's model aliases; they do not force provider
selection when higher-priority provider keys are also present. Pin
`openai.openrouter` in code when the provider itself must be deterministic.

To make one exact model the constructor default for every call that omits a
model:

```go
client, err := ai.NewClient(
    ai.WithProviderAlias("openai.openrouter"),
    ai.WithModel("moonshotai/kimi-k3"),
)
```

To select an alias in code while retaining its `.env` override and built-in
fallback:

```go
fastClient, err := ai.NewClient(
    ai.WithProviderAlias("openai.openrouter"),
    ai.WithModel("fast"), // _FAST override, otherwise openai/gpt-6-luna
)
```

To override the constructor default for one legacy-style call, supply an exact
model or alias in `AIOptions`:

```go
response, err := client.GenerateResponse(ctx, prompt, &core.AIOptions{
    Model: "google/gemini-3.5-flash-lite",
})
if err != nil {
    return err
}
```

The request-aware equivalent sets `Generation.Model`:

```go
client, err := ai.NewRequestClient(
    ai.WithProviderAlias("openai.openrouter"),
    ai.WithModel("default"),
)
request := core.NewAIRequest(prompt, "plan_generation")
request.Generation.Model = "moonshotai/kimi-k3"
result, err := client.Generate(ctx, request)
```

Selection precedence is per-request model, then constructor `WithModel`, then
the constructor's implicit `default` alias. After an alias is selected, its
non-empty `TRUVAG3_OPENROUTER_MODEL_{ALIAS}` value wins over the built-in
mapping; an exact model slug passes through unchanged. Model availability is
provider-owned and can change, so confirm production slugs in OpenRouter's
[model browser](https://openrouter.ai/models). The concrete Kimi and Gemini
examples above correspond to OpenRouter's current
[Kimi K3](https://openrouter.ai/moonshotai/kimi-k3) and
[Gemini 3.5 Flash-Lite](https://openrouter.ai/google/gemini-3.5-flash-lite) entries.

Every OpenRouter request protects `provider.data_collection="deny"` and
`provider.zdr=true`; portable reasoning or JSON output also protects
`provider.require_parameters=true`. A caller or request policy that conflicts
with or weakens those values is rejected before HTTP. Request-policy paths use
the documented canonical casing: variants such as `/provider/ZDR` or `/Models`
are rejected rather than emitted beside canonical fields. OpenRouter's top-level
request-body `session_id` controls upstream sticky routing; it is unrelated to
framework `session_id` baggage used for application correlation.

The adapter uses reviewed capability rows, not live model discovery, to validate
portable options. The current exact OpenRouter rows are:

| Exact model ID | JSON object | JSON schema | Portable reasoning |
|---|---|---|---|
| `deepseek/deepseek-v4.1-flash-1214` | Yes | Not declared | Not declared |
| `deepseek/deepseek-v4.1-flash` | Yes | Not declared | Not declared |
| `z-ai/glm-5.3-flash` | Yes | Not declared | Not declared |
| `z-ai/glm-5.3` | Yes | Not declared | Not declared |
| `openai/gpt-5.6-luna` | Yes | Yes | OpenAI-style |
| `openai/gpt-6-luna` | Yes | Yes | OpenAI-style |
| `openai/gpt-6.1-sol` | Yes | Yes | OpenAI-style |

An undeclared feature is not automatically granted to other model IDs or
endpoints. Explicit unsupported portable options fail preparation; protected
`require_parameters` filters upstream endpoint eligibility when used. The exact
GPT-6 Luna and GPT-6.1 Sol routes each have a built-in temperature-removal rule:
default
`requestpolicy.CompatibilityCompatible` permits the adjustment (including
explicit values) and reports it; `requestpolicy.CompatibilityStrict` requires
application acknowledgement for an explicit value. This reuses the policy engine
rather than changing caller prompts.

For exact `openai/gpt-6.1-sol`, choose `low`, `medium`, `high`, `xhigh` or `max`,
or omit effort through the presence-aware API to use the model default. `none`
is rejected, including an inherited chain default. Its routed final validator
also rejects unsupported sampling/logprob controls and noncanonical parameter
names after policy. Shared codec validation still runs before policy, so explicit
sampling with active effort can fail before the removal rule; use explicit
temperature omission when constructing a presence-aware request. The routed
contract is separate from native OpenAI's tool restrictions. OpenRouter owns
upstream tool/API translation. Native OpenAI's Ultrafast Responses profile
handles text and JSON. See the [AI module's GPT-6.1 Sol setup and verification scope](https://github.com/truvaagents/truva-g3/blob/main/ai/README.md#gpt-6-family-support).

For this routed Sol contract, `reasoning.enabled:false` is also rejected.
`enabled` and `exclude` require booleans; `exclude:true` hides reasoning output
without disabling reasoning. A standalone positive-integer `reasoning.max_tokens`
is allowed for OpenRouter's budget-to-effort mapping, but combining it with
`effort` is rejected after policy. This includes inherited effort: explicitly
omit effort or remove the conflicting field through a request patch when using
the budget form. Values are validated without silently changing caller data.

For models without a declared OpenAI-style reasoning capability, effort inherited
only from a client/chain default is omitted with a recorded adjustment and Debug
diagnostic; explicit unsupported requests
retain their error/warning contract. The capability table is an adapter
contract, not a guarantee of current endpoint availability or live certification.

The built-in `default`, `smart`, and `fast` selections are concrete models and
can be AI-output-cache eligible when no native `models` fallback list is present.
`code` still resolves to the `openrouter/pareto-code` router and is not eligible.
Exact router IDs such as `openrouter/auto` remain pass-through selections;
router-valued alias overrides retain the same cache restrictions. In a failover
chain, one unstable OpenRouter entry makes the entire ordered chain
cache-ineligible.

The framework does not advertise a built-in `free` alias because the protected
privacy live probe failed for the tested free routes. Exact `:free` model IDs
and `TRUVAG3_OPENROUTER_MODEL_FREE` remain experimental pass-through options;
verify that the chosen route works with the protected privacy values before
depending on it, and consult OpenRouter's
[current free-model and account limits](https://openrouter.ai/docs/faq) rather
than assuming a fixed quota. When OpenRouter's native top-level `models` field
is present, it must be an array on every route. A free primary route additionally
requires every fallback to be an exact `:free` route; malformed or paid
fallbacks are rejected before transport.

### How Auto-Configuration Works

When you use a provider alias, the framework resolves configuration in this order:

1. **Explicit code configuration** (highest priority)
   ```go
   ai.WithAPIKey("sk-explicit-key")  // This wins
   ```

2. **Provider-specific environment variables**
   ```bash
   GROQ_API_KEY=gsk-from-env  # Used if no explicit key
   ```

3. **Base URL overrides** (for a provider-documented endpoint or an internal proxy)
   ```bash
   GROQ_BASE_URL=https://ai-proxy.company.internal/groq/openai/v1
   ```

4. **Default values** (built into the framework)
   - Default URL for the provider
   - Default model aliases

**Practical example**: Your code uses `openai.groq`. In production, you set:
```bash
GROQ_API_KEY=gsk-prod-key
GROQ_BASE_URL=https://ai-proxy.company.internal/groq  # Route through internal proxy
```

No code changes needed. The proxy gets all Groq traffic for logging/monitoring.

---

## Model Aliases: Portable Model Names

### The Model Name Problem

Every AI provider has different model names:

- OpenAI: `gpt-6.3-astra`, `gpt-6.1-sol`, `gpt-6-luna`, `gpt-6.2-sol`, `gpt-6.2-astra`
- Anthropic: `claude-sonnet-5`, `claude-opus-5-5`, `claude-haiku-5-5`, `claude-fable-5-2`
- Gemini: `gemini-4-neon`, `gemini-3.5-flash-lite`, `gemini-3.1-pro-preview`
- Groq: `openai/gpt-oss-120b`, `llama-3.3-70b-versatile`, `llama-3.1-8b-instant`

If you hardcode model names, switching providers means changing code everywhere. And when providers release new models? More code changes.

OpenAI's general `default` alias now selects GPT-6.1 Sol. Its `fast` alias selects
GPT-6 Luna, as does OpenRouter's `fast` alias (with the `openai/` prefix).
Other alias mappings are unchanged. See the
[AI module's family compatibility and override guide](https://github.com/truvaagents/truva-g3/blob/main/ai/README.md#gpt-6-family-support)
for effort/sampling restrictions, explicit model selection and verification
scope. Native OpenAI and OpenRouter are separate capability routes.

Anthropic selects Haiku 5.5 for `fast`, Opus 5.5 for
`smart`/`code`/`vision`, Sonnet 5 for `default`, and Fable 5.2 for
`premium`. These models use adaptive thinking by default. Budget and native-extra
migration requirements are documented in the
[Anthropic alias refresh](https://github.com/truvaagents/truva-g3/blob/main/ai/README.md#anthropic-october-2026-alias-refresh).
Existing environment overrides still win; Vertex publisher mappings remain
application-owned. This does not change OpenRouter or Bedrock model selection.

The native OpenAI mapping is built in; the first assignment below is optional.
OpenRouter still needs an explicit override to select Sol rather than its
DeepSeek default:

```bash
# Native OpenAI (provider alias: openai; already the built-in default)
TRUVAG3_OPENAI_MODEL_DEFAULT=gpt-6.1-sol
# OpenRouter (provider alias: openai.openrouter)
TRUVAG3_OPENROUTER_MODEL_DEFAULT=openai/gpt-6.1-sol
```

Alternatively, supply the corresponding concrete ID with `ai.WithModel` or a
per-request model. Native hyphen-suffixed Sol variants/snapshots are recognized; the
OpenRouter row applies only to its exact reviewed ID. Alias selection does not
clear an inherited reasoning effort: replace an incompatible `none` with a
supported effort, or explicitly omit it through `AIRequest.Generation`.
Reviewed native and routed GPT-6.1 Sol requests apply reasoning headroom on
their scaling profiles. The adapter enforces the 128,000-token ceiling on
the reviewed exact IDs. [Token budgets](../reference/LIMITS_CHEATSHEET.md#llm-token-limits)
This default is shared by any call that inherits it, including planning and
synthesis. Existing `.env` pins remain in force; set
`TRUVAG3_OPENAI_MODEL_DEFAULT=gpt-5.6-terra` to retain the previous model.
Azure/shared-catalog resolvers also receive `gpt-6.1-sol` for `default`; update
their semantic-model-to-deployment mapping or retain an explicit model pin.
Suffix matching includes names such as `gpt-6.1-sol-pro`; this selects family
wire rules, not verified support for that native model ID. OpenRouter's separate
`openai/gpt-6.1-sol-pro` listing is not covered by the exact base-model row.

**Model aliases solve this** by providing portable names:

```go
// This code works across providers that define this portable alias.
client, _ := ai.NewClient(
    ai.WithProviderAlias("openai"),  // or "anthropic", or "openai.groq"
    ai.WithModel("smart"),           // Resolves to the right model for each provider
)
```

### Standard Model Aliases

| Alias | Purpose | OpenAI | Anthropic | OpenRouter | Gemini | Groq | DeepSeek | Together |
|-------|---------|--------|-----------|------------|--------|------|----------|----------|
| `default` | General catalog choice | `gpt-6.1-sol` | `claude-sonnet-5` | `deepseek/deepseek-v4.1-flash-1214` | `gemini-4-neon` | `openai/gpt-oss-120b` | `deepseek-chat` | `deepseek-ai/DeepSeek-V4-Flash-0731` |
| `fast` | Latency-oriented catalog choice | `gpt-6-luna` | `claude-haiku-5-5` | `openai/gpt-6-luna` | `gemini-3.5-flash-lite` | `llama-3.1-8b-instant` | `deepseek-chat` | `google/gemma-4-31B-it` |
| `smart` | Reasoning-oriented catalog choice | `gpt-5.6-sol` | `claude-opus-5-5` | `z-ai/glm-5.3` | `gemini-3.1-pro-preview` | `openai/gpt-oss-120b` | `deepseek-reasoner` | `moonshotai/Kimi-K3` |
| `premium` | Highest-tier catalog choice | `gpt-5.6-sol` | `claude-fable-5-2` | _(N/A)_ | `gemini-3.1-pro-preview` | _(N/A)_ | _(N/A)_ | _(N/A)_ |
| `code` | Code-oriented catalog choice | `gpt-5.6-sol` | `claude-opus-5-5` | `openrouter/pareto-code` | `gemini-3.1-pro-preview` | `openai/gpt-oss-120b` | `deepseek-chat` | `moonshotai/Kimi-K3` |
| `vision` | Image-capable catalog choice | `gpt-4.1` | `claude-opus-5-5` | _(N/A)_ | `gemini-3.5-flash-lite` | _(N/A)_ | _(N/A)_ | _(N/A)_ |

> **Note**: The `premium` alias is available for OpenAI, Anthropic, and Gemini.
> Other built-in catalogs use `smart` for their reasoning-oriented choice.

The table reports the aliases compiled into this branch, not a guarantee that
every model is enabled in every account or region. Provider lifecycle and
availability can change independently; verify the current provider docs and
override an alias with `TRUVAG3_<PROVIDER>_MODEL_<ALIAS>` when needed.

The direct DeepSeek catalog still contains `deepseek-chat` and
`deepseek-reasoner`, which DeepSeek retired on July 24, 2026. Its current API
documents `deepseek-flash` and `deepseek-v4-pro`. The stock direct adapter has
no reviewed V4 thinking translation. The separate OpenRouter alias has
its own reviewed DeepSeek V4.1 Flash capability row. [DeepSeek retirement notice](https://api-docs.deepseek.com/news/news260424/) · [Current DeepSeek models](https://api-docs.deepseek.com/quick_start/pricing/)

For Gemini account access and the December 1 reroutes, see the
[Gemini and Claude generation controls](#gemini-and-claude-generation-controls).

Portable aliases are catalog-backed, not universal. The built-in OpenAI,
Anthropic, Gemini, and registered OpenAI-compatible aliases above resolve them;
Bedrock and an arbitrary custom provider do not unless that provider implements
equivalent resolution. In a failover chain, use an alias only when every entry
can resolve it.

The `vision` alias selects a model. The available request modalities still
come from the selected adapter's public request contract.

### Environment Variable Overrides

Here's where it gets powerful. You can override any alias at runtime without changing code:

```bash
# Pattern: TRUVAG3_{PROVIDER}_MODEL_{ALIAS}=actual-model-name

# Override OpenAI's "smart" alias
export TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-terra

# Override Anthropic's "fast" alias
export TRUVAG3_ANTHROPIC_MODEL_FAST=claude-haiku-5-5

# For OpenAI-compatible providers, strip the "openai." prefix
export TRUVAG3_GROQ_MODEL_DEFAULT=llama-3.1-8b-instant

# Override OpenRouter's built-in DeepSeek default with a different concrete model
export TRUVAG3_OPENROUTER_MODEL_DEFAULT=openai/gpt-5.6-sol

# For direct DeepSeek lifecycle and V4 compatibility, see Standard Model Aliases.
```

**Why this matters for ops**:
- **Cost control**: Set `TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-luna` in dev to use the efficient tier
- **A/B testing**: Route traffic to different models without code changes
- **Rollback**: If a new model has issues, switch back via env var

### How Model Resolution Works

When you call `client.GenerateResponse(ctx, prompt, &core.AIOptions{Model: "smart"})`, here's the resolution order:

1. **Environment variable** (highest priority)
   ```bash
   TRUVAG3_OPENAI_MODEL_SMART=gpt-4.1  # If set, use this
   ```

2. **Hardcoded alias mapping**
   ```go
   modelAliases["openai"]["smart"] = "gpt-5.6-sol"  // Built-in default
   ```

3. **Pass-through** (lowest priority)
   ```go
   // If "smart" isn't recognized, use it literally
   // This lets you use explicit model names when needed
   ```

**Example flow**:
```
Request: Model="smart", Provider="openai"
  ↓
Check: TRUVAG3_OPENAI_MODEL_SMART env var?
  → Not set
  ↓
Check: modelAliases["openai"]["smart"]?
  → Returns "o3"
  ↓
Result: Use model "o3"
```

---

## Understanding Failover Behavior

### How Chain Client Decides to Failover

Not all errors should trigger failover. If your request is malformed, trying another provider won't help—you'll just get the same error three times.

Chain Client classifies completed provider failures using the
`core.ProviderError` interface, which carries structured metadata (HTTP status
code, provider name, model, transient flag, and provider-retryable flag) from
the AI provider layer.
Provider-owned route-resolution or invocation-viability errors may additionally
implement `ai.AIRequestFailureReasoner` and return the typed
`ai.AIRequestFailureReasonRoute` constant. This replaces fragile string
matching with type-safe classification via `errors.As()`.

**Errors that ALLOW failover** (tries next provider):

| Error Type | `core.ProviderError` Classification | Why Failover Makes Sense |
|------------|--------------------------------------|--------------------------|
| Authentication (401) | `StatusCode() == 401` | Different providers have different keys |
| Authorization (403) | `StatusCode() == 403` | Permission scopes differ per provider |
| Server errors (5xx) | `StatusCode() >= 500` | Provider-specific outage |
| Rate limits (429) | `StatusCode() == 429` | Limits are per-provider |
| Network errors | Non-`ProviderError` without cancellation/deadline identity | Might be routing/DNS issue |
| Transient proxy errors | `IsTransient() == true` | Proxy/CDN issue (e.g., Cloudflare HTML 400), not a request problem |
| Provider-specific terminal errors | `IsRetryable() == true` | Billing, hard quota, or account state may differ on another provider |
| Provider-classified HTTP timeout | `IsTransient()` or `IsRetryable()`, or an eligible 5xx status | A different provider may remain healthy; eligible OpenRouter HTTP/in-body 408 is classified as a retryable timeout |
| Provider route unavailable | `AIRequestFailureReason() == ai.AIRequestFailureReasonRoute` | Another independently routed entry may remain viable |

**Errors that STOP failover** (fails immediately):

| Error Type | `core.ProviderError` Classification | Why Failover Won't Help |
|------------|--------------------------------------|-------------------------|
| Bad request (400) | `StatusCode() == 400 && !IsTransient() && !IsRetryable()` | Same input fails everywhere |
| Content policy | `StatusCode() == 400` with policy message | Same content fails everywhere |
| Malformed input | `StatusCode() == 400` with parse error | Structural issue in your code |
| Returned cancellation or deadline identity | `errors.Is(err, context.Canceled)` or `context.DeadlineExceeded` | Stops the chain, including a provider-call deadline even while the outer caller remains active |

A provider-returned timeout response with an active attempt context differs from
an expired call context. The former can permit bounded recovery; returned context
cancellation/deadline identity stops recovery. Buffered OpenAI-wire decoding
preserves that identity through the error chain.

> **Transient proxy errors**: When a request passes through a CDN or reverse proxy (e.g., Cloudflare) and the proxy itself returns an error (typically an HTML page with a 400 status), the framework marks this as `IsTransient() == true`. These are infrastructure issues, not request problems, so failover to the next provider is appropriate. The `core.ProviderError` interface distinguishes these from genuine API 400 errors.

### Why Authentication Errors Allow Failover

This is a design decision that confuses some people. Traditionally, a 401 error means "your credentials are wrong, stop trying." But in a multi-provider chain, each provider has its own API key.

Consider this scenario:
```
Chain: ["openai", "anthropic", "openai.groq"]

Environment:
  OPENAI_API_KEY=sk-expired-key     # Oops, forgot to rotate
  ANTHROPIC_API_KEY=sk-ant-valid    # Works fine
  GROQ_API_KEY=gsk-valid            # Works fine
```

With traditional error handling:
```
Request → OpenAI → 401 "invalid key" → ERROR (stop)
User gets an error even though two providers would work
```

With Chain Client:
```
Request → OpenAI → 401 "invalid key" → Try next
        → Anthropic → Success!
User gets their response, ops gets alerted about OpenAI key
```

**The tradeoff**: You might make extra API calls before finding a working provider. But in production, uptime usually matters more than a few extra milliseconds.

### The Options Isolation Problem (And How We Solved It)

This is a subtle bug that caused real production issues before we fixed it. Here's what happened:

**The problem**: When Provider 1 fails, Provider 2 receives Provider 1's resolved model name.

```
Step 1: Request with Model="smart"
        Chain Client tries OpenAI
        OpenAI resolves "smart" → "gpt-5.6-sol"
        OpenAI fails with 401

Step 2: Chain Client tries Anthropic
        Options still has Model="gpt-5.6-sol" (from OpenAI!)
        Anthropic doesn't know "gpt-5.6-sol"
        Anthropic uses default model instead of resolving "smart"
```

**The fix**: Chain Client now clones options for each provider and resets the model to the original value:

```go
// Inside Chain Client (simplified)
originalModel := options.Model  // Save "smart"

for _, provider := range providers {
    providerOpts := cloneOptions(options)
    providerOpts.Model = originalModel  // Reset to "smart"

    response, err := provider.GenerateResponse(ctx, prompt, providerOpts)
    // Now each provider resolves "smart" independently
}
```

**What this means for you**: Model aliases work correctly during failover. You don't need to do anything special.

### How Errors Propagate Through the Stack

Understanding the error propagation path is critical for ensuring ChainClient failover works correctly. Here's the full lifecycle of an AI provider error:

```
1. Provider HTTP call fails (e.g., OpenAI returns 429)
   ↓
2. ai/providers/base.go HandleError() wraps it as *providerError
   (implements core.ProviderError: StatusCode=429, Provider="openai", Model="o3")
   ↓
3. ChainClient.isClientError() inspects via errors.As(err, &pe)
   → 429 is excluded from client errors → FAILOVER to next provider
   ↓
4. If ALL providers fail, ChainClient annotates every failure with its entry
   name and attempt, joins them with errors.Join(), and wraps the joined error
   with fmt.Errorf("...: %w", joined)
   ↓
5. Agent handler receives the error from orch.ProcessRequest()
   → errors.As(err, &pe) can find a matching ProviderError through the joined
     wrapping tree (do not assume that match is the final attempt)
```

**The key rule**: Every layer in the stack uses `%w` verb when wrapping errors:

```go
// CORRECT — preserves core.ProviderError for upstream callers
return fmt.Errorf("orchestration failed: %w", err)

// WRONG — destroys the ProviderError type, ChainClient can't classify it
return fmt.Errorf("orchestration failed: %s", err)     // String conversion, type lost
return errors.New(err.Error())                          // New error, type lost
return fmt.Errorf("orchestration failed: %v", err)      // Value format, type lost
```

If any layer breaks the `%w` chain:
- **ChainClient** can't classify the error → defaults to failover (safe but wasteful for true client errors)
- **Agent handler** can't extract the status code → falls back to 500 (misleading to callers)
- **LLM debug store** can't extract provider/model → error records have empty metadata

**What this means for agent developers**: When you wrap errors from orchestrator or AI client calls, always use `%w`. The framework's own code already follows this rule — you just need to maintain it in your handler code.

> **See also:** [AGENT_DEVELOPMENT_GUIDE.md](AGENT_DEVELOPMENT_GUIDE.md) for the complete handler pattern showing `core.ProviderError` extraction.

---

## Operational Scenarios

This section covers real-world deployment scenarios. Find the one that matches your situation.

### Scenario 1: Local Development with Ollama

**Goal**: Develop without cloud API costs, test offline

**Setup on your laptop**:
```bash
# Install and start Ollama
ollama serve

# Pull a model
ollama pull llama3.2

# Your .env file
OLLAMA_BASE_URL=http://localhost:11434/v1
TRUVAG3_OLLAMA_MODEL_DEFAULT=llama3.2
TRUVAG3_OLLAMA_MODEL_SMART=llama3.2
```

**Code**:
```go
// Single client is fine for local dev
client, err := ai.NewClient(ai.WithProviderAlias("openai.ollama"))
```

**Setup from Kind / OrbStack on your laptop**:
```bash
# Pods need to reach the Ollama server running on your host
OLLAMA_BASE_URL=http://host.docker.internal:11434/v1
TRUVAG3_OLLAMA_MODEL_DEFAULT=llama3.2
```

**If you want Ollama to win over cloud providers**:
```go
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai.ollama", "openai"),
)
```

If you rely on auto-detect and also set `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`,
or other higher-priority providers, Ollama will usually be used only as a fallback.

**Useful notes**:
- `openai.ollama` does not require an API key.
- Use the exact model tag installed in your Ollama instance. If you use a
  different tag, set the alias override to that exact value.
- `openai.ollama` can now accept reasoning controls through TruvaG3, but support is still model-dependent.

**Pro tip**: Create a `make dev` target that starts Ollama:
```makefile
dev:
    ollama serve &
    OLLAMA_BASE_URL=http://localhost:11434/v1 go run .
```

### Scenario 2: Development with Cloud Providers

**Goal**: Use cloud AI for development, but minimize costs

**Setup**:
```bash
# .env.development
GROQ_API_KEY=gsk-dev-key

# Use smaller/cheaper models in dev
TRUVAG3_GROQ_MODEL_DEFAULT=llama-3.1-8b-instant
TRUVAG3_GROQ_MODEL_SMART=llama-3.1-8b-instant
```

**Code**:
```go
// Use the provider selected for your development latency and cost target.
client, err := ai.NewClient(ai.WithProviderAlias("openai.groq"))
```

Groq exposes an OpenAI-compatible API and is often selected for low-latency
development. Quotas and prices are provider- and account-specific and change
independently of TruvaG3; confirm the current terms before choosing it for cost.

### Scenario 3: Staging Environment

**Goal**: Mirror production setup, test failover, validate before deployment

**Setup**:
```bash
# .env.staging
# Use same providers as production
OPENAI_API_KEY=sk-staging-key
ANTHROPIC_API_KEY=sk-ant-staging-key
GROQ_API_KEY=gsk-staging-key

# But use mid-tier models to save costs
TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-terra
TRUVAG3_ANTHROPIC_MODEL_SMART=claude-haiku-5-5
```

**Code**:
```go
// Same chain as production
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "anthropic", "openai.groq"),
)
```

**Testing failover in staging**:
```bash
# Temporarily break OpenAI to test failover
export OPENAI_API_KEY=sk-invalid-key

# Make a request - should succeed via Anthropic
curl -X POST http://staging:8080/api/analyze

# Check context-aware framework/ai logs for:
# operation=ai_chain_provider_failed entry_name=openai error_type=credential
# operation=ai_chain_failover_success successful_entry=anthropic
```

### Scenario 4: Production with High Availability

**Goal**: Maximum uptime, automatic failover, production-approved models

**Setup**:
```bash
# .env.production
OPENAI_API_KEY=sk-prod-key
ANTHROPIC_API_KEY=sk-ant-prod-key
GROQ_API_KEY=gsk-prod-key

# Use the models approved for this production workload
TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-sol
TRUVAG3_ANTHROPIC_MODEL_SMART=claude-opus-5-5
TRUVAG3_GROQ_MODEL_SMART=openai/gpt-oss-120b
```

**Code**:
```go
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "anthropic", "openai.groq"),
)
```

**Monitoring production failover**:
```bash
# Alert on sustained increases in the exported ai.chain.failover counter.
# Exported Prometheus names depend on your OpenTelemetry collector/exporter
# normalization. The framework metric has bounded module/status/reason labels;
# identify the affected entry from correlated logs or spans, not a metric label.
```

### Scenario 5: Cost-Optimized Production

**Goal**: Minimize AI costs while maintaining quality

**Setup**:
```bash
# .env.production-cost-optimized
# Supply credentials for providers ordered below by your verified current cost
GROQ_API_KEY=gsk-key
OPENAI_API_KEY=sk-key
ANTHROPIC_API_KEY=sk-ant-key

# Use smaller models where acceptable
TRUVAG3_GROQ_MODEL_DEFAULT=llama-3.1-8b-instant
```

**Code**:
```go
// Example cost-oriented chain. Validate this order against current contracts,
// regions, quotas, and measured output quality before deployment.
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai.groq", "openai", "anthropic"),
)
```

**Cost monitoring**:
```go
// Log token usage per request for cost analysis
response, err := client.GenerateResponse(ctx, prompt, nil)
if err != nil {
    return fmt.Errorf("generate AI response: %w", err)
}
logger.Info("Request completed", map[string]interface{}{
    "model":  response.Model,           // Which model was used
    "tokens": response.Usage.TotalTokens,
})
// Chain entry tracking is available on ai.chain.provider_attempt spans and
// on the parent ai.chain.generate span's ai.chain.successful_entry attribute.
```

TruvaG3 records normalized token usage, not an estimated USD amount. For
authoritative spend reporting, join provider/model/token telemetry with the
provider's billing export and your negotiated pricing.

### Scenario 6: Privacy-First Deployment

**Goal**: Keep sensitive data local, use cloud only as fallback

**Setup**:
```bash
# .env.production-privacy
# Local model is primary
OLLAMA_BASE_URL=http://gpu-server.internal:11434/v1

# Cloud fallback for when local is overloaded
OPENAI_API_KEY=sk-key

# Use capable local model
TRUVAG3_OLLAMA_MODEL_DEFAULT=your-approved-model:tag
TRUVAG3_OLLAMA_MODEL_SMART=your-approved-model:tag
```

**Code**:
```go
// Privacy-first: local → cloud
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai.ollama", "openai"),
)
```

**Privacy monitoring** (for compliance):
```go
// Track route use via sanitized framework/ai logs and traces.
// ai.chain.generate carries ai.chain.successful_entry; each
// ai.chain.provider_attempt span carries ai.chain.entry_name and status.
// Entry/provider names are intentionally not metric labels because they are
// operator-controlled and would create unbounded time series.
```

### Scenario 7: Multi-Region Deployment

**Goal**: Route to nearest provider, handle regional outages

**Setup**:
```bash
# .env.production-us
OPENAI_API_KEY=internal-us-token
OPENAI_BASE_URL=https://ai-gateway.us.company.internal/openai/v1
ANTHROPIC_API_KEY=sk-ant-backup

# .env.production-eu
OPENAI_API_KEY=internal-eu-token
OPENAI_BASE_URL=https://ai-gateway.eu.company.internal/openai/v1
ANTHROPIC_API_KEY=sk-ant-backup
```

**Code** (same for all regions):
```go
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "anthropic"),
)
```

**The key insight**: Same code, different environment variables per region.
Use only endpoints documented by the provider or owned by your organization;
do not infer a regional vendor hostname. For Azure OpenAI, Google Cloud OpenAI
compatibility, and Vertex-hosted Claude, use the validated resolver recipes in
[CUSTOM_AI_PROVIDER_GUIDE.md](CUSTOM_AI_PROVIDER_GUIDE.md#choose-a-hosted-cloud-recipe).

---

## Kubernetes Deployment

### Managing API Keys with Secrets

Never put API keys in ConfigMaps or environment variables directly. Use Kubernetes Secrets:

```yaml
# secrets.yaml
apiVersion: v1
kind: Secret
metadata:
  name: ai-api-keys
  namespace: production
type: Opaque
stringData:
  OPENAI_API_KEY: "sk-prod-..."
  ANTHROPIC_API_KEY: "sk-ant-prod-..."
  OPENROUTER_API_KEY: "..."
  GROQ_API_KEY: "gsk-prod-..."
```

**Apply it**:
```bash
kubectl apply -f secrets.yaml
```

**Reference in deployment**:
```yaml
spec:
  containers:
  - name: app
    envFrom:
    - secretRef:
        name: ai-api-keys
```

The repository example setup scripts normally copy every configured provider
credential from `.env` into the example's Kubernetes Secret, enabling ordered
failover. For an isolated provider test, select one credential group for that
setup invocation without editing `.env`:

```bash
TRUVAG3_SETUP_AI_PROVIDER=together ./setup.sh rollout
```

`TRUVAG3_SETUP_AI_PROVIDER` is consumed only by
`examples/k8-deployment/setup-env-lib.sh` and is excluded from the runtime
ConfigMap. Omit it on the next rollout to restore all configured providers.

### Managing Model Aliases with ConfigMaps

Model aliases aren't secrets—they can go in ConfigMaps:

```yaml
# configmap-dev.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: ai-model-config
  namespace: development
data:
  TRUVAG3_OPENAI_MODEL_SMART: "gpt-5.6-terra"
  TRUVAG3_ANTHROPIC_MODEL_SMART: "claude-haiku-5-5"
  TRUVAG3_OPENROUTER_MODEL_DEFAULT: "google/gemini-3.5-flash-lite"
  TRUVAG3_OPENROUTER_MODEL_SMART: "google/gemini-3.5-flash-lite"
  TRUVAG3_GROQ_MODEL_DEFAULT: "llama-3.1-8b-instant"

---
# configmap-prod.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: ai-model-config
  namespace: production
data:
  TRUVAG3_OPENAI_MODEL_SMART: "gpt-5.6-sol"
  TRUVAG3_ANTHROPIC_MODEL_SMART: "claude-opus-5-5"
  TRUVAG3_OPENROUTER_MODEL_DEFAULT: "moonshotai/kimi-k3"
  TRUVAG3_OPENROUTER_MODEL_SMART: "moonshotai/kimi-k3"
  TRUVAG3_GROQ_MODEL_DEFAULT: "openai/gpt-oss-120b"
```

### Same Image, Different Behavior

The power of this setup: **one container image works in all environments**.

```yaml
# deployment.yaml (same for dev, staging, prod)
apiVersion: apps/v1
kind: Deployment
metadata:
  name: my-ai-service
spec:
  template:
    spec:
      containers:
      - name: app
        image: my-registry/my-ai-service:v1.2.3  # Same image everywhere
        envFrom:
        - secretRef:
            name: ai-api-keys      # Different per namespace
        - configMapRef:
            name: ai-model-config  # Different per namespace
```

**Promotion workflow**:
```bash
# Dev → Staging (same image, different config)
kubectl apply -f configmap-staging.yaml -n staging

# Staging → Prod (same image, different config)
kubectl apply -f configmap-prod.yaml -n production
```

### Rolling Updates Without Downtime

When you need to change models or API keys:

```bash
# Update the ConfigMap
kubectl edit configmap ai-model-config -n production
# Change TRUVAG3_OPENAI_MODEL_SMART from "o3" to "gpt-4.1"

# Trigger rolling restart
kubectl rollout restart deployment/my-ai-service -n production

# Watch the rollout
kubectl rollout status deployment/my-ai-service -n production
```

Pods restart one at a time, picking up the new environment variables. Zero downtime.

---

## Troubleshooting Common Issues

### Issue 1: "No Providers Available" Error

**Symptom**: Auto-detected `NewChainClient` returns "no providers detected
(check API keys)", or an explicit chain cannot construct any entry.

**Cause**: Auto-detection found no configured provider. In an explicit chain,
construction fails only when entries cannot be materialized (for example, an
unregistered alias or invalid endpoint configuration). Most direct HTTP
providers do not preflight a missing API key during construction; that error is
returned when the entry is first called and can then fail over.

**Diagnosis**:
```bash
# Check which env vars are set
echo "OPENAI_API_KEY: ${OPENAI_API_KEY:-(not set)}"
echo "ANTHROPIC_API_KEY: ${ANTHROPIC_API_KEY:-(not set)}"
echo "GROQ_API_KEY: ${GROQ_API_KEY:-(not set)}"
```

**Fix**: For auto-detection, set at least one provider credential (or configure
and start loopback Ollama):
```bash
export OPENAI_API_KEY=sk-your-key
```

**In Kubernetes**:
```bash
# Check if secret is mounted
kubectl exec -it pod/my-ai-service-xxx -- env | grep API_KEY
```

### Issue 2: Wrong Model Being Used

**Symptom**: Logs show `gpt-5.6-luna` but you expected `gpt-5.6-sol`

**Cause**: Environment variable override is taking precedence

**Diagnosis**:
```bash
# Check for overrides
env | grep TRUVAG3_

# Look for:
TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-luna  # This overrides the default!
```

**Fix**: Clear the override or set it to the model you want:
```bash
unset TRUVAG3_OPENAI_MODEL_SMART
# or
export TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-sol
```

### Issue 3: Failover Not Working

**Symptom**: Request fails immediately instead of trying next provider

**Cause**: Error is classified as "client error" (non-retryable)

**Diagnosis**: Check logs for error classification:
```json
{"message": "Provider failed", "error": "bad request: invalid prompt", "is_client_error": true}
```

**Understanding**: `is_client_error: true` means the error is in your request, not the provider. Failover won't help because the same request will fail everywhere.

**Fix**: Fix the underlying request issue (malformed JSON, invalid parameters, etc.)

### Issue 4: Model Not Found After Failover

**Symptom**: First provider fails, second provider says "model not found"

**Cause**: You might be running an old version with the options mutation bug

**Diagnosis**: Check the logs:
```json
{"provider": "anthropic", "model": "o3"}  // Anthropic shouldn't see "o3"!
```

**Fix**: Update to the latest TruvaG3 version. The options cloning fix was added in December 2025.

### Issue 5: Unexpected Provider Being Used

**Symptom**: You expected OpenAI but Groq handled the request

**Cause**: Auto-detection picked a different provider based on available env vars

**Diagnosis**:
```bash
# If OPENAI_API_KEY isn't set but GROQ_API_KEY is...
# Auto-detection will use Groq

echo "OPENAI_API_KEY: ${OPENAI_API_KEY:-(not set)}"
echo "GROQ_API_KEY: ${GROQ_API_KEY:-(not set)}"
```

**Fix**: Either set the expected API key, or use explicit provider alias:
```go
// Force OpenAI specifically
client, err := ai.NewClient(ai.WithProviderAlias("openai"))
```

### Issue 6: Ollama Is Configured but Cloud Providers Still Win

**Symptom**: `OLLAMA_BASE_URL` is set, but requests still use OpenAI or Anthropic.

**Cause**: Auto-detect uses provider priority. Ollama is lower priority than cloud providers.

**Fix**: Use an explicit chain if you want local models first:

```go
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai.ollama", "openai", "anthropic"),
)
```

### Issue 7: Concrete Model Name Breaks Chain Failover

**Symptom**: The first provider fails and the second fails with `404 model not found`.

**Cause**: A provider-specific concrete model name was used with `ChainClient`.

**Fix**: Use portable aliases like `default`, `fast`, or `smart` only when every
entry in the failover chain defines that alias. Bedrock and arbitrary custom
providers require an explicit strategy because they do not inherit the
built-in OpenAI/Anthropic/Gemini catalogs.

### Issue 8: Streaming Text Arrives but the Request Does Not Finish Immediately

**Symptom**: The user sees streamed text, but the final `done` metadata takes longer.

**Cause**: Post-synthesis hooks such as user-memory extraction still run before the streaming request is considered complete.

**What to know**:
- The streamed text is already on screen
- The remaining delay is usually post-processing work, not the main synthesis call
- Token usage reported at the end may include these late hook calls

---

## Debugging and Observability

### Enabling Debug Logging

For detailed provider resolution logs, set the debug environment variable:

```bash
# Enable debug logging for all TruvaG3 components
export TRUVAG3_DEBUG=true

# Or set log level directly
export TRUVAG3_LOG_LEVEL=debug
```

Alternatively, use a custom logger with your chain client:

```go
import "github.com/truvaagents/truva-g3/core"

// Create a production logger with debug config
logger := core.NewProductionLogger(
    core.LoggingConfig{Level: "debug", Format: "json"},
    core.DevelopmentConfig{DebugLogging: true},
    "my-service",
)

// Pass to chain client
client, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "anthropic"),
    ai.WithChainLogger(logger),
)
```

### Understanding AI Module Logs

AI module logs use the component prefix `framework/ai`. Here's what to look for:

**Successful provider response**:
```json
{
  "component": "framework/ai",
  "level": "INFO",
  "message": "AI response received",
  "operation": "ai_response",
  "provider": "openai",
  "provider_alias": "openai",
  "model": "o3",
  "prompt_tokens": 150,
  "completion_tokens": 200,
  "total_tokens": 350,
  "status": "success",
  "duration_ms": 1250
}
```

**Failover event**:
```json
{
  "component": "framework/ai",
  "level": "WARN",
  "message": "Provider failed in chain, trying next",
  "operation": "ai_chain_provider_failed",
  "entry_name": "openai",
  "attempt": 1,
  "remaining": 1,
  "failover_reason": "auth",
  "error": "AI provider request failed: provider_client",
  "error_type": "provider_client"
}
```

**All providers exhausted**:
```json
{
  "component": "framework/ai",
  "level": "ERROR",
  "message": "All chain providers exhausted",
  "operation": "ai_chain_exhausted",
  "entries_tried": 3,
  "failed_entries": ["openai", "anthropic", "openai.groq"],
  "failover_reason": "rate_limit",
  "error": "AI provider request failed: provider_rate_limit",
  "error_type": "provider_rate_limit"
}
```

These observation errors are deliberately sanitized; the original typed error
is still returned to the caller. `request_id` is included when the supplied
context carries it (framework handlers and orchestration normally seed it).
For billing, hard-quota, and account-action alerts, match the bounded
`failover_reason=provider_retryable` field across generate and stream failover
and exhaustion operations. A provider may report `insufficient_quota` as HTTP
429; the provider-retryable classification intentionally takes precedence over
the generic `rate_limit` failover reason in that case.

### Tracing AI Requests in Jaeger

If you have telemetry enabled, AI requests create spans:

1. Open Jaeger at `http://jaeger.localhost` in the local Kind stack.
2. Select your service
3. Find traces with `ai.generate` or `ai.stream` spans
4. Expand to see:
   - `ai.provider`: Which provider handled the request
   - `ai.model`: Resolved model name
   - `ai.surface`: API surface when reported by the adapter
   - `ai.service_tier`: Provider-reported serving tier when available
   - `ai.speed`: Claude's reported processing speed when available
   - `ai.prompt_tokens`, `ai.completion_tokens`: Token usage
   - `ai.request.prepared`: Sanitized request-policy preparation event
   - `ai.generate_response` / `ai.stream_response`: Provider execution
   - `ai.http_attempt`: Each HTTP retry attempt

---

## Advanced Configuration

This section covers advanced configuration options for fine-tuning AI client behavior, particularly for reasoning models and long-running requests.

### Portable Fields vs Provider-Specific Escape Hatches

Most requests should use the portable `core.AIOptions` fields:

- `Model`
- `Temperature`
- `MaxTokens`
- `SystemPrompt`
- `ReasoningEffort`
- `ResponseFormat`

When a provider exposes a feature TruvaG3 does not model directly yet, use:

- `Extra map[string]interface{}`
- `Headers map[string]string`

Example:

```go
// With a native Gemini client, select Standard for this call.
resp, err := client.GenerateResponse(ctx, prompt, &core.AIOptions{
    Model:           "gemini-3.5-flash-lite",
    ReasoningEffort: "low",
    ResponseFormat:  "json",
    MaxTokens:       256,
    Extra: map[string]interface{}{
        "service_tier": "standard",
    },
})
if err != nil {
    return err
}
```

Precedence rules:

- Structural fields (model, prompt/messages and streaming mode) are owned by the adapter. Use their typed settings rather than native extras
- Per-request `Extra` / `Headers` override client defaults
- Protected headers such as auth and content type are not user-overridable
- The same resolved custom headers are applied to sync and streaming requests

Use escape hatches sparingly. If a field is portable, prefer the typed option.
Provider-specific merge and conflict rules still apply. For example, explicit
Claude portable effort conflicting with per-call `output_config.effort` fails;
Gemini's new and legacy format envelopes cannot coexist. Request policy runs
before final provider validation, not after it.

### Request-Aware and Custom Integrations

There are two separate decisions here:

1. **How much request intent must TruvaG3 preserve?** The ordinary API carries
   portable values such as model, temperature, and max tokens. The
   request-aware API can also say "send zero," "omit this field," or "apply
   this named policy."
2. **Who owns the provider protocol?** A built-in provider can still be used
   with enterprise credentials and routing. You need a custom provider only
   when TruvaG3 does not already own the correct provider identity, wire
   format, SDK integration, or validation rules.

Request-aware does **not** automatically mean custom:

```text
Ordinary built-in call
Prompt + AIOptions
        └── built-in provider

Advanced built-in call
AIRequest + policy/routing/credentials
        └── the same built-in provider

New provider integration
AIRequest + policy/routing/credentials
        └── your provider factory + adapter
```

Most applications should stay with the first path. Move to the second or third
only when the request or integration has behavior that the ordinary setup
cannot preserve:

| Requirement | Use |
|---|---|
| Built-in provider, portable generation options, or homogeneous failover | `NewClient` or `NewChainClient`; continue using this guide |
| Explicit zero or omission, request policy, rotating credentials, or per-request routing | `NewRequestClient` |
| Independently configured or caller-owned failover entries | `NewChain` |
| New provider identity, custom wire contract, or SDK-native adapter | A custom request-aware provider factory |

Here are three concrete examples:

- **You use OpenAI with a normal API key:** stay with `NewClient`.
- **Your company routes OpenAI through regional gateways and issues a new token
  for every attempt:** keep the built-in OpenAI provider and use
  `NewRequestClient` with routing and credential hooks.
- **Your company has an internal model platform with its own SDK and response
  format:** implement a custom request-aware provider.

`NewRequestClient` accepts existing options such as `WithProvider`,
`WithModel`, and `WithTimeout` because every `AIOption` also satisfies
`ClientOption`:

```go
client, err := ai.NewRequestClient(
    ai.WithProvider("openai"),
    ai.WithModel("gpt-6.2-sol"),
    ai.WithExtra("service_tier", "default"),
)
if err != nil {
    return err
}

request := core.NewAIRequest("Extract the entities as a JSON object", "entity_extraction")
request.Generation.SystemPrompt = core.SetAIParameter("Return only the requested JSON object.")
request.Generation.ReasoningEffort = core.SetAIParameter("low")
request.Generation.Temperature = core.OmitAIParameter[float32]()
request.Generation.TopP = core.OmitAIParameter[float32]()
request.Generation.ResponseFormat = core.SetAIParameter("json")

result, err := core.GenerateAI(ctx, client, request)
if err != nil {
    return err
}
```

Use `SetAIParameter(float32(0))` to request an actual zero temperature only on a
model that supports sampling. The GPT-6.2 example deliberately omits sampling.

The zero value of `AIParameter` means inherit, `SetAIParameter` means send the
value even when it is zero, and `OmitAIParameter` means the provider field must
be absent. If a provider or a legacy fallback cannot preserve that intent, the
call returns `core.ErrAIRequestFeatureUnsupported`; it never silently drops the
field.

Request-aware built-in construction currently supports direct OpenAI,
Anthropic, and Gemini, Azure OpenAI (`azureopenai.v1` and `azureopenai.classic`),
Google-hosted Claude (`anthropic.vertex`), and Bedrock when built with
`-tags bedrock`. The Azure and Vertex profiles are request-aware-only and
require endpoint and credential sources; they do not auto-detect. The legacy `NewClient`, `GenerateResponse`,
and `NewChainClient` APIs remain supported for existing and simple portable
calls.

The
[Custom AI Providers and Enterprise Integration Guide](CUSTOM_AI_PROVIDER_GUIDE.md)
starts with the second example and shows when it becomes necessary to move to
the third. It explains policy and middleware, enterprise credential and route
hooks, heterogeneous chains, custom factories, reusable OpenAI-compatible
codecs, retry-body requirements, and semantic cache fingerprints.

### OpenAI Fast and Ultrafast processing

| Requested processing | `service_tier` value | Framework route |
|---|---|---|
| Project default | Unset or `auto` | Chat Completions |
| Standard | `default` | Chat Completions |
| Fast | `fast` or `priority` | Chat Completions on supported models |
| Flex | `flex` | Chat Completions on supported models. The adapter rejects Flex for GPT-6.2 Sol, GPT-6.2 Astra, and GPT-6.3 Astra. |
| Scale | `scale` | Passed through to Chat Completions. Availability depends on the OpenAI project. |
| Ultrafast | `ultrafast` | HTTP Responses on GPT-6.2 Sol/Astra, GPT-6.1 Sol, and GPT-6 Astra |

Choose one of the following configurations for `.env`. Recreate the client or
roll out the agent after changing the settings.

**GPT-6.3 Astra on Standard or Fast**

[GPT-6.3 Astra](https://developers.openai.com/api/docs/models/gpt-6.3-astra)
uses Chat Completions. Leave sampling controls unset. If you are switching
from Ultrafast, change the tier and the model together.

```dotenv
TRUVAG3_OPENAI_MODEL_DEFAULT=gpt-6.3-astra
TRUVAG3_OPENAI_SERVICE_TIER=default
```

For Fast processing, change the tier to `fast`. This setting applies to
all native OpenAI calls. The `fast` model alias selects a model independently.

**GPT-6.2 Sol on Ultrafast**

```dotenv
TRUVAG3_OPENAI_MODEL_DEFAULT=gpt-6.2-sol
TRUVAG3_OPENAI_REASONING_EFFORT=low
TRUVAG3_OPENAI_SERVICE_TIER=ultrafast
```

Check every model used by the client, including models selected by other
aliases. Each must support Ultrafast.

**Select Ultrafast in code**

Import `ai/providers/openai` to register the provider. This example uses a
4,000-token total output cap, including reasoning.

```go
client, err := ai.NewRequestClient(
    ai.WithProviderAlias("openai"),
    ai.WithModel("gpt-6.2-sol"),
    ai.WithExtra("service_tier", "ultrafast"),
    ai.WithReasoningEffort("low"),
    ai.WithMaxTokens(4000),
    ai.WithReasoningTokenMultiplier(1),
)
if err != nil {
    return err
}
request := core.NewAIRequest("Return a JSON object with the country containing Paris.", "country-extraction")
request.Generation.ResponseFormat = core.SetAIParameter("json")
result, err := client.Generate(ctx, request)
if err != nil {
    return err
}
fmt.Printf("served tier=%s finish=%s\n", result.Response.ServiceTier, result.Response.FinishReason)
```

| Setting | Behavior |
|---|---|
| Tier precedence | Per-call `AIOptions.Extra["service_tier"]` → client `ai.WithExtra` → environment |
| Endpoint selection | Choose the tier before request policy runs. Ultrafast selects Responses. |
| Model alias `fast` | Selects a model independently of the processing tier |
| Served Fast tier | Read `AIResponse.ServiceTier`. GPT-5.6 and earlier report `priority` for Fast; do not assume that spelling for every model. |
| Responses output | Buffered or streamed text and JSON, with published summaries in `ReasoningContent` |
| GPT-6.2 restrictions | Use an active effort or the model default. Remove sampling controls, logprobs, and `message.output_text.logprobs` from `include`. |

Responses uses `max_output_tokens`, `text.format`, and a leading `developer`
message for system guidance. Interrupted or contradictory streams return a
partial-stream error after delivery. Provider-native tool execution requires
an application-owned integration. [OpenAI processing contract](https://github.com/truvaagents/truva-g3/blob/main/ai/ARCHITECTURE.md#openai-fast-and-ultrafast-processing)

For a GPT-6.2 prompt-cache TTL override, add this client option.

```go
ai.WithExtra("prompt_cache_options", map[string]any{"ttl": "30m"})
```

See the provider references for tier behavior and migration requirements.
[OpenAI Fast mode](https://developers.openai.com/api/docs/guides/fast-mode) ·
[OpenAI Chat Completions](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create) ·
[GPT-6.2 migration](https://developers.openai.com/api/docs/guides/latest-model?model=gpt-6.2-astra)

#### OpenAI schema output on either surface

Use this fragment with the Ultrafast client above. The schema is an application
contract; increment the patch version when changing it. This constructs a request
without making a paid call; invoke `client.Generate(ctx, request)` when ready.

```go
schema := map[string]any{
    "type": "object",
    "properties": map[string]any{"country": map[string]any{"type": "string"}},
    "required": []string{"country"},
    "additionalProperties": false,
}
request := core.NewAIRequest("Which country contains Paris?", "country-extraction")
request.Patches = []core.AIProviderPatch{{
    Name: "country-schema", Version: "1",
    Selector: core.AIProviderSelector{ProviderAlias: "openai", Surface: "responses"},
    Set: map[string]any{
        "/text/format": map[string]any{
            "type": "json_schema", "name": "country", "strict": true, "schema": schema,
        },
    },
}}
```

For a Chat Completions client, select `Surface: "chat-completions"` and replace
the patch's `Set` with this envelope, reusing the same `schema`:

```go
request.Patches[0].Set = map[string]any{
    "/response_format": map[string]any{
        "type": "json_schema",
        "json_schema": map[string]any{"name": "country", "strict": true, "schema": schema},
    },
}
```

Set the selector and body together; changing a patch does not select the
client's processing tier. Check `completed` on Responses or `stop` on Chat
Completions and final-answer provenance before JSON parsing. Refusals and
truncated responses still require application handling.

#### Change processing for one call

For OpenAI, select the tier before policy selects a surface. This legacy per-call
option can also be used on a request-aware client because it implements
`core.AIClient`. Use a native OpenAI client; the cap is multiplied if its
reasoning multiplier is greater than one.

```go
response, err := client.GenerateResponse(ctx, "Reply with OK.", &core.AIOptions{
    Model:           "gpt-6.2-sol",
    ReasoningEffort: "low",
    MaxTokens:       256,
    Extra:          map[string]interface{}{"service_tier": "default"},
})
if err != nil {
    return err
}
```

Replace `default` with `fast` or `ultrafast` only when intentionally requesting
those paid modes. A `/service_tier` policy patch cannot move a prepared OpenAI
request between Chat Completions and Responses.

Gemini's tiers share the GenerateContent surface, so a scoped request patch
can select a tier for one request without changing client defaults:

```go
request := core.NewAIRequest("Reply with OK.", "tier-check")
request.Generation.MaxTokens = core.SetAIParameter(96)
request.Generation.ReasoningEffort = core.SetAIParameter("low")
request.Patches = []core.AIProviderPatch{{
    Name: "standard-for-check", Version: "1",
    Selector: core.AIProviderSelector{ProviderAlias: "gemini", Surface: "generate-content"},
    Set: map[string]any{"/service_tier": "standard"},
}}
result, err := client.Generate(ctx, request)
if err != nil {
    return err
}
```

Use `flex` or `priority` in that patch only on a supported model. Update its
name/version when its meaning changes, and inspect the served tier afterward.
In a heterogeneous chain, this patch matches only Gemini; other entries retain
their own configuration.

### Gemini and Claude generation controls

#### Configure Gemini defaults

The Gemini `default` alias selects `gemini-4-neon`. Neon requires paid API
access and defaults to `high` thinking. Use these settings for low effort and
Standard processing.

```dotenv
TRUVAG3_GEMINI_REASONING_EFFORT=low
TRUVAG3_GEMINI_SERVICE_TIER=standard
# Optional model override
# TRUVAG3_GEMINI_MODEL_DEFAULT=gemini-3.5-flash-lite
```

| Setting | Accepted values and precedence |
|---|---|
| Environment effort | `minimal`, `low`, `medium`, `high`, `xhigh`, subject to model support |
| Environment tier | `standard`, `flex`, `priority` |
| Per-call effort | `Generation.ReasoningEffort` overrides client defaults |
| Clear inherited effort | `ai.WithReasoningEffort("")` at construction, or per-call `SetAIParameter("")` / `OmitAIParameter[string]()` |
| Tier precedence | Per-call `service_tier` extra → client extra → environment |
| Native tier default | Extras also accept `unspecified` |
| Environment changes | Defaults are read once at construction. Recreate the client or roll out the agent. |

Misspelled client effort or tier values return `core.ErrInvalidConfiguration`
at construction. The adapter checks model support on the final request.
Thinking counts toward the output cap. [Neon model card](https://aistudio.google.com/docs/models/gemini-4-neon) ·
[Thinking defaults](https://aistudio.google.com/docs/thinking#understanding-thinking-levels)

#### Request Gemini Priority and inspect the served tier

Google offers Priority to Tier 2 and Tier 3 projects and can serve requests at
Standard during congestion. This complete example sends one short request with
a 96-token output cap and zero retries. Set `GOOGLE_API_KEY` or `GEMINI_API_KEY`
in the process environment before running it. [Google Priority guide](https://aistudio.google.com/docs/priority-inference?generate-content=true)

```go
package main

import (
    "context"
    "fmt"
    "log"
    "time"

    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/gemini"
    "github.com/truvaagents/truva-g3/core"
)

func main() {
    client, err := ai.NewRequestClient(
        ai.WithProviderAlias("gemini"),
        ai.WithModel("gemini-3.8-flash"),
        ai.WithReasoningEffort("low"),
        ai.WithExtra("service_tier", "priority"),
        ai.WithMaxTokens(96),
        ai.WithMaxRetries(0),
    )
    if err != nil {
        log.Fatal(err)
    }
    ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
    defer cancel()

    request := core.NewAIRequest("Reply with only the word OK.", "priority-check")
    result, err := client.Generate(ctx, request)
    if err != nil {
        log.Fatal(err)
    }
    fmt.Printf("requested=priority served=%s finish=%s\n",
        result.Response.ServiceTier, result.Response.FinishReason)
}
```

To run a bounded Flex probe on Flash-Lite, replace the model, effort, tier,
and cap options in the same example.

```go
ai.WithModel("gemini-3.5-flash-lite"),
ai.WithReasoningEffort("minimal"),
ai.WithExtra("service_tier", "flex"),
ai.WithMaxTokens(128),
```

Change the example's `requested=priority` output label to `requested=flex`.
In the December 1, 2026 Kind probes, Flash-Lite returned `flex` and Neon
returned `priority`. The Neon response also carried
`x-gemini-service-tier: priority`. The November 23 Priority probes were served
at Standard. Check `AIResponse.ServiceTier` on each request for the actual tier.

#### Override effort and request Gemini JSON

Use an existing request-aware Gemini client and a request context `ctx`.
Check the finish reason before parsing the answer.

```go
request := core.NewAIRequest("Return {\"country\":\"France\"}.", "country-extraction")
request.Generation.ReasoningEffort = core.SetAIParameter("low")
request.Generation.ResponseFormat = core.SetAIParameter("json")
request.Generation.MaxTokens = core.SetAIParameter(256)
result, err := client.Generate(ctx, request)
if err != nil {
    return err
}
if result.Response.FinishReason != "STOP" {
    return fmt.Errorf("extraction ended with %q", result.Response.FinishReason)
}
var answer struct {
    Country string `json:"country"`
}
if err := json.Unmarshal([]byte(result.Response.Content), &answer); err != nil {
    return err
}
```

For schema enforcement, use a versioned provider patch. Legacy
`AIOptions.ResponseFormat` also accepts `application/json`, `text/plain`, and
`text/x.enum`. Plain text, JSON, and enum output have distinct cache identities.
The following patch returns the selected trip category as unquoted text.

```go
request := core.NewAIRequest("A traveler is attending a client meeting. Classify the trip.", "")
request.Patches = []core.AIProviderPatch{{
    Name: "trip-category", Version: "1",
    Selector: core.AIProviderSelector{Provider: "gemini"},
    Set: map[string]any{
        "/generationConfig/responseMimeType": "text/x.enum",
        "/generationConfig/responseSchema": map[string]any{
            "type": "STRING", "enum": []string{"BUSINESS", "LEISURE"},
        },
    },
}}
```

Bump the patch version when the choices change. A schema supplied through
raw extras bypasses AI-output caching. [Google enum example](https://github.com/google-gemini/api-examples/blob/main/python/controlled_generation.py) ·
[Versioned schema examples](CUSTOM_AI_PROVIDER_GUIDE.md#versioned-schema-patches)

#### Gemini model limits and migration

| Gemini GenerateContent model | Accepted effort | Buffered output ceiling | Streaming output ceiling |
|---|---|---:|---:|
| `gemini-4-neon`, `gemini-4-hydrogen` | `low`, `medium`, `high`, `xhigh` | 65,536 | 65,536 |
| `gemini-4-carbon`, `gemini-4-argon` | `low`, `medium`, `high` | 32,768 | 65,536 |
| `gemini-3.8-flash`, `gemini-3.1-pro-preview` | `low`, `medium`, `high` | 65,536 | 65,536 |
| `gemini-3.5-flash-lite`, `gemini-3.6-flash` | `minimal`, `low`, `medium`, `high` | 65,536 | 65,536 |

The Gemini adapter uses `thinkingLevel`; numeric `thinkingBudget` is outside
its approved contract and is rejected. Raising `MaxTokens` is not a substitute
for selecting a supported thinking level. Long-decode multi-call continuation
is not enabled merely by selecting a Gemini 4 ID.

Gemini 4, 3.8 Flash, 3.6 Flash, and 3.5 Flash-Lite reject sampling controls,
explicit `candidateCount`, and prefilled model turns in the reviewed profiles.
[Limits and compatibility](../reference/LIMITS_CHEATSHEET.md#ai-provider-compatibility-boundaries)

| Explicit ID | Successor | Status in the shipped snapshot |
|---|---|---|
| `gemini-2.5-flash` | `gemini-3.5-flash-lite` | Rerouted. A December 2 generation reported the successor in `modelVersion`. |
| `gemini-2.5-pro` | `gemini-3.8-flash` | Google documents an active reroute. Our December 2 request returned HTTP 404. The adapter retains the legacy ID’s capability rules. |
| `gemini-3.5-flash` | `gemini-3.6-flash` | Rerouted |
| `gemini-3.7-flash` | `gemini-3.8-flash` | Rerouted |

The native adapter preserves the explicit URL model ID and applies successor
constraints to verified reroutes. With the same key that received HTTP 404 for
2.5 Pro, a direct `gemini-3.8-flash` request succeeded with `low` thinking.
Custom endpoints retain the selected ID’s rules. [Google lifecycle schedule](https://aistudio.google.com/docs/deprecations)

#### Configure Claude effort and Fast processing

Import `ai/providers/anthropic` to register the provider. This client requests
paid Fast processing on direct Claude Messages.

```go
client, err := ai.NewRequestClient(
    ai.WithProviderAlias("anthropic"),
    ai.WithModel("claude-opus-5-5"),
    ai.WithReasoningEffort("low"),
    ai.WithExtra("speed", "fast"),
    ai.WithMaxTokens(512),
)
if err != nil {
    return err
}
```

| Model | Direct Messages Fast | Google-managed Vertex Fast |
|---|---|---|
| Fable 5.2 | Supported | Supported |
| Mythos 5.2 | Supported via native pass-through | Supported via native pass-through |
| Opus 5.5 | Supported | Rejected locally |
| Opus 5 | Research preview with the beta header | Unavailable in Anthropic's Vertex Fast matrix |
| Sonnet 5/5.5, Haiku 5.5, Fable 5 | Rejected locally | Rejected locally |

The adapter forwards the native `speed` field on Mythos 5.2 and Opus 5.
For the direct Messages preview on Opus 5, also supply
`ai.WithHeaders(map[string]string{"anthropic-beta": "fast-mode-2026-02-01"})`.
Anthropic checks preview access and Fast capacity.

The built-in direct Messages and Google-managed Vertex profiles reject
`speed="fast"` together with `service_tier="priority"`.
Claude Fast and Priority Tier are different controls.

When Claude reports the served speed, check `speed` in the provider log or
`ai.speed` on the provider span. `AIResponse.ServiceTier` reports the served
tier separately when available.
[Claude Fast mode](https://platform.claude.com/docs/en/build-with-claude/fast-mode)

All models in the Fast table above accept `low`, `medium`, `high`, `xhigh`, and `max`.
The following model-specific levels apply to direct Messages and
Google-managed Vertex.

| Model ID | Effort |
|---|---|
| `claude-fable-5-1`, `claude-opus-4-7`, `claude-opus-4-8`, `claude-opus-5` | `low`, `medium`, `high`, `xhigh`, `max` |
| `claude-mythos-5`, `claude-mythos-5-1`, `claude-mythos-5-2` | `low`, `medium`, `high`, `xhigh`, `max` |
| `claude-opus-4-6`, `claude-sonnet-4-6`, `claude-mythos-preview` | `low`, `medium`, `high`, `max` |
| `claude-opus-4-5`, `claude-opus-4-5-20251101` | `low`, `medium`, `high` |
| `claude-haiku-4-5`, `claude-haiku-4-5-20251001` | The adapter omits an inherited client or chain effort and records the adjustment. An explicit nonempty per-call effort fails before HTTP. |

Unknown effort spellings in `ai.WithReasoningEffort` fail client construction.
A shared default such as `minimal` or `none` is valid configuration for a mixed
chain. On a Claude entry that sends effort, override or omit it for that call.
[Claude effort levels and availability](https://platform.claude.com/docs/en/build-with-claude/effort#availability)

Use entry-specific defaults when configuring a chain. Import both provider
packages for this example.

```go
client, err := ai.NewChain(
    ai.ProviderEntry("google", "gemini",
        ai.WithModel("gemini-3.5-flash-lite"),
        ai.WithReasoningEffort("minimal"),
    ),
    ai.ProviderEntry("claude", "anthropic", ai.WithReasoningEffort("low")),
)
if err != nil {
    return err
}
```

#### Claude thinking and structured output

| Model | Thinking configuration |
|---|---|
| Sonnet 5 | Adaptive, or `disabled` with any supported effort |
| Haiku 5.5 | Adaptive, or `disabled` through `high` effort |
| Sonnet 5.5 | Adaptive, or `between_tools` through `high` effort |
| Fable 5/5.2, Opus 5.5 | Adaptive |

Set a supported thinking mode through a native extra or scoped patch. For
example, add this option to a Sonnet 5 client.

```go
ai.WithExtra("thinking", map[string]any{"type": "disabled"})
```

The accepted `between_tools` setting does not add a provider-native tool-call
loop to the framework. Thinking shares the configured `max_tokens` cap. For Claude JSON, supply a
schema at `/output_config/format`, then optionally set portable
`ResponseFormat` to `json`. Bare portable JSON requires a schema. Prompt-based
JSON remains available with the portable format unset.
[Versioned schema examples](CUSTOM_AI_PROVIDER_GUIDE.md#versioned-schema-patches) ·
[Claude effort](https://platform.claude.com/docs/en/build-with-claude/effort)

#### Claude JSON from request to parsed answer

This complete function uses an existing native Anthropic request-aware client,
for example Sonnet 5 with `low` effort. It sends a versioned schema, checks the
provider completion and content source, parses the answer, and checks that the
required field is nonempty. Imports are `context`, `encoding/json`, `fmt`,
and `github.com/truvaagents/truva-g3/core`.

```go
func extractCountry(ctx context.Context, client core.AIRequestClient) (string, error) {
    request := core.NewAIRequest("Which country contains Paris?", "country-extraction")
    request.Generation.ReasoningEffort = core.SetAIParameter("low")
    request.Generation.MaxTokens = core.SetAIParameter(512)
    request.Generation.ResponseFormat = core.SetAIParameter("json")
    request.Patches = []core.AIProviderPatch{{
        Name: "country-schema", Version: "1",
        Selector: core.AIProviderSelector{ProviderAlias: "anthropic", Surface: "messages"},
        Set: map[string]any{
            "/output_config/format": map[string]any{
                "type": "json_schema",
                "schema": map[string]any{
                    "type": "object",
                    "properties": map[string]any{"country": map[string]any{"type": "string"}},
                    "required": []string{"country"},
                    "additionalProperties": false,
                },
            },
        },
    }}
    result, err := client.Generate(ctx, request)
    if err != nil {
        return "", err
    }
    if result == nil || result.Response == nil {
        return "", fmt.Errorf("missing model response")
    }
    response := result.Response
    if response.FinishReason != "end_turn" || response.ContentSource != core.AIContentSourceFinal {
        return "", fmt.Errorf("extraction did not produce a completed final answer")
    }
    var answer struct { Country string `json:"country"` }
    if err := json.Unmarshal([]byte(response.Content), &answer); err != nil {
        return "", err
    }
    if answer.Country == "" {
        return "", fmt.Errorf("country is required")
    }
    return answer.Country, nil
}
```

For Gemini, use the [GenerateContent schema envelope](CUSTOM_AI_PROVIDER_GUIDE.md#versioned-schema-patches)
and require `STOP`. For OpenAI, the native schema paths are `/response_format`
on Chat Completions and `/text/format` on Responses; the latter keeps schema
fields directly inside the format object. See the
[OpenAI schema examples](#openai-schema-output-on-either-surface).

Versioned schema policy contributes to output-cache identity; change the version
when the schema changes. Unversioned schema extras bypass framework AI-output
caches. This does not provision a cache or control provider prompt-cache billing.

#### Handle completion and streaming results

| Result | Caller behavior |
|---|---|
| Claude `refusal` | Inspect the finish reason even when the answer is empty |
| Claude `max_tokens` or `model_context_window_exceeded` | Treat the output as incomplete before parsing JSON |
| Completed Claude refusal or token-limit result | Usage is retained and the chain returns that result |
| Claude stream | Success requires `message_stop` |
| Gemini stream | Uses candidate zero and collects trailing usage |
| Stream interrupted after text, Claude stop reason, or Gemini prompt block/candidate finish | Inspect the partial result and `core.ErrStreamPartiallyCompleted` |

See the provider contracts for stop reasons and event sequences.
[Claude stop reasons](https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons) ·
[Claude streaming](https://platform.claude.com/docs/en/build-with-claude/streaming) ·
[Gemini GenerateContent](https://aistudio.google.com/api-reference/generate-content)

### Stream answers and handle partial results

Use `core.StreamAI` with the same configured client and `AIRequest`. It selects
the request-aware streaming interface when available. This function displays
final-answer deltas; the returned response remains the authoritative complete
answer. Imports are `context`, `errors`, `fmt`, and
`github.com/truvaagents/truva-g3/core`.

```go
func streamAnswer(ctx context.Context, client core.AIClient, request *core.AIRequest) (*core.AIResult, error) {
    result, err := core.StreamAI(ctx, client, request, func(chunk core.StreamChunk) error {
        if chunk.Delta && chunk.ContentSource == core.AIContentSourceFinal {
            fmt.Print(chunk.Content)
        }
        // ReasoningContent is a separate channel, not final-answer text.
        // Return an application error here to stop delivery early.
        return nil
    })
    if err != nil {
        if errors.Is(err, core.ErrStreamPartiallyCompleted) {
            // Retain result and already-delivered text; do not replay automatically.
            return result, fmt.Errorf("stream interrupted after provider progress: %w", err)
        }
        return result, err
    }
    return result, nil
}
```

| Surface | Normal completed text finish | Other results to inspect |
|---|---|---|
| OpenAI Chat Completions | `stop` | `length`, content filtering, empty or non-final content |
| OpenAI Responses | `completed` | `max_output_tokens`, other incomplete reasons, refusal content |
| Gemini GenerateContent | `STOP` | `MAX_TOKENS`, candidate safety/block reasons, prompt blocking |
| Claude Messages | `end_turn` | `max_tokens`, `model_context_window_exceeded`, `refusal` |

A nil error and a terminal stream event do not prove the answer satisfies the
application. Inspect the final `Response`, `FinishReason`, `ContentSource`,
`Usage`, optional `ServiceTier`, and `UsageDetails`. Never infer Standard from
an empty served-tier field. Usage may arrive after visible text. Finish and
usage callbacks are not necessarily text deltas; do not add cumulative usage
from every callback together. The framework preserves partial results where
available and prevents retry/failover after delivery or terminal provider
progress; the application decides how to show that result to the user.

### AWS Bedrock SDK-Native Routing

Build with `-tags bedrock` and import the provider package so its factory is
registered. With no model option, Bedrock uses the direct
`anthropic.claude-sonnet-5` model in the default `us-east-1` region. Because
AWS currently documents that bare model for direct in-region use only there,
request preparation in another region rejects an invocation that would
actually use the implicit default. Client construction remains valid when the
deployment supplies a model on every request. Supply an explicit supported
client model, per-request model/profile ID, or endpoint resolver:

```go
import (
    "context"
    "fmt"

    "github.com/truvaagents/truva-g3/ai"
    "github.com/truvaagents/truva-g3/ai/providers/bedrock"
)

client, err := ai.NewClient(
    ai.WithProvider("bedrock"),
    ai.WithRegion("us-east-1"),
    ai.WithModel(bedrock.ModelClaudeSonnet5),
)
```

For direct package construction with `bedrock.NewClient`, call
`client.SetDefaultModel(modelID)` before concurrent use. That method records
that the default was an explicit application routing choice; assigning the
embedded `DefaultModel` field alone does not.

TruvaG3 never silently changes that direct ID to `us.`, `global.`, or another
inference profile. AWS documents in-region, geographic cross-region, and global
cross-region routing as different choices. Select one explicitly when your
region, throughput, residency, IAM/SCP, or pricing requirements call for it.

For request-aware routing, `ResolvedEndpoint.Deployment` is the exact AWS
`modelId` supplied to Converse and `RouteIdentity` is a stable, non-secret cache
identity. Resolver maps are keyed by the post-default semantic model ID:

```go
type bedrockRoute struct {
    modelID  string
    identity string
}

type bedrockRoutes map[string]bedrockRoute

func (routes bedrockRoutes) ResolveEndpoint(
    _ context.Context,
    request ai.EndpointRequest,
) (ai.ResolvedEndpoint, error) {
    route, ok := routes[request.ResolvedModel]
    if !ok {
        return ai.ResolvedEndpoint{}, fmt.Errorf(
            "no Bedrock route for semantic model %q",
            request.ResolvedModel,
        )
    }
    return ai.ResolvedEndpoint{
        Deployment:    route.modelID,
        RouteIdentity: route.identity,
    }, nil
}

client, err := ai.NewRequestClient(
    ai.WithProvider("bedrock"),
    ai.WithRegion("us-east-1"),
    ai.WithModel(bedrock.ModelClaudeSonnet5),
    ai.WithEndpointResolver(bedrockRoutes{
        bedrock.ModelClaudeSonnet5: {
            modelID:  "us.anthropic.claude-sonnet-5",
            identity: "bedrock-us-sonnet-primary-v1",
        },
    }),
)
```

A Bedrock resolver must return no URL, query, or credential scope. AWS SDK
configuration continues to own the region, credentials, SigV4, service
endpoint, and HTTP transport. Accordingly, Bedrock rejects
`WithCredentialSource`, `WithHTTPClient`, and request headers.
The resolver's deployment must remain semantically equivalent to
`request.ResolvedModel`: request policy uses the semantic model and never
reclassifies an opaque deployment/profile ARN.

Current Claude compatibility is provider-owned and shared by sync and stream:

- Sonnet 5 and Opus 4.7/4.8 omit modified `temperature`, `top_p`, and `top_k`.
- Fable 5 omits incompatible inherited temperature and top-k, preserves
  temperature `1` or omission and top-p from `0.99` inclusive to `1` exclusive
  or omission, and rejects other values.
- Unique legacy Fable `temperature`/`top_p` spellings remain in
  `additionalModelRequestFields` while policy runs. Application rules,
  middleware, or per-request patches may remove them, or set the canonical
  `inferenceConfig` field and remove the legacy copy. Case-insensitive
  duplicates and unremediated wrong-container fields fail locally.
- Numeric values decoded with JSON `UseNumber` are accepted and range-checked
  in common inference fields and remain numeric recursively in model-specific
  additional fields. The full additional document is validated before its
  fingerprint becomes stable; empty or malformed numbers, structs, `uintptr`,
  non-string map keys, cycles, and non-finite floats fail locally. Named signed
  and unsigned Go numeric values are also accepted.
- Other model families retain ordinary sampling behavior.
- Current Mythos model cards expose the Messages surface rather than Converse,
  so Mythos is not included in this Converse policy table.

`WithMaxRetries(n)` means `n` retries after the first call; the Bedrock adapter
passes `n+1` total attempts to each AWS SDK operation. Explicitly selected
standalone Bedrock clients and direct `bedrock.NewClient` values default to 60
minutes. Auto-detected clients and framework-managed chain entries default to
300 seconds. Positive `WithTimeout` and `WithChainTimeout` values override
those defaults; zero and negative values mean unset rather than unbounded.

`GetEmbeddings` now defaults to 1024-dimensional Titan V2. An application with
an existing 1536-dimensional Titan V1 store must pin
`bedrock.ModelTitanEmbedV1` through `bedrock.WithEmbeddingModel`. A per-call V1
pin omits V2-only dimensions/normalization inherited from client defaults, but
explicit V2 controls on that same call are rejected. Keep the pin until the
vector store is migrated or rebuilt.
`bedrock.WithoutEmbeddingNormalization()` explicitly omits an inherited V2
normalization field for one call.

For the complete resolver and Titan V2 helper contracts, see the
[Bedrock recipe](CUSTOM_AI_PROVIDER_GUIDE.md#aws-bedrock-sdk-native-routing).
Confirm changing catalog details against AWS's
[Claude Sonnet 5 model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-sonnet-5.html),
[Claude Opus 4.7 model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-opus-4-7.html),
[Claude Opus 4.8 model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-opus-4-8.html),
[Converse API reference](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html),
and [cross-region inference documentation](https://docs.aws.amazon.com/bedrock/latest/userguide/cross-region-inference.html).

### Anthropic Sampling Compatibility

Some Anthropic model families reject explicit sampling controls. The Anthropic
adapter resolves the model alias or environment override first, then applies a
model-family policy shared by sync and streaming requests. For the restricted
families currently listed in
[`ai/providers/anthropic/request_policy.go`](https://github.com/truvaagents/truva-g3/blob/main/ai/providers/anthropic/request_policy.go),
it removes `temperature`, `top_p`, and `top_k` and records only fields that were
actually present as adjustments. Matching uses an exact-or-hyphen boundary, so
a similarly prefixed model name is not classified accidentally.

Known compatible model families retain sampling fields. An unknown model also
preserves the legacy behavior instead of guessing that sampling is forbidden.
This protects older and private models, but a newly released restricted family
must be added to the built-in list. Until the framework is updated, a
request-aware client can apply an explicit removal rule:

```go
client, err := ai.NewRequestClient(
    ai.WithProvider("anthropic"),
    ai.WithRequestRules(core.AIProviderPatch{
        Name:    "new-claude-sampling-compatibility",
        Version: "1",
        Selector: core.AIProviderSelector{
            Provider: "anthropic",
            Surface:  "messages",
            Model:    "claude-next-*",
        },
        Remove: []string{"/temperature", "/top_p", "/top_k"},
    }),
)
```

Use this only after confirming the provider's model contract. Prefer upgrading
to a framework release with the family in its built-in policy so every caller
gets the same sync/stream behavior.

### Request Timeouts

Most clients constructed through TruvaG3's built-in provider factories default
to a **300-second (5 minute) timeout**. An explicitly selected standalone
SDK-native Bedrock provider declares a **60-minute default** for long-running
inference; direct `bedrock.NewClient` does the same. Auto-detected clients and
framework-managed failover entries keep 300 seconds so one provider cannot
block selection or failover for an hour. Positive `WithTimeout`/`WithChainTimeout`
wins over `TRUVAG3_AI_TIMEOUT`, then the applicable default. The environment
value must be a positive Go duration; invalid present values fail construction.
Application-defined clients and injected chain entries retain their own timeout
behavior.

The environment is read by root AI constructors and managed chain entries, not
direct provider constructors/factory calls or `core.Config.LoadFromEnv`. This
is a total call deadline including retries/streaming, not an idle timeout.
Earlier caller/phase/auxiliary-stage or injected HTTP-client deadlines still win.
Output budgets are ceilings, not latency guarantees; set a longer bounded
timeout explicitly when measurements justify it. Deadline errors do not cause
automatic chain failover, even when the parent context is still live.

#### Single Client Timeout

```go
import "time"

// Auto-detection defaults to 300s, even if it selects Bedrock.
client, err := ai.NewClient()

// Explicit standalone Bedrock defaults to 60m.
bedrockClient, err := ai.NewClient(
    ai.WithProvider("bedrock"),
)

// Custom timeout for very complex tasks
client, err := ai.NewClient(
    ai.WithTimeout(300 * time.Second),  // 5 minutes
)

// Shorter timeout for latency-sensitive applications
client, err := ai.NewClient(
    ai.WithTimeout(60 * time.Second),   // 1 minute
)
```

#### Chain Client Timeout

```go
// Chain client with custom timeout applied to all providers
chainClient, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "anthropic"),
    ai.WithChainTimeout(240 * time.Second),  // 4 minutes
)
```

Without `WithChainTimeout`, every framework-managed chain entry uses 300
seconds, including Bedrock. `ProviderEntry` follows the same rule. A
caller-owned `ClientEntry` is never mutated.

Chain clients default each entry to **0 in-provider retries** because moving to
the next entry is already the retry mechanism. `NewClient` defaults to 3
transport retries. Use `ai.WithChainMaxRetries(n)` only when you intentionally
want each entry to retry before the chain advances.

If code does not supply an explicit retry option, a positive
`TRUVAG3_AI_RETRY_ATTEMPTS` value overrides the relevant default for both
client types. Explicit `WithMaxRetries(n)` or `WithChainMaxRetries(n)` wins over
the environment. Zero, negative, and non-integer environment values are
ignored; disable single-client retries explicitly with `WithMaxRetries(0)`.

#### When to Adjust Timeout

| Scenario | Recommended Timeout |
|----------|---------------------|
| Simple queries with standard models (GPT-4, Claude) | 60s |
| Complex prompts with standard models | 120s |
| Reasoning models (GPT-5, GPT-6, o1, o3, o4) | 300s (default) |
| Orchestration/plan generation | 240-300s |
| Very complex multi-step reasoning | 300s+ |

### Reasoning Model Support

Reasoning controls are supported through `ReasoningEffort`, but support is provider- and model-dependent.

#### Reasoning Effort

```go
resp, err := client.GenerateResponse(ctx, prompt, &core.AIOptions{
    Model:           "gpt-5.4",
    ReasoningEffort: "none",   // or low, medium, high, xhigh
    MaxTokens:       2000,
})
```

For a chain with different model requirements, configure effort on each entry.

```go
chainClient, err := ai.NewChain(
    ai.ProviderEntry("openai", "openai", ai.WithReasoningEffort("low")),
    ai.ProviderEntry("claude", "anthropic", ai.WithReasoningEffort("medium")),
)
if err != nil {
    return err
}
```

Notes:

- Native `openai` supports `ReasoningEffort` directly.
- `openai.ollama` now allows reasoning controls to pass through as well.
- For unsupported OpenAI-compatible aliases, advanced reasoning fields may be stripped conservatively.
- Claude maps supported portable effort to `output_config.effort`. Set different defaults on independent chain entries when providers use different effort vocabularies.
- Native OpenAI reads `TRUVAG3_OPENAI_REASONING_EFFORT` as a client default. Explicit code and per-request options take precedence.
- Set `TRUVAG3_OPENAI_SERVICE_TIER` to `default` for Standard, `fast` or `priority` for Fast, or `ultrafast` for the HTTP Responses API. Ultrafast supports GPT-6.2 Sol/Astra, GPT-6.1 Sol, and GPT-6 Astra. The `fast` model alias independently selects a model.

OpenAI reasoning profiles (GPT-5, GPT-6, o1, o3 and o4) require model-specific
translation:

1. **Completion budget** — Chat Completions uses `max_completion_tokens`. Ultrafast uses `max_output_tokens`.
2. **Sampling controls** — Active reasoning restricts sampling, including when the model enables it by default. GPT-6 Sol, GPT-6 Luna, and GPT-6.1 Terra accept `reasoning_effort=none`. GPT-6 Astra, GPT-6.1 Sol, both GPT-6.2 models, and GPT-6.3 Astra reject `none`. OpenRouter has separate rules for Luna and Sol.
3. **Reasoning consumption** — Internal reasoning can consume the completion budget. Available provider-reported reasoning is returned separately as `ReasoningContent`; it is not automatically substituted for final answer text.

The adapter selects the wire profile and validates supported controls. On a
scaling profile, the token multiplier reserves additional budget when the
effective effort is nonempty and not `none`, including an inherited client/chain
effort. For the [exact models with active reasoning by default](../reference/LIMITS_CHEATSHEET.md#llm-token-limits),
the adapter also reserves extra tokens when effort is unset. It leaves the
effort field out of the request. The original budget applies when the model
default is unknown, the caller explicitly omits effort or sets it to `none`,
or reasoning is configured only through provider extras.

The shared `openaiwire.IsReasoningModel` helper now recognizes names exactly at
the GPT-6 family boundary (`gpt-6` or `gpt-6-*`). It also recognizes GPT-6.1
Sol and Terra, GPT-6.2 Sol and Astra, GPT-6.3 Astra, and their hyphen-suffixed
variants. Matching ignores case. Names such as `gpt-6.3-sol`, `gpt-6.10-sol`,
`gpt-60`, and `vendor/gpt-6-sol` do not match. Direct Azure adapters
use it on the resolved **semantic model**. Azure v1 selects its reasoning
completion/sampling profile; Azure
classic rejects reasoning-model requests because it has no verified reasoning
surface contract. Changing only the route's deployment name does not necessarily change
the semantic model classification. This recognition does not certify that a
deployment exists or supports a particular effort.

#### Reasoning Shares the Output Budget

Reasoning and visible text consume the same completion allowance. For example,
if reasoning consumes 25000 tokens from a 30000-token cap, at most 5000 remain
for the answer. Neither portion is reserved; even a larger cap can be exhausted
before visible output. The default multiplier is **3×** on scaling profiles;
explicit **1×** keeps the configured budget exact. A multiplier adds headroom only
on scaling profiles; it does not guarantee a complete response.

#### Configuring Token Multiplier

```go
// Default 3x multiplier on supported active-reasoning profiles
client, err := ai.NewClient()

// Explicit opt-in to additional headroom on scaling profiles
client, err := ai.NewClient(
    ai.WithReasoningTokenMultiplier(3),  // 3x multiplier
)

// Higher multiplier for very complex reasoning tasks
client, err := ai.NewClient(
    ai.WithReasoningTokenMultiplier(8),  // 8x multiplier
)

// Chain client with custom multiplier
chainClient, err := ai.NewChainClient(
    ai.WithProviderChain("openai", "anthropic"),
    ai.WithChainReasoningTokenMultiplier(4),  // 4x multiplier
)
```

#### When to Adjust Token Multiplier

| Scenario | Recommended Multiplier |
|----------|------------------------|
| Predictable configured output cap | Explicit 1x |
| General active-reasoning headroom | 3x (default) |
| Preserve the previous implicit scaling | Explicit 5x; check the resulting model output limit |
| Truncated reasoning-heavy responses | Raise the exact output cap first; evaluate effort, latency and cost |

Scaling profiles apply the multiplier for active effort or reviewed model
defaults. See the [limits cheatsheet](../reference/LIMITS_CHEATSHEET.md#llm-token-limits)
for model capacities and the [API reference](../reference/API_REFERENCE.md#withreasoningtokenmultiplier)
for scaling, clamping, and override precedence.

### Wire the client into an agent

The AI client satisfies `core.AIClient`, which orchestration accepts as a
dependency. This function belongs in an application package. Pass the agent's
initialized discovery/logger and the telemetry provider after constructing its
framework host. Keep the component lifecycle in the application's `main`.

```go
package main

import (
    "github.com/truvaagents/truva-g3/ai"
    _ "github.com/truvaagents/truva-g3/ai/providers/gemini"
    "github.com/truvaagents/truva-g3/core"
    "github.com/truvaagents/truva-g3/orchestration"
)

func newAgentOrchestrator(discovery core.Discovery, logger core.Logger, observer core.Telemetry) (*orchestration.AIOrchestrator, error) {
    client, err := ai.NewRequestClient(
        ai.WithProviderAlias("gemini"),
        ai.WithModel("default"),
        ai.WithReasoningEffort("low"),
        ai.WithExtra("service_tier", "standard"),
        ai.WithLogger(logger),
        ai.WithTelemetry(observer),
    )
    if err != nil {
        return nil, err
    }
    return orchestration.CreateOrchestrator(nil, orchestration.OrchestratorDependencies{
        Discovery: discovery,
        AIClient: client,
        Logger: logger,
        Telemetry: observer,
    })
}
```

The nil orchestration config selects the constructor's environment-enabled
defaults. Orchestration's phase options may override client model, effort and
budgets; see the table below. This example chooses Standard explicitly, so the
Gemini tier environment variable does not override it. Omit that `WithExtra`
option when deployment configuration should own the tier.

For a runnable deployment, the [travel example](https://github.com/truvaagents/truva-g3/blob/main/examples/travel-chat-agent/README.md)
already constructs a failover chain and injects it into orchestration. Its
provider-selector setup option limits which credentials reach the deployment;
model/effort/tier variables configure clients inside the process. Check all
active phase aliases before enabling a paid tier across the agent. Use
`setup.sh rollout` for environment-only changes and `setup.sh rebuild` for code
changes, following the example's instructions.

### Orchestration Model Overrides

The orchestration module makes several types of internal LLM calls. Each
can be routed to a different model for cost/latency optimization:

| Call Type | Config Field | Factory Function | Env Var | Default |
|-----------|-------------|------------------|---------|---------|
| Plan generation | `PlanAIOptions.Model` | `WithPlanAIOptions()` | `TRUVAG3_PLAN_MODEL` | AIClient default |
| Synthesis (streaming + non-streaming) | `SynthesisAIOptions.Model` | `WithSynthesisAIOptions()` | `TRUVAG3_SYNTHESIS_MODEL` | AIClient default |
| Micro-resolution | `MicroResolutionAIOptions.Model` | `WithMicroResolutionAIOptions()` | `TRUVAG3_MICRO_RESOLUTION_MODEL` | AIClient default |
| Tiered selection | `TieredSelectionAIOptions.Model` | `WithTieredSelectionAIOptions()` | _(code only today)_ | AIClient default |
| Error analysis | `ErrorAnalysisAIOptions.Model` | `WithErrorAnalysisAIOptions()` | _(code only today)_ | AIClient default |
| Result distillation | `ResultDistillAIOptions.Model` | `WithResultDistillAIOptions()` | `TRUVAG3_RESULT_DISTILL_MODEL` | `fast` alias |

**Important: Use portable aliases with ChainClient.**

When your orchestrator uses a `ChainClient` (multi-provider failover),
model override values **must** be portable aliases (`"fast"`, `"default"`,
`"smart"`), not concrete model names.

**Why:** The ChainClient tries providers in order. If the model string is a
concrete name like `"gpt-4o-mini"`, a non-matching provider (e.g., Anthropic)
returns 404. The ChainClient classifies 404 as a non-retryable client error
and **stops immediately** — it does not try the next provider. This silently
breaks failover.

Portable aliases work because each provider resolves them independently:

- `"fast"` → Anthropic resolves to Haiku 5.5, OpenAI resolves to GPT-6 Luna
- Failover works correctly since each provider gets a model it recognizes

**Example** — route each orchestration phase to an appropriate model tier:

```env
# Set orchestration model overrides to portable aliases
TRUVAG3_PLAN_MODEL=smart
TRUVAG3_SYNTHESIS_MODEL=default
TRUVAG3_MICRO_RESOLUTION_MODEL=fast
TRUVAG3_RESULT_DISTILL_MODEL=fast

# Optionally control which concrete model each alias maps to per-provider
TRUVAG3_ANTHROPIC_MODEL_SMART=claude-opus-5-5
TRUVAG3_OPENAI_MODEL_SMART=gpt-5.6-sol
TRUVAG3_ANTHROPIC_MODEL_FAST=claude-haiku-5-5
TRUVAG3_OPENAI_MODEL_FAST=gpt-5.6-luna
```

Or programmatically:

```go
orch, err := orchestration.CreateOrchestratorWithOptions(deps,
    orchestration.WithPlanAIOptions(&orchestration.AIOptionsOverride{
        Model: orchestration.StringPtr("smart"),
    }),
    orchestration.WithSynthesisAIOptions(&orchestration.AIOptionsOverride{
        Model:           orchestration.StringPtr("default"),
        ReasoningEffort: orchestration.StringPtr("low"),
    }),
    orchestration.WithMicroResolutionAIOptions(&orchestration.AIOptionsOverride{
        Model: orchestration.StringPtr("fast"),
    }),
    orchestration.WithTieredSelectionAIOptions(&orchestration.AIOptionsOverride{
        Model: orchestration.StringPtr("fast"),
    }),
)
if err != nil {
    return err
}
```

Concrete model names are normally appropriate for a single-provider
`ai.NewClient()`. In a chain they are safe only when every entry accepts that
same literal model ID:

```go
// Safe — single provider, no failover chain
client, err := ai.NewClient(ai.WithProviderAlias("openai"))
if err != nil {
    return err
}
deps.AIClient = client
orch, err := orchestration.CreateOrchestratorWithOptions(deps,
    orchestration.WithPlanAIOptions(&orchestration.AIOptionsOverride{Model: orchestration.StringPtr("o3")}),
    orchestration.WithSynthesisAIOptions(&orchestration.AIOptionsOverride{Model: orchestration.StringPtr("gpt-4.1")}),
    orchestration.WithMicroResolutionAIOptions(&orchestration.AIOptionsOverride{Model: orchestration.StringPtr("gpt-4.1-mini")}),  // OK, no chain
)
if err != nil {
    return err
}
```

---

## Quick Reference

### Environment Variable Cheat Sheet

**API Keys**:
```bash
OPENAI_API_KEY=sk-...
ANTHROPIC_API_KEY=sk-ant-...
GOOGLE_API_KEY=...          # wins over GEMINI_API_KEY when both are set
DEEPSEEK_API_KEY=sk-...
GROQ_API_KEY=gsk-...
XAI_API_KEY=xai-...
MISTRAL_API_KEY=...
QWEN_API_KEY=...
TOGETHER_API_KEY=...
OPENROUTER_API_KEY=...
```

**Base URL Overrides**:
```bash
OPENAI_BASE_URL=https://...
ANTHROPIC_BASE_URL=https://...
GEMINI_BASE_URL=https://...
DEEPSEEK_BASE_URL=https://...
GROQ_BASE_URL=https://...
XAI_BASE_URL=https://...
MISTRAL_BASE_URL=https://...
QWEN_BASE_URL=https://...
TOGETHER_BASE_URL=https://...
OPENROUTER_BASE_URL=https://openrouter.ai/api/v1
OLLAMA_BASE_URL=http://...
```

**Model Alias Overrides**:
```bash
# Pattern: TRUVAG3_{PROVIDER}_MODEL_{ALIAS}
TRUVAG3_OPENAI_MODEL_SMART=gpt-4.1
TRUVAG3_ANTHROPIC_MODEL_FAST=claude-haiku-5-5
TRUVAG3_GROQ_MODEL_DEFAULT=openai/gpt-oss-120b
TRUVAG3_OLLAMA_MODEL_DEFAULT=llama3.2
# For openai.deepseek, strip prefix → TRUVAG3_DEEPSEEK_MODEL_*
```

**Native generation defaults**

| Provider | Effort | Processing |
|---|---|---|
| OpenAI | `TRUVAG3_OPENAI_REASONING_EFFORT` | `TRUVAG3_OPENAI_SERVICE_TIER` |
| Gemini | `TRUVAG3_GEMINI_REASONING_EFFORT` | `TRUVAG3_GEMINI_SERVICE_TIER` |
| Claude | `ai.WithReasoningEffort(...)` | `ai.WithExtra("speed", "fast")` on eligible models |

### Decision Tree: Which Client Type?

```
Do you need 99.9%+ uptime for AI features?
├── YES → Use Chain Client
│         └── Do you need deterministic provider order?
│             ├── YES → WithProviderChain("openai", "anthropic", ...)
│             └── NO  → Auto-detect (no WithProviderChain)
│                       └── Chain built from available API keys, sorted by priority
│
└── NO → Use Single Client
         └── Is cost a concern?
             ├── YES → Compare current provider pricing, quotas, and measured quality
             └── NO → Use your preferred provider
```

### Error Classification Reference

Error classification uses the `core.ProviderError` interface for structured, type-safe decisions. The Chain Client calls `errors.As(err, &pe)` to extract the provider error and inspects its fields:

| `core.ProviderError` Field | Failover? | Rationale |
|-----------------------------|-----------|-----------|
| `StatusCode() == 401` | Yes | Different keys per provider |
| `StatusCode() == 403` | Yes | Permission scopes differ per provider |
| `StatusCode() >= 500` | Yes | Provider outage |
| `StatusCode() == 429` | Yes | Per-provider rate limits |
| `IsTransient() == true` (any status) | Yes | Proxy/CDN issue, not a request problem |
| `IsRetryable() == true` (any status) | Yes | Provider-specific billing, quota or other classified condition may succeed elsewhere |
| Non-`ProviderError` without context cancellation/deadline | Yes | Connection/DNS issue |
| `errors.Is(err, context.Canceled)` | **No** | Returned cancellation identity takes precedence over provider flags |
| `errors.Is(err, context.DeadlineExceeded)` | **No** | Returned deadline identity, including the provider-call timeout, stops the chain |
| `StatusCode() == 400 && !IsTransient() && !IsRetryable()` | **No** | Same input fails everywhere |
| Other 4xx, excluding 401/403/429, with both flags false | **No** | Fix your request |

**Implementation** (`ai/chain_request.go` and `ai/chain_client.go`, simplified):
```go
func shouldFailOver(err error) bool {
    if err == nil || errors.Is(err, context.Canceled) ||
        errors.Is(err, context.DeadlineExceeded) {
        return false
    }
    return !isClientError(err)
}

func isClientError(err error) bool {
    var pe core.ProviderError
    if errors.As(err, &pe) {
        if pe.IsTransient() { return false }          // Proxy errors → failover
        if pe.IsRetryable() { return false }          // Provider-specific conditions → failover
        status := pe.StatusCode()
        return status >= 400 && status < 500 &&
            status != 401 && status != 403 && status != 429  // Auth/rate-limit → failover
    }
    return false // Unstructured/network error → failover
}
```

---

## See Also

- **[ai/README.md](https://github.com/truvaagents/truva-g3/blob/main/ai/README.md)** - AI module overview and quick start
- **[ai/ARCHITECTURE.md](https://github.com/truvaagents/truva-g3/blob/main/ai/ARCHITECTURE.md)** - Technical architecture details
- **[CUSTOM_AI_PROVIDER_GUIDE.md](CUSTOM_AI_PROVIDER_GUIDE.md)** - Request-aware clients, policy, enterprise routing and credentials, custom factories, and codecs
- **[AI_PROVIDER_CHANGE_PLAYBOOK.md](AI_PROVIDER_CHANGE_PLAYBOOK.md)** - Day-0 responses when providers change: broken parameter contracts, new models and providers, auth/endpoint churn, cache safety
- **[LOGGING_IMPLEMENTATION_GUIDE.md](../observability/LOGGING_IMPLEMENTATION_GUIDE.md)** - Logging patterns including AI module logging
- **[DISTRIBUTED_TRACING_GUIDE.md](../observability/DISTRIBUTED_TRACING_GUIDE.md)** - Tracing AI requests in Jaeger
