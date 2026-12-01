package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

const (
	repositoryReviewCapability = "review_repository_security"
	repositoryReviewPath       = "/api/capabilities/" + repositoryReviewCapability
	repositoryInventory        = "find_repository_files"
	advisoryTool               = "dependency-advisory-tool"
	manifestCheck              = "check_manifest_advisories"
)

type repositoryReviewRequest struct {
	Owner     string `json:"owner,omitempty"`
	Repo      string `json:"repo,omitempty"`
	ProfileID string `json:"profile_id,omitempty"`
	Scope     string `json:"scope,omitempty"`
	ResumeID  string `json:"resume_id,omitempty"`
}

func (r repositoryReviewRequest) valid() bool {
	if r.ResumeID != "" {
		return len(r.ResumeID) == 64 && strings.Trim(r.ResumeID, "0123456789abcdef") == "" &&
			r.Owner == "" && r.Repo == "" && r.ProfileID == "" && r.Scope == ""
	}
	return githubName.MatchString(r.Owner) && githubName.MatchString(r.Repo) && len(r.ProfileID) <= 200 &&
		(r.Scope == "" || r.Scope == "combined" || r.Scope == "source" || r.Scope == "dependencies")
}

type scanFile struct {
	Path          string `json:"path"`
	BlobSHA       string `json:"blob_sha"`
	Mode          string `json:"mode"`
	Kind          string `json:"kind"`
	Disposition   string `json:"disposition"`
	Reason        string `json:"reason,omitempty"`
	DependencyGap string `json:"dependency_gap,omitempty"`
}

type scanAdvisory struct {
	Component    string   `json:"component"`
	Version      string   `json:"version"`
	Severity     string   `json:"severity"`
	FixedVersion string   `json:"fixed_version,omitempty"`
	URL          string   `json:"url,omitempty"`
	IDs          []string `json:"advisory_ids"`
}

type scanManifest struct {
	VersionSources map[string]string `json:"version_sources,omitempty"`
	Path           string            `json:"manifest_path"`
	Source         string            `json:"source"`
	Checked        *int              `json:"components_checked"`
	MatchCount     int               `json:"finding_count"`
	Complete       bool              `json:"complete"`
	ChecksComplete bool              `json:"advisory_checks_complete"`
	Graph          struct {
		Basis                string `json:"basis"`
		GoPrunedRequirements bool   `json:"go_pruned_requirements"`
	} `json:"dependency_graph"`
	Transitive bool `json:"transitive_included"`
	Truncated  bool `json:"findings_truncated"`
	Skipped    []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Reason  string `json:"reason"`
	} `json:"components_skipped"`
	Findings []scanAdvisory `json:"findings"`
}

type repositoryScan struct {
	Limits            scanLimits
	ReportRevision    uint64
	NoProgressPasses  int
	Questions         []reviewQuestion
	Evidence          []sourceEvidence
	revisionDeferred  bool // Per invocation. The current profile matched, but the pinned revision could not be revalidated.
	ID                string
	Owner             string
	Repo              string
	Namespace         string
	Scope             string
	Profile           profileIdentity
	SHA               string
	Branch            string
	Files             []scanFile
	Cursor            string
	InventoryDone     bool
	InventoryLimited  bool
	InventoryTotal    int
	Findings          []finding
	Manifests         []scanManifest
	Gaps              []gap
	RetryAt           time.Time
	PassIssue         string
	PassErrorCode     string
	Recovery          *sourceRecovery
	CheckpointVersion int
	LastRequestID     string
}

type repositoryReport struct {
	ReportRevision     uint64           `json:"report_revision"`
	Status             string           `json:"status"`
	Questions          []reviewQuestion `json:"questions"`
	ScanID             string           `json:"scan_id"`
	ResumeID           string           `json:"resume_id,omitempty"`
	Scope              string           `json:"scope"`
	Repository         string           `json:"repository"`
	RepositoryID       int64            `json:"repository_id"`
	Branch             string           `json:"branch"`
	SHA                string           `json:"source_commit_sha"`
	InventoryComplete  bool             `json:"inventory_complete"`
	PathsTruncated     bool             `json:"paths_truncated,omitempty"`
	FindingsTruncated  bool             `json:"findings_truncated,omitempty"`
	FindingsTotal      int              `json:"findings_total"`
	ManifestsTruncated bool             `json:"manifests_truncated,omitempty"`
	Coverage           string           `json:"coverage"`
	Counts             map[string]int   `json:"counts"`
	Files              []scanFile       `json:"paths"`
	Findings           []finding        `json:"findings"`
	Manifests          []scanManifest   `json:"manifests"`
	Gaps               []gap            `json:"gaps"`
	RequestID          string           `json:"request_id,omitempty"`
	RetryAt            *time.Time       `json:"retry_at,omitempty"`
	ErrorCode          string           `json:"pass_error_code,omitempty"`
}

