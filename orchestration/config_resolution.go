package orchestration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

// EnvironmentMode controls whether and how ResolveOrchestratorConfig reads
// deployment environment variables.
type EnvironmentMode uint8

const (
	EnvironmentDisabled EnvironmentMode = iota
	EnvironmentCompatible
	EnvironmentStrict
)

// ConfigDiagnosticReason is a bounded classification. It deliberately never
// contains the rejected environment value.
type ConfigDiagnosticReason string

const (
	ConfigReasonEmptyValue                 ConfigDiagnosticReason = "empty_value"
	ConfigReasonInvalidBoolean             ConfigDiagnosticReason = "invalid_boolean"
	ConfigReasonInvalidInteger             ConfigDiagnosticReason = "invalid_integer"
	ConfigReasonInvalidFloat               ConfigDiagnosticReason = "invalid_float"
	ConfigReasonInvalidDuration            ConfigDiagnosticReason = "invalid_duration"
	ConfigReasonInvalidEnum                ConfigDiagnosticReason = "invalid_enum"
	ConfigReasonOutOfRange                 ConfigDiagnosticReason = "out_of_range"
	ConfigReasonInvalidJSON                ConfigDiagnosticReason = "invalid_json"
	ConfigReasonInvalidConfiguration       ConfigDiagnosticReason = "invalid_configuration"
	ConfigReasonTelemetryDependencyMissing ConfigDiagnosticReason = "telemetry_dependency_missing"
	ConfigReasonTelemetryBootstrapFailed   ConfigDiagnosticReason = "telemetry_bootstrap_failed"
)

// ConfigFallbackAction describes the bounded fallback taken for a diagnostic.
type ConfigFallbackAction string

const (
	ConfigActionIgnored   ConfigFallbackAction = "ignored"
	ConfigActionCoerced   ConfigFallbackAction = "coerced"
	ConfigActionDefaulted ConfigFallbackAction = "defaulted"
)

// ConfigDiagnostic reports a fallback without retaining raw values, secrets,
// prompt bodies, or provider credentials.
type ConfigDiagnostic struct {
	Variable string
	Reason   ConfigDiagnosticReason
	Action   ConfigFallbackAction
}

// ConfigResolution describes the selected configuration layers.
type ConfigResolution struct {
	Base        *OrchestratorConfig
	Environment EnvironmentMode
	LookupEnv   func(string) (string, bool)
	Options     []OrchestratorOption
}

// ConfigResolutionResult contains an independent validated configuration and
// bounded compatible-mode fallbacks. The legacy DefaultConfigWithDiagnostics
// helper reports fatal resolution failure in Err, with Config nil.
type ConfigResolutionResult struct {
	Config      *OrchestratorConfig
	Diagnostics []ConfigDiagnostic
	Err         error
}

// ConfigEnvironmentError identifies one fatal invalid environment setting
// without exposing its raw value.
type ConfigEnvironmentError struct {
	Variable string
	Reason   ConfigDiagnosticReason
}

func (e *ConfigEnvironmentError) Error() string {
	return fmt.Sprintf("invalid environment configuration for %s: %s", e.Variable, e.Reason)
}

var ErrInvalidOrchestratorConfig = errors.New("invalid orchestrator configuration")
var ErrOrchestratorConstruction = errors.New("orchestrator construction failed")

const configFallbackMetric = "orchestration.config.fallback"

// NewDefaultOrchestratorConfig returns deterministic framework defaults and
// never reads process environment.
func NewDefaultOrchestratorConfig() *OrchestratorConfig {
	planMaxTokens := defaultPlanMaxTokens
	synthesisTemp := float32(0.5)
	synthesisMaxTokens := defaultSynthesisMaxTokens
	microMaxTokens := 2000

	return &OrchestratorConfig{
		RoutingMode:                      ModeAutonomous,
		SynthesisStrategy:                StrategyLLM,
		HistorySize:                      100,
		MetricsEnabled:                   true,
		ConversationTokenBudget:          48000,
		ConversationRecentTurnsPreserved: 4,
		ConversationSummaryCacheSize:     256,
		CacheEnabled:                     true,
		CacheTTL:                         5 * time.Minute,
		ExecutionOptions: ExecutionOptions{
			MaxConcurrency:            25,
			StepTimeout:               defaultStepTimeout,
			TotalTimeout:              defaultOutboundHTTPTimeout,
			RetryAttempts:             3,
			RetryDelay:                2 * time.Second,
			StepRetryMaxHintWait:      defaultStepRetryMaxHintWait,
			CircuitBreaker:            true,
			FailureThreshold:          5,
			RecoveryTimeout:           30 * time.Second,
			ValidationFeedbackEnabled: true,
			MaxValidationRetries:      2,
		},
		CapabilityProviderType:         "default",
		EnableTelemetry:                true,
		EnableFallback:                 true,
		EnableHybridResolution:         true,
		FailedOperationView:            FailedOperationViewConfig{MaxValueBytes: 4096, MaxStepBytes: 16384, MaxPromptBytes: 32768},
		PlanParseRetryEnabled:          true,
		PlanParseMaxRetries:            2,
		PlanMaxTokens:                  planMaxTokens,
		SynthesisMaxTokens:             synthesisMaxTokens,
		SynthesisTemperature:           roundLegacyFloat(float64(synthesisTemp)),
		MicroResolutionMaxTokens:       microMaxTokens,
		legacyAIOptionBridge:           true,
		HallucinationValidationEnabled: true,
		HallucinationRetryEnabled:      true,
		HallucinationMaxRetries:        1,
		EnableTieredResolution:         true,
		TieredResolution: TieredCapabilityConfig{
			MinToolsForTiering: 20,
			SelectionMaxTokens: defaultTieredSelectionMaxTokens,
			RetryEnabled:       true,
			MaxRetries:         2,
		},
		IterativePlanning: IterativePlanConfig{
			Enabled:                      true,
			MaxPhases:                    defaultMaxPhases,
			MaxTotalSteps:                200,
			PhaseTimeout:                 defaultPhaseTimeout,
			MaxValidationRounds:          defaultMaxValidationRounds,
			RegenerationFeedbackMaxBytes: defaultRegenerationFeedbackMaxBytes,
		},
		SemanticRetry: SemanticRetryConfig{
			Enabled:                   true,
			MaxAttempts:               2,
			TriggerStatusCodes:        []int{400, 422},
			EnableForIndependentSteps: true,
		},
		LLMDebug: DefaultLLMDebugConfig(),
		HITL:     DefaultHITLConfig(),
		ResultTrim: ResultTrimConfig{
			Enabled:                      true,
			MaxResultBytes:               defaultResultMaxBytes,
			MaxTotalPromptBytes:          defaultResultTotalBytes,
			MaxMicroResolutionBytes:      65536,
			MaxAgentInputBytes:           0,
			SchemaGuidedMappingThreshold: 16384,
		},
		ContinuationResultMaxChars:            10000,
		ContinuationResultMaxTotalChars:       defaultContinuationTotalBytes,
		ContinuationMaxEscalations:            8,
		ContinuationDigestArraySample:         defaultDigestSampleN,
		ContinuationDigestScalarMax:           defaultDigestScalarMax,
		ContinuationDigestMaxKeys:             defaultDigestMaxKeys,
		RemediationFailurePatternMinFailures:  2,
		RemediationFailurePatternSignatureLen: 120,
		RemediationFailurePatternDisplayLen:   80,
		ResultDistill: ResultDistillConfig{
			Enabled:                 true,
			DistillThreshold:        defaultDistillThreshold,
			PreFilterBudget:         defaultPreFilterBudget,
			TargetSize:              4096,
			Model:                   "fast",
			CacheTTL:                5 * time.Minute,
			CompactionDeadline:      45 * time.Second,
			ModelContextTokens:      defaultModelContextTokens,
			MapConcurrency:          8,
			MapReduceThresholdBytes: 0,
		},
		Skills: SkillConfig{
			Enabled:                 false,
			DomainCompatibilityMode: SkillDomainCompatibilityWarn,
			Cache: SkillContentCacheConfig{
				Mode:     SkillContentCacheLocal,
				MaxBytes: DefaultSkillContentCacheCapacityBytes,
			},
			Limits: defaultSkillRuntimeLimits(),
		},
		ExecutionStore:             DefaultExecutionStoreConfig(),
		stepRetryBackoff:           core.DefaultBackoffConfig(),
		executionStoreWriteTimeout: defaultExecutionStoreWriteTimeout,
		executionCleanupTimeout:    5 * time.Second,
	}
}

