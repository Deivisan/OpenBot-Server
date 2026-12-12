//! Workflow folders — `GET /v1/workflow-folders` + `POST
//! /v1/workflow-folders/actions` (`workflow-folders-v1`).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` in the fork
//! (`workflow-folders-v1.ts`) and the shared folder logic in
//! `packages/contracts/src/ipc-workflow-folders.ts`.
//!
//! The snapshot is `{revision, folders, placement}` and lives in the
//! `workflow-folders` settings section. A folder is `{id, name}` (no
//! agent, no parent — unlike library folders); `placement` maps
//! `workflowId -> folderId` (both identifiers, at most 10,000 entries).
//!
//! Semantics mirror `applyWorkflowFolderAction` in the fork exactly:
//! * `create` — refuses `folder-limit` (200 folders) and `taken-id`;
//!   the name is trimmed and must be 1..80 UTF-16 units; optional
//!   `workflowIds` are placed into the new folder (each must be a known
//!   workflow, else `unknown-workflow`).
//! * `rename` — refuses `unknown-folder`; renaming to the same name is a
//!   no-op (the snapshot, revision included, is returned unchanged).
//! * `delete` — refuses `unknown-folder`; drops the folder and every
//!   placement pointing at it.
//! * `place` — `folderId: null` removes the placements (without
//!   validating the workflow ids, as in the fork); otherwise the folder
//!   must exist and every workflow id must be known, else
//!   `unknown-workflow`. A placement that changes nothing is a no-op
//!   (revision unchanged).
//! * `unknown-folder` / `unknown-workflow` are 404s; the other refusals
//!   are 400s.
//!
//! The known-workflow context is read from the `workflows` section (the
//! workflow store in `workflows.rs`), so a workflow can only be placed
//! after it exists.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `utf16_len_ok`).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::collections::{BTreeMap, HashSet};

const SECTION: &str = "workflow-folders";
const WORKFLOWS_SECTION: &str = "workflows";
const MAX_FOLDERS: usize = 200;
const MAX_NAME_UTF16: usize = 80;
const MAX_PLACEMENTS: usize = 10_000;
const MAX_ACTION_WORKFLOWS: usize = 1_000;

#[derive(Clone, Debug)]
struct Folder {
    id: String,
    name: String,
}

impl Folder {
    fn from_json(value: &Value) -> Option<Folder> {
        let id = value.get("id")?.as_str()?;
        let name = value.get("name")?.as_str()?;
        if !is_identifier(id) || name.is_empty() || !utf16_len_ok(name, MAX_NAME_UTF16) {
            return None;
        }
        Some(Folder {
            id: id.to_string(),
            name: name.to_string(),
        })
    }

    fn to_json(&self) -> Value {
        json!({"id": self.id, "name": self.name})
    }
}

#[derive(Clone, Debug)]
struct Snapshot {
    revision: u64,
    folders: Vec<Folder>,
    placement: BTreeMap<String, String>,
}

