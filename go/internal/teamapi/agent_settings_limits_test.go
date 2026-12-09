package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- agent-task-limit-v1 -------------------------------------------------------

func taskLimitFixture(t *testing.T) (*Router, *SQLStore, *store.DB) {
	t.Helper()
	sqlStore, db := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentTaskLimit(AgentTaskLimitDeps{Store: sqlStore})
	if len(announced) != 1 || announced[0] != AgentTaskLimitCapability {
		t.Fatalf("announced = %v, want [%s]", announced, AgentTaskLimitCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAgentTaskLimit: %v", err)
	}
	return router, sqlStore, db
}

type wireTaskLimit struct {
	TaskLimit *int `json:"taskLimit"`
}

func readTaskLimit(t *testing.T, router *Router, agentID string) wireTaskLimit {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"agentId": agentID})
	res := router.Dispatch(context.Background(), "POST", "/v1/admin/agents/task-limit", body)
	if res.Status != 200 {
		t.Fatalf("task-limit read %s status = %d, want 200 (%v)", agentID, res.Status, res.Body)
	}
	return decodeMemoryBody[wireTaskLimit](t, res)
}

func TestAgentTaskLimitRoundTripAndValidation(t *testing.T) {
	router, _, _ := taskLimitFixture(t)

	// Default: null.
	if got := readTaskLimit(t, router, "a1"); got.TaskLimit != nil {
		t.Fatalf("default taskLimit = %v, want null", *got.TaskLimit)
	}

	// Update to 2, read back 2.
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/task-limit/update", `{"agentId":"a1","taskLimit":2}`)
	if res.Status != 200 {
		t.Fatalf("update 2 status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireTaskLimit](t, res); got.TaskLimit == nil || *got.TaskLimit != 2 {
		t.Fatalf("update 2 = %+v, want taskLimit 2", got)
	}
	if got := readTaskLimit(t, router, "a1"); got.TaskLimit == nil || *got.TaskLimit != 2 {
		t.Fatalf("read after update = %+v, want taskLimit 2", got)
	}

	// Out of codec: 0, 5, 2.5 and "3" are all 400 and change
	// nothing.
	for _, invalid := range []string{
		`{"agentId":"a1","taskLimit":0}`,
		`{"agentId":"a1","taskLimit":5}`,
		`{"agentId":"a1","taskLimit":2.5}`,
		`{"agentId":"a1","taskLimit":"3"}`,
		`{"agentId":"a1","taskLimit":true}`,
		`{"agentId":"a1"}`,
	} {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/task-limit/update", invalid); res.Status != 400 {
			t.Errorf("update %s status = %d, want 400", invalid, res.Status)
		}
	}
	if got := readTaskLimit(t, router, "a1"); got.TaskLimit == nil || *got.TaskLimit != 2 {
		t.Fatalf("read after invalid updates = %+v, want unchanged 2", got)
	}

	// Null clears the key.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/task-limit/update", `{"agentId":"a1","taskLimit":null}`)
	if res.Status != 200 {
		t.Fatalf("update null status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireTaskLimit](t, res); got.TaskLimit != nil {
		t.Fatalf("update null = %+v, want taskLimit null", got)
	}
	if got := readTaskLimit(t, router, "a1"); got.TaskLimit != nil {
		t.Fatalf("read after clear = %+v, want null", got)
	}

	// Unknown agent: 404 on read and update.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/task-limit", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("ghost read status = %d, want 404", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/task-limit/update", `{"agentId":"ghost","taskLimit":2}`); res.Status != 404 {
		t.Fatalf("ghost update status = %d, want 404", res.Status)
	}

	// Admin-only.
	ctx := context.Background()
	member := memberPeer("member")
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/agents/task-limit/update", member, json.RawMessage(`{"agentId":"a1","taskLimit":3}`)); res.Status != 403 {
		t.Fatalf("member update status = %d, want 403", res.Status)
	}
}

