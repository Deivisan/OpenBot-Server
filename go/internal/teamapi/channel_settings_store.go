package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Channel settings persistence: the per-channel memories and routines
// behind /v1/channels/memories* and /v1/channels/routines* (the
// CHANNEL_ROUTES settings family in channels-v1.ts), deferred by the
// channels lane to this file. Methods live on ChannelStore (the same
// *ChannelStore WithChannels received), not in a new store type, so
// the coordinator wires one attach line.
//
// The tables mirror Bun migration 0019-channel-settings
// (CHANNEL_SETTINGS_SCHEMA_SQL) column for column, plus the routine
// policy / run columns later migrations append (0027 limit_policy,
// 0033 missed_policy + missed_count/missed_until, 0035 run_source):
// a Bun-written database carries every column already, and
// EnsureChannelSettingsSchema adds any missing one to a database
// that stopped at 0019, exactly like the migrations themselves
// (PRAGMA table_info + ALTER TABLE ... ADD COLUMN). A fresh Go
// database is created at the latest shape directly.
//
// Semantics mirror the Bun producers the route calls, sharing the
// agent-side Go implementations where the shapes allow:
//   - Memories: the generic MemoryStore (memory-store.ts) over
//     projection_channel_memories with channel limit 32
//     (INPUT_LIMITS.channelMemories): trimmed text of at most 500
//     UTF-16 units (validateAgentMemoryText, shared with the agent
//     lane), normalized_text is the trimmed text (Bun
//     normalizeMemoryText is the identity), saving an existing text
//     returns that fact, updating onto another fact deletes this
//     one, manual saves carry origin "manual" and clear the source
//     turn, and updated_at never goes backwards (the shared
//     agentMemoryNextUpdatedAt rule).
//   - Routines: the shared RoutineStore (routine-store.ts) over the
//     channel tables: trimmed name/instruction, policies defaulting
//     limit=wait / missed=skip (a `once` schedule forces wait and
//     defaults missed=run-once), a 64-routine cap per channel
//     (INPUT_LIMITS.agentRoutines, the channel tables' limit), the
//     next occurrence computed with the routines package's
//     NextOccurrence (the same producer the agent recurring store
//     uses), a schedule change replacing the trigger row (Bun
//     deletes and re-inserts it, new trigger id), and reactivation
//     recomputing next_run_at. Rows without a schedule trigger
//     (webhook-only routines) are invisible here, mirroring Bun
//     getRoutine/listRoutines (#hasSchedule).
//
// last_event_sequence is written 0: neither the channel memories nor
// the channel routines wire surfaces read it, and this host has no
// orchestration event log to number (the agent-memories divergence).

// ChannelMemoryLimitCount is INPUT_LIMITS.channelMemories: one
// channel holds at most this many memories.
const ChannelMemoryLimitCount = 32

// ChannelRoutineLimitCount is INPUT_LIMITS.agentRoutines, the limit
// the channel routine tables carry (routine-tables.ts): one channel
// holds at most this many routines.
const ChannelRoutineLimitCount = 64

// ErrChannelRoutineNotFound marks an unknown (or triggerless, or
// unreleased-schedule) channel routine id. Handlers map it to 404
// `not_found`.
var ErrChannelRoutineNotFound = &Error{Code: "not_found", Message: "routine not found", Status: 404}

// channelMemoryLimitError is the Bun channel memory limit failure
// (error.backend.channelMemoryLimit) so handlers can tell it apart
// from other save errors.
type channelMemoryLimitError struct{ limit int }

func (e *channelMemoryLimitError) Error() string {
	return fmt.Sprintf("A channel can have up to %d memories.", e.limit)
}

// ChannelMemory is one row of projection_channel_memories plus its
// owner (the channels-v1 `memory` decoder fields).
type ChannelMemory struct {
	ID           string  `json:"id"`
	ChannelID    string  `json:"channelId"`
	Text         string  `json:"text"`
	Origin       string  `json:"origin"` // "automatic" | "manual"
	SourceTurnID *string `json:"sourceTurnId"`
	CreatedAt    string  `json:"createdAt"`
	UpdatedAt    string  `json:"updatedAt"`
}

// ChannelRoutineTrigger is the `trigger` object of a channel
// routine (the channels-v1 `trigger` decoder fields).
type ChannelRoutineTrigger struct {
	ID        string         `json:"id"`
	RoutineID string         `json:"routineId"`
	Schedule  map[string]any `json:"schedule"`
	NextRunAt string         `json:"nextRunAt"`
	CreatedAt string         `json:"createdAt"`
	UpdatedAt string         `json:"updatedAt"`
}

