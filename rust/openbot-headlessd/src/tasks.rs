//! Agent tasks surface — `agent-tasks-v1` slice 1: list, read, stop,
//! close and reopen over the thread registry. Wire shapes follow the
//! codecs in `packages/contracts/src/team-protocol/agent-tasks-v1.ts`
//! and `packages/contracts/src/ipc-agent-tasks.ts`.
//!
//! A task is a thread: the registry table `projection_agent_threads`
//! (created by the app/Bun host) carries the task metadata and the
//! public `taskId` is `COALESCE(legacy_task_id, thread_id)`. This module
//! only reads that table (plus `projection_threads` for the active
//! turn) and flips `archived_at`/`outcome` on close/reopen; starting a
//! turn (`start`/`send`) is slice 2 and not served here yet.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod tasks` in rpc.rs) so it can reuse the dispatch helpers
//! (`sqlite_json_rows`, `sql_lit`, `load_thread_meta`, ...) without
//! widening their visibility.

use super::*;

/// Reads one required identifier field from a request body (400 when absent).
fn body_id(body: &Value, key: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{key} is required")))
}

/// True when the in-memory queue of the agent has a pending delivery.
async fn has_pending_delivery(agent_id: &str) -> bool {
    let snapshot = crate::queue::snapshot(agent_id).await;
    snapshot
        .get("deliveries")
        .and_then(Value::as_array)
        .is_some_and(|deliveries| !deliveries.is_empty())
}

/// Projects one registry row (+ its thread meta, when known) to the wire
/// task shape of `agent-tasks-v1`. `pending` is the per-agent queue flag
/// computed once by the caller.
fn task_value(
    agent_id: &str,
    row: &Value,
    active_turn_id: Option<String>,
    pending: bool,
) -> Value {
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    // The public id is COALESCE(legacy_task_id, thread_id); the query
    // already selects it as `task_id`, this is only a defensive fallback.
    let task_id = row
        .get("task_id")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(str::to_string)
        .unwrap_or_else(|| thread_id.clone());
    let origin = match row.get("origin").and_then(Value::as_str) {
        Some("agent") => "agent",
        _ => "user",
    };
    let closed_at = row
        .get("archived_at")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(|value| truncate_chars(value, 160));
    let state = if closed_at.is_some() {
        "closed"
    } else if active_turn_id.is_some() {
        "running"
    } else if pending {
        "queued"
    } else {
        "idle"
    };
    // Only the contract outcomes pass through; anything else is unknown.
    let outcome = match row.get("outcome").and_then(Value::as_str) {
        Some("completed") => Some("completed"),
        Some("failed") => Some("failed"),
        Some("interrupted") => Some("interrupted"),
        _ => None,
    };
    json!({
        "id": task_id,
        "agentId": agent_id,
        "threadId": thread_id,
        "origin": origin,
        "title": truncate_chars(row.get("title").and_then(Value::as_str).unwrap_or(""), 120),
        "state": state,
        "outcome": outcome,
        "hold": Value::Null,
        "activeTurnId": active_turn_id,
        "progress": Value::Null,
        "error": row
            .get("error")
            .and_then(Value::as_str)
            .filter(|value| !value.is_empty())
            .map(|value| json!(truncate_chars(value, 2_000))),
        "queuedMessages": [],
        "createdAt": truncate_chars(row.get("created_at").and_then(Value::as_str).unwrap_or(""), 160),
        "updatedAt": truncate_chars(row.get("updated_at").and_then(Value::as_str).unwrap_or(""), 160),
        "closedAt": closed_at,
    })
}

