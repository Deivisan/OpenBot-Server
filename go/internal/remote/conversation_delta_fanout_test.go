package remote

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Hermetic tests for lane conversation_delta (remote fan-out): the
// adapter's readiness rules, and the full turns-tracker -> adapter ->
// Glue -> fake bridge path, claimed vs unclaimed peer. No network, no
// real userData, no real keys.

type conversationDeltaFakeRevisions struct{ next int64 }

func (f *conversationDeltaFakeRevisions) ReserveConversationDeltaRevision(_ context.Context, _ string) (int64, error) {
	f.next++
	return f.next, nil
}

func conversationDeltaLastPayload(t *testing.T, br *fakeBridge, before int) map[string]any {
	t.Helper()
	frames := br.sentFrames(webrtc.ChannelEvents)
	if len(frames) <= before {
		t.Fatalf("event frames=%d, want > %d", len(frames), before)
	}
	frame := frames[len(frames)-1]
	payload, _ := frame["payload"].(map[string]any)
	if payload == nil {
		raw, _ := json.Marshal(frame)
		t.Fatalf("event frame has no payload object: %s", raw)
	}
	return payload
}

func TestConversationDeltaSinkReadiness(t *testing.T) {
	// Typed-nil safety: a nil glue yields a nil interface, so the
	// tracker reports not ready instead of holding a typed nil.
	if sink := ConversationDeltaSink(nil); sink != nil {
		t.Fatalf("ConversationDeltaSink(nil)=%T, want nil interface", sink)
	}
	var zero ConversationDeltaFanOut
	if zero.Ready() {
		t.Fatal("zero fan-out reports ready")
	}
	if err := zero.EmitConversationDelta(map[string]any{}, "x", 1); !errors.Is(err, errConversationDeltaNotWired) {
		t.Fatalf("zero fan-out emit err=%v, want not-wired", err)
	}

	g, _ := bridgeBinaryTestGlue(t)
	sink := ConversationDeltaSink(g)
	if sink == nil || !sink.Ready() {
		t.Fatal("live glue sink is nil or not ready")
	}
	// A glue with no bridge is not a ready sink.
	bare := &Glue{peers: make(map[string]*peerState)}
	if ConversationDeltaSink(bare).Ready() {
		t.Fatal("bridgeless glue reports ready")
	}
	var _ teamapi.ChatFinalDeltaEmitter = sink
}

func TestConversationDeltaTrackerToFanOut(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	sink := ConversationDeltaSink(g)
	tracker := turns.NewConversationDeltaTracker(sink, &conversationDeltaFakeRevisions{next: 400})
	if !tracker.Ready() {
		t.Fatal("tracker over live sink + revision source is not ready")
	}
	ctx := context.Background()
	chunk := func(turnID, text string) turns.Event {
		return turns.Event{Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th-1", TurnID: turnID, Text: text}
	}
	setCaps := func(caps []string) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.peers["peer-1"].caps = caps
	}

	// Claimed peer: both chunks stream as conversation-delta with the
	// source itemType, the persisted-row messageId, and increasing
	// revisions from the (fake) database sequence.
	setCaps([]string{teamapi.ChatHistoryConversationDeltaCap})
	before := len(br.sentFrames(webrtc.ChannelEvents))
	if err := tracker.ObserveEvent(ctx, chunk("tu-1", "hel")); err != nil {
		t.Fatalf("chunk 1: %v", err)
	}
	if err := tracker.ObserveEvent(ctx, chunk("tu-1", "lo")); err != nil {
		t.Fatalf("chunk 2: %v", err)
	}
	payload := conversationDeltaLastPayload(t, br, before)
	if payload["type"] != "conversation-delta" || payload["itemType"] != "final_answer" || payload["delta"] != "lo" {
		t.Fatalf("claimed delta payload=%v", payload)
	}
	if payload["messageId"] != "tu-1:assistant" || payload["agentId"] != "a1" || payload["threadId"] != "th-1" || payload["turnId"] != "tu-1" {
		t.Fatalf("claimed delta identity=%v", payload)
	}
	if rev, _ := payload["revision"].(float64); rev != 402 {
		t.Fatalf("claimed delta revision=%v, want 402", payload["revision"])
	}

	// Unclaimed peer: the same wire event without itemType.
	setCaps([]string{"other-v1"})
	before = len(br.sentFrames(webrtc.ChannelEvents))
	if err := tracker.ObserveEvent(ctx, chunk("tu-2", "x")); err != nil {
		t.Fatalf("unclaimed chunk: %v", err)
	}
	payload = conversationDeltaLastPayload(t, br, before)
	if payload["type"] != "conversation-delta" || payload["delta"] != "x" {
		t.Fatalf("unclaimed delta payload=%v", payload)
	}
	if _, present := payload["itemType"]; present {
		t.Fatalf("unclaimed peer received itemType: %v", payload)
	}
	if rev, _ := payload["revision"].(float64); rev != 403 {
		t.Fatalf("unclaimed delta revision=%v, want 403", payload["revision"])
	}

	// Quiet chunks never reach the wire through the tracker either.
	before = len(br.sentFrames(webrtc.ChannelEvents))
	quiet := chunk("tu-3", "secret")
	quiet.Quiet = true
	if err := tracker.ObserveEvent(ctx, quiet); err != nil {
		t.Fatalf("quiet chunk: %v", err)
	}
	if got := len(br.sentFrames(webrtc.ChannelEvents)); got != before {
		t.Fatalf("quiet chunk emitted frames: %d -> %d", before, got)
	}
}