func TestAgentTaskLimitReopenPersistence(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	for _, stmt := range strings.Split(sqlStoreSchema, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}
	if _, err := db.Exec(ctx, `INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', 'th1', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a1","name":"Rodin","threadId":"th1"}', 1)`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	sqlStore := NewSQLStore(db)
	router := NewRouter(sqlStore, "test")
	router.WithAgentTaskLimit(AgentTaskLimitDeps{Store: sqlStore})
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/task-limit/update", `{"agentId":"a1","taskLimit":4}`); res.Status != 200 {
		t.Fatalf("update 4 status = %d, want 200", res.Status)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Reopen over the same directory: the limit survives, and a
	// null clear persists too.
	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	sqlStore2 := NewSQLStore(db2)
	router2 := NewRouter(sqlStore2, "test")
	router2.WithAgentTaskLimit(AgentTaskLimitDeps{Store: sqlStore2})
	if got := readTaskLimit(t, router2, "a1"); got.TaskLimit == nil || *got.TaskLimit != 4 {
		t.Fatalf("taskLimit after reopen = %+v, want 4", got)
	}
	if res := dispatchJSON(t, router2, "POST", "/v1/admin/agents/task-limit/update", `{"agentId":"a1","taskLimit":null}`); res.Status != 200 {
		t.Fatalf("clear after reopen status = %d, want 200", res.Status)
	}
	if got := readTaskLimit(t, router2, "a1"); got.TaskLimit != nil {
		t.Fatalf("taskLimit after reopen+clear = %+v, want null", got)
	}
	// The key is deleted from agent_json, not stored as null.
	raw, found, err := sqlStore2.Agent(ctx, "a1")
	if err != nil || !found {
		t.Fatalf("agent after clear: found=%v err=%v", found, err)
	}
	if strings.Contains(string(raw), `"taskLimit"`) {
		t.Fatalf("agent_json after clear = %s, want taskLimit key deleted", raw)
	}
}

// --- agent-usage-limit-v1 ------------------------------------------------------

type fakeUsageSwitcher struct {
	calls []AgentUsageLimitSwitchRequest
}

func (f *fakeUsageSwitcher) SwitchAgentUsageLimit(ctx context.Context, req AgentUsageLimitSwitchRequest) error {
	f.calls = append(f.calls, req)
	return nil
}

func capabilityAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

func TestAgentUsageLimitNilSeamsAreHonest(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentUsageLimit(AgentUsageLimitDeps{Store: sqlStore})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a switcher", announced)
	}
	if capabilityAnnounced(router, AgentUsageLimitCapability) {
		t.Fatal("agent-usage-limit-v1 announced without a switcher")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Nil snapshot: honest empty lists (rendered [], not null).
	res := dispatchJSON(t, router, "POST", "/v1/agent-usage-limit/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	snapshot := decodeMemoryBody[AgentUsageLimitSnapshot](t, res)
	if len(snapshot.UsageLimits) != 0 || len(snapshot.UsageLimitedModels) != 0 || len(snapshot.FailedModels) != 0 {
		t.Fatalf("nil snapshot = %+v, want all lists empty", snapshot)
	}
	encoded, _ := json.Marshal(res.Body)
	if !strings.Contains(string(encoded), `"usageLimits":[]`) {
		t.Fatalf("list wire = %s, want usageLimits rendered []", encoded)
	}

	// Nil switcher: an honest 400 on a codec-valid body.
	res = dispatchJSON(t, router, "POST", "/v1/agent-usage-limit/switch",
		`{"agentId":"a1","provider":"opencode","model":"m","reasoningEffort":"high"}`)
	if res.Status != 400 {
		t.Fatalf("nil-switcher switch status = %d, want 400 (%v)", res.Status, res.Body)
	}
}

func TestAgentUsageLimitSwitchValidationAndForeignAccount(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	switcher := &fakeUsageSwitcher{}
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentUsageLimit(AgentUsageLimitDeps{Store: sqlStore, Switcher: switcher})
	if len(announced) != 1 || announced[0] != AgentUsageLimitCapability {
		t.Fatalf("announced = %v, want [%s] with a switcher", announced, AgentUsageLimitCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAgentUsageLimit: %v", err)
	}
	if !capabilityAnnounced(router, AgentUsageLimitCapability) {
		t.Fatal("agent-usage-limit-v1 not announced with a switcher wired")
	}

	// Codec violations: 400 each, switcher never called.
	invalids := []string{
		`{"agentId":"a1","provider":"Bad Provider","model":"m","reasoningEffort":"high"}`,
		`{"agentId":"a1","provider":"opencode","model":"","reasoningEffort":"high"}`,
		`{"agentId":"a1","provider":"opencode","model":"bad*model","reasoningEffort":"high"}`,
		`{"agentId":"a1","provider":"opencode","model":"m","reasoningEffort":""}`,
		`{"agentId":"a1","provider":"opencode","model":"m","reasoningEffort":"` + strings.Repeat("e", 33) + `"}`,
		`{"agentId":"a1","provider":"opencode","model":"m","reasoningEffort":"high","providerAccountId":"nope"}`,
		`{"agentId":"a1","provider":"opencode","model":"m","reasoningEffort":"high","providerAccountId":"a123"}`,
		`{"agentId":"a1","provider":"opencode","model":"m"}`,
		`{"agentId":"a1","provider":"opencode","model":"m","reasoningEffort":"high","extra":1}`,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/agent-usage-limit/switch", body); res.Status != 400 {
			t.Errorf("switch %s status = %d, want 400", body, res.Status)
		}
	}
	if len(switcher.calls) != 0 {
		t.Fatalf("switcher calls after invalids = %d, want 0", len(switcher.calls))
	}

	ctx := context.Background()
	foreign := "a0123456789abcdef"

	// Valid switch on the default account (member peer): applied.
	member := memberPeer("member")
	res := router.DispatchPeer(ctx, "POST", "/v1/agent-usage-limit/switch", member,
		json.RawMessage(`{"agentId":"a1","provider":"opencode","model":"other/model","reasoningEffort":"high","providerAccountId":"default"}`))
	if res.Status != 200 {
		t.Fatalf("valid switch status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(switcher.calls) != 1 {
		t.Fatalf("switcher calls = %d, want 1", len(switcher.calls))
	}
	call := switcher.calls[0]
	if call.AgentID != "a1" || call.Provider != "opencode" || call.Model != "other/model" || call.ReasoningEffort != "high" ||
		call.ProviderAccountID == nil || *call.ProviderAccountID != "default" {
		t.Fatalf("switcher call = %+v, want the validated request", call)
	}

	// Foreign account by a non-admin member: 403, not applied.
	body, _ := json.Marshal(map[string]string{
		"agentId": "a1", "provider": "opencode", "model": "m", "reasoningEffort": "high", "providerAccountId": foreign,
	})
	res = router.DispatchPeer(ctx, "POST", "/v1/agent-usage-limit/switch", member, body)
	if res.Status != 403 {
		t.Fatalf("foreign member switch status = %d, want 403 (%v)", res.Status, res.Body)
	}
	if len(switcher.calls) != 1 {
		t.Fatalf("switcher calls after foreign member = %d, want still 1", len(switcher.calls))
	}

	// The same foreign switch by an admin peer: applied.
	admin := memberPeer("admin")
	res = router.DispatchPeer(ctx, "POST", "/v1/agent-usage-limit/switch", admin, body)
	if res.Status != 200 {
		t.Fatalf("foreign admin switch status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(switcher.calls) != 2 || switcher.calls[1].ProviderAccountID == nil || *switcher.calls[1].ProviderAccountID != foreign {
		t.Fatalf("switcher calls after foreign admin = %+v, want the foreign account call", switcher.calls)
	}

	// Unknown agent: 404, not applied.
	res = router.DispatchPeer(ctx, "POST", "/v1/agent-usage-limit/switch", admin,
		json.RawMessage(`{"agentId":"ghost","provider":"opencode","model":"m","reasoningEffort":"high"}`))
	if res.Status != 404 {
		t.Fatalf("ghost switch status = %d, want 404", res.Status)
	}
	if len(switcher.calls) != 2 {
		t.Fatalf("switcher calls after ghost = %d, want still 2", len(switcher.calls))
	}
}

func TestAgentUsageLimitSnapshotSeamFilteringAndCap(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	resetsAt := 1_900_000_000_000.0
	account := "default"
	effort := "high"
	snapshot := func(ctx context.Context) (AgentUsageLimitSnapshot, error) {
		holds := make([]AgentUsageLimitEntry, 0, AgentUsageLimitListCap+1)
		for i := 0; i < AgentUsageLimitListCap+1; i++ {
			holds = append(holds, AgentUsageLimitEntry{AgentID: "a1", ResetsAt: &resetsAt})
		}
		return AgentUsageLimitSnapshot{
			UsageLimits: holds,
			UsageLimitedModels: []AgentUsageModelChoice{
				{Provider: "opencode", Model: "m1", ProviderAccountID: &account, ReasoningEffort: &effort},
				{Provider: "Bad Provider", Model: "m2"},
				{Provider: "opencode", Model: "bad*model"},
			},
			FailedModels: []AgentUsageModelChoice{
				{Provider: "opencode", Model: "m3"},
			},
		}, nil
	}
	router := NewRouter(sqlStore, "test")
	router.WithAgentUsageLimit(AgentUsageLimitDeps{Store: sqlStore, Snapshot: snapshot})

	res := dispatchJSON(t, router, "POST", "/v1/agent-usage-limit/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[AgentUsageLimitSnapshot](t, res)
	if len(got.UsageLimits) != AgentUsageLimitListCap {
		t.Fatalf("usageLimits len = %d, want cap %d", len(got.UsageLimits), AgentUsageLimitListCap)
	}
	if got.UsageLimits[0].ResetsAt == nil || *got.UsageLimits[0].ResetsAt != resetsAt {
		t.Fatalf("first hold = %+v, want resetsAt %v", got.UsageLimits[0], resetsAt)
	}
	if len(got.UsageLimitedModels) != 1 || got.UsageLimitedModels[0].Model != "m1" {
		t.Fatalf("usageLimitedModels = %+v, want only the valid m1 choice", got.UsageLimitedModels)
	}
	if len(got.FailedModels) != 1 || got.FailedModels[0].Model != "m3" {
		t.Fatalf("failedModels = %+v, want the m3 choice", got.FailedModels)
	}

	// Non-empty garbage body on the list: 400.
	if res := dispatchJSON(t, router, "POST", "/v1/agent-usage-limit/list", `{"x":1}`); res.Status != 400 {
		t.Fatalf("list with body status = %d, want 400", res.Status)
	}
}
