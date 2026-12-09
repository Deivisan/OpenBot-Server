package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// openChannelSettingsRouter builds a router with the channels base
// surface and the settings surface attached over a real temp SQLite
// database (the channels_test.go pattern).
func openChannelSettingsRouter(t *testing.T, deps ChannelSettingsDeps) (*Router, *ChannelStore, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	channelStore := NewChannelStore(db, channelAgentExists)
	router := NewRouter(newFakeStore(), "test")
	router.WithChannels(ChannelsDeps{Store: channelStore})
	if deps.Store == nil {
		deps.Store = channelStore
	}
	router.WithChannelSettings(deps)
	return router, channelStore, db
}

func dispatchSettings(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	return router.Dispatch(context.Background(), "POST", path, json.RawMessage(body))
}

func settingsArray(t *testing.T, result Result) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s as array: %v", raw, err)
	}
	return out
}

const channelRoutineDailyBody = `{"channelId":"c1","name":"Daily report","instruction":"Post the daily report.","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`

func mustCreateChannelRoutine(t *testing.T, router *Router) map[string]any {
	t.Helper()
	result := dispatchSettings(t, router, ChannelRoutineCreateRoute, channelRoutineDailyBody)
	if result.Status != 201 {
		t.Fatalf("create routine: status %d body %v, want 201", result.Status, result.Body)
	}
	return channelBody(t, result)
}