// ChannelRoutine is one channel routine in wire shape (Bun
// ChannelRoutine: RoutineFields plus channelId, no runIn/checkScript
// — the channel tables have neither column).
type ChannelRoutine struct {
	ID           string                `json:"id"`
	ChannelID    string                `json:"channelId"`
	Name         string                `json:"name"`
	Instruction  string                `json:"instruction"`
	Active       bool                  `json:"active"`
	Timezone     string                `json:"timezone"`
	Trigger      ChannelRoutineTrigger `json:"trigger"`
	LimitPolicy  string                `json:"limitPolicy"`
	MissedPolicy string                `json:"missedPolicy"`
	CreatedAt    string                `json:"createdAt"`
	UpdatedAt    string                `json:"updatedAt"`
}

// ChannelRoutineRun is one stored channel routine run in wire shape
// (the channels-v1 `routineRun` decoder fields; the routing handle
// column surfaces as requestMessageId, as in Bun toChannelRun).
type ChannelRoutineRun struct {
	ID               string  `json:"id"`
	ChannelID        string  `json:"channelId"`
	RoutineID        string  `json:"routineId"`
	TriggerID        *string `json:"triggerId"`
	Kind             string  `json:"kind"`
	ScheduledFor     string  `json:"scheduledFor"`
	RoutineName      string  `json:"routineName"`
	Instruction      string  `json:"instruction"`
	RequestMessageID *string `json:"requestMessageId"`
	Status           string  `json:"status"`
	Error            *string `json:"error"`
	CreatedAt        string  `json:"createdAt"`
	UpdatedAt        string  `json:"updatedAt"`
}

// ChannelRoutineInput is the create/update body of a channel
// routine. Pointer fields mean "supplied": a nil field keeps the
// stored value on update (and is required on create, except the
// policies, which default). Timezone is create-only — the Bun
// update input has no timezone field and the stored one always
// wins. Schedule is the raw schedule JSON; nil keeps the stored
// schedule on update.
type ChannelRoutineInput struct {
	Name         *string
	Instruction  *string
	Active       *bool
	Timezone     *string
	Schedule     json.RawMessage
	LimitPolicy  *string
	MissedPolicy *string
}

// channelSettingsSchema mirrors Bun migration 0019
// (CHANNEL_SETTINGS_SCHEMA_SQL) with the later policy/run columns
// (0027/0033/0035) folded in, IF NOT EXISTS throughout.
var channelSettingsSchema = []string{
	`CREATE TABLE IF NOT EXISTS projection_channel_memories (
		memory_id TEXT PRIMARY KEY,
		channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id) ON DELETE CASCADE,
		text TEXT NOT NULL,
		normalized_text TEXT NOT NULL,
		origin TEXT NOT NULL CHECK(origin IN ('automatic', 'manual')),
		source_turn_id TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		last_event_sequence INTEGER NOT NULL,
		UNIQUE(channel_id, normalized_text)
	)`,
	`CREATE INDEX IF NOT EXISTS channel_memories_channel
		ON projection_channel_memories(channel_id, updated_at DESC, memory_id)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_routines (
		routine_id TEXT PRIMARY KEY,
		channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		instruction TEXT NOT NULL,
		active INTEGER NOT NULL CHECK(active IN (0, 1)),
		timezone TEXT NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		last_event_sequence INTEGER NOT NULL,
		limit_policy TEXT NOT NULL DEFAULT 'wait' CHECK(limit_policy IN ('wait', 'skip')),
		missed_policy TEXT NOT NULL DEFAULT 'skip' CHECK(missed_policy IN ('skip', 'run-once'))
	)`,
	`CREATE INDEX IF NOT EXISTS channel_routines_channel
		ON projection_channel_routines(channel_id, updated_at DESC, routine_id)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_routine_triggers (
		trigger_id TEXT PRIMARY KEY,
		routine_id TEXT NOT NULL REFERENCES projection_channel_routines(routine_id) ON DELETE CASCADE,
		schedule_json TEXT NOT NULL CHECK(json_valid(schedule_json)),
		next_run_at TEXT NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		last_event_sequence INTEGER NOT NULL,
		UNIQUE(routine_id)
	)`,
	`CREATE INDEX IF NOT EXISTS channel_routine_triggers_due
		ON projection_channel_routine_triggers(next_run_at, routine_id)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_routine_runs (
		run_id TEXT PRIMARY KEY,
		routine_id TEXT NOT NULL REFERENCES projection_channel_routines(routine_id) ON DELETE CASCADE,
		channel_id TEXT NOT NULL,
		trigger_id TEXT,
		run_kind TEXT NOT NULL CHECK(run_kind IN ('scheduled', 'manual')),
		scheduled_for TEXT NOT NULL,
		routine_name TEXT NOT NULL,
		instruction TEXT NOT NULL,
		request_message_id TEXT,
		status TEXT NOT NULL CHECK(status IN (
			'queued', 'running', 'needs-attention', 'succeeded', 'failed', 'cancelled'
		)),
		error TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		last_event_sequence INTEGER NOT NULL,
		missed_count INTEGER CHECK(missed_count IS NULL OR missed_count >= 1),
		missed_until TEXT,
		run_source TEXT CHECK(run_source IS NULL OR run_source IN ('test', 'script', 'webhook')),
		UNIQUE(trigger_id, scheduled_for)
	)`,
	`CREATE INDEX IF NOT EXISTS channel_routine_runs_routine
		ON projection_channel_routine_runs(routine_id, created_at DESC, run_id)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS channel_routine_runs_request
		ON projection_channel_routine_runs(request_message_id) WHERE request_message_id IS NOT NULL`,
}

