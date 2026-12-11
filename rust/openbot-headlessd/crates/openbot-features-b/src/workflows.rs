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
//! * `export` encodes a stored workflow as the portable file
//!   (`openbot.workflow` v1: `{text, assets: [], problem: null}` on
//!   success) — node id fields are rewritten to `agent-N`/`channel-N`
//!   keys with a `references` map, trigger nodes with a schedule get
//!   the host timezone, and the export is refused (`{text: null,
//!   assets: [], problem}`) when the graph holds a secret, references
//!   a missing asset, or is too large. There is no attachments
//!   registry on this host, so any `fileId` reference reports
//!   `asset-missing`. Announced.
//! * `pause` flips the stored `paused` flag and returns the summary.
//!   Announced.
//! * `keep-picture` (media) is a 400 (no media generation) and the GitHub
//!   routes (`catalog` / `options` / `history` / `run-last-event`) are
//!   400s (no GitHub integration, no runs). Not announced.
//! * Media catalogs and credits (`workflows-media-catalog-v1`,
//!   `workflows-media-catalog-v2`, `workflows-credit-media-v1`,
//!   `workflows-credit-media-unavailable-v1`, `workflows-higgsfield-v1`,
//!   `workflows-sunra-v1`, `workflows-media-service-account-v1`): this
//!   host has no media provider signed in (no sunra/higgsfield service
//!   sign-in), no OpenBot credit-media service and no payment provider.
//!   The Bun host without a sign-in answers the same empty shapes, so
//!   these routes serve them: catalogs are `{models: []}`, prices are
//!   `{credits: null}` (the model is unknown without a catalog), the
//!   providers are `false`, the balances are `null` and the service
//!   accounts are `[]`. None of the seven capabilities is announced:
//!   the app would offer media generation the user cannot pay for or
//!   run here.
//!
//! Mutations emit `workflows-changed` (best-effort, like
//! `host-turn-limits-changed`). All string limits are UTF-16 units (JS
//! `.length`), never chars.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `utf16_len_ok`).

use std::collections::{HashMap, HashSet};
use std::fmt::Write as _;
use std::path::Path;

use crate::opencode_config::{self, OpencodeConfig};
use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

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
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn get(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow get")?;
    let id = workflow_id(body)?;
    let doc = settings::load(ctx, SECTION);
    match find_workflow(&doc, id) {
        Some(record) => Ok(detail_of(record)),
        None => Err(RpcError::new("not_found", "workflow not found", 404)),
    }
}

/// Create a workflow in the store and answer its detail.
pub async fn create(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn rename(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn delete(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn save_graph(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn versions(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn version_graph(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn restore_version(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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

/// One required identifier field of a run request (`requestId`,
/// `nodeId`, `stepId`, `runId` in the codec).
fn run_identifier<'a>(body: &'a Value, key: &str) -> Result<&'a str, RpcError> {
    match body.get(key).and_then(Value::as_str) {
        Some(id) if is_identifier(id) => Ok(id),
        _ => Err(invalid_request(&format!("{key} must be an identifier"))),
    }
}

/// The stored workflow a run request names, or the honest 404. A run
/// request for a workflow that does not exist is never answered as
/// if a run had been considered.
fn run_workflow<'a>(doc: &'a Value, body: &Value) -> Result<&'a Value, RpcError> {
    let id = workflow_id(body)?;
    find_workflow(doc, id).ok_or_else(|| RpcError::new("not_found", "workflow not found", 404))
}

/// The node a run request names inside its workflow, or a 404.
fn run_node<'a>(record: &'a Value, node_id: &str) -> Result<&'a Value, RpcError> {
    record["graph"]["nodes"]
        .as_array()
        .and_then(|nodes| {
            nodes
                .iter()
                .find(|node| node.get("id").and_then(Value::as_str) == Some(node_id))
        })
        .ok_or_else(|| RpcError::new("not_found", "workflow step not found", 404))
}

/// The step kinds a workflow's graph would need executed, sorted and
/// deduplicated, for the honest refusal below.
fn graph_step_kinds(record: &Value) -> Vec<String> {
    let mut kinds: Vec<String> = record["graph"]["nodes"]
        .as_array()
        .map(|nodes| {
            nodes
                .iter()
                .filter_map(|node| node.get("kind").and_then(Value::as_str))
                .map(str::to_string)
                .collect()
        })
        .unwrap_or_default();
    kinds.sort();
    kinds.dedup();
    kinds
}

/// Honest 400 for a run this host cannot execute. There is no
/// workflow engine here — no step kind is executed, no run or step
/// record is created, and `workflows-v1` is not announced (see the
/// module docs) — so the request is validated (workflow and node
/// must exist) and then refused naming the step kinds it would have
/// needed, instead of a fabricated run that never happens.
fn unsupported_run(record: &Value) -> RpcError {
    let kinds = graph_step_kinds(record);
    let kinds = if kinds.is_empty() {
        "no steps".to_string()
    } else {
        kinds.join(", ")
    };
    invalid_request(&format!(
        "workflow runs are unavailable on this host: there is no workflow          engine to execute its steps ({kinds}), and no run was started"
    ))
}

/// Honest 400: starting a run needs a workflow engine.
pub async fn start_run(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow start run")?;
    run_identifier(body, "requestId")?;
    let doc = settings::load(ctx, SECTION);
    let record = run_workflow(&doc, body)?;
    if let Some(from) = body.get("fromNodeId") {
        let from = match from.as_str() {
            Some(id) if is_identifier(id) => id,
            _ => return Err(invalid_request("fromNodeId must be an identifier")),
        };
        run_node(record, from)?;
    }
    Err(unsupported_run(record))
}

/// Honest 400: running a step needs a workflow engine.
pub async fn run_step(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow run step")?;
    run_identifier(body, "requestId")?;
    let node_id = run_identifier(body, "nodeId")?;
    let doc = settings::load(ctx, SECTION);
    let record = run_workflow(&doc, body)?;
    run_node(record, node_id)?;
    Err(unsupported_run(record))
}

/// Honest 400: no step is running on this host.
pub async fn stop_step(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow stop step")?;
    run_identifier(body, "stepId")?;
    Err(invalid_request(
        "workflow runs are unavailable on this host: no step is running",
    ))
}

/// Honest 400: no run is running on this host.
pub async fn stop_run(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow stop run")?;
    run_identifier(body, "runId")?;
    Err(invalid_request(
        "workflow runs are unavailable on this host: no run is running",
    ))
}

/// Honest 400: no step is waiting on this host.
pub async fn retry_step(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow retry step")?;
    run_identifier(body, "stepId")?;
    run_identifier(body, "requestId")?;
    Err(invalid_request(
        "workflow runs are unavailable on this host: no step is waiting to retry",
    ))
}

/// Honest 400: no step is waiting for a decision on this host.
pub async fn decide(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow decide")?;
    run_identifier(body, "stepId")?;
    if !matches!(body.get("approved"), Some(Value::Bool(_))) {
        return Err(invalid_request("approved must be a boolean"));
    }
    Err(invalid_request(
        "workflow runs are unavailable on this host: no step is waiting for a decision",
    ))
}

/// Codec-shaped answer: the run page, empty — no run has ever executed
/// here. The workflow must exist; `limit` is 1..50.
pub async fn runs(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn run(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow run")?;
    match body.get("runId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => {}
        _ => return Err(invalid_request("runId must be an identifier")),
    }
    Err(RpcError::new("not_found", "workflow run not found", 404))
}

/// Honest 400: there is no webhook server to rotate a secret for.
/// The workflow and node are still validated first, so a request
/// naming neither is a 404, not a fabricated secret.
pub async fn rotate_webhook_secret(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow rotate webhook secret")?;
    let node_id = run_identifier(body, "nodeId")?;
    let doc = settings::load(ctx, SECTION);
    let record = run_workflow(&doc, body)?;
    run_node(record, node_id)?;
    Err(invalid_request(
        "workflow webhooks are unavailable on this host: there is no webhook server",
    ))
}

// ---------------------------------------------------------------------------
// Workflow-adjacent single-route capabilities
// ---------------------------------------------------------------------------

/// Step settings: the step's stored node `fields` (or null when the step
/// is unknown); `sources` is always null — this host has no attachments
/// registry for steps.
pub async fn step_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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

// ---------------------------------------------------------------------------
// Workflow portable export (`workflows-portable-v1`)
//
// The export is the portable file (`openbot.workflow` v1) the app decodes
// with `decodeRemoteWorkflowFileExport`, not the stored detail: node id
// fields are rewritten to portable `agent-N`/`channel-N` keys with a
// `references` map, trigger nodes with a schedule get the host timezone,
// and the export is refused — `{text: null, assets: [], problem}` —
// when the graph holds a secret, references a missing asset, or is too
// large. The shapes mirror the Bun host
// (`packages/contracts/src/ipc-workflow-file.ts`): `problem` is
// `{kind: "secret", fields: [{node, step, field}]}` (a secret title
// reports as `{node: "", step: "", field: "title"}`),
// `{kind: "asset-missing" | "asset-too-large", node, step}` or
// `{kind: "too-large"}`. The first problem found wins, in Bun's order:
// asset, size, secret.
//
// Secret detection mirrors the format rules of the Bun host's
// `redactSecrets` (`packages/logging/src/index.ts`) — known key
// prefixes, JWT/PEM/Bearer, webhook URLs, URL passwords, credential
// assignments and JSON secret keys — because that is what the Bun
// exporter calls as `hasSecret`. Saved secrets are matched by value
// too: the Bun host registers them in memory
// (`registerSecretValues`, e.g. saved provider keys), while this host
// collects them at export time from the stores that persist them (see
// `saved_secret_forms`), so a saved secret with no recognisable
// format still refuses the export, across restarts and external
// writes alike. Two fail-closed hardenings on top of the Bun shape:
// the built file is swept before it leaves — string by string, and
// structurally (a secret-named key, a secret-named `{name, value}`
// pair, or a secret-named header, each holding a non-empty string:
// a secret with no recognisable format, `{"apiKey": "hunter2"}` in
// an object field, matches no text rule) — because the graph is
// cloned whole and `references` are host data, so the
// title/node-field scan alone would miss secrets elsewhere; and a
// secret store that is present but unreadable refuses the export
// instead of degrading the scan. The one Bun behaviour this host
// cannot mirror: there is no attachments registry, so any `fileId`
// reference reports `asset-missing` — the same answer the Bun host
// gives for an
// attachment it cannot find.
// ---------------------------------------------------------------------------

const WORKFLOW_FILE_FORMAT: &str = "openbot.workflow";
const WORKFLOW_FILE_VERSION: u64 = 1;
const WORKFLOW_TRIGGER_FIELDS_FORMAT: u64 = 3;
const WORKFLOW_ASSET_CLIPS_FORMAT: u64 = 4;
const WORKFLOW_GRAPH_BYTES: usize = 1024 * 1024;
const SECRET_FIELD_LIMIT: usize = MAX_NODES * 32;

// ---------------------------------------------------------------------------
// Workflow graph format (`workflowGraphFormat` in
// `packages/contracts/src/ipc-workflow-format.ts`): 1, plus 2 when an
// output node uses `{{name}}` templates, 3 when a node reads a trigger
// built-in field no step declares, and 4 for clip assets.
// ---------------------------------------------------------------------------

/// The `{{name}}` template names in a text
/// (`workflowTemplateNames` in `packages/contracts/src/ipc-workflow-answers.ts`).
fn template_names(text: &str) -> Vec<String> {
    let chars: Vec<char> = text.chars().collect();
    let mut out: Vec<String> = Vec::new();
    let mut i = 0;
    while i + 1 < chars.len() {
        if chars[i] == '{' && chars[i + 1] == '{' {
            let mut j = i + 2;
            while j < chars.len() && chars[j].is_whitespace() {
                j += 1;
            }
            let start = j;
            if j < chars.len() && (chars[j].is_ascii_alphabetic() || chars[j] == '_') {
                j += 1;
                while j < chars.len() && (chars[j].is_ascii_alphanumeric() || chars[j] == '_') {
                    j += 1;
                }
                let name: String = chars[start..j].iter().collect();
                if name.len() <= 40 {
                    let mut k = j;
                    while k < chars.len() && chars[k].is_whitespace() {
                        k += 1;
                    }
                    if k + 1 < chars.len() && chars[k] == '}' && chars[k + 1] == '}' {
                        if !out.contains(&name) {
                            out.push(name);
                        }
                        i = k + 2;
                        continue;
                    }
                }
            }
            i += 1;
        } else {
            i += 1;
        }
    }
    out
}

/// An answer field name: `^(?!__)[A-Za-z_][A-Za-z0-9_]{0,39}$`
/// (`FIELD_NAME` in `packages/contracts/src/ipc-workflow-answers.ts`).
fn valid_answer_name(name: &str) -> bool {
    if name.is_empty() || name.len() > 40 || name.starts_with("__") {
        return false;
    }
    let mut chars = name.chars();
    match chars.next() {
        Some(c) if c.is_ascii_alphabetic() || c == '_' => {}
        _ => return false,
    }
    chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
}

/// Whether an answer-spec type text is known (`answerType` in
/// `packages/contracts/src/ipc-workflow-answers.ts`): a known word, or
/// a choice with at least two labels.
fn answer_spec_type_valid(type_text: &str) -> bool {
    let word = type_text
        .to_lowercase()
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    let type_word = if word.is_empty() {
        "text"
    } else {
        word.as_str()
    };
    if matches!(
        type_word,
        "text"
            | "string"
            | "number"
            | "integer"
            | "int"
            | "float"
            | "yes/no"
            | "yesno"
            | "boolean"
            | "bool"
            | "list"
            | "list of text"
            | "text[]"
            | "string[]"
            | "array"
    ) {
        return true;
    }
    let trimmed = type_text.trim();
    let listed = if word.starts_with("one of ") {
        &trimmed["one of ".len()..]
    } else {
        trimmed
    };
    let separator = if listed.contains('|') {
        '|'
    } else if word.starts_with("one of ") {
        ','
    } else {
        return false;
    };
    let mut labels: Vec<String> = Vec::new();
    for label in listed.split(separator) {
        let mut label = label.trim().to_string();
        if label.starts_with('"') || label.starts_with('\'') {
            label.remove(0);
        }
        if label.ends_with('"') || label.ends_with('\'') {
            label.pop();
        }
        if !label.is_empty() && !labels.contains(&label) {
            labels.push(label);
        }
    }
    labels.len() >= 2
}

/// The field names an answer spec declares
/// (`parseWorkflowAnswerSpec` in `packages/contracts/src/ipc-workflow-answers.ts`).
fn answer_spec_field_names(spec: &str) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    for line in spec.split(|c| c == '\n' || c == ';') {
        let line = line.trim();
        if line.is_empty() {
            continue;
        }
        let colon = line.find(':');
        let raw_name = colon.map(|c| &line[..c]).unwrap_or(line).trim();
        let name = raw_name.strip_suffix('?').unwrap_or(raw_name).trim();
        if !valid_answer_name(name) {
            continue;
        }
        if out.iter().any(|n| n == name) {
            continue;
        }
        if let Some(c) = colon {
            if !answer_spec_type_valid(line[c + 1..].trim()) {
                continue;
            }
        }
        out.push(name.to_string());
        if out.len() >= 20 {
            break;
        }
    }
    out
}

/// The leading identifier of a check test, if the text starts with one.
fn leading_identifier(text: &str) -> Option<String> {
    let mut chars = text.chars();
    let first = chars.next()?;
    if !(first.is_ascii_alphabetic() || first == '_') {
        return None;
    }
    let mut name = String::from(first);
    for c in chars {
        if c.is_ascii_alphanumeric() || c == '_' {
            name.push(c);
            if name.len() > 40 {
                return None;
            }
        } else {
            break;
        }
    }
    Some(name)
}

/// The field name one check test uses, if it parses
/// (`parseTest` in `packages/contracts/src/ipc-workflow-answers.ts`).
fn check_test_name(text: &str) -> Option<String> {
    let t = text.trim();
    if t.is_empty() {
        return None;
    }
    let parts: Vec<&str> = t.split_whitespace().collect();
    if parts.len() == 1 && valid_answer_name(parts[0]) {
        return Some(parts[0].to_string());
    }
    if parts.len() == 2 && parts[0].eq_ignore_ascii_case("not") && valid_answer_name(parts[1]) {
        return Some(parts[1].to_string());
    }
    let name = leading_identifier(t)?;
    let rest = t[name.len()..].trim_start();
    if rest.is_empty() {
        return None;
    }
    for op in ["!=", ">=", "<=", "==", "=", ">", "<"] {
        if let Some(after_op) = rest.strip_prefix(op) {
            let value = after_op.trim_start();
            return match value.chars().next() {
                Some(c) if !matches!(c, '=' | '<' | '>' | '!') => Some(name),
                _ => None,
            };
        }
    }
    let lower_rest = rest.to_ascii_lowercase();
    for word in ["contains", "is not", "is"] {
        if lower_rest.starts_with(word) {
            let after = &rest[word.len()..];
            let value = after.trim_start();
            return if !after.is_empty()
                && after
                    .chars()
                    .next()
                    .map(|c| c.is_whitespace())
                    .unwrap_or(false)
                && !value.is_empty()
            {
                Some(name)
            } else {
                None
            };
        }
    }
    None
}

/// Whether the char before a quote opens it (`opensQuote` in
/// `packages/contracts/src/ipc-workflow-answers.ts`).
fn opens_quote(previous: Option<char>) -> bool {
    match previous {
        None => true,
        Some(c) => c.is_whitespace() || matches!(c, '=' | '<' | '>' | '!'),
    }
}

/// Split a check on a top-level `and`/`or`, respecting quotes; `None`
/// when a part is empty (`splitWords` in
/// `packages/contracts/src/ipc-workflow-answers.ts`).
fn split_check_words(text: &str, word: &str) -> Option<Vec<String>> {
    let chars: Vec<char> = text.chars().collect();
    let mut parts: Vec<String> = Vec::new();
    let mut quote: Option<char> = None;
    let mut start = 0;
    let mut index = 0;
    while index < chars.len() {
        let c = chars[index];
        if let Some(q) = quote {
            if c == q {
                quote = None;
            }
            index += 1;
            continue;
        }
        if (c == '"' || c == '\'')
            && opens_quote(if index == 0 {
                None
            } else {
                Some(chars[index - 1])
            })
        {
            quote = Some(c);
            index += 1;
            continue;
        }
        if c.is_whitespace() {
            let mut j = index;
            while j < chars.len() && chars[j].is_whitespace() {
                j += 1;
            }
            let word_len = word.chars().count();
            let slice: String = chars[j..(j + word_len).min(chars.len())].iter().collect();
            if slice.eq_ignore_ascii_case(word) {
                let after = j + word_len;
                if after < chars.len() && chars[after].is_whitespace() {
                    let mut k = after;
                    while k < chars.len() && chars[k].is_whitespace() {
                        k += 1;
                    }
                    let part: String = chars[start..index].iter().collect();
                    parts.push(part.trim().to_string());
                    index = k;
                    start = k;
                    continue;
                }
            }
        }
        index += 1;
    }
    let tail: String = chars[start..].iter().collect();
    parts.push(tail.trim().to_string());
    if parts.iter().any(|part| part.is_empty()) {
        return None;
    }
    Some(parts)
}

/// The field names a condition's check uses, if the whole check parses
/// (`parseWorkflowCheck` in `packages/contracts/src/ipc-workflow-answers.ts`).
fn parse_check_names(check: &str) -> Vec<String> {
    let mut names: Vec<String> = Vec::new();
    let Some(or_groups) = split_check_words(check.trim(), "or") else {
        return names;
    };
    for group in or_groups {
        let Some(tests) = split_check_words(&group, "and") else {
            return Vec::new();
        };
        for test in tests {
            let Some(name) = check_test_name(&test) else {
                return Vec::new();
            };
            if !names.contains(&name) {
                names.push(name);
            }
        }
    }
    names
}

/// The answer field names a node uses in its templates and check
/// (`workflowNodeAnswerNames` in `packages/contracts/src/ipc-workflow-answers.ts`).
fn workflow_node_answer_names(node: &Value) -> Vec<String> {
    let kind = node.get("kind").and_then(Value::as_str).unwrap_or("");
    let mut names: Vec<String> = Vec::new();
    let Some(fields) = node.get("fields").and_then(Value::as_object) else {
        return names;
    };
    for field in workflow_template_fields(kind) {
        if let Some(Value::String(text)) = fields.get(*field) {
            for name in template_names(text) {
                if !names.contains(&name) {
                    names.push(name);
                }
            }
        }
    }
    if kind == "condition" {
        if let Some(Value::String(check)) = fields.get("check") {
            for name in parse_check_names(check) {
                if !names.contains(&name) {
                    names.push(name);
                }
            }
        }
    }
    names
}

/// The answer field names a node declares (`workflowAnswerFieldsOf` in
/// `packages/contracts/src/ipc-workflow-answers.ts`).
fn workflow_answer_field_names(node: &Value) -> Vec<String> {
    let kind = node.get("kind").and_then(Value::as_str).unwrap_or("");
    let can_give = kind == "agent"
        || kind == "llm"
        || (kind == "trigger"
            && node
                .get("fields")
                .and_then(|fields| fields.get("trigger"))
                .and_then(Value::as_str)
                == Some("webhook"));
    if !can_give {
        return Vec::new();
    }
    let answer = node
        .get("fields")
        .and_then(|fields| fields.get("answer"))
        .and_then(Value::as_str)
        .unwrap_or("");
    if answer.trim().is_empty() {
        return Vec::new();
    }
    answer_spec_field_names(answer)
}

/// One answer source of a node: the field names it declares, or the
/// trigger built-ins it provides (`WorkflowAnswerSource` in
/// `packages/contracts/src/ipc-workflow-answers.ts`).
struct AnswerSourceNames {
    declared: Vec<String>,
    built_in: Vec<String>,
}

/// The answer sources feeding into a node, walking `text` edges
/// backwards (`workflowAnswerSources` in
/// `packages/contracts/src/ipc-workflow-answers.ts`). Pass-through
/// nodes (condition, approval) are walked through.
fn workflow_answer_sources(graph: &Value, node_id: &str) -> Vec<AnswerSourceNames> {
    let nodes: HashMap<String, &Value> = graph
        .get("nodes")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(|node| {
                    node.get("id")
                        .and_then(Value::as_str)
                        .map(|id| (id.to_string(), node))
                })
                .collect()
        })
        .unwrap_or_default();
    let edges: Vec<(String, String, String)> = graph
        .get("edges")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .map(|edge| {
                    (
                        edge.get("from")
                            .and_then(Value::as_str)
                            .unwrap_or("")
                            .to_string(),
                        edge.get("to")
                            .and_then(Value::as_str)
                            .unwrap_or("")
                            .to_string(),
                        edge.get("type")
                            .and_then(Value::as_str)
                            .unwrap_or("")
                            .to_string(),
                    )
                })
                .collect()
        })
        .unwrap_or_default();
    let mut sources = Vec::new();
    let mut seen: HashSet<String> = HashSet::new();
    seen.insert(node_id.to_string());
    visit_answer_sources(&nodes, &edges, &mut seen, &mut sources, node_id);
    sources
}

