package mcp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const refreshBeforeExpiry = 10 * time.Minute

// TokenSource mints and caches per-audience Authentik access tokens using the
// RFC 7523 client-assertion (jwt-bearer) flow, presenting the pod's projected
// ServiceAccount token as the client_assertion. It mirrors the proven
// getMcpToken helper (homesecretary-components agent-core/src/get-mcp-token.ts),
// including its two Authentik quirks: the token endpoint is GLOBAL (the
// per-slug path returns 405) and audience == provider slug == client_id.
type TokenSource struct {
	baseURL     string // Authentik base, no trailing slash
	saTokenPath string
	http        *http.Client
	now         func() time.Time

	mu    sync.Mutex
	cache map[string]cachedToken // key: audience
}

type cachedToken struct {
	token string
	exp   time.Time
}

// NewTokenSource constructs a TokenSource. authentikBaseURL may include a
// trailing slash (stripped). hc must be non-nil.
func NewTokenSource(authentikBaseURL, saTokenPath string, hc *http.Client) *TokenSource {
	return &TokenSource{
		baseURL:     strings.TrimRight(authentikBaseURL, "/"),
		saTokenPath: saTokenPath,
		http:        hc,
		now:         time.Now,
		cache:       make(map[string]cachedToken),
	}
}

// Token returns a valid access token for the audience, minting via RFC 7523
// client_credentials when the cache is empty or within refreshBeforeExpiry of
// expiry. Safe for concurrent use.
func (ts *TokenSource) Token(ctx context.Context, audience string) (string, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	if c, ok := ts.cache[audience]; ok && ts.now().Before(c.exp.Add(-refreshBeforeExpiry)) {
		return c.token, nil
	}

	// Re-read the SA token on every mint — projected tokens rotate.
	raw, err := os.ReadFile(ts.saTokenPath)
	if err != nil {
		return "", fmt.Errorf("mcp: read SA token %s: %w", ts.saTokenPath, err)
	}
	saToken := strings.TrimSpace(string(raw))

	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {saToken},
		"client_id":             {audience},
		"scope":                 {"openid"},
	}
	endpoint := ts.baseURL + "/application/o/token/"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("mcp: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := ts.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("mcp: token request for audience=%s: %w", audience, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// body is an error payload, not a token — safe to surface an excerpt.
		return "", fmt.Errorf("mcp: authentik %d for audience=%s: %s", resp.StatusCode, audience, excerpt(body, 200))
	}

	var data struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := jsonUnmarshal(body, &data); err != nil {
		return "", fmt.Errorf("mcp: decode token response for audience=%s: %w", audience, err)
	}
	if data.AccessToken == "" {
		return "", fmt.Errorf("mcp: empty access_token for audience=%s", audience)
	}
	exp := ts.now().Add(time.Duration(data.ExpiresIn) * time.Second)
	ts.cache[audience] = cachedToken{token: data.AccessToken, exp: exp}
	return data.AccessToken, nil
}

func excerpt(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n])
	}
	return string(b)
}