// EnsureChannelSettingsSchema creates the settings tables when
// missing and adds the post-0019 columns to a database that stopped
// at an earlier migration, like the Bun migrations (0027/0033/0035)
// themselves. It runs at the start of every method here.
func (s *ChannelStore) EnsureChannelSettingsSchema(ctx context.Context) error {
	for _, ddl := range channelSettingsSchema {
		if _, err := s.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("channel settings: ensure schema: %w", err)
		}
	}
	additions := []struct {
		table, name, column string
	}{
		{"projection_channel_routines", "limit_policy",
			`limit_policy TEXT NOT NULL DEFAULT 'wait' CHECK(limit_policy IN ('wait', 'skip'))`},
		{"projection_channel_routines", "missed_policy",
			`missed_policy TEXT NOT NULL DEFAULT 'skip' CHECK(missed_policy IN ('skip', 'run-once'))`},
		{"projection_channel_routine_runs", "missed_count",
			`missed_count INTEGER CHECK(missed_count IS NULL OR missed_count >= 1)`},
		{"projection_channel_routine_runs", "missed_until", `missed_until TEXT`},
		{"projection_channel_routine_runs", "run_source",
			`run_source TEXT CHECK(run_source IS NULL OR run_source IN ('test', 'script', 'webhook'))`},
	}
	for _, add := range additions {
		if err := s.ensureChannelSettingsColumn(ctx, add.table, add.name, add.column); err != nil {
			return err
		}
	}
	return nil
}

// ensureChannelSettingsColumn adds one column when the table lacks
// it (the Bun migrations' PRAGMA table_info guard). Table and column
// text are compile-time constants of this file, never user input.
func (s *ChannelStore) ensureChannelSettingsColumn(ctx context.Context, table, name, column string) error {
	rows, err := s.db.Query(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return fmt.Errorf("channel settings: inspect %s: %w", table, err)
	}
	for _, row := range rows {
		if rowString(row, "name") == name {
			return nil
		}
	}
	if _, err := s.db.Exec(ctx, "ALTER TABLE "+table+" ADD COLUMN "+column); err != nil {
		return fmt.Errorf("channel settings: add %s.%s: %w", table, name, err)
	}
	return nil
}

// --- memories ---------------------------------------------------------------

func decodeChannelMemoryRow(row map[string]any) ChannelMemory {
	return ChannelMemory{
		ID:           rowString(row, "memory_id"),
		ChannelID:    rowString(row, "channel_id"),
		Text:         rowString(row, "text"),
		Origin:       rowString(row, "origin"),
		SourceTurnID: rowStringPtr(row, "source_turn_id"),
		CreatedAt:    rowString(row, "created_at"),
		UpdatedAt:    rowString(row, "updated_at"),
	}
}

