//! Agent threads surface — `agent-threads-v1` (rename/delete),
//! `agent-thread-reads-v1` (list/mark per-thread read state) and
//! `agent-thread-pages-v1` (older pages). Wire shapes follow the codecs in
//! `packages/contracts/src/team-protocol/agent-threads-v1.ts`,
//! `agent-thread-reads-v1.ts` and `agent-thread-pages-v1.ts`; the public
//! `taskId` is the Bun task id (`legacy_task_id` when present, otherwise the
//! `projection_threads.thread_id`). Read state lives in the real
//! `projection_thread_reads` table (latest row per thread wins, the same
//! projection `GET /v1/agents/conversation-reads` reads).
//!
//! Module of the `openbot-core` crate; it reuses the dispatch helpers
//! (`sqlite_json_rows`, `sql_lit`, `project_message_row`, ...).

use super::*;
use serde_json::{json, Value};

/// Reads one required identifier field from a request body (400 when absent
/// or outside the wire identifier pattern).
pub fn body_id(body: &Value, key: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{key} is required")))
}

/// The rename title codec: trimmed, non-empty, at most 120 chars and no
/// control / line-separator characters.
fn thread_title(body: &Value) -> Result<String, RpcError> {
    let raw = body
        .get("title")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("title is required"))?;
    let title = raw.trim();
    let invalid = title.is_empty()
        || title.chars().count() > 120
        || title
            .chars()
            .any(|c| c.is_control() || c == '\u{2028}' || c == '\u{2029}');
    if invalid {
        return Err(invalid_request("title is invalid"));
    }
    Ok(title.to_string())
}

/// Which of `names` exist as tables, resolved in ONE query on the
/// persistent connection.
/// Callers compute their flags once per operation through this instead of
/// probing per query (the older DBs may lack the registry table, and that
/// must neither block nor cost a process per call site). Best-effort: any
/// failure reads as "[table] absent", matching the previous behaviour.
pub async fn existing_tables_checked(ctx: &Ctx, names: &[&str]) -> Result<Vec<String>, RpcError> {
    if names.is_empty() {
        return Ok(Vec::new());
    }
    let list = names
        .iter()
        .map(|name| sql_lit(name))
        .collect::<Vec<_>>()
        .join(", ");
    let rows = sqlite_json_rows(
        ctx,
        &format!("SELECT name AS t FROM sqlite_master WHERE type = 'table' AND name IN ({list});"),
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| row.get("t").and_then(Value::as_str).map(str::to_string))
        .collect())
}

/// Best-effort variant for read paths: a sqlite failure reads as "no
/// tables", which only widens what the caller tolerates.
///
/// Destructive paths must NOT use this: `delete_agent`/`delete_thread` need
/// [`existing_tables_checked`], because treating a failed probe as "table
/// absent" skips the child deletes and leaves orphan rows behind.
pub async fn existing_tables(ctx: &Ctx, names: &[&str]) -> Vec<String> {
    existing_tables_checked(ctx, names)
        .await
        .unwrap_or_default()
}

/// Whether `name` was reported by [`existing_tables`].
pub fn has_table(existing: &[String], name: &str) -> bool {
    existing.iter().any(|found| found == name)
}

/// 404 when the agent is not listed at all (mirrors `requireListedAgent`).
pub async fn require_agent(ctx: &Ctx, agent_id: &str) -> Result<Option<String>, RpcError> {
    let agents = load_agents(ctx).await?;
    match agents.iter().find(|row| row.id == agent_id) {
        Some(agent) => Ok(agent.thread_id.clone()),
        None => Err(RpcError::new("agent_not_found", "agent not found", 404)),
    }
}

/// Resolves a public `taskId` to its `projection_threads.thread_id` for one
/// agent: direct thread id first, then the `projection_agent_threads`
/// registry (`legacy_task_id`, or thread id when the legacy id is null).
/// `has_registry` is the caller's one-shot table flag (see
/// [`existing_tables`]); `None` resolves the flag when the direct hit misses.
pub async fn resolve_task_thread(
    ctx: &Ctx,
    agent_id: &str,
    task_id: &str,
    has_registry: Option<bool>,
) -> Result<String, RpcError> {
    require_agent(ctx, agent_id).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id FROM projection_threads \
             WHERE thread_id = {} AND agent_id = {} LIMIT 1;",
            sql_lit(task_id),
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    if let Some(thread_id) = rows
        .first()
        .and_then(|row| row.get("thread_id"))
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
    {
        return Ok(thread_id.to_string());
    }
    let has_registry = match has_registry {
        Some(flag) => flag,
        None => has_table(
            &existing_tables(ctx, &["projection_agent_threads"]).await,
            "projection_agent_threads",
        ),
    };
    if has_registry {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT thread_id FROM projection_agent_threads \
                 WHERE agent_id = {} \
                 AND (legacy_task_id = {} OR (legacy_task_id IS NULL AND thread_id = {})) \
                 LIMIT 1;",
                sql_lit(agent_id),
                sql_lit(task_id),
                sql_lit(task_id)
            ),
        )
        .await
        .unwrap_or_default();
        if let Some(thread_id) = rows
            .first()
            .and_then(|row| row.get("thread_id"))
            .and_then(Value::as_str)
            .filter(|value| !value.is_empty())
        {
            return Ok(thread_id.to_string());
        }
    }
    Err(RpcError::new("not_found", "thread not found", 404))
}

/// The canonical public `taskId` for a thread (`legacy_task_id` when the
/// registry knows one, otherwise the thread id itself recorded by the
/// caller). `has_registry` is the caller's one-shot table flag (see
/// [`existing_tables`]); `None` resolves the flag here.
pub async fn canonical_task_id(
    ctx: &Ctx,
    thread_id: &str,
    fallback: &str,
    has_registry: Option<bool>,
) -> String {
    let has_registry = match has_registry {
        Some(flag) => flag,
        None => has_table(
            &existing_tables(ctx, &["projection_agent_threads"]).await,
            "projection_agent_threads",
        ),
    };
    if has_registry {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COALESCE(legacy_task_id, thread_id) AS task_id \
                 FROM projection_agent_threads WHERE thread_id = {} LIMIT 1;",
                sql_lit(thread_id)
            ),
        )
        .await
        .unwrap_or_default();
        if let Some(task_id) = rows
            .first()
            .and_then(|row| row.get("task_id"))
            .and_then(Value::as_str)
            .filter(|value| !value.is_empty())
        {
            return task_id.to_string();
        }
    }
    if fallback.is_empty() {
        thread_id.to_string()
    } else {
        fallback.to_string()
    }
}