// ResolveOrchestratorConfig applies exactly the selected layers in order and
// returns a validated independent configuration.
func ResolveOrchestratorConfig(input ConfigResolution) (*ConfigResolutionResult, error) {
	if input.Environment != EnvironmentDisabled &&
		input.Environment != EnvironmentCompatible &&
		input.Environment != EnvironmentStrict {
		return nil, fmt.Errorf("%w: unknown environment mode", ErrInvalidOrchestratorConfig)
	}
	base := input.Base
	defaultBase := base == nil
	if base == nil {
		base = NewDefaultOrchestratorConfig()
	}
	config := cloneOrchestratorConfig(base)
	// Skill defaults are applied after environment and code layers so partial
	// typed configuration retains explicit-Go -> environment -> default
	// precedence. Other established config families retain their existing flow.
	if defaultBase {
		config.Skills = SkillConfig{}
	}
	lookup := input.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}

	resolver := configEnvResolver{mode: input.Environment, lookup: lookup}
	if input.Environment != EnvironmentDisabled {
		if err := resolver.apply(config, input.Environment == EnvironmentStrict); err != nil {
			return nil, err
		}
	}
	for _, option := range input.Options {
		if option != nil {
			option(config)
		}
	}
	if input.Environment != EnvironmentDisabled {
		if err := resolver.applySkills(config); err != nil {
			return nil, err
		}
	}
	normalizeOrchestratorConfig(config)
	if err := ValidateOrchestratorConfig(config); err != nil {
		return nil, err
	}
	return &ConfigResolutionResult{
		Config:      cloneOrchestratorConfig(config),
		Diagnostics: append([]ConfigDiagnostic(nil), resolver.diagnostics...),
	}, nil
}

// DefaultConfigWithDiagnostics preserves legacy environment loading. Check Err
// before using Config: fatal errors are not converted to permissive defaults.
func DefaultConfigWithDiagnostics() ConfigResolutionResult {
	return defaultConfigWithDiagnostics(os.LookupEnv)
}

func defaultConfigWithDiagnostics(lookup func(string) (string, bool)) ConfigResolutionResult {
	result, err := ResolveOrchestratorConfig(ConfigResolution{
		Environment: EnvironmentCompatible,
		LookupEnv:   lookup,
	})
	if err == nil {
		return *result
	}

	return ConfigResolutionResult{Err: err}
}

// DefaultConfig is the legacy errorless environment helper. On fatal resolution
// failure it returns a non-executable config carrying the error; validation and
// every orchestrator constructor reject it. Prefer ResolveOrchestratorConfig
// or check DefaultConfigWithDiagnostics.Err when inspecting configuration fields.
func DefaultConfig() *OrchestratorConfig {
	result := DefaultConfigWithDiagnostics()
	if result.Err != nil {
		return &OrchestratorConfig{resolutionErr: result.Err}
	}
	emitConfigFallbackMetrics(result.Diagnostics)
	return result.Config
}

func emitConfigFallbackMetrics(diagnostics []ConfigDiagnostic) {
	for _, diagnostic := range diagnostics {
		telemetry.Counter(
			configFallbackMetric,
			"module", telemetry.ModuleOrchestration,
			"variable", diagnostic.Variable,
			"reason", string(diagnostic.Reason),
			"action", string(diagnostic.Action),
		)
	}
}

func normalizeOrchestratorConfig(config *OrchestratorConfig) {
	if config.ExecutionOptions.StepRetryMaxHintWait == 0 {
		config.ExecutionOptions.StepRetryMaxHintWait = defaultStepRetryMaxHintWait
	}
	// Zero code values are unset; negative values remain invalid for validation.
	if resolved, err := resolveFailedOperationView(config.FailedOperationView); err == nil {
		config.FailedOperationView = resolved
	}
	if !config.executionCleanupTimeoutSet && config.executionCleanupTimeout == 0 {
		config.executionCleanupTimeout = 5 * time.Second
	}
	if config.executionStoreWriteTimeout == 0 {
		config.executionStoreWriteTimeout = defaultExecutionStoreWriteTimeout
	}
	if config.IterativePlanning.Enabled {
		config.PromptConfig.IterativePlanConfig = &config.IterativePlanning
	} else {
		config.PromptConfig.IterativePlanConfig = nil
	}
	normalizeSkillConfig(&config.Skills)
}

// ValidateOrchestratorConfig validates effective behavior after every selected
// layer has been applied.
func ValidateOrchestratorConfig(config *OrchestratorConfig) error {
	if err := validateOrchestratorConstructionConfig(config); err != nil {
		return err
	}
	return validateResolvedOrchestratorConfig(config)
}

// Legacy constructors accept partial configuration. Enforce the same lifecycle,
// projection and prompt invariants there without changing unrelated legacy zero
// semantics. Canonical construction additionally validates every resolved limit.
func validateOrchestratorConstructionConfig(config *OrchestratorConfig) error {
	if config == nil {
		return fmt.Errorf("%w: config is nil", ErrInvalidOrchestratorConfig)
	}
	if config.resolutionErr != nil {
		return fmt.Errorf("%w: %w", ErrInvalidOrchestratorConfig, config.resolutionErr)
	}
	if config.executionCleanupTimeout <= 0 {
		return fmt.Errorf("%w: execution.cleanup_timeout must be greater than zero", ErrInvalidOrchestratorConfig)
	}
	if config.ExecutionOptions.StepRetryMaxHintWait <= 0 {
		return fmt.Errorf("%w: execution.step_retry_max_hint_wait must be greater than zero", ErrInvalidOrchestratorConfig)
	}
	// Legacy partial configs keep zero-as-unset for the selector. Reject a
	// negative correction budget before any factory bootstrap or resources.
	if config.EnableTieredResolution && config.IterativePlanning.RegenerationFeedbackMaxBytes < 0 {
		return fmt.Errorf("%w: iterative.regeneration_feedback_max_bytes must be non-negative", ErrInvalidOrchestratorConfig)
	}
	if _, err := resolveFailedOperationView(config.FailedOperationView); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidOrchestratorConfig, err)
	}
	if err := validateSynthesisStrategy(config.SynthesisStrategy); err != nil {
		return err
	}
	if err := validatePromptInvariantConfig(config); err != nil {
		return err
	}
	if err := validateSkillRuntimeConfig(config); err != nil {
		return fmt.Errorf("%w: %w", errInvalidSkillRuntimeConfig, err)
	}
	return nil
}

