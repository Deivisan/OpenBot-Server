package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Analytics schema applicator (lane analytics_schema): applies the
// Bun migrations 8..15 to a database, with real DDL and a continuous
// schema_migrations history, so a database created by this Go host
// carries the same v15 analytics schema the Bun host would have
// stamped — instead of the partial table-only ensure of lane
// host_analytics (host_analytics_schema.go in teamapi), which created
// the v15 tables but never any migration row, leaving
// agent-analytics/host-analytics unannounced (honest 500) on every
// Go-created database.
//
// Pin evidence (fork Deivisan/openbot @ 5221b9a22217):
//
//   - Runner semantics: src/backend/openbot-database-schema.ts —
//     BASELINE_SCHEMA_VERSION=8; validateAppliedVersions requires
//     continuity 8..newest (a lone v15 row is refused: "migration
//     history is missing version 8"); each migration runs in one
//     transaction together with its schema_migrations marker
//     (runMigration), bracketed by foreign-key violation reads
//     (assertForeignKeys throws when a migration adds violations);
//     migrations flagged disableForeignKeys run with
//     PRAGMA foreign_keys = OFF outside the transaction.
//   - 0008-baseline.ts (BASELINE_V8_SCHEMA_SQL + data steps): see
//     analytics_schema_baseline.go.
//   - 0009/0010/0011/0014 (refresh-provider-sessions-*): the same
//     UPDATE ... SET state='inactive' (0009 file, re-exported).
//   - 0012-reactions-agent-actors.ts: rebuild projection_reactions.
//   - 0013-generated-agent-ids.ts: see
//     analytics_schema_agentids.go.
//   - 0015-agent-usage.ts: ANALYTICS_SCHEMA_SQL, verbatim below.
//
// Deliberate divergences from the Bun runner (bounded, documented):
//
//   - No VACUUM after commit (v8/v13 vacuumAfterCommit): VACUUM only
//     reclaims space after the v8 compaction / v13 rewrite; it has no
//     schema effect and the Bun treats its failure as a warning.
//   - Databases already beyond v15 are left untouched: this
//     applicator never applies migrations >15 and never rewrites a
//     marker. Continuity is still validated for 8..15, so a corrupt
//     history at or below v15 is refused exactly like the Bun.
//   - The one applied_at stamp per run mirrors Bun's
//     options.appliedAt ?? new Date().toISOString() (millis, Z).
//
// Idempotency: pending versions are computed from the recorded
// history (versions > current and <= through), markers are plain
// INSERTs inside each migration transaction (Bun parity), and every
// DDL statement is the pin's IF NOT EXISTS text — a second run (or a
// run over a database the partial ensure already provisioned with
// the v15 tables) applies nothing new and stamps nothing twice.

// AnalyticsSchemaBaselineVersion is BASELINE_SCHEMA_VERSION in the pin.
const AnalyticsSchemaBaselineVersion = 8

// AnalyticsSchemaThroughVersion is the newest migration this
// applicator applies (0015-agent-usage). Later Bun migrations
// (0016+ indexes, 0058 skill loads, ...) remain the Bun host's to
// apply on the shared file; continuity from v15 is what it needs.
const AnalyticsSchemaThroughVersion = 15

// ErrAnalyticsSchemaHistoryGap mirrors the Bun validateAppliedVersions
// refusal: the recorded history at/below v15 is not continuous from
// the v8 baseline. Nothing is applied in that case.
var ErrAnalyticsSchemaHistoryGap = errors.New("store: analytics schema migration history is missing version")

// analyticsSchemaExec is the statement surface a migration body runs
// against (a *sql.Tx in production).
type analyticsSchemaExec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// analyticsSchemaMigration is one frozen Bun migration file.
type analyticsSchemaMigration struct {
	version            int
	name               string
	disableForeignKeys bool
	up                 func(ctx context.Context, ex analyticsSchemaExec, appliedAt string) error
}

