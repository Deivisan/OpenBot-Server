// Package mcp is the host's own MCP bridge (Bun LocalMcpBridge,
// src/backend/local-mcp-bridge.ts, fork pin e65d5921e7): an
// in-process Streamable HTTP MCP server on 127.0.0.1 that advertises
// the host's dynamic tools — the `openbot` namespace — to the ACP
// agent. The agent reaches it through the `mcpServers` list of
// `session/new` (see acp.MCPServer); a call to one of its tools
// arrives here as `tools/call` and is dispatched to the tool's Go
// handler, which runs the host logic directly. There is no separate
// MCP server process and no user-configured server involved: the
// bridge only serves the tools the host implements.
//
// Authentication is one random bearer token per bridge (Bun mints
// one token per route, 32 random bytes, base64url), sent as the
// Authorization header of the session/new server entry. The server
// only listens on loopback and only serves POST /mcp.
package mcp
