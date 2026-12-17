package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

func TestPlaywrightRunEvidence(t *testing.T) {
	for _, report := range []string{`{"errors":[{"message":"SyntaxError"}],"suites":[]}`, `{"suites":[]}`} {
		if r, err := parsePlaywrightJSON([]byte(report), "id", "target", "script"); r != nil || !errors.Is(err, errNoTests) {
			t.Fatalf("empty suite produced a run: %+v %v", r, err)
		}
	}
	for _, report := range []string{"", "invalid"} {
		if r, err := parsePlaywrightJSON([]byte(report), "id", "target", "script"); r != nil || err == nil {
			t.Fatalf("invalid report produced a run: %+v %v", r, err)
		}
	}
	r, err := parsePlaywrightJSON([]byte(`{"suites":[{"specs":[{"title":"Checkout renders","tests":[{"status":"unexpected","results":[{"duration":190,"errors":[{"message":"Expected cart text missing"}]}]}]}]}]}`), "id", "target", "script")
	if err != nil || r.Summary.Failed != 1 || r.Summary.Total != 1 || r.Results[0].Test != "Checkout renders" {
		t.Fatalf("assertion failure lost: %+v %v", r, err)
	}
}

func TestUnusableReportStopsDependentWork(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "npx"), []byte("#!/bin/sh\nprintf '%s' \"$REPORT\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		report string
		status int
		code   string
	}{
		{`{"errors":[{"message":"SyntaxError"}],"suites":[]}`, 422, "NO_TESTS_RUN"},
		{"", 502, "RUN_UNCONFIRMED"},
		{`{"suites":[{"specs":[{"tests":[{"status":"expected"}]}]}]}`, 502, "RUN_UNCONFIRMED"},
		{`{"suites":[{"specs":[{"tests":[{"status":"unexpected"}]}]}],"errors":[{"message":"worker teardown failed"}]}`, 502, "RUN_UNCONFIRMED"},
		{`{"suites":[{"specs":[{"tests":[{"status":"expected"}]}]}],"errors":[{"message":"worker teardown failed"}]}`, 502, "RUN_UNCONFIRMED"},
	} {
		t.Setenv("REPORT", tc.report)
		dir := t.TempDir()
		tool := &PlaywrightTool{BaseTool: core.NewTool("fixture"), browser: &BrowserClient{workDir: dir}}
		req := httptest.NewRequest("POST", "/run_tests", strings.NewReader(`{"target_url":"https://fixture.invalid","script":"fixture"}`))
		rec := httptest.NewRecorder()
		tool.handleRunTests(rec, req)
		var response core.ToolResponse
		if rec.Code != tc.status || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.Success || response.Error == nil || response.Error.Code != tc.code || response.Error.Category == "" || response.Error.Retryable {
			t.Fatalf("HTTP %d %s", rec.Code, rec.Body)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) > 0 {
			t.Fatalf("temporary run directory leaked: %v %v", files, err)
		}
	}
}
