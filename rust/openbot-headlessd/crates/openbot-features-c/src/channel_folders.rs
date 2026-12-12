//! Channel folders (`channel-folders-v1`): folders a channel reads as
//! context, plus a directory browser.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/` in the fork
//! (`channel-folders-v1.ts`):
//! * `POST /v1/admin/channels/folders` (`{channelId}` ->
//!   `{folders: [{path, found}]}`).
//! * `POST /v1/admin/channels/folders/add` (`{channelId, path}` ->
//!   a folder change).
//! * `POST /v1/admin/channels/folders/remove` (`{channelId, path}` ->
//!   a folder change).
//! * `POST /v1/admin/channels/folders/browse`
//!   (`{channelId, path | null}` -> `{path, parentPath, entries,
//!   truncated, home, volumes}`).
//!
//! A folder change is `{outcome, path, ...}`: `added` (the folder was
//! added; `replaced` lists the folders it subsumed), `removed`,
//! `covered` (the path is already inside an existing folder; `folder`
//! names the covering folder) or `refused` (`refusal` is `protected`,
//! `missing` or `limit`). The `list` in every change is the folder list
//! after the change.
//!
//! The store is the `channel-folders` settings section
//! (`{channelId: [path, ...]}`, at most 8 folders per channel — the
//! codec's folder list limit). Paths are stored resolved to absolute
//! (lexically normalised, symlinks kept); `found` is recomputed on read,
//! so a folder deleted on disk shows as not found instead of vanishing
//! from the list. Browse only walks the workspace root and home (the
//! same accessible area as `workspace-directory` in `host_files.rs`);
//! anything else is a 404, a file is a 400.
//!
//! All four routes work, so the capability is announced.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `utf16_len_ok`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::path::{Component, Path, PathBuf};

/// Settings section holding `{channelId: [absolute path, ...]}`.
const CHANNEL_FOLDERS_SECTION: &str = "channel-folders";
/// Codec bounds: at most 8 folders per channel, paths at most 4096
/// characters, browse entries at most 500.
const FOLDER_LIMIT: usize = 8;
const PATH_LIMIT: usize = 4_096;
const BROWSE_LIMIT: usize = 500;

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn required_id(body: &Value, key: &str, what: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{what} {key} is required")))
}

fn required_path(body: &Value, what: &str) -> Result<String, RpcError> {
    body.get("path")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|value| !value.is_empty() && utf16_len_ok(value, PATH_LIMIT))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{what} path is required (<=4096 characters)")))
}

fn home_dir() -> String {
    std::env::var("HOME").unwrap_or_else(|_| "/var/lib/openbot".to_string())
}

/// Lexically normalised absolute path (`.` dropped, `..` popped where
/// possible); no filesystem access, so symlinks stay unresolved here.
fn normalize_lexical(path: &Path) -> PathBuf {
    let mut out = PathBuf::new();
    for component in path.components() {
        match component {
            Component::CurDir => {}
            Component::ParentDir => {
                out.pop();
            }
            other => out.push(other.as_os_str()),
        }
    }
    if out.as_os_str().is_empty() {
        out.push("/");
    }
    out
}

/// Absolute, lexically normalised workdir (the agent workspace root).
fn workspace_root(ctx: &Ctx) -> PathBuf {
    let absolute = if ctx.workdir.is_absolute() {
        ctx.workdir.clone()
    } else {
        std::env::current_dir()
            .unwrap_or_else(|_| PathBuf::from("/"))
            .join(&ctx.workdir)
    };
    normalize_lexical(&absolute)
}

fn is_within(root: &Path, path: &Path) -> bool {
    path == root || path.starts_with(root)
}

