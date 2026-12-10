package teamapi

// Hermetic tests for the analytics writer (lane
// agent_events_final): SQLite in t.TempDir() with the Bun v15
// tables (analyticsExtSeedSchema) plus checkpoints. No network,
// no real userData, no keys. The read-back assertion runs the
// analytics_ext reader over writer-produced rows.

import (
	"context"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func agentEventsFinalWriterFixture(t *testing.T) (*SQLStore, *store.DB) {
	t.Helper()
	sqlStore, db := sqlStoreFixture(t)
	analyticsExtSeedSchema(t, db, true)
	if _, err := db.Exec(context.Background(),
		`CREATE TABLE agent_usage_checkpoints (
			agent_id TEXT NOT NULL, counter_id TEXT NOT NULL,
			tokens_json TEXT NOT NULL, PRIMARY KEY (agent_id, counter_id))`); err != nil {
		t.Fatalf("checkpoints table: %v", err)
	}
	return sqlStore, db
}

func agentEventsFinalCount(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	rows, err := db.Query(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	if len(rows) != 1 {
		t.Fatalf("query %q returned %d rows, want 1", query, len(rows))
	}
	switch v := rows[0]["n"].(type) {
	case int64:
		return int(v)
	case int:
		return v
	default:
		t.Fatalf("count type %T (%v)", v, v)
		return 0
	}
}

func i64p(v int64) *int64 { return &v }

func TestAnalyticsFinalStartTurnAndReroute(t *testing.T) {
	sqlStore, db := agentEventsFinalWriterFixture(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := sqlStore.AnalyticsFinalStartTurn(ctx, "a1", "s1", "turn-1", "opencode", "model-x"); err != nil {
			t.Fatalf("startTurn: %v", err)
		}
	}
	if n := agentEventsFinalCount(t, db,
		"SELECT COUNT(*) AS n FROM agent_usage_activity WHERE activity_id = 'turn:s1:turn-1'"); n != 1 {
		t.Fatalf("activity rows = %d, want 1 (idempotent)", n)
	}
	model, err := sqlStore.AnalyticsFinalTurnModel(ctx, "a1", "s1", "turn-1")
	if err != nil || model != "model-x" {
		t.Fatalf("turnModel = %q, %v; want model-x", model, err)
	}
	if err := sqlStore.AnalyticsFinalReroute(ctx, "a1", "s1", "turn-1", "model-y"); err != nil {
		t.Fatalf("reroute: %v", err)
	}
	model, _ = sqlStore.AnalyticsFinalTurnModel(ctx, "a1", "s1", "turn-1")
	if model != "model-y" {
		t.Fatalf("turnModel after reroute = %q, want model-y", model)
	}
}

func TestAnalyticsFinalRecordUsageDeltasAndDedupe(t *testing.T) {
	sqlStore, db := agentEventsFinalWriterFixture(t)
	ctx := context.Background()
	if err := sqlStore.AnalyticsFinalStartTurn(ctx, "a1", "s1", "turn-1", "opencode", "model-x"); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	sample := func(uncached, output int64, cost float64) AgentEventsFinalUsageSample {
		return AgentEventsFinalUsageSample{
			AgentID: "a1", SessionID: "s1", TurnID: "turn-1",
			Provider: "opencode", Model: "model-x",
			CounterID: "s1:opencode:prompt-1", CostCounterID: "s1:opencode:cost",
			Tokens: AnalyticsExtUsageTokens{
				UncachedInput: i64p(uncached), CachedInput: i64p(200),
				CacheCreation: i64p(0), Output: i64p(output),
			},
			ReportedCost: &cost,
			OccurredAt:   "2026-12-08T10:00:00.000Z",
		}
	}
	if err := sqlStore.AnalyticsFinalRecordUsage(ctx, sample(1000, 100, 0.10)); err != nil {
		t.Fatalf("record 1: %v", err)
	}
	if err := sqlStore.AnalyticsFinalRecordUsage(ctx, sample(1500, 140, 0.15)); err != nil {
		t.Fatalf("record 2: %v", err)
	}
	// Identical resend: digest dedupe keeps exactly 2 rows.
	if err := sqlStore.AnalyticsFinalRecordUsage(ctx, sample(1500, 140, 0.15)); err != nil {
		t.Fatalf("record 2 resend: %v", err)
	}
	if n := agentEventsFinalCount(t, db, "SELECT COUNT(*) AS n FROM agent_usage_records"); n != 2 {
		t.Fatalf("records = %d, want 2 (dedupe)", n)
	}
	rows, err := db.Query(ctx,
		"SELECT tokens_json, estimated_cost_usd FROM agent_usage_records ORDER BY recorded_at, rowid")
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	first, _ := analyticsExtDecodeTokens(rowString(rows[0], "tokens_json"))
	second, _ := analyticsExtDecodeTokens(rowString(rows[1], "tokens_json"))
	if first.UncachedInput == nil || *first.UncachedInput != 1000 || first.Output == nil || *first.Output != 100 {
		t.Fatalf("first delta = %+v, want the raw first sample 1000/100", first)
	}
	if second.UncachedInput == nil || *second.UncachedInput != 500 || second.Output == nil || *second.Output != 40 {
		t.Fatalf("second delta = %+v, want checkpoint diff 500/40", second)
	}
	costOf := func(row map[string]any) float64 {
		switch v := row["estimated_cost_usd"].(type) {
		case float64:
			return v
		case int64:
			return float64(v)
		case nil:
			return -1
		default:
			t.Fatalf("cost type %T", v)
			return 0
		}
	}
	approx := func(got, want float64) bool {
		d := got - want
		if d < 0 {
			d = -d
		}
		return d < 1e-9
	}
	if got := costOf(rows[0]); !approx(got, 0.10) {
		t.Fatalf("first cost = %v, want 0.10", got)
	}
	if got := costOf(rows[1]); !approx(got, 0.05) {
		t.Fatalf("second cost = %v, want delta 0.05", got)
	}

	// Read-back through the analytics reader: same-day totals.
	// The range end is today UTC because startTurn stamps the
	// activity row with now; a fixed end date flakes past midnight
	// (B5: after 21:00 -03 now is the next UTC day, outside a fixed
	// range, and Turns drops to 0).
	report, err := sqlStore.AnalyticsExtReport(ctx, AnalyticsExtInput{
		StartDate: "2026-12-08", EndDate: time.Now().UTC().Format("2006-01-02"), TimeZone: "UTC",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	// (1000+200+0+100) + (500+0+0+40) = 1840 processed.
	if report.Totals.ProcessedTokens != 1840 {
		t.Fatalf("processed = %d, want 1840", report.Totals.ProcessedTokens)
	}
	if report.Totals.EstimatedCostUsd == nil || !approx(*report.Totals.EstimatedCostUsd, 0.15) {
		t.Fatalf("estimated cost = %v, want 0.15", report.Totals.EstimatedCostUsd)
	}
	if report.Totals.Turns != 1 {
		t.Fatalf("turns = %d, want 1 (one activity turn)", report.Totals.Turns)
	}
}

func TestAnalyticsFinalBaselineWritesCheckpointOnly(t *testing.T) {
	sqlStore, db := agentEventsFinalWriterFixture(t)
	ctx := context.Background()
	base := AgentEventsFinalUsageSample{
		AgentID: "a1", SessionID: "s1", TurnID: "baseline",
		Provider: "opencode", Model: "model-x",
		CounterID: "s1:opencode:base",
		Tokens: AnalyticsExtUsageTokens{
			UncachedInput: i64p(500), CachedInput: i64p(0),
			CacheCreation: i64p(0), Output: i64p(50),
		},
		Baseline: true,
	}
	if err := sqlStore.AnalyticsFinalRecordUsage(ctx, base); err != nil {
		t.Fatalf("baseline record: %v", err)
	}
	if n := agentEventsFinalCount(t, db, "SELECT COUNT(*) AS n FROM agent_usage_records"); n != 0 {
		t.Fatalf("records = %d, want 0 for a baseline sample", n)
	}
	if n := agentEventsFinalCount(t, db, "SELECT COUNT(*) AS n FROM agent_usage_checkpoints"); n != 1 {
		t.Fatalf("checkpoints = %d, want 1 (baseline still checkpoints)", n)
	}
	// Next sample on the same counter deltas against the baseline.
	next := base
	next.TurnID = "turn-1"
	next.Baseline = false
	next.Tokens.UncachedInput = i64p(700)
	next.Tokens.Output = i64p(80)
	next.OccurredAt = "2026-12-08T11:00:00.000Z"
	if err := sqlStore.AnalyticsFinalRecordUsage(ctx, next); err != nil {
		t.Fatalf("next record: %v", err)
	}
	rows, err := db.Query(ctx, "SELECT tokens_json FROM agent_usage_records")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v, %v; want 1", rows, err)
	}
	delta, _ := analyticsExtDecodeTokens(rowString(rows[0], "tokens_json"))
	if delta.UncachedInput == nil || *delta.UncachedInput != 200 ||
		delta.Output == nil || *delta.Output != 30 {
		t.Fatalf("delta = %+v, want 200/30 against the baseline checkpoint", delta)
	}
}

func TestAnalyticsFinalRecordMessageGuards(t *testing.T) {
	sqlStore, db := agentEventsFinalWriterFixture(t)
	ctx := context.Background()
	record := func(author, itemType, createdAt string) {
		t.Helper()
		if err := sqlStore.AnalyticsFinalRecordMessage(ctx, AgentEventsFinalMessageSample{
			AgentID: "a1", MessageID: "m-" + author + "-" + itemType + "-" + createdAt,
			TurnID: "turn-1", Provider: "opencode", Model: "model-x",
			Author: author, ItemType: itemType, CreatedAt: createdAt,
		}); err != nil {
			t.Fatalf("recordMessage %s/%s: %v", author, itemType, err)
		}
	}
	record("user", "", "2026-12-08T09:00:00.000Z")                  // after v15 (2026-12-01): kept
	record("user", "", "2026-11-01T09:00:00.000Z")                  // predates v15: SQL guard drops
	record("assistant", "plan", "2026-12-08T09:05:00.000Z")         // wrong itemType: dropped
	record("assistant", "final_answer", "2026-12-08T09:06:00.000Z") // kept
	record("system", "", "2026-12-08T09:07:00.000Z")                // unknown author: dropped
	if n := agentEventsFinalCount(t, db, "SELECT COUNT(*) AS n FROM agent_usage_activity"); n != 2 {
		t.Fatalf("activity rows = %d, want 2 (user + final assistant)", n)
	}
}

func TestAnalyticsFinalSkillLoadAndNoSchemaNoop(t *testing.T) {
	sqlStore, db := agentEventsFinalWriterFixture(t)
	ctx := context.Background()
	tokens := int64(42)
	if err := sqlStore.AnalyticsFinalRecordSkillLoad(ctx, AgentEventsFinalSkillLoadSample{
		AgentID: "a1", SessionID: "s1", TurnID: "turn-1", ItemID: "item-1",
		Provider: "opencode", Model: "model-x", Skill: "pdf", Tokens: &tokens,
		OccurredAt: "2026-12-08T10:00:00.000Z",
	}); err != nil {
		t.Fatalf("skillLoad: %v", err)
	}
	if n := agentEventsFinalCount(t, db, "SELECT COUNT(*) AS n FROM agent_usage_skill_loads"); n != 1 {
		t.Fatalf("skill rows = %d, want 1", n)
	}

	// Fresh DB without the Bun tables: every writer is a no-op.
	bare, _ := sqlStoreFixture(t)
	if err := bare.AnalyticsFinalStartTurn(ctx, "a1", "s1", "t1", "opencode", "m"); err != nil {
		t.Fatalf("startTurn no-schema: %v", err)
	}
	if err := bare.AnalyticsFinalRecordUsage(ctx, AgentEventsFinalUsageSample{
		AgentID: "a1", SessionID: "s1", TurnID: "t1", Provider: "opencode",
		Model: "m", CounterID: "c", Tokens: AnalyticsExtUsageTokens{UncachedInput: i64p(1)},
	}); err != nil {
		t.Fatalf("recordUsage no-schema: %v", err)
	}
	if err := bare.AnalyticsFinalRecordMessage(ctx, AgentEventsFinalMessageSample{
		AgentID: "a1", MessageID: "m1", Provider: "opencode", Model: "m",
		Author: "user", CreatedAt: "2026-12-08T10:00:00.000Z",
	}); err != nil {
		t.Fatalf("recordMessage no-schema: %v", err)
	}
}
