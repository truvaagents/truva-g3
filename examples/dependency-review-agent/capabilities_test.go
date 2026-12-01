package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestReviewDiscoveryAndRequestValidation(t *testing.T) {
	const common = "owner profile_id repo resume_id"
	tests := []struct {
		name, selectors, start, invalid string
	}{
		{reviewCapability, "pull_number head_sha merge_base_sha", `"pull_number":1`, `"pull_number":1,"path":"pom.xml"`},
		{manifestReviewCapability, "path branch source_commit_sha", `"path":"pom.xml"`, `"path":"pom.xml","pull_number":1`},
		{repositoryReviewCapability, "branch source_commit_sha", `"branch":"main"`, `"path":"pom.xml"`},
		{comparisonCapability, "head_sha merge_base_sha", `"head_sha":"` + strings.Repeat("a", 40) + `","merge_base_sha":"` + strings.Repeat("b", 40) + `"`, `"pull_number":1`},
	}
	agent := newDependencyAgent()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var fields []string
			for _, capability := range agent.GetCapabilities() {
				if capability.Name != test.name {
					continue
				}
				if capability.SchemaEndpoint == "" || len(capability.InputSummary.RequiredFields) != 0 {
					t.Fatal("expected a schema that allows resume-only requests")
				}
				for _, field := range capability.InputSummary.OptionalFields {
					fields = append(fields, field.Name)
				}
			}
			want := strings.Fields(common + " " + test.selectors)
			slices.Sort(fields)
			slices.Sort(want)
			if !slices.Equal(fields, want) {
				t.Fatalf("advertised fields = %v, want %v", fields, want)
			}
			for _, request := range []struct {
				body string
				code int
			}{
				// The unstarted agent returns 503 after validating accepted input.
				{`{"owner":"org","repo":"repo",` + test.start + `}`, http.StatusServiceUnavailable},
				{`{"resume_id":"` + strings.Repeat("a", 64) + `"}`, http.StatusServiceUnavailable},
				{`{"owner":"org","repo":"repo",` + test.invalid + `}`, http.StatusBadRequest},
				{`{"resume_id":"` + strings.Repeat("a", 64) + `","owner":"org"}`, http.StatusBadRequest},
			} {
				response := httptest.NewRecorder()
				agent.serveReview(response, httptest.NewRequest(http.MethodPost, "/api/capabilities/"+test.name, strings.NewReader(request.body)), test.name)
				if response.Code != request.code {
					t.Fatalf("request %s got %d, want %d", request.body, response.Code, request.code)
				}
			}
		})
	}
}
