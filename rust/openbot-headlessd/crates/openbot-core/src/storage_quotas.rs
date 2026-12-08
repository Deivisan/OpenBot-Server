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
//! produces (`pub`, not duplicated here): a draft is in scope when its
//! own id equals the requested `channelId` (the unit the host actually
//! stores files under) or when its metadata names that channel. A channel
//! with no matching drafts answers an empty list. `GET` is accepted as a
//! method variance, like the other POST-only reads.

use std::collections::BTreeMap;
use std::fs;
use std::path::Path;

use serde_json::{json, Value};

use crate::storage::{self, StorageError};
use crate::Ctx;

/// Codec `list(file, 2_000)` bound, shared with `storage.rs`.
const MAX_FILES: usize = storage::MAX_FILES;

/// Wire strings for the codec's `oneOf` enums (asserted against real rows in
/// tests; production rows come from `storage::file_row`).
#[cfg_attr(not(test), allow(dead_code))]
pub const KIND_IMAGE: &str = "image";
#[cfg_attr(not(test), allow(dead_code))]
pub const KIND_FILE: &str = "file";
#[cfg_attr(not(test), allow(dead_code))]
pub const PREVIEW_IMAGE: &str = "image";
#[cfg_attr(not(test), allow(dead_code))]
pub const PREVIEW_PDF: &str = "pdf";
#[cfg_attr(not(test), allow(dead_code))]
pub const PREVIEW_TEXT: &str = "text";
#[cfg_attr(not(test), allow(dead_code))]
pub const PREVIEW_NONE: &str = "none";
#[cfg_attr(not(test), allow(dead_code))]
pub const SOURCE_ATTACHMENT: &str = "attachment";
#[cfg_attr(not(test), allow(dead_code))]
pub const SOURCE_GENERATED: &str = "generated";
#[cfg_attr(not(test), allow(dead_code))]
pub const STATUS_AVAILABLE: &str = "available";
#[cfg_attr(not(test), allow(dead_code))]
pub const STATUS_MISSING: &str = "missing";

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

// NOTE: HTTP-surface tests moved to openbot-rpc (src/core_http_tests.rs)
// in the crate split: openbot-core cannot dev-depend on openbot-rpc
// (dev-dep cycle duplicates the core types under test).