func validateResolvedOrchestratorConfig(config *OrchestratorConfig) error {
	positive := []struct {
		name  string
		value int
	}{
		{"history_size", config.HistorySize},
		{"execution.max_concurrency", config.ExecutionOptions.MaxConcurrency},
		{"execution.retry_attempts", config.ExecutionOptions.RetryAttempts},
		{"conversation_token_budget", config.ConversationTokenBudget},
		{"conversation_recent_turns_preserved", config.ConversationRecentTurnsPreserved},
		{"conversation_summary_cache_size", config.ConversationSummaryCacheSize},
		{"iterative.max_phases", config.IterativePlanning.MaxPhases},
		{"iterative.max_total_steps", config.IterativePlanning.MaxTotalSteps},
		{"iterative.max_validation_rounds", config.IterativePlanning.MaxValidationRounds},
		{"iterative.regeneration_feedback_max_bytes", config.IterativePlanning.RegenerationFeedbackMaxBytes},
		{"tiered.min_tools", config.TieredResolution.MinToolsForTiering},
		{"tiered.selection_max_tokens", config.TieredResolution.SelectionMaxTokens},
		{"result_trim.max_result_bytes", config.ResultTrim.MaxResultBytes},
		{"result_trim.max_total_prompt_bytes", config.ResultTrim.MaxTotalPromptBytes},
		{"result_trim.max_micro_resolution_bytes", config.ResultTrim.MaxMicroResolutionBytes},
		{"continuation.result_max_chars", config.ContinuationResultMaxChars},
		{"continuation.result_max_total_chars", config.ContinuationResultMaxTotalChars},
		{"continuation.digest_array_sample", config.ContinuationDigestArraySample},
		{"continuation.digest_scalar_max", config.ContinuationDigestScalarMax},
		{"continuation.digest_max_keys", config.ContinuationDigestMaxKeys},
		{"remediation.min_failures", config.RemediationFailurePatternMinFailures},
		{"remediation.signature_len", config.RemediationFailurePatternSignatureLen},
		{"remediation.display_len", config.RemediationFailurePatternDisplayLen},
	}
	for _, field := range positive {
		if field.value <= 0 {
			return fmt.Errorf("%w: %s must be greater than zero", ErrInvalidOrchestratorConfig, field.name)
		}
	}
	positiveDurations := []struct {
		name  string
		value time.Duration
	}{
		{"execution.step_timeout", config.ExecutionOptions.StepTimeout},
		{"execution.total_timeout", config.ExecutionOptions.TotalTimeout},
		{"iterative.phase_timeout", config.IterativePlanning.PhaseTimeout},
		{"step_retry.initial_delay", config.stepRetryBackoff.InitialDelay},
		{"step_retry.max_delay", config.stepRetryBackoff.MaxDelay},
		{"execution_store.write_timeout", config.executionStoreWriteTimeout},
		{"execution.cleanup_timeout", config.executionCleanupTimeout},
	}
	for _, field := range positiveDurations {
		if field.value <= 0 {
			return fmt.Errorf("%w: %s must be greater than zero", ErrInvalidOrchestratorConfig, field.name)
		}
	}
	nonNegative := []struct {
		name  string
		value int
	}{
		{"plan_parse_max_retries", config.PlanParseMaxRetries},
		{"hallucination_max_retries", config.HallucinationMaxRetries},
		{"semantic_retry.max_attempts", config.SemanticRetry.MaxAttempts},
		{"tiered.max_retries", config.TieredResolution.MaxRetries},
		{"result_trim.max_agent_input_bytes", config.ResultTrim.MaxAgentInputBytes},
		{"result_trim.schema_mapping_threshold", config.ResultTrim.SchemaGuidedMappingThreshold},
		{"continuation.max_escalations", config.ContinuationMaxEscalations},
		{"result_distill.map_reduce_threshold", config.ResultDistill.MapReduceThresholdBytes},
	}
	for _, field := range nonNegative {
		if field.value < 0 {
			return fmt.Errorf("%w: %s must be non-negative", ErrInvalidOrchestratorConfig, field.name)
		}
	}
	if config.CapabilityProviderType != "default" && config.CapabilityProviderType != "service" {
		return fmt.Errorf("%w: unknown capability provider type", ErrInvalidOrchestratorConfig)
	}
	if config.CapabilityProviderType == "service" && config.CapabilityService.Endpoint == "" {
		return fmt.Errorf("%w: capability service endpoint is required", ErrInvalidOrchestratorConfig)
	}
	if _, err := NewDefaultPromptBuilder(&config.PromptConfig); err != nil {
		return fmt.Errorf("%w: prompt config: %v", ErrInvalidOrchestratorConfig, err)
	}
	return nil
}

func validatePromptInvariantConfig(config *OrchestratorConfig) error {
	if config == nil {
		return fmt.Errorf("%w: config is nil", ErrInvalidOrchestratorConfig)
	}
	if config.PlanAIOptions != nil && config.PlanAIOptions.SystemPrompt != nil &&
		containsRuntimeContextTag(*config.PlanAIOptions.SystemPrompt) {
		return fmt.Errorf("%w: plan AI system prompt contains reserved runtime_context tag", ErrInvalidOrchestratorConfig)
	}
	if containsRuntimeContextTag(config.PromptConfig.SystemInstructions) {
		return fmt.Errorf("%w: prompt system instructions contain reserved runtime_context tag", ErrInvalidOrchestratorConfig)
	}
	return nil
}

func validateSynthesisStrategy(strategy SynthesisStrategy) error {
	switch strategy {
	case StrategyLLM, StrategyTemplate, StrategySimple:
		return nil
	case StrategyCustom:
		return fmt.Errorf("%w: custom synthesis requires an explicit synthesizer contract", ErrInvalidOrchestratorConfig)
	default:
		return fmt.Errorf("%w: unknown synthesis strategy", ErrInvalidOrchestratorConfig)
	}
}

// OrchestratorConfigIdentity contains a sanitized behavior summary and stable
// fingerprint. It excludes prompt bodies, secrets, endpoints, and raw env data.
type OrchestratorConfigIdentity struct {
	Summary     map[string]interface{}
	Fingerprint string
	// CacheEligible is true only when every behavior-affecting value in the
	// projection has a deterministic identity. Callers must not use Fingerprint
	// as a cache dimension unless CacheEligible is true.
	CacheEligible bool
}

func ResolveOrchestratorConfigIdentity(config *OrchestratorConfig) (OrchestratorConfigIdentity, error) {
	if err := ValidateOrchestratorConfig(config); err != nil {
		return OrchestratorConfigIdentity{}, err
	}

	// Start from the exported JSON configuration so new behavior fields enter
	// the identity by default. Remove content-bearing or credential-bearing
	// values before the map can leave this function. Their bounded identities
	// below preserve change detection without exposing the values themselves.
	sanitized := cloneOrchestratorConfig(config)
	sanitized.CapabilityService.Endpoint = ""
	sanitized.PromptConfig = PromptConfig{}
	sanitizeAIOptionsForIdentity(sanitized.PlanAIOptions)
	sanitizeAIOptionsForIdentity(sanitized.SynthesisAIOptions)
	sanitizeAIOptionsForIdentity(sanitized.MicroResolutionAIOptions)
	sanitizeAIOptionsForIdentity(sanitized.TieredSelectionAIOptions)
	sanitizeAIOptionsForIdentity(sanitized.ErrorAnalysisAIOptions)
	sanitizeAIOptionsForIdentity(sanitized.ResultDistillAIOptions)

	encodedConfig, err := json.Marshal(sanitized)
	if err != nil {
		return OrchestratorConfigIdentity{}, fmt.Errorf("encode sanitized config identity: %w", err)
	}
	var summary map[string]interface{}
	if err := json.Unmarshal(encodedConfig, &summary); err != nil {
		return OrchestratorConfigIdentity{}, fmt.Errorf("decode sanitized config identity: %w", err)
	}

	summary["configuration_presence"] = map[string]interface{}{
		"capability_endpoint":        config.CapabilityService.Endpoint != "",
		"oauth_token":                config.OAuthToken != "",
		"propagated_header_count":    len(config.PropagatedHeaders),
		"step_callback":              config.ExecutionOptions.OnStepComplete != nil,
		"llm_debug_store":            config.LLMDebugStore != nil,
		"execution_store_backend":    config.ExecutionStoreBackend != nil,
		"capability_fallback":        config.CapabilityService.FallbackProvider != nil,
		"capability_circuit_breaker": config.CapabilityService.CircuitBreaker != nil,
	}
	summary["private_runtime_policy"] = map[string]interface{}{
		"step_retry_initial_delay_ms":  config.stepRetryBackoff.InitialDelay.Milliseconds(),
		"step_retry_max_delay_ms":      config.stepRetryBackoff.MaxDelay.Milliseconds(),
		"step_retry_max_hint_wait_ms":  config.ExecutionOptions.StepRetryMaxHintWait.Milliseconds(),
		"execution_store_timeout_ms":   config.executionStoreWriteTimeout.Milliseconds(),
		"execution_cleanup_timeout_ns": config.executionCleanupTimeout.Nanoseconds(),
	}
	promptIdentity, promptStable := promptConfigContentIdentity(config.PromptConfig)
	planIdentity, planStable := aiOptionsContentIdentity(config.PlanAIOptions)
	synthesisIdentity, synthesisStable := aiOptionsContentIdentity(config.SynthesisAIOptions)
	microIdentity, microStable := aiOptionsContentIdentity(config.MicroResolutionAIOptions)
	tieredIdentity, tieredStable := aiOptionsContentIdentity(config.TieredSelectionAIOptions)
	errorIdentity, errorStable := aiOptionsContentIdentity(config.ErrorAnalysisAIOptions)
	distillIdentity, distillStable := aiOptionsContentIdentity(config.ResultDistillAIOptions)
	cacheEligible := promptStable && planStable && synthesisStable && microStable &&
		tieredStable && errorStable && distillStable
	// Arbitrary restriction behavior has no inferred semantic identity.
	cacheEligible = cacheEligible && config.FailedOperationView.InputPolicy == nil
	summary["failed_operation_input_policy_present"] = config.FailedOperationView.InputPolicy != nil
	summary["content_identity"] = map[string]interface{}{
		"prompt_config":               promptIdentity,
		"plan_ai_options":             planIdentity,
		"synthesis_ai_options":        synthesisIdentity,
		"micro_resolution_ai_options": microIdentity,
		"tiered_selection_ai_options": tieredIdentity,
		"error_analysis_ai_options":   errorIdentity,
		"result_distill_ai_options":   distillIdentity,
	}

	encoded, err := json.Marshal(summary)
	if err != nil {
		return OrchestratorConfigIdentity{}, fmt.Errorf("encode config identity: %w", err)
	}
	identity := OrchestratorConfigIdentity{Summary: summary, CacheEligible: cacheEligible}
	if cacheEligible {
		digest := sha256.Sum256(encoded)
		identity.Fingerprint = hex.EncodeToString(digest[:])
	}
	return identity, nil
}