func (s *ChannelStore) channelMemoryByID(ctx context.Context, channelID, memoryID string) (*ChannelMemory, error) {
	rows, err := s.db.Query(ctx,
		`SELECT memory_id, channel_id, text, origin, source_turn_id, created_at, updated_at
		 FROM projection_channel_memories WHERE channel_id = ? AND memory_id = ?`,
		channelID, memoryID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	memory := decodeChannelMemoryRow(rows[0])
	return &memory, nil
}

func (s *ChannelStore) channelMemoryByNormalizedText(ctx context.Context, channelID, normalizedText string) (*ChannelMemory, error) {
	rows, err := s.db.Query(ctx,
		`SELECT memory_id, channel_id, text, origin, source_turn_id, created_at, updated_at
		 FROM projection_channel_memories WHERE channel_id = ? AND normalized_text = ?`,
		channelID, normalizedText)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	memory := decodeChannelMemoryRow(rows[0])
	return &memory, nil
}

func (s *ChannelStore) countChannelMemories(ctx context.Context, channelID string) (int, error) {
	rows, err := s.db.Query(ctx,
		"SELECT COUNT(*) AS n FROM projection_channel_memories WHERE channel_id = ?", channelID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return int(rowInt(rows[0], "n")), nil
}

// ListChannelMemories returns the channel's memories newest first
// (Bun MemoryStore.list: ORDER BY updated_at DESC, memory_id). The
// result is never nil.
func (s *ChannelStore) ListChannelMemories(ctx context.Context, channelID string) ([]ChannelMemory, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT memory_id, channel_id, text, origin, source_turn_id, created_at, updated_at
		 FROM projection_channel_memories
		 WHERE channel_id = ? ORDER BY updated_at DESC, memory_id`, channelID)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelMemory, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeChannelMemoryRow(row))
	}
	return out, nil
}

// saveChannelMemory is the Bun MemoryStore.save manual path over
// projection_channel_memories (createManual/updateManual): the
// duplicate rule (saving an existing text returns that fact, and an
// update onto it deletes the edited row), the per-channel limit, and
// the monotonic updated_at. An unknown update id is
// ErrAgentMemoryGone (the shared Bun text).
func (s *ChannelStore) saveChannelMemory(ctx context.Context, channelID string, memoryID *string, text string) (ChannelMemory, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return ChannelMemory{}, err
	}
	trimmed, err := validateAgentMemoryText(text)
	if err != nil {
		return ChannelMemory{}, err
	}
	duplicate, err := s.channelMemoryByNormalizedText(ctx, channelID, trimmed)
	if err != nil {
		return ChannelMemory{}, err
	}
	if duplicate != nil && (memoryID == nil || duplicate.ID != *memoryID) {
		if memoryID != nil {
			if _, err := s.db.Exec(ctx,
				"DELETE FROM projection_channel_memories WHERE channel_id = ? AND memory_id = ?",
				channelID, *memoryID); err != nil {
				return ChannelMemory{}, err
			}
		}
		return *duplicate, nil
	}
	var previous *ChannelMemory
	if memoryID != nil {
		previous, err = s.channelMemoryByID(ctx, channelID, *memoryID)
		if err != nil {
			return ChannelMemory{}, err
		}
		if previous == nil {
			return ChannelMemory{}, ErrAgentMemoryGone
		}
	}
	if previous == nil {
		count, err := s.countChannelMemories(ctx, channelID)
		if err != nil {
			return ChannelMemory{}, err
		}
		if count >= ChannelMemoryLimitCount {
			return ChannelMemory{}, &channelMemoryLimitError{limit: ChannelMemoryLimitCount}
		}
	}
	now := nowRFC3339Millis()
	updatedAt := now
	createdAt := now
	id := newUUID()
	if previous != nil {
		id = previous.ID
		createdAt = previous.CreatedAt
		if now <= previous.UpdatedAt {
			updatedAt = agentMemoryNextUpdatedAt(previous.UpdatedAt)
		}
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_channel_memories (
			 memory_id, channel_id, text, normalized_text, origin, source_turn_id,
			 created_at, updated_at, last_event_sequence
		 ) VALUES (?, ?, ?, ?, 'manual', NULL, ?, ?, 0)
		 ON CONFLICT(memory_id) DO UPDATE SET
			 text = excluded.text,
			 normalized_text = excluded.normalized_text,
			 origin = excluded.origin,
			 source_turn_id = excluded.source_turn_id,
			 updated_at = excluded.updated_at,
			 last_event_sequence = excluded.last_event_sequence`,
		id, channelID, trimmed, trimmed, createdAt, updatedAt); err != nil {
		return ChannelMemory{}, err
	}
	return ChannelMemory{
		ID: id, ChannelID: channelID, Text: trimmed, Origin: "manual",
		CreatedAt: createdAt, UpdatedAt: updatedAt,
	}, nil
}

// CreateChannelMemory saves one manual channel memory (Bun
// createManual). Saving the text of an existing fact returns that
// fact unchanged.
func (s *ChannelStore) CreateChannelMemory(ctx context.Context, channelID, text string) (ChannelMemory, error) {
	return s.saveChannelMemory(ctx, channelID, nil, text)
}

// UpdateChannelMemory rewrites one memory's text (Bun
// updateManual): the origin becomes "manual" and the source turn is
// cleared. An unknown id is ErrAgentMemoryGone; saving the text of
// another fact deletes this one and returns the other.
func (s *ChannelStore) UpdateChannelMemory(ctx context.Context, channelID, memoryID, text string) (ChannelMemory, error) {
	return s.saveChannelMemory(ctx, channelID, &memoryID, text)
}

// DeleteChannelMemory deletes one memory (Bun MemoryStore.delete):
// true when a row was deleted.
func (s *ChannelStore) DeleteChannelMemory(ctx context.Context, channelID, memoryID string) (bool, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return false, err
	}
	res, err := s.db.Exec(ctx,
		"DELETE FROM projection_channel_memories WHERE channel_id = ? AND memory_id = ?",
		channelID, memoryID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// ClearChannelMemories deletes every memory of the channel (Bun
// MemoryStore.clear) and returns how many were removed.
func (s *ChannelStore) ClearChannelMemories(ctx context.Context, channelID string) (int, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return 0, err
	}
	count, err := s.countChannelMemories(ctx, channelID)
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, nil
	}
	if _, err := s.db.Exec(ctx,
		"DELETE FROM projection_channel_memories WHERE channel_id = ?", channelID); err != nil {
		return 0, err
	}
	return count, nil
}