/// Live (unarchived) threads of an agent, newest first, with their
/// canonical public `taskId`s. Threads known only to `projection_threads`
/// (created by `rotate_thread`) count as live. The registry join and the
/// task-id mapping ride one query, so listing many threads costs a single
/// query instead of one probe plus one read per thread.
async fn live_threads(
    ctx: &Ctx,
    agent_id: &str,
    has_registry: Option<bool>,
) -> Result<Vec<(String, String)>, RpcError> {
    let has_registry = match has_registry {
        Some(flag) => flag,
        None => has_table(
            &existing_tables(ctx, &["projection_agent_threads"]).await,
            "projection_agent_threads",
        ),
    };
    let query = if has_registry {
        format!(
            "SELECT t.thread_id AS thread_id, \
             COALESCE(at.legacy_task_id, t.thread_id) AS task_id \
             FROM projection_threads t \
             LEFT JOIN projection_agent_threads at ON at.thread_id = t.thread_id \
             WHERE t.agent_id = {} AND (at.thread_id IS NULL OR at.archived_at IS NULL) \
             ORDER BY t.updated_at DESC, t.thread_id ASC LIMIT 1000;",
            sql_lit(agent_id)
        )
    } else {
        format!(
            "SELECT thread_id AS thread_id, thread_id AS task_id \
             FROM projection_threads WHERE agent_id = {} \
             ORDER BY updated_at DESC, thread_id ASC LIMIT 1000;",
            sql_lit(agent_id)
        )
    };
    let rows = sqlite_json_rows(ctx, &query).await?;
    Ok(rows
        .iter()
        .filter_map(|row| {
            let thread_id = row.get("thread_id").and_then(Value::as_str)?;
            if thread_id.is_empty() {
                return None;
            }
            let task_id = row
                .get("task_id")
                .and_then(Value::as_str)
                .filter(|value| !value.is_empty())
                .map(str::to_string)
                .unwrap_or_else(|| thread_id.to_string());
            Some((thread_id.to_string(), task_id))
        })
        .collect())
}

/// `POST /v1/agent-threads/rename` `{agentId, taskId, title}` -> `{}`.
pub async fn rename_thread(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let lock = agent_thread_lock(ctx, &agent_id);
    let _guard = lock.lock().await;
    let task_id = body_id(body, "taskId")?;
    let title = thread_title(body)?;
    // Table flags are resolved once for the whole operation.
    let existing = existing_tables(ctx, &["projection_agent_threads"]).await;
    let has_registry = has_table(&existing, "projection_agent_threads");
    let thread_id = resolve_task_thread(ctx, &agent_id, &task_id, Some(has_registry)).await?;
    let now = now_rfc3339_millis();
    // The Bun host keeps the canonical title in `projection_agent_threads`;
    // mirror the rename there when the registry row exists.
    let registry = if has_registry {
        format!(
            "UPDATE projection_agent_threads \
             SET title = {title}, title_source = 'user', updated_at = {now} \
             WHERE thread_id = {thread};\n",
            title = sql_lit(&title),
            now = sql_lit(&now),
            thread = sql_lit(&thread_id),
        )
    } else {
        String::new()
    };
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_threads SET title = {title}, updated_at = {now} \
         WHERE thread_id = {thread} AND agent_id = {agent};\n\
         {registry}\
         COMMIT;\n",
        title = sql_lit(&title),
        now = sql_lit(&now),
        thread = sql_lit(&thread_id),
        agent = sql_lit(&agent_id),
        registry = registry,
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: thread rename failed");
        return Err(RpcError::host_error("cannot rename the thread"));
    }
    Ok(json!({}))
}

/// Points `projection_agents.thread_id` (and the JSON copy) at another
/// thread of the same agent.
pub async fn repoint_agent_thread(
    ctx: &Ctx,
    agent_id: &str,
    thread_id: &str,
) -> Result<(), RpcError> {
    let lock = agent_thread_lock(ctx, agent_id);
    let _guard = lock.lock().await;
    repoint_agent_thread_locked(ctx, agent_id, thread_id).await
}

/// `repoint_agent_thread` for a caller already holding
/// `agent_thread_lock` (`delete_thread`).
async fn repoint_agent_thread_locked(
    ctx: &Ctx,
    agent_id: &str,
    thread_id: &str,
) -> Result<(), RpcError> {
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agents SET thread_id = {thread}, updated_at = {now}, \
           agent_json = json_set(agent_json, '$.threadId', {thread}, '$.updatedAt', {now}) \
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        thread = sql_lit(thread_id),
        now = sql_lit(&now),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: thread repoint failed");
        return Err(RpcError::host_error("cannot switch the agent thread"));
    }
    Ok(())
}

/// Child tables that hang off `projection_threads`; the host reads them
/// and the agent or the app writes them. Nothing cascades from the parent
/// because the persistent connection runs without `PRAGMA foreign_keys`,
/// so every delete below has to be explicit or the rows outlive their
/// thread. `projection_thread_read_baselines` is the name in the released
/// schemas; the older `projection_read_baselines` spelling is probed too
/// and simply skipped when absent.
const AGENT_WRITTEN_THREAD_TABLES: [&str; 8] = [
    "projection_turns",
    "projection_thread_activities",
    "projection_thread_read_baselines",
    "projection_provider_sessions",
    "projection_read_baselines",
    "projection_thread_summaries",
    "projection_deleted_thread_messages",
    "thread_event_compaction",
];

/// Agent-scoped tables that do not hang off a thread. They are deleted in
/// the same transaction as the agent row: the persistent connection does
/// not enable `PRAGMA foreign_keys`, so the schema's `ON DELETE CASCADE`
/// never runs and an agent delete would otherwise leave active routines
/// (which the scheduler keeps firing), memories, waits and queued
/// deliveries behind. The names include both the released `agent_waits` /
/// `routine_flow_*` spellings and the `projection_` spellings this host
/// creates lazily, so a database written by either host is cleaned.
const AGENT_SCOPED_TABLES: [&str; 21] = [
    "projection_routine_triggers",
    "projection_routine_webhooks",
    "routine_result_destinations",
    "projection_webhook_receipts",
    "routine_result_deliveries",
    "projection_routine_runs",
    "projection_agent_routines",
    "projection_routine_once",
    "routine_flow_links",
    "routine_flow_positions",
    "routine_flow_steps",
    "projection_routine_flow_links",
    "projection_routine_flow_positions",
    "agent_waits",
    "projection_agent_waits",
    "projection_reactions",
    "projection_queue_deliveries",
    "projection_queue_finished_edits",
    "projection_queue_state",
    "projection_agent_memories",
    "agent_memory_selections",
];

