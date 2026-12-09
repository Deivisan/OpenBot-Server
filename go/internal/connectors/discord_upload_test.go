package connectors

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// fakeDiscordFileCall records Discord API calls carrying a file and
// answers them from a script. It stands in for
// Registry.DiscordCallWithFile.
type fakeDiscordFileCall struct {
	mu     sync.Mutex
	calls  []fakeDiscordFileCallRecord
	answer func(request map[string]any, file ingress.DiscordUploadFile) (json.RawMessage, error)
}

type fakeDiscordFileCallRecord struct {
	request map[string]any
	file    ingress.DiscordUploadFile
}

func (f *fakeDiscordFileCall) call(_ context.Context, request json.RawMessage, file ingress.DiscordUploadFile) (json.RawMessage, error) {
	var decoded map[string]any
	if err := json.Unmarshal(request, &decoded); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, fakeDiscordFileCallRecord{request: decoded, file: file})
	f.mu.Unlock()
	if f.answer != nil {
		return f.answer(decoded, file)
	}
	return json.RawMessage(`{"message":{"id":"msg-1"}}`), nil
}

func (f *fakeDiscordFileCall) recorded() []fakeDiscordFileCallRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeDiscordFileCallRecord, len(f.calls))
	copy(out, f.calls)
	return out
}

func newDiscordUploadDriver(fileCall *fakeDiscordFileCall) *DiscordDriver {
	driver := NewDiscordDriver("g1", "Guild", "app-1", nil, nil)
	driver.callFileAPI = fileCall.call
	return driver
}

func writeDiscordUploadFile(t *testing.T, name string, bytes []byte) discordUploadFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, bytes, 0o600); err != nil {
		t.Fatalf("write upload file: %v", err)
	}
	return discordUploadFile{Path: path, Name: name, MIMEType: "text/plain"}
}

func TestDiscordUploadSendsOpWithFilename(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	driver := newDiscordUploadDriver(fake)
	file := writeDiscordUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(context.Background(), "c1", "", []discordUploadFile{file})
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v, want none", skipped)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("file calls = %d, want 1", len(calls))
	}
	call := calls[0]
	if call.request["op"] != "upload" || call.request["guildId"] != "g1" || call.request["channelId"] != "c1" {
		t.Errorf("request = %v, want op upload guild g1 channel c1", call.request)
	}
	if call.request["filename"] != "report.txt" {
		t.Errorf("filename = %v, want report.txt", call.request["filename"])
	}
	if call.request["replyTo"] != nil {
		t.Errorf("replyTo = %v, want null without a reply target", call.request["replyTo"])
	}
	if _, ok := call.request["content"]; ok {
		t.Errorf("request = %v, want no content on a bare upload", call.request)
	}
	if string(call.file.Bytes) != "hello" || call.file.MIMEType != "text/plain" {
		t.Errorf("file = %+v, want the bytes and text/plain", call.file)
	}
}

func TestDiscordUploadSkipsEmptyMissingAndOversized(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	driver := newDiscordUploadDriver(fake)
	empty := writeDiscordUploadFile(t, "empty.txt", []byte{})
	missing := discordUploadFile{Path: filepath.Join(t.TempDir(), "nope.txt"), Name: "nope.txt", MIMEType: "text/plain"}
	// One byte over the Bun 10 MiB upload limit.
	big := make([]byte, discordUploadBytesLimit+1)
	for i := range big {
		big[i] = 'x'
	}
	oversized := writeDiscordUploadFile(t, "big.bin", big)
	good := writeDiscordUploadFile(t, "good.txt", []byte("ok"))
	skipped := driver.Upload(context.Background(), "c1", "m1", []discordUploadFile{empty, missing, oversized, good})
	if len(skipped) != 3 || skipped[0] != "empty.txt" || skipped[1] != "nope.txt" || skipped[2] != "big.bin" {
		t.Fatalf("skipped = %v, want [empty.txt nope.txt big.bin]", skipped)
	}
	calls := fake.recorded()
	if len(calls) != 1 || calls[0].request["filename"] != "good.txt" {
		t.Fatalf("file calls = %v, want only good.txt", calls)
	}
	if calls[0].request["replyTo"] != "m1" {
		t.Errorf("replyTo = %v, want m1", calls[0].request["replyTo"])
	}
}

