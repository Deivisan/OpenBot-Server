//! Connector status and admin surfaces — `POST /v1/admin/connectors/*`.
//!
//! Channels/connectors are out of scope for this host (ROADMAP P2): there
//! is no WhatsApp, GitHub, Slack/Discord/Telegram, 1Password or Bitwarden
//! connector here, so every status probe is honestly disconnected. The
//! probes are rare (1x each in the 2026-12-08 measurement) but the client
//! retries them, so answering in contract shape keeps the sync burst quiet.
//!
//! WhatsApp has no `status` route: the app probes link state instead
//! (`POST /v1/admin/connectors/whatsapp/link/state`), answered with the
//! idle shape (`{"status": "idle", ...}`).
//!
//! Two honest answers, split by whether the route needs an engine:
//!
//! * Reads whose true answer on a host with no connector configured is
//!   the empty shape (`overview`, `groups`, the per-number lists,
//!   `github/repositories`, `discord/access`, `discord/roles`) answer
//!   200 in contract shape. No engine is needed to know nothing is
//!   connected.
//! * Every flow/mutation (`link/start`, `connect`, `disconnect`,
//!   `reconnect`, `enabled`, `orchestrator`, sender/request/own-number
//!   writes, the per-number `update`s, `access/update`) refuses with an
//!   honest 400 from the per-connector `*_unavailable()` below: there is
//!   no WhatsApp link engine (no QR/pairing), no GitHub OAuth flow, no
//!   messaging bot token, no Discord guild access and no vault access to
//!   run them against. The Bun headless host has no connector code at
//!   all (`packages/server-headless/src` has no `connectors` match), so
//!   it refuses these too; the desktop server implements them for real.
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer connector UI for connectors that can never
//! connect. The routes exist and are unit-tested so the contract shapes
//! are pinned.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2.4):
//! `connectors-v1.ts` (github status, repositories, messaging),
//! `onepassword-connector-v1.ts`, `bitwarden-connector-v1.ts`,
//! `whatsapp-connector-v1.ts` (overview, linkState, groups),
//! `whatsapp-every-message-v1.ts`, `whatsapp-read-only-v1.ts`,
//! `whatsapp-status-reactions-v1.ts`, `whatsapp-working-message-v1.ts`,
//! `discord-access-v1.ts`.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod connectors` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Codec-shaped answer: the named connector is not configured on this
/// host, so the contract's disconnected shape for that connector.
pub async fn status(ctx: &Ctx, body: &Value, name: &str) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("connector status body must be an object"));
    }
    match name {
        "github" => Ok(json!({
            "available": false,
            "state": "disconnected",
            "login": null,
            "avatarUrl": null,
            "userCode": null,
            "verificationUri": null,
            "error": null,
            "installUrl": null,
            "revokeUrl": null,
        })),
        "onepassword" => Ok(json!({
            "state": "disconnected",
            "vaultNames": [],
            "loginCount": null,
            "error": null,
        })),
        "bitwarden" => Ok(json!({
            "state": "disconnected",
            "serverUrl": null,
            "error": null,
        })),
        _ => Err(invalid_request("unknown connector")),
    }
}

/// Codec-shaped answer: WhatsApp link state — no link on this host, so
/// the idle shape. WhatsApp has no `status` route; the app probes
/// `link/state` instead.
pub async fn link_state(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request(
            "whatsapp link state body must be an object",
        ));
    }
    Ok(json!({
        "status": "idle",
        "qr": null,
        "code": null,
        "workspaceId": null,
        "error": null,
    }))
}

/// WhatsApp is unavailable on this host: no WhatsApp link engine — no
/// QR/pairing flow, no linked account, no group/sender store — so no
/// link, connect, disconnect, reconnect, enable, orchestrator, sender,
/// request-answer or own-number flow can run.
pub fn whatsapp_unavailable() -> RpcError {
    invalid_request("whatsapp connector is unavailable on this host")
}

/// GitHub is unavailable on this host: no GitHub OAuth/app flow, so no
/// connect, cancel or disconnect can run.
pub fn github_unavailable() -> RpcError {
    invalid_request("github connector is unavailable on this host")
}

/// Messaging connectors (Slack/Discord/Telegram) are unavailable on this
/// host: no bot token or install flow, so no connect, complete,
/// disconnect, reconnect, enable or orchestrator flow can run.
pub fn messaging_unavailable() -> RpcError {
    invalid_request("messaging connector is unavailable on this host")
}

/// Discord access is unavailable on this host: no Discord guild
/// connection, so no allowed-role update can run.
pub fn discord_unavailable() -> RpcError {
    invalid_request("discord connector is unavailable on this host")
}