fn visit_answer_sources<'a>(
    nodes: &HashMap<String, &'a Value>,
    edges: &[(String, String, String)],
    seen: &mut HashSet<String>,
    sources: &mut Vec<AnswerSourceNames>,
    id: &str,
) {
    for (from, to, edge_type) in edges {
        if to != id || edge_type != "text" || seen.contains(from) {
            continue;
        }
        seen.insert(from.clone());
        let Some(node) = nodes.get(from) else {
            continue;
        };
        let declared = workflow_answer_field_names(node);
        if !declared.is_empty() {
            sources.push(AnswerSourceNames {
                declared,
                built_in: Vec::new(),
            });
            continue;
        }
        let kind = node.get("kind").and_then(Value::as_str).unwrap_or("");
        let trigger = node
            .get("fields")
            .and_then(|fields| fields.get("trigger"))
            .and_then(Value::as_str)
            .unwrap_or("");
        let built_in: Vec<String> = if kind == "trigger" {
            workflow_trigger_field_names(trigger)
                .iter()
                .map(|name| name.to_string())
                .collect()
        } else {
            Vec::new()
        };
        if !built_in.is_empty() {
            sources.push(AnswerSourceNames {
                declared: Vec::new(),
                built_in,
            });
        } else if kind == "condition" || kind == "approval" {
            visit_answer_sources(nodes, edges, seen, sources, from);
        }
    }
}

/// Whether a node reads a trigger built-in field no step declares
/// (`readsTriggerFields` in `packages/contracts/src/ipc-workflow-format.ts`).
fn reads_trigger_fields(graph: &Value, node: &Value) -> bool {
    let kind = node.get("kind").and_then(Value::as_str).unwrap_or("");
    if kind == "trigger" {
        return false;
    }
    let used = workflow_node_answer_names(node);
    if used.is_empty() {
        return false;
    }
    let Some(node_id) = node.get("id").and_then(Value::as_str) else {
        return false;
    };
    let sources = workflow_answer_sources(graph, node_id);
    let declared: HashSet<&str> = sources
        .iter()
        .flat_map(|source| source.declared.iter().map(String::as_str))
        .collect();
    let built_in: HashSet<&str> = sources
        .iter()
        .flat_map(|source| source.built_in.iter().map(String::as_str))
        .collect();
    used.iter()
        .any(|name| built_in.contains(name.as_str()) && !declared.contains(name.as_str()))
}

/// Whether an output node uses `{{name}}` templates
/// (`outputUsesNames` in `packages/contracts/src/ipc-workflow-format.ts`).
fn output_uses_names(node: &Value) -> bool {
    if node.get("kind").and_then(Value::as_str) != Some("output") {
        return false;
    }
    let Some(fields) = node.get("fields").and_then(Value::as_object) else {
        return false;
    };
    if let Some(Value::String(message)) = fields.get("message") {
        if !message.trim().is_empty() {
            return true;
        }
    }
    ["title", "labels", "person"].iter().any(|field| {
        fields
            .get(*field)
            .and_then(Value::as_str)
            .map(|text| !template_names(text).is_empty())
            .unwrap_or(false)
    })
}

/// Whether a node is a clip asset (`isClipAsset` in
/// `packages/contracts/src/ipc-workflow-format.ts`).
fn is_clip_asset(node: &Value) -> bool {
    node.get("kind").and_then(Value::as_str) == Some("asset")
        && matches!(
            node.get("fields")
                .and_then(|fields| fields.get("media"))
                .and_then(Value::as_str),
            Some("video") | Some("audio")
        )
}

/// The graph format (`workflowGraphFormat` in
/// `packages/contracts/src/ipc-workflow-format.ts`).
fn workflow_graph_format(graph: &Value) -> u64 {
    let nodes = graph
        .get("nodes")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    let mut format = 1;
    if nodes.iter().any(output_uses_names) {
        format = format.max(2);
    }
    if nodes.iter().any(|node| reads_trigger_fields(graph, node)) {
        format = format.max(WORKFLOW_TRIGGER_FIELDS_FORMAT);
    }
    if nodes.iter().any(is_clip_asset) {
        format = format.max(WORKFLOW_ASSET_CLIPS_FORMAT);
    }
    format
}

// ---------------------------------------------------------------------------
// Secret detection (`hasSecret` in the Bun host: `redactSecrets(text) !==
// text`, `packages/logging/src/index.ts`). The format rules are ported
// — known key prefixes, JWT/PEM/Bearer, webhook URLs, URL passwords,
// credential assignments and JSON secret keys — and saved secrets are
// matched by value: at export time the host collects the secrets it
// persists (provider keys and headers and secret-named MCP pairs in
// `opencode.json`, sensitive `provider-environment` variables, browser
// proxy passwords) and any field holding one — raw, JSON-escaped or
// URI-encoded — counts. That read-at-export collection stands in for
// the Bun host's in-memory `registerSecretValues` registry, which
// this host does not keep; see `saved_secret_forms` for the residue
// and the deliberate divergences. A field value is scanned as text
// and, when it holds JSON, as a JSON value: any key matching a secret
// label, any `{"name"|"key": <secret>, "value": ...}` pair, and any
// string under a `headers` key counts. Unscannable JSON-looking
// payloads count too: the Bun redactor redacts them whole rather than
// risk leaking through them.
// ---------------------------------------------------------------------------

/// A byte of the `(?<![A-Za-z0-9_-])` lookbehind set: a word char other
/// than `.`.
fn is_prefix_boundary_char(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_' || b == b'-'
}

/// A byte of a secret token body: `[A-Za-z0-9._-]`.
fn is_token_char(b: u8) -> bool {
    b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-')
}

/// Whether the text at `pos` is not preceded by a prefix-boundary char.
fn has_boundary_before(text: &[u8], pos: usize) -> bool {
    pos == 0 || !is_prefix_boundary_char(text[pos - 1])
}

/// All start positions of `needle` in `haystack`.
fn find_all(haystack: &[u8], needle: &[u8]) -> Vec<usize> {
    let mut out = Vec::new();
    if needle.is_empty() || haystack.len() < needle.len() {
        return out;
    }
    let mut i = 0;
    while i + needle.len() <= haystack.len() {
        if &haystack[i..i + needle.len()] == needle {
            out.push(i);
            i += needle.len();
        } else {
            i += 1;
        }
    }
    out
}

