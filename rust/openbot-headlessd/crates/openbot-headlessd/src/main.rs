// The compatibility `json!` in rpc.rs nests the whole capabilities array
// (100+ entries); the default macro recursion limit (128) is too small.
#![recursion_limit = "256"]

//! openbot-headlessd — the OpenBot headless host in Rust.
//!
//! Same contract as `bun run packages/server-headless/src/main.ts`:
//!   * a unix control socket serving `/v1/status` as `key=value`, one line each
//!   * the agent is spawned over ACP and stays the TypeScript process it is
//!   * `status` answers without the chroot, without the agent and without a DB
//!
//! Remote publish, the Signal/WebRTC peer and the app RPC surface live in
//! `remote.rs`, `signal.rs` and `rpc.rs`: with `OPENBOT_HEADLESS_PUBLISH=1`
//! the phone app pairs, chats and streams over the same protocol the Bun host
//! serves. The panel, `openbotctl`, the watchdog and the module only need the
//! control socket, so they work unchanged.

mod remote;
mod supervise;

use std::os::unix::fs::PermissionsExt;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, Instant};

use axum::extract::{Query, State};
use axum::http::StatusCode;
use axum::response::sse::{Event, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use axum::{Json, Router};
use serde::Deserialize;
use serde_json::{json, Value};
use tokio::sync::Mutex as AsyncMutex;

use openbot_core::acp::Acp;
use openbot_core::{files, monitor, user_data_dir, Ctx};
use openbot_features_b::{host_lifecycle, host_update};

const USAGE: &str = "\
openbot-headlessd — the OpenBot headless host

Usage:
  openbot-headlessd            run the host (normally started by openbot-headless)
  openbot-headlessd --version  print the version and exit
  openbot-headlessd --help     print this help and exit

Environment:
  OPENBOT_HEADLESS_CONTROL_DIR  socket + pidfile dir   (/run/openbot-headless)
  OPENBOT_HEADLESS_WORKDIR      cwd for the agent, must exist (/opt/openbot)
  OPENBOT_HEADLESS_ACP_BIN      agent binary            (opencode)
  OPENBOT_HEADLESS_LOG          log file for /v1/logs   (unset)
  OPENBOT_HEADLESS_VERSION      version reported        (0.0.5-headless)
  OPENBOT_HEADLESS_WARMUP       0 = no agent at boot   (unset = warm)
  OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S
                                seconds of agent idle before it is stopped
                                (unset/0 = never stops on its own)

Routes: /v1/status /v1/health /v1/metrics /v1/models /v1/model /v1/chat /v1/cancel /v1/logs";

struct App {
    acp: Arc<Acp>,
    started: Instant,
    version: String,
    workdir: PathBuf,
    log_path: Option<PathBuf>,
    turn: Arc<AsyncMutex<()>>,
    publish: Arc<std::sync::Mutex<remote::PublishState>>,
}

fn env_or(key: &str, default: &str) -> String {
    std::env::var(key).unwrap_or_else(|_| default.to_string())
}

/// Alive AND still a headless host. `/proc/<pid>` existing is not enough: PIDs are
/// reused, and a pidfile left behind by SIGKILL/LMK must not block the next start.
fn looks_like_host(pid: u32) -> bool {
    let dir = format!("/proc/{pid}");
    if !std::path::Path::new(&dir).exists() {
        return false;
    }
    let comm = std::fs::read_to_string(format!("{dir}/comm")).unwrap_or_default();
    if comm.trim().starts_with("openbot-headles") {
        return true;
    }
    let cmdline = std::fs::read(format!("{dir}/cmdline")).unwrap_or_default();
    let cmdline = String::from_utf8_lossy(&cmdline);
    cmdline.contains("openbot-headlessd") || cmdline.contains("server-headless/src/main.ts")
}

fn status_text(app: &App) -> String {
    let (total, available) = monitor::meminfo();
    let models = app.acp.models();
    let count = models
        .pointer("/availableModels")
        .and_then(Value::as_array)
        .map(|a| a.len())
        .unwrap_or(0);
    let current = models
        .get("currentModelId")
        .and_then(Value::as_str)
        .unwrap_or("");
    let publish = app.publish.lock().map(|g| g.clone()).unwrap_or_default();
    let ready = app.acp.session_ready();
    let agent_state = app.acp.agent_state();

    let lines = [
        format!("version={}", app.version),
        "host_impl=rust".to_string(),
        format!("account={}", publish.account),
        "server=online".to_string(),
        format!("server_name={}", monitor::hostname()),
        format!("server_message={}", publish.message),
        format!("memory_level={}", monitor::memory_level(total, available)),
        format!("memory_limit={total}"),
        format!("memory_available={available}"),
        format!("turn_limit={}", monitor::turn_limit(total)),
        format!("agent={}", app.acp.command),
        format!("agent_state={agent_state}"),
        format!("config_loaded={}", u8::from(ready)),
        format!("models={count}"),
        format!("model={current}"),
        format!("uptime_s={}", app.started.elapsed().as_secs()),
    ];
    let mut out = lines.join("\n") + "\n";
    // Remote link telemetry, only while the publish path is running: an
    // absent field is honest ("no remote subsystem"), a made-up `closed`
    // would make the panel claim the host dropped.
    if let Some(signal) = publish.signal {
        out.push_str(&format!("remote_signal={}\n", signal.as_str()));
        out.push_str(&format!("remote_peers={}\n", publish.peers));
        if let Some(at) = publish.last_ready_at {
            out.push_str(&format!(
                "remote_last_ready_age_s={}\n",
                at.elapsed().as_secs()
            ));
        }
    }
    out
}

async fn v1_status(State(app): State<Arc<App>>) -> impl IntoResponse {
    (
        StatusCode::OK,
        [("content-type", "text/plain; charset=utf-8")],
        status_text(&app),
    )
}

async fn v1_health(State(app): State<Arc<App>>) -> Json<Value> {
    Json(json!({"ok": true, "version": app.version, "uptime_s": app.started.elapsed().as_secs()}))
}

async fn v1_metrics(State(app): State<Arc<App>>) -> Json<Value> {
    let (total, available) = monitor::meminfo();
    Json(json!({
        "pid": std::process::id(),
        "host_impl": "rust",
        "rss_mb": monitor::self_rss_kb() / 1024,
        "threads": monitor::self_threads(),
        "uptime_s": app.started.elapsed().as_secs(),
        "ram_total_mb": total / 1024 / 1024,
        "ram_available_mb": available / 1024 / 1024,
        "load1": monitor::load1(),
        "cores": std::thread::available_parallelism().map(|n| n.get()).unwrap_or(1),
        "version": app.version,
        "agent": app.acp.command,
        "config_loaded": app.acp.session_ready(),
    }))
}

async fn v1_models(State(app): State<Arc<App>>) -> Json<Value> {
    Json(app.acp.models())
}

/// How long a local HTTP caller may wait for the turn mutex. A turn can
/// legitimately run for minutes; queueing behind it without a bound
/// parked the caller (and its connection) for just as long with no
/// signal. Past this, the honest answer is 503 "busy, retry".
const TURN_LOCK_TIMEOUT: Duration = Duration::from_secs(30);
/// Outer bound for `POST /v1/model`: cold-starting the agent plus the
/// 60 s `session/set_config_option` request inside `set_model`.
const MODEL_TIMEOUT: Duration = Duration::from_secs(180);
/// Outer bound for `POST /v1/cancel` (the cancel write itself is
/// already bounded at 2 s inside the ACP client; this covers lock waits).
const CANCEL_TIMEOUT: Duration = Duration::from_secs(10);

/// Turn timeout for `POST /v1/chat`: default 180 s, ceiling 600 s (the
/// turn holds the mutex, so an unbounded client timeout would block
/// every other chat and the model endpoint), floor 1 s so `0` is a
/// short turn instead of an instant, confusing failure.
fn chat_timeout_s(requested: Option<u64>) -> u64 {
    requested.unwrap_or(180).clamp(1, 600)
}

/// Line count for `GET /v1/logs`: default 60, ceiling 2000.
fn logs_line_count(requested: Option<usize>) -> usize {
    requested.unwrap_or(60).min(2000)
}

fn turn_busy_response() -> Response {
    (
        StatusCode::SERVICE_UNAVAILABLE,
        Json(json!({"error": "another turn is running; retry shortly"})),
    )
        .into_response()
}

/// Local control for the running turn: `session/cancel` to the agent. The app
/// reaches the same behaviour through `POST /v1/agents/<id>/interrupt`.
async fn v1_cancel(State(app): State<Arc<App>>) -> Json<Value> {
    let cancelled = match tokio::time::timeout(CANCEL_TIMEOUT, app.acp.cancel()).await {
        Ok(cancelled) => cancelled,
        Err(_) => {
            eprintln!("openbot-headlessd: /v1/cancel timed out after {CANCEL_TIMEOUT:?}");
            false
        }
    };
    Json(json!({"cancelled": cancelled}))
}

#[derive(Deserialize)]
struct ChatIn {
    text: String,
    #[serde(default)]
    timeout_s: Option<u64>,
    #[serde(default)]
    stream: bool,
}

async fn v1_chat(State(app): State<Arc<App>>, Json(body): Json<ChatIn>) -> Response {
    let text = body.text.trim().to_string();
    if text.is_empty() {
        return (
            StatusCode::BAD_REQUEST,
            Json(json!({"error": "text is required"})),
        )
            .into_response();
    }
    let timeout = chat_timeout_s(body.timeout_s);
    if body.stream {
        return v1_chat_stream(app, text, timeout).await;
    }
    let Ok(_turn) = tokio::time::timeout(TURN_LOCK_TIMEOUT, app.turn.lock()).await else {
        return turn_busy_response();
    };
    let started = Instant::now();
    let cwd = app.workdir.to_string_lossy().to_string();
    match app.acp.prompt(&text, &cwd, timeout).await {
        Ok((reply, stop)) => Json(json!({
            "reply": reply,
            "stop_reason": stop,
            "ms": started.elapsed().as_millis() as u64,
        }))
        .into_response(),
        Err(e) => (
            StatusCode::BAD_GATEWAY,
            Json(json!({"error": e.to_string(), "ms": started.elapsed().as_millis() as u64})),
        )
            .into_response(),
    }
}

/// SSE payload for one assistant text chunk of a streaming `/v1/chat` turn.
fn chat_delta_payload(text: &str) -> Value {
    json!({"type": "delta", "text": text})
}

/// SSE payload closing a streaming `/v1/chat` turn. The reply text already
/// arrived as `delta` events; this carries only the stop reason and timing.
fn chat_done_payload(stop_reason: &str, ms: u64) -> Value {
    json!({"type": "done", "stop_reason": stop_reason, "ms": ms})
}

/// SSE payload for a failed streaming `/v1/chat` turn.
fn chat_error_payload(error: &str, ms: u64) -> Value {
    json!({"type": "error", "error": error, "ms": ms})
}

/// Streaming `/v1/chat` (`"stream": true`): assistant text arrives as SSE
/// `delta` events while the turn runs, then a `done` event (`stop_reason`,
/// `ms`) or an `error` event. The turn mutex is held by the streaming task
/// until the turn truly ends, so a disconnect cannot free the turn while the
/// agent is still answering — the next turn would share one session.
/// `POST /v1/cancel` stops a streaming turn the same way it stops a normal
/// one; a dropped SSE connection cancels it too.
async fn v1_chat_stream(app: Arc<App>, text: String, timeout: u64) -> Response {
    // Owned guard: it moves into the streaming task and is released when the
    // turn ends (a borrowed guard cannot outlive this handler). The wait
    // for it is bounded like the non-streaming path: 503 before any SSE
    // byte is sent, so the client sees a plain HTTP error.
    let Ok(turn_guard) =
        tokio::time::timeout(TURN_LOCK_TIMEOUT, Arc::clone(&app.turn).lock_owned()).await
    else {
        return turn_busy_response();
    };
    let acp = Arc::clone(&app.acp);
    let cwd = app.workdir.to_string_lossy().to_string();

    let (chunk_tx, chunk_rx) =
        tokio::sync::mpsc::channel::<String>(openbot_core::acp::CHUNK_SINK_CAPACITY);
    acp.set_chunk_sink(Some(chunk_tx));
    let (event_tx, event_rx) = tokio::sync::mpsc::unbounded_channel::<Event>();

    let acp_task = Arc::clone(&acp);
    supervise::spawn_logged("v1-chat-stream", async move {
        let started = Instant::now();
        // Forward assistant chunks to the SSE consumer as they arrive. A
        // failed send means the consumer left: stop the turn, but keep the
        // mutex until it actually ends (below).
        let forward_acp = Arc::clone(&acp_task);
        let forward_tx = event_tx.clone();
        let forward = tokio::spawn(async move {
            let mut chunk_rx = chunk_rx;
            while let Some(text) = chunk_rx.recv().await {
                if forward_tx
                    .send(Event::default().data(chat_delta_payload(&text).to_string()))
                    .is_err()
                {
                    let _ = forward_acp.cancel().await;
                    break;
                }
            }
        });
        let result = acp_task.prompt(&text, &cwd, timeout).await;
        // No more chunks will arrive once the sink is cleared; the forwarder
        // drains what is buffered and then ends.
        acp_task.set_chunk_sink(None);
        if let Err(error) = forward.await {
            if !error.is_cancelled() {
                eprintln!("openbot-headlessd: chat chunk forwarder panicked: {error}");
            }
        }
        let ms = started.elapsed().as_millis() as u64;
        let event = match result {
            Ok((_reply, stop)) => Event::default().data(chat_done_payload(&stop, ms).to_string()),
            Err(e) => Event::default().data(chat_error_payload(&e.to_string(), ms).to_string()),
        };
        let _ = event_tx.send(event);
        drop(turn_guard);
    });

    let stream = futures_util::stream::unfold(event_rx, |mut rx| async move {
        rx.recv()
            .await
            .map(|event| (Ok::<Event, axum::Error>(event), rx))
    });
    Sse::new(stream).into_response()
}

#[derive(Deserialize)]
struct ModelIn {
    value: String,
}

async fn v1_model(State(app): State<Arc<App>>, Json(body): Json<ModelIn>) -> Response {
    let Ok(_turn) = tokio::time::timeout(TURN_LOCK_TIMEOUT, app.turn.lock()).await else {
        return turn_busy_response();
    };
    let cwd = app.workdir.to_string_lossy().to_string();
    match tokio::time::timeout(MODEL_TIMEOUT, app.acp.set_model(&body.value, &cwd)).await {
        Ok(Ok(v)) => Json(json!({"ok": true, "model": body.value, "result": v})).into_response(),
        Ok(Err(e)) => (
            StatusCode::BAD_GATEWAY,
            Json(json!({"ok": false, "error": e.to_string()})),
        )
            .into_response(),
        Err(_) => (
            StatusCode::GATEWAY_TIMEOUT,
            Json(json!({"ok": false, "error": "model change timed out"})),
        )
            .into_response(),
    }
}

#[derive(Deserialize)]
struct LogsIn {
    #[serde(default)]
    n: Option<usize>,
}

/// The last `max_bytes` of the log, lossily decoded. `/v1/logs` used to read the whole
/// file: on a phone that is a 100 MB allocation to print 60 lines.
fn read_tail(path: &std::path::Path, max_bytes: u64) -> std::io::Result<String> {
    use std::io::{Read, Seek, SeekFrom};
    let mut file = std::fs::File::open(path)?;
    let length = file.metadata()?.len();
    let truncated = length > max_bytes;
    if truncated {
        file.seek(SeekFrom::Start(length - max_bytes))?;
    }
    let mut buffer = Vec::with_capacity(max_bytes.min(length).min(4 * 1024 * 1024) as usize);
    file.read_to_end(&mut buffer)?;
    let text = String::from_utf8_lossy(&buffer).into_owned();
    // A seek can land mid-line: drop the partial first line so the tail is clean.
    Ok(match (truncated, text.find('\n')) {
        (true, Some(index)) => text[index + 1..].to_string(),
        _ => text,
    })
}

async fn v1_logs(State(app): State<Arc<App>>, Query(q): Query<LogsIn>) -> Response {
    let Some(path) = app.log_path.clone() else {
        return (StatusCode::NOT_FOUND, "no log configured").into_response();
    };
    let n = logs_line_count(q.n);
    match read_tail(&path, 256 * 1024) {
        Ok(text) => {
            let tail: Vec<&str> = text
                .lines()
                .rev()
                .take(n)
                .collect::<Vec<_>>()
                .into_iter()
                .rev()
                .collect();
            (
                StatusCode::OK,
                [("content-type", "text/plain; charset=utf-8")],
                tail.join("\n") + "\n",
            )
                .into_response()
        }
        Err(e) => (StatusCode::INTERNAL_SERVER_ERROR, e.to_string()).into_response(),
    }
}

fn main() {
    // Arguments are handled before anything binds: `--version` used to start a
    // daemon and steal the default control socket from a live Bun host.
    let args: Vec<String> = std::env::args().skip(1).collect();
    for arg in &args {
        match arg.as_str() {
            "--version" | "-V" => {
                println!("openbot-headlessd {}", env!("CARGO_PKG_VERSION"));
                return;
            }
            "--help" | "-h" => {
                println!("{USAGE}");
                return;
            }
            other if !other.is_empty() => {
                eprintln!("openbot-headlessd: unknown argument: {other}\n\n{USAGE}");
                std::process::exit(2);
            }
            _ => {}
        }
    }

    let rt = match tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(e) => {
            eprintln!("openbot-headlessd: could not start the async runtime: {e}");
            std::process::exit(1);
        }
    };
    let result = rt.block_on(run());
    // `run` already drained/aborted its own tasks with bounds; this is
    // the last guarantee that a wedged detached task cannot keep the
    // process alive past a stop. Exit explicitly either way.
    rt.shutdown_timeout(Duration::from_secs(2));
    if let Err(e) = result {
        eprintln!("openbot-headlessd: {e:#}");
        std::process::exit(1);
    }
}

