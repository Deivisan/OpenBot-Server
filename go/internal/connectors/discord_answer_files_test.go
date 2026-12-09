package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// seedDiscordAnswerDraft writes a file into the file store and
// returns its attachment summary (the shape a persisted message
// carries in message_json.attachments).
func seedDiscordAnswerDraft(t *testing.T, store *files.Store, name string, bytes []byte) map[string]any {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, bytes, 0o600); err != nil {
		t.Fatalf("write staged file: %v", err)
	}
	summary, ferr := store.SaveAttachment(files.Staged{Path: path, Name: name, Mime: "text/plain", Size: uint64(len(bytes))}, "", "")
	if ferr != nil {
		t.Fatalf("save attachment: %v", ferr)
	}
	return summary
}

// discordAnswerMessageJSON builds the message_json of a message
// carrying the given attachment summaries.
func discordAnswerMessageJSON(t *testing.T, summaries ...map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"attachments": summaries})
	if err != nil {
		t.Fatalf("marshal message JSON: %v", err)
	}
	return string(raw)
}

func TestDiscordFilesSkippedText(t *testing.T) {
	if got := discordFilesSkippedText([]string{"a.pdf", "b.png"}); got != "Some files were not sent: a.pdf, b.png." {
		t.Fatalf("filesSkipped text = %q, want the verbatim Bun text", got)
	}
}

func TestDiscordAnswerFilesCollectsAssistantAttachments(t *testing.T) {
	ctx := context.Background()
	store := files.New(t.TempDir())
	report := seedDiscordAnswerDraft(t, store, "report.txt", []byte("hello"))
	threads := &fakeMessagingThreads{
		turnMessages: map[string][]teamapi.MessageRow{
			"openbot-thread-1|turn-1": {
				// A user message of the same turn never contributes.
				{MessageID: "turn-1", TurnID: "turn-1", Author: "user", MessageJSON: discordAnswerMessageJSON(t, report)},
				// The assistant message carries the file, plus an
				// attachment id the store cannot resolve (dropped,
				// not counted as skipped — Bun resolveAttachment
				// returns null and the file never joins the list).
				{MessageID: "turn-1:assistant", TurnID: "turn-1", Author: "assistant", MessageJSON: discordAnswerMessageJSON(t, report, map[string]any{"id": "missing"})},
			},
		},
	}
	r := NewRegistry()
	r.MessagingThreads = threads
	r.Files = store
	got := r.discordAnswerFiles(ctx, "openbot-thread-1", "turn-1")
	if len(got) != 1 {
		t.Fatalf("answer files = %+v, want 1 (the resolvable attachment only)", got)
	}
	if got[0].Name != "report.txt" || got[0].MIMEType != "text/plain" {
		t.Fatalf("answer file = %+v, want report.txt text/plain", got[0])
	}
	if bytes, err := os.ReadFile(got[0].Path); err != nil || string(bytes) != "hello" {
		t.Fatalf("answer file bytes = %q, %v, want hello", bytes, err)
	}
}

func TestDiscordAnswerFilesNeedsStores(t *testing.T) {
	ctx := context.Background()
	r := NewRegistry()
	if got := r.discordAnswerFiles(ctx, "openbot-thread-1", "turn-1"); len(got) != 0 {
		t.Fatalf("answer files = %+v, want none without stores", got)
	}
	r.MessagingThreads = &fakeMessagingThreads{}
	if got := r.discordAnswerFiles(ctx, "openbot-thread-1", "turn-1"); len(got) != 0 {
		t.Fatalf("answer files = %+v, want none without a file store", got)
	}
	r.Files = files.New(t.TempDir())
	if got := r.discordAnswerFiles(ctx, "openbot-thread-1", ""); len(got) != 0 {
		t.Fatalf("answer files = %+v, want none without a turn id", got)
	}
}

// discordAnswerFilesRegistry wires a Discord transport registry
// whose thread turn (turn-1, thread openbot-thread-1) carries one
// answer file, and returns the registries and fakes the test
// asserts on.
func discordAnswerFilesRegistry(t *testing.T, fileErr error) (*Registry, *fakeDiscordCall, *fakeDiscordFileCall, *fakeTurnRunner, *fakeThreadRunner) {
	t.Helper()
	r, fake, legacy, threadRunner, threads := newDiscordTransportRegistry(t)
	threadRunner.turnID = "turn-1"
	store := files.New(t.TempDir())
	report := seedDiscordAnswerDraft(t, store, "report.txt", []byte("hello"))
	threads.turnMessages = map[string][]teamapi.MessageRow{
		"openbot-thread-1|turn-1": {
			{MessageID: "turn-1:assistant", TurnID: "turn-1", Author: "assistant", MessageJSON: discordAnswerMessageJSON(t, report)},
		},
	}
	r.Files = store
	fileFake := &fakeDiscordFileCall{}
	if fileErr != nil {
		fileFake.answer = func(map[string]any, ingress.DiscordUploadFile) (json.RawMessage, error) {
			return nil, fileErr
		}
	}
	r.DiscordCallWithFile = fileFake.call
	return r, fake, fileFake, legacy, threadRunner
}