/// Whether at least `min` bytes from `start` all satisfy `allowed`.
fn tail_at_least(text: &[u8], start: usize, min: usize, allowed: fn(u8) -> bool) -> bool {
    let mut count = 0;
    let mut i = start;
    while i < text.len() && allowed(text[i]) {
        count += 1;
        i += 1;
        if count >= min {
            return true;
        }
    }
    false
}

/// Known secret prefixes (`KNOWN_SECRET_PREFIXES` in
/// `packages/logging/src/index.ts`): provider keys, webhook secrets,
/// Google/AWS tokens and Telegram bot tokens.
fn contains_known_secret_prefix(text: &str) -> bool {
    let bytes = text.as_bytes();
    const PLAIN: &[(&str, usize)] = &[
        ("sk-ant", 8),
        ("sk-", 8),
        ("sk_", 8),
        ("xai-", 8),
        ("ghp_", 8),
        ("gho_", 8),
        ("ghu_", 8),
        ("ghr_", 8),
        ("ghs_", 8),
        ("github_pat_", 8),
        ("AKIA", 8),
        ("xoxa-", 8),
        ("xoxb-", 8),
        ("xoxe-", 8),
        ("xoxo-", 8),
        ("xoxp-", 8),
        ("xoxr-", 8),
        ("xoxs-", 8),
        ("xapp-", 8),
        ("glpat-", 8),
        ("rk_live_", 8),
        ("rk_test_", 8),
        ("ya29.", 20),
        ("1//0", 20),
        ("GOCSPX-", 20),
    ];
    for (prefix, min) in PLAIN {
        for pos in find_all(bytes, prefix.as_bytes()) {
            if has_boundary_before(bytes, pos)
                && tail_at_least(bytes, pos + prefix.len(), *min, is_token_char)
            {
                return true;
            }
        }
    }
    for pos in find_all(bytes, b"whsec_") {
        if has_boundary_before(bytes, pos)
            && tail_at_least(bytes, pos + 6, 8, |b| {
                b.is_ascii_alphanumeric() || matches!(b, b'+' | b'/' | b'=' | b'.' | b'_' | b'-')
            })
        {
            return true;
        }
    }
    for pos in find_all(bytes, b"AIza") {
        if has_boundary_before(bytes, pos)
            && tail_at_least(bytes, pos + 4, 30, is_prefix_boundary_char)
        {
            return true;
        }
    }
    for prefix in ["npm_", "hf_", "gsk_"] {
        for pos in find_all(bytes, prefix.as_bytes()) {
            if has_boundary_before(bytes, pos)
                && tail_at_least(bytes, pos + prefix.len(), 30, |b| b.is_ascii_alphanumeric())
            {
                return true;
            }
        }
    }
    for pos in find_all(bytes, b"ASIA") {
        if !has_boundary_before(bytes, pos) {
            continue;
        }
        let start = pos + 4;
        let mut count = 0;
        while start + count < bytes.len()
            && count < 16
            && (bytes[start + count].is_ascii_uppercase() || bytes[start + count].is_ascii_digit())
        {
            count += 1;
        }
        if count == 16
            && !bytes
                .get(start + 16)
                .map(|b| b.is_ascii_alphanumeric())
                .unwrap_or(false)
        {
            return true;
        }
    }
    for pos in find_all(bytes, b"oba1.") {
        if !has_boundary_before(bytes, pos) {
            continue;
        }
        let mut i = pos + 5;
        let mut count = 0;
        while i < bytes.len() && is_prefix_boundary_char(bytes[i]) {
            count += 1;
            i += 1;
        }
        if count >= 8
            && i < bytes.len()
            && bytes[i] == b'.'
            && tail_at_least(bytes, i + 1, 8, is_prefix_boundary_char)
        {
            return true;
        }
    }
    for (i, b) in bytes.iter().enumerate() {
        if *b != b':' {
            continue;
        }
        let mut s = i;
        while s > 0 && bytes[s - 1].is_ascii_digit() {
            s -= 1;
        }
        if !(6..=12).contains(&(i - s)) {
            continue;
        }
        if s >= 3 && &bytes[s - 3..s] == b"bot" {
            if !has_boundary_before(bytes, s - 3) {
                continue;
            }
        } else if !has_boundary_before(bytes, s) {
            continue;
        }
        let mut count = 0;
        let mut j = i + 1;
        while j < bytes.len() && is_prefix_boundary_char(bytes[j]) {
            count += 1;
            j += 1;
        }
        if count == 35 {
            return true;
        }
    }
    false
}

/// A JSON Web Token (`JSON_WEB_TOKEN` in `packages/logging/src/index.ts`).
fn contains_jwt(text: &str) -> bool {
    let bytes = text.as_bytes();
    for pos in find_all(bytes, b"eyJ") {
        if !has_boundary_before(bytes, pos) {
            continue;
        }
        let mut i = pos + 3;
        let mut count = 0;
        while i < bytes.len() && is_prefix_boundary_char(bytes[i]) {
            count += 1;
            i += 1;
        }
        if count < 8 || i >= bytes.len() || bytes[i] != b'.' {
            continue;
        }
        i += 1;
        if bytes[i..].starts_with(b"eyJ") {
            let mut j = i + 3;
            let mut count = 0;
            while j < bytes.len() && is_prefix_boundary_char(bytes[j]) {
                count += 1;
                j += 1;
            }
            if count >= 8 && j < bytes.len() && bytes[j] == b'.' {
                return true;
            }
        }
    }
    false
}

/// Whether `bytes[pos..]` is `[A-Z0-9 ]{0,40}` followed by `what`;
/// returns the position after `what`.
fn pem_label_end(bytes: &[u8], pos: usize, what: &[u8]) -> Option<usize> {
    let mut len = 0;
    while len <= 40 && pos + len <= bytes.len() {
        if bytes[pos + len..].starts_with(what)
            && bytes[pos..pos + len]
                .iter()
                .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit() || *b == b' ')
        {
            return Some(pos + len + what.len());
        }
        len += 1;
    }
    None
}

/// A PEM private key block, terminated or not (`PEM_PRIVATE_KEY` in
/// `packages/logging/src/index.ts`).
fn contains_pem_private_key(text: &str) -> bool {
    let bytes = text.as_bytes();
    for pos in find_all(bytes, b"-----BEGIN ") {
        let Some(after) = pem_label_end(bytes, pos + 11, b"PRIVATE KEY-----") else {
            continue;
        };
        let window_end = (after + 16384).min(bytes.len());
        let window = &bytes[after..window_end];
        for end_pos in find_all(window, b"-----END ") {
            if pem_label_end(window, end_pos + 9, b"PRIVATE KEY-----").is_some() {
                return true;
            }
        }
        let mut k = after;
        loop {
            if k < bytes.len() && (bytes[k] as char).is_ascii_whitespace() {
                k += 1;
                continue;
            }
            if k + 1 < bytes.len()
                && bytes[k] == b'\\'
                && (bytes[k + 1] == b'r' || bytes[k + 1] == b'n')
            {
                k += 2;
                continue;
            }
            break;
        }
        if tail_at_least(bytes, k, 16, |b| {
            b.is_ascii_alphanumeric() || matches!(b, b'+' | b'/' | b'=')
        }) {
            return true;
        }
    }
    false
}

/// A `Bearer <token>` (`BEARER_SECRET` in `packages/logging/src/index.ts`).
/// `lower` is the text lowercased; the match is case-insensitive.
fn contains_bearer_token(lower: &[u8]) -> bool {
    for pos in find_all(lower, b"bearer") {
        let mut i = pos + 6;
        let mut ws = 0;
        while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
            ws += 1;
            i += 1;
        }
        if ws == 0 {
            continue;
        }
        if tail_at_least(lower, i, 8, |b| {
            b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'~' | b'+' | b'/' | b'=' | b'-')
        }) {
            return true;
        }
    }
    false
}

/// An `Authorization: <scheme> <token>` header
/// (`AUTH_HEADER_SECRET` in `packages/logging/src/index.ts`).
fn contains_auth_header(lower: &[u8]) -> bool {
    for pos in find_all(lower, b"authorization") {
        let mut i = pos + 13;
        if i < lower.len() && (lower[i] == b'"' || lower[i] == b'\'') {
            i += 1;
        }
        while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
            i += 1;
        }
        let mut seps = 0;
        while i < lower.len() && (lower[i] == b'=' || lower[i] == b':') {
            seps += 1;
            i += 1;
        }
        if seps == 0 {
            continue;
        }
        while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
            i += 1;
        }
        if i >= lower.len() || !lower[i].is_ascii_alphabetic() {
            continue;
        }
        let mut j = i + 1;
        let mut count = 0;
        while j < lower.len()
            && count < 31
            && (lower[j].is_ascii_alphanumeric() || lower[j] == b'_' || lower[j] == b'-')
        {
            count += 1;
            j += 1;
        }
        let mut ws = 0;
        while j < lower.len() && (lower[j] as char).is_ascii_whitespace() {
            ws += 1;
            j += 1;
        }
        if ws == 0 {
            continue;
        }
        if tail_at_least(lower, j, 8, |b| {
            b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'~' | b'+' | b'/' | b'=' | b'-')
        }) {
            return true;
        }
    }
    false
}

/// A `Cookie: <name>=<value>` header (`COOKIE_HEADER` in
/// `packages/logging/src/index.ts`).
fn contains_cookie_header(lower: &[u8]) -> bool {
    for pos in find_all(lower, b"cookie") {
        if pos > 0 && (lower[pos - 1].is_ascii_alphanumeric() || lower[pos - 1] == b'_') {
            continue;
        }
        let mut i = pos + 6;
        if i < lower.len() && (lower[i] == b'"' || lower[i] == b'\'') {
            i += 1;
        }
        while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
            i += 1;
        }
        if i >= lower.len() || lower[i] != b':' {
            continue;
        }
        i += 1;
        while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
            i += 1;
        }
        if i < lower.len() && (lower[i] == b'"' || lower[i] == b'\'') {
            i += 1;
        }
        let mut count = 0;
        while i < lower.len()
            && count < 256
            && !(lower[i] as char).is_ascii_whitespace()
            && !matches!(lower[i], b'=' | b';' | b',' | b'"' | b'\'' | b'\\')
        {
            count += 1;
            i += 1;
        }
        if count >= 1 && i < lower.len() && lower[i] == b'=' {
            return true;
        }
    }
    false
}

/// A password in a URL (`URL_PASSWORD` in `packages/logging/src/index.ts`):
/// `scheme://user:password@`.
fn contains_url_password(lower: &[u8]) -> bool {
    for pos in find_all(lower, b"://") {
        let mut s = pos;
        while s > 0
            && (lower[s - 1].is_ascii_alphanumeric() || matches!(lower[s - 1], b'+' | b'.' | b'-'))
        {
            s -= 1;
        }
        let scheme_len = pos - s;
        if scheme_len < 1 || scheme_len > 32 || !lower[s].is_ascii_alphabetic() {
            continue;
        }
        let mut i = pos + 3;
        let mut user = 0;
        while i < lower.len()
            && user < 256
            && !(lower[i] as char).is_ascii_whitespace()
            && !matches!(
                lower[i],
                b':' | b'/' | b'?' | b'#' | b'@' | b'[' | b']' | b'"' | b'\'' | b'<' | b'>'
            )
        {
            user += 1;
            i += 1;
        }
        if i >= lower.len() || lower[i] != b':' {
            continue;
        }
        i += 1;
        let mut pass = 0;
        while i < lower.len()
            && pass < 256
            && !(lower[i] as char).is_ascii_whitespace()
            && !matches!(
                lower[i],
                b'/' | b'?' | b'#' | b'@' | b'"' | b'\'' | b'<' | b'>'
            )
        {
            pass += 1;
            i += 1;
        }
        if pass >= 1 && i < lower.len() && lower[i] == b'@' {
            return true;
        }
    }
    false
}

/// A Slack or Discord webhook URL (`WEBHOOK_URL_SECRET` in
/// `packages/logging/src/index.ts`).
fn contains_webhook_url(lower: &[u8]) -> bool {
    for pos in find_all(lower, b"https://") {
        let rest = &lower[pos + 8..];
        let mut tail: Option<usize> = None;
        for prefix in [
            "hooks.slack.com/services/",
            "hooks.slack.com/workflows/",
            "hooks.slack.com/triggers/",
        ] {
            if rest.starts_with(prefix.as_bytes()) {
                tail = Some(prefix.len());
                break;
            }
        }
        if tail.is_none() {
            let mut i = 0;
            for sub in ["canary.", "ptb."] {
                if rest.starts_with(sub.as_bytes()) {
                    i = sub.len();
                    break;
                }
            }
            for host in ["discord.com/api/", "discordapp.com/api/"] {
                if rest[i..].starts_with(host.as_bytes()) {
                    let mut j = i + host.len();
                    if j < rest.len() && rest[j] == b'v' {
                        let mut k = j + 1;
                        let mut digits = 0;
                        while k < rest.len() && rest[k].is_ascii_digit() {
                            digits += 1;
                            k += 1;
                        }
                        if digits > 0 && k < rest.len() && rest[k] == b'/' {
                            j = k + 1;
                        }
                    }
                    if rest[j..].starts_with(b"webhooks/") {
                        tail = Some(j + 9);
                    }
                    break;
                }
            }
        }
        if let Some(t) = tail {
            if t < rest.len()
                && !(rest[t] as char).is_ascii_whitespace()
                && !matches!(
                    rest[t],
                    b'"' | b'\'' | b'<' | b'>' | b'?' | b'#' | b')' | b']'
                )
            {
                return true;
            }
        }
    }
    false
}

/// The secret-label keywords of `SECRET_LABEL` in
/// `packages/logging/src/index.ts`, lowercased.
const SECRET_KEYWORDS: &[&str] = &[
    "password",
    "passwd",
    "passphrase",
    "secret",
    "token",
    "credential",
    "authorization",
    "cookie",
    "apikey",
    "api-key",
    "api_key",
    "privatekey",
    "private-key",
    "private_key",
    "signingkey",
    "signing-key",
    "signing_key",
];

/// Whether a JSON key matches `SECRET_KEY` in
/// `packages/logging/src/index.ts`: `key`/`keys`, or a label holding a
/// secret keyword.
fn is_secret_key_name(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    if lower == "key" || lower == "keys" {
        return true;
    }
    if !lower
        .chars()
        .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '.'))
    {
        return false;
    }
    SECRET_KEYWORDS
        .iter()
        .any(|keyword| lower.contains(*keyword) && lower.len() <= 64 + keyword.len() + 64)
}

