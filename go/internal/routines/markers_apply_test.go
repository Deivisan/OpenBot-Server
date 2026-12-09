package routines

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// Hermetic tests for the markers_apply call sites (lane
// markers_apply): unlike markers_wire_test.go, which drove the
// exported stamp helpers by hand, these tests only wire the
// producer (wire.Attach*) and then drive the REAL mutations —
// SaveRoutine/DeleteRoutine/CreateOnce/UpdateOnce and the
// scheduler execute/skip paths — asserting the stamps fired from
// inside those methods, after their commits. No manual stamp
// calls, zero network, temp DB via openTestStore.

// attachMarkersApplyWire wires a fresh fake sink onto store (+
// scheduler when given) and returns the sink.
func attachMarkersApplyWire(t *testing.T, store *Store, sch *Scheduler) *markersWireFakeSink {
	t.Helper()
	sink := &markersWireFakeSink{}
	wire := NewMarkersWire(sink)
	if wire == nil || !wire.Ready() {
		t.Fatalf("NewMarkersWire(fake) = %v, want a ready wiring", wire)
	}
	if sch != nil {
		if !wire.Attach(store, sch) {
			t.Fatalf("Attach(store, scheduler) = false, want true")
		}
	} else if !wire.AttachStore(store) {
		t.Fatalf("AttachStore = false, want true")
	}
	return sink
}

func TestMarkersApplySaveDeleteStampFromRealMutations(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	sink := attachMarkersApplyWire(t, store, nil)

	// Create commits inside SaveRoutine; the stamp must already
	// have fired when SaveRoutine returns.
	created, err := store.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Morning briefing"),
		Instruction: strptr("Summarise the news"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine create: %v", err)
	}
	markersWireWantItems(t, sink, []string{
		"routine-event:created:" + created.ID,
	})

	updated, err := store.SaveRoutine(ctx, "agent-1", created.ID, RoutineInput{
		Name: strptr("Evening briefing"),
	})
	if err != nil {
		t.Fatalf("SaveRoutine update: %v", err)
	}
	markersWireWantItems(t, sink, []string{
		"routine-event:created:" + created.ID,
		"routine-event:updated:" + created.ID,
	})

	// Delete stamps "deleted" with the pre-delete name, from
	// inside DeleteRoutine itself (BeforeDelete capture + post-
	// commit stamp).
	if err := store.DeleteRoutine(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("DeleteRoutine: %v", err)
	}
	markersWireWantItems(t, sink, []string{
		"routine-event:created:" + created.ID,
		"routine-event:updated:" + created.ID,
		"routine-event:deleted:" + created.ID,
	})
	calls := sink.snapshot()
	if calls[2].msg.Text != "Evening briefing" || calls[2].agentID != "agent-1" {
		t.Fatalf("deleted stamp = agent %q text %q, want agent-1 Evening briefing",
			calls[2].agentID, calls[2].msg.Text)
	}

	// Idempotent re-delete of a ghost stamps nothing.
	if err := store.DeleteRoutine(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("DeleteRoutine ghost: %v", err)
	}
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("sink calls after ghost delete = %d, want 3 (no ghost marker)", got)
	}

	// Unwired store: the same mutations stamp nothing (the
	// feature-off state stays a no-op).
	quiet := openTestStore(t)
	if _, err := quiet.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Quiet"),
		Instruction: strptr("do it"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	}); err != nil {
		t.Fatalf("SaveRoutine unwired: %v", err)
	}
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("sink calls = %d, want 3 (unwired store must not stamp)", got)
	}
	_ = updated
}

