package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/google/osv-scalibr/semantic"
	"golang.org/x/mod/semver"
)

// Ecosystem names are the advisory source's own and are case-sensitive there;
// canonicalEcosystem maps a caller's spelling onto them.
const (
	ecosystemGo        = "Go"
	ecosystemNPM       = "npm"
	ecosystemPyPI      = "PyPI"
	ecosystemMaven     = "Maven"
	ecosystemNuGet     = "NuGet"
	ecosystemCrates    = "crates.io"
	ecosystemPackagist = "Packagist"
	ecosystemRubyGems  = "RubyGems"

	maxPackageNameBytes = 256
	maxVersionBytes     = 128
)

// supportedEcosystems is the order used in error details and documentation.
var supportedEcosystems = []string{
	ecosystemGo, ecosystemNPM, ecosystemPyPI, ecosystemMaven,
	ecosystemNuGet, ecosystemCrates, ecosystemPackagist, ecosystemRubyGems,
}

// ecosystemRules holds what the tool must know about one package ecosystem
// before it may send a query for it.
//
// The advisory source answers a version it cannot parse with HTTP 200 and an
// unrelated result set, in every ecosystem probed (2026-11-11: npm "lodash"
// "4.17" returned 9 records where "4.17.20" returns 4; "garbage" returned the
// package's whole history for npm, PyPI, NuGet, RubyGems and Packagist). Each
// version is therefore matched against a strict grammar here and a version
// that does not match is never forwarded.
type ecosystemRules struct {
	name        string
	nameForm    string
	versionForm string
	// checkName returns the name to report and query.
	checkName func(name string) (string, error)
	// checkVersion returns the version to report and the spelling to query.
	checkVersion func(version string) (report, query string, err error)
	// foldName is true where the source matches names without regard to case.
	foldName bool
}

