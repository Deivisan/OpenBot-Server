//! Thread message search — `thread-message-search-v1`
//! (`POST /v1/messages/search-threads`).
//!
//! Wire shape follows the codec in
//! `packages/contracts/src/team-protocol/thread-message-search-v1.ts`:
//! `{query, agentId, cursor, limit?}` in, `{results: [{agentId, message,
//! taskId}], total, nextCursor}` out, where `message` is the same
//! `ConversationMessage` the chat pages serve and `taskId` is the thread's
//! task (`COALESCE(legacy_task_id, thread_id)`; null when the thread has no
//! task row).
//!
//! Matching mirrors the fork's `searchConversationMessages` with
//! `includeSideThreads = true` (`conversation-message-search.ts`): the query
//! is trimmed, whitespace-collapsed and lowercased, then matched against
//! `LOWER(json_extract(message_json, '$.text'))` with the event/routine
//! noise of the projection filtered out and archived side threads plus
//! channel threads skipped. There is no FTS here, so a multi-term query
//! pre-filters on the longest term and the whitespace collapse is applied in
//! Rust over the candidates (the `sqlite3` CLI has no
//! `openbot_collapse_whitespace`). `%`, `_` and `\` are escaped in the LIKE
//! pattern.
//!
//! Ordering is `created_at DESC, ordinal DESC, message_id DESC`; `total` is
//! the number of matches and the page is a `LIMIT`/`OFFSET` slice addressed
//! by the same base64url cursor as `file_search.rs`
//! (`{version: 1, offset: <n>}`). A page whose JSON would exceed the 2 MiB
//! frame budget drops results from the end and points the cursor at the last
//! kept one, like Bun's `searchPageWithinFrame`.
//!
//! Module of the `openbot-features-b` crate; it reuses `sqlite_json_rows`,
//! `invalid_request`, `is_identifier` and `MAX_JSON_FRAME_BYTES`.

use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine as _};

use openbot_core::threads;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `THREAD_MESSAGE_SEARCH_PAGE_LIMIT` in the codec.
const PAGE_LIMIT: usize = 100;
/// `DEFAULT_PAGE_SIZE` in the Bun route.
const DEFAULT_LIMIT: usize = 50;
/// `QUERY_LIMIT` in the codec.
const QUERY_LIMIT: usize = 100_000;
/// `CURSOR_LIMIT` in the codec.
const CURSOR_LIMIT: usize = 512;
/// Text bound shared with the chat projections.
const TEXT_LIMIT: usize = 50_000;
/// `createdAt` bound of `isConversationMessage`.
const CREATED_AT_LIMIT: usize = 160;
/// The only keys the codec's request decoder accepts.
const REQUEST_KEYS: [&str; 4] = ["query", "agentId", "cursor", "limit"];

/// Decoded request body.
struct Request {
    /// Trimmed, whitespace-collapsed, lowercased query.
    normalized: String,
    agent_id: Option<String>,
    offset: usize,
    limit: usize,
}

/// One matching message before paging.
struct Candidate {
    agent_id: String,
    task_id: Option<String>,
    message: Value,
}

/// `POST /v1/messages/search-threads`.
pub async fn search(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let request = Request::parse(body)?;
    // Old hosts may lack the side-thread and channel tables: a missing table
    // only drops its exclusion instead of failing the whole read.
    let tables = threads::existing_tables(
        ctx,
        &["projection_channel_contexts", "projection_agent_threads"],
    )
    .await;
    let sql = candidates_sql(&request, &tables);
    let rows = sqlite_json_rows(ctx, &sql).await.unwrap_or_default();
    let candidates: Vec<Candidate> = rows
        .iter()
        .filter_map(|row| Candidate::from_row(row, &request.normalized))
        .collect();
    let total = candidates.len();
    let page: Vec<Value> = candidates
        .into_iter()
        .skip(request.offset)
        .take(request.limit)
        .map(|candidate| {
            json!({
                "agentId": candidate.agent_id,
                "message": candidate.message,
                "taskId": candidate.task_id,
            })
        })
        .collect();
    Ok(fit_frame(total, request.offset, page))
}

