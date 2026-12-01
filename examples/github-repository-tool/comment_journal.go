package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
)

// A thread stays blocked from BeginReply until a confirmed receipt is saved.
// Neither a lease expiry nor an absent GitHub result proves a POST failed.
// Records and outgoing IDs deliberately have no TTL, including after deletion
// or editing of a GitHub comment. Logical poster identity is separate from the
// GitHub numeric user ID: humans can share the credential used by this example.
type replyRecord struct {
	ReceiptID                                         string
	Key, Intent, PosterID, Kind, Thread, Marker, Body string
	RepositoryID, SourceID, RootID, ExpectedAuthorID  int64
	PRNumber                                          int
	CommentID, AuthorID                               int64
	AuthorLogin, URL                                  string
}

type commentJournal interface {
	ReadCommentOrigin(context.Context, string, int64) (*replyRecord, *replyRecord, error)
	LoadReply(context.Context, string) (*replyRecord, error)
	PendingReply(context.Context, string) (*replyRecord, error)
	OutgoingReply(context.Context, string, int64) (*replyRecord, error)
	BeginReply(context.Context, replyRecord, int) (bool, error)
	CompleteReply(context.Context, replyRecord) error
	AbandonReply(context.Context, replyRecord) error
}

// Read both origin facts in one Redis snapshot. Separate outgoing/pending
// reads could straddle CompleteReply: miss the new outgoing ID before the
// commit, then miss the removed pending flag after it, falsely admitting the
// agent's comment to the model.
const commentOriginScript = `
local outgoing = redis.call('GET', KEYS[1])
local pending = redis.call('GET', KEYS[2])
local function record(key)
  if not key then return '' end
  local value = redis.call('GET', ARGV[1] .. key)
  if not value then return redis.error_reply('missing durable origin record') end
  return value
end
return {record(outgoing), record(pending)}
`

func (s *redisPublicationStore) ReadCommentOrigin(ctx context.Context, thread string, id int64) (*replyRecord, *replyRecord, error) {
	values, err := s.client.Eval(ctx, commentOriginScript, []string{s.replyOutgoing(thread, id), s.replyPending(thread)}, s.prefix+":reply:").StringSlice()
	if err != nil {
		return nil, nil, core.RedactSensitiveError(err)
	}
	if len(values) != 2 {
		return nil, nil, fmt.Errorf("invalid durable origin snapshot")
	}
	var records [2]*replyRecord
	for i, value := range values {
		if value == "" {
			continue
		}
		var r replyRecord
		if err := json.Unmarshal([]byte(value), &r); err != nil || r.Thread != thread || r.Key == "" || r.Intent == "" {
			return nil, nil, fmt.Errorf("invalid durable comment origin record")
		}
		records[i] = &r
	}
	return records[0], records[1], nil
}

func (s *redisPublicationStore) replyKey(key string) string { return s.prefix + ":reply:" + key }
func (s *redisPublicationStore) replyPending(thread string) string {
	return s.prefix + ":reply-pending:" + thread
}
func (s *redisPublicationStore) replyOutgoing(thread string, id int64) string {
	return s.prefix + ":reply-outgoing:" + thread + ":" + strconv.FormatInt(id, 10)
}

func (s *redisPublicationStore) LoadReply(ctx context.Context, key string) (*replyRecord, error) {
	data, err := s.client.Get(ctx, s.replyKey(key)).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, core.RedactSensitiveError(err)
	}
	var r replyRecord
	if err := json.Unmarshal(data, &r); err != nil || r.Key != key || r.Intent == "" || r.Thread == "" {
		return nil, fmt.Errorf("invalid durable reply record")
	}
	return &r, nil
}

func (s *redisPublicationStore) replyReference(ctx context.Context, ref string) (*replyRecord, error) {
	key, err := s.client.Get(ctx, ref).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, core.RedactSensitiveError(err)
	}
	r, err := s.LoadReply(ctx, key)
	if err == nil && r == nil {
		err = fmt.Errorf("missing durable reply referenced by index")
	}
	return r, err
}
func (s *redisPublicationStore) PendingReply(ctx context.Context, thread string) (*replyRecord, error) {
	return s.replyReference(ctx, s.replyPending(thread))
}
func (s *redisPublicationStore) OutgoingReply(ctx context.Context, thread string, id int64) (*replyRecord, error) {
	return s.replyReference(ctx, s.replyOutgoing(thread, id))
}

const replyBeginScript = `
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
if redis.call('EXISTS', KEYS[2]) == 1 then return 0 end
if redis.call('SCARD', KEYS[3]) >= tonumber(ARGV[3]) then return -1 end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], ARGV[2])
redis.call('SADD', KEYS[3], ARGV[2])
return 1
`

func (s *redisPublicationStore) BeginReply(ctx context.Context, r replyRecord, capacity int) (bool, error) {
	if err := s.CheckPolicy(ctx); err != nil {
		return false, err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	result, err := s.client.Eval(ctx, replyBeginScript, []string{s.replyKey(r.Key), s.replyPending(r.Thread), s.prefix + ":replies"}, data, r.Key, capacity).Int()
	if err != nil {
		return false, core.RedactSensitiveError(err)
	}
	if result == -1 {
		return false, fmt.Errorf("durable reply journal capacity reached")
	}
	return result == 1, nil
}

const replyCompleteScript = `
local old = redis.call('GET', KEYS[1])
if not old then return 0 end
local r = cjson.decode(old)
if r.Intent ~= ARGV[3] then return 0 end
if r.ReceiptID ~= '' and r.ReceiptID ~= ARGV[4] then return 0 end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[3], ARGV[2])
if redis.call('GET', KEYS[2]) == ARGV[2] then redis.call('DEL', KEYS[2]) end
return 1
`

func (s *redisPublicationStore) CompleteReply(ctx context.Context, r replyRecord) error {
	if err := s.CheckPolicy(ctx); err != nil {
		return err
	}
	if r.CommentID <= 0 || r.AuthorID <= 0 {
		return fmt.Errorf("GitHub reply receipt has no numeric comment/author identity")
	}
	r.ReceiptID = strconv.FormatInt(r.CommentID, 10)
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	result, err := s.client.Eval(ctx, replyCompleteScript, []string{s.replyKey(r.Key), s.replyPending(r.Thread), s.replyOutgoing(r.Thread, r.CommentID)}, data, r.Key, r.Intent, strconv.FormatInt(r.CommentID, 10)).Int()
	if err != nil {
		return core.RedactSensitiveError(err)
	}
	if result != 1 {
		return fmt.Errorf("missing or conflicting durable reply receipt")
	}
	return nil
}

const replyAbandonScript = `
local old = redis.call('GET', KEYS[1])
if not old then return 0 end
local r = cjson.decode(old)
if r.Intent ~= ARGV[2] or r.ReceiptID ~= '' then return 0 end
redis.call('DEL', KEYS[1])
if redis.call('GET', KEYS[2]) == ARGV[1] then redis.call('DEL', KEYS[2]) end
redis.call('SREM', KEYS[3], ARGV[1])
return 1
`

// Only a definite GitHub refusal releases a pending thread. Network errors,
// missing receipts, process exits and server errors must leave it blocked.
func (s *redisPublicationStore) AbandonReply(ctx context.Context, r replyRecord) error {
	if err := s.CheckPolicy(ctx); err != nil {
		return err
	}
	_, err := s.client.Eval(ctx, replyAbandonScript, []string{s.replyKey(r.Key), s.replyPending(r.Thread), s.prefix + ":replies"}, r.Key, r.Intent).Int()
	return core.RedactSensitiveError(err)
}
