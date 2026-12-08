package files

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Transfer limits, mirroring the contracts package and Rust files.rs.
const (
	// MaxFileBytes is the largest single file (100 MiB).
	MaxFileBytes = 100 * 1024 * 1024
	// MaxSetBytes is the largest incomplete transfer set (250 MiB).
	MaxSetBytes = 250 * 1024 * 1024
	// DownloadChunkBytes is one download chunk (60 KiB).
	DownloadChunkBytes = 60 * 1024
	// MaxNameBytes is the longest file name or mime type (255 bytes).
	MaxNameBytes = 255
	// MaxUploads is the most concurrent uploads.
	MaxUploads = 64
	// ackEveryBytes is the received-bytes interval for file-ack replies.
	ackEveryBytes = 1024 * 1024
	// uploadIdle is how long an incomplete upload may sit untouched.
	uploadIdle = 60 * time.Second
)

// Fault is a protocol-level failure that becomes a file-cancel control
// frame. Code is the machine-readable reason; Message is human-readable.
type Fault struct {
	Code    string
	Message string
}

func (f *Fault) Error() string { return f.Code + ": " + f.Message }

func fault(code, message string) *Fault { return &Fault{Code: code, Message: message} }

// cancelFrame renders a Fault as the file-cancel control frame.
func (f *Fault) cancelFrame() map[string]any {
	return map[string]any{
		"version": 2,
		"type":    "file-cancel",
		"reason":  f.Code,
		"message": f.Message,
	}
}

// Upload is one in-flight phone-to-host transfer.
type upload struct {
	name      string
	mime      string
	size      uint64
	sha256    string
	path      string
	received  uint64
	acked     uint64
	completed bool
	consumed  bool
	updated   time.Time
}

// Staged is a file ready to be used as an HTTP body or an attachment.
type Staged struct {
	Path string
	Name string
	Mime string
	Size uint64
}

// Store stages file uploads and holds attachment drafts under base:
// <base>/file-transfers for in-flight uploads and
// <base>/attachment-drafts/<id>/ for saved attachments.
type Store struct {
	staging string
	drafts  string
	mu      sync.Mutex
	uploads map[string]*upload
}

// New returns a Store rooted at base, creating the staging and drafts
// directories (creation failures surface later as host errors, Rust
// parity).
func New(base string) *Store {
	staging := filepath.Join(base, "file-transfers")
	drafts := filepath.Join(base, "attachment-drafts")
	_ = os.MkdirAll(staging, 0o755)
	_ = os.MkdirAll(drafts, 0o755)
	return &Store{
		staging: staging,
		drafts:  drafts,
		uploads: make(map[string]*upload),
	}
}

// Control handles one files-channel control frame (a JSON object) and
// returns the replies to send back (acks, cancels). A file-open that fails
// answers with a cancel. Unknown types and file-ack answer nothing.
func (s *Store) Control(value map[string]any) []map[string]any {
	frameType, _ := value["type"].(string)
	transferID, _ := value["transferId"].(string)
	switch frameType {
	case "file-open":
		ack, err := s.open(value)
		if err != nil {
			return []map[string]any{err.cancelFrame()}
		}
		return []map[string]any{ack}
	case "file-ack":
		// Download side: the client confirms what it received. Nothing
		// to do — downloads are pushed in order and never resumed here.
		return nil
	case "file-complete":
		if err := s.complete(transferID); err != nil {
			return []map[string]any{err.cancelFrame()}
		}
		return nil
	case "file-cancel":
		s.dropUpload(transferID, true)
		return nil
	default:
		return nil
	}
}

