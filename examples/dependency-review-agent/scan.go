package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

var errTargetChanged = errors.New("requested pinned revisions differ from the current pull request")

type scanFile struct {
	NPMNames        []string `json:"npm_names,omitempty"`
	NPMRequirements string   `json:"npm_requirements_sha256,omitempty"`
	Path            string   `json:"path"`
	BlobSHA         string   `json:"blob_sha"`
	Mode            string   `json:"mode"`
	Disposition     string   `json:"disposition"`
	Reason          string   `json:"reason,omitempty"`
}
type revisionScan struct {
	SHA     string
	Cursor  string
	Files   []scanFile
	Done    bool
	Limited bool
	Total   int
}
type advisoryFinding struct {
	Component string   `json:"component"`
	Version   string   `json:"version"`
	Ecosystem string   `json:"ecosystem"`
	Severity  string   `json:"severity"`
	IDs       []string `json:"advisory_ids"`
	CVEs      []string `json:"cve_ids,omitempty"`
	Fixed     string   `json:"fixed_version,omitempty"`
	URL       string   `json:"url,omitempty"`
	Change    string   `json:"change,omitempty"`
	Manifest  string   `json:"manifest_path,omitempty"`
}
type componentCheck struct {
	Ecosystem         string   `json:"ecosystem"`
	Component         string   `json:"component"`
	Version           string   `json:"version"`
	AdvisoryIDs       []string `json:"advisory_ids"`
	DetailsIncomplete bool     `json:"details_incomplete,omitempty"`
}

type advisoryReceipt struct {
	Graph                      json.RawMessage     `json:"dependency_graph,omitempty"`
	Path                       string              `json:"manifest_path"`
	Source                     string              `json:"source"`
	Checked                    *int                `json:"components_checked"`
	Complete                   bool                `json:"complete"`
	ChecksComplete             bool                `json:"advisory_checks_complete"`
	Transitive                 bool                `json:"transitive_included"`
	Truncated                  bool                `json:"findings_truncated"`
	Count                      int                 `json:"finding_count"`
	Findings                   []advisoryFinding   `json:"findings"`
	Limitations                []string            `json:"limitations"`
	Skipped                    []map[string]string `json:"components_skipped"`
	VersionSources             map[string]string   `json:"version_sources,omitempty"`
	CheckedComponents          []componentCheck    `json:"checked_components"`
	CheckedComponentsTruncated bool                `json:"checked_components_truncated,omitempty"`
	ComponentInventoryComplete bool                `json:"component_inventory_complete,omitempty"`
	CheckedAt                  string              `json:"checked_at,omitempty"`
}
type manifestReceipt struct {
	advisoryReceipt
	SHA           string          `json:"source_commit_sha"`
	Blob          string          `json:"blob_sha"`
	Digest        string          `json:"content_sha256"`
	Raw           json.RawMessage `json:"-"`
	CoverageScope string          `json:"coverage_scope,omitempty"`
	provenAbsent  bool
}

