package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syntax922/llm-quickstart/mcp"
)

// fakeMCP returns a test server that answers tools/list with the given tool
// names and tools/call with a fixed body.
func fakeMCP(t *testing.T, toolNames []string, callText string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.Method {
		case "tools/list":
			tools := make([]map[string]any, 0, len(toolNames))
			for _, n := range toolNames {
				tools = append(tools, map[string]any{"name": n, "description": "desc of " + n})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1, "result": map[string]any{"tools": tools},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": callText}}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{}})
		}
	}))
}

func testRegistry(t *testing.T, servers []mcp.Server, maxBytes int) *mcpRegistry {
	t.Helper()
	dir := t.TempDir()
	saPath := filepath.Join(dir, "token")
	_ = os.WriteFile(saPath, []byte("sa"), 0o600)
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "AT", "expires_in": 3600})
	}))
	t.Cleanup(authSrv.Close)
	ts := mcp.NewTokenSource(authSrv.URL, saPath, authSrv.Client())
	return &mcpRegistry{
		client:         mcp.NewClient(ts, authSrv.Client()),
		servers:        servers,
		ttl:            5 * time.Minute,
		maxResultBytes: maxBytes,
		bindings:       map[string]mcpBinding{},
	}
}

func TestFailClosedDiscovery(t *testing.T) {
	srv := fakeMCP(t, []string{"list_pods", "rollout_restart", "made_up_tool"}, "ok")
	defer srv.Close()
	r := testRegistry(t, []mcp.Server{{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}}, 32768)

	defs := r.ToolDefs(context.Background())
	if len(defs) != 1 || defs[0].Function.Name != "k8s_list_pods" {
		t.Fatalf("defs = %+v, want only k8s_list_pods", defs)
	}
	if _, ok := r.Lookup("k8s_rollout_restart"); ok {
		t.Error("mutation tool must not be dispatchable")
	}
	if _, ok := r.Lookup("rollout_restart"); ok {
		t.Error("un-namespaced mutation tool must not be dispatchable")
	}
	if _, ok := r.Lookup("k8s_made_up_tool"); ok {
		t.Error("non-allowlisted advertised tool must not be dispatchable")
	}
}

func TestAllowlistHygiene(t *testing.T) {
	for _, m := range mcpKnownMutationTools {
		for server, allow := range mcpReadOnlyAllowlist {
			if allow[m] {
				t.Errorf("mutation tool %q leaked into %s allowlist", m, server)
			}
		}
	}
}

func TestNamespacingAndSchemaPassthrough(t *testing.T) {
	srv := fakeMCP(t, []string{"find_tasks"}, "ok")
	defer srv.Close()
	r := testRegistry(t, []mcp.Server{{Name: "homesecretary-state-mcp", URL: srv.URL, Audience: "mcp-homesecretary-state"}}, 32768)

	defs := r.ToolDefs(context.Background())
	if len(defs) != 1 {
		t.Fatalf("defs = %+v", defs)
	}
	d := defs[0]
	if d.Function.Name != "hs_find_tasks" {
		t.Errorf("name = %q, want hs_find_tasks", d.Function.Name)
	}
	if !strings.HasPrefix(d.Function.Description, "[homesecretary-state-mcp] ") {
		t.Errorf("description missing server prefix: %q", d.Function.Description)
	}
}

func TestTruncation(t *testing.T) {
	big := strings.Repeat("x", 5000)
	srv := fakeMCP(t, []string{"list_pods"}, big)
	defer srv.Close()
	r := testRegistry(t, []mcp.Server{{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}}, 1000)

	_ = r.ToolDefs(context.Background())
	resp := r.Execute(context.Background(), "k8s_list_pods", nil)
	if resp.Error != "" {
		t.Fatalf("unexpected error: %s", resp.Error)
	}
	if len(resp.Content) <= 1000 {
		t.Fatalf("content len = %d, want > cap (cap + marker)", len(resp.Content))
	}
	if !strings.Contains(resp.Content, "truncated") {
		t.Error("truncation marker missing")
	}
}

func TestServerDownDegradation(t *testing.T) {
	up := fakeMCP(t, []string{"list_pods"}, "ok")
	defer up.Close()
	// A closed server → connection refused.
	down := fakeMCP(t, []string{"find_tasks"}, "ok")
	downURL := down.URL
	down.Close()

	r := testRegistry(t, []mcp.Server{
		{Name: "k8s-mcp", URL: up.URL, Audience: "mcp-k8s"},
		{Name: "homesecretary-state-mcp", URL: downURL, Audience: "mcp-homesecretary-state"},
	}, 32768)

	defs := r.ToolDefs(context.Background())
	if len(defs) != 1 || defs[0].Function.Name != "k8s_list_pods" {
		t.Fatalf("want only the live server's tool, got %+v", defs)
	}
}

func TestExecuteRejectsNonObjectArgs(t *testing.T) {
	srv := fakeMCP(t, []string{"list_pods"}, "ok")
	defer srv.Close()
	r := testRegistry(t, []mcp.Server{{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}}, 32768)
	_ = r.ToolDefs(context.Background())

	resp := r.Execute(context.Background(), "k8s_list_pods", json.RawMessage(`"a string"`))
	if resp.Error == "" || !strings.Contains(resp.Error, "JSON object") {
		t.Fatalf("want JSON-object error, got %+v", resp)
	}
}

func TestExecuteUnknownTool(t *testing.T) {
	r := testRegistry(t, nil, 32768)
	resp := r.Execute(context.Background(), "k8s_nonsense", nil)
	if resp.Error == "" || !strings.Contains(resp.Error, "unknown tool") {
		t.Fatalf("want unknown-tool error, got %+v", resp)
	}
}

func TestExecuteToolDispatchIntegration(t *testing.T) {
	srv := fakeMCP(t, []string{"list_pods"}, "POD-OK")
	defer srv.Close()
	r := testRegistry(t, []mcp.Server{{Name: "k8s-mcp", URL: srv.URL, Audience: "mcp-k8s"}}, 32768)
	_ = r.ToolDefs(context.Background())

	prev := mcpTools
	mcpTools = r
	defer func() { mcpTools = prev }()

	// MCP tool routes through the executeTool default branch.
	resp := executeTool("k8s_list_pods", json.RawMessage(`{}`))
	if resp.Error != "" || resp.Content != "POD-OK" {
		t.Fatalf("MCP dispatch failed: %+v", resp)
	}
	// Unknown tool still errors, with no registry match.
	if got := executeTool("does_not_exist", nil); got.Error == "" {
		t.Error("unknown tool should error")
	}
}
