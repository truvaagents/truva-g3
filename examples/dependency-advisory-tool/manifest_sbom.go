package main

import (
	"encoding/json"
	"net/url"
	"strings"
)

const manifestTypeCycloneDX = "cyclonedx-json"

var sbomEcosystems = map[string]string{
	"golang": ecosystemGo, "npm": ecosystemNPM, "pypi": ecosystemPyPI,
	"maven": ecosystemMaven, "nuget": ecosystemNuGet, "cargo": ecosystemCrates,
	"composer": ecosystemPackagist, "gem": ecosystemRubyGems,
}

type sbomComponent struct {
	Ref        string          `json:"bom-ref"`
	Group      string          `json:"group"`
	Name       string          `json:"name"`
	Version    string          `json:"version"`
	PURL       string          `json:"purl"`
	Components []sbomComponent `json:"components"`
}

type sbomDependency struct {
	Ref       string   `json:"ref"`
	DependsOn []string `json:"dependsOn"`
}

type sbomComposition struct {
	Aggregate    string   `json:"aggregate"`
	Dependencies []string `json:"dependencies"`
}

// Composition references do not cascade. Check the evidence for each reachable
// relationship, including an explicit graph entry for each dependency-free leaf.
func completeDependencyGraph(root string, components map[string]bool, nodes []sbomDependency, compositions []sbomComposition) bool {
	if root == "" {
		return false
	}
	graph := make(map[string][]string, len(nodes))
	for _, node := range nodes {
		if _, exists := graph[node.Ref]; exists || node.Ref == "" {
			return false
		}
		graph[node.Ref] = node.DependsOn
	}
	complete := make(map[string]bool)
	for _, c := range compositions {
		for _, ref := range c.Dependencies {
			prior, seen := complete[ref]
			complete[ref] = c.Aggregate == "complete" && (!seen || prior)
		}
	}
	visited := make(map[string]bool)
	queue := []string{root}
	for len(queue) > 0 {
		ref := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if visited[ref] {
			continue
		}
		visited[ref] = true
		deps, exists := graph[ref]
		if !exists || !complete[ref] || (ref != root && !components[ref]) {
			return false
		}
		queue = append(queue, deps...)
	}
	return len(visited) == len(components)+1 && len(visited) == len(graph)
}

func (t *advisoryTool) parseCycloneDX(text string) (manifestParse, error) {
	var document struct {
		Format       string            `json:"bomFormat"`
		Version      string            `json:"specVersion"`
		Components   []sbomComponent   `json:"components"`
		Dependencies []sbomDependency  `json:"dependencies"`
		Compositions []sbomComposition `json:"compositions"`
		Metadata     struct {
			Component sbomComponent `json:"component"`
		} `json:"metadata"`
	}
	if json.Unmarshal([]byte(text), &document) != nil || document.Format != "CycloneDX" ||
		(document.Version != "1.4" && document.Version != "1.5" && document.Version != "1.6") ||
		document.Components == nil {
		return manifestParse{}, manifestError(manifestTypeCycloneDX, "must be CycloneDX JSON 1.4, 1.5 or 1.6 with a components list")
	}
	result := manifestParse{Ecosystem: "mixed"}
	root := document.Metadata.Component
	if root.PURL != "" {
		if component, reason := t.sbomPackage(root); reason == "" && component.Ecosystem == ecosystemMaven {
			group, artifact, _ := strings.Cut(component.Name, ":")
			if (root.Group == "" || root.Group == group) && (root.Name == "" || root.Name == artifact) {
				result.MavenProject = mavenIdentity(group, artifact, component.Version)
			}
		}
	} else {
		result.MavenProject = mavenIdentity(root.Group, root.Name, root.Version)
	}
	refs := make(map[string]bool)
	unique := true

	todo := document.Components
	seen := make(map[string]bool)
	count := 0
	for len(todo) > 0 {
		item := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		count++
		if item.Ref == "" || item.Ref == document.Metadata.Component.Ref || refs[item.Ref] {
			unique = false
		}
		refs[item.Ref] = true
		if count+len(todo)+len(item.Components) > t.config.Limits.Components {
			return manifestParse{}, manifestError(manifestTypeCycloneDX, "exceeds the configured component limit")
		}
		todo = append(todo, item.Components...)
		c, reason := t.sbomPackage(item)
		if reason != "" {
			result.Skipped = append(result.Skipped, skippedComponent{Name: bounded(item.Name), Version: bounded(item.Version), Reason: reason})
			continue
		}
		key := c.Ecosystem + "\x00" + c.Name + "\x00" + c.Version
		if !seen[key] {
			result.Components = append(result.Components, c)
			seen[key] = true
		}
	}
	result.Resolved = unique && completeDependencyGraph(document.Metadata.Component.Ref, refs, document.Dependencies, document.Compositions)
	if !result.Resolved {
		result.Limitations = append(result.Limitations, "The SBOM does not establish complete dependency relationships throughout the root dependency graph.")
	}
	return result, nil
}

func (t *advisoryTool) sbomPackage(item sbomComponent) (component, string) {
	// Only accept canonical unqualified PURLs. A qualifier can change the source registry.
	raw, ok := strings.CutPrefix(item.PURL, "pkg:")
	if !ok || strings.ContainsAny(raw, "?#") {
		return component{}, reasonNotRegistry
	}
	kind, ref, ok := strings.Cut(raw, "/")
	i := strings.LastIndexByte(ref, '@')
	ecosystem := sbomEcosystems[kind]
	if !ok || i < 1 || ecosystem == "" {
		return component{}, reasonNotRegistry
	}
	name, nameErr := url.PathUnescape(ref[:i])
	version, versionErr := url.PathUnescape(ref[i+1:])
	if nameErr != nil || versionErr != nil || (item.Version != "" && item.Version != version) {
		return component{}, reasonUncheckableVersion
	}
	if ecosystem == ecosystemMaven {
		group, artifact, ok := strings.Cut(name, "/")
		if !ok {
			return component{}, reasonInvalidName
		}
		name = group + ":" + artifact
	}
	pkg := packageRef{Name: name, Version: version}
	var c component
	var private bool
	var problem *operationError
	if ecosystem == ecosystemGo {
		c, private, problem = t.goPackage(pkg, "component")
	} else {
		rules, _ := rulesFor(ecosystem)
		c, private, problem = t.registryPackage(rules, pkg, "component")
	}
	if private {
		return component{}, reasonPrivatePackage
	}
	if problem != nil {
		return component{}, reasonUncheckableVersion
	}
	return c, ""
}