// Raw receipts are retained separately because embedded JSON RawMessage fields
// must remain serializable in the durable checkpoint.
type repositoryScan struct {
	ComparisonSHA string
	Limits        scanLimits
	ID            string
	Operation     string
	Namespace     string
	Owner         string
	Repo          string
	Profile       profileIdentity
	Branch        string
	Path          string
	Revisions     []revisionScan
	Manifests     []manifestReceipt
	RawReceipts   map[string]json.RawMessage
	Renames       map[string]string // Head path -> merge-base path, from the pinned PR receipt.
	PRScope       *dependencyPRScope
	Revision      uint64
	NoProgress    int
	RequestID     string
	RetryAt       time.Time
	Summary       string
	SummaryStatus string
	SummaryError  string
	PassError     string
}
type comparison struct {
	Path        string            `json:"path"`
	BasePath    string            `json:"base_path,omitempty"`
	Head        json.RawMessage   `json:"head"`
	Base        json.RawMessage   `json:"base"`
	Limitations []string          `json:"limitations,omitempty"`
	HeadScope   string            `json:"head_scope,omitempty"`
	BaseScope   string            `json:"base_scope,omitempty"`
	Changes     []advisoryFinding `json:"changes"`
	Counts      map[string]int    `json:"counts"`
}
type gap struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}
type repositoryReport struct {
	Summary              string            `json:"summary,omitempty"`
	SummaryStatus        string            `json:"summary_status,omitempty"`
	SummaryError         string            `json:"summary_error,omitempty"`
	FindingsTotal        int               `json:"findings_total"`
	ManifestsTotal       int               `json:"manifests_total"`
	FindingsTruncated    bool              `json:"findings_truncated,omitempty"`
	ManifestsTruncated   bool              `json:"manifests_truncated,omitempty"`
	ComparisonsTruncated bool              `json:"comparisons_truncated,omitempty"`
	ScanID               string            `json:"scan_id"`
	Revision             uint64            `json:"report_revision"`
	Reused               bool              `json:"report_reused,omitempty"`
	RequestID            string            `json:"request_id"`
	Repository           string            `json:"repository"`
	RepositoryID         int64             `json:"repository_id"`
	ProfileID            string            `json:"profile_id"`
	ProfileVersion       string            `json:"profile_version"`
	SHA                  string            `json:"source_commit_sha"`
	BaseSHA              string            `json:"merge_base_sha,omitempty"`
	Branch               string            `json:"branch,omitempty"`
	Status               string            `json:"status"`
	Coverage             string            `json:"coverage"`
	InventoryComplete    bool              `json:"inventory_complete"`
	ResumeID             string            `json:"resume_id,omitempty"`
	RetryAt              *time.Time        `json:"retry_at,omitempty"`
	Counts               map[string]int    `json:"counts"`
	Manifests            []manifestReceipt `json:"manifests"`
	Findings             []advisoryFinding `json:"findings"`
	Comparisons          []comparison      `json:"comparisons"`
	Gaps                 []gap             `json:"gaps"`
}

func scanToken() string {
	token := make([]byte, 32)
	_, _ = rand.Read(token)
	return hex.EncodeToString(token)
}
func receiptKey(sha, path string) string { return sha + "/" + path }

func (a *dependencyAgent) admitScan(ctx context.Context, input reviewRequest, operation, id string) (*repositoryScan, error) {
	var scan *repositoryScan
	if input.ResumeID != "" {
		var err error
		scan, err = a.scans.load(ctx, id)
		if err != nil {
			return nil, err
		}
		if scan.Namespace != a.reads.namespace || scan.Operation != operation {
			return nil, errScanMissing
		}
		input.Owner, input.Repo, input.ProfileID = scan.Owner, scan.Repo, scan.Profile.ID
	}
	profile, revisionURL, err := a.resolveReviewProfile(ctx, input.Owner, input.Repo, input.ProfileID, "resolve_repository_revision")
	if err != nil {
		return nil, err
	}
	if scan != nil {
		if profile != scan.Profile {
			return nil, errProfileMissing
		}
		if scan.admitNPMCompanions() {
			// A checkpoint produced before declaration checks may have a clean
			// summary or a no-progress stop. Preserve throttling and receipts.
			scan.Summary, scan.SummaryStatus, scan.SummaryError = "", "unavailable", ""
			scan.NoProgress = 0
		}
		return scan, nil
	}
	scan = &repositoryScan{Limits: a.limits.effective(), ID: id, Operation: operation, Namespace: a.reads.namespace, Owner: input.Owner, Repo: input.Repo, Profile: profile, Path: input.Path, Manifests: []manifestReceipt{}, RawReceipts: map[string]json.RawMessage{}}
	head, base := input.SHA, input.BaseSHA
	if input.PullNumber > 0 {
		_, endpoint, e := a.resolveReviewProfile(ctx, input.Owner, input.Repo, profile.ID, "get_pull_request_changes")
		if e != nil {
			return nil, e
		}
		head, base, e = a.readPRScope(ctx, endpoint, scan, input)
		if e != nil {
			return nil, e
		}
	} else if input.HeadSHA != "" {
		head = input.HeadSHA
	}
	// Resolve every supplied revision through the exact authorized profile. The
	// default branch is resolved once; subsequent passes keep the immutable SHA.
	selectors := []string{head}
	if base != "" && base != head {
		selectors = append(selectors, base)
	}
	for _, sha := range selectors {
		params := map[string]any{"profile_id": profile.ID, "repository": profile.Repository}
		switch {
		case sha != "":
			params["source_commit_sha"] = sha
		case input.Branch != "":
			params["ref"] = "refs/heads/" + input.Branch
		default:
			params["use_default_branch"] = true
		}
		var receipt revisionReceipt
		if err := a.readMetadata(ctx, revisionURL, params, &receipt); err != nil {
			return nil, err
		}
		if receipt.profileIdentity != profile || !commitSHA.MatchString(receipt.SHA) || (sha != "" && (receipt.SHA != sha || receipt.Ref != "")) || (sha == "" && input.Branch != "" && receipt.Ref != "refs/heads/"+input.Branch) {
			return nil, errors.New("invalid revision receipt")
		}
		if scan.Branch == "" {
			scan.Branch = receipt.Ref
		}
		scan.Revisions = append(scan.Revisions, revisionScan{SHA: receipt.SHA, Files: []scanFile{}})
	}
	scan.ComparisonSHA = base
	return scan, nil
}

