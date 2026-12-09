// Host analytics schema ensure + strict v15 attach (lane
// host_analytics). The reader and routes already exist
// (analytics_ext.go, lane analytics2: WithAnalyticsExt, wired in the
// daemon) and the Go-era writer exists (agent_events_final lane:
// AgentUsage port onto the same tables). The missing piece this file
// closes: on a database the Go host created itself there are no
// agent_usage_* tables at all, so (a) the writer is a no-op and
// Go-era turns stay invisible forever, and (b) the announcement gate
// in analytics_ext.go only checks the schema_migrations v15 row — it
// can announce against a database whose usage tables are absent,
// where every report then answers 500. This file ensures the real
// tables exist (exact Bun DDL, CREATE TABLE IF NOT EXISTS) and
// re-decides the announcement with a strict gate (v15 row AND
// tables present). Entry point: WithHostAnalytics. The daemon wiring
// is a coordinator line (see docs/lanes/host_analytics.md).
//
// Pin evidence (fork Deivisan/openbot @ 5221b9a222):
//
//   - DDL: src/backend/migrations/0015-agent-usage.ts
//     (ANALYTICS_SCHEMA_SQL: agent_usage_records /
//     agent_usage_checkpoints / agent_usage_activity + date indexes,
//     IF NOT EXISTS throughout — its own comment: a database built
//     from the latest schema and replayed forward "meets its own
//     tables"), 0016-agent-usage-date-index.ts
//     (ANALYTICS_DATE_INDEX_SQL) and 0058-agent-skill-loads.ts
//     (AGENT_SKILL_LOADS_SCHEMA_SQL). No later migration alters
//     agent_usage_* (grep over src/backend/migrations is empty).
//     Column order is load-bearing: the Go writer
//     (agent_events_final_analytics_writer.go) uses positional
//     INSERTs exactly like the Bun writer (agent-usage.ts).
//   - schema_migrations shape: 0008-baseline.ts (version INTEGER
//     PRIMARY KEY, applied_at TEXT NOT NULL).
//   - Gate: usage-report.ts:21-25 — collectionStartedAt throws
//     "Analytics schema is unavailable." without the v15 row; the Go
//     reader already answers the equivalent 500
//     (ErrAnalyticsSchemaUnavailable). The v1 wire decoders
//     (host-analytics-v1.ts / analytics-v1.ts) carry no host-machine
//     metrics: the Bun producer is usage-report.ts over these
//     tables only, so "no fabricated metrics" means totals come from
//     real rows or the answer is the honest schema error.
//
// Provenance policy (deliberate, do not "fix" casually):
//
//   - This file NEVER inserts a schema_migrations row. Bun validates
//     migration-history continuity 8..N (openbot-database-schema.ts
//     validateAppliedVersions, BASELINE_SCHEMA_VERSION=8): a lone
//     Go-inserted v15 row would make the Bun host refuse the shared
//     database ("migration history is missing version 8"), and
//     stamping 8..15 without the 8..14 tables would break it worse.
//     collectionStartedAt stays a Bun-migration fact; on a Go-created
//     database the capabilities stay unannounced and the reports
//     answer the honest 500 until the Bun host migrates the file
//     (its IF NOT EXISTS replay then meets the tables ensured here
//     and the Go-era rows become visible — reader buckets by
//     occurred_at date, never by applied_at).
//   - Creating the empty schema_migrations table itself is safe:
//     Bun readAppliedVersions on an empty table yields no versions,
//     latestAppliedVersion falls back to baseline-1, and migrations
//     8..latest run (0015's IF NOT EXISTS absorbs our tables). It
//     also makes the writer's recordUsageMessage guard
//     (created_at >= (SELECT applied_at ... version=15)) well-defined
//     on a Go database: NULL comparison inserts nothing instead of
//     erroring on a missing table.
//   - Divergence: on a hand-corrupted database (v15 row present, a
//     usage table dropped) the ensure recreates the empty table and
//     the report answers zeros where the Bun would throw. Bounded to
//     databases that are already inconsistent; documented here so the
//     behavior is a choice, not an accident.
package teamapi

import (
	"context"
)

