package main

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Manifest types are named after the file they parse.
const (
	manifestTypeGoMod        = "go.mod"
	manifestTypeNPMLock      = "package-lock.json"
	manifestTypeYarnLock     = "yarn.lock"
	manifestTypePNPMLock     = "pnpm-lock.yaml"
	manifestTypeRequirements = "requirements.txt"
	manifestTypePoetryLock   = "poetry.lock"
	manifestTypeUVLock       = "uv.lock"
	manifestTypePipfileLock  = "Pipfile.lock"
	manifestTypePOM          = "pom.xml"
	manifestTypeGradleLock   = "gradle.lockfile"
	manifestTypeCatalog      = "libs.versions.toml"
	manifestTypeNuGetLock    = "packages.lock.json"
	manifestTypeCsproj       = "csproj"
	manifestTypeCargoLock    = "Cargo.lock"
	manifestTypeComposerLock = "composer.lock"
	manifestTypeGemfileLock  = "Gemfile.lock"
)

const (
	reasonNotRegistry        = "not from a package registry (git, URL, path or workspace source); no published version to check"
	reasonOtherRegistry      = "comes from a registry other than the public one for this ecosystem"
	reasonUncheckableVersion = "version is not in a form that can be checked reliably"
	reasonInvalidName        = "name is not a valid package name for this ecosystem"
	reasonPrivatePackage     = "matches a configured private package prefix; not sent to the advisory source"
	reasonNotPinned          = "not pinned to one exact version"
	reasonNoVersion          = "no version is given in this file"
	reasonManagedElsewhere   = "version is managed outside this file (parent, platform, BOM or central package file)"
	reasonUndefinedProperty  = "version refers to a property this file does not define"
	reasonIncludedFile       = "refers to another requirements file, which was not read"
	reasonDevelopmentBranch  = "development branch, not a released version"
	reasonTooDeep            = "its own dependencies are nested deeper than this tool reads and were not checked"

	limitationDeclaredOnly = "This file lists declared dependencies only; the dependencies they pull in are not in it and were not checked. Check a lockfile for full coverage."
	limitationNoDirectFlag = "This file does not say which dependencies the project declares itself, so include_indirect had no effect."
)

// manifestParse is what one manifest yields.
type manifestParse struct {
	Ecosystem      string
	Info           manifestInfo
	MavenProject   *mavenProjectIdentity
	Components     []component
	Skipped        []skippedComponent
	VersionSources map[string]string
	// Resolved reports that the file carries the full resolved dependency
	// set, transitive dependencies included. A file that lists only what the
	// project declares cannot produce a complete result.
	Resolved    bool
	Limitations []string
}

type parseOptions struct {
	IncludeIndirect bool
	PrivateModules  []string
	PrivatePackages []privatePrefix
}

type manifestKind struct {
	Type      string
	Ecosystem string
	parse     func(text string, options parseOptions) (manifestParse, error)
}

// manifestKinds is the supported set, in the order shown in error details.
var manifestKinds = []manifestKind{
	{manifestTypeCycloneDX, "mixed", nil},
	{manifestTypeGoMod, ecosystemGo, parseGoModManifest},
	{manifestTypeNPMLock, ecosystemNPM, parseNPMLock},
	{manifestTypeYarnLock, ecosystemNPM, parseYarnLock},
	{manifestTypePNPMLock, ecosystemNPM, parsePNPMLock},
	{manifestTypeRequirements, ecosystemPyPI, parseRequirements},
	{manifestTypePoetryLock, ecosystemPyPI, parsePoetryLock},
	{manifestTypeUVLock, ecosystemPyPI, parseUVLock},
	{manifestTypePipfileLock, ecosystemPyPI, parsePipfileLock},
	{manifestTypePOM, ecosystemMaven, parsePOM},
	{manifestTypeGradleLock, ecosystemMaven, parseGradleLock},
	{manifestTypeCatalog, ecosystemMaven, parseVersionCatalog},
	{manifestTypeNuGetLock, ecosystemNuGet, parseNuGetLock},
	{manifestTypeCsproj, ecosystemNuGet, parseCsproj},
	{manifestTypeCargoLock, ecosystemCrates, parseCargoLock},
	{manifestTypeComposerLock, ecosystemPackagist, parseComposerLock},
	{manifestTypeGemfileLock, ecosystemRubyGems, parseGemfileLock},
}

func supportedManifestTypes() string {
	names := make([]string, len(manifestKinds))
	for i, kind := range manifestKinds {
		names[i] = kind.Type
	}
	return strings.Join(names, ", ")
}

