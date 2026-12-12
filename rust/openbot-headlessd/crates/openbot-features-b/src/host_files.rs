//! Host files/servers — `local-servers-v1` (list/create/delete),
//! `workspace-directory-v1` (list) and `hosted-sites-v1` (list/remove).
//!
//! - `POST /v1/admin/host/local-servers` (`local-servers-v1`): the stored
//!   snapshot `{servers: [{serverId, name, published}], limit: 5}`.
//!   `POST /v1/admin/host/local-servers/create` (`{name ≤120}`) registers a
//!   server and answers the created `{serverId, name, published}`;
//!   `POST /v1/admin/host/local-servers/delete` (`{serverId}`) removes it
//!   and answers `{}`. The store is the `local-servers` settings section
//!   (`<userData>/settings/local-servers.json`, atomic 0600, serialised
//!   per section via `settings::mutate`).
//! - `POST /v1/workspace-directory` (`workspace-directory-v1`): lists one
//!   directory of the agent workspace — `{agentId, path}` in,
//!   `{name, path, root, parentPath, entries, truncated}` out. The agent
//!   workspace is the host workdir (the headless host carries no per-agent
//!   workspace record, like `agent_folders.rs`); `path` is resolved like
//!   the Bun (`workspacePathFromInput`): `~/…` under home, absolute as-is,
//!   anything else under the workspace root. Entries are directories
//!   first, then files, each by lowercase name, capped at 500
//!   (`WORKSPACE_DIRECTORY_LIMIT`); a directory entry has `size: 0`.
//! - `POST /v1/hosted-sites/list` (`hosted-sites-v1`): the honest empty
//!   `{sites: [], limit: 300, used: 0}` — this host uploads no sites.
//!   `POST /v1/hosted-sites/delete` (`{siteId}`) is an honest 400: the
//!   host has no sites to remove.
//!
//! What this host does NOT do (documented, not silent):
//! - A created local server is only a registry entry. The Bun creates a
//!   real child server process (with an encrypted secret) and publishes
//!   it on the LAN; this headless host spawns nothing and publishes
//!   nothing, so `published` is always `false` and a registered server
//!   never comes online. The `serverId` is the registry id assigned at
//!   create (the Bun's is assigned when the child registers — no child
//!   ever registers here). `local-servers-v1` is announced because all
//!   three routes work as a registry; the registry-only limit is the
//!   reason the announcement may be revisited.
//! - Hosted sites live on the central service (the Bun lists them with a
//!   central-auth credential this host does not have), so the host can
//!   neither list the user's real sites nor delete one. `hosted-sites-v1`
//!   is served with honest shapes but deliberately NOT announced.
//! - The workspace listing stays inside the workspace root or the home
//!   directory; anything else is a 404. Added folders (`agent-folders-v1`)
//!   are not wired in as allowed roots yet.
//!
//! Shapes confirmed against `packages/contracts` (fork-recon §2):
//! `local-servers-v1.ts` (limit 5, snapshot cap 64), `workspace-directory-v1.ts`
//! (entries cap 500, path ≤4096), `hosted-sites-v1.ts` (account limit 300).
//! Bun behaviour confirmed in `src/main/local-servers/local-servers.ts`,
//! `src/main/team-api/route-local-servers.ts`,
//! `src/backend/workspace-paths.ts` (`listWorkspaceDirectory`) and
//! `src/main/hosted-site-service.ts` (`listServerSites`).
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `utf16_len_ok`, `truncate_utf16`,
//! `new_uuid`).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::fmt::Write as _;
use std::path::{Component, Path, PathBuf};
use std::time::UNIX_EPOCH;

