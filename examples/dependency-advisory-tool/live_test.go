package main

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
)

// TestLiveAdvisorySource exercises the real advisory source. It is opt-in
// (ADVISORY_TOOL_LIVE_TEST=1) because it needs outbound network access and its
// upstream data changes over time; assertions are limited to advisories that
// were captured when this tool's contract was written.
func TestLiveAdvisorySource(t *testing.T) {
	if os.Getenv("ADVISORY_TOOL_LIVE_TEST") != "1" {
		t.Skip("set ADVISORY_TOOL_LIVE_TEST=1 to call the real advisory source")
	}
	config, err := loadConfig(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	client := newOSVClient(config)
	defer client.Close()
	tool := newAdvisoryTool(config, client)

	status, out := call(t, tool, "check_manifest_advisories", manifestBody(t, vulnerableGoMod, ""))
	if status != http.StatusOK {
		t.Fatalf("status %d: %+v", status, out.Error)
	}
	var result manifestResult
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Complete || result.ComponentsChecked != 3 {
		t.Errorf("complete %v, checked %d, limitations %v", result.Complete, result.ComponentsChecked, result.Limitations)
	}
	fixed := map[string]string{}
	for _, f := range result.Findings {
		for _, id := range f.AdvisoryIDs {
			fixed[id] = f.FixedVersion
		}
		t.Logf("%s %s: %v %v fixed=%s severity=%q packages=%v", f.Component, f.Version, f.AdvisoryIDs, f.CVEIDs, f.FixedVersion, f.Severity, f.AffectedPackages)
	}
	for id, want := range map[string]string{"GO-2026-6860": "v0.62.0", "GO-2026-6866": "v0.62.0", "GO-2026-6809": "1.27.3"} {
		if got, ok := fixed[id]; !ok || got != want {
			t.Errorf("%s: fixed version %q (found %v); want %q", id, got, ok, want)
		}
	}

	status, out = call(t, tool, "get_advisory", `{"advisory_id":"GO-2026-6860"}`)
	if status != http.StatusOK {
		t.Fatalf("get_advisory status %d: %+v", status, out.Error)
	}
	status, out = call(t, tool, "get_advisory", `{"advisory_id":"GO-0000-0000"}`)
	if status != http.StatusNotFound || out.Error == nil || out.Error.Code != "ADVISORY_NOT_FOUND" {
		t.Errorf("unknown advisory: status %d, error %+v", status, out.Error)
	}
}
