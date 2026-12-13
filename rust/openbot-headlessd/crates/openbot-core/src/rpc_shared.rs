//! Shared RPC types and helpers (extracted from `rpc.rs` in the 2026-12-08
//! crate split).
//!
//! These are the pieces the feature crates need: `Ctx`, `RpcError`, the
//! SQLite helpers, the agent/thread/routine helpers and the small
//! validation/formatting helpers. They live here (in `openbot-core`) so no
//! feature crate has to depend on the dispatcher crate (`openbot-rpc`),
//! which would be a dependency cycle.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;

use chrono::{DateTime, Utc};
use serde_json::{json, Value};

#[derive(Clone)]
pub struct Ctx {
    pub acp: Arc<crate::acp::Acp>,
    pub workdir: PathBuf,
    pub user_data: PathBuf,
    /// Legacy global turn mutex, kept only so existing `Ctx`
    /// constructors keep compiling. Turn concurrency is governed by
    /// the scoped gates (`acquire_turn_gates`); nothing in the chat
    /// path takes this lock any more, and other callers must not use
    /// it as a serializer (it would reintroduce the 1-turn-global
    /// behaviour the scoped sessions removed).
    pub turn: Arc<tokio::sync::Mutex<()>>,
    /// Live events channel (the remote pump). When present, a chat turn
    /// streams `turn-started` + `conversation-delta` frames as the agent
    /// produces text instead of one delta at the end. Tests pass `None`.
    ///
    /// It is a broadcast sender so the context survives Signal reconnects:
    /// each connection subscribes and forwards to its own rpc channel.
    pub events: Option<tokio::sync::broadcast::Sender<(String, String)>>,
    /// Upload staging, attachment drafts and download sources.
    pub files: Arc<crate::files::Store>,
}

pub const MAX_JSON_FRAME_BYTES: usize = 2 * 1024 * 1024;

pub const MAX_TEXT_CHARS: usize = 100_000;

/// Safety ceiling for an explicit per-request turn timeout: 24 h. A
/// request may ask for less; nothing may hold a turn gate longer.
pub const MAX_TIMEOUT_S: u64 = 24 * 60 * 60;

pub async fn emit_event(
    tx: &tokio::sync::broadcast::Sender<(String, String)>,
    payload: Value,
) -> bool {
    let payload_len = serde_json::to_string(&payload)
        .map(|t| t.len())
        .unwrap_or(usize::MAX);
    if payload_len.saturating_add(256) > MAX_JSON_FRAME_BYTES {
        eprintln!("rpc: op=event result=dropped_too_large");
        return false;
    }
    let _guard = event_send_lock().lock().await;
    let Some(frame) = event_frame(payload) else {
        return false;
    };
    // A reconnecting client recovers persisted messages from the snapshot.
    tx.send(("events".to_string(), frame)).is_ok()
}

// Called under event_send_lock. A live turn must publish its sequence now,
// not reserve one for the worker to discard and replace with a second one.
fn deliver_chat_event(ctx: &Ctx, payload: Value, fallback: &mut Vec<(String, String)>) {
    if let Some(frame) = event_frame(payload) {
        let item = ("events".to_string(), frame);
        if let Some(events) = &ctx.events {
            let _ = events.send(item);
        } else {
            fallback.push(item);
        }
    }
}

#[derive(Debug)]
pub struct RpcError {
    pub code: String,
    pub message: String,
    pub status: u16,
}

impl RpcError {
    pub fn new(code: &str, message: &str, status: u16) -> Self {
        Self {
            code: code.to_string(),
            message: truncate_chars(message, 512),
            status,
        }
    }
    pub fn unsupported(message: &str) -> Self {
        Self::new("unsupported_operation", message, 400)
    }
    pub fn host_error(message: &str) -> Self {
        // Spec SS4.1: host-generated `host_error` maps to HTTP 500.
        Self::new("host_error", message, 500)
    }
}

pub fn truncate_chars(text: &str, max: usize) -> String {
    text.chars().take(max).collect()
}

pub fn truncate_utf16(text: &str, max_units: usize) -> String {
    let mut units = 0usize;
    let mut end = text.len();
    for (idx, ch) in text.char_indices() {
        let width = ch.len_utf16();
        if units + width > max_units {
            end = idx;
            break;
        }
        units += width;
    }
    text[..end].to_string()
}

pub fn utf16_len_ok(text: &str, max_units: usize) -> bool {
    text.chars().map(char::len_utf16).sum::<usize>() <= max_units
}

pub fn is_identifier(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b':' || b == b'-')
}

/// The Bun codec identifier (`isIdentifier` in the contracts, as
/// `side_question::is_wire_identifier` mirrors it): non-empty, at most
/// 128 UTF-16 units, no charset restriction. Routes whose Bun codec
/// uses that criterion must not use the stricter [`is_identifier`],
/// which would 400 ids the Bun host accepts.
pub fn is_wire_identifier(value: &str) -> bool {
    !value.is_empty() && utf16_len_ok(value, 128)
}

pub fn valid_request_id(frame: &Value) -> Option<String> {
    frame
        .get("requestId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
}

/// How long an in-flight idempotency slot may live before it is
/// presumed abandoned (executor panicked or was dropped without
/// finishing): the longest legitimate execution is one turn at the
/// explicit-timeout ceiling, plus margin. Past the lease, waiters are
/// released with `None` and the slot is pruned from `in_flight`, so a
/// panic can no longer hang every duplicate of the request forever.
pub const IDEMPOTENCY_LEASE: std::time::Duration =
    std::time::Duration::from_secs(MAX_TIMEOUT_S + 300);

pub struct IdempotencySlot {
    /// `None` = still running; `Some(frame)` = finished (`frame` itself
    /// is `None` when the executor produced no cacheable frame). The
    /// outer `Option` is what distinguishes "finished with nothing"
    /// from "not finished yet" — conflating them left waiters and the
    /// `in_flight` entry hanging on the no-frame path.
    result: tokio::sync::watch::Sender<Option<Option<String>>>,
    /// Anchor receiver: `watch::Sender::send` fails (and drops the value)
    /// when no receiver exists, which would leave a late waiter waiting
    /// forever. Keeping one alive makes the final value always observable.
    _anchor: tokio::sync::watch::Receiver<Option<Option<String>>>,
    created: std::time::Instant,
}

impl IdempotencySlot {
    pub fn new() -> Self {
        let (result, anchor) = tokio::sync::watch::channel(None);
        Self {
            result,
            _anchor: anchor,
            created: std::time::Instant::now(),
        }
    }

    pub fn finish(&self, frame: Option<String>) {
        let _ = self.result.send(Some(frame));
    }

    pub fn is_finished(&self) -> bool {
        self.result.borrow().is_some()
    }

    fn lease_expired(&self) -> bool {
        self.created.elapsed() >= IDEMPOTENCY_LEASE
    }

    pub async fn wait(&self) -> Option<String> {
        let mut rx = self.result.subscribe();
        loop {
            if let Some(frame) = rx.borrow().clone() {
                return frame;
            }
            if self.lease_expired() {
                // Executor never finished (panic/abandon): release the
                // waiter instead of hanging it forever. The slot is
                // pruned from `in_flight` on the next `idempotency()`
                // access, so a later duplicate re-runs the request.
                return None;
            }
            // Wake on finish, or re-check the lease at least hourly.
            let _ = tokio::time::timeout(std::time::Duration::from_secs(3600), rx.changed()).await;
        }
    }
}

/// Drop guard for the executing side of an idempotency slot: finishing
/// the slot `None` and removing it from `in_flight` on drop unless
/// `disarm`ed after a normal finish. Adopting it in the dispatcher
/// makes an executor panic release waiters immediately instead of at
/// the lease; until then the lease in `wait`/`idempotency` is the
/// bound. (Core provides it; the dispatcher lane owns adopting it.)
pub struct IdempotencyRunGuard {
    key: String,
    slot: Arc<IdempotencySlot>,
    armed: bool,
}

impl IdempotencyRunGuard {
    pub fn new(key: String, slot: Arc<IdempotencySlot>) -> Self {
        Self {
            key,
            slot,
            armed: true,
        }
    }

    pub fn disarm(&mut self) {
        self.armed = false;
    }
}

impl Drop for IdempotencyRunGuard {
    fn drop(&mut self) {
        if !self.armed || self.slot.is_finished() {
            return;
        }
        self.slot.finish(None);
        // Try-only: a drop while the cache lock is held on this thread
        // must not deadlock; the prune in `idempotency()` removes the
        // finished slot on the next access either way.
        if let Ok(mut guard) = idempotency().try_lock() {
            if guard
                .in_flight
                .get(&self.key)
                .is_some_and(|current| Arc::ptr_eq(current, &self.slot))
            {
                guard.in_flight.remove(&self.key);
            }
        }
    }
}

impl Default for IdempotencySlot {
    fn default() -> Self {
        Self::new()
    }
}

/// Extracts the turn id from a text frame (payload/turnId, payload/retry/turnId, or turnId).
pub fn frame_turn_id(frame: &str) -> Option<String> {
    let value: Value = serde_json::from_str(frame).ok()?;
    let candidate = value
        .pointer("/payload/turnId")
        .or_else(|| value.pointer("/payload/retry/turnId"))
        .or_else(|| value.get("turnId"))?;
    candidate
        .as_str()
        .filter(|id| !id.is_empty())
        .map(str::to_string)
}

#[derive(Default)]
pub struct Idempotency {
    /// Completed non-GET responses, oldest first (LRU by insertion).
    pub entries: std::collections::VecDeque<(String, String)>,
    pub chars: usize,
    pub in_flight: std::collections::HashMap<String, Arc<IdempotencySlot>>,
}

pub fn idempotency() -> &'static std::sync::Mutex<Idempotency> {
    static CACHE: std::sync::OnceLock<std::sync::Mutex<Idempotency>> = std::sync::OnceLock::new();
    let cache = CACHE.get_or_init(|| std::sync::Mutex::new(Idempotency::default()));
    // Prune abandoned slots (executor panicked/dropped, or finished
    // with no frame without removing itself) so a duplicate request
    // re-runs instead of joining a dead slot forever. Finished slots
    // are pruned at once; unfinished ones at the lease. Waiters on a
    // pruned unfinished slot are released with `None`.
    if let Ok(mut guard) = cache.try_lock() {
        let stale: Vec<String> = guard
            .in_flight
            .iter()
            .filter(|(_, slot)| slot.is_finished() || slot.lease_expired())
            .map(|(key, _)| key.clone())
            .collect();
        for key in stale {
            if let Some(slot) = guard.in_flight.remove(&key) {
                if !slot.is_finished() {
                    slot.finish(None);
                }
            }
        }
    }
    cache
}

pub fn query_get(query: &[(String, String)], key: &str) -> Option<String> {
    query
        .iter()
        .find(|(k, _)| k == key)
        .map(|(_, v)| v.clone())
        .filter(|v| !v.is_empty())
}

// ---------------------------------------------------------------------------
// Turn orchestration (fix2): scoped ACP sessions, Bun-faithful concurrency,
// per-agent context, attachment blocks and turn activity.
//
// The Bun host runs one ACP session per thread with the agent's own
// workspace as cwd and the agent's developer instructions prepended when
// they change (`acp-client.ts` `prompt`/`promptBlocksEffect`,
// `developer-instructions.ts`). Concurrency there is three nested limits,
// not one global lock: a host-wide turn limit derived from RAM
// (`packages/server-headless/src/main.ts` `turnLimit`: <=5 GiB -> 2,
// <=10 GiB -> 8, otherwise 16, overridable by the stored host turn
// limit), a per-agent task limit (`agentTaskLimit`: the agent's stored
// `taskLimit` 1..=4, default 4), and one running turn per lane/thread
// (the drain scheduler serialises each lane). This section mirrors that
// shape with semaphores so turns of different agents/threads overlap and
// only the same conversation serialises, preserving message order.
// ---------------------------------------------------------------------------

/// `INPUT_LIMITS.attachments` in the contracts: at most 10 files per
/// message, enforced before anything is persisted.
pub const MAX_ATTACHMENTS: usize = 10;
/// `ATTACHMENT_LIMITS.fileBytes` / `totalBytes` in the contracts.
pub const MAX_ATTACHMENT_FILE_BYTES: u64 = 100 * 1024 * 1024;
pub const MAX_ATTACHMENT_TOTAL_BYTES: u64 = 250 * 1024 * 1024;
/// `ACP_PROMPT_MEDIA_BASE64_BYTES` in the Bun ACP client: inline media
/// (image/audio base64) in one prompt is capped at 24 MiB of base64;
/// anything past the cap degrades to a plain file reference, exactly
/// like `promptBlocksEffect` falling back to `Attached local file: …`.
pub const MAX_PROMPT_MEDIA_BASE64_BYTES: usize = 24 * 1024 * 1024;
/// `ACP_PROMPT_AUDIO_BASE64_BYTES` in the Bun ACP client.
pub const MAX_PROMPT_AUDIO_BASE64_BYTES: usize = 19 * 1024 * 1024;
/// `AGENT_TASK_LIMIT_DEFAULT` / `AGENT_TASK_LIMIT_MAX` in the contracts.
pub const DEFAULT_AGENT_TASK_LIMIT: usize = 4;
pub const MAX_AGENT_TASK_LIMIT: usize = 4;
/// Stored host turn limits are codec-bounded to 1..=128; `"unlimited"`
/// is served by a semaphore of that size (no realistic host runs more
/// concurrent ACP turns than the codec can even name).
pub const MAX_HOST_TURN_LIMIT: usize = 128;

/// Host-wide concurrent-turn limit for a machine with `total_ram_bytes`
/// of RAM: the Bun headless host's `turnLimit()` tiers verbatim.
pub fn turn_limit_for_total_ram(total_ram_bytes: u64) -> usize {
    const GIB: u64 = 1024 * 1024 * 1024;
    if total_ram_bytes <= 5 * GIB {
        2
    } else if total_ram_bytes <= 10 * GIB {
        8
    } else {
        16
    }
}

/// Total RAM from `/proc/meminfo` (`MemTotal`, KiB); `None` off Linux.
fn total_ram_bytes() -> Option<u64> {
    let text = std::fs::read_to_string("/proc/meminfo").ok()?;
    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("MemTotal:") {
            let kib: u64 = rest.split_whitespace().next()?.parse().ok()?;
            return Some(kib.saturating_mul(1024));
        }
    }
    None
}

/// Effective host-wide turn limit: the stored host turn limit
/// (`host-turn-limits` settings section, written by the
/// `host-turn-limits-v1` routes) wins over the RAM tier, mirroring the
/// Bun `MemoryHold.turnLimit` (`chosen ?? automatic`).
pub fn host_turn_limit(ctx: &Ctx) -> usize {
    let doc = crate::settings::load(ctx, "host-turn-limits");
    match doc.get("turnLimit") {
        Some(Value::String(text)) if text == "unlimited" => MAX_HOST_TURN_LIMIT,
        Some(value) => match value.as_u64() {
            Some(limit) if (1..=MAX_HOST_TURN_LIMIT as u64).contains(&limit) => limit as usize,
            _ => turn_limit_for_total_ram(total_ram_bytes().unwrap_or(0)),
        },
        None => turn_limit_for_total_ram(total_ram_bytes().unwrap_or(0)),
    }
}

/// [`host_turn_limit`] with the settings read on a blocking thread,
/// for async callers.
pub async fn host_turn_limit_async(ctx: &Ctx) -> usize {
    let ctx = ctx.clone();
    tokio::task::spawn_blocking(move || host_turn_limit(&ctx))
        .await
        .unwrap_or_else(|_| turn_limit_for_total_ram(total_ram_bytes().unwrap_or(0)))
}

/// Per-agent concurrent-turn limit: the stored `taskLimit`
/// (`settings/limits.json`, `agent-task-limit-v1`) clamped to the codec
/// range, defaulting to [`DEFAULT_AGENT_TASK_LIMIT`].
pub fn agent_task_limit(ctx: &Ctx, agent_id: &str) -> usize {
    let doc = crate::settings::load(ctx, "limits");
    doc.get("agents")
        .and_then(|agents| agents.get(agent_id))
        .and_then(|entry| entry.get("taskLimit"))
        .and_then(Value::as_u64)
        .filter(|limit| (1..=MAX_AGENT_TASK_LIMIT as u64).contains(limit))
        .map(|limit| limit as usize)
        .unwrap_or(DEFAULT_AGENT_TASK_LIMIT)
}

/// The three nested turn gates. One process-wide instance: the limits
/// are host properties, and every `Ctx` in the process serves the same
/// host. Semaphores are (re)sized lazily — a stored limit change takes
/// effect for the next turn once no permit of the old size is held, so
/// a resize never strands a running turn.
struct TurnGates {
    global: Option<(usize, Arc<tokio::sync::Semaphore>)>,
    agents: HashMap<String, (usize, Arc<tokio::sync::Semaphore>)>,
    threads: HashMap<(String, String), Arc<tokio::sync::Mutex<()>>>,
}

fn turn_gates() -> &'static std::sync::Mutex<TurnGates> {
    static GATES: std::sync::OnceLock<std::sync::Mutex<TurnGates>> = std::sync::OnceLock::new();
    GATES.get_or_init(|| {
        std::sync::Mutex::new(TurnGates {
            global: None,
            agents: HashMap::new(),
            threads: HashMap::new(),
        })
    })
}

fn sized_semaphore(
    slot: &mut Option<(usize, Arc<tokio::sync::Semaphore>)>,
    limit: usize,
) -> Arc<tokio::sync::Semaphore> {
    let limit = limit.max(1);
    if let Some((size, semaphore)) = slot.as_ref() {
        // Same size, or permits of the old size are held: keep it for
        // this turn; a resize lands when the gate drains.
        if *size == limit || semaphore.available_permits() < *size {
            return Arc::clone(semaphore);
        }
    }
    let semaphore = Arc::new(tokio::sync::Semaphore::new(limit));
    *slot = Some((limit, Arc::clone(&semaphore)));
    semaphore
}

/// Permits for one running turn, held for the whole prompt. Dropping
/// releases the thread lane, the agent slot and the host slot.
pub struct TurnGatePermits {
    _thread: tokio::sync::OwnedMutexGuard<()>,
    _agent: tokio::sync::OwnedSemaphorePermit,
    _global: tokio::sync::OwnedSemaphorePermit,
}

/// Acquire the turn gates in lane -> agent -> host order (the same
/// order everywhere, so no lock-ordering deadlock): the same thread
/// serialises (message order in one conversation), one agent runs at
/// most `agent_limit` turns, and the host at most `global_limit`.
pub async fn acquire_turn_gates(
    agent_id: &str,
    thread_id: &str,
    agent_limit: usize,
    global_limit: usize,
) -> TurnGatePermits {
    let thread_gate = thread_lane_gate(agent_id, thread_id);
    let (agent_gate, global_gate) = {
        let mut gates = turn_gates()
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let mut agent_slot = gates.agents.remove(agent_id);
        let agent_gate = sized_semaphore(&mut agent_slot, agent_limit);
        if let Some(slot) = agent_slot {
            gates.agents.insert(agent_id.to_string(), slot);
        }
        let global_gate = sized_semaphore(&mut gates.global, global_limit);
        (agent_gate, global_gate)
    };
    let thread = thread_gate.lock_owned().await;
    // Semaphores here are never closed, so acquire cannot fail; the
    // expect documents that invariant instead of inventing an error.
    let agent = agent_gate
        .acquire_owned()
        .await
        .expect("turn gate semaphore is never closed");
    let global = global_gate
        .acquire_owned()
        .await
        .expect("turn gate semaphore is never closed");
    TurnGatePermits {
        _thread: thread,
        _agent: agent,
        _global: global,
    }
}

fn thread_lane_gate(agent_id: &str, thread_id: &str) -> Arc<tokio::sync::Mutex<()>> {
    let mut gates = turn_gates()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    if gates.threads.len() > 1024 {
        gates.threads.retain(|_, gate| Arc::strong_count(gate) > 1);
    }
    gates
        .threads
        .entry((agent_id.to_string(), thread_id.to_string()))
        .or_insert_with(|| Arc::new(tokio::sync::Mutex::new(())))
        .clone()
}

/// Try to hold one thread lane without waiting (the compact path:
/// render + scoped reset must not interleave with a turn starting on
/// the same thread). `None` means a turn holds or awaits the lane.
/// Wait until one agent/thread lane is free, then release it. The
/// queue worker waits here before marking an entry running, so the
/// snapshot never shows `running` for a turn still queued behind
/// another turn on the same lane; `send_chat` re-acquires the lane
/// itself as part of its gates.
pub async fn wait_thread_lane(agent_id: &str, thread_id: &str) {
    let _guard = thread_lane_gate(agent_id, thread_id).lock_owned().await;
}

pub fn try_acquire_thread_lane(
    agent_id: &str,
    thread_id: &str,
) -> Option<tokio::sync::OwnedMutexGuard<()>> {
    thread_lane_gate(agent_id, thread_id).try_lock_owned().ok()
}

/// Whether a turn is currently running (or queued) on this exact
/// agent/thread lane. Used by the compact path to refuse with the Bun
/// wait message instead of rotating a session mid-turn.
pub fn thread_lane_busy(agent_id: &str, thread_id: &str) -> bool {
    let gates = turn_gates()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    gates
        .threads
        .get(&(agent_id.to_string(), thread_id.to_string()))
        .is_some_and(|gate| gate.try_lock().is_err())
}

/// Explicit per-request turn timeout. The Bun host has no hard turn
/// ceiling, so the default is `None` (no timeout): only a timeout the
/// request itself carries is honoured, clamped to the documented
/// safety ceiling [`MAX_TIMEOUT_S`] so a wedged prompt cannot hold a
/// gate forever on an explicit-but-absurd value.
pub fn explicit_turn_timeout(body: &Value) -> Option<std::time::Duration> {
    body.get("timeout_s")
        .or_else(|| body.get("timeout"))
        .or_else(|| body.get("timeoutSec"))
        .and_then(Value::as_u64)
        .filter(|value| *value > 0)
        .map(|value| std::time::Duration::from_secs(value.min(MAX_TIMEOUT_S)))
}

/// Everything one turn needs from the agent's own stores, assembled
/// before the prompt: the real workspace (cwd), the developer
/// instructions text, and the fingerprint that keys the ACP session —
/// any change to instructions/memories/skills/folders/tools/model/
/// limits produces a new fingerprint and therefore a fresh session,
/// mirroring the Bun re-sending developer instructions when they
/// change (here the session itself rotates, which is stricter).
pub struct AgentTurnContext {
    pub cwd: PathBuf,
    pub developer_instructions: String,
    pub fingerprint: String,
    pub model: Option<String>,
    pub reasoning_effort: Option<String>,
    /// Backup model choices (`{provider, model, reasoningEffort?}`) in
    /// stored order, only when automatic failover is on.
    pub backup_models: Vec<Value>,
    pub task_limit: usize,
    /// Stored preferences with no real consumer on this host yet,
    /// named honestly instead of faked (see `assemble_agent_context`).
    pub unattributed: Vec<&'static str>,
}

/// The agent's real workspace: the stored `workspacePath` when set,
/// else `ctx.workdir/<agentId>` when that directory exists (the
/// instructions routes' convention), else the host workdir. The result
/// is canonicalised and must be an existing directory; the filesystem
/// root and the user-data root itself are refused (host state is never
/// an agent cwd), while a workspace *inside* user-data (the Bun
/// `OpenBot/Agents/<id>` layout) is legitimate.
pub fn resolve_agent_workspace(
    ctx: &Ctx,
    agent_id: &str,
    bot: Option<&Value>,
) -> Result<PathBuf, RpcError> {
    let stored = bot
        .and_then(|bot| bot.get("workspacePath"))
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|path| !path.is_empty());
    let candidate = match stored {
        Some(path) => expand_home(path),
        None => {
            let nested = ctx.workdir.join(agent_id);
            if nested.is_dir() {
                nested
            } else {
                ctx.workdir.clone()
            }
        }
    };
    if stored.is_some() && !candidate.exists() {
        // The Bun agent store creates the workspace on demand.
        let _ = std::fs::create_dir_all(&candidate);
    }
    let canonical = std::fs::canonicalize(&candidate)
        .map_err(|_| RpcError::host_error("agent workspace unavailable"))?;
    if !canonical.is_dir() || canonical.parent().is_none() {
        return Err(RpcError::host_error("agent workspace unavailable"));
    }
    if let Ok(user_data) = std::fs::canonicalize(&ctx.user_data) {
        if canonical == user_data {
            return Err(RpcError::host_error("agent workspace unavailable"));
        }
    }
    Ok(canonical)
}

fn expand_home(path: &str) -> PathBuf {
    if let Some(rest) = path.strip_prefix("~/") {
        if let Ok(home) = std::env::var("HOME") {
            return PathBuf::from(home).join(rest);
        }
    }
    PathBuf::from(path)
}

/// The agent instruction file (`AGENTS.md`, else `CLAUDE.md`) inside
/// the workspace, contained: a symlink escaping the workspace is not
/// read. Capped at the codec's 32_000-char instruction budget.
fn read_instruction_file(cwd: &Path) -> Option<(String, String)> {
    for name in ["AGENTS.md", "CLAUDE.md"] {
        let path = cwd.join(name);
        let Ok(canonical) = std::fs::canonicalize(&path) else {
            continue;
        };
        if !canonical.is_file() || !canonical.starts_with(cwd) {
            continue;
        }
        let Ok(bytes) = std::fs::read(&canonical) else {
            continue;
        };
        let text = String::from_utf8_lossy(&bytes).into_owned();
        return Some((name.to_string(), truncate_chars(&text, 32_000)));
    }
    None
}

/// Enabled skills for the workspace: lock-file entries
/// (`.openbot/skills-lock.json`) whose `enabled` is not `false`, plus
/// folder skills (`.opencode/skills`, `.agents/skills`,
/// `.claude/skills`) — a folder skill whose slug the lock disables is
/// excluded, which is the consumer the `set-enabled` route was
/// missing. Names only, capped at `INPUT_LIMITS.agentSkills` (32).
fn enabled_skills(cwd: &Path) -> Vec<String> {
    let mut disabled: Vec<String> = Vec::new();
    let mut enabled: Vec<String> = Vec::new();
    let lock_path = cwd.join(".openbot/skills-lock.json");
    if let Ok(text) = std::fs::read_to_string(&lock_path) {
        if let Ok(doc) = serde_json::from_str::<Value>(&text) {
            if let Some(skills) = doc.get("skills").and_then(Value::as_object) {
                for (id, entry) in skills {
                    let slug = entry
                        .get("slug")
                        .and_then(Value::as_str)
                        .unwrap_or(id.as_str());
                    if entry.get("enabled").and_then(Value::as_bool) == Some(false) {
                        disabled.push(slug.to_string());
                    } else {
                        enabled.push(slug.to_string());
                    }
                }
            }
        }
    }
    for root in [".opencode/skills", ".agents/skills", ".claude/skills"] {
        let Ok(entries) = std::fs::read_dir(cwd.join(root)) else {
            continue;
        };
        for entry in entries.flatten() {
            let slug = entry.file_name().to_string_lossy().to_string();
            if entry.path().join("SKILL.md").is_file() && !disabled.contains(&slug) {
                enabled.push(slug);
            }
        }
    }
    enabled.sort();
    enabled.dedup();
    enabled.truncate(32);
    enabled
}

/// Stored extra folders + exclusions for the agent
/// (`settings/agent-folders.json`, `agent-folders-v1`).
fn agent_folders(ctx: &Ctx, agent_id: &str) -> (Vec<String>, Vec<String>) {
    let doc = crate::settings::load(ctx, "agent-folders");
    let entry = doc
        .get("agents")
        .and_then(Value::as_array)
        .and_then(|agents| {
            agents
                .iter()
                .find(|entry| entry.get("agentId").and_then(Value::as_str) == Some(agent_id))
        });
    let strings = |key: &str| -> Vec<String> {
        entry
            .and_then(|entry| entry.get(key))
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .filter_map(Value::as_str)
                    .take(32)
                    .map(str::to_string)
                    .collect()
            })
            .unwrap_or_default()
    };
    (strings("folders"), strings("excluded"))
}

/// MCP servers this agent may use, by id only (never config values):
/// the `mcp-access` section maps server id -> `{agents, everyone}`;
/// `agents: null` means everyone (the Bun default access), a list
/// names the allowed agents, and `everyone: "none"` with no listing
/// excludes the agent.
fn mcp_servers_for_agent(ctx: &Ctx, agent_id: &str) -> Vec<String> {
    let doc = crate::settings::load(ctx, "mcp-access");
    let mut servers: Vec<String> = Vec::new();
    if let Some(map) = doc.get("servers").and_then(Value::as_object) {
        for (id, access) in map {
            let listed = access
                .get("agents")
                .and_then(Value::as_array)
                .is_some_and(|agents| agents.iter().any(|agent| agent.as_str() == Some(agent_id)));
            let everyone = access
                .get("everyone")
                .and_then(Value::as_str)
                .unwrap_or("use");
            let agents_null = access.get("agents").is_none_or(Value::is_null);
            if listed || (agents_null && everyone != "none") {
                servers.push(id.clone());
            }
        }
    }
    servers.sort();
    servers.truncate(100);
    servers
}

/// Backup model order for automatic failover (`settings/
/// backup-models.json`, `agent-backup-models-v1`): empty unless the
/// stored setting exists with `automatic: true`.
fn backup_models(ctx: &Ctx, agent_id: &str) -> Vec<Value> {
    let doc = crate::settings::load(ctx, "backup-models");
    let Some(setting) = doc.get(agent_id) else {
        return Vec::new();
    };
    if setting.get("automatic").and_then(Value::as_bool) != Some(true) {
        return Vec::new();
    }
    setting
        .get("order")
        .and_then(Value::as_array)
        .map(|order| order.iter().take(8).cloned().collect())
        .unwrap_or_default()
}

