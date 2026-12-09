package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// fakeEventsTester is the manual-test producer double (the
// coordinator's adapter stand-in; see events_routines.go item 2).
type fakeEventsTester struct {
	calls []string
	err   error
}

func (f *fakeEventsTester) TestRoutine(_ context.Context, owner routines.Owner, routineID string) error {
	f.calls = append(f.calls, owner.Kind+"/"+owner.ID+"/"+routineID)
	return f.err
}

// fakeEventsRelay is the ingress-relay status double.
type fakeEventsRelay struct{ connected bool }

func (f *fakeEventsRelay) Connected() bool { return f.connected }

type eventsTestEnv struct {
	router *Router
	ws     *routines.WebhookStore
	ss     *routines.Store
	keys   *fakeWebhookKeys
	exec   *fakeWebhookExecutor
	tester *fakeEventsTester
	relay  *fakeEventsRelay
	deps   EventsRoutinesDeps
}

// openEventsTestEnv builds a router with the events routes over real
// routines stores (temp SQLite + temp obk1 key file). Only agent "a1"
// exists for owner resolution. withTester=false leaves the
// manual-test producer unwired (no test route, no announcement).
func openEventsTestEnv(t *testing.T, withTester bool) *eventsTestEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	routineStore := routines.NewStore(db, func(_ context.Context, id string) (bool, error) {
		return id == "a1", nil
	})
	env := &eventsTestEnv{
		ss:     routineStore,
		keys:   newFakeWebhookKeys(),
		exec:   &fakeWebhookExecutor{},
		tester: &fakeEventsTester{},
		relay:  &fakeEventsRelay{},
	}
	env.ws = routines.NewWebhookStore(routineStore, cipher, env.keys, env.exec, nil)
	env.deps = EventsRoutinesDeps{
		Webhooks:  env.ws,
		Schedules: routineStore,
		Relay:     env.relay,
	}
	if withTester {
		env.deps.Tester = env.tester
	}
	env.router = NewRouter(newFakeStore(), "test")
	env.router.AddRoutes(EventsRoutes(env.deps))
	return env
}

const eventsOwnerJSON = `"owner":{"kind":"agent","id":"a1"}`

func eventsWebhookSaveBody(name string) string {
	return fmt.Sprintf(
		`{%s,"name":%q,"instruction":"React to sales","active":true,"timezone":"UTC",`+
			`"trigger":{"kind":"webhook","eventType":"push","filters":[{"pointer":"/kind","value":"sale"}]}}`,
		eventsOwnerJSON, name)
}

const eventsScheduleSaveBody = `{` + eventsOwnerJSON + `,"name":"Daily","instruction":"Summarise","active":true,"timezone":"UTC",` +
	`"trigger":{"kind":"schedule","schedule":{"kind":"daily","time":"09:00"}}}`

func eventsSaveResult(t *testing.T, res Result) (eventsRoutineWire, any) {
	t.Helper()
	if res.Status != 200 {
		t.Fatalf("save: status %d body %v, want 200", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("save body type %T, want map", res.Body)
	}
	routine, ok := body["routine"].(eventsRoutineWire)
	if !ok {
		t.Fatalf("save routine type %T, want eventsRoutineWire", body["routine"])
	}
	return routine, body["secret"]
}

func eventsListResult(t *testing.T, res Result) []eventsRoutineWire {
	t.Helper()
	if res.Status != 200 {
		t.Fatalf("list: status %d body %v, want 200", res.Status, res.Body)
	}
	list, ok := res.Body.([]eventsRoutineWire)
	if !ok {
		t.Fatalf("list body type %T, want []eventsRoutineWire", res.Body)
	}
	return list
}

func (e *eventsTestEnv) listEvents(t *testing.T) []eventsRoutineWire {
	t.Helper()
	res := e.router.Dispatch(context.Background(), "POST", "/v1/admin/events/routines/list",
		json.RawMessage(`{`+eventsOwnerJSON+`}`))
	return eventsListResult(t, res)
}

func TestEventsStatusRoute(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)

	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/status", json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("status: status %d body %v, want 200", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok || body["supported"] != true || body["connected"] != false {
		t.Fatalf("status body = %v, want {supported:true connected:false} (no relay wired)", res.Body)
	}
	env.relay.connected = true
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/status", json.RawMessage(`{}`))
	if body, _ := res.Body.(map[string]any); body["connected"] != true {
		t.Fatalf("status with relay: body %v, want connected:true", res.Body)
	}
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/status",
		json.RawMessage(`{"bogus":1}`)); res.Status != 400 {
		t.Fatalf("status extra key: status %d, want 400", res.Status)
	}
}

