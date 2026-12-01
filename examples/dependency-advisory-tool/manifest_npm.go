package main

import (
	"encoding/json"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// JavaScript lockfiles: npm (package-lock.json), Yarn (yarn.lock, both the
// classic and the YAML format) and pnpm (pnpm-lock.yaml).

const nodeModules = "node_modules/"

type npmLockFile struct {
	Packages     map[string]npmLockPackage    `json:"packages"`
	Dependencies map[string]npmLockDependency `json:"dependencies"`
}

// npmLockPackage is one entry of the "packages" map used since npm 7.
type npmLockPackage struct {
	Name                 string            `json:"name"`
	Version              string            `json:"version"`
	Resolved             string            `json:"resolved"`
	Link                 bool              `json:"link"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
}

// npmLockDependency is one entry of the nested "dependencies" tree of npm 5–6.
type npmLockDependency struct {
	Version      string                       `json:"version"`
	Dependencies map[string]npmLockDependency `json:"dependencies"`
}

// maxNPMTreeDepth bounds recursion through a nested dependency tree.
const maxNPMTreeDepth = 64

func parseNPMLock(text string, options parseOptions) (manifestParse, error) {
	var lock npmLockFile
	if err := json.Unmarshal([]byte(text), &lock); err != nil {
		if json.Valid([]byte(text)) {
			return manifestParse{}, manifestError(manifestTypeNPMLock, "does not have the structure of an npm lockfile; a package.json is not a lockfile")
		}
		return manifestParse{}, manifestError(manifestTypeNPMLock, "is not valid JSON")
	}
	if lock.Packages == nil && lock.Dependencies == nil {
		return manifestParse{}, manifestError(manifestTypeNPMLock, "has neither a packages nor a dependencies section; a package.json is not a lockfile")
	}
	c := newCollector(ecosystemNPM, options)
	if lock.Packages == nil {
		// The nested tree does not record which entries the project declares.
		walkNPMTree(c, lock.Dependencies, 0)
		return c.result(true), nil
	}

	// The root entry "" and workspace entries are the project's own packages;
	// what they declare is the set of direct dependencies.
	declared := map[string]map[string]bool{}
	hoisted := map[string]bool{}
	for key, entry := range lock.Packages {
		if strings.Contains(key, nodeModules) {
			continue
		}
		names := map[string]bool{}
		for _, group := range []map[string]string{entry.Dependencies, entry.DevDependencies, entry.OptionalDependencies} {
			for name := range group {
				names[name] = true
				// A workspace uses the root copy unless it has one of its own.
				if _, own := lock.Packages[key+"/"+nodeModules+name]; key != "" && !own {
					hoisted[name] = true
				}
			}
		}
		declared[key] = names
	}
	for _, key := range sortedMapKeys(lock.Packages) {
		at := strings.LastIndex(key, nodeModules)
		if at < 0 {
			continue
		}
		entry := lock.Packages[key]
		if entry.Link {
			continue // a symlink to a workspace package, listed under its own path
		}
		installedAs := key[at+len(nodeModules):]
		name := entry.Name
		if name == "" {
			name = installedAs
		}
		// Only an entry installed at the top of the root or of a workspace can
		// be a direct dependency; hoisting puts workspace dependencies at the root.
		owner := strings.TrimSuffix(key[:at], "/")
		direct := false
		if !strings.Contains(owner, nodeModules) {
			direct = declared[owner][installedAs] || (owner == "" && hoisted[installedAs])
		}
		switch {
		case isLocalSource(entry.Resolved):
			// a package from a path in the repository
		case entry.Version == "":
			c.skip(name, "", reasonNoVersion)
		case entry.Resolved != "" && !strings.HasPrefix(entry.Resolved, "https://") && !strings.HasPrefix(entry.Resolved, "http://"):
			c.skip(name, entry.Version, reasonNotRegistry)
		default:
			c.add(name, entry.Version, boolPtr(direct))
		}
	}
	return c.result(true), nil
}

func walkNPMTree(c *collector, dependencies map[string]npmLockDependency, depth int) {
	for _, name := range sortedMapKeys(dependencies) {
		entry := dependencies[name]
		version := entry.Version
		// An alias is written "npm:real-name@1.2.3".
		if target, ok := strings.CutPrefix(version, "npm:"); ok {
			if realName, realVersion := splitNPMSpec(target); realVersion != "" {
				name, version = realName, realVersion
			}
		}
		switch {
		case isLocalSource(version):
			// a package from a path in the repository
		case version == "":
			c.skip(name, "", reasonNoVersion)
		case strings.ContainsAny(version, ":/"):
			c.skip(name, version, reasonNotRegistry)
		default:
			c.add(name, version, nil)
		}
		switch {
		case depth < maxNPMTreeDepth:
			walkNPMTree(c, entry.Dependencies, depth+1)
		case len(entry.Dependencies) > 0:
			c.skip(name, version, reasonTooDeep)
		}
	}
}

// splitNPMSpec splits "name@rest" at the first "@" that is not the scope marker.
func splitNPMSpec(spec string) (name, rest string) {
	if len(spec) < 2 {
		return spec, ""
	}
	at := strings.IndexByte(spec[1:], '@')
	if at < 0 {
		return spec, ""
	}
	return spec[:at+1], spec[at+2:]
}

func parseYarnLock(text string, options parseOptions) (manifestParse, error) {
	c := newCollector(ecosystemNPM, options)
	var err error
	if strings.Contains(text, "\n__metadata:") || strings.HasPrefix(text, "__metadata:") {
		err = parseYarnBerry(c, text)
	} else {
		err = parseYarnClassic(c, text)
	}
	if err != nil {
		return manifestParse{}, err
	}
	// Neither Yarn format records which entries the project declares.
	return c.result(true), nil
}

// parseYarnClassic reads the Yarn 1 format: unindented headers listing the
// requested ranges, each followed by indented fields.
func parseYarnClassic(c *collector, text string) error {
	marked := strings.Contains(text, "# yarn lockfile v1")
	var specs []string
	version, open, blocks := "", false, 0
	flush := func() {
		if !open {
			return
		}
		blocks++
		name, requested := splitNPMSpec(specs[0])
		if target, ok := strings.CutPrefix(requested, "npm:"); ok {
			// An alias: "alias@npm:real-name@^1.0.0", or without a range.
			name, requested = splitNPMSpec(target)
		}
		switch {
		case isLocalSource(requested):
			// a package from a path in the repository
		case strings.ContainsAny(requested, ":/"):
			c.skip(name, version, reasonNotRegistry)
		case version == "":
			c.skip(name, "", reasonNoVersion)
		default:
			c.add(name, version, nil)
		}
		open = false
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			flush()
			header, ok := strings.CutSuffix(line, ":")
			if !ok {
				return manifestError(manifestTypeYarnLock, "has a line that is neither an entry header nor a field")
			}
			specs = specs[:0]
			for _, spec := range strings.Split(header, ",") {
				if spec = strings.Trim(strings.TrimSpace(spec), `"`); spec != "" {
					specs = append(specs, spec)
				}
			}
			if len(specs) == 0 {
				return manifestError(manifestTypeYarnLock, "has an entry header without a package")
			}
			version, open = "", true
			continue
		}
		// Only the entry's own field: a dependency named "version" is indented deeper.
		if value, ok := strings.CutPrefix(line, "  version "); ok && open {
			version = strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	flush()
	if blocks == 0 && !marked {
		return manifestError(manifestTypeYarnLock, "has no package entries and no Yarn lockfile header")
	}
	return nil
}

