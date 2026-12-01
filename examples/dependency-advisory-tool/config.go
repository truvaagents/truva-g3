package main

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/module"
)

const serviceName = "dependency-advisory-tool"

// osvBatchQueryCap is the upstream hard limit observed on POST /v1/querybatch:
// 1000 queries succeed, 1001 return HTTP 400 "too many queries". Larger checks
// are split into groups of this size.
const osvBatchQueryCap = 1000

type limits struct {
	RequestBytes          int
	ManifestBytes         int
	Components            int
	AdvisoryDetails       int
	DetailConcurrency     int
	Findings              int
	UpstreamRequests      int
	UpstreamResponseBytes int
	DetailTextBytes       int
	UpstreamTimeout       time.Duration
	OperationTimeout      time.Duration
}

type toolConfig struct {
	Port       int
	OSVBaseURL string
	// PrivatePrefixes are Go module path prefixes; PrivatePackages are name
	// prefixes per other ecosystem. Neither is ever sent to the source.
	PrivatePrefixes []string
	PrivatePackages []privatePrefix
	Limits          limits
}

// defaultLimits are sized for real lockfiles: a JavaScript project commonly
// locks more than a thousand packages in a file of several hundred kilobytes.
func defaultLimits() limits {
	return limits{
		RequestBytes:          6 << 20,
		ManifestBytes:         4 << 20,
		Components:            5000,
		AdvisoryDetails:       300,
		DetailConcurrency:     8,
		Findings:              50,
		UpstreamRequests:      400,
		UpstreamResponseBytes: 8 << 20,
		DetailTextBytes:       8 << 10,
		UpstreamTimeout:       15 * time.Second,
		OperationTimeout:      60 * time.Second,
	}
}

// loadConfig resolves typed settings. An absent optional setting keeps its
// default; a malformed, nonpositive or contradictory explicit value fails startup.
func loadConfig(lookup func(string) (string, bool)) (toolConfig, error) {
	c := toolConfig{Port: 8405, OSVBaseURL: "https://api.osv.dev", Limits: defaultLimits()}
	if lookup == nil {
		return c, fmt.Errorf("environment lookup is required")
	}
	for suffix, dst := range map[string]*int{
		"MAX_REQUEST_BYTES":           &c.Limits.RequestBytes,
		"MAX_MANIFEST_BYTES":          &c.Limits.ManifestBytes,
		"MAX_COMPONENTS":              &c.Limits.Components,
		"MAX_ADVISORY_DETAILS":        &c.Limits.AdvisoryDetails,
		"DETAIL_CONCURRENCY":          &c.Limits.DetailConcurrency,
		"MAX_FINDINGS":                &c.Limits.Findings,
		"MAX_UPSTREAM_REQUESTS":       &c.Limits.UpstreamRequests,
		"MAX_UPSTREAM_RESPONSE_BYTES": &c.Limits.UpstreamResponseBytes,
		"MAX_DETAIL_TEXT_BYTES":       &c.Limits.DetailTextBytes,
	} {
		key := "ADVISORY_TOOL_" + suffix
		if value, ok := lookup(key); ok {
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 || n == math.MaxInt {
				return c, fmt.Errorf("%s must be a positive bounded integer", key)
			}
			*dst = n
		}
	}
	for suffix, dst := range map[string]*time.Duration{
		"UPSTREAM_TIMEOUT":  &c.Limits.UpstreamTimeout,
		"OPERATION_TIMEOUT": &c.Limits.OperationTimeout,
	} {
		key := "ADVISORY_TOOL_" + suffix
		if value, ok := lookup(key); ok {
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return c, fmt.Errorf("%s must be a positive Go duration", key)
			}
			*dst = d
		}
	}
	// Components are queried in groups of the upstream batch limit, one
	// upstream call per group at least.
	if groups := (c.Limits.Components + osvBatchQueryCap - 1) / osvBatchQueryCap; groups > c.Limits.UpstreamRequests {
		return c, fmt.Errorf("ADVISORY_TOOL_MAX_COMPONENTS needs %d upstream calls; ADVISORY_TOOL_MAX_UPSTREAM_REQUESTS allows %d", groups, c.Limits.UpstreamRequests)
	}
	if c.Limits.ManifestBytes > c.Limits.RequestBytes {
		return c, fmt.Errorf("ADVISORY_TOOL_MAX_MANIFEST_BYTES must not exceed ADVISORY_TOOL_MAX_REQUEST_BYTES")
	}
	if c.Limits.UpstreamTimeout > c.Limits.OperationTimeout {
		return c, fmt.Errorf("ADVISORY_TOOL_UPSTREAM_TIMEOUT must not exceed ADVISORY_TOOL_OPERATION_TIMEOUT")
	}
	if value, ok := lookup("ADVISORY_TOOL_OSV_BASE_URL"); ok {
		base, err := validateBaseURL(value)
		if err != nil {
			return c, err
		}
		c.OSVBaseURL = base
	}
	// An empty prefix list is the documented default, so an empty value is valid here.
	if value, ok := lookup("ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES"); ok && strings.TrimSpace(value) != "" {
		prefixes, err := parsePrivatePrefixes(value)
		if err != nil {
			return c, err
		}
		c.PrivatePrefixes = prefixes
	}
	if value, ok := lookup("ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES"); ok && strings.TrimSpace(value) != "" {
		prefixes, err := parsePrivatePackagePrefixes(value)
		if err != nil {
			return c, err
		}
		c.PrivatePackages = prefixes
	}
	if value, ok := lookup("PORT"); ok && value != "" {
		p, err := strconv.Atoi(value)
		if err != nil || p < 1 || p > 65535 {
			return c, fmt.Errorf("PORT must be between 1 and 65535")
		}
		c.Port = p
	}
	return c, nil
}

// validateBaseURL accepts only an operator-supplied HTTPS origin. The upstream
// host is never a request field.
func validateBaseURL(value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || strings.Trim(parsed.Path, "/") != "" {
		return "", fmt.Errorf("ADVISORY_TOOL_OSV_BASE_URL must be an https origin without path, query, fragment or credentials")
	}
	return "https://" + parsed.Host, nil
}

func parsePrivatePrefixes(value string) ([]string, error) {
	var prefixes []string
	seen := map[string]bool{}
	for _, raw := range strings.Split(value, ",") {
		prefix := strings.TrimSuffix(strings.TrimSpace(raw), "/")
		if prefix == "" {
			return nil, fmt.Errorf("ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES must not contain empty entries")
		}
		if err := module.CheckImportPath(prefix); err != nil {
			return nil, fmt.Errorf("ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES entries must be module path prefixes")
		}
		if !seen[prefix] {
			seen[prefix] = true
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes, nil
}

// isPrivateModule reports whether a module path equals a configured prefix or
// lies below it on a path-component boundary.
func isPrivateModule(path string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}
