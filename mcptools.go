package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/syntax922/llm-quickstart/mcp"
)

// ── Config ──────────────────────────────────────────────────
// MCP tools are active iff AUTHENTIK_BASE_URL is set and MCP_TOOLS_DISABLED is
// not truthy. When inactive, /studio behaves byte-identically to today
// (web_search + fetch_page only), so the image is safe to deploy BEFORE the
// Authentik client registration for this pod's SA lands.

func isTrue(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func envIntOrDefault(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// ── Server registry + fail-closed allowlist ─────────────────
// SAFETY BOUNDARY (mirrors ev-9d9-read-executor READ_ONLY_TOOLS): a tool NOT in
// this map can never enter the tool list the browser sees and can never be
// dispatched — the intersection is taken on BOTH sides (server must advertise
// AND allowlist must contain). Mutations stay on the proposal/approval path.
var mcpReadOnlyAllowlist = map[string]map[string]bool{
	"k8s-mcp": setOf(
		"list_pods", "list_deployments", "list_kustomizations",
		"get_events", "get_pod_logs", "cluster_summary", "tailscale_status",
		"list_services", "list_nodes", "prom_query", "active_alerts",
	),
	"homesecretary-state-mcp": setOf(
		"find_tasks", "task_chain_for", "task_side_effects_for",
		"dlq_summary", "recent_canary_runs", "recent_cluster_health",
		"subscription_status", "operator_preferences", "recent_conversations",
		"find_proposal_by_discord_message",
	),
}

// mcpKnownMutationTools exists ONLY so a unit test can assert these never
// intersect the allowlist (ports the read-tools.ts invariant test).
var mcpKnownMutationTools = []string{"rollout_restart"}

var mcpToolPrefix = map[string]string{
	"k8s-mcp":                 "k8s_",
	"homesecretary-state-mcp": "hs_",
}

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

type mcpBinding struct {
	server       mcp.Server
	upstreamName string
}

type mcpRegistry struct {
	client         *mcp.Client
	servers        []mcp.Server
	ttl            time.Duration
	maxResultBytes int

	mu        sync.RWMutex
	defs      []ToolDefinition
	bindings  map[string]mcpBinding
	fetchedAt time.Time
	fetching  sync.Mutex // single-flight guard around refresh
}

// mcpTools is nil when MCP is disabled.
var mcpTools *mcpRegistry

func newMCPRegistry(authentikBase string) *mcpRegistry {
	ts := mcp.NewTokenSource(
		authentikBase,
		envOrDefault("MCP_SA_TOKEN_FILE", "/var/run/secrets/kubernetes.io/serviceaccount/token"),
		&http.Client{Timeout: time.Duration(envIntOrDefault("MCP_HTTP_TIMEOUT_SECONDS", 30)) * time.Second},
	)
	client := mcp.NewClient(ts, &http.Client{Timeout: time.Duration(envIntOrDefault("MCP_HTTP_TIMEOUT_SECONDS", 30)) * time.Second})
	return &mcpRegistry{
		client: client,
		servers: []mcp.Server{
			{Name: "k8s-mcp", URL: envOrDefault("MCP_K8S_URL", "http://k8s-mcp.claude-orchestrator.svc.cluster.local:8080/mcp"), Audience: "mcp-k8s"},
			{Name: "homesecretary-state-mcp", URL: envOrDefault("MCP_STATE_URL", "http://homesecretary-state-mcp.claude-orchestrator.svc.cluster.local:8080/mcp"), Audience: "mcp-homesecretary-state"},
		},
		ttl:            time.Duration(envIntOrDefault("MCP_DISCOVERY_TTL_SECONDS", 300)) * time.Second,
		maxResultBytes: envIntOrDefault("MCP_TOOL_RESULT_MAX_BYTES", 32768),
		bindings:       map[string]mcpBinding{},
	}
}

// now is injectable for tests.
var mcpNow = time.Now

// ToolDefs returns cached studio-facing defs, refreshing (best-effort) when
// older than ttl. Refresh is fail-soft per server; never returns an error.
func (r *mcpRegistry) ToolDefs(ctx context.Context) []ToolDefinition {
	r.mu.RLock()
	fresh := !r.fetchedAt.IsZero() && mcpNow().Sub(r.fetchedAt) < r.ttl
	defs := r.defs
	r.mu.RUnlock()
	if fresh {
		return defs
	}
	r.refresh(ctx)
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.defs
}

func (r *mcpRegistry) refresh(ctx context.Context) {
	// Single-flight: one refresh at a time; others fall through to the cache.
	if !r.fetching.TryLock() {
		return
	}
	defer r.fetching.Unlock()

	// Re-check freshness now that we hold the refresh lock.
	r.mu.RLock()
	stillStale := r.fetchedAt.IsZero() || mcpNow().Sub(r.fetchedAt) >= r.ttl
	r.mu.RUnlock()
	if !stillStale {
		return
	}

	var newDefs []ToolDefinition
	newBindings := map[string]mcpBinding{}
	for _, s := range r.servers {
		allow := mcpReadOnlyAllowlist[s.Name]
		tools, err := r.client.ListTools(ctx, s)
		if err != nil {
			log.Printf("[mcp] discovery skipped server=%s: %v", s.Name, err)
			continue // fail-soft: this server's tools are absent this cycle
		}
		for _, t := range tools {
			if !allow[t.Name] {
				continue
			}
			studioName := mcpToolPrefix[s.Name] + t.Name
			desc := t.Description
			if strings.TrimSpace(desc) == "" {
				desc = "Read-only tool on " + s.Name
			}
			params := t.InputSchema
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			newDefs = append(newDefs, ToolDefinition{
				Type: "function",
				Function: FunctionDef{
					Name:        studioName,
					Description: "[" + s.Name + "] " + desc,
					Parameters:  params,
				},
			})
			newBindings[studioName] = mcpBinding{server: s, upstreamName: t.Name}
		}
	}
	sort.Slice(newDefs, func(i, j int) bool { return newDefs[i].Function.Name < newDefs[j].Function.Name })

	r.mu.Lock()
	r.defs = newDefs
	r.bindings = newBindings
	r.fetchedAt = mcpNow()
	r.mu.Unlock()
}

// Lookup resolves a studio-facing tool name; ok==false for anything that did
// not come out of the allowlisted discovery (fail-closed dispatch gate).
func (r *mcpRegistry) Lookup(name string) (mcpBinding, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.bindings[name]
	return b, ok
}

// Execute runs one MCP tool call end-to-end: Lookup → CallTool → flatten →
// truncate → ToolCallResponse.
func (r *mcpRegistry) Execute(ctx context.Context, name string, args json.RawMessage) ToolCallResponse {
	binding, ok := r.Lookup(name)
	if !ok {
		return ToolCallResponse{Name: name, Error: fmt.Sprintf("unknown tool: %s", name)}
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) || firstNonSpace(args) != '{' {
		return ToolCallResponse{Name: name, Error: "arguments must be a JSON object"}
	}

	start := mcpNow()
	text, err := r.client.CallTool(ctx, binding.server, binding.upstreamName, args)
	dur := mcpNow().Sub(start)
	if err != nil {
		var te *mcp.ToolError
		if errors.As(err, &te) {
			log.Printf("[tool] mcp server=%s tool=%s args_bytes=%d dur=%s result=tool_error", binding.server.Name, binding.upstreamName, len(args), dur)
			return ToolCallResponse{Name: name, Error: truncate(te.Text, 2000)}
		}
		log.Printf("[tool] mcp server=%s tool=%s args_bytes=%d dur=%s err=%v", binding.server.Name, binding.upstreamName, len(args), dur, err)
		return ToolCallResponse{Name: name, Error: err.Error()}
	}

	if len(text) > r.maxResultBytes {
		text = text[:r.maxResultBytes] + fmt.Sprintf("\n\n[Result truncated at %d bytes — narrow the query (namespace, label selector, tail lines) and retry]", r.maxResultBytes)
	}
	log.Printf("[tool] mcp server=%s tool=%s args_bytes=%d dur=%s result_bytes=%d", binding.server.Name, binding.upstreamName, len(args), dur, len(text))
	return ToolCallResponse{Name: name, Content: text}
}

func firstNonSpace(b []byte) byte {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			return c
		}
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