func TestChannelMemoriesCRUDRoundTrip(t *testing.T) {
	var changed []string
	router, _, _ := openChannelSettingsRouter(t, ChannelSettingsDeps{
		OnMemoriesChanged: func(channelID string) { changed = append(changed, channelID) },
	})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	saveChannel(t, router, "c1", channelDraftBasic)

	listed := dispatchSettings(t, router, ChannelMemoriesRoute, `{"channelId":"c1"}`)
	if listed.Status != 200 {
		t.Fatalf("list empty: status %d body %v, want 200", listed.Status, listed.Body)
	}
	if got := settingsArray(t, listed); len(got) != 0 {
		t.Fatalf("list empty: %v, want []", got)
	}

	created := dispatchSettings(t, router, ChannelMemoryCreateRoute,
		`{"channelId":"c1","text":"  Prefere respostas curtas.  "}`)
	if created.Status != 201 {
		t.Fatalf("create: status %d body %v, want 201", created.Status, created.Body)
	}
	memory := channelBody(t, created)
	firstID, _ := memory["id"].(string)
	if firstID == "" || memory["channelId"] != "c1" || memory["text"] != "Prefere respostas curtas." ||
		memory["origin"] != "manual" || memory["sourceTurnId"] != nil {
		t.Fatalf("create: %v, want trimmed manual memory of c1", memory)
	}

	// Saving the same trimmed text again returns the same fact.
	again := dispatchSettings(t, router, ChannelMemoryCreateRoute,
		`{"channelId":"c1","text":"Prefere respostas curtas."}`)
	if again.Status != 201 || channelBody(t, again)["id"] != firstID {
		t.Fatalf("duplicate create: status %d body %v, want the same memory %s", again.Status, again.Body, firstID)
	}

	second := dispatchSettings(t, router, ChannelMemoryCreateRoute,
		`{"channelId":"c1","text":"O canal é de operações."}`)
	if second.Status != 201 {
		t.Fatalf("create second: status %d body %v, want 201", second.Status, second.Body)
	}
	secondID, _ := channelBody(t, second)["id"].(string)

	// Update rewrites the text; the updated fact lists first.
	updated := dispatchSettings(t, router, ChannelMemoryUpdateRoute,
		`{"channelId":"c1","memoryId":"`+firstID+`","text":"Prefere respostas curtas e diretas."}`)
	if updated.Status != 200 || channelBody(t, updated)["text"] != "Prefere respostas curtas e diretas." {
		t.Fatalf("update: status %d body %v, want 200 with the new text", updated.Status, updated.Body)
	}
	listed = dispatchSettings(t, router, ChannelMemoriesRoute, `{"channelId":"c1"}`)
	rows := settingsArray(t, listed)
	if len(rows) != 2 {
		t.Fatalf("list after update: %v, want 2 memories", rows)
	}
	updatedRow := false
	for _, row := range rows {
		if row["id"] == firstID {
			updatedRow = true
			if row["text"] != "Prefere respostas curtas e diretas." {
				t.Fatalf("updated memory text = %v, want the new text", row["text"])
			}
		}
	}
	if !updatedRow {
		t.Fatalf("list after update: %v, want the updated memory present", rows)
	}

	// Updating onto another fact's text deletes this one and
	// returns the other (the Bun duplicate rule).
	merged := dispatchSettings(t, router, ChannelMemoryUpdateRoute,
		`{"channelId":"c1","memoryId":"`+firstID+`","text":"O canal é de operações."}`)
	if merged.Status != 200 || channelBody(t, merged)["id"] != secondID {
		t.Fatalf("update onto duplicate: status %d body %v, want the surviving memory %s", merged.Status, merged.Body, secondID)
	}
	listed = dispatchSettings(t, router, ChannelMemoriesRoute, `{"channelId":"c1"}`)
	if got := settingsArray(t, listed); len(got) != 1 {
		t.Fatalf("list after merge: %v, want 1 memory", got)
	}

	unknown := dispatchSettings(t, router, ChannelMemoryUpdateRoute,
		`{"channelId":"c1","memoryId":"ghost","text":"x"}`)
	if unknown.Status != 404 || errorCode(t, unknown) != "not_found" {
		t.Fatalf("update unknown memory: status %d code %s, want 404 not_found", unknown.Status, errorCode(t, unknown))
	}

	removed := dispatchSettings(t, router, ChannelMemoryDeleteRoute,
		`{"channelId":"c1","memoryId":"`+secondID+`"}`)
	if removed.Status != 204 {
		t.Fatalf("delete: status %d body %v, want 204", removed.Status, removed.Body)
	}
	goneAgain := dispatchSettings(t, router, ChannelMemoryDeleteRoute,
		`{"channelId":"c1","memoryId":"`+secondID+`"}`)
	if goneAgain.Status != 404 || errorCode(t, goneAgain) != "not_found" {
		t.Fatalf("delete gone memory: status %d code %s, want 404 not_found", goneAgain.Status, errorCode(t, goneAgain))
	}

	dispatchSettings(t, router, ChannelMemoryCreateRoute, `{"channelId":"c1","text":"Um fato."}`)
	dispatchSettings(t, router, ChannelMemoryCreateRoute, `{"channelId":"c1","text":"Outro fato."}`)
	cleared := dispatchSettings(t, router, ChannelMemoryClearRoute, `{"channelId":"c1"}`)
	if cleared.Status != 204 {
		t.Fatalf("clear: status %d body %v, want 204", cleared.Status, cleared.Body)
	}
	listed = dispatchSettings(t, router, ChannelMemoriesRoute, `{"channelId":"c1"}`)
	if got := settingsArray(t, listed); len(got) != 0 {
		t.Fatalf("list after clear: %v, want []", got)
	}
	// Clearing an empty channel still answers 204.
	if again := dispatchSettings(t, router, ChannelMemoryClearRoute, `{"channelId":"c1"}`); again.Status != 204 {
		t.Fatalf("clear empty: status %d, want 204", again.Status)
	}
	if len(changed) < 4 {
		t.Fatalf("onMemoriesChanged fired %d times (%v), want create/update/delete/clear", len(changed), changed)
	}
}

