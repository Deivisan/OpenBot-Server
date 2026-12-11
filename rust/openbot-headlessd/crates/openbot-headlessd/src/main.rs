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

use std::os::unix::fs::PermissionsExt;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Instant;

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
    lines.join("\n") + "\n"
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

/// Local control for the running turn: `session/cancel` to the agent. The app
/// reaches the same behaviour through `POST /v1/agents/<id>/interrupt`.
async fn v1_cancel(State(app): State<Arc<App>>) -> Json<Value> {
    let cancelled = app.acp.cancel().await;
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
    // The turn holds the mutex: an unbounded client timeout would block every other
    // chat and the model endpoint. 10 minutes is the ceiling.
    let timeout = body.timeout_s.unwrap_or(180).min(600);
    if body.stream {
        return v1_chat_stream(app, text, timeout).await;
    }
    let _turn = app.turn.lock().await;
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
    // turn ends (a borrowed guard cannot outlive this handler).
    let turn_guard = Arc::clone(&app.turn).lock_owned().await;
    let acp = Arc::clone(&app.acp);
    let cwd = app.workdir.to_string_lossy().to_string();

    let (chunk_tx, chunk_rx) =
        tokio::sync::mpsc::channel::<String>(openbot_core::acp::CHUNK_SINK_CAPACITY);
    acp.set_chunk_sink(Some(chunk_tx));
    let (event_tx, event_rx) = tokio::sync::mpsc::unbounded_channel::<Event>();

    let acp_task = Arc::clone(&acp);
    tokio::spawn(async move {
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
        let _ = forward.await;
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
    let _turn = app.turn.lock().await;
    let cwd = app.workdir.to_string_lossy().to_string();
    match app.acp.set_model(&body.value, &cwd).await {
        Ok(v) => Json(json!({"ok": true, "model": body.value, "result": v})).into_response(),
        Err(e) => (
            StatusCode::BAD_GATEWAY,
            Json(json!({"ok": false, "error": e.to_string()})),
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
    let n = q.n.unwrap_or(60).min(2000);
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

    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .expect("runtime");
    if let Err(e) = rt.block_on(run()) {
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
    if PathBuf::from(&socket).exists() {
        match tokio::net::UnixStream::connect(&socket).await {
            Ok(_) => anyhow::bail!(
                "another host is already listening on {}; refusing to replace it",
                socket.display()
            ),
            Err(_) => {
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

    let app = Arc::new(App {
        acp: Arc::new(Acp::new(acp_bin.clone())),
        started: Instant::now(),
        version,
        workdir,
        log_path,
        turn: Arc::new(AsyncMutex::new(())),
        publish: Arc::new(std::sync::Mutex::new(remote::PublishState::default())),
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

    if env_or("OPENBOT_HEADLESS_PUBLISH", "0") == "1" {
        let publish = Arc::clone(&app.publish);
        let acp = Arc::clone(&app.acp);
        let workdir = app.workdir.clone();
        let turn = Arc::clone(&app.turn);
        tokio::spawn(async move {
            remote::run(publish, acp, workdir, turn).await;
        });
        eprintln!("openbot-headlessd: remote publish enabled");
    } else {
        // Without the publish path there is no remote Ctx; the scheduler still
        // runs so routines fire on a host used only through the local socket.
        let ctx = Ctx {
            acp: Arc::clone(&app.acp),
            workdir: app.workdir.clone(),
            user_data: user_data_dir(),
            turn: Arc::clone(&app.turn),
            events: None,
            files: Arc::new(files::Store::new(&user_data_dir())),
        };
        tokio::spawn(openbot_rpc::rpc::scheduler_loop(Arc::new(ctx)));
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
        tokio::spawn(async move {
            for attempt in 1..=3u32 {
                match acp.ensure_session(&cwd).await {
                    Ok(id) => {
                        eprintln!("agent session ready: {id} (attempt {attempt})");
                        return;
                    }
                    Err(e) => {
                        eprintln!("agent not ready (attempt {attempt}): {e:#}");
                        acp.set_error(Some(e.to_string()));
                        tokio::time::sleep(std::time::Duration::from_secs(5 * u64::from(attempt)))
                            .await;
                    }
                }
            }
        });
    }

    // Idle shutdown (opt-in only): when OPENBOT_HEADLESS_AGENT_IDLE_TIMEOUT_S
    // is set, a reaper stops the agent after that many seconds without a
    // turn, so the tree falls back to ~1 MB. Unset (the default) never stops
    // it on its own. The reaper never fires mid-turn and the next turn,
    // scheduled routine or queued delivery cold-starts the agent again
    // through `ensure_session`, so nothing else has to know about it.
    if let Some(timeout) = app.acp.idle_timeout() {
        let acp = Arc::clone(&app.acp);
        tokio::spawn(async move {
            // Check twice per timeout, at least every 5 s, at most every 60 s.
            let interval = std::time::Duration::from_secs(timeout.as_secs() / 2).clamp(
                std::time::Duration::from_secs(5),
                std::time::Duration::from_secs(60),
            );
            loop {
                tokio::time::sleep(interval).await;
                let _ = acp.shutdown_if_idle().await;
            }
        });
        eprintln!("openbot-headlessd: agent idle timeout {timeout:?}");
    }

    // Poll GitHub releases for a newer Rust host in the background: the
    // update status route serves the cached outcome, never the network.
    // OPENBOT_HEADLESS_UPDATE_CHECK=0 disables the poll.
    if host_update::check_enabled() {
        tokio::spawn(host_update::refresh_loop());
    }

    let result = tokio::select! {
        served = axum::serve(listener, router) => served.map_err(anyhow::Error::from),
        _ = shutdown_signal() => {
            eprintln!("openbot-headlessd: signal received, stopping");
            Ok(())
        }
        _ = host_lifecycle::wait_for_restart() => {
            eprintln!("openbot-headlessd: restart requested, stopping");
            // Let the `200 {}` flush to the client before tearing the
            // socket down; the watchdog resurrects the host.
            tokio::time::sleep(std::time::Duration::from_millis(500)).await;
            Ok(())
        }
    };
    app.acp.shutdown_now();
    let _ = std::fs::remove_file(&socket);
    let _ = std::fs::remove_file(&pidfile);
    result
}

async fn shutdown_signal() {
    use tokio::signal::unix::{signal, SignalKind};
    let mut term = signal(SignalKind::terminate()).expect("SIGTERM");
    let mut int = signal(SignalKind::interrupt()).expect("SIGINT");
    tokio::select! {
        _ = term.recv() => {}
        _ = int.recv() => {}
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