// --- routines ---------------------------------------------------------------

// channelRoutineColumns is the joined SELECT the channel routine
// reads share (the Bun RoutineStore.routineColumns over the channel
// tables, schedule triggers only).
const channelRoutineColumns = `r.routine_id, r.channel_id, r.name, r.instruction, r.active, r.timezone,
	r.limit_policy, r.missed_policy, r.created_at, r.updated_at,
	t.trigger_id, t.schedule_json, t.next_run_at,
	t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at`

const channelRoutineFrom = `FROM projection_channel_routines r
	JOIN projection_channel_routine_triggers t ON t.routine_id = r.routine_id`

// decodeChannelRoutineRow builds the wire routine from one joined
// row. An unreadable stored schedule decodes as an empty schedule
// (the handlers' released-schedule filter then hides the row from
// the list, mirroring the agent surface's poison-row guard).
func decodeChannelRoutineRow(row map[string]any) ChannelRoutine {
	schedule, err := routines.DecodeSchedule([]byte(rowString(row, "schedule_json")))
	if err != nil {
		schedule = map[string]any{}
	}
	limitPolicy := rowString(row, "limit_policy")
	if limitPolicy == "" {
		limitPolicy = routines.LimitPolicyWait
	}
	missedPolicy := rowString(row, "missed_policy")
	if missedPolicy == "" {
		missedPolicy = routines.MissedPolicySkip
	}
	return ChannelRoutine{
		ID:           rowString(row, "routine_id"),
		ChannelID:    rowString(row, "channel_id"),
		Name:         rowString(row, "name"),
		Instruction:  rowString(row, "instruction"),
		Active:       rowInt(row, "active") != 0,
		Timezone:     rowString(row, "timezone"),
		LimitPolicy:  limitPolicy,
		MissedPolicy: missedPolicy,
		Trigger: ChannelRoutineTrigger{
			ID:        rowString(row, "trigger_id"),
			RoutineID: rowString(row, "routine_id"),
			Schedule:  schedule,
			NextRunAt: rowString(row, "next_run_at"),
			CreatedAt: rowString(row, "trigger_created_at"),
			UpdatedAt: rowString(row, "trigger_updated_at"),
		},
		CreatedAt: rowString(row, "created_at"),
		UpdatedAt: rowString(row, "updated_at"),
	}
}

// getChannelRoutineRow fetches one routine that carries a schedule
// trigger (Bun getRoutine / #hasSchedule). found is false for an
// unknown id, another channel's routine, or a triggerless row.
func (s *ChannelStore) getChannelRoutineRow(ctx context.Context, channelID, routineID string) (*ChannelRoutine, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+channelRoutineColumns+` `+channelRoutineFrom+`
		 WHERE r.routine_id = ? AND r.channel_id = ? LIMIT 1`, routineID, channelID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	routine := decodeChannelRoutineRow(rows[0])
	return &routine, nil
}

// GetChannelRoutine returns one schedule-triggered channel routine,
// or (nil, false, nil) when unknown, foreign or triggerless.
func (s *ChannelStore) GetChannelRoutine(ctx context.Context, channelID, routineID string) (*ChannelRoutine, bool, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return nil, false, err
	}
	routine, err := s.getChannelRoutineRow(ctx, channelID, routineID)
	if err != nil || routine == nil {
		return nil, false, err
	}
	return routine, true, nil
}

// ListChannelRoutines returns the channel's schedule-triggered
// routines (Bun RoutineStore.listRoutines), newest update first.
// The route handler filters this to released schedules, like the
// Bun route. The result is never nil.
func (s *ChannelStore) ListChannelRoutines(ctx context.Context, channelID string) ([]ChannelRoutine, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+channelRoutineColumns+` `+channelRoutineFrom+`
		 WHERE r.channel_id = ?
		 ORDER BY r.updated_at DESC, r.routine_id`, channelID)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelRoutine, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeChannelRoutineRow(row))
	}
	return out, nil
}

