package teamapi

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// Hermetic tests for lane chat_final (teamapi halves): the
// message-client-id late wrap (attach/order diagnosis), the
// conversation-delta fan-out projector + announce gate, and
// the channel-picture hidden-agents decorator. No network, no
// real userData, no real keys.

func chatFinalAnnounced(t *testing.T, router *Router, name string) bool {
	t.Helper()
	for _, got := range router.Capabilities() {
		if got == name {
			return true
		}
	}
	return false
}

// TestChatFinalClientIDLateWrapOrder reproduces the daemon boot
// order bug and its repair: WithChatHistoryCapabilities at L503
// (before WithTurnDriver at L639) wraps nothing; the late
// chat_final wrap after the driver installs the dedupe and
// announces.
func TestChatFinalClientIDLateWrapOrder(t *testing.T) {
	starts := 0
	driver := &fakeTurnDriver{
		startTaskFn: func(_ context.Context, agentID, _, _ string) (Task, error) {
			starts++
			return Task{ID: "task-1", AgentID: agentID, ThreadID: "th-1", Origin: "user", State: "idle", QueuedMessages: []any{}, CreatedAt: "2026-12-09T00:00:00Z", UpdatedAt: "2026-12-09T00:00:00Z"}, nil
		},
	}

	// Daemon order today: early attach, then the turn driver.
	router := NewRouter(newFakeStore(), "test")
	router.WithChatHistoryCapabilities(ChatHistoryDeps{})
	if chatFinalAnnounced(t, router, ChatHistoryMessageClientIDCap) {
		t.Fatal("client-id announced before the turn driver (early attach)")
	}
	router.WithTurnDriver(driver)
	if chatFinalAnnounced(t, router, ChatHistoryMessageClientIDCap) {
		t.Fatal("client-id announced by the turn driver alone (no wrap)")
	}
	if router.ChatFinalMessageClientIDInstalled() {
		t.Fatal("wrap marked installed before the late attach")
	}

	// The repair: one late, surgical wrap.
	if got := router.WithChatFinalMessageClientID(nil); len(got) != 1 || got[0] != ChatHistoryMessageClientIDCap {
		t.Fatalf("late wrap announced=%v, want [message-client-id-v1]", got)
	}
	if !chatFinalAnnounced(t, router, ChatHistoryMessageClientIDCap) {
		t.Fatalf("message-client-id-v1 not announced after late wrap: caps=%v", router.Capabilities())
	}
	if !router.ChatFinalMessageClientIDInstalled() {
		t.Fatal("wrap not marked installed after the late attach")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after late wrap: %v", err)
	}

	// Dedupe is live on the wrapped start handler.
	body := `{"agentId":"a1","text":"hi","clientMessageId":"client-1"}`
	first := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	second := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if first.Status != 200 || second.Status != 200 || starts != 1 {
		t.Fatalf("duplicate start: status=%d/%d driver starts=%d, want replay with 1", first.Status, second.Status, starts)
	}

	// Idempotent: a second call announces nothing new and the
	// dedupe still short-circuits (no nested registry).
	if got := router.WithChatFinalMessageClientID(nil); len(got) != 0 {
		t.Fatalf("second late wrap announced=%v, want none", got)
	}
	dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if starts != 1 {
		t.Fatalf("starts=%d after second wrap + replay, want 1", starts)
	}
	dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"a1","text":"hi","clientMessageId":"client-2"}`)
	if starts != 2 {
		t.Fatalf("starts=%d after a new client id, want 2", starts)
	}

	// Calling the late wrap BEFORE the driver installs the
	// handlers announces nothing (honest gate), and a retry
	// after the driver succeeds.
	early := NewRouter(newFakeStore(), "test")
	if got := early.WithChatFinalMessageClientID(nil); len(got) != 0 {
		t.Fatalf("pre-driver wrap announced=%v, want none", got)
	}
	if chatFinalAnnounced(t, early, ChatHistoryMessageClientIDCap) {
		t.Fatal("client-id announced without send handlers")
	}
	early.WithTurnDriver(&fakeTurnDriver{})
	if got := early.WithChatFinalMessageClientID(nil); len(got) != 1 {
		t.Fatalf("post-driver retry announced=%v, want [message-client-id-v1]", got)
	}
}

// chatFinalFakeEmitter is a recording ChatFinalDeltaEmitter.
type chatFinalFakeEmitter struct {
	ready    bool
	conv     []map[string]any
	taskConv []map[string]any
}

func (f *chatFinalFakeEmitter) Ready() bool { return f.ready }

func (f *chatFinalFakeEmitter) EmitConversationDelta(source map[string]any, delta string, _ int64) error {
	f.conv = append(f.conv, source)
	return nil
}

func (f *chatFinalFakeEmitter) EmitAgentTaskConversationDelta(source map[string]any, delta string, _ int64, _ string) error {
	f.taskConv = append(f.taskConv, source)
	return nil
}

func TestChatFinalDeltaProjectorAndGate(t *testing.T) {
	payload := map[string]any{
		"type": "conversation-delta", "agentId": "a1", "threadId": "th-1",
		"turnId": "tu-1", "messageId": "m1", "delta": "hel",
		"createdAt": "2026-12-09T00:00:00Z", "revision": float64(3),
		"itemType": "final_answer",
	}
	claimed := PeerContext{SessionID: "s1", Protocol: 10, Capabilities: []string{ChatHistoryConversationDeltaCap}}
	unclaimed := PeerContext{SessionID: "s1", Protocol: 10, Capabilities: []string{"something-else-v1"}}
	noList := PeerContext{SessionID: "s1", Protocol: 10}

	got := ChatFinalProjectDeltaForPeer(payload, claimed)
	if got["itemType"] != "final_answer" {
		t.Fatalf("claimed peer itemType=%v, want final_answer", got["itemType"])
	}
	got = ChatFinalProjectDeltaForPeer(payload, unclaimed)
	if _, present := got["itemType"]; present {
		t.Fatalf("unclaimed peer kept itemType: %v", got)
	}
	if got["delta"] != "hel" {
		t.Fatalf("unclaimed peer lost the event body: %v", got)
	}
	got = ChatFinalProjectDeltaForPeer(payload, noList)
	if got["itemType"] != "final_answer" {
		t.Fatalf("no-capability-list peer itemType=%v, want kept (local rule)", got["itemType"])
	}
	if payload["itemType"] != "final_answer" {
		t.Fatal("projector mutated its input")
	}

	// Invalid itemType: stripped for a claimed peer, event kept.
	bad := map[string]any{"type": "conversation-delta", "delta": "x", "itemType": strings.Repeat("i", 200)}
	got = ChatFinalProjectDeltaForPeer(bad, claimed)
	if _, present := got["itemType"]; present || got["delta"] != "x" {
		t.Fatalf("invalid itemType projection = %v, want stripped event", got)
	}

	// Agent-task twin, non-delta passthrough, nil drop.
	taskPayload := map[string]any{"type": "agent-task-conversation-delta", "taskId": "t1", "itemType": "final_answer"}
	if got := ChatFinalProjectDeltaForPeer(taskPayload, unclaimed); got["itemType"] != nil {
		if _, present := got["itemType"]; present {
			t.Fatalf("agent-task twin kept itemType for unclaimed peer: %v", got)
		}
	}
	other := map[string]any{"type": "turn-completed", "turnId": "tu-1"}
	if got := ChatFinalProjectDeltaForPeer(other, unclaimed); got["type"] != "turn-completed" {
		t.Fatalf("non-delta payload changed: %v", got)
	}
	if got := ChatFinalProjectDeltaForPeer(nil, claimed); got != nil {
		t.Fatalf("nil payload projected to %v, want drop", got)
	}

	// Announce gate: only a Ready emitter announces.
	router := NewRouter(newFakeStore(), "test")
	if got := router.WithChatFinalConversationDelta(nil); len(got) != 0 {
		t.Fatalf("nil emitter announced=%v, want none", got)
	}
	notReady := &chatFinalFakeEmitter{ready: false}
	if got := router.WithChatFinalConversationDelta(notReady); len(got) != 0 {
		t.Fatalf("not-ready emitter announced=%v, want none", got)
	}
	if chatFinalAnnounced(t, router, ChatHistoryConversationDeltaCap) {
		t.Fatal("delta announced without a ready emitter")
	}
	ready := &chatFinalFakeEmitter{ready: true}
	if got := router.WithChatFinalConversationDelta(ready); len(got) != 1 || got[0] != ChatHistoryConversationDeltaCap {
		t.Fatalf("ready emitter announced=%v, want [conversation-delta-item-type-v1]", got)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after delta announce: %v", err)
	}
	// The seam methods are exercised by the remote emitter;
	// here the fake only proves the interface shape compiles.
	_ = ready.EmitConversationDelta(payload, "x", 1)
	_ = ready.EmitAgentTaskConversationDelta(payload, "x", 1, "t1")
	if len(ready.conv) != 1 || len(ready.taskConv) != 1 {
		t.Fatalf("fake emitter calls conv=%d task=%d, want 1/1", len(ready.conv), len(ready.taskConv))
	}
}

// chatFinalHiddenFake is a fixed hidden-agents store.
type chatFinalHiddenFake struct {
	set map[string]bool
}

func (f chatFinalHiddenFake) HiddenSet() map[string]bool {
	out := make(map[string]bool, len(f.set))
	for id := range f.set {
		out[id] = true
	}
	return out
}

func (f chatFinalHiddenFake) Snapshot() []hidden.Entry { return nil }

func (f chatFinalHiddenFake) Set(string, bool) ([]hidden.Entry, error) { return nil, nil }

// TestChatFinalHiddenPictureDecorator proves the REF-path
// repair: the raw producer with a hand-built REF request
// (no HiddenAgents) fail-opens on an all-hidden channel; the
// decorator's snapshot makes the same call answer 404.
func TestChatFinalHiddenPictureDecorator(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic) // members a1, a2
	router.WithHiddenAgents(chatFinalHiddenFake{set: map[string]bool{"a1": true, "a2": true}})

	images := NewChanExtChannelImages(t.TempDir())
	svc := NewChatHistoryChannelPicture(channelStore, images, nil)

	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte("fake-pixels")...)
	wire, err := svc.PutImage(ctx, Request{}, "c1", "image/png", png)
	if err != nil {
		t.Fatalf("put png (privileged local): %v", err)
	}
	imageURL, _ := wire["imageUrl"].(string)
	parsed, err := url.Parse(imageURL)
	if err != nil {
		t.Fatalf("parse imageUrl: %v", err)
	}
	version := parsed.Query().Get("v")

	// Unprivileged remote peer, REF-shaped request (no hidden
	// snapshot — chatWirePictureRequest builds exactly this).
	remoteReq := Request{Peer: PeerContext{SessionID: "s1", MemberID: "m1", Role: "member", Protocol: 10}}
	if _, _, err := svc.GetImage(ctx, remoteReq, "c1", version); err != nil {
		t.Fatalf("raw producer on REF-shaped request: %v (baseline fail-open changed)", err)
	}

	decorated := ChatFinalHiddenPictureFor(svc, router)
	if _, _, err := decorated.GetImage(ctx, remoteReq, "c1", version); err == nil {
		t.Fatal("decorated GET served an all-hidden channel picture")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("decorated GET err=%v, want 404", err)
	}
	if _, err := decorated.PutImage(ctx, remoteReq, "c1", "image/png", png); err == nil {
		t.Fatal("decorated PUT accepted an all-hidden channel")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("decorated PUT err=%v, want 404", err)
	}
	if _, err := decorated.DeleteImage(ctx, remoteReq, "c1"); err == nil {
		t.Fatal("decorated DELETE accepted an all-hidden channel")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("decorated DELETE err=%v, want 404", err)
	}

	// A nil Router leaves requests untouched (passthrough).
	bare := ChatFinalHiddenPictureFor(svc, nil)
	if _, _, err := bare.GetImage(ctx, remoteReq, "c1", version); err != nil {
		t.Fatalf("nil-router decorator changed the request: %v", err)
	}
}