func TestEventsListSaveWebhookRoutine(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)

	// Empty list is a pure array, never null.
	if raw, err := json.Marshal(env.listEvents(t)); err != nil || string(raw) != "[]" {
		t.Fatalf("empty list: body %s (err %v), want []", raw, err)
	}

	created, secretAny := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsWebhookSaveBody("Sales hook"))))
	secret, ok := secretAny.(*string)
	if !ok || secret == nil || !strings.HasPrefix(*secret, "whsec_") {
		t.Fatalf("create secret = %v, want one-time whsec_ plaintext", secretAny)
	}
	if created.ID == "" || created.Name != "Sales hook" || !created.Active {
		t.Fatalf("create routine = %+v, want named active routine", created)
	}
	if created.Owner.Kind != "agent" || created.Owner.ID != "a1" {
		t.Fatalf("create owner = %+v, want agent/a1", created.Owner)
	}
	if created.Trigger["kind"] != "webhook" || created.Trigger["eventType"] != "push" || created.Trigger["url"] != nil {
		t.Fatalf("create trigger = %v, want webhook/push/null url", created.Trigger)
	}
	if created.CreatedAt == "" || created.UpdatedAt == "" {
		t.Fatalf("create timestamps = %q/%q, want non-empty wire strings", created.CreatedAt, created.UpdatedAt)
	}
	// The plaintext secret appears once in this response and nowhere
	// in what a later list returns.
	if raw, _ := json.Marshal(env.listEvents(t)); strings.Contains(string(raw), *secret) {
		t.Fatalf("list leaks the signing secret: %s", raw)
	}

	// Update keeps the route and mints no new secret.
	updateBody := fmt.Sprintf(
		`{%s,"id":%q,"name":"Sales hook v2","instruction":"React to sales","active":false,"timezone":"UTC",`+
			`"trigger":{"kind":"webhook","eventType":null,"filters":[]}}`,
		eventsOwnerJSON, created.ID)
	updated, secretAny := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(updateBody)))
	if secretAny != nil {
		if s, ok := secretAny.(*string); !ok || s != nil {
			t.Fatalf("update secret = %v, want null (route kept)", secretAny)
		}
	}
	if updated.ID != created.ID || updated.Name != "Sales hook v2" || updated.Active || updated.Trigger["eventType"] != nil {
		t.Fatalf("update routine = %+v, want renamed inactive catch-all", updated)
	}
	if list := env.listEvents(t); len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("list after update = %+v, want the single webhook routine", list)
	}
}

func TestEventsSaveScheduleAndMergedList(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)

	sched, secretAny := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsScheduleSaveBody)))
	if secretAny != nil {
		t.Fatalf("schedule save secret = %v, want null", secretAny)
	}
	if sched.Trigger["kind"] != "schedule" {
		t.Fatalf("schedule trigger = %v, want kind schedule", sched.Trigger)
	}
	scheduleMap, ok := sched.Trigger["schedule"].(map[string]any)
	if !ok || scheduleMap["kind"] != "daily" || scheduleMap["time"] != "09:00" {
		t.Fatalf("schedule payload = %v, want daily 09:00", sched.Trigger["schedule"])
	}

	hook, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsWebhookSaveBody("Sales hook"))))

	list := env.listEvents(t)
	if len(list) != 2 {
		t.Fatalf("merged list = %+v, want schedule + webhook", list)
	}
	// Newest updated first: the hook was saved last.
	if list[0].ID != hook.ID || list[1].ID != sched.ID {
		t.Fatalf("merged list order = %s,%s, want hook (newest) then schedule", list[0].ID, list[1].ID)
	}

	// Schedule update with a limitPolicy round-trips it; the webhook
	// routine carries none until one is saved.
	updateBody := fmt.Sprintf(
		`{%s,"id":%q,"name":"Daily","instruction":"Summarise","active":true,"timezone":"UTC",`+
			`"trigger":{"kind":"schedule","schedule":{"kind":"hourly","minute":15}},"limitPolicy":"skip"}`,
		eventsOwnerJSON, sched.ID)
	updated, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(updateBody)))
	if updated.LimitPolicy == nil || *updated.LimitPolicy != "skip" {
		t.Fatalf("updated limitPolicy = %v, want skip", updated.LimitPolicy)
	}
	if sm, _ := updated.Trigger["schedule"].(map[string]any); sm["kind"] != "hourly" {
		t.Fatalf("updated schedule = %v, want hourly", updated.Trigger["schedule"])
	}
}

