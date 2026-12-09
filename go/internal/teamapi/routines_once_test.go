package teamapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// openOnceStore builds a real routines store over a temp SQLite
// database. Only agent "a1" exists; every other agent id is unknown.
func openOnceStore(t *testing.T) *routines.Store {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		return id == "a1", nil
	})
}

func onceRouter(t *testing.T, onChanged func(agentID string)) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithRoutinesOnce(openOnceStore(t), onChanged)
	return router
}

func decodeOnceBody(t *testing.T, result Result) map[string]any {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal body %s: %v", raw, err)
	}
	return body
}

func onceRoutineID(t *testing.T, body map[string]any) string {
	t.Helper()
	routine, ok := body["routine"].(map[string]any)
	if !ok {
		t.Fatalf("body %v: no routine object", body)
	}
	id, ok := routine["id"].(string)
	if !ok || id == "" {
		t.Fatalf("body %v: routine has no id", body)
	}
	return id
}

const onceScheduleFuture = `{"kind":"once","date":"2099-12-24","time":"18:00"}`

func TestRoutinesOnceCreateListUpdate(t *testing.T) {
	ctx := context.Background()
	router := onceRouter(t, nil)

	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	found := false
	for _, cap := range router.Capabilities() {
		if cap == "routines-once-v1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("capabilities %v: routines-once-v1 not announced", router.Capabilities())
	}

	created := router.Dispatch(ctx, "POST", "/v1/routines-once/create", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"},"name":"Party","instruction":"remind me","active":true,"timezone":"UTC","schedule":`+onceScheduleFuture+`}`))
	if created.Status != 200 {
		t.Fatalf("create: status %d body %v, want 200", created.Status, created.Body)
	}
	routineID := onceRoutineID(t, decodeOnceBody(t, created))

	listed := router.Dispatch(ctx, "POST", "/v1/routines-once/list", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"}}`))
	if listed.Status != 200 {
		t.Fatalf("list: status %d body %v, want 200", listed.Status, listed.Body)
	}
	body := decodeOnceBody(t, listed)
	rows, ok := body["routines"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("list: body %v, want 1 routine", body)
	}
	row, ok := rows[0].(map[string]any)
	if !ok {
		t.Fatalf("list: row %v is not an object", rows[0])
	}
	if row["id"] != routineID {
		t.Fatalf("list: routine id %v, want %s", row["id"], routineID)
	}
	if _, hasAgent := row["agentId"]; hasAgent {
		t.Fatalf("list: once wire carries agentId, want none (the client adds the owner)")
	}
	trigger, ok := row["trigger"].(map[string]any)
	if !ok {
		t.Fatalf("list: row %v has no trigger", row)
	}
	schedule, ok := trigger["schedule"].(map[string]any)
	if !ok || schedule["kind"] != "once" || schedule["date"] != "2099-12-24" {
		t.Fatalf("list: schedule %v, want once 2099-12-24", trigger["schedule"])
	}

	updated := router.Dispatch(ctx, "POST", "/v1/routines-once/update", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"},"id":"`+routineID+`","name":"Party later","active":false}`))
	if updated.Status != 200 {
		t.Fatalf("update: status %d body %v, want 200", updated.Status, updated.Body)
	}
	updatedBody := decodeOnceBody(t, updated)
	updatedRoutine, ok := updatedBody["routine"].(map[string]any)
	if !ok {
		t.Fatalf("update: body %v has no routine", updatedBody)
	}
	if updatedRoutine["name"] != "Party later" || updatedRoutine["active"] != false {
		t.Fatalf("update: routine %v, want renamed and inactive", updatedRoutine)
	}
}

func TestRoutinesOnceValidation(t *testing.T) {
	ctx := context.Background()
	router := onceRouter(t, nil)

	created := router.Dispatch(ctx, "POST", "/v1/routines-once/create", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"},"name":"Party","instruction":"remind me","active":true,"timezone":"UTC","schedule":`+onceScheduleFuture+`}`))
	if created.Status != 200 {
		t.Fatalf("setup create: status %d", created.Status)
	}
	routineID := onceRoutineID(t, decodeOnceBody(t, created))

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
		status int
		code   string
	}{
		{"unknown agent lists 404", "POST", "/v1/routines-once/list", `{"owner":{"kind":"agent","id":"ghost"}}`, 404, "not_found"},
		{"channel owner lists 404", "POST", "/v1/routines-once/list", `{"owner":{"kind":"channel","id":"c1"}}`, 404, "not_found"},
		{"bad owner kind 400", "POST", "/v1/routines-once/list", `{"owner":{"kind":"bot","id":"a1"}}`, 400, "invalid_request"},
		{"owner with extra key 400", "POST", "/v1/routines-once/list", `{"owner":{"kind":"agent","id":"a1","x":1}}`, 400, "invalid_request"},
		{"extra top-level key 400", "POST", "/v1/routines-once/list", `{"owner":{"kind":"agent","id":"a1"},"x":1}`, 400, "invalid_request"},
		{"past instant 400", "POST", "/v1/routines-once/create", `{"owner":{"kind":"agent","id":"a1"},"name":"Late","instruction":"x","active":true,"timezone":"UTC","schedule":{"kind":"once","date":"2020-01-01","time":"00:00"}}`, 400, "invalid_request"},
		{"impossible date 400", "POST", "/v1/routines-once/create", `{"owner":{"kind":"agent","id":"a1"},"name":"Late","instruction":"x","active":true,"timezone":"UTC","schedule":{"kind":"once","date":"2026-02-30","time":"00:00"}}`, 400, "invalid_request"},
		{"missing schedule 400", "POST", "/v1/routines-once/create", `{"owner":{"kind":"agent","id":"a1"},"name":"Nope","instruction":"x","active":true,"timezone":"UTC"}`, 400, "invalid_request"},
		{"non-boolean active 400", "POST", "/v1/routines-once/create", `{"owner":{"kind":"agent","id":"a1"},"name":"Nope","instruction":"x","active":"yes","timezone":"UTC","schedule":` + onceScheduleFuture + `}`, 400, "invalid_request"},
		{"bad limit policy 400", "POST", "/v1/routines-once/create", `{"owner":{"kind":"agent","id":"a1"},"name":"Nope","instruction":"x","active":true,"timezone":"UTC","schedule":` + onceScheduleFuture + `,"limitPolicy":"run"}`, 400, "invalid_request"},
		{"unknown id updates 404", "POST", "/v1/routines-once/update", `{"owner":{"kind":"agent","id":"a1"},"id":"missing","name":"x"}`, 404, "not_found"},
		{"timezone on update 400", "POST", "/v1/routines-once/update", `{"owner":{"kind":"agent","id":"a1"},"id":"` + routineID + `","timezone":"UTC"}`, 400, "invalid_request"},
	} {
		result := router.Dispatch(ctx, tc.method, tc.path, json.RawMessage(tc.body))
		if result.Status != tc.status || errorCode(t, result) != tc.code {
			t.Errorf("%s: got status %d code %s body %v, want %d %s", tc.name, result.Status, errorCode(t, result), result.Body, tc.status, tc.code)
		}
	}

	// Updating the schedule to a released kind hides the row from the
	// once surface: the update itself answers 404 (the Rust host's
	// load_row filters through the once wire too).
	hidden := router.Dispatch(ctx, "POST", "/v1/routines-once/update", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"},"id":"`+routineID+`","schedule":{"kind":"daily","time":"09:00"}}`))
	if hidden.Status != 404 || errorCode(t, hidden) != "not_found" {
		t.Errorf("update to daily: got status %d code %s, want 404 not_found", hidden.Status, errorCode(t, hidden))
	}
	listed := router.Dispatch(ctx, "POST", "/v1/routines-once/list", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"}}`))
	if listed.Status != 200 {
		t.Fatalf("list after hide: status %d", listed.Status)
	}
	if rows, ok := decodeOnceBody(t, listed)["routines"].([]any); !ok || len(rows) != 0 {
		t.Errorf("list after hide: got %v, want empty", decodeOnceBody(t, listed)["routines"])
	}
}

func TestRoutinesOnceUnattachedIs400(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{"/v1/routines-once/list", "/v1/routines-once/create", "/v1/routines-once/update"} {
		result := router.Dispatch(ctx, "POST", path, json.RawMessage(`{"owner":{"kind":"agent","id":"a1"}}`))
		if result.Status != 400 || errorCode(t, result) != "unsupported" {
			t.Errorf("%s unattached: got status %d code %s, want 400 unsupported", path, result.Status, errorCode(t, result))
		}
	}
	for _, cap := range router.Capabilities() {
		if cap == "routines-once-v1" {
			t.Errorf("capabilities %v: routines-once-v1 announced before attach", router.Capabilities())
		}
	}
}

// TestRoutinesOnceEmitsChanged proves a successful create and update
// fire the onChanged hook exactly once each with the owner agent id,
// and a failed create fires nothing.
func TestRoutinesOnceEmitsChanged(t *testing.T) {
	ctx := context.Background()
	var changed []string
	router := onceRouter(t, func(agentID string) { changed = append(changed, agentID) })

	created := router.Dispatch(ctx, "POST", "/v1/routines-once/create", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"},"name":"Party","instruction":"remind me","active":true,"timezone":"UTC","schedule":`+onceScheduleFuture+`}`))
	if created.Status != 200 {
		t.Fatalf("create: status %d body %v, want 200", created.Status, created.Body)
	}
	routineID := onceRoutineID(t, decodeOnceBody(t, created))

	updated := router.Dispatch(ctx, "POST", "/v1/routines-once/update", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"},"id":"`+routineID+`","name":"Party later","active":false}`))
	if updated.Status != 200 {
		t.Fatalf("update: status %d body %v, want 200", updated.Status, updated.Body)
	}

	// A failed create (past instant) must not fire the hook.
	failed := router.Dispatch(ctx, "POST", "/v1/routines-once/create", json.RawMessage(
		`{"owner":{"kind":"agent","id":"a1"},"name":"Late","instruction":"x","active":true,"timezone":"UTC","schedule":{"kind":"once","date":"2020-01-01","time":"00:00"}}`))
	if failed.Status != 400 {
		t.Fatalf("failed create: status %d, want 400", failed.Status)
	}

	if len(changed) != 2 || changed[0] != "a1" || changed[1] != "a1" {
		t.Fatalf("changed = %v, want [a1 a1]", changed)
	}
}
