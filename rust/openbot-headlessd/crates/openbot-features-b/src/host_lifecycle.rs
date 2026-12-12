//! Host lifecycle — `host-restart-v1` and `server-safe-mode-v1`.
//!
//! - `POST /v1/admin/host/restart` (`host-restart-v1`): the app asks the
//!   host to restart. The host answers `{}` and exits gracefully; the
//!   module watchdog brings it back in ~60 s. The request only triggers
//!   the exit: `main.rs` watches the restart signal and runs the same
//!   graceful shutdown as SIGTERM (agent shutdown, socket and pidfile
//!   removal), after a short delay so the `200 {}` flushes first.
//! - `GET /v1/server/safe-mode` (`server-safe-mode-v1`): the reason the
//!   host is in safe mode. The method is GET: the app (`mobile-workspace-
//!   context.tsx`, `web-runtime.ts`) and the desktop safe-mode server
//!   (`server-safe-mode-api.ts`) all use GET; the design table's POST was
//!   wrong. The response is `{reason, appVersion, haltedAt}` with
//!   `reason` one of `newer_database` / `start_failed`.
//!
//! Neither capability is announced:
//! - Restart is untested on a device: the exit + watchdog resurrection
//!   cannot be covered by `verify-headless.sh` or the unit tests, so the
//!   route is served (a manual probe gets `{}` and a real restart) but the
//!   app is not offered the button until the behaviour is validated on the
//!   device (design §4.1).
//! - Safe mode never triggers on this host: there is no database-version
//!   check to detect `newer_database`, and a `start_failed` boot means the
//!   server is not running to answer at all. The route therefore answers
//!   an honest 400 (`host is not in safe mode`) until a lane adds real
//!   detection; announcing it would claim a feature that cannot fire.
//!
//! Restart and the watchdog (`module/bin/watchdog.sh`):
//! - The watchdog resurrects the host unless `autostart` is `0` or a
//!   `manual-stop` file exists in the module state dir. An explicit
//!   restart clears `manual-stop` (the user asked for the host back, which
//!   is the same as the controller's `enable`), but it never clears
//!   `autostart=0`: that is a persistent boot preference, and clearing it
//!   would re-enable auto-start on future boots the user did not ask for.
//!   With `autostart=0` the restart cannot complete, so the route answers
//!   an honest 400 instead of exiting into a shutdown.
//! - The state dir is the controller's `OPENBOT_PERSIST_DIR`
//!   (`/mnt/data-android/adb/openbot` in the chroot, the watchdog's
//!   `/data/adb/openbot` on the Android side); both views are tried.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`), and `main.rs` can watch the restart
//! signal.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::path::PathBuf;
use std::sync::OnceLock;
use tokio::sync::Notify;

/// The restart signal: `main.rs` waits on it beside SIGTERM/SIGINT and
/// runs the graceful shutdown when it fires. Process-wide because there
/// is exactly one host process and a restart restarts all of it.
static RESTART: OnceLock<Notify> = OnceLock::new();

fn restart_notify() -> &'static Notify {
    RESTART.get_or_init(Notify::new)
}

/// Ask the host to restart. The caller (`restart`) returns `{}` first;
/// `main.rs` exits after a short flush delay.
pub fn request_restart() {
    restart_notify().notify_one();
}

/// Wait for a restart request. `notify_one` stores a permit when no
/// waiter exists yet, so a request that fires before `main.rs` selects
/// is not lost.
pub async fn wait_for_restart() {
    restart_notify().notified().await;
}

/// The module state dir, as the controller (`bun/openbot-headless`) and
/// the watchdog (`module/bin/watchdog.sh`) see it. The env var wins; the
/// two defaults are the same physical dir viewed from the chroot
/// (`/mnt/data-android/...`) and from Android (`/data/adb/...`).
fn persist_dirs() -> Vec<PathBuf> {
    let mut dirs = Vec::new();
    if let Ok(dir) = std::env::var("OPENBOT_PERSIST_DIR") {
        if !dir.trim().is_empty() {
            dirs.push(PathBuf::from(dir));
        }
    }
    dirs.push(PathBuf::from("/mnt/data-android/adb/openbot"));
    dirs.push(PathBuf::from("/data/adb/openbot"));
    dirs
}

/// The legacy manual-stop marker the controller used to read
/// (`bun/openbot-headless`: `LEGACY_MANUAL_STOP`).
const LEGACY_MANUAL_STOP: &str = "/run/openbot-up.manual-stop";

/// Whether the watchdog would refuse to resurrect the host: the first
/// readable `autostart` file holds `0`. A missing or unreadable file
/// means autostart is on (the watchdog defaults to 1).
fn autostart_disabled(dirs: &[PathBuf]) -> bool {
    for dir in dirs {
        if let Ok(content) = std::fs::read_to_string(dir.join("autostart")) {
            return content.trim() == "0";
        }
    }
    false
}

