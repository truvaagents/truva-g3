package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

func TestKubectlArgumentForms(t *testing.T) {
	// Only a test executable can be resolved. Print arguments on separate lines.
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/kubectl", []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	tool := NewDevOpsTool()
	tool.Logger = &core.NoOpLogger{}
	for _, tc := range []struct {
		request string
		code    int
		output  string
	}{
		{`{"args":"get pods","namespace":"demo"}`, 200, "get\npods\n--namespace\ndemo\n"},
		{`{"argv":["get","pods","-o","jsonpath={range .items[*]}{.metadata.name}{end}"]}`, 200, "get\npods\n-o\njsonpath={range .items[*]}{.metadata.name}{end}\n"},
		{`{"argv":["get","pods","-n","demo","-o","go-template={{range .items}}{{.metadata.name}}{{end}}"],"namespace":"other"}`, 200, "get\npods\n-n\ndemo\n-o\ngo-template={{range .items}}{{.metadata.name}}{{end}}\n"},
		{`{"argv":["delete","pods"]}`, 403, ""},
		{`{"argv":["-n","demo","delete","pods"]}`, 403, ""},
		{`{"args":"get pods","argv":["get","nodes"]}`, 400, ""},
		{`{"argv":[]}`, 400, ""},
		{`{}`, 400, ""},
	} {
		w := httptest.NewRecorder()
		tool.handleKubectlCommand(w, httptest.NewRequest("POST", "/", strings.NewReader(tc.request)))
		var result struct{ Data KubectlResponse }
		if w.Code != tc.code || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Data.Stdout != tc.output {
			t.Errorf("%s: %d %s", tc.request, w.Code, w.Body.String())
		}
	}
}

func TestTypedReadsRejectInvalidArguments(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	tool := NewDevOpsTool()
	tool.Logger = &core.NoOpLogger{}
	for _, tc := range []struct {
		handler http.HandlerFunc
		body    string
	}{
		{tool.handleGetPods, `{"namespace":7}`},
		{tool.handleGetPods, `{}{}`},
		{tool.handleGetPods, `null`},
		{tool.handleGetPods, `{"namespce":"other"}`},
		{tool.handleGetPodLogs, `{"pod_name":"--help"}`},
		{tool.handleDescribeResource, `{"resource_type":"--filename","resource_name":"example"}`},
	} {
		w := httptest.NewRecorder()
		tc.handler(w, httptest.NewRequest("POST", "/", strings.NewReader(tc.body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s returned %d", tc.body, w.Code)
		}
	}
}
