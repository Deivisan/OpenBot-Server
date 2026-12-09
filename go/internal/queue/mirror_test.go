package queue

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func testMirror(t *testing.T) *Mirror {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewMirror(db)
}

func TestMirrorLoadWithoutTableIsEmpty(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	entries, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("want empty, got %d entries", len(entries))
	}
	// A bare read must not create the table.
	exists, err := m.db.TableExists(ctx, "projection_queue_deliveries")
	if err != nil {
		t.Fatalf("table exists: %v", err)
	}
	if exists {
		t.Fatal("a bare load must not create the mirror table")
	}
}

func TestMirrorRoundTrip(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	client := "client-1"
	reply := "m-parent"
	first := NewEntry("d1", "m-d1", "first", nil)
	first.ClientMessageID = &client
	first.ReplyToMessageID = &reply
	first.AttachmentDraftIDs = []string{"att-1"}
	first.Attachments = []json.RawMessage{json.RawMessage(`{"id":"att-1","name":"a.txt"}`)}
	first.Body = json.RawMessage(`{"text":"first","clientMessageId":"client-1","replyToMessageId":"m-parent","attachmentDraftIds":["att-1"]}`)
	second := NewEntry("d2", "m-d2", "second", nil)

	if err := m.Insert(ctx, "a1", first); err != nil {
		t.Fatalf("insert d1: %v", err)
	}
	if err := m.Insert(ctx, "a1", second); err != nil {
		t.Fatalf("insert d2: %v", err)
	}
	entries, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 entries, got %d", len(entries))
	}
	if entries[0].ID != "d1" || entries[1].ID != "d2" {
		t.Fatalf("want order d1,d2, got %s,%s", entries[0].ID, entries[1].ID)
	}
	got := entries[0]
	if got.Text != "first" || got.MessageID != "m-d1" {
		t.Fatalf("wrong first entry: %+v", got)
	}
	if got.ClientMessageID == nil || *got.ClientMessageID != "client-1" {
		t.Fatalf("wrong client message id: %+v", got.ClientMessageID)
	}
	if got.ReplyToMessageID == nil || *got.ReplyToMessageID != "m-parent" {
		t.Fatalf("wrong reply-to: %+v", got.ReplyToMessageID)
	}
	if len(got.AttachmentDraftIDs) != 1 || got.AttachmentDraftIDs[0] != "att-1" {
		t.Fatalf("wrong draft ids: %v", got.AttachmentDraftIDs)
	}
	if len(got.Attachments) != 1 {
		t.Fatalf("want 1 attachment, got %d", len(got.Attachments))
	}
	// A reloaded entry always waits again, with its replay body rebuilt
	// from the stored fields.
	if got.Status != StatusQueued || got.Editing {
		t.Fatalf("reloaded entry must be queued and unedited: %+v", got)
	}
	var body map[string]any
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatalf("rebuilt body is not JSON: %v", err)
	}
	if body["text"] != "first" || body["clientMessageId"] != "client-1" ||
		body["replyToMessageId"] != "m-parent" {
		t.Fatalf("wrong rebuilt body: %v", body)
	}
	// The second entry has no client id: it stays absent.
	if entries[1].ClientMessageID != nil {
		t.Fatalf("second entry must have no client message id: %+v", entries[1].ClientMessageID)
	}
}

