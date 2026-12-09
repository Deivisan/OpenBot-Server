package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

type routinesRestStopperFake struct{ calls [][3]string }

func (f *routinesRestStopperFake) StopRoutineRun(_ context.Context, agentID, routineID, runID string) error {
	f.calls = append(f.calls, [3]string{agentID, routineID, runID})
	return nil
}

// routinesRestSetup builds a real routines store (agents a1/a2/a3 exist)
// plus a webhook store over the same temp database, and a router wired
// with the full routines_rest producer set.
func routinesRestSetup(t *testing.T, stopper *routinesRestStopperFake, allowed *bool) (*Router, *routines.Store, string) {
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
	agentExists := func(_ context.Context, id string) (bool, error) {
		switch id {
		case "a1", "a2", "a3":
			return true, nil
		default:
			return false, nil
		}
	}
	routineStore := routines.NewStore(db, agentExists)
	webhookStore := routines.NewWebhookStore(routineStore, cipher, nil, nil, nil)
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithRoutinesRestCapabilities(RoutinesRestDeps{
		Flows:            routineStore,
		Recovery:         routineStore,
		Webhook:          webhookStore,
		Stopper:          stopper,
		AutomationRoot:   "/data/automation",
		AutomationServer: true,
		AutomationAllowed: func(_ context.Context, _ string) (bool, error) {
			if allowed == nil {
				return true, nil
			}
			return *allowed, nil
		},
		Now: func() time.Time { return time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC) },
	})
	for _, want := range []string{
		RoutinesRestFlowsCapability, RoutinesRestFlowStopCapability,
		RoutinesRestRecoveryCapability, RoutinesRestRunCommandCapability,
	} {
		found := false
		for _, name := range announced {
			if name == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("announced = %v, want %s included", announced, want)
		}
	}
	for _, name := range announced {
		if name == RoutinesRestResultsWhatsAppCapability {
			t.Fatalf("announced = %v, whatsapp variant must stay unannounced", announced)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return router, routineStore, dir
}

func routinesRestCreateRoutine(t *testing.T, s *routines.Store, agentID string) routines.Routine {
	t.Helper()
	name, instruction, timezone := "Daily", "do the thing", "UTC"
	active := true
	routine, err := s.SaveRoutine(context.Background(), agentID, "", routines.RoutineInput{
		Name: &name, Instruction: &instruction, Active: &active, Timezone: &timezone,
		Schedule: []byte(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	return routine
}

func routinesRestDispatch(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	return router.Dispatch(context.Background(), "POST", path, json.RawMessage(body))
}

func routinesRestBody(t *testing.T, result Result) map[string]any {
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

func TestRoutinesRestCanvasConnectPosition(t *testing.T) {
	router, routineStore, _ := routinesRestSetup(t, &routinesRestStopperFake{}, nil)
	routine := routinesRestCreateRoutine(t, routineStore, "a1")

	res := routinesRestDispatch(t, router, routinesRestFlowsCanvasRoute, `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("canvas: status %d body %v", res.Status, res.Body)
	}
	canvas := routinesRestBody(t, res)
	rows, ok := canvas["routines"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("canvas routines = %v, want 1", canvas["routines"])
	}
	entry := rows[0].(map[string]any)
	routineWire := entry["routine"].(map[string]any)
	if routineWire["id"] != routine.ID {
		t.Fatalf("routine id = %v, want %s", routineWire["id"], routine.ID)
	}
	trigger := routineWire["trigger"].(map[string]any)
	if trigger["kind"] != "schedule" {
		t.Fatalf("trigger = %v, want schedule kind", trigger)
	}
	if links, _ := canvas["links"].([]any); len(links) != 0 {
		t.Fatalf("links = %v, want empty", links)
	}

	linked := routinesRestDispatch(t, router, routinesRestFlowsConnectRoute,
		`{"routineId":"`+routine.ID+`","fromAgentId":"a1","toAgentId":"a2","instruction":"summarize"}`)
	if linked.Status != 200 {
		t.Fatalf("connect: status %d body %v", linked.Status, linked.Body)
	}
	linkBody := routinesRestBody(t, linked)
	if linkBody["instruction"] != "summarize" || linkBody["fromAgentId"] != "a1" {
		t.Fatalf("link = %v", linkBody)
	}
	dup := routinesRestDispatch(t, router, routinesRestFlowsConnectRoute,
		`{"routineId":"`+routine.ID+`","fromAgentId":"a1","toAgentId":"a2"}`)
	if dup.Status != 400 {
		t.Fatalf("duplicate connect: status %d, want 400", dup.Status)
	}

	pos := routinesRestDispatch(t, router, routinesRestFlowsSavePositionRoute,
		`{"agentId":"a1","nodeKey":"agent:a2","x":12.5,"y":-3}`)
	if pos.Status != 200 {
		t.Fatalf("savePosition: status %d body %v", pos.Status, pos.Body)
	}
	bad := routinesRestDispatch(t, router, routinesRestFlowsSavePositionRoute,
		`{"agentId":"a1","nodeKey":"bogus","x":1,"y":2}`)
	if bad.Status != 400 {
		t.Fatalf("bad nodeKey: status %d, want 400", bad.Status)
	}

	again := routinesRestDispatch(t, router, routinesRestFlowsCanvasRoute, `{"agentId":"a1"}`)
	canvas = routinesRestBody(t, again)
	if links, _ := canvas["links"].([]any); len(links) != 1 {
		t.Fatalf("canvas links after connect = %v, want 1", links)
	}
	placed, _ := canvas["placedAgentIds"].([]any)
	if len(placed) != 1 || placed[0] != "a2" {
		t.Fatalf("placedAgentIds = %v, want [a2]", placed)
	}
	positions, _ := canvas["positions"].([]any)
	if len(positions) != 1 {
		t.Fatalf("positions = %v, want 1", positions)
	}

	unknown := routinesRestDispatch(t, router, routinesRestFlowsCanvasRoute, `{"agentId":"ghost"}`)
	if unknown.Status != 404 {
		t.Fatalf("canvas unknown agent: status %d, want 404", unknown.Status)
	}
}

func TestRoutinesRestFlowStop(t *testing.T) {
	stopper := &routinesRestStopperFake{}
	router, routineStore, _ := routinesRestSetup(t, stopper, nil)
	ctx := context.Background()
	routine := routinesRestCreateRoutine(t, routineStore, "a1")
	if _, err := routineStore.FlowCreateLink(ctx, "a1", routine.ID, "a1", "a2", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := routineStore.FlowCreateLink(ctx, "a1", routine.ID, "a2", "a3", nil); err != nil {
		t.Fatal(err)
	}
	runID, err := routineStore.InsertRun(ctx, routine, "manual", nil, "2026-12-09T09:00:00.000Z")
	if err != nil {
		t.Fatalf("InsertRun: %v", err)
	}
	if _, _, err := routineStore.FlowAddStep(ctx, runID, "a2", "handoff", "running", nil, nil); err != nil {
		t.Fatal(err)
	}
	wrong := routinesRestDispatch(t, router, routinesRestFlowStopRoute,
		`{"routineId":"other","runId":"`+runID+`"}`)
	if wrong.Status != 400 {
		t.Fatalf("stop wrong routine: status %d, want 400", wrong.Status)
	}
	res := routinesRestDispatch(t, router, routinesRestFlowStopRoute,
		`{"routineId":"`+routine.ID+`","runId":"`+runID+`"}`)
	if res.Status != 200 {
		t.Fatalf("stop: status %d body %v", res.Status, res.Body)
	}
	if len(stopper.calls) != 1 || stopper.calls[0] != [3]string{"a1", routine.ID, runID} {
		t.Fatalf("stopper calls = %v", stopper.calls)
	}
	steps, err := routineStore.FlowStepsForRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	byAgent := map[string]string{}
	for _, step := range steps {
		byAgent[step.AgentID] = step.Status
	}
	if byAgent["a2"] != "cancelled" || byAgent["a3"] != "skipped" {
		t.Fatalf("steps = %v, want a2 cancelled + a3 skipped", byAgent)
	}
}

func TestRoutinesRestRecoveryAndRunCommand(t *testing.T) {
	allowed := true
	router, routineStore, _ := routinesRestSetup(t, &routinesRestStopperFake{}, &allowed)
	ctx := context.Background()

	saved := routinesRestDispatch(t, router, routinesRestRecoverySaveRoute,
		`{"owner":{"kind":"agent","id":"a1"},"name":"Recovered","instruction":"wake up","active":true,"timezone":"UTC","trigger":{"kind":"schedule","schedule":{"kind":"daily","time":"08:00"}}}`)
	if saved.Status != 200 {
		t.Fatalf("recovery save schedule: status %d body %v", saved.Status, saved.Body)
	}
	savedBody := routinesRestBody(t, saved)
	savedRoutine := savedBody["routine"].(map[string]any)
	if savedBody["secret"] != nil {
		t.Fatalf("schedule save secret = %v, want null", savedBody["secret"])
	}
	routineID, _ := savedRoutine["id"].(string)
	if routineID == "" {
		t.Fatalf("saved routine = %v", savedRoutine)
	}
	ownerWire := savedRoutine["owner"].(map[string]any)
	if ownerWire["kind"] != "agent" || ownerWire["id"] != "a1" {
		t.Fatalf("owner = %v", ownerWire)
	}

	savedHook := routinesRestDispatch(t, router, routinesRestRecoverySaveRoute,
		`{"owner":{"kind":"agent","id":"a1"},"name":"Hooked","instruction":"on event","active":true,"timezone":"UTC","trigger":{"kind":"webhook","eventType":"push","filters":[]}}`)
	if savedHook.Status != 200 {
		t.Fatalf("recovery save webhook: status %d body %v", savedHook.Status, savedHook.Body)
	}
	hookBody := routinesRestBody(t, savedHook)
	if secret, _ := hookBody["secret"].(string); secret == "" {
		t.Fatalf("webhook save secret = %v, want minted secret", hookBody["secret"])
	}
	hookRoutine := hookBody["routine"].(map[string]any)["id"].(string)

	listed := routinesRestDispatch(t, router, routinesRestRecoveryListRoute,
		`{"owner":{"kind":"agent","id":"a1"}}`)
	if listed.Status != 200 {
		t.Fatalf("recovery list: status %d body %v", listed.Status, listed.Body)
	}
	raw, _ := json.Marshal(listed.Body)
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != 2 {
		t.Fatalf("recovery list = %v err=%v, want 2 routines", rows, err)
	}
	channel := routinesRestDispatch(t, router, routinesRestRecoveryListRoute,
		`{"owner":{"kind":"channel","id":"c1"}}`)
	if channel.Status != 404 {
		t.Fatalf("recovery channel owner: status %d, want honest 404", channel.Status)
	}

	routine, err := routineStore.LoadRoutine(ctx, "a1", routineID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := routineStore.InsertRun(ctx, routine, "manual", nil, "2026-12-09T08:00:00.000Z"); err != nil {
		t.Fatal(err)
	}
	runs := routinesRestDispatch(t, router, routinesRestRecoveryRunsRoute,
		`{"owner":{"kind":"agent","id":"a1"},"routineId":"`+routineID+`","limit":10}`)
	if runs.Status != 200 {
		t.Fatalf("recovery runs: status %d body %v", runs.Status, runs.Body)
	}
	raw, _ = json.Marshal(runs.Body)
	var runRows []map[string]any
	if err := json.Unmarshal(raw, &runRows); err != nil || len(runRows) != 1 {
		t.Fatalf("runs = %v err=%v, want 1", runRows, err)
	}
	if _, hasAgent := runRows[0]["agentId"]; hasAgent {
		t.Fatalf("recovery run carries agentId (%v); codec has no such field", runRows[0])
	}
	badLimit := routinesRestDispatch(t, router, routinesRestRecoveryRunsRoute,
		`{"owner":{"kind":"agent","id":"a1"},"routineId":"`+routineID+`","limit":0}`)
	if badLimit.Status != 400 {
		t.Fatalf("runs limit 0: status %d, want 400", badLimit.Status)
	}

	cmd := routinesRestDispatch(t, router, routinesRestRunCommandRoute,
		`{"agentId":"a1","routineId":"`+hookRoutine+`"}`)
	if cmd.Status != 200 {
		t.Fatalf("run-command (webhook routine): status %d body %v", cmd.Status, cmd.Body)
	}
	command := routinesRestBody(t, cmd)["command"].(string)
	if !strings.Contains(command, "/v1/agents/a1/routines/"+hookRoutine+"/run") {
		t.Fatalf("command = %q", command)
	}
	missing := routinesRestDispatch(t, router, routinesRestRunCommandRoute,
		`{"agentId":"a1","routineId":"nope"}`)
	if missing.Status != 409 {
		t.Fatalf("run-command unknown routine: status %d, want 409", missing.Status)
	}
	allowed = false
	denied := routinesRestDispatch(t, router, routinesRestRunCommandRoute,
		`{"agentId":"a1","routineId":"`+routineID+`"}`)
	if denied.Status != 409 {
		t.Fatalf("run-command automation off: status %d, want 409", denied.Status)
	}
}

func TestRoutinesRestUnwiredHonest(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithRoutinesRestCapabilities(RoutinesRestDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, tc := range []struct{ path, body string }{
		{routinesRestFlowsCanvasRoute, `{"agentId":"a1"}`},
		{routinesRestFlowStopRoute, `{"routineId":"r1","runId":"run1"}`},
		{routinesRestRecoveryListRoute, `{"owner":{"kind":"agent","id":"a1"}}`},
		{routinesRestRunCommandRoute, `{"agentId":"a1","routineId":"r1"}`},
	} {
		res := routinesRestDispatch(t, router, tc.path, tc.body)
		if res.Status != 400 {
			t.Errorf("%s unwired: status %d, want honest 400", tc.path, res.Status)
		}
	}
	for _, cap := range router.Capabilities() {
		switch cap {
		case RoutinesRestFlowsCapability, RoutinesRestFlowStopCapability,
			RoutinesRestRecoveryCapability, RoutinesRestRunCommandCapability,
			RoutinesRestResultsWhatsAppCapability:
			t.Errorf("capability %s announced without producer", cap)
		}
	}
}

func TestRoutinesRestWhatsAppCodecPure(t *testing.T) {
	connections := []RoutineResultConnection{
		{ConnectionID: "c1", Platform: "whatsapp", ConnectionName: "WA", Places: []RoutineResultPlace{{ID: "p1", Name: "Chat"}}},
		{ConnectionID: "c2", Platform: "slack", ConnectionName: "SL"},
		{ConnectionID: "c3", Platform: "muse", ConnectionName: "MU"},
	}
	base := RoutinesRestFilterResultsConnections(connections, false)
	if len(base) != 1 || base[0].Platform != "slack" {
		t.Fatalf("base filter = %+v, want slack only", base)
	}
	withWA := RoutinesRestFilterResultsConnections(connections, true)
	if len(withWA) != 2 || withWA[0].Platform != "whatsapp" {
		t.Fatalf("whatsapp filter = %+v, want whatsapp+slack", withWA)
	}
	options := `{"connections":[{"connectionId":"c1","platform":"whatsapp","connectionName":"WA","places":[{"id":"p1","name":"Chat"}],"placesFailed":false}]}`
	if !RoutinesRestResultsWhatsAppResponseValid(RoutineResultOptionsRoute, []byte(options)) {
		t.Fatal("whatsapp options answer must validate")
	}
	if RoutinesRestResultsWhatsAppResponseValid("/v1/nope", []byte(options)) {
		t.Fatal("unknown path must not validate")
	}
	if !RoutinesRestResultsWhatsAppResponseValid(RoutineResultDestinationRoute, []byte(`{"destination":null}`)) {
		t.Fatal("null destination must validate")
	}
	badPlatform := `{"destination":{"connectionId":"c1","platform":"muse","connectionName":"X","placeId":"p1","placeName":"Chat"}}`
	if RoutinesRestResultsWhatsAppResponseValid(RoutineResultDestinationRoute, []byte(badPlatform)) {
		t.Fatal("unknown platform must not validate")
	}
}
