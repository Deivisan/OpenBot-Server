//! Workflows — the visual node-graph workflow store (`workflows-v1`) plus
//! the workflow-adjacent single-route capabilities
//! (`workflows-step-settings-v1`, `workflows-portable-v1`,
//! `workflows-pause-v1`, `workflows-media-v1`, `workflows-github-v1`).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` in the fork
//! (`workflows-v1.ts`, `workflows-step-settings-v1.ts`,
//! `workflows-portable-v1.ts`, `workflows-pause-v1.ts`,
//! `workflows-media-v1.ts`, `workflows-github-v1.ts`).
//!
//! The store lives in the `workflows` settings section
//! (`{workflows: {<id>: <record>}}`), one record per workflow:
//! `{id, title, paused?, steps, updatedAt, lastRun, graph, revision,
//! versions: [{id, at, kind, revision, graph}], triggers: []}`.
//! Versions are capped at 100 (the codec's `list(version, 100)`); the
//! oldest is dropped. `steps` is the node count; `lastRun` is always
//! `null` (no run has ever executed here); `triggers` is always `[]`
//! (no schedule/webhook trigger scheduler on this host).
//!
//! * Graph CRUD is real: `list` returns stored summaries, `get` the
//!   detail, `create` / `rename` / `delete` mutate the store, `save-graph`
//!   checks `baseRevision` (a stale base answers
//!   `{ok: false, conflict: <current detail>}`, 200 — the codec's
//!   `saveResult`), `versions` / `version-graph` / `restore-version`
//!   read and restore stored versions.
//! * Execution is honestly unavailable: `start-run` / `run-step` /
//!   `stop-step` / `stop-run` / `retry-step` / `decide` answer an honest
//!   400 — there is no workflow engine on this host to run a step.
//!   `runs` answers the empty page (`{runs: [], soloSteps: [],
//!   nextBefore: null}`) and `run` is a 404 (no run has ever existed).
//!   `rotate-webhook-secret` is a 400 (no webhook server). `workflows-v1`
//!   is therefore **not** announced.
//! * `step-settings` reads a step's stored fields: the step is found by id
//!   across stored workflows and its node `fields` are returned as
//!   `settings` (`sources` is always `null` — no attachments registry);
//!   an unknown step answers `{settings: null, sources: null}`. Announced.
//! * `export` serializes a stored workflow as text (`{text, assets: [],
//!   problem: null}` — no file assets are stored). Announced.
//! * `pause` flips the stored `paused` flag and returns the summary.
//!   Announced.
//! * `keep-picture` (media) is a 400 (no media generation) and the GitHub
//!   routes (`catalog` / `options` / `history` / `run-last-event`) are
//!   400s (no GitHub integration, no runs). Not announced.
//!
//! Mutations emit `workflows-changed` (best-effort, like
//! `host-turn-limits-changed`). All string limits are UTF-16 units (JS
//! `.length`), never chars.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod workflows` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `utf16_len_ok`).

use super::settings;
use super::*;

const SECTION: &str = "workflows";
const MAX_NODES: usize = 200;
const MAX_EDGES: usize = 400;
const MAX_STROKES: usize = 500;
const MAX_VERSIONS: usize = 100;
const MAX_TITLE_UTF16: usize = 160;
const MAX_NODE_FIELDS: usize = 32;
const MAX_FIELD_NAME_UTF16: usize = 64;

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn now_iso() -> String {
    chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true)
}

