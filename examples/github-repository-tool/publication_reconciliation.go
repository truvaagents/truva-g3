package main

import (
	"context"
	"errors"
	"math"
	"time"
)

type publicationWriteOwnerKey struct{}

type publicationWriteOwner struct {
	Profile repositoryProfile
	Record  *publicationRecord
	Owner   string
	TTL     time.Duration
}

func publicationOwnerTTL(operation time.Duration) time.Duration {
	// An operation's parent deadline remains authoritative. Give its lease room
	// to cover a final bounded upstream attempt without duration overflow.
	if operation > time.Duration(math.MaxInt64)/2 {
		return time.Duration(math.MaxInt64)
	}
	return 2 * operation
}

type reconciliationRequest struct {
	ProfileID      string `json:"profile_id"`
	PublicationKey string `json:"publication_key"`
}

type reconciliationResult struct {
	identityResult
	PublicationKey string             `json:"publication_key"`
	Disposition    string             `json:"disposition"`
	Publication    *publicationResult `json:"publication,omitempty"`
}

// Reconcile a recorded effect, not a proposed candidate. This path performs
// only GitHub GETs and journal transitions; neither approval nor a new PR view
// can authorize re-sending an uncertain PR POST.
func (t *repositoryTool) reconcileRepositoryPublication(ctx context.Context, request reconciliationRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if err = validateMetadata(request.PublicationKey, "publication_key", t.config.Limits.KeyBytes, true); err != nil {
		return nil, localError(400, "INVALID_REQUEST", err.Error())
	}
	if t.store == nil {
		return nil, journalFailure(nil)
	}
	record, err := t.store.Load(ctx, request.PublicationKey)
	if err != nil {
		return nil, journalFailure(nil)
	}
	if record == nil {
		return nil, localError(404, "PUBLICATION_NOT_FOUND", "No recorded publication exists for this publication_key")
	}
	if record.RepositoryID != p.RepositoryID || record.ProfileID != p.ID {
		return nil, localError(403, "REPOSITORY_SCOPE_DENIED", "The publication record is outside this configured repository profile")
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	// Historical policy changes do not move the original intent to a new base.
	scopeProfile := p
	scopeProfile.BaseBranch = record.BaseBranch
	scope, err := t.store.Scope(ctx, scopeProfile)
	if err != nil {
		return nil, err
	}
	result := reconciliationResult{identityResult: profileIdentity(p), PublicationKey: record.Key, Disposition: "not_pending"}
	if scope.Pending == nil || scope.Pending.Key != record.Key {
		if !record.PRAttempted && record.PRNumber == 0 {
			return result, nil // No pending intent is not proof of a PR outcome.
		}
		observed, err := t.reconcilePublication(ctx, p, record)
		if err != nil {
			return nil, err
		}
		publication := observed.(publicationResult)
		result.Publication, result.Disposition = &publication, "publication_observed"
		return result, nil
	}
	owner, err := newPublicationScopeToken()
	if err != nil {
		return nil, err
	}
	if err = t.store.BeginScope(ctx, scopeProfile, record, owner, publicationOwnerTTL(t.config.Limits.OperationTimeout)); err != nil {
		return nil, err
	}
	// A process may have committed the attempt marker immediately before it
	// lost the lease. Use the current journal, not the earlier local snapshot.
	record, err = t.store.Load(ctx, record.Key)
	if err != nil || record == nil {
		return nil, journalFailure(record)
	}
	if !record.PRAttempted && record.PRNumber == 0 {
		if err = t.finishPublicationScope(ctx, scopeProfile, record, owner, false); err != nil {
			return nil, err
		}
		result.Disposition = "pre_pr_intent_released"
		return result, nil
	}
	observed, observationErr := t.reconcilePublication(ctx, p, record)
	finishErr := t.finishPublicationScope(ctx, scopeProfile, record, owner, observationErr == nil)
	if observationErr != nil {
		if finishErr != nil {
			return nil, errors.Join(observationErr, finishErr)
		}
		return nil, observationErr
	}
	if finishErr != nil {
		return nil, finishErr
	}
	publication := observed.(publicationResult)
	result.Publication, result.Disposition = &publication, "publication_observed"
	return result, nil
}

func (t *repositoryTool) finishPublicationScope(ctx context.Context, p repositoryProfile, record *publicationRecord, owner string, completed bool) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.config.Limits.OperationTimeout)
	defer cancel()
	return t.store.FinishScope(cleanup, p, record, owner, completed)
}

// Existing same-key replay stays read-only, even with a changed/disabled profile
// or no new approval/view. Resolve its retained scope only when it is this
// publication's pending intent; another publication's reservation is untouched.
func (t *repositoryTool) reconcileRecordedPublication(ctx context.Context, p repositoryProfile, record *publicationRecord) (out any, returnedErr error) {
	scopeProfile := p
	scopeProfile.BaseBranch = record.BaseBranch
	scope, err := t.store.Scope(ctx, scopeProfile)
	if err != nil {
		return nil, err
	}
	if scope.Pending == nil || scope.Pending.Key != record.Key {
		return t.reconcilePublication(ctx, p, record)
	}
	owner, err := newPublicationScopeToken()
	if err != nil {
		return nil, err
	}
	if err = t.store.BeginScope(ctx, scopeProfile, record, owner, publicationOwnerTTL(t.config.Limits.OperationTimeout)); err != nil {
		return nil, err
	}
	defer func() {
		if err := t.finishPublicationScope(ctx, scopeProfile, record, owner, returnedErr == nil && out != nil); err != nil {
			out, returnedErr = nil, errors.Join(returnedErr, err)
		}
	}()
	return t.reconcilePublication(ctx, p, record)
}
