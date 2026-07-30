package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stubTokens(t *testing.T, srvURL string) *TokenSource {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "token")
	_ = os.WriteFile(p, []byte("sa"), 0o600)
	// A token source pointed at a handler that always returns a token.
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "AT", "expires_in": 3600})
	}))
	t.Cleanup(authSrv.Close)
	return NewTokenSource(authSrv.URL, p, authSrv.Client())
}

func TestListToolsPlainJSON(t *testing.T) {
	var gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"list_pods","description":"d","inputSchema":{"type":"object"}}]}}`))
	}))
	defer srv.Close()

	c := NewClient(stubTokens(t, srv.URL), srv.Client())
	tools, err := c.ListTools(context.Background(), Server{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Name != "list_pods" {
		t.Fatalf("tools = %+v", tools)
	}
	if gotAuth != "Bearer AT" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if !strings.Contains(gotAccept, "text/event-stream") {
		t.Errorf("Accept must include text/event-stream: %q", gotAccept)
	}
}

func TestListToolsSSEFramed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[{\"name\":\"find_tasks\"}]}}\n\n"))
	}))
	defer srv.Close()

	c := NewClient(stubTokens(t, srv.URL), srv.Client())
	tools, err := c.ListTools(context.Background(), Server{Name: "homesecretary-state-mcp", URL: srv.URL, Audience: "mcp-homesecretary-state"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Name != "find_tasks" {
		t.Fatalf("SSE-framed tools = %+v", tools)
	}
}

func TestCallToolTextConcat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"A"},{"type":"text","text":"B"}]}}`))
	}))
	defer srv.Close()

	c := NewClient(stubTokens(t, srv.URL), srv.Client())
	text, err := c.CallTool(context.Background(), Server{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}, "list_pods", nil)
	if err != nil {
		t.Fatal(err)
	}
	if text != "A\nB" {
		t.Fatalf("text = %q", text)
	}
}

func TestCallToolIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"boom"}]}}`))
	}))
	defer srv.Close()

	c := NewClient(stubTokens(t, srv.URL), srv.Client())
	_, err := c.CallTool(context.Background(), Server{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}, "list_pods", nil)
	te, ok := err.(*ToolError)
	if !ok {
		t.Fatalf("err type = %T, want *ToolError", err)
	}
	if te.Text != "boom" {
		t.Errorf("ToolError.Text = %q", te.Text)
	}
}

func TestCallToolNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte("nope"))
	}))
	defer srv.Close()

	c := NewClient(stubTokens(t, srv.URL), srv.Client())
	_, err := c.CallTool(context.Background(), Server{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}, "list_pods", nil)
	if err == nil || !strings.Contains(err.Error(), "k8s-mcp") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want error naming server + status, got %v", err)
	}
}

func TestCallToolContentFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"data":42}}`))
	}))
	defer srv.Close()

	c := NewClient(stubTokens(t, srv.URL), srv.Client())
	text, err := c.CallTool(context.Background(), Server{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}, "x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "42") {
		t.Fatalf("fallback should return raw JSON, got %q", text)
	}
}

func TestInitializeOnlyWhenRequired(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Method string `json:"method"`
		}
		dec := json.NewDecoder(r.Body)
		_ = dec.Decode(&body)
		methods = append(methods, body.Method)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`))
	}))
	defer srv.Close()

	c := NewClient(stubTokens(t, srv.URL), srv.Client())
	if _, err := c.ListTools(context.Background(), Server{Name: "k8s-mcp", URL: srv.URL, Audience: "a", RequiresInit: true}); err != nil {
		t.Fatal(err)
	}
	if len(methods) == 0 || methods[0] != "initialize" {
		t.Fatalf("RequiresInit should call initialize first, saw %v", methods)
	}
}
