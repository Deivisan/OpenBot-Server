package teamapi

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// HostAnalytics hermetic tests: a real SQLite database in
// t.TempDir() via sqlStoreFixture (projection tables + agent a1, no
// schema_migrations, no agent_usage_*), plus the Go usage writer
// (agent_events_final lane) for the round trip. No network, no real
// userData, no keys.

func hostAnalyticsInt64(v int64) *int64 { return &v }

func TestHostAnalyticsEnsureSchemaFreshDB(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()

	if sqlStore.tableExists(ctx, "agent_usage_records") {
		t.Fatal("precondition: agent_usage_records must start absent")
	}
	if err := sqlStore.HostAnalyticsEnsureSchema(ctx); err != nil {
		t.Fatalf("HostAnalyticsEnsureSchema: %v", err)
	}
	// Idempotent: a second ensure (the attach path runs it once per
	// boot) is a no-op success.
	if err := sqlStore.HostAnalyticsEnsureSchema(ctx); err != nil {
		t.Fatalf("HostAnalyticsEnsureSchema (second call): %v", err)
	}
	for _, table := range []string{
		"schema_migrations", "agent_usage_records", "agent_usage_checkpoints",
		"agent_usage_activity", "agent_usage_skill_loads",
	} {
		if !sqlStore.tableExists(ctx, table) {
			t.Fatalf("table %s missing after ensure", table)
		}
	}
	// No fabricated provenance: the ensure creates the empty
	// schema_migrations table but inserts no row — in particular no
	// v15 row (a lone v15 would break Bun migration continuity).
	rows, err := db.Query(ctx, "SELECT COUNT(*) AS n FROM schema_migrations")
	if err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if n := rowString(rows[0], "n"); n != "0" && n != "" {
		t.Fatalf("schema_migrations rows = %s, want none after ensure", n)
	}
	if ready, err := sqlStore.HostAnalyticsSchemaReady(ctx); err != nil || ready {
		t.Fatalf("ready = %v err %v, want false/nil without the v15 row", ready, err)
	}

	// Column order is load-bearing (writer uses positional INSERTs):
	// pin the exact Bun order for the records table.
	info, err := db.Query(ctx, "PRAGMA table_info(agent_usage_records)")
	if err != nil {
		t.Fatalf("pragma table_info: %v", err)
	}
	var cols []string
	for _, row := range info {
		cols = append(cols, rowString(row, "name"))
	}
	want := []string{
		"agent_id", "record_id", "session_id", "turn_id", "provider", "model",
		"occurred_at", "tokens_json", "estimated_cost_usd", "rate_basis", "recorded_at",
	}
	if strings.Join(cols, ",") != strings.Join(want, ",") {
		t.Fatalf("agent_usage_records columns = %v, want Bun order %v", cols, want)
	}
}

func TestHostAnalyticsSchemaReadyGate(t *testing.T) {
	tests := []struct {
		name   string
		wantOK bool
	}{
		{name: "nothing", wantOK: false},
		{name: "v15 row only, no tables", wantOK: false},
		{name: "tables ensured, no v15 row", wantOK: false},
		{name: "v15 row and tables", wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sqlStore, db := sqlStoreFixture(t)
			ctx := context.Background()
			seedV15 := func() {
				t.Helper()
				analyticsExtExec(t, db, `CREATE TABLE IF NOT EXISTS schema_migrations (
					version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`)
				analyticsExtExec(t, db,
					`INSERT OR IGNORE INTO schema_migrations (version, applied_at)
					 VALUES (15, '2026-12-01T00:00:00.000Z')`)
			}
			switch tc.name {
			case "nothing":
			case "v15 row only, no tables":
				seedV15()
			case "tables ensured, no v15 row":
				if err := sqlStore.HostAnalyticsEnsureSchema(ctx); err != nil {
					t.Fatalf("ensure: %v", err)
				}
			case "v15 row and tables":
				seedV15()
				if err := sqlStore.HostAnalyticsEnsureSchema(ctx); err != nil {
					t.Fatalf("ensure: %v", err)
				}
			}
			ready, err := sqlStore.HostAnalyticsSchemaReady(ctx)
			if err != nil {
				t.Fatalf("SchemaReady: %v", err)
			}
			if ready != tc.wantOK {
				t.Fatalf("ready = %v, want %v", ready, tc.wantOK)
			}
		})
	}
}

