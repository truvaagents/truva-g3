package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/examples/github-repository-tool/internal/reviewcontract"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

type proposedFile = reviewcontract.File
type publicationRequest struct {
	ProfileID        string                   `json:"profile_id"`
	ProfileVersion   string                   `json:"profile_version"`
	PublicationKey   string                   `json:"publication_key"`
	SourceSHA        string                   `json:"source_commit_sha"`
	Title            string                   `json:"title"`
	Body             string                   `json:"body"`
	CommitMessage    string                   `json:"commit_message"`
	Files            []proposedFile           `json:"files"`
	ReviewGoal       string                   `json:"review_goal,omitempty"`
	ReviewApproval   *reviewcontract.Approval `json:"review_approval,omitempty"`
	RepositoryViewID string                   `json:"repository_view_id,omitempty"`
}
type publicationResult struct {
	identityResult
	PublicationKey string          `json:"publication_key"`
	SourceSHA      string          `json:"source_commit_sha"`
	Branch         string          `json:"branch"`
	CommitSHA      string          `json:"commit_sha"`
	PR             pullRequestView `json:"pull_request"`
	Disposition    string          `json:"disposition"`
	Replayed       bool            `json:"replayed"`
}
type treeChange struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

func expectedSHA(raw json.RawMessage) (*string, error) {
	if len(raw) == 0 {
		return nil, localError(400, "MISSING_BLOB_EXPECTATION", "files[].expected_blob_sha must be present, using null for a new path")
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var sha string
	if err := json.Unmarshal(raw, &sha); err != nil || !shaPattern.MatchString(sha) {
		return nil, localError(400, "INVALID_BLOB_EXPECTATION", "files[].expected_blob_sha must be null or a full lowercase Git blob SHA")
	}
	return &sha, nil
}

func canonicalPublication(request publicationRequest, repositoryID int64) (string, error) {
	// Sorting is protocol canonicalization only; text bytes are never normalized.
	// Authorization evidence may be renewed without changing the immutable intent.
	// Omitting empty new fields also preserves historical journal fingerprints.
	request.ReviewApproval = nil
	// Freshness can be renewed without changing the historical immutable intent
	// or the exact candidate covered by an independent review approval.
	request.RepositoryViewID = ""
	request.Files = append([]proposedFile(nil), request.Files...)
	for i := range request.Files {
		sha, err := expectedSHA(request.Files[i].ExpectedBlobSHA)
		if err != nil {
			return "", err
		}
		request.Files[i].ExpectedBlobSHA, _ = json.Marshal(sha)
	}
	sort.Slice(request.Files, func(i, j int) bool { return request.Files[i].Path < request.Files[j].Path })
	data, err := json.Marshal(struct {
		RepositoryID int64              `json:"repository_id"`
		Request      publicationRequest `json:"request"`
	}{repositoryID, request})
	if err != nil {
		return "", err
	}
	return hashBytes(data), nil
}

func publicationCandidate(request publicationRequest) reviewcontract.Candidate {
	return reviewcontract.Candidate{ProfileID: request.ProfileID, ProfileVersion: request.ProfileVersion, SourceSHA: request.SourceSHA, ReviewGoal: request.ReviewGoal, Title: request.Title, Body: request.Body, CommitMessage: request.CommitMessage, Files: request.Files}
}

func (t *repositoryTool) verifyPublicationReview(request publicationRequest, p repositoryProfile) error {
	if !p.RequireReview {
		return nil
	}
	if request.ReviewApproval == nil {
		return localError(403, "REVIEW_APPROVAL_REQUIRED", "This profile requires independent review approval for the exact candidate before publication")
	}
	if err := reviewcontract.Verify(publicationCandidate(request), *request.ReviewApproval, t.config.ReviewerID, t.config.ReviewPublicKey); err != nil {
		return localError(403, "REVIEW_APPROVAL_INVALID", "Review approval must match the trusted reviewer and exact current candidate; submit the candidate for independent review")
	}
	return nil
}

func (t *repositoryTool) validatePublication(request publicationRequest, p repositoryProfile) error {
	if request.ProfileVersion != p.Version {
		return localError(409, "PROFILE_CHANGED", "profile_version must match the current configured repository policy")
	}
	if !p.AllowDraftPR {
		return localError(403, "PUBLICATION_DISABLED", "draft publication is disabled for this profile")
	}
	if request.ReviewGoal != "" || p.RequireReview {
		if err := validateMetadata(request.ReviewGoal, "review_goal", t.config.Limits.BodyBytes, false); err != nil {
			return localError(400, "INVALID_REQUEST", err.Error())
		}
	}
	if !shaPattern.MatchString(request.SourceSHA) {
		return localError(400, "INVALID_COMMIT_SHA", "source_commit_sha must be a full lowercase Git commit SHA")
	}
	for _, field := range []struct {
		value, name string
		max         int
		single      bool
	}{{request.PublicationKey, "publication_key", t.config.Limits.KeyBytes, true}, {request.Title, "title", t.config.Limits.TitleBytes, true}, {request.Body, "body", t.config.Limits.BodyBytes, false}, {request.CommitMessage, "commit_message", t.config.Limits.CommitBytes, false}} {
		if err := validateMetadata(field.value, field.name, field.max, field.single); err != nil {
			return localError(400, "INVALID_REQUEST", err.Error())
		}
	}
	if len(request.Files) == 0 || len(request.Files) > t.config.Limits.ChangeFiles {
		return localError(422, "LIMIT_EXCEEDED", fmt.Sprintf("files received %d entries; allowed 1..%d", len(request.Files), t.config.Limits.ChangeFiles))
	}
	total := 0
	paths := make(map[string]struct{}, len(request.Files))
	for _, file := range request.Files {
		if err := validatePath(file.Path, false); err != nil {
			return localError(400, "INVALID_PATH", err.Error())
		}
		if file.Mode != "" {
			if file.Mode != "100644" && file.Mode != "100755" {
				return localError(400, "INVALID_GIT_MODE", "files[].mode must be a regular Git file mode")
			}
			if !slices.Contains(p.FileModePaths, file.Path) {
				return localError(403, "REPOSITORY_SCOPE_DENIED", "file mode changes require an exact configured file_mode_paths entry")
			}
		}
		if file.SourcePath != "" {
			if err := validatePath(file.SourcePath, false); err != nil {
				return localError(400, "INVALID_PATH", "files[].source_path must be a relative UTF-8 Git path")
			}
			if !inScope(file.SourcePath, p.ReadPrefixes) {
				return localError(403, "REPOSITORY_SCOPE_DENIED", "files[].source_path must be within the configured read scope")
			}
		}
		if file.Path == ".github" || strings.HasPrefix(file.Path, ".github/") || !inScope(file.Path, p.WritePrefixes) || !inScope(file.Path, p.ReadPrefixes) {
			return localError(403, "REPOSITORY_SCOPE_DENIED", "publication paths must be readable and writable, outside .github automation")
		}
		if _, err := expectedSHA(file.ExpectedBlobSHA); err != nil {
			return err
		}
		if file.ContentText == nil {
			return localError(400, "INVALID_REQUEST", "files[].content_text is required and must be a string; empty text is valid")
		}
		if err := validateText(*file.ContentText, t.config.Limits.FileBytes); err != nil {
			return localError(422, "UNSUPPORTED_TEXT", fmt.Sprintf("files[].content_text: %s", err))
		}
		if len(*file.ContentText) > t.config.Limits.ChangeBytes-total {
			return localError(422, "LIMIT_EXCEEDED", fmt.Sprintf("combined content exceeds allowed %d bytes", t.config.Limits.ChangeBytes))
		}
		total += len(*file.ContentText)
		if _, exists := paths[file.Path]; exists {
			return localError(400, "CONFLICTING_PATHS", "files contains duplicate or ancestor-conflicting paths")
		}
		paths[file.Path] = struct{}{}
	}
	for _, file := range request.Files {
		for i, char := range file.Path {
			if char == '/' {
				if _, exists := paths[file.Path[:i]]; exists {
					return localError(400, "CONFLICTING_PATHS", "files contains duplicate or ancestor-conflicting paths")
				}
			}
		}
	}
	return nil
}

func publicationArtifacts(record *publicationRecord) map[string]string {
	details := map[string]string{"publication_key": record.Key, "branch": record.Branch, "commit_sha": record.CommitSHA, "source_commit_sha": record.BaseSHA, "retry_mode": "reconcile_only"}
	if record.PRNumber > 0 {
		details["pull_request_number"] = strconv.Itoa(record.PRNumber)
	}
	return details
}
func publicationUnknown(record *publicationRecord, message string) *operationError {
	err := localError(409, "PUBLICATION_OUTCOME_UNKNOWN", message)
	err.Problem.Details = publicationArtifacts(record)
	err.Data = map[string]any{"publication_key": record.Key, "status": "outcome_unknown", "retry_mode": "reconcile_only", "branch": record.Branch, "commit_sha": record.CommitSHA, "pull_request_number": record.PRNumber}
	return err
}
func journalFailure(record *publicationRecord, causes ...error) *operationError {
	err := localError(503, "PUBLICATION_STORE_UNAVAILABLE", "Publication journal is unavailable; inspect known effects before further writes")
	err.cause = errors.Join(causes...)
	if record != nil {
		err.Problem.Details = publicationArtifacts(record)
	}
	return err
}

// Keep raw Go error identity and existing diagnostics while adding the facts
// observed by this invocation. An allocated ref name is not proof it exists.
func publicationFailure(err error, record *publicationRecord, stage string, branchConfirmed, commitJournaled bool, ctx context.Context, limit int) error {
	if err == nil {
		return nil
	}
	classified := classifyOperationError(err, true)
	problem := *classified
	problem.cause = err
	problem.Problem.Details = make(map[string]string, len(classified.Problem.Details)+10)
	for key, value := range classified.Problem.Details {
		problem.Problem.Details[key] = value
	}
	details := problem.Problem.Details
	details["failed_stage"] = stage
	if budget, _ := ctx.Value(invocationKey{}).(*invocationBudget); budget != nil {
		details["github_requests"] = strconv.FormatInt(budget.calls.Load(), 10)
		details["github_request_limit"] = strconv.Itoa(limit)
	}
	if record != nil {
		for key, value := range publicationArtifacts(record) {
			details[key] = value
		}
		details["branch_state"] = "allocated_not_confirmed"
		if branchConfirmed {
			details["branch_state"] = "confirmed"
		}
		details["commit_state"] = "not_confirmed"
		if record.CommitSHA != "" {
			details["commit_state"] = "created_not_journaled"
			if commitJournaled {
				details["commit_state"] = "journaled"
			}
		}
		details["pr_state"] = "not_attempted"
		if record.PRAttempted {
			details["pr_state"] = "attempted_outcome_unconfirmed"
		}
		if record.PRNumber > 0 {
			details["pr_state"] = "observed_reference"
		}
		if !record.PRAttempted && record.PRNumber == 0 {
			details["retry_mode"] = "reuse_exact_publication_inputs"
		}
		if problem.Data == nil {
			// Keep pre-existing structured error data (such as duplicate evidence).
			data := make(map[string]string, len(details))
			for key, value := range details {
				data[key] = value
			}
			problem.Data = data
		}
	}
	return &problem
}

func (t *repositoryTool) checkPublicationBudget(ctx context.Context, files int) error {
	budget, _ := ctx.Value(invocationKey{}).(*invocationBudget)
	if budget == nil {
		return nil
	}
	// Known normal-path work after read validation: each blob, tree, commit,
	// branch GET + possible POST, mutable base recheck, PR lookup and PR POST.
	// Additional pages, retries and uncertain-write reconciliation still consume
	// the hard allowance; this preflight is not a distributed transaction.
	const otherRequests = 7
	remaining := int64(t.config.Limits.GitHubRequests) - budget.calls.Load()
	if remaining < int64(files) || remaining-int64(files) < otherRequests {
		return invocationCapacityError(budget.calls.Load(), t.config.Limits.GitHubRequests, "before_git_writes", files+otherRequests)
	}
	telemetry.AddSpanEvent(ctx, "repository.publication.budget_checked",
		attribute.String("request_id", core.GetRequestID(ctx)),
		attribute.Int64("github_requests", budget.calls.Load()),
		attribute.Int("github_request_limit", t.config.Limits.GitHubRequests),
		attribute.Int("known_remaining_requests", files+otherRequests))
	return nil
}

func (t *repositoryTool) publication(ctx context.Context, request publicationRequest) (out any, returnedErr error) {
	var record *publicationRecord
	stage := "validate_request"
	branchConfirmed, commitJournaled := false, false
	recordVisible := false
	createdBlobs, createdTree := 0, ""
	defer func() {
		var visible *publicationRecord
		if recordVisible {
			visible = record
		}
		returnedErr = publicationFailure(returnedErr, visible, stage, branchConfirmed, commitJournaled, ctx, t.config.Limits.GitHubRequests)
		var problem *operationError
		if errors.As(returnedErr, &problem) {
			if createdBlobs > 0 {
				problem.Problem.Details["new_blob_objects_confirmed"] = strconv.Itoa(createdBlobs)
			}
			if createdTree != "" {
				problem.Problem.Details["new_tree_sha"] = createdTree
			}
		}
	}()
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(request.PublicationKey) == "" {
		return nil, localError(400, "INVALID_REQUEST", "publication_key is required")
	}
	if t.store == nil {
		return nil, localError(503, "PUBLICATION_STORE_UNAVAILABLE", "A verified durable publication journal is required")
	}
	stage = "load_publication"
	record, err = t.store.Load(ctx, request.PublicationKey)
	if err != nil {
		return nil, journalFailure(nil)
	}
	if record != nil {
		commitJournaled = record.CommitSHA != ""
		stage = "validate_recorded_intent"
		fingerprint, err := canonicalPublication(request, record.RepositoryID)
		if err != nil {
			return nil, err
		}
		if fingerprint != record.Fingerprint {
			return nil, localError(409, "IDEMPOTENCY_CONFLICT", "publication_key already belongs to a different immutable request")
		}
		if record.ProfileID != p.ID || record.RepositoryID != p.RepositoryID {
			return nil, localError(403, "REPOSITORY_SCOPE_DENIED", "recorded publication repository is no longer configured for this profile")
		}
		recordVisible = true
		stage = "check_repository_identity"
		if err = t.checkIdentity(ctx, p); err != nil {
			return nil, err
		}
		if record.PRAttempted || record.PRNumber > 0 {
			stage = "reconcile_publication"
			return t.reconcileRecordedPublication(ctx, p, record)
		}
	}
	stage = "validate_publication"
	if err = t.validatePublication(request, p); err != nil {
		return nil, err
	}
	stage = "verify_review_approval"
	if err = t.verifyPublicationReview(request, p); err != nil {
		return nil, err
	}
	stage = "validate_publication_inputs"
	inputPayload, err := publicationInputPayload(request, t.config.Limits.RequestBytes)
	if err != nil {
		return nil, err
	}
	if !validRepositoryViewID(request.RepositoryViewID) {
		return nil, localError(400, "REPOSITORY_VIEW_REQUIRED", "Supply repository_view_id from a complete current list_open_pull_requests response before new publication")
	}
	stage = "check_repository_identity"
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	stage = "check_journal_policy"
	if err = t.store.CheckPolicy(ctx); err != nil {
		return nil, journalFailure(record)
	}
	stage = "read_base"
	base, err := t.branchSHA(ctx, p)
	if err != nil {
		return nil, err
	}
	if base != request.SourceSHA {
		return nil, staleBase(request.SourceSHA, base)
	}
	stage = "read_source_tree"
	root, err := t.rootTree(ctx, p, base)
	if err != nil {
		return nil, err
	}
	changes := make([]treeChange, 0, len(request.Files))
	different := false
	stage = "check_file_preconditions"
	for _, file := range request.Files {
		expected, err := expectedSHA(file.ExpectedBlobSHA)
		if err != nil {
			return nil, err
		}
		current, err := t.entry(ctx, p, root, file.Path)
		if err != nil {
			return nil, err
		}
		mode := "100644"
		if expected == nil && current != nil {
			return nil, localError(409, "FILE_PRECONDITION_FAILED", "a proposed new path already exists at the pinned base")
		}
		if expected != nil {
			if current == nil || current.SHA != *expected {
				return nil, localError(409, "FILE_PRECONDITION_FAILED", "files[].expected_blob_sha does not match the pinned file")
			}
			text, err := t.readBlob(ctx, p, *current)
			if err != nil {
				return nil, err
			}
			mode = current.Mode
			if text != *file.ContentText {
				different = true
			}
		} else {
			different = true
		}
		if file.Mode != "" && file.Mode != mode {
			different = true
			mode = file.Mode
		}
		changes = append(changes, treeChange{Path: file.Path, Mode: mode, Type: "blob"})
	}
	if !different {
		return nil, localError(422, "NO_CHANGES", "all proposed files already have the supplied content and mode")
	}
	// Pure precondition failures do not reserve a key. Its immutable intent is
	// first recorded after all validation, before the first GitHub mutation.
	if record == nil {
		stage = "record_publication_intent"
		fingerprint, err := canonicalPublication(request, p.RepositoryID)
		if err != nil {
			return nil, err
		}
		seed := &publicationRecord{Key: request.PublicationKey, Fingerprint: fingerprint, ProfileID: p.ID, ProfileVersion: p.Version, Repository: p.Repository, RepositoryID: p.RepositoryID, BaseBranch: p.BaseBranch, BaseSHA: request.SourceSHA, Branch: p.BranchPrefix + hashBytes([]byte(request.PublicationKey)), AuthorName: t.config.AuthorName, AuthorEmail: t.config.AuthorEmail, CommitDate: time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)}
		record, err = t.store.Create(ctx, seed, t.config.Limits.PublicationRecords)
		if err != nil {
			return nil, journalFailure(seed)
		}
		if record == nil || record.Fingerprint != fingerprint {
			return nil, localError(409, "IDEMPOTENCY_CONFLICT", "publication_key was concurrently reserved for a different request")
		}
		recordVisible = true
		commitJournaled = record.CommitSHA != ""
		if record.PRAttempted || record.PRNumber > 0 {
			stage = "reconcile_publication"
			return t.reconcileRecordedPublication(ctx, p, record)
		}
	}
	stage = "retain_publication_inputs"
	if err = t.retainPublicationInputs(ctx, record, inputPayload); err != nil {
		return nil, err
	}
	owner, err := newPublicationScopeToken()
	if err != nil {
		return nil, err
	}
	leaseTTL := publicationOwnerTTL(t.config.Limits.OperationTimeout)
	stage = "acquire_publication_scope"
	if err = t.store.BeginScope(ctx, p, record, owner, leaseTTL); err != nil {
		return nil, err
	}
	telemetry.AddSpanEvent(ctx, "repository.publication.coordination", attribute.String("request_id", core.GetRequestID(ctx)), attribute.String("status", "acquired"))
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.config.Limits.OperationTimeout)
		defer cancel()
		if err := t.store.FinishScope(cleanup, p, record, owner, returnedErr == nil && out != nil); err != nil {
			// A confirmed remote effect and successful coordination are distinct.
			// Preserve the original failure through Go error identity, and refuse
			// to report a completed effect if durable cleanup could not commit.
			out = nil
			returnedErr = errors.Join(returnedErr, err)
			telemetry.RecordSpanError(ctx, err)
			telemetry.AddSpanEvent(ctx, "repository.publication.coordination", attribute.String("request_id", core.GetRequestID(ctx)), attribute.String("status", "completion_failed"))
		} else {
			status := "attempt_finished"
			if returnedErr == nil && out != nil {
				status = "publication_recorded"
			}
			telemetry.AddSpanEvent(ctx, "repository.publication.coordination", attribute.String("request_id", core.GetRequestID(ctx)), attribute.String("status", status))
		}
	}()
	stage = "check_repository_view"
	if err = t.checkPublicationView(ctx, p, request, record); err != nil {
		return nil, err
	}
	stage = "before_git_writes"
	if err = t.checkPublicationBudget(ctx, len(request.Files)); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, publicationWriteOwnerKey{}, publicationWriteOwner{Profile: p, Record: record, Owner: owner, TTL: leaseTTL})
	// Each mutation is gated by current durable journal health. Git objects are
	// content-addressed; repeating these exact objects does not advance a branch.
	for i, file := range request.Files {
		stage = "create_blob"
		var blob struct {
			SHA string `json:"sha"`
		}
		if err = t.publicationWrite(ctx, record, p, "/git/blobs", map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(*file.ContentText))}, &blob); err != nil {
			return nil, err
		}
		if !shaPattern.MatchString(blob.SHA) {
			return nil, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned an invalid created blob SHA")
		}
		createdBlobs++
		changes[i].SHA = blob.SHA
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	stage = "create_tree"
	if err = t.publicationWrite(ctx, record, p, "/git/trees", map[string]any{"base_tree": root, "tree": changes}, &tree); err != nil {
		return nil, err
	}
	if !shaPattern.MatchString(tree.SHA) {
		return nil, localError(502, "UPSTREAM_INVALID_RESPONSE", "GitHub returned an invalid created tree SHA")
	}
	createdTree = tree.SHA
	author := map[string]string{"name": record.AuthorName, "email": record.AuthorEmail, "date": record.CommitDate}
	var commit struct {
		SHA string `json:"sha"`
	}
	stage = "create_commit"
	if err = t.publicationWrite(ctx, record, p, "/git/commits", map[string]any{"message": request.CommitMessage, "tree": tree.SHA, "parents": []string{record.BaseSHA}, "author": author, "committer": author}, &commit); err != nil {
		return nil, err
	}
	if !shaPattern.MatchString(commit.SHA) || (record.CommitSHA != "" && record.CommitSHA != commit.SHA) {
		return nil, localError(409, "PUBLICATION_STATE_CONFLICT", "created commit does not match the immutable publication record")
	}
	record.CommitSHA = commit.SHA
	stage = "journal_commit"
	if err = t.store.SetCommit(ctx, record.Key, record.Fingerprint, commit.SHA); err != nil {
		return nil, journalFailure(record)
	}
	commitJournaled = true
	stage = "ensure_branch"
	if err = t.ensurePublicationBranch(ctx, p, record); err != nil {
		return nil, err
	}
	branchConfirmed = true
	stage = "recheck_base"
	base, err = t.branchSHA(ctx, p)
	if err != nil {
		return nil, err
	}
	if base != record.BaseSHA {
		return nil, staleBase(record.BaseSHA, base)
	}
	stage = "find_publication_pr"
	existing, err := t.findPublicationPR(ctx, p, record)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		stage = "record_existing_pr"
		record.PRNumber = existing.Number
		if _, err = t.store.ClaimPR(ctx, record.Key, record.Fingerprint); err != nil {
			return nil, journalFailure(record)
		}
		if err = t.store.SetPR(ctx, record.Key, record.Fingerprint, existing.Number); err != nil {
			return nil, journalFailure(record)
		}
		record.PRAttempted = true
		return publicationReceipt(p, record, *existing, "existing", true), nil
	}
	stage = "claim_pr_attempt"
	winner, err := t.store.ClaimPR(ctx, record.Key, record.Fingerprint)
	if err != nil {
		return nil, journalFailure(record)
	}
	// Both outcomes confirm the monotonic journal marker. A losing worker must
	// report read-only recovery even if its earlier local snapshot was pre-PR.
	record.PRAttempted = true
	if !winner {
		return t.reconcilePublication(ctx, p, record)
	}
	stage = "create_draft_pr"
	var pr githubPR
	if err = t.publicationWrite(ctx, record, p, "/pulls", map[string]any{"title": request.Title, "body": request.Body, "head": record.Branch, "base": record.BaseBranch, "draft": true}, &pr); err != nil {
		// No error branch can resend this POST. A later identical request only reads.
		if found, findErr := t.findPublicationPR(ctx, p, record); findErr == nil && found != nil {
			if saveErr := t.store.SetPR(ctx, record.Key, record.Fingerprint, found.Number); saveErr != nil {
				return nil, journalFailure(record)
			}
			return publicationReceipt(p, record, *found, "existing", true), nil
		}
		return nil, publicationUnknown(record, "Draft PR creation did not produce a confirmed result; reuse the same request for read-only reconciliation")
	}
	if pr.Number > 0 {
		record.PRNumber = pr.Number
		stage = "journal_pr_receipt"
		if err = t.store.SetPR(ctx, record.Key, record.Fingerprint, pr.Number); err != nil {
			return nil, journalFailure(record)
		}
	}
	if err = verifyPublicationPR(p, record, pr); err != nil {
		return nil, err
	}
	if !pr.Draft {
		return nil, publicationUnknown(record, "GitHub did not confirm draft state; inspect the recorded PR")
	}
	return publicationReceipt(p, record, pr, "created", false), nil
}

