package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/truvaagents/truva-g3/examples/github-repository-tool/internal/reviewcontract"
)

const serviceName = "github-repository-tool"

type limits struct {
	FileBytes          int           `json:"file_bytes"`
	ChangeBytes        int           `json:"change_bytes"`
	ChangeFiles        int           `json:"change_files"`
	TitleBytes         int           `json:"title_bytes"`
	BodyBytes          int           `json:"body_bytes"`
	CommitBytes        int           `json:"commit_bytes"`
	KeyBytes           int           `json:"key_bytes"`
	AuthorNameBytes    int           `json:"author_name_bytes"`
	AuthorEmailBytes   int           `json:"author_email_bytes"`
	RequestBytes       int           `json:"request_bytes"`
	PageSize           int           `json:"page_size"`
	MaxPageSize        int           `json:"max_page_size"`
	ResponseBytes      int           `json:"response_bytes"`
	GitHubRequests     int           `json:"github_requests"`
	ReadAttempts       int           `json:"read_attempts"`
	PublicationRecords int           `json:"publication_records"`
	InputBundles       int           `json:"publication_input_bundles"`
	GitHubTimeout      time.Duration `json:"github_timeout"`
	OperationTimeout   time.Duration `json:"operation_timeout"`
}

// extensionLimits bounds the general read and PR review capabilities. They are
// deliberately outside limits: profile_version hashes limits, and signed
// publication approvals are bound to profile_version, so adding a read limit
// must not shift an existing profile's version.
type extensionLimits struct {
	TreeEntries           int
	RangeLines            int
	RangeSourceBytes      int
	SearchFiles           int
	SearchResults         int
	ReviewComments        int
	ReviewBodyBytes       int
	ReviewRecords         int
	CommentThreadPages    int
	CommentThreadComments int
	CommentThreadBytes    int
}

func defaultExtensionLimits() extensionLimits {
	return extensionLimits{TreeEntries: 20000, RangeLines: 400, RangeSourceBytes: 4194304, SearchFiles: 40, SearchResults: 50, ReviewComments: 30, ReviewBodyBytes: 16384, ReviewRecords: 10000, CommentThreadPages: 10, CommentThreadComments: 100, CommentThreadBytes: 262144}
}

type toolConfig struct {
	Limits           limits
	Ext              extensionLimits
	ReadinessTimeout time.Duration
	Token            string
	App              *githubApp
	ProfilesFile     string
	AuthorName       string
	AuthorEmail      string
	JournalURL       string
	ReviewerID       string
	ReviewPublicKey  ed25519.PublicKey
	Port             int
}

func defaultLimits() limits {
	return limits{FileBytes: 65536, ChangeBytes: 262144, ChangeFiles: 10, TitleBytes: 240, BodyBytes: 16384, CommitBytes: 4096, KeyBytes: 128, AuthorNameBytes: 128, AuthorEmailBytes: 254, RequestBytes: 2097152, PageSize: 100, MaxPageSize: 200, ResponseBytes: 8388608, GitHubRequests: 250, ReadAttempts: 2, PublicationRecords: 10000, InputBundles: 16, GitHubTimeout: 30 * time.Second, OperationTimeout: 2 * time.Minute}
}

