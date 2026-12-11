package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// --- fixtures --------------------------------------------------------------------

func accessDefaultsFixture(t *testing.T) (*Router, *SQLStore, string) {
	t.Helper()
	sqlStore, _ := sqlStoreFixture(t)
	dir := t.TempDir()
	var revisions []int
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentAccessDefaults(AgentAccessDefaultsDeps{
		Settings:             sqlStore,
		Dir:                  dir,
		OnAgentAccessChanged: func(revision int) { revisions = append(revisions, revision) },
	})
	want := []string{
		AgentAccessCapability, AgentDefaultsCapability, AgentNewChatCapability,
		AgentPlanCardCapability, AgentHostSettingsCapability, AgentAdminCapability,
		AgentPendingRuntimeCapability,
	}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for _, name := range want {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("capabilities %v: %s not announced", router.Capabilities(), name)
		}
	}
	for _, name := range []string{AgentModelInputsCapability, AgentUpdateCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("capabilities %v: %s announced without its seam", router.Capabilities(), name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAgentAccessDefaults: %v", err)
	}
	return router, sqlStore, dir
}

func addAgentRow(t *testing.T, router *Router, sqlStore *SQLStore, agentID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := sqlStore.db.Exec(ctx,
		`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		 VALUES (?, ?, 'opencode', '2026-12-08T00:00:00Z', ?, 2)`,
		agentID, "th-"+agentID, `{"id":"`+agentID+`"}`); err != nil {
		t.Fatalf("insert agent %s: %v", agentID, err)
	}
}

type wireDefaultsOverview struct {
	Defaults        AgentDefaults            `json:"defaults"`
	BusyMessageMode string                   `json:"busyMessageMode"`
	Agents          []agentDefaultsAgentWire `json:"agents"`
}

func readDefaultsOverview(t *testing.T, router *Router) wireDefaultsOverview {
	t.Helper()
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults", `{}`)
	if res.Status != 200 {
		t.Fatalf("defaults read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[wireDefaultsOverview](t, res)
}

// --- agent-defaults-v1 --------------------------------------------------------------

func TestAgentDefaultsOverviewDefaultsAndUpdate(t *testing.T) {
	router, sqlStore, _ := accessDefaultsFixture(t)
	addAgentRow(t, router, sqlStore, "a2")

	overview := readDefaultsOverview(t, router)
	if overview.Defaults.AllowAutomation || overview.Defaults.AllowNewChat ||
		overview.Defaults.QuickAcknowledgement || overview.Defaults.CommitCoAuthor != true {
		t.Fatalf("default bools = %+v, want false/false/false/true", overview.Defaults)
	}
	if overview.Defaults.PlanStartAfterMs == nil || *overview.Defaults.PlanStartAfterMs != 10_000 {
		t.Fatalf("default planStartAfterMs = %v, want 10000", overview.Defaults.PlanStartAfterMs)
	}
	if overview.Defaults.AutomationRunsPerHour != 30 {
		t.Fatalf("default automationRunsPerHour = %d, want 30", overview.Defaults.AutomationRunsPerHour)
	}
	if overview.BusyMessageMode != "steer" {
		t.Fatalf("default busyMessageMode = %q, want steer", overview.BusyMessageMode)
	}
	if len(overview.Agents) != 2 {
		t.Fatalf("overview agents = %+v, want a1+a2", overview.Agents)
	}
	for _, agent := range overview.Agents {
		if agent.AllowAutomation != nil || agent.AllowNewChat != nil ||
			agent.QuickAcknowledgement != nil || agent.BusyMessageMode != nil {
			t.Fatalf("overview agent %s own values = %+v, want all null", agent.AgentID, agent)
		}
	}

	// Partial update merges.
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/update",
		`{"allowNewChat":true,"busyMessageMode":"queue","planStartAfterMs":null,"automationRunsPerHour":5}`)
	if res.Status != 200 {
		t.Fatalf("defaults update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[wireDefaultsOverview](t, res)
	if !got.Defaults.AllowNewChat || got.BusyMessageMode != "queue" ||
		got.Defaults.PlanStartAfterMs != nil || got.Defaults.AutomationRunsPerHour != 5 ||
		got.Defaults.CommitCoAuthor != true {
		t.Fatalf("defaults after update = %+v busy=%q, want merged update", got.Defaults, got.BusyMessageMode)
	}
	if again := readDefaultsOverview(t, router); !again.Defaults.AllowNewChat || again.BusyMessageMode != "queue" {
		t.Fatalf("defaults after re-read = %+v busy=%q, want persisted", again.Defaults, again.BusyMessageMode)
	}

	// Empty update is a no-op success.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/update", `{}`); res.Status != 200 {
		t.Fatalf("empty defaults update status = %d, want 200", res.Status)
	}

	// Invalid values: 400 each, nothing changes.
	invalids := []string{
		`{"planStartAfterMs":4000}`,       // below min
		`{"planStartAfterMs":5500}`,       // not a multiple of 1000
		`{"planStartAfterMs":-10000}`,     // negative
		`{"automationRunsPerHour":0}`,     // below min
		`{"automationRunsPerHour":10001}`, // above max
		`{"automationRunsPerHour":2.5}`,   // non-integral
		`{"busyMessageMode":"sideways"}`,  // unknown mode
		`{"allowNewChat":"yes"}`,          // non-bool
		`{"unknownKey":1}`,                // unknown key (house strictness)
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/update", body); res.Status != 400 {
			t.Errorf("defaults update %s status = %d, want 400", body, res.Status)
		}
	}
	if again := readDefaultsOverview(t, router); !again.Defaults.AllowNewChat || again.Defaults.AutomationRunsPerHour != 5 {
		t.Fatalf("defaults after invalid updates = %+v, want unchanged", again.Defaults)
	}

	// Admin-only.
	ctx := context.Background()
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/agents/defaults/update",
		memberPeer("member"), json.RawMessage(`{"allowNewChat":false}`)); res.Status != 403 {
		t.Fatalf("member defaults update status = %d, want 403", res.Status)
	}
}

