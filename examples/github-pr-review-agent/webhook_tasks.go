package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
)

const (
	webhookTaskPrefix         = "webhook-review-"
	webhookAttemptSeparator   = "/"
	webhookLease              = 30 * time.Second
	webhookRetention          = 7 * 24 * time.Hour
	maxWebhookTasks           = 10000
	defaultWebhookMaxAttempts = 3
)

var errWebhookLeaseLost = errors.New("webhook review attempt no longer owns the task")

// Webhook admission is also the durable queue. A due member represents an
// unclaimed task or an expired attempt. All mutations use one Redis hash slot.
type webhookTasks struct {
	client      redis.UniversalClient
	keys        core.RedisKeyspace
	maxAttempts int
}

func (w *webhookTasks) key(name string) string {
	return w.keys.Tagged("pr-review-webhook", "", name)
}

func (w *webhookTasks) stateKeys() []string {
	return []string{w.key("tasks"), w.key("due"), w.key("attempts"), w.key("retained"), w.key("abandoned")}
}

func webhookDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

const webhookNow = `
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
`

var admitWebhook = redis.NewScript(webhookNow + `
local expired = redis.call('ZRANGEBYSCORE', KEYS[4], '-inf', now, 'LIMIT', 0, 64)
for _, id in ipairs(expired) do
  redis.call('HDEL', KEYS[1], id)
  redis.call('ZREM', KEYS[4], id)
  redis.call('HDEL', KEYS[5], id)
end
local delivery = redis.call('GET', KEYS[6])
if delivery and delivery ~= ARGV[1] then return -2 end
local exists = redis.call('HEXISTS', KEYS[1], ARGV[1])
if exists == 0 then
  if redis.call('HLEN', KEYS[1]) >= tonumber(ARGV[4]) then return -1 end
  redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
  redis.call('ZADD', KEYS[2], now, ARGV[1])
end
redis.call('SET', KEYS[6], ARGV[1], 'PX', ARGV[3])
return 1 - exists
`)

func (w *webhookTasks) admit(ctx context.Context, task *core.Task, delivery string) (bool, error) {
	raw, err := json.Marshal(task)
	if err != nil {
		return false, err
	}
	if delivery == "" {
		delivery = task.ID
	}
	n, err := admitWebhook.Run(ctx, w.client, append(w.stateKeys(), w.key("delivery-"+webhookDigest(delivery))),
		task.ID, raw, webhookRetention.Milliseconds(), maxWebhookTasks).Int()
	if err != nil {
		return false, err
	}
	if n < 0 {
		return false, errors.New("webhook admission capacity or delivery identity conflict")
	}
	return n == 1, nil
}

var claimWebhook = redis.NewScript(webhookNow + `
local due = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', now, 'LIMIT', 0, 1)
if #due == 0 then return nil end
local id = due[1]
local task = redis.call('HGET', KEYS[1], id)
if not task then
  redis.call('ZREM', KEYS[2], id)
  redis.call('HDEL', KEYS[3], id)
  redis.call('HDEL', KEYS[5], id)
  return nil
end
-- An expired lease still has an owner. Graceful release clears the owner.
local abandoned = tonumber(redis.call('HGET', KEYS[5], id) or '0')
if redis.call('HEXISTS', KEYS[3], id) == 1 then
  abandoned = redis.call('HINCRBY', KEYS[5], id, 1)
end
redis.call('HSET', KEYS[3], id, ARGV[1])
redis.call('ZADD', KEYS[2], now + tonumber(ARGV[2]), id)
if abandoned >= tonumber(ARGV[3]) then return {task, 'exhausted'} end
return {task, 'claimed'}
`)

func (w *webhookTasks) claim(ctx context.Context) (*core.Task, error) {
	attempt := uuid.NewString()
	limit := w.maxAttempts
	if limit == 0 {
		limit = defaultWebhookMaxAttempts
	}
	claim, err := claimWebhook.Run(ctx, w.client, w.stateKeys(), attempt, webhookLease.Milliseconds(), limit).StringSlice()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var task core.Task
	if err := json.Unmarshal([]byte(claim[0]), &task); err != nil {
		return nil, err
	}
	task.ID += webhookAttemptSeparator + attempt
	if claim[1] == "exhausted" {
		// Use the new lease to fence off stale workers. Preserve any retained draft.
		now := time.Now().UTC()
		task.CompletedAt, task.Status = &now, core.TaskStatusFailed
		task.Error = &core.TaskError{Code: "WEBHOOK_ATTEMPTS_EXHAUSTED", Message: "The worker repeatedly lost its lease before completing the webhook task."}
		return nil, w.update(ctx, &task)
	}
	return &task, nil
}

