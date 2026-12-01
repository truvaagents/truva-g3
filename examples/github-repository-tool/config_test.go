package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func configLookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { value, ok := values[key]; return value, ok }
}

func profileFixture(t *testing.T, config toolConfig, body string) toolConfig {
	t.Helper()
	config.ProfilesFile = filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(config.ProfilesFile, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return config
}

const readOnlyProfiles = `{"profiles":[{"id":"course","repository":"organization/course","base_branch":"main","read_prefixes":["."],"write_prefixes":[],"allow_draft_pr":false,"branch_prefix":"content/"}]}`
const writeProfiles = `{"profiles":[{"id":"course","repository":"organization/course","base_branch":"main","read_prefixes":["."],"write_prefixes":["lessons"],"allow_draft_pr":true,"branch_prefix":"content/"}]}`

func TestStandaloneReadOnlyProfile(t *testing.T) {
	cfg, err := loadConfig(configLookup(map[string]string{
		"REPOSITORY_TOOL_PROFILES_FILE": "profiles/read-only.json",
	}))
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := loadProfiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 1 {
		t.Fatalf("got %d profiles, want one read-only profile", len(profiles))
	}
	p := profiles[0]
	if p.AllowDraftPR || p.AllowPRReview || p.RequireReview || len(p.WritePrefixes) != 0 {
		t.Fatal("the standalone sample must be read-only and usable without reviewer trust")
	}
}

func TestReadOnlyProfilesAllowEmptyPublicationPlaceholders(t *testing.T) {
	c, err := loadConfig(configLookup(map[string]string{
		"GITHUB_TOKEN": "", "REPOSITORY_TOOL_COMMIT_AUTHOR_NAME": "",
		"REPOSITORY_TOOL_COMMIT_AUTHOR_EMAIL": "", "REPOSITORY_TOOL_JOURNAL_REDIS_URL": "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := loadProfiles(profileFixture(t, c, readOnlyProfiles))
	if err != nil || len(profiles) != 1 || profiles[0].AllowDraftPR {
		t.Fatalf("read-only profiles: profiles=%v error=%v", profiles, err)
	}
}

func TestGitHubInvocationAllowanceDefaultAndOverride(t *testing.T) {
	for _, test := range []struct {
		value string
		want  int
	}{{"", 250}, {"37", 37}, {"900", 900}} {
		values := map[string]string{}
		if test.value != "" {
			values["REPOSITORY_TOOL_MAX_GITHUB_REQUESTS"] = test.value
		}
		config, err := loadConfig(configLookup(values))
		if err != nil || config.Limits.GitHubRequests != test.want {
			t.Fatalf("allowance %q: got %d, error %v", test.value, config.Limits.GitHubRequests, err)
		}
		if config.Limits.InputBundles != 16 {
			t.Fatalf("absent retained-input capacity did not select default16: %d", config.Limits.InputBundles)
		}
	}
	config, err := loadConfig(configLookup(map[string]string{"REPOSITORY_TOOL_MAX_PUBLICATION_INPUT_BUNDLES": "3"}))
	if err != nil || config.Limits.InputBundles != 3 {
		t.Fatalf("retained-input capacity override was ignored: %d %v", config.Limits.InputBundles, err)
	}
}

func TestPublicationRequiresConfiguredAuthorityAndIdentity(t *testing.T) {
	base := toolConfig{Limits: defaultLimits(), Token: "configured-token", JournalURL: "redis://journal:6379", AuthorName: "Course Automation", AuthorEmail: "automation@users.noreply.github.com"}
	if _, err := loadProfiles(profileFixture(t, base, writeProfiles)); err != nil {
		t.Fatalf("valid write configuration: %v", err)
	}
	for _, field := range []string{"token", "journal", "author name", "author email"} {
		t.Run(field, func(t *testing.T) {
			c := base
			switch field {
			case "token":
				c.Token = ""
			case "journal":
				c.JournalURL = ""
			case "author name":
				c.AuthorName = ""
			case "author email":
				c.AuthorEmail = ""
			}
			if _, err := loadProfiles(profileFixture(t, c, writeProfiles)); err == nil {
				t.Fatal("write-enabled profile accepted missing " + field)
			}
		})
	}
	for _, email := range []string{"bot@example.com", "bot@docs.example.com", "bot@EXAMPLE.ORG", "bot@project.invalid", "Name <bot@users.noreply.github.com>", "bot@users.noreply.github.com\n"} {
		c := base
		c.AuthorEmail = email
		if _, err := loadProfiles(profileFixture(t, c, writeProfiles)); err == nil {
			t.Errorf("accepted invalid or placeholder author address %q", email)
		}
	}
	c := base
	c.AuthorEmail = "example.bot@myexample.com"
	if _, err := loadProfiles(profileFixture(t, c, writeProfiles)); err != nil {
		t.Fatalf("legitimate address containing example was rejected: %v", err)
	}
}

func TestConfigurationRejectsInvalidCapacityAndRelations(t *testing.T) {
	settings := []string{"MAX_FILE_BYTES", "MAX_CHANGE_BYTES", "MAX_CHANGE_FILES", "MAX_TITLE_BYTES", "MAX_BODY_BYTES", "MAX_COMMIT_MESSAGE_BYTES", "MAX_PUBLICATION_KEY_BYTES", "MAX_AUTHOR_NAME_BYTES", "MAX_AUTHOR_EMAIL_BYTES", "MAX_REQUEST_BYTES", "LIST_PAGE_SIZE", "MAX_LIST_PAGE_SIZE", "MAX_GITHUB_RESPONSE_BYTES", "MAX_GITHUB_REQUESTS", "READ_MAX_ATTEMPTS", "MAX_PUBLICATION_RECORDS", "MAX_PUBLICATION_INPUT_BUNDLES"}
	for _, suffix := range settings {
		key := "REPOSITORY_TOOL_" + suffix
		for _, value := range []string{"", "0", "-1", "bad", "999999999999999999999999999999", strconv.Itoa(math.MaxInt)} {
			if _, err := loadConfig(configLookup(map[string]string{key: value})); err == nil {
				t.Errorf("accepted %s=%q", key, value)
			}
		}
	}
	for _, values := range []map[string]string{
		{"REPOSITORY_TOOL_MAX_CHANGE_BYTES": "655361"},
		{"REPOSITORY_TOOL_LIST_PAGE_SIZE": "201"},
		{"REPOSITORY_TOOL_MAX_CHANGE_FILES": strconv.Itoa(math.MaxInt - 1)},
	} {
		if _, err := loadConfig(configLookup(values)); err == nil {
			t.Errorf("accepted contradictory limits %v", values)
		}
	}
	for _, key := range []string{"REPOSITORY_TOOL_GITHUB_TIMEOUT", "REPOSITORY_TOOL_OPERATION_TIMEOUT"} {
		for _, value := range []string{"", "0s", "-1s", "later", "9999999999999999999999h"} {
			if _, err := loadConfig(configLookup(map[string]string{key: value})); err == nil {
				t.Errorf("accepted invalid %s duration", key)
			}
		}
	}
	for _, value := range []string{"", "0", "65536", "bad"} {
		if _, err := loadConfig(configLookup(map[string]string{"PORT": value})); err == nil {
			t.Errorf("accepted invalid port %q", value)
		}
	}
	if _, err := loadConfig(nil); err == nil {
		t.Fatal("accepted missing environment lookup")
	}
}

func TestJournalURLValidationDoesNotDiscloseCredentials(t *testing.T) {
	for _, value := range []string{"http://user:private-password@journal:6379", "redis://", "redis://user:private-password@journal:invalid", "redis://journal:65536", "redis://journal:6379/#fragment"} {
		_, err := loadConfig(configLookup(map[string]string{"REPOSITORY_TOOL_JOURNAL_REDIS_URL": value}))
		if err == nil {
			t.Errorf("accepted malformed journal URL")
		} else if strings.Contains(err.Error(), "private-password") || (len(value) > len("redis://") && strings.Contains(err.Error(), value)) {
			t.Errorf("diagnostic exposed configured journal URL: %v", err)
		}
	}
	for _, value := range []string{"redis://journal:6379", "rediss://journal:6379/0"} {
		if _, err := loadConfig(configLookup(map[string]string{"REPOSITORY_TOOL_JOURNAL_REDIS_URL": value})); err != nil {
			t.Errorf("valid journal URL rejected: %v", err)
		}
	}
}

func TestProfilePolicyRejectsAmbiguousConfiguration(t *testing.T) {
	c := toolConfig{Limits: defaultLimits()}
	for _, body := range []string{
		`{"profiles":[]}`,
		`{"profiles":null}`,
		strings.Replace(readOnlyProfiles, `"allow_draft_pr":false`, `"allow_draft_pr":null`, 1),
		strings.Replace(readOnlyProfiles, `"read_prefixes":["."]`, `"read_prefixes":["../docs"]`, 1),
		strings.Replace(readOnlyProfiles, `"read_prefixes":["."]`, `"read_prefixes":["docs","docs"]`, 1),
		strings.Replace(readOnlyProfiles, `"base_branch":"main"`, `"base_branch":"main..other"`, 1),
		strings.Replace(readOnlyProfiles, `"repository":"organization/course"`, `"repository":"organization/course/extra"`, 1),
		strings.Replace(readOnlyProfiles, `"id":"course"`, `"id":"course","id":"other"`, 1),
		strings.Replace(readOnlyProfiles, `"id":"course"`, `"Id":"course"`, 1),
	} {
		if _, err := loadProfiles(profileFixture(t, c, body)); err == nil {
			t.Errorf("accepted invalid repository policy %s", body)
		}
	}
	for _, ref := range []string{"", "@", "topic..next", "topic@{1}", "topic.lock", ".hidden", "heads//topic", "topic/", "topic.", "topic\nnext", "topic~1", "topic:next"} {
		if validRef(ref) {
			t.Errorf("accepted unsafe Git ref %q", ref)
		}
	}
	for _, ref := range []string{"main", "content/español", "release-v1.2", "topic@name"} {
		if !validRef(ref) {
			t.Errorf("rejected valid Git ref %q", ref)
		}
	}
}

func TestPathBoundariesAndExactText(t *testing.T) {
	for _, value := range []string{"", "/etc/passwd", "../lesson.md", "docs/../lesson.md", "docs//lesson.md", "docs/./lesson.md", ".git/config", "docs/.GiT/config", "docs\\lesson.md", "docs/\x00lesson.md", string([]byte{0xff})} {
		if err := validatePath(value, false); err == nil {
			t.Errorf("accepted unsafe path %q", value)
		}
	}
	for _, value := range []string{"lessons/introducción.md", "docs/space in name.md", "📘.md"} {
		if err := validatePath(value, false); err != nil {
			t.Errorf("valid path %q rejected: %v", value, err)
		}
	}
	if validatePath(".", true) != nil || validatePath(".", false) == nil {
		t.Fatal("root selector accepted outside directory context")
	}
	if inScope("docs-private/file", []string{"docs"}) || !inScope("docs/es/file", []string{"docs"}) || !canList(".", []string{"docs/es"}) || !canList("docs", []string{"docs/es"}) || canList("doc", []string{"docs/es"}) {
		t.Fatal("path component boundaries or ancestor listing are incorrect")
	}
	text := "\ufeff# Español\r\ne\u0301 ≠ é; 📘 \ufffd\t\n"
	if err := validateText(text, len(text)); err != nil {
		t.Fatal(err)
	}
	if validateText(text, len(text)-1) == nil || validateText("line\x00", 100) == nil || validateText(string([]byte{0xff}), 100) == nil {
		t.Fatal("unsupported or oversized text accepted")
	}
	if hashBytes([]byte(text)) == hashBytes([]byte(strings.ReplaceAll(text, "\r\n", "\n"))) {
		t.Fatal("content hash lost exact line-ending distinction")
	}
}

func TestProfileVersionIncludesPolicyButNotCredential(t *testing.T) {
	c := toolConfig{Limits: defaultLimits(), Token: "private-a", AuthorName: "Course Automation", AuthorEmail: "bot@users.noreply.github.com"}
	p := repositoryProfile{ID: "course", Repository: "organization/course", RepositoryID: 123, BaseBranch: "main", ReadPrefixes: []string{"."}, WritePrefixes: []string{"docs"}, AllowDraftPR: true, BranchPrefix: "content/"}
	p.setVersion(c)
	version := p.Version
	c.Token = "private-b"
	p.setVersion(c)
	if p.Version != version {
		t.Fatal("credential leaked into public policy fingerprint")
	}
	c.Limits.FileBytes++
	p.setVersion(c)
	if p.Version == version {
		t.Fatal("capacity change did not invalidate policy fingerprint")
	}
	version = p.Version
	p.RepositoryID++
	p.setVersion(c)
	if p.Version == version {
		t.Fatal("repository identity change did not invalidate policy fingerprint")
	}
}

func TestReviewTrustConfigurationAndProfileVersion(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	encoded := base64.StdEncoding.EncodeToString(key)
	c, err := loadConfig(configLookup(map[string]string{"REPOSITORY_TOOL_REVIEWER_ID": "independent-reviewer", "REPOSITORY_TOOL_REVIEW_PUBLIC_KEY": encoded}))
	if err != nil || c.ReviewerID != "independent-reviewer" || string(c.ReviewPublicKey) != string(key) {
		t.Fatalf("valid review trust rejected: %v", err)
	}
	for _, values := range []map[string]string{
		{"REPOSITORY_TOOL_REVIEW_PUBLIC_KEY": "not-base64"},
		{"REPOSITORY_TOOL_REVIEW_PUBLIC_KEY": base64.StdEncoding.EncodeToString([]byte("short"))},
		{"REPOSITORY_TOOL_REVIEWER_ID": "reviewer\nother"},
		{"REPOSITORY_TOOL_REVIEWER_ID": strings.Repeat("r", c.Limits.KeyBytes+1)},
	} {
		if _, err := loadConfig(configLookup(values)); err == nil {
			t.Fatal("invalid explicit review trust accepted")
		}
	}
	required := strings.Replace(readOnlyProfiles, `"allow_draft_pr":false`, `"allow_draft_pr":false,"require_review":true`, 1)
	if _, err := loadProfiles(profileFixture(t, c, required)); err != nil {
		t.Fatalf("valid required-review profile rejected: %v", err)
	}
	for _, missing := range []string{"identity", "key"} {
		invalid := c
		if missing == "identity" {
			invalid.ReviewerID = ""
		} else {
			invalid.ReviewPublicKey = nil
		}
		if _, err := loadProfiles(profileFixture(t, invalid, required)); err == nil {
			t.Fatal("required-review profile accepted missing " + missing)
		}
	}
	p := repositoryProfile{ID: "course", Repository: "organization/course", RepositoryID: 17, BaseBranch: "main"}
	p.setVersion(c)
	optionalVersion := p.Version
	changed := c
	changed.ReviewerID = "replacement-reviewer"
	p.setVersion(changed)
	if p.Version != optionalVersion {
		t.Fatal("unused review trust changed a profile without required review")
	}
	p.RequireReview = true
	p.setVersion(c)
	version := p.Version
	p.setVersion(changed)
	if p.Version == version || p.Version == optionalVersion {
		t.Fatal("required reviewer identity did not pin the effective profile")
	}
	p.setVersion(c)
	changed = c
	changed.ReviewPublicKey = append(ed25519.PublicKey(nil), key...)
	changed.ReviewPublicKey[0] ^= 1
	p.setVersion(changed)
	if p.Version == version {
		t.Fatal("required review public key did not pin the effective profile")
	}
}

func TestAnonymousProfileRequiresReadOnlyPolicy(t *testing.T) {
	config := toolConfig{Limits: defaultLimits(), Token: "fixture-token"}
	withAnonymous := strings.Replace(readOnlyProfiles, `"id":"course"`, `"id":"course","anonymous_read":true`, 1)
	profiles, err := loadProfiles(profileFixture(t, config, withAnonymous))
	if err != nil || len(profiles) != 1 || !profiles[0].AnonymousRead {
		t.Fatalf("anonymous read-only profile: %v", err)
	}
	for _, policy := range []string{
		strings.Replace(withAnonymous, `"allow_draft_pr":false`, `"allow_draft_pr":true`, 1),
		strings.Replace(withAnonymous, `"write_prefixes":[]`, `"write_prefixes":["."]`, 1),
		strings.Replace(withAnonymous, `"allow_draft_pr":false`, `"allow_draft_pr":false,"allow_pr_review":true`, 1),
	} {
		if _, err := loadProfiles(profileFixture(t, config, policy)); err == nil || !strings.Contains(err.Error(), "requires read-only settings") {
			t.Fatalf("unsafe anonymous profile accepted: %v", err)
		}
	}
}
