package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/truvaagents/truva-g3/core"
)

func TestSearchReceiptNamesSkippedFilesAndEchoesSelectors(t *testing.T) {
	const repo = "/repos/owner/course"
	size := defaultLimits().FileBytes + 1
	api := readAPIFunc(func(_ context.Context, method, path string, _ url.Values, _ any, out any) (http.Header, error) {
		switch path {
		case repo:
			return nil, readJSON(out, repositoryIdentity{ID: 123, FullName: "owner/course"})
		case repo + "/git/commits/" + readCommit:
			return nil, readJSON(out, map[string]any{"sha": readCommit, "tree": map[string]string{"sha": readTree}})
		case repo + "/git/trees/" + readTree:
			return nil, readJSON(out, gitTree{SHA: readTree, Tree: []gitTreeEntry{
				{Path: "too-large.go", Type: "blob", Mode: "100644", SHA: strings.Repeat("d", 40), Size: &size},
			}})
		default:
			return nil, fmt.Errorf("unexpected GitHub request %s %s", method, path)
		}
	})
	profile := repositoryProfile{ID: "course", Repository: "owner/course", RepositoryID: 123, ReadPrefixes: []string{"."}}
	tool := newRepositoryTool(toolConfig{Limits: defaultLimits(), Ext: defaultExtensionLimits()}, []repositoryProfile{profile}, api, nil)
	request := searchRequest{ProfileID: profile.ID, SourceSHA: readCommit, Query: "lookup", NamePattern: "*.go", CaseSensitive: true, AfterPath: "a.go"}
	value, err := tool.searchText(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	got := value.(searchResult)
	if got.PathPrefix != "." || got.NamePattern != "*.go" || !got.CaseSensitive || got.AfterPath != "a.go" ||
		!got.Complete || got.FilesSkipped != 1 || got.SkipsClipped || len(got.SkippedFiles) != 1 ||
		got.SkippedFiles[0] != (skippedSearchFile{"too-large.go", "FILE_TOO_LARGE"}) {
		t.Fatalf("unexpected search receipt: %+v", got)
	}
}

func TestSearchResultLimitMatchesPublishedContract(t *testing.T) {
	for _, limit := range []int{defaultExtensionLimits().SearchResults, 7} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			const repo = "/repos/owner/course"
			api := readAPIFunc(func(_ context.Context, method, path string, _ url.Values, _ any, out any) (http.Header, error) {
				switch path {
				case repo:
					return nil, readJSON(out, repositoryIdentity{ID: 123, FullName: "owner/course"})
				case repo + "/git/commits/" + readCommit:
					return nil, readJSON(out, map[string]any{"sha": readCommit, "tree": map[string]string{"sha": readTree}})
				case repo + "/git/trees/" + readTree:
					return nil, readJSON(out, gitTree{SHA: readTree})
				default:
					return nil, fmt.Errorf("unexpected GitHub request %s %s", method, path)
				}
			})
			ext := defaultExtensionLimits()
			ext.SearchResults = limit
			profile := repositoryProfile{ID: "course", Repository: "owner/course", RepositoryID: 123, ReadPrefixes: []string{"."}}
			tool := newRepositoryTool(toolConfig{Limits: defaultLimits(), Ext: ext}, []repositoryProfile{profile}, api, nil)
			var advertised bool
			for _, capability := range tool.GetCapabilities() {
				if capability.Name != "search_repository_text" {
					continue
				}
				for _, field := range capability.InputSummary.OptionalFields {
					if field.Name == "max_results" {
						advertised = strings.Contains(field.Description, fmt.Sprintf("1 to %d", limit))
					}
				}
				schema := tool.schemas[capability.SchemaEndpoint]
				field := schema["properties"].(map[string]any)["max_results"].(map[string]any)
				if field["minimum"] != 1 || field["maximum"] != limit {
					t.Fatalf("search limit schema = %v", field)
				}
			}
			if !advertised {
				t.Fatal("planner hint is missing the configured search limit")
			}
			request := searchRequest{ProfileID: profile.ID, SourceSHA: readCommit, Query: "literal", MaxResults: limit}
			if _, err := tool.searchText(t.Context(), request); err != nil {
				t.Fatalf("advertised limit was rejected: %v", err)
			}
			request.MaxResults++
			if _, err := tool.searchText(t.Context(), request); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("between 1 and %d", limit)) {
				t.Fatalf("request above the advertised limit returned %v", err)
			}
		})
	}
}

