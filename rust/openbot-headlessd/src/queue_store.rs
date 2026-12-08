//! Durable mirror of the per-agent queue (`projection_queue_deliveries`).
//!
//! The queue itself stays authoritative in `queue.rs`: a turn never fails
//! because of the disk. This module only mirrors the pending deliveries into
//! the same `openbot.db` the tasks/threads projections use, so a host
//! restart resumes what the app already saw as queued instead of dropping
//! it silently. The table is created lazily with `IF NOT EXISTS`, through
//! the same `sqlite3` helpers, with no migration framework.
//!
//! Only delivery fields are stored — never the request body wholesale, a
//! credential or an attachment path. The worker's replay body is rebuilt
//! from `text`, `attachment_draft_ids` and `reply_to_message_id` when the
//! row is read back, and a reloaded entry always waits again: the worker
//! that owned a `running` entry did not survive the restart.

use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};

use serde_json::{json, Value};

use crate::queue::QueuedMessage;

const SCHEMA_SQL: &str = "\
    CREATE TABLE IF NOT EXISTS projection_queue_deliveries (\
    agent_id TEXT NOT NULL, \
    delivery_id TEXT NOT NULL, \
    message_id TEXT NOT NULL, \
    client_message_id TEXT, \
    text TEXT NOT NULL, \
    attachments_json TEXT NOT NULL, \
    attachment_draft_ids_json TEXT NOT NULL, \
    reply_to_message_id TEXT, \
    status TEXT NOT NULL, \
    position INTEGER NOT NULL, \
    created_at TEXT NOT NULL, \
    PRIMARY KEY (agent_id, delivery_id)\
    );";

/// Set once the table exists in this process, so only the first queue
/// operation pays for the `CREATE TABLE`.
static SCHEMA_READY: AtomicBool = AtomicBool::new(false);

/// The `openbot.db` the queue mirrors into. Tests get a scratch database
/// (one per test binary; every queue test uses its own agent id) so they
/// never write into the real user profile.
#[cfg(test)]
fn db_file() -> PathBuf {
    static TEST_DB: std::sync::OnceLock<PathBuf> = std::sync::OnceLock::new();
    TEST_DB
        .get_or_init(|| {
            let dir = std::env::temp_dir().join(format!(
                "openbot-headlessd-queue-test-{}",
                std::process::id()
            ));
            let _ = std::fs::create_dir_all(&dir);
            dir.join("openbot.db")
        })
        .clone()
}

#[cfg(not(test))]
fn db_file() -> PathBuf {
    crate::rpc::db_path(&crate::remote::user_data_dir())
}

/// The write path shares the crate's `sqlite3` runner; the `.timeout` dot
/// command keeps a concurrent host write from failing on the spot.
fn read_args() -> Vec<String> {
    vec![
        "-readonly".to_string(),
        "-json".to_string(),
        "-cmd".to_string(),
        ".timeout 5000".to_string(),
    ]
}

fn write_args() -> Vec<String> {
    vec![
        "-bail".to_string(),
        "-cmd".to_string(),
        ".timeout 5000".to_string(),
    ]
}

async fn run_read(query: String) -> Result<Vec<Value>, ()> {
    let db = db_file();
    let joined = tokio::time::timeout(
        crate::rpc::SQLITE_READ_TIMEOUT,
        tokio::task::spawn_blocking(move || {
            crate::rpc::run_sqlite_cli_sync(
                &db,
                &read_args(),
                Some(&query),
                crate::rpc::SQLITE_READ_TIMEOUT,
            )
        }),
    )
    .await;
    let output = match joined {
        Ok(Ok(Ok(output))) => output,
        _ => {
            eprintln!("queue: sqlite3 read failed");
            return Err(());
        }
    };
    if !output.status.success() {
        eprintln!("queue: sqlite3 read failed");
        return Err(());
    }
    // `sqlite3 -json` prints nothing at all for an empty result set.
    if output.stdout.iter().all(u8::is_ascii_whitespace) {
        return Ok(Vec::new());
    }
    let parsed: Value = serde_json::from_slice(&output.stdout).map_err(|_| {
        eprintln!("queue: sqlite3 output is not JSON");
    })?;
    parsed.as_array().cloned().ok_or_else(|| {
        eprintln!("queue: sqlite3 output shape unexpected");
    })
}

