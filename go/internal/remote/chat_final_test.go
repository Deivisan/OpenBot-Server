package remote

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Hermetic tests for lane chat_final (remote halves): the
// channel-picture dispatch entry, the file-request-id stamp
// gate, and the conversation-delta emitter over the fake
// bridge. No network, no real userData, no real keys.

func TestChatFinalDispatchChannelImage(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	fake := &chatWireFakePicture{
		getData: bridgeBinaryPNG(t), getMime: "image/png",
		putWire: map[string]any{"channelId": "c1"},
		delWire: map[string]any{"channelId": "c1"},
	}
	g.SetChatWireChannelPicture(fake)
	query := url.Values{"channelId": {"c1"}, "v": {"v1"}}
	peer := chatWirePicturePeer(chatWireBothCaps()...)

	// Non-picture routes fall through untouched.
	status, body, file, after, handled := g.ChatFinalDispatchChannelImage("peer-1", peer, "GET", "/v1/channels/list", query, "", "")
	if handled || status != 0 || body != nil || file != nil || after != nil {
		t.Fatalf("fallthrough = handled=%v status=%d body=%v", handled, status, body)
	}
	if _, _, _, _, handled := g.ChatFinalDispatchChannelImage("peer-1", peer, "POST", teamapi.ChannelImageRoute, query, "", ""); handled {
		t.Fatal("POST image route handled, want fallthrough")
	}
	var nilGlue *Glue
	if _, _, _, _, handled := nilGlue.ChatFinalDispatchChannelImage("peer-1", peer, "GET", teamapi.ChannelImageRoute, query, "", ""); handled {
		t.Fatal("nil glue handled a picture route")
	}

	// GET through the entry point reaches the producer.
	status, body, file, after, handled = g.ChatFinalDispatchChannelImage("peer-1", peer, "GET", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 200 || body != nil || file == nil || after == nil {
		t.Fatalf("GET = handled=%v status=%d body=%v file=%+v after=%v", handled, status, body, file, after != nil)
	}
	if file.Name != "channel-image.png" {
		t.Fatalf("GET file name=%q", file.Name)
	}
	after()

	// PUT with a staged files-channel upload reaches the producer.
	chatWireStageUpload(t, g, "up-final-1", "image/png", fake.getData)
	status, body, _, _, handled = g.ChatFinalDispatchChannelImage("peer-1", peer, "PUT", teamapi.ChannelImageRoute, query, "image/png", "up-final-1")
	if !handled || status != 200 {
		t.Fatalf("PUT = handled=%v status=%d body=%v", handled, status, body)
	}

	// DELETE answers the producer wire.
	status, body, _, _, handled = g.ChatFinalDispatchChannelImage("peer-1", peer, "DELETE", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 200 || body == nil {
		t.Fatalf("DELETE = handled=%v status=%d body=%v", handled, status, body)
	}
	if get, put, del := fake.calls(); get != 1 || put != 1 || del != 1 {
		t.Fatalf("producer calls get/put/del = %d/%d/%d, want 1/1/1", get, put, del)
	}

	// The picture-claim gate still applies through the entry.
	noClaim := chatWirePicturePeer(chatWireChannelChatsCapability)
	status, _, _, _, handled = g.ChatFinalDispatchChannelImage("peer-1", noClaim, "GET", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 404 {
		t.Fatalf("GET without picture claim = handled=%v status=%d, want 404", handled, status)
	}
}

func TestChatFinalStampFileRequestID(t *testing.T) {
	streamed := &webrtc.FileMeta{Size: 4, Name: "a.png", MimeType: "image/png"}
	inline := &webrtc.FileMeta{Size: 4, Name: "a.png", MimeType: "image/png", Inline: "eA=="}
	claimed := teamapi.PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10,
		Capabilities: []string{teamapi.FileRequestIDCapability}}

	cases := []struct {
		name      string
		file      *webrtc.FileMeta
		requestID string
		peer      teamapi.PeerContext
		want      string
	}{
		{"streamed claimed p10", streamed, "req-1", claimed, "req-1"},
		{"inline never stamps", inline, "req-1", claimed, ""},
		{"protocol 9", streamed, "req-1", teamapi.PeerContext{SessionID: "s1", Protocol: 9, Capabilities: claimed.Capabilities}, ""},
		{"no claim", streamed, "req-1", teamapi.PeerContext{SessionID: "s1", Protocol: 10, Capabilities: []string{"other-v1"}}, ""},
		{"bad id spaces", streamed, "not an id", claimed, ""},
		{"bad id too long", streamed, strings.Repeat("a", 129), claimed, ""},
		{"empty id", streamed, "", claimed, ""},
		{"nil file", nil, "req-1", claimed, ""},
	}
	for _, tc := range cases {
		if got := ChatFinalStampFileRequestID(tc.file, tc.requestID, tc.peer); got != tc.want {
			t.Errorf("%s: stamp=%q, want %q", tc.name, got, tc.want)
		}
	}

	// Wire-map spec of the frames.go field: streamed carries
	// requestId, inline does not, and the meta is not mutated.
	wire := ChatFinalFileMetaWireMap(*streamed, "req-1", claimed)
	if wire["requestId"] != "req-1" || wire["name"] != "a.png" {
		t.Fatalf("streamed wire=%v, want requestId+name", wire)
	}
	wire = ChatFinalFileMetaWireMap(*inline, "req-1", claimed)
	if _, present := wire["requestId"]; present {
		t.Fatalf("inline wire=%v, want no requestId", wire)
	}
}

func chatFinalLastEventPayload(t *testing.T, br *fakeBridge, before int) map[string]any {
	t.Helper()
	frames := br.sentFrames(webrtc.ChannelEvents)
	if len(frames) <= before {
		t.Fatalf("event frames=%d, want > %d", len(frames), before)
	}
	return frames[len(frames)-1]
}

func TestChatFinalDeltaEmitter(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	if !g.Ready() {
		t.Fatal("live glue reports not ready")
	}
	var nilGlue *Glue
	if nilGlue.Ready() {
		t.Fatal("nil glue reports ready")
	}
	source := map[string]any{
		"agentId": "a1", "threadId": "th-1", "turnId": "tu-1",
		"messageId": "m1", "createdAt": "2026-12-09T00:00:00Z",
		"itemType": "final_answer",
	}

	setCaps := func(caps []string) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.peers["peer-1"].caps = caps
	}

	// Claimed peer: itemType rides the delta.
	setCaps([]string{teamapi.ChatHistoryConversationDeltaCap})
	before := len(br.sentFrames(webrtc.ChannelEvents))
	if err := g.EmitConversationDelta(source, "hel", 3); err != nil {
		t.Fatalf("emit delta: %v", err)
	}
	frame := chatFinalLastEventPayload(t, br, before)
	payload, _ := frame["payload"].(map[string]any)
	if payload == nil {
		raw, _ := json.Marshal(frame)
		t.Fatalf("event frame has no payload object: %s", raw)
	}
	if payload["type"] != "conversation-delta" || payload["itemType"] != "final_answer" || payload["delta"] != "hel" {
		t.Fatalf("claimed delta payload=%v", payload)
	}

	// Unclaimed peer: same event, itemType stripped.
	setCaps([]string{"other-v1"})
	before = len(br.sentFrames(webrtc.ChannelEvents))
	if err := g.EmitAgentTaskConversationDelta(source, "lo", 4, "task-1"); err != nil {
		t.Fatalf("emit task delta: %v", err)
	}
	frame = chatFinalLastEventPayload(t, br, before)
	payload, _ = frame["payload"].(map[string]any)
	if payload == nil || payload["type"] != "agent-task-conversation-delta" || payload["taskId"] != "task-1" {
		t.Fatalf("unclaimed task delta payload=%v", payload)
	}
	if _, present := payload["itemType"]; present {
		t.Fatalf("unclaimed peer received itemType: %v", payload)
	}

	// Incomplete source errors and sends nothing; a nil glue
	// errors instead of panicking.
	before = len(br.sentFrames(webrtc.ChannelEvents))
	if err := g.EmitConversationDelta(map[string]any{"agentId": "a1"}, "x", 1); err == nil {
		t.Fatal("incomplete source emitted without error")
	}
	if err := nilGlue.EmitConversationDelta(source, "x", 1); err == nil {
		t.Fatal("nil glue emitted without error")
	}
	if got := len(br.sentFrames(webrtc.ChannelEvents)); got != before {
		t.Fatalf("event frames grew on refused emits: %d -> %d", before, got)
	}
	// Compile-time seam: the Glue satisfies the teamapi emitter.
	var _ teamapi.ChatFinalDeltaEmitter = g
}
