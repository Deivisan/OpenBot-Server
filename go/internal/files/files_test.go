package files

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	return New(t.TempDir())
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// openUpload starts an upload for bytes and asserts the initial ack.
func openUpload(t *testing.T, s *Store, id, name string, payload []byte) {
	t.Helper()
	replies := s.Control(map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": id,
		"name":       name,
		"size":       uint64(len(payload)),
		"mimeType":   "text/plain",
		"sha256":     sha256Hex(payload),
	})
	if len(replies) != 1 {
		t.Fatalf("open: got %d replies, want 1", len(replies))
	}
	if replies[0]["type"] != "file-ack" {
		t.Fatalf("open: got type %v, want file-ack", replies[0]["type"])
	}
	if replies[0]["receivedThrough"] != 0 {
		t.Fatalf("open: receivedThrough = %v, want 0", replies[0]["receivedThrough"])
	}
}

func TestUploadCompletesAndIsHashVerified(t *testing.T) {
	s := testStore(t)
	payload := []byte("hello attachment")
	openUpload(t, s, "t1", "nota.txt", payload)
	if replies := s.Chunk(EncodeChunk("t1", 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v, want no reply", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "t1"}); len(replies) != 0 {
		t.Fatalf("complete: got %v, want no reply", replies)
	}
	staged, ok := s.Staged("t1")
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	if staged.Size != uint64(len(payload)) {
		t.Fatalf("staged size = %d, want %d", staged.Size, len(payload))
	}
	got, err := os.ReadFile(staged.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("staged bytes = %q, want %q", got, payload)
	}
	summary, ferr := s.SaveAttachment(staged, "", "")
	if ferr != nil {
		t.Fatalf("save: %v", ferr)
	}
	if summary["kind"] != "file" || summary["previewKind"] != "text" || summary["name"] != "nota.txt" {
		t.Fatalf("summary = %v", summary)
	}
	id, _ := summary["id"].(string)
	if id == "" {
		t.Fatal("summary has no id")
	}
	if _, ok := s.Summary(id); !ok {
		t.Fatal("summary: draft not found")
	}
	if _, ok := s.Attachment(id); !ok {
		t.Fatal("attachment: draft not found")
	}
	if !s.DeleteAttachment(id) {
		t.Fatal("delete: nothing removed")
	}
	if _, ok := s.Summary(id); ok {
		t.Fatal("summary: draft still present after delete")
	}
}

func TestHashMismatchCancelsAndRemovesTheFile(t *testing.T) {
	s := testStore(t)
	replies := s.Control(map[string]any{
		"type":       "file-open",
		"transferId": "t2",
		"name":       "x.bin",
		"size":       uint64(4),
		"mimeType":   "application/octet-stream",
		"sha256":     strings.Repeat("0", 64),
	})
	if len(replies) != 1 || replies[0]["type"] != "file-ack" {
		t.Fatalf("open: got %v, want one file-ack", replies)
	}
	if replies := s.Chunk(EncodeChunk("t2", 0, []byte("abcd"))); len(replies) != 0 {
		t.Fatalf("chunk: got %v, want no reply", replies)
	}
	cancel := s.Control(map[string]any{"type": "file-complete", "transferId": "t2"})
	if len(cancel) != 1 || cancel[0]["type"] != "file-cancel" || cancel[0]["reason"] != "hash_mismatch" {
		t.Fatalf("complete: got %v, want one file-cancel hash_mismatch", cancel)
	}
	if _, ok := s.Staged("t2"); ok {
		t.Fatal("staged: mismatched upload still staged")
	}
}

func TestLimitsAndMalformedChunksAreRejected(t *testing.T) {
	s := testStore(t)
	// Over 100 MiB.
	replies := s.Control(map[string]any{
		"type": "file-open", "transferId": "big", "name": "big.iso",
		"size": uint64(MaxFileBytes + 1), "mimeType": "application/octet-stream",
	})
	if len(replies) != 1 || replies[0]["reason"] != "file_too_large" {
		t.Fatalf("big: got %v, want file_too_large", replies)
	}
	// Empty.
	replies = s.Control(map[string]any{
		"type": "file-open", "transferId": "empty", "name": "e.txt",
		"size": uint64(0), "mimeType": "text/plain",
	})
	if len(replies) != 1 || replies[0]["reason"] != "invalid_size" {
		t.Fatalf("empty: got %v, want invalid_size", replies)
	}
	// Bad transfer id.
	replies = s.Control(map[string]any{
		"type": "file-open", "transferId": "bad id!", "name": "e.txt",
		"size": uint64(1), "mimeType": "text/plain",
	})
	if len(replies) != 1 || replies[0]["reason"] != "invalid_transfer" {
		t.Fatalf("bad id: got %v, want invalid_transfer", replies)
	}
	// Bad chunk magic / too short.
	openUpload(t, s, "t3", "a.txt", []byte("abcd"))
	cancel := s.Chunk([]byte("xx"))
	if len(cancel) != 1 || cancel[0]["reason"] != "invalid_chunk" {
		t.Fatalf("short chunk: got %v, want invalid_chunk", cancel)
	}
	// Offset gap.
	cancel = s.Chunk(EncodeChunk("t3", 3, []byte("x")))
	if len(cancel) != 1 || cancel[0]["reason"] != "offset_gap" {
		t.Fatalf("gap: got %v, want offset_gap", cancel)
	}
	// Unknown transfer.
	cancel = s.Chunk(EncodeChunk("nope", 0, []byte("x")))
	if len(cancel) != 1 || cancel[0]["reason"] != "unknown_transfer" {
		t.Fatalf("unknown: got %v, want unknown_transfer", cancel)
	}
	// Chunk past the declared size.
	cancel = s.Chunk(EncodeChunk("t3", 0, []byte("abcde")))
	if len(cancel) != 1 || cancel[0]["reason"] != "file_too_large" {
		t.Fatalf("oversize: got %v, want file_too_large", cancel)
	}
}

func TestRetransmittedChunksOverwriteWithoutGaps(t *testing.T) {
	s := testStore(t)
	payload := []byte("0123456789")
	openUpload(t, s, "t4", "n.txt", payload)
	if replies := s.Chunk(EncodeChunk("t4", 0, []byte("01234"))); len(replies) != 0 {
		t.Fatalf("chunk 1: got %v", replies)
	}
	if replies := s.Chunk(EncodeChunk("t4", 0, []byte("01234"))); len(replies) != 0 {
		t.Fatalf("retransmit: got %v", replies)
	}
	if replies := s.Chunk(EncodeChunk("t4", 5, []byte("56789"))); len(replies) != 0 {
		t.Fatalf("chunk 2: got %v", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "t4"}); len(replies) != 0 {
		t.Fatalf("complete: got %v", replies)
	}
	staged, ok := s.Staged("t4")
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	got, err := os.ReadFile(staged.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("staged bytes = %q, want %q", got, payload)
	}
}

func TestAckEveryMegabyte(t *testing.T) {
	s := testStore(t)
	payload := make([]byte, 1024*1024+100)
	for i := range payload {
		payload[i] = byte(i)
	}
	openUpload(t, s, "t5", "big.bin", payload)
	// Four 256 KiB chunks reach exactly 1 MiB: the fourth must ack.
	chunk := 256 * 1024
	for i := 0; i < 4; i++ {
		replies := s.Chunk(EncodeChunk("t5", uint64(i*chunk), payload[i*chunk:(i+1)*chunk]))
		if i < 3 && len(replies) != 0 {
			t.Fatalf("chunk %d: got %v, want no reply", i, replies)
		}
		if i == 3 {
			if len(replies) != 1 || replies[0]["type"] != "file-ack" {
				t.Fatalf("chunk 3: got %v, want one file-ack", replies)
			}
			if replies[0]["receivedThrough"] != uint64(1024*1024) {
				t.Fatalf("ack receivedThrough = %v, want %d", replies[0]["receivedThrough"], 1024*1024)
			}
		}
	}
}

func TestControlFrames(t *testing.T) {
	s := testStore(t)
	// file-ack (download side) answers nothing.
	if replies := s.Control(map[string]any{"type": "file-ack", "transferId": "x"}); len(replies) != 0 {
		t.Fatalf("file-ack: got %v, want none", replies)
	}
	// Unknown type answers nothing.
	if replies := s.Control(map[string]any{"type": "file-unknown", "transferId": "x"}); len(replies) != 0 {
		t.Fatalf("unknown: got %v, want none", replies)
	}
	// file-cancel on an unknown transfer is a no-op.
	if replies := s.Control(map[string]any{"type": "file-cancel", "transferId": "x"}); len(replies) != 0 {
		t.Fatalf("cancel unknown: got %v, want none", replies)
	}
	// file-complete on an unknown transfer cancels.
	cancel := s.Control(map[string]any{"type": "file-complete", "transferId": "x"})
	if len(cancel) != 1 || cancel[0]["reason"] != "unknown_transfer" {
		t.Fatalf("complete unknown: got %v, want unknown_transfer", cancel)
	}
	// Incomplete upload cannot complete.
	openUpload(t, s, "t6", "half.txt", []byte("0123456789"))
	if replies := s.Chunk(EncodeChunk("t6", 0, []byte("01234"))); len(replies) != 0 {
		t.Fatalf("chunk: got %v", replies)
	}
	cancel = s.Control(map[string]any{"type": "file-complete", "transferId": "t6"})
	if len(cancel) != 1 || cancel[0]["reason"] != "incomplete" {
		t.Fatalf("complete half: got %v, want incomplete", cancel)
	}
	// file-cancel drops the upload and its staged file.
	if replies := s.Control(map[string]any{"type": "file-cancel", "transferId": "t6"}); len(replies) != 0 {
		t.Fatalf("cancel: got %v, want none", replies)
	}
	if replies := s.Chunk(EncodeChunk("t6", 0, []byte("x"))); len(replies) != 1 || replies[0]["reason"] != "unknown_transfer" {
		t.Fatalf("after cancel: got %v, want unknown_transfer", replies)
	}
}

func TestTakeStagedConsumes(t *testing.T) {
	s := testStore(t)
	payload := []byte("data")
	openUpload(t, s, "t7", "d.txt", payload)
	if replies := s.Chunk(EncodeChunk("t7", 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v, want no reply", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "t7"}); len(replies) != 0 {
		t.Fatalf("complete: got %v", replies)
	}
	if _, ok := s.TakeStaged("t7"); !ok {
		t.Fatal("take: first take failed")
	}
	if _, ok := s.TakeStaged("t7"); ok {
		t.Fatal("take: second take succeeded, want consumed")
	}
}

func TestDispatchRoutesPayloads(t *testing.T) {
	s := testStore(t)
	payload := []byte("hello")
	openJSON, _ := json.Marshal(map[string]any{
		"version": 2, "type": "file-open", "transferId": "d1", "name": "h.txt",
		"size": uint64(len(payload)), "mimeType": "text/plain", "sha256": sha256Hex(payload),
	})
	replies := Dispatch(s, string(openJSON))
	if len(replies) != 1 || replies[0]["type"] != "file-ack" {
		t.Fatalf("dispatch open: got %v, want one file-ack", replies)
	}
	replies = Dispatch(s, EncodeChunk("d1", 0, payload))
	if len(replies) != 0 {
		t.Fatalf("dispatch chunk: got %v, want none", replies)
	}
	replies = Dispatch(s, `{"type":"file-complete","transferId":"d1"}`)
	if len(replies) != 0 {
		t.Fatalf("dispatch complete: got %v, want none", replies)
	}
	if _, ok := s.Staged("d1"); !ok {
		t.Fatal("dispatch: upload not staged")
	}
	// Unparseable control frame is ignored.
	if replies := Dispatch(s, `{not json`); len(replies) != 0 {
		t.Fatalf("dispatch bad json: got %v, want none", replies)
	}
	// Unknown payload type is ignored.
	if replies := Dispatch(s, 42); len(replies) != 0 {
		t.Fatalf("dispatch int: got %v, want none", replies)
	}
}

func TestNamesCannotEscapeTheAttachmentDirectory(t *testing.T) {
	if got := sanitizeName("../../etc/passwd"); got != "passwd" {
		t.Fatalf("sanitize ../../etc/passwd = %q, want passwd", got)
	}
	if got := sanitizeName(`C:\Users\x\file.txt`); got != "file.txt" {
		t.Fatalf("sanitize windows path = %q, want file.txt", got)
	}
	if got := sanitizeName("a\x00b.txt"); got != "ab.txt" {
		t.Fatalf("sanitize NUL = %q, want ab.txt", got)
	}
	if got := sanitizeName("  spaced.txt  "); got != "spaced.txt" {
		t.Fatalf("sanitize spaced = %q, want spaced.txt", got)
	}
}

func TestAttachmentSummariesAreBounded(t *testing.T) {
	image := AttachmentJSON("id-1", "photo.png", 10, "image/png")
	if image["kind"] != "image" || image["previewKind"] != "image" || image["previewUrl"] != "openbot-attachment://file/id-1" {
		t.Fatalf("image summary = %v", image)
	}
	pdf := AttachmentJSON("id-2", "doc.pdf", 10, "application/pdf")
	if pdf["kind"] != "file" || pdf["previewKind"] != "pdf" {
		t.Fatalf("pdf summary = %v", pdf)
	}
	text := AttachmentJSON("id-3", "notes.md", 10, "text/markdown")
	if text["previewKind"] != "text" {
		t.Fatalf("text summary = %v", text)
	}
	bin := AttachmentJSON("id-4", "a.bin", 10, "application/octet-stream")
	if bin["previewKind"] != "none" || bin["previewUrl"] != nil {
		t.Fatalf("bin summary = %v", bin)
	}
}

func TestSaveAttachmentWritesMetadata(t *testing.T) {
	s := testStore(t)
	payload := []byte("meta")
	openUpload(t, s, "t8", "m.txt", payload)
	if replies := s.Chunk(EncodeChunk("t8", 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "t8"}); len(replies) != 0 {
		t.Fatalf("complete: got %v", replies)
	}
	staged, ok := s.Staged("t8")
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	summary, ferr := s.SaveAttachment(staged, "", "")
	if ferr != nil {
		t.Fatalf("save: %v", ferr)
	}
	id, _ := summary["id"].(string)
	// The metadata file exists and round-trips through Attachment.
	metaPath := filepath.Join(s.drafts, id+".json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("metadata not written: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("metadata not JSON: %v", err)
	}
	if meta["sha256"] != sha256Hex(payload) {
		t.Fatalf("metadata sha256 = %v, want %s", meta["sha256"], sha256Hex(payload))
	}
	if _, ok := s.Attachment(id); !ok {
		t.Fatal("attachment: draft not readable after save")
	}
}
