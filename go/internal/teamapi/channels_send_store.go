package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
)

// Channel send/task persistence (inventory §6 channels, §10 item 4):
// the task executor behind the `send` command that channels.go
// deferred as an honest 400. This file adds the store rows the
// producer in channels_send.go mints — channel tasks, channel
// messages and per-(channel, agent) thread contexts — over the same
// projection tables channels_store.go reads (Bun migration 0018),
// plus the producer's own operation receipts. Methods live here, not
// in channels_store.go, so the send lane stays in new files only.
//
// Scope honesty: the Bun ChannelStore commits every change as an
// orchestration event with a receipt in
// orchestration_command_receipts; the Go channels store already
// bypasses that event log with direct projection writes (see
// channels_store.go), and this file follows that pattern. Operation
// dedupe therefore uses the producer-owned channel_send_receipts
// table instead: a replayed operationId from the Go host is a no-op,
// a Bun-written receipt is not seen here (documented divergence).

// ErrChannelTaskNotFound is an unknown channel task id. It is the
// teamapi ErrTaskNotFound value (404 `not_found`) so handlers pass it
// straight through, like the agent-task routes.
var ErrChannelTaskNotFound = ErrTaskNotFound

// ChannelTask is one stored channel task (the Bun `ChannelTask`
// projection, ipc-chat-channels.ts). The wire decoder requires every
// field present: the nullable fields marshal explicit nulls and the
// list fields are always [] rather than null.
type ChannelTask struct {
	ID                 string   `json:"id"`
	ChannelID          string   `json:"channelId"`
	ParentTaskID       *string  `json:"parentTaskId"`
	RootTaskID         string   `json:"rootTaskId"`
	OwnerAgentID       *string  `json:"ownerAgentId"`
	RequestMessageID   string   `json:"requestMessageId"`
	Instruction        string   `json:"instruction"`
	AttachmentDraftIDs []string `json:"attachmentDraftIds"`
	ExpectedResult     string   `json:"expectedResult"`
	SourceMessageIDs   []string `json:"sourceMessageIds"`
	Dependencies       []string `json:"dependencies"`
	Resources          []string `json:"resources"`
	State              string   `json:"state"`
	Revision           int64    `json:"revision"`
	AssignmentCount    int64    `json:"assignmentCount"`
	Error              *string  `json:"error"`
}

// ChannelTask states (the contract ChannelTaskState union).
const (
	ChannelTaskQueued    = "queued"
	ChannelTaskRunning   = "running"
	ChannelTaskWaiting   = "waiting"
	ChannelTaskPaused    = "paused"
	ChannelTaskCompleted = "completed"
	ChannelTaskFailed    = "failed"
	ChannelTaskCancelled = "cancelled"
)

// channelTaskTerminal mirrors Bun terminal(): completed or cancelled.
func channelTaskTerminal(task ChannelTask) bool {
	return task.State == ChannelTaskCompleted || task.State == ChannelTaskCancelled
}

// ChannelMessageAuthor is a channel message author
// (`{kind, id, name}`; kind is member, agent or coordinator).
type ChannelMessageAuthor struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ChannelConversationMessage is the inner conversation message of a
// channel message (the Bun ConversationMessage projection). Only the
// fields this host mints are modeled; unknown stored keys are not
// preserved here because this host is the writer of every row it
// reads back through GetChannelMessage.
type ChannelConversationMessage struct {
	ID               string            `json:"id"`
	Text             string            `json:"text"`
	Author           string            `json:"author"`
	CreatedAt        string            `json:"createdAt"`
	Status           string            `json:"status"`
	ItemType         string            `json:"itemType,omitempty"`
	Source           string            `json:"source,omitempty"`
	ReplyToMessageID *string           `json:"replyToMessageId,omitempty"`
	Attachments      []json.RawMessage `json:"attachments,omitempty"`
}

// ChannelMessageRecord is one stored channel message (the Bun
// `ChannelMessage` projection).
type ChannelMessageRecord struct {
	ID         string                     `json:"id"`
	ChannelID  string                     `json:"channelId"`
	Sequence   int64                      `json:"sequence"`
	Author     ChannelMessageAuthor       `json:"author"`
	TaskID     *string                    `json:"taskId"`
	Superseded bool                       `json:"superseded"`
	Message    ChannelConversationMessage `json:"message"`
}

// decodeStoredChannelTask parses one task_json value.
func decodeStoredChannelTask(raw string) (ChannelTask, error) {
	var task ChannelTask
	if err := json.Unmarshal([]byte(raw), &task); err != nil {
		return ChannelTask{}, err
	}
	if task.AttachmentDraftIDs == nil {
		task.AttachmentDraftIDs = []string{}
	}
	if task.SourceMessageIDs == nil {
		task.SourceMessageIDs = []string{}
	}
	if task.Dependencies == nil {
		task.Dependencies = []string{}
	}
	if task.Resources == nil {
		task.Resources = []string{}
	}
	return task, nil
}