/// `POST /v1/agent-threads/delete` `{agentId, taskId}` -> `{}`. Deletes the
/// thread row, its messages, pins and read state, plus the agent-written
/// child rows ([`AGENT_WRITTEN_THREAD_TABLES`]). Deleting the agent's
/// current thread never leaves the agent thread-less: the last live thread
/// is rotated first, otherwise the agent is repointed at the newest
/// remaining live thread.
pub async fn delete_thread(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    // Whole check-then-act sequence (current-thread check, rotate/
    // repoint, deletes) under the per-agent lock: a concurrent
    // delete/rename/repoint for this agent cannot interleave.
    let lock = agent_thread_lock(ctx, &agent_id);
    let _guard = lock.lock().await;
    let task_id = body_id(body, "taskId")?;
    // Destructive path: a failed probe must abort, not silently skip the
    // child deletes (that is how orphan rows happen).
    let mut probe = vec!["projection_agent_threads", "projection_attachments"];
    probe.extend(AGENT_WRITTEN_THREAD_TABLES);
    let existing = existing_tables_checked(ctx, &probe).await?;
    let has_registry = has_table(&existing, "projection_agent_threads");
    let thread_id = resolve_task_thread(ctx, &agent_id, &task_id, Some(has_registry)).await?;
    let current = require_agent(ctx, &agent_id).await?;
    if current.as_deref() == Some(thread_id.as_str()) {
        let live = live_threads(ctx, &agent_id, Some(has_registry)).await?;
        if live.len() <= 1 {
            crate::rpc_shared::rotate_thread_locked(ctx, &agent_id).await?;
        } else if let Some((other, _)) = live.iter().find(|(id, _)| *id != thread_id) {
            repoint_agent_thread_locked(ctx, &agent_id, other).await?;
        }
    }
    // Attachment rows first, best-effort (an older DB may not have the
    // table and that must not block deleting the thread itself). The flag
    // was resolved with the others above; a failed delete stays ignored.
    if has_table(&existing, "projection_attachments") {
        let _ = sqlite_exec(
            ctx,
            &format!(
                "DELETE FROM projection_attachments \
                 WHERE owner_kind = 'thread-message' AND owner_id IN \
                   (SELECT message_id FROM projection_thread_messages WHERE thread_id = {});",
                sql_lit(&thread_id)
            ),
        )
        .await;
    }
    let registry = if has_registry {
        format!(
            "DELETE FROM projection_agent_threads WHERE thread_id = {};\n",
            sql_lit(&thread_id)
        )
    } else {
        String::new()
    };
    let mut children = String::new();
    for table in AGENT_WRITTEN_THREAD_TABLES {
        if has_table(&existing, table) {
            children.push_str(&format!(
                "DELETE FROM {table} WHERE thread_id = {thread};\n",
                thread = sql_lit(&thread_id)
            ));
        }
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM projection_pinned_thread_messages WHERE thread_id = {thread};\n\
         DELETE FROM projection_thread_reads WHERE thread_id = {thread};\n\
         DELETE FROM projection_thread_messages WHERE thread_id = {thread};\n\
         {children}\
         {registry}\
         DELETE FROM projection_threads WHERE thread_id = {thread} AND agent_id = {agent};\n\
         COMMIT;\n",
        thread = sql_lit(&thread_id),
        agent = sql_lit(&agent_id),
        children = children,
        registry = registry,
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: thread delete failed");
        return Err(RpcError::host_error("cannot delete the thread"));
    }
    Ok(json!({}))
}

pub async fn latest_message_id(ctx: &Ctx, thread_id: &str) -> Option<String> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT message_id FROM projection_thread_messages WHERE thread_id = {} \
             ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT 1;",
            sql_lit(thread_id)
        ),
    )
    .await
    .ok()?;
    rows.first()
        .and_then(|row| row.get("message_id"))
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(str::to_string)
}

/// Tuple-literal fragment comparing the stored cursor against the
/// requested boundary inside the mark-read UPSERT. Both sides are derived
/// from `projection_thread_messages` rows with the shared `PAGE_ORDER_KEY`
/// (group_start, group_first, group_id, turn_rank, created_at, ordinal,
/// message_id — the same order the old in-memory `order_key_of` compared),
/// evaluated atomically in SQL while the write transaction is held.
fn mark_read_key_sql(thread_id: &str, message_id_column: &str) -> String {
    format!(
        "(SELECT {PAGE_ORDER_KEY} FROM projection_thread_messages \
         WHERE thread_id = {tid} AND message_id = {column})",
        tid = sql_lit(thread_id),
        column = message_id_column,
    )
}

/// Read state of many threads in ONE query on the persistent connection: `{taskId,
/// unreadCount, firstUnreadMessageId, throughMessageId}` per thread, in
/// the order the `(thread_id, task_id)` pairs were given (the
/// `live_threads` order for the list route). This is the P0.2 batch for
/// `list_thread_reads`: the old loop called `thread_read_state` once per
/// thread and each call ran up to three queries (stored
/// cursor, cursor row, aggregate), so a 1000-thread sidebar burst
/// ran thousands. The whole computation now rides one query:
///
/// * the wanted threads arrive as a `VALUES` list (input order kept in
///   `ord`);
/// * the stored cursor is the newest `projection_thread_reads` row per
///   thread — the same "latest row wins" read, with its identifier
///   filter (`[A-Za-z0-9:_-]{1,128}`, the `is_identifier` shape)
///   applied in SQL, so a stored value outside it reads as no cursor;
/// * a cursor whose message is gone from the projections resets to the
///   thread's latest message, and no cursor means every visible agent
///   message is unread — the same two rules the single-thread path
///   applied;
/// * unread is the shared `READ_VISIBLE_FILTER` strictly after the
///   cursor in `PAGE_ORDER_KEY` order, counted and first-id'd by the
///   same two scalar subselects the single-thread path used.
///
/// A missing core projection table fails the whole query (host error),
/// the same as the sibling `unread-from` route: a DB without those
/// tables cannot answer reads at all, and a silent zero state would
/// hide it.
pub async fn batch_thread_read_states(
    ctx: &Ctx,
    threads: &[(String, String)],
) -> Result<Vec<Value>, RpcError> {
    if threads.is_empty() {
        return Ok(Vec::new());
    }
    let wanted = threads
        .iter()
        .enumerate()
        .map(|(ord, (thread_id, task_id))| {
            format!("({}, {}, {})", sql_lit(task_id), sql_lit(thread_id), ord)
        })
        .collect::<Vec<_>>()
        .join(", ");
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "WITH wanted(task_id, thread_id, ord) AS (VALUES {wanted}), \
             stored AS ( \
               SELECT w.task_id AS task_id, w.thread_id AS thread_id, w.ord AS ord, \
                 (SELECT r.through_message_id FROM projection_thread_reads r \
                  WHERE r.thread_id = w.thread_id ORDER BY r.updated_at DESC LIMIT 1) AS stored \
               FROM wanted w \
             ), \
             effective AS ( \
               SELECT s.task_id AS task_id, s.thread_id AS thread_id, s.ord AS ord, \
                 CASE \
                   WHEN s.stored IS NULL THEN NULL \
                   WHEN length(s.stored) NOT BETWEEN 1 AND 128 \
                     OR s.stored GLOB '*[^A-Za-z0-9:_-]*' THEN NULL \
                   WHEN EXISTS (SELECT 1 FROM projection_thread_messages m \
                                WHERE m.thread_id = s.thread_id AND m.message_id = s.stored) \
                     THEN s.stored \
                   ELSE (SELECT m.message_id FROM projection_thread_messages m \
                         WHERE m.thread_id = s.thread_id \
                         ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT 1) \
                 END AS through_message_id \
               FROM stored s \
             ) \
             SELECT e.task_id AS task_id, e.through_message_id AS through_message_id, \
               (SELECT COUNT(*) FROM projection_thread_messages m \
                WHERE m.thread_id = e.thread_id AND {READ_VISIBLE_FILTER} \
                  AND (e.through_message_id IS NULL \
                    OR ({PAGE_ORDER_KEY}) > (SELECT {PAGE_ORDER_KEY} FROM projection_thread_messages \
                                             WHERE thread_id = e.thread_id \
                                               AND message_id = e.through_message_id))) \
                 AS unread_count, \
               (SELECT m.message_id FROM projection_thread_messages m \
                WHERE m.thread_id = e.thread_id AND {READ_VISIBLE_FILTER} \
                  AND (e.through_message_id IS NULL \
                    OR ({PAGE_ORDER_KEY}) > (SELECT {PAGE_ORDER_KEY} FROM projection_thread_messages \
                                             WHERE thread_id = e.thread_id \
                                               AND message_id = e.through_message_id)) \
                ORDER BY {PAGE_ORDER_KEY} ASC LIMIT 1) AS first_unread \
             FROM effective e \
             ORDER BY e.ord ASC;"
        ),
    )
    .await?;
    Ok(rows
        .iter()
        .map(|row| {
            json!({
                "taskId": row.get("task_id").and_then(Value::as_str).unwrap_or(""),
                "unreadCount": row.get("unread_count").and_then(Value::as_i64).unwrap_or(0),
                "firstUnreadMessageId": row.get("first_unread").cloned().unwrap_or(Value::Null),
                "throughMessageId": row.get("through_message_id").cloned().unwrap_or(Value::Null),
            })
        })
        .collect())
}

