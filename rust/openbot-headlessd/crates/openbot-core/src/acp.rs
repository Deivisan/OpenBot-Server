//! ACP client: JSON-RPC 2.0 over newline-delimited stdio with the agent process.
//!
//! Same framing and methods the Bun host uses (`initialize`, `session/new`,
//! `session/prompt`, `session/update` notifications), with the Bun pool
//! shape: one ACP session per scope instead of one session for the whole
//! host. A scope is an `(agent_id, thread_id)` pair whose identity also
//! carries the `cwd` and a caller-supplied context fingerprint; changing
//! either rotates that scope's session and no other.
//!
//! Concurrency model (explicit, no hidden global serialisation):
//! * One agent process, multiplexed JSON-RPC: every request takes a fresh
//!   request id and its own waiter, `session/update` chunks route by
//!   `sessionId` to the turn that owns that session, and
//!   `session/request_permission` routes by `sessionId` to that turn's
//!   context. Prompts in different scopes run concurrently.
//! * Prompts in the *same* scope serialise on that scope's turn lock
//!   (tokio's mutex is FIFO, so same-scope waiters are served in arrival
//!   order): ACP gives one session one prompt stream, and interleaving two
//!   prompts on it would mix their chunks. There is no process-wide prompt
//!   cap inside `Acp`; admission control belongs to the caller's queue.
//! * The only process-wide lock on the hot path is the stdin frame lock,
//!   held for the duration of one frame write so lines cannot interleave.
//! * `cancel_scope` / `reset_scope` touch only the named scope(s): a
//!   `session/cancel` notice for their session ids and their held
//!   permission requests. The legacy unscoped wrappers (`prompt`, `cancel`,
//!   `reset_session`, `cancel_all_pending`, `set_model`,
//!   `set_config_option`, `ensure_session`) delegate to the default scope
//!   `("", "")` and likewise cannot cancel or reset a named scope. The one
//!   unavoidable exception is process death: EOF or a transport restart
//!   fails every waiter on that process, because the process is gone.
//!
//! Timeout model: `prompt_scoped` takes `Option<Duration>`; `None` means
//! no hard cap on the turn (activity/heartbeat updates are never killed by
//! a read deadline — the reader has no deadline at all), and `Some(d)` is
//! honoured only because the caller asked for it. Session establishment
//! (`initialize`, `session/new`) keeps its own bounded waits so a wedged
//! cold start cannot park a scope forever.

use std::collections::HashMap;
use std::path::PathBuf;
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use crate::truncate_utf16;
use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWrite, AsyncWriteExt, BufReader};
use tokio::process::{Child, Command};
use tokio::sync::{oneshot, Mutex as AsyncMutex, RwLock};

type RpcResult = Result<Value, String>;

/// Capacity of every live chunk-sink channel (CR-032). Bounded so a
/// stalled or slow consumer cannot grow queued chunks without limit for
/// the whole turn: the reader `try_send`s and counts drops on full
/// instead of parking (parking would stall chunk/response routing for
/// every other scope). The turn's collected reply is capped separately
/// (`MAX_TURN_REPLY_BYTES`); a dropped live delta only loses streaming
/// fidelity, never the final reply.
pub const CHUNK_SINK_CAPACITY: usize = 256;
/// The bounded sender every chunk sink installs (see
/// [`CHUNK_SINK_CAPACITY`]).
pub type ChunkSender = tokio::sync::mpsc::Sender<String>;
/// Held `session/request_permission` ceiling: past it a new request is
/// answered `cancelled` instead of held, so a misbehaving agent cannot
/// grow the registry (and its expiry tasks) without bound.
const MAX_HELD_REQUESTS: usize = 64;
/// In-flight JSON-RPC waiter ceiling (`Inner::pending`).
const MAX_PENDING_REQUESTS: usize = 256;
/// Collected reply ceiling per turn (bytes of chunk text kept).
const MAX_TURN_REPLY_BYTES: usize = 8 * 1024 * 1024;
/// Session-pool ceiling: idle entries (no live session) are pruned past
/// it so distinct scopes cannot grow the pool without bound.
const MAX_SESSION_ENTRIES: usize = 512;
/// Deadline for one stdin frame write, lock acquisition included. A
/// wedged agent that stopped reading stdin must not park every scope
/// behind the frame lock forever; on expiry the process is killed (a
/// partially written frame would desync the stream anyway) and the
/// next operation cold-starts it. Generous because a prompt frame can
/// carry ~24 MiB of base64 media.
const STDIN_WRITE_TIMEOUT: Duration = Duration::from_secs(60);

/// Identity of one ACP session pool entry.
///
/// `agent_id` + `thread_id` are the pool key. `cwd` and
/// `context_fingerprint` are part of the identity: presenting the same
/// key with a different `cwd` or fingerprint invalidates (rotates) that
/// scope's session — the next prompt starts a fresh ACP session — without
/// touching any other scope. Callers fold whatever context must not leak
/// across sessions (instructions revision, model/effort selection, folder
/// set, ...) into `context_fingerprint`; `Acp` only compares it for
/// equality, never interprets it. The legacy default scope is
/// `agent_id == "" && thread_id == ""` with an empty fingerprint.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct SessionScope {
    pub agent_id: String,
    pub thread_id: String,
    pub cwd: String,
    pub context_fingerprint: String,
}

impl SessionScope {
    fn key(&self) -> ScopeKey {
        (self.agent_id.clone(), self.thread_id.clone())
    }

    fn is_default(&self) -> bool {
        self.agent_id.is_empty() && self.thread_id.is_empty()
    }
}

/// The legacy unscoped wrappers' scope.
fn default_scope(cwd: &str) -> SessionScope {
    SessionScope {
        agent_id: String::new(),
        thread_id: String::new(),
        cwd: cwd.to_string(),
        context_fingerprint: String::new(),
    }
}

/// Pool key: `(agent_id, thread_id)`.
type ScopeKey = (String, String);

/// One pooled ACP session. The entry (and its locks) survives session
/// rotation; `reset_scope` drops the whole entry from the pool.
struct SessionEntry {
    key: ScopeKey,
    /// `(cwd, context_fingerprint)` the live session was created for.
    identity: Mutex<(String, String)>,
    session_id: Mutex<Option<String>>,
    /// Serialises prompts on this scope (FIFO); other scopes never wait
    /// on it.
    turn_lock: Arc<AsyncMutex<()>>,
    /// Serialises `session/new` / identity rotation for this scope.
    establish_lock: AsyncMutex<()>,
    /// Per-session caches (the global `Inner` copies mirror the most
    /// recently established/updated session for the legacy readers).
    models: Mutex<Value>,
    config_options: Mutex<Value>,
    /// Live chunk sink registered for this scope (see
    /// `Acp::set_chunk_sink_scoped`); captured by each turn at start.
    chunk_sink: Mutex<Option<(u64, ChunkSender)>>,
}

impl SessionEntry {
    fn new(scope: &SessionScope) -> Self {
        Self {
            key: scope.key(),
            identity: Mutex::new((scope.cwd.clone(), scope.context_fingerprint.clone())),
            session_id: Mutex::new(None),
            turn_lock: Arc::new(AsyncMutex::new(())),
            establish_lock: AsyncMutex::new(()),
            models: Mutex::new(json!([])),
            config_options: Mutex::new(json!([])),
            chunk_sink: Mutex::new(None),
        }
    }

    fn session_id(&self) -> Option<String> {
        self.session_id
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .clone()
    }
}

/// One in-flight prompt turn: its own chunk collection, sink and
/// permission attribution, keyed in `Inner::active_turns_by_session` by
/// ACP session id so updates and permission requests route here and
/// nowhere else.
struct TurnState {
    key: ScopeKey,
    context: TurnContext,
    /// Collected reply chunks plus their total byte count, capped at
    /// `MAX_TURN_REPLY_BYTES` (excess chunk text is dropped, counted in
    /// `Inner::dropped_chunks`).
    chunks: Mutex<(Vec<String>, usize)>,
    sink: Option<ChunkSender>,
}

/// The agent's stdin, boxed so tests can install a duplex fake transport
/// instead of a real process.
type BoxedWriter = Box<dyn AsyncWrite + Send + Unpin>;

struct Inner {
    child: Mutex<Option<Child>>,
    stdin: AsyncMutex<Option<BoxedWriter>>,
    /// Serialises spawn + `initialize` so concurrent first turns in
    /// different scopes share one process and one handshake.
    start_lock: AsyncMutex<()>,
    /// `initialize` completed for the current process generation.
    initialized: AtomicBool,
    /// The current process generation is believed alive (stdin open, no
    /// EOF/shutdown seen for it).
    process_alive: AtomicBool,
    /// Bumped on every spawn and shutdown; a reader task only cleans up
    /// state while its generation is still current, so a stale EOF can
    /// never clear a restarted process's sessions.
    process_gen: AtomicU64,
    /// Read side held by every scoped operation (prompt, set-model,
    /// ensure-session); the idle reaper takes the write side with
    /// `try_write`, so it can never stop the agent under an operation
    /// that is starting, and an operation that arrives during a stop
    /// simply cold-starts after it.
    ops_gate: RwLock<()>,
    pending: Mutex<HashMap<u64, oneshot::Sender<RpcResult>>>,
    next_id: AtomicU64,
    /// Session pool by `(agent_id, thread_id)`.
    sessions: Mutex<HashMap<ScopeKey, Arc<SessionEntry>>>,
    /// ACP session id -> pool key, for permission routing when no turn
    /// is active on that session.
    session_index: Mutex<HashMap<String, ScopeKey>>,
    /// In-flight turns by ACP session id (chunk + permission routing).
    active_turns_by_session: Mutex<HashMap<String, Arc<TurnState>>>,
    /// Legacy global caches: mirror of the most recently
    /// established/updated session, for `models()` / `config_options()`.
    models: Mutex<Value>,
    config_options: Mutex<Value>,
    last_error: Mutex<Option<String>>,
    /// Legacy global live chunk sink, used only by default-scope turns.
    /// Named scopes register their own sink per entry
    /// (`set_chunk_sink_scoped`) so concurrent turns cannot cross streams.
    /// The `u64` is the install generation (see `chunk_sink_seq`).
    ///
    /// Bounded (CR-032, [`CHUNK_SINK_CAPACITY`]): the reader
    /// `try_send`s and counts drops on full.
    chunk_sink: Mutex<Option<(u64, ChunkSender)>>,
    chunk_sink_seq: AtomicU64,
    /// Live deltas / collected chunk text dropped at a bound
    /// (CR-032); logged sparsely by `note_dropped_chunk`.
    dropped_chunks: AtomicU64,
    /// Agent -> client `session/request_permission` calls held for the
    /// user (see `PendingRequest`); a call that is not held is answered
    /// `cancelled`, never auto-allowed. Keyed by the JSON
    /// rendering of the ACP request id.
    held_requests: Mutex<HashMap<String, PendingRequest>>,
    held_seq: AtomicU64,
    /// Permission attribution registered per scope by the chat path
    /// (`set_turn_context`); a scoped turn also synthesises its own
    /// context when none was registered, so attribution never depends on
    /// a single global slot another turn could overwrite.
    turn_contexts: Mutex<HashMap<ScopeKey, TurnContext>>,
    /// Legacy single-slot context (default-scope turns and test support):
    /// `set_turn_context` fills it, `clear_turn_context` clears it and
    /// the per-scope entry it named — never another scope's.
    legacy_turn_context: Mutex<Option<TurnContext>>,
    /// Monotonic turn sequence for synthesised turn ids.
    turn_seq: AtomicU64,
    /// Last time a team-protocol frame announced the approval / prompt
    /// capability: a request only pends while a client that serves the UI
    /// was seen recently (otherwise the turn would block for nobody).
    approval_seen: Mutex<Option<std::time::Instant>>,
    prompts_seen: Mutex<Option<std::time::Instant>>,
    /// Live events bus (the same one the Ctx broadcasts on), when the
    /// host runs published. Pending approvals/questions and tool
    /// progress are announced here; without it the app never learns a
    /// tool is waiting and the request expires.
    events: Mutex<Option<tokio::sync::broadcast::Sender<(String, String)>>>,
    warmup_enabled: bool,
    idle_timeout: Option<Duration>,
    last_activity: Mutex<Option<Instant>>,
    /// Turns currently inside a scoped prompt. The idle reaper never
    /// stops the agent while one is in flight.
    active_turns: AtomicUsize,
    /// `ensure_session` calls in progress right now.
    establishing: AtomicUsize,
    ever_started: AtomicBool,
    /// Tool-less profile generation (Bun `profileGeneration`): a
    /// disposable second agent process whose
    /// `session/request_permission` calls are never held for the user
    /// and always answered `cancelled`. The main instance keeps
    /// `false`: it may hold a request for the user, and a request it
    /// does not hold is likewise answered `cancelled` — no instance
    /// ever auto-allows.
    profile_generation: bool,
    extra_env: Vec<(String, String)>,
    profile_cwd: Option<PathBuf>,
}
#[derive(Clone)]
pub struct PendingOption {
    pub option_id: String,
    pub name: String,
    pub kind: String,
}

/// The turn a held permission request belongs to.
#[derive(Clone)]
pub struct TurnContext {
    pub agent_id: String,
    pub thread_id: String,
    pub turn_id: String,
    pub cwd: String,
}

/// One agent -> client `session/request_permission` held for the user.
///
/// The agent's tool call stays blocked until the user answers (respond
/// route), the answer window lapses (expiry), or the turn ends
/// (cancellation). Only held while a capable client was seen recently;
/// otherwise the call is answered `cancelled` (never auto-allowed), so
/// a turn never blocks for a UI that is not there and no tool runs
/// without the user's answer.
#[derive(Clone)]
pub struct PendingRequest {
    /// Raw ACP JSON-RPC id, echoed verbatim on the wire.
    pub id: Value,
    /// Registry key: the JSON rendering of `id` (numbers normalised).
    pub key: String,
    /// Stable question id for the prompt projection (`q<seq>`).
    pub question_id: String,
    /// Monotonic registration sequence (list order).
    pub seq: u64,
    pub agent_id: String,
    pub thread_id: String,
    pub turn_id: String,
    pub cwd: String,
    /// ACP session the request was raised on (scope routing for
    /// cancel/reset/turn-end cleanup).
    pub session_id: String,
    /// Raw `toolCall.kind` (`execute`, `edit`, ...).
    pub tool_kind: String,
    pub title: Option<String>,
    /// Raw `toolCall.rawInput` (the command for `execute`).
    pub raw_input: Value,
    /// `toolCall.locations` paths.
    pub locations: Vec<String>,
    pub options: Vec<PendingOption>,
}

impl PendingRequest {
    /// A question when the agent offers answers instead of allow/reject:
    /// every option kind is outside the permission set. Permission
    /// requests (any `allow_*`/`reject_*` option, or none at all) are
    /// approvals.
    pub fn is_question(&self) -> bool {
        !self.options.is_empty()
            && self
                .options
                .iter()
                .all(|option| !is_permission_option_kind(&option.kind))
    }

    /// Wire `kind` of the approval projection (Bun mapping): `execute`
    /// is a command, `edit`/`delete`/`move` a file change, the rest a
    /// permission grant.
    pub fn approval_kind(&self) -> &'static str {
        match self.tool_kind.as_str() {
            "execute" => "command",
            "edit" | "delete" | "move" => "file-change",
            _ => "permissions",
        }
    }

    /// The command of an `execute` tool call: a string raw input as-is,
    /// an object `{command: "..."}`, anything else as compact JSON.
    pub fn printable_command(&self) -> Option<String> {
        match &self.raw_input {
            Value::String(text) => Some(text.clone()),
            Value::Object(_) => self
                .raw_input
                .get("command")
                .and_then(Value::as_str)
                .map(str::to_string)
                .or_else(|| serde_json::to_string(&self.raw_input).ok()),
            Value::Null => None,
            other => serde_json::to_string(other).ok(),
        }
    }

    /// Wire `AgentApproval` (pending-approval-v1 / `approval` event).
    pub fn approval_value(&self) -> Value {
        let command = if self.approval_kind() == "command" {
            self.printable_command()
        } else {
            None
        };
        let grant_root = if self.locations.len() == 1 {
            self.locations
                .first()
                .map(|path| truncate_utf16(path, 4_096))
        } else {
            None
        };
        let permissions = if self.approval_kind() == "file-change" && !self.locations.is_empty() {
            Some(json!({
                "fileSystem": {
                    "read": [],
                    "write": self
                        .locations
                        .iter()
                        .map(|path| truncate_utf16(path, 4_096))
                        .collect::<Vec<String>>(),
                },
                "network": false,
            }))
        } else {
            None
        };
        json!({
            "requestId": self.id,
            "agentId": self.agent_id,
            "threadId": self.thread_id,
            "turnId": self.turn_id,
            "kind": self.approval_kind(),
            "command": command.map(|text| truncate_utf16(&text, 100_000)),
            "cwd": truncate_utf16(&self.cwd, 4_096),
            "reason": self.title.as_deref().map(|text| truncate_utf16(text, 100_000)),
            "grantRoot": grant_root,
            "permissions": permissions,
        })
    }

    /// Wire prompt card (pending-prompts-v1 / `prompt` event): one
    /// question whose options are the ACP answer options.
    pub fn prompt_value(&self) -> Value {
        let header = self
            .title
            .as_deref()
            .filter(|text| !text.is_empty())
            .unwrap_or("Question");
        let options: Vec<Value> = self
            .options
            .iter()
            .filter(|option| !option.name.is_empty())
            .map(|option| {
                json!({
                    "label": truncate_utf16(&option.name, 1_000),
                    "description": truncate_utf16(&option.kind, 1_000),
                })
            })
            .collect();
        json!({
            "requestId": self.id,
            "agentId": self.agent_id,
            "botId": self.agent_id,
            "threadId": self.thread_id,
            "turnId": self.turn_id,
            "questions": [{
                "id": self.question_id,
                "header": truncate_utf16(header, 1_000),
                "question": truncate_utf16(header, 100_000),
                "isSecret": false,
                "options": options,
                "multiSelect": false,
            }],
        })
    }

    fn resolved_value(&self) -> Value {
        json!({
            "type": "agent-input-resolved",
            "kind": if self.is_question() { "prompt" } else { "approval" },
            "requestId": self.id,
            "botId": self.agent_id,
            "agentId": self.agent_id,
        })
    }
}

/// Error resolving a held request: no live entry with that id (or the
/// entry is of the other kind), or the reply could not be written to
/// the agent (the entry is put back so the client can retry).
#[derive(Debug, PartialEq, Eq)]
pub enum RespondError {
    Unknown,
    WriteFailed,
}

/// How long a held request waits for the user (Bun `USER_ANSWER_LIMIT_MS`).
const PENDING_TTL: std::time::Duration = std::time::Duration::from_secs(600);
/// How recently a client must have announced the approval UI for a
/// request to pend instead of being answered `cancelled`.
const PENDING_HOLD_WINDOW: std::time::Duration = std::time::Duration::from_secs(600);
/// Permission option kinds (ACP): an option of any other kind is an answer.
const PERMISSION_OPTION_KINDS: [&str; 4] =
    ["allow_once", "allow_always", "reject_once", "reject_always"];

/// `OPENCODE_CONFIG_CONTENT` for the profile-generation instance (Bun
/// `OPENCODE_PROFILE_CONFIG`): every tool denied; `bash`/`read` may ask,
/// and the ask is answered `cancelled` (see `new_profile_generation`
/// for the merge caveat).
const PROFILE_CONFIG_CONTENT: &str = r#"{"permission":{"*":"deny","bash":"ask","read":"ask"}}"#;

pub struct Acp {
    inner: Arc<Inner>,
    pub command: String,
}

/// Warm-up at boot: only the exact value `0` disables it (every other
/// value, including unset, empty and `false`, keeps the current default
/// of warming the agent). Pure so the rule is unit-testable.
pub fn parse_warmup_enabled(value: Option<&str>) -> bool {
    value != Some("0")
}

/// Idle shutdown, in seconds: unset, empty, unparsable and `0` all mean
/// "never stop the agent on its own" (`None`). Any positive value enables
/// the reaper. Pure so the rule is unit-testable.
pub fn parse_idle_timeout_s(value: Option<&str>) -> Option<u64> {
    value
        .map(str::trim)
        .filter(|text| !text.is_empty())
        .and_then(|text| text.parse::<u64>().ok())
        .filter(|seconds| *seconds > 0)
}

