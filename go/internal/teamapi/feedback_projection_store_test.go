package teamapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// feedbackProjectionInsertCard seeds one sent card row directly,
// with JSON keys beyond the InsertMessage shape (a nested custom
// key and a reaction) so the rewrite test can prove the rest of the
// document survives untouched.
func feedbackProjectionInsertCard(t *testing.T, db *store.DB, messageID string) {
	t.Helper()
	ctx := context.Background()
	raw := `{"id":"` + messageID + `","turnId":"turn-9","author":"system","status":"completed",` +
		`"itemType":"feedback-sent:42","text":"Sent to the OpenBot team: Crash on open",` +
		`"createdAt":"2026-12-09T10:00:00Z","reactions":[{"emoji":"x"}],"reaction":null,` +
		`"custom":{"keep":true,"n":7}}`
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_thread_messages
		 (message_id, thread_id, turn_id, author, status, created_at, ordinal,
		  message_json, item_type, group_start, group_first, group_id, turn_rank, last_event_sequence)
		 VALUES (?, 'th1', 'turn-9', 'system', 'completed', '2026-12-09T10:00:00Z', 99,
		  ?, 'feedback-sent:42', '2026-12-09T10:00:00Z', 1, 'turn:turn-9', 0, 0)`,
		messageID, raw); err != nil {
		t.Fatalf("seed card: %v", err)
	}
}

// feedbackProjectionReadRaw returns the stored item_type column and
// message_json for one row (item_type is not part of pageColumns, so
// MessageRow alone cannot prove the column was rewritten).
func feedbackProjectionReadRaw(t *testing.T, db *store.DB, threadID, messageID string) (string, string) {
	t.Helper()
	rows, err := db.Query(context.Background(),
		"SELECT COALESCE(item_type, '') AS item_type, COALESCE(message_json, '') AS message_json "+
			"FROM projection_thread_messages WHERE thread_id = ? AND message_id = ? LIMIT 1",
		threadID, messageID)
	if err != nil {
		t.Fatalf("read raw row: %v", err)
	}
	if len(rows) == 0 {
		t.Fatalf("row %s/%s absent, want present", threadID, messageID)
	}
	return rowString(rows[0], "item_type"), rowString(rows[0], "message_json")
}

// TestSQLStoreRewriteFeedbackCard pins the rewrite half: the
// item_type column and the itemType/text JSON keys change, every
// other key survives, the row re-parses as a withdrawn card and
// projects to the exact withdrawn text; a second identical rewrite
// is an idempotent no-op and an absent row is a silent no-op.
func TestSQLStoreRewriteFeedbackCard(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	feedbackProjectionInsertCard(t, db, "card1")

	if err := sqlStore.RewriteFeedbackCard(ctx, "th1", "card1",
		"feedback-withdrawn:42", "Removed from GitHub: Crash on open"); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	itemTypeCol, raw := feedbackProjectionReadRaw(t, db, "th1", "card1")
	if itemTypeCol != "feedback-withdrawn:42" {
		t.Fatalf("item_type column = %q, want feedback-withdrawn:42", itemTypeCol)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("rewritten JSON does not parse: %v (%s)", err, raw)
	}
	if doc["itemType"] != "feedback-withdrawn:42" || doc["text"] != "Removed from GitHub: Crash on open" {
		t.Fatalf("itemType/text = %v/%v, want withdrawn pair", doc["itemType"], doc["text"])
	}
	for key, want := range map[string]any{
		"id": "card1", "turnId": "turn-9", "author": "system",
		"status": "completed", "createdAt": "2026-12-09T10:00:00Z",
	} {
		if doc[key] != want {
			t.Fatalf("preserved key %q = %v, want %v (doc %v)", key, doc[key], want, doc)
		}
	}
	custom, ok := doc["custom"].(map[string]any)
	if !ok || custom["keep"] != true {
		t.Fatalf("custom key damaged: %v", doc["custom"])
	}
	if n, ok := custom["n"].(float64); !ok || n != 7 {
		t.Fatalf("custom.n = %v, want 7", custom["n"])
	}
	reactions, ok := doc["reactions"].([]any)
	if !ok || len(reactions) != 1 {
		t.Fatalf("reactions damaged: %v", doc["reactions"])
	}

	// The rewritten row re-parses as a withdrawn card and projects
	// to the exact withdrawn text (both halves of the lane meet).
	row, err := sqlStore.MessageRow(ctx, "th1", "card1")
	if err != nil || row == nil {
		t.Fatalf("MessageRow: row=%v err=%v", row, err)
	}
	issue, text, isCard := FeedbackCardIssueFromRow(row)
	if !isCard || !issue.Withdrawn || issue.Number != 42 || text != "Removed from GitHub: Crash on open" {
		t.Fatalf("reparsed card = %+v %q %v, want 42/withdrawn/text", issue, text, isCard)
	}
	if projected := projectFeedbackCardRow(*row); projected == nil ||
		projected.Text != "Removed from GitHub: Crash on open" || projected.Author != "system" {
		t.Fatalf("projected rewritten card = %+v, want withdrawn text/system", projected)
	}

	// Idempotent: the same rewrite again succeeds and stores the
	// identical document.
	if err := sqlStore.RewriteFeedbackCard(ctx, "th1", "card1",
		"feedback-withdrawn:42", "Removed from GitHub: Crash on open"); err != nil {
		t.Fatalf("idempotent rewrite: %v", err)
	}
	if itemType2, raw2 := feedbackProjectionReadRaw(t, db, "th1", "card1"); itemType2 != itemTypeCol || raw2 != raw {
		t.Fatalf("second rewrite changed the row: %q %s, want %q %s", itemType2, raw2, itemTypeCol, raw)
	}

	// Absent row (and absent thread): honest no-op, nothing created.
	before, err := sqlStore.ListMessages(ctx, "th1", nil, 50)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if err := sqlStore.RewriteFeedbackCard(ctx, "th1", "nope",
		"feedback-withdrawn:42", "Removed from GitHub: Crash on open"); err != nil {
		t.Fatalf("absent message rewrite: %v, want nil no-op", err)
	}
	if err := sqlStore.RewriteFeedbackCard(ctx, "th-nope", "card1",
		"feedback-withdrawn:42", "Removed from GitHub: Crash on open"); err != nil {
		t.Fatalf("absent thread rewrite: %v, want nil no-op", err)
	}
	if gone, err := sqlStore.MessageRow(ctx, "th1", "nope"); err != nil || gone != nil {
		t.Fatalf("absent rewrite created a row: %v %v", gone, err)
	}
	after, err := sqlStore.ListMessages(ctx, "th1", nil, 50)
	if err != nil {
		t.Fatalf("ListMessages after no-ops: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("message count changed on no-ops: %d -> %d", len(before), len(after))
	}
}

// TestSQLStoreRewriteFeedbackCardValidation: invalid identifiers and
// itemTypes, empty text, a cross-issue rewrite and a non-card target
// are all refused without touching the stored row.
func TestSQLStoreRewriteFeedbackCardValidation(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	feedbackProjectionInsertCard(t, db, "card1")
	_, cardBefore := feedbackProjectionReadRaw(t, db, "th1", "card1")
	_, userBefore := feedbackProjectionReadRaw(t, db, "th1", "m1")

	cases := []struct {
		name            string
		thread, message string
		itemType, text  string
	}{
		{"empty thread", "", "card1", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
		{"thread with space", "tttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttt", "card1", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
		{"empty message", "th1", "", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
		{"message with space", "th1", "mmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmm", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
		{"thought message", "th1", "card1:thought:1", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
		{"zero issue itemType", "th1", "card1", "feedback-sent:0", "Removed from GitHub: Crash on open"},
		{"non-feedback itemType", "th1", "card1", "other:42", "Removed from GitHub: Crash on open"},
		{"empty text", "th1", "card1", "feedback-withdrawn:42", ""},
		{"cross-issue rewrite", "th1", "card1", "feedback-withdrawn:7", "Removed from GitHub: Other"},
		{"non-card target", "th1", "m1", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if err := sqlStore.RewriteFeedbackCard(ctx, tt.thread, tt.message, tt.itemType, tt.text); err == nil {
				t.Fatalf("rewrite %q/%q -> %q accepted, want error", tt.thread, tt.message, tt.itemType)
			}
		})
	}
	if _, raw := feedbackProjectionReadRaw(t, db, "th1", "card1"); raw != cardBefore {
		t.Fatalf("card row changed by refused rewrites:\n got %s\nwant %s", raw, cardBefore)
	}
	if _, raw := feedbackProjectionReadRaw(t, db, "th1", "m1"); raw != userBefore {
		t.Fatalf("user row changed by refused rewrite:\n got %s\nwant %s", raw, userBefore)
	}

	// A nil store refuses instead of panicking.
	var nilStore *SQLStore
	if err := nilStore.RewriteFeedbackCard(ctx, "th1", "card1",
		"feedback-withdrawn:42", "Removed from GitHub: Crash on open"); err == nil {
		t.Fatal("nil store rewrite accepted, want error")
	}
}
