package store

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
)

// Migration v8 (lane analytics_schema): faithful port of
// 0008-baseline.ts @ 5221b9a22217 — the frozen compatibility schema
// for every database that predates v8. BASELINE_V8_SCHEMA_SQL is
// copied verbatim (CREATE TABLE/INDEX IF NOT EXISTS throughout);
// the data steps follow in the pin's order:
//
//  1. migrateToBaselineV8: DDL, then INSERT OR IGNORE backfills for
//     projection_thread_read_baselines and projection_direct_reads
//     (appliedAt param), then compactConversationHistory,
//     compactMailboxHistory, migrateProviderSessionsForGrok and
//     migrateReactionsForActors.
//  2. compactConversationHistory keeps only the latest thread
//     snapshot event per thread, rewrites its payload with
//     recovery.turnProviderSessionIds, mirrors the detail into the
//     activity row, deletes superseded snapshot events/activities
//     and orphan receipts. On a fresh or baseline-shaped database
//     every loop is empty and only deleteOrphanReceipts can bite.
//  3. The grok/reactions rebuilds are conditional on the existing
//     table shape (sqlite_master sql / table_info), exactly like
//     the pin; on a database the DDL above just created they are
//     no-ops.
//
// JSON note: the compacted payload is rebuilt through a Go map, so
// its keys marshal in sorted order instead of the pin's insertion
// order. JSON object key order is not observable by any reader
// (the event log is replayed through a parser), so this is a
// byte-level divergence with no semantic effect.