func staleBase(expected, actual string) *operationError {
	err := localError(409, "STALE_BASE", "Read the current configured base branch before proposing changes")
	err.Problem.Details = map[string]string{"field": "source_commit_sha", "received": expected, "current": actual}
	return err
}

func (t *repositoryTool) publicationWrite(ctx context.Context, record *publicationRecord, p repositoryProfile, suffix string, input, out any) error {
	owner, ok := ctx.Value(publicationWriteOwnerKey{}).(publicationWriteOwner)
	if !ok || owner.Record == nil || record == nil || owner.Record.Key != record.Key || owner.Record.Fingerprint != record.Fingerprint || owner.Profile.RepositoryID != p.RepositoryID || owner.Profile.BaseBranch != p.BaseBranch {
		return localError(409, "PUBLICATION_COORDINATION_PENDING", "A current repository publication owner is required before a GitHub write")
	}
	if err := t.store.CheckScope(ctx, p, record, owner.Owner, owner.TTL); err != nil {
		return err
	}
	if err := t.store.CheckPolicy(ctx); err != nil {
		return journalFailure(record)
	}
	_, err := t.github.Do(ctx, http.MethodPost, repoPath(p)+suffix, nil, input, out)
	if err != nil {
		return withPublicationArtifacts(err, record)
	}
	return nil
}

