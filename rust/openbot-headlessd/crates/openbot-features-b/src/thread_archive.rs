//! Archived agent threads (`agent-archived-threads-v1`) and thread
//! branches (`agent-thread-branches-v1`). Wire shapes follow the codecs in
//! `packages/contracts/src/team-protocol/agent-archived-threads-v1.ts` and
//! `agent-thread-branches-v1.ts`: archived items and branch answers are
//! `agent-tasks-v1` `start` task objects (archived ones with
//! `state: "closed"`), branch links are `{taskId, sourceTaskId, sourceTitle,
//! sourceMessageId, throughMessageId}`.
//!
//! Archived state lives in `projection_agent_threads.archived_at`; branch
//! provenance in `branch_source_thread_id` / `branch_source_message_id` /
//! `branch_through_message_id` on the branch's registry row.
//!
//! This file is declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod thread_archive` in rpc.rs) so it can reuse the dispatch helpers
//! (`sqlite_json_rows`, `sql_lit`, `fetch_message_row`, ...) and the shared
//! thread helpers from `mod threads` without widening their visibility.

use openbot_core::threads::{
    body_id, canonical_task_id, existing_tables, has_table, require_agent, resolve_task_thread,
};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `AGENT_ARCHIVED_THREADS_PAGE_LIMIT` in the codec.
const ARCHIVED_PAGE_LIMIT: usize = 50;
/// `AGENT_THREAD_BRANCHES_LIMIT` in the codec.
const BRANCHES_LIMIT: usize = 50;

fn registry_string(row: &Value, key: &str) -> Option<String> {
    row.get(key)
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(str::to_string)
}

fn registry_bounded(row: &Value, key: &str, max: usize) -> Option<String> {
    row.get(key)
        .and_then(Value::as_str)
        .filter(|value| value.chars().count() <= max)
        .map(str::to_string)
}

/// One archived registry row as the `agent-tasks-v1` start-response task
/// object the archived codec re-validates, forced to `state: "closed"`.
fn archived_task_json(agent_id: &str, row: &Value) -> Value {
    let thread_id = registry_string(row, "thread_id").unwrap_or_default();
    let title = truncate_chars(&registry_string(row, "title").unwrap_or_default(), 120);
    let origin = match row.get("origin").and_then(Value::as_str) {
        Some("agent") => "agent",
        _ => "user",
    };
    let outcome = match row.get("outcome").and_then(Value::as_str) {
        Some(value @ ("completed" | "failed" | "interrupted")) => Value::String(value.to_string()),
        _ => Value::Null,
    };
    json!({
        "id": registry_string(row, "legacy_task_id").unwrap_or_else(|| thread_id.clone()),
        "agentId": agent_id,
        "threadId": thread_id,
        "origin": origin,
        "title": if title.is_empty() { "Chat".to_string() } else { title },
        "state": "closed",
        "outcome": outcome,
        "hold": Value::Null,
        "activeTurnId": Value::Null,
        "progress": Value::Null,
        "error": registry_bounded(row, "error", 2_000),
        "queuedMessages": [],
        "createdAt": registry_bounded(row, "created_at", 160).unwrap_or_default(),
        "updatedAt": registry_bounded(row, "updated_at", 160).unwrap_or_default(),
        // The task codec accepts only `closedAt` (max 160 chars); the
        // registry's `archived_at` is the closed timestamp.
        "closedAt": registry_bounded(row, "archived_at", 160),
    })
}