/// Set the process umask, returning the previous one. No libc dependency in
/// this crate, so the one syscall is declared directly (same pattern as
/// acp.rs `kill_process_group`). umask is process-wide: callers must restore
/// the previous value promptly and only around a bind they own.
fn set_umask(mask: u32) -> u32 {
    extern "C" {
        fn umask(mask: u32) -> u32;
    }
    // SAFETY: plain umask(2); mode_t is u32 on Linux/Android.
    unsafe { umask(mask) }
}

/// Create the control directory owner-only (0700), tightening a pre-existing
/// one. The /v1 routes behind the socket have no auth of their own, so the
/// directory is part of the access control: a chmod failure aborts startup
/// instead of serving on a world-traversable directory (CR-020).
fn ensure_control_dir(dir: &std::path::Path) -> anyhow::Result<()> {
    use std::os::unix::fs::DirBuilderExt;
    std::fs::DirBuilder::new()
        .recursive(true)
        .mode(0o700)
        .create(dir)?;
    let mode = std::fs::metadata(dir)?.permissions().mode() & 0o777;
    if mode != 0o700 {
        std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o700)).map_err(|e| {
            anyhow::anyhow!(
                "control dir {} is mode {mode:04o} and chmod 0700 failed: {e}",
                dir.display()
            )
        })?;
    }
    Ok(())
}