func withPublicationArtifacts(err error, record *publicationRecord) *operationError {
	classified := classifyOperationError(err, true)
	problem := *classified
	problem.cause = err
	problem.Problem.Details = make(map[string]string, len(classified.Problem.Details)+6)
	for key, value := range classified.Problem.Details {
		problem.Problem.Details[key] = value
	}
	for key, value := range publicationArtifacts(record) {
		problem.Problem.Details[key] = value
	}
	return &problem
}

func (t *repositoryTool) ensurePublicationBranch(ctx context.Context, p repositoryProfile, record *publicationRecord) error {
	endpoint := repoPath(p) + "/git/ref/heads/" + escapedRef(record.Branch)
	var ref gitReference
	_, err := t.github.Do(ctx, http.MethodGet, endpoint, nil, nil, &ref)
	if err != nil {
		var upstream *githubError
		if !errors.As(err, &upstream) || upstream.Status != 404 {
			return err
		}
		if err = t.publicationWrite(ctx, record, p, "/git/refs", map[string]string{"ref": "refs/heads/" + record.Branch, "sha": record.CommitSHA}, &ref); err != nil {
			// Exact-ref lookup reconciles a successful-but-unacknowledged creation.
			if _, readErr := t.github.Do(ctx, http.MethodGet, endpoint, nil, nil, &ref); readErr != nil {
				return err
			}
		}
	}
	if ref.Ref != "refs/heads/"+record.Branch || ref.Object.Type != "commit" || ref.Object.SHA != record.CommitSHA {
		problem := localError(409, "BRANCH_CONFLICT", "publication branch already points at different work; it will not be overwritten")
		problem.Problem.Details = publicationArtifacts(record)
		return problem
	}
	return nil
}

