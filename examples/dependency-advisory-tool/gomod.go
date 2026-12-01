package main

import (
	"fmt"
	"go/version"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// component is one dependency version to check. Version is the reporting form
// (v-prefixed for Go modules, bare for Go releases, as written elsewhere).
type component struct {
	Ecosystem string
	Name      string
	Version   string
	Kind      string
	// Direct is nil when the input does not say whether the project declares
	// the dependency itself, and for the Go release, where it does not apply.
	Direct *bool
	// query is the version spelling sent to the advisory source. Go components
	// leave it empty and derive it from Kind and Version.
	query string
}

// upstream returns the version spelling sent to the advisory source.
func (c component) upstream() string {
	if c.query != "" {
		return c.query
	}
	return upstreamVersion(c.Kind, c.Version)
}

func boolPtr(value bool) *bool { return &value }

type skippedComponent struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Reason  string `json:"reason"`
}

type manifestInfo struct {
	ModulePath           string
	GoVersion            string
	GoVersionBasis       string
	GoPrunedRequirements bool
}

const (
	basisGoDirective        = "go_directive"
	basisToolchainDirective = "toolchain_directive"

	reasonLocalReplace    = "replaced by a local path; no published version to check"
	reasonPrivateModule   = "matches a configured private module prefix; not sent to the advisory source"
	reasonNoGoDirective   = "manifest has no go directive"
	reasonUnsupportedGo   = "Go release is not a plain MAJOR.MINOR[.PATCH] version"
	reasonExcludedByInput = "indirect dependency excluded by request"
)

// parseGoMod extracts the components a go.mod commits a build to: every
// required module after replace directives, plus the Go release.
func parseGoMod(text string, includeIndirect bool, privatePrefixes []string) (manifestInfo, []component, []skippedComponent, error) {
	var info manifestInfo
	file, err := modfile.Parse("go.mod", []byte(text), nil)
	if err != nil {
		return info, nil, nil, fmt.Errorf("go.mod does not parse: %s", bounded(firstLine(err.Error())))
	}
	if file.Module != nil {
		info.ModulePath = file.Module.Mod.Path
	}
	info.GoPrunedRequirements = file.Go != nil && version.Compare("go"+file.Go.Version, "go1.17") >= 0
	var components []component
	var skipped []skippedComponent
	seen := map[string]bool{}
	add := func(c component) {
		key := c.Kind + "\x00" + c.Name + "\x00" + c.Version
		if !seen[key] {
			seen[key] = true
			components = append(components, c)
		}
	}
	for _, require := range file.Require {
		target := require.Mod
		if replacement, ok := replacementFor(file.Replace, require.Mod); ok {
			if replacement.Version == "" {
				skipped = append(skipped, skippedComponent{Name: require.Mod.Path, Version: require.Mod.Version, Reason: reasonLocalReplace})
				continue
			}
			target = replacement
		}
		if !includeIndirect && require.Indirect {
			skipped = append(skipped, skippedComponent{Name: target.Path, Version: target.Version, Reason: reasonExcludedByInput})
			continue
		}
		if isPrivateModule(target.Path, privatePrefixes) {
			skipped = append(skipped, skippedComponent{Name: target.Path, Version: target.Version, Reason: reasonPrivateModule})
			continue
		}
		version, err := normalizeModuleVersion(target.Version)
		if err != nil {
			return info, nil, nil, &componentVersionError{Name: target.Path, Version: target.Version, cause: err}
		}
		add(component{Ecosystem: ecosystemGo, Name: target.Path, Version: version, Kind: kindModule, Direct: boolPtr(!require.Indirect)})
	}

	release, basis := "", ""
	switch {
	case file.Toolchain != nil && file.Toolchain.Name != "":
		release, basis = strings.TrimPrefix(file.Toolchain.Name, "go"), basisToolchainDirective
	case file.Go != nil && file.Go.Version != "":
		release, basis = file.Go.Version, basisGoDirective
	}
	if release == "" {
		for _, name := range []string{kindStdlib, kindToolchain} {
			skipped = append(skipped, skippedComponent{Name: name, Reason: reasonNoGoDirective})
		}
		return info, components, skipped, nil
	}
	info.GoVersion, info.GoVersionBasis = release, basis
	normalized, err := normalizeGoRelease(release)
	if err != nil {
		for _, name := range []string{kindStdlib, kindToolchain} {
			skipped = append(skipped, skippedComponent{Name: name, Version: release, Reason: reasonUnsupportedGo})
		}
		return info, components, skipped, nil
	}
	info.GoVersion = normalized
	add(component{Ecosystem: ecosystemGo, Name: kindStdlib, Version: normalized, Kind: kindStdlib})
	add(component{Ecosystem: ecosystemGo, Name: kindToolchain, Version: normalized, Kind: kindToolchain})
	return info, components, skipped, nil
}

// replacementFor applies go.mod replace semantics: a versioned replace applies
// only to that version, an unversioned one to every version of the module.
func replacementFor(replaces []*modfile.Replace, mod module.Version) (module.Version, bool) {
	var wildcard *modfile.Replace
	for _, replace := range replaces {
		if replace.Old.Path != mod.Path {
			continue
		}
		if replace.Old.Version == mod.Version {
			return replace.New, true
		}
		if replace.Old.Version == "" {
			wildcard = replace
		}
	}
	if wildcard != nil {
		return wildcard.New, true
	}
	return module.Version{}, false
}

// componentVersionError names the component whose version could not be parsed.
type componentVersionError struct {
	Name    string
	Version string
	cause   error
}

func (e *componentVersionError) Error() string {
	return fmt.Sprintf("%s: %s", bounded(e.Name), e.cause.Error())
}
func (e *componentVersionError) Unwrap() error { return e.cause }

func firstLine(text string) string {
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		return text[:i]
	}
	return text
}
