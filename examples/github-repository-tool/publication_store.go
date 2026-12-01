package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
)

// publicationRecord records publication identity and known effects, not a plan.
// Seed JSON is opaque to Lua, preserving exact strings and integer identities.
type publicationRecord struct {
	Key            string `json:"key"`
	Fingerprint    string `json:"fingerprint"`
	ProfileID      string `json:"profile_id"`
	ProfileVersion string `json:"profile_version"`
	Repository     string `json:"repository"`
	RepositoryID   int64  `json:"repository_id"`
	BaseBranch     string `json:"base_branch"`
	BaseSHA        string `json:"base_sha"`
	Branch         string `json:"branch"`
	AuthorName     string `json:"author_name"`
	AuthorEmail    string `json:"author_email"`
	CommitDate     string `json:"commit_date"`
	CommitSHA      string `json:"commit_sha"`
	PRAttempted    bool   `json:"pr_attempted"`
	PRNumber       int    `json:"pr_number"`
}

type publicationStore interface {
	Load(context.Context, string) (*publicationRecord, error)
	Create(context.Context, *publicationRecord, int) (*publicationRecord, error)
	SetCommit(context.Context, string, string, string) error
	ClaimPR(context.Context, string, string) (bool, error)
	SetPR(context.Context, string, string, int) error
	RetainInputs(context.Context, *publicationRecord, string, []byte, int) error
	LoadInputs(context.Context, *publicationRecord, string) ([]byte, string, error)
	Scope(context.Context, repositoryProfile) (publicationScope, error)
	BeginScope(context.Context, repositoryProfile, *publicationRecord, string, time.Duration) error
	CheckScope(context.Context, repositoryProfile, *publicationRecord, string, time.Duration) error
	FinishScope(context.Context, repositoryProfile, *publicationRecord, string, bool) error
	CheckPolicy(context.Context) error
	Close() error
}

type redisPublicationStore struct {
	client redis.UniversalClient
	prefix string
}

func newPublicationStore(config toolConfig, _ core.Logger) (*redisPublicationStore, error) {
	if strings.TrimSpace(config.JournalURL) == "" {
		return nil, fmt.Errorf("REPOSITORY_TOOL_JOURNAL_REDIS_URL is required for a publication journal")
	}
	// Isolate journal connection resolution from discovery's Redis environment.
	connection, err := core.ResolveRedisConnectionConfig(nil, func(name string) (string, bool) {
		if name == "REDIS_URL" {
			return config.JournalURL, true
		}
		return "", false
	})
	if err != nil {
		return nil, fmt.Errorf("resolve publication journal connection: %w", core.RedactSensitiveError(err))
	}
	if connection.Mode != core.RedisModeStandalone {
		return nil, fmt.Errorf("publication journal requires a standalone durable primary")
	}
	client, err := core.NewRedisUniversalClient(connection)
	if err != nil {
		return nil, fmt.Errorf("connect publication journal: %w", core.RedactSensitiveError(err))
	}
	keyspace, err := core.NewRedisKeyspace(os.Getenv("TRUVAG3_REDIS_NAMESPACE"))
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	store := &redisPublicationStore{client: client, prefix: keyspace.Tagged("repository-publications", serviceName)}
	ctx, cancel := context.WithTimeout(context.Background(), config.Limits.OperationTimeout)
	defer cancel()
	if err := store.CheckPolicy(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return store, nil
}

// CheckPolicy checks required write-safety prerequisites; it never changes Redis.
// Kind's node-local volume is not a backup or an HA durability guarantee.
func (store *redisPublicationStore) CheckPolicy(ctx context.Context) error {
	for name, expected := range map[string]string{
		"appendonly": "yes", "appendfsync": "always", "maxmemory-policy": "noeviction", "no-appendfsync-on-rewrite": "no",
	} {
		settings, err := store.client.ConfigGet(ctx, name).Result()
		if err != nil {
			return fmt.Errorf("read publication journal persistence policy: %w", core.RedactSensitiveError(err))
		}
		if settings[name] != expected {
			return fmt.Errorf("publication journal requires %s=%s", name, expected)
		}
	}
	info, err := store.client.Info(ctx, "replication", "persistence", "cluster").Result()
	if err != nil {
		return fmt.Errorf("read publication journal health: %w", core.RedactSensitiveError(err))
	}
	facts := make(map[string]string)
	for _, line := range strings.Split(info, "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), ":")
		if found {
			facts[name] = value
		}
	}
	for name, expected := range map[string]string{
		"role": "master", "connected_slaves": "0", "cluster_enabled": "0", "aof_enabled": "1", "aof_last_write_status": "ok",
	} {
		if facts[name] != expected {
			return fmt.Errorf("publication journal health does not satisfy %s=%s", name, expected)
		}
	}
	return nil
}

func (store *redisPublicationStore) recordKey(key string) string {
	return store.prefix + ":record:" + hashBytes([]byte(key))
}

func (store *redisPublicationStore) Load(ctx context.Context, key string) (*publicationRecord, error) {
	// Exact publication inputs share this atomic hash but can be large. Journal
	// guards read only their narrow metadata, never every retained input version.
	names := []string{"seed", "fingerprint", "commit_sha", "pr_attempted", "pr_number"}
	values, err := store.client.HMGet(ctx, store.recordKey(key), names...).Result()
	if err != nil {
		return nil, fmt.Errorf("read publication journal record: %w", core.RedactSensitiveError(err))
	}
	fields := map[string]string{}
	for i, value := range values {
		if value != nil {
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("publication journal metadata is invalid")
			}
			fields[names[i]] = text
		}
	}
	if len(fields) == 0 {
		return nil, nil
	}
	var record publicationRecord
	if err := json.Unmarshal([]byte(fields["seed"]), &record); err != nil || record.Key != key || record.Fingerprint != fields["fingerprint"] {
		return nil, fmt.Errorf("publication journal record identity is invalid")
	}
	record.CommitSHA = fields["commit_sha"]
	switch fields["pr_attempted"] {
	case "", "0":
	case "1":
		record.PRAttempted = true
	default:
		return nil, fmt.Errorf("publication journal attempt marker is invalid")
	}
	if value := fields["pr_number"]; value != "" {
		number, err := strconv.Atoi(value)
		if err != nil || number <= 0 || !record.PRAttempted || record.CommitSHA == "" {
			return nil, fmt.Errorf("publication journal PR receipt is invalid")
		}
		record.PRNumber = number
	}
	return &record, nil
}

