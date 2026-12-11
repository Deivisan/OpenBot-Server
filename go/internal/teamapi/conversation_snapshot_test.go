package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// fakeSnapshotStore implements ConversationSnapshotStore only, the
// way *SQLStore.ListMessages behaves (newest-first rows).
type fakeSnapshotStore struct {
	revision uint64
	active   *string
	rows     []MessageRow // newest-first, like SQLStore
	metaErr  error
}

func (f *fakeSnapshotStore) ThreadMeta(_ context.Context, _, _ string) (uint64, *string, error) {
	if f.metaErr != nil {
		return 0, nil, f.metaErr
	}
	return f.revision, f.active, nil
}

func (f *fakeSnapshotStore) ListMessages(_ context.Context, _ string, _ *OrderKey, _ int) ([]MessageRow, error) {
	return append([]MessageRow(nil), f.rows...), nil
}

func (f *fakeSnapshotStore) CanonicalTaskID(_ context.Context, threadID, _ string) (string, error) {
	return threadID, nil
}

func (f *fakeSnapshotStore) ReadState(_ context.Context, _, _ string) (ReadState, error) {
	return ReadState{}, nil
}

func (f *fakeSnapshotStore) ReserveConversationDeltaRevision(_ context.Context, _ string) (int64, error) {
	f.revision++
	return int64(f.revision), nil
}

func TestBuildConversationSnapshotShape(t *testing.T) {
	store := &fakeSnapshotStore{
		revision: 42,
		rows: []MessageRow{
			{MessageID: "turn-1:assistant", TurnID: "turn-1", Author: "assistant", Status: "completed", CreatedAt: "2026-12-10T23:05:00.000Z", MessageJSON: `{"text":"done","itemType":"final_answer"}`},
			{MessageID: "turn-1:thought:0", TurnID: "turn-1", Author: "assistant", Status: "completed", CreatedAt: "2026-12-10T23:04:55.000Z", MessageJSON: `{"text":"thinking","itemType":"commentary"}`},
			{MessageID: "msg-user-1", TurnID: "turn-1", Author: "user", Status: "completed", CreatedAt: "2026-12-10T23:04:50.000Z", MessageJSON: `{"text":"hi"}`},
		},
	}

	snap, err := BuildConversationSnapshot(context.Background(), store, "agent-1", "thread-1")
	if err != nil {
		t.Fatalf("BuildConversationSnapshot: %v", err)
	}
	if got := snap["agentId"]; got != "agent-1" {
		t.Fatalf("agentId = %v, want agent-1 (ipc snapshot key)", got)
	}
	if got := snap["botId"]; got != "agent-1" {
		t.Fatalf("botId = %v, want agent-1 (v1 wire key)", got)
	}
	if got := snap["threadId"]; got != "thread-1" {
		t.Fatalf("threadId = %v, want thread-1", got)
	}
	if got := snap["revision"]; got != uint64(42) {
		t.Fatalf("revision = %v (%T), want 42", got, got)
	}
	if v, ok := snap["activeTurnId"].(*string); !ok || v != nil {
		t.Fatalf("activeTurnId = %v (%T), want typed nil (post-completion snapshot)", snap["activeTurnId"], snap["activeTurnId"])
	}
	if _, present := snap["readState"]; present {
		t.Fatal("readState must not ride the event snapshot")
	}

	messages, ok := snap["messages"].([]ConversationMessage)
	if !ok {
		t.Fatalf("messages = %T, want []ConversationMessage", snap["messages"])
	}
	if len(messages) != 3 {
		t.Fatalf("messages len = %d, want 3 (user, thought, assistant)", len(messages))
	}
	// Oldest-first on the wire.
	if messages[0].ID != "msg-user-1" || messages[1].ID != "turn-1:thought:0" || messages[2].ID != "turn-1:assistant" {
		t.Fatalf("order = %q, %q, %q; want user, thought, assistant", messages[0].ID, messages[1].ID, messages[2].ID)
	}
	if messages[1].ItemType != "commentary" {
		t.Fatalf("thought itemType = %q, want commentary", messages[1].ItemType)
	}
	if messages[2].Text != "done" {
		t.Fatalf("assistant text = %q, want done", messages[2].Text)
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if !strings.Contains(string(raw), `"activeTurnId":null`) {
		t.Fatalf("JSON must carry activeTurnId:null, got %s", raw)
	}
	if strings.Contains(string(raw), "readState") {
		t.Fatalf("JSON must not carry readState, got %s", raw)
	}
}

func TestBuildConversationSnapshotStoreError(t *testing.T) {
	boom := errors.New("boom")
	store := &fakeSnapshotStore{metaErr: boom}
	snap, err := BuildConversationSnapshot(context.Background(), store, "agent-1", "thread-1")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if snap != nil {
		t.Fatalf("snapshot = %v, want nil on error", snap)
	}
}
