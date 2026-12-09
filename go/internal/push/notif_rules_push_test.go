package push

import (
	"sync"
	"testing"
)

// notif_rules_push_test.go covers the push-side notification-rules
// hook (notif_rules_push.go) with a fake gate: rule match / mismatch
// at send time, no-rules pass-through, and the disabled-producer
// (nil gate) pass-through. The verdict producer itself (real saved
// rules) is covered in teamapi/notif_rules_push_test.go; the three
// coordinator call sites in push.go (thread gate, away window,
// sendWithRetry head) are exercised by these helpers verbatim.

type notifRulesFakeGate struct {
	mu         sync.Mutex
	verdict    RulesVerdict
	calls      int
	lastMember string
	lastHidden bool
	lastNotice Notice
	lastNowMS  int64
}

func (g *notifRulesFakeGate) RulesVerdictFor(memberID string, n Notice, nowMS int64, hiddenAgent bool) RulesVerdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.lastMember = memberID
	g.lastHidden = hiddenAgent
	g.lastNotice = n
	g.lastNowMS = nowMS
	return g.verdict
}

func (g *notifRulesFakeGate) snapshot() (calls int, member string, hidden bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls, g.lastMember, g.lastHidden
}

func TestNotifRulesPushDisabledProducerPassThrough(t *testing.T) {
	n := testNotice()
	caps := map[string]bool{NotificationRulesCapability: true}

	// Nil gate: the Bun memberRules option absent — everything passes.
	if !RulesAllowSend(nil, "member-1", n, 1000, true) {
		t.Error("nil gate: RulesAllowSend = false, want pass-through true")
	}
	if RulesThreadExempt(nil, caps, "member-1", n, 1000) {
		t.Error("nil gate: RulesThreadExempt = true, want false")
	}
	if ms, gated, present := RulesAwayAfter(nil, "member-1", n, 1000, false); present || gated || ms != 0 {
		t.Errorf("nil gate: RulesAwayAfter = %d/%v/%v, want 0/false/false", ms, gated, present)
	}

	// A gate answering the zero verdict (producer disabled / no saved
	// rules) behaves identically, even with Allowed=false set.
	gate := &notifRulesFakeGate{verdict: RulesVerdict{Present: false, Allowed: false}}
	if !RulesAllowSend(gate, "member-1", n, 1000, false) {
		t.Error("zero verdict: RulesAllowSend = false, want pass-through true")
	}
	if RulesThreadExempt(gate, caps, "member-1", n, 1000) {
		t.Error("zero verdict: RulesThreadExempt = true, want false")
	}
	if _, gated, present := RulesAwayAfter(gate, "member-1", n, 1000, false); present || gated {
		t.Errorf("zero verdict: RulesAwayAfter present/gated = %v/%v, want false/false", present, gated)
	}

	// A nil RulesGateFunc in the interface is equally inert.
	var nilFunc RulesGateFunc
	if !RulesAllowSend(nilFunc, "member-1", n, 1000, false) {
		t.Error("nil RulesGateFunc: RulesAllowSend = false, want pass-through true")
	}
}

func TestNotifRulesPushAllowSendMatrix(t *testing.T) {
	n := testNotice()
	cases := []struct {
		name    string
		verdict RulesVerdict
		want    bool
	}{
		{"saved rules allow", RulesVerdict{Present: true, Allowed: true}, true},
		{"saved rules suppress", RulesVerdict{Present: true, Allowed: false}, false},
		{"no saved rules ignores Allowed=false", RulesVerdict{Present: false, Allowed: false}, true},
		{"no saved rules ignores Allowed=true", RulesVerdict{Present: false, Allowed: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate := &notifRulesFakeGate{verdict: tc.verdict}
			if got := RulesAllowSend(gate, "member-1", n, 4242, false); got != tc.want {
				t.Errorf("RulesAllowSend = %v, want %v", got, tc.want)
			}
			calls, member, _ := gate.snapshot()
			if calls != 1 || member != "member-1" {
				t.Errorf("gate calls/member = %d/%q, want 1/member-1", calls, member)
			}
		})
	}
}

