package main

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"regexp"
	"strings"
)

// .NET: the NuGet lock file (packages.lock.json) and project files that carry
// package references (.csproj, .fsproj, .vbproj, Directory.Packages.props).

type nugetLockFile struct {
	Dependencies map[string]map[string]struct {
		Type     string `json:"type"`
		Resolved string `json:"resolved"`
	} `json:"dependencies"`
}

func parseNuGetLock(text string, options parseOptions) (manifestParse, error) {
	var lock nugetLockFile
	if err := json.Unmarshal([]byte(text), &lock); err != nil {
		return manifestParse{}, manifestError(manifestTypeNuGetLock, "is not valid JSON")
	}
	if lock.Dependencies == nil {
		return manifestParse{}, manifestError(manifestTypeNuGetLock, "has no dependencies section")
	}
	c := newCollector(ecosystemNuGet, options)
	// One section per target framework; a package is direct if any framework
	// lists it as Direct.
	for _, framework := range sortedMapKeys(lock.Dependencies) {
		packages := lock.Dependencies[framework]
		for _, name := range sortedMapKeys(packages) {
			entry := packages[name]
			switch {
			case entry.Type == "Project":
				// a project in the same solution, not a published package
			case entry.Resolved == "":
				c.skip(name, "", reasonNoVersion)
			default:
				c.add(name, entry.Resolved, boolPtr(entry.Type == "Direct"))
			}
		}
	}
	return c.result(true), nil
}

var msbuildPropertyPattern = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_.-]*)\)`)

const limitationCsproj = "A project file names the packages it references. Packages those bring in are not in it, and versions set in another file (central package management) are listed as skipped."

type packageReference struct {
	element string
	name    string
	version string
}

func parseCsproj(text string, options parseOptions) (manifestParse, error) {
	decoder := newXMLDecoder(text)
	var stack []string
	var references []packageReference
	properties := map[string]string{}
	current := -1 // index of the reference whose element is open
	var content strings.Builder
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return manifestParse{}, manifestError(manifestTypeCsproj, "is not valid XML")
		}
		switch element := token.(type) {
		case xml.StartElement:
			name := element.Name.Local
			if len(stack) == 0 && name != "Project" {
				return manifestParse{}, manifestError(manifestTypeCsproj, "does not have a Project root element")
			}
			stack = append(stack, name)
			content.Reset()
			if name == "PackageReference" || name == "PackageVersion" {
				reference := packageReference{element: name}
				for _, attribute := range element.Attr {
					switch attribute.Name.Local {
					case "Include", "Update":
						reference.name = strings.TrimSpace(attribute.Value)
					case "Version", "VersionOverride":
						reference.version = strings.TrimSpace(attribute.Value)
					}
				}
				references = append(references, reference)
				current = len(references) - 1
			}
		case xml.CharData:
			content.Write(element)
		case xml.EndElement:
			name := element.Name.Local
			value := strings.TrimSpace(content.String())
			if len(stack) >= 2 {
				switch parent := stack[len(stack)-2]; {
				case parent == "PropertyGroup" && value != "":
					properties[name] = value
				case (parent == "PackageReference" || parent == "PackageVersion") && name == "Version" && current >= 0 && references[current].version == "":
					references[current].version = value
				}
			}
			if name == "PackageReference" || name == "PackageVersion" {
				current = -1
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			content.Reset()
		}
	}
	if len(stack) != 0 || (len(references) == 0 && len(properties) == 0 && !strings.Contains(text, "<Project")) {
		return manifestParse{}, manifestError(manifestTypeCsproj, "is not a complete project file")
	}

	resolve := func(value string) string {
		return interpolate(value, msbuildPropertyPattern, func(reference string) (string, bool) {
			replacement, ok := properties[reference[2:len(reference)-1]]
			return replacement, ok
		})
	}
	// PackageVersion elements set versions centrally for references without one.
	central := map[string]string{}
	for _, reference := range references {
		if reference.element == "PackageVersion" && reference.version != "" {
			central[strings.ToLower(reference.name)] = reference.version
		}
	}

	c := newCollector(ecosystemNuGet, options)
	for _, reference := range references {
		if reference.name == "" {
			continue // a Remove item: it takes a reference away and names no version
		}
		name := resolve(reference.name)
		version := reference.version
		if version == "" && reference.element == "PackageReference" {
			version = central[strings.ToLower(reference.name)]
		}
		version = resolve(version)
		// "[1.2.3]" requires exactly that version.
		if inner, ok := strings.CutPrefix(version, "["); ok {
			if exact, closed := strings.CutSuffix(inner, "]"); closed && !strings.Contains(exact, ",") {
				version = strings.TrimSpace(exact)
			}
		}
		switch {
		case name == "" || strings.Contains(name, "$("):
			c.skip(reference.name, version, reasonInvalidName)
		case version == "":
			c.skip(name, "", reasonManagedElsewhere)
		case strings.Contains(version, "$("):
			c.skip(name, version, reasonUndefinedProperty)
		case looksLikeVersionRange(version):
			c.skip(name, version, reasonNotPinned)
		default:
			// A plain version is the minimum NuGet accepts and, by its
			// lowest-applicable rule, the version it installs.
			c.add(name, version, boolPtr(true))
		}
	}
	return c.result(false, limitationCsproj), nil
}
