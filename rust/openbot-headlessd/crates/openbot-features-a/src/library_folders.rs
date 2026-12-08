//! Library folders (`library-folders-v1`).
//!
//! The app's Library groups files into folders per agent. The snapshot is
//! `{revision, folders, placement}` and lives in the `library-folders`
//! settings section; one action mutates it and bumps the revision. This is
//! a faithful port of `applyLibraryFolderAction` in the fork's
//! `packages/contracts/src/ipc-library-folders.ts`.
//!
//! Honest gaps against the Bun host:
//! * The host has no library-file registry, so a placed file id cannot be
//!   checked against real files: every file id is treated as agentless
//!   (`fitsFolder(null, folder)` is always true), so `place` and
//!   `create`-with-files never refuse `unknown-file`. Placement is the
//!   app's bookkeeping; the host stores it.
//! * The agent check runs against `projection_agents` before the
//!   read-modify-write, so an agent deleted in between leaves a folder
//!   pointing at a deleted agent until the next action normalizes it.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use std::collections::{BTreeMap, BTreeSet};

use serde_json::{json, Value};

const SECTION: &str = "library-folders";
const MAX_FOLDERS: usize = 500;
const MAX_NAME_UTF16: usize = 80;
const MAX_LEVELS: usize = 5;
const MAX_PLACEMENTS: usize = 20_000;
const MAX_ACTION_FILES: usize = 2_000;

/// One folder: `{id, agentId, name}` plus `parentId` when nested.
#[derive(Clone, Debug, PartialEq)]
struct Folder {
    id: String,
    agent_id: String,
    name: String,
    parent_id: Option<String>,
}

impl Folder {
    fn to_json(&self) -> Value {
        let mut out = json!({
            "id": self.id,
            "agentId": self.agent_id,
            "name": self.name,
        });
        if let Some(parent_id) = &self.parent_id {
            out["parentId"] = json!(parent_id);
        }
        out
    }

    fn from_json(value: &Value) -> Option<Folder> {
        let id = value.get("id")?.as_str()?;
        let agent_id = value.get("agentId")?.as_str()?;
        let name = value.get("name")?.as_str()?;
        if id.is_empty() || agent_id.is_empty() || name.is_empty() {
            return None;
        }
        let parent_id = match value.get("parentId") {
            None | Some(Value::Null) => None,
            Some(Value::String(parent_id)) if !parent_id.is_empty() => Some(parent_id.clone()),
            _ => return None,
        };
        Some(Folder {
            id: id.to_string(),
            agent_id: agent_id.to_string(),
            name: name.to_string(),
            parent_id,
        })
    }
}

#[derive(Clone, Debug)]
struct Snapshot {
    revision: u64,
    folders: Vec<Folder>,
    placement: BTreeMap<String, String>,
}

impl Snapshot {
    #[cfg(test)]
    fn empty() -> Snapshot {
        Snapshot {
            revision: 0,
            folders: Vec::new(),
            placement: BTreeMap::new(),
        }
    }

    fn from_json(doc: &Value) -> Snapshot {
        let revision = doc.get("revision").and_then(Value::as_u64).unwrap_or(0);
        let folders = doc
            .get("folders")
            .and_then(Value::as_array)
            .map(|folders| folders.iter().filter_map(Folder::from_json).collect())
            .unwrap_or_default();
        let placement = doc
            .get("placement")
            .and_then(Value::as_object)
            .map(|placement| {
                placement
                    .iter()
                    .filter_map(|(file_id, folder_id)| {
                        folder_id
                            .as_str()
                            .map(|folder_id| (file_id.clone(), folder_id.to_string()))
                    })
                    .collect()
            })
            .unwrap_or_default();
        Snapshot {
            revision,
            folders,
            placement,
        }
    }

    fn to_json(&self) -> Value {
        json!({
            "revision": self.revision,
            "folders": self.folders.iter().map(Folder::to_json).collect::<Vec<Value>>(),
            "placement": self.placement,
        })
    }
}

