package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func scopeStore(t *testing.T) (*redisPublicationStore, *miniredis.Miniredis, repositoryProfile) {
	t.Helper()
	backend := miniredis.RunT(t)
	client := &journalPolicyClient{
		UniversalClient: redis.NewClient(&redis.Options{Addr: backend.Addr()}),
		settings:        map[string]string{"appendonly": "yes", "appendfsync": "always", "maxmemory-policy": "noeviction", "no-appendfsync-on-rewrite": "no"},
		info:            "role:master\r\nconnected_slaves:0\r\ncluster_enabled:0\r\naof_enabled:1\r\naof_last_write_status:ok\r\n",
	}
	store := &redisPublicationStore{client: client, prefix: "test:{scope}"}
	t.Cleanup(func() { _ = store.Close() })
	return store, backend, repositoryProfile{ID: "course", Repository: "example/course", RepositoryID: 9007199254740993, BaseBranch: "main"}
}

func scopeRecord(t *testing.T, store *redisPublicationStore, p repositoryProfile, key string) *publicationRecord {
	t.Helper()
	seed := testPublicationRecord(key)
	seed.Repository, seed.RepositoryID, seed.ProfileID, seed.BaseBranch = p.Repository, p.RepositoryID, p.ID, p.BaseBranch
	seed.Fingerprint, seed.Branch = hashBytes([]byte(key)), "translation/"+key
	record, err := store.Create(context.Background(), seed, 100)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func scopeErrorCode(t *testing.T, err error, want string) *operationError {
	t.Helper()
	var problem *operationError
	if !errors.As(err, &problem) || problem.Problem.Code != want || problem.Problem.Retryable {
		t.Fatalf("want nonretryable %s, got %#v", want, err)
	}
	return problem
}

func completeScopeRecord(t *testing.T, store *redisPublicationStore, record *publicationRecord, number int) {
	t.Helper()
	ctx := context.Background()
	if err := store.SetCommit(ctx, record.Key, record.Fingerprint, strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	if won, err := store.ClaimPR(ctx, record.Key, record.Fingerprint); err != nil || !won {
		t.Fatalf("claim: won=%v err=%v", won, err)
	}
	if err := store.SetPR(ctx, record.Key, record.Fingerprint, number); err != nil {
		t.Fatal(err)
	}
}

func TestPublicationScopeNineConcurrentKeysHaveOneOwner(t *testing.T) {
	store, _, p := scopeStore(t)
	ctx := context.Background()
	initial, err := store.Scope(ctx, p)
	if err != nil || initial.Pending != nil || !validPublicationScopeToken(initial.Generation) {
		t.Fatalf("initial scope: %#v %v", initial, err)
	}
	records := make([]*publicationRecord, 9)
	for index := range records {
		records[index] = scopeRecord(t, store, p, string(rune('a'+index)))
	}
	var winners atomic.Int32
	var group sync.WaitGroup
	for _, record := range records {
		group.Add(1)
		go func() {
			defer group.Done()
			err := store.BeginScope(ctx, p, record, "owner-"+record.Key, time.Minute)
			if err == nil {
				winners.Add(1)
				return
			}
			var problem *operationError
			if !errors.As(err, &problem) || problem.Problem.Code != "PUBLICATION_COORDINATION_PENDING" || problem.Problem.Retryable {
				t.Errorf("unexpected contention error: %v", err)
			}
		}()
	}
	group.Wait()
	if winners.Load() != 1 {
		t.Fatalf("owners=%d, want one", winners.Load())
	}
	scope, err := store.Scope(ctx, p)
	if err != nil || scope.Pending == nil || scope.Generation != initial.Generation {
		t.Fatalf("pending scope: %#v %v", scope, err)
	}
	record, err := store.Load(ctx, scope.Pending.Key)
	if err != nil || record == nil || record.RepositoryID != p.RepositoryID {
		t.Fatalf("pending record lost exact large ID: %#v %v", record, err)
	}
	if err := store.CheckScope(ctx, p, record, "owner-"+record.Key, time.Minute); err != nil {
		t.Fatal(err)
	}
}

func TestPublicationScopeCrossProfileAndRepositoryIdentity(t *testing.T) {
	store, _, p := scopeStore(t)
	ctx := context.Background()
	one := scopeRecord(t, store, p, "first")
	if err := store.BeginScope(ctx, p, one, "owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	otherProfile := p
	otherProfile.ID, otherProfile.Repository = "other-policy", "EXAMPLE/COURSE"
	two := scopeRecord(t, store, otherProfile, "second")
	problem := scopeErrorCode(t, store.BeginScope(ctx, otherProfile, two, "other", time.Minute), "PUBLICATION_COORDINATION_PENDING")
	if problem.Problem.Details["publication_key"] != one.Key || problem.Problem.Details["branch"] != one.Branch {
		t.Fatalf("contention did not identify original intent: %#v", problem.Problem.Details)
	}
	for _, independent := range []repositoryProfile{
		{ID: p.ID, Repository: p.Repository, RepositoryID: p.RepositoryID, BaseBranch: "release"},
		{ID: p.ID, Repository: p.Repository, RepositoryID: p.RepositoryID + 1, BaseBranch: p.BaseBranch},
		{ID: p.ID, Repository: "another/course", RepositoryID: p.RepositoryID, BaseBranch: p.BaseBranch},
	} {
		record := scopeRecord(t, store, independent, independent.BaseBranch+independent.Repository+string(rune(independent.RepositoryID%100)))
		if err := store.BeginScope(ctx, independent, record, "separate-owner", time.Minute); err != nil {
			t.Fatalf("independent repo/base blocked: %#v %v", independent, err)
		}
	}
}

func TestPublicationScopeOwnerExpiryFencesStaleWorkerAndRetainsIntent(t *testing.T) {
	store, backend, p := scopeStore(t)
	ctx := context.Background()
	one := scopeRecord(t, store, p, "first")
	two := scopeRecord(t, store, p, "second")
	if err := store.BeginScope(ctx, p, one, "old-owner", time.Second); err != nil {
		t.Fatal(err)
	}
	scopeErrorCode(t, store.BeginScope(ctx, p, one, "same-intent-contender", time.Second), "PUBLICATION_COORDINATION_PENDING")
	backend.FastForward(2 * time.Second)
	scopeErrorCode(t, store.BeginScope(ctx, p, two, "different-intent", time.Second), "PUBLICATION_COORDINATION_PENDING")
	if err := store.BeginScope(ctx, p, one, "new-owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	scopeErrorCode(t, store.CheckScope(ctx, p, one, "old-owner", time.Minute), "PUBLICATION_COORDINATION_LOST")
	scopeErrorCode(t, store.FinishScope(ctx, p, one, "old-owner", false), "PUBLICATION_COORDINATION_LOST")
	if err := store.CheckScope(ctx, p, one, "new-owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishScope(ctx, p, one, "new-owner", false); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginScope(ctx, p, two, "different-intent", time.Minute); err != nil {
		t.Fatalf("safe abort did not release pending: %v", err)
	}
}

func TestPublicationScopeRenewalAndUncertainAttemptNeverExpires(t *testing.T) {
	store, backend, p := scopeStore(t)
	ctx := context.Background()
	one := scopeRecord(t, store, p, "first")
	two := scopeRecord(t, store, p, "second")
	if err := store.BeginScope(ctx, p, one, "owner", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	backend.FastForward(time.Second)
	if err := store.CheckScope(ctx, p, one, "owner", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	backend.FastForward(1500 * time.Millisecond)
	if err := store.CheckScope(ctx, p, one, "owner", 2*time.Second); err != nil {
		t.Fatalf("renewal did not extend lease: %v", err)
	}
	if err := store.SetCommit(ctx, one.Key, one.Fingerprint, strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	if won, err := store.ClaimPR(ctx, one.Key, one.Fingerprint); err != nil || !won {
		t.Fatalf("claim: %v %v", won, err)
	}
	// Deliberately pass the pre-claim record. Durable state, not this stale bool,
	// decides whether an abort may clear the pending intent.
	if one.PRAttempted {
		t.Fatal("fixture should carry stale attempt state")
	}
	if err := store.FinishScope(ctx, p, one, "owner", false); err != nil {
		t.Fatal(err)
	}
	backend.FastForward(100 * 24 * time.Hour)
	scope, err := store.Scope(ctx, p)
	if err != nil || scope.Pending == nil || scope.Pending.Key != one.Key {
		t.Fatalf("uncertain intent expired: %#v %v", scope, err)
	}
	keys, err := store.scopeKeys(p)
	if err != nil || backend.TTL(keys[0]) != 0 {
		t.Fatalf("persistent coordination hash has a TTL: %v", err)
	}
	scopeErrorCode(t, store.BeginScope(ctx, p, two, "other", time.Minute), "PUBLICATION_COORDINATION_PENDING")
	if err := store.BeginScope(ctx, p, one, "reconciler", time.Minute); err != nil {
		t.Fatal(err)
	}
	scopeErrorCode(t, store.FinishScope(ctx, p, one, "reconciler", true), "PUBLICATION_STATE_CONFLICT")
	if err := store.SetPR(ctx, one.Key, one.Fingerprint, 7); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishScope(ctx, p, one, "reconciler", true); err != nil {
		t.Fatal(err)
	}
}

func TestPublicationScopeCompletionAdvancesGenerationOnceAndFencesOldFinisher(t *testing.T) {
	store, _, p := scopeStore(t)
	ctx := context.Background()
	initial, err := store.Scope(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	one := scopeRecord(t, store, p, "first")
	if err := store.BeginScope(ctx, p, one, "first-owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	completeScopeRecord(t, store, one, 7)
	if err := store.FinishScope(ctx, p, one, "first-owner", true); err != nil {
		t.Fatal(err)
	}
	completed, err := store.Scope(ctx, p)
	if err != nil || completed.Pending != nil || completed.Generation == initial.Generation {
		t.Fatalf("completion did not advance generation: %#v %v", completed, err)
	}
	if err := store.FinishScope(ctx, p, one, "first-owner", true); err != nil {
		t.Fatalf("identical completion is not idempotent: %v", err)
	}
	two := scopeRecord(t, store, p, "second")
	if err := store.BeginScope(ctx, p, two, "second-owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishScope(ctx, p, one, "first-owner", true); err != nil {
		t.Fatalf("completed old owner should be harmless: %v", err)
	}
	active, err := store.Scope(ctx, p)
	if err != nil || active.Pending == nil || active.Pending.Key != two.Key || active.Generation != completed.Generation {
		t.Fatalf("old completion changed successor: %#v %v", active, err)
	}
	completeScopeRecord(t, store, two, 8)
	if err := store.FinishScope(ctx, p, two, "second-owner", true); err != nil {
		t.Fatal(err)
	}
	afterSecond, err := store.Scope(ctx, p)
	if err != nil || afterSecond.Generation == completed.Generation {
		t.Fatalf("second completion did not advance: %#v %v", afterSecond, err)
	}
	// A read-only replay of an older confirmed publication can reconcile its
	// original receipt, but cannot advance the generation a second time.
	if err := store.BeginScope(ctx, p, one, "replay-owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishScope(ctx, p, one, "replay-owner", true); err != nil {
		t.Fatal(err)
	}
	afterReplay, err := store.Scope(ctx, p)
	if err != nil || afterReplay.Pending != nil || afterReplay.Generation != afterSecond.Generation {
		t.Fatalf("old replay advanced generation: %#v %v", afterReplay, err)
	}
}

func TestPublicationScopeRejectsInvalidAndUnsafeState(t *testing.T) {
	store, _, p := scopeStore(t)
	ctx := context.Background()
	one := scopeRecord(t, store, p, "first")
	for _, ttl := range []time.Duration{0, -time.Second} {
		if err := store.BeginScope(ctx, p, one, "owner", ttl); err == nil {
			t.Fatal("nonpositive TTL accepted")
		}
	}
	if err := store.BeginScope(ctx, p, one, "", time.Minute); err == nil {
		t.Fatal("empty owner accepted")
	}
	if err := store.BeginScope(ctx, p, nil, "owner", time.Minute); err == nil {
		t.Fatal("nil record accepted")
	}
	wrong := *one
	wrong.RepositoryID++
	if err := store.BeginScope(ctx, p, &wrong, "owner", time.Minute); err == nil {
		t.Fatal("wrong repository accepted")
	}
	missing := *one
	missing.Key = "not-recorded"
	scopeErrorCode(t, store.BeginScope(ctx, p, &missing, "owner", time.Minute), "PUBLICATION_STATE_CONFLICT")
	store.client.(*journalPolicyClient).settings["appendfsync"] = "everysec"
	if err := store.BeginScope(ctx, p, one, "owner", time.Minute); err == nil {
		t.Fatal("unsafe persistence accepted")
	}
}

func TestPublicationLeaseMillisecondsDoesNotOverflow(t *testing.T) {
	for _, test := range []struct {
		duration time.Duration
		want     int64
	}{{time.Nanosecond, 1}, {time.Millisecond, 1}, {time.Millisecond + time.Nanosecond, 2}, {time.Duration(1<<63 - 1), 9223372036855}} {
		got, err := publicationLeaseMilliseconds(test.duration)
		if err != nil || got != test.want {
			t.Fatalf("%v: got %d %v, want %d", test.duration, got, err, test.want)
		}
	}
}

func TestPublicationScopeCorruptAttemptCannotReleasePending(t *testing.T) {
	store, _, p := scopeStore(t)
	ctx := context.Background()
	one := scopeRecord(t, store, p, "first")
	if err := store.BeginScope(ctx, p, one, "owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.client.HDel(ctx, store.recordKey(one.Key), "pr_attempted").Err(); err != nil {
		t.Fatal(err)
	}
	scopeErrorCode(t, store.FinishScope(ctx, p, one, "owner", false), "PUBLICATION_STATE_CONFLICT")
	scope, err := store.Scope(ctx, p)
	if err != nil || scope.Pending == nil || scope.Pending.Key != one.Key {
		t.Fatalf("corrupt journal released pending identity: %#v %v", scope, err)
	}
}
