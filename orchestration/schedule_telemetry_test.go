// Package orchestration — unit tests for schedule_telemetry.go.
//
// The Emit* helpers wrap the telemetry global singleton API, which is
// nil-safe (no-op when telemetry isn't initialized). These tests verify
// the helpers never panic under any input configuration and correctly
// derive their labels from the Schedule struct.

package orchestration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	collector "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestSchedulerPollExportsCounterAndCompatibilityHistogram(t *testing.T) {
	var mu sync.Mutex
	var exported *collector.ExportMetricsServiceRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics" {
			w.WriteHeader(http.StatusOK)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		request := new(collector.ExportMetricsServiceRequest)
		if err := proto.Unmarshal(body, request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		exported = request
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	previousTracer, previousMeter := otel.GetTracerProvider(), otel.GetMeterProvider()
	previousPropagation := otel.GetTextMapPropagator()
	previousRegistry := core.GetGlobalMetricsRegistry()
	require.Nil(t, telemetry.GetRegistry())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, telemetry.Shutdown(ctx))
		otel.SetTracerProvider(previousTracer)
		otel.SetMeterProvider(previousMeter)
		otel.SetTextMapPropagator(previousPropagation)
		core.SetMetricsRegistry(previousRegistry)
	})
	require.NoError(t, telemetry.Initialize(telemetry.Config{
		Enabled: true, ServiceName: "scheduler-metric-test", Endpoint: server.URL,
	}))

	for range 2 {
		for _, lock := range []*mockLock{
			{},
			{acquired: true},
			{acquireErr: errors.New("poll failure")},
		} {
			scheduler := newTestScheduler(t, newMockScheduleStore(), newSchedulerTestTaskStore(), &mockTaskDispatcher{}, lock)
			// A missing optional logger must leave failure tracing and metrics active.
			scheduler.deps.Logger = nil
			scheduler.tick(t.Context())
		}
	}
	provider, ok := otel.GetMeterProvider().(*sdkmetric.MeterProvider)
	require.True(t, ok)
	require.NoError(t, provider.ForceFlush(t.Context()))
	mu.Lock()
	request := exported
	mu.Unlock()
	require.NotNil(t, request)
	observed := map[string]*metrics.Metric{}
	for _, resource := range request.ResourceMetrics {
		for _, scope := range resource.ScopeMetrics {
			for _, metric := range scope.Metrics {
				observed[metric.Name] = metric
			}
		}
	}
	counter := observed["truvag3.scheduler.ticks.total"].GetSum()
	require.NotNil(t, counter, "scheduler polls must export a counter")
	require.True(t, counter.IsMonotonic)
	require.Equal(t, metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE, counter.AggregationTemporality)
	counts := map[string]int64{}
	for _, point := range counter.DataPoints {
		labels := map[string]string{}
		for _, label := range point.Attributes {
			labels[label.Key] = label.Value.GetStringValue()
		}
		require.Equal(t, telemetry.ModuleOrchestration, labels["module"])
		require.Len(t, labels, 2)
		counts[labels["outcome"]] = point.GetAsInt()
	}
	require.Equal(t, map[string]int64{"leader": 2, "standby": 2, "error": 2}, counts)
	legacy := observed["truvag3.scheduler.ticks"].GetHistogram()
	require.NotNil(t, legacy)
	require.Len(t, legacy.DataPoints, 3)
	for _, point := range legacy.DataPoints {
		require.EqualValues(t, 2, point.Count)
		require.Equal(t, float64(2), point.GetSum())
		require.Len(t, point.Attributes, 1)
		require.Equal(t, "outcome", point.Attributes[0].Key)
	}
	duration := observed["truvag3.scheduler.tick_duration_ms"].GetHistogram()
	require.NotNil(t, duration)
	require.Len(t, duration.DataPoints, 1)
	require.EqualValues(t, 2, duration.DataPoints[0].Count)
}

func TestEmitScheduleCreated_CronType_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitScheduleCreated(context.Background(), &core.Schedule{
			ID:          "sch-1",
			TargetAgent: "agent-a",
			CronExpr:    "*/5 * * * *",
		})
	})
}

func TestEmitScheduleCreated_OneShotType_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitScheduleCreated(context.Background(), &core.Schedule{
			ID:          "sch-1",
			TargetAgent: "agent-a",
			CronExpr:    "",
		})
	})
}

func TestEmitScheduleCreated_NilSchedule_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitScheduleCreated(context.Background(), nil)
	})
}

func TestEmitScheduleDeleted_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitScheduleDeleted(context.Background(), "sch-1")
	})
}

func TestEmitActiveSchedules_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitActiveSchedules(context.Background(), 42)
	})
}

func TestEmitSchedulerTick_LeaderOutcome_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitSchedulerTick(context.Background(), "leader", 123.45)
	})
}

func TestEmitSchedulerTick_StandbyOutcome_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitSchedulerTick(context.Background(), "standby", 1.2)
	})
}

func TestEmitSchedulerTick_ErrorOutcome_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitSchedulerTick(context.Background(), "error", 5.0)
	})
}

func TestEmitTaskPromoted_CronType_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitTaskPromoted(context.Background(), &core.Schedule{
			ID:          "sch-1",
			TargetAgent: "agent-a",
			CronExpr:    "0 9 * * *",
		})
	})
}

func TestEmitTaskPromoted_OneShotType_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitTaskPromoted(context.Background(), &core.Schedule{
			ID:          "sch-1",
			TargetAgent: "agent-a",
			CronExpr:    "",
		})
	})
}

func TestEmitTaskPromoted_NilSchedule_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitTaskPromoted(context.Background(), nil)
	})
}

func TestEmitTaskDeduplicated_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitTaskDeduplicated(context.Background(), "sch-dedup")
	})
}

func TestEmitMissedRunGap_SkipPolicy_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitMissedRunGap(context.Background(), 3*time.Minute, core.MissedRunSkip)
	})
}

func TestEmitMissedRunGap_CatchUpPolicy_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		EmitMissedRunGap(context.Background(), 15*time.Minute, core.MissedRunCatchUp)
	})
}
