package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// telegramUploadDriver builds a Telegram driver over the fake
// relay call, with the relay upload seam recording its calls and
// answering the given message id (or the given error).
func telegramUploadDriver(t *testing.T, fake *fakeTelegramCall, uploadErr error) (*TelegramDriver, *[]telegramUploadCall) {
	t.Helper()
	driver := NewTelegramDriver(testTelegramChatID, testTelegramBotID, "Chat", "testbot", strPtr("agent-1"), nil, fake.call, nil, t.Logf)
	var uploads []telegramUploadCall
	driver.uploadFile = func(_ context.Context, token, path string) (int64, error) {
		uploads = append(uploads, telegramUploadCall{token: token, path: path})
		if uploadErr != nil {
			return 0, uploadErr
		}
		return 42, nil
	}
	return driver, &uploads
}

type telegramUploadCall struct {
	token string
	path  string
}

func telegramUploadFile(t *testing.T, name string, bytes []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, bytes, 0o600); err != nil {
		t.Fatalf("write upload file: %v", err)
	}
	return path
}

func TestTelegramDriverUploadAfterText(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTelegramCall{}
	driver, uploads := telegramUploadDriver(t, fake, nil)
	path := telegramUploadFile(t, "report.txt", []byte("hello"))
	skipped, firstID := driver.Upload(ctx, "t5", "7", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v, want none", skipped)
	}
	if firstID != "42" {
		t.Fatalf("first id = %q, want 42 (the relay upload answer)", firstID)
	}
	if len(*uploads) != 1 {
		t.Fatalf("uploads = %d, want 1", len(*uploads))
	}
	if (*uploads)[0].token != "tok-1" || (*uploads)[0].path != path {
		t.Fatalf("upload = %+v, want token tok-1 path %s", (*uploads)[0], path)
	}
	// sendDocument carries the file name and the answer's
	// placement: the forum thread and the reply to the origin
	// (Bun telegramPlacement).
	docs := fake.callsFor("sendDocument")
	if len(docs) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1", len(docs))
	}
	var params map[string]any
	if err := json.Unmarshal(docs[0].params, &params); err != nil {
		t.Fatalf("sendDocument params: %v", err)
	}
	if chatID, ok := params["chat_id"].(float64); !ok || int64(chatID) != 987654321 {
		t.Fatalf("chat_id = %v, want 987654321 (JSON number, Bun #chatNumber)", params["chat_id"])
	}
	if params["file_name"] != "report.txt" {
		t.Fatalf("file_name = %v, want report.txt", params["file_name"])
	}
	if threadID, ok := params["message_thread_id"].(float64); !ok || int64(threadID) != 5 {
		t.Fatalf("message_thread_id = %v, want 5 (threadKey t5)", params["message_thread_id"])
	}
	replyParams, ok := params["reply_parameters"].(map[string]any)
	if !ok {
		t.Fatalf("reply_parameters = %v, want {message_id: 7}", params["reply_parameters"])
	}
	if messageID, ok := replyParams["message_id"].(float64); !ok || int64(messageID) != 7 {
		t.Fatalf("reply message_id = %v, want 7", replyParams["message_id"])
	}
}

func TestTelegramDriverUploadSkips(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTelegramCall{}
	driver, uploads := telegramUploadDriver(t, fake, nil)
	empty := telegramUploadFile(t, "empty.txt", nil)
	big := filepath.Join(t.TempDir(), "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatalf("create big file: %v", err)
	}
	if err := f.Truncate(21 * 1024 * 1024); err != nil {
		t.Fatalf("truncate big file: %v", err)
	}
	_ = f.Close()
	good := telegramUploadFile(t, "good.txt", []byte("ok"))
	files := []messagingAnswerFile{
		{Path: empty, Name: "empty.txt", MIMEType: "text/plain"},
		{Path: big, Name: "big.bin", MIMEType: "application/octet-stream"},
		{Path: filepath.Join(t.TempDir(), "missing.txt"), Name: "missing.txt", MIMEType: "text/plain"},
		{Path: good, Name: "good.txt", MIMEType: "text/plain"},
	}
	skipped, firstID := driver.Upload(ctx, "", "", files)
	if len(skipped) != 3 || skipped[0] != "empty.txt" || skipped[1] != "big.bin" || skipped[2] != "missing.txt" {
		t.Fatalf("skipped = %v, want [empty.txt big.bin missing.txt]", skipped)
	}
	if firstID != "42" {
		t.Fatalf("first id = %q, want 42 (only the good file posted)", firstID)
	}
	if len(*uploads) != 1 {
		t.Fatalf("uploads = %d, want 1 (only the good file)", len(*uploads))
	}
}

func TestTelegramDriverUploadNoTokenSkips(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTelegramCall{sendDocument: json.RawMessage(`{"ok":true}`)}
	driver, uploads := telegramUploadDriver(t, fake, nil)
	path := telegramUploadFile(t, "report.txt", []byte("hello"))
	skipped, firstID := driver.Upload(ctx, "", "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] (no upload token in the ticket)", skipped)
	}
	if firstID != "" {
		t.Fatalf("first id = %q, want empty (nothing posted)", firstID)
	}
	if len(*uploads) != 0 {
		t.Fatalf("uploads = %d, want 0 (no token, no upload)", len(*uploads))
	}
}

func TestTelegramDriverUploadFailureSkips(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTelegramCall{}
	driver, uploads := telegramUploadDriver(t, fake, errors.New("relay down"))
	path := telegramUploadFile(t, "report.txt", []byte("hello"))
	skipped, firstID := driver.Upload(ctx, "", "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] (upload failed)", skipped)
	}
	if firstID != "" {
		t.Fatalf("first id = %q, want empty (nothing posted)", firstID)
	}
	if len(*uploads) != 1 {
		t.Fatalf("uploads = %d, want 1 (attempted, then skipped)", len(*uploads))
	}
}

