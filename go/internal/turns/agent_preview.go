package turns

import (
	"context"
	"encoding/json"
	"strings"
)

// AttachAgentChangedHook registers the publisher for a sidebar-preview
// change on the agent's main chat (the daemon passes its
// emitAgentsChanged). It runs once per turn whose answer replaced the
// preview, after the turn's assistant row is persisted.
func (d *Driver) AttachAgentChangedHook(hook func()) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.agentChangedHook = hook
}

// agentChanged returns the registered preview publisher (nil detaches).
func (d *Driver) agentChanged() func() {
	if d == nil {
		return nil
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.agentChangedHook
}

// noUpdatePreviewText reports the quiet-run markers Bun never shows in
// the sidebar preview (isNoUpdateAnswer: ROUTINE_NO_UPDATE_MARKER and
// the case-insensitive HERMES_SILENT_MARKER).
func noUpdatePreviewText(text string) bool {
	answer := strings.TrimSpace(text)
	return answer == "[[no-update]]" || strings.EqualFold(answer, "[silent]")
}

// agentPreviewWriter is the optional store seam behind the sidebar
// preview (teamapi.SQLStore implements it; lighter test stores need
// not).
type agentPreviewWriter interface {
	UpdateAgentPreview(ctx context.Context, id, preview string) (json.RawMessage, error)
}

// publishAgentPreview replaces the agent's sidebar preview with the
// finished answer and notifies the roster publisher. Bun order
// (turn-lifecycle.ts:3879): the preview lands before turn-completed.
// Scoped like Bun: only the agent's main chat, only a completed answer
// that is not a no-update marker, and never a quiet routine run.
func (d *Driver) publishAgentPreview(rec *turnRecord, result TurnResult) {
	if d == nil || d.store == nil || rec == nil || rec.quiet || result.Status != StatusCompleted {
		return
	}
	if strings.TrimSpace(result.Text) == "" || noUpdatePreviewText(result.Text) {
		return
	}
	writer, ok := d.store.(agentPreviewWriter)
	if !ok {
		return
	}
	ctx := context.Background()
	threadID, err := d.store.RequireAgent(ctx, rec.agentID)
	if err != nil || threadID == "" || threadID != rec.threadID {
		return
	}
	if _, err := writer.UpdateAgentPreview(ctx, rec.agentID, result.Text); err != nil {
		d.log("turns: update agent preview agent=%s turn=%s: %v", rec.agentID, rec.id, err)
		return
	}
	if hook := d.agentChanged(); hook != nil {
		hook()
	}
}