// analyticsSchemaMigrations is the registry slice for versions
// 8..15, in order (registry.ts order in the pin).
var analyticsSchemaMigrations = []analyticsSchemaMigration{
	{version: 8, name: "baseline", disableForeignKeys: true, up: analyticsSchemaUpBaselineV8},
	{version: 9, name: "refresh-provider-sessions-1", up: analyticsSchemaRefreshProviderSessions},
	{version: 10, name: "refresh-provider-sessions-2", up: analyticsSchemaRefreshProviderSessions},
	{version: 11, name: "refresh-provider-sessions-3", up: analyticsSchemaRefreshProviderSessions},
	{version: 12, name: "reactions-agent-actors", up: analyticsSchemaUpReactionsAgentActors},
	{version: 13, name: "generated-agent-ids", disableForeignKeys: true, up: analyticsSchemaUpGeneratedAgentIDs},
	{version: 14, name: "refresh-provider-sessions-4", up: analyticsSchemaRefreshProviderSessions},
	{version: 15, name: "agent-usage", up: analyticsSchemaUpAgentUsage},
}

// analyticsSchemaAppliedAt mirrors Bun new Date().toISOString()
// (UTC, millisecond precision, Z suffix) — the same shape
// nowRFC3339Millis stamps in teamapi.
func analyticsSchemaAppliedAt() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// analyticsSchemaValidateRegistry mirrors validateMigrationRegistry:
// versions must be contiguous starting at the baseline.
func analyticsSchemaValidateRegistry() error {
	expected := AnalyticsSchemaBaselineVersion
	for _, m := range analyticsSchemaMigrations {
		if m.version != expected {
			return fmt.Errorf("store: analytics schema migrations must be contiguous from version %d; expected %d", AnalyticsSchemaBaselineVersion, expected)
		}
		expected++
	}
	return nil
}

// ApplyAnalyticsSchema applies the pending Bun migrations up to
// v15 (see the file header) and returns the versions applied by
// this call (empty when the database already carries v15+). The
// connection must be writable; a read-only DB surfaces the driver
// error from the schema_migrations creation.
func (d *DB) ApplyAnalyticsSchema(ctx context.Context) ([]int, error) {
	return d.applyAnalyticsSchemaThrough(ctx, AnalyticsSchemaThroughVersion, analyticsSchemaAppliedAt())
}