/// Settings section holding the local-server registry.
const LOCAL_SERVERS_SECTION: &str = "local-servers";
/// `LOCAL_SERVER_LIMIT` (`packages/contracts/src/ipc-team-host.ts`).
const LOCAL_SERVER_LIMIT: usize = 5;
/// Snapshot `list(server, 64)` cap (`local-servers-v1.ts`).
const LOCAL_SERVERS_SNAPSHOT_LIMIT: usize = 64;
/// Codec `name = string(120)` (`local-servers-v1.ts`).
const SERVER_NAME_LIMIT: usize = 120;
/// Codec `identifier`: non-empty, ≤128 UTF-16 units.
const ID_LIMIT: usize = 128;
/// Codec `path = string(4_096)` (`workspace-directory-v1.ts`).
const PATH_LIMIT: usize = 4_096;
/// Codec entry `name = string(1_024)` (`workspace-directory-v1.ts`).
const ENTRY_NAME_LIMIT: usize = 1_024;
/// `WORKSPACE_DIRECTORY_LIMIT` (`packages/contracts/src/ipc-attachments.ts`).
const DIRECTORY_LIMIT: usize = 500;
/// `HOSTED_SITE_ACCOUNT_LIMIT` (`packages/contracts/src/hosted-sites.ts`).
const HOSTED_SITE_LIMIT: usize = 300;

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn valid_id(value: &str) -> bool {
    !value.is_empty() && utf16_len_ok(value, ID_LIMIT)
}

fn required_id(body: &Value, key: &str, what: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|value| valid_id(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{what} {key} is required")))
}

/// The Bun trims the name (`LocalServers.create`) and validates it; the
/// codec is `string(120)`, so an empty name is a 400 here.
fn required_server_name(body: &Value) -> Result<String, RpcError> {
    body.get("name")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|name| !name.is_empty() && utf16_len_ok(name, SERVER_NAME_LIMIT))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("local server name is required (<=120 characters)"))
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

/// Lenient percent-decoding (`decodeURIComponent` without the throw):
/// valid `%XX` sequences decode, anything else stays literal.
fn decode_path(input: &str) -> String {
    fn hex(value: u8) -> Option<u8> {
        match value {
            b'0'..=b'9' => Some(value - b'0'),
            b'a'..=b'f' => Some(value - b'a' + 10),
            b'A'..=b'F' => Some(value - b'A' + 10),
            _ => None,
        }
    }
    let bytes = input.as_bytes();
    let mut out: Vec<u8> = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        let mut decoded = false;
        if bytes[index] == b'%' && index + 2 < bytes.len() {
            if let (Some(hi), Some(lo)) = (hex(bytes[index + 1]), hex(bytes[index + 2])) {
                out.push(hi * 16 + lo);
                index += 3;
                decoded = true;
            }
        }
        if !decoded {
            out.push(bytes[index]);
            index += 1;
        }
    }
    String::from_utf8_lossy(&out).into_owned()
}

/// `encodeURIComponent` for one path segment: everything outside the
/// unreserved set becomes `%XX` (uppercase hex).
fn encode_segment(segment: &str) -> String {
    const UNRESERVED: &[u8] =
        b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()";
    let mut out = String::with_capacity(segment.len());
    for &byte in segment.as_bytes() {
        if UNRESERVED.contains(&byte) {
            out.push(byte as char);
        } else {
            let _ = write!(out, "%{byte:02X}");
        }
    }
    out
}

/// Bun `pathFor`: the workspace root itself is `.`; inside the workspace
/// the path is `./<percent-encoded relative>`; outside it is the absolute
/// percent-encoded path.
fn path_for(path: &Path, root: &Path) -> String {
    if path == root {
        return ".".to_string();
    }
    if let Ok(relative) = path.strip_prefix(root) {
        let encoded = relative
            .components()
            .filter_map(|component| match component {
                Component::Normal(part) => Some(encode_segment(&part.to_string_lossy())),
                _ => None,
            })
            .collect::<Vec<_>>()
            .join("/");
        return format!("./{encoded}");
    }
    let mut out = String::new();
    for component in path.components() {
        match component {
            Component::RootDir => out.push('/'),
            Component::Normal(part) => {
                if !out.ends_with('/') {
                    out.push('/');
                }
                out.push_str(&encode_segment(&part.to_string_lossy()));
            }
            _ => {}
        }
    }
    if out.is_empty() {
        out.push('/');
    }
    out
}

