package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// Tool is one host tool the bridge advertises (Bun DynamicToolDefinition,
// src/backend/local-mcp-bridge.ts): the name the agent calls, the
// description it reads, the JSON Schema of its arguments, and the Go
// handler that runs it. Call returns the value the agent reads back
// (marshalled to JSON text); a returned error becomes a tool failure
// (isError) with the error text.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Call        func(ctx context.Context, args map[string]any) (any, error)
}

// Server is one bridge route: the `openbot` namespace served as an
// MCP server over Streamable HTTP on loopback (Bun LocalMcpBridge
// createSession, one route per namespace). It serves only POST /mcp
// and only to callers bearing its token.
type Server struct {
	namespace string
	version   string
	tools     []Tool
	byName    map[string]Tool
	logf      func(format string, args ...any)

	mu       sync.Mutex
	listener net.Listener
	token    string
	closed   bool
	// identity, when enabled, resolves per-turn tokens to agent
	// identities (mcp_identity.go); nil = shared-token-only mode.
	identity *IdentityRegistry
}

// New builds a bridge for one namespace. version is the serverInfo
// version the agent sees (the daemon passes its own version);
// logf is nil-safe.
func New(namespace, version string, tools []Tool, logf func(format string, args ...any)) *Server {
	byName := make(map[string]Tool, len(tools))
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	if version == "" {
		version = "0.1.0"
	}
	return &Server{namespace: namespace, version: version, tools: tools, byName: byName, logf: logf}
}

// protocolVersions the bridge answers in initialize (Bun's SDK
// negotiates the same way: it echoes the client's version when it
// knows it, else its latest).
var protocolVersions = map[string]bool{
	"2025-06-18": true,
	"2025-03-26": true,
	"2024-11-05": true,
}

const latestProtocolVersion = "2025-06-18"

// Listen starts the loopback server, once. The port is ephemeral:
// the agent learns it from the session/new server entry, never from
// a fixed port.
func (s *Server) Listen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("mcp: bridge closed")
	}
	if s.listener != nil {
		return nil
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return fmt.Errorf("mcp: bearer token: %w", err)
	}
	s.token = base64.RawURLEncoding.EncodeToString(token)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("mcp: listen: %w", err)
	}
	s.listener = ln
	go func() {
		_ = http.Serve(ln, s.UiBlockFinalHandler())
	}()
	return nil
}

// Servers is the session/new entry for this bridge (Bun
// LocalMcpSession.servers): one http server with the bearer token.
// It listens lazily; a listen failure returns nil, so the session
// keeps its honest empty mcpServers list.
func (s *Server) Servers() []acp.MCPServer {
	if err := s.Listen(); err != nil {
		if s.logf != nil {
			s.logf("mcp: bridge did not listen: %v", err)
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return []acp.MCPServer{{
		Type: "http",
		Name: s.namespace,
		URL:  "http://" + s.listener.Addr().String() + "/mcp",
		Headers: []acp.MCPHeader{
			{Name: "Authorization", Value: "Bearer " + s.token},
		},
	}}
}

// Close stops the listener. In-flight calls finish on their own
// HTTP connections; the token dies with the server.
func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.listener == nil {
		return nil
	}
	return s.listener.Close()
}

// ServeHTTP answers one MCP request. Only POST /mcp exists; anything
// else is 404 (405 for a wrong method on /mcp). A missing or wrong
// bearer token is 401 — Bun refuses without-header, wrong-scheme and
// wrong-token the same way at the route.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	token := s.token
	s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		s.writeError(w, nil, -32700, "Parse error")
		return
	}
	var raw map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil {
		s.writeError(w, nil, -32700, "Parse error")
		return
	}
	// A batch is not a single request: the MCP spec allows it, but
	// the agent sends one request per POST and the bridge answers
	// one response per POST.
	if raw == nil {
		s.writeError(w, nil, -32600, "Invalid Request")
		return
	}
	id, hasID := raw["id"]
	method, _ := raw["method"].(string)
	if method == "" {
		s.writeError(w, id, -32600, "Invalid Request")
		return
	}
	if !hasID {
		// A notification needs no answer (Bun's SDK answers 202
		// with an empty body); only initialized is expected.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, code, message := s.dispatch(r.Context(), method, raw["params"])
	if code != 0 {
		s.writeError(w, id, code, message)
		return
	}
	s.writeResult(w, id, result)
}

// dispatch runs one MCP method. It returns the result, or a JSON-RPC
// error code and message.
func (s *Server) dispatch(ctx context.Context, method string, params any) (any, int, string) {
	switch method {
	case "initialize":
		return s.initialize(params), 0, ""
	case "ping":
		return map[string]any{}, 0, ""
	case "tools/list":
		return map[string]any{"tools": s.toolList()}, 0, ""
	case "tools/call":
		return s.callTool(ctx, params)
	default:
		return nil, -32601, "Method not found"
	}
}

// initialize answers the MCP handshake: it echoes the client's
// protocol version when known, else the latest, and advertises
// only the tools capability (Bun's SDK answers the same shape;
// no prompts, resources or logging).
func (s *Server) initialize(params any) map[string]any {
	version := latestProtocolVersion
	if p, ok := params.(map[string]any); ok {
		if v, ok := p["protocolVersion"].(string); ok && protocolVersions[v] {
			version = v
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "openbot", "version": s.version},
	}
}

// toolList is the tools/list answer: every tool the bridge serves,
// with its input schema (Bun lists the whole namespace).
func (s *Server) toolList() []any {
	out := make([]any, 0, len(s.tools))
	for _, tool := range s.tools {
		schema := tool.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"name":        tool.Name,
			"description": tool.Description,
			"inputSchema": schema,
		})
	}
	return out
}

// callTool runs one tools/call: the tool must be advertised, and
// its arguments must be an object. The answer is the MCP
// CallToolResult shape — the handler's value as one text block,
// or isError with the failure text (Bun's bridge turns the
// router's DynamicToolResult into the same shape).
func (s *Server) callTool(ctx context.Context, params any) (any, int, string) {
	p, ok := params.(map[string]any)
	if !ok {
		return nil, -32602, "Invalid params"
	}
	name, _ := p["name"].(string)
	tool, ok := s.byName[name]
	if !ok {
		return nil, -32602, fmt.Sprintf("Unknown tool %s.", name)
	}
	args, _ := p["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
	}
	value, err := tool.Call(ctx, args)
	if err != nil {
		return map[string]any{
			"content": []any{map[string]any{"type": "text", "text": err.Error()}},
			"isError": true,
		}, 0, ""
	}
	text := ""
	if value != nil {
		raw, err := json.Marshal(value)
		if err != nil {
			return map[string]any{
				"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				"isError": true,
			}, 0, ""
		}
		text = string(raw)
	}
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
	}, 0, ""
}

func (s *Server) writeResult(w http.ResponseWriter, id any, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func (s *Server) writeError(w http.ResponseWriter, id any, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}
