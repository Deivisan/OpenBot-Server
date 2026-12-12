//! Chat history (`chat-history-v1`): the agent delete is real, the channel
//! routes are an honest 404.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/chat-history-v1.ts`
//! (`CHAT_HISTORY_ROUTES` / `CHAT_HISTORY_CODECS`): every route takes one
//! `identifier` (1..128 chars) and answers `{}` on success. What this host
//! can and cannot do:
//!
//! * `POST /v1/agent-history/delete` `{agentId}` / `{agentId, taskId}` is
//!   **real**. The history lives in the thread projections, so the delete is
//!   the same one `agent-threads/delete` performs (`threads::delete_thread`):
//!   messages, pins, read cursors, turns, activities, provider sessions and
//!   attachments of the thread are removed in its transaction.
//!   - With `taskId` (an extra key the codec tolerates: `fields` decodes the
//!     required `agentId` and ignores unknown keys), only that task/thread
//!     goes away; a `taskId` that is not this agent's thread 404s.
//!   - With `agentId` alone every thread the agent owns is deleted, because in
//!     this projection tasks *are* threads (`projection_agent_threads`, see
//!     `threads::delete_thread`). The agent row itself survives: removing an
//!     agent is `DELETE /v1/agents/{id}` → `threads::delete_agent`, a
//!     different route with a different meaning, and the app calls this one to
//!     clear a conversation without losing the agent. `delete_thread` rotates
//!     a fresh empty thread in when the current one goes, so the agent never
//!     ends up thread-less or unusable.
//! * `POST /v1/channels/context/clear`, `/v1/channels/context/compact` and
//!   `/v1/channels/history/delete` are **404 `not_found`**. The desktop
//!   compact (`AgentService.compactChannelContext`) compacts each
//!   member's per-(channel, agent) context-thread session; this host
//!   keeps no such context threads (see `channels.rs`), so there is no
//!   channel context to compact — and `compact-availability` therefore
//!   answers `false` always (`channel_extras.rs`). Answering 200 here
//!   would claim work that never happened.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! and the shared thread deletes.

use openbot_core::threads::{body_id, require_agent};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Page size cap shared by the thread listings; the delete walks at most this
/// many thread rows per agent, like `threads::live_threads`.
const HISTORY_THREAD_CAP: usize = 1000;

/// `POST /v1/agent-history/delete` `{agentId[, taskId]}` -> `{}`.
///
/// `agentId` is validated before anything is touched (invalid or missing ->
/// 400 `invalid_request`, unknown agent -> 404 `agent_not_found`). A
/// `taskId` narrows the delete to that one task; without it the whole
/// history of the agent is deleted and the agent is left on a fresh thread.
pub async fn delete_agent_history(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    // `taskId` is optional: the codec request only carries `agentId`, and the
    // extra key is accepted when a caller wants a single task cleared.
    if let Some(raw) = body.get("taskId") {
        let task_id = raw
            .as_str()
            .filter(|id| is_identifier(id))
            .ok_or_else(|| invalid_request("taskId is invalid"))?;
        // `delete_thread` re-checks that the agent exists and that the task
        // belongs to it, and answers the `{}` this codec expects.
        return threads::delete_thread(ctx, &json!({"agentId": agent_id, "taskId": task_id})).await;
    }
    // Agent-wide delete: unknown agent 404s here; a known agent with no
    // thread rows already has no history and answers `{}`.
    let current = require_agent(ctx, &agent_id).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id FROM projection_threads WHERE agent_id = {} \
             ORDER BY updated_at ASC, thread_id ASC LIMIT {};",
            sql_lit(&agent_id),
            HISTORY_THREAD_CAP
        ),
    )
    .await?;
    let mut thread_ids = rows
        .iter()
        .filter_map(|row| row.get("thread_id").and_then(Value::as_str))
        .map(str::to_string)
        .collect::<Vec<_>>();
    // Delete the current thread last: it is the only one whose removal can
    // rotate a new thread in, and doing it after the rest keeps the rotation
    // from repointing the agent across threads that are about to go anyway.
    if let Some(current_id) = current.as_deref() {
        if let Some(index) = thread_ids.iter().position(|id| id == current_id) {
            let id = thread_ids.remove(index);
            thread_ids.push(id);
        }
    }
    for thread_id in thread_ids {
        threads::delete_thread(ctx, &json!({"agentId": agent_id, "taskId": thread_id})).await?;
    }
    Ok(json!({}))
}

