// Package mcp is a minimal, stdlib-only client for the Model Context
// Protocol servers in the droidkluster fleet, used by the /studio backend
// to execute read-only tools server-side.
//
// Security contract:
//   - Credentials never leave the process. Tokens are minted from the pod's
//     projected ServiceAccount token (RFC 7523 client-assertion) and attached
//     as Authorization headers to in-cluster MCP calls. The browser never sees
//     the SA token, the Authentik access token, or any MCP URL.
//   - This package performs NO authorization. It will call whatever tool name
//     it is handed. Callers MUST gate tool names against a fail-closed
//     allowlist before invoking CallTool (see mcptools.go).
package mcp