// channelRoutineCount counts the channel's routines that carry a
// trigger (Bun #assertBelowLimit counts schedule- and webhook-
// triggered rows; the webhook table only exists on databases that
// ran migration 0030, so it joins the count only when present).
func (s *ChannelStore) channelRoutineCount(ctx context.Context, channelID string) (int, error) {
	rows, err := s.db.Query(ctx,
		`SELECT COUNT(*) AS n FROM projection_channel_routines r
		 WHERE r.channel_id = ?
		   AND EXISTS (SELECT 1 FROM projection_channel_routine_triggers t
		               WHERE t.routine_id = r.routine_id)`, channelID)
	if err != nil {
		return 0, err
	}
	count := 0
	if len(rows) > 0 {
		count = int(rowInt(rows[0], "n"))
	}
	if s.tableExists(ctx, "projection_channel_routine_webhooks") {
		rows, err := s.db.Query(ctx,
			`SELECT COUNT(*) AS n FROM projection_channel_routines r
			 WHERE r.channel_id = ?
			   AND EXISTS (SELECT 1 FROM projection_channel_routine_webhooks w
			               WHERE w.routine_id = r.routine_id)
			   AND NOT EXISTS (SELECT 1 FROM projection_channel_routine_triggers t
			               WHERE t.routine_id = r.routine_id)`, channelID)
		if err != nil {
			return 0, err
		}
		if len(rows) > 0 {
			count += int(rowInt(rows[0], "n"))
		}
	}
	return count, nil
}

// nextChannelRoutineOccurrence computes the next firing instant of a
// schedule in its timezone with the shared routines producer,
// mapping its failure onto the dispatch 400 (the agent store's
// rule).
func nextChannelRoutineOccurrence(schedule map[string]any, timezone string, after time.Time) (time.Time, error) {
	next, err := routines.NextOccurrence(schedule, timezone, after)
	if err != nil {
		return time.Time{}, errInvalid(err.Error())
	}
	return next, nil
}

func formatChannelRoutineTime(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000Z")
}

// channelRoutinePolicies resolves the effective policies (Bun
// limitPolicyFor / defaultMissedPolicy): a once schedule forces
// limit=wait and defaults missed=run-once; otherwise the supplied
// value wins, then the stored one, then wait/skip.
func channelRoutinePolicies(schedule map[string]any, limit, missed *string, currentLimit, currentMissed string) (string, string) {
	effectiveLimit := currentLimit
	if limit != nil {
		effectiveLimit = *limit
	}
	if effectiveLimit == "" {
		effectiveLimit = routines.LimitPolicyWait
	}
	if routines.ScheduleKind(schedule) == "once" {
		effectiveLimit = routines.LimitPolicyWait
	}
	effectiveMissed := currentMissed
	if missed != nil {
		effectiveMissed = *missed
	}
	if effectiveMissed == "" {
		if routines.ScheduleKind(schedule) == "once" {
			effectiveMissed = routines.MissedPolicyRunOnce
		} else {
			effectiveMissed = routines.MissedPolicySkip
		}
	}
	return effectiveLimit, effectiveMissed
}

func validateChannelRoutinePolicies(input ChannelRoutineInput) error {
	if input.LimitPolicy != nil {
		if err := routines.ValidateLimitPolicy(*input.LimitPolicy); err != nil {
			return errInvalid("limitPolicy is invalid")
		}
	}
	if input.MissedPolicy != nil {
		if err := routines.ValidateMissedPolicy(*input.MissedPolicy); err != nil {
			return errInvalid("missedPolicy is invalid")
		}
	}
	return nil
}