func TestAgentDefaultsChoiceRoundTrip(t *testing.T) {
	router, sqlStore, _ := accessDefaultsFixture(t)
	addAgentRow(t, router, sqlStore, "a2")

	// on: own flag set.
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/choice",
		`{"agentIds":["a1","a2"],"setting":"allowNewChat","choice":"on"}`)
	if res.Status != 200 {
		t.Fatalf("choice on status = %d, want 200 (%v)", res.Status, res.Body)
	}
	overview := decodeMemoryBody[wireDefaultsOverview](t, res)
	for _, agent := range overview.Agents {
		if agent.AllowNewChat == nil || !*agent.AllowNewChat {
			t.Fatalf("agent %s allowNewChat after on = %v, want true", agent.AgentID, agent.AllowNewChat)
		}
	}

	// off for a1 only.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/choice",
		`{"agentIds":["a1"],"setting":"allowNewChat","choice":"off"}`)
	if res.Status != 200 {
		t.Fatalf("choice off status = %d, want 200", res.Status)
	}
	overview = decodeMemoryBody[wireDefaultsOverview](t, res)
	if overview.Agents[0].AllowNewChat == nil || *overview.Agents[0].AllowNewChat {
		t.Fatalf("a1 allowNewChat after off = %v, want false", overview.Agents[0].AllowNewChat)
	}
	if overview.Agents[1].AllowNewChat == nil || !*overview.Agents[1].AllowNewChat {
		t.Fatalf("a2 allowNewChat after a1 off = %v, want still true", overview.Agents[1].AllowNewChat)
	}

	// busyMessageMode: on=steer, off=queue, default=null (own cleared).
	for _, tc := range []struct {
		choice string
		want   *string
	}{
		{"on", strPtr("steer")},
		{"off", strPtr("queue")},
		{"default", nil},
	} {
		body := `{"agentIds":["a1"],"setting":"busyMessageMode","choice":"` + tc.choice + `"}`
		res = dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/choice", body)
		if res.Status != 200 {
			t.Fatalf("choice busy %s status = %d, want 200", tc.choice, res.Status)
		}
		overview = decodeMemoryBody[wireDefaultsOverview](t, res)
		got := overview.Agents[0].BusyMessageMode
		if (got == nil) != (tc.want == nil) || (got != nil && tc.want != nil && *got != *tc.want) {
			t.Fatalf("a1 busyMessageMode after choice %s = %v, want %v", tc.choice, got, tc.want)
		}
	}

	// default clears the bool own flag too.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/choice",
		`{"agentIds":["a1"],"setting":"allowNewChat","choice":"default"}`)
	if res.Status != 200 {
		t.Fatalf("choice default status = %d, want 200", res.Status)
	}
	if got := decodeMemoryBody[wireDefaultsOverview](t, res).Agents[0].AllowNewChat; got != nil {
		t.Fatalf("a1 allowNewChat after default = %v, want null (key cleared)", *got)
	}

	// Invalid choice/setting/agent and ghost: 400/400/400/404, no writes.
	invalids := []string{
		`{"agentIds":["a1"],"setting":"nope","choice":"on"}`,
		`{"agentIds":["a1"],"setting":"allowNewChat","choice":"maybe"}`,
		`{"agentIds":["a1"],"setting":"allowNewChat"}`,
		`{"agentIds":"a1","setting":"allowNewChat","choice":"on"}`,
		`{"agentIds":["` + strings.Repeat("a", 129) + `"],"setting":"allowNewChat","choice":"on"}`,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/choice", body); res.Status != 400 {
			t.Errorf("choice %s status = %d, want 400", body, res.Status)
		}
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/choice",
		`{"agentIds":["a1","ghost"],"setting":"allowNewChat","choice":"on"}`); res.Status != 404 {
		t.Fatalf("choice with ghost status = %d, want 404", res.Status)
	}
	// The ghost aborted the batch: a1's own flag is still cleared.
	if got := readDefaultsOverview(t, router).Agents[0].AllowNewChat; got != nil {
		t.Fatalf("a1 allowNewChat after ghost batch = %v, want still null", *got)
	}
}

// (strPtr is defined by message_delete_test.go, same package.)

// --- agent-new-chat-v1 / agent-plan-card-v1 ------------------------------------------

