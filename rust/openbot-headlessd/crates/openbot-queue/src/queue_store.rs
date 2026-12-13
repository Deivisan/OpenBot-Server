//! Durable mirror of the per-agent queue (`projection_queue_deliveries`).
//!
//! The queue itself lives in `queue.rs`; this module mirrors the pending
//! deliveries into the same `openbot.db` the tasks/threads projections
//! use, so a host restart resumes what the app already saw as queued
//! instead of dropping it silently. Write failures propagate to
//! `queue.rs`, which rolls the in-memory mutation back and lets the
//! route answer 500; read failures only lose hydration. The table is
//! created lazily with `IF NOT EXISTS`, through the same
//! persistent-connection helpers, with no migration framework.
//!
//! Only delivery fields are stored — never the request body wholesale, a
//! credential or an attachment path. The worker's replay body is rebuilt
//! from `text`, `attachment_draft_ids` and `reply_to_message_id` when the
//! row is read back, and a reloaded entry always waits again: the worker
//! that owned a `running` entry did not survive the restart.
//!
//! Which file: `OPENBOT_HEADLESS_USER_DATA` (read by
//! `openbot_core::user_data_dir`, outside `cfg(test)`) overrides the
//! profile directory in every build — that is the supported way to
//! point a test binary, a scratch host or a second instance at a
//! throwaway profile. This crate's own tests inject a `ScratchDb`
//! instead. Tests in OTHER crates link this crate without
//! `cfg(test)`, so neither injection applies there: without the env
//! override they would resolve the real user profile
//! (`$HOME/.config/OpenBot/openbot.db`) and write queue rows into it.
//! As a guard, a process whose executable lives under a cargo
//! `deps/` directory (i.e. a `cargo test` binary) and has no env
//! override is redirected to a scratch profile under the temp dir
//! unique to that process run, so cross-crate tests never write the
//! real profile by default (nor inherit a stale file when a pid is
//! reused by a later run); they still share that scratch file
//! within one test binary, so they must use unique agent ids or set
//! the env override to a directory of their own. The production
//! binary never lives under `deps/` and is unaffected.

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

/// True when `exe` looks like a `cargo test` binary: cargo puts test
/// executables in `<target>/<profile>/deps/`, while the shipped
/// `openbot-headlessd` binary never lives there.
fn is_test_binary(exe: &Path) -> bool {
    exe.parent()
        .and_then(Path::file_name)
        .is_some_and(|name| name == "deps")
}

/// Scratch profile directory for cross-crate tests, created once
/// per process run. The pid alone is reused across runs, so a
/// pid-only name could inherit a previous run's `openbot.db` (stale
/// rows, another test's readiness); the wall-clock nanos suffix
/// makes the name unique per run, and `create_dir` (never
/// `create_dir_all` on a guessed name) retries on the unlikely
/// collision instead of inheriting whatever is already there.
/// Cached in a `OnceLock`: uniqueness is per process run, not per
/// call — every resolution in this process must name the same file,
/// or reads and writes would land in different databases.
fn cross_crate_scratch_dir() -> &'static Path {
    static DIR: OnceLock<PathBuf> = OnceLock::new();
    DIR.get_or_init(|| loop {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let candidate = std::env::temp_dir().join(format!(
            "openbot-headlessd-queue-test-profile-{}-{nanos}",
            std::process::id()
        ));
        match std::fs::create_dir(&candidate) {
            Ok(()) => break candidate,
            Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => continue,
            // SQLite creates the file, not its parent directory;
            // if the temp dir itself is missing, one best-effort
            // `create_dir_all` is all the old pid-only path did.
            Err(_) => {
                let _ = std::fs::create_dir_all(&candidate);
                break candidate;
            }
        }
    })
}

/// Resolves the mirror file for a non-`cfg(test)` build. The env
/// override (`OPENBOT_HEADLESS_USER_DATA`, via `user_data_dir`) always
/// wins; without it, a test binary (this crate linked as a dependency
/// of another crate's tests) gets a scratch profile unique to this
/// process run instead of the real user profile, and production gets
/// the real profile. See the module header.
fn resolve_db_file(env_override: bool, exe: Option<&Path>) -> PathBuf {
    if !env_override && exe.is_some_and(is_test_binary) {
        return cross_crate_scratch_dir().join("openbot.db");
    }
    openbot_core::db_path(&openbot_core::user_data_dir())
}