// analyticsSchemaBaselineV8SQL is BASELINE_V8_SCHEMA_SQL, verbatim.
const analyticsSchemaBaselineV8SQL = `
  CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    applied_at TEXT NOT NULL
  );
  CREATE TABLE IF NOT EXISTS orchestration_events (
    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL UNIQUE,
    command_id TEXT NOT NULL,
    aggregate_type TEXT NOT NULL,
    aggregate_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    occurred_at TEXT NOT NULL,
    payload_json TEXT NOT NULL CHECK(json_valid(payload_json))
  );
  CREATE INDEX IF NOT EXISTS orchestration_events_aggregate
    ON orchestration_events(aggregate_type, aggregate_id, sequence);
  CREATE INDEX IF NOT EXISTS orchestration_events_command
    ON orchestration_events(command_id);
  CREATE TABLE IF NOT EXISTS orchestration_command_receipts (
    command_id TEXT PRIMARY KEY,
    accepted_at TEXT NOT NULL,
    first_sequence INTEGER NOT NULL,
    last_sequence INTEGER NOT NULL,
    result_json TEXT NOT NULL CHECK(json_valid(result_json))
  );
  CREATE TABLE IF NOT EXISTS projection_threads (
    thread_id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    title TEXT NOT NULL,
    active_turn_id TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_agents (
    agent_id TEXT PRIMARY KEY,
    thread_id TEXT,
    model TEXT NOT NULL,
    updated_at TEXT,
    sort_order INTEGER NOT NULL,
    agent_json TEXT NOT NULL CHECK(json_valid(agent_json)),
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_agent_memories (
    memory_id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    text TEXT NOT NULL,
    normalized_text TEXT NOT NULL,
    origin TEXT NOT NULL CHECK(origin IN ('automatic', 'manual')),
    source_turn_id TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(agent_id, normalized_text)
  );
  CREATE INDEX IF NOT EXISTS agent_memories_agent
    ON projection_agent_memories(agent_id, updated_at DESC, memory_id);
  CREATE TABLE IF NOT EXISTS projection_agent_routines (
    routine_id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    name TEXT NOT NULL,
    instruction TEXT NOT NULL,
    active INTEGER NOT NULL CHECK(active IN (0, 1)),
    timezone TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE INDEX IF NOT EXISTS agent_routines_agent
    ON projection_agent_routines(agent_id, updated_at DESC, routine_id);
  CREATE TABLE IF NOT EXISTS projection_routine_triggers (
    trigger_id TEXT PRIMARY KEY,
    routine_id TEXT NOT NULL REFERENCES projection_agent_routines(routine_id) ON DELETE CASCADE,
    schedule_json TEXT NOT NULL CHECK(json_valid(schedule_json)),
    next_run_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(routine_id)
  );
  CREATE INDEX IF NOT EXISTS routine_triggers_due
    ON projection_routine_triggers(next_run_at, routine_id);
  CREATE TABLE IF NOT EXISTS projection_routine_runs (
    run_id TEXT PRIMARY KEY,
    routine_id TEXT NOT NULL REFERENCES projection_agent_routines(routine_id) ON DELETE CASCADE,
    agent_id TEXT NOT NULL,
    trigger_id TEXT,
    run_kind TEXT NOT NULL CHECK(run_kind IN ('scheduled', 'manual')),
    scheduled_for TEXT NOT NULL,
    routine_name TEXT NOT NULL,
    instruction TEXT NOT NULL,
    delivery_id TEXT,
    status TEXT NOT NULL CHECK(status IN (
      'queued', 'running', 'needs-attention', 'succeeded', 'failed', 'interrupted', 'cancelled'
    )),
    error TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(trigger_id, scheduled_for)
  );
  CREATE INDEX IF NOT EXISTS routine_runs_routine
    ON projection_routine_runs(routine_id, created_at DESC, run_id);
  CREATE UNIQUE INDEX IF NOT EXISTS routine_runs_delivery
    ON projection_routine_runs(delivery_id) WHERE delivery_id IS NOT NULL;
  CREATE TABLE IF NOT EXISTS projection_provider_sessions (
    id TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
    provider TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'grok')),
    external_session_id TEXT NOT NULL,
    model TEXT NOT NULL,
    effort TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('active', 'inactive', 'failed')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    resume_cursor TEXT,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(provider, external_session_id)
  );
  CREATE INDEX IF NOT EXISTS provider_sessions_thread
    ON projection_provider_sessions(thread_id, provider, state);
  CREATE TABLE IF NOT EXISTS projection_turns (
    turn_id TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
    provider_session_id TEXT REFERENCES projection_provider_sessions(id) ON DELETE SET NULL,
    status TEXT NOT NULL,
    started_at TEXT NOT NULL,
    completed_at TEXT,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_thread_messages (
    thread_id TEXT NOT NULL REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
    message_id TEXT NOT NULL,
    turn_id TEXT,
    author TEXT NOT NULL,
    status TEXT NOT NULL,
    item_type TEXT,
    created_at TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    message_json TEXT NOT NULL CHECK(json_valid(message_json)),
    last_event_sequence INTEGER NOT NULL,
    PRIMARY KEY(thread_id, message_id)
  );
  CREATE INDEX IF NOT EXISTS thread_messages_order
    ON projection_thread_messages(thread_id, created_at, ordinal);
  CREATE INDEX IF NOT EXISTS thread_messages_page_order
    ON projection_thread_messages(thread_id, created_at, ordinal, message_id);
  CREATE TABLE IF NOT EXISTS projection_thread_reads (
    thread_id TEXT NOT NULL REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
    member_id TEXT NOT NULL,
    through_message_id TEXT,
    updated_at TEXT NOT NULL,
    PRIMARY KEY(thread_id, member_id)
  );
  CREATE TABLE IF NOT EXISTS projection_thread_read_baselines (
    thread_id TEXT PRIMARY KEY REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
    through_message_id TEXT,
    initialized_at TEXT NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_thread_activities (
    activity_id TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
    turn_id TEXT,
    activity_type TEXT NOT NULL,
    payload_json TEXT NOT NULL CHECK(json_valid(payload_json)),
    created_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_mailbox_messages (
    message_id TEXT PRIMARY KEY,
    sender_kind TEXT NOT NULL,
    sender_agent_id TEXT,
    text TEXT NOT NULL,
    reply_to_message_id TEXT,
    created_at TEXT NOT NULL,
    message_json TEXT NOT NULL CHECK(json_valid(message_json)),
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_deliveries (
    delivery_id TEXT PRIMARY KEY,
    message_id TEXT NOT NULL REFERENCES projection_mailbox_messages(message_id) ON DELETE CASCADE,
    recipient_agent_id TEXT NOT NULL,
    status TEXT NOT NULL,
    turn_id TEXT,
    error TEXT,
    created_at TEXT NOT NULL,
    delivery_json TEXT NOT NULL CHECK(json_valid(delivery_json)),
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_queue_state (
    agent_id TEXT PRIMARY KEY,
    paused INTEGER NOT NULL CHECK(paused IN (0, 1)),
    metadata_json TEXT NOT NULL CHECK(json_valid(metadata_json)),
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_reactions (
    agent_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    emoji TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK(actor_kind IN ('user', 'bot')),
    actor_bot_id TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL,
    PRIMARY KEY(agent_id, message_id, actor_kind, actor_bot_id)
  );
  CREATE TABLE IF NOT EXISTS projection_attachments (
    attachment_id TEXT PRIMARY KEY,
    owner_kind TEXT NOT NULL,
    owner_id TEXT NOT NULL,
    name TEXT NOT NULL,
    path TEXT NOT NULL,
    metadata_json TEXT NOT NULL CHECK(json_valid(metadata_json)),
    created_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_thread_summaries (
    summary_id TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
    through_message_id TEXT,
    summary_text TEXT NOT NULL,
    estimated_tokens INTEGER NOT NULL,
    created_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_direct_threads (
    thread_id TEXT PRIMARY KEY,
    member_a_id TEXT NOT NULL,
    member_b_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_message_id TEXT,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(member_a_id, member_b_id)
  );
  CREATE INDEX IF NOT EXISTS direct_threads_member_a
    ON projection_direct_threads(member_a_id, updated_at DESC);
  CREATE INDEX IF NOT EXISTS direct_threads_member_b
    ON projection_direct_threads(member_b_id, updated_at DESC);
  CREATE TABLE IF NOT EXISTS projection_direct_messages (
    message_id TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL REFERENCES projection_direct_threads(thread_id) ON DELETE CASCADE,
    sender_member_id TEXT NOT NULL,
    recipient_member_id TEXT NOT NULL,
    text TEXT NOT NULL,
    created_at TEXT NOT NULL,
    message_json TEXT NOT NULL CHECK(json_valid(message_json)),
    last_event_sequence INTEGER NOT NULL
  );
  CREATE INDEX IF NOT EXISTS direct_messages_thread
    ON projection_direct_messages(thread_id, last_event_sequence);
  CREATE TABLE IF NOT EXISTS projection_direct_reads (
    thread_id TEXT NOT NULL REFERENCES projection_direct_threads(thread_id) ON DELETE CASCADE,
    member_id TEXT NOT NULL,
    last_read_sequence INTEGER NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY(thread_id, member_id)
  );
  CREATE TABLE IF NOT EXISTS file_deletion_outbox (
    id TEXT PRIMARY KEY,
    path TEXT NOT NULL UNIQUE,
    reason TEXT NOT NULL,
    created_at TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT
  );
`

