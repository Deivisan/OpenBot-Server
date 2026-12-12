//! Agent folders (`agent-folders-v1`): per-agent extra folders and folder
//! exclusions. Wire shapes follow the codec in
//! `packages/contracts/src/team-protocol/agent-folders-v1.ts` and the
//! coverage/exclusion semantics in `packages/contracts/src/ipc-agent-folders.ts`
//! (`agentFolderCoverage` / `agentExclusionCoverage`):
//!
//! * `POST /v1/admin/agents/folders` — read `{workspace, shared, folders, excluded}`
//! * `POST /v1/admin/agents/folders/add` — add a folder (`covered` when the
//!   path is already inside the workspace, the shared folder or another added
//!   folder; `refused/protected|missing|limit` otherwise; `replace` swaps a
//!   stored folder out, subsumed folders are reported back on `added`)
//! * `POST /v1/admin/agents/folders/remove` — drop a stored folder
//! * `POST /v1/admin/agents/folders/exclude|include` — hide/show a subfolder
//!   of the workspace, the shared folder or an added folder
//! * `POST /v1/admin/agents/folders/browse` — directory listing for picking
//!
//! One own file (`<userData>/settings/agent-folders.json`, atomic tmp+fsync+
//! rename write, mode 0600) holds every agent's state:
//! `{"agents": [{"agentId": ..., "folders": [...], "excluded": [...]}]}`.
//! A missing or corrupt file yields the empty state (never a 500).
//!
//! The Bun host derives `workspace`/`shared` from the agent record; this
//! headless host carries no such record, so `workspace` is the host workdir
//! and `shared` is the user-data dir. Paths inside (or above) the user-data
//! dir, and paths overlapping another agent's folders, are `refused` as
//! `protected`. This host also has no agent registry to check against, so
//! unknown agent ids simply read/write their own empty state — the codec
//! defines no existence error for these routes.
//!
//! Module of the `openbot-features-a` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, ...).

use std::path::{Path, PathBuf};

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `AGENT_FOLDER_LIMIT` (ipc-agent-folders.ts) / `list(path, 32)` caps.
const FOLDER_LIMIT: usize = 32;
/// `AGENT_FOLDER_BROWSE_LIMIT`.
const BROWSE_LIMIT: usize = 500;
/// `AGENT_FOLDER_VOLUME_LIMIT`.
const VOLUME_LIMIT: usize = 32;
/// Codec `path = string(4_096)`.
const MAX_PATH_CHARS: usize = 4_096;
/// Codec browse entry `name = string(1_024)`.
const MAX_NAME_CHARS: usize = 1_024;
/// Codec `identifier`: non-empty, <= 128 chars.
const MAX_ID_CHARS: usize = 128;
const STORE_FILE: &str = "agent-folders.json";

// ---------------------------------------------------------------------------
// Store: <userData>/settings/agent-folders.json
// ---------------------------------------------------------------------------

/// One agent's persisted folders/exclusions (as path strings, `/` separated).
#[derive(Clone, Default)]
struct AgentState {
    folders: Vec<String>,
    excluded: Vec<String>,
}

/// Every agent's state, in first-seen order.
#[derive(Clone, Default)]
struct FolderStore {
    agents: Vec<(String, AgentState)>,
}

fn data_dir(ctx: &Ctx) -> PathBuf {
    if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    }
}

fn store_path(ctx: &Ctx) -> PathBuf {
    data_dir(ctx).join("settings").join(STORE_FILE)
}

/// Strips backslashes to `/` and any trailing separator (except the root).
fn normalize_path(path: &str) -> String {
    let mut out = path.replace('\\', "/");
    while out.len() > 1 && out.ends_with('/') {
        out.pop();
    }
    out
}

/// Stored paths: bounded, non-empty, normalized, deduped, capped at the limit.
fn sanitize_paths(value: Option<&Value>) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    if let Some(items) = value.and_then(Value::as_array) {
        for item in items {
            if out.len() >= FOLDER_LIMIT {
                break;
            }
            let Some(path) = item.as_str() else {
                continue;
            };
            if path.is_empty() || !utf16_len_ok(path, MAX_PATH_CHARS) {
                continue;
            }
            let path = normalize_path(path);
            if !out.contains(&path) {
                out.push(path);
            }
        }
    }
    out
}

fn valid_codec_id(value: &str) -> bool {
    !value.is_empty() && utf16_len_ok(value, MAX_ID_CHARS)
}

/// Lazy load: missing/corrupt file yields the empty state (never an error).
fn load_store(ctx: &Ctx) -> FolderStore {
    let text = match std::fs::read_to_string(store_path(ctx)) {
        Ok(text) => text,
        Err(_) => return FolderStore::default(),
    };
    let parsed: Value = match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => value,
        _ => {
            eprintln!("rpc: agent folders file unreadable; using empty state");
            return FolderStore::default();
        }
    };
    let mut store = FolderStore::default();
    if let Some(agents) = parsed.get("agents").and_then(Value::as_array) {
        for entry in agents {
            let Some(agent_id) = entry
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| valid_codec_id(id))
                .map(str::to_string)
            else {
                continue;
            };
            if store.agents.iter().any(|(id, _)| id == &agent_id) {
                continue;
            }
            store.agents.push((
                agent_id,
                AgentState {
                    folders: sanitize_paths(entry.get("folders")),
                    excluded: sanitize_paths(entry.get("excluded")),
                },
            ));
        }
    }
    store
}