func TestAgentNewChatEffectiveAndOwn(t *testing.T) {
	router, _, _ := accessDefaultsFixture(t)

	read := func() bool {
		t.Helper()
		res := dispatchJSON(t, router, "POST", "/v1/admin/agents/new-chat", `{"agentId":"a1"}`)
		if res.Status != 200 {
			t.Fatalf("new-chat read status = %d, want 200 (%v)", res.Status, res.Body)
		}
		var body struct {
			AllowNewChat bool `json:"allowNewChat"`
		}
		_ = json.Unmarshal(mustJSON(t, res.Body), &body)
		return body.AllowNewChat
	}

	// Default: host default false.
	if read() {
		t.Fatal("new-chat default = true, want false (host default)")
	}
	// Own true wins.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/new-chat/update",
		`{"agentId":"a1","allowNewChat":true}`); res.Status != 200 {
		t.Fatalf("new-chat update status = %d, want 200", res.Status)
	}
	if !read() {
		t.Fatal("new-chat after own true = false, want true")
	}
	// Host default flips to true; own false still wins over it.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/update",
		`{"allowNewChat":true}`); res.Status != 200 {
		t.Fatalf("defaults update status = %d, want 200", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/new-chat/update",
		`{"agentId":"a1","allowNewChat":false}`); res.Status != 200 {
		t.Fatalf("new-chat own false status = %d, want 200", res.Status)
	}
	if read() {
		t.Fatal("new-chat with own false under default true = true, want false")
	}
	// Clearing the own flag (choice default) falls back to the host default.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/choice",
		`{"agentIds":["a1"],"setting":"allowNewChat","choice":"default"}`); res.Status != 200 {
		t.Fatalf("choice default status = %d, want 200", res.Status)
	}
	if !read() {
		t.Fatal("new-chat after own cleared = false, want true (host default)")
	}

	// Plan card mirrors with quickAcknowledgement (host default false).
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/plan-card", `{"agentId":"a1"}`)
	var plan struct {
		QuickAcknowledgement bool `json:"quickAcknowledgement"`
	}
	_ = json.Unmarshal(mustJSON(t, res.Body), &plan)
	if res.Status != 200 || plan.QuickAcknowledgement {
		t.Fatalf("plan-card default status=%d value=%v, want 200/false", res.Status, plan.QuickAcknowledgement)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/plan-card/update",
		`{"agentId":"a1","quickAcknowledgement":true}`); res.Status != 200 {
		t.Fatalf("plan-card update status = %d, want 200", res.Status)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/plan-card", `{"agentId":"a1"}`)
	_ = json.Unmarshal(mustJSON(t, res.Body), &plan)
	if !plan.QuickAcknowledgement {
		t.Fatal("plan-card after update = false, want true")
	}

	// Validation + ghost + admin gate.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/new-chat/update",
		`{"agentId":"a1","allowNewChat":"yes"}`); res.Status != 400 {
		t.Fatalf("new-chat non-bool status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/new-chat", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("new-chat ghost status = %d, want 404", res.Status)
	}
	ctx := context.Background()
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/agents/new-chat/update",
		memberPeer("member"), json.RawMessage(`{"agentId":"a1","allowNewChat":true}`)); res.Status != 403 {
		t.Fatalf("member new-chat update status = %d, want 403", res.Status)
	}
}

func mustJSON(t *testing.T, body any) []byte {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return encoded
}

// --- agent-host-settings-v1 -----------------------------------------------------------

type wireHostSettings struct {
	ComputerUse            bool    `json:"computerUse"`
	AllowAutomation        bool    `json:"allowAutomation"`
	BusyMessageMode        *string `json:"busyMessageMode"`
	DefaultBusyMessageMode string  `json:"defaultBusyMessageMode"`
}

func TestAgentHostSettingsRoundTrip(t *testing.T) {
	router, _, _ := accessDefaultsFixture(t)

	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/host-settings", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("host-settings read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[wireHostSettings](t, res)
	if !got.ComputerUse || got.AllowAutomation || got.BusyMessageMode != nil ||
		got.DefaultBusyMessageMode != "steer" {
		t.Fatalf("host-settings default = %+v, want computerUse true, allowAutomation false, busy null, default steer", got)
	}

	// Partial update: computerUse off, busy queue; allowAutomation
	// stays effective-false.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/host-settings/update",
		`{"agentId":"a1","computerUse":false,"busyMessageMode":"queue"}`)
	if res.Status != 200 {
		t.Fatalf("host-settings update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got = decodeMemoryBody[wireHostSettings](t, res)
	if got.ComputerUse || got.BusyMessageMode == nil || *got.BusyMessageMode != "queue" {
		t.Fatalf("host-settings after update = %+v, want computerUse false, busy queue", got)
	}

	// Null busy clears the own mode; allowAutomation own true wins.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/host-settings/update",
		`{"agentId":"a1","busyMessageMode":null,"allowAutomation":true}`)
	if res.Status != 200 {
		t.Fatalf("host-settings second update status = %d, want 200", res.Status)
	}
	got = decodeMemoryBody[wireHostSettings](t, res)
	if got.BusyMessageMode != nil || !got.AllowAutomation {
		t.Fatalf("host-settings after clear = %+v, want busy null, allowAutomation true", got)
	}

	// Changing the host busy default reflects in defaultBusyMessageMode.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/defaults/update",
		`{"busyMessageMode":"queue"}`); res.Status != 200 {
		t.Fatalf("defaults busy update status = %d, want 200", res.Status)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/host-settings", `{"agentId":"a1"}`)
	if got := decodeMemoryBody[wireHostSettings](t, res); got.DefaultBusyMessageMode != "queue" {
		t.Fatalf("defaultBusyMessageMode = %q, want queue (host default)", got.DefaultBusyMessageMode)
	}

	// Invalid mode / ghost.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/host-settings/update",
		`{"agentId":"a1","busyMessageMode":"pause"}`); res.Status != 400 {
		t.Fatalf("host-settings bad busy status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/host-settings", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("host-settings ghost status = %d, want 404", res.Status)
	}
}

