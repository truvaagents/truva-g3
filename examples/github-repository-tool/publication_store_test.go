package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestPublicationInputsAreAtomicImmutableBoundedAndPersistent(t *testing.T) {
	store, client := testPublicationStore(t)
	ctx := context.Background()
	record := testPublicationRecord("durable-inputs")
	if _, err := store.Create(ctx, record, 10); err != nil {
		t.Fatal(err)
	}
	first := []byte(`{"file":"\ufeffé\r\n","approval":"first"}`)
	second := []byte(`{"file":"\ufeffé\r\n","approval":"renewed"}`)
	firstID, secondID := publicationInputID(first), publicationInputID(second)
	var group sync.WaitGroup
	for range 12 {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := store.RetainInputs(ctx, record, firstID, first, 2); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if err := store.RetainInputs(ctx, record, secondID, second, 2); err != nil {
		t.Fatal(err)
	}
	// Replaying an old immutable version at capacity neither erases a renewed
	// proof nor moves the default latest reference backwards.
	if err := store.RetainInputs(ctx, record, firstID, first, 2); err != nil {
		t.Fatal(err)
	}
	third := []byte(`{"approval":"third"}`)
	if code := readProblemCode(store.RetainInputs(ctx, record, publicationInputID(third), third, 2)); code != "PUBLICATION_INPUTS_CAPACITY" {
		t.Fatalf("new retained version passed capacity: %s", code)
	}
	for _, test := range []struct {
		id, wantID string
		want       []byte
	}{{"", secondID, second}, {firstID, firstID, first}, {secondID, secondID, second}} {
		got, id, err := store.LoadInputs(ctx, record, test.id)
		if err != nil || id != test.wantID || string(got) != string(test.want) {
			t.Fatalf("immutable retained bytes changed: id=%s bytes=%q error=%v", id, got, err)
		}
	}
	fields, err := client.HGetAll(ctx, store.recordKey(record.Key)).Result()
	if err != nil || fields["input_bundle_count"] != "2" || fields["latest_input_bundle"] != secondID || fields["inputs:"+publicationInputID(third)] != "" {
		t.Fatalf("partial/over-capacity bundle association: %#v %v", fields, err)
	}
	if ttl, err := client.TTL(ctx, store.recordKey(record.Key)).Result(); err != nil || ttl != -1 {
		t.Fatalf("retained inputs gained an expiry: ttl=%s error=%v", ttl, err)
	}
	loaded, err := store.Load(ctx, record.Key)
	if err != nil || loaded.Fingerprint != record.Fingerprint || loaded.RepositoryID != record.RepositoryID || loaded.PRAttempted {
		t.Fatalf("large opaque fields changed narrow journal metadata: %#v %v", loaded, err)
	}
	wrong := *record
	wrong.Fingerprint = "different-intent"
	if err := store.RetainInputs(ctx, &wrong, publicationInputID(third), third, 3); err == nil {
		t.Fatal("input payload attached to another immutable intent")
	}
	if err := store.RetainInputs(ctx, record, firstID, second, 3); err == nil {
		t.Fatal("content address accepted rewritten bytes")
	}
}

func TestPublicationInputRetentionFailsBeforeUnsafeJournalMutation(t *testing.T) {
	store, client := testPublicationStore(t)
	ctx := context.Background()
	record := testPublicationRecord("input-policy")
	if _, err := store.Create(ctx, record, 2); err != nil {
		t.Fatal(err)
	}
	client.settings["appendfsync"] = "everysec"
	payload, _ := json.Marshal(map[string]string{"exact": "UTF-8 📘\r\n"})
	if err := store.RetainInputs(ctx, record, publicationInputID(payload), payload, 2); err == nil {
		t.Fatal("unsafe persistence retained new write authority")
	}
	if payload, _, err := store.LoadInputs(ctx, record, ""); err != nil || len(payload) != 0 {
		t.Fatalf("failed association wrote a partial bundle: %q %v", payload, err)
	}
}

func TestPublicationInputReadsDetectCorruptionAndWrongOwnership(t *testing.T) {
	store, client := testPublicationStore(t)
	ctx := context.Background()
	record := testPublicationRecord("corrupt-inputs")
	if _, err := store.Create(ctx, record, 2); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"original":"exact bytes"}`)
	id := publicationInputID(payload)
	if err := store.RetainInputs(ctx, record, id, payload, 2); err != nil {
		t.Fatal(err)
	}
	wrong := *record
	wrong.Fingerprint = "another-owner"
	if _, _, err := store.LoadInputs(ctx, &wrong, id); err == nil {
		t.Fatal("retained input read bypassed original fingerprint ownership")
	}
	if err := client.HSet(ctx, store.recordKey(record.Key), "inputs:"+id, "changed bytes").Err(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.LoadInputs(ctx, record, id); readProblemCode(err) != "PUBLICATION_INPUTS_INVALID" {
		t.Fatalf("changed immutable input bytes were accepted: %v", err)
	}
	if err := client.HSet(ctx, store.recordKey(record.Key), "latest_input_bundle", "malformed").Err(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.LoadInputs(ctx, record, ""); readProblemCode(err) != "PUBLICATION_INPUTS_INVALID" {
		t.Fatalf("malformed latest reference was accepted: %v", err)
	}
}

// Real Redis script behavior is exercised; only the persistence/role facts are
// simulated. Miniredis itself cannot prove disk fsync; Kind verifies that later.
type journalPolicyClient struct {
	redis.UniversalClient
	settings map[string]string
	info     string
}

func (client *journalPolicyClient) ConfigGet(ctx context.Context, name string) *redis.MapStringStringCmd {
	cmd := redis.NewMapStringStringCmd(ctx)
	cmd.SetVal(map[string]string{name: client.settings[name]})
	return cmd
}

func (client *journalPolicyClient) Info(ctx context.Context, _ ...string) *redis.StringCmd {
	cmd := redis.NewStringCmd(ctx)
	cmd.SetVal(client.info)
	return cmd
}

func testPublicationStore(t *testing.T) (*redisPublicationStore, *journalPolicyClient) {
	t.Helper()
	backend := miniredis.RunT(t)
	client := &journalPolicyClient{
		UniversalClient: redis.NewClient(&redis.Options{Addr: backend.Addr()}),
		settings:        map[string]string{"appendonly": "yes", "appendfsync": "always", "maxmemory-policy": "noeviction", "no-appendfsync-on-rewrite": "no"},
		info:            "role:master\r\nconnected_slaves:0\r\ncluster_enabled:0\r\naof_enabled:1\r\naof_last_write_status:ok\r\n",
	}
	store := &redisPublicationStore{client: client, prefix: "test:{journal}"}
	t.Cleanup(func() { _ = store.Close() })
	return store, client
}

func testPublicationRecord(key string) *publicationRecord {
	return &publicationRecord{Key: key, Fingerprint: "fingerprint", RepositoryID: 9007199254740993,
		Repository: "example/course", ProfileID: "course", ProfileVersion: "policy", BaseBranch: "main",
		BaseSHA: strings.Repeat("a", 40), Branch: "content/one", AuthorName: "Content Agent", AuthorEmail: "agent@localhost",
		CommitDate: "2026-10-17T00:00:00Z"}
}

func TestPublicationStoreRequiresExplicitConnection(t *testing.T) {
	if store, err := newPublicationStore(toolConfig{}, nil); err == nil || store != nil {
		t.Fatal("missing journal URL must fail before attempting a default connection")
	}
}

func TestPublicationStoreMonotonicAttemptAndIdentity(t *testing.T) {
	store, _ := testPublicationStore(t)
	ctx := context.Background()
	seed := testPublicationRecord("one")
	created, err := store.Create(ctx, seed, 2)
	if err != nil || created == nil || created.RepositoryID != seed.RepositoryID {
		t.Fatalf("create did not preserve numeric identity: %#v %v", created, err)
	}
	if _, err := store.ClaimPR(ctx, seed.Key, seed.Fingerprint); err == nil {
		t.Fatal("attempt accepted before commit identity")
	}
	sha := strings.Repeat("b", 40)
	if err := store.SetCommit(ctx, seed.Key, seed.Fingerprint, sha); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var group sync.WaitGroup
	for range 20 {
		group.Add(1)
		go func() {
			defer group.Done()
			won, err := store.ClaimPR(ctx, seed.Key, seed.Fingerprint)
			if err != nil {
				t.Error(err)
			} else if won {
				wins.Add(1)
			}
		}()
	}
	group.Wait()
	if wins.Load() != 1 {
		t.Fatalf("PR creation winners=%d, expected exactly one", wins.Load())
	}
	if err := store.SetPR(ctx, seed.Key, seed.Fingerprint, 7); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.SetCommit(ctx, seed.Key, seed.Fingerprint, sha); err != nil {
			t.Fatal(err)
		}
		if err := store.SetPR(ctx, seed.Key, seed.Fingerprint, 7); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetCommit(ctx, seed.Key, seed.Fingerprint, strings.Repeat("c", 40)); err == nil {
		t.Fatal("commit overwrite accepted")
	}
	if err := store.SetPR(ctx, seed.Key, seed.Fingerprint, 8); err == nil {
		t.Fatal("PR receipt overwrite accepted")
	}
	if _, err := store.ClaimPR(ctx, seed.Key, "different"); err == nil {
		t.Fatal("different intent accepted")
	}
	record, err := store.Load(ctx, seed.Key)
	if err != nil || record == nil || !record.PRAttempted || record.PRNumber != 7 || record.RepositoryID != seed.RepositoryID {
		t.Fatalf("receipt/identity lost: %#v %v", record, err)
	}
}

func TestPublicationStoreCapacityAndExistingSeed(t *testing.T) {
	store, _ := testPublicationStore(t)
	ctx := context.Background()
	seed := testPublicationRecord("one")
	if _, err := store.Create(ctx, seed, 1); err != nil {
		t.Fatal(err)
	}
	changed := testPublicationRecord("one")
	changed.AuthorName = "Different name"
	changed.CommitDate = "later"
	loaded, err := store.Create(ctx, changed, 1)
	if err != nil || loaded.AuthorName != seed.AuthorName || loaded.CommitDate != seed.CommitDate {
		t.Fatalf("existing immutable seed changed: %#v %v", loaded, err)
	}
	if _, err := store.Create(ctx, testPublicationRecord("two"), 1); err == nil {
		t.Fatal("new record accepted past capacity")
	}
	if loaded, err := store.Load(ctx, "absent"); err != nil || loaded != nil {
		t.Fatalf("absent record: %#v %v", loaded, err)
	}
}

func TestPublicationStoreRefusesUnsafePersistenceAndLeavesAttemptUntouched(t *testing.T) {
	store, client := testPublicationStore(t)
	ctx := context.Background()
	seed := testPublicationRecord("one")
	if _, err := store.Create(ctx, seed, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCommit(ctx, seed.Key, seed.Fingerprint, strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	client.settings["appendfsync"] = "everysec"
	if won, err := store.ClaimPR(ctx, seed.Key, seed.Fingerprint); err == nil || won {
		t.Fatal("unsafe journal permitted publication attempt")
	}
	loaded, err := store.Load(ctx, seed.Key)
	if err != nil || loaded.PRAttempted {
		t.Fatalf("unsafe policy modified attempt marker: %#v %v", loaded, err)
	}
	client.settings["appendfsync"] = "always"
	client.info = strings.ReplaceAll(client.info, "aof_last_write_status:ok", "aof_last_write_status:err")
	if err := store.CheckPolicy(ctx); err == nil {
		t.Fatal("failed AOF health was accepted")
	}
}