func TestTelegramDriverUploadNoSeamSkips(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTelegramCall{}
	driver := NewTelegramDriver(testTelegramChatID, testTelegramBotID, "Chat", "testbot", strPtr("agent-1"), nil, fake.call, nil, t.Logf)
	path := telegramUploadFile(t, "report.txt", []byte("hello"))
	skipped, firstID := driver.Upload(ctx, "", "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] (no relay upload wired)", skipped)
	}
	if firstID != "" {
		t.Fatalf("first id = %q, want empty (nothing posted)", firstID)
	}
	if len(fake.callsFor("sendDocument")) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1 (ticket asked, upload unwired)", len(fake.callsFor("sendDocument")))
	}
}

func TestTelegramDriverUploadFileName(t *testing.T) {
	if got := telegramUploadFileName(strings.Repeat("a", 300)); len(got) != 255 {
		t.Fatalf("long name length = %d, want 255 (Bun slice(0, 255))", len(got))
	}
	if got := telegramUploadFileName("   "); got != "file" {
		t.Fatalf("blank name = %q, want file", got)
	}
}

// telegramAnswerFilesRegistry wires a Telegram transport registry
// whose thread turn (turn-1, thread openbot-thread-1) carries one
// answer file, and returns the registry and the fakes the test
// asserts on. uploadErr fails the relay upload instead.
func telegramAnswerFilesRegistry(t *testing.T, uploadErr error) (*Registry, *fakeTelegramCall, *fakeThreadRunner, *[]telegramUploadCall) {
	t.Helper()
	r, fake, _, threads, threadRunner := newThreadedTelegramRegistry(t, testTelegramChatID)
	threadRunner.turnID = "turn-1"
	store := files.New(t.TempDir())
	report := seedDiscordAnswerDraft(t, store, "report.txt", []byte("hello"))
	threads.turnMessages = map[string][]teamapi.MessageRow{
		"openbot-thread-1|turn-1": {
			{MessageID: "turn-1:assistant", TurnID: "turn-1", Author: "assistant", MessageJSON: discordAnswerMessageJSON(t, report)},
		},
	}
	r.Files = store
	var uploads []telegramUploadCall
	r.TelegramFileUpload = func(_ context.Context, token, path string) (int64, error) {
		uploads = append(uploads, telegramUploadCall{token: token, path: path})
		if uploadErr != nil {
			return 0, uploadErr
		}
		return 42, nil
	}
	return r, fake, threadRunner, &uploads
}

func telegramAnswerDelivery(t *testing.T) []byte {
	t.Helper()
	return telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hello bot"),
	})
}

func TestTelegramTransportAnswerFilesUploadAfterText(t *testing.T) {
	r, fake, _, uploads := telegramAnswerFilesRegistry(t, nil)
	ctx := context.Background()
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID, telegramAnswerDelivery(t)))

	// The text settles first (the working post is edited into the
	// answer), then the file rides as its own sendDocument.
	if len(fake.callsFor("sendDocument")) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1", len(fake.callsFor("sendDocument")))
	}
	if len(*uploads) != 1 {
		t.Fatalf("uploads = %d, want 1", len(*uploads))
	}
	if (*uploads)[0].token != "tok-1" {
		t.Fatalf("upload token = %q, want tok-1 (the sendDocument ticket)", (*uploads)[0].token)
	}
	// Nothing skipped: no second sendMessage besides the working
	// post.
	if got := len(fake.callsFor("sendMessage")); got != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post only, no skipped note)", got)
	}
}

func TestTelegramTransportAnswerFilesSkippedNote(t *testing.T) {
	r, fake, _, uploads := telegramAnswerFilesRegistry(t, errors.New("relay down"))
	ctx := context.Background()
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID, telegramAnswerDelivery(t)))

	if len(fake.callsFor("sendDocument")) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1 (attempted, then skipped)", len(fake.callsFor("sendDocument")))
	}
	if len(*uploads) != 1 {
		t.Fatalf("uploads = %d, want 1 (attempted, then skipped)", len(*uploads))
	}
	// The upload failed, so the file is skipped and the Bun
	// filesSkipped note posts as its own message.
	sends := fake.callsFor("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (working post + skipped note)", len(sends))
	}
	params := sendMessageParams(t, sends[1])
	if params["text"] != "Some files were not sent: report.txt." {
		t.Fatalf("skipped note = %v, want the Bun filesSkipped text", params["text"])
	}
}

func TestTelegramTransportAnswerFilesEmptyReply(t *testing.T) {
	r, fake, threadRunner, uploads := telegramAnswerFilesRegistry(t, nil)
	threadRunner.reply = ""
	ctx := context.Background()
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID, telegramAnswerDelivery(t)))

	// An empty reply deletes the working post and posts no text —
	// but the turn's files still ride.
	if len(fake.callsFor("deleteMessage")) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 (working post)", len(fake.callsFor("deleteMessage")))
	}
	if len(fake.callsFor("sendDocument")) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1 (files ride without text)", len(fake.callsFor("sendDocument")))
	}
	if len(*uploads) != 1 {
		t.Fatalf("uploads = %d, want 1", len(*uploads))
	}
}

func TestTelegramTransportNoAnswerFilesNoUpload(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	ctx := context.Background()
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID, telegramAnswerDelivery(t)))

	// No file store, no answer files: the text-only path is
	// unchanged and no sendDocument is attempted.
	if len(fake.callsFor("sendDocument")) != 0 {
		t.Fatalf("sendDocument calls = %d, want 0 (no answer files)", len(fake.callsFor("sendDocument")))
	}
}