func (a *dependencyAgent) review(ctx context.Context, orch *orchestration.AIOrchestrator, input reviewRequest, operation string) (repositoryReport, error) {
	if a.scans == nil {
		return repositoryReport{}, errNotReady
	}
	id, token := input.ResumeID, scanToken()
	if id == "" {
		id = scanToken()
	}
	if err := a.scans.acquire(ctx, id, token, a.reviewTimeout+10*time.Second); err != nil {
		return repositoryReport{}, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		a.scans.release(cleanup, id, token)
	}()
	scan, err := a.admitScan(ctx, input, operation, id)
	if err != nil {
		return repositoryReport{}, err
	}
	// Admission above rechecks access to the saved profile. Polling a scan
	// before its retry time reads the last report without starting a new pass.
	if time.Now().Before(scan.RetryAt) || (scan.RetryAt.IsZero() && scan.NoProgress >= scan.Limits.effective().NoProgress) {
		report := scan.report()
		report.Reused = true
		return report, nil
	}
	save := func() error { return a.scans.save(ctx, id, token, scan) }
	if err := save(); err != nil {
		return repositoryReport{}, err
	}
	before, revision := scan.progress(), scan.Revision
	scan.Summary, scan.SummaryStatus, scan.SummaryError = "", "unavailable", "generation_failed"
	pass := newDependencyPass(scan, save)
	scan.PassError = ""
	scan.RetryAt = time.Time{}
	work, cancel := context.WithTimeout(ctx, a.reviewTimeout-2*time.Second)
	defer cancel()
	err = pass.run(work, orch)
	if err != nil {
		var upstream *core.ToolError
		switch {
		case errors.Is(err, errScanStore):
			return scan.report(), err
		case ctx.Err() != nil:
			return scan.report(), ctx.Err()
		case errors.As(err, &upstream) && upstream.Category == core.CategoryRateLimit:
			scan.recordThrottle(upstream, time.Now())
			pass.deferred = true
		case pass.deferred:
			// Retain the cooldown reason if continuation planning ended on the
			// deferred-work guard.
		default:
			scan.PassError = "A required operation did not complete; verified progress is retained."
		}
	}
	if scan.Revision == revision {
		scan.finishPass(before, pass.deferred)
	}
	if e := save(); e != nil {
		return repositoryReport{}, e
	}
	return scan.report(), nil
}
func (s *repositoryScan) progress() string {
	raw, _ := json.Marshal(struct {
		Revisions []revisionScan
		Receipts  map[string]json.RawMessage
	}{s.Revisions, s.RawReceipts})
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}
func (s *repositoryScan) recordThrottle(problem *core.ToolError, receivedAt time.Time) {
	delay := dependencyRetryDelay(problem.Details["retry_after"])
	until := receivedAt.UTC().Add(delay)
	if s.RetryAt.IsZero() || until.After(s.RetryAt) {
		s.RetryAt = until
		s.PassError = "An upstream service rate-limited the dependency review. Pending checks can resume at the reported retry time."
	}
}

