//! `storage-channel-v1` routes (contracts
//! `team-protocol/storage-channel-v1.ts`):
//!
//! * `POST /v1/storage/channel-files` `{channelId, force?}` ->
//!   `{channelId, scannedAt, files, truncated}`; the file rows are
//!   `list(file, 2_000)` with the codec enums `kind {image,file}`,
//!   `previewKind {image,pdf,text,none}`, `source {attachment,generated}` and
//!   `status {available,missing}`.
//!
//! The codec has exactly one route: a read. There is no per-channel quota
//! update route and no persisted quota state to write, so nothing here
//! touches `<userData>/settings/storage-quotas.json`; the "quota" framing in
//! the roadmap refers to the per-channel scan limit this route enforces by
//! filtering the real attachment drafts to the requested channel.
//!
//! The Rust host has no channel store: `projection_channels` rows exist but
//! nothing populates them, and channel message/attachment placements are not
//! projected (see `load_channels` in `rpc.rs`). Mirroring the Bun scan's
//! scope split, the filter is over the same rows `storage::list_files`
//! produces (`pub(super)`, not duplicated here): a draft is in scope when its
//! own id equals the requested `channelId` (the unit the host actually
//! stores files under) or when its metadata names that channel. A channel
//! with no matching drafts answers an empty list. `GET` is accepted as a
//! method variance, like the other POST-only reads.

use std::collections::BTreeMap;
use std::fs;
use std::path::Path;

use serde_json::{json, Value};

use crate::rpc::Ctx;
use crate::storage::{self, StorageError};

/// Codec `list(file, 2_000)` bound, shared with `storage.rs`.
const MAX_FILES: usize = storage::MAX_FILES;

/// Wire strings for the codec's `oneOf` enums (asserted against real rows in
/// tests; production rows come from `storage::file_row`).
#[cfg_attr(not(test), allow(dead_code))]
const KIND_IMAGE: &str = "image";
#[cfg_attr(not(test), allow(dead_code))]
const KIND_FILE: &str = "file";
#[cfg_attr(not(test), allow(dead_code))]
const PREVIEW_IMAGE: &str = "image";
#[cfg_attr(not(test), allow(dead_code))]
const PREVIEW_PDF: &str = "pdf";
#[cfg_attr(not(test), allow(dead_code))]
const PREVIEW_TEXT: &str = "text";
#[cfg_attr(not(test), allow(dead_code))]
const PREVIEW_NONE: &str = "none";
#[cfg_attr(not(test), allow(dead_code))]
const SOURCE_ATTACHMENT: &str = "attachment";
#[cfg_attr(not(test), allow(dead_code))]
const SOURCE_GENERATED: &str = "generated";
#[cfg_attr(not(test), allow(dead_code))]
const STATUS_AVAILABLE: &str = "available";
#[cfg_attr(not(test), allow(dead_code))]
const STATUS_MISSING: &str = "missing";

fn invalid(message: &str) -> StorageError {
    StorageError {
        code: "invalid_request".to_string(),
        message: message.to_string(),
        status: 400,
    }
}

/// Codec `identifier`: non-empty, <= 128 chars. The storage identifier rule
/// is stricter (no separators, no dots), so a traversal attempt fails here
/// before any filesystem access.
fn channel_id(body: &Value) -> Result<String, StorageError> {
    body.get("channelId")
        .and_then(Value::as_str)
        .filter(|id| storage::is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid("channelId is invalid"))
}

/// Codec request `{channelId, force?}`: `force` is a boolean when present.
fn force_flag(body: &Value) -> Result<bool, StorageError> {
    match body.get("force") {
        None | Some(Value::Null) => Ok(false),
        Some(Value::Bool(flag)) => Ok(*flag),
        _ => Err(invalid("force is invalid")),
    }
}

/// One draft metadata file (`<drafts>/<id>.json`), when it names `channel_id`
/// as its owning channel. Only read, never followed outside `<drafts>`.
fn metadata_channel(drafts: &Path, id: &str) -> Option<String> {
    let text = fs::read_to_string(drafts.join(format!("{id}.json"))).ok()?;
    let meta: Value = serde_json::from_str(&text).ok()?;
    meta.get("id")
        .and_then(Value::as_str)
        .filter(|v| *v == id)?;
    meta.get("channelId")
        .and_then(Value::as_str)
        .filter(|c| storage::is_identifier(c))
        .map(str::to_string)
}

