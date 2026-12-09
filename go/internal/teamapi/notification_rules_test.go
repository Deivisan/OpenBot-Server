package teamapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// notification_rules_test.go covers the pure evaluator and the file
// store (notification_rules.go). Route tests live in
// notification_rules_routes_test.go.

func ruleException(scope, id, level string, kinds []string) NotificationException {
	if kinds == nil {
		kinds = []string{}
	}
	return NotificationException{
		Scope: scope, ID: id, Level: level, Kinds: kinds,
		Devices: NotificationDevicesAll,
	}
}

func rulesWith(exceptions ...NotificationException) NotificationRules {
	rules := defaultNotificationRules()
	rules.Exceptions = exceptions
	return rules
}

func int64Ptr(value int64) *int64 { return &value }

func TestNotificationRulesAllow(t *testing.T) {
	now := int64(10_000)
	mutedAgent := ruleException("agent", "a1", "all", nil)
	mutedAgent.Mute = &NotificationMute{Until: int64Ptr(now + 1000)}
	expiredMute := ruleException("agent", "a1", "all", nil)
	expiredMute.Mute = &NotificationMute{Until: int64Ptr(now)}
	indefiniteMute := ruleException("server", "server", "all", nil)
	indefiniteMute.Mute = &NotificationMute{Until: nil}
	phoneOff := ruleException("agent", "a1", "all", nil)
	phoneOff.Devices.Phone = false
	channelPhoneOff := ruleException("channel", "c1", "default", nil)
	channelPhoneOff.Devices.Phone = false

	cases := []struct {
		name   string
		rules  NotificationRules
		target NotificationTarget
		device string
		hidden bool
		want   bool
	}{
		{"defaults allow reply on phone", defaultNotificationRules(), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, true},
		{"defaults allow thread on computer", defaultNotificationRules(), NotificationTarget{Kind: "thread", AgentID: "a1"}, "computer", false, true},
		{"server nothing blocks reply", rulesWith(ruleException("server", "server", "nothing", nil)), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, false},
		{"server nothing blocks input too", rulesWith(ruleException("server", "server", "nothing", nil)), NotificationTarget{Kind: "input", AgentID: "a1"}, "phone", false, false},
		{"agent needs-me allows input", rulesWith(ruleException("agent", "a1", "needs-me", nil)), NotificationTarget{Kind: "input", AgentID: "a1"}, "phone", false, true},
		{"agent needs-me blocks reply", rulesWith(ruleException("agent", "a1", "needs-me", nil)), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, false},
		{"agent default falls through to server nothing", rulesWith(
			ruleException("agent", "a1", "default", nil),
			ruleException("server", "server", "nothing", nil),
		), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, false},
		{"agent default falls through to defaults", rulesWith(
			ruleException("agent", "a1", "default", nil),
		), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, true},
		{"channel custom beats agent all", rulesWith(
			ruleException("channel", "c1", "custom", []string{"input"}),
			ruleException("agent", "a1", "all", nil),
		), NotificationTarget{Kind: "reply", AgentID: "a1", ChannelID: "c1"}, "phone", false, false},
		{"channel custom allows its kind", rulesWith(
			ruleException("channel", "c1", "custom", []string{"input"}),
			ruleException("agent", "a1", "all", nil),
		), NotificationTarget{Kind: "input", AgentID: "a1", ChannelID: "c1"}, "phone", false, true},
		{"custom empty kinds blocks", rulesWith(ruleException("agent", "a1", "custom", []string{})), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, false},
		{"phone off blocks phone", rulesWith(phoneOff), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, false},
		{"phone off still allows computer", rulesWith(phoneOff), NotificationTarget{Kind: "reply", AgentID: "a1"}, "computer", false, true},
		{"default-level channel phone off blocks phone", rulesWith(
			channelPhoneOff,
			ruleException("agent", "a1", "all", nil),
		), NotificationTarget{Kind: "reply", AgentID: "a1", ChannelID: "c1"}, "phone", false, false},
		{"active mute blocks reply", rulesWith(mutedAgent), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, false},
		{"active mute exempts input", rulesWith(mutedAgent), NotificationTarget{Kind: "input", AgentID: "a1"}, "phone", false, true},
		{"active mute exempts approval", rulesWith(mutedAgent), NotificationTarget{Kind: "approval", AgentID: "a1"}, "phone", false, true},
		{"mute expiring at now is inactive", rulesWith(expiredMute), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, true},
		{"indefinite mute blocks", rulesWith(indefiniteMute), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", false, false},
		{"unknown device is off", defaultNotificationRules(), NotificationTarget{Kind: "reply", AgentID: "a1"}, "tablet", false, false},
		{"hidden agent blocks reply without exception", defaultNotificationRules(), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", true, false},
		{"hidden agent allows needs-me kind", defaultNotificationRules(), NotificationTarget{Kind: "input", AgentID: "a1"}, "phone", true, true},
		{"hidden agent default exception still blocks reply", rulesWith(
			ruleException("agent", "a1", "default", nil),
		), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", true, false},
		{"hidden agent own custom allows reply", rulesWith(
			ruleException("agent", "a1", "custom", []string{"reply"}),
		), NotificationTarget{Kind: "reply", AgentID: "a1"}, "phone", true, true},
		{"hidden flag without agent target passes", defaultNotificationRules(), NotificationTarget{Kind: "reply"}, "phone", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NotificationRulesAllow(tc.rules, tc.target, tc.device, now, tc.hidden)
			if got != tc.want {
				t.Errorf("allow = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNotificationKindLevelTables(t *testing.T) {
	kindsCases := []struct {
		name  string
		level string
		want  []string
	}{
		{"all", "all", NotificationKinds},
		{"needs-me", "needs-me", NeedsMeNotificationKinds},
		{"nothing", "nothing", []string{}},
		{"default expands empty", "default", []string{}},
		{"custom expands empty", "custom", []string{}},
	}
	for _, tc := range kindsCases {
		t.Run("kindsForLevel/"+tc.name, func(t *testing.T) {
			got := KindsForLevel(tc.level)
			if len(got) != len(tc.want) {
				t.Fatalf("kinds = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("kinds[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
	levelCases := []struct {
		name  string
		kinds []string
		want  string
	}{
		{"update kind reads all", []string{"input", "reply"}, "all"},
		{"thread reads all", []string{"thread"}, "all"},
		{"needs-me only", []string{"input", "sign-in"}, "needs-me"},
		{"empty reads nothing", []string{}, "nothing"},
		{"unknown reads nothing", []string{"bogus"}, "nothing"},
	}
	for _, tc := range levelCases {
		t.Run("levelForKinds/"+tc.name, func(t *testing.T) {
			if got := LevelForKinds(tc.kinds); got != tc.want {
				t.Errorf("level = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNotificationRulesAwayAfterMS(t *testing.T) {
	rules := defaultNotificationRules()
	if ms, gated := NotificationRulesAwayAfterMS(rules); !gated || ms != 30000 {
		t.Errorf("defaults away = %d/%v, want 30000/true", ms, gated)
	}
	rules.Defaults.PhoneOnlyWhenAway = false
	rules.Defaults.AwayAfterSeconds = 300
	if ms, gated := NotificationRulesAwayAfterMS(rules); gated || ms != 0 {
		t.Errorf("not phone-only away = %d/%v, want 0/false", ms, gated)
	}
}

func TestNotificationRulesLegacyBridge(t *testing.T) {
	server := "needs-me"
	snapshot := &AgentNotificationLevelsSnapshot{
		Server: &server,
		Agents: []AgentNotificationLevelEntry{
			{AgentID: "a1", Level: "nothing"},
			{AgentID: "a2", Level: "all"},
		},
	}
	rules := NotificationRulesFromLegacy(snapshot)
	if rules.Saved {
		t.Fatalf("derived rules saved = true, want false")
	}
	if len(rules.Exceptions) != 3 {
		t.Fatalf("exceptions = %d, want 3 (%+v)", len(rules.Exceptions), rules.Exceptions)
	}
	if rules.Exceptions[0].Scope != "server" || rules.Exceptions[0].Level != "needs-me" {
		t.Errorf("first exception = %+v, want server needs-me", rules.Exceptions[0])
	}
	if rules.Exceptions[1].Scope != "agent" || rules.Exceptions[1].ID != "a1" || rules.Exceptions[1].Level != "nothing" {
		t.Errorf("second exception = %+v, want agent a1 nothing", rules.Exceptions[1])
	}
	if rules.Exceptions[2].ID != "a2" || rules.Exceptions[2].Level != "all" {
		t.Errorf("third exception = %+v, want agent a2 all", rules.Exceptions[2])
	}
	for _, exception := range rules.Exceptions {
		if !exception.Devices.Computer || !exception.Devices.Phone || exception.Mute != nil {
			t.Errorf("derived exception = %+v, want devices on, no mute", exception)
		}
	}
	// A server level of "all" adds no exception (the defaults already allow all).
	allServer := "all"
	derived := NotificationRulesFromLegacy(&AgentNotificationLevelsSnapshot{Server: &allServer, Agents: []AgentNotificationLevelEntry{}})
	if len(derived.Exceptions) != 0 {
		t.Errorf("all-server derived exceptions = %v, want none", derived.Exceptions)
	}
	if empty := NotificationRulesFromLegacy(nil); empty.Saved || len(empty.Exceptions) != 0 {
		t.Errorf("nil legacy = %+v, want unsaved defaults", empty)
	}

	// Back-projection: defaults kinds [input] read needs-me; the
	// server exception wins over the defaults when present; a
	// default-level agent drops out; custom [reply] reads all.
	back := rulesWith(
		ruleException("agent", "a1", "default", nil),
		ruleException("agent", "a2", "custom", []string{"reply"}),
		ruleException("agent", "a3", "nothing", nil),
	)
	back.Defaults.Kinds = []string{"input"}
	projected := LegacyLevelsFromNotificationRules(back)
	if projected.Server == nil || *projected.Server != "needs-me" {
		t.Errorf("projected server = %v, want needs-me", projected.Server)
	}
	if len(projected.Agents) != 2 || projected.Agents[0].AgentID != "a2" || projected.Agents[0].Level != "all" ||
		projected.Agents[1].AgentID != "a3" || projected.Agents[1].Level != "nothing" {
		t.Errorf("projected agents = %+v, want a2 all, a3 nothing", projected.Agents)
	}
	withServer := rulesWith(ruleException("server", "server", "all", nil))
	withServer.Defaults.Kinds = []string{"input"}
	if got := LegacyLevelsFromNotificationRules(withServer); got.Server == nil || *got.Server != "all" {
		t.Errorf("server exception projection = %v, want all", got.Server)
	}
}

func TestTargetForNotice(t *testing.T) {
	cases := []struct {
		name   string
		notice push.Notice
		want   string
	}{
		{"thread reply non-routine", push.Notice{Kind: push.KindReply, Thread: true, AgentID: "a1"}, "thread"},
		{"thread reply routine", push.Notice{Kind: push.KindReply, Thread: true, Routine: true, AgentID: "a1"}, "reply"},
		{"plain reply", push.Notice{Kind: push.KindReply, AgentID: "a1"}, "reply"},
		{"failed thread", push.Notice{Kind: push.KindFailed, Thread: true, AgentID: "a1"}, "failed"},
		{"input", push.Notice{Kind: push.KindInput, AgentID: "a1"}, "input"},
		{"approval", push.Notice{Kind: push.KindApproval, AgentID: "a1"}, "approval"},
		{"browser", push.Notice{Kind: push.KindBrowser, AgentID: "a1"}, "browser"},
		{"sign-in", push.Notice{Kind: push.KindSignIn, AgentID: "a1"}, "sign-in"},
		{"workflow", push.Notice{Kind: push.KindWorkflow}, "workflow"},
		{"unknown kind", push.Notice{Kind: push.Kind("bogus"), AgentID: "a1"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := TargetForNotice(tc.notice)
			if target.Kind != tc.want {
				t.Errorf("kind = %q, want %q", target.Kind, tc.want)
			}
			if target.AgentID != tc.notice.AgentID {
				t.Errorf("agentId = %q, want %q", target.AgentID, tc.notice.AgentID)
			}
			if target.ChannelID != "" {
				t.Errorf("channelId = %q, want empty (no channel producer)", target.ChannelID)
			}
		})
	}
}

func newRulesStore(t *testing.T) (*NotificationRulesStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), NotificationRulesFile)
	return &NotificationRulesStore{Path: path}, path
}

func TestNotificationRulesStoreDefaults(t *testing.T) {
	store, _ := newRulesStore(t)
	rules := store.Rules("owner")
	if rules.Saved {
		t.Fatalf("fresh rules saved = true, want false")
	}
	if rules.Defaults.PhoneOnlyWhenAway != true {
		t.Errorf("phoneOnlyWhenAway = false, want true (Bun default)")
	}
	if rules.Defaults.AwayAfterSeconds != 30 || rules.Defaults.UpdatedAt != 0 {
		t.Errorf("defaults = %+v, want away 30 updatedAt 0", rules.Defaults)
	}
	if len(rules.Defaults.Kinds) != len(NotificationKinds) {
		t.Errorf("kinds = %v, want all %d", rules.Defaults.Kinds, len(NotificationKinds))
	}
	if rules.Exceptions == nil || len(rules.Exceptions) != 0 {
		t.Errorf("exceptions = %v, want empty non-nil", rules.Exceptions)
	}
	if store.SavedRules("owner") != nil || store.MemberRules("owner") != nil {
		t.Errorf("saved rules = %v, want nil before any write", store.SavedRules("owner"))
	}
	if store.ThreadNoticeExempt("owner", map[string]bool{NotificationRulesCapability: true}) {
		t.Errorf("thread exempt without saved rules = true, want false")
	}
}

func TestNotificationRulesStoreSetDefaultsAndStale(t *testing.T) {
	store, path := newRulesStore(t)
	defaults := NotificationDefaults{
		Kinds: []string{"input", "reply"}, PhoneOnlyWhenAway: false,
		AwayAfterSeconds: 60, UpdatedAt: 100,
	}
	rules, changed, err := store.SetDefaults("owner", defaults)
	if err != nil || !changed || !rules.Saved {
		t.Fatalf("set defaults = changed %v saved %v err %v", changed, rules.Saved, err)
	}
	// Persisted under the Bun file shape and readable by a fresh store.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	var file struct {
		Version int                        `json:"version"`
		Members map[string]json.RawMessage `json:"members"`
	}
	if err := json.Unmarshal(raw, &file); err != nil || file.Version != 1 {
		t.Fatalf("file = err %v version %d, want version 1", err, file.Version)
	}
	if _, ok := file.Members["owner"]; !ok {
		t.Fatalf("members = %v, want owner entry", file.Members)
	}
	reloaded := (&NotificationRulesStore{Path: path}).Rules("owner")
	if !reloaded.Saved || len(reloaded.Defaults.Kinds) != 2 || reloaded.Defaults.UpdatedAt != 100 {
		t.Fatalf("reloaded = %+v, want saved kinds [input reply] updatedAt 100", reloaded)
	}
	// Stale write (older updatedAt) drops without a change.
	stale := defaults
	stale.Kinds = []string{"thread"}
	stale.UpdatedAt = 99
	rules, changed, err = store.SetDefaults("owner", stale)
	if err != nil || changed {
		t.Fatalf("stale set = changed %v err %v, want false/nil", changed, err)
	}
	if len(rules.Defaults.Kinds) != 2 || rules.Defaults.Kinds[1] != "reply" {
		t.Errorf("stale result kinds = %v, want unchanged [input reply]", rules.Defaults.Kinds)
	}
	// Equal updatedAt applies.
	equal := defaults
	equal.Kinds = []string{"thread"}
	rules, changed, err = store.SetDefaults("owner", equal)
	if err != nil || !changed || len(rules.Defaults.Kinds) != 1 || rules.Defaults.Kinds[0] != "thread" {
		t.Fatalf("equal set = %+v changed %v err %v, want thread applied", rules.Defaults, changed, err)
	}
	if saved := store.SavedRules("owner"); saved == nil || !saved.Saved {
		t.Fatalf("saved after writes = %v, want non-nil saved", saved)
	}
	if !store.ThreadNoticeExempt("owner", map[string]bool{NotificationRulesCapability: true}) {
		t.Errorf("thread exempt with saved rules = false, want true")
	}
	if store.ThreadNoticeExempt("owner", map[string]bool{}) {
		t.Errorf("thread exempt without capability = true, want false")
	}
}

func TestNotificationRulesStoreExceptions(t *testing.T) {
	store, _ := newRulesStore(t)
	if _, _, err := store.SetException("owner", ruleException("agent", "a1", "all", nil)); err != nil {
		t.Fatalf("set a1: %v", err)
	}
	if _, _, err := store.SetException("owner", ruleException("server", "server", "nothing", nil)); err != nil {
		t.Fatalf("set server: %v", err)
	}
	// Upserting a1 again replaces it and moves it to the end (the Bun put).
	rules, changed, err := store.SetException("owner", ruleException("agent", "a1", "needs-me", nil))
	if err != nil || !changed {
		t.Fatalf("upsert a1 = changed %v err %v", changed, err)
	}
	if len(rules.Exceptions) != 2 || rules.Exceptions[0].Scope != "server" || rules.Exceptions[1].ID != "a1" || rules.Exceptions[1].Level != "needs-me" {
		t.Fatalf("exceptions = %+v, want [server, a1 needs-me]", rules.Exceptions)
	}
	rules, _, err = store.RemoveException("owner", "agent", "a1")
	if err != nil || len(rules.Exceptions) != 1 || rules.Exceptions[0].Scope != "server" {
		t.Fatalf("after remove = %+v err %v, want [server]", rules.Exceptions, err)
	}
	// Removing an absent exception still marks the member saved.
	rules, changed, err = store.RemoveException("other", "agent", "ghost")
	if err != nil || !changed || !rules.Saved {
		t.Fatalf("absent remove = changed %v saved %v err %v, want true/true/nil", changed, rules.Saved, err)
	}
	if saved := store.SavedRules("other"); saved == nil {
		t.Errorf("absent-remove member saved = nil, want entry")
	}
	// RemoveMember drops the entry again.
	if err := store.RemoveMember("other"); err != nil {
		t.Fatalf("remove member: %v", err)
	}
	if store.SavedRules("other") != nil {
		t.Errorf("saved after remove member = %v, want nil", store.SavedRules("other"))
	}
}

func TestNotificationRulesStoreLimit(t *testing.T) {
	store, path := newRulesStore(t)
	exceptions := []NotificationException{ruleException("server", "server", "all", nil)}
	for i := 0; i < NotificationExceptionLimit; i++ {
		exceptions = append(exceptions, ruleException("agent", agentIDAt(i), "all", nil))
	}
	seed := notificationRulesFile{
		Version: 1,
		Members: map[string]notificationSavedRules{
			"owner": {Defaults: DefaultNotificationDefaults(), Exceptions: exceptions},
		},
	}
	raw, err := json.Marshal(seed)
	if err != nil {
		t.Fatalf("marshal seed: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write seed: %v", err)
	}
	rules := store.Rules("owner")
	if len(rules.Exceptions) != NotificationExceptionLimit {
		t.Fatalf("loaded exceptions = %d, want limit %d", len(rules.Exceptions), NotificationExceptionLimit)
	}
	if rules.Exceptions[0].Scope != "server" {
		t.Errorf("first exception = %+v, want server kept", rules.Exceptions[0])
	}
	if FindNotificationException(rules, "agent", agentIDAt(0)) != nil {
		t.Errorf("oldest agent exception kept, want dropped by limit")
	}
	rules, _, err = store.SetException("owner", ruleException("agent", agentIDAt(NotificationExceptionLimit), "all", nil))
	if err != nil {
		t.Fatalf("set over limit: %v", err)
	}
	if len(rules.Exceptions) != NotificationExceptionLimit {
		t.Fatalf("after set exceptions = %d, want limit", len(rules.Exceptions))
	}
	if FindNotificationException(rules, "agent", agentIDAt(1)) != nil {
		t.Errorf("second-oldest agent kept, want dropped next")
	}
	if FindNotificationException(rules, "server", "server") == nil {
		t.Errorf("server exception dropped, want kept")
	}
}

func agentIDAt(i int) string {
	return fmt.Sprintf("agent-%04d", i)
}

func TestNotificationRulesStoreCorruptAndLegacy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, NotificationRulesFile)
	store := &NotificationRulesStore{Path: path}
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	if rules := store.Rules("owner"); rules.Saved || len(rules.Exceptions) != 0 {
		t.Errorf("corrupt file rules = %+v, want unsaved defaults", rules)
	}
	// A wrong-version file also reads empty.
	if err := os.WriteFile(path, []byte(`{"version":2,"members":{}}`), 0o644); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	if rules := store.Rules("owner"); rules.Saved {
		t.Errorf("v2 file rules saved = true, want false")
	}
	// Legacy derivation: unsaved members read through the levels store.
	levels := &AgentNotificationLevelsStore{Path: filepath.Join(dir, AgentNotificationLevelsFile)}
	needsMe := "needs-me"
	nothing := "nothing"
	all := "all"
	if _, err := levels.SetServerNotificationLevel("owner", &needsMe); err != nil {
		t.Fatalf("levels server: %v", err)
	}
	if _, err := levels.SetAgentNotificationLevel("owner", "a1", &nothing); err != nil {
		t.Fatalf("levels a1: %v", err)
	}
	if _, err := levels.SetAgentNotificationLevel("owner", "a2", &all); err != nil {
		t.Fatalf("levels a2: %v", err)
	}
	store.Levels = levels
	rules := store.Rules("owner")
	if rules.Saved || len(rules.Exceptions) != 3 {
		t.Fatalf("legacy-derived = %+v, want unsaved [server needs-me, a1 nothing, a2 all]", rules)
	}
	// A rules mutation saves and projects back: the derived a2
	// exception carries into the saved entry, and a1 becomes "all"
	// via custom [reply]; the legacy snapshot mirrors both.
	if _, _, err := store.SetException("owner", ruleException("agent", "a1", "custom", []string{"reply"})); err != nil {
		t.Fatalf("set exception: %v", err)
	}
	snapshot := levels.Snapshot("owner", nil)
	if snapshot.Server == nil || *snapshot.Server != "needs-me" {
		t.Errorf("legacy server after replace = %v, want needs-me (server exception wins)", snapshot.Server)
	}
	if len(snapshot.Agents) != 2 || snapshot.Agents[0].AgentID != "a1" || snapshot.Agents[0].Level != "all" ||
		snapshot.Agents[1].AgentID != "a2" || snapshot.Agents[1].Level != "all" {
		t.Errorf("legacy agents after replace = %+v, want [a1 all, a2 all]", snapshot.Agents)
	}
	if saved := store.SavedRules("owner"); saved == nil || !saved.Saved {
		t.Errorf("saved after mutation = %v, want saved entry", saved)
	}
}
