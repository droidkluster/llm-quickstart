package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func writeSAToken(t *testing.T, contents string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "token")
	if err := os.WriteFile(p, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTokenMintFormAndCache(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/application/o/token/" {
			t.Errorf("path = %s, want /application/o/token/", r.URL.Path)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := r.PostForm.Get("grant_type"); got != "client_credentials" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.PostForm.Get("client_assertion_type"); got != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
			t.Errorf("client_assertion_type = %q", got)
		}
		if got := r.PostForm.Get("client_assertion"); got != "SA-TOKEN-XYZ" {
			t.Errorf("client_assertion = %q, want the SA token file contents", got)
		}
		if got := r.PostForm.Get("client_id"); got != "mcp-k8s" {
			t.Errorf("client_id = %q, want audience", got)
		}
		if got := r.PostForm.Get("scope"); got != "openid" {
			t.Errorf("scope = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "AT-1", "expires_in": 3600})
	}))
	defer srv.Close()

	ts := NewTokenSource(srv.URL+"/", writeSAToken(t, "SA-TOKEN-XYZ"), srv.Client())
	tok, err := ts.Token(context.Background(), "mcp-k8s")
	if err != nil {
		t.Fatal(err)
	}
	if tok != "AT-1" {
		t.Fatalf("token = %q", tok)
	}
	// Second call is a cache hit — zero HTTP.
	if _, err := ts.Token(context.Background(), "mcp-k8s"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("mint count = %d, want 1 (second call should hit cache)", calls.Load())
	}
}

func TestTokenRefreshWindow(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "AT", "expires_in": 3600})
	}))
	defer srv.Close()

	base := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	cur := base
	ts := NewTokenSource(srv.URL, writeSAToken(t, "s"), srv.Client())
	ts.now = func() time.Time { return cur }

	if _, err := ts.Token(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	// exp-11min → still valid, no re-mint.
	cur = base.Add(3600*time.Second - 11*time.Minute)
	if _, err := ts.Token(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("mint count = %d, want 1 at exp-11min", calls.Load())
	}
	// exp-9min → within refresh window, re-mint.
	cur = base.Add(3600*time.Second - 9*time.Minute)
	if _, err := ts.Token(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("mint count = %d, want 2 at exp-9min", calls.Load())
	}
}

func TestTokenErrorHidesSAToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	defer srv.Close()

	ts := NewTokenSource(srv.URL, writeSAToken(t, "SUPER-SECRET-SA"), srv.Client())
	_, err := ts.Token(context.Background(), "mcp-k8s")
	if err == nil {
		t.Fatal("want error")
	}
	if got := err.Error(); !contains(got, "400") || !contains(got, "mcp-k8s") {
		t.Errorf("error should name status + audience: %q", got)
	}
	if contains(err.Error(), "SUPER-SECRET-SA") {
		t.Errorf("error leaked the SA token: %q", err.Error())
	}
}

func TestTokenPerAudienceIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "AT-" + r.PostForm.Get("client_id"), "expires_in": 3600})
	}))
	defer srv.Close()

	ts := NewTokenSource(srv.URL, writeSAToken(t, "s"), srv.Client())
	a, _ := ts.Token(context.Background(), "aud-a")
	b, _ := ts.Token(context.Background(), "aud-b")
	if a != "AT-aud-a" || b != "AT-aud-b" {
		t.Fatalf("per-audience tokens wrong: a=%q b=%q", a, b)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
