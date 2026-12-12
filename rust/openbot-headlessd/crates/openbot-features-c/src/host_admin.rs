//! Host admin settings — `host-appearance-v1`, `host-personality-v1`
//! (update) and `host-admin-v1` (identity), persisted in settings sections.
//!
//! - `POST /v1/admin/host/appearance` (`host-appearance-v1`): the app sets
//!   the server appearance — `{appearance: {shape, color} | null}` — and the
//!   host stores it in the `host-appearance` section. The response is `{}`.
//!   Shapes and the `#rrggbb` colour follow `host-appearance-v1.ts`.
//! - `POST /v1/admin/host/personality/update` (`host-personality-v1`): the
//!   app sets the response style — `{responseStyle: "natural" | "classic"}` —
//!   stored in the `host-personality` section; the response echoes the
//!   snapshot. The settings route (`POST /v1/host/personality`, in
//!   `host_surface.rs`) reads the same section, so a stored style is what
//!   the app sees there too.
//! - `POST /v1/admin/host/identity` (`host-admin-v1`): the app sets the
//!   server name and logo — `{serverName?: ≤32, logo?: {mimeType, data} |
//!   null}` — merged into the `host-admin` section. The response is `{}`.
//!   The name and logo are stored; nothing in this host reads them yet
//!   (no server-name consumer exists), so the route is a durable store.
//!
//! All three capabilities are announced: every route of each codec is
//! served. Shapes confirmed against `packages/contracts` (fork-recon §2):
//! `host-appearance-v1.ts`, `host-personality-v1.ts`, `host-admin-v1.ts`.
//!
//! Remote chat content (`remote-chat-content-v1`) lives here too:
//! `POST /v1/host/remote-chat-content` reads the `{enabled}` snapshot
//! and `POST /v1/admin/host/remote-chat-content/update` stores it, in
//! the `remote-chat-content` settings section. Default `enabled: true`
//! (`DEFAULT_REMOTE_CHAT_CONTENT_PREFERENCE` in
//! `packages/contracts/src/ipc-remote-chat-content.ts`); the Bun host
//! keeps the same flag in a preference file and gates remote-chat
//! delivery on it (`remoteChatContent: () => ...enabled` in
//! `application-services.ts`). Announced: both routes of the codec are
//! served.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `utf16_len_ok`).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const APPEARANCE_SECTION: &str = "host-appearance";
const PERSONALITY_SECTION: &str = "host-personality";
const IDENTITY_SECTION: &str = "host-admin";
const REMOTE_CHAT_CONTENT_SECTION: &str = "remote-chat-content";

/// The ten server appearance shapes (`SERVER_APPEARANCE_SHAPES`).
const APPEARANCE_SHAPES: [&str; 10] = [
    "squircle",
    "cercle",
    "galet",
    "capsule",
    "carre",
    "losange",
    "triangle",
    "pentagone",
    "hexagone",
    "nuage",
];