// manifestKindFor finds a manifest type by its name, ignoring case.
func manifestKindFor(manifestType string) (manifestKind, bool) {
	for _, kind := range manifestKinds {
		if strings.EqualFold(kind.Type, manifestType) {
			return kind, true
		}
	}
	return manifestKind{}, false
}

// manifestTypeForPath infers the manifest type from a repository path, or
// returns "" when the file name is not one this tool recognizes.
func manifestTypeForPath(path string) string {
	lowered := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	base := lowered[strings.LastIndexByte(lowered, '/')+1:]
	switch base {
	case "bom.json", "sbom.json":
		return manifestTypeCycloneDX
	case "go.mod":
		return manifestTypeGoMod
	case "package-lock.json", "npm-shrinkwrap.json":
		return manifestTypeNPMLock
	case "yarn.lock":
		return manifestTypeYarnLock
	case "pnpm-lock.yaml":
		return manifestTypePNPMLock
	case "poetry.lock":
		return manifestTypePoetryLock
	case "uv.lock":
		return manifestTypeUVLock
	case "pipfile.lock":
		return manifestTypePipfileLock
	case "pom.xml":
		return manifestTypePOM
	case "packages.lock.json":
		return manifestTypeNuGetLock
	case "directory.packages.props":
		return manifestTypeCsproj
	case "cargo.lock":
		return manifestTypeCargoLock
	case "composer.lock":
		return manifestTypeComposerLock
	case "gemfile.lock", "gems.locked":
		return manifestTypeGemfileLock
	}
	switch {
	case strings.HasSuffix(base, ".cdx.json"):
		return manifestTypeCycloneDX
	case strings.HasSuffix(base, ".csproj"), strings.HasSuffix(base, ".fsproj"), strings.HasSuffix(base, ".vbproj"):
		return manifestTypeCsproj
	case strings.HasSuffix(base, ".versions.toml"):
		return manifestTypeCatalog
	case strings.HasSuffix(base, "gradle.lockfile"):
		return manifestTypeGradleLock
	case strings.HasSuffix(base, ".txt") && (strings.Contains(base, "requirements") || strings.Contains(lowered, "/requirements/") || strings.HasPrefix(lowered, "requirements/")):
		return manifestTypeRequirements
	}
	return ""
}

// collector gathers the components of one non-Go manifest. It applies the
// ecosystem's name and version rules, private-package filtering and
// de-duplication, so every parser reports skipped entries the same way.
type collector struct {
	rules       *ecosystemRules
	options     parseOptions
	components  []component
	index       map[string]int
	skipped     []skippedComponent
	skippedSeen map[skippedComponent]bool
}

func newCollector(ecosystem string, options parseOptions) *collector {
	return &collector{
		rules: packageEcosystems[ecosystem], options: options,
		index: map[string]int{}, skippedSeen: map[skippedComponent]bool{},
	}
}

// add records one package version to check. direct is nil when the file does
// not say whether the project declares the dependency itself.
func (c *collector) add(name, version string, direct *bool) {
	checked, report, query, err := c.rules.check(name, version)
	switch {
	case err == errNameForm:
		c.skip(name, version, reasonInvalidName)
		return
	case isPrivatePackage(c.rules.name, checked, c.options.PrivatePackages):
		c.skip(checked, version, reasonPrivatePackage)
		return
	case err != nil:
		c.skip(checked, version, reasonUncheckableVersion)
		return
	}
	key := foldPrivateName(c.rules.name, checked) + "\x00" + query
	if i, ok := c.index[key]; ok {
		// One version reached both directly and through another package is direct.
		if direct != nil && *direct {
			c.components[i].Direct = direct
		}
		return
	}
	c.index[key] = len(c.components)
	c.components = append(c.components, component{
		Ecosystem: c.rules.name, Name: checked, Version: report, Kind: kindPackage, Direct: direct, query: query,
	})
}

// skip records an entry that is not checked, once per name, version and reason.
func (c *collector) skip(name, version, reason string) {
	entry := skippedComponent{Name: bounded(strings.TrimSpace(name)), Version: bounded(strings.TrimSpace(version)), Reason: reason}
	if !c.skippedSeen[entry] {
		c.skippedSeen[entry] = true
		c.skipped = append(c.skipped, entry)
	}
}

// result finishes a parse. resolved says whether the file carries the full
// resolved dependency set.
func (c *collector) result(resolved bool, limitations ...string) manifestParse {
	parsed := manifestParse{Ecosystem: c.rules.name, Resolved: resolved, Limitations: limitations}
	if !resolved {
		parsed.Limitations = append(parsed.Limitations, limitationDeclaredOnly)
	}
	directKnown := false
	for _, component := range c.components {
		if component.Direct != nil {
			directKnown = true
			break
		}
	}
	for _, component := range c.components {
		if !c.options.IncludeIndirect && component.Direct != nil && !*component.Direct {
			c.skip(component.Name, component.Version, reasonExcludedByInput)
			continue
		}
		parsed.Components = append(parsed.Components, component)
	}
	if !c.options.IncludeIndirect && !directKnown && len(c.components) > 0 {
		parsed.Limitations = append(parsed.Limitations, limitationNoDirectFlag)
	}
	parsed.Skipped = c.skipped
	return parsed
}

