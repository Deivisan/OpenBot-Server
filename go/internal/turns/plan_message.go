package turns

import (
	"context"
	"strings"
)

// AgentEventsConversationPlanText mirrors conversationPlanText
// (ipc-conversation-plan.ts): one checklist line per step, `[x]` for a
// completed step and `[ ]` otherwise. The app parses this text via
// parseConversationPlanText when the message has no plan JSON, so the
// task list renders from the persisted message alone.
func AgentEventsConversationPlanText(steps []AgentEventsPlanStep) string {
	lines := make([]string, 0, len(steps))
	for _, step := range steps {
		text := strings.TrimSpace(step.Text)
		if text == "" {
			continue
		}
		mark := " "
		if step.Status == "completed" {
			mark = "x"
		}
		lines = append(lines, "- ["+mark+"] "+text)
	}
	return strings.Join(lines, "\n")
}

// persistPlanMessage upserts the `${turnId}:plan` conversation message
// (itemType "plan") on every accepted todowrite, so the app renders the
// task list in the chat (Bun #applyPlan parity). It rides an optional
// store method so the Store interface (and its fakes) stay unchanged;
// a store without it is a no-op (e.g. minimal test doubles).
func (d *Driver) persistPlanMessage(rec *turnRecord, steps []AgentEventsPlanStep) {
	if d == nil || d.store == nil || rec == nil || rec.quiet {
		return
	}
	text := AgentEventsConversationPlanText(steps)
	if text == "" {
		return
	}
	writer, ok := d.store.(interface {
		UpsertPlanMessage(ctx context.Context, threadID, messageID, turnID, text string) error
	})
	if !ok {
		return
	}
	messageID := rec.id + ":plan"
	if err := writer.UpsertPlanMessage(context.Background(), rec.threadID, messageID, rec.id, text); err != nil {
		d.log("turns: upsert plan agent=%s turn=%s: %v", rec.agentID, rec.id, err)
		return
	}
	// No notifySyncMessageAppended here: the sync contract is at most
	// two flushes per turn (user message + answer), and todowrite can
	// update mid-turn many times — notifying per update floods peers
	// with conversation-meta/log flushes and makes the chat reload and
	// jump. The row is served on the next page refresh (turn-completed).
}
