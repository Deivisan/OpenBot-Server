package teamapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// SQLStore implements the teamapi Store on the real SQLite projections
// (`*store.DB`), reconciling the minimal interface in store.go with the
// generic store the P1 lane built. All queries use parameters (never
// string interpolation); writes that span statements run in a
// database/sql transaction. A database that predates an optional table
// reads as empty for that table, mirroring the Rust host's
// `unwrap_or_default` on missing projections.
type SQLStore struct {
	db *store.DB
}

// NewSQLStore builds a Store over an open *store.DB.
func NewSQLStore(db *store.DB) *SQLStore {
	return &SQLStore{db: db}
}

// Close releases the underlying database handle. The daemon owns the
// store for the host lifetime; tests close it to simulate a restart
// over the same userData directory.
func (s *SQLStore) Close() error {
	return s.db.Close()
}

// --- row helpers -----------------------------------------------------------

func rowString(row map[string]any, col string) string {
	switch v := row[col].(type) {
	case nil:
		return ""
	case string:
		return v
	case int64:
		return fmt.Sprintf("%d", v)
	case float64:
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func rowStringPtr(row map[string]any, col string) *string {
	if row[col] == nil {
		return nil
	}
	s := rowString(row, col)
	return &s
}

func rowInt(row map[string]any, col string) int64 {
	switch v := row[col].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case string:
		var n int64
		_, _ = fmt.Sscanf(v, "%d", &n)
		return n
	default:
		return 0
	}
}

func rowIntPtr(row map[string]any, col string) *int64 {
	if row[col] == nil {
		return nil
	}
	n := rowInt(row, col)
	return &n
}

func isNoSuchTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}

func nowRFC3339Millis() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// nowRFC3339 stamps handler defaults. Millis precision (not seconds):
// two ops in the same second must order distinctly, and pins/history
// parse RFC3339 (which accepts millis) on the way back in.
func nowRFC3339() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (s *SQLStore) tableExists(ctx context.Context, name string) bool {
	exists, err := s.db.TableExists(ctx, name)
	return err == nil && exists
}

// --- agents ---------------------------------------------------------------

func (s *SQLStore) ListAgents(ctx context.Context) ([]json.RawMessage, error) {
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents ORDER BY sort_order ASC, agent_id ASC LIMIT 500")
	if err != nil {
		if isNoSuchTable(err) {
			return []json.RawMessage{}, nil
		}
		return nil, err
	}
	out := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		raw := rowString(row, "agent_json")
		if !json.Valid([]byte(raw)) {
			continue
		}
		out = append(out, json.RawMessage(raw))
	}
	return out, nil
}

