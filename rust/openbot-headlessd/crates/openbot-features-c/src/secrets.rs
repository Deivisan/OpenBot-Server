//! Secret flows this host cannot serve: password-manager connect/cancel/
//! disconnect, routine webhook secrets, and the browser secret vault.
//!
//! Wire contracts:
//! - `password-managers-v1.ts` (`PASSWORD_MANAGERS_ROUTES` /
//!   `PASSWORD_MANAGERS_CODECS`): `list` (already served as the honest
//!   empty `{"managers": []}` by `admin_lists.rs`), `connect`, `cancel`
//!   and `disconnect`. A connect needs a password-manager integration
//!   (1Password, Bitwarden) this host has none of, and the browser
//!   method needs a browser it does not have.
//! - `webhook-agent-secret-v1.ts` and `webhook-sender-secret-v1.ts`:
//!   `give-secret-to-agent` and `set-secret` for routine webhooks
//!   (`route-events.ts` on the desktop). This host stores no webhook
//!   routines (`routine_recovery.rs`: "webhook routines are not stored
//!   on this host"), so there is no routine to give a secret to or set
//!   one on.
//! - `browser-secret-vault-v1.ts`: `respond-and-save`, the browser's
//!   secret vault. This host has no browser engine, so there is no
//!   secret request to answer.
//!
//! Every route answers an honest 400, with the body never inspected (the
//! service check comes before any parse, as in `custom_agents.rs`).
//! None of these capabilities is announced.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;

/// The single answer of the password-manager flows (`connect`, `cancel`,
/// `disconnect`): 400 `invalid_request`.
pub fn password_managers_unavailable() -> RpcError {
    invalid_request("password managers are unavailable on this host")
}

/// The single answer of the routine webhook secrets (`give-secret-to-agent`,
/// `set-secret`): 400 `invalid_request`.
pub fn webhook_unavailable() -> RpcError {
    invalid_request("webhook routines are not stored on this host")
}

/// The single answer of the browser secret vault (`respond-and-save`):
/// 400 `invalid_request`.
pub fn browser_vault_unavailable() -> RpcError {
    invalid_request("browser secrets are unavailable on this host")
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use serde_json::{json, Value};
    use std::{
        path::{Path, PathBuf},
        sync::Arc,
    };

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
            "requestId": format!("secrets-{}", new_uuid()),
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

    /// Every secret flow answers an honest 400, whatever the body.
    #[tokio::test]
    async fn secret_flows_answer_400() {
        let dir = scratch("secrets-400");
        let ctx = ctx_for(&dir);

        let cases: [(&str, &str); 6] = [
            (
                "/v1/admin/password-managers/connect",
                "password managers are unavailable on this host",
            ),
            (
                "/v1/admin/password-managers/cancel",
                "password managers are unavailable on this host",
            ),
            (
                "/v1/admin/password-managers/disconnect",
                "password managers are unavailable on this host",
            ),
            (
                "/v1/admin/events/routines/give-secret-to-agent",
                "webhook routines are not stored on this host",
            ),
            (
                "/v1/admin/events/routines/set-secret",
                "webhook routines are not stored on this host",
            ),
            (
                "/v1/browser-secrets/respond-and-save",
                "browser secrets are unavailable on this host",
            ),
        ];
        for (path, message) in cases {
            let frame = rpc_frame(&ctx, "POST", path, json!({})).await;
            // An `Err(RpcError)` arm answers a top-level error frame, not
            // an HTTP-status result frame (see `custom_agents.rs`).
            assert_eq!(frame["error"]["status"], 400, "{frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["message"], message, "{frame}");
            assert!(
                frame.get("result").is_none(),
                "{path} must not claim success: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