/// Whether a prompt failure looks like a provider usage/rate limit —
/// the only failure class the Bun host fails over to a backup model
/// for. Transport and other errors never re-prompt (the turn may have
/// already run tools; re-sending would duplicate side effects).
pub fn is_usage_limit_failure(message: &str) -> bool {
    let lower = message.to_ascii_lowercase();
    lower.contains("usage limit")
        || lower.contains("rate limit")
        || lower.contains("rate_limit")
        || lower.contains("quota")
        || lower.contains("too many requests")
        || lower.contains("429")
}

/// SHA-256 hex of the canonical context material. The material itself
/// (instructions, memories) never leaves the host; only the digest
/// keys the ACP session.
fn context_fingerprint(material: &str) -> String {
    use sha2::Digest;
    let digest = sha2::Sha256::digest(material.as_bytes());
    digest.iter().map(|byte| format!("{byte:02x}")).collect()
}

/// Conservative secret redaction for memory text entering a prompt.
/// The Bun host runs `redactSecrets` over every essential memory; the
/// features crate has its own floor for its route, but the core turn
/// path cannot depend on it, so the same floor lives here: private-key
/// blocks, bearer tokens, `key=value`/`key: value` credential
/// assignments and well-known token shapes (`sk-...`, `ghp_...`,
/// `github_pat_...`, `AKIA...`, `xox[bap]-...`). A floor, not parity:
/// anything else passes through, so the result is not a guarantee
/// that no secret can appear.
pub fn redact_memory_text(text: &str) -> String {
    if let Some(start) = text.find("-----BEGIN") {
        if let Some(end) = text[start..].find("-----END") {
            if let Some(close) = text[start + end..].find("-----") {
                let stop = start + end + close + 5;
                return format!(
                    "{}[redacted]{}",
                    redact_memory_text(&text[..start]),
                    redact_memory_text(&text[stop..])
                );
            }
        }
    }
    let mut out = String::with_capacity(text.len());
    let mut after_bearer = false;
    for token in text.split_inclusive(|c: char| c.is_whitespace()) {
        let word = token.trim_end();
        let suffix = &token[word.len()..];
        if after_bearer && !word.is_empty() {
            out.push_str("[redacted]");
            after_bearer = false;
        } else {
            after_bearer = word.eq_ignore_ascii_case("bearer");
            out.push_str(&redact_memory_word(word));
        }
        out.push_str(suffix);
    }
    out
}

fn redact_memory_word(word: &str) -> String {
    const MARK: &str = "[redacted]";
    let lower = word.to_ascii_lowercase();
    for key in [
        "api_key",
        "apikey",
        "api-key",
        "password",
        "passwd",
        "secret",
        "token",
        "access_token",
        "auth_token",
        "private_key",
    ] {
        if let Some(rest) = lower.strip_prefix(key) {
            if rest.starts_with('=') || rest.starts_with(':') {
                let cut = key.len() + 1;
                if word.len() > cut {
                    return format!("{}{MARK}", &word[..cut]);
                }
            }
        }
    }
    let bare =
        word.trim_matches(|c: char| matches!(c, '"' | '\'' | ',' | ';' | '(' | ')' | '[' | ']'));
    let shaped = (bare.starts_with("sk-") && bare.len() >= 20)
        || (bare.starts_with("ghp_") && bare.len() >= 20)
        || (bare.starts_with("github_pat_") && bare.len() >= 20)
        || (bare.starts_with("AKIA") && bare.len() == 20)
        || ((bare.starts_with("xoxb-") || bare.starts_with("xoxp-")) && bare.len() >= 15)
        || lower == "bearer"
        || word.contains("-----BEGIN")
        || (word.contains("PRIVATE") && word.contains("KEY-----"));
    if shaped {
        match word.find(bare) {
            Some(at) if !bare.is_empty() => {
                format!("{}{MARK}{}", &word[..at], &word[at + bare.len()..])
            }
            _ => MARK.to_string(),
        }
    } else {
        word.to_string()
    }
}

/// Essential memory ids for one agent from the selection table, or
/// `None` when the table/rows do not exist yet (no selection has
/// been materialised for this agent).
async fn essential_memory_ids(ctx: &Ctx, agent_id: &str) -> Option<Vec<String>> {
    let tables = crate::threads::existing_tables(ctx, &["agent_memory_selections"]).await;
    if !crate::threads::has_table(&tables, "agent_memory_selections") {
        return None;
    }
    // `agent_memory_selections` is keyed by `memory_id` only (no
    // `agent_id` column): scope the selection to the agent through the
    // memory row, exactly like `agent_memories::load_selections`. Querying
    // `WHERE agent_id = ...` here failed with "no such column" on every
    // turn's context assembly.
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT s.memory_id AS memory_id, s.inclusion AS inclusion \
             FROM agent_memory_selections AS s \
             JOIN projection_agent_memories AS m ON m.memory_id = s.memory_id \
             WHERE m.agent_id = {};",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    if rows.is_empty() {
        return None;
    }
    Some(
        rows.iter()
            .filter(|row| row.get("inclusion").and_then(Value::as_str) == Some("essential"))
            .filter_map(|row| row.get("memory_id").and_then(Value::as_str))
            .map(str::to_string)
            .collect(),
    )
}

/// Assemble the agent's turn context from the existing stores:
/// workspace, instruction file, memories (bounded by the stored
/// memory limit and the builtin-memory flag), enabled skills, folders,
/// MCP access, model/effort, limits (task/fast-mode/access), backup
/// models, plan-card preference and prompt-cache TTL.
///
/// Honest gaps, reported in `unattributed` instead of faked:
/// * prompt-cache TTL (`prompt-cache-ttl-v1`) — the ACP/opencode
///   session exposes no cache-TTL config option on this host; the
///   value joins the fingerprint (changing it rotates the session)
///   but is not applied to the provider. Candidate for unannouncing
///   in the dispatcher lane.
/// * fast mode / speed — no ACP config option id is known for it;
///   when set, it is stated in the instructions and the fingerprint,
///   not applied as a session option.
pub async fn assemble_agent_context(
    ctx: &Ctx,
    agent_id: &str,
    bot: Option<&Value>,
) -> Result<AgentTurnContext, RpcError> {
    // Every synchronous file read this assembly needs (workspace
    // resolution, settings sections, skills/folders/MCP/backup stores,
    // instruction file, task limit) runs on a blocking thread: sync IO
    // on the async runtime stalls every other turn sharing the worker.
    let (
        cwd,
        settings,
        limits,
        cache,
        skills,
        folders,
        excluded,
        mcp_servers,
        backups,
        instruction_file,
        task_limit,
    ) = {
        let ctx = ctx.clone();
        let agent_id = agent_id.to_string();
        let bot = bot.cloned();
        tokio::task::spawn_blocking(move || {
            let cwd = resolve_agent_workspace(&ctx, &agent_id, bot.as_ref())?;
            let settings = crate::settings::load(&ctx, "agent-settings");
            let limits = crate::settings::load(&ctx, "limits");
            let cache = crate::settings::load(&ctx, "cache-settings");
            let skills = enabled_skills(&cwd);
            let (folders, excluded) = agent_folders(&ctx, &agent_id);
            let mcp_servers = mcp_servers_for_agent(&ctx, &agent_id);
            let backups = backup_models(&ctx, &agent_id);
            let instruction_file = read_instruction_file(&cwd);
            let task_limit = agent_task_limit(&ctx, &agent_id);
            Ok::<_, RpcError>((
                cwd,
                settings,
                limits,
                cache,
                skills,
                folders,
                excluded,
                mcp_servers,
                backups,
                instruction_file,
                task_limit,
            ))
        })
        .await
        .map_err(|_| RpcError::host_error("agent context unavailable"))??
    };
    let bot_text = |key: &str| -> String {
        bot.and_then(|bot| bot.get(key))
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string()
    };
    let name = bot_text("name");
    let description = bot_text("description");
    let model = {
        let stored = bot_text("model");
        if stored.is_empty() {
            agent_model(ctx, agent_id).await
        } else {
            Some(stored)
        }
    };
    let effort = {
        let stored = bot_text("reasoningEffort");
        if stored.is_empty() || stored == "medium" {
            None
        } else {
            Some(stored)
        }
    };

    let own = settings
        .get("agents")
        .and_then(|agents| agents.get(agent_id))
        .and_then(|agent| agent.get("own"))
        .cloned()
        .unwrap_or_else(|| json!({}));
    let admin = settings
        .get("agents")
        .and_then(|agents| agents.get(agent_id))
        .and_then(|agent| agent.get("admin"))
        .cloned()
        .unwrap_or_else(|| json!({}));
    let defaults = settings
        .get("defaults")
        .cloned()
        .unwrap_or_else(|| json!({}));
    let memory_enabled = own.get("memory").and_then(Value::as_bool) != Some(false);
    let plan_quick_ack = own
        .get("quickAcknowledgement")
        .and_then(Value::as_bool)
        .or_else(|| {
            defaults
                .get("quickAcknowledgement")
                .and_then(Value::as_bool)
        })
        .unwrap_or(false);
    let access = admin
        .get("access")
        .and_then(Value::as_str)
        .filter(|value| *value == "full" || *value == "workspace")
        .unwrap_or("full")
        .to_string();

    let memory_limit = limits
        .get("agents")
        .and_then(|agents| agents.get(""))
        .and_then(|entry| entry.get("memoryLimit"))
        .and_then(Value::as_u64)
        .filter(|limit| [64, 128, 256, 512].contains(limit))
        .unwrap_or(256) as usize;
    let limit_entry = limits
        .get("agents")
        .and_then(|agents| agents.get(agent_id))
        .cloned()
        .unwrap_or_else(|| json!({}));
    let fast_mode = limit_entry.get("fastMode").and_then(Value::as_bool);
    let ultrafast = limit_entry
        .get("ultrafast")
        .and_then(Value::as_bool)
        .unwrap_or(false);

    let cache_ttl = cache
        .get("promptCacheTtl")
        .and_then(Value::as_str)
        .filter(|ttl| matches!(*ttl, "5m" | "1h"))
        .map(str::to_string);

    // Only essential memories enter the prompt (the selection the
    // app toggles, `agent-memories-v1` inclusion), bounded by the
    // stored memory limit and the 8192-byte essential budget. When
    // no selection rows exist yet (migrated agent, selection route
    // never read), fall back to the stored memories under the same
    // bounds instead of sending none.
    let memories: Vec<String> = if memory_enabled {
        let essential = essential_memory_ids(ctx, agent_id).await;
        let mut picked: Vec<String> = Vec::new();
        let mut bytes = 0usize;
        for memory in load_memories(ctx, agent_id).await {
            if picked.len() >= memory_limit {
                break;
            }
            if let Some(ids) = &essential {
                let id = memory.get("id").and_then(Value::as_str).unwrap_or("");
                if !ids.iter().any(|known| known == id) {
                    continue;
                }
            }
            let Some(text) = memory.get("text").and_then(Value::as_str) else {
                continue;
            };
            // Redact before truncation so a secret straddling the cut
            // cannot survive in halves.
            let text = truncate_chars(&redact_memory_text(text), 500);
            if bytes + text.len() > 8192 {
                continue;
            }
            bytes += text.len();
            picked.push(text);
        }
        picked
    } else {
        Vec::new()
    };

    let mut unattributed: Vec<&'static str> = Vec::new();
    if cache_ttl.is_some() {
        unattributed.push("prompt-cache-ttl");
    }
    if fast_mode == Some(true) || ultrafast {
        unattributed.push("agent-fast-mode");
    }

    // Developer instructions, in the Bun's spirit: identity, workspace
    // reach, the instruction file, memories, skills and tools. Only
    // facts from the stores above; nothing invented.
    let mut instructions = String::new();
    if !name.is_empty() {
        instructions.push_str(&format!("You are {name}, an OpenBot agent.\n"));
    }
    if !description.is_empty() {
        instructions.push_str(&format!("{description}\n"));
    }
    instructions.push_str(&format!(
        "Your working directory is {}.\n",
        cwd.to_string_lossy()
    ));
    if access == "workspace" {
        instructions.push_str(
            "The user limited you to Workspace only: your file tools reach only your \
             working directory, the shared directory, and the folders the user gave you. \
             Do not try to get around that limit.\n",
        );
    }
    if !folders.is_empty() {
        instructions.push_str(&format!(
            "Folders the user gave you access to: {}.\n",
            folders.join(", ")
        ));
    }
    if !excluded.is_empty() {
        instructions.push_str(&format!(
            "Folders excluded from your access: {}.\n",
            excluded.join(", ")
        ));
    }
    if !skills.is_empty() {
        instructions.push_str(&format!(
            "Enabled skills: {}. Use a skill when the task matches it.\n",
            skills.join(", ")
        ));
    }
    if !mcp_servers.is_empty() {
        instructions.push_str(&format!(
            "MCP servers available to you: {}.\n",
            mcp_servers.join(", ")
        ));
    }
    if plan_quick_ack {
        instructions.push_str(
            "Before starting work on a request, briefly acknowledge it and state your plan.\n",
        );
    }
    if !memories.is_empty() {
        instructions.push_str("What you remember about the user and past work:\n");
        for memory in &memories {
            instructions.push_str(&format!("- {memory}\n"));
        }
    }
    if let Some((file_name, text)) = &instruction_file {
        instructions.push_str(&format!(
            "\nInstructions from {file_name} in your workspace:\n{text}\n"
        ));
    }
    let developer_instructions = truncate_chars(&instructions, 64_000);

    let material = json!({
        "agentId": agent_id,
        "cwd": cwd.to_string_lossy(),
        "instructions": developer_instructions,
        "model": model,
        "effort": effort,
        "access": access,
        "skills": skills,
        "folders": folders,
        "excluded": excluded,
        "mcpServers": mcp_servers,
        "memoryEnabled": memory_enabled,
        "memoryLimit": memory_limit,
        "fastMode": fast_mode,
        "ultrafast": ultrafast,
        "cacheTtl": cache_ttl,
        "planQuickAck": plan_quick_ack,
        "backupModels": backups,
    })
    .to_string();

    Ok(AgentTurnContext {
        cwd,
        developer_instructions,
        fingerprint: context_fingerprint(&material),
        model,
        reasoning_effort: effort,
        backup_models: backups,
        task_limit,
        unattributed,
    })
}

/// One attachment validated for the prompt: the persisted row plus the
/// staged file facts the block builder needs.
pub struct PromptAttachment {
    pub row: AttachmentRow,
    pub name: String,
    pub mime: String,
    pub path: PathBuf,
    pub size: u64,
}

/// Validate the request's attachment drafts before anything is
/// persisted: at most [`MAX_ATTACHMENTS`] (duplicates refused, like
/// the Bun mailbox store), each draft resolvable, per-file and total
/// byte caps from the contracts, and a sane name/mime. Errors carry
/// the Bun messages (`Attach at most 10 files.`).
pub fn validate_attachments(ctx: &Ctx, body: &Value) -> Result<Vec<PromptAttachment>, RpcError> {
    let Some(ids) = body.get("attachmentDraftIds").and_then(Value::as_array) else {
        return Ok(Vec::new());
    };
    if ids.len() > MAX_ATTACHMENTS {
        return Err(RpcError::new(
            "invalid_request",
            &format!("Attach at most {MAX_ATTACHMENTS} files."),
            400,
        ));
    }
    let mut seen: Vec<String> = Vec::new();
    let mut total: u64 = 0;
    let mut attachments = Vec::new();
    for id in ids {
        let Some(id) = id.as_str().filter(|id| is_identifier(id)) else {
            return Err(RpcError::new(
                "invalid_request",
                "attachment draft not found",
                400,
            ));
        };
        if seen.iter().any(|known| known == id) {
            return Err(RpcError::new(
                "invalid_request",
                &format!("Attach at most {MAX_ATTACHMENTS} files."),
                400,
            ));
        }
        seen.push(id.to_string());
        let Some(staged) = ctx.files.attachment(id) else {
            return Err(RpcError::new(
                "invalid_request",
                "attachment draft not found",
                400,
            ));
        };
        let Some(summary) = ctx.files.summary(id) else {
            return Err(RpcError::new(
                "invalid_request",
                "attachment draft is unreadable",
                400,
            ));
        };
        // The metadata size is a claim; the file on disk decides.
        let size = std::fs::metadata(&staged.path)
            .map(|meta| meta.len())
            .unwrap_or(staged.size);
        if size > MAX_ATTACHMENT_FILE_BYTES {
            return Err(RpcError::new(
                "invalid_request",
                "attachment is too large",
                400,
            ));
        }
        total = total.saturating_add(size);
        if total > MAX_ATTACHMENT_TOTAL_BYTES {
            return Err(RpcError::new(
                "invalid_request",
                "attachments are too large",
                400,
            ));
        }
        let name = summary
            .get("name")
            .and_then(Value::as_str)
            .filter(|name| !name.is_empty() && name.chars().count() <= 255)
            .unwrap_or("file")
            .to_string();
        let mime = summary
            .get("mimeType")
            .and_then(Value::as_str)
            .filter(|mime| !mime.is_empty() && mime.len() <= 255)
            .unwrap_or("application/octet-stream")
            .to_string();
        attachments.push(PromptAttachment {
            row: AttachmentRow {
                summary,
                path: staged.path.to_string_lossy().to_string(),
                sha256: crate::files::sha256_file(&staged.path).unwrap_or_default(),
            },
            name,
            mime,
            path: staged.path,
            size,
        });
    }
    Ok(attachments)
}

/// Standard base64 (no line breaks), hand-rolled: this crate carries
/// no base64 dependency and ACP media blocks need exactly this.
pub fn base64_encode(bytes: &[u8]) -> String {
    const ALPHABET: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity(bytes.len().div_ceil(3) * 4);
    for chunk in bytes.chunks(3) {
        let b = [
            chunk[0] as u32,
            *chunk.get(1).unwrap_or(&0) as u32,
            *chunk.get(2).unwrap_or(&0) as u32,
        ];
        let n = (b[0] << 16) | (b[1] << 8) | b[2];
        out.push(ALPHABET[(n >> 18) as usize & 63] as char);
        out.push(ALPHABET[(n >> 12) as usize & 63] as char);
        out.push(if chunk.len() > 1 {
            ALPHABET[(n >> 6) as usize & 63] as char
        } else {
            '='
        });
        out.push(if chunk.len() > 2 {
            ALPHABET[n as usize & 63] as char
        } else {
            '='
        });
    }
    out
}

/// Raster image mimes the ACP prompt inlines as `image` blocks (the
/// same set the attachment summary previews as images).
fn inline_image_mime(mime: &str) -> bool {
    matches!(
        mime,
        "image/png" | "image/jpeg" | "image/gif" | "image/webp" | "image/avif"
    )
}

/// Build the ACP prompt blocks for one turn, mirroring the Bun
/// `promptBlocksEffect`: developer instructions first (only when
/// `include_instructions`, i.e. a fresh session), then the user text,
/// then attachments — images and audio inline as base64 media blocks
/// within the Bun media caps, everything else (and any media past the
/// cap) as a safe local-file reference the agent can read from disk.
/// Attachment paths here are the contained draft paths from
/// `files::Store::attachment`, never request-supplied paths.
pub fn build_prompt_blocks(
    developer_instructions: Option<&str>,
    text: &str,
    attachments: &[PromptAttachment],
) -> Value {
    let mut blocks: Vec<Value> = Vec::new();
    if let Some(instructions) = developer_instructions.filter(|text| !text.trim().is_empty()) {
        blocks.push(json!({
            "type": "text",
            "text": format!(
                "<openbot-developer-instructions>\n{instructions}\n</openbot-developer-instructions>"
            ),
        }));
    }
    blocks.push(json!({ "type": "text", "text": text }));
    let mut media_base64_bytes: usize = 0;
    let mut audio_base64_bytes: usize = 0;
    for attachment in attachments {
        let path = attachment.path.to_string_lossy().to_string();
        let reference = json!({
            "type": "text",
            "text": format!(
                "Attached local file: {path} ({}; {})",
                attachment.name, attachment.mime
            ),
        });
        let is_image = inline_image_mime(&attachment.mime);
        let is_audio = attachment.mime.starts_with("audio/");
        if !is_image && !is_audio {
            blocks.push(reference);
            continue;
        }
        let base64_len = (attachment.size as usize).div_ceil(3) * 4;
        let over_cap = media_base64_bytes.saturating_add(base64_len)
            > MAX_PROMPT_MEDIA_BASE64_BYTES
            || (is_audio
                && audio_base64_bytes.saturating_add(base64_len) > MAX_PROMPT_AUDIO_BASE64_BYTES);
        if over_cap {
            blocks.push(reference);
            continue;
        }
        match std::fs::read(&attachment.path) {
            Ok(bytes) if bytes.len() as u64 == attachment.size => {
                let data = base64_encode(&bytes);
                media_base64_bytes += data.len();
                if is_audio {
                    audio_base64_bytes += data.len();
                    blocks.push(json!({
                        "type": "audio",
                        "data": data,
                        "mimeType": attachment.mime,
                    }));
                } else {
                    blocks.push(json!({
                        "type": "image",
                        "data": data,
                        "mimeType": attachment.mime,
                        "uri": path,
                    }));
                }
            }
            _ => blocks.push(reference),
        }
    }
    Value::Array(blocks)
}

/// Map one ACP `session/update` payload to the turn-activity event
/// the app renders, stamped with the owning agent/thread/turn so
/// concurrent turns never leak into each other. Tool calls, tool
/// updates and plans are surfaced; message/thought chunks are the
/// delta path's business and return `None` here. Content is bounded
/// and reduced to titles/status — raw tool input/output (which can
/// embed file contents and paths) is never forwarded.
pub fn turn_activity_event(
    agent_id: &str,
    thread_id: &str,
    turn_id: &str,
    update: &Value,
) -> Option<Value> {
    let kind = update.get("sessionUpdate").and_then(Value::as_str)?;
    let base = |activity: Value| {
        json!({
            "type": "turn-activity",
            "botId": agent_id,
            "threadId": thread_id,
            "turnId": turn_id,
            "activity": activity,
        })
    };
    match kind {
        "tool_call" | "tool_call_update" => {
            let title = update
                .get("title")
                .and_then(Value::as_str)
                .map(|title| truncate_chars(title, 256))
                .unwrap_or_default();
            let status = update
                .get("status")
                .and_then(Value::as_str)
                .filter(|status| {
                    matches!(*status, "pending" | "in_progress" | "completed" | "failed")
                })
                .unwrap_or("in_progress");
            Some(base(json!({
                "kind": if kind == "tool_call" { "tool-call" } else { "tool-call-update" },
                "toolCallId": update.get("toolCallId").and_then(Value::as_str).unwrap_or(""),
                "title": title,
                "status": status,
            })))
        }
        "plan" => {
            let entries: Vec<Value> = update
                .get("entries")
                .and_then(Value::as_array)
                .map(|entries| {
                    entries
                        .iter()
                        .take(64)
                        .map(|entry| {
                            json!({
                                "content": entry
                                    .get("content")
                                    .and_then(Value::as_str)
                                    .map(|text| truncate_chars(text, 512))
                                    .unwrap_or_default(),
                                "status": entry
                                    .get("status")
                                    .and_then(Value::as_str)
                                    .filter(|status| {
                                        matches!(
                                            *status,
                                            "pending" | "in_progress" | "completed"
                                        )
                                    })
                                    .unwrap_or("pending"),
                            })
                        })
                        .collect()
                })
                .unwrap_or_default();
            Some(base(json!({ "kind": "plan", "entries": entries })))
        }
        _ => None,
    }
}

/// The prompt a retry re-runs: the last **user** message of the
/// snapshot, verbatim. Assistant/agent messages are never eligible —
/// re-sending the agent's own reply as a prompt (the old dispatcher
/// behaviour) corrupts the conversation. `None` when the thread has
/// no user message to retry.
pub fn retry_prompt_text(snapshot: &Value) -> Option<String> {
    snapshot
        .get("messages")
        .and_then(Value::as_array)?
        .iter()
        .rev()
        .find(|message| message.get("author").and_then(Value::as_str) == Some("user"))
        .and_then(|message| message.get("text"))
        .and_then(Value::as_str)
        .filter(|text| !text.trim().is_empty())
        .map(str::to_string)
}

/// Interrupt only the named agent/thread scope (the dispatcher's
/// `interrupt` route): resolves the agent's current thread when none
/// is given and cancels that session scope, never another agent's
/// turn. Returns whether a live scope was cancelled.
pub async fn interrupt_agent_turn(
    ctx: &Ctx,
    agent_id: &str,
    thread_id: Option<&str>,
) -> Result<bool, RpcError> {
    let thread_id = match thread_id.filter(|thread| !thread.is_empty()) {
        Some(thread) => thread.to_string(),
        None => resolve_thread(ctx, agent_id)
            .await?
            .filter(|thread| !thread.is_empty())
            .unwrap_or_else(|| agent_id.to_string()),
    };
    Ok(ctx.acp.cancel_scope(agent_id, Some(&thread_id)).await)
}

/// Reset only the named agent/thread session scope (new chat /
/// context clear): other agents and threads keep their sessions.
pub async fn reset_agent_scope(
    ctx: &Ctx,
    agent_id: &str,
    thread_id: Option<&str>,
) -> Result<(), RpcError> {
    let thread_id = match thread_id.filter(|thread| !thread.is_empty()) {
        Some(thread) => thread.to_string(),
        None => resolve_thread(ctx, agent_id)
            .await?
            .filter(|thread| !thread.is_empty())
            .unwrap_or_else(|| agent_id.to_string()),
    };
    ctx.acp.reset_scope(agent_id, Some(&thread_id)).await;
    Ok(())
}

/// Owns one turn's registered ACP turn context: dropping it (normal
/// end, error return, abort of the `send_chat` future, panic unwind)
/// clears exactly this turn's context, so an aborted turn's
/// attribution can never leak into the next turn on the scope.
struct TurnContextGuard {
    acp: Arc<crate::acp::Acp>,
    agent_id: String,
    thread_id: String,
    turn_id: String,
}

impl Drop for TurnContextGuard {
    fn drop(&mut self) {
        self.acp
            .clear_turn_context_scoped(&self.agent_id, &self.thread_id, &self.turn_id);
    }
}

/// Owns the delta-forwarder task: dropping it without awaiting aborts
/// the forwarder, so aborting `send_chat` cannot leave a detached task
/// emitting this turn's deltas into a later turn's stream. The normal
/// paths `take` the handle and await it (draining buffered deltas).
struct DeltaTaskGuard(Option<tokio::task::JoinHandle<u64>>);

impl DeltaTaskGuard {
    fn take(&mut self) -> Option<tokio::task::JoinHandle<u64>> {
        self.0.take()
    }
}

impl Drop for DeltaTaskGuard {
    fn drop(&mut self) {
        if let Some(task) = self.0.take() {
            task.abort();
        }
    }
}

pub async fn send_chat(
    ctx: &Ctx,
    request_id: &str,
    agent_id: &str,
    body: &Value,
    quiet: bool,
) -> Result<SentChat, RpcError> {
    send_chat_marking_turn_acquired(ctx, request_id, agent_id, body, quiet, None).await
}