/// `#rrggbb`, lowercase hex only (`/^#[0-9a-f]{6}$/` in the codec).
fn is_appearance_color(value: &str) -> bool {
    let bytes = value.as_bytes();
    bytes.len() == 7
        && bytes[0] == b'#'
        && bytes[1..]
            .iter()
            .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

/// `POST /v1/admin/host/appearance`: store the new appearance
/// (`{appearance: {shape, color} | null}`) and answer `{}`.
pub async fn appearance(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let appearance = parse_appearance(body)?;
    settings::mutate(ctx, APPEARANCE_SECTION, |doc| {
        doc.as_object_mut()
            .ok_or_else(|| RpcError::host_error("host appearance unavailable"))?
            .insert("appearance".to_string(), appearance);
        Ok(())
    })
    .await?;
    Ok(json!({}))
}

/// The codec requires the `appearance` key (`fields({ appearance: ... })`);
/// its value is null (clear) or the `{shape, color}` object, whose two
/// fields are both required.
fn parse_appearance(body: &Value) -> Result<Value, RpcError> {
    let body = body
        .as_object()
        .ok_or_else(|| invalid_request("host appearance body must be an object"))?;
    let appearance = body
        .get("appearance")
        .ok_or_else(|| invalid_request("host appearance requires appearance"))?;
    if appearance.is_null() {
        return Ok(json!(null));
    }
    let shape = appearance
        .get("shape")
        .and_then(Value::as_str)
        .filter(|shape| APPEARANCE_SHAPES.contains(shape))
        .ok_or_else(|| invalid_request("host appearance shape is invalid"))?;
    let color = appearance
        .get("color")
        .ok_or_else(|| invalid_request("host appearance requires color"))?;
    if color.is_null() {
        return Ok(json!({"shape": shape, "color": Value::Null}));
    }
    let color = color
        .as_str()
        .filter(|color| is_appearance_color(color))
        .ok_or_else(|| invalid_request("host appearance color is invalid"))?;
    Ok(json!({"shape": shape, "color": color}))
}

/// The stored response style, defaulting to "natural" when nothing (or
/// nothing valid) is stored. The settings route in `host_surface.rs`
/// reads through here so the stored style is what the app sees.
pub fn personality_snapshot(ctx: &Ctx) -> Value {
    let loaded = settings::load(ctx, PERSONALITY_SECTION);
    let style = loaded
        .get("responseStyle")
        .and_then(Value::as_str)
        .filter(|style| *style == "natural" || *style == "classic")
        .unwrap_or("natural");
    json!({"responseStyle": style})
}

/// `POST /v1/admin/host/personality/update`: store the response style
/// and echo the snapshot.
pub async fn personality_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let style = body
        .as_object()
        .and_then(|obj| obj.get("responseStyle"))
        .and_then(Value::as_str)
        .filter(|style| *style == "natural" || *style == "classic")
        .ok_or_else(|| invalid_request("host personality responseStyle is invalid"))?
        .to_string();
    let stored = style.clone();
    settings::mutate(ctx, PERSONALITY_SECTION, move |doc| {
        doc.as_object_mut()
            .ok_or_else(|| RpcError::host_error("host personality unavailable"))?
            .insert("responseStyle".to_string(), json!(stored));
        Ok(())
    })
    .await?;
    Ok(json!({"responseStyle": style}))
}

/// `serverName` is at most 32 UTF-16 units (`string(32)` in the codec);
/// the logo data at most 699052 (`LOGO_BASE64_LIMIT`).
const SERVER_NAME_LIMIT: usize = 32;
const LOGO_DATA_LIMIT: usize = 699_052;

const LOGO_MIME_TYPES: [&str; 3] = ["image/png", "image/jpeg", "image/webp"];

/// `POST /v1/admin/host/identity`: merge the provided name/logo into
/// the `host-admin` section and answer `{}`.
pub async fn identity(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let updates = parse_identity(body)?;
    settings::mutate(ctx, IDENTITY_SECTION, |doc| {
        let root = doc
            .as_object_mut()
            .ok_or_else(|| RpcError::host_error("host identity unavailable"))?;
        for (key, value) in updates {
            root.insert(key, value);
        }
        Ok(())
    })
    .await?;
    Ok(json!({}))
}

/// Optional `serverName` (≤32 UTF-16 units) and `logo` (null or
/// `{mimeType, data}`); unknown keys are dropped, like the codec.
fn parse_identity(body: &Value) -> Result<Vec<(String, Value)>, RpcError> {
    let body = body
        .as_object()
        .ok_or_else(|| invalid_request("host identity body must be an object"))?;
    let mut updates = Vec::new();
    if let Some(name) = body.get("serverName") {
        let name = name
            .as_str()
            .filter(|name| utf16_len_ok(name, SERVER_NAME_LIMIT))
            .ok_or_else(|| invalid_request("host identity serverName is invalid"))?;
        updates.push(("serverName".to_string(), json!(name)));
    }
    if let Some(logo) = body.get("logo") {
        if logo.is_null() {
            updates.push(("logo".to_string(), json!(null)));
        } else {
            let mime = logo
                .get("mimeType")
                .and_then(Value::as_str)
                .filter(|mime| LOGO_MIME_TYPES.contains(mime))
                .ok_or_else(|| invalid_request("host identity logo mimeType is invalid"))?;
            let data = logo
                .get("data")
                .and_then(Value::as_str)
                .filter(|data| utf16_len_ok(data, LOGO_DATA_LIMIT))
                .ok_or_else(|| invalid_request("host identity logo data is invalid"))?;
            updates.push(("logo".to_string(), json!({"mimeType": mime, "data": data})));
        }
    }
    Ok(updates)
}