/// Atomic save into the 0700 `<userData>/settings` directory via the
/// shared `settings::atomic_write` (unpredictable `O_EXCL|O_NOFOLLOW`
/// temp, 0600, fsync, rename).
fn save_store(ctx: &Ctx, store: &FolderStore) -> Result<(), RpcError> {
    let doc = json!({
        "agents": store
            .agents
            .iter()
            .map(|(id, state)| json!({
                "agentId": id,
                "folders": state.folders,
                "excluded": state.excluded,
            }))
            .collect::<Vec<Value>>(),
    });
    let path = store_path(ctx);
    let text = serde_json::to_string(&doc)
        .map_err(|_| RpcError::host_error("agent folders unavailable"))?;
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("agent folders unavailable"))?;
    settings::ensure_private_dir(dir)
        .and_then(|()| settings::atomic_write(&path, text.as_bytes(), 0o600))
        .map_err(|_| {
            eprintln!("rpc: agent folders save failed");
            RpcError::host_error("agent folders unavailable")
        })
}

fn state_clone(store: &FolderStore, agent_id: &str) -> AgentState {
    store
        .agents
        .iter()
        .find(|(id, _)| id == agent_id)
        .map(|(_, state)| state.clone())
        .unwrap_or_default()
}

fn set_state(store: &mut FolderStore, agent_id: &str, state: AgentState) {
    match store.agents.iter_mut().find(|(id, _)| id == agent_id) {
        Some((_, slot)) => *slot = state,
        None => store.agents.push((agent_id.to_string(), state)),
    }
}

// ---------------------------------------------------------------------------
// Path helpers (ported from ipc-agent-folders.ts)
// ---------------------------------------------------------------------------

/// `folderInside(root, path)`: `path` equals `root` or sits below it.
fn folder_inside(root: &str, path: &str) -> bool {
    if path == root {
        return true;
    }
    let trimmed = root.trim_end_matches(['/', '\\']);
    path.starts_with(trimmed)
        && path
            .as_bytes()
            .get(trimmed.len())
            .is_some_and(|byte| *byte == b'/' || *byte == b'\\')
}

/// `agentFolderParent(path)`.
fn parent_string(path: &str) -> String {
    match path.rfind('/') {
        Some(0) => path[..1].to_string(),
        Some(index) => path[..index].to_string(),
        None => path.to_string(),
    }
}

/// `joinFolder(base, rest)` from ipc-agent-folders.ts.
fn join_folder(base: &str, rest: &str) -> String {
    let separator = if base.contains('\\') && !base.contains('/') {
        '\\'
    } else {
        '/'
    };
    if base.ends_with('/') || base.ends_with('\\') {
        format!("{base}{rest}")
    } else {
        format!("{base}{separator}{rest}")
    }
}

fn home_dir() -> String {
    std::env::var("HOME").unwrap_or_else(|_| "/var/lib/openbot".to_string())
}

fn abs_string(path: &Path) -> String {
    let absolute = if path.is_absolute() {
        path.to_path_buf()
    } else {
        std::env::current_dir()
            .unwrap_or_else(|_| PathBuf::from("/"))
            .join(path)
    };
    normalize_path(&absolute.to_string_lossy())
}

/// The roots announced in every list: the host workdir and the user-data dir.
fn workspace_root(ctx: &Ctx) -> String {
    abs_string(&ctx.workdir)
}

fn shared_root(ctx: &Ctx) -> String {
    abs_string(&data_dir(ctx))
}

/// `typedHostFolder(typed, {path: place, home})`: `~` expansion, absolute
/// passthrough, anything else resolved against `place`.
fn resolve_typed(typed: &str, place: &str, home: &str) -> String {
    let value = typed.trim();
    if value.is_empty() {
        return normalize_path(place);
    }
    if value == "~" {
        return normalize_path(home);
    }
    if let Some(rest) = value
        .strip_prefix("~/")
        .or_else(|| value.strip_prefix("~\\"))
    {
        return normalize_path(&join_folder(home, rest));
    }
    let bytes = value.as_bytes();
    let drive = bytes.len() >= 2 && bytes[1] == b':' && bytes[0].is_ascii_alphabetic();
    if value.starts_with('/') || value.starts_with('\\') || drive {
        return normalize_path(value);
    }
    normalize_path(&join_folder(place, value))
}

fn resolve_path(ctx: &Ctx, path: &str) -> String {
    resolve_typed(path, &workspace_root(ctx), &home_dir())
}

fn is_dir(path: &str) -> bool {
    Path::new(path).is_dir()
}

