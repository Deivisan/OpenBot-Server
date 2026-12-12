//! Browser surfaces (`browser-navigation`, `browser-user-control`,
//! `browser-teach-v1`, `browser-page-state-v1`, `browser-permissions-v1`,
//! `browser-http-sign-in-v1`, `browser-element-notes-v1`,
//! `browser-sign-in-v1`, `browser-sign-in-storage-v1`,
//! `browser-view` / `browser-view-frame-point` / `browser-view-clipboard` /
//! `browser-view-cursor` / `browser-view-viewport` /
//! `browser-view-frame-size` / `browser-view-context-menu` /
//! `browser-view-page-copy-v1` / `browser-view-dialog-v1`,
//! `browser-secret-vault-v1`, `client-browser-v1`, `computer-activity-v1`).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` in the fork
//! (`browser-navigation-v1.ts`, `browser-user-control-v1.ts`,
//! `browser-teach-v1.ts`, `browser-page-state-v1.ts`,
//! `browser-permissions-v1.ts`, `browser-http-sign-in-v1.ts`,
//! `browser-element-notes-v1.ts`, `browser-sign-in-v1.ts`,
//! `browser-sign-in-storage-v1.ts`, `browser-view-v1.ts`,
//! `browser-secret-vault-v1.ts`, `client-browser-v1.ts`,
//! `computer-activity-v1.ts`) and the desktop route module
//! (`src/main/team-api/route-browser.ts`, `route-client-browser.ts`,
//! `route-computer-activity.ts`).
//!
//! This host has no browser engine and no display for one, mirroring the
//! Bun headless `HeadlessBrowserHost` (`packages/server-headless/src/
//! headless-browser-host.ts`): reads answer the empty shapes the contracts
//! require (`display` `{tabs: [], activeTabId: null}`, `control`
//! `{sessions: []}`, `tabs` `[]` — the last already lives in `rpc.rs`),
//! and every action refuses with an honest 400. The desktop gates the
//! `user-control`, `teach`, `page-state`, `permissions`, `http-sign-in`,
//! `element-notes`, `sign-in` and `sign-in-storage` groups on their
//! capability, so a state read of those groups is a 400 here too, not an
//! empty shape. None of these capabilities is announced: no route of the
//! gated groups can run, and the navigation reads alone do not make
//! `browser-navigation` true (its `load` refuses).
//!
//! `browser-egress-v1` has no HTTP routes: it is the
//! `openbot.browser-egress.v1` data channel, already refused in
//! `signal.rs`. `browser-vault-skip-v1` and `browser-profiles-events-v1`
//! are projection/event helpers, not routes; the profiles event is
//! emitted by `browser_profiles.rs`.
//!
//! `POST /v1/client/activity` is the one browser-adjacent write that
//! answers: the desktop records the computer's idle time for push
//! notifications, and this host has no push service to notify, so the
//! honest answer is `{phones: false}` after validating `idleSeconds`.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

pub fn unavailable() -> RpcError {
    invalid_request("browser is unavailable on this host")
}

/// `GET /v1/browser/display`: no tabs, no active tab.
pub async fn display(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(json!({"tabs": [], "activeTabId": Value::Null}))
}

/// `GET /v1/browser/control`: no control sessions.
pub async fn control(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(json!({"sessions": []}))
}

