package daemon

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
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
	d.emitQueueChanged("a1", queue.Snapshot{AgentID: "a1", BotID: "a1", Deliveries: []queue.Delivery{{ID: "d1"}}})
	if len(logged) != 3 {
		t.Fatalf("logged = %v, want 3 lines", logged)
	}
	if !strings.Contains(logged[0], "skills changed agent=a1") {
		t.Fatalf("logged[0] = %q, want skills changed agent=a1", logged[0])
	}
	if !strings.Contains(logged[1], "routines changed agent=a1") {
		t.Fatalf("logged[1] = %q, want routines changed agent=a1", logged[1])
	}
	if !strings.Contains(logged[2], "queue changed agent=a1 deliveries=1") {
		t.Fatalf("logged[2] = %q, want queue changed agent=a1 deliveries=1", logged[2])
	}

	// An invalid agent id is logged and dropped, never sent.
	logged = nil
	d.emitSkillsChanged("")
	d.emitRoutinesChanged("")
	d.emitQueueChanged("", queue.Snapshot{})
	if len(logged) != 3 {
		t.Fatalf("logged = %v, want 3 lines", logged)
	}
	for _, line := range logged {
		if !strings.Contains(line, "invalid agent id") {
			t.Fatalf("line = %q, want invalid agent id", line)
		}
	}
}

func TestEmitHiddenAgentsChangedWithoutBridge(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}

	// No bridge (remoteGlue is nil): the event goes to the log, like
	// the other changed events, and nothing panics — including the
	// empty snapshot, which the read route also serves.
	d.emitHiddenAgentsChanged([]hidden.Entry{
		{AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
		{AgentID: "b2", HiddenAt: "2026-12-09T01:00:00Z"},
	})
	d.emitHiddenAgentsChanged([]hidden.Entry{})
	if len(logged) != 2 {
		t.Fatalf("logged = %v, want 2 lines", logged)
	}
	if !strings.Contains(logged[0], "hidden agents changed agents=2") {
		t.Fatalf("logged[0] = %q, want hidden agents changed agents=2", logged[0])
	}
	if !strings.Contains(logged[1], "hidden agents changed agents=0") {
		t.Fatalf("logged[1] = %q, want hidden agents changed agents=0", logged[1])
	}

	// An invalid snapshot is logged and dropped, never sent.
	logged = nil
	d.emitHiddenAgentsChanged(nil)
	d.emitHiddenAgentsChanged([]hidden.Entry{{AgentID: "a b", HiddenAt: "2026-12-09T00:00:00Z"}})
	if len(logged) != 2 {
		t.Fatalf("logged = %v, want 2 lines", logged)
	}
	for _, line := range logged {
		if !strings.Contains(line, "invalid snapshot") {
			t.Fatalf("line = %q, want invalid snapshot", line)
		}
	}
}
