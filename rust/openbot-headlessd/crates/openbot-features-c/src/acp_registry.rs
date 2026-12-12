//! ACP registry (`acp-registry-v1`): honest 400s, never announced.
//!
//! Wire contract: `packages/contracts/src/team-protocol/acp-registry-v1.ts`
//! (search/installed/status/install/cancel/remove).
//!
//! There is no registry engine on this host: no remote index to search, no
//! downloader to fetch a distribution (`binary`/`npx`/`uvx`), no installer
//! to register a custom agent, and no install state to report. Every route
//! of the family is therefore the same honest 400 — including the reads
//! (`search`/`installed`/`status`): answering an empty list would claim a
//! search ran against an index that does not exist, and answering
//! `installed: []` would claim an install store was consulted. The 400
//! mirrors `custom_agents::unavailable` and `provider_accounts::unavailable`:
//! the check comes before any body parsing, so no `registryId` is ever
//! acted on and no agent is ever installed.
//!
//! The capability is not announced: the app must not offer a registry
//! screen for a registry that cannot exist.
//!
//! Declared in `openbot-features-c` (`lib.rs`) and imported by `rpc.rs`,
//! so it can reuse the dispatch helpers (`Ctx`, `RpcError`,
//! `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
#[cfg(test)]
use serde_json::{json, Value};

/// The single answer of the six registry routes: 400 `invalid_request`.
/// The body is never inspected.
pub fn unavailable() -> RpcError {
    invalid_request("acp registry is unavailable on this host")
}

// ---------------------------------------------------------------------------
// Tests (no registry, no network, no agent installed)
// ---------------------------------------------------------------------------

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

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("acp-registry-{}", new_uuid()),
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

    /// (route, well-formed body) for every registry route. Bodies are
    /// JSON text, parsed per case.
    const CASES: [(&str, &str); 6] = [
        ("/v1/admin/acp-registry/search", r#"{"query": "codex"}"#),
        ("/v1/admin/acp-registry/installed", r#"{}"#),
        ("/v1/admin/acp-registry/status", r#"{}"#),
        (
            "/v1/admin/acp-registry/install",
            r#"{"registryId": "acp-agent", "customAgentId": "agent-1", "name": "Agent", "distribution": "binary"}"#,
        ),
        (
            "/v1/admin/acp-registry/cancel",
            r#"{"registryId": "acp-agent"}"#,
        ),
        (
            "/v1/admin/acp-registry/remove",
            r#"{"registryId": "acp-agent"}"#,
        ),
    ];

    /// All six registry routes are the same honest 400, whatever the body
    /// — empty, well-formed or garbage. No agent is installed, no search
    /// is claimed.
    #[tokio::test]
    async fn every_route_is_an_honest_400() {
        let dir = scratch("acp-registry-400");
        let ctx = ctx_for(&dir);

        for (path, well_formed) in CASES {
            let well_formed: Value = serde_json::from_str(well_formed).expect("case body is JSON");
            for body in [json!({}), well_formed, json!("not an object")] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(
                    frame["error"]["message"], "acp registry is unavailable on this host",
                    "{path} {body}: {frame}"
                );
                assert!(
                    frame.get("result").is_none(),
                    "{path} {body} must not claim success: {frame}"
                );
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The honest failure comes with no capability announcement: the app
    /// must not be told the host has an ACP registry.
    #[tokio::test]
    async fn compatibility_does_not_announce_acp_registry() {
        let dir = scratch("acp-registry-compat");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            !capabilities.iter().any(|c| c == "acp-registry-v1"),
            "must not announce acp-registry-v1: {frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
