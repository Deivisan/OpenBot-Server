package teamapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// RoutinesRecurringStore is the recurring surface the baseline routines
// routes call: list/save/delete plus run history. It is the
// *routines.Store itself; the interface keeps the attach point honest
// about what the routes need.
type RoutinesRecurringStore interface {
	ListRoutines(ctx context.Context, agentID string) ([]routines.Routine, error)
	SaveRoutine(ctx context.Context, agentID, routineID string, input routines.RoutineInput) (routines.Routine, error)
	DeleteRoutine(ctx context.Context, agentID, routineID string) error
	ListRuns(ctx context.Context, agentID, routineID string, limit int) ([]routines.RoutineRun, error)
}

// WithRoutinesRecurring attaches the routines store to the five baseline
// recurring routes (GET/POST /v1/agents/{id}/routines, PATCH/DELETE
// /v1/agents/{id}/routines/{routine_id} and GET .../runs). Call it once
// at startup, after NewRouter, with the live store. Until it is called
// the routes answer an honest 400. The sweep matches method+pattern
// because GET/POST share one pattern and PATCH/DELETE share the other.
// No capability is announced: the recurring routines routes are
// baseline routes, like the routines test route (WithRoutinesTest).
//
// onChanged, when set, fires after a successful create, update or
// delete with the agent id (the `routines-changed` event; the daemon
// emits it to the bridge). It never fires when the store write fails.
func (r *Router) WithRoutinesRecurring(s RoutinesRecurringStore, onChanged func(agentID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch {
		case r.routes[i].Method == "GET" && r.routes[i].Pattern == "/v1/agents/{id}/routines":
			r.routes[i].Handler = listRecurringRoutines(s)
		case r.routes[i].Method == "POST" && r.routes[i].Pattern == "/v1/agents/{id}/routines":
			r.routes[i].Handler = createRecurringRoutine(s, onChanged)
		case r.routes[i].Method == "PATCH" && r.routes[i].Pattern == "/v1/agents/{id}/routines/{routine_id}":
			r.routes[i].Handler = updateRecurringRoutine(s, onChanged)
		case r.routes[i].Method == "DELETE" && r.routes[i].Pattern == "/v1/agents/{id}/routines/{routine_id}":
			r.routes[i].Handler = deleteRecurringRoutine(s, onChanged)
		case r.routes[i].Method == "GET" && r.routes[i].Pattern == "/v1/agents/{id}/routines/{routine_id}/runs":
			r.routes[i].Handler = listRecurringRoutineRuns(s)
		}
	}
}

// recurringAgentID extracts and validates the {id} path agent.
func recurringAgentID(req Request) (string, error) {
	agentID := req.Params["id"]
	if !validIdentifier(agentID) {
		return "", errInvalid("invalid agentId")
	}
	return agentID, nil
}

// recurringRoutineID extracts and validates the {routine_id} path id.
func recurringRoutineID(req Request) (string, error) {
	routineID := req.Params["routine_id"]
	if !validIdentifier(routineID) {
		return "", errInvalid("invalid routineId")
	}
	return routineID, nil
}

// decodeRecurringInput decodes the shared create/update fields of a
// recurring routine body. Absent or null reads as unset (the once
// decoders' rule); the store validates the values.
func decodeRecurringInput(raw map[string]json.RawMessage) (routines.RoutineInput, error) {
	name, err := decodeOnceString(raw, "name")
	if err != nil {
		return routines.RoutineInput{}, err
	}
	instruction, err := decodeOnceString(raw, "instruction")
	if err != nil {
		return routines.RoutineInput{}, err
	}
	active, err := decodeOnceBool(raw, "active")
	if err != nil {
		return routines.RoutineInput{}, err
	}
	timezone, err := decodeOnceString(raw, "timezone")
	if err != nil {
		return routines.RoutineInput{}, err
	}
	schedule, err := decodeOnceSchedule(raw)
	if err != nil {
		return routines.RoutineInput{}, err
	}
	limitPolicy, missedPolicy, runIn, err := decodeOncePolicies(raw)
	if err != nil {
		return routines.RoutineInput{}, err
	}
	return routines.RoutineInput{
		Name: name, Instruction: instruction, Active: active,
		Timezone: timezone, Schedule: schedule,
		LimitPolicy: limitPolicy, MissedPolicy: missedPolicy, RunIn: runIn,
	}, nil
}

