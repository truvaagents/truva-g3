package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

func TestPrometheusQueryFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   string
		want   int
		retry  bool
	}{
		{422, "execution", 400, false}, {400, "bad_data", 400, false}, {422, "timeout", 502, true}, {429, "unavailable", 429, true}, {503, "timeout", 502, true},
	} {
		t.Run(fmt.Sprintf("%d-%s", tc.status, tc.kind), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"status":"error","errorType":"%s","error":"vector cannot contain metrics with the same labelset"}`, tc.kind)
			}))
			defer server.Close()
			tool := NewPrometheusTool()
			tool.Logger = &core.NoOpLogger{}
			tool.client = NewPrometheusClient(server.URL)
			for _, handler := range []http.HandlerFunc{tool.handleQueryMetrics, tool.handleQueryRange} {
				w := httptest.NewRecorder()
				handler(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"query":"up","start":"1","end":"2","step":"1s"}`)))
				var resp core.ToolResponse
				if w.Code != tc.want || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Success || resp.Error == nil || resp.Error.Retryable != tc.retry || !strings.Contains(resp.Error.Message, tc.kind) {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
			}
			if calls.Load() != 2 {
				t.Fatalf("expected one call per handler, got %d", calls.Load())
			}
		})
	}
}