func TestSevenCapabilitiesExposeMatchingHintsAndNestedPublicationSchema(t *testing.T) {
	tool := newRepositoryTool(toolConfig{Limits: defaultLimits()}, nil, nil, nil)
	capabilities := tool.GetCapabilities()
	if len(capabilities) != 17 {
		t.Fatalf("registered %d capabilities", len(capabilities))
	}
	seen := map[string]bool{}
	for _, capability := range capabilities {
		if seen[capability.Name] || capability.InputSummary == nil || capability.OutputSummary == nil || capability.Handler == nil || capability.SchemaEndpoint == "" {
			t.Fatalf("incomplete capability metadata: %#v", capability)
		}
		seen[capability.Name] = true
		for _, fields := range [][]core.FieldHint{capability.InputSummary.RequiredFields, capability.InputSummary.OptionalFields} {
			for _, field := range fields {
				if field.Description == "" || field.Description == strings.ReplaceAll(field.Name, "_", " ") {
					t.Fatalf("%s.%s lacks a meaningful planner-visible input description", capability.Name, field.Name)
				}
			}
		}
		request := httptest.NewRequest(http.MethodGet, capability.SchemaEndpoint, nil)
		response := httptest.NewRecorder()
		tool.metadataMiddleware(http.NotFoundHandler()).ServeHTTP(response, request)
		var schema map[string]any
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &schema) != nil || schema["additionalProperties"] != false || schema["description"] != capability.Description {
			t.Fatalf("invalid schema response for %s: %s", capability.Name, response.Body.String())
		}
		if capability.Name == "resolve_repository_revision" {
			properties := schema["properties"].(map[string]any)
			commit, ok := properties["source_commit_sha"].(map[string]any)
			if !ok || commit["type"] != "string" {
				t.Fatal("revision schema must describe the immutable commit selector")
			}
		}
		if capability.Name == "create_draft_pull_request" {
			properties := schema["properties"].(map[string]any)
			files := properties["files"].(map[string]any)
			item := files["items"].(map[string]any)
			fields := item["properties"].(map[string]any)
			expectation := fields["expected_blob_sha"].(map[string]any)
			if item["additionalProperties"] != false || len(item["required"].([]any)) != 3 || len(expectation["type"].([]any)) != 2 {
				t.Fatal("nested publication schema lost explicit null/blob or required fields")
			}
			if fields["source_path"].(map[string]any)["type"] != "string" || properties["review_goal"].(map[string]any)["type"] != "string" {
				t.Fatal("review goal or source mapping schema is missing")
			}
			approval := properties["review_approval"].(map[string]any)
			approvalFields := approval["properties"].(map[string]any)
			if approval["additionalProperties"] != false || len(approval["required"].([]any)) != 7 {
				t.Fatal("review approval schema must require the complete signed structure")
			}
			for _, name := range []string{"version", "reviewer_id", "reviewer_request_id", "candidate_sha256", "decision", "issued_at", "signature"} {
				if approvalFields[name].(map[string]any)["type"] != "string" {
					t.Fatalf("approval schema field %s is not a string", name)
				}
			}
		}
	}
}

func TestPlannerInputHintsRetainConditionalPublicationRequirements(t *testing.T) {
	tool := newRepositoryTool(toolConfig{Limits: defaultLimits()}, nil, nil, nil)
	capabilities := map[string]core.Capability{}
	for _, capability := range tool.GetCapabilities() {
		capabilities[capability.Name] = capability
	}
	for _, test := range []struct {
		capability, field string
		required          bool
		contains          []string
	}{
		{"list_repository_files", "path", false, []string{"Directory", "default ."}},
		{"list_repository_files", "source_commit_sha", false, []string{"omit to pin base", "reuse"}},
		{"read_repository_file", "source_commit_sha", true, []string{"Full immutable Git commit SHA"}},
		{"read_repository_file", "expected_blob_sha", false, []string{"mismatch rejects"}},
		{"list_open_pull_requests", "page_size", false, []string{"limits.max_page_size", "complete first page"}},
		{"get_pull_request_changes", "pull_request_number", true, []string{"Positive PR number"}},
		{"create_draft_pull_request", "publication_key", true, []string{"immutable candidate", "retries", "reconcile_repository_publication"}},
		{"create_draft_pull_request", "source_commit_sha", true, []string{"current base head"}},
		{"create_draft_pull_request", "files", true, []string{"UTF-8", "path", "expected_blob_sha", "null=new path", "content_text", "source_path", "reviewed candidates", "Adds/updates only"}},
		{"create_draft_pull_request", "repository_view_id", false, []string{"complete first-page list_open_pull_requests", "required for fresh writes", "Refresh changed/incomplete views"}},
		{"create_draft_pull_request", "review_goal", false, []string{"require_review", "bound into approval", "fresh writes"}},
		{"create_draft_pull_request", "review_approval", false, []string{"signed approval", "exact candidate", "PR metadata", "require_review", "pass unchanged", "fresh writes"}},
		{"reconcile_repository_publication", "publication_key", true, []string{"Original publication_key", "without resending"}},
	} {
		t.Run(test.capability+"/"+test.field, func(t *testing.T) {
			summary := capabilities[test.capability].InputSummary
			if summary == nil {
				t.Fatal("missing input hints")
			}
			fields := summary.OptionalFields
			if test.required {
				fields = summary.RequiredFields
			}
			for _, field := range fields {
				if field.Name != test.field {
					continue
				}
				for _, want := range test.contains {
					if !strings.Contains(field.Description, want) {
						t.Errorf("input hint %q lost %q", field.Description, want)
					}
				}
				return
			}
			t.Fatalf("missing field with required=%t", test.required)
		})
	}
}