/// [`send_chat`] plus a flag set the moment this turn acquires its
/// gates (thread lane + agent slot + host slot) and is about to enter
/// the prompt. The queue worker's deadline handler reads it to tell
/// "still queued" (cancelling would sabotage another turn) from "this
/// turn owns its session scope". With scoped sessions the deadline
/// handler must cancel only this scope (`interrupt_agent_turn`), and
/// a queued turn must never be killed by a deadline at all: the Bun
/// host has no hard turn ceiling (see [`explicit_turn_timeout`]).
pub async fn send_chat_marking_turn_acquired(
    ctx: &Ctx,
    _request_id: &str,
    agent_id: &str,
    body: &Value,
    quiet: bool,
    turn_acquired: Option<Arc<AtomicBool>>,
) -> Result<SentChat, RpcError> {
    let text_raw = body
        .get("text")
        .or_else(|| body.get("message"))
        .or_else(|| body.get("content"))
        .and_then(Value::as_str)
        .unwrap_or("");
    let text = text_raw.trim().to_string();
    if text.is_empty() {
        return Err(RpcError::new("invalid_request", "text is required", 400));
    }
    if text.chars().count() > MAX_TEXT_CHARS {
        return Err(RpcError::new("invalid_request", "text is too long", 400));
    }
    // Attachments are validated (count, duplicates, sizes, types)
    // before anything is persisted or prompted.
    // Attachment validation stats/reads draft files: blocking thread,
    // not the async runtime.
    let attachments = {
        let ctx = ctx.clone();
        let body = body.clone();
        tokio::task::spawn_blocking(move || validate_attachments(&ctx, &body))
            .await
            .map_err(|_| RpcError::host_error("attachment validation failed"))??
    };
    let attachment_rows: Vec<AttachmentRow> = attachments
        .iter()
        .map(|attachment| AttachmentRow {
            summary: attachment.row.summary.clone(),
            path: attachment.row.path.clone(),
            sha256: attachment.row.sha256.clone(),
        })
        .collect();
    let timeout = explicit_turn_timeout(body);

    // Resolve the agent/thread when the DB is readable. An unreadable DB
    // must not block chat (the local /v1/chat works without one), so only a
    // positively-known agent id is enforced.
    let mut resolved_agent = agent_id.to_string();
    let mut thread_id: Option<String> = None;
    let mut bot: Option<Value> = None;
    match load_agents(ctx).await {
        Ok(rows) => {
            if !agent_id.is_empty() {
                match rows.iter().find(|row| row.id == agent_id) {
                    Some(row) => {
                        thread_id = row.thread_id.clone();
                        bot = Some(row.bot.clone());
                    }
                    None => {
                        return Err(RpcError::new("agent_not_found", "agent not found", 404));
                    }
                }
            } else if let Some(first) = rows.first() {
                resolved_agent = first.id.clone();
                thread_id = first.thread_id.clone();
                bot = Some(first.bot.clone());
            }
        }
        Err(_) => {
            eprintln!("rpc: agents db unavailable; continuing chat without lookup");
        }
    }
    if resolved_agent.is_empty() {
        resolved_agent = "unknown-agent".to_string();
    }
    let thread_id = thread_id
        .filter(|value| !value.is_empty())
        .unwrap_or_else(|| resolved_agent.clone());

    // The agent's own context: real workspace as cwd, developer
    // instructions, model/limits/backup from its stores, and the
    // fingerprint that keys its ACP session scope.
    let context = assemble_agent_context(ctx, &resolved_agent, bot.as_ref()).await?;
    if !context.unattributed.is_empty() {
        eprintln!(
            "rpc: agent context preferences without a consumer: {}",
            context.unattributed.join(",")
        );
    }
    let cwd = context.cwd.to_string_lossy().to_string();
    let scope = crate::acp::SessionScope {
        agent_id: resolved_agent.clone(),
        thread_id: thread_id.clone(),
        cwd: cwd.clone(),
        context_fingerprint: context.fingerprint.clone(),
    };

    // Ids mirror the Bun projection rows: the turn uuid names the turn
    // and the assistant answer (`<turn>:assistant`); a queued delivery
    // keeps the message/delivery ids reserved by the 202 receipt, so the
    // row the app reloads is exactly the message it already drew.
    let turn_id = new_uuid();
    let user_message_id = body
        .get("__openbotQueueMessageId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .unwrap_or_else(|| turn_id.clone());
    let assistant_message_id = format!("{turn_id}:assistant");
    let delivery_id = body
        .get("__openbotQueueDeliveryId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .unwrap_or_else(new_uuid);
    // Temporary diagnosis: does the replayed queued body carry the ids
    // the 202 receipt reserved?
    eprintln!(
        "rpc: turn ids queue_message={:?} queue_delivery={:?}",
        body.get("__openbotQueueMessageId").and_then(Value::as_str),
        body.get("__openbotQueueDeliveryId").and_then(Value::as_str)
    );
    let reply_to: Option<String> = body
        .get("replyToMessageId")
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string);
    let user_created_at = now_rfc3339_millis();

    // Bun-faithful concurrency: same thread serialises, other threads
    // and agents run in parallel up to the per-agent and host limits.
    // No global turn mutex.
    let _gates = acquire_turn_gates(
        &resolved_agent,
        &thread_id,
        context.task_limit,
        host_turn_limit_async(ctx).await,
    )
    .await;
    if let Some(flag) = &turn_acquired {
        flag.store(true, Ordering::SeqCst);
    }

    // A pending compaction handoff prefixes this turn (the Bun
    // `inputForThread` shape: packet + current-message separator +
    // text) — but only a turn on the thread the packet was rendered
    // from. Peeked under the thread lane so a concurrent compact of
    // this thread either finished before this turn or refuses as busy.
    // The packet is consumed below only when the prompt ends in a
    // successful, non-empty reply; a failure, a cancelled/refused turn
    // or an empty reply keeps it for the retry.
    let pending_handoff = {
        let ctx = ctx.clone();
        let agent = resolved_agent.clone();
        let thread = thread_id.clone();
        tokio::task::spawn_blocking(move || peek_pending_handoff(&ctx, &agent, &thread))
            .await
            .unwrap_or(None)
    };
    let prompt_text = match &pending_handoff {
        Some(handoff) => format!("{handoff}{CURRENT_MESSAGE_SEPARATOR}{text}"),
        None => text.clone(),
    };

    // Developer instructions ride the first prompt of a fresh session
    // scope (new thread, or fingerprint changed => new session), like
    // the Bun re-sending them when they change.
    let session_live = ctx.acp.active_scopes().iter().any(|active| {
        active.agent_id == scope.agent_id
            && active.thread_id == scope.thread_id
            && active.context_fingerprint == scope.context_fingerprint
    });
    // Building blocks reads inline media (up to the 24 MiB base64 cap)
    // and encodes it: blocking thread, not the async runtime.
    let prompt_blocks = {
        let instructions = if session_live {
            None
        } else {
            Some(context.developer_instructions.clone())
        };
        let prompt_text = prompt_text.clone();
        tokio::task::spawn_blocking(move || {
            build_prompt_blocks(instructions.as_deref(), &prompt_text, &attachments)
        })
        .await
        .map_err(|_| RpcError::host_error("prompt build failed"))?
    };

    // The agent's own model/effort win over whatever the session had.
    // Best-effort: a switch failure must not block the turn.
    if let Some(model) = &context.model {
        match ctx.acp.set_model_scoped(&scope, model).await {
            Ok(_) => eprintln!("rpc: agent model applied len={}", model.len()),
            Err(_) => eprintln!("rpc: agent model switch failed"),
        }
    }
    if let Some(effort) = &context.reasoning_effort {
        let _ = ctx
            .acp
            .set_config_option_scoped(&scope, "thought_level", &json!(effort))
            .await;
    }

    // Persist the user message BEFORE the prompt (single BEGIN IMMEDIATE
    // transaction over the projection tables; see persist_turn_user). Any
    // failure is logged generically and never blocks the turn.
    let prep = prepare_persist(ctx, &thread_id).await;
    if prep.thread_exists {
        let user_seq = persist_turn_user(
            ctx,
            &thread_id,
            &turn_id,
            &user_message_id,
            &delivery_id,
            &text,
            &user_created_at,
            reply_to.as_deref(),
            prep.sender_member.as_ref(),
            &attachment_rows,
        )
        .await;
        // Tell every open conversation that the user row is now part of
        // the thread, so the message appears above the streaming answer
        // instead of waiting for the turn to finish.
        if let (Some(seq), Some(events)) = (user_seq, ctx.events.as_ref()) {
            let _ = emit_event(
                events,
                json!({
                    "type": "conversation-invalidated",
                    "botId": resolved_agent,
                    "revision": seq,
                }),
            )
            .await;
        }
    }

    // Live streaming: turn-started, an activity status, and one delta
    // per agent chunk, all stamped with this turn's ids. The chunk
    // sink is registered for this turn's scope only, so concurrent
    // turns in other scopes stream through their own sinks and chunks
    // never leak between turns. Dropping the guard clears only this
    // turn's sink (generation-checked in the ACP pool).
    let base_seq = prep.base_seq;
    // Attribute this turn's permission requests to the real turn id,
    // cleared by the guard on every exit including abort.
    ctx.acp.set_turn_context_scoped(crate::acp::TurnContext {
        agent_id: resolved_agent.clone(),
        thread_id: thread_id.clone(),
        turn_id: turn_id.clone(),
        cwd: cwd.clone(),
    });
    let _turn_context_guard = TurnContextGuard {
        acp: Arc::clone(&ctx.acp),
        agent_id: resolved_agent.clone(),
        thread_id: thread_id.clone(),
        turn_id: turn_id.clone(),
    };
    let mut chunk_sink_guard = None;
    let mut delta_task = DeltaTaskGuard(if quiet {
        None
    } else if let Some(events) = ctx.events.clone() {
        let _ = emit_event(
            &events,
            json!({
                "type": "turn-started",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
            }),
        )
        .await;
        let _ = emit_event(
            &events,
            json!({
                "type": "turn-activity",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
                "activity": { "kind": "status", "status": "running" },
            }),
        )
        .await;
        {
            let (chunk_tx, mut chunk_rx) =
                tokio::sync::mpsc::channel::<String>(crate::acp::CHUNK_SINK_CAPACITY);
            chunk_sink_guard = Some(ctx.acp.install_chunk_sink_scoped(&scope, chunk_tx));
            let agent = resolved_agent.clone();
            let thread = thread_id.clone();
            let turn = turn_id.clone();
            let message = assistant_message_id.clone();
            let created = user_created_at.clone();
            Some(tokio::spawn(async move {
                let mut count: u64 = 0;
                while let Some(chunk) = chunk_rx.recv().await {
                    if chunk.is_empty() {
                        continue;
                    }
                    count += 1;
                    let payload = json!({
                        "type": "conversation-delta",
                        "botId": agent,
                        "threadId": thread,
                        "turnId": turn,
                        "messageId": message,
                        "delta": chunk,
                        "createdAt": created,
                        "revision": base_seq.saturating_add(2).saturating_add(count),
                    });
                    if !emit_event(&events, payload).await {
                        break;
                    }
                }
                count
            }))
        }
    } else {
        None
    });

    // One prompt on this turn's scope. On a provider usage-limit
    // failure with automatic backup models configured, fail over in
    // stored order, re-sending the original prompt blocks verbatim —
    // never the agent's partial reply. Any other failure ends the turn.
    let mut prompt_result = ctx
        .acp
        .prompt_scoped(&scope, prompt_blocks.clone(), timeout)
        .await;
    if let Err(error) = &prompt_result {
        if is_usage_limit_failure(&error.to_string()) {
            for choice in &context.backup_models {
                let (Some(provider), Some(model)) = (
                    choice.get("provider").and_then(Value::as_str),
                    choice.get("model").and_then(Value::as_str),
                ) else {
                    continue;
                };
                let backup_model = format!("{provider}/{model}");
                eprintln!("rpc: usage limit; failing over to backup model");
                if ctx
                    .acp
                    .set_model_scoped(&scope, &backup_model)
                    .await
                    .is_err()
                {
                    continue;
                }
                if let Some(effort) = choice.get("reasoningEffort").and_then(Value::as_str) {
                    let _ = ctx
                        .acp
                        .set_config_option_scoped(&scope, "thought_level", &json!(effort))
                        .await;
                }
                prompt_result = ctx
                    .acp
                    .prompt_scoped(&scope, prompt_blocks.clone(), timeout)
                    .await;
                match &prompt_result {
                    Ok(_) => break,
                    Err(error) if is_usage_limit_failure(&error.to_string()) => continue,
                    Err(_) => break,
                }
            }
        }
    }

    let (reply, stop_reason) = match prompt_result {
        Ok(pair) => pair,
        Err(_) => {
            // Deliberately generic: agent errors can embed paths/prompts.
            eprintln!("rpc: op=chat.send result=error");
            // Dropping the guard clears only this turn's sink, and
            // held permission requests are released for this scope
            // only; concurrent turns keep theirs.
            drop(chunk_sink_guard.take());
            ctx.acp
                .cancel_pending_scope(&scope.agent_id, Some(&scope.thread_id))
                .await;
            if let Some(task) = delta_task.take() {
                let _ = task.await;
            }
            if let Some(events) = ctx.events.as_ref() {
                if quiet {
                    // No retry card for a quiet run: only the quiet
                    // completion, so the app knows the turn ended.
                    let _ = emit_event(
                        events,
                        quiet_turn_completed(&resolved_agent, &thread_id, &turn_id, "failed"),
                    )
                    .await;
                } else {
                    // The app turns this into the "try again" card on the message,
                    // with `retry-turn` behind it.
                    let _ = emit_event(
                        events,
                        json!({
                            "type": "error",
                            "botId": resolved_agent,
                            "code": "turn_failed",
                            "message": "O agente não conseguiu concluir este turno.",
                            "retry": {
                                "turnId": turn_id,
                                "attempts": 1,
                                "models": [],
                            },
                        }),
                    )
                    .await;
                    let _ = emit_event(
                        events,
                        json!({
                            "type": "turn-completed",
                            "botId": resolved_agent,
                            "threadId": thread_id,
                            "turnId": turn_id,
                            "status": "failed",
                        }),
                    )
                    .await;
                }
            }
            return Err(RpcError::host_error("agent prompt failed"));
        }
    };

    // The packet this turn carried is spent only when the turn
    // actually landed: a successful stop reason and a non-empty
    // reply. An `Ok` prompt that was cancelled, refused or answered
    // empty keeps the packet, so the retry still carries the history.
    if let Some(handoff) = &pending_handoff {
        if handoff_consumable(&stop_reason, &reply) {
            let ctx = ctx.clone();
            let agent = resolved_agent.clone();
            let handoff = handoff.clone();
            let _ = tokio::task::spawn_blocking(move || {
                consume_pending_handoff(&ctx, &agent, &handoff)
            })
            .await;
        }
    }
    drop(chunk_sink_guard.take());
    let streamed = match delta_task.take() {
        Some(task) => task.await.unwrap_or(0),
        None => 0,
    };
    let streamed_revision = if streamed > 0 {
        base_seq.saturating_add(2).saturating_add(streamed)
    } else {
        0
    };

    // Persist the assistant answer AFTER the turn, in its own transaction,
    // bumping the thread revision (`projection_threads.last_event_sequence`)
    // so snapshot/page revisions and the delta revision stay coherent. The
    // row's sequence must land above every streamed delta revision.
    let assistant_created_at = now_rfc3339_millis();
    let persisted_seq: Option<u64> = if prep.thread_exists && !reply.is_empty() {
        persist_turn_assistant(
            ctx,
            &thread_id,
            &turn_id,
            &assistant_message_id,
            &user_message_id,
            &reply,
            &assistant_created_at,
            &user_created_at,
            streamed_revision,
        )
        .await
    } else {
        None
    };

    // Events frames (wire `botId` keys). The delta `revision` is the
    // persisted thread sequence when available, else the pre-turn thread
    // sequence + 2 (user+assistant slots), so it stays ahead of the
    // snapshot revision the client loaded before sending.
    let mut event_frames = Vec::new();
    let push_event = |payload: Value, frames: &mut Vec<(String, String)>| {
        // Size-check the payload BEFORE allocating a sequence: the client
        // treats any sequence gap as a fatal stream error, so a dropped
        // oversized frame must not burn a sequence number.
        let payload_len = serde_json::to_string(&payload)
            .map(|t| t.len())
            .unwrap_or(usize::MAX);
        if payload_len.saturating_add(256) > MAX_JSON_FRAME_BYTES {
            eprintln!("rpc: op=event result=dropped_too_large");
            return;
        }
        deliver_chat_event(ctx, payload, frames);
    };
    if !quiet && streamed == 0 && !reply.is_empty() {
        let revision = persisted_seq.unwrap_or_else(|| prep.base_seq.saturating_add(2));
        let _event_seq_guard = event_send_lock().lock().await;
        push_event(
            json!({
                "type": "conversation-delta",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
                "messageId": assistant_message_id,
                "delta": reply,
                "createdAt": assistant_created_at,
                "revision": revision,
            }),
            &mut event_frames,
        );
    }
    let completed_status = if stop_reason == "cancelled" {
        "interrupted"
    } else if reply.is_empty() && stop_reason != "end_turn" {
        "failed"
    } else {
        "completed"
    };
    if quiet {
        // The only event a quiet run emits: the app reads it as a
        // `turn-completed` with `quiet: true`. No delta carries the
        // answer text, and no invalidation nudges a re-fetch.
        if let Some(events) = ctx.events.as_ref() {
            let _ = emit_event(
                events,
                quiet_turn_completed(&resolved_agent, &thread_id, &turn_id, completed_status),
            )
            .await;
        }
    } else {
        // A task, a quiet routine or a partial cancellation must never
        // replace the main conversation's sidebar preview. Check ownership
        // again at write time in case the user started a new conversation.
        let roster = if persisted_seq.is_some() && completed_status == "completed" {
            let sql = preview_update(&resolved_agent, &thread_id, &reply, &assistant_created_at);
            match sqlite_exec_with_tail(ctx, &sql, "SELECT changes();").await {
                Ok(Some(n)) if n.as_i64() == Some(1) && ctx.events.is_some() => load_agents(ctx)
                    .await
                    .ok()
                    .map(|rows| rows.into_iter().map(|row| row.bot).collect::<Vec<_>>()),
                Err(_) => {
                    eprintln!("rpc: sidebar preview update failed");
                    None
                }
                _ => None,
            }
        } else {
            None
        };
        // Allocate and broadcast the completion batch under the same
        // lock as streamed deltas, with no intervening producer.
        let _event_seq_guard = event_send_lock().lock().await;
        push_event(
            json!({
                "type": "turn-activity",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
                "activity": { "kind": "status", "status": completed_status },
            }),
            &mut event_frames,
        );
        // Let the app reconcile the persisted revision before it closes
        // the live turn, rather than reloading a just-completed chat.
        if let Some(seq) = persisted_seq {
            push_event(
                json!({
                    "type": "conversation-invalidated",
                    "botId": resolved_agent,
                    "revision": seq,
                }),
                &mut event_frames,
            );
        }
        if let Some(agents) = roster {
            push_event(
                json!({"type": "agents-changed", "agents": agents}),
                &mut event_frames,
            );
        }
        push_event(
            json!({
                "type": "turn-completed",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
                "status": completed_status,
            }),
            &mut event_frames,
        );
    }

    Ok(SentChat {
        message_id: user_message_id,
        turn_id,
        delivery_id,
        agent_id: resolved_agent,
        event_frames,
    })
}

fn preview_update(agent: &str, thread: &str, reply: &str, created: &str) -> String {
    format!(
        "UPDATE projection_agents SET agent_json = json_set(agent_json, \
         '$.preview', {preview}, '$.updatedAt', {created}), updated_at = {created} \
         WHERE agent_id = {agent} AND thread_id = {thread} AND json_valid(agent_json);",
        preview = sql_lit(&truncate_utf16(reply, 180)),
        created = sql_lit(created),
        agent = sql_lit(agent),
        thread = sql_lit(thread),
    )
}

pub fn db_path(user_data: &Path) -> PathBuf {
    if user_data.is_file() {
        return user_data.to_path_buf();
    }
    let direct = user_data.join("openbot.db");
    if direct.is_file() {
        return direct;
    }
    let nested = user_data.join(".config/OpenBot/openbot.db");
    if nested.is_file() {
        return nested;
    }
    direct
}

pub const SQLITE_READ_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(5);

pub const SQLITE_WRITE_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(10);

pub static DB_CONNECTIONS: std::sync::OnceLock<
    std::sync::Mutex<std::collections::HashMap<PathBuf, CachedDb>>,
> = std::sync::OnceLock::new();

pub struct CachedDb {
    conn: Arc<std::sync::Mutex<rusqlite::Connection>>,
    dev: u64,
    ino: u64,
}

/// Opaque failure of the persistent-SQLite helpers below. Every failure
/// here is deliberately untyped: callers only log generically or report
/// "database unavailable". A named type (rather than `()`) keeps clippy's
/// `result_unit_err` quiet.
#[derive(Debug)]
pub struct SqliteError;

pub fn db_connection(
    db: &Path,
    readonly: bool,
) -> Result<Arc<std::sync::Mutex<rusqlite::Connection>>, SqliteError> {
    use std::os::unix::fs::MetadataExt;
    if readonly && !db.is_file() {
        return Err(SqliteError);
    }
    let cache =
        DB_CONNECTIONS.get_or_init(|| std::sync::Mutex::new(std::collections::HashMap::new()));
    // Recover from poisoning instead of failing forever: the cache is
    // just a map of `Arc`s, so a panic while holding it cannot leave a
    // half-built entry behind — at worst the entry is missing and the
    // connection is reopened below. (Same reasoning as
    // `lock_db_connection` for the connection itself.)
    let mut guard = cache
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    if let Some(cached) = guard.get(db) {
        if let Ok(meta) = std::fs::metadata(db) {
            if cached.dev == meta.dev() && cached.ino == meta.ino() {
                return Ok(Arc::clone(&cached.conn));
            }
        }
    }
    let conn = rusqlite::Connection::open(db).map_err(|_| SqliteError)?;
    // The 5 s busy timeout the per-query CLI process used to get via
    // `-cmd ".timeout 5000"` (device-bugs-2026-12-08): set on the
    // persistent connection instead, so a contended write waits the lock
    // out instead of failing on the spot.
    conn.busy_timeout(std::time::Duration::from_millis(5000))
        .map_err(|_| SqliteError)?;
    let (dev, ino) = std::fs::metadata(db)
        .map(|meta| (meta.dev(), meta.ino()))
        .unwrap_or((0, 0));
    let conn = Arc::new(std::sync::Mutex::new(conn));
    guard.insert(
        db.to_path_buf(),
        CachedDb {
            conn: Arc::clone(&conn),
            dev,
            ino,
        },
    );
    Ok(conn)
}

pub fn rusqlite_value_to_json(value: rusqlite::types::Value) -> Value {
    match value {
        rusqlite::types::Value::Null => Value::Null,
        rusqlite::types::Value::Integer(i) => Value::from(i),
        rusqlite::types::Value::Real(f) => serde_json::Number::from_f64(f)
            .map(Value::Number)
            .unwrap_or(Value::Null),
        rusqlite::types::Value::Text(s) => Value::String(s),
        rusqlite::types::Value::Blob(bytes) => {
            Value::String(String::from_utf8_lossy(&bytes).into_owned())
        }
    }
}

/// Bounded wait on the cached connection's lock: a turn write can hold
/// it for the length of one transaction, and callers wait at most
/// `timeout` for it. The wait itself is the bound — no outer timeout
/// abandons the blocking task, so a caller always learns the true
/// outcome of its query.
///
/// A poisoned lock is recovered, not treated as fatal: the cache hands
/// out the same `Arc` for the process lifetime, so failing on poison
/// would kill the database until restart over one panicked caller.
/// Recovery is safe here because the guarded value is a SQLite
/// connection, which survives a caller panic intact — statements are
/// finalized as they drop during unwinding, and no Rust-side invariant
/// spans the lock. The one piece of state our callers can leak is an
/// open transaction, so recovery rolls it back before handing the
/// guard out; if that rollback fails, the caller gets an error instead
/// of a connection still inside someone else's transaction. (Std never
/// clears the poison flag, so every later lock takes this same path
/// and re-checks — cheap, and it keeps the guarantee.)
fn lock_db_connection(
    conn: &Arc<std::sync::Mutex<rusqlite::Connection>>,
    timeout: std::time::Duration,
) -> Result<std::sync::MutexGuard<'_, rusqlite::Connection>, SqliteError> {
    let start = std::time::Instant::now();
    loop {
        match conn.try_lock() {
            Ok(guard) => return Ok(guard),
            Err(std::sync::TryLockError::Poisoned(poisoned)) => {
                let guard = poisoned.into_inner();
                if !guard.is_autocommit() {
                    let _ = guard.execute_batch("ROLLBACK;");
                    if !guard.is_autocommit() {
                        eprintln!("rpc: sqlite rollback after poisoned lock failed");
                        return Err(SqliteError);
                    }
                }
                return Ok(guard);
            }
            Err(std::sync::TryLockError::WouldBlock) => {
                if start.elapsed() >= timeout {
                    eprintln!("rpc: sqlite lock timeout");
                    return Err(SqliteError);
                }
                std::thread::sleep(std::time::Duration::from_millis(5));
            }
        }
    }
}

// Query execution itself is deliberately unbounded (decision R3-D2,
// parity with the Bun host, which has no query timeout and never
// abandons a query — the caller waits). The only limits are the lock
// wait above (5 s read / 10 s write) and the connection's 5 s
// `busy_timeout`, which bounds waiting on *another* connection's lock,
// not running the statement. Trade-off, accepted: a stuck query holds
// the connection mutex for as long as it runs, so later callers fail
// on the lock wait until it finishes. Do not "fix" this with an outer
// timeout or a progress handler — abandoning the blocking task would
// keep the mutex held anyway and could commit a write the caller was
// told had failed.

/// One read-only query against the persistent connection for `db`, with
/// rows decoded straight into JSON values (no process spawn, no
/// serialize/parse round-trip through a text form). Single statement;
/// `rusqlite::Connection::prepare` only runs the first one.
pub fn sqlite_query_rows_sync(
    db: &Path,
    query: &str,
    timeout: std::time::Duration,
) -> Result<Vec<Value>, SqliteError> {
    let conn = db_connection(db, true)?;
    let guard = lock_db_connection(&conn, timeout)?;
    let mut stmt = guard.prepare(query).map_err(|_| SqliteError)?;
    let columns: Vec<String> = stmt
        .column_names()
        .iter()
        .map(|name| name.to_string())
        .collect();
    let mut rows = stmt.query([]).map_err(|_| SqliteError)?;
    let mut out: Vec<Value> = Vec::new();
    while let Some(row) = rows.next().map_err(|_| SqliteError)? {
        let mut obj = serde_json::Map::new();
        for (i, name) in columns.iter().enumerate() {
            let cell: rusqlite::types::Value = row.get(i).map_err(|_| SqliteError)?;
            obj.insert(name.clone(), rusqlite_value_to_json(cell));
        }
        out.push(Value::Object(obj));
    }
    Ok(out)
}

/// One write script against the persistent connection for `db`. A failed
/// script must not leave the connection inside an open transaction (the
/// old per-query CLI process exited and rolled back); reset it before the
/// next caller. A script that opens a transaction without closing it is
/// a caller error: the transaction is rolled back and reported as one.
pub fn sqlite_exec_script_sync(
    db: &Path,
    script: &str,
    timeout: std::time::Duration,
) -> Result<(), SqliteError> {
    let conn = db_connection(db, false)?;
    let guard = lock_db_connection(&conn, timeout)?;
    if guard.execute_batch(script).is_err() {
        let _ = guard.execute_batch("ROLLBACK;");
        return Err(SqliteError);
    }
    // A script that BEGINs without COMMIT leaves the shared connection
    // inside an open transaction the next writer would run in, so treat
    // it as a caller error: roll back and report it.
    if !guard.is_autocommit() {
        let _ = guard.execute_batch("ROLLBACK;");
        return Err(SqliteError);
    }
    Ok(())
}

/// A write script plus a trailing read on the same locked connection,
/// for the call sites that used to read the trailing `SELECT` off the
/// CLI's stdout (`SELECT changes()` / the inserted row's sequence).
/// `changes()` survives `COMMIT` (it only resets on the next modifying
/// statement), and holding the lock across both steps keeps another
/// writer from moving it in between. Returns the first cell of the
/// tail query's first row, or `None` when it returns no rows. A failure
/// in either step — or a success that leaves a transaction open — rolls
/// the transaction back, so the shared connection never stays inside
/// one. A script that BEGINs without COMMIT is a caller error.
pub fn sqlite_exec_script_with_tail_sync(
    db: &Path,
    script: &str,
    tail_query: &str,
    timeout: std::time::Duration,
) -> Result<Option<Value>, SqliteError> {
    let conn = db_connection(db, false)?;
    let guard = lock_db_connection(&conn, timeout)?;
    // Single exit point: when a script-opened transaction is still
    // active — whether the script or the tail failed, or both succeeded
    // and the script just never COMMITted — roll it back and report an
    // error, so a caller that BEGINs without COMMIT never leaves the
    // shared persistent connection inside an open transaction.
    let outcome = run_script_with_tail(&guard, script, tail_query);
    if !guard.is_autocommit() {
        let _ = guard.execute_batch("ROLLBACK;");
        return Err(SqliteError);
    }
    outcome
}

/// Script plus tail read; factored out so the caller above owns the
/// single rollback-on-error exit point.
fn run_script_with_tail(
    guard: &rusqlite::Connection,
    script: &str,
    tail_query: &str,
) -> Result<Option<Value>, SqliteError> {
    if guard.execute_batch(script).is_err() {
        return Err(SqliteError);
    }
    let mut stmt = guard.prepare(tail_query).map_err(|_| SqliteError)?;
    let mut rows = stmt.query([]).map_err(|_| SqliteError)?;
    match rows.next().map_err(|_| SqliteError)? {
        Some(row) => {
            let cell: rusqlite::types::Value = row.get(0).map_err(|_| SqliteError)?;
            Ok(Some(rusqlite_value_to_json(cell)))
        }
        None => Ok(None),
    }
}

pub async fn sqlite_json_rows(ctx: &Ctx, query: &str) -> Result<Vec<Value>, RpcError> {
    let db = db_path(&ctx.user_data);
    let owned_query = query.to_string();
    // No outer timeout: the blocking task always runs to completion,
    // so a slow query reports its true result instead of abandoning a
    // write that later commits unseen (see the unbounded-execution
    // note on `sqlite_query_rows_sync`).
    let joined = tokio::task::spawn_blocking(move || {
        sqlite_query_rows_sync(&db, &owned_query, SQLITE_READ_TIMEOUT)
    })
    .await;
    match joined {
        Ok(Ok(rows)) => Ok(rows),
        Ok(Err(SqliteError)) => {
            eprintln!("rpc: sqlite query failed");
            Err(RpcError::host_error("database unavailable"))
        }
        Err(_) => {
            eprintln!("rpc: sqlite task failed");
            Err(RpcError::host_error("database unavailable"))
        }
    }
}

pub fn sql_lit(value: &str) -> String {
    format!("'{}'", value.replace('\'', "''"))
}

pub async fn sqlite_exec(ctx: &Ctx, script: &str) -> Result<(), SqliteError> {
    let db = db_path(&ctx.user_data);
    let owned = script.to_string();
    // No outer timeout (see `sqlite_json_rows`): the task always runs
    // to completion, so the caller learns the write's true outcome.
    let joined = tokio::task::spawn_blocking(move || {
        sqlite_exec_script_sync(&db, &owned, SQLITE_WRITE_TIMEOUT)
    })
    .await;
    // `joined` nests two levels: the blocking task's `JoinError`, then
    // the helper's `Result<(), SqliteError>`.
    match joined {
        Ok(result) => result,
        _ => Err(SqliteError),
    }
}

