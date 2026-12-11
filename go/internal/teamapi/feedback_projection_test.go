package teamapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// feedbackProjectionRow builds a stored row in the InsertMessage JSON
// shape (id/turnId/author/text/createdAt/status/itemType).
func feedbackProjectionRow(t *testing.T, messageID, author, status, itemType, text, createdAt, turnID string) MessageRow {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": messageID, "turnId": turnID, "author": author, "text": text,
		"createdAt": createdAt, "status": status, "itemType": itemType,
		"reactions": []any{}, "reaction": nil,
	})
	if err != nil {
		t.Fatalf("marshal row: %v", err)
	}
	return MessageRow{
		MessageID: messageID, TurnID: turnID, Author: author, Status: status,
		CreatedAt: createdAt, MessageJSON: string(raw),
	}
}

// TestProjectFeedbackCardRow pins the display half: a stored sent or
// withdrawn card projects to a visible system ConversationMessage
// carrying the exact card text, and the raw issue identity never
// reaches the wire shape (no itemType, no issue URL).
func TestProjectFeedbackCardRow(t *testing.T) {
	tests := []struct {
		name        string
		row         MessageRow
		wantText    string
		wantCreated string
		wantTurnID  string // "" means the wire turnId must be absent
	}{
		{
			name: "sent card",
			row: feedbackProjectionRow(t, "card1", "system", "completed",
				"feedback-sent:42", "Sent to the OpenBot team: Crash on open",
				"2026-12-09T10:00:00Z", "turn1"),
			wantText:    "Sent to the OpenBot team: Crash on open",
			wantCreated: "2026-12-09T10:00:00Z",
			wantTurnID:  "turn1",
		},
		{
			name: "withdrawn card",
			row: feedbackProjectionRow(t, "card2", "system", "completed",
				"feedback-withdrawn:7", "Removed from GitHub: Crash on open",
				"2026-12-09T10:05:00Z", ""),
			wantText:    "Removed from GitHub: Crash on open",
			wantCreated: "2026-12-09T10:05:00Z",
		},
		{
			name: "sent card without createdAt falls back to epoch",
			row: feedbackProjectionRow(t, "card3", "system", "completed",
				"feedback-sent:9", "Sent to the OpenBot team: ",
				"", "tttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttttt"),
			wantText:    "Sent to the OpenBot team: ",
			wantCreated: "1970-01-01T00:00:00Z",
			// turnID "bad turn" is not a valid identifier: absent.
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := projectFeedbackCardRow(tt.row)
			if got == nil {
				t.Fatalf("projectFeedbackCardRow(%+v) = nil, want card", tt.row)
			}
			if got.ID != tt.row.MessageID || got.Text != tt.wantText ||
				got.Author != "system" || got.Status != "completed" ||
				got.CreatedAt != tt.wantCreated {
				t.Fatalf("projected = %+v, want id=%q text=%q author=system status=completed createdAt=%q",
					got, tt.row.MessageID, tt.wantText, tt.wantCreated)
			}
			if tt.wantTurnID == "" {
				if got.TurnID != nil {
					t.Fatalf("turnId = %q, want absent", *got.TurnID)
				}
			} else if got.TurnID == nil || *got.TurnID != tt.wantTurnID {
				t.Fatalf("turnId = %v, want %q", got.TurnID, tt.wantTurnID)
			}
			if len(got.Subagents) != 0 {
				t.Fatalf("subagents = %v, want none for a card", got.Subagents)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal projected: %v", err)
			}
			for _, leaked := range []string{"itemType", "feedback-sent", "feedback-withdrawn", "github.com", `"url"`} {
				if strings.Contains(string(raw), leaked) {
					t.Fatalf("wire shape %s leaks %q", raw, leaked)
				}
			}
		})
	}
}

// TestProjectFeedbackCardRowIgnoresNonFeedback: every row that is not
// a system/completed feedback card stays invisible through the helper
// (the coordinator's system branch must not widen visibility beyond
// cards).
func TestProjectFeedbackCardRowIgnoresNonFeedback(t *testing.T) {
	card := func(messageID, author, status, itemType, text string) MessageRow {
		return feedbackProjectionRow(t, messageID, author, status, itemType, text,
			"2026-12-09T10:00:00Z", "turn1")
	}
	tests := []struct {
		name string
		row  MessageRow
	}{
		{"system non-feedback itemType", card("c1", "system", "completed", "commentary", "note")},
		{"user author with feedback itemType", card("c2", "user", "completed", "feedback-sent:42", "Sent to the OpenBot team: x")},
		{"assistant author with feedback itemType", card("c3", "assistant", "completed", "feedback-sent:42", "Sent to the OpenBot team: x")},
		{"system streaming feedback", card("c4", "system", "streaming", "feedback-sent:42", "Sent to the OpenBot team: x")},
		{"system failed feedback", card("c5", "system", "failed", "feedback-withdrawn:42", "Removed from GitHub: x")},
		{"zero issue", card("c6", "system", "completed", "feedback-sent:0", "Sent to the OpenBot team: x")},
		{"leading zero issue", card("c7", "system", "completed", "feedback-sent:042", "Sent to the OpenBot team: x")},
		{"empty tail", card("c8", "system", "completed", "feedback-withdrawn:", "Removed from GitHub: x")},
		{"empty card text", card("c9", "system", "completed", "feedback-sent:42", "")},
		{"thought row", card("turn1:thought:0", "system", "completed", "feedback-sent:42", "Sent to the OpenBot team: x")},
		{"empty message id", card("", "system", "completed", "feedback-sent:42", "Sent to the OpenBot team: x")},
		{"broken JSON", MessageRow{MessageID: "c10", Author: "system", Status: "completed", MessageJSON: "{oops"}},
		{"missing JSON", MessageRow{MessageID: "c11", Author: "system", Status: "completed"}},
		{"welcome marker", card("c12", "system", "completed", AgentWelcomeItemType, "welcome")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := projectFeedbackCardRow(tt.row); got != nil {
				t.Fatalf("projectFeedbackCardRow(%+v) = %+v, want nil", tt.row, got)
			}
		})
	}
}