func TestEventsSaveConversionScheduleToWebhook(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)

	sched, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsScheduleSaveBody)))

	convertBody := fmt.Sprintf(
		`{%s,"id":%q,"name":"Daily","instruction":"Summarise","active":true,"timezone":"UTC",`+
			`"trigger":{"kind":"webhook","eventType":"push","filters":[]}}`,
		eventsOwnerJSON, sched.ID)
	converted, secretAny := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(convertBody)))
	if secret, ok := secretAny.(*string); !ok || secret == nil {
		t.Fatalf("conversion secret = %v, want a freshly minted secret", secretAny)
	}
	if converted.ID != sched.ID || converted.Trigger["kind"] != "webhook" {
		t.Fatalf("converted routine = %+v, want same id as webhook", converted)
	}
	list := env.listEvents(t)
	if len(list) != 1 || list[0].Trigger["kind"] != "webhook" {
		t.Fatalf("list after conversion = %+v, want one webhook routine (no schedule ghost)", list)
	}
	// Note: the reverse conversion (schedule save over a webhook id)
	// is blocked on coordinator addition #3 in events_routines.go
	// (recurring SaveRoutine cannot load a triggerless row yet).
}

func TestEventsDeleteRoutine(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)

	sched, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsScheduleSaveBody)))
	hook, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsWebhookSaveBody("Sales hook"))))

	refBody := func(id string) string {
		return fmt.Sprintf(`{"id":%q,%s}`, id, eventsOwnerJSON)
	}
	// Webhook delete goes through the webhook store (route + receipts).
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/delete", json.RawMessage(refBody(hook.ID)))
	if res.Status != 200 {
		t.Fatalf("delete webhook: status %d body %v, want 200", res.Status, res.Body)
	}
	if list := env.listEvents(t); len(list) != 1 || list[0].ID != sched.ID {
		t.Fatalf("list after webhook delete = %+v, want only the schedule routine", list)
	}
	// Schedule delete goes through the recurring store.
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/delete", json.RawMessage(refBody(sched.ID)))
	if res.Status != 200 {
		t.Fatalf("delete schedule: status %d body %v, want 200", res.Status, res.Body)
	}
	if list := env.listEvents(t); len(list) != 0 {
		t.Fatalf("list after schedule delete = %+v, want empty", list)
	}
	// Unknown routine, unknown agent and channel owner are 404.
	for name, body := range map[string]string{
		"unknown routine": refBody("no-such-routine"),
		"unknown agent":   fmt.Sprintf(`{"id":%q,"owner":{"kind":"agent","id":"ghost"}}`, sched.ID),
		"channel owner":   fmt.Sprintf(`{"id":%q,"owner":{"kind":"channel","id":"c1"}}`, sched.ID),
	} {
		if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/delete",
			json.RawMessage(body)); res.Status != 404 {
			t.Fatalf("delete %s: status %d body %v, want 404", name, res.Status, res.Body)
		}
	}
}

func TestEventsTestRoutine(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)
	hook, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsWebhookSaveBody("Sales hook"))))

	body := fmt.Sprintf(`{"id":%q,%s}`, hook.ID, eventsOwnerJSON)
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/test", json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("test: status %d body %v, want 200", res.Status, res.Body)
	}
	if empty, ok := res.Body.(map[string]any); !ok || len(empty) != 0 {
		t.Fatalf("test body = %v, want {}", res.Body)
	}
	if len(env.tester.calls) != 1 || env.tester.calls[0] != "agent/a1/"+hook.ID {
		t.Fatalf("tester calls = %v, want one manual test of the hook", env.tester.calls)
	}

	// A tester 404 (unknown routine) surfaces as 404.
	env.tester.err = routines.ErrNotFound("routine not found")
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/test",
		json.RawMessage(body)); res.Status != 404 {
		t.Fatalf("test unknown: status %d body %v, want 404", res.Status, res.Body)
	}
	env.tester.err = nil

	// Without a tester the route does not exist and the capability
	// stays unannounced (announce only with producer + test).
	bare := openEventsTestEnv(t, false)
	if res := bare.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/test",
		json.RawMessage(body)); res.Status != 404 {
		t.Fatalf("test without tester: status %d, want 404 (route unregistered)", res.Status)
	}
	if got := EventsCapabilities(bare.deps); len(got) != 0 {
		t.Fatalf("capabilities without tester = %v, want none", got)
	}
	if got := EventsCapabilities(env.deps); len(got) != 1 || got[0] != EventsCapability {
		t.Fatalf("capabilities with tester = %v, want [events-v1]", got)
	}
	// The other six routes still serve without the tester.
	if list := bare.listEvents(t); len(list) != 0 {
		t.Fatalf("bare list = %+v, want empty (routes served, unannounced)", list)
	}
}

