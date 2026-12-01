package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// Inventory pages are validated in ascending path order before admission.
func (r *revisionScan) entryAt(file string) *scanFile {
	i, found := slices.BinarySearchFunc(r.Files, file, func(f scanFile, target string) int {
		return strings.Compare(f.Path, target)
	})
	if !found {
		return nil
	}
	return &r.Files[i]
}

// npm uses shrinkwrap in preference to package-lock, even if we could only
// verify the lower-priority file. Select by presence before looking at receipts.
func (r *revisionScan) effectiveNPMLock(declaration string) *scanFile {
	dir := path.Dir(declaration)
	if lock := r.entryAt(path.Join(dir, "npm-shrinkwrap.json")); lock != nil {
		return lock
	}
	return r.entryAt(path.Join(dir, "package-lock.json"))
}

func inventoryEntryChanged(head, base *scanFile) bool {
	if head == nil || base == nil {
		return head != base
	}
	return head.Path != base.Path || head.BlobSHA != base.BlobSHA || head.Mode != base.Mode
}

func (s *repositoryScan) requiresDeclarationCheck(file string) bool {
	if s.PRScope != nil && s.PRScope.Paths[file] {
		return true
	}
	if path.Base(file) != "package.json" || (s.PRScope == nil && s.Operation != comparisonCapability) || len(s.Revisions) != 2 {
		return false
	}
	head, base := &s.Revisions[0], &s.Revisions[1]
	if !head.Done || !base.Done {
		return false
	}
	headLock, baseLock := head.effectiveNPMLock(file), base.effectiveNPMLock(file)
	if s.PRScope != nil {
		return (headLock != nil && s.PRScope.Paths[headLock.Path]) ||
			(baseLock != nil && s.PRScope.Paths[baseLock.Path])
	}
	return inventoryEntryChanged(head.entryAt(file), base.entryAt(file)) || inventoryEntryChanged(headLock, baseLock)
}

// A shrinkwrap addition or deletion can make an unchanged package-lock the
// effective lock on one side of a PR. Compare that path at both revisions;
// only the effective lock at each revision can establish declaration coverage.
func (s *repositoryScan) needsFallbackLock(file string) bool {
	if s.PRScope == nil || path.Base(file) != "package-lock.json" || len(s.Revisions) != 2 {
		return false
	}
	shrinkwrap := path.Join(path.Dir(file), "npm-shrinkwrap.json")
	head, base := &s.Revisions[0], &s.Revisions[1]
	return s.PRScope.Paths[shrinkwrap] && head.Done && base.Done &&
		(head.entryAt(shrinkwrap) == nil || base.entryAt(shrinkwrap) == nil)
}

func (s *repositoryScan) needsNPMDeclaration(file string) bool {
	return path.Base(file) == "package.json" && s.requiresDeclarationCheck(file)
}

// The second inventory can finish after the first side's locks were already
// checked. Admit the newly identified companions on either side and preserve
// completed reads, failures and advisory receipts.
func (s *repositoryScan) admitNPMCompanions() bool {
	if (s.Operation != comparisonCapability && s.PRScope == nil) || len(s.Revisions) != 2 || !s.Revisions[0].Done || !s.Revisions[1].Done {
		return false
	}
	changed := false
	for n := range s.Revisions {
		r := &s.Revisions[n]
		for i := range r.Files {
			f := &r.Files[i]
			if f.Disposition != "outside_artifact_scope" && f.Disposition != "skipped" {
				continue
			}
			if !s.needsNPMDeclaration(f.Path) && !s.needsFallbackLock(f.Path) {
				continue
			}
			changed = true
			f.Disposition, f.Reason = "pending", ""
			if !regularFile(f.Mode) {
				f.Disposition, f.Reason = "partial", "Dependency artifact is not a regular file."
			}
		}
	}
	return changed
}

type npmRequirements struct {
	Dependencies         map[string]string
	DevDependencies      map[string]string
	OptionalDependencies map[string]string
	PeerDependencies     map[string]string
	Overrides            json.RawMessage
	Workspaces           json.RawMessage
	BundleDependencies   json.RawMessage
	BundledDependencies  json.RawMessage
	PeerDependenciesMeta json.RawMessage
}

