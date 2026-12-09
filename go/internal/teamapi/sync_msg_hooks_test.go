package teamapi

import (
	"testing"
)

// syncMsgHooksRecorder is a fake hub flush: it records the exact
// (func, name, keys) sequence so the mutation sets can be pinned
// (names, nil-vs-keyed flush, meta-before-log order) without a hub.
type syncMsgHooksRecorder struct {
	events []syncMsgHooksEvent
}

type syncMsgHooksEvent struct {
	kind string // "changed" or "log"
	name string
	keys []string // nil = whole-collection flush (must stay nil, not empty)
}

func (r *syncMsgHooksRecorder) changed(name string, keys []string) {
	var copied []string
	if keys != nil {
		copied = append([]string(nil), keys...)
	}
	r.events = append(r.events, syncMsgHooksEvent{kind: "changed", name: name, keys: copied})
}

func (r *syncMsgHooksRecorder) changedLog(name string) {
	r.events = append(r.events, syncMsgHooksEvent{kind: "log", name: name})
}

func TestSyncMessageAppendedNames(t *testing.T) {
	if got := SyncConversationMetaName("a1"); got != "conversation-meta.v1:a1" {
		t.Fatalf("SyncConversationMetaName = %q, want conversation-meta.v1:a1", got)
	}
	if got := SyncAgentMessagesLogName("a1"); got != "agent-messages.v1:a1" {
		t.Fatalf("SyncAgentMessagesLogName = %q, want agent-messages.v1:a1", got)
	}
	if SyncConversationReadsCollection != "conversation-reads.v1" {
		t.Fatalf("SyncConversationReadsCollection = %q, want conversation-reads.v1", SyncConversationReadsCollection)
	}
}

// TestNotifySyncMessageAppendedSet pins the append set: scoped meta
// whole-collection flush (keys nil — an empty non-nil slice would
// flush no keys at all in SyncHub.Changed) first, then the scoped
// log flush. Empty agent id and nil funcs drop only their own half.
func TestNotifySyncMessageAppendedSet(t *testing.T) {
	rec := &syncMsgHooksRecorder{}
	NotifySyncMessageAppended(rec.changed, rec.changedLog, "a1")
	if len(rec.events) != 2 {
		t.Fatalf("events = %+v, want Changed(meta) then ChangedLog(messages)", rec.events)
	}
	meta, logEv := rec.events[0], rec.events[1]
	if meta.kind != "changed" || meta.name != "conversation-meta.v1:a1" {
		t.Fatalf("first event = %+v, want changed conversation-meta.v1:a1", meta)
	}
	if meta.keys != nil {
		t.Fatalf("meta keys = %v, want nil (whole scoped collection)", meta.keys)
	}
	if logEv.kind != "log" || logEv.name != "agent-messages.v1:a1" {
		t.Fatalf("second event = %+v, want log agent-messages.v1:a1", logEv)
	}

	// Empty agent id: nothing fires.
	rec.events = nil
	NotifySyncMessageAppended(rec.changed, rec.changedLog, "")
	if len(rec.events) != 0 {
		t.Fatalf("events for empty agent = %+v, want none", rec.events)
	}

	// Each nil func skips only its own half.
	rec.events = nil
	NotifySyncMessageAppended(nil, rec.changedLog, "a1")
	if len(rec.events) != 1 || rec.events[0].kind != "log" {
		t.Fatalf("events with nil changed = %+v, want only the log flush", rec.events)
	}
	rec.events = nil
	NotifySyncMessageAppended(rec.changed, nil, "a1")
	if len(rec.events) != 1 || rec.events[0].kind != "changed" {
		t.Fatalf("events with nil changedLog = %+v, want only the meta flush", rec.events)
	}
	NotifySyncMessageAppended(nil, nil, "a1") // both nil: no panic
}