/// `POST /v1/agent-threads/list-archived` `{agentId, before}` ->
/// `{tasks, hasMore}`. Only registry rows with `archived_at` set, newest
/// first by `(updated_at, thread_id)`; the `before` cursor walks that order.
pub async fn list_archived_threads(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    require_agent(ctx, &agent_id).await?;
    let cursor = match body.get("before") {
        Some(Value::Null) | None => None,
        Some(before) => {
            let updated_at = before
                .get("updatedAt")
                .and_then(Value::as_str)
                .filter(|value| !value.is_empty() && value.len() <= 160)
                .ok_or_else(|| invalid_request("before.updatedAt is required"))?
                .to_string();
            let thread_id = before
                .get("threadId")
                .and_then(Value::as_str)
                .filter(|value| is_identifier(value))
                .ok_or_else(|| invalid_request("before.threadId is required"))?
                .to_string();
            Some((updated_at, thread_id))
        }
    };
    // One probe for the optional registry (P0.2 replaced `table_exists`).
    if !has_table(
        &existing_tables(ctx, &["projection_agent_threads"]).await,
        "projection_agent_threads",
    ) {
        return Ok(json!({"tasks": [], "hasMore": false}));
    }
    let cursor_sql = match &cursor {
        Some((updated_at, thread_id)) => format!(
            " AND (at.updated_at < {updated_at} OR (at.updated_at = {updated_at} AND at.thread_id < {thread_id}))",
            updated_at = sql_lit(updated_at),
            thread_id = sql_lit(thread_id),
        ),
        None => String::new(),
    };
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT at.thread_id, at.legacy_task_id, at.origin, at.title, at.outcome, \
             at.error, at.created_at, at.updated_at, at.archived_at \
             FROM projection_agent_threads at \
             WHERE at.agent_id = {} AND at.archived_at IS NOT NULL{cursor_sql} \
             ORDER BY at.updated_at DESC, at.thread_id DESC LIMIT {};",
            sql_lit(&agent_id),
            ARCHIVED_PAGE_LIMIT + 1,
        ),
    )
    .await?;
    let has_more = rows.len() > ARCHIVED_PAGE_LIMIT;
    let tasks: Vec<Value> = rows
        .iter()
        .take(ARCHIVED_PAGE_LIMIT)
        .map(|row| archived_task_json(&agent_id, row))
        .collect();
    Ok(json!({"tasks": tasks, "hasMore": has_more}))
}

/// One branch link from a `projection_agent_threads` row: the public
/// `taskId` of the branch plus its provenance (`sourceTaskId` is the
/// canonical public id of the source thread).
async fn branch_link(ctx: &Ctx, row: &Value) -> Value {
    let thread_id = registry_string(row, "thread_id").unwrap_or_default();
    let source_thread_id = registry_string(row, "branch_source_thread_id");
    let source_task_id = match source_thread_id.as_deref() {
        Some(source) => Some(canonical_task_id(ctx, source, source, None).await),
        None => None,
    };
    let source_title =
        registry_string(row, "source_title").map(|title| truncate_chars(&title, 120));
    json!({
        "taskId": registry_string(row, "legacy_task_id").unwrap_or_else(|| thread_id.clone()),
        "sourceTaskId": source_task_id,
        "sourceTitle": source_title,
        "sourceMessageId": registry_string(row, "branch_source_message_id").unwrap_or_default(),
        "throughMessageId": registry_string(row, "branch_through_message_id").unwrap_or_default(),
    })
}

/// `POST /v1/agent-threads/branches` `{agentId}` -> `{branches: [...]}`
/// (oldest branch first, capped at the codec limit).
pub async fn list_thread_branches(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    require_agent(ctx, &agent_id).await?;
    // One probe for the optional registry (P0.2 replaced `table_exists`).
    if !has_table(
        &existing_tables(ctx, &["projection_agent_threads"]).await,
        "projection_agent_threads",
    ) {
        return Ok(json!({"branches": []}));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT at.thread_id, at.legacy_task_id, at.branch_source_thread_id, \
             at.branch_source_message_id, at.branch_through_message_id, \
             src.title AS source_title \
             FROM projection_agent_threads at \
             LEFT JOIN projection_agent_threads src \
               ON src.thread_id = at.branch_source_thread_id \
             WHERE at.agent_id = {} AND at.branch_source_thread_id IS NOT NULL \
             ORDER BY at.created_at ASC, at.thread_id ASC LIMIT {};",
            sql_lit(&agent_id),
            BRANCHES_LIMIT,
        ),
    )
    .await?;
    let mut branches = Vec::with_capacity(rows.len());
    for row in &rows {
        branches.push(branch_link(ctx, row).await);
    }
    Ok(json!({"branches": branches}))
}

/// Title of the chat copy: the source thread title when usable, else the
/// agent-name fallback `rotate_thread` uses.
fn branch_title(ctx_title: Option<String>, agent: &Value) -> String {
    if let Some(title) = ctx_title {
        let title = title.trim();
        if !title.is_empty() && title.chars().count() <= 120 {
            return title.to_string();
        }
    }
    agent
        .get("name")
        .and_then(Value::as_str)
        .filter(|name| !name.trim().is_empty())
        .map(str::to_string)
        .unwrap_or_else(|| "Chat".to_string())
}