/// `parse_idle_timeout_s` as a `Duration`.
pub fn parse_idle_timeout(value: Option<&str>) -> Option<Duration> {
    parse_idle_timeout_s(value).map(Duration::from_secs)
}

/// Guards `establishing`: counted while an `ensure_session` is in
/// progress (concurrent scopes establish concurrently), decremented
/// on drop (every exit path, success or failure).
struct EstablishingGuard<'a> {
    flag: &'a AtomicUsize,
}

impl<'a> EstablishingGuard<'a> {
    fn new(flag: &'a AtomicUsize) -> Self {
        flag.fetch_add(1, Ordering::SeqCst);
        Self { flag }
    }
}

impl Drop for EstablishingGuard<'_> {
    fn drop(&mut self) {
        self.flag.fetch_sub(1, Ordering::SeqCst);
    }
}

/// Guards `active_turns`: counted while a scoped prompt is in flight so
/// the idle reaper never stops the agent under a running turn.
struct TurnGuard<'a> {
    count: &'a AtomicUsize,
}

impl<'a> TurnGuard<'a> {
    fn new(count: &'a AtomicUsize) -> Self {
        count.fetch_add(1, Ordering::SeqCst);
        Self { count }
    }
}

impl Drop for TurnGuard<'_> {
    fn drop(&mut self) {
        self.count.fetch_sub(1, Ordering::SeqCst);
    }
}

/// Owns one installed chunk sink (see `Acp::install_chunk_sink`): the
/// installing turn holds it for the whole turn, and dropping it — normal
/// return, error return, abort of the turn future, panic unwind — clears
/// the sink, but only while the installed sink is still this guard's
/// generation. A sink a later turn installed over it is left untouched:
/// without the generation check, cleanup after an abort could not tell
/// whose sink it was clearing. Clearing drops the sender, which closes
/// the channel and ends the turn's delta forwarder once it has drained
/// what was buffered — the same shutdown the explicit
/// `set_chunk_sink(None)` performs on the normal path.
/// Scoped counterpart of [`ChunkSinkGuard`] (see
/// `Acp::install_chunk_sink_scoped`).
pub struct ScopedChunkSinkGuard {
    entry: Arc<SessionEntry>,
    generation: u64,
}

impl Drop for ScopedChunkSinkGuard {
    fn drop(&mut self) {
        let mut slot = self
            .entry
            .chunk_sink
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let owned = matches!(
            slot.as_ref(),
            Some((generation, _)) if *generation == self.generation
        );
        let removed = if owned { slot.take() } else { None };
        drop(slot);
        drop(removed);
    }
}

pub struct ChunkSinkGuard {
    inner: Arc<Inner>,
    generation: u64,
}

impl Drop for ChunkSinkGuard {
    fn drop(&mut self) {
        // Recover from poisoning instead of leaking the sink: this runs
        // on abort/unwind paths too, where failing to clear is exactly
        // the leak the guard exists to prevent.
        let mut slot = self
            .inner
            .chunk_sink
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let owned = matches!(
            slot.as_ref(),
            Some((generation, _)) if *generation == self.generation
        );
        let removed = if owned { slot.take() } else { None };
        drop(slot);
        // Drop the sender outside the lock: closing the channel wakes
        // the forwarder, which has no business contending for this mutex.
        drop(removed);
    }
}

impl Acp {
    /// Lifecycle config from the environment (`OPENBOT_HEADLESS_WARMUP`,
    /// `OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S`).
    pub fn new(command: String) -> Self {
        Self::new_with_config(
            command,
            parse_warmup_enabled(std::env::var("OPENBOT_HEADLESS_WARMUP").ok().as_deref()),
            parse_idle_timeout(
                std::env::var("OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S")
                    .ok()
                    .as_deref(),
            ),
        )
    }

    /// Deterministic constructor (the tests use it so they do not depend
    /// on the process environment).
    pub fn new_with_config(
        command: String,
        warmup_enabled: bool,
        idle_timeout: Option<Duration>,
    ) -> Self {
        Self::build(
            command,
            warmup_enabled,
            idle_timeout,
            false,
            Vec::new(),
            None,
        )
    }

    /// Disposable tool-less instance for profile generation (side
    /// questions; Bun `createProfileClient` + `OPENCODE_PROFILE_CONFIG`
    /// in `src/backend/opencode-config.ts`): same agent command, but
    /// spawned with `OPENCODE_CONFIG_CONTENT` denying every tool
    /// (`bash`/`read` only `ask`, and the ask is answered `cancelled`
    /// by the read loop — see `agent_request_reply`). No warm-up, no
    /// idle reaper: the caller owns the whole lifecycle (spawn on
    /// first use, `shutdown_now` when done).
    ///
    /// The spawn is isolated from the host process: `current_dir` is
    /// the disposable `cwd`, inherited `OPENCODE_CONFIG` /
    /// `OPENCODE_CONFIG_DIR` pointers are removed (only the profile's
    /// own `OPENCODE_CONFIG_CONTENT` is set), and on Unix the child
    /// leads its own process group so shutdown can kill the whole
    /// tree without touching the main agent's group.
    ///
    /// Risks, documented rather than hidden:
    /// * Whether opencode merges `OPENCODE_CONFIG_CONTENT` over the
    ///   user's own config (providers included, as the Bun merge does)
    ///   is not evidenced on this host yet — verify on the PC. The
    ///   permission-cancel layer alone already matches the Bun
    ///   behaviour: no tool call can be approved here.
    /// * The disposable session may persist in opencode's own storage:
    ///   ACP here has no `deleteSession`, so killing the process is
    ///   the only cleanup. Nothing is written to this host's
    ///   projection tables.
    /// * Cold start per question, exactly like the Bun profile client.
    pub fn new_profile_generation(command: String, cwd: PathBuf) -> Self {
        Self::build(
            command,
            false,
            None,
            true,
            vec![(
                "OPENCODE_CONFIG_CONTENT".to_string(),
                PROFILE_CONFIG_CONTENT.to_string(),
            )],
            Some(cwd),
        )
    }

    fn build(
        command: String,
        warmup_enabled: bool,
        idle_timeout: Option<Duration>,
        profile_generation: bool,
        extra_env: Vec<(String, String)>,
        profile_cwd: Option<PathBuf>,
    ) -> Self {
        Self {
            inner: Arc::new(Inner {
                child: Mutex::new(None),
                stdin: AsyncMutex::new(None),
                start_lock: AsyncMutex::new(()),
                initialized: AtomicBool::new(false),
                process_alive: AtomicBool::new(false),
                process_gen: AtomicU64::new(0),
                ops_gate: RwLock::new(()),
                pending: Mutex::new(HashMap::new()),
                next_id: AtomicU64::new(1),
                sessions: Mutex::new(HashMap::new()),
                session_index: Mutex::new(HashMap::new()),
                active_turns_by_session: Mutex::new(HashMap::new()),
                models: Mutex::new(json!([])),
                config_options: Mutex::new(json!([])),
                last_error: Mutex::new(None),
                chunk_sink: Mutex::new(None),
                chunk_sink_seq: AtomicU64::new(0),
                dropped_chunks: AtomicU64::new(0),
                held_requests: Mutex::new(HashMap::new()),
                held_seq: AtomicU64::new(0),
                turn_contexts: Mutex::new(HashMap::new()),
                legacy_turn_context: Mutex::new(None),
                turn_seq: AtomicU64::new(0),
                approval_seen: Mutex::new(None),
                prompts_seen: Mutex::new(None),
                events: Mutex::new(None),
                warmup_enabled,
                idle_timeout,
                last_activity: Mutex::new(None),
                active_turns: AtomicUsize::new(0),
                establishing: AtomicUsize::new(0),
                ever_started: AtomicBool::new(false),
                profile_generation,
                extra_env,
                profile_cwd,
            }),
            command,
        }
    }
    pub fn warmup_enabled(&self) -> bool {
        self.inner.warmup_enabled
    }

    /// Idle timeout after which the reaper stops the agent (`None` =
    /// never stops on its own).
    pub fn idle_timeout(&self) -> Option<Duration> {
        self.inner.idle_timeout
    }

