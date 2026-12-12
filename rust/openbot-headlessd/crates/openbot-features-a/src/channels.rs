// Full channel page (`channel-chats-v1` / `channel-delete-v1` /
//! `channel-task-cancel-v1`): read, command, delete, memories,
//! routines.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/channels-v1.ts`
//! in the fork (the routes) and `packages/contracts/src/ipc-chat-channels.ts`
//! (the capability names and the draft/task/message decoders):
//! * `POST /v1/channels/read` (`{channelId, beforeSequence?}` ->
//!   `{channel, messages[100], tasks, olderCursor, throughSequence}`).
//! * `POST /v1/channels/commands` (`{type, operationId, channelId, ...}` ->
//!   the channel). Types: save, archive, restore, read, send, stop,
//!   resume, reassign, cancel.
//! * `POST /v1/channels/delete` (`{channelId}` -> null, 204).
//! * `POST /v1/channels/memories` / `create` / `update` / `delete` /
//!   `clear` (list[64] / memory / memory / null / null).
//! * `POST /v1/channels/routines` / `create` / `update` / `delete` /
//!   `test` / `runs` (list[64] / routine / routine / null / run /
//!   list[100]).
//!
//! The list route (`GET /v1/channels`) already lives in `rpc.rs`
//! (`load_channels`); this module is the rest of the page. The channels-push
//! lane owns push, live voice, folders, attention and notification rules —
//! nothing here touches those.
//!
//! Storage is the Bun host's projection tables (migrations 0018/0019),
//! created lazily with the same DDL so a Rust-only host is self-sufficient:
//! `projection_channels`, `projection_channel_messages`,
//! `projection_channel_tasks`, `projection_channel_assignments`,
//! `projection_channel_contexts`, `projection_channel_summaries`,
//! `projection_channel_reads`, `projection_channel_memories`,
//! `projection_channel_routines`, `projection_channel_routine_triggers`,
//! `projection_channel_routine_runs`. Reads degrade honestly when a table
//! is missing (empty lists, never an error for a missing projection); writes
//! create the tables first.
//!
//! This host serves one user — the paired owner — so the Bun's team-role
//! gating (admin-only archive/restore/delete, cancel capability) does not
//! apply: the caller is the admin. The owner is the member `owner` /
//! `Owner` for message authors and read cursors, matching the fixture
//! convention in `rpc.rs`.
//!
//! Dispatch: `send` (and routine firing) only creates the message and the
//! task rows (`queued`); the work runs in [`wake_channel_work`], called
//! from the scheduler tick next to the agent routines. The wake runs the
//! turn through the ACP prompt with the owner agent's model (the same
//! primitive `send_chat` uses, but without persisting the message into the
//! agent's own thread — a channel turn must not pollute the agent's main
//! chat), appends the agent's reply as a channel message, and marks the
//! task `completed` / `failed`. `stop` pauses the task and, when that
//! task's turn is the one owning the shared turn lock (registered in
//! `CHANNEL_TURNS`, flag set after the scoped gates), cancels
//! that channel's scope through `cancel_scope`; a task still waiting behind another turn is
//! only paused — cancelling would hit the other turn — and its wake
//! discards the outcome because the task is no longer `running`.
//! `resume` only re-queues `paused`/`failed` tasks (400 otherwise).
//! Commands are idempotent by `operationId`: receipts keyed by
//! `(channelId, operationId)` plus a body hash replay an identical
//! retry without re-applying and reject a different body under the
//! same id with 400.
//!
//! Simplifications, all documented where they bite:
//! * No assignment/delivery rows and no per-agent channel context threads:
//!   the Bun routes a channel turn through its mailbox and a context
//!   thread per (channel, agent); this host runs the turn directly and the
//!   task row is the source of truth. Agent replies are captured from the
//!   prompt result, not from a context thread. The mailbox here is the
//!   task table itself: queued tasks drain in global insertion (rowid)
//!   order, and a resume/reassign moves its row to the back of the line,
//!   so a re-queued task never jumps ahead of work queued while it was
//!   stopped and never runs twice. The prompt context is rebuilt per turn
//!   from this channel's own messages only (see
//!   [`channel_context_prompt`]) — never another channel's, never the
//!   agent's main thread. The ACP session is scoped per
//!   (owner agent, channel) (`prompt_scoped` on
//!   `channel:<id>`), so provider session history is not shared with
//!   the agent's chat or other channels.
//! * `send` fans out one task per recipient (every channel member, or the
//!   single recipient when given), like the Bun. Replying to an agent
//!   message resumes that agent's paused/failed task when one exists.
//! * Channel-change notes (the `notes` the Bun route layer passes into
//!   `save`) are not posted: a save only changes the draft.
//! * The lead-change re-queue (`channelLeadRequired`) does not arise: every
//!   task this host creates has an owner.
//! * Routine runs are linked to their task through `requestMessageId`; the
//!   wake completes the run when it completes the task.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::collections::HashMap;
use std::fmt::Write as _;

/// The paired owner, as a channel member author and read-cursor owner.
const OWNER_ID: &str = "owner";
/// Display name for the owner member author.
const OWNER_NAME: &str = "Owner";
/// Read page size (the codec caps `messages` at 100).
const PAGE_LIMIT: usize = 100;
/// Settings list caps from the codec.
const SETTINGS_LIMIT: usize = 64;
/// Routine runs list cap from the codec.
const RUNS_LIMIT: usize = 100;
/// Tasks the wake runs per tick (the agent routines take 8).
const WAKE_TASK_LIMIT: usize = 4;
/// Channel routines the wake fires per tick.
const WAKE_ROUTINE_LIMIT: usize = 4;
/// The Bun's default expected result for a channel task.
const TASK_EXPECTED_RESULT: &str = "Complete the requested work and report the result.";
/// Error text for a stopped task (Bun `error.backend.channelTaskStopped`).
const TASK_STOPPED: &str = "Stopped. Continue or reassign this task.";

/// DDL for the channel projections, copied from the Bun host's migrations
/// 0018 (`CHANNEL_SCHEMA_SQL`) and 0019 (`CHANNEL_SETTINGS_SCHEMA_SQL`).
/// Includes the 0008 baseline thread table required by the context FK.
/// `IF NOT EXISTS` throughout: a database the Bun already migrated meets
/// its own tables, and a Rust-only database gains them.
const CHANNEL_DDL: &str = "
  CREATE TABLE IF NOT EXISTS projection_threads (
    thread_id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    title TEXT NOT NULL,
    active_turn_id TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_channels (
    channel_id TEXT PRIMARY KEY,
    channel_json TEXT NOT NULL CHECK(json_valid(channel_json))
  );
  CREATE TABLE IF NOT EXISTS projection_channel_messages (
    channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
    message_id TEXT NOT NULL,
    sequence INTEGER NOT NULL,
    message_json TEXT NOT NULL CHECK(json_valid(message_json)),
    PRIMARY KEY(channel_id, message_id)
  );
  CREATE INDEX IF NOT EXISTS channel_messages_sequence ON projection_channel_messages(channel_id, sequence);
  CREATE TABLE IF NOT EXISTS projection_channel_tasks (
    task_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
    task_json TEXT NOT NULL CHECK(json_valid(task_json))
  );
  CREATE INDEX IF NOT EXISTS channel_tasks_channel ON projection_channel_tasks(channel_id);
  CREATE TABLE IF NOT EXISTS projection_channel_assignments (
    assignment_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
    task_id TEXT NOT NULL REFERENCES projection_channel_tasks(task_id),
    delivery_id TEXT UNIQUE,
    assignment_json TEXT NOT NULL CHECK(json_valid(assignment_json))
  );
  CREATE INDEX IF NOT EXISTS channel_assignments_channel ON projection_channel_assignments(channel_id);
  CREATE TABLE IF NOT EXISTS projection_channel_contexts (
    channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
    agent_id TEXT NOT NULL,
    thread_id TEXT NOT NULL UNIQUE REFERENCES projection_threads(thread_id),
    session_id TEXT,
    through_sequence INTEGER NOT NULL DEFAULT 0,
    summary_version INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(channel_id, agent_id)
  );
  CREATE TABLE IF NOT EXISTS projection_channel_summaries (
    channel_id TEXT PRIMARY KEY REFERENCES projection_channels(channel_id),
    version INTEGER NOT NULL,
    through_sequence INTEGER NOT NULL,
    text TEXT NOT NULL
  );
  CREATE TABLE IF NOT EXISTS projection_channel_reads (
    channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
    member_id TEXT NOT NULL,
    through_sequence INTEGER NOT NULL,
    PRIMARY KEY(channel_id, member_id)
  );
  CREATE TABLE IF NOT EXISTS projection_channel_memories (
    memory_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id) ON DELETE CASCADE,
    text TEXT NOT NULL,
    normalized_text TEXT NOT NULL,
    origin TEXT NOT NULL CHECK(origin IN ('automatic', 'manual')),
    source_turn_id TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(channel_id, normalized_text)
  );
  CREATE INDEX IF NOT EXISTS channel_memories_channel
    ON projection_channel_memories(channel_id, updated_at DESC, memory_id);
  CREATE TABLE IF NOT EXISTS projection_channel_routines (
    routine_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    instruction TEXT NOT NULL,
    active INTEGER NOT NULL CHECK(active IN (0, 1)),
    timezone TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL
  );
  CREATE INDEX IF NOT EXISTS channel_routines_channel
    ON projection_channel_routines(channel_id, updated_at DESC, routine_id);
  CREATE TABLE IF NOT EXISTS projection_channel_routine_triggers (
    trigger_id TEXT PRIMARY KEY,
    routine_id TEXT NOT NULL REFERENCES projection_channel_routines(routine_id) ON DELETE CASCADE,
    schedule_json TEXT NOT NULL CHECK(json_valid(schedule_json)),
    next_run_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(routine_id)
  );
  CREATE INDEX IF NOT EXISTS channel_routine_triggers_due
    ON projection_channel_routine_triggers(next_run_at, routine_id);
  CREATE TABLE IF NOT EXISTS projection_channel_routine_runs (
    run_id TEXT PRIMARY KEY,
    routine_id TEXT NOT NULL REFERENCES projection_channel_routines(routine_id) ON DELETE CASCADE,
    channel_id TEXT NOT NULL,
    trigger_id TEXT,
    run_kind TEXT NOT NULL CHECK(run_kind IN ('scheduled', 'manual')),
    scheduled_for TEXT NOT NULL,
    routine_name TEXT NOT NULL,
    instruction TEXT NOT NULL,
    request_message_id TEXT,
    status TEXT NOT NULL CHECK(status IN (
      'queued', 'running', 'needs-attention', 'succeeded', 'failed', 'cancelled'
    )),
    error TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    last_event_sequence INTEGER NOT NULL,
    UNIQUE(trigger_id, scheduled_for)
  );
  CREATE INDEX IF NOT EXISTS channel_routine_runs_routine
    ON projection_channel_routine_runs(routine_id, created_at DESC, run_id);
  CREATE UNIQUE INDEX IF NOT EXISTS channel_routine_runs_request
    ON projection_channel_routine_runs(request_message_id) WHERE request_message_id IS NOT NULL;
";

/// Serialises channel writes in this process so a message sequence
/// (`MAX(sequence) + 1`) allocated by one send cannot collide with another.
/// The Bun host never runs concurrently with this host, so a process-wide
/// lock is enough; it is never held across a turn.
static CHANNEL_WRITE_LOCK: std::sync::OnceLock<tokio::sync::Mutex<()>> = std::sync::OnceLock::new();

fn channel_write_lock() -> &'static tokio::sync::Mutex<()> {
    CHANNEL_WRITE_LOCK.get_or_init(|| tokio::sync::Mutex::new(()))
}

/// Operation receipts for `POST /v1/channels/commands`: the Bun store
/// treats `operationId` as an idempotency key, and so does this host
/// now. Keyed by `(channelId, operationId)` with a hash of the whole
/// command body: an identical retry returns the stored channel without
/// re-applying (no duplicate message/task, no double revision bump),
/// and the same `operationId` with a different body is an honest 400
/// instead of silently applying a second, different command under one
/// key. In-memory only (a restart forgets receipts, like the RPC
/// idempotency cache) and bounded FIFO.
const OPERATION_RECEIPTS_LIMIT: usize = 1_000;

struct OperationReceipt {
    body_hash: u64,
    response: Value,
}

#[derive(Default)]
struct OperationReceipts {
    entries: HashMap<(String, String), OperationReceipt>,
    order: std::collections::VecDeque<(String, String)>,
}

/// The receipts lock is a tokio mutex held across lookup + execute +
/// store in `command`, so a concurrent duplicate cannot slip between
/// the lookup and the store and apply twice. That serialises channel
/// commands, which the channel write lock already did for every
/// mutation; no command runs a turn inline (the wake does), so the
/// hold is bounded by database work.
static OPERATION_RECEIPTS: std::sync::OnceLock<tokio::sync::Mutex<OperationReceipts>> =
    std::sync::OnceLock::new();

fn operation_receipts() -> &'static tokio::sync::Mutex<OperationReceipts> {
    OPERATION_RECEIPTS.get_or_init(|| tokio::sync::Mutex::new(OperationReceipts::default()))
}

/// Canonical JSON for hashing: object keys sorted recursively, so a
/// retry that serialises the same body in another key order still
/// matches its receipt.
fn canonical_json(value: &Value, out: &mut String) {
    match value {
        Value::Object(map) => {
            let mut keys: Vec<&String> = map.keys().collect();
            keys.sort();
            out.push('{');
            for (index, key) in keys.iter().enumerate() {
                if index > 0 {
                    out.push(',');
                }
                out.push_str(&serde_json::to_string(key).unwrap_or_default());
                out.push(':');
                canonical_json(&map[*key], out);
            }
            out.push('}');
        }
        Value::Array(items) => {
            out.push('[');
            for (index, item) in items.iter().enumerate() {
                if index > 0 {
                    out.push(',');
                }
                canonical_json(item, out);
            }
            out.push(']');
        }
        other => out.push_str(&other.to_string()),
    }
}

/// FNV-1a (64-bit) over the canonical command body. Non-crypto is
/// enough: it only tells "same command" from "different command" for
/// one operation id, it authenticates nothing.
fn command_body_hash(body: &Value) -> u64 {
    let mut canonical = String::new();
    canonical_json(body, &mut canonical);
    let mut hash: u64 = 0xcbf2_9ce4_8422_2325;
    for byte in canonical.as_bytes() {
        hash ^= u64::from(*byte);
        hash = hash.wrapping_mul(0x0000_0100_0000_01b3);
    }
    hash
}

/// The same `(channelId, operationId)` already receipted a different
/// command body.
struct OperationConflict;

impl OperationReceipts {
    /// Stored response for an identical retry, `Err(OperationConflict)`
    /// for the same operation id carrying a different body, `Ok(None)`
    /// when fresh.
    fn lookup(
        &self,
        channel_id: &str,
        operation_id: &str,
        body_hash: u64,
    ) -> Result<Option<Value>, OperationConflict> {
        match self
            .entries
            .get(&(channel_id.to_string(), operation_id.to_string()))
        {
            None => Ok(None),
            Some(receipt) if receipt.body_hash == body_hash => Ok(Some(receipt.response.clone())),
            Some(_) => Err(OperationConflict),
        }
    }

    fn store(&mut self, channel_id: &str, operation_id: &str, body_hash: u64, response: Value) {
        let key = (channel_id.to_string(), operation_id.to_string());
        if self.entries.contains_key(&key) {
            return;
        }
        self.order.push_back(key.clone());
        self.entries.insert(
            key,
            OperationReceipt {
                body_hash,
                response,
            },
        );
        while self.entries.len() > OPERATION_RECEIPTS_LIMIT {
            let Some(oldest) = self.order.pop_front() else {
                break;
            };
            self.entries.remove(&oldest);
        }
    }
}

/// In-flight channel turns, task id -> "this turn owns the shared turn
/// lock". Registered by `run_channel_turn` before it waits on
/// the scoped gates, flipped true only after they are acquired, and
/// removed on drop. `stop` consults it so the scoped cancel is only
/// sent when the stopped task is
/// the turn actually running, never to cancel somebody else's turn
/// queued ahead of it.
static CHANNEL_TURNS: std::sync::OnceLock<ChannelTurns> = std::sync::OnceLock::new();

type ChannelTurns =
    std::sync::Mutex<HashMap<String, std::sync::Arc<std::sync::atomic::AtomicBool>>>;

/// ACP session thread id for one channel: the channel turn's scope is
/// `(owner agent, channel:<id>)`, distinct from the agent's own chat
/// thread and from every other channel.
fn channel_thread_id(channel_id: &str) -> String {
    format!("channel:{channel_id}")
}