/// Runs a write script and then `tail_query` on the same locked
/// connection (see `sqlite_exec_script_with_tail_sync`). The tail query
/// replaces the trailing `SELECT` the old CLI-based path printed to
/// stdout; scripts passed to `sqlite_exec` produce no output.
pub async fn sqlite_exec_with_tail(
    ctx: &Ctx,
    script: &str,
    tail_query: &str,
) -> Result<Option<Value>, SqliteError> {
    let db = db_path(&ctx.user_data);
    let owned_script = script.to_string();
    let owned_tail = tail_query.to_string();
    // No outer timeout (see `sqlite_json_rows`): the task always runs
    // to completion, so the caller learns the write's true outcome.
    let joined = tokio::task::spawn_blocking(move || {
        sqlite_exec_script_with_tail_sync(&db, &owned_script, &owned_tail, SQLITE_WRITE_TIMEOUT)
    })
    .await;
    // Same two-level nesting as `sqlite_exec` (see above).
    match joined {
        Ok(result) => result,
        _ => Err(SqliteError),
    }
}

/// Whether `agent_id` is a listed agent. A database failure is a 500
/// (`host_error`), never a "not found": every caller turns `false` into
/// a 404, so swallowing the error here would report an existing agent
/// as missing whenever the database is unavailable.
pub async fn agent_exists(ctx: &Ctx, agent_id: &str) -> Result<bool, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT COUNT(*) AS found FROM projection_agents WHERE agent_id = {agent};",
            agent = sql_lit(agent_id)
        ),
    )
    .await?;
    Ok(rows
        .first()
        .and_then(|row| row.get("found"))
        .and_then(Value::as_i64)
        .unwrap_or(0)
        > 0)
}

pub fn routine_wire(row: &Value) -> Option<Value> {
    let id = row.get("routine_id").and_then(Value::as_str)?;
    let agent_id = row.get("agent_id").and_then(Value::as_str)?;
    let name = row.get("name").and_then(Value::as_str)?;
    let instruction = row.get("instruction").and_then(Value::as_str)?;
    let timezone = row.get("timezone").and_then(Value::as_str)?;
    let schedule: Value = row
        .get("schedule_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or_else(|| json!({"kind": "daily", "time": "09:00"}));
    // The recurring-list wire contract has no `once` schedule (one-shots are
    // served by the routines-once routes) and requires a trigger row: either
    // defect invalidates the whole list response on the client.
    let trigger_id = row.get("trigger_id").and_then(Value::as_str)?;
    if trigger_id.is_empty() || schedule.get("kind").and_then(Value::as_str) == Some("once") {
        return None;
    }
    let mut routine = json!({
        "id": id,
        "agentId": agent_id,
        "botId": agent_id,
        "name": name,
        "instruction": instruction,
        "active": row.get("active").and_then(Value::as_i64).unwrap_or(0) != 0,
        "timezone": timezone,
        "trigger": {
            "id": trigger_id,
            "routineId": id,
            "schedule": schedule,
            "nextRunAt": row.get("next_run_at").cloned().unwrap_or(Value::Null),
            "createdAt": row.get("trigger_created_at").cloned().unwrap_or(Value::Null),
            "updatedAt": row.get("trigger_updated_at").cloned().unwrap_or(Value::Null),
        },
        "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
        "updatedAt": row.get("updated_at").cloned().unwrap_or(Value::Null),
    });
    let map = routine.as_object_mut()?;
    for (key, column) in [
        ("limitPolicy", "limit_policy"),
        ("missedPolicy", "missed_policy"),
        ("runIn", "run_in"),
    ] {
        if let Some(value) = row
            .get(column)
            .and_then(Value::as_str)
            .filter(|v| !v.is_empty())
        {
            map.insert(key.to_string(), json!(value));
        }
    }
    Some(routine)
}

pub async fn load_routine_row(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: &str,
) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                    r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in, \
                    t.trigger_id, t.schedule_json, t.next_run_at, \
                    t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at \
             FROM projection_agent_routines r \
             LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.routine_id = {routine} AND r.agent_id = {agent} LIMIT 1;",
            routine = sql_lit(routine_id),
            agent = sql_lit(agent_id),
        ),
    )
    .await?;
    rows.first()
        .and_then(routine_wire)
        .ok_or_else(|| RpcError::new("not_found", "routine not found", 404))
}

pub async fn save_routine(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: Option<&str>,
    body: &Value,
) -> Result<Value, RpcError> {
    let existing = match routine_id {
        Some(id) => Some(load_routine_row(ctx, agent_id, id).await?),
        None => None,
    };
    let pick = |key: &str| -> Option<String> {
        bounded_text(body, key, 4_000).or_else(|| {
            existing
                .as_ref()
                .and_then(|routine| routine.get(key))
                .and_then(Value::as_str)
                .map(str::to_string)
        })
    };
    let name = pick("name").ok_or_else(|| invalid_request("name is required"))?;
    if name.chars().count() > 120 {
        return Err(invalid_request("name is too long"));
    }
    let instruction =
        pick("instruction").ok_or_else(|| invalid_request("instruction is required"))?;
    let timezone = pick("timezone").ok_or_else(|| invalid_request("timezone is required"))?;
    let schedule = body
        .get("schedule")
        .cloned()
        .or_else(|| {
            existing
                .as_ref()
                .and_then(|routine| routine.get("trigger"))
                .and_then(|trigger| trigger.get("schedule"))
                .cloned()
        })
        .ok_or_else(|| invalid_request("schedule is required"))?;
    let active = body
        .get("active")
        .and_then(Value::as_bool)
        .or_else(|| {
            existing
                .as_ref()
                .and_then(|routine| routine.get("active"))
                .and_then(Value::as_bool)
        })
        .unwrap_or(true);
    let limit_policy = pick("limitPolicy").unwrap_or_else(|| "wait".to_string());
    // `pick` already preserves the stored policy on an update that
    // omits the field; a fresh save defaults by schedule kind
    // (once = run-once, recurring = skip), like the Bun store.
    let missed_policy = pick("missedPolicy").unwrap_or_else(|| {
        crate::routines::MissedPolicy::default_for_schedule(&schedule)
            .as_str()
            .to_string()
    });
    let run_in = pick("runIn").unwrap_or_else(|| "chat".to_string());
    if !["wait", "skip"].contains(&limit_policy.as_str()) {
        return Err(invalid_request("limitPolicy is invalid"));
    }
    if !["skip", "run-once"].contains(&missed_policy.as_str()) {
        return Err(invalid_request("missedPolicy is invalid"));
    }
    if !["chat", "thread"].contains(&run_in.as_str()) {
        return Err(invalid_request("runIn is invalid"));
    }
    let now = Utc::now();
    let next = crate::routines::next_occurrence(&schedule, &timezone, now)
        .map_err(|reason| invalid_request(&reason))?;
    let now_text = now_rfc3339();
    let next_text = rfc3339_millis(next);

    let routine_id = routine_id.map(str::to_string).unwrap_or_else(new_uuid);
    let trigger_id = existing
        .as_ref()
        .and_then(|routine| routine.get("trigger"))
        .and_then(|trigger| trigger.get("id"))
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())
        .map(str::to_string)
        .unwrap_or_else(new_uuid);
    let created_at = existing
        .as_ref()
        .and_then(|routine| routine.get("createdAt"))
        .and_then(Value::as_str)
        .unwrap_or(&now_text)
        .to_string();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_agent_routines \
           (routine_id, agent_id, name, instruction, active, timezone, created_at, updated_at, \
            last_event_sequence, limit_policy, missed_policy, run_in) \
         VALUES ({routine}, {agent}, {name}, {instruction}, {active}, {timezone}, {created}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_agent_routines), 0) + 1, \
           {limit_policy}, {missed_policy}, {run_in}) \
         ON CONFLICT(routine_id) DO UPDATE SET name = excluded.name, \
           instruction = excluded.instruction, active = excluded.active, \
           timezone = excluded.timezone, updated_at = excluded.updated_at, \
           limit_policy = excluded.limit_policy, missed_policy = excluded.missed_policy, \
           run_in = excluded.run_in;\n\
         INSERT INTO projection_routine_triggers \
           (trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence) \
         VALUES ({trigger}, {routine}, {schedule}, {next}, {created}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_triggers), 0) + 1) \
         ON CONFLICT(routine_id) DO UPDATE SET schedule_json = excluded.schedule_json, \
           next_run_at = excluded.next_run_at, updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        routine = sql_lit(&routine_id),
        agent = sql_lit(agent_id),
        name = sql_lit(&name),
        instruction = sql_lit(&instruction),
        active = i32::from(active),
        timezone = sql_lit(&timezone),
        created = sql_lit(&created_at),
        now = sql_lit(&now_text),
        limit_policy = sql_lit(&limit_policy),
        missed_policy = sql_lit(&missed_policy),
        run_in = sql_lit(&run_in),
        trigger = sql_lit(&trigger_id),
        schedule = sql_lit(&schedule.to_string()),
        next = sql_lit(&next_text),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine save failed");
        return Err(RpcError::host_error("cannot save the routine"));
    }
    load_routine_row(ctx, agent_id, &routine_id).await
}

pub async fn delete_routine(ctx: &Ctx, agent_id: &str, routine_id: &str) -> Result<(), RpcError> {
    // SQLite foreign keys are off by default, so the trigger goes first.
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM projection_routine_triggers WHERE routine_id = {routine};\n\
         DELETE FROM projection_agent_routines WHERE routine_id = {routine} AND agent_id = {agent};\n\
         COMMIT;\n",
        routine = sql_lit(routine_id),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine delete failed");
        return Err(RpcError::host_error("cannot delete the routine"));
    }
    Ok(())
}

pub async fn finish_routine_run(ctx: &Ctx, run_id: &str, status: &str, error: Option<&str>) {
    let script = format!(
        "UPDATE projection_routine_runs SET status = {status}, error = {error}, \
         updated_at = {now} WHERE run_id = {run};",
        status = sql_lit(status),
        error = match error {
            Some(error) => sql_lit(&error.chars().take(500).collect::<String>()),
            None => "NULL".to_string(),
        },
        now = sql_lit(&now_rfc3339()),
        run = sql_lit(run_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine run update failed");
    }
}

pub async fn list_routine_runs(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: &str,
    limit: usize,
) -> Vec<Value> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, \
                    routine_name, instruction, delivery_id, status, error, created_at, \
                    updated_at, missed_count, missed_until, run_source \
             FROM projection_routine_runs \
             WHERE routine_id = {routine} AND agent_id = {agent} \
             ORDER BY created_at DESC, run_id DESC LIMIT {limit};",
            routine = sql_lit(routine_id),
            agent = sql_lit(agent_id),
            limit = limit.clamp(1, 200),
        ),
    )
    .await
    .unwrap_or_default();
    rows.iter().filter_map(routine_run_wire).collect()
}

pub async fn notify_agent(ctx: &Ctx, kind: &str, agent_id: &str) {
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(events, json!({"type": kind, "agentId": agent_id})).await;
    }
}

pub fn rfc3339_millis(value: DateTime<Utc>) -> String {
    value.to_rfc3339_opts(chrono::SecondsFormat::Millis, true)
}

pub async fn load_memories(ctx: &Ctx, agent_id: &str) -> Vec<Value> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT memory_id, text, origin, source_turn_id, created_at, updated_at, site \
             FROM projection_agent_memories WHERE agent_id = {} \
             ORDER BY updated_at DESC, memory_id DESC LIMIT 1024;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    rows.iter()
        .filter_map(|row| {
            let id = row.get("memory_id").and_then(Value::as_str)?;
            let text = row.get("text").and_then(Value::as_str)?;
            let origin = match row.get("origin").and_then(Value::as_str) {
                Some("automatic") => "automatic",
                _ => "manual",
            };
            let site = row.get("site").and_then(Value::as_str);
            let mut memory = json!({
                "id": id,
                "agentId": agent_id,
                "text": text,
                "origin": origin,
                "sourceTurnId": row.get("source_turn_id").cloned().filter(|v| !v.is_null()),
                "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
                "updatedAt": row.get("updated_at").cloned().unwrap_or(Value::Null),
            });
            if let Some(site) = site.filter(|site| !site.is_empty()) {
                if let Some(map) = memory.as_object_mut() {
                    map.insert("site".to_string(), json!(site));
                }
            }
            Some(memory)
        })
        .collect()
}

/// Per-(database, agent) lock serialising thread-structure RMWs
/// (delete/rename/repoint/rotate): each is a check-then-act sequence
/// over several SQLite statements, and two concurrent ones for the
/// same agent could interleave into a thread-less agent or a repoint
/// at a just-deleted thread. Different agents never block each other.
pub fn agent_thread_lock(ctx: &Ctx, agent_id: &str) -> Arc<tokio::sync::Mutex<()>> {
    type ThreadLocks = HashMap<(PathBuf, String), Arc<tokio::sync::Mutex<()>>>;
    static LOCKS: std::sync::OnceLock<std::sync::Mutex<ThreadLocks>> = std::sync::OnceLock::new();
    let locks = LOCKS.get_or_init(|| std::sync::Mutex::new(HashMap::new()));
    let mut guard = locks.lock().unwrap_or_else(|e| e.into_inner());
    if guard.len() > 256 {
        guard.retain(|_, lock| Arc::strong_count(lock) > 1);
    }
    guard
        .entry((db_path(&ctx.user_data), agent_id.to_string()))
        .or_insert_with(|| Arc::new(tokio::sync::Mutex::new(())))
        .clone()
}

pub async fn rotate_thread(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    let lock = agent_thread_lock(ctx, agent_id);
    let _guard = lock.lock().await;
    rotate_thread_locked(ctx, agent_id).await
}

/// `rotate_thread` for a caller already holding `agent_thread_lock`
/// (`delete_thread`); taking the lock again would deadlock.
pub(crate) async fn rotate_thread_locked(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_json FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    let mut agent: Value = row
        .get("agent_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or_else(|| json!({"id": agent_id}));
    let name = agent
        .get("name")
        .and_then(Value::as_str)
        .unwrap_or("Chat")
        .to_string();
    let thread_id = format!("openbot-thread-{}", new_uuid());
    let now = now_rfc3339_millis();
    if let Some(map) = agent.as_object_mut() {
        map.insert("threadId".to_string(), json!(thread_id));
        map.insert("updatedAt".to_string(), json!(now));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_threads \n\
           (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence) \n\
         VALUES ({thread}, {agent}, {title}, NULL, {now}, {now}, 0);\n\
         UPDATE projection_agents SET thread_id = {thread}, updated_at = {now}, agent_json = {json} \n\
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        thread = sql_lit(&thread_id),
        agent = sql_lit(agent_id),
        title = sql_lit(&name),
        now = sql_lit(&now),
        json = sql_lit(&agent.to_string()),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: context clear failed");
        return Err(RpcError::host_error("cannot start a new chat"));
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Context compaction (`context-compact-v1`): host-side handoff rotation.
//
// The Bun host compacts an opencode session by rotation, not by asking the
// provider to summarise (`acp-flavor-opencode.ts`: `contextCompaction:
// "handoff"`; `context-compaction.ts` `#rotate`): the old provider session
// is retired, a fresh one starts, and a deterministic excerpt packet built
// from the stored history (`handoff-history.ts` `renderProviderHandoff`)
// is prefixed to the first turn on the new session
// (`drain-scheduler.ts`: `handoff + CURRENT_MESSAGE_SEPARATOR + text`),
// then dropped once that turn is accepted (`deletePendingHandoff` /
// `unsentHandoff`). This host mirrors that shape per agent/thread scope:
// `compact` renders the packet from `projection_thread_messages`,
// parks it as the agent's pending handoff and resets only that scope
// (the scoped reset `agent-context/clear` uses);
// the next `send_chat` turn on the thread the packet was rendered from
// carries it as a prefix and consumes it only when that turn ends in a
// successful, non-empty reply, so a transport failure, a cancelled or
// refused turn or an empty reply keeps it for the retry. A turn on any
// other thread of the same agent (a task turn repoints the agent before
// delegating to `send_chat`) neither carries nor consumes it. The
// public thread is NOT rotated: compaction keeps the conversation, only
// the provider context restarts.
//
// The packet is parked disarmed and armed only after the scoped reset
// completes, so a compact future cancelled between parking and reset
// leaves an inert packet instead of one the next turn would prefix onto
// the still-live old session (duplicated context, then consumed). The
// disarmed packet is superseded by the next compact and dropped by
// clear/delete like any other; after a process restart the mirror is
// adopted armed, because the ACP session necessarily died with the old
// process and the packet is exactly what the fresh session needs.
//
// Pending handoffs live in a process-wide registry keyed by
// (userData, agentId) — the same footing as `idempotency()` above, since
// `Ctx` has no room for per-host state without touching every
// construction site — and are mirrored to
// `<userData>/provider-handoffs/<sha256(agentId)>` (0600 in a 0700 dir),
// exactly where the Bun host persists its per-session packets
// (`thread-lifecycle.ts` `handoffPath`, reloaded by `ensureThread`), so a
// restart between compact and the next turn still delivers the packet.
// The Bun key is the new provider session id; this host has no provider
// session registry and creates the replacement session lazily inside the
// next prompt, so the agent id is the key and the origin thread id rides
// inside the packet record (registry and mirror alike). The mirror is
// this host's internal format — a one-line JSON envelope
// (`{"openbotHandoff":2,"threadId":…,"armed":…}`) ahead of the packet —
// and a legacy mirror holding the bare packet (written before the
// envelope existed) is still read, as an armed packet with no recorded
// origin thread, delivered to the agent's next turn as it would have
// been before the upgrade. A file write failure is logged and the
// in-memory packet still serves this process (the persistence posture of
// the rest of this file).
//
// Documented divergences, all pre-existing or forced by the shared
// session: compacting agent A resets the one ACP session every agent
// shares (identical to `clear` today), while the packet only prefixes
// A's next turn on the compacted thread — other agents, and A's other
// threads, restart cold with no packet. There is no
// `session/close` on this client, so the retired opencode session is
// orphaned provider-side (again like `clear`). A warm-up can create the
// session before any turn, so `compact` can answer 200 where the Bun
// host with a stopped client answers 409 unavailable; the gate here is
// `Acp::session_ready()`. Queued-but-not-running deliveries do not
// refuse compaction (the Bun mailbox check has no counterpart): they run
// after it and carry the packet when they target the compacted thread.
// Turns that bypass `send_chat` (channel
// turns, the local `/v1/chat`) neither carry nor consume the packet.
// Captured work steps have no source on this host, so the steps section
// always reads unavailable and its 2,000-char budget folds into the
// recent budget, as the Bun formula does when no steps were captured.
// Rendered messages are not secret-redacted (the Bun `redactSecrets` has
// no core counterpart): the packet only ever goes back to the same agent
// that produced the history, and the file is 0600.

/// Packet markers (`delivery-content.ts` `HANDOFF_START` / `HANDOFF_END` /
/// `CURRENT_MESSAGE_SEPARATOR`).
pub const HANDOFF_START: &str = "Continue this OpenBot conversation.";
pub const HANDOFF_END: &str = "--- end previous transcript ---";
pub const CURRENT_MESSAGE_SEPARATOR: &str = "\n\n--- current message ---\n";

/// Packet budgets in chars (`handoff-history.ts`): 32,000 total, split
/// recent 24,000 / older excerpts 4,000 / captured steps 2,000, with
/// 2,000 reserved for the header. Counted in Unicode scalar values here;
/// the Bun counts UTF-16 code units, so astral text budgets slightly
/// differently (the packet is prompt-internal, never wire).
const HANDOFF_CHARACTERS: usize = 32_000;
const OLDER_CHARACTERS: usize = 4_000;
const STEPS_CHARACTERS: usize = 2_000;
const HEADER_CHARACTERS: usize = 2_000;
const RECENT_CHARACTERS: usize = 24_000;

/// The two refusal messages of the Bun service layer
/// (`error.agent.waitBeforeCompactContext` /
/// `error.agent.compactContextUnavailable`, answered 409 through
/// `ContextCompactRefusedError` in `route-context-compact.ts`).
const COMPACT_WAIT_MESSAGE: &str =
    "Wait for the active turn and queue to finish before compacting the context.";
const COMPACT_UNAVAILABLE_MESSAGE: &str = "This agent cannot compact its context now.";

fn compact_refused(message: &str) -> RpcError {
    RpcError::new("conflict", message, 409)
}

/// One parked packet: the history excerpt, the thread it was rendered
/// from (`None` only for a legacy mirror with no recorded origin, see
/// the section header) and whether the session rotation that justifies
/// delivering it has completed (`armed`, see the section header).
#[derive(Clone)]
struct PendingHandoff {
    thread_id: Option<String>,
    packet: String,
    armed: bool,
}

impl PendingHandoff {
    /// The packet text for a turn on `thread_id`, when this packet may
    /// prefix it: armed, and rendered from that very thread (or of
    /// legacy unknown origin).
    fn deliverable_to(&self, thread_id: &str) -> Option<String> {
        let origin_matches = match &self.thread_id {
            Some(origin) => origin == thread_id,
            None => true,
        };
        if self.armed && origin_matches {
            Some(self.packet.clone())
        } else {
            None
        }
    }
}

/// The pending-handoff registry plus a per-key generation counter.
/// Every mutation (park, arm, consume, forget) bumps the generation, so
/// a peek that read the disk mirror outside the lock can tell whether a
/// concurrent mutation landed meanwhile and must not be undone by
/// adopting the stale mirror copy.
#[derive(Default)]
struct PendingHandoffs {
    packets: HashMap<String, PendingHandoff>,
    generations: HashMap<String, u64>,
}

impl PendingHandoffs {
    fn bump(&mut self, key: &str) {
        let generation = self.generations.entry(key.to_string()).or_insert(0);
        *generation = generation.saturating_add(1);
    }

    fn generation(&self, key: &str) -> u64 {
        self.generations.get(key).copied().unwrap_or(0)
    }
}

/// Pending handoff packets, keyed by `userData \0 agentId` (see the
/// section header for why this is process-wide).
fn pending_handoffs() -> &'static std::sync::Mutex<PendingHandoffs> {
    static PENDING: std::sync::OnceLock<std::sync::Mutex<PendingHandoffs>> =
        std::sync::OnceLock::new();
    PENDING.get_or_init(|| std::sync::Mutex::new(PendingHandoffs::default()))
}

/// Locks the registry, recovering a poisoned mutex instead of silently
/// dropping the operation: a panic elsewhere must not wedge every later
/// compact/clear/consume into a no-op that leaks or loses packets. The
/// map itself is plain data, so `into_inner` is sound here (the same
/// recovery the SQLite connection guard uses).
fn lock_pending_handoffs() -> std::sync::MutexGuard<'static, PendingHandoffs> {
    pending_handoffs()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
}

fn pending_handoff_key(ctx: &Ctx, agent_id: &str) -> String {
    format!("{}\0{agent_id}", ctx.user_data.display())
}

/// `<userData>/provider-handoffs/<sha256(agentId)>`, the Bun
/// `handoffPath` layout with the agent id as the hashed key.
fn pending_handoff_path(ctx: &Ctx, agent_id: &str) -> PathBuf {
    use sha2::{Digest, Sha256};
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join("provider-handoffs")
        .join(format!("{:x}", Sha256::digest(agent_id.as_bytes())))
}

/// A packet is only ever delivered whole: both markers present and
/// within the character budget. Anything else on disk is ignored,
/// never sent.
fn valid_handoff_packet(packet: &str) -> bool {
    packet.starts_with(HANDOFF_START)
        && packet.ends_with(HANDOFF_END)
        && packet.chars().count() <= HANDOFF_CHARACTERS
}

/// The mirror format: a one-line JSON envelope carrying the origin
/// thread and the armed flag, then the packet verbatim. Internal to
/// this host; the packet itself is prompt-internal, never wire.
fn encode_pending_handoff(pending: &PendingHandoff) -> String {
    let envelope = json!({
        "openbotHandoff": 2,
        "threadId": pending.thread_id,
        "armed": pending.armed,
    });
    format!("{envelope}\n{}", pending.packet)
}

/// Parses a mirror file: the envelope format above, or a legacy bare
/// packet (pre-envelope mirrors), which reads as armed with no recorded
/// origin thread. `None` for anything oversized, malformed or not a
/// packet.
fn decode_pending_handoff(text: &str) -> Option<PendingHandoff> {
    if text.starts_with(HANDOFF_START) {
        if !valid_handoff_packet(text) {
            return None;
        }
        return Some(PendingHandoff {
            thread_id: None,
            packet: text.to_string(),
            armed: true,
        });
    }
    let (envelope, packet) = text.split_once('\n')?;
    let envelope: Value = serde_json::from_str(envelope).ok()?;
    if envelope.get("openbotHandoff").and_then(Value::as_u64) != Some(2) {
        return None;
    }
    let thread_id = match envelope.get("threadId") {
        Some(Value::String(id)) if !id.is_empty() => Some(id.clone()),
        Some(Value::Null) => None,
        _ => return None,
    };
    let armed = envelope.get("armed").and_then(Value::as_bool)?;
    if !valid_handoff_packet(packet) {
        return None;
    }
    Some(PendingHandoff {
        thread_id,
        packet: packet.to_string(),
        armed,
    })
}

/// Mirrors the packet record to disk (atomic tmp+rename, 0600).
/// Best-effort: a failure is logged generically and the in-memory
/// packet still serves this process.
fn write_pending_handoff_file(ctx: &Ctx, agent_id: &str, pending: &PendingHandoff) {
    let path = pending_handoff_path(ctx, agent_id);
    // The shared atomic write (unpredictable O_EXCL temp, fsync,
    // rename): the old fixed `<path>.tmp` name let concurrent writers
    // clobber each other's temp and a planted symlink redirect it.
    let written = (|| -> std::io::Result<()> {
        if let Some(parent) = path.parent() {
            crate::settings::ensure_private_dir(parent)?;
        }
        crate::settings::atomic_write(&path, encode_pending_handoff(pending).as_bytes(), 0o600)
    })();
    if written.is_err() {
        eprintln!("rpc: pending handoff persist failed");
    }
}

/// Parks `packet` as the agent's pending handoff for `thread_id`
/// (registry + disk mirror), replacing any packet an earlier compact
/// left unsent: the newest rotation supersedes it, as a fresh Bun
/// provider session supersedes the old packet. Parked disarmed: only
/// [`arm_pending_handoff`], after the session reset completes, makes it
/// deliverable.
fn set_pending_handoff(ctx: &Ctx, agent_id: &str, thread_id: &str, packet: &str) {
    let pending = PendingHandoff {
        thread_id: Some(thread_id.to_string()),
        packet: packet.to_string(),
        armed: false,
    };
    {
        let key = pending_handoff_key(ctx, agent_id);
        let mut registry = lock_pending_handoffs();
        registry.packets.insert(key.clone(), pending.clone());
        registry.bump(&key);
    }
    write_pending_handoff_file(ctx, agent_id, &pending);
}

/// Arms the parked packet once the session rotation it belongs to has
/// completed (see the section header on a cancelled compact). Only the
/// exact packet that was parked is armed: a newer compact's packet
/// keeps its own lifecycle. The mirror is rewritten armed so a restart
/// after the reset still delivers it.
fn arm_pending_handoff(ctx: &Ctx, agent_id: &str, packet: &str) {
    let key = pending_handoff_key(ctx, agent_id);
    let armed = {
        let mut registry = lock_pending_handoffs();
        match registry.packets.get_mut(&key) {
            Some(pending) if pending.packet == packet => {
                pending.armed = true;
                let armed = pending.clone();
                registry.bump(&key);
                Some(armed)
            }
            _ => None,
        }
    };
    if let Some(armed) = armed {
        write_pending_handoff_file(ctx, agent_id, &armed);
    }
}

/// The packet a turn on `thread_id` should carry, if any: registry
/// first, then the disk mirror (the restart path), which is adopted
/// back into the registry. Adoption arms the packet — a mirror with no
/// registry entry means a fresh process (whose ACP session died with
/// the old one, so even a packet parked by a compact that never
/// finished resetting belongs in the fresh session) or a mirror whose
/// registry entry is already gone. A concurrent park/arm/consume/forget
/// is never undone by adoption: the generation snapshot taken before
/// the disk read must still be current, the insert is `or_insert`
/// only, and the value returned is always the registry's current one.
fn peek_pending_handoff(ctx: &Ctx, agent_id: &str, thread_id: &str) -> Option<String> {
    let key = pending_handoff_key(ctx, agent_id);
    let generation = {
        let registry = lock_pending_handoffs();
        if let Some(pending) = registry.packets.get(&key) {
            return pending.deliverable_to(thread_id);
        }
        registry.generation(&key)
    };
    let path = pending_handoff_path(ctx, agent_id);
    // The packet budget is 32,000 chars; at up to 4 bytes per char plus
    // the envelope line, a legitimate mirror stays well under this cap.
    let size = std::fs::metadata(&path).ok()?.len();
    if size > 160 * 1024 {
        return None;
    }
    let text = std::fs::read_to_string(&path).ok()?;
    let mut adopted = decode_pending_handoff(&text)?;
    adopted.armed = true;
    let mut registry = lock_pending_handoffs();
    if registry.generation(&key) != generation {
        // A park/arm/consume/forget landed while the mirror was being
        // read: its outcome stands, the stale copy is not adopted.
        return registry
            .packets
            .get(&key)
            .and_then(|pending| pending.deliverable_to(thread_id));
    }
    let current = registry.packets.entry(key).or_insert(adopted);
    current.deliverable_to(thread_id)
}

/// Whether a turn that carried the packet actually landed, so the
/// packet may be spent: a successful ACP stop reason and a non-empty
/// reply. `cancelled`, `refusal` and unknown reasons keep the packet
/// for the retry, as does an empty reply under any reason.
fn handoff_consumable(stop_reason: &str, reply: &str) -> bool {
    !reply.trim().is_empty()
        && matches!(stop_reason, "end_turn" | "max_tokens" | "max_turn_requests")
}

/// Drops the pending packet after a turn that carried it landed — the
/// `deletePendingHandoff` step. Only the exact packet that was sent is
/// dropped: if a newer compact parked a different packet meanwhile
/// (the Bun `unsentHandoff` case), it stays pending for the next turn.
/// The mirror is removed before the registry entry, so a crash (or a
/// concurrent peek adopting from disk) cannot resurrect a spent packet.
fn consume_pending_handoff(ctx: &Ctx, agent_id: &str, sent: &str) {
    let key = pending_handoff_key(ctx, agent_id);
    {
        let registry = lock_pending_handoffs();
        match registry.packets.get(&key) {
            Some(pending) if pending.packet == sent => {}
            _ => return,
        }
    }
    let _ = std::fs::remove_file(pending_handoff_path(ctx, agent_id));
    let mut registry = lock_pending_handoffs();
    if registry
        .packets
        .get(&key)
        .is_some_and(|pending| pending.packet == sent)
    {
        registry.packets.remove(&key);
        registry.bump(&key);
    }
}

/// Forgets any pending packet for the agent (mirror + registry). Used
/// when the conversation itself is discarded (`agent-context/clear`
/// rotates to a fresh thread, deleting the agent or its whole history,
/// so a packet from the old conversation must not leak into a new one)
/// and when a compact finds no history to carry. The mirror file is
/// removed before the registry entry: a crash between the two leaves
/// neither behind, so the forgotten packet cannot resurrect on restart.
pub fn forget_pending_handoff(ctx: &Ctx, agent_id: &str) {
    let _ = std::fs::remove_file(pending_handoff_path(ctx, agent_id));
    let key = pending_handoff_key(ctx, agent_id);
    let mut registry = lock_pending_handoffs();
    registry.packets.remove(&key);
    registry.bump(&key);
}

/// One history message rendered for the packet, newest-first order.
struct HandoffMessage {
    id: String,
    author: String,
    rendered: String,
}

/// Head+tail excerpt with the Bun omission marker
/// (`handoff-history.ts` `historyExcerpt`), counted in chars.
fn history_excerpt(text: &str, limit: usize) -> String {
    let chars: Vec<char> = text.chars().collect();
    if chars.len() <= limit {
        return text.to_string();
    }
    let marker = "\n[... omitted; use history_read with this messageId ...]\n";
    let marker_len = marker.chars().count();
    if limit <= marker_len {
        return chars[..limit].iter().collect();
    }
    let head = (limit - marker_len).div_ceil(2);
    let tail = (limit - marker_len) / 2;
    let head_text: String = chars[..head].iter().collect();
    let tail_text: String = chars[chars.len() - tail..].iter().collect();
    format!("{head_text}{marker}{tail_text}")
}

/// Renders one `projection_thread_messages` row the way the Bun
/// `render` + `renderHandoffMessage` pair does:
/// `[messageId: <id>]` then `[<createdAt>] <author>[ agent:<name> (<id>)]:`
/// then the body and one `[attachment: ...]` line per attachment.
/// Rows without a visible author/text render as `None`.
fn render_handoff_message(row: &Value, names: &HashMap<String, String>) -> Option<HandoffMessage> {
    let id = row.get("message_id").and_then(Value::as_str)?;
    if id.is_empty() || id.contains(":thought") {
        return None;
    }
    let author = match row.get("author").and_then(Value::as_str) {
        Some("user") => "user",
        Some("assistant") => "assistant",
        Some("agent") => "agent",
        _ => return None,
    };
    let parsed: Value = row
        .get("message_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok())
        .unwrap_or(Value::Null);
    let text = parsed.get("text").and_then(Value::as_str).unwrap_or("");
    if text.is_empty() {
        return None;
    }
    let created_at = truncate_chars(
        row.get("created_at").and_then(Value::as_str).unwrap_or(""),
        160,
    );
    let sender = match parsed.get("senderAgentId").and_then(Value::as_str) {
        Some(sender_id) if !sender_id.is_empty() => match names.get(sender_id) {
            Some(name) => format!(" agent:{name} ({sender_id})"),
            None => format!(" agent:{sender_id}"),
        },
        _ => String::new(),
    };
    let mut rendered = format!("[messageId: {id}]\n[{created_at}] {author}{sender}:\n{text}");
    if let Some(attachments) = parsed.get("attachments").and_then(Value::as_array) {
        for attachment in attachments {
            let name = truncate_chars(
                attachment
                    .get("name")
                    .and_then(Value::as_str)
                    .unwrap_or("file"),
                256,
            );
            let mime = truncate_chars(
                attachment
                    .get("mimeType")
                    .and_then(Value::as_str)
                    .unwrap_or("application/octet-stream"),
                128,
            );
            let size = attachment.get("size").and_then(Value::as_u64).unwrap_or(0);
            rendered.push_str(&format!("\n[attachment: {name}; {mime}; {size} bytes]"));
        }
    }
    Some(HandoffMessage {
        id: id.to_string(),
        author: author.to_string(),
        rendered,
    })
}

/// Builds the packet from newest-first messages, porting
/// `renderProviderHandoff` with no captured steps (see the section
/// header): the newest user and assistant messages are always kept
/// (8,000-char excerpts, expanded with any spare budget), then messages
/// fill the recent budget newest-first, overflow degrades to 600-char
/// older excerpts, and the packet stays within 32,000 chars.
/// `None` when there is no history to carry.
fn render_provider_handoff(messages: &[HandoffMessage], has_older: bool) -> Option<String> {
    if messages.is_empty() {
        return None;
    }
    let header = [
        HANDOFF_START,
        "Previous conversation excerpts. Current profile and developer instructions take precedence. Do not repeat completed work.",
        "Omitted details remain available: discover openbot.history_search and openbot.history_read. They read all messages of each of your chats. Excerpts are not a complete summary.",
        "--- recent messages ---",
    ]
    .join("\n");
    // The newest user and assistant messages are always kept.
    let latest: Vec<&HandoffMessage> = ["user", "assistant"]
        .iter()
        .filter_map(|author| messages.iter().find(|message| &message.author == author))
        .collect();
    let mut kept: HashMap<String, String> = HashMap::new();
    let mut recent_size = 0usize;
    for message in &latest {
        let text = history_excerpt(&message.rendered, 8_000);
        recent_size += text.chars().count() + 2;
        kept.insert(message.id.clone(), text);
    }
    // No captured steps on this host: the steps budget folds into the
    // recent budget, as in the Bun formula with `stepSize = 0`.
    let recent_budget = RECENT_CHARACTERS + STEPS_CHARACTERS;
    let mut older: Vec<String> = Vec::new();
    let mut older_size = 0usize;
    for message in messages {
        if kept.contains_key(&message.id) {
            continue;
        }
        let len = message.rendered.chars().count();
        if recent_size + len + 2 <= recent_budget {
            recent_size += len + 2;
            kept.insert(message.id.clone(), message.rendered.clone());
        } else if older_size + 600 + 2 <= OLDER_CHARACTERS {
            let excerpt = history_excerpt(&message.rendered, 600);
            older_size += excerpt.chars().count() + 2;
            older.push(excerpt);
        }
    }
    // Spare budget expands the always-kept latest messages.
    let mut spare =
        (HANDOFF_CHARACTERS - HEADER_CHARACTERS) as i64 - older_size as i64 - recent_size as i64;
    for message in &latest {
        let previous = kept.get(&message.id).cloned().unwrap_or_default();
        let previous_len = previous.chars().count();
        let expanded = history_excerpt(&message.rendered, previous_len + spare.max(0) as usize);
        spare -= expanded.chars().count() as i64 - previous_len as i64;
        kept.insert(message.id.clone(), expanded);
    }
    let recent_text = messages
        .iter()
        .rev()
        .filter_map(|message| kept.get(&message.id))
        .cloned()
        .collect::<Vec<String>>()
        .join("\n\n");
    let mut parts: Vec<String> = vec![header, recent_text, "--- older excerpts ---".to_string()];
    parts.extend(older.iter().rev().cloned());
    parts.push("--- captured work steps ---".to_string());
    parts.push("Captured work steps are unavailable.".to_string());
    if has_older {
        parts.push("More history is available through history_search/history_read.".to_string());
    }
    parts.push(HANDOFF_END.to_string());
    let packet = parts.join("\n\n");
    debug_assert!(
        packet.chars().count() <= HANDOFF_CHARACTERS,
        "handoff packet exceeds its character budget"
    );
    Some(packet)
}

/// Reads the agent thread's visible history newest-first and renders
/// the packet. The read stops once the recent+older budgets are full
/// (each message counting at most half the recent budget, the Bun
/// `readHandoffHistory` accumulation); `has_older` records whether
/// history remained beyond the packet.
async fn render_agent_handoff(
    ctx: &Ctx,
    thread_id: &str,
    names: &HashMap<String, String>,
) -> Result<Option<String>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT message_id, author, created_at, message_json \
             FROM projection_thread_messages \
             WHERE thread_id = {} AND {PAGE_VISIBLE_FILTER} \
             ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT 1001;",
            sql_lit(thread_id)
        ),
    )
    .await?;
    let fetched = rows.len();
    let mut messages: Vec<HandoffMessage> = Vec::new();
    let mut size = 0usize;
    let mut has_older = fetched > 1000;
    for (index, row) in rows.iter().enumerate() {
        let Some(message) = render_handoff_message(row, names) else {
            continue;
        };
        size += message.rendered.chars().count().min(RECENT_CHARACTERS / 2);
        messages.push(message);
        if messages.len() >= 1000 {
            break;
        }
        if size >= RECENT_CHARACTERS + OLDER_CHARACTERS {
            has_older |= index + 1 < fetched;
            break;
        }
    }
    Ok(render_provider_handoff(&messages, has_older))
}

