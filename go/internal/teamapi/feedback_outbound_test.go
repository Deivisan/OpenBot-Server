package teamapi

import "testing"

// TestFeedbackCardItemTypes pins the card itemType constructors against
// contracts/feedback.ts: feedbackSentItemType/feedbackWithdrawnItemType
// accept a safe integer >= 1 and reject everything else.
func TestFeedbackCardItemTypes(t *testing.T) {
	sent, err := FeedbackSentItemType(42)
	if err != nil || sent != "feedback-sent:42" {
		t.Fatalf("FeedbackSentItemType(42) = %q, %v; want feedback-sent:42", sent, err)
	}
	withdrawn, err := FeedbackWithdrawnItemType(42)
	if err != nil || withdrawn != "feedback-withdrawn:42" {
		t.Fatalf("FeedbackWithdrawnItemType(42) = %q, %v; want feedback-withdrawn:42", withdrawn, err)
	}
	if _, err := FeedbackSentItemType(9007199254740991); err != nil {
		t.Fatalf("max safe integer rejected: %v", err)
	}
	for _, n := range []int64{0, -1, -9007199254740991, 9007199254740992} {
		if _, err := FeedbackSentItemType(n); err == nil {
			t.Fatalf("FeedbackSentItemType(%d) accepted, want error", n)
		}
		if _, err := FeedbackWithdrawnItemType(n); err == nil {
			t.Fatalf("FeedbackWithdrawnItemType(%d) accepted, want error", n)
		}
	}
}

// TestParseFeedbackCardIssue pins the Bun feedbackSentIssue predicate
// (author/system, status/completed, digit tail ^[1-9][0-9]{0,15}$ plus
// safe-integer bound) as adapted to stored rows.
func TestParseFeedbackCardIssue(t *testing.T) {
	issue, ok := ParseFeedbackCardIssue("system", "completed", "feedback-sent:42")
	if !ok || issue.Number != 42 || issue.Withdrawn ||
		issue.URL != "https://github.com/nightly-labs/openbot/issues/42" {
		t.Fatalf("sent parse = %+v, %v; want 42/not-withdrawn/issues URL", issue, ok)
	}
	issue, ok = ParseFeedbackCardIssue("system", "completed", "feedback-withdrawn:7")
	if !ok || issue.Number != 7 || !issue.Withdrawn {
		t.Fatalf("withdrawn parse = %+v, %v; want 7/withdrawn", issue, ok)
	}
	rejected := []struct{ author, status, itemType string }{
		{"assistant", "completed", "feedback-sent:42"},             // not a system card
		{"system", "streaming", "feedback-sent:42"},                // not completed
		{"system", "completed", "feedback-sent:"},                  // empty tail
		{"system", "completed", "feedback-sent:0"},                 // zero is no issue
		{"system", "completed", "feedback-sent:042"},               // leading zero
		{"system", "completed", "feedback-sent:42x"},               // trailing junk
		{"system", "completed", "feedback-sent:12345678901234567"}, // 17 digits
		{"system", "completed", "feedback-sent:9007199254740992"},  // unsafe integer
		{"system", "completed", "other:42"},                        // wrong prefix
		{"system", "completed", ""},
	}
	for _, tc := range rejected {
		if _, ok := ParseFeedbackCardIssue(tc.author, tc.status, tc.itemType); ok {
			t.Fatalf("ParseFeedbackCardIssue(%q, %q, %q) accepted, want reject", tc.author, tc.status, tc.itemType)
		}
	}
}

// TestFeedbackCardIssueFromRow pins the stored-row reader: identity from
// the row columns, itemType/text from the persisted message JSON.
func TestFeedbackCardIssueFromRow(t *testing.T) {
	row := &MessageRow{
		MessageID:   "m1",
		Author:      "system",
		Status:      "completed",
		MessageJSON: `{"id":"m1","author":"system","status":"completed","itemType":"feedback-sent:9","text":"Sent to the OpenBot team: Crash on open"}`,
	}
	issue, text, ok := FeedbackCardIssueFromRow(row)
	if !ok || issue.Number != 9 || issue.Withdrawn ||
		text != "Sent to the OpenBot team: Crash on open" {
		t.Fatalf("from row = %+v, %q, %v; want 9/sent/text", issue, text, ok)
	}
	if _, _, ok := FeedbackCardIssueFromRow(nil); ok {
		t.Fatal("nil row accepted, want reject")
	}
	bad := &MessageRow{MessageID: "m2", Author: "assistant", Status: "completed", MessageJSON: row.MessageJSON}
	if _, _, ok := FeedbackCardIssueFromRow(bad); ok {
		t.Fatal("assistant-authored row accepted, want reject")
	}
	noJSON := &MessageRow{MessageID: "m3", Author: "system", Status: "completed"}
	if _, _, ok := FeedbackCardIssueFromRow(noJSON); ok {
		t.Fatal("row without message JSON accepted, want reject")
	}
}

// TestFeedbackCardTexts pins the en card texts and the prefix strip Bun
// applies when a sent card becomes withdrawn.
func TestFeedbackCardTexts(t *testing.T) {
	if got := FeedbackSentCardText("Crash on open"); got != "Sent to the OpenBot team: Crash on open" {
		t.Fatalf("sent text = %q", got)
	}
	if got := FeedbackCardTitle("Sent to the OpenBot team: Crash on open"); got != "Crash on open" {
		t.Fatalf("title strip = %q", got)
	}
	if got := FeedbackCardTitle("Crash on open"); got != "Crash on open" {
		t.Fatalf("title without prefix = %q, want unchanged", got)
	}
	if got := FeedbackWithdrawnCardText("Sent to the OpenBot team: Crash on open"); got != "Removed from GitHub: Crash on open" {
		t.Fatalf("withdrawn text = %q", got)
	}
}
