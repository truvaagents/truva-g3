package main

import (
	"fmt"
	"os"
	"time"
)

// probeConfig belongs to this application; it does not configure Core.
type probeConfig struct{ Timeout time.Duration }

func defaultProbeConfig() probeConfig { return probeConfig{Timeout: 2 * time.Second} }

func loadProbeConfig() (probeConfig, error) {
	config := defaultProbeConfig()
	if raw, set := os.LookupEnv("TRUVAG3_READINESS_TIMEOUT"); set {
		duration, err := time.ParseDuration(raw)
		if err != nil || duration <= 0 {
			return probeConfig{}, fmt.Errorf("TRUVAG3_READINESS_TIMEOUT must be a positive Go duration")
		}
		config.Timeout = duration
	}
	return config, nil
}
