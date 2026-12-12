package acp

import "strings"

// finalTextTracker separates the final answer from narration that the
// provider streams as ordinary agent_message_chunk items. Bun's quiet
// routine settlement keeps the answer and drops the narration
// (routine-quiet-runs.ts); the discriminator here is the last tool call:
// everything before the most recent tool call is narration, everything
// after it is the answer.
//
// Segments matter: providers emit tool_call (start) and tool_call_update
// (status) frames, and a completion update can arrive after the answer
// text (measured on device: the 11:00 routine answer carried the opening
// narration because a late completion wiped it). Only a start — or an
// update reporting pending/in_progress work — opens a new segment; a late
// completion never erases text that already arrived.
type finalTextTracker struct {
	full     strings.Builder
	cur      strings.Builder
	segments []string
}

func (t *finalTextTracker) reset() {
	t.full.Reset()
	t.cur.Reset()
	t.segments = t.segments[:0]
}

func (t *finalTextTracker) message(text string) {
	if text == "" {
		return
	}
	t.full.WriteString(text)
	t.cur.WriteString(text)
}

// toolCall records one tool call frame. kind is the ACP sessionUpdate
// ("tool_call" for a start, "tool_call_update" for later status frames)
// and status is the frame's status. Only a start or in-progress work
// opens a new answer segment; completed/failed updates are ignored.
func (t *finalTextTracker) toolCall(kind, status string) {
	if kind == ToolCallSessionUpdate || status == "pending" || status == "in_progress" {
		t.toolCallStart()
	}
}

// toolCallStart closes the current text segment: everything streamed so
// far becomes narration and the next message chunk starts the answer.
func (t *finalTextTracker) toolCallStart() {
	if strings.TrimSpace(t.cur.String()) == "" {
		t.cur.Reset()
		return
	}
	t.segments = append(t.segments, t.cur.String())
	t.cur.Reset()
}

// finalText returns the last non-empty segment after a tool call. It
// falls back to the previous segment when the turn ended right after a
// tool call, and to the full reply when the turn made no tool call.
func (t *finalTextTracker) finalText() string {
	if strings.TrimSpace(t.cur.String()) != "" {
		return t.cur.String()
	}
	for i := len(t.segments) - 1; i >= 0; i-- {
		if strings.TrimSpace(t.segments[i]) != "" {
			return t.segments[i]
		}
	}
	return t.full.String()
}
