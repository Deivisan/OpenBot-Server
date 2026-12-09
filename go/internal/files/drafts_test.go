package files

import (
	"errors"
	"os"
	"testing"
)

// stageDraft uploads bytes in one chunk and saves them as an
// attachment draft, returning the draft id.
func stageDraft(t *testing.T, s *Store, id, name, mime string, payload []byte) string {
	t.Helper()
	replies := s.Control(map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": id,
		"name":       name,
		"size":       uint64(len(payload)),
		"mimeType":   mime,
		"sha256":     sha256Hex(payload),
	})
	if len(replies) != 1 || replies[0]["type"] != "file-ack" {
		t.Fatalf("open: got %v, want one file-ack", replies)
	}
	if replies := s.Chunk(EncodeChunk(id, 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v, want no reply", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": id}); len(replies) != 0 {
		t.Fatalf("complete: got %v, want no reply", replies)
	}
	staged, ok := s.Staged(id)
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	summary, ferr := s.SaveAttachment(staged, "", "")
	if ferr != nil {
		t.Fatalf("save: %v", ferr)
	}
	draftID, _ := summary["id"].(string)
	if draftID == "" {
		t.Fatal("summary has no id")
	}
	return draftID
}

func TestResolveRoundTrip(t *testing.T) {
	s := testStore(t)
	payload := []byte("hello attachment")
	id := stageDraft(t, s, "r1", "nota.txt", "text/plain", payload)
	draft, err := s.Resolve(id)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if draft.Name != "nota.txt" || draft.Mime != "text/plain" || draft.Size != uint64(len(payload)) {
		t.Fatalf("draft = %+v, want nota.txt/text/plain/%d", draft.Staged, len(payload))
	}
	got, err := os.ReadFile(draft.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("draft bytes = %q, want %q", got, payload)
	}
	if draft.Summary == nil || draft.Summary["id"] != id {
		t.Fatalf("summary = %v, want id %s", draft.Summary, id)
	}
	// Resolving twice is fine: the draft is not consumed.
	if _, err := s.Resolve(id); err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
}

func TestResolveUnknown(t *testing.T) {
	s := testStore(t)
	if _, err := s.Resolve("nope"); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("Resolve unknown err = %v, want ErrAttachmentNotFound", err)
	}
	if _, err := s.Resolve("bad id!"); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("Resolve malformed err = %v, want ErrAttachmentNotFound", err)
	}
}

func TestResolveHashMismatch(t *testing.T) {
	s := testStore(t)
	id := stageDraft(t, s, "r2", "x.bin", "application/octet-stream", []byte("abcd"))
	draft, err := s.Resolve(id)
	if err != nil {
		t.Fatalf("Resolve before tamper: %v", err)
	}
	// Rewrite the stored file under the host: the recorded hash no
	// longer matches.
	if err := os.WriteFile(draft.Path, []byte("wxyz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(id); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("Resolve tampered err = %v, want ErrHashMismatch", err)
	}
}

func TestResolveMissingFile(t *testing.T) {
	s := testStore(t)
	id := stageDraft(t, s, "r3", "gone.txt", "text/plain", []byte("gone"))
	draft, err := s.Resolve(id)
	if err != nil {
		t.Fatalf("Resolve before delete: %v", err)
	}
	if err := os.Remove(draft.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(id); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("Resolve missing file err = %v, want ErrAttachmentNotFound", err)
	}
}

func TestResolveChunkedLargeUpload(t *testing.T) {
	s := testStore(t)
	payload := make([]byte, 2*1024*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	replies := s.Control(map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": "big",
		"name":       "big.bin",
		"size":       uint64(len(payload)),
		"mimeType":   "application/octet-stream",
		"sha256":     sha256Hex(payload),
	})
	if len(replies) != 1 || replies[0]["type"] != "file-ack" {
		t.Fatalf("open: got %v, want one file-ack", replies)
	}
	const chunk = 256 * 1024
	for off := 0; off < len(payload); off += chunk {
		end := off + chunk
		if end > len(payload) {
			end = len(payload)
		}
		replies := s.Chunk(EncodeChunk("big", uint64(off), payload[off:end]))
		// Acks fire every 1 MiB: the chunks ending at 1 MiB and 2 MiB ack.
		if end%(1024*1024) == 0 {
			if len(replies) != 1 || replies[0]["type"] != "file-ack" || replies[0]["receivedThrough"] != uint64(end) {
				t.Fatalf("chunk at %d: got %v, want one file-ack through %d", off, replies, end)
			}
		} else if len(replies) != 0 {
			t.Fatalf("chunk at %d: got %v, want no reply", off, replies)
		}
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "big"}); len(replies) != 0 {
		t.Fatalf("complete: got %v, want no reply", replies)
	}
	staged, ok := s.Staged("big")
	if !ok {
		t.Fatal("staged: large upload not staged")
	}
	summary, ferr := s.SaveAttachment(staged, "", "")
	if ferr != nil {
		t.Fatalf("save: %v", ferr)
	}
	id, _ := summary["id"].(string)
	draft, err := s.Resolve(id)
	if err != nil {
		t.Fatalf("Resolve large: %v", err)
	}
	if draft.Size != uint64(len(payload)) {
		t.Fatalf("draft size = %d, want %d", draft.Size, len(payload))
	}
	if got, err := os.ReadFile(draft.Path); err != nil || string(got) != string(payload) {
		t.Fatalf("draft bytes mismatch (err=%v)", err)
	}
}
