package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/examples/github-repository-tool/internal/reviewcontract"
)

type failingInputStore struct {
	publicationStore
	err error
}

func (store failingInputStore) RetainInputs(context.Context, *publicationRecord, string, []byte, int) error {
	return store.err
}

func TestPublicationInputRetentionFailureStopsBeforeAllGitHubWrites(t *testing.T) {
	tool, api, request, _ := reviewedPublicationFixture(t)
	sentinel := errors.New("input journal fsync unavailable")
	tool.store = failingInputStore{publicationStore: tool.store, err: sentinel}
	_, err := tool.publication(invocationContext(context.Background()), request)
	if !errors.Is(err, sentinel) || api.posts != 0 || api.ref != "" || classifyOperationError(err, true).Problem.Details["failed_stage"] != "retain_publication_inputs" {
		t.Fatalf("retention failure crossed effect boundary or lost identity: posts=%d error=%v", api.posts, err)
	}
}

func TestPublicationInputsRejectEncodedSizeBeforeReservingAKey(t *testing.T) {
	tool, api, request, _ := reviewedPublicationFixture(t)
	tool.config.Limits.RequestBytes = 1
	_, err := tool.publication(invocationContext(context.Background()), request)
	record, loadErr := tool.store.Load(context.Background(), request.PublicationKey)
	if readProblemCode(err) != "PUBLICATION_INPUTS_TOO_LARGE" || record != nil || loadErr != nil || api.posts != 0 {
		t.Fatalf("oversize retained bytes reserved a key or mutated GitHub: record=%#v error=%v load=%v", record, err, loadErr)
	}
}

func TestGitHubAllowanceRolloutChangesPolicyAndRefusesOldApprovedIntent(t *testing.T) {
	tool, api, request, privateKey := reviewedPublicationFixture(t)
	tool.config.Limits.GitHubRequests = 37
	profile := tool.profiles[request.ProfileID]
	profile.setVersion(tool.config)
	tool.profiles[profile.ID] = profile
	request.ProfileVersion = profile.Version
	approval, err := reviewcontract.Sign(publicationCandidate(request), tool.config.ReviewerID, "before-budget-rollout", privateKey, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	request.ReviewApproval = &approval
	refreshPublicationView(t, tool, &request)
	ctx := invocationContext(context.Background())
	ctx.Value(invocationKey{}).(*invocationBudget).calls.Store(31)
	if _, err := tool.publication(ctx, request); readProblemCode(err) != "UPSTREAM_REQUEST_BUDGET" || api.posts != 0 {
		t.Fatalf("pre-rollout known-insufficient fixture did not stop before effects: %v", err)
	}
	// Production startup repins a version from the complete current config.
	// Capacity tuning is intentionally policy-changing, not an in-place budget
	// adjustment that authorizes the old signed candidate under new policy.
	tool.config.Limits.GitHubRequests = 250
	profile.setVersion(tool.config)
	tool.profiles[profile.ID] = profile
	if profile.Version == request.ProfileVersion {
		t.Fatal("allowance rollout did not change the effective profile identity")
	}
	if _, err := tool.publication(invocationContext(context.Background()), request); readProblemCode(err) != "PROFILE_CHANGED" || api.posts != 0 {
		t.Fatalf("old approved inputs gained new-policy write authority: %v", err)
	}
	retained, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey})
	if err != nil || retained.(publicationInputsResult).ProfileMatchesCurrent || retained.(publicationInputsResult).Inputs.ProfileVersion != request.ProfileVersion || api.posts != 0 {
		t.Fatalf("rollout altered historical inputs or concealed reauthorization requirement: %#v %v", retained, err)
	}
	renewed := request
	renewed.ProfileVersion = profile.Version
	if err := tool.verifyPublicationReview(renewed, profile); readProblemCode(err) != "REVIEW_APPROVAL_INVALID" {
		t.Fatalf("old approval authorized a caller-rewritten current profile: %v", err)
	}
	// Reconciliation remains available under the original key, without writes.
	if _, err := tool.reconcileRepositoryPublication(invocationContext(context.Background()), reconciliationRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey}); err != nil || api.posts != 0 {
		t.Fatalf("old intent could not be inspected read-only after rollout: %v", err)
	}
}