/// A refusal, with the HTTP status the Bun route maps it to:
/// unknown-agent / unknown-folder / unknown-file are 404, the rest 400.
struct Refusal(&'static str, u16);

fn refuse(reason: &'static str) -> Refusal {
    let status = match reason {
        "unknown-agent" | "unknown-folder" | "unknown-file" => 404,
        _ => 400,
    };
    Refusal(reason, status)
}

impl From<Refusal> for RpcError {
    fn from(refusal: Refusal) -> RpcError {
        let code = if refusal.1 == 404 {
            "not_found"
        } else {
            "invalid_request"
        };
        RpcError::new(
            code,
            &format!("library folder change refused: {}", refusal.0),
            refusal.1,
        )
    }
}

enum Action {
    Create {
        id: String,
        agent_id: String,
        name: String,
        parent_id: Option<String>,
        file_ids: Option<Vec<String>>,
    },
    Rename {
        folder_id: String,
        name: String,
    },
    Delete {
        folder_id: String,
    },
    Move {
        folder_id: String,
        parent_id: Option<String>,
        before_folder_id: Option<String>,
    },
    Place {
        file_ids: Vec<String>,
        folder_id: Option<String>,
    },
    Restore {
        folders: Vec<(u64, Folder)>,
        placement: BTreeMap<String, String>,
    },
}

fn exact_keys(body: &Value, keys: &[&str]) -> Result<(), RpcError> {
    let object = match body.as_object() {
        Some(object) => object,
        None => return Err(invalid_request("library folder action must be an object")),
    };
    if object.keys().any(|key| !keys.contains(&key.as_str())) {
        return Err(invalid_request("library folder action has unknown keys"));
    }
    Ok(())
}

fn required_id(body: &Value, key: &str) -> Result<String, RpcError> {
    match body.get(key).and_then(Value::as_str) {
        Some(id) if is_identifier(id) => Ok(id.to_string()),
        _ => Err(invalid_request(&format!("{key} must be an identifier"))),
    }
}

fn optional_id(body: &Value, key: &str) -> Result<Option<String>, RpcError> {
    match body.get(key) {
        None => Ok(None),
        Some(Value::Null) => Ok(None),
        Some(Value::String(id)) if is_identifier(id) => Ok(Some(id.clone())),
        _ => Err(invalid_request(&format!(
            "{key} must be an identifier or null"
        ))),
    }
}

fn folder_name(body: &Value, key: &str) -> Result<String, RpcError> {
    let name = match body.get(key).and_then(Value::as_str) {
        Some(name) => name.trim().to_string(),
        None => return Err(invalid_request(&format!("{key} is required"))),
    };
    if name.is_empty() || !utf16_len_ok(&name, MAX_NAME_UTF16) {
        return Err(invalid_request(
            "library folder name must be 1-80 characters",
        ));
    }
    Ok(name)
}

fn file_id_list(body: &Value, key: &str) -> Result<Vec<String>, RpcError> {
    match body.get(key).and_then(Value::as_array) {
        Some(ids) if ids.len() <= MAX_ACTION_FILES => {
            let mut out = Vec::new();
            for id in ids {
                match id.as_str() {
                    Some(id) if is_identifier(id) => out.push(id.to_string()),
                    _ => return Err(invalid_request(&format!("{key} must be file id strings"))),
                }
            }
            Ok(out)
        }
        _ => Err(invalid_request(&format!(
            "{key} must be a list of at most {MAX_ACTION_FILES} file ids"
        ))),
    }
}

fn parse_action(body: &Value) -> Result<Action, RpcError> {
    if !body.is_object() {
        return Err(invalid_request("library folder action must be an object"));
    }
    let action_type = match body.get("type").and_then(Value::as_str) {
        Some(action_type) => action_type,
        None => return Err(invalid_request("library folder action type is required")),
    };
    match action_type {
        "create" => {
            exact_keys(
                body,
                &["type", "id", "agentId", "name", "parentId", "fileIds"],
            )?;
            let file_ids = match body.get("fileIds") {
                None => None,
                Some(_) => Some(file_id_list(body, "fileIds")?),
            };
            Ok(Action::Create {
                id: required_id(body, "id")?,
                agent_id: required_id(body, "agentId")?,
                name: folder_name(body, "name")?,
                parent_id: optional_id(body, "parentId")?,
                file_ids,
            })
        }
        "rename" => {
            exact_keys(body, &["type", "folderId", "name"])?;
            Ok(Action::Rename {
                folder_id: required_id(body, "folderId")?,
                name: folder_name(body, "name")?,
            })
        }
        "delete" => {
            exact_keys(body, &["type", "folderId"])?;
            Ok(Action::Delete {
                folder_id: required_id(body, "folderId")?,
            })
        }
        "move" => {
            exact_keys(body, &["type", "folderId", "parentId", "beforeFolderId"])?;
            if body.get("parentId").is_none() || body.get("beforeFolderId").is_none() {
                return Err(invalid_request(
                    "move requires parentId and beforeFolderId (nullable)",
                ));
            }
            Ok(Action::Move {
                folder_id: required_id(body, "folderId")?,
                parent_id: optional_id(body, "parentId")?,
                before_folder_id: optional_id(body, "beforeFolderId")?,
            })
        }
        "place" => {
            exact_keys(body, &["type", "fileIds", "folderId"])?;
            if body.get("folderId").is_none() {
                return Err(invalid_request("place requires folderId (nullable)"));
            }
            Ok(Action::Place {
                file_ids: file_id_list(body, "fileIds")?,
                folder_id: optional_id(body, "folderId")?,
            })
        }
        "restore" => {
            exact_keys(body, &["type", "folders", "placement"])?;
            let folders = match body.get("folders").and_then(Value::as_array) {
                Some(folders) if folders.len() <= MAX_FOLDERS => {
                    let mut out = Vec::new();
                    for entry in folders {
                        let index = match entry.get("index").and_then(Value::as_u64) {
                            Some(index) => index,
                            None => {
                                return Err(invalid_request(
                                    "restore folders need a numeric index",
                                ));
                            }
                        };
                        let folder = match entry.get("folder").and_then(Folder::from_json) {
                            Some(folder) => folder,
                            None => {
                                return Err(invalid_request("restore folders need a valid folder"));
                            }
                        };
                        if !utf16_len_ok(&folder.name, MAX_NAME_UTF16) {
                            return Err(invalid_request(
                                "library folder name must be 1-80 characters",
                            ));
                        }
                        out.push((index, folder));
                    }
                    out
                }
                _ => {
                    return Err(invalid_request(
                        "restore folders must be a list of at most 500 entries",
                    ));
                }
            };
            let placement = match body.get("placement").and_then(Value::as_object) {
                Some(placement) if placement.len() <= MAX_PLACEMENTS => {
                    let mut out = BTreeMap::new();
                    for (file_id, folder_id) in placement {
                        match folder_id.as_str() {
                            Some(folder_id)
                                if is_identifier(file_id) && is_identifier(folder_id) =>
                            {
                                out.insert(file_id.clone(), folder_id.to_string());
                            }
                            _ => {
                                return Err(invalid_request(
                                    "restore placement must map file ids to folder ids",
                                ));
                            }
                        }
                    }
                    out
                }
                _ => {
                    return Err(invalid_request(
                        "restore placement must be an object of at most 20000 entries",
                    ));
                }
            };
            Ok(Action::Restore { folders, placement })
        }
        _ => Err(invalid_request("unknown library folder action")),
    }
}

/// The folder plus all its descendants.
fn branch(folders: &[Folder], folder_id: &str) -> BTreeSet<String> {
    let mut ids = BTreeSet::from([folder_id.to_string()]);
    loop {
        let mut grew = false;
        for folder in folders {
            if let Some(parent_id) = &folder.parent_id {
                if ids.contains(parent_id) && ids.insert(folder.id.clone()) {
                    grew = true;
                }
            }
        }
        if !grew {
            break;
        }
    }
    ids
}

/// The path from the root to a folder, inclusive. Breaks on cycles.
fn path(folders: &[Folder], folder_id: &str) -> Vec<Folder> {
    let by_id: BTreeMap<&str, &Folder> = folders.iter().map(|f| (f.id.as_str(), f)).collect();
    let mut out = Vec::new();
    let mut current = by_id.get(folder_id);
    while let Some(folder) = current {
        if out.iter().any(|f: &&Folder| f.id == folder.id) {
            break;
        }
        out.insert(0, folder);
        current = folder
            .parent_id
            .as_deref()
            .and_then(|parent_id| by_id.get(parent_id));
    }
    out.into_iter().cloned().collect()
}

/// The height of a folder: 0 with no children, else 1 + the tallest child.
fn height(folders: &[Folder], folder_id: &str) -> usize {
    fn walk(folders: &[Folder], folder_id: &str, seen: &mut BTreeSet<String>) -> usize {
        if !seen.insert(folder_id.to_string()) {
            return 0;
        }
        let mut best = 0;
        for folder in folders {
            if folder.parent_id.as_deref() == Some(folder_id) {
                best = best.max(1 + walk(folders, &folder.id, seen));
            }
        }
        best
    }
    walk(folders, folder_id, &mut BTreeSet::new())
}

fn require_folder<'a>(snapshot: &'a Snapshot, folder_id: &str) -> Result<&'a Folder, Refusal> {
    snapshot
        .folders
        .iter()
        .find(|folder| folder.id == folder_id)
        .ok_or_else(|| refuse("unknown-folder"))
}

