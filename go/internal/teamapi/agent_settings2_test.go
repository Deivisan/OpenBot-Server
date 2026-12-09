package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- agent_json flags: backup models (agent-backup-models-v1) -----------------

func strPtr2(value string) *string { return &value }

func TestAgentBackupModelsStoreRoundTrip(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()

	// Defaults: unset, agent found.
	backup, ret, found, err := sqlStore.AgentBackupModelsConfig(ctx, "a1")
	if err != nil || !found || backup != nil || ret != nil {
		t.Fatalf("default config = (%v, %v, found=%v, %v), want (nil, nil, true, nil)", backup, ret, found, err)
	}

	// Unknown agent: not found on read, ErrAgentNotFound on write.
	if _, _, found, err := sqlStore.AgentBackupModelsConfig(ctx, "ghost"); err != nil || found {
		t.Fatalf("ghost config = (found=%v, %v), want (false, nil)", found, err)
	}
	saved := &AgentBackupModels{
		Automatic: true,
		Order: []AgentBackupModelChoice{
			{Provider: "opencode", Model: "big/model", ProviderAccountID: strPtr2("default"), ReasoningEffort: strPtr2("high")},
			{Provider: "codex", Model: "mini"},
		},
	}
	if err := sqlStore.SetAgentBackupModelsConfig(ctx, "ghost", saved); err != ErrAgentNotFound {
		t.Fatalf("set ghost err = %v, want ErrAgentNotFound", err)
	}

	// Round trip, including the effort surface.
	if err := sqlStore.SetAgentBackupModelsConfig(ctx, "a1", saved); err != nil {
		t.Fatalf("set backup: %v", err)
	}
	got, _, found, err := sqlStore.AgentBackupModelsConfig(ctx, "a1")
	if err != nil || !found || got == nil || !got.Automatic || len(got.Order) != 2 {
		t.Fatalf("read back = %+v (found=%v, %v), want the saved backup", got, found, err)
	}
	first := got.Order[0]
	if first.Provider != "opencode" || first.Model != "big/model" ||
		first.ProviderAccountID == nil || *first.ProviderAccountID != "default" ||
		first.ReasoningEffort == nil || *first.ReasoningEffort != "high" {
		t.Fatalf("first choice = %+v, want opencode/big/model/default/high", first)
	}
	if got.Order[1].ProviderAccountID != nil || got.Order[1].ReasoningEffort != nil {
		t.Fatalf("second choice = %+v, want no account/effort", got.Order[1])
	}

	// Invalid values refuse at the store layer too.
	for name, bad := range map[string]*AgentBackupModels{
		"bad provider": {Automatic: true, Order: []AgentBackupModelChoice{{Provider: "Bad Provider", Model: "m"}}},
		"bad model":    {Automatic: true, Order: []AgentBackupModelChoice{{Provider: "opencode", Model: "bad*model"}}},
		"bad account":  {Automatic: true, Order: []AgentBackupModelChoice{{Provider: "opencode", Model: "m", ProviderAccountID: strPtr2("a123")}}},
		"bad effort":   {Automatic: true, Order: []AgentBackupModelChoice{{Provider: "opencode", Model: "m", ReasoningEffort: strPtr2("banana")}}},
	} {
		if err := sqlStore.SetAgentBackupModelsConfig(ctx, "a1", bad); err == nil {
			t.Errorf("%s: set accepted an invalid backup", name)
		}
	}
	tooMany := &AgentBackupModels{Automatic: false, Order: make([]AgentBackupModelChoice, AgentBackupModelLimit+1)}
	for i := range tooMany.Order {
		tooMany.Order[i] = AgentBackupModelChoice{Provider: "opencode", Model: "m"}
	}
	if err := sqlStore.SetAgentBackupModelsConfig(ctx, "a1", tooMany); err == nil {
		t.Error("9-choice order: set accepted an over-limit backup")
	}

	// Null clear deletes the key from agent_json.
	if err := sqlStore.SetAgentBackupModelsConfig(ctx, "a1", nil); err != nil {
		t.Fatalf("clear backup: %v", err)
	}
	if backup, _, _, _ := sqlStore.AgentBackupModelsConfig(ctx, "a1"); backup != nil {
		t.Fatalf("after clear backup = %+v, want nil", backup)
	}
	raw, found, err := sqlStore.Agent(ctx, "a1")
	if err != nil || !found {
		t.Fatalf("agent after clear: found=%v err=%v", found, err)
	}
	if strings.Contains(string(raw), `"backupModels"`) {
		t.Fatalf("agent_json after clear = %s, want backupModels key deleted", raw)
	}
	// The seeded agent record survived the rewrites.
	if !strings.Contains(string(raw), `"Rodin"`) {
		t.Fatalf("agent_json lost its seed: %s", raw)
	}
	_ = db
}

