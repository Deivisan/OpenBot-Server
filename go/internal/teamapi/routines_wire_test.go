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

type routinesWireStopperFake struct{ calls [][3]string }

func (f *routinesWireStopperFake) StopRoutineRun(_ context.Context, agentID, routineID, runID string) error {
	f.calls = append(f.calls, [3]string{agentID, routineID, runID})
	return nil
}

type routinesWireFakeEmitter struct{ events []map[string]any }

func (f *routinesWireFakeEmitter) EmitMap(payload map[string]any) {
	f.events = append(f.events, payload)
}

// routinesWireSetup builds a real routines store + webhook store
// over a temp database and attaches routines_rest through the
// wiring helper with the given dep mutations applied.
func routinesWireSetup(t *testing.T, mutate func(*RoutinesWireDeps)) (*Router, *routines.Store, string, RoutinesRestWiring) {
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
	deps := RoutinesWireDeps{
		Routines: routineStore,
		Webhook:  webhookStore,
		Stopper:  &routinesWireStopperFake{},
		UserData: dir,
		Now: func() time.Time {
			return time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		},
	}
	if mutate != nil {
		mutate(&deps)
	}
	wiring := NewRoutinesRestWiring(deps)
	router := NewRouter(newFakeStore(), "test")
	announced := wiring.Attach(router)
	t.Logf("routines_wire announced: %v", announced)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return router, routineStore, dir, wiring
}

func routinesWireHasCapability(list []string, name string) bool {
	for _, candidate := range list {
		if candidate == name {
			return true
		}
	}
	return false
}

