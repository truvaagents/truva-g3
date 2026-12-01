package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	errScanMissing = errors.New("repository scan was not found or expired")
	errScanBusy    = errors.New("a repository scan pass is already in progress")
	errScanStore   = errors.New("repository scan progress is unavailable")
)

type scanStore interface {
	acquire(context.Context, string, string, time.Duration) error
	load(context.Context, string) (*repositoryScan, error)
	save(context.Context, string, string, *repositoryScan) error
	release(context.Context, string, string)
}

type redisScanStore struct {
	client redis.UniversalClient
	prefix string
	ttl    time.Duration
}

func (s redisScanStore) key(id string) string {
	// State and lock share a Redis Cluster slot.
	return s.prefix + ":{" + id + "}"
}

func (s redisScanStore) acquire(ctx context.Context, id, token string, ttl time.Duration) error {
	acquired, err := s.client.SetNX(ctx, s.key(id)+":lock", token, ttl).Result()
	if err != nil {
		return errScanStore
	}
	if !acquired {
		return errScanBusy
	}
	return nil
}

func (s redisScanStore) load(ctx context.Context, id string) (*repositoryScan, error) {
	data, err := s.client.Get(ctx, s.key(id)+":progress").Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errScanMissing
	}
	var scan repositoryScan
	if err != nil || json.Unmarshal(data, &scan) != nil || scan.ID != id {
		return nil, errScanStore
	}
	return &scan, nil
}

var saveScan = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return 0 end
redis.call("SET", KEYS[2], ARGV[2], "PX", ARGV[3])
return 1
`)

func (s redisScanStore) save(ctx context.Context, id, token string, scan *repositoryScan) error {
	data, err := json.Marshal(scan)
	if err != nil {
		return errScanStore
	}
	key := s.key(id)
	ok, err := saveScan.Run(ctx, s.client, []string{key + ":lock", key + ":progress"}, token, data, s.ttl.Milliseconds()).Int()
	if err != nil || ok != 1 {
		return errScanStore
	}
	return nil
}

var releaseScan = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) end
return 0
`)

func (s redisScanStore) release(ctx context.Context, id, token string) {
	_ = releaseScan.Run(ctx, s.client, []string{s.key(id) + ":lock"}, token).Err()
}
