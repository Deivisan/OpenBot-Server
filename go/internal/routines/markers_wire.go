package routines

import (
	"context"
	"reflect"
	"sync"
)

// Wiring for the markers_final producer seam (lane markers_wire):
// the one construction site that turns a MarkerSink into the live
// MarkerEmitter the Store and the Scheduler stamp with after each
// committed routine mutation and each run transition.
//
// Why a registry instead of a struct field: markers_final left the
// seam as best-effort hooks taking the emitter as a parameter
// (markersFinalStampRun / markersFinalStampRoutine) because adding
// a `MarkerEmitter` field to Scheduler/Store means editing the
// shared scheduler.go / store.go. This lane delivers the wiring
// without touching them, following the turns precedent
// (uiBlockFinalWiringStates): a sync.Map keyed by the concrete
// *Store / *Scheduler pointer holds the installed *MarkersWire,
// and the exported stamp helpers below resolve it at call time.
//
// What the coordinator still owns is only the call sites — one
// line each, after the existing commit/finish, listed exactly in
// docs/lanes/markers_wire.md (scheduler execute + skip drop,
// store Save/Delete, once Create/Update). Until those lines land,
// the stamps never fire and nothing is announced; the helpers are
// nevertheless fully exercised by the hermetic tests, which drive
// the real Store (temp DB) and fake sink through the exact
// sequence the coordinator lines will run.
//
// Honesty rules kept here:
//
//   - No fabricated producer: NewMarkersWire with a nil or
//     typed-nil sink returns nil, Ready() is false, Attach*
//     installs nothing, and every stamp helper is a no-op
//     returning posted=false. Only a real sink (in production
//     teamapi.MarkersFinalSink over the SQLStore) stamps.
//   - Best-effort stamps: a stamp helper drops sink errors and
//     reports only whether the sink accepted the message. A lost
//     marker never fails the routine mutation or the run whose
//     commit already succeeded (the markers_final posture).
//   - Context propagates: ctx is the caller's (the mutation, the
//     scheduler tick) and is handed to the sink verbatim; nothing
//     here starts a fresh background context.

// markersWireStoreStates / markersWireSchedulerStates are the
// per-target wiring slots (sync.Map so concurrent Attach (daemon
// startup) and stamps (scheduler goroutine, request handlers)
// never race on a struct field this lane cannot add).
var (
	markersWireStoreStates     sync.Map // *Store -> *MarkersWire
	markersWireSchedulerStates sync.Map // *Scheduler -> *MarkersWire
)

// MarkersWire is the installed marker producer for one host: an
// immutable MarkerEmitter over the sink that persists routine
// markers into the agent conversation. The same instance goes to
// the Store and the Scheduler (Attach), so both stamps share one
// sink. Safe for concurrent use (the emitter is immutable and the
// sink implementations tolerate the store's concurrency).
type MarkersWire struct {
	emitter MarkerEmitter
}

// NewMarkersWire builds the wiring over sink. A nil sink —
// including a typed-nil pointer wrapped in the interface, the
// repo's recurring trap (e.g. teamapi.NewMarkersFinalSink(nil)) —
// yields a nil wiring: no stamps, no announcement, exactly the
// pre-wiring host state.
func NewMarkersWire(sink MarkerSink) *MarkersWire {
	if !markersWireSinkPresent(sink) {
		return nil
	}
	return &MarkersWire{emitter: MarkerEmitter{Sink: sink}}
}

// markersWireSinkPresent reports whether sink carries a real
// producer behind the interface (non-nil and not a typed nil).
func markersWireSinkPresent(sink MarkerSink) bool {
	if sink == nil {
		return false
	}
	v := reflect.ValueOf(sink)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return !v.IsNil()
	default:
		return true
	}
}

// Ready reports whether the wiring carries a real sink. Nil-safe:
// the coordinator can gate the capability attach on
// wiring.Ready() without a separate nil check.
func (w *MarkersWire) Ready() bool {
	return w != nil && markersWireSinkPresent(w.emitter.Sink)
}

// Sink returns the producer sink as a true nil interface when the
// wiring is unavailable, so callers can hand it straight to the
// capability attach without ever minting a typed nil.
func (w *MarkersWire) Sink() MarkerSink {
	if !w.Ready() {
		return nil
	}
	return w.emitter.Sink
}

// Emitter returns the shared MarkerEmitter (zero value when not
// ready). Prefer the Stamp* helpers at call sites; Emitter is for
// callers that already hold the markers_final seam.
func (w *MarkersWire) Emitter() MarkerEmitter {
	if !w.Ready() {
		return MarkerEmitter{}
	}
	return w.emitter
}

// AttachStore installs the wiring on one Store (later stamps from
// that store resolve it). Nil-safe; false when the wiring is not
// ready or the store is nil. Re-attaching replaces the slot —
// one wiring per store, by construction at daemon startup.
func (w *MarkersWire) AttachStore(s *Store) bool {
	if !w.Ready() || s == nil {
		return false
	}
	markersWireStoreStates.Store(s, w)
	return true
}

// AttachScheduler installs the wiring on one Scheduler. Nil-safe,
// same contract as AttachStore.
func (w *MarkersWire) AttachScheduler(sch *Scheduler) bool {
	if !w.Ready() || sch == nil {
		return false
	}
	markersWireSchedulerStates.Store(sch, w)
	return true
}

