//! Admin list routes — probed by the app every sync burst, answered with
//! honest empty shapes because this host has no source for any of them.
//!
//! - `POST /v1/admin/host/local-servers` (63 probes): the local servers
//!   this host knows about. It tracks none — this host is the only server
//!   it serves — so the honest answer is `{"servers": [], "limit": 5}`
//!   (`LOCAL_SERVER_LIMIT = 5`).
//! - `POST /v1/admin/skills/list` (14 probes): skills admin is out of
//!   scope by decision (ROADMAP P2); there is no skill store to list. The
//!   contract answers a bare array, so the honest answer is `[]`.
//! - `POST /v1/usage-credits/list` (7 probes): this host tracks no usage
//!   credits, so `{"accounts": []}`.
//! - `POST /v1/admin/providers/accounts/list` (7 probes): provider
//!   accounts live in the service user's `opencode.json` and must never
//!   travel to the app (keys never leave the host). Listing them would
//!   leak credentials, so the honest answer is the contract shape with
//!   both lists empty: `{"providers": [], "agents": []}`.
//! - `POST /v1/admin/providers/accounts/usage` (7 probes): same reason —
//!   no per-account usage is exposed, so `{"limits": []}`.
//! - `POST /v1/admin/connectors/messaging/overview` (2–3 probes):
//!   channels/connectors are out of scope; there are no messaging
//!   connectors on this host, so `{"connections": []}`. The request
//!   carries `platform`; this host only checks the body is an object.
//! - `POST /v1/admin/password-managers/list` (1 probe): the vault is out
//!   of scope; there are no password managers on this host, so
//!   `{"managers": []}`.
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer admin UI for data that can never appear. The routes
//! exist and are unit-tested so the contract shapes are pinned.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2.2):
//! `local-servers-v1.ts` (limit), `skills-admin-v1.ts` (bare array),
//! `usage-credits-v1.ts` (accounts), `provider-accounts-v1.ts`
//! (providers/agents, limits), `connectors-v1.ts` (connections),
//! `password-managers-v1.ts` (managers).
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod admin_lists` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use super::*;

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

/// Codec-shaped answer: the local servers this host knows — none — plus
/// the contract's `limit` (5).
pub(super) async fn local_servers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "local servers")?;
    Ok(json!({"servers": [], "limit": 5}))
}

/// Codec-shaped answer: the skills — none (no skill store on this host).
/// The contract answers a bare array, not an envelope object.
pub(super) async fn skills_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "skills list")?;
    Ok(json!([]))
}

/// Codec-shaped answer: the usage credits — none tracked on this host.
pub(super) async fn usage_credits(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "usage credits")?;
    Ok(json!({"accounts": []}))
}

/// Codec-shaped answer: the provider accounts — never exposed to the app
/// (see the module header). Both contract lists are empty.
pub(super) async fn provider_accounts(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider accounts")?;
    Ok(json!({"providers": [], "agents": []}))
}

/// Codec-shaped answer: per-account usage — not exposed (see the module
/// header).
pub(super) async fn provider_usage(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider usage")?;
    Ok(json!({"limits": []}))
}

/// Codec-shaped answer: the messaging connections — none on this host.
pub(super) async fn messaging_overview(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "messaging overview")?;
    Ok(json!({"connections": []}))
}

/// Codec-shaped answer: the password managers — none on this host.
pub(super) async fn password_managers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "password managers")?;
    Ok(json!({"managers": []}))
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
            "requestId": format!("admin-lists-{}", new_uuid()),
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

    /// (route, expected honest-empty body) for every route in this module.
    const CASES: [(&str, &str); 7] = [
        (
            "/v1/admin/host/local-servers",
            r#"{"servers": [], "limit": 5}"#,
        ),
        ("/v1/admin/skills/list", r#"[]"#),
        ("/v1/usage-credits/list", r#"{"accounts": []}"#),
        (
            "/v1/admin/providers/accounts/list",
            r#"{"providers": [], "agents": []}"#,
        ),
        (
            "/v1/admin/providers/accounts/usage",
            r#"{"limits": []}"#,
        ),
        (
            "/v1/admin/connectors/messaging/overview",
            r#"{"connections": []}"#,
        ),
        (
            "/v1/admin/password-managers/list",
            r#"{"managers": []}"#,
        ),
    ];

    #[tokio::test]
    async fn admin_lists_answer_empty_shapes() {
        let dir = scratch("admin-lists");
        let ctx = ctx_for(&dir);

        for (path, expected) in CASES {
            let frame = rpc(&ctx, path, json!({})).await;
            let expected: Value = serde_json::from_str(expected).expect("case is JSON");
            assert_eq!(result_body(&frame).clone(), expected, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn admin_lists_reject_malformed_body() {
        let dir = scratch("admin-lists-400");
        let ctx = ctx_for(&dir);

        for (path, _) in CASES {
            for body in [json!(null), json!([]), json!("x"), json!(7)] {
                let frame = rpc(&ctx, path, body.clone()).await;
                assert_eq!(frame["error"]["code"], "invalid_request", "{path} {body}: {frame}");
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
