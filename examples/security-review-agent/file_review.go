package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode"

	"github.com/truvaagents/truva-g3/core"
)

const (
	fileReviewCapability = "review_repository_file_security"
	fileReviewPath       = "/api/capabilities/" + fileReviewCapability
)

type fileReviewRequest struct {
	Owner           string `json:"owner"`
	Repo            string `json:"repo"`
	Path            string `json:"path"`
	Branch          string `json:"branch,omitempty"`
	SourceCommitSHA string `json:"source_commit_sha,omitempty"`
	ProfileID       string `json:"profile_id,omitempty"`
}

func (a *securityAgent) registerFileReview() {
	a.RegisterCapability(core.Capability{
		Name: fileReviewCapability, Type: core.CapabilityOrchestrator,
		Handler:     func(w http.ResponseWriter, r *http.Request) { a.serveReview(w, r, fileReviewCapability) },
		Description: "Reviews one source file for existing security issues at a branch or an already pinned commit. Returns findings and coverage synchronously.",
		InputTypes:  []string{"json"}, OutputTypes: []string{"json"},
		InputSummary: &core.SchemaSummary{RequiredFields: []core.FieldHint{
			{Name: "owner", Type: "string", Description: "GitHub repository owner"}, {Name: "repo", Type: "string", Description: "GitHub repository name"},
			{Name: "path", Type: "string", Description: "Repository-relative source file path"},
		}, OptionalFields: []core.FieldHint{
			{Name: "branch", Type: "string", Description: "Short branch name when explicitly requested. Omit to resolve the repository's current default branch."},
			{Name: "source_commit_sha", Type: "string", Description: "Full lowercase SHA from a verified revision in this repository. Omit branch when supplying a commit."},
			{Name: "profile_id", Type: "string", Description: "Configured profile to use when several profiles match the repository"},
		}},
		OutputSummary: reviewOutputSummary(false),
	})
}

func (r fileReviewRequest) valid() bool {
	if !githubName.MatchString(r.Owner) || !githubName.MatchString(r.Repo) || !validPath(r.Path) ||
		strings.IndexFunc(r.Path, unicode.IsControl) >= 0 || len(r.ProfileID) > 200 {
		return false
	}
	if r.SourceCommitSHA != "" {
		return r.Branch == "" && commitSHA.MatchString(r.SourceCommitSHA)
	}
	branch := r.Branch
	if branch == "" {
		return true
	}
	if len("refs/heads/"+branch) > 255 || strings.HasPrefix(branch, "refs/") || strings.HasPrefix(branch, "-") ||
		branch == "@" || strings.HasSuffix(branch, ".") || strings.Contains(branch, "..") || strings.Contains(branch, "@{") ||
		strings.ContainsAny(branch, " ~^:?*[\\") || strings.IndexFunc(branch, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func (a *securityAgent) pinFileReview(ctx context.Context, input *reviewRequest) error {
	file := input.file
	profile, revisionURL, err := a.resolveReviewProfile(ctx, file.Owner, file.Repo, file.ProfileID, "resolve_repository_revision")
	if err != nil {
		return err
	}
	params := map[string]any{"profile_id": profile.ID, "repository": file.Owner + "/" + file.Repo}
	var ref string
	defaultBranch := file.SourceCommitSHA == "" && file.Branch == ""
	switch {
	case file.SourceCommitSHA != "":
		params["source_commit_sha"] = file.SourceCommitSHA
	case defaultBranch:
		params["use_default_branch"] = true
	default:
		ref = "refs/heads/" + file.Branch
		params["ref"] = ref
	}
	var receipt revisionReceipt
	if err := a.readMetadata(ctx, revisionURL, params, &receipt); err != nil {
		return err
	}
	if defaultBranch {
		branch, valid := strings.CutPrefix(receipt.Ref, "refs/heads/")
		updated := *file
		updated.Branch = branch
		if !valid || branch == "" || !updated.valid() {
			return errors.New("default branch receipt is invalid")
		}
		ref = receipt.Ref
		file = &updated
	}
	if receipt.profileIdentity != profile || receipt.Ref != ref || !commitSHA.MatchString(receipt.SHA) ||
		(file.SourceCommitSHA != "" && receipt.SHA != file.SourceCommitSHA) {
		return errors.New("resolved revision differs from admitted repository identity")
	}
	input.Owner, input.Repo = file.Owner, file.Repo
	input.file = file
	input.ProfileID, input.ProfileVersion = profile.ID, profile.Version
	input.HeadSHA = receipt.SHA
	if file.SourceCommitSHA != "" {
		input.repositoryID = profile.RepositoryID
	}
	return nil
}
