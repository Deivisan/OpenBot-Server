package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Channel settings surfaces (inventory §6 channels area, baseline
// group): the CHANNEL_ROUTES settings family the channels lane
// deferred — per-channel memories (list/create/update/delete/clear)
// and per-channel routines (list/create/update/delete/test/runs) —
// over the ChannelStore extensions in channel_settings_store.go
// (Bun migration 0019 tables).
//
// Wire shapes follow the pinned channels-v1 contract
// (channelSettingsRequest/channelSettingsResponse): every route is
// POST, identifiers are the contract `identifier`, memory text is
// string(500), routine name/instruction/timezone are
// string(80)/string(100000)/string(128), and a supplied schedule
// must be a released one (requireReleasedSchedule: a valid schedule
// whose kind is not `once`). Status codes mirror the Bun route
// (route-channels.ts routeChannelSettings): memories create 201,
// update 200, delete/clear 204; routines create 201, update 200,
// delete 204, test 201, runs 200.
//
// Visibility mirrors Bun requireVisibleChannel through the channels
// precedent (channelVisibleTo): an unknown channel, or one whose
// members are all hidden for a non-admin peer, answers 404
// `not_found` on every route here. The local socket and admins see
// all channels.
//
// Announce policy (route + producer + test, or nothing):
//   - No capability is announced by this attach. channels-v1.ts has
//     no capability constant of its own for these routes — in Bun
//     the whole surface rides the channel-chats-v1 gate, which on
//     this host WithChannelsSend already announces (with the send
//     producer) over the list/read/command/delete routes. Mixing
//     the settings routes into that def would re-gate them on the
//     send attach order, so they ride as baseline routes like the
//     recurring-routines REST surface does. Validate is unaffected.
//   - The routine test route is the one partial surface: firing a
//     test issues a channel command (Bun ChannelRoutineScheduler
//     .test -> channels.command), whose producer is the channels
//     send lane. Until a TestRunner is wired the route validates
//     channel and routine, then answers an honest 400 `unsupported`
//     — the same posture channels.go keeps for the deferred task
//     commands. The seam (ChannelRoutineTestRunner) is the exact
//     shape a runner over the ChannelProducer plugs into.
//
// Deliberately not here: the channel routine scheduler itself (due
// firing, missed-occurrence collapse, usage-limit skips, webhook
// triggers), the automatic memory writers (channel tools saving
// facts from turns), and the `channel-*-changed` bridge events
// beyond the hooks below — the coordinator emits those from
// OnMemoriesChanged/OnRoutinesChanged, like the agent memories and
// recurring routines hooks.

// ChannelRoutineTestRunner is the seam the routine test route calls
// when a producer is wired: it fires one manual test run of the
// routine and returns the run (Bun ChannelRoutineScheduler.test).
// The daemon adapts the channel producer onto it; a nil runner
// keeps the route at its honest 400.
type ChannelRoutineTestRunner interface {
	TestChannelRoutine(ctx context.Context, channelID, routineID string) (ChannelRoutineRun, error)
}

// ChannelSettingsDeps is the attach surface for WithChannelSettings.
// Store is the same *ChannelStore WithChannels received.
// OnMemoriesChanged, when set, fires after a successful memory
// create/update/delete and after a clear that removed rows (the
// `channel-memories-changed` event). OnRoutinesChanged, when set,
// fires after a successful routine create/update/delete/test (the
// `channel-routines-changed` event). Neither fires when the store
// write fails.
type ChannelSettingsDeps struct {
	Store             *ChannelStore
	TestRunner        ChannelRoutineTestRunner
	OnMemoriesChanged func(channelID string)
	OnRoutinesChanged func(channelID string)
}

// Channel settings route paths (CHANNEL_ROUTES settings family).
const (
	ChannelMemoriesRoute      = "/v1/channels/memories"
	ChannelMemoryCreateRoute  = "/v1/channels/memories/create"
	ChannelMemoryUpdateRoute  = "/v1/channels/memories/update"
	ChannelMemoryDeleteRoute  = "/v1/channels/memories/delete"
	ChannelMemoryClearRoute   = "/v1/channels/memories/clear"
	ChannelRoutinesRoute      = "/v1/channels/routines"
	ChannelRoutineCreateRoute = "/v1/channels/routines/create"
	ChannelRoutineUpdateRoute = "/v1/channels/routines/update"
	ChannelRoutineDeleteRoute = "/v1/channels/routines/delete"
	ChannelRoutineTestRoute   = "/v1/channels/routines/test"
	ChannelRoutineRunsRoute   = "/v1/channels/routines/runs"
)

// WithChannelSettings attaches the channel memories/routines routes
// over the channel store. Call it once at startup, after
// WithChannels, with the same *ChannelStore. Until it is called the
// routes do not exist (404) — the attach-or-absent shape of
// WithChannels. It announces nothing (see the file header).
func (r *Router) WithChannelSettings(deps ChannelSettingsDeps) {
	if deps.Store == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, route := range r.routes {
		if route.Pattern == ChannelMemoriesRoute {
			return
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: ChannelMemoriesRoute, Handler: listChannelMemories(deps)},
		Route{Method: "POST", Pattern: ChannelMemoryCreateRoute, Handler: createChannelMemory(deps)},
		Route{Method: "POST", Pattern: ChannelMemoryUpdateRoute, Handler: updateChannelMemory(deps)},
		Route{Method: "POST", Pattern: ChannelMemoryDeleteRoute, Handler: deleteChannelMemory(deps)},
		Route{Method: "POST", Pattern: ChannelMemoryClearRoute, Handler: clearChannelMemories(deps)},
		Route{Method: "POST", Pattern: ChannelRoutinesRoute, Handler: listChannelRoutinesHandler(deps)},
		Route{Method: "POST", Pattern: ChannelRoutineCreateRoute, Handler: createChannelRoutine(deps)},
		Route{Method: "POST", Pattern: ChannelRoutineUpdateRoute, Handler: updateChannelRoutine(deps)},
		Route{Method: "POST", Pattern: ChannelRoutineDeleteRoute, Handler: deleteChannelRoutineHandler(deps)},
		Route{Method: "POST", Pattern: ChannelRoutineTestRoute, Handler: testChannelRoutine(deps)},
		Route{Method: "POST", Pattern: ChannelRoutineRunsRoute, Handler: listChannelRoutineRuns(deps)},
	)
}

// requireChannelSettingsChannel resolves the addressed channel for
// one settings route: unknown or viewer-invisible answers
// ErrChannelNotFound (404), the channels.go precedent.
func requireChannelSettingsChannel(ctx context.Context, deps ChannelSettingsDeps, req Request, channelID string) error {
	channel, found, err := deps.Store.Get(ctx, channelID)
	if err != nil {
		return err
	}
	if !found || !channelVisibleTo(req, channel) {
		return ErrChannelNotFound
	}
	return nil
}

func (d ChannelSettingsDeps) memoriesChanged(channelID string) {
	if d.OnMemoriesChanged != nil {
		d.OnMemoriesChanged(channelID)
	}
}

func (d ChannelSettingsDeps) routinesChanged(channelID string) {
	if d.OnRoutinesChanged != nil {
		d.OnRoutinesChanged(channelID)
	}
}

// mapChannelMemoryErr maps store errors onto dispatcher errors: the
// channel limit carries its Bun text as a 400, everything else
// rides the agent-memories mapping (gone -> 404 not_found, text
// failures -> 400 with the Bun message).
func mapChannelMemoryErr(err error) error {
	var limitErr *channelMemoryLimitError
	if errors.As(err, &limitErr) {
		return errInvalid(limitErr.Error())
	}
	return mapAgentMemoryErr(err)
}

// decodeChannelSettingsChannel extracts and validates the channelId
// every settings route carries.
func decodeChannelSettingsChannel(raw map[string]json.RawMessage) (string, error) {
	return decodeChannelIdentifier(raw["channelId"], "channelId")
}

// --- memories ---------------------------------------------------------------

// listChannelMemories serves POST /v1/channels/memories
// `{channelId}` -> the channel's memories, newest first.
func listChannelMemories(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelSettingsChannel(raw)
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		memories, err := deps.Store.ListChannelMemories(ctx, channelID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: memories}, nil
	}
}

