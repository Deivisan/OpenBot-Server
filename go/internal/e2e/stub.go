package e2e

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Stub ACP server (runs when the test binary is re-executed with
// GO_E2E_ACP_STUB=1). Modes via GO_E2E_STUB_MODE: "reply" (echo the prompt
// text back as agent_message_chunk chunks, then end_turn) and "hang"
// (never reply to session/prompt, for the interrupt test). It mirrors the
// stub in internal/acp (acp_test.go) but echoes the prompt so the chat
// marker (the message text itself, e.g. REPLY-OK) comes back in the reply.
// ---------------------------------------------------------------------------

// stubEnv is the env var that makes the test binary run as the stub ACP
// server instead of running the tests.
const stubEnv = "GO_E2E_ACP_STUB"

// stubModeEnv is the env var carrying the stub mode ("reply" | "hang").
const stubModeEnv = "GO_E2E_STUB_MODE"

const stubPlanReleaseEnv = "GO_E2E_PLAN_RELEASE"

func stubConfigOptions() []any {
	return []any{
		map[string]any{"id": "model", "name": "Model", "type": "select", "currentValue": "opencode/test-model",
			"options": []any{
				map[string]any{"value": "opencode/test-model", "name": "Test Model"},
			}},
	}
}

func stubSessionNew() map[string]any {
	return map[string]any{
		"sessionId":     "e2e-session-1",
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

// stubPromptText extracts the text of a session/prompt request.
func stubPromptText(msg map[string]any) string {
	params, _ := msg["params"].(map[string]any)
	prompt, _ := params["prompt"].([]any)
	var parts []string
	for _, raw := range prompt {
		part, _ := raw.(map[string]any)
		if part["type"] == "text" {
			if text, ok := part["text"].(string); ok {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "")
}

// runStubACP runs the stub ACP server on stdio. It never returns (it exits
// when stdin closes).
func runStubACP() {
	mode := os.Getenv(stubModeEnv)
	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	write := func(v any) {
		b, _ := json.Marshal(v)
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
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
		method, _ := msg["method"].(string)
		id := msg["id"]
		switch method {
		case "initialize":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": stubSessionNew()})
		case "session/prompt":
			if mode == "hang" {
				continue
			}
			if mode == "plan" {
				todos := []map[string]string{
					{"content": "Prepare", "status": "pending"},
					{"content": "Run", "status": "pending"},
				}
				update := func(body map[string]any) {
					write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"update": body}})
				}
				call := map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "todo", "name": "todowrite",
					"status": "in_progress", "rawInput": map[string]any{"todos": todos}}
				update(call)
				update(call)
				todos[0]["status"] = "in_progress"
				update(map[string]any{"sessionUpdate": "plan", "entries": todos})
				todos[0]["status"] = "completed"
				todos[1]["status"] = "in_progress"
				update(map[string]any{"sessionUpdate": "plan", "entries": todos})
				if gate := os.Getenv(stubPlanReleaseEnv); gate != "" {
					for {
						if _, err := os.Stat(gate); err == nil {
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
			}
			// Echo the prompt text as two chunks (streaming), so the
			// chat marker (the message text) comes back in the reply.
			text := stubPromptText(msg)
			half := len(text) / 2
			write(stubUpdate(text[:half]))
			write(stubUpdate(text[half:]))
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
		case "session/set_config_option":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": stubConfigOptions()}})
		case "session/cancel":
			// Notification; no reply.
		}
	}
}
