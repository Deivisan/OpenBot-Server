package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Hermetic tests for the markers_final sink and projection
// (markers_final_sink.go): temp-dir SQLStore via sqlStoreFixture
// (agent a1 on thread th1), zero network.

func markersFinalRoutineMsg(action string, routine routines.Routine) routines.MarkerMessage {
	tmsg, ok := routines.RoutineMarkerMessage(action, routine)
	if !ok {
		panic("test fixture: marker builder rejected")
	}
	return tmsg
}

func TestMarkersFinalSinkAppendsAndProjects(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	sink := NewMarkersFinalSink(sqlStore)
	if sink == nil {
		t.Fatalf("NewMarkersFinalSink(non-nil store) = nil, want a sink")
	}

	msg := markersFinalRoutineMsg("created", routines.Routine{ID: "r-1", Name: "Nightly"})
	if err := sink.AppendMarker(ctx, "a1", msg); err != nil {
		t.Fatalf("AppendMarker: %v", err)
	}

	allRows, err := sqlStore.ListMessages(ctx, "th1", nil, 50)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var rows []MessageRow
	for _, candidate := range allRows {
		if strings.Contains(candidate.MessageJSON, "routine-event:created:r-1") {
			rows = append(rows, candidate)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("stored marker rows = %d, want 1 (all rows %d)", len(rows), len(allRows))
	}
	row := rows[0]
	if row.Author != "system" || row.Status != "completed" {
		t.Fatalf("row envelope = %q/%q, want system/completed", row.Author, row.Status)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(row.MessageJSON), &doc); err != nil {
		t.Fatalf("stored JSON does not parse: %v", err)
	}
	if doc["itemType"] != "routine-event:created:r-1" || doc["text"] != "Nightly" {
		t.Fatalf("stored doc itemType/text = %v/%v, want routine-event:created:r-1 / Nightly", doc["itemType"], doc["text"])
	}
	if doc["author"] != "system" || doc["status"] != "completed" {
		t.Fatalf("stored doc author/status = %v/%v, want system/completed", doc["author"], doc["status"])
	}

	projected := markersFinalProjectRow(row)
	if projected == nil {
		t.Fatalf("markersFinalProjectRow(stored marker) = nil, want a projection")
	}
	if projected.ItemType != "routine-event:created:r-1" || projected.Text != "Nightly" ||
		projected.Author != "system" || projected.Status != "completed" || projected.ID != row.MessageID {
		t.Fatalf("projected = %+v, want the created marker on row %q", projected, row.MessageID)
	}
}

func TestMarkersFinalSinkRefusals(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	sink := NewMarkersFinalSink(sqlStore)
	good := markersFinalRoutineMsg("created", routines.Routine{ID: "r-1", Name: "Nightly"})

	tests := []struct {
		name    string
		agentID string
		msg     routines.MarkerMessage
	}{
		{name: "empty agent", agentID: "", msg: good},
		{name: "unknown agent", agentID: "ghost", msg: good},
		{name: "hosted-site family refused", agentID: "a1", msg: routines.MarkerMessage{
			Author: "system", Source: "system", Status: "completed",
			ItemType: "hosted-site-event:publish:running:op-1", Text: "{}",
		}},
		{name: "setting-link family refused", agentID: "a1", msg: routines.MarkerMessage{
			Author: "system", Source: "system", Status: "completed",
			ItemType: "setting-link:agent.model", Text: "Showed a setting: Model.",
		}},
		{name: "non-system envelope refused", agentID: "a1", msg: routines.MarkerMessage{
			Author: "assistant", Source: "system", Status: "completed",
			ItemType: "routine-event:created:r-1", Text: "Nightly",
		}},
		{name: "streaming envelope refused", agentID: "a1", msg: routines.MarkerMessage{
			Author: "system", Source: "system", Status: "streaming",
			ItemType: "routine-event:created:r-1", Text: "Nightly",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := sink.AppendMarker(ctx, tt.agentID, tt.msg); err == nil {
				t.Fatalf("AppendMarker(%q, %+v) = nil, want an error", tt.agentID, tt.msg)
			}
		})
	}

	// Nothing was persisted by any refusal (the fixture seeds its
	// own rows, so count only marker-family rows).
	rows, err := db.Query(ctx,
		"SELECT COUNT(*) AS n FROM projection_thread_messages WHERE thread_id = 'th1' AND (item_type LIKE 'routine%' OR item_type LIKE 'hosted-site%' OR item_type LIKE 'setting-link%')")
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	if len(rows) != 1 || rowInt(rows[0], "n") != 0 {
		t.Fatalf("stored marker rows after refusals = %d, want 0", len(rows))
	}
}

func TestMarkersFinalSinkSkipsAgentWithoutThread(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		 VALUES ('a2', '', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a2"}', 2)`); err != nil {
		t.Fatalf("seed threadless agent: %v", err)
	}
	sink := NewMarkersFinalSink(sqlStore)
	msg := markersFinalRoutineMsg("deleted", routines.Routine{ID: "r-2", Name: "Gone"})
	if err := sink.AppendMarker(ctx, "a2", msg); err != nil {
		t.Fatalf("AppendMarker(threadless agent) = %v, want nil (documented skip)", err)
	}
	rows, err := db.Query(ctx,
		"SELECT COUNT(*) AS n FROM projection_thread_messages WHERE item_type LIKE 'routine%'")
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	if len(rows) != 1 || rowInt(rows[0], "n") != 0 {
		t.Fatalf("stored marker rows = %d, want 0 (skip writes nothing)", len(rows))
	}
}

func TestMarkersFinalSinkNilStore(t *testing.T) {
	t.Parallel()
	if sink := NewMarkersFinalSink(nil); sink != nil {
		t.Fatalf("NewMarkersFinalSink(nil) = %v, want nil (no producer)", sink)
	}
	var sink *MarkersFinalSink
	msg := markersFinalRoutineMsg("created", routines.Routine{ID: "r-1", Name: "Nightly"})
	if err := sink.AppendMarker(context.Background(), "a1", msg); err == nil {
		t.Fatalf("nil sink AppendMarker = nil, want an error")
	}
}

func TestMarkersFinalProjectRow(t *testing.T) {
	tests := []struct {
		name    string
		row     MessageRow
		wantNil bool
		want    string // itemType, when projecting
	}{
		{
			name: "routine created",
			row:  feedbackProjectionRow(t, "m1", "system", "completed", "routine-event:created:r-1", "Nightly", "2026-12-09T10:00:00Z", ""),
			want: "routine-event:created:r-1",
		},
		{
			name: "routine deleted",
			row:  feedbackProjectionRow(t, "m2", "system", "completed", "routine-event:deleted:r-1", "Nightly", "2026-12-09T10:00:00Z", ""),
			want: "routine-event:deleted:r-1",
		},
		{
			name: "run succeeded",
			row:  feedbackProjectionRow(t, "m3", "system", "completed", "routine-run-event:succeeded:r-1:run-9", "Nightly", "2026-12-09T10:00:00Z", ""),
			want: "routine-run-event:succeeded:r-1:run-9",
		},
		{name: "run queued never stamps", row: feedbackProjectionRow(t, "m4", "system", "completed", "routine-run-event:queued:r-1:run-9", "Nightly", "", ""), wantNil: true},
		{name: "unknown action", row: feedbackProjectionRow(t, "m5", "system", "completed", "routine-event:paused:r-1", "Nightly", "", ""), wantNil: true},
		{name: "empty text", row: feedbackProjectionRow(t, "m6", "system", "completed", "routine-event:created:r-1", "   ", "", ""), wantNil: true},
		{name: "name over 80 utf16 units", row: feedbackProjectionRow(t, "m7", "system", "completed", "routine-event:created:r-1", strings.Repeat("a", 81), "", ""), wantNil: true},
		{name: "setting-link stays hidden (no producer)", row: feedbackProjectionRow(t, "m8", "system", "completed", "setting-link:agent.model", "Showed a setting: Model.", "", ""), wantNil: true},
		{name: "hosted-site stays hidden (no producer)", row: feedbackProjectionRow(t, "m9", "system", "completed", "hosted-site-event:publish:running:op-1", "{}", "", ""), wantNil: true},
		{name: "feedback card is not a routine marker", row: feedbackProjectionRow(t, "m10", "system", "completed", "feedback-sent:42", "Sent to the OpenBot team: X", "", ""), wantNil: true},
		{name: "non-system author", row: feedbackProjectionRow(t, "m11", "assistant", "completed", "routine-event:created:r-1", "Nightly", "", ""), wantNil: true},
		{name: "streaming status", row: feedbackProjectionRow(t, "m12", "system", "streaming", "routine-event:created:r-1", "Nightly", "", ""), wantNil: true},
		{name: "empty id", row: feedbackProjectionRow(t, "", "system", "completed", "routine-event:created:r-1", "Nightly", "", ""), wantNil: true},
		{name: "thought row", row: feedbackProjectionRow(t, "m13:thought:1", "system", "completed", "routine-event:created:r-1", "Nightly", "", ""), wantNil: true},
		{name: "garbage json", row: MessageRow{MessageID: "m14", Author: "system", Status: "completed", MessageJSON: "{no"}, wantNil: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := markersFinalProjectRow(tt.row)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("markersFinalProjectRow = %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("markersFinalProjectRow = nil, want itemType %q", tt.want)
			}
			if got.ItemType != tt.want || got.Author != "system" || got.Status != "completed" {
				t.Fatalf("projected = %+v, want itemType %q system/completed", got, tt.want)
			}
		})
	}
}