func TestAgentStoredUsageLimitReturnRead(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()

	// Seed a Bun-shaped agent_json carrying usageLimitReturn (with the
	// fields the wire codec does not project) directly in SQL.
	seed := `{"id":"a1","name":"Rodin","threadId":"th1",` +
		`"usageLimitReturn":{"provider":"opencode","model":"small/model","reasoningEffort":"low","providerAccountId":"default","cause":"limit","fastMode":true},` +
		`"backupModels":{"automatic":false,"order":[{"provider":"codex","model":"mini","reasoningEffort":"medium"}]}}`
	if _, err := db.Exec(ctx, "UPDATE projection_agents SET agent_json = ? WHERE agent_id = 'a1'", seed); err != nil {
		t.Fatalf("seed agent_json: %v", err)
	}
	backup, ret, found, err := sqlStore.AgentBackupModelsConfig(ctx, "a1")
	if err != nil || !found {
		t.Fatalf("config: found=%v err=%v", found, err)
	}
	if ret == nil || ret.Provider != "opencode" || ret.Model != "small/model" || ret.ReasoningEffort != "low" ||
		ret.ProviderAccountID == nil || *ret.ProviderAccountID != "default" {
		t.Fatalf("usageLimitReturn = %+v, want the seeded wire shape", ret)
	}
	if backup == nil || backup.Automatic || len(backup.Order) != 1 ||
		backup.Order[0].ReasoningEffort == nil || *backup.Order[0].ReasoningEffort != "medium" {
		t.Fatalf("backup = %+v, want the seeded backup", backup)
	}

	// A malformed return (non-enum effort) reads leniently as unset.
	bad := `{"id":"a1","usageLimitReturn":{"provider":"opencode","model":"m","reasoningEffort":"banana"}}`
	if _, err := db.Exec(ctx, "UPDATE projection_agents SET agent_json = ? WHERE agent_id = 'a1'", bad); err != nil {
		t.Fatalf("seed bad agent_json: %v", err)
	}
	if _, ret, _, err := sqlStore.AgentBackupModelsConfig(ctx, "a1"); err != nil || ret != nil {
		t.Fatalf("malformed return = %+v, %v, want (nil, nil)", ret, err)
	}
}

// --- agent_json flags: fast mode / speed --------------------------------------