func promptConfigContentIdentity(config PromptConfig) (string, bool) {
	// IterativePlanConfig is derived from OrchestratorConfig.IterativePlanning
	// during construction. The canonical field is already present in the
	// exported projection, so pointer population must not change the identity.
	config.IterativePlanConfig = nil
	return identityDigest(config)
}

func sanitizeAIOptionsForIdentity(options *AIOptionsOverride) {
	if options == nil {
		return
	}
	options.SystemPrompt = nil
	options.Extra = nil
	options.Headers = nil
}

func aiOptionsContentIdentity(options *AIOptionsOverride) (string, bool) {
	if options == nil {
		return "", true
	}
	content := struct {
		SystemPrompt *string
		Extra        map[string]interface{}
	}{
		SystemPrompt: options.SystemPrompt,
		Extra:        options.Extra,
	}
	return identityDigest(content)
}

func identityDigest(value interface{}) (string, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		// A configuration that contains a non-JSON provider extension remains
		// usable; its identity is explicitly unstable rather than leaking the
		// value or failing otherwise valid orchestration construction.
		return "unstable", false
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), true
}

func cloneOrchestratorConfig(source *OrchestratorConfig) *OrchestratorConfig {
	if source == nil {
		return nil
	}
	cloned := *source
	cloned.PlanAIOptions = cloneAIOptionsOverride(source.PlanAIOptions)
	cloned.SynthesisAIOptions = cloneAIOptionsOverride(source.SynthesisAIOptions)
	cloned.MicroResolutionAIOptions = cloneAIOptionsOverride(source.MicroResolutionAIOptions)
	cloned.TieredSelectionAIOptions = cloneAIOptionsOverride(source.TieredSelectionAIOptions)
	cloned.ErrorAnalysisAIOptions = cloneAIOptionsOverride(source.ErrorAnalysisAIOptions)
	cloned.ResultDistillAIOptions = cloneAIOptionsOverride(source.ResultDistillAIOptions)
	cloned.SkillActivationAIOptions = cloneAIOptionsOverride(source.SkillActivationAIOptions)
	cloned.SkillResourceAIOptions = cloneAIOptionsOverride(source.SkillResourceAIOptions)
	cloned.Skills = cloneSkillConfig(source.Skills)
	cloned.SemanticRetry.TriggerStatusCodes = append([]int(nil), source.SemanticRetry.TriggerStatusCodes...)
	cloned.ExcludedCapabilities = append([]string(nil), source.ExcludedCapabilities...)
	cloned.PropagatedHeaders = cloneStringMap(source.PropagatedHeaders)
	cloned.PromptConfig.AdditionalTypeRules = append([]TypeRule(nil), source.PromptConfig.AdditionalTypeRules...)
	for index := range cloned.PromptConfig.AdditionalTypeRules {
		cloned.PromptConfig.AdditionalTypeRules[index].TypeNames = append([]string(nil), source.PromptConfig.AdditionalTypeRules[index].TypeNames...)
	}
	cloned.PromptConfig.CustomInstructions = append([]string(nil), source.PromptConfig.CustomInstructions...)
	if source.PromptConfig.IncludeAntiPatterns != nil {
		value := *source.PromptConfig.IncludeAntiPatterns
		cloned.PromptConfig.IncludeAntiPatterns = &value
	}
	cloned.PromptConfig.IterativePlanConfig = nil
	cloned.HITL.SensitiveCapabilities = append([]string(nil), source.HITL.SensitiveCapabilities...)
	cloned.HITL.SensitiveAgents = append([]string(nil), source.HITL.SensitiveAgents...)
	cloned.HITL.StepSensitiveCapabilities = append([]string(nil), source.HITL.StepSensitiveCapabilities...)
	cloned.HITL.StepSensitiveAgents = append([]string(nil), source.HITL.StepSensitiveAgents...)
	cloned.ResultTrim.PreserveKeys = append([]string(nil), source.ResultTrim.PreserveKeys...)
	if source.IterativePlanning.Enabled {
		cloned.PromptConfig.IterativePlanConfig = &cloned.IterativePlanning
	}
	return &cloned
}

func cloneAIOptionsOverride(source *AIOptionsOverride) *AIOptionsOverride {
	if source == nil {
		return nil
	}
	cloned := *source
	if source.Model != nil {
		value := *source.Model
		cloned.Model = &value
	}
	if source.Temperature != nil {
		value := *source.Temperature
		cloned.Temperature = &value
	}
	if source.MaxTokens != nil {
		value := *source.MaxTokens
		cloned.MaxTokens = &value
	}
	if source.SystemPrompt != nil {
		value := *source.SystemPrompt
		cloned.SystemPrompt = &value
	}
	if source.ReasoningEffort != nil {
		value := *source.ReasoningEffort
		cloned.ReasoningEffort = &value
	}
	if source.ResponseFormat != nil {
		value := *source.ResponseFormat
		cloned.ResponseFormat = &value
	}
	if source.Extra != nil {
		cloned.Extra = make(map[string]interface{}, len(source.Extra))
		for key, value := range source.Extra {
			cloned.Extra[key] = value
		}
	}
	cloned.Headers = cloneStringMap(source.Headers)
	return &cloned
}

type configEnvResolver struct {
	mode        EnvironmentMode
	lookup      func(string) (string, bool)
	diagnostics []ConfigDiagnostic
}

func (r *configEnvResolver) diagnostic(variable string, reason ConfigDiagnosticReason, action ConfigFallbackAction) {
	r.diagnostics = append(r.diagnostics, ConfigDiagnostic{Variable: variable, Reason: reason, Action: action})
}

func (r *configEnvResolver) invalid(
	variable string,
	reason ConfigDiagnosticReason,
	action ConfigFallbackAction,
) error {
	if r.mode == EnvironmentStrict {
		return &ConfigEnvironmentError{Variable: variable, Reason: reason}
	}
	r.diagnostic(variable, reason, action)
	return nil
}

func (r *configEnvResolver) raw(variable string) (string, bool, error) {
	value, present := r.lookup(variable)
	if !present {
		return "", false, nil
	}
	if value != "" {
		return value, true, nil
	}
	if err := r.invalid(variable, ConfigReasonEmptyValue, ConfigActionIgnored); err != nil {
		return "", false, err
	}
	return "", false, nil
}

func (r *configEnvResolver) text(variable string) (string, bool, error) {
	return r.raw(variable)
}

func (r *configEnvResolver) boolean(variable string) (bool, bool, error) {
	raw, present, err := r.raw(variable)
	if err != nil || !present {
		return false, false, err
	}
	switch strings.ToLower(raw) {
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	default:
		if err := r.invalid(variable, ConfigReasonInvalidBoolean, ConfigActionCoerced); err != nil {
			return false, false, err
		}
		// Preserve the legacy strings.ToLower(value) == "true" coercion.
		return false, true, nil
	}
}