impl Request {
    fn parse(body: &Value) -> Result<Self, RpcError> {
        let object = body
            .as_object()
            .ok_or_else(|| invalid_request("request body must be an object"))?;
        if let Some(key) = object
            .keys()
            .find(|key| !REQUEST_KEYS.contains(&key.as_str()))
        {
            return Err(invalid_request(&format!("unknown request key {key}")));
        }
        let query = match object.get("query") {
            Some(Value::String(text)) => text.as_str(),
            None => "",
            Some(_) => return Err(invalid_request("query must be a string")),
        };
        if utf16_len(query) > QUERY_LIMIT {
            return Err(invalid_request("query is too long"));
        }
        let normalized = normalize(query);
        if normalized.is_empty() {
            return Err(invalid_request("query is required"));
        }
        let agent_id = match object.get("agentId") {
            None | Some(Value::Null) => None,
            Some(Value::String(id)) if is_identifier(id) => Some(id.clone()),
            Some(_) => return Err(invalid_request("agentId is invalid")),
        };
        let offset = request_offset(object)?;
        let limit = request_limit(object)?;
        Ok(Self {
            normalized,
            agent_id,
            offset,
            limit,
        })
    }
}

impl Candidate {
    /// Projects one row to the wire message, or `None` when it is not a
    /// conversation message the app would accept (thought step, unknown
    /// author, malformed JSON) or when the collapsed text does not hold the
    /// query — the Rust side of the multi-term collapse.
    fn from_row(row: &Value, needle: &str) -> Option<Self> {
        let agent_id = row.get("agent_id").and_then(Value::as_str)?;
        if !is_identifier(agent_id) {
            return None;
        }
        let message_id = row.get("message_id").and_then(Value::as_str)?;
        if !is_identifier(message_id) || message_id.contains(":thought") {
            return None;
        }
        let author = match row.get("author").and_then(Value::as_str) {
            Some("user") => "user",
            Some("assistant") => "assistant",
            Some("agent") => "agent",
            Some("system") => "system",
            _ => return None,
        };
        let parsed: Value = row
            .get("message_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())?;
        let raw_text = parsed.get("text").and_then(Value::as_str)?;
        if !normalize(raw_text).contains(needle) {
            return None;
        }
        let text = truncate_utf16(raw_text, TEXT_LIMIT);
        if text.is_empty() {
            return None;
        }
        let status = match row.get("status").and_then(Value::as_str) {
            Some("failed") => "failed",
            Some("interrupted") => "interrupted",
            Some("streaming") => "streaming",
            _ => "completed",
        };
        let created_raw = row.get("created_at").and_then(Value::as_str).unwrap_or("");
        let created_at = if created_raw.is_empty() {
            "1970-01-01T00:00:00Z".to_string()
        } else {
            truncate_utf16(created_raw, CREATED_AT_LIMIT)
        };
        let mut message = json!({
            "id": message_id,
            "text": text,
            "createdAt": created_at,
            "author": author,
            "status": status,
        });
        if let Some(turn_id) = row
            .get("turn_id")
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
        {
            message["turnId"] = json!(turn_id);
        }
        if let Some(reply_to) = parsed
            .get("replyToMessageId")
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
        {
            message["replyToMessageId"] = json!(reply_to);
        }
        Some(Self {
            agent_id: agent_id.to_string(),
            task_id: row
                .get("task_id")
                .and_then(Value::as_str)
                .filter(|value| is_identifier(value))
                .map(str::to_string),
            message,
        })
    }
}

/// Trim + collapse whitespace + lowercase, like `normalizeSearchQuery`.
fn normalize(text: &str) -> String {
    text.split_whitespace()
        .collect::<Vec<_>>()
        .join(" ")
        .to_lowercase()
}

fn utf16_len(text: &str) -> usize {
    text.encode_utf16().count()
}

fn escape_like(value: &str) -> String {
    value
        .replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_")
}

/// The longest term of the normalized query, used as the SQL pre-filter for
/// multi-term queries (`LIKE` on the full collapsed query is applied in
/// Rust).
fn longest_term(normalized: &str) -> &str {
    normalized.split(' ').fold("", |longest, term| {
        if utf16_len(term) > utf16_len(longest) {
            term
        } else {
            longest
        }
    })
}

/// `cursor` is a nullable string holding the base64url JSON offset.
fn request_offset(object: &serde_json::Map<String, Value>) -> Result<usize, RpcError> {
    let cursor = match object.get("cursor") {
        None | Some(Value::Null) => return Ok(0),
        Some(Value::String(text)) => text,
        Some(_) => return Err(invalid_request("cursor must be a string")),
    };
    if utf16_len(cursor) > CURSOR_LIMIT {
        return Err(invalid_request("cursor is too long"));
    }
    if cursor.is_empty() {
        return Ok(0);
    }
    let decoded = URL_SAFE_NO_PAD
        .decode(cursor)
        .map_err(|_| invalid_request("cursor is invalid"))?;
    let parsed: Value =
        serde_json::from_slice(&decoded).map_err(|_| invalid_request("cursor is invalid"))?;
    let offset = parsed
        .get("version")
        .and_then(Value::as_u64)
        .filter(|version| *version == 1)
        .and_then(|_| parsed.get("offset"))
        .and_then(Value::as_u64)
        .ok_or_else(|| invalid_request("cursor is invalid"))?;
    usize::try_from(offset).map_err(|_| invalid_request("cursor is invalid"))
}

/// `limit` is an optional count; absent means 50, the codec ceiling is 100.
fn request_limit(object: &serde_json::Map<String, Value>) -> Result<usize, RpcError> {
    match object.get("limit") {
        None | Some(Value::Null) => Ok(DEFAULT_LIMIT),
        Some(value) => {
            let count = value
                .as_u64()
                .ok_or_else(|| invalid_request("limit is invalid"))?;
            let count = usize::try_from(count).map_err(|_| invalid_request("limit is invalid"))?;
            Ok(count.clamp(1, PAGE_LIMIT))
        }
    }
}

/// The candidate query. Every exclusion is conditional on the table that
/// backs it existing (`threads::existing_tables`); without the side-thread
/// table the `taskId` column reads as NULL.
fn candidates_sql(request: &Request, tables: &[String]) -> String {
    let has_side_threads = threads::has_table(tables, "projection_agent_threads");
    let mut exclusions = String::new();
    if threads::has_table(tables, "projection_channel_contexts") {
        exclusions.push_str(
            " AND m.thread_id NOT IN (SELECT thread_id FROM projection_channel_contexts)",
        );
    }
    if has_side_threads {
        exclusions.push_str(
            " AND m.thread_id NOT IN \
             (SELECT thread_id FROM projection_agent_threads WHERE archived_at IS NOT NULL)",
        );
    }
    let task_select = if has_side_threads {
        "COALESCE(side.legacy_task_id, side.thread_id) AS task_id"
    } else {
        "NULL AS task_id"
    };
    let task_join = if has_side_threads {
        " LEFT JOIN projection_agent_threads side ON side.thread_id = m.thread_id"
    } else {
        ""
    };
    let agent_filter = request
        .agent_id
        .as_deref()
        .map(|agent_id| format!(" AND t.agent_id = {}", sql_lit(agent_id)))
        .unwrap_or_default();
    let terms = request.normalized.split(' ').count();
    let like_term = if terms > 1 {
        longest_term(&request.normalized)
    } else {
        request.normalized.as_str()
    };
    let pattern = format!("%{}%", escape_like(like_term));
    format!(
        "SELECT t.agent_id AS agent_id, m.message_id AS message_id, \
                m.turn_id AS turn_id, m.author AS author, m.status AS status, \
                m.created_at AS created_at, m.message_json AS message_json, \
                {task_select} \
         FROM projection_thread_messages m \
         JOIN projection_threads t ON t.thread_id = m.thread_id{task_join} \
         WHERE LOWER(COALESCE(json_extract(m.message_json, '$.text'), '')) \
               LIKE {like} ESCAPE '\\' \
           AND COALESCE(json_extract(m.message_json, '$.delivery.status'), '') \
               NOT IN ('queued', 'cancelled') \
           AND COALESCE(m.item_type, '') NOT IN \
               ('commentary', 'routine_quiet_answer', 'agent_welcome', 'channel_resume') \
           AND COALESCE(m.item_type, '') NOT LIKE 'skill-event:%' \
           AND COALESCE(m.item_type, '') NOT LIKE 'routine-event:%' \
           AND COALESCE(m.item_type, '') NOT LIKE 'routine-run-event:%' \
           AND COALESCE(m.item_type, '') NOT LIKE 'hosted-site-event:%' \
           AND COALESCE(m.item_type, '') NOT LIKE 'marketplace-suggestion:%' \
           AND COALESCE(m.item_type, '') NOT LIKE 'setting-link:%' \
           AND json_extract(m.message_json, '$.routine') IS NULL\
           {exclusions}{agent_filter} \
         ORDER BY m.created_at DESC, m.ordinal DESC, m.message_id DESC;",
        like = sql_lit(&pattern)
    )
}

fn encode_cursor(offset: usize) -> String {
    URL_SAFE_NO_PAD.encode(json!({"version": 1, "offset": offset}).to_string())
}

fn json_len(value: &Value) -> usize {
    serde_json::to_string(value)
        .map(|text| text.len())
        .unwrap_or(usize::MAX)
}

/// Builds the page and trims it from the end until it fits the frame budget,
/// moving `nextCursor` to the last kept result (`searchPageWithinFrame`).
fn fit_frame(total: usize, offset: usize, results: Vec<Value>) -> Value {
    let mut kept = results.len();
    loop {
        let frame = page_frame(total, offset, &results[..kept]);
        if json_len(&frame) <= MAX_JSON_FRAME_BYTES || kept <= 1 {
            return frame;
        }
        kept -= 1;
    }
}

fn page_frame(total: usize, offset: usize, results: &[Value]) -> Value {
    let next_offset = offset.saturating_add(results.len());
    let next_cursor = if next_offset < total {
        Some(encode_cursor(next_offset))
    } else {
        None
    };
    json!({
        "results": results,
        "total": total,
        "nextCursor": next_cursor,
    })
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

    async fn rpc_frame(ctx: &Ctx, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("thread-search-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": "/v1/messages/search-threads",
                "body": body,
                "capabilities": [
                    "capability-baseline-v1",
                    "thread-message-search-v1",
                ],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(key, _)| key == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// Regression: `longest_term` compares UTF-16 units (JS `.length`),
    /// not chars — two astral chars are 2 chars but 4 units and must beat
    /// a 3-char ASCII term; equal lengths keep the first term.
    #[test]
    fn longest_term_counts_utf16_units() {
        assert_eq!(longest_term("ab c"), "ab");
        assert_eq!(longest_term("a 😀"), "😀");
        assert_eq!(longest_term("😀😀 abc"), "😀😀");
        assert_eq!(longest_term("ab cd"), "ab");
        assert_eq!(longest_term(""), "");
    }

    /// One live thread with the noise variants (queued delivery, cancelled
    /// delivery, commentary, skill event, routine message), one archived
    /// side thread, one live side thread registered as a task and one
    /// channel thread.
    fn fixture_db(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            r#"CREATE TABLE projection_threads (
                 thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL,
                 title TEXT NOT NULL, active_turn_id TEXT,
                 created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
                 last_event_sequence INTEGER NOT NULL);
               CREATE TABLE projection_thread_messages (
                 thread_id TEXT NOT NULL, message_id TEXT NOT NULL,
                 turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL,
                 item_type TEXT, created_at TEXT NOT NULL,
                 ordinal INTEGER NOT NULL, message_json TEXT NOT NULL,
                 last_event_sequence INTEGER NOT NULL,
                 PRIMARY KEY(thread_id, message_id));
               CREATE TABLE projection_agent_threads (
                 thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL,
                 legacy_task_id TEXT, archived_at TEXT);
               CREATE TABLE projection_channel_contexts (
                 thread_id TEXT PRIMARY KEY);
               INSERT INTO projection_threads VALUES
                 ('t-1','agent-1','Conversa',NULL,
                  '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',20),
                 ('t-2','agent-1','Arquivada',NULL,
                  '2025-12-01T00:00:00.000Z','2025-12-02T00:00:00.000Z',1),
                 ('t-3','agent-1','Lateral',NULL,
                  '2025-12-03T00:00:00.000Z','2025-12-04T00:00:00.000Z',1),
                 ('t-4','agent-1','Canal',NULL,
                  '2025-12-05T00:00:00.000Z','2025-12-06T00:00:00.000Z',1);
               INSERT INTO projection_thread_messages VALUES
                 ('t-1','m-1','turn-1','user','completed',NULL,
                  '2026-01-01T00:00:01.000Z',1,
                  '{"id":"m-1","text":"budget report","createdAt":"2026-01-01T00:00:01.000Z","author":"user","status":"completed"}',1),
                 ('t-1','m-2','turn-1','assistant','completed',NULL,
                  '2026-01-01T00:00:02.000Z',2,
                  '{"id":"m-2","text":"budget queued","createdAt":"2026-01-01T00:00:02.000Z","author":"assistant","status":"completed","delivery":{"id":"d-2","status":"queued","position":1}}',2),
                 ('t-1','m-3','turn-1','assistant','completed','commentary',
                  '2026-01-01T00:00:03.000Z',3,
                  '{"id":"m-3","text":"budget note","createdAt":"2026-01-01T00:00:03.000Z","author":"assistant","status":"completed"}',3),
                 ('t-1','m-6',NULL,'user','completed',NULL,
                  '2026-01-01T00:00:06.000Z',6,
                  '{"id":"m-6","text":"alpha   beta gamma","createdAt":"2026-01-01T00:00:06.000Z","author":"user","status":"completed"}',6),
                 ('t-1','m-7',NULL,'user','completed',NULL,
                  '2026-01-01T00:00:07.000Z',7,
                  '{"id":"m-7","text":"alpha only","createdAt":"2026-01-01T00:00:07.000Z","author":"user","status":"completed"}',7),
                 ('t-1','m-8',NULL,'user','completed',NULL,
                  '2026-01-01T00:00:08.000Z',8,
                  '{"id":"m-8","text":"page one","createdAt":"2026-01-01T00:00:08.000Z","author":"user","status":"completed"}',8),
                 ('t-1','m-9',NULL,'user','completed',NULL,
                  '2026-01-01T00:00:09.000Z',9,
                  '{"id":"m-9","text":"page two","createdAt":"2026-01-01T00:00:09.000Z","author":"user","status":"completed"}',9),
                 ('t-1','m-10',NULL,'user','completed',NULL,
                  '2026-01-01T00:00:10.000Z',10,
                  '{"id":"m-10","text":"page three","createdAt":"2026-01-01T00:00:10.000Z","author":"user","status":"completed"}',10),
                 ('t-1','m-11',NULL,'user','completed',NULL,
                  '2026-01-01T00:00:11.000Z',11,
                  '{"id":"m-11","text":"page four","createdAt":"2026-01-01T00:00:11.000Z","author":"user","status":"completed"}',11),
                 ('t-1','m-12','turn-1','assistant','completed',NULL,
                  '2026-01-01T00:00:12.000Z',12,
                  '{"id":"m-12","text":"budget cancelled","createdAt":"2026-01-01T00:00:12.000Z","author":"assistant","status":"completed","delivery":{"id":"d-12","status":"cancelled","position":1}}',12),
                 ('t-1','m-13','turn-1','assistant','completed',
                  'skill-event:create:s-1:1','2026-01-01T00:00:13.000Z',13,
                  '{"id":"m-13","text":"budget skill","createdAt":"2026-01-01T00:00:13.000Z","author":"assistant","status":"completed"}',13),
                 ('t-1','m-14','turn-1','assistant','completed',NULL,
                  '2026-01-01T00:00:14.000Z',14,
                  '{"id":"m-14","text":"budget routine","createdAt":"2026-01-01T00:00:14.000Z","author":"assistant","status":"completed","routine":{"routineId":"r-1","runId":"run-1","name":"Rotina","scheduledFor":"2026-01-01T00:00:14.000Z"}}',14),
                 ('t-2','m-4',NULL,'assistant','completed',NULL,
                  '2025-12-01T00:00:01.000Z',1,
                  '{"id":"m-4","text":"budget archived","createdAt":"2025-12-01T00:00:01.000Z","author":"assistant","status":"completed"}',1),
                 ('t-3','m-5',NULL,'assistant','completed',NULL,
                  '2025-12-03T00:00:01.000Z',1,
                  '{"id":"m-5","text":"lateral relatorio","createdAt":"2025-12-03T00:00:01.000Z","author":"assistant","status":"completed"}',1),
                 ('t-4','m-15',NULL,'assistant','completed',NULL,
                  '2025-12-05T00:00:01.000Z',1,
                  '{"id":"m-15","text":"budget channel","createdAt":"2025-12-05T00:00:01.000Z","author":"assistant","status":"completed"}',1);
               INSERT INTO projection_agent_threads VALUES
                 ('t-2','agent-1',NULL,'2025-12-02T00:00:00.000Z'),
                 ('t-3','agent-1','task-9',NULL);
               INSERT INTO projection_channel_contexts VALUES ('t-4');"#,
        )
        .expect("thread search fixture");
    }

    #[tokio::test]
    async fn only_conversation_messages_match() {
        let dir = scratch("thread-search-valid");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            json!({"query": "budget", "agentId": null, "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["total"], 1, "{body}");
        assert_eq!(body["nextCursor"], Value::Null, "{body}");
        let results = body["results"].as_array().expect("results");
        assert_eq!(results.len(), 1, "{body}");
        let result = &results[0];
        assert_eq!(result["agentId"], "agent-1");
        assert_eq!(result["taskId"], Value::Null);
        let message = &result["message"];
        assert_eq!(message["id"], "m-1");
        assert_eq!(message["text"], "budget report");
        assert_eq!(message["createdAt"], "2026-01-01T00:00:01.000Z");
        assert_eq!(message["author"], "user");
        assert_eq!(message["status"], "completed");
        assert_eq!(message["turnId"], "turn-1");

        // Pagination and cursor are not needed for a single hit.
        let frame = rpc_frame(
            &ctx,
            json!({"query": "budget", "agentId": "agent-1", "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["body"]["total"], 1, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn multi_term_matches_across_collapsed_whitespace() {
        let dir = scratch("thread-search-multi");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            json!({"query": "alpha beta", "agentId": null, "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["total"], 1, "{body}");
        let results = body["results"].as_array().expect("results");
        assert_eq!(results.len(), 1, "{body}");
        assert_eq!(results[0]["message"]["id"], "m-6", "{body}");

        // A term that only matches part of the collapsed query is not a hit.
        let frame = rpc_frame(
            &ctx,
            json!({"query": "alpha delta", "agentId": null, "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["body"]["total"], 0, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn cursor_pages_without_repeating() {
        let dir = scratch("thread-search-page");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            json!({"query": "page", "agentId": null, "cursor": null, "limit": 2}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["total"], 4, "{body}");
        let first = body["results"].as_array().expect("results").clone();
        assert_eq!(first.len(), 2, "{body}");
        assert_eq!(first[0]["message"]["id"], "m-11", "{body}");
        assert_eq!(first[1]["message"]["id"], "m-10", "{body}");
        let cursor = body["nextCursor"]
            .as_str()
            .expect("first page has a cursor")
            .to_string();

        let frame = rpc_frame(
            &ctx,
            json!({"query": "page", "agentId": null, "cursor": cursor, "limit": 2}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["total"], 4, "{body}");
        let second = body["results"].as_array().expect("results").clone();
        assert_eq!(second.len(), 2, "{body}");
        assert_eq!(second[0]["message"]["id"], "m-9", "{body}");
        assert_eq!(second[1]["message"]["id"], "m-8", "{body}");
        assert_eq!(body["nextCursor"], Value::Null, "{body}");
        for result in &second {
            assert!(!first.contains(result), "page repeated a result: {result}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn archived_side_threads_are_skipped_and_live_ones_carry_task_id() {
        let dir = scratch("thread-search-side");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            json!({"query": "lateral", "agentId": null, "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["total"], 1, "{body}");
        let results = body["results"].as_array().expect("results");
        assert_eq!(results[0]["message"]["id"], "m-5", "{body}");
        assert_eq!(results[0]["taskId"], "task-9", "{body}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn invalid_bodies_are_400() {
        let dir = scratch("thread-search-bad");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for body in [
            json!({"query": "", "agentId": null, "cursor": null}),
            json!({"query": "   ", "agentId": null, "cursor": null}),
            json!({"agentId": null, "cursor": null}),
            json!({"query": "budget", "agentId": null, "cursor": null, "extra": 1}),
            json!({"query": "budget", "agentId": 7, "cursor": null}),
            json!({"query": "budget", "agentId": null, "cursor": 7}),
            json!({"query": "budget", "agentId": null, "cursor": null, "limit": -1}),
            json!({"query": "budget", "agentId": null, "cursor": null, "limit": 1.5}),
            json!({"query": "budget", "agentId": null, "cursor": "not-a-cursor"}),
        ] {
            let frame = rpc_frame(&ctx, body.clone()).await;
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn no_match_and_unknown_agent_are_empty_pages() {
        let dir = scratch("thread-search-miss");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            json!({"query": "does-not-exist", "agentId": null, "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({"results": [], "total": 0, "nextCursor": null}),
            "{frame}"
        );

        // An agent without threads is not a 404: the page is just empty.
        let frame = rpc_frame(
            &ctx,
            json!({"query": "budget", "agentId": "agent-none", "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({"results": [], "total": 0, "nextCursor": null}),
            "{frame}"
        );

        // A host without the projection degrades to the same empty page.
        let empty = scratch("thread-search-no-db");
        let ctx = ctx_for(&empty);
        let frame = rpc_frame(
            &ctx,
            json!({"query": "anything", "agentId": null, "cursor": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"]["total"], 0, "{frame}");

        let _ = std::fs::remove_dir_all(&empty);
        let _ = std::fs::remove_dir_all(&dir);
    }
}