// analyticsSchemaUpBaselineV8 is migrateToBaselineV8: the frozen DDL
// block, the read-baseline backfills, then the four data steps in
// pin order.
func analyticsSchemaUpBaselineV8(ctx context.Context, ex analyticsSchemaExec, appliedAt string) error {
	if err := analyticsSchemaExecAll(ctx, ex, analyticsSchemaSplitSQL(analyticsSchemaBaselineV8SQL)); err != nil {
		return err
	}
	backfills := []string{
		`INSERT OR IGNORE INTO projection_thread_read_baselines (
	       thread_id, through_message_id, initialized_at
	     )
	     SELECT thread.thread_id,
	       (
	         SELECT message.message_id
	         FROM projection_thread_messages message
	         WHERE message.thread_id = thread.thread_id
	         ORDER BY message.created_at DESC, message.ordinal DESC, message.message_id DESC
	         LIMIT 1
	       ),
	       ?
	     FROM projection_threads thread`,
		`INSERT OR IGNORE INTO projection_direct_reads (
	       thread_id, member_id, last_read_sequence, updated_at
	     )
	     SELECT thread_id, member_a_id, last_event_sequence, ?
	     FROM projection_direct_threads`,
		`INSERT OR IGNORE INTO projection_direct_reads (
	       thread_id, member_id, last_read_sequence, updated_at
	     )
	     SELECT thread_id, member_b_id, last_event_sequence, ?
	     FROM projection_direct_threads`,
	}
	for _, stmt := range backfills {
		if _, err := ex.ExecContext(ctx, stmt, appliedAt); err != nil {
			return err
		}
	}
	if err := analyticsSchemaCompactConversationHistory(ctx, ex); err != nil {
		return err
	}
	if err := analyticsSchemaCompactMailboxHistory(ctx, ex); err != nil {
		return err
	}
	if err := analyticsSchemaMigrateProviderSessionsForGrok(ctx, ex); err != nil {
		return err
	}
	return analyticsSchemaMigrateReactionsForActors(ctx, ex)
}