/// `POST /v1/agent-threads/branch` `{agentId, taskId, messageId, requestId}`
/// -> the new task (agent-tasks `start` shape) plus its `branch` link.
///
/// Decision on history: the codec only carries the branch point
/// (`sourceMessageId`/`throughMessageId`), so the branch copies the source
/// thread's messages up to and including `throughMessageId` — the copied
/// prefix is what makes the branch a continuation of the same conversation.
/// `requestId` is the client's idempotency key: replaying the same
/// requestId for the same agent/source returns the already-created branch
/// instead of forking twice.
pub async fn branch_thread(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let request_id = body_id(body, "requestId")?;
    let message_id = body_id(body, "messageId")?;
    // `taskId` is nullable in the codec: null/missing means the agent's
    // current thread.
    let task_id = match body.get("taskId") {
        None | Some(Value::Null) => None,
        Some(Value::String(value)) if is_identifier(value) => Some(value.clone()),
        _ => return Err(invalid_request("taskId is invalid")),
    };
    let source_thread_id = match task_id.as_deref() {
        Some(task) => resolve_task_thread(ctx, &agent_id, task, None).await?,
        None => {
            let current = require_agent(ctx, &agent_id).await?;
            current.ok_or_else(|| RpcError::new("not_found", "agent has no current thread", 404))?
        }
    };
    // The branch point must exist in the source thread (404 otherwise —
    // same convention as the other thread routes).
    let through_row = fetch_message_row(ctx, &source_thread_id, &message_id).await?;
    let Some(through_row) = through_row else {
        return Err(RpcError::new("not_found", "message not found", 404));
    };
    let through_key = row_key_tuple(&through_row);
    let source_task_id = canonical_task_id(ctx, &source_thread_id, &source_thread_id, None).await;

    let has_registry = has_table(
        &existing_tables(ctx, &["projection_agent_threads"]).await,
        "projection_agent_threads",
    );
    let source_title = if has_registry {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT title FROM projection_agent_threads WHERE thread_id = {} LIMIT 1;",
                sql_lit(&source_thread_id)
            ),
        )
        .await
        .unwrap_or_default();
        rows.first().and_then(|row| registry_string(row, "title"))
    } else {
        None
    };
    let title = {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT title FROM projection_threads WHERE thread_id = {} LIMIT 1;",
                sql_lit(&source_thread_id)
            ),
        )
        .await
        .unwrap_or_default();
        let thread_title = rows.first().and_then(|row| registry_string(row, "title"));
        let agent_name = source_title
            .clone()
            .or(thread_title)
            .filter(|title| !title.trim().is_empty());
        match agent_name {
            Some(title) => branch_title(Some(title), &json!({})),
            None => {
                let agents = load_agents(ctx).await.unwrap_or_default();
                let agent = agents
                    .iter()
                    .find(|row| row.id == agent_id)
                    .map(|row| row.bot.clone())
                    .unwrap_or_else(|| json!({}));
                branch_title(None, &agent)
            }
        }
    };

    // Idempotent replay: the same requestId for this agent/source returns
    // the branch created by the first call.
    if has_registry {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT thread_id, legacy_task_id, branch_source_thread_id, \
                 branch_source_message_id, branch_through_message_id \
                 FROM projection_agent_threads \
                 WHERE agent_id = {} AND branch_source_thread_id = {} \
                   AND branch_source_message_id = {} LIMIT 1;",
                sql_lit(&agent_id),
                sql_lit(&source_thread_id),
                sql_lit(&request_id),
            ),
        )
        .await
        .unwrap_or_default();
        if let Some(row) = rows.first() {
            return Ok(existing_branch_answer(ctx, &agent_id, row, &source_task_id).await);
        }
    }

    let new_thread_id = format!("openbot-thread-{}", new_uuid());
    let new_task_id = new_thread_id.clone();
    let now = now_rfc3339_millis();
    let sid = sql_lit(&source_thread_id);
    let nid = sql_lit(&new_thread_id);
    let aid = sql_lit(&agent_id);
    let title_lit = sql_lit(&title);
    let now_lit = sql_lit(&now);
    let registry_sql = if has_registry {
        format!(
            "INSERT INTO projection_agent_threads \
             (thread_id, agent_id, legacy_task_id, origin, title, title_source, \
              outcome, error, created_at, updated_at, archived_at, last_event_sequence, \
              branch_source_thread_id, branch_source_message_id, branch_through_message_id, routine_id) \
             VALUES ({nid}, {aid}, {task}, 'user', {title}, 'user', NULL, NULL, {now}, {now}, \
              NULL, 0, {source}, {request}, {through}, NULL);\n",
            nid = nid,
            aid = aid,
            task = sql_lit(&new_task_id),
            title = title_lit,
            now = now_lit,
            source = sid,
            request = sql_lit(&request_id),
            through = sql_lit(&message_id),
        )
    } else {
        String::new()
    };
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_threads \
           (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence) \
         VALUES ({nid}, {aid}, {title}, NULL, {now}, {now}, \
           (SELECT COUNT(*) FROM projection_thread_messages \
            WHERE thread_id = {sid} AND ({PAGE_ORDER_KEY}) <= ({through_key})));\n\
         {registry}\
         INSERT INTO projection_thread_messages \
           (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, \
            message_json, last_event_sequence, group_start, group_first, group_id, turn_rank) \
         SELECT {nid}, message_id, turn_id, author, status, item_type, created_at, ordinal, \
           message_json, last_event_sequence, group_start, group_first, group_id, turn_rank \
         FROM projection_thread_messages \
         WHERE thread_id = {sid} AND ({PAGE_ORDER_KEY}) <= ({through_key});\n\
         COMMIT;\n",
        nid = nid,
        aid = aid,
        title = title_lit,
        now = now_lit,
        sid = sid,
        through_key = through_key,
        registry = registry_sql,
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: thread branch failed");
        return Err(RpcError::host_error("cannot branch the thread"));
    }

    let answer_row = json!({
        "thread_id": new_thread_id,
        "legacy_task_id": new_task_id,
        "branch_source_thread_id": source_thread_id,
        "branch_source_message_id": request_id,
        "branch_through_message_id": message_id,
        "source_title": if title.is_empty() { Value::Null } else { json!(title) },
    });
    Ok(branch_answer(ctx, &agent_id, &new_thread_id, &source_task_id, &answer_row).await)
}

