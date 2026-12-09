package teamapi

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

// Hermetic tests for lane chat_wire's teamapi halves: the
// file-request-id stamp gate (chat_wire_filemeta.go), the ACP
// session port over fake clients (chat_wire_contextops.go), and
// the channel-picture Router attach (chat_wire_image_ref.go). No
// network, no real userData, no real keys.

func chatWirePeer(protocol int, caps ...string) PeerContext {
	return PeerContext{SessionID: "s1", MemberID: "m1", Protocol: protocol, Capabilities: caps}
}

func TestChatWireFileRequestIDValid(t *testing.T) {
	valid := []string{
		"req-1",
		"550e8400-e29b-41d4-a716-446655440000",
		"a:b_c-D9",
		strings.Repeat("x", 128),
	}
	for _, id := range valid {
		if !ChatWireFileRequestIDValid(id) {
			t.Errorf("valid id %q rejected", id)
		}
	}
	invalid := []string{
		"",
		strings.Repeat("x", 129),
		"has space",
		"slash/id",
		"dot.id",
		"unicode-é",
		"bad!id",
	}
	for _, id := range invalid {
		if ChatWireFileRequestIDValid(id) {
			t.Errorf("invalid id %q accepted", id)
		}
	}
}

func TestChatWireShouldStampFileRequestID(t *testing.T) {
	claim := ChatWireFileRequestIDCapability
	cases := []struct {
		name   string
		peer   PeerContext
		id     string
		inline bool
		want   bool
	}{
		{"v10 claim streamed valid", chatWirePeer(10, claim), "req-1", false, true},
		{"v10 claim inline", chatWirePeer(10, claim), "req-1", true, false},
		{"v9 claim streamed", chatWirePeer(9, claim), "req-1", false, false},
		{"v10 no claim", chatWirePeer(10, "inline-file-bodies-v1"), "req-1", false, false},
		{"v10 empty caps", chatWirePeer(10), "req-1", false, false},
		{"v10 claim bad id", chatWirePeer(10, claim), "bad id!", false, false},
		{"v10 claim empty id", chatWirePeer(10, claim), "", false, false},
		{"v11 claim streamed", chatWirePeer(11, claim), "req-2", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChatWireShouldStampFileRequestID(tc.peer, tc.id, tc.inline); got != tc.want {
				t.Errorf("stamp = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestChatWireStampFileMetaMap(t *testing.T) {
	meta := map[string]any{"size": int64(3), "name": "a.png", "mimeType": "image/png"}
	out := ChatWireStampFileMetaMap(meta, "req-9", chatWirePeer(10, ChatWireFileRequestIDCapability))
	if out["requestId"] != "req-9" {
		t.Fatalf("streamed stamp missing: %v", out)
	}
	if _, mutated := meta["requestId"]; mutated {
		t.Fatal("input meta mutated")
	}

	inlineMeta := map[string]any{"size": int64(3), "inline": "AAAA"}
	out = ChatWireStampFileMetaMap(inlineMeta, "req-9", chatWirePeer(10, ChatWireFileRequestIDCapability))
	if _, present := out["requestId"]; present {
		t.Fatalf("inline meta stamped: %v", out)
	}

	out = ChatWireStampFileMetaMap(nil, "req-9", chatWirePeer(10, ChatWireFileRequestIDCapability))
	if out["requestId"] != "req-9" || len(out) != 1 {
		t.Fatalf("nil meta stamp = %v", out)
	}
}

// chatWireFakeACPClient is the in-memory ChatWireACPClient.
type chatWireFakeACPClient struct {
	ready  bool
	resets int
}

func (c *chatWireFakeACPClient) SessionReady() bool { return c.ready }
func (c *chatWireFakeACPClient) ResetSession()      { c.resets++ }

func TestChatWireACPSessionPort(t *testing.T) {
	ctx := context.Background()
	live := &chatWireFakeACPClient{ready: true}
	dead := &chatWireFakeACPClient{ready: false}
	lookup := func(agentID, threadID string) (ChatWireACPClient, bool) {
		switch threadID {
		case "t-live":
			return live, true
		case "t-dead":
			return dead, true
		default:
			return nil, false
		}
	}
	port := NewChatWireACPSessionPort(lookup)
	if port == nil {
		t.Fatal("port is nil over a lookup")
	}

	// Compact over a live session retires it (Bun handoff).
	if err := port.CompactSession(ctx, "a1", "t-live"); err != nil {
		t.Fatalf("compact live: %v", err)
	}
	if live.resets != 1 {
		t.Fatalf("compact live resets=%d, want 1", live.resets)
	}
	// Compact with no live session is the unavailable refusal.
	for _, thread := range []string{"t-dead", "t-ghost"} {
		if err := port.CompactSession(ctx, "a1", thread); !errors.Is(err, ErrPromptsExtSessionUnavailable) {
			t.Errorf("compact %s err=%v, want unavailable", thread, err)
		}
	}
	if dead.resets != 0 {
		t.Fatalf("compact dead reset the session (%d)", dead.resets)
	}
	// Reset drops a live session and no-ops on an absent one.
	if err := port.ResetSession(ctx, "a1", "t-live"); err != nil {
		t.Fatalf("reset live: %v", err)
	}
	if err := port.ResetSession(ctx, "a1", "t-ghost"); err != nil {
		t.Fatalf("reset ghost: %v", err)
	}
	if live.resets != 2 {
		t.Fatalf("resets=%d, want 2", live.resets)
	}
	// A cancelled context refuses before touching any client.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := port.CompactSession(cancelled, "a1", "t-live"); !errors.Is(err, context.Canceled) {
		t.Fatalf("compact cancelled err=%v", err)
	}
	if live.resets != 2 {
		t.Fatalf("cancelled compact reset the session (%d)", live.resets)
	}

	// Nil lookup: no port, no ops adapter (unwired stays unwired).
	if p := NewChatWireACPSessionPort(nil); p != nil {
		t.Fatalf("nil lookup port = %v, want nil", p)
	}
	if ops := ChatWireContextOps(nil); ops != nil {
		t.Fatalf("nil lookup ops = %v, want nil", ops)
	}
	ops := ChatWireContextOps(lookup)
	if ops == nil || !ops.Ready() {
		t.Fatal("ops over a lookup must be ready")
	}
}

func TestChatWireChannelPictureAttach(t *testing.T) {
	ctx := context.Background()

	// Unwired producer: routes registered, nothing announced, the
	// Router answer is the honest binary-bridge 400.
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithChatWireChannelPicture(nil); len(announced) != 0 {
		t.Fatalf("nil picture announced %v", announced)
	}
	if chatHistoryAnnounced(t, router, ChannelPictureCapability) {
		t.Fatal("channel-picture-v1 announced without a producer")
	}
	res := router.DispatchQuery(ctx, "GET", ChannelImageRoute, PeerContext{}, url.Values{"channelId": {"c1"}}, nil)
	if res.Status != 400 {
		t.Fatalf("stub GET status=%d body=%v, want honest 400", res.Status, res.Body)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after unwired attach: %v", err)
	}

	// Wired producer: announces, and a second call is idempotent.
	_, db := sqlStoreFixture(t)
	channels := NewChannelStore(db, channelAgentExists)
	picture := NewChatHistoryChannelPicture(channels, NewChanExtChannelImages(t.TempDir()), nil)
	router2 := NewRouter(newFakeStore(), "test")
	announced := router2.WithChatWireChannelPicture(picture)
	if len(announced) != 1 || announced[0] != ChannelPictureCapability {
		t.Fatalf("wired attach announced=%v", announced)
	}
	if !chatHistoryAnnounced(t, router2, ChannelPictureCapability) {
		t.Fatal("channel-picture-v1 not announced with producer")
	}
	for _, method := range []string{"PUT", "DELETE"} {
		res := router2.DispatchQuery(ctx, method, ChannelImageRoute, PeerContext{}, url.Values{"channelId": {"c1"}}, nil)
		if res.Status != 400 {
			t.Fatalf("stub %s status=%d, want honest 400", method, res.Status)
		}
	}
	if again := router2.WithChatWireChannelPicture(picture); len(again) != 1 {
		t.Fatalf("second attach announced=%v, want repeat", again)
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate after wired attach: %v", err)
	}
}