/// The value after a credential label: `[redacted]`, a quoted string,
/// or a bare token (`CREDENTIAL_ASSIGNMENT` value alternatives in
/// `packages/logging/src/index.ts`).
fn assignment_value_at(lower: &[u8], i: usize) -> bool {
    if lower[i..].starts_with(b"[redacted]") {
        return true;
    }
    if i < lower.len() && (lower[i] == b'"' || lower[i] == b'\'') {
        let quote = lower[i];
        let mut j = i + 1;
        while j < lower.len() && lower[j] != quote {
            j += 1;
        }
        return j < lower.len();
    }
    let mut j = i;
    while j < lower.len()
        && !(lower[j] as char).is_ascii_whitespace()
        && !matches!(lower[j], b',' | b';' | b')' | b'}' | b']')
    {
        j += 1;
    }
    j > i
}

/// A credential assignment (`CREDENTIAL_ASSIGNMENT` in
/// `packages/logging/src/index.ts`): a secret label followed by `=` or
/// `:` and a value.
fn contains_credential_assignment(lower: &[u8]) -> bool {
    for keyword in SECRET_KEYWORDS {
        for pos in find_all(lower, keyword.as_bytes()) {
            let mut i = pos + keyword.len();
            let mut n = 0;
            while i < lower.len()
                && n < 64
                && (lower[i].is_ascii_alphanumeric() || matches!(lower[i], b'_' | b'.' | b'-'))
            {
                n += 1;
                i += 1;
            }
            if i < lower.len() && (lower[i] == b'"' || lower[i] == b'\'') {
                i += 1;
            }
            while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
                i += 1;
            }
            let mut seps = 0;
            while i < lower.len() && (lower[i] == b'=' || lower[i] == b':') {
                seps += 1;
                i += 1;
            }
            if seps == 0 {
                continue;
            }
            while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
                i += 1;
            }
            if assignment_value_at(lower, i) {
                return true;
            }
        }
    }
    false
}

/// A bare `"key": <value>` / `"keys": <value>` assignment
/// (`JSON_BARE_KEY` in `packages/logging/src/index.ts`).
fn contains_bare_key_assignment(lower: &[u8]) -> bool {
    for pos in find_all(lower, b"\"") {
        let rest = &lower[pos..];
        let key_len = if rest.starts_with(b"\"keys\"") {
            6
        } else if rest.starts_with(b"\"key\"") {
            5
        } else {
            continue;
        };
        let mut i = pos + key_len;
        while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
            i += 1;
        }
        if i >= lower.len() || lower[i] != b':' {
            continue;
        }
        i += 1;
        while i < lower.len() && (lower[i] as char).is_ascii_whitespace() {
            i += 1;
        }
        if assignment_value_at(lower, i) {
            return true;
        }
    }
    false
}

/// A secret in a query string (`QUERY_SECRET` in
/// `packages/logging/src/index.ts`): `?key=|?code=|?ticket=|?sig=` with
/// a value of at least 8 chars holding a digit.
fn contains_query_secret(lower: &[u8]) -> bool {
    for (i, b) in lower.iter().enumerate() {
        if *b != b'?' && *b != b'&' {
            continue;
        }
        let rest = &lower[i + 1..];
        let param_len = if rest.starts_with(b"key=") {
            4
        } else if rest.starts_with(b"code=") {
            5
        } else if rest.starts_with(b"ticket=") {
            7
        } else if rest.starts_with(b"sig=") {
            4
        } else {
            continue;
        };
        let value_start = i + 1 + param_len;
        let mut j = value_start;
        while j < lower.len()
            && !matches!(lower[j], b'&' | b'#')
            && !(lower[j] as char).is_ascii_whitespace()
            && !matches!(lower[j], b'"' | b'\'' | b'<' | b'>' | b')' | b']')
        {
            j += 1;
        }
        let value = &lower[value_start..j];
        if value.len() >= 8 && value.iter().take(257).any(|b| b.is_ascii_digit()) {
            return true;
        }
    }
    false
}

/// The text rules of `redactSecrets` (`applyTextRules` plus the
/// key-format rules in `packages/logging/src/index.ts`).
fn text_rules_have_secret(text: &str) -> bool {
    let lower: Vec<u8> = text.bytes().map(|b| b.to_ascii_lowercase()).collect();
    contains_pem_private_key(text)
        || contains_cookie_header(&lower)
        || contains_auth_header(&lower)
        || contains_bearer_token(&lower)
        || contains_url_password(&lower)
        || contains_webhook_url(&lower)
        || contains_known_secret_prefix(text)
        || contains_jwt(text)
        || contains_credential_assignment(&lower)
        || contains_bare_key_assignment(&lower)
        || contains_query_secret(&lower)
}

/// Whether a JSON value holds a secret (`convertValue` in
/// `packages/logging/src/index.ts`): a secret-named key, a
/// secret-named `{"name"|"key", "value"}` pair, any string under a
/// `headers` key, or a string leaf that itself holds a secret.
fn json_value_has_secret(value: &Value, saved: &[String]) -> bool {
    match value {
        Value::Object(map) => {
            if let Some(name) = map
                .get("name")
                .or_else(|| map.get("key"))
                .and_then(Value::as_str)
            {
                if is_secret_key_name(name) && map.contains_key("value") {
                    return true;
                }
            }
            for (key, val) in map {
                if key.eq_ignore_ascii_case("headers") {
                    if matches!(val, Value::Object(_) | Value::Array(_))
                        && json_contains_string(val)
                    {
                        return true;
                    }
                    if json_value_has_secret(val, saved) {
                        return true;
                    }
                } else if is_secret_key_name(key) {
                    return true;
                } else if json_value_has_secret(val, saved) {
                    return true;
                }
            }
            false
        }
        Value::Array(items) => items.iter().any(|item| json_value_has_secret(item, saved)),
        Value::String(text) => has_secret(text, saved),
        _ => false,
    }
}

/// Whether a JSON value holds any string at any depth.
fn json_contains_string(value: &Value) -> bool {
    match value {
        Value::String(_) => true,
        Value::Array(items) => items.iter().any(json_contains_string),
        Value::Object(map) => map.values().any(json_contains_string),
        _ => false,
    }
}

/// The first `{` or `[` at or after `from`.
fn find_payload_start(text: &str, from: usize) -> Option<usize> {
    text.as_bytes()[from..]
        .iter()
        .position(|b| *b == b'{' || *b == b'[')
        .map(|pos| from + pos)
}

/// The end (exclusive) of the balanced `{...}`/`[...]` payload starting
/// at `start`, or `None` when it never closes (`findBalancedEnd` in
/// `packages/logging/src/index.ts`).
fn balanced_end(text: &str, start: usize) -> Option<usize> {
    let bytes = text.as_bytes();
    let mut depth: i64 = 0;
    let mut in_string = false;
    let mut escaped = false;
    let mut i = start;
    while i < bytes.len() {
        let c = bytes[i];
        if in_string {
            if escaped {
                escaped = false;
            } else if c == b'\\' {
                escaped = true;
            } else if c == b'"' {
                in_string = false;
            }
        } else if c == b'"' {
            in_string = true;
        } else if c == b'{' || c == b'[' {
            depth += 1;
        } else if c == b'}' || c == b']' {
            depth -= 1;
            if depth == 0 {
                return Some(i + 1);
            }
            if depth < 0 {
                return None;
            }
        }
        i += 1;
    }
    None
}

/// Whether a payload starts like JSON: after the opener, skipping
/// spaces and openers, the next char is `"` (`startsLikeJson` in
/// `packages/logging/src/index.ts`).
fn starts_like_json(text: &str) -> bool {
    let mut chars = text.chars();
    chars.next();
    for c in chars {
        if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '{' || c == '[' {
            continue;
        }
        return c == '"';
    }
    false
}

/// Whether embedded JSON payloads in the text hold a secret
/// (`redactEmbeddedJson` in `packages/logging/src/index.ts`): at most
/// 16 payloads are scanned, and a JSON-looking payload that does not
/// parse counts as a secret — the Bun redactor redacts it whole.
fn embedded_json_has_secret(text: &str, saved: &[String]) -> bool {
    const MAX_EMBEDDED_SCANS: usize = 16;
    let mut scans = 0;
    let mut index = 0;
    while index < text.len() {
        let Some(start) = find_payload_start(text, index) else {
            break;
        };
        if scans >= MAX_EMBEDDED_SCANS {
            break;
        }
        scans += 1;
        match balanced_end(text, start) {
            Some(end) => {
                let candidate = &text[start..end];
                if starts_like_json(candidate) {
                    match serde_json::from_str::<Value>(candidate) {
                        Ok(value) => {
                            if json_value_has_secret(&value, saved) {
                                return true;
                            }
                        }
                        Err(_) => return true,
                    }
                    index = end;
                } else {
                    index = start + 1;
                }
            }
            None => {
                if starts_like_json(&text[start..]) {
                    return true;
                }
                index = start + 1;
            }
        }
    }
    false
}

/// Whether a field value holds a secret, in Bun's sense
/// (`redactSecrets(text) !== text`): a saved secret's form appearing
/// in the text (see `saved_secret_forms`), or a format rule matching.
fn has_secret(text: &str, saved: &[String]) -> bool {
    if text.is_empty() {
        return false;
    }
    saved.iter().any(|form| text.contains(form.as_str()))
        || embedded_json_has_secret(text, saved)
        || text_rules_have_secret(text)
}

/// The secret fields of a title and graph (`secretFields` in
/// `packages/contracts/src/ipc-workflow-file.ts`): the title first,
/// then every string node field holding a secret, capped at the
/// codec's list limit. The answer names fields only; a matched saved
/// secret's value never appears in it.
fn secret_fields(title: &str, graph: &Value, saved: &[String]) -> Vec<Value> {
    let mut fields: Vec<Value> = Vec::new();
    if has_secret(title, saved) {
        fields.push(json!({"node": "", "step": "", "field": "title"}));
    }
    if let Some(nodes) = graph.get("nodes").and_then(Value::as_array) {
        for node in nodes {
            let node_id = node.get("id").and_then(Value::as_str).unwrap_or("");
            let step = problem_step_name(node);
            if let Some(map) = node.get("fields").and_then(Value::as_object) {
                for (field, value) in map {
                    if let Value::String(text) = value {
                        if !text.is_empty() && has_secret(text, saved) {
                            fields.push(json!({"node": node_id, "step": step, "field": field}));
                            if fields.len() >= SECRET_FIELD_LIMIT {
                                return fields;
                            }
                        }
                    }
                }
            }
        }
    }
    fields
}

/// Whether any string of a JSON value — object keys and string
/// leaves, at any depth — holds a secret. This is the final sweep
/// over the exact file an export would emit: `secret_fields` names
/// the title and string node fields for the problem report, but the
/// portable file clones the whole graph (extra keys, strokes, edge
/// labels, object/array field values) and adds `references` and
/// `links`, none of which `secret_fields` walks. Scanning the built
/// file, rather than the inputs, means nothing that leaves in the
/// file escapes the saved forms or the format rules.
fn json_strings_have_secret(value: &Value, saved: &[String]) -> bool {
    match value {
        Value::Object(map) => map
            .iter()
            .any(|(key, val)| has_secret(key, saved) || json_strings_have_secret(val, saved)),
        Value::Array(items) => items
            .iter()
            .any(|item| json_strings_have_secret(item, saved)),
        Value::String(text) => has_secret(text, saved),
        _ => false,
    }
}

/// A non-empty (after trimming) string value: the only value shape
/// the structural sweep treats as a held secret.
fn is_nonempty_string(value: &Value) -> bool {
    matches!(value, Value::String(text) if !text.trim().is_empty())
}

/// Whether a `headers` value holds a secret-named header with a
/// non-empty string value: an object entry (`{"Authorization":
/// "..."}`, a multi-value array of strings included), an array of
/// `{name, value}` pairs, or a `"Name: value"` string entry. A
/// plain header (`Content-Type: application/json`) is not a secret.
fn headers_have_secret(value: &Value) -> bool {
    match value {
        Value::Object(map) => map.iter().any(|(name, val)| {
            is_secret_key_name(name)
                && (is_nonempty_string(val)
                    || val
                        .as_array()
                        .is_some_and(|items| items.iter().any(is_nonempty_string)))
        }),
        Value::Array(items) => items.iter().any(|item| match item {
            Value::String(line) => line.split_once(':').is_some_and(|(name, rest)| {
                is_secret_key_name(name.trim()) && !rest.trim().is_empty()
            }),
            _ => json_structural_has_secret(item),
        }),
        _ => false,
    }
}

/// The structural half of the final sweep over the exact file an
/// export would emit: a secret-named key holding a non-empty
/// string (`{"apiKey": "valor-sem-formato"}`), a secret-named
/// `{"name"|"key", "value"}` pair with a non-empty string value
/// (`{"name": "API_KEY", "value": "x"}`), or a secret-named header
/// under a `headers` key — at any depth. Such a secret matches no
/// format rule and is not a saved form, so the string sweep alone
/// would let it leave.
///
/// Deliberately narrower than `json_value_has_secret`, the
/// embedded-JSON redaction semantics: that one flags any
/// secret-named key whatever its value and any string under
/// `headers`, which on the built file would refuse clean graphs —
/// `{"tokenLimit": 4096}` (a number), `{"apiKey": ""}`/`{"key": ""}`
/// (empty), `{"headers": {"Content-Type": "application/json"}}`.
/// Here only a non-empty string under a secret name counts.
fn json_structural_has_secret(value: &Value) -> bool {
    match value {
        Value::Object(map) => {
            if let Some(name) = map
                .get("name")
                .or_else(|| map.get("key"))
                .and_then(Value::as_str)
            {
                if is_secret_key_name(name) && map.get("value").is_some_and(is_nonempty_string) {
                    return true;
                }
            }
            map.iter().any(|(key, val)| {
                (key.eq_ignore_ascii_case("headers") && headers_have_secret(val))
                    || (is_secret_key_name(key) && is_nonempty_string(val))
                    || json_structural_has_secret(val)
            })
        }
        Value::Array(items) => items.iter().any(json_structural_has_secret),
        _ => false,
    }
}

/// Settings section holding sensitive provider variables
/// (`provider-environment-v1`): `{providers: {<id>: [{name,
/// sensitive, value}]}}`, written by the features-a provider routes.
const PROVIDER_ENVIRONMENT_SECTION: &str = "provider-environment";
/// Settings section holding browser proxy passwords by proxy id
/// (`browser-proxies-v1`, see `browser_proxies.rs`).
const BROWSER_PROXY_PASSWORDS_SECTION: &str = "browser-proxy-passwords";
/// A saved secret shorter than this is not matched, like the Bun
/// registry's minimum, unless it is a password (`allow_short`).
const SAVED_SECRET_MIN_CHARS: usize = 8;

