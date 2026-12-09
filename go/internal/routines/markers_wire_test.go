package routines

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

// Hermetic tests for the markers_wire wiring (markers_wire.go):
// a mutex-guarded fake sink stands in for the teamapi SQLStore
// adapter, the Store runs on a temp DB (openTestStore), zero
// network. The stamp helpers are driven in the exact sequence
// the coordinator lines will run them (commit -> stamp), which is
// the integration this lane owns; the markers_final lane already
// covers the raw emitter/sink seam.

// markersWireFakeSink records every AppendMarker call.
type markersWireFakeSink struct {
	mu       sync.Mutex
	calls    []markersWireSinkCall
	err      error
	honorCtx bool
}

type markersWireSinkCall struct {
	agentID string
	msg     MarkerMessage
}

func (f *markersWireFakeSink) AppendMarker(ctx context.Context, agentID string, msg MarkerMessage) error {
	if f.honorCtx {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, markersWireSinkCall{agentID: agentID, msg: msg})
	return f.err
}

func (f *markersWireFakeSink) snapshot() []markersWireSinkCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]markersWireSinkCall(nil), f.calls...)
}

func markersWireWantItems(t *testing.T, sink *markersWireFakeSink, want []string) {
	t.Helper()
	calls := sink.snapshot()
	if len(calls) != len(want) {
		t.Fatalf("sink calls = %d, want %d (%v)", len(calls), len(want), want)
	}
	for i, item := range want {
		if calls[i].msg.ItemType != item {
			t.Fatalf("call %d itemType = %q, want %q", i, calls[i].msg.ItemType, item)
		}
	}
}

func TestMarkersWireSaveDeleteStamps(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	sink := &markersWireFakeSink{}
	wire := NewMarkersWire(sink)
	if wire == nil || !wire.Ready() {
		t.Fatalf("NewMarkersWire(fake) = %v, want a ready wiring", wire)
	}
	sch := NewScheduler(store, &fakeExecutor{})
	if !wire.Attach(store, sch) {
		t.Fatalf("Attach(store, scheduler) = false, want true")
	}

	// Create: SaveRoutine commits, then the coordinator line stamps.
	created, err := store.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Morning briefing"),
		Instruction: strptr("Summarise the news"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine create: %v", err)
	}

	// Update: same stamp, updated action, new name.
	updated, err := store.SaveRoutine(ctx, "agent-1", created.ID, RoutineInput{
		Name: strptr("Evening briefing"),
	})
	if err != nil {
		t.Fatalf("SaveRoutine update: %v", err)
	}
	_ = updated

	// Delete: the store stamps deleted after commit.
	if err := store.DeleteRoutine(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("DeleteRoutine: %v", err)
	}

	markersWireWantItems(t, sink, []string{
		"routine-event:created:" + created.ID,
		"routine-event:updated:" + created.ID,
		"routine-event:deleted:" + created.ID,
	})
	calls := sink.snapshot()
	wantTexts := []string{"Morning briefing", "Evening briefing", "Evening briefing"}
	for i, call := range calls {
		if call.agentID != "agent-1" || call.msg.Text != wantTexts[i] ||
			call.msg.Author != "system" || call.msg.Status != "completed" {
			t.Fatalf("call %d = agent %q msg %+v, want agent-1 text %q system/completed",
				i, call.agentID, call.msg, wantTexts[i])
		}
	}
}

func TestMarkersWireUnwiredStoreStampsNothing(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t) // no AttachMarkersWire: feature off
	created, err := store.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Quiet routine"),
		Instruction: strptr("do it"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	if store.MarkersWireStampSave(ctx, "agent-1", true, created) {
		t.Fatalf("stamp on unwired store = true, want false")
	}
	if _, found := store.MarkersWireBeforeDelete(ctx, "agent-1", created.ID); found {
		t.Fatalf("BeforeDelete on unwired store found=%v, want false (no load, no marker)", found)
	}
	sch := NewScheduler(store, &fakeExecutor{})
	if sch.MarkersWireStampRun(ctx, created, "run-1", "running") {
		t.Fatalf("run stamp on unwired scheduler = true, want false")
	}
}