// ---------------------------------------------------------------------------
// Remote chat content (`remote-chat-content-v1`)
// ---------------------------------------------------------------------------

/// The stored flag, defaulting to `true` (the Bun default) when nothing
/// (or nothing valid) is stored.
pub fn remote_chat_content_snapshot(ctx: &Ctx) -> Value {
    let enabled = settings::load(ctx, REMOTE_CHAT_CONTENT_SECTION)
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    json!({"enabled": enabled})
}

/// `POST /v1/host/remote-chat-content`: answer the `{enabled}`
/// snapshot. The body is the codec's `empty`; any object is accepted,
/// like the other settings reads.
pub async fn remote_chat_content(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(remote_chat_content_snapshot(ctx))
}

/// `POST /v1/admin/host/remote-chat-content/update`: store
/// `{enabled: bool}` and echo the snapshot.
pub async fn remote_chat_content_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let enabled = body
        .get("enabled")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("remote chat content enabled is invalid"))?;
    let saved = settings::mutate(ctx, REMOTE_CHAT_CONTENT_SECTION, move |doc| {
        doc.as_object_mut()
            .ok_or_else(|| RpcError::host_error("remote chat content unavailable"))?
            .insert("enabled".to_string(), json!(enabled));
        Ok(())
    })
    .await?;
    let enabled = saved
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    Ok(json!({"enabled": enabled}))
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
            "requestId": format!("host-admin-{}", new_uuid()),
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

    #[tokio::test]
    async fn appearance_round_trip_and_rejects_bad_shapes() {
        let dir = scratch("host-admin-appearance");
        let ctx = ctx_for(&dir);

        // Set a shape with a colour; the stored section mirrors it.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/appearance",
            json!({"appearance": {"shape": "squircle", "color": "#00ff88"}}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(frame["result"]["body"], json!({}));
        assert_eq!(
            settings::load(&ctx, APPEARANCE_SECTION)["appearance"],
            json!({"shape": "squircle", "color": "#00ff88"})
        );

        // Null clears the appearance.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/appearance",
            json!({"appearance": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(
            settings::load(&ctx, APPEARANCE_SECTION)["appearance"],
            json!(null)
        );

        // Malformed bodies are 400 and leave the stored value untouched.
        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({}),
            json!({"appearance": {"shape": "squircle"}}),
            json!({"appearance": {"color": "#00ff88"}}),
            json!({"appearance": {"shape": "blob", "color": null}}),
            json!({"appearance": {"shape": "squircle", "color": "#00FF88"}}),
            json!({"appearance": {"shape": "squircle", "color": "00ff88"}}),
            json!({"appearance": {"shape": "squircle", "color": "#00ff8"}}),
            json!({"appearance": {"shape": "squircle", "color": 7}}),
            json!({"appearance": "squircle"}),
        ] {
            let frame = rpc(&ctx, "POST", "/v1/admin/host/appearance", body.clone()).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }
        assert_eq!(
            settings::load(&ctx, APPEARANCE_SECTION)["appearance"],
            json!(null),
            "a rejected write must not touch the stored appearance"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn personality_update_round_trip_and_rejects_bad_styles() {
        let dir = scratch("host-admin-personality");
        let ctx = ctx_for(&dir);

        // The settings route answers the default before any update.
        let frame = rpc(&ctx, "POST", "/v1/host/personality", json!({})).await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(frame["result"]["body"], json!({"responseStyle": "natural"}));

        // Update to classic; the update echoes the snapshot and the
        // settings route now answers the stored style.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/personality/update",
            json!({"responseStyle": "classic"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(frame["result"]["body"], json!({"responseStyle": "classic"}));
        let frame = rpc(&ctx, "POST", "/v1/host/personality", json!({})).await;
        assert_eq!(frame["result"]["body"], json!({"responseStyle": "classic"}));

        // Back to natural.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/personality/update",
            json!({"responseStyle": "natural"}),
        )
        .await;
        assert_eq!(frame["result"]["body"], json!({"responseStyle": "natural"}));

        // Malformed bodies are 400 and leave the stored style untouched.
        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({}),
            json!({"responseStyle": "casual"}),
            json!({"responseStyle": 7}),
            json!({"responseStyle": null}),
        ] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/admin/host/personality/update",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }
        let frame = rpc(&ctx, "POST", "/v1/host/personality", json!({})).await;
        assert_eq!(
            frame["result"]["body"],
            json!({"responseStyle": "natural"}),
            "a rejected update must not touch the stored style"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn identity_stores_name_and_logo_and_rejects_bad_values() {
        let dir = scratch("host-admin-identity");
        let ctx = ctx_for(&dir);

        // Name and logo together; the stored section mirrors them.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/identity",
            json!({
                "serverName": "DeiviCel",
                "logo": {"mimeType": "image/png", "data": "iVBORw0KGgo="},
            }),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(frame["result"]["body"], json!({}));
        assert_eq!(
            settings::load(&ctx, IDENTITY_SECTION),
            json!({
                "serverName": "DeiviCel",
                "logo": {"mimeType": "image/png", "data": "iVBORw0KGgo="},
            })
        );

        // Clearing the logo leaves the name untouched (merge, not replace).
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/identity",
            json!({"logo": null}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(
            settings::load(&ctx, IDENTITY_SECTION),
            json!({"serverName": "DeiviCel", "logo": null})
        );

        // An empty update changes nothing.
        let frame = rpc(&ctx, "POST", "/v1/admin/host/identity", json!({})).await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(
            settings::load(&ctx, IDENTITY_SECTION),
            json!({"serverName": "DeiviCel", "logo": null})
        );

        // Malformed bodies are 400 and leave the stored identity untouched.
        let long_name = "x".repeat(33);
        let long_data = "A".repeat(699_053);
        let emoji_name = "😀".repeat(17);
        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({"serverName": 7}),
            json!({"serverName": long_name}),
            json!({"serverName": emoji_name}),
            json!({"logo": 7}),
            json!({"logo": {"mimeType": "image/gif", "data": "AAAA"}}),
            json!({"logo": {"mimeType": "image/png"}}),
            json!({"logo": {"data": "AAAA"}}),
            json!({"logo": {"mimeType": "image/png", "data": long_data}}),
        ] {
            let frame = rpc(&ctx, "POST", "/v1/admin/host/identity", body.clone()).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }
        assert_eq!(
            settings::load(&ctx, IDENTITY_SECTION),
            json!({"serverName": "DeiviCel", "logo": null}),
            "a rejected write must not touch the stored identity"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn remote_chat_content_defaults_to_enabled_and_round_trips() {
        let dir = scratch("host-admin-remote-chat-content");
        let ctx = ctx_for(&dir);

        // Fresh install: enabled (the Bun default).
        let frame = rpc(&ctx, "POST", "/v1/host/remote-chat-content", json!({})).await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(frame["result"]["body"], json!({"enabled": true}));

        // Disable; the update echoes the snapshot and the read follows.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/remote-chat-content/update",
            json!({"enabled": false}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        assert_eq!(frame["result"]["body"], json!({"enabled": false}));
        let frame = rpc(&ctx, "POST", "/v1/host/remote-chat-content", json!({})).await;
        assert_eq!(frame["result"]["body"], json!({"enabled": false}));
        assert_eq!(
            settings::load(&ctx, REMOTE_CHAT_CONTENT_SECTION),
            json!({"enabled": false})
        );

        // Back to enabled.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/remote-chat-content/update",
            json!({"enabled": true}),
        )
        .await;
        assert_eq!(frame["result"]["body"], json!({"enabled": true}));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn remote_chat_content_update_rejects_bad_values() {
        let dir = scratch("host-admin-remote-chat-content-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({}),
            json!({"enabled": "yes"}),
            json!({"enabled": 1}),
            json!({"enabled": null}),
        ] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/admin/host/remote-chat-content/update",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }
        // Nothing stored: the read still answers the default.
        let frame = rpc(&ctx, "POST", "/v1/host/remote-chat-content", json!({})).await;
        assert_eq!(frame["result"]["body"], json!({"enabled": true}));

        let _ = std::fs::remove_dir_all(&dir);
    }
}