    /// Agent lifecycle state for `/v1/status` (`agent_state`). With
    /// warm-up off the agent is `idle` until the first turn wakes it —
    /// never `starting`: nothing is starting, and the panel must not
    /// show a spinner for an agent that is deliberately down. `failed`
    /// still wins over `idle` so a broken cold start is visible.
    pub fn agent_state(&self) -> &'static str {
        if self.session_ready() {
            return "ready";
        }
        if self.last_error().is_some() {
            return "failed";
        }
        if self.inner.establishing.load(Ordering::SeqCst) > 0 {
            return "starting";
        }
        if self.inner.warmup_enabled && !self.inner.ever_started.load(Ordering::SeqCst) {
            return "starting";
        }
        "idle"
    }

    /// Record agent activity now (session established, turn ended).
    fn note_activity(&self) {
        if let Ok(mut slot) = self.inner.last_activity.lock() {
            *slot = Some(Instant::now());
        }
    }

    /// Stop the agent when it has been idle for the whole configured
    /// timeout. Returns true when it stopped something. Never fires
    /// without a timeout, without a live session, while a turn is in
    /// flight, or while a session is being established. The session lock
    /// is held across the whole stop, in the same order (`session` then
    /// `stdin`) `ensure_session` / `reset_state` use, so no turn can
    /// start mid-stop. The next turn cold-starts the agent transparently
    /// through `ensure_session`.
    /// Stop the agent when it has been idle for the whole configured
    /// timeout. Returns true when it stopped something. Never fires
    /// without a timeout, without a live session in any scope, while a
    /// turn is in flight, or while a scoped operation holds the ops
    /// gate. The next turn in any scope cold-starts the agent
    /// transparently through `ensure_session_scoped`.
    pub async fn shutdown_if_idle(&self) -> bool {
        let Some(timeout) = self.inner.idle_timeout else {
            return false;
        };
        if self.inner.active_turns.load(Ordering::SeqCst) > 0 {
            return false;
        }
        if self.inner.establishing.load(Ordering::SeqCst) > 0 {
            return false;
        }
        if !self.session_ready() {
            return false;
        }
        let idle = self
            .inner
            .last_activity
            .lock()
            .ok()
            .and_then(|slot| *slot)
            .is_some_and(|last| last.elapsed() >= timeout);
        if !idle {
            return false;
        }
        // Write side, try-only: a scoped operation starting right now
        // wins and the reaper retries on its next tick; an operation
        // arriving while the stop runs waits on the read side and then
        // cold-starts. No turn can start mid-stop.
        let Ok(_gate) = self.inner.ops_gate.try_write() else {
            return false;
        };
        if self.inner.active_turns.load(Ordering::SeqCst) > 0 || !self.session_ready() {
            return false;
        }
        self.shutdown_now();
        // Best effort: a write wedged on the dead agent's stdin may
        // still hold the lock; the broken pipe ends it, and
        // `ensure_started` re-checks liveness before reusing the slot.
        if let Ok(mut stdin) = self.inner.stdin.try_lock() {
            *stdin = None;
        }
        if let Ok(mut models) = self.inner.models.lock() {
            *models = json!([]);
        }
        if let Ok(mut options) = self.inner.config_options.lock() {
            *options = json!([]);
        }
        self.set_error(None);
        eprintln!("acp: agent stopped after {timeout:?} idle; next turn cold-starts it");
        true
    }

    /// Whether any scope has an established ACP session. Legacy readers
    /// used this for "the agent is up"; with the pool it stays true
    /// while at least one scope's session lives, even if the default
    /// scope was reset.
    /// Whether any scoped turn is prompting right now (any scope).
    pub fn has_active_turns(&self) -> bool {
        self.inner
            .active_turns_by_session
            .lock()
            .map(|turns| !turns.is_empty())
            .unwrap_or(false)
    }

    pub fn session_ready(&self) -> bool {
        self.inner
            .sessions
            .lock()
            .map(|sessions| sessions.values().any(|entry| entry.session_id().is_some()))
            .unwrap_or(false)
    }

    /// Scopes with an established ACP session, sorted by
    /// `(agent_id, thread_id)`. The legacy default scope appears as
    /// `("", "")` while its session lives. Scopes whose entry exists
    /// but whose session is still being established (or was rotated
    /// away) are not listed.
    pub fn active_scopes(&self) -> Vec<SessionScope> {
        let mut scopes: Vec<SessionScope> = self
            .inner
            .sessions
            .lock()
            .map(|sessions| {
                sessions
                    .values()
                    .filter(|entry| entry.session_id().is_some())
                    .map(|entry| {
                        let (cwd, context_fingerprint) = entry
                            .identity
                            .lock()
                            .map(|identity| identity.clone())
                            .unwrap_or_default();
                        SessionScope {
                            agent_id: entry.key.0.clone(),
                            thread_id: entry.key.1.clone(),
                            cwd,
                            context_fingerprint,
                        }
                    })
                    .collect()
            })
            .unwrap_or_default();
        scopes.sort_by(|a, b| (&a.agent_id, &a.thread_id).cmp(&(&b.agent_id, &b.thread_id)));
        scopes
    }

    /// The pool entry for a scope, creating it on first use. The entry
    /// is keyed by `(agent_id, thread_id)` only; `cwd`/fingerprint
    /// identity is checked at session-establish time.
    fn entry_for(&self, scope: &SessionScope) -> Arc<SessionEntry> {
        let mut sessions = self
            .inner
            .sessions
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        if sessions.len() >= MAX_SESSION_ENTRIES && !sessions.contains_key(&scope.key()) {
            // Bound the pool: entries with no live session are dead
            // weight (their next turn recreates them); live sessions
            // are never pruned here.
            sessions.retain(|_, entry| entry.session_id().is_some());
        }
        Arc::clone(
            sessions
                .entry(scope.key())
                .or_insert_with(|| Arc::new(SessionEntry::new(scope))),
        )
    }

    /// Whether `entry` is still the pool's entry for its key (a
    /// `reset_scope` may have dropped it while an operation was in
    /// flight; such an operation must retry on the fresh entry instead
    /// of prompting on an orphaned session).
    fn entry_is_current(&self, entry: &Arc<SessionEntry>) -> bool {
        self.inner
            .sessions
            .lock()
            .map(|sessions| {
                sessions
                    .get(&entry.key)
                    .is_some_and(|current| Arc::ptr_eq(current, entry))
            })
            .unwrap_or(false)
    }
    pub fn install_chunk_sink(&self, sink: ChunkSender) -> ChunkSinkGuard {
        let generation = self.replace_chunk_sink(Some(sink));
        ChunkSinkGuard {
            inner: Arc::clone(&self.inner),
            generation,
        }
    }

    /// Installs (or clears, with `None`) the live chunk sink without a
    /// guard: the caller owns the cleanup and must clear it explicitly.
    /// Prefer `install_chunk_sink` wherever the sink belongs to a turn
    /// future that can be aborted. An install here still takes a fresh
    /// generation, so a stale guard from an earlier turn can never clear
    /// this sink by mistake.
    pub fn set_chunk_sink(&self, sink: Option<ChunkSender>) {
        self.replace_chunk_sink(sink);
    }

    /// Swaps the chunk sink, returning the generation assigned to the new
    /// sink (`0` when clearing; generations start at 1 and never repeat).
    fn replace_chunk_sink(&self, sink: Option<ChunkSender>) -> u64 {
        // Poison recovery, like `ChunkSinkGuard::drop`: a panic while
        // some other path held this mutex must not silently stop every
        // later install/clear from taking effect. The generation is
        // taken inside the lock so install order and generation order
        // can never disagree (two racing installs used to be able to
        // store the older generation last, leaving the newer guard
        // unable to clear a sink that was no longer its own).
        let (generation, replaced) = {
            let mut slot = self
                .inner
                .chunk_sink
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            let generation = match sink {
                Some(_) => self.inner.chunk_sink_seq.fetch_add(1, Ordering::SeqCst) + 1,
                None => 0,
            };
            let replaced = std::mem::replace(&mut *slot, sink.map(|sender| (generation, sender)));
            (generation, replaced)
        };
        // Drop the replaced sender outside the lock (see the guard).
        drop(replaced);
        generation
    }

    pub fn set_error(&self, message: Option<String>) {
        if let Ok(mut slot) = self.inner.last_error.lock() {
            *slot = message;
        }
    }

    pub fn last_error(&self) -> Option<String> {
        self.inner.last_error.lock().ok().and_then(|s| s.clone())
    }

    /// Attribute the running turn's permission requests (called by the
    /// chat path before `prompt`, cleared after it returns).
    /// Attribute a scope's permission requests (called by the chat path
    /// before prompting, cleared after). Registered under the context's
    /// own `(agent_id, thread_id)`, so concurrent turns in other scopes
    /// keep their own attribution; also fills the legacy single slot
    /// that default-scope turns and test support read.
    pub fn set_turn_context(&self, context: TurnContext) {
        if let Ok(mut contexts) = self.inner.turn_contexts.lock() {
            contexts.insert(
                (context.agent_id.clone(), context.thread_id.clone()),
                context.clone(),
            );
        }
        if let Ok(mut slot) = self.inner.legacy_turn_context.lock() {
            *slot = Some(context);
        }
    }

    /// Clear the legacy context slot and the per-scope entry it named.
    /// Other scopes' contexts are untouched. A scoped turn that never
    /// registered a context synthesises one from its scope, so clearing
    /// here can never leave a later scoped turn unattributed.
    pub fn clear_turn_context(&self) {
        let cleared = self
            .inner
            .legacy_turn_context
            .lock()
            .ok()
            .and_then(|mut slot| slot.take());
        if let Some(context) = cleared {
            if let Ok(mut contexts) = self.inner.turn_contexts.lock() {
                let key = (context.agent_id, context.thread_id);
                // Only remove the entry if it is still the one this
                // clear named; a newer turn on the same scope may have
                // registered its own since.
                if contexts
                    .get(&key)
                    .is_some_and(|current| current.turn_id == context.turn_id)
                {
                    contexts.remove(&key);
                }
            }
        }
    }

    /// Register one scope's turn context without touching the legacy
    /// slot, so concurrent scoped turns never overwrite each other's
    /// attribution. Pair with `clear_turn_context_scoped` on every exit
    /// (a guard in the caller), including abort.
    pub fn set_turn_context_scoped(&self, context: TurnContext) {
        if let Ok(mut contexts) = self.inner.turn_contexts.lock() {
            contexts.insert(
                (context.agent_id.clone(), context.thread_id.clone()),
                context,
            );
        }
    }

    /// Clear one scope's turn context, but only while it is still the
    /// named turn's: a newer turn on the same scope keeps its own.
    pub fn clear_turn_context_scoped(&self, agent_id: &str, thread_id: &str, turn_id: &str) {
        if let Ok(mut contexts) = self.inner.turn_contexts.lock() {
            let key = (agent_id.to_string(), thread_id.to_string());
            if contexts
                .get(&key)
                .is_some_and(|current| current.turn_id == turn_id)
            {
                contexts.remove(&key);
            }
        }
    }

    /// Register (or clear, with `None`) the live chunk sink for one
    /// scope. The scope's next turn captures it at prompt start and
    /// streams only that session's chunks to it; concurrent turns in
    /// other scopes use their own sinks (or the legacy global sink for
    /// the default scope). The caller owns cleanup: clear it when the
    /// turn ends, exactly like the legacy `set_chunk_sink`.
    pub fn set_chunk_sink_scoped(&self, scope: &SessionScope, sink: Option<ChunkSender>) {
        let entry = self.entry_for(scope);
        let replaced = {
            let mut slot = entry
                .chunk_sink
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            let generation = match &sink {
                Some(_) => self.inner.chunk_sink_seq.fetch_add(1, Ordering::SeqCst) + 1,
                None => 0,
            };
            std::mem::replace(&mut *slot, sink.map(|sender| (generation, sender)))
        };
        drop(replaced);
    }

    /// Install one scope's chunk sink under a guard: dropping the guard
    /// (normal end, error, abort, unwind) clears the sink, but only
    /// while it is still this guard's generation, so cleanup of an
    /// aborted turn can never clear a later same-scope turn's sink.
    pub fn install_chunk_sink_scoped(
        &self,
        scope: &SessionScope,
        sink: ChunkSender,
    ) -> ScopedChunkSinkGuard {
        let entry = self.entry_for(scope);
        let replaced = {
            let mut slot = entry
                .chunk_sink
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            let generation = self.inner.chunk_sink_seq.fetch_add(1, Ordering::SeqCst) + 1;
            let replaced = slot.replace((generation, sink));
            (generation, replaced)
        };
        drop(replaced.1);
        ScopedChunkSinkGuard {
            entry,
            generation: replaced.0,
        }
    }
    /// Attach the process-wide events bus (called by the published host
    /// after it creates the broadcast). The ACP reader has no other way
    /// to reach the app: held approvals, questions and tool progress are
    /// emitted through this sender.
    pub fn set_events(&self, tx: tokio::sync::broadcast::Sender<(String, String)>) {
        if let Ok(mut slot) = self.inner.events.lock() {
            *slot = Some(tx);
        }
    }

    pub fn note_client_capabilities(&self, caps: &[&str]) {
        let now = std::time::Instant::now();
        if caps.contains(&"pending-approval-v1") {
            if let Ok(mut slot) = self.inner.approval_seen.lock() {
                *slot = Some(now);
            }
        }
        if caps.contains(&"pending-prompts-v1") {
            if let Ok(mut slot) = self.inner.prompts_seen.lock() {
                *slot = Some(now);
            }
        }
    }

    /// Held requests, oldest first.
    pub fn pending_requests(&self) -> Vec<PendingRequest> {
        let mut entries: Vec<PendingRequest> = self
            .inner
            .held_requests
            .lock()
            .map(|held| held.values().cloned().collect())
            .unwrap_or_default();
        entries.sort_by_key(|entry| entry.seq);
        entries
    }

    /// One held approval for the read route: the entry must exist, belong
    /// to the agent, and be an approval (a question is not one).
    pub fn pending_approval(&self, agent_id: &str, request_id: &Value) -> Option<PendingRequest> {
        let key = pending_key(request_id);
        self.inner
            .held_requests
            .lock()
            .ok()
            .and_then(|held| held.get(&key).cloned())
            .filter(|entry| entry.agent_id == agent_id && !entry.is_question())
    }

    /// Hold one permission request (same path the read loop uses).
    ///
    /// Test support, deliberately not `#[cfg(test)]`: the sibling
    /// crates' tests (`openbot-features-b`/`-c`) drive it directly
    /// since they have no live agent process, and `cfg(test)` on the
    /// core only covers the core's own test build (E0599 over there).
    /// A `test-support` cargo feature would work too, but it means
    /// feature wiring in three `Cargo.toml`s plus dev-dependency
    /// feature unification to guard two methods; the plain `pub` +
    /// this note is the smaller, honest surface. Production code must
    /// not call it — the read loop is the only real producer.
    pub fn register_pending(&self, params: &Value, id: Value) -> bool {
        register_pending_request(&self.inner, Some(params), id)
    }

    /// Test support (see `register_pending` for why this is plain
    /// `pub` rather than `#[cfg(test)]` or a cargo feature): pretend
    /// the default scope's session is live, no agent process spawned.
    /// Production code must not call it.
    pub async fn set_session_id_for_test(&self, session_id: &str) {
        let entry = self.entry_for(&default_scope(""));
        *entry
            .session_id
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner()) = Some(session_id.to_string());
        if let Ok(mut index) = self.inner.session_index.lock() {
            index.insert(session_id.to_string(), entry.key.clone());
        }
        self.note_activity();
    }
    pub async fn respond_to_approval(
        &self,
        request_id: &Value,
        decision: &str,
    ) -> Result<(), RespondError> {
        let key = pending_key(request_id);
        // Non-destructive on a kind mismatch: answering a question
        // through the approval route (or vice versa) must not delete
        // the held request — peek and kind-check first, remove only
        // the exact entry that was checked.
        let Some(entry) = take_held_if(&self.inner, &key, false) else {
            return Err(RespondError::Unknown);
        };
        let reply = approval_reply(&entry, decision);
        let generation = self.inner.process_gen.load(Ordering::SeqCst);
        if let Err(error) = write_message(&self.inner, &reply).await {
            eprintln!("acp: pending approval reply failed: {error}");
            // The reply never reached the agent: put the entry back
            // (without clobbering a newer entry with the same id) so
            // the client can retry instead of losing the approval.
            // The expiry task armed at registration still bounds it.
            // Unless the write timeout killed the process meanwhile
            // (generation bumped, registry cleared): restoring then
            // would resurrect a held request for a dead agent.
            if self.inner.process_gen.load(Ordering::SeqCst) == generation {
                if let Ok(mut held) = self.inner.held_requests.lock() {
                    held.entry(key).or_insert(entry);
                }
            }
            return Err(RespondError::WriteFailed);
        }
        emit_pending_resolved(&self.inner, &entry).await;
        Ok(())
    }

    /// Answer a held question: the first selected label names the option.
    /// Unknown ids and approval entries are not prompts.
    pub async fn respond_to_prompt(
        &self,
        request_id: &Value,
        answers: &Value,
    ) -> Result<(), RespondError> {
        let key = pending_key(request_id);
        // Non-destructive on a kind mismatch (see `respond_to_approval`).
        let Some(entry) = take_held_if(&self.inner, &key, true) else {
            return Err(RespondError::Unknown);
        };
        let reply = prompt_reply(&entry, answers);
        let generation = self.inner.process_gen.load(Ordering::SeqCst);
        if let Err(error) = write_message(&self.inner, &reply).await {
            eprintln!("acp: pending prompt reply failed: {error}");
            // Same retry contract as `respond_to_approval`: restore
            // the entry (never clobbering a newer one) and report the
            // failure instead of a false success.
            // Unless the write timeout killed the process meanwhile
            // (generation bumped, registry cleared): restoring then
            // would resurrect a held request for a dead agent.
            if self.inner.process_gen.load(Ordering::SeqCst) == generation {
                if let Ok(mut held) = self.inner.held_requests.lock() {
                    held.entry(key).or_insert(entry);
                }
            }
            return Err(RespondError::WriteFailed);
        }
        emit_pending_resolved(&self.inner, &entry).await;
        Ok(())
    }
    /// Release the default scope's held requests as `cancelled`
    /// (legacy turn end). Named scopes' held requests are *not*
    /// touched: a legacy caller finishing its turn must not cancel a
    /// permission another scope's turn is waiting on. Scoped callers
    /// use `cancel_pending_scope`; a scoped prompt also releases its
    /// own scope's held requests when it ends.
    pub async fn cancel_all_pending(&self) {
        let default_session = self
            .inner
            .sessions
            .lock()
            .ok()
            .and_then(|sessions| sessions.get(&default_scope("").key()).cloned())
            .and_then(|entry| entry.session_id());
        cancel_pending_matching(&self.inner, |entry| {
            default_session.as_deref() == Some(entry.session_id.as_str())
        })
        .await;
    }

    /// Release one scope's held requests as `cancelled`
    /// (`thread_id: None` = every thread of the agent).
    pub async fn cancel_pending_scope(&self, agent_id: &str, thread_id: Option<&str>) {
        cancel_pending_matching(&self.inner, |entry| {
            entry.agent_id == agent_id && thread_id.is_none_or(|thread| entry.thread_id == thread)
        })
        .await;
    }
    pub fn models(&self) -> Value {
        self.inner
            .models
            .lock()
            .map(|m| m.clone())
            .unwrap_or(json!([]))
    }

    /// Raw `configOptions` array of the most recently
    /// established/updated session (`[]` when no session was created
    /// yet). Legacy reader; scoped callers use `config_options_scoped`.
    /// Feed it to [`session_settings_snapshot`].
    pub fn config_options(&self) -> Value {
        self.inner
            .config_options
            .lock()
            .map(|options| options.clone())
            .unwrap_or_else(|_| json!([]))
    }

    /// The scope's own cached model list (`[]` when that scope has no
    /// established session yet). Does not create the scope.
    pub fn models_scoped(&self, scope: &SessionScope) -> Value {
        self.inner
            .sessions
            .lock()
            .ok()
            .and_then(|sessions| sessions.get(&scope.key()).cloned())
            .and_then(|entry| entry.models.lock().ok().map(|models| models.clone()))
            .unwrap_or_else(|| json!([]))
    }

    /// The scope's own raw `configOptions` array (`[]` when that scope
    /// has no established session yet). Does not create the scope.
    pub fn config_options_scoped(&self, scope: &SessionScope) -> Value {
        self.inner
            .sessions
            .lock()
            .ok()
            .and_then(|sessions| sessions.get(&scope.key()).cloned())
            .and_then(|entry| {
                entry
                    .config_options
                    .lock()
                    .ok()
                    .map(|options| options.clone())
            })
            .unwrap_or_else(|| json!([]))
    }

    /// Refresh the per-entry and legacy-global config-option caches
    /// from a `session/new` / `session/set_config_option` reply.
    fn store_config_options_for(&self, entry: &SessionEntry, created_or_reply: &Value) {
        if let Some(opts) = created_or_reply
            .get("configOptions")
            .and_then(Value::as_array)
        {
            if let Ok(mut slot) = entry.config_options.lock() {
                *slot = Value::Array(opts.clone());
            }
            if let Ok(mut slot) = self.inner.config_options.lock() {
                *slot = Value::Array(opts.clone());
            }
        }
    }

    /// Spawn the agent process if needed and complete the one
    /// `initialize` handshake for this process generation. Concurrent
    /// callers serialise on `start_lock` only for spawn+handshake;
    /// session creation and prompts afterwards are multiplexed.
    pub async fn ensure_started(&self) -> anyhow::Result<()> {
        if self.inner.process_alive.load(Ordering::SeqCst)
            && self.inner.initialized.load(Ordering::SeqCst)
        {
            return Ok(());
        }
        let _start = self.inner.start_lock.lock().await;
        if self.inner.process_alive.load(Ordering::SeqCst)
            && self.inner.initialized.load(Ordering::SeqCst)
        {
            return Ok(());
        }
        if !self.inner.process_alive.load(Ordering::SeqCst) {
            self.spawn_process().await?;
        }
        if !self.inner.initialized.load(Ordering::SeqCst) {
            match self
                .request_timeout(
                    "initialize",
                    Self::initialize_params(),
                    Some(Duration::from_secs(60)),
                )
                .await
            {
                Ok(_) => {
                    self.inner.initialized.store(true, Ordering::SeqCst);
                }
                Err(error) => {
                    // A process that cannot handshake is not reusable:
                    // kill it so the next attempt cold-starts instead of
                    // queueing behind a wedged generation. Sessions on
                    // it never existed (initialize precedes session/new
                    // for a fresh process), so no scope loses context.
                    self.shutdown_now();
                    anyhow::bail!("initialize failed: {error}");
                }
            }
        }
        Ok(())
    }

    /// Spawn the child and its reader task. Caller holds `start_lock`
    /// and has checked the previous generation is not alive.
    async fn spawn_process(&self) -> anyhow::Result<()> {
        // Generation at entry: a shutdown landing during the spawn
        // bumps it, and the CAS below then refuses to install this
        // child over the shutdown (kill has an owner; spawn cannot
        // resurrect a process shutdown already claimed).
        let generation_at_entry = self.inner.process_gen.load(Ordering::SeqCst);
        let mut command = Command::new(&self.command);
        command
            .arg("acp")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .kill_on_drop(true);
        // Profile generation only: spawn isolation (see
        // `new_profile_generation`). The main instance is spawned
        // exactly as before.
        if self.inner.profile_generation {
            if let Some(cwd) = &self.inner.profile_cwd {
                command.current_dir(cwd);
            }
            command
                .env_remove("OPENCODE_CONFIG")
                .env_remove("OPENCODE_CONFIG_DIR");
            #[cfg(unix)]
            command.process_group(0);
        }
        for (key, value) in &self.inner.extra_env {
            command.env(key, value);
        }
        let mut child = command.spawn()?;
        // Only after a successful spawn: a spawn failure leaves the agent
        // "starting" (warm-up on) instead of flipping it to "idle".
        self.inner.ever_started.store(true, Ordering::SeqCst);
        let stdout = child.stdout.take().expect("stdout");
        let stdin = child.stdin.take().expect("stdin");
        let generation = generation_at_entry.wrapping_add(1);
        if self
            .inner
            .process_gen
            .compare_exchange(
                generation_at_entry,
                generation,
                Ordering::SeqCst,
                Ordering::SeqCst,
            )
            .is_err()
        {
            let mut child = child;
            let _ = child.start_kill();
            anyhow::bail!("agent shutdown during spawn");
        }
        self.inner.initialized.store(false, Ordering::SeqCst);
        *self
            .inner
            .child
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner()) = Some(child);
        {
            let mut slot = self.inner.stdin.lock().await;
            // A shutdown that landed while this spawn was installing
            // (it bumped the generation and took/killed the child)
            // wins: do not resurrect its stdin or liveness flag.
            if self.inner.process_gen.load(Ordering::SeqCst) != generation {
                *slot = None;
                anyhow::bail!("agent shutdown during spawn");
            }
            *slot = Some(Box::new(stdin));
        }
        if self.inner.process_gen.load(Ordering::SeqCst) != generation {
            anyhow::bail!("agent shutdown during spawn");
        }
        self.inner.process_alive.store(true, Ordering::SeqCst);

        let inner = Arc::clone(&self.inner);
        tokio::spawn(async move {
            let mut lines = BufReader::new(stdout).lines();
            // No read deadline, ever: a long turn with heartbeat
            // updates (or silence) is not killed by the reader. Only
            // EOF / a read error ends this loop, and that fails every
            // waiter on this generation instead of leaving it hung.
            while let Ok(Some(line)) = lines.next_line().await {
                let line = line.trim();
                if line.is_empty() {
                    continue;
                }
                let Ok(msg) = serde_json::from_str::<Value>(line) else {
                    continue;
                };
                if let Some(reply) = handle_agent_message(&inner, &msg) {
                    // Answer off the read loop: a wedged stdin
                    // must not stop chunk/response routing for
                    // every other scope.
                    let inner = Arc::clone(&inner);
                    tokio::spawn(async move {
                        if let Err(error) = write_message(&inner, &reply).await {
                            eprintln!("acp: cannot answer agent request: {error}");
                        }
                    });
                }
            }
            handle_process_eof(&inner, generation);
        });
        Ok(())
    }

    async fn write(&self, msg: &Value) -> anyhow::Result<()> {
        write_message(&self.inner, msg).await
    }

    /// Legacy request with a whole-second deadline. Scoped prompt
    /// turns use `request_timeout` directly so `None` stays uncapped.
    pub async fn request(&self, method: &str, params: Value, timeout_s: u64) -> RpcResult {
        self.request_timeout(method, params, Some(Duration::from_secs(timeout_s)))
            .await
    }

    /// One multiplexed JSON-RPC request: fresh id, own waiter, routed
    /// back by id however many scopes share the process. `timeout:
    /// None` waits without a hard cap (the waiter still wakes on EOF,
    /// shutdown, or the caller's future being dropped — dropping the
    /// future removes the waiter instead of leaking it).
    async fn request_timeout(
        &self,
        method: &str,
        params: Value,
        timeout: Option<Duration>,
    ) -> RpcResult {
        let id = self.inner.next_id.fetch_add(1, Ordering::SeqCst);
        let (tx, rx) = oneshot::channel();
        {
            let mut pending = self
                .inner
                .pending
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            if pending.len() >= MAX_PENDING_REQUESTS {
                return Err("too many in-flight agent requests".to_string());
            }
            pending.insert(id, tx);
        }
        // Removes the waiter on every exit path (timeout, write
        // failure, caller abort); a no-op once the reader took it.
        let _waiter = PendingWaiterGuard {
            inner: Arc::clone(&self.inner),
            id,
        };
        let msg = json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params});
        if let Err(e) = self.write(&msg).await {
            return Err(e.to_string());
        }
        let received = match timeout {
            Some(limit) => match tokio::time::timeout(limit, rx).await {
                Ok(received) => received,
                Err(_) => {
                    return Err(format!("{method} timed out after {limit:?}"));
                }
            },
            None => rx.await,
        };
        match received {
            Ok(result) => result,
            Err(_) => Err("agent closed the connection".into()),
        }
    }

    /// Drops one scope's ACP session so its next prompt starts a fresh
    /// context. `thread_id: None` resets every thread of the agent.
    /// Only the named scope(s) are affected: their held permission
    /// requests are released as `cancelled`, a `session/cancel` notice
    /// stops a turn still running on them, and the pool entry is
    /// dropped (an in-flight prompt on it finishes as cancelled/error
    /// and its cleanup cannot disturb the fresh entry a later prompt
    /// creates). Other scopes keep their sessions, turns and held
    /// requests.
    pub async fn reset_scope(&self, agent_id: &str, thread_id: Option<&str>) {
        let removed: Vec<Arc<SessionEntry>> = {
            let mut sessions = self
                .inner
                .sessions
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            let keys: Vec<ScopeKey> = sessions
                .keys()
                .filter(|(agent, thread)| {
                    agent == agent_id && thread_id.is_none_or(|wanted| thread == wanted)
                })
                .cloned()
                .collect();
            keys.iter().filter_map(|key| sessions.remove(key)).collect()
        };
        if let Ok(mut contexts) = self.inner.turn_contexts.lock() {
            contexts.retain(|(agent, thread), _| {
                !(agent == agent_id && thread_id.is_none_or(|wanted| thread == wanted))
            });
        }
        if agent_id.is_empty() && thread_id.is_none_or(|thread| thread.is_empty()) {
            if let Ok(mut slot) = self.inner.legacy_turn_context.lock() {
                *slot = None;
            }
        }
        let mut session_ids = Vec::new();
        for entry in &removed {
            if let Some(session_id) = entry.session_id() {
                session_ids.push(session_id);
            }
        }
        if let Ok(mut index) = self.inner.session_index.lock() {
            for session_id in &session_ids {
                index.remove(session_id);
            }
        }
        for session_id in &session_ids {
            self.send_session_cancel(session_id).await;
        }
        cancel_pending_matching(&self.inner, |entry| {
            session_ids.iter().any(|id| id == &entry.session_id)
                || (entry.agent_id == agent_id
                    && thread_id.is_none_or(|thread| entry.thread_id == thread))
        })
        .await;
    }

    /// Legacy reset: drops only the default scope's session
    /// (`POST /v1/agent-context/clear`, the app's "new chat"). Named
    /// scopes are not sabotaged; callers that own a named scope must
    /// migrate to `reset_scope`.
    pub async fn reset_session(&self) {
        self.reset_scope("", Some("")).await;
    }

    /// Ask the agent to stop the running turn(s) of one scope
    /// (`session/cancel` notification, ACP v1; `thread_id: None` =
    /// every thread of the agent). Returns true when at least one
    /// cancel notice was written; false when the scope has no known
    /// session or the notice could not be written — the caller must
    /// not treat false as "turn stopped". Other scopes' turns and held
    /// requests are untouched.
    pub async fn cancel_scope(&self, agent_id: &str, thread_id: Option<&str>) -> bool {
        let entries: Vec<Arc<SessionEntry>> = self
            .inner
            .sessions
            .lock()
            .map(|sessions| {
                sessions
                    .values()
                    .filter(|entry| {
                        entry.key.0 == agent_id
                            && thread_id.is_none_or(|thread| entry.key.1 == thread)
                    })
                    .cloned()
                    .collect()
            })
            .unwrap_or_default();
        let mut sent_any = false;
        let mut session_ids = Vec::new();
        for entry in &entries {
            let Some(session_id) = entry.session_id() else {
                continue;
            };
            // Owner revalidation (check-then-act): the snapshot above
            // may be stale — the entry may have been reset out of the
            // pool or its session rotated since. Only cancel a session
            // that is still this entry's live session, so a cancel
            // aimed at a finished turn can never land on (or claim to
            // have stopped) a newer turn that reused the scope.
            if !self.entry_is_current(entry)
                || entry.session_id().as_deref() != Some(session_id.as_str())
            {
                continue;
            }
            if self.send_session_cancel(&session_id).await {
                sent_any = true;
            }
            session_ids.push(session_id);
        }
        // A stopped turn must not leave its permission request
        // hanging: the agent's blocked tool call gets `cancelled` so
        // it can finish stopping. Only this scope's requests (matched
        // by session, or by agent/thread for a held request whose
        // session was already rotated away). The legacy default scope
        // matches by session only, since its turns carry the real
        // agent/thread in their context.
        cancel_pending_matching(&self.inner, |entry| {
            session_ids.iter().any(|id| id == &entry.session_id)
                || (!agent_id.is_empty()
                    && entry.agent_id == agent_id
                    && thread_id.is_none_or(|thread| entry.thread_id == thread))
        })
        .await;
        sent_any
    }

    /// Legacy cancel: stops only the default scope's turn. A named
    /// scope's running turn is deliberately not reachable from here;
    /// its owner must call `cancel_scope`.
    pub async fn cancel(&self) -> bool {
        self.cancel_scope("", Some("")).await
    }

    /// One bounded `session/cancel` write. Bounded because a wedged
    /// agent that stopped reading stdin must not park the cancel/reset
    /// path behind a full pipe; cancelling a write mid-line can leave
    /// a partial frame, which only happens when the agent is already
    /// not reading.
    async fn send_session_cancel(&self, session_id: &str) -> bool {
        let notice = json!({
            "jsonrpc": "2.0",
            "method": "session/cancel",
            "params": { "sessionId": session_id },
        });
        match write_message_timeout(&self.inner, &notice, CANCEL_WRITE_TIMEOUT).await {
            Ok(()) => true,
            Err(e) => {
                eprintln!("acp: session/cancel write failed: {e}");
                false
            }
        }
    }
    fn initialize_params() -> Value {
        json!({
            "protocolVersion": 1,
            "clientCapabilities": {},
            "clientInfo": { "name": "openbot-headlessd", "version": env!("CARGO_PKG_VERSION") }
        })
    }

    /// Parameters for the ACP `session/new` request. The host contributes no
    /// MCP servers of its own — the agent's MCPs come from the user's
    /// opencode config — so the list is honestly empty.
    fn session_new_params(cwd: &str) -> Value {
        json!({ "cwd": cwd, "mcpServers": [] })
    }

    /// Legacy ensure: the default scope's session for `cwd`. A `cwd`
    /// change rotates the default session (cwd is part of the scope
    /// identity); named scopes are unaffected.
    pub async fn ensure_session(&self, cwd: &str) -> anyhow::Result<String> {
        let _gate = self.inner.ops_gate.read().await;
        let scope = default_scope(cwd);
        let (_, session_id) = self.ensure_session_scoped(&scope).await?;
        Ok(session_id)
    }

    /// The scope's live ACP session, creating or rotating it as
    /// needed. Concurrent scopes create their sessions concurrently
    /// (multiplexed `session/new`); the same scope serialises on its
    /// establish lock. Retries on a fresh pool entry when a
    /// `reset_scope` dropped the entry mid-establish, cancelling the
    /// orphaned session instead of prompting on it.
    async fn ensure_session_scoped(
        &self,
        scope: &SessionScope,
    ) -> anyhow::Result<(Arc<SessionEntry>, String)> {
        loop {
            let entry = self.entry_for(scope);
            let session_id = self.establish_session(&entry, scope).await?;
            if self.entry_is_current(&entry) {
                return Ok((entry, session_id));
            }
            // Reset while establishing: this session belongs to no
            // pool entry any more. Cancel it and retry fresh.
            self.send_session_cancel(&session_id).await;
            if let Ok(mut index) = self.inner.session_index.lock() {
                index.remove(&session_id);
            }
        }
    }

    /// Establish (or reuse/rotate) `entry`'s session for `scope`.
    /// Prompt and set-model/config callers hold the entry's turn lock,
    /// so identity rotation only happens between turns; the legacy
    /// `ensure_session` path may rotate a default-scope session whose
    /// turn is running if it presents a new identity — presenting a
    /// new fingerprint *is* the invalidation request.
    async fn establish_session(
        &self,
        entry: &Arc<SessionEntry>,
        scope: &SessionScope,
    ) -> anyhow::Result<String> {
        // Warm fast path: a live session for this exact identity needs
        // no establish lock at all, so a cold start in another scope
        // (or a queued rotation here) never parks a warm turn behind
        // the ~180 s cold-start bound. The locked path below re-checks
        // everything, so a race here only falls through to it.
        if self.inner.process_alive.load(Ordering::SeqCst) {
            let identity_matches = entry
                .identity
                .lock()
                .map(|identity| identity.0 == scope.cwd && identity.1 == scope.context_fingerprint)
                .unwrap_or(false);
            if identity_matches {
                if let Some(session_id) = entry.session_id() {
                    return Ok(session_id);
                }
            }
        }
        let _establish = entry.establish_lock.lock().await;
        let identity_matches = entry
            .identity
            .lock()
            .map(|identity| identity.0 == scope.cwd && identity.1 == scope.context_fingerprint)
            .unwrap_or(false);
        if !identity_matches {
            // Identity changed: rotate this scope only. The old
            // session is abandoned (cancelled best-effort) and its
            // held requests released; no other scope is touched.
            let old_session = entry
                .session_id
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner())
                .take();
            if let Ok(mut identity) = entry.identity.lock() {
                *identity = (scope.cwd.clone(), scope.context_fingerprint.clone());
            }
            if let Ok(mut models) = entry.models.lock() {
                *models = json!([]);
            }
            if let Ok(mut options) = entry.config_options.lock() {
                *options = json!([]);
            }
            if let Some(old_session) = old_session {
                if let Ok(mut index) = self.inner.session_index.lock() {
                    index.remove(&old_session);
                }
                self.send_session_cancel(&old_session).await;
                cancel_pending_matching(&self.inner, |held| held.session_id == old_session).await;
            }
        }
        if let Some(session_id) = entry.session_id() {
            if self.inner.process_alive.load(Ordering::SeqCst) {
                return Ok(session_id);
            }
            // Process died under this session (EOF cleanup may not
            // have run yet): the id is stale, fall through and
            // re-establish on the new process.
            *entry
                .session_id
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner()) = None;
            if let Ok(mut index) = self.inner.session_index.lock() {
                index.remove(&session_id);
            }
        }
        let _establishing = EstablishingGuard::new(&self.inner.establishing);
        self.ensure_started().await?;
        let created = self
            .request_timeout(
                "session/new",
                Self::session_new_params(&scope.cwd),
                Some(Duration::from_secs(120)),
            )
            .await
            .map_err(|e| anyhow::anyhow!("session/new failed: {e}"))?;
        let id = created
            .get("sessionId")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string();
        if id.is_empty() {
            anyhow::bail!("session/new returned no sessionId: {created}");
        }
        self.store_config_options_for(entry, &created);
        // The Bun host exposes `models`; the ACP agent we run reports
        // the model list as the `model` config option instead.
        // Normalise both shapes.
        if let Some(models) = normalise_models(&created) {
            if let Ok(mut slot) = entry.models.lock() {
                *slot = models.clone();
            }
            if let Ok(mut slot) = self.inner.models.lock() {
                *slot = models;
            }
        }
        *entry
            .session_id
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner()) = Some(id.clone());
        if let Ok(mut index) = self.inner.session_index.lock() {
            index.insert(id.clone(), entry.key.clone());
        }
        self.set_error(None);
        self.note_activity();
        Ok(id)
    }

    /// Establish the scope's session while holding its turn lock, so a
    /// config change (`set_model_scoped`, `set_config_option_value`)
    /// can never land in the middle of a running turn on that session:
    /// it queues FIFO behind the turn and applies between turns, the
    /// same serialisation prompts get. Retries on a fresh pool entry
    /// when a `reset_scope` dropped the entry mid-establish (mirrors
    /// `prompt_scoped_once`). Caller holds the ops gate.
    async fn establish_under_turn_lock(
        &self,
        scope: &SessionScope,
    ) -> anyhow::Result<(Arc<SessionEntry>, String, tokio::sync::OwnedMutexGuard<()>)> {
        loop {
            let entry = self.entry_for(scope);
            let turn_guard = Arc::clone(&entry.turn_lock).lock_owned().await;
            if !self.entry_is_current(&entry) {
                continue;
            }
            let session = self.establish_session(&entry, scope).await?;
            if !self.entry_is_current(&entry) {
                self.send_session_cancel(&session).await;
                if let Ok(mut index) = self.inner.session_index.lock() {
                    index.remove(&session);
                }
                continue;
            }
            return Ok((entry, session, turn_guard));
        }
    }

    /// Set the model on the scope's session (`session/set_config_option`
    /// with `configId: "model"`), creating the session first if needed.
    /// Takes the scope's turn lock: a switch requested while a turn is
    /// running queues behind it and applies between turns, never
    /// mid-turn (whether a mid-turn switch would affect the running
    /// turn is agent semantics this host no longer gambles on).
    pub async fn set_model_scoped(
        &self,
        scope: &SessionScope,
        value: &str,
    ) -> anyhow::Result<Value> {
        let _gate = self.inner.ops_gate.read().await;
        let (entry, session, _turn_guard) = self.establish_under_turn_lock(scope).await?;
        let result = self
            .request_timeout(
                "session/set_config_option",
                json!({ "sessionId": session, "configId": "model", "value": value }),
                Some(Duration::from_secs(60)),
            )
            .await
            .map_err(|e| anyhow::anyhow!("set model failed: {e}"))?;
        // Acceptance check: when the reply's `configOptions` carry a
        // `model` entry, its `currentValue` must be what was asked
        // for — silently prompting on a different model than the
        // agent's is worse than failing the turn. No model entry in
        // the reply is no evidence either way and keeps the old
        // behaviour.
        if !model_accepted(&result, value) {
            anyhow::bail!("set model not accepted: asked {value}, reply {result}");
        }
        for slot in [&entry.models, &self.inner.models] {
            if let Ok(mut models) = slot.lock() {
                if let Some(obj) = models.as_object_mut() {
                    obj.insert("currentModelId".into(), json!(value));
                }
            }
        }
        self.store_config_options_for(&entry, &result);
        Ok(result)
    }

    /// Legacy set-model on the default scope.
    pub async fn set_model(&self, value: &str, cwd: &str) -> anyhow::Result<Value> {
        self.set_model_scoped(&default_scope(cwd), value).await
    }

    /// Apply one string session config option on the scope's session
    /// and refresh the cached raw list from the reply. (Boolean
    /// options keep the legacy `set_config_option` path, which carries
    /// the explicit `"type": "boolean"` marker mirroring the Bun host.)
    pub async fn set_config_option_scoped(
        &self,
        scope: &SessionScope,
        option_id: &str,
        value: &Value,
    ) -> anyhow::Result<Value> {
        self.set_config_option_value(scope, option_id, value).await
    }

    async fn set_config_option_value(
        &self,
        scope: &SessionScope,
        config_id: &str,
        value: &Value,
    ) -> anyhow::Result<Value> {
        let _gate = self.inner.ops_gate.read().await;
        // Same turn-lock serialisation as `set_model_scoped`: a config
        // change never lands mid-turn on the scope's session.
        let (entry, session, _turn_guard) = self.establish_under_turn_lock(scope).await?;
        let params = if value.is_boolean() {
            json!({ "sessionId": session, "configId": config_id, "value": value, "type": "boolean" })
        } else {
            json!({ "sessionId": session, "configId": config_id, "value": value })
        };
        let result = self
            .request_timeout(
                "session/set_config_option",
                params,
                Some(Duration::from_secs(60)),
            )
            .await
            .map_err(|e| anyhow::anyhow!("set_config_option {config_id} failed: {e}"))?;
        self.store_config_options_for(&entry, &result);
        Ok(result)
    }

    /// Legacy set-config-option on the default scope.
    pub async fn set_config_option(
        &self,
        config_id: &str,
        value: &Value,
        cwd: &str,
    ) -> anyhow::Result<Value> {
        self.set_config_option_value(&default_scope(cwd), config_id, value)
            .await
    }

    /// One scoped prompt turn. Concurrent turns in different scopes
    /// multiplex on the one agent process; turns in the same scope
    /// queue FIFO on that scope's turn lock.
    ///
    /// `prompt` accepts:
    /// * a JSON string — converted to one `{type: "text", text}` block;
    /// * an array of ACP content blocks, passed through verbatim
    ///   (text, image `{type: "image", data, mimeType}`, resource, ...);
    /// * a single content-block object — wrapped into a one-block array.
    ///
    /// Anything else (number, bool, null, empty array) is an error
    /// before anything is sent.
    ///
    /// `timeout: None` means no hard cap: the turn runs until the agent
    /// answers, the scope is cancelled/reset, the process dies, or the
    /// caller drops the future (which cancels the turn on its session).
    /// `timeout: Some(d)` caps only this turn: on expiry the scope's
    /// session is cancelled and invalidated (the next prompt on the
    /// scope starts fresh, since the agent may still be winding the
    /// cancelled turn down) and an error is returned; other scopes are
    /// untouched and the process is not restarted.
    ///
    /// One restart-and-retry is kept for transport death (a killed
    /// agent leaves a broken pipe), but only when restarting cannot
    /// sabotage another scope: the process is already dead, or no
    /// other scope has an active turn or an established session. Note
    /// the inherited caveat: if the transport died after the agent ran
    /// tools but before it answered, the retry re-sends the prompt.
    pub async fn prompt_scoped(
        &self,
        scope: &SessionScope,
        prompt: Value,
        timeout: Option<Duration>,
    ) -> anyhow::Result<(String, String)> {
        let blocks = normalise_prompt_blocks(prompt)?;
        let _gate = self.inner.ops_gate.read().await;
        match self.prompt_scoped_once(scope, &blocks, timeout).await {
            Ok(value) => Ok(value),
            Err(error) => {
                let message = error.to_string();
                if !is_transport_failure(&message) {
                    return Err(error);
                }
                if !self.should_restart_for_retry(scope) {
                    eprintln!(
                        "agent transport failed ({message}); not restarting: other scopes are live"
                    );
                    return Err(error);
                }
                eprintln!(
                    "agent transport failed ({message}); restarting the agent and retrying once"
                );
                self.reset_state().await;
                self.prompt_scoped_once(scope, &blocks, timeout)
                    .await
                    .map_err(|e2| anyhow::anyhow!("prompt failed after restart: {e2}"))
            }
        }
    }

    /// Legacy prompt on the default scope, with an explicit
    /// whole-second cap (the historical contract). New callers that
    /// want no cap use `prompt_scoped(.., None)`.
    pub async fn prompt(
        &self,
        text: &str,
        cwd: &str,
        timeout_s: u64,
    ) -> anyhow::Result<(String, String)> {
        self.prompt_scoped(
            &default_scope(cwd),
            Value::String(text.to_string()),
            Some(Duration::from_secs(timeout_s)),
        )
        .await
    }

    /// Whether a transport-failure retry may restart the process
    /// without sabotaging another scope (see `prompt_scoped`).
    fn should_restart_for_retry(&self, scope: &SessionScope) -> bool {
        let other_active = self
            .inner
            .active_turns_by_session
            .lock()
            .map(|turns| turns.values().any(|turn| turn.key != scope.key()))
            .unwrap_or(false);
        let other_established = self
            .inner
            .sessions
            .lock()
            .map(|sessions| {
                sessions
                    .values()
                    .any(|entry| entry.key != scope.key() && entry.session_id().is_some())
            })
            .unwrap_or(false);
        restart_is_safe(
            self.inner.process_alive.load(Ordering::SeqCst),
            other_active,
            other_established,
        )
    }

    async fn prompt_scoped_once(
        &self,
        scope: &SessionScope,
        blocks: &Value,
        timeout: Option<Duration>,
    ) -> anyhow::Result<(String, String)> {
        // Counted for the whole turn so the idle reaper never stops
        // the agent under a running prompt (including cold start).
        let _turn = TurnGuard::new(&self.inner.active_turns);
        loop {
            let entry = self.entry_for(scope);
            // Same-scope FIFO; other scopes never wait here.
            let _turn_lock = entry.turn_lock.lock().await;
            if !self.entry_is_current(&entry) {
                // Reset while queued: retry on the fresh entry.
                continue;
            }
            let session = self.establish_session(&entry, scope).await?;
            if !self.entry_is_current(&entry) {
                self.send_session_cancel(&session).await;
                if let Ok(mut index) = self.inner.session_index.lock() {
                    index.remove(&session);
                }
                continue;
            }
            return self
                .run_turn(scope, &entry, &session, blocks, timeout)
                .await;
        }
    }

    /// The prompt request itself, with this turn's own chunk/sink/
    /// context registration. Caller holds the scope's turn lock and
    /// the ops gate.
    async fn run_turn(
        &self,
        scope: &SessionScope,
        entry: &Arc<SessionEntry>,
        session: &str,
        blocks: &Value,
        timeout: Option<Duration>,
    ) -> anyhow::Result<(String, String)> {
        let context = self.resolve_turn_context(scope);
        let sink = if scope.is_default() {
            // Legacy turns stream through the global sink; a sink
            // registered for the default scope explicitly wins.
            entry
                .chunk_sink
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner())
                .as_ref()
                .map(|(_, tx)| tx.clone())
                .or_else(|| {
                    self.inner
                        .chunk_sink
                        .lock()
                        .unwrap_or_else(|poisoned| poisoned.into_inner())
                        .as_ref()
                        .map(|(_, tx)| tx.clone())
                })
        } else {
            entry
                .chunk_sink
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner())
                .as_ref()
                .map(|(_, tx)| tx.clone())
        };
        let turn = Arc::new(TurnState {
            key: scope.key(),
            context,
            chunks: Mutex::new((Vec::new(), 0)),
            sink,
        });
        {
            let mut turns = self
                .inner
                .active_turns_by_session
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            if turns.contains_key(session) {
                // Two scopes sharing one ACP session id would mix
                // chunks and permissions; refuse instead of guessing.
                anyhow::bail!("acp session {session} already has an active turn");
            }
            turns.insert(session.to_string(), Arc::clone(&turn));
        }
        // Unregisters the turn on every exit; if the future is dropped
        // mid-turn (caller abort), it also cancels the turn on its
        // session so the next same-scope prompt does not race a zombie.
        let mut registration = TurnRegistrationGuard {
            inner: Arc::clone(&self.inner),
            session_id: session.to_string(),
            turn: Arc::clone(&turn),
            completed: false,
        };
        let started = Instant::now();
        let result = self
            .request_timeout(
                "session/prompt",
                json!({ "sessionId": session, "prompt": blocks }),
                timeout,
            )
            .await;
        registration.completed = true;
        drop(registration);
        // The turn is over either way: release only this scope's held
        // requests (a stray held call must not block the next turn),
        // and restart the idle clock.
        cancel_pending_matching(&self.inner, |held| held.session_id == session).await;
        self.note_activity();
        let reply = turn
            .chunks
            .lock()
            .map(|chunks| chunks.0.join(""))
            .unwrap_or_default();
        match result {
            Ok(value) => {
                let stop = value
                    .get("stopReason")
                    .and_then(Value::as_str)
                    .unwrap_or("end_turn")
                    .to_string();
                Ok((reply, stop))
            }
            Err(error) => {
                if error.contains("timed out") {
                    // Explicit caller cap hit: cancel and invalidate
                    // only this scope's session (see `prompt_scoped`).
                    self.send_session_cancel(session).await;
                    if entry.session_id().as_deref() == Some(session) {
                        *entry
                            .session_id
                            .lock()
                            .unwrap_or_else(|poisoned| poisoned.into_inner()) = None;
                        if let Ok(mut index) = self.inner.session_index.lock() {
                            index.remove(session);
                        }
                    }
                }
                anyhow::bail!(
                    "prompt failed after {:.1}s: {error}",
                    started.elapsed().as_secs_f32()
                )
            }
        }
    }

    /// Permission attribution for a turn: the context registered for
    /// the scope (or the legacy slot for the default scope), else one
    /// synthesised from the scope itself.
    fn resolve_turn_context(&self, scope: &SessionScope) -> TurnContext {
        if let Ok(contexts) = self.inner.turn_contexts.lock() {
            if let Some(context) = contexts.get(&scope.key()) {
                return context.clone();
            }
        }
        if scope.is_default() {
            if let Ok(slot) = self.inner.legacy_turn_context.lock() {
                if let Some(context) = slot.as_ref() {
                    return context.clone();
                }
            }
        }
        let seq = self.inner.turn_seq.fetch_add(1, Ordering::SeqCst);
        TurnContext {
            agent_id: scope.agent_id.clone(),
            thread_id: scope.thread_id.clone(),
            turn_id: format!("acp-turn-{seq}"),
            cwd: scope.cwd.clone(),
        }
    }
    /// Clear everything that refers to the current process generation
    /// and take the child out. Dropping the pending senders wakes
    /// every waiter with "agent closed the connection" instead of
    /// leaving it hung; sessions, active-turn registrations and held
    /// requests belong to the dead process and go with it.
    /// `full` (shutdown) also drops the legacy chunk sink and turn
    /// contexts; a transport restart keeps them so the retried turn
    /// keeps streaming and its attribution.
    fn take_child_for_shutdown(&self, full: bool) -> Option<Child> {
        take_child_for_shutdown_inner(&self.inner, full)
    }

    /// Kill the agent process and close every scope. Deliberately
    /// synchronous: awaiting a mutable lock here could sit behind a
    /// warm-up request for up to a minute and turn a SIGTERM into a
    /// 20 s stop. start_kill only signals; the OS reaps the child.
    /// A profile-generation child leads its own process group (see
    /// `spawn_process`), so the group is killed too and no grandchild
    /// survives; the main agent shares the host's group and is only
    /// signalled itself, exactly as before.
    pub fn shutdown_now(&self) {
        if let Some(mut child) = self.take_child_for_shutdown(true) {
            if self.inner.profile_generation {
                if let Some(pid) = child.id() {
                    kill_process_group(pid);
                }
            }
            let _ = child.start_kill();
        }
    }

    /// Kill the agent process and wait (bounded) for it to be reaped.
    /// The disposable profile lifecycle uses this before removing its
    /// tmp cwd and releasing its generation slot: `shutdown_now` only
    /// signals, so the process — and anything it spawned into its
    /// group — could still be writing into the tmp dir while it is
    /// deleted and the slot handed to the next question. Idempotent:
    /// a second call finds no child and returns at once, which is
    /// what makes it safe for a drop guard to race the normal path.
    pub async fn shutdown_and_wait(&self) {
        let Some(mut child) = self.take_child_for_shutdown(true) else {
            return;
        };
        if self.inner.profile_generation {
            if let Some(pid) = child.id() {
                kill_process_group(pid);
            }
        }
        let _ = child.start_kill();
        // SIGKILL cannot be caught, so the wait only stretches when
        // the kernel is slow to reap; the bound keeps a pathological
        // child from parking the cleanup (and the slot) forever.
        if tokio::time::timeout(SHUTDOWN_WAIT_TIMEOUT, child.wait())
            .await
            .is_err()
        {
            eprintln!("acp: agent did not exit within {SHUTDOWN_WAIT_TIMEOUT:?} of SIGKILL");
        }
        // Best effort: a write wedged on the dead agent's stdin may
        // still hold the lock; the broken pipe ends it on its own.
        if let Ok(mut stdin) = self.inner.stdin.try_lock() {
            *stdin = None;
        }
    }

    /// Transport restart: kill the process and clear its state, but
    /// keep the legacy sink/contexts for the retried turn. Only called
    /// when `should_restart_for_retry` proved no live scope can be
    /// sabotaged (or the process is already dead).
    async fn reset_state(&self) {
        if let Some(mut child) = self.take_child_for_shutdown(false) {
            if self.inner.profile_generation {
                if let Some(pid) = child.id() {
                    kill_process_group(pid);
                }
            }
            let _ = child.start_kill();
        }
        // The stdin slot must be empty before the retry spawns; a
        // wedged writer on the dead pipe errors out once the child is
        // killed, so this wait is bounded by the pipe breaking.
        *self.inner.stdin.lock().await = None;
    }
}

