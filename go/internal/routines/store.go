package routines

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Store is the routines runtime over the host's SQLite database
// (`*store.DB`). It mirrors the Rust host's routines surface:
//
//   - Recurring CRUD on `projection_agent_routines` +
//     `projection_routine_triggers` (the teamapi routes serve these).
//   - Run history on `projection_routine_runs`.
//   - One-shots on `projection_routine_once` (see once.go).
//
// All queries use parameters, never string interpolation. Writes that
// span statements run in a database/sql transaction; table existence is
// resolved before the transaction starts (the connection pool holds a
// single connection, so a query inside the transaction would deadlock).
// A database that predates a table reads as empty for that table,
// mirroring the Rust host's `unwrap_or_default` on missing projections.
//
// The Store needs a writable database: EnsureSchema creates the tables
// lazily (`IF NOT EXISTS`, same shape the Bun host writes).
type Store struct {
	db          *store.DB
	agentExists func(context.Context, string) (bool, error)
}

// NewStore builds a Store over an open *store.DB. agentExists checks
// whether an agent id exists (used by the once owner resolution, where
// the Rust host 404s an unknown agent); it may be nil, in which case
// agent existence is not checked (the daemon passes the teamapi check).
func NewStore(db *store.DB, agentExists func(context.Context, string) (bool, error)) *Store {
	return &Store{db: db, agentExists: agentExists}
}

// EnsureSchema creates the routines tables when missing. It is cheap
// when they exist and is called at the start of every Store method, so
// an older database lists against empty tables instead of failing.
func (s *Store) EnsureSchema(ctx context.Context) error {
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS projection_agent_routines (
			routine_id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			name TEXT NOT NULL,
			instruction TEXT NOT NULL,
			active INTEGER NOT NULL,
			timezone TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			last_event_sequence INTEGER NOT NULL,
			limit_policy TEXT NOT NULL DEFAULT 'wait',
			missed_policy TEXT NOT NULL DEFAULT 'skip',
			run_in TEXT NOT NULL DEFAULT 'chat'
		)`,
		`CREATE TABLE IF NOT EXISTS projection_routine_triggers (
			trigger_id TEXT PRIMARY KEY,
			routine_id TEXT NOT NULL,
			schedule_json TEXT NOT NULL,
			next_run_at TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			last_event_sequence INTEGER NOT NULL,
			UNIQUE(routine_id)
		)`,
		`CREATE TABLE IF NOT EXISTS projection_routine_runs (
			run_id TEXT PRIMARY KEY,
			routine_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			trigger_id TEXT,
			run_kind TEXT NOT NULL,
			scheduled_for TEXT NOT NULL,
			routine_name TEXT NOT NULL,
			instruction TEXT NOT NULL,
			delivery_id TEXT,
			status TEXT NOT NULL,
			error TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			last_event_sequence INTEGER NOT NULL,
			missed_count INTEGER,
			missed_until TEXT,
			run_source TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS projection_routine_once (
			routine_id TEXT PRIMARY KEY,
			owner_kind TEXT NOT NULL,
			owner_id TEXT NOT NULL,
			name TEXT NOT NULL,
			instruction TEXT NOT NULL,
			active INTEGER NOT NULL,
			timezone TEXT NOT NULL,
			schedule_json TEXT NOT NULL,
			trigger_id TEXT NOT NULL,
			next_run_at TEXT NOT NULL,
			limit_policy TEXT,
			missed_policy TEXT,
			run_in TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
	} {
		if _, err := s.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("routines: ensure schema: %w", err)
		}
	}
	return nil
}

func nowRFC3339Millis() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func isNoSuchTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}

// routineRowColumns is the joined SELECT the recurring reads share
// (mirrors the Rust host's load_routine_row / load_routines).
const routineRowColumns = `r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone,
	r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in,
	t.trigger_id, t.schedule_json, t.next_run_at,
	t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at`

const routineRowFrom = `FROM projection_agent_routines r
	LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id`