// analyticsSchemaSnapshotEvent is one kept thread-snapshot row of
// compactConversationHistory (SnapshotEventRow in the pin).
type analyticsSchemaSnapshotEvent struct {
	sequence int64
	command  string
	thread   string
	payload  map[string]any
}

// analyticsSchemaCompactConversationHistory ports
// compactConversationHistory: keep the latest snapshot event per
// thread (rows arrive ordered by aggregate_id, sequence; the map
// overwrite in the pin keeps the last), stamp its payload's
// recovery.turnProviderSessionIds, mirror payload.detail into the
// activity row, delete the superseded snapshot events/activities,
// and finally delete orphan receipts.
func analyticsSchemaCompactConversationHistory(ctx context.Context, ex analyticsSchemaExec) error {
	events, err := analyticsSchemaCollectSnapshotEvents(ctx, ex)
	if err != nil {
		return err
	}
	latestByThread := make(map[string]analyticsSchemaSnapshotEvent)
	for _, event := range events {
		latestByThread[event.thread] = event
	}
	if len(latestByThread) > 0 {
		// Deterministic order (the pin iterates insertion order;
		// the writes are per-thread independent either way).
		threads := make([]string, 0, len(latestByThread))
		for threadID := range latestByThread {
			threads = append(threads, threadID)
		}
		sort.Strings(threads)
		for _, threadID := range threads {
			event := latestByThread[threadID]
			if err := analyticsSchemaCompactOneThread(ctx, ex, event); err != nil {
				return err
			}
		}
	}
	return analyticsSchemaDeleteOrphanReceipts(ctx, ex)
}

func analyticsSchemaCompactOneThread(ctx context.Context, ex analyticsSchemaExec, event analyticsSchemaSnapshotEvent) error {
	detail, _ := event.payload["detail"].(map[string]any)
	if detail == nil {
		detail = map[string]any{}
	}
	recovery := analyticsSchemaRecordValue(event.payload["recovery"])
	turnIDs, err := analyticsSchemaTurnProviderSessionIDs(ctx, ex, event.thread)
	if err != nil {
		return err
	}
	recovery["turnProviderSessionIds"] = turnIDs
	payload := make(map[string]any, len(event.payload)+1)
	for key, value := range event.payload {
		payload[key] = value
	}
	payload["recovery"] = recovery
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	revisionJSON, err := json.Marshal(map[string]any{"revision": event.sequence})
	if err != nil {
		return err
	}
	steps := []struct {
		query string
		args  []any
	}{
		{`UPDATE orchestration_events SET payload_json = ? WHERE sequence = ?`,
			[]any{string(payloadJSON), event.sequence}},
		{`UPDATE orchestration_command_receipts SET result_json = ? WHERE command_id = ?`,
			[]any{string(revisionJSON), event.command}},
		{`UPDATE projection_thread_activities SET payload_json = ?
		 WHERE thread_id = ? AND last_event_sequence = ?`,
			[]any{string(detailJSON), event.thread, event.sequence}},
		{`DELETE FROM projection_thread_activities
		 WHERE thread_id = ? AND last_event_sequence IN (
		   SELECT sequence FROM orchestration_events
		   WHERE aggregate_type = 'thread' AND aggregate_id = ? AND sequence < ?
		     AND json_type(payload_json, '$.snapshot') = 'object'
		 )`,
			[]any{event.thread, event.thread, event.sequence}},
		{`DELETE FROM orchestration_events
		 WHERE aggregate_type = 'thread' AND aggregate_id = ? AND sequence < ?
		   AND json_type(payload_json, '$.snapshot') = 'object'`,
			[]any{event.thread, event.sequence}},
	}
	for _, step := range steps {
		if _, err := ex.ExecContext(ctx, step.query, step.args...); err != nil {
			return err
		}
	}
	return nil
}

