package main

import (
	"path"
	"slices"
	"strings"
)

// Declaration-only formats need compatible version evidence from the same module.
var dependencyDeclarations = map[string][]string{
	"package.json":   {"package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml"},
	"pyproject.toml": {"poetry.lock", "uv.lock"}, "pipfile": {"pipfile.lock"},
	"cargo.toml": {"cargo.lock"}, "gemfile": {"gemfile.lock", "gems.locked"},
	"composer.json": {"composer.lock"}, "build.gradle": {"gradle.lockfile"}, "build.gradle.kts": {"gradle.lockfile"},
}

func missingDependencyEvidence(file string, manifests []scanManifest) bool {
	names, declared := dependencyDeclarations[strings.ToLower(path.Base(file))]
	if !declared {
		return false
	}
	for _, m := range manifests {
		if path.Dir(file) != path.Dir(m.Path) || m.Checked == nil {
			continue
		}
		name := strings.ToLower(path.Base(m.Path))
		if slices.Contains(names, name) || (m.Complete && m.Transitive && (name == "bom.json" || name == "sbom.json" || strings.HasSuffix(name, ".cdx.json"))) {
			return false
		}
	}
	return true
}

func isBuildManifest(file string) bool {
	base := strings.ToLower(path.Base(file))
	return base == "pom.xml" || base == "directory.packages.props" || strings.HasSuffix(base, ".csproj")
}
