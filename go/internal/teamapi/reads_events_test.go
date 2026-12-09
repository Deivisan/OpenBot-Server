package teamapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// readsEventsRecorder is a ThreadReadsObserver that records every
// reported transition (copies, never the handler's pointers).
type readsEventsRecorder struct {
	calls []readsObservedCall
}

type readsObservedCall struct {
	agentID string
	prev    *string
	next    *string
}

func (r *readsEventsRecorder) ObserveThreadReadTransition(agentID string, prevThrough, nextThrough *string) {
	copyStr := func(s *string) *string {
		if s == nil {
			return nil
		}
		v := *s
		return &v
	}
	r.calls = append(r.calls, readsObservedCall{agentID: agentID, prev: copyStr(prevThrough), next: copyStr(nextThrough)})
}

func strPtrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func TestThreadReadsChangedEventShape(t *testing.T) {
	ev, err := NewThreadReadsChangedEvent("a1")
	if err != nil {
		t.Fatalf("NewThreadReadsChangedEvent: %v", err)
	}
	if ev.Type != "agent-thread-reads-changed" || ev.AgentID != "a1" {
		t.Fatalf("event = %+v, want agent-thread-reads-changed/a1", ev)
	}
	// Wire shape is exactly {type, agentId} — no botId, no extras.
	m := ev.Map()
	if len(m) != 2 || m["type"] != "agent-thread-reads-changed" || m["agentId"] != "a1" {
		t.Fatalf("Map() = %v, want exactly {type, agentId}", m)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `{"type":"agent-thread-reads-changed","agentId":"a1"}` {
		t.Fatalf("json = %s, want exact contract shape", raw)
	}
}

func TestThreadReadsChangedEventInvalidAgentID(t *testing.T) {
	for _, id := range []string{
		"",
		strings.Repeat("a", 129),         // 129 UTF-16 units
		strings.Repeat("\U0001F600", 65), // 130 UTF-16 units (astral)
	} {
		if _, err := NewThreadReadsChangedEvent(id); err == nil {
			t.Fatalf("agentId %q accepted, want invalid", id)
		}
	}
	for _, id := range []string{
		"a1",
		strings.Repeat("a", 128),         // exactly 128 units
		strings.Repeat("\U0001F600", 64), // exactly 128 UTF-16 units
	} {
		if _, err := NewThreadReadsChangedEvent(id); err != nil {
			t.Fatalf("agentId %q rejected: %v, want valid", id, err)
		}
	}
}

func TestParseThreadReadsChangedEvent(t *testing.T) {
	ev, err := ParseThreadReadsChangedEvent([]byte(`{"type":"agent-thread-reads-changed","agentId":"a1"}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.AgentID != "a1" || ev.Type != EventThreadReadsChanged {
		t.Fatalf("parsed = %+v, want a1", ev)
	}
	for _, data := range []string{
		`{"type":"skills-changed","agentId":"a1"}`,
		`{"type":"agent-thread-reads-changed","agentId":""}`,
		`{"type":"agent-thread-reads-changed"}`,
		`not json`,
	} {
		if _, err := ParseThreadReadsChangedEvent([]byte(data)); err == nil {
			t.Fatalf("Parse(%s) accepted, want error", data)
		}
	}
}

func TestReadsCursorChanged(t *testing.T) {
	sp := func(s string) *string { return &s }
	cases := []struct {
		prev, next *string
		want       bool
	}{
		{nil, nil, false},
		{nil, sp("m1"), true},
		{sp("m1"), nil, true},
		{sp("m1"), sp("m1"), false}, // distinct pointers, same id
		{sp("m1"), sp("m2"), true},
	}
	for i, c := range cases {
		if got := ReadsCursorChanged(c.prev, c.next); got != c.want {
			t.Fatalf("case %d: ReadsCursorChanged = %v, want %v", i, got, c.want)
		}
	}
}

func TestThreadReadsEventsUnattached(t *testing.T) {
	store := threadFixture()
	router := NewRouter(store, "test")
	for _, cap := range router.Capabilities() {
		if cap == AgentThreadReadsEventsCapability {
			t.Fatalf("capability announced before any attach: %v", router.Capabilities())
		}
	}
	// A nil observer attaches nothing and announces nothing.
	if got := router.WithThreadReadsEvents(store, nil); got != nil {
		t.Fatalf("WithThreadReadsEvents(nil) = %v, want nil", got)
	}
	for _, cap := range router.Capabilities() {
		if cap == AgentThreadReadsEventsCapability {
			t.Fatalf("capability announced with nil observer: %v", router.Capabilities())
		}
	}
	// The base route still serves mark-read (existing behavior).
	marked := dispatch(t, router, "POST", "/v1/agent-threads/read", `{"agentId":"a1","taskId":"th1","throughMessageId":"m2"}`)
	if marked.Status != 200 {
		t.Fatalf("unattached mark: status %d, want 200", marked.Status)
	}
}

func TestThreadReadsEventsObservedTransitions(t *testing.T) {
	store := threadFixture()
	router := NewRouter(store, "test")
	rec := &readsEventsRecorder{}
	if got := router.WithThreadReadsEvents(store, rec); len(got) != 1 || got[0] != AgentThreadReadsEventsCapability {
		t.Fatalf("WithThreadReadsEvents = %v, want [%s]", got, AgentThreadReadsEventsCapability)
	}
	announced := false
	for _, cap := range router.Capabilities() {
		if cap == AgentThreadReadsEventsCapability {
			announced = true
		}
	}
	if !announced {
		t.Fatalf("capability not announced after attach: %v", router.Capabilities())
	}

	mark := func(through string) {
		t.Helper()
		res := dispatch(t, router, "POST", "/v1/agent-threads/read",
			`{"agentId":"a1","taskId":"th1","throughMessageId":"`+through+`"}`)
		if res.Status != 200 {
			t.Fatalf("mark %s: status %d body %v, want 200", through, res.Status, res.Body)
		}
	}
	assertCall := func(i int, wantPrev, wantNext *string) {
		t.Helper()
		if i >= len(rec.calls) {
			t.Fatalf("calls = %d, want call %d", len(rec.calls), i)
		}
		c := rec.calls[i]
		if c.agentID != "a1" || !strPtrEq(c.prev, wantPrev) || !strPtrEq(c.next, wantNext) {
			t.Fatalf("call %d = {agent:%q prev:%v next:%v}, want prev/next %v/%v",
				i, c.agentID, c.prev, c.next, wantPrev, wantNext)
		}
	}
	sp := func(s string) *string { return &s }

	// Real move: nil -> m2. The route reports it; dedup (turns) emits.
	mark("m2")
	assertCall(0, nil, sp("m2"))
	// No-op re-mark of the same cursor: reported with prev == next;
	// ReadsCursorChanged is false, so no event leaves the driver.
	mark("m2")
	assertCall(1, sp("m2"), sp("m2"))
	// Backwards attempt never rewinds: prev == next again.
	mark("m1")
	assertCall(2, sp("m2"), sp("m2"))
	// Unknown boundary leaves the state unchanged: prev == next.
	mark("mx")
	assertCall(3, sp("m2"), sp("m2"))
	// Forward again from the real cursor.
	mark("m3")
	assertCall(4, sp("m2"), sp("m3"))
	if len(rec.calls) != 5 {
		t.Fatalf("calls = %d, want 5", len(rec.calls))
	}
}
