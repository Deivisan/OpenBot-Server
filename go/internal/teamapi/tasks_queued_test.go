package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// queueMirrorSchema mirrors internal/queue's projection_queue_deliveries.
const queueMirrorSchema = `CREATE TABLE projection_queue_deliveries (
	agent_id TEXT NOT NULL,
	delivery_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	client_message_id TEXT,
	text TEXT NOT NULL,
	attachments_json TEXT NOT NULL,
	attachment_draft_ids_json TEXT NOT NULL,
	reply_to_message_id TEXT,
	status TEXT NOT NULL,
	position INTEGER NOT NULL,
	thread_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	PRIMARY KEY (agent_id, delivery_id)
);`

func insertDelivery(t *testing.T, db *store.DB, agentID, deliveryID, text, status string, position int64, threadID, createdAt string) {
	t.Helper()
	if _, err := db.Exec(context.Background(),
		`INSERT INTO projection_queue_deliveries
		 (agent_id, delivery_id, message_id, text, attachments_json, attachment_draft_ids_json,
		  status, position, thread_id, created_at)
		 VALUES (?, ?, ?, ?, '[]', '[]', ?, ?, ?, ?)`,
		agentID, deliveryID, "m-"+deliveryID, text, status, position, threadID, createdAt); err != nil {
		t.Fatalf("insert delivery %s: %v", deliveryID, err)
	}
}

func queuedPreview(t *testing.T, task Task) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(task.QueuedMessages)
	if err != nil {
		t.Fatalf("marshal queuedMessages: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode queuedMessages %s: %v", raw, err)
	}
	return out
}

// TestListTasksQueuedMessagesFromMirror: queued mirror rows for the
// task's thread fill queuedMessages (deliveryId/text/createdAt, text
// capped at the 500 preview) and flip the state to queued; rows for
// other threads, running rows, and threadless rows never leak in.
func TestListTasksQueuedMessagesFromMirror(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()

	// No mirror table yet: the read still works, previews empty.
	tasks, err := sqlStore.ListTasks(ctx, "a1")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListTasks before mirror: %+v err=%v", tasks, err)
	}
	if len(tasks[0].QueuedMessages) != 0 || tasks[0].State != "idle" {
		t.Fatalf("before mirror: %+v, want idle with no previews", tasks[0])
	}

	if _, err := db.Exec(ctx, queueMirrorSchema); err != nil {
		t.Fatalf("create mirror: %v", err)
	}
	longText := strings.Repeat("x", 600)
	insertDelivery(t, db, "a1", "d1", "first queued", "queued", 1, "th1", "2026-12-08T00:03:00.000Z")
	insertDelivery(t, db, "a1", "d2", longText, "queued", 2, "th1", "2026-12-08T00:04:00.000Z")
	insertDelivery(t, db, "a1", "d3", "other thread", "queued", 3, "th-other", "2026-12-08T00:05:00.000Z")
	insertDelivery(t, db, "a1", "d4", "running now", "running", 4, "th1", "2026-12-08T00:06:00.000Z")
	insertDelivery(t, db, "a1", "d5", "legacy threadless", "queued", 5, "", "2026-12-08T00:07:00.000Z")

	tasks, err = sqlStore.ListTasks(ctx, "a1")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListTasks: %+v err=%v", tasks, err)
	}
	task := tasks[0]
	if task.State != "queued" {
		t.Fatalf("state = %q, want queued", task.State)
	}
	preview := queuedPreview(t, task)
	if len(preview) != 2 {
		t.Fatalf("previews = %+v, want 2 (own thread, queued only)", preview)
	}
	if preview[0]["deliveryId"] != "d1" || preview[0]["text"] != "first queued" ||
		preview[0]["createdAt"] != "2026-12-08T00:03:00.000Z" {
		t.Fatalf("preview[0] = %+v, want d1 shape", preview[0])
	}
	if preview[1]["deliveryId"] != "d2" || len(preview[1]["text"].(string)) != agentTaskQueuedPreviewLimit {
		t.Fatalf("preview[1] text len = %d, want capped at %d", len(preview[1]["text"].(string)), agentTaskQueuedPreviewLimit)
	}

	// TaskRow (the readTask/start paths) carries the same preview.
	row, err := sqlStore.TaskRow(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if row.State != "queued" || len(queuedPreview(t, row)) != 2 {
		t.Fatalf("TaskRow = %+v, want queued with 2 previews", row)
	}
}

// TestQueuedMessagesRunningStateWins: with an active turn the task
// stays running (Bun precedence) while previews still populate.
func TestQueuedMessagesRunningStateWins(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, queueMirrorSchema); err != nil {
		t.Fatalf("create mirror: %v", err)
	}
	insertDelivery(t, db, "a1", "d1", "behind the turn", "queued", 1, "th1", "2026-12-08T00:03:00.000Z")
	turnID := "turn-1"
	if _, err := db.Exec(ctx, "UPDATE projection_threads SET active_turn_id = ? WHERE thread_id = 'th1'", turnID); err != nil {
		t.Fatalf("set active turn: %v", err)
	}
	task, err := sqlStore.TaskRow(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if task.State != "running" {
		t.Fatalf("state = %q, want running", task.State)
	}
	if got := queuedPreview(t, task); len(got) != 1 || got[0]["deliveryId"] != "d1" {
		t.Fatalf("previews = %+v, want the queued delivery", got)
	}
}
