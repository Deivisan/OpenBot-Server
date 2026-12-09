package turns

import (
	"context"
)

// queueListByThread answers agent-thread-queue/list bucketed per
// task thread (the per-thread form of QueueList): deliveries land
// under their own task, mapped from thread id to the public task id
// through the registry. Entries recorded before the entry→task link
// (no thread) ride under the agent id fallback, like the legacy
// single-bucket answer.
func (d *Driver) queueListByThread(ctx context.Context, agentID string) (any, error) {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return nil, err
	} else if !found {
		return nil, ErrAgentNotFound
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return nil, ErrQueueUnavailable
	}
	return rt.ListThreadQueueByThread(ctx, agentID, func(threadID string) string {
		if threadID == "" {
			return agentID
		}
		taskID, err := d.store.CanonicalTaskID(ctx, threadID, threadID)
		if err != nil || taskID == "" {
			return threadID
		}
		return taskID
	}), nil
}

// queueReorderByThread answers agent-thread-queue/reorder honoring
// the taskId (the per-thread form of QueueReorder): the ordering
// applies only inside that task's subsequence of the agent queue;
// other tasks' deliveries keep their slots.
func (d *Driver) queueReorderByThread(ctx context.Context, agentID, taskID string, deliveryIDs []string) error {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return err
	} else if !found {
		return ErrAgentNotFound
	}
	threadID, err := d.store.ResolveTaskThread(ctx, agentID, taskID)
	if err != nil {
		return ErrTaskNotFound
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return ErrQueueUnavailable
	}
	return d.queueReorderStrictForThread(ctx, agentID, threadID, deliveryIDs)
}