/// Remove every `manual-stop` marker so the watchdog resurrects the host.
/// A missing file is fine; any other removal error is fatal because the
/// restart would leave the host down.
fn clear_manual_stop(dirs: &[PathBuf]) -> Result<(), RpcError> {
    for dir in dirs {
        match std::fs::remove_file(dir.join("manual-stop")) {
            Ok(()) => {}
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            Err(e) => {
                return Err(invalid_request(&format!(
                    "host restart unavailable: cannot clear manual-stop: {e}"
                )))
            }
        }
    }
    match std::fs::remove_file(LEGACY_MANUAL_STOP) {
        Ok(()) => {}
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => {
            return Err(invalid_request(&format!(
                "host restart unavailable: cannot clear manual-stop: {e}"
            )))
        }
    }
    Ok(())
}

/// The restart preconditions, over explicit dirs so tests can use scratch
/// dirs instead of the device state dir. Autostart `0` refuses the
/// restart; otherwise `manual-stop` is cleared so the watchdog brings the
/// host back.
fn restart_preflight(dirs: &[PathBuf]) -> Result<(), RpcError> {
    if autostart_disabled(dirs) {
        return Err(invalid_request(
            "host restart unavailable: autostart is disabled",
        ));
    }
    clear_manual_stop(dirs)
}

/// `POST /v1/admin/host/restart`: answer `{}` and restart. The body is
/// the codec's `empty` (`fields({})`), so any object is accepted. The
/// exit itself happens in `main.rs` (graceful shutdown after a flush
/// delay); this handler only arms it.
pub async fn restart(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("host restart body must be an object"));
    }
    restart_preflight(&persist_dirs())?;
    request_restart();
    Ok(json!({}))
}

/// `GET /v1/server/safe-mode`: the reason the host is in safe mode. This
/// host never enters safe mode (no database-version check exists to
/// detect `newer_database`, and a `start_failed` boot leaves no server
/// running to answer), so the honest answer is a 400 until a lane adds
/// real detection. The codec's response (`reason`, `appVersion`,
/// `haltedAt`, all required) cannot be faked without lying. The body is
/// ignored: GETs from minimal clients often omit it.
pub async fn safe_mode_reason(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    let _ = body;
    Err(invalid_request("host is not in safe mode"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{path::Path, sync::Arc};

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

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("host-lifecycle-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    #[test]
    fn restart_preflight_clears_manual_stop_and_refuses_autostart_off() {
        let dir = scratch("host-lifecycle-preflight");
        std::fs::write(dir.join("manual-stop"), "").expect("write manual-stop");
        assert!(restart_preflight(std::slice::from_ref(&dir)).is_ok());
        assert!(
            !dir.join("manual-stop").exists(),
            "manual-stop is cleared by the preflight"
        );

        std::fs::write(dir.join("autostart"), "0").expect("write autostart");
        std::fs::write(dir.join("manual-stop"), "").expect("write manual-stop");
        let err = restart_preflight(std::slice::from_ref(&dir)).expect_err("autostart 0 refuses");
        assert_eq!(err.code, "invalid_request");
        assert_eq!(err.status, 400);
        assert!(
            dir.join("manual-stop").exists(),
            "a refused restart leaves manual-stop alone"
        );

        std::fs::write(dir.join("autostart"), "1").expect("write autostart");
        assert!(restart_preflight(std::slice::from_ref(&dir)).is_ok());
        assert!(
            !dir.join("manual-stop").exists(),
            "autostart 1 lets the preflight clear manual-stop"
        );
    }

    #[tokio::test]
    async fn restart_answers_empty_and_arms_the_signal() {
        let dir = scratch("host-lifecycle-restart");
        let ctx = ctx_for(&dir);
        let waiter = wait_for_restart();
        let frame = rpc(&ctx, "POST", "/v1/admin/host/restart", json!({})).await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(frame["result"]["body"], json!({}));
        // The dev-dependency dispatcher links a separate copy of this
        // crate. Exercise the notifier and its waiter in the same copy.
        assert_eq!(restart(&ctx, &json!({})).await.expect("restart"), json!({}));
        tokio::select! {
            _ = waiter => {}
            _ = tokio::time::sleep(std::time::Duration::from_millis(100)) => {
                panic!("restart did not arm the signal");
            }
        }

        let frame = rpc(&ctx, "POST", "/v1/admin/host/restart", json!("x")).await;
        assert_eq!(
            frame["error"]["status"], 400,
            "non-object body is 400: {frame}"
        );
        assert_eq!(frame["error"]["code"], "invalid_request");
    }

    #[tokio::test]
    async fn safe_mode_reason_is_400_when_healthy() {
        let dir = scratch("host-lifecycle-safe-mode");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "GET", "/v1/server/safe-mode", json!({})).await;
        assert_eq!(
            frame["error"]["status"], 400,
            "healthy host is 400: {frame}"
        );
        assert_eq!(frame["error"]["code"], "invalid_request");
        assert_eq!(frame["error"]["message"], "host is not in safe mode");
    }
}
