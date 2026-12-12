//! Agent waits surface — `agent-waits-v1` (list, cancel), served but
//! **not** announced (no producer; see below). Wire shapes
//! follow the codecs in
//! `packages/contracts/src/team-protocol/agent-waits-v1.ts` and
//! `packages/contracts/src/ipc-agent-waits.ts`: `AgentWaitsSnapshot`
//! `{agentId, waits[]}` capped at the codec limit of 20, each wait
//! `{id, agentId, note, requestMessageId, requestText, routineId,
//! createdAt, wokenAt, wakeDeliveryId}`.
//!
//! Persistence is lazy: `projection_agent_waits` is created with
//! `IF NOT EXISTS` in the same database the tasks/threads projections
//! use (`db_path`), through the same persistent-connection helpers, with no
//! migration framework. `cancel` stamps `woken_at` (the row stays, so a
//! repeated cancel reads as "already woken") and the listing only
//! returns rows with `woken_at IS NULL`, newest first.
//!
//! # Producer (missing)
//!
//! No producer exists yet, and none can be added as a route: in the Bun
//! host a wait is opened only by the agent itself, through the
//! `openbot.await_event` tool (`{note, routineId?}`; siblings
//! `close_wait`/`list_waits`), declared in `openbot-tools.ts` and
//! dispatched by the tool router to `AgentWaits.handleTool`. Opening
//! needs the caller's turn (the request delivery and text are copied
//! from the mailbox delivery of that turn), rejects execution
//! threads, and requires the agent to own a routine; the wait then
//! wakes on the next run of that routine (or of any routine when no
//! `routineId` was given, or a script event naming its `waitId`),
//! which stamps `woken_at`/`wake_delivery_id`, enqueues a
//! continuation delivery in the request chat when needed, and injects
//! the wait (note plus original request) into that run's prompt.
//! Closing or cancelling deletes the row; a woken wait stays open
//! until closed, so it can wake again on the next run. No expiry.
//!
//! This host has none of that surface: the ACP client starts sessions
//! with `mcpServers: []` and contributes no dynamic-tool namespace,
//! so the agent never sees `openbot.*` tools, and there is no tool
//! router, no mailbox lookup by turn, no routine-run wake, and no
//! woken-waits prompt injection. An HTTP "create wait" route would
//! invent a surface the Bun host does not have, so the listing stays
//! honestly empty until the agent-tool surface lands (the same
//! blocker as the routine check-script setter).
//!
//! Conditional plan, once `openbot.*` tools reach the agent: port
//! `await_event`/`close_wait`/`list_waits` with the Bun validation
//! (note 1..=500, routine ownership, 20-open cap, execution-thread
//! and already-continued guards), wake waits from the routine
//! scheduler (named `waitId` from script events, otherwise the
//! routine's waits), and inject the woken-waits prompt text into the
//! waking delivery. That landing must also reconcile this store with
//! the Bun semantics it currently only approximates: list every open
//! row oldest first (woken rows included), and delete on
//! cancel/close instead of stamping `woken_at` (an unknown wait is a
//! 409 there, not this module's 404).
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`sqlite_json_rows`, `sqlite_exec`, `sql_lit`, ...).

use openbot_core::threads::{body_id, require_agent};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `AGENT_WAITS_SNAPSHOT_LIMIT` in the codec (`INPUT_LIMITS.agentWaits`).
const WAITS_LIMIT: usize = 20;
/// `INPUT_LIMITS.agentWaitNote` in the codec.
const NOTE_LIMIT: usize = 500;
/// `AGENT_WAITS_REQUEST_TEXT_LIMIT` in the codec.
const REQUEST_TEXT_LIMIT: usize = 2_000;

/// The waits table, created lazily with the same columns (prefixed
/// `projection_`) the tasks/threads surfaces use. Best-effort: a failed
/// create surfaces as a host error from the caller's next step.
const WAITS_SCHEMA_SQL: &str = "\
    CREATE TABLE IF NOT EXISTS projection_agent_waits (\
    wait_id TEXT PRIMARY KEY, \
    agent_id TEXT NOT NULL, \
    request_delivery_id TEXT NOT NULL, \
    request_text TEXT NOT NULL, \
    note TEXT NOT NULL, \
    routine_id TEXT, \
    created_at TEXT NOT NULL, \
    woken_at TEXT, \
    wake_delivery_id TEXT\
    );";

/// Creates `projection_agent_waits` when missing (older DBs list/cancel
/// against an empty table instead of failing on a bad query).
async fn ensure_waits_table(ctx: &Ctx) -> Result<(), RpcError> {
    if sqlite_exec(ctx, WAITS_SCHEMA_SQL).await.is_err() {
        eprintln!("rpc: agent waits table create failed");
        return Err(RpcError::host_error("cannot open the waits table"));
    }
    Ok(())
}

