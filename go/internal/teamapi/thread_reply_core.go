package teamapi

import (
	"context"
	"encoding/json"
)

// InsertMessageWithAttachmentsAndReplyTo is InsertMessageWithAttachments
// with the reply target carried in the persisted message JSON as
// `replyToMessageId` (the key pages.go reads to project references),
// omitted when replyToMessageID is empty so a message without a reply
// target stays byte-identical to InsertMessageWithAttachments. It is
// the store method the agent-thread-replies-v1 driver seam
// (turns.threadReplyCoreStore / threadFilesReplyStore) asserts.
func (s *SQLStore) InsertMessageWithAttachmentsAndReplyTo(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string, attachments []map[string]any, replyToMessageID string) error {
	return s.insertThreadReplyCoreMessage(ctx, threadID, messageID, turnID, author, status, itemType, text, attachments, replyToMessageID)
}

// insertThreadReplyCoreMessage is the shared body behind
// InsertMessageWithAttachmentsAndReplyTo: InsertMessageWithAttachments
// plus the replyToMessageId key when non-empty. Duplicated from
// InsertMessageWithAttachments (sqlstore.go) because that file is
// shared; keep the two bodies in step.
func (s *SQLStore) insertThreadReplyCoreMessage(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string, attachments []map[string]any, replyToMessageID string) error {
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
	if replyToMessageID != "" {
		msg["replyToMessageId"] = replyToMessageID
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
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_thread_messages
		 (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, group_start, group_first, group_id, turn_rank)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		threadID, messageID, turnID, author, status, itemTypeVal, now, ordinal, string(msgJSON),
		now, 1, "turn:"+turnID, turnRank); err != nil {
		return err
	}
	_, _ = s.db.Exec(ctx,
		`UPDATE projection_threads SET last_event_sequence = last_event_sequence + 1 WHERE thread_id = ?`,
		threadID)
	return nil
}