// --- agent-admin-v1 -------------------------------------------------------------------

type wireAdminSettings struct {
	Access            string `json:"access"`
	AutoApprove       bool   `json:"autoApprove"`
	AutoApproveLocked bool   `json:"autoApproveLocked"`
}

func TestAgentAdminSettingsRoundTrip(t *testing.T) {
	router, _, _ := accessDefaultsFixture(t)

	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/settings", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("admin settings read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[wireAdminSettings](t, res)
	if got.Access != "full" || !got.AutoApprove || got.AutoApproveLocked {
		t.Fatalf("admin settings default = %+v, want full/true/false", got)
	}

	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/settings/update",
		`{"agentId":"a1","access":"workspace","autoApprove":false}`)
	if res.Status != 200 {
		t.Fatalf("admin settings update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got = decodeMemoryBody[wireAdminSettings](t, res)
	if got.Access != "workspace" || got.AutoApprove {
		t.Fatalf("admin settings after update = %+v, want workspace/false", got)
	}

	// Partial: access only leaves autoApprove.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/settings/update",
		`{"agentId":"a1","access":"full"}`)
	if got = decodeMemoryBody[wireAdminSettings](t, res); got.Access != "full" || got.AutoApprove {
		t.Fatalf("admin settings after partial = %+v, want full/false", got)
	}

	// Neither field, bad access, non-bool: 400 each.
	for _, body := range []string{
		`{"agentId":"a1"}`,
		`{"agentId":"a1","access":"root"}`,
		`{"agentId":"a1","autoApprove":"yes"}`,
	} {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/settings/update", body); res.Status != 400 {
			t.Errorf("admin settings update %s status = %d, want 400", body, res.Status)
		}
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/settings", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("admin settings ghost status = %d, want 404", res.Status)
	}
	ctx := context.Background()
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/agents/settings/update",
		memberPeer("member"), json.RawMessage(`{"agentId":"a1","access":"full"}`)); res.Status != 403 {
		t.Fatalf("member admin settings update status = %d, want 403", res.Status)
	}
}

// --- agent-pending-runtime-v1 -----------------------------------------------------------

func TestAgentPendingRuntimeMergeAndValidation(t *testing.T) {
	router, sqlStore, _ := accessDefaultsFixture(t)
	ctx := context.Background()

	// Incomplete from nothing: 400, nothing stored.
	res := dispatchJSON(t, router, "POST", "/v1/agent-pending-runtime/update",
		`{"agentId":"a1","provider":"opencode"}`)
	if res.Status != 400 {
		t.Fatalf("pending incomplete status = %d, want 400", res.Status)
	}
	if values, found, _ := sqlStore.AgentOwnSettings(ctx, "a1"); !found || values.PendingRuntime != nil {
		t.Fatalf("pending after incomplete = %+v found=%v, want unset", values.PendingRuntime, found)
	}

	// Complete set.
	res = dispatchJSON(t, router, "POST", "/v1/agent-pending-runtime/update",
		`{"agentId":"a1","provider":"opencode","model":"big/model","reasoningEffort":"high","providerAccountId":"a0123456789abcdef"}`)
	if res.Status != 200 {
		t.Fatalf("pending set status = %d, want 200 (%v)", res.Status, res.Body)
	}
	values, _, _ := sqlStore.AgentOwnSettings(ctx, "a1")
	if values.PendingRuntime == nil || values.PendingRuntime.Provider != "opencode" ||
		values.PendingRuntime.Model != "big/model" || values.PendingRuntime.ReasoningEffort != "high" ||
		values.PendingRuntime.ProviderAccountID == nil || *values.PendingRuntime.ProviderAccountID != "a0123456789abcdef" {
		t.Fatalf("pending after set = %+v, want the full runtime", values.PendingRuntime)
	}

	// Partial merge: model only, the rest survives.
	res = dispatchJSON(t, router, "POST", "/v1/agent-pending-runtime/update",
		`{"agentId":"a1","model":"small/model"}`)
	if res.Status != 200 {
		t.Fatalf("pending merge status = %d, want 200", res.Status)
	}
	values, _, _ = sqlStore.AgentOwnSettings(ctx, "a1")
	if values.PendingRuntime == nil || values.PendingRuntime.Model != "small/model" ||
		values.PendingRuntime.Provider != "opencode" || values.PendingRuntime.ReasoningEffort != "high" {
		t.Fatalf("pending after merge = %+v, want merged model", values.PendingRuntime)
	}

	// Invalid fields: 400 each, stored runtime unchanged.
	invalids := []string{
		`{"agentId":"a1","provider":"Bad Provider"}`,
		`{"agentId":"a1","model":"bad*model"}`,
		`{"agentId":"a1","reasoningEffort":"turbo"}`, // passes string(32), fails the persist enum
		`{"agentId":"a1","reasoningEffort":"` + strings.Repeat("e", 33) + `"}`,
		`{"agentId":"a1","providerAccountId":"nope"}`,
		`{"agentId":"a1","extra":1}`,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/agent-pending-runtime/update", body); res.Status != 400 {
			t.Errorf("pending update %s status = %d, want 400", body, res.Status)
		}
	}
	values, _, _ = sqlStore.AgentOwnSettings(ctx, "a1")
	if values.PendingRuntime == nil || values.PendingRuntime.Model != "small/model" {
		t.Fatalf("pending after invalids = %+v, want unchanged small/model", values.PendingRuntime)
	}

	// Ghost 404; member peer may call (not an admin route).
	if res := dispatchJSON(t, router, "POST", "/v1/agent-pending-runtime/update",
		`{"agentId":"ghost","provider":"opencode","model":"m","reasoningEffort":"low"}`); res.Status != 404 {
		t.Fatalf("pending ghost status = %d, want 404", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-pending-runtime/update",
		memberPeer("member"), json.RawMessage(`{"agentId":"a1","reasoningEffort":"low"}`)); res.Status != 200 {
		t.Fatalf("member pending update status = %d, want 200", res.Status)
	}
}

