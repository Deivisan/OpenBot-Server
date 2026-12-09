package turns

import (
	"context"
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// ErrQueueOrderStale is the teamapi 409 for a refused queue reorder
// (issue #34), the value the reorder route renders as-is.
var ErrQueueOrderStale = teamapi.ErrQueueOrderStale

// queueReorderStrictForThread answers one per-thread reorder with
// the Bun refusal (queue-controls.ts + mailbox-store.ts
// reorderQueue): the requested ids must exactly cover the thread's
// queued lane (entries held by an open edit session may be omitted),
// with no unknown and no duplicated id, or the whole reorder is
// refused — nothing moves — instead of silently skipping the ids
// outside the queue and applying a partial order. The driver maps
// the queue runtime's refusal to the teamapi 409 value
// (ErrQueueOrderStale: 409, the queueOrderStale source text), and one
// queue-changed goes out on success, like every other queue mutation.
//
// Wiring (coordinator, queue_list.go queueReorderByThread): replace
//
//	rt.ReorderThreadQueueForThread(ctx, agentID, threadID, deliveryIDs)
//	d.emitQueueChanged(ctx, agentID)
//	return nil
//
// with
//
//	return d.queueReorderStrictForThread(ctx, agentID, threadID, deliveryIDs)
//
// (the lenient queueReorderByThread body above those lines — agent
// and task resolution — stays as it is).
func (d *Driver) queueReorderStrictForThread(ctx context.Context, agentID, threadID string, deliveryIDs []string) error {
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return ErrQueueUnavailable
	}
	if err := rt.ReorderThreadQueueForThreadStrict(ctx, agentID, threadID, deliveryIDs); err != nil {
		if errors.Is(err, queue.ErrQueueOrderStale) {
			return ErrQueueOrderStale
		}
		return err
	}
	d.emitQueueChanged(ctx, agentID)
	return nil
}
