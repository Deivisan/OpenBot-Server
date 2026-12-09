package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// agentSettings2Fixture builds a router over the SQL fixture store
// (agent a1) with the agent_settings2 surface wired into a temp
// userData dir, plus the notification-levels hook log.
func agentSettings2Fixture(t *testing.T) (*Router, *SQLStore, string, *[]AgentNotificationLevelsSnapshot) {
	t.Helper()
	sqlStore, _ := sqlStoreFixture(t)
	dir := t.TempDir()
	var changed []AgentNotificationLevelsSnapshot
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentSettings2(AgentSettings2Deps{
		Agents: sqlStore,
		Model:  sqlStore,
		Dir:    dir,
		OnNotificationLevelsChanged: func(snapshot AgentNotificationLevelsSnapshot) {
			changed = append(changed, snapshot)
		},
	})
	want := []string{
		AgentBackupModelsCapability, AgentBackupModelEffortCapability,
		AgentSpeedCapability, AgentFastModeCapability, AgentNotificationLevelsCapability,
	}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for _, name := range want {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("capabilities %v: %s not announced", router.Capabilities(), name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAgentSettings2: %v", err)
	}
	return router, sqlStore, dir, &changed
}

type wireBackupSettings struct {
	BackupModels     *AgentBackupModels     `json:"backupModels"`
	UsageLimitReturn *AgentUsageLimitReturn `json:"usageLimitReturn"`
}

type wireFastMode struct {
	FastMode *bool `json:"fastMode"`
}

type wireSpeed struct {
	Speed *string `json:"speed"`
}

func readBackupSettings(t *testing.T, router *Router, agentID string) wireBackupSettings {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"agentId": agentID})
	res := router.Dispatch(context.Background(), "POST", "/v1/admin/agents/backup-models", body)
	if res.Status != 200 {
		t.Fatalf("backup read %s status = %d, want 200 (%v)", agentID, res.Status, res.Body)
	}
	return decodeMemoryBody[wireBackupSettings](t, res)
}

