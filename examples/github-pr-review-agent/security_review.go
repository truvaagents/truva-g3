package main

import (
	"context"
	"encoding/json"
	"math"
	"path"
	"regexp"
	"strings"

	"github.com/truvaagents/truva-g3/orchestration"
)

const (
	securityReviewer        = "security-review-agent"
	securityCapability      = "review_pull_request_security"
	securityFileLimit       = 100
	securityPatchFileBytes  = 4 << 10
	securityPatchTotalBytes = 16 << 10
)

type securityFile struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previous_path,omitempty"`
	Status       string `json:"status"`
	// Transport patch text literally through orchestration template resolution.
	Patch         []byte `json:"patch_base64,omitempty"`
	PatchComplete bool   `json:"patch_complete"`
}

type securityAssessment struct {
	RequestID    string          `json:"request_id"`
	HeadSHA      string          `json:"head_sha"`
	MergeBaseSHA string          `json:"merge_base_sha"`
	Coverage     string          `json:"coverage"`
	Gaps         []SkippedFile   `json:"gaps"`
	Findings     []ReviewFinding `json:"findings"`
}

func securityScope(bundle PRBundleManifest, focus string) ([]securityFile, bool) {
	files := []securityFile{}
	remaining := securityPatchTotalBytes
	for _, file := range bundle.ChangedFiles {
		if focus != "security" && !sourceSecurityRelevant(file.Path) && (file.PreviousPath == "" || !sourceSecurityRelevant(file.PreviousPath)) {
			continue
		}
		if len(files) == securityFileLimit {
			return files, true
		}
		change := securityFile{Path: file.Path, PreviousPath: file.PreviousPath, Status: file.Status}
		if file.Patch != nil && *file.Patch != "" {
			patch := *file.Patch
			budget := min(remaining, securityPatchFileBytes)
			if len(patch) > budget {
				// Keep whole lines, even when the byte budget falls inside a UTF-8 character.
				patch = patch[:strings.LastIndexByte(patch[:budget], '\n')+1]
			} else {
				change.PatchComplete = file.PatchComplete
			}
			change.Patch = []byte(patch)
			remaining -= len(patch)
		}
		files = append(files, change)
	}
	return files, bundle.InventoryIncomplete
}

func sourceSecurityRelevant(name string) bool {
	switch strings.ToLower(path.Base(name)) {
	case "go.sum", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "npm-shrinkwrap.json", "cargo.lock", "composer.lock",
		"gemfile.lock", "gems.locked", "uv.lock", "poetry.lock", "pipfile.lock", "packages.lock.json", "gradle.lockfile":
		return false
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".rst", ".adoc":
		return false
	}
	return true
}

func (a *PRReviewAgent) securityAvailable(ctx context.Context) bool {
	discovery := a.GetDiscovery()
	if discovery == nil {
		return false
	}
	scoped := investigationDiscovery{Discovery: discovery, namespace: a.Config.Namespace}
	services, err := scoped.FindService(ctx, securityReviewer)
	return err == nil && len(services) > 0
}

func (r *investigationRun) securityArguments() (map[string]any, error) {
	bundle := r.bundle
	files, incomplete := securityScope(bundle, r.securityFocus)
	// Use ordinary JSON trees so the framework can validate and clone the plan.
	inventory, err := json.Marshal(files)
	if err != nil {
		return nil, err
	}
	var changed []any
	if err := json.Unmarshal(inventory, &changed); err != nil {
		return nil, err
	}
	return map[string]any{
		"owner": bundle.Owner, "repo": bundle.Repo, "pull_number": bundle.PullNumber,
		"profile_id": bundle.Profile.ID, "profile_version": bundle.Profile.Version,
		"head_sha": bundle.HeadSHA, "merge_base_sha": bundle.MergeBaseSHA,
		"changed_files": changed, "inventory_incomplete": incomplete,
	}, nil
}

func (r *investigationRun) captureSecurity(step orchestration.StepResult) {
	if !r.delegateSecurity || step.StepID != r.securityStep || step.Capability != securityCapability {
		r.addGap("(security review)", "unexpected specialist dispatch")
		return
	}
	data, err := orchestration.SuccessfulToolData(step)
	if err != nil || !step.Success || step.Skipped {
		return
	}
	var result securityAssessment
	if json.Unmarshal(data, &result) != nil || result.RequestID == "" || result.HeadSHA != r.bundle.HeadSHA ||
		result.MergeBaseSHA != r.bundle.MergeBaseSHA || result.Findings == nil || len(result.Findings) > 100 ||
		len(result.Gaps) > 320 || (result.Coverage != "complete" && result.Coverage != "partial") ||
		(result.Coverage == "complete" && len(result.Gaps) > 0) {
		return
	}
	for _, f := range result.Findings {
		hasPrivateReceipt := f.Sensitive && len(f.EvidenceLineHash) == 64
		if f.Path == "" || f.Line < 1 || (f.Side != "LEFT" && f.Side != "RIGHT") ||
			(f.Severity != "blocking" && f.Severity != "warning" && f.Severity != "info") ||
			math.IsNaN(f.Confidence) || f.Confidence < 0 || f.Confidence > 1 ||
			strings.TrimSpace(f.Claim) == "" || len(f.Claim) > 1500 || strings.TrimSpace(f.Suggestion) == "" || len(f.Suggestion) > 1500 ||
			(strings.TrimSpace(f.Evidence) == "" && !hasPrivateReceipt) {
			return
		}
	}
	r.mu.Lock()
	r.securityResult = &result
	r.mu.Unlock()
}