async fn run_write(script: String) -> Result<(), ()> {
    let db = db_file();
    let joined = tokio::time::timeout(
        crate::rpc::SQLITE_WRITE_TIMEOUT,
        tokio::task::spawn_blocking(move || {
            crate::rpc::run_sqlite_cli_sync(
                &db,
                &write_args(),
                Some(&script),
                crate::rpc::SQLITE_WRITE_TIMEOUT,
            )
        }),
    )
    .await;
    match joined {
        Ok(Ok(Ok(output))) if output.status.success() => Ok(()),
        _ => {
            eprintln!("queue: sqlite3 write failed");
            Err(())
        }
    }
}

async fn ensure_schema() -> Result<(), ()> {
    if SCHEMA_READY.load(Ordering::Relaxed) {
        return Ok(());
    }
    run_write(SCHEMA_SQL.to_string()).await?;
    SCHEMA_READY.store(true, Ordering::Relaxed);
    Ok(())
}

fn lit(value: &str) -> String {
    crate::rpc::sql_lit(value)
}

fn opt_lit(value: Option<&str>) -> String {
    match value {
        Some(value) => lit(value),
        None => "NULL".to_string(),
    }
}

fn string_field(row: &Value, key: &str) -> String {
    row.get(key)
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string()
}

fn optional_field(row: &Value, key: &str) -> Option<String> {
    row.get(key)
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(str::to_string)
}

fn json_array<T: serde::de::DeserializeOwned>(row: &Value, key: &str) -> Vec<T> {
    row.get(key)
        .and_then(Value::as_str)
        .and_then(|raw| serde_json::from_str(raw).ok())
        .unwrap_or_default()
}

/// JSON column value; a serialization failure stores an empty array (the
/// queue keeps serving from memory either way).
fn json_text<T: serde::Serialize>(value: &T) -> String {
    serde_json::to_string(value).unwrap_or_else(|_| "[]".to_string())
}

/// One `projection_queue_deliveries` row as a queue entry. The status is
/// always `queued`: a `running` row belongs to a worker that died with the
/// previous process, and an open edit session must not outlive it either.
fn queued_from_row(row: &Value) -> QueuedMessage {
    let text = string_field(row, "text");
    let client_message_id = optional_field(row, "client_message_id");
    let reply_to_message_id = optional_field(row, "reply_to_message_id");
    let attachment_draft_ids: Vec<String> = json_array(row, "attachment_draft_ids_json");
    // The worker's replay body is rebuilt from the columns above; nothing
    // else of the original request is persisted.
    let mut body = json!({ "text": text.clone() });
    if let Some(map) = body.as_object_mut() {
        if !attachment_draft_ids.is_empty() {
            map.insert(
                "attachmentDraftIds".to_string(),
                json!(attachment_draft_ids),
            );
        }
        if let Some(reply) = reply_to_message_id.as_deref() {
            map.insert("replyToMessageId".to_string(), json!(reply));
        }
        if let Some(client) = client_message_id.as_deref() {
            map.insert("clientMessageId".to_string(), json!(client));
        }
    }
    QueuedMessage {
        id: string_field(row, "delivery_id"),
        message_id: string_field(row, "message_id"),
        client_message_id,
        text,
        attachments: json_array(row, "attachments_json"),
        attachment_draft_ids,
        reply_to_message_id,
        status: "queued".to_string(),
        editing: false,
        edit_id: None,
        turn_id: None,
        created_at: string_field(row, "created_at"),
        body,
    }
}

