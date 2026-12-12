//! Connector status and admin surfaces — `POST /v1/admin/connectors/*`.
//!
//! Channels/connectors are out of scope for this host (ROADMAP P2): there
//! is no WhatsApp, GitHub, Slack/Discord/Telegram, 1Password or Bitwarden
//! connector here, and no connector subsystem at all. Every route — reads
//! included — answers an honest 400 `connectorsUnsupported` (round 3,
//! R3-B1), mirroring the Bun headless host, whose guard is identical in
//! every connector route file and runs before `readJson`.
//!
//! The 200 empty shapes this module used to answer (disconnected status,
//! idle link state, empty overview/groups/numbers/repositories/access/
//! roles) imitated the wrong host: on the desktop the subsystem exists
//! even with zero connectors configured, so the reads return the real
//! empty shape there; on a headless host the subsystem does not exist.
//! Keeping reads at 200 while flows were 400 was a split with no
//! counterpart in the Bun headless host, so the reads now refuse exactly
//! like the flows — checked before the body is ever inspected, so no
//! token or credential from a rejected body is ever read.
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer connector UI for connectors that can never
//! connect. The routes exist and are unit-tested so the 400 contract is
//! pinned.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2.4):
//! `connectors-v1.ts` (github status, repositories, messaging),
//! `onepassword-connector-v1.ts`, `bitwarden-connector-v1.ts`,
//! `whatsapp-connector-v1.ts` (overview, linkState, groups),
//! `whatsapp-every-message-v1.ts`, `whatsapp-read-only-v1.ts`,
//! `whatsapp-status-reactions-v1.ts`, `whatsapp-working-message-v1.ts`,
//! `discord-access-v1.ts`.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;

/// The single answer of every connector read on this host (status probes,
/// link state, overview, groups, the per-number lists, repositories,
/// Discord access/roles): 400 `invalid_request`, in the spirit of the Bun
/// `error.team.connectorsUnsupported` message — this server cannot manage
/// its connections from here. The body is never inspected: the subsystem
/// check comes before any parse, as in `bitwarden_unavailable()` /
/// `onepassword_unavailable()` below.
pub fn connectors_unavailable() -> RpcError {
    invalid_request("connectors are unavailable on this host")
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

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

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

    /// Every connector read (round 3, R3-B1): no connector subsystem on
    /// this host, so each one is an honest 400 `invalid_request` with the
    /// single `connectorsUnsupported` message — the status probes, the
    /// WhatsApp link state (WhatsApp has no `status` route; the app
    /// probes `link/state`), the overview/groups/per-number lists, the
    /// GitHub repositories and the Discord access/roles reads. One entry
    /// per route. The body is never inspected: a well-formed body and a
    /// malformed one get the same 400.
    /// (`messaging/overview` is NOT here: it is served by `admin_lists`
    /// and answers the same honest 400 (see
    /// `messaging_overview_answers_honest_400`).)
    const READ_CASES: [&str; 13] = [
        "/v1/admin/connectors/whatsapp/link/state",
        "/v1/admin/connectors/github/status",
        "/v1/admin/connectors/onepassword/status",
        "/v1/admin/connectors/bitwarden/status",
        "/v1/admin/connectors/whatsapp/overview",
        "/v1/admin/connectors/whatsapp/groups",
        "/v1/admin/connectors/whatsapp/every-message",
        "/v1/admin/connectors/whatsapp/read-only",
        "/v1/admin/connectors/whatsapp/status-reactions",
        "/v1/admin/connectors/whatsapp/working-message",
        "/v1/admin/connectors/github/repositories",
        "/v1/admin/connectors/discord/access",
        "/v1/admin/connectors/discord/roles",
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

    /// Every connector read is the same honest 400 (R3-B1): no connector
    /// subsystem on this host. The body is never inspected — a well-formed
    /// body, a malformed one, and a body carrying a token/credential all
    /// get the same 400, and no field is ever read from it.
    #[tokio::test]
    async fn connector_reads_are_honest_400() {
        let dir = scratch("connectors-reads-400");
        let ctx = ctx_for(&dir);

        for path in READ_CASES {
            for body in [
                json!({}),
                json!({"workspaceId": "ws-test"}),
                json!(null),
                json!([]),
                json!("x"),
                json!(7),
                json!({"token": "token", "masterPassword": "pw"}),
            ] {
                let frame = rpc(&ctx, path, body.clone()).await;
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["message"], "connectors are unavailable on this host",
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
