//! Conversation file search — `conversation-file-search-v1`
//! (`POST /v1/conversation-files/search`).
//!
//! Wire shape follows the codec in
//! `packages/contracts/src/team-protocol/conversation-file-search-v1.ts`:
//! `{query, cursor, limit?}` in, `{results: [{agentId, messageId,
//! createdAt, attachment}], nextCursor}` out. The attachment is the same
//! `AttachmentSummary` the app already consumes (`id`, `name`, `size`,
//! `kind`, `mimeType`, `previewKind`, `previewUrl`), and a page holds at
//! most `CONVERSATION_FILE_SEARCH_PAGE_LIMIT` (100) results.
//!
//! Source of truth is the real agent projection: attachments written as
//! `projection_attachments` rows linked to a chat message plus the
//! `attachments` array of each message JSON. The two sources overlap in a
//! healthy host, so results are de-duplicated by `(messageId,
//! attachmentId)`, and a table row wins over the message copy. Only file
//! chat messages are searched: queued/cancelled deliveries, channel
//! threads and side threads are skipped, exactly like Bun's
//! `searchConversationFiles`.
//!
//! Matching is case-insensitive over the collapsed file name (Unicode
//! aware, done in Rust because the `sqlite3` CLI has no custom
//! `openbot_lowercase` function). An empty or whitespace-only query is a
//! 400 `invalid_request` (the client always sends a term), a missing
//! database or projection table reads as an empty page, and no match is
//! `{results: [], nextCursor: null}` — never a 500.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on
//! `mod file_search` in rpc.rs) so it can reuse `sqlite_json_rows`,
//! `invalid_request` and `is_identifier` without widening their
//! visibility.

use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine as _};

use openbot_core::threads;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `CONVERSATION_FILE_SEARCH_PAGE_LIMIT` in the codec.
const PAGE_LIMIT: usize = 100;
/// `DEFAULT_PAGE_SIZE` in the Bun route.
const DEFAULT_LIMIT: usize = 50;
/// `QUERY_LIMIT` in the codec.
const QUERY_LIMIT: usize = 255;
/// `CURSOR_LIMIT` in the codec.
const CURSOR_LIMIT: usize = 2_048;
/// `CREATED_AT_LIMIT` in the codec.
const CREATED_AT_LIMIT: usize = 64;

/// One attachment match before paging.
struct Candidate {
    agent_id: String,
    message_id: String,
    created_at: String,
    attachment_id: String,
    summary: Value,
}

/// `POST /v1/conversation-files/search`.
pub async fn search(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let needle = request_query(body)?;
    let offset = request_cursor(body)?;
    let limit = request_limit(body)?;

    let mut candidates = Vec::new();
    let exclusions = thread_exclusions(ctx).await;
    collect_attachment_rows(ctx, &exclusions, &mut candidates).await;
    collect_message_rows(ctx, &exclusions, &mut candidates).await;

    // Case-insensitive match over the collapsed file name. Done here
    // (not in SQL) because the `sqlite3` CLI has no `openbot_lowercase`.
    candidates.retain(|candidate| {
        candidate
            .summary
            .get("name")
            .and_then(Value::as_str)
            .map(normalize)
            .is_some_and(|name| name.contains(&needle))
    });

    // Newest first, then attachment id — the Bun ORDER BY, so paging is
    // stable across calls.
    candidates.sort_by(|left, right| {
        right
            .created_at
            .cmp(&left.created_at)
            .then_with(|| right.attachment_id.cmp(&left.attachment_id))
    });

    let results: Vec<Value> = candidates
        .iter()
        .skip(offset)
        .take(limit)
        .map(|candidate| {
            json!({
                "agentId": candidate.agent_id,
                "messageId": candidate.message_id,
                "createdAt": candidate.created_at,
                "attachment": candidate.summary,
            })
        })
        .collect();
    let next_cursor = if candidates.len() > offset.saturating_add(results.len()) {
        Some(encode_cursor(offset + results.len()))
    } else {
        None
    };
    Ok(json!({"results": results, "nextCursor": next_cursor}))
}