func TestMarkersApplyOnceStampsFromRealMutations(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	sink := attachMarkersApplyWire(t, store, nil)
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
	markersWireWantItems(t, sink, []string{
		"routine-event:created:" + created.ID,
	})

	if _, err := store.UpdateOnce(ctx, owner, created.ID, OnceInput{Name: strptr("Reminder 2")}); err != nil {
		t.Fatalf("UpdateOnce: %v", err)
	}
	markersWireWantItems(t, sink, []string{
		"routine-event:created:" + created.ID,
		"routine-event:updated:" + created.ID,
	})

	// Channel-owned one-shots persist but stamp nothing (the
	// StampOnce owner guard inside CreateOnce's call site).
	channel := Owner{Kind: "channel", ID: "ch-1"}
	if _, err := store.CreateOnce(ctx, channel, OnceInput{
		Name:        strptr("Channel reminder"),
		Instruction: strptr("ping"),
		Active:      boolptr(true),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"once","date":"2099-12-24","time":"18:00"}`),
	}); err != nil {
		t.Fatalf("CreateOnce channel: %v", err)
	}
	if got := len(sink.snapshot()); got != 2 {
		t.Fatalf("sink calls = %d, want 2 (channel once stamps nothing)", got)
	}
}

func TestMarkersApplySchedulerRunStampsFromTick(t *testing.T) {
	ctx := context.Background()

	t.Run("succeeded", func(t *testing.T) {
		store := openTestStore(t)
		// Routine saved unwired and forced due; wire attached
		// after, so only the run stamps can fire.
		created := saveDueRoutine(t, store, "agent-1", nil)
		exec := &fakeExecutor{}
		sch := NewScheduler(store, exec)
		sink := attachMarkersApplyWire(t, store, sch)

		if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(exec.calls) != 1 {
			t.Fatalf("executor calls = %d, want 1", len(exec.calls))
		}
		runID := exec.calls[0].RunID
		markersWireWantItems(t, sink, []string{
			"routine-run-event:running:" + created.ID + ":" + runID,
			"routine-run-event:succeeded:" + created.ID + ":" + runID,
		})
	})

	t.Run("failed", func(t *testing.T) {
		store := openTestStore(t)
		created := saveDueRoutine(t, store, "agent-1", nil)
		exec := &fakeExecutor{err: errors.New("boom")}
		sch := NewScheduler(store, exec)
		sink := attachMarkersApplyWire(t, store, sch)

		if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(exec.calls) != 1 {
			t.Fatalf("executor calls = %d, want 1", len(exec.calls))
		}
		runID := exec.calls[0].RunID
		markersWireWantItems(t, sink, []string{
			"routine-run-event:running:" + created.ID + ":" + runID,
			"routine-run-event:failed:" + created.ID + ":" + runID,
		})
	})

	t.Run("skip cancelled", func(t *testing.T) {
		store := openTestStore(t)
		created := saveDueRoutine(t, store, "agent-1", strptr("skip"))
		// A run still going: the occurrence is dropped as
		// "cancelled" (the fireScheduled skip path).
		if _, err := store.InsertRun(ctx, created, "scheduled", nil, "2026-01-02T00:00:00.000Z"); err != nil {
			t.Fatalf("InsertRun busy: %v", err)
		}
		exec := &fakeExecutor{}
		sch := NewScheduler(store, exec)
		sink := attachMarkersApplyWire(t, store, sch)

		if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(exec.calls) != 0 {
			t.Fatalf("executor calls = %d, want 0 (skip policy, run busy)", len(exec.calls))
		}
		runs, err := store.ListRuns(ctx, "agent-1", created.ID, 10)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		if len(runs) != 2 || runs[0].ID == "" {
			t.Fatalf("runs = %d, want 2 (busy + cancelled)", len(runs))
		}
		// Newest first: the cancelled drop carries the stamp.
		markersWireWantItems(t, sink, []string{
			"routine-run-event:cancelled:" + created.ID + ":" + runs[0].ID,
		})
	})
}

func TestMarkersApplyRunNowStampsFromExecute(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	created, err := store.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Manual"),
		Instruction: strptr("run me"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	exec := &fakeExecutor{}
	sch := NewScheduler(store, exec)
	sink := attachMarkersApplyWire(t, store, sch)

	run, err := sch.RunNow(ctx, "agent-1", created.ID)
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	markersWireWantItems(t, sink, []string{
		"routine-run-event:running:" + created.ID + ":" + run.ID,
		"routine-run-event:succeeded:" + created.ID + ":" + run.ID,
	})
}