fn channel_turns() -> &'static ChannelTurns {
    CHANNEL_TURNS.get_or_init(|| std::sync::Mutex::new(HashMap::new()))
}

struct ChannelTurnRegistration {
    task_id: String,
    owns_turn: std::sync::Arc<std::sync::atomic::AtomicBool>,
}

impl ChannelTurnRegistration {
    fn register(task_id: &str) -> Self {
        let owns_turn = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        if let Ok(mut turns) = channel_turns().lock() {
            turns.insert(task_id.to_string(), std::sync::Arc::clone(&owns_turn));
        }
        Self {
            task_id: task_id.to_string(),
            owns_turn,
        }
    }

    /// Call immediately after the scoped gates are acquired: from
    /// here this task's prompt is the scope a `stop` may cancel.
    fn mark_owns_turn(&self) {
        self.owns_turn
            .store(true, std::sync::atomic::Ordering::SeqCst);
    }
}

impl Drop for ChannelTurnRegistration {
    fn drop(&mut self) {
        if let Ok(mut turns) = channel_turns().lock() {
            // Only remove our own registration: a second run of the
            // same task may have replaced it meanwhile.
            if turns
                .get(&self.task_id)
                .is_some_and(|flag| std::sync::Arc::ptr_eq(flag, &self.owns_turn))
            {
                turns.remove(&self.task_id);
            }
        }
    }
}

/// True while `task_id`'s turn is registered *and* owns the turn lock.
/// A stopped task still waiting behind another turn reads false, so
/// `stop` pauses it without cancelling the other turn; its wake then
/// discards the outcome because the task is no longer `running`.
fn channel_turn_owns_lock(task_id: &str) -> bool {
    channel_turns()
        .lock()
        .ok()
        .and_then(|turns| turns.get(task_id).cloned())
        .is_some_and(|flag| flag.load(std::sync::atomic::Ordering::SeqCst))
}

/// Creates the channel tables when missing. Cheap (`IF NOT EXISTS`) and
/// called by every write path; reads use `existing_tables` instead and
/// degrade to empty when the tables are absent.
async fn ensure_channel_tables(ctx: &Ctx) -> Result<(), RpcError> {
    sqlite_exec(ctx, CHANNEL_DDL)
        .await
        .map_err(|_| RpcError::host_error("cannot create the channel tables"))?;
    Ok(())
}

/// Runs a write script, mapping a failure to a host error.
async fn channel_exec(ctx: &Ctx, script: &str) -> Result<(), RpcError> {
    sqlite_exec(ctx, script)
        .await
        .map_err(|_| RpcError::host_error("cannot write the channel store"))?;
    Ok(())
}

fn not_found(what: &str) -> RpcError {
    RpcError::new("not_found", what, 404)
}

/// A required identifier field (`[A-Za-z0-9:_-]{1,128}`, the repo's
/// `is_identifier` — channel and agent ids are UUIDs, which fit).
fn req_id(body: &Value, key: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{key} is required")))
}

/// An optional identifier field: absent or null is `None`, anything else
/// must be an identifier.
fn opt_id(body: &Value, key: &str) -> Result<Option<String>, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(id)) if is_identifier(id) => Ok(Some(id.clone())),
        Some(_) => Err(invalid_request(&format!("{key} is invalid"))),
    }
}

/// A required text field within a UTF-16-unit budget (JS `.length`).
fn req_text(body: &Value, key: &str, max_units: usize) -> Result<String, RpcError> {
    let text = body
        .get(key)
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request(&format!("{key} is required")))?;
    if !utf16_len_ok(text, max_units) {
        return Err(invalid_request(&format!("{key} is too long")));
    }
    Ok(text.to_string())
}

/// The stored channel JSON for one channel, or `None` when the table or the
/// row is missing.
async fn load_channel_json(ctx: &Ctx, channel_id: &str) -> Result<Option<Value>, RpcError> {
    let tables = threads::existing_tables(ctx, &["projection_channels"]).await;
    if !threads::has_table(&tables, "projection_channels") {
        return Ok(None);
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT channel_json FROM projection_channels WHERE channel_id = {} LIMIT 1;",
            sql_lit(channel_id)
        ),
    )
    .await?;
    let Some(row) = rows.into_iter().next() else {
        return Ok(None);
    };
    Ok(row
        .get("channel_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok()))
}

/// The channel object the wire expects, normalised the way `load_channels`
/// in `rpc.rs` does (missing fields degrade to empty, never an error).
fn channel_wire(stored: &Value) -> Option<Value> {
    let id = stored.get("id").and_then(Value::as_str)?;
    if !is_identifier(id) {
        return None;
    }
    let members: Vec<Value> = stored
        .get("members")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .take(500)
                .filter_map(|m| {
                    m.get("agentId")
                        .and_then(Value::as_str)
                        .filter(|a| is_identifier(a))
                        .map(|a| json!({"agentId": a}))
                })
                .collect()
        })
        .unwrap_or_default();
    let lead_agent_id: Value = match stored.get("leadAgentId") {
        Some(Value::String(s)) if is_identifier(s) => json!(s),
        _ => Value::Null,
    };
    Some(json!({
        "id": id,
        "name": truncate_utf16(stored.get("name").and_then(Value::as_str).unwrap_or(""), 80),
        "title": truncate_utf16(stored.get("title").and_then(Value::as_str).unwrap_or(""), 120),
        "instructions": truncate_utf16(stored.get("instructions").and_then(Value::as_str).unwrap_or(""), 2_000),
        "members": members,
        "leadAgentId": lead_agent_id,
        "archived": stored.get("archived").and_then(Value::as_bool).unwrap_or(false),
        "revision": stored.get("revision").and_then(Value::as_u64).unwrap_or(0),
        "createdAt": stored.get("createdAt").and_then(Value::as_str).filter(|s| !s.is_empty()).map(|s| truncate_utf16(s, 80)).unwrap_or_else(|| "1970-01-01T00:00:00Z".to_string()),
    }))
}

/// Loads the channel or returns a 404.
async fn require_channel(ctx: &Ctx, channel_id: &str) -> Result<Value, RpcError> {
    let stored = load_channel_json(ctx, channel_id)
        .await?
        .ok_or_else(|| not_found("Channel not found."))?;
    channel_wire(&stored).ok_or_else(|| not_found("Channel not found."))
}

/// Member agent ids of a channel wire object, in order.
fn channel_members(channel: &Value) -> Vec<String> {
    channel
        .get("members")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(|m| m.get("agentId").and_then(Value::as_str).map(str::to_string))
                .collect()
        })
        .unwrap_or_default()
}

/// Agent id -> display name, from the agent projections.
async fn agent_names(ctx: &Ctx) -> HashMap<String, String> {
    let mut out = HashMap::new();
    if let Ok(rows) = load_agents(ctx).await {
        for row in rows {
            let name = row
                .bot
                .get("name")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .unwrap_or(&row.id)
                .to_string();
            out.insert(row.id, name);
        }
    }
    out
}

/// Agent ids this host knows, for member validation on save.
async fn known_agent_ids(ctx: &Ctx) -> HashMap<String, ()> {
    match load_agents(ctx).await {
        Ok(rows) => rows.into_iter().map(|row| (row.id, ())).collect(),
        Err(_) => HashMap::new(),
    }
}

/// Emits a `channels-changed` event for a mutated channel, when a live
/// events channel exists. Best-effort: a missing subscriber is not an error.
async fn notify_channel(ctx: &Ctx, channel_id: &str, revision: u64) {
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(
            events,
            json!({"type": "channels-changed", "channelId": channel_id, "revision": revision}),
        )
        .await;
    }
}

async fn notify_channel_settings(ctx: &Ctx, kind: &str, channel_id: &str) {
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(events, json!({"type": kind, "channelId": channel_id})).await;
    }
}

/// A task row as stored (`task_json`), parsed.
async fn load_task(ctx: &Ctx, task_id: &str) -> Result<Option<Value>, RpcError> {
    let tables = threads::existing_tables(ctx, &["projection_channel_tasks"]).await;
    if !threads::has_table(&tables, "projection_channel_tasks") {
        return Ok(None);
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT task_json FROM projection_channel_tasks WHERE task_id = {} LIMIT 1;",
            sql_lit(task_id)
        ),
    )
    .await?;
    Ok(rows.into_iter().next().and_then(|row| {
        row.get("task_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
    }))
}

/// All task rows of a channel, in insertion order.
async fn load_tasks(ctx: &Ctx, channel_id: &str) -> Result<Vec<Value>, RpcError> {
    let tables = threads::existing_tables(ctx, &["projection_channel_tasks"]).await;
    if !threads::has_table(&tables, "projection_channel_tasks") {
        return Ok(Vec::new());
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT task_json FROM projection_channel_tasks WHERE channel_id = {} ORDER BY rowid;",
            sql_lit(channel_id)
        ),
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| {
            row.get("task_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
        })
        .collect())
}

/// Writes one task row (whole JSON, the Bun store's unit of write).
fn save_task_sql(task: &Value) -> Result<String, RpcError> {
    let id = task
        .get("id")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("task id is required"))?;
    let channel_id = task
        .get("channelId")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("task channelId is required"))?;
    let json = serde_json::to_string(task)
        .map_err(|_| RpcError::host_error("cannot serialise the task"))?;
    Ok(format!(
        "UPDATE projection_channel_tasks SET task_json = {} WHERE task_id = {} AND channel_id = {};\n",
        sql_lit(&json),
        sql_lit(id),
        sql_lit(channel_id)
    ))
}

/// Writes one task row *and* moves it to the back of the mailbox: the
/// wake drains queued tasks by rowid, so a resumed/reassigned task must
/// take a fresh rowid or it would jump ahead of tasks queued while it
/// was stopped (its original insertion point). Updating `rowid` keeps
/// the `task_id` identity (and any assignment rows referencing it)
/// intact, unlike delete+insert. Each statement re-reads `MAX(rowid)`,
/// so several re-queues in one script keep their relative order.
fn requeue_task_sql(task: &Value) -> Result<String, RpcError> {
    let id = task
        .get("id")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("task id is required"))?;
    let channel_id = task
        .get("channelId")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("task channelId is required"))?;
    let json = serde_json::to_string(task)
        .map_err(|_| RpcError::host_error("cannot serialise the task"))?;
    Ok(format!(
        "UPDATE projection_channel_tasks SET task_json = {}, \
         rowid = (SELECT COALESCE(MAX(rowid), 0) + 1 FROM projection_channel_tasks) \
         WHERE task_id = {} AND channel_id = {};\n",
        sql_lit(&json),
        sql_lit(id),
        sql_lit(channel_id)
    ))
}

/// The Bun's `terminal()`: only `completed` and `cancelled` end a task;
/// `failed` can still be resumed or cancelled.
fn task_terminal(task: &Value) -> bool {
    matches!(
        task.get("state").and_then(Value::as_str),
        Some("completed") | Some("cancelled")
    )
}

/// A task plus its descendants (same `rootTaskId`). This host only creates
/// root tasks, so it is usually just the task itself; the lookup keeps the
/// shape right if subtasks ever appear.
fn task_descendants(tasks: &[Value], task: &Value) -> Vec<Value> {
    let root = task
        .get("rootTaskId")
        .and_then(Value::as_str)
        .unwrap_or_default();
    tasks
        .iter()
        .filter(|t| t.get("rootTaskId").and_then(Value::as_str) == Some(root))
        .cloned()
        .collect()
}

/// Writes a channel row (whole JSON) and bumps its revision by one.
fn save_channel_sql(stored: &Value) -> Result<String, RpcError> {
    let id = stored
        .get("id")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("channel id is required"))?;
    let json = serde_json::to_string(stored)
        .map_err(|_| RpcError::host_error("cannot serialise the channel"))?;
    Ok(format!(
        "UPDATE projection_channels SET channel_json = {} WHERE channel_id = {};\n",
        sql_lit(&json),
        sql_lit(id)
    ))
}

/// `POST /v1/channels/read`: the channel, its latest 100 messages before
/// `beforeSequence`, all its tasks, and the paging cursors. Deleted
/// messages (the Bun's `SHOWN_MESSAGE_SQL`) never appear.
pub async fn read_channel(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let before = match body.get("beforeSequence") {
        None | Some(Value::Null) => None,
        Some(Value::Number(n)) => Some(
            n.as_u64()
                .ok_or_else(|| invalid_request("beforeSequence is invalid"))?,
        ),
        Some(_) => return Err(invalid_request("beforeSequence is invalid")),
    };
    let channel = require_channel(ctx, &channel_id).await?;
    let tables = threads::existing_tables(
        ctx,
        &["projection_channel_messages", "projection_channel_tasks"],
    )
    .await;
    let has_messages = threads::has_table(&tables, "projection_channel_messages");
    let mut messages: Vec<Value> = Vec::new();
    let mut through_sequence: u64 = 0;
    let mut older_cursor: Value = Value::Null;
    if has_messages {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT message_json, sequence FROM projection_channel_messages \
                 WHERE channel_id = {} \
                   AND (instr(message_json, '\\\"deleted\\\"') = 0 OR json_extract(message_json, '$.deleted') IS NOT 1) \
                   {} \
                 ORDER BY sequence DESC LIMIT {};",
                sql_lit(&channel_id),
                match before {
                    Some(n) => format!("AND sequence < {n}"),
                    None => String::new(),
                },
                PAGE_LIMIT + 1,
            ),
        )
        .await?;
        let mut page: Vec<(u64, Value)> = rows
            .iter()
            .filter_map(|row| {
                let sequence = row.get("sequence").and_then(Value::as_u64)?;
                let parsed = row
                    .get("message_json")
                    .and_then(Value::as_str)
                    .and_then(|text| serde_json::from_str::<Value>(text).ok())?;
                Some((sequence, parsed))
            })
            .collect();
        // One extra row tells whether an older page exists.
        let has_older = page.len() > PAGE_LIMIT;
        if has_older {
            page.truncate(PAGE_LIMIT);
        }
        if has_older {
            if let Some((oldest, _)) = page.last() {
                older_cursor = json!(oldest);
            }
        }
        page.reverse();
        messages = page.into_iter().map(|(_, value)| value).collect();
        let max_rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COALESCE(MAX(sequence), 0) AS max_sequence FROM projection_channel_messages \
                 WHERE channel_id = {};",
                sql_lit(&channel_id)
            ),
        )
        .await?;
        through_sequence = max_rows
            .first()
            .and_then(|row| row.get("max_sequence"))
            .and_then(Value::as_u64)
            .unwrap_or(0);
    }
    let tasks = load_tasks(ctx, &channel_id).await?;
    Ok(json!({
        "channel": channel,
        "messages": messages,
        "tasks": tasks,
        "olderCursor": older_cursor,
        "throughSequence": through_sequence,
    }))
}

/// `POST /v1/channels/commands`: the nine command types. Returns the
/// channel wire object, like the Bun route (200).
pub async fn command(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let kind = body
        .get("type")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("type is required"))?;
    let channel_id = req_id(body, "channelId")?;
    // `operationId` is an idempotency key (Bun store parity): receipts
    // keyed by `(channelId, operationId)` + body hash. An identical
    // retry returns the stored channel without re-applying; the same
    // id with a different body is an honest 400. Only successful
    // commands are receipted — a failed one may be retried for real.
    // The receipts lock is held across execute+store (see
    // `OPERATION_RECEIPTS`), so concurrent duplicates cannot both run.
    let operation_id = req_id(body, "operationId")?;
    let body_hash = command_body_hash(body);
    let mut receipts = operation_receipts().lock().await;
    match receipts.lookup(&channel_id, &operation_id, body_hash) {
        Ok(Some(response)) => return Ok(response),
        Ok(None) => {}
        Err(OperationConflict) => {
            return Err(invalid_request(
                "operationId was already used for a different channel command",
            ));
        }
    }
    let response = match kind {
        "save" => command_save(ctx, body, &channel_id).await,
        "archive" => command_archive(ctx, &channel_id, true).await,
        "restore" => command_archive(ctx, &channel_id, false).await,
        "read" => command_read(ctx, body, &channel_id).await,
        "send" => command_send(ctx, body, &channel_id).await,
        "stop" | "resume" | "reassign" | "cancel" => {
            command_task(ctx, body, &channel_id, kind).await
        }
        _ => Err(invalid_request("unknown channel command type")),
    }?;
    receipts.store(&channel_id, &operation_id, body_hash, response.clone());
    Ok(response)
}