/// The real per-channel scan: `storage::list_files` rows filtered to the
/// requested channel, capped at the codec list bound (largest first, like
/// the Bun scan). Rows carry the codec enums already (`file_row` maps the
/// attachment summary through `crate::files::attachment_json`).
fn channel_files(base: &Path, channel_id: &str) -> (Vec<Value>, bool) {
    let drafts = base.join("attachment-drafts");
    let all = storage::list_files(base);
    let mut member: BTreeMap<String, bool> = BTreeMap::new();
    for row in &all {
        let Some(id) = row.get("id").and_then(Value::as_str).map(str::to_string) else {
            continue;
        };
        member.insert(id, false);
    }
    // Own-id membership: the draft dir id is the storage unit the host owns.
    if member.contains_key(channel_id) {
        member.insert(channel_id.to_string(), true);
    }
    // Metadata membership: drafts whose metadata names this channel.
    if let Ok(entries) = fs::read_dir(&drafts) {
        let mut names: Vec<String> = entries
            .flatten()
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        names.sort();
        for name in names {
            let Some(id) = name.strip_suffix(".json") else {
                continue;
            };
            if !storage::is_identifier(id) || !member.contains_key(id) {
                continue;
            }
            if metadata_channel(&drafts, id).as_deref() == Some(channel_id) {
                member.insert(id.to_string(), true);
            }
        }
    }

    let mut rows: Vec<Value> = all
        .into_iter()
        .filter(|row| {
            row.get("id")
                .and_then(Value::as_str)
                .is_some_and(|id| member.get(id) == Some(&true))
        })
        .collect();
    rows.sort_by(|a, b| {
        let size = |row: &Value| row.get("size").and_then(Value::as_u64).unwrap_or(0);
        size(b).cmp(&size(a))
    });
    let truncated = rows.len() > MAX_FILES;
    rows.truncate(MAX_FILES);
    (rows, truncated)
}

