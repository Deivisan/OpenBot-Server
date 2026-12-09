package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Hermetic tests for the final-handler token injection (lane
// uiblock_final): ctx plumbing plus the HTTP handler superset.
// Loopback httptest only, following mcp_identity_test.go's
// in-process precedent; no external network.

func TestUiBlockTokenContextPlumbing(t *testing.T) {
	if got := UiBlockTokenFromContext(context.Background()); got != "" {
		t.Fatalf("empty ctx token=%q", got)
	}
	if got := UiBlockTokenFromContext(nil); got != "" {
		t.Fatalf("nil ctx token=%q", got)
	}
	ctx := WithUiBlockToken(context.Background(), "tok-1")
	if got := UiBlockTokenFromContext(ctx); got != "tok-1" {
		t.Fatalf("token=%q want tok-1", got)
	}
	// Empty never clears (the WithAgentIdentity precedent).
	if got := UiBlockTokenFromContext(WithUiBlockToken(ctx, "")); got != "tok-1" {
		t.Fatalf("empty overwrite token=%q", got)
	}
	if got := UiBlockTokenFromContext(WithUiBlockToken(nil, "tok-2")); got != "tok-2" {
		t.Fatalf("nil-ctx token=%q", got)
	}
}

func uiBlockFinalTestServer(t *testing.T) *Server {
	t.Helper()
	s := New("openbot", "test", []Tool{{
		Name:        "whoami2",
		Description: "Report the calling agent and token presence.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Call: func(ctx context.Context, _ map[string]any) (any, error) {
			token := UiBlockTokenFromContext(ctx)
			return map[string]any{
				"agent":    AgentIDFromContext(ctx),
				"hasToken": token != "",
				"tokenLen": len(token),
			}, nil
		},
	}}, t.Logf)
	if err := s.Listen(); err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func uiBlockFinalWhoami(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	result, _ := body["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content=%v want one text block (body=%v)", content, body)
	}
	block, _ := content[0].(map[string]any)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(block["text"].(string)), &decoded); err != nil {
		t.Fatalf("decode whoami2: %v", err)
	}
	return decoded
}

const uiBlockFinalWhoamiBody = `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"whoami2","arguments":{}}}`

func TestUiBlockFinalHandlerInjectsAgentAndToken(t *testing.T) {
	s := uiBlockFinalTestServer(t)
	_, token, err := s.ServersForAgent("agent-a")
	if err != nil {
		t.Fatalf("servers for agent: %v", err)
	}
	ts := httptest.NewServer(s.UiBlockFinalHandler())
	defer ts.Close()

	status, body := mcpPost(t, ts.URL+"/mcp", token, uiBlockFinalWhoamiBody)
	if status != http.StatusOK {
		t.Fatalf("status=%d want 200 for an issued token", status)
	}
	got := uiBlockFinalWhoami(t, body)
	if got["agent"] != "agent-a" {
		t.Fatalf("agent=%v want agent-a", got["agent"])
	}
	if got["hasToken"] != true {
		t.Fatalf("issued-token call must carry the token in ctx: %v", got)
	}
	if got["tokenLen"] != float64(len(token)) {
		t.Fatalf("tokenLen=%v want %d (the presented token)", got["tokenLen"], len(token))
	}
}

func TestUiBlockFinalHandlerSharedAndForgedTokens(t *testing.T) {
	s := uiBlockFinalTestServer(t)
	s.EnableAgentIdentity()
	shared := mcpSharedBearer(t, s)
	ts := httptest.NewServer(s.UiBlockFinalHandler())
	defer ts.Close()

	// Shared token: works, but carries neither identity nor
	// a per-turn token (reads only, exactly as before).
	status, body := mcpPost(t, ts.URL+"/mcp", shared, uiBlockFinalWhoamiBody)
	if status != http.StatusOK {
		t.Fatalf("status=%d want 200 for the shared token", status)
	}
	got := uiBlockFinalWhoami(t, body)
	if got["agent"] != "" || got["hasToken"] != false {
		t.Fatalf("shared-token ctx=%v want anonymous without token", got)
	}

	// Forged token: the Server's own 401, never a ctx injection
	// (the agent can only present host-minted tokens).
	status, _ = mcpPost(t, ts.URL+"/mcp", "forged-token-never-issued", uiBlockFinalWhoamiBody)
	if status != http.StatusUnauthorized {
		t.Fatalf("forged token status=%d want 401", status)
	}

	// A token-shaped Authorization never reaches the tool as
	// identity through body/header spoofing (handler consults
	// only the registry).
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(uiBlockFinalWhoamiBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+shared)
	req.Header.Set("X-Agent-Id", "agent-a")
	rec := httptest.NewRecorder()
	s.UiBlockFinalHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("spoofed request status=%d", rec.Code)
	}
	var respBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &respBody); err != nil {
		t.Fatalf("decode spoof response: %v", err)
	}
	got = uiBlockFinalWhoami(t, respBody)
	if got["agent"] != "" {
		t.Fatalf("spoofed header reached the tool as agent %v", got["agent"])
	}
}