func TestRetainedApprovedInputsRecoverExactBytesAndRenewedProof(t *testing.T) {
	tool, api, request, privateKey := reviewedPublicationFixture(t)
	// Read validation succeeds, then known-work preflight refuses all writes.
	tool.config.Limits.GitHubRequests = 1
	for attempt := range 2 {
		_, err := tool.publication(invocationContext(context.Background()), request)
		if readProblemCode(err) != "UPSTREAM_REQUEST_BUDGET" || api.posts != 0 {
			t.Fatalf("pre-PR retention fixture failed: %v", err)
		}
		value, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey})
		if err != nil {
			t.Fatal(err)
		}
		retained := value.(publicationInputsResult)
		got, _ := json.Marshal(retained.Inputs)
		want, _ := json.Marshal(request)
		if string(got) != string(want) || !retained.NeedsFreshView || !retained.ProfileMatchesCurrent || !validPublicationInputID(retained.BundleID) {
			t.Fatalf("retained request was reconstructed or authorization understated: %#v", retained)
		}
		if err := reviewcontract.Verify(publicationCandidate(retained.Inputs), *retained.Inputs.ReviewApproval, tool.config.ReviewerID, tool.config.ReviewPublicKey); err != nil {
			t.Fatalf("retrieved exact approval no longer verifies: %v", err)
		}
		if attempt == 0 {
			approval, err := reviewcontract.Sign(publicationCandidate(request), tool.config.ReviewerID, "renewed-review-execution", privateKey, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			request.ReviewApproval = &approval
		}
	}
	// Changing a candidate cannot silently become another bundle of this key.
	changed := request
	changed.Title += " changed"
	if _, err := tool.publication(invocationContext(context.Background()), changed); readProblemCode(err) != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("changed candidate shared the old immutable intent: %v", err)
	}
	tool.config.Limits.GitHubRequests = 250
	value, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey})
	if err != nil {
		t.Fatal(err)
	}
	retained := value.(publicationInputsResult)
	if _, err := tool.publication(invocationContext(context.Background()), retained.Inputs); err != nil || api.prPosts != 1 {
		t.Fatalf("exact recovered inputs could not publish once: %v", err)
	}
}

func TestPublicationInputRetrievalScopeLegacyAndPolicyChange(t *testing.T) {
	tool, api, request, _ := reviewedPublicationFixture(t)
	tool.config.Limits.GitHubRequests = 1
	if _, err := tool.publication(invocationContext(context.Background()), request); readProblemCode(err) != "UPSTREAM_REQUEST_BUDGET" {
		t.Fatal(err)
	}
	p := tool.profiles[request.ProfileID]
	p.Version = "new-policy"
	p.AllowDraftPR = false
	tool.profiles[p.ID] = p
	tool.config.ReviewPublicKey = nil
	value, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: p.ID, PublicationKey: request.PublicationKey})
	if err != nil || value.(publicationInputsResult).ProfileMatchesCurrent || value.(publicationInputsResult).Inputs.ProfileVersion != request.ProfileVersion || api.posts != 0 {
		t.Fatalf("read-only historical inputs gained authority or were rewritten: %#v %v", value, err)
	}
	if _, err := tool.publication(invocationContext(context.Background()), value.(publicationInputsResult).Inputs); readProblemCode(err) != "PROFILE_CHANGED" || api.posts != 0 {
		t.Fatalf("retrieval bypassed current write policy: %v", err)
	}
	p.ReadPrefixes = []string{"translations"}
	tool.profiles[p.ID] = p
	if _, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: p.ID, PublicationKey: request.PublicationKey}); readProblemCode(err) != "REPOSITORY_SCOPE_DENIED" {
		t.Fatalf("revoked source read scope still exposed retained inputs: %v", err)
	}
	p.ReadPrefixes = []string{"."}
	other := p
	other.ID = "other-profile"
	tool.profiles[other.ID] = other
	if _, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: other.ID, PublicationKey: request.PublicationKey}); readProblemCode(err) != "REPOSITORY_SCOPE_DENIED" {
		t.Fatalf("another profile exposed retained inputs: %v", err)
	}
	legacy := &publicationRecord{Key: "historical-no-inputs", Fingerprint: "legacy", ProfileID: p.ID, Repository: p.Repository, RepositoryID: p.RepositoryID, Branch: "content/historical", BaseSHA: request.SourceSHA}
	if _, err := tool.store.Create(context.Background(), legacy, 10); err != nil {
		t.Fatal(err)
	}
	_, err = tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: p.ID, PublicationKey: legacy.Key})
	problem := classifyOperationError(err, false)
	if problem.Problem.Code != "PUBLICATION_INPUTS_UNAVAILABLE" || problem.Problem.Details["branch"] != legacy.Branch || problem.Problem.Retryable {
		t.Fatalf("legacy gap was hidden or reconstructed: %#v", problem)
	}
}