func TestRoutinesWireDefaultsNeverAnnounceRunCommand(t *testing.T) {
	router, routineStore, dir, wiring := routinesWireSetup(t, nil)
	ctx := context.Background()
	routine, err := routineStore.SaveRoutine(ctx, "a1", "", routines.RoutineInput{
		Name:        routinesWireStrPtr("Daily"),
		Instruction: routinesWireStrPtr("do the thing"),
		Active:      routinesWireBoolPtr(true),
		Timezone:    routinesWireStrPtr("UTC"),
		Schedule:    []byte(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	_ = routine

	// Derivation: one store feeds Flows+Recovery; UserData derives
	// the automation root; AutomationServer stays false.
	if wiring.Deps.Flows != routineStore || wiring.Deps.Recovery != routineStore {
		t.Fatalf("Flows/Recovery = %p/%p, want the Routines store for both", wiring.Deps.Flows, wiring.Deps.Recovery)
	}
	if want := routines.AutomationRoot(dir); wiring.Deps.AutomationRoot != want {
		t.Fatalf("AutomationRoot = %q, want %q (derived from UserData)", wiring.Deps.AutomationRoot, want)
	}
	if wiring.Deps.AutomationServer {
		t.Fatal("AutomationServer must default to false")
	}

	// Flows + flow-stop + recovery announce; run-command must NOT
	// (no automation server), whatsapp never.
	for _, cap := range router.Capabilities() {
		switch cap {
		case RoutinesRestRunCommandCapability, RoutinesRestResultsWhatsAppCapability:
			t.Fatalf("capability %s announced without its producer", cap)
		}
	}
	for _, want := range []string{RoutinesRestFlowsCapability, RoutinesRestFlowStopCapability, RoutinesRestRecoveryCapability} {
		if !routinesWireHasCapability(router.Capabilities(), want) {
			t.Fatalf("capabilities %v, want %s announced", router.Capabilities(), want)
		}
	}

	// The wired routes actually serve: canvas lists the routine.
	res := router.Dispatch(ctx, "POST", routinesRestFlowsCanvasRoute, json.RawMessage(`{"agentId":"a1"}`))
	if res.Status != 200 {
		t.Fatalf("canvas via wiring: status %d body %v", res.Status, res.Body)
	}
}

func TestRoutinesWireAutomationServerOptInAndRootPrecedence(t *testing.T) {
	_, _, _, wiring := routinesWireSetup(t, func(deps *RoutinesWireDeps) {
		deps.AutomationServer = true
		deps.AutomationRoot = "/explicit/automation"
	})
	if !wiring.Deps.AutomationServer {
		t.Fatal("AutomationServer opt-in was not forwarded")
	}
	if wiring.Deps.AutomationRoot != "/explicit/automation" {
		t.Fatalf("AutomationRoot = %q, want explicit root to win over UserData", wiring.Deps.AutomationRoot)
	}
	// Re-attach on a fresh router to observe the announcement.
	router := NewRouter(newFakeStore(), "test")
	announced := wiring.Attach(router)
	if !routinesWireHasCapability(announced, RoutinesRestRunCommandCapability) {
		t.Fatalf("announced = %v, want run-command with AutomationServer=true + root + Recovery", announced)
	}
}

func TestRoutinesWireExplicitFlowsRecoveryOverrideRoutines(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	exists := func(_ context.Context, _ string) (bool, error) { return true, nil }
	shared := routines.NewStore(db, exists)
	flowsOnly := routines.NewStore(db, exists)
	wiring := NewRoutinesRestWiring(RoutinesWireDeps{Routines: shared, Flows: flowsOnly})
	if wiring.Deps.Flows != flowsOnly {
		t.Fatal("explicit Flows must win over Routines")
	}
	if wiring.Deps.Recovery != shared {
		t.Fatal("Recovery must fall back to Routines when unset")
	}
	if wiring.Deps.AutomationRoot != "" {
		t.Fatalf("AutomationRoot = %q, want empty with neither root nor UserData", wiring.Deps.AutomationRoot)
	}
	// AutomationServer=true alone must not announce run-command
	// without a root (the underlying attach gate).
	router := NewRouter(newFakeStore(), "test")
	announced := NewRoutinesRestWiring(RoutinesWireDeps{
		Routines: shared, AutomationServer: true,
	}).Attach(router)
	if routinesWireHasCapability(announced, RoutinesRestRunCommandCapability) {
		t.Fatalf("announced = %v, run-command without automation root must stay off", announced)
	}
}

func TestRoutinesWireAttachNilRouterAndZeroWiring(t *testing.T) {
	if got := NewRoutinesRestWiring(RoutinesWireDeps{}).Attach(nil); got != nil {
		t.Fatalf("Attach(nil) = %v, want nil", got)
	}
	router := NewRouter(newFakeStore(), "test")
	var zero RoutinesRestWiring
	if got := zero.Attach(router); len(got) != 0 {
		t.Fatalf("zero wiring announced %v, want none", got)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestRoutinesWireOnFlowsChangedFiresThroughAttach(t *testing.T) {
	var captured [][]string
	router, routineStore, _, _ := routinesWireSetup(t, func(deps *RoutinesWireDeps) {
		deps.OnFlowsChanged = func(agentIDs []string) {
			captured = append(captured, append([]string{}, agentIDs...))
		}
	})
	routine, err := routineStore.SaveRoutine(context.Background(), "a1", "", routines.RoutineInput{
		Name:        routinesWireStrPtr("Daily"),
		Instruction: routinesWireStrPtr("do the thing"),
		Active:      routinesWireBoolPtr(true),
		Timezone:    routinesWireStrPtr("UTC"),
		Schedule:    []byte(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	body := fmt.Sprintf(`{"agentId":"a1","nodeKey":"agent:a2","x":1,"y":2}`)
	res := router.Dispatch(context.Background(), "POST", routinesRestFlowsSavePositionRoute, json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("savePosition: status %d body %v", res.Status, res.Body)
	}
	if len(captured) != 1 || len(captured[0]) != 1 || captured[0][0] != "a1" {
		t.Fatalf("OnFlowsChanged captured = %v, want [[a1]] (routine %s)", captured, routine.ID)
	}
}

func TestRoutinesWireRoutineFlowsChangedEventProjector(t *testing.T) {
	for _, tc := range []struct {
		name    string
		agentID string
		wantOK  bool
	}{
		{name: "plain id", agentID: "a1", wantOK: true},
		{name: "empty id", agentID: "", wantOK: false},
		{name: "128 utf16 units", agentID: strings.Repeat("a", 128), wantOK: true},
		{name: "129 utf16 units", agentID: strings.Repeat("a", 129), wantOK: false},
		{name: "64 astral runes = 128 units", agentID: strings.Repeat("😀", 64), wantOK: true},
		{name: "65 astral runes = 130 units", agentID: strings.Repeat("😀", 65), wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := RoutinesWireRoutineFlowsChangedEvent(tc.agentID)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (event %v)", ok, tc.wantOK, ev)
			}
			if !ok {
				if ev != nil {
					t.Fatalf("event = %v, want nil on invalid id", ev)
				}
				return
			}
			if ev["type"] != "routine-flows-changed" || ev["agentId"] != tc.agentID || ev["botId"] != tc.agentID || len(ev) != 3 {
				t.Fatalf("event = %v, want exactly {type, agentId, botId} for %q", ev, tc.agentID)
			}
		})
	}
}

func TestRoutinesWireEmitRoutineFlowsChanged(t *testing.T) {
	emitter := &routinesWireFakeEmitter{}
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	tooLong := strings.Repeat("a", 129)

	emitted := RoutinesWireEmitRoutineFlowsChanged(emitter, []string{"a1", "a2", "a1", "", tooLong}, logf)
	if emitted != 2 {
		t.Fatalf("emitted = %d, want 2 (deduped a1 + a2)", emitted)
	}
	if len(emitter.events) != 2 || emitter.events[0]["agentId"] != "a1" || emitter.events[1]["agentId"] != "a2" {
		t.Fatalf("events = %v, want a1 then a2", emitter.events)
	}
	if len(logs) == 0 {
		t.Fatal("invalid ids must be logged, not silently dropped")
	}

	// No bridge: nil emitter logs per valid agent and emits zero.
	logs = nil
	if got := RoutinesWireEmitRoutineFlowsChanged(nil, []string{"a1"}, logf); got != 0 {
		t.Fatalf("nil emitter emitted = %d, want 0", got)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "agent=a1") {
		t.Fatalf("nil emitter logs = %v, want one agent=a1 line", logs)
	}

	// Typed nil must not panic (reflect guard) and emits zero.
	var typedNil *routinesWireFakeEmitter
	if got := RoutinesWireEmitRoutineFlowsChanged(typedNil, []string{"a1"}, nil); got != 0 {
		t.Fatalf("typed-nil emitter emitted = %d, want 0", got)
	}

	// Nil logf is accepted.
	if got := RoutinesWireEmitRoutineFlowsChanged(emitter, []string{"a3"}, nil); got != 1 {
		t.Fatalf("nil logf emitted = %d, want 1", got)
	}
}

func TestRoutinesWireOnRoutineFlowsChangedFromResolver(t *testing.T) {
	emitter := &routinesWireFakeEmitter{}
	bridgeUp := false
	hook := RoutinesWireOnRoutineFlowsChangedFromResolver(func() RoutinesWireEmitter {
		if !bridgeUp {
			return nil
		}
		return emitter
	}, nil)

	hook([]string{"a1"}) // before the bridge: log-only, no panic
	if len(emitter.events) != 0 {
		t.Fatalf("events before bridge = %v, want none", emitter.events)
	}
	bridgeUp = true
	hook([]string{"a1", "a2"})
	if len(emitter.events) != 2 {
		t.Fatalf("events after bridge = %v, want 2", emitter.events)
	}

	// Nil resolver: hook exists but only logs (never panics).
	nilHook := RoutinesWireOnRoutineFlowsChangedFromResolver(nil, nil)
	nilHook([]string{"a1"})
	direct := RoutinesWireOnRoutineFlowsChanged(emitter, nil)
	direct([]string{"a3"})
	if len(emitter.events) != 3 || emitter.events[2]["agentId"] != "a3" {
		t.Fatalf("events = %v, want last a3 from the direct hook", emitter.events)
	}
}

func routinesWireStrPtr(s string) *string { return &s }
func routinesWireBoolPtr(b bool) *bool    { return &b }
