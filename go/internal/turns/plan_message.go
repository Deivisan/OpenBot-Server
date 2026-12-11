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
//
// Live visibility (device bug 2026-12-11): the app only learns about
// the row through the sync flush, so a successful upsert must
// notifySyncMessageAppended or peers see the plan for the first time
// at turn-completed — every item already checked, all at once.
// Identical re-writes (Rodin emits many pending updates with the same
// todos) are deduped by text, mirroring Bun's conversation-signature
// gate, so the flush fires once per actual checklist change and items
// flip one by one. The in-place upsert keeps the row at a fixed
// position, so the page reload the notify triggers preserves the
// app's scroll anchor instead of jumping to the top.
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
	st := d.agentEventsFinalState()
	st.mu.Lock()
	if st.planTexts == nil {
		st.planTexts = map[string]string{}
	}
	prev, seen := st.planTexts[rec.id]
	st.mu.Unlock()
	if seen && prev == text {
		return
	}
	messageID := rec.id + ":plan"
	if err := writer.UpsertPlanMessage(context.Background(), rec.threadID, messageID, rec.id, text); err != nil {
		d.log("turns: upsert plan agent=%s turn=%s: %v", rec.agentID, rec.id, err)
		return
	}
	st.mu.Lock()
	st.planTexts[rec.id] = text
	hook := st.planInvalidatedHook
	st.mu.Unlock()
	d.notifySyncMessageAppended(rec.agentID)
	// The sync flush alone does not make peers reload the page
	// mid-turn (device-verified 2026-12-11: no conversation-page
	// fetch between user insert and completion). Bun publishes
	// the plan change as a conversation event — the daemon hook
	// emits the runtime-snapshot projection
	// (conversation-invalidated at the new revision, full
	// snapshot for legacy peers) so the app reloads the page and
	// the card flips item by item during the turn.
	if hook != nil {
		hook(rec.agentID, rec.threadID)
	}
}

// AttachPlanInvalidatedHook registers the conversation-emission
// hook fired after a plan upsert+notify (the daemon passes an
// emitConversationOnCompletion-shaped emitter). Nil detaches.
func (d *Driver) AttachPlanInvalidatedHook(hook func(agentID, threadID string)) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.planInvalidatedHook = hook
}
