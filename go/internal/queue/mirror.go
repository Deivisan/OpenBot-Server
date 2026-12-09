package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// queueDeliveriesSchema is the durable mirror table, identical to the
// Rust host's (`crates/openbot-queue/src/queue_store.rs`): the same
// `openbot.db` the task/thread projections use, created lazily with
// `IF NOT EXISTS`, no migration framework.
const queueDeliveriesSchema = `CREATE TABLE IF NOT EXISTS projection_queue_deliveries (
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

// queueFinishedEditsSchema is the durable record of finished queue/edit
// sessions (Bun StoredFinishedEdit, which lives on the persisted
// delivery record in the mailbox state, so a retried save/cancel
// survives a host restart). One row per (agent, delivery, edit id):
// the action that closed the session ("save" or "cancel") and the save
// hash for a save ("" for cancel). Rows die with their delivery: the
// runtime deletes them when the delivery leaves the queue, so a
// finished outcome never outlives the delivery it belongs to.
const queueFinishedEditsSchema = `CREATE TABLE IF NOT EXISTS projection_queue_finished_edits (
	agent_id TEXT NOT NULL,
	delivery_id TEXT NOT NULL,
	edit_id TEXT NOT NULL,
	action TEXT NOT NULL,
	save_hash TEXT NOT NULL,
	PRIMARY KEY (agent_id, delivery_id, edit_id)
);`

// Mirror is the durable mirror of pending deliveries in
// `projection_queue_deliveries`. It is only a mirror: the in-memory
// runtime stays authoritative, and every method here is best-effort
// from the caller's point of view (a failure is logged by the runtime,
// never fails a turn). A nil *Mirror means "no mirror" (memory only);
// NewMirror returns nil for a nil DB.
type Mirror struct {
	db *store.DB
}

// NewMirror wraps an already-open database. The database is opened by
// the host (it owns the userData path); the mirror never creates a
// database file just to answer a read.
func NewMirror(db *store.DB) *Mirror {
	if db == nil {
		return nil
	}
	return &Mirror{db: db}
}

// EnsureSchema creates the mirror tables when missing. Only the first
// queue operation per process pays for it; callers run it before a
// write, never before a bare read.
func (m *Mirror) EnsureSchema(ctx context.Context) error {
	if _, err := m.db.Exec(ctx, queueDeliveriesSchema); err != nil {
		return fmt.Errorf("queue: mirror ensure schema: %w", err)
	}
	if _, err := m.db.Exec(ctx, queueFinishedEditsSchema); err != nil {
		return fmt.Errorf("queue: mirror ensure finished edits schema: %w", err)
	}
	if err := m.ensureThreadColumn(ctx); err != nil {
		return err
	}
	return nil
}

// ensureThreadColumn adds thread_id to a mirror table created before
// the column existed (databases from before the entry→task link carry
// the old schema). A missing table is left alone — a bare read must
// not create one. The duplicate-column failure is the steady state
// once the column exists, so it is swallowed like the no-such-table
// check in teamapi (isNoSuchTable).
func (m *Mirror) ensureThreadColumn(ctx context.Context) error {
	exists, err := m.db.TableExists(ctx, "projection_queue_deliveries")
	if err != nil {
		return fmt.Errorf("queue: mirror thread column check: %w", err)
	}
	if !exists {
		return nil
	}
	if _, err := m.db.Exec(ctx, `ALTER TABLE projection_queue_deliveries ADD COLUMN thread_id TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return fmt.Errorf("queue: mirror add thread column: %w", err)
	}
	return nil
}