// TestAgentPendingRuntimeSeedFromCurrentAndPromote pins the first
// picker swap path: with no stored pending runtime, a model-only
// update seeds provider/effort from the agent's current runtime
// (Bun derives from previous state) instead of 400ing, and
// PromotePendingRuntime (turns driver) applies it to the model
// column + agent_json and clears the pending slot.
func TestAgentPendingRuntimeSeedFromCurrentAndPromote(t *testing.T) {
	router, sqlStore, _ := accessDefaultsFixture(t)
	ctx := context.Background()
	if _, err := sqlStore.db.Exec(ctx,
		`UPDATE projection_agents SET agent_json = ? WHERE agent_id = 'a1'`,
		`{"id":"a1","name":"Rodin","threadId":"th1","provider":"opencode","model":"opencode/old-model","reasoningEffort":"low"}`); err != nil {
		t.Fatalf("seed fixture: %v", err)
	}

	res := dispatchJSON(t, router, "POST", "/v1/agent-pending-runtime/update",
		`{"agentId":"a1","model":"opencode-go/muse-ember-1.1-free"}`)
	if res.Status != 200 {
		t.Fatalf("seeded pending update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	values, _, _ := sqlStore.AgentOwnSettings(ctx, "a1")
	if values.PendingRuntime == nil ||
		values.PendingRuntime.Provider != "opencode" ||
		values.PendingRuntime.Model != "opencode-go/muse-ember-1.1-free" ||
		values.PendingRuntime.ReasoningEffort != "low" {
		t.Fatalf("seeded pending = %+v, want provider/effort seeded from current", values.PendingRuntime)
	}

	model, promoted, err := sqlStore.PromotePendingRuntime(ctx, "a1")
	if err != nil || !promoted || model != "opencode-go/muse-ember-1.1-free" {
		t.Fatalf("promote = %q,%v,%v, want the pending model promoted", model, promoted, err)
	}
	if got, _ := sqlStore.AgentModel(ctx, "a1"); got != model {
		t.Fatalf("model column after promote = %q, want %q", got, model)
	}
	values, _, _ = sqlStore.AgentOwnSettings(ctx, "a1")
	if values.PendingRuntime != nil {
		t.Fatalf("pending after promote = %+v, want cleared", values.PendingRuntime)
	}
	if values.Model != model || values.Provider != "opencode" || values.ReasoningEffort != "low" {
		t.Fatalf("current runtime after promote = %q/%q/%q, want promoted identity", values.Provider, values.Model, values.ReasoningEffort)
	}
	if _, promoted, err := sqlStore.PromotePendingRuntime(ctx, "a1"); err != nil || promoted {
		t.Fatalf("second promote = %v,%v, want no-op", promoted, err)
	}
}

// --- agent-access-v1 ------------------------------------------------------------------

type wireAccessSnapshot struct {
	Revision *int              `json:"revision"`
	Mine     map[string]string `json:"mine"`
	Everyone map[string]string `json:"everyone"`
	Roles    []AgentAccessRole `json:"roles"`
}

func readAccess(t *testing.T, router *Router) wireAccessSnapshot {
	t.Helper()
	res := dispatchJSON(t, router, "POST", "/v1/agent-access", `{}`)
	if res.Status != 200 {
		t.Fatalf("agent-access read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[wireAccessSnapshot](t, res)
}

func TestAgentAccessRoundTripRevisionAndMine(t *testing.T) {
	router, _, dir := accessDefaultsFixture(t)
	ctx := context.Background()

	// Default: revision 0, empty mine/everyone/roles (local socket is
	// an admin viewer, so the admin halves ride).
	got := readAccess(t, router)
	if got.Revision == nil || *got.Revision != 0 || len(got.Mine) != 0 ||
		len(got.Everyone) != 0 || len(got.Roles) != 0 {
		t.Fatalf("default access snapshot = %+v, want revision 0 empty", got)
	}

	setBody := `{"revision":0,"everyone":{"a1":"view"},"roles":[` +
		`{"id":"r1","name":"  Operators  ","agents":{"a1":"manage"},"memberIds":["member-1","member-1"]}]}`
	res := dispatchJSON(t, router, "POST", "/v1/agent-access/set", setBody)
	if res.Status != 200 {
		t.Fatalf("access set status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got = decodeMemoryBody[wireAccessSnapshot](t, res)
	if got.Revision == nil || *got.Revision != 1 {
		t.Fatalf("access after set revision = %v, want 1", got.Revision)
	}
	if len(got.Roles) != 1 || got.Roles[0].Name != "Operators" ||
		len(got.Roles[0].MemberIDs) != 1 {
		t.Fatalf("roles after set = %+v, want trimmed name + deduped members", got.Roles)
	}
	// Owner (local socket) is in no role: mine[a1] = everyone view.
	if got.Mine["a1"] != "view" {
		t.Fatalf("owner mine[a1] = %q, want view", got.Mine["a1"])
	}

	// Persisted to the preference file: a fresh store loads revision 1.
	fresh := &AgentAccessStore{Path: dir + "/" + AgentAccessFileName}
	if state := fresh.Load(); state.Revision != 1 || state.Everyone["a1"] != "view" {
		t.Fatalf("persisted access state = %+v, want revision 1 view", state)
	}

	// member-1 is in r1: effective = max(everyone view, role manage) = manage.
	member := memberPeer("member")
	res = router.DispatchPeer(ctx, "POST", "/v1/agent-access", member, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("member access read status = %d, want 200", res.Status)
	}
	memberView := decodeMemoryBody[wireAccessSnapshot](t, res)
	if memberView.Mine["a1"] != "manage" {
		t.Fatalf("member mine[a1] = %q, want manage (role wins)", memberView.Mine["a1"])
	}
	if memberView.Everyone != nil || memberView.Roles != nil {
		t.Fatalf("member snapshot = %+v, want everyone/roles omitted for non-admin", memberView)
	}

	// Stale revision: Bun 409 conflict with the exact EN
	// agentAccessStale text, nothing changes.
	res = dispatchJSON(t, router, "POST", "/v1/agent-access/set",
		`{"revision":0,"everyone":{},"roles":[]}`)
	if res.Status != 409 {
		t.Fatalf("stale revision set status = %d, want 409", res.Status)
	}
	if code := convErrCode(t, res); code != "conflict" {
		t.Fatalf("stale revision set code = %q, want conflict (%v)", code, res.Body)
	}
	if raw, _ := json.Marshal(res.Body); !strings.Contains(string(raw), "Someone changed the roles. Open them again and make your change.") {
		t.Fatalf("stale revision set body = %s, want agentAccessStale EN text", raw)
	}
	if after := readAccess(t, router); after.Revision == nil || *after.Revision != 1 {
		t.Fatalf("revision after stale set = %v, want still 1", after.Revision)
	}

	// Invalid shapes: 400 each.
	invalids := []string{
		`{"revision":1,"everyone":{"a1":"root"},"roles":[]}`,                                                                                       // bad level
		`{"revision":1,"everyone":{},"roles":[{"id":"r","name":" ","agents":{},"memberIds":[]}]}`,                                                  // blank name
		`{"revision":1,"everyone":{},"roles":[{"id":"r","name":"x","agents":{},"memberIds":[]},{"id":"r","name":"y","agents":{},"memberIds":[]}]}`, // dup role id
		`{"revision":1,"everyone":{},"roles":[{"id":"r","name":"x","agents":{"a1":"bogus"},"memberIds":[]}]}`,
		`{"revision":-1,"everyone":{},"roles":[]}`,
		`{"revision":1,"everyone":{}}`,                      // missing roles
		`{"revision":1,"everyone":{},"roles":[],"extra":1}`, // extra key
		`{"revision":1.5,"everyone":{},"roles":[]}`,         // non-integral revision
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/agent-access/set", body); res.Status != 400 {
			t.Errorf("access set %s status = %d, want 400", body, res.Status)
		}
	}

	// Set is Admin.
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-access/set", member,
		json.RawMessage(`{"revision":1,"everyone":{},"roles":[]}`)); res.Status != 403 {
		t.Fatalf("member access set status = %d, want 403", res.Status)
	}
	// Effective-level helper: unlisted everyone defaults manage.
	state := fresh.Load()
	if level := AgentAccessEffectiveLevel(state, "nobody", "a2"); level != "manage" {
		t.Fatalf("effective(a2) = %q, want manage (everyone default)", level)
	}
	if level := AgentAccessEffectiveLevel(state, "member-1", "a1"); level != "manage" {
		t.Fatalf("effective(member-1,a1) = %q, want manage", level)
	}
}

// --- agent-model-inputs-v1 / agent-update-v1 -------------------------------------------

type fakeMarketplaceUpdater struct {
	calls []AgentMarketplaceUpdateRequest
	name  string
}

func (f *fakeMarketplaceUpdater) UpdateMarketplaceAgent(ctx context.Context, req AgentMarketplaceUpdateRequest) (string, error) {
	f.calls = append(f.calls, req)
	return f.name, nil
}

func TestAgentModelInputsAndMarketplaceGates(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	// Unwired seams: routes serve honest empties/refusals, neither
	// capability announces.
	router := NewRouter(sqlStore, "test")
	router.WithAgentAccessDefaults(AgentAccessDefaultsDeps{Settings: sqlStore, Dir: t.TempDir()})
	res := dispatchJSON(t, router, "POST", "/v1/agent-model-inputs/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("model-inputs unwired status = %d, want 200 (%v)", res.Status, res.Body)
	}
	var empty struct {
		Models []AgentModelInputEntry `json:"models"`
	}
	_ = json.Unmarshal(mustJSON(t, res.Body), &empty)
	if len(empty.Models) != 0 {
		t.Fatalf("model-inputs unwired = %+v, want empty", empty)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/update-marketplace",
		`{"agentId":"a1","listingId":"lst1","timezone":"America/Sao_Paulo"}`)
	if res.Status != 400 {
		t.Fatalf("marketplace unwired status = %d, want honest 400", res.Status)
	}

	// Wired seams announce; the catalog sanitizes; the updater applies.
	updater := &fakeMarketplaceUpdater{name: strings.Repeat("n", 300)}
	router2 := NewRouter(sqlStore, "test")
	announced := router2.WithAgentAccessDefaults(AgentAccessDefaultsDeps{
		Settings: sqlStore,
		Dir:      t.TempDir(),
		ModelInputs: func(ctx context.Context) ([]AgentModelInputEntry, error) {
			return []AgentModelInputEntry{
				{Provider: "opencode", ID: "m1", Inputs: []string{"image", "bogus", "image", "pdf"}},
				{Provider: "Bad Provider", ID: "m2", Inputs: []string{"image"}},
				{Provider: "codex", ID: "", Inputs: []string{"pdf"}},
			}, nil
		},
		MarketplaceUpdater: updater,
	})
	if !capabilityAnnounced(router2, AgentModelInputsCapability) ||
		!capabilityAnnounced(router2, AgentUpdateCapability) {
		t.Fatalf("announced = %v, want model-inputs + update with seams", announced)
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	res = dispatchJSON(t, router2, "POST", "/v1/agent-model-inputs/list", `{}`)
	var listed struct {
		Models []AgentModelInputEntry `json:"models"`
	}
	_ = json.Unmarshal(mustJSON(t, res.Body), &listed)
	if len(listed.Models) != 1 || listed.Models[0].ID != "m1" ||
		len(listed.Models[0].Inputs) != 2 || listed.Models[0].Inputs[0] != "image" {
		t.Fatalf("model-inputs wired = %+v, want only sanitized m1 [image pdf]", listed)
	}

	res = dispatchJSON(t, router2, "POST", "/v1/admin/agents/update-marketplace",
		`{"agentId":"a1","listingId":"lst1","timezone":"America/Sao_Paulo"}`)
	if res.Status != 200 {
		t.Fatalf("marketplace update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	var updated struct {
		AgentID string `json:"agentId"`
		Name    string `json:"name"`
	}
	_ = json.Unmarshal(mustJSON(t, res.Body), &updated)
	if updated.AgentID != "a1" || utf16Len(updated.Name) != 256 {
		t.Fatalf("marketplace update = %+v, want a1 + name truncated to 256", updated)
	}
	if len(updater.calls) != 1 || updater.calls[0].ListingID != "lst1" ||
		updater.calls[0].Timezone != "America/Sao_Paulo" {
		t.Fatalf("updater calls = %+v, want validated request", updater.calls)
	}

	// Validation before the seam: over-long timezone (128 astral
	// runes = 256 UTF-16 units > 255), ghost-blind listing id, member gate.
	badTZ := `{"agentId":"a1","listingId":"lst1","timezone":"` + strings.Repeat("\U0001F600", 128) + `"}`
	if res := dispatchJSON(t, router2, "POST", "/v1/admin/agents/update-marketplace", badTZ); res.Status != 400 {
		t.Fatalf("marketplace bad timezone status = %d, want 400", res.Status)
	}
	if res := router2.DispatchPeer(ctx, "POST", "/v1/admin/agents/update-marketplace",
		memberPeer("member"), json.RawMessage(`{"agentId":"a1","listingId":"lst1","timezone":"UTC"}`)); res.Status != 403 {
		t.Fatalf("member marketplace update status = %d, want 403", res.Status)
	}
	if len(updater.calls) != 1 {
		t.Fatalf("updater calls after invalids = %d, want still 1", len(updater.calls))
	}
}

// --- quiet-turn-v1 (read-only decoder) --------------------------------------------------

func TestQuietTurnDecode(t *testing.T) {
	// Valid with origin.
	event, err := DecodeQuietTurnEvent(json.RawMessage(
		`{"type":"quiet-turn-completed","agentId":"a1","threadId":"th1","turnId":"tu1","status":"completed","origin":"routine"}`))
	if err != nil || event == nil {
		t.Fatalf("decode valid: event=%+v err=%v", event, err)
	}
	if event.AgentID != "a1" || event.ThreadID != "th1" || event.TurnID != "tu1" ||
		event.Status != "completed" || event.Origin == nil || *event.Origin != "routine" {
		t.Fatalf("decoded event = %+v, want the fixture fields", event)
	}

	// Valid without origin (omitted on the wire).
	built := NewQuietTurnCompleted("a1", "th1", "tu1", "failed", "")
	if built.Origin != nil {
		t.Fatalf("built origin = %v, want omitted", *built.Origin)
	}
	encoded, _ := json.Marshal(built)
	if strings.Contains(string(encoded), `"origin"`) {
		t.Fatalf("built wire = %s, want no origin key", encoded)
	}
	roundTrip, err := DecodeQuietTurnEvent(encoded)
	if err != nil || roundTrip == nil || roundTrip.Status != "failed" {
		t.Fatalf("round trip: %+v err=%v", roundTrip, err)
	}

	// Not a quiet-turn event: (nil, nil).
	other, err := DecodeQuietTurnEvent(json.RawMessage(
		`{"type":"turn-completed","agentId":"a1","threadId":"th1","turnId":"tu1","status":"completed","quiet":true}`))
	if other != nil || err != nil {
		t.Fatalf("decode turn-completed: event=%+v err=%v, want nil/nil", other, err)
	}

	// Invalid payloads of the right type: error (Bun throws).
	invalids := []string{
		`{"type":"quiet-turn-completed","agentId":"a1","threadId":"th1","turnId":"tu1"}`,                              // missing status
		`{"type":"quiet-turn-completed","agentId":7,"threadId":"th1","turnId":"tu1","status":"completed"}`,            // non-string agent
		`{"type":"quiet-turn-completed","agentId":"a1","threadId":"th1","turnId":"tu1","status":"x","origin":"cron"}`, // bad origin
	}
	for _, body := range invalids {
		if _, err := DecodeQuietTurnEvent(json.RawMessage(body)); err == nil {
			t.Errorf("decode %s: want error", body)
		}
	}
	// An unknown origin passed to the constructor is dropped, never emitted.
	if got := NewQuietTurnCompleted("a", "t", "u", "completed", "cron").Origin; got != nil {
		t.Fatalf("constructor origin = %v, want dropped", *got)
	}
	if QuietTurnCapability != "quiet-turn-v1" {
		t.Fatalf("capability = %q, want quiet-turn-v1", QuietTurnCapability)
	}
}

// --- unattached honesty -------------------------------------------------------------------

func TestAgentAccessDefaultsUnattachedHonest404(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	if announced := router.WithAgentAccessDefaults(AgentAccessDefaultsDeps{}); len(announced) != 0 {
		t.Fatalf("announced with zero deps = %v, want none", announced)
	}
	for _, path := range []string{
		"/v1/agent-access", "/v1/admin/agents/defaults",
		"/v1/admin/agents/new-chat", "/v1/agent-pending-runtime/update",
		"/v1/agent-model-inputs/list", "/v1/admin/agents/update-marketplace",
	} {
		if res := dispatchJSON(t, router, "POST", path, `{}`); res.Status != 404 {
			t.Errorf("unattached %s status = %d, want 404", path, res.Status)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestAgentAccessDefaultsHiddenOverview(t *testing.T) {
	_, sqlStore, _ := accessDefaultsFixture(t)
	// (router discarded: the fixture only seeds the store + a1.)
	ctx := context.Background()
	if _, err := sqlStore.db.Exec(ctx,
		`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		 VALUES ('a2', 'th-a2', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a2"}', 2)`); err != nil {
		t.Fatalf("insert a2: %v", err)
	}
	// A second router over the same store with a2 hidden: the
	// overview must drop a2, and single-agent reads 404 via the
	// dispatcher body check (/v1/admin/agents/ prefix).
	router2 := NewRouter(sqlStore, "test")
	router2.WithAgentAccessDefaults(AgentAccessDefaultsDeps{Settings: sqlStore, Dir: t.TempDir()})
	router2.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a2": {AgentID: "a2", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	overview := readDefaultsOverview(t, router2)
	if len(overview.Agents) != 1 || overview.Agents[0].AgentID != "a1" {
		t.Fatalf("overview with a2 hidden = %+v, want only a1", overview.Agents)
	}
	if res := dispatchJSON(t, router2, "POST", "/v1/admin/agents/new-chat", `{"agentId":"a2"}`); res.Status != 404 {
		t.Fatalf("new-chat hidden read status = %d, want 404", res.Status)
	}
	// Pending-runtime is outside the dispatcher prefixes: the
	// handler check must refuse it too.
	if res := dispatchJSON(t, router2, "POST", "/v1/agent-pending-runtime/update",
		`{"agentId":"a2","provider":"opencode","model":"m","reasoningEffort":"low"}`); res.Status != 404 {
		t.Fatalf("pending hidden status = %d, want 404", res.Status)
	}
}