/// The `agentId` of a compact request, validated the way
/// `route-context-compact.ts` validates it: a codec identifier (400) —
/// the wire criterion (non-empty, at most 128 UTF-16 units, no charset
/// restriction), not the stricter shared `is_identifier` — then hidden
/// or unknown agents are a 404. The Bun `requireAgentLevel(chat)` is a
/// no-op here: the single paired caller holds `manage` on every agent
/// (see `agent_access.rs`).
async fn compact_agent_id(ctx: &Ctx, body: &Value) -> Result<String, RpcError> {
    let agent_id = body
        .get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_wire_identifier(id))
        .ok_or_else(|| invalid_request("agentId is required"))?
        .to_string();
    let hidden = load_ui_state(ctx)
        .get("hiddenAgents")
        .and_then(Value::as_array)
        .is_some_and(|list| {
            list.iter()
                .any(|entry| entry.get("agentId").and_then(Value::as_str) == Some(&agent_id))
        });
    if hidden || !agent_exists(ctx, &agent_id).await? {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    }
    Ok(agent_id)
}

/// `POST /v1/agent-context/compact` `{agentId}` -> `{}`: rotate the
/// agent/thread ACP session scope behind a history handoff packet (see
/// the section header). Refusals mirror the Bun service layer: a turn
/// in flight on this lane is 409 wait, and no live scope (or no thread
/// to compact) is 409 unavailable. The thread lane is held across
/// render + reset so no turn
/// can start on the old session mid-rotation or slip in before the
/// packet is parked. If this future is cancelled after the packet is
/// parked but before the reset completes, the packet stays disarmed
/// and inert (see the section header) instead of prefixing a turn on
/// the still-live old session.
pub async fn compact_agent_context(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = compact_agent_id(ctx, body).await?;
    let agents = load_agents(ctx).await?;
    let thread_id = agents
        .iter()
        .find(|row| row.id == agent_id)
        .and_then(|row| row.thread_id.clone())
        .filter(|thread_id| !thread_id.is_empty());
    let Some(thread_id) = thread_id else {
        return Err(compact_refused(COMPACT_UNAVAILABLE_MESSAGE));
    };
    // Only this agent/thread is refused or rotated: a turn running on
    // this lane is the Bun wait case; other agents keep their sessions.
    let Some(_lane) = try_acquire_thread_lane(&agent_id, &thread_id) else {
        return Err(compact_refused(COMPACT_WAIT_MESSAGE));
    };
    let scope_live = ctx
        .acp
        .active_scopes()
        .iter()
        .any(|active| active.agent_id == agent_id && active.thread_id == thread_id);
    if !scope_live {
        return Err(compact_refused(COMPACT_UNAVAILABLE_MESSAGE));
    }
    let names: HashMap<String, String> = agents
        .iter()
        .filter_map(|row| {
            row.bot
                .get("name")
                .and_then(Value::as_str)
                .map(|name| (row.id.clone(), name.to_string()))
        })
        .collect();
    match render_agent_handoff(ctx, &thread_id, &names).await? {
        Some(handoff) => {
            // Parked disarmed, bound to this thread; armed only once
            // the reset below has completed, so a cancellation in
            // between cannot leak the packet onto the old session.
            set_pending_handoff(ctx, &agent_id, &thread_id, &handoff);
            reset_agent_scope(ctx, &agent_id, Some(&thread_id)).await?;
            arm_pending_handoff(ctx, &agent_id, &handoff);
        }
        // Nothing to carry: the rotation still happens (the Bun rotates
        // with a null handoff), and any stale packet is dropped.
        None => {
            forget_pending_handoff(ctx, &agent_id);
            reset_agent_scope(ctx, &agent_id, Some(&thread_id)).await?;
        }
    }
    Ok(json!({}))
}

/// `POST /v1/agent-context/compact-task` `{agentId, taskId}` -> `{}`.
/// On the Bun host with opencode this always refuses: the handoff
/// rotation only serves the agent's main thread
/// (`context-compaction.ts` `reserve` rejects a handoff client whose
/// thread does not rotate, and a task thread never does), so
/// `compactTaskContext` answers 409 unavailable for every open task.
/// This host validates the agent (404 hidden / unknown) and the task,
/// then refuses 409 unavailable. That is not full parity: where the
/// Bun service layer throws an unmapped error that surfaces as a 500 —
/// an unknown task, and an archived task via `requireOpen` — this host
/// deliberately answers 404 (unknown) and the same 409 unavailable
/// (archived) instead of reproducing the 500.
pub async fn compact_task_context(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = compact_agent_id(ctx, body).await?;
    let task_id = body
        .get("taskId")
        .and_then(Value::as_str)
        .filter(|id| is_wire_identifier(id))
        .ok_or_else(|| invalid_request("taskId is required"))?;
    let tables = crate::threads::existing_tables(ctx, &["projection_agent_threads"]).await;
    if !crate::threads::has_table(&tables, "projection_agent_threads") {
        return Err(RpcError::new("not_found", "task not found", 404));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id FROM projection_agent_threads \
             WHERE agent_id = {} \
             AND (legacy_task_id = {} OR (legacy_task_id IS NULL AND thread_id = {})) \
             LIMIT 1;",
            sql_lit(&agent_id),
            sql_lit(task_id),
            sql_lit(task_id)
        ),
    )
    .await?;
    if rows.is_empty() {
        return Err(RpcError::new("not_found", "task not found", 404));
    }
    Err(compact_refused(COMPACT_UNAVAILABLE_MESSAGE))
}

pub async fn update_agent(ctx: &Ctx, agent_id: &str, body: &Value) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_json, model FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    let mut agent: Value = row
        .get("agent_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or_else(|| json!({"id": agent_id}));
    let current_model = row
        .get("model")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let mut model = current_model.clone();
    let now = now_rfc3339_millis();
    if let Some(map) = agent.as_object_mut() {
        if let Some(name) = body
            .get("name")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|name| !name.is_empty() && name.chars().count() <= 80)
        {
            map.insert("name".to_string(), json!(name));
        }
        if let Some(description) = body.get("description").and_then(Value::as_str) {
            let description: String = description.chars().take(2_000).collect();
            map.insert("description".to_string(), json!(description));
        }
        if let Some(notifications) = body.get("notifications").and_then(Value::as_bool) {
            map.insert("notifications".to_string(), json!(notifications));
        }
        if let Some(provider) = body
            .get("provider")
            .and_then(Value::as_str)
            .filter(|provider| !provider.is_empty() && provider.len() <= 128)
        {
            map.insert("provider".to_string(), json!(provider));
        }
        if let Some(effort) = body
            .get("reasoningEffort")
            .and_then(Value::as_str)
            .filter(|effort| !effort.is_empty() && effort.len() <= 32)
        {
            map.insert("reasoningEffort".to_string(), json!(effort));
        }
        if let Some(new_model) = body
            .get("model")
            .and_then(Value::as_str)
            .filter(|value| !value.is_empty() && value.len() <= 160)
        {
            model = new_model.to_string();
            map.insert("model".to_string(), json!(new_model));
        }
        map.insert("updatedAt".to_string(), json!(now));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agents SET model = {model}, updated_at = {now}, agent_json = {json} \n\
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        model = sql_lit(&model),
        now = sql_lit(&now),
        json = sql_lit(&agent.to_string()),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: update agent failed");
        return Err(RpcError::host_error("cannot update the agent"));
    }
    Ok(agent)
}

pub async fn agent_model(ctx: &Ctx, agent_id: &str) -> Option<String> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT model FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .ok()?;
    rows.first()
        .and_then(|row| row.get("model"))
        .and_then(Value::as_str)
        .filter(|model| !model.is_empty())
        .map(str::to_string)
}

pub async fn load_agents(ctx: &Ctx) -> Result<Vec<AgentRow>, RpcError> {
    let query = "SELECT agent_id, thread_id, model, updated_at, agent_json \
                 FROM projection_agents ORDER BY sort_order ASC, agent_id ASC LIMIT 500;";
    let rows_owned = sqlite_json_rows(ctx, query).await?;
    let rows = &rows_owned;

    let mut agents = Vec::new();
    for row in rows {
        let Some(agent_json) = row
            .get("agent_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
        else {
            continue;
        };
        let column = |key: &str| row.get(key).and_then(Value::as_str).unwrap_or("");
        let inner_str = |key: &str| agent_json.get(key).and_then(Value::as_str).unwrap_or("");
        let id = {
            let value = column("agent_id");
            if value.is_empty() {
                inner_str("id").to_string()
            } else {
                value.to_string()
            }
        };
        if id.is_empty() {
            continue;
        }
        let thread_id = {
            let value = column("thread_id");
            if value.is_empty() {
                match agent_json.get("threadId") {
                    Some(Value::String(text)) if !text.is_empty() => Some(text.clone()),
                    _ => None,
                }
            } else {
                Some(value.to_string())
            }
        };
        let model = {
            let value = column("model");
            if value.is_empty() {
                inner_str("model").to_string()
            } else {
                value.to_string()
            }
        };
        let updated_at: Value = match agent_json.get("updatedAt") {
            Some(value) if !value.is_null() => value.clone(),
            _ => {
                let value = column("updated_at");
                if value.is_empty() {
                    Value::Null
                } else {
                    json!(value)
                }
            }
        };
        let notifications = agent_json
            .get("notifications")
            .and_then(Value::as_bool)
            .unwrap_or(true);
        let provider = {
            let value = inner_str("provider");
            if value.is_empty() {
                "opencode".to_string()
            } else {
                truncate_chars(value, 64)
            }
        };
        let mut bot = json!({
            "id": id,
            "provider": provider,
            "name": truncate_chars(non_empty(inner_str("name"), &id), 80),
            "title": truncate_chars(inner_str("title"), 120),
            "description": truncate_chars(inner_str("description"), 2_000),
            "notifications": notifications,
            "model": truncate_chars(&model, 160),
            "reasoningEffort": non_empty(inner_str("reasoningEffort"), "medium"),
            "threadId": thread_id,
            "workspacePath": truncate_chars(inner_str("workspacePath"), 512),
            "preview": truncate_chars(inner_str("preview"), 4_096),
            "updatedAt": updated_at,
            "avatarSeed": non_empty(inner_str("avatarSeed"), &id),
            "avatarHue": agent_json.get("avatarHue").cloned().unwrap_or(Value::Null),
            "avatarUrl": agent_json.get("avatarUrl").cloned().unwrap_or(Value::Null),
        });
        // Carry only the typed browser choice through the summary projection.
        // Duplication consumes the profile ID; never pass raw agent JSON through.
        if let Some(profile_id) = agent_json
            .get("browserProfileId")
            .and_then(Value::as_str)
            .filter(|id| {
                id.len() == 32
                    && id
                        .bytes()
                        .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
            })
        {
            bot["browserProfileId"] = json!(profile_id);
        }
        agents.push(AgentRow {
            id,
            thread_id: bot
                .get("threadId")
                .and_then(Value::as_str)
                .map(str::to_string),
            bot,
        });
    }
    Ok(agents)
}

pub const PAGE_ORDER_KEY: &str = "COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id";

pub const PAGE_ORDER_KEY_DESC: &str = "COALESCE(group_start, created_at) DESC, COALESCE(group_first, ordinal) DESC, COALESCE(group_id, '') DESC, COALESCE(turn_rank, 0) DESC, created_at DESC, ordinal DESC, message_id DESC";

pub const PAGE_VISIBLE_FILTER: &str = "author IN ('user', 'assistant', 'agent') AND message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought' AND COALESCE(json_extract(message_json, '$.text'), '') <> ''";

// Keep the same read boundary as Go 0.3. Timeline cards may be displayed
// without being valid first-unread anchors in the mobile client.
pub const READ_VISIBLE_FILTER: &str = "author IN ('assistant', 'agent')
    AND message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought'
    AND COALESCE(json_extract(message_json, '$.text'), '') <> ''
    AND COALESCE(item_type, '') NOT IN (
        'commentary', 'plan', 'subagents', 'memory-changes', 'plan-continuation',
        'no-answer-notice', 'instructions-change', 'routine_quiet_answer',
        'agent_attachment', 'agent-exchange', 'context-reset')
    AND COALESCE(item_type, '') NOT LIKE 'visual-reply:%'
    AND COALESCE(item_type, '') NOT LIKE 'skill-event:%'
    AND COALESCE(item_type, '') NOT LIKE 'routine-event:%'
    AND COALESCE(item_type, '') NOT LIKE 'routine-run-event:%'
    AND COALESCE(item_type, '') NOT LIKE 'hosted-site-event:%'
    AND COALESCE(item_type, '') NOT LIKE 'marketplace-suggestion:%'
    AND COALESCE(item_type, '') NOT LIKE 'setting-link:%'
    AND COALESCE(item_type, '') NOT LIKE 'model-switch:%'
    AND COALESCE(item_type, '') NOT LIKE 'sign-in-failure:%'";

pub const PAGE_COLUMNS: &str =
    "message_id, turn_id, author, status, created_at, ordinal, group_start, group_first, group_id, turn_rank, message_json";

pub async fn update_agent_runtime(
    ctx: &Ctx,
    agent_id: &str,
    provider: &str,
    model: &str,
    effort: Option<&str>,
) -> Result<(), RpcError> {
    let effort_sql = match effort {
        Some(effort) => format!(", '$.reasoningEffort', {}", sql_lit(effort)),
        None => String::new(),
    };
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agents SET \n\
           model = {model},\n\
           agent_json = json_set(agent_json, '$.model', {model}, '$.provider', {provider}{effort}),\n\
           updated_at = {now}\n\
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        model = sql_lit(model),
        provider = sql_lit(provider),
        effort = effort_sql,
        now = sql_lit(&now_rfc3339()),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: agent runtime update failed");
        return Err(RpcError::host_error("cannot update the agent model"));
    }
    Ok(())
}

pub async fn mark_conversation_read(
    ctx: &Ctx,
    agent_id: &str,
    through: Option<&str>,
    read: bool,
) -> Result<Value, RpcError> {
    let Some(thread_id) = resolve_thread(ctx, agent_id).await? else {
        return Ok(empty_read_state(Value::Null));
    };
    let tid = sql_lit(&thread_id);
    if !read {
        let _ = sqlite_exec(
            ctx,
            &format!("DELETE FROM projection_thread_reads WHERE thread_id = {tid};"),
        )
        .await;
        return Ok(crate::threads::conversation_read_state(ctx, &thread_id).await);
    }
    let through_id = match through {
        Some(id) => id.to_string(),
        None => {
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT message_id FROM projection_thread_messages                      WHERE thread_id = {tid} ORDER BY ordinal DESC LIMIT 1;"
                ),
            )
            .await
            .unwrap_or_default();
            rows.first()
                .and_then(|row| row.get("message_id"))
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string()
        }
    };
    let member = {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COALESCE(                   (SELECT member_id FROM projection_thread_reads WHERE thread_id = {tid} LIMIT 1),                   (SELECT json_extract(message_json, '$.senderMember.id') FROM projection_thread_messages                      WHERE thread_id = {tid} AND json_extract(message_json, '$.senderMember.id') IS NOT NULL                      ORDER BY ordinal DESC LIMIT 1),                   'local') AS member;"
            ),
        )
        .await
        .unwrap_or_default();
        rows.first()
            .and_then(|row| row.get("member"))
            .and_then(Value::as_str)
            .unwrap_or("local")
            .to_string()
    };
    if through_id.is_empty() {
        return Ok(crate::threads::conversation_read_state(ctx, &thread_id).await);
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_thread_reads (thread_id, member_id, through_message_id, updated_at) \n\
         SELECT {tid}, {member}, {through}, {now} \n\
         WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = {tid}) \n\
         ON CONFLICT(thread_id, member_id) DO UPDATE SET \n\
           through_message_id = excluded.through_message_id, updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        tid = tid,
        member = sql_lit(&member),
        through = sql_lit(&through_id),
        now = sql_lit(&now_rfc3339()),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: conversation read write failed");
    }
    Ok(crate::threads::conversation_read_state(ctx, &thread_id).await)
}

pub struct ThreadMeta {
    pub revision: u64,
    pub active_turn_id: Option<String>,
}

pub async fn load_thread_meta(ctx: &Ctx, agent_id: &str, thread_id: &str) -> ThreadMeta {
    let query = format!(
        "SELECT last_event_sequence, active_turn_id FROM projection_threads \
         WHERE thread_id = {} AND agent_id = {} LIMIT 1;",
        sql_lit(thread_id),
        sql_lit(agent_id)
    );
    match sqlite_json_rows(ctx, &query).await {
        Ok(rows) => {
            let Some(row) = rows.first() else {
                return ThreadMeta {
                    revision: 0,
                    active_turn_id: None,
                };
            };
            ThreadMeta {
                revision: row
                    .get("last_event_sequence")
                    .and_then(Value::as_u64)
                    .unwrap_or(0),
                active_turn_id: row
                    .get("active_turn_id")
                    .and_then(Value::as_str)
                    .filter(|value| !value.is_empty() && is_identifier(value))
                    .map(str::to_string),
            }
        }
        Err(_) => ThreadMeta {
            revision: 0,
            active_turn_id: None,
        },
    }
}

pub fn project_message_row(row: &Value) -> Option<(Value, Option<String>)> {
    let message_id = row.get("message_id").and_then(Value::as_str).unwrap_or("");
    if message_id.is_empty() || message_id.contains(":thought") {
        return None;
    }
    let author = match row.get("author").and_then(Value::as_str) {
        Some("user") => "user",
        Some("assistant") => "assistant",
        Some("agent") => "agent",
        _ => return None,
    };
    let parsed: Value = row
        .get("message_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok())
        .unwrap_or(Value::Null);
    let text = truncate_chars(
        parsed.get("text").and_then(Value::as_str).unwrap_or(""),
        50_000,
    );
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
        truncate_chars(created_raw, 160)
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
    let reply_to = parsed
        .get("replyToMessageId")
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string);
    Some((message, reply_to))
}

pub async fn load_conversation_for_thread(
    ctx: &Ctx,
    agent_id: &str,
    thread_id: &str,
) -> Result<Value, RpcError> {
    let meta = load_thread_meta(ctx, agent_id, thread_id).await;
    let query = format!(
        "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
         WHERE thread_id = {} AND {PAGE_VISIBLE_FILTER} \
         ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT 500;",
        sql_lit(thread_id)
    );
    let rows = sqlite_json_rows(ctx, &query).await?;

    let mut newest_first: Vec<Value> = Vec::new();
    let mut chars: usize = 0;
    for row in &rows {
        if newest_first.len() >= 100 || chars > 1_200_000 {
            break;
        }
        let Some((message, _)) = project_message_row(row) else {
            continue;
        };
        chars += message
            .get("text")
            .and_then(Value::as_str)
            .map(|t| t.chars().count())
            .unwrap_or(0);
        newest_first.push(message);
    }
    newest_first.reverse();
    let read_state = crate::threads::conversation_read_state(ctx, thread_id).await;
    Ok(json!({
        "botId": agent_id,
        "threadId": thread_id,
        "activeTurnId": meta.active_turn_id,
        "revision": meta.revision,
        "messages": newest_first,
        "readState": read_state,
    }))
}

