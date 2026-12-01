package main

import "github.com/truvaagents/truva-g3/telemetry"

func init() {
	// Register domain metrics before bootstrap initializes telemetry. The
	// shared ToolCall and HTTP instruments own request counts and latency.
	telemetry.DeclareMetrics(serviceName, telemetry.ModuleConfig{Metrics: []telemetry.MetricDefinition{
		{Name: "advisory.errors.total", Type: "counter", Labels: []string{"capability", "code"}},
		{Name: "advisory.checks.total", Type: "counter", Labels: []string{"ecosystem", "complete"}},
		{Name: "advisory.findings.total", Type: "counter", Labels: []string{"ecosystem", "severity"}},
		{Name: "advisory.skipped_components.total", Type: "counter", Labels: []string{"ecosystem", "reason"}},
		{Name: "advisory.check.components", Type: "histogram", Labels: []string{"ecosystem"}},
		{Name: "advisory.check.findings", Type: "histogram", Labels: []string{"ecosystem"}},
		{Name: "advisory.api.errors.total", Type: "counter", Labels: []string{"api", "endpoint", "error_type"}},
	}})
}
