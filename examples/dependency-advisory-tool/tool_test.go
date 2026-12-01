package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/truvaagents/truva-g3/core"
)

func TestMavenMetadataFailuresKeepDeclaredComponentsAndReasons(t *testing.T) {
	const pom = `<project><parent><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></parent><artifactId>app</artifactId><dependencies>
<dependency><groupId>org.example</groupId><artifactId>inherited</artifactId></dependency>
<dependency><groupId>public</groupId><artifactId>declared</artifactId><version>2</version></dependency>
</dependencies></project>`
	for _, fixture := range []struct {
		name          string
		status, calls int
		hint          string
		private       []privatePrefix
		issue         mavenLookupIssue
	}{
		{name: "missing public parent", status: 404, calls: 1, issue: mavenMetadataMissing},
		{name: "configured private parent", private: []privatePrefix{{Ecosystem: ecosystemMaven, Prefix: "org.example:"}}, issue: mavenMetadataPrivate},
		{name: "temporary failure", status: 503, calls: 2, issue: mavenMetadataUnavailable},
		{name: "server requests delay", status: 503, calls: 1, hint: "60", issue: mavenMetadataUnavailable},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: mavenFixtureTransport(func(*http.Request) (*http.Response, error) {
				calls++
				header := make(http.Header)
				header.Set("Retry-After", fixture.hint)
				return &http.Response{StatusCode: fixture.status, Header: header, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			parsed, err := resolveMaven(invocationContext(t.Context()), pom, parseOptions{PrivatePackages: fixture.private}, mavenCentral(client, 4))
			if err != nil || calls != fixture.calls || !slices.Contains(parsed.Limitations, fixture.issue.Error()) ||
				len(parsed.Skipped) != 1 || parsed.Skipped[0].Reason != reasonMavenMetadataIncomplete ||
				len(parsed.Components) != 1 || parsed.Components[0].Name != "public:declared" {
				t.Fatalf("unexpected metadata result after %d calls: %+v %v", calls, parsed, err)
			}
		})
	}
}

type mavenFixtureTransport func(*http.Request) (*http.Response, error)

func TestMavenUnavailableRetryHintAppliesToLaterLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const text = "<project><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></project>"
		calls := 0
		client := &http.Client{Transport: mavenFixtureTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 2 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": {"60"}}, Body: http.NoBody}, nil
			}
			body := text
			if strings.HasSuffix(req.URL.Path, "/bom-1.pom") {
				body = strings.ReplaceAll(text, "parent", "bom")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		load := mavenCentral(client, 4)
		ctx := invocationContext(t.Context())
		parent := mavenCoordinates{"org.example", "parent", "1"}
		if _, err := load(ctx, parent); err != nil {
			t.Fatal(err)
		}
		other := mavenCoordinates{"org.example", "bom", "1"}
		for range 2 {
			_, err := load(ctx, other)
			var issue mavenLookupIssue
			if !errors.As(err, &issue) || issue != mavenMetadataUnavailable || calls != 2 {
				t.Fatalf("outage should defer uncached metadata without losing its reason: calls=%d err=%v", calls, err)
			}
		}
		if got, err := load(ctx, parent); err != nil || got != text || calls != 2 {
			t.Fatalf("verified cache was unavailable during the outage: calls=%d err=%v", calls, err)
		}
		time.Sleep(time.Minute)
		if _, err := load(ctx, other); calls != 3 || err != nil {
			t.Fatalf("expected a successful fresh lookup after the cooldown: calls=%d err=%v", calls, err)
		}
	})
}

func (fixture mavenFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return fixture(request)
}

