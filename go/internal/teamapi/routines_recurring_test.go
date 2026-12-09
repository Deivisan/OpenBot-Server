package teamapi

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// openRecurringStore builds a real routines store (plus its database,
// for direct row seeding) over a temp SQLite database. Only agent
// "a1" exists as far as the once owner resolution cares; the recurring
// routes take the agent id from the path.
func openRecurringStore(t *testing.T) (*routines.Store, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		return id == "a1", nil
	})
	return s, db
}

func recurringRouter(t *testing.T, s *routines.Store, onChanged func(agentID string)) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithRoutinesRecurring(s, onChanged)
	return router
}

func recurringRoutineBody(t *testing.T, result Result) routines.Routine {
	t.Helper()
	routine, ok := result.Body.(routines.Routine)
	if !ok {
		t.Fatalf("body = %T %v, want routines.Routine", result.Body, result.Body)
	}
	return routine
}

func recurringListBody(t *testing.T, result Result) []routines.Routine {
	t.Helper()
	list, ok := result.Body.([]routines.Routine)
	if !ok {
		t.Fatalf("body = %T %v, want []routines.Routine", result.Body, result.Body)
	}
	return list
}

const recurringDailyBody = `{"name":"Morning briefing","instruction":"Summarise the news","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`

// seedRecurringOnceRow inserts a `once` row directly into the recurring
// tables (the Bun host could write one; SaveRoutine refuses to). The
// recurring list must never surface it.
func seedRecurringOnceRow(t *testing.T, ctx context.Context, s *routines.Store, db *store.DB) {
	t.Helper()
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	const routineID = "seeded-once-1"
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_agent_routines
			(routine_id, agent_id, name, instruction, active, timezone, created_at, updated_at,
			 last_event_sequence, limit_policy, missed_policy, run_in)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		routineID, "a1", "Seeded once", "seeded instruction", 1, "UTC",
		"2026-01-01T00:00:00.000Z", "2026-01-01T00:00:00.000Z", 1, "wait", "skip", "chat"); err != nil {
		t.Fatalf("seed routine: %v", err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_routine_triggers
			(trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"seeded-once-trigger", routineID,
		`{"kind":"once","date":"2099-12-24","time":"18:00"}`, "2099-12-24T18:00:00.000Z",
		"2026-01-01T00:00:00.000Z", "2026-01-01T00:00:00.000Z", 1); err != nil {
		t.Fatalf("seed trigger: %v", err)
	}
}

func TestRoutinesRecurringCRUD(t *testing.T) {
	ctx := context.Background()
	s, _ := openRecurringStore(t)
	var changed []string
	router := recurringRouter(t, s, func(agentID string) { changed = append(changed, agentID) })

	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Empty list is a pure array, never null.
	empty := router.Dispatch(ctx, "GET", "/v1/agents/a1/routines", nil)
	if empty.Status != 200 {
		t.Fatalf("list empty: status %d body %v, want 200", empty.Status, empty.Body)
	}
	if raw, err := json.Marshal(empty.Body); err != nil || string(raw) != "[]" {
		t.Fatalf("list empty: body %s (err %v), want []", raw, err)
	}

	created := router.Dispatch(ctx, "POST", "/v1/agents/a1/routines", json.RawMessage(recurringDailyBody))
	if created.Status != 201 {
		t.Fatalf("create: status %d body %v, want 201", created.Status, created.Body)
	}
	routine := recurringRoutineBody(t, created)
	if routine.ID == "" || routine.Name != "Morning briefing" || !routine.Active || routine.Timezone != "UTC" {
		t.Fatalf("create: routine %+v, want named active UTC routine", routine)
	}
	if routine.AgentID == nil || *routine.AgentID != "a1" {
		t.Fatalf("create: agentId = %v, want a1", routine.AgentID)
	}
	if routines.ScheduleKind(routine.Trigger.Schedule) != "daily" {
		t.Fatalf("create: schedule %v, want daily", routine.Trigger.Schedule)
	}
	if len(changed) != 1 || changed[0] != "a1" {
		t.Fatalf("changed after create = %v, want [a1]", changed)
	}

	listed := recurringListBody(t, router.Dispatch(ctx, "GET", "/v1/agents/a1/routines", nil))
	if len(listed) != 1 || listed[0].ID != routine.ID {
		t.Fatalf("list: got %+v, want the created routine", listed)
	}

	// PATCH keeps unspecified fields, honours timezone, recomputes.
	updated := router.Dispatch(ctx, "PATCH", "/v1/agents/a1/routines/"+routine.ID, json.RawMessage(
		`{"name":"Evening briefing","active":false,"timezone":"America/Sao_Paulo"}`))
	if updated.Status != 200 {
		t.Fatalf("update: status %d body %v, want 200", updated.Status, updated.Body)
	}
	patched := recurringRoutineBody(t, updated)
	if patched.Name != "Evening briefing" || patched.Active || patched.Timezone != "America/Sao_Paulo" {
		t.Fatalf("update: routine %+v, want renamed, inactive, new timezone", patched)
	}
	if patched.Instruction != "Summarise the news" || routines.ScheduleKind(patched.Trigger.Schedule) != "daily" {
		t.Fatalf("update: routine %+v, want instruction and schedule kept", patched)
	}
	if len(changed) != 2 {
		t.Fatalf("changed after update = %v, want 2 events", changed)
	}

	// A failed update (unknown routine) is 404 and fires nothing.
	missing := router.Dispatch(ctx, "PATCH", "/v1/agents/a1/routines/nope", json.RawMessage(`{"name":"x"}`))
	if missing.Status != 404 || errorCode(t, missing) != "not_found" {
		t.Fatalf("update unknown: status %d body %v, want 404 not_found", missing.Status, missing.Body)
	}
	if len(changed) != 2 {
		t.Fatalf("changed after failed update = %v, want still 2 events", changed)
	}

	// Runs: empty, then one seeded run under default and explicit limit.
	emptyRuns := router.Dispatch(ctx, "GET", "/v1/agents/a1/routines/"+routine.ID+"/runs", nil)
	if emptyRuns.Status != 200 {
		t.Fatalf("runs empty: status %d body %v, want 200", emptyRuns.Status, emptyRuns.Body)
	}
	if raw, err := json.Marshal(emptyRuns.Body); err != nil || string(raw) != "[]" {
		t.Fatalf("runs empty: body %s (err %v), want []", raw, err)
	}
	loaded, err := s.LoadRoutine(ctx, "a1", routine.ID)
	if err != nil {
		t.Fatalf("LoadRoutine: %v", err)
	}
	if _, err := s.InsertRun(ctx, loaded, "manual", testRoutineStrptr("test"), "2026-01-01T09:00:00.000Z"); err != nil {
		t.Fatalf("InsertRun: %v", err)
	}
	runsRes := router.Dispatch(ctx, "GET", "/v1/agents/a1/routines/"+routine.ID+"/runs", nil)
	if runsRes.Status != 200 {
		t.Fatalf("runs: status %d body %v, want 200", runsRes.Status, runsRes.Body)
	}
	runs, ok := runsRes.Body.([]routines.RoutineRun)
	if !ok || len(runs) != 1 {
		t.Fatalf("runs: body %v, want 1 run", runsRes.Body)
	}
	if runs[0].RoutineID == nil || *runs[0].RoutineID != routine.ID {
		t.Fatalf("runs: routineId = %v, want %s", runs[0].RoutineID, routine.ID)
	}
	limited := router.DispatchQuery(ctx, "GET", "/v1/agents/a1/routines/"+routine.ID+"/runs",
		PeerContext{}, url.Values{"limit": []string{"1"}}, nil)
	if limited.Status != 200 {
		t.Fatalf("runs limit=1: status %d body %v, want 200", limited.Status, limited.Body)
	}
	if rows, ok := limited.Body.([]routines.RoutineRun); !ok || len(rows) != 1 {
		t.Fatalf("runs limit=1: body %v, want 1 run", limited.Body)
	}

	// Delete is 204 and idempotent.
	deleted := router.Dispatch(ctx, "DELETE", "/v1/agents/a1/routines/"+routine.ID, nil)
	if deleted.Status != 204 {
		t.Fatalf("delete: status %d body %v, want 204", deleted.Status, deleted.Body)
	}
	if len(changed) != 3 || changed[2] != "a1" {
		t.Fatalf("changed after delete = %v, want 3 events ending a1", changed)
	}
	if listed := recurringListBody(t, router.Dispatch(ctx, "GET", "/v1/agents/a1/routines", nil)); len(listed) != 0 {
		t.Fatalf("list after delete: %+v, want empty", listed)
	}
	again := router.Dispatch(ctx, "DELETE", "/v1/agents/a1/routines/"+routine.ID, nil)
	if again.Status != 204 {
		t.Fatalf("delete again: status %d body %v, want 204 (idempotent)", again.Status, again.Body)
	}
}

func TestRoutinesRecurringExcludesOnce(t *testing.T) {
	ctx := context.Background()
	s, db := openRecurringStore(t)
	router := recurringRouter(t, s, nil)
	router.WithRoutinesOnce(s, nil)

	created := router.Dispatch(ctx, "POST", "/v1/agents/a1/routines", json.RawMessage(recurringDailyBody))
	if created.Status != 201 {
		t.Fatalf("setup create: status %d body %v, want 201", created.Status, created.Body)
	}
	recurringID := recurringRoutineBody(t, created).ID

	active := true
	onceCreated, err := s.CreateOnce(ctx, routines.Owner{Kind: "agent", ID: "a1"}, routines.OnceInput{
		Name:        testRoutineStrptr("Once seed"),
		Instruction: testRoutineStrptr("fire once"),
		Active:      &active,
		Timezone:    testRoutineStrptr("UTC"),
		Schedule:    json.RawMessage(onceScheduleFuture),
	})
	if err != nil {
		t.Fatalf("CreateOnce: %v", err)
	}

	// The one-shot is present on the once surface...
	onceList := router.Dispatch(ctx, "POST", "/v1/routines-once/list", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"}}`))
	if onceList.Status != 200 {
		t.Fatalf("once list: status %d body %v, want 200", onceList.Status, onceList.Body)
	}
	onceRows, ok := decodeOnceBody(t, onceList)["routines"].([]any)
	if !ok || len(onceRows) != 1 {
		t.Fatalf("once list: routines %v, want the one-shot", decodeOnceBody(t, onceList)["routines"])
	}
	if row, ok := onceRows[0].(map[string]any); !ok || row["id"] != onceCreated.ID {
		t.Fatalf("once list: row %v, want id %s", onceRows[0], onceCreated.ID)
	}

	// ...and a `once` row seeded straight into the recurring tables is
	// likewise invisible to the recurring list.
	seedRecurringOnceRow(t, ctx, s, db)

	listed := recurringListBody(t, router.Dispatch(ctx, "GET", "/v1/agents/a1/routines", nil))
	if len(listed) != 1 || listed[0].ID != recurringID {
		t.Fatalf("recurring list: %+v, want only %s", listed, recurringID)
	}
	for _, routine := range listed {
		if routine.ID == onceCreated.ID {
			t.Fatalf("recurring list: one-shot %s leaked via CreateOnce", onceCreated.ID)
		}
		if routine.ID == "seeded-once-1" {
			t.Fatalf("recurring list: seeded once row leaked")
		}
		if routines.ScheduleKind(routine.Trigger.Schedule) == "once" {
			t.Fatalf("recurring list: once schedule leaked: %+v", routine)
		}
	}

	// PATCHing either once routine through the recurring surface 404s.
	for _, id := range []string{"seeded-once-1", onceCreated.ID} {
		res := router.Dispatch(ctx, "PATCH", "/v1/agents/a1/routines/"+id, json.RawMessage(`{"name":"x"}`))
		if res.Status != 404 || errorCode(t, res) != "not_found" {
			t.Errorf("patch once routine %s: status %d body %v, want 404 not_found", id, res.Status, res.Body)
		}
	}
}

func TestRoutinesRecurringValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := openRecurringStore(t)
	router := recurringRouter(t, s, nil)

	created := router.Dispatch(ctx, "POST", "/v1/agents/a1/routines", json.RawMessage(recurringDailyBody))
	if created.Status != 201 {
		t.Fatalf("setup create: status %d body %v, want 201", created.Status, created.Body)
	}
	routineID := recurringRoutineBody(t, created).ID
	routinePath := "/v1/agents/a1/routines/" + routineID

	// 41 astral runes = 82 UTF-16 units > the 80 bound (the store's
	// rune bound alone would accept it).
	astralBody, err := json.Marshal(map[string]any{
		"name":        strings.Repeat("\U0001F600", 41),
		"instruction": "x",
		"active":      true,
		"timezone":    "UTC",
		"schedule":    map[string]any{"kind": "daily", "time": "09:00"},
	})
	if err != nil {
		t.Fatalf("marshal astral body: %v", err)
	}
	longTZBody, err := json.Marshal(map[string]any{
		"name":        "Daily",
		"instruction": "x",
		"active":      true,
		"timezone":    strings.Repeat("a", 129),
		"schedule":    map[string]any{"kind": "daily", "time": "09:00"},
	})
	if err != nil {
		t.Fatalf("marshal long-timezone body: %v", err)
	}

	for _, tc := range []struct {
		name   string
		method string
		path   string
		query  url.Values
		body   string
		status int
		code   string
	}{
		{"extra key on create 400", "POST", "/v1/agents/a1/routines", nil,
			`{"name":"Daily","instruction":"x","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"},"bogus":1}`, 400, "invalid_request"},
		{"checkScript key on create 400", "POST", "/v1/agents/a1/routines", nil,
			`{"name":"Daily","instruction":"x","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"},"checkScript":"echo hi"}`, 400, "invalid_request"},
		{"non-boolean active 400", "POST", "/v1/agents/a1/routines", nil,
			`{"name":"Daily","instruction":"x","active":"yes","timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`, 400, "invalid_request"},
		{"missing active 400", "POST", "/v1/agents/a1/routines", nil,
			`{"name":"Daily","instruction":"x","timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`, 400, "invalid_request"},
		{"once schedule on create 400", "POST", "/v1/agents/a1/routines", nil,
			`{"name":"Daily","instruction":"x","active":true,"timezone":"UTC","schedule":` + onceScheduleFuture + `}`, 400, "invalid_request"},
		{"name 41 astral runes 400", "POST", "/v1/agents/a1/routines", nil,
			string(astralBody), 400, "invalid_request"},
		{"timezone 129 units 400", "POST", "/v1/agents/a1/routines", nil,
			string(longTZBody), 400, "invalid_request"},
		{"empty patch 400", "PATCH", routinePath, nil, `{}`, 400, "invalid_request"},
		{"null-only patch 400", "PATCH", routinePath, nil, `{"name":null}`, 400, "invalid_request"},
		{"extra key on patch 400", "PATCH", routinePath, nil, `{"bogus":1}`, 400, "invalid_request"},
		{"unknown routine patch 404", "PATCH", "/v1/agents/a1/routines/missing", nil, `{"name":"x"}`, 404, "not_found"},
		{"runs limit not a number 400", "GET", routinePath + "/runs",
			url.Values{"limit": []string{"abc"}}, "", 400, "invalid_request"},
		{"runs limit zero 400", "GET", routinePath + "/runs",
			url.Values{"limit": []string{"0"}}, "", 400, "invalid_request"},
		{"runs limit over 100 400", "GET", routinePath + "/runs",
			url.Values{"limit": []string{"101"}}, "", 400, "invalid_request"},
	} {
		var result Result
		if tc.query != nil {
			result = router.DispatchQuery(ctx, tc.method, tc.path, PeerContext{}, tc.query, json.RawMessage(tc.body))
		} else {
			result = router.Dispatch(ctx, tc.method, tc.path, json.RawMessage(tc.body))
		}
		if result.Status != tc.status || errorCode(t, result) != tc.code {
			t.Errorf("%s: got status %d code %s body %v, want %d %s", tc.name, result.Status, errorCode(t, result), result.Body, tc.status, tc.code)
		}
	}
}

func TestRoutinesRecurringUnattachedIs400(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/agents/a1/routines"},
		{"POST", "/v1/agents/a1/routines"},
		{"PATCH", "/v1/agents/a1/routines/r1"},
		{"DELETE", "/v1/agents/a1/routines/r1"},
		{"GET", "/v1/agents/a1/routines/r1/runs"},
	} {
		result := router.Dispatch(ctx, tc.method, tc.path, nil)
		if result.Status != 400 || errorCode(t, result) != "unsupported" {
			t.Errorf("%s %s unattached: got status %d code %s, want 400 unsupported", tc.method, tc.path, result.Status, errorCode(t, result))
		}
	}
}
