package main

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/baggage"
)

const (
	mavenCentralURL      = "https://repo.maven.apache.org/maven2/"
	maxMavenPOMBytes     = 512 << 10
	maxCachedMavenPOMs   = 32
	mavenCacheLifetime   = 10 * time.Minute
	defaultMavenCooldown = time.Minute
	mavenRetryDelay      = 250 * time.Millisecond
)

type mavenLookupIssue string

func (e mavenLookupIssue) Error() string { return string(e) }

const (
	mavenMetadataMissing     mavenLookupIssue = "A parent POM or BOM was not found on Maven Central."
	mavenMetadataPrivate     mavenLookupIssue = "A parent POM or BOM matched a configured private coordinate and was not queried."
	mavenMetadataUnavailable mavenLookupIssue = "A temporary Maven Central failure prevented retrieval of parent POM or BOM metadata."
	mavenMetadataUnresolved  mavenLookupIssue = "Some parent POM or BOM metadata could not be resolved within the supported scope or budget."
)

type mavenServiceUnavailable struct{ retryAt time.Time }

func (mavenServiceUnavailable) Error() string { return mavenMetadataUnavailable.Error() }
func (mavenServiceUnavailable) Unwrap() error { return mavenMetadataUnavailable }

type mavenThrottle struct {
	until  time.Time
	source string
}

func (*mavenThrottle) Error() string { return "Maven Central rate-limited metadata requests" }

func (e *mavenThrottle) remainingSeconds(now time.Time) string {
	wait := max(0, e.until.Sub(now))
	seconds := wait / time.Second
	if wait%time.Second != 0 {
		seconds++
	}
	return strconv.FormatInt(int64(seconds), 10)
}

func mavenRetryTime(now time.Time, hint string) mavenThrottle {
	hint = strings.TrimSpace(hint)
	if hint != "" && strings.Trim(hint, "0123456789") == "" {
		seconds, err := strconv.ParseUint(hint, 10, 64)
		if err != nil || seconds > uint64(math.MaxInt64/int64(time.Second)) {
			return mavenThrottle{now.Add(time.Duration(math.MaxInt64)), "upstream"}
		}
		return mavenThrottle{now.Add(time.Duration(seconds) * time.Second), "upstream"}
	}
	if until, err := http.ParseTime(hint); err == nil {
		return mavenThrottle{until, "upstream"}
	}
	return mavenThrottle{now.Add(defaultMavenCooldown), "local_cooldown"}
}

type cachedMavenPOM struct {
	text    string
	expires time.Time
}

func mavenCentral(client *http.Client, maxRequests int) mavenLoader {
	// A single admission gate makes the cooldown visible before the next
	// outbound lookup. Queued invocations can still cancel independently.
	admission := make(chan struct{}, 1)
	cache := make(map[mavenCoordinates]cachedMavenPOM)
	var cooldown mavenThrottle
	var unavailable mavenServiceUnavailable
	return func(ctx context.Context, coordinates mavenCoordinates) (string, error) {
		if !coordinates.valid() {
			return "", errors.New("invalid Maven metadata coordinates")
		}
		select {
		case admission <- struct{}{}:
			defer func() { <-admission }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		now := time.Now()
		if cached, ok := cache[coordinates]; ok && now.Before(cached.expires) {
			return cached.text, nil
		}
		if now.Before(cooldown.until) {
			throttle := cooldown
			return "", &throttle
		}
		if now.Before(unavailable.retryAt) {
			return "", unavailable
		}
		text, retry, err := fetchMavenPOM(ctx, client, coordinates, maxRequests)
		if retry && mavenRetryFits(ctx, maxRequests) {
			timer := time.NewTimer(mavenRetryDelay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-timer.C:
			}
			text, _, err = fetchMavenPOM(ctx, client, coordinates, maxRequests)
		}
		if err != nil {
			var throttle *mavenThrottle
			if errors.As(err, &throttle) {
				cooldown = *throttle
			}
			var outage mavenServiceUnavailable
			if errors.As(err, &outage) {
				unavailable = outage
			}
			return "", err
		}
		if _, ok := exactMavenProject(text, coordinates); !ok {
			return "", errors.New("requested coordinates did not match Maven metadata")
		}
		if len(cache) >= maxCachedMavenPOMs {
			var oldest mavenCoordinates
			var expires time.Time
			for key, entry := range cache {
				if expires.IsZero() || entry.expires.Before(expires) {
					oldest, expires = key, entry.expires
				}
			}
			delete(cache, oldest)
		}
		cache[coordinates] = cachedMavenPOM{text, time.Now().Add(mavenCacheLifetime)}
		return text, nil
	}
}

func mavenRetryFits(ctx context.Context, maxRequests int) bool {
	if budget := budgetFrom(ctx); budget != nil && budget.calls.Load() >= int64(maxRequests) {
		return false
	}
	deadline, hasDeadline := ctx.Deadline()
	return ctx.Err() == nil && (!hasDeadline || time.Until(deadline) > mavenRetryDelay)
}

func fetchMavenPOM(ctx context.Context, client *http.Client, coordinates mavenCoordinates, maxRequests int) (text string, retry bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	prefix := mavenCentralURL + strings.ReplaceAll(coordinates.GroupID, ".", "/")
	file := coordinates.ArtifactID + "-" + coordinates.Version + ".pom"
	req, err := http.NewRequestWithContext(baggage.ContextWithoutBaggage(ctx), http.MethodGet, prefix+"/"+coordinates.ArtifactID+"/"+coordinates.Version+"/"+file, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", "TruvaG3-"+serviceName)
	if budget := budgetFrom(ctx); budget != nil && budget.calls.Add(1) > int64(maxRequests) {
		return "", false, errUpstreamBudget
	}
	defer upstreamClock(ctx)()
	resp, err := client.Do(req)
	if err != nil {
		return "", ctx.Err() == nil, mavenMetadataUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		throttle := mavenRetryTime(time.Now(), resp.Header.Get("Retry-After"))
		return "", false, &throttle
	case resp.StatusCode == http.StatusNotFound:
		return "", false, mavenMetadataMissing
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= http.StatusInternalServerError:
		hint := resp.Header.Get("Retry-After")
		if resp.StatusCode == http.StatusServiceUnavailable {
			now := time.Now()
			wait := mavenRetryTime(now, hint)
			if wait.source == "upstream" && now.Before(wait.until) {
				return "", false, mavenServiceUnavailable{retryAt: wait.until}
			}
		}
		return "", hint == "", mavenMetadataUnavailable
	case resp.StatusCode != http.StatusOK:
		return "", false, mavenMetadataUnresolved
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMavenPOMBytes+1))
	if err != nil {
		return "", ctx.Err() == nil, mavenMetadataUnavailable
	}
	if len(body) > maxMavenPOMBytes {
		return "", false, mavenMetadataUnresolved
	}
	return string(body), false, nil
}
