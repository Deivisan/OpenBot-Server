package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain gates the stub: when the test binary is re-executed as the fake
// opencode (GO_ACP_TEST_STUB=1), it runs the stub ACP server on stdio and
// never reaches the tests.
func TestMain(m *testing.M) {
	if os.Getenv("GO_ACP_TEST_STUB") == "1" {
		runStub()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// newStubClient spawns the test binary as a fake opencode in the given mode.
// The second return is the capture file: every line the stub reads from the
// client is appended to it.
func newStubClient(t *testing.T, mode string) (*Client, string) {
	t.Helper()
	capPath := filepath.Join(t.TempDir(), "capture.jsonl")
	c := New(os.Args[0], "test")
	c.Stderr = io.Discard
	c.Env = []string{
		"GO_ACP_TEST_STUB=1",
		"GO_ACP_STUB_MODE=" + mode,
		"GO_ACP_STUB_CAPTURE=" + capPath,
	}
	t.Cleanup(func() { c.Shutdown() })
	return c, capPath
}

func readCapture(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err == nil {
			out = append(out, msg)
		}
	}
	return out
}

// waitCapture polls the capture file until pred matches a line or the
// deadline passes.
func waitCapture(t *testing.T, path string, pred func(map[string]any) bool) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, msg := range readCapture(t, path) {
			if pred(msg) {
				return true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestInitializeAndSessionNewParams(t *testing.T) {
	init := initializeParams("test")
	if init["protocolVersion"] != 1 {
		t.Fatalf("protocolVersion = %v", init["protocolVersion"])
	}
	if caps, ok := init["clientCapabilities"].(map[string]any); !ok || len(caps) != 1 {
		t.Fatalf("clientCapabilities = %v", init["clientCapabilities"])
	} else if meta, ok := caps["_meta"].(map[string]any); !ok || meta[ChildSessionUpdatesCapabilityMeta] != true {
		t.Fatalf("clientCapabilities._meta = %v, want child-session-updates advertise only (no fs/terminal)", caps["_meta"])
	}
	info, _ := init["clientInfo"].(map[string]any)
	if info["name"] != "openbot-go-hostd" || info["version"] != "test" {
		t.Fatalf("clientInfo = %v", info)
	}
	created := New("opencode", "test").sessionNewParams("/opt/openbot")
	if created["cwd"] != "/opt/openbot" {
		t.Fatalf("cwd = %v", created["cwd"])
	}
	if servers, ok := created["mcpServers"].([]any); !ok || len(servers) != 0 {
		t.Fatalf("mcpServers = %v", created["mcpServers"])
	}
}

func TestClientWithMCPServers(t *testing.T) {
	client := New("opencode", "test").WithMCPServers([]MCPServer{{
		Type: "http",
		Name: "openbot",
		URL:  "http://127.0.0.1:1234/mcp",
		Headers: []MCPHeader{
			{Name: "Authorization", Value: "Bearer secret"},
		},
	}})
	params := client.sessionNewParams("/opt/openbot")
	servers, ok := params["mcpServers"].([]any)
	if !ok || len(servers) != 1 {
		t.Fatalf("mcpServers = %v, want 1 server", params["mcpServers"])
	}
	entry, _ := servers[0].(map[string]any)
	if entry["type"] != "http" || entry["name"] != "openbot" || entry["url"] != "http://127.0.0.1:1234/mcp" {
		t.Fatalf("server entry = %v, want the bridge entry", entry)
	}
	headers, _ := entry["headers"].([]any)
	if len(headers) != 1 {
		t.Fatalf("headers = %v, want 1", entry["headers"])
	}
	header, _ := headers[0].(map[string]any)
	if header["name"] != "Authorization" || header["value"] != "Bearer secret" {
		t.Fatalf("header = %v, want the bearer token", header)
	}
}

func TestSessionSettingsSnapshot(t *testing.T) {
	raw := []any{
		map[string]any{"id": "model", "name": "Model", "type": "select", "currentValue": "a/b",
			"options": []any{map[string]any{"value": "a/b", "name": "B"}}},
		map[string]any{"id": "thought_level", "name": "Effort", "type": "select",
			"category": "thought_level", "currentValue": "high",
			"options": []any{map[string]any{"value": "low", "name": "Low"}, map[string]any{"value": "high", "name": "High"}}},
		map[string]any{"id": "approval_mode", "name": "Approval mode", "type": "select", "currentValue": "ask",
			"options": []any{map[string]any{"value": "ask", "name": "Ask"}}},
		map[string]any{"id": "verbose", "name": "Verbose", "type": "boolean", "currentValue": true},
		map[string]any{"id": "theme", "name": "Theme", "type": "select", "category": "ui",
			"description": "UI theme", "currentValue": "dark",
			"options": []any{
				map[string]any{"name": "Dark family", "options": []any{
					map[string]any{"value": "dark", "name": "Dark"},
					map[string]any{"value": "darker", "name": "Darker", "description": "Near black"},
				}},
				map[string]any{"value": "light", "name": "Light"},
			}},
	}
	snapshot := SessionSettingsSnapshot(raw)
	if len(snapshot) != 2 {
		t.Fatalf("snapshot len = %d: %v", len(snapshot), snapshot)
	}
	verbose, _ := snapshot[0].(map[string]any)
	if verbose["id"] != "verbose" || verbose["type"] != "boolean" || verbose["currentValue"] != true {
		t.Fatalf("verbose = %v", verbose)
	}
	theme, _ := snapshot[1].(map[string]any)
	if theme["id"] != "theme" || theme["type"] != "select" || theme["currentValue"] != "dark" {
		t.Fatalf("theme = %v", theme)
	}
	if theme["description"] != "UI theme" || theme["category"] != "ui" {
		t.Fatalf("theme meta = %v", theme)
	}
	choices, _ := theme["options"].([]any)
	if len(choices) != 3 {
		t.Fatalf("choices = %v", choices)
	}
	first, _ := choices[0].(map[string]any)
	if first["value"] != "dark" || first["group"] != "Dark family" {
		t.Fatalf("choices[0] = %v", first)
	}
	second, _ := choices[1].(map[string]any)
	if second["description"] != "Near black" {
		t.Fatalf("choices[1] = %v", second)
	}
	third, _ := choices[2].(map[string]any)
	if _, hasGroup := third["group"]; hasGroup {
		t.Fatalf("choices[2] has group: %v", third)
	}
	if got := SessionSettingsSnapshot(nil); len(got) != 0 {
		t.Fatalf("nil input = %v", got)
	}
	if got := SessionSettingsSnapshot([]any{}); len(got) != 0 {
		t.Fatalf("empty input = %v", got)
	}
}

func TestNormalizeModels(t *testing.T) {
	// Direct `models` field wins.
	withModels := map[string]any{"models": map[string]any{"availableModels": []any{"a"}}}
	if got := normalizeModels(withModels); got == nil {
		t.Fatal("models field ignored")
	}
	// Otherwise the `model` config option is normalised.
	created := map[string]any{"configOptions": []any{map[string]any{
		"id": "model", "currentValue": "opencode/test-model",
		"options": []any{
			map[string]any{"value": "opencode/test-model", "name": "Test Model"},
			map[string]any{"value": "opencode/other", "name": "Other"},
		},
	}}}
	got, ok := normalizeModels(created).(map[string]any)
	if !ok {
		t.Fatalf("normalized = %#v", normalizeModels(created))
	}
	if got["currentModelId"] != "opencode/test-model" {
		t.Fatalf("currentModelId = %v", got["currentModelId"])
	}
	available, _ := got["availableModels"].([]any)
	if len(available) != 2 {
		t.Fatalf("availableModels = %v", available)
	}
	first, _ := available[0].(map[string]any)
	if first["modelId"] != "opencode/test-model" || first["name"] != "Test Model" {
		t.Fatalf("available[0] = %v", first)
	}
	if normalizeModels(map[string]any{}) != nil {
		t.Fatal("no models and no option should be nil")
	}
}

func TestPendingKey(t *testing.T) {
	if pendingKey(json.RawMessage("1")) != "1" {
		t.Fatalf("1 -> %s", pendingKey(json.RawMessage("1")))
	}
	if pendingKey(json.RawMessage("1.0")) != "1" {
		t.Fatalf("1.0 -> %s", pendingKey(json.RawMessage("1.0")))
	}
	if pendingKey(json.RawMessage(`"abc"`)) != `"abc"` {
		t.Fatalf(`"abc" -> %s`, pendingKey(json.RawMessage(`"abc"`)))
	}
}

// TestClientOnPendingHook is the trigger for approval cards: a held
// permission request calls OnPending with the held entry (in a
// goroutine, so the read loop never waits on it).
func TestClientOnPendingHook(t *testing.T) {
	c := New("test", "")
	c.session = "s1"
	c.SetTurnContext(TurnContext{AgentID: "agent-1", ThreadID: "thread-1", TurnID: "turn-1"})
	c.NoteClientCapabilities([]string{"pending-approval-v1"})
	seen := make(chan *PendingRequest, 1)
	c.OnPending = func(req *PendingRequest) { seen <- req }

	params := json.RawMessage(`{"sessionId":"s1","toolCall":{"toolCallId":"tc1","kind":"execute","title":"Run ls","rawInput":"ls"},"options":[{"optionId":"o1","name":"Allow once","kind":"allow_once"}]}`)
	if !c.registerPending(params, json.RawMessage("7")) {
		t.Fatal("registerPending returned false, want the request held")
	}
	select {
	case req := <-seen:
		if req.AgentID != "agent-1" || req.ToolKind != "execute" {
			t.Fatalf("hook request = %+v, want agent-1/execute", req)
		}
		if string(req.ID) != "7" {
			t.Fatalf("hook request id = %s, want 7", req.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnPending was not called within 2s")
	}
}

// TestClientOnPendingHookNil is the no-card case: with no hook the
// request is still held (the app UI owns it).
func TestClientOnPendingHookNil(t *testing.T) {
	c := New("test", "")
	c.session = "s1"
	c.SetTurnContext(TurnContext{AgentID: "agent-1", ThreadID: "thread-1", TurnID: "turn-1"})
	c.NoteClientCapabilities([]string{"pending-approval-v1"})

	params := json.RawMessage(`{"sessionId":"s1","toolCall":{"toolCallId":"tc1","kind":"execute","rawInput":"ls"},"options":[{"optionId":"o1","name":"Allow once","kind":"allow_once"}]}`)
	if !c.registerPending(params, json.RawMessage("7")) {
		t.Fatal("registerPending returned false, want the request held")
	}
}

func TestBestPermissionOption(t *testing.T) {
	options := []PendingOption{
		{OptionID: "a1", Kind: "allow_always"},
		{OptionID: "a0", Kind: "allow_once"},
		{OptionID: "r1", Kind: "reject_once"},
	}
	if got := bestPermissionOption(options, true); got == nil || got.OptionID != "a0" {
		t.Fatalf("accept = %v", got)
	}
	if got := bestPermissionOption(options, false); got == nil || got.OptionID != "r1" {
		t.Fatalf("decline = %v", got)
	}
	if bestPermissionOption(nil, true) != nil {
		t.Fatal("no options should be nil")
	}
}

func TestPromptBasic(t *testing.T) {
	c, _ := newStubClient(t, "basic")
	ctx := context.Background()
	reply, stop, err := c.Prompt(ctx, "hello", "/tmp", 10*time.Second)
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if reply != "Hello world" {
		t.Fatalf("reply = %q", reply)
	}
	if stop != "end_turn" {
		t.Fatalf("stopReason = %q", stop)
	}
	if !c.SessionReady() {
		t.Fatal("session should be ready after a turn")
	}
	if c.SessionID() != "stub-session-1" {
		t.Fatalf("sessionId = %q", c.SessionID())
	}
	// Models come from the `model` config option (no `models` field).
	models, ok := c.Models().(map[string]any)
	if !ok {
		t.Fatalf("models = %#v", c.Models())
	}
	if models["currentModelId"] != "opencode/test-model" {
		t.Fatalf("currentModelId = %v", models["currentModelId"])
	}
	if _, err := c.ModelsJSON(); err != nil {
		t.Fatalf("ModelsJSON: %v", err)
	}
}

// TestPromptBlocks sends text + image blocks and asserts the exact
// session/prompt params the stub received (capture file).
func TestPromptBlocks(t *testing.T) {
	c, capPath := newStubClient(t, "basic")
	ctx := context.Background()
	blocks := []ContentBlock{
		{Type: "text", Text: "look at this"},
		{Type: "image", Data: "aGVsbG8=", MimeType: "image/png", URI: "/tmp/photo.png"},
	}
	reply, stop, err := c.PromptBlocks(ctx, blocks, "/tmp", 10*time.Second)
	if err != nil {
		t.Fatalf("PromptBlocks: %v", err)
	}
	if reply != "Hello world" || stop != "end_turn" {
		t.Fatalf("PromptBlocks = (%q, %q), want (Hello world, end_turn)", reply, stop)
	}
	if !waitCapture(t, capPath, func(msg map[string]any) bool {
		if msg["method"] != "session/prompt" {
			return false
		}
		params, _ := msg["params"].(map[string]any)
		prompt, _ := params["prompt"].([]any)
		if len(prompt) != 2 {
			return false
		}
		text, _ := prompt[0].(map[string]any)
		image, _ := prompt[1].(map[string]any)
		return text["type"] == "text" && text["text"] == "look at this" &&
			image["type"] == "image" && image["data"] == "aGVsbG8=" &&
			image["mimeType"] == "image/png" && image["uri"] == "/tmp/photo.png"
	}) {
		t.Fatalf("no session/prompt with text+image blocks captured: %v", readCapture(t, capPath))
	}
}

func TestPromptChunkSink(t *testing.T) {
	c, _ := newStubClient(t, "basic")
	var got []string
	c.SetChunkSink(func(text string) { got = append(got, text) })
	if _, _, err := c.Prompt(context.Background(), "hello", "/tmp", 10*time.Second); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if len(got) != 2 || got[0] != "Hello " || got[1] != "world" {
		t.Fatalf("sink = %q", got)
	}
}

func TestPromptAutoAnswersPermission(t *testing.T) {
	c, capPath := newStubClient(t, "permission")
	reply, _, err := c.Prompt(context.Background(), "hello", "/tmp", 10*time.Second)
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if reply != "Hello world" {
		t.Fatalf("reply = %q", reply)
	}
	// No capable client was seen, so the permission request was
	// auto-answered with the first allow option.
	if !waitCapture(t, capPath, func(msg map[string]any) bool {
		result, _ := msg["result"].(map[string]any)
		outcome, _ := result["outcome"].(map[string]any)
		return outcome["outcome"] == "selected" && outcome["optionId"] == "allow-1"
	}) {
		t.Fatalf("no auto-allow reply captured: %v", readCapture(t, capPath))
	}
	if len(c.PendingRequests()) != 0 {
		t.Fatalf("pending = %v", c.PendingRequests())
	}
}

func TestPromptHoldsPermissionAndResponds(t *testing.T) {
	c, capPath := newStubClient(t, "permission")
	c.NoteClientCapabilities([]string{"pending-approval-v1"})
	c.SetTurnContext(TurnContext{AgentID: "agent-1", ThreadID: "thread-1", TurnID: "turn-1", Cwd: "/tmp"})
	defer c.ClearTurnContext()

	type result struct {
		reply string
		stop  string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		reply, stop, err := c.Prompt(context.Background(), "hello", "/tmp", 30*time.Second)
		done <- result{reply, stop, err}
	}()
	// Wait for the request to pend, then answer it as the user would.
	var held *PendingRequest
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pending := c.PendingRequests()
		if len(pending) > 0 {
			held = pending[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if held == nil {
		t.Fatal("permission request never held")
	}
	if held.IsQuestion() {
		t.Fatal("execute request must be an approval, not a question")
	}
	if held.ApprovalKind() != "command" {
		t.Fatalf("approval kind = %s", held.ApprovalKind())
	}
	if c.PendingApproval("agent-1", held.ID) == nil {
		t.Fatal("PendingApproval should find the held approval")
	}
	if c.PendingApproval("other-agent", held.ID) != nil {
		t.Fatal("PendingApproval must not match another agent")
	}
	if err := c.RespondToApproval(held.ID, "accept"); err != nil {
		t.Fatalf("RespondToApproval: %v", err)
	}
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("Prompt: %v", res.err)
		}
		if res.reply != "Hello world" {
			t.Fatalf("reply = %q", res.reply)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("prompt did not finish after the answer")
	}
	if !waitCapture(t, capPath, func(msg map[string]any) bool {
		result, _ := msg["result"].(map[string]any)
		outcome, _ := result["outcome"].(map[string]any)
		return outcome["outcome"] == "selected" && outcome["optionId"] == "allow-1"
	}) {
		t.Fatalf("no accept reply captured: %v", readCapture(t, capPath))
	}
	// Answering an unknown id is an error.
	if err := c.RespondToApproval(json.RawMessage(`"nope"`), "accept"); err != ErrUnknownHeld {
		t.Fatalf("unknown id err = %v", err)
	}
}

func TestPromptHoldsQuestionAndResponds(t *testing.T) {
	c, capPath := newStubClient(t, "question")
	c.NoteClientCapabilities([]string{"pending-prompts-v1"})
	c.SetTurnContext(TurnContext{AgentID: "agent-1", ThreadID: "thread-1", TurnID: "turn-1", Cwd: "/tmp"})
	defer c.ClearTurnContext()

	done := make(chan error, 1)
	go func() {
		_, _, err := c.Prompt(context.Background(), "hello", "/tmp", 30*time.Second)
		done <- err
	}()
	var held *PendingRequest
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pending := c.PendingRequests(); len(pending) > 0 {
			held = pending[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if held == nil {
		t.Fatal("question never held")
	}
	if !held.IsQuestion() {
		t.Fatal("answer options must make this a question, not an approval")
	}
	if c.PendingApproval("agent-1", held.ID) != nil {
		t.Fatal("a question is not an approval")
	}
	answers := map[string][]string{held.QuestionID: {"Yes"}}
	if err := c.RespondToPrompt(held.ID, answers); err != nil {
		t.Fatalf("RespondToPrompt: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("prompt did not finish after the answer")
	}
	if !waitCapture(t, capPath, func(msg map[string]any) bool {
		result, _ := msg["result"].(map[string]any)
		outcome, _ := result["outcome"].(map[string]any)
		return outcome["outcome"] == "selected" && outcome["optionId"] == "opt-yes"
	}) {
		t.Fatalf("no question reply captured: %v", readCapture(t, capPath))
	}
}

func TestCancel(t *testing.T) {
	c, capPath := newStubClient(t, "basic")
	ctx := context.Background()
	if _, err := c.EnsureSession(ctx, "/tmp"); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if !c.Cancel() {
		t.Fatal("Cancel should succeed with a live session")
	}
	if !waitCapture(t, capPath, func(msg map[string]any) bool {
		return msg["method"] == "session/cancel"
	}) {
		t.Fatalf("no session/cancel captured: %v", readCapture(t, capPath))
	}
	// No session: Cancel reports false.
	c.ResetSession()
	if c.Cancel() {
		t.Fatal("Cancel without a session should be false")
	}
}

func TestResetSession(t *testing.T) {
	c, _ := newStubClient(t, "basic")
	if _, err := c.EnsureSession(context.Background(), "/tmp"); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if !c.SessionReady() {
		t.Fatal("session should be ready")
	}
	c.ResetSession()
	if c.SessionReady() || c.SessionID() != "" {
		t.Fatal("session should be dropped after reset")
	}
	// A new turn re-establishes the session.
	if _, _, err := c.Prompt(context.Background(), "hi", "/tmp", 10*time.Second); err != nil {
		t.Fatalf("Prompt after reset: %v", err)
	}
}

func TestSetConfigOptionAndModel(t *testing.T) {
	c, capPath := newStubClient(t, "basic")
	ctx := context.Background()
	if _, err := c.SetConfigOption(ctx, "verbose", false, "/tmp"); err != nil {
		t.Fatalf("SetConfigOption: %v", err)
	}
	// Boolean options carry the explicit "type": "boolean" marker.
	if !waitCapture(t, capPath, func(msg map[string]any) bool {
		if msg["method"] != "session/set_config_option" {
			return false
		}
		params, _ := msg["params"].(map[string]any)
		return params["configId"] == "verbose" && params["type"] == "boolean" && params["value"] == false
	}) {
		t.Fatalf("no boolean-marked set_config_option captured: %v", readCapture(t, capPath))
	}
	if _, err := c.SetModel(ctx, "opencode/other", "/tmp"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	models, ok := c.Models().(map[string]any)
	if !ok || models["currentModelId"] != "opencode/other" {
		t.Fatalf("currentModelId = %v", c.Models())
	}
}

func TestPromptTimeout(t *testing.T) {
	c, _ := newStubClient(t, "hang")
	_, _, err := c.Prompt(context.Background(), "hello", "/tmp", 200*time.Millisecond)
	if err == nil {
		t.Fatal("hanging prompt should time out")
	}
	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("err = %v", err)
	}
}

func TestAgentDies(t *testing.T) {
	c, _ := newStubClient(t, "exit-early")
	_, _, err := c.Prompt(context.Background(), "hello", "/tmp", 10*time.Second)
	if err == nil {
		t.Fatal("dead agent should fail the prompt")
	}
	if !strings.Contains(err.Error(), "prompt failed after restart") {
		t.Fatalf("err = %v", err)
	}
}

func TestMalformedLinesSkipped(t *testing.T) {
	c, _ := newStubClient(t, "garbage")
	reply, _, err := c.Prompt(context.Background(), "hello", "/tmp", 10*time.Second)
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if reply != "Hello world" {
		t.Fatalf("reply = %q", reply)
	}
}

func TestResolvePath(t *testing.T) {
	t.Setenv("OPENBOT_OPENCODE_PATH", "/custom/opencode")
	if got := ResolvePath(); got != "/custom/opencode" {
		t.Fatalf("env path = %s", got)
	}
}

func TestCompareVersions(t *testing.T) {
	if compareVersions("1.10.0", "1.2.3") <= 0 {
		t.Fatal("1.10.0 should sort above 1.2.3")
	}
	if compareVersions("1.2.3", "1.2.3") != 0 {
		t.Fatal("equal versions should compare 0")
	}
	if compareVersions("2.0.0", "1.99.99") <= 0 {
		t.Fatal("2.0.0 should sort above 1.99.99")
	}
}

// ---------------------------------------------------------------------------
// Stub ACP server (runs when the test binary is re-executed with
// GO_ACP_TEST_STUB=1). Modes via GO_ACP_STUB_MODE: basic, permission,
// question, hang, exit-early, garbage. Every line read from the client is
// appended to GO_ACP_STUB_CAPTURE.
// ---------------------------------------------------------------------------

func stubConfigOptions() []any {
	return []any{
		map[string]any{"id": "model", "name": "Model", "type": "select", "currentValue": "opencode/test-model",
			"options": []any{
				map[string]any{"value": "opencode/test-model", "name": "Test Model"},
				map[string]any{"value": "opencode/other", "name": "Other"},
			}},
		map[string]any{"id": "thought_level", "name": "Effort", "type": "select",
			"category": "thought_level", "currentValue": "high",
			"options": []any{map[string]any{"value": "low", "name": "Low"}, map[string]any{"value": "high", "name": "High"}}},
		map[string]any{"id": "approval_mode", "name": "Approval mode", "type": "select", "currentValue": "ask",
			"options": []any{map[string]any{"value": "ask", "name": "Ask"}}},
		map[string]any{"id": "verbose", "name": "Verbose", "type": "boolean", "currentValue": true},
	}
}

func stubSessionNew() map[string]any {
	return map[string]any{
		"sessionId":     "stub-session-1",
		"configOptions": stubConfigOptions(),
	}
}

func stubUpdate(text string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": text},
		}},
	}
}

func stubPermissionRequest(mode string) map[string]any {
	if mode == "question" {
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm-q",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "stub-session-1",
				"toolCall": map[string]any{
					"toolCallId": "tc-2", "kind": "ask", "title": "Pick one",
					"rawInput":  "pick",
					"locations": []any{},
				},
				"options": []any{
					map[string]any{"optionId": "opt-yes", "name": "Yes", "kind": "option"},
					map[string]any{"optionId": "opt-no", "name": "No", "kind": "option"},
				},
			},
		}
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      "perm-1",
		"method":  "session/request_permission",
		"params": map[string]any{
			"sessionId": "stub-session-1",
			"toolCall": map[string]any{
				"toolCallId": "tc-1", "kind": "execute", "title": "rm -rf /",
				"rawInput":  "rm -rf /",
				"locations": []any{map[string]any{"path": "/tmp/x"}},
			},
			"options": []any{
				map[string]any{"optionId": "allow-1", "name": "Allow once", "kind": "allow_once"},
				map[string]any{"optionId": "allow-2", "name": "Allow always", "kind": "allow_always"},
				map[string]any{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
			},
		},
	}
}

func runStub() {
	mode := os.Getenv("GO_ACP_STUB_MODE")
	capturePath := os.Getenv("GO_ACP_STUB_CAPTURE")
	var capFile *os.File
	if capturePath != "" {
		f, _ := os.OpenFile(capturePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if f != nil {
			capFile = f
			defer f.Close()
		}
	}
	capture := func(line string) {
		if capFile != nil {
			capFile.WriteString(line + "\n")
			capFile.Sync()
		}
	}
	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	write := func(v any) {
		b, _ := json.Marshal(v)
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
	}
	if mode == "exit-early" {
		return
	}
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		capture(line)
		method, _ := msg["method"].(string)
		id := msg["id"]
		switch method {
		case "initialize":
			if mode == "garbage" {
				out.WriteString("this is not json\n")
				out.Flush()
			}
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": stubSessionNew()})
		case "session/prompt":
			if mode == "hang" {
				continue
			}
			if mode == "permission" || mode == "question" {
				write(stubPermissionRequest(mode))
				// Read the client's answer (auto or held) and capture it.
				if reply, err := in.ReadString('\n'); err == nil {
					capture(strings.TrimSpace(reply))
				}
			}
			write(stubUpdate("Hello "))
			write(stubUpdate("world"))
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
		case "session/set_config_option":
			params, _ := msg["params"].(map[string]any)
			options := stubConfigOptions()
			for _, raw := range options {
				opt, _ := raw.(map[string]any)
				if opt["id"] == params["configId"] {
					opt["currentValue"] = params["value"]
				}
			}
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": options}})
		case "session/cancel":
			// Notification; already captured.
		}
	}
}