/// Registry row of one task of one agent, resolved by public `taskId`
/// (`legacy_task_id`, or the thread id itself when the legacy id is
/// null). Unknown agent is a 404 `agent_not_found`; unknown task is a
/// 404 `not_found`.
async fn load_task_row(ctx: &Ctx, agent_id: &str, task_id: &str) -> Result<Value, RpcError> {
    threads::require_agent(ctx, agent_id).await?;
    // `table_exists` belonged to the per-call probe that P0.2 replaced;
    // the registry is optional, so an older DB must list as empty.
    if threads::existing_tables(ctx, &["projection_agent_threads"])
        .await
        .is_empty()
    {
        return Err(RpcError::new("not_found", "task not found", 404));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, \
             origin, title, outcome, error, created_at, updated_at, archived_at \
             FROM projection_agent_threads \
             WHERE agent_id = {} \
             AND (legacy_task_id = {} OR (legacy_task_id IS NULL AND thread_id = {})) \
             LIMIT 1;",
            sql_lit(agent_id),
            sql_lit(task_id),
            sql_lit(task_id)
        ),
    )
    .await?;
    rows.into_iter()
        .next()
        .filter(|row| {
            row.get("thread_id")
                .and_then(Value::as_str)
                .is_some_and(|value| !value.is_empty())
        })
        .ok_or_else(|| RpcError::new("not_found", "task not found", 404))
}

/// `POST /v1/agent-tasks/list` `{agentId}` ->
/// `{agentId, tasks, limit}` with `limit` = 1. Only live (unarchived)
/// tasks, newest first, capped at 50 (the contract snapshot limit).
pub(super) async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    threads::require_agent(ctx, &agent_id).await?;
    // `table_exists` belonged to the per-call probe that P0.2 replaced;
    // the registry is optional, so an older DB must list as empty.
    if threads::existing_tables(ctx, &["projection_agent_threads"])
        .await
        .is_empty()
    {
        return Ok(json!({"agentId": agent_id, "tasks": [], "limit": 1}));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, \
             origin, title, outcome, error, created_at, updated_at, archived_at \
             FROM projection_agent_threads \
             WHERE agent_id = {} AND archived_at IS NULL \
             ORDER BY updated_at DESC, thread_id ASC LIMIT 50;",
            sql_lit(&agent_id)
        ),
    )
    .await?;
    let pending = has_pending_delivery(&agent_id).await;
    let mut tasks = Vec::with_capacity(rows.len());
    for row in &rows {
        let thread_id = row
            .get("thread_id")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if thread_id.is_empty() {
            continue;
        }
        let meta = load_thread_meta(ctx, &agent_id, thread_id).await;
        tasks.push(task_value(&agent_id, row, meta.active_turn_id, pending));
    }
    Ok(json!({"agentId": agent_id, "tasks": tasks, "limit": 1}))
}

/// Emits `agent-tasks-changed` with the fresh snapshot after a
/// close/reopen. Best-effort: no events channel (tests, local CLI)
/// simply skips the frame.
async fn emit_tasks_changed(ctx: &Ctx, agent_id: &str) {
    if let (Some(events), Ok(snapshot)) = (
        ctx.events.as_ref(),
        list(ctx, &json!({"agentId": agent_id})).await,
    ) {
        let _ = emit_event(events, json!({"type": "agent-tasks-changed", "snapshot": snapshot})).await;
    }
}

/// `POST /v1/agent-tasks/close` `{agentId, taskId}` -> `{}`. Archives
/// the task (`archived_at` = now, `outcome` = `completed` when still
/// unset) and emits `agent-tasks-changed`.
pub(super) async fn close(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agent_threads \
         SET archived_at = {now}, outcome = COALESCE(outcome, 'completed'), updated_at = {now} \
         WHERE thread_id = {thread} AND agent_id = {agent};\n\
         COMMIT;\n",
        now = sql_lit(&now),
        thread = sql_lit(&thread_id),
        agent = sql_lit(&agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: task close failed");
        return Err(RpcError::host_error("cannot close the task"));
    }
    emit_tasks_changed(ctx, &agent_id).await;
    Ok(json!({}))
}