fn mtime_ms(metadata: &std::fs::Metadata) -> u64 {
    metadata
        .modified()
        .ok()
        .and_then(|time| time.duration_since(UNIX_EPOCH).ok())
        .map(|duration| duration.as_millis() as u64)
        .unwrap_or(0)
}

// ---------------------------------------------------------------------------
// Local servers: registry in the `local-servers` settings section
// ---------------------------------------------------------------------------

/// Well-formed stored servers only; a damaged section degrades to empty
/// (the store is only ever written by this module).
fn stored_servers(doc: &Value) -> Vec<Value> {
    let Some(list) = doc.get("servers").and_then(Value::as_array) else {
        return Vec::new();
    };
    list.iter()
        .filter_map(|item| {
            let server_id = item.get("serverId")?.as_str()?;
            let name = item.get("name")?.as_str()?;
            let published = item.get("published")?.as_bool()?;
            if server_id.is_empty() {
                return None;
            }
            Some(json!({"serverId": server_id, "name": name, "published": published}))
        })
        .collect()
}

/// Codec-shaped answer: the stored snapshot (`limit` is the contract's 5).
pub async fn local_servers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "local servers")?;
    let mut servers = stored_servers(&settings::load(ctx, LOCAL_SERVERS_SECTION));
    servers.truncate(LOCAL_SERVERS_SNAPSHOT_LIMIT);
    Ok(json!({"servers": servers, "limit": LOCAL_SERVER_LIMIT}))
}

/// `POST /v1/admin/host/local-servers/create`: register a name. The Bun
/// also spawns a child server and publishes it; this host only registers
/// (`published` stays `false`, the server never comes online).
pub async fn local_servers_create(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "local servers create")?;
    let name = required_server_name(body)?;
    let server = json!({"serverId": new_uuid(), "name": name, "published": false});
    settings::mutate(ctx, LOCAL_SERVERS_SECTION, |doc| {
        let mut servers = stored_servers(doc);
        if servers.len() >= LOCAL_SERVER_LIMIT {
            return Err(RpcError::new(
                "conflict",
                &format!("local server limit reached ({LOCAL_SERVER_LIMIT})"),
                409,
            ));
        }
        servers.push(server.clone());
        *doc = json!({"servers": servers});
        Ok(())
    })
    .await?;
    Ok(server)
}

/// `POST /v1/admin/host/local-servers/delete`: drop a registered server.
/// Unknown id is a 409 (the Bun's `#entry` throws `localServerNotFound`).
pub async fn local_servers_delete(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "local servers delete")?;
    let server_id = required_id(body, "serverId", "local servers delete")?;
    settings::mutate(ctx, LOCAL_SERVERS_SECTION, |doc| {
        let mut servers = stored_servers(doc);
        let Some(position) = servers.iter().position(|item| {
            item.get("serverId").and_then(Value::as_str) == Some(server_id.as_str())
        }) else {
            return Err(RpcError::new("conflict", "local server not found", 409));
        };
        servers.remove(position);
        *doc = json!({"servers": servers});
        Ok(())
    })
    .await?;
    Ok(json!({}))
}

// ---------------------------------------------------------------------------
// Workspace directory: one directory listing of the agent workspace
// ---------------------------------------------------------------------------