/// Validates a save draft against the codec: name/title/instructions
/// budgets (UTF-16 units), at most 500 members, a lead that is a member.
/// A draft with a `purpose` field uses it as the instructions, like the
/// codec.
fn parse_draft(body: &Value) -> Result<Value, RpcError> {
    let draft = body
        .get("draft")
        .filter(|value| value.is_object())
        .ok_or_else(|| invalid_request("draft is required"))?;
    let instructions = draft
        .get("instructions")
        .and_then(Value::as_str)
        .map(str::to_string)
        .or_else(|| {
            draft
                .get("purpose")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .unwrap_or_default();
    let name = req_text(draft, "name", 80)?;
    if name.trim().is_empty() {
        return Err(invalid_request("draft name is required"));
    }
    let title = req_text(draft, "title", 120)?;
    if !utf16_len_ok(&instructions, 2_000) {
        return Err(invalid_request("draft instructions are too long"));
    }
    let members = draft
        .get("members")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("draft members are required"))?;
    if members.len() > 500 {
        return Err(invalid_request("draft has too many members"));
    }
    let mut member_ids = Vec::new();
    for member in members {
        let agent_id = member
            .get("agentId")
            .and_then(Value::as_str)
            .filter(|id| is_identifier(id))
            .ok_or_else(|| invalid_request("draft member agentId is invalid"))?;
        member_ids.push(agent_id.to_string());
    }
    if member_ids.len()
        != member_ids
            .iter()
            .collect::<std::collections::HashSet<_>>()
            .len()
    {
        return Err(invalid_request("draft has duplicate members"));
    }
    let lead = opt_id(draft, "leadAgentId")?;
    if let Some(lead) = &lead {
        if !member_ids.iter().any(|id| id == lead) {
            return Err(invalid_request("draft leadAgentId is not a member"));
        }
    }
    Ok(json!({
        "name": name,
        "title": title,
        "instructions": instructions,
        "members": member_ids.iter().map(|id| json!({"agentId": id})).collect::<Vec<Value>>(),
        "leadAgentId": lead,
    }))
}

/// `save`: create the channel named by `channelId`, or update it when
/// `update` is true. New members must be known agents (existing members
/// stay valid even if the agent is gone); tasks owned by a removed member
/// pause with the Bun's `channelAssigneeRemoved` error.
async fn command_save(ctx: &Ctx, body: &Value, channel_id: &str) -> Result<Value, RpcError> {
    let draft = parse_draft(body)?;
    let update = body.get("update").and_then(Value::as_bool).unwrap_or(false);
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    let existing = load_channel_json(ctx, channel_id).await?;
    if existing.is_none() && update {
        return Err(not_found("Channel not found."));
    }
    let known = known_agent_ids(ctx).await;
    let existing_members: Vec<String> = existing
        .as_ref()
        .and_then(channel_wire)
        .map(|wire| channel_members(&wire))
        .unwrap_or_default();
    let draft_members_list: Vec<Value> = draft
        .get("members")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    for member in &draft_members_list {
        let agent_id = member.get("agentId").and_then(Value::as_str).unwrap_or("");
        if !existing_members.iter().any(|id| id == agent_id) && !known.contains_key(agent_id) {
            return Err(invalid_request("draft member is not a known agent"));
        }
    }
    let stored = match existing {
        Some(mut stored) => {
            // Update: draft fields replace the channel's, revision + 1,
            // `createdAt` and `archived` preserved.
            let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
            if let Some(map) = stored.as_object_mut() {
                for (key, value) in draft.as_object().unwrap() {
                    map.insert(key.clone(), value.clone());
                }
                map.insert("revision".to_string(), json!(revision + 1));
            }
            stored
        }
        None => {
            let mut channel = draft.clone();
            if let Some(map) = channel.as_object_mut() {
                map.insert("id".to_string(), json!(channel_id));
                map.insert("archived".to_string(), json!(false));
                map.insert("revision".to_string(), json!(0));
                map.insert("createdAt".to_string(), json!(now_rfc3339_millis()));
            }
            channel
        }
    };
    // Pause non-terminal tasks owned by an agent the draft removed.
    let tasks = load_tasks(ctx, channel_id).await?;
    let draft_members: Vec<String> = draft
        .get("members")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(|m| m.get("agentId").and_then(Value::as_str).map(str::to_string))
                .collect()
        })
        .unwrap_or_default();
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    let _ = writeln!(
        script,
        "INSERT INTO projection_channels(channel_id, channel_json) VALUES ({}, {}) \
         ON CONFLICT(channel_id) DO UPDATE SET channel_json = excluded.channel_json;",
        sql_lit(channel_id),
        sql_lit(
            &serde_json::to_string(&stored)
                .map_err(|_| RpcError::host_error("cannot serialise the channel"))?
        )
    );
    let mut paused = 0usize;
    for mut task in tasks {
        let owner = task
            .get("ownerAgentId")
            .and_then(Value::as_str)
            .unwrap_or("");
        if owner.is_empty() || task_terminal(&task) {
            continue;
        }
        if draft_members.iter().any(|id| id == owner) {
            continue;
        }
        let revision = task.get("revision").and_then(Value::as_u64).unwrap_or(0);
        if let Some(map) = task.as_object_mut() {
            map.insert("state".to_string(), json!("paused"));
            map.insert("revision".to_string(), json!(revision + 1));
            map.insert(
                "error".to_string(),
                json!("The assignee was removed from the channel."),
            );
        }
        script.push_str(&save_task_sql(&task)?);
        paused += 1;
    }
    script.push_str("COMMIT;\n");
    channel_exec(ctx, &script).await?;
    if paused > 0 {
        eprintln!("channels: save paused {paused} task(s) of removed members in {channel_id}");
    }
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    drop(_guard);
    notify_channel(ctx, channel_id, revision).await;
    // `stored` is the channel JSON; the wire object is what the route returns.
    channel_wire(&stored).ok_or_else(|| not_found("Channel not found."))
}

/// `archive` / `restore`. Archive refuses while a task is running and
/// pauses every open task; restore clears `archived` and stamps the
/// Bun's stopped error onto paused tasks that have none.
async fn command_archive(ctx: &Ctx, channel_id: &str, archive: bool) -> Result<Value, RpcError> {
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    let mut stored = load_channel_json(ctx, channel_id)
        .await?
        .ok_or_else(|| not_found("Channel not found."))?;
    let tasks = load_tasks(ctx, channel_id).await?;
    if archive
        && tasks
            .iter()
            .any(|task| task.get("state").and_then(Value::as_str) == Some("running"))
    {
        return Err(invalid_request("the channel has a running task"));
    }
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    if archive {
        for mut task in tasks {
            if task_terminal(&task) {
                continue;
            }
            let revision = task.get("revision").and_then(Value::as_u64).unwrap_or(0);
            if let Some(map) = task.as_object_mut() {
                map.insert("state".to_string(), json!("paused"));
                map.insert("revision".to_string(), json!(revision + 1));
            }
            script.push_str(&save_task_sql(&task)?);
        }
    } else {
        for mut task in tasks {
            let paused = task.get("state").and_then(Value::as_str) == Some("paused");
            let no_error = task.get("error").is_none_or(Value::is_null);
            if !paused || !no_error {
                continue;
            }
            if let Some(map) = task.as_object_mut() {
                map.insert("error".to_string(), json!(TASK_STOPPED));
            }
            script.push_str(&save_task_sql(&task)?);
        }
    }
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    if let Some(map) = stored.as_object_mut() {
        map.insert("archived".to_string(), json!(archive));
        map.insert("revision".to_string(), json!(revision + 1));
    }
    script.push_str(&save_channel_sql(&stored)?);
    script.push_str("COMMIT;\n");
    channel_exec(ctx, &script).await?;
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    drop(_guard);
    notify_channel(ctx, channel_id, revision).await;
    channel_wire(&stored).ok_or_else(|| not_found("Channel not found."))
}

/// `read`: advances the owner's read cursor to `throughSequence`
/// (never backwards).
async fn command_read(ctx: &Ctx, body: &Value, channel_id: &str) -> Result<Value, RpcError> {
    let through = body
        .get("throughSequence")
        .and_then(Value::as_u64)
        .ok_or_else(|| invalid_request("throughSequence is required"))?;
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    let stored = load_channel_json(ctx, channel_id)
        .await?
        .ok_or_else(|| not_found("Channel not found."))?;
    let script = format!(
        "BEGIN IMMEDIATE;\nINSERT INTO projection_channel_reads(channel_id, member_id, through_sequence) \
         VALUES ({}, {}, {through}) \
         ON CONFLICT(channel_id, member_id) DO UPDATE SET through_sequence = MAX(through_sequence, excluded.through_sequence);\nCOMMIT;\n",
        sql_lit(channel_id),
        sql_lit(OWNER_ID)
    );
    channel_exec(ctx, &script).await?;
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    drop(_guard);
    notify_channel(ctx, channel_id, revision).await;
    channel_wire(&stored).ok_or_else(|| not_found("Channel not found."))
}

/// A new channel task, mirroring the Bun service's `newTask`: a root task
/// (`parentTaskId` null, `rootTaskId` its own id), `queued`, revision 0.
fn new_channel_task(
    channel_id: &str,
    message_id: &str,
    instruction: &str,
    owner_agent_id: Option<&str>,
    attachment_draft_ids: &[String],
) -> Value {
    let id = new_uuid();
    json!({
        "id": id,
        "channelId": channel_id,
        "parentTaskId": null,
        "rootTaskId": id,
        "ownerAgentId": owner_agent_id,
        "requestMessageId": message_id,
        "instruction": instruction,
        "attachmentDraftIds": attachment_draft_ids,
        "expectedResult": TASK_EXPECTED_RESULT,
        "sourceMessageIds": [message_id],
        "dependencies": [],
        "resources": [],
        "state": "queued",
        "revision": 0,
        "assignmentCount": 0,
        "error": null,
    })
}

/// A new channel message, mirroring the Bun service's `message()`: the
/// outer author is the member/agent, the inner message author is `user`
/// for a member and `system` for an agent.
#[allow(clippy::too_many_arguments)]
// The many typed fields keep each wire key explicit; a params struct would
// only move them around.
fn new_channel_message(
    channel_id: &str,
    message_id: &str,
    sequence: u64,
    task_id: Option<&str>,
    author_kind: &str,
    author_id: &str,
    author_name: &str,
    text: &str,
    reply_to: Option<&str>,
) -> Value {
    let mut inner = json!({
        "id": message_id,
        "text": text,
        "author": if author_kind == "member" { "user" } else { "system" },
        "createdAt": now_rfc3339_millis(),
        "status": "completed",
    });
    if let Some(reply_to) = reply_to {
        if let Some(map) = inner.as_object_mut() {
            map.insert("replyToMessageId".to_string(), json!(reply_to));
        }
    }
    json!({
        "id": message_id,
        "channelId": channel_id,
        "sequence": sequence,
        "author": {"kind": author_kind, "id": author_id, "name": author_name},
        "taskId": task_id,
        "superseded": false,
        "message": inner,
    })
}

/// Loads one message row of a channel.
async fn load_message(
    ctx: &Ctx,
    channel_id: &str,
    message_id: &str,
) -> Result<Option<Value>, RpcError> {
    let tables = threads::existing_tables(ctx, &["projection_channel_messages"]).await;
    if !threads::has_table(&tables, "projection_channel_messages") {
        return Ok(None);
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT message_json FROM projection_channel_messages WHERE channel_id = {} AND message_id = {} LIMIT 1;",
            sql_lit(channel_id),
            sql_lit(message_id)
        ),
    )
    .await?;
    Ok(rows.into_iter().next().and_then(|row| {
        row.get("message_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
    }))
}

/// What a routine firing records alongside the message it posts: the run
/// is inserted in the same transaction as the message and its tasks, so the
/// wake can never complete a task whose run does not exist yet.
struct RoutineRunSpec<'a> {
    routine_id: &'a str,
    trigger_id: &'a str,
    kind: &'a str,
    scheduled_for: &'a str,
    routine_name: &'a str,
    instruction: &'a str,
}