func (w *webhookTasks) get(ctx context.Context, id string) (*core.Task, error) {
	raw, err := w.client.HGet(ctx, w.key("tasks"), id).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, core.ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	var task core.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

const ownsWebhook = `
local due = redis.call('ZSCORE', KEYS[2], ARGV[1])
if not due or tonumber(due) <= now or redis.call('HGET', KEYS[3], ARGV[1]) ~= ARGV[2] then
  return 0
end
`

var renewWebhook = redis.NewScript(webhookNow + ownsWebhook + `
redis.call('ZADD', KEYS[2], now + tonumber(ARGV[3]), ARGV[1])
return 1
`)

var releaseWebhook = redis.NewScript(webhookNow + ownsWebhook + `
redis.call('ZADD', KEYS[2], now, ARGV[1])
redis.call('HDEL', KEYS[3], ARGV[1])
return 1
`)

func (a *PRReviewAgent) withWebhookLease(lifecycle context.Context, handler core.TaskHandler) core.TaskHandler {
	return func(ctx context.Context, task *core.Task, reporter core.ProgressReporter) error {
		if !strings.HasPrefix(task.ID, webhookTaskPrefix) {
			return handler(ctx, task, reporter)
		}
		if err := a.webhookTasks.renew(ctx, task.ID); err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(webhookLease / 3)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := a.webhookTasks.renew(ctx, task.ID); err != nil {
						cancel()
						return
					}
				}
			}
		}()
		defer func() {
			cancel()
			<-done
			if lifecycle.Err() != nil {
				cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
				defer stop()
				id, attempt, _ := strings.Cut(task.ID, webhookAttemptSeparator)
				_ = releaseWebhook.Run(cleanup, a.webhookTasks.client, a.webhookTasks.stateKeys(), id, attempt).Err()
			}
		}()
		return handler(ctx, task, reporter)
	}
}

func (w *webhookTasks) renew(ctx context.Context, attemptID string) error {
	id, attempt, ok := strings.Cut(attemptID, webhookAttemptSeparator)
	if !ok {
		return errWebhookLeaseLost
	}
	n, err := renewWebhook.Run(ctx, w.client, w.stateKeys(), id, attempt, webhookLease.Milliseconds()).Int()
	return webhookLeaseResult(n, err)
}

var updateWebhook = redis.NewScript(webhookNow + ownsWebhook + `
redis.call('HSET', KEYS[1], ARGV[1], ARGV[3])
if ARGV[4] == '1' then
  redis.call('ZREM', KEYS[2], ARGV[1])
  redis.call('HDEL', KEYS[3], ARGV[1])
  redis.call('HDEL', KEYS[5], ARGV[1])
  redis.call('ZADD', KEYS[4], now + tonumber(ARGV[5]), ARGV[1])
end
return 1
`)

func (w *webhookTasks) update(ctx context.Context, task *core.Task) error {
	id, attempt, ok := strings.Cut(task.ID, webhookAttemptSeparator)
	if !ok {
		return errWebhookLeaseLost
	}
	logical := *task
	logical.ID = id
	raw, err := json.Marshal(&logical)
	if err != nil {
		return err
	}
	flag := "0"
	if task.Status.IsTerminal() {
		flag = "1"
	}
	n, err := updateWebhook.Run(ctx, w.client, w.stateKeys(), id, attempt, raw, flag, webhookRetention.Milliseconds()).Int()
	return webhookLeaseResult(n, err)
}

func webhookLeaseResult(n int, err error) error {
	if err != nil {
		return err
	}
	if n != 1 {
		return errWebhookLeaseLost
	}
	return nil
}

var cancelWebhook = redis.NewScript(webhookNow + `
if not redis.call('ZSCORE', KEYS[2], ARGV[1]) then return 0 end
if redis.call('HGET', KEYS[1], ARGV[1]) ~= ARGV[2] then return -1 end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[3])
redis.call('ZREM', KEYS[2], ARGV[1])
redis.call('HDEL', KEYS[3], ARGV[1])
redis.call('HDEL', KEYS[5], ARGV[1])
redis.call('ZADD', KEYS[4], now + tonumber(ARGV[4]), ARGV[1])
return 1
`)