func TestManifestMavenThrottleWithholdsReceiptDuringCooldown(t *testing.T) {
	const pom = "<project><modelVersion>4.0.0</modelVersion><parent><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></parent><artifactId>app</artifactId></project>"
	input, err := json.Marshal(manifestRequest{ManifestPath: "pom.xml", ManifestText: pom, ResolveMaven: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct{ name, hint, seconds, source string }{
		{"seconds", "86400", "86400", "upstream"},
		{"missing", "", "60", "local_cooldown"},
		{"malformed", "later", "60", "local_cooldown"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			tool := newTestTool(t, newFakeSource(t), nil)
			calls := 0
			client := &http.Client{Transport: mavenFixtureTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("User-Agent") != "TruvaG3-"+serviceName {
					t.Errorf("unexpected User-Agent %q", r.Header.Get("User-Agent"))
				}
				header := make(http.Header)
				header.Set("Retry-After", fixture.hint)
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			tool.maven = mavenCentral(client, tool.config.Limits.UpstreamRequests)
			for range 2 {
				status, reply := call(t, tool, "check_manifest_advisories", string(input))
				if status != 429 || reply.Success || len(reply.Data) != 0 || reply.Error == nil ||
					reply.Error.Category != core.CategoryRateLimit || !reply.Error.Retryable ||
					reply.Error.Code != "MAVEN_METADATA_RATE_LIMITED" ||
					reply.Error.Details["retry_after"] != fixture.seconds || reply.Error.Details["retry_after_source"] != fixture.source {
					t.Fatalf("unexpected throttle response (%d): %+v", status, reply)
				}
			}
			if calls != 1 {
				t.Fatalf("cooldown admitted %d upstream requests", calls)
			}
		})
	}
}

func TestMavenMetadataCachesOnlyVerifiedCoordinates(t *testing.T) {
	const text = "<project><groupId>org.example</groupId><artifactId>parent</artifactId><version>1</version></project>"
	calls := 0
	client := &http.Client{Transport: mavenFixtureTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		status := http.StatusOK
		if strings.HasSuffix(r.URL.Path, "/missing-1.pom") {
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(text))}, nil
	})}
	load := mavenCentral(client, 10)
	for range 2 {
		if got, err := load(t.Context(), mavenCoordinates{"org.example", "parent", "1"}); err != nil || got != text {
			t.Fatalf("valid metadata was unavailable: %v", err)
		}
		for _, artifact := range []string{"wrong", "missing"} {
			if _, err := load(t.Context(), mavenCoordinates{"org.example", artifact, "1"}); err == nil {
				t.Fatalf("unexpected metadata for %s", artifact)
			}
		}
	}
	if calls != 5 {
		t.Fatalf("cache admitted %d HTTP requests, want 5", calls)
	}
	now := time.Date(2026, time.November, 22, 12, 0, 0, 0, time.UTC)
	throttle := mavenRetryTime(now, now.Add(time.Hour).Format(http.TimeFormat))
	if throttle.source != "upstream" || throttle.remainingSeconds(now.Add(500*time.Millisecond)) != "3600" {
		t.Fatalf("unexpected HTTP-date cooldown: %+v", throttle)
	}
}

// Fixture records. The GO-2026-* entries reproduce upstream records captured
// on 2026-11-10; the GHSA/withdrawn entries exercise grouping and exclusion.
const fixtureRecords = `{
  "GO-2026-6860": {"id":"GO-2026-6860","summary":"Avoid quadratic complexity when coalescing text nodes in html in golang.org/x/net","aliases":["CVE-2026-78661"],
    "modified":"2026-10-27T21:30:04Z","published":"2026-10-27T21:16:18Z","database_specific":{"url":"https://pkg.go.dev/vuln/GO-2026-6860","review_status":"REVIEWED"},
    "affected":[{"package":{"name":"golang.org/x/net","ecosystem":"Go"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"},{"fixed":"0.62.0"}]}],
      "ecosystem_specific":{"imports":[{"path":"golang.org/x/net/html","symbols":["Parse"]}]}}]},
  "GHSA-75pg-wvh3-34jr": {"id":"GHSA-75pg-wvh3-34jr","summary":"x/net html quadratic complexity","aliases":["CVE-2026-78661","GO-2026-6860"],
    "modified":"2026-10-28T10:00:00Z","published":"2026-10-28T09:00:00Z","severity":[{"type":"CVSS_V3","score":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L"}],
    "database_specific":{"severity":"MODERATE","cwe_ids":["CWE-400"]},
    "affected":[{"package":{"name":"golang.org/x/net","ecosystem":"Go"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"},{"fixed":"0.62.0"}]}]},
                {"package":{"name":"other","ecosystem":"npm"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"},{"fixed":"9.9.9"}]}],"ecosystem_specific":{"imports":"not-a-list"}}]},
  "GO-2026-6866": {"id":"GO-2026-6866","summary":"Check all ancestor namespace transitions when rendering raw text in html in golang.org/x/net","aliases":["CVE-2026-97045"],
    "modified":"2026-10-27T21:45:08Z","published":"2026-10-27T21:16:18Z","database_specific":{"url":"https://pkg.go.dev/vuln/GO-2026-6866"},
    "affected":[{"package":{"name":"golang.org/x/net","ecosystem":"Go"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"},{"fixed":"0.62.0"}]}],
      "ecosystem_specific":{"imports":[{"path":"golang.org/x/net/html"}]}}]},
  "GO-2026-6809": {"id":"GO-2026-6809","summary":"Distrust compromised intermediate certificates in crypto/x509","aliases":["BIT-golang-2026-111943","CVE-2026-111943"],
    "modified":"2026-10-29T10:55:54Z","published":"2026-10-21T00:27:29Z","database_specific":{"url":"https://pkg.go.dev/vuln/GO-2026-6809"},
    "affected":[{"package":{"name":"stdlib","ecosystem":"Go"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"},{"fixed":"1.26.10"},{"introduced":"1.27.0-0"},{"fixed":"1.27.3"}]}],
      "ecosystem_specific":{"imports":[{"path":"crypto/x509"}]}}]},
  "GO-2020-0001": {"id":"GO-2020-0001","summary":"withdrawn report","withdrawn":"2021-01-01T00:00:00Z","modified":"2021-01-01T00:00:00Z","published":"2020-01-01T00:00:00Z",
    "affected":[{"package":{"name":"example.com/old","ecosystem":"Go"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"}]}]}]}
}`