/// `Acp::take_child_for_shutdown` on the bare `Inner`, so the stdin
/// write path can kill a wedged process without an `Acp` handle.
/// Exactly one caller wins the child (the slot is taken under its
/// lock); every caller still clears the generation state, which is
/// idempotent.
fn take_child_for_shutdown_inner(inner: &Inner, full: bool) -> Option<Child> {
    inner.process_alive.store(false, Ordering::SeqCst);
    inner.initialized.store(false, Ordering::SeqCst);
    // Invalidate the generation so the reader's EOF cleanup for
    // the old process cannot clear a restarted one's state.
    inner.process_gen.fetch_add(1, Ordering::SeqCst);
    let child = inner
        .child
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
        .take();
    if let Ok(mut pending) = inner.pending.lock() {
        pending.clear();
    }
    if let Ok(mut held) = inner.held_requests.lock() {
        held.clear();
    }
    if let Ok(mut turns) = inner.active_turns_by_session.lock() {
        turns.clear();
    }
    if let Ok(mut sessions) = inner.sessions.lock() {
        sessions.clear();
    }
    if let Ok(mut index) = inner.session_index.lock() {
        index.clear();
    }
    if full {
        if let Ok(mut contexts) = inner.turn_contexts.lock() {
            contexts.clear();
        }
        if let Ok(mut slot) = inner.legacy_turn_context.lock() {
            *slot = None;
        }
        let sink = inner
            .chunk_sink
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .take();
        drop(sink);
    }
    child
}