/// Read state of one thread: `{taskId, unreadCount, firstUnreadMessageId,
/// throughMessageId}`. Unread means visible non-user messages after the
/// stored cursor (thought rows and commentary excluded, mirroring the Bun
/// unread filter); a cursor pointing at a gone message resets to the
/// latest message, and no cursor means everything is unread. Rides
/// [`batch_thread_read_states`] so the single-thread callers
/// (`mark_thread_read`) pay one query instead of three; a
/// database failure reads as the zero state, the same answer the old
/// per-thread probes gave.
async fn thread_read_state(ctx: &Ctx, task_id: &str, thread_id: &str) -> Value {
    let zero = json!({
        "taskId": task_id,
        "unreadCount": 0,
        "firstUnreadMessageId": Value::Null,
        "throughMessageId": Value::Null,
    });
    match batch_thread_read_states(ctx, &[(thread_id.to_string(), task_id.to_string())]).await {
        Ok(mut states) => states.pop().unwrap_or_else(|| zero.clone()),
        Err(_) => zero,
    }
}

/// Read state of one thread as the `ConversationReadState` wire record
/// (`{unreadCount, firstUnreadMessageId, throughMessageId}`): the same
/// count `thread_read_state` computes, without its per-thread `taskId`
/// key. Used by the agent-conversation read/unread routes, which answer
/// the state of the agent's current thread (the Bun `markConversationRead`
/// / `markConversationUnread` result).
pub async fn conversation_read_state(ctx: &Ctx, thread_id: &str) -> Value {
    let task_id = canonical_task_id(ctx, thread_id, thread_id, None).await;
    let mut state = thread_read_state(ctx, &task_id, thread_id).await;
    if let Some(map) = state.as_object_mut() {
        map.remove("taskId");
    }
    state
}

/// `POST /v1/agent-threads/reads` `{agentId}` -> `{reads: [...]}`.
pub async fn list_thread_reads(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    require_agent(ctx, &agent_id).await?;
    // One query for the live threads, one for every read state: the old
    // loop paid up to three queries per thread (P0.2).
    let threads = live_threads(ctx, &agent_id, None).await?;
    let reads = batch_thread_read_states(ctx, &threads).await?;
    Ok(json!({"reads": reads}))
}

/// `POST /v1/agent-threads/unread` `{}` -> `{agents: [{agentId, reads}]}`
/// (`agent-thread-unread-v1`): the same per-thread state as
/// [`list_thread_reads`], batched for every projected agent. An agent with
/// no live thread has no badge to show and is omitted; the registry cap
/// matches the codec's 1000-entry agent list, and each agent reuses the two
/// batched queries instead of one request per agent.
pub async fn list_agents_unread(ctx: &Ctx) -> Result<Value, RpcError> {
    let agents = load_agents(ctx).await?;
    let mut out = Vec::new();
    for row in agents.iter().take(1000) {
        let threads = live_threads(ctx, &row.id, None).await?;
        if threads.is_empty() {
            continue;
        }
        let reads = batch_thread_read_states(ctx, &threads).await?;
        out.push(json!({"agentId": row.id, "reads": reads}));
    }
    Ok(json!({"agents": out}))
}

/// Member id for the reads row: the thread's existing reads member, else
/// the latest user message's `senderMember.id`, else `local` (the same
/// single-user resolution as `mark_conversation_read`).
async fn member_for_thread(ctx: &Ctx, thread_id: &str) -> String {
    let tid = sql_lit(thread_id);
    let query = format!(
        "SELECT COALESCE( \
           (SELECT member_id FROM projection_thread_reads WHERE thread_id = {tid} LIMIT 1), \
           (SELECT json_extract(message_json, '$.senderMember.id') \
            FROM projection_thread_messages \
            WHERE thread_id = {tid} AND json_extract(message_json, '$.senderMember.id') IS NOT NULL \
            ORDER BY ordinal DESC LIMIT 1), \
           'local') AS member;"
    );
    sqlite_json_rows(ctx, &query)
        .await
        .unwrap_or_default()
        .first()
        .and_then(|row| row.get("member"))
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
        .unwrap_or_else(|| "local".to_string())
}

/// Changes reported by a write script whose tail query is
/// `SELECT changes() AS changed;` (the row count of the statement just
/// before it). The cursor advance is one UPSERT guarded in SQL — when the
/// guard declines (unknown boundary, or no forward move) the insert
/// affects zero rows and this reads 0.
fn script_changed(changed: Option<&Value>) -> bool {
    changed
        .and_then(Value::as_i64)
        .is_some_and(|count| count > 0)
}

