package remote

import (
	"bytes"
	"context"
	"net/url"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Hermetic tests for the chat_wire REF handlers
// (chat_wire_image_routes.go) and the file-request-id stamp gate
// (chat_wire_filemeta.go) over a fake bridge peer and a fake
// picture producer. No network, no real userData, no real keys.

// chatWireFakePicture records calls and answers programmably.
type chatWireFakePicture struct {
	mu        sync.Mutex
	getCalls  int
	getID     string
	getVer    string
	getMember string
	getData   []byte
	getMime   string
	getErr    error
	putCalls  int
	putID     string
	putMime   string
	putData   []byte
	putWire   map[string]any
	putErr    error
	delCalls  int
	delID     string
	delWire   map[string]any
	delErr    error
}

func (f *chatWireFakePicture) GetImage(_ context.Context, req teamapi.Request, channelID, version string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	f.getID, f.getVer, f.getMember = channelID, version, req.Peer.MemberID
	return f.getData, f.getMime, f.getErr
}

func (f *chatWireFakePicture) PutImage(_ context.Context, req teamapi.Request, channelID, contentType string, data []byte) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putCalls++
	f.putID, f.putMime, f.putData = channelID, contentType, append([]byte(nil), data...)
	return f.putWire, f.putErr
}

func (f *chatWireFakePicture) DeleteImage(_ context.Context, _ teamapi.Request, channelID string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delCalls++
	f.delID = channelID
	return f.delWire, f.delErr
}

func (f *chatWireFakePicture) calls() (int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getCalls, f.putCalls, f.delCalls
}

func chatWirePicturePeer(caps ...string) teamapi.PeerContext {
	return teamapi.PeerContext{
		SessionID: "session-1", MemberID: "member-1", Role: "member", Protocol: 10,
		Capabilities: caps,
	}
}

func chatWireBothCaps() []string {
	return []string{teamapi.ChannelPictureCapability, chatWireChannelChatsCapability}
}

// chatWireStageUpload drives one real files-channel upload
// (file-open + chunk + file-complete) with the given mime so the
// PUT handler consumes it through files.Store.TakeStaged exactly
// like a phone upload (the instanceBinaryStageUpload pattern).
func chatWireStageUpload(t *testing.T, g *Glue, transferID, mime string, data []byte) {
	t.Helper()
	replies := g.files.Control(map[string]any{
		"type": "file-open", "transferId": transferID, "name": "upload",
		"mimeType": mime, "size": float64(len(data)),
		"sha256": instanceBinarySHA256(data),
	})
	if len(replies) == 0 || replies[0]["type"] != "file-ack" {
		t.Fatalf("file-open replies = %v, want ack", replies)
	}
	if len(data) > 0 {
		if replies := g.files.Chunk(webrtc.EncodeFileChunk(transferID, 0, data)); len(replies) != 0 {
			t.Fatalf("file chunk replies = %v, want none", replies)
		}
	}
	if replies := g.files.Control(map[string]any{"type": "file-complete", "transferId": transferID}); len(replies) != 0 {
		t.Fatalf("file-complete replies = %v, want none", replies)
	}
}

func TestChatWireChannelImageDispatchHelper(t *testing.T) {
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if !ChatWireIsChannelImageDispatch(method, teamapi.ChannelImageRoute) {
			t.Errorf("%s image route not dispatched", method)
		}
	}
	if ChatWireIsChannelImageDispatch("POST", teamapi.ChannelImageRoute) {
		t.Error("POST image route dispatched")
	}
	if ChatWireIsChannelImageDispatch("GET", "/v1/channels/list") {
		t.Error("other path dispatched as image")
	}
	if name := chatWireImageName("image/jpeg; charset=binary"); name != "channel-image.jpg" {
		t.Errorf("jpeg name = %q", name)
	}
	if name := chatWireImageName("application/octet-stream"); name != "channel-image" {
		t.Errorf("unknown mime name = %q", name)
	}
}

func TestChatWireChannelImageGet(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	png := bridgeBinaryPNG(t)
	fake := &chatWireFakePicture{getData: png, getMime: "image/png"}
	g.SetChatWireChannelPicture(fake)
	query := url.Values{"channelId": {"c1"}, "v": {"v42"}}

	// Streamed: meta on rpc, bytes over the files channel.
	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	status, body, meta, after := g.refChatWireChannelImageGet("peer-1", chatWirePicturePeer(chatWireBothCaps()...), query)
	if status != 200 || body != nil || meta == nil || after == nil {
		t.Fatalf("get streamed = %d, %v, %+v, after=%v", status, body, meta, after != nil)
	}
	if meta.Name != "channel-image.png" || meta.MimeType != "image/png" || meta.Size != int64(len(png)) || meta.Inline != "" {
		t.Fatalf("get meta = %+v", meta)
	}
	after()
	got, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	if !bytes.Equal(got, png) {
		t.Fatalf("streamed bytes %d, want the PNG", len(got))
	}
	fake.mu.Lock()
	if fake.getID != "c1" || fake.getVer != "v42" || fake.getMember != "member-1" {
		t.Fatalf("producer saw id=%q v=%q member=%q", fake.getID, fake.getVer, fake.getMember)
	}
	fake.mu.Unlock()

	// Inline claim: body rides result.file, nothing streams.
	peer := chatWirePicturePeer(append(chatWireBothCaps(), teamapi.InlineFileBodiesCapability)...)
	status, _, meta, after = g.refChatWireChannelImageGet("peer-1", peer, query)
	if status != 200 || meta == nil || !meta.IsInline() || after != nil {
		t.Fatalf("get inline = %d, %+v, after=%v", status, meta, after != nil)
	}
	if data, err := meta.InlineBytes(); err != nil || !bytes.Equal(data, png) {
		t.Fatalf("inline bytes mismatch: %v", err)
	}
}