func TestNotifRulesPushThreadExemptMatrix(t *testing.T) {
	n := testNotice()
	n.Thread = true
	withCap := map[string]bool{NotificationRulesCapability: true}
	withoutCap := map[string]bool{ThreadsCapability: true}

	present := &notifRulesFakeGate{verdict: RulesVerdict{Present: true, Allowed: false}}
	absent := &notifRulesFakeGate{verdict: RulesVerdict{Present: false}}

	// Capability + saved rules: exempt even when the notice itself
	// would be suppressed (Allowed=false) — the rules decide later.
	if !RulesThreadExempt(present, withCap, "member-1", n, 1000) {
		t.Error("cap + saved rules: exempt = false, want true")
	}
	if RulesThreadExempt(absent, withCap, "member-1", n, 1000) {
		t.Error("cap + no saved rules: exempt = true, want false")
	}
	// Without the capability the gate is not even consulted.
	probe := &notifRulesFakeGate{verdict: RulesVerdict{Present: true}}
	if RulesThreadExempt(probe, withoutCap, "member-1", n, 1000) {
		t.Error("no cap: exempt = true, want false")
	}
	if calls, _, _ := probe.snapshot(); calls != 0 {
		t.Errorf("no cap: gate calls = %d, want 0", calls)
	}
	if RulesThreadExempt(present, nil, "member-1", n, 1000) {
		t.Error("nil capabilities: exempt = true, want false")
	}
}

func TestNotifRulesPushAwayAfter(t *testing.T) {
	n := testNotice()

	gated := &notifRulesFakeGate{verdict: RulesVerdict{Present: true, Allowed: true, AwayAfterMS: 120000, AwayGated: true}}
	if ms, isGated, present := RulesAwayAfter(gated, "member-1", n, 1000, false); !present || !isGated || ms != 120000 {
		t.Errorf("gated: = %d/%v/%v, want 120000/true/true", ms, isGated, present)
	}

	// phoneOnlyWhenAway=false: present but not gated — the caller
	// reaches immediately (Bun null), ignoring its own window.
	notGated := &notifRulesFakeGate{verdict: RulesVerdict{Present: true, Allowed: true, AwayAfterMS: 0, AwayGated: false}}
	if ms, isGated, present := RulesAwayAfter(notGated, "member-1", n, 1000, false); !present || isGated || ms != 0 {
		t.Errorf("not gated: = %d/%v/%v, want 0/false/true", ms, isGated, present)
	}

	absent := &notifRulesFakeGate{verdict: RulesVerdict{Present: false, AwayAfterMS: 999000, AwayGated: true}}
	if ms, isGated, present := RulesAwayAfter(absent, "member-1", n, 1000, false); present || isGated || ms != 0 {
		t.Errorf("absent: = %d/%v/%v, want 0/false/false (fields ignored)", ms, isGated, present)
	}
}

func TestNotifRulesPushSendGateHiddenAndMember(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	svc.opts.HiddenAgentIDs = func(protocol int, capabilities map[string]bool, memberID string) map[string]bool {
		return map[string]bool{"agent-1": true}
	}
	reg := &registration{
		stored:       StoredRegistration{SessionID: "sess-1", MemberID: "member-1", Protocol: 10},
		capabilities: map[string]bool{},
	}
	n := testNotice() // AgentID agent-1, hidden per the fake above

	// Suppressed verdict: the hidden flag and member reach the gate.
	gate := &notifRulesFakeGate{verdict: RulesVerdict{Present: true, Allowed: false}}
	if svc.rulesAllowForSend(gate, reg, n, 777) {
		t.Fatal("rulesAllowForSend suppressed = true, want false (drop)")
	}
	if _, member, hidden := gate.snapshot(); member != "member-1" || !hidden {
		t.Errorf("gate member/hidden = %q/%v, want member-1/true", member, hidden)
	}

	// Allowed verdict sends; nil gate sends; nil registration sends
	// (defensive pass-through — the coordinator call always has one).
	allow := &notifRulesFakeGate{verdict: RulesVerdict{Present: true, Allowed: true}}
	if !svc.rulesAllowForSend(allow, reg, n, 777) {
		t.Error("rulesAllowForSend allowed = false, want true")
	}
	if !svc.rulesAllowForSend(nil, reg, n, 777) {
		t.Error("rulesAllowForSend nil gate = false, want true")
	}
	if !svc.rulesAllowForSend(gate, nil, n, 777) {
		t.Error("rulesAllowForSend nil reg = false, want true")
	}
	if got := sender.callCount(); got != 0 {
		t.Errorf("sender calls = %d, want 0 (gate tests never send)", got)
	}
}