/// The original user prompt a turn retry must re-run, or `None` when
/// there is nothing retryable.
///
/// Bun parity (`AgentService.retryTurn`): a retry is keyed by the
/// failed turn and requeues that turn's *original user delivery*; when
/// no failed delivery exists it fails with
/// `error.agent.retryUnavailable` ("This turn cannot be retried now.").
/// This helper is the selection half for the Rust host, whose
/// `retry-turn` route lives in `rpc.rs` (outside this lane): the
/// integrator must call this instead of scanning for the last
/// user-or-agent message — after a successful reply that scan picks
/// the agent's own response and re-sends it as the prompt.
///
/// Rules: only `author == "user"` messages with non-empty text are
/// candidates, ever; when `turn_id` is given the candidate must carry
/// that `turnId` (or be that message id), so a retry for an old failed
/// turn cannot silently re-run a newer prompt; without `turn_id` the
/// last user message wins. Returns `{text, messageId, turnId}`.
pub fn retry_prompt(messages: &[Value], turn_id: Option<&str>) -> Option<Value> {
    messages
        .iter()
        .rev()
        .find(|message| {
            if message.get("author").and_then(Value::as_str) != Some("user") {
                return false;
            }
            if message
                .get("text")
                .and_then(Value::as_str)
                .is_none_or(|text| text.trim().is_empty())
            {
                return false;
            }
            match turn_id {
                None => true,
                Some(turn_id) => {
                    message.get("turnId").and_then(Value::as_str) == Some(turn_id)
                        || message.get("id").and_then(Value::as_str) == Some(turn_id)
                }
            }
        })
        .map(|message| {
            json!({
                "text": message.get("text").and_then(Value::as_str).unwrap_or(""),
                "messageId": message.get("id").cloned().unwrap_or(Value::Null),
                "turnId": message.get("turnId").cloned().unwrap_or(Value::Null),
            })
        })
}

/// Idempotency claims for turn retries, keyed by `(agentId, turnId)`:
/// the first claim wins, a duplicate retry for the same failed turn
/// (double tap, client retry after a lost response) is refused instead
/// of re-running the prompt twice. Bounded FIFO, in-memory like the
/// channel `operationId` receipts. The `rpc.rs` integrator claims
/// before dispatching `send_chat` and answers a refused claim with
/// the Bun's retry-unavailable error; a claim is only recorded once
/// `retry_prompt` found the original prompt.
const RETRY_CLAIMS_LIMIT: usize = 1_000;

type RetryKey = (String, String);
type RetryClaims = (
    std::collections::HashSet<RetryKey>,
    std::collections::VecDeque<RetryKey>,
);
static RETRY_CLAIMS: std::sync::OnceLock<std::sync::Mutex<RetryClaims>> =
    std::sync::OnceLock::new();

/// Claims `(agent_id, turn_id)` for one retry dispatch. `true` for the
/// first claim, `false` for every duplicate.
pub fn claim_retry(agent_id: &str, turn_id: &str) -> bool {
    let claims = RETRY_CLAIMS.get_or_init(|| std::sync::Mutex::new(Default::default()));
    let Ok(mut guard) = claims.lock() else {
        return false;
    };
    let key = (agent_id.to_string(), turn_id.to_string());
    if guard.0.contains(&key) {
        return false;
    }
    guard.0.insert(key.clone());
    guard.1.push_back(key);
    while guard.0.len() > RETRY_CLAIMS_LIMIT {
        let Some(oldest) = guard.1.pop_front() else {
            break;
        };
        guard.0.remove(&oldest);
    }
    true
}