/// Creates a channel message and its tasks (one per recipient), the shared
/// core of `send` and routine firing. Resumes a paused/failed task when
/// replying to its message. Returns the message, the tasks created or
/// resumed, and the run when a `RoutineRunSpec` was given. The caller
/// validates the channel and the recipient first.
///
/// Attachment draft ids are kept on the task (`attachmentDraftIds`); the
/// wake resolves them when it runs the turn and appends an `[Anexos]`
/// listing to the prompt, the way `send_chat` does. The Bun instead
/// commits them onto the message; the wire stays valid either way.
#[allow(clippy::too_many_arguments)]
async fn create_channel_message(
    ctx: &Ctx,
    channel: &Value,
    author_kind: &str,
    author_id: &str,
    author_name: &str,
    text: &str,
    reply_to: Option<String>,
    recipient_override: Option<String>,
    attachment_draft_ids: &[String],
    run_spec: Option<RoutineRunSpec<'_>>,
) -> Result<(Value, Vec<Value>, Option<Value>), RpcError> {
    let channel_id = channel
        .get("id")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("channel id is required"))?
        .to_string();
    let members = channel_members(channel);
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    let mut stored = load_channel_json(ctx, &channel_id)
        .await?
        .ok_or_else(|| not_found("Channel not found."))?;
    // The reply target must exist (Bun `channelReferenceUnavailable`).
    let referenced =
        match &reply_to {
            Some(id) => Some(load_message(ctx, &channel_id, id).await?.ok_or_else(|| {
                invalid_request("The referenced channel message is unavailable.")
            })?),
            None => None,
        };
    let all_tasks = load_tasks(ctx, &channel_id).await?;
    // Recipients: the override, else every member. Replying to an agent's
    // own message (not a task message) addresses that agent.
    let recipients: Vec<String> = match &recipient_override {
        Some(id) => vec![id.clone()],
        None => members.clone(),
    };
    let replied_member: Option<String> = referenced.as_ref().and_then(|message| {
        let author = message.get("author")?;
        let kind = author.get("kind").and_then(Value::as_str)?;
        let id = author.get("id").and_then(Value::as_str)?;
        let has_task = message.get("taskId").is_some_and(|t| !t.is_null());
        if kind == "agent" && !has_task {
            members.iter().find(|m| m.as_str() == id).cloned()
        } else {
            None
        }
    });
    // Resume a paused/failed task when replying to its message.
    let mut resumed: Vec<Value> = Vec::new();
    if let Some(message) = &referenced {
        if let Some(task_id) = message.get("taskId").and_then(Value::as_str) {
            if let Some(task) = all_tasks
                .iter()
                .find(|t| t.get("id").and_then(Value::as_str) == Some(task_id))
            {
                let state = task.get("state").and_then(Value::as_str).unwrap_or("");
                if state == "paused" || state == "failed" {
                    let mut task = task.clone();
                    let revision = task.get("revision").and_then(Value::as_u64).unwrap_or(0);
                    if let Some(map) = task.as_object_mut() {
                        // The message id is allocated below; filled in after.
                        map.insert("state".to_string(), json!("queued"));
                        map.insert("revision".to_string(), json!(revision + 1));
                        map.insert("error".to_string(), Value::Null);
                    }
                    resumed.push(task);
                }
            }
        }
    }
    let message_id = new_uuid();
    for task in resumed.iter_mut() {
        let mut sources: Vec<Value> = task
            .get("sourceMessageIds")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        sources.push(json!(&message_id));
        if sources.len() > 31 {
            sources = sources.split_off(sources.len() - 31);
        }
        if let Some(map) = task.as_object_mut() {
            map.insert("requestMessageId".to_string(), json!(&message_id));
            map.insert("sourceMessageIds".to_string(), Value::Array(sources));
        }
    }
    // The first resumed task takes the first recipient as its owner, like
    // the Bun (`ownerAgentId: recipients[0] ?? item.ownerAgentId`).
    if let Some(first) = resumed.first_mut() {
        if let Some(recipient) = recipients.first() {
            if let Some(map) = first.as_object_mut() {
                map.insert("ownerAgentId".to_string(), json!(recipient));
            }
        }
    }
    let mut tasks: Vec<Value> = resumed.clone();
    let main_owner: Option<String> = resumed
        .first()
        .and_then(|t| {
            t.get("ownerAgentId")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .or_else(|| recipients.first().cloned())
        .or_else(|| replied_member.clone());
    let Some(main_owner) = main_owner else {
        return Err(invalid_request("the channel has no members to answer"));
    };
    if resumed.is_empty() {
        tasks.push(new_channel_task(
            &channel_id,
            &message_id,
            text,
            Some(&main_owner),
            attachment_draft_ids,
        ));
    }
    for recipient in recipients.iter().skip(1) {
        if tasks
            .iter()
            .any(|t| t.get("ownerAgentId").and_then(Value::as_str) == Some(recipient.as_str()))
        {
            continue;
        }
        tasks.push(new_channel_task(
            &channel_id,
            &message_id,
            text,
            Some(recipient),
            attachment_draft_ids,
        ));
    }
    let main_task_id = tasks
        .first()
        .and_then(|t| t.get("id"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    // Allocate the sequence inside the lock: MAX(sequence) + 1.
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT COALESCE(MAX(sequence), 0) AS max_sequence FROM projection_channel_messages WHERE channel_id = {};",
            sql_lit(&channel_id)
        ),
    )
    .await?;
    let sequence = rows
        .first()
        .and_then(|row| row.get("max_sequence"))
        .and_then(Value::as_u64)
        .unwrap_or(0)
        + 1;
    let message = new_channel_message(
        &channel_id,
        &message_id,
        sequence,
        Some(&main_task_id),
        author_kind,
        author_id,
        author_name,
        text,
        reply_to.as_deref(),
    );
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    let message_json = serde_json::to_string(&message)
        .map_err(|_| RpcError::host_error("cannot serialise the message"))?;
    let _ =
        writeln!(script,
        "INSERT INTO projection_channel_messages(channel_id, message_id, sequence, message_json) \
         VALUES ({}, {}, {sequence}, {});",
        sql_lit(&channel_id),
        sql_lit(&message_id),
        sql_lit(&message_json)
    );
    // Supersede the resumed tasks' earlier agent messages.
    let resumed_ids: Vec<String> = resumed
        .iter()
        .filter_map(|t| t.get("id").and_then(Value::as_str).map(str::to_string))
        .collect();
    if !resumed_ids.is_empty() {
        let list = resumed_ids
            .iter()
            .map(|id| sql_lit(id))
            .collect::<Vec<_>>()
            .join(", ");
        let _ = writeln!(script,
            "UPDATE projection_channel_messages SET message_json = json_set(message_json, '$.superseded', 1) \
             WHERE channel_id = {} AND json_extract(message_json, '$.taskId') IN ({list}) \
               AND json_extract(message_json, '$.author.kind') = 'agent';",
            sql_lit(&channel_id)
        );
    }
    for task in &tasks {
        let id = task.get("id").and_then(Value::as_str).unwrap_or("");
        let json = serde_json::to_string(task)
            .map_err(|_| RpcError::host_error("cannot serialise the task"))?;
        if resumed
            .iter()
            .any(|t| t.get("id").and_then(Value::as_str) == Some(id))
        {
            script.push_str(&requeue_task_sql(task)?);
        } else {
            let _ = writeln!(script,
                "INSERT INTO projection_channel_tasks(task_id, channel_id, task_json) VALUES ({}, {}, {});",
                sql_lit(id),
                sql_lit(&channel_id),
                sql_lit(&json)
            );
        }
    }
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    if let Some(map) = stored.as_object_mut() {
        map.insert("revision".to_string(), json!(revision + 1));
    }
    script.push_str(&save_channel_sql(&stored)?);
    // A routine firing records its run in the same transaction as the
    // message and tasks, so the run can never lag behind the work.
    let mut run: Option<Value> = None;
    if let Some(spec) = run_spec {
        let run_id = new_uuid();
        let now = now_rfc3339_millis();
        let _ = writeln!(script,
            "INSERT INTO projection_channel_routine_runs \
             (run_id, routine_id, channel_id, trigger_id, run_kind, scheduled_for, routine_name, instruction, \
              request_message_id, status, error, created_at, updated_at, last_event_sequence) \
             VALUES ({}, {}, {}, {}, {}, {}, {}, {}, {}, 'queued', NULL, {}, {}, 0);",
            sql_lit(&run_id),
            sql_lit(spec.routine_id),
            sql_lit(&channel_id),
            sql_lit(spec.trigger_id),
            sql_lit(spec.kind),
            sql_lit(spec.scheduled_for),
            sql_lit(spec.routine_name),
            sql_lit(spec.instruction),
            sql_lit(&message_id),
            sql_lit(&now),
            sql_lit(&now)
        );
        run = Some(json!({
            "id": run_id,
            "channelId": channel_id,
            "routineId": spec.routine_id,
            "triggerId": spec.trigger_id,
            "kind": spec.kind,
            "scheduledFor": spec.scheduled_for,
            "routineName": spec.routine_name,
            "instruction": spec.instruction,
            "requestMessageId": message_id,
            "status": "queued",
            "error": null,
            "createdAt": now,
            "updatedAt": now,
        }));
    }
    script.push_str("COMMIT;\n");
    channel_exec(ctx, &script).await?;
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    drop(_guard);
    notify_channel(ctx, &channel_id, revision).await;
    Ok((message, tasks, run))
}

/// `send`: the owner posts a message; every recipient gets a task the wake
/// runs. Refuses on an archived channel, an empty message, an unknown
/// recipient, or an unresolvable reply/attachment draft.
async fn command_send(ctx: &Ctx, body: &Value, channel_id: &str) -> Result<Value, RpcError> {
    let text = req_text(body, "text", 100_000)?;
    let recipient = opt_id(body, "recipientAgentId")?;
    let reply_to = opt_id(body, "replyToMessageId")?;
    let attachment_draft_ids: Vec<String> = match body.get("attachmentDraftIds") {
        None | Some(Value::Null) => Vec::new(),
        Some(Value::Array(list)) => {
            if list.len() > 100 {
                return Err(invalid_request("too many attachment drafts"));
            }
            let mut ids = Vec::new();
            for item in list {
                let id = item
                    .as_str()
                    .filter(|id| is_identifier(id))
                    .ok_or_else(|| invalid_request("attachment draft id is invalid"))?;
                ids.push(id.to_string());
            }
            if ids.len() != ids.iter().collect::<std::collections::HashSet<_>>().len() {
                return Err(invalid_request("duplicate attachment draft ids"));
            }
            ids
        }
        Some(_) => return Err(invalid_request("attachmentDraftIds is invalid")),
    };
    if text.trim().is_empty() && attachment_draft_ids.is_empty() {
        return Err(invalid_request("provide a channel message"));
    }
    for id in &attachment_draft_ids {
        if ctx.files.attachment(id).is_none() {
            return Err(invalid_request("attachment draft not found"));
        }
    }
    let channel = require_channel(ctx, channel_id).await?;
    if channel
        .get("archived")
        .and_then(Value::as_bool)
        .unwrap_or(false)
    {
        return Err(invalid_request(
            "Restore this channel before sending messages or changing tasks.",
        ));
    }
    if let Some(recipient) = &recipient {
        if !channel_members(&channel).iter().any(|id| id == recipient) {
            return Err(invalid_request(
                "Select an available member of this channel.",
            ));
        }
    }
    let (_message, _tasks, _run) = create_channel_message(
        ctx,
        &channel,
        "member",
        OWNER_ID,
        OWNER_NAME,
        &text,
        reply_to,
        recipient,
        &attachment_draft_ids,
        None,
    )
    .await?;
    // The channel was bumped by the creation; re-read it for the response.
    require_channel(ctx, channel_id).await
}

/// `stop` / `resume` / `reassign` / `cancel`: task state transitions.
/// A terminal task (completed/cancelled) cannot move; `cancel` and
/// `resume` need the task paused or failed (`resume` on a queued,
/// running or terminal task is a 400, never a silent re-queue);
/// `reassign` needs a member recipient. `stop` also cancels the ACP
/// turn when the stopped task is the one owning the turn lock.
async fn command_task(
    ctx: &Ctx,
    body: &Value,
    channel_id: &str,
    kind: &str,
) -> Result<Value, RpcError> {
    let task_id = req_id(body, "taskId")?;
    let recipient = opt_id(body, "recipientAgentId")?;
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    let stored = load_channel_json(ctx, channel_id)
        .await?
        .ok_or_else(|| not_found("Channel not found."))?;
    let tasks = load_tasks(ctx, channel_id).await?;
    let selected = tasks
        .iter()
        .find(|t| t.get("id").and_then(Value::as_str) == Some(task_id.as_str()))
        .ok_or_else(|| not_found("Channel task not found."))?
        .clone();
    if task_terminal(&selected) {
        return Err(invalid_request("This task is already complete."));
    }
    if kind == "cancel" || kind == "resume" {
        let state = selected.get("state").and_then(Value::as_str).unwrap_or("");
        if state != "paused" && state != "failed" {
            return Err(invalid_request(if kind == "cancel" {
                "Only a stopped or failed channel task can be cancelled."
            } else {
                "only a stopped or failed channel task can be resumed"
            }));
        }
    }
    if kind == "reassign" {
        let Some(recipient) = &recipient else {
            return Err(invalid_request("Select an agent."));
        };
        let wire = channel_wire(&stored).ok_or_else(|| not_found("Channel not found."))?;
        if !channel_members(&wire).iter().any(|id| id == recipient) {
            return Err(invalid_request(
                "Select an available member of this channel.",
            ));
        }
    }
    let branch = task_descendants(&tasks, &selected);
    // Reassign and cancel only touch the selected task plus its paused or
    // failed descendants; resume re-queues only paused/failed tasks of
    // the branch (a running or queued descendant is left exactly as it
    // is); stop pauses every non-terminal task of the branch (a
    // completed descendant must not become resumable by being paused).
    let affected: Vec<Value> = match kind {
        "reassign" | "cancel" => branch
            .iter()
            .filter(|t| {
                t.get("id").and_then(Value::as_str) == Some(task_id.as_str())
                    || matches!(
                        t.get("state").and_then(Value::as_str),
                        Some("paused") | Some("failed")
                    )
            })
            .cloned()
            .collect(),
        "resume" => branch
            .iter()
            .filter(|t| {
                matches!(
                    t.get("state").and_then(Value::as_str),
                    Some("paused") | Some("failed")
                )
            })
            .cloned()
            .collect(),
        _ => branch
            .iter()
            .filter(|t| !task_terminal(t))
            .cloned()
            .collect(),
    };
    // Running tasks this stop pauses: after the write, the one owning
    // the turn lock (if any) gets its ACP turn cancelled.
    let running: Vec<(String, String)> = if kind == "stop" {
        affected
            .iter()
            .filter(|t| t.get("state").and_then(Value::as_str) == Some("running"))
            .filter_map(|t| {
                Some((
                    t.get("id").and_then(Value::as_str)?.to_string(),
                    t.get("ownerAgentId")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_string(),
                ))
            })
            .collect()
    } else {
        Vec::new()
    };
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    for mut task in affected {
        let revision = task.get("revision").and_then(Value::as_u64).unwrap_or(0);
        let is_selected = task.get("id").and_then(Value::as_str) == Some(task_id.as_str());
        if let Some(map) = task.as_object_mut() {
            match kind {
                "stop" => {
                    map.insert("state".to_string(), json!("paused"));
                    map.insert("error".to_string(), json!(TASK_STOPPED));
                }
                "cancel" => {
                    map.insert("state".to_string(), json!("cancelled"));
                }
                _ => {
                    // resume / reassign: back to the queue, fresh assignment.
                    map.insert("state".to_string(), json!("queued"));
                    map.insert("error".to_string(), Value::Null);
                    map.insert("assignmentCount".to_string(), json!(0));
                    if kind == "reassign" && is_selected {
                        map.insert(
                            "ownerAgentId".to_string(),
                            json!(recipient.clone().unwrap_or_default()),
                        );
                    }
                }
            }
            map.insert("revision".to_string(), json!(revision + 1));
        }
        // A task returning to `queued` (resume/reassign) joins the back
        // of the mailbox; stop/cancel keep their place.
        if task.get("state").and_then(Value::as_str) == Some("queued") {
            script.push_str(&requeue_task_sql(&task)?);
        } else {
            script.push_str(&save_task_sql(&task)?);
        }
    }
    let mut stored = stored;
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    if let Some(map) = stored.as_object_mut() {
        map.insert("revision".to_string(), json!(revision + 1));
    }
    script.push_str(&save_channel_sql(&stored)?);
    script.push_str("COMMIT;\n");
    channel_exec(ctx, &script).await?;
    let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
    drop(_guard);
    notify_channel(ctx, channel_id, revision).await;
    // Stop really stops: cancel the ACP turn, but only when a stopped
    // task owns the shared turn lock right now. A running task still
    // queued behind another turn must not cancel that other turn; it
    // stays paused and its wake discards the outcome. Residual race
    // (same shape as the queue worker's): the owning turn can finish
    // between this check and the cancel landing, in which case the
    // cancel may reach the next turn — closing that needs an ownership
    // check inside the ACP cancel itself.
    for (task_id, owner) in &running {
        if channel_turn_owns_lock(task_id) {
            // Cancel only this channel's scope for the owner agent;
            // other channels and the agent's own chat keep running.
            let cancelled = ctx
                .acp
                .cancel_scope(owner, Some(&channel_thread_id(channel_id)))
                .await;
            eprintln!("channels: stop cancelled the running turn cancelled={cancelled}");
        }
    }
    channel_wire(&stored).ok_or_else(|| not_found("Channel not found."))
}

/// `POST /v1/channels/delete`: removes the channel and every row it owns.
/// Returns null (the arm answers 204).
pub async fn delete_channel(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    let stored = load_channel_json(ctx, &channel_id)
        .await?
        .ok_or_else(|| not_found("Channel not found."))?;
    let _ = stored;
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM projection_channel_routine_runs WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_routine_triggers WHERE routine_id IN \
           (SELECT routine_id FROM projection_channel_routines WHERE channel_id = {id});\n\
         DELETE FROM projection_channel_routines WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_memories WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_reads WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_summaries WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_contexts WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_assignments WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_tasks WHERE channel_id = {id};\n\
         DELETE FROM projection_channel_messages WHERE channel_id = {id};\n\
         DELETE FROM projection_channels WHERE channel_id = {id};\n\
         COMMIT;\n",
        id = sql_lit(&channel_id)
    );
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel(ctx, &channel_id, 0).await;
    Ok(Value::Null)
}

/// Memory text folding for the `UNIQUE(channel_id, normalized_text)`
/// dedup, mirroring the Bun store's `foldMemoryText` except for NFKC
/// normalisation (no unicode-normalisation dependency in this crate):
/// curly quotes to `'`, dashes to `-`, whitespace collapsed, trimmed,
/// lowercased.
fn fold_memory_text(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    let mut last_space = true;
    for ch in text.chars() {
        let folded = match ch {
            '\u{2018}' | '\u{2019}' | '\u{201a}' | '\u{201b}' | '\u{201c}' | '\u{201d}'
            | '\u{201e}' | '\u{201f}' | '"' | '`' => '\'',
            '\u{2010}' | '\u{2011}' | '\u{2012}' | '\u{2013}' | '\u{2014}' | '\u{2015}'
            | '\u{2212}' => '-',
            _ => ch,
        };
        if folded.is_whitespace() {
            if !last_space {
                out.push(' ');
            }
            last_space = true;
        } else {
            for lower in folded.to_lowercase() {
                out.push(lower);
            }
            last_space = false;
        }
    }
    out.trim_end().to_string()
}

/// The memory wire object from a row of `projection_channel_memories`.
fn memory_wire(row: &Value) -> Option<Value> {
    let id = row.get("memory_id").and_then(Value::as_str)?;
    let channel_id = row.get("channel_id").and_then(Value::as_str)?;
    Some(json!({
        "id": id,
        "channelId": channel_id,
        "text": row.get("text").and_then(Value::as_str).unwrap_or(""),
        "origin": row.get("origin").and_then(Value::as_str).unwrap_or("manual"),
        "sourceTurnId": row.get("source_turn_id").and_then(Value::as_str),
        "createdAt": row.get("created_at").and_then(Value::as_str).unwrap_or(""),
        "updatedAt": row.get("updated_at").and_then(Value::as_str).unwrap_or(""),
    }))
}

/// `POST /v1/channels/memories`: the channel's memories, newest first
/// (at most 64).
pub async fn list_memories(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    require_channel(ctx, &channel_id).await?;
    let tables = threads::existing_tables(ctx, &["projection_channel_memories"]).await;
    if !threads::has_table(&tables, "projection_channel_memories") {
        return Ok(json!([]));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT memory_id, channel_id, text, origin, source_turn_id, created_at, updated_at \
             FROM projection_channel_memories WHERE channel_id = {} \
             ORDER BY updated_at DESC, memory_id LIMIT {};",
            sql_lit(&channel_id),
            SETTINGS_LIMIT
        ),
    )
    .await?;
    Ok(Value::Array(rows.iter().filter_map(memory_wire).collect()))
}