// ListRoutines returns the agent's recurring routines, newest first,
// capped at 200. Rows whose schedule is `once` are excluded twice: in
// SQL (`json_extract`, like the Rust host's load_routines) and by the
// wire builder (a `once` row leaking into the recurring list poisons
// the client's validator). A database without the tables lists empty.
func (s *Store) ListRoutines(ctx context.Context, agentID string) ([]Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+routineRowColumns+` `+routineRowFrom+`
		 WHERE r.agent_id = ?
		   AND COALESCE(json_extract(t.schedule_json, '$.kind'), '') <> 'once'
		 ORDER BY r.created_at DESC, r.routine_id DESC LIMIT 200`, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []Routine{}, nil
		}
		return nil, err
	}
	out := make([]Routine, 0, len(rows))
	for _, row := range rows {
		if routine, ok := RoutineFromRow(row); ok {
			out = append(out, routine)
		}
	}
	return out, nil
}

// LoadRoutine returns one recurring routine by id, or ErrNotFound when
// unknown, owned by another agent, triggerless, or a `once` row.
func (s *Store) LoadRoutine(ctx context.Context, agentID, routineID string) (Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return Routine{}, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+routineRowColumns+` `+routineRowFrom+`
		 WHERE r.routine_id = ? AND r.agent_id = ? LIMIT 1`, routineID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return Routine{}, ErrNotFound("routine not found")
		}
		return Routine{}, err
	}
	if len(rows) == 0 {
		return Routine{}, ErrNotFound("routine not found")
	}
	routine, ok := RoutineFromRow(rows[0])
	if !ok {
		return Routine{}, ErrNotFound("routine not found")
	}
	return routine, nil
}

// RoutineInput is the create/update body of a recurring routine. Pointer
// fields mean "supplied": a nil field keeps the stored value on update
// (and is required on create, except Active and the policies, which
// default). Schedule is the raw schedule JSON; nil keeps the stored
// schedule on update.
type RoutineInput struct {
	Name         *string
	Instruction  *string
	Active       *bool
	Timezone     *string
	Schedule     json.RawMessage
	LimitPolicy  *string
	MissedPolicy *string
	RunIn        *string
}

