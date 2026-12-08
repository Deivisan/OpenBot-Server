package voice

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain gates the stub: when the test binary is re-executed as the
// fake `codex` app-server (GO_LIVEVOICE_TEST_STUB=1), it runs the stub
// on stdio and never reaches the tests.
func TestMain(m *testing.M) {
	if os.Getenv("GO_LIVEVOICE_TEST_STUB") == "1" {
		runCodexStub()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// stubEnv builds the child env for a stub run in the given mode with
// requests recorded to capPath.
func stubEnv(t *testing.T, mode, capPath string) []string {
	t.Helper()
	return []string{
		"GO_LIVEVOICE_TEST_STUB=1",
		"GO_LIVEVOICE_TEST_STUB_MODE=" + mode,
		"GO_LIVEVOICE_TEST_STUB_CAPTURE=" + capPath,
	}
}

// newStubLiveVoice builds a LiveVoice whose clients spawn the test
// binary as a fake `codex` in the given mode. Events go to emit.
func newStubLiveVoice(t *testing.T, mode string, opts LiveVoiceOptions) (*LiveVoice, string) {
	t.Helper()
	capPath := t.TempDir() + "/capture.jsonl"
	opts.NewClient = func() (CodexClient, error) {
		return NewAppServerClient(os.Args[0], stubEnv(t, mode, capPath)), nil
	}
	lv := NewLiveVoice(opts)
	t.Cleanup(func() { lv.Close() })
	return lv, capPath
}

// readStubCapture returns the stub's recorded lines as decoded maps.
func readStubCapture(t *testing.T, path string) []map[string]any {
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

// waitStubCapture polls the capture file until pred matches a line.
func waitStubCapture(t *testing.T, path string, pred func(map[string]any) bool) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, msg := range readStubCapture(t, path) {
			if pred(msg) {
				return true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// runCodexStub is the fake Codex app-server: it speaks JSON-RPC 2.0
// NDJSON on stdio, answers the methods live voice uses, and records
// every received line to GO_LIVEVOICE_TEST_STUB_CAPTURE.
//
// Modes (GO_LIVEVOICE_TEST_STUB_MODE):
//   - ok: full happy path — account chatgpt, thread start, realtime
//     start answers with an SDP notification, transcript delta+done,
//     and one ask_agent tool call the host must answer.
//   - no-sdp: realtime start never answers with SDP (timeout test).
//   - quota: realtime start is followed by a quota error notification.
//   - apikey: account/read reports an apiKey account.
//   - noaccount: account/read reports no account.
//   - bad-ask: the tool call uses a foreign namespace (the host must
//     answer -32601).
func runCodexStub() {
	mode := os.Getenv("GO_LIVEVOICE_TEST_STUB_MODE")
	capPath := os.Getenv("GO_LIVEVOICE_TEST_STUB_CAPTURE")
	capFile, _ := os.OpenFile(capPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if capFile != nil {
		defer capFile.Close()
	}
	enc := json.NewEncoder(os.Stdout)
	send := func(msg map[string]any) {
		_ = enc.Encode(msg)
	}
	record := func(line string) {
		if capFile != nil {
			_, _ = capFile.WriteString(line + "\n")
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		record(line)
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		method, _ := msg["method"].(string)
		id := msg["id"]
		params, _ := msg["params"].(map[string]any)
		result := func(v any) { send(map[string]any{"jsonrpc": "2.0", "id": id, "result": v}) }
		switch method {
		case "initialize":
			result(map[string]any{})
		case "config/read":
			result(map[string]any{"config": map[string]any{
				"mcp_servers": map[string]any{"github": map[string]any{"enabled": true}},
				"features":    map[string]any{},
			}})
		case "account/read":
			switch mode {
			case "apikey":
				result(map[string]any{"account": map[string]any{"type": "apiKey", "email": nil}})
			case "noaccount":
				result(map[string]any{"account": nil})
			default:
				result(map[string]any{"account": map[string]any{"type": "chatgpt", "email": "deivi@example.com"}})
			}
		case "thread/start":
			result(map[string]any{"thread": map[string]any{"id": "th-1"}})
		case "thread/realtime/start":
			result(map[string]any{})
			threadID, _ := params["threadId"].(string)
			switch mode {
			case "no-sdp":
				// Never answer: the host must time out.
			case "quota":
				send(map[string]any{"jsonrpc": "2.0", "method": "thread/realtime/error", "params": map[string]any{
					"threadId": threadID, "message": "status 429 quota exceeded for realtime",
				}})
			default:
				send(map[string]any{"jsonrpc": "2.0", "method": "thread/realtime/sdp", "params": map[string]any{
					"threadId": threadID, "sdp": "v=0\r\nanswer-sdp",
				}})
				send(map[string]any{"jsonrpc": "2.0", "method": "thread/realtime/transcript/delta", "params": map[string]any{
					"threadId": threadID, "role": "user", "delta": "olá",
				}})
				send(map[string]any{"jsonrpc": "2.0", "method": "thread/realtime/transcript/done", "params": map[string]any{
					"threadId": threadID, "role": "user", "text": "olá, tudo bem?",
				}})
				if mode == "bad-ask" {
					send(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "item/tool/call", "params": map[string]any{
						"threadId": threadID, "namespace": "other", "tool": "ask_agent",
						"arguments": map[string]any{"request": "olá, tudo bem?"},
					}})
				} else {
					send(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "item/tool/call", "params": map[string]any{
						"threadId": threadID, "namespace": "openbot", "tool": "ask_agent",
						"arguments": map[string]any{"request": "olá, tudo bem?"},
					}})
				}
			}
		case "thread/realtime/appendSpeech":
			result(map[string]any{})
		case "thread/realtime/stop":
			result(map[string]any{})
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
				"code": -32601, "message": fmt.Sprintf("method not found: %s", method),
			}})
		}
	}
}
