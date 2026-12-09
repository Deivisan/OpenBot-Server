package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// fakeTelegramFileDownload records downloads and writes scripted
// bytes into the destination; err fails every download.
type fakeTelegramFileDownload struct {
	calls []telegramFileDownloadCall
	bytes []byte
	err   error
}

type telegramFileDownloadCall struct {
	token    string
	maxBytes int64
}

func (f *fakeTelegramFileDownload) download(_ context.Context, token, dest string, maxBytes int64) error {
	f.calls = append(f.calls, telegramFileDownloadCall{token: token, maxBytes: maxBytes})
	if f.err != nil {
		return f.err
	}
	return os.WriteFile(dest, f.bytes, 0o600)
}

// newFileTelegramRegistry builds a linked Telegram registry with
// the file store and a fake relay download wired (the daemon wires
// the real store and ingress.Ingress.DownloadTelegramFile). The
// fake download writes "telegram-file-bytes" for every token.
func newFileTelegramRegistry(t *testing.T, chatID string) (*Registry, *fakeTelegramCall, *fakeTurnRunner, *fakeTelegramFileDownload) {
	t.Helper()
	r, fake, turns := newLinkedTelegramRegistry(t, chatID)
	r.Files = files.New(t.TempDir())
	down := &fakeTelegramFileDownload{bytes: []byte("telegram-file-bytes")}
	r.TelegramFileDownload = down.download
	return r, fake, turns, down
}

// telegramPhotoMessage is a message with one photo and no text (the
// largest photo wins, like Bun inboundFiles).
func telegramPhotoMessage(chatID string, messageID int, fileID string, size int64) map[string]any {
	msg := telegramMessage(chatID, "private", messageID, 555, "Deivi", "")
	msg["photo"] = []any{map[string]any{"file_id": fileID, "file_size": size}}
	return msg
}

// telegramDocumentMessage is a message with one document, optionally
// with a caption as text.
func telegramDocumentMessage(chatID string, messageID int, fileID, name, mime string, size int64, caption string) map[string]any {
	msg := telegramMessage(chatID, "private", messageID, 555, "Deivi", caption)
	msg["document"] = map[string]any{
		"file_id":   fileID,
		"file_name": name,
		"mime_type": mime,
		"file_size": size,
	}
	return msg
}

// deliverTelegramMessage feeds one message update to the transport.
func deliverTelegramMessage(t *testing.T, r *Registry, chatID string, updateID int, msg map[string]any) {
	t.Helper()
	body := telegramUpdateJSON(t, updateID, map[string]any{"message": msg})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(chatID, body))
}

// draftBytes resolves a draft id through the registry file store
// and returns its stored bytes (the turn driver resolves the same
// way, with sha256 verification).
func draftBytes(t *testing.T, r *Registry, draftID string) []byte {
	t.Helper()
	staged, ok := r.Files.Attachment(draftID)
	if !ok {
		t.Fatalf("Attachment(%q) not found", draftID)
	}
	raw, err := os.ReadFile(staged.Path)
	if err != nil {
		t.Fatalf("read draft %q: %v", draftID, err)
	}
	return raw
}

func TestTelegramFilesPhotoDownloadsToDraft(t *testing.T) {
	r, fake, turns, down := newFileTelegramRegistry(t, testTelegramChatID)
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramPhotoMessage(testTelegramChatID, 11, "photo-1", 11))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	// No text: the file name rides as the message text (Bun
	// fileNames), and the downloaded file rides as a draft.
	if turns.calls[0].text != "photo.jpg" {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, "photo.jpg")
	}
	if len(turns.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 draft", turns.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, turns.calls[0].draftIDs[0]); string(got) != "telegram-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
	// getFile resolved the file_id through the ingress call, and
	// the relay download fetched the token it returned.
	getFiles := fake.callsFor("getFile")
	if len(getFiles) != 1 {
		t.Fatalf("getFile calls = %d, want 1", len(getFiles))
	}
	var params map[string]any
	if err := json.Unmarshal(getFiles[0].params, &params); err != nil {
		t.Fatalf("unmarshal getFile params: %v", err)
	}
	if params["file_id"] != "photo-1" {
		t.Fatalf("getFile file_id = %v, want %q", params["file_id"], "photo-1")
	}
	chatID, ok := params["chat_id"].(float64)
	if !ok || int64(chatID) != 987654321 {
		t.Fatalf("getFile chat_id = %v, want %s", params["chat_id"], testTelegramChatID)
	}
	if len(down.calls) != 1 || down.calls[0].token != "tok-1" {
		t.Fatalf("downloads = %+v, want one download of tok-1", down.calls)
	}
	// The working post goes out, then the reply edits it into the
	// answer.
	if len(fake.callsFor("sendMessage")) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(fake.callsFor("sendMessage")))
	}
	if len(fake.callsFor("editMessageText")) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (reply edits the working post)", len(fake.callsFor("editMessageText")))
	}
}

func TestTelegramFilesDocumentWithCaption(t *testing.T) {
	r, _, turns, _ := newFileTelegramRegistry(t, testTelegramChatID)
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramDocumentMessage(testTelegramChatID, 12, "doc-1", "report.pdf", "application/pdf", 123, "look at this"))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if turns.calls[0].text != "look at this" {
		t.Fatalf("turn text = %q, want the caption", turns.calls[0].text)
	}
	if len(turns.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 draft", turns.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, turns.calls[0].draftIDs[0]); string(got) != "telegram-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
}