/// `POST /v1/channels/memories/create` (201): a manual memory. A memory
/// whose folded text already exists is returned as-is (also 201) instead of
/// failing on the unique constraint.
pub async fn create_memory(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let text = req_text(body, "text", 500)?;
    if text.trim().is_empty() {
        return Err(invalid_request("memory text is required"));
    }
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    require_channel(ctx, &channel_id).await?;
    let folded = fold_memory_text(&text);
    let existing = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT memory_id, channel_id, text, origin, source_turn_id, created_at, updated_at \
             FROM projection_channel_memories WHERE channel_id = {} AND normalized_text = {} LIMIT 1;",
            sql_lit(&channel_id),
            sql_lit(&folded)
        ),
    )
    .await?;
    if let Some(row) = existing.into_iter().next() {
        if let Some(memory) = memory_wire(&row) {
            return Ok(memory);
        }
    }
    let memory_id = new_uuid();
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\nINSERT INTO projection_channel_memories \
         (memory_id, channel_id, text, normalized_text, origin, source_turn_id, created_at, updated_at, last_event_sequence) \
         VALUES ({}, {}, {}, {}, 'manual', NULL, {}, {}, 0);\nCOMMIT;\n",
        sql_lit(&memory_id),
        sql_lit(&channel_id),
        sql_lit(&text),
        sql_lit(&folded),
        sql_lit(&now),
        sql_lit(&now)
    );
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel_settings(ctx, "channel-memories-changed", &channel_id).await;
    Ok(json!({
        "id": memory_id,
        "channelId": channel_id,
        "text": text,
        "origin": "manual",
        "sourceTurnId": null,
        "createdAt": now,
        "updatedAt": now,
    }))
}

/// `POST /v1/channels/memories/update` (200): replaces the text of a
/// manual memory. A folded text that collides with another memory is a
/// 400, not a silent merge.
pub async fn update_memory(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let memory_id = req_id(body, "memoryId")?;
    let text = req_text(body, "text", 500)?;
    if text.trim().is_empty() {
        return Err(invalid_request("memory text is required"));
    }
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    require_channel(ctx, &channel_id).await?;
    let folded = fold_memory_text(&text);
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT memory_id, channel_id, text, origin, source_turn_id, created_at, updated_at \
             FROM projection_channel_memories WHERE channel_id = {} AND memory_id = {} LIMIT 1;",
            sql_lit(&channel_id),
            sql_lit(&memory_id)
        ),
    )
    .await?;
    let Some(row) = rows.into_iter().next() else {
        return Err(not_found("the channel memory was not found"));
    };
    let clash = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT 1 AS found FROM projection_channel_memories WHERE channel_id = {} AND normalized_text = {} AND memory_id != {} LIMIT 1;",
            sql_lit(&channel_id),
            sql_lit(&folded),
            sql_lit(&memory_id)
        ),
    )
    .await?;
    if !clash.is_empty() {
        return Err(invalid_request("a memory with this text already exists"));
    }
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\nUPDATE projection_channel_memories SET text = {}, normalized_text = {}, updated_at = {} \
         WHERE memory_id = {} AND channel_id = {};\nCOMMIT;\n",
        sql_lit(&text),
        sql_lit(&folded),
        sql_lit(&now),
        sql_lit(&memory_id),
        sql_lit(&channel_id)
    );
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel_settings(ctx, "channel-memories-changed", &channel_id).await;
    let mut memory =
        memory_wire(&row).ok_or_else(|| not_found("the channel memory was not found"))?;
    if let Some(map) = memory.as_object_mut() {
        map.insert("text".to_string(), json!(text));
        map.insert("updatedAt".to_string(), json!(now));
    }
    Ok(memory)
}

/// `POST /v1/channels/memories/delete` (204): removes one memory.
pub async fn delete_memory(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let memory_id = req_id(body, "memoryId")?;
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    require_channel(ctx, &channel_id).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT 1 AS found FROM projection_channel_memories WHERE channel_id = {} AND memory_id = {} LIMIT 1;",
            sql_lit(&channel_id),
            sql_lit(&memory_id)
        ),
    )
    .await?;
    if rows.is_empty() {
        return Err(not_found("the channel memory was not found"));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\nDELETE FROM projection_channel_memories WHERE memory_id = {} AND channel_id = {};\nCOMMIT;\n",
        sql_lit(&memory_id),
        sql_lit(&channel_id)
    );
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel_settings(ctx, "channel-memories-changed", &channel_id).await;
    Ok(Value::Null)
}

/// `POST /v1/channels/memories/clear` (204): removes all memories of a
/// channel.
pub async fn clear_memories(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    require_channel(ctx, &channel_id).await?;
    let script = format!(
        "BEGIN IMMEDIATE;\nDELETE FROM projection_channel_memories WHERE channel_id = {};\nCOMMIT;\n",
        sql_lit(&channel_id)
    );
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel_settings(ctx, "channel-memories-changed", &channel_id).await;
    Ok(Value::Null)
}

/// The routine wire object from a joined routine + trigger row.
fn routine_wire(row: &Value) -> Option<Value> {
    let routine_id = row.get("routine_id").and_then(Value::as_str)?;
    let channel_id = row.get("channel_id").and_then(Value::as_str)?;
    let schedule = row
        .get("schedule_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok())
        .unwrap_or(Value::Null);
    let trigger_id = row.get("trigger_id").and_then(Value::as_str)?;
    Some(json!({
        "id": routine_id,
        "channelId": channel_id,
        "name": row.get("name").and_then(Value::as_str).unwrap_or(""),
        "instruction": row.get("instruction").and_then(Value::as_str).unwrap_or(""),
        "active": row.get("active").and_then(Value::as_i64).unwrap_or(0) == 1,
        "timezone": row.get("timezone").and_then(Value::as_str).unwrap_or("UTC"),
        "trigger": {
            "id": trigger_id,
            "routineId": routine_id,
            "schedule": schedule,
            "nextRunAt": row.get("next_run_at").and_then(Value::as_str).unwrap_or(""),
            "createdAt": row.get("trigger_created_at").and_then(Value::as_str).unwrap_or(""),
            "updatedAt": row.get("trigger_updated_at").and_then(Value::as_str).unwrap_or(""),
        },
        "createdAt": row.get("created_at").and_then(Value::as_str).unwrap_or(""),
        "updatedAt": row.get("updated_at").and_then(Value::as_str).unwrap_or(""),
    }))
}

const ROUTINE_COLUMNS: &str =
    "r.routine_id, r.channel_id, r.name, r.instruction, r.active, r.timezone, \
    r.created_at, r.updated_at, \
    t.trigger_id, t.schedule_json, t.next_run_at, \
    t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at";

/// One routine row (joined with its trigger), or `None`.
async fn load_routine(
    ctx: &Ctx,
    channel_id: &str,
    routine_id: &str,
) -> Result<Option<Value>, RpcError> {
    let tables = threads::existing_tables(
        ctx,
        &[
            "projection_channel_routines",
            "projection_channel_routine_triggers",
        ],
    )
    .await;
    if !threads::has_table(&tables, "projection_channel_routines")
        || !threads::has_table(&tables, "projection_channel_routine_triggers")
    {
        return Ok(None);
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {ROUTINE_COLUMNS} FROM projection_channel_routines r \
             JOIN projection_channel_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.channel_id = {} AND r.routine_id = {} LIMIT 1;",
            sql_lit(channel_id),
            sql_lit(routine_id)
        ),
    )
    .await?;
    Ok(rows.into_iter().next())
}

/// The next run of a schedule in its timezone, or a 400 when the schedule
/// or the timezone is invalid (validated the way the agent routines do).
/// Reject an `advanced` schedule whose fields are out of range instead
/// of letting the core cron builder accept-and-truncate them
/// (`months: [257]` used to become month 1, `days: [300]` day 44,
/// `every 90 minutes` silently `*/59`): a wrong-month cron stored
/// without an error is worse than a 400. Other kinds are already
/// range-checked by the core; only `advanced` casts `as u8` / caps
/// with `min`. (Durable fix belongs in the core builder; this guard
/// keeps every save path in this crate honest.)
fn validate_advanced_schedule(schedule: &Value) -> Result<(), RpcError> {
    if schedule.get("kind").and_then(Value::as_str) != Some("advanced") {
        return Ok(());
    }
    let bad = |field: &str| invalid_request(&format!("schedule.{field} is invalid"));
    let list_in = |value: &Value, key: &str, range: std::ops::RangeInclusive<u64>| {
        value
            .get(key)
            .and_then(Value::as_array)
            .filter(|items| {
                !items.is_empty()
                    && items
                        .iter()
                        .all(|item| item.as_u64().is_some_and(|n| range.contains(&n)))
            })
            .map(|_| ())
            .ok_or_else(|| bad(key))
    };
    list_in(schedule, "months", 1..=12)?;
    let days = schedule.get("days").ok_or_else(|| bad("days"))?;
    match days.get("kind").and_then(Value::as_str) {
        Some("every-day") => {}
        Some("days-of-week") => list_in(days, "days", 0..=6)?,
        Some("days-of-month") => list_in(days, "days", 1..=31)?,
        _ => return Err(bad("days.kind")),
    }
    let time = schedule.get("time").ok_or_else(|| bad("time"))?;
    match time.get("kind").and_then(Value::as_str) {
        Some("at-time") => {}
        Some("every") => {
            let amount = time
                .get("amount")
                .and_then(Value::as_u64)
                .ok_or_else(|| bad("time.amount"))?;
            let max = match time.get("unit").and_then(Value::as_str) {
                Some("minutes") => 59,
                Some("hours") => 23,
                _ => return Err(bad("time.unit")),
            };
            if !(1..=max).contains(&amount) {
                return Err(bad("time.amount"));
            }
        }
        _ => return Err(bad("time.kind")),
    }
    Ok(())
}

fn routine_next_run(schedule: &Value, timezone: &str) -> Result<String, RpcError> {
    validate_advanced_schedule(schedule)?;
    let next = openbot_core::routines::next_occurrence(schedule, timezone, chrono::Utc::now())
        .map_err(|_| invalid_request("the routine schedule is invalid"))?;
    Ok(rfc3339_millis(next))
}

/// `POST /v1/channels/routines`: the channel's routines, newest first
/// (at most 64).
pub async fn list_routines(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    require_channel(ctx, &channel_id).await?;
    let tables = threads::existing_tables(
        ctx,
        &[
            "projection_channel_routines",
            "projection_channel_routine_triggers",
        ],
    )
    .await;
    if !threads::has_table(&tables, "projection_channel_routines")
        || !threads::has_table(&tables, "projection_channel_routine_triggers")
    {
        return Ok(json!([]));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {ROUTINE_COLUMNS} FROM projection_channel_routines r \
             JOIN projection_channel_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.channel_id = {} ORDER BY r.updated_at DESC, r.routine_id LIMIT {};",
            sql_lit(&channel_id),
            SETTINGS_LIMIT
        ),
    )
    .await?;
    Ok(Value::Array(rows.iter().filter_map(routine_wire).collect()))
}

/// `POST /v1/channels/routines/create` (201).
pub async fn create_routine(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let name = req_text(body, "name", 80)?;
    let instruction = req_text(body, "instruction", 100_000)?;
    let timezone = req_text(body, "timezone", 128)?;
    let active = body
        .get("active")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("active is required"))?;
    let schedule = body
        .get("schedule")
        .filter(|value| value.is_object())
        .ok_or_else(|| invalid_request("schedule is required"))?
        .clone();
    let next_run_at = routine_next_run(&schedule, &timezone)?;
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    require_channel(ctx, &channel_id).await?;
    let routine_id = new_uuid();
    let trigger_id = new_uuid();
    let now = now_rfc3339_millis();
    let schedule_json = serde_json::to_string(&schedule)
        .map_err(|_| RpcError::host_error("cannot serialise the schedule"))?;
    let script = format!(
        "BEGIN IMMEDIATE;\nINSERT INTO projection_channel_routines \
         (routine_id, channel_id, name, instruction, active, timezone, created_at, updated_at, last_event_sequence) \
         VALUES ({}, {}, {}, {}, {}, {}, {}, {}, 0);\n\
         INSERT INTO projection_channel_routine_triggers \
         (trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence) \
         VALUES ({}, {}, {}, {}, {}, {}, 0);\nCOMMIT;\n",
        sql_lit(&routine_id),
        sql_lit(&channel_id),
        sql_lit(&name),
        sql_lit(&instruction),
        sql_lit(if active { "1" } else { "0" }),
        sql_lit(&timezone),
        sql_lit(&now),
        sql_lit(&now),
        sql_lit(&trigger_id),
        sql_lit(&routine_id),
        sql_lit(&schedule_json),
        sql_lit(&next_run_at),
        sql_lit(&now),
        sql_lit(&now)
    );
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel_settings(ctx, "channel-routines-changed", &channel_id).await;
    Ok(json!({
        "id": routine_id,
        "channelId": channel_id,
        "name": name,
        "instruction": instruction,
        "active": active,
        "timezone": timezone,
        "trigger": {
            "id": trigger_id,
            "routineId": routine_id,
            "schedule": schedule,
            "nextRunAt": next_run_at,
            "createdAt": now,
            "updatedAt": now,
        },
        "createdAt": now,
        "updatedAt": now,
    }))
}

/// `POST /v1/channels/routines/update` (200): at least one of name,
/// instruction, active, schedule must be present; a changed schedule or
/// timezone re-arms the trigger.
pub async fn update_routine(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let routine_id = req_id(body, "routineId")?;
    let name = match body.get("name") {
        None => None,
        Some(_) => Some(req_text(body, "name", 80)?),
    };
    let instruction = match body.get("instruction") {
        None => None,
        Some(_) => Some(req_text(body, "instruction", 100_000)?),
    };
    let active = body.get("active").and_then(Value::as_bool);
    let schedule = match body.get("schedule") {
        None => None,
        Some(value) if value.is_object() => Some(value.clone()),
        Some(_) => return Err(invalid_request("schedule is invalid")),
    };
    if name.is_none() && instruction.is_none() && active.is_none() && schedule.is_none() {
        return Err(invalid_request("nothing to update"));
    }
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    require_channel(ctx, &channel_id).await?;
    let row = load_routine(ctx, &channel_id, &routine_id)
        .await?
        .ok_or_else(|| not_found("the channel routine was not found"))?;
    let routine =
        routine_wire(&row).ok_or_else(|| not_found("the channel routine was not found"))?;
    let timezone = routine
        .get("timezone")
        .and_then(Value::as_str)
        .unwrap_or("UTC")
        .to_string();
    let next_run_at = match &schedule {
        Some(schedule) => Some(routine_next_run(schedule, &timezone)?),
        None => None,
    };
    let now = now_rfc3339_millis();
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    let mut sets: Vec<String> = Vec::new();
    if let Some(name) = &name {
        sets.push(format!("name = {}", sql_lit(name)));
    }
    if let Some(instruction) = &instruction {
        sets.push(format!("instruction = {}", sql_lit(instruction)));
    }
    if let Some(active) = active {
        sets.push(format!("active = {}", if active { "1" } else { "0" }));
    }
    sets.push(format!("updated_at = {}", sql_lit(&now)));
    let _ = writeln!(
        script,
        "UPDATE projection_channel_routines SET {} WHERE routine_id = {} AND channel_id = {};",
        sets.join(", "),
        sql_lit(&routine_id),
        sql_lit(&channel_id)
    );
    if let Some(schedule) = &schedule {
        let schedule_json = serde_json::to_string(schedule)
            .map_err(|_| RpcError::host_error("cannot serialise the schedule"))?;
        let _ = writeln!(script,
            "UPDATE projection_channel_routine_triggers SET schedule_json = {}, next_run_at = {}, updated_at = {} \
             WHERE routine_id = {};",
            sql_lit(&schedule_json),
            sql_lit(next_run_at.as_ref().unwrap()),
            sql_lit(&now),
            sql_lit(&routine_id)
        );
    }
    script.push_str("COMMIT;\n");
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel_settings(ctx, "channel-routines-changed", &channel_id).await;
    let mut routine = routine;
    if let Some(map) = routine.as_object_mut() {
        if let Some(name) = name {
            map.insert("name".to_string(), json!(name));
        }
        if let Some(instruction) = instruction {
            map.insert("instruction".to_string(), json!(instruction));
        }
        if let Some(active) = active {
            map.insert("active".to_string(), json!(active));
        }
        map.insert("updatedAt".to_string(), json!(now));
        if let Some(schedule) = schedule {
            if let Some(trigger) = map.get_mut("trigger").and_then(Value::as_object_mut) {
                trigger.insert("schedule".to_string(), schedule);
                trigger.insert("nextRunAt".to_string(), json!(next_run_at.unwrap()));
                trigger.insert("updatedAt".to_string(), json!(now));
            }
        }
    }
    Ok(routine)
}

