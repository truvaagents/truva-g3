package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/telemetry"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestChatMetricsExportTypesValuesAndBoundedLabels(t *testing.T) {
	const child = "TRUVAG3_CHAT_METRICS_TEST_CHILD"
	if os.Getenv(child) != "true" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestChatMetricsExportTypesValuesAndBoundedLabels$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"=true")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("export fixture: %v\n%s", err, out)
		}
		return
	}
	var mu sync.Mutex
	metrics := map[string]*metricspb.Metric{}
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/metrics" {
			var req collectormetrics.ExportMetricsServiceRequest
			if err := proto.Unmarshal(raw, &req); err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, resource := range req.ResourceMetrics {
				for _, scope := range resource.ScopeMetrics {
					for _, metric := range scope.Metrics {
						metrics[metric.Name] = metric
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collector.Close()
	cfg := telemetry.UseProfile(telemetry.ProfileDevelopment)
	cfg.ServiceName = "devops-chat-agent"
	cfg.Endpoint = collector.URL
	if err := telemetry.Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	for _, handler := range []http.Handler{
		http.HandlerFunc((&DevOpsChatAgent{}).handleQuery),
		&SSEHandler{},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodOptions, "/", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("preflight status = %d", response.Code)
		}
	}
	for _, outcome := range []string{"success", "success", "failure", "cancelled"} {
		recordChatOutcome(time.Now().Add(-10*time.Millisecond), "chat_stream", outcome)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := telemetry.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	counter, histogram := metrics["chat.requests.total"], metrics["chat.request.duration_ms"]
	if counter == nil || counter.GetSum() == nil || !counter.GetSum().IsMonotonic {
		t.Fatalf("counter export: %v", counter)
	}
	var count int64
	for _, point := range counter.GetSum().DataPoints {
		count += point.GetAsInt()
		for _, attr := range point.Attributes {
			if attr.Key != "operation" && attr.Key != "status" {
				t.Errorf("unexpected label: %s", attr.Key)
			}
		}
	}
	if count != 4 {
		t.Fatalf("counter delta: %d", count)
	}
	if histogram == nil || histogram.GetHistogram() == nil {
		t.Fatalf("histogram export: %v", histogram)
	}
	var observations uint64
	for _, point := range histogram.GetHistogram().DataPoints {
		// Initialization emits an unlabelled zero observation when declaring instruments.
		if len(point.Attributes) == 0 {
			continue
		}
		observations += point.Count
	}
	if observations != 4 {
		t.Fatalf("duration observations: %d", observations)
	}
}
