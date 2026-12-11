package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeConversationEmitter records EmitMapForPeers calls; tests run
// the projector themselves with fabricated peer contexts (the real
// glue deep-copies per peer and drops nil projections).
type fakeConversationEmitter struct {
	calls []fakeEmitCall
}

type fakeEmitCall struct {
	payload map[string]any
	project func(map[string]any, teamapi.PeerContext) map[string]any
}

func (f *fakeConversationEmitter) EmitMapForPeers(payload map[string]any, project func(map[string]any, teamapi.PeerContext) map[string]any) {
	f.calls = append(f.calls, fakeEmitCall{payload: payload, project: project})
}

// fakeSnapshotStore implements teamapi.ConversationSnapshotStore
// with canned rows (newest-first, like *SQLStore) and a mutable
// thread revision the reserve bump advances.
type fakeSnapshotStore struct {
	revision   uint64
	rows       []teamapi.MessageRow
	metaErr    error
	reserveErr error
}

func (f *fakeSnapshotStore) ThreadMeta(_ context.Context, _, _ string) (uint64, *string, error) {
	if f.metaErr != nil {
		return 0, nil, f.metaErr
	}
	return f.revision, nil, nil
}

func (f *fakeSnapshotStore) ListMessages(_ context.Context, _ string, _ *teamapi.OrderKey, _ int) ([]teamapi.MessageRow, error) {
	return append([]teamapi.MessageRow(nil), f.rows...), nil
}

func (f *fakeSnapshotStore) CanonicalTaskID(_ context.Context, threadID, _ string) (string, error) {
	return threadID, nil
}

func (f *fakeSnapshotStore) ReadState(_ context.Context, _, _ string) (teamapi.ReadState, error) {
	return teamapi.ReadState{}, nil
}

func (f *fakeSnapshotStore) ReserveConversationDeltaRevision(_ context.Context, _ string) (int64, error) {
	if f.reserveErr != nil {
		return 0, f.reserveErr
	}
	f.revision++
	return int64(f.revision), nil
}

func doneRows() []teamapi.MessageRow {
	return []teamapi.MessageRow{
		{MessageID: "turn-9:assistant", TurnID: "turn-9", Author: "assistant", Status: "completed", CreatedAt: "2026-12-10T23:05:00.000Z", MessageJSON: `{"text":"final answer","itemType":"final_answer"}`},
		{MessageID: "msg-user-9", TurnID: "turn-9", Author: "user", Status: "completed", CreatedAt: "2026-12-10T23:04:50.000Z", MessageJSON: `{"text":"question"}`},
	}
}

