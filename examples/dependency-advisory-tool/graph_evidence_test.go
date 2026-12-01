package main

import (
	"strings"
	"testing"
)

func TestGraphEvidenceDistinguishesDeclaredFromResolved(t *testing.T) {
	declared := describeGraph(manifestTypePOM, "pom", manifestParse{})
	resolved := describeGraph(manifestTypeCycloneDX, "sbom", manifestParse{Resolved: true, Components: []component{{}}})
	if declared.Resolved || declared.RequiredArtifact == "" || declared.Basis != "declared_dependencies" || len(declared.ContentSHA256) != 64 {
		t.Fatal("declared manifest claims resolved graph")
	}
	if !resolved.Resolved || resolved.RequiredArtifact != "" || resolved.Basis != "sbom_relationships" || resolved.Components != 1 || strings.EqualFold(declared.ContentSHA256, resolved.ContentSHA256) {
		t.Fatal("graph provenance lost")
	}
}

func TestGoCoverageUsesGoDirectiveForPruning(t *testing.T) {
	for _, v := range []string{"1.16", "1.17", "1.27.2"} {
		text := "module example.com/test\n\ngo " + v + "\ntoolchain go1.27.2\n"
		parsed, err := parseGoModManifest(text, parseOptions{IncludeIndirect: true})
		if err != nil {
			t.Fatal(err)
		}
		graph := describeGraph(manifestTypeGoMod, text, parsed)
		if graph.Resolved || graph.Basis != "go_module_requirements" || graph.GoPrunedRequirements != (v != "1.16") {
			t.Fatalf("incorrect graph scope at Go %s: %+v", v, graph)
		}
	}
}
