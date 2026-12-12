//! Provider accounts (`provider-accounts-v1` and satellites): honest empty
//! reads and honest 400s, never announced.
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` —
//! `provider-accounts-v1.ts` (list/usage/sign-in/rename/remove/agent),
//! `provider-account-code-v1.ts` (code start/submit/status/cancel),
//! `provider-account-keys-v1.ts` (key connect),
//! `provider-account-models-v1.ts` (models),
//! `provider-account-pool-v1.ts` (pool list/update),
//! `provider-account-pool-strategy-v1.ts` (strategy list/update),
//! `provider-account-relay-v1.ts` / `provider-account-relay-v2.ts`
//! (sign-in-relay start), `provider-usage-reset-v1.ts` (usage-reset
//! list/consume).
//!
//! This host has no provider accounts: the only provider runtime on the
//! device is opencode, which authenticates with an API key, not an OAuth
//! account. The account list is empty by construction, not by missing
//! implementation — so the reads answer the contract's empty shape and the
//! flows that need an account answer 400. No capability of this family is
//! announced: the app must not offer account screens for accounts that
//! cannot exist.
//!
//! `list` and `usage` already live in `src/admin_lists.rs` (same shapes,
//! reviewed by the routes-400 lanes); this module holds the other 20
//! routes of the family.
//!
//! The 400 mirrors `custom_agents::unavailable`: the account service does
//! not exist on this host, so the check comes before any body parsing and
//! every flow route is the same 400 whatever the body — including
//! `key/connect`, whose key is never read, stored or logged.
//!
//! The same closure covers the sign-in relay family
//! (`sign-in-relay-v1.ts`, `sign-in-relay-deep-link-v1.ts`,
//! `provider-sign-in-relay-v2.ts`), the host sign-in family
//! (`provider-host-sign-in-v1.ts`) and provider sign-out
//! (`provider-sign-out-v1.ts`): all of them need an OAuth/browser engine
//! — a relay callback listener, a browser tab, or a provider session —
//! that a headless host has none of. No flow id, authorize URL, token or
//! session is ever invented: a relay that cannot run is a 400, not a
//! fake `started` shape.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `utf16_len_ok`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Contract bound (`provider-accounts-v1.ts`): provider ids are strings of
/// at most 64 UTF-16 units.
const PROVIDER_LIMIT: usize = 64;

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

/// Codec-shaped answer: the models per account — no accounts, so no
/// providers in the list.
pub async fn models(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider account models")?;
    Ok(json!({"providers": []}))
}

/// Codec-shaped answer: the account pools — no accounts, so no pools.
pub async fn pool_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider account pool")?;
    Ok(json!({"pools": []}))
}

/// Codec-shaped answer: the pool strategies — no accounts, so none.
pub async fn pool_strategy_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider account pool strategy")?;
    Ok(json!({"strategies": []}))
}

/// Codec-shaped answer: the usage-reset accounts for one provider — no
/// accounts, so the list is empty. The contract requires `provider`.
pub async fn usage_reset_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider usage reset list")?;
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("provider usage reset list requires a provider"))?;
    if !utf16_len_ok(provider, PROVIDER_LIMIT) {
        return Err(invalid_request("provider is too long"));
    }
    Ok(json!({"accounts": []}))
}

/// The single answer of the sixteen flow routes: 400 `invalid_request`.
/// The body is never inspected, matching `custom_agents::unavailable`
/// (the service check comes before any body parsing).
pub fn unavailable() -> RpcError {
    invalid_request("provider accounts are unavailable on this host")
}

/// Honest 400 for the sign-in relay routes (`sign-in-relay-v1`,
/// `sign-in-relay-deep-link-v1`, `provider-sign-in-relay-v2`): starting a
/// relay flow needs a relay engine — a callback listener to receive the
/// OAuth redirect, a browser to show the authorize URL, and a flow store
/// to track `flowId` — none of which exists on this headless host. The
/// body is never inspected, so no `flowId` or `authorizeUrl` is invented.
pub fn sign_in_relay_unavailable() -> RpcError {
    invalid_request("sign-in relay is unavailable on this host")
}

/// Honest 400 for the provider host sign-in routes
/// (`provider-host-sign-in-v1`): the flow opens a browser tab on the host
/// machine for the provider (antigravity) login; a headless host has no
/// browser tab to open. The body is never inspected.
pub fn host_sign_in_unavailable() -> RpcError {
    invalid_request("provider host sign-in is unavailable on this host")
}

/// Honest 400 for provider sign-out (`provider-sign-out-v1`): signing out
/// needs a provider session to end, and this host holds no provider
/// sessions — the only provider runtime is opencode with an API key, not
/// an OAuth account. The body is never inspected.
pub fn sign_out_unavailable() -> RpcError {
    invalid_request("provider sign-out is unavailable on this host")
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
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
            "requestId": format!("provider-accounts-{}", new_uuid()),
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

    /// (route, request body, expected honest-empty body) for the reads.
    /// Bodies are JSON text, parsed per case like `admin_lists.rs`.
    const READ_CASES: [(&str, &str, &str); 4] = [
        (
            "/v1/admin/providers/accounts/models",
            "{}",
            r#"{"providers": []}"#,
        ),
        (
            "/v1/admin/providers/accounts/pool",
            "{}",
            r#"{"pools": []}"#,
        ),
        (
            "/v1/admin/providers/accounts/pool/strategy",
            "{}",
            r#"{"strategies": []}"#,
        ),
        (
            "/v1/admin/providers/usage-reset/list",
            r#"{"provider": "opencode"}"#,
            r#"{"accounts": []}"#,
        ),
    ];

    #[tokio::test]
    async fn reads_answer_contract_empty_shapes() {
        let dir = scratch("provider-accounts-reads");
        let ctx = ctx_for(&dir);

        for (path, body, expected) in READ_CASES {
            let body: Value = serde_json::from_str(body).expect("case body is JSON");
            let frame = rpc(&ctx, "POST", path, body).await;
            let expected: Value = serde_json::from_str(expected).expect("case is JSON");
            assert_eq!(result_body(&frame).clone(), expected, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn reads_reject_malformed_body() {
        let dir = scratch("provider-accounts-reads-400");
        let ctx = ctx_for(&dir);

        for (path, _, _) in READ_CASES {
            for body in [json!(null), json!([]), json!("x"), json!(7)] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
            }
        }

        // `usage-reset/list` requires a provider string of at most 64
        // UTF-16 units (contract `string(64)`).
        let list = "/v1/admin/providers/usage-reset/list";
        for body in [
            json!({}),
            json!({"provider": 7}),
            json!({"provider": "o".repeat(65)}),
            // 33 emoji are 66 UTF-16 units — over the limit.
            json!({"provider": "\u{1F600}".repeat(33)}),
        ] {
            let frame = rpc(&ctx, "POST", list, body.clone()).await;
            assert_eq!(
                frame["error"]["code"], "invalid_request",
                "{list} {body}: {frame}"
            );
            assert_eq!(frame["error"]["status"], 400, "{list} {body}: {frame}");
        }
        // The boundary holds: 64 units, ASCII or 32 emoji, are accepted.
        for provider in ["o".repeat(64), "\u{1F600}".repeat(32)] {
            let frame = rpc(&ctx, "POST", list, json!({"provider": provider})).await;
            assert_eq!(
                result_body(&frame).clone(),
                json!({"accounts": []}),
                "{list}: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// (route, well-formed body) for every flow route: sign-in, code, key
    /// connect, pool update, relay start, usage-reset consume. Bodies are
    /// JSON text, parsed per case.
    const FLOW_CASES: [(&str, &str); 16] = [
        (
            "/v1/admin/providers/accounts/sign-in/start",
            r#"{"provider": "codex", "accountId": null}"#,
        ),
        (
            "/v1/admin/providers/accounts/sign-in/status",
            r#"{"provider": "codex"}"#,
        ),
        (
            "/v1/admin/providers/accounts/sign-in/cancel",
            r#"{"provider": "codex"}"#,
        ),
        (
            "/v1/admin/providers/accounts/rename",
            r#"{"provider": "codex", "accountId": "default", "label": "Work"}"#,
        ),
        (
            "/v1/admin/providers/accounts/remove",
            r#"{"provider": "codex", "accountId": "default"}"#,
        ),
        (
            "/v1/admin/providers/accounts/agent",
            r#"{"agentId": "00000000-0000-0000-0000-000000000000", "accountId": null}"#,
        ),
        (
            "/v1/admin/providers/accounts/code/start",
            r#"{"provider": "codex", "accountId": null}"#,
        ),
        (
            "/v1/admin/providers/accounts/code/submit",
            r#"{"provider": "codex", "accountId": "default", "code": "1234-5678"}"#,
        ),
        (
            "/v1/admin/providers/accounts/code/status",
            r#"{"provider": "codex", "accountId": "default"}"#,
        ),
        (
            "/v1/admin/providers/accounts/code/cancel",
            r#"{"provider": "codex", "accountId": "default"}"#,
        ),
        (
            "/v1/admin/providers/accounts/key/connect",
            r#"{"provider": "opencode", "accountId": null, "key": "x"}"#,
        ),
        (
            "/v1/admin/providers/accounts/pool/update",
            r#"{"provider": "codex", "enabled": true, "leftOut": []}"#,
        ),
        (
            "/v1/admin/providers/accounts/pool/strategy/update",
            r#"{"provider": "codex", "strategy": "round-robin"}"#,
        ),
        (
            "/v1/admin/sign-in-relay/provider-account/start",
            r#"{"provider": "codex", "accountId": null}"#,
        ),
        (
            "/v1/admin/sign-in-relay/provider-account/v2/start",
            r#"{"provider": "antigravity", "accountId": null}"#,
        ),
        (
            "/v1/admin/providers/usage-reset/consume",
            r#"{"provider": "codex", "accountId": "default"}"#,
        ),
    ];

    /// All sixteen flow routes are the same honest 400, whatever the body —
    /// empty, well-formed or garbage.
    #[tokio::test]
    async fn every_flow_route_is_an_honest_400() {
        let dir = scratch("provider-accounts-400");
        let ctx = ctx_for(&dir);

        for (path, well_formed) in FLOW_CASES {
            let well_formed: Value = serde_json::from_str(well_formed).expect("case body is JSON");
            for body in [json!({}), well_formed, json!("not an object")] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(
                    frame["error"]["message"], "provider accounts are unavailable on this host",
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

    /// (method, route, well-formed body) for the sign-in relay routes
    /// (`sign-in-relay-v1`, `sign-in-relay-deep-link-v1`,
    /// `provider-sign-in-relay-v2`). The deep-link start is listed as
    /// ANY in the contract inventory: a deep link arrives as a GET from
    /// the OS, while the app would POST like the sibling start — both
    /// methods are the same honest 400. Bodies are JSON text, parsed per
    /// case; the MCP config is the contract's full 11-field shape.
    const RELAY_CASES: [(&str, &str, &str); 9] = [
        (
            "POST",
            "/v1/admin/sign-in-relay/mcp/start",
            r#"{"config": {"id": "srv-a", "name": "Server A", "transport": "stdio", "enabled": true, "command": "/bin/true", "args": [], "env": [], "envPassthrough": [], "workingDirectory": "", "url": "", "headers": []}}"#,
        ),
        (
            "POST",
            "/v1/admin/sign-in-relay/provider/start",
            r#"{"provider": "codex"}"#,
        ),
        (
            "POST",
            "/v1/admin/sign-in-relay/link/start",
            r#"{"agentId": "agent-1", "url": "https://example.invalid/cb"}"#,
        ),
        (
            "POST",
            "/v1/admin/sign-in-relay/status",
            r#"{"flowId": "flow-1"}"#,
        ),
        (
            "POST",
            "/v1/admin/sign-in-relay/complete",
            r#"{"flowId": "flow-1", "query": "code=abc&state=flow-1"}"#,
        ),
        (
            "POST",
            "/v1/admin/sign-in-relay/cancel",
            r#"{"flowId": "flow-1"}"#,
        ),
        (
            "GET",
            "/v1/admin/sign-in-relay/mcp/start-deep-link",
            r#"{"config": {"id": "srv-a", "name": "Server A", "transport": "stdio", "enabled": true, "command": "/bin/true", "args": [], "env": [], "envPassthrough": [], "workingDirectory": "", "url": "", "headers": []}}"#,
        ),
        (
            "POST",
            "/v1/admin/sign-in-relay/mcp/start-deep-link",
            r#"{"config": {"id": "srv-a", "name": "Server A", "transport": "stdio", "enabled": true, "command": "/bin/true", "args": [], "env": [], "envPassthrough": [], "workingDirectory": "", "url": "", "headers": []}}"#,
        ),
        (
            "POST",
            "/v1/admin/sign-in-relay/provider/v2/start",
            r#"{"provider": "devin"}"#,
        ),
    ];

    /// All eight relay routes (nine method/route pairs) are the same
    /// honest 400, whatever the body — no flow id or authorize URL is
    /// ever invented.
    #[tokio::test]
    async fn sign_in_relay_routes_are_an_honest_400() {
        let dir = scratch("provider-accounts-relay-400");
        let ctx = ctx_for(&dir);

        for (method, path, well_formed) in RELAY_CASES {
            let well_formed: Value = serde_json::from_str(well_formed).expect("case body is JSON");
            for body in [json!({}), well_formed, json!("not an object")] {
                let frame = rpc(&ctx, method, path, body.clone()).await;
                assert_eq!(
                    frame["error"]["status"], 400,
                    "{method} {path} {body}: {frame}"
                );
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{method} {path} {body}: {frame}"
                );
                assert_eq!(
                    frame["error"]["message"], "sign-in relay is unavailable on this host",
                    "{method} {path} {body}: {frame}"
                );
                assert!(
                    frame.get("result").is_none(),
                    "{method} {path} {body} must not claim success: {frame}"
                );
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// (route, well-formed body) for the provider host sign-in routes
    /// (`provider-host-sign-in-v1`): the contract's only provider is
    /// `antigravity`.
    const HOST_SIGN_IN_CASES: [(&str, &str); 3] = [
        (
            "/v1/admin/providers/host-sign-in/start",
            r#"{"provider": "antigravity"}"#,
        ),
        (
            "/v1/admin/providers/host-sign-in/status",
            r#"{"provider": "antigravity"}"#,
        ),
        (
            "/v1/admin/providers/host-sign-in/cancel",
            r#"{"provider": "antigravity"}"#,
        ),
    ];

    /// All three host sign-in routes are the same honest 400 — there is
    /// no browser tab on this host to open for the provider login.
    #[tokio::test]
    async fn provider_host_sign_in_routes_are_an_honest_400() {
        let dir = scratch("provider-host-sign-in-400");
        let ctx = ctx_for(&dir);

        for (path, well_formed) in HOST_SIGN_IN_CASES {
            let well_formed: Value = serde_json::from_str(well_formed).expect("case body is JSON");
            for body in [json!({}), well_formed, json!("not an object")] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(
                    frame["error"]["message"], "provider host sign-in is unavailable on this host",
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

    /// Provider sign-out (`provider-sign-out-v1`) is an honest 400 too:
    /// there is no provider session on this host to end.
    #[tokio::test]
    async fn provider_sign_out_is_an_honest_400() {
        let dir = scratch("provider-sign-out-400");
        let ctx = ctx_for(&dir);

        let path = "/v1/admin/providers/sign-out";
        for body in [
            json!({}),
            json!({"provider": "opencode"}),
            json!("not an object"),
        ] {
            let frame = rpc(&ctx, "POST", path, body.clone()).await;
            assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
            assert_eq!(
                frame["error"]["code"], "invalid_request",
                "{path} {body}: {frame}"
            );
            assert_eq!(
                frame["error"]["message"], "provider sign-out is unavailable on this host",
                "{path} {body}: {frame}"
            );
            assert!(
                frame.get("result").is_none(),
                "{path} {body} must not claim success: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The honest failure comes with no capability announcement: the app
    /// must not be told the host can do provider accounts.
    #[tokio::test]
    async fn compatibility_does_not_announce_provider_accounts() {
        let dir = scratch("provider-accounts-compat");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        for cap in [
            "provider-accounts-v1",
            "provider-account-code-v1",
            "provider-account-keys-v1",
            "provider-account-api-keys-v1",
            "provider-account-models-v1",
            "provider-account-pool-v1",
            "provider-account-pool-strategy-v1",
            "provider-account-relay-v1",
            "provider-account-relay-v2",
            "provider-usage-reset-v1",
            "sign-in-relay-v1",
            "sign-in-relay-deep-link-v1",
            "provider-sign-in-relay-v2",
            "provider-host-sign-in-v1",
            "provider-sign-out-v1",
        ] {
            assert!(
                !capabilities.iter().any(|c| c == cap),
                "must not announce {cap}: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