// SaveRoutine creates (routineID == "") or updates a recurring routine
// and returns its wire value, mirroring the Rust host's `save_routine`:
// required name/instruction/timezone/schedule, policies defaulting to
// wait/skip/chat, the next occurrence computed now, and an upsert of the
// routine row plus its trigger (keeping the trigger id and created_at on
// update) in one transaction.
//
// One deliberate deviation: a `once` schedule is rejected here
// (`invalid_request`). The Rust host saves it and then 404s loading it
// back (the recurring wire has no `once` case); one-shots belong to the
// routines-once surface (CreateOnce). Rows written by other hosts (Bun)
// with a `once` schedule are still tolerated — they are filtered from
// the list, never served.
func (s *Store) SaveRoutine(ctx context.Context, agentID, routineID string, input RoutineInput) (Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return Routine{}, err
	}
	isCreate := routineID == ""
	var existing *Routine
	var existingSchedule map[string]any
	if !isCreate {
		routine, err := s.LoadRoutine(ctx, agentID, routineID)
		if err != nil {
			if !IsNotFound(err) {
				return Routine{}, err
			}
			// Webhook-owned routine converting to schedule: load
			// its stored fields bare (routines_events_finish.go)
			// so the conversion carries them (Bun parity).
			loaded, found, bareErr := s.loadRoutineBare(ctx, agentID, routineID)
			if bareErr != nil {
				return Routine{}, bareErr
			}
			// Only a webhook-owned routine converts (no schedule
			// stored); anything else (a once routine, for example)
			// keeps the original not-found answer.
			if !found || loaded.Trigger.Schedule == nil || loaded.Trigger.Schedule["kind"] != "webhook" {
				return Routine{}, err
			}
			routine = loaded
		}
		existing = &routine
		existingSchedule = routine.Trigger.Schedule
	}

	pick := func(supplied *string, stored string) string {
		if supplied != nil {
			return strings.TrimSpace(*supplied)
		}
		return stored
	}
	name := pick(input.Name, "")
	if existing != nil {
		name = pick(input.Name, existing.Name)
	}
	if name == "" {
		return Routine{}, ErrInvalid("name is required")
	}
	if !utf16LenOK(name, RecurringNameLimit) {
		return Routine{}, ErrInvalid("name is too long")
	}
	instruction := pick(input.Instruction, "")
	if existing != nil {
		instruction = pick(input.Instruction, existing.Instruction)
	}
	if instruction == "" {
		return Routine{}, ErrInvalid("instruction is required")
	}
	if !utf16LenOK(instruction, RecurringInstructionLimit) {
		return Routine{}, ErrInvalid("instruction is too long")
	}
	timezone := pick(input.Timezone, "")
	if existing != nil {
		timezone = pick(input.Timezone, existing.Timezone)
	}
	if timezone == "" {
		return Routine{}, ErrInvalid("timezone is required")
	}
	var schedule map[string]any
	if len(input.Schedule) > 0 {
		decoded, err := DecodeSchedule(input.Schedule)
		if err != nil {
			return Routine{}, ErrInvalid("schedule is invalid")
		}
		// Strict codec validation before anything is persisted:
		// the store saves the map verbatim, and one malformed row
		// (e.g. hourly without minute) poisons every later list
		// read on the client. Mirrors the events save door.
		if err := ValidateSchedule(decoded); err != nil {
			return Routine{}, err
		}
		schedule = decoded
	} else if existing != nil {
		schedule = existingSchedule
	} else {
		return Routine{}, ErrInvalid("schedule is required")
	}
	if ScheduleKind(schedule) == "once" {
		return Routine{}, ErrInvalid("schedule.kind is invalid")
	}
	active := true
	if input.Active != nil {
		active = *input.Active
	} else if existing != nil {
		active = existing.Active
	}
	limitPolicy := LimitPolicyWait
	if input.LimitPolicy != nil {
		limitPolicy = *input.LimitPolicy
	} else if existing != nil && existing.LimitPolicy != nil {
		limitPolicy = *existing.LimitPolicy
	}
	if err := ValidateLimitPolicy(limitPolicy); err != nil {
		return Routine{}, err
	}
	missedPolicy := MissedPolicySkip
	if input.MissedPolicy != nil {
		missedPolicy = *input.MissedPolicy
	} else if existing != nil && existing.MissedPolicy != nil {
		missedPolicy = *existing.MissedPolicy
	}
	if err := ValidateMissedPolicy(missedPolicy); err != nil {
		return Routine{}, err
	}
	runIn := RunInChat
	if input.RunIn != nil {
		runIn = *input.RunIn
	} else if existing != nil && existing.RunIn != nil {
		runIn = *existing.RunIn
	}
	if err := ValidateRunIn(runIn); err != nil {
		return Routine{}, err
	}

	now := time.Now().UTC()
	next, err := NextOccurrence(schedule, timezone, now)
	if err != nil {
		return Routine{}, ErrInvalid("%s", err.Error())
	}
	nowText := nowRFC3339Millis()
	nextText := next.UTC().Format("2006-01-02T15:04:05.000Z")
	scheduleJSON, err := json.Marshal(schedule)
	if err != nil {
		return Routine{}, ErrInvalid("schedule is invalid")
	}

	if isCreate {
		routineID = newUUID()
	}
	triggerID := newUUID()
	createdAt := nowText
	if existing != nil {
		triggerID = existing.Trigger.ID
		if existing.CreatedAt != nil {
			createdAt = *existing.CreatedAt
		}
	}
	activeInt := 0
	if active {
		activeInt = 1
	}

	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return Routine{}, fmt.Errorf("routines: begin: %w", err)
	}
	rollback := func(err error) (Routine, error) {
		_ = tx.Rollback()
		return Routine{}, err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO projection_agent_routines
			(routine_id, agent_id, name, instruction, active, timezone, created_at, updated_at,
			 last_event_sequence, limit_policy, missed_policy, run_in)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?,
			 COALESCE((SELECT MAX(last_event_sequence) FROM projection_agent_routines), 0) + 1,
			 ?, ?, ?)
		 ON CONFLICT(routine_id) DO UPDATE SET
			name = excluded.name, instruction = excluded.instruction, active = excluded.active,
			timezone = excluded.timezone, updated_at = excluded.updated_at,
			limit_policy = excluded.limit_policy, missed_policy = excluded.missed_policy,
			run_in = excluded.run_in`,
		routineID, agentID, name, instruction, activeInt, timezone, createdAt, nowText,
		limitPolicy, missedPolicy, runIn)
	if err != nil {
		return rollback(fmt.Errorf("routines: save routine: %w", err))
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO projection_routine_triggers
			(trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?,
			 COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_triggers), 0) + 1)
		 ON CONFLICT(routine_id) DO UPDATE SET
			schedule_json = excluded.schedule_json, next_run_at = excluded.next_run_at,
			updated_at = excluded.updated_at`,
		triggerID, routineID, string(scheduleJSON), nextText, createdAt, nowText)
	if err != nil {
		return rollback(fmt.Errorf("routines: save trigger: %w", err))
	}
	// A webhook-owned routine converting to a schedule revokes its
	// webhook route (Bun revokeRoutineWebhooks on the conversion
	// only; saving a webhook routine keeps its route).
	if existing != nil && existing.Trigger.Schedule != nil && existing.Trigger.Schedule["kind"] == "webhook" && scheduleJSON != nil {
		if err := revokeRoutineWebhooksTx(ctx, tx, "agent", []string{routineID}, false); err != nil {
			return rollback(fmt.Errorf("routines: revoke webhook on save: %w", err))
		}
	}
	if err := tx.Commit(); err != nil {
		return rollback(fmt.Errorf("routines: commit: %w", err))
	}
	loaded, loadErr := s.LoadRoutine(ctx, agentID, routineID)
	if loadErr == nil {
		s.MarkersWireStampSave(ctx, agentID, isCreate, loaded)
	}
	return loaded, loadErr
}

