package daemon

import (
	"fmt"
	"strings"
	"testing"
)

// TestEmitThreadReadsChangedWithoutBridge pins the unattached
// behavior: with no bridge (remoteGlue nil) a valid transition goes
// to the log like the other *Changed events, and an invalid agent id
// is logged and dropped, never sent. The bridge path itself is a
// one-line EmitMap of the teamapi event map (shape covered in
// teamapi's reads_events_test.go).
func TestEmitThreadReadsChangedWithoutBridge(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}

	d.emitThreadReadsChanged("a1")
	if len(logged) != 1 || !strings.Contains(logged[0], "agent thread reads changed agent=a1") {
		t.Fatalf("logged = %v, want one agent thread reads changed line", logged)
	}

	logged = nil
	d.emitThreadReadsChanged("")
	d.emitThreadReadsChanged(strings.Repeat("a", 129))
	if len(logged) != 2 {
		t.Fatalf("logged = %v, want 2 invalid lines", logged)
	}
	for _, line := range logged {
		if !strings.Contains(line, "invalid agent id") {
			t.Fatalf("line = %q, want invalid agent id", line)
		}
	}
}