// checkRecurringTextLimits enforces the v1 codec's UTF-16 bounds on the
// raw strings (name 80, instruction 100000, timezone 128 — the routines
// package's OnceNameLimit/OnceInstructionLimit/TimezoneLimit). Astral
// runes count twice, and the store's own rune bounds are looser, so
// this handler check is what rejects e.g. 41 astral runes (82 UTF-16
// units) as a name.
func checkRecurringTextLimits(input routines.RoutineInput) error {
	if input.Name != nil && utf16Len(*input.Name) > routines.OnceNameLimit {
		return errInvalid("name is too long")
	}
	if input.Instruction != nil && utf16Len(*input.Instruction) > routines.OnceInstructionLimit {
		return errInvalid("instruction is too long")
	}
	if input.Timezone != nil && utf16Len(*input.Timezone) > routines.TimezoneLimit {
		return errInvalid("timezone is too long")
	}
	return nil
}

// checkRecurringSchedule rejects a `once` schedule on the recurring
// surface: one-shots belong to the routines-once routes. The store
// rejects it too; the handler check keeps the answer a 400 before any
// write is attempted.
func checkRecurringSchedule(schedule json.RawMessage) error {
	if len(schedule) == 0 {
		return nil
	}
	decoded, err := routines.DecodeSchedule(schedule)
	if err != nil {
		return errInvalid("schedule is invalid")
	}
	if routines.ScheduleKind(decoded) == "once" {
		return errInvalid("schedule.kind is invalid")
	}
	return nil
}

// listRecurringRoutines serves GET /v1/agents/{id}/routines -> 200 with
// the agent's recurring routines as a pure array (never null). Rows
// whose schedule is `once` are excluded three times over: the store
// SQL filters them (`json_extract`), the wire builder drops them
// (RoutineFromRow), and this handler filters again defensively.
func listRecurringRoutines(s RoutinesRecurringStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := recurringAgentID(req)
		if err != nil {
			return Result{}, err
		}
		found, err := s.ListRoutines(ctx, agentID)
		if err != nil {
			return Result{}, routineError(err)
		}
		out := make([]routines.Routine, 0, len(found))
		for _, routine := range found {
			if routines.ScheduleKind(routine.Trigger.Schedule) != "once" {
				out = append(out, routine)
			}
		}
		return Result{Status: http.StatusOK, Body: out}, nil
	}
}

// createRecurringRoutine serves POST /v1/agents/{id}/routines
// `{name, instruction, active, timezone, schedule, limitPolicy?,
// missedPolicy?, runIn?}` -> 201 with the created routine. `active` is
// required (the Bun parseCreateRoutine rule; the store alone would
// default it to true). Any other key — `checkScript` included, this
// host has no such capability — is unexpected.
func createRecurringRoutine(s RoutinesRecurringStore, onChanged func(agentID string)) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := recurringAgentID(req)
		if err != nil {
			return Result{}, err
		}
		raw, err := decodeTurnBody(req.Body,
			[]string{"name", "instruction", "active", "timezone", "schedule"},
			[]string{"limitPolicy", "missedPolicy", "runIn"})
		if err != nil {
			return Result{}, err
		}
		input, err := decodeRecurringInput(raw)
		if err != nil {
			return Result{}, err
		}
		// Present-but-null reads as unset in the decoders; the
		// required fields must carry real values.
		if input.Name == nil {
			return Result{}, errInvalid("name is required")
		}
		if input.Instruction == nil {
			return Result{}, errInvalid("instruction is required")
		}
		if input.Active == nil {
			return Result{}, errInvalid("active is required")
		}
		if input.Timezone == nil {
			return Result{}, errInvalid("timezone is required")
		}
		if len(input.Schedule) == 0 {
			return Result{}, errInvalid("schedule is required")
		}
		if err := checkRecurringTextLimits(input); err != nil {
			return Result{}, err
		}
		if err := checkRecurringSchedule(input.Schedule); err != nil {
			return Result{}, err
		}
		routine, err := s.SaveRoutine(ctx, agentID, "", input)
		if err != nil {
			return Result{}, routineError(err)
		}
		if onChanged != nil {
			onChanged(agentID)
		}
		return Result{Status: http.StatusCreated, Body: routine}, nil
	}
}