func TestPublicationInputRetrievalRejectsInvalidOrCorruptReferences(t *testing.T) {
	tool, _, request, _ := reviewedPublicationFixture(t)
	tool.config.Limits.GitHubRequests = 1
	if _, err := tool.publication(invocationContext(context.Background()), request); readProblemCode(err) != "UPSTREAM_REQUEST_BUDGET" {
		t.Fatal(err)
	}
	for _, test := range []struct {
		request publicationInputsRequest
		code    string
	}{
		{publicationInputsRequest{ProfileID: request.ProfileID}, "INVALID_REQUEST"},
		{publicationInputsRequest{ProfileID: "unknown", PublicationKey: request.PublicationKey}, "UNKNOWN_PROFILE"},
		{publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: "absent"}, "PUBLICATION_NOT_FOUND"},
		{publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey, BundleID: "not-a-reference"}, "INVALID_REQUEST"},
		{publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey, BundleID: publicationInputID([]byte("absent"))}, "PUBLICATION_INPUTS_UNAVAILABLE"},
	} {
		if _, err := tool.getPublicationInputs(invocationContext(context.Background()), test.request); readProblemCode(err) != test.code {
			t.Fatalf("expected %s for %#v, got %v", test.code, test.request, err)
		}
	}
	tool.config.Limits.RequestBytes = 1
	if _, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey}); readProblemCode(err) != "PUBLICATION_INPUTS_TOO_LARGE" {
		t.Fatalf("current read bound was bypassed: %v", err)
	}
	tool.config.Limits.RequestBytes = defaultLimits().RequestBytes
	store := tool.store.(*redisPublicationStore)
	record, err := store.Load(context.Background(), request.PublicationKey)
	if err != nil {
		t.Fatal(err)
	}
	// A valid content address alone cannot associate another candidate with the
	// publication. The retrieval boundary checks the original intent too.
	changed := request
	changed.Title += " altered"
	payload, _ := json.Marshal(changed)
	if err := store.RetainInputs(context.Background(), record, publicationInputID(payload), payload, 16); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.getPublicationInputs(invocationContext(context.Background()), publicationInputsRequest{ProfileID: request.ProfileID, PublicationKey: request.PublicationKey}); readProblemCode(err) != "PUBLICATION_INPUTS_INVALID" {
		t.Fatalf("stored data for another intent was accepted: %v", err)
	}
}