impl Snapshot {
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
                    .filter_map(|(workflow_id, folder_id)| {
                        folder_id
                            .as_str()
                            .map(|folder_id| (workflow_id.clone(), folder_id.to_string()))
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
/// unknown-folder / unknown-workflow are 404, the rest 400.
struct Refusal(&'static str, u16);

fn refuse(reason: &'static str) -> Refusal {
    let status = match reason {
        "unknown-folder" | "unknown-workflow" => 404,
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
            &format!("workflow folder change refused: {}", refusal.0),
            refusal.1,
        )
    }
}

enum Action {
    Create {
        id: String,
        name: String,
        workflow_ids: Option<Vec<String>>,
    },
    Rename {
        folder_id: String,
        name: String,
    },
    Delete {
        folder_id: String,
    },
    Place {
        workflow_ids: Vec<String>,
        folder_id: Option<String>,
    },
}

fn exact_keys(body: &Value, keys: &[&str]) -> Result<(), RpcError> {
    let object = match body.as_object() {
        Some(object) => object,
        None => return Err(invalid_request("workflow folder action must be an object")),
    };
    if object.keys().any(|key| !keys.contains(&key.as_str())) {
        return Err(invalid_request("workflow folder action has unknown keys"));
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
            "workflow folder name must be 1-80 characters",
        ));
    }
    Ok(name)
}

fn workflow_id_list(body: &Value, key: &str) -> Result<Vec<String>, RpcError> {
    match body.get(key).and_then(Value::as_array) {
        Some(ids) if ids.len() <= MAX_ACTION_WORKFLOWS => {
            let mut out = Vec::new();
            for id in ids {
                match id.as_str() {
                    Some(id) if is_identifier(id) => out.push(id.to_string()),
                    _ => {
                        return Err(invalid_request(&format!(
                            "{key} must be workflow id strings"
                        )));
                    }
                }
            }
            Ok(out)
        }
        _ => Err(invalid_request(&format!(
            "{key} must be a list of at most {MAX_ACTION_WORKFLOWS} workflow ids"
        ))),
    }
}

fn optional_workflow_id_list(body: &Value, key: &str) -> Result<Option<Vec<String>>, RpcError> {
    match body.get(key) {
        None => Ok(None),
        Some(_) => Ok(Some(workflow_id_list(body, key)?)),
    }
}

fn parse_action(body: &Value) -> Result<Action, RpcError> {
    if !body.is_object() {
        return Err(invalid_request("workflow folder action must be an object"));
    }
    match body.get("type").and_then(Value::as_str) {
        Some("create") => {
            exact_keys(body, &["type", "id", "name", "workflowIds"])?;
            Ok(Action::Create {
                id: required_id(body, "id")?,
                name: folder_name(body, "name")?,
                workflow_ids: optional_workflow_id_list(body, "workflowIds")?,
            })
        }
        Some("rename") => {
            exact_keys(body, &["type", "folderId", "name"])?;
            Ok(Action::Rename {
                folder_id: required_id(body, "folderId")?,
                name: folder_name(body, "name")?,
            })
        }
        Some("delete") => {
            exact_keys(body, &["type", "folderId"])?;
            Ok(Action::Delete {
                folder_id: required_id(body, "folderId")?,
            })
        }
        Some("place") => {
            exact_keys(body, &["type", "workflowIds", "folderId"])?;
            Ok(Action::Place {
                workflow_ids: workflow_id_list(body, "workflowIds")?,
                folder_id: optional_id(body, "folderId")?,
            })
        }
        _ => Err(invalid_request("workflow folder action type is required")),
    }
}

fn placed(
    placement: &BTreeMap<String, String>,
    workflow_ids: &[String],
    folder_id: &str,
    known_workflows: &HashSet<String>,
) -> Result<BTreeMap<String, String>, Refusal> {
    if workflow_ids.len() > MAX_ACTION_WORKFLOWS {
        return Err(refuse("placement-limit"));
    }
    let mut next = placement.clone();
    for workflow_id in workflow_ids {
        if !known_workflows.contains(workflow_id) {
            return Err(refuse("unknown-workflow"));
        }
        next.insert(workflow_id.clone(), folder_id.to_string());
    }
    if next.len() > MAX_PLACEMENTS {
        return Err(refuse("placement-limit"));
    }
    Ok(next)
}

fn apply_action(
    current: &Snapshot,
    action: Action,
    known_workflows: &HashSet<String>,
) -> Result<Snapshot, Refusal> {
    let revision = current.revision + 1;
    match action {
        Action::Create {
            id,
            name,
            workflow_ids,
        } => {
            if current.folders.len() >= MAX_FOLDERS {
                return Err(refuse("folder-limit"));
            }
            if current.folders.iter().any(|folder| folder.id == id) {
                return Err(refuse("taken-id"));
            }
            let folder = Folder {
                id: id.clone(),
                name,
            };
            let mut folders = current.folders.clone();
            folders.push(folder);
            let placement = match workflow_ids {
                Some(ids) => placed(&current.placement, &ids, &id, known_workflows)?,
                None => current.placement.clone(),
            };
            Ok(Snapshot {
                revision,
                folders,
                placement,
            })
        }
        Action::Rename { folder_id, name } => {
            let Some(folder) = current.folders.iter().find(|f| f.id == folder_id) else {
                return Err(refuse("unknown-folder"));
            };
            if name == folder.name {
                return Ok(current.clone());
            }
            let folders = current
                .folders
                .iter()
                .map(|candidate| {
                    if candidate.id == folder_id {
                        Folder {
                            id: candidate.id.clone(),
                            name: name.clone(),
                        }
                    } else {
                        candidate.clone()
                    }
                })
                .collect();
            Ok(Snapshot {
                revision,
                folders,
                placement: current.placement.clone(),
            })
        }
        Action::Delete { folder_id } => {
            if !current.folders.iter().any(|f| f.id == folder_id) {
                return Err(refuse("unknown-folder"));
            }
            Ok(Snapshot {
                revision,
                folders: current
                    .folders
                    .iter()
                    .filter(|folder| folder.id != folder_id)
                    .cloned()
                    .collect(),
                placement: current
                    .placement
                    .iter()
                    .filter(|(_, placed_folder)| *placed_folder != &folder_id)
                    .map(|(k, v)| (k.clone(), v.clone()))
                    .collect(),
            })
        }
        Action::Place {
            workflow_ids,
            folder_id,
        } => {
            let placement = match folder_id {
                None => {
                    if workflow_ids.len() > MAX_ACTION_WORKFLOWS {
                        return Err(refuse("placement-limit"));
                    }
                    let mut next = current.placement.clone();
                    for workflow_id in &workflow_ids {
                        next.remove(workflow_id);
                    }
                    next
                }
                Some(folder_id) => {
                    if !current.folders.iter().any(|f| f.id == folder_id) {
                        return Err(refuse("unknown-folder"));
                    }
                    placed(
                        &current.placement,
                        &workflow_ids,
                        &folder_id,
                        known_workflows,
                    )?
                }
            };
            if placement == current.placement {
                return Ok(current.clone());
            }
            Ok(Snapshot {
                revision,
                folders: current.folders.clone(),
                placement,
            })
        }
    }
}

/// Codec-shaped answer: the workflow folders snapshot (empty by default).
pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request("workflow folders body must be an object"));
    }
    let doc = settings::load(ctx, SECTION);
    Ok(Snapshot::from_json(&doc).to_json())
}