func TestAgentFastModeFlagsStore(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	fastMode, ultrafast, found, err := sqlStore.AgentFastModeFlags(ctx, "a1")
	if err != nil || !found || fastMode != nil || ultrafast != nil {
		t.Fatalf("defaults = (%v, %v, found=%v, %v), want (nil, nil, true, nil)", fastMode, ultrafast, found, err)
	}
	if speed := AgentSpeedOf(fastMode, false); speed != nil {
		t.Fatalf("default speed = %q, want null", *speed)
	}
	if _, _, found, err := sqlStore.AgentFastModeFlags(ctx, "ghost"); err != nil || found {
		t.Fatalf("ghost flags = (found=%v, %v), want (false, nil)", found, err)
	}
	if err := sqlStore.SetAgentFastModeFlags(ctx, "ghost", true, false); err != ErrAgentNotFound {
		t.Fatalf("set ghost err = %v, want ErrAgentNotFound", err)
	}

	// fast + ultrafast: both stored, speed derives "ultrafast".
	if err := sqlStore.SetAgentFastModeFlags(ctx, "a1", true, true); err != nil {
		t.Fatalf("set fast+ultra: %v", err)
	}
	fastMode, ultrafast, _, _ = sqlStore.AgentFastModeFlags(ctx, "a1")
	if fastMode == nil || !*fastMode || ultrafast == nil || !*ultrafast {
		t.Fatalf("flags = (%v, %v), want (true, true)", fastMode, ultrafast)
	}
	if speed := AgentSpeedOf(fastMode, ultrafastValue(ultrafast)); speed == nil || *speed != "ultrafast" {
		t.Fatalf("speed = %v, want ultrafast", speed)
	}

	// fast without ultrafast: the ultrafast key is deleted.
	if err := sqlStore.SetAgentFastModeFlags(ctx, "a1", true, false); err != nil {
		t.Fatalf("set fast: %v", err)
	}
	raw, _, _ := sqlStore.Agent(ctx, "a1")
	if strings.Contains(string(raw), `"ultrafast"`) {
		t.Fatalf("agent_json = %s, want ultrafast key deleted", raw)
	}
	fastMode, ultrafast, _, _ = sqlStore.AgentFastModeFlags(ctx, "a1")
	if speed := AgentSpeedOf(fastMode, ultrafastValue(ultrafast)); speed == nil || *speed != "fast" {
		t.Fatalf("speed after fast = %v, want fast", speed)
	}

	// standard: fastMode stored false, ultrafast still absent.
	if err := sqlStore.SetAgentFastModeFlags(ctx, "a1", false, true); err != nil {
		t.Fatalf("set standard: %v", err)
	}
	fastMode, ultrafast, _, _ = sqlStore.AgentFastModeFlags(ctx, "a1")
	if fastMode == nil || *fastMode || ultrafast != nil {
		t.Fatalf("flags after standard = (%v, %v), want (false, nil)", fastMode, ultrafast)
	}
	if speed := AgentSpeedOf(fastMode, false); speed == nil || *speed != "standard" {
		t.Fatalf("speed = %v, want standard", speed)
	}

	// The derivation helpers round trip every speed.
	for speed, wantFast := range map[string]bool{"standard": false, "fast": true, "ultrafast": true} {
		fast, ultra, ok := AgentFastModeOf(speed)
		if !ok {
			t.Fatalf("AgentFastModeOf(%q) not ok", speed)
		}
		wantUltrafast := speed == "ultrafast"
		if fast != wantFast || ultra != wantUltrafast {
			t.Errorf("AgentFastModeOf(%q) = (%v, %v), want (%v, %v)", speed, fast, ultra, wantFast, wantUltrafast)
		}
		if back := AgentSpeedOf(&fast, ultra); back == nil || *back != speed {
			t.Errorf("round trip %q back = %v", speed, back)
		}
	}
	if _, _, ok := AgentFastModeOf("turbo"); ok {
		t.Error("AgentFastModeOf(turbo) ok, want not ok")
	}
}

// --- notification levels file store -------------------------------------------

func TestAgentNotificationLevelsStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, AgentNotificationLevelsFile)
	s := &AgentNotificationLevelsStore{Path: path}

	// Default: server null, agents [] (never null).
	snapshot := s.Snapshot("owner", nil)
	if snapshot.Server != nil || snapshot.Agents == nil || len(snapshot.Agents) != 0 {
		t.Fatalf("default snapshot = %+v, want {null, []}", snapshot)
	}

	// Set agent + server levels; snapshot preserves insertion order.
	if _, err := s.SetAgentNotificationLevel("owner", "a1", strPtr2("needs-me")); err != nil {
		t.Fatalf("set a1: %v", err)
	}
	if _, err := s.SetAgentNotificationLevel("owner", "a2", strPtr2("nothing")); err != nil {
		t.Fatalf("set a2: %v", err)
	}
	if _, err := s.SetServerNotificationLevel("owner", strPtr2("all")); err != nil {
		t.Fatalf("set server: %v", err)
	}
	snapshot = s.Snapshot("owner", nil)
	if snapshot.Server == nil || *snapshot.Server != "all" || len(snapshot.Agents) != 2 ||
		snapshot.Agents[0].AgentID != "a1" || snapshot.Agents[0].Level != "needs-me" ||
		snapshot.Agents[1].AgentID != "a2" || snapshot.Agents[1].Level != "nothing" {
		t.Fatalf("snapshot = %+v, want server all + [a1 needs-me, a2 nothing]", snapshot)
	}

	// Hidden agents filter out of the snapshot but stay stored.
	filtered := s.Snapshot("owner", map[string]bool{"a1": true})
	if len(filtered.Agents) != 1 || filtered.Agents[0].AgentID != "a2" {
		t.Fatalf("filtered snapshot = %+v, want only a2", filtered)
	}
	if snapshot = s.Snapshot("owner", nil); len(snapshot.Agents) != 2 {
		t.Fatalf("unfiltered after filter = %+v, want a1 still stored", snapshot)
	}

	// Members are isolated.
	if other := s.Snapshot("member-9", nil); other.Server != nil || len(other.Agents) != 0 {
		t.Fatalf("other member snapshot = %+v, want empty", other)
	}

	// Update keeps position; null deletes.
	if _, err := s.SetAgentNotificationLevel("owner", "a1", strPtr2("all")); err != nil {
		t.Fatalf("update a1: %v", err)
	}
	snapshot = s.Snapshot("owner", nil)
	if len(snapshot.Agents) != 2 || snapshot.Agents[0].AgentID != "a1" || snapshot.Agents[0].Level != "all" {
		t.Fatalf("after in-place update = %+v, want a1 first with all", snapshot.Agents)
	}
	if _, err := s.SetAgentNotificationLevel("owner", "a1", nil); err != nil {
		t.Fatalf("delete a1: %v", err)
	}
	if snapshot = s.Snapshot("owner", nil); len(snapshot.Agents) != 1 || snapshot.Agents[0].AgentID != "a2" {
		t.Fatalf("after delete = %+v, want only a2", snapshot.Agents)
	}

	// Invalid writes refuse and change nothing.
	if _, err := s.SetAgentNotificationLevel("owner", "a3", strPtr2("sometimes")); err == nil {
		t.Error("set sometimes level accepted")
	}
	if _, err := s.SetServerNotificationLevel("owner", strPtr2("loud")); err == nil {
		t.Error("set loud server level accepted")
	}
	if snapshot = s.Snapshot("owner", nil); len(snapshot.Agents) != 1 {
		t.Fatalf("snapshot after invalid writes = %+v, want unchanged", snapshot)
	}

	// The file is the Bun v2 shape and a fresh store over the same
	// path reads it back (reopen persistence).
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read preference file: %v", err)
	}
	var file struct {
		Version int                        `json:"version"`
		Members map[string]json.RawMessage `json:"members"`
	}
	if err := json.Unmarshal(data, &file); err != nil || file.Version != 2 {
		t.Fatalf("file = %s (version %d, %v), want a v2 file", data, file.Version, err)
	}
	reopened := &AgentNotificationLevelsStore{Path: path}
	if snapshot = reopened.Snapshot("owner", nil); snapshot.Server == nil || *snapshot.Server != "all" ||
		len(snapshot.Agents) != 1 || snapshot.Agents[0].AgentID != "a2" {
		t.Fatalf("reopened snapshot = %+v, want server all + [a2]", snapshot)
	}

	// Clearing everything prunes the member from the file (the Bun
	// #update filter), and the key reads empty again.
	if _, err := reopened.SetServerNotificationLevel("owner", nil); err != nil {
		t.Fatalf("clear server: %v", err)
	}
	if _, err := reopened.SetAgentNotificationLevel("owner", "a2", nil); err != nil {
		t.Fatalf("clear a2: %v", err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "owner") {
		t.Fatalf("file after clear = %s, want the owner member pruned", data)
	}
}