func TestReviewGateUsesNonRetryableHTTPErrorAndProfilesExposeTrustIdentity(t *testing.T) {
	tool, api, request, _ := reviewedPublicationFixture(t)
	profiles, err := tool.listProfiles(context.Background(), emptyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	profile := profiles.(profilesResult).Profiles[0]
	if !profile.RequireReview || profile.ReviewerID != tool.config.ReviewerID {
		t.Fatal("profile discovery omitted required review authority")
	}
	request.ReviewApproval = nil
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	serveCapability(tool, "create_draft_pull_request", tool.publication)(response, httptest.NewRequest(http.MethodPost, "/api/capabilities/create_draft_pull_request", strings.NewReader(string(body))))
	var envelope core.ToolResponse
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || response.Code != 403 || envelope.Success || envelope.Error == nil || envelope.Error.Code != "REVIEW_APPROVAL_REQUIRED" || envelope.Error.Retryable || api.posts != 0 {
		t.Fatalf("review gate error is not an explicit non-retryable refusal: HTTP %d %s", response.Code, response.Body.String())
	}
}

func TestCapabilityErrorsUseNonSuccessHTTPAndExplicitRetryRefusal(t *testing.T) {
	tool := newRepositoryTool(toolConfig{Limits: defaultLimits()}, nil, nil, nil)
	for _, test := range []struct {
		name, method, body string
		wantStatus         int
		err                error
	}{
		{"method", http.MethodGet, "{}", 405, nil},
		{"unknown field", http.MethodPost, `{"unexpected":true}`, 400, nil},
		{"duplicate field", http.MethodPost, `{"unexpected":true,"unexpected":false}`, 400, nil},
		{"two JSON values", http.MethodPost, `{} {}`, 400, nil},
		{"upstream not found", http.MethodPost, `{}`, 404, &githubError{Status: 404}},
		{"unsafe write retry", http.MethodPost, `{}`, 503, &githubError{Status: 503, Write: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := serveCapability(tool, "create_draft_pull_request", func(context.Context, emptyRequest) (any, error) { return nil, test.err })
			response := httptest.NewRecorder()
			handler(response, httptest.NewRequest(test.method, "/api/capabilities/create_draft_pull_request", strings.NewReader(test.body)))
			var envelope core.ToolResponse
			if json.Unmarshal(response.Body.Bytes(), &envelope) != nil || response.Code != test.wantStatus || envelope.Success || envelope.Error == nil || envelope.Error.Retryable {
				t.Fatalf("incorrect error wire: HTTP %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestPublicationOutcomeUnknownCarriesRecoveryDetailsInFailureEnvelope(t *testing.T) {
	tool, _, request := publicationFixture(t)
	record := &publicationRecord{Key: request.PublicationKey, Branch: "content/known", CommitSHA: strings.Repeat("f", 40), BaseSHA: request.SourceSHA, PRNumber: 7}
	handler := serveCapability(tool, "create_draft_pull_request", func(context.Context, emptyRequest) (any, error) {
		return nil, publicationUnknown(record, "Prior POST outcome is unknown")
	})
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodPost, "/api/capabilities/create_draft_pull_request", strings.NewReader("{}")))
	var envelope struct {
		Success bool            `json:"success"`
		Data    map[string]any  `json:"data"`
		Error   *core.ToolError `json:"error"`
	}
	if json.Unmarshal(response.Body.Bytes(), &envelope) != nil || response.Code != 409 || envelope.Success || envelope.Error == nil || envelope.Error.Details["pull_request_number"] != "7" || envelope.Data["retry_mode"] != "reconcile_only" {
		t.Fatalf("known effects lost: %s", response.Body.String())
	}
}
