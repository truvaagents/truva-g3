package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

// publicationScope serializes publication effects across profiles and request
// keys for one repository/base. Pending is durable; only its worker lease expires.
// GitHub state must still be checked after acquisition: the lease cannot fence
// unrelated writers outside this tool.
type publicationScope struct {
	Generation string                  `json:"generation"`
	Pending    *publicationScopeIntent `json:"pending,omitempty"`
}

type publicationScopeIntent struct {
	Key         string `json:"publication_key"`
	Fingerprint string `json:"fingerprint"`
	Branch      string `json:"branch"`
	BaseSHA     string `json:"source_commit_sha"`
}

func newPublicationScopeToken() (string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("generate publication coordination identity: %w", err)
	}
	return hex.EncodeToString(token[:]), nil
}

func (store *redisPublicationStore) scopeKeys(p repositoryProfile) ([]string, error) {
	if p.RepositoryID <= 0 || strings.TrimSpace(p.Repository) == "" || strings.TrimSpace(p.BaseBranch) == "" {
		return nil, fmt.Errorf("publication coordination requires repository identity and base branch")
	}
	// Marshal only in Go. Lua receives opaque bytes, so IDs above 2^53 remain exact.
	identity, err := json.Marshal(struct {
		RepositoryID int64  `json:"repository_id"`
		Repository   string `json:"repository"`
		BaseBranch   string `json:"base_branch"`
	}{p.RepositoryID, strings.ToLower(p.Repository), p.BaseBranch})
	if err != nil {
		return nil, err
	}
	key := store.prefix + ":scope:" + hashBytes(identity)
	return []string{key, key + ":owner"}, nil
}

const publicationScopeReadScript = `
if redis.call('HEXISTS', KEYS[1], 'generation') == 0 then
  redis.call('HSET', KEYS[1], 'generation', ARGV[1])
end
return {redis.call('HGET', KEYS[1], 'generation'), redis.call('HGET', KEYS[1], 'pending') or ''}
`

func (store *redisPublicationStore) Scope(ctx context.Context, p repositoryProfile) (publicationScope, error) {
	var scope publicationScope
	keys, err := store.scopeKeys(p)
	if err != nil {
		return scope, err
	}
	if err := store.CheckPolicy(ctx); err != nil {
		return scope, err
	}
	token, err := newPublicationScopeToken()
	if err != nil {
		return scope, err
	}
	values, err := store.client.Eval(ctx, publicationScopeReadScript, keys[:1], token).StringSlice()
	if err != nil {
		return scope, fmt.Errorf("read publication coordination: %w", core.RedactSensitiveError(err))
	}
	if len(values) != 2 || !validPublicationScopeToken(values[0]) {
		return scope, fmt.Errorf("publication coordination state is invalid")
	}
	scope.Generation = values[0]
	if values[1] != "" {
		var pending publicationScopeIntent
		if err := json.Unmarshal([]byte(values[1]), &pending); err != nil || pending.Key == "" || pending.Fingerprint == "" || pending.Branch == "" || !shaPattern.MatchString(pending.BaseSHA) {
			return scope, fmt.Errorf("publication coordination pending identity is invalid")
		}
		scope.Pending = &pending
	}
	return scope, nil
}

