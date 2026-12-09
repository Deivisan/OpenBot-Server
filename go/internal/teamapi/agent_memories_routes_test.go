package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// agentMemoriesFixture builds a router over the SQL fixture store
// (agent a1) with the memories surface wired into a temp userData
// dir, plus the hook log.
func agentMemoriesFixture(t *testing.T) (*Router, *SQLStore, *store.DB, string, *[]string) {
	t.Helper()
	sqlStore, db := sqlStoreFixture(t)
	dir := t.TempDir()
	var changed []string
	router := NewRouter(sqlStore, "test")
	router.WithAgentMemories(AgentMemoriesDeps{
		Store:    sqlStore,
		Memories: sqlStore,
		Dir:      dir,
		OnMemoriesChanged: func(agentID string) {
			changed = append(changed, agentID)
		},
	})
	return router, sqlStore, db, dir, &changed
}

func decodeMemoryBody[T any](t *testing.T, res Result) T {
	t.Helper()
	var out T
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	return out
}

type wireMemory struct {
	ID           string  `json:"id"`
	AgentID      string  `json:"agentId"`
	BotID        string  `json:"botId"`
	Text         string  `json:"text"`
	Origin       string  `json:"origin"`
	SourceTurnID *string `json:"sourceTurnId"`
	CreatedAt    string  `json:"createdAt"`
	UpdatedAt    string  `json:"updatedAt"`
}

func TestAgentMemoriesBaselineCRUD(t *testing.T) {
	router, _, _, _, changed := agentMemoriesFixture(t)

	// Create: 201, v1 botId shape, hook fires.
	res := dispatchJSON(t, router, "POST", "/v1/agents/a1/memories", `{"text":"  Likes tea  "}`)
	if res.Status != 201 {
		t.Fatalf("create status = %d, want 201 (%v)", res.Status, res.Body)
	}
	created := decodeMemoryBody[wireMemory](t, res)
	if created.ID == "" || created.BotID != "a1" || created.Text != "Likes tea" || created.Origin != "manual" {
		t.Fatalf("created = %+v, want botId a1 trimmed manual", created)
	}
	if len(*changed) != 1 || (*changed)[0] != "a1" {
		t.Fatalf("changed = %v, want [a1]", *changed)
	}

	// List: array with one entry.
	res = dispatchJSON(t, router, "GET", "/v1/agents/a1/memories", "")
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200", res.Status)
	}
	list := decodeMemoryBody[[]wireMemory](t, res)
	if len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("list = %+v, want the created memory", list)
	}

	// Update.
	res = dispatchJSON(t, router, "PATCH", "/v1/agents/a1/memories/"+created.ID, `{"text":"Likes coffee"}`)
	if res.Status != 200 {
		t.Fatalf("patch status = %d, want 200 (%v)", res.Status, res.Body)
	}
	updated := decodeMemoryBody[wireMemory](t, res)
	if updated.Text != "Likes coffee" || updated.ID != created.ID {
		t.Fatalf("updated = %+v, want edited text same id", updated)
	}

	// Unknown memory: 404 on patch and delete.
	if res := dispatchJSON(t, router, "PATCH", "/v1/agents/a1/memories/memory-nope", `{"text":"x"}`); res.Status != 404 {
		t.Fatalf("patch unknown status = %d, want 404", res.Status)
	}
	if res := dispatchJSON(t, router, "DELETE", "/v1/agents/a1/memories/memory-nope", ""); res.Status != 404 {
		t.Fatalf("delete unknown status = %d, want 404", res.Status)
	}

	// Unknown agent: 404 everywhere.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/v1/agents/ghost/memories", ""},
		{"POST", "/v1/agents/ghost/memories", `{"text":"x"}`},
		{"DELETE", "/v1/agents/ghost/memories", ""},
	} {
		if res := dispatchJSON(t, router, tc.method, tc.path, tc.body); res.Status != 404 {
			t.Fatalf("%s %s status = %d, want 404", tc.method, tc.path, res.Status)
		}
	}

	// Delete one, then clear-all on an empty list is a 200 no-op.
	if res := dispatchJSON(t, router, "DELETE", "/v1/agents/a1/memories/"+created.ID, ""); res.Status != 200 {
		t.Fatalf("delete status = %d, want 200", res.Status)
	}
	if res := dispatchJSON(t, router, "GET", "/v1/agents/a1/memories", ""); res.Status != 200 {
		t.Fatalf("list after delete status = %d, want 200", res.Status)
	} else if list := decodeMemoryBody[[]wireMemory](t, res); len(list) != 0 {
		t.Fatalf("list after delete = %+v, want empty", list)
	}
	if res := dispatchJSON(t, router, "DELETE", "/v1/agents/a1/memories", ""); res.Status != 200 {
		t.Fatalf("clear status = %d, want 200", res.Status)
	}
	// Seed once more and clear for real.
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/memories", `{"text":"Again"}`)
	if res.Status != 201 {
		t.Fatalf("recreate status = %d, want 201", res.Status)
	}
	if res := dispatchJSON(t, router, "DELETE", "/v1/agents/a1/memories", ""); res.Status != 200 {
		t.Fatalf("clear status = %d, want 200", res.Status)
	}
	res = dispatchJSON(t, router, "GET", "/v1/agents/a1/memories", "")
	if list := decodeMemoryBody[[]wireMemory](t, res); len(list) != 0 {
		t.Fatalf("list after clear = %+v, want empty", list)
	}
}

