package teamapi

import "testing"

// Hermetic tests for the markers_apply conversation.go fallback
// (lane markers_apply): projectMessageRow's "system" branch must
// keep feedback cards first and otherwise fall back to
// MarkersWireProjectRow, so routine-event / routine-run-event
// marker rows (written post-commit by the routines stamps)
// become visible chat messages, while any other system row
// stays hidden. Rows are built with the existing
// feedbackProjectionRow helper (stored InsertMessage JSON shape).

func TestMarkersApplyProjectMessageRowSystemFallback(t *testing.T) {
	tests := []struct {
		name       string
		row        MessageRow
		wantNil    bool
		wantText   string
		wantItem   string
		wantStatus string
	}{
		{
			name: "routine-event marker falls back",
			row: feedbackProjectionRow(t, "m1", "system", "completed",
				"routine-event:created:r-1", "Nightly", "2026-12-09T10:00:00Z", ""),
			wantText:   "Nightly",
			wantItem:   "routine-event:created:r-1",
			wantStatus: "completed",
		},
		{
			name: "routine-run-event marker falls back",
			row: feedbackProjectionRow(t, "m2", "system", "completed",
				"routine-run-event:succeeded:r-1:run-9", "Nightly", "2026-12-09T10:00:00Z", ""),
			wantText:   "Nightly",
			wantItem:   "routine-run-event:succeeded:r-1:run-9",
			wantStatus: "completed",
		},
		{
			name: "feedback card still wins first",
			row: feedbackProjectionRow(t, "card1", "system", "completed",
				"feedback-sent:42", "Sent to the OpenBot team: Crash on open",
				"2026-12-09T10:00:00Z", ""),
			wantText:   "Sent to the OpenBot team: Crash on open",
			wantItem:   "", // feedback projection never exposes an itemType
			wantStatus: "completed",
		},
		{
			name:    "plain system row stays hidden",
			row:     feedbackProjectionRow(t, "m3", "system", "completed", "something-else", "hello", "2026-12-09T10:00:00Z", ""),
			wantNil: true,
		},
		{
			name:    "invalid marker action stays hidden",
			row:     feedbackProjectionRow(t, "m4", "system", "completed", "routine-event:paused:r-1", "Nightly", "2026-12-09T10:00:00Z", ""),
			wantNil: true,
		},
		{
			name:    "streaming marker stays hidden",
			row:     feedbackProjectionRow(t, "m5", "system", "streaming", "routine-event:created:r-1", "Nightly", "2026-12-09T10:00:00Z", ""),
			wantNil: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := projectMessageRow(tt.row)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("projectMessageRow(%+v) = %+v, want nil", tt.row, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("projectMessageRow(%+v) = nil, want visible message", tt.row)
			}
			if got.Text != tt.wantText || got.ItemType != tt.wantItem ||
				got.Status != tt.wantStatus || got.Author != "system" {
				t.Fatalf("projected = %+v, want text %q itemType %q status %q author system",
					got, tt.wantText, tt.wantItem, tt.wantStatus)
			}
		})
	}
}
