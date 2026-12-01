package main

import (
	"encoding/json"
	"path"
	"regexp"
	"slices"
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

// Unresolved declarations must remain visible even when another module has a
// successful lockfile review. Inventory alone does not resolve version ranges.
func (s *repositoryScan) missingArtifactGaps(revision revisionScan) []gap {
	var gaps []gap
	for _, file := range revision.Files {
		if (s.Path != "" && s.Path != file.Path) || (!s.PRScope.includes(file.Path) && !s.needsNPMDeclaration(file.Path)) {
			continue
		}
		formats := compatibleLocks(file.Path)
		if len(formats) == 0 {
			continue
		}
		checkDeclaration := s.requiresDeclarationCheck(file.Path)
		var effectiveLock *scanFile
		if checkDeclaration && path.Base(file.Path) == "package.json" {
			effectiveLock = revision.effectiveNPMLock(file.Path)
		}
		companionFound := false
		detail := ""
		covered := slices.ContainsFunc(s.Manifests, func(candidate manifestReceipt) bool {
			kind := manifestType(candidate.Path)
			if !slices.Contains(formats, kind) && kind != "cyclonedx-json" {
				return false
			}
			if !checkedCompanion(revision, file.Path, candidate) {
				return false
			}
			companionFound = true
			if !checkDeclaration {
				return true
			}
			if effectiveLock == nil || effectiveLock.Path != candidate.Path {
				return false
			}
			if file.NPMRequirements != "" && effectiveLock.NPMRequirements == file.NPMRequirements {
				return true
			}
			if detail == "" {
				detail = missingNPMComponent(file.NPMNames, candidate)
			}
			return false
		})
		if !covered && companionFound {
			gaps = append(gaps, gap{file.Path, "The companion dependency graph was checked, but its coverage of this declaration at " + revision.SHA + " could not be verified." + detail})
		} else if !covered {
			gaps = append(gaps, gap{file.Path, "No compatible lockfile or module-local CycloneDX SBOM has a complete checked dependency graph at " + revision.SHA + ". Check a matching artifact in this declaration's directory; dependency versions remain unverified."})
		}
	}
	return gaps
}

func checkedCompanion(revision revisionScan, declaration string, candidate manifestReceipt) bool {
	if candidate.SHA != revision.SHA || path.Dir(candidate.Path) != path.Dir(declaration) || !candidate.Complete || !candidate.Transitive || candidate.Truncated {
		return false
	}
	return slices.ContainsFunc(revision.Files, func(entry scanFile) bool {
		return entry.Path == candidate.Path && entry.BlobSHA == candidate.Blob && regularFile(entry.Mode) && entry.Disposition == "reviewed"
	})
}

const goRequirementsScope = "go_module_requirements"
const matchingSBOMScope = "matching_sbom"

type graphDescription struct {
	Basis                string `json:"basis"`
	GoPrunedRequirements bool   `json:"go_pruned_requirements"`
	MavenProject         struct {
		GroupID    string `json:"group_id"`
		ArtifactID string `json:"artifact_id"`
		Version    string `json:"version"`
	} `json:"maven_project"`
}

func (m manifestReceipt) graphDescription() graphDescription {
	var graph graphDescription
	if json.Unmarshal(m.Graph, &graph) != nil {
		return graphDescription{}
	}
	return graph
}

func (m manifestReceipt) legacyGoGraph() bool {
	return manifestType(m.Path) == "go.mod" && m.graphDescription().Basis == "lockfile"
}

func (m manifestReceipt) coversGoRequirements() bool {
	if manifestType(m.Path) != "go.mod" || !m.ChecksComplete || m.Truncated || len(m.Skipped) != 0 {
		return false
	}
	graph := m.graphDescription()
	return graph.Basis == goRequirementsScope && graph.GoPrunedRequirements
}

func (s *repositoryScan) manifestScope(m manifestReceipt) string {
	if m.coversGoRequirements() {
		return goRequirementsScope
	}
	if manifestType(m.Path) != "pom.xml" {
		return ""
	}
	project := m.graphDescription().MavenProject
	if project.GroupID == "" || project.ArtifactID == "" || project.Version == "" {
		return ""
	}
	for _, revision := range s.Revisions {
		if revision.SHA != m.SHA {
			continue
		}
		for _, candidate := range s.Manifests {
			if manifestType(candidate.Path) == "cyclonedx-json" && checkedCompanion(revision, m.Path, candidate) {
				graph := candidate.graphDescription()
				if graph.Basis == "sbom_relationships" && graph.MavenProject == project {
					return matchingSBOMScope
				}
			}
		}
	}
	return ""
}

func (s *repositoryScan) hasCoveredArtifact(sha, file string, scopes map[string]string) bool {
	if scopes[receiptKey(sha, file)] == "" {
		return false
	}
	return slices.ContainsFunc(s.Manifests, func(m manifestReceipt) bool {
		return m.SHA == sha && m.Path == file && m.ChecksComplete && len(m.Skipped) == 0 &&
			!m.Truncated && !m.CheckedComponentsTruncated
	})
}

// Compare reported matches first. A missing row in a displayed findings list
// cannot prove that an advisory is absent from the checked version.
func compareComponent(f advisoryFinding, other *manifestReceipt) string {
	if other == nil {
		return "comparison_incomplete"
	}
	if other.provenAbsent {
		return "absent"
	}
	ids := append(slices.Clone(f.IDs), f.CVEs...)
	if slices.ContainsFunc(other.Findings, func(candidate advisoryFinding) bool {
		return candidate.Component == f.Component && candidate.Ecosystem == f.Ecosystem &&
			slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(candidate.IDs, id) || slices.Contains(candidate.CVEs, id) })
	}) {
		return "pre_existing"
	}
	if other.legacyGoGraph() || len(ids) == 0 {
		return "comparison_incomplete"
	}
	queried, detailsIncomplete := false, false
	for _, check := range other.CheckedComponents {
		if check.Component != f.Component || check.Ecosystem != f.Ecosystem {
			continue
		}
		if slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(check.AdvisoryIDs, id) }) {
			return "pre_existing"
		}
		queried = true
		detailsIncomplete = detailsIncomplete || check.DetailsIncomplete
	}
	if other.CheckedComponentsTruncated || other.Truncated || detailsIncomplete {
		return "comparison_incomplete"
	}
	// A clean query for one version says nothing about a skipped copy of the
	// same package. Keep positive matches above, but require evidence for absence.
	for _, skipped := range other.Skipped {
		if sameSkippedPackage(f, skipped["name"]) {
			return "comparison_incomplete"
		}
	}
	if queried || (other.ComponentInventoryComplete && other.CheckedComponents != nil) {
		return "absent"
	}
	return "comparison_incomplete"
}

var pythonNameSeparators = regexp.MustCompile(`[-_.]+`)

func sameSkippedPackage(f advisoryFinding, name string) bool {
	switch f.Ecosystem {
	case "PyPI":
		return pythonNameSeparators.ReplaceAllString(strings.ToLower(name), "-") == f.Component
	case "NuGet", "Packagist":
		return strings.EqualFold(name, f.Component)
	default:
		return name == f.Component
	}
}

func regularFile(mode string) bool { return mode == "100644" || mode == "100755" }
