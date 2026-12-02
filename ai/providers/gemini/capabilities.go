package gemini

import "strings"

const (
	capabilitySnapshotVersion       = "gemini-generate-content-v1beta-2026-12-02"
	lifecycleExclusionThresholdDays = 45
	geminiInputTokenLimit           = 1_048_576
	geminiOutputTokenLimit          = 65_536
	geminiLifecycleSource           = "https://aistudio.google.com/docs/deprecations"
	geminiModelCapabilitySource     = "https://aistudio.google.com/docs/models"
	geminiThinkingCapabilitySource  = "https://aistudio.google.com/docs/thinking?generate-content=true"
	geminiLatestModelContractSource = "https://aistudio.google.com/docs/whats-new-gemini-3.8"
)

type thinkingLevelSet uint8

const (
	thinkingMinimal thinkingLevelSet = 1 << iota
	thinkingLow
	thinkingMedium
	thinkingHigh
	thinkingXHigh
)

type generationMethodSet uint8

const (
	methodGenerate generationMethodSet = 1 << iota
	methodStream
)

type wireSurfaceSet uint8

const surfaceGenerateContent wireSurfaceSet = 1 << iota

type modelLifecycle uint8

const (
	lifecycleStable modelLifecycle = iota
	lifecyclePreview
)

type floatCapability struct {
	Supported  bool
	HasDefault bool
	Default    float64
	Min        float64
	Max        float64
}

type intCapability struct {
	Supported  bool
	HasDefault bool
	Default    int
	Min        int
}

type modelCapabilities struct {
	ModelID                  string
	LifecycleStage           modelLifecycle
	Methods                  generationMethodSet
	Surfaces                 wireSurfaceSet
	InputTokenLimit          int
	OutputTokenLimit         int
	StreamOutputTokenLimit   int
	SupportsProcessingTiers  bool
	ThinkingLevels           thinkingLevelSet
	Temperature              floatCapability
	TopP                     floatCapability
	TopK                     intCapability
	ForbidTemperature        bool
	ForbidTopP               bool
	ForbidTopK               bool
	ForbidCandidateCount     bool
	RejectPrefilledModelTurn bool
}

type modelCoverageDecision struct {
	ModelID              string
	Surface              string
	LifecycleSource      string
	CapabilitySource     string
	EvaluatedOn          string
	ShutdownOn           string
	DaysRemaining        int
	Replacement          string
	RerouteOn            string
	Rerouted             bool
	Included             bool
	ExclusionExplanation string
}

func lifecycleAllowsInclusion(shutdownOn string, daysRemaining int) bool {
	return strings.TrimSpace(shutdownOn) == "" || daysRemaining >= lifecycleExclusionThresholdDays
}

