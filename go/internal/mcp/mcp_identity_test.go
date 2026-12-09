package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

const mcpIdentityWhoamiBody = `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`

// mcpIdentityTestServer starts a bridge with one whoami tool that
// answers with the identity its Call context carries, and returns
// the bridge (already listening, so the shared token is minted).
func mcpIdentityTestServer(t *testing.T) *Server {
	t.Helper()
	s := New("openbot", "test", []Tool{{
		Name:        "whoami",
		Description: "Report the calling agent the context carries.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Call: func(ctx context.Context, _ map[string]any) (any, error) {
			return map[string]any{"agent": AgentIDFromContext(ctx)}, nil
		},
	}}, t.Logf)
	if err := s.Listen(); err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// mcpSharedBearer returns the bridge's shared bearer token (the one
// Servers() announces) — the token that must carry NO identity.
func mcpSharedBearer(t *testing.T, s *Server) string {
	t.Helper()
	for _, header := range s.Servers()[0].Headers {
		if header.Name == "Authorization" {
			return strings.TrimPrefix(header.Value, "Bearer ")
		}
	}
	t.Fatal("no bearer token in the server entry")
	return ""
}

// mcpWhoamiAgent extracts the agent the whoami tool reported.
func mcpWhoamiAgent(t *testing.T, body map[string]any) string {
	t.Helper()
	result, _ := body["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v, want one text block", content)
	}
	block, _ := content[0].(map[string]any)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(block["text"].(string)), &decoded); err != nil {
		t.Fatalf("text is not JSON: %v", err)
	}
	agent, _ := decoded["agent"].(string)
	return agent
}

func TestIdentityRegistryIssueResolveRevoke(t *testing.T) {
	registry := NewIdentityRegistry()
	if got := registry.Resolve("never-issued"); got != "" {
		t.Fatalf("unknown token resolves to %q, want \"\"", got)
	}
	if got := registry.Resolve(""); got != "" {
		t.Fatalf("empty token resolves to %q, want \"\"", got)
	}

	tokenA, err := registry.Issue("agent-a")
	if err != nil {
		t.Fatalf("issue agent-a: %v", err)
	}
	tokenB, err := registry.Issue("agent-b")
	if err != nil {
		t.Fatalf("issue agent-b: %v", err)
	}
	if tokenA == "" || tokenB == "" || tokenA == tokenB {
		t.Fatalf("tokens %q / %q, want two distinct non-empty tokens", tokenA, tokenB)
	}
	if got := registry.Resolve(tokenA); got != "agent-a" {
		t.Fatalf("resolve tokenA = %q, want agent-a", got)
	}
	if got := registry.Resolve(tokenB); got != "agent-b" {
		t.Fatalf("resolve tokenB = %q, want agent-b", got)
	}
	if got := registry.Len(); got != 2 {
		t.Fatalf("len = %d, want 2", got)
	}

	// Turn end: revoke kills exactly that token.
	registry.Revoke(tokenA)
	if got := registry.Resolve(tokenA); got != "" {
		t.Fatalf("revoked token resolves to %q, want \"\"", got)
	}
	if got := registry.Resolve(tokenB); got != "agent-b" {
		t.Fatalf("sibling token after revoke = %q, want agent-b", got)
	}
	// Double revoke and unknown revoke are harmless no-ops.
	registry.Revoke(tokenA)
	registry.Revoke("never-issued")
	registry.Revoke("")
	if got := registry.Len(); got != 1 {
		t.Fatalf("len after revokes = %d, want 1", got)
	}

	registry.RevokeAll()
	if got := registry.Resolve(tokenB); got != "" {
		t.Fatalf("token after RevokeAll resolves to %q, want \"\"", got)
	}
	if got := registry.Len(); got != 0 {
		t.Fatalf("len after RevokeAll = %d, want 0", got)
	}
}

func TestIdentityRegistryRefusesEmptyAgent(t *testing.T) {
	registry := NewIdentityRegistry()
	token, err := registry.Issue("")
	if err == nil {
		t.Fatal("issue for empty agent id: want an error, got none")
	}
	if token != "" {
		t.Fatalf("token = %q, want \"\" on refusal", token)
	}
	if got := registry.Len(); got != 0 {
		t.Fatalf("len = %d, want 0 (nothing issued)", got)
	}
}

