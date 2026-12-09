package routines

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Owner is the owner of a one-shot routine: the codec's `agent`/`channel`
// variant. Only agents exist on this host (there is no channel store),
// so a `channel` owner is `not_found`, never a fabricated success.
type Owner struct {
	Kind string // "agent" or "channel"
	ID   string
}

// ResolveOwner validates a routines-once owner. An unknown agent id is
// ErrNotFound (the same 404 as the other agent surfaces); a `channel`
// owner is ErrNotFound ("channel not found"). agentExists may be nil, in
// which case agent existence is not checked.
func (s *Store) ResolveOwner(ctx context.Context, kind, id string) (Owner, error) {
	if kind == "" {
		return Owner{}, ErrInvalid("owner.kind is required")
	}
	if id == "" {
		return Owner{}, ErrInvalid("owner.id is invalid")
	}
	switch kind {
	case "agent":
		if s.agentExists != nil {
			exists, err := s.agentExists(ctx, id)
			if err != nil {
				return Owner{}, err
			}
			if !exists {
				return Owner{}, ErrNotFound("agent not found")
			}
		}
		return Owner{Kind: "agent", ID: id}, nil
	case "channel":
		return Owner{}, ErrNotFound("channel not found")
	default:
		return Owner{}, ErrInvalid("owner.kind is invalid")
	}
}

// onceRowColumns is the column list every read of the once surface
// selects (mirrors the Rust host's SELECT_COLUMNS).
const onceRowColumns = `routine_id, name, instruction, active, timezone, schedule_json, trigger_id,
	next_run_at, limit_policy, missed_policy, run_in, created_at, updated_at`

// onceRowSQL is the filter the listing applies: the codec's `onceRoutine`
// only accepts a `once` schedule, so a row updated to a released kind is
// kept but hidden.
const onceRowSQL = `json_extract(schedule_json, '$.kind') = 'once'`

// DueOnce returns the one-shot routines due at `now`: active agent-owned
// rows whose next run is at or before now, oldest first, capped at
// `limit`. Channel-owned rows are never due here: the Go host has no
// channel store or channel executor, and the once routes already refuse
// channel owners.
//
// The returned routines carry the owner as AgentID/BotID: the executor
// needs an agent to run the turn, and the once wire value carries no
// owner. This is the firing shape, not the wire shape — never serialize
// these into a response (the list/create/update paths use OnceFromRow
// directly, which leaves both fields unset).
//
// The Bun scheduler's `due` has no schedule-kind filter, so a one-shot
// whose instant passed is due like any other routine; the Rust host's
// tick only reads the recurring tables, so a one-shot stored there never
// fires. Go follows Bun: the scheduler fires due one-shots.
func (s *Store) DueOnce(ctx context.Context, now time.Time, limit int) ([]Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	if limit < 0 {
		limit = 0
	}
	nowText := now.UTC().Format("2006-01-02T15:04:05.000Z")
	rows, err := s.db.Query(ctx,
		`SELECT `+onceRowColumns+`, owner_kind, owner_id FROM projection_routine_once
		 WHERE active = 1 AND owner_kind = 'agent' AND next_run_at <= ? AND `+onceRowSQL+`
		 ORDER BY next_run_at LIMIT ?`,
		nowText, limit)
	if err != nil {
		if isNoSuchTable(err) {
			return []Routine{}, nil
		}
		return nil, err
	}
	out := make([]Routine, 0, len(rows))
	for _, row := range rows {
		if routine, ok := OnceFromRow(row); ok {
			ownerID := rowString(row, "owner_id")
			routine.AgentID = &ownerID
			routine.BotID = &ownerID
			out = append(out, routine)
		}
	}
	return out, nil
}

// RetireOnce deactivates a one-shot routine whose instant has passed:
// the scheduler calls this before firing it (Bun's `completeTrigger`),
// so a failing run can never make it fire again. The row stays for
// history and listing; only its `active` flips.
func (s *Store) RetireOnce(ctx context.Context, routineID string) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		`UPDATE projection_routine_once SET active = 0, updated_at = ? WHERE routine_id = ?`,
		nowRFC3339Millis(), routineID)
	if err != nil {
		return fmt.Errorf("routines: retire once routine: %w", err)
	}
	return nil
}

