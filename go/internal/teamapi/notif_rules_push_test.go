package teamapi

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// notif_rules_push_test.go covers the teamapi adapter (PushRulesGate
// / PushRulesVerdict): saved-rules verdicts for the push seam against
// the real file store in a temp dir. The evaluator itself is covered
// in notification_rules_test.go; the push-side decisions consuming
// these verdicts are covered in internal/push/notif_rules_push_test.go.

func replyNotice(agentID string) push.Notice {
	return push.Notice{Kind: push.KindReply, AgentID: agentID, ThreadID: "t1", Title: "Agent", Body: "done"}
}

func TestNotifRulesPushVerdictNoSavedRulesPassThrough(t *testing.T) {
	store, _ := newRulesStore(t)
	verdict := store.PushRulesVerdict("owner", replyNotice("a1"), 10_000, false)
	if verdict.Present {
		t.Fatalf("no saved rules: verdict = %+v, want zero (pass-through)", verdict)
	}
	gate := store.PushRulesGate(nil)
	if gate == nil {
		t.Fatal("PushRulesGate on a live store = nil, want a gate")
	}
	if got := gate.RulesVerdictFor("owner", replyNotice("a1"), 10_000, false); got.Present {
		t.Errorf("gate verdict = %+v, want zero (pass-through)", got)
	}
}

func TestNotifRulesPushVerdictAllowAndSuppress(t *testing.T) {
	store, _ := newRulesStore(t)
	if _, _, err := store.SetException("owner", ruleException("agent", "a1", "needs-me", nil)); err != nil {
		t.Fatalf("set a1 needs-me: %v", err)
	}
	// Rule match: input is a needs-me kind -> allowed.
	input := push.Notice{Kind: push.KindInput, AgentID: "a1", RequestID: "r1"}
	verdict := store.PushRulesVerdict("owner", input, 10_000, false)
	if !verdict.Present || !verdict.Allowed {
		t.Errorf("needs-me input: verdict = %+v, want Present+Allowed", verdict)
	}
	// Rule mismatch: reply is not a needs-me kind -> suppressed,
	// but still Present (the member IS rules-gated).
	verdict = store.PushRulesVerdict("owner", replyNotice("a1"), 10_000, false)
	if !verdict.Present || verdict.Allowed {
		t.Errorf("needs-me reply: verdict = %+v, want Present+suppressed", verdict)
	}
	// Defaults carry the away window: phone-only-when-away, 30s.
	if !verdict.AwayGated || verdict.AwayAfterMS != 30000 {
		t.Errorf("defaults away = %d/%v, want 30000/true", verdict.AwayAfterMS, verdict.AwayGated)
	}
	// An agent without an exception falls through to the defaults
	// (all kinds) -> allowed.
	verdict = store.PushRulesVerdict("owner", replyNotice("a2"), 10_000, false)
	if !verdict.Present || !verdict.Allowed {
		t.Errorf("unlisted agent reply: verdict = %+v, want Present+Allowed", verdict)
	}
}

func TestNotifRulesPushVerdictSuppressAllAndUnknownKind(t *testing.T) {
	store, _ := newRulesStore(t)
	if _, _, err := store.SetException("owner", ruleException("server", "server", "nothing", nil)); err != nil {
		t.Fatalf("set server nothing: %v", err)
	}
	for _, tc := range []struct {
		name   string
		notice push.Notice
	}{
		{"reply", replyNotice("a1")},
		{"input", push.Notice{Kind: push.KindInput, AgentID: "a1"}},
		{"unknown kind (Bun !kind)", push.Notice{Kind: push.Kind("bogus"), AgentID: "a1"}},
	} {
		verdict := store.PushRulesVerdict("owner", tc.notice, 10_000, false)
		if !verdict.Present || verdict.Allowed {
			t.Errorf("%s: verdict = %+v, want Present+suppressed", tc.name, verdict)
		}
	}
}

