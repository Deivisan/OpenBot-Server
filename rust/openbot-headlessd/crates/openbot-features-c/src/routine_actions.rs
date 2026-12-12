//! Routine run surfaces: stop a run, the automation run command, pause
//! reasons and run places.
//!
//! Four small capabilities from
//! `packages/contracts/src/team-protocol/`, served next to the routine CRUD
//! already in `rpc.rs`:
//!
//! * `routine-flow-stop-v1` — `POST /v1/routine-flows/runs/stop`
//!   `{routineId, runId}` -> `{}`. Verifies the run belongs to the routine
//!   (anything else is the same 404 as an unknown id) and cancels the turn
//!   through [`openbot_core::acp::Acp::cancel`], the exact path
//!   `POST /v1/agents/<id>/interrupt` and `agent-tasks/stop` use. The run
//!   row is not rewritten here: the turn that owns it records the outcome
//!   through `finish_routine_run` ("failed" when the session was cancelled),
//!   so a second writer would only race it.
//! * `routine-run-command-v1` — `POST /v1/admin/routines/run-command`
//!   `{agentId, routineId}` -> `{command}`. Builds the POSIX shell command
//!   the app shows under "run command", the same string the Bun host builds
//!   in `src/backend/automation-command.ts`: it reads the automation base URL
//!   and headers file at runtime instead of embedding a secret. The answer is
//!   bounded by `ROUTINE_RUN_COMMAND_LIMIT` (4096); a command that would
//!   exceed it is a 400 rather than a frame the client codec rejects. A
//!   missing routine is the same 404 `not_found` as the other routine
//!   surfaces (Bun answers 409 `routineGone` there).
//! * `routine-pause-reasons-v1` — `GET /v1/routine-pause-reasons?agentId=`
//!   (POST with a JSON body is Bun's shape, both are accepted) -> `{routines:
//!   [{routineId, scheduledFor}]}`. Nothing in this host pauses a routine for
//!   a deferred run — `limit_policy` skips or waits before the run exists and
//!   leaves no paused row — so the honest answer is the empty list, never a
//!   fabricated reason.
//! * `routine-run-place-v1` — `GET /v1/routine-run-places?agentId=` /
//!   `POST /v1/routine-run-places` list, `POST /v1/routine-run-places/set`
//!   `{agentId, routineId, runIn}` -> `{routineId, runIn}`. Persisted in the
//!   lazy `projection_routine_run_places` table (created with
//!   `IF NOT EXISTS`, like `projection_agent_waits`), capped by the codec
//!   list limit. The row is a plain mapping keyed by agent + routine: a place
//!   sent for a routine that does not exist yet is kept for the routine that
//!   later takes that id, so listing never needs the routines projection.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`sqlite_json_rows`, `sqlite_exec`, `sql_lit`, ...).

use openbot_core::threads::{body_id, require_agent};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::path::Path;

/// `ROUTINE_RUN_COMMAND_LIMIT` in `routine-run-command-v1.ts`, in
/// UTF-16 units (JS `.length`).
const RUN_COMMAND_LIMIT: usize = 4096;
/// `routine-run-place-v1.ts` caps the list at 10k entries.
const RUN_PLACES_LIMIT: usize = 10_000;
/// The run states that still have work to stop (`routine-flows-v1.ts`).
const ACTIVE_RUN_STATUSES: [&str; 3] = ["queued", "running", "needs-attention"];

/// The run-place table, created lazily with the `projection_` prefix the
/// other surfaces use. One row per agent + routine.
const RUN_PLACES_SCHEMA_SQL: &str = "\
    CREATE TABLE IF NOT EXISTS projection_routine_run_places (\
    agent_id TEXT NOT NULL, \
    routine_id TEXT NOT NULL, \
    run_in TEXT NOT NULL, \
    updated_at TEXT NOT NULL, \
    PRIMARY KEY (agent_id, routine_id)\
    );";

async fn ensure_run_places_table(ctx: &Ctx) -> Result<(), RpcError> {
    if sqlite_exec(ctx, RUN_PLACES_SCHEMA_SQL).await.is_err() {
        eprintln!("rpc: routine run places table create failed");
        return Err(RpcError::host_error(
            "cannot open the routine run places table",
        ));
    }
    Ok(())
}