func dependencyRetryDelay(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value != "" && strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(math.MaxInt64/int64(time.Second)) {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(seconds) * time.Second
	}
	if delay, err := time.ParseDuration(value); err == nil && delay >= 0 {
		return delay
	}
	return time.Minute
}

func (s *repositoryScan) finishPass(before string, deferred bool) {
	s.Revision++
	if s.progress() != before {
		s.NoProgress = 0
	} else if !deferred {
		s.NoProgress++
	}
}

func (s *repositoryScan) checksArtifact(file string) bool {
	if s.Path != "" && s.Path != file {
		return false
	}
	return (isManifest(file) && s.PRScope.includes(file)) || s.needsNPMDeclaration(file) || s.needsFallbackLock(file)
}

func (s *repositoryScan) report() repositoryReport {
	r := repositoryReport{ScanID: s.ID, Revision: s.Revision, RequestID: s.RequestID, Repository: s.Profile.Repository, RepositoryID: s.Profile.RepositoryID, ProfileID: s.Profile.ID, ProfileVersion: s.Profile.Version, Branch: s.Branch, Status: "complete", Coverage: "complete", InventoryComplete: true, Counts: map[string]int{"reviewed": 0, "partial": 0, "pending": 0, "skipped": 0}, Manifests: append([]manifestReceipt{}, s.Manifests...), Findings: []advisoryFinding{}, Comparisons: []comparison{}, Gaps: []gap{}}
	if len(s.Revisions) > 0 {
		r.SHA = s.Revisions[0].SHA
	}
	r.BaseSHA = s.ComparisonSHA
	r.Summary, r.SummaryStatus, r.SummaryError = s.Summary, s.SummaryStatus, s.SummaryError
	pending := false
	scopes := make(map[string]string, len(r.Manifests))
	for i := range r.Manifests {
		m := &r.Manifests[i]
		m.CoverageScope = s.manifestScope(*m)
		scopes[receiptKey(m.SHA, m.Path)] = m.CoverageScope
	}
	const maxReportedPendingArtifacts = 20
	reportedPending := 0
	for _, revision := range s.Revisions {
		r.Gaps = append(r.Gaps, s.missingArtifactGaps(revision)...)
		r.InventoryComplete = r.InventoryComplete && revision.Done && !revision.Limited
		pending = pending || !revision.Done
		for _, f := range revision.Files {
			// Older checkpoints used "skipped" for both exclusions and missed artifacts.
			if f.Disposition == "skipped" && !s.checksArtifact(f.Path) {
				f.Disposition = "outside_artifact_scope"
			}
			if f.Disposition == "partial" && f.Reason == advisoryCoverageGap && s.hasCoveredArtifact(revision.SHA, f.Path, scopes) {
				f.Disposition, f.Reason = "reviewed", ""
			}
			r.Counts[f.Disposition]++
			pending = pending || f.Disposition == "pending"
			if f.Disposition == "pending" && reportedPending < maxReportedPendingArtifacts {
				r.Gaps = append(r.Gaps, gap{f.Path, "Dependency check pending at " + revision.SHA + "."})
				reportedPending++
			} else if f.Disposition == "partial" && f.Reason != advisoryCoverageGap {
				r.Gaps = append(r.Gaps, gap{f.Path, f.Reason})
			} else if f.Disposition == "skipped" {
				// Older checkpoints classified non-regular artifacts as skipped.
				r.Gaps = append(r.Gaps, gap{f.Path, "Dependency artifact was skipped without a checked receipt."})
			}
		}
	}
	if remaining := r.Counts["pending"] - reportedPending; remaining > 0 {
		r.Gaps = append(r.Gaps, gap{"(dependencies)", fmt.Sprintf("%d additional dependency artifact checks are pending.", remaining)})
	}
	if !r.InventoryComplete {
		r.Gaps = append(r.Gaps, gap{"(inventory)", "Repository inventory is incomplete or profile-filtered."})
	}
	if s.PRScope != nil && s.PRScope.Incomplete {
		r.Gaps = append(r.Gaps, gap{"(changes)", "Changed-file inventory is incomplete. Dependency applicability is unknown for omitted paths."})
	}
	if len(s.Manifests) == 0 && (s.PRScope == nil || len(s.PRScope.Paths) != 0) {
		r.Gaps = append(r.Gaps, gap{"(dependencies)", "No supported dependency manifest, lockfile or SBOM has been checked."})
	}
	graphGaps := make(map[string][]string)
	var graphPaths []string
	for _, m := range r.Manifests {
		if m.legacyGoGraph() {
			r.Gaps = append(r.Gaps, gap{m.Path, "An earlier Go receipt labeled module requirements a resolved graph. Check this manifest again for accurate coverage."})
			continue
		}
		if !m.Transitive && m.CoverageScope == "" {
			if _, exists := graphGaps[m.Path]; !exists {
				graphPaths = append(graphPaths, m.Path)
			}
			graphGaps[m.Path] = append(graphGaps[m.Path], m.SHA)
		}
		if !m.ChecksComplete && !m.Complete {
			r.Gaps = append(r.Gaps, gap{m.Path, "Advisory checks are incomplete at " + m.SHA + "."})
		}
		if len(m.Skipped) != 0 && m.CoverageScope == matchingSBOMScope {
			r.Gaps = append(r.Gaps, gap{m.Path, "A matching SBOM was checked, but some POM declarations remain unresolved or unchecked at " + m.SHA + "."})
		}
		if m.Truncated || m.CheckedComponentsTruncated {
			r.Gaps = append(r.Gaps, gap{m.Path, "Advisory evidence was truncated at " + m.SHA + "."})
		}
	}
	for _, path := range graphPaths {
		r.Gaps = append(r.Gaps, gap{path, "The checked artifact does not establish a complete resolved dependency graph at " +
			strings.Join(graphGaps[path], " and ") + ". Supply a matching resolved lockfile or CycloneDX SBOM."})
	}
	r.Findings, r.Comparisons = compareReceipts(s, scopes)
	for _, pair := range r.Comparisons {
		for _, limitation := range pair.Limitations {
			r.Gaps = append(r.Gaps, gap{pair.Path, limitation})
		}
	}
	if s.PassError != "" {
		r.Gaps = append(r.Gaps, gap{"(pass)", s.PassError})
	}
	if len(r.Gaps) > 0 {
		r.Status, r.Coverage = "blocked", "partial"
	}
	if pending {
		r.Status, r.Coverage, r.ResumeID = "more_work", "partial", s.ID
	}
	if !s.RetryAt.IsZero() {
		r.RetryAt = &s.RetryAt
	}
	if s.RetryAt.IsZero() && s.NoProgress >= s.Limits.effective().NoProgress {
		r.Status, r.Coverage, r.ResumeID = "blocked", "partial", ""
		r.Gaps = append(r.Gaps, gap{"(pass)", "The configured number of passes made no verified progress. Resolve the blocker before starting a new scan."})
	}
	r.FindingsTotal, r.ManifestsTotal = len(r.Findings), len(r.Manifests)
	if len(r.Findings) > 300 {
		r.Findings = r.Findings[:300]
		r.FindingsTruncated = true
	}
	if len(r.Manifests) > 100 {
		r.Manifests = r.Manifests[:100]
		r.ManifestsTruncated = true
	}
	if len(r.Comparisons) > 100 {
		r.Comparisons = r.Comparisons[:100]
		r.ComparisonsTruncated = true
	}
	return r
}