/// Resolve a browse/add path: `~/…` goes under home, absolute is as-is,
/// anything else is under the workspace root.
fn resolve_input(ctx: &Ctx, input: &str) -> PathBuf {
    let value = input.trim().replace('\\', "/");
    let value = value.trim();
    let root = workspace_root(ctx);
    let home = home_dir();
    if value == "~" {
        return PathBuf::from(&home);
    }
    if let Some(rest) = value.strip_prefix("~/") {
        return PathBuf::from(&home).join(rest);
    }
    if value.starts_with('/') {
        return normalize_lexical(Path::new(value));
    }
    normalize_lexical(&root.join(value))
}

/// Well-formed stored folders only; a damaged section degrades to empty
/// (the store is only ever written by this module).
fn stored_folders(doc: &Value, channel_id: &str) -> Vec<String> {
    let Some(list) = doc.get(channel_id).and_then(Value::as_array) else {
        return Vec::new();
    };
    list.iter()
        .filter_map(|item| item.as_str().map(str::to_string))
        .filter(|path| !path.is_empty() && utf16_len_ok(path, PATH_LIMIT))
        .collect()
}

/// The folder list for a channel, with `found` recomputed live.
fn folder_list(folders: &[String]) -> Value {
    json!({
        "folders": folders
            .iter()
            .map(|path| json!({"path": path, "found": Path::new(path).is_dir()}))
            .collect::<Vec<Value>>(),
    })
}

/// `POST /v1/admin/channels/folders`: the stored folders for a channel.
pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "channel folders")?;
    let channel_id = required_id(body, "channelId", "channel folders")?;
    let folders = stored_folders(&settings::load(ctx, CHANNEL_FOLDERS_SECTION), &channel_id);
    Ok(folder_list(&folders))
}

/// `POST /v1/admin/channels/folders/add`: add a folder, subsuming any
/// stored folder inside it; covered and refused cases per the codec.
pub async fn add(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "channel folders add")?;
    let channel_id = required_id(body, "channelId", "channel folders add")?;
    let input = required_path(body, "channel folders add")?;
    let resolved = resolve_input(ctx, &input);
    let path = resolved.to_string_lossy().into_owned();
    let root = workspace_root(ctx);
    let home = PathBuf::from(home_dir());
    let mut change: Option<Value> = None;
    settings::mutate(ctx, CHANNEL_FOLDERS_SECTION, |doc| {
        let mut folders = stored_folders(doc, &channel_id);
        change = Some(if !resolved.is_dir() {
            json!({
                "outcome": "refused",
                "path": path,
                "refusal": "missing",
                "list": folder_list(&folders),
            })
        } else if !is_within(&root, &resolved) && !is_within(&home, &resolved) {
            json!({
                "outcome": "refused",
                "path": path,
                "refusal": "protected",
                "list": folder_list(&folders),
            })
        } else if folders.len() >= FOLDER_LIMIT {
            json!({
                "outcome": "refused",
                "path": path,
                "refusal": "limit",
                "list": folder_list(&folders),
            })
        } else if let Some(covering) = folders
            .iter()
            .find(|existing| *existing == &path || path.starts_with(&format!("{existing}/")))
        {
            json!({
                "outcome": "covered",
                "path": path,
                "folder": covering,
                "list": folder_list(&folders),
            })
        } else {
            let replaced: Vec<String> = folders
                .iter()
                .filter(|existing| existing.starts_with(&format!("{path}/")))
                .cloned()
                .collect();
            folders.retain(|existing| !replaced.contains(existing));
            folders.push(path.clone());
            let list = folder_list(&folders);
            let mut map = doc.as_object().cloned().unwrap_or_default();
            map.insert(channel_id.clone(), json!(folders));
            *doc = Value::Object(map);
            json!({
                "outcome": "added",
                "path": path,
                "replaced": replaced,
                "list": list,
            })
        });
        Ok(())
    })
    .await?;
    change.ok_or_else(|| invalid_request("channel folders add failed"))
}