func (a *securityAgent) registerRepositoryReview() {
	a.RegisterCapability(core.Capability{
		Name: repositoryReviewCapability, Type: core.CapabilityOrchestrator,
		Handler:     func(w http.ResponseWriter, r *http.Request) { a.serveReview(w, r, repositoryReviewCapability) },
		Description: "Review source code, configuration and deployment files across a GitHub repository. Use scope source, owner and repo, or continue with its resume_id. Returns one synchronous pass with evidence and coverage. Dependency assessments use the independent dependency-review-agent; legacy combined/dependencies scopes remain supported.",
		InputTypes:  []string{"json"}, OutputTypes: []string{"json"},
		InputSummary: &core.SchemaSummary{OptionalFields: []core.FieldHint{
			{Name: "owner", Type: "string", Description: "GitHub owner, required with repo on a new scan"},
			{Name: "repo", Type: "string", Description: "Repository name on a new scan"},
			{Name: "profile_id", Type: "string", Description: "Use when several exact profiles match"},
			{Name: "scope", Type: "string", Description: "combined (default), source or dependencies"},
			{Name: "resume_id", Type: "string", Description: "Resume ID from the previous pass. Supply it by itself."},
		}},
		OutputSummary: reviewOutputSummary(true),
	})
}

func scanToken() string {
	token := make([]byte, 32)
	// crypto/rand.Read always fills the buffer or terminates on failure.
	_, _ = rand.Read(token)
	return hex.EncodeToString(token)
}

func (a *securityAgent) reviewRepository(ctx context.Context, orch *orchestration.AIOrchestrator, request repositoryReviewRequest) (repositoryReport, error) {
	if orch == nil || a.scans == nil {
		return repositoryReport{}, errNotReady
	}
	id, token := request.ResumeID, scanToken()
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
	scan, err := a.admitRepositoryScan(ctx, request, id)
	if err != nil {
		return repositoryReport{}, err
	}
	if err := a.scans.save(ctx, id, token, scan); err != nil {
		return repositoryReport{}, err
	}
	if scan.revisionDeferred || time.Now().Before(scan.RetryAt) {
		return recordDeferredPass(ctx, orch, scan)
	}
	scan.RetryAt = time.Time{}
	scan.PassIssue = ""
	scan.PassErrorCode = ""
	scan.LastRequestID = ""

	// Preserve capacity to save and send results when a provider stalls.
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(a.reviewTimeout)
	}
	work, cancel := context.WithDeadline(ctx, deadline.Add(-2*time.Second))
	defer cancel()
	save := func() error { return a.scans.save(ctx, id, token, scan) }
	before, revision := scan.progressDigest(), scan.ReportRevision
	if err := runRepositoryPass(work, orch, scan, save); err != nil {
		var throttle *core.ToolError
		var provider core.ProviderError
		switch {
		case errors.As(err, &throttle) && throttle.Category == core.CategoryRateLimit:
			scan.recordThrottle(throttle)
		case errors.As(err, &provider) && provider.StatusCode() == http.StatusTooManyRequests:
			scan.PassErrorCode = "REVIEW_MODEL_RATE_LIMITED"
			scan.PassIssue = "The model provider rate-limited this pass. Verified progress is saved."
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			scan.PassIssue = "The pass reached its work deadline."
		case ctx.Err() == nil && !errors.Is(err, errScanStore):
			scan.PassIssue = "A required review operation did not complete. Pending work is saved for another pass."
		default:
			return scan.report(), err
		}
	}
	if scan.ReportRevision == revision {
		scan.finishPass(before)
	}
	if err := save(); err != nil {
		return repositoryReport{}, err
	}
	return scan.report(), nil
}

func (scan *repositoryScan) recordThrottle(throttle *core.ToolError) {
	scan.PassErrorCode = throttle.Code
	scan.PassIssue = "An upstream service rate-limited this pass."
	if seconds, e := strconv.ParseUint(throttle.Details["retry_after"], 10, 31); e == nil && seconds > 0 {
		scan.RetryAt = time.Now().UTC().Add(time.Duration(seconds) * time.Second)
	}
}

