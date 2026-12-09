package daemon

import (
	"fmt"
	"strings"
	"testing"
)

// TestEmitFeedbackCard pins the log-only emitter: a valid card transition
// logs one line and sends nothing on any bridge (there is no Bun wire
// event for cards — see feedback_outbound.go), and an empty id is logged
// and dropped.
func TestEmitFeedbackCard(t *testing.T) {
	var logged []string
	d := &Daemon{cfg: Config{Logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}}

	d.emitFeedbackCard("th1", "m1", false)
	if len(logged) != 1 || !strings.Contains(logged[0], "feedback card sent thread=th1 message=m1") {
		t.Fatalf("logged = %v, want one sent line", logged)
	}

	logged = nil
	d.emitFeedbackCard("th1", "m1", true)
	if len(logged) != 1 || !strings.Contains(logged[0], "feedback card withdrawn thread=th1 message=m1") {
		t.Fatalf("logged = %v, want one withdrawn line", logged)
	}

	logged = nil
	d.emitFeedbackCard("", "m1", false)
	d.emitFeedbackCard("th1", "", true)
	if len(logged) != 2 {
		t.Fatalf("logged = %v, want 2 invalid lines", logged)
	}
	for _, line := range logged {
		if !strings.Contains(line, "invalid thread or message id") {
			t.Fatalf("line = %q, want invalid thread or message id", line)
		}
	}
}