/// `POST /v1/admin/channels/folders/remove`: drop a stored folder.
pub async fn remove(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "channel folders remove")?;
    let channel_id = required_id(body, "channelId", "channel folders remove")?;
    let input = required_path(body, "channel folders remove")?;
    let resolved = resolve_input(ctx, &input);
    let path = resolved.to_string_lossy().into_owned();
    let mut removed = false;
    let doc = settings::mutate(ctx, CHANNEL_FOLDERS_SECTION, |doc| {
        let mut folders = stored_folders(doc, &channel_id);
        if let Some(position) = folders.iter().position(|existing| *existing == path) {
            folders.remove(position);
            let mut map = doc.as_object().cloned().unwrap_or_default();
            map.insert(channel_id.clone(), json!(folders));
            *doc = Value::Object(map);
            removed = true;
        }
        Ok(())
    })
    .await?;
    let folders = stored_folders(&doc, &channel_id);
    if removed {
        Ok(json!({
            "outcome": "removed",
            "path": path,
            "list": folder_list(&folders),
        }))
    } else {
        Ok(json!({
            "outcome": "refused",
            "path": path,
            "refusal": "missing",
            "list": folder_list(&folders),
        }))
    }
}

/// `POST /v1/admin/channels/folders/browse`: list one directory (the
/// workspace root when `path` is null). Missing or outside paths are 404;
/// a file is a 400.
pub async fn browse(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "channel folders browse")?;
    let channel_id = required_id(body, "channelId", "channel folders browse")?;
    let _ = channel_id;
    let root = workspace_root(ctx);
    let home = home_dir();
    let candidate = match body.get("path") {
        None | Some(Value::Null) => root.clone(),
        Some(Value::String(input)) if utf16_len_ok(input, PATH_LIMIT) => resolve_input(ctx, input),
        Some(_) => {
            return Err(invalid_request(
                "channel folders browse path must be null or a string (<=4096 characters)",
            ));
        }
    };
    let canonical = std::fs::canonicalize(&candidate)
        .map_err(|_| RpcError::new("not_found", "channel folder path not found", 404))?;
    let root_canonical = std::fs::canonicalize(&root).unwrap_or_else(|_| root.clone());
    let home_canonical = std::fs::canonicalize(&home).unwrap_or_else(|_| home.clone().into());
    let accessible =
        |target: &Path| is_within(&root_canonical, target) || is_within(&home_canonical, target);
    if !accessible(&canonical) {
        return Err(RpcError::new(
            "not_found",
            "channel folder path outside the workspace",
            404,
        ));
    }
    let metadata = std::fs::metadata(&canonical)
        .map_err(|_| RpcError::new("not_found", "channel folder path not found", 404))?;
    if !metadata.is_dir() {
        return Err(invalid_request("channel folder path is not a directory"));
    }
    let mut candidates: Vec<(String, PathBuf, bool)> = Vec::new();
    if let Ok(read) = std::fs::read_dir(&canonical) {
        for entry in read.flatten() {
            let Some(name) = entry.file_name().to_str().map(str::to_string) else {
                continue;
            };
            if name.contains('\\') {
                continue;
            }
            let link = entry.path();
            let Ok(file_type) = entry.file_type() else {
                continue;
            };
            if file_type.is_symlink() {
                let Ok(target) = std::fs::canonicalize(&link) else {
                    continue;
                };
                if !accessible(&target) {
                    continue;
                }
                let Ok(target_metadata) = std::fs::metadata(&target) else {
                    continue;
                };
                if target_metadata.is_dir() {
                    candidates.push((name, link, true));
                } else if target_metadata.is_file() {
                    candidates.push((name, link, false));
                }
            } else if file_type.is_dir() {
                candidates.push((name, link.clone(), true));
            } else if file_type.is_file() {
                candidates.push((name, link.clone(), false));
            }
        }
    }
    candidates.sort_by(|left, right| {
        right
            .2
            .cmp(&left.2)
            .then_with(|| left.0.to_lowercase().cmp(&right.0.to_lowercase()))
    });
    let truncated = candidates.len() > BROWSE_LIMIT;
    candidates.truncate(BROWSE_LIMIT);
    let entries: Vec<Value> = candidates
        .iter()
        .map(|(name, link, _)| json!({"name": name, "path": link.to_string_lossy()}))
        .collect();
    let parent = canonical
        .parent()
        .map(|parent| parent.to_string_lossy().into_owned());
    Ok(json!({
        "path": canonical.to_string_lossy(),
        "parentPath": parent,
        "entries": entries,
        "truncated": truncated,
        "home": home,
        "volumes": [
            {"name": "Workspace", "path": root.to_string_lossy()},
            {"name": "Home", "path": home},
        ],
    }))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::sync::Arc;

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
            "requestId": format!("channel-folders-{}", new_uuid()),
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
    async fn channel_folders_add_read_remove_round_trip() {
        let dir = scratch("channel-folders");
        let ctx = ctx_for(&dir);
        let sub = dir.join("docs");
        std::fs::create_dir_all(&sub).expect("create subdir");
        let sub_path = sub.to_string_lossy().into_owned();

        // Add the subdir.
        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders/add",
            json!({"channelId": "ch-1", "path": sub_path}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "added", "{frame}");
        assert_eq!(body["replaced"], json!([]), "{frame}");

        // Adding the same path again is covered.
        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders/add",
            json!({"channelId": "ch-1", "path": sub_path}),
        )
        .await;
        assert_eq!(result_body(&frame)["outcome"], "covered", "{frame}");

        // Read lists it as found.
        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders",
            json!({"channelId": "ch-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame),
            &json!({"folders": [{"path": sub_path, "found": true}]}),
            "{frame}"
        );

        // Adding the parent subsumes the child.
        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders/add",
            json!({"channelId": "ch-1", "path": dir.to_string_lossy()}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "added", "{frame}");
        assert_eq!(body["replaced"], json!([sub_path]), "{frame}");

        // Remove the parent; a second remove is refused/missing.
        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders/remove",
            json!({"channelId": "ch-1", "path": dir.to_string_lossy()}),
        )
        .await;
        assert_eq!(result_body(&frame)["outcome"], "removed", "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders/remove",
            json!({"channelId": "ch-1", "path": dir.to_string_lossy()}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused", "{frame}");
        assert_eq!(body["refusal"], "missing", "{frame}");

        // Adding a missing path is refused/missing.
        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders/add",
            json!({"channelId": "ch-1", "path": dir.join("no-such-dir").to_string_lossy()}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused", "{frame}");
        assert_eq!(body["refusal"], "missing", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_folders_browse_lists_and_rejects() {
        let dir = scratch("channel-folders-browse");
        let mut ctx = ctx_for(&dir);
        let workspace = dir.join("workspace");
        ctx.workdir = workspace.clone();
        std::fs::create_dir_all(workspace.join("a-dir")).expect("create dir");
        std::fs::write(workspace.join("b-file.txt"), "x").expect("write file");

        let frame = rpc(
            &ctx,
            "/v1/admin/channels/folders/browse",
            json!({"channelId": "ch-1", "path": null}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["truncated"], false, "{frame}");
        let names: Vec<&str> = body["entries"]
            .as_array()
            .expect("entries is an array")
            .iter()
            .map(|entry| entry["name"].as_str().expect("name is a string"))
            .collect();
        assert_eq!(names, vec!["a-dir", "b-file.txt"], "{frame}");
        assert!(body["home"].is_string(), "{frame}");
        assert_eq!(body["volumes"].as_array().map(Vec::len), Some(2), "{frame}");

        // A file is a 400; outside the workspace is a 404.
        for (path, status) in [
            (
                workspace.join("b-file.txt").to_string_lossy().into_owned(),
                400,
            ),
            ("/etc".to_string(), 404),
        ] {
            let frame = rpc(
                &ctx,
                "/v1/admin/channels/folders/browse",
                json!({"channelId": "ch-1", "path": path}),
            )
            .await;
            assert_eq!(frame["error"]["status"], status, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