async fn run() -> anyhow::Result<()> {
    let control_dir = PathBuf::from(env_or(
        "OPENBOT_HEADLESS_CONTROL_DIR",
        "/run/openbot-headless",
    ));
    let workdir = PathBuf::from(env_or("OPENBOT_HEADLESS_WORKDIR", "/opt/openbot"));
    let version = env_or("OPENBOT_HEADLESS_VERSION", "0.0.5-headless");
    let acp_bin = env_or("OPENBOT_HEADLESS_ACP_BIN", "opencode");
    let log_path = std::env::var("OPENBOT_HEADLESS_LOG")
        .ok()
        .map(PathBuf::from);
    let socket = control_dir.join("control.sock");
    let pidfile = control_dir.join("openbot.pid");

    ensure_control_dir(&control_dir)?;

    // Refuse to take a socket from a live host: the pidfile first, then a real
    // connect. A stale socket (nobody listening) is removed and replaced. The pid is
    // only trusted while it still looks like a headless host — after SIGKILL/LMK the
    // kernel reuses PIDs, and `exists(/proc/<pid>)` alone used to block every restart.
    if let Ok(text) = std::fs::read_to_string(&pidfile) {
        if let Ok(pid) = text.trim().parse::<u32>() {
            if pid != std::process::id() && looks_like_host(pid) {
                anyhow::bail!(
                    "another host is running (pid {pid}, {}); stop it first",
                    pidfile.display()
                );
            }
        }
    }
    if socket.exists() {
        // Bounded: a listener with a full backlog must not park startup
        // forever. A timeout is treated as "someone is there" (refuse),
        // never as stale, so a live-but-wedged host keeps its socket.
        let probe = tokio::time::timeout(
            Duration::from_secs(2),
            tokio::net::UnixStream::connect(&socket),
        )
        .await;
        match probe {
            Ok(Ok(_)) => anyhow::bail!(
                "another host is already listening on {}; refusing to replace it",
                socket.display()
            ),
            Err(_) => anyhow::bail!(
                "control socket {} did not answer within 2s; refusing to replace it",
                socket.display()
            ),
            Ok(Err(_)) => {
                let _ = std::fs::remove_file(&socket);
            }
        }
    }
    if !workdir.is_dir() {
        eprintln!(
            "openbot-headlessd: warning: OPENBOT_HEADLESS_WORKDIR {} is not a directory; the agent session will fail",
            workdir.display()
        );
    }

    let publish_enabled = env_or("OPENBOT_HEADLESS_PUBLISH", "0") == "1";
    let publish_state = Arc::new(std::sync::Mutex::new(remote::PublishState::default()));
    if publish_enabled {
        // The publish path is starting; `remote_signal` says so from the
        // first status read instead of being absent until the first event.
        if let Ok(mut st) = publish_state.lock() {
            st.signal = Some(remote::RemoteSignal::Connecting);
        }
    }

    let app = Arc::new(App {
        acp: Arc::new(Acp::new(acp_bin.clone())),
        started: Instant::now(),
        version,
        workdir,
        log_path,
        turn: Arc::new(AsyncMutex::new(())),
        publish: Arc::clone(&publish_state),
    });

    let router = Router::new()
        .route("/v1/status", get(v1_status))
        .route("/v1/health", get(v1_health))
        .route("/v1/metrics", get(v1_metrics))
        .route("/v1/models", get(v1_models))
        .route("/v1/logs", get(v1_logs))
        .route("/v1/chat", post(v1_chat))
        .route("/v1/cancel", post(v1_cancel))
        .route("/v1/model", post(v1_model))
        .with_state(Arc::clone(&app));

    // Bind under umask 0o077 so the socket is never observable wider than
    // 0600, not even between bind and chmod (CR-020). The chmod stays as a
    // belt-and-braces check, but its failure now aborts startup: serving
    // unauthenticated /v1 routes on a loose socket is worse than not
    // serving. umask is process-wide, so restore it before anything else
    // creates files; the window covers only this bind.
    let previous_umask = set_umask(0o077);
    let bound = tokio::net::UnixListener::bind(&socket);
    set_umask(previous_umask);
    let listener = bound?;
    std::fs::set_permissions(&socket, std::fs::Permissions::from_mode(0o600)).map_err(|e| {
        anyhow::anyhow!(
            "chmod 0600 on control socket {} failed: {e}",
            socket.display()
        )
    })?;
    // The controller's stop/watchdog read this file; without it `openbot-headless
    // stop` cannot find this process and acts on the other host instead.
    let pid = std::process::id();
    std::fs::write(&pidfile, format!("{pid}\n"))?;
    let _ = std::fs::set_permissions(&pidfile, std::fs::Permissions::from_mode(0o644));

    eprintln!(
        "openbot-headlessd {} listening on {} (agent: {acp_bin} acp, pid {pid})",
        app.version,
        socket.display()
    );

    // Every background task is supervised (panic/early-exit is logged
    // and restarted with backoff) and owned by this guard, so shutdown
    // aborts them all instead of leaving detached tasks behind.
    let mut background = supervise::TaskGuard::new();
    if publish_enabled {
        let publish = Arc::clone(&app.publish);
        let acp = Arc::clone(&app.acp);
        let workdir = app.workdir.clone();
        let turn = Arc::clone(&app.turn);
        // Not restart-on-exit: `remote::run` returns on purpose when
        // Signal is held off; resurrecting it would loop registrations.
        let policy = supervise::Policy {
            restart_on_exit: false,
            max_restarts: None,
        };
        background.push(supervise::spawn_supervised(
            "remote-publish",
            policy,
            move || {
                remote::run(
                    Arc::clone(&publish),
                    Arc::clone(&acp),
                    workdir.clone(),
                    Arc::clone(&turn),
                )
            },
        ));
        eprintln!("openbot-headlessd: remote publish enabled");
    } else {
        // Without the publish path there is no remote Ctx; the scheduler still
        // runs so routines fire on a host used only through the local socket.
        let ctx = Arc::new(Ctx {
            acp: Arc::clone(&app.acp),
            workdir: app.workdir.clone(),
            user_data: user_data_dir(),
            turn: Arc::clone(&app.turn),
            events: None,
            files: Arc::new(files::Store::new(&user_data_dir())),
        });
        background.push(supervise::spawn_supervised(
            "scheduler",
            supervise::Policy::LOOP,
            move || openbot_rpc::rpc::scheduler_loop(Arc::clone(&ctx)),
        ));
    }

    // Warm the agent in the background: the socket answers first, exactly like
    // the Bun host. Retried so a slow provider does not leave the panel with
    // "no models" until somebody chats. OPENBOT_HEADLESS_WARMUP=0 keeps the tree at
    // ~1 MB until the first turn (the agent is the expensive part): the first
    // turn cold-starts it through `ensure_session`, so it takes the agent
    // spawn + `session/new` longer, and `/v1/status` reports `agent_state=idle`
    // (not `starting`) until then.
    if app.acp.warmup_enabled() {
        let acp = Arc::clone(&app.acp);
        let cwd = app.workdir.to_string_lossy().to_string();
        background.push(supervise::spawn_supervised(
            "agent-warmup",
            supervise::Policy::FINITE,
            move || {
                let acp = Arc::clone(&acp);
                let cwd = cwd.clone();
                async move {
                    for attempt in 1..=3u32 {
                        match acp.ensure_session(&cwd).await {
                            Ok(id) => {
                                eprintln!("agent session ready: {id} (attempt {attempt})");
                                return;
                            }
                            Err(e) => {
                                eprintln!("agent not ready (attempt {attempt}): {e:#}");
                                acp.set_error(Some(e.to_string()));
                                tokio::time::sleep(Duration::from_secs(5 * u64::from(attempt)))
                                    .await;
                            }
                        }
                    }
                }
            },
        ));
    }

    // Idle shutdown (opt-in only): when OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S
    // is set, a reaper stops the agent after that many seconds without a
    // turn, so the tree falls back to ~1 MB. Unset (the default) never stops
    // it on its own. The reaper never fires mid-turn and the next turn,
    // scheduled routine or queued delivery cold-starts the agent again
    // through `ensure_session`, so nothing else has to know about it.
    if let Some(timeout) = app.acp.idle_timeout() {
        let acp = Arc::clone(&app.acp);
        // Check twice per timeout, at least every 5 s, at most every 60 s.
        let interval = Duration::from_secs(timeout.as_secs() / 2)
            .clamp(Duration::from_secs(5), Duration::from_secs(60));
        background.push(supervise::spawn_supervised(
            "agent-idle-reaper",
            supervise::Policy::LOOP,
            move || {
                let acp = Arc::clone(&acp);
                async move {
                    loop {
                        tokio::time::sleep(interval).await;
                        let _ = acp.shutdown_if_idle().await;
                    }
                }
            },
        ));
        eprintln!("openbot-headlessd: agent idle timeout {timeout:?}");
    }

    // Poll GitHub releases for a newer Rust host in the background: the
    // update status route serves the cached outcome, never the network.
    // OPENBOT_HEADLESS_UPDATE_CHECK=0 disables the poll.
    if host_update::check_enabled() {
        background.push(supervise::spawn_supervised(
            "update-check",
            supervise::Policy::LOOP,
            host_update::refresh_loop,
        ));
    }

    // Signal streams are registered before serving so a SIGTERM during
    // startup is handled by the same path. Registration failure is not
    // fatal: without a handler the default action still terminates the
    // process, which beats panicking (`expect`) on a stop path.
    let mut signals = SignalStreams::register();

    // Graceful HTTP drain with a hard ceiling: closing the listener is
    // immediate, in-flight requests get SERVE_DRAIN_TIMEOUT to finish,
    // then the serve task is aborted. A streaming chat therefore cannot
    // keep the daemon alive past a stop (previously the serve future
    // was simply dropped and connections/tasks were left to chance).
    let (shutdown_tx, mut shutdown_rx) = tokio::sync::watch::channel(false);
    let mut serve = supervise::AbortOnDrop(tokio::spawn(async move {
        axum::serve(listener, router)
            .with_graceful_shutdown(async move {
                let _ = shutdown_rx.wait_for(|stopping| *stopping).await;
            })
            .await
    }));

    enum Trigger {
        Served(std::io::Result<()>),
        Signal,
        Restart,
    }
    let trigger = tokio::select! {
        served = &mut serve.0 => Trigger::Served(match served {
            Ok(result) => result,
            Err(error) => Err(std::io::Error::other(format!("serve task failed: {error}"))),
        }),
        _ = signals.recv() => Trigger::Signal,
        _ = host_lifecycle::wait_for_restart() => Trigger::Restart,
    };
    let needs_drain = !matches!(&trigger, Trigger::Served(_));
    let result = match trigger {
        Trigger::Served(result) => result.map_err(anyhow::Error::from),
        Trigger::Signal => {
            eprintln!("openbot-headlessd: signal received, stopping");
            Ok(())
        }
        Trigger::Restart => {
            eprintln!("openbot-headlessd: restart requested, stopping");
            // Let the `200 {}` flush to the client before tearing the
            // socket down; the watchdog resurrects the host.
            tokio::time::sleep(Duration::from_millis(500)).await;
            Ok(())
        }
    };

    // A second SIGTERM/SIGINT during shutdown means "now": exit
    // immediately instead of finishing the drain/kill sequence.
    tokio::spawn(async move {
        signals.recv().await;
        eprintln!("openbot-headlessd: second signal received, exiting now");
        std::process::exit(1);
    });
    // The Served branch already consumed the JoinHandle's result.
    if needs_drain {
        let _ = shutdown_tx.send(true);
        if tokio::time::timeout(SERVE_DRAIN_TIMEOUT, &mut serve.0)
            .await
            .is_err()
        {
            eprintln!(
                "openbot-headlessd: HTTP drain exceeded {SERVE_DRAIN_TIMEOUT:?}; aborting serve task"
            );
            serve.0.abort();
        }
    }
    drop(serve);

    // Stop background work first so nothing spawns new children while
    // the process tree is being torn down.
    background.abort_all();

    // Kill the whole descendant tree, not just the agent: the main
    // agent shares this process's group (only profile generations lead
    // their own), so a group kill would hit the daemon itself.
    // Descendants are found by walking /proc ppids from our own pid —
    // the same scope rule as background-processes — SIGTERMed deepest
    // first, given a grace period, then SIGKILLed if still alive.
    let descendants = signal_descendants(SIGTERM);
    app.acp.shutdown_now();
    let survivors = wait_descendants_gone(&descendants, DESCENDANT_TERM_GRACE).await;
    if !survivors.is_empty() {
        eprintln!(
            "openbot-headlessd: {} descendant(s) ignored SIGTERM; sending SIGKILL",
            survivors.len()
        );
        // Re-verify against a fresh scan before SIGKILL so a recycled
        // pid that is no longer our descendant is never signalled.
        let still_ours: Vec<u32> = current_descendants()
            .into_iter()
            .filter(|pid| survivors.contains(pid))
            .collect();
        for pid in &still_ours {
            signal_pid(*pid, SIGKILL);
        }
        let _ = wait_descendants_gone(&still_ours, DESCENDANT_KILL_GRACE).await;
    }

    let _ = std::fs::remove_file(&socket);
    // Only remove the pidfile if it still names us: a successor host
    // may already have written its own during a fast restart.
    if std::fs::read_to_string(&pidfile).is_ok_and(|text| text.trim() == pid.to_string()) {
        let _ = std::fs::remove_file(&pidfile);
    }
    result
}