/// `POST /v1/channels/routines/delete` (204): removes the routine, its
/// trigger and its runs.
pub async fn delete_routine(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let routine_id = req_id(body, "routineId")?;
    let _guard = channel_write_lock().lock().await;
    ensure_channel_tables(ctx).await?;
    require_channel(ctx, &channel_id).await?;
    if load_routine(ctx, &channel_id, &routine_id).await?.is_none() {
        return Err(not_found("the channel routine was not found"));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\nDELETE FROM projection_channel_routine_runs WHERE routine_id = {};\n\
         DELETE FROM projection_channel_routine_triggers WHERE routine_id = {};\n\
         DELETE FROM projection_channel_routines WHERE routine_id = {} AND channel_id = {};\nCOMMIT;\n",
        sql_lit(&routine_id),
        sql_lit(&routine_id),
        sql_lit(&routine_id),
        sql_lit(&channel_id)
    );
    channel_exec(ctx, &script).await?;
    drop(_guard);
    notify_channel_settings(ctx, "channel-routines-changed", &channel_id).await;
    Ok(Value::Null)
}

/// The run wire object from a row of `projection_channel_routine_runs`.
fn run_wire(row: &Value) -> Option<Value> {
    let run_id = row.get("run_id").and_then(Value::as_str)?;
    Some(json!({
        "id": run_id,
        "channelId": row.get("channel_id").and_then(Value::as_str).unwrap_or(""),
        "routineId": row.get("routine_id").and_then(Value::as_str).unwrap_or(""),
        "triggerId": row.get("trigger_id").and_then(Value::as_str),
        "kind": row.get("run_kind").and_then(Value::as_str).unwrap_or("manual"),
        "scheduledFor": row.get("scheduled_for").and_then(Value::as_str).unwrap_or(""),
        "routineName": row.get("routine_name").and_then(Value::as_str).unwrap_or(""),
        "instruction": row.get("instruction").and_then(Value::as_str).unwrap_or(""),
        "requestMessageId": row.get("request_message_id").and_then(Value::as_str),
        "status": row.get("status").and_then(Value::as_str).unwrap_or("queued"),
        "error": row.get("error").and_then(Value::as_str),
        "createdAt": row.get("created_at").and_then(Value::as_str).unwrap_or(""),
        "updatedAt": row.get("updated_at").and_then(Value::as_str).unwrap_or(""),
    }))
}

/// `POST /v1/channels/routines/test` (201): runs the routine once now.
/// Creates the run (`queued`), posts the instruction as a channel message
/// from the routine, and lets the wake run the task and complete the run
/// through `requestMessageId`.
pub async fn test_routine(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let routine_id = req_id(body, "routineId")?;
    let channel = require_channel(ctx, &channel_id).await?;
    let row = load_routine(ctx, &channel_id, &routine_id)
        .await?
        .ok_or_else(|| not_found("the channel routine was not found"))?;
    let routine =
        routine_wire(&row).ok_or_else(|| not_found("the channel routine was not found"))?;
    let name = routine
        .get("name")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let instruction = routine
        .get("instruction")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let trigger_id = routine
        .get("trigger")
        .and_then(|t| t.get("id"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let now = now_rfc3339_millis();
    let (_message, _tasks, run) = create_channel_message(
        ctx,
        &channel,
        "member",
        &format!("routine:{routine_id}"),
        &name,
        &instruction,
        None,
        None,
        &[],
        Some(RoutineRunSpec {
            routine_id: &routine_id,
            trigger_id: &trigger_id,
            kind: "manual",
            scheduled_for: &now,
            routine_name: &name,
            instruction: &instruction,
        }),
    )
    .await?;
    run.ok_or_else(|| RpcError::host_error("cannot record the routine run"))
}

/// `POST /v1/channels/routines/runs`: the routine's runs, newest first
/// (at most 100). `limit` defaults to 100 when absent.
pub async fn list_routine_runs(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let channel_id = req_id(body, "channelId")?;
    let routine_id = req_id(body, "routineId")?;
    let limit = body
        .get("limit")
        .and_then(Value::as_u64)
        .unwrap_or(RUNS_LIMIT as u64)
        .clamp(1, RUNS_LIMIT as u64);
    require_channel(ctx, &channel_id).await?;
    if load_routine(ctx, &channel_id, &routine_id).await?.is_none() {
        return Err(not_found("the channel routine was not found"));
    }
    let tables = threads::existing_tables(ctx, &["projection_channel_routine_runs"]).await;
    if !threads::has_table(&tables, "projection_channel_routine_runs") {
        return Ok(json!([]));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id, routine_id, channel_id, trigger_id, run_kind, scheduled_for, routine_name, \
             instruction, request_message_id, status, error, created_at, updated_at \
             FROM projection_channel_routine_runs WHERE routine_id = {} AND channel_id = {} \
             ORDER BY created_at DESC, run_id DESC LIMIT {};",
            sql_lit(&routine_id),
            sql_lit(&channel_id),
            limit
        ),
    )
    .await?;
    Ok(Value::Array(rows.iter().filter_map(run_wire).collect()))
}

/// Bounds for the rebuilt channel context: the last messages of this
/// channel, capped so a long channel cannot blow the prompt budget.
const CONTEXT_MESSAGE_LIMIT: usize = 20;
const CONTEXT_CHAR_LIMIT: usize = 12_000;

/// Builds the prompt for one channel turn from *this channel's own*
/// messages only — the caller loads them scoped by `channel_id`, so no
/// other channel's (or the agent's main thread's) text can enter.
/// Messages after the request message, superseded agent replies (the
/// ones a resume replaced) and deleted messages are excluded; the
/// request message itself is the last transcript line, so a follow-up
/// that resumed a stopped task reaches the agent even though the task
/// `instruction` still holds the original request (the Bun delivers the
/// new message through its mailbox the same way). The instruction is
/// repeated last as the current request: a retry/resume therefore
/// re-runs the original user request, never the agent's own reply as
/// the prompt. With no prior transcript the instruction stands alone.
fn channel_context_prompt(
    channel_instructions: &str,
    messages: &[Value],
    request_message_id: &str,
    instruction: &str,
) -> String {
    let request_sequence = messages
        .iter()
        .find(|m| m.get("id").and_then(Value::as_str) == Some(request_message_id))
        .and_then(|m| m.get("sequence").and_then(Value::as_u64));
    let mut lines: Vec<String> = Vec::new();
    for message in messages {
        if message.get("superseded").and_then(Value::as_bool) == Some(true)
            || message.get("deleted").and_then(Value::as_bool) == Some(true)
        {
            continue;
        }
        if let (Some(limit), Some(sequence)) = (
            request_sequence,
            message.get("sequence").and_then(Value::as_u64),
        ) {
            if sequence > limit {
                continue;
            }
        }
        let Some(text) = message
            .pointer("/message/text")
            .and_then(Value::as_str)
            .filter(|text| !text.trim().is_empty())
        else {
            continue;
        };
        let author = message
            .pointer("/author/name")
            .and_then(Value::as_str)
            .unwrap_or("member");
        let kind = message
            .pointer("/author/kind")
            .and_then(Value::as_str)
            .unwrap_or("member");
        lines.push(format!("[{kind} {author}] {text}"));
    }
    if lines.len() > CONTEXT_MESSAGE_LIMIT {
        lines = lines.split_off(lines.len() - CONTEXT_MESSAGE_LIMIT);
    }
    // Drop oldest lines until the transcript fits the char budget; the
    // request line (last) is never dropped.
    while lines.len() > 1
        && lines.iter().map(|line| line.chars().count()).sum::<usize>() > CONTEXT_CHAR_LIMIT
    {
        lines.remove(0);
    }
    if lines.len() <= 1 && channel_instructions.trim().is_empty() {
        return instruction.to_string();
    }
    let mut prompt = String::new();
    if !channel_instructions.trim().is_empty() {
        prompt.push_str("[Instruções do canal]\n");
        prompt.push_str(channel_instructions.trim());
        prompt.push_str("\n\n");
    }
    if !lines.is_empty() {
        prompt.push_str("[Histórico deste canal]\n");
        prompt.push_str(&lines.join("\n"));
        prompt.push_str("\n\n");
    }
    prompt.push_str("[Pedido atual]\n");
    prompt.push_str(instruction);
    prompt
}

/// Loads this channel's messages (only this channel's) for the context
/// prompt, oldest first, bounded to a generous window the pure builder
/// then trims. A missing table or read failure degrades to no context,
/// never to another channel's messages.
async fn load_channel_context_messages(ctx: &Ctx, channel_id: &str) -> Vec<Value> {
    let tables = threads::existing_tables(ctx, &["projection_channel_messages"]).await;
    if !threads::has_table(&tables, "projection_channel_messages") {
        return Vec::new();
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT message_json FROM projection_channel_messages \
             WHERE channel_id = {} ORDER BY sequence DESC LIMIT {};",
            sql_lit(channel_id),
            CONTEXT_MESSAGE_LIMIT * 4
        ),
    )
    .await
    .unwrap_or_default();
    let mut messages: Vec<Value> = rows
        .iter()
        .filter_map(|row| {
            row.get("message_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
        })
        .collect();
    messages.reverse();
    messages
}

/// Runs one channel turn through the ACP prompt with the owner agent's
/// model, returning the agent's reply text. Mirrors the model switch in
/// `send_chat`, but does NOT persist the message into the agent's own
/// thread: a channel turn must not pollute the agent's main chat. The
/// process-wide turn lock serialises turns (the same lock `send_chat`
/// holds); attachment drafts are appended as an `[Anexos]` listing, the
/// way `send_chat` does, and an unresolvable draft is skipped, never a
/// reason to fail the task.
#[allow(clippy::too_many_arguments)]
async fn run_channel_turn(
    ctx: &Ctx,
    task_id: &str,
    channel_id: &str,
    request_message_id: &str,
    expected_revision: u64,
    agent_id: &str,
    instruction: &str,
    attachment_draft_ids: &[String],
) -> Result<String, String> {
    // Registered before any pre-lock work with the flag unset; `stop`
    // may only cancel once `mark_owns_turn` flips it after the lock.
    let registration = ChannelTurnRegistration::register(task_id);
    // Context scoped to this channel only (see `channel_context_prompt`).
    let channel_instructions = load_channel_json(ctx, channel_id)
        .await
        .ok()
        .flatten()
        .and_then(|stored| {
            stored
                .get("instructions")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .unwrap_or_default();
    let context_messages = load_channel_context_messages(ctx, channel_id).await;
    let instruction = channel_context_prompt(
        &channel_instructions,
        &context_messages,
        request_message_id,
        instruction,
    );
    let mut listing = String::new();
    for id in attachment_draft_ids {
        let Some(staged) = ctx.files.attachment(id) else {
            continue;
        };
        let Some(summary) = ctx.files.summary(id) else {
            continue;
        };
        let name = summary
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("file");
        let mime = summary
            .get("mimeType")
            .and_then(Value::as_str)
            .unwrap_or("application/octet-stream");
        let _ = writeln!(
            listing,
            "- {name} ({mime}): {}",
            staged.path.to_string_lossy()
        );
    }
    let prompt_text = if listing.is_empty() {
        instruction
    } else {
        format!("{instruction}\n\n[Anexos]\n{listing}")
    };
    // The owner agent's real context (workspace, model/effort,
    // fingerprint) keys this channel's ACP session scope.
    let bot = load_agents(ctx)
        .await
        .ok()
        .and_then(|rows| rows.into_iter().find(|row| row.id == agent_id))
        .map(|row| row.bot);
    let context = assemble_agent_context(ctx, agent_id, bot.as_ref())
        .await
        .map_err(|error| error.message.clone())?;
    let thread_id = channel_thread_id(channel_id);
    let scope = openbot_core::acp::SessionScope {
        agent_id: agent_id.to_string(),
        thread_id: thread_id.clone(),
        cwd: context.cwd.to_string_lossy().to_string(),
        context_fingerprint: context.fingerprint.clone(),
    };
    // Scoped gates, not a global lock: this channel serialises, the
    // agent and host limits bound concurrency, other agents/channels
    // run in parallel.
    let _gates = acquire_turn_gates(
        agent_id,
        &thread_id,
        context.task_limit,
        host_turn_limit(ctx),
    )
    .await;
    registration.mark_owns_turn();
    // Stopped (or stopped and resumed) while waiting behind another
    // turn: do not run the prompt at all. Running it and discarding
    // the reply would still spend the turn and leak its side effects;
    // the revision check also keeps a resumed task's new run from
    // being completed by this stale one.
    match load_task(ctx, task_id).await {
        Ok(Some(current))
            if current.get("state").and_then(Value::as_str) == Some("running")
                && current.get("revision").and_then(Value::as_u64) == Some(expected_revision) => {}
        _ => return Err(TASK_STOPPED.to_string()),
    }
    // The agent's own model/effort, applied to this channel's session
    // scope only, inside the gates.
    if let Some(model) = &context.model {
        if ctx.acp.set_model_scoped(&scope, model).await.is_err() {
            eprintln!("channels: agent model switch failed for {agent_id}");
        }
    }
    if let Some(effort) = &context.reasoning_effort {
        let _ = ctx
            .acp
            .set_config_option_scoped(&scope, "thought_level", &json!(effort))
            .await;
    }
    // Developer instructions ride the first prompt of a fresh scope,
    // like the chat path; no hard timeout kills a long channel turn.
    let session_live = ctx.acp.active_scopes().iter().any(|active| {
        active.agent_id == scope.agent_id
            && active.thread_id == scope.thread_id
            && active.context_fingerprint == scope.context_fingerprint
    });
    let blocks = build_prompt_blocks(
        if session_live {
            None
        } else {
            Some(context.developer_instructions.as_str())
        },
        &prompt_text,
        &[],
    );
    ctx.acp
        .prompt_scoped(&scope, blocks, None)
        .await
        .map(|(reply, _stop)| reply)
        .map_err(|e| e.to_string())
}

/// Completes one task after its turn: appends the agent's reply as a
/// channel message and marks the task `completed`, or marks it `failed`
/// with the error. Only touches a task still in `running` — a task the
/// owner stopped meanwhile keeps its `paused` state and the reply is
/// discarded. Linked routine runs (by `requestMessageId`) complete the
/// same way. One transaction for the message, the task, the runs and the
/// channel revision bump.
async fn complete_channel_task(
    ctx: &Ctx,
    task: &Value,
    expected_revision: u64,
    outcome: &Result<String, String>,
) {
    let task_id = task.get("id").and_then(Value::as_str).unwrap_or("");
    let channel_id = task.get("channelId").and_then(Value::as_str).unwrap_or("");
    let request_message_id = task
        .get("requestMessageId")
        .and_then(Value::as_str)
        .unwrap_or("");
    if task_id.is_empty() || channel_id.is_empty() {
        return;
    }
    let _guard = channel_write_lock().lock().await;
    let Ok(Some(current)) = load_task(ctx, task_id).await else {
        return;
    };
    // Only the run that marked the task running at `expected_revision`
    // may complete it. A stop+resume meanwhile bumped the revision (and
    // may already have re-marked it running for the new run), so this
    // stale outcome is discarded instead of completing the new run
    // with the old reply or duplicating the agent message.
    if current.get("state").and_then(Value::as_str) != Some("running")
        || current.get("revision").and_then(Value::as_u64) != Some(expected_revision)
    {
        return;
    }
    let mut task = current;
    let names = agent_names(ctx).await;
    let owner = task
        .get("ownerAgentId")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let agent_name = names.get(&owner).cloned().unwrap_or(owner.clone());
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    let (state, error, run_status): (&str, Option<String>, &str) = match outcome {
        Ok(_) => ("completed", None, "succeeded"),
        Err(message) => ("failed", Some(truncate_utf16(message, 100_000)), "failed"),
    };
    if let Ok(reply) = outcome {
        // The reply is a channel message from the agent, attached to this task.
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COALESCE(MAX(sequence), 0) AS max_sequence FROM projection_channel_messages WHERE channel_id = {};",
                sql_lit(channel_id)
            ),
        )
        .await
        .unwrap_or_default();
        let sequence = rows
            .first()
            .and_then(|row| row.get("max_sequence"))
            .and_then(Value::as_u64)
            .unwrap_or(0)
            + 1;
        let reply_text = truncate_utf16(reply, 100_000);
        let reply_message = new_channel_message(
            channel_id,
            &new_uuid(),
            sequence,
            Some(task_id),
            "agent",
            &owner,
            &agent_name,
            &reply_text,
            None,
        );
        let reply_id = reply_message
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let reply_json = serde_json::to_string(&reply_message).unwrap_or_default();
        let _ = writeln!(script,
            "INSERT INTO projection_channel_messages(channel_id, message_id, sequence, message_json) \
             VALUES ({}, {}, {sequence}, {});",
            sql_lit(channel_id),
            sql_lit(&reply_id),
            sql_lit(&reply_json)
        );
    }
    let revision = task.get("revision").and_then(Value::as_u64).unwrap_or(0);
    if let Some(map) = task.as_object_mut() {
        map.insert("state".to_string(), json!(state));
        map.insert("revision".to_string(), json!(revision + 1));
        map.insert(
            "error".to_string(),
            error.as_ref().map(|e| json!(e)).unwrap_or(Value::Null),
        );
    }
    if let Ok(sql) = save_task_sql(&task) {
        script.push_str(&sql);
    }
    if !request_message_id.is_empty() {
        let _ =
            writeln!(script,
            "UPDATE projection_channel_routine_runs SET status = {}, error = {}, updated_at = {} \
             WHERE request_message_id = {} AND status IN ('queued', 'running');",
            sql_lit(run_status),
            match &error {
                Some(message) => sql_lit(message),
                None => "NULL".to_string(),
            },
            sql_lit(&now_rfc3339_millis()),
            sql_lit(request_message_id)
        );
    }
    if let Ok(Some(mut stored)) = load_channel_json(ctx, channel_id).await {
        let revision = stored.get("revision").and_then(Value::as_u64).unwrap_or(0);
        if let Some(map) = stored.as_object_mut() {
            map.insert("revision".to_string(), json!(revision + 1));
        }
        if let Ok(sql) = save_channel_sql(&stored) {
            script.push_str(&sql);
        }
    }
    script.push_str("COMMIT;\n");
    if channel_exec(ctx, &script).await.is_ok() {
        let revision = load_channel_json(ctx, channel_id)
            .await
            .ok()
            .flatten()
            .and_then(|stored| stored.get("revision").and_then(Value::as_u64))
            .unwrap_or(0);
        drop(_guard);
        notify_channel(ctx, channel_id, revision).await;
    }
}

/// Fires the channel routines whose trigger is due: advances (or retires)
/// the trigger first — a failing run must not fire again on the next tick
/// — then posts the instruction as a channel message with a run, the way
/// `test_routine` does.
async fn fire_due_channel_routines(ctx: &Ctx) {
    let tables = threads::existing_tables(
        ctx,
        &[
            "projection_channel_routines",
            "projection_channel_routine_triggers",
        ],
    )
    .await;
    if !threads::has_table(&tables, "projection_channel_routines")
        || !threads::has_table(&tables, "projection_channel_routine_triggers")
    {
        return;
    }
    let now = chrono::Utc::now();
    let due = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {ROUTINE_COLUMNS} FROM projection_channel_routines r \
             JOIN projection_channel_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.active = 1 AND t.next_run_at <= {} \
             ORDER BY t.next_run_at LIMIT {};",
            sql_lit(&rfc3339_millis(now)),
            WAKE_ROUTINE_LIMIT
        ),
    )
    .await
    .unwrap_or_default();
    for row in due {
        let Some(routine) = routine_wire(&row) else {
            continue;
        };
        let routine_id = routine.get("id").and_then(Value::as_str).unwrap_or("");
        let channel_id = routine
            .get("channelId")
            .and_then(Value::as_str)
            .unwrap_or("");
        let name = routine
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let instruction = routine
            .get("instruction")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let timezone = routine
            .get("timezone")
            .and_then(Value::as_str)
            .unwrap_or("UTC")
            .to_string();
        let trigger = routine.get("trigger").cloned().unwrap_or(Value::Null);
        let trigger_id = trigger
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let schedule = trigger.get("schedule").cloned().unwrap_or(Value::Null);
        let stored_next = trigger
            .get("nextRunAt")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        // Collapse every missed occurrence into the newest one and
        // claim it atomically: the advance only lands while the
        // trigger still holds the stored `next_run_at`, so a racing
        // tick/manual fire cannot run the same occurrence twice.
        // (Channel routines carry no missedPolicy column, so there is
        // no skip/run-once settlement to apply here yet.)
        let from = chrono::DateTime::parse_from_rfc3339(&stored_next)
            .map(|value| value.with_timezone(&chrono::Utc))
            .unwrap_or(now);
        let (scheduled_for, advance) =
            match openbot_core::routines::collapse_missed_occurrences(
                &schedule, &timezone, from, now,
            ) {
                Ok((scheduled_for, next)) => (
                    rfc3339_millis(scheduled_for),
                    format!(
                        "UPDATE projection_channel_routine_triggers SET next_run_at = {}, updated_at = {} WHERE trigger_id = {} AND next_run_at = {};",
                        sql_lit(&rfc3339_millis(next)),
                        sql_lit(&now_rfc3339_millis()),
                        sql_lit(&trigger_id),
                        sql_lit(&stored_next)
                    ),
                ),
                Err(_) => (
                    stored_next.clone(),
                    format!(
                        "UPDATE projection_channel_routines SET active = 0, updated_at = {} WHERE routine_id = {};",
                        sql_lit(&now_rfc3339_millis()),
                        sql_lit(routine_id)
                    ),
                ),
            };
        let _guard = channel_write_lock().lock().await;
        let advanced = channel_exec(ctx, &format!("BEGIN IMMEDIATE;\n{advance}\nCOMMIT;\n")).await;
        drop(_guard);
        if advanced.is_err() {
            continue;
        }
        let Ok(channel) = require_channel(ctx, channel_id).await else {
            continue;
        };
        let spec = RoutineRunSpec {
            routine_id,
            trigger_id: &trigger_id,
            kind: "scheduled",
            scheduled_for: &scheduled_for,
            routine_name: &name,
            instruction: &instruction,
        };
        if let Err(error) = create_channel_message(
            ctx,
            &channel,
            "member",
            &format!("routine:{routine_id}"),
            &name,
            &instruction,
            None,
            None,
            &[],
            Some(spec),
        )
        .await
        {
            eprintln!(
                "channels: routine {routine_id} failed to fire: {}",
                error.message
            );
        }
    }
}