// parseGoModManifest adapts the Go module parser to the manifest registry.
func parseGoModManifest(text string, options parseOptions) (manifestParse, error) {
	info, components, skipped, err := parseGoMod(text, options.IncludeIndirect, options.PrivateModules)
	if err != nil {
		return manifestParse{}, err
	}
	parsed := manifestParse{Ecosystem: ecosystemGo, Info: info, Components: components, Skipped: skipped}
	switch info.GoVersionBasis {
	case basisGoDirective:
		parsed.Limitations = []string{limitationGoDirective}
	case basisToolchainDirective:
		parsed.Limitations = []string{limitationToolchain}
	}
	if info.GoPrunedRequirements {
		parsed.Limitations = append(parsed.Limitations, "Checked direct and indirect module requirements listed in go.mod. A tidy Go 1.17+ manifest lists modules providing transitive imports. The effective build and manifest tidiness were not verified.")
	} else {
		parsed.Limitations = append(parsed.Limitations, "This Go manifest can omit transitive module requirements. Build-specific dependency coverage requires additional evidence.")
	}
	return parsed, nil
}

// manifestError describes a file that is not a readable manifest of its type.
func manifestError(manifestType, problem string) error {
	return fmt.Errorf("%s %s", manifestType, bounded(firstLine(problem)))
}

func sortedMapKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// maxTOMLNesting bounds how deeply arrays and inline tables may nest. Real
// lockfiles nest three or four levels; the TOML decoder recurses once per
// level and a file of two million opening brackets overflows its stack, which
// ends the process.
const maxTOMLNesting = 64

var errTOMLNesting = errors.New("nests arrays or tables too deeply")

// decodeTOML decodes text into v after checking its nesting depth.
func decodeTOML(text string, v any) error {
	depth := 0
	var quote byte
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++ // an escaped character in a basic string
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case c == '[' || c == '{':
			if depth++; depth > maxTOMLNesting {
				return errTOMLNesting
			}
		case c == ']' || c == '}':
			if depth > 0 {
				depth--
			}
		}
	}
	_, err := toml.Decode(text, v)
	return err
}

// maxInterpolatedBytes bounds a version or name after property references
// are replaced. Chained properties that each repeat the next would otherwise
// grow a few hundred bytes of input into gigabytes.
const maxInterpolatedBytes = 512

// interpolate replaces property references matched by pattern, following
// references between properties for a bounded number of passes. lookup
// receives a whole reference and returns its replacement. A reference that
// cannot be resolved, or a result that outgrows the bound, is left in place
// so the caller reports the property as undefined.
func interpolate(value string, pattern *regexp.Regexp, lookup func(reference string) (string, bool)) string {
	value = strings.TrimSpace(value)
	for pass := 0; pass < maxInterpolationPasses; pass++ {
		if len(value) > maxInterpolatedBytes || !pattern.MatchString(value) {
			break
		}
		// The bound is applied while replacing, not after: one pass over many
		// references to a long property is enough to exhaust memory.
		grown, overflow := 0, false
		next := pattern.ReplaceAllStringFunc(value, func(reference string) string {
			replacement, ok := lookup(reference)
			if !ok || overflow {
				return reference
			}
			if grown += len(replacement); grown > maxInterpolatedBytes {
				overflow = true
				return reference
			}
			return replacement
		})
		if overflow || next == value {
			break
		}
		value = next
	}
	return value
}

// isLocalSource reports a dependency that points at a path in the repository
// or workspace. Such an entry is the project's own code: it has no published
// version, and it is left out instead of being listed as skipped.
func isLocalSource(source string) bool {
	source = strings.TrimSpace(source)
	for _, prefix := range []string{"file:", "link:", "workspace:", "portal:", ".", "/"} {
		if strings.HasPrefix(source, prefix) {
			return true
		}
	}
	return false
}

// looksLikeVersionRange reports version text that selects among versions
// instead of naming one: Maven and NuGet ranges, wildcards and dynamic selectors.
func looksLikeVersionRange(version string) bool {
	return strings.ContainsAny(version, "[](),*") || strings.HasSuffix(version, "+") ||
		strings.HasPrefix(strings.ToLower(version), "latest")
}