/// Ceiling for draining in-flight HTTP requests on shutdown.
const SERVE_DRAIN_TIMEOUT: Duration = Duration::from_secs(5);
/// Grace for descendants to exit after SIGTERM before SIGKILL.
const DESCENDANT_TERM_GRACE: Duration = Duration::from_secs(2);
/// Grace for descendants to be reaped after SIGKILL (shutdown proceeds
/// regardless; the kernel finishes the job).
const DESCENDANT_KILL_GRACE: Duration = Duration::from_secs(1);
const SIGTERM: i32 = 15;
const SIGKILL: i32 = 9;

/// SIGTERM/SIGINT streams; either may be missing if registration
/// failed, in which case that signal keeps its default action.
struct SignalStreams {
    term: Option<tokio::signal::unix::Signal>,
    int: Option<tokio::signal::unix::Signal>,
}

impl SignalStreams {
    fn register() -> Self {
        use tokio::signal::unix::{signal, SignalKind};
        let term = match signal(SignalKind::terminate()) {
            Ok(stream) => Some(stream),
            Err(e) => {
                eprintln!("openbot-headlessd: could not register SIGTERM handler: {e}");
                None
            }
        };
        let int = match signal(SignalKind::interrupt()) {
            Ok(stream) => Some(stream),
            Err(e) => {
                eprintln!("openbot-headlessd: could not register SIGINT handler: {e}");
                None
            }
        };
        Self { term, int }
    }

