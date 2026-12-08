package files

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

// fakeSender records every Send call and optionally fails from the nth
// call on (1-based), standing in for a peer that is not connected.
type fakeSender struct {
	mu        sync.Mutex
	calls     []sentUnit
	failAfter int
}

type sentUnit struct {
	peerID string
	data   any
}

func (f *fakeSender) Send(peerID string, data any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sentUnit{peerID: peerID, data: data})
	if f.failAfter > 0 && len(f.calls) >= f.failAfter {
		return errors.New("webrtc: peer not found")
	}
	return nil
}

func (f *fakeSender) units() []sentUnit {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sentUnit, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestDownloadFramesCarryTheHashAndOrderedChunks(t *testing.T) {
	s := testStore(t)
	payload := make([]byte, DownloadChunkBytes+100)
	for i := range payload {
		payload[i] = 7
	}
	openUpload(t, s, "t5", "d.bin", payload)
	if replies := s.Chunk(EncodeChunk("t5", 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "t5"}); len(replies) != 0 {
		t.Fatalf("complete: got %v", replies)
	}
	staged, ok := s.Staged("t5")
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	open, chunks, complete := DownloadFrames(staged, "dl-1", "req-1")
	if open["type"] != "file-open" || open["size"] != uint64(len(payload)) {
		t.Fatalf("open = %v", open)
	}
	sha, _ := open["sha256"].(string)
	if len(sha) != 64 {
		t.Fatalf("open sha256 = %q, want 64 hex digits", sha)
	}
	if open["requestId"] != "req-1" {
		t.Fatalf("open requestId = %v, want req-1", open["requestId"])
	}
	if complete["type"] != "file-complete" || complete["transferId"] != "dl-1" {
		t.Fatalf("complete = %v", complete)
	}
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	// Decode the first chunk back.
	first := chunks[0]
	if first[0] != 2 {
		t.Fatalf("chunk version = %d, want 2", first[0])
	}
	idLen := int(first[1])
	if string(first[2:2+idLen]) != "dl-1" {
		t.Fatalf("chunk transferId = %q, want dl-1", first[2:2+idLen])
	}
	offset := binary.BigEndian.Uint64(first[2+idLen : 10+idLen])
	if offset != 0 {
		t.Fatalf("chunk offset = %d, want 0", offset)
	}
	if len(first) != 10+idLen+DownloadChunkBytes {
		t.Fatalf("chunk len = %d, want %d", len(first), 10+idLen+DownloadChunkBytes)
	}
	// The chunks reassemble to the payload.
	var reassembled []byte
	for _, chunk := range chunks {
		idLen := int(chunk[1])
		reassembled = append(reassembled, chunk[10+idLen:]...)
	}
	if !bytes.Equal(reassembled, payload) {
		t.Fatal("chunks do not reassemble to the payload")
	}
}

func TestSendDownloadPushesFramesInOrder(t *testing.T) {
	s := testStore(t)
	payload := []byte("small download")
	openUpload(t, s, "t6", "s.txt", payload)
	if replies := s.Chunk(EncodeChunk("t6", 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "t6"}); len(replies) != 0 {
		t.Fatalf("complete: got %v", replies)
	}
	staged, ok := s.Staged("t6")
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	sender := &fakeSender{}
	if err := SendDownload(sender, "peer-1", staged, "dl-2", ""); err != nil {
		t.Fatalf("send: %v", err)
	}
	units := sender.units()
	if len(units) != 3 {
		t.Fatalf("units = %d, want 3 (open, chunk, complete)", len(units))
	}
	// Open: a JSON string with the file metadata and a null requestId.
	openJSON, ok := units[0].data.(string)
	if !ok {
		t.Fatalf("unit 0 type = %T, want string", units[0].data)
	}
	var open map[string]any
	if err := json.Unmarshal([]byte(openJSON), &open); err != nil {
		t.Fatalf("open not JSON: %v", err)
	}
	if open["type"] != "file-open" || open["name"] != "s.txt" || open["requestId"] != nil {
		t.Fatalf("open = %v", open)
	}
	if units[0].peerID != "peer-1" {
		t.Fatalf("unit 0 peer = %q, want peer-1", units[0].peerID)
	}
	// Chunk: raw bytes that decode to the payload.
	chunk, ok := units[1].data.([]byte)
	if !ok {
		t.Fatalf("unit 1 type = %T, want []byte", units[1].data)
	}
	idLen := int(chunk[1])
	if !bytes.Equal(chunk[10+idLen:], payload) {
		t.Fatalf("chunk payload = %q, want %q", chunk[10+idLen:], payload)
	}
	// Complete: a JSON string.
	completeJSON, ok := units[2].data.(string)
	if !ok {
		t.Fatalf("unit 2 type = %T, want string", units[2].data)
	}
	var complete map[string]any
	if err := json.Unmarshal([]byte(completeJSON), &complete); err != nil {
		t.Fatalf("complete not JSON: %v", err)
	}
	if complete["type"] != "file-complete" || complete["transferId"] != "dl-2" {
		t.Fatalf("complete = %v", complete)
	}
}

func TestSendDownloadReturnsSenderError(t *testing.T) {
	s := testStore(t)
	payload := []byte("x")
	openUpload(t, s, "t7", "x.txt", payload)
	if replies := s.Chunk(EncodeChunk("t7", 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "t7"}); len(replies) != 0 {
		t.Fatalf("complete: got %v", replies)
	}
	staged, ok := s.Staged("t7")
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	// Peer not connected: the first send fails and the error surfaces.
	sender := &fakeSender{failAfter: 1}
	if err := SendDownload(sender, "peer-gone", staged, "dl-3", ""); err == nil {
		t.Fatal("send: got nil error, want peer not found")
	} else if err.Error() != "webrtc: peer not found" {
		t.Fatalf("send error = %v, want webrtc: peer not found", err)
	}
	if len(sender.units()) != 1 {
		t.Fatalf("units = %d, want 1 (stopped after the failed open)", len(sender.units()))
	}
	// Channel dies mid-transfer: the error surfaces and later frames are
	// not sent.
	sender = &fakeSender{failAfter: 2}
	if err := SendDownload(sender, "peer-2", staged, "dl-4", ""); err == nil {
		t.Fatal("send: got nil error, want peer not found")
	}
	if len(sender.units()) != 2 {
		t.Fatalf("units = %d, want 2 (open + failed chunk)", len(sender.units()))
	}
}

func TestEncodeChunkRoundTrip(t *testing.T) {
	payload := []byte("abc")
	frame := EncodeChunk("tr-9", 42, payload)
	if frame[0] != 2 {
		t.Fatalf("version = %d, want 2", frame[0])
	}
	idLen := int(frame[1])
	if string(frame[2:2+idLen]) != "tr-9" {
		t.Fatalf("transferId = %q, want tr-9", frame[2:2+idLen])
	}
	if got := binary.BigEndian.Uint64(frame[2+idLen : 10+idLen]); got != 42 {
		t.Fatalf("offset = %d, want 42", got)
	}
	if !bytes.Equal(frame[10+idLen:], payload) {
		t.Fatalf("payload = %q, want %q", frame[10+idLen:], payload)
	}
}