/// `POST /v1/agent-threads/read` `{agentId, taskId, throughMessageId}` ->
/// the resulting read state. The cursor never moves backwards, and an
/// unknown boundary message leaves the state unchanged (Bun
/// `markReadForThread` semantics). The monotonic comparison runs inside
/// the write transaction (single UPSERT under `BEGIN IMMEDIATE`): the
/// insert is suppressed when the boundary message does not exist or its
/// order key is not strictly after the stored cursor's, so concurrent
/// calls cannot rewind it. `changes()` afterwards reports whether the
/// cursor actually moved, and only then is the change announced.
pub async fn mark_thread_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let through_id = body_id(body, "throughMessageId")?;
    // Table flag and canonical id are resolved once per operation.
    let existing = existing_tables(ctx, &["projection_agent_threads"]).await;
    let has_registry = has_table(&existing, "projection_agent_threads");
    let thread_id = resolve_task_thread(ctx, &agent_id, &task_id, Some(has_registry)).await?;
    let canonical = canonical_task_id(ctx, &thread_id, &task_id, Some(has_registry)).await;
    if fetch_message_row(ctx, &thread_id, &through_id)
        .await?
        .is_none()
    {
        return Ok(thread_read_state(ctx, &canonical, &thread_id).await);
    }
    let member = member_for_thread(ctx, &thread_id).await;
    let tid = sql_lit(&thread_id);
    let requested_key = mark_read_key_sql(&thread_id, &sql_lit(&through_id));
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_thread_reads (thread_id, member_id, through_message_id, updated_at) \
         SELECT {tid}, {member}, {through}, {now} \
         WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = {tid}) \
         AND EXISTS (SELECT 1 FROM projection_thread_messages \
                      WHERE thread_id = {tid} AND message_id = {through}) \
         AND NOT EXISTS ( \
               SELECT 1 FROM projection_thread_reads r \
               JOIN projection_thread_messages cur \
                 ON cur.thread_id = r.thread_id AND cur.message_id = r.through_message_id \
               WHERE r.thread_id = {tid} AND r.member_id = {member} \
                 AND {requested} <= (SELECT {PAGE_ORDER_KEY} FROM projection_thread_messages cur2 \
                      WHERE cur2.thread_id = r.thread_id \
                        AND cur2.message_id = r.through_message_id)) \
         ON CONFLICT(thread_id, member_id) DO UPDATE SET \
           through_message_id = excluded.through_message_id, updated_at = excluded.updated_at \
           WHERE projection_thread_reads.through_message_id IS NOT excluded.through_message_id;\n\
         COMMIT;\n",
        tid = tid,
        member = sql_lit(&member),
        through = sql_lit(&through_id),
        now = sql_lit(&now_rfc3339_millis()),
        requested = requested_key,
    );
    // The tail query runs on the same locked connection right after the
    // commit, so `changes()` still reports this script's UPSERT (it only
    // resets on the next modifying statement on the connection).
    let changed = match sqlite_exec_with_tail(ctx, &script, "SELECT changes() AS changed;").await {
        Ok(changed) => changed,
        Err(_) => {
            eprintln!("rpc: thread read write failed");
            return Err(RpcError::host_error("cannot mark the thread read"));
        }
    };
    if script_changed(changed.as_ref()) {
        notify_agent(ctx, "agent-thread-reads-changed", &agent_id).await;
    }
    Ok(thread_read_state(ctx, &canonical, &thread_id).await)
}

/// Page limit codec: an integer in `0..=100` (absent means the Bun route
/// default of 50).
fn thread_page_limit(body: &Value) -> Result<usize, RpcError> {
    match body.get("limit") {
        None => Ok(50),
        Some(Value::Number(number)) if number.is_u64() => {
            let limit = number.as_u64().unwrap_or(0);
            if limit > 100 {
                return Err(invalid_request("limit is invalid"));
            }
            Ok(limit as usize)
        }
        Some(Value::Number(number)) if number.is_i64() => {
            let limit = number.as_i64().unwrap_or(-1);
            if !(0..=100).contains(&limit) {
                return Err(invalid_request("limit is invalid"));
            }
            Ok(limit as usize)
        }
        _ => Err(invalid_request("limit is invalid")),
    }
}

/// `POST /v1/agent-threads/read-older`
/// `{agentId, taskId, beforeMessageId, limit}` ->
/// `{conversation, hasOlder}`, mirroring the Bun `readTaskPage` shape
/// (empty page with revision 0 for limit 0 / unknown cursor).
pub async fn read_older(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let before_id = body_id(body, "beforeMessageId")?;
    let limit = thread_page_limit(body)?;
    let thread_id = resolve_task_thread(ctx, &agent_id, &task_id, None).await?;
    let empty_page = |has_older: bool| {
        json!({
            "conversation": {
                "botId": agent_id,
                "threadId": thread_id,
                "activeTurnId": Value::Null,
                "revision": 0,
                "messages": [],
            },
            "hasOlder": has_older,
        })
    };
    let tid = sql_lit(&thread_id);
    if limit == 0 {
        let has_older = match fetch_message_row(ctx, &thread_id, &before_id).await? {
            Some(row) => {
                let key = row_key_tuple(&row);
                sqlite_json_rows(
                    ctx,
                    &format!(
                        "SELECT COUNT(*) AS n FROM projection_thread_messages \
                         WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                         AND ({PAGE_ORDER_KEY}) < ({key});"
                    ),
                )
                .await
                .unwrap_or_default()
                .first()
                .and_then(|row| row.get("n"))
                .and_then(Value::as_i64)
                .unwrap_or(0)
                    > 0
            }
            None => false,
        };
        return Ok(empty_page(has_older));
    }
    let Some(cursor_row) = fetch_message_row(ctx, &thread_id, &before_id).await? else {
        return Ok(empty_page(false));
    };
    let key = row_key_tuple(&cursor_row);
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
             WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
             AND ({PAGE_ORDER_KEY}) < ({key}) \
             ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
            limit + 1
        ),
    )
    .await?;
    let chrono_rows: Vec<Value> = rows.into_iter().take(limit).rev().collect();
    let mut projected: Vec<(Value, Value)> = Vec::new();
    for row in &chrono_rows {
        if let Some((message, _)) = project_message_row(row) {
            projected.push((row.clone(), message));
        }
    }
    // Same frame-size guard as `load_conversation_page`: drop the oldest
    // messages while the page text exceeds ~1.2 M chars.
    let mut total_chars: usize = projected
        .iter()
        .map(|(_, m)| {
            m.get("text")
                .and_then(Value::as_str)
                .map(|t| t.chars().count())
                .unwrap_or(0)
        })
        .sum();
    while projected.len() > 1 && total_chars > 1_200_000 {
        let (_, dropped) = projected.remove(0);
        total_chars = total_chars.saturating_sub(
            dropped
                .get("text")
                .and_then(Value::as_str)
                .map(|t| t.chars().count())
                .unwrap_or(0),
        );
    }
    let mut has_older = false;
    if let Some(anchor_raw) = projected
        .first()
        .map(|(raw, _)| raw)
        .or_else(|| chrono_rows.first())
    {
        let anchor_key = row_key_tuple(anchor_raw);
        if let Ok(rows) = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT 1 AS one FROM projection_thread_messages \
                 WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                 AND ({PAGE_ORDER_KEY}) < ({anchor_key}) LIMIT 1;"
            ),
        )
        .await
        {
            has_older = !rows.is_empty();
        }
    }
    let meta = load_thread_meta(ctx, &agent_id, &thread_id).await;
    let messages: Vec<Value> = projected.into_iter().map(|(_, m)| m).collect();
    Ok(json!({
        "conversation": {
            "botId": agent_id,
            "threadId": thread_id,
            "activeTurnId": meta.active_turn_id,
            "revision": meta.revision,
            "messages": messages,
        },
        "hasOlder": has_older,
    }))
}

