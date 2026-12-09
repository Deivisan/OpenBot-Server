package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
)

// Conversation extensions store seams (message-delete-v1,
// conversation-unread-from-v1): the SQL methods the new routes need,
// added here as methods on the existing stores so the shared store
// files stay untouched. SQLStore gains DeleteConversationMessage,
// MessageDeliveryActive and MarkConversationUnreadFrom;
// ChannelStore gains Message, MessageBusy and DeleteMessage.
//
// Deletion semantics mirror the Bun host (fork pin e65d5921e7):
//   - agent/task messages are hard-deleted from
//     projection_thread_messages (Bun persistConversationChanges with
//     deletedMessageIds + the conversation.message-deleted event; the
//     Go host bumps last_event_sequence the same way its inserts do —
//     there is no orchestration-event log to append to), and the pin
//     row goes with them (Bun #messagePins.messagesDeleted).
//   - channel messages are tombstoned, not removed
//     (deletedChannelMessage in channel-store.ts): deleted:true, empty
//     text, status completed, every other entry field preserved, and
//     the channel revision increments by one. The Go channel page and
//     unread queries already hide tombstones (shownMessageSQL).

// DeleteConversationMessage hard-deletes one message row (and its pin)
// from a thread, bumping the thread revision. An unknown message is
// ErrMessageNotFound.
func (s *SQLStore) DeleteConversationMessage(ctx context.Context, threadID, messageID string) error {
	// Probe before the transaction (single-connection pool precedent).
	hasPins := s.tableExists(ctx, "projection_pinned_thread_messages")
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if hasPins {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM projection_pinned_thread_messages WHERE thread_id = ? AND message_id = ?",
			threadID, messageID); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx,
		"DELETE FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?",
		threadID, messageID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrMessageNotFound
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_threads SET last_event_sequence = last_event_sequence + 1, updated_at = ? WHERE thread_id = ?",
		nowRFC3339Millis(), threadID); err != nil {
		return err
	}
	return tx.Commit()
}

