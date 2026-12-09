package teamapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// notificationRulesFixture builds a router over the SQL fixture
// store (agent a1) with the notification-rules surface wired into a
// temp userData dir. visibleChannels is the mutable channel
// visibility set the deps closure reads.
func notificationRulesFixture(t *testing.T) (*Router, *NotificationRulesStore, *map[string]bool, *[]string) {
	t.Helper()
	sqlStore, _ := sqlStoreFixture(t)
	dir := t.TempDir()
	visible := map[string]bool{}
	var changed []string
	router := NewRouter(sqlStore, "test")
	store := router.WithNotificationRules(NotificationRulesDeps{
		Store: sqlStore,
		Dir:   dir,
		VisibleChannels: func(memberID string) map[string]bool {
			return visible
		},
		OnChanged: func(memberID string, rules NotificationRules) {
			changed = append(changed, memberID)
		},
	})
	if store == nil {
		t.Fatalf("WithNotificationRules returned nil store")
	}
	return router, store, &visible, &changed
}

func dispatchRules(t *testing.T, router *Router, path, body string) NotificationRules {
	t.Helper()
	res := dispatchJSON(t, router, "POST", path, body)
	if res.Status != 200 {
		t.Fatalf("POST %s status = %d, want 200 (%v)", path, res.Status, res.Body)
	}
	return decodeMemoryBody[NotificationRules](t, res)
}