func TestEmitConversationOnCompletion(t *testing.T) {
	emitter := &fakeConversationEmitter{}
	// Revision 41 = thread revision after the assistant insert
	// bump (already ahead of every delta revision in prod; the
	// completion emission must NOT reserve again — that forced a
	// second app reload and lost the scroll anchor, bug B1).
	store := &fakeSnapshotStore{revision: 41, rows: doneRows()}
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, format) }

	if !emitConversationOnCompletion(context.Background(), emitter, store, "agent-1", "thread-1", logf) {
		t.Fatal("expected emission to succeed")
	}
	if len(logs) != 0 {
		t.Fatalf("unexpected logs on success: %v", logs)
	}
	if len(emitter.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(emitter.calls))
	}
	call := emitter.calls[0]
	if call.payload["type"] != "conversation" {
		t.Fatalf("payload type = %v, want conversation", call.payload["type"])
	}
	snapshot, ok := call.payload["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("snapshot = %T, want map[string]any", call.payload["snapshot"])
	}
	if snapshot["agentId"] != "agent-1" || snapshot["botId"] != "agent-1" {
		t.Fatalf("snapshot ids = %v/%v, want agent-1/agent-1", snapshot["agentId"], snapshot["botId"])
	}
	if v, ok := snapshot["activeTurnId"].(*string); !ok || v != nil {
		t.Fatalf("activeTurnId = %v, want nil at completion", snapshot["activeTurnId"])
	}
	if rev := snapshot["revision"]; rev != uint64(41) {
		t.Fatalf("snapshot revision = %v, want thread revision 41 (no completion reserve)", rev)
	}

	// Modern mobile peer (claims agent-runtime-snapshots): the
	// projector downgrades to conversation-invalidated.
	mod :=
		call.project(call.payload, teamapi.PeerContext{Capabilities: []string{"agent-runtime-snapshots"}})
	if mod == nil || mod["type"] != "conversation-invalidated" {
		t.Fatalf("modern peer projection = %v, want conversation-invalidated", mod)
	}
	if mod["botId"] != "agent-1" || mod["revision"] != uint64(41) {
		t.Fatalf("invalidated = %v/%v, want agent-1/41", mod["botId"], mod["revision"])
	}
	if len(mod) != 3 {
		t.Fatalf("invalidated keys = %v, want exactly type/botId/revision", mod)
	}

	// Legacy peer (no claim): full snapshot passes through.
	legacy := call.project(call.payload, teamapi.PeerContext{Capabilities: []string{"sync-v1"}})
	if legacy == nil || legacy["type"] != "conversation" {
		t.Fatalf("legacy peer projection = %v, want full conversation", legacy)
	}
}

func TestEmitConversationOnCompletionGuards(t *testing.T) {
	store := &fakeSnapshotStore{revision: 41, rows: doneRows()}
	emitter := &fakeConversationEmitter{}

	if emitConversationOnCompletion(context.Background(), nil, store, "agent-1", "thread-1", nil) {
		t.Fatal("nil emitter must not emit")
	}
	if emitConversationOnCompletion(context.Background(), emitter, nil, "agent-1", "thread-1", nil) {
		t.Fatal("nil store must not emit")
	}
	if emitConversationOnCompletion(context.Background(), emitter, store, "", "thread-1", nil) {
		t.Fatal("empty agentID must not emit")
	}
	if emitConversationOnCompletion(context.Background(), emitter, store, "agent-1", "", nil) {
		t.Fatal("empty threadID must not emit")
	}
	if len(emitter.calls) != 0 {
		t.Fatalf("calls = %d, want 0 after guards", len(emitter.calls))
	}

	// Build failure: logged, nothing emitted (turn-completed
	// still goes out from the caller).
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, format) }
	brokenBuild := &fakeSnapshotStore{revision: 41, rows: doneRows(), metaErr: errors.New("meta gone")}
	if emitConversationOnCompletion(context.Background(), emitter, brokenBuild, "agent-1", "thread-1", logf) {
		t.Fatal("build error must not emit")
	}
	if len(emitter.calls) != 0 || len(logs) != 1 {
		t.Fatalf("calls=%d logs=%v, want 0 calls and 1 log", len(emitter.calls), logs)
	}
}
func TestPlanPageEventShapesCurrentThreadOnly(t *testing.T) {
	ok := planPageEvent(teamapi.Result{Status: 200, Body: map[string]any{
		"threadId": "thread-1", "revision": uint64(7),
	}}, "thread-1")
	if ok["type"] != "conversation-page" {
		t.Fatalf("event = %v, want conversation-page", ok)
	}
	if got := planPageEvent(teamapi.Result{Status: 200, Body: map[string]any{"threadId": "thread-2"}}, "thread-1"); got != nil {
		t.Fatalf("other-thread page = %v, want nil", got)
	}
	if got := planPageEvent(teamapi.Result{Status: 500, Body: map[string]any{"threadId": "thread-1"}}, "thread-1"); got != nil {
		t.Fatalf("error result = %v, want nil", got)
	}
	if got := planPageEvent(teamapi.Result{Status: 200, Body: "nope"}, "thread-1"); got != nil {
		t.Fatalf("non-map body = %v, want nil", got)
	}
}