// ListOnce returns the owner's one-shot routines, newest first, capped
// at OnceListLimit. Rows updated to a released kind are hidden (they are
// kept, not deleted).
func (s *Store) ListOnce(ctx context.Context, owner Owner) ([]Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+onceRowColumns+` FROM projection_routine_once
		 WHERE owner_kind = ? AND owner_id = ? AND `+onceRowSQL+`
		 ORDER BY created_at DESC, routine_id DESC LIMIT ?`,
		owner.Kind, owner.ID, OnceListLimit)
	if err != nil {
		if isNoSuchTable(err) {
			return []Routine{}, nil
		}
		return nil, err
	}
	out := make([]Routine, 0, len(rows))
	for _, row := range rows {
		if routine, ok := OnceFromRow(row); ok {
			out = append(out, routine)
		}
	}
	return out, nil
}

// LoadOnce returns one one-shot routine of the owner, or ErrNotFound
// when unknown or owned by someone else. (A row of another owner is
// `not_found`, like an unknown one.)
func (s *Store) LoadOnce(ctx context.Context, owner Owner, routineID string) (Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return Routine{}, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+onceRowColumns+` FROM projection_routine_once
		 WHERE routine_id = ? AND owner_kind = ? AND owner_id = ? LIMIT 1`,
		routineID, owner.Kind, owner.ID)
	if err != nil {
		if isNoSuchTable(err) {
			return Routine{}, ErrNotFound("routine not found")
		}
		return Routine{}, err
	}
	if len(rows) == 0 {
		return Routine{}, ErrNotFound("routine not found")
	}
	routine, ok := OnceFromRow(rows[0])
	if !ok {
		return Routine{}, ErrNotFound("routine not found")
	}
	return routine, nil
}

// OnceInput is the create/update body of a one-shot routine. Pointer
// fields mean "supplied": a nil field keeps the stored value on update
// (and is required on create, except the policies, which default).
type OnceInput struct {
	Name         *string
	Instruction  *string
	Active       *bool
	Timezone     *string
	Schedule     json.RawMessage
	LimitPolicy  *string
	MissedPolicy *string
	RunIn        *string
}

