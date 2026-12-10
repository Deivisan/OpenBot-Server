package teamapi

import "context"

// ConversationPlanItemType is the item_type of the conversation message
// that carries a turn's task list (Bun CONVERSATION_PLAN_ITEM_TYPE in
// ipc-conversation-plan.ts). The app renders it via projectPlan.
const ConversationPlanItemType = "plan"

// UpsertPlanMessage writes the idempotent `${turnId}:plan` conversation
// message for one todowrite snapshot: author assistant, item_type
// "plan", text = the checklist the app parses (parseConversationPlanText
// fallback when the plan JSON is absent). The todowrite tool updates
// mid-turn, so the same message id is replaced on every call (the
// table's INSERT is not an upsert). Completed status: the app renders
// the list from the text marks; the active-step spinner would need the
// plan JSON, not implemented here yet.
func (s *SQLStore) UpsertPlanMessage(ctx context.Context, threadID, messageID, turnID, text string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, _ = s.db.Exec(ctx,
		"DELETE FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?", threadID, messageID)
	return s.InsertMessageWithAttachments(ctx, threadID, messageID, turnID, "assistant", "completed", ConversationPlanItemType, text, nil)
}