/// One `projection_agent_waits` row as the wire `AgentWait` object.
/// Fields the codec re-validates are bounded here so a legacy/foreign
/// row can never push an out-of-shape snapshot to the app.
fn wait_value(agent_id: &str, row: &Value) -> Value {
    let optional = |key: &str| {
        row.get(key)
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
            .map(str::to_string)
    };
    json!({
        "id": row.get("wait_id").and_then(Value::as_str).unwrap_or_default(),
        "agentId": agent_id,
        "note": truncate_utf16(row.get("note").and_then(Value::as_str).unwrap_or(""), NOTE_LIMIT),
        "requestMessageId": row
            .get("request_delivery_id")
            .and_then(Value::as_str)
            .unwrap_or_default(),
        "requestText": truncate_utf16(
            row.get("request_text").and_then(Value::as_str).unwrap_or(""),
            REQUEST_TEXT_LIMIT,
        ),
        "routineId": optional("routine_id"),
        "createdAt": truncate_utf16(
            row.get("created_at").and_then(Value::as_str).unwrap_or(""),
            160,
        ),
        "wokenAt": row
            .get("woken_at")
            .and_then(Value::as_str)
            .filter(|value| !value.is_empty())
            .map(|value| truncate_utf16(value, 160)),
        "wakeDeliveryId": optional("wake_delivery_id"),
    })
}

/// `POST /v1/agent-waits/list` `{agentId}` -> `{agentId, waits}` with
/// the open waits (not yet woken/cancelled) of the agent, newest first,
/// capped at the codec limit of 20. An unknown agent is a 404
/// `agent_not_found`; with no producer landing waits yet, the list is
/// legitimately empty.
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    require_agent(ctx, &agent_id).await?;
    ensure_waits_table(ctx).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT wait_id, request_delivery_id, request_text, note, routine_id, \
             created_at, woken_at, wake_delivery_id \
             FROM projection_agent_waits \
             WHERE agent_id = {} AND woken_at IS NULL \
             ORDER BY created_at DESC, wait_id DESC LIMIT {};",
            sql_lit(&agent_id),
            WAITS_LIMIT,
        ),
    )
    .await?;
    let waits: Vec<Value> = rows
        .iter()
        .filter(|row| {
            row.get("wait_id")
                .and_then(Value::as_str)
                .is_some_and(is_identifier)
        })
        .map(|row| wait_value(&agent_id, row))
        .collect();
    Ok(json!({"agentId": agent_id, "waits": waits}))
}

/// Emits `waits-changed` with the fresh snapshot after a cancel.
/// Best-effort: no events channel (tests, local CLI) simply skips the
/// frame.
async fn emit_waits_changed(ctx: &Ctx, agent_id: &str) {
    if let (Some(events), Ok(snapshot)) = (
        ctx.events.as_ref(),
        list(ctx, &json!({"agentId": agent_id})).await,
    ) {
        let _ = emit_event(
            events,
            json!({"type": "waits-changed", "snapshot": snapshot}),
        )
        .await;
    }
}

