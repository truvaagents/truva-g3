package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// BrowserClient manages Playwright browser execution via Node.js scripts.
// Fixed entry points read JSON requests and return JSON on stdout.
type BrowserClient struct {
	workDir   string // /tmp/playwright-runs
	scriptDir string // /app/scripts
}

// NewBrowserClient creates a new browser client
func NewBrowserClient() *BrowserClient {
	workDir := "/tmp/playwright-runs"

	scriptDir := os.Getenv("PLAYWRIGHT_SCRIPT_DIR")
	if scriptDir == "" {
		scriptDir = "/app/scripts"
	}

	return &BrowserClient{
		workDir:   workDir,
		scriptDir: scriptDir,
	}
}

// checkRuntime checks the image's browser installation without starting a browser.
func (c *BrowserClient) checkRuntime(ctx context.Context) error {
	if err := os.MkdirAll(c.workDir, 0700); err != nil {
		return err
	}
	for _, name := range []string{"explore.js", "browser.js"} {
		info, err := os.Stat(filepath.Join(c.scriptDir, name))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid browser script %s", name)
		}
	}
	return exec.CommandContext(ctx, "node", "-e",
		"require('fs').accessSync(require('playwright').chromium.executablePath(), require('fs').constants.X_OK)").Run()
}

// ExplorePage runs the explore.js Node.js script against a URL and returns structured page analysis
func (c *BrowserClient) ExplorePage(ctx context.Context, req ExplorePageRequest) (*PageAnalysis, error) {
	spaTimeout := req.SPATimeoutMs
	if spaTimeout <= 0 {
		spaTimeout = 15000
	}
	req.SPATimeoutMs = spaTimeout
	// Execute with timeout buffer (exploration timeout + 30s for Chromium startup/shutdown)
	execTimeout := time.Duration(spaTimeout+30000) * time.Millisecond
	if req.Depth > 1 {
		// More time for deeper crawls
		execTimeout = time.Duration(spaTimeout+60000*int(req.Depth)) * time.Millisecond
	}
	execCtx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, "node", "./explore.js", "--stdin")
	cmd.Dir = c.scriptDir
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	startTime := time.Now()
	err = cmd.Run()
	duration := time.Since(startTime)

	if err != nil {
		errMsg := stderr.String()
		if execCtx.Err() == context.DeadlineExceeded {
			errMsg = fmt.Sprintf("Page exploration timed out after %dms", execTimeout.Milliseconds())
		}
		if errMsg == "" {
			errMsg = err.Error()
		}
		return nil, fmt.Errorf("explore_page failed: %s", errMsg)
	}

	var result PageAnalysis
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		return nil, fmt.Errorf("failed to parse explore output: %w (stdout length: %d)", err, stdout.Len())
	}

	result.DurationMs = duration.Milliseconds()
	return &result, nil
}

var errInvalidScriptName = errors.New("script name must be a single filename without a directory")

func scriptBase(name string) (string, error) {
	if name == "" {
		return "test-" + uuid.New().String()[:6], nil
	}
	name = strings.TrimSuffix(strings.TrimSuffix(name, ".spec.ts"), ".ts")
	if !filepath.IsLocal(name) || strings.ContainsAny(name, "/\\\x00") || name == "." || strings.TrimSpace(name) == "" {
		return "", errInvalidScriptName
	}
	return name, nil
}

// RunTests owns the private directory until it returns a result for upload.
func (c *BrowserClient) RunTests(ctx context.Context, req RunTestsRequest) (run *TestRunResult, runError error) {
	scriptName, err := scriptBase(req.ScriptName)
	if err != nil {
		return nil, err
	}
	runID := "run-" + uuid.New().String()[:8]
	runDir, err := os.MkdirTemp(c.workDir, "run-")
	if err != nil {
		return nil, fmt.Errorf("create run directory: %w", err)
	}
	defer func() {
		if run == nil {
			if err := os.RemoveAll(runDir); err != nil {
				runError = errors.Join(runError, errors.New("failed to clean up test directory"))
			}
		}
	}()
	// Write the test script
	scriptFile := filepath.Join(runDir, scriptName+".spec.ts")
	if err := os.WriteFile(scriptFile, []byte(req.Script), 0600); err != nil {
		return nil, fmt.Errorf("failed to write test script: %w", err)
	}

	// Set timeout
	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 60000
	}
	if timeoutMs > 300000 {
		timeoutMs = 300000
	}

	// Set viewport
	viewportWidth := 1280
	viewportHeight := 720
	if req.Viewport != nil {
		if req.Viewport.Width > 0 {
			viewportWidth = req.Viewport.Width
		}
		if req.Viewport.Height > 0 {
			viewportHeight = req.Viewport.Height
		}
	}

	// Write playwright.config.ts
	configContent := buildPlaywrightConfig(req.TargetURL, timeoutMs, viewportWidth, viewportHeight)
	configFile := filepath.Join(runDir, "playwright.config.ts")
	if err := os.WriteFile(configFile, []byte(configContent), 0600); err != nil {
		return nil, fmt.Errorf("failed to write playwright config: %w", err)
	}

	// Execute Playwright tests
	execTimeout := time.Duration(timeoutMs+30000) * time.Millisecond
	execCtx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, "npx", "playwright", "test",
		"--config", "playwright.config.ts",
		"--reporter", "json",
	)
	cmd.Dir = runDir
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	startTime := time.Now()
	// Assertion failures also exit nonzero. Use the reporter to distinguish
	// those failures from a launch error or an unusable report.
	runErr := cmd.Run()
	duration := time.Since(startTime)
	result, err := parsePlaywrightJSON(stdout.Bytes(), runID, req.TargetURL, scriptName)
	// A nonzero exit needs an actual failing test to explain it.
	if err == nil && runErr != nil && result.Summary.Failed == 0 {
		err = errInvalidReport
	}
	if err != nil || execCtx.Err() != nil {
		if execCtx.Err() != nil {
			return nil, execCtx.Err()
		}
		if runErr != nil && !errors.Is(err, errNoTests) {
			return nil, fmt.Errorf("%w: %v", errInvalidReport, runErr)
		}
		return nil, err
	}

	result.Summary.DurationMs = duration.Milliseconds()

	// Collect local artifact paths for S3 upload
	result.artifactDir = runDir

	return result, nil
}