/// The `openbot.db` the queue mirrors into in production. The `*_at`
/// variants below take the path explicitly; the public wrappers resolve
/// it here, so production callers keep the exact same signatures.
#[cfg(not(test))]
fn db_file() -> PathBuf {
    let env_override =
        std::env::var_os("OPENBOT_HEADLESS_USER_DATA").is_some_and(|value| !value.is_empty());
    resolve_db_file(env_override, std::env::current_exe().ok().as_deref())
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
    /// Injection this guard replaced; restored on drop so guards may
    /// nest (the inner guard's drop must not clear the outer one's
    /// database — same contract as `queue::TestQueue`).
    previous: Option<PathBuf>,
}

#[cfg(test)]
impl ScratchDb {
    pub(crate) fn new() -> Self {
        use std::sync::atomic::{AtomicU64, Ordering};
        static SEQ: AtomicU64 = AtomicU64::new(0);
        // pid + sequence + wall-clock nanos, created with `create_dir`
        // (never `create_dir_all` on a guessed name): a directory left
        // behind by a crashed run — possibly holding its `openbot.db`
        // — is never inherited; a collision just retries with a fresh
        // name.
        let dir = loop {
            let nanos = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_nanos())
                .unwrap_or(0);
            let candidate = std::env::temp_dir().join(format!(
                "openbot-headlessd-queue-test-{}-{}-{nanos}",
                std::process::id(),
                SEQ.fetch_add(1, Ordering::Relaxed)
            ));
            match std::fs::create_dir(&candidate) {
                Ok(()) => break candidate,
                Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => continue,
                Err(error) => panic!("ScratchDb: cannot create {}: {error}", candidate.display()),
            }
        };
        let previous = TEST_DB_FILE.with(|slot| slot.borrow_mut().replace(dir.join("openbot.db")));
        Self { dir, previous }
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
        TEST_DB_FILE.with(|slot| *slot.borrow_mut() = self.previous.take());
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
        // Keep the ids the 202 receipt reserved: a hydrated delivery must
        // persist its user row under the same messageId, or the app's
        // optimistic bubble can never dedupe after a host restart.
        map.insert(
            "__openbotQueueMessageId".to_string(),
            json!(string_field(row, "message_id")),
        );
        map.insert(
            "__openbotQueueDeliveryId".to_string(),
            json!(string_field(row, "delivery_id")),
        );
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

pub(crate) async fn load_at(db: &Path, agent_id: &str) -> Result<Vec<QueuedMessage>, SqliteError> {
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

/// Agent ids with at least one persisted delivery, sorted. Lets the
/// queue hydrate agents it has never seen this process (a restart
/// with pending deliveries but no per-agent access yet) instead of
/// reporting an empty active list. A host with no database yet reads
/// as empty, like [`load`].
pub async fn agent_ids() -> Result<Vec<String>, SqliteError> {
    agent_ids_at(&db_file()).await
}

pub(crate) async fn agent_ids_at(db: &Path) -> Result<Vec<String>, SqliteError> {
    if !db.is_file() {
        return Ok(Vec::new());
    }
    ensure_schema_at(db).await?;
    let rows = run_read_at(
        db,
        "SELECT DISTINCT agent_id FROM projection_queue_deliveries ORDER BY agent_id ASC;"
            .to_string(),
    )
    .await?;
    Ok(rows
        .iter()
        .map(|row| string_field(row, "agent_id"))
        .filter(|id| !id.is_empty())
        .collect())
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
pub async fn save_positions(agent_id: &str, entries: &[QueuedMessage]) -> Result<(), SqliteError> {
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

    #[test]
    fn hydrated_row_keeps_the_receipt_ids_in_the_replay_body() {
        let row = json!({
            "delivery_id": "del-1",
            "message_id": "msg-1",
            "client_message_id": null,
            "text": "hello",
            "attachments_json": "[]",
            "attachment_draft_ids_json": "[]",
            "reply_to_message_id": null,
            "status": "queued",
            "position": 1,
            "created_at": "2026-01-01T00:00:00.000Z",
        });
        let entry = queued_from_row(&row);
        assert_eq!(entry.id, "del-1");
        assert_eq!(entry.message_id, "msg-1");
        // A restart must not mint a new user message id: the app keeps
        // the 202 receipt id and dedupes its bubble by it.
        assert_eq!(entry.body["__openbotQueueMessageId"], "msg-1");
        assert_eq!(entry.body["__openbotQueueDeliveryId"], "del-1");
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
        assert_eq!(
            load_at(&first.path(), "agent").await.expect("load").len(),
            1
        );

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

    /// Guards nest like `TestQueue`: dropping the inner guard restores
    /// the outer guard's injection instead of clearing it, so the
    /// outer test keeps writing to its own database afterwards. Each
    /// guard also gets a fresh directory — never one a crashed run
    /// left behind with its `openbot.db` inside.
    #[tokio::test]
    async fn nested_scratch_dbs_restore_the_outer_injection() {
        let outer = ScratchDb::new();
        assert!(!outer.path().exists(), "fresh scratch dir, no inherited db");
        insert("agent", &entry("d-outer"))
            .await
            .expect("insert via outer injection");

        let inner = ScratchDb::new();
        assert_ne!(inner.path(), outer.path());
        assert!(!inner.path().exists(), "fresh scratch dir, no inherited db");
        assert!(
            load("agent").await.expect("load inner").is_empty(),
            "inner database must not see the outer one's rows"
        );
        insert("agent", &entry("d-inner"))
            .await
            .expect("insert via inner injection");
        drop(inner);

        // The outer injection is back: reads and writes hit the outer
        // database again, not the dropped inner one and not a panic.
        assert_eq!(db_file(), outer.path());
        let rows = load("agent").await.expect("load outer after inner drop");
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].id, "d-outer");
    }

    /// Cross-crate test isolation: without the env override, a cargo
    /// test binary (under `deps/`) resolves a scratch profile, never
    /// the real user profile; the env override and the production
    /// binary keep resolving through `user_data_dir`.
    #[test]
    fn test_binaries_without_env_override_never_resolve_the_real_profile() {
        let test_exe = Path::new("/tmp/target/debug/deps/openbot_features_a-0123abcd");
        let resolved = resolve_db_file(false, Some(test_exe));
        assert!(
            resolved.starts_with(std::env::temp_dir()),
            "test binary must resolve under the temp dir: {}",
            resolved.display()
        );
        assert_ne!(
            resolved,
            openbot_core::db_path(&openbot_core::user_data_dir()),
            "test binary must not resolve the real profile"
        );

        // Env override wins even for a test binary, and a production
        // path resolves exactly as before.
        let via_env = openbot_core::db_path(&openbot_core::user_data_dir());
        assert_eq!(resolve_db_file(true, Some(test_exe)), via_env);
        let prod_exe = Path::new("/usr/local/bin/openbot-headlessd");
        assert_eq!(resolve_db_file(false, Some(prod_exe)), via_env);
        assert_eq!(resolve_db_file(false, None), via_env);
    }

    /// The DISTINCT scan behind `active_agents` hydration: every agent
    /// with a persisted delivery, once, sorted; no file reads empty.
    #[tokio::test]
    async fn agent_ids_lists_each_persisted_agent_once() {
        let db = ScratchDb::new();
        assert!(agent_ids_at(&db.path())
            .await
            .expect("no file yet")
            .is_empty());
        insert_at(&db.path(), "agent-b", &entry("d1"))
            .await
            .expect("insert b");
        insert_at(&db.path(), "agent-a", &entry("d2"))
            .await
            .expect("insert a");
        insert_at(&db.path(), "agent-b", &entry("d3"))
            .await
            .expect("insert b again");
        assert_eq!(
            agent_ids_at(&db.path()).await.expect("agent ids"),
            vec!["agent-a".to_string(), "agent-b".to_string()]
        );
    }
}
