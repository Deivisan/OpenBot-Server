//! Admin list routes — probed by the app every sync burst, answered with
//! honest empty shapes because this host has no source for any of them —
//! except `messaging/overview`, which is an honest 400 (see below).
//!
//! (The local-servers list used to live here as an empty shape; it now
//! serves the stored registry from `src/host_files.rs`.)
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
//! - `POST /v1/admin/connectors/messaging/overview` (2–3 probes): same
//!   `connectors-v1` group and same Bun guard as the connector reads in
//!   `connectors.rs` (round 3, R3-B1 complement): this host has no
//!   connector subsystem, so the honest answer is 400
//!   `connectorsUnsupported`, checked before the body is ever read.
//! - `POST /v1/admin/password-managers/list` (1 probe): the vault is out
//!   of scope; there are no password managers on this host, so
//!   `{"managers": []}`.
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer admin UI for data that can never appear. The routes
//! exist and are unit-tested so the contract shapes are pinned.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2.2):
//! `skills-admin-v1.ts` (bare array),
//! `usage-credits-v1.ts` (accounts), `provider-accounts-v1.ts`
//! (providers/agents, limits), `connectors-v1.ts` (connections),
//! `password-managers-v1.ts` (managers).
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod admin_lists` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

/// Codec-shaped answer: the usage credits — none tracked on this host.
pub async fn usage_credits(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "usage credits")?;
    Ok(json!({"accounts": []}))
}

/// Codec-shaped answer: the provider accounts — never exposed to the app
/// (see the module header). Both contract lists are empty.
pub async fn provider_accounts(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider accounts")?;
    Ok(json!({"providers": [], "agents": []}))
}

/// Codec-shaped answer: per-account usage — not exposed (see the module
/// header).
pub async fn provider_usage(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider usage")?;
    Ok(json!({"limits": []}))
}

/// The messaging connections — no connector subsystem on this host, so
/// the honest answer is the Bun guard's 400 `connectorsUnsupported`
/// (round 3, R3-B1 complement: same `connectors-v1` group and guard as
/// the connector reads in `connectors.rs`). The subsystem check comes
/// before any parse: the body is never read.
pub async fn messaging_overview(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    let _ = body;
    Err(crate::connectors::connectors_unavailable())
}

/// Codec-shaped answer: the password managers — none on this host.
pub async fn password_managers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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

    /// (route, expected honest-empty body) for every 200 route in this
    /// module. `messaging/overview` is not here: it is an honest 400
    /// (see `messaging_overview_answers_honest_400`).
    const CASES: [(&str, &str); 5] = [
        ("/v1/admin/skills/list", r#"[]"#),
        ("/v1/usage-credits/list", r#"{"accounts": []}"#),
        (
            "/v1/admin/providers/accounts/list",
            r#"{"providers": [], "agents": []}"#,
        ),
        ("/v1/admin/providers/accounts/usage", r#"{"limits": []}"#),
        ("/v1/admin/password-managers/list", r#"{"managers": []}"#),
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
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `messaging/overview` is the same `connectors-v1` read as the ones
    /// in `connectors.rs` (round 3, R3-B1 complement): no connector
    /// subsystem on this host, so it is an honest 400 — checked before
    /// the body is ever read, so a well-formed body, a malformed one,
    /// and a body carrying a token all get the same answer.
    #[tokio::test]
    async fn messaging_overview_answers_honest_400() {
        let dir = scratch("admin-lists-messaging-overview-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!({}),
            json!({"platform": "discord"}),
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({"token": "token"}),
        ] {
            let frame = rpc(
                &ctx,
                "/v1/admin/connectors/messaging/overview",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(
                frame["error"]["message"], "connectors are unavailable on this host",
                "{body}: {frame}"
            );
            assert!(
                frame.get("result").is_none(),
                "{body} must not claim success: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
