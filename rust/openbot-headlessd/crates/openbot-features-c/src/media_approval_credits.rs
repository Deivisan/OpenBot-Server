//! Media approval credits (`media-approval-credits-v1`).
//!
//! Wire contract: `packages/contracts/src/team-protocol/` in the fork
//! (`media-approval-credits-v1.ts`) and the IPC codec
//! (`src/ipc-media-approval-credits.ts`).
//!
//! The snapshot is `{agents, askWhenBlocked, credits, imageModel,
//! videoModel}` and lives in the `media-approval-credits` settings
//! section. Defaults follow the IPC codec (`agents: true`,
//! `askWhenBlocked: true`, `credits: 50`, both models null). `credits` is
//! an integer in `0..=100_000`; a model id matches
//! `/^[a-z0-9][a-z0-9.-]{0,79}$/` (`isCreditMediaModelId`). Both routes
//! work, so `media-approval-credits-v1` **is** announced.
//!
//! `askWhenBlocked` is also the single source of truth for the media
//! approval `muted` preference (`agent_settings.rs`): `muted` writes
//! `askWhenBlocked = !muted` and `muted/read` reads `!askWhenBlocked`,
//! mirroring the Bun `creditAsksControl` for an admin (on this
//! single-user host the only member is the owner, who is an admin, so
//! the Bun's separate per-member mute list does not apply). A leftover
//! pre-unification `media-approval-muted` section is migrated into
//! `askWhenBlocked` before this snapshot is read or updated (the same
//! lazy migration `muted/read` runs), so the snapshot never answers
//! the pre-migration default while a legacy value is still on disk.
//!
//! Declared in `openbot-features-c` (`lib.rs:27`) and imported into
//! `rpc` with `use openbot_features_c::media_approval_credits`
//! (`rpc.rs:137`), so it can reuse the dispatch helpers (`Ctx`,
//! `RpcError`, `invalid_request`).

use openbot_core::settings;
use openbot_core::*;
use openbot_features_b::agent_settings::migrate_legacy_media_muted;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const SECTION: &str = "media-approval-credits";
const MIN_CREDITS: u64 = 0;
const MAX_CREDITS: u64 = 100_000;

fn is_model_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 80
        && value.bytes().enumerate().all(|(i, b)| {
            b.is_ascii_lowercase() || b.is_ascii_digit() || (i > 0 && (b == b'.' || b == b'-'))
        })
}

fn snapshot(doc: &Value) -> Value {
    json!({
        "agents": doc.get("agents").and_then(Value::as_bool).unwrap_or(true),
        "askWhenBlocked": doc.get("askWhenBlocked").and_then(Value::as_bool).unwrap_or(true),
        "credits": doc.get("credits").and_then(Value::as_u64).unwrap_or(50),
        "imageModel": doc.get("imageModel").cloned().unwrap_or(Value::Null),
        "videoModel": doc.get("videoModel").cloned().unwrap_or(Value::Null),
    })
}

/// The media-approval-credits snapshot. A leftover legacy
/// `media-approval-muted` section is migrated first: without that, an
/// install that muted before the unification would read the default
/// `askWhenBlocked: true` here until some `muted/read` happened to run.
pub async fn settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request(
            "media approval credits body must be an object",
        ));
    }
    migrate_legacy_media_muted(ctx).await;
    Ok(snapshot(&settings::load(ctx, SECTION)))
}

