//! Workflows — `POST /v1/workflows/list` (66 probes in the 2026-12-08
//! measurement), answered with the codec's empty shape because this host
//! has no workflow store: `{"workflows": []}`.
//!
//! Workflows are a Bun-host/app-side surface (the app lists them; nothing
//! in this host creates, runs or stores one). Inventing entries would be
//! fabricated state the user cannot act on, so the honest answer is the
//! empty list. The route is not an announced capability: a client that
//! does not see it will not offer workflow UI that could never list
//! anything. The route exists and is unit-tested so the contract shape is
//! pinned.
//!
//! Shape confirmation: the `workflows` key follows the `{<plural>: []}`
//! convention of the other list endpoints in this host
//! (`pending_prompts.rs`, `agent-fast-mode-v1` `/models`), but the exact
//! contract field names still need confirmation against
//! `packages/contracts` once the fork is available.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod workflows` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use super::*;

/// Codec-shaped answer: the workflow list, empty because this host has no
/// workflow store (see the module header).
pub(super) async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("workflows body must be an object"));
    }
    Ok(json!({"workflows": []}))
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
            "requestId": format!("workflows-{}", new_uuid()),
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

    #[tokio::test]
    async fn workflows_list_answers_empty_shape() {
        let dir = scratch("workflows-list");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/workflows/list", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"workflows": []}),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn workflows_list_rejects_malformed_body() {
        let dir = scratch("workflows-400");
        let ctx = ctx_for(&dir);

        for body in [json!(null), json!([]), json!("x"), json!(7)] {
            let frame = rpc(&ctx, "/v1/workflows/list", body.clone()).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
