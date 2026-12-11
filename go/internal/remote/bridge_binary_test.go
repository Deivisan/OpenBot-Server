package remote

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// bridgeBinaryTestGlue builds a glue with the fake bridge/account
// harnesses from remote_test.go and inserts one authenticated peer
// directly (no handshake needed: the handlers gate on g.peers).
func bridgeBinaryTestGlue(t *testing.T) (*Glue, *fakeBridge) {
	t.Helper()
	g, br := testGlue(t, newFakeAccount("host-1", "session-1", ""))
	g.mu.Lock()
	g.peers["peer-1"] = &peerState{
		peerID: "peer-1", sessionID: "session-1",
		membershipID: "member-1", role: "member", authenticated: true,
	}
	g.mu.Unlock()
	return g, br
}

func bridgeBinarySave(t *testing.T, g *Glue, name, mime string, data []byte) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	summary, fault := g.files.SaveAttachment(
		files.Staged{Path: src, Name: name, Mime: mime, Size: uint64(len(data))}, name, mime)
	if fault != nil {
		t.Fatalf("SaveAttachment: %v", fault)
	}
	id, _ := summary["id"].(string)
	if id == "" {
		t.Fatalf("summary without id: %v", summary)
	}
	return id
}

func bridgeBinaryPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 3; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 90, B: 160, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func bridgeBinaryPeer(caps ...string) teamapi.PeerContext {
	return teamapi.PeerContext{
		SessionID: "session-1", MemberID: "member-1", Role: "member",
		Capabilities: caps,
	}
}

func bridgeBinaryErrorCode(t *testing.T, body any) string {
	t.Helper()
	obj, _ := body.(map[string]any)
	inner, _ := obj["error"].(map[string]any)
	code, _ := inner["code"].(string)
	return code
}

// bridgeBinaryCollect decodes the file chunks recorded since the
// given byte/frame indexes plus the file-complete transfer id.
func bridgeBinaryCollect(t *testing.T, br *fakeBridge, beforeBytes, beforeFrames int) ([]byte, string) {
	t.Helper()
	var out bytes.Buffer
	transferID := ""
	for _, chunk := range br.sentBytes(webrtc.ChannelFiles)[beforeBytes:] {
		id, _, payload, err := webrtc.DecodeFileChunk(chunk)
		if err != nil {
			continue
		}
		transferID = id
		out.Write(payload)
	}
	for _, frame := range br.sentFrames(webrtc.ChannelFiles)[beforeFrames:] {
		if frame["type"] == "file-complete" {
			if id, _ := frame["transferId"].(string); id != "" && transferID == "" {
				transferID = id
			}
		}
	}
	return out.Bytes(), transferID
}

func TestBridgeBinaryPreviewID(t *testing.T) {
	cases := []struct {
		path string
		want string
		ok   bool
	}{
		{"/v1/attachments/abc/preview", "abc", true},
		{"/v1/attachments/abc", "", false},
		{"/v1/attachments//preview", "", false},
		{"/v1/attachments/a/b/preview", "", false},
		{"/v1/attachments/abc/previewx", "", false},
		{"/v1/attachments/preview", "", false},
		{"/v1/attachments", "", false},
	}
	for _, tc := range cases {
		got, ok := bridgeBinaryPreviewID(tc.path)
		if got != tc.want || ok != tc.ok {
			t.Errorf("bridgeBinaryPreviewID(%q) = %q,%v want %q,%v", tc.path, got, ok, tc.want, tc.ok)
		}
	}
	if bridgeBinaryRangeQueryPresent(nil) {
		t.Error("nil query counts as present")
	}
	if !bridgeBinaryRangeQueryPresent(url.Values{"offset": {"0"}}) ||
		!bridgeBinaryRangeQueryPresent(url.Values{"length": {"1"}}) {
		t.Error("offset/length must count as present")
	}
	if bridgeBinaryRangeQueryPresent(url.Values{"name": {"x"}}) {
		t.Error("unrelated query counts as present")
	}
}

func TestBridgeBinaryPreviewStreamedAndInline(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	pngData := bridgeBinaryPNG(t)
	id := bridgeBinarySave(t, g, "photo.png", "image/png", pngData)

	// No inline claim: streamed meta + bytes on the files channel.
	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	status, body, meta, after := g.refAttachmentPreview("peer-1", bridgeBinaryPeer(), id)
	if status != 200 || body != nil || meta == nil {
		t.Fatalf("preview streamed = %d, %v, %v", status, body, meta)
	}
	if meta.Name != "photo.png" || meta.MimeType != "image/png" || meta.Size != int64(len(pngData)) || meta.Inline != "" {
		t.Fatalf("preview meta = %+v", meta)
	}
	if after == nil {
		t.Fatal("streamed preview has no after callback")
	}
	after()
	got, transferID := bridgeBinaryCollect(t, br, before, beforeFrames)
	if !bytes.Equal(got, pngData) {
		t.Fatalf("streamed preview bytes %d, want the source PNG", len(got))
	}
	if transferID == "" {
		t.Fatal("no file-complete transfer id after streamed preview")
	}

	// Inline claim: body rides result.file, nothing streams.
	status, _, meta, after = g.refAttachmentPreview("peer-1",
		bridgeBinaryPeer(teamapi.InlineFileBodiesCapability), id)
	if status != 200 || meta == nil || !meta.IsInline() || after != nil {
		t.Fatalf("preview inline = %d, %+v, after set=%v", status, meta, after != nil)
	}
	data, err := meta.InlineBytes()
	if err != nil || !bytes.Equal(data, pngData) {
		t.Fatalf("inline preview bytes mismatch: %v", err)
	}
}

