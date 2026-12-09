package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// mcpTestServer starts a bridge with one echo tool and returns it
// with its bearer token.
func mcpTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := New("openbot", "test", []Tool{{
		Name:        "echo",
		Description: "Echo the arguments back.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Call: func(_ context.Context, args map[string]any) (any, error) {
			return map[string]any{"echo": args}, nil
		},
	}}, t.Logf)
	servers := s.Servers()
	if len(servers) != 1 {
		t.Fatalf("servers = %d, want 1", len(servers))
	}
	token := ""
	for _, header := range servers[0].Headers {
		if header.Name == "Authorization" {
			token = strings.TrimPrefix(header.Value, "Bearer ")
		}
	}
	if token == "" {
		t.Fatal("no bearer token in the server entry")
	}
	if servers[0].URL == "" || !strings.HasPrefix(servers[0].URL, "http://127.0.0.1:") {
		t.Fatalf("url = %q, want a loopback url", servers[0].URL)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, token
}

func mcpPost(t *testing.T, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) == 0 {
		return resp.StatusCode, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		// HTTP-level refusals (401/404/405) are plain text, not
		// JSON-RPC: the callers that check them only assert the
		// status, so a non-JSON body decodes as no body.
		return resp.StatusCode, nil
	}
	return resp.StatusCode, decoded
}

func mcpServersURL(t *testing.T) (string, string) {
	t.Helper()
	s, token := mcpTestServer(t)
	return s.Servers()[0].URL, token
}

func TestBridgeInitialize(t *testing.T) {
	url, token := mcpServersURL(t)
	status, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	result, _ := body["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v, want the client's version echoed", result["protocolVersion"])
	}
	caps, _ := result["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("capabilities = %v, want tools", caps)
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "openbot" {
		t.Fatalf("serverInfo = %v, want name openbot", info)
	}
}

func TestBridgeInitializeUnknownVersionFallsBack(t *testing.T) {
	url, token := mcpServersURL(t)
	_, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	result, _ := body["result"].(map[string]any)
	if result["protocolVersion"] != latestProtocolVersion {
		t.Fatalf("protocolVersion = %v, want the latest", result["protocolVersion"])
	}
}

func TestBridgeToolsList(t *testing.T) {
	url, token := mcpServersURL(t)
	_, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	result, _ := body["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want 1", tools)
	}
	tool, _ := tools[0].(map[string]any)
	if tool["name"] != "echo" || tool["description"] != "Echo the arguments back." {
		t.Fatalf("tool = %v, want the echo tool", tool)
	}
}

func TestBridgeToolsCall(t *testing.T) {
	url, token := mcpServersURL(t)
	_, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}`)
	result, _ := body["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v, want one text block", content)
	}
	block, _ := content[0].(map[string]any)
	if block["type"] != "text" {
		t.Fatalf("block = %v, want a text block", block)
	}
	var echoed map[string]any
	if err := json.Unmarshal([]byte(block["text"].(string)), &echoed); err != nil {
		t.Fatalf("text is not JSON: %v", err)
	}
	if fmt.Sprint(echoed["echo"]) != "map[a:1]" {
		t.Fatalf("echoed = %v, want the arguments back", echoed)
	}
	if _, isError := result["isError"]; isError {
		t.Fatalf("isError present on a successful call: %v", result)
	}
}

func TestBridgeToolsCallUnknownTool(t *testing.T) {
	url, token := mcpServersURL(t)
	_, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	errObj, _ := body["error"].(map[string]any)
	if errObj["code"] != float64(-32602) {
		t.Fatalf("error = %v, want -32602", body["error"])
	}
}

func TestBridgeToolsCallHandlerErrorIsToolError(t *testing.T) {
	s := New("openbot", "test", []Tool{{
		Name:        "boom",
		Description: "Always fails.",
		InputSchema: map[string]any{"type": "object"},
		Call: func(_ context.Context, _ map[string]any) (any, error) {
			return nil, fmt.Errorf("boom failed")
		},
	}}, t.Logf)
	t.Cleanup(func() { _ = s.Close() })
	url := s.Servers()[0].URL
	token := ""
	for _, header := range s.Servers()[0].Headers {
		if header.Name == "Authorization" {
			token = strings.TrimPrefix(header.Value, "Bearer ")
		}
	}
	_, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"boom","arguments":{}}}`)
	result, _ := body["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("result = %v, want isError", result)
	}
	content, _ := result["content"].([]any)
	block, _ := content[0].(map[string]any)
	if block["text"] != "boom failed" {
		t.Fatalf("text = %v, want the failure text", block["text"])
	}
}

func TestBridgeUnknownMethod(t *testing.T) {
	url, token := mcpServersURL(t)
	_, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":6,"method":"resources/list","params":{}}`)
	errObj, _ := body["error"].(map[string]any)
	if errObj["code"] != float64(-32601) {
		t.Fatalf("error = %v, want -32601", body["error"])
	}
}

func TestBridgeAuth(t *testing.T) {
	url, token := mcpServersURL(t)
	status, _ := mcpPost(t, url, "", `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", status)
	}
	status, _ = mcpPost(t, url, token+"x", `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", status)
	}
	status, body := mcpPost(t, url, token, `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if status != http.StatusOK || body["result"] == nil {
		t.Fatalf("good token: status = %d body = %v, want 200 with a result", status, body)
	}
}

func TestBridgeBadJSON(t *testing.T) {
	url, token := mcpServersURL(t)
	status, body := mcpPost(t, url, token, `{not json`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 with a JSON-RPC error", status)
	}
	errObj, _ := body["error"].(map[string]any)
	if errObj["code"] != float64(-32700) {
		t.Fatalf("error = %v, want -32700", body["error"])
	}
}

func TestBridgeNotificationNeedsNoAnswer(t *testing.T) {
	url, token := mcpServersURL(t)
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusAccepted || len(raw) != 0 {
		t.Fatalf("status = %d body = %q, want 202 with an empty body", resp.StatusCode, raw)
	}
}

func TestBridgeWrongPathAndMethod(t *testing.T) {
	url, token := mcpServersURL(t)
	other := strings.TrimSuffix(url, "/mcp") + "/other"
	status, _ := mcpPost(t, other, token, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if status != http.StatusNotFound {
		t.Fatalf("wrong path: status = %d, want 404", status)
	}
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status = %d, want 405", resp.StatusCode)
	}
}

func TestBridgeClosedServersAreNil(t *testing.T) {
	s := New("openbot", "test", nil, nil)
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if servers := s.Servers(); servers != nil {
		t.Fatalf("servers after close = %v, want nil", servers)
	}
}
