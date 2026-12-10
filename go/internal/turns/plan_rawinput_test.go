package turns

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// The OpenCode ACP passes the todowrite list as the call argument
// (rawInput.todos) and only sends pending/in_progress updates with
// rawOutput nil; the parser must derive the plan from rawInput on any
// status (Bun's rawOutput.metadata.todos completed shape still works).
func TestAgentEventsFinalPlanFromRawInput(t *testing.T) {
	upd := acp.ToolCallUpdate{
		Name:   "todowrite",
		Status: "in_progress",
		RawInput: map[string]any{
			"todos": []any{
				map[string]any{"content": "Preparar", "status": "completed"},
				map[string]any{"content": "Executar", "status": "in_progress"},
				map[string]any{"content": "Cancelado", "status": "cancelled"},
			},
		},
	}
	steps, ok := AgentEventsFinalPlanFromToolUpdate(upd)
	if !ok {
		t.Fatalf("rawInput todos not parsed")
	}
	if len(steps) != 2 {
		t.Fatalf("steps = %d, want 2 (cancelled dropped)", len(steps))
	}
	if steps[0].Text != "Preparar" || steps[0].Status != "completed" {
		t.Fatalf("step0 = %+v", steps[0])
	}
	if steps[1].Text != "Executar" || steps[1].Status != "inProgress" {
		t.Fatalf("step1 = %+v", steps[1])
	}
	if got := AgentEventsConversationPlanText(steps); got != "- [x] Preparar\n- [ ] Executar" {
		t.Fatalf("plan text = %q", got)
	}
}
