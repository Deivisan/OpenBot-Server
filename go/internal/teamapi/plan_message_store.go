package teamapi

import (
	"context"
	"encoding/json"
)

// ConversationPlanItemType is the item_type of the conversation message
// that carries a turn's task list (Bun CONVERSATION_PLAN_ITEM_TYPE in
// ipc-conversation-plan.ts). The app renders it via projectPlan.
const ConversationPlanItemType = "plan"

// UpsertPlanMessage writes the idempotent `${turnId}:plan` conversation
// message for one todowrite snapshot: author assistant, item_type
// "plan", text = the checklist the app parses (parseConversationPlanText
// fallback when the plan JSON is absent).
//
// The FIRST write inserts the row; later writes UPDATE it in place,
// preserving created_at/ordinal/grouping and bumping the thread
// revision. The previous DELETE+INSERT moved the row to the tail on
// every todowrite update, so when the app finally reloaded the page
// at turn-completed the list gained a brand-new row mid-conversation
// and its scroll anchor was lost (chat jumps to the top on the final
// message — device bug 2026-12-11). In-place update matches the Bun
// snapshot model, where the plan message is mutated at a fixed
// position and republished.
func (s *SQLStore) UpsertPlanMessage(ctx context.Context, threadID, messageID, turnID, text string) error {
	if s == nil || s.db == nil {
		return nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT created_at, last_event_sequence FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?",
		threadID, messageID)
	if err == nil && len(rows) > 0 {
		createdAt := rowString(rows[0], "created_at")
		existingSeq := rowInt(rows[0], "last_event_sequence")
		msgJSON, merr := json.Marshal(map[string]any{
			"id": messageID, "turnId": turnID, "author": "assistant", "text": text,
			"createdAt": createdAt, "status": "completed", "itemType": ConversationPlanItemType,
			"reactions": []any{}, "reaction": nil,
		})
		if merr != nil {
			return merr
		}
		// The thread revision must strictly increase on every write
		// or the app's revision guard discards the refreshed page
		// (the fixture has no projection_threads row, so
		// nextThreadEventSequence alone can repeat a value).
		seq := s.nextThreadEventSequence(ctx, threadID)
		if seq <= existingSeq {
			seq = existingSeq + 1
		}
		if _, err := s.db.Exec(ctx,
			"UPDATE projection_thread_messages SET status = 'completed', message_json = ?, last_event_sequence = ? WHERE thread_id = ? AND message_id = ?",
			string(msgJSON), seq, threadID, messageID); err != nil {
			return err
		}
		s.stampThreadEventSequence(ctx, threadID, seq)
		return nil
	}
	return s.InsertMessageWithAttachments(ctx, threadID, messageID, turnID, "assistant", "completed", ConversationPlanItemType, text, nil)
}