func TestEventsRotateSecretRoute(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)
	hook, secretAny := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsWebhookSaveBody("Sales hook"))))
	original, _ := secretAny.(*string)

	body := fmt.Sprintf(`{"id":%q,%s}`, hook.ID, eventsOwnerJSON)
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/rotate-secret", json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("rotate: status %d body %v, want 200", res.Status, res.Body)
	}
	rotated, ok := res.Body.(map[string]any)["secret"].(string)
	if !ok || !strings.HasPrefix(rotated, "whsec_") || rotated == *original {
		t.Fatalf("rotated secret = %v, want a fresh whsec_ secret", res.Body)
	}
	// Rotating again mints yet another secret.
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/rotate-secret", json.RawMessage(body))
	if again, _ := res.Body.(map[string]any)["secret"].(string); again == "" || again == rotated {
		t.Fatalf("second rotate = %v, want another fresh secret", res.Body)
	}
	// Unknown routine and a schedule routine are 404 (no webhook route).
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/rotate-secret",
		json.RawMessage(fmt.Sprintf(`{"id":"no-such-routine",%s}`, eventsOwnerJSON))); res.Status != 404 {
		t.Fatalf("rotate unknown: status %d, want 404", res.Status)
	}
	sched, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsScheduleSaveBody)))
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/rotate-secret",
		json.RawMessage(fmt.Sprintf(`{"id":%q,%s}`, sched.ID, eventsOwnerJSON))); res.Status != 404 {
		t.Fatalf("rotate schedule routine: status %d, want 404", res.Status)
	}
}

func TestEventsListActivityRoute(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)
	hook, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsWebhookSaveBody("Sales hook"))))
	sched, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsScheduleSaveBody)))

	// One started receipt (filter-matching delivery) and, on a second
	// hook, one ignored (filter-mismatch) receipt.
	owner := routines.Owner{Kind: "agent", ID: "a1"}
	if _, err := env.ws.ReceiveWebhook(ctx, owner, hook.ID, routines.WebhookReceivedEvent{
		DeliveryID: "delivery-1", EventType: "push",
		Data: map[string]any{"kind": "sale"}, ReceivedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("ReceiveWebhook: %v", err)
	}
	if len(env.exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1 started run", len(env.exec.calls))
	}

	activityBody := func(id, extra string) string {
		return fmt.Sprintf(`{%s,"routineId":%q%s}`, eventsOwnerJSON, id, extra)
	}
	res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/activity",
		json.RawMessage(activityBody(hook.ID, "")))
	if res.Status != 200 {
		t.Fatalf("activity: status %d body %v, want 200", res.Status, res.Body)
	}
	receipts, ok := res.Body.([]routines.WebhookReceipt)
	if !ok || len(receipts) != 1 {
		t.Fatalf("activity body = %v, want 1 receipt", res.Body)
	}
	r := receipts[0]
	if r.Kind != "received" || r.DeliveryID != "delivery-1" || r.EventType != "push" ||
		r.Status != "started" || r.Reason != nil || r.RunID == nil || r.OccurredAt == "" {
		t.Fatalf("receipt = %+v, want received/started with a run", r)
	}
	if r.ID == "" {
		t.Fatalf("receipt id empty: %+v", r)
	}

	// Explicit limit 1 keeps the newest receipt; out-of-range and
	// non-integer limits are 400 (the Bun parser bound 1..500).
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/activity",
		json.RawMessage(activityBody(hook.ID, `,"limit":1`))); res.Status != 200 {
		t.Fatalf("activity limit=1: status %d body %v, want 200", res.Status, res.Body)
	}
	for _, bad := range []string{`"limit":0`, `"limit":501`, `"limit":1.5`, `"limit":"10"`, `"limit":null`} {
		body := fmt.Sprintf(`{%s,"routineId":%q,%s}`, eventsOwnerJSON, hook.ID, bad)
		if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/activity",
			json.RawMessage(body)); res.Status != 400 {
			t.Fatalf("activity %s: status %d, want 400", bad, res.Status)
		}
	}

	// A schedule routine exists but has no receipts: pure [].
	res = env.router.Dispatch(ctx, "POST", "/v1/admin/events/activity",
		json.RawMessage(activityBody(sched.ID, "")))
	if res.Status != 200 {
		t.Fatalf("activity schedule: status %d body %v, want 200", res.Status, res.Body)
	}
	if raw, _ := json.Marshal(res.Body); string(raw) != "[]" {
		t.Fatalf("activity schedule body = %s, want []", raw)
	}
	// Unknown routine 404.
	if res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/activity",
		json.RawMessage(activityBody("no-such-routine", ""))); res.Status != 404 {
		t.Fatalf("activity unknown: status %d, want 404", res.Status)
	}
}