/// The query must be a non-empty string (400 otherwise); the returned
/// needle is trimmed, whitespace-collapsed and lowercased.
fn request_query(body: &Value) -> Result<String, RpcError> {
    let query = body
        .get("query")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("query is required"))?;
    if utf16_len(query) > QUERY_LIMIT {
        return Err(invalid_request("query is too long"));
    }
    let needle = normalize(query);
    if needle.is_empty() {
        return Err(invalid_request("query is required"));
    }
    Ok(needle)
}

/// `cursor` is a nullable string; the cursor itself is a base64url JSON
/// offset (`{version:1, offset:<n>}`), invalid input is a 400.
fn request_cursor(body: &Value) -> Result<usize, RpcError> {
    let cursor = match body.get("cursor") {
        None | Some(Value::Null) => return Ok(0),
        Some(Value::String(text)) => text,
        Some(_) => return Err(invalid_request("cursor must be a string")),
    };
    if cursor.is_empty() {
        return Ok(0);
    }
    if utf16_len(cursor) > CURSOR_LIMIT {
        return Err(invalid_request("cursor is too long"));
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

/// `limit` is an optional count; absent means 50, the codec ceiling is
/// 100 (Bun clamps the same way).
fn request_limit(body: &Value) -> Result<usize, RpcError> {
    match body.get("limit") {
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

fn normalize(text: &str) -> String {
    text.split_whitespace()
        .collect::<Vec<_>>()
        .join(" ")
        .to_lowercase()
}

fn utf16_len(text: &str) -> usize {
    text.encode_utf16().count()
}

/// Fits `text` inside the codec's bound without splitting a codepoint.
fn bounded(text: &str, maximum: usize) -> String {
    if utf16_len(text) <= maximum {
        return text.to_string();
    }
    let mut out = String::new();
    let mut used = 0;
    for character in text.chars() {
        let width = character.len_utf16();
        if used + width > maximum {
            break;
        }
        out.push(character);
        used += width;
    }
    out
}

fn encode_cursor(offset: usize) -> String {
    URL_SAFE_NO_PAD.encode(json!({"version": 1, "offset": offset}).to_string())
}

/// Table names the two projections may not have on an old host: a missing
/// table would fail the whole read, so the exclusions are built from what
/// actually exists.
async fn thread_exclusions(ctx: &Ctx) -> String {
    let tables = threads::existing_tables(
        ctx,
        &["projection_agent_threads", "projection_channel_contexts"],
    )
    .await;
    let mut sql = String::new();
    if threads::has_table(&tables, "projection_agent_threads") {
        sql.push_str(" AND m.thread_id NOT IN (SELECT thread_id FROM projection_agent_threads)");
    }
    if threads::has_table(&tables, "projection_channel_contexts") {
        sql.push_str(" AND m.thread_id NOT IN (SELECT thread_id FROM projection_channel_contexts)");
    }
    sql
}

/// `projection_attachments` rows (`owner_kind = 'thread-message'`) joined
/// to their message. `owner_id` is either the bare message id (this host
/// writes that) or Bun's `threadId:messageId`, so both joins are tried.
async fn collect_attachment_rows(ctx: &Ctx, exclusions: &str, out: &mut Vec<Candidate>) {
    let sql = format!(
        "SELECT t.agent_id AS agent_id, m.message_id AS message_id, \
                m.created_at AS message_created_at, a.created_at AS attachment_created_at, \
                a.metadata_json AS metadata_json, a.attachment_id AS attachment_id, \
                a.name AS attachment_name \
         FROM projection_attachments a \
         JOIN projection_thread_messages m ON (m.message_id = a.owner_id \
              OR (instr(a.owner_id, ':') > 1 \
                  AND m.thread_id = substr(a.owner_id, 1, instr(a.owner_id, ':') - 1) \
                  AND m.message_id = substr(a.owner_id, instr(a.owner_id, ':') + 1))) \
         JOIN projection_threads t ON t.thread_id = m.thread_id \
         WHERE a.owner_kind = 'thread-message' \
           AND json_valid(m.message_json) \
           AND COALESCE(json_extract(m.message_json, '$.delivery.status'), '') \
               NOT IN ('queued', 'cancelled'){exclusions};"
    );
    let rows = sqlite_json_rows(ctx, &sql).await.unwrap_or_default();
    let mut seen = std::collections::HashSet::new();
    for row in &rows {
        let Some(candidate) = attachment_row_candidate(row) else {
            continue;
        };
        let key = (
            candidate.message_id.clone(),
            candidate.attachment_id.clone(),
        );
        if seen.insert(key) {
            out.push(candidate);
        }
    }
}

fn attachment_row_candidate(row: &Value) -> Option<Candidate> {
    let agent_id = row.get("agent_id").and_then(Value::as_str)?;
    let message_id = row.get("message_id").and_then(Value::as_str)?;
    if !is_identifier(agent_id) || !is_identifier(message_id) {
        return None;
    }
    let attachment_id = row
        .get("attachment_id")
        .and_then(Value::as_str)
        .unwrap_or_default();
    let name = row
        .get("attachment_name")
        .and_then(Value::as_str)
        .unwrap_or_default();
    let metadata = row
        .get("metadata_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok());
    let summary = build_summary(metadata.as_ref(), attachment_id, name)?;
    let created_at = row
        .get("attachment_created_at")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .or_else(|| row.get("message_created_at").and_then(Value::as_str))?;
    Some(Candidate {
        agent_id: agent_id.to_string(),
        message_id: message_id.to_string(),
        created_at: bounded(created_at, CREATED_AT_LIMIT),
        attachment_id: summary
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or(attachment_id)
            .to_string(),
        summary,
    })
}

/// The `attachments` array of each message JSON, for attachments that were
/// never mirrored into `projection_attachments`. Rows already found from
/// the table are skipped by `(messageId, attachmentId)`.
async fn collect_message_rows(ctx: &Ctx, exclusions: &str, out: &mut Vec<Candidate>) {
    let sql = format!(
        "SELECT t.agent_id AS agent_id, m.message_id AS message_id, \
                m.created_at AS message_created_at, m.message_json AS message_json \
         FROM projection_thread_messages m \
         JOIN projection_threads t ON t.thread_id = m.thread_id \
         WHERE json_valid(m.message_json) \
           AND json_type(m.message_json, '$.attachments') = 'array' \
           AND json_array_length(m.message_json, '$.attachments') > 0 \
           AND COALESCE(json_extract(m.message_json, '$.delivery.status'), '') \
               NOT IN ('queued', 'cancelled'){exclusions};"
    );
    let rows = sqlite_json_rows(ctx, &sql).await.unwrap_or_default();
    let mut seen: std::collections::HashSet<(String, String)> = out
        .iter()
        .map(|candidate| {
            (
                candidate.message_id.clone(),
                candidate.attachment_id.clone(),
            )
        })
        .collect();
    for row in &rows {
        let Some(agent_id) = row.get("agent_id").and_then(Value::as_str) else {
            continue;
        };
        let Some(message_id) = row.get("message_id").and_then(Value::as_str) else {
            continue;
        };
        if !is_identifier(agent_id) || !is_identifier(message_id) {
            continue;
        }
        let created_at = row
            .get("message_created_at")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let Some(message) = row
            .get("message_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
        else {
            continue;
        };
        let Some(attachments) = message.get("attachments").and_then(Value::as_array) else {
            continue;
        };
        for attachment in attachments {
            let Some(id) = attachment.get("id").and_then(Value::as_str) else {
                continue;
            };
            if !is_identifier(id) {
                continue;
            }
            let Some(summary) = build_summary(Some(attachment), id, "") else {
                continue;
            };
            let key = (message_id.to_string(), id.to_string());
            if !seen.insert(key) {
                continue;
            }
            out.push(Candidate {
                agent_id: agent_id.to_string(),
                message_id: message_id.to_string(),
                created_at: bounded(created_at, CREATED_AT_LIMIT),
                attachment_id: id.to_string(),
                summary,
            });
        }
    }
}

/// One `AttachmentSummary` with every codec field present and bounded. The
/// metadata JSON is trusted where it is valid; missing pieces come from
/// `attachment_json` (which derives `kind`/`previewKind` from the name and
/// MIME type), so a partly written row still answers honestly.
fn build_summary(
    metadata: Option<&Value>,
    fallback_id: &str,
    fallback_name: &str,
) -> Option<Value> {
    let meta = metadata.and_then(Value::as_object);
    let id = meta
        .and_then(|object| object.get("id"))
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .unwrap_or(fallback_id);
    if !is_identifier(id) {
        return None;
    }
    let name = meta
        .and_then(|object| object.get("name"))
        .and_then(Value::as_str)
        .unwrap_or(fallback_name);
    let name = bounded(name, 255);
    let size = meta
        .and_then(|object| object.get("size"))
        .and_then(Value::as_u64)
        .unwrap_or(0);
    let mime = meta
        .and_then(|object| object.get("mimeType"))
        .and_then(Value::as_str)
        .filter(|value| utf16_len(value) <= 255)
        .unwrap_or("application/octet-stream");
    let mut summary = openbot_core::files::attachment_json(id, &name, size, mime);

    if let Some(kind) = meta
        .and_then(|object| object.get("kind"))
        .and_then(Value::as_str)
        .filter(|value| matches!(*value, "image" | "file"))
    {
        summary["kind"] = json!(kind);
    }
    if let Some(preview) = meta
        .and_then(|object| object.get("previewKind"))
        .and_then(Value::as_str)
        .filter(|value| matches!(*value, "image" | "pdf" | "text" | "none"))
    {
        summary["previewKind"] = json!(preview);
    }
    if let Some(preview_url) = meta.and_then(|object| object.get("previewUrl")) {
        match preview_url {
            Value::Null => summary["previewUrl"] = Value::Null,
            Value::String(url) if utf16_len(url) <= 2_048 => {
                summary["previewUrl"] = json!(bounded(url, 2_048));
            }
            _ => {}
        }
    }
    Some(summary)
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

    async fn rpc_frame(ctx: &Ctx, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("file-search-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": "/v1/conversation-files/search",
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(key, _)| key == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One agent, one chat message, two attachments in
    /// `projection_attachments` (metadata JSON in the app's shape) plus a
    /// third attachment only present in the message JSON.
    fn fixture_db(dir: &Path) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, \
                 agent_id TEXT NOT NULL, title TEXT NOT NULL, active_turn_id TEXT, \
                 created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
                 last_event_sequence INTEGER NOT NULL);\
                 CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, \
                 message_id TEXT NOT NULL, turn_id TEXT, author TEXT NOT NULL, \
                 status TEXT NOT NULL, item_type TEXT, created_at TEXT NOT NULL, \
                 ordinal INTEGER NOT NULL, message_json TEXT NOT NULL, \
                 last_event_sequence INTEGER NOT NULL, PRIMARY KEY(thread_id, message_id));\
                 CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, \
                 agent_id TEXT NOT NULL);\
                 CREATE TABLE projection_channel_contexts (thread_id TEXT PRIMARY KEY);\
                 CREATE TABLE projection_attachments (attachment_id TEXT, \
                 owner_kind TEXT, owner_id TEXT, name TEXT, path TEXT, \
                 metadata_json TEXT, created_at TEXT, last_event_sequence INTEGER);\
                 INSERT INTO projection_threads VALUES \
                 ('t-1','agent-1','Chat',NULL,'2026-01-01T00:00:00.000Z',\
                  '2026-01-02T00:00:00.000Z',2);\
                 INSERT INTO projection_thread_messages VALUES \
                 ('t-1','m-1','turn-1','user','completed',NULL, \
                  '2026-01-01T00:00:00.000Z',1, \
                  '{\"id\":\"m-1\",\"text\":\"files\",\"createdAt\":\"2026-01-01T00:00:00.000Z\",\"attachments\":[{\"id\":\"att-3\",\"name\":\"notas.txt\",\"size\":12,\"kind\":\"file\",\"mimeType\":\"text/plain\",\"previewKind\":\"text\",\"previewUrl\":null}]}', \
                  1);\
                 INSERT INTO projection_attachments VALUES \
                 ('att-1','thread-message','m-1','Relatorio.PDF','/tmp/a.pdf', \
                  '{\"id\":\"att-1\",\"name\":\"Relatorio.PDF\",\"size\":42,\"kind\":\"file\",\"mimeType\":\"application/pdf\",\"previewKind\":\"pdf\",\"previewUrl\":null}', \
                  '2026-01-02T00:00:00.000Z',1),\
                 ('att-2','thread-message','m-1','foto.png','/tmp/b.png', \
                  '{\"id\":\"att-2\",\"name\":\"foto.png\",\"size\":7,\"kind\":\"image\",\"mimeType\":\"image/png\",\"previewKind\":\"image\",\"previewUrl\":\"openbot-attachment://file/att-2\"}', \
                  '2026-01-01T00:00:00.000Z',2);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "fixture db");
    }

    #[tokio::test]
    async fn a_prefix_finds_one_attachment_with_the_codec_shape() {
        let dir = scratch("file-search-prefix");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, json!({"query": "relat", "cursor": null})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        let results = body["results"].as_array().expect("results");
        assert_eq!(results.len(), 1, "{body}");
        assert_eq!(results[0]["agentId"], "agent-1");
        assert_eq!(results[0]["messageId"], "m-1");
        assert_eq!(results[0]["createdAt"], "2026-01-02T00:00:00.000Z");
        let attachment = &results[0]["attachment"];
        assert_eq!(attachment["id"], "att-1");
        assert_eq!(attachment["name"], "Relatorio.PDF");
        assert_eq!(attachment["size"], 42);
        assert_eq!(attachment["kind"], "file");
        assert_eq!(attachment["mimeType"], "application/pdf");
        assert_eq!(attachment["previewKind"], "pdf");
        assert_eq!(attachment["previewUrl"], Value::Null);
        assert_eq!(body["nextCursor"], Value::Null);

        // The message-JSON-only attachment is found too, and a match that
        // only differs in case still hits.
        let frame = rpc_frame(&ctx, json!({"query": "NOTAS", "cursor": null})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let results = frame["result"]["body"]["results"].as_array().unwrap();
        assert_eq!(results.len(), 1, "{frame}");
        assert_eq!(results[0]["attachment"]["id"], "att-3");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn an_empty_query_is_a_400() {
        let dir = scratch("file-search-empty");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for body in [
            json!({"query": "", "cursor": null}),
            json!({"query": "   ", "cursor": null}),
            json!({"cursor": null}),
        ] {
            let frame = rpc_frame(&ctx, body).await;
            assert_eq!(frame["error"]["status"], 400, "{frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn no_match_is_an_empty_page() {
        let dir = scratch("file-search-miss");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, json!({"query": "does-not-exist", "cursor": null})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"]["results"], json!([]));
        assert_eq!(frame["result"]["body"]["nextCursor"], Value::Null);

        // A host without the table degrades to the same empty page.
        let empty = scratch("file-search-no-db");
        let ctx = ctx_for(&empty);
        let frame = rpc_frame(&ctx, json!({"query": "anything", "cursor": null})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"]["results"], json!([]));
        let _ = std::fs::remove_dir_all(&empty);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn paging_respects_the_limit_and_cursor() {
        let dir = scratch("file-search-page");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, json!({"query": "a", "cursor": null, "limit": 1})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["results"].as_array().unwrap().len(), 1, "{body}");
        let cursor = body["nextCursor"].as_str().expect("next cursor");
        let frame = rpc_frame(&ctx, json!({"query": "a", "cursor": cursor, "limit": 1})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"]["results"].as_array().unwrap().len(),
            1,
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