func TestBridgeBinaryPreviewErrors(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	textID := bridgeBinarySave(t, g, "note.txt", "text/plain", []byte("hello"))

	status, body, meta, after := g.refAttachmentPreview("peer-1", bridgeBinaryPeer(), "does-not-exist")
	if status != 404 || meta != nil || after != nil || bridgeBinaryErrorCode(t, body) != "attachment_not_found" {
		t.Fatalf("unknown preview = %d, %v", status, body)
	}
	status, body, meta, _ = g.refAttachmentPreview("peer-1", bridgeBinaryPeer(), textID)
	if status != 415 || meta != nil || bridgeBinaryErrorCode(t, body) != "unsupported_media_type" {
		t.Fatalf("non-image preview = %d, %v", status, body)
	}
	// Unauthenticated peer: refused before the producer runs.
	status, body, meta, _ = g.refAttachmentPreview("peer-other", bridgeBinaryPeer(), textID)
	if status != 401 || meta != nil || bridgeBinaryErrorCode(t, body) != "unauthenticated" {
		t.Fatalf("unauthenticated preview = %d, %v", status, body)
	}
}

func TestBridgeBinaryRange(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	data := []byte("0123456789")
	id := bridgeBinarySave(t, g, "note.txt", "text/plain", data)

	// Clamped slice, streamed.
	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	query := url.Values{"offset": {"2"}, "length": {"3"}}
	status, body, meta, after := g.refAttachmentRange("peer-1", bridgeBinaryPeer(), id, query)
	if status != 200 || body != nil || meta == nil {
		t.Fatalf("range = %d, %v, %v", status, body, meta)
	}
	if meta.Size != 3 || meta.Name != "note.txt" || meta.MimeType != "text/plain" {
		t.Fatalf("range meta = %+v, want size 3 clamped slice", meta)
	}
	if after == nil {
		t.Fatal("streamed range has no after callback")
	}
	after()
	got, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	if string(got) != "234" {
		t.Fatalf("range bytes = %q, want %q", got, "234")
	}

	// Inline claim on a fitting slice: inline meta, no stream.
	status, _, meta, after = g.refAttachmentRange("peer-1",
		bridgeBinaryPeer(teamapi.InlineFileBodiesCapability), id, query)
	if status != 200 || meta == nil || !meta.IsInline() || after != nil {
		t.Fatalf("inline range = %d, %+v", status, meta)
	}
	if decoded, err := meta.InlineBytes(); err != nil || string(decoded) != "234" {
		t.Fatalf("inline range bytes = %q, %v", decoded, err)
	}

	// Past EOF: empty slice. Even with an inline claim an empty
	// body collapses to a streamed empty file (see webrtc header).
	pastEOF := url.Values{"offset": {"99"}, "length": {"5"}}
	status, _, meta, after = g.refAttachmentRange("peer-1",
		bridgeBinaryPeer(teamapi.InlineFileBodiesCapability), id, pastEOF)
	if status != 200 || meta == nil || meta.Size != 0 || after == nil {
		t.Fatalf("past-EOF range = %d, %+v, after set=%v", status, meta, after != nil)
	}
}

func TestBridgeBinaryRangeErrorsAndFallback(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	data := []byte("0123456789")
	id := bridgeBinarySave(t, g, "note.txt", "text/plain", data)

	status, body, meta, _ := g.refAttachmentRange("peer-1", bridgeBinaryPeer(), id,
		url.Values{"offset": {"abc"}, "length": {"3"}})
	if status != 400 || meta != nil || bridgeBinaryErrorCode(t, body) != "invalid_request" {
		t.Fatalf("invalid range = %d, %v", status, body)
	}
	status, body, meta, _ = g.refAttachmentRange("peer-1", bridgeBinaryPeer(), "does-not-exist",
		url.Values{"offset": {"0"}, "length": {"3"}})
	if status != 404 || meta != nil || bridgeBinaryErrorCode(t, body) != "attachment_not_found" {
		t.Fatalf("unknown range = %d, %v", status, body)
	}

	// No range parameters: delegates to the plain download REF
	// (streamed meta with mimeType/transferId/sha256, Bun framing).
	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	status, _, meta, after := g.refAttachmentRange("peer-1", bridgeBinaryPeer(), id, nil)
	if status != 200 || meta == nil || meta.Size != int64(len(data)) || meta.MimeType != "text/plain" || meta.TransferID == "" || meta.SHA256 != sha256HexBytes(data) {
		t.Fatalf("fallback download = %d, %+v", status, meta)
	}
	if after == nil {
		t.Fatal("fallback download has no after callback")
	}
	after()
	got, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	if !bytes.Equal(got, data) {
		t.Fatalf("fallback bytes = %q, want %q", got, data)
	}
}
