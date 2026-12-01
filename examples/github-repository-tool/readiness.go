package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

type readinessProbe struct {
	timeout time.Duration
	quota   func(context.Context) error
	journal func(context.Context) error // Only write-enabled profiles need a journal.
	active  sync.Mutex
}

func (p *readinessProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if p.quota == nil || !p.active.TryLock() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), p.timeout)
	defer cancel()
	done := make(chan error, 1)
	// Redis commands can outlive a context deadline. Only the outstanding
	// worker releases the slot so repeated probes cannot accumulate commands.
	go func() {
		err := p.quota(ctx)
		if err == nil && ctx.Err() == nil && p.journal != nil {
			err = p.journal(ctx)
		}
		p.active.Unlock()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil && ctx.Err() == nil {
			w.WriteHeader(http.StatusOK)
			return
		}
	case <-ctx.Done():
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}