func reviewedPublicationFixture(t *testing.T) (*repositoryTool, *publicationAPI, publicationRequest, ed25519.PrivateKey) {
	t.Helper()
	tool, api, request := publicationFixture(t)
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tool.config.ReviewerID = "independent-reviewer"
	tool.config.ReviewPublicKey = publicKey
	p := tool.profiles[request.ProfileID]
	p.RequireReview = true
	p.Version = strings.Repeat("1", 64)
	tool.profiles[p.ID] = p
	request.ProfileVersion = p.Version
	request.ReviewGoal = "Translate the complete source and preserve technical meaning, examples and links."
	request.Files[0].SourcePath = "README.md"
	approval, err := reviewcontract.Sign(publicationCandidate(request), tool.config.ReviewerID, "review-execution-one", privateKey, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	request.ReviewApproval = &approval
	refreshPublicationView(t, tool, &request)
	return tool, api, request, privateKey
}

func TestReviewGateRejectsMissingOrChangedCandidatesBeforeReservation(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*repositoryTool, *publicationRequest)
	}{
		{"missing approval", func(_ *repositoryTool, r *publicationRequest) { r.ReviewApproval = nil }},
		{"forged signature", func(_ *repositoryTool, r *publicationRequest) { r.ReviewApproval.Signature = strings.Repeat("A", 88) }},
		{"reviewer identity", func(_ *repositoryTool, r *publicationRequest) { r.ReviewApproval.ReviewerID = "untrusted-reviewer" }},
		{"reviewer execution", func(_ *repositoryTool, r *publicationRequest) {
			r.ReviewApproval.ReviewerRequestID = "different-execution"
		}},
		{"decision", func(_ *repositoryTool, r *publicationRequest) { r.ReviewApproval.Decision = "rejected" }},
		{"goal", func(_ *repositoryTool, r *publicationRequest) { r.ReviewGoal += " Change meaning." }},
		{"source commit", func(_ *repositoryTool, r *publicationRequest) { r.SourceSHA = strings.Repeat("2", 40) }},
		{"profile", func(tool *repositoryTool, r *publicationRequest) {
			p := tool.profiles[r.ProfileID]
			p.Version = strings.Repeat("2", 64)
			tool.profiles[p.ID] = p
			r.ProfileVersion = p.Version
		}},
		{"title", func(_ *repositoryTool, r *publicationRequest) { r.Title += " changed" }},
		{"body", func(_ *repositoryTool, r *publicationRequest) { r.Body += " changed" }},
		{"commit message", func(_ *repositoryTool, r *publicationRequest) { r.CommitMessage += " changed" }},
		{"target path", func(_ *repositoryTool, r *publicationRequest) { r.Files[0].Path = "translations/other.md" }},
		{"source path", func(_ *repositoryTool, r *publicationRequest) { r.Files[0].SourcePath = "lessons/other.md" }},
		{"missing source path", func(_ *repositoryTool, r *publicationRequest) { r.Files[0].SourcePath = "" }},
		{"blob expectation", func(_ *repositoryTool, r *publicationRequest) {
			r.Files[0].ExpectedBlobSHA, _ = json.Marshal(strings.Repeat("3", 40))
		}},
		{"line endings", func(_ *repositoryTool, r *publicationRequest) {
			text := strings.ReplaceAll(*r.Files[0].ContentText, "\r\n", "\n")
			r.Files[0].ContentText = &text
		}},
		{"file list", func(_ *repositoryTool, r *publicationRequest) {
			file := r.Files[0]
			file.Path = "translations/extra.md"
			r.Files = append(r.Files, file)
		}},
		{"trust key", func(tool *repositoryTool, _ *publicationRequest) { tool.config.ReviewPublicKey[0] ^= 1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			tool, api, request, _ := reviewedPublicationFixture(t)
			test.change(tool, &request)
			_, err := tool.publication(context.Background(), request)
			problem, ok := err.(*operationError)
			if !ok || problem.Status != 403 || problem.Problem.Retryable || !strings.HasPrefix(problem.Problem.Code, "REVIEW_APPROVAL_") {
				t.Fatalf("review gate did not fail safely: %v", err)
			}
			record, loadErr := tool.store.Load(context.Background(), request.PublicationKey)
			if loadErr != nil || record != nil || api.posts != 0 || api.baseReads != 0 {
				t.Fatalf("rejected review reserved a key or reached publication effects: %#v, %v, posts %d, base reads %d", record, loadErr, api.posts, api.baseReads)
			}
		})
	}
}