/// Bitwarden is unavailable on this host: no Bitwarden API client or
/// vault session, so no connect or disconnect can run. Credentials are
/// never stored: the request body is rejected before any field is read.
pub fn bitwarden_unavailable() -> RpcError {
    invalid_request("bitwarden connector is unavailable on this host")
}

/// 1Password is unavailable on this host: no 1Password API client or
/// vault session, so no connect or disconnect can run. The token is
/// never stored: the request body is rejected before any field is read.
pub fn onepassword_unavailable() -> RpcError {
    invalid_request("onepassword connector is unavailable on this host")
}

/// Codec-shaped answer: WhatsApp overview — no WhatsApp connector is
/// configured on this host, so there are no connections and no accounts.
pub async fn whatsapp_overview(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("whatsapp overview body must be an object"));
    }
    Ok(json!({"connections": [], "accounts": []}))
}

/// Codec-shaped answer: WhatsApp groups — no WhatsApp workspace exists
/// on this host, so there are no groups to list.
pub async fn whatsapp_groups(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("whatsapp groups body must be an object"));
    }
    Ok(json!({"groups": []}))
}

/// Codec-shaped answer: the per-number WhatsApp lists
/// (`every-message`, `read-only`, `status-reactions`, `working-message`)
/// — no WhatsApp number is configured on this host, so every list is
/// empty. One handler serves all four routes; they share the
/// `{numbers: []}` shape.
pub async fn whatsapp_numbers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("whatsapp numbers body must be an object"));
    }
    Ok(json!({"numbers": []}))
}

/// Codec-shaped answer: GitHub repositories — no GitHub connector is
/// configured on this host, so there are no repositories.
pub async fn github_repositories(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request(
            "github repositories body must be an object",
        ));
    }
    Ok(json!({"repositories": [], "total": 0}))
}

/// Codec-shaped answer: Discord access — no Discord workspace exists on
/// this host, so no role is allowed.
pub async fn discord_access(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("discord access body must be an object"));
    }
    Ok(json!({"allowedRoles": []}))
}