/// `agentFolderCoverage(path, roots)`: already-added, in-workspace, in-shared
/// or in-folder (first matching added folder), in that order.
fn agent_folder_coverage(
    path: &str,
    workspace: &str,
    shared: &str,
    folders: &[String],
) -> Option<(&'static str, String)> {
    if folders.iter().any(|folder| folder == path) {
        return Some(("already-added", path.to_string()));
    }
    if folder_inside(workspace, path) {
        return Some(("in-workspace", workspace.to_string()));
    }
    if folder_inside(shared, path) {
        return Some(("in-shared", shared.to_string()));
    }
    folders
        .iter()
        .find(|folder| folder_inside(folder, path))
        .map(|folder| ("in-folder", folder.clone()))
}

/// Adding `path` is `protected` when it exposes this host's own data (inside
/// or above the user-data dir) or overlaps another agent's added folder.
fn is_protected(path: &str, user_data: &str, other_folders: &[String]) -> bool {
    // Containment both ways: the path is inside the host's own data, or the
    // data is inside the path (adding `/tmp` when user-data lives under it).
    // Either way the agent could read or overwrite host state.
    if folder_inside(user_data, path) || folder_inside(path, user_data) {
        return true;
    }
    other_folders
        .iter()
        .any(|folder| folder_inside(folder, path) || folder_inside(path, folder))
}

// ---------------------------------------------------------------------------
// Request validation (codec: exact key sets, identifier/path bounds)
// ---------------------------------------------------------------------------

/// The codec's `exact([...])`: only the listed keys may appear.
fn exact_keys(body: &Value, allowed: &[&str]) -> Result<(), RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("invalid agent folders request"));
    };
    if object.keys().any(|key| !allowed.contains(&key.as_str())) {
        return Err(invalid_request("invalid agent folders request"));
    }
    Ok(())
}

fn required_agent_id(body: &Value) -> Result<String, RpcError> {
    body.get("agentId")
        .and_then(Value::as_str)
        .filter(|id| valid_codec_id(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("agentId is required"))
}

fn valid_path_text(value: &str) -> bool {
    utf16_len_ok(value, MAX_PATH_CHARS)
}

fn required_path(body: &Value, key: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|path| !path.is_empty() && valid_path_text(path))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("path is invalid"))
}

fn optional_path(body: &Value, key: &str) -> Result<Option<String>, RpcError> {
    match body.get(key) {
        None => Ok(None),
        Some(Value::String(value)) if valid_path_text(value) => Ok(Some(value.clone())),
        _ => Err(invalid_request("replace is invalid")),
    }
}

// ---------------------------------------------------------------------------
// Snapshots / outcomes
// ---------------------------------------------------------------------------

fn folder_list(ctx: &Ctx, state: &AgentState) -> Value {
    json!({
        "workspace": workspace_root(ctx),
        "shared": shared_root(ctx),
        "folders": state
            .folders
            .iter()
            .map(|path| json!({"path": path, "found": is_dir(path)}))
            .collect::<Vec<Value>>(),
        "excluded": state.excluded,
    })
}

fn refused_folder(ctx: &Ctx, state: &AgentState, path: &str, refusal: &str) -> Value {
    json!({
        "outcome": "refused",
        "path": path,
        "refusal": refusal,
        "list": folder_list(ctx, state),
    })
}

fn refused_exclusion(ctx: &Ctx, state: &AgentState, path: &str, refusal: &str) -> Value {
    refused_folder(ctx, state, path, refusal)
}

// ---------------------------------------------------------------------------
// Routes: /v1/admin/agents/folders[/add|/remove|/exclude|/include|/browse]
// ---------------------------------------------------------------------------

pub fn agent_folders_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    exact_keys(body, &["agentId"])?;
    let agent_id = required_agent_id(body)?;
    let store = load_store(ctx);
    Ok(folder_list(ctx, &state_clone(&store, &agent_id)))
}

pub fn agent_folders_add(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    exact_keys(body, &["agentId", "path", "replace"])?;
    let agent_id = required_agent_id(body)?;
    let raw_path = required_path(body, "path")?;
    let replace_raw = optional_path(body, "replace")?;
    let path = resolve_path(ctx, &raw_path);
    let replace = replace_raw.as_deref().map(|value| resolve_path(ctx, value));

    let mut store = load_store(ctx);
    let current = state_clone(&store, &agent_id);
    let workspace = workspace_root(ctx);
    let shared = shared_root(ctx);

    if let Some((reason, folder)) =
        agent_folder_coverage(&path, &workspace, &shared, &current.folders)
    {
        return Ok(json!({
            "outcome": "covered",
            "path": path,
            "coverage": {"reason": reason, "folder": folder},
            "list": folder_list(ctx, &current),
        }));
    }

    let other_folders: Vec<String> = store
        .agents
        .iter()
        .filter(|(id, _)| id != &agent_id)
        .flat_map(|(_, state)| state.folders.iter().cloned())
        .collect();
    if is_protected(&path, &shared, &other_folders) {
        return Ok(refused_folder(ctx, &current, &path, "protected"));
    }
    if !is_dir(&path) {
        return Ok(refused_folder(ctx, &current, &path, "missing"));
    }

    let mut next = current.folders.clone();
    let mut replaced_target = false;
    if let Some(target) = &replace {
        if let Some(position) = next.iter().position(|folder| folder == target) {
            next.remove(position);
            replaced_target = true;
        }
    }
    // Folders the new path subsumes are dropped with it.
    let mut subsumed: Vec<String> = Vec::new();
    next.retain(|folder| {
        if folder_inside(&path, folder) {
            subsumed.push(folder.clone());
            false
        } else {
            true
        }
    });
    if next.len() >= FOLDER_LIMIT {
        return Ok(refused_folder(ctx, &current, &path, "limit"));
    }
    next.push(path.clone());

    let mut state = current.clone();
    state.folders = next;
    set_state(&mut store, &agent_id, state.clone());
    save_store(ctx, &store)?;

    if replaced_target {
        Ok(json!({
            "outcome": "replaced",
            "path": path,
            "list": folder_list(ctx, &state),
        }))
    } else {
        Ok(json!({
            "outcome": "added",
            "path": path,
            "replaced": subsumed,
            "list": folder_list(ctx, &state),
        }))
    }
}