func (s *SQLStore) Agent(ctx context.Context, id string) (json.RawMessage, bool, error) {
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", id)
	if err != nil {
		if isNoSuchTable(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	raw := rowString(rows[0], "agent_json")
	if !json.Valid([]byte(raw)) {
		return nil, false, nil
	}
	return json.RawMessage(raw), true, nil
}

// AgentModel returns the agent's `model` column ("" when the agent is
// unknown, the table predates the column, or the value is empty). A
// missing projection table reads as empty, like Agent.
func (s *SQLStore) AgentModel(ctx context.Context, id string) (string, error) {
	rows, err := s.db.Query(ctx,
		"SELECT model FROM projection_agents WHERE agent_id = ? LIMIT 1", id)
	if err != nil {
		if isNoSuchTable(err) {
			return "", nil
		}
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rowString(rows[0], "model"), nil
}

// AgentPreviewMaxLength is the sidebar preview cap: Bun
// AgentStore.updatePreview stores `preview.slice(0, 180)` JS units.
const AgentPreviewMaxLength = 180

// UpdateAgentPreview stores the last answer as the agent's sidebar
// preview, truncated to AgentPreviewMaxLength UTF-16 units, and bumps
// updatedAt (Bun AgentStore.updatePreview). Unknown agents answer
// ErrAgentNotFound. Other bot fields are preserved byte-for-byte.
func (s *SQLStore) UpdateAgentPreview(ctx context.Context, id, preview string) (json.RawMessage, error) {
	bot, found, err := s.Agent(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrAgentNotFound
	}
	agent := map[string]json.RawMessage{}
	if len(bot) > 0 {
		if err := json.Unmarshal(bot, &agent); err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(truncateUTF16(preview, AgentPreviewMaxLength))
	if err != nil {
		return nil, err
	}
	agent["preview"] = encoded
	updatedAt, err := json.Marshal(nowRFC3339Millis())
	if err != nil {
		return nil, err
	}
	agent["updatedAt"] = updatedAt
	merged, err := json.Marshal(agent)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_agents SET agent_json = ?, updated_at = ? WHERE agent_id = ?",
		string(merged), nowRFC3339Millis(), id); err != nil {
		return nil, err
	}
	return json.RawMessage(merged), nil
}

// PatchAgent applies already-validated profile/model fields to one
// agent's bot JSON (and the model column when `model` is set),
// returning the updated bot value. Unknown agent answers
// ErrAgentNotFound. This backs PATCH /v1/agents/{id} (the model
// picker's save path); the turns driver reads the model column per
// turn, so a picker selection takes effect on the next message.
func (s *SQLStore) PatchAgent(ctx context.Context, id string, fields map[string]any) (json.RawMessage, error) {
	bot, found, err := s.Agent(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrAgentNotFound
	}
	agent := map[string]json.RawMessage{}
	if len(bot) > 0 {
		if err := json.Unmarshal(bot, &agent); err != nil {
			return nil, err
		}
	}
	model := ""
	hasModel := false
	for key, value := range fields {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		agent[key] = encoded
		if key == "model" {
			if text, ok := value.(string); ok {
				model, hasModel = text, true
			}
		}
	}
	encoded, err := json.Marshal(agent)
	if err != nil {
		return nil, err
	}
	now := nowRFC3339Millis()
	query := "UPDATE projection_agents SET agent_json = ?, updated_at = ? WHERE agent_id = ?"
	args := []any{string(encoded), now, id}
	if hasModel {
		query = "UPDATE projection_agents SET agent_json = ?, model = ?, updated_at = ? WHERE agent_id = ?"
		args = []any{string(encoded), model, now, id}
	}
	res, err := s.db.Exec(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if affected == 0 {
		return nil, ErrAgentNotFound
	}
	return json.RawMessage(encoded), nil
}

// AgentForThread resolves the owning agent of a thread id ("" when
// unknown): the feedback-card and marker flush paths only know the
// thread, but sync sets are scoped by agent.
func (s *SQLStore) AgentForThread(ctx context.Context, threadID string) string {
	if s == nil || s.db == nil || threadID == "" {
		return ""
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_id FROM projection_threads WHERE thread_id = ? LIMIT 1", threadID)
	if err != nil || len(rows) == 0 {
		return ""
	}
	return rowString(rows[0], "agent_id")
}

func (s *SQLStore) RequireAgent(ctx context.Context, agentID string) (string, error) {
	rows, err := s.db.Query(ctx,
		"SELECT thread_id FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return "", ErrAgentNotFound
		}
		return "", err
	}
	if len(rows) == 0 {
		return "", ErrAgentNotFound
	}
	// The thread id may be empty when the agent has no conversation yet;
	// that is not an unknown agent (the Rust host returns it as None).
	return rowString(rows[0], "thread_id"), nil
}

// --- tasks ----------------------------------------------------------------

func taskFromRow(row map[string]any, activeTurnID *string, pending bool) Task {
	threadID := rowString(row, "thread_id")
	taskID := rowString(row, "task_id")
	if taskID == "" {
		taskID = threadID
	}
	origin := rowString(row, "origin")
	if origin != "agent" {
		origin = "user"
	}
	archivedAt := rowString(row, "archived_at")
	var closedAt *string
	if archivedAt != "" {
		closed := truncateUTF16(archivedAt, 160)
		closedAt = &closed
	}
	state := "idle"
	if closedAt != nil {
		state = "closed"
	} else if activeTurnID != nil {
		state = "running"
	} else if pending {
		state = "queued"
	}
	var outcome *string
	switch rowString(row, "outcome") {
	case "completed", "failed", "interrupted":
		value := rowString(row, "outcome")
		outcome = &value
	}
	var taskErr *string
	if errText := rowString(row, "error"); errText != "" {
		value := truncateUTF16(errText, 2000)
		taskErr = &value
	}
	return Task{
		ID:             taskID,
		AgentID:        rowString(row, "agent_id"),
		ThreadID:       threadID,
		Origin:         origin,
		Title:          truncateUTF16(rowString(row, "title"), 120),
		State:          state,
		Outcome:        outcome,
		Hold:           nil,
		ActiveTurnID:   activeTurnID,
		Progress:       nil,
		Error:          taskErr,
		QueuedMessages: []any{},
		CreatedAt:      truncateUTF16(rowString(row, "created_at"), 160),
		UpdatedAt:      truncateUTF16(rowString(row, "updated_at"), 160),
		ClosedAt:       closedAt,
	}
}

func (s *SQLStore) ListTasks(ctx context.Context, agentID string) ([]Task, error) {
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return nil, err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return []Task{}, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, agent_id,
		        origin, title, outcome, error, created_at, updated_at, archived_at
		 FROM projection_agent_threads
		 WHERE agent_id = ? AND archived_at IS NULL
		 ORDER BY updated_at DESC, thread_id ASC LIMIT 50`, agentID)
	if err != nil {
		return nil, err
	}
	queuedByThread, err := s.queuedMessagesByThread(ctx, agentID)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		threadID := rowString(row, "thread_id")
		if threadID == "" {
			continue
		}
		_, activeTurnID, err := s.ThreadMeta(ctx, agentID, threadID)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, applyQueuedMessages(taskFromRow(row, activeTurnID, false), queuedByThread[threadID]))
	}
	return tasks, nil
}

func (s *SQLStore) TaskRow(ctx context.Context, agentID, taskID string) (Task, error) {
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return Task{}, err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return Task{}, ErrTaskNotFound
	}
	rows, err := s.db.Query(ctx,
		`SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, agent_id,
		        origin, title, outcome, error, created_at, updated_at, archived_at
		 FROM projection_agent_threads
		 WHERE agent_id = ? AND (legacy_task_id = ? OR (legacy_task_id IS NULL AND thread_id = ?))
		 LIMIT 1`, agentID, taskID, taskID)
	if err != nil {
		return Task{}, err
	}
	if len(rows) == 0 {
		return Task{}, ErrTaskNotFound
	}
	row := rows[0]
	if rowString(row, "thread_id") == "" {
		return Task{}, ErrTaskNotFound
	}
	threadID := rowString(row, "thread_id")
	_, activeTurnID, err := s.ThreadMeta(ctx, agentID, threadID)
	if err != nil {
		return Task{}, err
	}
	queued, err := s.queuedMessagesForThread(ctx, agentID, threadID)
	if err != nil {
		return Task{}, err
	}
	return applyQueuedMessages(taskFromRow(row, activeTurnID, false), queued), nil
}

func (s *SQLStore) CloseTask(ctx context.Context, agentID, threadID string) error {
	now := nowRFC3339Millis()
	_, err := s.db.Exec(ctx,
		`UPDATE projection_agent_threads
		 SET archived_at = ?, outcome = COALESCE(outcome, 'completed'), updated_at = ?
		 WHERE thread_id = ? AND agent_id = ?`, now, now, threadID, agentID)
	return err
}

func (s *SQLStore) ReopenTask(ctx context.Context, agentID, threadID string) error {
	now := nowRFC3339Millis()
	_, err := s.db.Exec(ctx,
		`UPDATE projection_agent_threads
		 SET archived_at = NULL, outcome = NULL, updated_at = ?
		 WHERE thread_id = ? AND agent_id = ?`, now, threadID, agentID)
	return err
}

// --- turn driver writes ----------------------------------------------------

// FirstTaskThread returns the thread id of the agent's newest live task
// (the thread the messages route and the queue list resolve to), or ""
// when the agent has no live task. It mirrors the harness
// (refMessages resolves ListTasks[0]) without materialising the task
// list. A database without the registry reads as no live task.
func (s *SQLStore) FirstTaskThread(ctx context.Context, agentID string) (string, error) {
	agentThreadID, err := s.RequireAgent(ctx, agentID)
	if err != nil {
		return "", err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return agentThreadID, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT thread_id FROM projection_agent_threads
		 WHERE agent_id = ? AND archived_at IS NULL
		 ORDER BY updated_at DESC, thread_id ASC LIMIT 1`, agentID)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		// Legacy agents (created before the registry existed, or by
		// the Bun host without a registry row) keep their current
		// thread only in projection_agents.thread_id: sending to
		// them must resolve that thread, not 404 agent_not_found.
		return agentThreadID, nil
	}
	return rowString(rows[0], "thread_id"), nil
}

// CreateTask creates a thread plus its registry row and points the agent
// at it, mirroring the Rust `start` (tasks.rs): the thread id is
// `openbot-thread-<uuid>`, the public task id is a fresh uuid
// (legacy_task_id), origin is "user" and title_source is "user". The
// caller supplies the title (first line of the opening text, 120 chars).
// The registry insert lists only the columns the Bun projection owns;
// last_event_sequence starts at 0 like the Rust host's script.
func (s *SQLStore) CreateTask(ctx context.Context, agentID, title string) (taskID, threadID string, err error) {
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return "", "", err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return "", "", fmt.Errorf("teamapi: cannot start the task (no task registry)")
	}
	threadID = "openbot-thread-" + newUUID()
	taskID = newUUID()
	now := nowRFC3339Millis()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_threads
		   (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, NULL, ?, ?, 0)`,
		threadID, agentID, title, now, now); err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_agent_threads
		   (thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error,
		    created_at, updated_at, archived_at, last_event_sequence,
		    branch_source_thread_id, branch_source_message_id, branch_through_message_id, routine_id)
		 VALUES (?, ?, ?, 'user', ?, 'user', NULL, NULL, ?, ?, NULL, 0, NULL, NULL, NULL, NULL)`,
		threadID, agentID, taskID, title, now, now); err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE projection_agents SET thread_id = ?, updated_at = ?,
		   agent_json = json_set(agent_json, '$.threadId', ?, '$.updatedAt', ?)
		 WHERE agent_id = ?`,
		threadID, now, threadID, now, agentID); err != nil {
		return "", "", err
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return taskID, threadID, nil
}

// SetActiveTurn records (or clears, with nil) the running turn of a
// thread in `projection_threads.active_turn_id`. The task list derives
// its `state` (running vs idle) from this column, so the driver sets it
// when a turn starts and clears it when the turn ends.
func (s *SQLStore) SetActiveTurn(ctx context.Context, threadID string, turnID *string) error {
	var value any
	if turnID != nil {
		value = *turnID
	}
	_, err := s.db.Exec(ctx,
		`UPDATE projection_threads SET active_turn_id = ? WHERE thread_id = ?`,
		value, threadID)
	return err
}

// InsertMessage appends one message row to `projection_thread_messages`,
// mirroring the e2e harness insert (the Rust seed shape): ordinal is
// max(ordinal)+1 for the thread, the message JSON carries
// id/turnId/author/text/createdAt/status/itemType plus empty reactions,
// group_start is now, group_first is 1, group_id is "turn:"+turnID and
// turn_rank is 0 for the user and 3 for the assistant. The thread
// revision (`last_event_sequence`) is bumped so snapshot revisions stay
// ahead of the streamed deltas, like the Rust host's persist. An empty
// itemType stores NULL.
func (s *SQLStore) InsertMessage(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string) error {
	return s.InsertMessageWithAttachments(ctx, threadID, messageID, turnID, author, status, itemType, text, nil)
}

// nextThreadEventSequence returns the thread's next last_event_sequence
// (current + 1, or 1 when no thread row exists yet). The real
// projection_thread_messages.last_event_sequence is NOT NULL, so every
// insert must stamp it; hermetic test schemas that omit the column on
// projection_threads still resolve through the COALESCE fallback path
// in stampThreadEventSequence below (UPDATE of a missing column is a
// no-op error we ignore, matching the previous fire-and-forget bump).
func (s *SQLStore) nextThreadEventSequence(ctx context.Context, threadID string) int64 {
	rows, err := s.db.Query(ctx,
		"SELECT COALESCE(last_event_sequence,0) AS s FROM projection_threads WHERE thread_id = ?", threadID)
	if err != nil || len(rows) == 0 {
		return 1
	}
	return rowInt(rows[0], "s") + 1
}

// stampThreadEventSequence sets the thread revision stamped on the
// just-inserted message.
func (s *SQLStore) stampThreadEventSequence(ctx context.Context, threadID string, seq int64) {
	_, _ = s.db.Exec(ctx,
		"UPDATE projection_threads SET last_event_sequence = ? WHERE thread_id = ?", seq, threadID)
}

// InsertMessageWithAttachments is InsertMessage with the message's
// attachments carried in the persisted message JSON (the Bun
// conversation message shape). The attachments key is omitted when
// empty, so a message without attachments stays byte-identical.
func (s *SQLStore) InsertMessageWithAttachments(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string, attachments []map[string]any) error {
	rows, err := s.db.Query(ctx,
		"SELECT COALESCE(MAX(ordinal),0) AS m FROM projection_thread_messages WHERE thread_id = ?", threadID)
	if err != nil {
		return err
	}
	var ordinal int64 = 1
	if len(rows) > 0 {
		ordinal = rowInt(rows[0], "m") + 1
	}
	now := nowRFC3339Millis()
	msg := map[string]any{
		"id": messageID, "turnId": turnID, "author": author, "text": text,
		"createdAt": now, "status": status, "itemType": itemType,
		"reactions": []any{}, "reaction": nil,
	}
	if len(attachments) > 0 {
		msg["attachments"] = attachments
	}
	msgJSON, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	var itemTypeVal any
	if itemType != "" {
		itemTypeVal = itemType
	}
	turnRank := int64(0)
	if author == "assistant" {
		turnRank = 3
	}
	seq := s.nextThreadEventSequence(ctx, threadID)
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_thread_messages
		 (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, group_start, group_first, group_id, turn_rank, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		threadID, messageID, turnID, author, status, itemTypeVal, now, ordinal, string(msgJSON),
		now, 1, "turn:"+turnID, turnRank, seq); err != nil {
		return err
	}
	s.stampThreadEventSequence(ctx, threadID, seq)
	return nil
}

// InsertRoutinePromptMessage persists one routine turn's user prompt
// with the Bun routine shape (drain-scheduler.ts): itemType "routine"
// plus the routine identity payload, so the app renders a compact
// routine marker row instead of a full user bubble in the main chat.
// The ref must come from ValidRoutinePromptRef; an invalid ref is an
// error (the caller falls back to the plain user insert).
func (s *SQLStore) InsertRoutinePromptMessage(ctx context.Context, threadID, messageID, turnID, text string, ref RoutinePromptRef) error {
	if s == nil || s.db == nil {
		return nil
	}
	if _, ok := ValidRoutinePromptRef(ref.RoutineID, ref.RunID, ref.Name, ref.ScheduledFor); !ok {
		return &Error{Code: "invalid", Message: "routine prompt ref invalid", Status: 400}
	}
	rows, err := s.db.Query(ctx,
		"SELECT COALESCE(MAX(ordinal),0) AS m FROM projection_thread_messages WHERE thread_id = ?", threadID)
	if err != nil {
		return err
	}
	var ordinal int64 = 1
	if len(rows) > 0 {
		ordinal = rowInt(rows[0], "m") + 1
	}
	now := nowRFC3339Millis()
	msg := map[string]any{
		"id": messageID, "turnId": turnID, "author": "user", "text": text,
		"createdAt": now, "status": "completed", "itemType": RoutinePromptItemType,
		"routine": map[string]any{
			"routineId": ref.RoutineID, "runId": ref.RunID,
			"name": ref.Name, "scheduledFor": ref.ScheduledFor,
		},
		"reactions": []any{}, "reaction": nil,
	}
	msgJSON, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	seq := s.nextThreadEventSequence(ctx, threadID)
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_thread_messages
		 (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, group_start, group_first, group_id, turn_rank, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		threadID, messageID, turnID, "user", "completed", RoutinePromptItemType, now, ordinal, string(msgJSON),
		now, 1, "turn:"+turnID, 0, seq); err != nil {
		return err
	}
	s.stampThreadEventSequence(ctx, threadID, seq)
	return nil
}

// --- thread resolution ----------------------------------------------------

func (s *SQLStore) ResolveTaskThread(ctx context.Context, agentID, taskID string) (string, error) {
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return "", err
	}
	rows, err := s.db.Query(ctx,
		"SELECT thread_id FROM projection_threads WHERE thread_id = ? AND agent_id = ? LIMIT 1",
		taskID, agentID)
	if err == nil && len(rows) > 0 {
		if threadID := rowString(rows[0], "thread_id"); threadID != "" {
			return threadID, nil
		}
	} else if err != nil && !isNoSuchTable(err) {
		return "", err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return "", ErrTaskNotFound
	}
	rows, err = s.db.Query(ctx,
		`SELECT thread_id FROM projection_agent_threads
		 WHERE agent_id = ? AND (legacy_task_id = ? OR (legacy_task_id IS NULL AND thread_id = ?))
		 LIMIT 1`, agentID, taskID, taskID)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", ErrTaskNotFound
	}
	if threadID := rowString(rows[0], "thread_id"); threadID != "" {
		return threadID, nil
	}
	return "", ErrTaskNotFound
}

func (s *SQLStore) CanonicalTaskID(ctx context.Context, threadID, fallback string) (string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(legacy_task_id, thread_id) AS task_id
		 FROM projection_agent_threads WHERE thread_id = ? LIMIT 1`, threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return fallback, nil
		}
		return "", err
	}
	if len(rows) == 0 {
		return fallback, nil
	}
	if taskID := rowString(rows[0], "task_id"); taskID != "" {
		return taskID, nil
	}
	return fallback, nil
}