func (r *configEnvResolver) integer(
	variable string,
	minimum int,
) (int, bool, error) {
	raw, present, err := r.raw(variable)
	if err != nil || !present {
		return 0, false, err
	}
	value, parseErr := strconv.Atoi(raw)
	if parseErr != nil {
		if err := r.invalid(variable, ConfigReasonInvalidInteger, ConfigActionDefaulted); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	if value < minimum {
		if err := r.invalid(variable, ConfigReasonOutOfRange, ConfigActionDefaulted); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	return value, true, nil
}

func (r *configEnvResolver) duration(
	variable string,
	positive bool,
) (time.Duration, bool, error) {
	raw, present, err := r.raw(variable)
	if err != nil || !present {
		return 0, false, err
	}
	value, parseErr := time.ParseDuration(raw)
	if parseErr != nil {
		if err := r.invalid(variable, ConfigReasonInvalidDuration, ConfigActionDefaulted); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	if positive && value <= 0 {
		if err := r.invalid(variable, ConfigReasonOutOfRange, ConfigActionDefaulted); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	return value, true, nil
}

func (r *configEnvResolver) floatRange(
	variable string,
	minimum float64,
	maximum float64,
) (float64, bool, error) {
	raw, present, err := r.raw(variable)
	if err != nil || !present {
		return 0, false, err
	}
	value, parseErr := strconv.ParseFloat(raw, 32)
	if parseErr != nil {
		if err := r.invalid(variable, ConfigReasonInvalidFloat, ConfigActionDefaulted); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < minimum || value > maximum {
		if err := r.invalid(variable, ConfigReasonOutOfRange, ConfigActionDefaulted); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	return value, true, nil
}

func (r *configEnvResolver) aliasedText(
	standard string,
	framework string,
) (string, bool, error) {
	if _, present := r.lookup(standard); present {
		return r.text(standard)
	}
	return r.text(framework)
}

func (r *configEnvResolver) skillRaw(variable string) (string, bool, error) {
	value, present := r.lookup(variable)
	if !present {
		return "", false, nil
	}
	if strings.TrimSpace(value) == "" {
		return "", false, &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonEmptyValue}
	}
	return value, true, nil
}

func (r *configEnvResolver) skillPositiveInt(variable string, target *int) error {
	if *target < 0 {
		return nil
	}
	if *target > 0 {
		return nil
	}
	raw, present, err := r.skillRaw(variable)
	if err != nil || !present {
		return err
	}
	value, parseErr := strconv.Atoi(raw)
	if parseErr != nil {
		return &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonInvalidInteger}
	}
	if value <= 0 {
		return &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonOutOfRange}
	}
	*target = value
	return nil
}

func (r *configEnvResolver) skillNonNegativeInt(variable string, target *int) error {
	if *target != 0 {
		return nil
	}
	raw, present, err := r.skillRaw(variable)
	if err != nil || !present {
		return err
	}
	value, parseErr := strconv.Atoi(raw)
	if parseErr != nil {
		return &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonInvalidInteger}
	}
	if value < 0 {
		return &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonOutOfRange}
	}
	*target = value
	return nil
}

func (r *configEnvResolver) applySkills(config *OrchestratorConfig) error {
	if raw, present, err := r.skillRaw("TRUVAG3_SKILLS_ENABLED"); err != nil {
		return err
	} else if present {
		value, parseErr := strconv.ParseBool(raw)
		if parseErr != nil {
			return &ConfigEnvironmentError{Variable: "TRUVAG3_SKILLS_ENABLED", Reason: ConfigReasonInvalidBoolean}
		}
		config.Skills.Enabled = value
	}

	if raw, present, err := r.skillRaw("TRUVAG3_SKILL_BINDINGS_JSON"); err != nil {
		return err
	} else if present {
		bindings, decodeErr := decodeSkillBindingsJSON([]byte(raw))
		if decodeErr != nil {
			return &ConfigEnvironmentError{Variable: "TRUVAG3_SKILL_BINDINGS_JSON", Reason: ConfigReasonInvalidJSON}
		}
		config.Skills.Bindings = bindings
		config.Skills.bindingSource = SkillBindingsFromEnvironment
	}

	if config.Skills.DomainCompatibilityMode == "" {
		if raw, present, err := r.skillRaw("TRUVAG3_SKILL_DOMAIN_COMPATIBILITY_MODE"); err != nil {
			return err
		} else if present {
			mode := SkillDomainCompatibilityMode(strings.ToLower(raw))
			switch mode {
			case SkillDomainCompatibilityOff, SkillDomainCompatibilityWarn, SkillDomainCompatibilityEnforce:
				config.Skills.DomainCompatibilityMode = mode
			default:
				return &ConfigEnvironmentError{Variable: "TRUVAG3_SKILL_DOMAIN_COMPATIBILITY_MODE", Reason: ConfigReasonInvalidEnum}
			}
		}
	}
	if config.Skills.Cache.Mode == "" {
		if raw, present, err := r.skillRaw("TRUVAG3_SKILL_CACHE_MODE"); err != nil {
			return err
		} else if present {
			mode := SkillContentCacheMode(strings.ToLower(raw))
			switch mode {
			case SkillContentCacheLocal, SkillContentCacheDisabled:
				config.Skills.Cache.Mode = mode
			default:
				return &ConfigEnvironmentError{Variable: "TRUVAG3_SKILL_CACHE_MODE", Reason: ConfigReasonInvalidEnum}
			}
		}
	}

	limits := &config.Skills.Limits
	for _, setting := range []struct {
		variable string
		target   *int
	}{
		{"TRUVAG3_SKILL_MAX_BINDINGS", &limits.MaxBindings},
		{"TRUVAG3_SKILL_MAX_AUTO_CANDIDATES", &limits.MaxAutoCandidates},
		{"TRUVAG3_SKILL_CATALOG_TOKEN_BUDGET", &limits.CatalogTokenBudget},
		{"TRUVAG3_SKILL_MAX_RESOURCE_CANDIDATES", &limits.MaxResourceCandidates},
		{"TRUVAG3_SKILL_RESOURCE_CATALOG_TOKEN_BUDGET", &limits.ResourceCatalogTokenBudget},
		{"TRUVAG3_SKILL_MAX_ACTIVE_SKILLS", &limits.MaxActiveSkills},
		{"TRUVAG3_SKILL_TOTAL_TOKEN_BUDGET", &limits.TotalTokenBudget},
		{"TRUVAG3_SKILL_MAIN_TOKEN_BUDGET", &limits.MainTokenBudget},
		{"TRUVAG3_SKILL_RESOURCE_TOKEN_BUDGET", &limits.ResourceTokenBudget},
		{"TRUVAG3_SKILL_MAX_RESOURCES_PER_PHASE", &limits.MaxResourcesPerPhase},
		{"TRUVAG3_SKILL_MAX_RESOURCES_PER_EXECUTION", &limits.MaxResourcesPerExecution},
		{"TRUVAG3_SKILL_RESOLUTION_MAX_TOKENS", &limits.ResolutionMaxTokens},
		{"TRUVAG3_SKILL_SYNTHESIS_TOKEN_BUDGET", &limits.SynthesisTokenBudget},
		{"TRUVAG3_SKILL_CACHE_MAX_BYTES", &config.Skills.Cache.MaxBytes},
	} {
		if err := r.skillPositiveInt(setting.variable, setting.target); err != nil {
			return err
		}
	}
	if err := r.skillNonNegativeInt("TRUVAG3_SKILL_EFFECTIVE_INPUT_TOKEN_BUDGET", &limits.EffectiveInputTokenBudget); err != nil {
		return err
	}
	if limits.RegistryReadTimeout == 0 {
		if raw, present, err := r.skillRaw("TRUVAG3_SKILL_REGISTRY_READ_TIMEOUT"); err != nil {
			return err
		} else if present {
			value, parseErr := time.ParseDuration(raw)
			if parseErr != nil {
				return &ConfigEnvironmentError{Variable: "TRUVAG3_SKILL_REGISTRY_READ_TIMEOUT", Reason: ConfigReasonInvalidDuration}
			}
			if value <= 0 {
				return &ConfigEnvironmentError{Variable: "TRUVAG3_SKILL_REGISTRY_READ_TIMEOUT", Reason: ConfigReasonOutOfRange}
			}
			limits.RegistryReadTimeout = value
		}
	}

	if limits.ResourceSelectionAttemptTimeout == 0 {
		const variable = "TRUVAG3_SKILL_RESOURCE_SELECTION_ATTEMPT_TIMEOUT"
		if raw, present, err := r.skillRaw(variable); err != nil {
			return err
		} else if present {
			value, parseErr := time.ParseDuration(raw)
			if parseErr != nil {
				return &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonInvalidDuration}
			}
			if value < 0 {
				return &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonOutOfRange}
			}
			limits.ResourceSelectionAttemptTimeout = value
		}
	}

	active := config.Skills.Enabled && len(config.Skills.Bindings) > 0
	if !active {
		return nil
	}
	if err := r.applySkillModel("TRUVAG3_SKILL_ACTIVATION_MODEL", &config.SkillActivationAIOptions); err != nil {
		return err
	}
	if err := r.applySkillModel("TRUVAG3_SKILL_RESOURCE_MODEL", &config.SkillResourceAIOptions); err != nil {
		return err
	}
	if config.SkillPromptGuidance.Activation == "" {
		guidance, err := r.loadSkillGuidanceFile("TRUVAG3_SKILL_ACTIVATION_GUIDANCE_FILE")
		if err != nil {
			return err
		}
		config.SkillPromptGuidance.Activation = guidance
	}
	if config.SkillPromptGuidance.Resource == "" {
		guidance, err := r.loadSkillGuidanceFile("TRUVAG3_SKILL_RESOURCE_GUIDANCE_FILE")
		if err != nil {
			return err
		}
		config.SkillPromptGuidance.Resource = guidance
	}
	return nil
}