// fakeSource is an httptest stand-in for the OSV API.
type fakeSource struct {
	*httptest.Server
	mu        sync.Mutex
	matches   map[string][]string // "name@version" -> advisory IDs
	records   map[string]json.RawMessage
	status    int // when nonzero, every call answers with this status
	pageSplit bool
	queries   []osvQuery
	calls     int
}

func newFakeSource(t *testing.T) *fakeSource {
	t.Helper()
	f := &fakeSource{matches: map[string][]string{
		"golang.org/x/net@0.60.0": {"GO-2026-6860", "GHSA-75pg-wvh3-34jr", "GO-2026-6866"},
		"stdlib@1.27.2":           {"GO-2026-6809"},
		"example.com/old@1.0.0":   {"GO-2020-0001"},
	}}
	if err := json.Unmarshal([]byte(fixtureRecords), &f.records); err != nil {
		t.Fatalf("fixture records: %v", err)
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		w.Header().Set("Content-Type", "application/json")
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"code":13,"message":"secret-internal-detail"}`))
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/querybatch":
			var request osvBatchRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			response := osvBatchResponse{Results: make([]osvBatchResult, len(request.Queries))}
			for i, query := range request.Queries {
				f.queries = append(f.queries, query)
				ids := f.matches[query.Package.Name+"@"+query.Version]
				// With pageSplit, the first page holds one ID and a token.
				if f.pageSplit && len(ids) > 1 {
					if query.PageToken == "" {
						ids, response.Results[i].NextPageToken = ids[:1], "page-2"
					} else {
						ids = ids[1:]
					}
				}
				for _, id := range ids {
					response.Results[i].Vulns = append(response.Results[i].Vulns, osvVulnRef{ID: id})
				}
			}
			_ = json.NewEncoder(w).Encode(response)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/vulns/"):
			record, ok := f.records[strings.TrimPrefix(r.URL.Path, "/v1/vulns/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":5,"message":"Vulnerability not found"}`))
				return
			}
			_, _ = w.Write(record)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func newTestTool(t *testing.T, source *fakeSource, adjust func(*toolConfig)) *advisoryTool {
	t.Helper()
	config := toolConfig{Port: 8405, OSVBaseURL: source.URL, Limits: defaultLimits()}
	config.Limits.UpstreamTimeout = 5 * time.Second
	config.Limits.OperationTimeout = 10 * time.Second
	if adjust != nil {
		adjust(&config)
	}
	client := newOSVClient(config)
	t.Cleanup(client.Close)
	tool := newAdvisoryTool(config, client)
	tool.now = func() time.Time { return time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC) }
	return tool
}

type envelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *core.ToolError `json:"error"`
}

func call(t *testing.T, tool *advisoryTool, capability, body string) (int, envelope) {
	t.Helper()
	var handler http.HandlerFunc
	switch capability {
	case "check_manifest_advisories":
		handler = serveCapability(tool, capability, tool.checkManifest)
	case "check_package_advisories":
		handler = serveCapability(tool, capability, tool.checkPackages)
	case "get_advisory":
		handler = serveCapability(tool, capability, tool.getAdvisory)
	default:
		t.Fatalf("unknown capability %s", capability)
	}
	recorder := httptest.NewRecorder()
	handler(recorder, httptest.NewRequest(http.MethodPost, "/api/capabilities/"+capability, strings.NewReader(body)))
	var out envelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not an envelope: %v: %s", err, recorder.Body.String())
	}
	return recorder.Code, out
}