fn is_token(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 32
        && value
            .bytes()
            .next()
            .map(|b| b.is_ascii_lowercase())
            .unwrap_or(false)
        && value
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

fn validate_title(body: &Value) -> Result<String, RpcError> {
    let Some(title) = body.get("title").and_then(Value::as_str) else {
        return Err(invalid_request("workflow title is required"));
    };
    let trimmed = title.trim();
    if trimmed.is_empty() || !utf16_len_ok(trimmed, MAX_TITLE_UTF16) {
        return Err(invalid_request(
            "workflow title must be 1..160 UTF-16 units",
        ));
    }
    Ok(trimmed.to_string())
}

fn validate_graph(value: &Value) -> Result<Value, RpcError> {
    let Some(graph) = value.as_object() else {
        return Err(invalid_request("workflow graph must be an object"));
    };
    let nodes = graph
        .get("nodes")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("workflow graph nodes must be an array"))?;
    if nodes.len() > MAX_NODES {
        return Err(invalid_request("workflow graph has too many nodes"));
    }
    for node in nodes {
        let Some(node) = node.as_object() else {
            return Err(invalid_request("workflow node must be an object"));
        };
        if !node
            .get("id")
            .and_then(Value::as_str)
            .map(is_identifier)
            .unwrap_or(false)
        {
            return Err(invalid_request("workflow node id must be an identifier"));
        }
        if !node
            .get("kind")
            .and_then(Value::as_str)
            .map(is_token)
            .unwrap_or(false)
        {
            return Err(invalid_request("workflow node kind must be a token"));
        }
        let Some(fields) = node.get("fields").and_then(Value::as_object) else {
            return Err(invalid_request("workflow node fields must be an object"));
        };
        if fields.len() > MAX_NODE_FIELDS {
            return Err(invalid_request("workflow node has too many fields"));
        }
        for name in fields.keys() {
            if name.is_empty() || !utf16_len_ok(name, MAX_FIELD_NAME_UTF16) {
                return Err(invalid_request(
                    "workflow field name must be 1..64 UTF-16 units",
                ));
            }
        }
    }
    let edges = graph
        .get("edges")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("workflow graph edges must be an array"))?;
    if edges.len() > MAX_EDGES {
        return Err(invalid_request("workflow graph has too many edges"));
    }
    for edge in edges {
        let Some(edge) = edge.as_object() else {
            return Err(invalid_request("workflow edge must be an object"));
        };
        for key in ["id", "from", "to"] {
            if !edge
                .get(key)
                .and_then(Value::as_str)
                .map(is_identifier)
                .unwrap_or(false)
            {
                return Err(invalid_request(&format!(
                    "workflow edge {key} must be an identifier"
                )));
            }
        }
    }
    let strokes = graph
        .get("strokes")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("workflow graph strokes must be an array"))?;
    if strokes.len() > MAX_STROKES {
        return Err(invalid_request("workflow graph has too many strokes"));
    }
    Ok(value.clone())
}

fn empty_graph() -> Value {
    json!({"nodes": [], "edges": [], "strokes": []})
}

fn summary_of(record: &Value) -> Value {
    let mut out = json!({
        "id": record["id"],
        "title": record["title"],
        "steps": record["steps"],
        "updatedAt": record["updatedAt"],
        "lastRun": Value::Null,
    });
    if record
        .get("paused")
        .and_then(Value::as_bool)
        .unwrap_or(false)
    {
        out["paused"] = json!(true);
    }
    out
}

fn detail_of(record: &Value) -> Value {
    json!({
        "summary": summary_of(record),
        "graph": record["graph"],
        "revision": record["revision"],
        "triggers": [],
        "format": 1,
    })
}

fn workflows_map(doc: &Value) -> Option<&serde_json::Map<String, Value>> {
    doc.get("workflows").and_then(Value::as_object)
}

fn find_workflow<'a>(doc: &'a Value, id: &str) -> Option<&'a Value> {
    workflows_map(doc).and_then(|map| map.get(id))
}

fn workflow_id(body: &Value) -> Result<&str, RpcError> {
    let Some(id) = body.get("workflowId").and_then(Value::as_str) else {
        return Err(invalid_request("workflowId must be an identifier"));
    };
    if !is_identifier(id) {
        return Err(invalid_request("workflowId must be an identifier"));
    }
    Ok(id)
}

async fn emit_changed(ctx: &Ctx, workflow_id: &str) {
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(
            events,
            json!({"type": "workflows-changed", "workflowId": workflow_id}),
        )
        .await;
    }
}