/// Codec-shaped answer: Discord roles — no Discord workspace exists on
/// this host, so there are no roles to list.
pub async fn discord_roles(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("discord roles body must be an object"));
    }
    Ok(json!({"roles": []}))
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
            "requestId": format!("connectors-{}", new_uuid()),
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

    /// (route, expected honest-disconnected body) for every route here.
    /// WhatsApp has no `status` route; the app probes `link/state`.
    const CASES: [(&str, &str); 4] = [
        (
            "/v1/admin/connectors/github/status",
            r#"{"available": false, "state": "disconnected", "login": null, "avatarUrl": null, "userCode": null, "verificationUri": null, "error": null, "installUrl": null, "revokeUrl": null}"#,
        ),
        (
            "/v1/admin/connectors/onepassword/status",
            r#"{"state": "disconnected", "vaultNames": [], "loginCount": null, "error": null}"#,
        ),
        (
            "/v1/admin/connectors/bitwarden/status",
            r#"{"state": "disconnected", "serverUrl": null, "error": null}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/link/state",
            r#"{"status": "idle", "qr": null, "code": null, "workspaceId": null, "error": null}"#,
        ),
    ];

    /// (route, request body, expected 200 body) for the new reads whose
    /// honest answer on a host with no connector configured is the empty
    /// shape. One entry per route.
    const READ_CASES: [(&str, &str, &str); 10] = [
        (
            "/v1/admin/connectors/whatsapp/overview",
            r#"{}"#,
            r#"{"connections": [], "accounts": []}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/groups",
            r#"{"workspaceId": "ws-test"}"#,
            r#"{"groups": []}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/every-message",
            r#"{}"#,
            r#"{"numbers": []}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/read-only",
            r#"{}"#,
            r#"{"numbers": []}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/status-reactions",
            r#"{}"#,
            r#"{"numbers": []}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/working-message",
            r#"{}"#,
            r#"{"numbers": []}"#,
        ),
        (
            "/v1/admin/connectors/github/repositories",
            r#"{}"#,
            r#"{"repositories": [], "total": 0}"#,
        ),
        (
            "/v1/admin/connectors/discord/access",
            r#"{"workspaceId": "ws-test"}"#,
            r#"{"allowedRoles": []}"#,
        ),
        (
            "/v1/admin/connectors/discord/roles",
            r#"{"workspaceId": "ws-test"}"#,
            r#"{"roles": []}"#,
        ),
        // `messaging/overview` is served by `admin_lists` but belongs to
        // this capability group; pin its empty shape here too.
        (
            "/v1/admin/connectors/messaging/overview",
            r#"{"platform": "discord"}"#,
            r#"{"connections": []}"#,
        ),
    ];

    /// (route, request body) for the new flows: no engine on this host,
    /// so every one is an honest 400 `invalid_request`. One entry per
    /// route.
    const UNAVAILABLE_CASES: [(&str, &str); 28] = [
        (
            "/v1/admin/connectors/whatsapp/link/start",
            r#"{"method": "qr", "phoneNumber": null, "ownNumber": false}"#,
        ),
        ("/v1/admin/connectors/whatsapp/link/cancel", r#"{}"#),
        (
            "/v1/admin/connectors/whatsapp/disconnect",
            r#"{"workspaceId": "ws-test"}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/reconnect",
            r#"{"workspaceId": "ws-test"}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/enabled",
            r#"{"workspaceId": "ws-test", "enabled": true}"#,
        ),
        ("/v1/admin/connectors/whatsapp/orchestrator", r#"{}"#),
        (
            "/v1/admin/connectors/whatsapp/senders/add",
            r#"{"workspaceId": "ws-test", "sender": {"id": "s1", "kind": "contact", "name": "Test"}}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/senders/remove",
            r#"{"workspaceId": "ws-test", "senderId": "s1"}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/requests/answer",
            r#"{"workspaceId": "ws-test", "code": "123456", "approve": true}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/own-number",
            r#"{"workspaceId": "ws-test", "ownNumber": true}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/every-message/update",
            r#"{"workspaceId": "ws-test", "groupId": "g1", "everyMessage": true}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/read-only/update",
            r#"{"workspaceId": "ws-test", "senderId": "s1", "readOnly": true}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/status-reactions/update",
            r#"{"workspaceId": "ws-test", "statusReactions": true}"#,
        ),
        (
            "/v1/admin/connectors/whatsapp/working-message/update",
            r#"{"workspaceId": "ws-test", "workingMessage": true}"#,
        ),
        ("/v1/admin/connectors/github/connect", r#"{}"#),
        ("/v1/admin/connectors/github/cancel", r#"{}"#),
        ("/v1/admin/connectors/github/disconnect", r#"{}"#),
        (
            "/v1/admin/connectors/messaging/connect",
            r#"{"platform": "discord", "place": null}"#,
        ),
        (
            "/v1/admin/connectors/messaging/complete",
            r#"{"platform": "discord", "nonce": "n1", "grant": "g1"}"#,
        ),
        (
            "/v1/admin/connectors/messaging/disconnect",
            r#"{"platform": "discord", "workspaceId": "ws-test"}"#,
        ),
        (
            "/v1/admin/connectors/messaging/reconnect",
            r#"{"platform": "discord", "workspaceId": "ws-test"}"#,
        ),
        (
            "/v1/admin/connectors/messaging/enabled",
            r#"{"platform": "discord", "workspaceId": "ws-test", "enabled": true}"#,
        ),
        (
            "/v1/admin/connectors/messaging/orchestrator",
            r#"{"platform": "discord", "workspaceId": null}"#,
        ),
        (
            "/v1/admin/connectors/discord/access/update",
            r#"{"workspaceId": "ws-test", "allowedRoles": []}"#,
        ),
        (
            "/v1/admin/connectors/bitwarden/connect",
            r#"{"serverUrl": "https://example.invalid", "clientId": "id", "clientSecret": "secret", "masterPassword": "pw"}"#,
        ),
        ("/v1/admin/connectors/bitwarden/disconnect", r#"{}"#),
        (
            "/v1/admin/connectors/onepassword/connect",
            r#"{"token": "token"}"#,
        ),
        ("/v1/admin/connectors/onepassword/disconnect", r#"{}"#),
    ];

    #[tokio::test]
    async fn connector_status_answers_disconnected() {
        let dir = scratch("connectors-status");
        let ctx = ctx_for(&dir);

        for (path, expected) in CASES {
            let frame = rpc(&ctx, path, json!({})).await;
            let expected: Value = serde_json::from_str(expected).expect("case is JSON");
            assert_eq!(result_body(&frame).clone(), expected, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn connector_status_rejects_malformed_body() {
        let dir = scratch("connectors-400");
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

    #[tokio::test]
    async fn connector_reads_answer_empty_shapes() {
        let dir = scratch("connectors-reads");
        let ctx = ctx_for(&dir);

        for (path, request, expected) in READ_CASES {
            let body: Value = serde_json::from_str(request).expect("case is JSON");
            let frame = rpc(&ctx, path, body).await;
            let expected: Value = serde_json::from_str(expected).expect("case is JSON");
            assert_eq!(result_body(&frame).clone(), expected, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn connector_reads_reject_malformed_body() {
        let dir = scratch("connectors-reads-400");
        let ctx = ctx_for(&dir);

        for (path, _, _) in READ_CASES {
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

    #[tokio::test]
    async fn connector_flows_are_honest_400() {
        let dir = scratch("connectors-flows");
        let ctx = ctx_for(&dir);

        for (path, request) in UNAVAILABLE_CASES {
            let body: Value = serde_json::from_str(request).expect("case is JSON");
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{path}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
