//! Conversation unread-from surface — `conversation-unread-from-v1`
//! (`POST /v1/conversations/unread-from`). Wire shape follows the codec in
//! `packages/contracts/src/team-protocol/conversation-unread-from-v1.ts`:
//! `{agentId, fromMessageId}` in and
//! `{unreadCount, firstUnreadMessageId, throughMessageId}` out, exactly those
//! three keys (`count`, `nullable(identifier)`, `nullable(identifier)`).
//!
//! The route answers the read state a chat would have with its cursor at
//! `fromMessageId`: `throughMessageId` is that cursor and `unreadCount` is
//! the number of messages strictly after it, so the triple is always
//! self-consistent ("read through C, everything after C unread").
//!
//! Source of truth is the same real projections the sibling read routes use:
//! `projection_thread_messages` ordered by the shared `PAGE_ORDER_KEY`
//! (group_start, group_first, group_id, turn_rank, created_at, ordinal,
//! message_id) inside the thread that holds the cursor, resolved through
//! `projection_threads` for the requested agent. "Unread" means exactly what
//! `agent-thread-reads-v1` counts in `src/threads.rs` (`thread_read_state`):
//! visible messages written by the agent, with thought rows, commentary and
//! empty text excluded. This route therefore never disagrees with the badge
//! the sidebar already shows from the stored read state.
//!
//! Honest fallbacks (the codec declares no 404 for any of them, so none is
//! invented):
//! * no `fromMessageId` in the request → the thread's stored read cursor
//!   (`projection_thread_reads.through_message_id`, newest row wins, the same
//!   one `thread_read_state` reads) is used instead; with no stored read
//!   state either, every agent message of the agent's current thread counts
//!   as unread (the "never read" state);
//! * a cursor (request or stored) whose message is gone from the
//!   projections, an agent with no thread, or a thread with no messages →
//!   the zero state (`unreadCount: 0`, both ids `null`) instead of inventing
//!   a boundary;
//! * an unknown agent still 404s (`agent_not_found`) like every other read
//!   route, and a missing/non-identifier/over-long (128 chars) `agentId` or
//!   `fromMessageId` 400s (`invalid_request`), matching the codec's
//!   `identifier` decoder.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on `mod unread_from`
//! in rpc.rs) so it can reuse the dispatch helpers (`sqlite_json_rows`,
//! `sql_lit`, `row_key_tuple`, `fetch_message_row`, `threads::require_agent`)
//! without widening their visibility.

use super::*;

/// Codec `count`: a non-negative safe integer. JSON numbers stop being exact
/// past 2^53-1, so a pathological projection is clamped instead of emitting
/// a value the client decoder would reject.
const SAFE_COUNT_MAX: i64 = 9_007_199_254_740_991;

/// Optional identifier field: absent/null → `None`, a valid identifier →
/// `Some`, anything else → 400 like the codec's `identifier` decoder.
fn optional_id(body: &Value, key: &str) -> Result<Option<String>, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(value)) if is_identifier(value) => Ok(Some(value.clone())),
        Some(_) => Err(invalid_request(&format!("{key} must be an identifier"))),
    }
}

/// The honest empty answer: no boundary, nothing unread.
fn zero_state() -> Value {
    read_state(None, 0, None)
}

/// The codec's response record, always carrying all three keys (a missing
/// key would fail the client's `fields(...)` decode).
fn read_state(through: Option<&str>, unread_count: i64, first_unread: Option<String>) -> Value {
    json!({
        "unreadCount": unread_count.min(SAFE_COUNT_MAX),
        "firstUnreadMessageId": first_unread,
        "throughMessageId": through,
    })
}

/// Thread of this agent that holds `message_id`, if any. Older threads stay
/// addressable (a stored read cursor may point into one), so the lookup is
/// not limited to the agent's current thread.
async fn cursor_thread(ctx: &Ctx, agent_id: &str, message_id: &str) -> Option<String> {
    let query = format!(
        "SELECT t.thread_id AS thread_id FROM projection_thread_messages m \
         JOIN projection_threads t ON t.thread_id = m.thread_id \
         WHERE t.agent_id = {} AND m.message_id = {} \
         ORDER BY t.updated_at DESC, t.thread_id ASC LIMIT 1;",
        sql_lit(agent_id),
        sql_lit(message_id)
    );
    sqlite_json_rows(ctx, &query)
        .await
        .ok()?
        .first()
        .and_then(|row| row.get("thread_id"))
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
}

/// Latest stored `through_message_id` of a thread (newest reads row wins).
/// Best-effort: an absent table reads as "no read state", which only widens
/// the unread window.
async fn stored_cursor(ctx: &Ctx, thread_id: &str) -> Option<String> {
    let query = format!(
        "SELECT through_message_id FROM projection_thread_reads \
         WHERE thread_id = {} ORDER BY updated_at DESC LIMIT 1;",
        sql_lit(thread_id)
    );
    sqlite_json_rows(ctx, &query)
        .await
        .ok()?
        .first()
        .and_then(|row| row.get("through_message_id"))
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
}