func compareReceipts(s *repositoryScan, scopes map[string]string) ([]advisoryFinding, []comparison) {
	findings := []advisoryFinding{}
	comparisons := []comparison{}
	if len(s.Revisions) == 0 {
		return findings, comparisons
	}
	head := s.Revisions[0].SHA
	base := s.ComparisonSHA
	// Empty counterparts are meaningful only after both inventories can rule
	// out a move. A filtered or unfinished side may still contain the old path.
	inventoriesComplete := s.completeInventory(head) && s.completeInventory(base)
	renames, uncertain := s.manifestRenames(head, base)
	renamedBase := map[string]bool{}
	for _, old := range renames {
		renamedBase[old] = true
	}
	paths := []string{}
	for _, m := range s.Manifests {
		if !renamedBase[m.Path] && !slices.Contains(paths, m.Path) {
			paths = append(paths, m.Path)
		}
	}
	// Keep a renamed pair visible even if only its baseline has completed.
	for current, previous := range renames {
		if !slices.Contains(paths, current) && slices.ContainsFunc(s.Manifests, func(m manifestReceipt) bool { return m.Path == previous && m.SHA == base }) {
			paths = append(paths, current)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		pair := comparison{Path: p, Changes: []advisoryFinding{}, Counts: map[string]int{}}
		basePath := p
		if old, ok := renames[p]; ok {
			basePath, pair.BasePath = old, old
		}
		pair.HeadScope = scopes[receiptKey(head, p)]
		pair.BaseScope = scopes[receiptKey(base, basePath)]
		var h, b *manifestReceipt
		for i := range s.Manifests {
			m := &s.Manifests[i]
			if m.SHA == head && m.Path == p {
				h = m
				pair.Head = s.RawReceipts[receiptKey(head, p)]
			}
			if m.SHA == base && m.Path == basePath {
				b = m
				pair.Base = s.RawReceipts[receiptKey(base, basePath)]
			}
		}
		if base != "" {
			if h == nil && inventoriesComplete && !uncertain[p] && s.provesAbsent(head, p) {
				empty := emptyManifest(p)
				h = &empty
				pair.Head = emptyAdvisories
			}
			if b == nil && inventoriesComplete && !uncertain[p] && s.provesAbsent(base, basePath) {
				empty := emptyManifest(basePath)
				b = &empty
				pair.Base = emptyAdvisories
			}
			if h == nil || b == nil {
				pair.Limitations = append(pair.Limitations, "One revision has no checked manifest receipt; absence or incomplete work must not be treated as resolved.")
			}
			if uncertain[p] {
				pair.Limitations = append(pair.Limitations, "Added and removed manifests may be a rename, but their correspondence is unverified. Introduced/resolved status is withheld.")
			}
		}
		for _, side := range []struct {
			current, other *manifestReceipt
			baseline       bool
		}{{h, b, false}, {b, h, true}} {
			if side.current == nil {
				continue
			}
			for _, f := range side.current.Findings {
				opposite := compareComponent(f, side.other)
				match := opposite == "pre_existing"
				if side.baseline && match {
					continue
				}
				f.Manifest = p
				f.Change = "present"
				if base != "" {
					switch {
					case match:
						f.Change = "pre_existing"
					case uncertain[p] || opposite == "comparison_incomplete":
						f.Change = "comparison_incomplete"
					case side.baseline:
						f.Change = "resolved"
					default:
						f.Change = "introduced"
					}
				}
				findings = append(findings, f)
				pair.Changes = append(pair.Changes, f)
				pair.Counts[f.Change]++
			}
		}
		if base != "" {
			if pair.Counts["comparison_incomplete"] > 0 {
				pair.Limitations = append(pair.Limitations, "Some advisory matches have no verified comparison at the opposite revision.")
			}
			comparisons = append(comparisons, pair)
		}
	}
	return findings, comparisons
}

var emptyAdvisories = json.RawMessage(`{"complete":true,"transitive_included":true,"findings":[],"finding_count":0,"source":"verified_inventory","components_checked":0}`)

func emptyManifest(path string) manifestReceipt {
	return manifestReceipt{advisoryReceipt: advisoryReceipt{Path: path, Complete: true, Transitive: true, Findings: []advisoryFinding{}}, provenAbsent: true}
}
func (s *repositoryScan) provesAbsent(sha, path string) bool {
	for _, r := range s.Revisions {
		if r.SHA == sha {
			return r.Done && !r.Limited && !slices.ContainsFunc(r.Files, func(f scanFile) bool { return f.Path == path })
		}
	}
	return false
}

func (s *repositoryScan) completeInventory(sha string) bool {
	return slices.ContainsFunc(s.Revisions, func(r revisionScan) bool {
		return r.SHA == sha && r.Done && !r.Limited
	})
}
