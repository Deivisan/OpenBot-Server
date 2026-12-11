package teamapi

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
)

// ConversationPlanItemType is the item_type of the conversation message
// that carries a turn's task list (Bun CONVERSATION_PLAN_ITEM_TYPE in
// ipc-conversation-plan.ts). The app renders it via projectPlan.
const ConversationPlanItemType = "plan"

// planTextLimit mirrors INPUT_LIMITS.promptQuestion (2000): the bound
// on plan step text, activeText and explanation (UTF-16 units).
const planTextLimit = 2000

// clampPlanText mirrors Bun's clampText: collapse whitespace, trim,
// cut to 2000 UTF-16 units.
func clampPlanText(s string) string {
	return truncateUTF16(strings.Join(strings.Fields(s), " "), planTextLimit)
}

// clampPlanSteps mirrors Bun's clampConversationPlan step loop: cap
// 100, skip empty texts, clamp statuses, validate/repair ids
// (duplicate or non-identifier ids become step-<n>), drop empty
// activeTexts. Without this an over-limit or duplicate-id plan fails
// isConversationPlan and drops the WHOLE message client-side.
func clampPlanSteps(steps []ConversationPlanStep) []ConversationPlanStep {
	out := make([]ConversationPlanStep, 0, len(steps))
	seen := map[string]bool{}
	for _, s := range steps {
		if len(out) >= 100 {
			break
		}
		text := clampPlanText(s.Text)
		if text == "" {
			continue
		}
		status := s.Status
		switch status {
		case "completed", "inProgress", "pending":
		default:
			status = "pending"
		}
		id := clampPlanText(s.ID)
		if id == "" {
			id = strconv.Itoa(len(out))
		}
		if !validIdentifier(id) || seen[id] {
			id = "step-" + strconv.Itoa(len(out))
		}
		seen[id] = true
		step := ConversationPlanStep{ID: id, Text: text, Status: status}
		if active := clampPlanText(s.ActiveText); active != "" {
			step.ActiveText = active
		}
		out = append(out, step)
	}
	return out
}

// planFromMessageJSON extracts+clamps the structured plan stamped on
// a plan row (the Bun message.plan shape). Returns nil when
// absent/unusable (the app then falls back to parsing the checklist
// text).
func planFromMessageJSON(messageJSON string) *ConversationPlan {
	var parsed struct {
		Plan *struct {
			Explanation *string `json:"explanation"`
			Steps       []struct {
				ID         string `json:"id"`
				Text       string `json:"text"`
				ActiveText string `json:"activeText"`
				Status     string `json:"status"`
			} `json:"steps"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(messageJSON), &parsed); err != nil || parsed.Plan == nil {
		return nil
	}
	raw := make([]ConversationPlanStep, 0, len(parsed.Plan.Steps))
	for _, s := range parsed.Plan.Steps {
		raw = append(raw, ConversationPlanStep{ID: s.ID, Text: s.Text, ActiveText: s.ActiveText, Status: s.Status})
	}
	steps := clampPlanSteps(raw)
	if len(steps) == 0 {
		return nil
	}
	var explanation *string
	if parsed.Plan.Explanation != nil {
		if clamped := clampPlanText(*parsed.Plan.Explanation); clamped != "" {
			explanation = &clamped
		}
	}
	return &ConversationPlan{Explanation: explanation, Steps: steps}
}

// UpsertPlanMessage writes the idempotent `${turnId}:plan` conversation
// message for one todowrite snapshot: author assistant, item_type
// "plan", text = the checklist the app parses (parseConversationPlanText
// fallback when the plan JSON is absent), plus the structured plan
// and the row status the Bun #applyPlan stamps (streaming while the
// turn runs, completed at turn finish).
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
func (s *SQLStore) UpsertPlanMessage(ctx context.Context, threadID, messageID, turnID, text string, steps []ConversationPlanStep, status string) error {
	if s == nil || s.db == nil {
		return nil
	}
	if status != "streaming" && status != "interrupted" && status != "failed" {
		status = "completed"
	}
	planJSON := planStepsJSON(steps)
	rows, err := s.db.Query(ctx,
		"SELECT created_at, last_event_sequence FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?",
		threadID, messageID)
	if err == nil && len(rows) > 0 {
		createdAt := rowString(rows[0], "created_at")
		existingSeq := rowInt(rows[0], "last_event_sequence")
		msg := map[string]any{
			"id": messageID, "turnId": turnID, "author": "assistant", "text": text,
			"createdAt": createdAt, "status": status, "itemType": ConversationPlanItemType,
			"reactions": []any{}, "reaction": nil,
		}
		if planJSON != nil {
			msg["plan"] = planJSON
		}
		msgJSON, merr := json.Marshal(msg)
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
			"UPDATE projection_thread_messages SET status = ?, message_json = ?, last_event_sequence = ? WHERE thread_id = ? AND message_id = ?",
			status, string(msgJSON), seq, threadID, messageID); err != nil {
			return err
		}
		s.stampThreadEventSequence(ctx, threadID, seq)
		return nil
	}
	if err := s.InsertMessageWithAttachments(ctx, threadID, messageID, turnID, "assistant", status, ConversationPlanItemType, text, nil); err != nil {
		return err
	}
	if planJSON == nil {
		return nil
	}
	// InsertMessageWithAttachments has no plan key; stamp the
	// structured plan onto the fresh row's JSON in place (position
	// and revision already assigned by the insert).
	var current struct {
		CreatedAt string `json:"createdAt"`
	}
	rows, err = s.db.Query(ctx,
		"SELECT message_json FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?",
		threadID, messageID)
	if err != nil || len(rows) == 0 {
		return err
	}
	_ = json.Unmarshal([]byte(rowString(rows[0], "message_json")), &current)
	msg := map[string]any{
		"id": messageID, "turnId": turnID, "author": "assistant", "text": text,
		"createdAt": current.CreatedAt, "status": status, "itemType": ConversationPlanItemType,
		"reactions": []any{}, "reaction": nil, "plan": planJSON,
	}
	msgJSON, merr := json.Marshal(msg)
	if merr != nil {
		return merr
	}
	_, err = s.db.Exec(ctx,
		"UPDATE projection_thread_messages SET message_json = ? WHERE thread_id = ? AND message_id = ?",
		string(msgJSON), threadID, messageID)
	return err
}

// planStepsJSON renders the structured plan value for message_json
// (nil when there are no steps — the app then parses the text). Steps
// go through clampPlanSteps so stored rows always satisfy
// isConversationPlan (see planFromMessageJSON).
func planStepsJSON(steps []ConversationPlanStep) any {
	clean := clampPlanSteps(steps)
	if len(clean) == 0 {
		return nil
	}
	return map[string]any{"explanation": nil, "steps": clean}
}