func TestDiscordUploadSkipsFailedCall(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	fake.answer = func(request map[string]any, file ingress.DiscordUploadFile) (json.RawMessage, error) {
		return nil, &ingress.DiscordAPIError{Op: "upload", Code: "forbidden"}
	}
	driver := newDiscordUploadDriver(fake)
	file := writeDiscordUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(context.Background(), "c1", "", []discordUploadFile{file})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt]", skipped)
	}
}

func TestDiscordUploadWithoutFileCallIsHonest(t *testing.T) {
	driver := NewDiscordDriver("g1", "Guild", "app-1", nil, nil)
	file := writeDiscordUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(context.Background(), "c1", "", []discordUploadFile{file})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] without a file call wired", skipped)
	}
}

func TestDiscordPostFileWithText(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	driver := newDiscordUploadDriver(fake)
	file := writeDiscordUploadFile(t, "photo.png", []byte{1, 2, 3})
	file.MIMEType = "image/png"
	id, err := driver.PostFileWithText(context.Background(), "c1", "", "look at this", file)
	if err != nil {
		t.Fatalf("PostFileWithText: %v", err)
	}
	if id != "msg-1" {
		t.Fatalf("id = %q, want msg-1", id)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("file calls = %d, want 1", len(calls))
	}
	if calls[0].request["content"] != "look at this" || calls[0].request["filename"] != "photo.png" {
		t.Errorf("request = %v, want content + filename", calls[0].request)
	}
	if calls[0].file.MIMEType != "image/png" {
		t.Errorf("mime = %q, want image/png", calls[0].file.MIMEType)
	}
}

func TestDiscordPostFileWithTextBlankCaptionSendsNothing(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	driver := newDiscordUploadDriver(fake)
	file := writeDiscordUploadFile(t, "photo.png", []byte{1, 2, 3})
	id, err := driver.PostFileWithText(context.Background(), "c1", "", "   ", file)
	if err != nil || id != "" {
		t.Fatalf("id = %q, err = %v, want empty with no call", id, err)
	}
	if len(fake.recorded()) != 0 {
		t.Fatalf("file calls = %d, want none for a blank caption", len(fake.recorded()))
	}
}

func TestDiscordPostFileWithTextRefusedBeforePostIsNull(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	fake.answer = func(request map[string]any, file ingress.DiscordUploadFile) (json.RawMessage, error) {
		return nil, &ingress.DiscordAPIError{Op: "upload", Code: "unknown_guild"}
	}
	driver := newDiscordUploadDriver(fake)
	file := writeDiscordUploadFile(t, "photo.png", []byte{1, 2, 3})
	id, err := driver.PostFileWithText(context.Background(), "c1", "", "hi", file)
	if err != nil || id != "" {
		t.Fatalf("id = %q, err = %v, want empty nil on a refusal before the post", id, err)
	}
}

func TestDiscordPostFileWithTextPossiblyPostedFails(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	fake.answer = func(request map[string]any, file ingress.DiscordUploadFile) (json.RawMessage, error) {
		return nil, &ingress.DiscordAPIError{Op: "upload", Code: "discord_failed"}
	}
	driver := newDiscordUploadDriver(fake)
	file := writeDiscordUploadFile(t, "photo.png", []byte{1, 2, 3})
	if _, err := driver.PostFileWithText(context.Background(), "c1", "", "hi", file); err == nil {
		t.Fatal("PostFileWithText: want an error when the file may already be posted")
	}
}

func TestDiscordUploadRateLimitRetry(t *testing.T) {
	fake := &fakeDiscordFileCall{}
	attempts := 0
	fake.answer = func(request map[string]any, file ingress.DiscordUploadFile) (json.RawMessage, error) {
		attempts++
		if attempts <= 2 {
			return nil, &ingress.DiscordAPIError{Op: "upload", Code: "rate_limited", RetryAfterMs: 2000}
		}
		return json.RawMessage(`{"message":{"id":"msg-1"}}`), nil
	}
	driver := newDiscordUploadDriver(fake)
	var sleeps []time.Duration
	driver.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	file := writeDiscordUploadFile(t, "photo.png", []byte{1, 2, 3})
	id, err := driver.PostFileWithText(context.Background(), "c1", "", "hi", file)
	if err != nil {
		t.Fatalf("PostFileWithText: %v", err)
	}
	if id != "msg-1" {
		t.Fatalf("id = %q, want msg-1", id)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	if len(sleeps) != 2 || sleeps[0] != 2*time.Second || sleeps[1] != 2*time.Second {
		t.Errorf("sleeps = %v, want [2s 2s]", sleeps)
	}
}