// ---------------------------------------------------------------------------
// workflows-v1: graph CRUD (real store)
// ---------------------------------------------------------------------------

/// Codec-shaped answer: the stored workflow summaries, newest first.
pub(super) async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflows list")?;
    let doc = settings::load(ctx, SECTION);
    let mut summaries: Vec<Value> = workflows_map(&doc)
        .map(|map| map.values().map(summary_of).collect())
        .unwrap_or_default();
    summaries.sort_by(|a, b| {
        b["updatedAt"]
            .as_str()
            .unwrap_or("")
            .cmp(a["updatedAt"].as_str().unwrap_or(""))
    });
    Ok(json!({"workflows": summaries}))
}

/// Codec-shaped answer: the workflow detail. Unknown id is a 404.
pub(super) async fn get(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow get")?;
    let id = workflow_id(body)?;
    let doc = settings::load(ctx, SECTION);
    match find_workflow(&doc, id) {
        Some(record) => Ok(detail_of(record)),
        None => Err(RpcError::new("not_found", "workflow not found", 404)),
    }
}

/// Create a workflow in the store and answer its detail.
pub(super) async fn create(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow create")?;
    let title = validate_title(body)?;
    let graph = match body.get("graph") {
        Some(graph) => validate_graph(graph)?,
        None => empty_graph(),
    };
    let paused = match body.get("paused") {
        Some(Value::Bool(true)) => true,
        Some(_) => return Err(invalid_request("workflow paused must be true when present")),
        None => false,
    };
    let id = new_uuid();
    let at = now_iso();
    let record = json!({
        "id": id,
        "title": title,
        "paused": paused,
        "steps": graph["nodes"].as_array().map(Vec::len).unwrap_or(0),
        "updatedAt": at,
        "graph": graph,
        "revision": 1,
        "versions": [{"id": new_uuid(), "at": at, "kind": "create", "revision": 1, "graph": graph}],
    });
    let detail = detail_of(&record);
    let id_for_event = id.clone();
    settings::mutate(ctx, SECTION, |doc| {
        if doc.get("workflows").is_none() {
            doc["workflows"] = json!({});
        }
        doc["workflows"][id] = record;
        Ok(())
    })
    .await?;
    emit_changed(ctx, &id_for_event).await;
    Ok(detail)
}

/// Rename a stored workflow and answer its summary.
pub(super) async fn rename(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow rename")?;
    let title = validate_title(body)?;
    let id = workflow_id(body)?;
    let at = now_iso();
    let saved = settings::mutate(ctx, SECTION, |doc| {
        let Some(record) = doc.get_mut("workflows").and_then(|w| w.get_mut(id)) else {
            return Err(RpcError::new("not_found", "workflow not found", 404));
        };
        record["title"] = json!(title);
        record["updatedAt"] = json!(at);
        Ok(())
    })
    .await?;
    let record = saved["workflows"][id].clone();
    emit_changed(ctx, id).await;
    Ok(summary_of(&record))
}

/// Delete a stored workflow and answer `{}`.
pub(super) async fn delete(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow delete")?;
    let id = workflow_id(body)?;
    settings::mutate(ctx, SECTION, |doc| {
        let removed = doc
            .get_mut("workflows")
            .and_then(|w| w.as_object_mut())
            .map(|map| map.remove(id).is_some())
            .unwrap_or(false);
        if !removed {
            return Err(RpcError::new("not_found", "workflow not found", 404));
        }
        Ok(())
    })
    .await?;
    emit_changed(ctx, id).await;
    Ok(json!({}))
}

