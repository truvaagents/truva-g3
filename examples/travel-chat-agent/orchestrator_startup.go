package main

import (
	"context"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type startupTask func(context.Context) error

func (run startupTask) Start(ctx context.Context) error { return run(ctx) }

func waitForDiscovery(ctx context.Context, discovery func() core.Discovery) core.Discovery {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if current := discovery(); current != nil {
			return current
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return nil
}

// Construction and validation finish before this function. Start initially
// loads the catalog from discovery, which can fail while Redis is recovering.
func startCatalog(ctx context.Context, orchestrator *orchestration.AIOrchestrator, interval time.Duration, logger core.Logger) error {
	if interval <= 0 {
		interval = core.DefaultConfig().Discovery.RetryInterval
	}
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, interval)
		err := orchestrator.Start(attempt)
		cancel()
		if err == nil && ctx.Err() == nil {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
		logger.WarnWithContext(ctx, "Orchestrator catalog unavailable, retrying", map[string]any{
			"operation": "orchestrator_start", "status": "retry", "error_type": "catalog_unavailable",
		})
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	orchestrator.Stop()
	return ctx.Err()
}
