package turns

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Hermetic tests for the thread-reply core plumbing
// (thread_reply_core.go): the queued-entry extraction the RunTurn
// replay line will call, the beginTurn-branch persist helper, and
// the idle SendTaskReply against the real SQLStore (which now
// implements the reply seam, so the thread_files unsupported refusal
// no longer fires for the production store). These compile and pass
// before the coordinator's turns.go lines land; the full
// RunTurn-replay assertion belongs with those lines.

func TestThreadReplyCoreEntryReplyTo(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")

	cases := []struct {
		name  string
		entry queue.Entry
		want  string
	}{
		{
			name:  "column wins over body",
			entry: queue.Entry{ReplyToMessageID: strptr("m9"), Body: json.RawMessage(`{"text":"x","replyToMessageId":"m-other"}`)},
			want:  "m9",
		},
		{
			name:  "body fallback",
			entry: queue.Entry{Body: json.RawMessage(`{"text":"x","replyToMessageId":"m-body"}`)},
			want:  "m-body",
		},
		{
			name:  "no reply anywhere",
			entry: queue.Entry{Body: json.RawMessage(`{"text":"x"}`)},
			want:  "",
		},
		{
			name:  "empty column and no body",
			entry: queue.Entry{ReplyToMessageID: strptr("")},
			want:  "",
		},
		{
			name:  "non-object body",
			entry: queue.Entry{Body: json.RawMessage(`["m1"]`)},
			want:  "",
		},
	}
	for _, tc := range cases {
		if got := d.threadReplyCoreEntryReplyTo(tc.entry); got != tc.want {
			t.Fatalf("%s: replyTo = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestThreadReplyCorePersistReplayShapedMessage exercises the exact
// persist the coordinator's beginTurn branch will run for a RunTurn
// replay: entry -> extraction -> persist helper -> persisted JSON.
func TestThreadReplyCorePersistReplayShapedMessage(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	entry := queue.Entry{ThreadID: "th1", Text: "queued reply"}
	entry.ReplyToMessageID = strptr("m1")
	replyTo := d.threadReplyCoreEntryReplyTo(entry)
	if replyTo != "m1" {
		t.Fatalf("entry replyTo = %q, want m1", replyTo)
	}
	d.persistThreadReplyCoreUserMessage(ctx, "a1", "th1", "turn-replay-1", "queued reply", nil, replyTo)
	msg := persistedUserMessage(t, s, "turn-replay-1")
	if msg["replyToMessageId"] != "m1" || msg["text"] != "queued reply" {
		t.Fatalf("persisted replay message = %v, want replyToMessageId m1", msg)
	}
	if _, has := msg["attachments"]; has {
		t.Fatalf("persisted replay message = %v, want no attachments key", msg)
	}

	// Attachments ride the same insert through their summaries.
	atts := []Attachment{{ID: "att1", Summary: map[string]any{"id": "att1", "name": "f.txt"}}}
	d.persistThreadReplyCoreUserMessage(ctx, "a1", "th1", "turn-replay-2", "with files", atts, "m2")
	msg = persistedUserMessage(t, s, "turn-replay-2")
	if msg["replyToMessageId"] != "m2" {
		t.Fatalf("persisted replay+files message = %v, want replyToMessageId m2", msg)
	}
	if got, _ := msg["attachments"].([]any); len(got) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}
}

// TestThreadReplyCoreSendTaskReplyPersistsOnRealStore is the idle
// path against the production store: SendTaskReply (the
// thread_files.go driver half) must persist replyToMessageId for
// real now that *teamapi.SQLStore implements the seam, and omit the
// key when the target is empty.
func TestThreadReplyCoreSendTaskReplyPersistsOnRealStore(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	receipt, err := d.SendTaskReply(ctx, "a1", "th1", "replying real", nil, "m1", "")
	if err != nil {
		t.Fatalf("SendTaskReply on real store: %v", err)
	}
	messageID, _ := receipt["messageId"].(string)
	deliveries, _ := receipt["deliveries"].([]any)
	if messageID == "" || len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one completed delivery", receipt)
	}
	if delivery, _ := deliveries[0].(map[string]any); delivery["status"] != StatusCompleted {
		t.Fatalf("delivery = %+v, want completed", delivery)
	}
	msg := persistedUserMessage(t, s, messageID)
	if msg["replyToMessageId"] != "m1" || msg["text"] != "replying real" {
		t.Fatalf("persisted message = %v, want replyToMessageId m1 with the reply text", msg)
	}

	receipt, err = d.SendTaskReply(ctx, "a1", "th1", "plain again", nil, "", "")
	if err != nil {
		t.Fatalf("SendTaskReply empty target on real store: %v", err)
	}
	messageID, _ = receipt["messageId"].(string)
	msg = persistedUserMessage(t, s, messageID)
	if _, has := msg["replyToMessageId"]; has {
		t.Fatalf("persisted message = %v, want no replyToMessageId key for an empty target", msg)
	}
}