func TestChannelMemoriesValidationAndBunRows(t *testing.T) {
	ctx := context.Background()
	router, channelStore, db := openChannelSettingsRouter(t, ChannelSettingsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)

	// A Bun-written automatic memory surfaces on list; a manual
	// update rewrites its origin and clears the source turn.
	if err := channelStore.EnsureChannelSettingsSchema(ctx); err != nil {
		t.Fatalf("EnsureChannelSettingsSchema: %v", err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_channel_memories
		 (memory_id, channel_id, text, normalized_text, origin, source_turn_id, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"m-bun", "c1", "Fato do Bun", "Fato do Bun", "automatic", "turn-1",
		"2026-12-01T00:00:00.000Z", "2026-12-02T00:00:00.000Z", 7); err != nil {
		t.Fatalf("seed memory: %v", err)
	}
	listed := dispatchSettings(t, router, ChannelMemoriesRoute, `{"channelId":"c1"}`)
	rows := settingsArray(t, listed)
	if len(rows) != 1 || rows[0]["origin"] != "automatic" || rows[0]["sourceTurnId"] != "turn-1" {
		t.Fatalf("list bun row: %v, want the automatic memory with its source turn", rows)
	}
	updated := dispatchSettings(t, router, ChannelMemoryUpdateRoute,
		`{"channelId":"c1","memoryId":"m-bun","text":"Fato editado"}`)
	body := channelBody(t, updated)
	if updated.Status != 200 || body["origin"] != "manual" || body["sourceTurnId"] != nil {
		t.Fatalf("update bun row: status %d body %v, want manual with null source turn", updated.Status, updated.Body)
	}

	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"blank text", ChannelMemoryCreateRoute, `{"channelId":"c1","text":"   "}`},
		{"text too long", ChannelMemoryCreateRoute, `{"channelId":"c1","text":"` + strings.Repeat("a", 501) + `"}`},
		{"missing text", ChannelMemoryCreateRoute, `{"channelId":"c1"}`},
		{"unexpected key", ChannelMemoryCreateRoute, `{"channelId":"c1","text":"x","extra":1}`},
		{"blank memory id", ChannelMemoryDeleteRoute, `{"channelId":"c1","memoryId":""}`},
	} {
		result := dispatchSettings(t, router, tc.path, tc.body)
		if result.Status != 400 || errorCode(t, result) != "invalid_request" {
			t.Errorf("%s: got status %d code %s body %v, want 400 invalid_request", tc.name, result.Status, errorCode(t, result), result.Body)
		}
	}
}

