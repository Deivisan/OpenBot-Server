//! Thread send surfaces: `agent-thread-replies-v1`
//! (`POST /v1/agent-threads/send-reply`) and `agent-thread-files-v1`
//! (`POST /v1/agent-threads/{start-with-files,send-with-files}`).
//!
//! Wire shapes follow the codecs in
//! `packages/contracts/src/team-protocol/agent-thread-replies-v1.ts` and
//! `agent-thread-files-v1.ts`: `text` may be empty when at least one
//! attachment draft is present (the first draft name becomes the task
//! title — that rule lives in `tasks::body_text_or_draft_title`), at most
//! `AGENT_THREAD_FILES_LIMIT` (10) drafts per message, and
//! `replyToMessageId` must name a message of the same thread (404 when it
//! does not).
//!
//! The routes are deliberately thin: validate here, then delegate to
//! `tasks::start` / `tasks::send`, which own the thread/turn path (one
//! turn per message, queue included) and return the same receipt the
//! `agent-tasks` routes return. There is exactly one implementation of a
//! task turn; these routes must not fork it.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on `mod
//! thread_send` in rpc.rs) so it can reuse `is_identifier`,
//! `invalid_request` and `fetch_message_row` without widening their
//! visibility.

use openbot_core::tasks;
use openbot_core::threads;
use openbot_core::*;
use openbot_features_a::tasks;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;

/// `AGENT_THREAD_FILES_LIMIT` in the codec.
const FILES_LIMIT: usize = 10;

/// The `attachmentDraftIds` list: at most 10 contract identifiers.
fn draft_ids(body: &Value) -> Result<Vec<String>, RpcError> {
    let Some(items) = body.get("attachmentDraftIds").and_then(Value::as_array) else {
        return Ok(Vec::new());
    };
    if items.len() > FILES_LIMIT {
        return Err(invalid_request("too many attachment drafts"));
    }
    let mut ids = Vec::new();
    for item in items {
        let id = item
            .as_str()
            .filter(|id| is_identifier(id))
            .ok_or_else(|| invalid_request("invalid attachment draft"))?;
        ids.push(id.to_string());
    }
    Ok(ids)
}

/// The codec rejects a message that carries neither text nor files.
fn require_text_or_drafts(body: &Value, drafts: &[String]) -> Result<(), RpcError> {
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim();
    if text.is_empty() && drafts.is_empty() {
        return Err(invalid_request("text or attachment drafts are required"));
    }
    Ok(())
}

/// `POST /v1/agent-threads/start-with-files` `{agentId, text,
/// attachmentDraftIds, clientMessageId?}` -> the new task object (same
/// shape as `agent-tasks/start`).
pub async fn start_with_files(
    ctx: &Ctx,
    body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let drafts = draft_ids(body)?;
    require_text_or_drafts(body, &drafts)?;
    tasks::start(ctx, body).await
}

/// `POST /v1/agent-threads/send-with-files` `{agentId, taskId, text,
/// attachmentDraftIds, clientMessageId?}` -> the queued receipt (same
/// shape as `agent-tasks/send`).
pub async fn send_with_files(
    ctx: &Ctx,
    body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let drafts = draft_ids(body)?;
    require_text_or_drafts(body, &drafts)?;
    tasks::send(ctx, body).await
}

/// `POST /v1/agent-threads/send-reply` `{agentId, taskId, text,
/// attachmentDraftIds, replyToMessageId, clientMessageId?}` -> the queued
/// receipt. The reply target must already exist in the task's thread;
/// an unknown id is an honest 404 (never a silently detached message).
pub async fn send_reply(
    ctx: &Ctx,
    body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let agent_id = threads::body_id(body, "agentId")?;
    let task_id = threads::body_id(body, "taskId")?;
    let reply_to = threads::body_id(body, "replyToMessageId")?;
    let drafts = draft_ids(body)?;
    require_text_or_drafts(body, &drafts)?;
    let thread_id = threads::resolve_task_thread(ctx, &agent_id, &task_id, None).await?;
    if fetch_message_row(ctx, &thread_id, &reply_to)
        .await?
        .is_none()
    {
        return Err(RpcError::new("not_found", "reply message not found", 404));
    }
    tasks::send(ctx, body).await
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
            "requestId": format!("thread-send-{}", new_uuid()),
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

    /// One agent (`agent-1`) pointed at thread `t-1` (task `task-1`) that
    /// already holds message `m-1`.
    fn fixture_db(dir: &Path) {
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
                 '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',1);\
                 INSERT INTO projection_threads VALUES ('t-1','agent-1','Viva',NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',1);\
                 INSERT INTO projection_thread_messages VALUES \
                 ('t-1','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
                 '{\"id\":\"m-1\",\"text\":\"oi\"}',1,NULL,NULL,NULL,NULL);\
                 INSERT INTO projection_agent_threads VALUES \
                 ('t-1','agent-1','task-1','user','Viva','user',NULL,NULL,\
                 '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,1,NULL,NULL,NULL,NULL);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "thread-send fixture");
    }

    fn draft(ctx: &Ctx, dir: &Path, name: &str) -> String {
        let path = dir.join(format!("staged-{name}"));
        std::fs::write(&path, b"hello").expect("write draft payload");
        let staged = openbot_core::files::Staged {
            path,
            name: name.to_string(),
            mime: "text/plain".to_string(),
            size: 5,
        };
        let saved = ctx
            .files
            .save_attachment(&staged, Some(name), Some("text/plain"))
            .expect("save draft");
        saved["id"].as_str().expect("draft id").to_string()
    }

    #[tokio::test]
    async fn send_reply_rejects_an_unknown_reply_target() {
        let dir = scratch("thread-send-reply-404");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/send-reply",
            json!({
                "agentId": "agent-1",
                "taskId": "task-1",
                "text": "oi",
                "attachmentDraftIds": [],
                "replyToMessageId": "m-unknown",
            }),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "not_found", "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn files_routes_reject_more_than_ten_drafts() {
        let dir = scratch("thread-send-drafts-limit");
        let ctx = ctx_for(&dir);
        let ids: Vec<String> = (0..11).map(|n| format!("draft-{n}")).collect();
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/start-with-files",
            json!({"agentId": "agent-1", "text": "oi", "attachmentDraftIds": ids}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn files_routes_require_text_or_drafts() {
        let dir = scratch("thread-send-empty");
        let ctx = ctx_for(&dir);
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/send-with-files",
            json!({"agentId": "agent-1", "taskId": "task-1", "text": "   "}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn start_with_files_titles_the_task_from_the_first_draft() {
        let dir = scratch("thread-send-title");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let id = draft(&ctx, &dir, "report.pdf");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-threads/start-with-files",
            json!({"agentId": "agent-1", "text": "", "attachmentDraftIds": [id]}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"]["title"], "report.pdf", "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