// DeleteRoutine deletes a routine and its trigger. SQLite foreign keys
// are off by default, so the trigger goes first. Like the Rust host, the
// delete is idempotent: an unknown routine still succeeds.
func (s *Store) DeleteRoutine(ctx context.Context, agentID, routineID string) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	deletedName, deletedFound := s.MarkersWireBeforeDelete(ctx, agentID, routineID)
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("routines: begin: %w", err)
	}
	_, err = tx.ExecContext(ctx,
		"DELETE FROM projection_routine_triggers WHERE routine_id = ?", routineID)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("routines: delete trigger: %w", err)
	}
	_, err = tx.ExecContext(ctx,
		"DELETE FROM projection_agent_routines WHERE routine_id = ? AND agent_id = ?", routineID, agentID)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("routines: delete routine: %w", err)
	}
	if err := revokeRoutineWebhooksTx(ctx, tx, "agent", []string{routineID}, true); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("routines: revoke webhook on delete: %w", err)
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("routines: commit: %w", err)
	}
	if deletedFound {
		s.MarkersWireStampDelete(ctx, agentID, routineID, deletedName)
	}
	return nil
}

// --- runs ---------------------------------------------------------------

const runRowColumns = `run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for,
	routine_name, instruction, delivery_id, status, error, created_at,
	updated_at, missed_count, missed_until, run_source`

// ListRuns returns a routine's runs, newest first. The limit is clamped
// to 1..=200 (50 when unset), mirroring the Rust host. Ties on created_at
// (millisecond precision) break on last_event_sequence — the insert
// sequence — instead of the random run id, so two runs created in the
// same millisecond list in creation order. Rows written by other hosts
// without a sequence fall back to run_id.
func (s *Store) ListRuns(ctx context.Context, agentID, routineID string, limit int) ([]RoutineRun, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > RunsListLimit {
		limit = RunsListLimit
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+runRowColumns+` FROM projection_routine_runs
		 WHERE routine_id = ? AND agent_id = ?
		 ORDER BY created_at DESC, COALESCE(last_event_sequence, 0) DESC, run_id DESC LIMIT ?`, routineID, agentID, limit)
	if err != nil {
		if isNoSuchTable(err) {
			return []RoutineRun{}, nil
		}
		return nil, err
	}
	out := make([]RoutineRun, 0, len(rows))
	for _, row := range rows {
		if run, ok := RunFromRow(row); ok {
			out = append(out, run)
		}
	}
	return out, nil
}

// InsertRun records a run row in status `queued` and returns its id,
// mirroring the Rust host's `insert_routine_run`. kind is "scheduled" or
// "manual"; source is the run source (e.g. "test" for a manual test) or
// nil.
func (s *Store) InsertRun(ctx context.Context, routine Routine, kind string, source *string, scheduledFor string) (string, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return "", err
	}
	runID := newUUID()
	nowText := nowRFC3339Millis()
	var triggerID any
	if routine.Trigger.ID != "" {
		triggerID = routine.Trigger.ID
	}
	var src any
	if source != nil {
		src = *source
	}
	agentID := ""
	if routine.AgentID != nil {
		agentID = *routine.AgentID
	}
	_, err := s.db.Exec(ctx,
		`INSERT INTO projection_routine_runs
			(run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, routine_name,
			 instruction, delivery_id, status, error, created_at, updated_at, last_event_sequence,
			 missed_count, missed_until, run_source)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, 'queued', NULL, ?, ?,
			 COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_runs), 0) + 1,
			 NULL, NULL, ?)`,
		runID, routine.ID, agentID, triggerID, kind, scheduledFor, routine.Name,
		routine.Instruction, nowText, nowText, src)
	if err != nil {
		return "", fmt.Errorf("routines: insert run: %w", err)
	}
	return runID, nil
}

