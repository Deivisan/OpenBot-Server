//! Connector status — `POST /v1/admin/connectors/<name>/status`,
//! answered with each connector's honest disconnected shape because no
//! connector is configured on this host.
//!
//! Channels/connectors are out of scope for this host (ROADMAP P2): there
//! is no WhatsApp, GitHub, 1Password or Bitwarden connector here, so every
//! status probe is honestly disconnected. The probes are rare (1x each in
//! the 2026-12-08 measurement) but the client retries them, so answering
//! in contract shape keeps the sync burst quiet.
//!
//! WhatsApp has no `status` route: the app probes link state instead
//! (`POST /v1/admin/connectors/whatsapp/link/state`), answered with the
//! idle shape (`{"status": "idle", ...}`).
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer connector UI for connectors that can never
//! connect. The routes exist and are unit-tested so the contract shapes
//! are pinned.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2.4):
//! `connectors-v1.ts` (github status), `onepassword-connector-v1.ts`,
//! `bitwarden-connector-v1.ts`, `whatsapp-connector-v1.ts` (linkState).
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod connectors` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Codec-shaped answer: the named connector is not configured on this
/// host, so the contract's disconnected shape for that connector.
pub async fn status(ctx: &Ctx, body: &Value, name: &str) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("connector status body must be an object"));
    }
    match name {
        "github" => Ok(json!({
            "available": false,
            "state": "disconnected",
            "login": null,
            "avatarUrl": null,
            "userCode": null,
            "verificationUri": null,
            "error": null,
            "installUrl": null,
            "revokeUrl": null,
        })),
        "onepassword" => Ok(json!({
            "state": "disconnected",
            "vaultNames": [],
            "loginCount": null,
            "error": null,
        })),
        "bitwarden" => Ok(json!({
            "state": "disconnected",
            "serverUrl": null,
            "error": null,
        })),
        _ => Err(invalid_request("unknown connector")),
    }
}

/// Codec-shaped answer: WhatsApp link state — no link on this host, so
/// the idle shape. WhatsApp has no `status` route; the app probes
/// `link/state` instead.
pub async fn link_state(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request(
            "whatsapp link state body must be an object",
        ));
    }
    Ok(json!({
        "status": "idle",
        "qr": null,
        "code": null,
        "workspaceId": null,
        "error": null,
    }))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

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
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("connectors-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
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

    /// (route, expected honest-disconnected body) for every route here.
    /// WhatsApp has no `status` route; the app probes `link/state`.
    const CASES: [(&str, &str); 4] = [
        (
            "/v1/admin/connectors/github/status",
            r#"{"available": false, "state": "disconnected", "login": null, "avatarUrl": null, "userCode": null, "verificationUri": null, "error": null, "installUrl": null, "revokeUrl": null}"#,
        ),
        (
            "/v1/admin/connectors/onepassword/status",
            r#"{"state": "disconnected", "vaultNames": [], "loginCount": null, "error": null}"#,
        ),
        (
            "/v1/admin/connectors/bitwarden/status",
            r#"{"state": "disconnected", "serverUrl": null, "error": null}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/link/state",
            r#"{"status": "idle", "qr": null, "code": null, "workspaceId": null, "error": null}"#,
        ),
    ];

    #[tokio::test]
    async fn connector_status_answers_disconnected() {
        let dir = scratch("connectors-status");
        let ctx = ctx_for(&dir);

        for (path, expected) in CASES {
            let frame = rpc(&ctx, path, json!({})).await;
            let expected: Value = serde_json::from_str(expected).expect("case is JSON");
            assert_eq!(result_body(&frame).clone(), expected, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn connector_status_rejects_malformed_body() {
        let dir = scratch("connectors-400");
        let ctx = ctx_for(&dir);

        for (path, _) in CASES {
            for body in [json!(null), json!([]), json!("x"), json!(7)] {
                let frame = rpc(&ctx, path, body.clone()).await;
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