func TestTelegramFilesTooLargeStaysNameOnly(t *testing.T) {
	r, fake, turns, down := newFileTelegramRegistry(t, testTelegramChatID)
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramDocumentMessage(testTelegramChatID, 13, "big-1", "big.bin", "application/octet-stream", 200*1024*1024, ""))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	// The turn still runs, with the name and the Bun note saying
	// the file did not arrive because it is too large.
	want := "big.bin\n\n(Files that did not arrive: big.bin (too large))"
	if turns.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, want)
	}
	if len(fake.callsFor("getFile")) != 0 {
		t.Fatalf("getFile calls = %d, want 0 (cap checked before getFile)", len(fake.callsFor("getFile")))
	}
	if len(down.calls) != 0 {
		t.Fatalf("downloads = %d, want 0", len(down.calls))
	}
}

func TestTelegramFilesGetFileFailureStaysNameOnly(t *testing.T) {
	r, fake, turns, down := newFileTelegramRegistry(t, testTelegramChatID)
	fake.getFileErr = errors.New("relay down")
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramPhotoMessage(testTelegramChatID, 14, "photo-1", 11))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	want := "photo.jpg\n\n(Files that did not arrive: photo.jpg (the download failed; the sender can send it again))"
	if turns.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, want)
	}
	if len(down.calls) != 0 {
		t.Fatalf("downloads = %d, want 0", len(down.calls))
	}
}

func TestTelegramFilesDownloadFailureStaysNameOnly(t *testing.T) {
	r, _, turns, down := newFileTelegramRegistry(t, testTelegramChatID)
	down.err = errors.New("relay down")
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramPhotoMessage(testTelegramChatID, 15, "photo-1", 11))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	if !strings.Contains(turns.calls[0].text, "(the download failed; the sender can send it again)") {
		t.Fatalf("turn text = %q, want the download-failed note", turns.calls[0].text)
	}
}

func TestTelegramFilesGetFileWithoutTokenStaysNameOnly(t *testing.T) {
	r, fake, turns, down := newFileTelegramRegistry(t, testTelegramChatID)
	fake.getFile = json.RawMessage(`{"fileSize":11}`)
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramPhotoMessage(testTelegramChatID, 16, "photo-1", 11))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	if !strings.Contains(turns.calls[0].text, "(the download failed; the sender can send it again)") {
		t.Fatalf("turn text = %q, want the download-failed note", turns.calls[0].text)
	}
	if len(down.calls) != 0 {
		t.Fatalf("downloads = %d, want 0 (no token, no download)", len(down.calls))
	}
}

func TestTelegramFilesCapAtTen(t *testing.T) {
	r, _, _, down := newFileTelegramRegistry(t, testTelegramChatID)
	// One update carries a single document in Go's inboundFiles,
	// so the 10-file cap is exercised at the helper level with
	// eleven files, like a message batch.
	inbound := make([]telegramInboundFile, 0, 11)
	for i := 1; i <= 11; i++ {
		inbound = append(inbound, telegramInboundFile{
			id:       fmt.Sprintf("doc-%02d", i),
			name:     fmt.Sprintf("f%02d.bin", i),
			mimeType: "application/octet-stream",
			size:     11,
		})
	}
	draftIDs, skipped := r.telegramDownloadFiles(context.Background(), &MessagingConnection{WorkspaceID: testTelegramChatID}, inbound, &telegramDownloadBudget{})
	if len(draftIDs) != 10 {
		t.Fatalf("drafts = %d, want 10", len(draftIDs))
	}
	if len(skipped) != 1 || skipped[0].name != "f11.bin" || skipped[0].reason != "more than 10 files" {
		t.Fatalf("skipped = %+v, want f11.bin / %q", skipped, "more than 10 files")
	}
	if len(down.calls) != 10 {
		t.Fatalf("downloads = %d, want 10", len(down.calls))
	}
	if note := missingFilesNote(skipped); note != "(Files that did not arrive: f11.bin (more than 10 files))" {
		t.Fatalf("note = %q, want the Bun missing-files shape", note)
	}
}

func TestTelegramFilesWithoutSeamsStaysNameOnly(t *testing.T) {
	// No file store and no download seam wired (the registry as
	// newLinkedTelegramRegistry builds it): the file stays a name
	// in the text and getFile is never called.
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramPhotoMessage(testTelegramChatID, 18, "photo-1", 11))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if turns.calls[0].text != "photo.jpg" {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, "photo.jpg")
	}
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	if len(fake.callsFor("getFile")) != 0 {
		t.Fatalf("getFile calls = %d, want 0 (degraded mode)", len(fake.callsFor("getFile")))
	}
}

func TestTelegramFilesThreadRunnerGetsDrafts(t *testing.T) {
	r, _, turns, _, threadRunner := newThreadedTelegramRegistry(t, testTelegramChatID)
	r.Files = files.New(t.TempDir())
	down := &fakeTelegramFileDownload{bytes: []byte("telegram-file-bytes")}
	r.TelegramFileDownload = down.download
	deliverTelegramMessage(t, r, testTelegramChatID, 1,
		telegramPhotoMessage(testTelegramChatID, 19, "photo-1", 11))

	if len(threadRunner.calls) != 1 {
		t.Fatalf("thread turns = %d, want 1", len(threadRunner.calls))
	}
	if len(threadRunner.calls[0].draftIDs) != 1 {
		t.Fatalf("thread drafts = %v, want 1 draft", threadRunner.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, threadRunner.calls[0].draftIDs[0]); string(got) != "telegram-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
	if len(turns.calls) != 0 {
		t.Fatalf("legacy turns = %d, want 0 (thread runner served it)", len(turns.calls))
	}
}