func TestNotificationRulesReadDefaults(t *testing.T) {
	router, _, _, changed := notificationRulesFixture(t)
	res := dispatchJSON(t, router, "POST", "/v1/notification-rules", `{}`)
	if res.Status != 200 {
		t.Fatalf("read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	rules := decodeMemoryBody[NotificationRules](t, res)
	if rules.Saved || rules.Defaults.PhoneOnlyWhenAway != true || rules.Defaults.AwayAfterSeconds != 30 || rules.Defaults.UpdatedAt != 0 {
		t.Fatalf("read = %+v, want unsaved Bun defaults", rules)
	}
	if len(rules.Defaults.Kinds) != len(NotificationKinds) {
		t.Fatalf("kinds = %v, want all %d", rules.Defaults.Kinds, len(NotificationKinds))
	}
	raw, _ := json.Marshal(res.Body)
	if !strings.Contains(string(raw), `"exceptions":[]`) {
		t.Errorf("wire = %s, want exceptions [] not null", raw)
	}
	if len(*changed) != 0 {
		t.Errorf("changed = %v, want no hook on read", *changed)
	}
	// Empty body also reads (the codec's empty body).
	if res := dispatchJSON(t, router, "POST", "/v1/notification-rules", ""); res.Status != 200 {
		t.Errorf("empty-body read status = %d, want 200", res.Status)
	}
}

func TestNotificationRulesCRUD(t *testing.T) {
	router, _, _, changed := notificationRulesFixture(t)

	rules := dispatchRules(t, router, "/v1/notification-rules/defaults",
		`{"defaults":{"kinds":["input","reply"],"phoneOnlyWhenAway":false,"awayAfterSeconds":60,"updatedAt":7}}`)
	if !rules.Saved || len(rules.Defaults.Kinds) != 2 || rules.Defaults.AwayAfterSeconds != 60 {
		t.Fatalf("defaults set = %+v, want saved kinds [input reply] away 60", rules)
	}

	rules = dispatchRules(t, router, "/v1/notification-rules/exception",
		`{"exception":{"scope":"agent","id":"a1","level":"custom","kinds":["input"],"devices":{"computer":true,"phone":true},"mute":null}}`)
	if len(rules.Exceptions) != 1 || rules.Exceptions[0].Level != "custom" {
		t.Fatalf("exception set = %+v, want one custom agent exception", rules.Exceptions)
	}

	// Upsert by scope+id replaces in place (one entry, new level).
	rules = dispatchRules(t, router, "/v1/notification-rules/exception",
		`{"exception":{"scope":"agent","id":"a1","level":"needs-me","kinds":[],"devices":{"computer":true,"phone":false},"mute":{"until":null}}}`)
	if len(rules.Exceptions) != 1 || rules.Exceptions[0].Level != "needs-me" || rules.Exceptions[0].Devices.Phone {
		t.Fatalf("upsert = %+v, want one needs-me phone-off exception", rules.Exceptions)
	}
	if rules.Exceptions[0].Mute == nil {
		t.Fatalf("mute = nil, want {until:null} preserved")
	}

	rules = dispatchRules(t, router, "/v1/notification-rules/exception",
		`{"exception":{"scope":"server","id":"server","level":"nothing","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`)
	if len(rules.Exceptions) != 2 {
		t.Fatalf("server exception = %+v, want two exceptions", rules.Exceptions)
	}

	rules = dispatchRules(t, router, "/v1/notification-rules/exception/remove", `{"scope":"agent","id":"a1"}`)
	if len(rules.Exceptions) != 1 || rules.Exceptions[0].Scope != "server" {
		t.Fatalf("after remove = %+v, want [server]", rules.Exceptions)
	}

	// Five writes fired the hook: defaults, custom exception,
	// needs-me upsert, server exception, remove.
	if len(*changed) != 5 {
		t.Fatalf("changed = %v, want 5 writes", *changed)
	}
	for _, member := range *changed {
		if member != "owner" {
			t.Errorf("changed member = %q, want owner (local socket)", member)
		}
	}

	// Stale defaults (older updatedAt) answered unchanged, no hook.
	rules = dispatchRules(t, router, "/v1/notification-rules/defaults",
		`{"defaults":{"kinds":["thread"],"phoneOnlyWhenAway":true,"awayAfterSeconds":30,"updatedAt":3}}`)
	if len(rules.Defaults.Kinds) != 2 || rules.Defaults.Kinds[1] != "reply" {
		t.Fatalf("stale defaults kinds = %v, want unchanged [input reply]", rules.Defaults.Kinds)
	}
	if len(*changed) != 5 {
		t.Fatalf("changed after stale = %v, want still 5", *changed)
	}
}

func TestNotificationRulesKindsNormalization(t *testing.T) {
	router, _, _, _ := notificationRulesFixture(t)
	rules := dispatchRules(t, router, "/v1/notification-rules/defaults",
		`{"defaults":{"kinds":["bogus","reply","reply",3,"input"],"phoneOnlyWhenAway":true,"awayAfterSeconds":30,"updatedAt":1}}`)
	want := []string{"input", "reply"}
	if len(rules.Defaults.Kinds) != len(want) {
		t.Fatalf("kinds = %v, want canonical %v", rules.Defaults.Kinds, want)
	}
	for i := range want {
		if rules.Defaults.Kinds[i] != want[i] {
			t.Fatalf("kinds = %v, want canonical %v", rules.Defaults.Kinds, want)
		}
	}
}

func TestNotificationRulesValidation(t *testing.T) {
	router, _, _, changed := notificationRulesFixture(t)
	manyKinds, _ := json.Marshal(map[string]any{
		"defaults": map[string]any{
			"kinds": func() []string {
				out := make([]string, 65)
				for i := range out {
					out[i] = "input"
				}
				return out
			}(),
			"phoneOnlyWhenAway": true, "awayAfterSeconds": 30, "updatedAt": 1,
		},
	})
	astralID, _ := json.Marshal(map[string]any{
		"exception": map[string]any{
			"scope": "agent", "id": strings.Repeat("\U0001F600", 65), "level": "all",
			"kinds": []string{}, "devices": map[string]bool{"computer": true, "phone": true}, "mute": nil,
		},
	})
	cases := []struct {
		name string
		path string
		body string
	}{
		{"read with extra key", "/v1/notification-rules", `{"x":1}`},
		{"defaults extra outer key", "/v1/notification-rules/defaults", `{"defaults":{"kinds":[],"phoneOnlyWhenAway":true,"awayAfterSeconds":30,"updatedAt":1},"extra":1}`},
		{"defaults missing updatedAt", "/v1/notification-rules/defaults", `{"defaults":{"kinds":[],"phoneOnlyWhenAway":true,"awayAfterSeconds":30}}`},
		{"defaults away not a choice", "/v1/notification-rules/defaults", `{"defaults":{"kinds":[],"phoneOnlyWhenAway":true,"awayAfterSeconds":31,"updatedAt":1}}`},
		{"defaults away fractional", "/v1/notification-rules/defaults", `{"defaults":{"kinds":[],"phoneOnlyWhenAway":true,"awayAfterSeconds":30.5,"updatedAt":1}}`},
		{"defaults away string", "/v1/notification-rules/defaults", `{"defaults":{"kinds":[],"phoneOnlyWhenAway":true,"awayAfterSeconds":"30","updatedAt":1}}`},
		{"defaults kinds over 64", "/v1/notification-rules/defaults", string(manyKinds)},
		{"defaults kinds not array", "/v1/notification-rules/defaults", `{"defaults":{"kinds":"input","phoneOnlyWhenAway":true,"awayAfterSeconds":30,"updatedAt":1}}`},
		{"defaults phoneOnly string", "/v1/notification-rules/defaults", `{"defaults":{"kinds":[],"phoneOnlyWhenAway":"yes","awayAfterSeconds":30,"updatedAt":1}}`},
		{"exception extra outer key", "/v1/notification-rules/exception", `{"exception":{"scope":"agent","id":"a1","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":null},"extra":1}`},
		{"exception bad level", "/v1/notification-rules/exception", `{"exception":{"scope":"agent","id":"a1","level":"loud","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`},
		{"exception bad scope", "/v1/notification-rules/exception", `{"exception":{"scope":"room","id":"a1","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`},
		{"exception empty id", "/v1/notification-rules/exception", `{"exception":{"scope":"agent","id":"","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`},
		{"exception id over 128 utf16", "/v1/notification-rules/exception", string(astralID)},
		{"exception server id not server", "/v1/notification-rules/exception", `{"exception":{"scope":"server","id":"a1","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`},
		{"exception devices missing phone", "/v1/notification-rules/exception", `{"exception":{"scope":"agent","id":"a1","level":"all","kinds":[],"devices":{"computer":true},"mute":null}}`},
		{"exception mute until zero", "/v1/notification-rules/exception", `{"exception":{"scope":"agent","id":"a1","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":{"until":0}}}`},
		{"exception mute missing until", "/v1/notification-rules/exception", `{"exception":{"scope":"agent","id":"a1","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":{}}}`},
		{"remove extra key", "/v1/notification-rules/exception/remove", `{"scope":"agent","id":"a1","extra":1}`},
		{"remove missing id", "/v1/notification-rules/exception/remove", `{"scope":"agent"}`},
		{"remove bad scope", "/v1/notification-rules/exception/remove", `{"scope":"room","id":"a1"}`},
		{"remove server wrong id", "/v1/notification-rules/exception/remove", `{"scope":"server","id":"a1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 400 {
				t.Errorf("status = %d, want 400 (%v)", res.Status, res.Body)
			}
		})
	}
	if len(*changed) != 0 {
		t.Errorf("changed = %v, want no hook from rejected writes", *changed)
	}
}

func TestNotificationRulesVisibility(t *testing.T) {
	router, store, visible, _ := notificationRulesFixture(t)

	// Unknown agent on set: 404 (Bun requireVisibleTarget existence).
	res := dispatchJSON(t, router, "POST", "/v1/notification-rules/exception",
		`{"exception":{"scope":"agent","id":"ghost","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`)
	if res.Status != 404 {
		t.Errorf("ghost agent set status = %d, want 404 (%v)", res.Status, res.Body)
	}
	// Invisible channel on set: 404.
	res = dispatchJSON(t, router, "POST", "/v1/notification-rules/exception",
		`{"exception":{"scope":"channel","id":"c1","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`)
	if res.Status != 404 {
		t.Errorf("invisible channel set status = %d, want 404 (%v)", res.Status, res.Body)
	}
	// Visible channel sets fine.
	(*visible)["c1"] = true
	rules := dispatchRules(t, router, "/v1/notification-rules/exception",
		`{"exception":{"scope":"channel","id":"c1","level":"all","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`)
	if len(rules.Exceptions) != 1 {
		t.Fatalf("channel set = %+v, want one exception", rules.Exceptions)
	}
	// Hiding the channel filters it from reads (stored entry stays).
	delete(*visible, "c1")
	rules = dispatchRules(t, router, "/v1/notification-rules", `{}`)
	if len(rules.Exceptions) != 0 {
		t.Errorf("read with invisible channel = %+v, want filtered empty", rules.Exceptions)
	}
	if saved := store.SavedRules("owner"); saved == nil || len(saved.Exceptions) != 1 {
		t.Errorf("stored = %v, want channel exception still stored", saved)
	}
	// Remove on an invisible channel: 404. Remove on an unknown
	// agent (not hidden): 200 no-op (Bun checks existence only on set).
	if res := dispatchJSON(t, router, "POST", "/v1/notification-rules/exception/remove", `{"scope":"channel","id":"c1"}`); res.Status != 404 {
		t.Errorf("invisible channel remove status = %d, want 404", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/notification-rules/exception/remove", `{"scope":"agent","id":"ghost"}`); res.Status != 200 {
		t.Errorf("unknown agent remove status = %d, want 200 (%v)", res.Status, res.Body)
	}

	// Hidden agent: set 404, remove 404, reads filter stored exceptions.
	sqlStore, _ := sqlStoreFixture(t)
	hiddenRouter := NewRouter(sqlStore, "test")
	hiddenRouter.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	hiddenStore := hiddenRouter.WithNotificationRules(NotificationRulesDeps{
		Store: sqlStore, Dir: t.TempDir(),
	})
	if _, _, err := hiddenStore.SetException("owner", ruleException("agent", "a1", "all", nil)); err != nil {
		t.Fatalf("seed hidden exception: %v", err)
	}
	res = dispatchJSON(t, hiddenRouter, "POST", "/v1/notification-rules/exception",
		`{"exception":{"scope":"agent","id":"a1","level":"nothing","kinds":[],"devices":{"computer":true,"phone":true},"mute":null}}`)
	if res.Status != 404 {
		t.Errorf("hidden agent set status = %d, want 404 (%v)", res.Status, res.Body)
	}
	if res := dispatchJSON(t, hiddenRouter, "POST", "/v1/notification-rules/exception/remove", `{"scope":"agent","id":"a1"}`); res.Status != 404 {
		t.Errorf("hidden agent remove status = %d, want 404", res.Status)
	}
	rules = dispatchRules(t, hiddenRouter, "/v1/notification-rules", `{}`)
	if len(rules.Exceptions) != 0 {
		t.Errorf("hidden read exceptions = %+v, want filtered empty", rules.Exceptions)
	}
	if saved := hiddenStore.SavedRules("owner"); saved == nil || len(saved.Exceptions) != 1 {
		t.Errorf("hidden stored = %v, want exception still stored", saved)
	}
}

func TestNotificationRulesAnnouncePolicy(t *testing.T) {
	router, _, _, _ := notificationRulesFixture(t)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The push gate consults the rules now, so the capability is
	// announced with the store (announce-com-producer).
	announced := false
	for _, name := range router.Capabilities() {
		if name == NotificationRulesCapability {
			announced = true
		}
	}
	if !announced {
		t.Fatalf("capabilities %v: want %s announced with the store wired to push", router.Capabilities(), NotificationRulesCapability)
	}
	// The routes still answer (served, like the Rust headless host).
	if res := dispatchJSON(t, router, "POST", "/v1/notification-rules", `{}`); res.Status != 200 {
		t.Fatalf("read status = %d, want 200 served-unannounced", res.Status)
	}
	// A second attach is a no-op returning nil.
	if again := router.WithNotificationRules(NotificationRulesDeps{Dir: t.TempDir()}); again != nil {
		t.Errorf("second attach = %v, want nil", again)
	}
}

func TestNotificationRulesUnwired(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	bare := NewRouter(sqlStore, "test")
	if res := dispatchJSON(t, bare, "POST", "/v1/notification-rules", `{}`); res.Status != 404 {
		t.Errorf("unattached read status = %d, want 404", res.Status)
	}
	unwired := NewRouter(sqlStore, "test")
	if store := unwired.WithNotificationRules(NotificationRulesDeps{}); store != nil {
		t.Fatalf("no-path attach store = %v, want nil", store)
	}
	if res := dispatchJSON(t, unwired, "POST", "/v1/notification-rules", `{}`); res.Status != 400 {
		t.Errorf("no-path read status = %d, want 400 unsupported (%v)", res.Status, res.Body)
	}
	if err := unwired.Validate(); err != nil {
		t.Fatalf("Validate unwired: %v", err)
	}
}
