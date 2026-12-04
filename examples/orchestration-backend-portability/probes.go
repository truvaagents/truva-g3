package main

import (
	"context"
	"net/http"
	"sync"
)

func applicationProbes(config probeConfig, check func(context.Context) error) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		var inFlight sync.Mutex
		ready := http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The slot stays occupied until the check returns, even after a timeout.
			if !inFlight.TryLock() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			defer inFlight.Unlock()
			if check != nil {
				if err := check(r.Context()); err != nil {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			w.WriteHeader(http.StatusOK)
		}), config.Timeout, "readiness check timed out")

		probes := http.NewServeMux()
		probes.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		probes.Handle("GET /ready", ready)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/live" || r.URL.Path == "/ready" {
				probes.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
