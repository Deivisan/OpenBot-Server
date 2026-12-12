//! HTTP-surface tests for openbot-core modules (threads, storage,
//! storage quotas), moved from openbot-core in the crate split.
//! They drive the real dispatcher via `crate::rpc::handle_text`, so
//! they must live in the crate that owns the dispatch: openbot-core
//! cannot dev-depend on openbot-rpc without duplicating its own
//! types (harness copy vs dependency copy, E0308).

#[cfg(test)]
mod threads_tests {
    use crate::rpc::handle_text;
    use openbot_core::acp::Acp;
    use openbot_core::*;
    use serde_json::{json, Value};
    use std::path::{Path, PathBuf};
    use std::sync::Arc;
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

    /// One scalar read off the scratch DB, as the text the old
    /// `sqlite3` CLI call used to print (a bare `COUNT(*)` / single value).
    /// No `sqlite3` binary: it is not a declared dependency.
    /// Shared with `delete_agent_tests` below.
    pub fn db_query(dir: &Path, sql: &str) -> String {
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

    /// Run a write-only SQL script (CREATE/INSERT) against the scratch DB.
    /// `db_query` is for single-scalar reads; statements with no result
    /// row go through here instead. Shared with `delete_agent_tests` below.
    pub fn db_exec(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(sql).expect("fixture exec");
    }

    /// Two threads for agent-1 (`t-1` current, `t-2` older), messages,
    /// pins and a read cursor at `m-1` on `t-1`.
    fn thread_fixture_db(dir: &Path) {
        db_exec(
            dir,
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
        );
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
    /// the connection runs without `foreign_keys`, so nothing cascades when
    /// the thread row goes: the deletes have to be explicit.
    pub fn agent_written_tables(dir: &Path, threads: &[&str]) {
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
        db_exec(dir, &sql);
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

    /// `agent-thread-unread-v1`: the same per-thread state, batched per
    /// agent, and an agent with no live thread is omitted.
    #[tokio::test]
    async fn thread_unread_batch_lists_every_agent_once() {
        let dir = scratch("threads-unread-batch");
        thread_fixture_db(&dir);
        db_exec(
            &dir,
            "INSERT INTO projection_agents VALUES ('agent-2','t-empty','opencode/x',\
             '2026-01-03T00:00:00.000Z',1,'{\"id\":\"agent-2\"}',0);",
        );
        let ctx = ctx_for(&dir);

        let listed = rpc_frame(&ctx, "POST", "/v1/agent-threads/unread", json!({})).await;
        assert_eq!(listed["result"]["status"], 200, "{listed}");
        let agents = listed["result"]["body"]["agents"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        assert_eq!(
            agents.len(),
            1,
            "an agent without live threads is omitted: {agents:?}"
        );
        assert_eq!(agents[0]["agentId"], "agent-1");
        let reads = agents[0]["reads"].as_array().expect("reads");
        let t1 = reads
            .iter()
            .find(|read| read["taskId"] == "t-1")
            .expect("t-1 read state");
        assert_eq!(t1["unreadCount"], 2, "{t1}");
        assert_eq!(t1["firstUnreadMessageId"], "m-2");
        assert_eq!(t1["throughMessageId"], "m-1");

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
        db_exec(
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

#[cfg(test)]
mod delete_agent_tests {
    use crate::rpc::handle_text;
    use openbot_core::acp::Acp;
    use openbot_core::*;
    use serde_json::{json, Value};
    use std::path::{Path, PathBuf};
    use std::sync::Arc;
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

    // Scalar reads and write-only scripts live in `threads_tests`
    // (single definition, shared by both test modules).
    use super::threads_tests::{db_exec, db_query};

    /// Agents A (`agent-a`/`t-a`) and B (`agent-b`/`t-b`), each with a
    /// message, a read, a pin, an attachment and a registry row. The
    /// schema mirrors `thread_fixture_db` plus `projection_attachments`
    /// (from `tests/remote-e2e.sh`); no `REFERENCES` anywhere, like the
    /// real projections.
    fn two_agent_fixture_db(dir: &Path) {
        db_exec(
            dir,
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
        );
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
        db_exec(
            &dir,
            "INSERT INTO projection_threads VALUES ('t-a2','agent-a','A2',NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',1);\
                 INSERT INTO projection_agent_threads VALUES \
                 ('t-a2','agent-a',NULL,'chat','A2','user',NULL,NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,1,\
                 NULL,NULL,NULL,NULL);",
        );
        super::threads_tests::agent_written_tables(&dir, &["t-a", "t-a2", "t-b"]);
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

#[cfg(test)]
mod storage_tests {
    use openbot_core::acp::Acp;
    use openbot_core::rpc_shared::is_identifier;
    use openbot_core::storage::*;
    use openbot_core::*;
    use serde_json::{json, Value};
    use std::fs;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!("{prefix}-{}-{nanos}", std::process::id()));
        fs::create_dir_all(&dir).expect("create scratch dir");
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

    fn http_request(request_id: &str, method: &str, path: &str, body: Value) -> String {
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

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    async fn rpc(ctx: &Ctx, id: &str, method: &str, path: &str, body: Value) -> Value {
        only_rpc_frame(
            &crate::rpc::handle_text(ctx, "rpc", &http_request(id, method, path, body)).await,
        )
    }

    fn breakdown_bytes(body: &Value, category: &str) -> u64 {
        body["breakdown"]
            .as_array()
            .expect("breakdown array")
            .iter()
            .find(|row| row["category"] == category)
            .unwrap_or_else(|| panic!("category {category} present"))["bytes"]
            .as_u64()
            .expect("bytes is a number")
    }

    fn write(path: &Path, bytes: usize) {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent).expect("parent dir");
        }
        fs::write(path, vec![b'x'; bytes]).expect("write file");
    }

    #[tokio::test]
    async fn usage_host_sums_db_staging_logs_and_lists_drafts() {
        let dir = scratch("storage-host");
        let ctx = ctx_for(&dir);
        write(&dir.join("openbot.db"), 100);
        write(&dir.join("attachment-drafts/att1/note.txt"), 10);
        write(&dir.join("file-transfers/stage1.part"), 7);
        write(&dir.join("logs/app.log"), 5);
        write(&dir.join("extra.txt"), 3);

        let frame = rpc(
            &ctx,
            "s1",
            "POST",
            "/v1/storage/usage",
            json!({"scope": "host"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["scope"], "host");
        assert!(body["agentId"].is_null());
        assert!(body["conversationId"].is_null());
        assert_eq!(body["truncated"], false);
        assert!(body["freeBytes"].as_u64().is_some_and(|n| n > 0), "{body}");
        assert_eq!(breakdown_bytes(body, "chats"), 100);
        assert_eq!(breakdown_bytes(body, "attachments"), 10);
        assert_eq!(breakdown_bytes(body, "caches"), 7);
        assert_eq!(breakdown_bytes(body, "logs"), 5);
        // workdir == user_data here: host subdirs/DB are not double-counted.
        assert_eq!(breakdown_bytes(body, "workspaces"), 3);

        let files = body["files"].as_array().expect("files array");
        assert_eq!(files.len(), 1, "{body}");
        assert_eq!(files[0]["id"], "att1");
        assert_eq!(files[0]["name"], "note.txt");
        assert_eq!(files[0]["size"], 10);
        assert_eq!(files[0]["status"], "available");
        assert_eq!(files[0]["deletable"], true);
        let _ = fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn usage_agent_scope_echoes_id_and_sums_agent_workdir() {
        let dir = scratch("storage-agent");
        let ctx = ctx_for(&dir);
        write(&dir.join("workspaces/agent-1/f.bin"), 42);
        write(&dir.join("file-transfers/stage.part"), 9);

        let frame = rpc(
            &ctx,
            "s2",
            "POST",
            "/v1/storage/usage",
            json!({"scope": "agent", "agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["scope"], "agent");
        assert_eq!(body["agentId"], "agent-1");
        assert!(body["conversationId"].is_null());
        assert_eq!(breakdown_bytes(body, "workspaces"), 42);
        let agents = body["agents"].as_array().expect("agents array");
        assert_eq!(agents.len(), 1);
        assert_eq!(agents[0]["agentId"], "agent-1");
        assert_eq!(agents[0]["bytes"], 42);
        assert_eq!(agents[0]["fileCount"], 1);

        // Agent scope without agentId is invalid (ipc-storage parse rule).
        let frame = rpc(
            &ctx,
            "s3",
            "POST",
            "/v1/storage/usage",
            json!({"scope": "agent"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request");
        assert_eq!(frame["error"]["status"], 400);
        let _ = fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn clear_only_empties_staging_and_logs_never_the_db() {
        let dir = scratch("storage-clear");
        let ctx = ctx_for(&dir);
        write(&dir.join("openbot.db"), 11);
        write(&dir.join("attachment-drafts/att9/keep.txt"), 4);
        write(&dir.join("file-transfers/stage.part"), 6);
        write(&dir.join("file-transfers/sub/nested.part"), 6);
        write(&dir.join("logs/app.log"), 5);

        let frame = rpc(
            &ctx,
            "c1",
            "POST",
            "/v1/storage/clear",
            json!({"category": "logs"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert!(!dir.join("logs/app.log").exists());
        assert!(dir.join("openbot.db").is_file());
        assert!(dir.join("file-transfers/stage.part").is_file());

        let frame = rpc(
            &ctx,
            "c2",
            "POST",
            "/v1/storage/clear",
            json!({"category": "caches"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert!(!dir.join("file-transfers/stage.part").exists());
        assert!(!dir.join("file-transfers/sub/nested.part").exists());
        // DB and user attachments survive a cache clear, byte for byte.
        assert_eq!(fs::read(dir.join("openbot.db")).unwrap().len(), 11);
        assert!(dir.join("attachment-drafts/att9/keep.txt").is_file());

        let frame = rpc(
            &ctx,
            "c3",
            "POST",
            "/v1/storage/clear",
            json!({"category": "attachments"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request");
        let _ = fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn delete_file_rejects_traversal_and_deletes_only_drafts() {
        let dir = scratch("storage-delete");
        let ctx = ctx_for(&dir);
        write(&dir.join("attachment-drafts/att1/note.txt"), 8);
        write(&dir.join("secret.txt"), 8);
        write(&dir.join("openbot.db"), 8);

        for (id, bad) in [
            ("d1", "../../etc/passwd"),
            ("d2", "/etc/passwd"),
            ("d3", "..\\..\\secret.txt"),
        ] {
            let frame = rpc(
                &ctx,
                id,
                "POST",
                "/v1/storage/delete-file",
                json!({"fileId": bad}),
            )
            .await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{bad}: {frame}");
            assert_eq!(frame["error"]["status"], 400);
        }
        assert!(dir.join("secret.txt").is_file());

        let frame = rpc(
            &ctx,
            "d4",
            "POST",
            "/v1/storage/delete-file",
            json!({"fileId": "att1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert!(!dir.join("attachment-drafts/att1").exists());
        assert!(dir.join("secret.txt").is_file());
        assert!(dir.join("openbot.db").is_file());

        let frame = rpc(
            &ctx,
            "d5",
            "POST",
            "/v1/storage/delete-file",
            json!({"fileId": "missing1"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "not_found");
        assert_eq!(frame["error"]["status"], 404);
        let _ = fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn disk_route_reports_free_and_total_bytes() {
        let dir = scratch("storage-disk");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "k1", "POST", "/v1/storage/disk", json!({})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        let free = body["freeBytes"].as_u64().expect("freeBytes is a number");
        let total = body["totalBytes"].as_u64().expect("totalBytes is a number");
        assert!(total >= free && free > 0, "{body}");
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn df_k_output_parses_and_bad_ids_fail() {
        let sample = "Filesystem     1K-blocks     Used Available Use% Mounted on\n\
                      /dev/sda1       10240000  2048000   8192000  20% /\n";
        let (free, total) = parse_df_k(sample);
        assert_eq!(free, Some(8_192_000 * 1024));
        assert_eq!(total, Some(10_240_000 * 1024));
        assert_eq!(parse_df_k("garbage\n"), (None, None));

        assert!(is_identifier("agent-1_X:y"));
        assert!(!is_identifier("../../etc/passwd"));
        assert!(!is_identifier("/etc/passwd"));
        assert!(!is_identifier(".."));
        assert!(!is_identifier("a/b"));
        assert!(!is_identifier(""));
    }

    #[tokio::test]
    async fn usage_after_spawn_blocking_keeps_the_same_json_shape() {
        let dir = scratch("storage-shape");
        let ctx = ctx_for(&dir);
        write(&dir.join("openbot.db"), 100);
        write(&dir.join("attachment-drafts/att1/note.txt"), 10);

        // Called directly (not via rpc) so this guards the async entry point
        // itself; the shape assertions below pin every contract field.
        let body = match usage(&ctx, &json!({"scope": "host"})).await {
            Ok(body) => body,
            Err(error) => panic!("usage answers: {} ({})", error.message, error.status),
        };
        let mut keys: Vec<&str> = body
            .as_object()
            .expect("object")
            .keys()
            .map(String::as_str)
            .collect();
        keys.sort_unstable();
        assert_eq!(
            keys,
            [
                "agentId",
                "agents",
                "breakdown",
                "conversationId",
                "conversations",
                "files",
                "freeBytes",
                "scannedAt",
                "scope",
                "truncated",
            ],
            "top-level keys unchanged: {body}"
        );
        assert_eq!(body["scope"], "host");
        assert!(body["agentId"].is_null());
        assert!(body["conversationId"].is_null());
        assert!(body["scannedAt"].as_str().is_some_and(|s| !s.is_empty()));
        assert!(body["freeBytes"].as_u64().is_some_and(|n| n > 0));
        assert!(body["conversations"]
            .as_array()
            .is_some_and(|c| c.is_empty()));
        assert_eq!(body["truncated"], false);
        let categories: Vec<&str> = body["breakdown"]
            .as_array()
            .expect("breakdown array")
            .iter()
            .map(|row| row["category"].as_str().expect("category"))
            .collect();
        assert_eq!(
            categories,
            [
                "workspaces",
                "attachments",
                "generated",
                "chats",
                "downloads",
                "caches",
                "runtimes",
                "logs",
            ]
        );
        for row in body["breakdown"].as_array().expect("breakdown array") {
            assert!(row["bytes"].is_number(), "{row}");
            assert!(row["removable"].is_boolean(), "{row}");
        }
        assert_eq!(body["agents"].as_array().expect("agents array").len(), 0);
        let files = body["files"].as_array().expect("files array");
        assert_eq!(files.len(), 1, "{body}");
        let mut file_keys: Vec<&str> = files[0]
            .as_object()
            .expect("file object")
            .keys()
            .map(String::as_str)
            .collect();
        file_keys.sort_unstable();
        assert_eq!(
            file_keys,
            [
                "agentId",
                "conversation",
                "createdAt",
                "deletable",
                "id",
                "kind",
                "messageId",
                "mimeType",
                "name",
                "previewKind",
                "previewUrl",
                "size",
                "source",
                "status",
            ],
            "file row keys unchanged: {body}"
        );
        assert_eq!(breakdown_bytes(&body, "chats"), 100);
        assert_eq!(breakdown_bytes(&body, "attachments"), 10);
        let _ = fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn usage_symlink_draft_pointing_outside_is_not_deletable() {
        let dir = scratch("storage-symlink");
        let ctx = ctx_for(&dir);
        let drafts = dir.join("attachment-drafts");
        write(&dir.join("outside/secret.txt"), 9);
        // `drafts/att9/note.txt` lexically satisfies the old check
        // (starts_with drafts + parent id att9) but resolves outside.
        fs::create_dir_all(drafts.join("att9")).expect("draft dir");
        std::os::unix::fs::symlink(dir.join("outside/secret.txt"), drafts.join("att9/note.txt"))
            .expect("symlink outside");
        let meta = json!({
            "id": "att9",
            "name": "note.txt",
            "size": 9,
            "mimeType": "text/plain",
            "createdAt": "2026-01-01T00:00:00.000Z",
            "path": drafts.join("att9/note.txt").to_string_lossy(),
        });
        write(&drafts.join("att9.json"), meta.to_string().len());
        fs::write(drafts.join("att9.json"), meta.to_string()).expect("metadata");

        // The helper is the exact gate `list_files` uses for metadata rows.
        assert!(!is_deletable_attachment(
            &drafts.join("att9/note.txt"),
            &drafts,
            "att9",
        ));
        write(&drafts.join("att9/real.txt"), 4);
        assert!(is_deletable_attachment(
            &drafts.join("att9/real.txt"),
            &drafts,
            "att9"
        ));
        assert!(!is_deletable_attachment(
            &drafts.join("att9/missing.txt"),
            &drafts,
            "att9",
        ));

        let frame = rpc(
            &ctx,
            "l1",
            "POST",
            "/v1/storage/usage",
            json!({"scope": "host"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        let files = body["files"].as_array().expect("files array");
        let row = files
            .iter()
            .find(|f| f["id"] == "att9")
            .unwrap_or_else(|| panic!("att9 listed: {body}"));
        assert_eq!(row["status"], "missing", "{row}");
        assert_eq!(row["deletable"], false, "{row}");
        let _ = fs::remove_dir_all(&dir);
    }
}

#[cfg(test)]
mod storage_quotas_tests {
    use openbot_core::acp::Acp;
    use openbot_core::storage::StorageError as SE;
    use openbot_core::storage_quotas::*;
    use openbot_core::*;
    use serde_json::{json, Value};
    use std::fs;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!("{prefix}-{}-{nanos}", std::process::id()));
        fs::create_dir_all(&dir).expect("create scratch dir");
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

    fn http_request(request_id: &str, method: &str, path: &str, body: Value) -> String {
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

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    async fn rpc(ctx: &Ctx, id: &str, method: &str, path: &str, body: Value) -> Value {
        only_rpc_frame(
            &crate::rpc::handle_text(ctx, "rpc", &http_request(id, method, path, body)).await,
        )
    }

    fn write(path: &Path, bytes: usize) {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent).expect("parent dir");
        }
        fs::write(path, vec![b'x'; bytes]).expect("write file");
    }

    /// Test 1 — round-trip shape: a read for the channel returns the codec
    /// response with the saved scan (`scannedAt`, `files`, `truncated`),
    /// and a repeat read returns the same rows (scan is stable, no quota
    /// state to drift).
    #[tokio::test]
    async fn quotas_channel_files_round_trip() {
        let dir = scratch("quotas-roundtrip");
        let ctx = ctx_for(&dir);
        write(&dir.join("attachment-drafts/chan1/note.txt"), 12);

        let first = rpc(
            &ctx,
            "q1",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1", "force": true}),
        )
        .await;
        assert_eq!(first["result"]["status"], 200, "{first}");
        let body = &first["result"]["body"];
        assert_eq!(body["channelId"], "chan1");
        assert_eq!(body["truncated"], false);
        assert!(body["scannedAt"].as_str().is_some_and(|s| !s.is_empty()));
        let files = body["files"].as_array().expect("files array");
        assert_eq!(files.len(), 1, "{body}");
        assert_eq!(files[0]["id"], "chan1");

        let second = rpc(
            &ctx,
            "q2",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1"}),
        )
        .await;
        assert_eq!(second["result"]["status"], 200, "{second}");
        assert_eq!(
            second["result"]["body"]["files"],
            first["result"]["body"]["files"]
        );
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 2 — invalid values: missing/invalid `channelId` (incl. traversal)
    /// and a non-boolean `force` are 400 `invalid_request`.
    #[tokio::test]
    async fn quotas_channel_files_rejects_invalid_input() {
        let dir = scratch("quotas-invalid");
        let ctx = ctx_for(&dir);

        for (id, body) in [
            ("q3", json!({})),
            ("q4", json!({"channelId": "../../etc/passwd"})),
            ("q5", json!({"channelId": "/etc/passwd"})),
            ("q6", json!({"channelId": "chan1", "force": "yes"})),
            ("q7", json!({"channelId": 42})),
        ] {
            let frame = rpc(&ctx, id, "POST", "/v1/storage/channel-files", body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400, "{frame}");
        }
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 3 — defaults without a 500: no drafts dir, no metadata file, and
    /// a corrupt metadata JSON all degrade to an empty scan (or the bare-dir
    /// rows), never an error.
    #[tokio::test]
    async fn quotas_channel_files_corrupt_metadata_falls_back_to_defaults() {
        let dir = scratch("quotas-corrupt");
        let ctx = ctx_for(&dir);

        // No attachment-drafts at all: empty, not an error.
        let frame = rpc(
            &ctx,
            "q8",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"]["files"].as_array().unwrap().len(),
            0
        );

        // Corrupt metadata: the bare-dir row still shows (store defaults),
        // and a garbage channelId field never matches a different channel.
        write(&dir.join("attachment-drafts/chan1/note.txt"), 5);
        fs::write(dir.join("attachment-drafts/chan1.json"), b"{not json").unwrap();
        let frame = rpc(
            &ctx,
            "q9",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let files = frame["result"]["body"]["files"].as_array().expect("files");
        assert_eq!(files.len(), 1, "{frame}");

        let frame = rpc(
            &ctx,
            "qa",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "other-chan"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"]["files"].as_array().unwrap().len(),
            0
        );
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 4 — real scan: a draft created in userData appears in the
    /// channel response with the codec enums and the real byte size, and a
    /// metadata-named channel membership is honored.
    #[tokio::test]
    async fn quotas_channel_files_uses_real_scan() {
        let dir = scratch("quotas-scan");
        let ctx = ctx_for(&dir);
        write(&dir.join("attachment-drafts/att9/report.pdf"), 34);
        let meta = json!({
            "id": "att9",
            "name": "report.pdf",
            "size": 34,
            "mimeType": "application/pdf",
            "createdAt": "2026-12-07T00:00:00.000Z",
            "path": dir.join("attachment-drafts/att9/report.pdf").to_string_lossy(),
            "channelId": "chan9",
        });
        fs::write(
            dir.join("attachment-drafts/att9.json"),
            serde_json::to_string(&meta).unwrap(),
        )
        .unwrap();

        let frame = rpc(
            &ctx,
            "qb",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan9"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        let files = body["files"].as_array().expect("files array");
        assert_eq!(files.len(), 1, "{body}");
        let file = &files[0];
        assert_eq!(file["id"], "att9");
        assert_eq!(file["name"], "report.pdf");
        assert_eq!(file["size"], 34);
        assert_eq!(file["mimeType"], "application/pdf");
        assert!(matches!(
            file["kind"].as_str(),
            Some(KIND_IMAGE) | Some(KIND_FILE)
        ));
        assert!(matches!(
            file["previewKind"].as_str(),
            Some(PREVIEW_IMAGE) | Some(PREVIEW_PDF) | Some(PREVIEW_TEXT) | Some(PREVIEW_NONE)
        ));
        assert!(matches!(
            file["source"].as_str(),
            Some(SOURCE_ATTACHMENT) | Some(SOURCE_GENERATED)
        ));
        assert!(matches!(
            file["status"].as_str(),
            Some(STATUS_AVAILABLE) | Some(STATUS_MISSING)
        ));
        assert_eq!(file["status"], STATUS_AVAILABLE);
        assert_eq!(file["deletable"], true);
        assert!(file["agentId"].is_null());
        assert!(file["conversation"].is_null());
        assert!(file["messageId"].is_null());
        let _ = fs::remove_dir_all(&dir);
    }

    /// Direct-handler defaults: empty body object is a 400, and an unknown
    /// channel on an empty store returns the empty codec shape.
    #[test]
    fn quotas_handler_defaults_without_panicking() {
        let dir = scratch("quotas-direct");
        let ctx = ctx_for(&dir);
        let err: SE = channel_files_route(&ctx, &json!({})).unwrap_err();
        assert_eq!(err.status, 400);
        let ok = match channel_files_route(&ctx, &json!({"channelId": "chan-missing"})) {
            Ok(value) => value,
            Err(err) => panic!("expected ok, got {}: {}", err.code, err.message),
        };
        assert_eq!(ok["channelId"], "chan-missing");
        assert_eq!(ok["files"].as_array().unwrap().len(), 0);
        assert_eq!(ok["truncated"], false);
        let _ = fs::remove_dir_all(&dir);
    }
}