/// Kill the current process generation outright (wedged stdin): the
/// same state clearing as a full shutdown, plus the signal. The next
/// operation cold-starts a fresh process.
fn kill_wedged_process(inner: &Inner) {
    if let Some(mut child) = take_child_for_shutdown_inner(inner, true) {
        if inner.profile_generation {
            if let Some(pid) = child.id() {
                kill_process_group(pid);
            }
        }
        let _ = child.start_kill();
    }
}

/// Removes a request's waiter from `pending` on drop (timeout, write
/// failure, caller abort). A no-op once the reader delivered the
/// response and took the sender.
struct PendingWaiterGuard {
    inner: Arc<Inner>,
    id: u64,
}

impl Drop for PendingWaiterGuard {
    fn drop(&mut self) {
        let mut pending = self
            .inner
            .pending
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        pending.remove(&self.id);
    }
}

/// Unregisters an in-flight turn on drop. When the turn did not
/// complete (the prompt future was aborted), it also cancels the turn
/// on its session and releases its held requests, spawned off the
/// drop so cleanup never blocks an unwind.
struct TurnRegistrationGuard {
    inner: Arc<Inner>,
    session_id: String,
    turn: Arc<TurnState>,
    completed: bool,
}

impl Drop for TurnRegistrationGuard {
    fn drop(&mut self) {
        if let Ok(mut turns) = self.inner.active_turns_by_session.lock() {
            // Only remove our own registration (a newer turn on the
            // same session id must not be unregistered by a stale
            // guard).
            if turns
                .get(&self.session_id)
                .is_some_and(|turn| Arc::ptr_eq(turn, &self.turn))
            {
                turns.remove(&self.session_id);
            }
        }
        if !self.completed {
            if let Ok(handle) = tokio::runtime::Handle::try_current() {
                let inner = Arc::clone(&self.inner);
                let session_id = self.session_id.clone();
                handle.spawn(async move {
                    let notice = json!({
                        "jsonrpc": "2.0",
                        "method": "session/cancel",
                        "params": { "sessionId": session_id },
                    });
                    let _ = write_message_timeout(&inner, &notice, CANCEL_WRITE_TIMEOUT).await;
                    cancel_pending_matching(&inner, |held| held.session_id == session_id).await;
                });
            }
        }
    }
}

/// Count one chunk dropped at a bound, logging only the first and
/// every 256th so a flooding agent cannot flood the log either.
fn note_dropped_chunk(inner: &Inner) {
    let dropped = inner.dropped_chunks.fetch_add(1, Ordering::SeqCst) + 1;
    if dropped == 1 || dropped % 256 == 0 {
        eprintln!("acp: chunk dropped at bound (total {dropped})");
    }
}

/// Route one agent -> client message. Returns a reply frame the
/// reader must write back (agent requests that were not held), or
/// `None` for notifications, responses and held requests.
///
/// Routing is the multiplexing core: responses by JSON-RPC id,
/// `session/update` chunks by `params.sessionId` to the owning turn,
/// `session/request_permission` by `params.sessionId` to the owning
/// turn's context. Nothing falls back to a global chunk bucket, so a
/// chunk for an unknown/idle session is dropped rather than leaking
/// into another scope's reply.
fn handle_agent_message(inner: &Arc<Inner>, msg: &Value) -> Option<Value> {
    // Agent -> client request. The JSON-RPC id spaces are independent,
    // so an id that also exists in `pending` (a `session/prompt` in
    // flight) must never be resolved here.
    if let (Some(method), Some(id)) = (
        msg.get("method").and_then(Value::as_str),
        msg.get("id").cloned(),
    ) {
        if method == "session/request_permission"
            && !inner.profile_generation
            && register_pending_request(inner, msg.get("params"), id.clone())
        {
            return None;
        }
        return Some(agent_request_reply(method, id));
    }
    if let Some(method) = msg.get("method").and_then(Value::as_str) {
        if method == "session/update" {
            handle_session_update(inner, msg);
        }
        return None;
    }
    if let Some(id) = msg.get("id").and_then(Value::as_u64) {
        let tx = inner
            .pending
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .remove(&id);
        if let Some(tx) = tx {
            let out = if let Some(err) = msg.get("error") {
                Err(err.to_string())
            } else {
                Ok(msg.get("result").cloned().unwrap_or(Value::Null))
            };
            let _ = tx.send(out);
        }
    }
    None
}

/// Translate one tool call update into a `turn-progress` frame for the
/// app: the run keeps the user informed while a long command/file edit
/// is in flight, instead of minutes of silence. Only the start of a
/// tool call and its terminal state are announced; intermediate
/// progress would only repeat the same line.
fn forward_tool_progress(inner: &Arc<Inner>, msg: &Value) {
    let Some(session_id) = msg.pointer("/params/sessionId").and_then(Value::as_str) else {
        return;
    };
    let turn = inner
        .active_turns_by_session
        .lock()
        .ok()
        .and_then(|turns| turns.get(session_id).cloned());
    let Some(turn) = turn else {
        return;
    };
    let Some(update) = msg.pointer("/params/update") else {
        return;
    };
    let kind = update
        .get("sessionUpdate")
        .and_then(Value::as_str)
        .unwrap_or("");
    let status = update.get("status").and_then(Value::as_str).unwrap_or("");
    let terminal = matches!(status, "completed" | "failed");
    if kind == "tool_call_update" && !terminal {
        return;
    }
    let detail = update
        .get("title")
        .and_then(Value::as_str)
        .filter(|text| !text.is_empty())
        .map(|text| truncate_utf16(text, 1_000))
        .or_else(|| match status {
            "completed" => Some("ferramenta concluída".to_string()),
            "failed" => Some("ferramenta falhou".to_string()),
            _ => None,
        });
    let Some(detail) = detail else { return };
    send_pending_event(
        inner,
        json!({
            "type": "turn-progress",
            "botId": turn.context.agent_id,
            "agentId": turn.context.agent_id,
            "threadId": turn.context.thread_id,
            "turnId": turn.context.turn_id,
            "detail": detail,
            "running": !terminal,
        }),
    );
}

/// Collect one `session/update` into the owning turn (and its sink).
/// Thoughts and user echoes share the `content.text` shape; only the
/// assistant's own message belongs in the reply.
fn handle_session_update(inner: &Arc<Inner>, msg: &Value) {
    let Some(session_id) = msg.pointer("/params/sessionId").and_then(Value::as_str) else {
        return;
    };
    let kind = msg
        .pointer("/params/update/sessionUpdate")
        .and_then(Value::as_str);
    if matches!(kind, Some("tool_call") | Some("tool_call_update")) {
        forward_tool_progress(inner, msg);
        return;
    }
    if !matches!(kind, None | Some("agent_message_chunk")) {
        return;
    }
    let Some(text) = msg
        .pointer("/params/update/content/text")
        .and_then(Value::as_str)
    else {
        return;
    };
    let turn = inner
        .active_turns_by_session
        .lock()
        .ok()
        .and_then(|turns| turns.get(session_id).cloned());
    let Some(turn) = turn else {
        // No turn owns this session right now (late chunk after
        // stopReason, background update): dropping it is what keeps
        // it out of the next turn's — or another scope's — reply.
        return;
    };
    if let Ok(mut chunks) = turn.chunks.lock() {
        if chunks.1.saturating_add(text.len()) <= MAX_TURN_REPLY_BYTES {
            chunks.1 += text.len();
            chunks.0.push(text.to_string());
        } else {
            note_dropped_chunk(inner);
        }
    }
    if let Some(sink) = &turn.sink {
        // Bounded sink (CR-032): never park the reader on a slow
        // consumer; a full channel drops the live delta (the collected
        // reply above still carries the text).
        if sink.try_send(text.to_string()).is_err() {
            note_dropped_chunk(inner);
        }
    }
    if let Ok(mut slot) = inner.last_activity.lock() {
        *slot = Some(Instant::now());
    }
}

/// The agent process ended (EOF / read error) for `generation`. Fail
/// every waiter on that process, drop its sessions/turns/held
/// requests, and mark it dead so the next operation cold-starts.
/// A stale generation (already shut down or restarted) cleans up
/// nothing: its state was already cleared by whoever superseded it.
fn handle_process_eof(inner: &Arc<Inner>, generation: u64) {
    // Claim the generation atomically: if a shutdown/restart already
    // superseded it, this stale EOF must clear nothing; if we claim
    // it, no racing shutdown can interleave a fresh process whose
    // state we would then wipe.
    if inner
        .process_gen
        .compare_exchange(
            generation,
            generation.wrapping_add(1),
            Ordering::SeqCst,
            Ordering::SeqCst,
        )
        .is_err()
    {
        return;
    }
    inner.process_alive.store(false, Ordering::SeqCst);
    inner.initialized.store(false, Ordering::SeqCst);
    if let Ok(mut pending) = inner.pending.lock() {
        // Dropping the senders wakes each waiter with a closed-
        // connection error; nobody is left hung on a dead process.
        pending.clear();
    }
    if let Ok(mut held) = inner.held_requests.lock() {
        held.clear();
    }
    if let Ok(mut turns) = inner.active_turns_by_session.lock() {
        turns.clear();
    }
    if let Ok(mut sessions) = inner.sessions.lock() {
        sessions.clear();
    }
    if let Ok(mut index) = inner.session_index.lock() {
        index.clear();
    }
    // The child is gone or unreachable; drop the handle so shutdown
    // paths do not signal a recycled pid. `kill_on_drop` covers a
    // still-running wedged child whose stdout closed.
    if let Ok(mut child) = inner.child.lock() {
        *child = None;
    }
    // Turn contexts belonged to turns on the dead process; a stale one
    // must not attribute a later scope's permission request.
    if let Ok(mut contexts) = inner.turn_contexts.lock() {
        contexts.clear();
    }
    if let Ok(mut slot) = inner.legacy_turn_context.lock() {
        *slot = None;
    }
    // Drop the dead stdin writer so no later frame is written into the
    // void before the respawn installs its own. Try-only: a wedged
    // writer may hold the lock, but its write now expires
    // (`STDIN_WRITE_TIMEOUT`) and `spawn_process` overwrites the slot.
    if let Ok(mut stdin) = inner.stdin.try_lock() {
        *stdin = None;
    }
    eprintln!("acp: agent process ended; sessions cleared, next turn cold-starts it");
}

/// Normalise a `prompt_scoped` prompt value into ACP content blocks
/// (see `prompt_scoped` for the accepted shapes).
fn normalise_prompt_blocks(prompt: Value) -> anyhow::Result<Value> {
    match prompt {
        Value::String(text) => Ok(json!([{ "type": "text", "text": text }])),
        Value::Array(blocks) => {
            if blocks.is_empty() {
                anyhow::bail!("prompt blocks must not be empty");
            }
            if blocks.iter().any(|block| !block.is_object()) {
                anyhow::bail!("prompt blocks must be ACP content-block objects");
            }
            Ok(Value::Array(blocks))
        }
        Value::Object(block) => Ok(Value::Array(vec![Value::Object(block)])),
        _ => anyhow::bail!(
            "prompt must be a string, a content-block object, or an array of content blocks"
        ),
    }
}

/// Transport-death classification for the one restart-and-retry.
fn is_transport_failure(message: &str) -> bool {
    message.contains("Broken pipe")
        || message.contains("closed the connection")
        || message.contains("agent not running")
        || message.contains("initialize failed")
        || message.contains("session/new failed")
}

/// Restarting the process for one scope's retry is safe only when the
/// process is already dead (every scope on it is already broken) or
/// no other scope is live on it. Pure so the rule is unit-testable.
fn restart_is_safe(
    process_alive: bool,
    other_active_turn: bool,
    other_established_session: bool,
) -> bool {
    !process_alive || (!other_active_turn && !other_established_session)
}

/// Normalise the model list from a `session/new` reply: the Bun
/// `models` shape verbatim, else the `model` config option.
fn normalise_models(created: &Value) -> Option<Value> {
    if let Some(models) = created.get("models") {
        return Some(models.clone());
    }
    let opts = created.get("configOptions").and_then(Value::as_array)?;
    let model = opts
        .iter()
        .find(|o| o.get("id").and_then(Value::as_str) == Some("model"))?;
    let available: Vec<Value> = model
        .get("options")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(|o| {
                    let value = o.get("value")?.as_str()?;
                    let name = o.get("name").and_then(Value::as_str).unwrap_or(value);
                    Some(json!({ "modelId": value, "name": name }))
                })
                .collect()
        })
        .unwrap_or_default();
    let current = model.get("currentValue").cloned().unwrap_or(Value::Null);
    Some(json!({ "availableModels": available, "currentModelId": current }))
}
fn is_permission_option_kind(kind: &str) -> bool {
    PERMISSION_OPTION_KINDS.contains(&kind)
}

/// Registry key for a wire request id: numbers render as integers when
/// integral so `1` and `1.0` address the same entry.
pub fn pending_key(id: &Value) -> String {
    match id {
        Value::Number(number) => {
            if let Some(value) = number.as_u64() {
                return value.to_string();
            }
            if let Some(value) = number.as_i64() {
                return value.to_string();
            }
            number.to_string()
        }
        _ => serde_json::to_string(id).unwrap_or_default(),
    }
}

/// JSON-RPC reply for a held request: `selected` with the option id, or
/// `cancelled` when nothing was selected.
pub fn pending_reply(id: &Value, selected: Option<&str>) -> Value {
    match selected {
        Some(option_id) => json!({
            "jsonrpc": "2.0",
            "id": id,
            "result": { "outcome": { "outcome": "selected", "optionId": option_id } }
        }),
        None => json!({
            "jsonrpc": "2.0",
            "id": id,
            "result": { "outcome": { "outcome": "cancelled" } }
        }),
    }
}

/// The option a decision selects (Bun `bestPermissionOption`): accept
/// takes the first `allow_once`, else `allow_always`; decline takes the
/// first `reject_once`, else `reject_always`.
pub fn best_permission_option(options: &[PendingOption], accepted: bool) -> Option<&PendingOption> {
    let kinds: [&str; 2] = if accepted {
        ["allow_once", "allow_always"]
    } else {
        ["reject_once", "reject_always"]
    };
    kinds
        .iter()
        .find_map(|kind| options.iter().find(|option| option.kind == *kind))
}

/// The reply for an approval decision.
pub fn approval_reply(entry: &PendingRequest, decision: &str) -> Value {
    let selected = best_permission_option(&entry.options, decision == "accept")
        .map(|option| option.option_id.as_str());
    pending_reply(&entry.id, selected)
}

/// The reply for a prompt answer: the first selected label names the
/// option; anything else (no match, no answer) cancels.
pub fn prompt_reply(entry: &PendingRequest, answers: &Value) -> Value {
    let selected = answers
        .as_object()
        .and_then(|answers| {
            answers
                .get(&entry.question_id)
                .or_else(|| answers.values().next())
        })
        .and_then(Value::as_array)
        .and_then(|list| list.first())
        .and_then(Value::as_str)
        .and_then(|label| {
            entry
                .options
                .iter()
                .find(|option| option.name == label)
                .map(|option| option.option_id.as_str())
        });
    pending_reply(&entry.id, selected)
}

/// True when a client announced the matching capability recently enough
/// to be around to answer.
fn hold_live(inner: &Inner, question: bool) -> bool {
    let slot = if question {
        &inner.prompts_seen
    } else {
        &inner.approval_seen
    };
    slot.lock()
        .ok()
        .and_then(|guard| *guard)
        .is_some_and(|seen| seen.elapsed() < PENDING_HOLD_WINDOW)
}