pub fn agent_folders_remove(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    exact_keys(body, &["agentId", "path"])?;
    let agent_id = required_agent_id(body)?;
    let path = resolve_path(ctx, &required_path(body, "path")?);

    let mut store = load_store(ctx);
    let mut state = state_clone(&store, &agent_id);
    if let Some(position) = state.folders.iter().position(|folder| folder == &path) {
        state.folders.remove(position);
        set_state(&mut store, &agent_id, state.clone());
        save_store(ctx, &store)?;
    }
    Ok(json!({
        "outcome": "removed",
        "path": path,
        "list": folder_list(ctx, &state),
    }))
}

pub fn agent_folders_exclude(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    exact_keys(body, &["agentId", "path"])?;
    let agent_id = required_agent_id(body)?;
    let path = resolve_path(ctx, &required_path(body, "path")?);

    let mut store = load_store(ctx);
    let current = state_clone(&store, &agent_id);
    let workspace = workspace_root(ctx);
    let shared = shared_root(ctx);

    // `agentExclusionCoverage`: already hidden by this or a parent exclusion.
    if let Some(folder) = current
        .excluded
        .iter()
        .find(|excluded| folder_inside(excluded, &path))
        .cloned()
    {
        return Ok(json!({
            "outcome": "covered",
            "path": path,
            "folder": folder,
            "list": folder_list(ctx, &current),
        }));
    }
    if path == "/" || path == workspace || path == shared {
        return Ok(refused_exclusion(ctx, &current, &path, "root"));
    }
    let inside = folder_inside(&workspace, &path)
        || folder_inside(&shared, &path)
        || current
            .folders
            .iter()
            .any(|folder| folder_inside(folder, &path));
    if !inside {
        return Ok(refused_exclusion(ctx, &current, &path, "outside"));
    }
    if !is_dir(&path) {
        return Ok(refused_exclusion(ctx, &current, &path, "missing"));
    }

    let mut next = current.excluded.clone();
    let mut replaced: Vec<String> = Vec::new();
    next.retain(|excluded| {
        if excluded != &path && folder_inside(&path, excluded) {
            replaced.push(excluded.clone());
            false
        } else {
            true
        }
    });
    if next.len() >= FOLDER_LIMIT {
        return Ok(refused_exclusion(ctx, &current, &path, "limit"));
    }
    next.push(path.clone());

    let mut state = current.clone();
    state.excluded = next;
    set_state(&mut store, &agent_id, state.clone());
    save_store(ctx, &store)?;

    Ok(json!({
        "outcome": "excluded",
        "path": path,
        "replaced": replaced,
        "list": folder_list(ctx, &state),
    }))
}

pub fn agent_folders_include(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    exact_keys(body, &["agentId", "path"])?;
    let agent_id = required_agent_id(body)?;
    let path = resolve_path(ctx, &required_path(body, "path")?);

    let mut store = load_store(ctx);
    let mut state = state_clone(&store, &agent_id);
    if let Some(position) = state.excluded.iter().position(|excluded| excluded == &path) {
        state.excluded.remove(position);
        set_state(&mut store, &agent_id, state.clone());
        save_store(ctx, &store)?;
    }
    Ok(json!({
        "outcome": "included",
        "path": path,
        "list": folder_list(ctx, &state),
    }))
}

