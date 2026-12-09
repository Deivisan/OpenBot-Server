package daemon

import (
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// notif_rules_push_test.go covers the daemon half of the
// notification-rules push hook: the owner key mapping
// (pushNotificationRulesKeyFor) and the gate builder
// (newPushNotificationRulesGate) over a temp-dir rules store.

func TestNotifRulesPushKeyFor(t *testing.T) {
	acc := &fakePushAccount{} // OwnerID() == "owner-1"
	keyFor := pushNotificationRulesKeyFor(acc)
	if got := keyFor("owner-1"); got != teamapi.NotificationRulesOwnerKey {
		t.Errorf("owner id key = %q, want %q", got, teamapi.NotificationRulesOwnerKey)
	}
	if got := keyFor("member-2"); got != "member-2" {
		t.Errorf("other member key = %q, want identity", got)
	}
	if got := keyFor(""); got != "" {
		t.Errorf("empty member key = %q, want empty (never the owner key)", got)
	}
	if got := pushNotificationRulesKeyFor(nil)("owner-1"); got != "owner-1" {
		t.Errorf("nil account key = %q, want identity", got)
	}
}

func TestNotifRulesPushGateBuilder(t *testing.T) {
	acc := &fakePushAccount{}
	if gate := newPushNotificationRulesGate(nil, acc); gate != nil {
		t.Fatalf("nil store gate = %v, want nil (hook disabled)", gate)
	}

	store := &teamapi.NotificationRulesStore{
		Path: filepath.Join(t.TempDir(), teamapi.NotificationRulesFile),
	}
	gate := newPushNotificationRulesGate(store, acc)
	if gate == nil {
		t.Fatal("live store gate = nil, want a gate")
	}
	notice := push.Notice{Kind: push.KindReply, AgentID: "a1", ThreadID: "t1", Title: "Agent", Body: "done"}

	// No saved rules yet: pass-through (zero verdict).
	if v := gate.RulesVerdictFor("owner-1", notice, 10_000, false); v.Present {
		t.Fatalf("unsaved owner verdict = %+v, want zero (pass-through)", v)
	}

	// Rules saved under the owner key (the routes' local key) bite
	// for the owner's real membership id through the mapping.
	exception := teamapi.NotificationException{
		Scope: "agent", ID: "a1", Level: "nothing", Kinds: []string{},
		Devices: teamapi.NotificationDevices{Computer: true, Phone: true},
	}
	if _, _, err := store.SetException(teamapi.NotificationRulesOwnerKey, exception); err != nil {
		t.Fatalf("set owner rules: %v", err)
	}
	v := gate.RulesVerdictFor("owner-1", notice, 10_000, false)
	if !v.Present || v.Allowed {
		t.Errorf("owner verdict = %+v, want Present+suppressed", v)
	}
	// Another member is untouched by the owner's rules.
	if v := gate.RulesVerdictFor("member-2", notice, 10_000, false); v.Present {
		t.Errorf("other member verdict = %+v, want zero (pass-through)", v)
	}
}