func TestIdentityRegistryNilReceiver(t *testing.T) {
	var registry *IdentityRegistry
	if got := registry.Resolve("anything"); got != "" {
		t.Fatalf("nil registry resolve = %q, want \"\"", got)
	}
	if _, err := registry.Issue("agent-a"); err == nil {
		t.Fatal("nil registry issue: want an error, got none")
	}
	registry.Revoke("anything") // must not panic
	registry.RevokeAll()        // must not panic
	if got := registry.Len(); got != 0 {
		t.Fatalf("nil registry len = %d, want 0", got)
	}
}

func TestIdentityRegistryConcurrentUse(t *testing.T) {
	registry := NewIdentityRegistry()
	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := registry.Issue("agent-a")
			if err != nil {
				t.Errorf("issue: %v", err)
				return
			}
			if got := registry.Resolve(token); got != "agent-a" {
				t.Errorf("resolve own token = %q, want agent-a", got)
			}
			registry.Revoke(token)
			if got := registry.Resolve(token); got != "" {
				t.Errorf("revoked token resolves to %q, want \"\"", got)
			}
		}()
	}
	wg.Wait()
	if got := registry.Len(); got != 0 {
		t.Fatalf("len after workers = %d, want 0", got)
	}
}

func TestAgentIdentityContextCarrier(t *testing.T) {
	base := context.Background()
	if got := AgentIDFromContext(base); got != "" {
		t.Fatalf("bare context agent = %q, want \"\"", got)
	}
	if got := AgentIdentityResolver(base); got != "" {
		t.Fatalf("bare resolver = %q, want \"\"", got)
	}

	ctx := WithAgentIdentity(base, "agent-a")
	if got := AgentIDFromContext(ctx); got != "agent-a" {
		t.Fatalf("carried agent = %q, want agent-a", got)
	}
	if got := AgentIdentityResolver(ctx); got != "agent-a" {
		t.Fatalf("resolver = %q, want agent-a", got)
	}
	// An empty id never clobbers a resolved identity.
	if got := AgentIDFromContext(WithAgentIdentity(ctx, "")); got != "agent-a" {
		t.Fatalf("after empty wrap agent = %q, want agent-a preserved", got)
	}
	// Nil contexts never panic and resolve to "".
	if got := AgentIDFromContext(nil); got != "" {
		t.Fatalf("nil context agent = %q, want \"\"", got)
	}
	if got := AgentIdentityResolver(nil); got != "" {
		t.Fatalf("nil context resolver = %q, want \"\"", got)
	}
	if got := AgentIDFromContext(WithAgentIdentity(nil, "agent-b")); got != "agent-b" {
		t.Fatalf("nil-base wrap agent = %q, want agent-b", got)
	}
}

func TestAgentIdentityResolverWithFakeToolCall(t *testing.T) {
	tool := Tool{
		Name: "probe",
		Call: func(ctx context.Context, _ map[string]any) (any, error) {
			return map[string]any{"resolved": AgentIdentityResolver(ctx)}, nil
		},
	}
	value, err := tool.Call(WithAgentIdentity(context.Background(), "agent-x"), nil)
	if err != nil {
		t.Fatalf("call with identity: %v", err)
	}
	if got := value.(map[string]any)["resolved"]; got != "agent-x" {
		t.Fatalf("resolved = %v, want agent-x from the call context", got)
	}
	value, err = tool.Call(context.Background(), nil)
	if err != nil {
		t.Fatalf("call without identity: %v", err)
	}
	if got := value.(map[string]any)["resolved"]; got != "" {
		t.Fatalf("resolved without identity = %v, want \"\" (refuse)", got)
	}
}