// The snapshot keeps API reroutes separate from endpoint retirements. An
// already-rerouted endpoint can remain a supported exact model ID.
// The 2.5 Pro URL returned 404 in the post-cutoff check. Preserve its exact-ID
// rules until a native generation confirms the documented 3.8 Flash route.
var modelCoverageSnapshot = [...]modelCoverageDecision{
	{ModelID: "gemini-2.5-pro", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-12-02", DaysRemaining: -1, RerouteOn: "2026-12-01", Replacement: "gemini-3.8-flash", Included: true},
	{ModelID: "gemini-2.5-flash", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-12-02", DaysRemaining: -1, RerouteOn: "2026-12-01", Rerouted: true, Replacement: "gemini-3.5-flash-lite", Included: true},
	{ModelID: "gemini-2.5-flash-lite", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-3.1-pro-preview", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-3.1-flash-lite", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", ShutdownOn: "2027-05-07", DaysRemaining: 166, Replacement: "gemini-3.5-flash-lite", Included: true},
	{ModelID: "gemini-3-flash-preview", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Replacement: "gemini-3.6-flash", Included: true},
	{ModelID: "gemini-3.5-flash", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Rerouted: true, Replacement: "gemini-3.6-flash", Included: true},
	{ModelID: "gemini-3.5-flash-lite", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-3.6-flash", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-3.7-flash", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Rerouted: true, Replacement: "gemini-3.8-flash", Included: true},
	{ModelID: "gemini-3.8-flash", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-4-argon", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-4-carbon", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-4-hydrogen", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-4-neon", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", DaysRemaining: -1, Included: true},
	{ModelID: "gemini-3-pro-preview", Surface: "generate-content", LifecycleSource: geminiLifecycleSource, CapabilitySource: geminiModelCapabilitySource, EvaluatedOn: "2026-11-22", ShutdownOn: "2026-03-09", DaysRemaining: -258, Replacement: "gemini-3.1-pro-preview", Included: false, ExclusionExplanation: "retired before the capability snapshot"},
}

var defaultSamplingCapabilities = struct {
	temperature floatCapability
	topP        floatCapability
	topK        intCapability
}{
	temperature: floatCapability{Supported: true, HasDefault: true, Default: 1, Min: 0, Max: 2},
	topP:        floatCapability{Supported: true, HasDefault: true, Default: 0.95, Min: 0, Max: 1},
	topK:        intCapability{Supported: true, HasDefault: true, Default: 64, Min: 1},
}

func supportedCapabilities(model string, lifecycle modelLifecycle, levels thinkingLevelSet) modelCapabilities {
	return modelCapabilities{
		ModelID:                model,
		LifecycleStage:         lifecycle,
		Methods:                methodGenerate | methodStream,
		Surfaces:               surfaceGenerateContent,
		InputTokenLimit:        geminiInputTokenLimit,
		OutputTokenLimit:       geminiOutputTokenLimit,
		StreamOutputTokenLimit: geminiOutputTokenLimit,
		ThinkingLevels:         levels,
		Temperature:            defaultSamplingCapabilities.temperature,
		TopP:                   defaultSamplingCapabilities.topP,
		TopK:                   defaultSamplingCapabilities.topK,
	}
}

func latestCapabilities(model string, lifecycle modelLifecycle, levels thinkingLevelSet) modelCapabilities {
	capabilities := supportedCapabilities(model, lifecycle, levels)
	capabilities.Temperature = floatCapability{}
	capabilities.TopP = floatCapability{}
	capabilities.TopK = intCapability{}
	capabilities.ForbidTemperature = true
	capabilities.ForbidTopP = true
	capabilities.ForbidTopK = true
	capabilities.ForbidCandidateCount = true
	capabilities.RejectPrefilledModelTurn = true
	return capabilities
}

func withCandidateCountForbidden(capabilities modelCapabilities) modelCapabilities {
	capabilities.ForbidCandidateCount = true
	return capabilities
}

// Sources frozen on 2026-11-22: model IDs and token limits come from the
// model guide/model pages, reasoning subsets from the GenerateContent thinking
// guide, and sampling/candidate/turn prohibitions from the latest-model guide.
// Keep the otherwise-unused URL constants above searchable so a refresh starts
// from the exact same-surface evidence rather than from a cross-surface page.
func gemini4Capabilities(model string, levels thinkingLevelSet, bufferedLimit int) modelCapabilities {
	capabilities := latestCapabilities(model, lifecycleStable, levels)
	capabilities.OutputTokenLimit = bufferedLimit
	return capabilities
}

var capabilitySnapshot = [...]modelCapabilities{
	supportedCapabilities("gemini-2.5-pro", lifecycleStable, 0),
	supportedCapabilities("gemini-2.5-flash", lifecycleStable, 0),
	supportedCapabilities("gemini-2.5-flash-lite", lifecycleStable, 0),
	withCandidateCountForbidden(supportedCapabilities("gemini-3.1-pro-preview", lifecyclePreview, thinkingLow|thinkingMedium|thinkingHigh)),
	withCandidateCountForbidden(supportedCapabilities("gemini-3.1-flash-lite", lifecycleStable, thinkingMinimal|thinkingLow|thinkingMedium|thinkingHigh)),
	withCandidateCountForbidden(supportedCapabilities("gemini-3-flash-preview", lifecyclePreview, thinkingMinimal|thinkingLow|thinkingMedium|thinkingHigh)),
	withCandidateCountForbidden(supportedCapabilities("gemini-3.5-flash", lifecycleStable, thinkingMinimal|thinkingLow|thinkingMedium|thinkingHigh)),
	latestCapabilities("gemini-3.5-flash-lite", lifecycleStable, thinkingMinimal|thinkingLow|thinkingMedium|thinkingHigh),
	latestCapabilities("gemini-3.6-flash", lifecycleStable, thinkingMinimal|thinkingLow|thinkingMedium|thinkingHigh),
	latestCapabilities("gemini-3.7-flash", lifecycleStable, thinkingLow|thinkingMedium|thinkingHigh),
	latestCapabilities("gemini-3.8-flash", lifecycleStable, thinkingLow|thinkingMedium|thinkingHigh),
	gemini4Capabilities("gemini-4-argon", thinkingLow|thinkingMedium|thinkingHigh, 32_768),
	gemini4Capabilities("gemini-4-carbon", thinkingLow|thinkingMedium|thinkingHigh, 32_768),
	gemini4Capabilities("gemini-4-hydrogen", thinkingLow|thinkingMedium|thinkingHigh|thinkingXHigh, geminiOutputTokenLimit),
	gemini4Capabilities("gemini-4-neon", thinkingLow|thinkingMedium|thinkingHigh|thinkingXHigh, geminiOutputTokenLimit),
}

func capabilitiesForModel(model string) (modelCapabilities, bool) {
	for _, capabilities := range capabilitySnapshot {
		if capabilities.ModelID == model {
			capabilities.SupportsProcessingTiers = supportsProcessingTiers(model)
			return capabilities, true
		}
	}
	return modelCapabilities{}, false
}

func conservativeUnknownCapabilities(model string) modelCapabilities {
	return modelCapabilities{
		ModelID:                  model,
		Methods:                  methodGenerate | methodStream,
		Surfaces:                 surfaceGenerateContent,
		ForbidTemperature:        true,
		ForbidTopP:               true,
		ForbidTopK:               true,
		ForbidCandidateCount:     true,
		RejectPrefilledModelTurn: true,
	}
}

func (capabilities modelCapabilities) forbidsSampling() bool {
	return capabilities.ForbidTemperature || capabilities.ForbidTopP || capabilities.ForbidTopK
}

func (levels thinkingLevelSet) supports(level string) bool {
	var required thinkingLevelSet
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "minimal":
		required = thinkingMinimal
	case "low":
		required = thinkingLow
	case "medium":
		required = thinkingMedium
	case "high":
		required = thinkingHigh
	case "xhigh":
		required = thinkingXHigh
	default:
		return false
	}
	return levels&required != 0
}

// Use the successor contract for confirmed native API reroutes. Custom
// endpoints keep the capability row for the model ID the application chose.
func nativeCapabilities(capabilities modelCapabilities) modelCapabilities {
	for _, decision := range modelCoverageSnapshot {
		if decision.ModelID == capabilities.ModelID && decision.Rerouted {
			successor, ok := capabilitiesForModel(decision.Replacement)
			if ok {
				successor.ModelID = capabilities.ModelID
				return successor
			}
			break
		}
	}
	return capabilities
}

func supportsProcessingTiers(model string) bool {
	switch model {
	case "gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.5-flash-lite",
		"gemini-3.1-flash-lite", "gemini-3.1-pro-preview", "gemini-3-flash-preview",
		"gemini-3.5-flash-lite", "gemini-3.6-flash", "gemini-3.8-flash",
		"gemini-4-argon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-4-neon":
		return true
	default:
		return false
	}
}
