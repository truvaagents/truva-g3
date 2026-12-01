package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func fixtureApp(t *testing.T) *githubApp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "app key.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	return &githubApp{id: "123", installationID: "321", keyFile: keyFile}
}

func TestAppCredentialConfiguration(t *testing.T) {
	app := fixtureApp(t)
	keyFile := app.keyFile
	for _, tc := range []struct {
		name, id, installation, file, pat string
		valid                             bool
	}{
		{"app", app.id, app.installationID, keyFile, "", true},
		{"pat", "", "", "", "personal", true},
		{"mixed", app.id, app.installationID, keyFile, "personal", false},
		{"partial", app.id, "", keyFile, "", false},
		{"missing-key", app.id, app.installationID, keyFile + ".missing", "", false},
		{"invalid-id", "12/3", app.installationID, keyFile, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"GITHUB_APP_ID": tc.id, "GITHUB_APP_INSTALLATION_ID": tc.installation, "GITHUB_APP_PRIVATE_KEY_FILE": tc.file, "GITHUB_TOKEN": tc.pat}
			cfg, err := loadConfig(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
			if (err == nil) != tc.valid || (err == nil && (cfg.App != nil) != (tc.id != "")) {
				t.Fatalf("credential selection: %v", err)
			}
		})
	}
}

func TestAppIdentityAndTokenRenewal(t *testing.T) {
	app := fixtureApp(t)
	publicKey, err := app.readKey()
	if err != nil {
		t.Fatal(err)
	}
	grants := 0
	refuse := false
	var posts int
	client := newGitHubClient(toolConfig{App: app, Limits: defaultLimits()}, nil)
	t.Cleanup(client.Close)
	client.client.Transport = githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		bearer := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		switch req.URL.Path {
		case "/app", "/app/installations/321/access_tokens":
			_, err := jwt.Parse(bearer, func(*jwt.Token) (any, error) { return &publicKey.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(app.id), jwt.WithIssuedAt(), jwt.WithExpirationRequired())
			if err != nil {
				return nil, fmt.Errorf("invalid signed assertion: %w", err)
			}
			if req.URL.Path == "/app" {
				return fixtureHTTP(200, `{"id":123,"slug":"example"}`, nil), nil
			}
			if req.Method != "POST" {
				return nil, errors.New("invalid exchange method")
			}
			grants++
			if refuse {
				return fixtureHTTP(403, "sensitive failure body", nil), nil
			}
			body := fmt.Sprintf(`{"token":"grant-%d","expires_at":%q}`, grants, time.Now().Add(time.Hour).Format(time.RFC3339))
			return fixtureHTTP(201, body, nil), nil
		case "/users/example[bot]", "/repos/o/r":
			if bearer != fmt.Sprintf("grant-%d", grants) {
				return nil, errors.New("unexpected installation bearer")
			}
			if req.Method == http.MethodPost {
				posts++
			}
			return fixtureHTTP(200, `{"login":"example[bot]","id":456,"type":"Bot"}`, nil), nil
		default:
			return nil, errors.New("unexpected endpoint")
		}
	})
	bot, err := client.botUserID(t.Context())
	if bot != 456 || err != nil {
		t.Fatalf("bot identity %d: %v", bot, err)
	}
	// Simulate an atomic Secret update before the next grant.
	rotated := fixtureApp(t)
	publicKey, err = rotated.readKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(rotated.keyFile, app.keyFile); err != nil {
		t.Fatal(err)
	}
	client.tokenExpiry = time.Now().Add(15 * time.Second)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := client.Do(t.Context(), "GET", "/repos/o/r", nil, nil, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if grants != 2 {
		t.Fatalf("wanted a single refresh, got %d grants", grants)
	}
	client.tokenExpiry = time.Now().Add(-time.Minute)
	refuse = true
	_, err = client.Do(t.Context(), "POST", "/repos/o/r", nil, nil, nil)
	if err == nil || !reviewNotSent(err) || posts != 0 || strings.Contains(err.Error(), "sensitive failure body") {
		t.Fatalf("failed renewal dispatched a write or leaked its error body: %v", err)
	}
}

func TestBotReplyRecoveryOnPATReview(t *testing.T) {
	f := newCommentFixture(t)
	req := f.reply(t)
	f.tool.botUserID = 1234
	f.postAuthor = &githubUser{ID: 1234, Login: "example[bot]", Type: "Bot"}
	f.tool.comments = unavailableReplyReceipts{f.store}
	if _, err := f.tool.replyToComment(t.Context(), req); readProblemCode(err) != "REPLY_OUTCOME_UNKNOWN" {
		t.Fatalf("expected missing receipt, got %v", err)
	}
	f.tool.comments = f.store
	recovery := reconcileReplyRequest{ProfileID: f.p.ID, PRNumber: 1, PosterID: req.PosterID, ReplyKey: req.ReplyKey, ConfirmedCommentID: 100}
	last := len(f.comments) - 1
	f.comments[last].User = f.root.User
	if _, err := f.tool.reconcileCommentReply(t.Context(), recovery); readProblemCode(err) != "COMMENT_IDENTITY_CONFLICT" {
		t.Fatalf("recovery accepted historical PAT author: %v", err)
	}
	f.comments[last].User = f.postAuthor
	if _, err := f.tool.reconcileCommentReply(t.Context(), recovery); err != nil {
		t.Fatal(err)
	}
	query := f.request()
	query.CommentID = 100
	thread, err := f.tool.commentContext(t.Context(), query)
	if err != nil || thread.Eligible || thread.Origin != "automation" || f.posts != 1 {
		t.Fatalf("recovered bot reply: %+v %v", thread, err)
	}
}

func TestRetailBotProfileUsesAppCredentials(t *testing.T) {
	cfg := toolConfig{App: fixtureApp(t), Limits: defaultLimits(), JournalURL: "redis://localhost:6380",
		ProfilesFile: "profiles/retail-bot.json", AuthorName: "fixture[bot]", AuthorEmail: "123+fixture[bot]@users.noreply.github.com"}
	profiles, err := loadProfiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := profiles[0]
	if !p.AllowPRReview || !p.AllowDraftPR || !inScope("testdata/pr-review-acceptance/demo.txt", p.WritePrefixes) || inScope("service.go", p.WritePrefixes) {
		t.Fatal("unexpected retail demo publication policy")
	}
}

func TestBotEmailExceptionIsSpecificToGitHub(t *testing.T) {
	for _, email := range []string{"123+bot[bot]@other.com", "user[bot]@users.noreply.github.com", "123+app[bot]@users.noreply.github.com.extra", "123+app[bot]@users.noreply.github.com\nother"} {
		if validCommitEmail(email) {
			t.Errorf("unexpected bot address accepted: %q", email)
		}
	}
}
