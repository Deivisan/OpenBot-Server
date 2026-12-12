//! Shared fixtures for the RPC tests (moved verbatim from `rpc.rs`; CR-004 module split).

use super::*;
pub(super) use openbot_core::acp::Acp;
pub(super) use openbot_queue::worker::{run_queued_turn, QueuedTurn};

pub(super) fn scratch(prefix: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
    std::fs::create_dir_all(&dir).expect("create scratch dir");
    dir
}

pub(super) fn ctx_for(dir: &Path) -> Ctx {
    Ctx {
        acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
        workdir: dir.to_path_buf(),
        user_data: dir.to_path_buf(),
        turn: Arc::new(tokio::sync::Mutex::new(())),
        events: None,
        files: Arc::new(openbot_core::files::Store::new(dir)),
    }
}

pub(super) fn http_request(request_id: &str, method: &str, path: &str, body: Value) -> String {
    json!({
        "version": 2,
        "type": "request",
        "requestId": request_id,
        "operation": "http.request",
        "payload": {
            "method": method,
            "path": path,
            "body": body,
            "capabilities": ["capability-baseline-v1"],
        },
    })
    .to_string()
}

pub(super) fn only_rpc_frame(frames: &[(String, String)]) -> Value {
    let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
    assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
    serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
}

/// One scalar read off the scratch DB, as the text the old
/// `sqlite3` CLI call used to print (a bare `COUNT(*)` / `a|b`).
/// No `sqlite3` binary: it is not a declared dependency.
pub(super) fn db_query(dir: &Path, sql: &str) -> String {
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

pub(super) fn agent_fixture_db(dir: &Path) {
    let db = dir.join("openbot.db");
    let conn = rusqlite::Connection::open(&db).expect("open fixture db");
    conn.execute_batch(
            "CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_threads VALUES ('t-old','agent-old','Old',NULL,'2026-01-01T00:00:00.000Z',\
             '2026-01-01T00:00:00.000Z',0);\
             INSERT INTO projection_agents VALUES ('agent-old','t-old','opencode/old-model',\
             '2026-01-01T00:00:00.000Z',0,\
             '{\"id\":\"agent-old\",\"name\":\"Old\",\"title\":\"\",\"description\":\"\",\"notifications\":true,\"model\":\"opencode/old-model\",\"reasoningEffort\":\"medium\",\"threadId\":\"t-old\",\"workspacePath\":\"/tmp/old\",\"preview\":\"\",\"updatedAt\":null,\"avatarSeed\":\"old\",\"avatarHue\":null,\"avatarUrl\":null}',0);",
        )
        .expect("seed agent fixture");
}

/// Agent + main thread with two history messages + one open and
/// one archived task, for the context-compact routes.
pub(super) fn compact_fixture_db(dir: &Path, agent: &str) {
    let workspace = dir.join("Agents").join(agent);
    std::fs::create_dir_all(&workspace).expect("agent workspace");
    let agent_json = sql_lit(
        &json!({
            "id": agent, "name": "Compact", "threadId": "t-main", "model": "fake/model",
            "workspacePath": workspace,
        })
        .to_string(),
    );
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(&format!(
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
             INSERT INTO projection_agents VALUES ('{agent}','t-main','fake/model',\
             '2026-01-03T00:00:00.000Z',0,\
             {agent_json},0);\
             INSERT INTO projection_threads VALUES ('t-main','{agent}','Conversa',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',2);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-main','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{{\"id\":\"m-1\",\"text\":\"pergunta antiga marcador-handoff\"}}',1,NULL,NULL,NULL,NULL),\
             ('t-main','m-2',NULL,'assistant','completed',NULL,'2026-01-01T00:01:00.000Z',2,\
             '{{\"id\":\"m-2\",\"text\":\"resposta antiga\"}}',2,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_agent_threads VALUES \
             ('t-task','{agent}','task-1','user','Viva','user',NULL,NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,0,NULL,NULL,NULL,NULL),\
             ('t-arch','{agent}','task-2','user','Arquivada','user','completed',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z','2026-01-04T00:00:00.000Z',0,NULL,NULL,NULL,NULL);"
        ))
        .expect("seed compact fixture");
}

/// Poll until the agent's queue is empty (the background worker
/// finished the turn) — `POST .../messages` answers 202 queued at
/// once now (B5), so turn effects are observed after the drain.
pub(super) async fn wait_queue_drained(agent_id: &str) {
    for _ in 0..200 {
        let snapshot = queue_snapshot(agent_id).await;
        if snapshot["deliveries"]
            .as_array()
            .is_none_or(|deliveries| deliveries.is_empty())
        {
            return;
        }
        tokio::time::sleep(std::time::Duration::from_millis(50)).await;
    }
    panic!("queue for {agent_id} did not drain");
}

/// One compact-family round-trip with a fresh requestId (the
/// idempotency cache is process-wide).
pub(super) async fn compact_frame(ctx: &Ctx, path: &str, body: Value) -> Value {
    only_rpc_frame(
        &handle_text(
            ctx,
            "rpc",
            &http_request(&format!("compact-{}", new_uuid()), "POST", path, body),
        )
        .await,
    )
}

/// A Ctx whose ACP binary is the repo's fake agent (python),
/// logging every prompt to `dir/fake-agent.log`.
pub(super) fn ctx_with_fake_agent(dir: &Path) -> Ctx {
    let fake =
        PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../openbot-headlessd/tests/fake-agent.py");
    let script = dir.join("fake-acp-agent");
    std::fs::write(
        &script,
        format!(
            "#!/bin/sh\nexec env FAKE_AGENT_LOG={} python3 {} \"$@\"\n",
            dir.join("fake-agent.log").display(),
            fake.display()
        ),
    )
    .expect("write fake acp wrapper");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755))
            .expect("chmod fake acp wrapper");
    }
    Ctx {
        acp: Arc::new(Acp::new(script.to_string_lossy().to_string())),
        workdir: dir.to_path_buf(),
        user_data: dir.to_path_buf(),
        turn: Arc::new(tokio::sync::Mutex::new(())),
        events: None,
        files: Arc::new(openbot_core::files::Store::new(dir)),
    }
}

/// The user prompt text for each turn the fake agent received. A cold
/// session sends its developer instructions in a separate leading block.
pub(super) fn fake_agent_prompts(dir: &Path) -> Vec<String> {
    let log = std::fs::read_to_string(dir.join("fake-agent.log")).unwrap_or_default();
    log.lines()
        .filter_map(|line| line.strip_prefix("prompt "))
        .filter_map(|params| serde_json::from_str::<Value>(params).ok())
        .filter_map(|params| {
            params["prompt"]
                .as_array()?
                .iter()
                .filter_map(|block| block["text"].as_str())
                .find(|text| !text.starts_with("<openbot-developer-instructions>"))
                .map(str::to_string)
        })
        .collect()
}

pub(super) fn session_settings_fixture_db(dir: &Path) {
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
             '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);",
    )
    .expect("seed session settings fixture");
}

/// Seed one agent row (unique id per test: the queue and the
/// idempotency cache are process-wide).
pub(super) fn seed_dispatch_agent(dir: &Path, agent: &str) {
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(&format!(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('{agent}', 't-{agent}', 'opencode/x', NULL, 0, \
             '{{\"id\":\"{agent}\",\"provider\":\"opencode\",\"model\":\"opencode/x\",\
             \"threadId\":\"t-{agent}\",\"workspacePath\":\"/tmp/ws-{agent}\"}}', 0);"
    ))
    .expect("seed dispatch agent fixture");
}