func (a *securityAgent) admitRepositoryScan(ctx context.Context, request repositoryReviewRequest, id string) (*repositoryScan, error) {
	var scan *repositoryScan
	if request.ResumeID != "" {
		var err error
		scan, err = a.scans.load(ctx, id)
		if err != nil {
			return nil, err
		}
		if scan.Namespace != a.reads.namespace {
			return nil, errScanMissing
		}
		request.Owner, request.Repo, request.ProfileID = scan.Owner, scan.Repo, scan.Profile.ID
	}
	profile, revisionURL, err := a.resolveReviewProfile(ctx, request.Owner, request.Repo, request.ProfileID, "resolve_repository_revision")
	if err != nil {
		return nil, err
	}
	selector := map[string]any{"profile_id": profile.ID, "repository": profile.Repository}
	if scan == nil {
		selector["use_default_branch"] = true
	} else {
		if scan.Profile != profile {
			return nil, errProfileMissing
		}
		scan.upgradeCheckpoint()
		// The current, exact authorized profile grants access to saved progress.
		// No new source is read until the immutable commit is revalidated.
		if time.Now().Before(scan.RetryAt) {
			return scan, nil
		}
		selector["source_commit_sha"] = scan.SHA
	}
	var receipt revisionReceipt
	if err := a.readMetadata(ctx, revisionURL, selector, &receipt); err != nil {
		var problem *core.ToolError
		if scan != nil && errors.As(err, &problem) && problem.Category == core.CategoryRateLimit {
			scan.revisionDeferred = true
			scan.RetryAt = time.Time{}
			scan.recordThrottle(problem)
			return scan, nil
		}
		return nil, err
	}
	if receipt.profileIdentity != profile || !commitSHA.MatchString(receipt.SHA) {
		return nil, errors.New("repository revision differs from admitted identity")
	}
	if scan != nil {
		if receipt.SHA != scan.SHA || receipt.Ref != "" {
			return nil, errors.New("repository scan revision changed")
		}
		return scan, nil
	}

	branch, ok := strings.CutPrefix(receipt.Ref, "refs/heads/")
	if !ok || branch == "" {
		return nil, errors.New("repository did not return a default branch")
	}
	scope := request.Scope
	if scope == "" {
		scope = "combined"
	}
	return &repositoryScan{Limits: a.limits.effective(), CheckpointVersion: 1, ID: id, Owner: request.Owner, Repo: request.Repo, Namespace: a.reads.namespace,
		Scope: scope, Profile: profile, SHA: receipt.SHA, Branch: branch, Files: []scanFile{}, Findings: []finding{},
		Manifests: []scanManifest{}, Gaps: []gap{}}, nil
}

// Earlier checkpoints retained dispositions but no source ranges or cursors.
func (s *repositoryScan) upgradeCheckpoint() {
	if s.CheckpointVersion != 0 {
		return
	}
	s.CheckpointVersion = 1
	recoverable := func(reason string) bool {
		return strings.HasPrefix(reason, "incomplete source coverage at ") || reason == "repository search or listing has unexamined results" || reason == "the security investigation reached its execution limit"
	}
	for i := range s.Files {
		f := &s.Files[i]
		if f.Kind == "manifest" && isBuildManifest(f.Path) && s.Scope != "dependencies" && (f.Disposition != "pending" || s.Scope == "source") && (f.Mode == "100644" || f.Mode == "100755") {
			if f.Disposition == "partial" {
				f.DependencyGap = f.Reason
			}
			f.Kind, f.Disposition, f.Reason = "source", "pending", ""
		} else if f.Kind == "source" && f.Disposition == "partial" && recoverable(f.Reason) {
			f.Disposition, f.Reason = "pending", ""
		}
	}
	s.Gaps = slices.DeleteFunc(s.Gaps, func(issue gap) bool { return recoverable(issue.Reason) })
}