// updateRecurringRoutine serves PATCH
// /v1/agents/{id}/routines/{routine_id} with any subset of the create
// fields -> 200 with the updated routine. Missing (or null) fields keep
// the stored value; an empty-effective body is a 400. An unknown
// routine — or a `once` row, which the recurring wire cannot carry —
// is 404 through the store. `timezone` is accepted and honoured: the
// v1 codec lists it among the update options (the Bun parser ignores
// it; the Go store applies it and recomputes the next run).
func updateRecurringRoutine(s RoutinesRecurringStore, onChanged func(agentID string)) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := recurringAgentID(req)
		if err != nil {
			return Result{}, err
		}
		routineID, err := recurringRoutineID(req)
		if err != nil {
			return Result{}, err
		}
		body := req.Body
		if len(bytes.TrimSpace(body)) == 0 {
			body = json.RawMessage("{}")
		}
		raw, err := decodeTurnBody(body, nil,
			[]string{"name", "instruction", "active", "timezone", "schedule", "limitPolicy", "missedPolicy", "runIn"})
		if err != nil {
			return Result{}, err
		}
		input, err := decodeRecurringInput(raw)
		if err != nil {
			return Result{}, err
		}
		if input.Name == nil && input.Instruction == nil && input.Active == nil &&
			input.Timezone == nil && len(input.Schedule) == 0 &&
			input.LimitPolicy == nil && input.MissedPolicy == nil && input.RunIn == nil {
			return Result{}, errInvalid("A routine update is required")
		}
		if err := checkRecurringTextLimits(input); err != nil {
			return Result{}, err
		}
		if err := checkRecurringSchedule(input.Schedule); err != nil {
			return Result{}, err
		}
		routine, err := s.SaveRoutine(ctx, agentID, routineID, input)
		if err != nil {
			return Result{}, routineError(err)
		}
		if onChanged != nil {
			onChanged(agentID)
		}
		return Result{Status: http.StatusOK, Body: routine}, nil
	}
}

// deleteRecurringRoutine serves DELETE
// /v1/agents/{id}/routines/{routine_id} -> 204. The store delete is
// idempotent (an unknown routine still succeeds), so the hook fires on
// every successful delete: the store does not report whether a row
// existed.
func deleteRecurringRoutine(s RoutinesRecurringStore, onChanged func(agentID string)) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := recurringAgentID(req)
		if err != nil {
			return Result{}, err
		}
		routineID, err := recurringRoutineID(req)
		if err != nil {
			return Result{}, err
		}
		if err := s.DeleteRoutine(ctx, agentID, routineID); err != nil {
			return Result{}, routineError(err)
		}
		if onChanged != nil {
			onChanged(agentID)
		}
		return Result{Status: http.StatusNoContent, Body: nil}, nil
	}
}

// listRecurringRoutineRuns serves GET
// /v1/agents/{id}/routines/{routine_id}/runs -> 200 with the run
// history as a pure array (never null), newest first. `?limit=` is
// validated here (default 50, integer 1..100) before the store clamps
// it to its own 200 ceiling.
func listRecurringRoutineRuns(s RoutinesRecurringStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := recurringAgentID(req)
		if err != nil {
			return Result{}, err
		}
		routineID, err := recurringRoutineID(req)
		if err != nil {
			return Result{}, err
		}
		limit := 50
		if raw := req.Query.Get("limit"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 1 || value > 100 {
				return Result{}, errInvalid("limit is invalid")
			}
			limit = value
		}
		runs, err := s.ListRuns(ctx, agentID, routineID, limit)
		if err != nil {
			return Result{}, routineError(err)
		}
		if runs == nil {
			runs = []routines.RoutineRun{}
		}
		return Result{Status: http.StatusOK, Body: runs}, nil
	}
}