/// Percent-encode a saved secret the ways it can plausibly appear
/// pasted into a graph, byte by byte over the UTF-8 form:
/// `form = false` is JS `encodeURIComponent` (everything but
/// `A-Za-z0-9-_.!~*'()` is encoded); `form = true` is
/// `application/x-www-form-urlencoded` (everything but
/// `A-Za-z0-9*-._`, and a space becomes `+`). `lowercase_hex`
/// switches the `%xx` digits to lowercase, the other spelling every
/// encoder in the wild also produces.
fn percent_encode(value: &str, form: bool, lowercase_hex: bool) -> String {
    let mut out = String::new();
    for byte in value.bytes() {
        let unreserved = match byte {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'*' => true,
            b'!' | b'~' | b'\'' | b'(' | b')' => !form,
            _ => false,
        };
        if unreserved {
            out.push(byte as char);
        } else if form && byte == b' ' {
            out.push('+');
        } else if lowercase_hex {
            let _ = write!(out, "%{byte:02x}");
        } else {
            let _ = write!(out, "%{byte:02X}");
        }
    }
    out
}

/// Add one saved secret to the matched forms, expanded the way the
/// Bun registry expands a registered value — raw, JSON-escaped (the
/// inside of its JSON string form) and URI-encoded — plus the
/// lowercase-hex percent spelling and the form encoding (`+` for a
/// space, both hex cases), which the registry misses and a pasted
/// URL or form body produces. Values under
/// `SAVED_SECRET_MIN_CHARS` are skipped unless `allow_short` (the Bun
/// registry's password case); empty and whitespace-only values never
/// count, so a blank store entry cannot refuse every export.
fn push_secret_forms(forms: &mut Vec<String>, value: &str, allow_short: bool) {
    if value.trim().is_empty() {
        return;
    }
    if !allow_short && utf16_len_ok(value, SAVED_SECRET_MIN_CHARS - 1) {
        return;
    }
    let json_escaped = serde_json::to_string(value)
        .map(|quoted| quoted[1..quoted.len() - 1].to_string())
        .unwrap_or_else(|_| value.to_string());
    for form in [
        value.to_string(),
        json_escaped,
        percent_encode(value, false, false),
        percent_encode(value, false, true),
        percent_encode(value, true, false),
        percent_encode(value, true, true),
    ] {
        if !form.is_empty() && !forms.contains(&form) {
            forms.push(form);
        }
    }
}

/// Collect the secret-named pairs of one MCP `env`/`environment`/
/// `headers` value, in either stored shape: a name-to-value map (the
/// opencode-native `environment`/`headers`) or a `[{key, value}]`
/// list (the shape this host's MCP routes store). Only pairs whose
/// name reads as a secret count, like the Bun host's MCP redaction
/// (`mcp-redaction.ts`): a plain `REGION=eu-west-1` pair is config,
/// not a credential.
fn collect_secret_pairs(forms: &mut Vec<String>, pairs: Option<&Value>) {
    match pairs {
        Some(Value::Object(map)) => {
            for (name, value) in map {
                if is_secret_key_name(name) {
                    if let Some(value) = value.as_str() {
                        push_secret_forms(forms, value, false);
                    }
                }
            }
        }
        Some(Value::Array(items)) => {
            for item in items {
                let name = item
                    .get("key")
                    .or_else(|| item.get("name"))
                    .and_then(Value::as_str);
                let value = item.get("value").and_then(Value::as_str);
                if let (Some(name), Some(value)) = (name, value) {
                    if is_secret_key_name(name) {
                        push_secret_forms(forms, value, false);
                    }
                }
            }
        }
        _ => {}
    }
}

/// Collect every string value of a provider's `options.headers`,
/// whatever the header is named: a stored provider header is
/// credential material by position (the custom-provider routes keep
/// `Authorization`-style values there), so no name test applies.
fn collect_header_values(forms: &mut Vec<String>, headers: Option<&Value>) {
    match headers {
        Some(Value::Object(map)) => {
            for value in map.values() {
                if let Some(value) = value.as_str() {
                    push_secret_forms(forms, value, false);
                }
            }
        }
        Some(Value::Array(items)) => {
            for item in items {
                let value = item
                    .as_str()
                    .or_else(|| item.get("value").and_then(Value::as_str));
                if let Some(value) = value {
                    push_secret_forms(forms, value, false);
                }
            }
        }
        _ => {}
    }
}

/// Collect the saved secrets of one opencode config document:
/// provider API keys (`provider.<id>.options.apiKey`, builtin and
/// custom alike), provider header values, and the secret-named MCP
/// pairs of every `mcp.<id>` entry.
fn collect_opencode_secrets(forms: &mut Vec<String>, config: &OpencodeConfig) {
    let doc = config.as_value();
    if let Some(providers) = doc.get("provider").and_then(Value::as_object) {
        for (id, entry) in providers {
            if let Some(key) = config.provider_api_key(id) {
                push_secret_forms(forms, key, false);
            }
            collect_header_values(
                forms,
                entry
                    .get("options")
                    .and_then(|options| options.get("headers")),
            );
        }
    }
    if let Some(servers) = config.mcp_servers() {
        for server in servers.values() {
            for field in ["env", "environment", "headers"] {
                collect_secret_pairs(forms, server.get(field));
            }
        }
    }
}

/// The saved-secret forms an export must refuse, collected at export
/// time from the stores this host persists secrets in: the opencode
/// config at `config_path` (provider keys and headers, secret-named
/// MCP pairs), the sensitive variables of the `provider-environment`
/// settings section, and the passwords of the
/// `browser-proxy-passwords` section (matched however short, like the
/// Bun registry's passwords).
///
/// This read-at-export collection stands in for the Bun host's
/// in-memory `registerSecretValues` registry, which this host does
/// not keep: every secret the Rust host saves is persisted in one of
/// these stores, so reading them back covers restarts and external
/// writes, which a registry populated at save time would miss. The
/// residue is what no store holds: the machine token (in memory in
/// the binary, out of this crate's reach) and any other
/// memory-only secret — the format rules still apply to those.
///
/// Deliberate divergences from the Bun registry, all fail-closed or
/// neutral: matching is a plain substring test, a superset of the
/// Bun `markRegisteredSecrets` marking (a saved secret that happens
/// to be a substring of, say, a hostname refuses here and not there);
/// a secret deleted from its store stops refusing (the Bun registry
/// refuses until restart), which is the store's current truth; and
/// the `provider-environment` and proxy-password stores are collected
/// because they provably hold saved secrets, whether or not the Bun
/// host registers those particular stores.
///
/// Collection fails closed: a store that is present but unreadable
/// or corrupt is an error and the export is refused, because
/// degrading to the format rules would let exactly the saved
/// secrets this scan exists for walk out unrecognised. A store that
/// is absent is fine — `OpencodeConfig::load` reads a missing file
/// as an empty config and `settings::load_strict` reads a missing
/// section as `{}`; both distinguish absent from corrupt, which
/// `settings::load` does not. The error names the store only, never
/// its content. The config path is a parameter so tests collect
/// from a scratch file instead of the process-global environment
/// resolution.
fn saved_secret_forms_from(ctx: &Ctx, config_path: &Path) -> Result<Vec<String>, String> {
    let mut forms: Vec<String> = Vec::new();
    let config = OpencodeConfig::load(config_path).map_err(|_| {
        "opencode config unreadable; workflow export refused \
         (saved-secret scan cannot run)"
            .to_string()
    })?;
    collect_opencode_secrets(&mut forms, &config);
    let environment = settings::load_strict(ctx, PROVIDER_ENVIRONMENT_SECTION).map_err(|_| {
        format!(
            "settings section {PROVIDER_ENVIRONMENT_SECTION} unreadable; \
             workflow export refused (saved-secret scan cannot run)"
        )
    })?;
    if let Some(providers) = environment.get("providers").and_then(Value::as_object) {
        for variables in providers.values() {
            if let Some(list) = variables.as_array() {
                for variable in list {
                    let sensitive = variable
                        .get("sensitive")
                        .and_then(Value::as_bool)
                        .unwrap_or(false);
                    if sensitive {
                        if let Some(value) = variable.get("value").and_then(Value::as_str) {
                            push_secret_forms(&mut forms, value, false);
                        }
                    }
                }
            }
        }
    }
    let passwords = settings::load_strict(ctx, BROWSER_PROXY_PASSWORDS_SECTION).map_err(|_| {
        format!(
            "settings section {BROWSER_PROXY_PASSWORDS_SECTION} unreadable; \
                 workflow export refused (saved-secret scan cannot run)"
        )
    })?;
    if let Some(map) = passwords.as_object() {
        for value in map.values() {
            if let Some(password) = value.as_str() {
                push_secret_forms(&mut forms, password, true);
            }
        }
    }
    Ok(forms)
}

/// `saved_secret_forms_from` over the resolved default opencode
/// config file (`opencode_config::config_file`, the file
/// `load_default` reads).
fn saved_secret_forms(ctx: &Ctx) -> Result<Vec<String>, String> {
    saved_secret_forms_from(ctx, &opencode_config::config_file())
}

/// What a node field that holds an id refers to
/// (`WorkflowIdKind` in `packages/contracts/src/ipc-workflow-nodes.ts`).
#[derive(Clone, Copy, PartialEq, Eq)]
enum WorkflowIdKind {
    Agent,
    Channel,
    Connection,
    Place,
    File,
    Account,
}

/// The id fields of each node kind, in registry order
/// (`workflowIdFields` in `packages/contracts/src/ipc-workflow-nodes.ts`).
/// Unknown kinds have none.
fn workflow_id_fields(kind: &str) -> &'static [(&'static str, WorkflowIdKind)] {
    use WorkflowIdKind::*;
    match kind {
        "trigger" => &[("connectionId", Connection), ("placeId", Place)],
        "agent" => &[("agentId", Agent)],
        "output" => &[
            ("connectionId", Connection),
            ("placeId", Place),
            ("channelId", Channel),
        ],
        "asset" => &[("fileId", File)],
        "image" => &[("account", Account)],
        _ => &[],
    }
}

/// The template fields of each node kind
/// (`WORKFLOW_TEMPLATE_FIELDS` in `packages/contracts/src/ipc-workflow-nodes.ts`).
fn workflow_template_fields(kind: &str) -> &'static [&'static str] {
    match kind {
        "agent" => &["task"],
        "llm" => &["prompt", "system"],
        "approval" => &["question"],
        "output" => &["labels", "person", "title", "message"],
        _ => &[],
    }
}

/// The built-in answer field names of each trigger type
/// (`workflowTriggerFields` in
/// `packages/contracts/src/ipc-workflow-trigger-fields.ts`).
fn workflow_trigger_field_names(trigger: &str) -> &'static [&'static str] {
    match trigger {
        "schedule" => &["run_time", "local_date", "local_time", "weekday"],
        "github" => &[
            "repository",
            "actor",
            "action",
            "number",
            "pull_request",
            "url",
            "title",
            "body",
            "author",
            "state",
            "labels",
            "label",
            "assignee",
            "reviewer",
            "comment_author",
            "comment_body",
            "comment_url",
            "review_author",
            "review_state",
            "review_body",
            "review_url",
            "check_conclusion",
            "check_app",
            "head_branch",
        ],
        "discord" => &[
            "text",
            "author",
            "author_id",
            "message_id",
            "channel",
            "channel_id",
            "server",
        ],
        "telegram" => &[
            "text",
            "author",
            "author_id",
            "message_id",
            "chat",
            "chat_id",
        ],
        "slack" => &[
            "text",
            "author",
            "author_id",
            "message_id",
            "channel",
            "channel_id",
            "workspace",
            "thread_id",
        ],
        _ => &[],
    }
}

fn string_field<'a>(fields: &'a serde_json::Map<String, Value>, name: &str) -> &'a str {
    fields.get(name).and_then(Value::as_str).unwrap_or("")
}