/// Apply one folder action and answer the resulting snapshot.
pub async fn actions(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let action = parse_action(body)?;
    let known_workflows: HashSet<String> = {
        let doc = settings::load(ctx, WORKFLOWS_SECTION);
        doc.get("workflows")
            .and_then(Value::as_object)
            .map(|map| map.keys().cloned().collect())
            .unwrap_or_default()
    };
    let saved = settings::mutate(ctx, SECTION, |doc| {
        let current = Snapshot::from_json(doc);
        let next = apply_action(&current, action, &known_workflows)?;
        *doc = next.to_json();
        Ok(())
    })
    .await?;
    Ok(Snapshot::from_json(&saved).to_json())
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
            "requestId": format!("workflow-folders-{}", new_uuid()),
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
    async fn workflow_folders_crud_and_place() {
        let dir = scratch("workflow-folders");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/workflow-folders", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"revision": 0, "folders": [], "placement": {}})
        );

        // Create a folder.
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "create", "id": "f1", "name": "Manhã"}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["revision"], json!(1));
        assert_eq!(body["folders"], json!([{"id": "f1", "name": "Manhã"}]));

        // Taken id is a 400.
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "create", "id": "f1", "name": "Outra"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));

        // Placing an unknown workflow is a 404.
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "place", "workflowIds": ["w-nope"], "folderId": "f1"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("not_found"), &json!(404)));

        // Create a workflow, then place it.
        let frame = rpc(&ctx, "/v1/workflows/create", json!({"title": "Rotina"})).await;
        let workflow_id = result_body(&frame)["summary"]["id"]
            .as_str()
            .expect("workflow id")
            .to_string();
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "place", "workflowIds": [workflow_id], "folderId": "f1"}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["revision"], json!(2));
        assert_eq!(body["placement"][workflow_id.as_str()], json!("f1"));

        // Placing the same workflow again is a no-op (revision unchanged).
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "place", "workflowIds": [workflow_id], "folderId": "f1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["revision"], json!(2));

        // Rename to the same name is a no-op too.
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "rename", "folderId": "f1", "name": "Manhã"}),
        )
        .await;
        assert_eq!(result_body(&frame)["revision"], json!(2));

        // Delete drops the folder and its placements.
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "delete", "folderId": "f1"}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["folders"], json!([]));
        assert_eq!(body["placement"], json!({}));

        // Unknown folder is a 404.
        let frame = rpc(
            &ctx,
            "/v1/workflow-folders/actions",
            json!({"type": "delete", "folderId": "f1"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("not_found"), &json!(404)));
    }
}
