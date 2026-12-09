package remote

import (
	"net/url"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Hermetic tests for lane channel_image_apply (remote halves):
// the apply dispatch wrapper over the fake picture producer, the
// hidden-filtered WirePicture glue wiring, and the apply stamp
// wrapper. Fake bridge + TempDir stores only — no network, no
// real userData, no real keys, no real image bytes beyond the
// in-memory PNG fixture the chat_wire tests already use.

func TestChannelImageApplyDispatch(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	fake := &chatWireFakePicture{
		getData: bridgeBinaryPNG(t), getMime: "image/png",
		putWire: map[string]any{"channelId": "c1"},
		delWire: map[string]any{"channelId": "c1"},
	}
	g.SetChatWireChannelPicture(fake)
	query := url.Values{"channelId": {"c1"}, "v": {"v1"}}
	peer := chatWirePicturePeer(chatWireBothCaps()...)

	// Non-picture routes fall through untouched; nil glue never handles.
	status, body, file, after, handled := g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "GET", "/v1/channels/list", query, "", "")
	if handled || status != 0 || body != nil || file != nil || after != nil {
		t.Fatalf("fallthrough = handled=%v status=%d body=%v", handled, status, body)
	}
	if _, _, _, _, handled := g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "POST", teamapi.ChannelImageRoute, query, "", ""); handled {
		t.Fatal("POST image route handled, want fallthrough")
	}
	var nilGlue *Glue
	if _, _, _, _, handled := nilGlue.ChannelImageApplyDispatchChannelImage("peer-1", peer, "GET", teamapi.ChannelImageRoute, query, "", ""); handled {
		t.Fatal("nil glue handled a picture route")
	}

	// GET reaches the producer as a streamed file result.
	status, body, file, after, handled = g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "GET", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 200 || body != nil || file == nil || after == nil {
		t.Fatalf("GET = handled=%v status=%d body=%v file=%+v after=%v", handled, status, body, file, after != nil)
	}
	if file.Name != "channel-image.png" {
		t.Fatalf("GET file name=%q", file.Name)
	}
	after()

	// PUT with a staged upload reaches the producer.
	chatWireStageUpload(t, g, "up-apply-1", "image/png", fake.getData)
	status, body, _, _, handled = g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "PUT", teamapi.ChannelImageRoute, query, "image/png", "up-apply-1")
	if !handled || status != 200 || body == nil {
		t.Fatalf("PUT = handled=%v status=%d body=%v", handled, status, body)
	}

	// DELETE answers the producer wire.
	status, body, _, _, handled = g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "DELETE", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 200 || body == nil {
		t.Fatalf("DELETE = handled=%v status=%d body=%v", handled, status, body)
	}
	if get, put, del := fake.calls(); get != 1 || put != 1 || del != 1 {
		t.Fatalf("producer calls get/put/del = %d/%d/%d, want 1/1/1", get, put, del)
	}

	// The picture-claim gate still applies through the wrapper.
	noClaim := chatWirePicturePeer(chatWireChannelChatsCapability)
	status, _, _, _, handled = g.ChannelImageApplyDispatchChannelImage("peer-1", noClaim, "GET", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 404 {
		t.Fatalf("GET without picture claim = handled=%v status=%d, want 404", handled, status)
	}
}

// TestChannelImageApplyWirePicture proves the glue wiring half of
// Lote B: a nil picture unwires (REF gate 400 channels-unsupported),
// a mounted producer wires the hidden-filtered decorator (REF
// reaches the producer — its nil channel store answers the
// producer's own unsupported text, distinct from the gate's), and
// a nil glue is a safe false.
func TestChannelImageApplyWirePicture(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	query := url.Values{"channelId": {"c1"}, "v": {"v1"}}
	peer := chatWirePicturePeer(chatWireBothCaps()...)
	router := teamapi.NewRouter(nil, "0.0.0-test")

	var nilGlue *Glue
	if nilGlue.ChannelImageApplyWirePicture(nil, router) {
		t.Fatal("nil glue reported a wired picture")
	}

	// Nil picture: unwired, honest gate refusal.
	if g.ChannelImageApplyWirePicture(nil, router) {
		t.Fatal("nil picture reported wired")
	}
	status, body, _, _, handled := g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "GET", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 400 || bridgeBinaryErrorCode(t, body) != "unsupported" {
		t.Fatalf("unwired GET = handled=%v status=%d body=%v, want gate 400", handled, status, body)
	}
	if obj, _ := body.(map[string]any); obj != nil {
		if inner, _ := obj["error"].(map[string]any); inner["message"] != "Channel chats are not supported by this connection." {
			t.Fatalf("unwired GET message = %v, want the gate text", inner["message"])
		}
	}

	// Mounted producer (channel store unwired in this fixture):
	// wiring succeeds and the REF reaches the decorated producer,
	// whose own unsupported text answers instead of the gate's.
	// The hidden-filtering behavior of that decorator over a real
	// channel is proven in the teamapi apply test.
	raw, _ := teamapi.NewChannelImageApplyPicture(nil, teamapi.NewChanExtChannelImages(t.TempDir()), nil, router)
	if !g.ChannelImageApplyWirePicture(raw, router) {
		t.Fatal("mounted producer not wired")
	}
	status, body, _, _, handled = g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "GET", teamapi.ChannelImageRoute, query, "", "")
	if !handled || status != 400 {
		t.Fatalf("wired GET = handled=%v status=%d body=%v, want producer 400", handled, status, body)
	}
	if obj, _ := body.(map[string]any); obj != nil {
		if inner, _ := obj["error"].(map[string]any); inner["message"] != "channel pictures are not served by this host" {
			t.Fatalf("wired GET message = %v, want the producer text (decorator reached)", inner["message"])
		}
	}

	// Nil picture unwires again.
	if g.ChannelImageApplyWirePicture(nil, router) {
		t.Fatal("nil picture after wiring reported wired")
	}
	status, body, _, _, _ = g.ChannelImageApplyDispatchChannelImage("peer-1", peer, "GET", teamapi.ChannelImageRoute, query, "", "")
	if status != 400 {
		t.Fatalf("re-unwired GET status=%d body=%v, want gate 400", status, body)
	}
	if obj, _ := body.(map[string]any); obj != nil {
		if inner, _ := obj["error"].(map[string]any); inner["message"] != "Channel chats are not supported by this connection." {
			t.Fatalf("re-unwired GET message = %v, want the gate text", inner["message"])
		}
	}
}

func TestChannelImageApplyStampFileRequestID(t *testing.T) {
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
		t.Run(tc.name, func(t *testing.T) {
			if got := ChannelImageApplyStampFileRequestID(tc.file, tc.requestID, tc.peer); got != tc.want {
				t.Fatalf("stamp=%q, want %q", got, tc.want)
			}
		})
	}

	// Wire-map spec of the frames.go field: streamed carries
	// requestId, inline does not.
	wire := ChannelImageApplyFileMetaWireMap(*streamed, "req-1", claimed)
	if wire["requestId"] != "req-1" || wire["name"] != "a.png" {
		t.Fatalf("streamed wire=%v, want requestId+name", wire)
	}
	wire = ChannelImageApplyFileMetaWireMap(*inline, "req-1", claimed)
	if _, present := wire["requestId"]; present {
		t.Fatalf("inline wire=%v, want no requestId", wire)
	}
}
