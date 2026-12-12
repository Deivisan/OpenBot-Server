package acp

import "strings"

// finalTextTracker separates the final answer from narration that the
// provider streams as ordinary agent_message_chunk items. Bun's quiet
// routine settlement keeps the answer and drops the narration
// (routine-quiet-runs.ts); the discriminator here is the last tool call:
// text before it is narration, text after it is the answer.
//
// Two details matter on real providers:
//   - a tool call emits several frames (tool_call start, then
//     tool_call_update status); only the first frame for a toolCallId
//     opens a segment, so a repeated in-progress update mid-answer never
//     truncates it;
//   - a turn that ends inside its first tool call has no answer
//     (narration only), and quiet settlement suppresses it instead of
//     posting the narration.
type finalTextSegment struct {
	text      string
	afterTool bool
}

type finalTextTracker struct {
	full      strings.Builder
	cur       strings.Builder
	segments  []finalTextSegment
	toolCalls int
	seen      map[string]bool
}

func (t *finalTextTracker) reset() {
	t.full.Reset()
	t.cur.Reset()
	t.segments = t.segments[:0]
	t.toolCalls = 0
	if t.seen == nil {
		t.seen = map[string]bool{}
	} else {
		clear(t.seen)
	}
}

func (t *finalTextTracker) message(text string) {
	if text == "" {
		return
	}
	t.full.WriteString(text)
	t.cur.WriteString(text)
}

// toolCall records one tool frame. kind is the ACP sessionUpdate
// ("tool_call" for a start, "tool_call_update" for later status frames),
// status is the frame status and id is the toolCallId. Completed/failed
// frames are ignored, and a repeated frame for a seen id never opens a
// second segment.
func (t *finalTextTracker) toolCall(kind, status, id string) {
	if kind != ToolCallSessionUpdate && status != "pending" && status != "in_progress" {
		return
	}
	if id != "" {
		if t.seen == nil {
			t.seen = map[string]bool{}
		}
		if t.seen[id] {
			return
		}
		t.seen[id] = true
	}
	t.toolCallStart()
}

// toolCallStart closes the current text segment: everything streamed so
// far becomes narration and the next message chunk starts the answer.
func (t *finalTextTracker) toolCallStart() {
	if text := t.cur.String(); strings.TrimSpace(text) != "" {
		t.segments = append(t.segments, finalTextSegment{text: text, afterTool: t.toolCalls > 0})
	}
	t.cur.Reset()
	t.toolCalls++
}

// answer returns the reply text after the last tool call and whether it
// is a real answer. A segment that started before any tool call is
// narration; a turn that ends inside its first tool call reports
// nothing, like Bun's quiet settlement. A turn with no tool call keeps
// the full reply.
func (t *finalTextTracker) answer() (string, bool) {
	if strings.TrimSpace(t.cur.String()) != "" {
		return t.cur.String(), true
	}
	if t.toolCalls == 0 {
		full := t.full.String()
		return full, strings.TrimSpace(full) != ""
	}
	for i := len(t.segments) - 1; i >= 0; i-- {
		segment := t.segments[i]
		if strings.TrimSpace(segment.text) == "" {
			continue
		}
		if segment.afterTool {
			return segment.text, true
		}
		return "", false
	}
	return "", false
}