func TestChannelRoutinesCRUDRoundTrip(t *testing.T) {
	var changed []string
	router, _, _ := openChannelSettingsRouter(t, ChannelSettingsDeps{
		OnRoutinesChanged: func(channelID string) { changed = append(changed, channelID) },
	})
	saveChannel(t, router, "c1", channelDraftBasic)

	created := mustCreateChannelRoutine(t, router)
	routineID, _ := created["id"].(string)
	trigger, _ := created["trigger"].(map[string]any)
	if routineID == "" || created["channelId"] != "c1" || created["active"] != true ||
		created["limitPolicy"] != "wait" || created["missedPolicy"] != "skip" {
		t.Fatalf("create: %v, want the daily routine of c1 with default policies", created)
	}
	schedule, _ := trigger["schedule"].(map[string]any)
	if schedule["kind"] != "daily" || trigger["nextRunAt"] == nil || trigger["nextRunAt"] == "" {
		t.Fatalf("create trigger: %v, want a daily schedule with a nextRunAt", trigger)
	}
	triggerID := trigger["id"]

	listed := dispatchSettings(t, router, ChannelRoutinesRoute, `{"channelId":"c1"}`)
	if listed.Status != 200 {
		t.Fatalf("list: status %d body %v, want 200", listed.Status, listed.Body)
	}
	if rows := settingsArray(t, listed); len(rows) != 1 || rows[0]["id"] != routineID {
		t.Fatalf("list: %v, want the created routine", settingsArray(t, listed))
	}

	// A name-only update keeps the stored trigger untouched.
	renamed := dispatchSettings(t, router, ChannelRoutineUpdateRoute,
		`{"channelId":"c1","routineId":"`+routineID+`","name":"Daily report renamed"}`)
	if renamed.Status != 200 {
		t.Fatalf("rename: status %d body %v, want 200", renamed.Status, renamed.Body)
	}
	renamedBody := channelBody(t, renamed)
	if renamedBody["name"] != "Daily report renamed" {
		t.Fatalf("rename: %v, want the new name", renamedBody)
	}
	if got := renamedBody["trigger"].(map[string]any)["id"]; got != triggerID {
		t.Fatalf("rename trigger id: %v, want kept %v", got, triggerID)
	}

	// A schedule update replaces the trigger row (new trigger id).
	rescheduled := dispatchSettings(t, router, ChannelRoutineUpdateRoute,
		`{"channelId":"c1","routineId":"`+routineID+`","schedule":{"kind":"weekly","weekday":3,"time":"10:30"}}`)
	if rescheduled.Status != 200 {
		t.Fatalf("reschedule: status %d body %v, want 200", rescheduled.Status, rescheduled.Body)
	}
	rescheduledBody := channelBody(t, rescheduled)
	newTrigger := rescheduledBody["trigger"].(map[string]any)
	if newTrigger["id"] == triggerID || newTrigger["schedule"].(map[string]any)["kind"] != "weekly" {
		t.Fatalf("reschedule trigger: %v, want a fresh trigger with the weekly schedule", newTrigger)
	}

	// Deactivate + reactivate: the inactive one keeps its next run;
	// reactivation recomputes it (still a future stamp, trigger kept).
	deactivated := dispatchSettings(t, router, ChannelRoutineUpdateRoute,
		`{"channelId":"c1","routineId":"`+routineID+`","active":false}`)
	if deactivated.Status != 200 || channelBody(t, deactivated)["active"] != false {
		t.Fatalf("deactivate: status %d body %v, want inactive routine", deactivated.Status, deactivated.Body)
	}
	reactivated := dispatchSettings(t, router, ChannelRoutineUpdateRoute,
		`{"channelId":"c1","routineId":"`+routineID+`","active":true}`)
	if reactivated.Status != 200 || channelBody(t, reactivated)["active"] != true {
		t.Fatalf("reactivate: status %d body %v, want active routine", reactivated.Status, reactivated.Body)
	}
	if got := channelBody(t, reactivated)["trigger"].(map[string]any)["id"]; got != newTrigger["id"] {
		t.Fatalf("reactivate trigger id: %v, want kept %v", got, newTrigger["id"])
	}

	// An empty-effective update is a 400; an unknown routine is 404.
	empty := dispatchSettings(t, router, ChannelRoutineUpdateRoute,
		`{"channelId":"c1","routineId":"`+routineID+`"}`)
	if empty.Status != 400 || errorCode(t, empty) != "invalid_request" {
		t.Fatalf("empty update: status %d code %s, want 400 invalid_request", empty.Status, errorCode(t, empty))
	}
	unknown := dispatchSettings(t, router, ChannelRoutineUpdateRoute,
		`{"channelId":"c1","routineId":"ghost","name":"x"}`)
	if unknown.Status != 404 || errorCode(t, unknown) != "not_found" {
		t.Fatalf("update unknown routine: status %d code %s, want 404 not_found", unknown.Status, errorCode(t, unknown))
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{"once schedule on create", `{"channelId":"c1","name":"Once","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"once","date":"2030-01-01","time":"09:00"}}`},
		{"bad schedule minute", `{"channelId":"c1","name":"Bad","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"hourly","minute":99}}`},
		{"unknown timezone", `{"channelId":"c1","name":"Bad","instruction":"i","active":true,"timezone":"Nowhere/Nope","schedule":{"kind":"daily","time":"09:00"}}`},
		{"bad limit policy", `{"channelId":"c1","name":"Bad","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"},"limitPolicy":"later"}`},
		{"blank name", `{"channelId":"c1","name":"  ","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`},
		{"name too long", `{"channelId":"c1","name":"` + strings.Repeat("a", 81) + `","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`},
	} {
		result := dispatchSettings(t, router, ChannelRoutineCreateRoute, tc.body)
		if result.Status != 400 || errorCode(t, result) != "invalid_request" {
			t.Errorf("create %s: got status %d code %s body %v, want 400 invalid_request", tc.name, result.Status, errorCode(t, result), result.Body)
		}
	}
	// A once schedule supplied on update is likewise a 400.
	onceUpdate := dispatchSettings(t, router, ChannelRoutineUpdateRoute,
		`{"channelId":"c1","routineId":"`+routineID+`","schedule":{"kind":"once","date":"2030-01-01","time":"09:00"}}`)
	if onceUpdate.Status != 400 || errorCode(t, onceUpdate) != "invalid_request" {
		t.Fatalf("update with once schedule: status %d code %s, want 400 invalid_request", onceUpdate.Status, errorCode(t, onceUpdate))
	}

	removed := dispatchSettings(t, router, ChannelRoutineDeleteRoute,
		`{"channelId":"c1","routineId":"`+routineID+`"}`)
	if removed.Status != 204 {
		t.Fatalf("delete: status %d body %v, want 204", removed.Status, removed.Body)
	}
	listed = dispatchSettings(t, router, ChannelRoutinesRoute, `{"channelId":"c1"}`)
	if got := settingsArray(t, listed); len(got) != 0 {
		t.Fatalf("list after delete: %v, want []", got)
	}
	// Delete is idempotent (the Bun route's 204 even when gone).
	again := dispatchSettings(t, router, ChannelRoutineDeleteRoute,
		`{"channelId":"c1","routineId":"`+routineID+`"}`)
	if again.Status != 204 {
		t.Fatalf("delete again: status %d, want 204", again.Status)
	}
	if len(changed) < 4 {
		t.Fatalf("onRoutinesChanged fired %d times (%v), want create/update/delete", len(changed), changed)
	}
}

