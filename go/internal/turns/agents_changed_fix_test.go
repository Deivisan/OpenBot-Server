package turns

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Issue #31: a queued delivery with attachments but no text (a
// shape queue/update explicitly allows) must promote into a task —
// Bun runQueuedMessageAsTask/moveToTask re-parents the message row
// without validating text. Before the fix, StartTaskWithOptions
// applied the strict validateText gate, so the promote always
// failed with ErrInvalidText and the entry was restored forever.

func TestPromoteQueuedAttachmentsOnly(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{Runner: d, TurnLock: d.TurnLock(agentID)}
	})

	draftID := stageDraft(t, f, "po1", "note.txt", "text/plain", []byte("promoted file"))
	entry := queue.NewEntry("d-po1", "m-po1", "", nil)
	entry.AttachmentDraftIDs = []string{draftID}
	rt.Enqueue(ctx, "a1", entry)

	task, err := d.PromoteQueued(ctx, "a1", "d-po1")
	if err != nil {
		t.Fatalf("PromoteQueued attachments-only: %v", err)
	}
	if task.Title != "" {
		t.Fatalf("promoted task title = %q, want empty (no opening text)", task.Title)
	}
	if _, ok := rt.Get(ctx, "a1", "d-po1"); ok {
		t.Fatal("promoted delivery still queued")
	}

	// The task thread's user message carries the attachment and the
	// turn ran with the attachments-only prompt (Bun moveToTask
	// parity: the moved message keeps its attachments).
	rows, err := s.ListMessages(ctx, task.ThreadID, nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var userMsg map[string]any
	var sawFiles bool
	for _, row := range rows {
		if row.Author == "user" {
			if err := json.Unmarshal([]byte(row.MessageJSON), &userMsg); err != nil {
				t.Fatalf("message JSON: %v", err)
			}
		}
		if row.Author == "assistant" && strings.Contains(row.MessageJSON, "Attached local files:") &&
			strings.Contains(row.MessageJSON, "note.txt") {
			sawFiles = true
		}
	}
	if userMsg == nil {
		t.Fatalf("no user message in the task thread %+v", rows)
	}
	atts, _ := userMsg["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", userMsg["attachments"])
	}
	if !sawFiles {
		t.Fatalf("assistant answer with the attached-files list missing in %+v", rows)
	}
}

func TestPromoteQueuedEmptyTextNoAttachmentsFails(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, func(agentID string) queue.Hooks {
		return queue.Hooks{Runner: d, TurnLock: d.TurnLock(agentID)}
	})

	// Empty/blank text with nothing attached stays invalid — the fix
	// mirrors the queue/update rule, it does not drop the gate.
	entry := queue.NewEntry("d-po2", "m-po2", "   ", nil)
	rt.Enqueue(ctx, "a1", entry)
	if _, err := d.PromoteQueued(ctx, "a1", "d-po2"); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("empty promote err = %v, want ErrInvalidText", err)
	}
	if _, ok := rt.Get(ctx, "a1", "d-po2"); !ok {
		t.Fatal("failed promote dropped the delivery from the queue")
	}
}

func TestValidateTaskTextRule(t *testing.T) {
	one := []Attachment{{ID: "att-1"}}
	cases := []struct {
		name string
		text string
		atts []Attachment
		want string
		fail bool
	}{
		{"empty without attachments", "", nil, "", true},
		{"blank without attachments", "   ", nil, "", true},
		{"empty with attachments", "", one, "", false},
		{"blank with attachments", "  ", one, "", false},
		{"text without attachments", " hi ", nil, "hi", false},
		{"text with attachments", " hi ", one, "hi", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateTaskText(tc.text, tc.atts)
			if tc.fail {
				if !errors.Is(err, ErrInvalidText) {
					t.Fatalf("validateTaskText(%q, %d atts) err = %v, want ErrInvalidText", tc.text, len(tc.atts), err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateTaskText(%q, %d atts): %v", tc.text, len(tc.atts), err)
			}
			if got != tc.want {
				t.Fatalf("validateTaskText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}
