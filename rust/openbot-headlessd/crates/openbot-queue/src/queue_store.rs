//! Durable mirror of the per-agent queue (`projection_queue_deliveries`).
//!
//! The queue itself stays authoritative in `queue.rs`: a turn never fails
//! because of the disk. This module only mirrors the pending deliveries into
//! the same `openbot.db` the tasks/threads projections use, so a host
//! restart resumes what the app already saw as queued instead of dropping
//! it silently. The table is created lazily with `IF NOT EXISTS`, through
//! the same persistent-connection helpers, with no migration framework.
//!
//! Only delivery fields are stored — never the request body wholesale, a
//! credential or an attachment path. The worker's replay body is rebuilt
//! from `text`, `attachment_draft_ids` and `reply_to_message_id` when the
//! row is read back, and a reloaded entry always waits again: the worker
//! that owned a `running` entry did not survive the restart.

use std::collections::HashSet;
use std::path::{Path, PathBuf};
use std::sync::{Mutex, OnceLock};

use openbot_core::SqliteError;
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

/// Database files whose table already exists in this process, so only
/// the first queue operation per file pays for the `CREATE TABLE`. Keyed
/// by path: production has exactly one file, while every test injects
/// its own scratch file and must not inherit another file's readiness.
fn schema_ready() -> &'static Mutex<HashSet<PathBuf>> {
    static READY: OnceLock<Mutex<HashSet<PathBuf>>> = OnceLock::new();
    READY.get_or_init(|| Mutex::new(HashSet::new()))
}

/// The `openbot.db` the queue mirrors into in production. The `*_at`
/// variants below take the path explicitly; the public wrappers resolve
/// it here, so production callers keep the exact same signatures.
#[cfg(not(test))]
fn db_file() -> PathBuf {
    openbot_core::db_path(&openbot_core::user_data_dir())
}

/// In tests the path comes from the calling test's [`ScratchDb`] guard —
/// never from the real user profile. A test that touches the store
/// without a guard fails loudly instead of writing into the profile.
#[cfg(test)]
fn db_file() -> PathBuf {
    TEST_DB_FILE.with(|slot| {
        slot.borrow().clone().expect(
            "queue_store: test touched the queue store without a ScratchDb; \
             refusing to use the real user database",
        )
    })
}

#[cfg(test)]
thread_local! {
    /// Scratch database of the test running on this thread. Each
    /// `#[tokio::test]` runs on its own thread with a current-thread
    /// runtime, so the slot never crosses between tests; the path is
    /// resolved to an owned `PathBuf` before any `spawn_blocking`.
    static TEST_DB_FILE: std::cell::RefCell<Option<PathBuf>> =
        const { std::cell::RefCell::new(None) };
}

/// RAII guard giving one test its own scratch database file, injected
/// through [`db_file`] for every store call the test makes (including
/// the ones `queue.rs` makes on its behalf). The directory is unique
/// per guard and removed on drop, so tests share no rows and need no
/// agent-id isolation against the disk mirror.
#[cfg(test)]
pub(crate) struct ScratchDb {
    dir: PathBuf,
}

#[cfg(test)]
impl ScratchDb {
    pub(crate) fn new() -> Self {
        use std::sync::atomic::{AtomicU64, Ordering};
        static SEQ: AtomicU64 = AtomicU64::new(0);
        let dir = std::env::temp_dir().join(format!(
            "openbot-headlessd-queue-test-{}-{}",
            std::process::id(),
            SEQ.fetch_add(1, Ordering::Relaxed)
        ));
        let _ = std::fs::create_dir_all(&dir);
        TEST_DB_FILE.with(|slot| *slot.borrow_mut() = Some(dir.join("openbot.db")));
        Self { dir }
    }

    /// The injected database file, for tests calling the `*_at`
    /// variants directly.
    pub(crate) fn path(&self) -> PathBuf {
        self.dir.join("openbot.db")
    }
}