// NOTE: HTTP-surface tests moved to openbot-rpc (src/core_http_tests.rs)
// in the crate split: openbot-core cannot dev-depend on openbot-rpc
// (dev-dep cycle duplicates the core types under test).

/// Deletes one agent and every child row of its threads in a single
/// transaction, following the `delete_thread` pattern for each thread of
/// the agent: attachments (`owner_kind = 'thread-message'`) first (they
/// link through `projection_thread_messages`), then pins, reads, messages,
/// the `projection_agent_threads` registry rows and the agent-written child
/// tables ([`AGENT_WRITTEN_THREAD_TABLES`]), then the agent-scoped rows
/// ([`AGENT_SCOPED_TABLES`]: routines, memories, waits, queue state), the
/// thread rows and finally the agent row.
///
/// `PRAGMA foreign_keys = ON` cannot do this cleanup: the schema this
/// host writes against (see the `thread_fixture_db` / `agent_fixture_db`
/// fixtures) declares no `REFERENCES`, so the pragma would be a no-op and
/// the deletes below must stay explicit and ordered. Tables an older DB
/// may not have (`projection_attachments`, `projection_agent_threads`)
/// are skipped when absent; the same guard covers the other child
/// tables, whose presence varies across fixtures.
pub async fn delete_agent(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    let lock = agent_thread_lock(ctx, agent_id);
    let _guard = lock.lock().await;
    let agent = sql_lit(agent_id);
    let threads_of_agent =
        format!("(SELECT thread_id FROM projection_threads WHERE agent_id = {agent})");
    // ONE probe for every optional table: the old per-call `table_exists`
    // spawned a process for each name and no longer exists (P0.2).
    let mut probe = vec![
        "projection_attachments",
        "projection_thread_messages",
        "projection_pinned_thread_messages",
        "projection_thread_reads",
        "projection_agent_threads",
    ];
    probe.extend(AGENT_WRITTEN_THREAD_TABLES);
    probe.extend(AGENT_SCOPED_TABLES);
    let existing = existing_tables_checked(ctx, &probe).await?;
    let mut deletes = String::new();
    if has_table(&existing, "projection_attachments")
        && has_table(&existing, "projection_thread_messages")
    {
        deletes.push_str(&format!(
            "DELETE FROM projection_attachments \
             WHERE owner_kind = 'thread-message' AND owner_id IN \
               (SELECT message_id FROM projection_thread_messages \
                WHERE thread_id IN {threads});\n",
            threads = threads_of_agent,
        ));
    }
    for table in [
        "projection_pinned_thread_messages",
        "projection_thread_reads",
        "projection_thread_messages",
    ] {
        if has_table(&existing, table) {
            deletes.push_str(&format!(
                "DELETE FROM {table} WHERE thread_id IN {threads};\n",
                threads = threads_of_agent,
            ));
        }
    }
    if has_table(&existing, "projection_agent_threads") {
        deletes.push_str(&format!(
            "DELETE FROM projection_agent_threads WHERE thread_id IN {threads};\n",
            threads = threads_of_agent,
        ));
    }
    for table in AGENT_WRITTEN_THREAD_TABLES {
        if has_table(&existing, table) {
            deletes.push_str(&format!(
                "DELETE FROM {table} WHERE thread_id IN {threads};\n",
                threads = threads_of_agent,
            ));
        }
    }
    // Agent-scoped children ([`AGENT_SCOPED_TABLES`]). Routine children go
    // first, while the routine ids are still resolvable.
    let routines_of_agent =
        format!("(SELECT routine_id FROM projection_agent_routines WHERE agent_id = {agent})");
    let has_routines = has_table(&existing, "projection_agent_routines");
    let mut scoped_clauses: Vec<(&str, String)> = Vec::new();
    if has_routines {
        scoped_clauses.extend([
            (
                "projection_routine_triggers",
                format!("routine_id IN {routines_of_agent}"),
            ),
            (
                "projection_routine_webhooks",
                format!("routine_id IN {routines_of_agent}"),
            ),
            (
                "routine_result_destinations",
                format!("routine_id IN {routines_of_agent}"),
            ),
            (
                "projection_webhook_receipts",
                format!("owner_kind = 'agent' AND routine_id IN {routines_of_agent}"),
            ),
        ]);
    }
    scoped_clauses.extend([
        ("routine_result_deliveries", format!("agent_id = {agent}")),
        ("projection_routine_runs", format!("agent_id = {agent}")),
        (
            "projection_routine_once",
            format!("owner_kind = 'agent' AND owner_id = {agent}"),
        ),
        (
            "routine_flow_links",
            format!("from_agent_id = {agent} OR to_agent_id = {agent}"),
        ),
        (
            "routine_flow_positions",
            format!("canvas_agent_id = {agent} OR node_key = 'agent:' || {agent}"),
        ),
        ("routine_flow_steps", format!("agent_id = {agent}")),
        (
            "projection_routine_flow_links",
            format!("from_agent_id = {agent} OR to_agent_id = {agent}"),
        ),
        (
            "projection_routine_flow_positions",
            format!("canvas_agent_id = {agent} OR node_key = 'agent:' || {agent}"),
        ),
        ("agent_waits", format!("agent_id = {agent}")),
        ("projection_agent_waits", format!("agent_id = {agent}")),
        ("projection_reactions", format!("agent_id = {agent}")),
        ("projection_queue_deliveries", format!("agent_id = {agent}")),
        (
            "projection_queue_finished_edits",
            format!("agent_id = {agent}"),
        ),
        ("projection_queue_state", format!("agent_id = {agent}")),
        ("projection_agent_routines", format!("agent_id = {agent}")),
    ]);
    for (table, clause) in scoped_clauses {
        if has_table(&existing, table) {
            deletes.push_str(&format!("DELETE FROM {table} WHERE {clause};\n"));
        }
    }
    if has_table(&existing, "projection_agent_memories") {
        // Select by owner before removing the memories. A global orphan
        // sweep would also discard unrelated selections during migration.
        if has_table(&existing, "agent_memory_selections") {
            deletes.push_str(&format!(
                "DELETE FROM agent_memory_selections WHERE memory_id IN \
                 (SELECT memory_id FROM projection_agent_memories WHERE agent_id = {agent});\n"
            ));
        }
        deletes.push_str(&format!(
            "DELETE FROM projection_agent_memories WHERE agent_id = {agent};\n"
        ));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         {deletes}\
         DELETE FROM projection_threads WHERE agent_id = {agent};\n\
         DELETE FROM projection_agents WHERE agent_id = {agent};\n\
         COMMIT;\n",
        deletes = deletes,
        agent = agent,
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: delete agent failed");
        return Err(RpcError::host_error("cannot delete the agent"));
    }
    Ok(())
}

