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
//! This file is declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod threads` in rpc.rs) so it can reuse the dispatch helpers
//! (`sqlite_json_rows`, `sql_lit`, `project_message_row`, ...) without
//! widening their visibility.

use super::*;

/// Reads one required identifier field from a request body (400 when absent
/// or outside the wire identifier pattern).
pub(super) fn body_id(body: &Value, key: &str) -> Result<String, RpcError> {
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

/// Which of `names` exist as tables, resolved in ONE `sqlite3` spawn.
/// Callers compute their flags once per operation through this instead of
/// probing per query (the older DBs may lack the registry table, and that
/// must neither block nor cost a process per call site). Best-effort: any
/// failure reads as "[table] absent", matching the previous behaviour.
pub(super) async fn existing_tables_checked(
    ctx: &Ctx,
    names: &[&str],
) -> Result<Vec<String>, RpcError> {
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
pub(super) async fn existing_tables(ctx: &Ctx, names: &[&str]) -> Vec<String> {
    existing_tables_checked(ctx, names)
        .await
        .unwrap_or_default()
}

/// Whether `name` was reported by [`existing_tables`].
pub(super) fn has_table(existing: &[String], name: &str) -> bool {
    existing.iter().any(|found| found == name)
}

/// 404 when the agent is not listed at all (mirrors `requireListedAgent`).
pub(super) async fn require_agent(ctx: &Ctx, agent_id: &str) -> Result<Option<String>, RpcError> {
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
pub(super) async fn resolve_task_thread(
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
pub(super) async fn canonical_task_id(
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
/// `sqlite3` spawn instead of one probe plus one read per thread.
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
pub(super) async fn rename_thread(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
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
pub(super) async fn repoint_agent_thread(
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

/// Child tables the agent writes and the host only reads. Nothing
/// cascades from `projection_threads` because the `sqlite3` CLI runs
/// without `PRAGMA foreign_keys`, so every delete below has to be explicit
/// or the rows outlive their thread. `projection_thread_read_baselines` is
/// the name in the released schemas; the older `projection_read_baselines`
/// spelling is probed too and simply skipped when absent.
const AGENT_WRITTEN_THREAD_TABLES: [&str; 5] = [
    "projection_turns",
    "projection_thread_activities",
    "projection_thread_read_baselines",
    "projection_provider_sessions",
    "projection_read_baselines",
];

/// `POST /v1/agent-threads/delete` `{agentId, taskId}` -> `{}`. Deletes the
/// thread row, its messages, pins and read state, plus the agent-written
/// child rows ([`AGENT_WRITTEN_THREAD_TABLES`]). Deleting the agent's
/// current thread never leaves the agent thread-less: the last live thread
/// is rotated first, otherwise the agent is repointed at the newest
/// remaining live thread.
pub(super) async fn delete_thread(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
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
            rotate_thread(ctx, &agent_id).await?;
        } else if let Some((other, _)) = live.iter().find(|(id, _)| *id != thread_id) {
            repoint_agent_thread(ctx, &agent_id, other).await?;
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

pub(super) async fn latest_message_id(ctx: &Ctx, thread_id: &str) -> Option<String> {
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

/// Read state of many threads in ONE `sqlite3` spawn: `{taskId,
/// unreadCount, firstUnreadMessageId, throughMessageId}` per thread, in
/// the order the `(thread_id, task_id)` pairs were given (the
/// `live_threads` order for the list route). This is the P0.2 batch for
/// `list_thread_reads`: the old loop called `thread_read_state` once per
/// thread and each call spawned up to three `sqlite3` processes (stored
/// cursor, cursor row, aggregate), so a 1000-thread sidebar burst
/// spawned thousands. The whole computation now rides one query:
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
async fn batch_thread_read_states(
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
/// (`mark_thread_read`) pay one `sqlite3` spawn instead of three; a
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
pub(super) async fn conversation_read_state(ctx: &Ctx, thread_id: &str) -> Value {
    let task_id = canonical_task_id(ctx, thread_id, thread_id, None).await;
    let mut state = thread_read_state(ctx, &task_id, thread_id).await;
    if let Some(map) = state.as_object_mut() {
        map.remove("taskId");
    }
    state
}

/// `POST /v1/agent-threads/reads` `{agentId}` -> `{reads: [...]}`.
pub(super) async fn list_thread_reads(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    require_agent(ctx, &agent_id).await?;
    // One query for the live threads, one for every read state: the old
    // loop paid up to three `sqlite3` spawns per thread (P0.2).
    let threads = live_threads(ctx, &agent_id, None).await?;
    let reads = batch_thread_read_states(ctx, &threads).await?;
    Ok(json!({"reads": reads}))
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

/// Changes reported by a write script whose last statement is
/// `SELECT changes() AS changed;` (the row count of the statement just
/// before it). The cursor advance is one UPSERT guarded in SQL — when the
/// guard declines (unknown boundary, or no forward move) the insert
/// affects zero rows and this reads 0.
fn script_changed(output: &str) -> bool {
    output
        .lines()
        .filter_map(|line| line.trim().parse::<i64>().ok())
        .next_back()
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
pub(super) async fn mark_thread_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
         SELECT changes() AS changed;\n\
         COMMIT;\n",
        tid = tid,
        member = sql_lit(&member),
        through = sql_lit(&through_id),
        now = sql_lit(&now_rfc3339_millis()),
        requested = requested_key,
    );
    let output = match sqlite_exec(ctx, &script).await {
        Ok(output) => output,
        Err(()) => {
            eprintln!("rpc: thread read write failed");
            return Err(RpcError::host_error("cannot mark the thread read"));
        }
    };
    if script_changed(&output) {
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
pub(super) async fn read_older(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::acp::Acp;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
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
            files: Arc::new(crate::files::Store::new(dir)),
        }
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("threads-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn db_query(dir: &Path, sql: &str) -> String {
        let output = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(sql)
            .output()
            .expect("sqlite3 query");
        assert!(output.status.success(), "sqlite3 query failed: {sql}");
        String::from_utf8_lossy(&output.stdout).trim().to_string()
    }

    /// Two threads for agent-1 (`t-1` current, `t-2` older), messages,
    /// pins and a read cursor at `m-1` on `t-1`.
    fn thread_fixture_db(dir: &Path) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
                 title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
                 updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, message_id TEXT NOT NULL, \
                 turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, item_type TEXT, \
                 created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, message_json TEXT NOT NULL, \
                 last_event_sequence INTEGER NOT NULL, group_start TEXT, group_first INTEGER, \
                 group_id TEXT, turn_rank INTEGER, PRIMARY KEY(thread_id, message_id));\
                 CREATE TABLE projection_pinned_thread_messages (thread_id TEXT NOT NULL, \
                 message_id TEXT NOT NULL, pinned_at TEXT NOT NULL, pinned_by_kind TEXT NOT NULL, \
                 pinned_by_id TEXT, pinned_by_name TEXT, PRIMARY KEY(thread_id, message_id));\
                 CREATE TABLE projection_thread_reads (thread_id TEXT NOT NULL, member_id TEXT NOT NULL, \
                 through_message_id TEXT, updated_at TEXT NOT NULL, PRIMARY KEY(thread_id, member_id));\
                 CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
                 legacy_task_id TEXT UNIQUE, origin TEXT NOT NULL, title TEXT NOT NULL, \
                 title_source TEXT NOT NULL, outcome TEXT, error TEXT, created_at TEXT NOT NULL, \
                 updated_at TEXT NOT NULL, archived_at TEXT, last_event_sequence INTEGER NOT NULL, \
                 branch_source_thread_id TEXT, branch_source_message_id TEXT, \
                 branch_through_message_id TEXT, routine_id TEXT);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
                 '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);\
                 INSERT INTO projection_threads VALUES ('t-1','agent-1','Conversa',NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',3);\
                 INSERT INTO projection_threads VALUES ('t-2','agent-1','Antiga',NULL,\
                 '2025-12-01T00:00:00.000Z','2025-12-02T00:00:00.000Z',2);\
                 INSERT INTO projection_thread_messages VALUES \
                 ('t-1','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
                 '{\"id\":\"m-1\",\"text\":\"oi\"}',1,NULL,NULL,NULL,NULL),\
                 ('t-1','m-2',NULL,'assistant','completed','final_answer','2026-01-01T00:01:00.000Z',2,\
                 '{\"id\":\"m-2\",\"text\":\"ola\"}',2,NULL,NULL,NULL,NULL),\
                 ('t-1','m-3',NULL,'assistant','completed','final_answer','2026-01-01T00:02:00.000Z',3,\
                 '{\"id\":\"m-3\",\"text\":\"tudo bem\"}',3,NULL,NULL,NULL,NULL),\
                 ('t-2','x-1',NULL,'user','completed',NULL,'2025-12-01T00:00:00.000Z',1,\
                 '{\"id\":\"x-1\",\"text\":\"antes\"}',1,NULL,NULL,NULL,NULL),\
                 ('t-2','x-2',NULL,'assistant','completed','final_answer','2025-12-01T00:01:00.000Z',2,\
                 '{\"id\":\"x-2\",\"text\":\"resposta\"}',2,NULL,NULL,NULL,NULL);\
                 INSERT INTO projection_pinned_thread_messages VALUES \
                 ('t-1','m-2','2026-01-02T00:00:00.000Z','person',NULL,NULL),\
                 ('t-2','x-2','2025-12-03T00:00:00.000Z','person',NULL,NULL);\
                 INSERT INTO projection_thread_reads VALUES \
                 ('t-1','local','m-1','2026-01-02T00:00:00.000Z');",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "thread fixture");
    }

    #[tokio::test]
    async fn rename_thread_updates_the_title() {
        let dir = scratch("threads-rename");
        thread_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/rename",
            json!({"agentId": "agent-1", "taskId": "t-1", "title": "  Novo nome  "}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT title FROM projection_threads WHERE thread_id = 't-1';"
            ),
            "Novo nome"
        );

        let blank = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/rename",
            json!({"agentId": "agent-1", "taskId": "t-1", "title": "   "}),
        )
        .await;
        assert_eq!(blank["error"]["status"], 400, "{blank}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn unknown_thread_ids_are_refused_with_404() {
        let dir = scratch("threads-404");
        thread_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            (
                "/v1/agent-threads/rename",
                json!({"agentId": "agent-1", "taskId": "nope", "title": "x"}),
            ),
            (
                "/v1/agent-threads/delete",
                json!({"agentId": "agent-1", "taskId": "nope"}),
            ),
            (
                "/v1/agent-threads/read",
                json!({"agentId": "agent-1", "taskId": "nope", "throughMessageId": "m-1"}),
            ),
            (
                "/v1/agent-threads/read-older",
                json!({"agentId": "agent-1", "taskId": "nope", "beforeMessageId": "m-1", "limit": 10}),
            ),
            ("/v1/agent-threads/reads", json!({"agentId": "nope"})),
        ] {
            let frame = rpc_frame(&ctx, "POST", path, body).await;
            assert_eq!(frame["error"]["status"], 404, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn delete_thread_removes_messages_and_pins_and_rotates_the_last_thread() {
        let dir = scratch("threads-delete");
        thread_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Deleting a non-current thread leaves the current one untouched.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/delete",
            json!({"agentId": "agent-1", "taskId": "t-2"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_threads WHERE thread_id = 't-2';"
            ),
            "0"
        );
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-2';"
            ),
            "0"
        );
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_pinned_thread_messages WHERE thread_id = 't-2';"
            ),
            "0"
        );
        assert_eq!(
            db_query(
                &dir,
                "SELECT thread_id FROM projection_agents WHERE agent_id = 'agent-1';"
            ),
            "t-1"
        );

        // Deleting the last live (and current) thread rotates first: the
        // agent ends up pointing at a fresh thread instead of a dangling id.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/delete",
            json!({"agentId": "agent-1", "taskId": "t-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_threads WHERE thread_id = 't-1';"
            ),
            "0"
        );
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-1';"
            ),
            "0"
        );
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_pinned_thread_messages WHERE thread_id = 't-1';"
            ),
            "0"
        );
        let fresh = db_query(
            &dir,
            "SELECT thread_id FROM projection_agents WHERE agent_id = 'agent-1';",
        );
        assert!(
            !fresh.is_empty() && fresh != "t-1",
            "agent rotated to {fresh}"
        );
        assert_eq!(
            db_query(
                &dir,
                &format!("SELECT COUNT(*) FROM projection_threads WHERE thread_id = '{fresh}';")
            ),
            "1"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Adds the four agent-written child tables (`projection_turns`,
    /// `projection_thread_activities`, `projection_thread_read_baselines`,
    /// `projection_provider_sessions`) on top of a fixture, with one row per
    /// entry of `threads`. No `REFERENCES` (like the real projections) and
    /// the CLI runs without `foreign_keys`, so nothing cascades when the
    /// thread row goes: the deletes have to be explicit.
    pub(super) fn agent_written_tables(dir: &Path, threads: &[&str]) {
        let mut sql = String::from(
            "CREATE TABLE projection_provider_sessions (id TEXT PRIMARY KEY, \
             thread_id TEXT NOT NULL, provider TEXT NOT NULL, external_session_id TEXT NOT NULL, \
             model TEXT NOT NULL, effort TEXT NOT NULL, state TEXT NOT NULL, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, resume_cursor TEXT, \
             last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_turns (turn_id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, \
             provider_session_id TEXT, status TEXT NOT NULL, started_at TEXT NOT NULL, \
             completed_at TEXT, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_read_baselines (thread_id TEXT PRIMARY KEY, \
             through_message_id TEXT, initialized_at TEXT NOT NULL);\
             CREATE TABLE projection_thread_activities (activity_id TEXT PRIMARY KEY, \
             thread_id TEXT NOT NULL, turn_id TEXT, activity_type TEXT NOT NULL, \
             payload_json TEXT NOT NULL, created_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL);",
        );
        for (index, thread) in threads.iter().enumerate() {
            sql.push_str(&format!(
                "INSERT INTO projection_provider_sessions VALUES \
                 ('ps-{index}','{thread}','codex','ext-{index}','gpt','low','active',\
                 '2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z',NULL,1);\
                 INSERT INTO projection_turns VALUES \
                 ('turn-{index}','{thread}','ps-{index}','completed',\
                 '2026-01-01T00:00:00.000Z','2026-01-01T00:01:00.000Z',1);\
                 INSERT INTO projection_thread_read_baselines VALUES \
                 ('{thread}','m-1','2026-01-01T00:00:00.000Z');\
                 INSERT INTO projection_thread_activities VALUES \
                 ('act-{index}','{thread}','turn-{index}','tool','{{}}',\
                 '2026-01-01T00:00:00.000Z',1);"
            ));
        }
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(&sql)
            .status()
            .expect("sqlite3");
        assert!(status.success(), "agent-written fixture");
    }

    #[tokio::test]
    async fn delete_thread_removes_the_agent_written_child_rows() {
        let dir = scratch("threads-delete-agent-rows");
        thread_fixture_db(&dir);
        agent_written_tables(&dir, &["t-1", "t-2"]);
        let ctx = ctx_for(&dir);

        // t-2 is not the current thread, so nothing is rotated and t-1 must
        // stay whole: proving the deletes are scoped, not a table wipe.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/delete",
            json!({"agentId": "agent-1", "taskId": "t-2"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");

        for table in [
            "projection_turns",
            "projection_thread_activities",
            "projection_thread_read_baselines",
            "projection_provider_sessions",
        ] {
            assert_eq!(
                db_query(
                    &dir,
                    &format!("SELECT COUNT(*) FROM {table} WHERE thread_id = 't-2';")
                ),
                "0",
                "{table} should be empty for t-2"
            );
            assert_eq!(
                db_query(
                    &dir,
                    &format!("SELECT COUNT(*) FROM {table} WHERE thread_id = 't-1';")
                ),
                "1",
                "{table} should keep the t-1 row"
            );
        }
        // And the rows the old code already handled are still gone.
        for sql in [
            "SELECT COUNT(*) FROM projection_threads WHERE thread_id = 't-2';",
            "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-2';",
            "SELECT COUNT(*) FROM projection_pinned_thread_messages WHERE thread_id = 't-2';",
            "SELECT COUNT(*) FROM projection_agent_threads WHERE thread_id = 't-2';",
        ] {
            assert_eq!(db_query(&dir, sql), "0", "{sql}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn thread_reads_list_and_mark() {
        let dir = scratch("threads-reads");
        thread_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let listed = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/reads",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(listed["result"]["status"], 200, "{listed}");
        let reads = listed["result"]["body"]["reads"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        let t1 = reads
            .iter()
            .find(|read| read["taskId"] == "t-1")
            .expect("t-1 read state");
        assert_eq!(t1["unreadCount"], 2, "{t1}");
        assert_eq!(t1["firstUnreadMessageId"], "m-2");
        assert_eq!(t1["throughMessageId"], "m-1");

        let marked = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/read",
            json!({"agentId": "agent-1", "taskId": "t-1", "throughMessageId": "m-3"}),
        )
        .await;
        assert_eq!(marked["result"]["status"], 200, "{marked}");
        assert_eq!(marked["result"]["body"]["taskId"], "t-1");
        assert_eq!(marked["result"]["body"]["unreadCount"], 0);
        assert_eq!(
            marked["result"]["body"]["firstUnreadMessageId"],
            Value::Null
        );
        assert_eq!(marked["result"]["body"]["throughMessageId"], "m-3");

        // The cursor never moves backwards.
        let backwards = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/read",
            json!({"agentId": "agent-1", "taskId": "t-1", "throughMessageId": "m-1"}),
        )
        .await;
        assert_eq!(backwards["result"]["body"]["throughMessageId"], "m-3");

        // An unknown boundary message leaves the state unchanged.
        let unknown = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/read",
            json!({"agentId": "agent-1", "taskId": "t-1", "throughMessageId": "nope"}),
        )
        .await;
        assert_eq!(unknown["result"]["status"], 200, "{unknown}");
        assert_eq!(unknown["result"]["body"]["throughMessageId"], "m-3");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The list route answers every thread state in one call: a stored
    /// cursor, a thread never read, a cursor whose message is gone
    /// (reset to the latest message), and the visibility filter (thought
    /// rows, commentary and empty text never count).
    #[tokio::test]
    async fn thread_reads_batch_covers_every_thread_state() {
        let dir = scratch("threads-reads-batch");
        thread_fixture_db(&dir);
        db_query(
            &dir,
            "INSERT INTO projection_threads VALUES ('t-3','agent-1','Filtro',NULL,\
             '2025-12-01T00:00:00.000Z','2025-12-01T00:00:00.000Z',6);\
             INSERT INTO projection_threads VALUES ('t-4','agent-1','Sumido',NULL,\
             '2025-11-01T00:00:00.000Z','2025-11-01T00:00:00.000Z',2);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-3','u-1',NULL,'user','completed',NULL,'2025-12-01T00:00:00.000Z',1,\
             '{\"id\":\"u-1\",\"text\":\"oi\"}',1,NULL,NULL,NULL,NULL),\
             ('t-3','a-1',NULL,'assistant','completed','final_answer','2025-12-01T00:01:00.000Z',2,\
             '{\"id\":\"a-1\",\"text\":\"primeira\"}',2,NULL,NULL,NULL,NULL),\
             ('t-3','t3:thought:1',NULL,'assistant','completed',NULL,'2025-12-01T00:02:00.000Z',3,\
             '{\"id\":\"t3:thought:1\",\"text\":\"pensando\"}',3,NULL,NULL,NULL,NULL),\
             ('t-3','c-1',NULL,'assistant','completed','commentary','2025-12-01T00:03:00.000Z',4,\
             '{\"id\":\"c-1\",\"text\":\"comentario\"}',4,NULL,NULL,NULL,NULL),\
             ('t-3','e-1',NULL,'assistant','completed','final_answer','2025-12-01T00:04:00.000Z',5,\
             '{\"id\":\"e-1\",\"text\":\"\"}',5,NULL,NULL,NULL,NULL),\
             ('t-3','a-2',NULL,'assistant','completed','final_answer','2025-12-01T00:05:00.000Z',6,\
             '{\"id\":\"a-2\",\"text\":\"segunda\"}',6,NULL,NULL,NULL,NULL),\
             ('t-4','u-1',NULL,'user','completed',NULL,'2025-11-01T00:00:00.000Z',1,\
             '{\"id\":\"u-1\",\"text\":\"oi\"}',1,NULL,NULL,NULL,NULL),\
             ('t-4','a-1',NULL,'assistant','completed','final_answer','2025-11-01T00:01:00.000Z',2,\
             '{\"id\":\"a-1\",\"text\":\"unica\"}',2,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_thread_reads VALUES \
             ('t-3','local','a-1','2025-12-01T06:00:00.000Z'),\
             ('t-4','local','gone-msg','2025-11-01T06:00:00.000Z');",
        );
        let ctx = ctx_for(&dir);

        let listed = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/reads",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(listed["result"]["status"], 200, "{listed}");
        let reads = listed["result"]["body"]["reads"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        let task_ids: Vec<&str> = reads
            .iter()
            .filter_map(|read| read["taskId"].as_str())
            .collect();
        assert_eq!(task_ids, vec!["t-1", "t-2", "t-3", "t-4"], "{reads:?}");
        let state = |id: &str| {
            reads
                .iter()
                .find(|read| read["taskId"] == id)
                .expect("read state")
        };

        // Stored cursor: the two assistant messages after m-1.
        assert_eq!(state("t-1")["unreadCount"], 2);
        assert_eq!(state("t-1")["firstUnreadMessageId"], "m-2");
        assert_eq!(state("t-1")["throughMessageId"], "m-1");
        // Never read: every visible agent message is unread.
        assert_eq!(state("t-2")["unreadCount"], 1);
        assert_eq!(state("t-2")["firstUnreadMessageId"], "x-2");
        assert_eq!(state("t-2")["throughMessageId"], Value::Null);
        // Thought, commentary and empty text after the cursor never count.
        assert_eq!(state("t-3")["unreadCount"], 1);
        assert_eq!(state("t-3")["firstUnreadMessageId"], "a-2");
        assert_eq!(state("t-3")["throughMessageId"], "a-1");
        // Gone cursor resets to the latest message: nothing unread.
        assert_eq!(state("t-4")["unreadCount"], 0);
        assert_eq!(state("t-4")["firstUnreadMessageId"], Value::Null);
        assert_eq!(state("t-4")["throughMessageId"], "a-1");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn read_older_pages_thread_messages() {
        let dir = scratch("threads-pages");
        thread_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let page = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/read-older",
            json!({"agentId": "agent-1", "taskId": "t-1", "beforeMessageId": "m-3", "limit": 1}),
        )
        .await;
        assert_eq!(page["result"]["status"], 200, "{page}");
        let body = &page["result"]["body"];
        assert_eq!(body["conversation"]["botId"], "agent-1");
        assert_eq!(body["conversation"]["threadId"], "t-1");
        assert_eq!(body["conversation"]["revision"], 3);
        let messages = body["conversation"]["messages"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        assert_eq!(messages.len(), 1, "{body}");
        assert_eq!(messages[0]["id"], "m-2");
        assert_eq!(body["hasOlder"], true);

        let zero = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/read-older",
            json!({"agentId": "agent-1", "taskId": "t-1", "beforeMessageId": "m-2", "limit": 0}),
        )
        .await;
        assert_eq!(
            zero["result"]["body"]["conversation"]["messages"]
                .as_array()
                .unwrap()
                .len(),
            0
        );
        assert_eq!(zero["result"]["body"]["hasOlder"], true);

        let missing = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/read-older",
            json!({"agentId": "agent-1", "taskId": "t-1", "beforeMessageId": "nope", "limit": 10}),
        )
        .await;
        assert_eq!(missing["result"]["body"]["conversation"]["revision"], 0);
        assert_eq!(missing["result"]["body"]["hasOlder"], false);

        let bad_limit = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/read-older",
            json!({"agentId": "agent-1", "taskId": "t-1", "beforeMessageId": "m-3", "limit": 101}),
        )
        .await;
        assert_eq!(bad_limit["error"]["status"], 400, "{bad_limit}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}

/// Deletes one agent and every child row of its threads in a single
/// transaction, following the `delete_thread` pattern for each thread of
/// the agent: attachments (`owner_kind = 'thread-message'`) first (they
/// link through `projection_thread_messages`), then pins, reads, messages,
/// the `projection_agent_threads` registry rows and the agent-written child
/// tables ([`AGENT_WRITTEN_THREAD_TABLES`]), then the thread rows and
/// finally the agent row.
///
/// `PRAGMA foreign_keys = ON` cannot do this cleanup: the schema this
/// host writes against (see the `thread_fixture_db` / `agent_fixture_db`
/// fixtures) declares no `REFERENCES`, so the pragma would be a no-op and
/// the deletes below must stay explicit and ordered. Tables an older DB
/// may not have (`projection_attachments`, `projection_agent_threads`)
/// are skipped when absent; the same guard covers the other child
/// tables, whose presence varies across fixtures.
pub(super) async fn delete_agent(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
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

#[cfg(test)]
mod delete_agent_tests {
    use super::*;
    use crate::acp::Acp;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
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
            files: Arc::new(crate::files::Store::new(dir)),
        }
    }

    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("agent-delete-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn db_query(dir: &Path, sql: &str) -> String {
        let output = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(sql)
            .output()
            .expect("sqlite3 query");
        assert!(output.status.success(), "sqlite3 query failed: {sql}");
        String::from_utf8_lossy(&output.stdout).trim().to_string()
    }

    /// Agents A (`agent-a`/`t-a`) and B (`agent-b`/`t-b`), each with a
    /// message, a read, a pin, an attachment and a registry row. The
    /// schema mirrors `thread_fixture_db` plus `projection_attachments`
    /// (from `tests/remote-e2e.sh`); no `REFERENCES` anywhere, like the
    /// real projections.
    fn two_agent_fixture_db(dir: &Path) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
                 title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
                 updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, message_id TEXT NOT NULL, \
                 turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, item_type TEXT, \
                 created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, message_json TEXT NOT NULL, \
                 last_event_sequence INTEGER NOT NULL, group_start TEXT, group_first INTEGER, \
                 group_id TEXT, turn_rank INTEGER, PRIMARY KEY(thread_id, message_id));\
                 CREATE TABLE projection_pinned_thread_messages (thread_id TEXT NOT NULL, \
                 message_id TEXT NOT NULL, pinned_at TEXT NOT NULL, pinned_by_kind TEXT NOT NULL, \
                 pinned_by_id TEXT, pinned_by_name TEXT, PRIMARY KEY(thread_id, message_id));\
                 CREATE TABLE projection_thread_reads (thread_id TEXT NOT NULL, member_id TEXT NOT NULL, \
                 through_message_id TEXT, updated_at TEXT NOT NULL, PRIMARY KEY(thread_id, member_id));\
                 CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
                 legacy_task_id TEXT UNIQUE, origin TEXT NOT NULL, title TEXT NOT NULL, \
                 title_source TEXT NOT NULL, outcome TEXT, error TEXT, created_at TEXT NOT NULL, \
                 updated_at TEXT NOT NULL, archived_at TEXT, last_event_sequence INTEGER NOT NULL, \
                 branch_source_thread_id TEXT, branch_source_message_id TEXT, \
                 branch_through_message_id TEXT, routine_id TEXT);\
                 CREATE TABLE projection_attachments (attachment_id TEXT, owner_kind TEXT, \
                 owner_id TEXT, name TEXT, path TEXT, metadata_json TEXT, created_at TEXT, \
                 last_event_sequence INTEGER);\
                 INSERT INTO projection_agents VALUES \
                 ('agent-a','t-a','opencode/x','2026-01-03T00:00:00.000Z',0,\
                 '{\"id\":\"agent-a\",\"threadId\":\"t-a\"}',0),\
                 ('agent-b','t-b','opencode/x','2026-01-03T00:00:00.000Z',1,\
                 '{\"id\":\"agent-b\",\"threadId\":\"t-b\"}',0);\
                 INSERT INTO projection_threads VALUES \
                 ('t-a','agent-a','A',NULL,'2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',1),\
                 ('t-b','agent-b','B',NULL,'2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',1);\
                 INSERT INTO projection_thread_messages VALUES \
                 ('t-a','m-a',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
                 '{\"id\":\"m-a\",\"text\":\"de a\"}',1,NULL,NULL,NULL,NULL),\
                 ('t-b','m-b',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
                 '{\"id\":\"m-b\",\"text\":\"de b\"}',1,NULL,NULL,NULL,NULL);\
                 INSERT INTO projection_pinned_thread_messages VALUES \
                 ('t-a','m-a','2026-01-02T00:00:00.000Z','person',NULL,NULL),\
                 ('t-b','m-b','2026-01-02T00:00:00.000Z','person',NULL,NULL);\
                 INSERT INTO projection_thread_reads VALUES \
                 ('t-a','local','m-a','2026-01-02T00:00:00.000Z'),\
                 ('t-b','local','m-b','2026-01-02T00:00:00.000Z');\
                 INSERT INTO projection_agent_threads VALUES \
                 ('t-a','agent-a',NULL,'chat','A','user',NULL,NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,1,NULL,NULL,NULL,NULL),\
                 ('t-b','agent-b',NULL,'chat','B','user',NULL,NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,1,NULL,NULL,NULL,NULL);\
                 INSERT INTO projection_attachments VALUES \
                 ('att-a','thread-message','m-a','a.txt','/tmp/a.txt','{}',\
                 '2026-01-01T00:00:00.000Z',1),\
                 ('att-b','thread-message','m-b','b.txt','/tmp/b.txt','{}',\
                 '2026-01-01T00:00:00.000Z',1);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "two-agent fixture");
    }

    #[tokio::test]
    async fn deleting_an_agent_removes_every_child_row_of_its_threads() {
        let dir = scratch("agent-delete");
        two_agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let deleted = rpc_frame(&ctx, "DELETE", "/v1/agents/agent-a", Value::Null).await;
        assert_eq!(deleted["result"]["status"], 204, "{deleted}");

        // Nothing of agent A remains: no parent rows and no orphaned
        // children in any thread table.
        for sql in [
            "SELECT COUNT(*) FROM projection_agents WHERE agent_id = 'agent-a';",
            "SELECT COUNT(*) FROM projection_threads WHERE agent_id = 'agent-a';",
            "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-a';",
            "SELECT COUNT(*) FROM projection_thread_reads WHERE thread_id = 't-a';",
            "SELECT COUNT(*) FROM projection_pinned_thread_messages WHERE thread_id = 't-a';",
            "SELECT COUNT(*) FROM projection_agent_threads WHERE agent_id = 'agent-a';",
            "SELECT COUNT(*) FROM projection_attachments \
             WHERE owner_kind = 'thread-message' AND owner_id = 'm-a';",
        ] {
            assert_eq!(db_query(&dir, sql), "0", "{sql}");
        }

        // Agent B is untouched in every table.
        for sql in [
            "SELECT COUNT(*) FROM projection_agents WHERE agent_id = 'agent-b';",
            "SELECT COUNT(*) FROM projection_threads WHERE agent_id = 'agent-b';",
            "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-b';",
            "SELECT COUNT(*) FROM projection_thread_reads WHERE thread_id = 't-b';",
            "SELECT COUNT(*) FROM projection_pinned_thread_messages WHERE thread_id = 't-b';",
            "SELECT COUNT(*) FROM projection_agent_threads WHERE agent_id = 'agent-b';",
            "SELECT COUNT(*) FROM projection_attachments \
             WHERE owner_kind = 'thread-message' AND owner_id = 'm-b';",
        ] {
            assert_eq!(db_query(&dir, sql), "1", "{sql}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn deleting_an_agent_removes_the_agent_written_rows_of_every_thread() {
        let dir = scratch("agent-delete-agent-rows");
        two_agent_fixture_db(&dir);
        // A second thread for agent-a, so the per-agent delete has to cover
        // more than the thread the agent currently points at.
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "INSERT INTO projection_threads VALUES ('t-a2','agent-a','A2',NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',1);\
                 INSERT INTO projection_agent_threads VALUES \
                 ('t-a2','agent-a',NULL,'chat','A2','user',NULL,NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,1,\
                 NULL,NULL,NULL,NULL);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "second agent-a thread");
        super::tests::agent_written_tables(&dir, &["t-a", "t-a2", "t-b"]);
        let ctx = ctx_for(&dir);

        let deleted = rpc_frame(&ctx, "DELETE", "/v1/agents/agent-a", Value::Null).await;
        assert_eq!(deleted["result"]["status"], 204, "{deleted}");

        // Both threads of agent A are gone from every agent-written table,
        // and so are the host-written ones plus the parent rows.
        for thread in ["t-a", "t-a2"] {
            for table in [
                "projection_turns",
                "projection_thread_activities",
                "projection_thread_read_baselines",
                "projection_provider_sessions",
            ] {
                assert_eq!(
                    db_query(
                        &dir,
                        &format!("SELECT COUNT(*) FROM {table} WHERE thread_id = '{thread}';")
                    ),
                    "0",
                    "{table} should be empty for {thread}"
                );
            }
            for sql in [
                format!("SELECT COUNT(*) FROM projection_threads WHERE thread_id = '{thread}';"),
                format!(
                    "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = '{thread}';"
                ),
                format!(
                    "SELECT COUNT(*) FROM projection_agent_threads WHERE thread_id = '{thread}';"
                ),
            ] {
                assert_eq!(db_query(&dir, &sql), "0", "{sql}");
            }
        }
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_agents WHERE agent_id = 'agent-a';"
            ),
            "0"
        );

        // Agent B keeps its thread and every child row.
        for table in [
            "projection_turns",
            "projection_thread_activities",
            "projection_thread_read_baselines",
            "projection_provider_sessions",
        ] {
            assert_eq!(
                db_query(
                    &dir,
                    &format!("SELECT COUNT(*) FROM {table} WHERE thread_id = 't-b';")
                ),
                "1",
                "{table} should keep the t-b row"
            );
        }
        for sql in [
            "SELECT COUNT(*) FROM projection_agents WHERE agent_id = 'agent-b';",
            "SELECT COUNT(*) FROM projection_threads WHERE thread_id = 't-b';",
            "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-b';",
        ] {
            assert_eq!(db_query(&dir, sql), "1", "{sql}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
