package teamapi

import (
	"context"
	"strings"
	"testing"
)

// Hermetic tests for lane conversation_delta (teamapi halves): the
// per-peer projector alias, the dual ready gate (emitter AND source),
// and the real SQLStore revision reservation. Fixtures only — no
// network, no real userData, no real keys.

type conversationDeltaFakeEmitter struct{ ready bool }

func (f *conversationDeltaFakeEmitter) Ready() bool { return f.ready }
func (f *conversationDeltaFakeEmitter) EmitConversationDelta(map[string]any, string, int64) error {
	return nil
}
func (f *conversationDeltaFakeEmitter) EmitAgentTaskConversationDelta(map[string]any, string, int64, string) error {
	return nil
}

type conversationDeltaFakeSource struct{ ready bool }

func (f *conversationDeltaFakeSource) Ready() bool { return f.ready }

func conversationDeltaAnnounced(t *testing.T, router *Router, name string) bool {
	t.Helper()
	for _, got := range router.Capabilities() {
		if got == name {
			return true
		}
	}
	return false
}

func TestConversationDeltaProjectForPeer(t *testing.T) {
	payload := map[string]any{
		"type": "conversation-delta", "agentId": "a1", "threadId": "th-1",
		"turnId": "tu-1", "messageId": "tu-1:assistant", "delta": "hel",
		"createdAt": "2026-12-09T12:00:00.000Z", "revision": float64(101),
		"itemType": "final_answer",
	}
	claimed := PeerContext{SessionID: "s1", Protocol: 10, Capabilities: []string{ChatHistoryConversationDeltaCap}}
	unclaimed := PeerContext{SessionID: "s1", Protocol: 10, Capabilities: []string{"something-else-v1"}}
	noList := PeerContext{SessionID: "s1", Protocol: 10}

	if got := ConversationDeltaProjectForPeer(payload, claimed); got["itemType"] != "final_answer" {
		t.Fatalf("claimed peer itemType=%v, want final_answer", got["itemType"])
	}
	got := ConversationDeltaProjectForPeer(payload, unclaimed)
	if _, present := got["itemType"]; present {
		t.Fatalf("unclaimed peer kept itemType: %v", got)
	}
	if got["revision"] != float64(101) || got["delta"] != "hel" {
		t.Fatalf("unclaimed peer lost event body: %v", got)
	}
	if got := ConversationDeltaProjectForPeer(payload, noList); got["itemType"] != "final_answer" {
		t.Fatalf("no-capability-list peer itemType=%v, want kept (local rule)", got["itemType"])
	}
	if payload["itemType"] != "final_answer" {
		t.Fatal("projector mutated its input")
	}

	// Invalid itemType strips instead of failing the fan-out; the
	// agent-task twin and non-delta passthrough behave the same.
	bad := map[string]any{"type": "conversation-delta", "delta": "x", "itemType": strings.Repeat("i", 200)}
	if got := ConversationDeltaProjectForPeer(bad, claimed); got["delta"] != "x" {
		t.Fatalf("invalid itemType projection=%v, want stripped event", got)
	} else if _, present := got["itemType"]; present {
		t.Fatalf("invalid itemType kept: %v", got)
	}
	taskPayload := map[string]any{"type": "agent-task-conversation-delta", "taskId": "t1", "itemType": "final_answer"}
	if got := ConversationDeltaProjectForPeer(taskPayload, unclaimed); got["itemType"] != nil {
		if _, present := got["itemType"]; present {
			t.Fatalf("agent-task twin kept itemType for unclaimed peer: %v", got)
		}
	}
	other := map[string]any{"type": "turn-completed", "turnId": "tu-1"}
	if got := ConversationDeltaProjectForPeer(other, unclaimed); got["type"] != "turn-completed" {
		t.Fatalf("non-delta payload changed: %v", got)
	}
	if got := ConversationDeltaProjectForPeer(nil, claimed); got != nil {
		t.Fatalf("nil payload projected to %v, want drop", got)
	}
}