    async fn recv(&mut self) {
        async fn recv_or_pending(stream: Option<&mut tokio::signal::unix::Signal>) {
            match stream {
                Some(stream) => {
                    stream.recv().await;
                }
                None => std::future::pending::<()>().await,
            }
        }
        tokio::select! {
            _ = recv_or_pending(self.term.as_mut()) => {}
            _ = recv_or_pending(self.int.as_mut()) => {}
        }
    }
}

/// Parse one `/proc/<pid>/stat` line into `(pid, ppid, state)`. The
/// comm field may contain spaces and parentheses, so fields are split
/// after the last `)`.
fn parse_proc_stat(raw: &str) -> Option<(u32, u32, char)> {
    let pid: u32 = raw.split_whitespace().next()?.parse().ok()?;
    let close = raw.rfind(')')?;
    let mut fields = raw.get(close + 2..)?.split_whitespace();
    let state = fields.next()?.chars().next()?;
    let ppid: u32 = fields.next()?.parse().ok()?;
    Some((pid, ppid, state))
}

/// All descendants of `root` from `(pid, ppid)` pairs, deepest first
/// (so children are signalled before the parents that might respawn
/// or reap them). `root` itself is never included.
fn descendants_of(root: u32, pairs: &[(u32, u32)]) -> Vec<u32> {
    let mut found: Vec<(u32, u32)> = Vec::new(); // (pid, depth)
    let mut frontier = vec![root];
    let mut depth = 0u32;
    while !frontier.is_empty() {
        depth += 1;
        let mut next = Vec::new();
        for (pid, ppid) in pairs {
            if frontier.contains(ppid) && *pid != root && !found.iter().any(|(p, _)| p == pid) {
                found.push((*pid, depth));
                next.push(*pid);
            }
        }
        frontier = next;
    }
    found.sort_by_key(|(_, depth)| std::cmp::Reverse(*depth));
    found.into_iter().map(|(pid, _)| pid).collect()
}

