//! Vault (`vault-v1`..`vault-v4`, `vault-import-v1`): the admin secret
//! store, answered as unavailable.
//!
//! Wire contracts: `packages/contracts/src/team-protocol/vault-v1.ts`
//! (`VAULT_ROUTES` / `VAULT_CODECS`), `vault-v2.ts`, `vault-v3.ts`,
//! `vault-v4.ts` and `vault-import-v1.ts` — five POST admin routes per
//! version (`/v1/admin/vault[/v2|/v3|/v4]/list|save|delete|reveal|reset`,
//! plus `codes` on v3/v4) and one import route
//! (`/v1/admin/vault/import`, `{csv}` → `{imported, skipped}`).
//!
//! The vault holds user secrets (logins, cards, contacts, API keys) and
//! the desktop encrypts it (`vault-store.ts` wraps the store in a cipher
//! envelope). This host has no encrypted store for it and no keystore to
//! hold the key (host-key-rotation-v1 is blocked on the keystore decision,
//! HA-5; the Bun headless host does not serve the vault at all —
//! `packages/server-headless/src/` has no vault reference). Storing
//! secrets in plaintext would repeat the plaintext-key problem the audit
//! (§5.9) flags, and an ad-hoc file key would be security theatre: every
//! agent runs as uid 0, so a 0600 key file protects nothing on this host.
//! So `list` answers the contract's honest unavailable state
//! (`{status: "unavailable", items: []}`) and every mutation answers an
//! honest 400, with the body never inspected (the service check comes
//! before any parse, as in `custom_agents.rs` and `host_update.rs`).
//! None of the vault capabilities is announced.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `POST /v1/admin/vault[/v2|/v3|/v4]/list`: the unavailable state —
// no vault store on this host, so no items and no status to report.
pub fn list() -> Value {
    json!({"status": "unavailable", "items": []})
}

/// The single answer of every vault mutation (`save`, `delete`,
/// `reveal`, `reset`, `codes`, `import`): 400 `invalid_request`. The
/// body is never inspected.
pub fn unavailable() -> RpcError {
    invalid_request("vault is unavailable on this host")
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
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
            "requestId": format!("vault-{}", new_uuid()),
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

    /// The list route answers the unavailable state with no items.
    #[tokio::test]
    async fn list_answers_unavailable() {
        let dir = scratch("vault-list");
        let ctx = ctx_for(&dir);

        for path in [
            "/v1/admin/vault/list",
            "/v1/admin/vault/v2/list",
            "/v1/admin/vault/v3/list",
            "/v1/admin/vault/v4/list",
        ] {
            let frame = rpc_frame(&ctx, "POST", path, json!({})).await;
            assert_eq!(frame["result"]["status"], 200, "{frame}");
            let body = &frame["result"]["body"];
            assert_eq!(body["status"], "unavailable", "{frame}");
            assert_eq!(body["items"], json!([]), "{frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Every mutation answers an honest 400, whatever the body.
    #[tokio::test]
    async fn mutations_answer_400() {
        let dir = scratch("vault-mutations");
        let ctx = ctx_for(&dir);

        for path in [
            "/v1/admin/vault/save",
            "/v1/admin/vault/delete",
            "/v1/admin/vault/reveal",
            "/v1/admin/vault/reset",
            "/v1/admin/vault/v2/save",
            "/v1/admin/vault/v3/codes",
            "/v1/admin/vault/v4/codes",
            "/v1/admin/vault/v4/reveal",
            "/v1/admin/vault/import",
        ] {
            let frame = rpc_frame(&ctx, "POST", path, json!({})).await;
            // An `Err(RpcError)` arm answers a top-level error frame, not
            // an HTTP-status result frame (see `custom_agents.rs`).
            assert_eq!(frame["error"]["status"], 400, "{frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(
                frame["error"]["message"], "vault is unavailable on this host",
                "{frame}"
            );
            assert!(
                frame.get("result").is_none(),
                "{path} must not claim success: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