pub fn agent_folders_browse(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    exact_keys(body, &["agentId", "path"])?;
    // Validated like every other route; browsing is not tied to a stored
    // agent record (the codec only carries the id for scoping).
    let _agent_id = required_agent_id(body)?;
    let typed: Option<String> = match body.get("path") {
        Some(Value::Null) => None,
        Some(Value::String(value)) if !value.is_empty() && valid_path_text(value) => {
            Some(value.clone())
        }
        _ => return Err(invalid_request("path is invalid")),
    };

    let home = home_dir();
    let place = match &typed {
        None => normalize_path(&home),
        Some(value) => resolve_typed(value, &workspace_root(ctx), &home),
    };
    // A file (or a missing path) browses as its own location/parent listing.
    let display = if is_dir(&place) {
        place
    } else if Path::new(&place).exists() {
        parent_string(&place)
    } else {
        place
    };

    let mut names: Vec<String> = Vec::new();
    if let Ok(entries) = std::fs::read_dir(&display) {
        for entry in entries.flatten() {
            if entry.path().is_dir() {
                if let Some(name) = entry.file_name().to_str() {
                    names.push(name.to_string());
                }
            }
        }
    }
    names.sort_by_key(|a| a.to_lowercase());
    let truncated = names.len() > BROWSE_LIMIT;
    let entries: Vec<Value> = names
        .iter()
        .take(BROWSE_LIMIT)
        .map(|name| {
            json!({
                "name": truncate_utf16(name, MAX_NAME_CHARS),
                "path": join_folder(&display, name),
            })
        })
        .collect();

    let parent = parent_string(&display);
    let parent_path = if parent == display {
        Value::Null
    } else {
        json!(parent)
    };
    // Headless Linux has a single root volume; the cap is still applied.
    let volumes: Vec<Value> = vec![json!({"name": "/", "path": "/"})]
        .into_iter()
        .take(VOLUME_LIMIT)
        .collect();

    Ok(json!({
        "path": display,
        "parentPath": parent_path,
        "entries": entries,
        "truncated": truncated,
        "home": truncate_utf16(&home, MAX_PATH_CHARS),
        "volumes": volumes,
    }))
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Turn context (lane B4): effective folders / reach for one agent
// ---------------------------------------------------------------------------

/// `AGENT_FOLDER_LIMIT`, public so the turn lane reports the same cap.
pub const AGENT_FOLDER_LIMIT: usize = FOLDER_LIMIT;

/// Pure reach check for the turn lane: `path` is reachable when it sits
/// inside the workspace, the shared root or an added folder, and is not
/// inside (or equal to) an excluded folder. Exclusions win over roots,
/// matching `agentExclusionCoverage` (a hidden subfolder stays hidden).
/// Paths are compared as normalized strings, like the routes; symlinks are
/// not resolved here, so callers must pass already-resolved paths for
/// anything security-sensitive.
pub fn folder_path_reachable(
    path: &str,
    workspace: &str,
    shared: &str,
    folders: &[String],
    excluded: &[String],
) -> bool {
    let path = normalize_path(path);
    if excluded
        .iter()
        .any(|hidden| folder_inside(&normalize_path(hidden), &path))
    {
        return false;
    }
    folder_inside(&normalize_path(workspace), &path)
        || folder_inside(&normalize_path(shared), &path)
        || folders
            .iter()
            .any(|folder| folder_inside(&normalize_path(folder), &path))
}

/// Pure folder context: the roots the file tools reach plus the reach
/// sentence of Bun `folderToolsInstruction` (developer-instructions.ts),
/// which depends on workspace-only access and on whether any folder was
/// added. `workspace_only` comes from the agent-settings store
/// (`access == "workspace"`); this store does not own it.
pub fn folder_context_from(
    workspace: &str,
    shared: &str,
    folders: &[String],
    excluded: &[String],
    workspace_only: bool,
) -> Value {
    let added = !folders.is_empty();
    let reach = if added {
        "your working directory, the shared directory, and the folders the user gave you"
    } else {
        "your working directory and the shared directory"
    };
    let instruction = if workspace_only {
        format!(
            "The user limited you to Workspace only. You can run local commands and use the network, but your file tools reach only {reach}, and a sandbox lets you write only there and in the temporary directories. Do not try to get around the sandbox."
        )
    } else {
        format!(
            "You have full local computer, command, and network access as requested by the user, but your file tools reach only {reach}."
        )
    };
    json!({
        "supported": true,
        "workspace": workspace,
        "shared": shared,
        "folders": folders
            .iter()
            .map(|path| json!({"path": path, "found": is_dir(path)}))
            .collect::<Vec<Value>>(),
        "excluded": excluded,
        "addedFolders": added,
        "workspaceOnly": workspace_only,
        "folderLimit": FOLDER_LIMIT,
        "instruction": instruction,
    })
}

/// Effective folder context from the real store. On this host `workspace`
/// is the host workdir and `shared` the user-data dir (see module docs);
/// an unknown agent reads its own empty state, like the routes.
pub fn effective_folder_context(ctx: &Ctx, agent_id: &str, workspace_only: bool) -> Value {
    let store = load_store(ctx);
    let state = state_clone(&store, agent_id);
    folder_context_from(
        &workspace_root(ctx),
        &shared_root(ctx),
        &state.folders,
        &state.excluded,
        workspace_only,
    )
}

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
            "requestId": format!("agent-folders-{}", new_uuid()),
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

    fn result_body(frame: &Value) -> Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        frame["result"]["body"].clone()
    }

    fn assert_invalid(frame: &Value) {
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
    }

    fn folder_paths(list: &Value) -> Vec<String> {
        list["folders"]
            .as_array()
            .expect("folders array")
            .iter()
            .map(|folder| folder["path"].as_str().expect("path string").to_string())
            .collect()
    }

    fn dir_string(dir: &Path) -> String {
        normalize_path(&dir.to_string_lossy())
    }

    #[tokio::test]
    async fn agent_folders_round_trip() {
        let dir = scratch("agent-folders-rt");
        // Workdir and user-data live in a parent-level scratch (never nested
        // inside each other): a folder inside the workspace is `covered`,
        // not `added`.
        let share = scratch("agent-folders-rt-share");
        let ctx = Ctx {
            workdir: dir.clone(),
            user_data: share.clone(),
            ..ctx_for(&dir)
        };
        let root = dir_string(&dir);
        // Extra folders live OUTSIDE both roots (like a user's ~/Documents).
        let ext = scratch("agent-folders-rt-ext");
        let a = ext.join("a");
        let a_sub = a.join("sub");
        let b = ext.join("b");
        let c = ext.join("c");
        for path in [&a, &a_sub, &b, &c] {
            std::fs::create_dir_all(path).expect("mkdir");
        }
        let (a_s, b_s, c_s) = (dir_string(&a), dir_string(&b), dir_string(&c));
        let a_sub_s = dir_string(&a_sub);

        // Empty read first: workspace is the workdir, shared is user-data.
        let frame = rpc(&ctx, "/v1/admin/agents/folders", json!({"agentId": "a1"})).await;
        let body = result_body(&frame);
        assert_eq!(body["workspace"], root);
        assert_eq!(body["shared"], dir_string(&share));
        assert_eq!(body["folders"], json!([]));
        assert_eq!(body["excluded"], json!([]));

        // Add a folder.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": a_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "added");
        assert_eq!(body["path"], a_s);
        assert_eq!(body["replaced"], json!([]));
        assert_eq!(folder_paths(&body["list"]), vec![a_s.clone()]);
        assert_eq!(body["list"]["folders"][0]["found"], true);

        // Re-adding is covered (already-added); a subfolder is in-folder.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": a_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "covered");
        assert_eq!(
            body["coverage"],
            json!({"reason": "already-added", "folder": a_s})
        );

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": a_sub_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "covered");
        assert_eq!(
            body["coverage"],
            json!({"reason": "in-folder", "folder": a_s})
        );

        // Exclude a subfolder of the workspace, then its parent (subsuming it).
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/exclude",
            json!({"agentId": "a1", "path": a_sub_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "excluded");
        assert_eq!(body["replaced"], json!([]));
        assert_eq!(body["list"]["excluded"], json!([a_sub_s]));

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/exclude",
            json!({"agentId": "a1", "path": a_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "excluded");
        assert_eq!(body["replaced"], json!([a_sub_s]));
        assert_eq!(body["list"]["excluded"], json!([a_s]));

        // Excluding under an excluded folder is covered.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/exclude",
            json!({"agentId": "a1", "path": a_sub_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "covered");
        assert_eq!(body["folder"], a_s);

        // Include it back, drop folder b, and confirm the list.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/include",
            json!({"agentId": "a1", "path": a_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "included");
        assert_eq!(body["list"]["excluded"], json!([]));

        // Add b, then replace a with c.
        rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": b_s}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": c_s, "replace": a_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "replaced");
        assert_eq!(folder_paths(&body["list"]), vec![b_s.clone(), c_s.clone()]);

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/remove",
            json!({"agentId": "a1", "path": b_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "removed");
        assert_eq!(folder_paths(&body["list"]), vec![c_s.clone()]);

        // Removing an absent folder is idempotent.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/remove",
            json!({"agentId": "a1", "path": b_s}),
        )
        .await;
        assert_eq!(result_body(&frame)["outcome"], "removed");

        // A folder deleted from disk reads back as found:false.
        std::fs::remove_dir(&c).expect("rmdir c");
        let frame = rpc(&ctx, "/v1/admin/agents/folders", json!({"agentId": "a1"})).await;
        let body = result_body(&frame);
        assert_eq!(folder_paths(&body), vec![c_s]);
        assert_eq!(body["folders"][0]["found"], false);

        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&share);
    }

    #[tokio::test]
    async fn agent_folders_limits() {
        let dir = scratch("agent-folders-limit");
        let ctx = ctx_for(&dir);
        let ext = scratch("agent-folders-limit-ext");
        let mut paths: Vec<String> = Vec::new();
        for index in 0..33 {
            let path = ext.join(format!("d{index:02}"));
            std::fs::create_dir_all(&path).expect("mkdir");
            paths.push(dir_string(&path));
        }

        for path in paths.iter().take(32) {
            let frame = rpc(
                &ctx,
                "/v1/admin/agents/folders/add",
                json!({"agentId": "a1", "path": path}),
            )
            .await;
            assert_eq!(
                result_body(&frame)["outcome"],
                "added",
                "add {path} failed: {frame}"
            );
        }
        // The 33rd folder is refused at the codec limit, state unchanged.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": paths[32]}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "limit");
        assert_eq!(
            body["list"]["folders"].as_array().map(Vec::len),
            Some(FOLDER_LIMIT)
        );

        // Same cap for exclusions (subfolders of the workspace).
        let mut excluded: Vec<String> = Vec::new();
        for index in 0..33 {
            let path = dir.join(format!("e{index:02}"));
            std::fs::create_dir_all(&path).expect("mkdir");
            excluded.push(dir_string(&path));
        }
        for path in excluded.iter().take(32) {
            let frame = rpc(
                &ctx,
                "/v1/admin/agents/folders/exclude",
                json!({"agentId": "a1", "path": path}),
            )
            .await;
            assert_eq!(
                result_body(&frame)["outcome"],
                "excluded",
                "exclude {path} failed: {frame}"
            );
        }
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/exclude",
            json!({"agentId": "a1", "path": excluded[32]}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "limit");

        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&ext);
    }

    #[tokio::test]
    async fn agent_folders_validation_and_refusals() {
        let dir = scratch("agent-folders-valid");
        let ctx = ctx_for(&dir);
        let ext = scratch("agent-folders-valid-ext");
        std::fs::create_dir_all(ext.join("keep")).expect("mkdir");
        let ext_s = dir_string(&ext);
        let missing_inside = dir_string(&dir.join("nope"));

        // Codec shape: required agentId, exact key sets, path bounds.
        assert_invalid(&rpc(&ctx, "/v1/admin/agents/folders", json!({})).await);
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders",
                json!({"agentId": "a1", "extra": 1}),
            )
            .await,
        );
        assert_invalid(&rpc(&ctx, "/v1/admin/agents/folders", json!({"agentId": ""})).await);
        assert_invalid(&rpc(&ctx, "/v1/admin/agents/folders", json!({"agentId": 123})).await);
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders/add",
                json!({"agentId": "a1"}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders/add",
                json!({"agentId": "a1", "path": ""}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders/add",
                json!({"agentId": "a1", "path": "x".repeat(5_000)}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders/remove",
                json!({"agentId": "a1", "path": ext_s, "replace": ext_s}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders/browse",
                json!({"agentId": "a1"}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders/browse",
                json!({"agentId": "a1", "path": ""}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/folders/browse",
                json!({"agentId": "a1", "path": 42}),
            )
            .await,
        );

        // Missing directory outside every root: refused missing. (Inside the
        // workspace it would be `covered` before any existence check, exactly
        // like `agentFolderCoverage` in the Bun host.)
        let missing_outside = dir_string(&ext.join("nope"));
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": missing_outside}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "missing");

        // The temp parent is an ancestor of the user-data dir: protected.
        let parent = dir_string(&dir.parent().expect("scratch has a parent"));
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": parent}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "protected");

        // Exclusion refusals: root, outside, missing.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/exclude",
            json!({"agentId": "a1", "path": "/"}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "root");

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/exclude",
            json!({"agentId": "a1", "path": ext_s}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "outside");

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/exclude",
            json!({"agentId": "a1", "path": missing_inside}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "missing");

        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&ext);
    }

    #[tokio::test]
    async fn agent_folders_corrupt_file_reads_empty() {
        let dir = scratch("agent-folders-corrupt");
        let ctx = ctx_for(&dir);
        let settings_dir = dir.join("settings");
        std::fs::create_dir_all(&settings_dir).expect("mkdir settings");
        std::fs::write(settings_dir.join(STORE_FILE), b"{ not json ]").expect("seed corrupt");

        let frame = rpc(&ctx, "/v1/admin/agents/folders", json!({"agentId": "a1"})).await;
        let body = result_body(&frame);
        assert_eq!(body["folders"], json!([]));
        assert_eq!(body["excluded"], json!([]));

        // A write recovers the file and persists owner-only.
        let target = dir.join("keep");
        std::fs::create_dir_all(&target).expect("mkdir keep");
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": dir_string(&target)}),
        )
        .await;
        // `target` is inside the workspace, so this is covered, not added;
        // use an outside dir to force a real persist.
        assert_eq!(result_body(&frame)["outcome"], "covered");
        let ext = scratch("agent-folders-corrupt-ext");
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": dir_string(&ext)}),
        )
        .await;
        assert_eq!(result_body(&frame)["outcome"], "added");

        let frame = rpc(&ctx, "/v1/admin/agents/folders", json!({"agentId": "a1"})).await;
        assert_eq!(folder_paths(&result_body(&frame)), vec![dir_string(&ext)]);

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(store_path(&ctx))
                .expect("store file")
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o600, "agent folders file must be owner-only");
        }
        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&ext);
    }

    #[tokio::test]
    async fn agent_folders_agent_isolation_and_unknown_agent() {
        let dir = scratch("agent-folders-iso");
        let ctx = ctx_for(&dir);
        let ext = scratch("agent-folders-iso-ext");
        let sub = ext.join("sub");
        std::fs::create_dir_all(&sub).expect("mkdir sub");

        // The codec defines no existence error: an unknown agent reads an
        // empty state (200), never a 404.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders",
            json!({"agentId": "ghost"}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["folders"], json!([]));
        assert_eq!(body["excluded"], json!([]));

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a1", "path": dir_string(&ext)}),
        )
        .await;
        assert_eq!(result_body(&frame)["outcome"], "added");

        // a2 does not see a1's folders...
        let frame = rpc(&ctx, "/v1/admin/agents/folders", json!({"agentId": "a2"})).await;
        assert_eq!(result_body(&frame)["folders"], json!([]));
        // ...and cannot claim a path inside a1's folder (protected).
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/add",
            json!({"agentId": "a2", "path": dir_string(&sub)}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["outcome"], "refused");
        assert_eq!(body["refusal"], "protected");

        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&ext);
    }

    #[tokio::test]
    async fn agent_folders_browse_listing() {
        let dir = scratch("agent-folders-browse");
        let ctx = ctx_for(&dir);
        // Browse a dedicated subdir: the ctx dir also holds the files store
        // subdirs (`attachment-drafts`, `file-transfers`).
        let root_dir = dir.join("pick");
        std::fs::create_dir_all(&root_dir).expect("mkdir pick");
        let root = dir_string(&root_dir);
        for name in ["Bravo", "alpha", "Charlie"] {
            std::fs::create_dir_all(root_dir.join(name)).expect("mkdir");
        }
        std::fs::write(root_dir.join("plain.txt"), b"x").expect("seed file");

        // Sorted case-insensitively, directories only.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/browse",
            json!({"agentId": "a1", "path": root}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["path"], root);
        assert_eq!(body["parentPath"], dir_string(&dir));
        assert_eq!(body["truncated"], false);
        let names: Vec<&str> = body["entries"]
            .as_array()
            .expect("entries array")
            .iter()
            .map(|entry| entry["name"].as_str().expect("name"))
            .collect();
        assert_eq!(names, vec!["alpha", "Bravo", "Charlie"]);
        assert_eq!(
            body["entries"][0]["path"],
            dir_string(&root_dir.join("alpha"))
        );

        // Null path browses the home directory.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/browse",
            json!({"agentId": "a1", "path": Value::Null}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["path"], body["home"]);
        assert!(!body["home"].as_str().expect("home string").is_empty());
        assert_eq!(body["volumes"], json!([{"name": "/", "path": "/"}]));

        // A file path browses its parent; a missing path lists nothing.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/browse",
            json!({"agentId": "a1", "path": dir_string(&root_dir.join("plain.txt"))}),
        )
        .await;
        assert_eq!(result_body(&frame)["path"], root);

        let missing = dir_string(&dir.join("nope"));
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/browse",
            json!({"agentId": "a1", "path": missing}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["entries"], json!([]));
        assert_eq!(body["truncated"], false);

        // The 500-entry cap truncates.
        let many = dir.join("many");
        std::fs::create_dir_all(&many).expect("mkdir many");
        for index in 0..505 {
            std::fs::create_dir_all(many.join(format!("d{index:03}"))).expect("mkdir entry");
        }
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/folders/browse",
            json!({"agentId": "a1", "path": dir_string(&many)}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["entries"].as_array().map(Vec::len), Some(BROWSE_LIMIT));
        assert_eq!(body["truncated"], true);
        assert_eq!(body["entries"][0]["name"], "d000");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn folder_reach_respects_roots_and_exclusions() {
        let folders = vec!["/data/extra".to_string()];
        let excluded = vec!["/work/secret".to_string()];
        assert!(folder_path_reachable(
            "/work/src/main.rs",
            "/work",
            "/shared",
            &folders,
            &excluded
        ));
        assert!(folder_path_reachable(
            "/data/extra/a.txt",
            "/work",
            "/shared",
            &folders,
            &excluded
        ));
        assert!(folder_path_reachable(
            "/shared/note.md",
            "/work",
            "/shared",
            &folders,
            &excluded
        ));
        // Exclusion wins, including the excluded root itself.
        assert!(!folder_path_reachable(
            "/work/secret/key.pem",
            "/work",
            "/shared",
            &folders,
            &excluded
        ));
        assert!(!folder_path_reachable(
            "/work/secret",
            "/work",
            "/shared",
            &folders,
            &excluded
        ));
        // Sibling with a shared prefix is not inside the root.
        assert!(!folder_path_reachable(
            "/workspace2/a",
            "/work",
            "/shared",
            &folders,
            &excluded
        ));
        assert!(!folder_path_reachable(
            "/elsewhere/a",
            "/work",
            "/shared",
            &folders,
            &excluded
        ));
    }

    #[test]
    fn folder_context_instruction_matches_bun_reach() {
        let none = folder_context_from("/work", "/shared", &[], &[], false);
        assert_eq!(none["addedFolders"], false);
        assert!(none["instruction"]
            .as_str()
            .unwrap()
            .contains("your working directory and the shared directory"));
        let added = folder_context_from(
            "/work",
            "/shared",
            &["/data/extra".to_string()],
            &["/work/secret".to_string()],
            true,
        );
        assert_eq!(added["addedFolders"], true);
        assert_eq!(added["folderLimit"], 32);
        assert!(added["instruction"]
            .as_str()
            .unwrap()
            .starts_with("The user limited you to Workspace only."));
        assert!(added["instruction"]
            .as_str()
            .unwrap()
            .contains("the folders the user gave you"));
    }
}
