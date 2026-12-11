package turns

import (
	"context"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// planTextEntry is the last persisted plan snapshot for one turn:
// the checklist text (dedupe key) plus the steps (replayed at turn
// finish to flip the row to its terminal completed status).
type planTextEntry struct {
	text  string
	steps []AgentEventsPlanStep
}

// agentEventsPlanSteps converts tracker steps to the teamapi wire
// steps the store stamps as the structured message.plan.
func agentEventsPlanSteps(steps []AgentEventsPlanStep) []teamapi.ConversationPlanStep {
	out := make([]teamapi.ConversationPlanStep, 0, len(steps))
	for _, s := range steps {
		out = append(out, teamapi.ConversationPlanStep{ID: s.ID, Text: s.Text, Status: s.Status})
	}
	return out
}

// completePlanMessage flips the turn's plan row from "streaming" to
// its terminal status at turn finish (Bun #applyPlan parity: the
// row renders live mid-turn as streaming, completed after). Runs
// inside NoteAgentEventsFinalTurnFinished before the dedupe entry
// drops; the completion snapshot the daemon emits right after
// already carries the flipped row, so no extra notify is needed.
func (d *Driver) completePlanMessage(rec *turnRecord, entry planTextEntry, turnStatus string) {
	if d == nil || d.store == nil || rec == nil || rec.quiet {
		return
	}
	writer, ok := d.store.(interface {
		UpsertPlanMessage(ctx context.Context, threadID, messageID, turnID, text string, steps []teamapi.ConversationPlanStep, status string) error
	})
	if !ok {
		return
	}
	status := "completed"
	switch turnStatus {
	case StatusFailed:
		status = "failed"
	case StatusInterrupted:
		status = "interrupted"
	}
	if err := writer.UpsertPlanMessage(context.Background(), rec.threadID, rec.id+":plan", rec.id, entry.text, agentEventsPlanSteps(entry.steps), status); err != nil {
		d.log("turns: complete plan agent=%s turn=%s: %v", rec.agentID, rec.id, err)
	}
}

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
		UpsertPlanMessage(ctx context.Context, threadID, messageID, turnID, text string, steps []teamapi.ConversationPlanStep, status string) error
	})
	if !ok {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	if st.planTexts == nil {
		st.planTexts = map[string]planTextEntry{}
	}
	prev, seen := st.planTexts[rec.id]
	st.mu.Unlock()
	if seen && prev.text == text {
		return
	}
	messageID := rec.id + ":plan"
	// Bun #applyPlan shape: structured plan + status "streaming"
	// while the turn runs (completePlanMessage flips it at finish).
	if err := writer.UpsertPlanMessage(context.Background(), rec.threadID, messageID, rec.id, text, agentEventsPlanSteps(steps), "streaming"); err != nil {
		d.log("turns: upsert plan agent=%s turn=%s: %v", rec.agentID, rec.id, err)
		return
	}
	st.mu.Lock()
	st.planTexts[rec.id] = planTextEntry{text: text, steps: steps}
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