/// Channel history routes of the same codec: **always** 404. The `channelId`
/// is validated first so a malformed body still 400s, but there is no channel
/// store on this host, so no request can name a channel that exists here.
pub fn channel_history_unsupported(body: &Value) -> RpcError {
    match body_id(body, "channelId") {
        Ok(_) => RpcError::new("not_found", "this host keeps no channel history", 404),
        Err(error) => error,
    }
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

    /// One `http.request` round-trip with a fresh requestId (the idempotency
    /// cache is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("chat-history-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1", "chat-history-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(key, _)| key == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn sqlite_scalar(dir: &Path, sql: &str) -> String {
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

    /// agent-1 with the current thread `t-1` (three messages, one pin, one
    /// read cursor), an older thread `t-2` (two messages, one pin) and the
    /// registry rows that make them tasks.
    fn history_fixture(dir: &Path) {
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
             CREATE TABLE projection_turns (thread_id TEXT NOT NULL, turn_id TEXT NOT NULL, \
             turn_json TEXT NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY(thread_id, turn_id));\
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
             ('t-2','x-1',NULL,'user','completed',NULL,'2025-12-01T00:00:00.000Z',1,\
             '{\"id\":\"x-1\",\"text\":\"antes\"}',1,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_pinned_thread_messages VALUES \
             ('t-1','m-2','2026-01-02T00:00:00.000Z','person',NULL,NULL),\
             ('t-2','x-1','2025-12-03T00:00:00.000Z','person',NULL,NULL);\
             INSERT INTO projection_thread_reads VALUES \
             ('t-1','local','m-1','2026-01-02T00:00:00.000Z');\
             INSERT INTO projection_agent_threads VALUES ('t-1','agent-1','task-1','user',\
             'Conversa','user',NULL,NULL,'2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',\
             NULL,3,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_agent_threads VALUES ('t-2','agent-1','task-2','user',\
             'Antiga','user',NULL,NULL,'2025-12-01T00:00:00.000Z','2025-12-02T00:00:00.000Z',\
             NULL,2,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_turns VALUES ('t-1','turn-1','{}','2026-01-01T00:00:00.000Z');",
        )
        .expect("history fixture");
    }

    #[tokio::test]
    async fn task_delete_removes_the_thread_rows_and_keeps_the_agent() {
        let dir = scratch("chat-history-task");
        history_fixture(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "/v1/agent-history/delete",
            json!({"agentId": "agent-1", "taskId": "task-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], json!({}), "{frame}");
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_threads WHERE thread_id = 't-1';"
            ),
            "0"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-1';"
            ),
            "0"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_pinned_thread_messages WHERE thread_id = 't-1';"
            ),
            "0"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_agent_threads WHERE thread_id = 't-1';"
            ),
            "0"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_turns WHERE thread_id = 't-1';"
            ),
            "0"
        );
        // The other thread and the agent itself are untouched.
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = 't-2';"
            ),
            "1"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_agents WHERE agent_id = 'agent-1';"
            ),
            "1"
        );
        // The other live thread is kept and becomes current: no rotation.
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT thread_id FROM projection_agents WHERE agent_id = 'agent-1';"
            ),
            "t-2"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_delete_clears_all_history_and_keeps_the_agent_row() {
        let dir = scratch("chat-history-agent");
        history_fixture(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "/v1/agent-history/delete",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            sqlite_scalar(&dir, "SELECT COUNT(*) FROM projection_thread_messages;"),
            "0"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_pinned_thread_messages;"
            ),
            "0"
        );
        assert_eq!(
            sqlite_scalar(&dir, "SELECT COUNT(*) FROM projection_thread_reads;"),
            "0"
        );
        assert_eq!(
            sqlite_scalar(&dir, "SELECT COUNT(*) FROM projection_agent_threads;"),
            "0"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_agents WHERE agent_id = 'agent-1';"
            ),
            "1"
        );
        // Exactly one live thread is rotated in for the agent.
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM projection_threads WHERE agent_id = 'agent-1';"
            ),
            "1"
        );

        // An unknown agent 404s and touches nothing.
        let frame = rpc_frame(
            &ctx,
            "/v1/agent-history/delete",
            json!({"agentId": "agent-none"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert_eq!(
            sqlite_scalar(&dir, "SELECT COUNT(*) FROM projection_threads;"),
            "1"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_routes_are_an_honest_404() {
        let dir = scratch("chat-history-channel");
        history_fixture(&dir);
        let ctx = ctx_for(&dir);

        for path in [
            "/v1/channels/context/clear",
            "/v1/channels/context/compact",
            "/v1/channels/history/delete",
        ] {
            let frame = rpc_frame(&ctx, path, json!({"channelId": "c-1"})).await;
            assert_eq!(frame["error"]["code"], "not_found", "{path}: {frame}");
            assert_eq!(frame["error"]["status"], 404, "{path}: {frame}");
            assert!(
                frame.get("result").is_none(),
                "{path} must not claim success: {frame}"
            );
        }
        // Nothing was deleted behind the 404.
        assert_eq!(
            sqlite_scalar(&dir, "SELECT COUNT(*) FROM projection_thread_messages;"),
            "3"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn invalid_bodies_are_400_and_delete_nothing() {
        let dir = scratch("chat-history-bad");
        history_fixture(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            ("/v1/agent-history/delete", json!({})),
            ("/v1/agent-history/delete", json!({"agentId": ""})),
            (
                "/v1/agent-history/delete",
                json!({"agentId": "agent-1", "taskId": 42}),
            ),
            ("/v1/channels/context/clear", json!({})),
            ("/v1/channels/context/compact", json!({"channelId": ""})),
            ("/v1/channels/history/delete", json!({"channelId": 7})),
        ] {
            let frame = rpc_frame(&ctx, path, body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400, "{frame}");
        }
        assert_eq!(
            sqlite_scalar(&dir, "SELECT COUNT(*) FROM projection_thread_messages;"),
            "3"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Retry never re-sends the agent's reply: only the original user
    /// prompt of the named turn is selected, and a duplicate claim for
    /// the same (agent, turn) is refused.
    #[test]
    fn retry_prompt_selects_the_original_user_message_only() {
        let messages = vec![
            json!({"id": "m-1", "author": "user", "text": "pergunta original", "turnId": "turn-1"}),
            json!({"id": "m-2", "author": "agent", "text": "resposta do agente", "turnId": "turn-1"}),
            json!({"id": "m-3", "author": "user", "text": "outra pergunta", "turnId": "turn-2"}),
            json!({"id": "m-4", "author": "assistant", "text": "outra resposta", "turnId": "turn-2"}),
        ];
        let retry = retry_prompt(&messages, Some("turn-1")).expect("original prompt");
        assert_eq!(retry["text"], "pergunta original");
        assert_eq!(retry["messageId"], "m-1");
        // No turn named: last user message, still never an agent reply.
        let retry = retry_prompt(&messages, None).expect("last user prompt");
        assert_eq!(retry["text"], "outra pergunta");
        // Unknown turn / agent-only history: nothing retryable.
        assert!(retry_prompt(&messages, Some("turn-404")).is_none());
        assert!(retry_prompt(&messages[1..2], None).is_none());
        assert!(retry_prompt(&[], None).is_none());

        let agent = format!("agent-{}", new_uuid());
        assert!(claim_retry(&agent, "turn-1"), "first claim wins");
        assert!(!claim_retry(&agent, "turn-1"), "duplicate claim refused");
        assert!(claim_retry(&agent, "turn-2"), "another turn may retry");
        assert!(claim_retry("agent-other", "turn-1"), "claims are per agent");
    }
}
