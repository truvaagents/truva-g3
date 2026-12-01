package main

import "github.com/truvaagents/truva-g3/core"

func dependencyReviewCapabilities() []core.Capability {
	branch := core.FieldHint{Name: "branch", Type: "string", Description: "Short branch name such as main. Omit when supplying source_commit_sha."}
	sha := core.FieldHint{Name: "source_commit_sha", Type: "string", Description: "Full lowercase 40-character hexadecimal commit SHA. Omit branch when supplying it."}
	head := core.FieldHint{Name: "head_sha", Type: "string", Description: "Full lowercase 40-character hexadecimal head SHA. Supply together with merge_base_sha."}
	base := core.FieldHint{Name: "merge_base_sha", Type: "string", Description: "Full lowercase 40-character hexadecimal merge-base SHA. Supply together with head_sha."}
	targets := []struct {
		name        string
		description string
		fields      []core.FieldHint
	}{
		{reviewCapability, "Compare dependency changes between a pull request's merge base and head. Start with owner, repo and pull_number. Optional head_sha and merge_base_sha must match the current PR.", []core.FieldHint{
			{Name: "pull_number", Type: "integer", Description: "Positive pull request number, required to start a PR review."},
			head, base,
		}},
		{manifestReviewCapability, "Review dependency advisories for one manifest, lockfile or SBOM. Start with owner, repo and path. Supply branch or source_commit_sha, or omit both for the default branch. For a manifest at a PR head, resolve the head with get_pull_request_changes and pass its pull_request.head_sha as source_commit_sha.", []core.FieldHint{
			{Name: "path", Type: "string", Description: "Repository-relative manifest, lockfile or SBOM path, required to start a manifest review."},
			branch, sha,
		}},
		{repositoryReviewCapability, "Review all dependency manifests and available lockfiles or SBOMs in a repository. Start with owner and repo. Supply branch or source_commit_sha, or omit both for the current default branch.", []core.FieldHint{branch, sha}},
		{comparisonCapability, "Compare dependency advisories across two immutable repository revisions. Start with owner, repo, head_sha and merge_base_sha.", []core.FieldHint{head, base}},
	}
	capabilities := make([]core.Capability, 0, len(targets))
	for _, target := range targets {
		// Initial selectors are conditional. An unconditional required field
		// would prevent a resume-only request from satisfying the schema.
		fields := []core.FieldHint{
			{Name: "owner", Type: "string", Description: "GitHub account or organization, required to start a review."},
			{Name: "repo", Type: "string", Description: "GitHub repository name, required to start a review."},
			{Name: "profile_id", Type: "string", Description: "Optional repository profile ID for a new review."},
		}
		fields = append(fields, target.fields...)
		fields = append(fields, core.FieldHint{Name: "resume_id", Type: "string", Description: "Return to this same operation with only the resume_id from its earlier report."})
		capabilities = append(capabilities, core.Capability{
			Name: target.name, Type: core.CapabilityOrchestrator,
			Description: target.description + " Each call returns a synchronous report. To continue remaining work, call this operation with only its resume_id.",
			InputTypes:  []string{"json"}, OutputTypes: []string{"json"},
			InputSummary:  &core.SchemaSummary{OptionalFields: fields},
			OutputSummary: dependencyReviewOutput(),
		})
	}
	return capabilities
}

func dependencyReviewOutput() *core.SchemaSummary {
	return &core.SchemaSummary{
		RequiredFields: []core.FieldHint{
			{Name: "request_id", Type: "string"},
			{Name: "scan_id", Type: "string"},
			{Name: "report_revision", Type: "integer"},
			{Name: "repository", Type: "string"},
			{Name: "source_commit_sha", Type: "string"},
			{Name: "status", Type: "string", Description: "complete, more_work or blocked"},
			{Name: "coverage", Type: "string"},
			{Name: "counts", Type: "object", Description: "Inventory path counts across the reviewed revisions. outside_artifact_scope counts paths outside the selected dependency artifacts. skipped counts in-scope artifacts left unchecked. Per-manifest components_skipped lists unchecked packages."},
			{Name: "findings", Type: "array"},
			{Name: "manifests", Type: "array"},
			{Name: "comparisons", Type: "array"},
			{Name: "gaps", Type: "array"},
		},
		OptionalFields: []core.FieldHint{
			{Name: "report_reused", Type: "boolean", Description: "True when this call returned a saved report. request_id identifies the pass that produced it."},
			{Name: "resume_id", Type: "string"},
			{Name: "retry_at", Type: "string"},
			{Name: "merge_base_sha", Type: "string"},
			{Name: "summary", Type: "string"},
			{Name: "summary_status", Type: "string", Description: "ready or unavailable"},
			{Name: "summary_error", Type: "string"},
		},
	}
}
