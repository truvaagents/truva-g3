package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

func TestRunFileBoundaries(t *testing.T) {
	dir := t.TempDir()
	tool := &PlaywrightTool{BaseTool: core.NewTool("fixture"), browser: &BrowserClient{workDir: dir}}
	for _, name := range []string{"../other", "nested/script", "..", `nested\script`, "/absolute", ".spec.ts", "invalid\x00name"} {
		payload, err := json.Marshal(RunTestsRequest{TargetURL: "https://fixture.invalid", Script: "fixture", ScriptName: name})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		tool.handleRunTests(rec, httptest.NewRequest("POST", "/run_tests", strings.NewReader(string(payload))))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_SCRIPT_NAME") {
			t.Fatalf("invalid name %q: %d", name, rec.Code)
		}
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "npx"), []byte(`#!/bin/sh
printf '%s' '{"suites":[{"specs":[{"title":"fixture","tests":[{"status":"unexpected"}]}]}]}'
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	result, err := tool.browser.RunTests(t.Context(), RunTestsRequest{ScriptName: "fixture.spec.ts", Script: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary.Failed != 1 || result.ScriptName != "fixture" {
		t.Fatalf("lost assertion: %+v", result)
	}
	for path, mode := range map[string]os.FileMode{"": 0700, "fixture.spec.ts": 0600, "playwright.config.ts": 0600} {
		info, err := os.Stat(filepath.Join(result.artifactDir, path))
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("unexpected permissions for %s: %v %v", path, info, err)
		}
	}
}

func TestArtifactUploadsStayInRun(t *testing.T) {
	var uploads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/fixtures/run/nested/page.png" {
			t.Errorf("unexpected upload: %s %s", r.Method, r.URL.Path)
		}
		uploads.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client, err := NewS3Client(server.URL, "fixtures", "test", "test", "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nested", "page.png"), []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "unrelated")
	if err := os.WriteFile(outside, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	artifacts, err := client.UploadDirectory(t.Context(), "run", dir)
	if err != nil || len(artifacts) != 1 || artifacts[0].S3Key != "run/nested/page.png" || uploads.Load() != 1 {
		t.Fatalf("uploads=%d artifacts=%v err=%v", uploads.Load(), artifacts, err)
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := client.UploadDirectory(t.Context(), "run", link); err == nil {
		t.Fatal("accepted symlink as run directory")
	}
	signed, err := client.GeneratePresignedURL(t.Context(), artifacts[0].S3Key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(signed)
	if err != nil || parsed.Scheme+"://"+parsed.Host != server.URL || parsed.Path != "/fixtures/run/nested/page.png" || parsed.Query().Get("X-Amz-Signature") == "" {
		t.Fatal("unexpected presigned endpoint or path")
	}
}

type lostResponse struct {
	*httptest.ResponseRecorder
	writes int
}

func (w *lostResponse) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}
func TestResponseWriteFailure(t *testing.T) {
	tool := &PlaywrightTool{BaseTool: core.NewTool("fixture")}
	w := &lostResponse{ResponseRecorder: httptest.NewRecorder()}
	if tool.writeResponse(t.Context(), "request", w, http.StatusOK, core.ToolResponse{Success: true}) || w.writes != 1 {
		t.Fatal("unexpected delivery or repeated response")
	}
}

func TestInvalidWorkDirectoryPreventsReadiness(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	client := BrowserClient{workDir: file}
	var pathErr *os.PathError
	if err := client.checkRuntime(t.Context()); !errors.As(err, &pathErr) || pathErr.Path != file {
		t.Fatalf("expected directory error, got %v", err)
	}
}