// createChannelMemory serves POST /v1/channels/memories/create
// `{channelId, text}` -> 201 the saved memory (an existing text
// returns that fact, still 201).
func createChannelMemory(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId", "text"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelSettingsChannel(raw)
		if err != nil {
			return Result{}, err
		}
		text, err := decodeChannelText(raw["text"], "text", AgentMemoryTextMax)
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		memory, err := deps.Store.CreateChannelMemory(ctx, channelID, text)
		if err != nil {
			return Result{}, mapChannelMemoryErr(err)
		}
		deps.memoriesChanged(channelID)
		return Result{Status: http.StatusCreated, Body: memory}, nil
	}
}

// updateChannelMemory serves POST /v1/channels/memories/update
// `{channelId, memoryId, text}` -> 200 the updated memory.
func updateChannelMemory(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId", "memoryId", "text"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelSettingsChannel(raw)
		if err != nil {
			return Result{}, err
		}
		memoryID, err := decodeChannelIdentifier(raw["memoryId"], "memoryId")
		if err != nil {
			return Result{}, err
		}
		text, err := decodeChannelText(raw["text"], "text", AgentMemoryTextMax)
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		memory, err := deps.Store.UpdateChannelMemory(ctx, channelID, memoryID, text)
		if err != nil {
			return Result{}, mapChannelMemoryErr(err)
		}
		deps.memoriesChanged(channelID)
		return Result{Status: http.StatusOK, Body: memory}, nil
	}
}

