package main

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"strings"
)

type mavenCoordinates struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
}

func (c mavenCoordinates) key() string { return c.GroupID + ":" + c.ArtifactID + ":" + c.Version }

var mavenSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,127}$`)

func (c mavenCoordinates) valid() bool {
	for group := range strings.SplitSeq(c.GroupID, ".") {
		if !mavenSegment.MatchString(group) {
			return false
		}
	}
	return mavenSegment.MatchString(c.ArtifactID) && mavenSegment.MatchString(c.Version) &&
		!strings.HasSuffix(strings.ToUpper(c.Version), "-SNAPSHOT")
}

type mavenLoader func(context.Context, mavenCoordinates) (string, error)

type mavenModels struct {
	load     mavenLoader
	private  []privatePrefix
	attempts int
	issues   map[mavenLookupIssue]bool
	seen     map[string]bool
	resolved map[string]mavenModel
}

const reasonMavenMetadataIncomplete = "version unresolved with incomplete Maven metadata; see limitations"

type mavenModel struct {
	project pomProject
	managed map[string]string
	origins map[string]string
}

func resolveMaven(ctx context.Context, text string, options parseOptions, load mavenLoader) (manifestParse, error) {
	project, err := decodePOM(text)
	if err != nil {
		return manifestParse{}, err
	}
	models := mavenModels{load: load, private: options.PrivatePackages, issues: make(map[mavenLookupIssue]bool), seen: make(map[string]bool), resolved: make(map[string]mavenModel)}
	model, err := models.resolve(ctx, project, 0)
	if err != nil {
		return manifestParse{}, err
	}
	limitations := []string{"Versions inherited from verified parent POMs and BOMs were resolved from Maven Central where available."}
	for _, issue := range []mavenLookupIssue{mavenMetadataMissing, mavenMetadataPrivate, mavenMetadataUnavailable, mavenMetadataUnresolved} {
		if models.issues[issue] {
			limitations = append(limitations, issue.Error())
		}
	}
	parsed, err := parsePOMProject(model.project, options, model.managed, model.origins, limitations)
	if len(models.issues) > 0 {
		for i := range parsed.Skipped {
			if parsed.Skipped[i].Reason == reasonManagedElsewhere {
				parsed.Skipped[i].Reason = reasonMavenMetadataIncomplete
			}
		}
	}
	return parsed, err
}

func (m *mavenModels) lookup(ctx context.Context, coordinates mavenCoordinates, depth int) (mavenModel, error) {
	key := coordinates.key()
	if cached, ok := m.resolved[key]; ok {
		return cached, nil
	}
	if isPrivatePackage(ecosystemMaven, coordinates.GroupID+":"+coordinates.ArtifactID, m.private) {
		m.issues[mavenMetadataPrivate] = true
		return mavenModel{}, nil
	}
	if m.load == nil || depth > 6 || m.attempts >= 16 || m.seen[key] || !coordinates.valid() {
		m.issues[mavenMetadataUnresolved] = true
		return mavenModel{}, nil
	}
	m.seen[key] = true
	defer delete(m.seen, key)
	m.attempts++
	text, err := m.load(ctx, coordinates)
	if err != nil {
		if ctx.Err() != nil {
			return mavenModel{}, ctx.Err()
		}
		var throttle *mavenThrottle
		if errors.As(err, &throttle) {
			return mavenModel{}, err
		}
		var issue mavenLookupIssue
		if !errors.As(err, &issue) {
			issue = mavenMetadataUnresolved
		}
		m.issues[issue] = true
		return mavenModel{}, nil
	}
	project, ok := exactMavenProject(text, coordinates)
	if !ok {
		m.issues[mavenMetadataUnresolved] = true
		return mavenModel{}, nil
	}
	model, err := m.resolve(ctx, project, depth)
	if err != nil {
		return mavenModel{}, err
	}
	m.resolved[key] = model
	return model, nil
}

func exactMavenProject(text string, coordinates mavenCoordinates) (pomProject, bool) {
	project, err := decodePOM(text)
	if err != nil {
		return pomProject{}, false
	}
	if project.GroupID == "" {
		project.GroupID = project.Parent.GroupID
	}
	if project.Version == "" {
		project.Version = project.Parent.Version
	}
	resolve := pomResolver(project)
	return project, resolve(project.GroupID) == coordinates.GroupID &&
		resolve(project.ArtifactID) == coordinates.ArtifactID && resolve(project.Version) == coordinates.Version
}

func (m *mavenModels) resolve(ctx context.Context, project pomProject, depth int) (mavenModel, error) {
	if err := ctx.Err(); err != nil {
		return mavenModel{}, err
	}
	managed := make(map[string]string)
	origins := make(map[string]string)
	localManaged := project.Managed
	if project.Parent != (mavenCoordinates{}) {
		resolve := pomResolver(project)
		parent, err := m.lookup(ctx, mavenCoordinates{resolve(project.Parent.GroupID), resolve(project.Parent.ArtifactID), resolve(project.Parent.Version)}, depth+1)
		if err != nil {
			return mavenModel{}, err
		}
		if parent.managed != nil {
			properties := make(pomProperties)
			maps.Copy(properties, parent.project.Properties)
			maps.Copy(properties, project.Properties)
			project.Properties = properties
			maps.Copy(managed, parent.managed)
			maps.Copy(origins, parent.origins)
			// The current POM can override properties in inherited management.
			project.Managed = append(inheritedManagement(parent.project.Managed, project.Managed), project.Managed...)
			project.Dependencies = append(inheritedManagement(parent.project.Dependencies, project.Dependencies), project.Dependencies...)
		}
	}
	resolve := pomResolver(project)
	imported := make(map[string]string)
	for _, entry := range project.Managed {
		if entry.Scope == "import" {
			bom, err := m.lookup(ctx, mavenCoordinates{resolve(entry.GroupID), resolve(entry.ArtifactID), resolve(entry.Version)}, depth+1)
			if err != nil {
				return mavenModel{}, err
			}
			for k, v := range bom.managed {
				if _, exists := imported[k]; !exists {
					imported[k] = v
					origins[k] = bom.origins[k]
				}
			}
		}
	}
	maps.Copy(managed, imported)
	for _, entry := range project.Managed {
		if entry.Scope != "import" {
			managed[resolve(entry.GroupID)+":"+resolve(entry.ArtifactID)] = resolve(entry.Version)
		}
	}
	group, version := project.GroupID, project.Version
	if group == "" {
		group = project.Parent.GroupID
	}
	if version == "" {
		version = project.Parent.Version
	}
	source := "dependency management in " + resolve(group) + ":" + resolve(project.ArtifactID) + ":" + resolve(version)
	for _, entry := range localManaged {
		if entry.Scope != "import" {
			origins[resolve(entry.GroupID)+":"+resolve(entry.ArtifactID)] = source
		}
	}
	return mavenModel{project: project, managed: managed, origins: origins}, nil
}

func inheritedManagement(parent, local []pomDependency) []pomDependency {
	localNames := make(map[string]bool, len(local))
	for _, entry := range local {
		localNames[entry.GroupID+":"+entry.ArtifactID] = true
	}
	var inherited []pomDependency
	for _, entry := range parent {
		if !localNames[entry.GroupID+":"+entry.ArtifactID] {
			inherited = append(inherited, entry)
		}
	}
	return inherited
}