func TestReviewedPublicationAndRenewedProofPreserveIdempotency(t *testing.T) {
	tool, api, request, privateKey := reviewedPublicationFixture(t)
	if _, err := tool.publication(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	beforePosts, beforeBaseReads := api.posts, api.baseReads
	approval, err := reviewcontract.Sign(publicationCandidate(request), tool.config.ReviewerID, "review-execution-two", privateKey, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	request.ReviewApproval = &approval
	if _, err = tool.publication(context.Background(), request); err != nil {
		t.Fatalf("new proof for identical immutable content conflicted: %v", err)
	}
	request.ReviewApproval = nil
	api.base = strings.Repeat("9", 40)
	p := tool.profiles[request.ProfileID]
	p.Version = "new-policy"
	p.AllowDraftPR = false
	tool.profiles[p.ID] = p
	tool.config.ReviewPublicKey = nil
	result, err := tool.publication(context.Background(), request)
	if err != nil || !result.(publicationResult).Replayed || api.posts != beforePosts || api.baseReads != beforeBaseReads {
		t.Fatalf("read-only receipt reconciliation required new approval or made new effects: %v", err)
	}
}

func TestHistoricalPublicationReplaysWithoutApprovalButUnattemptedCannotWrite(t *testing.T) {
	t.Run("confirmed historical receipt", func(t *testing.T) {
		tool, api, request := publicationFixture(t)
		if _, err := tool.publication(context.Background(), request); err != nil {
			t.Fatal(err)
		}
		before := api.posts
		p := tool.profiles[request.ProfileID]
		p.RequireReview = true
		p.Version = "require-review-now"
		tool.profiles[p.ID] = p
		if _, err := tool.publication(context.Background(), request); err != nil || api.posts != before {
			t.Fatalf("historical receipt was blocked or republished: %v", err)
		}
	})
	t.Run("unattempted historical intent", func(t *testing.T) {
		tool, api, request, _ := reviewedPublicationFixture(t)
		request.ReviewApproval = nil
		fingerprint, err := canonicalPublication(request, 17)
		if err != nil {
			t.Fatal(err)
		}
		seed := &publicationRecord{Key: request.PublicationKey, Fingerprint: fingerprint, ProfileID: request.ProfileID, ProfileVersion: request.ProfileVersion, Repository: "owner/course", RepositoryID: 17, BaseSHA: request.SourceSHA, BaseBranch: "main", Branch: "content/recorded"}
		if _, err = tool.store.Create(context.Background(), seed, 10); err != nil {
			t.Fatal(err)
		}
		_, err = tool.publication(context.Background(), request)
		problem, ok := err.(*operationError)
		if !ok || problem.Problem.Code != "REVIEW_APPROVAL_REQUIRED" || api.posts != 0 || api.baseReads != 0 {
			t.Fatalf("unattempted existing intent bypassed required review: %v", err)
		}
	})
}

func TestPublicationFingerprintPreservesLegacyShapeAndExcludesRenewableEvidence(t *testing.T) {
	text := "\ufeffExact Unicode 📘\r\n"
	file := proposedFile{Path: "translation.md", ExpectedBlobSHA: json.RawMessage("null"), ContentText: &text}
	request := publicationRequest{ProfileID: "course", ProfileVersion: "policy", PublicationKey: "stable", SourceSHA: strings.Repeat("a", 40), Title: "Title", Body: "Body", CommitMessage: "Message", Files: []proposedFile{file}}
	type legacyFile struct {
		Path            string          `json:"path"`
		ExpectedBlobSHA json.RawMessage `json:"expected_blob_sha"`
		ContentText     *string         `json:"content_text"`
	}
	type legacyRequest struct {
		ProfileID      string       `json:"profile_id"`
		ProfileVersion string       `json:"profile_version"`
		PublicationKey string       `json:"publication_key"`
		SourceSHA      string       `json:"source_commit_sha"`
		Title          string       `json:"title"`
		Body           string       `json:"body"`
		CommitMessage  string       `json:"commit_message"`
		Files          []legacyFile `json:"files"`
	}
	data, err := json.Marshal(struct {
		RepositoryID int64         `json:"repository_id"`
		Request      legacyRequest `json:"request"`
	}{17, legacyRequest{request.ProfileID, request.ProfileVersion, request.PublicationKey, request.SourceSHA, request.Title, request.Body, request.CommitMessage, []legacyFile{{file.Path, file.ExpectedBlobSHA, file.ContentText}}}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := canonicalPublication(request, 17)
	if err != nil || before != hashBytes(data) {
		t.Fatal("new request shape changed historical immutable fingerprints")
	}
	request.ReviewApproval = &reviewcontract.Approval{Signature: "authorization proof is not content"}
	if after, err := canonicalPublication(request, 17); err != nil || before != after {
		t.Fatal("authorization proof changed immutable content identity")
	}
	request.ReviewGoal = "Exact transformation goal"
	if after, err := canonicalPublication(request, 17); err != nil || before == after {
		t.Fatal("review goal was omitted from immutable intent")
	}
	request.ReviewGoal = ""
	request.Files[0].SourcePath = "README.md"
	if after, err := canonicalPublication(request, 17); err != nil || before == after {
		t.Fatal("source mapping was omitted from immutable intent")
	}
}
