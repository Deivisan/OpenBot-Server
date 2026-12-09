package store

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// Analytics schema applicator hermetic tests (lane
// analytics_schema): real SQLite files in t.TempDir(), no network,
// no real userData. They prove the Bun migrations 8..15 land with
// real DDL, a continuous schema_migrations history, and the data
// steps (v8 compaction/backfills, v9 session refresh, v12 reaction
// rebuild, v13 id rewrite) behaving as the pin dictates.

func analyticsSchemaTestOpen(t *testing.T) *DB {
	t.Helper()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func analyticsSchemaTestVersions(t *testing.T, db *DB) map[int64]string {
	t.Helper()
	ctx := context.Background()
	rows, err := db.Query(ctx, "SELECT version, applied_at FROM schema_migrations ORDER BY version")
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	out := make(map[int64]string, len(rows))
	for _, row := range rows {
		var version int64
		switch v := row["version"].(type) {
		case int64:
			version = v
		case float64:
			version = int64(v)
		}
		applied, _ := row["applied_at"].(string)
		out[version] = applied
	}
	return out
}

func analyticsSchemaTestColumnNames(t *testing.T, db *DB, table string) []string {
	t.Helper()
	rows, err := db.Query(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if name, ok := row["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func analyticsSchemaTestExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func analyticsSchemaTestAppliedList(applied []int) string {
	parts := make([]string, len(applied))
	for i, v := range applied {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ",")
}

func TestAnalyticsSchemaApplyFreshEmptyDB(t *testing.T) {
	db := analyticsSchemaTestOpen(t)
	ctx := context.Background()

	applied, err := db.ApplyAnalyticsSchema(ctx)
	if err != nil {
		t.Fatalf("ApplyAnalyticsSchema: %v", err)
	}
	if got := analyticsSchemaTestAppliedList(applied); got != "8,9,10,11,12,13,14,15" {
		t.Fatalf("applied = %v, want 8..15", applied)
	}
	stamps := analyticsSchemaTestVersions(t, db)
	if len(stamps) != 8 {
		t.Fatalf("schema_migrations = %v, want exactly 8..15", stamps)
	}
	stamp := stamps[15]
	if stamp == "" || !strings.HasSuffix(stamp, "Z") || len(stamp) != 24 {
		t.Fatalf("v15 applied_at = %q, want Bun toISOString shape", stamp)
	}
	for v := int64(8); v <= 15; v++ {
		if stamps[v] != stamp {
			t.Fatalf("applied_at[%d] = %q, want the single run stamp %q (Bun parity)", v, stamps[v], stamp)
		}
	}
	// Every v8 baseline table plus the v15 analytics tables exist.
	for _, table := range []string{
		"schema_migrations", "orchestration_events", "orchestration_command_receipts",
		"projection_threads", "projection_agents", "projection_agent_memories",
		"projection_agent_routines", "projection_routine_triggers", "projection_routine_runs",
		"projection_provider_sessions", "projection_turns", "projection_thread_messages",
		"projection_thread_reads", "projection_thread_read_baselines",
		"projection_thread_activities", "projection_mailbox_messages", "projection_deliveries",
		"projection_queue_state", "projection_reactions", "projection_attachments",
		"projection_thread_summaries", "projection_direct_threads", "projection_direct_messages",
		"projection_direct_reads", "file_deletion_outbox",
		"agent_usage_records", "agent_usage_checkpoints", "agent_usage_activity",
	} {
		exists, err := db.TableExists(ctx, table)
		if err != nil || !exists {
			t.Fatalf("table %s exists=%v err=%v, want present", table, exists, err)
		}
	}
	// Column order is load-bearing (positional INSERTs in writers).
	wantCols := []string{
		"agent_id", "record_id", "session_id", "turn_id", "provider", "model",
		"occurred_at", "tokens_json", "estimated_cost_usd", "rate_basis", "recorded_at",
	}
	if got := analyticsSchemaTestColumnNames(t, db, "agent_usage_records"); strings.Join(got, ",") != strings.Join(wantCols, ",") {
		t.Fatalf("agent_usage_records columns = %v, want %v", got, wantCols)
	}
	// v12 final reactions shape.
	reactionCols := analyticsSchemaTestColumnNames(t, db, "projection_reactions")
	joined := strings.Join(reactionCols, ",")
	if !strings.Contains(joined, "actor_agent_id") || strings.Contains(joined, "actor_bot_id") {
		t.Fatalf("projection_reactions columns = %v, want actor_agent_id (v12 shape)", reactionCols)
	}

	// Idempotent: a second run applies and stamps nothing.
	applied2, err := db.ApplyAnalyticsSchema(ctx)
	if err != nil {
		t.Fatalf("second ApplyAnalyticsSchema: %v", err)
	}
	if len(applied2) != 0 {
		t.Fatalf("second run applied = %v, want none", applied2)
	}
	if stamps2 := analyticsSchemaTestVersions(t, db); len(stamps2) != 8 || stamps2[15] != stamp {
		t.Fatalf("after second run schema_migrations = %v, want unchanged", stamps2)
	}
}

func TestAnalyticsSchemaApplyFromBaselineV8Staged(t *testing.T) {
	db := analyticsSchemaTestOpen(t)
	ctx := context.Background()
	const stageStamp = "2026-01-01T00:00:00.000Z"
	applied, err := db.applyAnalyticsSchemaThrough(ctx, 8, stageStamp)
	if err != nil {
		t.Fatalf("stage v8: %v", err)
	}
	if len(applied) != 1 || applied[0] != 8 {
		t.Fatalf("stage applied = %v, want [8]", applied)
	}
	// Seed pre-v9 rows in v8 shapes.
	analyticsSchemaTestExec(t, db, `INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('th1', 'a1', 'T', NULL, ?, ?, 1)`, stageStamp, stageStamp)
	analyticsSchemaTestExec(t, db, `INSERT INTO projection_provider_sessions
		(id, thread_id, provider, external_session_id, model, effort, state,
		 created_at, updated_at, resume_cursor, last_event_sequence)
		VALUES ('ps1', 'th1', 'codex', 'ext1', 'm', 'e', 'active', ?, ?, NULL, 1)`, stageStamp, stageStamp)
	analyticsSchemaTestExec(t, db, `INSERT INTO projection_reactions
		(agent_id, message_id, emoji, actor_kind, actor_bot_id, updated_at, last_event_sequence)
		VALUES ('a1', 'm1', '+1', 'bot', 'bot-actor', ?, 1)`, stageStamp)

	applied, err = db.ApplyAnalyticsSchema(ctx)
	if err != nil {
		t.Fatalf("ApplyAnalyticsSchema from v8: %v", err)
	}
	if got := analyticsSchemaTestAppliedList(applied); got != "9,10,11,12,13,14,15" {
		t.Fatalf("applied = %v, want 9..15", applied)
	}
	stamps := analyticsSchemaTestVersions(t, db)
	if stamps[8] != stageStamp {
		t.Fatalf("v8 stamp rewritten: %q, want staged %q", stamps[8], stageStamp)
	}
	// v9 refresh: active session inactivated with the run stamp.
	rows, err := db.Query(ctx, "SELECT state, updated_at FROM projection_provider_sessions WHERE id = 'ps1'")
	if err != nil || len(rows) != 1 {
		t.Fatalf("provider session rows = %v err %v", rows, err)
	}
	if rows[0]["state"] != "inactive" || rows[0]["updated_at"] != stamps[9] {
		t.Fatalf("provider session = %v, want inactive @ v9 stamp %q", rows[0], stamps[9])
	}
	// v12 rebuild: bot actor becomes agent actor, id carried over.
	rows, err = db.Query(ctx, "SELECT actor_kind, actor_agent_id FROM projection_reactions WHERE agent_id = 'a1'")
	if err != nil || len(rows) != 1 {
		t.Fatalf("reaction rows = %v err %v", rows, err)
	}
	if rows[0]["actor_kind"] != "agent" || rows[0]["actor_agent_id"] != "bot-actor" {
		t.Fatalf("reaction = %v, want agent/bot-actor", rows[0])
	}
}

func TestAnalyticsSchemaV13GeneratedAgentIDs(t *testing.T) {
	db := analyticsSchemaTestOpen(t)
	ctx := context.Background()
	const stageStamp = "2026-01-01T00:00:00.000Z"
	if _, err := db.applyAnalyticsSchemaThrough(ctx, 12, stageStamp); err != nil {
		t.Fatalf("stage v12: %v", err)
	}
	const uuid = "11111111-1111-4111-8111-111111111111"
	oldID := "bot-" + uuid
	newID := "agent-" + uuid
	threadID := "thread-" + oldID
	agentJSON := `{"id":"` + oldID + `","avatarSeed":"` + oldID +
		`","workspacePath":"/home/u/OpenBot/Bots/` + oldID + `"}`
	analyticsSchemaTestExec(t, db, `INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES (?, ?, 'T', NULL, ?, ?, 1)`, threadID, oldID, stageStamp, stageStamp)
	analyticsSchemaTestExec(t, db, `INSERT INTO projection_agents
		(agent_id, thread_id, model, updated_at, sort_order, agent_json, last_event_sequence)
		VALUES (?, ?, 'm', ?, 1, ?, 1)`, oldID, threadID, stageStamp, agentJSON)
	messageJSON := `{"text":"ping ` + oldID + ` at /home/u/OpenBot/Bots/` + oldID + `"}`
	analyticsSchemaTestExec(t, db, `INSERT INTO projection_thread_messages
		(thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal,
		 message_json, last_event_sequence)
		VALUES (?, 'm1', NULL, 'user', 'completed', NULL, ?, 1, ?, 1)`, threadID, stageStamp, messageJSON)
	analyticsSchemaTestExec(t, db, `INSERT INTO projection_agent_memories
		(memory_id, agent_id, text, normalized_text, origin, source_turn_id,
		 created_at, updated_at, last_event_sequence)
		VALUES ('mem1', ?, ?, ?, 'manual', NULL, ?, ?, 1)`,
		oldID, "remember "+oldID, "remember "+oldID, stageStamp, stageStamp)

	applied, err := db.ApplyAnalyticsSchema(ctx)
	if err != nil {
		t.Fatalf("ApplyAnalyticsSchema (v13): %v", err)
	}
	if got := analyticsSchemaTestAppliedList(applied); got != "13,14,15" {
		t.Fatalf("applied = %v, want 13,14,15", applied)
	}
	rows, err := db.Query(ctx, "SELECT agent_id, agent_json FROM projection_agents")
	if err != nil || len(rows) != 1 {
		t.Fatalf("agents = %v err %v", rows, err)
	}
	if rows[0]["agent_id"] != newID {
		t.Fatalf("agent_id = %v, want renamed %s", rows[0]["agent_id"], newID)
	}
	agentJSONAfter, _ := rows[0]["agent_json"].(string)
	if !strings.Contains(agentJSONAfter, "/OpenBot/Agents/"+newID) {
		t.Fatalf("agent_json workspace not rebased: %s", agentJSONAfter)
	}
	if !strings.Contains(agentJSONAfter, `"avatarSeed":"`+oldID+`"`) {
		t.Fatalf("avatarSeed not preserved (mask/restore broken): %s", agentJSONAfter)
	}
	rows, err = db.Query(ctx, "SELECT thread_id, message_json FROM projection_thread_messages")
	if err != nil || len(rows) != 1 {
		t.Fatalf("messages = %v err %v", rows, err)
	}
	msgAfter, _ := rows[0]["message_json"].(string)
	if strings.Contains(msgAfter, oldID) {
		t.Fatalf("message still quotes old id: %s", msgAfter)
	}
	if !strings.Contains(msgAfter, newID) || !strings.Contains(msgAfter, "/OpenBot/Agents/"+newID) {
		t.Fatalf("message not rewritten: %s", msgAfter)
	}
	if rows[0]["thread_id"] != "thread-"+newID {
		t.Fatalf("thread_id = %v, want derived rename", rows[0]["thread_id"])
	}
	// Memory identifiers rewrite; the sentence itself is preserved.
	rows, err = db.Query(ctx, "SELECT agent_id, text FROM projection_agent_memories")
	if err != nil || len(rows) != 1 {
		t.Fatalf("memories = %v err %v", rows, err)
	}
	if rows[0]["agent_id"] != newID || rows[0]["text"] != "remember "+oldID {
		t.Fatalf("memory = %v, want new agent_id + preserved text", rows[0])
	}
}

func TestAnalyticsSchemaBaselineV8Compaction(t *testing.T) {
	db := analyticsSchemaTestOpen(t)
	ctx := context.Background()
	// Minimal pre-v8 event log (the v8 DDL keeps these shapes via
	// IF NOT EXISTS and creates the rest).
	analyticsSchemaTestExec(t, db, `CREATE TABLE orchestration_events (
		sequence INTEGER PRIMARY KEY, command_id TEXT NOT NULL,
		aggregate_type TEXT NOT NULL, aggregate_id TEXT NOT NULL,
		payload_json TEXT NOT NULL)`)
	analyticsSchemaTestExec(t, db, `CREATE TABLE orchestration_command_receipts (
		command_id TEXT PRIMARY KEY, result_json TEXT NOT NULL)`)
	analyticsSchemaTestExec(t, db, `INSERT INTO orchestration_events
		VALUES (1, 'c1', 'mailbox', 'mailbox', '{}')`)
	analyticsSchemaTestExec(t, db, `INSERT INTO orchestration_events
		VALUES (2, 'c2', 'mailbox', 'mailbox', '{}')`)
	analyticsSchemaTestExec(t, db, `INSERT INTO orchestration_events
		VALUES (3, 'c3', 'thread', 'thX', '{"snapshot":{},"detail":{"x":1}}')`)
	for _, receipt := range []string{"c1", "c-orphan", "c3"} {
		analyticsSchemaTestExec(t, db,
			"INSERT INTO orchestration_command_receipts VALUES (?, '{}')", receipt)
	}

	applied, err := db.applyAnalyticsSchemaThrough(ctx, 8, "2026-01-01T00:00:00.000Z")
	if err != nil {
		t.Fatalf("apply v8: %v", err)
	}
	if len(applied) != 1 || applied[0] != 8 {
		t.Fatalf("applied = %v, want [8]", applied)
	}
	rows, err := db.Query(ctx, "SELECT command_id FROM orchestration_command_receipts ORDER BY command_id")
	if err != nil || len(rows) != 1 || rows[0]["command_id"] != "c3" {
		t.Fatalf("receipts after v8 = %v, want only c3 (c1 orphaned by mailbox compaction, c-orphan never had an event)", rows)
	}
	rows, err = db.Query(ctx, "SELECT sequence, payload_json FROM orchestration_events ORDER BY sequence")
	if err != nil || len(rows) != 2 {
		t.Fatalf("events after v8 = %v, want sequences 2,3", rows)
	}
	latest, _ := rows[1]["payload_json"].(string)
	if !strings.Contains(latest, "turnProviderSessionIds") {
		t.Fatalf("compacted thread payload lacks recovery.turnProviderSessionIds: %s", latest)
	}
}

func TestAnalyticsSchemaGapHistoryRefused(t *testing.T) {
	db := analyticsSchemaTestOpen(t)
	ctx := context.Background()
	analyticsSchemaTestExec(t, db, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`)
	analyticsSchemaTestExec(t, db,
		"INSERT INTO schema_migrations VALUES (15, '2026-12-01T00:00:00.000Z')")

	applied, err := db.ApplyAnalyticsSchema(ctx)
	if err == nil {
		t.Fatalf("ApplyAnalyticsSchema on lone-v15 history succeeded (%v), want gap refusal", applied)
	}
	if !errors.Is(err, ErrAnalyticsSchemaHistoryGap) || !strings.Contains(err.Error(), "missing version 8") {
		t.Fatalf("error = %v, want ErrAnalyticsSchemaHistoryGap (missing version 8)", err)
	}
	if stamps := analyticsSchemaTestVersions(t, db); len(stamps) != 1 || stamps[15] == "" {
		t.Fatalf("schema_migrations after refusal = %v, want untouched lone v15", stamps)
	}
	for _, table := range []string{"projection_agents", "agent_usage_records"} {
		if exists, _ := db.TableExists(ctx, table); exists {
			t.Fatalf("table %s created despite gap refusal", table)
		}
	}
}

func TestAnalyticsSchemaReadOnlyAlreadyMigratedNoOp(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := db.ApplyAnalyticsSchema(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer ro.Close()
	applied, err := ro.ApplyAnalyticsSchema(ctx)
	if err != nil {
		t.Fatalf("read-only apply over a migrated DB: %v, want clean no-op", err)
	}
	if len(applied) != 0 {
		t.Fatalf("read-only applied = %v, want none", applied)
	}
	if stamps := analyticsSchemaTestVersions(t, ro); len(stamps) != 8 {
		t.Fatalf("schema_migrations = %v, want untouched 8..15", stamps)
	}
}

func TestAnalyticsSchemaBeyondV15Untouched(t *testing.T) {
	db := analyticsSchemaTestOpen(t)
	ctx := context.Background()
	if _, err := db.ApplyAnalyticsSchema(ctx); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	// Simulate the Bun host having migrated further (v16 marker).
	analyticsSchemaTestExec(t, db,
		"INSERT INTO schema_migrations VALUES (16, '2026-12-02T00:00:00.000Z')")
	applied, err := db.ApplyAnalyticsSchema(ctx)
	if err != nil {
		t.Fatalf("apply beyond v15: %v", err)
	}
	if len(applied) != 0 {
		t.Fatalf("applied beyond v15 = %v, want none", applied)
	}
	if stamps := analyticsSchemaTestVersions(t, db); len(stamps) != 9 || stamps[16] == "" {
		t.Fatalf("schema_migrations = %v, want 8..16 untouched", stamps)
	}
}