/// `POST /v1/storage/channel-files` handler (see module doc).
pub fn channel_files_route(ctx: &Ctx, body: &Value) -> Result<Value, StorageError> {
    if body.as_object().is_none() {
        return Err(invalid("storage channel request must be an object"));
    }
    let channel_id = channel_id(body)?;
    let _force = force_flag(body)?; // accepted per codec; no cache to bypass
    let base = storage::base_dir(&ctx.user_data);
    let (files, truncated) = channel_files(&base, &channel_id);
    Ok(json!({
        "channelId": channel_id,
        "scannedAt": chrono::Utc::now().format("%Y-%m-%dT%H:%M:%S%.3fZ").to_string(),
        "files": files,
        "truncated": truncated,
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::acp::Acp;
    use crate::storage::StorageError as SE;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!("{prefix}-{}-{nanos}", std::process::id()));
        fs::create_dir_all(&dir).expect("create scratch dir");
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

    fn http_request(request_id: &str, method: &str, path: &str, body: Value) -> String {
        json!({
            "version": 2,
            "type": "request",
            "requestId": request_id,
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        })
        .to_string()
    }

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    async fn rpc(ctx: &Ctx, id: &str, method: &str, path: &str, body: Value) -> Value {
        only_rpc_frame(
            &crate::rpc::handle_text(ctx, "rpc", &http_request(id, method, path, body)).await,
        )
    }

    fn write(path: &Path, bytes: usize) {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent).expect("parent dir");
        }
        fs::write(path, vec![b'x'; bytes]).expect("write file");
    }

    /// Test 1 — round-trip shape: a read for the channel returns the codec
    /// response with the saved scan (`scannedAt`, `files`, `truncated`),
    /// and a repeat read returns the same rows (scan is stable, no quota
    /// state to drift).
    #[tokio::test]
    async fn quotas_channel_files_round_trip() {
        let dir = scratch("quotas-roundtrip");
        let ctx = ctx_for(&dir);
        write(&dir.join("attachment-drafts/chan1/note.txt"), 12);

        let first = rpc(
            &ctx,
            "q1",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1", "force": true}),
        )
        .await;
        assert_eq!(first["result"]["status"], 200, "{first}");
        let body = &first["result"]["body"];
        assert_eq!(body["channelId"], "chan1");
        assert_eq!(body["truncated"], false);
        assert!(body["scannedAt"].as_str().is_some_and(|s| !s.is_empty()));
        let files = body["files"].as_array().expect("files array");
        assert_eq!(files.len(), 1, "{body}");
        assert_eq!(files[0]["id"], "chan1");

        let second = rpc(
            &ctx,
            "q2",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1"}),
        )
        .await;
        assert_eq!(second["result"]["status"], 200, "{second}");
        assert_eq!(
            second["result"]["body"]["files"],
            first["result"]["body"]["files"]
        );
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 2 — invalid values: missing/invalid `channelId` (incl. traversal)
    /// and a non-boolean `force` are 400 `invalid_request`.
    #[tokio::test]
    async fn quotas_channel_files_rejects_invalid_input() {
        let dir = scratch("quotas-invalid");
        let ctx = ctx_for(&dir);

        for (id, body) in [
            ("q3", json!({})),
            ("q4", json!({"channelId": "../../etc/passwd"})),
            ("q5", json!({"channelId": "/etc/passwd"})),
            ("q6", json!({"channelId": "chan1", "force": "yes"})),
            ("q7", json!({"channelId": 42})),
        ] {
            let frame = rpc(&ctx, id, "POST", "/v1/storage/channel-files", body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400, "{frame}");
        }
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 3 — defaults without a 500: no drafts dir, no metadata file, and
    /// a corrupt metadata JSON all degrade to an empty scan (or the bare-dir
    /// rows), never an error.
    #[tokio::test]
    async fn quotas_channel_files_corrupt_metadata_falls_back_to_defaults() {
        let dir = scratch("quotas-corrupt");
        let ctx = ctx_for(&dir);

        // No attachment-drafts at all: empty, not an error.
        let frame = rpc(
            &ctx,
            "q8",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"]["files"].as_array().unwrap().len(),
            0
        );

        // Corrupt metadata: the bare-dir row still shows (store defaults),
        // and a garbage channelId field never matches a different channel.
        write(&dir.join("attachment-drafts/chan1/note.txt"), 5);
        fs::write(dir.join("attachment-drafts/chan1.json"), b"{not json").unwrap();
        let frame = rpc(
            &ctx,
            "q9",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let files = frame["result"]["body"]["files"].as_array().expect("files");
        assert_eq!(files.len(), 1, "{frame}");

        let frame = rpc(
            &ctx,
            "qa",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "other-chan"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"]["files"].as_array().unwrap().len(),
            0
        );
        let _ = fs::remove_dir_all(&dir);
    }

    /// Test 4 — real scan: a draft created in userData appears in the
    /// channel response with the codec enums and the real byte size, and a
    /// metadata-named channel membership is honored.
    #[tokio::test]
    async fn quotas_channel_files_uses_real_scan() {
        let dir = scratch("quotas-scan");
        let ctx = ctx_for(&dir);
        write(&dir.join("attachment-drafts/att9/report.pdf"), 34);
        let meta = json!({
            "id": "att9",
            "name": "report.pdf",
            "size": 34,
            "mimeType": "application/pdf",
            "createdAt": "2026-12-07T00:00:00.000Z",
            "path": dir.join("attachment-drafts/att9/report.pdf").to_string_lossy(),
            "channelId": "chan9",
        });
        fs::write(
            dir.join("attachment-drafts/att9.json"),
            serde_json::to_string(&meta).unwrap(),
        )
        .unwrap();

        let frame = rpc(
            &ctx,
            "qb",
            "POST",
            "/v1/storage/channel-files",
            json!({"channelId": "chan9"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        let files = body["files"].as_array().expect("files array");
        assert_eq!(files.len(), 1, "{body}");
        let file = &files[0];
        assert_eq!(file["id"], "att9");
        assert_eq!(file["name"], "report.pdf");
        assert_eq!(file["size"], 34);
        assert_eq!(file["mimeType"], "application/pdf");
        assert!(matches!(
            file["kind"].as_str(),
            Some(KIND_IMAGE) | Some(KIND_FILE)
        ));
        assert!(matches!(
            file["previewKind"].as_str(),
            Some(PREVIEW_IMAGE) | Some(PREVIEW_PDF) | Some(PREVIEW_TEXT) | Some(PREVIEW_NONE)
        ));
        assert!(matches!(
            file["source"].as_str(),
            Some(SOURCE_ATTACHMENT) | Some(SOURCE_GENERATED)
        ));
        assert!(matches!(
            file["status"].as_str(),
            Some(STATUS_AVAILABLE) | Some(STATUS_MISSING)
        ));
        assert_eq!(file["status"], STATUS_AVAILABLE);
        assert_eq!(file["deletable"], true);
        assert!(file["agentId"].is_null());
        assert!(file["conversation"].is_null());
        assert!(file["messageId"].is_null());
        let _ = fs::remove_dir_all(&dir);
    }

    /// Direct-handler defaults: empty body object is a 400, and an unknown
    /// channel on an empty store returns the empty codec shape.
    #[test]
    fn quotas_handler_defaults_without_panicking() {
        let dir = scratch("quotas-direct");
        let ctx = ctx_for(&dir);
        let err: SE = channel_files_route(&ctx, &json!({})).unwrap_err();
        assert_eq!(err.status, 400);
        let ok = match channel_files_route(&ctx, &json!({"channelId": "chan-missing"})) {
            Ok(value) => value,
            Err(err) => panic!("expected ok, got {}: {}", err.code, err.message),
        };
        assert_eq!(ok["channelId"], "chan-missing");
        assert_eq!(ok["files"].as_array().unwrap().len(), 0);
        assert_eq!(ok["truncated"], false);
        let _ = fs::remove_dir_all(&dir);
    }
}
