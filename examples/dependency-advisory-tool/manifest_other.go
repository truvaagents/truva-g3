package main

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Rust (Cargo.lock), PHP (composer.lock) and Ruby (Gemfile.lock).

type cargoLockFile struct {
	// Version is the lock format number Cargo has written since format 2.
	Version *int64 `toml:"version"`
	Package []struct {
		Name         string   `toml:"name"`
		Version      string   `toml:"version"`
		Source       string   `toml:"source"`
		Dependencies []string `toml:"dependencies"`
	} `toml:"package"`
}

// The public registry appears under its git index or its sparse index.
var cargoPublicRegistries = []string{
	"registry+https://github.com/rust-lang/crates.io-index",
	"sparse+https://index.crates.io/",
}

func parseCargoLock(text string, options parseOptions) (manifestParse, error) {
	var lock cargoLockFile
	if err := decodeTOML(text, &lock); err != nil {
		return manifestParse{}, manifestError(manifestTypeCargoLock, "is not valid TOML with a package list")
	}
	// An empty result would read as "nothing to worry about", so a file that
	// is not a lockfile is refused instead.
	if lock.Version == nil && len(lock.Package) == 0 {
		return manifestParse{}, manifestError(manifestTypeCargoLock, "has neither a version nor package entries; a Cargo.toml is not a lockfile")
	}
	// A package without a source is the project or a workspace member; what
	// it depends on is the set of direct dependencies. A dependency is written
	// "name", or "name version" when several versions are locked.
	declared := map[string]bool{}
	directKnown := false
	for _, entry := range lock.Package {
		if entry.Source != "" {
			continue
		}
		directKnown = true
		for _, dependency := range entry.Dependencies {
			fields := strings.Fields(dependency)
			switch len(fields) {
			case 0:
			case 1:
				declared[fields[0]] = true
			default:
				declared[fields[0]+" "+fields[1]] = true
			}
		}
	}
	c := newCollector(ecosystemCrates, options)
	for _, entry := range lock.Package {
		if entry.Source == "" {
			continue
		}
		public := false
		for _, registry := range cargoPublicRegistries {
			public = public || strings.HasPrefix(entry.Source, registry)
		}
		switch {
		case strings.HasPrefix(entry.Source, "git+"):
			c.skip(entry.Name, entry.Version, reasonNotRegistry)
		case !public:
			c.skip(entry.Name, entry.Version, reasonOtherRegistry)
		case entry.Version == "":
			c.skip(entry.Name, "", reasonNoVersion)
		default:
			var direct *bool
			if directKnown {
				direct = boolPtr(declared[entry.Name] || declared[entry.Name+" "+entry.Version])
			}
			c.add(entry.Name, entry.Version, direct)
		}
	}
	return c.result(true), nil
}

type composerPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Dist    struct {
		Type string `json:"type"`
	} `json:"dist"`
}

type composerLockFile struct {
	Packages    *[]composerPackage `json:"packages"`
	PackagesDev []composerPackage  `json:"packages-dev"`
}

func parseComposerLock(text string, options parseOptions) (manifestParse, error) {
	var lock composerLockFile
	if err := json.Unmarshal([]byte(text), &lock); err != nil {
		return manifestParse{}, manifestError(manifestTypeComposerLock, "is not valid JSON")
	}
	if lock.Packages == nil {
		return manifestParse{}, manifestError(manifestTypeComposerLock, "has no packages section; a composer.json is not a lockfile")
	}
	c := newCollector(ecosystemPackagist, options)
	for _, entry := range append(append([]composerPackage{}, *lock.Packages...), lock.PackagesDev...) {
		lowered := strings.ToLower(entry.Version)
		switch {
		case entry.Dist.Type == "path":
			// a package from a path in the repository
		case entry.Version == "":
			c.skip(entry.Name, "", reasonNoVersion)
		case strings.HasPrefix(lowered, "dev-") || strings.HasSuffix(lowered, "-dev"):
			c.skip(entry.Name, entry.Version, reasonDevelopmentBranch)
		default:
			// Which packages the project requires is recorded in composer.json.
			c.add(entry.Name, entry.Version, nil)
		}
	}
	return c.result(true), nil
}

// gemSpecPattern matches a locked gem line: "name (1.2.3)".
var gemSpecPattern = regexp.MustCompile(`^(\S+) \(([^)]+)\)$`)

func parseGemfileLock(text string, options parseOptions) (manifestParse, error) {
	type lockedGem struct{ name, version string }
	var gems []lockedGem
	c := newCollector(ecosystemRubyGems, options)
	declared := map[string]bool{}
	section, inSpecs := "", false
	known, sawDependencies := false, false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			section, inSpecs = trimmed, false
			switch section {
			case "GEM", "GIT", "PATH", "PLATFORMS", "DEPENDENCIES", "BUNDLED WITH":
				known = true
			}
			sawDependencies = sawDependencies || section == "DEPENDENCIES"
			continue
		}
		switch section {
		case "GEM", "GIT", "PATH":
			if indent == 2 {
				inSpecs = trimmed == "specs:"
				continue
			}
			// Locked gems are indented four spaces; their own requirements six.
			if !inSpecs || indent != 4 {
				continue
			}
			match := gemSpecPattern.FindStringSubmatch(trimmed)
			if match == nil {
				continue
			}
			// A platform-specific build is written "1.15.4-x86_64-linux".
			version, _, _ := strings.Cut(match[2], "-")
			switch section {
			case "GEM":
				gems = append(gems, lockedGem{match[1], version})
			case "GIT":
				c.skip(match[1], version, reasonNotRegistry)
			}
			// PATH gems are the project's own.
		case "DEPENDENCIES":
			if indent == 2 {
				name, _, _ := strings.Cut(trimmed, " ")
				declared[strings.TrimSuffix(name, "!")] = true
			}
		}
	}
	if !known {
		return manifestParse{}, manifestError(manifestTypeGemfileLock, "has none of the sections a Bundler lockfile carries")
	}
	for _, gem := range gems {
		var direct *bool
		if sawDependencies {
			direct = boolPtr(declared[gem.name])
		}
		c.add(gem.name, gem.version, direct)
	}
	return c.result(true), nil
}