/// Save a graph. A stale `baseRevision` answers `{ok: false, conflict}`
/// (200); otherwise the graph is stored, the revision bumps and a version
/// is recorded.
pub(super) async fn save_graph(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow save graph")?;
    let id = workflow_id(body)?;
    let Some(base_revision) = body.get("baseRevision").and_then(Value::as_u64) else {
        return Err(invalid_request("workflow baseRevision must be a count"));
    };
    let Some(graph) = body.get("graph") else {
        return Err(invalid_request("workflow graph is required"));
    };
    let graph = validate_graph(graph)?;
    // Check the revision before writing: a stale base is a conflict, not
    // an error, and must not touch the store.
    let doc = settings::load(ctx, SECTION);
    let Some(record) = find_workflow(&doc, id) else {
        return Err(RpcError::new("not_found", "workflow not found", 404));
    };
    let current = record.get("revision").and_then(Value::as_u64).unwrap_or(0);
    if base_revision != current {
        return Ok(json!({"ok": false, "conflict": detail_of(record)}));
    }
    let revision = current + 1;
    let at = now_iso();
    settings::mutate(ctx, SECTION, |doc| {
        let Some(record) = doc.get_mut("workflows").and_then(|w| w.get_mut(id)) else {
            return Err(RpcError::new("not_found", "workflow not found", 404));
        };
        record["graph"] = graph.clone();
        record["steps"] = json!(graph["nodes"].as_array().map(Vec::len).unwrap_or(0));
        record["revision"] = json!(revision);
        record["updatedAt"] = json!(at);
        let versions = record["versions"].as_array_mut().expect("versions array");
        versions.push(json!({
            "id": new_uuid(), "at": at, "kind": "save",
            "revision": revision, "graph": graph,
        }));
        while versions.len() > MAX_VERSIONS {
            versions.remove(0);
        }
        Ok(())
    })
    .await?;
    emit_changed(ctx, id).await;
    Ok(json!({"ok": true, "revision": revision}))
}

/// Codec-shaped answer: the stored versions (newest last), without graphs.
pub(super) async fn versions(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow versions")?;
    let id = workflow_id(body)?;
    let doc = settings::load(ctx, SECTION);
    let Some(record) = find_workflow(&doc, id) else {
        return Err(RpcError::new("not_found", "workflow not found", 404));
    };
    let versions: Vec<Value> = record["versions"]
        .as_array()
        .cloned()
        .unwrap_or_default()
        .into_iter()
        .map(
            |v| json!({"id": v["id"], "at": v["at"], "kind": v["kind"], "revision": v["revision"]}),
        )
        .collect();
    Ok(json!({"versions": versions}))
}

/// Codec-shaped answer: one stored version's graph.
pub(super) async fn version_graph(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow version graph")?;
    let (id, version_id) = workflow_and_version_ids(body)?;
    let doc = settings::load(ctx, SECTION);
    let Some(record) = find_workflow(&doc, id) else {
        return Err(RpcError::new("not_found", "workflow not found", 404));
    };
    let Some(version) = record["versions"].as_array().and_then(|list| {
        list.iter()
            .find(|v| v.get("id").and_then(Value::as_str) == Some(version_id))
    }) else {
        return Err(RpcError::new(
            "not_found",
            "workflow version not found",
            404,
        ));
    };
    Ok(json!({"graph": version["graph"].clone()}))
}

/// Restore a stored version's graph (new revision, new version entry) and
/// answer the detail.
pub(super) async fn restore_version(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow restore version")?;
    let (id, version_id) = workflow_and_version_ids(body)?;
    let at = now_iso();
    let saved = settings::mutate(ctx, SECTION, |doc| {
        let Some(record) = doc.get_mut("workflows").and_then(|w| w.get_mut(id)) else {
            return Err(RpcError::new("not_found", "workflow not found", 404));
        };
        let Some(version) = record["versions"].as_array().and_then(|list| {
            list.iter()
                .find(|v| v.get("id").and_then(Value::as_str) == Some(version_id))
                .cloned()
        }) else {
            return Err(RpcError::new(
                "not_found",
                "workflow version not found",
                404,
            ));
        };
        let graph = version["graph"].clone();
        let revision = record.get("revision").and_then(Value::as_u64).unwrap_or(0) + 1;
        record["graph"] = graph.clone();
        record["steps"] = json!(graph["nodes"].as_array().map(Vec::len).unwrap_or(0));
        record["revision"] = json!(revision);
        record["updatedAt"] = json!(at);
        let versions = record["versions"].as_array_mut().expect("versions array");
        versions.push(json!({
            "id": new_uuid(), "at": at, "kind": "restore",
            "revision": revision, "graph": graph,
        }));
        while versions.len() > MAX_VERSIONS {
            versions.remove(0);
        }
        Ok(())
    })
    .await?;
    let record = saved["workflows"][id].clone();
    emit_changed(ctx, id).await;
    Ok(detail_of(&record))
}