func TestHostAnalyticsAttachWithoutV15Unannounced(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")

	announced := router.WithHostAnalytics(sqlStore)
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without the v15 row", announced)
	}
	for _, name := range router.Capabilities() {
		if name == AgentAnalyticsCapability || name == HostAnalyticsCapability {
			t.Fatalf("capability %s announced without the v15 schema", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The ensure ran (tables exist for the writer) but the routes
	// answer the honest schema failure, Bun parity.
	if !sqlStore.tableExists(ctx, "agent_usage_records") {
		t.Fatal("attach did not ensure agent_usage_records")
	}
	res := router.DispatchQuery(ctx, "GET", "/v1/agents/a1/analytics", PeerContext{},
		url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}}, nil)
	if res.Status != http.StatusInternalServerError {
		t.Fatalf("agent analytics without v15: status %d body %v, want 500", res.Status, res.Body)
	}
}

func TestHostAnalyticsWriterReaderRoundTrip(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	today := time.Now().UTC().Format("2006-01-02")

	// Go-era writes on a Go-created database: before this lane the
	// ensure did not exist and every writer below was a no-op.
	if err := sqlStore.HostAnalyticsEnsureSchema(ctx); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := sqlStore.AnalyticsFinalStartTurn(ctx, "a1", "s1", "t1", "opencode", "model-x"); err != nil {
		t.Fatalf("start turn: %v", err)
	}
	err := sqlStore.AnalyticsFinalRecordUsage(ctx, AgentEventsFinalUsageSample{
		AgentID: "a1", SessionID: "s1", TurnID: "t1",
		Provider: "opencode", Model: "model-x", CounterID: "counter-1",
		ReportedCost: func() *float64 { v := 0.5; return &v }(),
		Tokens: AnalyticsExtUsageTokens{
			UncachedInput: hostAnalyticsInt64(100), CachedInput: hostAnalyticsInt64(20),
			CacheCreation: hostAnalyticsInt64(0), Output: hostAnalyticsInt64(50),
		},
	})
	if err != nil {
		t.Fatalf("record usage: %v", err)
	}

	// Simulate the Bun host having migrated the shared file: the v15
	// row appears with its own applied_at (fixture only — production
	// code never inserts it). From here the strict gate passes and
	// the pre-v15 Go-era rows become visible to the reader.
	analyticsExtExec(t, db,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (15, '2000-01-01T00:00:00.000Z')`)

	// A user message recorded now passes the writer's v15 guard
	// (created_at >= applied_at) and lands in the report.
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if err := sqlStore.AnalyticsFinalRecordMessage(ctx, AgentEventsFinalMessageSample{
		AgentID: "a1", MessageID: "m-live", TurnID: "t1",
		Provider: "opencode", Model: "model-x", Author: "user", CreatedAt: now,
	}); err != nil {
		t.Fatalf("record message: %v", err)
	}

	router := NewRouter(sqlStore, "test")
	announced := router.WithHostAnalytics(sqlStore)
	if len(announced) != 2 || announced[0] != AgentAnalyticsCapability || announced[1] != HostAnalyticsCapability {
		t.Fatalf("announced = %v, want agent+host analytics (strict gate passed)", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	query := url.Values{"startDate": {today}, "endDate": {today}, "timeZone": {"UTC"}}
	host := router.DispatchQuery(ctx, "GET", "/v1/analytics", PeerContext{}, query, nil)
	if host.Status != http.StatusOK {
		t.Fatalf("host analytics: status %d body %v, want 200", host.Status, host.Body)
	}
	body, ok := host.Body.(AnalyticsExtHostReport)
	if !ok {
		t.Fatalf("host body type %T, want AnalyticsExtHostReport", host.Body)
	}
	if body.CollectionStartedAt != "2000-01-01T00:00:00.000Z" {
		t.Fatalf("collectionStartedAt = %q, want the v15 applied_at", body.CollectionStartedAt)
	}
	if body.Totals.ProcessedTokens != 170 || body.Totals.Turns != 1 ||
		body.Totals.UserMessages != 1 || body.Totals.Sessions != 1 {
		t.Fatalf("totals = %+v, want processed 170 (100+20+0+50), turns 1, user 1, sessions 1", body.Totals)
	}
	if body.Totals.EstimatedCostUsd == nil || *body.Totals.EstimatedCostUsd != 0.5 {
		t.Fatalf("estimatedCostUsd = %v, want 0.5", body.Totals.EstimatedCostUsd)
	}

	agent := router.DispatchQuery(ctx, "GET", "/v1/agents/a1/analytics", PeerContext{}, query, nil)
	if agent.Status != http.StatusOK {
		t.Fatalf("agent analytics: status %d body %v, want 200", agent.Status, agent.Body)
	}
	if ab, ok := agent.Body.(AnalyticsExtAgentReport); !ok || ab.Totals.ProcessedTokens != 170 {
		t.Fatalf("agent body = %+v, want processedTokens 170", agent.Body)
	}
}
