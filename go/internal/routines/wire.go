package routines

import (
	"encoding/json"
	"strconv"
)

// Trigger is the `trigger` object of a routine wire value.
type Trigger struct {
	ID        string         `json:"id"`
	RoutineID string         `json:"routineId"`
	Schedule  map[string]any `json:"schedule"`
	NextRunAt *string        `json:"nextRunAt"`
	CreatedAt *string        `json:"createdAt"`
	UpdatedAt *string        `json:"updatedAt"`
}

// Routine is one routine in wire shape. AgentID/BotID are present for
// recurring routines and absent for one-shots (the once wire carries no
// owner: the client adds the owner it asked for). LimitPolicy,
// MissedPolicy and RunIn are present only when the stored value is
// non-empty. CreatedAt/UpdatedAt (and the trigger's timestamps) are the
// empty string when the row has none (contract requires strings).
type Routine struct {
	ID           string  `json:"id"`
	AgentID      *string `json:"agentId,omitempty"`
	BotID        *string `json:"botId,omitempty"`
	Name         string  `json:"name"`
	Instruction  string  `json:"instruction"`
	Active       bool    `json:"active"`
	Timezone     string  `json:"timezone"`
	Trigger      Trigger `json:"trigger"`
	LimitPolicy  *string `json:"limitPolicy,omitempty"`
	MissedPolicy *string `json:"missedPolicy,omitempty"`
	RunIn        *string `json:"runIn,omitempty"`
	CreatedAt    *string `json:"createdAt"`
	UpdatedAt    *string `json:"updatedAt"`
}

// Missed is the `missed` object of a run wire value, present only when
// the run missed at least one occurrence.
type Missed struct {
	Count int     `json:"count"`
	Until *string `json:"until"`
}

// RoutineRun is one routine run in wire shape. TriggerID, DeliveryID,
// Error and the timestamp fields are null when the row has none; Source
// and Missed are absent when they do not apply.
type RoutineRun struct {
	ID           string  `json:"id"`
	AgentID      *string `json:"agentId"`
	BotID        *string `json:"botId"`
	RoutineID    *string `json:"routineId"`
	TriggerID    *string `json:"triggerId"`
	Kind         *string `json:"kind"`
	ScheduledFor *string `json:"scheduledFor"`
	RoutineName  *string `json:"routineName"`
	Instruction  *string `json:"instruction"`
	Status       *string `json:"status"`
	Error        *string `json:"error"`
	CreatedAt    *string `json:"createdAt"`
	UpdatedAt    *string `json:"updatedAt"`
	DeliveryID   *string `json:"deliveryId"`
	Source       *string `json:"source,omitempty"`
	Missed       *Missed `json:"missed,omitempty"`
}

// row helpers: the store returns rows as column-name maps (see
// internal/store DB.Query); TEXT comes back as string, INTEGER as int64.

func rowString(row map[string]any, col string) string {
	switch v := row[col].(type) {
	case nil:
		return ""
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatInt(int64(v), 10)
	default:
		return ""
	}
}

func rowStringPtr(row map[string]any, col string) *string {
	if row[col] == nil {
		return nil
	}
	s := rowString(row, col)
	return &s
}

func rowInt(row map[string]any, col string) int64 {
	switch v := row[col].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case string:
		n := int64(0)
		for _, c := range v {
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int64(c-'0')
		}
		return n
	default:
		return 0
	}
}

// RoutineFromRow builds the recurring wire value of one joined
// routines+triggers row. It returns false (no value) when the row cannot
// be a recurring routine: a missing/empty trigger, or a `once` schedule
// (one-shots live on `routines-once/*` only — a `once` row leaking into
// the recurring list poisons the client's validator, see
// `docs/device-bugs-2026-12-08.md` #4). It mirrors the Rust host's
// `routine_wire` (`crates/openbot-core/src/rpc_shared.rs`).
//
// The wire emits both `botId` and `agentId`: the client projects routines
// onto `["id","botId",...]` and rejects the whole response when `botId`
// is absent (device-bugs #3). Name/instruction are taken raw — the save
// path already bounds them (name ≤120 chars, instruction ≤4000).
func RoutineFromRow(row map[string]any) (Routine, bool) {
	id := rowString(row, "routine_id")
	agentID := rowString(row, "agent_id")
	name := rowString(row, "name")
	instruction := rowString(row, "instruction")
	timezone := rowString(row, "timezone")
	if id == "" || agentID == "" || name == "" || instruction == "" || timezone == "" {
		return Routine{}, false
	}
	scheduleJSON := rowString(row, "schedule_json")
	schedule, err := DecodeSchedule([]byte(scheduleJSON))
	if err != nil {
		// An unreadable schedule decodes as the default, like the Rust host.
		schedule = map[string]any{"kind": "daily", "time": "09:00"}
	}
	triggerID := rowString(row, "trigger_id")
	if triggerID == "" || ScheduleKind(schedule) == "once" {
		return Routine{}, false
	}
	routine := Routine{
		ID:          id,
		AgentID:     &agentID,
		BotID:       &agentID,
		Name:        name,
		Instruction: instruction,
		Active:      rowInt(row, "active") != 0,
		Timezone:    timezone,
		Trigger: Trigger{
			ID:        triggerID,
			RoutineID: id,
			Schedule:  schedule,
			NextRunAt: rowStringPtr(row, "next_run_at"),
			CreatedAt: rowStringPtr(row, "trigger_created_at"),
			UpdatedAt: rowStringPtr(row, "trigger_updated_at"),
		},
		CreatedAt: rowStringPtr(row, "created_at"),
		UpdatedAt: rowStringPtr(row, "updated_at"),
	}
	for key, col := range map[string]string{
		"limitPolicy": "limit_policy", "missedPolicy": "missed_policy", "runIn": "run_in",
	} {
		if value := rowString(row, col); value != "" {
			v := value
			switch key {
			case "limitPolicy":
				routine.LimitPolicy = &v
			case "missedPolicy":
				routine.MissedPolicy = &v
			case "runIn":
				routine.RunIn = &v
			}
		}
	}
	return routine, true
}