func (w *webhookTasks) cancel(ctx context.Context, id string) error {
	for range 4 {
		raw, err := w.client.HGet(ctx, w.key("tasks"), id).Bytes()
		if errors.Is(err, redis.Nil) {
			return core.ErrTaskNotFound
		}
		if err != nil {
			return err
		}
		var task core.Task
		if err := json.Unmarshal(raw, &task); err != nil {
			return err
		}
		if task.Status.IsTerminal() {
			return core.ErrTaskNotCancellable
		}
		now := time.Now()
		task.Status, task.CancelledAt = core.TaskStatusCancelled, &now
		cancelled, err := json.Marshal(&task)
		if err != nil {
			return err
		}
		n, err := cancelWebhook.Run(ctx, w.client, w.stateKeys(), id, raw, cancelled, webhookRetention.Milliseconds()).Int()
		if err != nil || n == 1 {
			return err
		}
		if n == 0 {
			return core.ErrTaskNotCancellable
		}
	}
	return fmt.Errorf("webhook review changed during cancellation")
}

type webhookTaskQueue struct {
	core.TaskQueue
	webhooks *webhookTasks
}

func (q webhookTaskQueue) Dequeue(ctx context.Context, timeout time.Duration) (*core.Task, error) {
	task, err := q.webhooks.claim(ctx)
	if task != nil || err != nil {
		return task, err
	}
	return q.TaskQueue.Dequeue(ctx, timeout)
}

func (q webhookTaskQueue) Acknowledge(ctx context.Context, id string) error {
	if strings.HasPrefix(id, webhookTaskPrefix) {
		// A terminal, fenced store update settles the logical task. A lost
		// acknowledgment cannot acknowledge another worker's attempt.
		return nil
	}
	return q.TaskQueue.Acknowledge(ctx, id)
}

type webhookTaskStore struct {
	core.TaskStore
	webhooks *webhookTasks
}

func (s webhookTaskStore) Get(ctx context.Context, id string) (*core.Task, error) {
	if strings.HasPrefix(id, webhookTaskPrefix) {
		return s.webhooks.get(ctx, id)
	}
	// Older callers may hold the original comment ID. Once dispatch is durable,
	// return the authoritative worker state, including its publication receipt.
	if strings.HasPrefix(id, "pr-comment-") {
		task, err := s.webhooks.get(ctx, webhookTaskPrefix+id)
		if !errors.Is(err, core.ErrTaskNotFound) {
			return task, err
		}
	}
	return s.TaskStore.Get(ctx, id)
}

func (s webhookTaskStore) Update(ctx context.Context, task *core.Task) error {
	if strings.HasPrefix(task.ID, webhookTaskPrefix) {
		return s.webhooks.update(ctx, task)
	}
	return s.TaskStore.Update(ctx, task)
}

func (s webhookTaskStore) Cancel(ctx context.Context, id string) error {
	if strings.HasPrefix(id, webhookTaskPrefix) {
		return s.webhooks.cancel(ctx, id)
	}
	if strings.HasPrefix(id, "pr-comment-") {
		task, err := s.Get(ctx, id)
		if err != nil {
			return err
		}
		if task.ID != id {
			return s.webhooks.cancel(ctx, task.ID)
		}
	}
	return s.TaskStore.Cancel(ctx, id)
}

var retainWebhookPublication = redis.NewScript(`
local raw = redis.call('HGET', KEYS[1], ARGV[1])
if not raw then return 0 end
local current = cjson.decode(raw)
if current.status ~= 'completed' then return 0 end
if current.result then
  if current.result.review_id and current.result.review_id > 0 then return 1 end
  if current.result.receipt and current.result.receipt.comment_id and current.result.receipt.comment_id > 0 then return 1 end
end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
return 1
`)

func (s webhookTaskStore) updatePublication(ctx context.Context, task *core.Task) error {
	if !strings.HasPrefix(task.ID, webhookTaskPrefix) {
		return s.TaskStore.Update(ctx, task)
	}
	raw, err := json.Marshal(task)
	if err != nil {
		return err
	}
	n, err := retainWebhookPublication.Run(ctx, s.webhooks.client, []string{s.webhooks.key("tasks")}, task.ID, raw).Int()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("completed review is no longer available")
	}
	return nil
}

func (a *PRReviewAgent) saveCompletedPublication(ctx context.Context, task *core.Task) error {
	if store, ok := a.TaskStore.(webhookTaskStore); ok {
		return store.updatePublication(ctx, task)
	}
	return a.TaskStore.Update(ctx, task)
}