/// Runs the queued channel tasks, one turn each. Called from the scheduler
/// tick, next to the agent routines, so a send starts working even with no
/// app connected.
async fn run_queued_channel_tasks(ctx: &Ctx) {
    let tables = threads::existing_tables(
        ctx,
        &["projection_channel_tasks", "projection_channel_messages"],
    )
    .await;
    if !threads::has_table(&tables, "projection_channel_tasks") {
        return;
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            // Mailbox order is global insertion order (rowid): the
            // per-channel message sequence would let a fresh channel's
            // first task jump ahead of older work in a busy channel,
            // and the task id is a random uuid. Resumed tasks take a
            // fresh rowid (`requeue_task_sql`), joining the back.
            "SELECT task_json FROM projection_channel_tasks \
             WHERE json_extract(task_json, '$.state') = 'queued' \
             ORDER BY rowid LIMIT {};",
            WAKE_TASK_LIMIT
        ),
    )
    .await
    .unwrap_or_default();
    let tasks: Vec<Value> = rows
        .iter()
        .filter_map(|row| {
            row.get("task_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
        })
        .collect();
    for task in tasks {
        let task_id = task.get("id").and_then(Value::as_str).unwrap_or("");
        let channel_id = task
            .get("channelId")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let request_message_id = task
            .get("requestMessageId")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let owner = task
            .get("ownerAgentId")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let instruction = task
            .get("instruction")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let attachment_draft_ids: Vec<String> = task
            .get("attachmentDraftIds")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .filter_map(Value::as_str)
                    .map(str::to_string)
                    .collect()
            })
            .unwrap_or_default();
        if task_id.is_empty() || owner.is_empty() {
            continue;
        }
        // Mark running first: a failing turn must not make the task run
        // again on the next tick.
        let marked_revision = {
            let _guard = channel_write_lock().lock().await;
            let Ok(Some(mut current)) = load_task(ctx, task_id).await else {
                continue;
            };
            if current.get("state").and_then(Value::as_str) != Some("queued") {
                continue;
            }
            let revision = current.get("revision").and_then(Value::as_u64).unwrap_or(0) + 1;
            if let Some(map) = current.as_object_mut() {
                map.insert("state".to_string(), json!("running"));
                map.insert("revision".to_string(), json!(revision));
            }
            let script = match save_task_sql(&current) {
                Ok(sql) => format!("BEGIN IMMEDIATE;\n{sql}COMMIT;\n"),
                Err(_) => continue,
            };
            channel_exec(ctx, &script).await.is_ok().then_some(revision)
        };
        let Some(marked_revision) = marked_revision else {
            continue;
        };
        // Real activity: subscribers learn the task is running now,
        // not only when it completes.
        let channel_revision = load_channel_json(ctx, &channel_id)
            .await
            .ok()
            .flatten()
            .and_then(|stored| stored.get("revision").and_then(Value::as_u64))
            .unwrap_or(0);
        notify_channel(ctx, &channel_id, channel_revision).await;
        let outcome = run_channel_turn(
            ctx,
            task_id,
            &channel_id,
            &request_message_id,
            marked_revision,
            &owner,
            &instruction,
            &attachment_draft_ids,
        )
        .await;
        complete_channel_task(ctx, &task, marked_revision, &outcome).await;
    }
}