// hostAnalyticsSchemaStatements is the Bun v15/v16/v58 analytics DDL,
// ported statement-for-statement (column order identical — see the
// header). schema_migrations comes from the v8 baseline so the table
// exists empty on a Go-created database.
var hostAnalyticsSchemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS agent_usage_records (
		agent_id TEXT NOT NULL,
		record_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		turn_id TEXT NOT NULL,
		provider TEXT NOT NULL,
		model TEXT NOT NULL,
		occurred_at TEXT NOT NULL,
		tokens_json TEXT NOT NULL CHECK(json_valid(tokens_json)),
		estimated_cost_usd REAL,
		rate_basis TEXT,
		recorded_at TEXT NOT NULL,
		PRIMARY KEY(agent_id, record_id)
	)`,
	`CREATE INDEX IF NOT EXISTS agent_usage_date ON agent_usage_records(agent_id, occurred_at)`,
	`CREATE TABLE IF NOT EXISTS agent_usage_checkpoints (
		agent_id TEXT NOT NULL,
		counter_id TEXT NOT NULL,
		tokens_json TEXT NOT NULL CHECK(json_valid(tokens_json)),
		PRIMARY KEY(agent_id, counter_id)
	)`,
	`CREATE TABLE IF NOT EXISTS agent_usage_activity (
		agent_id TEXT NOT NULL,
		activity_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		turn_id TEXT NOT NULL,
		provider TEXT NOT NULL,
		model TEXT NOT NULL,
		kind TEXT NOT NULL CHECK(kind IN ('turn', 'user', 'assistant')),
		occurred_at TEXT NOT NULL,
		PRIMARY KEY(agent_id, activity_id)
	)`,
	`CREATE INDEX IF NOT EXISTS agent_usage_activity_date ON agent_usage_activity(agent_id, occurred_at)`,
	`CREATE INDEX IF NOT EXISTS agent_usage_occurred ON agent_usage_records(occurred_at)`,
	`CREATE INDEX IF NOT EXISTS agent_usage_activity_occurred ON agent_usage_activity(occurred_at)`,
	`CREATE TABLE IF NOT EXISTS agent_usage_skill_loads (
		agent_id TEXT NOT NULL,
		load_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		turn_id TEXT NOT NULL,
		provider TEXT NOT NULL,
		model TEXT NOT NULL,
		skill TEXT NOT NULL CHECK(length(skill) BETWEEN 1 AND 128),
		tokens INTEGER CHECK(tokens IS NULL OR tokens >= 0),
		estimated_cost_usd REAL CHECK(estimated_cost_usd IS NULL OR estimated_cost_usd >= 0),
		occurred_at TEXT NOT NULL,
		PRIMARY KEY(agent_id, load_id)
	)`,
	`CREATE INDEX IF NOT EXISTS agent_usage_skill_loads_date ON agent_usage_skill_loads(agent_id, occurred_at)`,
	`CREATE INDEX IF NOT EXISTS agent_usage_skill_loads_occurred ON agent_usage_skill_loads(occurred_at)`,
}

// HostAnalyticsSchemaStore is the seam WithHostAnalytics needs from
// the store: ensure the usage tables, then report the strict gate.
// *SQLStore implements it.
type HostAnalyticsSchemaStore interface {
	HostAnalyticsEnsureSchema(ctx context.Context) error
	HostAnalyticsSchemaReady(ctx context.Context) (bool, error)
}

// HostAnalyticsEnsureSchema creates the Bun analytics tables (and
// the empty schema_migrations table) when absent. Idempotent; never
// writes migration rows (see the provenance policy in the header).
func (s *SQLStore) HostAnalyticsEnsureSchema(ctx context.Context) error {
	for _, stmt := range hostAnalyticsSchemaStatements {
		if _, err := s.db.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// HostAnalyticsSchemaReady is the strict announcement gate: the
// schema_migrations v15 row exists with a non-empty applied_at (the
// same fact the reader's collectionStartedAt needs) AND the two
// tables the reader requires (agent_usage_records,
// agent_usage_activity) are present. Stricter than
// AnalyticsExtSchemaPresent, which checks the row alone.
func (s *SQLStore) HostAnalyticsSchemaReady(ctx context.Context) (bool, error) {
	_, present, err := s.analyticsExtCollectionStartedAt(ctx)
	if err != nil || !present {
		return false, err
	}
	return s.tableExists(ctx, "agent_usage_records") &&
		s.tableExists(ctx, "agent_usage_activity"), nil
}

// Compile-time check: SQLStore implements the schema seam.
var _ HostAnalyticsSchemaStore = (*SQLStore)(nil)

// WithHostAnalytics attaches agent-analytics + host-analytics with a
// real producer on every database shape:
//
//  1. It ensures the agent_usage_* tables exist (exact Bun DDL) so
//     the Go writer (agent_events_final lane) has somewhere real to
//     write on a Go-created database — previously a silent no-op.
//  2. It delegates routes/defs to WithAnalyticsExt (unchanged
//     handlers, gates and honest 500 without the v15 schema).
//  3. It re-decides the announcement with the strict gate
//     (HostAnalyticsSchemaReady) as the last word: both capabilities
//     are announced only when the v15 row is present AND the tables
//     exist; otherwise both are forced unannounced. Call it AFTER
//     WithAnalyticsExt / AttachAgentEventsFinal (which re-decide the
//     same pair on the loose row-only gate), or instead of the
//     direct WithAnalyticsExt call — see the coordinator lines in
//     docs/lanes/host_analytics.md.
//
// It returns the capability names actually announced after the strict
// gate, for the daemon to log.
func (r *Router) WithHostAnalytics(store Store) []string {
	var ensurer HostAnalyticsSchemaStore
	if store != nil {
		ensurer, _ = store.(HostAnalyticsSchemaStore)
	}
	ensureErr := error(nil)
	if ensurer != nil {
		ensureErr = ensurer.HostAnalyticsEnsureSchema(context.Background())
	}

	// Routes + defs + the analytics_ext announcement. The strict
	// gate below has the final word on Announced.
	r.WithAnalyticsExt(store)

	ready := false
	if ensurer != nil && ensureErr == nil {
		if ok, err := ensurer.HostAnalyticsSchemaReady(context.Background()); err == nil && ok {
			ready = true
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !ready {
		for i := range r.defs {
			if r.defs[i].Name == AgentAnalyticsCapability || r.defs[i].Name == HostAnalyticsCapability {
				r.defs[i].Announced = false
			}
		}
		return []string{}
	}
	r.setAnnouncedLocked(AgentAnalyticsCapability)
	r.setAnnouncedLocked(HostAnalyticsCapability)
	return []string{AgentAnalyticsCapability, HostAnalyticsCapability}
}
