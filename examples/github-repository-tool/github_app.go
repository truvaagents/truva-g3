package main

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type githubApp struct {
	id, installationID string
	keyFile            string
}

func loadGitHubApp(lookup func(string) (string, bool), pat string) (*githubApp, error) {
	id, _ := lookup("GITHUB_APP_ID")
	installation, _ := lookup("GITHUB_APP_INSTALLATION_ID")
	file, _ := lookup("GITHUB_APP_PRIVATE_KEY_FILE")
	if id == "" && installation == "" && file == "" {
		return nil, nil
	}
	if pat != "" {
		return nil, fmt.Errorf("choose either GITHUB_TOKEN or GitHub App credentials")
	}
	for name, value := range map[string]string{"GITHUB_APP_ID": id, "GITHUB_APP_INSTALLATION_ID": installation} {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != value {
			return nil, fmt.Errorf("%s must be a positive decimal ID", name)
		}
	}
	app := &githubApp{id: id, installationID: installation, keyFile: file}
	if _, err := app.readKey(); err != nil {
		return nil, err
	}
	return app, nil
}

// Kubernetes replaces mounted Secrets atomically. Reopen the path for each
// new assertion so the next token exchange also works after key rotation.
func (a *githubApp) readKey() (*rsa.PrivateKey, error) {
	pem, err := os.ReadFile(a.keyFile)
	if err != nil {
		return nil, fmt.Errorf("GITHUB_APP_PRIVATE_KEY_FILE must name a readable RSA private key")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(pem)
	if err != nil || key.N.BitLen() < 2048 {
		return nil, fmt.Errorf("GITHUB_APP_PRIVATE_KEY_FILE must contain an unencrypted RSA private key of at least 2048 bits")
	}
	return key, nil
}

func (a *githubApp) signedJWT(now time.Time) (string, error) {
	key, err := a.readKey()
	if err != nil {
		return "", err
	}
	claims := jwt.RegisteredClaims{
		Issuer:    a.id,
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}
	return jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
}

// Called during startup or under the client's serial slot. Refresh before
// dispatch so token exchange failures cannot make a journaled write ambiguous.
func (c *githubClient) accessToken(ctx context.Context) (string, error) {
	if c.app == nil || (c.token != "" && time.Until(c.tokenExpiry) > time.Minute) {
		return c.token, nil
	}
	assertion, err := c.app.signedJWT(time.Now())
	if err != nil {
		return "", fmt.Errorf("sign GitHub App assertion: %w", err)
	}
	var grant struct {
		Token     string
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := "/app/installations/" + c.app.installationID + "/access_tokens"
	if err := c.authRequest(ctx, http.MethodPost, path, assertion, &grant); err != nil {
		return "", err
	}
	if grant.Token == "" || time.Until(grant.ExpiresAt) <= time.Minute {
		return "", fmt.Errorf("GitHub returned an unusable installation token or expiration")
	}
	c.token, c.tokenExpiry = grant.Token, grant.ExpiresAt
	return c.token, nil
}

// Resolve the actual API author once before accepting replies. This may differ
// from the human who authored an older review using a PAT.
func (c *githubClient) botUserID(ctx context.Context) (int64, error) {
	assertion, err := c.app.signedJWT(time.Now())
	if err != nil {
		return 0, fmt.Errorf("sign GitHub App assertion: %w", err)
	}
	var app struct {
		ID   int64
		Slug string
	}
	if err := c.authRequest(ctx, http.MethodGet, "/app", assertion, &app); err != nil {
		return 0, err
	}
	if strconv.FormatInt(app.ID, 10) != c.app.id || app.Slug == "" {
		return 0, fmt.Errorf("GitHub App identity did not match configuration")
	}
	bearer, err := c.accessToken(ctx)
	if err != nil {
		return 0, err
	}
	login := app.Slug + "[bot]"
	var user struct {
		ID          int64
		Login, Type string
	}
	if err := c.authRequest(ctx, http.MethodGet, "/users/"+url.PathEscape(login), bearer, &user); err != nil {
		return 0, err
	}
	if user.ID <= 0 || !strings.EqualFold(user.Login, login) || user.Type != "Bot" {
		return 0, fmt.Errorf("GitHub did not confirm the application's bot user")
	}
	return user.ID, nil
}

// These endpoints share the bounded, traced client and redirect policy.
// Credential exchange responses must never enter diagnostics or tool results.
func (c *githubClient) authRequest(ctx context.Context, method, path, bearer string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	setGitHubHeaders(req, bearer)
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub App authentication request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub App %s %s returned HTTP %d", method, path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.limits.ResponseBytes)+1))
	if err != nil || len(body) > c.limits.ResponseBytes || json.Unmarshal(body, dest) != nil {
		return fmt.Errorf("GitHub App authentication returned an invalid response")
	}
	return nil
}
