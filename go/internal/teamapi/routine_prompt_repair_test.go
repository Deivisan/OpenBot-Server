package teamapi

import (
	"context"
	"encoding/json"
	"testing"
)

func TestRepairLegacyRoutinePrompts(t *testing.T) {
	s, db := sqlStoreFixture(t)
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE TABLE projection_routine_runs (
			run_id TEXT PRIMARY KEY, routine_id TEXT NOT NULL, agent_id TEXT NOT NULL,
			routine_name TEXT NOT NULL, instruction TEXT NOT NULL, scheduled_for TEXT NOT NULL,
			run_kind TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL)`,
	} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	const instruction = "Daily routine instruction for the legacy prompt."
	if _, err := db.Exec(ctx, `INSERT INTO projection_routine_runs
		(run_id, routine_id, agent_id, routine_name, instruction, scheduled_for, run_kind, status, created_at, updated_at, last_event_sequence)
		VALUES ('run-1', 'routine-1', 'a1', 'Daily routine', ?, '2026-12-08T03:00:00.000Z', 'scheduled', 'succeeded',
			'2026-12-08T03:00:01.000Z', '2026-12-08T03:01:00.000Z', 0)`, instruction); err != nil {
		t.Fatal(err)
	}
	legacy, _ := json.Marshal(map[string]any{"text": instruction, "author": "user"})
	if _, err := db.Exec(ctx, `INSERT INTO projection_thread_messages
		(message_id, thread_id, turn_id, author, status, created_at, ordinal, message_json, item_type, last_event_sequence)
		VALUES ('legacy-1', 'th1', 'legacy-1', 'user', 'completed', '2026-12-08T03:00:02.000Z', 4, ?, NULL, 0)`, string(legacy)); err != nil {
		t.Fatal(err)
	}

	repaired, err := s.RepairLegacyRoutinePrompts(ctx)
	if err != nil || repaired != 1 {
		t.Fatalf("repair = %d, %v; want 1", repaired, err)
	}
	rows, err := db.Query(ctx, "SELECT item_type, message_json FROM projection_thread_messages WHERE message_id = 'legacy-1'")
	if err != nil || len(rows) != 1 {
		t.Fatalf("row query: %v", err)
	}
	if got := rowString(rows[0], "item_type"); got != RoutinePromptItemType {
		t.Fatalf("item_type = %q, want routine", got)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(rowString(rows[0], "message_json")), &stored); err != nil {
		t.Fatal(err)
	}
	routine, ok := stored["routine"].(map[string]any)
	if !ok || routine["routineId"] != "routine-1" || routine["runId"] != "run-1" || routine["name"] != "Daily routine" {
		t.Fatalf("routine payload = %+v", stored["routine"])
	}
	if stored["text"] != instruction {
		t.Fatalf("text changed: %v", stored["text"])
	}
	if repaired, err := s.RepairLegacyRoutinePrompts(ctx); err != nil || repaired != 0 {
		t.Fatalf("second repair = %d, %v; want idempotent 0", repaired, err)
	}
}
