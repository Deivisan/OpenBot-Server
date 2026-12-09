package connectors

import (
	"context"
	"os"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// TestMessagingFilesSkippedText is the Bun filesSkipped post,
// verbatim on every platform (packages/i18n/src/messages/en/
// status/messaging.ts).
func TestMessagingFilesSkippedText(t *testing.T) {
	if got := messagingFilesSkippedText([]string{"a.pdf", "b.png"}); got != "Some files were not sent: a.pdf, b.png." {
		t.Fatalf("filesSkipped text = %q, want the verbatim Bun text", got)
	}
}

func TestAnswerFilesCollectsAssistantAttachments(t *testing.T) {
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
	got := r.answerFiles(ctx, "openbot-thread-1", "turn-1")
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

func TestAnswerFilesNeedsStoresAndTurnID(t *testing.T) {
	ctx := context.Background()
	r := NewRegistry()
	if got := r.answerFiles(ctx, "openbot-thread-1", "turn-1"); len(got) != 0 {
		t.Fatalf("answer files = %+v, want none without stores", got)
	}
	r.MessagingThreads = &fakeMessagingThreads{}
	if got := r.answerFiles(ctx, "openbot-thread-1", "turn-1"); len(got) != 0 {
		t.Fatalf("answer files = %+v, want none without a file store", got)
	}
	r.Files = files.New(t.TempDir())
	if got := r.answerFiles(ctx, "openbot-thread-1", ""); len(got) != 0 {
		t.Fatalf("answer files = %+v, want none without a turn id", got)
	}
	if got := r.answerFiles(ctx, "", "turn-1"); len(got) != 0 {
		t.Fatalf("answer files = %+v, want none without a thread id", got)
	}
}