/// A node's step name: its `stepName` field, trimmed, or its kind
/// (`workflowFileStepName` in `packages/contracts/src/ipc-workflow-file.ts`).
fn step_name(node: &Value) -> String {
    let name = node
        .get("fields")
        .and_then(|fields| fields.get("stepName"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim();
    if !name.is_empty() {
        name.to_string()
    } else {
        node.get("kind")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string()
    }
}

/// The step name as it may appear in a `problem`: the codec caps it at
/// 255 chars, and a stored `stepName` has no length cap.
fn problem_step_name(node: &Value) -> String {
    step_name(node).chars().take(255).collect()
}

/// JS truthiness for a JSON value: only null, false, 0 and "" are falsy.
fn js_truthy(value: &Value) -> bool {
    match value {
        Value::Null => false,
        Value::Bool(b) => *b,
        Value::Number(n) => n.as_f64().map(|f| f != 0.0).unwrap_or(false),
        Value::String(s) => !s.is_empty(),
        _ => true,
    }
}

/// The inputs of the portable encoder (`WorkflowFileSource` in
/// `packages/contracts/src/ipc-workflow-file.ts`). The agents and
/// channels maps hold only what the host knows; an id the host cannot
/// resolve blanks its field, like the Bun host. There is no assets
/// map: this host has no attachments registry. `saved_secrets` is
/// this host's addition: the saved-secret forms collected at export
/// time (`saved_secret_forms`), matched by value on top of the
/// format rules.
struct WorkflowFileSource<'a> {
    title: &'a str,
    graph: &'a Value,
    app_version: &'a str,
    timezone: &'a str,
    agents: &'a HashMap<String, (String, String)>,
    channels: &'a HashMap<String, String>,
    saved_secrets: &'a [String],
}

#[derive(Debug)]
enum WorkflowFileExport {
    Ok { file: Value, assets: Vec<Value> },
    Problem(Value),
}

/// The next portable key for an id, in first-use order
/// (`agent-1`, `channel-1`, ...). Returns the key and whether it is new.
fn portable_key(keys: &mut HashMap<String, String>, prefix: &str, id: &str) -> (String, bool) {
    if let Some(key) = keys.get(id) {
        return (key.clone(), false);
    }
    let key = format!("{prefix}{}", keys.len() + 1);
    keys.insert(id.to_string(), key.clone());
    (key, true)
}

/// The portable file encoding (`encodeWorkflowFile` in
/// `packages/contracts/src/ipc-workflow-file.ts`): id fields are
/// rewritten to portable keys, trigger nodes with a schedule get the
/// host timezone, and the first problem — missing asset, too large,
/// secret — refuses the export.
fn encode_workflow_file(source: &WorkflowFileSource) -> WorkflowFileExport {
    let mut agent_keys: HashMap<String, String> = HashMap::new();
    let mut agent_refs: serde_json::Map<String, Value> = serde_json::Map::new();
    let mut channel_keys: HashMap<String, String> = HashMap::new();
    let mut channel_refs: serde_json::Map<String, Value> = serde_json::Map::new();
    let mut links: Vec<Value> = Vec::new();
    let mut problems: Vec<Value> = Vec::new();

    let nodes_in = source
        .graph
        .get("nodes")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    let mut nodes_out: Vec<Value> = Vec::new();
    for node in &nodes_in {
        let kind = node.get("kind").and_then(Value::as_str).unwrap_or("");
        let node_id = node.get("id").and_then(Value::as_str).unwrap_or("");
        let mut fields = node
            .get("fields")
            .and_then(Value::as_object)
            .cloned()
            .unwrap_or_default();
        // A trigger with a schedule and no timezone gets the host zone.
        if kind == "trigger"
            && node.get("schedule").map(js_truthy).unwrap_or(false)
            && string_field(&fields, "timezone").is_empty()
        {
            fields.insert(
                "timezone".to_string(),
                Value::String(source.timezone.to_string()),
            );
        }
        let mut needs_link = false;
        for (field_name, id_kind) in workflow_id_fields(kind) {
            let value = string_field(&fields, field_name).to_string();
            if value.is_empty() {
                continue;
            }
            // A connection/place value of "trigger" follows the trigger
            // and is left alone; any other one needs a link entry.
            if matches!(id_kind, WorkflowIdKind::Connection | WorkflowIdKind::Place) {
                if value == "trigger" {
                    continue;
                }
                needs_link = true;
            }
            let replacement = match id_kind {
                WorkflowIdKind::Agent => match source.agents.get(&value) {
                    Some((name, title)) => {
                        let (key, fresh) = portable_key(&mut agent_keys, "agent-", &value);
                        if fresh {
                            let mut reference = json!({"kind": "agent", "name": name});
                            if !title.is_empty() {
                                reference["title"] = json!(title);
                            }
                            agent_refs.insert(key.clone(), reference);
                        }
                        key
                    }
                    None => String::new(),
                },
                WorkflowIdKind::Channel => match source.channels.get(&value) {
                    Some(name) => {
                        let (key, fresh) = portable_key(&mut channel_keys, "channel-", &value);
                        if fresh {
                            channel_refs
                                .insert(key.clone(), json!({"kind": "channel", "name": name}));
                        }
                        key
                    }
                    None => String::new(),
                },
                // No attachments registry on this host: the asset is missing.
                WorkflowIdKind::File => {
                    problems.push(json!({
                        "kind": "asset-missing",
                        "node": node_id,
                        "step": problem_step_name(node),
                    }));
                    String::new()
                }
                // Connection, place and account ids are not portable: blanked.
                _ => String::new(),
            };
            fields.insert(field_name.to_string(), Value::String(replacement));
        }
        if needs_link {
            let app_field = match kind {
                "trigger" => Some("trigger"),
                "output" => Some("target"),
                _ => None,
            };
            if let Some(app_field) = app_field {
                let app = node
                    .get("fields")
                    .and_then(|fields| fields.get(app_field))
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                links.push(json!({"node": node_id, "app": app}));
            }
        }
        let mut node_out = node.clone();
        if let Some(object) = node_out.as_object_mut() {
            object.insert("fields".to_string(), Value::Object(fields));
        }
        nodes_out.push(node_out);
    }
    if let Some(problem) = problems.into_iter().next() {
        return WorkflowFileExport::Problem(problem);
    }
    let mut graph = source.graph.clone();
    if let Some(object) = graph.as_object_mut() {
        object.insert("nodes".to_string(), Value::Array(nodes_out));
    }
    // No assets exist on this host, so the declared bytes are 0; only
    // the graph itself can be too large.
    if serde_json::to_string(&graph)
        .map(|text| text.len())
        .unwrap_or(usize::MAX)
        > WORKFLOW_GRAPH_BYTES
    {
        return WorkflowFileExport::Problem(json!({"kind": "too-large"}));
    }
    let secrets = secret_fields(source.title, &graph, source.saved_secrets);
    if !secrets.is_empty() {
        return WorkflowFileExport::Problem(json!({"kind": "secret", "fields": secrets}));
    }
    let mut references = agent_refs;
    references.extend(channel_refs);
    let file = json!({
        "format": WORKFLOW_FILE_FORMAT,
        "version": WORKFLOW_FILE_VERSION,
        "graphFormat": workflow_graph_format(&graph),
        "minAppVersion": source.app_version,
        "title": source.title,
        "graph": graph,
        "references": references,
        "links": links,
        "assets": {},
    });
    // Final sweep over the exact file that would leave: the graph is
    // cloned whole (extra keys, strokes, edge labels, object/array
    // field values) and `references`/`links` are built from host
    // data, so a secret anywhere in it — not just the title and
    // string node fields `secret_fields` names — refuses the
    // export. String by string (saved forms and format rules) and
    // structurally (secret-named keys/pairs/headers holding a
    // non-empty string, which no format rule recognises). The
    // problem names no path: a key could itself be the secret.
    if json_strings_have_secret(&file, source.saved_secrets) || json_structural_has_secret(&file) {
        return WorkflowFileExport::Problem(json!({
            "kind": "secret",
            "fields": [{"node": "", "step": "", "field": "file"}],
        }));
    }
    WorkflowFileExport::Ok {
        file,
        assets: Vec::new(),
    }
}

/// The host export shape (`workflowFileHostExport` in
/// `packages/contracts/src/ipc-workflow-file.ts`): the file as text on
/// success, a null text with the problem on refusal.
fn workflow_file_host_export(result: WorkflowFileExport) -> Value {
    match result {
        WorkflowFileExport::Ok { file, assets } => {
            let text = serde_json::to_string(&file).unwrap_or_else(|_| "{}".to_string());
            json!({"text": text, "assets": assets, "problem": Value::Null})
        }
        WorkflowFileExport::Problem(problem) => {
            json!({"text": Value::Null, "assets": [], "problem": problem})
        }
    }
}

/// Export a stored workflow as the portable file. Unknown workflow is a
/// 404. Agents and channels come from the host projections (a missing
/// database degrades to no resolutions, never to a failed export).
pub async fn export(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "workflow export")?;
    let id = workflow_id(body)?;
    let doc = settings::load(ctx, SECTION);
    let Some(record) = find_workflow(&doc, id) else {
        return Err(RpcError::new("not_found", "workflow not found", 404));
    };
    let title = record
        .get("title")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let graph = record.get("graph").cloned().unwrap_or_else(empty_graph);
    let timezone = openbot_core::hostinfo::host_timezone()
        .get("systemTimezone")
        .and_then(Value::as_str)
        .unwrap_or("UTC")
        .to_string();
    let mut agents: HashMap<String, (String, String)> = HashMap::new();
    if let Ok(rows) = load_agents(ctx).await {
        for row in rows {
            let name = row
                .bot
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            let agent_title = row
                .bot
                .get("title")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            agents.insert(row.id.clone(), (name, agent_title));
        }
    }
    let mut channels: HashMap<String, String> = HashMap::new();
    if let Ok(Value::Array(list)) = load_channels(ctx).await {
        for channel in list {
            if let (Some(id), Some(name)) = (
                channel.get("id").and_then(Value::as_str),
                channel.get("name").and_then(Value::as_str),
            ) {
                if !name.is_empty() {
                    channels.insert(id.to_string(), name.to_string());
                }
            }
        }
    }
    // Saved secrets are collected now, from their stores, so the
    // export refuses a graph holding one even when its format is
    // unrecognisable (the `registerSecretValues` stand-in). A store
    // that is present but unreadable refuses the export outright:
    // scanning with the format rules alone would fail open.
    let saved_secrets =
        saved_secret_forms(ctx).map_err(|message| RpcError::host_error(&message))?;
    let source = WorkflowFileSource {
        title: &title,
        graph: &graph,
        app_version: env!("CARGO_PKG_VERSION"),
        timezone: &timezone,
        agents: &agents,
        channels: &channels,
        saved_secrets: &saved_secrets,
    };
    Ok(workflow_file_host_export(encode_workflow_file(&source)))
}

/// Pause/unpause a stored workflow and answer its summary.
pub async fn pause(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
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
pub async fn keep_picture(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow media is unavailable on this host",
    ))
}

/// Honest 400: the GitHub catalog needs a GitHub integration.
pub async fn github_catalog(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
}

/// Honest 400: the GitHub options need a GitHub integration.
pub async fn github_options(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
}

/// Honest 400: there is no GitHub run history on this host.
pub async fn github_history(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
}

/// Honest 400: no GitHub run has ever executed on this host.
pub async fn github_run_last_event(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "workflow github is unavailable on this host",
    ))
}

// ---------------------------------------------------------------------------
// Workflow media catalogs and credits
//
// Decision per capability: no media provider is signed in on this host
// (no sunra/higgsfield service sign-in, no OpenBot credit-media service,
// no payment provider), so there is no catalog to read and no balance to
// check. The Bun host answers exactly the empty shapes in that state
// (`WorkflowMediaCatalogCache` returns `{models: []}` with no sign-in and
// `price` returns `{credits: null}` for an unknown model), so these
// routes serve the same shapes — real answers for this host's state,
// not 400s. The price request is still validated (a malformed request
// is a 400). None of the seven capabilities is announced.
// ---------------------------------------------------------------------------

const MEDIA_ASPECTS_V1: [&str; 6] = ["1:1", "4:3", "16:9", "9:16", "4:5", "5:4"];
const MEDIA_ASPECTS_V2: [&str; 8] = ["1:1", "4:3", "16:9", "9:16", "4:5", "5:4", "21:9", "3:4"];
const MAX_RESOLUTION_UTF16: usize = 16;
const MAX_PRICE_OPTION_VALUE_UTF16: usize = 64;
const MAX_PRICE_OPTIONS: usize = 16;

fn validate_media_price(body: &Value, v2: bool) -> Result<(), RpcError> {
    require_object(body, "workflow media price")?;
    match body.get("model").and_then(Value::as_str) {
        Some(model) if is_identifier(model) => {}
        _ => return Err(invalid_request("media price model must be an identifier")),
    }
    match body.get("kind").and_then(Value::as_str) {
        Some("image") | Some("video") => {}
        _ => return Err(invalid_request("media price kind must be image or video")),
    }
    let aspects: &[&str] = if v2 {
        &MEDIA_ASPECTS_V2
    } else {
        &MEDIA_ASPECTS_V1
    };
    match body.get("aspect").and_then(Value::as_str) {
        Some(aspect) if aspects.contains(&aspect) => {}
        _ => {
            return Err(invalid_request(
                "media price aspect must be a catalog aspect",
            ))
        }
    }
    match body.get("duration").and_then(Value::as_u64) {
        Some(_) => {}
        _ => return Err(invalid_request("media price duration must be a count")),
    }
    match body.get("resolution") {
        Some(Value::Null) => {}
        Some(resolution)
            if resolution
                .as_str()
                .map(|r| utf16_len_ok(r, MAX_RESOLUTION_UTF16))
                .unwrap_or(false) => {}
        _ => {
            return Err(invalid_request(
                "media price resolution must be null or at most 16 UTF-16 units",
            ))
        }
    }
    match body.get("transparent").and_then(Value::as_bool) {
        Some(_) => {}
        _ => return Err(invalid_request("media price transparent must be a boolean")),
    }
    if v2 {
        if let Some(options) = body.get("options") {
            let Some(options) = options.as_array() else {
                return Err(invalid_request("media price options must be an array"));
            };
            if options.len() > MAX_PRICE_OPTIONS {
                return Err(invalid_request("media price has too many options"));
            }
            for option in options {
                let name_ok = option
                    .get("name")
                    .and_then(Value::as_str)
                    .map(is_identifier)
                    .unwrap_or(false);
                let value_ok = option
                    .get("value")
                    .and_then(Value::as_str)
                    .map(|v| utf16_len_ok(v, MAX_PRICE_OPTION_VALUE_UTF16))
                    .unwrap_or(false);
                if !name_ok || !value_ok {
                    return Err(invalid_request(
                        "media price option must hold an identifier name and a value of at most 64 UTF-16 units",
                    ));
                }
            }
        }
    }
    Ok(())
}

/// The v1 media catalog: empty — no media provider is signed in.
pub async fn media_catalog(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow media catalog")?;
    Ok(json!({"models": []}))
}

/// The v2 media catalog: empty — no media provider is signed in.
pub async fn media_catalog_v2(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow media catalog v2")?;
    Ok(json!({"models": []}))
}

/// The v1 media price: null — the model is unknown without a catalog.
pub async fn media_price(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    validate_media_price(body, false)?;
    Ok(json!({"credits": Value::Null}))
}

/// The v2 media price: null — the model is unknown without a catalog.
pub async fn media_price_v2(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    validate_media_price(body, true)?;
    Ok(json!({"credits": Value::Null}))
}

/// The OpenBot credit-media catalog: empty — no credit-media service.
pub async fn credit_media_catalog(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow credit media catalog")?;
    Ok(json!({"models": []}))
}

/// The OpenBot credit balance: null — no credit-media service.
pub async fn credit_media_credits(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow credit media credits")?;
    Ok(json!({"openbot": Value::Null}))
}

/// The unavailable credit-media models: empty — no credit-media service.
pub async fn credit_media_unavailable(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow credit media unavailable")?;
    Ok(json!({"models": []}))
}

/// The sunra provider flag: false — no sunra service account is signed in.
pub async fn sunra_providers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow sunra providers")?;
    Ok(json!({"sunra": false}))
}

/// The sunra balance: null — no sunra service account is signed in.
pub async fn sunra_credits(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow sunra credits")?;
    Ok(json!({"sunra": Value::Null}))
}

/// The higgsfield provider flag: false — no higgsfield service account.
pub async fn higgsfield_providers(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow higgsfield providers")?;
    Ok(json!({"higgsfield": false}))
}

/// The higgsfield balance: null — no higgsfield service account.
pub async fn higgsfield_credits(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow higgsfield credits")?;
    Ok(json!({"higgsfield": Value::Null}))
}

/// The media service accounts: empty — no service account is signed in.
pub async fn media_service_accounts(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow media service accounts")?;
    Ok(json!({"accounts": []}))
}