func verifyPublicationPR(p repositoryProfile, record *publicationRecord, pr githubPR) error {
	if pr.Number <= 0 || pr.Base.Repo == nil || pr.Head.Repo == nil || pr.Base.Repo.ID != record.RepositoryID || pr.Head.Repo.ID != record.RepositoryID || p.RepositoryID != record.RepositoryID || pr.Base.Ref != record.BaseBranch || pr.Head.Ref != record.Branch || pr.Head.SHA != record.CommitSHA || !strings.HasPrefix(pr.URL, "https://github.com/") {
		problem := localError(409, "PUBLICATION_STATE_CONFLICT", "observed PR does not match recorded repository, refs or commit")
		problem.Problem.Details = publicationArtifacts(record)
		return problem
	}
	return nil
}

func (t *repositoryTool) findPublicationPR(ctx context.Context, p repositoryProfile, record *publicationRecord) (*githubPR, error) {
	if record.PRNumber > 0 {
		pr, err := t.getPR(ctx, p, record.PRNumber)
		if err != nil {
			return nil, err
		}
		if err = verifyPublicationPR(p, record, pr); err != nil {
			return nil, err
		}
		return &pr, nil
	}
	endpoint := repoPath(p) + "/pulls"
	owner := strings.Split(p.Repository, "/")[0]
	var found *githubPR
	for page := 1; ; page++ {
		var prs []githubPR
		headers, err := t.github.Do(ctx, http.MethodGet, endpoint, url.Values{"state": {"all"}, "base": {record.BaseBranch}, "head": {owner + ":" + record.Branch}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}, nil, &prs)
		if err != nil {
			return nil, err
		}
		for _, pr := range prs {
			if err = verifyPublicationPR(p, record, pr); err != nil {
				return nil, err
			}
			if found != nil {
				return nil, localError(409, "PUBLICATION_STATE_CONFLICT", "multiple PRs match the publication branch; no candidate was selected")
			}
			copy := pr
			found = &copy
		}
		more, err := nextPage(headers, endpoint)
		if err != nil {
			return nil, err
		}
		if !more {
			return found, nil
		}
	}
}

func (t *repositoryTool) reconcilePublication(ctx context.Context, p repositoryProfile, record *publicationRecord) (any, error) {
	pr, err := t.findPublicationPR(ctx, p, record)
	if err != nil {
		return nil, withPublicationArtifacts(err, record)
	}
	if pr == nil {
		return nil, publicationUnknown(record, "No matching PR is currently observable; absence does not prove the prior POST failed")
	}
	if record.PRNumber == 0 {
		if err = t.store.SetPR(ctx, record.Key, record.Fingerprint, pr.Number); err != nil {
			return nil, journalFailure(record)
		}
		record.PRNumber = pr.Number
	}
	return publicationReceipt(p, record, *pr, "existing", true), nil
}

func publicationReceipt(p repositoryProfile, record *publicationRecord, pr githubPR, disposition string, replayed bool) publicationResult {
	identity := profileIdentity(p)
	identity.ProfileVersion = record.ProfileVersion
	return publicationResult{identityResult: identity, PublicationKey: record.Key, SourceSHA: record.BaseSHA, Branch: record.Branch, CommitSHA: record.CommitSHA, PR: viewPR(pr), Disposition: disposition, Replayed: replayed}
}