func TestMarkersWireFinishRunStamps(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	sink := &markersWireFakeSink{}
	wire := NewMarkersWire(sink)
	// Store-only attach: the scheduler stamp falls back to the
	// store wiring (the shared-wire daemon shape).
	if !wire.AttachStore(store) {
		t.Fatalf("AttachStore = false, want true")
	}
	sch := NewScheduler(store, &fakeExecutor{})

	routine, err := store.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Hourly"),
		Instruction: strptr("tick"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"interval","amount":1,"unit":"hours","anchorAt":"2026-01-01T00:00:00Z"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	// SaveRoutine auto-stamps the routine event; clear it so this
	// test observes only the run stamps below.
	sink.mu.Lock()
	sink.calls = nil
	sink.mu.Unlock()

	// execute() shape: InsertRun -> FinishRun(running) -> stamp ->
	// FinishRun(succeeded) -> stamp.
	runID, err := store.InsertRun(ctx, routine, "scheduled", nil, "")
	if err != nil {
		t.Fatalf("InsertRun: %v", err)
	}
	if err := store.FinishRun(ctx, runID, "running", nil); err != nil {
		t.Fatalf("FinishRun running: %v", err)
	}
	if !sch.MarkersWireStampRun(ctx, routine, runID, "running") {
		t.Fatalf("stamp running = false, want posted")
	}
	if err := store.FinishRun(ctx, runID, "succeeded", nil); err != nil {
		t.Fatalf("FinishRun succeeded: %v", err)
	}
	if !sch.MarkersWireStampRun(ctx, routine, runID, "succeeded") {
		t.Fatalf("stamp succeeded = false, want posted")
	}

	// Failed shape, plus the skip-drop cancelled shape.
	failedID, err := store.InsertRun(ctx, routine, "scheduled", nil, "")
	if err != nil {
		t.Fatalf("InsertRun failed shape: %v", err)
	}
	msg := "boom"
	if err := store.FinishRun(ctx, failedID, "failed", &msg); err != nil {
		t.Fatalf("FinishRun failed: %v", err)
	}
	if !sch.MarkersWireStampRun(ctx, routine, failedID, "failed") {
		t.Fatalf("stamp failed = false, want posted")
	}
	skipID, err := store.InsertRun(ctx, routine, "scheduled", nil, "")
	if err != nil {
		t.Fatalf("InsertRun skip shape: %v", err)
	}
	skipMsg := "the previous run was still going"
	if err := store.FinishRun(ctx, skipID, "cancelled", &skipMsg); err != nil {
		t.Fatalf("FinishRun cancelled: %v", err)
	}
	if !sch.MarkersWireStampRun(ctx, routine, skipID, "cancelled") {
		t.Fatalf("stamp cancelled = false, want posted")
	}

	// Queued never stamps (Bun rule, builder-enforced).
	if sch.MarkersWireStampRun(ctx, routine, runID, "queued") {
		t.Fatalf("stamp queued = true, want false (queued never stamps)")
	}

	markersWireWantItems(t, sink, []string{
		"routine-run-event:running:" + routine.ID + ":" + runID,
		"routine-run-event:succeeded:" + routine.ID + ":" + runID,
		"routine-run-event:failed:" + routine.ID + ":" + failedID,
		"routine-run-event:cancelled:" + routine.ID + ":" + skipID,
	})
	for _, call := range sink.snapshot() {
		if call.agentID != "agent-1" || call.msg.Text != "Hourly" {
			t.Fatalf("run stamp = agent %q msg %+v, want agent-1 text Hourly", call.agentID, call.msg)
		}
	}
}

func TestMarkersWireOnceStamps(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	sink := &markersWireFakeSink{}
	if !store.AttachMarkersWire(NewMarkersWire(sink)) {
		t.Fatalf("AttachMarkersWire = false, want true")
	}
	owner := Owner{Kind: "agent", ID: "agent-1"}
	created, err := store.CreateOnce(ctx, owner, OnceInput{
		Name:        strptr("Reminder"),
		Instruction: strptr("ping me"),
		Active:      boolptr(true),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"once","date":"2099-12-24","time":"18:00"}`),
	})
	if err != nil {
		t.Fatalf("CreateOnce: %v", err)
	}
	if _, err := store.UpdateOnce(ctx, owner, created.ID, OnceInput{Name: strptr("Reminder 2")}); err != nil {
		t.Fatalf("UpdateOnce: %v", err)
	}
	// Channel-owned one-shots stamp nothing (no agent thread).
	channel := Owner{Kind: "channel", ID: "ch-1"}
	if store.MarkersWireStampOnce(ctx, channel, MarkerActionCreated, created) {
		t.Fatalf("stamp channel once = true, want false")
	}
	markersWireWantItems(t, sink, []string{
		"routine-event:created:" + created.ID,
		"routine-event:updated:" + created.ID,
	})
}

func TestMarkersWireNilAndTypedNilSink(t *testing.T) {
	t.Parallel()
	if wire := NewMarkersWire(nil); wire != nil {
		t.Fatalf("NewMarkersWire(nil) = %v, want nil wiring", wire)
	}
	var typedNil *markersWireFakeSink
	if wire := NewMarkersWire(typedNil); wire != nil {
		t.Fatalf("NewMarkersWire(typed-nil) = %v, want nil wiring", wire)
	}
	var wire *MarkersWire
	if wire.Ready() || wire.Sink() != nil || wire.Emitter().Sink != nil {
		t.Fatalf("nil wiring must be inert (no ready, no sink)")
	}
	if wire.AttachStore(openTestStore(t)) || wire.AttachScheduler(nil) {
		t.Fatalf("nil wiring Attach must install nothing")
	}
	store := openTestStore(t)
	if store.AttachMarkersWire(nil) {
		t.Fatalf("AttachMarkersWire(nil) = true, want false")
	}
	if store.MarkersWireStampSave(context.Background(), "agent-1", true, Routine{ID: "r-1", Name: "X"}) {
		t.Fatalf("stamp after failed attach = true, want false")
	}
}

func TestMarkersWireSinkErrorAndContextAreBestEffort(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	sink := &markersWireFakeSink{err: errors.New("sink down")}
	if !store.AttachMarkersWire(NewMarkersWire(sink)) {
		t.Fatalf("AttachMarkersWire = false, want true")
	}
	// The mutation commits; the stamp reports not-posted and the
	// routine is still there (a lost marker never fails a save).
	created, err := store.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Fragile marker"),
		Instruction: strptr("do it"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	if store.MarkersWireStampSave(ctx, "agent-1", true, created) {
		t.Fatalf("stamp with failing sink = true, want false")
	}
	if _, err := store.LoadRoutine(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("routine lost after sink failure: %v", err)
	}

	// Cancelled ctx reaches the sink: no call recorded, no post.
	honoring := &markersWireFakeSink{honorCtx: true}
	store2 := openTestStore(t)
	if !store2.AttachMarkersWire(NewMarkersWire(honoring)) {
		t.Fatalf("AttachMarkersWire honoring = false, want true")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if store2.MarkersWireStampSave(cancelled, "agent-1", true, Routine{ID: "r-1", Name: "X"}) {
		t.Fatalf("stamp with cancelled ctx = true, want false")
	}
	if got := len(honoring.snapshot()); got != 0 {
		t.Fatalf("honoring sink calls = %d, want 0 on cancelled ctx", got)
	}
}
