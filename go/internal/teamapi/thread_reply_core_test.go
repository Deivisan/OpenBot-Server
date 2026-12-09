package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Hermetic round-trip for InsertMessageWithAttachmentsAndReplyTo
// (thread_reply_core.go) over the sqlStoreFixture: the reply target
// persists in the message JSON, reads back through the store and
// through the pages.go conversation-page projection (references),
// and an empty target omits the key entirely.

func TestThreadReplyCoreInsertPersistsReplyTo(t *testing.T) {
	s, _ := sqlStoreFixture(t)
	ctx := context.Background()

	atts := []map[string]any{{"id": "att1", "name": "f.txt"}}
	if err := s.InsertMessageWithAttachmentsAndReplyTo(ctx, "th1", "mr1", "tr1", "user", "completed", "", "reply text", atts, "m1"); err != nil {
		t.Fatalf("InsertMessageWithAttachmentsAndReplyTo: %v", err)
	}

	row, err := s.MessageRow(ctx, "th1", "mr1")
	if err != nil || row == nil {
		t.Fatalf("MessageRow(mr1): row=%v err=%v", row, err)
	}
	if row.Author != "user" || row.Ordinal != 4 {
		t.Fatalf("row = author %q ordinal %d, want user/4", row.Author, row.Ordinal)
	}
	var msg map[string]any
	if err := json.Unmarshal([]byte(row.MessageJSON), &msg); err != nil {
		t.Fatalf("message JSON: %v", err)
	}
	if msg["replyToMessageId"] != "m1" || msg["text"] != "reply text" || msg["id"] != "mr1" || msg["turnId"] != "tr1" {
		t.Fatalf("persisted message = %v, want replyToMessageId m1 with the reply text/ids", msg)
	}
	gotAtts, _ := msg["attachments"].([]any)
	if len(gotAtts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}
	if name, _ := gotAtts[0].(map[string]any)["name"].(string); name != "f.txt" {
		t.Fatalf("persisted attachment name = %q, want f.txt (%v)", name, gotAtts[0])
	}
	if rev, _, err := s.ThreadMeta(ctx, "a1", "th1"); err != nil || rev != 4 {
		t.Fatalf("revision = %d (%v), want 4 (3 fixture + 1 insert)", rev, err)
	}

	// Pages projection: around=mr1&limit=1 puts only mr1 on the page
	// (independent of the fixture timestamps vs the insert clock), so
	// its reply target m1 surfaces as a reference (pages.go reads the
	// replyToMessageId key this insert wrote).
	router := NewRouter(s, "test")
	_, body := getConversationPage(t, router, "a1", "around=mr1&limit=1")
	if got := strings.Join(pageIDs(t, body), ","); got != "mr1" {
		t.Fatalf("page messages = %s, want mr1", got)
	}
	ref, ok := body.References["m1"]
	if !ok {
		t.Fatalf("page references = %v, want m1", body.References)
	}
	raw, _ := json.Marshal(ref)
	var decoded struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.ID != "m1" || decoded.Text != "hello" {
		t.Fatalf("reference m1: %s, want id m1 text hello", raw)
	}
}

func TestThreadReplyCoreInsertEmptyReplyOmitsKey(t *testing.T) {
	s, _ := sqlStoreFixture(t)
	ctx := context.Background()

	if err := s.InsertMessageWithAttachmentsAndReplyTo(ctx, "th1", "mr2", "tr2", "user", "completed", "", "plain", nil, ""); err != nil {
		t.Fatalf("InsertMessageWithAttachmentsAndReplyTo empty: %v", err)
	}
	row, err := s.MessageRow(ctx, "th1", "mr2")
	if err != nil || row == nil {
		t.Fatalf("MessageRow(mr2): row=%v err=%v", row, err)
	}
	var msg map[string]any
	if err := json.Unmarshal([]byte(row.MessageJSON), &msg); err != nil {
		t.Fatalf("message JSON: %v", err)
	}
	if _, has := msg["replyToMessageId"]; has {
		t.Fatalf("persisted message = %v, want no replyToMessageId key for an empty target", msg)
	}
	if _, has := msg["attachments"]; has {
		t.Fatalf("persisted message = %v, want no attachments key, same as InsertMessageWithAttachments", msg)
	}
	if msg["text"] != "plain" {
		t.Fatalf("persisted text = %v, want plain", msg["text"])
	}
}