/// The agent's thread for a cursor-less request: the projection's own
/// `thread_id` when it still names one, else the newest thread the agent
/// owns.
async fn current_thread(ctx: &Ctx, agent_id: &str, hinted: Option<String>) -> Option<String> {
    if let Some(thread_id) = hinted.filter(|value| !value.is_empty()) {
        return Some(thread_id);
    }
    let query = format!(
        "SELECT thread_id FROM projection_threads WHERE agent_id = {} \
         ORDER BY updated_at DESC, thread_id ASC LIMIT 1;",
        sql_lit(agent_id)
    );
    sqlite_json_rows(ctx, &query)
        .await
        .ok()?
        .first()
        .and_then(|row| row.get("thread_id"))
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(str::to_string)
}

/// Unread count and first unread id of a thread, after `cursor` when one is
/// given (strictly greater in `PAGE_ORDER_KEY` order). The visibility
/// predicate mirrors `threads.rs::thread_read_state` so both read routes
/// report the same numbers.
async fn unread_after(
    ctx: &Ctx,
    thread_id: &str,
    cursor: Option<&Value>,
) -> Result<(i64, Option<String>), RpcError> {
    let mut condition = format!(
        "thread_id = {tid} AND author IN ('assistant', 'agent') \
         AND message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought' \
         AND COALESCE(json_extract(message_json, '$.text'), '') <> '' \
         AND COALESCE(item_type, '') != 'commentary'",
        tid = sql_lit(thread_id)
    );
    if let Some(row) = cursor {
        condition.push_str(&format!(
            " AND ({PAGE_ORDER_KEY}) > ({})",
            row_key_tuple(row)
        ));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT \
               (SELECT COUNT(*) FROM projection_thread_messages WHERE {condition}) AS unread_count, \
               (SELECT message_id FROM projection_thread_messages WHERE {condition} \
                ORDER BY {PAGE_ORDER_KEY} ASC LIMIT 1) AS first_unread;"
        ),
    )
    .await?;
    let (count, first) = match rows.first() {
        Some(row) => (
            row.get("unread_count").and_then(Value::as_i64).unwrap_or(0),
            row.get("first_unread")
                .and_then(Value::as_str)
                .filter(|value| !value.is_empty())
                .map(str::to_string),
        ),
        None => (0, None),
    };
    Ok((count, first))
}

