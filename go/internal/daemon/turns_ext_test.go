package daemon

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// Hermetic tests for the turns_ext emitters without a bridge (the
// events.go precedent): each emitter logs its signal line, invalid
// payloads log a drop, and nothing panics or reaches the wire. The
// per-peer capability gate itself is proven in teamapi
// (TestTurnsExtGateEventForPeer) and the bridge fan-out in remote.

func TestEmitTurnsExtWithoutBridge(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}

	routine := turns.Event{
		Type: "turn-completed", AgentID: "a1", ThreadID: "th1", TurnID: "tu1",
		Status: turns.StatusCompleted, Routine: true, Origin: turns.OriginRoutine,
	}
	d.emitTurnsExtRoutineThreadTurn(routine, "task-1")
	d.emitTurnsExtModelSwitchError("a1", "model-1", "provider exploded")
	d.emitTurnsExtLibraryFoldersChanged()
	if len(logged) != 3 {
		t.Fatalf("logged = %v, want 3 lines", logged)
	}
	if !strings.Contains(logged[0], "routine thread turn agent=a1 turn=tu1 task=task-1") {
		t.Fatalf("logged[0] = %q", logged[0])
	}
	if !strings.Contains(logged[1], "model switch error agent=a1 model=model-1") {
		t.Fatalf("logged[1] = %q", logged[1])
	}
	// The failure reason never reaches the log line.
	if strings.Contains(logged[1], "provider exploded") {
		t.Fatalf("reason leaked into log: %q", logged[1])
	}
	if !strings.Contains(logged[2], "library folders changed") {
		t.Fatalf("logged[2] = %q", logged[2])
	}

	// Codec-invalid payloads are logged as drops, never sent: a task
	// id that is not an identifier, an empty model-switch reason.
	logged = nil
	d.emitTurnsExtRoutineThreadTurn(routine, strings.Repeat("t", 200))
	d.emitTurnsExtModelSwitchError("a1", "model-1", "")
	d.emitTurnsExtModelSwitchError("", "model-1", "boom")
	if len(logged) != 3 {
		t.Fatalf("logged = %v, want 3 drop lines", logged)
	}
	for _, line := range logged {
		if !strings.Contains(line, "dropped") {
			t.Fatalf("line = %q, want a drop line", line)
		}
	}
}
