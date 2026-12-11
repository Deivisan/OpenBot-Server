package turns

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// End-to-end routine prompt stamping (B9): Driver.Execute runs the
// routine instruction as a turn and the persisted user prompt carries
// itemType "routine" plus the run identity, so the app renders a
// marker row instead of the full instruction as a user bubble.
// Uses the stub ACP ("reply" mode answers; the reply text is
// irrelevant here — only the prompt row shape is asserted).
func TestExecuteStampsRoutinePrompt(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	agentID := "a1"
	routine := routines.Routine{ID: "routine-9", Name: "Daily sync", Instruction: "Do the thing"}
	routine.AgentID = &agentID
	runID := "run-42"
	if err := d.Execute(ctx, routines.RunContext{
		Routine: routine, RunID: runID, Kind: "manual", Quiet: true, ScheduledFor: "2026-12-11T10:00:00.000Z",
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// The user prompt row is the turn's own id (beginTurn persists
	// turnID as the message id).
	rows, err := s.ListMessages(ctx, "th1", nil, 20)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var prompt *teamapi.MessageRow
	for i := range rows {
		if rows[i].Author == "user" {
			prompt = &rows[i]
		}
	}
	if prompt == nil {
		t.Fatal("no user prompt row persisted")
	}
	if !strings.Contains(prompt.MessageJSON, `"itemType":"routine"`) ||
		!strings.Contains(prompt.MessageJSON, `"routineId":"routine-9"`) ||
		!strings.Contains(prompt.MessageJSON, `"runId":"run-42"`) {
		t.Fatalf("prompt JSON = %s, want routine shape", prompt.MessageJSON)
	}
}
