//! Host voice model (`host-voice-model-v1`): settings snapshot plus an
//! honest 400 on change.
//!
//! Wire contract: `packages/contracts/src/team-protocol/host-voice-model-v1.ts`
//! (`HOST_VOICE_MODEL_ROUTES` / `HOST_VOICE_MODEL_CODECS`) — two POST admin
//! routes, `/v1/admin/host/voice-model` (settings) and
//! `/v1/admin/host/voice-model/change`. Both answer the snapshot
//! `{modelId, models: [{modelId, phase, progress, message}]}`; `change`
//! takes `{action: "select" | "download" | "cancel" | "remove", modelId}`
//! with `modelId` one of the nine local models.
//!
//! Confirmation (§7.1 of the host-admin design): on the Bun desktop,
//! `change` really downloads model files (`HostVoiceModelService` in
//! `src/main/host-voice-model.ts` drives `VoiceModels.downloadModel`),
//! while the Bun headless host has no voice-model service at all
//! (`packages/server-headless/src/main.ts` builds its `TeamApiServer`
//! without an `admin` object, so the capability is never advertised and
//! the route answers 400 `hostVoiceModelUnsupported`). This host has no
//! voice engine and no model store either, so `change` is an honest 400
//! for every action — `select` included: storing a preference for an
//! engine that does not exist would claim a capability this host cannot
//! honour. The capability is **not** announced.
//!
//! The settings snapshot is real: the configured model is the app default
//! (`DEFAULT_VOICE_MODEL_ID`, "parakeet-tdt-0.6b-v3" — nothing on this
//! host ever changes it) and every local model reports phase `missing`,
//! because no model file is ever present on this host.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// The nine downloadable local voice models (`LOCAL_VOICE_MODEL_IDS` in
/// `packages/contracts/src/ipc-voice.ts`), in contract order.
const LOCAL_VOICE_MODEL_IDS: [&str; 9] = [
    "parakeet-tdt-0.6b-v3",
    "parakeet-unified-en-0.6b",
    "bark-3.0-plus",
    "whisper-turbo",
    "cohere-transcribe-03-2026",
    "parakeet-ultra",
    "qwen3-asr-0.6b",
    "sense-voice-small",
    "zipformer-thai",
];

/// The configured model when nothing is stored: the app default
/// (`DEFAULT_VOICE_MODEL_ID` in `packages/contracts/src/ipc-voice.ts`).
const DEFAULT_VOICE_MODEL_ID: &str = "parakeet-tdt-0.6b-v3";

/// `POST /v1/admin/host/voice-model`: the snapshot — configured model plus
/// one `missing` status per local model. The body is ignored (the codec
/// takes an empty request).
pub fn snapshot() -> Value {
    let models: Vec<Value> = LOCAL_VOICE_MODEL_IDS
        .iter()
        .map(|model_id| {
            json!({
                "modelId": model_id,
                "phase": "missing",
                "progress": Value::Null,
                "message": Value::Null,
            })
        })
        .collect();
    json!({
        "modelId": DEFAULT_VOICE_MODEL_ID,
        "models": models,
    })
}

/// The honest error for `change`: this host has no voice engine and no
/// model store, so no action (`select`, `download`, `cancel`, `remove`)
/// can take effect. The service check comes before any body parsing
/// (like `custom_agents::unavailable`): the route is the same 400
/// whatever the body.
pub fn change_unavailable() -> RpcError {
    invalid_request("voice models are unavailable on this host")
}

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

    /// One `http.request` round-trip with a fresh requestId (the idempotency
    /// cache is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("host-voice-model-{}", new_uuid()),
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

    /// The settings route answers the snapshot: the default model plus all
    /// nine local models `missing` (no model file is ever present here).
    #[tokio::test]
    async fn settings_answers_the_snapshot() {
        let dir = scratch("host-voice-model-settings");
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, "POST", "/v1/admin/host/voice-model", json!({})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["modelId"], "parakeet-tdt-0.6b-v3", "{frame}");
        let models = body["models"].as_array().expect("models array");
        assert_eq!(models.len(), 9, "{frame}");
        for model in models {
            assert_eq!(model["phase"], "missing", "{frame}");
            assert!(model["progress"].is_null(), "{frame}");
            assert!(model["message"].is_null(), "{frame}");
        }
        assert_eq!(models[0]["modelId"], "parakeet-tdt-0.6b-v3", "{frame}");
        assert_eq!(models[8]["modelId"], "zipformer-thai", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Every `change` action is the same honest 400, whatever the body —
    /// a well-formed select/download/cancel/remove, garbage, or a model
    /// id the codec would reject.
    #[tokio::test]
    async fn change_is_an_honest_400() {
        let dir = scratch("host-voice-model-change");
        let ctx = ctx_for(&dir);

        for body in [
            json!({"action": "select", "modelId": "parakeet-tdt-0.6b-v3"}),
            json!({"action": "download", "modelId": "whisper-turbo"}),
            json!({"action": "cancel", "modelId": "bark-3.0-plus"}),
            json!({"action": "remove", "modelId": "parakeet-ultra"}),
            json!({}),
            json!("not an object"),
        ] {
            let frame = rpc_frame(
                &ctx,
                "POST",
                "/v1/admin/host/voice-model/change",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(
                frame["error"]["message"], "voice models are unavailable on this host",
                "{body}: {frame}"
            );
            assert!(
                frame.get("result").is_none(),
                "{body} must not claim success: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The honest failure comes with no capability announcement: the app
    /// must not be told the host can do voice models.
    #[tokio::test]
    async fn compatibility_does_not_announce_voice_model() {
        let dir = scratch("host-voice-model-compat");
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            !capabilities.iter().any(|cap| cap == "host-voice-model-v1"),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