func TestAgentSettings2BackupRoutes(t *testing.T) {
	router, _, _, _ := agentSettings2Fixture(t)
	ctx := context.Background()

	// Defaults: both fields null.
	if got := readBackupSettings(t, router, "a1"); got.BackupModels != nil || got.UsageLimitReturn != nil {
		t.Fatalf("default backup settings = %+v, want both null", got)
	}

	// Set with account + effort, read back.
	update := `{"agentId":"a1","backupModels":{"automatic":true,"order":[` +
		`{"provider":"opencode","model":"big/model","providerAccountId":"a0123456789abcdef","reasoningEffort":"xhigh"},` +
		`{"provider":"codex","model":"mini"}]}}`
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/backup-models/update", update)
	if res.Status != 200 {
		t.Fatalf("backup update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[wireBackupSettings](t, res)
	if got.BackupModels == nil || !got.BackupModels.Automatic || len(got.BackupModels.Order) != 2 {
		t.Fatalf("update answer = %+v, want the saved backup", got)
	}
	first := got.BackupModels.Order[0]
	if first.ProviderAccountID == nil || *first.ProviderAccountID != "a0123456789abcdef" ||
		first.ReasoningEffort == nil || *first.ReasoningEffort != "xhigh" {
		t.Fatalf("first choice = %+v, want account + effort persisted", first)
	}
	if again := readBackupSettings(t, router, "a1"); again.BackupModels == nil || len(again.BackupModels.Order) != 2 {
		t.Fatalf("read after update = %+v, want the saved backup", again)
	}

	// Invalid values: 400 each, nothing changes.
	nine := strings.Repeat(`{"provider":"opencode","model":"m"},`, 9)
	nine = strings.TrimSuffix(nine, ",")
	invalids := []string{
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[` + nine + `]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"Bad Provider","model":"m"}]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"opencode","model":"bad*model"}]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"opencode","model":""}]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"opencode","model":"m","providerAccountId":"a123"}]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"opencode","model":"m","providerAccountId":null}]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"opencode","model":"m","reasoningEffort":"banana"}]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"opencode","model":"m","reasoningEffort":"` + strings.Repeat("e", 33) + `"}]}}`,
		`{"agentId":"a1","backupModels":{"automatic":"yes","order":[]}}`,
		`{"agentId":"a1","backupModels":{"order":[]}}`,
		`{"agentId":"a1","backupModels":{"automatic":true}}`,
		`{"agentId":"a1","backupModels":{"automatic":true,"order":[{"provider":"opencode","model":"m","extra":1}]}}`,
		`{"agentId":"a1","backupModels":"nope"}`,
		`{"agentId":"a1"}`,
		`{"agentId":"a1","backupModels":null,"extra":1}`,
		`{"agentId":"` + strings.Repeat("a", 129) + `","backupModels":null}`,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/backup-models/update", body); res.Status != 400 {
			t.Errorf("update %s status = %d, want 400", body, res.Status)
		}
	}
	if got := readBackupSettings(t, router, "a1"); got.BackupModels == nil || len(got.BackupModels.Order) != 2 {
		t.Fatalf("read after invalid updates = %+v, want unchanged saved backup", got)
	}

	// Null clears.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/backup-models/update", `{"agentId":"a1","backupModels":null}`)
	if res.Status != 200 {
		t.Fatalf("clear status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireBackupSettings](t, res); got.BackupModels != nil {
		t.Fatalf("clear answer = %+v, want backupModels null", got)
	}

	// Unknown agent: 404 on read and update.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/backup-models", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("ghost read status = %d, want 404", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/backup-models/update", `{"agentId":"ghost","backupModels":null}`); res.Status != 404 {
		t.Fatalf("ghost update status = %d, want 404", res.Status)
	}

	// Admin-only (Bun requireAdmin).
	member := memberPeer("member")
	body, _ := json.Marshal(map[string]any{"agentId": "a1", "backupModels": nil})
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/agents/backup-models/update", member, body); res.Status != 403 {
		t.Fatalf("member update status = %d, want 403", res.Status)
	}
	admin := memberPeer("admin")
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/agents/backup-models", admin, json.RawMessage(`{"agentId":"a1"}`)); res.Status != 200 {
		t.Fatalf("admin read status = %d, want 200", res.Status)
	}
}

func TestAgentSettings2SpeedFastModeRoutes(t *testing.T) {
	router, _, _, _ := agentSettings2Fixture(t)
	ctx := context.Background()

	// Defaults: both null.
	res := dispatchJSON(t, router, "POST", "/v1/agent-speed", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("speed default status = %d (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireSpeed](t, res); got.Speed != nil {
		t.Fatalf("default speed = %q, want null", *got.Speed)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-fast-mode", `{"agentId":"a1"}`)
	if got := decodeMemoryBody[wireFastMode](t, res); got.FastMode != nil {
		t.Fatalf("default fastMode = %v, want null", *got.FastMode)
	}

	// Fast update true -> fastMode true, speed "fast".
	res = dispatchJSON(t, router, "POST", "/v1/agent-fast-mode/update", `{"agentId":"a1","fastMode":true}`)
	if res.Status != 200 {
		t.Fatalf("fast update status = %d (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireFastMode](t, res); got.FastMode == nil || !*got.FastMode {
		t.Fatalf("fast update answer = %+v, want fastMode true", got)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-speed", `{"agentId":"a1"}`)
	if got := decodeMemoryBody[wireSpeed](t, res); got.Speed == nil || *got.Speed != "fast" {
		t.Fatalf("speed after fast = %+v, want fast", got)
	}

	// Speed ultrafast -> fast read stays {fastMode:true} (no ultrafast
	// field on the fast-mode wire), speed read "ultrafast".
	res = dispatchJSON(t, router, "POST", "/v1/agent-speed/update", `{"agentId":"a1","speed":"ultrafast"}`)
	if res.Status != 200 {
		t.Fatalf("speed ultrafast update status = %d (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireSpeed](t, res); got.Speed == nil || *got.Speed != "ultrafast" {
		t.Fatalf("speed update answer = %+v, want ultrafast", got)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-fast-mode", `{"agentId":"a1"}`)
	encoded, _ := json.Marshal(decodeMemoryBody[map[string]any](t, res))
	if strings.Contains(string(encoded), "ultrafast") {
		t.Fatalf("fast read wire = %s, want no ultrafast field", encoded)
	}
	if got := decodeMemoryBody[wireFastMode](t, res); got.FastMode == nil || !*got.FastMode {
		t.Fatalf("fast read after ultrafast = %+v, want fastMode true", got)
	}

	// A fast-mode update clears ultrafast (the team route drops it).
	res = dispatchJSON(t, router, "POST", "/v1/agent-fast-mode/update", `{"agentId":"a1","fastMode":true}`)
	if res.Status != 200 {
		t.Fatalf("fast re-update status = %d (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-speed", `{"agentId":"a1"}`)
	if got := decodeMemoryBody[wireSpeed](t, res); got.Speed == nil || *got.Speed != "fast" {
		t.Fatalf("speed after fast re-update = %+v, want fast (ultrafast cleared)", got)
	}

	// Speed standard -> fastMode false.
	res = dispatchJSON(t, router, "POST", "/v1/agent-speed/update", `{"agentId":"a1","speed":"standard"}`)
	if got := decodeMemoryBody[wireSpeed](t, res); got.Speed == nil || *got.Speed != "standard" {
		t.Fatalf("standard answer = %+v, want standard", got)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-fast-mode", `{"agentId":"a1"}`)
	if got := decodeMemoryBody[wireFastMode](t, res); got.FastMode == nil || *got.FastMode {
		t.Fatalf("fast after standard = %+v, want fastMode false", got)
	}

	// Invalid values: 400 each.
	invalids := []struct {
		path string
		body string
	}{
		{"/v1/agent-speed/update", `{"agentId":"a1","speed":"turbo"}`},
		{"/v1/agent-speed/update", `{"agentId":"a1","speed":null}`},
		{"/v1/agent-speed/update", `{"agentId":"a1","speed":true}`},
		{"/v1/agent-speed/update", `{"agentId":"a1"}`},
		{"/v1/agent-fast-mode/update", `{"agentId":"a1","fastMode":null}`},
		{"/v1/agent-fast-mode/update", `{"agentId":"a1","fastMode":"true"}`},
		{"/v1/agent-fast-mode/update", `{"agentId":"a1","fastMode":true,"ultrafast":true}`},
		{"/v1/agent-fast-mode/update", `{"agentId":"a1","fastMode":true,"speed":"fast"}`},
		{"/v1/agent-speed/update", `{"agentId":"` + strings.Repeat("a", 129) + `","speed":"fast"}`},
	}
	for _, tc := range invalids {
		if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 400 {
			t.Errorf("%s %s status = %d, want 400", tc.path, tc.body, res.Status)
		}
	}

	// Unknown agent: 404 on reads and updates.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/agent-speed", `{"agentId":"ghost"}`},
		{"/v1/agent-fast-mode", `{"agentId":"ghost"}`},
		{"/v1/agent-speed/update", `{"agentId":"ghost","speed":"fast"}`},
		{"/v1/agent-fast-mode/update", `{"agentId":"ghost","fastMode":true}`},
	} {
		if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 404 {
			t.Errorf("%s ghost status = %d, want 404", tc.path, res.Status)
		}
	}

	// Reads are member routes; updates are admin (Bun view/manage).
	member := memberPeer("member")
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-speed", member, json.RawMessage(`{"agentId":"a1"}`)); res.Status != 200 {
		t.Fatalf("member speed read status = %d, want 200", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-speed/update", member, json.RawMessage(`{"agentId":"a1","speed":"fast"}`)); res.Status != 403 {
		t.Fatalf("member speed update status = %d, want 403", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-fast-mode/update", member, json.RawMessage(`{"agentId":"a1","fastMode":true}`)); res.Status != 403 {
		t.Fatalf("member fast update status = %d, want 403", res.Status)
	}
}

func TestAgentSettings2ModelsRoutes(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ultra := "tier-ultra"
	bigTier := strings.Repeat("𐍈", 40) // 80 UTF-16 units > string(64)
	catalog := func(ctx context.Context) ([]AgentFastModel, error) {
		return []AgentFastModel{
			{Provider: "opencode", ID: "m1", FastServiceTier: "tier-1", UltrafastServiceTier: &ultra},
			{Provider: "claude", ID: "m2", FastServiceTier: "tier-2"},
			{Provider: "opencode", ID: "m3", FastServiceTier: ""},
			{Provider: "Bad Provider", ID: "m4", FastServiceTier: "tier-4"},
			{Provider: "opencode", ID: "bad*model", FastServiceTier: "tier-5"},
			{Provider: "opencode", ID: "m6", FastServiceTier: bigTier},
		}, nil
	}
	router := NewRouter(sqlStore, "test")
	router.WithAgentSettings2(AgentSettings2Deps{
		Agents: sqlStore, Model: sqlStore, Dir: t.TempDir(), FastModels: catalog,
	})

	// Speed models: claude kept, ultrafast tier carried, junk dropped.
	res := dispatchJSON(t, router, "POST", "/v1/agent-speed/models", `{}`)
	if res.Status != 200 {
		t.Fatalf("speed models status = %d (%v)", res.Status, res.Body)
	}
	speedWire := decodeMemoryBody[struct {
		Models []AgentFastModel `json:"models"`
	}](t, res)
	if len(speedWire.Models) != 2 {
		t.Fatalf("speed models = %+v, want [m1, m2]", speedWire.Models)
	}
	if speedWire.Models[0].ID != "m1" || speedWire.Models[0].UltrafastServiceTier == nil ||
		*speedWire.Models[0].UltrafastServiceTier != "tier-ultra" {
		t.Fatalf("speed m1 = %+v, want ultrafast tier carried", speedWire.Models[0])
	}
	if speedWire.Models[1].Provider != "claude" {
		t.Fatalf("speed models[1] = %+v, want claude kept on the speed route", speedWire.Models[1])
	}

	// Fast models: claude excluded, no ultrafastServiceTier on the wire.
	res = dispatchJSON(t, router, "POST", "/v1/agent-fast-mode/models", `{}`)
	if res.Status != 200 {
		t.Fatalf("fast models status = %d (%v)", res.Status, res.Body)
	}
	encoded, _ := json.Marshal(res.Body)
	if strings.Contains(string(encoded), "ultrafastServiceTier") {
		t.Fatalf("fast models wire = %s, want no ultrafastServiceTier", encoded)
	}
	fastWire := decodeMemoryBody[struct {
		Models []AgentFastModel `json:"models"`
	}](t, res)
	if len(fastWire.Models) != 1 || fastWire.Models[0].ID != "m1" {
		t.Fatalf("fast models = %+v, want only [m1] (claude excluded)", fastWire.Models)
	}

	// No seam wired: honest empty lists rendered [], not null.
	router2 := NewRouter(sqlStore, "test")
	router2.WithAgentSettings2(AgentSettings2Deps{Agents: sqlStore, Model: sqlStore, Dir: t.TempDir()})
	for _, path := range []string{"/v1/agent-speed/models", "/v1/agent-fast-mode/models"} {
		res := dispatchJSON(t, router2, "POST", path, `{}`)
		if res.Status != 200 {
			t.Fatalf("%s nil-seam status = %d, want 200 (%v)", path, res.Status, res.Body)
		}
		encoded, _ := json.Marshal(res.Body)
		if !strings.Contains(string(encoded), `"models":[]`) {
			t.Fatalf("%s nil-seam wire = %s, want models rendered []", path, encoded)
		}
	}

	// Models routes take an empty body.
	if res := dispatchJSON(t, router, "POST", "/v1/agent-speed/models", `{"x":1}`); res.Status != 400 {
		t.Fatalf("models with body status = %d, want 400", res.Status)
	}
}

func TestAgentSettings2NotificationRoutes(t *testing.T) {
	router, _, _, changed := agentSettings2Fixture(t)
	ctx := context.Background()

	// Default snapshot for the local ("owner") member.
	res := dispatchJSON(t, router, "POST", "/v1/agent-notification-levels", `{}`)
	if res.Status != 200 {
		t.Fatalf("read status = %d (%v)", res.Status, res.Body)
	}
	snapshot := decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if snapshot.Server != nil || snapshot.Agents == nil || len(snapshot.Agents) != 0 {
		t.Fatalf("default snapshot = %+v, want {null, []}", snapshot)
	}

	// Set an agent level, then the server level.
	res = dispatchJSON(t, router, "POST", "/v1/agent-notification-levels/set", `{"agentId":"a1","level":"needs-me"}`)
	if res.Status != 200 {
		t.Fatalf("set status = %d (%v)", res.Status, res.Body)
	}
	snapshot = decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if snapshot.Server != nil || len(snapshot.Agents) != 1 ||
		snapshot.Agents[0].AgentID != "a1" || snapshot.Agents[0].Level != "needs-me" {
		t.Fatalf("after set = %+v, want {null, [a1 needs-me]}", snapshot)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-notification-levels/server", `{"level":"all"}`)
	snapshot = decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if snapshot.Server == nil || *snapshot.Server != "all" || len(snapshot.Agents) != 1 {
		t.Fatalf("after server set = %+v, want server all + [a1]", snapshot)
	}
	if len(*changed) != 2 {
		t.Fatalf("hook calls = %d, want 2 (agent set + server set)", len(*changed))
	}

	// Per-member isolation: another member's snapshot is empty and
	// their writes land under their own key.
	member := memberPeer("member")
	res = router.DispatchPeer(ctx, "POST", "/v1/agent-notification-levels", member, json.RawMessage(`{}`))
	snapshot = decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if snapshot.Server != nil || len(snapshot.Agents) != 0 {
		t.Fatalf("member snapshot = %+v, want empty (owner levels isolated)", snapshot)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/agent-notification-levels/set", member,
		json.RawMessage(`{"agentId":"a1","level":"nothing"}`))
	snapshot = decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if len(snapshot.Agents) != 1 || snapshot.Agents[0].Level != "nothing" {
		t.Fatalf("member after set = %+v, want [a1 nothing]", snapshot)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-notification-levels", `{}`)
	snapshot = decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if snapshot.Server == nil || *snapshot.Server != "all" || len(snapshot.Agents) != 1 ||
		snapshot.Agents[0].Level != "needs-me" {
		t.Fatalf("owner snapshot after member write = %+v, want unchanged", snapshot)
	}

	// Null level deletes the agent entry (owner key).
	res = dispatchJSON(t, router, "POST", "/v1/agent-notification-levels/set", `{"agentId":"a1","level":null}`)
	snapshot = decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if len(snapshot.Agents) != 0 {
		t.Fatalf("after null clear = %+v, want no agent entries", snapshot)
	}

	// Invalid values: 400 each.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/agent-notification-levels/set", `{"agentId":"a1","level":"sometimes"}`},
		{"/v1/agent-notification-levels/set", `{"agentId":"a1","level":true}`},
		{"/v1/agent-notification-levels/set", `{"agentId":"a1"}`},
		{"/v1/agent-notification-levels/set", `{"agentId":"a1","level":"all","extra":1}`},
		{"/v1/agent-notification-levels/set", `{"agentId":"` + strings.Repeat("a", 129) + `","level":"all"}`},
		{"/v1/agent-notification-levels/server", `{"level":"loud"}`},
		{"/v1/agent-notification-levels/server", `{"level":"all","agentId":"a1"}`},
		{"/v1/agent-notification-levels/server", `{}`},
		{"/v1/agent-notification-levels", `{"x":1}`},
	} {
		if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 400 {
			t.Errorf("%s %s status = %d, want 400", tc.path, tc.body, res.Status)
		}
	}

	// Unknown agent on set: 404.
	if res := dispatchJSON(t, router, "POST", "/v1/agent-notification-levels/set", `{"agentId":"ghost","level":"all"}`); res.Status != 404 {
		t.Fatalf("ghost set status = %d, want 404", res.Status)
	}
	// Hook fired for agent set, server set, member set, null clear (4).
	if len(*changed) != 4 {
		t.Fatalf("hook calls = %d, want 4 (invalid/ghost writes do not fire)", len(*changed))
	}
}

func TestAgentSettings2UnattachedHonest400(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")

	// Before any attach the routes do not exist (404).
	if res := dispatchJSON(t, router, "POST", "/v1/agent-speed", `{"agentId":"a1"}`); res.Status != 404 {
		t.Fatalf("pre-attach status = %d, want 404", res.Status)
	}

	// Attached with no producers: routes exist, handlers answer the
	// honest 400, and nothing is announced (Validate still passes —
	// unannounced capabilities need no handler, but ours answer 400
	// from the handler itself).
	announced := router.WithAgentSettings2(AgentSettings2Deps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	for _, name := range []string{
		AgentBackupModelsCapability, AgentBackupModelEffortCapability,
		AgentSpeedCapability, AgentFastModeCapability, AgentNotificationLevelsCapability,
	} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/admin/agents/backup-models", `{"agentId":"a1"}`},
		{"/v1/admin/agents/backup-models/update", `{"agentId":"a1","backupModels":null}`},
		{"/v1/agent-fast-mode/models", `{}`},
		{"/v1/agent-fast-mode", `{"agentId":"a1"}`},
		{"/v1/agent-fast-mode/update", `{"agentId":"a1","fastMode":true}`},
		{"/v1/agent-speed/models", `{}`},
		{"/v1/agent-speed", `{"agentId":"a1"}`},
		{"/v1/agent-speed/update", `{"agentId":"a1","speed":"fast"}`},
		{"/v1/agent-notification-levels", `{}`},
		{"/v1/agent-notification-levels/set", `{"agentId":"a1","level":"all"}`},
		{"/v1/agent-notification-levels/server", `{"level":"all"}`},
	} {
		if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 400 {
			t.Errorf("unattached %s status = %d, want honest 400 (%v)", tc.path, res.Status, res.Body)
		}
	}
}

func TestAgentSettings2RoutesReopenPersistence(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	dir := t.TempDir()
	router := NewRouter(sqlStore, "test")
	router.WithAgentSettings2(AgentSettings2Deps{Agents: sqlStore, Model: sqlStore, Dir: dir})

	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/backup-models/update",
		`{"agentId":"a1","backupModels":{"automatic":false,"order":[{"provider":"codex","model":"mini","reasoningEffort":"low"}]}}`)
	if res.Status != 200 {
		t.Fatalf("backup update status = %d (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-speed/update", `{"agentId":"a1","speed":"ultrafast"}`)
	if res.Status != 200 {
		t.Fatalf("speed update status = %d (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-notification-levels/set", `{"agentId":"a1","level":"nothing"}`)
	if res.Status != 200 {
		t.Fatalf("notification set status = %d (%v)", res.Status, res.Body)
	}

	// A fresh router + stores over the same userData (the SQL store is
	// reopened in TestAgentSettings2StoreReopenPersistence; the
	// notification file is read on demand) sees every write.
	router2 := NewRouter(sqlStore, "test")
	router2.WithAgentSettings2(AgentSettings2Deps{Agents: sqlStore, Model: sqlStore, Dir: dir})
	got := readBackupSettings(t, router2, "a1")
	if got.BackupModels == nil || len(got.BackupModels.Order) != 1 ||
		got.BackupModels.Order[0].ReasoningEffort == nil || *got.BackupModels.Order[0].ReasoningEffort != "low" {
		t.Fatalf("backup after reopen = %+v, want the saved backup", got)
	}
	res = dispatchJSON(t, router2, "POST", "/v1/agent-speed", `{"agentId":"a1"}`)
	if speed := decodeMemoryBody[wireSpeed](t, res); speed.Speed == nil || *speed.Speed != "ultrafast" {
		t.Fatalf("speed after reopen = %+v, want ultrafast", speed)
	}
	res = dispatchJSON(t, router2, "POST", "/v1/agent-notification-levels", `{}`)
	snapshot := decodeMemoryBody[AgentNotificationLevelsSnapshot](t, res)
	if len(snapshot.Agents) != 1 || snapshot.Agents[0].Level != "nothing" {
		t.Fatalf("notification snapshot after reopen = %+v, want [a1 nothing]", snapshot)
	}
}
