package teamapi

import (
	"context"
	"encoding/json"
	"time"
)

// Legacy routine prompt repair (2026-12-12).
//
// Before commit `da84413` (routine prompt stamping) the routine executor
// persisted the routine instruction as a plain user message: no itemType,
// no `routine` payload. The app then rendered the whole instruction as a
// user bubble in the main chat ("routine prompts appearing in the main
// chat"). New runs are stamped at insert time (InsertRoutinePromptMessage);
// this repair fixes the rows the old binary already wrote.
//
// Matching is conservative: a user row with no itemType and no routine
// payload, in a thread owned by the run's agent, whose text is exactly the
// run's instruction, created within ten minutes of the run. The update is
// additive (itemType "routine" + the routine payload) and idempotent; the
// message text and every other field stay untouched.

// RepairLegacyRoutinePrompts stamps legacy plain routine prompts and
// returns how many rows were repaired. Missing routine tables (a fresh
// database) repair nothing.
func (s *SQLStore) RepairLegacyRoutinePrompts(ctx context.Context) (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT routine_id, run_id, agent_id, routine_name, instruction, scheduled_for, created_at, updated_at
		FROM projection_routine_runs
		WHERE status IN ('succeeded', 'failed', 'interrupted', 'running', 'needs-attention', 'cancelled')
		ORDER BY created_at ASC`)
	if err != nil {
		if isNoSuchTable(err) {
			return 0, nil
		}
		return 0, err
	}
	repaired := 0
	for _, run := range rows {
		routineID := rowString(run, "routine_id")
		runID := rowString(run, "run_id")
		agentID := rowString(run, "agent_id")
		instruction := rowString(run, "instruction")
		if routineID == "" || runID == "" || agentID == "" || instruction == "" {
			continue
		}
		ref, ok := ValidRoutinePromptRef(routineID, runID, rowString(run, "routine_name"), rowString(run, "scheduled_for"))
		if !ok {
			continue
		}
		created, err := time.Parse(time.RFC3339, rowString(run, "created_at"))
		if err != nil {
			created, err = time.Parse("2006-01-02T15:04:05.000Z", rowString(run, "created_at"))
		}
		if err != nil {
			continue
		}
		from := created.Add(-10 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
		to := created.Add(10 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
		candidates, err := s.db.Query(ctx, `
			SELECT m.thread_id, m.message_id, m.message_json
			FROM projection_thread_messages m
			JOIN projection_threads t ON t.thread_id = m.thread_id
			WHERE t.agent_id = ? AND m.author = 'user'
			  AND COALESCE(m.item_type, '') = ''
			  AND json_extract(m.message_json, '$.routine') IS NULL
			  AND json_extract(m.message_json, '$.text') = ?
			  AND m.created_at >= ? AND m.created_at <= ?
			LIMIT 5`, agentID, instruction, from, to)
		if err != nil {
			if isNoSuchTable(err) {
				return repaired, nil
			}
			return repaired, err
		}
		for _, candidate := range candidates {
			threadID := rowString(candidate, "thread_id")
			messageID := rowString(candidate, "message_id")
			var message map[string]any
			if err := json.Unmarshal([]byte(rowString(candidate, "message_json")), &message); err != nil {
				continue
			}
			message["itemType"] = RoutinePromptItemType
			message["routine"] = map[string]any{
				"routineId": ref.RoutineID, "runId": ref.RunID,
				"name": ref.Name, "scheduledFor": ref.ScheduledFor,
			}
			encoded, err := json.Marshal(message)
			if err != nil {
				continue
			}
			if _, err := s.db.Exec(ctx,
				"UPDATE projection_thread_messages SET item_type = ?, message_json = ? WHERE thread_id = ? AND message_id = ?",
				RoutinePromptItemType, string(encoded), threadID, messageID); err != nil {
				return repaired, err
			}
			repaired++
		}
	}
	return repaired, nil
}