pub fn row_key_tuple(row: &Value) -> String {
    let created = row.get("created_at").and_then(Value::as_str).unwrap_or("");
    let group_start = row
        .get("group_start")
        .and_then(Value::as_str)
        .filter(|v| !v.is_empty())
        .unwrap_or(created);
    let ordinal = row.get("ordinal").and_then(Value::as_i64).unwrap_or(0);
    let group_first = row
        .get("group_first")
        .and_then(Value::as_i64)
        .unwrap_or(ordinal);
    let group_id = row.get("group_id").and_then(Value::as_str).unwrap_or("");
    let turn_rank = row.get("turn_rank").and_then(Value::as_i64).unwrap_or(0);
    let message_id = row.get("message_id").and_then(Value::as_str).unwrap_or("");
    format!(
        "({}, {}, {}, {}, {}, {}, {})",
        sql_lit(group_start),
        group_first,
        sql_lit(group_id),
        turn_rank,
        sql_lit(created),
        ordinal,
        sql_lit(message_id)
    )
}

pub async fn fetch_message_row(
    ctx: &Ctx,
    thread_id: &str,
    message_id: &str,
) -> Result<Option<Value>, RpcError> {
    let query = format!(
        "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
         WHERE thread_id = {} AND message_id = {} LIMIT 1;",
        sql_lit(thread_id),
        sql_lit(message_id)
    );
    let rows = sqlite_json_rows(ctx, &query).await?;
    Ok(rows.into_iter().next())
}

pub async fn load_conversation_page(
    ctx: &Ctx,
    agent_id: &str,
    query: &[(String, String)],
) -> Result<Value, RpcError> {
    let (anchor, limit) = parse_page_params(query)?;
    let Some(thread_id) = resolve_thread(ctx, agent_id).await? else {
        let meta = ThreadMeta {
            revision: 0,
            active_turn_id: None,
        };
        return Ok(empty_conversation_page(agent_id, None, &meta));
    };
    let meta = load_thread_meta(ctx, agent_id, &thread_id).await;
    let tid = sql_lit(&thread_id);

    // Raw rows in chronological order for the requested window.
    let chrono_rows: Vec<Value> = match anchor {
        PageAnchor::Latest => {
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            rows.into_iter().take(limit).rev().collect()
        }
        PageAnchor::Before(cursor) => {
            let Some(cursor_row) = fetch_message_row(ctx, &thread_id, &cursor).await? else {
                return Err(invalid_request("invalid conversation page cursor"));
            };
            let key = row_key_tuple(&cursor_row);
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     AND ({PAGE_ORDER_KEY}) < ({key}) \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            rows.into_iter().take(limit).rev().collect()
        }
        PageAnchor::Around(message_id) => {
            let Some(anchor_row) = fetch_message_row(ctx, &thread_id, &message_id).await? else {
                return Ok(empty_conversation_page(agent_id, Some(&thread_id), &meta));
            };
            let key = row_key_tuple(&anchor_row);
            let newer = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     AND ({PAGE_ORDER_KEY}) >= ({key}) \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            let older = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     AND ({PAGE_ORDER_KEY}) < ({key}) \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            let older_take = older.len().min(limit / 2);
            let room = limit.saturating_sub(older_take);
            let mut out: Vec<Value> = older.into_iter().take(older_take).rev().collect();
            out.extend(newer.into_iter().rev().take(room));
            out
        }
    };

    // Project (same keys as `conversation`), keeping the raw row of the
    // oldest projected message for the hasOlder probe below.
    let mut projected: Vec<(Value, Value, Option<String>)> = Vec::new();
    for row in &chrono_rows {
        if let Some((message, reply_to)) = project_message_row(row) {
            projected.push((row.clone(), message, reply_to));
        }
    }
    // Frame-size guard mirroring the conversation route: drop the oldest
    // messages while the page text exceeds ~1.2 M chars.
    let mut total_chars: usize = projected
        .iter()
        .map(|(_, m, _)| {
            m.get("text")
                .and_then(Value::as_str)
                .map(|t| t.chars().count())
                .unwrap_or(0)
        })
        .sum();
    while projected.len() > 1 && total_chars > 1_200_000 {
        let (_, dropped, _) = projected.remove(0);
        total_chars = total_chars.saturating_sub(
            dropped
                .get("text")
                .and_then(Value::as_str)
                .map(|t| t.chars().count())
                .unwrap_or(0),
        );
    }

    let messages: Vec<Value> = projected.iter().map(|(_, m, _)| m.clone()).collect();
    let page_ids: Vec<String> = messages
        .iter()
        .filter_map(|m| m.get("id").and_then(Value::as_str).map(str::to_string))
        .collect();

    // references: reply targets that are not themselves on the page.
    let mut references = serde_json::Map::new();
    let mut wanted: Vec<String> = Vec::new();
    for (_, _, reply_to) in &projected {
        if let Some(target) = reply_to {
            if !page_ids.contains(target) && !wanted.contains(target) {
                wanted.push(target.clone());
            }
        }
    }
    if !wanted.is_empty() {
        let list = wanted
            .iter()
            .map(|id| sql_lit(id))
            .collect::<Vec<_>>()
            .join(", ");
        if let Ok(rows) = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                 WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                 AND message_id IN ({list});"
            ),
        )
        .await
        {
            for row in &rows {
                if let Some((message, _)) = project_message_row(row) {
                    if let Some(id) = message.get("id").and_then(Value::as_str) {
                        references.insert(id.to_string(), message);
                    }
                }
            }
        }
    }

    // pageInfo: is there any visible message older than the page start?
    let mut has_older = false;
    let mut older_cursor: Value = Value::Null;
    if let Some((oldest_raw, oldest_message, _)) = projected.first() {
        let key = row_key_tuple(oldest_raw);
        if let Ok(rows) = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT 1 AS one FROM projection_thread_messages \
                 WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                 AND ({PAGE_ORDER_KEY}) < ({key}) LIMIT 1;"
            ),
        )
        .await
        {
            has_older = !rows.is_empty();
        }
        if has_older {
            older_cursor = oldest_message
                .get("id")
                .and_then(Value::as_str)
                .map(|id| json!(id))
                .unwrap_or(Value::Null);
        }
    }

    // An older page's last message is not the user's read cursor.
    let read_state = crate::threads::conversation_read_state(ctx, &thread_id).await;
    Ok(json!({
        "botId": agent_id,
        "threadId": thread_id,
        "activeTurnId": meta.active_turn_id,
        "revision": meta.revision,
        "messages": messages,
        "references": Value::Object(references),
        "pageInfo": {"hasOlder": has_older, "olderCursor": older_cursor},
        "readState": read_state,
    }))
}

pub const UI_STATE_FILE: &str = "openbot-rust-ui-state.json";

pub const NOTIFICATION_LEVELS: [&str; 3] = ["all", "needs-me", "nothing"];

pub fn invalid_request(message: &str) -> RpcError {
    RpcError::new("invalid_request", message, 400)
}

pub fn ui_state_path(ctx: &Ctx) -> PathBuf {
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join(UI_STATE_FILE)
}

pub fn default_ui_state() -> Value {
    json!({
        "version": 1,
        "hiddenAgents": [],
        "agentColors": [],
        "notificationLevels": {"server": null, "agents": []},
        "sidebarPins": {"items": [], "folderItems": [], "updatedAt": null},
        "sidebarLayout": {
            "revision": 0,
            "sections": [],
            "order": ["people", "unassigned"],
            "agentAssignments": {},
            "agentOrder": [],
        },
    })
}

pub fn load_ui_state(ctx: &Ctx) -> Value {
    let path = ui_state_path(ctx);
    let text = match std::fs::read_to_string(&path) {
        Ok(text) => text,
        Err(_) => return default_ui_state(),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => {
            let mut state = default_ui_state();
            if let (Some(dst), Some(src)) = (state.as_object_mut(), value.as_object()) {
                for (key, val) in src {
                    dst.insert(key.clone(), val.clone());
                }
            }
            state
        }
        _ => {
            eprintln!("rpc: ui state unreadable; using defaults");
            default_ui_state()
        }
    }
}

/// Serialises UI-state writes process-wide (one file per user-data
/// root; the lock is keyed by path like the settings sections).
fn ui_state_lock(path: &Path) -> Arc<tokio::sync::Mutex<()>> {
    static LOCKS: std::sync::OnceLock<
        std::sync::Mutex<HashMap<PathBuf, Arc<tokio::sync::Mutex<()>>>>,
    > = std::sync::OnceLock::new();
    let locks = LOCKS.get_or_init(|| std::sync::Mutex::new(HashMap::new()));
    let mut guard = locks.lock().unwrap_or_else(|e| e.into_inner());
    if guard.len() > 64 {
        guard.retain(|_, lock| Arc::strong_count(lock) > 1);
    }
    guard
        .entry(path.to_path_buf())
        .or_insert_with(|| Arc::new(tokio::sync::Mutex::new(())))
        .clone()
}

pub fn save_ui_state(ctx: &Ctx, state: &Value) -> Result<(), RpcError> {
    let path = ui_state_path(ctx);
    let text =
        serde_json::to_string(state).map_err(|_| RpcError::host_error("ui state unavailable"))?;
    // Shared atomic write: the old fixed `<path>.json.tmp` name let
    // concurrent saves clobber each other and a planted symlink
    // redirect the write.
    crate::settings::atomic_write(&path, text.as_bytes(), 0o600).map_err(|_| {
        eprintln!("rpc: ui state save failed");
        RpcError::host_error("ui state unavailable")
    })
}

/// Serialised read-modify-write of the UI state: load, mutate, save
/// under the per-file lock with the IO on blocking threads, so two
/// concurrent layout/colour updates cannot lose each other (the
/// load -> mutate -> `save_ui_state` sequence is not atomic on its
/// own). Async callers should prefer this over the pair.
pub async fn mutate_ui_state<F>(ctx: &Ctx, f: F) -> Result<Value, RpcError>
where
    F: FnOnce(&mut Value) -> Result<(), RpcError>,
{
    let path = ui_state_path(ctx);
    let lock = ui_state_lock(&path);
    let _guard = lock.lock().await;
    let ctx_owned = ctx.clone();
    let mut state = tokio::task::spawn_blocking(move || load_ui_state(&ctx_owned))
        .await
        .map_err(|_| RpcError::host_error("ui state unavailable"))?;
    f(&mut state)?;
    let ctx_owned = ctx.clone();
    let to_save = state.clone();
    tokio::task::spawn_blocking(move || save_ui_state(&ctx_owned, &to_save))
        .await
        .map_err(|_| RpcError::host_error("ui state unavailable"))??;
    Ok(state)
}

pub fn valid_state_id(value: &str) -> bool {
    !value.is_empty()
        && value.chars().count() <= 128
        && value.chars().all(|c| !c.is_control() && !c.is_whitespace())
}

pub fn body_id(body: &Value, key: &str) -> Option<String> {
    let value = body.get(key)?.as_str()?;
    if valid_state_id(value) {
        Some(value.to_string())
    } else {
        None
    }
}

pub fn valid_color(value: &str) -> bool {
    value.len() == 7
        && value.starts_with('#')
        && value[1..]
            .chars()
            .all(|c| c.is_ascii_digit() || ('a'..='f').contains(&c))
}

pub async fn load_channels(ctx: &Ctx) -> Result<Value, RpcError> {
    let tables = crate::threads::existing_tables(
        ctx,
        &[
            "projection_channels",
            "projection_channel_messages",
            "projection_channel_tasks",
            "projection_channel_reads",
        ],
    )
    .await;
    if !crate::threads::has_table(&tables, "projection_channels") {
        return Ok(Value::Array(Vec::new()));
    }
    let has_messages = crate::threads::has_table(&tables, "projection_channel_messages");
    let has_reads = crate::threads::has_table(&tables, "projection_channel_reads");
    let has_tasks = crate::threads::has_table(&tables, "projection_channel_tasks");
    let rows = sqlite_json_rows(
        ctx,
        if has_messages {
            "SELECT c.channel_id AS channel_id, c.channel_json AS channel_json, \
             (SELECT m.message_json FROM projection_channel_messages AS m \
              WHERE m.channel_id = c.channel_id \
                AND (instr(m.message_json, '\"deleted\"') = 0 \
                  OR json_extract(m.message_json, '$.deleted') IS NOT 1) \
                AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'plan' \
                AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'subagents' \
                AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'commentary' \
              ORDER BY m.sequence DESC, m.message_id DESC LIMIT 1) AS latest_json \
             FROM projection_channels AS c ORDER BY c.channel_id ASC LIMIT 500;"
        } else {
            "SELECT channel_id, channel_json FROM projection_channels \
             ORDER BY channel_id ASC LIMIT 500;"
        },
    )
    .await?;
    let unread = if has_messages && has_reads {
        channel_unread_counts(ctx).await?
    } else {
        HashMap::new()
    };
    let running = if has_tasks {
        channel_running_tasks(ctx).await?
    } else {
        HashMap::new()
    };
    let mut out = Vec::new();
    for row in &rows {
        let Some(parsed) = row
            .get("channel_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
        else {
            continue;
        };
        let id = row
            .get("channel_id")
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))
            .or_else(|| {
                parsed
                    .get("id")
                    .and_then(Value::as_str)
                    .filter(|s| valid_state_id(s))
            });
        let Some(id) = id else {
            continue;
        };
        let members: Vec<Value> = parsed
            .get("members")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .take(500)
                    .filter_map(|m| {
                        m.get("agentId")
                            .and_then(Value::as_str)
                            .filter(|s| valid_state_id(s))
                            .map(|a| json!({"agentId": a}))
                    })
                    .collect()
            })
            .unwrap_or_default();
        let lead_agent_id: Value = match parsed.get("leadAgentId") {
            Some(Value::String(s)) if valid_state_id(s) => json!(s),
            _ => Value::Null,
        };
        let created_at = parsed
            .get("createdAt")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(|s| truncate_chars(s, 80))
            .unwrap_or_else(|| "1970-01-01T00:00:00Z".to_string());
        out.push(json!({
            "id": id,
            "name": truncate_chars(parsed.get("name").and_then(Value::as_str).unwrap_or(""), 80),
            "title": truncate_chars(parsed.get("title").and_then(Value::as_str).unwrap_or(""), 120),
            "instructions": truncate_chars(
                parsed.get("instructions").and_then(Value::as_str).unwrap_or(""),
                2_000,
            ),
            "members": members,
            "leadAgentId": lead_agent_id,
            "archived": parsed.get("archived").and_then(Value::as_bool).unwrap_or(false),
            "revision": parsed.get("revision").and_then(Value::as_u64).unwrap_or(0),
            "createdAt": created_at,
            "unreadCount": unread.get(id).copied().unwrap_or(0),
            "activeTasks": running.get(id).copied().unwrap_or(0),
            "lastMessage": channel_preview(
                row.get("latest_json")
                    .and_then(Value::as_str)
                    .and_then(|text| serde_json::from_str::<Value>(text).ok())
                    .as_ref(),
            ),
        }));
    }
    Ok(Value::Array(out))
}

pub fn remote_capabilities() -> Value {
    json!({
        "ready": false,
        "platform": "linux",
        "unattended": false,
        "runtime": "sunshine-moonlight",
        "protocolVersion": 2,
        "displays": [],
        "selectedDisplayId": Value::Null,
        "activeSessions": 0,
        "maxSessions": 1,
    })
}

pub fn acp_model_entries(ctx: &Ctx) -> Vec<(String, String)> {
    let models = ctx.acp.models();
    let list: Vec<Value> = match &models {
        Value::Array(items) => items.clone(),
        Value::Object(map) => map
            .get("availableModels")
            .and_then(Value::as_array)
            .or_else(|| map.get("models").and_then(Value::as_array))
            .cloned()
            .unwrap_or_default(),
        _ => Vec::new(),
    };
    let mut out = Vec::new();
    for entry in &list {
        let Some(raw_id) = entry
            .get("modelId")
            .and_then(Value::as_str)
            .or_else(|| entry.get("id").and_then(Value::as_str))
            .or_else(|| entry.get("model").and_then(Value::as_str))
            .filter(|s| !s.is_empty())
        else {
            continue;
        };
        let id = truncate_chars(raw_id, 160);
        let name = entry
            .get("name")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(|s| truncate_chars(s, 160))
            .unwrap_or_else(|| id.clone());
        out.push((id, name));
        if out.len() >= 1000 {
            break;
        }
    }
    out
}

pub async fn models_provider(ctx: &Ctx) -> String {
    match load_agents(ctx).await {
        Ok(rows) => rows
            .first()
            .and_then(|row| row.bot.get("provider"))
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))
            .map(|s| truncate_chars(s, 64))
            .unwrap_or_else(|| "opencode".to_string()),
        Err(_) => "opencode".to_string(),
    }
}

pub async fn agent_models(ctx: &Ctx) -> Value {
    let provider = models_provider(ctx).await;
    Value::Array(
        acp_model_entries(ctx)
            .iter()
            .map(|(id, name)| {
                json!({
                    "provider": provider,
                    "id": id,
                    "name": name,
                    "description": "",
                    "defaultReasoningEffort": "medium",
                    "supportedReasoningEfforts": ["medium"],
                })
            })
            .collect(),
    )
}

pub static UUID_COUNTER: AtomicU64 = AtomicU64::new(0);

/// Fill `buf` from the OS RNG (`/dev/urandom`, the same source signal.rs
/// uses for its nonces; no rand/getrandom dependency in this crate).
/// Returns false when the OS source is unavailable, leaving `buf` untouched
/// so callers can fall back instead of failing an id allocation.
pub fn os_random_bytes(buf: &mut [u8]) -> bool {
    use std::io::Read;
    match std::fs::File::open("/dev/urandom") {
        Ok(mut file) => file.read_exact(buf).is_ok(),
        Err(_) => false,
    }
}

/// The one UUID generator for the workspace (CR-022): version-4 layout over
/// OS-random bytes. Ids minted here double as unguessable handles (file
/// transfers, request ids), so predictability matters, not just uniqueness.
/// Only if `/dev/urandom` is unavailable does it degrade to the old
/// time/pid/counter xorshift rather than panicking in an id allocation.
pub fn new_uuid() -> String {
    let mut bytes = [0u8; 16];
    if !os_random_bytes(&mut bytes) {
        fn next_rand(mut x: u64) -> u64 {
            x ^= x >> 12;
            x ^= x << 25;
            x ^= x >> 27;
            x.wrapping_mul(0x2545_F491_4F6C_DD1D)
        }
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| (d.as_secs() ^ d.subsec_nanos() as u64).wrapping_mul(1_000_000_007))
            .unwrap_or(0x9E37_79B9_7F4A_7C15);
        let seed = nanos
            ^ ((std::process::id() as u64) << 32)
            ^ UUID_COUNTER
                .fetch_add(1, Ordering::SeqCst)
                .wrapping_mul(0x9E37_79B9_7F4A_7C15);
        let a = next_rand(seed);
        let b = next_rand(a ^ 0xA076_1D64_78BD_642F);
        bytes[..8].copy_from_slice(&a.to_be_bytes());
        bytes[8..].copy_from_slice(&b.to_be_bytes());
    }
    // Version-4 layout: version nibble in group 3, variant bits in group 4.
    bytes[6] = (bytes[6] & 0x0F) | 0x40;
    bytes[8] = (bytes[8] & 0x3F) | 0x80;
    format!(
        "{:02x}{:02x}{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}{:02x}{:02x}{:02x}{:02x}",
        bytes[0], bytes[1], bytes[2], bytes[3], bytes[4], bytes[5], bytes[6], bytes[7],
        bytes[8], bytes[9], bytes[10], bytes[11], bytes[12], bytes[13], bytes[14], bytes[15]
    )
}

pub fn now_rfc3339() -> String {
    let secs = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|dur| dur.as_secs() as i64)
        .unwrap_or(0);
    let days = secs.div_euclid(86_400);
    let day_secs = secs.rem_euclid(86_400);
    let (hour, minute, second) = (day_secs / 3_600, (day_secs % 3_600) / 60, day_secs % 60);
    // Civil-from-days (Howard Hinnant's algorithm), euclid division keeps
    // negative inputs safe.
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1_460 + doe / 36_524 - doe / 146_096) / 365;
    let mut year = yoe + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    if month <= 2 {
        year += 1;
    }
    format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}Z")
}

pub fn now_rfc3339_millis() -> String {
    let dur = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default();
    let base = now_rfc3339();
    // `now_rfc3339` ends with `Z` and has no fractional part; splice the
    // millisecond field in before it.
    match base.strip_suffix('Z') {
        Some(stem) => format!("{stem}.{:03}Z", dur.subsec_millis()),
        None => base,
    }
}

pub fn user_data_dir() -> PathBuf {
    if let Ok(v) = std::env::var("OPENBOT_HEADLESS_USER_DATA") {
        if !v.is_empty() {
            return PathBuf::from(v);
        }
    }
    let home = std::env::var("HOME").unwrap_or_else(|_| "/var/lib/openbot".to_string());
    PathBuf::from(home).join(".config/OpenBot")
}

// ---------------------------------------------------------------------------
// Shared helpers moved from `openbot-rpc/src/rpc.rs` in the crate split
// (2026-12-08): the core needs them, and the core cannot depend on the
// dispatcher crate, so they live here and `openbot-rpc` uses them via
// `openbot_core::*`.

// --- Event sequence / send lock ---

static EVENT_SEQUENCE: AtomicU64 = AtomicU64::new(1);

/// Orders sequence allocation with the actual channel send: two tasks that
/// allocate concurrently could otherwise put frame N+1 on the wire before N,
/// which the client treats as a fatal stream gap.
static EVENT_SEND_LOCK: std::sync::OnceLock<tokio::sync::Mutex<()>> = std::sync::OnceLock::new();

/// Allocate the next contiguous events-channel `sequence` (starts at 1 for
/// the first frame of this process, matching a fresh peer `lastEventSequence`
/// of 0; the client errors on any gap, so sequences are never skipped).
pub fn next_event_sequence() -> u64 {
    EVENT_SEQUENCE.fetch_add(1, Ordering::SeqCst)
}

pub fn event_send_lock() -> &'static tokio::sync::Mutex<()> {
    EVENT_SEND_LOCK.get_or_init(|| tokio::sync::Mutex::new(()))
}

/// Build one events frame, allocating its sequence. Callers must hold
/// [`event_send_lock`] across allocation *and* the actual send, or a
/// concurrent producer can put frame N+1 on the wire before N (the
/// client treats the gap as fatal). Prefer [`emit_event`], which does
/// both; direct callers that return frames for someone else to send
/// must allocate under the lock at minimum.
pub fn event_frame(payload: Value) -> Option<String> {
    let frame = json!({
        "version": 2,
        "type": "event",
        "sequence": next_event_sequence(),
        "payload": payload,
    });
    serde_json::to_string(&frame).ok()
}

/// Sequence carried by an events-channel frame, when it is an `event` frame.
pub fn event_frame_sequence(text: &str) -> Option<u64> {
    let value: Value = serde_json::from_str(text).ok()?;
    if value.get("type")?.as_str()? != "event" {
        return None;
    }
    value.get("sequence")?.as_u64()
}

/// The `event-reset` resync frame (same shape signal.rs sends for a fresh
/// peer): tells the client the next event it sees carries `next_sequence`,
/// so a gap the host knows about is signalled instead of fatal (CR-030).
pub fn event_reset_frame(next_sequence: u64) -> String {
    json!({
        "version": 2,
        "type": "event-reset",
        "nextSequence": next_sequence,
    })
    .to_string()
}

// --- Chat persistence rows ---

/// One attachment resolved from a draft id: the wire summary, the stored
/// path and its sha256 (for `projection_attachments`).
pub struct AttachmentRow {
    summary: Value,
    path: String,
    sha256: String,
}

pub struct SentChat {
    /// User message id (a queued delivery keeps the 202 receipt id).
    pub message_id: String,
    /// Turn uuid (`turn-started`/`turn-completed`, assistant id prefix).
    pub turn_id: String,
    pub delivery_id: String,
    pub agent_id: String,
    pub event_frames: Vec<(String, String)>,
}

pub struct AgentRow {
    pub id: String,
    pub thread_id: Option<String>,
    pub bot: Value,
}

pub struct PersistPrep {
    thread_exists: bool,
    base_seq: u64,
    sender_member: Option<Value>,
}

// --- Chat persistence ---

/// Best-effort pre-turn reads for persistence: whether the thread row
/// exists in `projection_threads` (the FK target), its current revision,
/// and the `senderMember` object of the latest user message in the thread
/// (reused verbatim so inserted rows mirror existing ones). Any failure
/// yields `thread_exists = false` and persistence is skipped.
pub async fn prepare_persist(ctx: &Ctx, thread_id: &str) -> PersistPrep {
    let escaped = sql_lit(thread_id);
    let query = format!(
        "SELECT (SELECT last_event_sequence FROM projection_threads WHERE thread_id = {escaped}) AS thread_seq, \
         (SELECT json_extract(message_json, '$.senderMember') FROM projection_thread_messages \
          WHERE thread_id = {escaped} AND author = 'user' \
          AND json_extract(message_json, '$.senderMember') IS NOT NULL \
          ORDER BY ordinal DESC LIMIT 1) AS sender_json;"
    );
    match sqlite_json_rows(ctx, &query).await {
        Ok(rows) => {
            let Some(row) = rows.first() else {
                return PersistPrep {
                    thread_exists: false,
                    base_seq: 0,
                    sender_member: None,
                };
            };
            let base_seq = row.get("thread_seq").and_then(Value::as_u64).unwrap_or(0);
            let thread_exists = row.get("thread_seq").is_some_and(Value::is_number);
            let sender_member = row
                .get("sender_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .filter(|value| {
                    value
                        .get("id")
                        .and_then(Value::as_str)
                        .is_some_and(is_identifier)
                        && value.get("name").and_then(Value::as_str).is_some()
                });
            PersistPrep {
                thread_exists,
                base_seq,
                sender_member,
            }
        }
        Err(_) => PersistPrep {
            thread_exists: false,
            base_seq: 0,
            sender_member: None,
        },
    }
}

/// writes (`owner_kind = 'thread-message'`, `owner_id = message_id`).
pub fn attachment_rows_sql(
    thread_id: &str,
    message_id: &str,
    created_at: &str,
    attachments: &[AttachmentRow],
) -> String {
    let tid = sql_lit(thread_id);
    let mid = sql_lit(message_id);
    let created = sql_lit(created_at);
    let mut out = String::new();
    for attachment in attachments {
        let Some(id) = attachment.summary.get("id").and_then(Value::as_str) else {
            continue;
        };
        if id.is_empty() {
            continue;
        }
        let name = attachment
            .summary
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("file");
        let mut meta = attachment.summary.clone();
        if let Some(map) = meta.as_object_mut() {
            map.insert("path".to_string(), json!(attachment.path));
            map.insert("sha256".to_string(), json!(attachment.sha256));
            map.insert("createdAt".to_string(), json!(created_at));
        }
        let meta_text = meta.to_string();
        out.push_str(&format!(
            "INSERT INTO projection_attachments                (attachment_id, owner_kind, owner_id, name, path, metadata_json, created_at, last_event_sequence)              SELECT {aid}, 'thread-message', {mid}, {name}, {path}, {meta}, {created},                (SELECT last_event_sequence FROM projection_thread_messages                  WHERE thread_id = {tid} AND message_id = {mid})              WHERE EXISTS (SELECT 1 FROM projection_thread_messages                  WHERE thread_id = {tid} AND message_id = {mid});\n",
            aid = sql_lit(id),
            mid = mid,
            name = sql_lit(name),
            path = sql_lit(&attachment.path),
            meta = sql_lit(&meta_text),
            created = created,
            tid = tid,
        ));
    }
    out
}

/// Persist the user message of a turn BEFORE the prompt runs. One
/// transaction: `ordinal`/`last_event_sequence` are computed by subqueries
/// inside the same `BEGIN IMMEDIATE`, and the insert only fires when the
/// FK target thread row exists. Message JSON mirrors existing user rows
/// (`id, author, source, text, senderMember, attachments, replyToMessageId,
/// delivery, createdAt, status, reactions, reaction, turnId`; item_type
/// NULL, status completed, delivery completed). Best-effort: failures are
/// logged generically and reported as `false`, never blocking chat.
/// One `projection_attachments` row per attachment, linked to the message and
/// carrying the row's `last_event_sequence` — the same shape the desktop app
// Flat signature mirrors the persist payload; a wrapper struct adds no clarity.
#[allow(clippy::too_many_arguments)]
pub async fn persist_turn_user(
    ctx: &Ctx,
    thread_id: &str,
    turn_id: &str,
    message_id: &str,
    delivery_id: &str,
    text: &str,
    created_at: &str,
    reply_to: Option<&str>,
    sender_member: Option<&Value>,
    attachments: &[AttachmentRow],
) -> Option<u64> {
    let summaries: Vec<Value> = attachments.iter().map(|a| a.summary.clone()).collect();
    let mut message = json!({
        "id": message_id,
        "author": "user",
        "source": "user",
        "text": text,
        "attachments": summaries,
        "replyToMessageId": reply_to,
        "delivery": {"id": delivery_id, "status": "completed", "position": Value::Null},
        "createdAt": created_at,
        "status": "completed",
        "reactions": [],
        "reaction": Value::Null,
        "turnId": turn_id,
    });
    if let Some(sender) = sender_member {
        // Insert after `text` to mirror the stored key order of user rows.
        if let Some(map) = message.as_object_mut() {
            let mut rebuilt = serde_json::Map::new();
            let keys: Vec<String> = map.keys().cloned().collect();
            for key in keys {
                let value = map.remove(&key).unwrap_or(Value::Null);
                rebuilt.insert(key.clone(), value);
                if key == "text" {
                    rebuilt.insert("senderMember".to_string(), sender.clone());
                }
            }
            *map = rebuilt;
        }
    }
    let message_json = match serde_json::to_string(&message) {
        Ok(text) => text,
        Err(_) => return None,
    };
    let tid = sql_lit(thread_id);
    let next_seq = "(SELECT COALESCE(MAX(s), 0) + 1 FROM (SELECT MAX(last_event_sequence) AS s FROM projection_threads UNION ALL SELECT MAX(last_event_sequence) FROM projection_thread_messages))";
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_thread_messages \
           (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, last_event_sequence, group_start, group_first, group_id, turn_rank) \
         SELECT {tid}, {mid}, {turn}, 'user', 'completed', NULL, {created}, \
           (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid}), \
           {body}, {seq}, {created}, \
           (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid}), \
           {group}, 0 \
         WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = {tid});\n\
         UPDATE projection_threads SET \
           last_event_sequence = COALESCE((SELECT last_event_sequence FROM projection_thread_messages \
                                           WHERE thread_id = {tid} AND message_id = {mid}), last_event_sequence), \
           updated_at = {created} \
         WHERE thread_id = {tid};\n\
         COMMIT;\n",
        tid = tid,
        mid = sql_lit(message_id),
        turn = sql_lit(turn_id),
        created = sql_lit(created_at),
        body = sql_lit(&message_json),
        seq = next_seq,
        group = sql_lit(&format!("turn:{turn_id}")),
    );
    let tail = format!(
        "SELECT last_event_sequence FROM projection_thread_messages \
         WHERE thread_id = {tid} AND message_id = {mid};",
        tid = tid,
        mid = sql_lit(message_id),
    );
    let seq = match sqlite_exec_with_tail(ctx, &script, &tail).await {
        Ok(Some(Value::Number(number))) => number.as_u64(),
        _ => {
            eprintln!("rpc: persist user message failed");
            return None;
        }
    };
    // Attachment rows in their own statements: a projection without the
    // attachments table still keeps the message.
    let rows_sql = attachment_rows_sql(thread_id, message_id, created_at, attachments);
    if !rows_sql.is_empty() {
        let script = format!("BEGIN IMMEDIATE;\n{rows_sql}COMMIT;\n");
        if sqlite_exec(ctx, &script).await.is_err() {
            eprintln!("rpc: persist attachments failed");
        }
    }
    seq
}

