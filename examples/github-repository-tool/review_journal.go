package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

// Review intents live in the same durable journal as publications. A record is
// written before the review is sent to GitHub, so an attempt whose outcome is
// unknown (a cancelled caller, a timeout, a restart) is remembered and is never
// sent again. Like a pending publication, such a record has no expiry: waiting
// is not proof that GitHub created nothing.

const (
	reviewAttempting = "attempting"
	reviewCompleted  = "completed"
)

// reviewRecord is the journal's memory of one review_key on one pull request.
type reviewRecord struct {
	// Only these original inline comments may have source quoted in replies.
	// An absent legacy field grants no permissions.
	PublicReplyRoots []string
	PosterID         string
	AuthorID         int64
	Intent           string
	State            string
	Attempt          int
	AttemptedAt      time.Time
	HeadSHA          string
	Event            string
	CommentCount     int
	ReviewID         int64
	URL              string
	ReviewState      string
	ReviewCommit     string
	BodyHash         string
}

// Match the immutable review revision and original position as well as the
// body. Editing a GitHub comment cannot grant permission to quote source.
func replyRootDigest(path, side string, line int, body string) string {
	if side == "" {
		side = "RIGHT"
	}
	raw, _ := json.Marshal([]any{path, side, line, body})
	return hashBytes(raw)
}

func publicReplyRoots(request createReviewRequest) []string {
	// GitHub can host two findings at one original position. An edited
	// private comment could copy its public neighbor's body, so the more
	// restrictive policy wins for every comment at that position.
	type anchor struct {
		path, side string
		line       int
	}
	position := func(c reviewComment) anchor {
		side := c.Side
		if side == "" {
			side = "RIGHT"
		}
		return anchor{c.Path, side, c.Line}
	}
	private := make(map[anchor]bool)
	for _, c := range request.Comments {
		if !c.AllowSourceReply {
			private[position(c)] = true
		}
	}
	var roots []string
	for _, c := range request.Comments {
		if !private[position(c)] {
			roots = append(roots, replyRootDigest(c.Path, c.Side, c.Line, c.Body))
		}
	}
	return roots
}

func (r reviewRecord) allowsSourceReply(root discussionComment) bool {
	return root.OriginalCommitSHA == r.HeadSHA && root.OriginalLine > 0 &&
		slices.Contains(r.PublicReplyRoots, replyRootDigest(root.Path, root.Side, root.OriginalLine, root.Body))
}

// reviewJournal is the durable state the review capability needs. It is a
// separate interface from publicationStore so publication code and its fakes
// are unaffected.
type reviewJournal interface {
	LoadReview(ctx context.Context, keyDigest string) (*reviewRecord, error)
	BeginReview(ctx context.Context, keyDigest string, record reviewRecord, capacity int) (bool, error)
	CompleteReview(ctx context.Context, keyDigest string, review githubReview) error
	AbandonReview(ctx context.Context, keyDigest string, attempt int) error
	CheckPolicy(ctx context.Context) error
}

func (store *redisPublicationStore) reviewKey(keyDigest string) string {
	return store.prefix + ":review:" + keyDigest
}

func (store *redisPublicationStore) reviewIndex() string { return store.prefix + ":reviews" }

func (store *redisPublicationStore) LoadReview(ctx context.Context, keyDigest string) (*reviewRecord, error) {
	fields, err := store.client.HGetAll(ctx, store.reviewKey(keyDigest)).Result()
	if err != nil {
		return nil, fmt.Errorf("read review journal record: %w", core.RedactSensitiveError(err))
	}
	if len(fields) == 0 {
		return nil, nil
	}
	record := reviewRecord{Intent: fields["intent"], State: fields["state"], HeadSHA: fields["head_sha"], Event: fields["event"],
		URL: fields["url"], ReviewState: fields["review_state"], ReviewCommit: fields["review_commit"]}
	record.PosterID = fields["poster_id"]
	record.BodyHash = fields["body_hash"]
	if raw := fields["public_reply_roots"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &record.PublicReplyRoots); err != nil {
			return nil, fmt.Errorf("invalid review reply policy: %w", err)
		}
	}
	record.AuthorID, _ = strconv.ParseInt(fields["author_id"], 10, 64)
	attempt, errAttempt := strconv.Atoi(fields["attempt"])
	millis, errAt := strconv.ParseInt(fields["attempted_at"], 10, 64)
	if record.Intent == "" || (record.State != reviewAttempting && record.State != reviewCompleted) || errAttempt != nil || attempt < 1 || errAt != nil {
		return nil, fmt.Errorf("review journal record is invalid")
	}
	record.Attempt, record.AttemptedAt = attempt, time.UnixMilli(millis)
	record.CommentCount, _ = strconv.Atoi(fields["comment_count"])
	if record.State == reviewCompleted {
		id, err := strconv.ParseInt(fields["review_id"], 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("review journal receipt is invalid")
		}
		record.ReviewID = id
	}
	return &record, nil
}