func (r npmRequirements) digest() string {
	// These settings require evidence beyond root registry versions.
	if r.Overrides != nil || r.Workspaces != nil || r.BundleDependencies != nil || r.BundledDependencies != nil || r.PeerDependenciesMeta != nil {
		return ""
	}
	raw, _ := json.Marshal(r)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Only quote recognizable package names in diagnostics. The evidence digest
// still includes every declaration, including unsupported names and selectors.
var diagnosticNPMName = regexp.MustCompile(`^(@[a-zA-Z0-9_.-]+/)?[a-zA-Z0-9_.-]+$`)

func missingNPMComponent(names []string, receipt manifestReceipt) string {
	if receipt.CheckedComponentsTruncated || receipt.Checked == nil || *receipt.Checked != len(receipt.CheckedComponents) {
		return ""
	}
	for _, name := range names {
		if !slices.ContainsFunc(receipt.CheckedComponents, func(c componentCheck) bool { return c.Ecosystem == "npm" && c.Component == name }) {
			return " Declared package " + name + " is absent from the checked components of " + receipt.Path + "."
		}
	}
	return ""
}

func npmDeclarationEvidence(text string) (string, []string) {
	var declared *npmRequirements
	if json.Unmarshal([]byte(text), &declared) != nil || declared == nil {
		return "", nil
	}
	// The digest covers all declarations. Keep a small deterministic sample of
	// package names solely to explain gaps without checkpointing source text.
	names := map[string]bool{}
	for _, group := range []map[string]string{declared.Dependencies, declared.DevDependencies, declared.OptionalDependencies, declared.PeerDependencies} {
		for name := range group {
			if len(name) <= 214 && diagnosticNPMName.MatchString(name) {
				names[name] = true
			}
		}
	}
	all := slices.Sorted(maps.Keys(names))
	return declared.digest(), all[:min(len(all), 16)]
}

// Verify both what npm recorded as requested at the root and which resolved
// versions the advisory service actually checked. Unsupported specs yield a gap.
func checkedNPMRoot(text string, receipt advisoryReceipt) string {
	if !receipt.Complete || !receipt.ChecksComplete || receipt.CheckedComponentsTruncated || receipt.Truncated {
		return ""
	}
	var lock struct {
		LockfileVersion int
		Packages        map[string]json.RawMessage
	}
	if json.Unmarshal([]byte(text), &lock) != nil || (lock.LockfileVersion != 2 && lock.LockfileVersion != 3) {
		return ""
	}
	var root *npmRequirements
	if json.Unmarshal(lock.Packages[""], &root) != nil || root == nil {
		return ""
	}
	checked := make(map[[2]string]bool, len(receipt.CheckedComponents))
	for _, row := range receipt.CheckedComponents {
		if row.Ecosystem == "npm" && !row.DetailsIncomplete {
			checked[[2]string{row.Component, row.Version}] = true
		}
	}
	for _, group := range []map[string]string{root.Dependencies, root.DevDependencies, root.OptionalDependencies, root.PeerDependencies} {
		for name, spec := range group {
			var installed struct {
				Name, Version string
				Link          bool
			}
			if json.Unmarshal(lock.Packages["node_modules/"+name], &installed) != nil || installed.Link || (installed.Name != "" && installed.Name != name) ||
				!checked[[2]string{name, installed.Version}] || !npmVersionMatches(spec, installed.Version) {
				return ""
			}
		}
	}
	return root.digest()
}

func npmVersionMatches(spec, resolved string) bool {
	// These npm forms share SemVer semantics with the constraint library.
	// Tags, aliases, workspace references and more complex ranges remain unverified.
	minimum := spec
	if strings.HasPrefix(spec, "^") || strings.HasPrefix(spec, "~") {
		minimum = spec[1:]
	}
	if _, err := semver.StrictNewVersion(minimum); err != nil {
		return false
	}
	version, err := semver.StrictNewVersion(resolved)
	if err != nil {
		return false
	}
	constraint, err := semver.NewConstraint(spec)
	return err == nil && constraint.Check(version)
}