/// Bun `workspacePathFromInput`: legacy `OpenBot/Agents/<id>/` prefixes are
/// stripped to workspace-relative, `~/…` goes under home, absolute is
/// as-is, anything else is under the workspace root.
fn resolve_input(ctx: &Ctx, agent_id: &str, input: &str) -> PathBuf {
    let decoded = decode_path(input.trim());
    let value = decoded.replace('\\', "/");
    let value = value.trim();
    let root = workspace_root(ctx);
    let home = home_dir();
    for prefix in [
        format!("~/OpenBot/Agents/{agent_id}/"),
        format!("OpenBot/Agents/{agent_id}/"),
    ] {
        if let Some(rest) = value.strip_prefix(&prefix) {
            return root.join(rest);
        }
    }
    if value == "~" {
        return PathBuf::from(&home);
    }
    if let Some(rest) = value.strip_prefix("~/") {
        return PathBuf::from(&home).join(rest);
    }
    if value.starts_with('/') {
        return PathBuf::from(value);
    }
    root.join(value)
}

/// `POST /v1/workspace-directory`: list one directory. Missing or outside
/// paths are 404 (the Bun's `missing`/`outside`); a file is a 400
/// (`not-directory`).
pub async fn workspace_directory(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workspace directory")?;
    // No agent registry on this host (like `agent_folders.rs`): the id is
    // validated as an identifier and otherwise only scopes the request.
    let agent_id = required_id(body, "agentId", "workspace directory")?;
    let path = body
        .get("path")
        .and_then(Value::as_str)
        .filter(|value| utf16_len_ok(value, PATH_LIMIT))
        .ok_or_else(|| {
            invalid_request("workspace directory path is required (<=4096 characters)")
        })?;

    let root = workspace_root(ctx);
    let home = PathBuf::from(home_dir());
    let candidate = resolve_input(ctx, &agent_id, path);
    let canonical = std::fs::canonicalize(&candidate)
        .map_err(|_| RpcError::new("not_found", "workspace path not found", 404))?;
    let root_canonical = std::fs::canonicalize(&root).unwrap_or_else(|_| root.clone());
    let home_canonical = std::fs::canonicalize(&home).unwrap_or_else(|_| home.clone());
    let accessible =
        |target: &Path| is_within(&root_canonical, target) || is_within(&home_canonical, target);
    if !accessible(&canonical) {
        return Err(RpcError::new(
            "not_found",
            "workspace path outside the workspace",
            404,
        ));
    }
    let metadata = std::fs::metadata(&canonical)
        .map_err(|_| RpcError::new("not_found", "workspace path not found", 404))?;
    if !metadata.is_dir() {
        return Err(invalid_request("workspace path is not a directory"));
    }

    // Candidates: directories and files; symlinks resolve to their target
    // (only when the target stays accessible and is a file or directory).
    // Each entry keeps its link path (for `path`) and its target (for
    // `size`/`modifiedAt`), like the Bun's `listWorkspaceDirectory`.
    let mut candidates: Vec<(String, PathBuf, PathBuf, bool)> = Vec::new();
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
                    candidates.push((name, link, target, true));
                } else if target_metadata.is_file() {
                    candidates.push((name, link, target, false));
                }
            } else if file_type.is_dir() {
                candidates.push((name, link.clone(), link, true));
            } else if file_type.is_file() {
                candidates.push((name, link.clone(), link, false));
            }
        }
    }
    // Directories first, then files, each by lowercase name.
    candidates.sort_by(|left, right| {
        right
            .3
            .cmp(&left.3)
            .then_with(|| left.0.to_lowercase().cmp(&right.0.to_lowercase()))
    });
    let truncated = candidates.len() > DIRECTORY_LIMIT;
    let mut entries: Vec<Value> = Vec::new();
    for (name, link, target, is_dir) in candidates.into_iter().take(DIRECTORY_LIMIT) {
        let entry_path = path_for(&link, &root_canonical);
        if !utf16_len_ok(&entry_path, PATH_LIMIT) {
            continue;
        }
        let Ok(target_metadata) = std::fs::metadata(&target) else {
            continue;
        };
        entries.push(json!({
            "name": truncate_utf16(&name, ENTRY_NAME_LIMIT),
            "path": entry_path,
            "kind": if is_dir { "directory" } else { "file" },
            "size": if is_dir { 0 } else { target_metadata.len() },
            "modifiedAt": mtime_ms(&target_metadata),
        }));
    }

    let name = if canonical == root_canonical {
        root.file_name()
            .map(|part| part.to_string_lossy().into_owned())
            .unwrap_or_else(|| root.to_string_lossy().into_owned())
    } else {
        canonical
            .file_name()
            .map(|part| part.to_string_lossy().into_owned())
            .unwrap_or_default()
    };
    let parent_path = if canonical == root_canonical {
        Value::Null
    } else {
        match canonical.parent() {
            Some(parent) if parent != canonical.as_path() && accessible(parent) => {
                json!(path_for(parent, &root_canonical))
            }
            _ => Value::Null,
        }
    };
    Ok(json!({
        "name": truncate_utf16(&name, ENTRY_NAME_LIMIT),
        "path": path_for(&canonical, &root_canonical),
        "root": root.to_string_lossy(),
        "parentPath": parent_path,
        "entries": entries,
        "truncated": truncated,
    }))
}