// open validates a file-open frame and starts an upload, answering the
// initial file-ack (receivedThrough 0).
func (s *Store) open(value map[string]any) (map[string]any, *Fault) {
	transferID, _ := value["transferId"].(string)
	if !isTransferID(transferID) {
		return nil, fault("invalid_transfer", "invalid transferId")
	}
	name, _ := value["name"].(string)
	if name == "" {
		name = "file"
	}
	if len(name) > MaxNameBytes {
		return nil, fault("invalid_name", "invalid file name")
	}
	mime, _ := value["mimeType"].(string)
	if mime == "" {
		mime = "application/octet-stream"
	}
	if len(mime) > MaxNameBytes {
		return nil, fault("invalid_mime", "invalid mime type")
	}
	size, ok := numberValue(value["size"])
	if !ok {
		return nil, fault("invalid_size", "invalid file size")
	}
	if size == 0 {
		return nil, fault("invalid_size", "empty file")
	}
	if size > MaxFileBytes {
		return nil, fault("file_too_large", "file is over the 100 MiB limit")
	}
	sha, _ := value["sha256"].(string)
	if sha != "" && !isSHA256(sha) {
		return nil, fault("invalid_hash", "invalid sha256")
	}

	s.sweepLocked()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.uploads) >= MaxUploads {
		return nil, fault("too_many_transfers", "too many concurrent uploads")
	}
	var total uint64
	for _, up := range s.uploads {
		if !up.completed {
			total += up.size
		}
	}
	if total+size > MaxSetBytes {
		return nil, fault("transfer_set_too_large", "transfer set over 250 MiB")
	}
	path := filepath.Join(s.staging, transferID+".part")
	if _, err := os.Create(path); err != nil {
		return nil, fault("host_error", "cannot stage the upload")
	}
	s.uploads[transferID] = &upload{
		name:    name,
		mime:    mime,
		size:    size,
		sha256:  sha,
		path:    path,
		updated: time.Now(),
	}
	return map[string]any{
		"version":         2,
		"type":            "file-ack",
		"transferId":      transferID,
		"receivedThrough": 0,
	}, nil
}

// Chunk handles one binary chunk frame. It returns an ack when a megabyte
// boundary was crossed, or a cancel when the frame is invalid.
func (s *Store) Chunk(data []byte) []map[string]any {
	ack, err := s.writeChunk(data)
	if err != nil {
		return []map[string]any{err.cancelFrame()}
	}
	if ack == nil {
		return nil
	}
	return []map[string]any{ack}
}

// writeChunk parses and stores one binary chunk frame. Frame layout:
// version u8 (=2), transferId length u8, transferId bytes, offset u64 BE,
// payload bytes (non-empty).
func (s *Store) writeChunk(data []byte) (map[string]any, *Fault) {
	if len(data) < 12 || data[0] != 2 {
		return nil, fault("invalid_chunk", "malformed file chunk")
	}
	idLen := int(data[1])
	payloadAt := 10 + idLen
	if idLen == 0 || payloadAt >= len(data) {
		return nil, fault("invalid_chunk", "malformed file chunk")
	}
	transferID := string(data[2 : 2+idLen])
	if !isTransferID(transferID) {
		return nil, fault("invalid_chunk", "invalid transferId")
	}
	var offset uint64
	for _, b := range data[2+idLen : 10+idLen] {
		offset = offset<<8 | uint64(b)
	}
	payload := data[payloadAt:]

	s.sweepLocked()
	s.mu.Lock()
	defer s.mu.Unlock()
	up, ok := s.uploads[transferID]
	if !ok {
		return nil, fault("unknown_transfer", "unknown transfer")
	}
	if up.completed {
		return nil, nil
	}
	if offset > up.received {
		return nil, fault("offset_gap", "chunk past the received offset")
	}
	if offset+uint64(len(payload)) > up.size {
		return nil, fault("file_too_large", "chunk exceeds the declared size")
	}
	if err := writeAt(up.path, offset, payload); err != nil {
		return nil, fault("host_error", "cannot write the upload")
	}
	if end := offset + uint64(len(payload)); end > up.received {
		up.received = end
	}
	up.updated = time.Now()
	if up.received/ackEveryBytes > up.acked/ackEveryBytes {
		up.acked = up.received
		return map[string]any{
			"version":         2,
			"type":            "file-ack",
			"transferId":      transferID,
			"receivedThrough": up.received,
		}, nil
	}
	return nil, nil
}