func TestAgentMemoriesBaselineValidation(t *testing.T) {
	router, _, _, _, changed := agentMemoriesFixture(t)
	cases := []struct {
		name string
		body string
	}{
		{"empty text", `{"text":""}`},
		{"blank text", `{"text":"   "}`},
		{"missing text", `{}`},
		{"extra key", `{"text":"x","extra":1}`},
		{"non-string text", `{"text":3}`},
	}
	for _, tc := range cases {
		if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/memories", tc.body); res.Status != 400 {
			t.Errorf("%s: status = %d, want 400 (%v)", tc.name, res.Status, res.Body)
		}
	}
	// 501 UTF-16 units (ASCII) and 500 astral runes (1000 units).
	tooLong := `{"text":"` + strings.Repeat("x", 501) + `"}`
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/memories", tooLong); res.Status != 400 {
		t.Errorf("501 units: status = %d, want 400", res.Status)
	}
	astral := `{"text":"` + strings.Repeat("\U0001F600", 500) + `"}`
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/memories", astral); res.Status != 400 {
		t.Errorf("astral 1000 units: status = %d, want 400", res.Status)
	}
	// Exactly 500 UTF-16 units fits (250 astral runes).
	fits, _ := json.Marshal(map[string]string{"text": strings.Repeat("\U0001F600", 250)})
	if res := router.Dispatch(context.Background(), "POST", "/v1/agents/a1/memories", fits); res.Status != 201 {
		t.Fatalf("500-unit astral: status = %d, want 201 (%v)", res.Status, res.Body)
	}
	if len(*changed) != 1 {
		t.Fatalf("changed = %v, want one hook from the successful create only", *changed)
	}
}