func (s *SQLStore) ThreadMeta(ctx context.Context, agentID, threadID string) (uint64, *string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT last_event_sequence, active_turn_id FROM projection_threads
		 WHERE thread_id = ? AND agent_id = ? LIMIT 1`, threadID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return 0, nil, nil
		}
		return 0, nil, err
	}
	if len(rows) == 0 {
		return 0, nil, nil
	}
	revision := uint64(rowInt(rows[0], "last_event_sequence"))
	var activeTurnID *string
	if turnID := rowString(rows[0], "active_turn_id"); turnID != "" && validIdentifier(turnID) {
		activeTurnID = &turnID
	}
	return revision, activeTurnID, nil
}

// --- messages --------------------------------------------------------------

func parseMessageRow(row map[string]any) MessageRow {
	return MessageRow{
		MessageID:   rowString(row, "message_id"),
		TurnID:      rowString(row, "turn_id"),
		Author:      rowString(row, "author"),
		Status:      rowString(row, "status"),
		CreatedAt:   rowString(row, "created_at"),
		Ordinal:     rowInt(row, "ordinal"),
		GroupStart:  rowStringPtr(row, "group_start"),
		GroupFirst:  rowIntPtr(row, "group_first"),
		GroupID:     rowStringPtr(row, "group_id"),
		TurnRank:    rowIntPtr(row, "turn_rank"),
		MessageJSON: rowString(row, "message_json"),
	}
}

func (s *SQLStore) MessageRow(ctx context.Context, threadID, messageID string) (*MessageRow, error) {
	rows, err := s.db.Query(ctx,
		"SELECT "+pageColumns+" FROM projection_thread_messages WHERE thread_id = ? AND message_id = ? LIMIT 1",
		threadID, messageID)
	if err != nil {
		if isNoSuchTable(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := parseMessageRow(rows[0])
	return &row, nil
}

// threadRowsFilter is the raw row filter of the store listers:
// non-commentary thought rows are internal and never listed, but
// commentary thought rows (`<turnId>:thought:<n>` with item_type
// 'commentary', the Bun reasoning rows the app renders as the
// thinking block) ARE listed. Commentary is read from the item_type
// column or, when that is NULL, from the message JSON's itemType
// (the Bun writer stamps both with the same value). Chat visibility
// (author, empty text, welcome markers) is enforced by the
// projections (projectMessageRow), so internal consumers (tests,
// attachment resolution, sync logs, feedback cards) see every
// persisted row.
const threadRowsFilter = "(message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought' OR COALESCE(item_type, '') = 'commentary' OR COALESCE(json_extract(message_json, '$.itemType'), '') = 'commentary')"

func (s *SQLStore) ListMessages(ctx context.Context, threadID string, before *OrderKey, limit int) ([]MessageRow, error) {
	query := "SELECT " + pageColumns + " FROM projection_thread_messages WHERE thread_id = ? AND " + threadRowsFilter
	args := []any{threadID}
	if before != nil {
		query += " AND (COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id) < (?, ?, ?, ?, ?, ?, ?)"
		args = append(args, before.GroupStart, before.GroupFirst, before.GroupID, before.TurnRank, before.CreatedAt, before.Ordinal, before.MessageID)
	}
	query += " ORDER BY " + pageOrderKeyDesc + " LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		if isNoSuchTable(err) {
			return []MessageRow{}, nil
		}
		return nil, err
	}
	out := make([]MessageRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, parseMessageRow(row))
	}
	return out, nil
}

// ListMessagesFrom lists message rows oldest-first at or after the given
// order key (nil = from the bottom), mirroring ListMessages with the
// comparison and the order flipped.
func (s *SQLStore) ListMessagesFrom(ctx context.Context, threadID string, from *OrderKey, limit int) ([]MessageRow, error) {
	query := "SELECT " + pageColumns + " FROM projection_thread_messages WHERE thread_id = ? AND " + threadRowsFilter
	args := []any{threadID}
	if from != nil {
		query += " AND (COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id) >= (?, ?, ?, ?, ?, ?, ?)"
		args = append(args, from.GroupStart, from.GroupFirst, from.GroupID, from.TurnRank, from.CreatedAt, from.Ordinal, from.MessageID)
	}
	query += " ORDER BY " + pageOrderKeyAsc + " LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		if isNoSuchTable(err) {
			return []MessageRow{}, nil
		}
		return nil, err
	}
	out := make([]MessageRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, parseMessageRow(row))
	}
	return out, nil
}

// --- read state ------------------------------------------------------------

// readStateForThread computes one thread's read state, mirroring the Rust
// batch query: the stored cursor (latest reads row) is validated as an
// identifier, a cursor pointing at a gone message resets to the latest
// message, and no cursor means everything visible is unread.
func (s *SQLStore) readStateForThread(ctx context.Context, taskID, threadID string) (ReadState, error) {
	zero := ReadState{TaskID: taskID, UnreadCount: 0}
	var through *string
	rows, err := s.db.Query(ctx,
		`SELECT through_message_id FROM projection_thread_reads
		 WHERE thread_id = ? ORDER BY updated_at DESC LIMIT 1`, threadID)
	if err != nil && !isNoSuchTable(err) {
		return zero, err
	}
	if err == nil && len(rows) > 0 {
		if stored := rowString(rows[0], "through_message_id"); stored != "" && validIdentifier(stored) {
			// The stored cursor is only effective when the message still
			// exists; a gone cursor resets to the latest message.
			if exists, err := s.MessageRow(ctx, threadID, stored); err != nil {
				return zero, err
			} else if exists != nil {
				through = &stored
			} else {
				latest, err := s.ListMessages(ctx, threadID, nil, 1)
				if err != nil {
					return zero, err
				}
				if len(latest) > 0 {
					id := latest[0].MessageID
					through = &id
				}
			}
		}
	}
	// Count visible messages after the cursor (or all visible when the
	// cursor is null) and find the first unread one.
	countQuery := "SELECT COUNT(*) AS n FROM projection_thread_messages WHERE thread_id = ? AND " + readVisibleFilter
	firstQuery := "SELECT message_id FROM projection_thread_messages WHERE thread_id = ? AND " + readVisibleFilter
	var countArgs, firstArgs []any
	if through != nil {
		throughRow, err := s.MessageRow(ctx, threadID, *through)
		if err != nil {
			return zero, err
		}
		if throughRow == nil {
			// The cursor vanished between reads; treat as no cursor.
			through = nil
		} else {
			key := throughRow.OrderKey()
			tuple := "(COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id) > (?, ?, ?, ?, ?, ?, ?)"
			countQuery += " AND " + tuple
			firstQuery += " AND " + tuple
			countArgs = []any{threadID, key.GroupStart, key.GroupFirst, key.GroupID, key.TurnRank, key.CreatedAt, key.Ordinal, key.MessageID}
			firstArgs = []any{threadID, key.GroupStart, key.GroupFirst, key.GroupID, key.TurnRank, key.CreatedAt, key.Ordinal, key.MessageID}
		}
	}
	if through == nil {
		countArgs = []any{threadID}
		firstArgs = []any{threadID}
	}
	countRows, err := s.db.Query(ctx, countQuery, countArgs...)
	if err != nil {
		if isNoSuchTable(err) {
			return zero, nil
		}
		return zero, err
	}
	unread := 0
	if len(countRows) > 0 {
		unread = int(rowInt(countRows[0], "n"))
	}
	var firstUnread *string
	firstRows, err := s.db.Query(ctx, firstQuery+" ORDER BY "+pageOrderKey+" ASC LIMIT 1", firstArgs...)
	if err != nil {
		if isNoSuchTable(err) {
			return zero, nil
		}
		return zero, err
	}
	if len(firstRows) > 0 {
		if id := rowString(firstRows[0], "message_id"); id != "" {
			firstUnread = &id
		}
	}
	return ReadState{
		TaskID:               taskID,
		UnreadCount:          unread,
		FirstUnreadMessageID: firstUnread,
		ThroughMessageID:     through,
	}, nil
}

func (s *SQLStore) ReadState(ctx context.Context, taskID, threadID string) (ReadState, error) {
	return s.readStateForThread(ctx, taskID, threadID)
}

func (s *SQLStore) ListReadStates(ctx context.Context, agentID string) ([]ReadState, error) {
	currentThreadID, err := s.RequireAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	threads, err := s.liveThreads(ctx, agentID)
	if err != nil {
		return nil, err
	}
	// Bun's listTaskReads scope: the agent's snapshot tasks
	// (registry rows, state != closed) — plus, in this host's
	// thread model, the agent's current thread when it has no
	// registry row. Orphaned legacy mains (projection_threads rows
	// superseded by a topic, never registered, never current) must
	// not contribute unread: their cursors freeze at supersession
	// and every rollup poll re-lit the agent's unread dot forever
	// (device bug 2026-12-11: dots on almost every bot).
	states := make([]ReadState, 0, len(threads))
	for _, thread := range threads {
		if !thread.registered && thread.threadID != currentThreadID {
			continue
		}
		state, err := s.readStateForThread(ctx, thread.taskID, thread.threadID)
		if err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	return states, nil
}

// liveThread is one live (unarchived) thread with its canonical task id.
// registered reports a projection_agent_threads row (the Bun task
// registry); ListReadStates scopes to registered threads plus the
// agent's current thread. The no-registry-schema branch marks every
// row registered (legacy in-scope behavior for hermetic schemas).
type liveThread struct {
	threadID   string
	taskID     string
	registered bool
}

func (s *SQLStore) liveThreads(ctx context.Context, agentID string) ([]liveThread, error) {
	hasRegistry := s.tableExists(ctx, "projection_agent_threads")
	var query string
	if hasRegistry {
		query = `SELECT t.thread_id AS thread_id, COALESCE(at.legacy_task_id, t.thread_id) AS task_id,
				        at.thread_id AS registry_thread_id
			 FROM projection_threads t
			 LEFT JOIN projection_agent_threads at ON at.thread_id = t.thread_id
			 WHERE t.agent_id = ? AND (at.thread_id IS NULL OR at.archived_at IS NULL)
			 ORDER BY t.updated_at DESC, t.thread_id ASC LIMIT 1000`
	} else {
		query = `SELECT thread_id AS thread_id, thread_id AS task_id, thread_id AS registry_thread_id
			 FROM projection_threads WHERE agent_id = ?
			 ORDER BY updated_at DESC, thread_id ASC LIMIT 1000`
	}
	rows, err := s.db.Query(ctx, query, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []liveThread{}, nil
		}
		return nil, err
	}
	out := make([]liveThread, 0, len(rows))
	for _, row := range rows {
		threadID := rowString(row, "thread_id")
		if threadID == "" {
			continue
		}
		taskID := rowString(row, "task_id")
		if taskID == "" {
			taskID = threadID
		}
		out = append(out, liveThread{threadID: threadID, taskID: taskID, registered: rowString(row, "registry_thread_id") != ""})
	}
	return out, nil
}

// memberForThread resolves the reads member for a thread: the existing
// reads member, else the latest user message's senderMember id, else
// "local" (the single-user resolution of the Rust host).
func (s *SQLStore) memberForThread(ctx context.Context, threadID string) (string, error) {
	rows, err := s.db.Query(ctx,
		"SELECT member_id FROM projection_thread_reads WHERE thread_id = ? ORDER BY updated_at DESC LIMIT 1", threadID)
	if err == nil && len(rows) > 0 {
		if member := rowString(rows[0], "member_id"); validIdentifier(member) {
			return member, nil
		}
	} else if err != nil && !isNoSuchTable(err) {
		return "", err
	}
	rows, err = s.db.Query(ctx,
		`SELECT json_extract(message_json, '$.senderMember.id') AS member
		 FROM projection_thread_messages
		 WHERE thread_id = ? AND json_extract(message_json, '$.senderMember.id') IS NOT NULL
		 ORDER BY ordinal DESC LIMIT 1`, threadID)
	if err == nil && len(rows) > 0 {
		if member := rowString(rows[0], "member"); validIdentifier(member) {
			return member, nil
		}
	} else if err != nil && !isNoSuchTable(err) {
		return "", err
	}
	return "local", nil
}

func (s *SQLStore) MarkRead(ctx context.Context, taskID, threadID, throughID string) (ReadState, error) {
	// An unknown boundary leaves the state unchanged (Bun semantics).
	throughRow, err := s.MessageRow(ctx, threadID, throughID)
	if err != nil {
		return ReadState{}, err
	}
	if throughRow == nil {
		return s.readStateForThread(ctx, taskID, threadID)
	}
	member, err := s.memberForThread(ctx, threadID)
	if err != nil {
		return ReadState{}, err
	}
	now := nowRFC3339Millis()
	key := throughRow.OrderKey()
	// One conditional UPSERT: the insert is suppressed when the stored
	// cursor is not strictly before the requested one, so concurrent
	// calls cannot rewind it (mirrors the Rust mark guard).
	_, err = s.db.Exec(ctx,
		`INSERT INTO projection_thread_reads (thread_id, member_id, through_message_id, updated_at)
		 SELECT ?, ?, ?, ?
		 WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = ?)
		   AND EXISTS (SELECT 1 FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?)
		   AND NOT EXISTS (
		     SELECT 1 FROM projection_thread_reads r
		     JOIN projection_thread_messages cur ON cur.thread_id = r.thread_id AND cur.message_id = r.through_message_id
		     WHERE r.thread_id = ? AND r.member_id = ?
		       AND (?, ?, ?, ?, ?, ?, ?) <= (SELECT COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id FROM projection_thread_messages cur2 WHERE cur2.thread_id = r.thread_id AND cur2.message_id = r.through_message_id))
		 ON CONFLICT(thread_id, member_id) DO UPDATE SET
		   through_message_id = excluded.through_message_id, updated_at = excluded.updated_at
		   WHERE projection_thread_reads.through_message_id IS NOT excluded.through_message_id`,
		threadID, member, throughID, now,
		threadID,
		threadID, throughID,
		threadID, member,
		key.GroupStart, key.GroupFirst, key.GroupID, key.TurnRank, key.CreatedAt, key.Ordinal, key.MessageID)
	if err != nil {
		return ReadState{}, fmt.Errorf("store: mark read: %w", err)
	}
	return s.readStateForThread(ctx, taskID, threadID)
}

// --- thread writes ---------------------------------------------------------

func (s *SQLStore) RenameThread(ctx context.Context, agentID, threadID, title string) error {
	now := nowRFC3339Millis()
	// Resolve table existence before opening the transaction: the pool
	// holds a single connection, so a probe inside the transaction
	// would wait on the connection the transaction itself holds.
	hasRegistry := s.tableExists(ctx, "projection_agent_threads")
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_threads SET title = ?, updated_at = ? WHERE thread_id = ? AND agent_id = ?",
		title, now, threadID, agentID); err != nil {
		return err
	}
	if hasRegistry {
		if _, err := tx.ExecContext(ctx,
			"UPDATE projection_agent_threads SET title = ?, title_source = 'user', updated_at = ? WHERE thread_id = ?",
			title, now, threadID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// agentWrittenThreadTables are the agent-written child tables a thread
// delete must clear explicitly (no cascade: the connection runs with
// foreign_keys ON but the projections carry no FK constraints).
var agentWrittenThreadTables = []string{
	"projection_turns",
	"projection_thread_activities",
	"projection_thread_read_baselines",
	"projection_provider_sessions",
	"projection_read_baselines",
}

func (s *SQLStore) DeleteThread(ctx context.Context, agentID, threadID string) error {
	current, err := s.RequireAgent(ctx, agentID)
	if err != nil {
		return err
	}
	if current == threadID {
		live, err := s.liveThreads(ctx, agentID)
		if err != nil {
			return err
		}
		if len(live) <= 1 {
			if err := s.rotateThread(ctx, agentID); err != nil {
				return err
			}
		} else {
			for _, thread := range live {
				if thread.threadID != threadID {
					if err := s.repointAgentThread(ctx, agentID, thread.threadID); err != nil {
						return err
					}
					break
				}
			}
		}
	}
	// Attachment rows first, best-effort (an older DB may lack the table).
	if s.tableExists(ctx, "projection_attachments") && s.tableExists(ctx, "projection_thread_messages") {
		_, _ = s.db.Exec(ctx,
			`DELETE FROM projection_attachments
			 WHERE owner_kind = 'thread-message' AND owner_id IN
			   (SELECT message_id FROM projection_thread_messages WHERE thread_id = ?)`, threadID)
	}
	// Resolve which tables exist before opening the transaction (the
	// pool holds a single connection; a probe inside the transaction
	// would wait on the connection the transaction itself holds).
	existing := map[string]bool{}
	for _, table := range append([]string{
		"projection_pinned_thread_messages",
		"projection_thread_reads",
		"projection_thread_messages",
		"projection_agent_threads",
	}, agentWrittenThreadTables...) {
		existing[table] = s.tableExists(ctx, table)
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	execInTx := func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}
	for _, table := range []string{"projection_pinned_thread_messages", "projection_thread_reads", "projection_thread_messages"} {
		if existing[table] {
			if err := execInTx("DELETE FROM "+table+" WHERE thread_id = ?", threadID); err != nil {
				return err
			}
		}
	}
	for _, table := range agentWrittenThreadTables {
		if existing[table] {
			if err := execInTx("DELETE FROM "+table+" WHERE thread_id = ?", threadID); err != nil {
				return err
			}
		}
	}
	if existing["projection_agent_threads"] {
		if err := execInTx("DELETE FROM projection_agent_threads WHERE thread_id = ?", threadID); err != nil {
			return err
		}
	}
	if err := execInTx("DELETE FROM projection_threads WHERE thread_id = ? AND agent_id = ?", threadID, agentID); err != nil {
		return err
	}
	return tx.Commit()
}

// rotateThread starts a fresh empty thread for the agent and points the
// agent at it (the agent is never left thread-less), mirroring the Rust
// `rotate_thread`: the new thread is known only to `projection_threads`.
func (s *SQLStore) rotateThread(ctx context.Context, agentID string) error {
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return ErrAgentNotFound
	}
	var agent map[string]any
	raw := rowString(rows[0], "agent_json")
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &agent)
	}
	if agent == nil {
		agent = map[string]any{"id": agentID}
	}
	name := "Chat"
	if value, ok := agent["name"].(string); ok && value != "" {
		name = value
	}
	threadID := "openbot-thread-" + newUUID()
	now := nowRFC3339Millis()
	agent["threadId"] = threadID
	agent["updatedAt"] = now
	agentJSON, err := json.Marshal(agent)
	if err != nil {
		return err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_threads
		   (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, NULL, ?, ?, 0)`,
		threadID, agentID, name, now, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_agents SET thread_id = ?, updated_at = ?, agent_json = ? WHERE agent_id = ?",
		threadID, now, string(agentJSON), agentID); err != nil {
		return err
	}
	return tx.Commit()
}