/// `agentId` from the JSON body (POST, Bun's shape) or from the query
/// string (GET, for a plain shell reader). Both forms answer the same
/// snapshot; an absent or out-of-shape id is a 400.
pub fn request_agent_id(body: &Value, query: &[(String, String)]) -> Result<String, RpcError> {
    let candidate = body
        .get("agentId")
        .and_then(Value::as_str)
        .or_else(|| {
            query
                .iter()
                .find(|(key, _)| key == "agentId")
                .map(|(_, value)| value.as_str())
        })
        .unwrap_or_default();
    if !is_identifier(candidate) {
        return Err(invalid_request("agentId is required"));
    }
    Ok(candidate.to_string())
}

/// `runIn` codec: `chat` | `thread`, defaulting to `chat` like the Bun
/// route (`body.runIn === "thread" ? "thread" : "chat"`).
fn body_run_in(body: &Value) -> &'static str {
    match body.get("runIn").and_then(Value::as_str) {
        Some("thread") => "thread",
        _ => "chat",
    }
}

/// Shell-quotes one path the way Bun's `shellQuote` does (`'...'` with
/// `'\''` for an embedded quote).
fn shell_quote(value: &str) -> String {
    format!("'{}'", value.replace('\'', "'\\''"))
}

/// The POSIX run command for one routine (`automation-command.ts`): the
/// automation base URL and headers file are read at run time, so the string
/// carries no secret. Identifiers pass `is_identifier`, which only allows
/// URL-safe bytes, so they need no percent-encoding.
fn run_command_text(user_data: &Path, agent_id: &str, routine_id: &str) -> String {
    let root = user_data.join("automation");
    let url_file = shell_quote(&root.join("url").to_string_lossy());
    let headers_file = shell_quote(&root.join("headers").to_string_lossy());
    format!(
        "curl -sS -X POST \"$(cat {url_file})/v1/agents/{agent_id}/routines/{routine_id}/run\" \
         -H @{headers_file} -H 'Content-Type: application/json' -d '{{\"payload\":\"\"}}'"
    )
}

/// `POST /v1/routine-flows/runs/stop` `{routineId, runId}` -> `{}`.
/// Unknown run ids — and runs of another routine — are a 404 `not_found`.
/// A run that already finished is a no-op success: the app may stop a run
/// whose stream it stopped watching. An active run gets `session/cancel`
/// through the shared interrupt path.
pub async fn stop(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let routine_id = body_id(body, "routineId")?;
    let run_id = body_id(body, "runId")?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id, routine_id, agent_id, status FROM projection_routine_runs \
             WHERE run_id = {run} LIMIT 1;",
            run = sql_lit(&run_id),
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("not_found", "routine run not found", 404));
    };
    if row.get("routine_id").and_then(Value::as_str) != Some(routine_id.as_str()) {
        return Err(RpcError::new("not_found", "routine run not found", 404));
    }
    let active = row
        .get("status")
        .and_then(Value::as_str)
        .is_some_and(|status| ACTIVE_RUN_STATUSES.contains(&status));
    if active {
        // Cancel only this routine's agent (all its threads: the run
        // row does not name one), never another agent's turn.
        let agent_id = row.get("agent_id").and_then(Value::as_str).unwrap_or("");
        let cancelled = ctx.acp.cancel_scope(agent_id, None).await;
        eprintln!("rpc: routine run stop cancelled={cancelled}");
    }
    Ok(json!({}))
}

/// `POST /v1/admin/routines/run-command` `{agentId, routineId}` ->
/// `{command}`. The command is validated against the codec limit before the
/// stores are touched, so an over-long answer is a 400 instead of a frame
/// the client rejects.
pub async fn run_command(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let routine_id = body_id(body, "routineId")?;
    let command = run_command_text(&ctx.user_data, &agent_id, &routine_id);
    if !utf16_len_ok(&command, RUN_COMMAND_LIMIT) {
        return Err(invalid_request("run command is too long"));
    }
    require_agent(ctx, &agent_id).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT routine_id FROM projection_agent_routines \
             WHERE routine_id = {routine} AND agent_id = {agent} LIMIT 1;",
            routine = sql_lit(&routine_id),
            agent = sql_lit(&agent_id),
        ),
    )
    .await
    .unwrap_or_default();
    if rows.is_empty() {
        return Err(RpcError::new("not_found", "routine not found", 404));
    }
    Ok(json!({"command": command}))
}

/// `GET /v1/routine-pause-reasons` (`agentId` in the body or the query) ->
/// `{routines: []}`. No routine is ever paused for a deferred run in this
/// host, so the list is empty rather than invented.
pub async fn pause_reasons(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    if !is_identifier(agent_id) {
        return Err(invalid_request("agentId is required"));
    }
    require_agent(ctx, agent_id).await?;
    Ok(json!({"routines": []}))
}