func TestMirrorFinishRemovesRow(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	for _, id := range []string{"d1", "d2"} {
		if err := m.Insert(ctx, "a1", NewEntry(id, "m-"+id, "hi", nil)); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	if err := m.Delete(ctx, "a1", "d1"); err != nil {
		t.Fatalf("delete d1: %v", err)
	}
	entries, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 1 || entries[0].ID != "d2" {
		t.Fatalf("want only d2 left, got %+v", entries)
	}
	// A delivery enqueued after the stored hole still reloads last.
	if err := m.Insert(ctx, "a1", NewEntry("d3", "m-d3", "hi", nil)); err != nil {
		t.Fatalf("insert d3: %v", err)
	}
	entries, err = m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 2 || entries[0].ID != "d2" || entries[1].ID != "d3" {
		t.Fatalf("want order d2,d3, got %+v", entries)
	}
	// Deleting twice is idempotent.
	if err := m.Delete(ctx, "a1", "d1"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}

func TestMirrorSavePositions(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	entries := []Entry{
		NewEntry("d1", "m-d1", "one", nil),
		NewEntry("d2", "m-d2", "two", nil),
		NewEntry("d3", "m-d3", "three", nil),
	}
	for _, e := range entries {
		if err := m.Insert(ctx, "a1", e); err != nil {
			t.Fatalf("insert %s: %v", e.ID, err)
		}
	}
	reversed := []Entry{entries[2], entries[1], entries[0]}
	if err := m.SavePositions(ctx, "a1", reversed); err != nil {
		t.Fatalf("save positions: %v", err)
	}
	loaded, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 3 || loaded[0].ID != "d3" || loaded[1].ID != "d2" || loaded[2].ID != "d1" {
		t.Fatalf("want order d3,d2,d1, got %+v", loaded)
	}
	// An empty save is a no-op, not an error.
	if err := m.SavePositions(ctx, "a1", nil); err != nil {
		t.Fatalf("empty save: %v", err)
	}
}

func TestMirrorUpdate(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	e := NewEntry("d1", "m-d1", "before", nil)
	if err := m.Insert(ctx, "a1", e); err != nil {
		t.Fatalf("insert: %v", err)
	}
	e.Text = "after"
	e.AttachmentDraftIDs = []string{"att-9"}
	if err := m.Update(ctx, "a1", e); err != nil {
		t.Fatalf("update: %v", err)
	}
	loaded, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Text != "after" {
		t.Fatalf("want updated text: %+v", loaded)
	}
	if len(loaded[0].AttachmentDraftIDs) != 1 || loaded[0].AttachmentDraftIDs[0] != "att-9" {
		t.Fatalf("want updated drafts: %+v", loaded[0].AttachmentDraftIDs)
	}
}

func TestRuntimeRehydratesAfterForget(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	rt := NewRuntime(m)
	entry := NewEntry("d-persist", "m-d-persist", "persisted text", nil)
	client := "client-persist"
	entry.ClientMessageID = &client
	entry.Body = json.RawMessage(`{"text":"persisted text","clientMessageId":"client-persist"}`)
	rt.Enqueue(ctx, "a1", entry)

	// A restart loses memory, not the pending line.
	rt.ForgetAgent("a1")
	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 1 {
		t.Fatalf("want 1 delivery after restart, got %d", len(snap.Deliveries))
	}
	d := snap.Deliveries[0]
	if d.ID != "d-persist" || d.Text != "persisted text" || d.Status != StatusQueued {
		t.Fatalf("wrong rehydrated delivery: %+v", d)
	}
	if d.Position == nil || *d.Position != 1 {
		t.Fatalf("want position 1, got %v", d.Position)
	}
	if d.ClientMessageID == nil || *d.ClientMessageID != "client-persist" {
		t.Fatalf("wrong client message id: %+v", d.ClientMessageID)
	}
	reloaded, ok := rt.Get(ctx, "a1", "d-persist")
	if !ok {
		t.Fatal("rehydrated entry must be readable")
	}
	var body map[string]any
	if err := json.Unmarshal(reloaded.Body, &body); err != nil {
		t.Fatalf("rebuilt body is not JSON: %v", err)
	}
	if body["text"] != "persisted text" {
		t.Fatalf("wrong rebuilt body: %v", body)
	}

	// A running entry comes back queued: the worker that owned it did
	// not survive the restart.
	if !rt.MarkRunning(ctx, "a1", "d-persist") {
		t.Fatal("mark running")
	}
	rt.ForgetAgent("a1")
	if snap := rt.Snapshot(ctx, "a1"); snap.Deliveries[0].Status != StatusQueued {
		t.Fatalf("running entry must come back queued, got %s", snap.Deliveries[0].Status)
	}
}

func TestRuntimeFinishRemovesMirroredRow(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	rt := NewRuntime(m)
	rt.Enqueue(ctx, "a1", NewEntry("d1", "m-d1", "one", nil))
	rt.Enqueue(ctx, "a1", NewEntry("d2", "m-d2", "two", nil))
	rt.Finish(ctx, "a1", "d1")

	rows, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != "d2" {
		t.Fatalf("finish must delete only the finished row: %+v", rows)
	}
	rt.ForgetAgent("a1")
	if snap := rt.Snapshot(ctx, "a1"); len(snap.Deliveries) != 1 || snap.Deliveries[0].ID != "d2" {
		t.Fatalf("want only d2 after restart: %+v", snap.Deliveries)
	}
}

func TestMirrorFinishedEditsRoundTrip(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	if err := m.RecordFinishedEdit(ctx, "a1", "d1", "e1", "save", "abc"); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := m.RecordFinishedEdit(ctx, "a1", "d1", "e2", "cancel", ""); err != nil {
		t.Fatalf("record cancel: %v", err)
	}
	if err := m.RecordFinishedEdit(ctx, "a1", "d2", "e1", "save", "def"); err != nil {
		t.Fatalf("record d2: %v", err)
	}
	// Re-recording the same session replaces the row, it never
	// duplicates it.
	if err := m.RecordFinishedEdit(ctx, "a1", "d1", "e1", "save", "xyz"); err != nil {
		t.Fatalf("re-record: %v", err)
	}
	rows, err := m.LoadFinishedEdits(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("want 3 outcomes, got %+v", rows)
	}
	if rows[0].DeliveryID != "d1" || rows[0].EditID != "e1" || rows[0].Action != "save" || rows[0].SaveHash != "xyz" {
		t.Fatalf("first row = %+v, want d1/e1/save/xyz", rows[0])
	}
	if rows[1].EditID != "e2" || rows[1].Action != "cancel" || rows[1].SaveHash != "" {
		t.Fatalf("second row = %+v, want d1/e2/cancel/empty", rows[1])
	}
	// Deleting one delivery's outcomes leaves the others.
	if err := m.DeleteFinishedEdits(ctx, "a1", "d1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	rows, err = m.LoadFinishedEdits(ctx, "a1")
	if err != nil {
		t.Fatalf("load after delete: %v", err)
	}
	if len(rows) != 1 || rows[0].DeliveryID != "d2" {
		t.Fatalf("want only d2 after delete, got %+v", rows)
	}
	// Deleting again is idempotent.
	if err := m.DeleteFinishedEdits(ctx, "a1", "d1"); err != nil {
		t.Fatalf("re-delete: %v", err)
	}
}

func TestMirrorLoadFinishedEditsWithoutTableIsEmpty(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	rows, err := m.LoadFinishedEdits(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("want empty, got %+v", rows)
	}
	// A bare read must not create the table.
	exists, err := m.db.TableExists(ctx, "projection_queue_finished_edits")
	if err != nil {
		t.Fatalf("table exists: %v", err)
	}
	if exists {
		t.Fatal("a bare load must not create the finished edits table")
	}
}

func TestMirrorThreadIDRoundTrip(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	e := NewEntry("d1", "m-d1", "threaded", nil)
	e.ThreadID = "th-a"
	if err := m.Insert(ctx, "a1", e); err != nil {
		t.Fatalf("insert: %v", err)
	}
	entries, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 1 || entries[0].ThreadID != "th-a" {
		t.Fatalf("loaded = %+v, want one entry with ThreadID th-a", entries)
	}
}

func TestMirrorMigratesThreadColumn(t *testing.T) {
	m := testMirror(t)
	ctx := context.Background()
	// A database from before the entry→task link: the old table
	// without thread_id, with one row already in it.
	if _, err := m.db.Exec(ctx, `CREATE TABLE projection_queue_deliveries (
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
		created_at TEXT NOT NULL,
		PRIMARY KEY (agent_id, delivery_id)
	)`); err != nil {
		t.Fatalf("create old schema: %v", err)
	}
	if _, err := m.db.Exec(ctx, `INSERT INTO projection_queue_deliveries
		(agent_id, delivery_id, message_id, text, attachments_json,
		 attachment_draft_ids_json, status, position, created_at)
		VALUES ('a1', 'd-old', 'm-old', 'legacy', '[]', '[]', 'queued', 1, '2026-12-09T00:00:00Z')`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	// A bare read migrates the table instead of failing with
	// "no such column", and the legacy row loads unlinked.
	entries, err := m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 1 || entries[0].ID != "d-old" || entries[0].ThreadID != "" {
		t.Fatalf("loaded = %+v, want the legacy row with empty ThreadID", entries)
	}
	// A write after the migration stores the link.
	e := NewEntry("d-new", "m-new", "threaded", nil)
	e.ThreadID = "th-a"
	if err := m.Insert(ctx, "a1", e); err != nil {
		t.Fatalf("insert: %v", err)
	}
	entries, err = m.Load(ctx, "a1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 2 || entries[1].ThreadID != "th-a" {
		t.Fatalf("loaded = %+v, want the new row with ThreadID th-a", entries)
	}
}