func TestChatWireChannelImageGates(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	fake := &chatWireFakePicture{}
	g.SetChatWireChannelPicture(fake)
	query := url.Values{"channelId": {"c1"}}

	// No channel-picture claim: route unmatched (Bun 404), producer
	// never called.
	status, body, meta, _ := g.refChatWireChannelImageGet("peer-1",
		chatWirePicturePeer(chatWireChannelChatsCapability), query)
	if status != 404 || meta != nil || bridgeBinaryErrorCode(t, body) != "not_found" {
		t.Fatalf("no picture claim = %d, %v", status, body)
	}
	// Picture claim but no channel-chats claim: 400 unsupported.
	status, body, meta, _ = g.refChatWireChannelImageGet("peer-1",
		chatWirePicturePeer(teamapi.ChannelPictureCapability), query)
	if status != 400 || meta != nil || bridgeBinaryErrorCode(t, body) != "unsupported" {
		t.Fatalf("no chats claim = %d, %v", status, body)
	}
	if obj, _ := body.(map[string]any); obj != nil {
		if inner, _ := obj["error"].(map[string]any); inner["message"] != "Channel chats are not supported by this connection." {
			t.Fatalf("no chats claim message = %v", inner["message"])
		}
	}
	if get, put, del := fake.calls(); get+put+del != 0 {
		t.Fatalf("producer called behind gates: %d/%d/%d", get, put, del)
	}

	// Unwired glue (fresh, no setter): both claims still answer 400.
	g2, _ := bridgeBinaryTestGlue(t)
	status, body, meta, _ = g2.refChatWireChannelImageDelete("peer-1", chatWirePicturePeer(chatWireBothCaps()...), query)
	if status != 400 || meta != nil || bridgeBinaryErrorCode(t, body) != "unsupported" {
		t.Fatalf("unwired delete = %d, %v", status, body)
	}

	// Unauthenticated peer: refused before claims or producer.
	status, body, meta, _ = g.refChatWireChannelImageGet("peer-other", chatWirePicturePeer(chatWireBothCaps()...), query)
	if status != 401 || meta != nil || bridgeBinaryErrorCode(t, body) != "unauthenticated" {
		t.Fatalf("unauthenticated get = %d, %v", status, body)
	}
}