func TestAgentNotificationLevelsStoreCapAndV1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, AgentNotificationLevelsFile)
	s := &AgentNotificationLevelsStore{Path: path}

	// Keep-newest rule: the 1001st distinct agent drops the oldest.
	for i := 0; i < AgentNotificationLevelsLimit+1; i++ {
		id := fmt.Sprintf("agent-%04d", i)
		if _, err := s.SetAgentNotificationLevel("owner", id, strPtr2("all")); err != nil {
			t.Fatalf("set %s: %v", id, err)
		}
	}
	snapshot := s.Snapshot("owner", nil)
	if len(snapshot.Agents) != AgentNotificationLevelsLimit {
		t.Fatalf("capped snapshot agents = %d, want %d", len(snapshot.Agents), AgentNotificationLevelsLimit)
	}
	if snapshot.Agents[0].AgentID != "agent-0001" {
		t.Fatalf("oldest kept = %q, want agent-0001 (agent-0000 dropped)", snapshot.Agents[0].AgentID)
	}

	// A Bun v1 file (members hold the agents record directly) reads
	// with a null server level.
	v1Path := filepath.Join(dir, "v1.json")
	v1 := `{"version":1,"members":{"owner":{"a9":"nothing","bad":"loud"}}}`
	if err := os.WriteFile(v1Path, []byte(v1), 0o644); err != nil {
		t.Fatalf("write v1 file: %v", err)
	}
	v1Store := &AgentNotificationLevelsStore{Path: v1Path}
	snapshot = v1Store.Snapshot("owner", nil)
	if snapshot.Server != nil || len(snapshot.Agents) != 1 ||
		snapshot.Agents[0].AgentID != "a9" || snapshot.Agents[0].Level != "nothing" {
		t.Fatalf("v1 snapshot = %+v, want {null, [a9 nothing]} (invalid level dropped)", snapshot)
	}
}

// --- reopen persistence over a real database -----------------------------------

func TestAgentSettings2StoreReopenPersistence(t *testing.T) {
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
	backup := &AgentBackupModels{
		Automatic: true,
		Order:     []AgentBackupModelChoice{{Provider: "codex", Model: "mini", ReasoningEffort: strPtr2("low")}},
	}
	if err := sqlStore.SetAgentBackupModelsConfig(ctx, "a1", backup); err != nil {
		t.Fatalf("set backup: %v", err)
	}
	if err := sqlStore.SetAgentFastModeFlags(ctx, "a1", true, true); err != nil {
		t.Fatalf("set fast flags: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	sqlStore2 := NewSQLStore(db2)
	got, _, found, err := sqlStore2.AgentBackupModelsConfig(ctx, "a1")
	if err != nil || !found || got == nil || len(got.Order) != 1 ||
		got.Order[0].ReasoningEffort == nil || *got.Order[0].ReasoningEffort != "low" {
		t.Fatalf("backup after reopen = %+v (found=%v, %v), want the saved backup", got, found, err)
	}
	fastMode, ultrafast, found, err := sqlStore2.AgentFastModeFlags(ctx, "a1")
	if err != nil || !found || fastMode == nil || !*fastMode || ultrafast == nil || !*ultrafast {
		t.Fatalf("flags after reopen = (%v, %v, found=%v, %v), want (true, true, true, nil)", fastMode, ultrafast, found, err)
	}
}