// deleteChannelMemory serves POST /v1/channels/memories/delete
// `{channelId, memoryId}` -> 204. An unknown memory answers 404
// (Bun surfaces its gone error; the host's consistent not_found
// replaces it, the agent-memories deviation).
func deleteChannelMemory(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId", "memoryId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelSettingsChannel(raw)
		if err != nil {
			return Result{}, err
		}
		memoryID, err := decodeChannelIdentifier(raw["memoryId"], "memoryId")
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		deleted, err := deps.Store.DeleteChannelMemory(ctx, channelID, memoryID)
		if err != nil {
			return Result{}, mapChannelMemoryErr(err)
		}
		if !deleted {
			return Result{}, errNotFound("memory not found")
		}
		deps.memoriesChanged(channelID)
		return Result{Status: http.StatusNoContent}, nil
	}
}

// clearChannelMemories serves POST /v1/channels/memories/clear
// `{channelId}` -> 204 (all of the channel's memories removed; the
// changed hook fires only when something was removed).
func clearChannelMemories(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelSettingsChannel(raw)
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		count, err := deps.Store.ClearChannelMemories(ctx, channelID)
		if err != nil {
			return Result{}, mapChannelMemoryErr(err)
		}
		if count > 0 {
			deps.memoriesChanged(channelID)
		}
		return Result{Status: http.StatusNoContent}, nil
	}
}

// --- released schedule validation -------------------------------------------
//
// Bun routeChannelSettings answers requireReleasedSchedule on
// create/update (400 "The routine schedule is invalid.") and
// filters the list to released schedules. Released means a valid
// RoutineSchedule (ipc-routines isRoutineSchedule) whose kind is
// not `once`; channel one-shots ride routines-once instead, so a
// stored `once` row is hidden from this surface (and updating it
// answers 404, the Bun route's hidden check).

// validateChannelReleasedSchedule decodes one raw schedule and
// reports whether it is released-valid.
func validateChannelReleasedSchedule(raw json.RawMessage) error {
	schedule, err := routines.DecodeSchedule(raw)
	if err != nil || !channelReleasedScheduleValid(schedule) {
		return errInvalid("The routine schedule is invalid.")
	}
	return nil
}