/// The `start`-shaped task answer for a branch, plus the codec's `branch`
/// link. `state` is `idle` (a live, turn-less thread), matching a freshly
/// started task; queued messages are empty because the branch starts with
/// no pending delivery. The project's shared `ThreadMeta` carries only
/// revision/active turn, so the task timestamps are read from the new
/// thread row here.
async fn branch_answer(
    ctx: &Ctx,
    agent_id: &str,
    new_thread_id: &str,
    source_task_id: &str,
    row: &Value,
) -> Value {
    let mut link = branch_link(ctx, row).await;
    // The caller already canonicalized the source task id; keep it
    // authoritative over the registry re-resolution in branch_link.
    if let Some(map) = link.as_object_mut() {
        map.insert("sourceTaskId".to_string(), json!(source_task_id));
    }
    let (created_at, updated_at) = {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT created_at, updated_at FROM projection_threads \
                 WHERE thread_id = {} LIMIT 1;",
                sql_lit(new_thread_id)
            ),
        )
        .await
        .unwrap_or_default();
        let created = rows
            .first()
            .and_then(|r| registry_bounded(r, "created_at", 160))
            .unwrap_or_default();
        let updated = rows
            .first()
            .and_then(|r| registry_bounded(r, "updated_at", 160))
            .unwrap_or_else(|| created.clone());
        (created, updated)
    };
    let title = row
        .get("source_title")
        .and_then(Value::as_str)
        .map(|value| truncate_chars(value, 120))
        .filter(|value| !value.is_empty())
        .unwrap_or_else(|| "Chat".to_string());
    json!({
        "id": link["taskId"].clone(),
        "agentId": agent_id,
        "threadId": new_thread_id,
        "origin": "user",
        "title": title,
        "state": "idle",
        "outcome": Value::Null,
        "hold": Value::Null,
        "activeTurnId": Value::Null,
        "progress": Value::Null,
        "error": Value::Null,
        "queuedMessages": [],
        "createdAt": created_at,
        "updatedAt": updated_at,
        "closedAt": Value::Null,
        "branch": link,
    })
}

