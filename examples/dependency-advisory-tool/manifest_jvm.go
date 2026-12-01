package main

import (
	"encoding/xml"
	"io"
	"regexp"
	"strings"
)

// Java and Kotlin: Maven (pom.xml), Gradle dependency locking
// (gradle.lockfile) and Gradle version catalogs (libs.versions.toml).
//
// A pom.xml and a version catalog list what the project declares. Exact
// versions of everything else come out of the build's own resolution, which
// this tool does not run, so both are reported as declared-only.

type pomDependency struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
	Scope      string `xml:"scope"`
}

type pomProject struct {
	XMLName      xml.Name
	GroupID      string           `xml:"groupId"`
	ArtifactID   string           `xml:"artifactId"`
	Version      string           `xml:"version"`
	Parent       mavenCoordinates `xml:"parent"`
	Properties   pomProperties    `xml:"properties"`
	Managed      []pomDependency  `xml:"dependencyManagement>dependencies>dependency"`
	Dependencies []pomDependency  `xml:"dependencies>dependency"`
}

// pomProperties reads the free-form children of <properties>.
type pomProperties map[string]string

func (p *pomProperties) UnmarshalXML(decoder *xml.Decoder, _ xml.StartElement) error {
	*p = pomProperties{}
	for {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch element := token.(type) {
		case xml.StartElement:
			var value string
			if err := decoder.DecodeElement(&value, &element); err != nil {
				return err
			}
			(*p)[element.Name.Local] = strings.TrimSpace(value)
		case xml.EndElement:
			return nil
		}
	}
}

var pomPropertyPattern = regexp.MustCompile(`\$\{([^}]+)\}`)

// maxInterpolationPasses bounds property-to-property references.
const maxInterpolationPasses = 8

const limitationPOM = "Versions that come from a parent POM or an imported BOM are not in this file; those dependencies are listed as skipped."

func decodePOM(text string) (pomProject, error) {
	decoder := newXMLDecoder(text)
	var project pomProject
	if err := decoder.Decode(&project); err != nil {
		return project, manifestError(manifestTypePOM, "is not valid XML")
	}
	if project.XMLName.Local != "project" {
		return project, manifestError(manifestTypePOM, "does not have a project root element")
	}
	return project, nil
}

func parsePOM(text string, options parseOptions) (manifestParse, error) {
	project, err := decodePOM(text)
	if err != nil {
		return manifestParse{}, err
	}
	return parsePOMProject(project, options, nil, nil, []string{limitationPOM})
}

func pomResolver(project pomProject) func(string) string {
	groupID, version := project.GroupID, project.Version
	if groupID == "" {
		groupID = project.Parent.GroupID
	}
	if version == "" {
		version = project.Parent.Version
	}
	builtins := map[string]string{
		"project.groupId": groupID, "pom.groupId": groupID, "groupId": groupID,
		"project.version": version, "pom.version": version, "version": version,
		"project.artifactId": project.ArtifactID, "pom.artifactId": project.ArtifactID, "artifactId": project.ArtifactID,
		"project.parent.groupId": project.Parent.GroupID, "parent.groupId": project.Parent.GroupID,
		"project.parent.version": project.Parent.Version, "parent.version": project.Parent.Version,
	}
	return func(value string) string {
		return interpolate(value, pomPropertyPattern, func(reference string) (string, bool) {
			key := reference[2 : len(reference)-1]
			if replacement, ok := project.Properties[key]; ok {
				return replacement, true
			}
			replacement := builtins[key]
			return replacement, replacement != ""
		})
	}

}

func parsePOMProject(project pomProject, options parseOptions, models, origins map[string]string, limitations []string) (manifestParse, error) {
	resolve := pomResolver(project)
	managed := make(map[string]string)
	for k, v := range models {
		managed[k] = v
	}
	// Local dependency management takes precedence over inherited versions.

	for _, entry := range project.Managed {
		if entry.Scope == "import" {
			continue // a BOM: its versions live in another file
		}
		if managedVersion := resolve(entry.Version); managedVersion != "" {
			managed[resolve(entry.GroupID)+":"+resolve(entry.ArtifactID)] = managedVersion
		}
	}

	c := newCollector(ecosystemMaven, options)
	versionSources := make(map[string]string)
	for _, dependency := range project.Dependencies {
		// A version reference alone cannot establish reactor membership.
		name := resolve(dependency.GroupID) + ":" + resolve(dependency.ArtifactID)
		dependencyVersion := resolve(dependency.Version)
		versionSource := "declared version"
		if dependencyVersion == "" {
			dependencyVersion = managed[name]
			versionSource = origins[name]
			if versionSource == "" {
				versionSource = "dependency management"
			}
		}
		switch {
		case dependency.Scope == "system":
			c.skip(name, dependencyVersion, reasonNotRegistry) // a file on the build machine
		case dependencyVersion == "":
			c.skip(name, "", reasonManagedElsewhere)
		case strings.Contains(dependencyVersion, "${"):
			c.skip(name, dependencyVersion, reasonUndefinedProperty)
		case looksLikeVersionRange(dependencyVersion):
			c.skip(name, dependencyVersion, reasonNotPinned)
		default:
			c.add(name, dependencyVersion, boolPtr(true))
			if models != nil {
				versionSources[name+":"+dependencyVersion] = bounded(versionSource)
			}
		}
	}
	parsed := c.result(false, limitations...)
	parsed.MavenProject = mavenIdentity(resolve("${project.groupId}"), resolve("${project.artifactId}"), resolve("${project.version}"))
	for _, component := range parsed.Components {
		if source := versionSources[component.Name+":"+component.Version]; source != "" {
			if parsed.VersionSources == nil {
				parsed.VersionSources = make(map[string]string)
			}
			parsed.VersionSources[component.Name+":"+component.Version] = source
		}
	}
	return parsed, nil
}