func channelReleasedScheduleValid(schedule map[string]any) bool {
	switch routines.ScheduleKind(schedule) {
	case "hourly":
		return channelScheduleIntInRange(schedule["minute"], 0, 59)
	case "daily", "weekdays":
		return channelScheduleTimeValid(schedule["time"])
	case "weekly":
		return channelScheduleIntInRange(schedule["weekday"], 0, 6) &&
			channelScheduleTimeValid(schedule["time"])
	case "monthly":
		return channelScheduleIntInRange(schedule["day"], 1, 31) &&
			channelScheduleTimeValid(schedule["time"])
	case "interval":
		anchorAt, ok := schedule["anchorAt"].(string)
		if !ok {
			return false
		}
		if _, err := time.Parse(time.RFC3339, anchorAt); err != nil {
			return false
		}
		unit, _ := schedule["unit"].(string)
		return channelScheduleIntInRange(schedule["amount"], 1, 100000) &&
			(unit == "minutes" || unit == "hours" || unit == "days")
	case "advanced":
		months, ok := schedule["months"].([]any)
		if !ok || len(months) == 0 {
			return false
		}
		for _, month := range months {
			if !channelScheduleIntInRange(month, 1, 12) {
				return false
			}
		}
		return channelScheduleDaySelectionValid(schedule["days"]) &&
			channelScheduleTimeSelectionValid(schedule["time"])
	case "custom":
		expression, ok := schedule["expression"].(string)
		return ok && expression != "" && utf16Len(expression) <= 255
	default:
		return false
	}
}

func channelScheduleIntInRange(value any, lo, hi int64) bool {
	number, ok := value.(float64)
	if !ok || number != math.Trunc(number) {
		return false
	}
	return number >= float64(lo) && number <= float64(hi)
}

func channelScheduleTimeValid(value any) bool {
	text, ok := value.(string)
	return ok && routines.ValidTime(text)
}

