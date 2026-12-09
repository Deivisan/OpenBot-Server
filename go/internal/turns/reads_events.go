// Producer hook for agent-thread-reads-events-v1 (the
// `agent-thread-reads-changed` event): the turns half of the chain
// teamapi route -> driver observe -> daemon emit -> bridge.
//
// Where read state changes in Go today: nowhere in this package. The
// read cursor is written only by the teamapi store route
// (POST /v1/agent-threads/read -> Store.MarkRead); beginTurn/runTurn
// persist messages but never touch projection_thread_reads, and Bun
// emits no reads event on open-thread or new-message arrival either
// (see teamapi/reads_events.go). So the driver does not mutate read
// state — it observes the transitions the observed route reports and
// decides, with teamapi.ReadsCursorChanged (Bun's
// `state.throughMessageId !== previous`), whether a real cursor move
// happened. No-op marks (same cursor, backwards attempt, unknown
// boundary) reach ObserveThreadReadTransition and stop there.
//
// Coordinator wiring (shared files this lane must not edit):
//
//  1. turns.go, Driver struct (after the personality field): add
//     readsMu sync.Mutex and readsChangedHook func(agentID string).
//     Until this lands the file does not compile — the same
//     signature-level addition AttachPersonality needed.
//
//  2. daemon.go New, right after `d.router.WithTurnDriver(d.turns)`:
//
//     d.turns.AttachThreadReadsChangedHook(d.emitThreadReadsChanged)
//     d.router.WithThreadReadsEvents(d.sqlStore, d.turns)
//
// With no hook attached, ObserveThreadReadTransition is a no-op and
// the capability stays unannounced (teamapi announce policy).
package turns

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// ThreadReadsObserver is satisfied so WithThreadReadsEvents can take
// the driver directly; the transition report arrives from the
// observed mark-read handler, one per successful mark.
var _ teamapi.ThreadReadsObserver = (*Driver)(nil)

// AttachThreadReadsChangedHook attaches the downstream hook a real
// read-cursor transition forwards to (the daemon passes its
// emitThreadReadsChanged). Call it once at startup, before the
// router attaches this driver as the reads observer. A nil hook
// detaches: transitions then observe-and-drop.
func (d *Driver) AttachThreadReadsChangedHook(hook func(agentID string)) {
	d.readsMu.Lock()
	defer d.readsMu.Unlock()
	d.readsChangedHook = hook
}

// ObserveThreadReadTransition is the producer decision: a transition
// whose cursor did not move (ReadsCursorChanged false) emits
// nothing; a real move forwards the agent id to the attached hook.
// The agent id is forwarded as reported — validation is the
// emitter's (teamapi.NewThreadReadsChangedEvent drops an invalid id).
// The hook runs without readsMu held, so an emitter that logs or
// sends on the bridge can never deadlock a concurrent attach.
func (d *Driver) ObserveThreadReadTransition(agentID string, prevThrough, nextThrough *string) {
	if !teamapi.ReadsCursorChanged(prevThrough, nextThrough) {
		return
	}
	d.readsMu.Lock()
	hook := d.readsChangedHook
	d.readsMu.Unlock()
	if hook != nil {
		hook(agentID)
	}
}