func loadConfig(lookup func(string) (string, bool)) (toolConfig, error) {
	c := toolConfig{Limits: defaultLimits(), Ext: defaultExtensionLimits(), ReadinessTimeout: 2 * time.Second, ProfilesFile: "profiles/repositories.json", Port: 8394}
	if lookup == nil {
		return c, fmt.Errorf("environment lookup is required")
	}
	settings := map[string]*int{
		"MAX_FILE_BYTES": &c.Limits.FileBytes, "MAX_CHANGE_BYTES": &c.Limits.ChangeBytes, "MAX_CHANGE_FILES": &c.Limits.ChangeFiles,
		"MAX_TITLE_BYTES": &c.Limits.TitleBytes, "MAX_BODY_BYTES": &c.Limits.BodyBytes, "MAX_COMMIT_MESSAGE_BYTES": &c.Limits.CommitBytes,
		"MAX_PUBLICATION_KEY_BYTES": &c.Limits.KeyBytes, "MAX_AUTHOR_NAME_BYTES": &c.Limits.AuthorNameBytes, "MAX_AUTHOR_EMAIL_BYTES": &c.Limits.AuthorEmailBytes,
		"MAX_REQUEST_BYTES": &c.Limits.RequestBytes, "LIST_PAGE_SIZE": &c.Limits.PageSize, "MAX_LIST_PAGE_SIZE": &c.Limits.MaxPageSize,
		"MAX_GITHUB_RESPONSE_BYTES": &c.Limits.ResponseBytes, "MAX_GITHUB_REQUESTS": &c.Limits.GitHubRequests, "READ_MAX_ATTEMPTS": &c.Limits.ReadAttempts, "MAX_PUBLICATION_RECORDS": &c.Limits.PublicationRecords,
		"MAX_PUBLICATION_INPUT_BUNDLES": &c.Limits.InputBundles,
	}
	for suffix, dst := range settings {
		key := "REPOSITORY_TOOL_" + suffix
		if value, ok := lookup(key); ok {
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 || n == math.MaxInt {
				return c, fmt.Errorf("%s must be a positive bounded integer", key)
			}
			*dst = n
		}
	}
	for suffix, dst := range map[string]*int{
		"MAX_TREE_ENTRIES": &c.Ext.TreeEntries, "MAX_RANGE_LINES": &c.Ext.RangeLines, "MAX_RANGE_SOURCE_BYTES": &c.Ext.RangeSourceBytes,
		"MAX_SEARCH_FILES": &c.Ext.SearchFiles, "MAX_SEARCH_RESULTS": &c.Ext.SearchResults,
		"MAX_REVIEW_COMMENTS": &c.Ext.ReviewComments, "MAX_REVIEW_BODY_BYTES": &c.Ext.ReviewBodyBytes,
		"MAX_REVIEW_RECORDS":       &c.Ext.ReviewRecords,
		"MAX_COMMENT_THREAD_PAGES": &c.Ext.CommentThreadPages, "MAX_COMMENT_THREAD_COMMENTS": &c.Ext.CommentThreadComments, "MAX_COMMENT_THREAD_BYTES": &c.Ext.CommentThreadBytes,
	} {
		key := "REPOSITORY_TOOL_" + suffix
		if value, ok := lookup(key); ok {
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 || n == math.MaxInt {
				return c, fmt.Errorf("%s must be a positive bounded integer", key)
			}
			*dst = n
		}
	}
	for suffix, dst := range map[string]*time.Duration{
		"GITHUB_TIMEOUT": &c.Limits.GitHubTimeout, "OPERATION_TIMEOUT": &c.Limits.OperationTimeout,
		"READINESS_TIMEOUT": &c.ReadinessTimeout,
	} {
		key := "REPOSITORY_TOOL_" + suffix
		if value, ok := lookup(key); ok {
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return c, fmt.Errorf("%s must be a positive Go duration", key)
			}
			*dst = d
		}
	}
	for key, dst := range map[string]*string{"GITHUB_TOKEN": &c.Token, "REPOSITORY_TOOL_PROFILES_FILE": &c.ProfilesFile, "REPOSITORY_TOOL_COMMIT_AUTHOR_NAME": &c.AuthorName, "REPOSITORY_TOOL_COMMIT_AUTHOR_EMAIL": &c.AuthorEmail, "REPOSITORY_TOOL_JOURNAL_REDIS_URL": &c.JournalURL, "REPOSITORY_TOOL_REVIEWER_ID": &c.ReviewerID} {
		if value, ok := lookup(key); ok {
			// Shipped author/journal placeholders are optional for read-only profiles.
			// Write-enabled profiles enforce their presence in loadProfiles.
			if value == "" && key != "REPOSITORY_TOOL_PROFILES_FILE" {
				continue
			}
			if strings.TrimSpace(value) == "" {
				return c, fmt.Errorf("%s must not be explicitly blank", key)
			}
			*dst = value
		}
	}
	app, err := loadGitHubApp(lookup, c.Token)
	if err != nil {
		return c, err
	}
	c.App = app
	if value, present := lookup("REPOSITORY_TOOL_REVIEW_PUBLIC_KEY"); present && value != "" {
		var err error
		c.ReviewPublicKey, err = reviewcontract.ParsePublicKey(value)
		if err != nil {
			return c, fmt.Errorf("REPOSITORY_TOOL_REVIEW_PUBLIC_KEY must be a base64 Ed25519 public key")
		}
	}
	if c.ReviewerID != "" {
		if err := validateMetadata(c.ReviewerID, "REPOSITORY_TOOL_REVIEWER_ID", c.Limits.KeyBytes, true); err != nil || !namePattern.MatchString(c.ReviewerID) {
			return c, fmt.Errorf("REPOSITORY_TOOL_REVIEWER_ID must be a bounded service identity")
		}
	}
	if c.JournalURL != "" {
		parsed, err := url.Parse(c.JournalURL)
		if err != nil || (parsed.Scheme != "redis" && parsed.Scheme != "rediss") || parsed.Hostname() == "" || parsed.Fragment != "" {
			// Never include a credential-bearing URL or its parsing error.
			return c, fmt.Errorf("REPOSITORY_TOOL_JOURNAL_REDIS_URL must be a valid redis:// or rediss:// URL")
		}
		if port := parsed.Port(); port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return c, fmt.Errorf("REPOSITORY_TOOL_JOURNAL_REDIS_URL port must be between 1 and 65535")
			}
		}
	}
	if value, ok := lookup("PORT"); ok {
		p, err := strconv.Atoi(value)
		if err != nil || p < 1 || p > 65535 {
			return c, fmt.Errorf("PORT must be between 1 and 65535")
		}
		c.Port = p
	}
	if c.Limits.ChangeFiles > math.MaxInt/c.Limits.FileBytes || c.Limits.ChangeBytes > c.Limits.ChangeFiles*c.Limits.FileBytes {
		return c, fmt.Errorf("MAX_CHANGE_BYTES must fit MAX_CHANGE_FILES * MAX_FILE_BYTES without overflow")
	}
	if c.Limits.PageSize > c.Limits.MaxPageSize {
		return c, fmt.Errorf("LIST_PAGE_SIZE must not exceed MAX_LIST_PAGE_SIZE")
	}
	// A blob arrives base64-encoded inside JSON, about 4/3 of its decoded size.
	if c.Ext.RangeSourceBytes > c.Limits.ResponseBytes/4*3-4096 {
		return c, fmt.Errorf("REPOSITORY_TOOL_MAX_RANGE_SOURCE_BYTES must fit a base64 blob inside MAX_GITHUB_RESPONSE_BYTES")
	}
	return c, nil
}

