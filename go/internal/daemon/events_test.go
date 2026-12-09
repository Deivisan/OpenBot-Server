package daemon

import (
	"fmt"
	"strings"
	"testing"
)

func TestEmitChangedEventsWithoutBridge(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}

	// No bridge (remoteGlue is nil): the events go to the log, like
	// turn events do, and nothing panics.
	d.emitSkillsChanged("a1")
	d.emitRoutinesChanged("a1")
	if len(logged) != 2 {
		t.Fatalf("logged = %v, want 2 lines", logged)
	}
	if !strings.Contains(logged[0], "skills changed agent=a1") {
		t.Fatalf("logged[0] = %q, want skills changed agent=a1", logged[0])
	}
	if !strings.Contains(logged[1], "routines changed agent=a1") {
		t.Fatalf("logged[1] = %q, want routines changed agent=a1", logged[1])
	}

	// An invalid agent id is logged and dropped, never sent.
	logged = nil
	d.emitSkillsChanged("")
	d.emitRoutinesChanged("")
	if len(logged) != 2 {
		t.Fatalf("logged = %v, want 2 lines", logged)
	}
	for _, line := range logged {
		if !strings.Contains(line, "invalid agent id") {
			t.Fatalf("line = %q, want invalid agent id", line)
		}
	}
}