// MessageDeliveryActive reports whether the queue mirror holds a
// queued/starting/running delivery for the message in the thread
// (Bun MailboxStore.getDelivery(message.id) busy check). A database
// without the queue mirror reads as no active delivery.
func (s *SQLStore) MessageDeliveryActive(ctx context.Context, threadID, messageID string) (bool, error) {
	if !s.tableExists(ctx, "projection_queue_deliveries") {
		return false, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT 1 AS found FROM projection_queue_deliveries
		 WHERE thread_id = ? AND message_id = ?
		   AND status IN ('queued', 'starting', 'running') LIMIT 1`,
		threadID, messageID)
	if err != nil {
		if isNoSuchTable(err) {
			return false, nil
		}
		return false, err
	}
	return len(rows) > 0, nil
}

// MarkConversationUnreadFrom moves the member's read cursor to just
// before fromMessageID (Bun markUnreadForThread): the stored
// throughMessageId becomes the predecessor of the from message in the
// thread order (over every row, like the Bun ORDERED_THREAD_MESSAGES
// CTE), or null when the from message is first. It returns the
// resulting {unreadCount, firstUnreadMessageId, throughMessageId}
// over the Go read-visible filter (the same filter ReadState counts
// with). An unknown from message is ErrReadBoundaryUnavailable.
func (s *SQLStore) MarkConversationUnreadFrom(ctx context.Context, threadID, memberID, fromMessageID string) (ConversationUnreadFrom, error) {
	zero := ConversationUnreadFrom{}
	fromRow, err := s.MessageRow(ctx, threadID, fromMessageID)
	if err != nil {
		return zero, err
	}
	if fromRow == nil {
		return zero, ErrReadBoundaryUnavailable
	}
	if memberID == "" {
		memberID, err = s.memberForThread(ctx, threadID)
		if err != nil {
			return zero, err
		}
	}
	// The predecessor in the full thread order (no visibility filter),
	// mirroring #messageBefore over ORDERED_THREAD_MESSAGES.
	fromKey := fromRow.OrderKey()
	predRows, err := s.db.Query(ctx,
		"SELECT message_id FROM projection_thread_messages WHERE thread_id = ? AND ("+pageOrderKey+") < (?, ?, ?, ?, ?, ?, ?) ORDER BY "+pageOrderKeyDesc+" LIMIT 1",
		threadID, fromKey.GroupStart, fromKey.GroupFirst, fromKey.GroupID, fromKey.TurnRank, fromKey.CreatedAt, fromKey.Ordinal, fromKey.MessageID)
	if err != nil {
		if isNoSuchTable(err) {
			return zero, ErrReadBoundaryUnavailable
		}
		return zero, err
	}
	var through *string
	var throughVal any
	if len(predRows) > 0 {
		if id := rowString(predRows[0], "message_id"); id != "" {
			through = &id
			throughVal = id
		}
	}
	now := nowRFC3339Millis()
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_thread_reads (thread_id, member_id, through_message_id, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(thread_id, member_id) DO UPDATE SET
		   through_message_id = excluded.through_message_id, updated_at = excluded.updated_at`,
		threadID, memberID, throughVal, now); err != nil {
		return zero, fmt.Errorf("store: mark unread from: %w", err)
	}
	// Count and first unread after the new cursor, over the same
	// read-visible filter readStateForThread uses.
	countQuery := "SELECT COUNT(*) AS n FROM projection_thread_messages WHERE thread_id = ? AND " + readVisibleFilter
	firstQuery := "SELECT message_id FROM projection_thread_messages WHERE thread_id = ? AND " + readVisibleFilter
	args := []any{threadID}
	if through != nil {
		tuple := " AND (" + pageOrderKey + ") > (?, ?, ?, ?, ?, ?, ?)"
		countQuery += tuple
		firstQuery += tuple
		predRow, err := s.MessageRow(ctx, threadID, *through)
		if err != nil {
			return zero, err
		}
		if predRow == nil {
			return zero, ErrReadBoundaryUnavailable
		}
		key := predRow.OrderKey()
		args = append(args, key.GroupStart, key.GroupFirst, key.GroupID, key.TurnRank, key.CreatedAt, key.Ordinal, key.MessageID)
	}
	countRows, err := s.db.Query(ctx, countQuery, args...)
	if err != nil {
		if isNoSuchTable(err) {
			return zero, ErrReadBoundaryUnavailable
		}
		return zero, err
	}
	unread := 0
	if len(countRows) > 0 {
		unread = int(rowInt(countRows[0], "n"))
	}
	var firstUnread *string
	firstRows, err := s.db.Query(ctx, firstQuery+" ORDER BY "+pageOrderKey+" ASC LIMIT 1", args...)
	if err != nil {
		if isNoSuchTable(err) {
			return zero, ErrReadBoundaryUnavailable
		}
		return zero, err
	}
	if len(firstRows) > 0 {
		if id := rowString(firstRows[0], "message_id"); id != "" {
			firstUnread = &id
		}
	}
	return ConversationUnreadFrom{
		UnreadCount:          unread,
		FirstUnreadMessageID: firstUnread,
		ThroughMessageID:     through,
	}, nil
}

// --- channel messages -------------------------------------------------------
//
// ChannelMessageEntry is the slice of a stored channel message the
// message-delete route needs (Bun ChannelService.deleteMessage over
// ChannelStore.message): identity, sequence, author, task link and
// status.
type ChannelMessageEntry struct {
	ID         string
	ChannelID  string
	Sequence   int64
	AuthorKind string
	AuthorID   string
	TaskID     *string
	Status     string
	CreatedAt  string
}