func TestDiscordTransportAnswerFilesUploadAfterText(t *testing.T) {
	r, fake, fileFake, _, threadRunner := discordAnswerFilesRegistry(t, nil)
	ctx := context.Background()
	r.HandleDiscordDelivery(ctx, discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// The text settles first (the working post is edited into the
	// answer), then the file rides as its own upload op.
	waitFor(t, func() bool { return len(fake.callsFor("editMessage")) == 1 })
	waitFor(t, func() bool { return len(fileFake.recorded()) == 1 })
	edits := fake.callsFor("editMessage")
	if edits[0]["content"] != "the answer" {
		t.Fatalf("answer edit = %v, want the answer text", edits[0])
	}
	uploads := fileFake.recorded()
	if uploads[0].request["op"] != "upload" || uploads[0].request["filename"] != "report.txt" {
		t.Fatalf("upload = %v, want op upload filename report.txt", uploads[0].request)
	}
	if string(uploads[0].file.Bytes) != "hello" {
		t.Fatalf("upload bytes = %q, want hello", uploads[0].file.Bytes)
	}
	// Nothing skipped: the only createMessage is the working post.
	if got := len(fake.callsFor("createMessage")); got != 1 {
		t.Fatalf("createMessage calls = %d, want 1 (working post only, no skipped note)", got)
	}
}

func TestDiscordTransportAnswerFilesSkippedNote(t *testing.T) {
	r, fake, fileFake, _, threadRunner := discordAnswerFilesRegistry(t, errors.New("relay down"))
	ctx := context.Background()
	r.HandleDiscordDelivery(ctx, discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	waitFor(t, func() bool { return len(fileFake.recorded()) == 1 })
	// The upload failed, so the file is skipped and the Bun
	// filesSkipped note posts as its own message.
	waitFor(t, func() bool { return len(fake.callsFor("createMessage")) == 2 })
	posts := fake.callsFor("createMessage")
	if posts[1]["content"] != "Some files were not sent: report.txt." {
		t.Fatalf("skipped note = %v, want the Bun filesSkipped text", posts[1]["content"])
	}
}

func TestDiscordTransportAnswerFilesEmptyReply(t *testing.T) {
	r, fake, fileFake, _, threadRunner := discordAnswerFilesRegistry(t, nil)
	threadRunner.reply = ""
	ctx := context.Background()
	r.HandleDiscordDelivery(ctx, discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	waitFor(t, func() bool { return len(fileFake.recorded()) == 1 })
	// No answer text: the working post is removed, no edit, and
	// the file still rides (Bun finalPost sends no noAnswer text
	// when files exist).
	if got := len(fake.callsFor("editMessage")); got != 0 {
		t.Fatalf("editMessage calls = %d, want 0 (no text to settle)", got)
	}
	if got := len(fake.callsFor("deleteMessage")); got != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 (working post removed)", got)
	}
}

func TestDiscordTransportAnswerFilesNotOnFailedTurn(t *testing.T) {
	r, _, fileFake, _, threadRunner := discordAnswerFilesRegistry(t, nil)
	threadRunner.err = errors.New("boom")
	ctx := context.Background()
	r.HandleDiscordDelivery(ctx, discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// A failed turn never uploads: Bun uploads only on a
	// finished/completed activity.
	time.Sleep(50 * time.Millisecond)
	if got := len(fileFake.recorded()); got != 0 {
		t.Fatalf("file calls = %d, want 0 (failed turn uploads nothing)", got)
	}
}

func TestDiscordTransportAnswerFilesLegacyRunnerTextOnly(t *testing.T) {
	r, fake, fileFake, legacy, _ := discordAnswerFilesRegistry(t, nil)
	// No link store, no thread runner: the legacy runner serves
	// the message and has no thread to read answer files from.
	r.MessagingThreads = nil
	r.TurnRunnerToThread = nil
	ctx := context.Background()
	r.HandleDiscordDelivery(ctx, discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	waitFor(t, func() bool { return len(legacy.calls) == 1 })
	// Give the settle a moment to upload if it wrongly tried:
	// the text still posts, but no file call may follow.
	waitFor(t, func() bool { return len(fake.callsFor("editMessage")) == 1 })
	time.Sleep(50 * time.Millisecond)
	if got := len(fileFake.recorded()); got != 0 {
		t.Fatalf("file calls = %d, want 0 (legacy runner has no thread, answers stay text-only)", got)
	}
}