// AgentIDs lists every agent with mirrored deliveries, so the daemon
// can restart the drain for each of them at boot. A host with no
// mirror table yet reads as empty instead of creating one.
func (m *Mirror) AgentIDs(ctx context.Context) ([]string, error) {
	exists, err := m.db.TableExists(ctx, "projection_queue_deliveries")
	if err != nil {
		return nil, fmt.Errorf("queue: mirror agent ids: %w", err)
	}
	if !exists {
		return nil, nil
	}
	rows, err := m.db.Query(ctx,
		`SELECT DISTINCT agent_id FROM projection_queue_deliveries ORDER BY agent_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("queue: mirror agent ids: %w", err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if id := rowString(row, "agent_id"); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// Load returns the pending deliveries of one agent, in queue order. A
// host with no database table yet reads as empty instead of creating
// one just to answer a snapshot. Every row comes back as `queued` with
// no edit session: a `running` row belongs to a worker that died with
// the previous process, and an open edit session must not outlive it.
func (m *Mirror) Load(ctx context.Context, agentID string) ([]Entry, error) {
	exists, err := m.db.TableExists(ctx, "projection_queue_deliveries")
	if err != nil {
		return nil, fmt.Errorf("queue: mirror load: %w", err)
	}
	if !exists {
		return nil, nil
	}
	// A table from before the entry→task link has no thread_id
	// column yet: migrate it here, so the SELECT below does not fail
	// with "no such column" on the first read of an upgraded host.
	// This only alters an existing table; it never creates one.
	if err := m.ensureThreadColumn(ctx); err != nil {
		return nil, err
	}
	rows, err := m.db.Query(ctx,
		`SELECT delivery_id, message_id, client_message_id, text, attachments_json,
		        attachment_draft_ids_json, reply_to_message_id, status, position, thread_id, created_at
		 FROM projection_queue_deliveries WHERE agent_id = ?
		 ORDER BY position ASC, delivery_id ASC`, agentID)
	if err != nil {
		return nil, fmt.Errorf("queue: mirror load: %w", err)
	}
	entries := make([]Entry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, entryFromRow(row))
	}
	return entries, nil
}

// Insert stores one pending delivery. The stored position is greater
// than every position already stored for the agent, so a reload keeps
// insertion order even after finished deliveries left holes in the
// column.
func (m *Mirror) Insert(ctx context.Context, agentID string, e Entry) error {
	if err := m.EnsureSchema(ctx); err != nil {
		return err
	}
	atts, drafts := normalizeAttachments(e.Attachments, e.AttachmentDraftIDs)
	if _, err := m.db.Exec(ctx,
		`INSERT OR REPLACE INTO projection_queue_deliveries
		 (agent_id, delivery_id, message_id, client_message_id, text, attachments_json,
		  attachment_draft_ids_json, reply_to_message_id, status, position, thread_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		  (SELECT COALESCE(MAX(position), 0) + 1 FROM projection_queue_deliveries WHERE agent_id = ?), ?, ?)`,
		agentID, e.ID, e.MessageID, nullable(e.ClientMessageID), e.Text,
		jsonText(atts), jsonText(drafts), nullable(e.ReplyToMessageID), e.Status,
		e.ThreadID, agentID, e.CreatedAt); err != nil {
		return fmt.Errorf("queue: mirror insert: %w", err)
	}
	return nil
}

// Update rewrites the editable columns of one delivery (queue/update
// and the queue/edit actions). The position is left alone: only a
// reorder decides the stored order.
func (m *Mirror) Update(ctx context.Context, agentID string, e Entry) error {
	if err := m.EnsureSchema(ctx); err != nil {
		return err
	}
	atts, drafts := normalizeAttachments(e.Attachments, e.AttachmentDraftIDs)
	if _, err := m.db.Exec(ctx,
		`UPDATE projection_queue_deliveries SET text = ?, attachments_json = ?,
		  attachment_draft_ids_json = ?, reply_to_message_id = ?, status = ?
		 WHERE agent_id = ? AND delivery_id = ?`,
		e.Text, jsonText(atts), jsonText(drafts), nullable(e.ReplyToMessageID), e.Status,
		agentID, e.ID); err != nil {
		return fmt.Errorf("queue: mirror update: %w", err)
	}
	return nil
}

// Delete removes one delivery row. It is idempotent: finish may beat
// cancel.
func (m *Mirror) Delete(ctx context.Context, agentID, deliveryID string) error {
	if err := m.EnsureSchema(ctx); err != nil {
		return err
	}
	if _, err := m.db.Exec(ctx,
		`DELETE FROM projection_queue_deliveries WHERE agent_id = ? AND delivery_id = ?`,
		agentID, deliveryID); err != nil {
		return fmt.Errorf("queue: mirror delete: %w", err)
	}
	return nil
}

// FinishedEditOutcome is one durable finished queue/edit outcome (Bun
// StoredFinishedEdit): the action that closed the session and, for a
// save, the hash of the saved content.
type FinishedEditOutcome struct {
	AgentID    string
	DeliveryID string
	EditID     string
	Action     string // "save" or "cancel"
	SaveHash   string // "" for cancel
}

// RecordFinishedEdit stores one finished queue/edit outcome, replacing
// any outcome for the same session (a session closes once, so a
// replace only ever rewrites the identical row).
func (m *Mirror) RecordFinishedEdit(ctx context.Context, agentID, deliveryID, editID, action, saveHash string) error {
	if err := m.EnsureSchema(ctx); err != nil {
		return err
	}
	if _, err := m.db.Exec(ctx,
		`INSERT OR REPLACE INTO projection_queue_finished_edits
		 (agent_id, delivery_id, edit_id, action, save_hash)
		 VALUES (?, ?, ?, ?, ?)`,
		agentID, deliveryID, editID, action, saveHash); err != nil {
		return fmt.Errorf("queue: mirror record finished edit: %w", err)
	}
	return nil
}

// LoadFinishedEdits returns every finished queue/edit outcome of one
// agent. A host with no table yet reads as empty instead of creating
// one just to answer a read.
func (m *Mirror) LoadFinishedEdits(ctx context.Context, agentID string) ([]FinishedEditOutcome, error) {
	exists, err := m.db.TableExists(ctx, "projection_queue_finished_edits")
	if err != nil {
		return nil, fmt.Errorf("queue: mirror load finished edits: %w", err)
	}
	if !exists {
		return nil, nil
	}
	rows, err := m.db.Query(ctx,
		`SELECT delivery_id, edit_id, action, save_hash
		 FROM projection_queue_finished_edits WHERE agent_id = ?
		 ORDER BY delivery_id ASC, edit_id ASC`, agentID)
	if err != nil {
		return nil, fmt.Errorf("queue: mirror load finished edits: %w", err)
	}
	out := make([]FinishedEditOutcome, 0, len(rows))
	for _, row := range rows {
		out = append(out, FinishedEditOutcome{
			AgentID:    agentID,
			DeliveryID: rowString(row, "delivery_id"),
			EditID:     rowString(row, "edit_id"),
			Action:     rowString(row, "action"),
			SaveHash:   rowString(row, "save_hash"),
		})
	}
	return out, nil
}

// DeleteFinishedEdits removes every finished queue/edit outcome of one
// delivery. It is idempotent: the delivery may already be gone.
func (m *Mirror) DeleteFinishedEdits(ctx context.Context, agentID, deliveryID string) error {
	if err := m.EnsureSchema(ctx); err != nil {
		return err
	}
	if _, err := m.db.Exec(ctx,
		`DELETE FROM projection_queue_finished_edits WHERE agent_id = ? AND delivery_id = ?`,
		agentID, deliveryID); err != nil {
		return fmt.Errorf("queue: mirror delete finished edits: %w", err)
	}
	return nil
}

// SavePositions rewrites the stored order after a steer/reorder, in one
// transaction. The table is resolved before the transaction opens: the
// connection pool holds a single connection, and a table check inside
// the transaction would deadlock against it (the same lesson the
// teamapi SQLStore lane learned with tableExists).
func (m *Mirror) SavePositions(ctx context.Context, agentID string, entries []Entry) error {
	if len(entries) == 0 {
		return nil
	}
	if err := m.EnsureSchema(ctx); err != nil {
		return err
	}
	tx, err := m.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("queue: mirror positions begin: %w", err)
	}
	defer tx.Rollback()
	for i, e := range entries {
		if _, err := tx.ExecContext(ctx,
			`UPDATE projection_queue_deliveries SET position = ? WHERE agent_id = ? AND delivery_id = ?`,
			i+1, agentID, e.ID); err != nil {
			return fmt.Errorf("queue: mirror positions: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("queue: mirror positions commit: %w", err)
	}
	return nil
}

// entryFromRow rebuilds an entry from a mirror row. The status is
// always queued (see Load) and the replay body is rebuilt from the
// stored fields.
func entryFromRow(row map[string]any) Entry {
	text := rowString(row, "text")
	client := rowOptional(row, "client_message_id")
	reply := rowOptional(row, "reply_to_message_id")
	drafts := rowStringSlice(row, "attachment_draft_ids_json")
	atts := rowRawSlice(row, "attachments_json")
	return Entry{
		ID:                 rowString(row, "delivery_id"),
		MessageID:          rowString(row, "message_id"),
		ClientMessageID:    client,
		Text:               text,
		Attachments:        atts,
		AttachmentDraftIDs: drafts,
		ReplyToMessageID:   reply,
		Status:             StatusQueued,
		Editing:            false,
		ThreadID:           rowString(row, "thread_id"),
		CreatedAt:          rowString(row, "created_at"),
		Body:               rebuildBody(text, drafts, reply, client),
	}
}

// normalizeAttachments returns the attachment slices with nil replaced
// by empty, so they store as `[]` rather than `null`.
func normalizeAttachments(atts []json.RawMessage, drafts []string) ([]json.RawMessage, []string) {
	if atts == nil {
		atts = []json.RawMessage{}
	}
	if drafts == nil {
		drafts = []string{}
	}
	return atts, drafts
}

// jsonText marshals a value for a JSON column; a serialization failure
// stores an empty array (the queue keeps serving from memory either
// way).
func jsonText(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// nullable binds a *string as NULL when nil.
func nullable(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// rowString reads a TEXT column, defaulting to "".
func rowString(row map[string]any, key string) string {
	if v, ok := row[key].(string); ok {
		return v
	}
	return ""
}

// rowOptional reads a nullable TEXT column: NULL or empty reads as nil.
func rowOptional(row map[string]any, key string) *string {
	s := rowString(row, key)
	if s == "" {
		return nil
	}
	return &s
}

// rowStringSlice reads a JSON array column of strings; invalid JSON
// reads as empty.
func rowStringSlice(row map[string]any, key string) []string {
	raw := rowString(row, key)
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// rowRawSlice reads a JSON array column of raw values; invalid JSON
// reads as an empty array.
func rowRawSlice(row map[string]any, key string) []json.RawMessage {
	raw := rowString(row, key)
	if raw == "" {
		return []json.RawMessage{}
	}
	var out []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []json.RawMessage{}
	}
	if out == nil {
		return []json.RawMessage{}
	}
	return out
}
