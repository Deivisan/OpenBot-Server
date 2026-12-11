//! ACP client: JSON-RPC 2.0 over newline-delimited stdio with the agent process.
//!
//! Same framing and methods the Bun host uses (`initialize`, `session/new`,
//! `session/prompt`, `session/update` notifications). One turn at a time.

use std::collections::HashMap;
use std::path::PathBuf;
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::process::{Child, ChildStdin, Command};
use tokio::sync::{oneshot, Mutex as AsyncMutex};

type RpcResult = Result<Value, String>;

struct Inner {
    child: Mutex<Option<Child>>,
    stdin: AsyncMutex<Option<ChildStdin>>,
    pending: Mutex<HashMap<u64, oneshot::Sender<RpcResult>>>,
    chunks: Mutex<Vec<String>>,
    next_id: AtomicU64,
    session: AsyncMutex<Option<String>>,
    models: Mutex<Value>,
    /// Raw `configOptions` from the live session (`session/new` response,
    /// refreshed by every `session/set_config_option` reply). The full ACP
    /// list, model included; the session-settings snapshot filters it.
    config_options: Mutex<Value>,
    last_error: Mutex<Option<String>>,
    /// Live assistant text, forwarded per chunk while a turn runs (remote
    /// streaming). `None` means the text is only collected for the reply.
    /// The `u64` is the install generation (see `chunk_sink_seq`): the
    /// turn that installed the sink owns a `ChunkSinkGuard` carrying the
    /// same generation, so its cleanup can tell its own sink apart from
    /// one a later turn installed over it.
    ///
    /// TODO(CR-032): this channel is unbounded, so a stalled or slow
    /// consumer lets queued chunks grow memory without limit for the
    /// whole turn. The fix is a bounded channel with `try_send` and a
    /// counted drop on full, but that changes the public
    /// `install_chunk_sink` / `set_chunk_sink` API and every caller in
    /// the other crates, so it cannot land in this file alone.
    chunk_sink: Mutex<Option<(u64, tokio::sync::mpsc::UnboundedSender<String>)>>,
    /// Monotonic install counter for `chunk_sink`; every install (guarded
    /// or legacy) takes a fresh generation, never reused.
    chunk_sink_seq: AtomicU64,
    /// Agent -> client `session/request_permission` calls held for the
    /// user (see `PendingRequest`); a call that is not held is answered
    /// `cancelled`, never auto-allowed. Keyed by the JSON
    /// rendering of the ACP request id.
    held_requests: Mutex<HashMap<String, PendingRequest>>,
    /// Monotonic sequence for held requests (list order + question ids).
    held_seq: AtomicU64,
    /// The turn a permission request belongs to, set by the chat path while
    /// a turn runs so the read loop can attribute requests.
    turn_context: Mutex<Option<TurnContext>>,
    /// Last time a team-protocol frame announced the approval / prompt
    /// capability: a request only pends while a client that serves the UI
    /// was seen recently (otherwise the turn would block for nobody).
    approval_seen: Mutex<Option<std::time::Instant>>,
    prompts_seen: Mutex<Option<std::time::Instant>>,
    /// Lifecycle knobs (see `parse_warmup_enabled` / `parse_idle_timeout`):
    /// whether the agent is warmed at boot, and how long it may sit idle
    /// before the reaper stops it (`None` = never stops on its own).
    warmup_enabled: bool,
    idle_timeout: Option<Duration>,
    /// Last time a session was established or a turn ended. `None` until
    /// the agent first runs; the idle reaper only stops a session that
    /// has been idle for the whole timeout.
    last_activity: Mutex<Option<Instant>>,
    /// Turns currently inside `prompt_once`. The idle reaper never stops
    /// the agent while one is in flight.
    active_turns: AtomicUsize,
    /// An `ensure_session` is in progress right now.
    establishing: AtomicBool,
    /// The agent process was spawned at least once since host start.
    /// Distinguishes "warming up" from "warm-up off / shut down idle":
    /// with warm-up on and no spawn yet the agent is still starting,
    /// with warm-up off (or after an idle stop) it is idle.
    ever_started: AtomicBool,
    /// Tool-less profile generation (Bun `profileGeneration`): a
    /// disposable second agent process whose
    /// `session/request_permission` calls are never held for the user
    /// and always answered `cancelled`. The main instance keeps
    /// `false`: it may hold a request for the user, and a request it
    /// does not hold is likewise answered `cancelled` — no instance
    /// ever auto-allows.
    profile_generation: bool,
    /// Extra environment for the agent spawn (the profile instance
    /// carries `OPENCODE_CONFIG_CONTENT`; the main instance is empty).
    extra_env: Vec<(String, String)>,
    /// Disposable working directory of the profile instance: the spawn
    /// runs with it as `current_dir`, so nothing the agent resolves
    /// relative to its process cwd can land in the host's directory.
    /// `None` on the main instance (spawn cwd unchanged).
    profile_cwd: Option<PathBuf>,
}