func (a *PRReviewAgent) verifySecurityFindings(ctx context.Context, bundle *PRBundleManifest, findings []ReviewFinding) ([]ReviewFinding, []SkippedFile) {
	var verified []ReviewFinding
	var gaps []SkippedFile
	for _, f := range findings {
		revision := bundle.HeadSHA
		if f.Side == "LEFT" {
			revision = bundle.MergeBaseSHA
		}
		text := ""
		found := false
		startLine := 1
		for _, file := range bundle.ChangedFiles {
			switch {
			case f.Side == "RIGHT" && file.Path == f.Path && file.SourceRead:
				text, found = file.Source, true
			case f.Side == "LEFT" && file.BeforeRead &&
				(file.PreviousPath == f.Path || (file.PreviousPath == "" && file.Path == f.Path)):
				text, found = file.Before, true
			}
			if found {
				break
			}
		}
		// A finding in a supporting file needs the parent's own pinned read.
		if !found {
			text, found = a.readPinnedEvidence(ctx, bundle.Profile, revision, f)
			startLine = f.Line
		}
		lines := strings.Split(text, "\n")
		offset := f.Line - startLine
		if !found || offset < 0 || offset >= len(lines) || publicationText(f.Path) != f.Path {
			gaps = append(gaps, SkippedFile{publicationText(f.Path), "security finding location could not be verified"})
			continue
		}
		if f.Sensitive && f.EvidenceLineHash != "" {
			if f.EvidenceLineHash != sourceLineDigest(lines[offset]) {
				gaps = append(gaps, SkippedFile{f.Path, "sensitive source line differs from the specialist receipt"})
				continue
			}
			// Keep source local through verification. Only the safe finding is retained.
			f.Evidence = lines[offset]
			f.Claim, f.Suggestion = privateClaim, privateFix
		} else if len(f.Evidence) > 1500 || !quoteStartsOnLine(lines, offset, f.Evidence) {
			gaps = append(gaps, SkippedFile{f.Path, "security finding evidence could not be independently verified"})
			continue
		}
		bundle.ObservedSources = append(bundle.ObservedSources, observedSource{Path: f.Path, Ref: revision, StartLine: startLine, Text: text})
		// Only the parent may assign publication positions.
		f.Inline, f.RelatedAnchor = false, nil
		verified = append(verified, f)
	}
	return verified, gaps
}

func (a *PRReviewAgent) readPinnedEvidence(ctx context.Context, profile RepositoryProfile, revision string, finding ReviewFinding) (string, bool) {
	var receipt struct {
		ProfileID      string `json:"profile_id"`
		ProfileVersion string `json:"profile_version"`
		Revision       string `json:"source_commit_sha"`
		Path           string `json:"path"`
		StartLine      int    `json:"start_line"`
		Text           string `json:"content_text"`
	}
	maxLines := min(strings.Count(finding.Evidence, "\n")+1, 120)
	err := a.ToolClient.callCapability(ctx, "read_repository_file_range", map[string]any{
		"profile_id": profile.ID, "source_commit_sha": revision, "path": finding.Path,
		"start_line": finding.Line, "max_lines": maxLines,
	}, &receipt)
	return receipt.Text, err == nil && receipt.ProfileID == profile.ID && receipt.ProfileVersion == profile.Version &&
		receipt.Revision == revision && receipt.Path == finding.Path && receipt.StartLine == finding.Line && len(receipt.Text) <= 32<<10
}

var findingWords = regexp.MustCompile(`[a-z0-9]+`)

func sameSecurityFinding(general, specialist ReviewFinding) bool {
	if general.Path != specialist.Path || general.Line != specialist.Line || general.Side != specialist.Side {
		return false
	}
	if normalizeClaim(general.Claim) == normalizeClaim(specialist.Claim) {
		return true
	}
	// Exact evidence and the same concrete fix identify an overlap even if the
	// claim was phrased differently. Keep distinct fixes at the same location.
	fix := func(message string) string {
		return strings.Join(findingWords.FindAllString(strings.ToLower(message), -1), " ")
	}
	return strings.TrimSpace(general.Evidence) == strings.TrimSpace(specialist.Evidence) &&
		fix(general.Suggestion) != "" && fix(general.Suggestion) == fix(specialist.Suggestion)
}

// Preserve one real assessment's severity/confidence pair and a usable anchor.
func strongestFinding(a, b ReviewFinding) ReviewFinding {
	rank := func(severity string) int {
		switch severity {
		case "blocking":
			return 2
		case "warning":
			return 1
		}
		return 0
	}
	if rank(b.Severity) > rank(a.Severity) || (b.Severity == a.Severity && b.Confidence > a.Confidence) {
		a, b = b, a
	}
	if a.RelatedAnchor == nil {
		a.RelatedAnchor = b.RelatedAnchor
	}
	a.Inline = a.Inline || b.Inline
	return a
}