// applyAnalyticsSchemaThrough is ApplyAnalyticsSchema with an
// explicit through-version and stamp; tests stage partial states
// with it (the Bun throughVersion option).
func (d *DB) applyAnalyticsSchemaThrough(ctx context.Context, through int, appliedAt string) ([]int, error) {
	if err := analyticsSchemaValidateRegistry(); err != nil {
		return nil, err
	}
	if through < AnalyticsSchemaBaselineVersion || through > AnalyticsSchemaThroughVersion {
		return nil, fmt.Errorf("store: analytics schema through-version %d outside %d..%d", through, AnalyticsSchemaBaselineVersion, AnalyticsSchemaThroughVersion)
	}
	if d == nil || d.SQL == nil {
		return nil, errors.New("store: analytics schema applicator on a nil database")
	}
	// One pinned connection for the whole run: the foreign_keys
	// pragmas are connection-local and the Bun toggles them around
	// the migration transaction, which SQLite only honours outside
	// a transaction.
	conn, err := d.SQL.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("store: analytics schema connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// The v8 baseline creates schema_migrations itself; creating the
	// (empty) table up front mirrors readAppliedVersions returning
	// [] when the table is absent, and lets every later marker
	// INSERT assume it exists. DDL is the pin's first v8 statement.
	// Skipped when the table already exists so a read-only handle
	// over an already-migrated database is a clean no-op.
	var migrationsTable int
	migrationsRows, err := conn.QueryContext(ctx,
		"SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations' LIMIT 1")
	if err != nil {
		return nil, fmt.Errorf("store: analytics schema_migrations: %w", err)
	}
	for migrationsRows.Next() {
		if err := migrationsRows.Scan(&migrationsTable); err != nil {
			_ = migrationsRows.Close()
			return nil, fmt.Errorf("store: analytics schema_migrations: %w", err)
		}
	}
	if err := migrationsRows.Err(); err != nil {
		_ = migrationsRows.Close()
		return nil, fmt.Errorf("store: analytics schema_migrations: %w", err)
	}
	if err := migrationsRows.Close(); err != nil {
		return nil, fmt.Errorf("store: analytics schema_migrations: %w", err)
	}
	if migrationsTable == 0 {
		if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
			return nil, fmt.Errorf("store: analytics schema_migrations: %w", err)
		}
	}
	appliedVersions, err := analyticsSchemaReadAppliedVersions(ctx, conn)
	if err != nil {
		return nil, err
	}
	current, err := analyticsSchemaValidateHistory(appliedVersions, through)
	if err != nil {
		return nil, err
	}
	pending := make([]analyticsSchemaMigration, 0)
	for _, m := range analyticsSchemaMigrations {
		if m.version > current && m.version <= through {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		return []int{}, nil
	}
	violations, err := analyticsSchemaFKViolations(ctx, conn)
	if err != nil {
		return nil, err
	}
	appliedNow := make([]int, 0, len(pending))
	for _, migration := range pending {
		if migration.disableForeignKeys {
			if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
				return nil, fmt.Errorf("store: analytics schema migration to version %d failed: %w", migration.version, err)
			}
		}
		runErr := func() error {
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if err := migration.up(ctx, tx, appliedAt); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
				migration.version, appliedAt); err != nil {
				return err
			}
			after, err := analyticsSchemaFKViolations(ctx, tx)
			if err != nil {
				return err
			}
			if added, reference := analyticsSchemaFKAdded(violations, after); added > 0 {
				return fmt.Errorf("migration produced %d foreign-key violation(s) in %s", added, reference)
			}
			violations = after
			return tx.Commit()
		}()
		if migration.disableForeignKeys {
			if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil && runErr == nil {
				runErr = err
			}
		}
		if runErr != nil {
			// Bun: "OpenBot database migration to version N failed."
			return appliedNow, fmt.Errorf("store: analytics schema migration to version %d failed: %w", migration.version, runErr)
		}
		appliedNow = append(appliedNow, migration.version)
	}
	return appliedNow, nil
}