// Attach installs the wiring on both targets at once (the daemon
// startup shape) and reports whether both installs landed. A nil
// target skips its install and makes the result false; the other
// install still lands, so a half-wired host stamps that half.
func (w *MarkersWire) Attach(s *Store, sch *Scheduler) bool {
	storeOK := w.AttachStore(s)
	schedulerOK := w.AttachScheduler(sch)
	return storeOK && schedulerOK
}

// AttachMarkersWire installs w on this store (the method form of
// MarkersWire.AttachStore, for daemon lines that already hold the
// store receiver).
func (s *Store) AttachMarkersWire(w *MarkersWire) bool {
	if s == nil {
		return false
	}
	return w.AttachStore(s)
}

// AttachMarkersWire installs w on this scheduler.
func (sch *Scheduler) AttachMarkersWire(w *MarkersWire) bool {
	if sch == nil {
		return false
	}
	return w.AttachScheduler(sch)
}

// markersWireNow returns the wiring installed on this store, or
// nil when none is (the feature-off state).
func (s *Store) markersWireNow() *MarkersWire {
	if s == nil {
		return nil
	}
	if existing, ok := markersWireStoreStates.Load(s); ok {
		if wire, okWire := existing.(*MarkersWire); okWire && wire.Ready() {
			return wire
		}
	}
	return nil
}

// markersWireNow returns the wiring installed on this scheduler,
// falling back to the wiring of its store: the daemon attaches
// one shared wire to both, and the fallback keeps run stamps
// working if only the store half of the coordinator lines landed.
func (sch *Scheduler) markersWireNow() *MarkersWire {
	if sch == nil {
		return nil
	}
	if existing, ok := markersWireSchedulerStates.Load(sch); ok {
		if wire, okWire := existing.(*MarkersWire); okWire && wire.Ready() {
			return wire
		}
	}
	if sch.store != nil {
		return sch.store.markersWireNow()
	}
	return nil
}

// MarkersWireStampSave stamps the routine-event marker for one
// committed SaveRoutine: "created" when the save created the row,
// "updated" otherwise. Coordinator call site: in SaveRoutine,
// after tx.Commit succeeds and the routine is loaded (see
// docs/lanes/markers_wire.md). Best-effort: returns whether the
// sink accepted the marker; no wiring installed = false, no error.
func (s *Store) MarkersWireStampSave(ctx context.Context, agentID string, created bool, loaded Routine) bool {
	wire := s.markersWireNow()
	if wire == nil {
		return false
	}
	action := MarkerActionUpdated
	if created {
		action = MarkerActionCreated
	}
	posted, _ := wire.emitter.EmitRoutine(ctx, agentID, action, loaded)
	return posted
}

// MarkersWireBeforeDelete captures the routine's name before its
// row goes away, for the deleted marker (Bun stamps the
// pre-delete name). It loads only when a wiring is installed, so
// an unwired host pays nothing. found=false means "no marker":
// no wiring, or the routine did not exist (DeleteRoutine is
// idempotent — deleting a ghost stamps nothing, like Bun, which
// only stamps inside a real mutation).
func (s *Store) MarkersWireBeforeDelete(ctx context.Context, agentID, routineID string) (name string, found bool) {
	if s.markersWireNow() == nil {
		return "", false
	}
	before, err := s.LoadRoutine(ctx, agentID, routineID)
	if err != nil {
		return "", false
	}
	return before.Name, true
}

// MarkersWireStampDelete stamps the routine-event "deleted"
// marker after DeleteRoutine commits, with the name captured by
// MarkersWireBeforeDelete. Coordinator call site: after the
// delete transaction commits, guarded by the found flag.
func (s *Store) MarkersWireStampDelete(ctx context.Context, agentID, routineID, name string) bool {
	wire := s.markersWireNow()
	if wire == nil {
		return false
	}
	posted, _ := wire.emitter.EmitRoutine(ctx, agentID, MarkerActionDeleted, Routine{ID: routineID, Name: name})
	return posted
}

// MarkersWireStampOnce stamps the routine-event marker for one
// committed one-shot create/update (action is one of the
// MarkerAction* values). Channel-owned one-shots stamp nothing:
// their conversation is not the agent thread the sink resolves
// (the markers_final divergence, kept here). Coordinator call
// site: in CreateOnce/UpdateOnce after the row persists and
// LoadOnce succeeds; the owner guard here makes the line safe
// for every owner kind.
func (s *Store) MarkersWireStampOnce(ctx context.Context, owner Owner, action string, loaded Routine) bool {
	if owner.Kind != "agent" || owner.ID == "" {
		return false
	}
	wire := s.markersWireNow()
	if wire == nil {
		return false
	}
	posted, _ := wire.emitter.EmitRoutine(ctx, owner.ID, action, loaded)
	return posted
}

// MarkersWireStampRun stamps the routine-run-event marker for one
// run transition (running/succeeded/failed/cancelled; "queued"
// and unknown statuses are silent no-ops in the builder).
// Coordinator call sites: in Scheduler.execute after each
// FinishRun (running, then succeeded/failed) and in the
// skip-policy drop (cancelled). Best-effort like the store
// stamps: returns whether the sink accepted the marker.
func (sch *Scheduler) MarkersWireStampRun(ctx context.Context, routine Routine, runID, status string) bool {
	wire := sch.markersWireNow()
	if wire == nil {
		return false
	}
	posted, _ := wire.emitter.EmitRun(ctx, routine, runID, status)
	return posted
}