func validPublicationScopeToken(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

const publicationScopeBeginScript = `
if redis.call('HGET', KEYS[3], 'fingerprint') ~= ARGV[2] then return -3 end
local pending = redis.call('HGET', KEYS[1], 'pending_key')
if pending and (pending ~= ARGV[1] or redis.call('HGET', KEYS[1], 'pending_fingerprint') ~= ARGV[2]) then return -1 end
if redis.call('EXISTS', KEYS[2]) == 1 then return -1 end
if redis.call('HEXISTS', KEYS[1], 'generation') == 0 then redis.call('HSET', KEYS[1], 'generation', ARGV[6]) end
redis.call('HSET', KEYS[1], 'pending', ARGV[5], 'pending_key', ARGV[1], 'pending_fingerprint', ARGV[2])
redis.call('SET', KEYS[2], ARGV[3], 'PX', ARGV[4])
return 1
`

func (store *redisPublicationStore) scopeMutationArgs(p repositoryProfile, record *publicationRecord, owner string) ([]string, error) {
	keys, err := store.scopeKeys(p)
	if err != nil {
		return nil, err
	}
	if record == nil || record.Key == "" || record.Fingerprint == "" || record.Branch == "" || !shaPattern.MatchString(record.BaseSHA) || owner == "" || record.RepositoryID != p.RepositoryID || !strings.EqualFold(record.Repository, p.Repository) || record.BaseBranch != p.BaseBranch {
		return nil, fmt.Errorf("publication coordination requires a matching immutable journal record and owner")
	}
	return append(keys, store.recordKey(record.Key)), nil
}

func publicationLeaseMilliseconds(ttl time.Duration) (int64, error) {
	if ttl <= 0 {
		return 0, fmt.Errorf("publication coordination lease duration must be positive")
	}
	// Ceil without overflowing a time.Duration at its maximum value.
	millis := int64(ttl / time.Millisecond)
	if ttl%time.Millisecond != 0 {
		millis++
	}
	return millis, nil
}

func (store *redisPublicationStore) BeginScope(ctx context.Context, p repositoryProfile, record *publicationRecord, owner string, ttl time.Duration) error {
	keys, err := store.scopeMutationArgs(p, record, owner)
	if err != nil {
		return err
	}
	millis, err := publicationLeaseMilliseconds(ttl)
	if err != nil {
		return err
	}
	if err := store.CheckPolicy(ctx); err != nil {
		return err
	}
	seed, err := json.Marshal(publicationScopeIntent{Key: record.Key, Fingerprint: record.Fingerprint, Branch: record.Branch, BaseSHA: record.BaseSHA})
	if err != nil {
		return err
	}
	generation, err := newPublicationScopeToken()
	if err != nil {
		return err
	}
	result, err := store.client.Eval(ctx, publicationScopeBeginScript, keys, record.Key, record.Fingerprint, owner, millis, string(seed), generation).Int()
	if err == nil && result == -1 {
		problem := scopeMutationResult(result, nil, record, true)
		if scope, readErr := store.Scope(ctx, p); readErr == nil && scope.Pending != nil {
			if operation, ok := problem.(*operationError); ok {
				operation.Problem.Details["publication_key"] = scope.Pending.Key
				operation.Problem.Details["branch"] = scope.Pending.Branch
			}
		}
		return problem
	}
	return scopeMutationResult(result, err, record, true)
}

const publicationScopeCheckScript = `
if redis.call('HGET', KEYS[1], 'pending_key') ~= ARGV[1] or redis.call('HGET', KEYS[1], 'pending_fingerprint') ~= ARGV[2] then return -2 end
if redis.call('GET', KEYS[2]) ~= ARGV[3] then return -2 end
if redis.call('HGET', KEYS[3], 'fingerprint') ~= ARGV[2] then return -3 end
redis.call('PEXPIRE', KEYS[2], ARGV[4])
return 1
`

// CheckScope is called immediately before each GitHub mutation. A lost worker
// cannot renew or clear its successor's lease, even for the same immutable intent.
func (store *redisPublicationStore) CheckScope(ctx context.Context, p repositoryProfile, record *publicationRecord, owner string, ttl time.Duration) error {
	keys, err := store.scopeMutationArgs(p, record, owner)
	if err != nil {
		return err
	}
	millis, err := publicationLeaseMilliseconds(ttl)
	if err != nil {
		return err
	}
	if err := store.CheckPolicy(ctx); err != nil {
		return err
	}
	result, err := store.client.Eval(ctx, publicationScopeCheckScript, keys, record.Key, record.Fingerprint, owner, millis).Int()
	return scopeMutationResult(result, err, record, false)
}

const publicationScopeFinishScript = `
if ARGV[4] == '1' and redis.call('HGET', KEYS[1], 'finished_owner') == ARGV[3] and redis.call('HGET', KEYS[1], 'finished_key') == ARGV[1] and redis.call('HGET', KEYS[1], 'finished_fingerprint') == ARGV[2] then return 1 end
if redis.call('HGET', KEYS[1], 'pending_key') ~= ARGV[1] or redis.call('HGET', KEYS[1], 'pending_fingerprint') ~= ARGV[2] or redis.call('GET', KEYS[2]) ~= ARGV[3] then return -2 end
if redis.call('HGET', KEYS[3], 'fingerprint') ~= ARGV[2] then return -3 end
local attempted = redis.call('HGET', KEYS[3], 'pr_attempted')
if attempted ~= '0' and attempted ~= '1' then return -3 end
if ARGV[4] == '1' then
  local commit = redis.call('HGET', KEYS[3], 'commit_sha')
  local number = tonumber(redis.call('HGET', KEYS[3], 'pr_number') or '')
  if attempted ~= '1' or not commit or string.len(commit) ~= 40 or not string.match(commit, '^[0-9a-f]+$') or not number or number <= 0 then return -3 end
  if not redis.call('HGET', KEYS[3], 'scope_generation') then
    redis.call('HSET', KEYS[3], 'scope_generation', ARGV[5])
    redis.call('HSET', KEYS[1], 'generation', ARGV[5])
  end
  redis.call('HSET', KEYS[1], 'finished_owner', ARGV[3], 'finished_key', ARGV[1], 'finished_fingerprint', ARGV[2])
elseif attempted == '1' then
  redis.call('DEL', KEYS[2])
  return 1
end
redis.call('HDEL', KEYS[1], 'pending', 'pending_key', 'pending_fingerprint')
redis.call('DEL', KEYS[2])
return 1
`

// FinishScope clears an owner only after a durable PR receipt, or a safe abort
// before ClaimPR. An uncertain PR POST retains its intent without any TTL.
func (store *redisPublicationStore) FinishScope(ctx context.Context, p repositoryProfile, record *publicationRecord, owner string, completed bool) error {
	keys, err := store.scopeMutationArgs(p, record, owner)
	if err != nil {
		return err
	}
	if err := store.CheckPolicy(ctx); err != nil {
		return err
	}
	generation, err := newPublicationScopeToken()
	if err != nil {
		return err
	}
	complete := "0"
	if completed {
		complete = "1"
	}
	result, err := store.client.Eval(ctx, publicationScopeFinishScript, keys, record.Key, record.Fingerprint, owner, complete, generation).Int()
	return scopeMutationResult(result, err, record, false)
}

func scopeMutationResult(result int, err error, record *publicationRecord, acquiring bool) error {
	if err != nil {
		return fmt.Errorf("update publication coordination: %w", core.RedactSensitiveError(err))
	}
	if result == 1 {
		return nil
	}
	code, message := "PUBLICATION_COORDINATION_LOST", "Publication ownership changed or expired; inspect recorded effects before further writes"
	if acquiring && result == -1 {
		code, message = "PUBLICATION_COORDINATION_PENDING", "Another publication is active or unresolved for this repository/base; inspect its original publication key before further writes"
	}
	if result == -3 {
		code, message = "PUBLICATION_STATE_CONFLICT", "Publication coordination does not match the durable publication record"
	}
	problem := localError(409, code, message)
	problem.Problem.Details = map[string]string{"publication_key": record.Key, "branch": record.Branch, "retry_mode": "inspect_then_reconcile"}
	return problem
}