// fakeChannelRoutineTestRunner records the test call and answers a
// queued manual run, like the Bun scheduler's fresh test run.
type fakeChannelRoutineTestRunner struct {
	calls     int
	channelID string
	routineID string
}

func (f *fakeChannelRoutineTestRunner) TestChannelRoutine(_ context.Context, channelID, routineID string) (ChannelRoutineRun, error) {
	f.calls++
	f.channelID = channelID
	f.routineID = routineID
	return ChannelRoutineRun{
		ID: "run-test-1", ChannelID: channelID, RoutineID: routineID,
		Kind: "manual", ScheduledFor: "2026-12-09T00:00:00.000Z",
		RoutineName: "Daily report", Instruction: "Post the daily report.",
		Status: "queued", CreatedAt: "2026-12-09T00:00:00.000Z", UpdatedAt: "2026-12-09T00:00:00.000Z",
	}, nil
}

func TestChannelRoutineTestSeamAndRuns(t *testing.T) {
	ctx := context.Background()

	// Without a runner the test route is honest: existing routine
	// answers 400 unsupported, unknown routine 404.
	router, _, _ := openChannelSettingsRouter(t, ChannelSettingsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)
	created := mustCreateChannelRoutine(t, router)
	routineID, _ := created["id"].(string)

	unwired := dispatchSettings(t, router, ChannelRoutineTestRoute,
		`{"channelId":"c1","routineId":"`+routineID+`"}`)
	if unwired.Status != 400 || errorCode(t, unwired) != "unsupported" {
		t.Fatalf("test without runner: status %d code %s, want 400 unsupported", unwired.Status, errorCode(t, unwired))
	}
	ghost := dispatchSettings(t, router, ChannelRoutineTestRoute,
		`{"channelId":"c1","routineId":"ghost"}`)
	if ghost.Status != 404 || errorCode(t, ghost) != "not_found" {
		t.Fatalf("test unknown routine: status %d code %s, want 404 not_found", ghost.Status, errorCode(t, ghost))
	}

	// With a runner the route fires it and answers 201 with the run.
	fake := &fakeChannelRoutineTestRunner{}
	router2, channelStore, db := openChannelSettingsRouter(t, ChannelSettingsDeps{TestRunner: fake})
	saveChannel(t, router2, "c1", channelDraftBasic)
	created2 := mustCreateChannelRoutine(t, router2)
	routineID2, _ := created2["id"].(string)

	fired := dispatchSettings(t, router2, ChannelRoutineTestRoute,
		`{"channelId":"c1","routineId":"`+routineID2+`"}`)
	if fired.Status != 201 {
		t.Fatalf("test with runner: status %d body %v, want 201", fired.Status, fired.Body)
	}
	run := channelBody(t, fired)
	if run["id"] != "run-test-1" || run["kind"] != "manual" || run["channelId"] != "c1" ||
		run["triggerId"] != nil || run["requestMessageId"] != nil || run["error"] != nil {
		t.Fatalf("test run: %v, want the runner's queued manual run", run)
	}
	if fake.calls != 1 || fake.channelID != "c1" || fake.routineID != routineID2 {
		t.Fatalf("runner calls %d (%s/%s), want 1 (c1/%s)", fake.calls, fake.channelID, fake.routineID, routineID2)
	}

	// Runs list: stored runs newest first; a skipped (missed) run
	// is filtered out, exactly like the Bun route.
	if err := channelStore.EnsureChannelSettingsSchema(ctx); err != nil {
		t.Fatalf("EnsureChannelSettingsSchema: %v", err)
	}
	seedRun := func(id, createdAt, status string, missed *int) {
		var missedCount any
		if missed != nil {
			missedCount = *missed
		}
		if _, err := db.Exec(ctx,
			`INSERT INTO projection_channel_routine_runs
			 (run_id, routine_id, channel_id, trigger_id, run_kind, scheduled_for, routine_name,
			  instruction, request_message_id, status, error, created_at, updated_at,
			  last_event_sequence, missed_count, missed_until, run_source)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, routineID2, "c1", nil, "manual", createdAt, "Daily report",
			"Post the daily report.", nil, status, nil, createdAt, createdAt, 0, missedCount, nil, "test"); err != nil {
			t.Fatalf("seed run %s: %v", id, err)
		}
	}
	seedRun("run-old", "2026-12-08T00:00:00.000Z", "succeeded", nil)
	seedRun("run-new", "2026-12-09T00:00:00.000Z", "failed", nil)
	one := 1
	seedRun("run-skipped", "2026-12-10T00:00:00.000Z", "cancelled", &one)

	runs := dispatchSettings(t, router2, ChannelRoutineRunsRoute,
		`{"channelId":"c1","routineId":"`+routineID2+`"}`)
	if runs.Status != 200 {
		t.Fatalf("runs: status %d body %v, want 200", runs.Status, runs.Body)
	}
	rows := settingsArray(t, runs)
	if len(rows) != 2 || rows[0]["id"] != "run-new" || rows[1]["id"] != "run-old" {
		t.Fatalf("runs: %v, want [run-new run-old] (skipped filtered)", rows)
	}
	if rows[0]["status"] != "failed" || rows[0]["routineName"] != "Daily report" {
		t.Fatalf("runs[0]: %v, want the failed newest run", rows[0])
	}

	limited := dispatchSettings(t, router2, ChannelRoutineRunsRoute,
		`{"channelId":"c1","routineId":"`+routineID2+`","limit":1}`)
	if got := settingsArray(t, limited); len(got) != 1 || got[0]["id"] != "run-new" {
		t.Fatalf("runs limit 1: %v, want only run-new", got)
	}
	for _, body := range []string{
		`{"channelId":"c1","routineId":"` + routineID2 + `","limit":0}`,
		`{"channelId":"c1","routineId":"` + routineID2 + `","limit":101}`,
		`{"channelId":"c1","routineId":"` + routineID2 + `","limit":"many"}`,
	} {
		result := dispatchSettings(t, router2, ChannelRoutineRunsRoute, body)
		if result.Status != 400 || errorCode(t, result) != "invalid_request" {
			t.Errorf("runs bad limit %s: got status %d code %s, want 400 invalid_request", body, result.Status, errorCode(t, result))
		}
	}
	// An unknown routine lists empty against a known channel.
	emptyRuns := dispatchSettings(t, router2, ChannelRoutineRunsRoute,
		`{"channelId":"c1","routineId":"ghost"}`)
	if emptyRuns.Status != 200 || len(settingsArray(t, emptyRuns)) != 0 {
		t.Fatalf("runs unknown routine: status %d body %v, want 200 []", emptyRuns.Status, emptyRuns.Body)
	}
}

func TestChannelSettingsUnknownChannel404(t *testing.T) {
	router, _, _ := openChannelSettingsRouter(t, ChannelSettingsDeps{})
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"memories list", ChannelMemoriesRoute, `{"channelId":"ghost"}`},
		{"memory create", ChannelMemoryCreateRoute, `{"channelId":"ghost","text":"x"}`},
		{"memory update", ChannelMemoryUpdateRoute, `{"channelId":"ghost","memoryId":"m1","text":"x"}`},
		{"memory delete", ChannelMemoryDeleteRoute, `{"channelId":"ghost","memoryId":"m1"}`},
		{"memory clear", ChannelMemoryClearRoute, `{"channelId":"ghost"}`},
		{"routines list", ChannelRoutinesRoute, `{"channelId":"ghost"}`},
		{"routine create", ChannelRoutineCreateRoute, `{"channelId":"ghost","name":"n","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`},
		{"routine update", ChannelRoutineUpdateRoute, `{"channelId":"ghost","routineId":"r1","name":"x"}`},
		{"routine delete", ChannelRoutineDeleteRoute, `{"channelId":"ghost","routineId":"r1"}`},
		{"routine test", ChannelRoutineTestRoute, `{"channelId":"ghost","routineId":"r1"}`},
		{"routine runs", ChannelRoutineRunsRoute, `{"channelId":"ghost","routineId":"r1"}`},
	} {
		result := dispatchSettings(t, router, tc.path, tc.body)
		if result.Status != 404 || errorCode(t, result) != "not_found" {
			t.Errorf("%s unknown channel: got status %d code %s, want 404 not_found", tc.name, result.Status, errorCode(t, result))
		}
	}
}

func TestChannelSettingsHiddenMemberVisibility(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	router := NewRouter(newFakeStore(), "test")
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00.000Z"},
	}})
	channelStore := NewChannelStore(db, channelAgentExists)
	router.WithChannels(ChannelsDeps{Store: channelStore})
	router.WithChannelSettings(ChannelSettingsDeps{Store: channelStore})

	// c1 has only the hidden member a1; c2 also has a2 (the
	// channels_test.go visibility shape).
	saveChannel(t, router, "c1", `{"name":"Hidden","title":"t","instructions":"i","members":[{"agentId":"a1"}],"leadAgentId":"a1"}`)
	saveChannel(t, router, "c2", `{"name":"Shown","title":"t","instructions":"i","members":[{"agentId":"a1"},{"agentId":"a2"}],"leadAgentId":"a2"}`)

	// Seed settings on both channels through the local (owner) peer.
	for _, channelID := range []string{"c1", "c2"} {
		created := router.Dispatch(ctx, "POST", ChannelMemoryCreateRoute,
			json.RawMessage(`{"channelId":"`+channelID+`","text":"fato"}`))
		if created.Status != 201 {
			t.Fatalf("seed memory %s: status %d body %v, want 201", channelID, created.Status, created.Body)
		}
		routine := router.Dispatch(ctx, "POST", ChannelRoutineCreateRoute, json.RawMessage(
			`{"channelId":"`+channelID+`","name":"n","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`))
		if routine.Status != 201 {
			t.Fatalf("seed routine %s: status %d body %v, want 201", channelID, routine.Status, routine.Body)
		}
	}

	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"memories list", ChannelMemoriesRoute, `{"channelId":"c1"}`},
		{"memory create", ChannelMemoryCreateRoute, `{"channelId":"c1","text":"x"}`},
		{"memory clear", ChannelMemoryClearRoute, `{"channelId":"c1"}`},
		{"routines list", ChannelRoutinesRoute, `{"channelId":"c1"}`},
		{"routine create", ChannelRoutineCreateRoute, `{"channelId":"c1","name":"n","instruction":"i","active":true,"timezone":"UTC","schedule":{"kind":"daily","time":"09:00"}}`},
		{"routine delete", ChannelRoutineDeleteRoute, `{"channelId":"c1","routineId":"r1"}`},
		{"routine runs", ChannelRoutineRunsRoute, `{"channelId":"c1","routineId":"r1"}`},
	} {
		result := router.DispatchPeer(ctx, "POST", tc.path, member, json.RawMessage(tc.body))
		if result.Status != 404 || errorCode(t, result) != "not_found" {
			t.Errorf("member %s on all-hidden channel: got status %d code %s, want 404 not_found", tc.name, result.Status, errorCode(t, result))
		}
	}

	// The shown channel answers the member normally.
	shown := router.DispatchPeer(ctx, "POST", ChannelMemoriesRoute, member, json.RawMessage(`{"channelId":"c2"}`))
	if shown.Status != 200 || len(settingsArray(t, shown)) != 1 {
		t.Fatalf("member memories on shown channel: status %d body %v, want 200 with 1 memory", shown.Status, shown.Body)
	}
	shownRoutines := router.DispatchPeer(ctx, "POST", ChannelRoutinesRoute, member, json.RawMessage(`{"channelId":"c2"}`))
	if shownRoutines.Status != 200 || len(settingsArray(t, shownRoutines)) != 1 {
		t.Fatalf("member routines on shown channel: status %d body %v, want 200 with 1 routine", shownRoutines.Status, shownRoutines.Body)
	}

	// An admin peer sees the hidden channel's settings too.
	admin := PeerContext{SessionID: "s2", MemberID: "m2", Role: RoleAdmin}
	adminList := router.DispatchPeer(ctx, "POST", ChannelMemoriesRoute, admin, json.RawMessage(`{"channelId":"c1"}`))
	if adminList.Status != 200 || len(settingsArray(t, adminList)) != 1 {
		t.Fatalf("admin memories on hidden channel: status %d body %v, want 200 with 1 memory", adminList.Status, adminList.Body)
	}
}

func TestChannelSettingsUnattachedIs404(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{
		ChannelMemoriesRoute, ChannelMemoryCreateRoute, ChannelMemoryUpdateRoute,
		ChannelMemoryDeleteRoute, ChannelMemoryClearRoute, ChannelRoutinesRoute,
		ChannelRoutineCreateRoute, ChannelRoutineUpdateRoute, ChannelRoutineDeleteRoute,
		ChannelRoutineTestRoute, ChannelRoutineRunsRoute,
	} {
		result := router.Dispatch(ctx, "POST", path, json.RawMessage(`{"channelId":"c1"}`))
		if result.Status != 404 {
			t.Errorf("%s unattached: got status %d, want 404 route not found", path, result.Status)
		}
	}
}