/// `POST /v1/conversations/unread-from` `{agentId, fromMessageId?}` ->
/// `{unreadCount, firstUnreadMessageId, throughMessageId}`.
pub(super) async fn unread_from(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = threads::body_id(body, "agentId")?;
    let requested = optional_id(body, "fromMessageId")?;
    // The agent row still has to exist (404 otherwise); its thread is only a
    // hint for the cursor-less path.
    let hinted = threads::require_agent(ctx, &agent_id).await?;

    let thread_id = match requested.as_deref() {
        Some(message_id) => cursor_thread(ctx, &agent_id, message_id).await,
        None => current_thread(ctx, &agent_id, hinted).await,
    };
    let Some(thread_id) = thread_id else {
        return Ok(zero_state());
    };

    // The boundary: the requested cursor when the projections still hold it,
    // else the stored read cursor. Either one gone resets to the zero state,
    // the same "everything read" the sibling read route reports when its
    // cursor points at a deleted message.
    let (through, cursor_row) = match requested {
        Some(message_id) => match fetch_message_row(ctx, &thread_id, &message_id).await? {
            Some(row) => (Some(message_id), Some(row)),
            None => return Ok(zero_state()),
        },
        None => match stored_cursor(ctx, &thread_id).await {
            Some(cursor) => match fetch_message_row(ctx, &thread_id, &cursor).await? {
                Some(row) => (Some(cursor), Some(row)),
                None => return Ok(zero_state()),
            },
            // No cursor anywhere: the thread has never been read.
            None => (None, None),
        },
    };

    let (count, first) = unread_after(ctx, &thread_id, cursor_row.as_ref()).await?;
    Ok(read_state(through.as_deref(), count, first))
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
    async fn rpc_frame(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("unread-from-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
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

    fn sqlite(dir: &Path, sql: &str) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(sql)
            .status()
            .expect("sqlite3");
        assert!(status.success(), "sqlite3 script failed: {sql}");
    }

    /// `agent-1` owns `t-1` with three agent messages (`m-1`, `m-2`, `m-3`)
    /// and no stored read state; `agent-2` owns the empty thread `t-empty`.
    fn fixture_db(dir: &Path) {
        sqlite(
            dir,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, \
             message_id TEXT NOT NULL, turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, \
             item_type TEXT, created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, \
             message_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, \
             group_start TEXT, group_first INTEGER, group_id TEXT, turn_rank INTEGER, \
             PRIMARY KEY(thread_id, message_id));\
             CREATE TABLE projection_thread_reads (thread_id TEXT NOT NULL, \
             member_id TEXT NOT NULL, through_message_id TEXT, updated_at TEXT NOT NULL, \
             PRIMARY KEY(thread_id, member_id));\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);\
             INSERT INTO projection_agents VALUES ('agent-2','t-empty','opencode/x',\
             '2026-01-03T00:00:00.000Z',1,'{\"id\":\"agent-2\",\"threadId\":\"t-empty\"}',0);\
             INSERT INTO projection_threads VALUES ('t-1','agent-1','Conversa',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',3);\
             INSERT INTO projection_threads VALUES ('t-empty','agent-2','Vazia',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',0);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-1','m-1',NULL,'assistant','completed','final_answer',\
             '2026-01-01T00:00:00.000Z',1,'{\"id\":\"m-1\",\"text\":\"primeira\"}',1,\
             NULL,NULL,NULL,NULL),\
             ('t-1','m-2',NULL,'assistant','completed','final_answer',\
             '2026-01-01T00:01:00.000Z',2,'{\"id\":\"m-2\",\"text\":\"segunda\"}',2,\
             NULL,NULL,NULL,NULL),\
             ('t-1','m-3',NULL,'agent','completed','final_answer',\
             '2026-01-01T00:02:00.000Z',3,'{\"id\":\"m-3\",\"text\":\"terceira\"}',3,\
             NULL,NULL,NULL,NULL);",
        );
    }

    /// A cursor on the first message leaves the two after it unread.
    #[tokio::test]
    async fn a_cursor_on_the_first_message_counts_the_rest() {
        let dir = scratch("unread-from-cursor");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "/v1/conversations/unread-from",
            json!({"agentId": "agent-1", "fromMessageId": "m-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({
                "unreadCount": 2,
                "firstUnreadMessageId": "m-2",
                "throughMessageId": "m-1",
            }),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// No request cursor and no stored read state: everything is unread.
    #[tokio::test]
    async fn without_a_cursor_every_agent_message_is_unread() {
        let dir = scratch("unread-from-none");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "/v1/conversations/unread-from",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({
                "unreadCount": 3,
                "firstUnreadMessageId": "m-1",
                "throughMessageId": Value::Null,
            }),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A thread with no messages answers the honest zero state.
    #[tokio::test]
    async fn an_empty_thread_answers_zero() {
        let dir = scratch("unread-from-empty");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "/v1/conversations/unread-from",
            json!({"agentId": "agent-2"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({
                "unreadCount": 0,
                "firstUnreadMessageId": Value::Null,
                "throughMessageId": Value::Null,
            }),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// With no request cursor the stored read state is the boundary, so the
    /// route agrees with the sidebar badge.
    #[tokio::test]
    async fn the_stored_read_cursor_is_used_when_the_request_has_none() {
        let dir = scratch("unread-from-stored");
        fixture_db(&dir);
        sqlite(
            &dir,
            "INSERT INTO projection_thread_reads VALUES \
             ('t-1','local','m-1','2026-01-02T00:00:00.000Z');",
        );
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "/v1/conversations/unread-from",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({
                "unreadCount": 2,
                "firstUnreadMessageId": "m-2",
                "throughMessageId": "m-1",
            }),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Unknown agent is 404; a cursor that vanished from the projections and
    /// an invalid identifier are the documented 0 / 400 answers.
    #[tokio::test]
    async fn missing_agents_and_cursors_are_answered_honestly() {
        let dir = scratch("unread-from-missing");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let unknown_agent = rpc_frame(
            &ctx,
            "/v1/conversations/unread-from",
            json!({"agentId": "nope"}),
        )
        .await;
        assert_eq!(unknown_agent["error"]["status"], 404, "{unknown_agent}");

        let gone_cursor = rpc_frame(
            &ctx,
            "/v1/conversations/unread-from",
            json!({"agentId": "agent-1", "fromMessageId": "gone"}),
        )
        .await;
        assert_eq!(gone_cursor["result"]["status"], 200, "{gone_cursor}");
        assert_eq!(
            gone_cursor["result"]["body"],
            json!({
                "unreadCount": 0,
                "firstUnreadMessageId": Value::Null,
                "throughMessageId": Value::Null,
            }),
            "{gone_cursor}"
        );

        for body in [
            json!({"agentId": ""}),
            json!({}),
            json!({"agentId": "agent-1", "fromMessageId": "x".repeat(129)}),
            json!({"agentId": "agent-1", "fromMessageId": 7}),
        ] {
            let frame = rpc_frame(&ctx, "/v1/conversations/unread-from", body.clone()).await;
            assert_eq!(frame["error"]["status"], 400, "body {body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
