package acp

import "strings"

// finalTextTracker separates the final answer from narration that the
// provider streams as ordinary agent_message_chunk items. Bun's quiet
// routine settlement keeps the answer and drops the narration
// (routine-quiet-runs.ts); the discriminator here is the last tool call:
// everything before the most recent tool call is narration, everything
// after it is the answer. A turn with no tool call keeps the full text.
type finalTextTracker struct {
	full  strings.Builder
	final strings.Builder
}

func (t *finalTextTracker) reset() {
	t.full.Reset()
	t.final.Reset()
}

func (t *finalTextTracker) message(text string) {
	if text == "" {
		return
	}
	t.full.WriteString(text)
	t.final.WriteString(text)
}

func (t *finalTextTracker) toolCall() {
	t.final.Reset()
}

func (t *finalTextTracker) finalText() string {
	if t.final.Len() > 0 {
		return t.final.String()
	}
	return t.full.String()
}