/// Announce a pending approval/question on the events bus. The app only
/// knows a tool is waiting because of this frame (it then reads the whole
/// approval or renders the question card); without it the request would
/// expire and the agent would answer without running the tool.
fn send_pending_event(inner: &Arc<Inner>, payload: Value) {
    let tx = inner
        .events
        .lock()
        .ok()
        .and_then(|slot| slot.as_ref().cloned());
    let Some(tx) = tx else { return };
    tokio::spawn(async move {
        let _ = crate::emit_event(&tx, payload).await;
    });
}

/// Tell the app a held approval/question no longer pends (answered,
/// expired or cancelled for turn end/scope reset).
async fn emit_pending_resolved(inner: &Arc<Inner>, entry: &PendingRequest) {
    let tx = inner
        .events
        .lock()
        .ok()
        .and_then(|slot| slot.as_ref().cloned());
    if let Some(tx) = tx {
        let _ = crate::emit_event(&tx, entry.resolved_value()).await;
    }
}

/// Hold a `session/request_permission` call for the user instead of
/// answering it now. Returns false when the call is not held — no live
/// session, no running turn, no capable client, or a malformed or
/// duplicate request — and the caller answers it `cancelled`.
/// Hold a `session/request_permission` call for the user instead of
/// answering it now. Returns false when the call is not held — no
/// turn or registered context owns that session, no capable client,
/// or a malformed or duplicate request — and the caller answers it
/// `cancelled`.
///
/// Attribution routes by `sessionId`: the active turn on that session
/// first, then the context registered for the session's scope, then
/// (default scope only) the legacy context slot. A permission for one
/// scope's session can therefore never be attributed to — or held
/// hostage by — another scope's turn.
fn register_pending_request(inner: &Arc<Inner>, params: Option<&Value>, id: Value) -> bool {
    let Some(params) = params else {
        return false;
    };
    let Some(session_id) = params.get("sessionId").and_then(Value::as_str) else {
        return false;
    };
    let Some(context) = permission_context_for_session(inner, session_id) else {
        return false;
    };
    let Some(tool_call) = params.get("toolCall").and_then(Value::as_object) else {
        return false;
    };
    // A request without a tool call id is not holdable.
    if tool_call
        .get("toolCallId")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())
        .is_none()
    {
        return false;
    };
    let mut options = Vec::new();
    if let Some(list) = params.get("options").and_then(Value::as_array) {
        for option in list {
            let Some(option_id) = option
                .get("optionId")
                .and_then(Value::as_str)
                .filter(|id| !id.is_empty())
            else {
                continue;
            };
            let Some(name) = option.get("name").and_then(Value::as_str) else {
                continue;
            };
            let Some(kind) = option.get("kind").and_then(Value::as_str) else {
                continue;
            };
            options.push(PendingOption {
                option_id: option_id.to_string(),
                name: name.to_string(),
                kind: kind.to_string(),
            });
        }
    }
    let locations: Vec<String> = tool_call
        .get("locations")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(|entry| {
                    entry
                        .get("path")
                        .and_then(Value::as_str)
                        .map(str::to_string)
                })
                .collect()
        })
        .unwrap_or_default();
    let seq = inner.held_seq.fetch_add(1, Ordering::SeqCst);
    let entry = PendingRequest {
        id: id.clone(),
        key: pending_key(&id),
        question_id: format!("q{seq}"),
        seq,
        agent_id: context.agent_id,
        thread_id: context.thread_id,
        turn_id: context.turn_id,
        cwd: context.cwd,
        session_id: session_id.to_string(),
        tool_kind: tool_call
            .get("kind")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string(),
        title: tool_call
            .get("title")
            .and_then(Value::as_str)
            .map(str::to_string),
        raw_input: tool_call.get("rawInput").cloned().unwrap_or(Value::Null),
        locations,
        options,
    };
    let is_question = entry.is_question();
    if !hold_live(inner, is_question) {
        return false;
    }
    let key = entry.key.clone();
    let announcement = if is_question {
        let mut value = entry.prompt_value();
        value["type"] = json!("prompt");
        value
    } else {
        json!({
            "type": "approval",
            "approval": entry.approval_value(),
            "botId": entry.agent_id,
            "agentId": entry.agent_id,
        })
    };
    {
        let mut held = match inner.held_requests.lock() {
            Ok(guard) => guard,
            Err(_) => return false,
        };
        if held.contains_key(&key) {
            eprintln!("acp: pending duplicate id, cancelling");
            return false;
        }
        if held.len() >= MAX_HELD_REQUESTS {
            eprintln!("acp: pending registry full, cancelling");
            return false;
        }
        held.insert(key.clone(), entry);
    }
    eprintln!(
        "acp: pending held kind={} request={}",
        if is_question { "question" } else { "approval" },
        key
    );
    send_pending_event(inner, announcement);
    let inner_for_expiry = Arc::clone(inner);
    tokio::spawn(async move {
        tokio::time::sleep(PENDING_TTL).await;
        expire_pending_entry(&inner_for_expiry, &key).await;
    });
    true
}

/// Take the held entry at `key` only when its kind matches
/// (`want_question`): a wrong-route answer leaves the entry held for
/// the right route instead of deleting it. The remove re-checks the
/// registration sequence under the same lock acquisition, so the entry
/// removed is exactly the entry that was kind-checked.
fn take_held_if(inner: &Inner, key: &str, want_question: bool) -> Option<PendingRequest> {
    let mut held = inner
        .held_requests
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    let entry = held.get(key)?;
    if entry.is_question() != want_question {
        return None;
    }
    held.remove(key)
}

/// Resolve one held request as `cancelled` (expiry): silently absent
/// when the user already answered it.
async fn expire_pending_entry(inner: &Arc<Inner>, key: &str) {
    let Some(entry) = inner
        .held_requests
        .lock()
        .ok()
        .and_then(|mut held| held.remove(key))
    else {
        return;
    };
    eprintln!("acp: pending expired request={key}");
    emit_pending_resolved(inner, &entry).await;
    if let Err(error) = write_message(inner, &pending_reply(&entry.id, None)).await {
        eprintln!("acp: pending expiry reply failed: {error}");
    }
}

/// Resolve every held request as `cancelled` (turn end, interrupt,
/// session reset): no turn may stay blocked on an answer that will
/// never come.
/// The turn context a permission request on `session_id` belongs to
/// (see `register_pending_request` for the routing order). `None`
/// means nobody owns that session: do not hold.
fn permission_context_for_session(inner: &Inner, session_id: &str) -> Option<TurnContext> {
    if let Ok(turns) = inner.active_turns_by_session.lock() {
        if let Some(turn) = turns.get(session_id) {
            return Some(turn.context.clone());
        }
    }
    let key = inner
        .session_index
        .lock()
        .ok()
        .and_then(|index| index.get(session_id).cloned())?;
    if let Ok(contexts) = inner.turn_contexts.lock() {
        if let Some(context) = contexts.get(&key) {
            return Some(context.clone());
        }
    }
    if key.0.is_empty() && key.1.is_empty() {
        if let Ok(slot) = inner.legacy_turn_context.lock() {
            if let Some(context) = slot.as_ref() {
                return Some(context.clone());
            }
        }
    }
    None
}

/// Resolve every held request matching `matches` as `cancelled`
/// (turn end, scope cancel/reset): no turn may stay blocked on an
/// answer that will never come, and no other scope's held request is
/// touched.
async fn cancel_pending_matching(inner: &Arc<Inner>, matches: impl Fn(&PendingRequest) -> bool) {
    let entries: Vec<PendingRequest> = inner
        .held_requests
        .lock()
        .map(|mut held| {
            let keys: Vec<String> = held
                .iter()
                .filter(|(_, entry)| matches(entry))
                .map(|(key, _)| key.clone())
                .collect();
            keys.iter().filter_map(|key| held.remove(key)).collect()
        })
        .unwrap_or_default();
    if entries.is_empty() {
        return;
    }
    eprintln!("acp: pending cancelled n={}", entries.len());
    // One deadline for the whole batch, not per entry: this runs on
    // the cancel/reset path, where a wedged stdin must not stack a
    // timeout per held request.
    let replies = async {
        for entry in entries {
            emit_pending_resolved(inner, &entry).await;
            if let Err(error) = write_message(inner, &pending_reply(&entry.id, None)).await {
                eprintln!("acp: pending cancel reply failed: {error}");
            }
        }
    };
    if tokio::time::timeout(CANCEL_WRITE_TIMEOUT, replies)
        .await
        .is_err()
    {
        eprintln!("acp: pending cancel replies timed out (agent stdin wedged)");
    }
}
const CANCEL_WRITE_TIMEOUT: Duration = Duration::from_secs(2);
/// Bound on reaping a SIGKILLed agent (see `Acp::shutdown_and_wait`).
const SHUTDOWN_WAIT_TIMEOUT: Duration = Duration::from_secs(2);

/// SIGKILL a whole process group by its leader's pid. Only ever
/// called for the profile-generation child, which was spawned with
/// `process_group(0)` and therefore leads group `pid`; never call
/// this for the main agent, whose group is the host's own. No libc
/// dependency in this crate, so the one syscall is declared directly.
#[cfg(unix)]
fn kill_process_group(pid: u32) {
    if pid <= 1 {
        return;
    }
    extern "C" {
        fn kill(pid: i32, sig: i32) -> i32;
    }
    // SAFETY: plain kill(2) with a negative pid (the process group);
    // SIGKILL is 9 on every Unix. A group that already exited just
    // answers ESRCH, which is fine here.
    unsafe {
        kill(-(pid as i32), 9);
    }
}

#[cfg(not(unix))]
fn kill_process_group(_pid: u32) {}

/// Whether a `session/set_config_option` reply evidences the model
/// being accepted: a `model` entry in `configOptions` must report
/// `currentValue == value`; no such entry is no evidence (accepted).
fn model_accepted(result: &Value, value: &str) -> bool {
    let Some(options) = result.get("configOptions").and_then(Value::as_array) else {
        return true;
    };
    match options
        .iter()
        .find(|option| option.get("id").and_then(Value::as_str) == Some("model"))
    {
        Some(model) => model.get("currentValue").and_then(Value::as_str) == Some(value),
        None => true,
    }
}

/// `write_message` with a deadline covering lock acquisition and the
/// write itself (a wedged stdin holder blocks both).
async fn write_message_timeout(
    inner: &Inner,
    msg: &Value,
    timeout: Duration,
) -> anyhow::Result<()> {
    match tokio::time::timeout(timeout, write_message(inner, msg)).await {
        Ok(result) => result,
        Err(_) => Err(anyhow::anyhow!(
            "agent stdin write timed out after {timeout:?}"
        )),
    }
}

async fn write_message(inner: &Inner, msg: &Value) -> anyhow::Result<()> {
    // Every frame write is deadline-bounded (`STDIN_WRITE_TIMEOUT`),
    // lock acquisition included: one wedged write must not park every
    // scope behind the frame lock forever. On expiry the process is
    // killed — the frame may be partially written, so the stream is
    // desynced either way, and a fresh cold start is the only honest
    // recovery. Callers with a shorter bound (cancel paths) wrap this
    // in `write_message_timeout` and simply abandon the wait (the
    // abandoned write is dropped, releasing the frame lock).
    let write = async {
        let mut guard = inner.stdin.lock().await;
        let stdin = guard
            .as_mut()
            .ok_or_else(|| anyhow::anyhow!("agent not running"))?;
        let mut line = serde_json::to_vec(msg)?;
        line.push(b'\n');
        stdin.write_all(&line).await?;
        stdin.flush().await?;
        Ok::<(), anyhow::Error>(())
    };
    match tokio::time::timeout(STDIN_WRITE_TIMEOUT, write).await {
        Ok(result) => result,
        Err(_) => {
            eprintln!("acp: stdin write timed out after {STDIN_WRITE_TIMEOUT:?}; killing agent");
            kill_wedged_process(inner);
            Err(anyhow::anyhow!(
                "agent stdin write timed out after {STDIN_WRITE_TIMEOUT:?}"
            ))
        }
    }
}