/// The scheduler hook: fires due channel routines, then runs queued
/// channel tasks. Called from `scheduler_tick` in `rpc.rs`.
pub async fn wake_channel_work(ctx: &Ctx) {
    fire_due_channel_routines(ctx).await;
    run_queued_channel_tasks(ctx).await;
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;

    #[test]
    fn advanced_schedule_out_of_range_is_rejected_not_truncated() {
        let ok = json!({"kind": "advanced", "months": [1, 12],
            "days": {"kind": "days-of-month", "days": [1, 31]},
            "time": {"kind": "every", "amount": 59, "unit": "minutes"}});
        assert!(validate_advanced_schedule(&ok).is_ok());
        assert!(validate_advanced_schedule(&json!({"kind": "daily", "time": "09:00"})).is_ok());
        for bad in [
            json!({"kind": "advanced", "months": [257],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [0],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "days-of-month", "days": [300]},
                "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "days-of-week", "days": [7]},
                "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "every-day"},
                "time": {"kind": "every", "amount": 90, "unit": "minutes"}}),
            json!({"kind": "advanced", "months": [],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
        ] {
            assert!(validate_advanced_schedule(&bad).is_err(), "{bad}");
        }
    }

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

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("channels-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        only_rpc_frame(&handle_text(ctx, "rpc", &request.to_string()).await)
    }

    fn result_body(frame: &Value) -> &Value {
        result_body_status(frame, 200)
    }

    fn result_body_status(frame: &Value, status: u64) -> &Value {
        assert_eq!(
            frame["result"]["status"], status,
            "expected {status}: {frame}"
        );
        &frame["result"]["body"]
    }

    fn error_code(frame: &Value) -> &str {
        frame["error"]["code"].as_str().unwrap_or("")
    }

    /// Two known agents, so save drafts validate their members.
    fn seed_agents(dir: &Path) {
        let db = dir.join("openbot.db");
        let conn = rusqlite::Connection::open(&db).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE IF NOT EXISTS projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT, updated_at TEXT, sort_order INTEGER, agent_json TEXT NOT NULL);\
             INSERT INTO projection_agents VALUES \
             ('agent-1','thread-1','model-1','2026-01-01T00:00:00Z',0,'{\"id\":\"agent-1\",\"name\":\"Agent One\",\"threadId\":\"thread-1\"}'),\
             ('agent-2','thread-2','model-2','2026-01-01T00:00:00Z',1,'{\"id\":\"agent-2\",\"name\":\"Agent Two\",\"threadId\":\"thread-2\"}');",
        )
        .expect("seed agents");
    }

    fn draft() -> Value {
        json!({
            "name": "General",
            "title": "The general channel",
            "instructions": "Talk about everything.",
            "members": [{"agentId": "agent-1"}, {"agentId": "agent-2"}],
            "leadAgentId": "agent-1",
        })
    }

    async fn create_channel(ctx: &Ctx, channel_id: &str) -> Value {
        let frame = rpc(
            ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "save", "operationId": new_uuid(), "channelId": channel_id, "draft": draft()}),
        )
        .await;
        result_body(&frame).clone()
    }

    #[tokio::test]
    async fn channel_read_requires_a_channel() {
        let dir = scratch("channels-read-404");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "missing"}),
        )
        .await;
        assert_eq!(error_code(&frame), "not_found", "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_save_creates_and_updates() {
        let dir = scratch("channels-save");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        let created = create_channel(&ctx, "ch-1").await;
        assert_eq!(created["id"], "ch-1", "{created}");
        assert_eq!(created["name"], "General", "{created}");
        assert_eq!(created["revision"], 0, "{created}");
        assert_eq!(created["archived"], false, "{created}");
        assert_eq!(
            created["members"],
            json!([{"agentId": "agent-1"}, {"agentId": "agent-2"}]),
            "{created}"
        );

        // The list route sees it.
        let frame = rpc(&ctx, "GET", "/v1/channels", json!(null)).await;
        let list = result_body(&frame);
        assert_eq!(list.as_array().map(Vec::len), Some(1), "{list}");
        assert_eq!(list[0]["id"], "ch-1", "{list}");

        // Update: a new title, same members, revision + 1.
        let mut updated_draft = draft();
        updated_draft["title"] = json!("Renamed");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "save", "operationId": new_uuid(), "channelId": "ch-1", "draft": updated_draft, "update": true}),
        )
        .await;
        let updated = result_body(&frame);
        assert_eq!(updated["title"], "Renamed", "{updated}");
        assert_eq!(updated["revision"], 1, "{updated}");

        // An unknown member is refused.
        let mut bad_draft = draft();
        bad_draft["members"] = json!([{"agentId": "ghost"}]);
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "save", "operationId": new_uuid(), "channelId": "ch-2", "draft": bad_draft}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_send_creates_message_and_task_then_reads_back() {
        let dir = scratch("channels-send");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "hello agents", "recipientAgentId": null, "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        let channel = result_body(&frame);
        assert_eq!(channel["id"], "ch-1", "{channel}");

        // One message, one task per member (two members).
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let page = result_body(&frame);
        assert_eq!(page["messages"].as_array().map(Vec::len), Some(1), "{page}");
        assert_eq!(
            page["messages"][0]["message"]["text"], "hello agents",
            "{page}"
        );
        assert_eq!(page["messages"][0]["author"]["kind"], "member", "{page}");
        assert_eq!(page["messages"][0]["sequence"], 1, "{page}");
        assert_eq!(page["throughSequence"], 1, "{page}");
        assert_eq!(page["olderCursor"], Value::Null, "{page}");
        assert_eq!(page["tasks"].as_array().map(Vec::len), Some(2), "{page}");
        assert!(
            page["tasks"]
                .as_array()
                .unwrap()
                .iter()
                .all(|t| t["state"] == "queued"),
            "{page}"
        );

        // A second message paginates: the first page holds both, and
        // `beforeSequence` 2 returns only the first.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "second", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1", "beforeSequence": 2}),
        )
        .await;
        let page = result_body(&frame);
        assert_eq!(page["messages"].as_array().map(Vec::len), Some(1), "{page}");
        assert_eq!(
            page["messages"][0]["message"]["text"], "hello agents",
            "{page}"
        );
        assert_eq!(page["throughSequence"], 2, "{page}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_mark_read_advances_the_cursor() {
        let dir = scratch("channels-mark-read");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        let sent = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "news", "recipientAgentId": null, "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        assert_eq!(sent["result"]["status"], 200, "{sent}");
        // The viewer's own send is not unread. Seed an incoming agent
        // reply in the projection so the test does not need a live agent.
        let frame = rpc(&ctx, "GET", "/v1/channels", json!(null)).await;
        assert_eq!(result_body(&frame)[0]["unreadCount"], 0, "{frame}");
        let reply = new_channel_message(
            "ch-1",
            "agent-reply",
            2,
            None,
            "agent",
            "agent-1",
            "Agent One",
            "reply",
            None,
        );
        sqlite_exec(
            &ctx,
            &format!(
                "INSERT INTO projection_channel_messages VALUES ('ch-1', 'agent-reply', 2, {});",
                sql_lit(&reply.to_string())
            ),
        )
        .await
        .expect("seed agent reply");
        let frame = rpc(&ctx, "GET", "/v1/channels", json!(null)).await;
        assert_eq!(result_body(&frame)[0]["unreadCount"], 1, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "read", "operationId": new_uuid(), "channelId": "ch-1", "throughSequence": 2}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let frame = rpc(&ctx, "GET", "/v1/channels", json!(null)).await;
        assert_eq!(result_body(&frame)[0]["unreadCount"], 0, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_archive_pauses_tasks_and_restore_stamps_the_error() {
        let dir = scratch("channels-archive");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "work", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "archive", "operationId": new_uuid(), "channelId": "ch-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["archived"], true, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let tasks = result_body(&frame)["tasks"].clone();
        assert_eq!(tasks.as_array().map(Vec::len), Some(1), "{tasks}");
        assert_eq!(tasks[0]["state"], "paused", "{tasks}");
        // Send is refused while archived.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "late", "recipientAgentId": null, "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        // Restore: the paused task without an error gets the stopped error.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "restore", "operationId": new_uuid(), "channelId": "ch-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["archived"], false, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let tasks = result_body(&frame)["tasks"].clone();
        assert_eq!(tasks[0]["error"], TASK_STOPPED, "{tasks}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_task_stop_resume_and_cancel() {
        let dir = scratch("channels-task");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "work", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let task_id = result_body(&frame)["tasks"][0]["id"]
            .as_str()
            .unwrap()
            .to_string();
        // Cancel needs a stopped task first.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "cancel", "operationId": new_uuid(), "channelId": "ch-1", "taskId": task_id, "recipientAgentId": null}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        // Stop, resume, stop again, then cancel.
        for kind in ["stop", "resume"] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/channels/commands",
                json!({"type": kind, "operationId": new_uuid(), "channelId": "ch-1", "taskId": task_id, "recipientAgentId": null}),
            )
            .await;
            assert_eq!(frame["result"]["status"], 200, "{frame}");
        }
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "stop", "operationId": new_uuid(), "channelId": "ch-1", "taskId": task_id, "recipientAgentId": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "cancel", "operationId": new_uuid(), "channelId": "ch-1", "taskId": task_id, "recipientAgentId": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame)["tasks"][0]["state"],
            "cancelled",
            "{frame}"
        );
        // A terminal task cannot move.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "resume", "operationId": new_uuid(), "channelId": "ch-1", "taskId": task_id, "recipientAgentId": null}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `operationId` is a real idempotency key: an identical retry
    /// returns the stored channel without re-applying (one message, one
    /// task), the same id with a different body is a 400, and `resume`
    /// only re-queues a paused/failed task (400 on queued/running).
    #[tokio::test]
    async fn channel_operation_id_receipts_and_resume_restriction() {
        let dir = scratch("channels-operation-id");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        // Receipts are process-wide keyed by (channelId, operationId),
        // so this test uses its own channel id with fixed operation ids.
        let channel_id = format!("ch-{}", new_uuid());
        create_channel(&ctx, &channel_id).await;
        let send = json!({"type": "send", "operationId": "op-send-1", "channelId": channel_id, "text": "work", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []});
        let first = rpc(&ctx, "POST", "/v1/channels/commands", send.clone()).await;
        assert_eq!(first["result"]["status"], 200, "{first}");
        let retry = rpc(&ctx, "POST", "/v1/channels/commands", send).await;
        assert_eq!(
            result_body(&retry),
            result_body(&first),
            "identical retry must replay the receipt"
        );
        // Same operationId, different body: honest 400, nothing applied.
        let conflict = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": "op-send-1", "channelId": channel_id, "text": "other work", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        assert_eq!(conflict["error"]["status"], 400, "{conflict}");
        assert_eq!(error_code(&conflict), "invalid_request", "{conflict}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": channel_id}),
        )
        .await;
        let page = result_body(&frame);
        assert_eq!(page["messages"].as_array().map(Vec::len), Some(1), "{page}");
        assert_eq!(page["tasks"].as_array().map(Vec::len), Some(1), "{page}");
        let task_id = page["tasks"][0]["id"].as_str().unwrap().to_string();
        assert_eq!(page["tasks"][0]["state"], "queued", "{page}");

        // Resume on a queued task is a 400, not a silent re-queue.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "resume", "operationId": new_uuid(), "channelId": channel_id, "taskId": task_id, "recipientAgentId": null}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        // Stop -> resume works once; a second resume is a 400 again.
        for kind in ["stop", "resume"] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/channels/commands",
                json!({"type": kind, "operationId": new_uuid(), "channelId": channel_id, "taskId": task_id, "recipientAgentId": null}),
            )
            .await;
            assert_eq!(frame["result"]["status"], 200, "{kind}: {frame}");
        }
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "resume", "operationId": new_uuid(), "channelId": channel_id, "taskId": task_id, "recipientAgentId": null}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The turn registry only reports ownership after the turn lock is
    /// marked acquired, and unregisters on drop — the gate `stop` uses
    /// before cancelling the shared ACP session.
    #[test]
    fn channel_turn_registration_gates_stop_cancel() {
        let task_id = format!("task-{}", new_uuid());
        assert!(!channel_turn_owns_lock(&task_id));
        let registration = ChannelTurnRegistration::register(&task_id);
        assert!(
            !channel_turn_owns_lock(&task_id),
            "registered but still waiting on the turn lock"
        );
        registration.mark_owns_turn();
        assert!(channel_turn_owns_lock(&task_id));
        drop(registration);
        assert!(!channel_turn_owns_lock(&task_id));
    }

    #[tokio::test]
    async fn channel_reassign_moves_the_task_to_another_member() {
        let dir = scratch("channels-reassign");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "work", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let task_id = result_body(&frame)["tasks"][0]["id"]
            .as_str()
            .unwrap()
            .to_string();
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "reassign", "operationId": new_uuid(), "channelId": "ch-1", "taskId": task_id, "recipientAgentId": "agent-2"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let task = &result_body(&frame)["tasks"][0];
        assert_eq!(task["ownerAgentId"], "agent-2", "{task}");
        assert_eq!(task["state"], "queued", "{task}");
        // A non-member cannot take the task.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "reassign", "operationId": new_uuid(), "channelId": "ch-1", "taskId": task_id, "recipientAgentId": "ghost"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_delete_removes_everything() {
        let dir = scratch("channels-delete");
        // Only the agent fixture exists initially. Channel schema setup
        // must create the thread FK target before deletion can succeed.
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "work", "recipientAgentId": null, "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/delete",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        assert_eq!(frame["result"]["body"], Value::Null, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(error_code(&frame), "not_found", "{frame}");
        let frame = rpc(&ctx, "GET", "/v1/channels", json!(null)).await;
        assert_eq!(result_body(&frame), &json!([]), "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_memories_crud_and_dedup() {
        let dir = scratch("channels-memories");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories/create",
            json!({"channelId": "ch-1", "text": "The user likes tea."}),
        )
        .await;
        let memory_id = result_body_status(&frame, 201)["id"]
            .as_str()
            .unwrap()
            .to_string();
        // The same text (different case/whitespace) returns the existing one.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories/create",
            json!({"channelId": "ch-1", "text": "  the USER likes  tea. "}),
        )
        .await;
        assert_eq!(result_body_status(&frame, 201)["id"], memory_id, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).as_array().map(Vec::len),
            Some(1),
            "{frame}"
        );
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories/update",
            json!({"channelId": "ch-1", "memoryId": memory_id, "text": "The user likes coffee."}),
        )
        .await;
        assert_eq!(
            result_body(&frame)["text"],
            "The user likes coffee.",
            "{frame}"
        );
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories/delete",
            json!({"channelId": "ch-1", "memoryId": memory_id}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!([]), "{frame}");
        // Clear removes the rest.
        rpc(
            &ctx,
            "POST",
            "/v1/channels/memories/create",
            json!({"channelId": "ch-1", "text": "One."}),
        )
        .await;
        rpc(
            &ctx,
            "POST",
            "/v1/channels/memories/create",
            json!({"channelId": "ch-1", "text": "Two."}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories/clear",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/memories",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!([]), "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_routines_crud_test_and_runs() {
        let dir = scratch("channels-routines");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        let schedule = json!({"kind": "interval", "amount": 60, "unit": "minutes", "anchorAt": "2030-01-01T00:00:00Z"});
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines/create",
            json!({"channelId": "ch-1", "name": "Morning", "instruction": "Summarise the news.", "active": true, "timezone": "UTC", "schedule": schedule}),
        )
        .await;
        let routine = result_body_status(&frame, 201).clone();
        let routine_id = routine["id"].as_str().unwrap().to_string();
        assert_eq!(
            routine["trigger"]["nextRunAt"], "2030-01-01T00:00:00.000Z",
            "{routine}"
        );
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).as_array().map(Vec::len),
            Some(1),
            "{frame}"
        );
        // Update the name; the trigger re-arms only when the schedule changes.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines/update",
            json!({"channelId": "ch-1", "routineId": routine_id, "name": "Morning brief"}),
        )
        .await;
        assert_eq!(result_body(&frame)["name"], "Morning brief", "{frame}");
        assert_eq!(
            result_body(&frame)["trigger"]["nextRunAt"],
            "2030-01-01T00:00:00.000Z",
            "{frame}"
        );
        // No runs yet.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines/runs",
            json!({"channelId": "ch-1", "routineId": routine_id, "limit": 10}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!([]), "{frame}");
        // Test posts the instruction and queues a run.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines/test",
            json!({"channelId": "ch-1", "routineId": routine_id}),
        )
        .await;
        let run = result_body_status(&frame, 201).clone();
        assert_eq!(run["status"], "queued", "{run}");
        assert_eq!(run["kind"], "manual", "{run}");
        assert!(run["requestMessageId"].is_string(), "{run}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines/runs",
            json!({"channelId": "ch-1", "routineId": routine_id, "limit": 10}),
        )
        .await;
        assert_eq!(
            result_body(&frame).as_array().map(Vec::len),
            Some(1),
            "{frame}"
        );
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let page = result_body(&frame);
        assert_eq!(
            page["messages"][0]["author"]["id"],
            format!("routine:{routine_id}"),
            "{page}"
        );
        // Delete the routine and its runs.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines/delete",
            json!({"channelId": "ch-1", "routineId": routine_id}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/routines",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!([]), "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_wake_fails_a_task_without_an_agent() {
        let dir = scratch("channels-wake");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        create_channel(&ctx, "ch-1").await;
        rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": "ch-1", "text": "work", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        // No agent binary in the scratch dir: the turn fails fast and the
        // task is marked failed instead of spinning forever.
        wake_channel_work(&ctx).await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": "ch-1"}),
        )
        .await;
        let task = &result_body(&frame)["tasks"][0];
        assert_eq!(task["state"], "failed", "{task}");
        assert!(task["error"].is_string(), "{task}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    fn ctx_message(id: &str, sequence: u64, kind: &str, name: &str, text: &str) -> Value {
        json!({
            "id": id, "channelId": "ch-1", "sequence": sequence,
            "author": {"kind": kind, "id": name, "name": name},
            "taskId": null, "superseded": false,
            "message": {"id": id, "text": text, "author": "user",
                        "createdAt": "2026-01-01T00:00:00Z", "status": "completed"},
        })
    }

    /// Context is this channel's transcript up to the request, in
    /// order; superseded replies and later messages never enter, and
    /// the original instruction — not an agent reply — closes the
    /// prompt as the current request.
    #[test]
    fn channel_context_prompt_is_scoped_ordered_and_ends_with_the_request() {
        let mut superseded = ctx_message("m-3", 3, "agent", "agent-1", "resposta velha");
        superseded["superseded"] = json!(true);
        let messages = vec![
            ctx_message("m-1", 1, "member", "owner", "primeiro pedido"),
            ctx_message("m-2", 2, "agent", "agent-1", "resposta do agente"),
            superseded,
            ctx_message("m-4", 4, "member", "owner", "continua por favor"),
            ctx_message("m-5", 5, "member", "owner", "mensagem futura"),
        ];
        let prompt = channel_context_prompt("Seja breve.", &messages, "m-4", "primeiro pedido");
        assert!(
            prompt.contains("[Instruções do canal]\nSeja breve."),
            "{prompt}"
        );
        let first = prompt.find("primeiro pedido").expect("first");
        let reply = prompt
            .find("resposta do agente")
            .expect("reply in transcript");
        let follow = prompt
            .find("continua por favor")
            .expect("follow-up delivered");
        assert!(first < reply && reply < follow, "{prompt}");
        assert!(!prompt.contains("resposta velha"), "{prompt}");
        assert!(!prompt.contains("mensagem futura"), "{prompt}");
        assert!(
            prompt.ends_with("[Pedido atual]\nprimeiro pedido"),
            "retry re-runs the original request, never the agent reply: {prompt}"
        );
        // No prior transcript: the instruction stands alone.
        let solo = vec![ctx_message("m-1", 1, "member", "owner", "oi")];
        assert_eq!(channel_context_prompt("", &solo, "m-1", "oi"), "oi");
    }

    /// Mailbox order: a stopped-then-resumed task joins the back of
    /// the line instead of jumping ahead of work queued meanwhile,
    /// and stop/resume never duplicates the task.
    #[tokio::test]
    async fn resumed_task_joins_the_back_of_the_mailbox_without_duplicating() {
        let dir = scratch("channels-mailbox-order");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        let channel_id = format!("ch-{}", new_uuid());
        create_channel(&ctx, &channel_id).await;
        let mut task_ids = Vec::new();
        for text in ["primeira", "segunda"] {
            rpc(
                &ctx,
                "POST",
                "/v1/channels/commands",
                json!({"type": "send", "operationId": new_uuid(), "channelId": channel_id, "text": text, "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
            )
            .await;
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/channels/read",
                json!({"channelId": channel_id}),
            )
            .await;
            let tasks = result_body(&frame)["tasks"]
                .as_array()
                .expect("tasks")
                .clone();
            task_ids.push(
                tasks
                    .last()
                    .and_then(|t| t["id"].as_str())
                    .expect("task id")
                    .to_string(),
            );
        }
        for kind in ["stop", "resume"] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/channels/commands",
                json!({"type": kind, "operationId": new_uuid(), "channelId": channel_id, "taskId": task_ids[0], "recipientAgentId": null}),
            )
            .await;
            assert_eq!(frame["result"]["status"], 200, "{kind}: {frame}");
        }
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": channel_id}),
        )
        .await;
        let tasks = result_body(&frame)["tasks"]
            .as_array()
            .expect("tasks")
            .clone();
        assert_eq!(tasks.len(), 2, "stop/resume duplicated a task: {tasks:?}");
        assert_eq!(
            tasks[0]["id"], task_ids[1],
            "queued work keeps its place: {tasks:?}"
        );
        assert_eq!(
            tasks[1]["id"], task_ids[0],
            "resumed task goes to the back: {tasks:?}"
        );
        assert_eq!(tasks[1]["state"], "queued", "{tasks:?}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A stale run (stop+resume bumped the revision) cannot complete
    /// the task or post its reply; the owning run completes exactly
    /// once even if completion is attempted twice.
    #[tokio::test]
    async fn stale_run_cannot_complete_or_duplicate_the_reply() {
        let dir = scratch("channels-stale-run");
        seed_agents(&dir);
        let ctx = ctx_for(&dir);
        let channel_id = format!("ch-{}", new_uuid());
        create_channel(&ctx, &channel_id).await;
        rpc(
            &ctx,
            "POST",
            "/v1/channels/commands",
            json!({"type": "send", "operationId": new_uuid(), "channelId": channel_id, "text": "work", "recipientAgentId": "agent-1", "replyToMessageId": null, "attachmentDraftIds": []}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": channel_id}),
        )
        .await;
        let mut task = result_body(&frame)["tasks"][0].clone();
        // Simulate the wake marking it running at revision 7.
        task["state"] = json!("running");
        task["revision"] = json!(7);
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("db");
        conn.execute(
            "UPDATE projection_channel_tasks SET task_json = ?1 WHERE task_id = ?2",
            rusqlite::params![task.to_string(), task["id"].as_str().expect("id")],
        )
        .expect("mark running");
        drop(conn);
        // Stale revision: discarded, nothing posted.
        complete_channel_task(&ctx, &task, 6, &Ok("resposta velha".to_string())).await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": channel_id}),
        )
        .await;
        let page = result_body(&frame).clone();
        assert_eq!(page["tasks"][0]["state"], "running", "{page}");
        assert_eq!(page["messages"].as_array().map(Vec::len), Some(1), "{page}");
        // Owning revision completes once; a repeat posts nothing more.
        complete_channel_task(&ctx, &task, 7, &Ok("resposta".to_string())).await;
        complete_channel_task(&ctx, &task, 7, &Ok("resposta".to_string())).await;
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/channels/read",
            json!({"channelId": channel_id}),
        )
        .await;
        let page = result_body(&frame).clone();
        assert_eq!(page["tasks"][0]["state"], "completed", "{page}");
        assert_eq!(page["messages"].as_array().map(Vec::len), Some(2), "{page}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn memory_text_folds_quotes_dashes_and_case() {
        assert_eq!(
            fold_memory_text("  The  USER\u{2019}s Tea\u{2014}hot "),
            "the user's tea-hot"
        );
        assert_eq!(fold_memory_text("A  B"), "a b");
    }
}