// YAML lockfiles are read as a node tree and walked by hand. Decoding them
// into Go values would run yaml.v3's duplicate-key check, which takes
// quadratic time and memory in the size of a mapping: a 128 KB file of
// repeated keys allocated over 900 MB. The node tree is built in linear time.

// yamlRoot parses text and returns its top-level mapping.
func yamlRoot(text string) (*yaml.Node, bool) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil {
		return nil, false
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 {
		return nil, false
	}
	root := yamlValue(document.Content[0])
	return root, root != nil && root.Kind == yaml.MappingNode
}

// yamlValue follows an alias to the node it names.
func yamlValue(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

// yamlEach calls visit for every key of a mapping, in document order. It
// does nothing when node is not a mapping.
func yamlEach(node *yaml.Node, visit func(key string, value *yaml.Node)) {
	node = yamlValue(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		visit(node.Content[i].Value, yamlValue(node.Content[i+1]))
	}
}

// yamlChild returns the value of the first occurrence of key in a mapping.
func yamlChild(node *yaml.Node, key string) *yaml.Node {
	node = yamlValue(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return yamlValue(node.Content[i+1])
		}
	}
	return nil
}

// yamlText returns a scalar's text, or "" for anything else.
func yamlText(node *yaml.Node) string {
	if node = yamlValue(node); node != nil && node.Kind == yaml.ScalarNode {
		return node.Value
	}
	return ""
}

// parseYarnBerry reads the YAML format of Yarn 2 and later. The resolution
// field names the package and where it comes from: "name@npm:1.2.3".
func parseYarnBerry(c *collector, text string) error {
	root, ok := yamlRoot(text)
	if !ok {
		return manifestError(manifestTypeYarnLock, "is not a valid YAML mapping")
	}
	yamlEach(root, func(key string, entry *yaml.Node) {
		if key == "__metadata" {
			return
		}
		resolution := yamlText(yamlChild(entry, "resolution"))
		recorded := yamlText(yamlChild(entry, "version"))
		name, source := splitNPMSpec(resolution)
		version, fromRegistry := strings.CutPrefix(source, "npm:")
		// A package from another registry carries its location after "::".
		version, _, _ = strings.Cut(version, "::")
		switch {
		case resolution == "":
			described, _ := splitNPMSpec(key)
			c.skip(described, recorded, reasonNoVersion)
		case fromRegistry:
			c.add(name, version, nil)
		case isLocalSource(source), strings.HasPrefix(source, "patch:"):
			// The project's own packages, and patched copies whose unpatched
			// package is listed as its own entry.
		default:
			c.skip(name, recorded, reasonNotRegistry)
		}
	})
	return nil
}