func TestChatWireChannelImagePut(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	peer := chatWirePicturePeer(chatWireBothCaps()...)
	query := url.Values{"channelId": {"c1"}}
	wire := map[string]any{"id": "c1", "imageUrl": "openbot-avatar://channel/c1?v=1&type=image/png"}
	fake := &chatWireFakePicture{putWire: wire}
	g.SetChatWireChannelPicture(fake)

	// Staged png: the staged mime wins over the payload contentType.
	png := bridgeBinaryPNG(t)
	chatWireStageUpload(t, g, "up-put-1", "image/png", png)
	status, body, meta, after := g.refChatWireChannelImagePut("peer-1", peer, query, "application/octet-stream", "up-put-1")
	if status != 200 || meta != nil || after != nil {
		t.Fatalf("put = %d, %+v, after=%v", status, meta, after != nil)
	}
	if got, _ := body.(map[string]any)["imageUrl"].(string); got != wire["imageUrl"] {
		t.Fatalf("put body = %v", body)
	}
	fake.mu.Lock()
	if fake.putMime != "image/png" || !bytes.Equal(fake.putData, png) || fake.putID != "c1" {
		t.Fatalf("producer saw mime=%q bytes=%d id=%q", fake.putMime, len(fake.putData), fake.putID)
	}
	fake.mu.Unlock()

	// Over the 512 KiB avatar cap: 413 before the producer runs.
	big := make([]byte, chatWireChannelImageMaxBytes+1)
	chatWireStageUpload(t, g, "up-put-big", "image/png", big)
	_, beforePut, _ := fake.calls()
	status, body, meta, _ = g.refChatWireChannelImagePut("peer-1", peer, query, "image/png", "up-put-big")
	if status != 413 || meta != nil {
		t.Fatalf("oversized put = %d, %v", status, body)
	}
	if _, put, _ := fake.calls(); put != beforePut {
		t.Fatal("oversized put reached the producer")
	}

	// Producer refusal passthrough: bad mime answers the producer's
	// 415 verbatim (staged text/plain wins over payload image/png).
	chatWireStageUpload(t, g, "up-put-txt", "text/plain", []byte("hello"))
	fake.mu.Lock()
	fake.putErr = &teamapi.Error{Code: "unsupported_media_type", Message: "Choose a PNG, JPEG, or WebP image.", Status: 415}
	fake.mu.Unlock()
	status, body, _, _ = g.refChatWireChannelImagePut("peer-1", peer, query, "image/png", "up-put-txt")
	if status != 415 || bridgeBinaryErrorCode(t, body) != "unsupported_media_type" {
		t.Fatalf("bad mime put = %d, %v", status, body)
	}
	fake.mu.Lock()
	if fake.putMime != "text/plain" {
		t.Fatalf("producer mime = %q, want staged text/plain", fake.putMime)
	}
	fake.mu.Unlock()

	// No transfer id: payload contentType reaches the producer with
	// no bytes (its own 400 decides; the fake accepts to prove the
	// forwarding).
	fake.mu.Lock()
	fake.putErr = nil
	fake.mu.Unlock()
	status, _, _, _ = g.refChatWireChannelImagePut("peer-1", peer, query, "image/png", "")
	if status != 200 {
		t.Fatalf("no-body put = %d, want producer answer", status)
	}
	fake.mu.Lock()
	if fake.putMime != "image/png" || len(fake.putData) != 0 {
		t.Fatalf("no-body producer saw mime=%q bytes=%d", fake.putMime, len(fake.putData))
	}
	fake.mu.Unlock()
}

func TestChatWireChannelImageDeleteAndProducerErrors(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	peer := chatWirePicturePeer(chatWireBothCaps()...)
	query := url.Values{"channelId": {"c1"}}
	fake := &chatWireFakePicture{
		delWire: map[string]any{"id": "c1", "imageUrl": nil},
		getErr:  &teamapi.Error{Code: "not_found", Message: "Agent avatar not found.", Status: 404},
	}
	g.SetChatWireChannelPicture(fake)

	// Producer 404 (wrong ?v=) passes through with its code/message.
	status, body, meta, _ := g.refChatWireChannelImageGet("peer-1", peer, url.Values{"channelId": {"c1"}, "v": {"stale"}})
	if status != 404 || meta != nil || bridgeBinaryErrorCode(t, body) != "not_found" {
		t.Fatalf("stale version get = %d, %v", status, body)
	}

	// DELETE answers the peer channel wire.
	status, body, meta, after := g.refChatWireChannelImageDelete("peer-1", peer, query)
	if status != 200 || meta != nil || after != nil {
		t.Fatalf("delete = %d, %+v, after=%v", status, meta, after != nil)
	}
	if got, _ := body.(map[string]any)["id"].(string); got != "c1" {
		t.Fatalf("delete body = %v", body)
	}
	fake.mu.Lock()
	if fake.delID != "c1" {
		t.Fatalf("producer delete id=%q", fake.delID)
	}
	fake.mu.Unlock()
}

func TestChatWireFileMetaStamp(t *testing.T) {
	const claim = teamapi.FileRequestIDCapability
	streamed := webrtc.FileMeta{Size: 4, Name: "a.png", MimeType: "image/png"}
	inline := webrtc.FileMeta{Size: 4, Name: "a.png", MimeType: "image/png", Inline: "AAAAAA=="}

	cases := []struct {
		name string
		meta webrtc.FileMeta
		peer teamapi.PeerContext
		id   string
		want bool
	}{
		{"v10 claim streamed", streamed, chatWirePicturePeer(claim), "req-1", true},
		{"v10 claim inline", inline, chatWirePicturePeer(claim), "req-1", false},
		{"v9 claim streamed", streamed, teamapi.PeerContext{Protocol: 9, Capabilities: []string{claim}}, "req-1", false},
		{"v10 no claim", streamed, chatWirePicturePeer("inline-file-bodies-v1"), "req-1", false},
		{"v10 bad id", streamed, chatWirePicturePeer(claim), "bad id!", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, ok := chatWireFileRequestIDToStamp(tc.id, tc.peer, tc.meta.IsInline())
			if ok != tc.want {
				t.Fatalf("stamp ok=%v id=%q, want %v", ok, id, tc.want)
			}
			wire := chatWireFileMetaWireMap(tc.meta, tc.id, tc.peer)
			_, present := wire["requestId"]
			if present != tc.want {
				t.Fatalf("wire requestId present=%v, want %v (%v)", present, tc.want, wire)
			}
			if tc.want && wire["requestId"] != tc.id {
				t.Fatalf("wire requestId=%v, want %q", wire["requestId"], tc.id)
			}
		})
	}
}