// RepointAgentThread points the agent at another thread (its current
// conversation). The turn driver calls it on send so the agent's
// current thread follows the task being answered.
func (s *SQLStore) RepointAgentThread(ctx context.Context, agentID, threadID string) error {
	return s.repointAgentThread(ctx, agentID, threadID)
}

func (s *SQLStore) repointAgentThread(ctx context.Context, agentID, threadID string) error {
	now := nowRFC3339Millis()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE projection_agents SET thread_id = ?, updated_at = ?,
		   agent_json = json_set(agent_json, '$.threadId', ?, '$.updatedAt', ?)
		 WHERE agent_id = ?`,
		threadID, now, threadID, now, agentID); err != nil {
		return err
	}
	return tx.Commit()
}

// --- search ----------------------------------------------------------------

// searchNoiseFilters are the item_type prefixes the search excludes
// (event/routine noise of the projection).
var searchNoiseFilters = []string{
	"skill-event:%",
	"routine-event:%",
	"routine-run-event:%",
	"hosted-site-event:%",
	"marketplace-suggestion:%",
	"setting-link:%",
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "%", `\%`)
	s = strings.ReplaceAll(s, "_", `\_`)
	return s
}

func (s *SQLStore) SearchMessages(ctx context.Context, query string, agentID *string, offset, limit int) (int, []SearchHit, error) {
	normalized := strings.ToLower(collapseWhitespace(query))
	terms := strings.Fields(normalized)
	if len(terms) == 0 {
		return 0, []SearchHit{}, nil
	}
	// Pre-filter on the longest term (the Rust host's approach); the
	// remaining terms are checked in Go over the collapsed text.
	longest := terms[0]
	for _, term := range terms[1:] {
		if len(term) > len(longest) {
			longest = term
		}
	}
	hasChannels := s.tableExists(ctx, "projection_channel_contexts")
	hasRegistry := s.tableExists(ctx, "projection_agent_threads")
	var b strings.Builder
	b.WriteString(`SELECT m.message_id, m.turn_id, m.author, m.status, m.created_at, m.ordinal,
		m.group_start, m.group_first, m.group_id, m.turn_rank, m.message_json,
		m.thread_id, t.agent_id,
		CASE WHEN at.thread_id IS NULL THEN NULL ELSE COALESCE(at.legacy_task_id, m.thread_id) END AS task_id
		FROM projection_thread_messages m
		JOIN projection_threads t ON t.thread_id = m.thread_id
		LEFT JOIN projection_agent_threads at ON at.thread_id = m.thread_id
		WHERE LOWER(json_extract(m.message_json, '$.text')) LIKE ? ESCAPE '\'`)
	args := []any{"%" + escapeLike(longest) + "%"}
	for _, prefix := range searchNoiseFilters {
		b.WriteString(" AND COALESCE(m.item_type, '') NOT LIKE ?")
		args = append(args, prefix)
	}
	if hasChannels {
		b.WriteString(" AND m.thread_id NOT IN (SELECT thread_id FROM projection_channel_contexts)")
	}
	if hasRegistry {
		b.WriteString(" AND m.thread_id NOT IN (SELECT thread_id FROM projection_agent_threads WHERE archived_at IS NOT NULL)")
	}
	if agentID != nil {
		b.WriteString(" AND t.agent_id = ?")
		args = append(args, *agentID)
	}
	b.WriteString(" ORDER BY m.created_at DESC, m.ordinal DESC, m.message_id DESC")
	rows, err := s.db.Query(ctx, b.String(), args...)
	if err != nil {
		if isNoSuchTable(err) {
			return 0, []SearchHit{}, nil
		}
		return 0, nil, err
	}
	hits := make([]SearchHit, 0)
	for _, row := range rows {
		text := ""
		if raw := rowString(row, "message_json"); raw != "" {
			var parsed struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal([]byte(raw), &parsed)
			text = strings.ToLower(collapseWhitespace(parsed.Text))
		}
		matched := true
		for _, term := range terms {
			if !strings.Contains(text, term) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		message := projectMessageRow(parseMessageRow(row))
		if message == nil {
			continue
		}
		var taskID *string
		if id := rowString(row, "task_id"); id != "" {
			taskID = &id
		}
		hits = append(hits, SearchHit{
			AgentID: rowString(row, "agent_id"),
			Message: *message,
			TaskID:  taskID,
		})
	}
	total := len(hits)
	if offset >= total {
		return total, []SearchHit{}, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return total, hits[offset:end], nil
}

// --- pins ------------------------------------------------------------------

func (s *SQLStore) ListPins(ctx context.Context, agentID string) ([]Pin, error) {
	threadID, err := s.RequireAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if threadID == "" {
		return nil, errNotFound("the agent has no conversation yet")
	}
	rows, err := s.db.Query(ctx,
		`SELECT p.message_id, p.pinned_at, p.pinned_by_kind, p.pinned_by_id,
		        m.author, m.message_json, m.created_at, t.title
		 FROM projection_pinned_thread_messages p
		 LEFT JOIN projection_thread_messages m
		   ON m.message_id = p.message_id AND m.thread_id = p.thread_id
		 LEFT JOIN projection_threads t ON t.thread_id = p.thread_id
		 WHERE p.thread_id = ?
		 ORDER BY p.pinned_at DESC, p.message_id DESC LIMIT 200`, threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return []Pin{}, nil
		}
		return nil, err
	}
	pins := make([]Pin, 0, len(rows))
	for _, row := range rows {
		var text string
		if raw := rowString(row, "message_json"); raw != "" {
			var parsed struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal([]byte(raw), &parsed)
			text = parsed.Text
		}
		if text == "" {
			continue
		}
		author := "agent"
		if rowString(row, "author") == "user" {
			author = "user"
		}
		var pinnedBy any
		if rowString(row, "pinned_by_kind") == "agent" {
			agentIDValue := rowString(row, "pinned_by_id")
			var agentIDPtr *string
			if agentIDValue != "" {
				agentIDPtr = &agentIDValue
			}
			pinnedBy = map[string]any{"kind": "agent", "agentId": agentIDPtr}
		} else {
			pinnedBy = map[string]any{"kind": "person", "sender": nil}
		}
		var threadTitle *string
		if title := rowString(row, "title"); title != "" {
			title = truncateUTF16(title, 120)
			threadTitle = &title
		}
		pins = append(pins, Pin{
			MessageID:     rowString(row, "message_id"),
			TaskID:        nil,
			ThreadTitle:   threadTitle,
			PinnedAt:      rowString(row, "pinned_at"),
			PinnedBy:      pinnedBy,
			Author:        author,
			Sender:        nil,
			SenderAgentID: nil,
			CreatedAt:     rowString(row, "created_at"),
			Text:          truncateUTF16(text, 1000),
		})
	}
	return pins, nil
}

func (s *SQLStore) SetPin(ctx context.Context, agentID, threadID, messageID string, pinned bool) error {
	if threadID == "" {
		return errNotFound("the agent has no conversation yet")
	}
	if pinned {
		rows, err := s.db.Query(ctx,
			`SELECT COUNT(*) AS found FROM projection_thread_messages
			 WHERE message_id = ? AND thread_id = ?`, messageID, threadID)
		if err != nil {
			return err
		}
		if len(rows) == 0 || rowInt(rows[0], "found") == 0 {
			return ErrMessageNotFound
		}
		rows, err = s.db.Query(ctx,
			`SELECT COUNT(*) AS pinned FROM projection_pinned_thread_messages
			 WHERE thread_id = ?`, threadID)
		if err != nil {
			return err
		}
		if len(rows) > 0 && rowInt(rows[0], "pinned") >= 50 {
			return errInvalid("too many pinned messages")
		}
		_, err = s.db.Exec(ctx,
			`INSERT OR REPLACE INTO projection_pinned_thread_messages
			   (thread_id, message_id, pinned_at, pinned_by_kind, pinned_by_id, pinned_by_name)
			 VALUES (?, ?, ?, 'person', NULL, NULL)`,
			threadID, messageID, nowRFC3339())
		return err
	}
	_, err := s.db.Exec(ctx,
		`DELETE FROM projection_pinned_thread_messages
		 WHERE thread_id = ? AND message_id = ?`, threadID, messageID)
	return err
}

// Compile-time check: SQLStore implements Store.
var _ Store = (*SQLStore)(nil)