type repositoryProfile struct {
	ID            string   `json:"id"`
	Repository    string   `json:"repository"`
	BaseBranch    string   `json:"base_branch"`
	ReadPrefixes  []string `json:"read_prefixes"`
	WritePrefixes []string `json:"write_prefixes"`
	FileModePaths []string `json:"file_mode_paths,omitempty"`
	AllowDraftPR  bool     `json:"allow_draft_pr"`
	RequireReview bool     `json:"require_review,omitempty"`
	// omitempty keeps profile_version unchanged for profiles that do not enable it.
	AllowPRReview bool   `json:"allow_pr_review,omitempty"`
	AnonymousRead bool   `json:"anonymous_read,omitempty"`
	BranchPrefix  string `json:"branch_prefix"`
	RepositoryID  int64  `json:"-"`
	Version       string `json:"-"`
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func loadProfiles(c toolConfig) ([]repositoryProfile, error) {
	f, err := os.Open(c.ProfilesFile)
	if err != nil {
		return nil, fmt.Errorf("open repository profiles: %w", err)
	}
	defer func() { _ = f.Close() }()
	var doc struct {
		Profiles []repositoryProfile `json:"profiles"`
	}
	if err := decodeStrict(f, c.Limits.RequestBytes, &doc); err != nil {
		return nil, fmt.Errorf("repository profiles: %w", err)
	}
	if len(doc.Profiles) == 0 {
		return nil, fmt.Errorf("at least one repository profile is required")
	}
	seen := map[string]bool{}
	for i := range doc.Profiles {
		p := &doc.Profiles[i]
		if !namePattern.MatchString(p.ID) || seen[p.ID] {
			return nil, fmt.Errorf("invalid or duplicate repository profile id")
		}
		seen[p.ID] = true
		if p.AnonymousRead && (p.AllowDraftPR || p.AllowPRReview || len(p.WritePrefixes) != 0 || p.RequireReview) {
			return nil, fmt.Errorf("profile %s requires read-only settings for anonymous access", p.ID)
		}
		if p.RequireReview && (c.ReviewerID == "" || len(c.ReviewPublicKey) != ed25519.PublicKeySize) {
			return nil, fmt.Errorf("profile %s requires REPOSITORY_TOOL_REVIEWER_ID and REPOSITORY_TOOL_REVIEW_PUBLIC_KEY", p.ID)
		}
		parts := strings.Split(p.Repository, "/")
		if len(parts) != 2 || !namePattern.MatchString(parts[0]) || !namePattern.MatchString(parts[1]) {
			return nil, fmt.Errorf("profile %s repository must be owner/name", p.ID)
		}
		if !validRef(p.BaseBranch) || !validRef(p.BranchPrefix+"publication") {
			return nil, fmt.Errorf("profile %s has invalid base branch or branch prefix", p.ID)
		}
		for index, prefixes := range [][]string{p.ReadPrefixes, p.WritePrefixes} {
			if len(prefixes) == 0 && (index == 0 || p.AllowDraftPR) {
				return nil, fmt.Errorf("profile %s requires nonempty permitted path prefixes", p.ID)
			}
			seenPrefixes := map[string]bool{}
			for _, prefix := range prefixes {
				if err := validatePath(prefix, true); err != nil {
					return nil, fmt.Errorf("profile %s prefix: %w", p.ID, err)
				}
			}
			for _, prefix := range prefixes {
				if seenPrefixes[prefix] {
					return nil, fmt.Errorf("profile %s has duplicate path prefixes", p.ID)
				}
				seenPrefixes[prefix] = true
			}
			sort.Strings(prefixes)
		}
		sort.Strings(p.FileModePaths)
		for i, path := range p.FileModePaths {
			if !p.AllowDraftPR || validatePath(path, false) != nil || path == ".github" || strings.HasPrefix(path, ".github/") || !inScope(path, p.WritePrefixes) || !inScope(path, p.ReadPrefixes) || (i > 0 && path == p.FileModePaths[i-1]) {
				return nil, fmt.Errorf("profile %s requires unique file_mode_paths within its draft read and write scope", p.ID)
			}
		}
		if p.AllowPRReview && ((c.Token == "" && c.App == nil) || c.JournalURL == "") {
			return nil, fmt.Errorf("GitHub credentials and REPOSITORY_TOOL_JOURNAL_REDIS_URL are required for PR review posting")
		}
		if p.AllowDraftPR {
			if (c.Token == "" && c.App == nil) || c.JournalURL == "" {
				return nil, fmt.Errorf("GitHub credentials and REPOSITORY_TOOL_JOURNAL_REDIS_URL are required for publication")
			}
			if err := validateMetadata(c.AuthorName, "commit author name", c.Limits.AuthorNameBytes, true); err != nil {
				return nil, err
			}
			if err := validateMetadata(c.AuthorEmail, "commit author email", c.Limits.AuthorEmailBytes, true); err != nil {
				return nil, err
			}
			if !validCommitEmail(c.AuthorEmail) {
				return nil, fmt.Errorf("commit author email must be a legitimate single configured address")
			}
			if strings.ContainsAny(c.AuthorName, "<>") || strings.EqualFold(c.AuthorName, "your name") || strings.HasPrefix(strings.ToUpper(c.AuthorName), "REPLACE_") || strings.EqualFold(c.AuthorName, "YOUR_BOT_NAME") {
				return nil, fmt.Errorf("commit author name must not be an example placeholder")
			}
		}
	}
	return doc.Profiles, nil
}

// GitHub uses literal brackets in its bot noreply addresses. net/mail
// rejects that local part, but Git commit metadata accepts GitHub's format.
var githubBotEmail = regexp.MustCompile(`^[1-9][0-9]*\+[A-Za-z0-9][A-Za-z0-9_.-]*\[bot\]@users\.noreply\.github\.com$`)

func validCommitEmail(email string) bool {
	if githubBotEmail.MatchString(email) {
		return true
	}
	address, err := mail.ParseAddress(email)
	return err == nil && address.Address == email && !strings.ContainsAny(email, "<>") && !placeholderEmail(email)
}

func placeholderEmail(value string) bool {
	_, domain, ok := strings.Cut(value, "@")
	if !ok {
		return true
	}
	domain = strings.ToLower(domain)
	for _, reserved := range []string{"localhost", "example", "invalid", "test", "example.com", "example.org", "example.net"} {
		if domain == reserved || strings.HasSuffix(domain, "."+reserved) {
			return true
		}
	}
	return false
}

func (p *repositoryProfile) setVersion(c toolConfig) {
	type reviewTrust struct {
		ReviewerID string
		PublicKey  ed25519.PublicKey
	}
	var trust *reviewTrust
	if p.RequireReview {
		trust = &reviewTrust{c.ReviewerID, c.ReviewPublicKey}
	}
	data, _ := json.Marshal(struct {
		Profile                 repositoryProfile
		RepositoryID            int64
		Limits                  limits
		AuthorName, AuthorEmail string
		ReviewTrust             *reviewTrust `json:",omitempty"`
	}{*p, p.RepositoryID, c.Limits, c.AuthorName, c.AuthorEmail, trust})
	p.Version = hashBytes(data)
}

func hashBytes(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func validatePath(value string, allowRoot bool) error {
	if value == "." && allowRoot {
		return nil
	}
	if value == "" || !utf8.ValidString(value) || strings.HasPrefix(value, "/") || strings.Contains(value, "\\") {
		return fmt.Errorf("path must be a relative UTF-8 Git path")
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return fmt.Errorf("path contains a forbidden component")
		}
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("path contains a control character")
		}
	}
	return nil
}

func validRef(value string) bool {
	if value == "" || value == "@" || strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") || strings.HasSuffix(value, ".") || strings.Contains(value, "..") || strings.Contains(value, "@{") || strings.ContainsAny(value, " ~^:?*[\\") {
		return false
	}
	for _, p := range strings.Split(value, "/") {
		if p == "" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return false
		}
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return utf8.ValidString(value)
}

func inScope(path string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix == "." || path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func canList(path string, prefixes []string) bool {
	if inScope(path, prefixes) {
		return true
	}
	for _, prefix := range prefixes {
		if path == "." || strings.HasPrefix(prefix, path+"/") {
			return true
		}
	}
	return false
}

func validateText(text string, max int) error {
	if len(text) > max {
		return fmt.Errorf("received %d bytes; allowed %d", len(text), max)
	}
	if !utf8.ValidString(text) {
		return fmt.Errorf("invalid UTF-8 text")
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return fmt.Errorf("unsupported text control character")
		}
	}
	return nil
}

func validateMetadata(value, field string, max int, singleLine bool) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", field)
	}
	if err := validateText(value, max); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	if singleLine && strings.ContainsAny(value, "\n\r\t") {
		return fmt.Errorf("%s must be one line", field)
	}
	return nil
}
