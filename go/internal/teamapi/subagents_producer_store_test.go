package teamapi

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func producerSubagent(id, title, status string) ConversationSubagent {
	endedAt := "2026-12-09T00:01:00Z"
	sub := ConversationSubagent{
		ID: id, Title: title, Status: ConversationSubagentStatus(status),
		StartedAt: "2026-12-09T00:00:00Z",
		Steps:     []ConversationSubagentStep{},
	}
	if status != "running" {
		sub.EndedAt = &endedAt
	}
	return sub
}

// TestAttachMessageSubagentsRoundTrip: the clamped list lands on
// the assistant row's message_json without disturbing the text.
func TestAttachMessageSubagentsRoundTrip(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	if err := sqlStore.AttachMessageSubagents(ctx, "th1", "m2", []ConversationSubagent{
		producerSubagent("tc-1", "Research", "completed"),
	}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	row, err := sqlStore.MessageRow(ctx, "th1", "m2")
	if err != nil || row == nil {
		t.Fatalf("row = %v err=%v", row, err)
	}
	if !strings.Contains(row.MessageJSON, `"text":"hi there"`) {
		t.Fatalf("original text lost: %s", row.MessageJSON)
	}
	got := SubagentsFromMessageJSON(row.MessageJSON)
	if len(got) != 1 || got[0].ID != "tc-1" || got[0].Status != SubagentStatusCompleted {
		t.Fatalf("round trip = %+v", got)
	}
	// Re-attach over the same key replaces rather than appends.
	if err := sqlStore.AttachMessageSubagents(ctx, "th1", "m2", []ConversationSubagent{
		producerSubagent("tc-2", "Other", "running"),
	}); err != nil {
		t.Fatalf("re-attach: %v", err)
	}
	row, _ = sqlStore.MessageRow(ctx, "th1", "m2")
	got = SubagentsFromMessageJSON(row.MessageJSON)
	if len(got) != 1 || got[0].ID != "tc-2" {
		t.Fatalf("after re-attach = %+v", got)
	}
}

// TestAttachMessageSubagentsNoOps: unknown rows, empty lists and
// over-limit lists behave — no error, key omitted when empty, cap
// at the wire limit when over.
func TestAttachMessageSubagentsNoOps(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	if err := sqlStore.AttachMessageSubagents(ctx, "th1", "missing", []ConversationSubagent{
		producerSubagent("tc-1", "D", "running"),
	}); err != nil {
		t.Fatalf("missing row attach err = %v, want nil", err)
	}
	if err := sqlStore.AttachMessageSubagents(ctx, "th1", "m2", nil); err != nil {
		t.Fatalf("empty attach err = %v", err)
	}
	row, _ := sqlStore.MessageRow(ctx, "th1", "m2")
	if strings.Contains(row.MessageJSON, "subagents") {
		t.Fatalf("empty attach wrote a key: %s", row.MessageJSON)
	}

	many := make([]ConversationSubagent, 0, 30)
	for i := 0; i < 30; i++ {
		many = append(many, producerSubagent(fmt.Sprintf("tc-%d", i), "D", "running"))
	}
	if err := sqlStore.AttachMessageSubagents(ctx, "th1", "m2", many); err != nil {
		t.Fatalf("attach 30: %v", err)
	}
	row, _ = sqlStore.MessageRow(ctx, "th1", "m2")
	if got := SubagentsFromMessageJSON(row.MessageJSON); len(got) != ConversationSubagentLimit {
		t.Fatalf("capped len = %d, want %d", len(got), ConversationSubagentLimit)
	}
}

// TestSubagentsFromMessageJSONRejectsMalformed: absent, invalid and
// non-object payloads read as no subagents (never an error path for
// the projection).
func TestSubagentsFromMessageJSONRejectsMalformed(t *testing.T) {
	for _, raw := range []string{
		"",
		`{"text":"hi"}`,
		`{"subagents":[{"id":"x"}]}`,
		`{"subagents":"nope"}`,
		`not json`,
		`[]`,
	} {
		if got := SubagentsFromMessageJSON(raw); got != nil {
			t.Fatalf("SubagentsFromMessageJSON(%q) = %+v, want nil", raw, got)
		}
	}
}