// ---------------------------------------------------------------------------
// Hosted sites: honest shapes, no central service behind them
// ---------------------------------------------------------------------------

/// `POST /v1/hosted-sites/list`: the honest empty — this host uploads no
/// sites. `limit` is the account cap from the contracts; `used` is 0.
pub async fn hosted_sites_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "hosted sites list")?;
    Ok(json!({"sites": [], "limit": HOSTED_SITE_LIMIT, "used": 0}))
}

/// `POST /v1/hosted-sites/delete`: an honest 400 — this host hosts no
/// sites, so there is nothing to remove (the Bun lists the central
/// service with a credential this host does not have).
pub async fn hosted_sites_remove(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "hosted sites delete")?;
    let _site_id = required_id(body, "siteId", "hosted sites delete")?;
    Err(invalid_request(
        "hosted site not found: this host hosts no sites",
    ))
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
            "requestId": format!("host-files-{}", new_uuid()),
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

    fn error_status(frame: &Value, status: u64) {
        assert_eq!(
            frame["error"]["status"], status,
            "expected error {status}: {frame}"
        );
    }

    #[tokio::test]
    async fn local_servers_create_list_delete_round_trip() {
        let dir = scratch("host-files-servers");
        let ctx = ctx_for(&dir);

        // Fresh store: the honest empty snapshot.
        let frame = rpc(&ctx, "/v1/admin/host/local-servers", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"servers": [], "limit": 5}),
            "{frame}"
        );

        // Create registers (never published) and answers the server.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/local-servers/create",
            json!({"name": "  DeiviCel  "}),
        )
        .await;
        let created = result_body(&frame).clone();
        assert_eq!(created["name"], "DeiviCel", "name is trimmed: {frame}");
        assert_eq!(created["published"], false, "{frame}");
        let server_id = created["serverId"].as_str().expect("serverId").to_string();

        // List shows the one registered server.
        let frame = rpc(&ctx, "/v1/admin/host/local-servers", json!({})).await;
        assert_eq!(result_body(&frame)["servers"].as_array().unwrap().len(), 1);
        assert_eq!(result_body(&frame)["servers"][0]["serverId"], server_id);

        // The limit is 5: four more creates succeed, the sixth is a 409.
        for index in 2..=5 {
            let frame = rpc(
                &ctx,
                "/v1/admin/host/local-servers/create",
                json!({"name": format!("server-{index}")}),
            )
            .await;
            assert_eq!(frame["result"]["status"], 200, "{frame}");
        }
        let frame = rpc(
            &ctx,
            "/v1/admin/host/local-servers/create",
            json!({"name": "server-6"}),
        )
        .await;
        error_status(&frame, 409);

        // Delete removes it; a second delete of the same id is a 409.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/local-servers/delete",
            json!({"serverId": server_id}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/admin/host/local-servers/delete",
            json!({"serverId": server_id}),
        )
        .await;
        error_status(&frame, 409);

        // Malformed creates are 400.
        for body in [
            json!({}),
            json!({"name": ""}),
            json!({"name": "   "}),
            json!({"name": "x".repeat(121)}),
            json!({"name": 7}),
            json!(null),
        ] {
            let frame = rpc(&ctx, "/v1/admin/host/local-servers/create", body).await;
            error_status(&frame, 400);
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn workspace_directory_lists_the_workdir() {
        let dir = scratch("host-files-workdir");
        let mut ctx = ctx_for(&dir);
        let workspace = dir.join("workspace");
        std::fs::create_dir_all(workspace.join("notes")).expect("subdir");
        std::fs::write(workspace.join("notes").join("a.txt"), b"hello").expect("file");
        std::fs::write(workspace.join("b.md"), b"world!").expect("file");
        ctx.workdir = workspace;

        // Root listing: directories first, then files, by lowercase name.
        let frame = rpc(
            &ctx,
            "/v1/workspace-directory",
            json!({"agentId": "sim-agent", "path": "."}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["path"], ".", "{frame}");
        assert_eq!(body["parentPath"], Value::Null, "{frame}");
        assert_eq!(body["truncated"], false, "{frame}");
        let entries = body["entries"].as_array().expect("entries");
        assert_eq!(entries.len(), 2, "{frame}");
        assert_eq!(entries[0]["name"], "notes", "{frame}");
        assert_eq!(entries[0]["kind"], "directory", "{frame}");
        assert_eq!(entries[0]["size"], 0, "{frame}");
        assert_eq!(entries[0]["path"], "./notes", "{frame}");
        assert_eq!(entries[1]["name"], "b.md", "{frame}");
        assert_eq!(entries[1]["kind"], "file", "{frame}");
        assert_eq!(entries[1]["size"], 6, "{frame}");
        assert_eq!(entries[1]["path"], "./b.md", "{frame}");

        // Subdirectory listing: parent points back at the root.
        let frame = rpc(
            &ctx,
            "/v1/workspace-directory",
            json!({"agentId": "sim-agent", "path": "./notes"}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["path"], "./notes", "{frame}");
        assert_eq!(body["parentPath"], ".", "{frame}");
        let entries = body["entries"].as_array().expect("entries");
        assert_eq!(entries.len(), 1, "{frame}");
        assert_eq!(entries[0]["name"], "a.txt", "{frame}");
        assert_eq!(entries[0]["size"], 5, "{frame}");

        // A missing path is a 404, a file is a 400, outside is a 404.
        let frame = rpc(
            &ctx,
            "/v1/workspace-directory",
            json!({"agentId": "sim-agent", "path": "./nope"}),
        )
        .await;
        error_status(&frame, 404);
        let frame = rpc(
            &ctx,
            "/v1/workspace-directory",
            json!({"agentId": "sim-agent", "path": "./b.md"}),
        )
        .await;
        error_status(&frame, 400);
        let frame = rpc(
            &ctx,
            "/v1/workspace-directory",
            json!({"agentId": "sim-agent", "path": "/etc"}),
        )
        .await;
        error_status(&frame, 404);

        // Bad agent id / path are 400.
        for body in [
            json!({"agentId": "", "path": "."}),
            json!({"agentId": "sim-agent"}),
            json!({"agentId": "sim-agent", "path": "x".repeat(4097)}),
            json!({"path": "."}),
        ] {
            let frame = rpc(&ctx, "/v1/workspace-directory", body).await;
            error_status(&frame, 400);
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn hosted_sites_list_empty_and_remove_is_400() {
        let dir = scratch("host-files-sites");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/hosted-sites/list", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"sites": [], "limit": 300, "used": 0}),
            "{frame}"
        );

        let frame = rpc(
            &ctx,
            "/v1/hosted-sites/delete",
            json!({"siteId": "01900000-0000-0000-0000-000000000000"}),
        )
        .await;
        error_status(&frame, 400);

        let _ = std::fs::remove_dir_all(&dir);
    }
}