/// `GET|POST /v1/routine-run-places` (`agentId`) -> `{routines:
/// [{routineId, runIn}]}`, capped at the codec limit.
pub async fn list_run_places(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    if !is_identifier(agent_id) {
        return Err(invalid_request("agentId is required"));
    }
    require_agent(ctx, agent_id).await?;
    ensure_run_places_table(ctx).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT routine_id, run_in FROM projection_routine_run_places \
             WHERE agent_id = {agent} ORDER BY routine_id ASC LIMIT {limit};",
            agent = sql_lit(agent_id),
            limit = RUN_PLACES_LIMIT,
        ),
    )
    .await?;
    let routines: Vec<Value> = rows
        .iter()
        .filter_map(|row| {
            let routine_id = row.get("routine_id").and_then(Value::as_str)?;
            if !is_identifier(routine_id) {
                return None;
            }
            let run_in = match row.get("run_in").and_then(Value::as_str) {
                Some("thread") => "thread",
                _ => "chat",
            };
            Some(json!({"routineId": routine_id, "runIn": run_in}))
        })
        .collect();
    Ok(json!({"routines": routines}))
}

/// `POST /v1/routine-run-places/set` `{agentId, routineId, runIn}` ->
/// `{routineId, runIn}`, upserted into `projection_routine_run_places`.
pub async fn set_run_place(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let routine_id = body_id(body, "routineId")?;
    let run_in = body_run_in(body);
    require_agent(ctx, &agent_id).await?;
    ensure_run_places_table(ctx).await?;
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_routine_run_places \
           (agent_id, routine_id, run_in, updated_at) \
         VALUES ({agent}, {routine}, {run_in}, {now}) \
         ON CONFLICT(agent_id, routine_id) DO UPDATE SET run_in = excluded.run_in, \
           updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        agent = sql_lit(&agent_id),
        routine = sql_lit(&routine_id),
        run_in = sql_lit(run_in),
        now = sql_lit(&now_rfc3339_millis()),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine run place save failed");
        return Err(RpcError::host_error("cannot save the routine run place"));
    }
    Ok(json!({"routineId": routine_id, "runIn": run_in}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{path::PathBuf, sync::Arc};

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

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("routine-actions-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(key, _)| key == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn db_exec(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        if let Err(err) = conn.execute_batch(sql) {
            panic!("fixture seed failed for {sql}: {err}");
        }
    }

    /// One agent row (the `require_agent` projection), the routines
    /// projection with one routine, and one run of it.
    fn fixture_db(dir: &Path) {
        db_exec(
            dir,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);\
             CREATE TABLE projection_agent_routines (routine_id TEXT PRIMARY KEY, \
             agent_id TEXT NOT NULL, name TEXT NOT NULL, instruction TEXT NOT NULL, \
             active INTEGER NOT NULL, timezone TEXT NOT NULL, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, \
             limit_policy TEXT NOT NULL DEFAULT 'wait', \
             missed_policy TEXT NOT NULL DEFAULT 'skip', \
             run_in TEXT NOT NULL DEFAULT 'chat');\
             INSERT INTO projection_agent_routines VALUES ('routine-1','agent-1','Nightly',\
             'summarise the day',1,'UTC','2026-01-01T00:00:00.000Z',\
             '2026-01-01T00:00:00.000Z',0,'wait','skip','chat');\
             CREATE TABLE projection_routine_runs (run_id TEXT PRIMARY KEY, \
             routine_id TEXT NOT NULL, agent_id TEXT NOT NULL, trigger_id TEXT, \
             run_kind TEXT NOT NULL, scheduled_for TEXT NOT NULL, routine_name TEXT NOT NULL, \
             instruction TEXT NOT NULL, delivery_id TEXT, status TEXT NOT NULL, error TEXT, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, missed_count INTEGER, missed_until TEXT, \
             run_source TEXT);\
             INSERT INTO projection_routine_runs VALUES ('run-1','routine-1','agent-1',NULL,\
             'scheduled','2026-01-02T03:00:00.000Z','Nightly','summarise the day',NULL,\
             'running',NULL,'2026-01-02T03:00:00.000Z','2026-01-02T03:00:00.000Z',0,NULL,NULL,NULL);",
        );
    }

    /// An unknown run, or a run of another routine, is an honest 404 — the
    /// route must never answer `{}` for a run it could not find.
    #[tokio::test]
    async fn stop_of_an_unknown_run_is_404() {
        let dir = scratch("routine-stop");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let missing = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/runs/stop",
            json!({"routineId": "routine-1", "runId": "run-missing"}),
        )
        .await;
        assert_eq!(missing["error"]["status"], 404, "{missing}");
        assert_eq!(missing["error"]["code"], "not_found", "{missing}");

        let other = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/runs/stop",
            json!({"routineId": "routine-other", "runId": "run-1"}),
        )
        .await;
        assert_eq!(other["error"]["status"], 404, "{other}");

        // The real run of the routine is a no-op success: no ACP session is
        // warm here, so `cancel` reports false and nothing is written.
        let stopped = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/runs/stop",
            json!({"routineId": "routine-1", "runId": "run-1"}),
        )
        .await;
        assert_eq!(stopped["result"]["status"], 200, "{stopped}");
        assert_eq!(stopped["result"]["body"], json!({}), "{stopped}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A command longer than the codec limit is a 400, not a frame the app
    /// would reject. The length check runs before any store is touched, so a
    /// user data path long enough to overflow the limit is enough to prove it.
    #[tokio::test]
    async fn run_command_above_the_limit_is_400() {
        let dir = PathBuf::from(format!("/tmp/{}", "x".repeat(RUN_COMMAND_LIMIT)));
        let ctx = ctx_for(&dir);
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/admin/routines/run-command",
            json!({"agentId": "agent-1", "routineId": "routine-1"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
    }

    /// The happy path returns the automation command for a routine that
    /// exists, within the codec limit.
    #[tokio::test]
    async fn run_command_targets_the_routine_run_route() {
        let dir = scratch("routine-command");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/admin/routines/run-command",
            json!({"agentId": "agent-1", "routineId": "routine-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let command = frame["result"]["body"]["command"]
            .as_str()
            .expect("command string");
        assert!(command.starts_with("curl -sS -X POST"), "{command}");
        assert!(
            command.contains("/v1/agents/agent-1/routines/routine-1/run"),
            "{command}"
        );
        assert!(command.contains("automation/url"), "{command}");
        assert!(command.contains("automation/headers"), "{command}");
        assert!(utf16_len_ok(&command, RUN_COMMAND_LIMIT), "{command}");

        let gone = rpc_frame(
            &ctx,
            "POST",
            "/v1/admin/routines/run-command",
            json!({"agentId": "agent-1", "routineId": "routine-missing"}),
        )
        .await;
        assert_eq!(gone["error"]["status"], 404, "{gone}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Nothing pauses a routine for a deferred run in this host, so the
    /// listing is an empty array — never a reason the codec would carry.
    #[tokio::test]
    async fn pause_reasons_answers_an_array() {
        let dir = scratch("routine-pause");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "GET",
            "/v1/routine-pause-reasons?agentId=agent-1",
            Value::Null,
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"]["routines"], json!([]), "{frame}");

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-pause-reasons",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"]["routines"], json!([]), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `set` persists the place and `list` answers it back (lazy table).
    #[tokio::test]
    async fn run_place_set_then_list_round_trips() {
        let dir = scratch("routine-places");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // The table does not exist until the first call creates it.
        let set = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-run-places/set",
            json!({"agentId": "agent-1", "routineId": "routine-1", "runIn": "thread"}),
        )
        .await;
        assert_eq!(set["result"]["status"], 200, "{set}");
        assert_eq!(
            set["result"]["body"],
            json!({"routineId": "routine-1", "runIn": "thread"}),
            "{set}"
        );

        let listed = rpc_frame(
            &ctx,
            "GET",
            "/v1/routine-run-places?agentId=agent-1",
            Value::Null,
        )
        .await;
        assert_eq!(listed["result"]["status"], 200, "{listed}");
        assert_eq!(
            listed["result"]["body"]["routines"],
            json!([{"routineId": "routine-1", "runIn": "thread"}]),
            "{listed}"
        );

        // A second set updates in place instead of duplicating the row.
        let updated = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-run-places/set",
            json!({"agentId": "agent-1", "routineId": "routine-1", "runIn": "chat"}),
        )
        .await;
        assert_eq!(updated["result"]["body"]["runIn"], "chat", "{updated}");
        let listed = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-run-places",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            listed["result"]["body"]["routines"],
            json!([{"routineId": "routine-1", "runIn": "chat"}]),
            "{listed}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
