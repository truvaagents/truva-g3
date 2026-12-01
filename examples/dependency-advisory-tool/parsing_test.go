package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestMavenProjectVersionDoesNotHideExternalDependency(t *testing.T) {
	pom := `<project>
		<groupId>example.app</groupId><artifactId>app</artifactId><version>2.4</version>
		<dependencies>
			<dependency><groupId>commons-io</groupId><artifactId>commons-io</artifactId><version>${project.version}</version></dependency>
			<dependency><groupId>example</groupId><artifactId>unknown</artifactId><version>${project.parent.version}</version></dependency>
		</dependencies>
	</project>`
	result, err := parsePOM(pom, parseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Components) != 1 || result.Components[0].Name != "commons-io:commons-io" || result.Components[0].Version != "2.4" {
		t.Fatalf("unexpected checked components: %+v", result.Components)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].Name != "example:unknown" || result.Skipped[0].Reason != reasonUndefinedProperty {
		t.Fatalf("unexpected skipped components: %+v", result.Skipped)
	}
}

func TestNormalizeGoRelease(t *testing.T) {
	valid := map[string]string{"1.27.2": "1.27.2", "1.27": "1.27.0", "1.9": "1.9.0", "1.26.10": "1.26.10"}
	for input, want := range valid {
		got, err := normalizeGoRelease(input)
		if err != nil || got != want {
			t.Errorf("normalizeGoRelease(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	// Upstream answers each of these with a large unrelated result set, so
	// they must never be forwarded.
	for _, input := range []string{"", "go1.27.2", "1.27rc1", "1.27.2-rc1", "v1.27.2", "1", "1.27.2.1", "01.27", "latest", "1.27 "} {
		if got, err := normalizeGoRelease(input); err == nil {
			t.Errorf("normalizeGoRelease(%q) = %q; want an error", input, got)
		}
	}
}

func TestNormalizeModuleVersion(t *testing.T) {
	valid := map[string]string{
		"v0.60.0":                            "v0.60.0",
		"0.60.0":                             "v0.60.0",
		"v1.2.3-rc.1":                        "v1.2.3-rc.1",
		"v20.10.0+incompatible":              "v20.10.0+incompatible",
		"v0.0.0-20260819154853-08b0e4226688": "v0.0.0-20260819154853-08b0e4226688",
	}
	for input, want := range valid {
		got, err := normalizeModuleVersion(input)
		if err != nil || got != want {
			t.Errorf("normalizeModuleVersion(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"", "v0.60", "v1", "latest", "not-a-version", "v1.2.3junk", "v1.2.3 ", "1.2.3.4"} {
		if got, err := normalizeModuleVersion(input); err == nil {
			t.Errorf("normalizeModuleVersion(%q) = %q; want an error", input, got)
		}
	}
}

func TestUpstreamVersionSpelling(t *testing.T) {
	if got := upstreamVersion(kindModule, "v0.60.0"); got != "0.60.0" {
		t.Errorf("module version sent upstream = %q", got)
	}
	if got := upstreamVersion(kindStdlib, "1.27.2"); got != "1.27.2" {
		t.Errorf("Go release sent upstream = %q", got)
	}
}

const sampleGoMod = `module example.com/app

go 1.27.2

require (
	github.com/redis/go-redis/v9 v9.22.0
	example.com/internal/lib v1.0.0
)

require (
	golang.org/x/net v0.60.0 // indirect
	example.com/forked v1.4.0 // indirect
	example.com/local v0.1.0 // indirect
)

replace example.com/forked => github.com/someone/forked v1.4.1

replace example.com/local => ../local
`

func TestParseGoMod(t *testing.T) {
	info, components, skipped, err := parseGoMod(sampleGoMod, true, []string{"example.com/internal"})
	if err != nil {
		t.Fatalf("parseGoMod: %v", err)
	}
	if info.ModulePath != "example.com/app" || info.GoVersion != "1.27.2" || info.GoVersionBasis != basisGoDirective {
		t.Errorf("manifest info = %+v", info)
	}
	want := []component{
		{Ecosystem: ecosystemGo, Name: "github.com/redis/go-redis/v9", Version: "v9.22.0", Kind: kindModule, Direct: boolPtr(true)},
		{Ecosystem: ecosystemGo, Name: "golang.org/x/net", Version: "v0.60.0", Kind: kindModule, Direct: boolPtr(false)},
		// A module replacement is checked at its replacement path and version.
		{Ecosystem: ecosystemGo, Name: "github.com/someone/forked", Version: "v1.4.1", Kind: kindModule, Direct: boolPtr(false)},
		// The Go release is neither a direct nor an indirect dependency.
		{Ecosystem: ecosystemGo, Name: kindStdlib, Version: "1.27.2", Kind: kindStdlib},
		{Ecosystem: ecosystemGo, Name: kindToolchain, Version: "1.27.2", Kind: kindToolchain},
	}
	if !reflect.DeepEqual(components, want) {
		t.Errorf("components =\n%+v\nwant\n%+v", components, want)
	}
	wantSkipped := []skippedComponent{
		{Name: "example.com/internal/lib", Version: "v1.0.0", Reason: reasonPrivateModule},
		{Name: "example.com/local", Version: "v0.1.0", Reason: reasonLocalReplace},
	}
	if !reflect.DeepEqual(skipped, wantSkipped) {
		t.Errorf("skipped =\n%+v\nwant\n%+v", skipped, wantSkipped)
	}
}

func TestParseGoModDirectOnly(t *testing.T) {
	_, components, skipped, err := parseGoMod(sampleGoMod, false, nil)
	if err != nil {
		t.Fatalf("parseGoMod: %v", err)
	}
	for _, c := range components {
		if c.Kind == kindModule && (c.Direct == nil || !*c.Direct) {
			t.Errorf("indirect module %s was kept", c.Name)
		}
	}
	excluded := 0
	for _, s := range skipped {
		if s.Reason == reasonExcludedByInput {
			excluded++
		}
	}
	// golang.org/x/net and the replaced fork; the local replace is reported as such.
	if excluded != 2 {
		t.Errorf("excluded indirect modules = %d; want 2 (skipped: %+v)", excluded, skipped)
	}
}

func TestParseGoModGoRelease(t *testing.T) {
	cases := []struct {
		name, text, version, basis string
		checked                    bool
	}{
		{"toolchain directive wins", "module m\n\ngo 1.27.0\n\ntoolchain go1.27.3\n", "1.27.3", basisToolchainDirective, true},
		{"short go directive", "module m\n\ngo 1.27\n", "1.27.0", basisGoDirective, true},
		{"pre-release go directive", "module m\n\ngo 1.28rc1\n", "1.28rc1", basisGoDirective, false},
		{"no go directive", "module m\n", "", "", false},
	}
	for _, tc := range cases {
		info, components, skipped, err := parseGoMod(tc.text, true, nil)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if info.GoVersion != tc.version || info.GoVersionBasis != tc.basis {
			t.Errorf("%s: info = %+v", tc.name, info)
		}
		if checked := len(components) == 2; checked != tc.checked {
			t.Errorf("%s: components = %+v, skipped = %+v", tc.name, components, skipped)
		}
		if !tc.checked && len(skipped) != 2 {
			t.Errorf("%s: an unchecked Go release must be listed as skipped, got %+v", tc.name, skipped)
		}
	}
}

func TestParseGoModRejectsInvalidManifest(t *testing.T) {
	_, _, _, err := parseGoMod("this is not a go.mod file {", true, nil)
	if err == nil {
		t.Fatal("want a parse error")
	}
	var versionErr *componentVersionError
	if errors.As(err, &versionErr) {
		t.Errorf("a syntax error must not be reported as a version error: %v", err)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("parse error should be a single line: %q", err.Error())
	}
}

func TestPrivateModulePrefixBoundary(t *testing.T) {
	prefixes := []string{"example.com/private"}
	for path, want := range map[string]bool{
		"example.com/private":        true,
		"example.com/private/lib":    true,
		"example.com/privateer":      false,
		"example.com/public/private": false,
	} {
		if got := isPrivateModule(path, prefixes); got != want {
			t.Errorf("isPrivateModule(%q) = %v; want %v", path, got, want)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	env := func(values map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) { v, ok := values[key]; return v, ok }
	}
	c, err := loadConfig(env(nil))
	if err != nil || c.OSVBaseURL != "https://api.osv.dev" || c.Limits != defaultLimits() {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	c, err = loadConfig(env(map[string]string{
		"ADVISORY_TOOL_MAX_COMPONENTS":          "50",
		"ADVISORY_TOOL_UPSTREAM_TIMEOUT":        "5s",
		"ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES": "example.com/a, example.com/b/",
		"ADVISORY_TOOL_OSV_BASE_URL":            "https://osv.example.test/",
	}))
	if err != nil || c.Limits.Components != 50 || len(c.PrivatePrefixes) != 2 || c.PrivatePrefixes[1] != "example.com/b" || c.OSVBaseURL != "https://osv.example.test" {
		t.Fatalf("overrides: %+v, %v", c, err)
	}
	for name, values := range map[string]map[string]string{
		"empty integer":           {"ADVISORY_TOOL_MAX_COMPONENTS": ""},
		"nonpositive integer":     {"ADVISORY_TOOL_MAX_ADVISORY_DETAILS": "0"},
		"components above calls":  {"ADVISORY_TOOL_MAX_COMPONENTS": "5000", "ADVISORY_TOOL_MAX_UPSTREAM_REQUESTS": "4"},
		"package prefix no colon": {"ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES": "acme"},
		"package prefix for Go":   {"ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES": "Go:example.com/a"},
		"package prefix bad name": {"ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES": "npm:@acme/,Hex:acme-"},
		"malformed duration":      {"ADVISORY_TOOL_OPERATION_TIMEOUT": "soon"},
		"timeout above operation": {"ADVISORY_TOOL_UPSTREAM_TIMEOUT": "5m"},
		"plain http source":       {"ADVISORY_TOOL_OSV_BASE_URL": "http://api.osv.dev"},
		"source with path":        {"ADVISORY_TOOL_OSV_BASE_URL": "https://api.osv.dev/v1"},
		"source with credentials": {"ADVISORY_TOOL_OSV_BASE_URL": "https://user:pw@api.osv.dev"},
		"empty prefix entry":      {"ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES": "example.com/a,,example.com/b"},
		"invalid port":            {"PORT": "70000"},
	} {
		if _, err := loadConfig(env(values)); err == nil {
			t.Errorf("%s: want a startup error", name)
		}
	}
}
