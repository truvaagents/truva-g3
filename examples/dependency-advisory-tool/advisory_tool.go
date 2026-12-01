package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/mod/module"
)

const (
	sourceName = "osv.dev"

	// Response-shape bounds for get_advisory. Some records list thousands of
	// affected ranges; these keep one advisory inside a planner-sized result.
	maxAffectedRows   = 200
	maxReferenceRows  = 50
	maxManifestPath   = 512
	maxAdvisoryIDSize = 64

	limitationReachability = "Module-level match only; this does not show whether the affected code is reachable from the application."
	limitationPackageLevel = "Package-level match only; this does not show whether the affected code is reachable from the application."
	limitationNoMatch      = "No match means no advisory was found for that version, not that a component is verified safe; a package unknown to the source looks the same."
	limitationGoDirective  = "Go release taken from the go directive, the module's declared minimum; the toolchain that builds the binary may be newer."
	limitationToolchain    = "Go release taken from the toolchain directive; a newer local toolchain may build the binary."
)

// advisoryIDPattern accepts OSV identifier syntax (GO-2026-6860,
// GHSA-4v7x-pqxf-cx7m). CVE identifiers are refused separately because the
// source does not resolve them.
var advisoryIDPattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*(-[A-Za-z0-9]+)+$`)

// advisoryTool is a passive tool that matches dependency versions against the
// OSV vulnerability database. It registers capabilities and discovers nothing.
type advisoryTool struct {
	*core.BaseTool
	config toolConfig
	source advisorySource
	maven  mavenLoader
	now    func() time.Time
}

type manifestRequest struct {
	ManifestText    string `json:"manifest_text"`
	ManifestType    string `json:"manifest_type,omitempty"`
	ManifestPath    string `json:"manifest_path,omitempty"`
	IncludeIndirect *bool  `json:"include_indirect,omitempty"`
	ResolveMaven    bool   `json:"resolve_maven,omitempty"`
}

type packageRef struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type packagesRequest struct {
	Ecosystem string       `json:"ecosystem"`
	Packages  []packageRef `json:"packages"`
}

type advisoryRequest struct {
	AdvisoryID string `json:"advisory_id"`
}

// checkResult is the part of a check response shared by both check capabilities.
type checkResult struct {
	ComponentsChecked          int                `json:"components_checked"`
	ComponentsSkipped          []skippedComponent `json:"components_skipped"`
	CheckedComponents          []componentCheck   `json:"checked_components"`
	CheckedComponentsTruncated bool               `json:"checked_components_truncated"`
	// FindingCount and SeverityCounts cover every finding; Findings lists the
	// most severe first and stops at the configured limit.
	FindingCount           int            `json:"finding_count"`
	SeverityCounts         map[string]int `json:"severity_counts"`
	Findings               []finding      `json:"findings"`
	FindingsTruncated      bool           `json:"findings_truncated"`
	Complete               bool           `json:"complete"`
	AdvisoryChecksComplete bool           `json:"advisory_checks_complete"`
	Limitations            []string       `json:"limitations"`
	Source                 string         `json:"source"`
	CheckedAt              string         `json:"checked_at"`
}

type componentCheck struct {
	Ecosystem         string   `json:"ecosystem"`
	Component         string   `json:"component"`
	Version           string   `json:"version"`
	AdvisoryIDs       []string `json:"advisory_ids"`
	DetailsIncomplete bool     `json:"details_incomplete,omitempty"`
}

type manifestResult struct {
	Graph                      graphEvidence `json:"dependency_graph"`
	ManifestType               string        `json:"manifest_type"`
	ManifestPath               string        `json:"manifest_path,omitempty"`
	Ecosystem                  string        `json:"ecosystem"`
	ComponentInventoryComplete bool          `json:"component_inventory_complete"`
	// TransitiveIncluded is true when the file carries the full resolved
	// dependency set, and false when it lists only what the project declares.
	TransitiveIncluded bool `json:"transitive_included"`
	// The next three fields describe a go.mod and are empty for other files.
	ModulePath     string            `json:"module_path"`
	GoVersion      string            `json:"go_version"`
	GoVersionBasis string            `json:"go_version_basis"`
	VersionSources map[string]string `json:"version_sources,omitempty"`
	checkResult
}

type packagesResult struct {
	Ecosystem string `json:"ecosystem"`
	checkResult
}

// affectedRow is one affected interval of one package. An interval starts at
// introduced and ends at fixed (first unaffected version) or last_affected
// (last affected version); limit is an upper bound that is not a fix. An
// interval with none of the three is open-ended as far as the record says.
type affectedRow struct {
	Ecosystem    string   `json:"ecosystem"`
	Name         string   `json:"name"`
	RangeType    string   `json:"range_type"`
	Introduced   string   `json:"introduced"`
	Fixed        string   `json:"fixed"`
	LastAffected string   `json:"last_affected"`
	Limit        string   `json:"limit"`
	ImportPaths  []string `json:"import_paths"`
}

type advisoryResult struct {
	AdvisoryID        string         `json:"advisory_id"`
	Aliases           []string       `json:"aliases"`
	CVEIDs            []string       `json:"cve_ids"`
	Summary           string         `json:"summary"`
	Details           string         `json:"details"`
	DetailsTruncated  bool           `json:"details_truncated"`
	Severity          string         `json:"severity"`
	CVSSVector        string         `json:"cvss_vector"`
	Published         string         `json:"published"`
	Modified          string         `json:"modified"`
	Withdrawn         string         `json:"withdrawn"`
	Affected          []affectedRow  `json:"affected"`
	AffectedTruncated bool           `json:"affected_truncated"`
	References        []osvReference `json:"references"`
	URL               string         `json:"url"`
	Source            string         `json:"source"`
}

// newAdvisoryTool creates the tool and registers its capabilities. source may
// be nil until the upstream client is constructed in main.
func newAdvisoryTool(config toolConfig, source advisorySource) *advisoryTool {
	tool := &advisoryTool{BaseTool: core.NewTool(serviceName), config: config, source: source, now: time.Now}
	tool.registerCapabilities()
	return tool
}

func (t *advisoryTool) registerCapabilities() {
	findingsHint := core.FieldHint{Name: "findings", Type: "array", Description: "One entry per vulnerability per component: ecosystem, component, version, kind, direct (omitted when the input does not say), advisory_ids, cve_ids, summary, severity, cvss_vector, fixed_version, affected_packages, url, published, modified"}
	checkOutputs := []core.FieldHint{
		{Name: "components_checked", Type: "number", Example: "30", Description: "Number of component versions sent to the advisory source"},
		{Name: "components_skipped", Type: "array", Description: "Components not checked, each with name, version and reason"},
		{Name: "finding_count", Type: "number", Example: "3", Description: "Number of findings matched; larger than the findings list when findings_truncated is true"},
		{Name: "severity_counts", Type: "object", Example: `{"critical":0,"high":1,"moderate":2,"low":0,"unknown":0}`, Description: "Count of all matched findings by severity label: critical, high, moderate, low, unknown"},
		findingsHint,
		{Name: "findings_truncated", Type: "boolean", Description: "True when more findings matched than are listed; the list holds the most severe"},
		{Name: "complete", Type: "boolean", Description: "True only when the input gives the full resolved dependency set, every component was checked and every matched advisory was fetched"},
		{Name: "advisory_checks_complete", Type: "boolean", Description: "True when the supplied components and matched advisory details were checked without skips. The finding list and component ledger have separate truncation flags."},
		{Name: "checked_components", Type: "array", Description: "Successful exact-version queries by ecosystem and component. An empty advisory_ids array means the query found no active matches."},
		{Name: "checked_components_truncated", Type: "boolean", Description: "True when successful checks were omitted from the component ledger."},
		{Name: "limitations", Type: "array", Description: "Plain-language limits of this result that a report must carry"},
		{Name: "source", Type: "string", Description: "Advisory source identifier (osv.dev)"},
		{Name: "checked_at", Type: "string", Description: "UTC time of the check, RFC 3339"},
	}

	t.RegisterCapability(core.Capability{
		Name: "check_manifest_advisories",
		Description: "Checks every dependency in a lockfile, CycloneDX JSON SBOM or manifest (Go, JavaScript, Python, Java, C#, Rust, PHP or Ruby) against the OSV vulnerability database and returns known advisories with CVE IDs and fixed versions. " +
			"Use for a dependency vulnerability or CVE report on a repository; results are package-level matches, not proof the affected code is reachable.",
		InputTypes:  []string{"json"},
		OutputTypes: []string{"json"},
		Handler:     serveCapability(t, "check_manifest_advisories", t.checkManifest),
		InputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "manifest_text", Type: "string", Example: "module example.com/app\n\ngo 1.27.2\n\nrequire golang.org/x/net v0.60.0\n", Description: "Complete, unmodified text of one lockfile or manifest. Bind it from a file-read result instead of retyping it."},
			},
			OptionalFields: []core.FieldHint{
				{Name: "manifest_type", Type: "string", Example: "package-lock.json", Description: "File format, one of: " + supportedManifestTypes() + ". Optional when manifest_path ends in one of these file names; go.mod when neither is given."},
				{Name: "manifest_path", Type: "string", Example: "services/web/package-lock.json", Description: "Repository path the file came from; echoed, and used to pick the format when manifest_type is omitted."},
				{Name: "include_indirect", Type: "boolean", Example: "true", Description: "Check transitive dependencies too; default true. Takes effect only where the file marks which dependencies are direct."},
				{Name: "resolve_maven", Type: "boolean", Description: "For pom.xml only, resolve exact public parent and BOM models from Maven Central."},
			},
		},
		OutputSummary: &core.SchemaSummary{
			RequiredFields: append([]core.FieldHint{
				{Name: "manifest_type", Type: "string", Description: "File format that was parsed"},
				{Name: "ecosystem", Type: "string", Example: "npm", Description: "Package ecosystem of the file"},
				{Name: "dependency_graph", Type: "object", Description: "Artifact basis, content SHA-256, resolved graph coverage, checked/unresolved component counts and any required resolution artifact"},
				{Name: "component_inventory_complete", Type: "boolean", Description: "True when the supplied artifact establishes an exhaustive inventory of components in its graph."},
				{Name: "transitive_included", Type: "boolean", Description: "True when the file carries the full resolved dependency set; false when it lists only what the project declares, in which case complete is false"},
				{Name: "module_path", Type: "string", Description: "go.mod only: module path declared by the manifest; empty otherwise"},
				{Name: "go_version", Type: "string", Example: "1.27.2", Description: "go.mod only: Go release checked for standard-library advisories; empty when none could be determined"},
				{Name: "go_version_basis", Type: "string", Description: "go.mod only: where go_version came from, go_directive or toolchain_directive"},
			}, checkOutputs...),
			OptionalFields: []core.FieldHint{
				{Name: "version_sources", Type: "object", Description: "When Maven resolution is enabled, the version source for each checked package coordinate."},
				{Name: "manifest_path", Type: "string", Description: "Echo of the supplied manifest_path"},
			},
		},
	})

	t.RegisterCapability(core.Capability{
		Name: "check_package_advisories",
		Description: "Checks specific package versions (Go, npm, PyPI, Maven, NuGet, Rust crates, Packagist or RubyGems) against the OSV vulnerability database and returns known advisories with CVE IDs and fixed versions. " +
			"Use to check individual dependencies or confirm that an upgrade target is clean when no manifest is at hand.",
		InputTypes:  []string{"json"},
		OutputTypes: []string{"json"},
		Handler:     serveCapability(t, "check_package_advisories", t.checkPackages),
		InputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "ecosystem", Type: "string", Example: "npm", Description: "Package ecosystem, one of: " + strings.Join(supportedEcosystems, ", ") + "."},
				{Name: "packages", Type: "array", Example: `[{"name":"lodash","version":"4.17.20"},{"name":"@babel/traverse","version":"7.23.0"}]`, Description: "Objects with name and one exact version; ranges are not accepted. Go: a module path with a version such as v1.2.3, or stdlib / toolchain with a Go release such as 1.27.2. Maven: groupId:artifactId. Others: the package name as the registry spells it."},
			},
		},
		OutputSummary: &core.SchemaSummary{
			RequiredFields: append([]core.FieldHint{
				{Name: "ecosystem", Type: "string", Description: "Ecosystem that was checked, in the advisory source's spelling"},
			}, checkOutputs...),
		},
	})

	t.RegisterCapability(core.Capability{
		Name: "get_advisory",
		Description: "Returns the full record for one vulnerability advisory ID from the OSV database: description, affected version ranges and packages, and references. " +
			"Use after an advisory check when a finding needs more detail.",
		InputTypes:  []string{"json"},
		OutputTypes: []string{"json"},
		Handler:     serveCapability(t, "get_advisory", t.getAdvisory),
		InputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "advisory_id", Type: "string", Example: "GO-2026-6860", Description: "An ID from a finding's advisory_ids, such as GO-2026-6860 or GHSA-4v7x-pqxf-cx7m. CVE IDs are not accepted."},
			},
		},
		OutputSummary: &core.SchemaSummary{
			RequiredFields: []core.FieldHint{
				{Name: "advisory_id", Type: "string", Description: "Advisory ID that was fetched"},
				{Name: "aliases", Type: "array", Description: "Other identifiers for the same vulnerability"},
				{Name: "cve_ids", Type: "array", Description: "CVE identifiers among the aliases"},
				{Name: "summary", Type: "string", Description: "One-line description"},
				{Name: "details", Type: "string", Description: "Longer description, bounded in length"},
				{Name: "details_truncated", Type: "boolean", Description: "True when details was shortened to the configured limit"},
				{Name: "severity", Type: "string", Description: "Severity label when the source provides one, otherwise empty"},
				{Name: "cvss_vector", Type: "string", Description: "CVSS vector when the source provides one, otherwise empty"},
				{Name: "published", Type: "string", Description: "Publication time, RFC 3339"},
				{Name: "modified", Type: "string", Description: "Last modification time, RFC 3339"},
				{Name: "withdrawn", Type: "string", Description: "Withdrawal time when the advisory was withdrawn, otherwise empty"},
				{Name: "affected", Type: "array", Description: "Affected intervals: ecosystem, name, range_type, introduced, then how the interval ends: fixed (first unaffected version), last_affected (last affected version) or limit (upper bound, not a fix); all three empty means open-ended. Plus import_paths"},
				{Name: "affected_truncated", Type: "boolean", Description: "True when affected was shortened to the response bound"},
				{Name: "references", Type: "array", Description: "Reference links, each with type and url"},
				{Name: "url", Type: "string", Description: "Canonical page for this advisory"},
				{Name: "source", Type: "string", Description: "Advisory source identifier (osv.dev)"},
			},
		},
	})
}

// rangeManifests are files that hold version ranges or build logic instead of
// resolved versions, mapped to what should be supplied in their place.
var rangeManifests = map[string]string{
	"package.json":     "package-lock.json, yarn.lock or pnpm-lock.yaml",
	"pyproject.toml":   "poetry.lock, uv.lock or a pinned requirements.txt",
	"pipfile":          "Pipfile.lock",
	"setup.py":         "a pinned requirements.txt, poetry.lock or uv.lock",
	"setup.cfg":        "a pinned requirements.txt, poetry.lock or uv.lock",
	"cargo.toml":       "Cargo.lock",
	"composer.json":    "composer.lock",
	"gemfile":          "Gemfile.lock",
	"build.gradle":     "gradle.lockfile or libs.versions.toml",
	"build.gradle.kts": "gradle.lockfile or libs.versions.toml",
	"go.sum":           "go.mod",
}

// resolveManifestKind picks the parser: the stated type, else the type the
// file name implies, else go.mod when the request names neither.
func resolveManifestKind(manifestType, manifestPath string) (manifestKind, *operationError) {
	unsupported := func(field, received, message string) *operationError {
		details := map[string]string{"field": field, "received": bounded(received), "supported": supportedManifestTypes()}
		lowered := strings.ToLower(strings.ReplaceAll(received, "\\", "/"))
		if instead, ok := rangeManifests[lowered[strings.LastIndexByte(lowered, '/')+1:]]; ok {
			message = "This file does not hold resolved dependency versions; supply " + instead + " instead"
			details["supply_instead"] = instead
		}
		return localError(http.StatusUnprocessableEntity, "UNSUPPORTED_MANIFEST_TYPE", message).withDetails(details)
	}
	if manifestType != "" {
		if kind, ok := manifestKindFor(manifestType); ok {
			return kind, nil
		}
		return manifestKind{}, unsupported("manifest_type", manifestType, "manifest_type is not a file format this tool reads")
	}
	if manifestPath == "" {
		manifestType = manifestTypeGoMod
	} else if manifestType = manifestTypeForPath(manifestPath); manifestType == "" {
		return manifestKind{}, unsupported("manifest_path", manifestPath, "The file name in manifest_path is not one this tool recognizes; set manifest_type")
	}
	kind, _ := manifestKindFor(manifestType)
	return kind, nil
}

func (t *advisoryTool) checkManifest(ctx context.Context, request manifestRequest) (any, error) {
	if err := validateLabel(request.ManifestPath, maxManifestPath); err != nil {
		return nil, localError(http.StatusBadRequest, "INVALID_REQUEST", "manifest_path "+err.Error()).
			withDetails(map[string]string{"field": "manifest_path"})
	}
	kind, problem := resolveManifestKind(request.ManifestType, request.ManifestPath)
	if problem != nil {
		return nil, problem
	}
	if strings.TrimSpace(request.ManifestText) == "" {
		return nil, localError(http.StatusBadRequest, "INVALID_REQUEST", "manifest_text is required and must contain the complete text of the "+kind.Type+" file").
			withDetails(map[string]string{"field": "manifest_text"})
	}
	if len(request.ManifestText) > t.config.Limits.ManifestBytes {
		return nil, localError(http.StatusUnprocessableEntity, "LIMIT_EXCEEDED", fmt.Sprintf("manifest_text received %d bytes; allowed %d", len(request.ManifestText), t.config.Limits.ManifestBytes)).
			withDetails(map[string]string{"field": "manifest_text", "limit": "ADVISORY_TOOL_MAX_MANIFEST_BYTES"})
	}
	includeIndirect := request.IncludeIndirect == nil || *request.IncludeIndirect
	t.received(ctx, map[string]any{
		"manifest_type": kind.Type, "ecosystem": kind.Ecosystem,
		"manifest_bytes": len(request.ManifestText), "include_indirect": includeIndirect,
	}, attribute.String("advisory.manifest_type", kind.Type), attribute.String("advisory.ecosystem", kind.Ecosystem))
	options := parseOptions{IncludeIndirect: includeIndirect, PrivateModules: t.config.PrivatePrefixes, PrivatePackages: t.config.PrivatePackages}
	var parsed manifestParse
	var err error
	switch {
	case request.ResolveMaven && kind.Type != manifestTypePOM:
		return nil, localError(http.StatusBadRequest, "INVALID_REQUEST", "resolve_maven is available only for pom.xml")
	case request.ResolveMaven:
		parsed, err = resolveMaven(ctx, request.ManifestText, options, t.maven)
	case kind.Type == manifestTypeCycloneDX:
		parsed, err = t.parseCycloneDX(request.ManifestText)
		if !includeIndirect {
			parsed.Limitations = append(parsed.Limitations, limitationNoDirectFlag)
		}
	default:
		parsed, err = kind.parse(request.ManifestText, options)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var throttle *mavenThrottle
		if errors.As(err, &throttle) {
			return nil, err
		}
		var versionErr *componentVersionError
		if errors.As(err, &versionErr) {
			return nil, invalidVersion(versionErr.Name, versionErr.Version, versionErr.cause, goVersionForm)
		}
		return nil, localError(http.StatusUnprocessableEntity, "INVALID_MANIFEST", err.Error()).
			withDetails(map[string]string{"field": "manifest_text", "manifest_type": kind.Type})
	}
	result, err := t.check(ctx, kind.Ecosystem, parsed.Components, parsed.Skipped, parsed.Limitations, parsed.Resolved)
	if err != nil {
		return nil, err
	}
	return manifestResult{
		Graph:        describeGraph(kind.Type, request.ManifestText, parsed),
		ManifestType: kind.Type, ManifestPath: request.ManifestPath, Ecosystem: kind.Ecosystem,
		ComponentInventoryComplete: parsed.Resolved && len(parsed.Skipped) == 0,
		TransitiveIncluded:         parsed.Resolved, ModulePath: parsed.Info.ModulePath,
		GoVersion: parsed.Info.GoVersion, GoVersionBasis: parsed.Info.GoVersionBasis, VersionSources: parsed.VersionSources, checkResult: result,
	}, nil
}

func (t *advisoryTool) checkPackages(ctx context.Context, request packagesRequest) (any, error) {
	// The name is accepted in any letter case and sent in the source's spelling.
	ecosystem, known := canonicalEcosystem(request.Ecosystem)
	if !known {
		return nil, localError(http.StatusUnprocessableEntity, "UNSUPPORTED_ECOSYSTEM", "ecosystem is not one this tool checks").
			withDetails(map[string]string{"field": "ecosystem", "received": bounded(request.Ecosystem), "supported": strings.Join(supportedEcosystems, ", ")})
	}
	rules, _ := rulesFor(ecosystem) // nil for Go, which has its own rules
	if len(request.Packages) == 0 {
		return nil, localError(http.StatusBadRequest, "INVALID_REQUEST", "packages must contain at least one object with name and version").
			withDetails(map[string]string{"field": "packages"})
	}
	if len(request.Packages) > t.config.Limits.Components {
		return nil, tooManyComponents(len(request.Packages), t.config.Limits.Components)
	}
	var components []component
	var skipped []skippedComponent
	seen := map[string]bool{}
	for i, ref := range request.Packages {
		field := fmt.Sprintf("packages[%d]", i)
		var c component
		var private bool
		var problem *operationError
		if rules == nil {
			c, private, problem = t.goPackage(ref, field)
		} else {
			c, private, problem = t.registryPackage(rules, ref, field)
		}
		if problem != nil {
			return nil, problem
		}
		key := c.Kind + "\x00" + foldPrivateName(c.Ecosystem, c.Name) + "\x00" + c.upstream()
		if seen[key] {
			return nil, localError(http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf("%s repeats an earlier name and version", field)).
				withDetails(map[string]string{"field": field})
		}
		seen[key] = true
		if private {
			reason := reasonPrivatePackage
			if rules == nil {
				reason = reasonPrivateModule
			}
			skipped = append(skipped, skippedComponent{Name: c.Name, Version: c.Version, Reason: reason})
			continue
		}
		components = append(components, c)
	}
	t.received(ctx, map[string]any{"ecosystem": ecosystem, "packages": len(request.Packages)},
		attribute.String("advisory.ecosystem", ecosystem))
	// A list of named packages is what it is: there is no wider set to miss.
	result, err := t.check(ctx, ecosystem, components, skipped, nil, true)
	if err != nil {
		return nil, err
	}
	return packagesResult{Ecosystem: ecosystem, checkResult: result}, nil
}

// goPackage validates one Go entry: a module, or the release behind the
// standard library or the toolchain.
func (t *advisoryTool) goPackage(ref packageRef, field string) (component, bool, *operationError) {
	c := component{Ecosystem: ecosystemGo, Name: ref.Name, Kind: kindModule}
	var err error
	switch ref.Name {
	case kindStdlib, kindToolchain:
		c.Kind = ref.Name
		c.Version, err = normalizeGoRelease(ref.Version)
	default:
		if pathErr := module.CheckPath(ref.Name); pathErr != nil {
			return c, false, localError(http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf("%s.name must be a Go module path, stdlib or toolchain", field)).
				withDetails(map[string]string{"field": field + ".name", "received": bounded(ref.Name)})
		}
		c.Version, err = normalizeModuleVersion(ref.Version)
	}
	if err != nil {
		return c, false, invalidVersion(ref.Name, ref.Version, err, goVersionForm)
	}
	return c, c.Kind == kindModule && isPrivateModule(c.Name, t.config.PrivatePrefixes), nil
}

// registryPackage validates one entry of any other ecosystem.
func (t *advisoryTool) registryPackage(rules *ecosystemRules, ref packageRef, field string) (component, bool, *operationError) {
	name, report, query, err := rules.check(ref.Name, ref.Version)
	switch {
	case err == errNameForm:
		return component{}, false, localError(http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf("%s.name must be %s", field, rules.nameForm)).
			withDetails(map[string]string{"field": field + ".name", "received": bounded(ref.Name)})
	case err != nil:
		return component{}, false, invalidVersion(name, ref.Version, err, rules.versionForm)
	}
	c := component{Ecosystem: rules.name, Name: name, Version: report, Kind: kindPackage, query: query}
	return c, isPrivatePackage(rules.name, name, t.config.PrivatePackages), nil
}

// check queries the source for every component, fetches each distinct matched
// advisory once and renders grouped findings. Limits that stop detail fetching
// produce a successful result marked incomplete; upstream failures fail the
// whole call so a retry returns the full answer. resolved is false when the
// input lists only declared dependencies, which also makes a result incomplete.
func (t *advisoryTool) check(ctx context.Context, ecosystem string, components []component, skipped []skippedComponent, extraLimitations []string, resolved bool) (checkResult, error) {
	result := checkResult{
		ComponentsChecked: len(components), ComponentsSkipped: skipped, Findings: []finding{},
		CheckedComponents: []componentCheck{}, Source: sourceName, CheckedAt: t.now().UTC().Format(time.RFC3339),
	}
	if result.ComponentsSkipped == nil {
		result.ComponentsSkipped = []skippedComponent{}
	}
	if len(components) > t.config.Limits.Components {
		return result, tooManyComponents(len(components), t.config.Limits.Components)
	}
	if len(skipped) > t.config.Limits.Components {
		return result, tooManyComponents(len(skipped), t.config.Limits.Components)
	}
	queries := make([]osvQuery, len(components))
	for i, c := range components {
		queries[i] = osvQuery{Package: osvPackage{Name: c.Name, Ecosystem: c.Ecosystem}, Version: c.upstream()}
	}
	stopClock := upstreamClock(ctx)
	matches, err := t.source.QueryBatch(ctx, queries)
	stopClock()
	if err != nil {
		return result, err
	}

	idsByComponent := make([][]string, len(components))
	var distinct []string
	known := map[string]bool{}
	for i := range components {
		for _, ref := range matches[i].Vulns {
			if ref.ID == "" {
				continue
			}
			idsByComponent[i] = append(idsByComponent[i], ref.ID)
			if !known[ref.ID] {
				known[ref.ID] = true
				distinct = append(distinct, ref.ID)
			}
		}
	}

	stopClock = upstreamClock(ctx)
	records, unfetched, err := t.fetchAdvisories(ctx, distinct)
	stopClock()
	if err != nil {
		return result, err
	}

	// Bound the additional receipt data independently of the human-facing list.
	const ledgerBytes = 256 << 10
	remaining := ledgerBytes - 2 // JSON array brackets
	withdrawn := 0
	for i, c := range components {
		found, dropped := buildFindings(c, idsByComponent[i], records)
		result.Findings = append(result.Findings, found...)
		withdrawn += dropped
		if result.CheckedComponentsTruncated {
			continue
		}
		check := describeComponentCheck(c, found, idsByComponent[i], records)
		encoded, err := json.Marshal(check)
		if err != nil || len(encoded)+1 > remaining {
			result.CheckedComponentsTruncated = true
			continue
		}
		result.CheckedComponents = append(result.CheckedComponents, check)
		remaining -= len(encoded) + 1
	}
	result.FindingCount = len(result.Findings)
	result.SeverityCounts = map[string]int{"critical": 0, "high": 0, "moderate": 0, "low": 0, "unknown": 0}
	for _, found := range result.Findings {
		result.SeverityCounts[severityNames[severityRank(found.Severity)]]++
	}
	// Most severe first; a stable sort keeps component order within a severity.
	sort.SliceStable(result.Findings, func(i, j int) bool {
		return severityRank(result.Findings[i].Severity) < severityRank(result.Findings[j].Severity)
	})
	if len(result.Findings) > t.config.Limits.Findings {
		result.Findings = result.Findings[:t.config.Limits.Findings]
		result.FindingsTruncated = true
	}
	result.AdvisoryChecksComplete = len(skipped) == 0 && unfetched == 0
	result.Complete = resolved && len(skipped) == 0 && unfetched == 0

	matchLevel := limitationPackageLevel
	if ecosystem == ecosystemGo {
		matchLevel = limitationReachability
	}
	result.Limitations = append([]string{matchLevel, limitationNoMatch}, extraLimitations...)
	if len(skipped) > 0 {
		result.Limitations = append(result.Limitations, fmt.Sprintf("%d component(s) were not checked; see components_skipped for each reason.", len(skipped)))
	}
	if unfetched > 0 {
		result.Limitations = append(result.Limitations, fmt.Sprintf("%d matched advisory record(s) could not be fetched within this invocation's limits; their findings carry advisory IDs only.", unfetched))
	}
	if withdrawn > 0 {
		result.Limitations = append(result.Limitations, fmt.Sprintf("%d withdrawn advisory match(es) were left out.", withdrawn))
	}
	if result.FindingsTruncated {
		result.Limitations = append(result.Limitations, fmt.Sprintf("%d findings matched; the %d most severe are listed and severity_counts covers all of them. Check specific packages to see the rest.", result.FindingCount, len(result.Findings)))
	}

	// The outcome goes on the span, into the completion log and into metrics.
	// Labels are the ecosystem and a boolean: bounded sets, never package names.
	telemetry.SetSpanAttributes(ctx,
		attribute.Int("advisory.components_checked", result.ComponentsChecked),
		attribute.Int("advisory.components_skipped", len(skipped)),
		attribute.Int("advisory.finding_count", result.FindingCount),
		attribute.Bool("advisory.complete", result.Complete),
	)
	budgetFrom(ctx).note(map[string]any{
		"ecosystem": ecosystem, "components_checked": result.ComponentsChecked, "components_skipped": len(skipped),
		"finding_count": result.FindingCount, "complete": result.Complete,
	})
	// Explicit labels keep caller-supplied baggage out of metric series.
	telemetry.Counter("advisory.checks.total", "ecosystem", ecosystem, "complete", strconv.FormatBool(result.Complete))
	telemetry.Histogram("advisory.check.components", float64(result.ComponentsChecked), "ecosystem", ecosystem)
	telemetry.Histogram("advisory.check.findings", float64(result.FindingCount), "ecosystem", ecosystem)
	// Every finding, not only the listed ones, counted by severity.
	for _, severity := range severityNames {
		if count := result.SeverityCounts[severity]; count > 0 {
			telemetry.Emit("advisory.findings.total", float64(count), "ecosystem", ecosystem, "severity", severity)
		}
	}
	// Why components went unchecked, as short fixed codes.
	skippedByReason := map[string]int{}
	for _, entry := range skipped {
		skippedByReason[skipReasonCode(entry.Reason)]++
	}
	for _, reason := range sortedKeys(boolSet(skippedByReason)) {
		telemetry.Emit("advisory.skipped_components.total", float64(skippedByReason[reason]), "ecosystem", ecosystem, "reason", reason)
	}
	return result, nil
}

func describeComponentCheck(c component, findings []finding, matched []string, records map[string]*osvRecord) componentCheck {
	ids := map[string]bool{}
	incomplete := false
	for _, group := range findings {
		for _, id := range group.AdvisoryIDs {
			ids[id] = true
			if record := records[id]; record != nil {
				for _, alias := range record.Aliases {
					if alias != "" {
						ids[alias] = true
					}
				}
			}
		}
	}
	for _, id := range matched {
		incomplete = incomplete || records[id] == nil
	}
	keys := sortedKeys(ids)
	if keys == nil {
		keys = []string{}
	}
	return componentCheck{Ecosystem: c.Ecosystem, Component: c.Name, Version: c.Version, AdvisoryIDs: keys, DetailsIncomplete: incomplete}
}

// skipReasonCodes maps each skip reason to a short code for metric labels.
var skipReasonCodes = map[string]string{
	reasonLocalReplace:            "local_replace",
	reasonPrivateModule:           "private",
	reasonPrivatePackage:          "private",
	reasonNoGoDirective:           "no_go_directive",
	reasonUnsupportedGo:           "unsupported_go_release",
	reasonExcludedByInput:         "excluded_by_request",
	reasonNotRegistry:             "not_registry",
	reasonOtherRegistry:           "other_registry",
	reasonUncheckableVersion:      "uncheckable_version",
	reasonInvalidName:             "invalid_name",
	reasonNotPinned:               "not_pinned",
	reasonNoVersion:               "no_version",
	reasonManagedElsewhere:        "managed_elsewhere",
	reasonMavenMetadataIncomplete: "maven_metadata_incomplete",
	reasonUndefinedProperty:       "undefined_property",
	reasonIncludedFile:            "included_file",
	reasonDevelopmentBranch:       "development_branch",
	reasonTooDeep:                 "too_deep",
}

func skipReasonCode(reason string) string {
	if code, ok := skipReasonCodes[reason]; ok {
		return code
	}
	return "other"
}

func boolSet(counts map[string]int) map[string]bool {
	set := make(map[string]bool, len(counts))
	for key := range counts {
		set[key] = true
	}
	return set
}

// severityNames are the keys of severity_counts, most severe first.
var severityNames = []string{"critical", "high", "moderate", "low", "unknown"}

// severityRank orders the severity labels advisory databases use. A finding
// whose records carry no label ranks last; it is not assumed to be minor.
func severityRank(label string) int {
	switch strings.ToUpper(label) {
	case "CRITICAL":
		return 0
	case "HIGH":
		return 1
	case "MODERATE", "MEDIUM":
		return 2
	case "LOW":
		return 3
	}
	return 4
}

// fetchAdvisories fetches the records for ids, several at a time. The number
// fetched is settled before any call is made, from the detail limit and from
// what is left of the invocation's upstream allowance, so the same request
// always fetches the same leading IDs. It returns the records by ID and the
// count of IDs left without one.
func (t *advisoryTool) fetchAdvisories(ctx context.Context, ids []string) (map[string]*osvRecord, int, error) {
	allowed := min(len(ids), t.config.Limits.AdvisoryDetails)
	if budget := budgetFrom(ctx); budget != nil {
		remaining := int64(t.config.Limits.UpstreamRequests) - budget.calls.Load()
		allowed = int(max(0, min(int64(allowed), remaining)))
	}
	unfetched := len(ids) - allowed
	fetched := make([]*osvRecord, allowed)
	failures := make([]error, allowed)

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Several at a time: a large lockfile can match hundreds of advisories,
	// which fetched one by one would not fit an invocation deadline.
	slots := make(chan struct{}, max(1, t.config.Limits.DetailConcurrency))
	var group sync.WaitGroup
	for i := 0; i < allowed; i++ {
		group.Add(1)
		slots <- struct{}{}
		go func(i int) {
			defer group.Done()
			defer func() { <-slots }()
			record, err := t.source.Advisory(fetchCtx, ids[i])
			if err != nil {
				failures[i] = err
				if !partialFetchFailure(err) {
					cancel() // the whole call will fail; stop the remaining fetches
				}
				return
			}
			fetched[i] = record
		}(i)
	}
	group.Wait()

	records := make(map[string]*osvRecord, allowed)
	var fatal error
	for i, err := range failures {
		switch {
		case err == nil:
			records[ids[i]] = fetched[i]
		case partialFetchFailure(err):
			unfetched++
		case fatal == nil || (errors.Is(fatal, context.Canceled) && !errors.Is(err, context.Canceled)):
			// Prefer the failure that caused the cancellation over its echoes.
			fatal = err
		}
	}
	if fatal != nil {
		return nil, 0, fatal
	}
	return records, unfetched, nil
}

// partialFetchFailure reports a failure that leaves one finding without
// details instead of failing the call: the upstream allowance running out, or
// a record that matched a moment ago and is no longer served.
func partialFetchFailure(err error) bool {
	if errors.Is(err, errUpstreamBudget) {
		return true
	}
	var upstream *upstreamError
	return errors.As(err, &upstream) && upstream.Status == http.StatusNotFound
}

func (t *advisoryTool) getAdvisory(ctx context.Context, request advisoryRequest) (any, error) {
	id := request.AdvisoryID
	switch {
	case strings.HasPrefix(strings.ToUpper(id), "CVE-"):
		return nil, localError(http.StatusBadRequest, "INVALID_ADVISORY_ID", "CVE identifiers cannot be looked up directly; use an ID from a finding's advisory_ids").
			withDetails(map[string]string{"field": "advisory_id", "received": bounded(id)})
	case len(id) > maxAdvisoryIDSize || !advisoryIDPattern.MatchString(id):
		return nil, localError(http.StatusBadRequest, "INVALID_ADVISORY_ID", "advisory_id must be an advisory identifier such as GO-2026-6860 or GHSA-4v7x-pqxf-cx7m").
			withDetails(map[string]string{"field": "advisory_id", "received": bounded(id)})
	}
	t.received(ctx, map[string]any{"advisory_id": id}, attribute.String("advisory.id", id))
	stopClock := upstreamClock(ctx)
	record, err := t.source.Advisory(ctx, id)
	stopClock()
	if err != nil {
		var upstream *upstreamError
		if errors.As(err, &upstream) && upstream.Status == http.StatusNotFound {
			return nil, localError(http.StatusNotFound, "ADVISORY_NOT_FOUND", "The advisory source has no record with this ID").
				withDetails(map[string]string{"field": "advisory_id", "received": id})
		}
		return nil, err
	}
	result := advisoryResult{
		AdvisoryID: record.ID, Aliases: nonNil(record.Aliases), CVEIDs: []string{}, Summary: record.Summary,
		Severity: record.databaseString("severity"), CVSSVector: cvssVector(record.Severity),
		Published: record.Published, Modified: record.Modified, Withdrawn: record.Withdrawn,
		Affected: []affectedRow{}, References: []osvReference{}, URL: recordURL(record), Source: sourceName,
	}
	for _, alias := range record.Aliases {
		if strings.HasPrefix(alias, "CVE-") {
			result.CVEIDs = append(result.CVEIDs, alias)
		}
	}
	result.Details, result.DetailsTruncated = truncateText(record.Details, t.config.Limits.DetailTextBytes)
	for _, affected := range record.Affected {
		paths := []string{}
		for _, imported := range affected.imports() {
			if imported.Path != "" {
				paths = append(paths, imported.Path)
			}
		}
		for _, row := range rangeRows(affected) {
			if len(result.Affected) == maxAffectedRows {
				result.AffectedTruncated = true
				break
			}
			row.ImportPaths = paths
			result.Affected = append(result.Affected, row)
		}
	}
	for _, reference := range record.References {
		if len(result.References) == maxReferenceRows {
			break
		}
		if reference.URL != "" {
			result.References = append(result.References, reference)
		}
	}
	return result, nil
}

// rangeRows flattens one affected entry into intervals, keeping the range type
// and every end marker the record gives. An entry without version ranges still
// yields one row naming the package.
func rangeRows(affected osvAffected) []affectedRow {
	base := affectedRow{Ecosystem: affected.Package.Ecosystem, Name: affected.Package.Name}
	var rows []affectedRow
	for _, r := range affected.Ranges {
		first := len(rows)
		current, open := base, false
		current.RangeType = r.Type
		for _, event := range r.Events {
			switch {
			case event.Introduced != "":
				if open {
					rows = append(rows, current)
				}
				current, open = base, true
				current.RangeType, current.Introduced = r.Type, event.Introduced
			case event.Fixed != "" || event.LastAffected != "":
				current.Fixed, current.LastAffected = event.Fixed, event.LastAffected
				rows = append(rows, current)
				current, open = base, false
				current.RangeType = r.Type
			case event.Limit != "":
				// A limit bounds the range's intervals without closing them as fixed.
				if open {
					current.Limit = event.Limit
				}
				for i := first; i < len(rows); i++ {
					if rows[i].Limit == "" && rows[i].Fixed == "" && rows[i].LastAffected == "" {
						rows[i].Limit = event.Limit
					}
				}
			}
		}
		if open {
			rows = append(rows, current)
		}
	}
	if len(rows) == 0 {
		rows = append(rows, base)
	}
	return rows
}

const goVersionForm = "module versions as full semantic versions (v1.2.3); Go releases as MAJOR.MINOR or MAJOR.MINOR.PATCH (1.27.2)"

// invalidVersion reports a version the tool will not forward. expected
// describes the form the component's ecosystem requires.
func invalidVersion(name, version string, cause error, expected string) *operationError {
	return localError(http.StatusBadRequest, "INVALID_VERSION", "Version cannot be checked: "+cause.Error()).
		withDetails(map[string]string{"component": bounded(name), "received": bounded(version), "expected": expected})
}

func tooManyComponents(received, allowed int) *operationError {
	return localError(http.StatusUnprocessableEntity, "LIMIT_EXCEEDED", fmt.Sprintf("received %d components; allowed %d per invocation", received, allowed)).
		withDetails(map[string]string{"limit": "ADVISORY_TOOL_MAX_COMPONENTS"})
}

// validateLabel checks an optional echoed text field.
func validateLabel(value string, max int) error {
	if len(value) > max {
		return fmt.Errorf("must be at most %d bytes", max)
	}
	for _, r := range value {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return fmt.Errorf("must not contain control characters")
		}
	}
	return nil
}

// truncateText shortens text to at most max bytes on a UTF-8 boundary.
func truncateText(text string, max int) (string, bool) {
	if len(text) <= max {
		return text, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut], true
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