func TestServersForAgentMintsPerTurnToken(t *testing.T) {
	s := mcpIdentityTestServer(t)
	shared := mcpSharedBearer(t, s)

	servers, token, err := s.ServersForAgent("agent-a")
	if err != nil {
		t.Fatalf("servers for agent: %v", err)
	}
	if len(servers) != 1 {
		t.Fatalf("servers = %d, want 1", len(servers))
	}
	entry := servers[0]
	if entry.Type != "http" || entry.Name != "openbot" {
		t.Fatalf("entry = %+v, want http/openbot like Servers()", entry)
	}
	if !strings.HasPrefix(entry.URL, "http://127.0.0.1:") || !strings.HasSuffix(entry.URL, "/mcp") {
		t.Fatalf("url = %q, want the loopback /mcp url", entry.URL)
	}
	if token == "" {
		t.Fatal("returned token is empty")
	}
	if token == shared {
		t.Fatal("per-turn token equals the shared bridge token")
	}
	if len(entry.Headers) != 1 || entry.Headers[0].Name != "Authorization" ||
		entry.Headers[0].Value != "Bearer "+token {
		t.Fatalf("headers = %+v, want exactly the per-turn bearer", entry.Headers)
	}
	// The shared token must not leak through this entry anywhere.
	if strings.Contains(entry.URL, shared) || strings.Contains(entry.Headers[0].Value, shared) {
		t.Fatal("per-turn entry leaks the shared bridge token")
	}
	registry := s.IdentityRegistry()
	if registry == nil {
		t.Fatal("ServersForAgent did not enable the registry")
	}
	if got := registry.Resolve(token); got != "agent-a" {
		t.Fatalf("resolve per-turn token = %q, want agent-a", got)
	}

	// A second turn mints an independent token for its own agent.
	_, tokenB, err := s.ServersForAgent("agent-b")
	if err != nil {
		t.Fatalf("servers for agent-b: %v", err)
	}
	if tokenB == token || registry.Resolve(tokenB) != "agent-b" {
		t.Fatalf("second token resolves to %q, want agent-b (distinct token)", registry.Resolve(tokenB))
	}
	if got := registry.Len(); got != 2 {
		t.Fatalf("len = %d, want 2 live turn tokens", got)
	}
}

func TestServersForAgentRefusesEmptyAgentAndClosedBridge(t *testing.T) {
	s := mcpIdentityTestServer(t)
	servers, token, err := s.ServersForAgent("")
	if err == nil {
		t.Fatal("empty agent: want an error, got none")
	}
	if servers != nil || token != "" {
		t.Fatalf("servers/token = %v/%q, want nil/\"\"", servers, token)
	}

	closed := New("openbot", "test", nil, nil)
	if err := closed.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	servers, token, err = closed.ServersForAgent("agent-a")
	if err == nil {
		t.Fatal("closed bridge: want an error, got none")
	}
	if servers != nil || token != "" {
		t.Fatalf("servers/token = %v/%q, want nil/\"\"", servers, token)
	}
	if got := closed.IdentityRegistry().Len(); got != 0 {
		t.Fatalf("live tokens after refusal = %d, want 0 (minted token revoked)", got)
	}
}

func TestIdentityHandlerInjectsIssuedAgent(t *testing.T) {
	s := mcpIdentityTestServer(t)
	_, token, err := s.ServersForAgent("agent-a")
	if err != nil {
		t.Fatalf("servers for agent: %v", err)
	}
	ts := httptest.NewServer(s.identityHandler())
	defer ts.Close()

	status, body := mcpPost(t, ts.URL+"/mcp", token, mcpIdentityWhoamiBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 for an issued token", status)
	}
	if got := mcpWhoamiAgent(t, body); got != "agent-a" {
		t.Fatalf("tool saw agent %q, want agent-a (registry-bound)", got)
	}
}

func TestIdentityHandlerSharedTokenCarriesNoIdentity(t *testing.T) {
	s := mcpIdentityTestServer(t)
	s.EnableAgentIdentity()
	shared := mcpSharedBearer(t, s)
	ts := httptest.NewServer(s.identityHandler())
	defer ts.Close()

	// The shared token still works (reads), but the tool context
	// carries no identity: execute_data/delete_table refuse.
	status, body := mcpPost(t, ts.URL+"/mcp", shared, mcpIdentityWhoamiBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 for the shared token", status)
	}
	if got := mcpWhoamiAgent(t, body); got != "" {
		t.Fatalf("tool saw agent %q via shared token, want \"\" (no identity)", got)
	}
}