func TestConversationDeltaAttachGate(t *testing.T) {
	capName := ChatHistoryConversationDeltaCap
	cases := []struct {
		name         string
		emitter      ChatFinalDeltaEmitter
		source       ConversationDeltaReadySource
		wantAnnounce bool
	}{
		{name: "nil emitter nil source", emitter: nil, source: nil},
		{name: "ready emitter nil source", emitter: &conversationDeltaFakeEmitter{ready: true}, source: nil},
		{name: "nil emitter ready source", emitter: nil, source: &conversationDeltaFakeSource{ready: true}},
		{name: "not-ready emitter ready source", emitter: &conversationDeltaFakeEmitter{}, source: &conversationDeltaFakeSource{ready: true}},
		{name: "ready emitter not-ready source", emitter: &conversationDeltaFakeEmitter{ready: true}, source: &conversationDeltaFakeSource{}},
		{name: "both ready", emitter: &conversationDeltaFakeEmitter{ready: true}, source: &conversationDeltaFakeSource{ready: true}, wantAnnounce: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter(newFakeStore(), "test")
			got := router.WithConversationDeltaSource(tc.emitter, tc.source)
			if tc.wantAnnounce {
				if len(got) != 1 || got[0] != capName {
					t.Fatalf("announced=%v, want [%s]", got, capName)
				}
				if !conversationDeltaAnnounced(t, router, capName) {
					t.Fatal("capability not in manifest after both-ready attach")
				}
				if err := router.Validate(); err != nil {
					t.Fatalf("Validate after announce: %v", err)
				}
			} else {
				if len(got) != 0 {
					t.Fatalf("announced=%v, want none", got)
				}
				if conversationDeltaAnnounced(t, router, capName) {
					t.Fatalf("%s announced without both halves ready", capName)
				}
				if err := router.Validate(); err != nil {
					t.Fatalf("Validate after gated attach: %v", err)
				}
			}
		})
	}

	// A nil Router is a no-op, and re-attaching when ready is stable.
	var nilRouter *Router
	if got := nilRouter.WithConversationDeltaSource(&conversationDeltaFakeEmitter{ready: true}, &conversationDeltaFakeSource{ready: true}); len(got) != 0 {
		t.Fatalf("nil router announced=%v, want none", got)
	}
	router := NewRouter(newFakeStore(), "test")
	emitter := &conversationDeltaFakeEmitter{ready: true}
	source := &conversationDeltaFakeSource{ready: true}
	router.WithConversationDeltaSource(emitter, source)
	if got := router.WithConversationDeltaSource(emitter, source); len(got) != 1 {
		t.Fatalf("re-attach announced=%v, want [%s]", got, capName)
	}
	if !conversationDeltaAnnounced(t, router, capName) {
		t.Fatal("capability lost after re-attach")
	}
}

func TestConversationDeltaReserveRevision(t *testing.T) {
	s, _ := sqlStoreFixture(t) // th1 starts at last_event_sequence 3
	ctx := context.Background()

	// Each reserve returns the next value in the snapshot's own
	// revision space and advances ThreadMeta with it.
	for want := int64(4); want <= 6; want++ {
		got, err := s.ReserveConversationDeltaRevision(ctx, "th1")
		if err != nil {
			t.Fatalf("reserve %d: %v", want, err)
		}
		if got != want {
			t.Fatalf("reserve=%d, want %d", got, want)
		}
	}
	if rev, _, err := s.ThreadMeta(ctx, "a1", "th1"); err != nil || rev != 6 {
		t.Fatalf("ThreadMeta revision=%d (%v), want 6 after three reserves", rev, err)
	}

	// The end-of-turn persist bump continues from the reserved space
	// (snapshot revision stays ahead of every emitted delta).
	if err := s.InsertMessage(ctx, "th1", "tu-1:assistant", "tu-1", "assistant", "completed", "final_answer", "hi"); err != nil {
		t.Fatalf("InsertMessage: %v", err)
	}
	if rev, _, err := s.ThreadMeta(ctx, "a1", "th1"); err != nil || rev != 7 {
		t.Fatalf("ThreadMeta revision=%d (%v), want 7", rev, err)
	}
	if got, err := s.ReserveConversationDeltaRevision(ctx, "th1"); err != nil || got != 8 {
		t.Fatalf("reserve after persist=%d (%v), want 8", got, err)
	}

	// Unknown/empty thread and a nil store error instead of inventing
	// a revision.
	if _, err := s.ReserveConversationDeltaRevision(ctx, "no-such-thread"); err == nil {
		t.Fatal("unknown thread reserved a revision")
	}
	if _, err := s.ReserveConversationDeltaRevision(ctx, ""); err == nil {
		t.Fatal("empty thread reserved a revision")
	}
	var nilStore *SQLStore
	if _, err := nilStore.ReserveConversationDeltaRevision(ctx, "th1"); err == nil {
		t.Fatal("nil store reserved a revision")
	}
	// The failed reserves above did not move the sequence.
	if rev, _, err := s.ThreadMeta(ctx, "a1", "th1"); err != nil || rev != 8 {
		t.Fatalf("ThreadMeta revision=%d (%v), want 8 (failures did not bump)", rev, err)
	}
}