// newXMLDecoder returns a decoder for text that is already UTF-8. A declared
// legacy encoding is accepted as written: the request carried the text as a
// JSON string, so no transcoding is left to do.
func newXMLDecoder(text string) *xml.Decoder {
	decoder := xml.NewDecoder(strings.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	decoder.Entity = xml.HTMLEntity
	return decoder
}

func parseGradleLock(text string, options parseOptions) (manifestParse, error) {
	c := newCollector(ecosystemMaven, options)
	entries := 0
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		coordinates, _, found := strings.Cut(line, "=")
		if !found {
			return manifestParse{}, manifestError(manifestTypeGradleLock, "has a line that is not group:artifact:version=configurations")
		}
		entries++
		if coordinates == "empty" {
			continue // names the configurations that resolve nothing
		}
		parts := strings.Split(coordinates, ":")
		if len(parts) != 3 {
			return manifestParse{}, manifestError(manifestTypeGradleLock, "has a line that is not group:artifact:version=configurations")
		}
		// A lock state lists every resolved module without marking declared ones.
		c.add(parts[0]+":"+parts[1], parts[2], nil)
	}
	if entries == 0 {
		return manifestParse{}, manifestError(manifestTypeGradleLock, "has no lock entries")
	}
	return c.result(true), nil
}

type versionCatalog struct {
	Versions  map[string]any `toml:"versions"`
	Libraries map[string]any `toml:"libraries"`
}

const limitationCatalog = "A version catalog names libraries the build may use; Gradle plugins in it are not checked."

func parseVersionCatalog(text string, options parseOptions) (manifestParse, error) {
	var catalog versionCatalog
	if err := decodeTOML(text, &catalog); err != nil {
		return manifestParse{}, manifestError(manifestTypeCatalog, "is not valid TOML")
	}
	if catalog.Versions == nil && catalog.Libraries == nil {
		return manifestParse{}, manifestError(manifestTypeCatalog, "has neither a versions nor a libraries table")
	}
	c := newCollector(ecosystemMaven, options)
	for _, alias := range sortedMapKeys(catalog.Libraries) {
		name, version, referenced := "", "", ""
		switch library := catalog.Libraries[alias].(type) {
		case string:
			// "group:artifact:version", or "group:artifact" without a version.
			parts := strings.Split(library, ":")
			if len(parts) >= 2 {
				name = parts[0] + ":" + parts[1]
			}
			if len(parts) == 3 {
				version = parts[2]
			}
		case map[string]any:
			if module, ok := library["module"].(string); ok {
				name = module
			} else {
				group, _ := library["group"].(string)
				artifact, _ := library["name"].(string)
				name = group + ":" + artifact
			}
			version, referenced = catalogVersion(library["version"])
			if referenced != "" {
				version, _ = catalogVersion(catalog.Versions[referenced])
			}
		}
		switch {
		case name == "" || name == ":":
			c.skip(alias, "", reasonInvalidName)
		case version == "" && referenced != "":
			c.skip(name, referenced, reasonUndefinedProperty)
		case version == "":
			c.skip(name, "", reasonManagedElsewhere)
		case looksLikeVersionRange(version):
			c.skip(name, version, reasonNotPinned)
		default:
			c.add(name, version, boolPtr(true))
		}
	}
	return c.result(false, limitationCatalog), nil
}

// catalogVersion reads a catalog version: a plain string, a reference to the
// versions table, or a rich version whose strictest stated bound is used.
func catalogVersion(value any) (version, reference string) {
	switch typed := value.(type) {
	case string:
		return typed, ""
	case map[string]any:
		if ref, ok := typed["ref"].(string); ok {
			return "", ref
		}
		for _, key := range []string{"strictly", "require", "prefer"} {
			if bound, ok := typed[key].(string); ok && bound != "" {
				return bound, ""
			}
		}
	}
	return "", ""
}