#[cfg(test)]
impl Drop for ScratchDb {
    fn drop(&mut self) {
        TEST_DB_FILE.with(|slot| *slot.borrow_mut() = None);
        if let Ok(mut ready) = schema_ready().lock() {
            ready.remove(&self.path());
        }
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

/// Reads and writes share the core's persistent-connection helpers; the
/// connection carries a 5 s busy timeout, so a concurrent host write
/// waits the lock out instead of failing on the spot.
async fn run_read_at(db: &Path, query: String) -> Result<Vec<Value>, SqliteError> {
    let db = db.to_path_buf();
    // No outer timeout: the blocking task always runs to completion —
    // bounded by the lock wait inside `sqlite_query_rows_sync` plus the
    // connection's busy timeout — so a slow read reports its true result
    // instead of abandoning a write that later commits unseen.
    let joined = tokio::task::spawn_blocking(move || {
        openbot_core::sqlite_query_rows_sync(&db, &query, openbot_core::SQLITE_READ_TIMEOUT)
    })
    .await;
    // `joined` nests two levels: the blocking task's `JoinError`, then
    // the helper's `Result<Vec<Value>, SqliteError>`. Same collapse as
    // `sqlite_exec` in the core: the helper's error propagates, and a
    // `JoinError` maps to the same named error.
    match joined {
        Ok(result) => result,
        Err(_) => {
            eprintln!("queue: sqlite read failed");
            Err(SqliteError)
        }
    }
}

async fn run_write_at(db: &Path, script: String) -> Result<(), SqliteError> {
    let db = db.to_path_buf();
    // No outer timeout (see `run_read_at`): the task always runs to
    // completion, so the caller learns the write's true outcome.
    let joined = tokio::task::spawn_blocking(move || {
        openbot_core::sqlite_exec_script_sync(&db, &script, openbot_core::SQLITE_WRITE_TIMEOUT)
    })
    .await;
    // Same two-level nesting as `run_read_at` (see above).
    match joined {
        Ok(result) => result,
        Err(_) => {
            eprintln!("queue: sqlite write failed");
            Err(SqliteError)
        }
    }
}

async fn ensure_schema_at(db: &Path) -> Result<(), SqliteError> {
    if schema_ready()
        .lock()
        .map(|ready| ready.contains(db))
        .unwrap_or(false)
    {
        return Ok(());
    }
    run_write_at(db, SCHEMA_SQL.to_string()).await?;
    if let Ok(mut ready) = schema_ready().lock() {
        ready.insert(db.to_path_buf());
    }
    Ok(())
}

fn lit(value: &str) -> String {
    openbot_core::sql_lit(value)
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
pub async fn load(agent_id: &str) -> Result<Vec<QueuedMessage>, SqliteError> {
    load_at(&db_file(), agent_id).await
}

pub(crate) async fn load_at(
    db: &Path,
    agent_id: &str,
) -> Result<Vec<QueuedMessage>, SqliteError> {
    if !db.is_file() {
        return Ok(Vec::new());
    }
    ensure_schema_at(db).await?;
    let rows = run_read_at(
        db,
        format!(
            "SELECT delivery_id, message_id, client_message_id, text, attachments_json, \
         attachment_draft_ids_json, reply_to_message_id, status, position, created_at \
         FROM projection_queue_deliveries WHERE agent_id = {} \
         ORDER BY position ASC, delivery_id ASC;",
            lit(agent_id),
        ),
    )
    .await?;
    Ok(rows.iter().map(queued_from_row).collect())
}

/// Inserts one pending delivery. The stored position is greater than every
/// position already stored for the agent, so a reload keeps insertion order
/// even after finished deliveries left holes in the column.
pub async fn insert(agent_id: &str, entry: &QueuedMessage) -> Result<(), SqliteError> {
    insert_at(&db_file(), agent_id, entry).await
}

pub(crate) async fn insert_at(
    db: &Path,
    agent_id: &str,
    entry: &QueuedMessage,
) -> Result<(), SqliteError> {
    ensure_schema_at(db).await?;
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
    run_write_at(db, script).await
}

/// Updates the editable columns of one delivery (queue/update and the
/// queue/edit actions). The position is left alone: only a reorder decides
/// the stored order.
pub async fn update(agent_id: &str, entry: &QueuedMessage) -> Result<(), SqliteError> {
    update_at(&db_file(), agent_id, entry).await
}

pub(crate) async fn update_at(
    db: &Path,
    agent_id: &str,
    entry: &QueuedMessage,
) -> Result<(), SqliteError> {
    ensure_schema_at(db).await?;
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
    run_write_at(db, script).await
}

/// Removes one delivery row (idempotent: `finish` may beat `cancel`).
pub async fn delete(agent_id: &str, delivery_id: &str) -> Result<(), SqliteError> {
    delete_at(&db_file(), agent_id, delivery_id).await
}

pub(crate) async fn delete_at(
    db: &Path,
    agent_id: &str,
    delivery_id: &str,
) -> Result<(), SqliteError> {
    ensure_schema_at(db).await?;
    run_write_at(
        db,
        format!(
            "DELETE FROM projection_queue_deliveries WHERE agent_id = {} AND delivery_id = {};",
            lit(agent_id),
            lit(delivery_id),
        ),
    )
    .await
}

/// Rewrites the stored order after a steer/reorder, one transaction.
pub async fn save_positions(
    agent_id: &str,
    entries: &[QueuedMessage],
) -> Result<(), SqliteError> {
    if entries.is_empty() {
        return Ok(());
    }
    save_positions_at(&db_file(), agent_id, entries).await
}

pub(crate) async fn save_positions_at(
    db: &Path,
    agent_id: &str,
    entries: &[QueuedMessage],
) -> Result<(), SqliteError> {
    if entries.is_empty() {
        return Ok(());
    }
    ensure_schema_at(db).await?;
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
    run_write_at(db, script).await
}

#[cfg(test)]
mod tests {
    use super::*;

    fn entry(id: &str) -> QueuedMessage {
        QueuedMessage {
            id: id.to_string(),
            message_id: format!("m-{id}"),
            client_message_id: None,
            text: "hi".to_string(),
            attachments: Vec::new(),
            attachment_draft_ids: Vec::new(),
            reply_to_message_id: None,
            status: "queued".to_string(),
            editing: false,
            edit_id: None,
            turn_id: None,
            created_at: "2026-01-01T00:00:00.000Z".to_string(),
            body: json!({ "text": "hi" }),
        }
    }

    /// The injected path is the isolation boundary: the same agent id in
    /// two scratch databases sees only its own rows, and a fresh file
    /// gets its table even after another file already created one.
    #[tokio::test]
    async fn injected_paths_isolate_databases() {
        let first = ScratchDb::new();
        insert_at(&first.path(), "agent", &entry("d1"))
            .await
            .expect("insert into first db");
        assert_eq!(load_at(&first.path(), "agent").await.expect("load").len(), 1);

        let second = ScratchDb::new();
        assert!(
            load_at(&second.path(), "agent")
                .await
                .expect("load empty db")
                .is_empty(),
            "second database must not see the first one's rows"
        );
        insert_at(&second.path(), "agent", &entry("d2"))
            .await
            .expect("insert into second db");
        let rows = load_at(&second.path(), "agent").await.expect("load");
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].id, "d2");

        // The first database is untouched by the second one's writes.
        let rows = load_at(&first.path(), "agent").await.expect("load");
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].id, "d1");
    }
}