/// `POST /v1/agent-waits/cancel` `{agentId, waitId}` -> `{}`. Stamps
/// `woken_at` on the open wait so it leaves the listing; an unknown
/// wait id, a wait of another agent, or one already woken/cancelled is
/// a 404 `not_found`, and unknown agents keep the `agent_not_found`
/// 404 of the other surfaces.
pub async fn cancel(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let wait_id = body_id(body, "waitId")?;
    require_agent(ctx, &agent_id).await?;
    ensure_waits_table(ctx).await?;
    // One transaction that re-checks the open row it stamps: a wait
    // that is unknown or already woken changes nothing and reads 404.
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agent_waits \
         SET woken_at = {now} \
         WHERE wait_id = {wait} AND agent_id = {agent} AND woken_at IS NULL;\n\
         COMMIT;\n",
        now = sql_lit(&now),
        wait = sql_lit(&wait_id),
        agent = sql_lit(&agent_id),
    );
    // The tail query runs on the same locked connection right after the
    // commit, so `changes()` still reports this script's UPDATE.
    let changed = match sqlite_exec_with_tail(ctx, &script, "SELECT changes() AS changed;").await {
        Ok(changed) => changed,
        Err(_) => {
            eprintln!("rpc: agent wait cancel failed");
            return Err(RpcError::host_error("cannot cancel the wait"));
        }
    };
    // No `1` row means no open wait matched.
    let changed = changed.and_then(|value| value.as_i64()).unwrap_or(0);
    if changed == 0 {
        return Err(RpcError::new("not_found", "wait not found", 404));
    }
    emit_waits_changed(ctx, &agent_id).await;
    Ok(json!({}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{
        path::{Path, PathBuf},
        sync::Arc,
    };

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

    /// One RPC round-trip with a fresh requestId (the idempotency cache
    /// is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("waits-{}", new_uuid()),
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

    /// Open the scratch DB (no `sqlite3` CLI: the binary is not a
    /// declared dependency, so a host without it must not fail tests).
    fn fixture_conn(dir: &Path) -> rusqlite::Connection {
        rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db")
    }

    /// One scalar read off the scratch DB, as the text the old
    /// `sqlite3` CLI call used to print (a bare `COUNT(*)` / `0` / `1`).
    fn db_query(dir: &Path, sql: &str) -> String {
        let value: rusqlite::types::Value = fixture_conn(dir)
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

    /// One agent row (the same projection `require_agent` reads). The
    /// waits table is intentionally absent: the first list/cancel must
    /// create it lazily.
    fn agent_fixture_db(dir: &Path) {
        fixture_conn(dir)
            .execute_batch(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
                 '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);",
            )
            .expect("seed agent fixture");
    }

    /// Registers one open wait row directly in the waits table (the
    /// shape the future producer will write) and asserts the insert.
    fn insert_wait(dir: &Path, wait_id: &str, created_at: &str) {
        fixture_conn(dir)
            .execute_batch(&format!(
                "INSERT INTO projection_agent_waits \
                 (wait_id, agent_id, request_delivery_id, request_text, note, routine_id, created_at) \
                 VALUES ('{wait_id}','agent-1','delivery-1','build the thing','note of {wait_id}',NULL,'{created_at}');"
            ))
            .expect("insert wait");
        let out = db_query(
            dir,
            &format!("SELECT COUNT(*) FROM projection_agent_waits WHERE wait_id = '{wait_id}';"),
        );
        assert_eq!(out, "1", "insert wait {wait_id}");
    }

    #[tokio::test]
    async fn list_is_empty_and_cancel_of_unknown_wait_is_404() {
        let dir = scratch("waits-empty");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // No producer lands waits yet: the listing is honestly empty
        // (and creating the table lazily must not fail).
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["agentId"], "agent-1", "{frame}");
        assert_eq!(body["waits"], json!([]), "{frame}");
        assert_eq!(
            db_query(&dir, "SELECT COUNT(*) FROM projection_agent_waits;"),
            "0",
            "list must create the waits table lazily"
        );

        // Unknown wait id: an honest 404, not a fabricated row.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/cancel",
            json!({"agentId": "agent-1", "waitId": "wait-missing"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "not_found", "{frame}");

        // Unknown agent keeps the surfaces' agent_not_found 404 on both
        // routes.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/list",
            json!({"agentId": "nope"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/cancel",
            json!({"agentId": "nope", "waitId": "wait-1"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn cancel_stamps_woken_at_and_removes_the_wait_from_the_list() {
        let dir = scratch("waits-cancel");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // The table does not exist until the first call creates it.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");

        insert_wait(&dir, "wait-old", "2026-01-01T00:00:00.000Z");
        insert_wait(&dir, "wait-new", "2026-01-02T00:00:00.000Z");

        // Newest first, with the full wire shape.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let waits = frame["result"]["body"]["waits"]
            .as_array()
            .expect("waits array");
        assert_eq!(waits.len(), 2, "{frame}");
        assert_eq!(waits[0]["id"], "wait-new", "{frame}");
        assert_eq!(waits[0]["agentId"], "agent-1", "{frame}");
        assert_eq!(waits[0]["note"], "note of wait-new", "{frame}");
        assert_eq!(waits[0]["requestMessageId"], "delivery-1", "{frame}");
        assert_eq!(waits[0]["requestText"], "build the thing", "{frame}");
        assert_eq!(waits[0]["routineId"], Value::Null, "{frame}");
        assert_eq!(waits[0]["createdAt"], "2026-01-02T00:00:00.000Z", "{frame}");
        assert_eq!(waits[0]["wokenAt"], Value::Null, "{frame}");
        assert_eq!(waits[0]["wakeDeliveryId"], Value::Null, "{frame}");
        assert_eq!(waits[1]["id"], "wait-old", "{frame}");

        // Cancel answers an empty body and stamps woken_at; the wait
        // leaves the listing while the other stays.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/cancel",
            json!({"agentId": "agent-1", "waitId": "wait-new"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], json!({}), "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT (woken_at IS NOT NULL) FROM projection_agent_waits WHERE wait_id = 'wait-new';"
            ),
            "1"
        );
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        let waits = frame["result"]["body"]["waits"]
            .as_array()
            .expect("waits array");
        assert_eq!(waits.len(), 1, "{frame}");
        assert_eq!(waits[0]["id"], "wait-old", "{frame}");

        // Cancelling again (already woken) is an honest 404.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-waits/cancel",
            json!({"agentId": "agent-1", "waitId": "wait-new"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "not_found", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