func TestNotifRulesPushVerdictAwayNotGatedAndHidden(t *testing.T) {
	store, _ := newRulesStore(t)
	defaults := DefaultNotificationDefaults()
	defaults.PhoneOnlyWhenAway = false
	defaults.AwayAfterSeconds = 300
	defaults.UpdatedAt = 100
	if _, _, err := store.SetDefaults("owner", defaults); err != nil {
		t.Fatalf("set defaults: %v", err)
	}
	verdict := store.PushRulesVerdict("owner", replyNotice("a1"), 10_000, false)
	if !verdict.Present || !verdict.Allowed {
		t.Errorf("verdict = %+v, want Present+Allowed (defaults allow all)", verdict)
	}
	if verdict.AwayGated || verdict.AwayAfterMS != 0 {
		t.Errorf("away = %d/%v, want 0/false (reaches immediately)", verdict.AwayAfterMS, verdict.AwayGated)
	}
	// Hidden agent without its own exception: reply suppressed,
	// needs-me kind (input) still allowed.
	if v := store.PushRulesVerdict("owner", replyNotice("a1"), 10_000, true); v.Allowed {
		t.Errorf("hidden reply: verdict = %+v, want suppressed", v)
	}
	input := push.Notice{Kind: push.KindInput, AgentID: "a1"}
	if v := store.PushRulesVerdict("owner", input, 10_000, true); !v.Allowed {
		t.Errorf("hidden input: verdict = %+v, want allowed (needs-me)", v)
	}
}

func TestNotifRulesPushGateKeyMapping(t *testing.T) {
	store, _ := newRulesStore(t)
	// Saved under the owner store key (the local-socket routes key).
	if _, _, err := store.SetException(NotificationRulesOwnerKey, ruleException("server", "server", "nothing", nil)); err != nil {
		t.Fatalf("set owner rules: %v", err)
	}
	keyFor := func(memberID string) string {
		if memberID == "member-owner" {
			return NotificationRulesOwnerKey
		}
		return memberID
	}
	gate := store.PushRulesGate(keyFor)
	// The owner's real membership id resolves through the mapping.
	if v := gate.RulesVerdictFor("member-owner", replyNotice("a1"), 10_000, false); !v.Present || v.Allowed {
		t.Errorf("owner via mapping: verdict = %+v, want Present+suppressed", v)
	}
	// A member with no entry on either key stays pass-through.
	if v := gate.RulesVerdictFor("member-other", replyNotice("a1"), 10_000, false); v.Present {
		t.Errorf("other member: verdict = %+v, want zero (pass-through)", v)
	}
	// Raw-id fallback: rules saved under the real id (the Go routes
	// key for a remote owner) still match without the mapping.
	if _, _, err := store.SetException("member-owner", ruleException("agent", "a1", "all", nil)); err != nil {
		t.Fatalf("set raw-id rules: %v", err)
	}
	// The mapped "owner" entry (server nothing) still wins first.
	if v := gate.RulesVerdictFor("member-owner", replyNotice("a1"), 10_000, false); !v.Present || v.Allowed {
		t.Errorf("mapped-first: verdict = %+v, want Present+suppressed (owner entry)", v)
	}
	identity := store.PushRulesGate(nil)
	if v := identity.RulesVerdictFor("member-owner", replyNotice("a1"), 10_000, false); !v.Present || !v.Allowed {
		t.Errorf("raw id only: verdict = %+v, want Present+Allowed (a1 all)", v)
	}
}

func TestNotifRulesPushNilStoreDisabled(t *testing.T) {
	var store *NotificationRulesStore
	if v := store.PushRulesVerdict("owner", replyNotice("a1"), 10_000, false); v.Present || v.Allowed {
		t.Errorf("nil store verdict = %+v, want zero", v)
	}
	if gate := store.PushRulesGate(nil); gate != nil {
		t.Errorf("nil store gate = %v, want nil (hook disabled)", gate)
	}
}
