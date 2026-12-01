package main

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

func TestResolveMavenInheritedAndImportedVersions(t *testing.T) {
	const pom = `<project><parent><groupId>sample</groupId><artifactId>parent</artifactId><version>1</version></parent>
		<artifactId>app</artifactId><properties><lib.version>3.5</lib.version></properties><dependencies>
		<dependency><groupId>sample</groupId><artifactId>lib</artifactId></dependency>
		<dependency><groupId>sample</groupId><artifactId>from-bom</artifactId></dependency>
		</dependencies></project>`
	documents := map[string]string{
		"sample:parent:1": `<project><groupId>sample</groupId><artifactId>parent</artifactId><version>1</version>
			<properties><lib.version>2.4</lib.version></properties>
			<dependencyManagement><dependencies>
			<dependency><groupId>sample</groupId><artifactId>lib</artifactId><version>${lib.version}</version></dependency>
			<dependency><groupId>sample</groupId><artifactId>platform</artifactId><version>7</version><type>pom</type><scope>import</scope></dependency>
			</dependencies></dependencyManagement></project>`,
		"sample:platform:7": `<project><groupId>sample</groupId><artifactId>platform</artifactId><version>7</version>
			<dependencyManagement><dependencies><dependency><groupId>sample</groupId><artifactId>from-bom</artifactId><version>9</version></dependency>
			</dependencies></dependencyManagement></project>`,
	}
	result, err := resolveMaven(t.Context(), pom, parseOptions{IncludeIndirect: true}, func(_ context.Context, c mavenCoordinates) (string, error) {
		if text, ok := documents[c.key()]; ok {
			return text, nil
		}
		return "", fmt.Errorf("unexpected request %s", c.key())
	})
	if err != nil || result.Resolved || len(result.Skipped) != 0 || len(result.Components) != 2 {
		t.Fatalf("unexpected Maven resolution: %+v, %v", result, err)
	}
	if want := (mavenProjectIdentity{GroupID: "sample", ArtifactID: "app", Version: "1"}); result.MavenProject == nil || *result.MavenProject != want {
		t.Fatalf("missing effective Maven root: %+v", result.MavenProject)
	}
	if result.VersionSources["sample:lib:3.5"] != "dependency management in sample:parent:1" ||
		result.VersionSources["sample:from-bom:9"] != "dependency management in sample:platform:7" {
		t.Fatalf("incorrect Maven origins: %v", result.VersionSources)
	}
	for _, wanted := range []packageRef{{Name: "sample:lib", Version: "3.5"}, {Name: "sample:from-bom", Version: "9"}} {
		if !slices.ContainsFunc(result.Components, func(component component) bool {
			return component.Name == wanted.Name && component.Version == wanted.Version
		}) {
			t.Errorf("missing %v in %+v", wanted, result.Components)
		}
	}
}

func TestCycloneDXCoverageAndSkippedComponents(t *testing.T) {
	const sbom = `{"bomFormat":"CycloneDX","specVersion":"1.6","components":[
	    {"name":"log4j-core","version":"2.14.1","purl":"pkg:maven/org.apache.logging.log4j/log4j-core@2.14.1"},
	    {"name":"unresolved","version":"0.1.0"}
	]}`
	tool := newAdvisoryTool(toolConfig{Limits: defaultLimits()}, nil)
	result, err := tool.parseCycloneDX(sbom)
	if err != nil || result.Resolved || len(result.Components) != 1 || len(result.Skipped) != 1 ||
		result.Components[0].Name != "org.apache.logging.log4j:log4j-core" {
		t.Fatalf("unexpected CycloneDX result: %+v, %v", result, err)
	}
}

func TestGraphCompletenessRequiresDependencyAttestation(t *testing.T) {
	components := map[string]bool{"library": true}
	nodes := []sbomDependency{{"root", []string{"library"}}, {"library", nil}}
	all := sbomComposition{"complete", []string{"root", "library"}}
	for _, tc := range []struct {
		name         string
		nodes        []sbomDependency
		declarations []sbomComposition
		want         bool
	}{
		{"complete", nodes, []sbomComposition{all}, true},
		{"assemblies only", nodes, []sbomComposition{{"complete", nil}}, false},
		{"no graph", nil, []sbomComposition{all}, false},
		{"unattested leaf", nodes, []sbomComposition{{"complete", []string{"root"}}}, false},
		{"missing leaf node", nodes[:1], []sbomComposition{all}, false},
		{"conflict", nodes, []sbomComposition{all, {"incomplete", []string{"library"}}}, false},
		{"disconnected", []sbomDependency{{"root", nil}, {"library", nil}}, []sbomComposition{all}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := completeDependencyGraph("root", components, tc.nodes, tc.declarations); got != tc.want {
				t.Fatalf("complete=%v", got)
			}
		})
	}
}

func TestCycloneDXReportsMavenRootBoundToGraph(t *testing.T) {
	const sbom = `{"bomFormat":"CycloneDX","specVersion":"1.6",
		"metadata":{"component":{"bom-ref":"root","purl":"pkg:maven/example/app@1.0-SNAPSHOT"}},
		"components":[],"dependencies":[{"ref":"root","dependsOn":[]}],
		"compositions":[{"aggregate":"complete","dependencies":["root"]}]}`
	tool := newAdvisoryTool(toolConfig{Limits: defaultLimits()}, nil)
	result, err := tool.parseCycloneDX(sbom)
	want := mavenProjectIdentity{GroupID: "example", ArtifactID: "app", Version: "1.0-SNAPSHOT"}
	if err != nil || !result.Resolved || result.MavenProject == nil || *result.MavenProject != want {
		t.Fatalf("incorrect SBOM graph/root: %+v %v", result, err)
	}
}