// analyticsSchemaCollectSnapshotEvents reads the thread events the
// pin scans, applying its row guards (numeric sequence, string ids,
// object payload with an object snapshot). Rows are fully drained
// before any write, like the pin's .all().
func analyticsSchemaCollectSnapshotEvents(ctx context.Context, ex analyticsSchemaExec) ([]analyticsSchemaSnapshotEvent, error) {
	rows, err := ex.QueryContext(ctx,
		`SELECT sequence, command_id, aggregate_id, payload_json
		 FROM orchestration_events
		 WHERE aggregate_type = 'thread'
		 ORDER BY aggregate_id, sequence`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	events := make([]analyticsSchemaSnapshotEvent, 0)
	for rows.Next() {
		var sequence, commandID, threadID, payloadJSON any
		if err := rows.Scan(&sequence, &commandID, &threadID, &payloadJSON); err != nil {
			return nil, err
		}
		seq, ok := analyticsSchemaAsInt(sequence)
		command, isText := analyticsSchemaStringValue(commandID)
		thread, threadIsText := analyticsSchemaStringValue(threadID)
		payloadText, payloadIsText := analyticsSchemaStringValue(payloadJSON)
		if !ok || !isText || !threadIsText || !payloadIsText {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(payloadText), &payload); err != nil || payload == nil {
			continue
		}
		if _, isObject := payload["snapshot"].(map[string]any); !isObject {
			continue
		}
		events = append(events, analyticsSchemaSnapshotEvent{
			sequence: int64(seq), command: command, thread: thread, payload: payload,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// analyticsSchemaTurnProviderSessionIDs ports turnProviderSessionIds:
// turn_id -> provider_session_id (null kept), skipping rows whose
// turn_id is not text or whose provider_session_id is neither null
// nor text.
func analyticsSchemaTurnProviderSessionIDs(ctx context.Context, ex analyticsSchemaExec, threadID string) (map[string]any, error) {
	rows, err := ex.QueryContext(ctx,
		"SELECT turn_id, provider_session_id FROM projection_turns WHERE thread_id = ?", threadID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := make(map[string]any)
	for rows.Next() {
		var turnID, sessionID any
		if err := rows.Scan(&turnID, &sessionID); err != nil {
			return nil, err
		}
		turn, ok := analyticsSchemaStringValue(turnID)
		if !ok {
			continue
		}
		if sessionID == nil {
			result[turn] = nil
			continue
		}
		session, isText := analyticsSchemaStringValue(sessionID)
		if !isText {
			continue
		}
		result[turn] = session
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// analyticsSchemaRecordValue mirrors recordValue: an object passes,
// anything else reads as {}.
func analyticsSchemaRecordValue(value any) map[string]any {
	if record, ok := value.(map[string]any); ok && record != nil {
		return record
	}
	return map[string]any{}
}

// analyticsSchemaStringValue mirrors the pin's isString guard.
func analyticsSchemaStringValue(raw any) (string, bool) {
	switch v := raw.(type) {
	case string:
		return v, true
	case []byte:
		return string(v), true
	}
	return "", false
}

// analyticsSchemaCompactMailboxHistory ports compactMailboxHistory:
// delete mailbox events older than the newest, then orphans.
func analyticsSchemaCompactMailboxHistory(ctx context.Context, ex analyticsSchemaExec) error {
	rows, err := ex.QueryContext(ctx,
		`SELECT MAX(sequence) AS sequence FROM orchestration_events
		 WHERE aggregate_type = 'mailbox' AND aggregate_id = 'mailbox'`)
	if err != nil {
		return err
	}
	var raw any
	hasRow := false
	for rows.Next() {
		hasRow = true
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return err
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	maxSeq, ok := analyticsSchemaAsInt(raw)
	if !hasRow || !ok {
		return nil
	}
	if _, err := ex.ExecContext(ctx,
		`DELETE FROM orchestration_events
		 WHERE aggregate_type = 'mailbox' AND aggregate_id = 'mailbox' AND sequence < ?`, maxSeq); err != nil {
		return err
	}
	return analyticsSchemaDeleteOrphanReceipts(ctx, ex)
}

// analyticsSchemaDeleteOrphanReceipts ports deleteOrphanReceipts.
func analyticsSchemaDeleteOrphanReceipts(ctx context.Context, ex analyticsSchemaExec) error {
	_, err := ex.ExecContext(ctx, `DELETE FROM orchestration_command_receipts
		WHERE NOT EXISTS (
		  SELECT 1 FROM orchestration_events
		  WHERE orchestration_events.command_id = orchestration_command_receipts.command_id
		)`)
	return err
}

// analyticsSchemaMigrateProviderSessionsForGrok ports
// migrateProviderSessionsForGrok: rebuild the table only when its
// stored SQL lacks the grok provider literal.
func analyticsSchemaMigrateProviderSessionsForGrok(ctx context.Context, ex analyticsSchemaExec) error {
	rows, err := ex.QueryContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'projection_provider_sessions'")
	if err != nil {
		return err
	}
	var raw any
	found := false
	for rows.Next() {
		found = true
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return err
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	sqlText, isText := analyticsSchemaStringValue(raw)
	if !found || !isText || strings.Contains(sqlText, "'grok'") {
		return nil
	}
	return analyticsSchemaExecAll(ctx, ex, []string{`
    CREATE TABLE projection_provider_sessions_v7 (
      id TEXT PRIMARY KEY,
      thread_id TEXT NOT NULL REFERENCES projection_threads(thread_id) ON DELETE CASCADE,
      provider TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'grok')),
      external_session_id TEXT NOT NULL,
      model TEXT NOT NULL,
      effort TEXT NOT NULL,
      state TEXT NOT NULL CHECK(state IN ('active', 'inactive', 'failed')),
      created_at TEXT NOT NULL,
      updated_at TEXT NOT NULL,
      resume_cursor TEXT,
      last_event_sequence INTEGER NOT NULL,
      UNIQUE(provider, external_session_id)
    )`,
		`INSERT INTO projection_provider_sessions_v7 (
      id, thread_id, provider, external_session_id, model, effort, state,
      created_at, updated_at, resume_cursor, last_event_sequence
    ) SELECT
      id, thread_id, provider, external_session_id, model, effort, state,
      created_at, updated_at, resume_cursor, last_event_sequence
    FROM projection_provider_sessions`,
		`DROP TABLE projection_provider_sessions`,
		`ALTER TABLE projection_provider_sessions_v7 RENAME TO projection_provider_sessions`,
		`CREATE INDEX provider_sessions_thread
      ON projection_provider_sessions(thread_id, provider, state)`,
	})
}

// analyticsSchemaMigrateReactionsForActors ports the v8-local
// migrateReactionsForActors: rebuild only when actor_kind is absent
// (the pre-v8 reactions shape maps every row to actor 'user'/”).
func analyticsSchemaMigrateReactionsForActors(ctx context.Context, ex analyticsSchemaExec) error {
	hasActorKind, err := analyticsSchemaTableHasColumn(ctx, ex, "projection_reactions", "actor_kind")
	if err != nil {
		return err
	}
	if hasActorKind {
		return nil
	}
	return analyticsSchemaExecAll(ctx, ex, []string{`
    CREATE TABLE projection_reactions_v8 (
      agent_id TEXT NOT NULL,
      message_id TEXT NOT NULL,
      emoji TEXT NOT NULL,
      actor_kind TEXT NOT NULL CHECK(actor_kind IN ('user', 'bot')),
      actor_bot_id TEXT NOT NULL,
      updated_at TEXT NOT NULL,
      last_event_sequence INTEGER NOT NULL,
      PRIMARY KEY(agent_id, message_id, actor_kind, actor_bot_id)
    )`,
		`INSERT INTO projection_reactions_v8 (
      agent_id, message_id, emoji, actor_kind, actor_bot_id, updated_at, last_event_sequence
    )
    SELECT agent_id, message_id, emoji, 'user', '', updated_at, last_event_sequence
    FROM projection_reactions`,
		`DROP TABLE projection_reactions`,
		`ALTER TABLE projection_reactions_v8 RENAME TO projection_reactions`,
	})
}
