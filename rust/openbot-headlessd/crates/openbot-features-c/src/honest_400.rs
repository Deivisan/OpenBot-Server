//! Zero-served capabilities, answered with an honest 400 (round 3, R3-A6–R3-A9).
//!
//! Wire contracts (`packages/contracts/src/team-protocol/`):
//! - `near-wallet-v1.ts` (`NEAR_WALLET_ROUTES` / `NEAR_WALLET_CODECS`): 16
//!   POST admin routes under `/v1/admin/near-wallet/v1/` (`status`,
//!   `create`, `set-budget`, `set-agents`, `renew-grant`, `freeze`,
//!   `unfreeze`, `deposit`, `save-rule`, `remove-rule`, `allow-payment`,
//!   `cancel-signing`, `check-backup`, `disconnect`, `signing-page`,
//!   `signature`). A NEAR Intents wallet needs an SDK + gateway with a
//!   partner key + passkey + encrypted state; none of that exists on this
//!   host, and the Bun headless host answers 400 too.
//! - `context-compact-v1.ts` (`CONTEXT_COMPACT_ROUTES` /
//!   `CONTEXT_COMPACT_CODECS`): `POST /v1/agent-context/compact` and
//!   `POST /v1/agent-context/compact-task`. Compaction needs a compactor
//!   over a provider session; this host has none
//!   (`compact-availability` is always false).
//! - `host-key-rotation-v1.ts` (`HOST_KEY_ROTATION_ROUTES` /
//!   `HOST_KEY_ROTATION_CODECS`): `POST /v1/admin/host/key/rotate`.
//!   Rotation needs `admin.hostKey`; this host has no keystore (HA-5).
//! - `ipc-browser-secret.ts` (`BROWSER_SECRET_CAPABILITY`,
//!   `BROWSER_SECRET_RESPONSE_PATH`): `POST /v1/browser-secrets/respond`.
//!   It answers a pending browser secret request; this host has no
//!   browser engine, so there is never a pending request (same footing
//!   as `respond-and-save` in `secrets.rs`, already 400).
//!
//! Every route answers an honest 400 `invalid_request`, with the body
//! never inspected (the service check comes before any parse, as in
//! `secrets.rs` / `custom_agents.rs`). None of these capabilities is
//! announced.
//!
//! Declared in `openbot-features-c` (`lib.rs:19`) and imported into
//! `rpc` with `use openbot_features_c::honest_400` (`rpc.rs:129`), so
//! it can reuse the dispatch helpers (`RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;

/// The single answer of every NEAR wallet route: 400 `invalid_request`.
/// In the spirit of the Bun `error.team.vaultUnsupported` message — this
/// server cannot open its Vault (here: its wallet) from here.
pub fn near_wallet_unavailable() -> RpcError {
    invalid_request("near wallet is unavailable on this host")
}

/// The single answer of both context-compaction routes: 400
/// `invalid_request`.
pub fn context_compact_unavailable() -> RpcError {
    invalid_request("context compaction is unavailable on this host")
}

/// The single answer of the host-key rotation route: 400
/// `invalid_request`.
pub fn host_key_rotation_unavailable() -> RpcError {
    invalid_request("host key rotation is unavailable on this host")
}

/// The single answer of the browser secret handoff route: 400
/// `invalid_request`. Same message as `respond-and-save` in
/// `secrets.rs`: no browser engine, no pending request to answer.
pub fn browser_secret_unavailable() -> RpcError {
    invalid_request("browser secrets are unavailable on this host")
}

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

    /// One `http.request` round-trip with a fresh requestId (the idempotency
    /// cache is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("honest-400-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(key, _)| key == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// Every route of one capability answers the same honest 400, whatever
    /// the body, and the capability is not announced.
    async fn assert_honest_400(ctx: &Ctx, capability: &str, paths: &[&str], message: &str) {
        for path in paths {
            // The body is never inspected: an empty object and garbage
            // both get the same honest 400.
            for body in [json!({}), json!("not an object")] {
                let frame = rpc_frame(ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(frame["error"]["message"], message, "{path} {body}: {frame}");
                assert!(
                    frame.get("result").is_none(),
                    "{path} {body} must not claim success: {frame}"
                );
            }
        }

        let frame = rpc_frame(ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            !capabilities.iter().any(|cap| cap == capability),
            "{capability} must stay unannounced: {frame}"
        );
    }

    /// `near-wallet-v1`: all 16 routes are an honest 400 (R3-A6).
    #[tokio::test]
    async fn near_wallet_routes_are_honest_400() {
        let dir = scratch("near-wallet-400");
        let ctx = ctx_for(&dir);
        assert_honest_400(
            &ctx,
            "near-wallet-v1",
            &[
                "/v1/admin/near-wallet/v1/status",
                "/v1/admin/near-wallet/v1/create",
                "/v1/admin/near-wallet/v1/set-budget",
                "/v1/admin/near-wallet/v1/set-agents",
                "/v1/admin/near-wallet/v1/renew-grant",
                "/v1/admin/near-wallet/v1/freeze",
                "/v1/admin/near-wallet/v1/unfreeze",
                "/v1/admin/near-wallet/v1/deposit",
                "/v1/admin/near-wallet/v1/save-rule",
                "/v1/admin/near-wallet/v1/remove-rule",
                "/v1/admin/near-wallet/v1/allow-payment",
                "/v1/admin/near-wallet/v1/cancel-signing",
                "/v1/admin/near-wallet/v1/check-backup",
                "/v1/admin/near-wallet/v1/disconnect",
                "/v1/admin/near-wallet/v1/signing-page",
                "/v1/admin/near-wallet/v1/signature",
            ],
            "near wallet is unavailable on this host",
        )
        .await;
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `context-compact-v1`: both routes are an honest 400 (R3-A7).
    #[tokio::test]
    async fn context_compact_routes_are_honest_400() {
        let dir = scratch("context-compact-400");
        let ctx = ctx_for(&dir);
        assert_honest_400(
            &ctx,
            "context-compact-v1",
            &[
                "/v1/agent-context/compact",
                "/v1/agent-context/compact-task",
            ],
            "context compaction is unavailable on this host",
        )
        .await;
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `host-key-rotation-v1`: the rotate route is an honest 400 (R3-A8).
    #[tokio::test]
    async fn host_key_rotation_route_is_honest_400() {
        let dir = scratch("host-key-rotation-400");
        let ctx = ctx_for(&dir);
        assert_honest_400(
            &ctx,
            "host-key-rotation-v1",
            &["/v1/admin/host/key/rotate"],
            "host key rotation is unavailable on this host",
        )
        .await;
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `browser-secret-handoff`: the respond route is an honest 400 (R3-A9).
    #[tokio::test]
    async fn browser_secret_handoff_route_is_honest_400() {
        let dir = scratch("browser-secret-400");
        let ctx = ctx_for(&dir);
        assert_honest_400(
            &ctx,
            "browser-secret-handoff",
            &["/v1/browser-secrets/respond"],
            "browser secrets are unavailable on this host",
        )
        .await;
        let _ = std::fs::remove_dir_all(&dir);
    }
}