// GetChannelTask returns one task of the channel, or (nil, false, nil)
// when unknown. Tasks are scoped to their channel: an id that lives
// in another channel reads as unknown here.
func (s *ChannelStore) GetChannelTask(ctx context.Context, channelID, taskID string) (*ChannelTask, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT task_json FROM projection_channel_tasks WHERE channel_id = ? AND task_id = ? LIMIT 1",
		channelID, taskID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	task, err := decodeStoredChannelTask(rowString(rows[0], "task_json"))
	if err != nil {
		return nil, false, err
	}
	return &task, true, nil
}

// ListChannelTasks returns every task of the channel in insertion
// order (the order the read page serves them).
func (s *ChannelStore) ListChannelTasks(ctx context.Context, channelID string) ([]ChannelTask, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT task_json FROM projection_channel_tasks WHERE channel_id = ? ORDER BY rowid", channelID)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelTask, 0, len(rows))
	for _, row := range rows {
		task, err := decodeStoredChannelTask(rowString(row, "task_json"))
		if err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	return out, nil
}

// UpdateChannelTasks upserts tasks by id (the Bun store.update task
// writes). Callers hold the producer's per-channel lane, so a
// read-modify-write of one task cannot interleave with another
// command on the same channel.
func (s *ChannelStore) UpdateChannelTasks(ctx context.Context, channelID string, tasks []ChannelTask) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	for i := range tasks {
		tasks[i].ChannelID = channelID
		if tasks[i].AttachmentDraftIDs == nil {
			tasks[i].AttachmentDraftIDs = []string{}
		}
		if tasks[i].SourceMessageIDs == nil {
			tasks[i].SourceMessageIDs = []string{}
		}
		if tasks[i].Dependencies == nil {
			tasks[i].Dependencies = []string{}
		}
		if tasks[i].Resources == nil {
			tasks[i].Resources = []string{}
		}
		encoded, err := json.Marshal(tasks[i])
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(ctx,
			`INSERT INTO projection_channel_tasks (task_id, channel_id, task_json) VALUES (?, ?, ?)
			 ON CONFLICT(task_id) DO UPDATE SET channel_id = excluded.channel_id, task_json = excluded.task_json`,
			tasks[i].ID, channelID, string(encoded)); err != nil {
			return fmt.Errorf("channels: update task %s: %w", tasks[i].ID, err)
		}
	}
	return nil
}

// AppendChannelMessage assigns the next channel sequence (max + 1,
// the Bun store.update rule for appended messages) and inserts the
// row. It returns the stored record with its sequence filled in.
func (s *ChannelStore) AppendChannelMessage(ctx context.Context, record ChannelMessageRecord) (ChannelMessageRecord, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return ChannelMessageRecord{}, err
	}
	sequence, err := s.storedSequence(ctx, record.ChannelID)
	if err != nil {
		return ChannelMessageRecord{}, err
	}
	record.Sequence = sequence + 1
	encoded, err := json.Marshal(record)
	if err != nil {
		return ChannelMessageRecord{}, err
	}
	if _, err := s.db.Exec(ctx,
		"INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES (?, ?, ?, ?)",
		record.ChannelID, record.ID, record.Sequence, string(encoded)); err != nil {
		return ChannelMessageRecord{}, fmt.Errorf("channels: append message %s: %w", record.ID, err)
	}
	return record, nil
}

// GetChannelMessage returns one stored message by id, or
// (nil, false, nil) when unknown.
func (s *ChannelStore) GetChannelMessage(ctx context.Context, channelID, messageID string) (*ChannelMessageRecord, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT message_json FROM projection_channel_messages WHERE channel_id = ? AND message_id = ? LIMIT 1",
		channelID, messageID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	var record ChannelMessageRecord
	if err := json.Unmarshal([]byte(rowString(rows[0], "message_json")), &record); err != nil {
		return nil, false, err
	}
	return &record, true, nil
}

// channelThreadTableDDL mirrors the Bun projection_threads columns
// (migration schema, thread_id first). CREATE TABLE IF NOT EXISTS
// follows the channels_store.go pattern for shared Bun/Go databases:
// on a Bun-written database the real table already exists and this
// is a no-op; on a fresh Go-only database it lets the channel
// context FK resolve.
const channelThreadTableDDL = `CREATE TABLE IF NOT EXISTS projection_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT,
	active_turn_id TEXT, created_at TEXT, updated_at TEXT,
	last_event_sequence INTEGER
)`