/// Live (non-zombie) descendants of this process, deepest first.
/// Empty when `/proc` is unreadable: shutdown then falls back to
/// killing just the agent, exactly as before.
fn current_descendants() -> Vec<u32> {
    let Ok(entries) = std::fs::read_dir("/proc") else {
        return Vec::new();
    };
    let mut pairs = Vec::new();
    for entry in entries.flatten() {
        let name = entry.file_name();
        let Some(name) = name.to_str() else { continue };
        if name.bytes().all(|b| b.is_ascii_digit()) {
            if let Ok(raw) = std::fs::read_to_string(entry.path().join("stat")) {
                if let Some((pid, ppid, state)) = parse_proc_stat(&raw) {
                    if state != 'Z' {
                        pairs.push((pid, ppid));
                    }
                }
            }
        }
    }
    descendants_of(std::process::id(), &pairs)
}

fn signal_pid(pid: u32, signal: i32) {
    if pid <= 1 || pid == std::process::id() {
        return;
    }
    extern "C" {
        fn kill(pid: i32, sig: i32) -> i32;
    }
    // SAFETY: plain kill(2) on a pid verified to be our descendant;
    // a process that already exited just answers ESRCH.
    unsafe {
        kill(pid as i32, signal);
    }
}

/// Signal every current descendant and return the signalled pids.
fn signal_descendants(signal: i32) -> Vec<u32> {
    let descendants = current_descendants();
    if !descendants.is_empty() {
        eprintln!(
            "openbot-headlessd: sending signal {signal} to {} descendant process(es)",
            descendants.len()
        );
    }
    for pid in &descendants {
        signal_pid(*pid, signal);
    }
    descendants
}