/// Update the snapshot. Every field is optional; unknown keys are discarded.
pub async fn update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request(
            "media approval credits body must be an object",
        ));
    }
    if let Some(credits) = body.get("credits") {
        let ok = credits
            .as_u64()
            .map(|n| (MIN_CREDITS..=MAX_CREDITS).contains(&n))
            .unwrap_or(false);
        if !ok {
            return Err(invalid_request("media approval credits must be 0..100000"));
        }
    }
    for key in ["imageModel", "videoModel"] {
        if let Some(model) = body.get(key) {
            let ok = model.is_null() || model.as_str().map(is_model_id).unwrap_or(false);
            if !ok {
                return Err(invalid_request(&format!(
                    "{key} must be a model id or null"
                )));
            }
        }
    }
    // `agents`/`askWhenBlocked` are booleans: a non-boolean must be a
    // 400, not a silent no-op. The old `.and_then(Value::as_bool)`
    // swallowed e.g. `{"askWhenBlocked": "yes"}` and answered 200 with
    // the flag unchanged, while `media_muted` (and `credits`/`imageModel`
    // above) reject the same input — and `muted` is just
    // `!askWhenBlocked`, so the two spellings of one flag cannot disagree.
    for key in ["agents", "askWhenBlocked"] {
        if let Some(value) = body.get(key) {
            if !value.is_boolean() {
                return Err(invalid_request(&format!("{key} must be a boolean")));
            }
        }
    }
    // Migrate a leftover legacy `media-approval-muted` section before
    // writing, for the same reason as in `settings`: an update that
    // does not name `askWhenBlocked` must not answer (or leave behind)
    // the pre-migration default. An update that does name it still
    // wins — it is applied after the migration, below.
    migrate_legacy_media_muted(ctx).await;
    let saved = settings::mutate(ctx, SECTION, |doc| {
        for key in ["agents", "askWhenBlocked"] {
            if let Some(value) = body.get(key).and_then(Value::as_bool) {
                doc[key] = json!(value);
            }
        }
        if let Some(credits) = body.get("credits") {
            doc["credits"] = credits.clone();
        }
        for key in ["imageModel", "videoModel"] {
            if let Some(model) = body.get(key) {
                doc[key] = model.clone();
            }
        }
        Ok(())
    })
    .await?;
    Ok(snapshot(&saved))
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

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("media-credits-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn result_body(frame: &Value) -> &Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    fn error_code(frame: &Value) -> (&Value, &Value) {
        (&frame["error"]["code"], &frame["error"]["status"])
    }

    #[tokio::test]
    async fn media_approval_credits_default_and_update() {
        let dir = scratch("media-approval-credits");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/admin/host/media-approval-credits", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({
                "agents": true, "askWhenBlocked": true, "credits": 50,
                "imageModel": null, "videoModel": null,
            })
        );
        let frame = rpc(
            &ctx,
            "/v1/admin/host/media-approval-credits/update",
            json!({"credits": 10, "imageModel": "flux-1.schnell"}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["credits"], json!(10));
        assert_eq!(body["imageModel"], json!("flux-1.schnell"));
        assert_eq!(body["agents"], json!(true));

        // `askWhenBlocked` round-trips too: it is the shared backing
        // store of the media approval `muted` preference (see the
        // module header), so the update route must accept it.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/media-approval-credits/update",
            json!({"askWhenBlocked": false}),
        )
        .await;
        assert_eq!(result_body(&frame)["askWhenBlocked"], json!(false));

        // Out-of-range credits and a bad model id are 400s.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/media-approval-credits/update",
            json!({"credits": 100_001}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
        let frame = rpc(
            &ctx,
            "/v1/admin/host/media-approval-credits/update",
            json!({"imageModel": "Bad Model!"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
    }

    #[tokio::test]
    async fn media_approval_credits_rejects_non_boolean_flags() {
        let dir = scratch("media-approval-credits-flags");
        let ctx = ctx_for(&dir);

        // A non-boolean flag is a 400 and leaves the stored value alone —
        // the same rule `media_muted` applies to `muted`, and `muted` is
        // just `!askWhenBlocked`.
        for body in [
            json!({"agents": "yes"}),
            json!({"askWhenBlocked": "yes"}),
            json!({"agents": 1}),
            json!({"askWhenBlocked": null}),
        ] {
            let frame = rpc(
                &ctx,
                "/v1/admin/host/media-approval-credits/update",
                body.clone(),
            )
            .await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{body} must be a 400: {frame}"
            );
        }
        let frame = rpc(&ctx, "/v1/admin/host/media-approval-credits", json!({})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["agents"], json!(true));
        assert_eq!(body["askWhenBlocked"], json!(true));

        // Booleans apply: both flags round-trip through the update route.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/media-approval-credits/update",
            json!({"agents": false, "askWhenBlocked": false}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["agents"], json!(false));
        assert_eq!(body["askWhenBlocked"], json!(false));
        let frame = rpc(&ctx, "/v1/admin/host/media-approval-credits", json!({})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["agents"], json!(false));
        assert_eq!(body["askWhenBlocked"], json!(false));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn credits_snapshot_migrates_legacy_media_muted() {
        let dir = scratch("media-approval-credits-legacy-muted");
        let ctx = ctx_for(&dir);

        // Legacy `muted: true` with no credits section: reading the
        // snapshot must migrate it (`askWhenBlocked: false`) instead of
        // answering the pre-migration default `true` until a
        // `muted/read` happens to run. The legacy section is deleted.
        settings::save(&ctx, "media-approval-muted", &json!({"muted": true}))
            .expect("seed legacy muted section");
        let frame = rpc(&ctx, "/v1/admin/host/media-approval-credits", json!({})).await;
        assert_eq!(result_body(&frame)["askWhenBlocked"], json!(false));
        assert_eq!(settings::load(&ctx, "media-approval-muted"), json!({}));
        assert_eq!(
            settings::load(&ctx, SECTION)["askWhenBlocked"],
            json!(false)
        );

        // The update path migrates too, and an explicit
        // `askWhenBlocked` in the update still wins over the legacy
        // value.
        let dir2 = scratch("media-approval-credits-legacy-muted-update");
        let ctx2 = ctx_for(&dir2);
        settings::save(&ctx2, "media-approval-muted", &json!({"muted": true}))
            .expect("seed legacy muted section");
        let frame = rpc(
            &ctx2,
            "/v1/admin/host/media-approval-credits/update",
            json!({"credits": 10}),
        )
        .await;
        assert_eq!(result_body(&frame)["askWhenBlocked"], json!(false));
        assert_eq!(settings::load(&ctx2, "media-approval-muted"), json!({}));

        let dir3 = scratch("media-approval-credits-legacy-muted-explicit");
        let ctx3 = ctx_for(&dir3);
        settings::save(&ctx3, "media-approval-muted", &json!({"muted": true}))
            .expect("seed legacy muted section");
        let frame = rpc(
            &ctx3,
            "/v1/admin/host/media-approval-credits/update",
            json!({"askWhenBlocked": true}),
        )
        .await;
        assert_eq!(result_body(&frame)["askWhenBlocked"], json!(true));

        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&dir2);
        let _ = std::fs::remove_dir_all(&dir3);
    }
}
