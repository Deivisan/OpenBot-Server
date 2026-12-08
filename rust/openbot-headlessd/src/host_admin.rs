//! Host admin settings — `host-appearance-v1`, `host-personality-v1`
//! (update) and `host-admin-v1` (identity), persisted in settings sections.
//!
//! - `POST /v1/admin/host/appearance` (`host-appearance-v1`): the app sets
//!   the server appearance — `{appearance: {shape, color} | null}` — and the
//!   host stores it in the `host-appearance` section. The response is `{}`.
//!   Shapes and the `#rrggbb` colour follow `host-appearance-v1.ts`.
//!
//! All three capabilities are announced: every route of each codec is
//! served. Shapes confirmed against `packages/contracts` (fork-recon §2):
//! `host-appearance-v1.ts`, `host-personality-v1.ts`, `host-admin-v1.ts`.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod host_admin` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `utf16_len_ok`).

use super::settings;
use super::*;

const APPEARANCE_SECTION: &str = "host-appearance";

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
pub(super) async fn appearance(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let appearance = parse_appearance(body)?;
    settings::mutate(ctx, APPEARANCE_SECTION, |doc| {
        doc.as_object_mut()
            .expect("settings doc is an object")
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
}