func manifestBody(t *testing.T, manifest string, extra string) string {
	t.Helper()
	text, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"manifest_text":%s%s}`, text, extra)
}

const vulnerableGoMod = "module example.com/app\n\ngo 1.27.2\n\nrequire golang.org/x/net v0.60.0\n"

func TestCheckManifestGroupsAndReportsFindings(t *testing.T) {
	source := newFakeSource(t)
	tool := newTestTool(t, source, nil)
	status, out := call(t, tool, "check_manifest_advisories", manifestBody(t, vulnerableGoMod, `,"manifest_path":"go.mod"`))
	if status != http.StatusOK || !out.Success {
		t.Fatalf("status %d, envelope %+v", status, out)
	}
	var result manifestResult
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.ModulePath != "example.com/app" || result.GoVersion != "1.27.2" || result.GoVersionBasis != basisGoDirective || result.ManifestPath != "go.mod" ||
		result.ManifestType != manifestTypeGoMod || result.Ecosystem != ecosystemGo || result.TransitiveIncluded || result.Graph.Resolved || result.Graph.Basis != "go_module_requirements" || !result.Graph.GoPrunedRequirements {
		t.Errorf("manifest fields: %+v", result)
	}
	if result.ComponentsChecked != 3 || result.Complete || !result.AdvisoryChecksComplete || result.FindingCount != 3 || len(result.Findings) != 3 {
		t.Fatalf("checked %d, complete %v, findings %d: %+v", result.ComponentsChecked, result.Complete, result.FindingCount, result.Findings)
	}
	if result.CheckedAt != "2026-11-10T12:00:00Z" || result.Source != sourceName {
		t.Errorf("checked_at %q source %q", result.CheckedAt, result.Source)
	}

	// The GO- and GHSA- records for CVE-2026-78661 are one finding.
	grouped := result.Findings[0]
	if !reflect.DeepEqual(grouped.AdvisoryIDs, []string{"GHSA-75pg-wvh3-34jr", "GO-2026-6860"}) || !reflect.DeepEqual(grouped.CVEIDs, []string{"CVE-2026-78661"}) {
		t.Errorf("grouped finding ids: %+v", grouped)
	}
	if grouped.Ecosystem != ecosystemGo || grouped.Component != "golang.org/x/net" || grouped.Version != "v0.60.0" || grouped.Kind != kindModule || grouped.Direct == nil || !*grouped.Direct {
		t.Errorf("grouped finding component: %+v", grouped)
	}
	// Severity comes from the GitHub record; summary, link and import paths
	// from the Go database record.
	if grouped.Severity != "MODERATE" || !strings.HasPrefix(grouped.CVSSVector, "CVSS:3.1/") {
		t.Errorf("severity %q vector %q", grouped.Severity, grouped.CVSSVector)
	}
	if grouped.URL != "https://pkg.go.dev/vuln/GO-2026-6860" || grouped.FixedVersion != "v0.62.0" ||
		!reflect.DeepEqual(grouped.AffectedPackages, []string{"golang.org/x/net/html"}) {
		t.Errorf("grouped finding detail: %+v", grouped)
	}
	if grouped.Published != "2026-10-27T21:16:18Z" || grouped.Modified != "2026-10-28T10:00:00Z" {
		t.Errorf("published %q modified %q", grouped.Published, grouped.Modified)
	}

	// A Go database record without a severity reports none rather than a guess.
	if second := result.Findings[1]; second.Severity != "" || second.CVSSVector != "" || !reflect.DeepEqual(second.AdvisoryIDs, []string{"GO-2026-6866"}) {
		t.Errorf("second finding: %+v", second)
	}
	// The standard-library fix is taken from the release line that contains 1.27.2.
	stdlib := result.Findings[2]
	if stdlib.Kind != kindStdlib || stdlib.Component != kindStdlib || stdlib.FixedVersion != "1.27.3" || !reflect.DeepEqual(stdlib.AffectedPackages, []string{"crypto/x509"}) {
		t.Errorf("stdlib finding: %+v", stdlib)
	}

	joined := strings.Join(result.Limitations, "\n")
	for _, want := range []string{limitationReachability, limitationNoMatch, limitationGoDirective} {
		if !strings.Contains(joined, want) {
			t.Errorf("limitations lack %q", want)
		}
	}
	// Versions are sent in the spelling verified against the real source.
	sent := map[string]bool{}
	for _, query := range source.queries {
		if query.Package.Ecosystem != ecosystemGo {
			t.Errorf("ecosystem sent = %q", query.Package.Ecosystem)
		}
		sent[query.Package.Name+"@"+query.Version] = true
	}
	for _, want := range []string{"golang.org/x/net@0.60.0", "stdlib@1.27.2", "toolchain@1.27.2"} {
		if !sent[want] {
			t.Errorf("query %s was not sent; sent %v", want, sent)
		}
	}
}

func TestFixedVersionFollowsReleaseLine(t *testing.T) {
	var records map[string]*osvRecord
	if err := json.Unmarshal([]byte(fixtureRecords), &records); err != nil {
		t.Fatal(err)
	}
	record := records["GO-2026-6809"]
	for version, want := range map[string]string{"1.27.2": "1.27.3", "1.26.5": "1.26.10", "1.27.0": "1.27.3", "1.27.3": "", "1.26.10": "", "1.28.0": ""} {
		c := component{Ecosystem: ecosystemGo, Name: kindStdlib, Version: version, Kind: kindStdlib}
		if got := fixedVersion(affectedFor(record, c), c.upstream(), orderFor(ecosystemGo)); got != want {
			t.Errorf("fixedVersion(stdlib %s) = %q; want %q", version, got, want)
		}
	}
	// A record covering another ecosystem must not lend its fix to a Go module.
	ghsa := records["GHSA-75pg-wvh3-34jr"]
	c := component{Ecosystem: ecosystemGo, Name: "golang.org/x/net", Version: "v0.60.0", Kind: kindModule}
	if got := fixedVersion(affectedFor(ghsa, c), c.upstream(), orderFor(ecosystemGo)); got != "0.62.0" {
		t.Errorf("fixedVersion(x/net) = %q", got)
	}
}

func TestCheckFollowsPagination(t *testing.T) {
	source := newFakeSource(t)
	source.pageSplit = true
	tool := newTestTool(t, source, nil)
	status, out := call(t, tool, "check_package_advisories", `{"ecosystem":"Go","packages":[{"name":"golang.org/x/net","version":"v0.60.0"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %+v", status, out.Error)
	}
	var result packagesResult
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.FindingCount != 2 || !result.Complete {
		t.Errorf("paginated matches were lost: %+v", result)
	}
}

func TestIncompleteResultsAreMarked(t *testing.T) {
	source := newFakeSource(t)
	tool := newTestTool(t, source, func(c *toolConfig) { c.Limits.AdvisoryDetails = 1 })
	status, out := call(t, tool, "check_manifest_advisories", manifestBody(t, vulnerableGoMod, ""))
	if status != http.StatusOK {
		t.Fatalf("a detail limit must not fail the call: %d %+v", status, out.Error)
	}
	var result manifestResult
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.Complete {
		t.Error("result fetched one of four records but claims to be complete")
	}
	if !strings.Contains(strings.Join(result.Limitations, "\n"), "3 matched advisory record(s) could not be fetched") {
		t.Errorf("limitations do not explain the missing records: %v", result.Limitations)
	}
	// Every matched advisory ID is still reported.
	ids := map[string]bool{}
	for _, f := range result.Findings {
		for _, id := range f.AdvisoryIDs {
			ids[id] = true
		}
	}
	if len(ids) != 4 {
		t.Errorf("advisory IDs reported = %v; want all 4", ids)
	}

	// Skipped components also make a result incomplete.
	tool = newTestTool(t, source, func(c *toolConfig) { c.PrivatePrefixes = []string{"golang.org/x"} })
	_, out = call(t, tool, "check_manifest_advisories", manifestBody(t, vulnerableGoMod, ""))
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.AdvisoryChecksComplete || len(result.ComponentsSkipped) != 1 || result.ComponentsSkipped[0].Reason != reasonPrivateModule {
		t.Errorf("private module handling: complete %v skipped %+v", result.Complete, result.ComponentsSkipped)
	}
}

func TestPrivateModulesAreNeverSentUpstream(t *testing.T) {
	source := newFakeSource(t)
	tool := newTestTool(t, source, func(c *toolConfig) { c.PrivatePrefixes = []string{"golang.org/x"} })
	call(t, tool, "check_manifest_advisories", manifestBody(t, vulnerableGoMod, ""))
	for _, query := range source.queries {
		if strings.HasPrefix(query.Package.Name, "golang.org/x") {
			t.Errorf("private module %s was sent to the advisory source", query.Package.Name)
		}
	}
}

func TestWithdrawnAdvisoriesAreExcluded(t *testing.T) {
	tool := newTestTool(t, newFakeSource(t), nil)
	// The ecosystem name is accepted in any letter case and reported canonically.
	_, out := call(t, tool, "check_package_advisories", `{"ecosystem":"go","packages":[{"name":"example.com/old","version":"v1.0.0"}]}`)
	var result packagesResult
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.Ecosystem != ecosystemGo || result.FindingCount != 0 || !strings.Contains(strings.Join(result.Limitations, "\n"), "1 withdrawn advisory match(es) were left out") {
		t.Errorf("withdrawn handling: %+v", result)
	}
}

func TestLocalErrorsSetHTTPStatus(t *testing.T) {
	source := newFakeSource(t)
	tool := newTestTool(t, source, func(c *toolConfig) { c.Limits.ManifestBytes = 200; c.Limits.Components = 2 })
	cases := []struct {
		name, capability, body string
		status                 int
		code                   string
	}{
		{"malformed JSON", "check_manifest_advisories", `{"manifest_text":`, 400, "INVALID_REQUEST"},
		{"unknown field", "check_manifest_advisories", `{"manifest_text":"module m\n","manifest":"x"}`, 400, "INVALID_REQUEST"},
		{"duplicate field", "check_manifest_advisories", `{"manifest_text":"module a\n","manifest_text":"module b\n"}`, 400, "INVALID_REQUEST"},
		{"trailing data", "get_advisory", `{"advisory_id":"GO-2026-6860"} {}`, 400, "INVALID_REQUEST"},
		{"missing manifest", "check_manifest_advisories", `{}`, 400, "INVALID_REQUEST"},
		{"unsupported manifest type", "check_manifest_advisories", `{"manifest_text":"x","manifest_type":"package.json"}`, 422, "UNSUPPORTED_MANIFEST_TYPE"},
		{"unparseable manifest", "check_manifest_advisories", `{"manifest_text":"not a go.mod {"}`, 422, "INVALID_MANIFEST"},
		{"oversize manifest", "check_manifest_advisories", manifestBody(t, "module m\n"+strings.Repeat("// pad\n", 60), ""), 422, "LIMIT_EXCEEDED"},
		{"too many components", "check_manifest_advisories", manifestBody(t, vulnerableGoMod, ""), 422, "LIMIT_EXCEEDED"},
		{"unsupported ecosystem", "check_package_advisories", `{"ecosystem":"Hex","packages":[{"name":"phoenix","version":"1.0.0"}]}`, 422, "UNSUPPORTED_ECOSYSTEM"},
		{"shortened npm version", "check_package_advisories", `{"ecosystem":"npm","packages":[{"name":"lodash","version":"4.17"}]}`, 400, "INVALID_VERSION"},
		{"unrecognized file name", "check_manifest_advisories", `{"manifest_text":"x","manifest_path":"deps.lock"}`, 422, "UNSUPPORTED_MANIFEST_TYPE"},
		{"missing ecosystem", "check_package_advisories", `{"packages":[{"name":"golang.org/x/net","version":"v0.60.0"}]}`, 422, "UNSUPPORTED_ECOSYSTEM"},
		{"empty package list", "check_package_advisories", `{"ecosystem":"Go","packages":[]}`, 400, "INVALID_REQUEST"},
		{"invalid module path", "check_package_advisories", `{"ecosystem":"Go","packages":[{"name":"not a path","version":"v1.0.0"}]}`, 400, "INVALID_REQUEST"},
		{"malformed module version", "check_package_advisories", `{"ecosystem":"Go","packages":[{"name":"golang.org/x/net","version":"latest"}]}`, 400, "INVALID_VERSION"},
		{"prefixed Go release", "check_package_advisories", `{"ecosystem":"Go","packages":[{"name":"stdlib","version":"go1.27.2"}]}`, 400, "INVALID_VERSION"},
		{"duplicate package", "check_package_advisories", `{"ecosystem":"Go","packages":[{"name":"stdlib","version":"1.27"},{"name":"stdlib","version":"1.27.0"}]}`, 400, "INVALID_REQUEST"},
		{"CVE identifier", "get_advisory", `{"advisory_id":"CVE-2026-78661"}`, 400, "INVALID_ADVISORY_ID"},
		{"malformed identifier", "get_advisory", `{"advisory_id":"../v1/query"}`, 400, "INVALID_ADVISORY_ID"},
		{"unknown advisory", "get_advisory", `{"advisory_id":"GO-0000-0000"}`, 404, "ADVISORY_NOT_FOUND"},
	}
	for _, tc := range cases {
		before := source.calls
		status, out := call(t, tool, tc.capability, tc.body)
		if status != tc.status || out.Success || out.Error == nil || out.Error.Code != tc.code {
			t.Errorf("%s: status %d, error %+v; want %d %s", tc.name, status, out.Error, tc.status, tc.code)
			continue
		}
		if out.Error.Retryable {
			t.Errorf("%s: a local error must refuse same-step retry", tc.name)
		}
		// Only the lookup of a well-formed unknown ID may reach the source.
		if tc.code != "ADVISORY_NOT_FOUND" && source.calls != before {
			t.Errorf("%s: an invalid request reached the advisory source", tc.name)
		}
	}
}

func TestMethodNotAllowed(t *testing.T) {
	tool := newTestTool(t, newFakeSource(t), nil)
	recorder := httptest.NewRecorder()
	serveCapability(tool, "get_advisory", tool.getAdvisory)(recorder, httptest.NewRequest(http.MethodGet, "/api/capabilities/get_advisory", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d", recorder.Code)
	}
}

func TestUpstreamFailuresAreClassified(t *testing.T) {
	cases := []struct {
		upstream, status int
		code             string
		retryable        bool
	}{
		{http.StatusInternalServerError, http.StatusServiceUnavailable, "ADVISORY_SOURCE_UNAVAILABLE", true},
		{http.StatusRequestTimeout, http.StatusServiceUnavailable, "ADVISORY_SOURCE_UNAVAILABLE", true},
		{http.StatusBadGateway, http.StatusServiceUnavailable, "ADVISORY_SOURCE_UNAVAILABLE", true},
		{http.StatusTooManyRequests, http.StatusTooManyRequests, "ADVISORY_SOURCE_RATE_LIMITED", true},
		{http.StatusBadRequest, http.StatusBadGateway, "ADVISORY_SOURCE_REJECTED", false},
		{http.StatusFound, http.StatusBadGateway, "ADVISORY_SOURCE_REJECTED", false},
	}
	for _, tc := range cases {
		source := newFakeSource(t)
		source.status = tc.upstream
		tool := newTestTool(t, source, nil)
		status, out := call(t, tool, "check_manifest_advisories", manifestBody(t, vulnerableGoMod, ""))
		if status != tc.status || out.Error == nil || out.Error.Code != tc.code || out.Error.Retryable != tc.retryable {
			t.Errorf("upstream %d: status %d, error %+v; want %d %s retryable=%v", tc.upstream, status, out.Error, tc.status, tc.code, tc.retryable)
			continue
		}
		// The upstream response body is never echoed to the caller.
		if strings.Contains(out.Error.Message, "secret-internal-detail") {
			t.Errorf("upstream %d: response body leaked into the error: %q", tc.upstream, out.Error.Message)
		}
	}
}

func TestUnreachableSourceIsRetryable(t *testing.T) {
	source := newFakeSource(t)
	tool := newTestTool(t, source, nil)
	source.Close()
	status, out := call(t, tool, "get_advisory", `{"advisory_id":"GO-2026-6860"}`)
	if status != http.StatusServiceUnavailable || out.Error == nil || out.Error.Code != "ADVISORY_SOURCE_UNAVAILABLE" || !out.Error.Retryable {
		t.Errorf("status %d, error %+v", status, out.Error)
	}
	if strings.Contains(out.Error.Message, "127.0.0.1") {
		t.Errorf("transport error exposes the upstream address: %q", out.Error.Message)
	}
}

func TestUpstreamRequestBudget(t *testing.T) {
	source := newFakeSource(t)
	tool := newTestTool(t, source, func(c *toolConfig) { c.Limits.UpstreamRequests = 2 })
	status, out := call(t, tool, "check_manifest_advisories", manifestBody(t, vulnerableGoMod, ""))
	if status != http.StatusOK {
		t.Fatalf("an exhausted detail budget must yield a partial result: %d %+v", status, out.Error)
	}
	var result manifestResult
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.AdvisoryChecksComplete || source.calls != 2 {
		t.Errorf("complete %v after %d upstream calls with a budget of 2", result.Complete, source.calls)
	}
}

func TestFindingLimitPreservesFullCountsAndCheckedEvidence(t *testing.T) {
	for _, count := range []int{51, 200, 201} {
		source := newFakeSource(t)
		var ids []string
		for i := range count {
			id := fmt.Sprintf("TEST-%d", i)
			ids = append(ids, id)
			source.records[id], _ = json.Marshal(map[string]string{"id": id})
		}
		source.matches["sample@1.0.0"] = ids
		for _, limit := range []int{50, 200} {
			tool := newTestTool(t, source, func(c *toolConfig) { c.Limits.Findings = limit })
			status, out := call(t, tool, "check_package_advisories", `{"ecosystem":"npm","packages":[{"name":"sample","version":"1.0.0"}]}`)
			var result packagesResult
			if status != http.StatusOK || json.Unmarshal(out.Data, &result) != nil {
				t.Fatalf("request failed: %d %+v", status, out.Error)
			}
			if result.FindingCount != count || len(result.Findings) != min(count, limit) ||
				result.FindingsTruncated != (count > limit) || !result.AdvisoryChecksComplete ||
				len(result.CheckedComponents) != 1 || len(result.CheckedComponents[0].AdvisoryIDs) != count {
				t.Fatalf("display limit %d lost verification state for %d matches", limit, count)
			}
		}
	}
}

func TestGetAdvisory(t *testing.T) {
	tool := newTestTool(t, newFakeSource(t), func(c *toolConfig) { c.Limits.DetailTextBytes = 16 })
	status, out := call(t, tool, "get_advisory", `{"advisory_id":"GO-2026-6809"}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %+v", status, out.Error)
	}
	var result advisoryResult
	if err := json.Unmarshal(out.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.AdvisoryID != "GO-2026-6809" || !reflect.DeepEqual(result.CVEIDs, []string{"CVE-2026-111943"}) || result.URL != "https://pkg.go.dev/vuln/GO-2026-6809" {
		t.Errorf("advisory identity: %+v", result)
	}
	want := []affectedRow{
		{Ecosystem: "Go", Name: "stdlib", RangeType: "SEMVER", Introduced: "0", Fixed: "1.26.10", ImportPaths: []string{"crypto/x509"}},
		{Ecosystem: "Go", Name: "stdlib", RangeType: "SEMVER", Introduced: "1.27.0-0", Fixed: "1.27.3", ImportPaths: []string{"crypto/x509"}},
	}
	if !reflect.DeepEqual(result.Affected, want) || result.AffectedTruncated {
		t.Errorf("affected = %+v", result.Affected)
	}
}

func TestTruncateTextKeepsUTF8Boundary(t *testing.T) {
	text, truncated := truncateText("naïve café", 3)
	if !truncated || text != "na" {
		t.Errorf("truncateText = %q, %v", text, truncated)
	}
	if text, truncated := truncateText("short", 16); truncated || text != "short" {
		t.Errorf("truncateText = %q, %v", text, truncated)
	}
}

func TestCapabilityMetadataMatchesResponses(t *testing.T) {
	tool := newTestTool(t, newFakeSource(t), nil)
	responses := map[string]any{
		"check_manifest_advisories": manifestResult{},
		"check_package_advisories":  packagesResult{},
		"get_advisory":              advisoryResult{},
	}
	if len(tool.Capabilities) != len(responses) {
		t.Fatalf("registered %d capabilities; want %d", len(tool.Capabilities), len(responses))
	}
	for _, capability := range tool.Capabilities {
		response, ok := responses[capability.Name]
		if !ok {
			t.Errorf("unexpected capability %s", capability.Name)
			continue
		}
		// Tiered selection keeps the text up to the second '.', '!' or '?'
		// character (orchestration.extractFirstSentences), so a dotted token
		// such as a file name would cut the routing summary short. Field
		// requirements live in the input hints, which the planner renders as
		// parameter descriptions, not in the routing description.
		if marks := strings.Count(capability.Description, ".") + strings.Count(capability.Description, "!") + strings.Count(capability.Description, "?"); marks != 2 {
			t.Errorf("%s description has %d sentence-ending characters; routing needs exactly two", capability.Name, marks)
		}
		if capability.InputSummary == nil || capability.OutputSummary == nil || capability.Handler == nil {
			t.Errorf("%s lacks input summary, output summary or handler", capability.Name)
			continue
		}
		// Declared output fields must be exactly the response's JSON keys, or
		// plan validation would accept references the tool never returns.
		encoded, _ := json.Marshal(response)
		var keys map[string]json.RawMessage
		_ = json.Unmarshal(encoded, &keys)
		declared := map[string]bool{}
		for _, field := range capability.OutputSummary.RequiredFields {
			declared[field.Name] = true
			if _, ok := keys[field.Name]; !ok {
				t.Errorf("%s declares required output %q that the response does not always carry", capability.Name, field.Name)
			}
		}
		for _, field := range capability.OutputSummary.OptionalFields {
			declared[field.Name] = true
		}
		for key := range keys {
			if !declared[key] {
				t.Errorf("%s returns %q without declaring it", capability.Name, key)
			}
		}
	}
}
