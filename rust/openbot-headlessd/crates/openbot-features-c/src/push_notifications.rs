//! Push notifications — routes the app probes every sync burst, answered
//! with honest empty shapes because this host has no push sender.
//!
//! `POST /v1/push-notifications/android-registration` (124 probes in the
//! 2026-12-08 measurement) registers the device token for push delivery.
//! The Bun host accepts the registration, but delivery itself is absent
//! (no sender — see `docs/audit-2026-12-06.md` §8.2), and this host has
//! neither a sender nor a registration store. The contract response is
//! `empty` (`{}`), so the honest answer is `{}` — there is no list to
//! return. The request carries 9 fields (`serverId, token, secret,
//! locale, away, level, mutedUntil, preview, sound`); this host only
//! checks the body is an object.
//!
//! `POST /v1/push-notifications/threads` is a SET, not a list: the app
//! sends `{replies: bool}` and the contract answers `empty` (`{}`).
//!
//! The iOS registration (`push-notifications-v1`, `/v1/push-notifications/
//! registration` + `/remove`) and the live-activity registrations
//! (`live-activity-push-v1` + `live-activity-push-android-v1`,
//! `/v1/live-activity/*registration*`) are the same shape: register
//! accepts the token, remove forgets it, both answer `empty`. This host
//! stores neither — the answer is `{}` in both cases.
//!
//! `POST /v1/push-notifications/voice-call` is a SET like threads: the
//! app sends `{agentIds, threadIds}` (which voice calls to ring for) and
//! the contract answers `empty`. The lists are validated (identifiers,
//! at most 100 each); the values are discarded — there is no sender.
//!
//! None of these is an announced capability: a client that does not see
//! them will not offer push UI that could never deliver. The routes exist
//! and are unit-tested so the contract shapes are pinned.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2.3):
//! `push-notifications-android-v1.ts` (response `empty`),
//! `push-notification-threads-v1.ts` (`adminRoute(fields({replies}),
//! empty)`), `push-notifications-v1.ts`, `live-activity-push-v1.ts`,
//! `live-activity-push-android-v1.ts` and
//! `push-notification-voice-call-v1.ts`.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Codec-shaped answer: the contract response is `empty` (`{}`) — this
/// host has no push sender or registration store (see the module header).
pub async fn register(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("push registration body must be an object"));
    }
    Ok(json!({}))
}

/// Codec-shaped answer: a SET — the app sends `{replies: bool}` and the
/// contract answers `empty` (`{}`); no registrations on this host.
pub async fn threads(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request("push threads body must be an object"));
    }
    Ok(json!({}))
}

/// Codec-shaped answer: removing a registration this host never stored is
/// a no-op that still answers `empty` (`{}`).
pub async fn remove(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    if !body.is_object() {
        return Err(invalid_request(
            "push registration remove body must be an object",
        ));
    }
    Ok(json!({}))
}

/// Codec-shaped answer: a SET — the app sends `{agentIds, threadIds}`
/// (at most 100 identifiers each) and the contract answers `empty`
/// (`{}`); the values are discarded, there is no sender.
pub async fn voice_call(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    let Some(object) = body.as_object() else {
        return Err(invalid_request("push voice call body must be an object"));
    };
    for key in ["agentIds", "threadIds"] {
        let Some(list) = object.get(key).and_then(Value::as_array) else {
            return Err(invalid_request(&format!(
                "push voice call {key} is required"
            )));
        };
        if list.len() > 100
            || list
                .iter()
                .any(|id| !id.as_str().is_some_and(is_identifier))
        {
            return Err(invalid_request(&format!(
                "push voice call {key} must be at most 100 identifiers"
            )));
        }
    }
    Ok(json!({}))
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
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("push-notifications-{}", new_uuid()),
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

    #[tokio::test]
    async fn push_registration_answers_empty_shape() {
        let dir = scratch("push-registration");
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/push-notifications/android-registration",
            json!({
                "serverId": "test-server",
                "token": "test-token",
                "secret": "test-secret",
                "locale": "en",
                "away": false,
                "level": "default",
                "mutedUntil": null,
                "preview": true,
                "sound": true,
            }),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn push_threads_answers_empty_shape() {
        let dir = scratch("push-threads");
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/push-notifications/threads",
            json!({"replies": true}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn push_routes_reject_malformed_body() {
        let dir = scratch("push-400");
        let ctx = ctx_for(&dir);

        for path in [
            "/v1/push-notifications/android-registration",
            "/v1/push-notifications/threads",
            "/v1/push-notifications/android-registration/remove",
            "/v1/push-notifications/registration",
            "/v1/push-notifications/registration/remove",
            "/v1/live-activity/android-registration",
            "/v1/live-activity/android-registration/remove",
            "/v1/live-activity/registration",
            "/v1/live-activity/registration/remove",
            "/v1/push-notifications/voice-call",
        ] {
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
    async fn push_removals_and_live_activity_answer_empty_shape() {
        let dir = scratch("push-remove-live");
        let ctx = ctx_for(&dir);

        for path in [
            "/v1/push-notifications/android-registration/remove",
            "/v1/push-notifications/registration",
            "/v1/push-notifications/registration/remove",
            "/v1/live-activity/android-registration",
            "/v1/live-activity/android-registration/remove",
            "/v1/live-activity/registration",
            "/v1/live-activity/registration/remove",
        ] {
            let frame = rpc(&ctx, path, json!({})).await;
            assert_eq!(result_body(&frame).clone(), json!({}), "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn push_voice_call_set_validates_id_lists() {
        let dir = scratch("push-voice-call");
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/push-notifications/voice-call",
            json!({"agentIds": ["agent-1"], "threadIds": []}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");

        for body in [
            json!({"agentIds": ["agent-1"]}),
            json!({"threadIds": []}),
            json!({"agentIds": [""], "threadIds": []}),
            json!({"agentIds": ["agent-1"], "threadIds": [7]}),
            json!({"agentIds": vec!["a"; 101], "threadIds": []}),
        ] {
            let frame = rpc(&ctx, "/v1/push-notifications/voice-call", body.clone()).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