/// The reply to an agent -> client request that was not held for the
/// user. We advertise no client capabilities, so
/// `session/request_permission` is the only call we answer, and the
/// answer is always `cancelled`: a permission request only ever
/// selects an option when the user answered it through the respond
/// route (see `register_pending_request`). Holding is refused when no
/// capable client was seen recently, there is no live session/turn,
/// the request is malformed or a duplicate, or this is profile
/// generation — in every one of those cases the tool must not run, so
/// nothing here may pick an "allow" (or any) option. Everything else
/// is a proper JSON-RPC "method not found", which the agent can log.
fn agent_request_reply(method: &str, id: Value) -> Value {
    if method != "session/request_permission" {
        return json!({
            "jsonrpc": "2.0",
            "id": id,
            "error": { "code": -32601, "message": format!("method not found: {method}") }
        });
    }
    pending_reply(&id, None)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn session_settings_snapshot_filters_model_effort_mode_and_flattens_groups() {
        let raw = json!([
            { "id": "model", "name": "Model", "type": "select", "currentValue": "a/b",
              "options": [{ "value": "a/b", "name": "B" }] },
            { "id": "thought_level", "name": "Effort", "type": "select",
              "category": "thought_level", "currentValue": "high",
              "options": [{ "value": "low", "name": "Low" }, { "value": "high", "name": "High" }] },
            { "id": "approval_mode", "name": "Approval mode", "type": "select", "currentValue": "ask",
              "options": [{ "value": "ask", "name": "Ask" }] },
            { "id": "verbose", "name": "Verbose", "type": "boolean", "currentValue": true },
            { "id": "theme", "name": "Theme", "type": "select", "category": "ui",
              "description": "UI theme", "currentValue": "dark",
              "options": [
                { "name": "Dark family", "options": [
                    { "value": "dark", "name": "Dark" },
                    { "value": "darker", "name": "Darker", "description": "Near black" },
                ] },
                { "value": "light", "name": "Light" },
              ] },
        ]);
        let snapshot = session_settings_snapshot(&raw);
        let ids: Vec<&str> = snapshot
            .iter()
            .filter_map(|entry| entry.get("id").and_then(Value::as_str))
            .collect();
        assert_eq!(ids, vec!["verbose", "theme"], "{snapshot:?}");

        let verbose = &snapshot[0];
        assert_eq!(verbose["type"], "boolean");
        assert_eq!(verbose["currentValue"], true);

        let theme = &snapshot[1];
        assert_eq!(theme["type"], "select");
        assert_eq!(theme["currentValue"], "dark");
        assert_eq!(theme["description"], "UI theme");
        assert_eq!(theme["category"], "ui");
        let choices = theme["options"].as_array().expect("choices");
        assert_eq!(choices.len(), 3, "{choices:?}");
        assert_eq!(choices[0]["value"], "dark");
        assert_eq!(choices[0]["group"], "Dark family");
        assert_eq!(choices[1]["description"], "Near black");
        assert!(choices[2].get("group").is_none());

        // Not an array / empty input never panics.
        assert!(session_settings_snapshot(&json!(null)).is_empty());
        assert!(session_settings_snapshot(&json!([])).is_empty());
    }

    #[test]
    fn initialize_and_session_new_params_are_explicit_and_honest() {
        let init = Acp::initialize_params();
        assert_eq!(init["protocolVersion"], 1);
        assert_eq!(init["clientCapabilities"], json!({}));
        assert_eq!(init["clientInfo"]["name"], "openbot-headlessd");
        let created = Acp::session_new_params("/opt/openbot");
        assert_eq!(created["cwd"], "/opt/openbot");
        assert_eq!(created["mcpServers"], json!([]));
    }

    #[test]
    fn warmup_is_on_unless_the_env_is_exactly_zero() {
        assert!(parse_warmup_enabled(None));
        assert!(parse_warmup_enabled(Some("1")));
        assert!(parse_warmup_enabled(Some("")));
        assert!(parse_warmup_enabled(Some("false")));
        assert!(!parse_warmup_enabled(Some("0")));
    }

    #[test]
    fn idle_timeout_parses_positive_seconds_only() {
        assert_eq!(parse_idle_timeout_s(None), None);
        assert_eq!(parse_idle_timeout_s(Some("")), None);
        assert_eq!(parse_idle_timeout_s(Some("  ")), None);
        assert_eq!(parse_idle_timeout_s(Some("0")), None);
        assert_eq!(parse_idle_timeout_s(Some("abc")), None);
        assert_eq!(parse_idle_timeout_s(Some("-1")), None);
        assert_eq!(parse_idle_timeout_s(Some("60")), Some(60));
        assert_eq!(parse_idle_timeout_s(Some(" 900 ")), Some(900));
        assert_eq!(
            parse_idle_timeout(Some("300")),
            Some(std::time::Duration::from_secs(300))
        );
        assert_eq!(parse_idle_timeout(Some("0")), None);
    }

    #[test]
    fn agent_state_distinguishes_idle_from_starting_and_failed() {
        // Warm-up off, never started: idle, not starting — nothing is
        // starting, the agent is deliberately down until the first turn.
        let cold = Acp::new_with_config("opencode".to_string(), false, None);
        assert_eq!(cold.agent_state(), "idle");
        // Warm-up on, never started: still starting, as before.
        let warm = Acp::new_with_config("opencode".to_string(), true, None);
        assert_eq!(warm.agent_state(), "starting");
        // A recorded error is a failure, never idle.
        cold.set_error(Some("boom".to_string()));
        assert_eq!(cold.agent_state(), "failed");
    }

    #[tokio::test]
    async fn agent_state_is_ready_with_a_session_and_idle_after_a_stop() {
        let acp = Acp::new_with_config(
            "opencode".to_string(),
            false,
            Some(std::time::Duration::from_secs(1)),
        );
        assert_eq!(acp.agent_state(), "idle");
        acp.set_session_id_for_test("s1").await;
        assert_eq!(acp.agent_state(), "ready");
        // Fresh activity: the reaper must not stop it.
        acp.note_activity();
        assert!(!acp.shutdown_if_idle().await);
        assert!(acp.session_ready());
        // Idle past the timeout: it stops, the session is gone, and the
        // state is idle again (not starting, not failed).
        *acp.inner.last_activity.lock().unwrap() =
            Some(std::time::Instant::now() - std::time::Duration::from_secs(61));
        assert!(acp.shutdown_if_idle().await);
        assert!(!acp.session_ready());
        assert_eq!(acp.agent_state(), "idle");
        assert_eq!(acp.models(), json!([]));
        // Nothing to stop a second time.
        assert!(!acp.shutdown_if_idle().await);
    }

    #[test]
    fn profile_generation_cancels_permissions_and_carries_the_deny_config() {
        let _params = json!({
            "sessionId": "s1",
            "toolCall": { "toolCallId": "t1", "kind": "execute" },
            "options": [
                { "optionId": "allow-1", "name": "Allow", "kind": "allow_once" },
                { "optionId": "reject-1", "name": "Reject", "kind": "reject_once" },
            ],
        });
        // An unheld permission request is cancelled even though an
        // allow option is offered (profile generation never holds, and
        // the main instance holds only for a capable client); other
        // methods still answer method-not-found. `_params` documents
        // the offered options the fallback must not pick from.
        let reply = agent_request_reply("session/request_permission", json!(7));
        assert_eq!(
            reply,
            json!({
                "jsonrpc": "2.0",
                "id": 7,
                "result": { "outcome": { "outcome": "cancelled" } }
            })
        );
        let reply = agent_request_reply("fs/read_text_file", json!(8));
        assert_eq!(reply["error"]["code"], -32601);
        // The main instance's fallback cancels too: without a held
        // request answered by the user, no allow option is selected.
        let reply = agent_request_reply("session/request_permission", json!(9));
        assert_eq!(
            reply,
            json!({
                "jsonrpc": "2.0",
                "id": 9,
                "result": { "outcome": { "outcome": "cancelled" } }
            })
        );

        // The profile constructor: flag on, deny config in the spawn
        // env, no warm-up, no idle reaper. The main constructors carry
        // neither the flag nor extra env.
        let profile = Acp::new_profile_generation(
            "opencode".to_string(),
            PathBuf::from("/tmp/openbot-profile-test"),
        );
        assert!(profile.inner.profile_generation);
        assert!(!profile.warmup_enabled());
        assert_eq!(profile.idle_timeout(), None);
        assert_eq!(
            profile.inner.extra_env,
            vec![(
                "OPENCODE_CONFIG_CONTENT".to_string(),
                PROFILE_CONFIG_CONTENT.to_string()
            )]
        );
        let parsed: Value =
            serde_json::from_str(PROFILE_CONFIG_CONTENT).expect("profile config is JSON");
        assert_eq!(
            parsed,
            json!({"permission": {"*": "deny", "bash": "ask", "read": "ask"}})
        );
        assert_eq!(
            profile.inner.profile_cwd,
            Some(PathBuf::from("/tmp/openbot-profile-test"))
        );
        let main = Acp::new_with_config("opencode".to_string(), true, None);
        assert!(!main.inner.profile_generation);
        assert!(main.inner.extra_env.is_empty());
        assert_eq!(main.inner.profile_cwd, None);
    }

    #[tokio::test]
    async fn idle_shutdown_never_fires_without_a_timeout_or_during_a_turn() {
        // No timeout configured: never stops, however idle.
        let never = Acp::new_with_config("opencode".to_string(), false, None);
        never.set_session_id_for_test("s1").await;
        *never.inner.last_activity.lock().unwrap() =
            Some(std::time::Instant::now() - std::time::Duration::from_secs(3600));
        assert!(!never.shutdown_if_idle().await);
        assert!(never.session_ready());

        // A turn in flight blocks the stop even past the timeout.
        let busy = Acp::new_with_config(
            "opencode".to_string(),
            false,
            Some(std::time::Duration::from_secs(1)),
        );
        busy.set_session_id_for_test("s1").await;
        *busy.inner.last_activity.lock().unwrap() =
            Some(std::time::Instant::now() - std::time::Duration::from_secs(61));
        let _turn = TurnGuard::new(&busy.inner.active_turns);
        assert!(!busy.shutdown_if_idle().await);
        assert!(busy.session_ready());
    }

    /// The generation currently installed, if any.
    fn installed_sink_generation(acp: &Acp) -> Option<u64> {
        acp.inner
            .chunk_sink
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .as_ref()
            .map(|(generation, _)| *generation)
    }

    #[tokio::test]
    async fn chunk_sink_guard_drop_clears_its_sink_and_ends_the_forwarder() {
        let acp = Acp::new_with_config("opencode".to_string(), false, None);
        let (chunk_tx, mut chunk_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        let guard = acp.install_chunk_sink(chunk_tx);
        assert!(installed_sink_generation(&acp).is_some());

        // The delta forwarder shape from the chat path: drain until the
        // channel closes.
        let forwarder = tokio::spawn(async move {
            let mut count = 0_u64;
            while chunk_rx.recv().await.is_some() {
                count += 1;
            }
            count
        });

        // No explicit `set_chunk_sink(None)`: this is the abort path,
        // where only the guard's drop runs.
        drop(guard);
        assert_eq!(installed_sink_generation(&acp), None);
        let drained = tokio::time::timeout(Duration::from_secs(5), forwarder)
            .await
            .expect("forwarder ends once the guard clears the sink")
            .expect("forwarder task does not panic");
        assert_eq!(drained, 0);
    }

    #[tokio::test]
    async fn chunk_sink_guard_drop_never_clears_a_newer_turns_sink() {
        use tokio::sync::mpsc::error::TryRecvError;

        let acp = Acp::new_with_config("opencode".to_string(), false, None);
        let (first_tx, mut first_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        let first_guard = acp.install_chunk_sink(first_tx);
        let first_generation = installed_sink_generation(&acp).expect("first sink installed");

        // The next turn installs over the first sink: replacing it drops
        // the first sender, so the first forwarder's channel closes.
        let (second_tx, mut second_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        let second_guard = acp.install_chunk_sink(second_tx);
        let second_generation = installed_sink_generation(&acp).expect("second sink installed");
        assert_ne!(first_generation, second_generation);
        assert!(matches!(
            first_rx.try_recv(),
            Err(TryRecvError::Disconnected)
        ));

        // The aborted first turn's guard drops late: it must not clear
        // the second turn's sink.
        drop(first_guard);
        assert_eq!(installed_sink_generation(&acp), Some(second_generation));
        assert!(matches!(second_rx.try_recv(), Err(TryRecvError::Empty)));

        // The owning guard still clears its own sink.
        drop(second_guard);
        assert_eq!(installed_sink_generation(&acp), None);
        assert!(matches!(
            second_rx.try_recv(),
            Err(TryRecvError::Disconnected)
        ));
    }

    #[test]
    fn explicit_clear_then_guard_drop_leaves_the_next_sink_alone() {
        use tokio::sync::mpsc::error::TryRecvError;

        let acp = Acp::new_with_config("opencode".to_string(), false, None);
        let (chunk_tx, mut chunk_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        let guard = acp.install_chunk_sink(chunk_tx);

        // Normal path: the explicit clear closes the channel, exactly as
        // before the guard existed.
        acp.set_chunk_sink(None);
        assert_eq!(installed_sink_generation(&acp), None);
        assert!(matches!(
            chunk_rx.try_recv(),
            Err(TryRecvError::Disconnected)
        ));

        // A later (legacy, unguarded) install takes a fresh generation,
        // so the first turn's guard dropping at function exit cannot
        // clear it.
        let (legacy_tx, mut legacy_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        acp.set_chunk_sink(Some(legacy_tx));
        assert!(installed_sink_generation(&acp).is_some());
        drop(guard);
        assert!(installed_sink_generation(&acp).is_some());
        assert!(matches!(legacy_rx.try_recv(), Err(TryRecvError::Empty)));

        acp.set_chunk_sink(None);
        assert_eq!(installed_sink_generation(&acp), None);
        assert!(matches!(
            legacy_rx.try_recv(),
            Err(TryRecvError::Disconnected)
        ));
    }

    #[test]
    fn chunk_sink_install_and_guard_survive_a_poisoned_mutex() {
        let acp = Acp::new_with_config("opencode".to_string(), false, None);
        // Poison the mutex the way a panicking holder would.
        let inner = Arc::clone(&acp.inner);
        let poisoned = std::thread::spawn(move || {
            let _slot = inner.chunk_sink.lock().unwrap();
            panic!("poison the chunk sink");
        })
        .join();
        assert!(poisoned.is_err());
        assert!(acp.inner.chunk_sink.is_poisoned());

        // Install, generation assignment and guard cleanup all recover
        // instead of silently no-opping on the poisoned lock.
        let (chunk_tx, mut chunk_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        let guard = acp.install_chunk_sink(chunk_tx);
        assert!(installed_sink_generation(&acp).is_some());
        drop(guard);
        assert_eq!(installed_sink_generation(&acp), None);
        assert!(chunk_rx.try_recv().is_err());
    }

    #[test]
    fn model_accepted_only_fails_on_contradicting_evidence() {
        // No configOptions / no model entry: no evidence, accepted.
        assert!(model_accepted(&json!({}), "opencode/x"));
        assert!(model_accepted(&json!({"configOptions": []}), "opencode/x"));
        assert!(model_accepted(
            &json!({"configOptions": [{"id": "mode", "currentValue": "ask"}]}),
            "opencode/x"
        ));
        // The model entry reporting the asked value: accepted.
        assert!(model_accepted(
            &json!({"configOptions": [{"id": "model", "currentValue": "opencode/x"}]}),
            "opencode/x"
        ));
        // The model entry reporting something else: not accepted.
        assert!(!model_accepted(
            &json!({"configOptions": [{"id": "model", "currentValue": "other/y"}]}),
            "opencode/x"
        ));
        assert!(!model_accepted(
            &json!({"configOptions": [{"id": "model"}]}),
            "opencode/x"
        ));
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn cancel_path_write_times_out_on_a_wedged_stdin() {
        // An agent that never reads stdin: a small notice fits the
        // pipe buffer, so wedge it with a frame far larger than any
        // pipe capacity and prove the deadline, not the agent, ends
        // the write.
        // Pid + wall-clock nanos, created with `create_dir`: a
        // pid-only name is reused across runs, and inheriting a
        // leftover directory would silently reuse its script.
        let dir = loop {
            let nanos = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_nanos())
                .unwrap_or(0);
            let candidate = std::env::temp_dir()
                .join(format!("openbot-acp-wedged-{}-{nanos}", std::process::id()));
            match std::fs::create_dir(&candidate) {
                Ok(()) => break candidate,
                Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => continue,
                Err(error) => panic!("scratch dir {}: {error}", candidate.display()),
            }
        };
        let script = dir.join("fake-agent-wedged");
        std::os::unix::fs::symlink(
            concat!(
                env!("CARGO_MANIFEST_DIR"),
                "/../openbot-headlessd/tests/fake-agent.py"
            ),
            &script,
        )
        .expect("link fake agent");
        let acp = Acp::new_with_config(script.to_string_lossy().into_owned(), false, None);
        // Test the pipe-write deadline, not the initialize handshake: this
        // fake intentionally never reads even the first frame.
        {
            let _start = acp.inner.start_lock.lock().await;
            acp.spawn_process().await.expect("spawn wedged agent");
        }
        let huge = json!({ "text": "x".repeat(4 * 1024 * 1024) });
        let started = Instant::now();
        let error = write_message_timeout(&acp.inner, &huge, Duration::from_millis(200))
            .await
            .expect_err("wedged stdin must time out");
        assert!(error.to_string().contains("timed out"), "{error}");
        assert!(
            started.elapsed() < Duration::from_secs(2),
            "{:?}",
            started.elapsed()
        );
        acp.shutdown_and_wait().await;
        // Idempotent: the drop-guard race finds no child.
        acp.shutdown_and_wait().await;
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn held_approval_is_announced_on_the_events_bus() {
        // The app only learns a tool is waiting from this frame; without
        // it the request expires and the agent answers without running
        // the tool (the reported "said it would do it and did not").
        let acp = Arc::new(Acp::new("/nonexistent-acp-agent".to_string()));
        let (tx, mut rx) = tokio::sync::broadcast::channel(8);
        acp.set_events(tx);
        acp.set_session_id_for_test("sess-1").await;
        acp.set_turn_context(TurnContext {
            agent_id: "agent-1".to_string(),
            thread_id: "t-1".to_string(),
            turn_id: "turn-1".to_string(),
            cwd: "/work".to_string(),
        });
        acp.note_client_capabilities(&["pending-approval-v1", "pending-prompts-v1"]);
        assert!(acp.register_pending(
            &json!({
                "sessionId": "sess-1",
                "toolCall": { "toolCallId": "call-1", "title": "Run ls", "kind": "execute" },
                "options": [
                    { "optionId": "allow", "name": "Allow", "kind": "allow_once" },
                    { "optionId": "deny", "name": "Deny", "kind": "reject_once" }
                ],
            }),
            json!("req-1"),
        ));
        let (kind, text) = tokio::time::timeout(Duration::from_secs(2), rx.recv())
            .await
            .expect("announcement within 2s")
            .expect("announcement frame");
        assert_eq!(kind, "events");
        let frame: Value = serde_json::from_str(&text).expect("json frame");
        assert_eq!(frame["payload"]["type"], "approval", "{frame}");
        assert_eq!(
            frame["payload"]["approval"]["requestId"], "req-1",
            "{frame}"
        );
        assert_eq!(
            frame["payload"]["approval"]["agentId"], "agent-1",
            "{frame}"
        );
        assert_eq!(frame["payload"]["approval"]["kind"], "command", "{frame}");
        // The tool call title rides `reason`; `command` is the raw input.
        assert_eq!(frame["payload"]["approval"]["reason"], "Run ls", "{frame}");
    }

    #[tokio::test]
    async fn respond_write_failure_is_reported_and_entry_kept_for_retry() {
        // No agent process: stdin is `None`, so every reply write
        // fails deterministically with "agent not running".
        let acp = Acp::new_with_config("opencode".to_string(), false, None);
        acp.set_session_id_for_test("sess-1").await;
        acp.set_turn_context(TurnContext {
            agent_id: "agent-1".to_string(),
            thread_id: "t-1".to_string(),
            turn_id: "turn-1".to_string(),
            cwd: "/work".to_string(),
        });
        acp.note_client_capabilities(&["pending-approval-v1", "pending-prompts-v1"]);
        let approval = json!({
            "sessionId": "sess-1",
            "toolCall": { "toolCallId": "call-1", "title": "Run ls", "kind": "execute" },
            "options": [
                { "optionId": "allow-1", "name": "Allow once", "kind": "allow_once" },
                { "optionId": "deny-1", "name": "Reject once", "kind": "reject_once" },
            ],
        });
        let question = json!({
            "sessionId": "sess-1",
            "toolCall": { "toolCallId": "call-2", "title": "Which color?", "kind": "other" },
            "options": [
                { "optionId": "opt-red", "name": "Red", "kind": "answer" },
                { "optionId": "opt-blue", "name": "Blue", "kind": "answer" },
            ],
        });
        assert!(acp.register_pending(&approval, json!(7)));
        assert!(acp.register_pending(&question, json!("q-req-1")));
        assert_eq!(acp.pending_requests().len(), 2);

        // A failed write is an error, not a silent success, and the
        // entry survives for a retry (which fails the same way, not
        // as `Unknown`).
        assert_eq!(
            acp.respond_to_approval(&json!(7), "accept").await,
            Err(RespondError::WriteFailed)
        );
        assert_eq!(acp.pending_requests().len(), 2);
        assert_eq!(
            acp.respond_to_approval(&json!(7), "accept").await,
            Err(RespondError::WriteFailed)
        );

        let question_id = acp
            .pending_requests()
            .into_iter()
            .find(|entry| entry.is_question())
            .expect("question kept")
            .question_id;
        let mut answers = serde_json::Map::new();
        answers.insert(question_id, json!(["Blue"]));
        assert_eq!(
            acp.respond_to_prompt(&json!("q-req-1"), &Value::Object(answers))
                .await,
            Err(RespondError::WriteFailed)
        );
        assert_eq!(acp.pending_requests().len(), 2);

        // Wrong route is non-destructive: answering the question via
        // the approval route (and vice versa) is `Unknown` and both
        // entries stay held for the right route.
        assert_eq!(
            acp.respond_to_approval(&json!("q-req-1"), "accept").await,
            Err(RespondError::Unknown)
        );
        assert_eq!(
            acp.respond_to_prompt(&json!(7), &json!({})).await,
            Err(RespondError::Unknown)
        );
        assert_eq!(acp.pending_requests().len(), 2);

        // Unknown ids stay `Unknown`, distinct from a write failure.
        assert_eq!(
            acp.respond_to_approval(&json!("nope"), "accept").await,
            Err(RespondError::Unknown)
        );
    }

    fn scope(agent: &str, thread: &str, cwd: &str, fingerprint: &str) -> SessionScope {
        SessionScope {
            agent_id: agent.to_string(),
            thread_id: thread.to_string(),
            cwd: cwd.to_string(),
            context_fingerprint: fingerprint.to_string(),
        }
    }

    /// Install a duplex fake transport as the agent's stdin and mark
    /// the process alive+initialised, so scoped operations multiplex
    /// over it without spawning a real agent. Returns the agent side:
    /// frames the client writes can be read from it.
    async fn install_fake_transport(acp: &Acp) -> tokio::io::DuplexStream {
        let (client, agent) = tokio::io::duplex(64 * 1024);
        *acp.inner.stdin.lock().await = Some(Box::new(client));
        acp.inner.process_alive.store(true, Ordering::SeqCst);
        acp.inner.initialized.store(true, Ordering::SeqCst);
        acp.inner.ever_started.store(true, Ordering::SeqCst);
        agent
    }

    /// Pretend `scope` already has a live ACP session.
    fn seed_session(acp: &Acp, scope: &SessionScope, session_id: &str) {
        let entry = acp.entry_for(scope);
        *entry.identity.lock().unwrap() = (scope.cwd.clone(), scope.context_fingerprint.clone());
        *entry.session_id.lock().unwrap() = Some(session_id.to_string());
        acp.inner
            .session_index
            .lock()
            .unwrap()
            .insert(session_id.to_string(), entry.key.clone());
    }

    async fn read_frame(agent: &mut tokio::io::DuplexStream) -> Value {
        use tokio::io::AsyncReadExt;
        let mut line = Vec::new();
        loop {
            let byte = agent.read_u8().await.expect("fake agent frame byte");
            if byte == b'\n' {
                break;
            }
            line.push(byte);
        }
        serde_json::from_slice(&line).expect("fake agent frame is JSON")
    }

    fn update_frame(session_id: &str, text: &str) -> Value {
        json!({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": session_id,
                "update": {
                    "sessionUpdate": "agent_message_chunk",
                    "content": { "type": "text", "text": text }
                }
            }
        })
    }

    fn permission_frame(session_id: &str, id: u64) -> Value {
        json!({
            "jsonrpc": "2.0",
            "id": id,
            "method": "session/request_permission",
            "params": {
                "sessionId": session_id,
                "toolCall": { "toolCallId": format!("call-{id}"), "kind": "execute" },
                "options": [
                    { "optionId": "allow-1", "name": "Allow once", "kind": "allow_once" },
                    { "optionId": "deny-1", "name": "Reject once", "kind": "reject_once" }
                ]
            }
        })
    }

    #[test]
    fn prompt_blocks_accept_string_array_and_single_object() {
        assert_eq!(
            normalise_prompt_blocks(json!("oi")).unwrap(),
            json!([{ "type": "text", "text": "oi" }])
        );
        let image = json!([{ "type": "image", "data": "AA==", "mimeType": "image/png" }]);
        assert_eq!(normalise_prompt_blocks(image.clone()).unwrap(), image);
        assert_eq!(
            normalise_prompt_blocks(json!({ "type": "text", "text": "x" })).unwrap(),
            json!([{ "type": "text", "text": "x" }])
        );
        assert!(normalise_prompt_blocks(json!([])).is_err());
        assert!(normalise_prompt_blocks(json!(42)).is_err());
        assert!(normalise_prompt_blocks(json!(null)).is_err());
        assert!(normalise_prompt_blocks(json!(["text"])).is_err());
    }

    #[test]
    fn restart_retry_never_sabotages_a_live_scope() {
        // Process already dead: restarting breaks nobody new.
        assert!(restart_is_safe(false, true, true));
        // Alive and alone: restart is the historical behaviour.
        assert!(restart_is_safe(true, false, false));
        // Alive with another scope's turn or session: never restart.
        assert!(!restart_is_safe(true, true, false));
        assert!(!restart_is_safe(true, false, true));
    }

    #[tokio::test]
    async fn reset_and_cancel_touch_only_the_named_scope() {
        let acp = Acp::new_with_config("opencode".to_string(), false, None);
        let mut agent = install_fake_transport(&acp).await;
        seed_session(&acp, &scope("a", "t1", "/w", "f1"), "sess-a1");
        seed_session(&acp, &scope("a", "t2", "/w", "f1"), "sess-a2");
        seed_session(&acp, &scope("b", "t1", "/w", "f1"), "sess-b1");
        seed_session(&acp, &default_scope("/w"), "sess-default");
        assert_eq!(
            acp.active_scopes()
                .iter()
                .map(|scope| (scope.agent_id.clone(), scope.thread_id.clone()))
                .collect::<Vec<_>>(),
            vec![
                ("".to_string(), "".to_string()),
                ("a".to_string(), "t1".to_string()),
                ("a".to_string(), "t2".to_string()),
                ("b".to_string(), "t1".to_string()),
            ]
        );

        // Cancel one thread: exactly one notice, for its session.
        assert!(acp.cancel_scope("a", Some("t1")).await);
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["method"], "session/cancel");
        assert_eq!(frame["params"]["sessionId"], "sess-a1");
        assert_eq!(acp.active_scopes().len(), 4, "cancel keeps sessions");

        // Legacy cancel reaches only the default scope.
        assert!(acp.cancel().await);
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["params"]["sessionId"], "sess-default");

        // Reset one thread, then the rest of that agent: the other
        // agent and the default scope survive both.
        acp.reset_scope("a", Some("t1")).await;
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["params"]["sessionId"], "sess-a1");
        assert_eq!(
            acp.active_scopes()
                .iter()
                .map(|scope| (scope.agent_id.clone(), scope.thread_id.clone()))
                .collect::<Vec<_>>(),
            vec![
                ("".to_string(), "".to_string()),
                ("a".to_string(), "t2".to_string()),
                ("b".to_string(), "t1".to_string()),
            ]
        );
        acp.reset_scope("a", None).await;
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["params"]["sessionId"], "sess-a2");

        // Legacy reset drops only the default scope.
        acp.reset_session().await;
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["params"]["sessionId"], "sess-default");
        assert_eq!(
            acp.active_scopes()
                .iter()
                .map(|scope| (scope.agent_id.clone(), scope.thread_id.clone()))
                .collect::<Vec<_>>(),
            vec![("b".to_string(), "t1".to_string())]
        );

        // Unknown scope: no notice, honest false.
        assert!(!acp.cancel_scope("nope", Some("t9")).await);
    }

    #[tokio::test]
    async fn identity_change_rotates_only_that_scope() {
        let acp = Arc::new(Acp::new_with_config("opencode".to_string(), false, None));
        let mut agent = install_fake_transport(&acp).await;
        seed_session(&acp, &scope("a", "t1", "/old", "f1"), "sess-a1");
        seed_session(&acp, &scope("b", "t1", "/w", "f1"), "sess-b1");

        // Same key, new cwd+fingerprint: rotate a/t1, leave b/t1 alone.
        let prompt = {
            let acp = Arc::clone(&acp);
            tokio::spawn(async move {
                acp.prompt_scoped(&scope("a", "t1", "/new", "f2"), json!("oi"), None)
                    .await
            })
        };
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["method"], "session/cancel");
        assert_eq!(frame["params"]["sessionId"], "sess-a1");
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["method"], "session/new");
        assert_eq!(frame["params"]["cwd"], "/new");
        let new_id = frame["id"].as_u64().expect("session/new id");
        assert!(handle_agent_message(
            &acp.inner,
            &json!({
                "jsonrpc": "2.0", "id": new_id,
                "result": { "sessionId": "sess-a2", "configOptions": [] }
            })
        )
        .is_none());
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["method"], "session/prompt");
        assert_eq!(frame["params"]["sessionId"], "sess-a2");
        let prompt_id = frame["id"].as_u64().expect("prompt id");
        handle_agent_message(&acp.inner, &update_frame("sess-a2", "resposta"));
        handle_agent_message(
            &acp.inner,
            &json!({
                "jsonrpc": "2.0", "id": prompt_id,
                "result": { "stopReason": "end_turn" }
            }),
        );
        let (reply, stop) = prompt.await.expect("prompt task").expect("prompt ok");
        assert_eq!(reply, "resposta");
        assert_eq!(stop, "end_turn");
        assert_eq!(
            acp.active_scopes()
                .iter()
                .map(|scope| (scope.agent_id.clone(), scope.thread_id.clone()))
                .collect::<Vec<_>>(),
            vec![
                ("a".to_string(), "t1".to_string()),
                ("b".to_string(), "t1".to_string()),
            ]
        );
    }

    #[tokio::test]
    async fn concurrent_prompts_route_chunks_sinks_and_permissions() {
        let acp = Arc::new(Acp::new_with_config("opencode".to_string(), false, None));
        let mut agent = install_fake_transport(&acp).await;
        let scope_a = scope("a", "t1", "/w", "f1");
        let scope_b = scope("b", "t2", "/w", "f1");
        seed_session(&acp, &scope_a, "sess-a");
        seed_session(&acp, &scope_b, "sess-b");
        acp.note_client_capabilities(&["pending-approval-v1", "pending-prompts-v1"]);
        for (agent_id, thread_id) in [("a", "t1"), ("b", "t2")] {
            acp.set_turn_context(TurnContext {
                agent_id: agent_id.to_string(),
                thread_id: thread_id.to_string(),
                turn_id: format!("turn-{agent_id}"),
                cwd: "/w".to_string(),
            });
        }
        let (sink_a_tx, mut sink_a_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        let (sink_b_tx, mut sink_b_rx) = tokio::sync::mpsc::channel::<String>(CHUNK_SINK_CAPACITY);
        acp.set_chunk_sink_scoped(&scope_a, Some(sink_a_tx));
        acp.set_chunk_sink_scoped(&scope_b, Some(sink_b_tx));

        let prompt_a = {
            let acp = Arc::clone(&acp);
            let scope_a = scope_a.clone();
            tokio::spawn(async move { acp.prompt_scoped(&scope_a, json!("A?"), None).await })
        };
        let prompt_b = {
            let acp = Arc::clone(&acp);
            let scope_b = scope_b.clone();
            tokio::spawn(async move { acp.prompt_scoped(&scope_b, json!("B?"), None).await })
        };
        // Both prompt frames arrive before either is answered: no
        // global serialisation inside Acp.
        let first = read_frame(&mut agent).await;
        let second = read_frame(&mut agent).await;
        assert_eq!(first["method"], "session/prompt");
        assert_eq!(second["method"], "session/prompt");
        let mut prompt_ids = HashMap::new();
        for frame in [&first, &second] {
            prompt_ids.insert(
                frame["params"]["sessionId"].as_str().unwrap().to_string(),
                frame["id"].as_u64().unwrap(),
            );
        }
        assert!(prompt_ids.contains_key("sess-a") && prompt_ids.contains_key("sess-b"));

        // Interleaved chunks route by sessionId; thoughts and unknown
        // sessions never land in a reply.
        handle_agent_message(&acp.inner, &update_frame("sess-b", "B1"));
        handle_agent_message(&acp.inner, &update_frame("sess-a", "A1"));
        handle_agent_message(
            &acp.inner,
            &json!({
                "jsonrpc": "2.0", "method": "session/update",
                "params": { "sessionId": "sess-a", "update": {
                    "sessionUpdate": "agent_thought_chunk",
                    "content": { "type": "text", "text": "thinking" } } }
            }),
        );
        handle_agent_message(&acp.inner, &update_frame("sess-unknown", "lost"));
        handle_agent_message(&acp.inner, &update_frame("sess-b", "B2"));

        // Permission requests are held against their own turn.
        assert!(handle_agent_message(&acp.inner, &permission_frame("sess-b", 900)).is_none());
        assert!(handle_agent_message(&acp.inner, &permission_frame("sess-a", 901)).is_none());
        let held = acp.pending_requests();
        assert_eq!(held.len(), 2);
        assert_eq!(
            (
                held[0].agent_id.as_str(),
                held[0].thread_id.as_str(),
                held[0].session_id.as_str()
            ),
            ("b", "t2", "sess-b")
        );
        assert_eq!(
            (
                held[1].agent_id.as_str(),
                held[1].thread_id.as_str(),
                held[1].session_id.as_str()
            ),
            ("a", "t1", "sess-a")
        );

        // Answer B's approval; A's stays held until its turn ends.
        acp.respond_to_approval(&json!(900), "accept")
            .await
            .expect("respond ok");
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["id"], 900);
        assert_eq!(frame["result"]["outcome"]["optionId"], "allow-1");
        assert_eq!(acp.pending_requests().len(), 1);

        // Responses in reverse order still reach the right waiter.
        for session_id in ["sess-b", "sess-a"] {
            handle_agent_message(
                &acp.inner,
                &json!({
                    "jsonrpc": "2.0", "id": prompt_ids[session_id],
                    "result": { "stopReason": "end_turn" }
                }),
            );
        }
        let (reply_a, _) = prompt_a.await.expect("task a").expect("prompt a");
        let (reply_b, _) = prompt_b.await.expect("task b").expect("prompt b");
        assert_eq!(reply_a, "A1");
        assert_eq!(reply_b, "B1B2");
        assert_eq!(sink_a_rx.try_recv().unwrap(), "A1");
        assert!(sink_a_rx.try_recv().is_err());
        assert_eq!(sink_b_rx.try_recv().unwrap(), "B1");
        assert_eq!(sink_b_rx.try_recv().unwrap(), "B2");
        // A's held request was released as cancelled at its turn end;
        // nothing is left hanging.
        assert!(acp.pending_requests().is_empty());
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["id"], 901);
        assert_eq!(frame["result"]["outcome"]["outcome"], "cancelled");
    }

    #[tokio::test]
    async fn same_scope_prompts_serialise_fifo() {
        let acp = Arc::new(Acp::new_with_config("opencode".to_string(), false, None));
        let mut agent = install_fake_transport(&acp).await;
        let scope_a = scope("a", "t1", "/w", "f1");
        seed_session(&acp, &scope_a, "sess-a");

        let first = {
            let acp = Arc::clone(&acp);
            let scope_a = scope_a.clone();
            tokio::spawn(async move { acp.prompt_scoped(&scope_a, json!("one"), None).await })
        };
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["params"]["prompt"][0]["text"], "one");
        let first_id = frame["id"].as_u64().unwrap();

        let second = {
            let acp = Arc::clone(&acp);
            let scope_a = scope_a.clone();
            tokio::spawn(async move { acp.prompt_scoped(&scope_a, json!("two"), None).await })
        };
        // The second prompt must not reach the agent while the first
        // turn on the same session is still running.
        assert!(
            tokio::time::timeout(Duration::from_millis(80), read_frame(&mut agent))
                .await
                .is_err(),
            "same-scope prompt leaked past the turn lock"
        );
        handle_agent_message(&acp.inner, &update_frame("sess-a", "1"));
        handle_agent_message(
            &acp.inner,
            &json!({ "jsonrpc": "2.0", "id": first_id, "result": { "stopReason": "end_turn" } }),
        );
        assert_eq!(first.await.expect("task").expect("prompt").0, "1");

        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["params"]["prompt"][0]["text"], "two");
        let second_id = frame["id"].as_u64().unwrap();
        handle_agent_message(&acp.inner, &update_frame("sess-a", "2"));
        handle_agent_message(
            &acp.inner,
            &json!({ "jsonrpc": "2.0", "id": second_id, "result": { "stopReason": "end_turn" } }),
        );
        assert_eq!(second.await.expect("task").expect("prompt").0, "2");
    }

    #[tokio::test]
    async fn timeout_none_waits_and_some_caps_only_that_scope() {
        let acp = Arc::new(Acp::new_with_config("opencode".to_string(), false, None));
        let mut agent = install_fake_transport(&acp).await;
        let scope_a = scope("a", "t1", "/w", "f1");
        let scope_b = scope("b", "t1", "/w", "f1");
        seed_session(&acp, &scope_a, "sess-a");
        seed_session(&acp, &scope_b, "sess-b");

        // None: no hard cap — still running well past a short wait,
        // heartbeat chunks keep arriving, then it completes.
        let prompt = {
            let acp = Arc::clone(&acp);
            let scope_a = scope_a.clone();
            tokio::spawn(async move { acp.prompt_scoped(&scope_a, json!("slow"), None).await })
        };
        let frame = read_frame(&mut agent).await;
        let prompt_id = frame["id"].as_u64().unwrap();
        tokio::time::sleep(Duration::from_millis(80)).await;
        assert!(!prompt.is_finished(), "timeout None must not cap the turn");
        handle_agent_message(&acp.inner, &update_frame("sess-a", "alive"));
        handle_agent_message(
            &acp.inner,
            &json!({ "jsonrpc": "2.0", "id": prompt_id, "result": { "stopReason": "end_turn" } }),
        );
        assert_eq!(prompt.await.expect("task").expect("prompt").0, "alive");

        // Some(d): only this scope is cancelled + invalidated; the
        // other scope's session and the process stay up.
        let error = acp
            .prompt_scoped(&scope_a, json!("cap me"), Some(Duration::from_millis(50)))
            .await
            .expect_err("explicit cap must fire");
        assert!(error.to_string().contains("timed out"), "{error}");
        // Drain the prompt frame and the cancel notice for sess-a.
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["method"], "session/prompt");
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["method"], "session/cancel");
        assert_eq!(frame["params"]["sessionId"], "sess-a");
        assert_eq!(
            acp.active_scopes()
                .iter()
                .map(|scope| (scope.agent_id.clone(), scope.thread_id.clone()))
                .collect::<Vec<_>>(),
            vec![("b".to_string(), "t1".to_string())],
            "timed-out scope invalidated, other scope untouched"
        );
        assert!(acp.inner.process_alive.load(Ordering::SeqCst));
    }

    #[tokio::test]
    async fn eof_fails_waiters_and_stale_generation_clears_nothing() {
        let acp = Arc::new(Acp::new_with_config("opencode".to_string(), false, None));
        let mut agent = install_fake_transport(&acp).await;
        seed_session(&acp, &scope("a", "t1", "/w", "f1"), "sess-a");
        let generation = acp.inner.process_gen.load(Ordering::SeqCst);

        let request = {
            let acp = Arc::clone(&acp);
            tokio::spawn(async move {
                acp.request_timeout("session/prompt", json!({ "sessionId": "sess-a" }), None)
                    .await
            })
        };
        let _frame = read_frame(&mut agent).await;
        handle_process_eof(&acp.inner, generation);
        let error = request
            .await
            .expect("request task")
            .expect_err("EOF must fail the waiter, not hang it");
        assert!(error.contains("closed the connection"), "{error}");
        assert!(acp.active_scopes().is_empty());
        assert!(!acp.inner.process_alive.load(Ordering::SeqCst));

        // A stale EOF for the dead generation must not clear state
        // established after it.
        seed_session(&acp, &scope("a", "t1", "/w", "f1"), "sess-a2");
        handle_process_eof(&acp.inner, generation);
        assert_eq!(
            acp.active_scopes()
                .iter()
                .map(|scope| (scope.agent_id.clone(), scope.thread_id.clone()))
                .collect::<Vec<_>>(),
            vec![("a".to_string(), "t1".to_string())]
        );
    }

    #[tokio::test]
    async fn cancel_scope_releases_only_its_held_requests() {
        let acp = Acp::new_with_config("opencode".to_string(), false, None);
        let mut agent = install_fake_transport(&acp).await;
        seed_session(&acp, &scope("a", "t1", "/w", "f1"), "sess-a");
        seed_session(&acp, &scope("b", "t1", "/w", "f1"), "sess-b");
        acp.note_client_capabilities(&["pending-approval-v1"]);
        for agent_id in ["a", "b"] {
            acp.set_turn_context(TurnContext {
                agent_id: agent_id.to_string(),
                thread_id: "t1".to_string(),
                turn_id: format!("turn-{agent_id}"),
                cwd: "/w".to_string(),
            });
        }
        assert!(handle_agent_message(&acp.inner, &permission_frame("sess-a", 910)).is_none());
        assert!(handle_agent_message(&acp.inner, &permission_frame("sess-b", 911)).is_none());
        assert_eq!(acp.pending_requests().len(), 2);

        assert!(acp.cancel_scope("a", Some("t1")).await);
        // Cancel notice first, then A's held reply as cancelled.
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["method"], "session/cancel");
        assert_eq!(frame["params"]["sessionId"], "sess-a");
        let frame = read_frame(&mut agent).await;
        assert_eq!(frame["id"], 910);
        assert_eq!(frame["result"]["outcome"]["outcome"], "cancelled");
        let held = acp.pending_requests();
        assert_eq!(held.len(), 1);
        assert_eq!(held[0].session_id, "sess-b");

        // Legacy cancel_all_pending reaches only the default scope:
        // B's held request survives it.
        acp.cancel_all_pending().await;
        assert_eq!(acp.pending_requests().len(), 1);
    }
}