// complete verifies a finished upload by size and sha256.
func (s *Store) complete(transferID string) *Fault {
	if !isTransferID(transferID) {
		return fault("invalid_transfer", "invalid transferId")
	}
	s.mu.Lock()
	up, ok := s.uploads[transferID]
	if !ok {
		s.mu.Unlock()
		return fault("unknown_transfer", "unknown transfer")
	}
	if up.received != up.size {
		s.mu.Unlock()
		return fault("incomplete", "upload did not reach the declared size")
	}
	up.completed = true
	up.updated = time.Now()
	path, size, sha := up.path, up.size, up.sha256
	s.mu.Unlock()

	actual, err := sha256File(path)
	if err != nil {
		return fault("host_error", "cannot hash the upload")
	}
	if sha != "" && !equalFoldHex(actual, sha) {
		s.dropUpload(transferID, true)
		return fault("hash_mismatch", "sha256 mismatch")
	}
	if size == 0 {
		s.dropUpload(transferID, true)
		return fault("invalid_size", "empty upload")
	}
	return nil
}

// TakeStaged returns the staged file for a completed upload and marks it
// consumed so the sweeper does not remove it before the request uses it.
// It returns false when the upload is unknown, incomplete or consumed.
func (s *Store) TakeStaged(transferID string) (Staged, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	up, ok := s.uploads[transferID]
	if !ok || !up.completed || up.consumed {
		return Staged{}, false
	}
	up.consumed = true
	return Staged{Path: up.path, Name: up.name, Mime: up.mime, Size: up.size}, true
}

// Staged peeks at a completed upload without consuming it (tests and
// diagnostics).
func (s *Store) Staged(transferID string) (Staged, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	up, ok := s.uploads[transferID]
	if !ok || !up.completed {
		return Staged{}, false
	}
	return Staged{Path: up.path, Name: up.name, Mime: up.mime, Size: up.size}, true
}

// SaveAttachment moves a staged upload into the attachment store and
// returns the AttachmentSummary the app expects.
func (s *Store) SaveAttachment(staged Staged, name, mime string) (map[string]any, *Fault) {
	if name == "" {
		name = staged.Name
	}
	name = sanitizeName(name)
	if name == "" || len(name) > MaxNameBytes {
		return nil, fault("invalid_name", "invalid file name")
	}
	if mime == "" || len(mime) > MaxNameBytes {
		mime = staged.Mime
	}
	id := newUUID()
	dir := filepath.Join(s.drafts, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fault("host_error", "cannot store the attachment")
	}
	path := filepath.Join(dir, name)
	if err := os.Rename(staged.Path, path); err != nil {
		// Cross-device fallback: copy then remove the staged file.
		if err := copyFile(staged.Path, path); err != nil {
			return nil, fault("host_error", "cannot store the attachment")
		}
		_ = os.Remove(staged.Path)
	}
	sha, _ := sha256File(path)
	summary := AttachmentJSON(id, name, staged.Size, mime)
	metadata := map[string]any{
		"id":          id,
		"name":        name,
		"size":        staged.Size,
		"kind":        summary["kind"],
		"mimeType":    mime,
		"previewKind": summary["previewKind"],
		"previewUrl":  summary["previewUrl"],
		"path":        path,
		"sha256":      sha,
		"createdAt":   nowRFC3339Millis(),
	}
	encoded, _ := json.Marshal(metadata)
	metaPath := filepath.Join(s.drafts, id+".json")
	if err := os.WriteFile(metaPath, encoded, 0o644); err != nil {
		// Metadata loss is logged by the caller; the file itself is stored.
		return summary, nil
	}
	return summary, nil
}

// Attachment returns the staged file for a saved attachment id, or false
// when the id is unknown or the file is gone.
func (s *Store) Attachment(id string) (Staged, bool) {
	if !isTransferID(id) {
		return Staged{}, false
	}
	meta, ok := s.readMetadata(id)
	if !ok {
		return Staged{}, false
	}
	path, _ := meta["path"].(string)
	if path == "" {
		return Staged{}, false
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return Staged{}, false
	}
	name, _ := meta["name"].(string)
	mime, _ := meta["mimeType"].(string)
	if mime == "" {
		mime = "application/octet-stream"
	}
	size, _ := numberValue(meta["size"])
	return Staged{Path: path, Name: name, Mime: mime, Size: size}, true
}