/// Replays the answer of an already-created branch (requestId replay).
async fn existing_branch_answer(
    ctx: &Ctx,
    agent_id: &str,
    row: &Value,
    source_task_id: &str,
) -> Value {
    let thread_id = registry_string(row, "thread_id").unwrap_or_default();
    let mut row = row.clone();
    if let Some(map) = row.as_object_mut() {
        map.insert("source_title".to_string(), Value::Null);
    }
    let title = {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT title FROM projection_threads WHERE thread_id = {} LIMIT 1;",
                sql_lit(&thread_id)
            ),
        )
        .await
        .unwrap_or_default();
        rows.first()
            .and_then(|r| registry_string(r, "title"))
            .unwrap_or_else(|| "Chat".to_string())
    };
    if let Some(map) = row.as_object_mut() {
        map.insert("source_title".to_string(), json!(title));
    }
    branch_answer(ctx, agent_id, &thread_id, source_task_id, &row).await
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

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
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("archive-{}", new_uuid()),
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
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        let value: rusqlite::types::Value = conn
            .query_row(sql, [], |row| row.get(0))
            .expect("fixture query");
        match value {
            rusqlite::types::Value::Integer(i) => i.to_string(),
            rusqlite::types::Value::Real(f) => f.to_string(),
            rusqlite::types::Value::Text(s) => s,
            rusqlite::types::Value::Blob(b) => String::from_utf8_lossy(&b).into_owned(),
            rusqlite::types::Value::Null => String::new(),
        }
    }

    /// Three threads for agent-1: `t-live` (not archived) and two archived
    /// ones (`t-old-a` older, `t-old-b` newer). `t-live` carries three
    /// messages so the branch copy has a mid-thread cut point.
    fn archive_fixture_db(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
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
             CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             legacy_task_id TEXT UNIQUE, origin TEXT NOT NULL, title TEXT NOT NULL, \
             title_source TEXT NOT NULL, outcome TEXT, error TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, archived_at TEXT, last_event_sequence INTEGER NOT NULL, \
             branch_source_thread_id TEXT, branch_source_message_id TEXT, \
             branch_through_message_id TEXT, routine_id TEXT);\
             INSERT INTO projection_agents VALUES ('agent-1','t-live','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-live\",\"name\":\"Arq\"}',0);\
             INSERT INTO projection_threads VALUES ('t-live','agent-1','Viva',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',3),\
             ('t-old-a','agent-1','Antiga A',NULL,'2025-11-01T00:00:00.000Z','2025-11-02T00:00:00.000Z',1),\
             ('t-old-b','agent-1','Antiga B',NULL,'2025-12-01T00:00:00.000Z','2025-12-02T00:00:00.000Z',1);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-live','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{\"id\":\"m-1\",\"text\":\"um\"}',1,NULL,NULL,NULL,NULL),\
             ('t-live','m-2',NULL,'assistant','completed','final_answer','2026-01-01T00:01:00.000Z',2,\
             '{\"id\":\"m-2\",\"text\":\"dois\"}',2,NULL,NULL,NULL,NULL),\
             ('t-live','m-3',NULL,'assistant','completed','final_answer','2026-01-01T00:02:00.000Z',3,\
             '{\"id\":\"m-3\",\"text\":\"tres\"}',3,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_agent_threads VALUES \
             ('t-live','agent-1','task-live','user','Viva','user',NULL,NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,3,NULL,NULL,NULL,NULL),\
             ('t-old-a','agent-1','task-old-a','user','Antiga A','user','completed',NULL,\
             '2025-11-01T00:00:00.000Z','2025-11-02T00:00:00.000Z','2025-11-03T00:00:00.000Z',1,NULL,NULL,NULL,NULL),\
             ('t-old-b','agent-1','task-old-b','agent','Antiga B','user','failed','boom',\
             '2025-12-01T00:00:00.000Z','2025-12-02T00:00:00.000Z','2025-12-03T00:00:00.000Z',1,NULL,NULL,NULL,NULL);",
        )
        .expect("archive fixture");
    }

    #[tokio::test]
    async fn archived_page_returns_the_two_archived_in_order() {
        let dir = scratch("archive-page");
        archive_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/list-archived",
            json!({"agentId": "agent-1", "before": Value::Null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        let tasks = body["tasks"].as_array().cloned().unwrap_or_default();
        assert_eq!(tasks.len(), 2, "{body}");
        // Newest updated first; the live thread is absent.
        assert_eq!(tasks[0]["id"], "task-old-b");
        assert_eq!(tasks[0]["threadId"], "t-old-b");
        assert_eq!(tasks[0]["state"], "closed");
        assert_eq!(tasks[0]["origin"], "agent");
        assert_eq!(tasks[0]["outcome"], "failed");
        assert_eq!(tasks[0]["error"], "boom");
        assert_eq!(tasks[0]["closedAt"], "2025-12-03T00:00:00.000Z");
        assert_eq!(tasks[1]["id"], "task-old-a");
        assert_eq!(tasks[1]["threadId"], "t-old-a");
        assert_eq!(body["hasMore"], false);

        // Cursor walks past the newest row.
        let page2 = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/list-archived",
            json!({"agentId": "agent-1", "before": {"updatedAt": "2025-12-02T00:00:00.000Z", "threadId": "t-old-b"}}),
        )
        .await;
        let tasks2 = page2["result"]["body"]["tasks"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        assert_eq!(tasks2.len(), 1, "{page2}");
        assert_eq!(tasks2[0]["id"], "task-old-a");

        let missing = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/list-archived",
            json!({"agentId": "nope", "before": Value::Null}),
        )
        .await;
        assert_eq!(missing["error"]["status"], 404, "{missing}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn branch_copies_history_to_through_and_records_provenance() {
        let dir = scratch("archive-branch");
        archive_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/branch",
            json!({"agentId": "agent-1", "taskId": "task-live", "messageId": "m-2", "requestId": "req-branch-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["state"], "idle", "{body}");
        assert_eq!(body["agentId"], "agent-1");
        let new_thread = body["threadId"]
            .as_str()
            .expect("new thread id")
            .to_string();
        assert_ne!(new_thread, "t-live");
        assert_eq!(body["branch"]["sourceTaskId"], "task-live");
        assert_eq!(body["branch"]["sourceTitle"], "Viva");
        assert_eq!(body["branch"]["sourceMessageId"], "req-branch-1");
        assert_eq!(body["branch"]["throughMessageId"], "m-2");

        // History copied up to and including m-2 only.
        assert_eq!(
            db_query(&dir, &format!("SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = '{new_thread}';")),
            "2"
        );
        assert_eq!(
            db_query(&dir, &format!("SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = '{new_thread}' AND message_id = 'm-3';")),
            "0"
        );
        // The three provenance columns.
        assert_eq!(
            db_query(&dir, &format!("SELECT branch_source_thread_id FROM projection_agent_threads WHERE thread_id = '{new_thread}';")),
            "t-live"
        );
        assert_eq!(
            db_query(&dir, &format!("SELECT branch_source_message_id FROM projection_agent_threads WHERE thread_id = '{new_thread}';")),
            "req-branch-1"
        );
        assert_eq!(
            db_query(&dir, &format!("SELECT branch_through_message_id FROM projection_agent_threads WHERE thread_id = '{new_thread}';")),
            "m-2"
        );

        // Branches list carries the same link.
        let listed = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/branches",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(listed["result"]["status"], 200, "{listed}");
        let branches = listed["result"]["body"]["branches"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        assert_eq!(branches.len(), 1, "{listed}");
        assert_eq!(branches[0]["sourceTaskId"], "task-live");
        assert_eq!(branches[0]["throughMessageId"], "m-2");

        // Replaying the requestId returns the same branch, no second fork.
        let replay = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/branch",
            json!({"agentId": "agent-1", "taskId": "task-live", "messageId": "m-2", "requestId": "req-branch-1"}),
        )
        .await;
        assert_eq!(
            replay["result"]["body"]["threadId"],
            new_thread.as_str(),
            "{replay}"
        );

        // Unknown through-message -> 404.
        let missing = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/branch",
            json!({"agentId": "agent-1", "taskId": "task-live", "messageId": "nope", "requestId": "req-branch-2"}),
        )
        .await;
        assert_eq!(missing["error"]["status"], 404, "{missing}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