// All review record mutations are Lua-atomic, like publication records.
const reviewBeginScript = `
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
if redis.call('SCARD', KEYS[2]) >= tonumber(ARGV[1]) then return -1 end
redis.call('HSET', KEYS[1], 'intent', ARGV[2], 'state', 'attempting', 'attempt', '1', 'attempted_at', ARGV[3], 'head_sha', ARGV[4], 'event', ARGV[5], 'comment_count', ARGV[6], 'poster_id', ARGV[7], 'public_reply_roots', ARGV[8])
redis.call('HSET', KEYS[1], 'body_hash', ARGV[9])
redis.call('SADD', KEYS[2], KEYS[1])
return 1
`

// BeginReview records a first attempt. It returns false when a record for this
// key already exists, which means another attempt owns it.
func (store *redisPublicationStore) BeginReview(ctx context.Context, keyDigest string, record reviewRecord, capacity int) (bool, error) {
	if err := store.CheckPolicy(ctx); err != nil {
		return false, err
	}
	roots, err := json.Marshal(record.PublicReplyRoots)
	if err != nil {
		return false, err
	}
	result, err := store.client.Eval(ctx, reviewBeginScript, []string{store.reviewKey(keyDigest), store.reviewIndex()},
		capacity, record.Intent, strconv.FormatInt(record.AttemptedAt.UnixMilli(), 10), record.HeadSHA, record.Event, strconv.Itoa(record.CommentCount), record.PosterID, string(roots), record.BodyHash).Int()
	if err != nil {
		return false, fmt.Errorf("create review journal record: %w", core.RedactSensitiveError(err))
	}
	if result == -1 {
		return false, localError(422, "LIMIT_EXCEEDED", fmt.Sprintf("review journal holds its configured maximum of %d records; an operator can raise REPOSITORY_TOOL_MAX_REVIEW_RECORDS", capacity))
	}
	return result == 1, nil
}

const reviewCompleteScript = `
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
if redis.call('HGET', KEYS[1], 'state') == 'completed' and redis.call('HGET', KEYS[1], 'review_id') ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], 'state', 'completed', 'review_id', ARGV[1], 'url', ARGV[2], 'review_state', ARGV[3], 'review_commit', ARGV[4])
if ARGV[5] ~= '0' then redis.call('HSET', KEYS[1], 'author_id', ARGV[5]) end
return 1
`

// CompleteReview stores the identity of the review GitHub holds.
func (store *redisPublicationStore) CompleteReview(ctx context.Context, keyDigest string, review githubReview) error {
	var authorID int64
	if review.posterConfirmed && review.User != nil {
		authorID = review.User.ID
	}
	completed, err := store.client.Eval(ctx, reviewCompleteScript, []string{store.reviewKey(keyDigest)},
		strconv.FormatInt(review.ID, 10), review.URL, review.State, review.CommitID, authorID).Int()
	if err != nil {
		return fmt.Errorf("complete review journal record: %w", core.RedactSensitiveError(err))
	}
	if completed != 1 {
		return fmt.Errorf("review journal receipt missing or conflicting")
	}
	return nil
}

const reviewAbandonScript = `
if redis.call('HGET', KEYS[1], 'state') ~= 'attempting' or redis.call('HGET', KEYS[1], 'attempt') ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1])
redis.call('SREM', KEYS[2], KEYS[1])
return 1
`

// AbandonReview removes the record of an attempt GitHub definitely refused, so
// the caller can correct the review and use the key again.
func (store *redisPublicationStore) AbandonReview(ctx context.Context, keyDigest string, attempt int) error {
	if _, err := store.client.Eval(ctx, reviewAbandonScript, []string{store.reviewKey(keyDigest), store.reviewIndex()}, strconv.Itoa(attempt)).Int(); err != nil {
		return fmt.Errorf("remove review journal record: %w", core.RedactSensitiveError(err))
	}
	return nil
}
