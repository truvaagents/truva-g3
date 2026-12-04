package main

import "net/http"

// Local configuration and handlers are initialized before the server starts.
func toolProbes(next http.Handler) http.Handler {
	probes := http.NewServeMux()
	probes.HandleFunc("GET /live", respondOK)
	probes.HandleFunc("GET /ready", respondOK)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live" || r.URL.Path == "/ready" {
			probes.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func respondOK(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}