// TestSyncConversationReadsObserverDedup pins the reads set: the
// conversation-reads.v1 flush (keyed [agentID]) fires only on a
// real cursor move, decided by ReadsCursorChanged (reads_events.go)
// — same-id, nil-to-nil and empty-agent transitions fire nothing.
func TestSyncConversationReadsObserverDedup(t *testing.T) {
	sp := func(s string) *string { return &s }
	cases := []struct {
		name       string
		agentID    string
		prev, next *string
		wantFire   bool
	}{
		{"nil to m1 (first mark)", "a1", nil, sp("m1"), true},
		{"m1 to m1 (re-mark, distinct ptrs)", "a1", sp("m1"), sp("m1"), false},
		{"m1 to m2 (forward)", "a1", sp("m1"), sp("m2"), true},
		{"m2 to nil (cursor reset)", "a1", sp("m2"), nil, true},
		{"nil to nil (unknown boundary)", "a1", nil, nil, false},
		{"empty agent with real move", "", nil, sp("m1"), false},
	}
	for _, tc := range cases {
		rec := &syncMsgHooksRecorder{}
		obs := NewSyncConversationReadsObserver(rec.changed)
		if obs == nil {
			t.Fatalf("%s: observer nil for a non-nil changed func", tc.name)
		}
		obs.ObserveThreadReadTransition(tc.agentID, tc.prev, tc.next)
		if tc.wantFire {
			if len(rec.events) != 1 {
				t.Fatalf("%s: events = %+v, want one changed flush", tc.name, rec.events)
			}
			ev := rec.events[0]
			if ev.kind != "changed" || ev.name != "conversation-reads.v1" {
				t.Fatalf("%s: event = %+v, want changed conversation-reads.v1", tc.name, ev)
			}
			if len(ev.keys) != 1 || ev.keys[0] != tc.agentID {
				t.Fatalf("%s: keys = %v, want [%s]", tc.name, ev.keys, tc.agentID)
			}
		} else if len(rec.events) != 0 {
			t.Fatalf("%s: events = %+v, want none", tc.name, rec.events)
		}
	}

	// Nil changed func attaches nothing (nil observer); callers
	// must not invoke a nil observer (WithThreadReadsEvents guards
	// exactly this case) — the composite likewise returns nil for
	// all-nil input (pinned in TestCombineThreadReadsObservers).
	if obs := NewSyncConversationReadsObserver(nil); obs != nil {
		t.Fatalf("NewSyncConversationReadsObserver(nil) = %v, want nil", obs)
	}
}

// TestCombineThreadReadsObservers pins composition: every observer
// receives the same report in order, nils are skipped, one active
// observer passes through as-is, and zero active returns nil (the
// WithThreadReadsEvents attach-nothing policy).
func TestCombineThreadReadsObservers(t *testing.T) {
	sp := func(s string) *string { return &s }
	a := &readsEventsRecorder{}
	b := &readsEventsRecorder{}
	combined := CombineThreadReadsObservers(nil, a, b)
	if combined == nil {
		t.Fatalf("Combine(a, b) = nil, want composite")
	}
	combined.ObserveThreadReadTransition("a1", nil, sp("m2"))
	for i, rec := range []*readsEventsRecorder{a, b} {
		if len(rec.calls) != 1 || rec.calls[0].agentID != "a1" {
			t.Fatalf("observer %d calls = %+v, want one a1 transition", i, rec.calls)
		}
		if !strPtrEq(rec.calls[0].prev, nil) || !strPtrEq(rec.calls[0].next, sp("m2")) {
			t.Fatalf("observer %d transition = prev %v next %v, want nil -> m2", i, rec.calls[0].prev, rec.calls[0].next)
		}
	}

	if got := CombineThreadReadsObservers(a); got != ThreadReadsObserver(a) {
		t.Fatalf("Combine(single) = %T, want the observer itself", got)
	}
	if got := CombineThreadReadsObservers(nil); got != nil {
		t.Fatalf("Combine(nil) = %v, want nil", got)
	}
	if got := CombineThreadReadsObservers(); got != nil {
		t.Fatalf("Combine() = %v, want nil", got)
	}
}

// TestSyncReadsObserverThroughRouter is the integration pin: the
// observed mark-read handler (reads_events.go) reporting through a
// composite of a bridge-style recorder and the sync observer fires
// the hub flush only on real cursor moves, while the recorder sees
// every successful mark (dedup is the consumers' job, per the
// ThreadReadsObserver contract).
func TestSyncReadsObserverThroughRouter(t *testing.T) {
	store := threadFixture()
	router := NewRouter(store, "test")
	rec := &readsEventsRecorder{}
	hub := &syncMsgHooksRecorder{}
	obs := CombineThreadReadsObservers(rec, NewSyncConversationReadsObserver(hub.changed))
	if got := router.WithThreadReadsEvents(store, obs); len(got) != 1 {
		t.Fatalf("WithThreadReadsEvents(composite) = %v, want attached", got)
	}

	mark := func(through string) {
		t.Helper()
		res := dispatch(t, router, "POST", "/v1/agent-threads/read",
			`{"agentId":"a1","taskId":"th1","throughMessageId":"`+through+`"}`)
		if res.Status != 200 {
			t.Fatalf("mark %s: status %d body %v, want 200", through, res.Status, res.Body)
		}
	}
	mark("m2") // nil -> m2: fires
	mark("m2") // re-mark: no fire
	mark("m1") // backwards: no fire
	mark("m3") // forward: fires

	if len(rec.calls) != 4 {
		t.Fatalf("recorder calls = %d, want 4 (every successful mark reported)", len(rec.calls))
	}
	if len(hub.events) != 2 {
		t.Fatalf("hub flushes = %+v, want exactly the two real cursor moves", hub.events)
	}
	for i, ev := range hub.events {
		if ev.kind != "changed" || ev.name != "conversation-reads.v1" || len(ev.keys) != 1 || ev.keys[0] != "a1" {
			t.Fatalf("hub event %d = %+v, want changed conversation-reads.v1 [a1]", i, ev)
		}
	}
}