// ownerOnceRows counts how many one-shot rows the owner already holds
// (the create cap).
func (s *Store) ownerOnceRows(ctx context.Context, owner Owner) (int64, error) {
	rows, err := s.db.Query(ctx,
		`SELECT COUNT(*) AS total FROM projection_routine_once
		 WHERE owner_kind = ? AND owner_id = ? AND `+onceRowSQL,
		owner.Kind, owner.ID)
	if err != nil {
		if isNoSuchTable(err) {
			return 0, nil
		}
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rowInt(rows[0], "total"), nil
}

// CreateOnce creates a one-shot routine and returns its wire value. The
// instant must be in the future (400 otherwise, via NextOccurrence) and
// the owner must stay under OnceListLimit. Mirrors the Rust host's once
// `create`.
func (s *Store) CreateOnce(ctx context.Context, owner Owner, input OnceInput) (Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return Routine{}, err
	}
	fields, err := onceCreateFields(input)
	if err != nil {
		return Routine{}, err
	}
	if len(input.Schedule) == 0 {
		return Routine{}, ErrInvalid("schedule is required")
	}
	scheduleRaw, err := DecodeSchedule(input.Schedule)
	if err != nil {
		return Routine{}, ErrInvalid("schedule is invalid")
	}
	schedule, err := CanonicalOnceSchedule(scheduleRaw)
	if err != nil {
		return Routine{}, err
	}
	next, err := NextOccurrence(schedule, fields.Timezone, time.Now().UTC())
	if err != nil {
		return Routine{}, ErrInvalid("%s", err.Error())
	}
	count, err := s.ownerOnceRows(ctx, owner)
	if err != nil {
		return Routine{}, err
	}
	if count >= OnceListLimit {
		return Routine{}, ErrInvalid("too many one-off routines")
	}
	routineID := newUUID()
	triggerID := newUUID()
	nowText := nowRFC3339Millis()
	nextText := next.UTC().Format("2006-01-02T15:04:05.000Z")
	scheduleJSON, _ := json.Marshal(schedule)
	activeInt := 0
	if fields.Active {
		activeInt = 1
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO projection_routine_once
			(routine_id, owner_kind, owner_id, name, instruction, active, timezone, schedule_json,
			 trigger_id, next_run_at, limit_policy, missed_policy, run_in, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		routineID, owner.Kind, owner.ID, fields.Name, fields.Instruction, activeInt,
		fields.Timezone, string(scheduleJSON), triggerID, nextText,
		fields.LimitPolicy, fields.MissedPolicy, fields.RunIn, nowText, nowText)
	if err != nil {
		return Routine{}, fmt.Errorf("routines: create once routine: %w", err)
	}
	loaded, err := s.LoadOnce(ctx, owner, routineID)
	if err == nil {
		s.MarkersWireStampOnce(ctx, owner, MarkerActionCreated, loaded)
	}
	return loaded, err
}

// onceFields is the validated field set of a once create/update.
type onceFields struct {
	Name         string
	Instruction  string
	Active       bool
	Timezone     string
	LimitPolicy  string
	MissedPolicy string
	RunIn        string
}

// onceCreateFields validates the once create body: name, instruction,
// active and timezone are required (the codec's required fields);
// policies default to wait/skip/chat.
func onceCreateFields(input OnceInput) (onceFields, error) {
	var fields onceFields
	if input.Active == nil {
		return fields, ErrInvalid("active is required")
	}
	fields.Active = *input.Active
	name, err := requiredOnceText(input.Name, "name", OnceNameLimit)
	if err != nil {
		return fields, err
	}
	fields.Name = name
	instruction, err := requiredOnceText(input.Instruction, "instruction", OnceInstructionLimit)
	if err != nil {
		return fields, err
	}
	fields.Instruction = instruction
	timezone, err := requiredOnceText(input.Timezone, "timezone", TimezoneLimit)
	if err != nil {
		return fields, err
	}
	fields.Timezone = timezone
	limitPolicy, err := policyOr(input.LimitPolicy, LimitPolicyWait, ValidateLimitPolicy)
	if err != nil {
		return fields, err
	}
	fields.LimitPolicy = limitPolicy
	missedPolicy, err := policyOr(input.MissedPolicy, MissedPolicySkip, ValidateMissedPolicy)
	if err != nil {
		return fields, err
	}
	fields.MissedPolicy = missedPolicy
	runIn, err := policyOr(input.RunIn, RunInChat, ValidateRunIn)
	if err != nil {
		return fields, err
	}
	fields.RunIn = runIn
	return fields, nil
}

func requiredOnceText(supplied *string, key string, max int) (string, error) {
	if supplied == nil {
		return "", ErrInvalid("%s is required", key)
	}
	text := strings.TrimSpace(*supplied)
	if text == "" {
		return "", ErrInvalid("%s is required", key)
	}
	if len([]rune(text)) > max {
		return "", ErrInvalid("%s is invalid", key)
	}
	return text, nil
}

// policyOr resolves an optional policy field: the supplied value when
// present (validated), the default otherwise.
func policyOr(supplied *string, def string, validate func(string) error) (string, error) {
	value := def
	if supplied != nil {
		value = *supplied
	}
	if err := validate(value); err != nil {
		return "", err
	}
	return value, nil
}

// UpdateOnce updates a one-shot routine and returns its wire value.
// Missing fields keep the stored value; a supplied schedule (or
// timezone) recomputes `nextRunAt`, and a `once` instant in the past is
// a 400. A supplied schedule may use any released kind (the row is then
// kept but hidden from the list). Mirrors the Rust host's once `update`.
func (s *Store) UpdateOnce(ctx context.Context, owner Owner, routineID string, input OnceInput) (Routine, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return Routine{}, err
	}
	existing, err := s.LoadOnce(ctx, owner, routineID)
	if err != nil {
		return Routine{}, err
	}
	pickText := func(supplied *string, storedValue string, max int, key string) (string, error) {
		if supplied == nil {
			return storedValue, nil
		}
		text := strings.TrimSpace(*supplied)
		if text == "" {
			return "", ErrInvalid("%s is required", key)
		}
		if len([]rune(text)) > max {
			return "", ErrInvalid("%s is invalid", key)
		}
		return text, nil
	}
	name, err := pickText(input.Name, existing.Name, OnceNameLimit, "name")
	if err != nil {
		return Routine{}, err
	}
	instruction, err := pickText(input.Instruction, existing.Instruction, OnceInstructionLimit, "instruction")
	if err != nil {
		return Routine{}, err
	}
	timezone, err := pickText(input.Timezone, existing.Timezone, TimezoneLimit, "timezone")
	if err != nil {
		return Routine{}, err
	}
	active := existing.Active
	if input.Active != nil {
		active = *input.Active
	}
	limitPolicy := LimitPolicyWait
	if existing.LimitPolicy != nil {
		limitPolicy = *existing.LimitPolicy
	}
	if input.LimitPolicy != nil {
		limitPolicy = *input.LimitPolicy
	}
	if err := ValidateLimitPolicy(limitPolicy); err != nil {
		return Routine{}, err
	}
	missedPolicy := MissedPolicySkip
	if existing.MissedPolicy != nil {
		missedPolicy = *existing.MissedPolicy
	}
	if input.MissedPolicy != nil {
		missedPolicy = *input.MissedPolicy
	}
	if err := ValidateMissedPolicy(missedPolicy); err != nil {
		return Routine{}, err
	}
	runIn := RunInChat
	if existing.RunIn != nil {
		runIn = *existing.RunIn
	}
	if input.RunIn != nil {
		runIn = *input.RunIn
	}
	if err := ValidateRunIn(runIn); err != nil {
		return Routine{}, err
	}

	scheduleGiven := len(input.Schedule) > 0
	timezoneGiven := input.Timezone != nil
	var schedule map[string]any
	if scheduleGiven {
		decoded, err := DecodeSchedule(input.Schedule)
		if err != nil {
			return Routine{}, ErrInvalid("schedule is invalid")
		}
		validated, err := AnySchedule(decoded)
		if err != nil {
			return Routine{}, err
		}
		schedule = validated
	} else {
		schedule = existing.Trigger.Schedule
	}
	var nextText string
	if scheduleGiven || timezoneGiven {
		next, err := NextOccurrence(schedule, timezone, time.Now().UTC())
		if err != nil {
			return Routine{}, ErrInvalid("%s", err.Error())
		}
		nextText = next.UTC().Format("2006-01-02T15:04:05.000Z")
	} else if existing.Trigger.NextRunAt != nil {
		nextText = *existing.Trigger.NextRunAt
	}
	scheduleJSON, _ := json.Marshal(schedule)
	triggerID := existing.Trigger.ID
	createdAt := nowRFC3339Millis()
	if existing.CreatedAt != nil {
		createdAt = *existing.CreatedAt
	}
	activeInt := 0
	if active {
		activeInt = 1
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO projection_routine_once
			(routine_id, owner_kind, owner_id, name, instruction, active, timezone, schedule_json,
			 trigger_id, next_run_at, limit_policy, missed_policy, run_in, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(routine_id) DO UPDATE SET
			name = excluded.name, instruction = excluded.instruction, active = excluded.active,
			timezone = excluded.timezone, schedule_json = excluded.schedule_json,
			next_run_at = excluded.next_run_at, limit_policy = excluded.limit_policy,
			missed_policy = excluded.missed_policy, run_in = excluded.run_in,
			updated_at = excluded.updated_at`,
		routineID, owner.Kind, owner.ID, name, instruction, activeInt, timezone,
		string(scheduleJSON), triggerID, nextText, limitPolicy, missedPolicy, runIn,
		createdAt, nowRFC3339Millis())
	if err != nil {
		return Routine{}, fmt.Errorf("routines: update once routine: %w", err)
	}
	loaded, err := s.LoadOnce(ctx, owner, routineID)
	if err == nil {
		s.MarkersWireStampOnce(ctx, owner, MarkerActionUpdated, loaded)
	}
	return loaded, err
}