// NOTE: HTTP-surface tests moved to openbot-rpc (src/core_http_tests.rs)
// in the crate split: openbot-core cannot dev-depend on openbot-rpc
// (dev-dep cycle duplicates the core types under test).

#[cfg(test)]
mod tests {
    use super::*;
    use crate::acp::Acp;
    use crate::files::Store;
    use serde_json::Value;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", crate::new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(Store::new(dir)),
        }
    }

    async fn count(ctx: &Ctx, table: &str, filter: &str) -> i64 {
        let rows = crate::sqlite_json_rows(
            ctx,
            &format!("SELECT COUNT(*) AS n FROM {table} WHERE {filter};"),
        )
        .await
        .expect("count rows");
        rows.first()
            .and_then(|row| row.get("n"))
            .and_then(Value::as_i64)
            .unwrap_or(0)
    }

    /// Agent deletion must remove the agent-owned rows that live outside
    /// the thread tables: the released schema's foreign keys are inert
    /// here (foreign keys off), so the explicit transaction is the only
    /// cleanup. A leftover active routine would keep firing in the
    /// scheduler after its agent is gone.
    #[tokio::test]
    async fn deleting_an_agent_removes_agent_scoped_memories_routines_and_queue() {
        let dir = scratch("agent-delete-scoped");
        let ctx = ctx_for(&dir);
        crate::sqlite_exec(
            &ctx,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT);\
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_thread_summaries (summary_id TEXT PRIMARY KEY, thread_id TEXT NOT NULL);\
             CREATE TABLE projection_deleted_thread_messages (thread_id TEXT NOT NULL, message_id TEXT NOT NULL);\
             CREATE TABLE thread_event_compaction (thread_id TEXT PRIMARY KEY);\
             CREATE TABLE projection_agent_memories (memory_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE agent_memory_selections (memory_id TEXT PRIMARY KEY);\
             CREATE TABLE projection_agent_routines (routine_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_routine_triggers (trigger_id TEXT PRIMARY KEY, routine_id TEXT NOT NULL);\
             CREATE TABLE projection_routine_runs (run_id TEXT PRIMARY KEY, routine_id TEXT NOT NULL, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_routine_once (routine_id TEXT PRIMARY KEY, owner_kind TEXT NOT NULL, owner_id TEXT NOT NULL);\
             CREATE TABLE projection_routine_webhooks (routine_id TEXT PRIMARY KEY);\
             CREATE TABLE routine_result_destinations (routine_id TEXT PRIMARY KEY);\
             CREATE TABLE routine_result_deliveries (run_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_webhook_receipts (receipt_id TEXT PRIMARY KEY, owner_kind TEXT NOT NULL, routine_id TEXT NOT NULL);\
             CREATE TABLE routine_flow_links (link_id TEXT PRIMARY KEY, from_agent_id TEXT NOT NULL, to_agent_id TEXT NOT NULL);\
             CREATE TABLE routine_flow_positions (canvas_agent_id TEXT NOT NULL, node_key TEXT NOT NULL);\
             CREATE TABLE routine_flow_steps (step_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_routine_flow_links (link_id TEXT PRIMARY KEY, from_agent_id TEXT NOT NULL, to_agent_id TEXT NOT NULL);\
             CREATE TABLE projection_routine_flow_positions (canvas_agent_id TEXT NOT NULL, node_key TEXT NOT NULL);\
             CREATE TABLE agent_waits (wait_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_agent_waits (wait_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE projection_reactions (agent_id TEXT NOT NULL, message_id TEXT NOT NULL);\
             CREATE TABLE projection_queue_deliveries (agent_id TEXT NOT NULL, delivery_id TEXT NOT NULL);\
             CREATE TABLE projection_queue_finished_edits (agent_id TEXT NOT NULL, delivery_id TEXT NOT NULL);\
             CREATE TABLE projection_queue_state (agent_id TEXT PRIMARY KEY);\
             INSERT INTO projection_agents VALUES ('agent-a','t-a'), ('agent-b','t-b');\
             INSERT INTO projection_threads VALUES ('t-a','agent-a'), ('t-b','agent-b');\
             INSERT INTO projection_agent_threads VALUES ('t-a','agent-a'), ('t-b','agent-b');\
             INSERT INTO projection_thread_summaries VALUES ('summary-a','t-a'), ('summary-b','t-b');\
             INSERT INTO projection_deleted_thread_messages VALUES ('t-a','m-a'), ('t-b','m-b');\
             INSERT INTO thread_event_compaction VALUES ('t-a'), ('t-b');\
             INSERT INTO projection_agent_memories VALUES ('mem-a','agent-a'), ('mem-b','agent-b');\
             INSERT INTO agent_memory_selections VALUES ('mem-a'), ('mem-b'), ('unrelated');\
             INSERT INTO projection_agent_routines VALUES ('routine-a','agent-a'), ('routine-b','agent-b');\
             INSERT INTO projection_routine_triggers VALUES ('trigger-a','routine-a'), ('trigger-b','routine-b');\
             INSERT INTO projection_routine_runs VALUES ('run-a','routine-a','agent-a'), ('run-b','routine-b','agent-b');\
             INSERT INTO projection_routine_once VALUES ('once-a','agent','agent-a'), ('once-b','agent','agent-b');\
             INSERT INTO projection_routine_webhooks VALUES ('routine-a'), ('routine-b');\
             INSERT INTO routine_result_destinations VALUES ('routine-a'), ('routine-b');\
             INSERT INTO routine_result_deliveries VALUES ('run-a','agent-a'), ('run-b','agent-b');\
             INSERT INTO projection_webhook_receipts VALUES ('receipt-a','agent','routine-a'), ('receipt-b','agent','routine-b');\
             INSERT INTO routine_flow_links VALUES ('link-a','agent-a','agent-b'), ('link-b','agent-b','agent-a'), ('link-bb','agent-b','agent-b');\
             INSERT INTO routine_flow_positions VALUES ('agent-a','agent:agent-a'), ('agent-b','agent:agent-b'), ('agent-b','agent:agent-a');\
             INSERT INTO routine_flow_steps VALUES ('step-a','agent-a'), ('step-b','agent-b');\
             INSERT INTO projection_routine_flow_links VALUES ('plink-a','agent-a','agent-b'), ('plink-bb','agent-b','agent-b');\
             INSERT INTO projection_routine_flow_positions VALUES ('agent-a','agent:agent-a'), ('agent-b','agent:agent-b');\
             INSERT INTO agent_waits VALUES ('wait-a','agent-a'), ('wait-b','agent-b');\
             INSERT INTO projection_agent_waits VALUES ('pwait-a','agent-a'), ('pwait-b','agent-b');\
             INSERT INTO projection_reactions VALUES ('agent-a','m-a'), ('agent-b','m-b');\
             INSERT INTO projection_queue_deliveries VALUES ('agent-a','d-a'), ('agent-b','d-b');\
             INSERT INTO projection_queue_finished_edits VALUES ('agent-a','d-a'), ('agent-b','d-b');\
             INSERT INTO projection_queue_state VALUES ('agent-a'), ('agent-b');",
        )
        .await
        .expect("fixture");

        delete_agent(&ctx, "agent-a").await.expect("delete agent");

        for (table, filter) in [
            ("projection_agents", "agent_id = 'agent-a'"),
            ("projection_threads", "agent_id = 'agent-a'"),
            ("projection_agent_threads", "agent_id = 'agent-a'"),
            ("projection_thread_summaries", "thread_id = 't-a'"),
            ("projection_deleted_thread_messages", "thread_id = 't-a'"),
            ("thread_event_compaction", "thread_id = 't-a'"),
            ("projection_agent_memories", "agent_id = 'agent-a'"),
            ("projection_agent_routines", "agent_id = 'agent-a'"),
            ("projection_routine_triggers", "trigger_id = 'trigger-a'"),
            (
                "projection_routine_runs",
                "agent_id = 'agent-a' OR routine_id NOT IN (SELECT routine_id FROM projection_agent_routines)",
            ),
            (
                "projection_routine_once",
                "owner_kind = 'agent' AND owner_id = 'agent-a'",
            ),
            (
                "projection_routine_webhooks",
                "routine_id NOT IN (SELECT routine_id FROM projection_agent_routines)",
            ),
            (
                "routine_result_destinations",
                "routine_id NOT IN (SELECT routine_id FROM projection_agent_routines)",
            ),
            ("routine_result_deliveries", "agent_id = 'agent-a'"),
            ("projection_webhook_receipts", "receipt_id = 'receipt-a'"),
            (
                "routine_flow_links",
                "from_agent_id = 'agent-a' OR to_agent_id = 'agent-a'",
            ),
            (
                "routine_flow_positions",
                "canvas_agent_id = 'agent-a' OR node_key = 'agent:agent-a'",
            ),
            ("routine_flow_steps", "agent_id = 'agent-a'"),
            (
                "projection_routine_flow_links",
                "from_agent_id = 'agent-a' OR to_agent_id = 'agent-a'",
            ),
            (
                "projection_routine_flow_positions",
                "canvas_agent_id = 'agent-a' OR node_key = 'agent:agent-a'",
            ),
            ("agent_waits", "agent_id = 'agent-a'"),
            ("projection_agent_waits", "agent_id = 'agent-a'"),
            ("projection_reactions", "agent_id = 'agent-a'"),
            ("projection_queue_deliveries", "agent_id = 'agent-a'"),
            ("projection_queue_finished_edits", "agent_id = 'agent-a'"),
            ("projection_queue_state", "agent_id = 'agent-a'"),
        ] {
            assert_eq!(count(&ctx, table, filter).await, 0, "{table} kept the row");
        }

        // No unrelated selections are swept up in the delete.
        assert_eq!(
            count(&ctx, "agent_memory_selections", "memory_id = 'unrelated'").await,
            1
        );
        assert_eq!(
            count(&ctx, "agent_memory_selections", "memory_id = 'mem-a'").await,
            0
        );
        for (table, filter) in [
            ("projection_agents", "agent_id = 'agent-b'"),
            ("projection_threads", "agent_id = 'agent-b'"),
            ("projection_agent_threads", "agent_id = 'agent-b'"),
            ("projection_thread_summaries", "thread_id = 't-b'"),
            ("projection_deleted_thread_messages", "thread_id = 't-b'"),
            ("thread_event_compaction", "thread_id = 't-b'"),
            ("projection_agent_memories", "agent_id = 'agent-b'"),
            ("projection_agent_routines", "agent_id = 'agent-b'"),
            ("projection_routine_triggers", "routine_id = 'routine-b'"),
            ("projection_routine_runs", "run_id = 'run-b'"),
            ("projection_routine_once", "routine_id = 'once-b'"),
            ("projection_routine_webhooks", "routine_id = 'routine-b'"),
            ("routine_result_destinations", "routine_id = 'routine-b'"),
            ("routine_result_deliveries", "run_id = 'run-b'"),
            ("projection_webhook_receipts", "receipt_id = 'receipt-b'"),
            ("routine_flow_links", "link_id = 'link-bb'"),
            (
                "routine_flow_positions",
                "canvas_agent_id = 'agent-b' AND node_key = 'agent:agent-b'",
            ),
            ("routine_flow_steps", "agent_id = 'agent-b'"),
            ("projection_routine_flow_links", "link_id = 'plink-bb'"),
            (
                "projection_routine_flow_positions",
                "canvas_agent_id = 'agent-b' AND node_key = 'agent:agent-b'",
            ),
            ("agent_waits", "agent_id = 'agent-b'"),
            ("projection_agent_waits", "agent_id = 'agent-b'"),
            ("projection_reactions", "agent_id = 'agent-b'"),
            ("projection_queue_deliveries", "agent_id = 'agent-b'"),
            ("projection_queue_finished_edits", "agent_id = 'agent-b'"),
            ("projection_queue_state", "agent_id = 'agent-b'"),
            ("agent_memory_selections", "memory_id = 'mem-b'"),
        ] {
            assert_eq!(count(&ctx, table, filter).await, 1, "{table} lost agent B");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