// analyticsSchemaReadAppliedVersions mirrors readAppliedVersions:
// versions >= baseline, ascending; a non-integer version value is
// an error ("invalid schema migration version").
func analyticsSchemaReadAppliedVersions(ctx context.Context, ex analyticsSchemaExec) ([]int, error) {
	rows, err := ex.QueryContext(ctx, "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		return nil, fmt.Errorf("store: read schema_migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	versions := make([]int, 0)
	for rows.Next() {
		var raw any
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("store: read schema_migrations: %w", err)
		}
		v, ok := analyticsSchemaAsInt(raw)
		if !ok {
			return nil, errors.New("store: analytics schema contains an invalid schema migration version")
		}
		if v >= AnalyticsSchemaBaselineVersion {
			versions = append(versions, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read schema_migrations: %w", err)
	}
	return versions, nil
}

// analyticsSchemaValidateHistory mirrors validateAppliedVersions,
// capped at the through-version: every version 8..min(newest,
// through) must be present. It returns the current version (the
// newest applied at/below through, or baseline-1 when the history
// is empty — latestAppliedVersion in the pin).
func analyticsSchemaValidateHistory(versions []int, through int) (int, error) {
	if len(versions) == 0 {
		return AnalyticsSchemaBaselineVersion - 1, nil
	}
	present := make(map[int]bool, len(versions))
	newest := versions[len(versions)-1]
	for _, v := range versions {
		present[v] = true
	}
	upto := newest
	if upto > through {
		upto = through
	}
	for v := AnalyticsSchemaBaselineVersion; v <= upto; v++ {
		if !present[v] {
			return 0, fmt.Errorf("%w %d", ErrAnalyticsSchemaHistoryGap, v)
		}
	}
	current := AnalyticsSchemaBaselineVersion - 1
	for _, v := range versions {
		if v <= through && v > current {
			current = v
		}
	}
	return current, nil
}

// analyticsSchemaFKViolations counts PRAGMA foreign_key_check rows
// by "table -> parent" reference (readForeignKeyViolations).
func analyticsSchemaFKViolations(ctx context.Context, ex analyticsSchemaExec) (map[string]int, error) {
	rows, err := ex.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, fmt.Errorf("store: foreign_key_check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	counts := make(map[string]int)
	for rows.Next() {
		var table, rowID, parent, fkID any
		if err := rows.Scan(&table, &rowID, &parent, &fkID); err != nil {
			return nil, fmt.Errorf("store: foreign_key_check: %w", err)
		}
		counts[fmt.Sprintf("%v -> %v", table, parent)]++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: foreign_key_check: %w", err)
	}
	return counts, nil
}

// analyticsSchemaFKAdded reports references whose violation count
// grew since before (assertForeignKeys).
func analyticsSchemaFKAdded(before, after map[string]int) (int, string) {
	added := 0
	references := make([]string, 0)
	for reference, count := range after {
		if delta := count - before[reference]; delta > 0 {
			added += delta
			references = append(references, reference)
		}
	}
	// Deterministic reference list (map order would make errors
	// unstable); join order does not matter to the refusal.
	for i := 0; i < len(references); i++ {
		for j := i + 1; j < len(references); j++ {
			if references[j] < references[i] {
				references[i], references[j] = references[j], references[i]
			}
		}
	}
	return added, strings.Join(references, ", ")
}

// analyticsSchemaExecAll runs DDL statements verbatim, in order.
func analyticsSchemaExecAll(ctx context.Context, ex analyticsSchemaExec, statements []string) error {
	for _, stmt := range statements {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := ex.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// analyticsSchemaSplitSQL splits a pin SQL block on statement
// terminators. The frozen blocks contain no semicolons inside
// string literals or CHECK lists (verified against the pin), so a
// plain split is exact; statements are trimmed and empties dropped.
func analyticsSchemaSplitSQL(block string) []string {
	parts := strings.Split(block, ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if stmt := strings.TrimSpace(part); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// analyticsSchemaAsInt accepts the integer shapes drivers return
// (int64 from modernc) and rejects non-integers like the pin's
// isNumber+isInteger double check.
func analyticsSchemaAsInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int64:
		return int(v), true
	case int:
		return v, true
	case float64:
		if v == float64(int(v)) {
			return int(v), true
		}
	}
	return 0, false
}

// analyticsSchemaRefreshProviderSessions is 0009's
// refreshProviderSessionsForDynamicTools, re-exported unchanged by
// 0010, 0011 and 0014 in the pin.
func analyticsSchemaRefreshProviderSessions(ctx context.Context, ex analyticsSchemaExec, appliedAt string) error {
	_, err := ex.ExecContext(ctx,
		`UPDATE projection_provider_sessions
		 SET state = 'inactive', updated_at = ?
		 WHERE state = 'active'`, appliedAt)
	return err
}

// analyticsSchemaUpAgentUsage is 0015's ANALYTICS_SCHEMA_SQL,
// verbatim (IF NOT EXISTS throughout: a database built from a later
// schema and replayed forward meets its own tables).
func analyticsSchemaUpAgentUsage(ctx context.Context, ex analyticsSchemaExec, _ string) error {
	return analyticsSchemaExecAll(ctx, ex, analyticsSchemaSplitSQL(`
  CREATE TABLE IF NOT EXISTS agent_usage_records (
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
  );
  CREATE INDEX IF NOT EXISTS agent_usage_date ON agent_usage_records(agent_id, occurred_at);
  CREATE TABLE IF NOT EXISTS agent_usage_checkpoints (
    agent_id TEXT NOT NULL,
    counter_id TEXT NOT NULL,
    tokens_json TEXT NOT NULL CHECK(json_valid(tokens_json)),
    PRIMARY KEY(agent_id, counter_id)
  );
  CREATE TABLE IF NOT EXISTS agent_usage_activity (
    agent_id TEXT NOT NULL,
    activity_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    turn_id TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('turn', 'user', 'assistant')),
    occurred_at TEXT NOT NULL,
    PRIMARY KEY(agent_id, activity_id)
  );
  CREATE INDEX IF NOT EXISTS agent_usage_activity_date ON agent_usage_activity(agent_id, occurred_at);
`))
}

// analyticsSchemaUpReactionsAgentActors is 0012: the actor column
// is part of the primary key, so the table is rebuilt; a no-op when
// actor_agent_id already exists (a database built from the latest
// schema replayed forward).
func analyticsSchemaUpReactionsAgentActors(ctx context.Context, ex analyticsSchemaExec, _ string) error {
	hasActorAgentID, err := analyticsSchemaTableHasColumn(ctx, ex, "projection_reactions", "actor_agent_id")
	if err != nil {
		return err
	}
	if hasActorAgentID {
		return nil
	}
	return analyticsSchemaExecAll(ctx, ex, []string{`
    CREATE TABLE projection_reactions_v12 (
      agent_id TEXT NOT NULL,
      message_id TEXT NOT NULL,
      emoji TEXT NOT NULL,
      actor_kind TEXT NOT NULL CHECK(actor_kind IN ('user', 'agent')),
      actor_agent_id TEXT NOT NULL,
      updated_at TEXT NOT NULL,
      last_event_sequence INTEGER NOT NULL,
      PRIMARY KEY(agent_id, message_id, actor_kind, actor_agent_id)
    )`,
		`INSERT INTO projection_reactions_v12 (
      agent_id, message_id, emoji, actor_kind, actor_agent_id, updated_at, last_event_sequence
    )
    SELECT
      agent_id, message_id, emoji,
      CASE actor_kind WHEN 'bot' THEN 'agent' ELSE actor_kind END,
      actor_bot_id, updated_at, last_event_sequence
    FROM projection_reactions`,
		`DROP TABLE projection_reactions`,
		`ALTER TABLE projection_reactions_v12 RENAME TO projection_reactions`,
	})
}

// analyticsSchemaTableHasColumn reports whether a PRAGMA table_info
// row carries the column name (the pin's
// columns.some(name === ...) checks).
func analyticsSchemaTableHasColumn(ctx context.Context, ex analyticsSchemaExec, table, column string) (bool, error) {
	cols, err := analyticsSchemaTableColumns(ctx, ex, table)
	if err != nil {
		return false, err
	}
	for _, c := range cols {
		if c.name == column {
			return true, nil
		}
	}
	return false, nil
}

// analyticsSchemaColumnInfo is one PRAGMA table_info row (name and
// declared type are what the migration ports read).
type analyticsSchemaColumnInfo struct {
	name string
	typ  string
}

// analyticsSchemaTableColumns lists a table's columns via PRAGMA
// table_info with the pin's quoteSqlIdentifier discipline.
func analyticsSchemaTableColumns(ctx context.Context, ex analyticsSchemaExec, table string) ([]analyticsSchemaColumnInfo, error) {
	rows, err := ex.QueryContext(ctx, "PRAGMA table_info("+analyticsSchemaQuoteIdentifier(table)+")")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := make([]analyticsSchemaColumnInfo, 0)
	for rows.Next() {
		var cid any
		var name, typ any
		var notnull, dflt, pk any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, analyticsSchemaColumnInfo{
			name: analyticsSchemaTextValue(name),
			typ:  analyticsSchemaTextValue(typ),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

// analyticsSchemaQuoteIdentifier mirrors quoteSqlIdentifier.
func analyticsSchemaQuoteIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

// analyticsSchemaTextValue renders a driver value as the pin's
// isString-checked text (nil and non-text read as "").
func analyticsSchemaTextValue(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}
