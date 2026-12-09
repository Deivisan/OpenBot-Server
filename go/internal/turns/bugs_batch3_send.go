package turns

import (
	"context"
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Idle send receipts (issue #32). The idle SendTask path runs the turn
// synchronously under the agent slot instead of enqueueing first, so
// its receipt used to carry `rec.deliveryID` — a uuid minted in
// beginTurn and stored nowhere: no queue snapshot, mirror row or
// mutation could ever resolve it afterwards — plus a hardcoded
// position of 1 no matter what waited in the line. Bun enqueues
// every send through the mailbox first (agent-service.ts
// #sendUserMessage → mailbox.enqueue), so its receipt id is the
// persisted StoredDelivery and its position is the delivery's real
// queued position (`#receipt` / `#queuedPositions`).
//
// The helpers below give the Go idle path the same resolvable
// receipt without changing its synchronous shape: right after
// beginTurn (the record, and with it the delivery id, is registered
// before the turn goroutine starts) the delivery is persisted as a
// RUNNING queue entry — the drain worker never picks a running
// entry up, so the turn cannot run twice — and finished (removed
// from the line and the mirror) when the turn ends, like every other
// entry. While the turn runs, the id resolves in the queue snapshot
// and the mirror; the receipt position is the queued position the
// entry held at registration (queued entries ahead + 1, the Bun
// numbering that ignores a running head).
//
// Wiring (coordinator):
//   - turns.go SendTask idle tail (after beginTurn, before Wait):
//     look the record's delivery id up with turnDeliveryID, register
//     with registerIdleDelivery, and after Wait call
//     finishIdleDelivery (also on the Wait error path, before
//     returning it), then answer idleSendReceipt instead of the
//     inline map with position 1.
//   - thread_files.go sendTaskThreadFiles idle tail: same three
//     calls and receipt (it carries the same phantom id + position 1
//     today), with its `text` variable.
//
// Without a queue runtime attached (a driver used before AttachQueue)
// registerIdleDelivery answers the legacy shape — registered=false,
// position 1 — so those hosts keep answering receipts exactly as
// before; finishIdleDelivery is then a no-op.
func (d *Driver) turnDeliveryID(turnID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if rec := d.turns[turnID]; rec != nil {
		return rec.deliveryID
	}
	return ""
}

// registerIdleDelivery persists one running turn's delivery in the
// queue runtime (and its mirror) under the turn record's delivery
// id, so the send receipt resolves while the turn runs. It returns
// the delivery's queued position at registration and whether the
// entry was registered (false with no runtime attached).
func (d *Driver) registerIdleDelivery(ctx context.Context, agentID, threadID, turnID, deliveryID, text string) (position int, registered bool) {
	if deliveryID == "" {
		return 1, false
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return 1, false
	}
	body, _ := json.Marshal(map[string]any{"text": text})
	entry := queue.NewEntry(deliveryID, turnID, text, body)
	entry.ThreadID = threadID
	position = rt.EnqueueRunning(ctx, agentID, entry)
	return position, true
}

// finishIdleDelivery removes a registered idle delivery from the
// line (and its mirror row) once its turn has ended, and wakes the
// drain so entries queued behind the turn run next. It is a no-op
// when the delivery was never registered.
func (d *Driver) finishIdleDelivery(ctx context.Context, agentID, deliveryID string, registered bool) {
	if !registered {
		return
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return
	}
	rt.Finish(ctx, agentID, deliveryID)
	d.EnsureQueueWorker(ctx, agentID)
}

// idleSendReceipt builds the contract receipt
// `{messageId, deliveries:[{id, recipientAgentId, status, position}]}`
// for a finished idle send: messageId is the turn id (the persisted
// user message id on this path, beginTurn parity), status is the
// finished turn's status, and position is the real queued position
// captured at registration.
func idleSendReceipt(agentID, turnID, deliveryID, turnStatus string, position int) map[string]any {
	status := StatusCompleted
	switch turnStatus {
	case StatusInterrupted:
		status = StatusInterrupted
	case StatusFailed:
		status = StatusFailed
	}
	return map[string]any{
		"messageId": turnID,
		"deliveries": []any{map[string]any{
			"id": deliveryID, "recipientAgentId": agentID,
			"status": status, "position": position,
		}},
	}
}
