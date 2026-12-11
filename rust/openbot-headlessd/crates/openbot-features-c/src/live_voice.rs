//! Live voice and voice transcription (`live-voice-v1`,
//! `live-voice-account-v1`, `voice-transcription-v1`).
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/` in the fork
//! (`live-voice-v1.ts`, `live-voice-account-v1.ts`,
//! `voice-transcription-v1.ts`):
//!
//! * Live voice — `POST /v1/live-voice/start`
//!   (`{agentId, sdp, voice?}` -> `{sessionId, sdp}`) and
//!   `POST /v1/live-voice/stop` (`{sessionId}` -> `empty`). A live voice
//!   call is a WebRTC audio session (SDP exchange, then `live-voice`
//!   transcript/ended events). This host has no voice engine and no audio
//!   path — the same finding as the voice model (HA-7: the Bun headless
//!   host has no voice-model service either, and answers 400
//!   `hostVoiceModelUnsupported`). Both routes therefore answer an honest
//!   400, checked before parsing the body (precedent
//!   `custom_agents::unavailable` / `host_update::remote_updates_disabled`).
//!   The capability is **not** announced.
//! * Live voice account — `POST /v1/admin/providers/accounts/live-voice`
//!   (`{}` -> `{accountId: null | <provider account id>}`) and
//!   `POST /v1/admin/providers/accounts/live-voice/update`
//!   (`{accountId}` -> `empty`). The account is the provider account the
//!   live voice call bills to. This host has no provider accounts (only
//!   opencode with an API key — see `provider_accounts.rs`), so the
//!   settings answer is always `{accountId: null}`; an update with a
//!   non-null account answers 400, an update with `null` clears it (a
//!   no-op that still answers `empty`). The capability is **not**
//!   announced: there is no live voice to bill.
//! * Voice transcription — `POST /v1/voice/transcribe` (`{}` ->
//!   `{text}`). The request carries no audio (the audio arrives on the
//!   live-voice session, which does not exist here), so there is nothing
//!   to transcribe: an honest 400. The capability is **not** announced.
//! * Side question — `POST /v1/side-questions/ask`
//!   (`{agentId, question, earlier, taskId?}` -> `{answer}`). The Bun
//!   host answers it with a tool-less text generation through the
//!   agent's provider client (`AgentService.askSideQuestion`). This host
//!   has no such producer: the only provider is opencode over ACP, which
//!   runs full agent turns, not tool-less text generation. An honest 400,
//!   checked before parsing the body. `side-question-v1` is **not**
//!   announced.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod live_voice` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// The 400 for a route this host cannot serve: no voice engine, no audio
/// path, no live-voice session to stop or transcribe.
fn voice_unavailable() -> RpcError {
    RpcError::new(
        "invalid_request",
        "live voice is unavailable on this host",
        400,
    )
}

/// `POST /v1/live-voice/start`: no voice engine, so no session can start.
pub async fn start(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    Err(voice_unavailable())
}

/// `POST /v1/live-voice/stop`: no session can exist, so nothing can stop.
pub async fn stop(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    Err(voice_unavailable())
}

/// `POST /v1/voice/transcribe`: no audio reaches this host, so there is
/// nothing to transcribe.
pub async fn transcribe(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    Err(voice_unavailable())
}

/// `POST /v1/side-questions/ask`: answering a side question needs a
/// tool-less text generation through the agent's provider, which this
/// host has no producer for.
pub async fn ask_side_question(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    Err(RpcError::new(
        "invalid_request",
        "side questions are unavailable on this host",
        400,
    ))
}

/// `POST /v1/admin/providers/accounts/live-voice`: the account is always
/// null — this host has no provider accounts.
pub async fn account_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("live voice account body must be an object"));
    }
    Ok(json!({"accountId": null}))
}

/// `POST /v1/admin/providers/accounts/live-voice/update`: `null` clears
/// the (already null) account; any real account id is a 400 — there are
/// no provider accounts on this host to select.
pub async fn account_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    let Some(object) = body.as_object() else {
        return Err(invalid_request("live voice account body must be an object"));
    };
    match object.get("accountId") {
        Some(Value::Null) => Ok(json!({})),
        None => Err(invalid_request("live voice accountId is required")),
        Some(Value::String(_)) => Err(RpcError::new(
            "invalid_request",
            "live voice account is unavailable on this host (no provider accounts)",
            400,
        )),
        Some(_) => Err(invalid_request(
            "live voice accountId must be null or a string",
        )),
    }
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
            "requestId": format!("live-voice-{}", new_uuid()),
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

    #[tokio::test]
    async fn live_voice_start_stop_and_transcribe_are_400() {
        let dir = scratch("live-voice-400");
        let ctx = ctx_for(&dir);

        for (path, body) in [
            (
                "/v1/live-voice/start",
                json!({"agentId": "agent-1", "sdp": "v=0"}),
            ),
            ("/v1/live-voice/stop", json!({"sessionId": "sess-1"})),
            ("/v1/voice/transcribe", json!({})),
            (
                "/v1/side-questions/ask",
                json!({"agentId": "agent-1", "question": "oi?", "earlier": []}),
            ),
        ] {
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{path}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn live_voice_account_is_always_null() {
        let dir = scratch("live-voice-account");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/admin/providers/accounts/live-voice", json!({})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({"accountId": null}),
            "{frame}"
        );

        let frame = rpc(
            &ctx,
            "/v1/admin/providers/accounts/live-voice/update",
            json!({"accountId": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], json!({}), "{frame}");

        for body in [
            json!({"accountId": "acc-1"}),
            json!({"accountId": 7}),
            json!({}),
        ] {
            let frame = rpc(
                &ctx,
                "/v1/admin/providers/accounts/live-voice/update",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
