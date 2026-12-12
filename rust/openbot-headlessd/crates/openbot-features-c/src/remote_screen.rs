//! Remote screen (`remote-desktop-setup-v1`).
//!
//! Wire contract: `packages/contracts/src/team-protocol/` in the fork
//! (`remote-desktop-setup-v1.ts`) and the desktop route module
//! (`src/main/team-api/route-remote-screen.ts`).
//!
//! There is no screen runtime on this host: no display server to share,
//! no Sunshine/Moonlight, no screen-capture permission to hold. The
//! `setup` read therefore answers the real status of this machine —
//! `platform: "linux"`, the real host name and user, every permission
//! state `unavailable`, zero active sessions — and the session actions
//! (`test`, `sessions`, `display`) refuse with an honest 400. The
//! desktop returns 503 `host_unavailable` for those in headless mode;
//! this host uses its own convention, 400 `invalid_request`, for
//! unavailable services.
//!
//! Nothing here is announced: the setup codec carries no `_CAPABILITY`,
//! and `GET /v1/remote-screen/capabilities` (the base v1 route) is
//! already served by `remote_capabilities()` in `rpc.rs`.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// The screen runtime this host does not have.
pub fn unavailable() -> RpcError {
    invalid_request("remote screen is unavailable on this host")
}

/// `POST /v1/remote-screen/setup`: the body must be `{}`. Answers the
/// real status of this machine with every screen capability unavailable.
pub async fn setup(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request(
            "remote screen setup body must be an object",
        ));
    }
    let username = std::env::var("USER")
        .ok()
        .filter(|name| !name.is_empty())
        .unwrap_or_else(|| "openbot".to_string());
    Ok(json!({
        "platform": "linux",
        "hostName": openbot_core::monitor::hostname(),
        "username": username,
        "checkedAt": now_rfc3339(),
        "screenRecording": "unavailable",
        "accessibility": "unavailable",
        "service": "unavailable",
        "displays": "unavailable",
        "guiSession": "unavailable",
        "restartRequired": false,
        "activeSessions": 0,
        "message": Value::Null,
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;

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

    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("remote-screen-{}", new_uuid()),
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
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    fn error_status(frame: &Value, status: u64) {
        assert_eq!(
            frame["error"]["status"], status,
            "expected error {status}: {frame}"
        );
    }

    #[tokio::test]
    async fn setup_answers_the_real_unavailable_status() {
        let dir = scratch("remote-screen");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "POST", "/v1/remote-screen/setup", json!({})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["platform"], "linux", "{frame}");
        assert_eq!(
            body["hostName"],
            openbot_core::monitor::hostname(),
            "{frame}"
        );
        assert_eq!(body["screenRecording"], "unavailable", "{frame}");
        assert_eq!(body["accessibility"], "unavailable", "{frame}");
        assert_eq!(body["service"], "unavailable", "{frame}");
        assert_eq!(body["displays"], "unavailable", "{frame}");
        assert_eq!(body["guiSession"], "unavailable", "{frame}");
        assert_eq!(body["restartRequired"], false, "{frame}");
        assert_eq!(body["activeSessions"], 0, "{frame}");
        assert_eq!(body["message"], Value::Null, "{frame}");
        assert!(
            body["checkedAt"].as_str().is_some_and(|at| !at.is_empty()),
            "{frame}"
        );
        assert!(
            body["username"]
                .as_str()
                .is_some_and(|name| !name.is_empty()),
            "{frame}"
        );
    }

    #[tokio::test]
    async fn session_actions_refuse_with_400() {
        let dir = scratch("remote-screen-400s");
        let ctx = ctx_for(&dir);
        for (method, path, body) in [
            (
                "POST",
                "/v1/remote-screen/test",
                json!({"sessionId": "s1", "action": "start"}),
            ),
            (
                "POST",
                "/v1/remote-screen/sessions",
                json!({"displayId": "d1"}),
            ),
            (
                "PUT",
                "/v1/remote-screen/display",
                json!({"displayId": "d1"}),
            ),
            ("DELETE", "/v1/remote-screen/sessions/s1", json!({})),
        ] {
            let frame = rpc(&ctx, method, path, body).await;
            error_status(&frame, 400);
        }
        // The capabilities read is already served and untouched by this lane.
        let frame = rpc(&ctx, "GET", "/v1/remote-screen/capabilities", Value::Null).await;
        assert_eq!(result_body(&frame)["ready"], false, "{frame}");
    }
}