fn workflow_and_version_ids(body: &Value) -> Result<(&str, &str), RpcError> {
    let id = workflow_id(body)?;
    let Some(version_id) = body.get("versionId").and_then(Value::as_str) else {
        return Err(invalid_request("versionId must be an identifier"));
    };
    if !is_identifier(version_id) {
        return Err(invalid_request("versionId must be an identifier"));
    }
    Ok((id, version_id))
}

// ---------------------------------------------------------------------------
// workflows-v1: runs (no engine)
// ---------------------------------------------------------------------------

/// Honest 400: starting a run needs a workflow engine.
pub(super) async fn start_run(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow runs are unavailable on this host",
    ))
}

/// Honest 400: running a step needs a workflow engine.
pub(super) async fn run_step(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow runs are unavailable on this host",
    ))
}

/// Honest 400: no step is running on this host.
pub(super) async fn stop_step(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow runs are unavailable on this host",
    ))
}

/// Honest 400: no run is running on this host.
pub(super) async fn stop_run(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow runs are unavailable on this host",
    ))
}

/// Honest 400: no step is waiting on this host.
pub(super) async fn retry_step(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow runs are unavailable on this host",
    ))
}

/// Honest 400: no step is waiting for a decision on this host.
pub(super) async fn decide(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow runs are unavailable on this host",
    ))
}

/// Codec-shaped answer: the run page, empty — no run has ever executed
/// here. The workflow must exist; `limit` is 1..50.
pub(super) async fn runs(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow runs")?;
    let id = workflow_id(body)?;
    match body.get("limit").and_then(Value::as_u64) {
        Some(n) if (1..=50).contains(&n) => {}
        _ => return Err(invalid_request("workflow runs limit must be 1..50")),
    }
    let doc = settings::load(ctx, SECTION);
    if find_workflow(&doc, id).is_none() {
        return Err(RpcError::new("not_found", "workflow not found", 404));
    }
    Ok(json!({"runs": [], "soloSteps": [], "nextBefore": null}))
}

/// A run never existed on this host: 404 (after validating the id).
pub(super) async fn run(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow run")?;
    match body.get("runId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => {}
        _ => return Err(invalid_request("runId must be an identifier")),
    }
    Err(RpcError::new("not_found", "workflow run not found", 404))
}

/// Honest 400: there is no webhook server to rotate a secret for.
pub(super) async fn rotate_webhook_secret(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow webhooks are unavailable on this host",
    ))
}

// ---------------------------------------------------------------------------
// Workflow-adjacent single-route capabilities
// ---------------------------------------------------------------------------

/// Step settings: the step's stored node `fields` (or null when the step
/// is unknown); `sources` is always null — this host has no attachments
/// registry for steps.
pub(super) async fn step_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow step settings")?;
    let Some(step_id) = body.get("stepId").and_then(Value::as_str) else {
        return Err(invalid_request("stepId must be an identifier"));
    };
    if !is_identifier(step_id) {
        return Err(invalid_request("stepId must be an identifier"));
    }
    let doc = settings::load(ctx, SECTION);
    if let Some(map) = workflows_map(&doc) {
        for record in map.values() {
            if let Some(nodes) = record["graph"]["nodes"].as_array() {
                for node in nodes {
                    if node.get("id").and_then(Value::as_str) == Some(step_id) {
                        return Ok(json!({
                            "settings": node.get("fields").cloned().unwrap_or(Value::Null),
                            "sources": Value::Null,
                        }));
                    }
                }
            }
        }
    }
    Ok(json!({"settings": Value::Null, "sources": Value::Null}))
}