func channelScheduleDaySelectionValid(value any) bool {
	days, ok := value.(map[string]any)
	if !ok {
		return false
	}
	switch kind, _ := days["kind"].(string); kind {
	case "every-day":
		return true
	case "days-of-week":
		list, ok := days["days"].([]any)
		if !ok || len(list) == 0 {
			return false
		}
		for _, day := range list {
			if !channelScheduleIntInRange(day, 0, 6) {
				return false
			}
		}
		return true
	case "days-of-month":
		list, ok := days["days"].([]any)
		if !ok || len(list) == 0 {
			return false
		}
		for _, day := range list {
			if !channelScheduleIntInRange(day, 1, 31) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func channelScheduleTimeSelectionValid(value any) bool {
	selection, ok := value.(map[string]any)
	if !ok {
		return false
	}
	switch kind, _ := selection["kind"].(string); kind {
	case "at-time":
		return channelScheduleTimeValid(selection["time"])
	case "every":
		unit, _ := selection["unit"].(string)
		return channelScheduleIntInRange(selection["amount"], 1, 100000) &&
			(unit == "minutes" || unit == "hours")
	default:
		return false
	}
}

// --- routine decoders ---------------------------------------------------------

func decodeChannelSettingsBool(raw map[string]json.RawMessage, field string) (bool, error) {
	var value bool
	if err := json.Unmarshal(raw[field], &value); err != nil {
		return false, errInvalid(field + " must be a boolean")
	}
	return value, nil
}

func decodeOptionalChannelSettingsBool(raw map[string]json.RawMessage, field string) (*bool, error) {
	if _, ok := raw[field]; !ok {
		return nil, nil
	}
	value, err := decodeChannelSettingsBool(raw, field)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func decodeOptionalChannelSettingsText(raw map[string]json.RawMessage, field string, maximum int) (*string, error) {
	if _, ok := raw[field]; !ok {
		return nil, nil
	}
	value, err := decodeChannelText(raw[field], field, maximum)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func decodeOptionalChannelSettingsPolicy(raw map[string]json.RawMessage, field string) (*string, error) {
	if _, ok := raw[field]; !ok {
		return nil, nil
	}
	value, err := decodeRawString(raw, field)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// decodeChannelRoutineOwner extracts the {channelId, routineId}
// pair every routine settings route except list/create carries.
func decodeChannelRoutineOwner(raw map[string]json.RawMessage) (string, string, error) {
	channelID, err := decodeChannelSettingsChannel(raw)
	if err != nil {
		return "", "", err
	}
	routineID, err := decodeChannelIdentifier(raw["routineId"], "routineId")
	if err != nil {
		return "", "", err
	}
	return channelID, routineID, nil
}

// --- routines -----------------------------------------------------------------

// listChannelRoutinesHandler serves POST /v1/channels/routines
// `{channelId}` -> the channel's routines with released schedules
// only (the Bun route filter; stored `once` rows stay hidden).
func listChannelRoutinesHandler(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelSettingsChannel(raw)
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		found, err := deps.Store.ListChannelRoutines(ctx, channelID)
		if err != nil {
			return Result{}, err
		}
		out := make([]ChannelRoutine, 0, len(found))
		for _, routine := range found {
			if channelReleasedScheduleValid(routine.Trigger.Schedule) {
				out = append(out, routine)
			}
		}
		return Result{Status: http.StatusOK, Body: out}, nil
	}
}

// createChannelRoutine serves POST /v1/channels/routines/create
// `{channelId, name, instruction, active, timezone, schedule,
// limitPolicy?, missedPolicy?}` -> 201 the created routine.
func createChannelRoutine(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"channelId", "name", "instruction", "active", "timezone", "schedule"},
			[]string{"limitPolicy", "missedPolicy"})
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelSettingsChannel(raw)
		if err != nil {
			return Result{}, err
		}
		name, err := decodeChannelText(raw["name"], "name", routines.OnceNameLimit)
		if err != nil {
			return Result{}, err
		}
		instruction, err := decodeChannelText(raw["instruction"], "instruction", routines.OnceInstructionLimit)
		if err != nil {
			return Result{}, err
		}
		active, err := decodeChannelSettingsBool(raw, "active")
		if err != nil {
			return Result{}, err
		}
		timezone, err := decodeChannelText(raw["timezone"], "timezone", routines.TimezoneLimit)
		if err != nil {
			return Result{}, err
		}
		if err := validateChannelReleasedSchedule(raw["schedule"]); err != nil {
			return Result{}, err
		}
		limitPolicy, err := decodeOptionalChannelSettingsPolicy(raw, "limitPolicy")
		if err != nil {
			return Result{}, err
		}
		missedPolicy, err := decodeOptionalChannelSettingsPolicy(raw, "missedPolicy")
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		routine, err := deps.Store.CreateChannelRoutine(ctx, channelID, ChannelRoutineInput{
			Name: &name, Instruction: &instruction, Active: &active,
			Timezone: &timezone, Schedule: raw["schedule"],
			LimitPolicy: limitPolicy, MissedPolicy: missedPolicy,
		})
		if err != nil {
			return Result{}, err
		}
		deps.routinesChanged(channelID)
		return Result{Status: http.StatusCreated, Body: routine}, nil
	}
}

// updateChannelRoutine serves POST /v1/channels/routines/update
// `{channelId, routineId, name?, instruction?, active?, schedule?,
// limitPolicy?, missedPolicy?}` -> 200 the updated routine. At
// least one optional field is required. A supplied schedule must be
// released, and a routine whose stored schedule is not released is
// hidden here (404, the Bun route's check). Timezone is not an
// update field (the Bun update input carries none).
func updateChannelRoutine(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"channelId", "routineId"},
			[]string{"name", "instruction", "active", "schedule", "limitPolicy", "missedPolicy"})
		if err != nil {
			return Result{}, err
		}
		channelID, routineID, err := decodeChannelRoutineOwner(raw)
		if err != nil {
			return Result{}, err
		}
		name, err := decodeOptionalChannelSettingsText(raw, "name", routines.OnceNameLimit)
		if err != nil {
			return Result{}, err
		}
		instruction, err := decodeOptionalChannelSettingsText(raw, "instruction", routines.OnceInstructionLimit)
		if err != nil {
			return Result{}, err
		}
		active, err := decodeOptionalChannelSettingsBool(raw, "active")
		if err != nil {
			return Result{}, err
		}
		limitPolicy, err := decodeOptionalChannelSettingsPolicy(raw, "limitPolicy")
		if err != nil {
			return Result{}, err
		}
		missedPolicy, err := decodeOptionalChannelSettingsPolicy(raw, "missedPolicy")
		if err != nil {
			return Result{}, err
		}
		scheduleSupplied := false
		if encoded, ok := raw["schedule"]; ok {
			scheduleSupplied = true
			if err := validateChannelReleasedSchedule(encoded); err != nil {
				return Result{}, err
			}
		}
		if name == nil && instruction == nil && active == nil && !scheduleSupplied &&
			limitPolicy == nil && missedPolicy == nil {
			return Result{}, errInvalid("A routine update is required")
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		stored, found, err := deps.Store.GetChannelRoutine(ctx, channelID, routineID)
		if err != nil {
			return Result{}, err
		}
		if !found || !channelReleasedScheduleValid(stored.Trigger.Schedule) {
			return Result{}, ErrChannelRoutineNotFound
		}
		routine, err := deps.Store.UpdateChannelRoutine(ctx, channelID, routineID, ChannelRoutineInput{
			Name: name, Instruction: instruction, Active: active,
			Schedule:    raw["schedule"],
			LimitPolicy: limitPolicy, MissedPolicy: missedPolicy,
		})
		if err != nil {
			return Result{}, err
		}
		deps.routinesChanged(channelID)
		return Result{Status: http.StatusOK, Body: routine}, nil
	}
}

