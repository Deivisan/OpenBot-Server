package queue

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrQueueOrderStale marks a reorder whose delivery ids do not match
// the live queue lane (issue #34). The turns driver maps it to the
// teamapi 409 the Bun route answers (`queueOrderStale` in
// route-agent-thread-queue.ts REFUSALS).
var ErrQueueOrderStale = errors.New("queue: queue order is stale")

// ValidateThreadReorder checks a per-thread reorder request against
// the lane's live entries, mirroring the Bun QueueControls.reorder
// refusal (queue-controls.ts): every requested id must belong to the
// thread's queued lane, ids must not repeat, and every lane delivery
// must either be named or be held by an open edit session (the Bun
// `left.some(id => !delivery.editing)` check). A running entry is
// never part of the lane. An empty thread id has an empty lane, so
// any requested id is stale there too.
func ValidateThreadReorder(entries []Entry, threadID string, deliveryIDs []string) error {
	lane := make(map[string]bool, len(entries))
	held := make(map[string]bool)
	for i := range entries {
		e := &entries[i]
		if e.ThreadID != threadID || e.Status == StatusRunning {
			continue
		}
		lane[e.ID] = true
		if heldByEdit(e) {
			held[e.ID] = true
		}
	}
	seen := make(map[string]bool, len(deliveryIDs))
	for _, id := range deliveryIDs {
		if !lane[id] || seen[id] {
			return ErrQueueOrderStale
		}
		seen[id] = true
	}
	for id := range lane {
		if !seen[id] && !held[id] {
			return ErrQueueOrderStale
		}
	}
	return nil
}

// ReorderThreadQueueForThreadStrict is ReorderThreadQueueForThread
// with the Bun refusal: the request is validated against the whole
// lane first (ValidateThreadReorder) and refused with
// ErrQueueOrderStale BEFORE anything moves, so a stale reorder never
// applies a partial order. A valid request permutes only the thread's
// queued slots exactly like the lenient form. The lenient form stays
// for its existing callers/tests; the route goes through this one.
func (rt *Runtime) ReorderThreadQueueForThreadStrict(ctx context.Context, agentID, threadID string, deliveryIDs []string) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	if err := ValidateThreadReorder(q.entries, threadID, deliveryIDs); err != nil {
		return err
	}

	var slots []int
	var pending []Entry
	for i, e := range q.entries {
		if e.ThreadID == threadID && e.Status != StatusRunning {
			slots = append(slots, i)
			pending = append(pending, e)
		}
	}
	if len(slots) == 0 {
		return nil
	}
	ordered := make([]Entry, 0, len(pending))
	for _, id := range deliveryIDs {
		for j, e := range pending {
			if e.ID == id {
				ordered = append(ordered, e)
				pending = append(pending[:j], pending[j+1:]...)
				break
			}
		}
	}
	ordered = append(ordered, pending...)
	for pos, slot := range slots {
		q.entries[slot] = ordered[pos]
	}
	if rt.mirror != nil {
		if err := rt.mirror.SavePositions(ctx, agentID, q.entries); err != nil {
			rt.mirrorFailed("positions", agentID, err)
		}
	}
	return nil
}

// EnqueueRunning appends an entry already marked running and returns
// its queued position: the 1-based count of queued entries ahead of
// it plus one (the Bun `#queuedPositions` numbering, which does not
// count a running head). It exists for the idle send path (issue
// #32): the turn is already running under the caller's turn slot, so
// the entry must be resolvable by id (queue snapshot, mirror) from
// the moment it exists without ever being picked up by the drain
// worker — a running entry is never a runnable head. The mirror row
// stores the running status like any other insert; a reload reads it
// back as queued, the same restart rule every running entry already
// has. The caller finishes the entry (Finish) when the turn ends.
func (rt *Runtime) EnqueueRunning(ctx context.Context, agentID string, entry Entry) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339Millis()
	}
	if entry.Attachments == nil {
		entry.Attachments = []json.RawMessage{}
	}
	if entry.AttachmentDraftIDs == nil {
		entry.AttachmentDraftIDs = []string{}
	}
	position := 1
	for _, e := range q.entries {
		if e.Status != StatusRunning {
			position++
		}
	}
	entry.Status = StatusRunning
	q.entries = append(q.entries, entry)
	if rt.mirror != nil {
		if err := rt.mirror.Insert(ctx, agentID, entry); err != nil {
			rt.mirrorFailed("insert", agentID, err)
		}
	}
	return position
}