// channelMessageProbe is the stored channel message JSON union the
// delete route reads (the Bun ChannelMessage wire value).
type channelMessageProbe struct {
	ID        string `json:"id"`
	ChannelID string `json:"channelId"`
	Sequence  int64  `json:"sequence"`
	Author    struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"author"`
	TaskID  *string `json:"taskId"`
	Message struct {
		ID        string `json:"id"`
		Text      string `json:"text"`
		CreatedAt string `json:"createdAt"`
		Status    string `json:"status"`
	} `json:"message"`
	Deleted bool `json:"deleted"`
}

// Message returns one shown (not tombstoned) channel message, or
// (nil, nil) when the channel or message is unknown or already
// deleted (Bun ChannelStore.message over SHOWN_MESSAGE_SQL).
func (s *ChannelStore) Message(ctx context.Context, channelID, messageID string) (*ChannelMessageEntry, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT message_json FROM projection_channel_messages WHERE channel_id = ? AND message_id = ? AND "+shownMessageSQL+" LIMIT 1",
		channelID, messageID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var probe channelMessageProbe
	if err := json.Unmarshal([]byte(rowString(rows[0], "message_json")), &probe); err != nil {
		return nil, nil
	}
	return &ChannelMessageEntry{
		ID:         probe.ID,
		ChannelID:  probe.ChannelID,
		Sequence:   probe.Sequence,
		AuthorKind: probe.Author.Kind,
		AuthorID:   probe.Author.ID,
		TaskID:     probe.TaskID,
		Status:     probe.Message.Status,
		CreatedAt:  probe.Message.CreatedAt,
	}, nil
}

// MessageBusy reports whether the channel message cannot be deleted
// yet (Bun ChannelService.deleteMessage): the message is streaming,
// or a non-terminal task (state other than completed/cancelled)
// references it as its task, its request message, or one of its
// source messages.
func (s *ChannelStore) MessageBusy(ctx context.Context, channelID string, entry *ChannelMessageEntry) (bool, error) {
	if entry == nil {
		return false, nil
	}
	if entry.Status == "streaming" {
		return true, nil
	}
	if err := s.EnsureSchema(ctx); err != nil {
		return false, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT task_json FROM projection_channel_tasks WHERE channel_id = ?", channelID)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		var task struct {
			ID               string   `json:"id"`
			State            string   `json:"state"`
			RequestMessageID string   `json:"requestMessageId"`
			SourceMessageIDs []string `json:"sourceMessageIds"`
		}
		if err := json.Unmarshal([]byte(rowString(row, "task_json")), &task); err != nil {
			continue
		}
		if task.State == "completed" || task.State == "cancelled" {
			continue
		}
		if entry.TaskID != nil && task.ID == *entry.TaskID {
			return true, nil
		}
		if task.RequestMessageID != "" && task.RequestMessageID == entry.ID {
			return true, nil
		}
		for _, id := range task.SourceMessageIDs {
			if id == entry.ID {
				return true, nil
			}
		}
	}
	return false, nil
}

// DeleteMessage tombstones one channel message and bumps the channel
// revision, returning the updated channel (Bun
// ChannelStore.deleteMessage over deletedChannelMessage). The row
// stays in place with deleted:true and an empty completed message;
// every other entry field is preserved verbatim. An unknown channel
// is ErrChannelNotFound; an unknown or already-deleted message is
// ErrMessageNotFound.
func (s *ChannelStore) DeleteMessage(ctx context.Context, channelID, messageID string) (*Channel, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	channel, found, err := s.Get(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrChannelNotFound
	}
	rows, err := s.db.Query(ctx,
		"SELECT message_json FROM projection_channel_messages WHERE channel_id = ? AND message_id = ? AND "+shownMessageSQL+" LIMIT 1",
		channelID, messageID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrMessageNotFound
	}
	tombstone, err := channelMessageTombstone(rowString(rows[0], "message_json"))
	if err != nil {
		return nil, err
	}
	channel.Revision++
	encoded, err := json.Marshal(channel)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_channel_messages SET message_json = ? WHERE channel_id = ? AND message_id = ?",
		string(tombstone), channelID, messageID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_channels SET channel_json = ? WHERE channel_id = ?",
		string(encoded), channelID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return channel, nil
}

// channelMessageTombstone renders the deleted form of one stored
// channel message JSON (Bun deletedChannelMessage): the entry fields
// preserved verbatim, deleted:true, and the message reduced to
// {id, author, text:"", createdAt, status:"completed"}.
func channelMessageTombstone(raw string) ([]byte, error) {
	var entry map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		return nil, err
	}
	var message map[string]json.RawMessage
	if encoded, ok := entry["message"]; ok {
		_ = json.Unmarshal(encoded, &message)
	}
	if message == nil {
		message = map[string]json.RawMessage{}
	}
	message["text"] = json.RawMessage(`""`)
	message["status"] = json.RawMessage(`"completed"`)
	if _, ok := message["author"]; !ok {
		message["author"] = json.RawMessage(`""`)
	}
	encodedMessage, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	entry["message"] = encodedMessage
	entry["deleted"] = json.RawMessage("true")
	return json.Marshal(entry)
}