/// One option of a held `session/request_permission` call.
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

/// Guards `establishing`: set while an `ensure_session` is in progress,
/// cleared on drop (every exit path, success or failure).
struct EstablishingGuard<'a> {
    flag: &'a AtomicBool,
}

impl<'a> EstablishingGuard<'a> {
    fn new(flag: &'a AtomicBool) -> Self {
        flag.store(true, Ordering::SeqCst);
        Self { flag }
    }
}

impl Drop for EstablishingGuard<'_> {
    fn drop(&mut self) {
        self.flag.store(false, Ordering::SeqCst);
    }
}

/// Guards `active_turns`: counted while a `prompt_once` is in flight so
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
                pending: Mutex::new(HashMap::new()),
                chunks: Mutex::new(Vec::new()),
                next_id: AtomicU64::new(1),
                session: AsyncMutex::new(None),
                models: Mutex::new(json!([])),
                config_options: Mutex::new(json!([])),
                last_error: Mutex::new(None),
                chunk_sink: Mutex::new(None),
                chunk_sink_seq: AtomicU64::new(0),
                held_requests: Mutex::new(HashMap::new()),
                held_seq: AtomicU64::new(0),
                turn_context: Mutex::new(None),
                approval_seen: Mutex::new(None),
                prompts_seen: Mutex::new(None),
                warmup_enabled,
                idle_timeout,
                last_activity: Mutex::new(None),
                active_turns: AtomicUsize::new(0),
                establishing: AtomicBool::new(false),
                ever_started: AtomicBool::new(false),
                profile_generation,
                extra_env,
                profile_cwd,
            }),
            command,
        }
    }

    /// Whether the host warms the agent at boot (`OPENBOT_HEADLESS_WARMUP`,
    /// default on).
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
        if self.inner.establishing.load(Ordering::SeqCst) {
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
    pub async fn shutdown_if_idle(&self) -> bool {
        let Some(timeout) = self.inner.idle_timeout else {
            return false;
        };
        if self.inner.active_turns.load(Ordering::SeqCst) > 0 {
            return false;
        }
        if self.inner.establishing.load(Ordering::SeqCst) {
            return false;
        }
        let mut session = self.inner.session.lock().await;
        if session.is_none() {
            return false;
        }
        if self.inner.active_turns.load(Ordering::SeqCst) > 0 {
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
        // Session lock held from here: `ensure_session` cannot start a
        // turn under us, and `reset_state` takes the locks in this same
        // order, so this cannot deadlock against it.
        self.shutdown_now();
        *session = None;
        *self.inner.stdin.lock().await = None;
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

    /// Non-blocking: a warm-up holding the session lock reads as "not ready".
    pub fn session_ready(&self) -> bool {
        self.inner
            .session
            .try_lock()
            .map(|g| g.is_some())
            .unwrap_or(false)
    }

    /// Installs the live chunk sink for one turn and returns the guard
    /// that owns it: hold the guard until the turn ends, on every exit
    /// path. Dropping it clears the sink if it is still this turn's (see
    /// `ChunkSinkGuard`), so an aborted turn cannot leave its sink — and
    /// the delta forwarder waiting on it — behind for the next turn to
    /// trip over. The sink gets the same text that goes into the final
    /// reply, one ACP chunk at a time. Replacing a sink drops the old
    /// sender, ending the previous turn's forwarder.
    #[must_use = "dropping the guard clears the sink; hold it for the whole turn"]
    pub fn install_chunk_sink(
        &self,
        sink: tokio::sync::mpsc::UnboundedSender<String>,
    ) -> ChunkSinkGuard {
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
    pub fn set_chunk_sink(&self, sink: Option<tokio::sync::mpsc::UnboundedSender<String>>) {
        self.replace_chunk_sink(sink);
    }

    /// Swaps the chunk sink, returning the generation assigned to the new
    /// sink (`0` when clearing; generations start at 1 and never repeat).
    fn replace_chunk_sink(&self, sink: Option<tokio::sync::mpsc::UnboundedSender<String>>) -> u64 {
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
    pub fn set_turn_context(&self, context: TurnContext) {
        if let Ok(mut slot) = self.inner.turn_context.lock() {
            *slot = Some(context);
        }
    }

    pub fn clear_turn_context(&self) {
        if let Ok(mut slot) = self.inner.turn_context.lock() {
            *slot = None;
        }
    }

    /// Record the capabilities a team-protocol frame announced: a
    /// permission request only pends while a client that serves the
    /// approval UI was seen recently.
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
    /// `pub` rather than `#[cfg(test)]` or a cargo feature): pretend a
    /// session is live, no agent process spawned. Production code
    /// must not call it.
    pub async fn set_session_id_for_test(&self, session_id: &str) {
        *self.inner.session.lock().await = Some(session_id.to_string());
    }

    /// Answer a held approval: accept picks the first `allow_once` (else
    /// `allow_always`), decline the first `reject_once` (else
    /// `reject_always`); no matching option cancels. Unknown ids and
    /// question entries are not approvals.
    pub async fn respond_to_approval(
        &self,
        request_id: &Value,
        decision: &str,
    ) -> Result<(), RespondError> {
        let key = pending_key(request_id);
        let Some(entry) = self
            .inner
            .held_requests
            .lock()
            .ok()
            .and_then(|mut held| held.remove(&key))
            .filter(|entry| !entry.is_question())
        else {
            return Err(RespondError::Unknown);
        };
        let reply = approval_reply(&entry, decision);
        if let Err(error) = write_message(&self.inner, &reply).await {
            eprintln!("acp: pending approval reply failed: {error}");
            // The reply never reached the agent: put the entry back
            // (without clobbering a newer entry with the same id) so
            // the client can retry instead of losing the approval.
            // The expiry task armed at registration still bounds it.
            if let Ok(mut held) = self.inner.held_requests.lock() {
                held.entry(key).or_insert(entry);
            }
            return Err(RespondError::WriteFailed);
        }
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
        let Some(entry) = self
            .inner
            .held_requests
            .lock()
            .ok()
            .and_then(|mut held| held.remove(&key))
            .filter(|entry| entry.is_question())
        else {
            return Err(RespondError::Unknown);
        };
        let reply = prompt_reply(&entry, answers);
        if let Err(error) = write_message(&self.inner, &reply).await {
            eprintln!("acp: pending prompt reply failed: {error}");
            // Same retry contract as `respond_to_approval`: restore
            // the entry (never clobbering a newer one) and report the
            // failure instead of a false success.
            if let Ok(mut held) = self.inner.held_requests.lock() {
                held.entry(key).or_insert(entry);
            }
            return Err(RespondError::WriteFailed);
        }
        Ok(())
    }

    /// Release every held request as `cancelled` (turn end).
    pub async fn cancel_all_pending(&self) {
        cancel_all_pending_entries(&self.inner).await;
    }

    pub fn models(&self) -> Value {
        self.inner
            .models
            .lock()
            .map(|m| m.clone())
            .unwrap_or(json!([]))
    }

    /// Raw `configOptions` array of the live session (`[]` when no session
    /// was created yet). Feed it to [`session_settings_snapshot`].
    pub fn config_options(&self) -> Value {
        self.inner
            .config_options
            .lock()
            .map(|options| options.clone())
            .unwrap_or_else(|_| json!([]))
    }

    fn store_config_options(&self, created_or_reply: &Value) {
        if let Some(opts) = created_or_reply
            .get("configOptions")
            .and_then(Value::as_array)
        {
            if let Ok(mut slot) = self.inner.config_options.lock() {
                *slot = Value::Array(opts.clone());
            }
        }
    }

    pub async fn ensure_started(&self) -> anyhow::Result<()> {
        if self.inner.stdin.lock().await.is_some() {
            return Ok(());
        }
        let mut command = Command::new(&self.command);
        command
            .arg("acp")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .kill_on_drop(true);
        // Profile generation only: spawn isolation. The disposable
        // process runs inside its tmp cwd, inherited config pointers
        // are stripped so a host-level `OPENCODE_CONFIG` /
        // `OPENCODE_CONFIG_DIR` cannot redirect the tool-less profile
        // at some other config, and only the profile's own
        // `OPENCODE_CONFIG_CONTENT` (in `extra_env`) is set. On Unix
        // it also leads its own process group, so shutdown can kill
        // grandchildren without signalling the host's group. The main
        // instance is spawned exactly as before.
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
        *self.inner.child.lock().unwrap() = Some(child);
        *self.inner.stdin.lock().await = Some(stdin);

        let inner = Arc::clone(&self.inner);
        tokio::spawn(async move {
            let mut lines = BufReader::new(stdout).lines();
            while let Ok(Some(line)) = lines.next_line().await {
                let line = line.trim();
                if line.is_empty() {
                    continue;
                }
                let Ok(msg) = serde_json::from_str::<Value>(line) else {
                    continue;
                };

                // Agent -> client request: answer it. The JSON-RPC id spaces are
                // independent, so an id that also exists in `pending` (a
                // `session/prompt` in flight) must never be resolved here — doing
                // that answered our own call with `{}` and left the agent waiting.
                if let (Some(method), Some(id)) = (
                    msg.get("method").and_then(Value::as_str),
                    msg.get("id").cloned(),
                ) {
                    // A permission request may pend for the user when a
                    // capable client was seen recently; the reply then
                    // comes from the respond route, expiry, or turn end.
                    // Anything else — no capable client, no live
                    // session/turn, a malformed or duplicate request,
                    // or profile generation (which never pends) — is
                    // answered `cancelled` on the spot, never
                    // auto-allowed: no tool runs without the user's
                    // answer.
                    if method == "session/request_permission"
                        && !inner.profile_generation
                        && register_pending_request(&inner, msg.get("params"), id.clone())
                    {
                        continue;
                    }
                    let reply = agent_request_reply(method, id);
                    let inner = Arc::clone(&inner);
                    let method = method.to_string();
                    tokio::spawn(async move {
                        if let Err(error) = write_message(&inner, &reply).await {
                            eprintln!("acp: cannot answer {method}: {error}");
                        }
                    });
                    continue;
                }
                if let Some(method) = msg.get("method").and_then(Value::as_str) {
                    if method == "session/update" {
                        let kind = msg
                            .pointer("/params/update/sessionUpdate")
                            .and_then(Value::as_str);
                        // Thoughts and user echoes share the `content.text` shape; only
                        // the assistant's own message belongs in the reply.
                        if matches!(kind, None | Some("agent_message_chunk")) {
                            if let Some(text) = msg
                                .pointer("/params/update/content/text")
                                .and_then(Value::as_str)
                            {
                                if let Ok(mut c) = inner.chunks.lock() {
                                    c.push(text.to_string());
                                }
                                // Poison recovery like the guard: a
                                // poisoned sink mutex must not stop
                                // streaming for every later turn. The
                                // sender is cloned under the lock and
                                // used outside it.
                                let sink = inner
                                    .chunk_sink
                                    .lock()
                                    .unwrap_or_else(|poisoned| poisoned.into_inner())
                                    .as_ref()
                                    .map(|(_, tx)| tx.clone());
                                if let Some(tx) = sink {
                                    let _ = tx.send(text.to_string());
                                }
                            }
                        }
                    }
                    continue;
                }
                if let Some(id) = msg.get("id").and_then(Value::as_u64) {
                    let tx = inner.pending.lock().ok().and_then(|mut p| p.remove(&id));
                    if let Some(tx) = tx {
                        let out = if let Some(err) = msg.get("error") {
                            Err(err.to_string())
                        } else {
                            Ok(msg.get("result").cloned().unwrap_or(Value::Null))
                        };
                        let _ = tx.send(out);
                    }
                }
            }
        });
        Ok(())
    }

    async fn write(&self, msg: &Value) -> anyhow::Result<()> {
        write_message(&self.inner, msg).await
    }

    pub async fn request(&self, method: &str, params: Value, timeout_s: u64) -> RpcResult {
        let id = self.inner.next_id.fetch_add(1, Ordering::SeqCst);
        let (tx, rx) = oneshot::channel();
        self.inner
            .pending
            .lock()
            .map_err(|e| e.to_string())?
            .insert(id, tx);
        let msg = json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params});
        if let Err(e) = self.write(&msg).await {
            return Err(e.to_string());
        }
        match tokio::time::timeout(std::time::Duration::from_secs(timeout_s), rx).await {
            Ok(Ok(result)) => result,
            Ok(Err(_)) => Err("agent closed the connection".into()),
            Err(_) => {
                if let Ok(mut p) = self.inner.pending.lock() {
                    p.remove(&id);
                }
                Err(format!("{method} timed out after {timeout_s}s"))
            }
        }
    }

    /// Drops the ACP session so the next prompt starts a fresh context
    /// (`POST /v1/agent-context/clear`, the app's "new chat"). Held
    /// permission requests are released as `cancelled` first: dropping the
    /// session ends every turn on it, so no turn may stay blocked on an
    /// answer that will never come.
    pub async fn reset_session(&self) {
        self.cancel_all_pending().await;
        let mut guard = self.inner.session.lock().await;
        *guard = None;
    }

    /// Ask the agent to stop the running turn (`session/cancel` notification,
    /// ACP v1). Returns false when no session is known yet or the notice could
    /// not be written — the caller must not treat that as "turn stopped".
    ///
    /// Never queues behind a session being established: `ensure_session` holds
    /// this lock while it may be waiting on the agent to start, and a deadline
    /// handler that blocks here could never reach its kill path. No session
    /// means no running turn to cancel.
    pub async fn cancel(&self) -> bool {
        let session = match self.inner.session.try_lock() {
            Ok(guard) => guard.clone(),
            Err(_) => return false,
        };
        let Some(session) = session else {
            return false;
        };
        let notice = json!({
            "jsonrpc": "2.0",
            "method": "session/cancel",
            "params": { "sessionId": session },
        });
        // Bounded write: a wedged agent that stopped reading stdin
        // must not park the worker/reset path behind a full pipe.
        // Cancelling a write mid-line can leave a partial frame in
        // the pipe; that only happens when the agent is already not
        // reading, and the caller's kill path is what follows.
        let sent = match write_message_timeout(&self.inner, &notice, CANCEL_WRITE_TIMEOUT).await {
            Ok(()) => true,
            Err(e) => {
                eprintln!("acp: session/cancel write failed: {e}");
                false
            }
        };
        // A stopped turn must not leave a permission request hanging: the
        // agent's blocked tool call gets `cancelled` so it can finish
        // stopping.
        self.cancel_all_pending().await;
        sent
    }

    /// Parameters for the ACP `initialize` request. The client advertises no
    /// capabilities on purpose: the host answers `session/request_permission`
    /// (held for the user, else `cancelled`) but implements no
    /// `fs`/`terminal` client methods, so advertising them would make the
    /// agent call methods that answer -32601 (method not found).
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

    pub async fn ensure_session(&self, cwd: &str) -> anyhow::Result<String> {
        let mut guard = self.inner.session.lock().await;
        if let Some(id) = guard.as_ref() {
            return Ok(id.clone());
        }
        // Held for the whole establish: `agent_state` reads it as
        // "starting", and the idle reaper will not stop the agent under us.
        let _establishing = EstablishingGuard::new(&self.inner.establishing);
        self.ensure_started().await?;
        self.request("initialize", Self::initialize_params(), 60)
            .await
            .map_err(|e| anyhow::anyhow!("initialize failed: {e}"))?;

        let created = self
            .request("session/new", Self::session_new_params(cwd), 120)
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
        // Keep the full config-option list: the session-settings routes read
        // their snapshot from it and `set_config_option` refreshes it.
        self.store_config_options(&created);
        // The Bun host exposes `models`; the ACP agent we run reports the model
        // list as the `model` config option instead. Normalise both shapes.
        let mut models = created.get("models").cloned();
        if models.is_none() {
            if let Some(opts) = created.get("configOptions").and_then(Value::as_array) {
                if let Some(model) = opts
                    .iter()
                    .find(|o| o.get("id").and_then(Value::as_str) == Some("model"))
                {
                    let available: Vec<Value> = model
                        .get("options")
                        .and_then(Value::as_array)
                        .map(|list| {
                            list.iter()
                                .filter_map(|o| {
                                    let value = o.get("value")?.as_str()?;
                                    let name =
                                        o.get("name").and_then(Value::as_str).unwrap_or(value);
                                    Some(json!({ "modelId": value, "name": name }))
                                })
                                .collect()
                        })
                        .unwrap_or_default();
                    let current = model.get("currentValue").cloned().unwrap_or(Value::Null);
                    models =
                        Some(json!({ "availableModels": available, "currentModelId": current }));
                }
            }
        }
        if let Some(models) = models {
            *self.inner.models.lock().unwrap() = models;
        }
        *guard = Some(id.clone());
        self.set_error(None);
        self.note_activity();
        Ok(id)
    }

    pub async fn set_model(&self, value: &str, cwd: &str) -> anyhow::Result<Value> {
        let session = self.ensure_session(cwd).await?;
        let result = self
            .request(
                "session/set_config_option",
                json!({ "sessionId": session, "configId": "model", "value": value }),
                60,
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
        if let Ok(mut models) = self.inner.models.lock() {
            if let Some(obj) = models.as_object_mut() {
                obj.insert("currentModelId".into(), json!(value));
            }
        }
        self.store_config_options(&result);
        Ok(result)
    }

    /// Apply one session config option (`session/set_config_option`) and
    /// refresh the cached raw list from the reply. Boolean options carry an
    /// explicit `"type": "boolean"` marker, mirroring the Bun host.
    pub async fn set_config_option(
        &self,
        config_id: &str,
        value: &Value,
        cwd: &str,
    ) -> anyhow::Result<Value> {
        let session = self.ensure_session(cwd).await?;
        let params = if value.is_boolean() {
            json!({ "sessionId": session, "configId": config_id, "value": value, "type": "boolean" })
        } else {
            json!({ "sessionId": session, "configId": config_id, "value": value })
        };
        let result = self
            .request("session/set_config_option", params, 60)
            .await
            .map_err(|e| anyhow::anyhow!("set_config_option {config_id} failed: {e}"))?;
        self.store_config_options(&result);
        Ok(result)
    }

    /// One prompt turn, with one restart-and-retry when the agent transport died
    /// (a killed `opencode` leaves a broken pipe behind).
    pub async fn prompt(
        &self,
        text: &str,
        cwd: &str,
        timeout_s: u64,
    ) -> anyhow::Result<(String, String)> {
        match self.prompt_once(text, cwd, timeout_s).await {
            Ok(v) => Ok(v),
            Err(e) => {
                let msg = e.to_string();
                let transport = msg.contains("Broken pipe")
                    || msg.contains("closed the connection")
                    || msg.contains("agent not running")
                    || msg.contains("initialize failed")
                    || msg.contains("session/new failed");
                if !transport {
                    return Err(e);
                }
                eprintln!("agent transport failed ({msg}); restarting the agent and retrying once");
                self.reset_state().await;
                self.prompt_once(text, cwd, timeout_s)
                    .await
                    .map_err(|e2| anyhow::anyhow!("prompt failed after restart: {e2}"))
            }
        }
    }

    async fn prompt_once(
        &self,
        text: &str,
        cwd: &str,
        timeout_s: u64,
    ) -> anyhow::Result<(String, String)> {
        // Counted for the whole turn so the idle reaper never stops the
        // agent under a running prompt (including the cold start above).
        let _turn = TurnGuard::new(&self.inner.active_turns);
        let session = self.ensure_session(cwd).await?;
        if let Ok(mut c) = self.inner.chunks.lock() {
            c.clear();
        }
        let started = std::time::Instant::now();
        let result = self
            .request(
                "session/prompt",
                json!({ "sessionId": session, "prompt": [{ "type": "text", "text": text }] }),
                timeout_s,
            )
            .await;
        let reply = self
            .inner
            .chunks
            .lock()
            .map(|c| c.join(""))
            .unwrap_or_default();
        // The turn is over either way: the agent was just active, so the
        // idle clock restarts here, not at the next session establish.
        self.note_activity();
        match result {
            Ok(v) => {
                let stop = v
                    .get("stopReason")
                    .and_then(Value::as_str)
                    .unwrap_or("end_turn")
                    .to_string();
                Ok((reply, stop))
            }
            Err(e) => anyhow::bail!(
                "prompt failed after {:.1}s: {e}",
                started.elapsed().as_secs_f32()
            ),
        }
    }

    /// Take the child out and clear everything that refers to it.
    /// Shared by `shutdown_now` / `shutdown_and_wait`.
    fn take_child_for_shutdown(&self) -> Option<Child> {
        // Take the child out of the std mutex before doing anything: a
        // std::sync::MutexGuard is not Send and would make every caller's
        // future non-Send (the handler then fails to satisfy axum's Handler).
        let child = self
            .inner
            .child
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .take();
        if let Ok(mut p) = self.inner.pending.lock() {
            p.clear();
        }
        // The dead agent cannot answer anything: drop held requests and
        // the turn they belonged to.
        if let Ok(mut held) = self.inner.held_requests.lock() {
            held.clear();
        }
        if let Ok(mut turn) = self.inner.turn_context.lock() {
            *turn = None;
        }
        child
    }

    /// Kill the agent process. Deliberately synchronous: awaiting a mutable lock
    /// here could sit behind a warm-up request for up to a minute and turn a
    /// SIGTERM into a 20 s stop. start_kill only signals; the OS reaps the child.
    /// A profile-generation child leads its own process group (see
    /// `ensure_started`), so the group is killed too and no grandchild
    /// survives; the main agent shares the host's group and is only
    /// signalled itself, exactly as before.
    pub fn shutdown_now(&self) {
        if let Some(mut child) = self.take_child_for_shutdown() {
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
        let Some(mut child) = self.take_child_for_shutdown() else {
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

    async fn reset_state(&self) {
        // Lock order is `session` then `stdin` (then the child, inside
        // `shutdown_now`): `ensure_session` and `shutdown_if_idle` take
        // them in this same order, so a reset can never deadlock against
        // a turn starting or an idle stop.
        let mut session = self.inner.session.lock().await;
        self.shutdown_now();
        *self.inner.stdin.lock().await = None;
        *session = None;
    }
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

/// Hold a `session/request_permission` call for the user instead of
/// answering it now. Returns false when the call is not held — no live
/// session, no running turn, no capable client, or a malformed or
/// duplicate request — and the caller answers it `cancelled`.
fn register_pending_request(inner: &Arc<Inner>, params: Option<&Value>, id: Value) -> bool {
    let Some(params) = params else {
        return false;
    };
    let Some(session_id) = params.get("sessionId").and_then(Value::as_str) else {
        return false;
    };
    // Never block the read loop on the session lock: a locked or missing
    // session means no turn is running, so do not hold (the caller
    // answers `cancelled`).
    let live = inner
        .session
        .try_lock()
        .map(|guard| guard.as_deref() == Some(session_id))
        .unwrap_or(false);
    if !live {
        return false;
    }
    let Some(context) = inner
        .turn_context
        .lock()
        .ok()
        .and_then(|guard| guard.clone())
    else {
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
    {
        let mut held = match inner.held_requests.lock() {
            Ok(guard) => guard,
            Err(_) => return false,
        };
        if held.contains_key(&key) {
            eprintln!("acp: pending duplicate id, cancelling");
            return false;
        }
        held.insert(key.clone(), entry);
    }
    eprintln!(
        "acp: pending held kind={} request={}",
        if is_question { "question" } else { "approval" },
        key
    );
    let inner_for_expiry = Arc::clone(inner);
    tokio::spawn(async move {
        tokio::time::sleep(PENDING_TTL).await;
        expire_pending_entry(&inner_for_expiry, &key).await;
    });
    true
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
    if let Err(error) = write_message(inner, &pending_reply(&entry.id, None)).await {
        eprintln!("acp: pending expiry reply failed: {error}");
    }
}

/// Resolve every held request as `cancelled` (turn end, interrupt,
/// session reset): no turn may stay blocked on an answer that will
/// never come.
async fn cancel_all_pending_entries(inner: &Arc<Inner>) {
    let entries: Vec<PendingRequest> = inner
        .held_requests
        .lock()
        .map(|mut held| held.drain().map(|(_, entry)| entry).collect())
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

/// Bound on one cancel-path stdin write (see `Acp::cancel`).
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
    let mut guard = inner.stdin.lock().await;
    let stdin = guard
        .as_mut()
        .ok_or_else(|| anyhow::anyhow!("agent not running"))?;
    let mut line = serde_json::to_vec(msg)?;
    line.push(b'\n');
    stdin.write_all(&line).await?;
    stdin.flush().await?;
    Ok(())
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
        let (chunk_tx, mut chunk_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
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
        let (first_tx, mut first_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
        let first_guard = acp.install_chunk_sink(first_tx);
        let first_generation = installed_sink_generation(&acp).expect("first sink installed");

        // The next turn installs over the first sink: replacing it drops
        // the first sender, so the first forwarder's channel closes.
        let (second_tx, mut second_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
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
        let (chunk_tx, mut chunk_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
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
        let (legacy_tx, mut legacy_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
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
        let (chunk_tx, mut chunk_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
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
        use std::os::unix::fs::PermissionsExt;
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
        let script = dir.join("wedged-agent");
        std::fs::write(&script, "#!/bin/sh\nexec sleep 30\n").expect("write fake");
        std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755))
            .expect("chmod fake");
        let acp = Acp::new_with_config(script.to_string_lossy().into_owned(), false, None);
        acp.ensure_started().await.expect("spawn wedged agent");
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

        // Unknown ids stay `Unknown`, distinct from a write failure.
        assert_eq!(
            acp.respond_to_approval(&json!("nope"), "accept").await,
            Err(RespondError::Unknown)
        );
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