func (r *configEnvResolver) applySkillModel(variable string, options **AIOptionsOverride) error {
	if *options != nil && (*options).Model != nil {
		return nil
	}
	raw, present, err := r.skillRaw(variable)
	if err != nil || !present {
		return err
	}
	*options = ensureAIOptionsOverride(*options)
	(*options).Model = StringPtr(strings.TrimSpace(raw))
	return nil
}

func (r *configEnvResolver) loadSkillGuidanceFile(variable string) (string, error) {
	path, present, err := r.skillRaw(variable)
	if err != nil || !present {
		return "", err
	}
	file, openErr := os.Open(path) // #nosec G304 -- explicit deployment-owned mounted path
	if openErr != nil {
		return "", &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonInvalidConfiguration}
	}
	defer func() { _ = file.Close() }()
	data, readErr := io.ReadAll(io.LimitReader(file, maxSkillGuidanceBytes+1))
	if readErr != nil || len(data) > maxSkillGuidanceBytes {
		return "", &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonOutOfRange}
	}
	guidance := normalizeSkillMetadataText(string(data))
	if guidance == "" {
		return "", &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonEmptyValue}
	}
	if err := validateSkillPromptGuidance(SkillPromptGuidance{Activation: guidance}); err != nil {
		return "", &ConfigEnvironmentError{Variable: variable, Reason: ConfigReasonInvalidConfiguration}
	}
	return guidance, nil
}

func decodeSkillBindingsJSON(data []byte) ([]SkillBinding, error) {
	if err := rejectDuplicateSkillJSONFields(data); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var bindings []SkillBinding
	if err := decoder.Decode(&bindings); err != nil {
		return nil, err
	}
	if bindings == nil {
		return nil, errors.New("skill bindings must be a JSON array")
	}
	if err := ensureSkillJSONEOF(decoder); err != nil {
		return nil, err
	}
	return bindings, nil
}