/// The media service account balances: empty — no service account.
pub async fn media_service_credits(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "workflow media service credits")?;
    Ok(json!({"accounts": []}))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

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

    async fn create_workflow_with(ctx: &Ctx, title: &str, graph: Value) -> String {
        let frame = rpc(
            ctx,
            "/v1/workflows/create",
            json!({"title": title, "graph": graph}),
        )
        .await;
        let body = result_body(&frame).clone();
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

    #[tokio::test]
    async fn workflow_media_catalogs_are_empty() {
        let dir = scratch("workflow-media-catalog");
        let ctx = ctx_for(&dir);
        for path in [
            "/v1/workflows/media/catalog",
            "/v1/workflows/media/v2/catalog",
            "/v1/workflows/media/credit/catalog",
            "/v1/workflows/media/credit/unavailable",
        ] {
            let frame = rpc(&ctx, path, json!({})).await;
            assert_eq!(result_body(&frame).clone(), json!({"models": []}), "{path}");
        }
        // A non-object body is a 400.
        let frame = rpc(&ctx, "/v1/workflows/media/catalog", json!([])).await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
    }

    #[tokio::test]
    async fn workflow_media_prices_are_null_when_validated() {
        let dir = scratch("workflow-media-price");
        let ctx = ctx_for(&dir);
        let v1 = json!({
            "model": "m1", "kind": "image", "aspect": "16:9",
            "duration": 0, "resolution": null, "transparent": false,
        });
        let frame = rpc(&ctx, "/v1/workflows/media/price", v1).await;
        assert_eq!(result_body(&frame).clone(), json!({"credits": null}));
        let v2 = json!({
            "model": "m1", "kind": "video", "aspect": "21:9",
            "duration": 5, "resolution": "1080p", "transparent": false,
            "options": [{"name": "style", "value": "vivid"}],
        });
        let frame = rpc(&ctx, "/v1/workflows/media/v2/price", v2).await;
        assert_eq!(result_body(&frame).clone(), json!({"credits": null}));
        // v1 does not know the v2-only aspect; bad kind, bad model and a
        // too-long option value are 400s.
        for (path, body) in [
            (
                "/v1/workflows/media/price",
                json!({"model": "m1", "kind": "image", "aspect": "21:9", "duration": 0, "resolution": null, "transparent": false}),
            ),
            (
                "/v1/workflows/media/price",
                json!({"model": "m1", "kind": "audio", "aspect": "16:9", "duration": 0, "resolution": null, "transparent": false}),
            ),
            (
                "/v1/workflows/media/price",
                json!({"model": "bad id!", "kind": "image", "aspect": "16:9", "duration": 0, "resolution": null, "transparent": false}),
            ),
            (
                "/v1/workflows/media/v2/price",
                json!({"model": "m1", "kind": "video", "aspect": "16:9", "duration": 5, "resolution": null, "transparent": false, "options": [{"name": "style", "value": "x".repeat(65)}]}),
            ),
        ] {
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{path}"
            );
        }
    }

    #[tokio::test]
    async fn workflow_media_providers_and_credits_are_empty() {
        let dir = scratch("workflow-media-providers");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "/v1/workflows/media/providers", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"sunra": false}));
        let frame = rpc(&ctx, "/v1/workflows/media/credits", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"sunra": null}));
        let frame = rpc(&ctx, "/v1/workflows/media/higgsfield/providers", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"higgsfield": false}));
        let frame = rpc(&ctx, "/v1/workflows/media/higgsfield/credits", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"higgsfield": null}));
        let frame = rpc(&ctx, "/v1/workflows/media/credit/credits", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"openbot": null}));
        for path in [
            "/v1/workflows/media/service-accounts",
            "/v1/workflows/media/service-credits",
        ] {
            let frame = rpc(&ctx, path, json!({})).await;
            assert_eq!(
                result_body(&frame).clone(),
                json!({"accounts": []}),
                "{path}"
            );
        }
    }

    #[tokio::test]
    async fn workflow_export_refuses_secret_and_never_leaks_it() {
        let dir = scratch("workflow-export-secret");
        let ctx = ctx_for(&dir);
        let secret = "sk-abcdefghij1234567890";
        let graph = json!({
            "nodes": [
                {"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                 "fields": {"prompt": format!("use this key: {secret}")}},
            ],
            "edges": [],
            "strokes": [],
        });
        let id = create_workflow_with(&ctx, "Segredo", graph).await;
        let frame = rpc(&ctx, "/v1/workflows/export", json!({"workflowId": id})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["text"], json!(null));
        assert_eq!(body["assets"], json!([]));
        assert_eq!(body["problem"]["kind"], json!("secret"));
        assert_eq!(
            body["problem"]["fields"],
            json!([{"node": "n1", "step": "llm", "field": "prompt"}])
        );
        assert!(
            !serde_json::to_string(&body).unwrap().contains(secret),
            "the secret must not appear anywhere in the export response"
        );

        // A secret title reports as {node: "", step: "", field: "title"}.
        let id = create_workflow_with(&ctx, &format!("Título {secret}"), graph()).await;
        let frame = rpc(&ctx, "/v1/workflows/export", json!({"workflowId": id})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["text"], json!(null));
        assert_eq!(
            body["problem"]["fields"],
            json!([{"node": "", "step": "", "field": "title"}])
        );
        assert!(!serde_json::to_string(&body).unwrap().contains(secret));

        // A clean graph still exports as the portable file.
        let id = create_workflow(&ctx).await;
        let frame = rpc(&ctx, "/v1/workflows/export", json!({"workflowId": id})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["problem"], json!(null));
        assert_eq!(body["assets"], json!([]));
        let file: Value =
            serde_json::from_str(body["text"].as_str().unwrap()).expect("portable file JSON");
        assert_eq!(file["format"], json!("openbot.workflow"));
        assert_eq!(file["version"], json!(1));
        assert_eq!(file["title"], json!("Manhã"));
        assert_eq!(file["graph"]["nodes"].as_array().unwrap().len(), 2);
    }

    fn encode_source<'a>(
        title: &'a str,
        graph: &'a Value,
        agents: &'a HashMap<String, (String, String)>,
        channels: &'a HashMap<String, String>,
    ) -> WorkflowFileSource<'a> {
        static NO_SAVED_SECRETS: &[String] = &[];
        WorkflowFileSource {
            title,
            graph,
            app_version: env!("CARGO_PKG_VERSION"),
            timezone: "America/Sao_Paulo",
            agents,
            channels,
            saved_secrets: NO_SAVED_SECRETS,
        }
    }

    fn expect_ok_file(source: &WorkflowFileSource) -> Value {
        match encode_workflow_file(source) {
            WorkflowFileExport::Ok { file, .. } => file,
            WorkflowFileExport::Problem(problem) => {
                panic!("expected an ok export, got problem {problem}")
            }
        }
    }

    fn expect_problem(source: &WorkflowFileSource) -> Value {
        match encode_workflow_file(source) {
            WorkflowFileExport::Ok { .. } => panic!("expected a refused export"),
            WorkflowFileExport::Problem(problem) => problem,
        }
    }

    #[test]
    fn portable_encoding_rewrites_refs_and_resolves_timezone() {
        let mut agents = HashMap::new();
        agents.insert(
            "a1".to_string(),
            ("Agent One".to_string(), "The Title".to_string()),
        );
        let mut channels = HashMap::new();
        channels.insert("c1".to_string(), "general".to_string());
        let graph = json!({
            "nodes": [
                {"id": "t1", "kind": "trigger", "at": {"x": 0, "y": 0},
                 "fields": {"trigger": "schedule", "connectionId": "trigger"},
                 "schedule": {"cron": "0 9 * * *"}},
                {"id": "a1n", "kind": "agent", "at": {"x": 100, "y": 0},
                 "fields": {"agentId": "a1", "task": "do it"}},
                {"id": "o1", "kind": "output", "at": {"x": 200, "y": 0},
                 "fields": {"target": "chat-channel", "connectionId": "conn-9", "channelId": "c1"}},
                {"id": "g1", "kind": "agent", "at": {"x": 300, "y": 0},
                 "fields": {"agentId": "ghost"}},
            ],
            "edges": [],
            "strokes": [],
        });
        let file = expect_ok_file(&encode_source("T", &graph, &agents, &channels));
        assert_eq!(file["format"], json!("openbot.workflow"));
        assert_eq!(file["version"], json!(1));
        assert_eq!(file["graphFormat"], json!(1));
        assert_eq!(
            file["references"]["agent-1"],
            json!({"kind": "agent", "name": "Agent One", "title": "The Title"})
        );
        assert_eq!(
            file["references"]["channel-1"],
            json!({"kind": "channel", "name": "general"})
        );
        assert!(file["references"].get("agent-2").is_none());
        let nodes = file["graph"]["nodes"].as_array().unwrap();
        let by_id = |id: &str| {
            nodes
                .iter()
                .find(|node| node["id"] == id)
                .unwrap_or_else(|| panic!("node {id}"))
        };
        assert_eq!(
            by_id("t1")["fields"]["timezone"],
            json!("America/Sao_Paulo")
        );
        assert_eq!(by_id("t1")["fields"]["connectionId"], json!("trigger"));
        assert_eq!(by_id("a1n")["fields"]["agentId"], json!("agent-1"));
        assert_eq!(by_id("o1")["fields"]["connectionId"], json!(""));
        assert_eq!(by_id("o1")["fields"]["channelId"], json!("channel-1"));
        assert_eq!(by_id("g1")["fields"]["agentId"], json!(""));
        assert_eq!(
            file["links"],
            json!([{"node": "o1", "app": "chat-channel"}])
        );
        assert_eq!(file["assets"], json!({}));
    }

    #[test]
    fn portable_encoding_refuses_missing_asset_secret_and_oversize_graph() {
        let agents = HashMap::new();
        let channels = HashMap::new();
        let graph = json!({
            "nodes": [
                {"id": "f1", "kind": "asset", "at": {"x": 0, "y": 0},
                 "fields": {"fileId": "file-9", "stepName": "Clip"}},
            ],
            "edges": [],
            "strokes": [],
        });
        assert_eq!(
            expect_problem(&encode_source("T", &graph, &agents, &channels)),
            json!({"kind": "asset-missing", "node": "f1", "step": "Clip"})
        );

        let graph = json!({
            "nodes": [
                {"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                 "fields": {"prompt": "sk-abcdefghij1234567890"}},
            ],
            "edges": [],
            "strokes": [],
        });
        assert_eq!(
            expect_problem(&encode_source("T", &graph, &agents, &channels)),
            json!({"kind": "secret", "fields": [{"node": "n1", "step": "llm", "field": "prompt"}]})
        );

        let big = "x".repeat(1024 * 1024 + 1);
        let graph = json!({
            "nodes": [
                {"id": "n1", "kind": "note", "at": {"x": 0, "y": 0},
                 "fields": {"text": big}},
            ],
            "edges": [],
            "strokes": [],
        });
        assert_eq!(
            expect_problem(&encode_source("T", &graph, &agents, &channels)),
            json!({"kind": "too-large"})
        );
    }

    #[test]
    fn portable_encoding_final_sweep_refuses_structural_secrets() {
        let agents = HashMap::new();
        let channels = HashMap::new();
        // Object/array field values: `secret_fields` walks only
        // string node fields, and none of these values matches a
        // format rule or a saved form — only the structural sweep
        // over the built file can refuse them.
        let graph_with = |fields: Value| {
            json!({
                "nodes": [
                    {"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                     "fields": fields},
                ],
                "edges": [],
                "strokes": [],
            })
        };
        for fields in [
            // A secret-named key holding a formatless string.
            json!({"config": {"apiKey": "valor-sem-formato"}}),
            // A secret-named {name, value} pair.
            json!({"env": [{"name": "API_KEY", "value": "x"}]}),
            // A secret-named header, object and pair shapes.
            json!({"headers": {"Authorization": "valor-sem-formato"}}),
            json!({"headers": [{"name": "X-Api-Key", "value": "x"}]}),
        ] {
            let graph = graph_with(fields.clone());
            assert_eq!(
                expect_problem(&encode_source("T", &graph, &agents, &channels)),
                json!({"kind": "secret",
                       "fields": [{"node": "", "step": "", "field": "file"}]}),
                "{fields}"
            );
        }

        // No false positive: a numeric token limit, empty secret
        // values, an empty pair value and a plain header export.
        let graph = graph_with(json!({
            "tokenLimit": 4096,
            "apiKey": "",
            "key": "",
            "headers": {"Content-Type": "application/json"},
            "env": [
                {"name": "API_KEY", "value": ""},
                {"name": "REGION", "value": "eu-west-1"},
            ],
        }));
        let file = expect_ok_file(&encode_source("T", &graph, &agents, &channels));
        assert_eq!(
            file["graph"]["nodes"][0]["fields"]["tokenLimit"],
            json!(4096)
        );
    }

    #[test]
    fn portable_encoding_reports_graph_format() {
        let agents = HashMap::new();
        let channels = HashMap::new();
        let graph = json!({
            "nodes": [
                {"id": "o1", "kind": "output", "at": {"x": 0, "y": 0},
                 "fields": {"message": "hi"}},
            ],
            "edges": [],
            "strokes": [],
        });
        assert_eq!(
            expect_ok_file(&encode_source("T", &graph, &agents, &channels))["graphFormat"],
            json!(2)
        );
        let graph = json!({
            "nodes": [
                {"id": "a1", "kind": "asset", "at": {"x": 0, "y": 0},
                 "fields": {"media": "video"}},
            ],
            "edges": [],
            "strokes": [],
        });
        assert_eq!(
            expect_ok_file(&encode_source("T", &graph, &agents, &channels))["graphFormat"],
            json!(4)
        );
        let graph = json!({
            "nodes": [
                {"id": "t1", "kind": "trigger", "at": {"x": 0, "y": 0},
                 "fields": {"trigger": "message"}},
                {"id": "c1", "kind": "condition", "at": {"x": 100, "y": 0},
                 "fields": {"check": "text = \"hi\""}},
            ],
            "edges": [{"id": "e1", "from": "t1", "to": "c1", "type": "text"}],
            "strokes": [],
        });
        assert_eq!(
            expect_ok_file(&encode_source("T", &graph, &agents, &channels))["graphFormat"],
            json!(3)
        );
    }

    #[test]
    fn secret_detection_matches_bun_key_formats() {
        let cases: Vec<(String, bool)> = vec![
            ("sk-abcdefghij1234567890".to_string(), true),
            ("ghp_abcdefghij1234567890".to_string(), true),
            ("AKIAIOSFODNN7EXAMPLE".to_string(), true),
            ("xoxb-123456789012-abcdefghij".to_string(), true),
            ("Bearer abcdefghij1234567890".to_string(), true),
            ("eyJhYmNkZWZnaA.eyJhYmNkZWZnaA.signature".to_string(), true),
            (
                "-----BEGIN PRIVATE KEY-----\nabcdefghijklmnop\n-----END PRIVATE KEY-----"
                    .to_string(),
                true,
            ),
            ("apiKey: hunter2".to_string(), true),
            ("token=abc12345".to_string(), true),
            ("{\"apiKey\": \"hunter2\"}".to_string(), true),
            (
                "{\"name\": \"apiKey\", \"value\": \"hunter2\"}".to_string(),
                true,
            ),
            ("use {\"key\": \"value\"} here".to_string(), true),
            ("{\"hello\"}".to_string(), true),
            (
                "https://hooks.slack.com/services/T000/B000/XXX".to_string(),
                true,
            ),
            ("https://example.com/?key=abcdefgh1".to_string(), true),
            ("postgresql://user:hunter2@host/db".to_string(), true),
            ("GOCSPX-abcdefghij1234567890".to_string(), true),
            ("ya29.a0AfH6SMBabcdefghij12".to_string(), true),
            ("1//0abcdefghij1234567890".to_string(), true),
            ("cookie: session=abc123".to_string(), true),
            ("Authorization: Basic dXNlcjpwYXNz".to_string(), true),
            ("whsec_abcdefgh".to_string(), true),
            (format!("AIza{}", "A".repeat(30)), true),
            (format!("npm_{}", "a".repeat(30)), true),
            (format!("123456:{}", "A".repeat(35)), true),
            ("{\"a\": 1}".to_string(), false),
            ("note: {\"a\": 1} end".to_string(), false),
            ("plain prompt without secrets".to_string(), false),
            ("contact me at deivi@example.com".to_string(), false),
            ("the token is expired".to_string(), false),
            ("my password is hunter2".to_string(), false),
            ("password".to_string(), false),
            ("https://example.com/?key=abcdefgh".to_string(), false),
            (format!("12345:{}", "A".repeat(35)), false),
        ];
        for (text, expected) in cases {
            assert_eq!(has_secret(&text, &[]), expected, "has_secret({text:?})");
        }
    }

    #[test]
    fn export_refuses_saved_secret_without_recognisable_format() {
        let dir = scratch("workflow-export-saved-secret");
        let ctx = ctx_for(&dir);
        // No known key prefix, no credential label: the format rules
        // alone would let this saved provider key through.
        let secret = "zebra lantern@42quiet";
        assert!(!has_secret(secret, &[]), "no format rule matches it");
        let config_path = dir.join("opencode.json");
        std::fs::write(
            &config_path,
            json!({
                "provider": {
                    "custom-1": {"options": {
                        "apiKey": secret,
                        "headers": {"X-Custom": "header-value-98765"},
                    }},
                    "shorty": {"options": {"apiKey": "abc123"}},
                },
                "mcp": {
                    "srv": {
                        "env": [
                            {"key": "MY_API_TOKEN", "value": "tok\"en-value-123"},
                            {"key": "REGION", "value": "eu-west-1-visible"},
                        ],
                        "headers": {
                            "Authorization": "mcp-header-value-55",
                            "X-Region": "region-header-visible",
                        },
                    },
                },
            })
            .to_string(),
        )
        .unwrap();
        settings::save(
            &ctx,
            PROVIDER_ENVIRONMENT_SECTION,
            &json!({"providers": {"claude": [
                {"name": "PRIVATE_THING", "sensitive": true, "value": "env-secret-value-77"},
                {"name": "PUBLIC_THING", "sensitive": false, "value": "plain-visible-value"},
            ]}}),
        )
        .expect("seed provider-environment");

        let forms = saved_secret_forms_from(&ctx, &config_path).expect("collect saved secrets");
        for expected in [
            secret,
            "zebra%20lantern%4042quiet",
            "zebra+lantern%4042quiet",
            "header-value-98765",
            "tok\"en-value-123",
            "tok\\\"en-value-123",
            "mcp-header-value-55",
            "env-secret-value-77",
        ] {
            assert!(
                forms.iter().any(|form| form == expected),
                "collected forms hold {expected:?}"
            );
        }
        for absent in [
            "abc123",
            "eu-west-1-visible",
            "region-header-visible",
            "plain-visible-value",
        ] {
            assert!(
                !forms.iter().any(|form| form == absent),
                "short or non-secret value {absent:?} is not collected"
            );
        }

        let agents = HashMap::new();
        let channels = HashMap::new();
        let prompt_graph = |prompt: String| {
            json!({
                "nodes": [
                    {"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                     "fields": {"prompt": prompt}},
                ],
                "edges": [],
                "strokes": [],
            })
        };

        // The saved key in a field refuses the export, without the
        // value appearing anywhere in the problem.
        let graph = prompt_graph(format!("lembrete: {secret} fim"));
        let mut source = encode_source("T", &graph, &agents, &channels);
        source.saved_secrets = &forms;
        let problem = expect_problem(&source);
        assert_eq!(
            problem,
            json!({"kind": "secret", "fields": [{"node": "n1", "step": "llm", "field": "prompt"}]})
        );
        assert!(
            !problem.to_string().contains(secret),
            "the saved secret must not leak into the problem"
        );

        // A clean graph, a short saved key and a non-secret MCP pair
        // value all still export.
        for prompt in [
            "resumo da manhã".to_string(),
            "codigo abc123 aqui".to_string(),
            "regiao eu-west-1-visible".to_string(),
        ] {
            let graph = prompt_graph(prompt);
            let mut source = encode_source("T", &graph, &agents, &channels);
            source.saved_secrets = &forms;
            expect_ok_file(&source);
        }

        // A secret removed from the config stops refusing: collection
        // reads the store as it is at export time.
        std::fs::write(&config_path, "{}").unwrap();
        let forms = saved_secret_forms_from(&ctx, &config_path).expect("collect saved secrets");
        assert!(!forms.iter().any(|form| form == secret));
        let graph = prompt_graph(format!("lembrete: {secret} fim"));
        let mut source = encode_source("T", &graph, &agents, &channels);
        source.saved_secrets = &forms;
        expect_ok_file(&source);
    }

    #[test]
    fn export_refuses_short_saved_proxy_password() {
        let dir = scratch("workflow-export-proxy-password");
        let ctx = ctx_for(&dir);
        settings::save(
            &ctx,
            BROWSER_PROXY_PASSWORDS_SECTION,
            &json!({"proxy-1": "x9q"}),
        )
        .expect("seed browser-proxy-passwords");
        // A corrupt opencode config fails closed: collection errors
        // instead of degrading to the format rules. An absent config
        // is fine and the settings stores still collect.
        let config_path = dir.join("opencode.json");
        std::fs::write(&config_path, "{ not json").unwrap();
        let error = saved_secret_forms_from(&ctx, &config_path)
            .expect_err("a corrupt opencode config refuses collection");
        assert!(error.contains("opencode config unreadable"), "{error}");
        std::fs::remove_file(&config_path).unwrap();
        let forms = saved_secret_forms_from(&ctx, &config_path)
            .expect("an absent opencode config collects from settings");
        assert!(
            forms.iter().any(|form| form == "x9q"),
            "a short proxy password is collected (allowShort)"
        );

        let agents = HashMap::new();
        let channels = HashMap::new();
        let graph = json!({
            "nodes": [
                {"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                 "fields": {"prompt": "codigo x9q aqui"}},
            ],
            "edges": [],
            "strokes": [],
        });
        let mut source = encode_source("T", &graph, &agents, &channels);
        source.saved_secrets = &forms;
        let problem = expect_problem(&source);
        assert_eq!(problem["kind"], json!("secret"));
        assert!(!problem.to_string().contains("x9q"));

        let graph = json!({
            "nodes": [
                {"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                 "fields": {"prompt": "resumo da manhã"}},
            ],
            "edges": [],
            "strokes": [],
        });
        let mut source = encode_source("T", &graph, &agents, &channels);
        source.saved_secrets = &forms;
        expect_ok_file(&source);
    }

    #[test]
    fn export_sweeps_the_whole_file_for_secrets() {
        // A saved secret with no recognisable format, hidden where
        // `secret_fields` never looks: a nested object field value,
        // an edge label, a stroke, an extra graph key, an object
        // key, and the host-built `references`. Every one refuses,
        // and the problem never carries the value.
        let secret = "zebra lantern@42quiet";
        let mut forms: Vec<String> = Vec::new();
        push_secret_forms(&mut forms, secret, false);
        let agents = HashMap::new();
        let channels = HashMap::new();
        let base_node = json!({"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                               "fields": {"prompt": "resumo"}});
        let graphs = [
            // fields.config as a nested object.
            json!({"nodes": [{"id": "n1", "kind": "llm", "at": {"x": 0, "y": 0},
                              "fields": {"config": {"nested": [secret]}}}],
                   "edges": [], "strokes": []}),
            // An edge label.
            json!({"nodes": [base_node.clone()],
                   "edges": [{"id": "e1", "from": "n1", "to": "n1",
                              "label": format!("usa {secret}")}],
                   "strokes": []}),
            // A stroke and an extra top-level graph key.
            json!({"nodes": [base_node.clone()], "edges": [],
                   "strokes": [{"points": [], "note": secret}],
                   "extra": {"deep": secret}}),
            // The secret as an object key.
            json!({"nodes": [base_node.clone()], "edges": [], "strokes": [],
                   "extra": {secret: "x"}}),
        ];
        for graph in &graphs {
            let mut source = encode_source("T", graph, &agents, &channels);
            source.saved_secrets = &forms;
            let problem = expect_problem(&source);
            assert_eq!(
                problem,
                json!({"kind": "secret",
                       "fields": [{"node": "", "step": "", "field": "file"}]})
            );
            assert!(
                !problem.to_string().contains(secret),
                "the saved secret must not leak into the problem"
            );
        }

        // A format-rule secret in an edge label refuses with no
        // saved forms at all.
        let graph = json!({"nodes": [base_node.clone()],
                           "edges": [{"id": "e1", "from": "n1", "to": "n1",
                                      "label": "sk-abcdefghij1234567890"}],
                           "strokes": []});
        assert_eq!(
            expect_problem(&encode_source("T", &graph, &agents, &channels))["kind"],
            json!("secret")
        );

        // The secret in a reference: the agent name the host
        // resolves into `references` is swept too.
        let mut agents = HashMap::new();
        agents.insert("a1".to_string(), (format!("Agent {secret}"), String::new()));
        let graph = json!({"nodes": [{"id": "n1", "kind": "agent",
                                      "at": {"x": 0, "y": 0},
                                      "fields": {"agentId": "a1"}}],
                           "edges": [], "strokes": []});
        let mut source = encode_source("T", &graph, &agents, &channels);
        source.saved_secrets = &forms;
        let problem = expect_problem(&source);
        assert_eq!(problem["kind"], json!("secret"));
        assert!(!problem.to_string().contains(secret));

        // A clean graph with nested fields, labels and strokes
        // still exports.
        let graph = json!({"nodes": [{"id": "n1", "kind": "llm",
                                      "at": {"x": 0, "y": 0},
                                      "fields": {"prompt": "resumo da manhã",
                                                 "config": {"model": "x",
                                                            "tags": ["a"]}}}],
                           "edges": [{"id": "e1", "from": "n1", "to": "n1",
                                      "label": "depois"}],
                           "strokes": [{"points": [{"x": 1, "y": 2}]}]});
        let mut source = encode_source("T", &graph, &agents, &channels);
        source.saved_secrets = &forms;
        expect_ok_file(&source);
    }

    #[test]
    fn saved_secret_forms_cover_lowercase_and_form_encodings() {
        let mut forms: Vec<String> = Vec::new();
        push_secret_forms(&mut forms, "segredo/com espaço", false);
        for expected in [
            "segredo/com espaço",
            "segredo%2Fcom%20espa%C3%A7o",
            "segredo%2fcom%20espa%c3%a7o",
            "segredo%2Fcom+espa%C3%A7o",
            "segredo%2fcom+espa%c3%a7o",
        ] {
            assert!(
                forms.iter().any(|form| form == expected),
                "collected forms hold {expected:?}: {forms:?}"
            );
        }
        // And the encoded spellings refuse an export.
        let agents = HashMap::new();
        let channels = HashMap::new();
        for prompt in [
            "link segredo%2fcom%20espa%c3%a7o fim",
            "form segredo%2Fcom+espa%C3%A7o fim",
        ] {
            let graph = json!({"nodes": [{"id": "n1", "kind": "llm",
                                          "at": {"x": 0, "y": 0},
                                          "fields": {"prompt": prompt}}],
                               "edges": [], "strokes": []});
            let mut source = encode_source("T", &graph, &agents, &channels);
            source.saved_secrets = &forms;
            assert_eq!(expect_problem(&source)["kind"], json!("secret"));
        }
    }

    #[test]
    fn corrupt_settings_section_refuses_collection_absent_is_fine() {
        let dir = scratch("workflow-export-corrupt-settings");
        let ctx = ctx_for(&dir);
        let config_path = dir.join("opencode.json");
        // Everything absent: collection succeeds with no forms.
        assert_eq!(
            saved_secret_forms_from(&ctx, &config_path).expect("absent stores collect cleanly"),
            Vec::<String>::new()
        );
        // A present-but-corrupt section refuses, naming the store.
        let settings_dir = dir.join("settings");
        std::fs::create_dir_all(&settings_dir).unwrap();
        std::fs::write(
            settings_dir.join(format!("{PROVIDER_ENVIRONMENT_SECTION}.json")),
            "{ not json",
        )
        .unwrap();
        let error = saved_secret_forms_from(&ctx, &config_path)
            .expect_err("a corrupt provider-environment section refuses");
        assert!(error.contains(PROVIDER_ENVIRONMENT_SECTION), "{error}");
        std::fs::remove_file(settings_dir.join(format!("{PROVIDER_ENVIRONMENT_SECTION}.json")))
            .unwrap();
        std::fs::write(
            settings_dir.join(format!("{BROWSER_PROXY_PASSWORDS_SECTION}.json")),
            "[1, 2]",
        )
        .unwrap();
        let error = saved_secret_forms_from(&ctx, &config_path)
            .expect_err("a non-object proxy-passwords section refuses");
        assert!(error.contains(BROWSER_PROXY_PASSWORDS_SECTION), "{error}");
    }

    #[tokio::test]
    async fn workflow_run_requests_validate_then_refuse_honestly() {
        let dir = scratch("workflow-run-validate");
        let ctx = ctx_for(&dir);
        let id = create_workflow(&ctx).await;
        // A real workflow and node: validated, then an honest 400
        // naming the step kinds — and no run record is created.
        let frame = rpc(
            &ctx,
            "/v1/workflows/start-run",
            json!({"workflowId": id, "requestId": "req-1"}),
        )
        .await;
        assert_eq!(
            error_code(&frame),
            (&json!("invalid_request"), &json!(400)),
            "{frame}"
        );
        let message = frame["error"]["message"].as_str().unwrap_or_default();
        assert!(message.contains("no run was started"), "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/workflows/runs",
            json!({"workflowId": id, "limit": 10}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"runs": [], "soloSteps": [], "nextBefore": null}),
            "a refused run must not leave a fake run record: {frame}"
        );
        // Unknown workflow / node are 404s, malformed ids are 400s:
        // the refusal never masks a request that names nothing real.
        let frame = rpc(
            &ctx,
            "/v1/workflows/start-run",
            json!({"workflowId": "no-such-workflow", "requestId": "req-1"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("not_found"), &json!(404)));
        let frame = rpc(
            &ctx,
            "/v1/workflows/run-step",
            json!({"workflowId": id, "nodeId": "no-such-node", "requestId": "req-1"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("not_found"), &json!(404)));
        let frame = rpc(&ctx, "/v1/workflows/start-run", json!({"workflowId": id})).await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
        let frame = rpc(
            &ctx,
            "/v1/workflows/decide",
            json!({"stepId": "s1", "approved": "yes"}),
        )
        .await;
        assert_eq!(error_code(&frame), (&json!("invalid_request"), &json!(400)));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