/// Export a stored workflow as text (`{text, assets: [], problem: null}`).
/// Unknown workflow is a 404.
pub(super) async fn export(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow export")?;
    let id = workflow_id(body)?;
    let doc = settings::load(ctx, SECTION);
    let Some(record) = find_workflow(&doc, id) else {
        return Err(RpcError::new("not_found", "workflow not found", 404));
    };
    let text = serde_json::to_string(&detail_of(record)).unwrap_or_else(|_| "{}".to_string());
    Ok(json!({"text": text, "assets": [], "problem": Value::Null}))
}

/// Pause/unpause a stored workflow and answer its summary.
pub(super) async fn pause(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow pause")?;
    let id = workflow_id(body)?;
    let Some(paused) = body.get("paused").and_then(Value::as_bool) else {
        return Err(invalid_request("workflow paused must be a boolean"));
    };
    let saved = settings::mutate(ctx, SECTION, |doc| {
        let Some(record) = doc.get_mut("workflows").and_then(|w| w.get_mut(id)) else {
            return Err(RpcError::new("not_found", "workflow not found", 404));
        };
        record["paused"] = json!(paused);
        record["updatedAt"] = json!(now_iso());
        Ok(())
    })
    .await?;
    let record = saved["workflows"][id].clone();
    emit_changed(ctx, id).await;
    Ok(summary_of(&record))
}

/// Honest 400: keeping a media picture needs media generation.
pub(super) async fn keep_picture(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow media is unavailable on this host",
    ))
}

/// Honest 400: the GitHub catalog needs a GitHub integration.
pub(super) async fn github_catalog(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
}

/// Honest 400: the GitHub options need a GitHub integration.
pub(super) async fn github_options(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
}

/// Honest 400: there is no GitHub run history on this host.
pub(super) async fn github_history(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
}