fn same_placement(left: &BTreeMap<String, String>, right: &BTreeMap<String, String>) -> bool {
    left == right
}

/// Drop folders whose parent is missing, foreign, or itself, and
/// placements pointing at a missing folder; cap the depth at 5 levels.
fn normalize(snapshot: Snapshot) -> Snapshot {
    let mut by_id: BTreeMap<String, Folder> = BTreeMap::new();
    for folder in &snapshot.folders {
        by_id
            .entry(folder.id.clone())
            .or_insert_with(|| folder.clone());
    }
    let mut children: BTreeMap<String, Vec<String>> = BTreeMap::new();
    let mut tops: Vec<String> = Vec::new();
    for folder in by_id.values() {
        let parent = folder.parent_id.as_deref().and_then(|id| by_id.get(id));
        match parent {
            Some(parent) if parent.id != folder.id && parent.agent_id == folder.agent_id => {
                children
                    .entry(parent.id.clone())
                    .or_default()
                    .push(folder.id.clone());
            }
            _ => tops.push(folder.id.clone()),
        }
    }
    let mut levels: BTreeMap<String, usize> = BTreeMap::new();
    let mut parents: BTreeMap<String, String> = BTreeMap::new();
    let mut queue: Vec<String> = Vec::new();
    for top in &tops {
        levels.insert(top.clone(), 1);
        queue.push(top.clone());
    }
    // Folders unreachable from a top (a cycle) are re-rooted.
    for id in by_id.keys() {
        if !levels.contains_key(id) {
            levels.insert(id.clone(), 1);
            queue.push(id.clone());
        }
    }
    let mut index = 0;
    while index < queue.len() {
        let id = queue[index].clone();
        index += 1;
        let level = levels[&id];
        if level >= MAX_LEVELS {
            continue;
        }
        if let Some(kids) = children.get(&id).cloned() {
            for child in kids {
                if levels.contains_key(&child) {
                    continue;
                }
                levels.insert(child.clone(), level + 1);
                parents.insert(child.clone(), id.clone());
                queue.push(child);
            }
        }
    }
    let folders: Vec<Folder> = by_id
        .values()
        .map(|folder| Folder {
            id: folder.id.clone(),
            agent_id: folder.agent_id.clone(),
            name: folder.name.clone(),
            parent_id: parents.get(&folder.id).cloned(),
        })
        .collect();
    let placement: BTreeMap<String, String> = snapshot
        .placement
        .into_iter()
        .filter(|(_, folder_id)| by_id.contains_key(folder_id))
        .collect();
    Snapshot {
        revision: snapshot.revision,
        folders,
        placement,
    }
}

