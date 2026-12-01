package main

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
)

// A complete graph is a statement about the supplied artifact, not proof of
// what production deploys. The digest lets callers bind that statement to the
// exact repository read without trusting a model's paraphrase of the manifest.
type graphEvidence struct {
	Basis                string                `json:"basis"`
	ContentSHA256        string                `json:"content_sha256"`
	Resolved             bool                  `json:"resolved"`
	Components           int                   `json:"components"`
	Unresolved           int                   `json:"unresolved"`
	RequiredArtifact     string                `json:"required_artifact,omitempty"`
	GoPrunedRequirements bool                  `json:"go_pruned_requirements,omitempty"`
	MavenProject         *mavenProjectIdentity `json:"maven_project,omitempty"`
}

type mavenProjectIdentity struct {
	GroupID    string `json:"group_id"`
	ArtifactID string `json:"artifact_id"`
	Version    string `json:"version"`
}

func mavenIdentity(group, artifact, release string) *mavenProjectIdentity {
	if !mavenSegment.MatchString(group) || !mavenSegment.MatchString(artifact) || !mavenSegment.MatchString(release) {
		return nil
	}
	return &mavenProjectIdentity{GroupID: group, ArtifactID: artifact, Version: release}
}

func describeGraph(kind string, text string, parsed manifestParse) graphEvidence {
	digest := sha256.Sum256([]byte(text))
	evidence := graphEvidence{Basis: "lockfile", ContentSHA256: hex.EncodeToString(digest[:]), Resolved: parsed.Resolved, Components: len(parsed.Components), Unresolved: len(parsed.Skipped)}
	if kind == manifestTypeCycloneDX {
		evidence.Basis = "sbom_relationships"
	} else if kind == manifestTypeGoMod {
		evidence.Basis = "go_module_requirements"
		evidence.GoPrunedRequirements = parsed.Info.GoPrunedRequirements
	} else if slices.Contains([]string{manifestTypePOM, manifestTypeCatalog, manifestTypeCsproj, manifestTypeRequirements}, kind) {
		evidence.Basis = "declared_dependencies"
	}
	evidence.MavenProject = parsed.MavenProject
	if !parsed.Resolved && !evidence.GoPrunedRequirements {
		evidence.RequiredArtifact = "A resolved lockfile or CycloneDX SBOM with complete root dependency relationships for the same module, revision and build configuration."
	}
	return evidence
}