/// Honest 400: no GitHub run has ever executed on this host.
pub(super) async fn github_run_last_event(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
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

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("workflows-{}", new_uuid()),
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

    fn graph() -> Value {
        json!({
            "nodes": [
                {"id": "n1", "kind": "trigger", "at": {"x": 0, "y": 0},
                 "fields": {"prompt": "hello"}},
                {"id": "n2", "kind": "agent", "at": {"x": 100, "y": 0}, "fields": {}},
            ],
            "edges": [{"id": "e1", "from": "n1", "to": "n2", "type": "flow"}],
            "strokes": [],
        })
    }

    async fn create_workflow(ctx: &Ctx) -> String {
        let frame = rpc(
            ctx,
            "/v1/workflows/create",
            json!({"title": "Manhã", "graph": graph()}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["summary"]["title"], json!("Manhã"));
        assert_eq!(body["summary"]["steps"], json!(2));
        assert_eq!(body["revision"], json!(1));
        body["summary"]["id"]
            .as_str()
            .expect("workflow id")
            .to_string()
    }

    #[tokio::test]
    async fn workflow_crud_versions_and_conflict() {
        let dir = scratch("workflow-crud");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/workflows/list", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"workflows": []}));

        let id = create_workflow(&ctx).await;

        let frame = rpc(&ctx, "/v1/workflows/get", json!({"workflowId": id})).await;
        assert_eq!(result_body(&frame)["summary"]["title"], json!("Manhã"));

        // Rename.
        let frame = rpc(
            &ctx,
            "/v1/workflows/rename",
            json!({"workflowId": id, "title": "Tarde"}),
        )
        .await;
        assert_eq!(result_body(&frame)["title"], json!("Tarde"));

        // Save with the right base revision.
        let frame = rpc(
            &ctx,
            "/v1/workflows/save-graph",
            json!({"workflowId": id, "baseRevision": 1, "graph": graph()}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"ok": true, "revision": 2})
        );

        // Stale base is a conflict (200), not an error.
        let frame = rpc(
            &ctx,
            "/v1/workflows/save-graph",
            json!({"workflowId": id, "baseRevision": 1, "graph": graph()}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["ok"], json!(false));
        assert_eq!(body["conflict"]["revision"], json!(2));

        // Versions: create + save.
        let frame = rpc(&ctx, "/v1/workflows/versions", json!({"workflowId": id})).await;
        let versions = result_body(&frame)["versions"].as_array().unwrap();
        assert_eq!(versions.len(), 2);
        let version_id = versions[0]["id"].as_str().expect("version id").to_string();

        let frame = rpc(
            &ctx,
            "/v1/workflows/version-graph",
            json!({"workflowId": id, "versionId": version_id}),
        )
        .await;
        assert_eq!(
            result_body(&frame)["graph"]["nodes"]
                .as_array()
                .unwrap()
                .len(),
            2
        );

        // Restore the first version (revision 3).
        let frame = rpc(
            &ctx,
            "/v1/workflows/restore-version",
            json!({"workflowId": id, "versionId": version_id}),
        )
        .await;
        assert_eq!(result_body(&frame)["revision"], json!(3));

        // Unknown workflow is a 404.
        let frame = rpc(&ctx, "/v1/workflows/get", json!({"workflowId": "nope"})).await;
        assert_eq!(error_code(&frame), (&json!("not_found"), &json!(404)));

        // Delete.
        let frame = rpc(&ctx, "/v1/workflows/delete", json!({"workflowId": id})).await;
        assert_eq!(result_body(&frame).clone(), json!({}));
        let frame = rpc(&ctx, "/v1/workflows/list", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"workflows": []}));
    }

    #[tokio::test]
    async fn workflow_runs_400_and_empty_page() {
        let dir = scratch("workflow-runs");
        let ctx = ctx_for(&dir);
        let id = create_workflow(&ctx).await;

        let frame = rpc(
            &ctx,
            "/v1/workflows/runs",
            json!({"workflowId": id, "limit": 10}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"runs": [], "soloSteps": [], "nextBefore": null})
        );
        for path in [
            "/v1/workflows/start-run",
            "/v1/workflows/run-step",
            "/v1/workflows/stop-run",
            "/v1/workflows/decide",
            "/v1/workflows/rotate-webhook-secret",
        ] {
            let frame = rpc(&ctx, path, json!({})).await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{path}"
            );
        }
        let frame = rpc(&ctx, "/v1/workflows/run", json!({"runId": "r1"})).await;
        assert_eq!(error_code(&frame), (&json!("not_found"), &json!(404)));
    }

    #[tokio::test]
    async fn workflow_extras_pause_export_step_settings() {
        let dir = scratch("workflow-extras");
        let ctx = ctx_for(&dir);
        let id = create_workflow(&ctx).await;

        // Step settings: the node's fields.
        let frame = rpc(&ctx, "/v1/workflows/step-settings", json!({"stepId": "n1"})).await;
        assert_eq!(result_body(&frame)["settings"], json!({"prompt": "hello"}));
        let frame = rpc(
            &ctx,
            "/v1/workflows/step-settings",
            json!({"stepId": "nope"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"settings": null, "sources": null})
        );

        // Pause flips the flag and the summary carries it.
        let frame = rpc(
            &ctx,
            "/v1/workflows/pause",
            json!({"workflowId": id, "paused": true}),
        )
        .await;
        assert_eq!(result_body(&frame)["paused"], json!(true));

        // Export serializes the stored workflow.
        let frame = rpc(&ctx, "/v1/workflows/export", json!({"workflowId": id})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["assets"], json!([]));
        assert_eq!(body["problem"], json!(null));
        assert!(body["text"].as_str().unwrap().contains("Manhã"));

        // GitHub and media are 400s.
        for path in [
            "/v1/workflows/github/catalog",
            "/v1/workflows/media/keep-picture",
        ] {
            let frame = rpc(&ctx, path, json!({})).await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{path}"
            );
        }
    }
}
