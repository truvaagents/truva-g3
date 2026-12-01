package main

import (
	"encoding/json"
	"path"
	"strings"
)

func manifestType(name string) string {
	base := strings.ToLower(path.Base(name))
	switch base {
	case "bom.json", "sbom.json":
		return "cyclonedx-json"
	case "go.mod", "yarn.lock", "pnpm-lock.yaml", "poetry.lock", "uv.lock", "pom.xml", "packages.lock.json", "cargo.lock", "composer.lock", "gemfile.lock":
		return base
	case "package-lock.json", "npm-shrinkwrap.json":
		return "package-lock.json"
	case "pipfile.lock":
		return "Pipfile.lock"
	case "gems.locked":
		return "Gemfile.lock"
	case "directory.packages.props":
		return "csproj"
	}
	switch {
	case strings.HasSuffix(base, ".cdx.json"):
		return "cyclonedx-json"
	case strings.HasSuffix(base, ".csproj"), strings.HasSuffix(base, ".fsproj"), strings.HasSuffix(base, ".vbproj"):
		return "csproj"
	case strings.HasSuffix(base, ".versions.toml"):
		return "libs.versions.toml"
	case strings.HasSuffix(base, "gradle.lockfile"):
		return "gradle.lockfile"
	case strings.HasSuffix(base, ".txt") && (strings.Contains(base, "requirements") || strings.Contains(strings.ToLower(name), "requirements/")):
		return "requirements.txt"
	}
	return ""
}

func isManifest(name string) bool { return manifestType(name) != "" }

// A rename can change both the directory and the manifest format.
func (file ChangedFileEntry) dependencyPath(atBase bool) string {
	if atBase {
		if file.Status == "added" {
			return ""
		}
		if file.PreviousPath != "" {
			return file.PreviousPath
		}
	} else if file.Status == "removed" {
		return ""
	}
	return file.Path
}

func (file ChangedFileEntry) hasManifest() bool {
	return isManifest(file.dependencyPath(false)) || isManifest(file.dependencyPath(true))
}

func compatibleLocks(name string) []string {
	switch strings.ToLower(path.Base(name)) {
	case "package.json":
		return []string{"package-lock.json", "yarn.lock", "pnpm-lock.yaml"}
	case "pyproject.toml":
		return []string{"poetry.lock", "uv.lock"}
	case "pipfile":
		return []string{"Pipfile.lock"}
	case "cargo.toml":
		return []string{"cargo.lock"}
	case "composer.json":
		return []string{"composer.lock"}
	case "gemfile":
		return []string{"gemfile.lock", "Gemfile.lock"}
	case "build.gradle", "build.gradle.kts":
		return []string{"gradle.lockfile"}
	default:
		return nil
	}
}

func dependencyCoverageIncomplete(report DependencyReport) bool {
	if len(report.Limitations) > 0 {
		return true
	}
	for _, revision := range []struct {
		raw   json.RawMessage
		scope string
	}{{report.Head, report.HeadScope}, {report.Base, report.BaseScope}} {
		var snapshot advisorySnapshot
		if json.Unmarshal(revision.raw, &snapshot) != nil || (!snapshot.comparisonComplete() && (revision.scope != "matching_sbom" || !snapshot.ChecksComplete || snapshot.Truncated)) {
			return true
		}
	}
	return false
}

func hasOutstandingAdvisories(reports []DependencyReport) bool {
	for _, report := range reports {
		if report.Counts != nil {
			if report.Counts["introduced"]+report.Counts["pre_existing"]+report.Counts["comparison_incomplete"] > 0 {
				return true
			}
			continue
		}
		var head advisorySnapshot
		if json.Unmarshal(report.Head, &head) == nil && (len(head.Findings) > 0 || head.Truncated) {
			return true
		}
	}
	return false
}

type advisorySnapshot struct {
	ChecksComplete bool   `json:"advisory_checks_complete"`
	ManifestType   string `json:"manifest_type"`
	Source         string `json:"source,omitempty"`
	Graph          struct {
		Basis                string `json:"basis"`
		GoPrunedRequirements bool   `json:"go_pruned_requirements"`
	} `json:"dependency_graph"`
	Complete    bool     `json:"complete"`
	Truncated   bool     `json:"findings_truncated"`
	CheckedAt   string   `json:"checked_at"`
	Limitations []string `json:"limitations"`
	Findings    []struct {
		Component string   `json:"component"`
		Ecosystem string   `json:"ecosystem"`
		Version   string   `json:"version"`
		IDs       []string `json:"advisory_ids"`
		CVEs      []string `json:"cve_ids"`
		Fixed     string   `json:"fixed_version"`
		URL       string   `json:"url"`
	} `json:"findings"`
}

func verifiedManifestAbsence(raw json.RawMessage) bool {
	var snapshot advisorySnapshot
	return json.Unmarshal(raw, &snapshot) == nil && snapshot.Source == "verified_inventory" &&
		snapshot.comparisonComplete() && len(snapshot.Findings) == 0
}

func (s advisorySnapshot) comparisonComplete() bool {
	if s.Truncated || (s.ManifestType == "go.mod" && s.Graph.Basis == "lockfile") {
		return false
	}
	return s.Complete || (s.Graph.Basis == "go_module_requirements" && s.Graph.GoPrunedRequirements && s.ChecksComplete)
}

type DependencyChange struct {
	Component string   `json:"component"`
	Ecosystem string   `json:"ecosystem"`
	Version   string   `json:"version"`
	Severity  string   `json:"severity"`
	IDs       []string `json:"advisory_ids"`
	Fixed     string   `json:"fixed_version,omitempty"`
	URL       string   `json:"url,omitempty"`
	Change    string   `json:"change"`
}