/// Persist the assistant answer AFTER the prompt completes, in one
/// transaction, and bump `projection_threads.last_event_sequence` (plus
/// `updated_at`, clearing `active_turn_id`) to the assistant row's
/// sequence so page/snapshot revisions move with the delta revision.
/// Message JSON mirrors existing `final_answer` rows minus the optional
/// `trace` object (commentary rows omit it too). Returns the assistant
/// row's `last_event_sequence` (the delta/invalidated revision).
#[allow(clippy::too_many_arguments)]
pub async fn persist_turn_assistant(
    ctx: &Ctx,
    thread_id: &str,
    turn_id: &str,
    message_id: &str,
    user_message_id: &str,
    text: &str,
    created_at: &str,
    user_created_at: &str,
    min_seq: u64,
) -> Option<u64> {
    let message = json!({
        "id": message_id,
        "turnId": turn_id,
        "author": "assistant",
        "text": text,
        "createdAt": created_at,
        "status": "completed",
        "itemType": "final_answer",
        "reactions": [],
        "reaction": Value::Null,
    });
    let message_json = serde_json::to_string(&message).ok()?;
    let tid = sql_lit(thread_id);
    let next_seq = format!(
        "(SELECT COALESCE(MAX(s), 0) + 1 FROM (SELECT MAX(last_event_sequence) AS s FROM projection_threads UNION ALL SELECT MAX(last_event_sequence) FROM projection_thread_messages UNION ALL SELECT {min_seq}))"
    );
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_thread_messages \
           (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, last_event_sequence, group_start, group_first, group_id, turn_rank) \
         SELECT {tid}, {mid}, {turn}, 'assistant', 'completed', 'final_answer', {created}, \
           (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid}), \
           {body}, {seq}, \
           COALESCE((SELECT group_start FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {user_mid}), {user_created}), \
           COALESCE((SELECT group_first FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {user_mid}), \
                    (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid})), \
           {group}, 3 \
         WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = {tid});\n\
         UPDATE projection_threads SET \
           last_event_sequence = COALESCE((SELECT last_event_sequence FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {mid}), last_event_sequence), \
           updated_at = {created}, active_turn_id = NULL \
         WHERE thread_id = {tid};\n\
         COMMIT;\n",
        tid = tid,
        mid = sql_lit(message_id),
        user_mid = sql_lit(user_message_id),
        turn = sql_lit(turn_id),
        created = sql_lit(created_at),
        user_created = sql_lit(user_created_at),
        body = sql_lit(&message_json),
        seq = next_seq,
        group = sql_lit(&format!("turn:{turn_id}")),
    );
    // The inserted row's sequence, read back on the same locked
    // connection right after the commit (this used to be a trailing
    // `SELECT` whose text the CLI printed to stdout).
    let tail = format!(
        "SELECT last_event_sequence FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {mid};",
        tid = tid,
        mid = sql_lit(message_id),
    );
    match sqlite_exec_with_tail(ctx, &script, &tail).await {
        Ok(Some(Value::Number(number))) => {
            let seq = number.as_u64();
            if seq.is_none() {
                eprintln!("rpc: persist assistant message failed");
            }
            seq
        }
        Ok(_) => {
            eprintln!("rpc: persist assistant message failed");
            None
        }
        Err(_) => {
            eprintln!("rpc: persist assistant message failed");
            None
        }
    }
}

// --- Routine / thread / conversation helpers ---

/// `RoutineRun` from `projection_routine_runs`.
pub fn routine_run_wire(row: &Value) -> Option<Value> {
    let id = row.get("run_id").and_then(Value::as_str)?;
    let mut run = json!({
        "id": id,
        "agentId": row.get("agent_id").cloned().unwrap_or(Value::Null),
        "botId": row.get("agent_id").cloned().unwrap_or(Value::Null),
        "routineId": row.get("routine_id").cloned().unwrap_or(Value::Null),
        "triggerId": row.get("trigger_id").cloned().filter(|v| !v.is_null()),
        "kind": row.get("run_kind").cloned().unwrap_or(Value::Null),
        "scheduledFor": row.get("scheduled_for").cloned().unwrap_or(Value::Null),
        "routineName": row.get("routine_name").cloned().unwrap_or(Value::Null),
        "instruction": row.get("instruction").cloned().unwrap_or(Value::Null),
        "status": row.get("status").cloned().unwrap_or(Value::Null),
        "error": row.get("error").cloned().unwrap_or(Value::Null),
        "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
        "updatedAt": row.get("updated_at").cloned().unwrap_or(Value::Null),
        "deliveryId": row.get("delivery_id").cloned().filter(|v| !v.is_null()),
    });
    let map = run.as_object_mut()?;
    if let Some(source) = row.get("run_source").and_then(Value::as_str) {
        map.insert("source".to_string(), json!(source));
    }
    if let Some(count) = row
        .get("missed_count")
        .and_then(Value::as_i64)
        .filter(|n| *n >= 1)
    {
        map.insert(
            "missed".to_string(),
            json!({
                "count": count,
                "until": row.get("missed_until").cloned().filter(|v| !v.is_null()),
            }),
        );
    }
    Some(run)
}

pub fn bounded_text(body: &Value, key: &str, max: usize) -> Option<String> {
    body.get(key)
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|text| !text.is_empty() && text.chars().count() <= max)
        .map(str::to_string)
}

pub fn empty_read_state(through: Value) -> Value {
    json!({
        "unreadCount": 0,
        "firstUnreadMessageId": Value::Null,
        "throughMessageId": through,
    })
}

/// Resolve agent -> thread id. `Ok(None)` = agent has no thread;
/// unknown agent is a 404 (mirrors `requireListedAgent`).
pub async fn resolve_thread(ctx: &Ctx, agent_id: &str) -> Result<Option<String>, RpcError> {
    let agents = load_agents(ctx).await?;
    let Some(agent) = agents.iter().find(|row| row.id == agent_id) else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    Ok(agent.thread_id.clone().filter(|value| !value.is_empty()))
}

pub enum PageAnchor {
    Latest,
    Before(String),
    Around(String),
}

/// Parse `before`/`around`/`limit` query params exactly like the Bun
/// handler (`pageAnchor`/`pageLimit`, request-helpers.ts:633-650):
/// both anchors at once is a 400, limit defaults to 50 and must be 1..=100.
pub fn parse_page_params(query: &[(String, String)]) -> Result<(PageAnchor, usize), RpcError> {
    let get = |key: &str| -> Option<String> {
        query
            .iter()
            .find(|(k, _)| k == key)
            .map(|(_, v)| v.clone())
            .filter(|v| !v.is_empty())
    };
    let before = get("before");
    let around = get("around");
    if before.is_some() && around.is_some() {
        return Err(invalid_request("choose one conversation page anchor"));
    }
    let anchor = match (before, around) {
        (Some(cursor), None) => PageAnchor::Before(cursor),
        (None, Some(message_id)) => PageAnchor::Around(message_id),
        _ => PageAnchor::Latest,
    };
    let limit = match get("limit") {
        None => 50,
        Some(raw) => {
            let value: usize = raw
                .parse()
                .map_err(|_| invalid_request("conversation page limit is invalid"))?;
            if !(1..=100).contains(&value) {
                return Err(invalid_request("conversation page limit is invalid"));
            }
            value
        }
    };
    Ok((anchor, limit))
}

pub fn empty_conversation_page(
    agent_id: &str,
    thread_id: Option<&str>,
    meta: &ThreadMeta,
) -> Value {
    json!({
        "botId": agent_id,
        "threadId": thread_id,
        "activeTurnId": meta.active_turn_id,
        "revision": meta.revision,
        "messages": [],
        "references": {},
        "pageInfo": {"hasOlder": false, "olderCursor": Value::Null},
        "readState": empty_read_state(Value::Null),
    })
}

// --- Channel helpers ---

/// Unread messages per channel, mirroring the Bun store's `UNREAD_COUNT_SQL`
/// (`src/backend/channel-store.ts`): messages after the newest read cursor
/// for the channel, excluding deleted rows, the readers' own messages, and
/// the system item types the list never counts. This host serves one user
/// (the paired phone), so the cursor is the newest `through_sequence` on
/// the channel and the readers are its owners; when nobody has read the
/// channel yet, any member-authored message is the owner's.
pub async fn channel_unread_counts(ctx: &Ctx) -> Result<HashMap<String, u64>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT m.channel_id AS channel_id, COUNT(*) AS unread \
         FROM projection_channel_messages AS m \
         WHERE m.sequence > COALESCE( \
           (SELECT MAX(r.through_sequence) FROM projection_channel_reads AS r \
            WHERE r.channel_id = m.channel_id), 0) \
           AND (instr(m.message_json, '\"deleted\"') = 0 \
             OR json_extract(m.message_json, '$.deleted') IS NOT 1) \
           AND NOT EXISTS ( \
             SELECT 1 FROM projection_channel_reads AS r2 \
             WHERE r2.channel_id = m.channel_id \
               AND r2.member_id = json_extract(m.message_json, '$.author.id')) \
           AND NOT ( \
             COALESCE(json_extract(m.message_json, '$.author.kind'), '') = 'member' \
             AND NOT EXISTS ( \
               SELECT 1 FROM projection_channel_reads AS r3 \
               WHERE r3.channel_id = m.channel_id)) \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'plan' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'subagents' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'channel-change' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'context-reset' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'commentary' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'channel-routing-event:%' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'mcp-sign-in:%' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'setting-link:%' \
         GROUP BY m.channel_id;",
    )
    .await?;
    Ok(counts_by_channel(&rows, "unread"))
}

/// Running tasks per channel (`projection_channel_tasks`, state `running`),
/// mirroring the Bun store's `TASK_COUNTS_SQL`.
pub async fn channel_running_tasks(ctx: &Ctx) -> Result<HashMap<String, u64>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT channel_id, \
           COALESCE(SUM(json_extract(task_json, '$.state') = 'running'), 0) AS running \
         FROM projection_channel_tasks GROUP BY channel_id;",
    )
    .await?;
    Ok(counts_by_channel(&rows, "running"))
}

/// `{channel_id: count}` from an aggregate query's rows.
pub fn counts_by_channel(rows: &[Value], key: &str) -> HashMap<String, u64> {
    let mut out = HashMap::new();
    for row in rows {
        if let (Some(channel), Some(count)) = (
            row.get("channel_id").and_then(Value::as_str),
            row.get(key).and_then(Value::as_u64),
        ) {
            out.insert(channel.to_string(), count);
        }
    }
    out
}

/// Preview of the latest listed channel message, per channels-v1.ts
/// `preview`: `{authorName, text, at}`, or null when the stored message
/// has no usable author, text, or date. Mirrors the Bun store's
/// `previewText` fallbacks (question, attachment, plain message).
pub fn channel_preview(latest: Option<&Value>) -> Value {
    let Some(message) = latest else {
        return Value::Null;
    };
    let author_name = message
        .get("author")
        .and_then(|author| author.get("name"))
        .and_then(Value::as_str)
        .filter(|name| !name.trim().is_empty());
    let text = message
        .get("message")
        .and_then(|inner| inner.get("text"))
        .and_then(Value::as_str);
    let at = message
        .get("message")
        .and_then(|inner| inner.get("createdAt"))
        .and_then(Value::as_str)
        .filter(|date| !date.is_empty());
    let (Some(name), Some(text), Some(at)) = (author_name, text, at) else {
        return Value::Null;
    };
    let preview = if !text.trim().is_empty() {
        truncate_utf16(text, 200)
    } else if message
        .get("message")
        .and_then(|inner| inner.get("questionPrompt"))
        .and_then(Value::as_str)
        .is_some_and(|prompt| !prompt.is_empty())
    {
        "Asked a question".to_string()
    } else if message
        .get("message")
        .and_then(|inner| inner.get("attachments"))
        .and_then(Value::as_array)
        .is_some_and(|attachments| !attachments.is_empty())
    {
        "Sent an attachment".to_string()
    } else {
        "Sent a message".to_string()
    };
    json!({
        "authorName": truncate_utf16(name, 120),
        "text": preview,
        "at": truncate_utf16(at, 80),
    })
}

// --- Small helpers ---

pub fn non_empty<'a>(value: &'a str, fallback: &'a str) -> &'a str {
    if value.is_empty() {
        fallback
    } else {
        value
    }
}

// --- Quiet routine turns ---

