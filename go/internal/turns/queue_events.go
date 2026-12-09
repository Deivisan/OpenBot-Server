package turns

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// emitQueueChanged notifies the queue hooks of a queue mutation with
// the fresh snapshot (with hold applied). It is the driver's half of
// the queue-changed event: the drain worker already calls the same
// hook after each finished entry, and the daemon's OnQueueChanged
// closure turns it into the bridge event (or a log line without a
// bridge).
//
// One call per public mutation — enqueue, reorder, update, edit
// begin/save/cancel, promote — so the internal steps of one
// operation emit exactly one event with the latest snapshot. That is
// the dedupe: Bun's emitQueue is likewise one emission per mutation,
// with no coalescing timer, and the snapshot carries the full state,
// so a second event for the same operation would only repeat it.
// Actions that leave the snapshot unchanged emit nothing: edit
// retain (only claims drafts) and idempotent edit replays.
//
// A nil runtime or hooks factory is a no-op, so routes keep working
// (and tests keep passing) before the daemon wires the queue.
func (d *Driver) emitQueueChanged(ctx context.Context, agentID string) {
	d.queueMu.Lock()
	rt, hooks := d.queueRT, d.queueHooks
	d.queueMu.Unlock()
	if rt == nil || hooks == nil {
		return
	}
	h := hooks(agentID)
	if h.OnQueueChanged == nil {
		return
	}
	h.OnQueueChanged(ctx, agentID, rt.SnapshotWithHold(ctx, agentID))
}
