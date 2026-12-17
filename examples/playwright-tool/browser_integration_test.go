//go:build playwright

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

// Run in the example runtime image. All page traffic stays on loopback.
func TestBrowserHandlersOffline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<title>Fixture</title><main class="page" data-value="a=b">Ready</main><input id="q"><input type="checkbox" id="box"><select><option value="1">One</option></select><button>Go</button>`)
	}))
	defer server.Close()
	browser := NewBrowserClient()
	browser.workDir = t.TempDir()
	if err := browser.checkRuntime(t.Context()); err != nil {
		t.Fatal(err)
	}
	tool := &PlaywrightTool{BaseTool: core.NewTool("fixture"), browser: browser}
	call := func(t *testing.T, handler http.HandlerFunc, request, result any) {
		t.Helper()
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest("POST", "/", bytes.NewReader(raw)))
		var envelope struct {
			Success bool
			Data    json.RawMessage
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &envelope) != nil || !envelope.Success {
			t.Fatalf("HTTP %d: %.400s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(envelope.Data, result); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("explore", func(t *testing.T) {
		var page PageAnalysis
		wait := false
		call(t, tool.handleExplorePage, ExplorePageRequest{URL: server.URL, WaitForSPA: &wait}, &page)
		if page.Title != "Fixture" {
			t.Fatalf("unexpected title %q", page.Title)
		}
	})
	t.Run("extract", func(t *testing.T) {
		var page StealthBrowserResponse
		call(t, tool.handleStealthBrowser, StealthBrowserRequest{URL: server.URL, WaitFor: "main", ExtractContent: "both", Screenshot: true, JavaScript: `return await Promise.resolve(document.title + " 'ok'");`}, &page)
		if page.JSResult != "Fixture 'ok'" || !strings.Contains(page.TextContent, "Ready") || page.HTMLContent == "" || page.ScreenshotBase64 == "" {
			t.Fatalf("unexpected extraction: %q, %q", page.JSResult, page.TextContent)
		}
	})
	t.Run("actions", func(t *testing.T) {
		var result BrowserTestResponse
		actions := []BrowserAction{
			{Action: "fill", Selector: "#q", Value: "O'Reilly \"quoted\""},
			{Action: "press", Selector: "#q", Value: "Tab"},
			{Action: "hover", Selector: "button"}, {Action: "click", Selector: "button"},
			{Action: "select", Selector: "select", Value: "1"}, {Action: "check", Selector: "#box"}, {Action: "uncheck", Selector: "#box"},
			{Action: "navigate", Value: server.URL + "/next"}, {Action: "wait_for_url", Value: "**/next"},
			{Action: "wait_for_network_idle"}, {Action: "wait_for_selector", Selector: "main"},
			{Action: "assert", Assertion: "visible", Selector: "main"}, {Action: "assert", Assertion: "hidden", Selector: ".missing"},
			{Action: "assert", Assertion: "text_contains", Selector: "main", Expected: "ead"}, {Action: "assert", Assertion: "text_equals", Selector: "main", Expected: "Ready"},
			{Action: "assert", Assertion: "url_equals", Expected: server.URL + "/next"}, {Action: "assert", Assertion: "url_contains", Expected: "next"},
			{Action: "assert", Assertion: "count_equals", Selector: "input", Expected: "2"}, {Action: "assert", Assertion: "has_attribute", Selector: "main", Expected: "data-value=a=b"},
			{Action: "assert", Assertion: "has_class", Selector: "main", Expected: "page"},
			{Action: "screenshot"}, {Action: "assert", Assertion: "unknown"}, {Action: "unknown"},
		}
		call(t, tool.handleBrowserTest, BrowserTestRequest{URL: server.URL, Actions: actions}, &result)
		if result.Passed || result.PassedSteps != len(actions)-2 || result.FailedSteps != 2 || len(result.Screenshots) != 1 || len(result.Steps) != len(actions) {
			t.Fatalf("unexpected step results: %+v", result.Steps)
		}
	})
	t.Run("suite", func(t *testing.T) {
		var result TestRunResult
		call(t, tool.handleRunTests, RunTestsRequest{TargetURL: server.URL, ScriptName: "title", Script: `import {test,expect} from '@playwright/test';
 test("fixture",async({page})=>{await page.goto("/"); await expect(page).toHaveTitle("Fixture")});`}, &result)
		if result.Summary.Passed != 1 {
			t.Fatalf("unexpected suite results: %+v", result.Results)
		}
	})
}
