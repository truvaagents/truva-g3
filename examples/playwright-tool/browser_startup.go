package main

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

// browserRuntimeStartup verifies local prerequisites without coupling liveness
// to Node startup. Framework.Run owns cancellation and joins this runnable.
type browserRuntimeStartup struct {
	check       func(context.Context) error
	timeout     time.Duration
	interval    time.Duration
	logger      core.Logger
	initialized atomic.Bool
}

func (s *browserRuntimeStartup) ready(context.Context) error {
	if !s.initialized.Load() {
		return errors.New("browser runtime is initializing")
	}
	return nil
}

func (s *browserRuntimeStartup) Start(ctx context.Context) error {
	interval := s.interval
	if interval <= 0 {
		interval = core.DefaultConfig().Discovery.RetryInterval
	}
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, s.timeout)
		err := s.check(attempt)
		attemptErr := attempt.Err()
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && attemptErr == nil {
			s.initialized.Store(true)
			s.logger.InfoWithContext(ctx, "Browser runtime initialized", map[string]any{"operation": "browser_runtime_start", "status": "ready"})
			return nil
		}
		s.logger.WarnWithContext(ctx, "Browser runtime unavailable, retrying", map[string]any{"operation": "browser_runtime_start", "status": "retry", "error_type": "runtime_unavailable"})
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return ctx.Err()
}
