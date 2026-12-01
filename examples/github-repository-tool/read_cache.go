package main

import (
	"container/list"
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type immutableObject struct {
	key, value string
	expires    time.Time
}

// Only callers that verified the profile's current GitHub identity can reuse
// content. Path scope and file size limits remain the caller's responsibility.
func authorizedObjectKey(ctx context.Context, p repositoryProfile, kind, sha string) string {
	budget, _ := ctx.Value(invocationKey{}).(*invocationBudget)
	if budget == nil {
		return ""
	}
	budget.readsMu.Lock()
	authorized := budget.identities[immutableRepositoryKey(p)]
	budget.readsMu.Unlock()
	if !authorized {
		return ""
	}
	return immutableRepositoryKey(p) + ":" + p.ID + ":" + p.Version + ":" + strconv.FormatBool(p.AnonymousRead) + ":" + kind + ":" + sha
}

// Bound both aggregate bytes and entry count, including very small blobs.
type immutableObjects struct {
	mu    sync.Mutex
	items map[string]*list.Element
	lru   list.List
	bytes int
}

func (c *immutableObjects) remove(e *list.Element) {
	v := e.Value.(immutableObject)
	c.bytes -= len(v.key) + len(v.value)
	delete(c.items, v.key)
	c.lru.Remove(e)
}

func (c *immutableObjects) get(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.items[key]
	if e == nil {
		return "", false
	}
	v := e.Value.(immutableObject)
	if time.Now().After(v.expires) {
		c.remove(e)
		return "", false
	}
	c.lru.MoveToFront(e)
	return v.value, true
}

func (c *immutableObjects) put(key, value string, budget int) {
	size := len(key) + len(value)
	if key == "" || size > budget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[string]*list.Element)
	}
	if existing := c.items[key]; existing != nil {
		c.remove(existing)
	}
	for c.bytes+size > budget || len(c.items) >= 512 {
		c.remove(c.lru.Back())
	}
	c.items[key] = c.lru.PushFront(immutableObject{key, value, time.Now().Add(10 * time.Minute)})
	c.bytes += size
}

type githubQuotaStore struct {
	client redis.UniversalClient
	prefix string
}

func (s *githubQuotaStore) remaining(ctx context.Context, scope string) (time.Duration, error) {
	return s.client.PTTL(ctx, s.prefix+":"+scope).Result()
}

var setCooldown = redis.NewScript(`
local remaining = redis.call("PTTL", KEYS[1])
if remaining < tonumber(ARGV[1]) then redis.call("SET", KEYS[1], "1", "PX", ARGV[1]) end
return 1
`)

func (s *githubQuotaStore) extend(ctx context.Context, scope string, wait time.Duration) error {
	return setCooldown.Run(ctx, s.client, []string{s.prefix + ":" + scope}, wait.Milliseconds()).Err()
}

type cachedTreeListing struct {
	done    chan struct{}
	entries []gitTreeEntry
	err     error
	expires time.Time
}

type treeListings struct {
	mu      sync.Mutex
	entries map[string]*cachedTreeListing
}

// Each caller must authorize independently before consulting a cached listing.
func (c *treeListings) get(ctx context.Context, p repositoryProfile, revision, prefix string, read func() ([]gitTreeEntry, error)) ([]gitTreeEntry, error) {
	key := immutableRepositoryKey(p) + ":" + p.ID + ":" + p.Version + ":" + strconv.FormatBool(p.AnonymousRead) + ":" + revision + ":" + prefix
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*cachedTreeListing)
	}
	for cachedKey, value := range c.entries {
		if !value.expires.IsZero() && time.Now().After(value.expires) {
			delete(c.entries, cachedKey)
		}
	}
	if found := c.entries[key]; found != nil {
		c.mu.Unlock()
		select {
		case <-found.done:
			return found.entries, found.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	// Bound shared state even during a burst of scans at different revisions.
	if len(c.entries) >= 8 {
		for cachedKey, value := range c.entries {
			if !value.expires.IsZero() {
				delete(c.entries, cachedKey)
				break
			}
		}
		if len(c.entries) >= 8 {
			c.mu.Unlock()
			return read()
		}
	}
	item := &cachedTreeListing{done: make(chan struct{})}
	c.entries[key] = item
	c.mu.Unlock()

	entries, err := read()
	c.mu.Lock()
	item.entries, item.err = entries, err
	item.expires = time.Now().Add(2 * time.Minute)
	if err != nil {
		delete(c.entries, key)
	}
	close(item.done)
	c.mu.Unlock()
	return entries, err
}