func (s *repositoryScan) report() repositoryReport {
	counts := map[string]int{"reviewed": 0, "partial": 0, "pending": 0, "skipped": 0}
	incomplete := !s.InventoryDone || len(s.Gaps) != 0
	for _, file := range s.Files {
		counts[file.Disposition]++
		incomplete = incomplete || file.Disposition == "partial"
	}
	r := repositoryReport{ReportRevision: s.ReportRevision, Status: "complete", Questions: append([]reviewQuestion{}, s.Questions...), ScanID: s.ID, Scope: s.Scope, Repository: s.Profile.Repository, RepositoryID: s.Profile.RepositoryID,
		Branch: s.Branch, SHA: s.SHA, InventoryComplete: s.InventoryDone && !s.InventoryLimited, Coverage: "complete", Counts: counts,
		Files: slices.Clone(s.Files), Findings: s.Findings, Manifests: s.Manifests, Gaps: slices.Clone(s.Gaps), RequestID: s.LastRequestID, ErrorCode: s.PassErrorCode}
	if s.Recovery != nil {
		for _, skip := range s.Recovery.NavigationSkips {
			r.Gaps = append(r.Gaps, skip.coverageGap())
			incomplete = true
		}
		if len(s.Recovery.Pages) > 0 {
			r.Gaps = append(r.Gaps, gap{navigationGapPath, "Some pinned searches or listings still need verified continuation pages."})
			incomplete = true
		}
	}
	if s.Scope != "source" && s.InventoryDone {
		if len(s.Manifests) == 0 {
			incomplete = true
			r.Gaps = append(r.Gaps, gap{"(dependencies)", "No supported manifest, lockfile or SBOM has been checked."})
		}
		for i := range r.Files {
			f := &r.Files[i]
			if !missingDependencyEvidence(f.Path, s.Manifests) {
				continue
			}
			incomplete = true
			reason := "Dependency versions could not be checked. Supply a matching lockfile or a resolved SBOM for this module."
			r.Gaps = append(r.Gaps, gap{f.Path, reason})
			if f.Disposition != "pending" {
				counts[f.Disposition]--
				f.Disposition = "partial"
				counts["partial"]++
				f.Reason = strings.TrimSpace(f.Reason + " " + reason)
			}
		}
	}
	r.FindingsTotal = len(r.Findings)
	if r.FindingsTotal > 100 {
		r.Findings = r.Findings[:100]
		r.FindingsTruncated = true
	}
	if len(r.Manifests) > 20 {
		r.Manifests = r.Manifests[:20]
		r.ManifestsTruncated = true
	}
	if s.PassIssue != "" {
		r.Gaps = append(slices.Clone(r.Gaps), gap{"(pass)", s.PassIssue})
		incomplete = true
	}
	if !s.RetryAt.IsZero() {
		r.RetryAt = &s.RetryAt
	}
	if !s.InventoryDone || counts["pending"] != 0 {
		r.ResumeID = s.ID
		incomplete = true
	}
	for _, q := range s.Questions {
		if q.Status != "resolved" {
			r.Gaps = append(r.Gaps, gap{q.Path, q.Question})
			for i := range r.Files {
				f := &r.Files[i]
				if f.Path == q.Path && f.Disposition == "reviewed" {
					counts["reviewed"]--
					counts["partial"]++
					f.Disposition, f.Reason = "partial", q.Question
				}
			}
			incomplete = true
		}
	}
	if len(r.Files) > 120 {
		r.Files = r.Files[:120]
		r.PathsTruncated = true
	}
	if incomplete {
		r.Status = "blocked"
		r.Coverage = "partial"
	}
	if r.ResumeID != "" {
		r.Status = "more_work"
	}
	if s.NoProgressPasses >= s.Limits.effective().NoProgress {
		r.Status, r.ResumeID, r.Coverage = "blocked", "", "partial"
		r.Gaps = append(r.Gaps, gap{"(pass)", "The configured number of passes made no verified progress. Resolve the reported evidence or provider blocker before starting a new scan."})
	}
	return r
}

func scanKind(file string) string {
	base := strings.ToLower(path.Base(file))
	if _, ok := dependencyDeclarations[base]; ok {
		return "source"
	}
	switch base {
	case "pom.xml", "go.mod", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "requirements.txt",
		"poetry.lock", "uv.lock", "pipfile.lock", "gradle.lockfile", "libs.versions.toml", "packages.lock.json",
		"cargo.lock", "composer.lock", "gemfile.lock", "bom.json", "sbom.json", "npm-shrinkwrap.json", "gems.locked", "directory.packages.props":
		return "manifest"
	case "dockerfile", "containerfile", "makefile", "jenkinsfile", ".gitmodules", ".gitignore", ".dockerignore", "mvnw", "gradlew":
		return "source"
	}
	if strings.HasSuffix(base, ".cdx.json") || strings.HasSuffix(base, ".csproj") || strings.HasSuffix(base, ".versions.toml") ||
		strings.HasSuffix(base, ".gradle.lockfile") || (strings.HasSuffix(base, ".txt") && strings.Contains(base, "requirements")) {
		return "manifest"
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".go", ".java", ".kt", ".js", ".jsx", ".ts", ".tsx", ".py", ".rb", ".php", ".cs", ".csproj", ".rs",
		".c", ".cpp", ".h", ".sql", ".cmd", ".bat", ".sh", ".bash", ".ps1", ".yml", ".yaml", ".json", ".xml", ".toml",
		".properties", ".ini", ".conf", ".tf", ".hcl", ".gradle", ".jsp", ".html", ".vue", ".scala":
		return "source"
	default:
		return "other"
	}
}
