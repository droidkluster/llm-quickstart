package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
)

// jsonUnmarshal is a thin indirection so token.go (which avoids importing
// encoding/json directly for clarity) shares one decoder.
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// Server describes one MCP endpoint in the fleet.
type Server struct {
	Name         string // e.g. "k8s-mcp" — allowlist + logging key
	URL          string // full /mcp endpoint URL
	Audience     string // Authentik provider slug / client_id, e.g. "mcp-k8s"
	RequiresInit bool   // false for the JSON-response fleet servers
}

// Tool is one advertised MCP tool.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// ToolError wraps an MCP result with isError:true so callers can distinguish a
// tool-reported failure from a transport error.
type ToolError struct{ Text string }

func (e *ToolError) Error() string { return e.Text }

// Client is a minimal streamable-HTTP JSON-RPC MCP client. It mirrors the
// production TypeScript client (agent-core/src/mcp-client.ts): the fleet's
// JSON-response servers need no session or initialize handshake, but the
// single-event-SSE response framing is handled so the client is future-proof.
type Client struct {
	http   *http.Client
	tokens *TokenSource
	id     atomic.Int64
}

func NewClient(tokens *TokenSource, hc *http.Client) *Client {
	return &Client{http: hc, tokens: tokens}
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *Client) do(ctx context.Context, s Server, method string, params any) (json.RawMessage, error) {
	token, err := c.tokens.Token(ctx, s.Audience)
	if err != nil {
		return nil, err
	}
	reqBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.id.Add(1),
		"method":  method,
	}
	if params != nil {
		reqBody["params"] = params
	}
	buf, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: marshal %s: %w", s.Name, method, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("mcp %s: build %s: %w", s.Name, method, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: %s: %w", s.Name, method, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp %s: %s: %d: %s", s.Name, method, resp.StatusCode, excerpt(body, 300))
	}

	payload := body
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		payload = extractSSEData(body)
	}
	var rr rpcResponse
	if err := json.Unmarshal(payload, &rr); err != nil {
		return nil, fmt.Errorf("mcp %s: %s: decode: %w", s.Name, method, err)
	}
	if rr.Error != nil {
		return nil, fmt.Errorf("mcp %s: %s: rpc error %d: %s", s.Name, method, rr.Error.Code, rr.Error.Message)
	}
	return rr.Result, nil
}

// extractSSEData collects the `data:` lines of a single SSE message and joins
// them with newlines (the JSON-RPC body). It reads up to the first blank line
// following data, matching parseSingleSseResponse in the TS client.
func extractSSEData(body []byte) []byte {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var data [][]byte
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			if len(data) > 0 {
				break
			}
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			data = append(data, bytes.TrimSpace(line[len("data:"):]))
		}
	}
	return bytes.Join(data, []byte("\n"))
}

// Initialize performs the MCP initialize handshake. Only invoked when
// server.RequiresInit.
func (c *Client) Initialize(ctx context.Context, s Server) error {
	_, err := c.do(ctx, s, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "llm-quickstart-studio", "version": "1.0"},
	})
	return err
}

// ListTools calls JSON-RPC tools/list.
func (c *Client) ListTools(ctx context.Context, s Server) ([]Tool, error) {
	if s.RequiresInit {
		if err := c.Initialize(ctx, s); err != nil {
			return nil, err
		}
	}
	result, err := c.do(ctx, s, "tools/list", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(result, &out); err != nil {
		return nil, fmt.Errorf("mcp %s: tools/list: decode result: %w", s.Name, err)
	}
	return out.Tools, nil
}

// CallTool calls JSON-RPC tools/call and returns the result flattened to text.
// A result with isError:true is returned as ("", *ToolError).
func (c *Client) CallTool(ctx context.Context, s Server, tool string, args json.RawMessage) (string, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	result, err := c.do(ctx, s, "tools/call", map[string]any{
		"name":      tool,
		"arguments": args,
	})
	if err != nil {
		return "", err
	}
	text, isErr := flattenResult(result)
	if isErr {
		return "", &ToolError{Text: text}
	}
	return text, nil
}

// flattenResult concatenates the text content parts of an MCP tool result.
// When the result has no text content, the raw compact JSON is returned.
func flattenResult(result json.RawMessage) (text string, isError bool) {
	var r struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		return string(result), false
	}
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	if len(parts) == 0 {
		return string(result), r.IsError
	}
	return strings.Join(parts, "\n"), r.IsError
}