func TestAgentMemoriesPageSelectionInclusion(t *testing.T) {
	router, sqlStore, _, _, changed := agentMemoriesFixture(t)
	ctx := context.Background()
	ids := []string{}
	for _, text := range []string{"Alpha", "Beta", "Gamma"} {
		memory, err := sqlStore.CreateAgentMemory(ctx, "a1", text, 256)
		if err != nil {
			t.Fatalf("seed %q: %v", text, err)
		}
		ids = append(ids, memory.ID)
	}

	// Page walk in id order.
	res := dispatchJSON(t, router, "POST", "/v1/agent-memories/page", `{"agentId":"a1","after":null}`)
	if res.Status != 200 {
		t.Fatalf("page status = %d, want 200 (%v)", res.Status, res.Body)
	}
	var page struct {
		Memories   []wireMemory `json:"memories"`
		NextCursor *string      `json:"nextCursor"`
	}
	page = decodeMemoryBody[struct {
		Memories   []wireMemory `json:"memories"`
		NextCursor *string      `json:"nextCursor"`
	}](t, res)
	if len(page.Memories) != 3 || page.NextCursor != nil {
		t.Fatalf("page = %+v, want 3 memories and no cursor", page)
	}
	for _, memory := range page.Memories {
		if memory.AgentID != "a1" {
			t.Fatalf("page memory = %+v, want agentId a1 (contract shape)", memory)
		}
	}
	sortedIDs := []string{}
	for _, memory := range page.Memories {
		sortedIDs = append(sortedIDs, memory.ID)
	}
	for i := 1; i < len(sortedIDs); i++ {
		if sortedIDs[i-1] >= sortedIDs[i] {
			t.Fatalf("page ids not ascending: %v", sortedIDs)
		}
	}
	// Second page after the first id: two remain.
	body, _ := json.Marshal(map[string]any{"agentId": "a1", "after": sortedIDs[0]})
	res = router.Dispatch(ctx, "POST", "/v1/agent-memories/page", body)
	page2 := decodeMemoryBody[struct {
		Memories   []wireMemory `json:"memories"`
		NextCursor *string      `json:"nextCursor"`
	}](t, res)
	if len(page2.Memories) != 2 {
		t.Fatalf("page2 = %+v, want 2 memories", page2)
	}

	// Selection snapshot, then a user inclusion change.
	res = dispatchJSON(t, router, "POST", "/v1/agent-memories/selection", `{"agentId":"a1","after":null}`)
	if res.Status != 200 {
		t.Fatalf("selection status = %d, want 200", res.Status)
	}
	var selection struct {
		AgentID     string                 `json:"agentId"`
		Selections  []AgentMemorySelection `json:"selections"`
		UsedBytes   int                    `json:"usedBytes"`
		BudgetBytes int                    `json:"budgetBytes"`
		NextCursor  *string                `json:"nextCursor"`
	}
	selection = decodeMemoryBody[struct {
		AgentID     string                 `json:"agentId"`
		Selections  []AgentMemorySelection `json:"selections"`
		UsedBytes   int                    `json:"usedBytes"`
		BudgetBytes int                    `json:"budgetBytes"`
		NextCursor  *string                `json:"nextCursor"`
	}](t, res)
	if selection.AgentID != "a1" || len(selection.Selections) != 3 || selection.BudgetBytes != 8192 {
		t.Fatalf("selection = %+v, want a1/3/8192", selection)
	}
	target := selection.Selections[0]
	changeBody, _ := json.Marshal(map[string]any{
		"agentId": "a1",
		"changes": []map[string]any{
			{"memoryId": target.MemoryID, "inclusion": "essential", "expectedRevision": target.Revision},
		},
	})
	before := len(*changed)
	res = router.Dispatch(ctx, "POST", "/v1/agent-memories/inclusion", changeBody)
	if res.Status != 200 {
		t.Fatalf("inclusion status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(*changed) != before+1 {
		t.Fatalf("changed = %v, want one hook from inclusion", *changed)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-memories/selection", `{"agentId":"a1","after":null}`)
	selection = decodeMemoryBody[struct {
		AgentID     string                 `json:"agentId"`
		Selections  []AgentMemorySelection `json:"selections"`
		UsedBytes   int                    `json:"usedBytes"`
		BudgetBytes int                    `json:"budgetBytes"`
		NextCursor  *string                `json:"nextCursor"`
	}](t, res)
	updated := selection.Selections[0]
	if updated.MemoryID != target.MemoryID || updated.Inclusion != "essential" ||
		!updated.UserControlled || updated.Revision != target.Revision+1 {
		t.Fatalf("selection after inclusion = %+v, want essential UC rev+1", updated)
	}
	if selection.UsedBytes <= 0 || selection.UsedBytes > selection.BudgetBytes {
		t.Fatalf("usedBytes = %d, want within budget", selection.UsedBytes)
	}

	// Stale revision, bad enum, oversize batch and unknown agent.
	staleBody, _ := json.Marshal(map[string]any{
		"agentId": "a1",
		"changes": []map[string]any{
			{"memoryId": target.MemoryID, "inclusion": "searchable", "expectedRevision": target.Revision},
		},
	})
	if res := router.Dispatch(ctx, "POST", "/v1/agent-memories/inclusion", staleBody); res.Status != 400 {
		t.Fatalf("stale inclusion status = %d, want 400", res.Status)
	}
	badEnum, _ := json.Marshal(map[string]any{
		"agentId": "a1",
		"changes": []map[string]any{
			{"memoryId": target.MemoryID, "inclusion": "pinned", "expectedRevision": 1},
		},
	})
	if res := router.Dispatch(ctx, "POST", "/v1/agent-memories/inclusion", badEnum); res.Status != 400 {
		t.Fatalf("bad enum status = %d, want 400", res.Status)
	}
	many := make([]map[string]any, 0, 26)
	for i := 0; i < 26; i++ {
		many = append(many, map[string]any{
			"memoryId": target.MemoryID, "inclusion": "searchable", "expectedRevision": 1,
		})
	}
	manyBody, _ := json.Marshal(map[string]any{"agentId": "a1", "changes": many})
	if res := router.Dispatch(ctx, "POST", "/v1/agent-memories/inclusion", manyBody); res.Status != 400 {
		t.Fatalf("26 changes status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/agent-memories/page", `{"agentId":"ghost","after":null}`); res.Status != 404 {
		t.Fatalf("page ghost status = %d, want 404", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/agent-memories/selection", `{"agentId":"a1"}`); res.Status != 400 {
		t.Fatalf("selection missing after status = %d, want 400", res.Status)
	}
}

func TestAgentMemoriesLimitRouteAndEnforcement(t *testing.T) {
	router, sqlStore, _, dir, _ := agentMemoriesFixture(t)
	ctx := context.Background()

	res := dispatchJSON(t, router, "POST", "/v1/admin/host/agent-memory-limit", `{}`)
	if res.Status != 200 {
		t.Fatalf("limit get status = %d, want 200", res.Status)
	}
	snapshot := decodeMemoryBody[struct {
		Limit   int   `json:"limit"`
		Choices []int `json:"choices"`
	}](t, res)
	if snapshot.Limit != 256 || len(snapshot.Choices) != 4 || snapshot.Choices[0] != 64 {
		t.Fatalf("snapshot = %+v, want 256/[64 128 256 512]", snapshot)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/agent-memory-limit/update", `{"limit":100}`); res.Status != 400 {
		t.Fatalf("limit 100 status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/agent-memory-limit/update", `{"limit":128}`); res.Status != 200 {
		t.Fatalf("limit 128 status = %d, want 200", res.Status)
	}
	// Persisted: a fresh store over the same dir reads it back.
	fresh := &MemoryLimitStore{Path: filepath.Join(dir, agentMemoryLimitPreferenceFile)}
	if got := fresh.Load(); got != 128 {
		t.Fatalf("persisted limit = %d, want 128", got)
	}

	// Enforcement through the route: pin the preference file to 64,
	// seed 64 facts directly, then one more HTTP create refuses.
	seeded := &MemoryLimitStore{Path: filepath.Join(dir, agentMemoryLimitPreferenceFile)}
	if _, err := seeded.Set(64); err != nil {
		t.Fatalf("seed limit: %v", err)
	}
	for i := 0; i < 64; i++ {
		text := "seed-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		if _, err := sqlStore.CreateAgentMemory(ctx, "a1", text, 512); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/memories", `{"text":"one too many"}`); res.Status != 400 {
		t.Fatalf("over-limit create status = %d, want 400 (%v)", res.Status, res.Body)
	}
}

func TestAgentMemoriesSettingsRoutes(t *testing.T) {
	router, _, _, _, _ := agentMemoriesFixture(t)

	// Browsing memory: default false, update persists.
	res := dispatchJSON(t, router, "POST", "/v1/admin/host/browsing-memory", `{}`)
	if res.Status != 200 {
		t.Fatalf("browsing get status = %d, want 200", res.Status)
	}
	if body := decodeMemoryBody[map[string]any](t, res); body["enabled"] != false {
		t.Fatalf("browsing default = %v, want false", body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/host/browsing-memory/update", `{"enabled":true}`)
	if res.Status != 200 {
		t.Fatalf("browsing update status = %d, want 200", res.Status)
	}
	if body := decodeMemoryBody[map[string]any](t, res); body["enabled"] != true {
		t.Fatalf("browsing after update = %v, want true", body)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/browsing-memory/update", `{"enabled":"yes"}`); res.Status != 400 {
		t.Fatalf("browsing bad type status = %d, want 400", res.Status)
	}

	// Memory review: served (settings) with the Bun defaults, even
	// though the capability is unannounced.
	res = dispatchJSON(t, router, "POST", "/v1/admin/host/memory-review", `{}`)
	if res.Status != 200 {
		t.Fatalf("review get status = %d, want 200", res.Status)
	}
	snapshot := decodeMemoryBody[struct {
		Interval int   `json:"interval"`
		Choices  []int `json:"choices"`
	}](t, res)
	if snapshot.Interval != 20 || len(snapshot.Choices) != 4 || snapshot.Choices[3] != 40 {
		t.Fatalf("review snapshot = %+v, want 20/[0 10 20 40]", snapshot)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/memory-review/update", `{"interval":15}`); res.Status != 400 {
		t.Fatalf("review 15 status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/memory-review/update", `{"interval":0}`); res.Status != 200 {
		t.Fatalf("review 0 status = %d, want 200", res.Status)
	}
	// Settings reads reject a non-empty body (exact empty codec).
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/memory-review", `{"x":1}`); res.Status != 400 {
		t.Fatalf("review get with body status = %d, want 400", res.Status)
	}
}

func TestAgentMemoriesBuiltinAndSource(t *testing.T) {
	router, _, _, _, _ := agentMemoriesFixture(t)

	// Builtin defaults to on (no flags stored).
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/builtin-memory", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("builtin get status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if body := decodeMemoryBody[map[string]any](t, res); body["memory"] != true {
		t.Fatalf("builtin default = %v, want true", body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/builtin-memory/update", `{"agentId":"a1","memory":false}`)
	if res.Status != 200 {
		t.Fatalf("builtin update status = %d, want 200", res.Status)
	}
	if body := decodeMemoryBody[map[string]any](t, res); body["memory"] != false {
		t.Fatalf("builtin after update = %v, want false", body)
	}
	// Source tracks the choice: off now.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source", `{"agentId":"a1"}`)
	if body := decodeMemoryBody[map[string]any](t, res); body["memory"] != "off" || body["account"] != nil {
		t.Fatalf("source after builtin off = %v, want off/null", body)
	}
	// Back to openbot through the source update.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source/update", `{"agentId":"a1","memory":"openbot"}`)
	if res.Status != 200 {
		t.Fatalf("source openbot status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if body := decodeMemoryBody[map[string]any](t, res); body["memory"] != "openbot" {
		t.Fatalf("source after openbot = %v, want openbot", body)
	}
	// External apps: shape errors 400, account refusal 400 (no
	// MCP producer), unknown agent 404.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source/update", `{"agentId":"a1","memory":"hindsight"}`); res.Status != 400 {
		t.Fatalf("hindsight without server status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source/update", `{"agentId":"a1","memory":"hindsight","mcpServerId":"memory-hindsight-a1"}`); res.Status != 400 {
		t.Fatalf("hindsight with server status = %d, want 400 (no account producer)", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source/update", `{"agentId":"a1","memory":"bogus"}`); res.Status != 400 {
		t.Fatalf("bogus choice status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source/update", `{"agentId":"ghost","memory":"off"}`); res.Status != 404 {
		t.Fatalf("source ghost status = %d, want 404", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/builtin-memory", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("builtin ghost status = %d, want 404", res.Status)
	}
}

func TestAgentMemoriesSourceAccountFromFlags(t *testing.T) {
	router, sqlStore, _, _, _ := agentMemoriesFixture(t)
	ctx := context.Background()
	on := true
	src := &AgentMemorySource{App: "mem0", MCPServerID: "memory-mem0-a1"}
	if err := sqlStore.SetAgentMemoryFlags(ctx, "a1", &on, src, false); err != nil {
		t.Fatalf("SetFlags: %v", err)
	}
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("source get status = %d, want 200", res.Status)
	}
	var body struct {
		Memory  string `json:"memory"`
		Account *struct {
			MCPServerID string `json:"mcpServerId"`
			Name        string `json:"name"`
			SignedIn    bool   `json:"signedIn"`
		} `json:"account"`
	}
	body = decodeMemoryBody[struct {
		Memory  string `json:"memory"`
		Account *struct {
			MCPServerID string `json:"mcpServerId"`
			Name        string `json:"name"`
			SignedIn    bool   `json:"signedIn"`
		} `json:"account"`
	}](t, res)
	if body.Memory != "mem0" || body.Account == nil || body.Account.MCPServerID != "memory-mem0-a1" ||
		body.Account.Name != "Mem0" || body.Account.SignedIn {
		t.Fatalf("source = %+v, want mem0 account Mem0 unsigned", body)
	}
	// Builtin reads false while an external source is active, and
	// updating it clears the source (Bun parity).
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/builtin-memory", `{"agentId":"a1"}`)
	if body := decodeMemoryBody[map[string]any](t, res); body["memory"] != false {
		t.Fatalf("builtin with mem0 = %v, want false", body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/builtin-memory/update", `{"agentId":"a1","memory":true}`)
	if res.Status != 200 {
		t.Fatalf("builtin update status = %d, want 200", res.Status)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/memory-source", `{"agentId":"a1"}`)
	if body := decodeMemoryBody[map[string]any](t, res); body["memory"] != "openbot" || body["account"] != nil {
		t.Fatalf("source after builtin on = %v, want openbot/null", body)
	}
}

func TestAgentMemoriesAnnouncementAndGating(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	dir := t.TempDir()
	router := NewRouter(sqlStore, "test")

	// Unwired: routes absent (404), validation still passes.
	if res := dispatchJSON(t, router, "POST", "/v1/agent-memories/page", `{"agentId":"a1","after":null}`); res.Status != 404 {
		t.Fatalf("unwired page status = %d, want 404", res.Status)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("unwired Validate: %v", err)
	}
	for _, cap := range router.Capabilities() {
		if cap == AgentMemoriesCapability {
			t.Fatal("agent-memories-v1 announced before wiring")
		}
	}

	announced := router.WithAgentMemories(AgentMemoriesDeps{
		Store: sqlStore, Memories: sqlStore, Dir: dir,
	})
	if err := router.Validate(); err != nil {
		t.Fatalf("wired Validate: %v", err)
	}
	want := map[string]bool{
		AgentMemoriesCapability: true, AgentMemoryLimitCapability: true,
		AgentBuiltinMemoryCapability: true, BrowsingMemoryCapability: true,
	}
	for _, name := range announced {
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("announced missing %v (got %v)", want, announced)
	}
	for _, cap := range router.Capabilities() {
		switch cap {
		case AgentMemorySourceCapability, MemoryReviewCapability, MemoryChangesCapability:
			t.Fatalf("%s announced but its producer is partial/absent", cap)
		}
	}

	// Admin gating: a member peer is refused on admin routes
	// (settings + inclusion), allowed on reads.
	ctx := context.Background()
	member := memberPeer("member")
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/host/agent-memory-limit", member, json.RawMessage(`{}`)); res.Status != 403 {
		t.Fatalf("member limit get status = %d, want 403", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-memories/inclusion", member, json.RawMessage(`{"agentId":"a1","changes":[]}`)); res.Status != 403 {
		t.Fatalf("member inclusion status = %d, want 403", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-memories/selection", member, json.RawMessage(`{"agentId":"a1","after":null}`)); res.Status != 200 {
		t.Fatalf("member selection status = %d, want 200", res.Status)
	}
	admin := memberPeer("admin")
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/host/agent-memory-limit", admin, json.RawMessage(`{}`)); res.Status != 200 {
		t.Fatalf("admin limit get status = %d, want 200", res.Status)
	}
}

func TestAgentMemoriesPreferenceFilesSurviveRewire(t *testing.T) {
	router, sqlStore, _, dir, _ := agentMemoriesFixture(t)
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/agent-memory-limit/update", `{"limit":512}`); res.Status != 200 {
		t.Fatalf("limit update status = %d, want 200", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/browsing-memory/update", `{"enabled":true}`); res.Status != 200 {
		t.Fatalf("browsing update status = %d, want 200", res.Status)
	}
	// The Bun-shaped files exist with the expected contents.
	raw, err := os.ReadFile(filepath.Join(dir, agentMemoryLimitPreferenceFile))
	if err != nil {
		t.Fatalf("read limit file: %v", err)
	}
	var limitFile struct {
		Version int `json:"version"`
		Limit   int `json:"limit"`
	}
	if err := json.Unmarshal(raw, &limitFile); err != nil || limitFile.Version != 1 || limitFile.Limit != 512 {
		t.Fatalf("limit file = %s (%v), want version 1 limit 512", raw, err)
	}
	// A fresh router over the same dir reads both back.
	router2 := NewRouter(sqlStore, "test")
	router2.WithAgentMemories(AgentMemoriesDeps{Store: sqlStore, Memories: sqlStore, Dir: dir})
	res := dispatchJSON(t, router2, "POST", "/v1/admin/host/agent-memory-limit", `{}`)
	if body := decodeMemoryBody[map[string]any](t, res); body["limit"] != float64(512) {
		t.Fatalf("limit after rewire = %v, want 512", body)
	}
	res = dispatchJSON(t, router2, "POST", "/v1/admin/host/browsing-memory", `{}`)
	if body := decodeMemoryBody[map[string]any](t, res); body["enabled"] != true {
		t.Fatalf("browsing after rewire = %v, want true", body)
	}
}