func TestEventsSaveValidation(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)
	hook, _ := eventsSaveResult(t, env.router.Dispatch(ctx, "POST",
		"/v1/admin/events/routines/save", json.RawMessage(eventsWebhookSaveBody("Sales hook"))))

	prefix := `{` + eventsOwnerJSON + `,`
	webhookTrigger := `"trigger":{"kind":"webhook","eventType":"push","filters":[]}`
	scheduleTrigger := `"trigger":{"kind":"schedule","schedule":{"kind":"daily","time":"09:00"}}`

	// 129 filters and a 257-unit eventType exceed the codec bounds.
	manyFilters := strings.Repeat(`{"pointer":"/a","value":1},`, 129)
	manyFilters = strings.TrimSuffix(manyFilters, ",")
	longEventType := strings.Repeat("a", 257)

	astralName, err := json.Marshal(map[string]any{
		"owner":       map[string]any{"kind": "agent", "id": "a1"},
		"name":        strings.Repeat("\U0001F600", 41), // 82 UTF-16 units > 80
		"instruction": "x", "active": true, "timezone": "UTC",
		"trigger": map[string]any{"kind": "schedule", "schedule": map[string]any{"kind": "daily", "time": "09:00"}},
	})
	if err != nil {
		t.Fatalf("marshal astral body: %v", err)
	}

	cases := []struct {
		name string
		body string
		code string
	}{
		{"extra top-level key", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `,"bogus":1}`, "invalid_request"},
		{"missing name", prefix + `"instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "invalid_request"},
		{"blank name", prefix + `"name":"  ","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "invalid_request"},
		{"name 41 astral runes", string(astralName), "invalid_request"},
		{"name 81 units", prefix + `"name":"` + strings.Repeat("a", 81) + `","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "invalid_request"},
		{"blank instruction", prefix + `"name":"N","instruction":" ","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "invalid_request"},
		{"timezone 129 units", prefix + `"name":"N","instruction":"x","active":true,"timezone":"` + strings.Repeat("a", 129) + `",` + webhookTrigger + `}`, "invalid_request"},
		{"non-boolean active", prefix + `"name":"N","instruction":"x","active":"yes","timezone":"UTC",` + webhookTrigger + `}`, "invalid_request"},
		{"bad limitPolicy", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `,"limitPolicy":"run"}`, "invalid_request"},
		{"unknown agent", `{"owner":{"kind":"agent","id":"ghost"},"name":"N","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "not_found"},
		{"channel owner", `{"owner":{"kind":"channel","id":"c1"},"name":"N","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "not_found"},
		{"id too long", prefix + `"id":"` + strings.Repeat("a", 129) + `","name":"N","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "invalid_request"},
		{"unknown trigger kind", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"smoke"}}`, "invalid_request"},
		{"webhook trigger with url key", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"webhook","url":"https://x","eventType":null,"filters":[]}}`, "invalid_request"},
		{"eventType too long", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"webhook","eventType":"` + longEventType + `","filters":[]}}`, "invalid_request"},
		{"129 filters", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"webhook","eventType":null,"filters":[` + manyFilters + `]}}`, "invalid_request"},
		{"filter bad pointer", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"webhook","eventType":null,"filters":[{"pointer":"kind","value":1}]}}`, "invalid_request"},
		{"filter bad escape pointer", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"webhook","eventType":null,"filters":[{"pointer":"/~2","value":1}]}}`, "invalid_request"},
		{"filter object value", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"webhook","eventType":null,"filters":[{"pointer":"/a","value":{"x":1}}]}}`, "invalid_request"},
		{"filter extra key", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"webhook","eventType":null,"filters":[{"pointer":"/a","value":1,"x":1}]}}`, "invalid_request"},
		{"hourly minute 60", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"hourly","minute":60}}}`, "invalid_request"},
		{"daily bad time", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"daily","time":"9:00"}}}`, "invalid_request"},
		{"weekly weekday 7", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"weekly","weekday":7,"time":"09:00"}}}`, "invalid_request"},
		{"monthly day 0", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"monthly","day":0,"time":"09:00"}}}`, "invalid_request"},
		{"interval amount 0", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"interval","amount":0,"unit":"hours","anchorAt":"2026-01-01T00:00:00Z"}}}`, "invalid_request"},
		{"interval bad unit", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"interval","amount":2,"unit":"weeks","anchorAt":"2026-01-01T00:00:00Z"}}}`, "invalid_request"},
		{"interval bad anchor", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"interval","amount":2,"unit":"hours","anchorAt":"junk"}}}`, "invalid_request"},
		{"advanced empty months", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"advanced","months":[],"days":{"kind":"every-day"},"time":{"kind":"at-time","time":"09:00"}}}}`, "invalid_request"},
		{"advanced bad weekday", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"advanced","months":[1],"days":{"kind":"days-of-week","days":[7]},"time":{"kind":"at-time","time":"09:00"}}}}`, "invalid_request"},
		{"advanced every days unit", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"advanced","months":[1],"days":{"kind":"every-day"},"time":{"kind":"every","amount":2,"unit":"days"}}}}`, "invalid_request"},
		{"custom empty expression", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"custom","expression":""}}}`, "invalid_request"},
		{"once schedule kind", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"once","date":"2099-01-01","time":"09:00"}}}`, "invalid_request"},
		{"schedule extra key", prefix + `"name":"N","instruction":"x","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"daily","time":"09:00","minute":1}}}`, "invalid_request"},
		{"unknown id schedule update", prefix + `"id":"missing","name":"N","instruction":"x","active":true,"timezone":"UTC",` + scheduleTrigger + `}`, "not_found"},
		{"unknown id webhook update", prefix + `"id":"missing","name":"N","instruction":"x","active":true,"timezone":"UTC",` + webhookTrigger + `}`, "not_found"},
	}
	for _, tc := range cases {
		res := env.router.Dispatch(ctx, "POST", "/v1/admin/events/routines/save", json.RawMessage(tc.body))
		if res.Status != 200 && errorCode(t, res) != tc.code {
			t.Errorf("%s: got status %d body %v, want %s", tc.name, res.Status, res.Body, tc.code)
		}
		if res.Status == 200 {
			t.Errorf("%s: got 200 body %v, want %s", tc.name, res.Body, tc.code)
		}
	}
	// Nothing invalid was persisted: only the seeded hook remains.
	if list := env.listEvents(t); len(list) != 1 || list[0].ID != hook.ID {
		t.Fatalf("list after validation cases = %+v, want only the seeded hook", list)
	}
}

