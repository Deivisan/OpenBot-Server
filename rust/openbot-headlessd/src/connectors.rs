//! Connector status — `POST /v1/connectors/<name>/status`, answered with
//! `{"connected": false}` because no connector is configured on this host.
//!
//! Channels/connectors are out of scope for this host (ROADMAP P2): there
//! is no WhatsApp, GitHub, 1Password or Bitwarden connector here, so every
//! status probe is honestly disconnected. The probes are rare (1x each in
//! the 2026-12-08 measurement) but the client retries them, so answering
//! in contract shape keeps the sync burst quiet.
//!
//! Only the `status` sub-route of each connector is implemented. The
//! measurement lists `connectors/whatsapp/*` without enumerating the
//! sub-routes; any other whatsapp sub-route the app probes still needs
//! its exact path from the client before it can be answered.
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer connector UI for connectors that can never
//! connect. The routes exist and are unit-tested so the contract shapes
//! are pinned.
//!
//! Shape confirmation: the `connected` key is the natural boolean state
//! for a status probe, but the exact contract field (it could be a
//! `status` string instead) still needs confirmation against
//! `packages/contracts` once the fork is available.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod connectors` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use super::*;

/// Codec-shaped answer: the named connector is not configured on this host.
pub(super) async fn status(ctx: &Ctx, body: &Value, _name: &str) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("connector status body must be an object"));
    }
    Ok(json!({"connected": false}))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use crate::acp::Acp;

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
            files: Arc::new(crate::files::Store::new(dir)),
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

    const CONNECTORS: [&str; 4] = ["whatsapp", "github", "onepassword", "bitwarden"];

    #[tokio::test]
    async fn connector_status_answers_disconnected() {
        let dir = scratch("connectors-status");
        let ctx = ctx_for(&dir);

        for name in CONNECTORS {
            let path = format!("/v1/connectors/{name}/status");
            let frame = rpc(&ctx, &path, json!({})).await;
            assert_eq!(
                result_body(&frame).clone(),
                json!({"connected": false}),
                "{path}: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn connector_status_rejects_malformed_body() {
        let dir = scratch("connectors-400");
        let ctx = ctx_for(&dir);

        for name in CONNECTORS {
            let path = format!("/v1/connectors/{name}/status");
            for body in [json!(null), json!([]), json!("x"), json!(7)] {
                let frame = rpc(&ctx, &path, body.clone()).await;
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