// EnsureChannelContext returns the member agent's thread for the
// channel (Bun ChannelStore.context): the stored context thread when
// one exists, otherwise a fresh `openbot-thread-<uuid>` thread row
// titled with the channel name plus its context row. Callers hold
// the producer's per-channel lane.
func (s *ChannelStore) EnsureChannelContext(ctx context.Context, channelID, agentID, channelName string) (string, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return "", err
	}
	if _, err := s.db.Exec(ctx, channelThreadTableDDL); err != nil {
		return "", fmt.Errorf("channels: ensure thread table: %w", err)
	}
	threadID, found, err := s.ChannelContextThread(ctx, channelID, agentID)
	if err != nil || found {
		return threadID, err
	}
	threadID = "openbot-thread-" + newUUID()
	now := nowRFC3339Millis()
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_threads
		   (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, NULL, ?, ?, 0)`,
		threadID, agentID, channelName, now, now); err != nil {
		return "", fmt.Errorf("channels: insert channel thread: %w", err)
	}
	if _, err := s.db.Exec(ctx,
		"INSERT INTO projection_channel_contexts (channel_id, agent_id, thread_id) VALUES (?, ?, ?)",
		channelID, agentID, threadID); err != nil {
		// A racing ensure may have won the primary key; the winning
		// thread is the answer instead of an error.
		if existing, ok, rerr := s.ChannelContextThread(ctx, channelID, agentID); rerr == nil && ok {
			return existing, nil
		}
		return "", fmt.Errorf("channels: insert channel context: %w", err)
	}
	return threadID, nil
}

// ChannelContextThread returns the stored context thread for one
// (channel, agent) pair, or ("", false, nil) when none exists yet.
func (s *ChannelStore) ChannelContextThread(ctx context.Context, channelID, agentID string) (string, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return "", false, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT thread_id FROM projection_channel_contexts WHERE channel_id = ? AND agent_id = ? LIMIT 1",
		channelID, agentID)
	if err != nil {
		return "", false, err
	}
	if len(rows) == 0 {
		return "", false, nil
	}
	return rowString(rows[0], "thread_id"), true, nil
}

// BumpChannelRevision increments the stored channel revision by one
// and returns the channel (Bun store.update commit semantics: every
// committed change bumps the revision the channels-changed event
// carries). Unknown channels answer ErrChannelNotFound.
func (s *ChannelStore) BumpChannelRevision(ctx context.Context, channelID string) (*Channel, error) {
	channel, found, err := s.Get(ctx, channelID)
	if err != nil || !found {
		return nil, errOrChannelNotFound(found, err)
	}
	channel.Revision++
	encoded, err := json.Marshal(channel)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_channels SET channel_json = ? WHERE channel_id = ?",
		string(encoded), channelID); err != nil {
		return nil, err
	}
	return channel, nil
}

// channelSendReceiptsDDL is the producer-owned operation receipt
// table (see the file header for why it is not Bun's
// orchestration_command_receipts).
const channelSendReceiptsDDL = `CREATE TABLE IF NOT EXISTS channel_send_receipts (
	command_id TEXT PRIMARY KEY, channel_id TEXT NOT NULL, created_at TEXT NOT NULL
)`

// channelSendReceiptSeen reports whether a send-lane operation was
// already committed under this receipt key. The table is created on
// first use, the channels_store.go pattern.
func (s *ChannelStore) channelSendReceiptSeen(ctx context.Context, commandID string) (bool, error) {
	if _, err := s.db.Exec(ctx, channelSendReceiptsDDL); err != nil {
		return false, fmt.Errorf("channels: ensure receipts: %w", err)
	}
	rows, err := s.db.Query(ctx,
		"SELECT 1 AS seen FROM channel_send_receipts WHERE command_id = ? LIMIT 1", commandID)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// saveChannelSendReceipt records a committed operation. It runs
// under the per-channel lane, so the seen-check plus save sequence
// cannot race a replay of the same operation on this host.
func (s *ChannelStore) saveChannelSendReceipt(ctx context.Context, commandID, channelID string) error {
	if _, err := s.db.Exec(ctx, channelSendReceiptsDDL); err != nil {
		return fmt.Errorf("channels: ensure receipts: %w", err)
	}
	if _, err := s.db.Exec(ctx,
		"INSERT OR IGNORE INTO channel_send_receipts (command_id, channel_id, created_at) VALUES (?, ?, ?)",
		commandID, channelID, nowRFC3339Millis()); err != nil {
		return fmt.Errorf("channels: save receipt: %w", err)
	}
	return nil
}