// OnceFromRow builds the one-shot wire value of one
// `projection_routine_once` row. It returns false when the row has no id
// or no readable schedule. The wire carries no `agentId`/`channelId`:
// the client adds the owner it asked for. Name/instruction are truncated
// by characters (the Rust host's `truncate_chars`), and the policies are
// present only when non-empty. Mirrors the Rust host's once
// `routine_wire` (`crates/openbot-features-b/src/routines_once.rs`).
func OnceFromRow(row map[string]any) (Routine, bool) {
	id := rowString(row, "routine_id")
	if id == "" {
		return Routine{}, false
	}
	schedule, err := DecodeSchedule([]byte(rowString(row, "schedule_json")))
	if err != nil {
		return Routine{}, false
	}
	// A once row whose schedule kind is no longer "once" (e.g. updated to
	// a recurring kind) is not a once routine: hide it from the once
	// surface, so LoadOnce/UpdateOnce answer not_found.
	if ScheduleKind(schedule) != "once" {
		return Routine{}, false
	}
	triggerID := rowString(row, "trigger_id")
	if triggerID == "" {
		triggerID = id
	}
	routine := Routine{
		ID:          id,
		Name:        truncateUTF16(rowString(row, "name"), OnceNameLimit),
		Instruction: truncateUTF16(rowString(row, "instruction"), OnceInstructionLimit),
		Active:      rowInt(row, "active") != 0,
		Timezone:    truncateUTF16(rowString(row, "timezone"), TimezoneLimit),
		Trigger: Trigger{
			ID:        triggerID,
			RoutineID: id,
			Schedule:  schedule,
			NextRunAt: truncatePtr(rowStringPtr(row, "next_run_at"), TimestampLimit),
			CreatedAt: truncatePtr(rowStringPtr(row, "created_at"), TimestampLimit),
			UpdatedAt: truncatePtr(rowStringPtr(row, "updated_at"), TimestampLimit),
		},
		CreatedAt: truncatePtr(rowStringPtr(row, "created_at"), TimestampLimit),
		UpdatedAt: truncatePtr(rowStringPtr(row, "updated_at"), TimestampLimit),
	}
	for key, col := range map[string]string{
		"limitPolicy": "limit_policy", "missedPolicy": "missed_policy", "runIn": "run_in",
	} {
		if value := rowString(row, col); value != "" {
			v := value
			switch key {
			case "limitPolicy":
				routine.LimitPolicy = &v
			case "missedPolicy":
				routine.MissedPolicy = &v
			case "runIn":
				routine.RunIn = &v
			}
		}
	}
	return routine, true
}

func truncatePtr(s *string, max int) *string {
	// Contract timestamps are required strings (ipc-routines):
	// a null here fails the client's whole-list decode, so an
	// absent column coerces to "" rather than JSON null.
	v := ""
	if s != nil {
		v = truncateUTF16(*s, max)
	}
	return &v
}

// RunFromRow builds the wire value of one `projection_routine_runs` row.
// It returns false when the row has no run id. Mirrors the Rust host's
// `routine_run_wire`: `botId` and `agentId` both carry the agent,
// `triggerId`/`deliveryId` are null when absent, `source` appears only
// when stored, and `missed` appears only when the missed count is ≥ 1.
func RunFromRow(row map[string]any) (RoutineRun, bool) {
	id := rowString(row, "run_id")
	if id == "" {
		return RoutineRun{}, false
	}
	run := RoutineRun{
		ID:           id,
		AgentID:      rowStringPtr(row, "agent_id"),
		BotID:        rowStringPtr(row, "agent_id"),
		RoutineID:    rowStringPtr(row, "routine_id"),
		TriggerID:    rowStringPtr(row, "trigger_id"),
		Kind:         rowStringPtr(row, "run_kind"),
		ScheduledFor: rowStringPtr(row, "scheduled_for"),
		RoutineName:  rowStringPtr(row, "routine_name"),
		Instruction:  rowStringPtr(row, "instruction"),
		Status:       rowStringPtr(row, "status"),
		Error:        rowStringPtr(row, "error"),
		CreatedAt:    rowStringPtr(row, "created_at"),
		UpdatedAt:    rowStringPtr(row, "updated_at"),
		DeliveryID:   rowStringPtr(row, "delivery_id"),
		Source:       rowStringPtr(row, "run_source"),
	}
	if count := rowInt(row, "missed_count"); count >= 1 {
		run.Missed = &Missed{Count: int(count), Until: rowStringPtr(row, "missed_until")}
	}
	return run, true
}

// MarshalRoutine renders a wire Routine as JSON (used by the dispatcher
// at wiring time; the package itself never serves HTTP).
func MarshalRoutine(routine Routine) ([]byte, error) {
	return json.Marshal(routine)
}

// MarshalRun renders a wire RoutineRun as JSON.
func MarshalRun(run RoutineRun) ([]byte, error) {
	return json.Marshal(run)
}
