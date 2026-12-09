package connectors

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeMessagingMemories is a hermetic facts table: one map per
// connection, newest first, with the Bun store rules the tool tests
// need (trim + required text, duplicate text returns the existing
// fact, 32-fact limit on new facts, unknown replace id is the
// memoryGone error). The full store semantics live in the teamapi
// tests against real SQLite.
type fakeMessagingMemories struct {
	byConnection map[string][]teamapi.MessagingMemory
}

func (f *fakeMessagingMemories) ListMessagingMemories(_ context.Context, connectionID string) ([]teamapi.MessagingMemory, error) {
	list := f.byConnection[connectionID]
	out := make([]teamapi.MessagingMemory, len(list))
	copy(out, list)
	return out, nil
}

func (f *fakeMessagingMemories) CountMessagingMemories(_ context.Context, connectionID string) (int, error) {
	return len(f.byConnection[connectionID]), nil
}

func (f *fakeMessagingMemories) SaveMessagingMemory(_ context.Context, connectionID, text, memoryID, sourceTurnID string) (teamapi.MessagingMemory, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return teamapi.MessagingMemory{}, teamapi.ErrMessagingMemoryTextRequired
	}
	if f.byConnection == nil {
		f.byConnection = map[string][]teamapi.MessagingMemory{}
	}
	list := f.byConnection[connectionID]
	for _, memory := range list {
		if memory.Text == trimmed && memory.ID != memoryID {
			if memoryID != "" {
				_, _ = f.DeleteMessagingMemory(context.Background(), connectionID, memoryID)
			}
			return memory, nil
		}
	}
	if memoryID != "" {
		for i, memory := range list {
			if memory.ID == memoryID {
				list[i].Text = trimmed
				list[i].NormalizedText = trimmed
				// A replace moves the fact to the front: newest first.
				f.byConnection[connectionID] = append([]teamapi.MessagingMemory{list[i]}, append(append([]teamapi.MessagingMemory{}, list[:i]...), list[i+1:]...)...)
				return list[i], nil
			}
		}
		return teamapi.MessagingMemory{}, teamapi.ErrMessagingMemoryGone
	}
	if len(list) >= teamapi.MessagingMemoryLimit {
		return teamapi.MessagingMemory{}, teamapi.MessagingMemoryLimitError(teamapi.MessagingMemoryLimit)
	}
	memory := teamapi.MessagingMemory{
		ID:           "memory-" + strings.ReplaceAll(trimmed, " ", "-"),
		ConnectionID: connectionID, Text: trimmed,
		NormalizedText: trimmed, Origin: "automatic",
		SourceTurnID: sourceTurnID,
	}
	f.byConnection[connectionID] = append([]teamapi.MessagingMemory{memory}, list...)
	return memory, nil
}