/// True for effort options the session-settings surface must not expose
/// (reasoning effort has its own per-agent field): a `select` whose category
/// is `thought_level`, or whose every choice value reads as an effort level.
fn is_effort_option(option: &Value) -> bool {
    if option.get("type").and_then(Value::as_str) != Some("select") {
        return false;
    }
    let category = option.get("category").and_then(Value::as_str).unwrap_or("");
    if category == "thought_level" {
        return true;
    }
    if category.is_empty() {
        return false;
    }
    let values: Vec<&str> = option
        .get("options")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(|entry| entry.get("value").and_then(Value::as_str))
                .collect()
        })
        .unwrap_or_default();
    !values.is_empty() && values.iter().all(|value| is_effort_value(value))
}

fn is_effort_value(value: &str) -> bool {
    matches!(
        value.to_ascii_lowercase().as_str(),
        "low" | "medium" | "high" | "xhigh" | "max" | "minimal" | "none"
    )
}

/// Mirrors the Bun `isAdditionalSetting` guard: never surface model/effort/
/// mode switches, and keep permission/security-flavoured options hidden (the
/// host must not offer to loosen its own sandbox over the wire).
fn is_additional_setting(option: &Value) -> bool {
    if is_effort_option(option) {
        return false;
    }
    let id = option.get("id").and_then(Value::as_str).unwrap_or("");
    let category = option.get("category").and_then(Value::as_str).unwrap_or("");
    for marker in [category.to_ascii_lowercase(), id.to_ascii_lowercase()] {
        if matches!(marker.as_str(), "model" | "thought_level" | "mode") {
            return false;
        }
    }
    let name = option
        .get("name")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_ascii_lowercase();
    let lowered = format!("{id} {category} {name}").to_ascii_lowercase();
    const RESTRICTED: [&str; 20] = [
        "permission",
        "approv",
        "access",
        "sandbox",
        "security",
        "credential",
        "password",
        "secret",
        "token",
        "api_key",
        "api-key",
        "apikey",
        "auth",
        "bypass",
        "unrestricted",
        "yolo",
        "trust",
        "autoexec",
        "auto-exec",
        "allowall",
    ];
    if RESTRICTED.iter().any(|needle| lowered.contains(needle)) {
        return false;
    }
    // `\bmode\b` in the Bun regex: a standalone "mode" token in id/category.
    // Everything else is an additional setting; the check above already
    // rejected the model/effort/security knobs.
    if [id, category].iter().any(|text| {
        text.split(['_', '-', ' '])
            .any(|word| word.eq_ignore_ascii_case("mode"))
    }) {
        return false;
    }
    true
}

/// The `agent-session-settings-v1` snapshot: the ACP `configOptions` list
/// minus the model/effort/mode/security knobs, normalised to the codec shape
/// (`{id, name, description?, category?, type, currentValue, options?}`),
/// flattening grouped select choices (`{name, options:[...]}` entries become
/// one choice each, tagged with `group`). Pure: reused by the routes and
/// unit-tested directly.
pub fn session_settings_snapshot(config_options: &Value) -> Vec<Value> {
    let Some(list) = config_options.as_array() else {
        return Vec::new();
    };
    let mut out: Vec<Value> = Vec::new();
    for option in list.iter().take(64) {
        if !is_additional_setting(option) {
            continue;
        }
        let Some(id) = option.get("id").and_then(Value::as_str) else {
            continue;
        };
        let Some(name) = option.get("name").and_then(Value::as_str) else {
            continue;
        };
        let kind = option.get("type").and_then(Value::as_str).unwrap_or("");
        let mut entry = json!({ "id": id, "name": name });
        if let Some(description) = option.get("description").and_then(Value::as_str) {
            entry["description"] = json!(description);
        }
        if let Some(category) = option.get("category").and_then(Value::as_str) {
            if !category.is_empty() {
                entry["category"] = json!(category);
            }
        }
        let current = option.get("currentValue").cloned().unwrap_or(Value::Null);
        if kind == "boolean" {
            entry["type"] = json!("boolean");
            entry["currentValue"] = json!(current.is_boolean() && current.as_bool() == Some(true));
        } else if kind == "select" {
            entry["type"] = json!("select");
            entry["currentValue"] = json!(current.as_str().unwrap_or(""));
            let mut choices: Vec<Value> = Vec::new();
            if let Some(raw) = option.get("options").and_then(Value::as_array) {
                for item in raw {
                    let group = item.get("options");
                    let leaves: Vec<&Value> = match group {
                        Some(Value::Array(nested)) => nested.iter().collect(),
                        _ => vec![item],
                    };
                    let group_name = item.get("name").and_then(Value::as_str);
                    for leaf in leaves {
                        let (Some(value), Some(choice_name)) = (
                            leaf.get("value").and_then(Value::as_str),
                            leaf.get("name").and_then(Value::as_str),
                        ) else {
                            continue;
                        };
                        let mut choice = json!({ "value": value, "name": choice_name });
                        if let Some(description) = leaf.get("description").and_then(Value::as_str) {
                            choice["description"] = json!(description);
                        }
                        if group.is_some() {
                            if let Some(group_name) = group_name {
                                choice["group"] = json!(group_name);
                            }
                        }
                        choices.push(choice);
                    }
                }
            }
            entry["options"] = Value::Array(choices);
        } else {
            continue;
        }
        out.push(entry);
    }
    out
}