/// Poll until every pid in `pids` is gone (or a zombie awaiting reap
/// by init) or `grace` elapses; returns the survivors.
async fn wait_descendants_gone(pids: &[u32], grace: Duration) -> Vec<u32> {
    let deadline = Instant::now() + grace;
    loop {
        let survivors: Vec<u32> = pids
            .iter()
            .copied()
            .filter(
                |pid| match std::fs::read_to_string(format!("/proc/{pid}/stat")) {
                    Ok(raw) => parse_proc_stat(&raw).is_some_and(|(_, _, state)| state != 'Z'),
                    Err(_) => false,
                },
            )
            .collect();
        if survivors.is_empty() || Instant::now() >= deadline {
            return survivors;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn control_dir_is_created_and_tightened_to_0700() {
        use std::os::unix::fs::PermissionsExt;
        let base = std::env::temp_dir().join(format!(
            "openbot-control-dir-test-{}",
            openbot_core::new_uuid()
        ));
        let dir = base.join("control");
        // Pre-existing loose directory (the upgrade path): must be tightened.
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::set_permissions(&dir, std::fs::Permissions::from_mode(0o755)).unwrap();
        ensure_control_dir(&dir).unwrap();
        let mode = std::fs::metadata(&dir).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o700);
        // Fresh nested creation is 0700 from the start.
        let fresh = base.join("fresh").join("control");
        ensure_control_dir(&fresh).unwrap();
        let mode = std::fs::metadata(&fresh).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o700);
        let _ = std::fs::remove_dir_all(&base);
    }

    fn test_app() -> Arc<App> {
        Arc::new(App {
            acp: Arc::new(Acp::new_with_config("opencode".to_string(), false, None)),
            started: Instant::now(),
            version: "test-version".to_string(),
            workdir: PathBuf::from("/tmp"),
            log_path: None,
            turn: Arc::new(AsyncMutex::new(())),
            publish: Arc::new(std::sync::Mutex::new(remote::PublishState::default())),
        })
    }

    #[test]
    fn chat_timeout_and_logs_count_are_clamped() {
        assert_eq!(chat_timeout_s(None), 180);
        assert_eq!(chat_timeout_s(Some(0)), 1);
        assert_eq!(chat_timeout_s(Some(30)), 30);
        assert_eq!(chat_timeout_s(Some(10_000)), 600);
        assert_eq!(logs_line_count(None), 60);
        assert_eq!(logs_line_count(Some(0)), 0);
        assert_eq!(logs_line_count(Some(10_000)), 2000);
    }

    #[test]
    fn proc_stat_parsing_survives_spaces_and_parens_in_comm() {
        assert_eq!(
            parse_proc_stat("123 (opencode) S 1 123 123 0 -1 4194304"),
            Some((123, 1, 'S'))
        );
        assert_eq!(
            parse_proc_stat("456 (weird ) name) Z 123 456 456 0 -1 0"),
            Some((456, 123, 'Z'))
        );
        assert_eq!(parse_proc_stat("garbage"), None);
        assert_eq!(parse_proc_stat(""), None);
    }

    #[test]
    fn descendants_are_deepest_first_and_exclude_root_and_strangers() {
        // 1 -> 2 -> 4 -> 5, 1 -> 3; 9 belongs to somebody else.
        let pairs = [(2, 1), (3, 1), (4, 2), (5, 4), (9, 8), (1, 0)];
        let found = descendants_of(1, &pairs);
        assert_eq!(found.len(), 4);
        assert_eq!(found[0], 5, "deepest descendant is signalled first");
        assert!(!found.contains(&1));
        assert!(!found.contains(&9));
        // A cycle in corrupt input must not loop forever.
        let cyclic = [(2, 3), (3, 2)];
        assert!(descendants_of(1, &cyclic).is_empty());
    }

    #[test]
    fn status_reports_remote_telemetry_only_while_publishing() {
        let app = test_app();
        // Publish path not running: fields stay absent, the controller keeps
        // its empty default instead of reading a fabricated state.
        let status = status_text(&app);
        assert!(!status.contains("remote_signal="), "{status}");
        assert!(!status.contains("remote_peers="), "{status}");
        assert!(!status.contains("remote_last_ready_age_s="), "{status}");

        {
            let mut st = app.publish.lock().unwrap();
            st.begin_connect();
            st.signal_ready();
            st.set_peers(2);
        }
        let status = status_text(&app);
        assert!(status.contains("remote_signal=ready\n"), "{status}");
        assert!(status.contains("remote_peers=2\n"), "{status}");
        assert!(status.contains("remote_last_ready_age_s="), "{status}");

        {
            let mut st = app.publish.lock().unwrap();
            st.signal_lost();
        }
        let status = status_text(&app);
        assert!(status.contains("remote_signal=reconnecting\n"), "{status}");
        assert!(status.contains("remote_peers=0\n"), "{status}");
    }

    #[tokio::test]
    async fn health_status_metrics_and_models_handlers_answer_without_agent() {
        let app = test_app();
        let health = v1_health(State(Arc::clone(&app))).await.0;
        assert_eq!(health["ok"], true);
        assert_eq!(health["version"], "test-version");

        let status = status_text(&app);
        assert!(status.contains("version=test-version\n"));
        assert!(status.contains("host_impl=rust\n"));
        assert!(status.contains("account=signed_out\n"));
        assert!(status.contains("agent_state=idle\n"));
        assert!(status.contains("models=0\n"));

        let metrics = v1_metrics(State(Arc::clone(&app))).await.0;
        assert_eq!(metrics["host_impl"], "rust");
        assert_eq!(metrics["version"], "test-version");
        assert_eq!(metrics["config_loaded"], false);

        let models = v1_models(State(app)).await.0;
        assert_eq!(models, json!([]));
    }

    #[tokio::test]
    async fn chat_rejects_empty_text_and_cancel_without_session_is_false() {
        let app = test_app();
        let response = v1_chat(
            State(Arc::clone(&app)),
            Json(ChatIn {
                text: "   ".to_string(),
                timeout_s: None,
                stream: false,
            }),
        )
        .await;
        assert_eq!(response.status(), StatusCode::BAD_REQUEST);

        let cancelled = v1_cancel(State(app)).await.0;
        assert_eq!(cancelled["cancelled"], false);
    }

    #[tokio::test]
    async fn logs_without_configured_path_is_404_and_tail_is_bounded() {
        let app = test_app();
        let response = v1_logs(State(app), Query(LogsIn { n: None })).await;
        assert_eq!(response.status(), StatusCode::NOT_FOUND);

        let path = std::env::temp_dir().join(format!(
            "openbot-read-tail-test-{}",
            openbot_core::new_uuid()
        ));
        std::fs::write(&path, "one\ntwo\nthree\nfour\n").unwrap();
        assert_eq!(read_tail(&path, 1024).unwrap(), "one\ntwo\nthree\nfour\n");
        // A tail window landing mid-line drops the partial first line.
        assert_eq!(read_tail(&path, 10).unwrap(), "four\n");
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn chat_stream_payloads_carry_type_text_stop_and_timing() {
        let delta = chat_delta_payload("hello");
        assert_eq!(delta["type"], "delta");
        assert_eq!(delta["text"], "hello");
        let done = chat_done_payload("end_turn", 123);
        assert_eq!(done["type"], "done");
        assert_eq!(done["stop_reason"], "end_turn");
        assert_eq!(done["ms"], 123);
        let error = chat_error_payload("boom", 45);
        assert_eq!(error["type"], "error");
        assert_eq!(error["error"], "boom");
        assert_eq!(error["ms"], 45);
    }
}