// All record mutations are Lua-atomic. Persistent metadata is in a separate hash
// from the opaque seed, avoiding cjson's loss of large integer precision.
const publicationCreateScript = `
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
if redis.call('SCARD', KEYS[2]) >= tonumber(ARGV[1]) then return -1 end
redis.call('HSET', KEYS[1], 'seed', ARGV[2], 'fingerprint', ARGV[3], 'pr_attempted', '0')
redis.call('SADD', KEYS[2], KEYS[1])
return 1
`

func (store *redisPublicationStore) Create(ctx context.Context, record *publicationRecord, capacity int) (*publicationRecord, error) {
	if record == nil || record.Key == "" || record.Fingerprint == "" || capacity <= 0 || record.CommitSHA != "" || record.PRAttempted || record.PRNumber != 0 {
		return nil, fmt.Errorf("invalid initial publication journal record")
	}
	if err := store.CheckPolicy(ctx); err != nil {
		return nil, err
	}
	seed, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	result, err := store.client.Eval(ctx, publicationCreateScript, []string{store.recordKey(record.Key), store.prefix + ":records"}, capacity, string(seed), record.Fingerprint).Int()
	if err != nil {
		return nil, fmt.Errorf("create publication journal record: %w", core.RedactSensitiveError(err))
	}
	if result == -1 {
		return nil, fmt.Errorf("publication journal capacity reached; existing keys remain available")
	}
	return store.Load(ctx, record.Key)
}

const publicationMutationScript = `
if redis.call('HGET', KEYS[1], 'fingerprint') ~= ARGV[1] then return -1 end
local operation = ARGV[2]
if operation == 'commit' then
  local old = redis.call('HGET', KEYS[1], 'commit_sha')
  if old and old ~= ARGV[3] then return -2 end
  redis.call('HSET', KEYS[1], 'commit_sha', ARGV[3])
  return 1
end
if not redis.call('HGET', KEYS[1], 'commit_sha') then return -3 end
if operation == 'claim' then
  if redis.call('HGET', KEYS[1], 'pr_attempted') == '1' then return 0 end
  redis.call('HSET', KEYS[1], 'pr_attempted', '1')
  return 1
end
if operation == 'receipt' then
  local old = redis.call('HGET', KEYS[1], 'pr_number')
  if old and old ~= ARGV[3] then return -2 end
  redis.call('HSET', KEYS[1], 'pr_number', ARGV[3], 'pr_attempted', '1')
  return 1
end
return -4
`

func (store *redisPublicationStore) mutate(ctx context.Context, key, fingerprint, operation, value string) (bool, error) {
	if key == "" || fingerprint == "" {
		return false, fmt.Errorf("publication journal identity is required")
	}
	if err := store.CheckPolicy(ctx); err != nil {
		return false, err
	}
	result, err := store.client.Eval(ctx, publicationMutationScript, []string{store.recordKey(key)}, fingerprint, operation, value).Int()
	if err != nil {
		return false, fmt.Errorf("update publication journal: %w", core.RedactSensitiveError(err))
	}
	if result < 0 {
		return false, fmt.Errorf("publication journal rejected conflicting or out-of-order update")
	}
	return result == 1, nil
}

func (store *redisPublicationStore) SetCommit(ctx context.Context, key, fingerprint, sha string) error {
	if !shaPattern.MatchString(sha) {
		return fmt.Errorf("publication journal requires a full commit SHA")
	}
	_, err := store.mutate(ctx, key, fingerprint, "commit", sha)
	return err
}

func (store *redisPublicationStore) ClaimPR(ctx context.Context, key, fingerprint string) (bool, error) {
	return store.mutate(ctx, key, fingerprint, "claim", "")
}

func (store *redisPublicationStore) SetPR(ctx context.Context, key, fingerprint string, number int) error {
	if number <= 0 {
		return fmt.Errorf("publication journal requires a positive PR number")
	}
	_, err := store.mutate(ctx, key, fingerprint, "receipt", strconv.Itoa(number))
	return err
}

func (store *redisPublicationStore) Close() error {
	if store == nil || store.client == nil {
		return nil
	}
	return store.client.Close()
}

var _ publicationStore = (*redisPublicationStore)(nil)