func TestEventsRoutesAdminGateAndCapabilities(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, true)

	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: "member"}
	res := env.router.DispatchPeer(ctx, "POST", "/v1/admin/events/routines/list", member,
		json.RawMessage(`{`+eventsOwnerJSON+`}`))
	if res.Status != 403 {
		t.Fatalf("member list: status %d body %v, want 403 admin_required", res.Status, res.Body)
	}
	admin := PeerContext{SessionID: "s1", MemberID: "m1", Role: "admin"}
	res = env.router.DispatchPeer(ctx, "POST", "/v1/admin/events/routines/list", admin,
		json.RawMessage(`{`+eventsOwnerJSON+`}`))
	if res.Status != 200 {
		t.Fatalf("admin list: status %d body %v, want 200", res.Status, res.Body)
	}

	// Route table shape: seven routes with the tester, six without.
	if got := len(EventsRoutes(env.deps)); got != 7 {
		t.Fatalf("routes with tester = %d, want 7", got)
	}
	bare := openEventsTestEnv(t, false)
	if got := len(EventsRoutes(bare.deps)); got != 6 {
		t.Fatalf("routes without tester = %d, want 6 (test unregistered)", got)
	}
	if got := EventsRoutes(EventsRoutinesDeps{}); len(got) != 0 {
		t.Fatalf("routes without deps = %v, want none", got)
	}
	if got := EventsCapabilities(EventsRoutinesDeps{}); len(got) != 0 {
		t.Fatalf("capabilities without deps = %v, want none", got)
	}
}
