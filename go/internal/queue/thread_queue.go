package queue

import (
	"context"
)

// ListThreadQueueByThread returns the agent-thread-queue-v1 list
// value bucketed per entry thread (Bun route-agent-thread-queue.ts:
// one bucket per task from listTasks().tasks[].queue). Entries carry
// their task thread since the entry→task link, so each delivery lands
// under its own thread instead of the whole agent queue riding under
// whichever task id the caller passed. Buckets keep first-appearance
// order; deliveries keep queue order inside the bucket with
// positions renumbered per bucket (Bun taskWork positions are
// per-task). taskIDFor maps a thread id to its public task id; a nil
// func, an empty answer, or the threadless legacy bucket ("")
// falls back to the thread id, then the agent id. Buckets and
// deliveries cap at ThreadQueueLimit like the Bun route slices them.
func (rt *Runtime) ListThreadQueueByThread(ctx context.Context, agentID string, taskIDFor func(threadID string) string) ThreadQueueList {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)

	var order []string
	byThread := map[string][]Entry{}
	for _, e := range q.entries {
		if _, seen := byThread[e.ThreadID]; !seen {
			order = append(order, e.ThreadID)
		}
		byThread[e.ThreadID] = append(byThread[e.ThreadID], e)
	}
	threads := []ThreadQueue{}
	for _, threadID := range order {
		if len(threads) >= ThreadQueueLimit {
			break
		}
		taskID := threadID
		if taskIDFor != nil {
			if mapped := taskIDFor(threadID); mapped != "" {
				taskID = mapped
			}
		}
		if taskID == "" {
			taskID = agentID
		}
		deliveries := snapshotValue(agentID, byThread[threadID]).Deliveries
		if len(deliveries) > ThreadQueueLimit {
			deliveries = deliveries[:ThreadQueueLimit]
		}
		threads = append(threads, ThreadQueue{TaskID: taskID, Deliveries: deliveries})
	}
	return ThreadQueueList{AgentID: agentID, Threads: threads}
}

// ReorderThreadQueueForThread reorders only the queued entries of
// one thread: ids named in deliveryIDs come first in that order
// within the thread's subsequence, the rest of the thread's entries
// keep their relative order, and every other entry (other threads,
// the running head) keeps its slot. An empty thread id reorders
// nothing (threadless legacy entries belong to no task, the
// CancelByThread precedent).
func (rt *Runtime) ReorderThreadQueueForThread(ctx context.Context, agentID, threadID string, deliveryIDs []string) {
	if threadID == "" {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)

	var slots []int
	var pending []Entry
	for i, e := range q.entries {
		if e.ThreadID == threadID && e.Status != StatusRunning {
			slots = append(slots, i)
			pending = append(pending, e)
		}
	}
	if len(slots) == 0 {
		return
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
}
