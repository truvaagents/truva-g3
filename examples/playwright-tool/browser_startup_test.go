package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

func TestBrowserStartupRetriesTimeoutAndPublishesSuccess(t *testing.T) {
	var calls atomic.Int32
	startup := &browserRuntimeStartup{timeout: 20 * time.Millisecond, interval: time.Millisecond, logger: &core.NoOpLogger{}}
	startup.check = func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	if startup.ready(t.Context()) == nil {
		t.Fatal("runtime ready before initialization")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := startup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || startup.ready(ctx) != nil {
		t.Fatal("runtime did not recover after timeout")
	}
}

func TestBrowserStartupCancellationStopsRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var calls atomic.Int32
	startup := &browserRuntimeStartup{timeout: time.Second, interval: time.Hour, logger: &core.NoOpLogger{}, check: func(context.Context) error { calls.Add(1); cancel(); return errors.New("missing runtime") }}
	if err := startup.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if calls.Load() != 1 || startup.ready(t.Context()) == nil {
		t.Fatal("cancelled startup published readiness or retried")
	}
}
