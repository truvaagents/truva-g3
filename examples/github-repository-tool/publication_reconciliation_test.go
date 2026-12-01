package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func pendingPublicationFixture(t *testing.T, attempted bool) (*repositoryTool, *publicationAPI, repositoryProfile, *publicationRecord) {
	t.Helper()
	tool, api, request := publicationFixture(t)
	p := tool.profiles[request.ProfileID]
	fingerprint, err := canonicalPublication(request, p.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	record := &publicationRecord{Key: request.PublicationKey, Fingerprint: fingerprint, RepositoryID: p.RepositoryID, Repository: p.Repository, ProfileID: p.ID, ProfileVersion: p.Version, BaseBranch: p.BaseBranch, BaseSHA: api.base, Branch: "content/pending", AuthorName: tool.config.AuthorName, AuthorEmail: tool.config.AuthorEmail}
	record, err = tool.store.Create(t.Context(), record, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err = tool.store.BeginScope(t.Context(), p, record, "fixture-owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	if attempted {
		if err = tool.store.SetCommit(t.Context(), record.Key, record.Fingerprint, strings.Repeat("f", 40)); err != nil {
			t.Fatal(err)
		}
		if _, err = tool.store.ClaimPR(t.Context(), record.Key, record.Fingerprint); err != nil {
			t.Fatal(err)
		}
		record, err = tool.store.Load(t.Context(), record.Key)
		if err != nil {
			t.Fatal(err)
		}
	}
	return tool, api, p, record
}

// Simulate process/lease loss without a business-state reset. Only the fake
// Redis fixture is touched; actual expiry/fencing is covered by scope tests.
func loseFixtureOwner(t *testing.T, tool *repositoryTool, p repositoryProfile) {
	t.Helper()
	store := tool.store.(*redisPublicationStore)
	keys, err := store.scopeKeys(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.client.Del(t.Context(), keys[1]).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestReadOnlyReconciliationActiveOwnerAndSafePrePRAttempt(t *testing.T) {
	tool, api, p, record := pendingPublicationFixture(t, false)
	request := reconciliationRequest{ProfileID: p.ID, PublicationKey: record.Key}
	_, err := tool.reconcileRepositoryPublication(t.Context(), request)
	var failure *operationError
	if !errors.As(err, &failure) || failure.Problem.Code != "PUBLICATION_COORDINATION_PENDING" || failure.Problem.Retryable {
		t.Fatalf("active owner was not protected: %v", err)
	}
	loseFixtureOwner(t, tool, p)
	value, err := tool.reconcileRepositoryPublication(t.Context(), request)
	if err != nil || value.(reconciliationResult).Disposition != "pre_pr_intent_released" {
		t.Fatalf("safe pre-PR recovery failed: %#v %v", value, err)
	}
	scope, err := tool.store.Scope(t.Context(), p)
	if err != nil || scope.Pending != nil || api.posts != 0 {
		t.Fatal("read-only recovery wrote GitHub or left a safely released intent")
	}
	value, err = tool.reconcileRepositoryPublication(t.Context(), request)
	if err != nil || value.(reconciliationResult).Disposition != "not_pending" {
		t.Fatal("repeated reconciliation invented an external effect")
	}
}

func TestReadOnlyReconciliationKeepsUnknownAttemptAndRecordsObservedPR(t *testing.T) {
	tool, api, p, record := pendingPublicationFixture(t, true)
	loseFixtureOwner(t, tool, p)
	request := reconciliationRequest{ProfileID: p.ID, PublicationKey: record.Key}
	_, err := tool.reconcileRepositoryPublication(t.Context(), request)
	var failure *operationError
	if !errors.As(err, &failure) || failure.Problem.Code != "PUBLICATION_OUTCOME_UNKNOWN" || failure.Problem.Retryable {
		t.Fatalf("unknown outcome was not retained: %v", err)
	}
	before, err := tool.store.Scope(t.Context(), p)
	if err != nil || before.Pending == nil || api.posts != 0 {
		t.Fatal("uncertain intent was lost or PR POST repeated")
	}
	identity := &repositoryIdentity{ID: p.RepositoryID, FullName: p.Repository}
	api.pr = &githubPR{Number: 7, URL: "https://github.com/owner/course/pull/7", State: "closed", Merged: true, Head: prSide{Ref: record.Branch, SHA: record.CommitSHA, Repo: identity}, Base: prSide{Ref: p.BaseBranch, SHA: record.BaseSHA, Repo: identity}}
	// Fresh approval/profile/view is irrelevant to observing a historical effect.
	changed := tool.profiles[p.ID]
	changed.AllowDraftPR, changed.RequireReview, changed.Version = false, true, "new-policy"
	tool.profiles[p.ID] = changed
	value, err := tool.reconcileRepositoryPublication(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	result := value.(reconciliationResult)
	if result.Disposition != "publication_observed" || result.Publication == nil || !result.Publication.PR.Merged || result.Publication.PR.State != "closed" || api.posts != 0 {
		t.Fatal("read-only recovery lost actual historical state or wrote GitHub")
	}
	after, _ := tool.store.Scope(t.Context(), p)
	stored, _ := tool.store.Load(t.Context(), record.Key)
	if after.Pending != nil || after.Generation == before.Generation || stored.PRNumber != 7 {
		t.Fatal("confirmed effect did not finish durable coordination")
	}
	if _, err = tool.reconcileRepositoryPublication(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	again, _ := tool.store.Scope(t.Context(), p)
	if again.Generation != after.Generation || api.prPosts != 0 {
		t.Fatal("repeat reconciliation changed generation or posted a PR")
	}
}

func TestPublicationFreshnessIsOutsideHistoricalFingerprint(t *testing.T) {
	_, _, request := publicationFixture(t)
	first, err := canonicalPublication(request, 17)
	if err != nil {
		t.Fatal(err)
	}
	request.RepositoryViewID = ""
	second, err := canonicalPublication(request, 17)
	if err != nil || first != second {
		t.Fatal("renewable PR view changed the immutable publication identity")
	}
}

func TestPublicationWriteWithoutOwnerPerformsNoGitHubMutation(t *testing.T) {
	tool, api, request := publicationFixture(t)
	err := tool.publicationWrite(context.Background(), &publicationRecord{Key: request.PublicationKey}, tool.profiles[request.ProfileID], "/pulls", nil, nil)
	var failure *operationError
	if !errors.As(err, &failure) || failure.Problem.Code != "PUBLICATION_COORDINATION_PENDING" || api.posts != 0 {
		t.Fatalf("unowned write reached GitHub: %v", err)
	}
}
