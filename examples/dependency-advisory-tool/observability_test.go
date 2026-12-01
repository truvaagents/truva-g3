package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/telemetry"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestAdvisoryTelemetryBounds(t *testing.T) {
	// The telemetry registry is process-wide; isolate this export fixture.
	const child = "TRUVAG3_ADVISORY_TELEMETRY_TEST_CHILD"
	if os.Getenv(child) != "true" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAdvisoryTelemetryBounds$")
		cmd.Env = append(os.Environ(), child+"=true")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("telemetry fixture: %v\n%s", err, output)
		}
		return
	}

	var exportedChecks atomic.Pointer[metricspb.Metric]
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		if r.URL.Path != "/v1/metrics" {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var export collectormetrics.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &export); err != nil {
			t.Error(err)
			return
		}
		if metric := findMetric(&export, "advisory.checks.total"); metric != nil {
			exportedChecks.Store(metric)
		}
	}))
	t.Cleanup(collector.Close)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Baggage") != "" {
			t.Error("internal baggage crossed the OSV boundary")
		}
		if parent := r.Header.Get("Traceparent"); !strings.HasPrefix(parent, "00-1234567890abcdef1234567890abcdef-") {
			t.Errorf("upstream request lost trace parentage: %q", parent)
		}
		_, _ = io.WriteString(w, `{"results":[{}]}`)
	}))
	t.Cleanup(upstream.Close)

	config := telemetry.UseProfile(telemetry.ProfileDevelopment)
	config.ServiceName, config.Endpoint = serviceName, collector.URL
	if err := telemetry.Initialize(config); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})

	tool := newTestTool(t, &fakeSource{Server: upstream}, nil)
	const capability = "check_package_advisories"
	handler := telemetry.TracingMiddleware(serviceName)(serveCapability(tool, capability, tool.checkPackages))
	request := httptest.NewRequest(http.MethodPost, "/api/capabilities/"+capability,
		strings.NewReader(`{"ecosystem":"Go","packages":[{"name":"example.com/module","version":"v1.0.0"}]}`))
	request.Header.Set("Traceparent", "00-1234567890abcdef1234567890abcdef-1234567890abcdef-01")
	request.Header.Set("Baggage", "agent_name=unexpected-caller,ecosystem=arbitrary,custom_tag=private-value")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("advisory check failed: HTTP %d %s", response.Code, response.Body.String())
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := telemetry.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	sum := exportedChecks.Load().GetSum()
	if sum == nil || !sum.IsMonotonic {
		t.Fatal("advisory check count was not exported as a counter")
	}
	var checks int64
	for _, point := range sum.DataPoints {
		if point.GetAsInt() == 0 {
			continue // Instrument declaration may register an unlabelled zero.
		}
		labels := map[string]string{}
		for _, attr := range point.Attributes {
			labels[attr.Key] = attr.Value.GetStringValue()
		}
		if len(labels) != 2 || labels["ecosystem"] != "Go" || labels["complete"] != "true" {
			t.Errorf("unexpected advisory check labels: %v", labels)
		}
		checks += point.GetAsInt()
	}
	if checks != 1 {
		t.Fatalf("recorded %d advisory checks, want 1", checks)
	}
}

func findMetric(export *collectormetrics.ExportMetricsServiceRequest, name string) *metricspb.Metric {
	for _, resource := range export.ResourceMetrics {
		for _, scope := range resource.ScopeMetrics {
			for _, metric := range scope.Metrics {
				if metric.Name == name {
					return metric
				}
			}
		}
	}
	return nil
}
