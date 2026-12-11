package turns

import (
	"context"
	"slices"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// planTextEntry is the last persisted plan snapshot for one turn:
// the checklist text and structured steps, replayed at turn finish.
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
// row renders live mid-turn as streaming, completed after).
func (d *Driver) completePlanMessage(rec *turnRecord, entry planTextEntry, turnStatus string) bool {
	if d == nil || d.store == nil || rec == nil || rec.quiet {
		return false
	}
	writer, ok := d.store.(interface {
		UpsertPlanMessage(ctx context.Context, threadID, messageID, turnID, text string, steps []teamapi.ConversationPlanStep, status string) error
	})
	if !ok {
		return false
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
		return false
	}
	return true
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
// Compare structured steps too: pending and inProgress render to the
// same checklist text, but the app highlights the active step.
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
	if seen && prev.text == text && slices.Equal(prev.steps, steps) {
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
	st.planTexts[rec.id] = planTextEntry{text: text, steps: slices.Clone(steps)}
	hook := st.planChangedHook
	st.mu.Unlock()
	if hook != nil {
		hook(rec.agentID, rec.threadID)
	} else {
		d.notifySyncMessageAppended(rec.agentID)
	}
}

// AttachPlanChangedHook registers the publisher for a persisted plan
// change. With no publisher, the standard message sync hook is used.
func (d *Driver) AttachPlanChangedHook(hook func(agentID, threadID string)) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.planChangedHook = hook
}