func (r *configEnvResolver) apply(config *OrchestratorConfig, includePrompt bool) error {
	setPositiveInt := func(variable string, target *int) error {
		value, set, err := r.integer(variable, 1)
		if err != nil {
			return err
		}
		if set {
			*target = value
		}
		return nil
	}
	setNonNegativeInt := func(variable string, target *int) error {
		value, set, err := r.integer(variable, 0)
		if err != nil {
			return err
		}
		if set {
			*target = value
		}
		return nil
	}
	setPositiveDuration := func(variable string, target *time.Duration) error {
		value, set, err := r.duration(variable, true)
		if err != nil {
			return err
		}
		if set {
			*target = value
		}
		return nil
	}
	setBoolean := func(variable string, target *bool) error {
		value, set, err := r.boolean(variable)
		if err != nil {
			return err
		}
		if set {
			*target = value
		}
		return nil
	}
	setText := func(variable string, target *string) error {
		value, set, err := r.text(variable)
		if err != nil {
			return err
		}
		if set {
			*target = value
		}
		return nil
	}

	for _, setting := range []struct {
		variable string
		target   *int
	}{
		{"TRUVAG3_EXECUTION_MAX_CONCURRENCY", &config.ExecutionOptions.MaxConcurrency},
		{"TRUVAG3_STEP_RETRY_MAX_ATTEMPTS", &config.ExecutionOptions.RetryAttempts},
		{"TRUVAG3_CONVERSATION_TOKEN_BUDGET", &config.ConversationTokenBudget},
		{"TRUVAG3_CONVERSATION_RECENT_TURNS_PRESERVED", &config.ConversationRecentTurnsPreserved},
		{"TRUVAG3_CONVERSATION_SUMMARY_CACHE_SIZE", &config.ConversationSummaryCacheSize},
	} {
		if err := setPositiveInt(setting.variable, setting.target); err != nil {
			return err
		}
	}
	if err := setPositiveDuration("TRUVAG3_EXECUTION_STEP_TIMEOUT", &config.ExecutionOptions.StepTimeout); err != nil {
		return err
	}
	if err := setPositiveDuration("TRUVAG3_ORCHESTRATION_TIMEOUT", &config.ExecutionOptions.TotalTimeout); err != nil {
		return err
	}
	if err := setPositiveDuration("TRUVAG3_STEP_RETRY_INITIAL_DELAY", &config.stepRetryBackoff.InitialDelay); err != nil {
		return err
	}
	if err := setPositiveDuration("TRUVAG3_STEP_RETRY_MAX_DELAY", &config.stepRetryBackoff.MaxDelay); err != nil {
		return err
	}
	if err := setPositiveDuration("TRUVAG3_STEP_RETRY_MAX_HINT_WAIT", &config.ExecutionOptions.StepRetryMaxHintWait); err != nil {
		return err
	}
	if err := setPositiveDuration("TRUVAG3_EXECUTION_STORE_WRITE_TIMEOUT", &config.executionStoreWriteTimeout); err != nil {
		return err
	}
	// This new lifecycle control fails fast in both environment modes; omission
	// alone selects its default. Do not silently disable bounded cleanup.
	if raw, present := r.lookup("TRUVAG3_EXECUTION_CLEANUP_TIMEOUT"); present {
		if strings.TrimSpace(raw) == "" {
			return &ConfigEnvironmentError{Variable: "TRUVAG3_EXECUTION_CLEANUP_TIMEOUT", Reason: ConfigReasonEmptyValue}
		}
		value, err := time.ParseDuration(raw)
		if err != nil {
			return &ConfigEnvironmentError{Variable: "TRUVAG3_EXECUTION_CLEANUP_TIMEOUT", Reason: ConfigReasonInvalidDuration}
		}
		if value <= 0 {
			return &ConfigEnvironmentError{Variable: "TRUVAG3_EXECUTION_CLEANUP_TIMEOUT", Reason: ConfigReasonOutOfRange}
		}
		config.executionCleanupTimeout, config.executionCleanupTimeoutSet = value, true
	}

	serviceURL, set, err := r.aliasedText("CAPABILITY_SERVICE_URL", "TRUVAG3_CAPABILITY_SERVICE_URL")
	if err != nil {
		return err
	}
	if set {
		config.CapabilityProviderType = "service"
		config.CapabilityService.Endpoint = serviceURL
	}

	for _, setting := range []struct {
		variable string
		target   *bool
	}{
		{"TRUVAG3_PLAN_RETRY_ENABLED", &config.PlanParseRetryEnabled},
		{"TRUVAG3_PLAN_REFINEMENT_ENABLED", &config.PlanRefinementEnabled},
		{"TRUVAG3_HALLUCINATION_VALIDATION_ENABLED", &config.HallucinationValidationEnabled},
		{"TRUVAG3_HALLUCINATION_RETRY_ENABLED", &config.HallucinationRetryEnabled},
		{"TRUVAG3_SEMANTIC_RETRY_ENABLED", &config.SemanticRetry.Enabled},
		{"TRUVAG3_SEMANTIC_RETRY_INDEPENDENT_STEPS", &config.SemanticRetry.EnableForIndependentSteps},
		{"TRUVAG3_TIERED_RESOLUTION_ENABLED", &config.EnableTieredResolution},
		{"TRUVAG3_TIERED_SELECTION_RETRY_ENABLED", &config.TieredResolution.RetryEnabled},
		{"TRUVAG3_ITERATIVE_PLANNING_ENABLED", &config.IterativePlanning.Enabled},
		{"TRUVAG3_LLM_DEBUG_ENABLED", &config.LLMDebug.Enabled},
		{"TRUVAG3_HITL_ENABLED", &config.HITL.Enabled},
		{"TRUVAG3_HITL_REQUIRE_PLAN_APPROVAL", &config.HITL.RequirePlanApproval},
		{"TRUVAG3_RESULT_TRIM_ENABLED", &config.ResultTrim.Enabled},
		{"TRUVAG3_RESULT_DISTILL_ENABLED", &config.ResultDistill.Enabled},
		{"TRUVAG3_FAILED_OPERATION_VIEW_DISABLED", &config.FailedOperationView.Disabled},
		{"TRUVAG3_EXECUTION_DEBUG_STORE_ENABLED", &config.ExecutionStore.Enabled},
	} {
		if err := setBoolean(setting.variable, setting.target); err != nil {
			return err
		}
	}

	for _, setting := range []struct {
		variable string
		target   *int
	}{
		{"TRUVAG3_PLAN_RETRY_MAX", &config.PlanParseMaxRetries},
		{"TRUVAG3_HALLUCINATION_MAX_RETRIES", &config.HallucinationMaxRetries},
		{"TRUVAG3_SEMANTIC_RETRY_MAX_ATTEMPTS", &config.SemanticRetry.MaxAttempts},
		{"TRUVAG3_TIERED_SELECTION_RETRY_MAX", &config.TieredResolution.MaxRetries},
		{"TRUVAG3_HITL_ESCALATE_AFTER_RETRIES", &config.HITL.EscalateAfterRetries},
		{"TRUVAG3_RESULT_TRIM_SCHEMA_MAPPING_THRESHOLD", &config.ResultTrim.SchemaGuidedMappingThreshold},
		{"TRUVAG3_CONTINUATION_MAX_ESCALATIONS", &config.ContinuationMaxEscalations},
		{"TRUVAG3_RESULT_DISTILL_MAPREDUCE_THRESHOLD", &config.ResultDistill.MapReduceThresholdBytes},
	} {
		if err := setNonNegativeInt(setting.variable, setting.target); err != nil {
			return err
		}
	}

	for _, setting := range []struct {
		variable string
		target   *int
	}{
		{"TRUVAG3_TIERED_MIN_TOOLS", &config.TieredResolution.MinToolsForTiering},
		{"TRUVAG3_TIERED_SELECTION_MAX_TOKENS", &config.TieredResolution.SelectionMaxTokens},
		{"TRUVAG3_ITERATIVE_MAX_PHASES", &config.IterativePlanning.MaxPhases},
		{"TRUVAG3_ITERATIVE_MAX_TOTAL_STEPS", &config.IterativePlanning.MaxTotalSteps},
		{"TRUVAG3_ITERATIVE_MAX_VALIDATION_ROUNDS", &config.IterativePlanning.MaxValidationRounds},
		{"TRUVAG3_ITERATIVE_REGENERATION_FEEDBACK_MAX_BYTES", &config.IterativePlanning.RegenerationFeedbackMaxBytes},
		{"TRUVAG3_RESULT_TRIM_MAX_BYTES", &config.ResultTrim.MaxResultBytes},
		{"TRUVAG3_RESULT_TRIM_MAX_TOTAL_BYTES", &config.ResultTrim.MaxTotalPromptBytes},
		{"TRUVAG3_RESULT_TRIM_MAX_MICRO_BYTES", &config.ResultTrim.MaxMicroResolutionBytes},
		{"TRUVAG3_CONTINUATION_RESULT_MAX_CHARS", &config.ContinuationResultMaxChars},
		{"TRUVAG3_CONTINUATION_RESULT_MAX_TOTAL_CHARS", &config.ContinuationResultMaxTotalChars},
		{"TRUVAG3_FAILED_OPERATION_MAX_VALUE_BYTES", &config.FailedOperationView.MaxValueBytes},
		{"TRUVAG3_FAILED_OPERATION_MAX_STEP_BYTES", &config.FailedOperationView.MaxStepBytes},
		{"TRUVAG3_FAILED_OPERATION_MAX_PROMPT_BYTES", &config.FailedOperationView.MaxPromptBytes},
		{"TRUVAG3_CONTINUATION_DIGEST_ARRAY_SAMPLE", &config.ContinuationDigestArraySample},
		{"TRUVAG3_CONTINUATION_DIGEST_SCALAR_MAX", &config.ContinuationDigestScalarMax},
		{"TRUVAG3_CONTINUATION_DIGEST_MAX_KEYS", &config.ContinuationDigestMaxKeys},
		{"TRUVAG3_FAILURE_PATTERN_MIN_FAILURES", &config.RemediationFailurePatternMinFailures},
		{"TRUVAG3_FAILURE_PATTERN_SIGNATURE_LEN", &config.RemediationFailurePatternSignatureLen},
		{"TRUVAG3_FAILURE_PATTERN_DISPLAY_LEN", &config.RemediationFailurePatternDisplayLen},
		{"TRUVAG3_RESULT_DISTILL_THRESHOLD", &config.ResultDistill.DistillThreshold},
		{"TRUVAG3_RESULT_DISTILL_PREFILTER", &config.ResultDistill.PreFilterBudget},
		{"TRUVAG3_RESULT_DISTILL_TARGET", &config.ResultDistill.TargetSize},
		{"TRUVAG3_RESULT_DISTILL_CONTEXT_TOKENS", &config.ResultDistill.ModelContextTokens},
		{"TRUVAG3_RESULT_DISTILL_MAP_CONCURRENCY", &config.ResultDistill.MapConcurrency},
		{"TRUVAG3_EXECUTION_DEBUG_CONVERSATION_QUERY_LIMIT", &config.ExecutionStore.ConversationQueryLimit},
		{"TRUVAG3_EXECUTION_DEBUG_INDEX_SCAN_LIMIT", &config.ExecutionStore.ConversationIndexScanLimit},
	} {
		if err := setPositiveInt(setting.variable, setting.target); err != nil {
			return err
		}
	}
	for _, setting := range []struct {
		variable string
		target   *int
		options  **AIOptionsOverride
	}{
		{"TRUVAG3_PLAN_MAX_TOKENS", &config.PlanMaxTokens, &config.PlanAIOptions},
		{"TRUVAG3_SYNTHESIS_MAX_TOKENS", &config.SynthesisMaxTokens, &config.SynthesisAIOptions},
		{"TRUVAG3_MICRO_RESOLUTION_MAX_TOKENS", &config.MicroResolutionMaxTokens, &config.MicroResolutionAIOptions},
	} {
		value, set, err := r.integer(setting.variable, 1)
		if err != nil {
			return err
		}
		if set {
			*setting.target = value
			*setting.options = ensureAIOptionsOverride(*setting.options)
			(*setting.options).MaxTokens = IntPtr(value)
		}
	}
	// Fidelity-first: zero disables the optional agent-input byte guard.
	if err := setNonNegativeInt("TRUVAG3_RESULT_TRIM_MAX_AGENT_INPUT_BYTES", &config.ResultTrim.MaxAgentInputBytes); err != nil {
		return err
	}

	if err := setPositiveDuration("TRUVAG3_ITERATIVE_PHASE_TIMEOUT", &config.IterativePlanning.PhaseTimeout); err != nil {
		return err
	}
	for _, setting := range []struct {
		variable string
		target   *time.Duration
	}{
		{"TRUVAG3_LLM_DEBUG_TTL", &config.LLMDebug.TTL},
		{"TRUVAG3_LLM_DEBUG_ERROR_TTL", &config.LLMDebug.ErrorTTL},
		{"TRUVAG3_HITL_DEFAULT_TIMEOUT", &config.HITL.DefaultTimeout},
		{"TRUVAG3_RESULT_DISTILL_CACHE_TTL", &config.ResultDistill.CacheTTL},
		{"TRUVAG3_RESULT_DISTILL_DEADLINE", &config.ResultDistill.CompactionDeadline},
		{"TRUVAG3_EXECUTION_DEBUG_TTL", &config.ExecutionStore.TTL},
		{"TRUVAG3_EXECUTION_DEBUG_ERROR_TTL", &config.ExecutionStore.ErrorTTL},
	} {
		if err := setPositiveDuration(setting.variable, setting.target); err != nil {
			return err
		}
	}

	if value, set, err := r.floatRange("TRUVAG3_SYNTHESIS_TEMPERATURE", 0, 2); err != nil {
		return err
	} else if set {
		config.SynthesisTemperature = roundLegacyFloat(value)
		config.SynthesisAIOptions = ensureAIOptionsOverride(config.SynthesisAIOptions)
		config.SynthesisAIOptions.Temperature = Float32Ptr(float32(value))
	}

	for _, setting := range []struct {
		variable string
		target   *string
	}{
		{"TRUVAG3_PLAN_MODEL", &config.PlanModel},
		{"TRUVAG3_SYNTHESIS_MODEL", &config.SynthesisModel},
		{"TRUVAG3_MICRO_RESOLUTION_MODEL", &config.MicroResolutionModel},
		{"TRUVAG3_RESULT_DISTILL_MODEL", &config.ResultDistill.Model},
		{"TRUVAG3_EXECUTION_DEBUG_KEY_PREFIX", &config.ExecutionStore.KeyPrefix},
		{"TRUVAG3_AGENT_NAME", &config.Name},
		{"TRUVAG3_OAUTH_TOKEN", &config.OAuthToken},
	} {
		if err := setText(setting.variable, setting.target); err != nil {
			return err
		}
	}
	if config.PlanModel != "" {
		if _, present := r.lookup("TRUVAG3_PLAN_MODEL"); present {
			config.PlanAIOptions = ensureAIOptionsOverride(config.PlanAIOptions)
			config.PlanAIOptions.Model = StringPtr(config.PlanModel)
		}
	}
	if config.SynthesisModel != "" {
		if _, present := r.lookup("TRUVAG3_SYNTHESIS_MODEL"); present {
			config.SynthesisAIOptions = ensureAIOptionsOverride(config.SynthesisAIOptions)
			config.SynthesisAIOptions.Model = StringPtr(config.SynthesisModel)
		}
	}
	if config.MicroResolutionModel != "" {
		if _, present := r.lookup("TRUVAG3_MICRO_RESOLUTION_MODEL"); present {
			config.MicroResolutionAIOptions = ensureAIOptionsOverride(config.MicroResolutionAIOptions)
			config.MicroResolutionAIOptions.Model = StringPtr(config.MicroResolutionModel)
		}
	}

	if value, set, err := r.text("TRUVAG3_HITL_DEFAULT_ACTION"); err != nil {
		return err
	} else if set {
		switch strings.ToLower(value) {
		case "approve":
			config.HITL.DefaultAction = CommandApprove
		case "reject":
			config.HITL.DefaultAction = CommandReject
		case "abort":
			config.HITL.DefaultAction = CommandAbort
		default:
			if err := r.invalid("TRUVAG3_HITL_DEFAULT_ACTION", ConfigReasonInvalidEnum, ConfigActionDefaulted); err != nil {
				return err
			}
		}
	}

	for _, setting := range []struct {
		variable string
		target   *[]string
		trim     bool
	}{
		{"TRUVAG3_HITL_SENSITIVE_CAPABILITIES", &config.HITL.SensitiveCapabilities, false},
		{"TRUVAG3_HITL_SENSITIVE_AGENTS", &config.HITL.SensitiveAgents, false},
		{"TRUVAG3_HITL_STEP_SENSITIVE_CAPABILITIES", &config.HITL.StepSensitiveCapabilities, false},
		{"TRUVAG3_HITL_STEP_SENSITIVE_AGENTS", &config.HITL.StepSensitiveAgents, false},
		{"TRUVAG3_EXCLUDED_CAPABILITIES", &config.ExcludedCapabilities, true},
	} {
		value, set, err := r.text(setting.variable)
		if err != nil {
			return err
		}
		if !set {
			continue
		}
		parts := strings.Split(value, ",")
		if setting.trim {
			filtered := make([]string, 0, len(parts))
			for _, part := range parts {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					filtered = append(filtered, trimmed)
				}
			}
			parts = filtered
		}
		*setting.target = parts
	}

	if includePrompt {
		if err := applyPromptEnvironment(&config.PromptConfig, r, false); err != nil {
			return err
		}
	}
	return nil
}

