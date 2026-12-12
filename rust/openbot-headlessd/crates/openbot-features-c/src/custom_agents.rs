//! Custom agents (`custom-agents-v1`): an honest 400, not a fake store.
//!
//! Wire contract: `packages/contracts/src/team-protocol/custom-agents-v1.ts`
//! (`CUSTOM_AGENTS_ROUTES` / `CUSTOM_AGENTS_CODECS`) — three POST admin
//! routes, `/v1/admin/custom-agents/list`, `/save` and `/delete`.
//!
//! This host has no custom-agent spawner: agents are whatever the ACP
//! backend exposes, and nothing here can read, add or remove a user-defined
//! agent entry. The Bun team API answers exactly the same way when its
//! custom-agent service is missing: `routeCustomAgents` checks
//! `admin.customAgents` / the capability *before* parsing the body and throws
//! `400` (`customAgentsUnavailable`). So this module mirrors that: every
//! route is a `400 invalid_request` regardless of the body, and the
//! capability is **not** announced in `/v1/compatibility`. A 200 with an
//! empty list (or an echo of the request) would claim a store that does not
//! exist and would make the app hide the real failure.
//!
//! Module of the `openbot-features-c` crate; it reuses `RpcError` and
//! `invalid_request`.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;

/// The single answer of the three routes: 400 `invalid_request`, with the
/// Bun `error.provider.customAgentsUnavailable` message. The body is never
/// inspected, matching `routeCustomAgents` (the service check comes before
/// `readJson`).
pub fn unavailable() -> RpcError {
    invalid_request("custom agents are unavailable on this host")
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
            "requestId": format!("custom-agents-{}", new_uuid()),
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

    /// All three routes are a 400 with the same message, whatever the body —
    /// empty, garbage or a well-formed save/delete payload.
    #[tokio::test]
    async fn every_route_is_an_honest_400() {
        let dir = scratch("custom-agents-400");
        let ctx = ctx_for(&dir);

        for path in [
            "/v1/admin/custom-agents/list",
            "/v1/admin/custom-agents/save",
            "/v1/admin/custom-agents/delete",
        ] {
            for body in [
                json!({}),
                json!({"id": 42, "name": ["x"], "command": 7, "args": "nope"}),
                json!("not an object"),
            ] {
                let frame = rpc_frame(&ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(
                    frame["error"]["message"], "custom agents are unavailable on this host",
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
    /// must not be told the host can do custom agents.
    #[tokio::test]
    async fn compatibility_does_not_announce_custom_agents() {
        let dir = scratch("custom-agents-compat");
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            !capabilities.iter().any(|cap| cap == "custom-agents-v1"),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