/// The `quiet-turn-completed` event for a routine turn
/// (`quiet-turn-v1.ts`): `{type, agentId, threadId, turnId, status,
/// origin: "routine"}`.
pub fn quiet_turn_completed(agent_id: &str, thread_id: &str, turn_id: &str, status: &str) -> Value {
    json!({
        "type": "quiet-turn-completed",
        "agentId": agent_id,
        "threadId": thread_id,
        "turnId": turn_id,
        "status": status,
        "origin": "routine",
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn preview_is_scoped_to_main_thread_and_bounded_in_utf16() {
        let db = rusqlite::Connection::open_in_memory().unwrap();
        db.execute_batch(
            "CREATE TABLE projection_agents(agent_id, thread_id, agent_json, updated_at);
             INSERT INTO projection_agents VALUES ('a', 'main', '{\"name\":\"test\"}', 'old');",
        )
        .unwrap();
        let task = preview_update("a", "task", "wrong", "now");
        assert_eq!(db.execute(&task, []).unwrap(), 0);
        let prefix = format!("it's {}", "x".repeat(174));
        let main = preview_update("a", "main", &format!("{prefix}✅🚀"), "now");
        assert_eq!(db.execute(&main, []).unwrap(), 1);
        let raw: String = db
            .query_row("SELECT agent_json FROM projection_agents", [], |r| r.get(0))
            .unwrap();
        let bot: Value = serde_json::from_str(&raw).unwrap();
        assert_eq!(bot["name"], "test");
        assert_eq!(bot["preview"], format!("{prefix}✅"));
        assert_eq!(bot["updatedAt"], "now");
    }

    #[test]
    fn unread_boundary_skips_cards_but_counts_plain_replies() {
        let conn = rusqlite::Connection::open_in_memory().unwrap();
        let sql = format!(
            r#"WITH messages(message_id, author, item_type, message_json) AS (
                VALUES ('a', 'assistant', NULL, '{{"text":"ok"}}'),
                       ('b', 'assistant', 'plan', '{{"text":"plan"}}'),
                       ('c', 'agent', 'routine-run-event:42', '{{"text":"run"}}'),
                       ('d', 'agent', 'routine_quiet_answer', '{{"text":"quiet"}}'),
                       ('e', 'user', NULL, '{{"text":"hello"}}'),
                       ('f:thought', 'assistant', NULL, '{{"text":"thought"}}')
            ) SELECT group_concat(message_id) FROM messages WHERE {READ_VISIBLE_FILTER}"#
        );
        let ids: String = conn.query_row(&sql, [], |row| row.get(0)).unwrap();
        assert_eq!(ids, "a");
    }

    #[test]
    fn memory_redaction_masks_obvious_secrets() {
        assert_eq!(redact_memory_text("likes tea"), "likes tea");
        assert!(!redact_memory_text("key is sk-12345678901234567890").contains("sk-1234"));
        assert_eq!(
            redact_memory_text("api_key=hunter2hunter2"),
            "api_key=[redacted]"
        );
        assert_eq!(
            redact_memory_text("Authorization Bearer abcdefghij"),
            "Authorization [redacted] [redacted]"
        );
    }

    #[tokio::test]
    async fn live_chat_completion_is_sent_once_without_worker_resequencing() {
        let mut ctx = ctx_for(Path::new("."));
        let (tx, mut rx) = tokio::sync::broadcast::channel(8);
        ctx.events = Some(tx);
        let mut fallback = Vec::new();
        let _guard = event_send_lock().lock().await;
        let mut previous = None;
        for kind in ["conversation-delta", "agents-changed", "turn-completed"] {
            deliver_chat_event(&ctx, json!({"type":kind}), &mut fallback);
            let (channel, frame) = rx.try_recv().unwrap();
            assert_eq!(channel, "events");
            let seq = event_frame_sequence(&frame).unwrap();
            if let Some(last) = previous {
                assert_eq!(seq, last + 1);
            }
            previous = Some(seq);
        }
        assert!(fallback.is_empty());
        assert!(rx.try_recv().is_err());
        ctx.events = None;
        deliver_chat_event(&ctx, json!({"type":"turn-completed"}), &mut fallback);
        assert_eq!(fallback.len(), 1);
    }

    #[tokio::test]
    async fn idempotency_finish_none_releases_waiters() {
        let slot = Arc::new(IdempotencySlot::new());
        let waiter = {
            let slot = Arc::clone(&slot);
            tokio::spawn(async move { slot.wait().await })
        };
        slot.finish(None);
        let released = tokio::time::timeout(std::time::Duration::from_secs(5), waiter)
            .await
            .expect("waiter released")
            .expect("waiter task");
        assert_eq!(released, None);
        assert!(slot.is_finished());
        // A late waiter observes the finished state at once.
        assert_eq!(slot.wait().await, None);
    }
    use std::sync::Arc;

    /// Scratch `openbot.db` (unique per test, so the process-global
    /// connection cache never crosses tests), seeded with `schema`.
    fn scratch_db(schema: &str) -> (PathBuf, PathBuf) {
        let dir = std::env::temp_dir().join(format!("openbot-core-sqlite-test-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        let db = dir.join("openbot.db");
        let conn = rusqlite::Connection::open(&db).expect("open scratch db");
        conn.execute_batch(schema).expect("seed scratch db");
        drop(conn);
        (dir, db)
    }

    fn drop_scratch(dir: &Path) {
        let _ = std::fs::remove_dir_all(dir);
    }

    /// `agent_memory_selections` is keyed by `memory_id` only — it has no
    /// `agent_id` column — so the helper must reach the agent through
    /// `projection_agent_memories` (the join `agent_memories::
    /// load_selections` uses). The previous `WHERE agent_id = ...` failed
    /// with "no such column: agent_id", and the failure was swallowed as
    /// "no selection" on every turn's context assembly.
    #[tokio::test]
    async fn essential_memory_ids_join_the_memory_row_to_scope_by_agent() {
        let (dir, _db) = scratch_db(
            "CREATE TABLE projection_agent_memories (memory_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL);\
             CREATE TABLE agent_memory_selections (\
                memory_id TEXT PRIMARY KEY, inclusion TEXT NOT NULL DEFAULT 'searchable',\
                user_controlled INTEGER NOT NULL DEFAULT 0, revision INTEGER NOT NULL DEFAULT 0);\
             INSERT INTO projection_agent_memories VALUES ('m-a1', 'agent-a'), ('m-a2', 'agent-a'), ('m-b1', 'agent-b');\
             INSERT INTO agent_memory_selections VALUES ('m-a1', 'essential', 0, 0), ('m-a2', 'searchable', 0, 0), ('m-b1', 'essential', 0, 0);",
        );
        let ctx = ctx_for(&dir);
        assert_eq!(
            essential_memory_ids(&ctx, "agent-a").await,
            Some(vec!["m-a1".to_string()])
        );
        assert_eq!(
            essential_memory_ids(&ctx, "agent-b").await,
            Some(vec!["m-b1".to_string()])
        );
        // No selection row for this agent: the caller falls back to the
        // stored memories (same as before), not to another agent's picks.
        assert_eq!(essential_memory_ids(&ctx, "agent-c").await, None);
        drop_scratch(&dir);
    }

    #[test]
    fn new_uuid_is_v4_shaped_and_unique() {
        let mut seen = std::collections::HashSet::new();
        for _ in 0..1000 {
            let id = new_uuid();
            assert_eq!(id.len(), 36, "{id}");
            assert_eq!(&id[14..15], "4", "version nibble: {id}");
            assert!(
                matches!(&id[19..20], "8" | "9" | "a" | "b"),
                "variant bits: {id}"
            );
            assert!(seen.insert(id), "duplicate uuid");
        }
    }

    #[test]
    fn event_reset_frame_names_the_next_sequence() {
        let reset: Value = serde_json::from_str(&event_reset_frame(42)).unwrap();
        assert_eq!(reset["version"], 2);
        assert_eq!(reset["type"], "event-reset");
        assert_eq!(reset["nextSequence"], 42);
        let frame = r#"{"version":2,"type":"event","sequence":7,"payload":{}}"#;
        assert_eq!(event_frame_sequence(frame), Some(7));
        assert_eq!(event_frame_sequence(&event_reset_frame(7)), None);
    }

    const TYPED_SCHEMA: &str = "CREATE TABLE t (\
        i INTEGER, r REAL, txt TEXT, n TEXT, b BLOB);\
        INSERT INTO t VALUES (7, 1.5, 'hi', NULL, X'FF41');";

    #[test]
    fn query_rows_returns_typed_json_values() {
        let (dir, db) = scratch_db(TYPED_SCHEMA);
        let rows =
            sqlite_query_rows_sync(&db, "SELECT i, r, txt, n, b FROM t;", SQLITE_READ_TIMEOUT)
                .expect("query rows");
        assert_eq!(rows.len(), 1);
        assert_eq!(
            rows[0],
            json!({"i": 7, "r": 1.5, "txt": "hi", "n": null, "b": "\u{FFFD}A"})
        );
        // A non-finite REAL maps to null, the same mapping the old
        // `sqlite3 -json` path produced through `rusqlite_value_to_json`.
        let rows = sqlite_query_rows_sync(&db, "SELECT 9e999 AS inf;", SQLITE_READ_TIMEOUT)
            .expect("query inf");
        assert_eq!(rows, vec![json!({"inf": null})]);
        drop_scratch(&dir);
    }

    #[test]
    fn query_rows_empty_result_is_empty_vec() {
        let (dir, db) = scratch_db(TYPED_SCHEMA);
        let rows =
            sqlite_query_rows_sync(&db, "SELECT i FROM t WHERE i = 999;", SQLITE_READ_TIMEOUT)
                .expect("query rows");
        assert!(rows.is_empty());
        drop_scratch(&dir);
    }

    #[test]
    fn query_rows_invalid_sql_is_error() {
        let (dir, db) = scratch_db(TYPED_SCHEMA);
        assert!(sqlite_query_rows_sync(&db, "SELECT * FROM nope;", SQLITE_READ_TIMEOUT).is_err());
        assert!(sqlite_query_rows_sync(&db, "THIS IS NOT SQL;", SQLITE_READ_TIMEOUT).is_err());
        drop_scratch(&dir);
    }

    #[test]
    fn db_connection_is_reused_per_path() {
        let (dir, db) = scratch_db(TYPED_SCHEMA);
        let first = db_connection(&db, true).expect("first connection");
        let second = db_connection(&db, true).expect("second connection");
        assert!(
            Arc::ptr_eq(&first, &second),
            "same path reuses the connection"
        );
        let other_dir =
            std::env::temp_dir().join(format!("openbot-core-sqlite-test-{}", new_uuid()));
        std::fs::create_dir_all(&other_dir).expect("create scratch dir");
        let other_db = other_dir.join("openbot.db");
        rusqlite::Connection::open(&other_db).expect("open other db");
        let other = db_connection(&other_db, true).expect("other connection");
        assert!(
            !Arc::ptr_eq(&first, &other),
            "other path gets its own connection"
        );
        drop_scratch(&dir);
        drop_scratch(&other_dir);
    }

    #[test]
    fn exec_script_runs_multi_statement_and_rolls_back_on_error() {
        let (dir, db) = scratch_db("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);");
        sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (1, 'a'); INSERT INTO t VALUES (2, 'b'); COMMIT;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("good script");
        let rows = sqlite_query_rows_sync(&db, "SELECT COUNT(*) AS n FROM t;", SQLITE_READ_TIMEOUT)
            .expect("count rows");
        assert_eq!(rows[0]["n"], json!(2));
        // A failed script rolls back and leaves the connection usable.
        assert!(sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (99, 'x'); THIS IS NOT SQL; COMMIT;",
            SQLITE_WRITE_TIMEOUT,
        )
        .is_err());
        let rows = sqlite_query_rows_sync(
            &db,
            "SELECT COUNT(*) AS n FROM t WHERE id = 99;",
            SQLITE_READ_TIMEOUT,
        )
        .expect("count rows after failed script");
        assert_eq!(rows[0]["n"], json!(0));
        sqlite_exec_script_sync(&db, "INSERT INTO t VALUES (3, 'c');", SQLITE_WRITE_TIMEOUT)
            .expect("connection still usable after rollback");
        drop_scratch(&dir);
    }

    #[test]
    fn exec_script_with_tail_reports_changes_and_missing_rows() {
        let (dir, db) = scratch_db(
            "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\
             INSERT INTO t VALUES (1, 'a');",
        );
        let changed = sqlite_exec_script_with_tail_sync(
            &db,
            "BEGIN IMMEDIATE; UPDATE t SET v = 'b' WHERE id = 1; COMMIT;",
            "SELECT changes() AS changed;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("tail query");
        assert_eq!(changed, Some(json!(1)));
        let changed = sqlite_exec_script_with_tail_sync(
            &db,
            "BEGIN IMMEDIATE; UPDATE t SET v = 'c' WHERE id = 999; COMMIT;",
            "SELECT changes() AS changed;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("tail query on no match");
        assert_eq!(changed, Some(json!(0)));
        let missing = sqlite_exec_script_with_tail_sync(
            &db,
            "BEGIN IMMEDIATE; UPDATE t SET v = 'd' WHERE id = 1; COMMIT;",
            "SELECT v FROM t WHERE id = 999;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("tail query with no rows");
        assert_eq!(missing, None);
        drop_scratch(&dir);
    }

    #[test]
    fn exec_script_with_tail_rolls_back_on_tail_failure() {
        let (dir, db) = scratch_db(
            "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\
             INSERT INTO t VALUES (1, 'a');",
        );
        // Script opens a transaction without COMMIT and the tail fails:
        // the insert must be rolled back and the connection left usable.
        assert!(sqlite_exec_script_with_tail_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (2, 'b');",
            "SELECT * FROM nope;",
            SQLITE_WRITE_TIMEOUT,
        )
        .is_err());
        let rows = sqlite_query_rows_sync(&db, "SELECT COUNT(*) AS n FROM t;", SQLITE_READ_TIMEOUT)
            .expect("count rows after failed tail");
        assert_eq!(rows[0]["n"], json!(1));
        // A fresh BEGIN must succeed: the connection is out of the
        // abandoned transaction, not still inside it.
        sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (3, 'c'); COMMIT;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("connection usable after tail rollback");
        drop_scratch(&dir);
    }

    #[test]
    fn exec_script_with_tail_errors_when_script_leaves_transaction_open() {
        let (dir, db) = scratch_db(
            "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\
             INSERT INTO t VALUES (1, 'a');",
        );
        // Script opens a transaction without COMMIT and the tail reads
        // fine: the unclosed transaction is a caller error, so the
        // insert must be rolled back and the connection left usable.
        assert!(sqlite_exec_script_with_tail_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (2, 'b');",
            "SELECT COUNT(*) AS n FROM t;",
            SQLITE_WRITE_TIMEOUT,
        )
        .is_err());
        let rows = sqlite_query_rows_sync(&db, "SELECT COUNT(*) AS n FROM t;", SQLITE_READ_TIMEOUT)
            .expect("count rows after unclosed transaction");
        assert_eq!(rows[0]["n"], json!(1));
        // A fresh BEGIN must succeed: the connection is out of the
        // abandoned transaction, not still inside it.
        sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (3, 'c'); COMMIT;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("connection usable after rollback of unclosed transaction");
        drop_scratch(&dir);
    }

    #[test]
    fn exec_script_errors_when_script_leaves_transaction_open() {
        let (dir, db) = scratch_db(
            "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\
             INSERT INTO t VALUES (1, 'a');",
        );
        // Script opens a transaction without COMMIT: the unclosed
        // transaction is a caller error, so the insert must be rolled
        // back and the connection left usable.
        assert!(sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (2, 'b');",
            SQLITE_WRITE_TIMEOUT,
        )
        .is_err());
        let rows = sqlite_query_rows_sync(&db, "SELECT COUNT(*) AS n FROM t;", SQLITE_READ_TIMEOUT)
            .expect("count rows after unclosed transaction");
        assert_eq!(rows[0]["n"], json!(1));
        // A fresh BEGIN must succeed: the connection is out of the
        // abandoned transaction, not still inside it.
        sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (3, 'c'); COMMIT;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("connection usable after rollback of unclosed transaction");
        drop_scratch(&dir);
    }

    #[test]
    fn exec_script_with_tail_rolls_back_on_script_error() {
        let (dir, db) = scratch_db(
            "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\
             INSERT INTO t VALUES (1, 'a');",
        );
        // A syntax error mid-script must roll back the transaction the
        // script opened — the rollback now lives at the single exit
        // point, not in the script step — and leave the connection
        // usable.
        assert!(sqlite_exec_script_with_tail_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (2, 'b'); THIS IS NOT SQL;",
            "SELECT COUNT(*) AS n FROM t;",
            SQLITE_WRITE_TIMEOUT,
        )
        .is_err());
        let rows = sqlite_query_rows_sync(&db, "SELECT COUNT(*) AS n FROM t;", SQLITE_READ_TIMEOUT)
            .expect("count rows after failed script");
        assert_eq!(rows[0]["n"], json!(1));
        sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (3, 'c'); COMMIT;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("connection usable after rollback of failed script");
        drop_scratch(&dir);
    }

    #[test]
    fn poisoned_connection_lock_recovers_instead_of_failing_forever() {
        let (dir, db) = scratch_db(
            "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\
             INSERT INTO t VALUES (1, 'a');",
        );
        // Poison the cached connection's mutex: panic while holding it.
        // The cache hands out the same `Arc` for the process lifetime,
        // so this must not kill every later query until restart.
        let conn = db_connection(&db, false).expect("connection");
        let poisoner = Arc::clone(&conn);
        let panicked = std::thread::spawn(move || {
            let _guard = poisoner.lock().expect("lock before panic");
            panic!("poison the connection mutex");
        })
        .join();
        assert!(panicked.is_err(), "poisoning thread panicked");
        assert!(conn.is_poisoned(), "mutex is poisoned");
        let rows =
            sqlite_query_rows_sync(&db, "SELECT v FROM t WHERE id = 1;", SQLITE_READ_TIMEOUT)
                .expect("query after poison");
        assert_eq!(rows, vec![json!({"v": "a"})]);

        // Poison again, this time mid-transaction: recovery must roll
        // the abandoned transaction back, not leak it to the next
        // caller. (The poison flag is still set from the first panic,
        // so the thread recovers the guard the same way production
        // code does before opening its transaction.)
        let poisoner = Arc::clone(&conn);
        let panicked = std::thread::spawn(move || {
            let guard = poisoner
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            guard
                .execute_batch("BEGIN IMMEDIATE; INSERT INTO t VALUES (2, 'b');")
                .expect("open transaction before panic");
            assert!(!guard.is_autocommit());
            panic!("poison mid-transaction");
        })
        .join();
        assert!(panicked.is_err(), "poisoning thread panicked");
        let rows = sqlite_query_rows_sync(&db, "SELECT COUNT(*) AS n FROM t;", SQLITE_READ_TIMEOUT)
            .expect("query after mid-transaction poison");
        assert_eq!(rows[0]["n"], json!(1), "abandoned insert rolled back");
        // A fresh BEGIN must succeed: the connection is out of the
        // abandoned transaction, not still inside it.
        sqlite_exec_script_sync(
            &db,
            "BEGIN IMMEDIATE; INSERT INTO t VALUES (3, 'c'); COMMIT;",
            SQLITE_WRITE_TIMEOUT,
        )
        .expect("write after poison recovery");
        drop_scratch(&dir);
    }

    fn handoff_message(id: &str, author: &str, text: &str) -> HandoffMessage {
        HandoffMessage {
            id: id.to_string(),
            author: author.to_string(),
            rendered: format!("[messageId: {id}]\n[2026-01-01T00:00:00.000Z] {author}:\n{text}"),
        }
    }

    #[test]
    fn history_excerpt_keeps_head_and_tail_within_the_limit() {
        assert_eq!(history_excerpt("short", 100), "short");
        let excerpt = history_excerpt(&"x".repeat(1_000), 200);
        assert_eq!(excerpt.chars().count(), 200);
        assert!(excerpt.contains("[... omitted; use history_read with this messageId ...]"));
        // A limit below the marker length is a plain head cut.
        assert_eq!(history_excerpt(&"y".repeat(100), 10), "y".repeat(10));
    }

    #[test]
    fn provider_handoff_respects_the_packet_budget() {
        // 60 messages of ~2,000 chars each, newest first: far beyond
        // the 32,000-char packet, so recent/older budgeting must cut.
        let messages: Vec<HandoffMessage> = (0..60)
            .rev()
            .map(|index| {
                let author = if index % 2 == 0 { "user" } else { "assistant" };
                handoff_message(
                    &format!("m-{index}"),
                    author,
                    &format!("marker-{index} {}", "z".repeat(2_000)),
                )
            })
            .collect();
        let packet = render_provider_handoff(&messages, true).expect("packet");
        assert!(
            packet.chars().count() <= HANDOFF_CHARACTERS,
            "packet is {} chars",
            packet.chars().count()
        );
        assert!(packet.starts_with(HANDOFF_START), "{packet:.80}");
        assert!(packet.ends_with(HANDOFF_END));
        assert!(packet.contains("--- recent messages ---"));
        assert!(packet.contains("--- older excerpts ---"));
        assert!(packet.contains("Captured work steps are unavailable."));
        assert!(packet.contains("More history is available through history_search/history_read."));
        // The newest user and assistant messages survive whole.
        assert!(packet.contains("marker-58"), "newest user kept");
        assert!(packet.contains("marker-59"), "newest assistant kept");
        // Chronological order inside the packet: m-58 before m-59.
        let user_at = packet.find("[messageId: m-58]").expect("m-58 in packet");
        let assistant_at = packet.find("[messageId: m-59]").expect("m-59 in packet");
        assert!(user_at < assistant_at);
        // No history, no packet.
        assert!(render_provider_handoff(&[], false).is_none());
    }

    #[test]
    fn pending_handoff_round_trips_through_registry_and_disk() {
        let (dir, _db) = scratch_db("CREATE TABLE t (id INTEGER);");
        let ctx = ctx_for(&dir);
        let agent = format!("agent-{}", new_uuid());
        let packet = format!("{HANDOFF_START}\n\nbody\n\n{HANDOFF_END}");
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        // Parked disarmed: not deliverable until the rotation arms it.
        set_pending_handoff(&ctx, &agent, "t-main", &packet);
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        assert!(pending_handoff_path(&ctx, &agent).is_file());
        arm_pending_handoff(&ctx, &agent, &packet);
        assert_eq!(
            peek_pending_handoff(&ctx, &agent, "t-main").as_deref(),
            Some(packet.as_str())
        );
        // Consume with a different packet keeps the pending one
        // (unsentHandoff); consume with the sent packet drops registry
        // and mirror.
        consume_pending_handoff(&ctx, &agent, "a different packet");
        assert_eq!(
            peek_pending_handoff(&ctx, &agent, "t-main").as_deref(),
            Some(packet.as_str())
        );
        consume_pending_handoff(&ctx, &agent, &packet);
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        assert!(!pending_handoff_path(&ctx, &agent).exists());
        // Forget is idempotent and also clears a re-parked packet.
        set_pending_handoff(&ctx, &agent, "t-main", &packet);
        arm_pending_handoff(&ctx, &agent, &packet);
        forget_pending_handoff(&ctx, &agent);
        forget_pending_handoff(&ctx, &agent);
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        assert!(!pending_handoff_path(&ctx, &agent).exists());
        drop_scratch(&dir);
    }

    #[test]
    fn pending_handoff_waits_for_its_origin_thread() {
        // compact -> task-send -> main-send: the packet rendered from
        // the main thread must survive a turn on a task thread of the
        // same agent (neither carried nor consumed there) and land on
        // the next main-thread turn.
        let (dir, _db) = scratch_db("CREATE TABLE t (id INTEGER);");
        let ctx = ctx_for(&dir);
        let agent = format!("agent-{}", new_uuid());
        let packet = format!("{HANDOFF_START}\n\nmain history\n\n{HANDOFF_END}");
        set_pending_handoff(&ctx, &agent, "t-main", &packet);
        arm_pending_handoff(&ctx, &agent, &packet);
        // The task turn sees no packet, so nothing is consumed for it.
        assert!(peek_pending_handoff(&ctx, &agent, "t-task").is_none());
        // The main turn still carries it, exactly once.
        assert_eq!(
            peek_pending_handoff(&ctx, &agent, "t-main").as_deref(),
            Some(packet.as_str())
        );
        consume_pending_handoff(&ctx, &agent, &packet);
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        assert!(peek_pending_handoff(&ctx, &agent, "t-task").is_none());
        drop_scratch(&dir);
    }

    #[test]
    fn pending_handoff_mirror_adoption_arms_and_keeps_origin() {
        // Restart path: the registry entry is gone, the mirror remains.
        // Adoption arms the packet (the old process's session died with
        // it) and keeps the origin-thread binding from the envelope.
        let (dir, _db) = scratch_db("CREATE TABLE t (id INTEGER);");
        let ctx = ctx_for(&dir);
        let agent = format!("agent-{}", new_uuid());
        let packet = format!("{HANDOFF_START}\n\nbody\n\n{HANDOFF_END}");
        // Parked but never armed, as a compact cancelled before its
        // reset would leave it; in this process it stays inert.
        set_pending_handoff(&ctx, &agent, "t-main", &packet);
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        // Simulate the restart: drop only the registry entry.
        lock_pending_handoffs()
            .packets
            .remove(&pending_handoff_key(&ctx, &agent));
        assert!(peek_pending_handoff(&ctx, &agent, "t-task").is_none());
        assert_eq!(
            peek_pending_handoff(&ctx, &agent, "t-main").as_deref(),
            Some(packet.as_str())
        );
        forget_pending_handoff(&ctx, &agent);
        drop_scratch(&dir);
    }

    #[test]
    fn pending_handoff_legacy_mirror_still_delivers() {
        // A pre-envelope mirror is the bare packet: armed, no recorded
        // origin, delivered to the agent's next turn as before.
        let (dir, _db) = scratch_db("CREATE TABLE t (id INTEGER);");
        let ctx = ctx_for(&dir);
        let agent = format!("agent-{}", new_uuid());
        let packet = format!("{HANDOFF_START}\n\nlegacy\n\n{HANDOFF_END}");
        let path = pending_handoff_path(&ctx, &agent);
        std::fs::create_dir_all(path.parent().expect("mirror dir")).expect("mkdir");
        std::fs::write(&path, &packet).expect("write legacy mirror");
        assert_eq!(
            peek_pending_handoff(&ctx, &agent, "t-any").as_deref(),
            Some(packet.as_str())
        );
        forget_pending_handoff(&ctx, &agent);
        assert!(peek_pending_handoff(&ctx, &agent, "t-any").is_none());
        drop_scratch(&dir);
    }

    #[test]
    fn pending_handoff_peek_returns_the_current_packet() {
        // A mirror copy that disagrees with the registry never wins:
        // peek returns the registry's current packet (adoption is
        // insert-only-if-absent).
        let (dir, _db) = scratch_db("CREATE TABLE t (id INTEGER);");
        let ctx = ctx_for(&dir);
        let agent = format!("agent-{}", new_uuid());
        let current = format!("{HANDOFF_START}\n\ncurrent\n\n{HANDOFF_END}");
        let stale = format!("{HANDOFF_START}\n\nstale\n\n{HANDOFF_END}");
        set_pending_handoff(&ctx, &agent, "t-main", &current);
        arm_pending_handoff(&ctx, &agent, &current);
        write_pending_handoff_file(
            &ctx,
            &agent,
            &PendingHandoff {
                thread_id: Some("t-main".to_string()),
                packet: stale,
                armed: true,
            },
        );
        assert_eq!(
            peek_pending_handoff(&ctx, &agent, "t-main").as_deref(),
            Some(current.as_str())
        );
        forget_pending_handoff(&ctx, &agent);
        drop_scratch(&dir);
    }

    #[test]
    fn pending_handoff_registry_recovers_from_poison() {
        let (dir, _db) = scratch_db("CREATE TABLE t (id INTEGER);");
        let ctx = ctx_for(&dir);
        let agent = format!("agent-{}", new_uuid());
        let packet = format!("{HANDOFF_START}\n\nbody\n\n{HANDOFF_END}");
        // Poison the registry mutex, then prove every access recovers
        // instead of silently no-oping.
        let panicked = std::thread::spawn(|| {
            let _guard = lock_pending_handoffs();
            panic!("poison the handoff registry");
        })
        .join();
        assert!(panicked.is_err(), "poisoning thread panicked");
        set_pending_handoff(&ctx, &agent, "t-main", &packet);
        arm_pending_handoff(&ctx, &agent, &packet);
        assert_eq!(
            peek_pending_handoff(&ctx, &agent, "t-main").as_deref(),
            Some(packet.as_str())
        );
        consume_pending_handoff(&ctx, &agent, &packet);
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        set_pending_handoff(&ctx, &agent, "t-main", &packet);
        forget_pending_handoff(&ctx, &agent);
        assert!(peek_pending_handoff(&ctx, &agent, "t-main").is_none());
        drop_scratch(&dir);
    }

    #[test]
    fn handoff_is_consumed_only_by_a_successful_non_empty_turn() {
        assert!(handoff_consumable("end_turn", "resposta"));
        assert!(handoff_consumable("max_tokens", "parcial"));
        assert!(handoff_consumable("max_turn_requests", "parcial"));
        // Cancelled/refused/unknown reasons keep the packet, as does an
        // empty reply under a successful reason.
        assert!(!handoff_consumable("cancelled", "resposta"));
        assert!(!handoff_consumable("refusal", "não posso"));
        assert!(!handoff_consumable("something_new", "resposta"));
        assert!(!handoff_consumable("end_turn", ""));
        assert!(!handoff_consumable("end_turn", "  \n "));
    }

    #[test]
    fn wire_identifier_has_no_charset_restriction() {
        // The compact codec criterion: non-empty, at most 128 UTF-16
        // units, any characters (unlike the shared `is_identifier`).
        assert!(is_wire_identifier("agent-1"));
        assert!(is_wire_identifier("agent com espaços.e/símbolos"));
        assert!(is_wire_identifier(&"a".repeat(128)));
        assert!(!is_wire_identifier(""));
        assert!(!is_wire_identifier(&"a".repeat(129)));
        // Astral chars count two UTF-16 units each.
        assert!(is_wire_identifier(&"🦀".repeat(64)));
        assert!(!is_wire_identifier(&"🦀".repeat(65)));
    }

    fn ctx_for(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(crate::acp::Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(crate::files::Store::new(dir)),
        }
    }

    #[tokio::test]
    async fn persist_user_message_keeps_queue_ids_and_bumps_the_thread() {
        // A queued delivery must persist under the 202 receipt ids (the
        // app dedupes its optimistic bubble by them) and the thread
        // revision must move to the new row so the app reloads the page
        // with the user message while the answer streams.
        let (dir, _db) = scratch_db(
            "CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT,                title TEXT, active_turn_id TEXT, created_at TEXT, updated_at TEXT,                last_event_sequence INTEGER);             CREATE TABLE projection_thread_messages (thread_id TEXT, message_id TEXT,                turn_id TEXT, author TEXT, status TEXT, item_type TEXT, created_at TEXT,                ordinal INTEGER, message_json TEXT, last_event_sequence INTEGER,                group_start TEXT, group_first INTEGER, group_id TEXT, turn_rank INTEGER,                PRIMARY KEY (thread_id, message_id));             INSERT INTO projection_threads VALUES ('t-1','agent-1','C',NULL,                '2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',41);",
        );
        let ctx = ctx_for(&dir);
        let seq = persist_turn_user(
            &ctx,
            "t-1",
            "turn-1",
            "queued-msg-1",
            "delivery-1",
            "hello",
            "2026-01-02T00:00:00Z",
            None,
            None,
            &[],
        )
        .await
        .expect("user message persisted");
        assert!(seq > 41, "revision moved past the base");
        let rows = sqlite_json_rows(
            &ctx,
            "SELECT message_id, turn_id, json_extract(message_json,'$.id') AS mid,                json_extract(message_json,'$.delivery.id') AS did,                json_extract(message_json,'$.delivery.status') AS dstatus              FROM projection_thread_messages;",
        )
        .await
        .expect("read back");
        assert_eq!(rows[0]["message_id"], "queued-msg-1");
        assert_eq!(rows[0]["mid"], "queued-msg-1");
        assert_eq!(rows[0]["turn_id"], "turn-1");
        assert_eq!(rows[0]["did"], "delivery-1");
        let thread = sqlite_json_rows(
            &ctx,
            "SELECT last_event_sequence, active_turn_id FROM projection_threads;",
        )
        .await
        .expect("thread read");
        assert_eq!(thread[0]["last_event_sequence"].as_u64(), Some(seq));
        assert!(thread[0]["active_turn_id"].is_null());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn async_wrappers_read_and_write_through_the_persistent_connection() {
        let (dir, _db) = scratch_db(
            "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\
             INSERT INTO t VALUES (1, 'a');",
        );
        let ctx = ctx_for(&dir);
        let rows = sqlite_json_rows(&ctx, "SELECT id, v FROM t ORDER BY id;")
            .await
            .expect("async read");
        assert_eq!(rows, vec![json!({"id": 1, "v": "a"})]);
        // A second read reuses the cached connection (no new process,
        // no re-open) and sees the write below.
        sqlite_exec(&ctx, "INSERT INTO t VALUES (2, 'b');")
            .await
            .expect("async write");
        let rows = sqlite_json_rows(&ctx, "SELECT id, v FROM t ORDER BY id;")
            .await
            .expect("async re-read");
        assert_eq!(rows.len(), 2);
        let changed = sqlite_exec_with_tail(
            &ctx,
            "BEGIN IMMEDIATE; UPDATE t SET v = 'c' WHERE id = 2; COMMIT;",
            "SELECT changes() AS changed;",
        )
        .await
        .expect("async tail");
        assert_eq!(changed, Some(json!(1)));
        let empty = sqlite_json_rows(&ctx, "SELECT id FROM t WHERE id = 999;")
            .await
            .expect("async empty read");
        assert!(empty.is_empty());
        assert!(sqlite_json_rows(&ctx, "SELECT * FROM nope;").await.is_err());
        drop_scratch(&dir);
    }
    // --- fix2 turn orchestration -------------------------------------------

    #[test]
    fn turn_limit_tiers_match_the_bun_headless_host() {
        const GIB: u64 = 1024 * 1024 * 1024;
        assert_eq!(turn_limit_for_total_ram(0), 2);
        assert_eq!(turn_limit_for_total_ram(5 * GIB), 2);
        assert_eq!(turn_limit_for_total_ram(5 * GIB + 1), 8);
        assert_eq!(turn_limit_for_total_ram(10 * GIB), 8);
        assert_eq!(turn_limit_for_total_ram(10 * GIB + 1), 16);
        assert_eq!(turn_limit_for_total_ram(64 * GIB), 16);
    }

    #[test]
    fn explicit_timeout_only_and_clamped_to_the_ceiling() {
        // No timeout in the request: no hard ceiling (B3).
        assert_eq!(explicit_turn_timeout(&json!({ "text": "oi" })), None);
        assert_eq!(
            explicit_turn_timeout(&json!({ "timeout_s": 0 })),
            None,
            "zero is not an explicit timeout"
        );
        assert_eq!(
            explicit_turn_timeout(&json!({ "timeout": 30 })),
            Some(std::time::Duration::from_secs(30))
        );
        assert_eq!(
            explicit_turn_timeout(&json!({ "timeoutSec": 999_999_999u64 })),
            Some(std::time::Duration::from_secs(MAX_TIMEOUT_S)),
            "absurd explicit values clamp to the documented ceiling"
        );
    }

    #[tokio::test]
    async fn turn_gates_serialise_one_thread_but_not_other_agents() {
        // Same lane: the second acquire waits for the first to drop.
        let first = acquire_turn_gates("gate-agent-a", "gate-thread-1", 4, 16).await;
        assert!(thread_lane_busy("gate-agent-a", "gate-thread-1"));
        let second = tokio::spawn(async {
            acquire_turn_gates("gate-agent-a", "gate-thread-1", 4, 16).await
        });
        tokio::task::yield_now().await;
        assert!(!second.is_finished(), "same thread must serialise");
        // A different agent/thread proceeds in parallel.
        let other = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            acquire_turn_gates("gate-agent-b", "gate-thread-2", 4, 16),
        )
        .await
        .expect("other agent is not blocked by the first turn");
        drop(other);
        drop(first);
        let second = tokio::time::timeout(std::time::Duration::from_secs(5), second)
            .await
            .expect("lane frees after the first turn")
            .expect("gate task");
        drop(second);
        assert!(!thread_lane_busy("gate-agent-a", "gate-thread-1"));
    }

    #[test]
    fn base64_encode_matches_rfc4648_vectors() {
        assert_eq!(base64_encode(b""), "");
        assert_eq!(base64_encode(b"f"), "Zg==");
        assert_eq!(base64_encode(b"fo"), "Zm8=");
        assert_eq!(base64_encode(b"foo"), "Zm9v");
        assert_eq!(base64_encode(b"foob"), "Zm9vYg==");
        assert_eq!(base64_encode(&[0xff, 0x00, 0xfe]), "/wD+");
    }

    fn prompt_attachment(dir: &Path, name: &str, mime: &str, bytes: &[u8]) -> PromptAttachment {
        let path = dir.join(name);
        std::fs::write(&path, bytes).expect("write attachment");
        PromptAttachment {
            row: AttachmentRow {
                summary: json!({ "name": name, "mimeType": mime }),
                path: path.to_string_lossy().to_string(),
                sha256: String::new(),
            },
            name: name.to_string(),
            mime: mime.to_string(),
            path,
            size: bytes.len() as u64,
        }
    }

    #[test]
    fn prompt_blocks_inline_images_and_reference_other_files() {
        let dir = std::env::temp_dir().join(format!("openbot-turn-test-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("scratch dir");
        let image = prompt_attachment(&dir, "foto.png", "image/png", b"png-bytes");
        let doc = prompt_attachment(&dir, "nota.txt", "text/plain", b"ola");
        let blocks = build_prompt_blocks(Some("Seja direto."), "olha isso", &[image, doc]);
        let blocks = blocks.as_array().expect("blocks array");
        assert_eq!(blocks.len(), 4);
        assert!(blocks[0]["text"]
            .as_str()
            .unwrap()
            .starts_with("<openbot-developer-instructions>"));
        assert_eq!(blocks[1]["text"], "olha isso");
        assert_eq!(blocks[2]["type"], "image");
        assert_eq!(blocks[2]["mimeType"], "image/png");
        assert_eq!(blocks[2]["data"], base64_encode(b"png-bytes"));
        assert_eq!(blocks[3]["type"], "text");
        assert!(blocks[3]["text"]
            .as_str()
            .unwrap()
            .starts_with("Attached local file: "));
        // Without instructions (live session) no instruction block.
        let blocks = build_prompt_blocks(None, "oi", &[]);
        assert_eq!(blocks.as_array().unwrap().len(), 1);
        drop_scratch(&dir);
    }

    #[test]
    fn attachment_validation_enforces_the_ten_file_cap_before_persist() {
        let dir = std::env::temp_dir().join(format!("openbot-turn-test-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("scratch dir");
        let ctx = ctx_for(&dir);
        let ids: Vec<Value> = (0..11).map(|i| json!(format!("draft-{i}"))).collect();
        let error = validate_attachments(&ctx, &json!({ "attachmentDraftIds": ids }))
            .err()
            .expect("eleven attachments refuse");
        assert_eq!(error.code, "invalid_request");
        assert_eq!(error.message, "Attach at most 10 files.");
        // Duplicates of a valid draft refuse with the same Bun message.
        let path = dir.join("staged.txt");
        std::fs::write(&path, b"x").expect("write staged attachment");
        let summary = ctx
            .files
            .save_attachment(
                &crate::files::Staged {
                    path,
                    name: "staged.txt".into(),
                    mime: "text/plain".into(),
                    size: 1,
                },
                None,
                None,
            )
            .expect("save attachment draft");
        let id = summary["id"].as_str().expect("draft identifier");
        let error = validate_attachments(&ctx, &json!({ "attachmentDraftIds": [id, id] }))
            .err()
            .expect("duplicate drafts refuse");
        assert_eq!(error.message, "Attach at most 10 files.");
        // No drafts is fine; unknown drafts are a 400, never a panic.
        assert!(validate_attachments(&ctx, &json!({})).unwrap().is_empty());
        let error = validate_attachments(&ctx, &json!({ "attachmentDraftIds": ["nope"] }))
            .err()
            .expect("unknown draft refuses");
        assert_eq!(error.status, 400);
        assert_eq!(error.message, "attachment draft not found");
        drop_scratch(&dir);
    }

    #[test]
    fn retry_prompt_is_the_last_user_message_never_the_agent_reply() {
        let snapshot = json!({
            "messages": [
                { "author": "user", "text": "primeira pergunta" },
                { "author": "assistant", "text": "resposta do agente" },
                { "author": "user", "text": "pergunta que falhou" },
                { "author": "agent", "text": "outra resposta" },
            ]
        });
        assert_eq!(
            retry_prompt_text(&snapshot).as_deref(),
            Some("pergunta que falhou")
        );
        assert_eq!(
            retry_prompt_text(&json!({ "messages": [
                { "author": "assistant", "text": "só resposta" }
            ] })),
            None
        );
        assert_eq!(retry_prompt_text(&json!({})), None);
    }

    #[test]
    fn usage_limit_failures_are_the_only_failover_class() {
        assert!(is_usage_limit_failure("provider usage limit reached"));
        assert!(is_usage_limit_failure("HTTP 429 Too Many Requests"));
        assert!(is_usage_limit_failure("quota exceeded"));
        assert!(!is_usage_limit_failure("Broken pipe"));
        assert!(!is_usage_limit_failure("agent not running"));
    }

    #[test]
    fn turn_activity_events_are_stamped_and_bounded() {
        let event = turn_activity_event(
            "agent-1",
            "thread-1",
            "turn-1",
            &json!({
                "sessionUpdate": "tool_call",
                "toolCallId": "tc-1",
                "title": "Ler arquivo",
                "status": "in_progress",
                "rawInput": { "path": "/segredo" },
            }),
        )
        .expect("tool call activity");
        assert_eq!(event["type"], "turn-activity");
        assert_eq!(event["botId"], "agent-1");
        assert_eq!(event["threadId"], "thread-1");
        assert_eq!(event["turnId"], "turn-1");
        assert_eq!(event["activity"]["kind"], "tool-call");
        assert!(
            !event.to_string().contains("/segredo"),
            "raw tool input never leaks into activity events"
        );
        let plan = turn_activity_event(
            "agent-1",
            "thread-1",
            "turn-1",
            &json!({
                "sessionUpdate": "plan",
                "entries": [{ "content": "passo 1", "status": "pending" }],
            }),
        )
        .expect("plan activity");
        assert_eq!(plan["activity"]["entries"][0]["content"], "passo 1");
        // Message chunks belong to the delta path, not activity.
        assert!(turn_activity_event(
            "agent-1",
            "thread-1",
            "turn-1",
            &json!({ "sessionUpdate": "agent_message_chunk" }),
        )
        .is_none());
    }

    #[tokio::test]
    async fn agent_context_uses_the_real_workspace_and_fingerprint_changes() {
        let dir = std::env::temp_dir().join(format!("openbot-turn-test-{}", new_uuid()));
        let workspace = dir.join("workspace");
        std::fs::create_dir_all(workspace.join(".opencode/skills/minha-skill")).expect("workspace");
        std::fs::write(
            workspace.join(".opencode/skills/minha-skill/SKILL.md"),
            "# skill",
        )
        .expect("skill file");
        std::fs::write(workspace.join("AGENTS.md"), "Responda em pt-BR.").expect("agents md");
        let ctx = ctx_for(&dir);
        let bot = json!({
            "name": "Agente Teste",
            "workspacePath": workspace.to_string_lossy(),
            "model": "opencode/modelo-x",
        });
        let context = assemble_agent_context(&ctx, "agent-1", Some(&bot))
            .await
            .expect("context");
        assert_eq!(
            context.cwd,
            std::fs::canonicalize(&workspace).expect("canonical workspace")
        );
        assert!(context
            .developer_instructions
            .contains("Responda em pt-BR."));
        assert!(context.developer_instructions.contains("minha-skill"));
        assert_eq!(context.model.as_deref(), Some("opencode/modelo-x"));
        assert_eq!(context.fingerprint.len(), 64);
        // Changing the instruction file changes the fingerprint, so the
        // next turn opens a fresh session scope.
        std::fs::write(workspace.join("AGENTS.md"), "Outra instrução.").expect("rewrite");
        let changed = assemble_agent_context(&ctx, "agent-1", Some(&bot))
            .await
            .expect("changed context");
        assert_ne!(context.fingerprint, changed.fingerprint);
        drop_scratch(&dir);
    }
}
