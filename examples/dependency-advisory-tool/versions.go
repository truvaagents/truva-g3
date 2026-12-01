package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"
)

// Component kinds. Go distinguishes modules from the standard library and the
// toolchain; every other ecosystem has packages.
const (
	kindModule    = "module"
	kindStdlib    = "stdlib"
	kindToolchain = "toolchain"
	kindPackage   = "package"
)

// Upstream does not reject a malformed version: it answers HTTP 200 with a
// large unrelated result set (observed: stdlib "go1.27.2" returns 163 records
// where "1.27.2" returns 1). Every version is therefore validated here and a
// version this file cannot parse is never forwarded. This file holds the Go
// rules; ecosystems.go holds the rules of the other ecosystems.

// goReleasePattern accepts MAJOR.MINOR or MAJOR.MINOR.PATCH only. A "go"
// prefix and pre-release suffixes (1.27rc1) are rejected.
var goReleasePattern = regexp.MustCompile(`^([1-9][0-9]*)\.(0|[1-9][0-9]*)(?:\.(0|[1-9][0-9]*))?$`)

// normalizeGoRelease returns the MAJOR.MINOR.PATCH form of a Go release.
// "1.27" becomes "1.27.0", which upstream treats identically.
func normalizeGoRelease(version string) (string, error) {
	m := goReleasePattern.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("invalid Go release %q: must be MAJOR.MINOR or MAJOR.MINOR.PATCH without a go prefix or pre-release suffix", bounded(version))
	}
	for _, part := range m[1:] {
		if part == "" {
			continue
		}
		if _, err := strconv.Atoi(part); err != nil {
			return "", fmt.Errorf("invalid Go release %q: component out of range", bounded(version))
		}
	}
	patch := m[3]
	if patch == "" {
		patch = "0"
	}
	return m[1] + "." + m[2] + "." + patch, nil
}

// normalizeModuleVersion returns the canonical v-prefixed form of a Go module
// version. Shorthand such as v1 or v1.2 is rejected; pre-release, pseudo and
// +incompatible versions are accepted.
func normalizeModuleVersion(version string) (string, error) {
	v := version
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	canonical := semver.Canonical(v)
	if canonical == "" || !strings.HasPrefix(v, canonical) || (len(v) > len(canonical) && v[len(canonical)] != '+') {
		return "", fmt.Errorf("module version %q must be a full semantic version such as v1.2.3", bounded(version))
	}
	return v, nil
}

// upstreamVersion is the spelling sent to OSV. Both spellings were verified
// equivalent upstream; the unprefixed one matches the form OSV records use.
func upstreamVersion(kind, version string) string {
	if kind == kindModule {
		return strings.TrimPrefix(version, "v")
	}
	return version
}

// comparable returns a semver-comparable string for an OSV SEMVER event value
// or a normalized component version. OSV writes "0" for "from the beginning".
func comparable(value string) string {
	if value == "0" {
		return "v0.0.0-0"
	}
	if strings.HasPrefix(value, "v") {
		return value
	}
	return "v" + value
}

// displayVersion formats a fixed version in the component's own convention:
// Go module versions carry a v prefix, everything else is shown as recorded.
func displayVersion(kind, value string) string {
	if value == "" {
		return ""
	}
	if kind == kindModule && !strings.HasPrefix(value, "v") {
		return "v" + value
	}
	return value
}

// bounded keeps caller-supplied text in diagnostics short.
func bounded(value string) string {
	const max = 120
	if len(value) <= max {
		return value
	}
	return strings.ToValidUTF8(value[:max], "") + "…"
}
