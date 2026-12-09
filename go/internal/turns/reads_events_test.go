package turns

import "testing"

// TestObserveThreadReadTransitionDedup pins the producer decision:
// only a real cursor move (prev != next, Bun's
// state.throughMessageId !== previous) reaches the attached hook; a
// no-op mark-read emits nothing. The zero Driver is enough — the
// seam touches no store.
func TestObserveThreadReadTransitionDedup(t *testing.T) {
	sp := func(s string) *string { return &s }
	d := &Driver{}
	var got []string
	d.AttachThreadReadsChangedHook(func(agentID string) {
		got = append(got, agentID)
	})

	d.ObserveThreadReadTransition("a1", nil, nil)
	d.ObserveThreadReadTransition("a1", sp("m1"), sp("m1"))
	if len(got) != 0 {
		t.Fatalf("hook fired on no-op transitions: %v, want nothing", got)
	}

	d.ObserveThreadReadTransition("a1", nil, sp("m2"))      // first mark
	d.ObserveThreadReadTransition("a1", sp("m2"), sp("m3")) // forward
	d.ObserveThreadReadTransition("a1", sp("m3"), nil)      // cursor reset to none
	if len(got) != 3 {
		t.Fatalf("hook calls = %v, want three a1 transitions", got)
	}
	for _, id := range got {
		if id != "a1" {
			t.Fatalf("hook agent = %q, want a1", id)
		}
	}

	// The agent id forwards as reported; validation is the daemon
	// emitter's (teamapi.NewThreadReadsChangedEvent).
	d.ObserveThreadReadTransition("", nil, sp("m1"))
	if len(got) != 4 || got[3] != "" {
		t.Fatalf("hook calls = %v, want empty agent id forwarded", got)
	}
}

// TestObserveThreadReadTransitionUnattached pins the no-hook
// behavior: transitions observe-and-drop (including after an
// explicit nil detach) and never panic.
func TestObserveThreadReadTransitionUnattached(t *testing.T) {
	sp := func(s string) *string { return &s }
	d := &Driver{}
	d.ObserveThreadReadTransition("a1", nil, sp("m2"))

	fired := 0
	d.AttachThreadReadsChangedHook(func(string) { fired++ })
	d.AttachThreadReadsChangedHook(nil) // detach
	d.ObserveThreadReadTransition("a1", nil, sp("m2"))
	if fired != 0 {
		t.Fatalf("hook fired after nil detach, want 0")
	}
}