var (
	npmNamePattern       = regexp.MustCompile(`^(?:@[A-Za-z0-9][A-Za-z0-9._~-]*/)?[A-Za-z0-9][A-Za-z0-9._~-]*$`)
	pypiNamePattern      = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	pypiSeparators       = regexp.MustCompile(`[-_.]+`)
	mavenNamePattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*:[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	nugetNamePattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	cratesNamePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	packagistNamePattern = regexp.MustCompile(`^[a-z0-9](?:[_.-]?[a-z0-9]+)*/[a-z0-9](?:(?:[_.]|-{1,2})?[a-z0-9]+)*$`)
	gemNamePattern       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

	// semverPattern is Semantic Versioning 2.0.0 with all three numbers required.
	semverPattern = regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	// pep440Pattern follows the version grammar of PEP 440, appendix B.
	pep440Pattern = regexp.MustCompile(`(?i)^(?:[0-9]+!)?[0-9]+(?:\.[0-9]+)*(?:[-_.]?(?:a|b|c|rc|alpha|beta|pre|preview)[-_.]?[0-9]*)?(?:-[0-9]+|[-_.]?(?:post|rev|r)[-_.]?[0-9]*)?(?:[-_.]?dev[-_.]?[0-9]*)?(?:\+[a-z0-9]+(?:[-_.][a-z0-9]+)*)?$`)
	// Maven accepts any text as a version. Only versions that start with a
	// number are checked, which leaves out ranges and dynamic selectors.
	mavenVersionPattern     = regexp.MustCompile(`^[0-9][0-9A-Za-z._-]*(?:\+[0-9A-Za-z._-]+)?$`)
	nugetVersionPattern     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){1,3}(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z.-]+)?$`)
	gemVersionPattern       = regexp.MustCompile(`^[0-9]+(?:\.[0-9A-Za-z]+)*$`)
	packagistVersionPattern = regexp.MustCompile(`(?i)^v?[0-9]+(?:\.[0-9]+){0,3}(?:[.-]?(?:stable|beta|b|rc|alpha|a|patch|pl|p)(?:[.-]?[0-9]+)?)?$`)
)

// packageEcosystems lists every ecosystem except Go, which has its own module,
// standard-library and toolchain rules in versions.go.
var packageEcosystems = map[string]*ecosystemRules{
	ecosystemNPM: {
		name:        ecosystemNPM,
		nameForm:    "an npm package name such as lodash or @scope/name",
		versionForm: "a full semantic version such as 4.17.21",
		checkName:   patternName(npmNamePattern, 214),
		checkVersion: func(version string) (string, string, error) {
			v := strings.TrimPrefix(version, "v")
			if !semverPattern.MatchString(v) {
				return "", "", errVersionForm
			}
			return v, v, nil
		},
	},
	ecosystemPyPI: {
		name:        ecosystemPyPI,
		nameForm:    "a Python package name such as django",
		versionForm: "a PEP 440 version such as 4.2.11 or 2.0.0rc1",
		checkName:   checkPyPIName,
		checkVersion: func(version string) (string, string, error) {
			v := strings.TrimPrefix(version, "v")
			if !pep440Pattern.MatchString(v) {
				return "", "", errVersionForm
			}
			// A local version label (+cu118) names a rebuild of the public
			// release; advisories are recorded against the public version.
			query, _, _ := strings.Cut(strings.ToLower(v), "+")
			return v, query, nil
		},
		foldName: true,
	},
	ecosystemMaven: {
		name:         ecosystemMaven,
		nameForm:     "Maven coordinates as groupId:artifactId",
		versionForm:  "an exact version that starts with a number, such as 2.17.1; ranges and dynamic versions are not accepted",
		checkName:    patternName(mavenNamePattern, 0),
		checkVersion: patternVersion(mavenVersionPattern),
	},
	ecosystemNuGet: {
		name:        ecosystemNuGet,
		nameForm:    "a NuGet package ID such as Newtonsoft.Json",
		versionForm: "a NuGet version with two to four numeric parts, such as 13.0.3",
		checkName:   patternName(nugetNamePattern, 100),
		checkVersion: func(version string) (string, string, error) {
			if !nugetVersionPattern.MatchString(version) {
				return "", "", errVersionForm
			}
			query, _, _ := strings.Cut(version, "+")
			return version, query, nil
		},
		foldName: true,
	},
	ecosystemCrates: {
		name:         ecosystemCrates,
		nameForm:     "a crate name such as serde",
		versionForm:  "a full semantic version such as 1.0.219",
		checkName:    patternName(cratesNamePattern, 64),
		checkVersion: patternVersion(semverPattern),
	},
	ecosystemPackagist: {
		name:         ecosystemPackagist,
		nameForm:     "a Composer package name as vendor/package",
		versionForm:  "a released version such as 7.9.2 or v6.4.1; development branches are not accepted",
		checkName:    checkPackagistName,
		checkVersion: patternVersion(packagistVersionPattern),
	},
	ecosystemRubyGems: {
		name:         ecosystemRubyGems,
		nameForm:     "a gem name such as nokogiri",
		versionForm:  "a gem version such as 1.18.9 or 2.0.0.rc1, without a platform suffix",
		checkName:    patternName(gemNamePattern, 0),
		checkVersion: patternVersion(gemVersionPattern),
	},
}

var (
	errNameForm    = fmt.Errorf("name is not valid for this ecosystem")
	errVersionForm = fmt.Errorf("it is not in the form this ecosystem requires")
)

// patternName builds a name check from a grammar and a length ceiling
// (0 selects the general ceiling).
func patternName(pattern *regexp.Regexp, max int) func(string) (string, error) {
	if max == 0 {
		max = maxPackageNameBytes
	}
	return func(name string) (string, error) {
		if len(name) > max || !pattern.MatchString(name) {
			return "", errNameForm
		}
		return name, nil
	}
}

// checkPyPIName validates a name as written and returns its PEP 503 form.
func checkPyPIName(name string) (string, error) {
	if len(name) > maxPackageNameBytes || !pypiNamePattern.MatchString(name) {
		return "", errNameForm
	}
	return normalizePyPIName(name), nil
}

// checkPackagistName lower-cases first: the source holds Composer names in
// lower case and matches them case-sensitively (GuzzleHttp/Guzzle returned no
// records where guzzlehttp/guzzle returned 14).
func checkPackagistName(name string) (string, error) {
	lowered := strings.ToLower(name)
	if len(lowered) > maxPackageNameBytes || !packagistNamePattern.MatchString(lowered) {
		return "", errNameForm
	}
	return lowered, nil
}

func patternVersion(pattern *regexp.Regexp) func(string) (string, string, error) {
	return func(version string) (string, string, error) {
		if !pattern.MatchString(version) {
			return "", "", errVersionForm
		}
		return version, version, nil
	}
}

// normalizePyPIName applies PEP 503: lower case, with runs of "-", "_" and "."
// collapsed to one "-". Django, django and Flask_Cors, flask-cors were each
// verified to return the same records from the source.
func normalizePyPIName(name string) string {
	return pypiSeparators.ReplaceAllString(strings.ToLower(name), "-")
}

// canonicalEcosystem returns the source's spelling of an ecosystem name given
// in any letter case. The source itself is case-sensitive ("go" is refused
// with "invalid ecosystem"), so the tool normalizes the name before sending.
func canonicalEcosystem(name string) (string, bool) {
	name = strings.TrimSpace(name)
	for _, supported := range supportedEcosystems {
		if strings.EqualFold(supported, name) {
			return supported, true
		}
	}
	return "", false
}

// rulesFor returns the rules of a non-Go ecosystem.
func rulesFor(ecosystem string) (*ecosystemRules, bool) {
	rules, ok := packageEcosystems[ecosystem]
	return rules, ok
}

// check validates one name and version, bounding both before any pattern runs.
func (r *ecosystemRules) check(name, version string) (checkedName, report, query string, err error) {
	if checkedName, err = r.checkName(name); err != nil {
		return "", "", "", err
	}
	if version == "" || len(version) > maxVersionBytes {
		return checkedName, "", "", errVersionForm
	}
	if report, query, err = r.checkVersion(version); err != nil {
		return checkedName, "", "", err
	}
	return checkedName, report, query, nil
}

// sameName reports whether an advisory record's package name is the component.
func sameName(c component, recordName string) bool {
	switch c.Ecosystem {
	case ecosystemGo:
		// GitHub records may name a package below the module path.
		return recordName == c.Name || (c.Kind == kindModule && strings.HasPrefix(recordName, c.Name+"/"))
	case ecosystemPyPI:
		return normalizePyPIName(recordName) == c.Name
	}
	if rules, ok := rulesFor(c.Ecosystem); ok && rules.foldName {
		return strings.EqualFold(recordName, c.Name)
	}
	return recordName == c.Name
}

// versionOrder is how one ecosystem orders versions, used only to pick the fix
// that applies to a checked version. Matching itself is done by the source.
type versionOrder struct {
	rangeTypes map[string]bool
	// compare reports false when either side cannot be ordered.
	compare func(a, b string) (int, bool)
}

var (
	goRangeTypes      = map[string]bool{"SEMVER": true}
	packageRangeTypes = map[string]bool{"SEMVER": true, "ECOSYSTEM": true}
)

// orderFor returns the version order of an ecosystem. Go keeps the module
// semantic-version order it was verified with; the others use the ordering
// rules the OSV project publishes for its own scanner.
func orderFor(ecosystem string) versionOrder {
	if ecosystem == ecosystemGo {
		return versionOrder{rangeTypes: goRangeTypes, compare: func(a, b string) (int, bool) {
			va, vb := comparable(a), comparable(b)
			if !semver.IsValid(va) || !semver.IsValid(vb) {
				return 0, false
			}
			return semver.Compare(va, vb), true
		}}
	}
	return versionOrder{rangeTypes: packageRangeTypes, compare: func(a, b string) (int, bool) {
		parsed, err := semantic.Parse(a, ecosystem)
		if err != nil {
			return 0, false
		}
		result, err := parsed.CompareStr(b)
		if err != nil {
			return 0, false
		}
		return result, true
	}}
}

// contains reports whether version lies in [introduced, fixed).
func (o versionOrder) contains(introduced, version, fixed string) bool {
	// The source writes "0" for "from the first version".
	if introduced != "0" {
		if c, ok := o.compare(version, introduced); !ok || c < 0 {
			return false
		}
	}
	c, ok := o.compare(version, fixed)
	return ok && c < 0
}

// privatePrefix names packages of one ecosystem that must not leave the cluster.
type privatePrefix struct {
	Ecosystem string
	Prefix    string
}

// parsePrivatePackagePrefixes reads "Ecosystem:prefix" entries. Go modules keep
// their own setting because their prefixes match on path boundaries.
func parsePrivatePackagePrefixes(value string) ([]privatePrefix, error) {
	const key = "ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES"
	var prefixes []privatePrefix
	seen := map[privatePrefix]bool{}
	for _, raw := range strings.Split(value, ",") {
		ecosystem, prefix, found := strings.Cut(strings.TrimSpace(raw), ":")
		prefix = strings.TrimSpace(prefix)
		if !found || prefix == "" || len(prefix) > maxPackageNameBytes {
			return nil, fmt.Errorf("%s entries must have the form Ecosystem:prefix", key)
		}
		ecosystem, known := canonicalEcosystem(ecosystem)
		if !known {
			return nil, fmt.Errorf("%s names an unsupported ecosystem", key)
		}
		if ecosystem == ecosystemGo {
			return nil, fmt.Errorf("%s does not take Go entries; use ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES", key)
		}
		entry := privatePrefix{Ecosystem: ecosystem, Prefix: foldPrivateName(ecosystem, prefix)}
		if !seen[entry] {
			seen[entry] = true
			prefixes = append(prefixes, entry)
		}
	}
	return prefixes, nil
}

// foldPrivateName puts a name or prefix in the form private matching compares.
func foldPrivateName(ecosystem, name string) string {
	switch ecosystem {
	case ecosystemPyPI:
		return normalizePyPIName(name)
	case ecosystemNuGet, ecosystemPackagist:
		return strings.ToLower(name)
	}
	return name
}

func isPrivatePackage(ecosystem, name string, prefixes []privatePrefix) bool {
	folded := foldPrivateName(ecosystem, name)
	for _, prefix := range prefixes {
		if prefix.Ecosystem == ecosystem && strings.HasPrefix(folded, prefix.Prefix) {
			return true
		}
	}
	return false
}