/// `POST /v1/client/activity` (`computer-activity-v1`): the idle time is
/// recorded for push notifications, which this host has no service for, so
/// no phone is ever woken. `idleSeconds` must be a non-negative integer.
pub async fn activity(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request("computer activity body must be an object"));
    }
    let idle = body.get("idleSeconds").and_then(Value::as_u64);
    if idle.is_none() {
        return Err(invalid_request(
            "computer activity idleSeconds must be a non-negative integer",
        ));
    }
    Ok(json!({"phones": false}))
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
            "requestId": format!("browser-{}", new_uuid()),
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
    async fn display_and_control_answer_the_empty_shapes() {
        let dir = scratch("browser-reads");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "GET", "/v1/browser/display", Value::Null).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"tabs": [], "activeTabId": Value::Null}),
            "{frame}"
        );
        let frame = rpc(&ctx, "GET", "/v1/browser/control", Value::Null).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"sessions": []}),
            "{frame}"
        );
        let frame = rpc(&ctx, "GET", "/v1/browser/tabs", Value::Null).await;
        assert_eq!(result_body(&frame).clone(), json!([]), "{frame}");
    }

    #[tokio::test]
    async fn actions_and_gated_groups_refuse_with_400() {
        let dir = scratch("browser-400s");
        let ctx = ctx_for(&dir);
        for (method, path, body) in [
            (
                "POST",
                "/v1/browser/open",
                json!({"url": "https://example.com"}),
            ),
            (
                "POST",
                "/v1/browser/load",
                json!({"tabId": "t1", "url": "https://example.com"}),
            ),
            ("POST", "/v1/browser/activate", json!({"tabId": "t1"})),
            (
                "POST",
                "/v1/browser/navigate",
                json!({"tabId": "t1", "direction": "back"}),
            ),
            ("POST", "/v1/browser/reload", json!({"tabId": "t1"})),
            ("POST", "/v1/browser/close", json!({"tabId": "t1"})),
            ("POST", "/v1/browser/preview", json!({"tabId": "t1"})),
            ("POST", "/v1/browser/visible", json!({"visible": true})),
            ("POST", "/v1/browser/user-control", json!({})),
            (
                "POST",
                "/v1/browser/user-control/take",
                json!({"tabId": "t1"}),
            ),
            (
                "POST",
                "/v1/browser/user-control/release",
                json!({"tabId": "t1"}),
            ),
            ("POST", "/v1/browser/teach/start", json!({"tabId": "t1"})),
            (
                "POST",
                "/v1/browser/teach/stop",
                json!({"tabId": "t1", "save": false}),
            ),
            ("POST", "/v1/browser/page-state", json!({})),
            ("POST", "/v1/browser/stop", json!({"tabId": "t1"})),
            ("POST", "/v1/browser/permissions", json!({})),
            (
                "POST",
                "/v1/browser/permissions/answer",
                json!({"tabId": "t1"}),
            ),
            ("POST", "/v1/browser/http-sign-in", json!({})),
            (
                "POST",
                "/v1/browser/http-sign-in/answer",
                json!({"tabId": "t1"}),
            ),
            ("POST", "/v1/browser/element-notes", json!({})),
            (
                "POST",
                "/v1/browser/element-notes/take",
                json!({"tabId": "t1"}),
            ),
            (
                "POST",
                "/v1/browser/element-notes/change",
                json!({"tabId": "t1"}),
            ),
            (
                "POST",
                "/v1/browser/sign-in",
                json!({"tabId": "t1", "cookies": []}),
            ),
            (
                "POST",
                "/v1/browser/sign-in/storage",
                json!({"tabId": "t1", "cookies": []}),
            ),
            ("POST", "/v1/browser/view/sessions", json!({"tabId": "t1"})),
            ("DELETE", "/v1/browser/view/sessions/abc", json!({})),
            (
                "POST",
                "/v1/browser-secrets/respond-and-save",
                json!({"requestId": "r1", "agentId": "a1", "secret": "s"}),
            ),
            (
                "POST",
                "/v1/client-browser/presence",
                json!({"sharing": false, "tabs": []}),
            ),
            (
                "POST",
                "/v1/client-browser/result",
                json!({"id": "c1", "ok": false, "error": "gone", "code": "closed"}),
            ),
        ] {
            let frame = rpc(&ctx, method, path, body).await;
            error_status(&frame, 400);
        }
    }

    #[tokio::test]
    async fn activity_answers_phones_false_and_validates_idle_seconds() {
        let dir = scratch("browser-activity");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/client/activity",
            json!({"idleSeconds": 42}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"phones": false}),
            "{frame}"
        );
        for body in [
            json!({}),
            json!({"idleSeconds": -1}),
            json!({"idleSeconds": "42"}),
        ] {
            let frame = rpc(&ctx, "POST", "/v1/client/activity", body).await;
            error_status(&frame, 400);
        }
    }
}
