package teamapi

import (
	"context"
	"strings"
	"testing"
)

// Routine-prompt stamping tests (routine leak fix): scheduled routine
// turns persist the instruction with itemType "routine" plus the
// routine identity payload (Bun drain-scheduler parity), so the app
// renders a compact marker row and skips the user bubble in the main
// chat. Invalid stored payloads drop the key (plain-bubble fallback),
// never the message.

func TestValidRoutinePromptRef(t *testing.T) {
	ref, ok := ValidRoutinePromptRef("routine-1", "run-1", "Daily sync", "2026-12-11T10:00:00.000Z")
	if !ok || ref.RoutineID != "routine-1" || ref.RunID != "run-1" || ref.Name != "Daily sync" {
		t.Fatalf("valid ref rejected: %+v %v", ref, ok)
	}
	for _, tc := range [][4]string{
		{"", "run-1", "n", "s"},
		{"routine-1", "", "n", "s"},
		{strings.Repeat("r", 200), "run-1", "n", "s"},
		{"routine-1", strings.Repeat("r", 200), "n", "s"},
	} {
		if _, ok := ValidRoutinePromptRef(tc[0], tc[1], tc[2], tc[3]); ok {
			t.Fatalf("invalid ids accepted: %q", tc)
		}
	}
	// Contract isIdentifier has no charset rule: spaces pass.
	if _, ok := ValidRoutinePromptRef("a b", "run-1", "n", "s"); !ok {
		t.Fatal("spaced id rejected, want accept (contract parity)")
	}
	longName := strings.Repeat("n", 200)
	longWhen := strings.Repeat("2", 300)
	ref, ok = ValidRoutinePromptRef("r1", "run1", longName, longWhen)
	if !ok {
		t.Fatal("long name/when rejected, want truncation")
	}
	if utf16Len(ref.Name) != RoutinePromptNameLimit || utf16Len(ref.ScheduledFor) != RoutinePromptScheduledForLimit {
		t.Fatalf("not truncated to bounds: %d %d", utf16Len(ref.Name), utf16Len(ref.ScheduledFor))
	}
}

func TestRoutinePayloadProjection(t *testing.T) {
	row := projectionRow(`{"id":"m1","author":"user","text":"Run the daily sync","status":"completed","itemType":"routine","routine":{"routineId":"routine-1","runId":"run-9","name":"Daily sync","scheduledFor":"2026-12-11T10:00:00.000Z"}}`)
	message := projectMessageRow(row)
	if message == nil {
		t.Fatal("routine prompt row dropped, want projected message")
	}
	if message.ItemType != RoutinePromptItemType {
		t.Fatalf("ItemType = %q, want routine", message.ItemType)
	}
	if message.Routine == nil || message.Routine.RoutineID != "routine-1" || message.Routine.RunID != "run-9" ||
		message.Routine.Name != "Daily sync" || message.Routine.ScheduledFor != "2026-12-11T10:00:00.000Z" {
		t.Fatalf("Routine = %+v, want the stashed identity", message.Routine)
	}
	wire := projectionWire(t, message)
	routine, ok := wire["routine"].(map[string]any)
	if !ok || routine["routineId"] != "routine-1" || routine["runId"] != "run-9" ||
		routine["name"] != "Daily sync" || routine["scheduledFor"] != "2026-12-11T10:00:00.000Z" {
		t.Fatalf("wire routine = %v, want the four-key payload", wire["routine"])
	}
	if wire["itemType"] != "routine" {
		t.Fatalf("wire itemType = %v, want routine", wire["itemType"])
	}

	// Invalid payloads fall back to the plain bubble: key omitted,
	// message kept.
	for _, payload := range []string{
		`{"routineId":"","runId":"run-9","name":"n","scheduledFor":"s"}`,
		`{"routineId":"r1","runId":"","name":"n","scheduledFor":"s"}`,
		`{"routineId":"` + strings.Repeat("r", 200) + `","runId":"run-9","name":"n","scheduledFor":"s"}`,
		`{"routineId":"r1","runId":"run-9","name":"` + strings.Repeat("n", 200) + `","scheduledFor":"s"}`,
		`{"routineId":"r1","runId":"run-9","name":"n","scheduledFor":"` + strings.Repeat("2", 300) + `"}`,
		`"not-an-object"`,
	} {
		row := projectionRow(`{"id":"m1","author":"user","text":"hi","status":"completed","itemType":"routine","routine":` + payload + `}`)
		message := projectMessageRow(row)
		if message == nil {
			t.Fatalf("message with invalid routine %s dropped, want fallback", payload)
		}
		if message.Routine != nil {
			t.Fatalf("Routine = %+v for %s, want nil", message.Routine, payload)
		}
		if _, ok := projectionWire(t, message)["routine"]; ok {
			t.Fatalf("wire carries routine for %s, want key omitted", payload)
		}
	}

	// No payload at all: unchanged plain user message.
	message = projectMessageRow(projectionRow(`{"id":"m1","author":"user","text":"hi","status":"completed"}`))
	if message == nil || message.Routine != nil {
		t.Fatalf("plain message = %+v, want no routine key", message)
	}
	if _, ok := projectionWire(t, message)["routine"]; ok {
		t.Fatal("plain message wire carries routine, want absent")
	}
}

func TestInsertRoutinePromptMessageRoundTrip(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	ref, ok := ValidRoutinePromptRef("routine-7", "run-42", "Daily sync", "2026-12-11T10:00:00.000Z")
	if !ok {
		t.Fatal("fixture ref invalid")
	}
	if err := sqlStore.InsertRoutinePromptMessage(ctx, "th1", "turn9", "turn9", "Run the daily sync", ref); err != nil {
		t.Fatalf("InsertRoutinePromptMessage: %v", err)
	}
	row, err := sqlStore.MessageRow(ctx, "th1", "turn9")
	if err != nil || row == nil {
		t.Fatalf("MessageRow: %v %v", row, err)
	}
	if row.Author != "user" {
		t.Fatalf("author = %s, want user", row.Author)
	}
	rows, err := db.Query(ctx,
		"SELECT item_type FROM projection_thread_messages WHERE thread_id = 'th1' AND message_id = 'turn9'")
	if err != nil || len(rows) != 1 || rowString(rows[0], "item_type") != RoutinePromptItemType {
		t.Fatalf("item_type rows=%v err=%v, want routine", rows, err)
	}
	message := projectMessageRow(*row)
	if message == nil || message.Routine == nil || message.Routine.RoutineID != "routine-7" || message.Routine.RunID != "run-42" {
		t.Fatalf("round-tripped prompt = %+v, want routine identity", message)
	}

	// Invalid ref: rejected, never persisted.
	bad := RoutinePromptRef{RoutineID: "", RunID: "run-1"}
	if err := sqlStore.InsertRoutinePromptMessage(ctx, "th1", "bad", "bad", "x", bad); err == nil {
		t.Fatal("invalid ref accepted, want error")
	}
}