func TestIdentityHandlerRejectsUnknownAndRevokedTokens(t *testing.T) {
	s := mcpIdentityTestServer(t)
	_, token, err := s.ServersForAgent("agent-a")
	if err != nil {
		t.Fatalf("servers for agent: %v", err)
	}
	ts := httptest.NewServer(s.identityHandler())
	defer ts.Close()

	status, _ := mcpPost(t, ts.URL+"/mcp", "forged-token-never-issued", mcpIdentityWhoamiBody)
	if status != http.StatusUnauthorized {
		t.Fatalf("forged token: status = %d, want 401", status)
	}

	s.RevokeTurnToken(token)
	status, _ = mcpPost(t, ts.URL+"/mcp", token, mcpIdentityWhoamiBody)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked token: status = %d, want 401", status)
	}
}

func TestIdentityHandlerIgnoresAgentSuppliedIdentityHeaders(t *testing.T) {
	s := mcpIdentityTestServer(t)
	_, token, err := s.ServersForAgent("agent-a")
	if err != nil {
		t.Fatalf("servers for agent: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(mcpIdentityWhoamiBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	// Spoof attempts: identity headers and body fields are never
	// consulted — only the registry mapping counts.
	req.Header.Set("X-Agent-Id", "agent-b")
	req.Header.Set("X-OpenBot-Agent-Id", "agent-b")
	rec := httptest.NewRecorder()
	s.identityHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if got := mcpWhoamiAgent(t, body); got != "agent-a" {
		t.Fatalf("tool saw agent %q, want agent-a (spoofed headers ignored)", got)
	}
}

func TestIdentityHandlerPassthroughWithoutRegistry(t *testing.T) {
	s := mcpIdentityTestServer(t)
	shared := mcpSharedBearer(t, s)
	// No EnableAgentIdentity: the wrapper delegates untouched, so
	// today's shared-token behavior is preserved byte for byte.
	ts := httptest.NewServer(s.identityHandler())
	defer ts.Close()

	status, body := mcpPost(t, ts.URL+"/mcp", shared, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if status != http.StatusOK || body["result"] == nil {
		t.Fatalf("shared ping without registry: status = %d body = %v, want 200 result", status, body)
	}
	status, _ = mcpPost(t, ts.URL+"/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("no token without registry: status = %d, want 401", status)
	}
	// Wrong method and path keep the Server's own answers.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+shared)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status = %d, want 405", resp.StatusCode)
	}
	status, _ = mcpPost(t, ts.URL+"/other", shared, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if status != http.StatusNotFound {
		t.Fatalf("wrong path: status = %d, want 404", status)
	}
}

func TestTurnMCPIdentityHookLifecycle(t *testing.T) {
	s := mcpIdentityTestServer(t)
	client := acp.New("test", "test")
	hook := s.TurnMCPIdentityHook()

	revoke := hook("agent-a", client)
	if revoke == nil {
		t.Fatal("hook returned nil revoke for a live bridge")
	}
	registry := s.IdentityRegistry()
	if got := registry.Len(); got != 1 {
		t.Fatalf("live tokens after hook = %d, want 1", got)
	}
	// Turn end: revoke forgets the token; a second revoke is a no-op.
	revoke()
	revoke()
	if got := registry.Len(); got != 0 {
		t.Fatalf("live tokens after revoke = %d, want 0", got)
	}

	// Empty agent and nil client prepare nothing.
	if got := hook("", client); got != nil {
		t.Fatal("hook for empty agent returned a revoke, want nil")
	}
	if got := hook("agent-a", nil); got != nil {
		t.Fatal("hook for nil client returned a revoke, want nil")
	}
	if got := registry.Len(); got != 0 {
		t.Fatalf("live tokens after refused hooks = %d, want 0", got)
	}

	// A nil bridge's hook refuses everything without panicking.
	var noBridge *Server
	noHook := noBridge.TurnMCPIdentityHook()
	if got := noHook("agent-a", client); got != nil {
		t.Fatal("nil bridge hook returned a revoke, want nil")
	}
	noBridge.RevokeTurnToken("anything") // must not panic
	noBridge.RevokeAllTurnTokens()       // must not panic
}
