package turns

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Routine-prompt stamping tests (routine leak fix): a routine turn's
// user prompt persists with itemType "routine" plus the routine
// identity payload (Bun drain-scheduler parity), so the app renders a
// compact marker row instead of the full instruction as a user bubble
// in the main chat. Non-routine turns keep the plain user insert.

func TestPersistRoutinePromptMessageStamped(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "")
	ctx := context.Background()
	ref, ok := teamapi.ValidRoutinePromptRef("routine-1", "run-9", "Daily sync", "2026-12-11T10:00:00.000Z")
	if !ok {
		t.Fatal("fixture ref invalid")
	}
	rec := &turnRecord{id: "turn-routine-1", agentID: "a1", threadID: "th1"}
	opts := RunOptions{Quiet: true, Routine: true, Origin: OriginRoutine, RoutinePrompt: &ref}
	if !d.persistRoutinePromptMessage(ctx, "a1", "th1", "turn-routine-1", "Run the daily sync", opts, rec) {
		t.Fatal("routine prompt not handled, want stamped insert")
	}
	row, err := s.MessageRow(ctx, "th1", "turn-routine-1")
	if err != nil || row == nil {
		t.Fatalf("MessageRow: %v %v", row, err)
	}
	if row.Author != "user" {
		t.Fatalf("author = %s, want user", row.Author)
	}
	if !strings.Contains(row.MessageJSON, `"itemType":"routine"`) ||
		!strings.Contains(row.MessageJSON, `"routineId":"routine-1"`) ||
		!strings.Contains(row.MessageJSON, `"runId":"run-9"`) {
		t.Fatalf("prompt JSON = %s, want routine shape", row.MessageJSON)
	}
}

func TestPersistRoutinePromptMessagePlainWithoutRef(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "")
	ctx := context.Background()
	rec := &turnRecord{id: "turn-user-1", agentID: "a1", threadID: "th1"}
	if d.persistRoutinePromptMessage(ctx, "a1", "th1", "turn-user-1", "hello", RunOptions{}, rec) {
		t.Fatal("non-routine turn handled by routine path, want plain path")
	}
}