// buildPlaywrightConfig generates a playwright.config.ts for test execution
func buildPlaywrightConfig(baseURL string, timeoutMs, viewportWidth, viewportHeight int) string {
	return fmt.Sprintf(`import { defineConfig } from '@playwright/test';

export default defineConfig({
  timeout: %d,
  retries: 0,
  use: {
    baseURL: '%s',
    viewport: { width: %d, height: %d },
    screenshot: 'on',
    trace: 'on-first-retry',
    actionTimeout: 10000,
    navigationTimeout: 15000,
  },
  reporter: [['json', { outputFile: 'results.json' }]],
});
`, timeoutMs, escapeJS(baseURL), viewportWidth, viewportHeight)
}

// playwrightSuite is a recursive structure matching Playwright's JSON reporter output.
// Playwright nests suites when test.describe() is used, so we must walk the tree.
type playwrightSuite struct {
	Title  string            `json:"title"`
	Suites []playwrightSuite `json:"suites"` // nested describe() blocks
	Specs  []struct {
		Title string `json:"title"`
		Tests []struct {
			Status  string `json:"status"` // expected, unexpected, flaky, skipped
			Results []struct {
				Status   string  `json:"status"`
				Duration float64 `json:"duration"` // Playwright emits float ms
				Errors   []struct {
					Message string `json:"message"`
				} `json:"errors"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
				Attachments []struct {
					Name string `json:"name"`
					Path string `json:"path"`
				} `json:"attachments"`
			} `json:"results"`
		} `json:"tests"`
	} `json:"specs"`
}

var (
	errNoTests       = errors.New("no test cases in the Playwright report")
	errInvalidReport = errors.New("missing or invalid Playwright report")
)

// parsePlaywrightJSON parses Playwright's JSON reporter output into our result type.
// Handles recursive suite nesting (test.describe blocks) and float duration values.
func parsePlaywrightJSON(data []byte, runID, targetURL, scriptName string) (*TestRunResult, error) {
	if len(data) == 0 {
		return nil, errInvalidReport
	}

	var report struct {
		Suites []playwrightSuite `json:"suites"`
		Stats  struct {
			Duration float64 `json:"duration"` // float in Playwright JSON
		} `json:"stats"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidReport, err)
	}

	result := &TestRunResult{
		RunID:      runID,
		TargetURL:  targetURL,
		ScriptName: scriptName,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}

	// Recursively walk all suites to collect test results
	var walkSuites func(suites []playwrightSuite)
	walkSuites = func(suites []playwrightSuite) {
		for _, suite := range suites {
			// Process specs at this level
			for _, spec := range suite.Specs {
				for _, test := range spec.Tests {
					// Get duration from the first result entry
					var durationMs int64
					if len(test.Results) > 0 {
						durationMs = int64(test.Results[0].Duration)
					}

					tc := TestCaseResult{
						Test:       spec.Title,
						DurationMs: durationMs,
					}

					switch test.Status {
					case "expected":
						tc.Status = "passed"
						result.Summary.Passed++
					case "unexpected", "flaky":
						tc.Status = "failed"
						result.Summary.Failed++
						// Extract error message from results (try errors array first, then error field)
						if len(test.Results) > 0 {
							r := test.Results[0]
							if len(r.Errors) > 0 {
								tc.Error = r.Errors[0].Message
							} else if r.Error != nil {
								tc.Error = r.Error.Message
							}
						}
					case "skipped":
						tc.Status = "skipped"
						result.Summary.Skipped++
					default:
						tc.Status = test.Status
					}

					result.Summary.Total++
					result.Results = append(result.Results, tc)
				}
			}

			// Recurse into nested suites (test.describe blocks)
			if len(suite.Suites) > 0 {
				walkSuites(suite.Suites)
			}
		}
	}

	walkSuites(report.Suites)

	if result.Summary.Total == 0 {
		if len(report.Errors) > 0 {
			return nil, fmt.Errorf("%w: %s", errNoTests, truncate(report.Errors[0].Message, 500))
		}
		return nil, errNoTests
	}
	// Worker and global teardown errors are outside individual test results.
	if len(report.Errors) > 0 {
		return nil, fmt.Errorf("%w: runner reported errors", errInvalidReport)
	}
	return result, nil
}

// escapeJS escapes a string for safe embedding in JavaScript
func escapeJS(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\r`)
	return s
}

// truncate truncates a string to maxLen characters
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
