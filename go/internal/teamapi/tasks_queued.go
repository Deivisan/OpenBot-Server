package teamapi

import (
	"context"
	"strings"
)

// agentTaskQueuedPreviewLimit is AGENT_TASK_QUEUED_PREVIEW
// (ipc-agent-tasks.ts): the queued-message preview text cap, in
// UTF-16 units (JS .length), like every other wire string limit.
const agentTaskQueuedPreviewLimit = 500

// queuedMessagesByThread reads the agent's queued deliveries from
// the queue mirror (`projection_queue_deliveries`, the durable
// mirror of the in-memory queue runtime in internal/queue — same
// database, written on every enqueue) and groups the queued
// previews by thread id, in queue order. Only `queued` rows count:
// a running delivery is the active turn, never a preview. A mirror
// table that does not exist yet (or predates the thread_id column)
// reads as empty instead of failing the task read, mirroring the
// mirror's own bare-read contract.
func (s *SQLStore) queuedMessagesByThread(ctx context.Context, agentID string) (map[string][]any, error) {
	out := map[string][]any{}
	rows, err := s.db.Query(ctx,
		`SELECT delivery_id, text, thread_id, created_at
		 FROM projection_queue_deliveries
		 WHERE agent_id = ? AND status = 'queued'
		 ORDER BY position ASC, delivery_id ASC`, agentID)
	if err != nil {
		if isNoSuchTable(err) || strings.Contains(err.Error(), "no such column") {
			return out, nil
		}
		return nil, err
	}
	for _, row := range rows {
		threadID := rowString(row, "thread_id")
		if threadID == "" {
			// Recorded before the entry→task link: belongs to no
			// task, so no task preview carries it (Bun filters by
			// message taskId the same way).
			continue
		}
		out[threadID] = append(out[threadID], map[string]any{
			"deliveryId": rowString(row, "delivery_id"),
			"text":       truncateUTF16(rowString(row, "text"), agentTaskQueuedPreviewLimit),
			"createdAt":  truncateUTF16(rowString(row, "created_at"), 160),
		})
	}
	return out, nil
}

// queuedMessagesForThread is queuedMessagesByThread for one thread.
func (s *SQLStore) queuedMessagesForThread(ctx context.Context, agentID, threadID string) ([]any, error) {
	byThread, err := s.queuedMessagesByThread(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if queued := byThread[threadID]; queued != nil {
		return queued, nil
	}
	return []any{}, nil
}

// applyQueuedMessages fills a task's queuedMessages preview and
// derives the `queued` state from it (Bun #publicTask: closed wins,
// then running, then queued when previews exist, else idle — the
// row projection already applied closed/running, so only an idle
// task flips). A task without previews keeps the empty list.
func applyQueuedMessages(task Task, queued []any) Task {
	if len(queued) == 0 {
		if task.QueuedMessages == nil {
			task.QueuedMessages = []any{}
		}
		return task
	}
	task.QueuedMessages = queued
	if task.State == "idle" {
		task.State = "queued"
	}
	return task
}
