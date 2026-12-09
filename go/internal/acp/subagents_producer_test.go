package acp

import (
	"encoding/json"
	"testing"
	"time"
)

// TestParseToolCallUpdate covers the parser the coordinator line in
// handleSessionUpdate uses: tool_call/tool_call_update parse (from
// both the wrapped params and a bare update), every other kind and
// id-less tool calls are rejected.
func TestParseToolCallUpdate(t *testing.T) {
	wrapped := json.RawMessage(`{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"tc-1","title":"task","kind":"other","status":"pending","rawInput":{"description":"Research","prompt":"Go deep","subagent_type":"explore"}}}`)
	upd, ok := ParseToolCallUpdate(wrapped)
	if !ok {
		t.Fatal("wrapped tool_call did not parse")
	}
	if upd.UpdateKind != ToolCallSessionUpdate || upd.ToolCallID != "tc-1" || upd.Name != "task" || upd.SessionID != "s1" {
		t.Fatalf("upd = %+v", upd)
	}
	input, isRecord := upd.RawInput.(map[string]any)
	if !isRecord || input["description"] != "Research" || input["prompt"] != "Go deep" {
		t.Fatalf("rawInput = %#v", upd.RawInput)
	}
	if len(upd.Raw) == 0 {
		t.Fatal("Raw must carry the inner update object")
	}

	bare := json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"completed","rawOutput":{"output":"done"}}`)
	upd, ok = ParseToolCallUpdate(bare)
	if !ok || upd.UpdateKind != ToolCallUpdateSessionUpdate || upd.Status != "completed" {
		t.Fatalf("bare tool_call_update = %+v ok=%v", upd, ok)
	}

	for _, raw := range []string{
		`{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"hi"}}}`,
		`{"update":{"sessionUpdate":"agent_thought_chunk","content":{"text":"…" } }}`,
		`{"update":{"sessionUpdate":"tool_call","title":"task"}}`,
		`{"update":{"sessionUpdate":"tool_call_update","status":"failed"}}`,
		`not json`,
	} {
		if _, ok := ParseToolCallUpdate(json.RawMessage(raw)); ok {
			t.Fatalf("ParseToolCallUpdate(%s) = ok, want reject", raw)
		}
	}
}

// TestToolCallSinkForwards proves registration: a fake sink gets the
// forwarded update (in the goroutine, like OnPending), and a cleared
// sink drops updates.
func TestToolCallSinkForwards(t *testing.T) {
	c := New("unused", "test")
	seen := make(chan ToolCallUpdate, 1)
	c.SetToolCallSink(func(upd ToolCallUpdate) { seen <- upd })
	c.forwardToolCallUpdate(ToolCallUpdate{UpdateKind: ToolCallSessionUpdate, ToolCallID: "tc-1", Name: "task"})
	select {
	case upd := <-seen:
		if upd.ToolCallID != "tc-1" || upd.Name != "task" {
			t.Fatalf("sink got %+v", upd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tool-call sink was not called within 2s")
	}

	c.SetToolCallSink(nil)
	c.forwardToolCallUpdate(ToolCallUpdate{ToolCallID: "tc-2"})
	select {
	case upd := <-seen:
		t.Fatalf("cleared sink got %+v, want drop", upd)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestParseChildSessionUpdate covers the opencode child-update
// parser: a status params object parses with its status lifted;
// missing childSessionId is rejected.
func TestParseChildSessionUpdate(t *testing.T) {
	upd, ok := ParseChildSessionUpdate(json.RawMessage(`{"childSessionId":"child-1","type":"status","status":"running","title":"Research"}`))
	if !ok || upd.UpdateKind != ChildSessionUpdateKind || upd.Status != "running" || upd.Title != "Research" {
		t.Fatalf("upd = %+v ok=%v", upd, ok)
	}
	if _, ok := ParseChildSessionUpdate(json.RawMessage(`{"type":"status","status":"running"}`)); ok {
		t.Fatal("missing childSessionId must be rejected")
	}
	if _, ok := ParseChildSessionUpdate(json.RawMessage(`not json`)); ok {
		t.Fatal("malformed params must be rejected")
	}
}
