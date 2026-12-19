# Changelog

## v0.7.2

Requires Go 1.27.5 or later. See the [root changelog](../CHANGELOG.md#v072)
for the coordinated security updates.

- OpenRouter now uses `deepseek/deepseek-v4.1-flash-1214` by default.
  Both this model and the previous Flash model support JSON objects.
  To keep the previous model, set
  `TRUVAG3_OPENROUTER_MODEL_DEFAULT=deepseek/deepseek-v4.1-flash`.
- Native OpenAI now supports `gpt-6.3-astra` for buffered and streaming text
  and JSON on Standard and Fast. The OpenAI default remains `gpt-6.1-sol`.
  See [GPT-6 family support](README.md#gpt-6-family-support) for effort and tier settings.
- Fixed a bug that caused streaming chains to discard stable policy
  fingerprints. Custom clients and wrappers can implement
  `ai.StreamRequestFingerprinter`. If any entry lacks this method, streaming
  still works and the chain reports `Stable=false`. Buffered cache keys are
  unchanged.

## v0.7.0

Requires Go 1.27.4 or newer. See the [root changelog](../CHANGELOG.md)
for coordinated module versions and adoption requirements.

### Added

- Native OpenAI supports GPT-6.2 Sol, GPT-6.2 Astra, and GPT-6.1 Terra for
  buffered and streaming text and JSON. Set `TRUVAG3_OPENAI_SERVICE_TIER` to
  request Fast or Ultrafast on eligible models. Ultrafast uses the Responses
  API. `TRUVAG3_OPENAI_REASONING_EFFORT` sets the client's default effort.
- Gemini GenerateContent supports Gemini 3.8 Flash and Gemini 4 Argon, Carbon,
  Hydrogen, and Neon. Output limits depend on the model and on whether the
  response is streamed. Set `TRUVAG3_GEMINI_SERVICE_TIER` to request Standard,
  Flex, or Priority on a supported model. `TRUVAG3_GEMINI_REASONING_EFFORT`
  sets the client's default thinking level. `AIResponse.ServiceTier` reports
  the tier Google actually served when available.
- Anthropic Messages honors portable reasoning effort for reviewed Claude
  models on direct Messages and Google-managed Vertex, including Fable 5.1,
  Opus 4.5/4.6/4.7/4.8/5, Sonnet 4.6, and Mythos 5/5.1/5.2 and Preview.
  Haiku 4.5 omits inherited effort with a recorded adjustment. An explicit
  unsupported effort fails the selected entry before transport. Misspelled
  client or chain effort defaults fail construction. Existing
  ordered failover can try a compatible entry before output. Native Fast
  processing is opt-in and observed through provider logs and spans.

### Changed

- Gemini's built-in `default` alias now resolves to `gemini-4-neon`. Use
  `TRUVAG3_GEMINI_MODEL_DEFAULT=gemini-3.5-flash-lite` to pin Flash-Lite.
  Neon requires paid Gemini API access and uses high thinking when effort is
  unset. It supports `low`, `medium`, `high` and `xhigh` effort and excludes
  temperature, top-p, top-k and candidate-count controls.
  [Gemini 4 Neon model card](https://aistudio.google.com/docs/models/gemini-4-neon) ·
  [Thinking defaults](https://aistudio.google.com/docs/thinking#understanding-thinking-levels)
- Gemini's `vision` alias now selects `gemini-3.5-flash-lite`, the same model
  used by `fast`. Override the vision mapping with `TRUVAG3_GEMINI_MODEL_VISION`.
- Anthropic's `premium` alias now selects `claude-fable-5-2`. Set
  `TRUVAG3_ANTHROPIC_MODEL_PREMIUM=claude-fable-5` to retain Fable 5. For
  `anthropic.vertex`, map the new semantic ID to an authorized publisher
  model in the application resolver.
- Native `gemini-2.5-flash`, `gemini-3.5-flash`, and `gemini-3.7-flash`
  keep the selected ID in the URL and use successor compatibility rules.
  Google also lists a `gemini-2.5-pro` reroute. The adapter retains its
  exact-ID rules pending a successful native generation.
- Portable bare JSON on Anthropic Messages now returns an unsupported-feature
  error before transport. Supply a schema in `output_config.format` through
  native extras or a versioned provider patch, or request JSON through the
  application prompt.
- Gemini and Claude populate the aggregate provider finish reason. Claude
  preserves HTTP 200 refusals and their usage, including empty responses. Claude
  streaming also surfaces interruption and callback errors with available
  partial results.

### Fixed

- Gemini prompt blocks retain their reason and usage across buffered and
  streamed calls and end chain failover. An interrupted stream also preserves
  a selected candidate's finish reason when its answer is empty.
- Gemini distinguishes text, JSON and enum output in AI-output caches and
  accepts `text/x.enum` with a legacy enum `responseSchema` on buffered and
  streamed requests. Unsupported portable formats fail locally. Client effort and tier typos
  fail at construction.
- OpenAI Ultrafast excludes commentary from answers and recovers missing
  streamed text and published reasoning summaries from completed items and
  terminal responses. GPT-6.2 rejects `message.output_text.logprobs` in a
  Responses `include` list before sending the request. Both native OpenAI
  surfaces distinguish plain text from JSON objects in AI-output caches
  and bypass caching for unversioned native schemas.
- Claude includes prompt-cache reads and writes in input totals and exposes
  cache-read usage. Requests with manual thinking budgets bypass AI-output
  caching so changes to the budget reach Claude.
- Gemini applies per-call reasoning overrides and omissions before validating
  inherited effort. It preserves JSON schema property names such as
  `candidateCount` and collects usage reported after the candidate finishes.
- Gemini streaming returns text and the finish reason from candidate zero.
  Premature EOF or an early `[DONE]` after visible text returns the partial response and
  `core.ErrStreamPartiallyCompleted`.
- Claude requires `message_stop` for a successful stream. An interruption
  after a reported refusal returns the partial result and ends chain failover.
- Claude preserves usage and the finish reason when a token limit leaves no
  visible answer. A completed call ends chain failover. Streaming takes the
  latest reported value of each cumulative token counter.
- Claude fingerprinting and per-call output overrides preserve client defaults.
  An empty `output_config` accepts portable effort. Gemini and Claude accept
  string-keyed Go maps for schemas and bypass caching for unversioned schema extras.
- Claude validates hosted effort against the semantic model. Reviewed models
  and routes that exclude Fast processing reject an explicit Fast request before transport.

## v0.6.2

Requires Go 1.27.3 or newer. See the [root changelog](../CHANGELOG.md)
for coordinated module versions and adoption requirements.

### Fixed

- Reject ambiguous buffered Bedrock Converse results when the SDK reuses a
  text-block object after an unrecognized or null-valued union member. Preserve
  distinct equal-text blocks, the prepared request report and decode-error
  observations; existing chain failover can recover without publishing corrupt
  text. Advance Bedrock's adapter fingerprint to `bedrock-converse-v6` so earlier
  accepted results are not reused from AI-output caches.

### Changed

- Change only OpenRouter's built-in `default` alias to
  `deepseek/deepseek-v4.1-flash` and `smart` alias to `z-ai/glm-5.3`. Keep `fast`
  at `openai/gpt-6-luna` and `code` at `openrouter/pareto-code`. Nonempty alias
  environment overrides, exact model/router pass-through and request budgets
  retain their existing contracts.
- Declare JSON-object support for exact OpenRouter `z-ai/glm-5.3`, independently
  of the alias mapping. No JSON-schema or portable reasoning support is inferred;
  protected routing/privacy constraints and exact budgeting remain unchanged.
- The concrete OpenRouter `default` and `smart` selections can now supply a
  stable AI-output-cache fingerprint under the existing eligibility rules.
  `code`, explicit router selections and router-valued alias overrides remain
  cache-ineligible; a nonempty native `models` fallback list or any unstable
  entry still makes the whole failover chain ineligible.

## v0.6.1

### Fixed

- Preserve the original cause of buffered OpenAI-wire decoding failures through
  `errors.Is`/`errors.As`, with the existing outward diagnostic. Cancellation,
  deadline expiration and interrupted reads remain distinguishable from JSON
  syntax/type errors across providers using the shared codec.
- Classify credible OpenRouter HTTP/in-body 408 as a provider timeout eligible
  for configured bounded recovery. Preserve 408, including typed timeout envelopes;
  known terminal and unknown nonempty error types retain their policies. Other
  compatible aliases, retry budgets/defaults and streaming no-replay are unchanged.
- Preserve both the expired attempt context and a returned provider/decode error
  at the OpenAI-compatible execution boundary only when the error does not already
  match it, retaining the decoder's exact message on mid-body cancellation/timeouts.
  Returned caller or provider-call deadline identity stops recovery, including
  when the outer caller remains active; pre-header timeout behavior is unchanged.
- Distinguish buffered response decoding from observed body-read failures in
  existing AI error observations. Malformed/type-invalid/unfinished JSON at clean
  EOF reports `decode`; an observed non-EOF reader failure reports `transport`.
  Preserve reader and JSON causes and context/partial-stream precedence without
  changing retry decisions, payloads or adding telemetry labels.

## v0.6.0

Requires Go 1.27.2 or newer. See the [root changelog](../CHANGELOG.md)
for coordinated module versions and adoption requirements.

### Compatibility and adoption

- Identify deterministic request-policy rejections (patch validation, mutation,
  Strict compatibility, draft validation and output capacity) as
  `core.ErrInvalidConfiguration` through `errors.Is`. They do not count against
  AI provider-health circuit breakers. Preserve wrapped causes; middleware and
  unknown extension stages retain their cause's classification.
- Clarify existing decoded-retry adoption: native OpenAI and compatible aliases
  skip same-provider retries on classified quota-exhausted HTTP 429 responses.
  Ordinary transient rate limits retain bounded retries; quota exhaustion can
  still fail over to the next chain entry. Request-level mocked chain tests cover
  quota failover, transient recovery and transient exhaustion.

- Align decoded-attempt success logging with transport-only retries: emit
  `ai_http_success` at Debug on first success and include `duration_ms` in
  `ai_request_recovery` at Info. Decoded duration includes response consumption
  and matches the successful attempt span, excluding prior attempts and waits.
  Errors and partial streams emit no success log; retry behavior, response
  fidelity, correlation and logical metric ownership remain unchanged.

- Bound framework-added reasoning headroom before compatibility policy, preserving
  Strict acceptance of valid caller budgets (50,000 × 3 becomes 128,000 for a
  reviewed 128,000-capacity model). Over-cap explicit base budgets still require
  application acknowledgement in Strict; final post-policy capacity checks remain.
  Add `RequestProfile.ReasoningHeadroomLimit`, bounded-headroom report/cache identity,
  and capacity-only 128,000 rows for native `gpt-5.6-sol` (including aliases resolving
  to it) and routed `openai/gpt-5.6-luna`. No new default-effort inference for these
  two rows, metadata fetching, Azure/snapshot capacity inference or retry changes.

- Apply reasoning headroom even with absent effort for reviewed exact native
  GPT-6 Astra/Sol/Luna/GPT-6.1 Sol and routed GPT-6 Luna/GPT-6.1 Sol. Providers
  supply the reviewed fact through `RequestProfile.ReasoningActiveByDefault`;
  no effort is injected and sampling/routing stay unchanged. Unknown defaults,
  explicit omission/`none`, native-only controls and multiplier 1 retain exact
  budgeting. Reports and cache identities distinguish inferred headroom.
- Wire `TRUVAG3_AI_TIMEOUT` into root AI constructors and managed chain entries.
  Positive code > positive-duration environment > existing default. Invalid
  present environment values fail construction. Five-minute defaults, standalone
  Bedrock's 60-minute default, caller deadlines, retry/failover and injected
  clients remain unchanged; output ceilings do not guarantee completion by a deadline.

- Bind active reasoning-token multipliers into the shared OpenAI-wire policy
  fingerprint, preventing AI-output cache reuse across 1x/3x/5x changes.
  Preserve stable identities for non-scaling and explicitly omitted reasoning.
  Align wire validation, output ceilings and effective reports on exact
  integral JSON-number handling, without changing caller-owned wire values.
  Fix overflow in the public legacy `BuildRequestBody` helper; it saturates at
  `math.MaxInt`, while the draft API rejects overflow before dispatch unless a
  reviewed limit safely bounds the derived headroom.

- General provider/managed-chain request timeout now defaults to 5 minutes.
  Explicit standalone Bedrock retains 60 minutes; explicit overrides still win.
  Reasoning-token scaling defaults to 3x, configurable in code or through
  `TRUVAG3_AI_REASONING_TOKEN_MULTIPLIER`; invalid explicit settings fail fast.
  Explicit 1x preserves an exact allowance. Supported active OpenRouter portable
  effort now uses scaling too. Reviewed exact native GPT-6 Astra/Sol/Luna and
  GPT-6.1 Sol, plus routed Luna/Sol, receive a 128000 output ceiling through
  Compatible/Strict policy and final validation. Unknown capacity remains unknown.
  Arithmetic overflow is rejected by the draft API; the legacy map-only helper
  saturates instead of wrapping. Reports record headroom and ceiling adjustments;
  retries, partial completion and routing/privacy ownership are unchanged.

- Set Anthropic `fast` to `claude-haiku-5-5` and `smart`/`code`/`vision` to
  `claude-opus-5-5`, whose standard token rates are lower than their predecessors.
  Sonnet/Fable aliases are unchanged. Add Haiku 5.5 to the existing built-in
  sampling-omission rules with Compatible/Strict adjustment reporting; Opus 5.5
  already matches the Opus 5 rule. Environment/concrete overrides, token budgets,
  native-extra pass-through and other provider catalogs remain unchanged.
  Vertex Claude uses the new semantic IDs too. Adopters should review native
  thinking/tool settings and small output budgets before rollout; see the
  [AI provider guide](README.md).

- Set OpenAI `fast` to `gpt-6-luna` and OpenRouter `fast` to
  `openai/gpt-6-luna`. Calls selecting that alias inherit the new model;
  concrete model pins and non-empty `TRUVAG3_OPENAI_MODEL_FAST` /
  `TRUVAG3_OPENROUTER_MODEL_FAST` overrides still win. Azure shared-catalog
  resolvers receive the new native semantic model. Existing sampling rules,
  reasoning effort, budgets, privacy, retry policy and other aliases are
  unchanged by this fast-tier migration.

- Change OpenAI's general `default` alias from `gpt-5.6-terra` to `gpt-6.1-sol`.
  Planning, synthesis and other calls inheriting the alias adopt it. The fast
  migration is listed separately above; smart, premium, code and vision remain
  unchanged.
  Non-empty `TRUVAG3_OPENAI_MODEL_DEFAULT` overrides and explicit concrete models
  remain authoritative. Azure/shared-catalog resolvers see the new semantic
  default too. Existing `none` effort is rejected for Sol, not silently changed;
  choose a supported effort, explicit omission, or pin the previous model.
- Support native `gpt-6.1-sol` and its hyphen-suffixed variants/snapshots through existing
  reasoning/JSON profiles and final validation. Unlike original GPT-6 Sol,
  GPT-6.1 Sol rejects `none`. Shared-codec consumers also recognize this exact
  family; arbitrary dotted GPT variants are not newly classified.
- Add independent exact OpenRouter `openai/gpt-6.1-sol` capability metadata,
  scoped temperature compatibility rule and fingerprinted final validation.
  Compatible/Strict policy semantics, application overrides within the provider
  contract and privacy routing are preserved. The separate budget update above
  changes active-effort scaling and adds reviewed output ceilings.
  The routed Sol support itself changes no aliases, retries or executor behavior;
  the fast-alias migration is documented separately above.
- Routed Sol final validation accepts JSON-equivalent typed/named reasoning
  maps without changing application values, and rejects null reasoning objects.
  The `openrouter-sol-6.1-v3` contract identity invalidates the earlier guards'
  cached results. Native-tool error guidance distinguishes original GPT-6 Sol
  from GPT-6.1 Sol.
- Validate exact routed Sol's `enabled`/`exclude` booleans and positive integer
  `max_tokens`. Reject disabled reasoning and final `effort` plus `max_tokens`
  combinations, including inherited/patched controls. Preserve exclusion,
  standalone budgets, application policy repair and unrelated extras/routes.
  Clarify that native suffix matching includes variants such as `-pro`, not only
  dated snapshots; recognition does not certify their provider contract.

- Explicit reasoning-effort omission now suppresses codec-default inheritance
  before budget/sampling preparation, including Azure v1. An omitted effort no
  longer applies the client's reasoning-token multiplier. Inherited and explicit
  active effort retain scaling; request reports reflect the final wire budget.
  Explicit-omission drafts carry `reasoning-omission-v1` in their policy identity
  to invalidate cached output from the old semantics. Other effort modes keep
  their identities.
- Compatible-codec surface/profile identities now include the v2 completion
  policy. Consumers of those identities incur a one-time cache invalidation;
  native OpenAI and Azure compatible-codec fingerprints change too. Unrelated
  providers that do not use this codec are outside this identity change.
- Default streaming delivery separates reasoning from final text. Reasoning-only
  callbacks have empty `Content`, nonempty `ReasoningContent` and
  `ContentSource=final` (the delivery policy, not a claim of nonempty final text), and count as
  delivered output for no-replay rules. Consumers must handle both channels.
- Non-HTML real HTTP failures in the decode-aware path now report
  `ai.attempt_status=decoded_error`, retaining the original HTTP status. Direct
  Azure classic/v1 does not adopt this decoded-retry loop.
- `IsReasoningModel` recognizes the GPT-6 family. Direct Azure v1 applies its
  reasoning profile to matching resolved semantic models; classic rejects that
  profile. A deployment's route name is not necessarily its semantic model.

- Add native OpenAI GPT-6 family-boundary matching, model-specific reasoning and
  sampling/tool restrictions, and request-policy validation. Preserve developer
  policy overrides within valid provider contracts. No per-model output-token
  ceiling is introduced by this change.
- Declare JSON-object capability for exact OpenRouter DeepSeek v4.1 Flash and
  GLM 5.3 Flash IDs. The existing JSON/schema and OpenAI-style reasoning row for
  exact GPT-5.6 Luna predates the comparison baseline. These rows do not grant features to unrelated models or
  every upstream endpoint; required-parameter routing remains enforced.

- Separate OpenAI-compatible final answers from provider reasoning by default;
  preserve exact finish reasons and content provenance in buffered/SSE responses,
  debug records and bounded logical-span metadata. Explicit single/chain/direct
  codec compatibility options restore the old substitution/concatenation with
  truthful provenance. Policy fingerprints vary by completion policy; reasoning
  delivery prevents retry/failover after a partial stream.

- Share one provider retry budget across HTTP/transport and classified decoded
  errors in OpenAI-compatible clients. Add an opt-in decode-aware base helper;
  retain other adapters' transport-only behavior and constructor-specific defaults.
  Preserve prepared requests, attempt-local credentials, terminal partial results,
  stream no-replay and chain/breaker ownership. Attempt spans now distinguish
  decoded failures from real HTTP status and carry available per-attempt usage.
  OpenRouter intentionally narrows actual non-HTML HTTP-error retries: unknown
  nonempty types on 429/5xx and untyped 501/505 no longer retry the same provider.
  Outer chain failover is unchanged; request-level regression tests pin this
  difference from other OpenAI-compatible HTTP routes.

- Add exact OpenRouter GPT-6 Luna capabilities and a scoped temperature-removal
  rule using the existing request-policy engine and Compatible/Strict modes.
  Preserve native-provider behavior, unrelated rule fingerprints and protected
  routing/privacy. Metadata/offline checks are not live inference certification.
- Classify unsupported client-default reasoning effort as Debug adaptation in
  OpenAI-compatible and direct Azure classic/v1 clients. Retain omission reports
  (add the missing Azure adjustment); preserve explicit unsupported errors and
  legacy per-request/native-extra warnings. No retry/failover policy changes.

## v0.5.0

See the [root changelog](../CHANGELOG.md) for the co-versioned release.