/// Place files into a folder, refusing when a file belongs to another
/// agent. Every file id is agentless on this host (no file registry), so
/// this only enforces the placement limit.
fn placed(
    snapshot: &Snapshot,
    file_ids: &[String],
    folder: &Folder,
) -> Result<BTreeMap<String, String>, Refusal> {
    let mut placement = snapshot.placement.clone();
    let mut seen = BTreeSet::new();
    for file_id in file_ids {
        if !seen.insert(file_id) {
            continue;
        }
        placement.insert(file_id.clone(), folder.id.clone());
    }
    if placement.len() > MAX_PLACEMENTS {
        return Err(refuse("file-limit"));
    }
    Ok(placement)
}

/// The pure state transition. `agents` is the set of agent ids known to
/// exist (checked before the write); file ids are all agentless here.
fn apply(
    current: Snapshot,
    action: &Action,
    agents: &BTreeSet<String>,
) -> Result<Snapshot, Refusal> {
    let revision = current.revision + 1;
    match action {
        Action::Create {
            id,
            agent_id,
            name,
            parent_id,
            file_ids,
        } => {
            if current.folders.len() >= MAX_FOLDERS {
                return Err(refuse("folder-limit"));
            }
            if !agents.contains(agent_id) {
                return Err(refuse("unknown-agent"));
            }
            if current.folders.iter().any(|folder| folder.id == *id) {
                return Err(refuse("taken-id"));
            }
            if let Some(parent_id) = parent_id {
                if require_folder(&current, parent_id)?.agent_id != *agent_id {
                    return Err(refuse("other-agent"));
                }
                if path(&current.folders, parent_id).len() >= MAX_LEVELS {
                    return Err(refuse("too-deep"));
                }
            }
            let folder = Folder {
                id: id.clone(),
                agent_id: agent_id.clone(),
                name: name.clone(),
                parent_id: parent_id.clone(),
            };
            let mut folders = current.folders.clone();
            folders.push(folder.clone());
            let placement = match file_ids {
                Some(file_ids) => placed(&current, file_ids, &folder)?,
                None => current.placement.clone(),
            };
            Ok(Snapshot {
                revision,
                folders,
                placement,
            })
        }
        Action::Rename { folder_id, name } => {
            let folder = require_folder(&current, folder_id)?;
            if *name == folder.name {
                return Ok(current);
            }
            Ok(Snapshot {
                revision,
                folders: current
                    .folders
                    .iter()
                    .map(|candidate| {
                        if candidate.id == *folder_id {
                            Folder {
                                name: name.clone(),
                                ..candidate.clone()
                            }
                        } else {
                            candidate.clone()
                        }
                    })
                    .collect(),
                placement: current.placement,
            })
        }
        Action::Delete { folder_id } => {
            require_folder(&current, folder_id)?;
            let gone = branch(&current.folders, folder_id);
            Ok(Snapshot {
                revision,
                folders: current
                    .folders
                    .into_iter()
                    .filter(|folder| !gone.contains(&folder.id))
                    .collect(),
                placement: current
                    .placement
                    .into_iter()
                    .filter(|(_, folder_id)| !gone.contains(folder_id))
                    .collect(),
            })
        }
        Action::Move {
            folder_id,
            parent_id,
            before_folder_id,
        } => {
            let moved = require_folder(&current, folder_id)?.clone();
            let branch_ids = branch(&current.folders, &moved.id);
            if let Some(parent_id) = parent_id {
                if branch_ids.contains(parent_id) {
                    return Err(refuse("into-itself"));
                }
                if require_folder(&current, parent_id)?.agent_id != moved.agent_id {
                    return Err(refuse("other-agent"));
                }
                let levels = path(&current.folders, parent_id).len()
                    + 1
                    + height(&current.folders, &moved.id);
                if levels > MAX_LEVELS {
                    return Err(refuse("too-deep"));
                }
            }
            if let Some(before_id) = before_folder_id {
                if before_id != &moved.id {
                    let before = require_folder(&current, before_id)?;
                    if before.agent_id != moved.agent_id
                        || before.parent_id.as_deref() != parent_id.as_deref()
                    {
                        return Err(refuse("unknown-folder"));
                    }
                }
            }
            let next = Folder {
                parent_id: parent_id.clone(),
                ..moved.clone()
            };
            let rest: Vec<Folder> = current
                .folders
                .iter()
                .filter(|folder| folder.id != moved.id)
                .cloned()
                .collect();
            let at = match before_folder_id {
                None => usize::MAX,
                Some(before_id) => rest
                    .iter()
                    .position(|folder| folder.id == *before_id)
                    .unwrap_or(usize::MAX),
            };
            let mut folders = rest.clone();
            if at == usize::MAX {
                folders.push(next);
            } else {
                folders.insert(at, next);
            }
            let same = (moved.parent_id.as_deref() == parent_id.as_deref())
                && folders
                    .iter()
                    .zip(current.folders.iter())
                    .all(|(a, b)| a.id == b.id);
            if same {
                return Ok(current);
            }
            Ok(Snapshot {
                revision,
                folders,
                placement: current.placement,
            })
        }
        Action::Place {
            file_ids,
            folder_id,
        } => {
            if file_ids.len() > MAX_ACTION_FILES {
                return Err(refuse("file-limit"));
            }
            let placement = match folder_id {
                None => {
                    let mut placement = current.placement.clone();
                    for file_id in file_ids {
                        placement.remove(file_id);
                    }
                    placement
                }
                Some(folder_id) => {
                    let folder = require_folder(&current, folder_id)?.clone();
                    placed(&current, file_ids, &folder)?
                }
            };
            if same_placement(&placement, &current.placement) {
                return Ok(current);
            }
            Ok(Snapshot {
                revision,
                folders: current.folders,
                placement,
            })
        }
        Action::Restore { folders, placement } => {
            let mut next_folders = current.folders.clone();
            let mut entries: Vec<(u64, &Folder)> = folders
                .iter()
                .map(|(index, folder)| (*index, folder))
                .collect();
            entries.sort_by_key(|(index, _)| *index);
            for (index, folder) in entries {
                if next_folders.iter().any(|f| f.id == folder.id) {
                    continue;
                }
                if next_folders.len() >= MAX_FOLDERS {
                    return Err(refuse("folder-limit"));
                }
                if !agents.contains(&folder.agent_id) {
                    return Err(refuse("unknown-agent"));
                }
                let at = (index as usize).min(next_folders.len());
                next_folders.insert(at, folder.clone());
            }
            let restored = normalize(Snapshot {
                revision,
                folders: next_folders,
                placement: BTreeMap::new(),
            })
            .folders;
            let by_id: BTreeMap<&str, &Folder> =
                restored.iter().map(|f| (f.id.as_str(), f)).collect();
            let mut merged = current.placement.clone();
            for (file_id, folder_id) in placement {
                let Some(folder) = by_id.get(folder_id.as_str()) else {
                    continue;
                };
                if merged.contains_key(file_id) {
                    continue;
                }
                let _ = folder;
                merged.insert(file_id.clone(), folder_id.clone());
            }
            if merged.len() > MAX_PLACEMENTS {
                return Err(refuse("file-limit"));
            }
            let same = restored.len() == current.folders.len()
                && restored
                    .iter()
                    .zip(current.folders.iter())
                    .all(|(a, b)| a.id == b.id)
                && same_placement(&merged, &current.placement);
            if same {
                return Ok(current);
            }
            Ok(Snapshot {
                revision,
                folders: restored,
                placement: merged,
            })
        }
    }
}