// FinishRun moves a run to a terminal (or running) status. The error
// text is truncated to 500 characters, like the Rust host. An unknown
// run id is a no-op (the Rust host ignores the update failure).
func (s *Store) FinishRun(ctx context.Context, runID, status string, errMsg *string) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	var errText any
	if errMsg != nil {
		errText = truncateRunes(*errMsg, 500)
	}
	_, err := s.db.Exec(ctx,
		`UPDATE projection_routine_runs SET status = ?, error = ?, updated_at = ? WHERE run_id = ?`,
		status, errText, nowRFC3339Millis(), runID)
	if err != nil {
		return fmt.Errorf("routines: finish run: %w", err)
	}
	return nil
}

// LoadRun returns one run by id, or ErrNotFound.
func (s *Store) LoadRun(ctx context.Context, runID string) (RoutineRun, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return RoutineRun{}, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+runRowColumns+` FROM projection_routine_runs WHERE run_id = ? LIMIT 1`, runID)
	if err != nil {
		if isNoSuchTable(err) {
			return RoutineRun{}, ErrNotFound("routine run not found")
		}
		return RoutineRun{}, err
	}
	if len(rows) == 0 {
		return RoutineRun{}, ErrNotFound("routine run not found")
	}
	run, ok := RunFromRow(rows[0])
	if !ok {
		return RoutineRun{}, ErrNotFound("routine run not found")
	}
	return run, nil
}

// BusyRuns reports how many runs of a routine are still going
// (status `queued` or `running`). The scheduler's `skip` limit policy
// uses it to drop an occurrence instead of stacking runs.
func (s *Store) BusyRuns(ctx context.Context, routineID string) (int64, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return 0, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT COUNT(*) AS running FROM projection_routine_runs
		 WHERE routine_id = ? AND status IN ('queued', 'running')`, routineID)
	if err != nil {
		if isNoSuchTable(err) {
			return 0, nil
		}
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rowInt(rows[0], "running"), nil
}

// AdvanceTrigger moves a trigger's next run to `next` (the occurrence
// just computed). The scheduler calls this before firing, so a failing
// run never makes the routine fire again on the next tick.
func (s *Store) AdvanceTrigger(ctx context.Context, routineID string, next time.Time) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		`UPDATE projection_routine_triggers SET next_run_at = ?, updated_at = ? WHERE routine_id = ?`,
		next.UTC().Format("2006-01-02T15:04:05.000Z"), nowRFC3339Millis(), routineID)
	if err != nil {
		return fmt.Errorf("routines: advance trigger: %w", err)
	}
	return nil
}

// RetireRoutine deactivates a routine whose schedule has passed (a
// one-off whose instant is gone): the scheduler calls this when
// NextOccurrence fails for a due trigger.
func (s *Store) RetireRoutine(ctx context.Context, routineID string) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		`UPDATE projection_agent_routines SET active = 0, updated_at = ? WHERE routine_id = ?`,
		nowRFC3339Millis(), routineID)
	if err != nil {
		return fmt.Errorf("routines: retire routine: %w", err)
	}
	return nil
}

// DueRoutines returns the routines due at `now`: active routines whose
// trigger's next run is at or before now, oldest first, capped at 8
// per tick (mirrors the Rust host's scheduler_tick query).
func (s *Store) DueRoutines(ctx context.Context, now time.Time) ([]Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	nowText := now.UTC().Format("2006-01-02T15:04:05.000Z")
	rows, err := s.db.Query(ctx,
		`SELECT `+routineRowColumns+`
		 FROM projection_agent_routines r
		 JOIN projection_routine_triggers t ON t.routine_id = r.routine_id
		 WHERE r.active = 1 AND t.next_run_at <= ?
		 ORDER BY t.next_run_at LIMIT ?`, nowText, MaxDuePerTick)
	if err != nil {
		if isNoSuchTable(err) {
			return []Routine{}, nil
		}
		return nil, err
	}
	out := make([]Routine, 0, len(rows))
	for _, row := range rows {
		if routine, ok := RoutineFromRow(row); ok {
			out = append(out, routine)
		}
	}
	return out, nil
}
