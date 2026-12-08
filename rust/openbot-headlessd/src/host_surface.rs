//! Host surface — miscellaneous routes the app probes, answered with
//! honest empty shapes because this host collects or configures none of
//! it.
//!
//! - `GET /v1/analytics` (63 probes): this host collects no analytics, so
//!   the honest answer is the minimal report the contract requires —
//!   empty date strings, null totals, zero counters and empty arrays.
//!   `{}` would throw "Invalid analytics rows" in the app decoder. The
//!   body is ignored (GETs from minimal clients often omit it).
//! - `POST /v1/host/personality` (5 probes): the stored response style
//!   (`{"responseStyle": "natural" | "classic"}`), defaulting to natural
//!   when nothing is stored; the admin update lives in `host_admin.rs` and
//!   writes the same section, so this route answers what was last set.
//!   `host-personality-v1` is announced (both of its routes are served).
//! - `POST /v1/client/focus` (2–3 probes): a fire-and-forget notice that
//!   the client focused/unfocused; the host takes no action on it, so the
//!   honest answer is the empty acknowledgement `{}`.
//!
//! `GET /v1/mcp-servers` used to live here as an empty shape; it now
//! serves the real list from `src/mcp_servers.rs`.
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer UI for data that can never appear. The routes exist
//! and are unit-tested so the contract shapes are pinned.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2.2):
//! `host-analytics-v1.ts` (full report),
//! `host-personality-v1.ts` (responseStyle), `focus-use-v1.ts` (empty).
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod host_surface` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use super::host_admin;
use super::*;

/// Codec-shaped answer: the minimal analytics report the contract
/// requires — no collection on this host, so empty dates, null totals,
/// zero counters and empty arrays. `{}` would throw "Invalid analytics
/// rows" in the app decoder.
pub(super) async fn analytics(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    Ok(empty_analytics_report())
}

/// Codec-shaped answer: the minimal per-agent analytics report — the
/// same empty report as the host one, plus the requested `agentId`
/// (the `analytics-v1` decoder requires it; the host decoder leaves it
/// optional). No collection on this host, so the report is empty for
/// every agent.
pub(super) async fn agent_analytics(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    let _ = ctx;
    let mut report = empty_analytics_report();
    report["agentId"] = json!(agent_id);
    Ok(report)
}

fn empty_analytics_report() -> Value {
    json!({
        "startDate": "",
        "endDate": "",
        "timeZone": "",
        "collectionStartedAt": "",
        "updatedAt": null,
        "totals": {
            "uncachedInput": null,
            "cachedInput": null,
            "cacheCreation": null,
            "output": null,
            "estimatedCostUsd": null,
            "processedTokens": 0,
            "sessions": 0,
            "userMessages": 0,
            "assistantMessages": 0,
            "turns": 0,
            "missingUsageTurns": 0,
            "unpricedRecords": 0,
            "incompleteRecords": 0,
        },
        "daily": [],
        "models": [],
        "agents": [],
        "providerDaily": [],
    })
}

/// Codec-shaped answer: the stored response style (default "natural").
pub(super) async fn personality(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("host personality body must be an object"));
    }
    Ok(host_admin::personality_snapshot(ctx))
}

/// Codec-shaped answer: the focus notice is acknowledged, no action taken.
pub(super) async fn client_focus(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("client focus body must be an object"));
    }
    Ok(json!({}))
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
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("host-surface-{}", new_uuid()),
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

    /// The minimal honest analytics report the contract requires (must
    /// match the handler): empty dates, null totals, zero counters and
    /// empty arrays.
    fn expected_analytics() -> Value {
        json!({
            "startDate": "",
            "endDate": "",
            "timeZone": "",
            "collectionStartedAt": "",
            "updatedAt": null,
            "totals": {
                "uncachedInput": null,
                "cachedInput": null,
                "cacheCreation": null,
                "output": null,
                "estimatedCostUsd": null,
                "processedTokens": 0,
                "sessions": 0,
                "userMessages": 0,
                "assistantMessages": 0,
                "turns": 0,
                "missingUsageTurns": 0,
                "unpricedRecords": 0,
                "incompleteRecords": 0,
            },
            "daily": [],
            "models": [],
            "agents": [],
            "providerDaily": [],
        })
    }

    #[tokio::test]
    async fn host_surface_answers_empty_shapes() {
        let dir = scratch("host-surface");
        let ctx = ctx_for(&dir);

        // GETs carry no body (the dispatcher passes null); POSTs take {}.
        let cases: [(&str, &str, Value, Value); 3] = [
            ("GET", "/v1/analytics", json!(null), expected_analytics()),
            (
                "POST",
                "/v1/host/personality",
                json!({}),
                json!({"responseStyle": "natural"}),
            ),
            ("POST", "/v1/client/focus", json!({}), json!({})),
        ];
        for (method, path, body, expected) in cases {
            let frame = rpc(&ctx, method, path, body).await;
            assert_eq!(
                result_body(&frame).clone(),
                expected,
                "{method} {path}: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn host_surface_posts_reject_malformed_body() {
        let dir = scratch("host-surface-400");
        let ctx = ctx_for(&dir);

        for path in ["/v1/host/personality", "/v1/client/focus"] {
            for body in [json!(null), json!([]), json!("x"), json!(7)] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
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
