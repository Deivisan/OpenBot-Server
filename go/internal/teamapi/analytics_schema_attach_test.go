package teamapi

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// Analytics schema attach hermetic tests (lane analytics_schema):
// a real SQLite database in t.TempDir() via sqlStoreFixture (the
// Go-created shape: partial projection tables, no
// schema_migrations, no agent_usage_*). The attach must apply the
// real Bun migrations 8..15 — continuous history included — so the
// pair announces with genuine v15 provenance and the Go writer's
// rows become visible to the reader with no fixture-inserted
// marker. No network, no real userData, no keys.

func analyticsSchemaTestVersions(t *testing.T, db interface {
	Query(ctx context.Context, query string, args ...any) ([]map[string]any, error)
}) map[int64]string {
	t.Helper()
	rows, err := db.Query(context.Background(),
		"SELECT version, applied_at FROM schema_migrations ORDER BY version")
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	out := make(map[int64]string, len(rows))
	for _, row := range rows {
		out[rowInt(row, "version")] = rowString(row, "applied_at")
	}
	return out
}

func TestAnalyticsSchemaApplyDirectAndIdempotent(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	applied, err := sqlStore.AnalyticsSchemaApply(ctx)
	if err != nil {
		t.Fatalf("AnalyticsSchemaApply: %v", err)
	}
	if len(applied) != 8 || applied[0] != 8 || applied[7] != 15 {
		t.Fatalf("applied = %v, want 8..15", applied)
	}
	ready, err := sqlStore.AnalyticsSchemaContinuousV15(ctx)
	if err != nil || !ready {
		t.Fatalf("ContinuousV15 = %v err %v, want true/nil after apply", ready, err)
	}
	applied2, err := sqlStore.AnalyticsSchemaApply(ctx)
	if err != nil || len(applied2) != 0 {
		t.Fatalf("second apply = %v err %v, want empty/nil", applied2, err)
	}
}

func TestAnalyticsSchemaAttachRoundTripWriterReader(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	today := time.Now().UTC().Format("2006-01-02")

	router := NewRouter(sqlStore, "test")
	announced := router.WithAnalyticsSchema(sqlStore)
	if len(announced) != 2 || announced[0] != AgentAnalyticsCapability || announced[1] != HostAnalyticsCapability {
		t.Fatalf("announced = %v, want agent+host analytics after applying 8..15", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	stamps := analyticsSchemaTestVersions(t, db)
	if len(stamps) != 8 {
		t.Fatalf("schema_migrations = %v, want continuous 8..15", stamps)
	}
	v15Stamp := stamps[15]
	if v15Stamp == "" {
		t.Fatal("v15 row stamped by applicator is missing applied_at")
	}
	for v := int64(8); v <= 15; v++ {
		if stamps[v] == "" {
			t.Fatalf("schema_migrations missing version %d in %v", v, stamps)
		}
	}

	// Writer round trip with NO fixture-inserted marker: the v15
	// provenance above is the applicator's own stamp.
	if err := sqlStore.AnalyticsFinalStartTurn(ctx, "a1", "s1", "t1", "opencode", "model-x"); err != nil {
		t.Fatalf("start turn: %v", err)
	}
	if err := sqlStore.AnalyticsFinalRecordUsage(ctx, AgentEventsFinalUsageSample{
		AgentID: "a1", SessionID: "s1", TurnID: "t1",
		Provider: "opencode", Model: "model-x", CounterID: "counter-1",
		ReportedCost: func() *float64 { v := 0.5; return &v }(),
		Tokens: AnalyticsExtUsageTokens{
			UncachedInput: hostAnalyticsInt64(100), CachedInput: hostAnalyticsInt64(20),
			CacheCreation: hostAnalyticsInt64(0), Output: hostAnalyticsInt64(50),
		},
	}); err != nil {
		t.Fatalf("record usage: %v", err)
	}
	// Recorded after the applicator ran, so the created_at >= v15
	// applied_at guard passes with the real stamp.
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if err := sqlStore.AnalyticsFinalRecordMessage(ctx, AgentEventsFinalMessageSample{
		AgentID: "a1", MessageID: "m-live", TurnID: "t1",
		Provider: "opencode", Model: "model-x", Author: "user", CreatedAt: now,
	}); err != nil {
		t.Fatalf("record message: %v", err)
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
	if body.CollectionStartedAt != v15Stamp {
		t.Fatalf("collectionStartedAt = %q, want applicator v15 stamp %q", body.CollectionStartedAt, v15Stamp)
	}
	if body.Totals.ProcessedTokens != 170 || body.Totals.Turns != 1 ||
		body.Totals.UserMessages != 1 || body.Totals.Sessions != 1 {
		t.Fatalf("totals = %+v, want processed 170, turns 1, user 1, sessions 1", body.Totals)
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

func TestAnalyticsSchemaAttachGapHistoryUnannounced(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	// A lone hand-stamped v15 (what the partial ensure refused to
	// write): the applicator must refuse rather than paper over
	// the missing 8..14, and the strict gate stays down.
	analyticsExtExec(t, db, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`)
	analyticsExtExec(t, db,
		"INSERT INTO schema_migrations (version, applied_at) VALUES (15, '2026-12-01T00:00:00.000Z')")

	router := NewRouter(sqlStore, "test")
	announced := router.WithAnalyticsSchema(sqlStore)
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none on gapped history", announced)
	}
	for _, name := range router.Capabilities() {
		if name == AgentAnalyticsCapability || name == HostAnalyticsCapability {
			t.Fatalf("capability %s announced on gapped history", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	stamps := analyticsSchemaTestVersions(t, db)
	if len(stamps) != 1 || stamps[15] != "2026-12-01T00:00:00.000Z" {
		t.Fatalf("schema_migrations = %v, want untouched lone v15", stamps)
	}
	if sqlStore.tableExists(ctx, "agent_usage_records") {
		t.Fatal("agent_usage_records created despite gap refusal")
	}
	res := router.DispatchQuery(ctx, "GET", "/v1/agents/a1/analytics", PeerContext{},
		url.Values{"startDate": {"2026-12-07"}, "endDate": {"2026-12-09"}, "timeZone": {"UTC"}}, nil)
	if res.Status != http.StatusInternalServerError {
		t.Fatalf("agent analytics on gapped history: status %d body %v, want 500", res.Status, res.Body)
	}
}