// Summary returns the AttachmentSummary for a saved attachment id, or
// false when the id is unknown.
func (s *Store) Summary(id string) (map[string]any, bool) {
	meta, ok := s.readMetadata(id)
	if !ok {
		return nil, false
	}
	idValue, _ := meta["id"].(string)
	name, _ := meta["name"].(string)
	mime, _ := meta["mimeType"].(string)
	size, _ := numberValue(meta["size"])
	if idValue == "" || name == "" {
		return nil, false
	}
	return AttachmentJSON(idValue, name, size, mime), true
}

// DeleteAttachment removes a saved attachment (directory + metadata).
// It reports whether anything was removed.
func (s *Store) DeleteAttachment(id string) bool {
	if !isTransferID(id) {
		return false
	}
	dir := filepath.Join(s.drafts, id)
	meta := filepath.Join(s.drafts, id+".json")
	removedDir := os.RemoveAll(dir) == nil
	removedMeta := os.Remove(meta) == nil
	return removedDir || removedMeta
}

// readMetadata reads one attachment metadata file.
func (s *Store) readMetadata(id string) (map[string]any, bool) {
	raw, err := os.ReadFile(filepath.Join(s.drafts, id+".json"))
	if err != nil {
		return nil, false
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, false
	}
	return meta, true
}

// dropUpload removes an upload record, deleting its staged file when asked.
func (s *Store) dropUpload(transferID string, deleteFile bool) {
	s.mu.Lock()
	up, ok := s.uploads[transferID]
	if ok {
		delete(s.uploads, transferID)
	}
	s.mu.Unlock()
	if ok && deleteFile {
		_ = os.Remove(up.path)
	}
}

// sweepLocked expires incomplete uploads idle over 60 s and deletes
// consumed staging files. It takes the lock itself.
func (s *Store) sweepLocked() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var stale []string
	for id, up := range s.uploads {
		if (!up.completed && now.Sub(up.updated) > uploadIdle) || up.consumed {
			stale = append(stale, id)
		}
	}
	for _, id := range stale {
		if up, ok := s.uploads[id]; ok {
			delete(s.uploads, id)
			_ = os.Remove(up.path)
		}
	}
}

// writeAt writes payload at offset in path (seek + write, so a
// retransmitted chunk overwrites the same bytes).
func writeAt(path string, offset uint64, payload []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(int64(offset), io.SeekStart); err != nil {
		return err
	}
	_, err := f.Write(payload)
	return err
}

// copyFile copies src to dst.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// numberValue reads a JSON number as uint64 (encoding/json decodes numbers
// as float64 into map[string]any).
func numberValue(v any) (uint64, bool) {
	switch n := v.(type) {
	case float64:
		if n < 0 || n != float64(uint64(n)) {
			return 0, false
		}
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case uint64:
		return n, true
	case json.Number:
		parsed, err := n.Int64()
		if err != nil || parsed < 0 {
			return 0, false
		}
		return uint64(parsed), true
	default:
		return 0, false
	}
}

// sha256File returns the lowercase hex sha256 of a file.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 64*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// equalFoldHex compares two hex digests case-insensitively.
func equalFoldHex(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'F' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'F' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// isTransferID is the wire transfer identifier rule (Rust files.rs):
// non-empty, at most 128 bytes, ASCII alphanumerics plus _ : -.
func isTransferID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == ':' || b == '-') {
			return false
		}
	}
	return true
}

// isSHA256 reports whether s is a 64-digit hex string.
func isSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
			return false
		}
	}
	return true
}

// newUUID returns a random UUID v4 (uniqueness, not secrecy).
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// nowRFC3339Millis returns the current UTC time with millisecond precision.
func nowRFC3339Millis() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}