// CreateChannelRoutine saves a new channel routine plus its trigger
// in one transaction (Bun RoutineStore.createRoutine): trimmed
// name/instruction, defaulted policies, the next occurrence computed
// now. The caller (the route) has already admitted a released
// schedule; the store itself accepts any schedule NextOccurrence
// can compute, like the Bun store.
func (s *ChannelStore) CreateChannelRoutine(ctx context.Context, channelID string, input ChannelRoutineInput) (ChannelRoutine, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return ChannelRoutine{}, err
	}
	if err := validateChannelRoutinePolicies(input); err != nil {
		return ChannelRoutine{}, err
	}
	name := ""
	if input.Name != nil {
		name = strings.TrimSpace(*input.Name)
	}
	if name == "" {
		return ChannelRoutine{}, errInvalid("name is required")
	}
	instruction := ""
	if input.Instruction != nil {
		instruction = strings.TrimSpace(*input.Instruction)
	}
	if instruction == "" {
		return ChannelRoutine{}, errInvalid("instruction is required")
	}
	timezone := ""
	if input.Timezone != nil {
		timezone = *input.Timezone
	}
	if timezone == "" {
		return ChannelRoutine{}, errInvalid("timezone is required")
	}
	if len(input.Schedule) == 0 {
		return ChannelRoutine{}, errInvalid("schedule is required")
	}
	schedule, err := routines.DecodeSchedule(input.Schedule)
	if err != nil {
		return ChannelRoutine{}, errInvalid("schedule is invalid")
	}
	active := true
	if input.Active != nil {
		active = *input.Active
	}
	limitPolicy, missedPolicy := channelRoutinePolicies(schedule, input.LimitPolicy, input.MissedPolicy, "", "")
	count, err := s.channelRoutineCount(ctx, channelID)
	if err != nil {
		return ChannelRoutine{}, err
	}
	if count >= ChannelRoutineLimitCount {
		return ChannelRoutine{}, errInvalid(fmt.Sprintf("A channel can have at most %d routines.", ChannelRoutineLimitCount))
	}
	now := time.Now().UTC()
	next, err := nextChannelRoutineOccurrence(schedule, timezone, now)
	if err != nil {
		return ChannelRoutine{}, err
	}
	scheduleJSON, err := json.Marshal(schedule)
	if err != nil {
		return ChannelRoutine{}, errInvalid("schedule is invalid")
	}
	routineID := newUUID()
	nowText := nowRFC3339Millis()
	activeInt := 0
	if active {
		activeInt = 1
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return ChannelRoutine{}, fmt.Errorf("channel routines: begin: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_channel_routines
			(routine_id, channel_id, name, instruction, active, timezone,
			 limit_policy, missed_policy, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		routineID, channelID, name, instruction, activeInt, timezone,
		limitPolicy, missedPolicy, nowText, nowText); err != nil {
		_ = tx.Rollback()
		return ChannelRoutine{}, fmt.Errorf("channel routines: insert routine: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_channel_routine_triggers
			(trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, 0)`,
		newUUID(), routineID, string(scheduleJSON), formatChannelRoutineTime(next), nowText, nowText); err != nil {
		_ = tx.Rollback()
		return ChannelRoutine{}, fmt.Errorf("channel routines: insert trigger: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ChannelRoutine{}, fmt.Errorf("channel routines: commit: %w", err)
	}
	routine, err := s.getChannelRoutineRow(ctx, channelID, routineID)
	if err != nil {
		return ChannelRoutine{}, err
	}
	if routine == nil {
		return ChannelRoutine{}, errInvalid("routine could not be read")
	}
	return *routine, nil
}

// UpdateChannelRoutine applies a partial update (Bun
// RoutineStore.updateRoutine): missing fields keep the stored
// value, the timezone never changes, a supplied schedule replaces
// the trigger row (new trigger id), and reactivating an inactive
// routine recomputes its next run. An unknown, foreign or
// triggerless routine is ErrChannelRoutineNotFound.
func (s *ChannelStore) UpdateChannelRoutine(ctx context.Context, channelID, routineID string, input ChannelRoutineInput) (ChannelRoutine, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return ChannelRoutine{}, err
	}
	if err := validateChannelRoutinePolicies(input); err != nil {
		return ChannelRoutine{}, err
	}
	current, err := s.getChannelRoutineRow(ctx, channelID, routineID)
	if err != nil {
		return ChannelRoutine{}, err
	}
	if current == nil {
		return ChannelRoutine{}, ErrChannelRoutineNotFound
	}
	name := current.Name
	if input.Name != nil {
		name = strings.TrimSpace(*input.Name)
	}
	if name == "" {
		return ChannelRoutine{}, errInvalid("name is required")
	}
	instruction := current.Instruction
	if input.Instruction != nil {
		instruction = strings.TrimSpace(*input.Instruction)
	}
	if instruction == "" {
		return ChannelRoutine{}, errInvalid("instruction is required")
	}
	schedule := current.Trigger.Schedule
	scheduleSupplied := len(input.Schedule) > 0
	if scheduleSupplied {
		decoded, err := routines.DecodeSchedule(input.Schedule)
		if err != nil {
			return ChannelRoutine{}, errInvalid("schedule is invalid")
		}
		schedule = decoded
	}
	active := current.Active
	if input.Active != nil {
		active = *input.Active
	}
	limitPolicy, missedPolicy := channelRoutinePolicies(schedule, input.LimitPolicy, input.MissedPolicy, current.LimitPolicy, current.MissedPolicy)
	reactivating := !current.Active && active

	now := time.Now().UTC()
	var nextText string
	if scheduleSupplied || reactivating {
		next, err := nextChannelRoutineOccurrence(schedule, current.Timezone, now)
		if err != nil {
			return ChannelRoutine{}, err
		}
		nextText = formatChannelRoutineTime(next)
	}
	var scheduleJSON []byte
	if scheduleSupplied {
		scheduleJSON, err = json.Marshal(schedule)
		if err != nil {
			return ChannelRoutine{}, errInvalid("schedule is invalid")
		}
	}
	nowText := nowRFC3339Millis()
	activeInt := 0
	if active {
		activeInt = 1
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return ChannelRoutine{}, fmt.Errorf("channel routines: begin: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE projection_channel_routines
		 SET name = ?, instruction = ?, active = ?, limit_policy = ?, missed_policy = ?,
		     updated_at = ?, last_event_sequence = 0
		 WHERE routine_id = ? AND channel_id = ?`,
		name, instruction, activeInt, limitPolicy, missedPolicy, nowText, routineID, channelID); err != nil {
		_ = tx.Rollback()
		return ChannelRoutine{}, fmt.Errorf("channel routines: update routine: %w", err)
	}
	if scheduleSupplied {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM projection_channel_routine_triggers WHERE routine_id = ?", routineID); err != nil {
			_ = tx.Rollback()
			return ChannelRoutine{}, fmt.Errorf("channel routines: replace trigger: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO projection_channel_routine_triggers
				(trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence)
			 VALUES (?, ?, ?, ?, ?, ?, 0)`,
			newUUID(), routineID, string(scheduleJSON), nextText, nowText, nowText); err != nil {
			_ = tx.Rollback()
			return ChannelRoutine{}, fmt.Errorf("channel routines: insert trigger: %w", err)
		}
	} else if reactivating {
		if _, err := tx.ExecContext(ctx,
			`UPDATE projection_channel_routine_triggers
			 SET next_run_at = ?, updated_at = ?, last_event_sequence = 0
			 WHERE trigger_id = ? AND routine_id = ?`,
			nextText, nowText, current.Trigger.ID, routineID); err != nil {
			_ = tx.Rollback()
			return ChannelRoutine{}, fmt.Errorf("channel routines: rearm trigger: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return ChannelRoutine{}, fmt.Errorf("channel routines: commit: %w", err)
	}
	routine, err := s.getChannelRoutineRow(ctx, channelID, routineID)
	if err != nil {
		return ChannelRoutine{}, err
	}
	if routine == nil {
		return ChannelRoutine{}, ErrChannelRoutineNotFound
	}
	return *routine, nil
}

// DeleteChannelRoutine deletes a routine with its trigger and runs
// (Bun RoutineStore.delete over the channel tables; the scheduler's
// withdrawal of the runs' open requests needs the channel executor
// and stays with it). The delete is idempotent: an unknown routine
// still succeeds, like the Bun route's 204.
func (s *ChannelStore) DeleteChannelRoutine(ctx context.Context, channelID, routineID string) error {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return err
	}
	// Table existence resolves before the transaction starts: the
	// pool holds one connection, so a query inside the tx would
	// deadlock (the routines store's rule).
	hasWebhooks := s.tableExists(ctx, "projection_channel_routine_webhooks")
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("channel routines: begin: %w", err)
	}
	statements := []string{
		"DELETE FROM projection_channel_routine_runs WHERE routine_id = ? AND channel_id = ?",
		"DELETE FROM projection_channel_routine_triggers WHERE routine_id = ?",
		"DELETE FROM projection_channel_routines WHERE routine_id = ? AND channel_id = ?",
	}
	args := [][]any{{routineID, channelID}, {routineID}, {routineID, channelID}}
	for i, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt, args[i]...); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("channel routines: delete: %w", err)
		}
	}
	if hasWebhooks {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM projection_channel_routine_webhooks WHERE routine_id = ?", routineID); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("channel routines: delete webhook: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("channel routines: commit: %w", err)
	}
	return nil
}

// --- routine runs -------------------------------------------------------------

func decodeChannelRoutineRunRow(row map[string]any) ChannelRoutineRun {
	return ChannelRoutineRun{
		ID:               rowString(row, "run_id"),
		ChannelID:        rowString(row, "channel_id"),
		RoutineID:        rowString(row, "routine_id"),
		TriggerID:        rowStringPtr(row, "trigger_id"),
		Kind:             rowString(row, "run_kind"),
		ScheduledFor:     rowString(row, "scheduled_for"),
		RoutineName:      rowString(row, "routine_name"),
		Instruction:      rowString(row, "instruction"),
		RequestMessageID: rowStringPtr(row, "request_message_id"),
		Status:           rowString(row, "status"),
		Error:            rowStringPtr(row, "error"),
		CreatedAt:        rowString(row, "created_at"),
		UpdatedAt:        rowString(row, "updated_at"),
	}
}

// ListChannelRoutineRuns returns one routine's runs, newest first
// (Bun RoutineStore.listRunRows with skipped runs excluded: the
// route passes withSkipped=false). The limit clamps to 1..100. An
// unknown routine lists empty — the Bun scheduler checks the
// channel, never the routine, for this read.
func (s *ChannelStore) ListChannelRoutineRuns(ctx context.Context, channelID, routineID string, limit int) ([]ChannelRoutineRun, error) {
	if err := s.EnsureChannelSettingsSchema(ctx); err != nil {
		return nil, err
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := s.db.Query(ctx,
		`SELECT run_id, routine_id, channel_id, trigger_id, run_kind, scheduled_for,
		 routine_name, instruction, request_message_id, status, error, created_at, updated_at
		 FROM projection_channel_routine_runs
		 WHERE routine_id = ? AND channel_id = ? AND missed_count IS NULL
		 ORDER BY created_at DESC, run_id DESC LIMIT ?`, routineID, channelID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelRoutineRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeChannelRoutineRunRow(row))
	}
	return out, nil
}