/// Pending deliveries of one agent, in queue order. Called once per agent
/// per process by `queue.rs`; any error means "no mirror", and the
/// in-memory queue stays authoritative. A host with no database yet reads
/// as empty instead of creating one just to answer a snapshot.
pub async fn load(agent_id: &str) -> Result<Vec<QueuedMessage>, ()> {
    if !db_file().is_file() {
        return Ok(Vec::new());
    }
    ensure_schema().await?;
    let rows = run_read(format!(
        "SELECT delivery_id, message_id, client_message_id, text, attachments_json, \
         attachment_draft_ids_json, reply_to_message_id, status, position, created_at \
         FROM projection_queue_deliveries WHERE agent_id = {} \
         ORDER BY position ASC, delivery_id ASC;",
        lit(agent_id),
    ))
    .await?;
    Ok(rows.iter().map(queued_from_row).collect())
}

/// Inserts one pending delivery. The stored position is greater than every
/// position already stored for the agent, so a reload keeps insertion order
/// even after finished deliveries left holes in the column.
pub async fn insert(agent_id: &str, entry: &QueuedMessage) -> Result<(), ()> {
    ensure_schema().await?;
    let script = format!(
        "INSERT OR REPLACE INTO projection_queue_deliveries \
         (agent_id, delivery_id, message_id, client_message_id, text, attachments_json, \
          attachment_draft_ids_json, reply_to_message_id, status, position, created_at) \
         VALUES ({agent}, {delivery}, {message}, {client}, {text}, {attachments}, {drafts}, \
          {reply}, {status}, \
          (SELECT COALESCE(MAX(position), 0) + 1 FROM projection_queue_deliveries \
           WHERE agent_id = {agent}), {created});",
        agent = lit(agent_id),
        delivery = lit(&entry.id),
        message = lit(&entry.message_id),
        client = opt_lit(entry.client_message_id.as_deref()),
        text = lit(&entry.text),
        attachments = lit(&json_text(&entry.attachments)),
        drafts = lit(&json_text(&entry.attachment_draft_ids)),
        reply = opt_lit(entry.reply_to_message_id.as_deref()),
        status = lit(&entry.status),
        created = lit(&entry.created_at),
    );
    run_write(script).await
}

/// Updates the editable columns of one delivery (queue/update and the
/// queue/edit actions). The position is left alone: only a reorder decides
/// the stored order.
pub async fn update(agent_id: &str, entry: &QueuedMessage) -> Result<(), ()> {
    ensure_schema().await?;
    let script = format!(
        "UPDATE projection_queue_deliveries SET text = {text}, \
         attachments_json = {attachments}, attachment_draft_ids_json = {drafts}, \
         reply_to_message_id = {reply}, status = {status} \
         WHERE agent_id = {agent} AND delivery_id = {delivery};",
        text = lit(&entry.text),
        attachments = lit(&json_text(&entry.attachments)),
        drafts = lit(&json_text(&entry.attachment_draft_ids)),
        reply = opt_lit(entry.reply_to_message_id.as_deref()),
        status = lit(&entry.status),
        agent = lit(agent_id),
        delivery = lit(&entry.id),
    );
    run_write(script).await
}

/// Removes one delivery row (idempotent: `finish` may beat `cancel`).
pub async fn delete(agent_id: &str, delivery_id: &str) -> Result<(), ()> {
    ensure_schema().await?;
    run_write(format!(
        "DELETE FROM projection_queue_deliveries WHERE agent_id = {} AND delivery_id = {};",
        lit(agent_id),
        lit(delivery_id),
    ))
    .await
}

/// Rewrites the stored order after a steer/reorder, one transaction.
pub async fn save_positions(agent_id: &str, entries: &[QueuedMessage]) -> Result<(), ()> {
    if entries.is_empty() {
        return Ok(());
    }
    ensure_schema().await?;
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    for (index, entry) in entries.iter().enumerate() {
        script.push_str(&format!(
            "UPDATE projection_queue_deliveries SET position = {} \
             WHERE agent_id = {} AND delivery_id = {};\n",
            index + 1,
            lit(agent_id),
            lit(&entry.id),
        ));
    }
    script.push_str("COMMIT;\n");
    run_write(script).await
}