// deleteChannelRoutineHandler serves POST /v1/channels/routines/delete
// `{channelId, routineId}` -> 204. The store delete is idempotent
// (an unknown routine still succeeds, the Bun route's 204).
func deleteChannelRoutineHandler(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId", "routineId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, routineID, err := decodeChannelRoutineOwner(raw)
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		if err := deps.Store.DeleteChannelRoutine(ctx, channelID, routineID); err != nil {
			return Result{}, err
		}
		deps.routinesChanged(channelID)
		return Result{Status: http.StatusNoContent}, nil
	}
}

// testChannelRoutine serves POST /v1/channels/routines/test
// `{channelId, routineId}` -> 201 the test run (the Bun route
// answers 201 from the fired run). Without a wired TestRunner the
// route answers an honest 400 `unsupported` after the channel and
// routine checks (see the file header).
func testChannelRoutine(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId", "routineId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, routineID, err := decodeChannelRoutineOwner(raw)
		if err != nil {
			return Result{}, err
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		if _, found, err := deps.Store.GetChannelRoutine(ctx, channelID, routineID); err != nil {
			return Result{}, err
		} else if !found {
			return Result{}, ErrChannelRoutineNotFound
		}
		if deps.TestRunner == nil {
			return Result{}, errUnsupported("channel routine test is not served by this host")
		}
		run, err := deps.TestRunner.TestChannelRoutine(ctx, channelID, routineID)
		if err != nil {
			return Result{}, err
		}
		deps.routinesChanged(channelID)
		return Result{Status: http.StatusCreated, Body: run}, nil
	}
}

// listChannelRoutineRuns serves POST /v1/channels/routines/runs
// `{channelId, routineId, limit?}` -> the routine's runs, newest
// first. Limit defaults to 50 and must sit in 1..100 (the Bun
// parseListChannelRoutineRuns rule). An unknown routine lists
// empty against a known channel.
func listChannelRoutineRuns(deps ChannelSettingsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"channelId", "routineId"}, []string{"limit"})
		if err != nil {
			return Result{}, err
		}
		channelID, routineID, err := decodeChannelRoutineOwner(raw)
		if err != nil {
			return Result{}, err
		}
		limit := int64(50)
		if encoded, ok := raw["limit"]; ok {
			value, err := decodeChannelSequence(encoded, "limit")
			if err != nil {
				return Result{}, err
			}
			if value < 1 || value > 100 {
				return Result{}, errInvalid("limit is invalid")
			}
			limit = value
		}
		if err := requireChannelSettingsChannel(ctx, deps, req, channelID); err != nil {
			return Result{}, err
		}
		runs, err := deps.Store.ListChannelRoutineRuns(ctx, channelID, routineID, int(limit))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: runs}, nil
	}
}