// pnpmDependencyGroups are the mappings that list what an importer declares.
var pnpmDependencyGroups = []string{"dependencies", "devDependencies", "optionalDependencies"}

func parsePNPMLock(text string, options parseOptions) (manifestParse, error) {
	root, ok := yamlRoot(text)
	if !ok {
		return manifestParse{}, manifestError(manifestTypePNPMLock, "is not a valid YAML mapping")
	}
	format, err := strconv.ParseFloat(yamlText(yamlChild(root, "lockfileVersion")), 64)
	if err != nil || format < 1 {
		return manifestParse{}, manifestError(manifestTypePNPMLock, "has no readable lockfileVersion")
	}
	// Before version 6 a package key is "/name/1.2.3"; from version 6 it is
	// "name@1.2.3" (with a leading slash in version 6).
	slashKeys := format < 6

	// A lockfile of a single project without workspaces lists its
	// dependencies at the top level instead of under importers.
	importers := []*yaml.Node{root}
	yamlEach(yamlChild(root, "importers"), func(_ string, importer *yaml.Node) {
		importers = append(importers, importer)
	})
	declared := map[string]bool{}
	directKnown := false
	for _, importer := range importers {
		for _, group := range pnpmDependencyGroups {
			yamlEach(yamlChild(importer, group), func(name string, dependency *yaml.Node) {
				directKnown = true
				// A plain string before lockfile version 6, a mapping with
				// specifier and version from version 6 on.
				resolved := yamlText(dependency)
				if resolved == "" {
					resolved = yamlText(yamlChild(dependency, "version"))
				}
				version := pnpmVersion(resolved, slashKeys)
				// An alias resolves to another package's key.
				if strings.Contains(version, "@") || strings.HasPrefix(version, "/") {
					name, version = pnpmPackageKey(resolved, slashKeys)
				}
				declared[name+"@"+version] = true
			})
		}
	}

	c := newCollector(ecosystemNPM, options)
	yamlEach(yamlChild(root, "packages"), func(key string, entry *yaml.Node) {
		name, version := pnpmPackageKey(key, slashKeys)
		resolution := yamlChild(entry, "resolution")
		// Before lockfile version 9 a registry package key starts with a slash;
		// git and tarball packages are keyed by their location instead.
		elsewhere := format < 9 && !strings.HasPrefix(key, "/")
		if isLocalSource(version) || (elsewhere && isLocalSource(key)) || yamlChild(resolution, "directory") != nil {
			return // a package from a path in the repository
		}
		if elsewhere || yamlChild(resolution, "type") != nil || version == "" || strings.ContainsAny(version, ":/") {
			// Name the package, not its location: "name@git+ssh://…" is keyed whole.
			if recorded := yamlText(yamlChild(entry, "name")); recorded != "" {
				name = recorded
			} else if located, _ := splitNPMSpec(strings.TrimPrefix(key, "/")); !elsewhere {
				name = located
			}
			c.skip(name, yamlText(yamlChild(entry, "version")), reasonNotRegistry)
			return
		}
		var direct *bool
		if directKnown {
			direct = boolPtr(declared[name+"@"+version])
		}
		c.add(name, version, direct)
	})
	return c.result(true), nil
}

// pnpmPackageKey splits a package key into name and version, dropping the
// peer-dependency suffix pnpm appends.
func pnpmPackageKey(key string, slashKeys bool) (name, version string) {
	key = strings.TrimPrefix(key, "/")
	if slashKeys {
		cut := strings.LastIndexByte(key, '/')
		if cut <= 0 {
			return key, ""
		}
		return key[:cut], pnpmVersion(key[cut+1:], true)
	}
	if open := strings.IndexByte(key, '('); open >= 0 {
		key = key[:open]
	}
	at := strings.LastIndexByte(key, '@')
	if at <= 0 {
		return key, ""
	}
	return key[:at], key[at+1:]
}

// pnpmVersion drops the peer-dependency suffix from a resolved version:
// "_peer@1.0.0" before lockfile version 6, "(peer@1.0.0)" from version 6 on.
func pnpmVersion(version string, slashKeys bool) string {
	if open := strings.IndexByte(version, '('); open >= 0 {
		version = version[:open]
	}
	if slashKeys {
		if under := strings.IndexByte(version, '_'); under >= 0 {
			version = version[:under]
		}
	}
	return version
}