/// `POST /v1/agent-tasks/reopen` `{agentId, taskId}` -> `{}`. Clears
/// `archived_at`/`outcome` and emits `agent-tasks-changed`.
pub(super) async fn reopen(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agent_threads \
         SET archived_at = NULL, outcome = NULL, updated_at = {now} \
         WHERE thread_id = {thread} AND agent_id = {agent};\n\
         COMMIT;\n",
        now = sql_lit(&now),
        thread = sql_lit(&thread_id),
        agent = sql_lit(&agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: task reopen failed");
        return Err(RpcError::host_error("cannot reopen the task"));
    }
    emit_tasks_changed(ctx, &agent_id).await;
    Ok(json!({}))
}

/// `POST /v1/agent-tasks/stop` `{agentId, taskId}` -> `{}`. When the
/// task's thread has an active turn, cancels the agent session through
/// the same `session/cancel` path the `agents/<id>/interrupt` route
/// uses.
pub(super) async fn stop(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default();
    let meta = load_thread_meta(ctx, &agent_id, thread_id).await;
    if meta.active_turn_id.is_some() {
        let cancelled = ctx.acp.cancel().await;
        eprintln!("rpc: task stop cancelled={cancelled}");
    }
    Ok(json!({}))
}

/// `POST /v1/agent-tasks/read` `{agentId, taskId}` -> the conversation
/// snapshot of the task's thread.
pub(super) async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default();
    load_conversation_for_thread(ctx, &agent_id, thread_id).await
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

    /// One RPC round-trip with a fresh requestId (the idempotency cache
    /// is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("tasks-{}", new_uuid()),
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

    /// Two tasks for agent-1: `t-1` live (legacy id `task-1`, with one
    /// message), `t-2` archived. Mirrors the real registry schema.
    fn task_fixture_db(dir: &Path) {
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
                 CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
                 legacy_task_id TEXT UNIQUE, origin TEXT NOT NULL, title TEXT NOT NULL, \
                 title_source TEXT NOT NULL, outcome TEXT, error TEXT, created_at TEXT NOT NULL, \
                 updated_at TEXT NOT NULL, archived_at TEXT, last_event_sequence INTEGER NOT NULL, \
                 branch_source_thread_id TEXT, branch_source_message_id TEXT, \
                 branch_through_message_id TEXT, routine_id TEXT);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
                 '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);\
                 INSERT INTO projection_threads VALUES ('t-1','agent-1','Viva',NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',3);\
                 INSERT INTO projection_threads VALUES ('t-2','agent-1','Arquivada',NULL,\
                 '2025-12-01T00:00:00.000Z','2025-12-04T00:00:00.000Z',2);\
                 INSERT INTO projection_thread_messages VALUES \
                 ('t-1','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
                 '{\"id\":\"m-1\",\"text\":\"oi\"}',1,NULL,NULL,NULL,NULL),\
                 ('t-2','x-1',NULL,'user','completed',NULL,'2025-12-01T00:00:00.000Z',1,\
                 '{\"id\":\"x-1\",\"text\":\"antes\"}',1,NULL,NULL,NULL,NULL);\
                 INSERT INTO projection_agent_threads VALUES \
                 ('t-1','agent-1','task-1','user','Viva','user',NULL,NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,3,NULL,NULL,NULL,NULL),\
                 ('t-2','agent-1',NULL,'user','Arquivada','user','completed',NULL,\
                 '2025-12-01T00:00:00.000Z','2025-12-04T00:00:00.000Z','2025-12-05T00:00:00.000Z',2,NULL,NULL,NULL,NULL);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "task fixture");
    }

    #[tokio::test]
    async fn list_close_and_reopen_follow_the_registry() {
        let dir = scratch("tasks-lifecycle");
        task_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // List brings only the live task, idle, with the contract keys.
        let frame = rpc_frame(&ctx, "POST", "/v1/agent-tasks/list", json!({"agentId": "agent-1"})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["agentId"], "agent-1", "{frame}");
        assert_eq!(body["limit"], 1, "{frame}");
        let tasks = body["tasks"].as_array().expect("tasks array");
        assert_eq!(tasks.len(), 1, "{frame}");
        let task = &tasks[0];
        assert_eq!(task["id"], "task-1", "{frame}");
        assert_eq!(task["agentId"], "agent-1", "{frame}");
        assert_eq!(task["threadId"], "t-1", "{frame}");
        assert_eq!(task["origin"], "user", "{frame}");
        assert_eq!(task["title"], "Viva", "{frame}");
        assert_eq!(task["state"], "idle", "{frame}");
        assert_eq!(task["outcome"], Value::Null, "{frame}");
        assert_eq!(task["hold"], Value::Null, "{frame}");
        assert_eq!(task["activeTurnId"], Value::Null, "{frame}");
        assert_eq!(task["progress"], Value::Null, "{frame}");
        assert_eq!(task["error"], Value::Null, "{frame}");
        assert_eq!(task["queuedMessages"], json!([]), "{frame}");
        assert_eq!(task["createdAt"], "2026-01-01T00:00:00.000Z", "{frame}");
        assert_eq!(task["updatedAt"], "2026-01-03T00:00:00.000Z", "{frame}");
        assert_eq!(task["closedAt"], Value::Null, "{frame}");

        // Read returns the conversation of the task thread.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/read",
            json!({"agentId": "agent-1", "taskId": "task-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let messages = frame["result"]["body"]["messages"].as_array().expect("messages");
        assert_eq!(messages.len(), 1, "{frame}");
        assert_eq!(messages[0]["text"], "oi", "{frame}");

        // Close archives the task: it leaves the live list and the
        // registry row gains archived_at + a completed outcome.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/close",
            json!({"agentId": "agent-1", "taskId": "task-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT outcome || '|' || (archived_at IS NOT NULL) \
                 FROM projection_agent_threads WHERE thread_id = 't-1';"
            ),
            "completed|1"
        );
        let frame = rpc_frame(&ctx, "POST", "/v1/agent-tasks/list", json!({"agentId": "agent-1"})).await;
        assert_eq!(frame["result"]["body"]["tasks"], json!([]), "{frame}");

        // Reopen brings it back as idle with no outcome/closedAt.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/reopen",
            json!({"agentId": "agent-1", "taskId": "task-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT (archived_at IS NULL) || '|' || (outcome IS NULL) \
                 FROM projection_agent_threads WHERE thread_id = 't-1';"
            ),
            "1|1"
        );
        let frame = rpc_frame(&ctx, "POST", "/v1/agent-tasks/list", json!({"agentId": "agent-1"})).await;
        let tasks = frame["result"]["body"]["tasks"].as_array().expect("tasks array");
        assert_eq!(tasks.len(), 1, "{frame}");
        assert_eq!(tasks[0]["state"], "idle", "{frame}");
        assert_eq!(tasks[0]["closedAt"], Value::Null, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn unknown_task_ids_are_refused_with_404() {
        let dir = scratch("tasks-404");
        task_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            ("/v1/agent-tasks/read", json!({"agentId": "agent-1", "taskId": "nope"})),
            ("/v1/agent-tasks/close", json!({"agentId": "agent-1", "taskId": "nope"})),
            ("/v1/agent-tasks/reopen", json!({"agentId": "agent-1", "taskId": "nope"})),
            ("/v1/agent-tasks/stop", json!({"agentId": "agent-1", "taskId": "nope"})),
            ("/v1/agent-tasks/read", json!({"agentId": "nope", "taskId": "task-1"})),
            ("/v1/agent-tasks/list", json!({"agentId": "nope"})),
        ] {
            let frame = rpc_frame(&ctx, "POST", path, body).await;
            assert_eq!(frame["error"]["status"], 404, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