func (f *fakeMessagingMemories) DeleteMessagingMemory(_ context.Context, connectionID, memoryID string) (bool, error) {
	list := f.byConnection[connectionID]
	for i, memory := range list {
		if memory.ID == memoryID {
			f.byConnection[connectionID] = append(append([]teamapi.MessagingMemory{}, list[:i]...), list[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

// newMemoryRegistry builds a registry whose memory tools save to the
// fake table, with a messaging turn in flight for the connection.
func newMemoryRegistry(t *testing.T, isDirect bool) (*Registry, *fakeMessagingMemories) {
	t.Helper()
	r := NewRegistry()
	memories := &fakeMessagingMemories{}
	r.MessagingMemories = memories
	r.beginMessagingMemoryTurn("agent-1", "thread-1", "messaging-1", isDirect)
	return r, memories
}

func TestMessagingRememberToolSaves(t *testing.T) {
	r, _ := newMemoryRegistry(t, false)
	tool := mcpToolByName(t, r, "messaging_remember")
	value, err := tool.Call(context.Background(), map[string]any{"text": "The repo is openbot"})
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	result, _ := value.(map[string]any)
	if result["accepted"] != true || result["memoryId"] == "" || result["count"] != 1 || result["limit"] != 32 {
		t.Fatalf("result = %v, want accepted with memoryId, count 1, limit 32", result)
	}
	// The fact reads back from the table.
	listed, err := r.MessagingMemories.ListMessagingMemories(context.Background(), "messaging-1")
	if err != nil || len(listed) != 1 || listed[0].Text != "The repo is openbot" {
		t.Fatalf("List = %+v, %v, want the saved fact", listed, err)
	}
	// Saving the same text again returns the same fact (Bun
	// duplicate rule), not a second row.
	value, err = tool.Call(context.Background(), map[string]any{"text": "The repo is openbot"})
	if err != nil {
		t.Fatalf("duplicate tool call: %v", err)
	}
	result, _ = value.(map[string]any)
	if result["accepted"] != true || result["count"] != 1 {
		t.Fatalf("duplicate result = %v, want accepted with count 1", result)
	}
}

func TestMessagingRememberToolReplace(t *testing.T) {
	r, memories := newMemoryRegistry(t, false)
	saved, err := memories.SaveMessagingMemory(context.Background(), "messaging-1", "Old text", "", "")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	tool := mcpToolByName(t, r, "messaging_remember")
	value, err := tool.Call(context.Background(), map[string]any{"text": "New text", "memoryId": saved.ID})
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	result, _ := value.(map[string]any)
	if result["accepted"] != true || result["memoryId"] != saved.ID || result["count"] != 1 {
		t.Fatalf("result = %v, want accepted with the same id and count 1", result)
	}
	// Replacing an unknown id is the Bun memoryGone error.
	if _, err := tool.Call(context.Background(), map[string]any{"text": "Text", "memoryId": "memory-nope"}); err == nil || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("replace unknown err = %v, want the Bun memoryGone text", err)
	}
}

func TestMessagingRememberToolNoTurn(t *testing.T) {
	r := NewRegistry()
	r.MessagingMemories = &fakeMessagingMemories{}
	tool := mcpToolByName(t, r, "messaging_remember")
	if _, err := tool.Call(context.Background(), map[string]any{"text": "A fact"}); err == nil || !strings.Contains(err.Error(), "only works while answering a message") {
		t.Fatalf("no-turn err = %v, want the not-in-a-turn text", err)
	}
}

func TestMessagingRememberToolDirect(t *testing.T) {
	r, _ := newMemoryRegistry(t, true)
	tool := mcpToolByName(t, r, "messaging_remember")
	if _, err := tool.Call(context.Background(), map[string]any{"text": "A fact"}); err == nil || err.Error() != messagingMemoryDirectText {
		t.Fatalf("direct err = %v, want the Bun verbatim text", err)
	}
}

func TestMessagingRememberToolBadArgs(t *testing.T) {
	r, _ := newMemoryRegistry(t, false)
	tool := mcpToolByName(t, r, "messaging_remember")
	for name, args := range map[string]map[string]any{
		"missing text":  {},
		"unknown key":   {"text": "A fact", "connection": "messaging-1"},
		"non-string":    {"text": 42},
		"empty text":    {"text": ""},
		"long text":     {"text": strings.Repeat("x", teamapi.MessagingMemoryTextMax+1)},
		"bad memory id": {"text": "A fact", "memoryId": ""},
	} {
		if _, err := tool.Call(context.Background(), args); err == nil {
			t.Fatalf("%s: no error, want a tool failure", name)
		}
	}
	// A blank text passes the parse (like Bun's zod) and fails at
	// the save with the Bun required text.
	if _, err := tool.Call(context.Background(), map[string]any{"text": "   "}); err != teamapi.ErrMessagingMemoryTextRequired {
		t.Fatalf("blank text err = %v, want ErrMessagingMemoryTextRequired", err)
	}
}

func TestMessagingRememberToolNoSeam(t *testing.T) {
	r := NewRegistry()
	r.beginMessagingMemoryTurn("agent-1", "thread-1", "messaging-1", false)
	tool := mcpToolByName(t, r, "messaging_remember")
	if _, err := tool.Call(context.Background(), map[string]any{"text": "A fact"}); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("no-seam err = %v, want an honest unavailable error", err)
	}
}

func TestMessagingForgetMemoryTool(t *testing.T) {
	r, memories := newMemoryRegistry(t, false)
	saved, err := memories.SaveMessagingMemory(context.Background(), "messaging-1", "A fact", "", "")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	tool := mcpToolByName(t, r, "messaging_forget_memory")
	value, err := tool.Call(context.Background(), map[string]any{"memoryId": saved.ID})
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	result, _ := value.(map[string]any)
	if result["accepted"] != true {
		t.Fatalf("result = %v, want accepted", result)
	}
	if count, _ := memories.CountMessagingMemories(context.Background(), "messaging-1"); count != 0 {
		t.Fatalf("Count = %d, want 0 after forget", count)
	}
	// Forgetting an unknown id answers accepted:false with the Bun
	// verbatim reason — it is a result, not a tool error.
	value, err = tool.Call(context.Background(), map[string]any{"memoryId": "memory-nope"})
	if err != nil {
		t.Fatalf("forget unknown: %v (an unknown id is a result, not a tool error)", err)
	}
	result, _ = value.(map[string]any)
	if result["accepted"] != false || result["reason"] != messagingMemoryUnknownText {
		t.Fatalf("result = %v, want accepted:false with the Bun reason", result)
	}
}

func TestMessagingForgetMemoryToolBadArgs(t *testing.T) {
	r, _ := newMemoryRegistry(t, false)
	tool := mcpToolByName(t, r, "messaging_forget_memory")
	for name, args := range map[string]map[string]any{
		"missing id": {"text": "x"},
		"empty id":   {"memoryId": ""},
		"non-string": {"memoryId": 7},
	} {
		if _, err := tool.Call(context.Background(), args); err == nil {
			t.Fatalf("%s: no error, want a tool failure", name)
		}
	}
	// No turn in flight: the tool fails instead of deleting.
	r2 := NewRegistry()
	r2.MessagingMemories = &fakeMessagingMemories{}
	tool2 := mcpToolByName(t, r2, "messaging_forget_memory")
	if _, err := tool2.Call(context.Background(), map[string]any{"memoryId": "memory-1"}); err == nil {
		t.Fatalf("no-turn forget: no error, want a tool failure")
	}
}

func TestMessagingMemoryTurnSlot(t *testing.T) {
	r := NewRegistry()
	if _, ok := r.currentMessagingMemoryTurn(); ok {
		t.Fatalf("current turn exists before any begin")
	}
	r.beginMessagingMemoryTurn("agent-1", "thread-1", "messaging-1", false)
	turn, ok := r.currentMessagingMemoryTurn()
	if !ok || turn.connectionID != "messaging-1" || turn.isDirect {
		t.Fatalf("current = %+v, %v, want messaging-1 non-direct", turn, ok)
	}
	// A second turn takes the slot; the first turn's end must not
	// clear it (fail closed instead of saving to the wrong
	// workspace).
	r.beginMessagingMemoryTurn("agent-2", "thread-2", "messaging-2", true)
	r.endMessagingMemoryTurn("agent-1", "thread-1")
	turn, ok = r.currentMessagingMemoryTurn()
	if !ok || turn.connectionID != "messaging-2" || !turn.isDirect {
		t.Fatalf("current after foreign end = %+v, %v, want messaging-2 direct", turn, ok)
	}
	r.endMessagingMemoryTurn("agent-2", "thread-2")
	if _, ok := r.currentMessagingMemoryTurn(); ok {
		t.Fatalf("current turn still set after the owning end")
	}
}