/// `POST /v1/library-folders` `{}` -> `{revision, folders, placement}`.
pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request("library folders read must be an object"));
    }
    Ok(Snapshot::from_json(&settings::load(ctx, SECTION)).to_json())
}

/// `POST /v1/library-folders/actions` `<action>` -> the new snapshot.
pub async fn actions(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let action = parse_action(body)?;
    // The agents the action references, checked against the DB before the
    // write (the pure transition only sees the verified set).
    let mut referenced: BTreeSet<String> = BTreeSet::new();
    match &action {
        Action::Create { agent_id, .. } => {
            referenced.insert(agent_id.clone());
        }
        Action::Restore { folders, .. } => {
            for (_, folder) in folders {
                referenced.insert(folder.agent_id.clone());
            }
        }
        _ => {}
    }
    let mut verified: BTreeSet<String> = BTreeSet::new();
    for agent_id in referenced {
        if !agent_exists(ctx, &agent_id).await {
            return Err(RpcError::new("not_found", "agent not found", 404));
        }
        verified.insert(agent_id);
    }
    let saved = settings::mutate(ctx, SECTION, |doc| {
        let current = Snapshot::from_json(doc);
        let next = apply(current, &action, &verified)?;
        *doc = next.to_json();
        Ok(())
    })
    .await?;
    Ok(saved)
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> std::path::PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &std::path::Path) -> Ctx {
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

    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("folders-{}", new_uuid()),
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

    fn result_body(frame: &Value) -> &Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    fn error_code(frame: &Value) -> (&str, u64) {
        (
            frame["error"]["code"].as_str().unwrap_or(""),
            frame["error"]["status"].as_u64().unwrap_or(0),
        )
    }

    async fn make_agent(ctx: &Ctx, agent_id: &str) {
        let workspace = ctx.workdir.join("Agents").join(agent_id);
        std::fs::create_dir_all(&workspace).expect("agent workspace");
        let now = now_rfc3339_millis();
        let script = format!(
            "INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, sort_order, agent_json, last_event_sequence) \
             VALUES ({id}, {thread}, 'opencode/test', {now}, 0, {json}, 0);",
            id = sql_lit(agent_id),
            thread = sql_lit("t-test"),
            now = sql_lit(&now),
            json = sql_lit(&json!({"id": agent_id}).to_string()),
        );
        run_sqlite_cli_sync(ctx, &script, false).expect("insert agent");
    }

    #[test]
    fn apply_create_rename_delete_round_trip() {
        let agents = BTreeSet::from(["agent-1".to_string()]);
        let empty = Snapshot::empty();
        // Create a top folder with files.
        let created = apply(
            empty,
            &Action::Create {
                id: "f1".to_string(),
                agent_id: "agent-1".to_string(),
                name: "  Docs  ".to_string(),
                parent_id: None,
                file_ids: Some(vec!["file-a".to_string(), "file-b".to_string()]),
            },
            &agents,
        )
        .expect("create");
        assert_eq!(created.revision, 1);
        assert_eq!(created.folders.len(), 1);
        assert_eq!(created.folders[0].name, "Docs");
        assert_eq!(created.placement.len(), 2);
        // A duplicate id is a 400; an unknown agent is a 404.
        assert_eq!(
            apply(
                created.clone(),
                &Action::Create {
                    id: "f1".to_string(),
                    agent_id: "agent-1".to_string(),
                    name: "Again".to_string(),
                    parent_id: None,
                    file_ids: None,
                },
                &agents,
            )
            .unwrap_err()
            .1,
            400
        );
        assert_eq!(
            apply(
                created.clone(),
                &Action::Create {
                    id: "f2".to_string(),
                    agent_id: "ghost".to_string(),
                    name: "Ghost".to_string(),
                    parent_id: None,
                    file_ids: None,
                },
                &agents,
            )
            .unwrap_err()
            .1,
            404
        );
        // Rename to the same name changes nothing (no revision bump).
        let same = apply(
            created.clone(),
            &Action::Rename {
                folder_id: "f1".to_string(),
                name: "Docs".to_string(),
            },
            &agents,
        )
        .expect("same rename");
        assert_eq!(same.revision, 1);
        // Rename for real, then delete the branch (placement goes too).
        let renamed = apply(
            created.clone(),
            &Action::Rename {
                folder_id: "f1".to_string(),
                name: "Papers".to_string(),
            },
            &agents,
        )
        .expect("rename");
        assert_eq!(renamed.revision, 2);
        assert_eq!(renamed.folders[0].name, "Papers");
        let deleted = apply(
            renamed,
            &Action::Delete {
                folder_id: "f1".to_string(),
            },
            &agents,
        )
        .expect("delete");
        assert_eq!(deleted.revision, 3);
        assert!(deleted.folders.is_empty());
        assert!(deleted.placement.is_empty());
    }

    #[test]
    fn apply_move_refuses_cycles_and_depth() {
        let agents = BTreeSet::from(["agent-1".to_string()]);
        let mut snap = Snapshot::empty();
        for (id, parent) in [("a", None), ("b", Some("a")), ("c", Some("b"))] {
            snap = apply(
                snap,
                &Action::Create {
                    id: id.to_string(),
                    agent_id: "agent-1".to_string(),
                    name: id.to_string(),
                    parent_id: parent.map(str::to_string),
                    file_ids: None,
                },
                &agents,
            )
            .expect("create chain");
        }
        // Moving a parent into its own child is a 400.
        assert_eq!(
            apply(
                snap.clone(),
                &Action::Move {
                    folder_id: "a".to_string(),
                    parent_id: Some("c".to_string()),
                    before_folder_id: None,
                },
                &agents,
            )
            .unwrap_err()
            .1,
            400
        );
        // Moving an unknown folder is a 404.
        assert_eq!(
            apply(
                snap.clone(),
                &Action::Move {
                    folder_id: "nope".to_string(),
                    parent_id: None,
                    before_folder_id: None,
                },
                &agents,
            )
            .unwrap_err()
            .1,
            404
        );
        // Moving c to the root works and keeps the order otherwise.
        let moved = apply(
            snap.clone(),
            &Action::Move {
                folder_id: "c".to_string(),
                parent_id: None,
                before_folder_id: None,
            },
            &agents,
        )
        .expect("move to root");
        assert_eq!(moved.folders[2].id, "c");
        assert_eq!(moved.folders[2].parent_id, None);
    }

    #[tokio::test]
    async fn read_and_actions_round_trip() {
        let dir = scratch("library-folders");
        let ctx = ctx_for(&dir);
        make_agent(&ctx, "agent-1").await;
        let frame = rpc(&ctx, "POST", "/v1/library-folders", json!({})).await;
        let body = result_body(&frame);
        assert_eq!(body["revision"], 0);
        assert_eq!(body["folders"], json!([]));
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/library-folders/actions",
            json!({"type": "create", "id": "f1", "agentId": "agent-1", "name": "Docs", "fileIds": ["file-a"]}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["revision"], 1);
        assert_eq!(body["folders"][0]["name"], "Docs");
        assert_eq!(body["placement"]["file-a"], "f1");
        // Unknown keys are a 400; an unknown agent is a 404.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/library-folders/actions",
            json!({"type": "create", "id": "f2", "agentId": "agent-1", "name": "X", "bogus": 1}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400));
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/library-folders/actions",
            json!({"type": "create", "id": "f2", "agentId": "ghost", "name": "X"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("not_found", 404));
        // Place into a missing folder is a 404.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/library-folders/actions",
            json!({"type": "place", "fileIds": ["file-a"], "folderId": "nope"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("not_found", 404));
    }
}