func ensureAIOptionsOverride(options *AIOptionsOverride) *AIOptionsOverride {
	if options == nil {
		return &AIOptionsOverride{}
	}
	return options
}

func applyPromptEnvironment(
	config *PromptConfig,
	resolver *configEnvResolver,
	appendValues bool,
) error {
	if value, set, err := resolver.text("TRUVAG3_PROMPT_TEMPLATE_FILE"); err != nil {
		return err
	} else if set {
		config.TemplateFile = value
	}
	if value, set, err := resolver.text("TRUVAG3_PROMPT_DOMAIN"); err != nil {
		return err
	} else if set {
		config.Domain = value
	}

	if value, set, err := resolver.text("TRUVAG3_PROMPT_TYPE_RULES"); err != nil {
		return err
	} else if set {
		var rules []TypeRule
		if decodeErr := json.Unmarshal([]byte(value), &rules); decodeErr != nil {
			if resolver.mode == EnvironmentStrict || appendValues {
				return &ConfigEnvironmentError{Variable: "TRUVAG3_PROMPT_TYPE_RULES", Reason: ConfigReasonInvalidJSON}
			}
			resolver.diagnostic("TRUVAG3_PROMPT_TYPE_RULES", ConfigReasonInvalidJSON, ConfigActionDefaulted)
		} else {
			for _, rule := range rules {
				if validateErr := ValidateTypeRule(rule); validateErr != nil {
					if resolver.mode == EnvironmentStrict || appendValues {
						return &ConfigEnvironmentError{Variable: "TRUVAG3_PROMPT_TYPE_RULES", Reason: ConfigReasonInvalidConfiguration}
					}
					resolver.diagnostic("TRUVAG3_PROMPT_TYPE_RULES", ConfigReasonInvalidConfiguration, ConfigActionDefaulted)
					rules = nil
					break
				}
			}
			if appendValues {
				config.AdditionalTypeRules = append(config.AdditionalTypeRules, rules...)
			} else if rules != nil {
				config.AdditionalTypeRules = rules
			}
		}
	}

	if value, set, err := resolver.text("TRUVAG3_PROMPT_CUSTOM_INSTRUCTIONS"); err != nil {
		return err
	} else if set {
		var instructions []string
		if decodeErr := json.Unmarshal([]byte(value), &instructions); decodeErr != nil {
			if resolver.mode == EnvironmentStrict || appendValues {
				return &ConfigEnvironmentError{Variable: "TRUVAG3_PROMPT_CUSTOM_INSTRUCTIONS", Reason: ConfigReasonInvalidJSON}
			}
			resolver.diagnostic("TRUVAG3_PROMPT_CUSTOM_INSTRUCTIONS", ConfigReasonInvalidJSON, ConfigActionDefaulted)
		} else if appendValues {
			config.CustomInstructions = append(config.CustomInstructions, instructions...)
		} else {
			config.CustomInstructions = instructions
		}
	}
	return nil
}

// applyMapReduceThresholdEnv is retained for package compatibility and tests;
// it delegates to the same typed environment parser used by the resolver.
func applyMapReduceThresholdEnv(current int) int {
	config := NewDefaultOrchestratorConfig()
	config.ResultDistill.MapReduceThresholdBytes = current
	resolver := configEnvResolver{mode: EnvironmentCompatible, lookup: os.LookupEnv}
	if err := resolver.apply(config, false); err != nil {
		return current
	}
	return config.ResultDistill.MapReduceThresholdBytes
}
