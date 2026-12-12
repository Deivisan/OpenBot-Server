//! Routine flows canvas — `routine-flows-v1` (canvas, positions, links).
//!
//! Wire shapes follow the codecs in
//! `packages/contracts/src/team-protocol/routine-flows-v1.ts`:
//! `RoutineFlowCanvas` `{agentId, routines[], links[], positions[],
//! placedAgentIds[]}` (routines carry `routine`, `recentRuns`,
//! `upcomingRuns` and `steps`), `RoutineFlowLink` `{id, routineId,
//! fromAgentId, toAgentId, instruction, createdAt}` and
//! `RoutineFlowPosition` `{nodeKey, x, y}`.
//!
//! Persistence is lazy: `projection_routine_flow_positions` and
//! `projection_routine_flow_links` are created with `IF NOT EXISTS` in
//! the same database the routines/task projections use (`db_path`),
//! through the same `sqlite3` helpers, with no migration framework. The
//! canvas also reads the app's own projections (`projection_agent_routines`,
//! `projection_routine_triggers`, `projection_routine_runs`) and the
//! optional `routine_flow_steps` table when the app/Bun host created it.
//!
//! A flow belongs to one routine: its own agent starts it and each link
//! hands that agent's answer to the next one. `connect` therefore
//! validates the same graph rules as the Bun host (no self-link, no link
//! back into the owner, the source must already be on the flow path, no
//! duplicate pair, no cycle, at most 50 links per routine).
//!
//! Module of the `openbot-features-a` crate; it reuses the dispatch helpers
//! (`sqlite_json_rows`, `sqlite_exec`, `sql_lit`, ...).

use std::collections::{HashMap, HashSet};

use chrono::{SecondsFormat, Utc};

use openbot_core::threads::{body_id, require_agent};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `ROUTINE_FLOW_STEP_TEXT_LIMIT` in the codec.
const STEP_TEXT_LIMIT: usize = 4_000;
/// `INPUT_LIMITS.routineInstruction` in the app contract.
const INSTRUCTION_LIMIT: usize = 100_000;
/// `INPUT_LIMITS.routineFlowLinks`: links per routine.
const LINK_LIMIT: usize = 50;
/// Recent runs per routine on the canvas.
const RECENT_RUNS_LIMIT: usize = 10;
/// `canvas.routines` limit and run/step/list caps of the codec.
const ROUTINES_LIMIT: usize = 1_000;
const STEPS_LIMIT: usize = 1_000;
const UPCOMING_LIMIT: usize = 400;
const POSITIONS_LIMIT: usize = 10_000;
/// `ROUTINE_FLOW_MAX_COORDINATE` (also `coordinate` in the codec).
const COORDINATE_LIMIT: f64 = 1_000_000.0;
/// How far ahead `upcomingRuns` looks.
const UPCOMING_WINDOW_DAYS: i64 = 7;
/// The run statuses the codec accepts.
const RUN_STATUSES: &[&str] = &[
    "queued",
    "running",
    "needs-attention",
    "succeeded",
    "failed",
    "interrupted",
    "cancelled",
];
/// The step statuses the codec accepts.
const STEP_STATUSES: &[&str] = &["running", "succeeded", "failed", "skipped", "cancelled"];

/// The two projection tables of this surface, created lazily. Best-effort:
/// a failed create surfaces as a host error from the caller's next step.
const FLOWS_SCHEMA_SQL: &str = "\
    CREATE TABLE IF NOT EXISTS projection_routine_flow_positions (\
    canvas_agent_id TEXT NOT NULL, \
    node_key TEXT NOT NULL, \
    x REAL NOT NULL, \
    y REAL NOT NULL, \
    updated_at TEXT NOT NULL, \
    PRIMARY KEY(canvas_agent_id, node_key)\
    );\
    CREATE TABLE IF NOT EXISTS projection_routine_flow_links (\
    link_id TEXT PRIMARY KEY, \
    routine_id TEXT NOT NULL, \
    from_agent_id TEXT NOT NULL, \
    to_agent_id TEXT NOT NULL, \
    instruction TEXT NOT NULL DEFAULT '', \
    created_at TEXT NOT NULL\
    );";

async fn ensure_flows_tables(ctx: &Ctx) -> Result<(), RpcError> {
    if sqlite_exec(ctx, FLOWS_SCHEMA_SQL).await.is_err() {
        eprintln!("rpc: routine flows tables create failed");
        return Err(RpcError::host_error("cannot open the routine flows tables"));
    }
    Ok(())
}

/// A `node_key` is `agent:<id>` or `routine:<id>` (the codec regex
/// `^(agent|routine):[^:]{1,128}$`). Returns the kind and the id.
fn parse_node_key(value: &str) -> Option<(&str, &str)> {
    let (kind, id) = value.split_once(':')?;
    if !matches!(kind, "agent" | "routine") {
        return None;
    }
    if id.is_empty() || id.contains(':') || !utf16_len_ok(id, 128) {
        return None;
    }
    Some((kind, id))
}

fn body_node_key(body: &Value) -> Result<String, RpcError> {
    body.get("nodeKey")
        .and_then(Value::as_str)
        .filter(|value| parse_node_key(value).is_some())
        .map(str::to_string)
        .ok_or_else(|| invalid_request("nodeKey is invalid"))
}

fn body_coordinate(body: &Value, key: &str) -> Result<f64, RpcError> {
    body.get(key)
        .and_then(Value::as_f64)
        .filter(|value| value.is_finite() && value.abs() <= COORDINATE_LIMIT)
        .ok_or_else(|| invalid_request(&format!("{key} is invalid")))
}

fn instruction_value(value: &Value) -> Result<String, RpcError> {
    let text = value
        .as_str()
        .ok_or_else(|| invalid_request("instruction is required"))?;
    if !utf16_len_ok(text, INSTRUCTION_LIMIT) {
        return Err(invalid_request("instruction is too long"));
    }
    Ok(text.trim().to_string())
}

/// Optional `instruction` of `connect`: absent/null is the empty one.
fn body_instruction_optional(body: &Value) -> Result<String, RpcError> {
    match body.get("instruction") {
        None | Some(Value::Null) => Ok(String::new()),
        Some(value) => instruction_value(value),
    }
}

fn body_instruction(body: &Value) -> Result<String, RpcError> {
    match body.get("instruction") {
        Some(value) => instruction_value(value),
        None => Err(invalid_request("instruction is required")),
    }
}

fn optional_text(row: &Value, key: &str) -> Value {
    row.get(key)
        .and_then(Value::as_str)
        .map(|value| json!(truncate_utf16(value, STEP_TEXT_LIMIT)))
        .unwrap_or(Value::Null)
}

fn optional_identifier(row: &Value, key: &str) -> Value {
    row.get(key)
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(|value| json!(value))
        .unwrap_or(Value::Null)
}

/// One `projection_routine_flow_links` row as the wire `RoutineFlowLink`.
fn link_value(row: &Value) -> Option<Value> {
    let id = row.get("link_id").and_then(Value::as_str)?;
    if !is_identifier(id) {
        return None;
    }
    Some(json!({
        "id": id,
        "routineId": row.get("routine_id").and_then(Value::as_str).unwrap_or_default(),
        "fromAgentId": row.get("from_agent_id").and_then(Value::as_str).unwrap_or_default(),
        "toAgentId": row.get("to_agent_id").and_then(Value::as_str).unwrap_or_default(),
        "instruction": truncate_utf16(
            row.get("instruction").and_then(Value::as_str).unwrap_or(""),
            INSTRUCTION_LIMIT,
        ),
        "createdAt": truncate_utf16(
            row.get("created_at").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
    }))
}

/// One `projection_routine_runs` row as the canvas `RoutineRun`, with
/// exactly the codec's fields.
fn flow_run_value(row: &Value) -> Option<Value> {
    let id = row.get("run_id").and_then(Value::as_str)?;
    if !is_identifier(id) {
        return None;
    }
    let kind = if row.get("run_kind").and_then(Value::as_str) == Some("scheduled") {
        "scheduled"
    } else {
        "manual"
    };
    let status = row
        .get("status")
        .and_then(Value::as_str)
        .filter(|value| RUN_STATUSES.contains(value))
        .unwrap_or("failed");
    Some(json!({
        "id": id,
        "routineId": row.get("routine_id").and_then(Value::as_str).unwrap_or_default(),
        "triggerId": optional_identifier(row, "trigger_id"),
        "kind": kind,
        "scheduledFor": truncate_utf16(
            row.get("scheduled_for").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
        "routineName": truncate_utf16(
            row.get("routine_name").and_then(Value::as_str).unwrap_or(""),
            256,
        ),
        "instruction": truncate_utf16(
            row.get("instruction").and_then(Value::as_str).unwrap_or(""),
            INSTRUCTION_LIMIT,
        ),
        "status": status,
        "error": optional_text(row, "error"),
        "createdAt": truncate_utf16(
            row.get("created_at").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
        "updatedAt": truncate_utf16(
            row.get("updated_at").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
        "agentId": row.get("agent_id").and_then(Value::as_str).unwrap_or_default(),
        "deliveryId": optional_identifier(row, "delivery_id"),
    }))
}

/// One `routine_flow_steps` row (written by the app/Bun host) as the
/// canvas `RoutineFlowStep`.
fn flow_step_value(row: &Value) -> Option<Value> {
    let id = row.get("step_id").and_then(Value::as_str)?;
    if !is_identifier(id) {
        return None;
    }
    let status = row
        .get("status")
        .and_then(Value::as_str)
        .filter(|value| STEP_STATUSES.contains(value))
        .unwrap_or("failed");
    Some(json!({
        "id": id,
        "runId": row.get("run_id").and_then(Value::as_str).unwrap_or_default(),
        "agentId": row.get("agent_id").and_then(Value::as_str).unwrap_or_default(),
        "deliveryId": optional_identifier(row, "delivery_id"),
        "input": truncate_utf16(
            row.get("input").and_then(Value::as_str).unwrap_or(""),
            STEP_TEXT_LIMIT,
        ),
        "output": optional_text(row, "output"),
        "status": status,
        "error": optional_text(row, "error"),
        "createdAt": truncate_utf16(
            row.get("created_at").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
        "updatedAt": truncate_utf16(
            row.get("updated_at").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
    }))
}

/// `RoutineFlowRoutineInfo` from a joined routines/triggers row, or
/// `None` when the schedule cannot be projected.
fn routine_info(row: &Value) -> Option<Value> {
    let id = row.get("routine_id").and_then(Value::as_str)?;
    let agent_id = row.get("agent_id").and_then(Value::as_str)?;
    if !is_identifier(id) || !is_identifier(agent_id) {
        return None;
    }
    let schedule: Value = row
        .get("schedule_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())?;
    schedule.get("kind").and_then(Value::as_str)?;
    let mut routine = json!({
        "id": id,
        "agentId": agent_id,
        "name": truncate_utf16(row.get("name").and_then(Value::as_str).unwrap_or(""), 256),
        "instruction": truncate_utf16(
            row.get("instruction").and_then(Value::as_str).unwrap_or(""),
            INSTRUCTION_LIMIT,
        ),
        "active": row.get("active").and_then(Value::as_i64).unwrap_or(0) != 0,
        "timezone": truncate_utf16(
            row.get("timezone").and_then(Value::as_str).unwrap_or(""),
            128,
        ),
        "trigger": {"kind": "schedule", "schedule": schedule},
        "createdAt": truncate_utf16(
            row.get("created_at").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
        "updatedAt": truncate_utf16(
            row.get("updated_at").and_then(Value::as_str).unwrap_or(""),
            64,
        ),
    });
    if let Some(map) = routine.as_object_mut() {
        if let Some(policy) = row
            .get("limit_policy")
            .and_then(Value::as_str)
            .filter(|value| matches!(*value, "wait" | "skip"))
        {
            map.insert("limitPolicy".to_string(), json!(policy));
        }
    }
    Some(routine)
}

/// Next occurrences of an active routine within the window, up to the
/// codec cap, in the routine's own timezone. An occurrence that fell
/// due while the host was off is only upcoming when the routine's
/// missed policy is `run-once` (it fires once when the host returns,
/// collapsed to the newest missed occurrence); with `skip` it is
/// recorded as missed and never fires late, so it is not listed.
fn upcoming_runs(
    schedule: &Value,
    timezone: &str,
    missed_policy: Option<&str>,
    next_run_at: Option<&str>,
) -> Vec<Value> {
    let now = Utc::now();
    let end = now + chrono::Duration::days(UPCOMING_WINDOW_DAYS);
    let mut times = Vec::new();
    let mut cursor = now;
    let overdue = (missed_policy == Some("run-once"))
        .then_some(next_run_at)
        .flatten()
        .and_then(|text| chrono::DateTime::parse_from_rfc3339(text).ok())
        .map(|value| value.with_timezone(&Utc))
        .filter(|due| *due <= now)
        .and_then(|due| {
            openbot_core::routines::collapse_missed_occurrences(schedule, timezone, due, now).ok()
        });
    if let Some((scheduled_for, _)) = overdue {
        times.push(json!(
            scheduled_for.to_rfc3339_opts(SecondsFormat::Millis, true)
        ));
        cursor = scheduled_for;
    }
    while times.len() < UPCOMING_LIMIT {
        match openbot_core::routines::next_occurrence(schedule, timezone, cursor) {
            Ok(next) if next < end => {
                times.push(json!(next.to_rfc3339_opts(SecondsFormat::Millis, true)));
                cursor = next;
            }
            _ => break,
        }
    }
    times
}

/// The agent ids of one list of links (used both for the canvas routine
/// scope and for the change event).
fn link_agents(links: &[(String, String)]) -> HashSet<String> {
    links
        .iter()
        .flat_map(|(from, to)| [from.clone(), to.clone()])
        .collect()
}

fn reached_agents(owner: &str, links: &[(String, String)]) -> HashSet<String> {
    let mut reachable = HashSet::from([owner.to_string()]);
    let mut queue = vec![owner.to_string()];
    while let Some(current) = queue.pop() {
        for (from, to) in links {
            if *from == current && reachable.insert(to.clone()) {
                queue.push(to.clone());
            }
        }
    }
    reachable
}

fn reaches(links: &[(String, String)], start: &str, target: &str) -> bool {
    let mut seen = HashSet::new();
    let mut queue = vec![start.to_string()];
    while let Some(next) = queue.pop() {
        if next == target {
            return true;
        }
        if !seen.insert(next.clone()) {
            continue;
        }
        for (from, to) in links {
            if *from == next {
                queue.push(to.clone());
            }
        }
    }
    false
}

/// `routineFlowConnectProblem` of the Bun host: the reason a new link is
/// refused, or `None` when the pair is legal.
fn connect_problem(
    owner: &str,
    links: &[(String, String)],
    from_agent_id: &str,
    to_agent_id: &str,
) -> Option<&'static str> {
    if from_agent_id == to_agent_id {
        return Some("a flow cannot hand work to the same agent");
    }
    if to_agent_id == owner {
        return Some("a flow cannot hand work back to the routine's own agent");
    }
    if !reached_agents(owner, links).contains(from_agent_id) {
        return Some("that agent is not on the flow yet");
    }
    if links
        .iter()
        .any(|(from, to)| from == from_agent_id && to == to_agent_id)
    {
        return Some("that handoff already exists");
    }
    if reaches(links, to_agent_id, from_agent_id) {
        return Some("that handoff would close a cycle");
    }
    None
}

/// Owner agent of a routine, or `None` when it does not exist (or the
/// routines projection is absent).
async fn routine_owner(ctx: &Ctx, routine_id: &str) -> Option<String> {
    sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_id FROM projection_agent_routines \
             WHERE routine_id = {} LIMIT 1;",
            sql_lit(routine_id)
        ),
    )
    .await
    .ok()
    .and_then(|rows| {
        rows.first()
            .and_then(|row| row.get("agent_id"))
            .and_then(Value::as_str)
            .map(str::to_string)
    })
}

/// `(from_agent_id, to_agent_id)` pairs of one routine's links.
async fn link_edges(ctx: &Ctx, routine_id: &str) -> Result<Vec<(String, String)>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT from_agent_id, to_agent_id FROM projection_routine_flow_links \
             WHERE routine_id = {} ORDER BY created_at, link_id;",
            sql_lit(routine_id)
        ),
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| {
            let from = row.get("from_agent_id").and_then(Value::as_str)?;
            let to = row.get("to_agent_id").and_then(Value::as_str)?;
            Some((from.to_string(), to.to_string()))
        })
        .collect())
}

async fn load_link_row(ctx: &Ctx, link_id: &str) -> Result<Value, RpcError> {
    sqlite_json_rows(
        ctx,
        &format!(
            "SELECT link_id, routine_id, from_agent_id, to_agent_id, instruction, created_at \
             FROM projection_routine_flow_links WHERE link_id = {} LIMIT 1;",
            sql_lit(link_id)
        ),
    )
    .await?
    .into_iter()
    .next()
    .filter(|row| {
        row.get("link_id")
            .and_then(Value::as_str)
            .is_some_and(is_identifier)
    })
    .ok_or_else(|| RpcError::new("not_found", "link not found", 404))
}

/// Emits `routine-flows-changed` for each affected agent (one frame per
/// agent, deduplicated). Best-effort: no events channel (tests, local
/// CLI) simply skips the frames.
async fn emit_flows_changed(ctx: &Ctx, agents: &[String]) {
    let Some(events) = ctx.events.as_ref() else {
        return;
    };
    let mut seen = HashSet::new();
    for agent_id in agents {
        if agent_id.is_empty() || !seen.insert(agent_id.as_str()) {
            continue;
        }
        let _ = emit_event(
            events,
            json!({"type": "routine-flows-changed", "agentId": agent_id}),
        )
        .await;
    }
}

/// Agents that must see a change to one routine: its owner plus every
/// agent already linked into or out of the flow.
async fn flow_agents(ctx: &Ctx, routine_id: &str, owner: &str) -> Vec<String> {
    let mut agents = Vec::new();
    if !owner.is_empty() {
        agents.push(owner.to_string());
    }
    if let Ok(edges) = link_edges(ctx, routine_id).await {
        agents.extend(link_agents(&edges));
    }
    agents
}

/// Loads the routines projected on one agent's canvas: its own routines
/// plus the routines whose links touch it.
async fn canvas_routine_rows(ctx: &Ctx, agent_id: &str) -> Vec<Value> {
    let own = format!(
        "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                r.created_at, r.updated_at, r.limit_policy, r.missed_policy, t.schedule_json, t.next_run_at \
         FROM projection_agent_routines r \
         LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
         WHERE r.agent_id = {agent} \
         ORDER BY r.created_at DESC, r.routine_id DESC LIMIT {limit};",
        agent = sql_lit(agent_id),
        limit = ROUTINES_LIMIT,
    );
    let mut rows = sqlite_json_rows(ctx, &own).await.unwrap_or_default();
    let mut seen: HashSet<String> = rows
        .iter()
        .filter_map(|row| {
            row.get("routine_id")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .collect();
    let touching = format!(
        "SELECT DISTINCT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                r.created_at, r.updated_at, r.limit_policy, r.missed_policy, t.schedule_json, t.next_run_at \
         FROM projection_routine_flow_links l \
         JOIN projection_agent_routines r ON r.routine_id = l.routine_id \
         LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
         WHERE l.from_agent_id = {agent} OR l.to_agent_id = {agent} \
         ORDER BY r.routine_id LIMIT {limit};",
        agent = sql_lit(agent_id),
        limit = ROUTINES_LIMIT,
    );
    for row in sqlite_json_rows(ctx, &touching).await.unwrap_or_default() {
        let Some(id) = row
            .get("routine_id")
            .and_then(Value::as_str)
            .map(str::to_string)
        else {
            continue;
        };
        if seen.insert(id) {
            rows.push(row);
        }
    }
    rows
}

/// Newest runs of every canvas routine (`RECENT_RUNS_LIMIT` each), in a
/// single read.
async fn canvas_runs(ctx: &Ctx, routine_ids: &[String]) -> HashMap<String, Vec<Value>> {
    let mut runs: HashMap<String, Vec<Value>> = HashMap::new();
    if routine_ids.is_empty() {
        return runs;
    }
    let list = routine_ids
        .iter()
        .map(|id| sql_lit(id))
        .collect::<Vec<_>>()
        .join(", ");
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, \
                    routine_name, instruction, delivery_id, status, error, created_at, updated_at \
             FROM projection_routine_runs \
             WHERE routine_id IN ({list}) \
             ORDER BY created_at DESC, run_id DESC LIMIT {limit};",
            limit = ROUTINES_LIMIT * RECENT_RUNS_LIMIT,
        ),
    )
    .await
    .unwrap_or_default();
    for row in &rows {
        let Some(routine_id) = row
            .get("routine_id")
            .and_then(Value::as_str)
            .map(str::to_string)
        else {
            continue;
        };
        let entry = runs.entry(routine_id).or_default();
        if entry.len() >= RECENT_RUNS_LIMIT {
            continue;
        }
        if let Some(run) = flow_run_value(row) {
            entry.push(run);
        }
    }
    runs
}

/// Steps of every routine's newest run, from the app's
/// `routine_flow_steps` table when it exists.
async fn canvas_steps(
    ctx: &Ctx,
    run_ids: &[String],
    steps_table: bool,
) -> HashMap<String, Vec<Value>> {
    let mut steps: HashMap<String, Vec<Value>> = HashMap::new();
    if !steps_table || run_ids.is_empty() {
        return steps;
    }
    let list = run_ids
        .iter()
        .map(|id| sql_lit(id))
        .collect::<Vec<_>>()
        .join(", ");
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT step_id, run_id, agent_id, delivery_id, input, output, status, error, \
                    created_at, updated_at \
             FROM routine_flow_steps \
             WHERE run_id IN ({list}) \
             ORDER BY created_at, step_id LIMIT {limit};",
            limit = ROUTINES_LIMIT * STEPS_LIMIT,
        ),
    )
    .await
    .unwrap_or_default();
    for row in &rows {
        let Some(run_id) = row
            .get("run_id")
            .and_then(Value::as_str)
            .map(str::to_string)
        else {
            continue;
        };
        let entry = steps.entry(run_id).or_default();
        if entry.len() >= STEPS_LIMIT {
            continue;
        }
        if let Some(step) = flow_step_value(row) {
            entry.push(step);
        }
    }
    steps
}

async fn load_positions(ctx: &Ctx, agent_id: &str) -> Result<Vec<Value>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT node_key, x, y FROM projection_routine_flow_positions \
             WHERE canvas_agent_id = {} ORDER BY node_key LIMIT {};",
            sql_lit(agent_id),
            POSITIONS_LIMIT,
        ),
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| {
            let node_key = row.get("node_key").and_then(Value::as_str)?;
            parse_node_key(node_key)?;
            let x = row.get("x").and_then(Value::as_f64)?;
            let y = row.get("y").and_then(Value::as_f64)?;
            Some(json!({"nodeKey": node_key, "x": x, "y": y}))
        })
        .collect())
}

/// `POST /v1/routine-flows/canvas` `{agentId}` -> the canvas snapshot.
pub async fn canvas(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    require_agent(ctx, &agent_id).await?;
    ensure_flows_tables(ctx).await?;
    // The routine rows and the saved positions are independent
    // reads; do not serialise one behind the other.
    let (rows, positions) = tokio::join!(
        canvas_routine_rows(ctx, &agent_id),
        load_positions(ctx, &agent_id)
    );
    let positions = positions?;
    let routine_ids: Vec<String> = rows
        .iter()
        .filter_map(|row| {
            row.get("routine_id")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .collect();
    let runs = canvas_runs(ctx, &routine_ids).await;
    let newest_runs: Vec<String> = routine_ids
        .iter()
        .filter_map(|id| {
            runs.get(id)
                .and_then(|list| list.first())
                .and_then(|run| run.get("id"))
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .collect();
    let steps_table = !threads::existing_tables(ctx, &["routine_flow_steps"])
        .await
        .is_empty();
    let steps = canvas_steps(ctx, &newest_runs, steps_table).await;
    let mut routines = Vec::with_capacity(rows.len());
    for row in &rows {
        let Some(routine) = routine_info(row) else {
            continue;
        };
        let id = routine
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string();
        let active = routine
            .get("active")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        let timezone = routine
            .get("timezone")
            .and_then(Value::as_str)
            .unwrap_or("UTC")
            .to_string();
        let schedule = routine
            .get("trigger")
            .and_then(|trigger| trigger.get("schedule"))
            .cloned()
            .unwrap_or(Value::Null);
        let recent_runs = runs.get(&id).cloned().unwrap_or_default();
        let upcoming = if active && schedule.get("kind").is_some() {
            upcoming_runs(
                &schedule,
                &timezone,
                row.get("missed_policy").and_then(Value::as_str),
                row.get("next_run_at").and_then(Value::as_str),
            )
        } else {
            Vec::new()
        };
        let flow_steps = recent_runs
            .first()
            .and_then(|run| run.get("id"))
            .and_then(Value::as_str)
            .and_then(|run_id| steps.get(run_id))
            .cloned()
            .unwrap_or_default();
        routines.push(json!({
            "routine": routine,
            "recentRuns": recent_runs,
            "upcomingRuns": upcoming,
            "steps": flow_steps,
        }));
        if routines.len() >= ROUTINES_LIMIT {
            break;
        }
    }
    let links = load_links_for_routines(ctx, &routine_ids).await?;
    let placed_agent_ids: Vec<&str> = positions
        .iter()
        .filter_map(|position| position.get("nodeKey").and_then(Value::as_str))
        .filter_map(|node_key| parse_node_key(node_key))
        .filter(|(kind, _)| *kind == "agent")
        .map(|(_, id)| id)
        .collect();
    Ok(json!({
        "agentId": agent_id,
        "routines": routines,
        "links": links,
        "positions": positions,
        "placedAgentIds": placed_agent_ids,
    }))
}

async fn load_links_for_routines(
    ctx: &Ctx,
    routine_ids: &[String],
) -> Result<Vec<Value>, RpcError> {
    if routine_ids.is_empty() {
        return Ok(Vec::new());
    }
    let list = routine_ids
        .iter()
        .map(|id| sql_lit(id))
        .collect::<Vec<_>>()
        .join(", ");
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT link_id, routine_id, from_agent_id, to_agent_id, instruction, created_at \
             FROM projection_routine_flow_links \
             WHERE routine_id IN ({list}) ORDER BY created_at, link_id LIMIT 10000;"
        ),
    )
    .await?;
    Ok(rows.iter().filter_map(link_value).collect())
}

/// `POST /v1/routine-flows/positions/save` `{agentId, nodeKey, x, y}` ->
/// `{}`. Upserts the node position of one canvas.
pub async fn save_position(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let node_key = body_node_key(body)?;
    let x = body_coordinate(body, "x")?;
    let y = body_coordinate(body, "y")?;
    require_agent(ctx, &agent_id).await?;
    match parse_node_key(&node_key) {
        Some(("agent", id)) => {
            require_agent(ctx, id).await?;
        }
        Some(("routine", id)) => {
            if routine_owner(ctx, id).await.is_none() {
                return Err(RpcError::new("not_found", "routine not found", 404));
            }
        }
        _ => return Err(invalid_request("nodeKey is invalid")),
    }
    ensure_flows_tables(ctx).await?;
    let now = now_rfc3339_millis();
    let script = format!(
        "INSERT INTO projection_routine_flow_positions \
           (canvas_agent_id, node_key, x, y, updated_at) \
         VALUES ({agent}, {node}, {x}, {y}, {now}) \
         ON CONFLICT(canvas_agent_id, node_key) DO UPDATE SET \
           x = excluded.x, y = excluded.y, updated_at = excluded.updated_at;",
        agent = sql_lit(&agent_id),
        node = sql_lit(&node_key),
        x = x,
        y = y,
        now = sql_lit(&now),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine flow position save failed");
        return Err(RpcError::host_error("cannot save the position"));
    }
    emit_flows_changed(ctx, &[agent_id]).await;
    Ok(json!({}))
}

/// `POST /v1/routine-flows/positions/remove` `{agentId, nodeKey}` -> `{}`.
/// Removing an absent position is a no-op, like the Bun route.
pub async fn remove_position(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let node_key = body_node_key(body)?;
    require_agent(ctx, &agent_id).await?;
    ensure_flows_tables(ctx).await?;
    let script = format!(
        "DELETE FROM projection_routine_flow_positions \
         WHERE canvas_agent_id = {agent} AND node_key = {node};",
        agent = sql_lit(&agent_id),
        node = sql_lit(&node_key),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine flow position remove failed");
        return Err(RpcError::host_error("cannot remove the position"));
    }
    emit_flows_changed(ctx, &[agent_id]).await;
    Ok(json!({}))
}

/// `POST /v1/routine-flows/links/connect` `{routineId, fromAgentId,
/// toAgentId, instruction?}` -> the new link. Both agents must exist and
/// the pair must extend the routine's flow (graph rules above).
pub async fn connect(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let routine_id = body_id(body, "routineId")?;
    let from_agent_id = body_id(body, "fromAgentId")?;
    let to_agent_id = body_id(body, "toAgentId")?;
    let instruction = body_instruction_optional(body)?;
    require_agent(ctx, &from_agent_id).await?;
    require_agent(ctx, &to_agent_id).await?;
    let owner = routine_owner(ctx, &routine_id)
        .await
        .ok_or_else(|| RpcError::new("not_found", "routine not found", 404))?;
    ensure_flows_tables(ctx).await?;
    let edges = link_edges(ctx, &routine_id).await?;
    if edges.len() >= LINK_LIMIT {
        return Err(invalid_request("the routine flow has too many links"));
    }
    if let Some(problem) = connect_problem(&owner, &edges, &from_agent_id, &to_agent_id) {
        return Err(invalid_request(problem));
    }
    let link_id = new_uuid();
    let created_at = now_rfc3339_millis();
    let script = format!(
        "INSERT INTO projection_routine_flow_links \
           (link_id, routine_id, from_agent_id, to_agent_id, instruction, created_at) \
         VALUES ({link}, {routine}, {from}, {to}, {instruction}, {created});",
        link = sql_lit(&link_id),
        routine = sql_lit(&routine_id),
        from = sql_lit(&from_agent_id),
        to = sql_lit(&to_agent_id),
        instruction = sql_lit(&instruction),
        created = sql_lit(&created_at),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine flow link connect failed");
        return Err(RpcError::host_error("cannot connect the agents"));
    }
    emit_flows_changed(ctx, &[owner, from_agent_id.clone(), to_agent_id.clone()]).await;
    Ok(json!({
        "id": link_id,
        "routineId": routine_id,
        "fromAgentId": from_agent_id,
        "toAgentId": to_agent_id,
        "instruction": instruction,
        "createdAt": created_at,
    }))
}

/// `POST /v1/routine-flows/links/disconnect` `{linkId}` -> `{}`. Drops
/// the link and every link it strands (sources no longer reachable from
/// the routine's own agent), like the Bun store.
pub async fn disconnect(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let link_id = body_id(body, "linkId")?;
    ensure_flows_tables(ctx).await?;
    let row = load_link_row(ctx, &link_id).await?;
    let routine_id = row
        .get("routine_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let owner = routine_owner(ctx, &routine_id).await;
    let affected = flow_agents(ctx, &routine_id, owner.as_deref().unwrap_or_default()).await;
    let mut removed = vec![link_id.clone()];
    if let Some(owner) = owner {
        // The link itself plus any link it strands (sources no longer
        // reachable from the routine's own agent), one pass at a time.
        let mut remaining: Vec<(String, String, String)> = link_triples(ctx, &routine_id)
            .await?
            .into_iter()
            .filter(|(id, _, _)| id != &link_id)
            .collect();
        loop {
            let edges: Vec<(String, String)> = remaining
                .iter()
                .map(|(_, from, to)| (from.clone(), to.clone()))
                .collect();
            let reachable = reached_agents(&owner, &edges);
            let stranded: Vec<String> = remaining
                .iter()
                .filter(|(_, from, _)| !reachable.contains(from))
                .map(|(id, _, _)| id.clone())
                .collect();
            if stranded.is_empty() {
                break;
            }
            removed.extend(stranded.iter().cloned());
            remaining.retain(|(id, _, _)| !stranded.contains(id));
        }
    }
    removed.sort_unstable();
    removed.dedup();
    let list = removed
        .iter()
        .map(|id| sql_lit(id))
        .collect::<Vec<_>>()
        .join(", ");
    let script = format!("DELETE FROM projection_routine_flow_links WHERE link_id IN ({list});");
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine flow link disconnect failed");
        return Err(RpcError::host_error("cannot disconnect the agents"));
    }
    emit_flows_changed(ctx, &affected).await;
    Ok(json!({}))
}

/// `(link_id, from_agent_id, to_agent_id)` of one routine's links.
async fn link_triples(
    ctx: &Ctx,
    routine_id: &str,
) -> Result<Vec<(String, String, String)>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT link_id, from_agent_id, to_agent_id FROM projection_routine_flow_links \
             WHERE routine_id = {} ORDER BY created_at, link_id;",
            sql_lit(routine_id)
        ),
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| {
            let id = row.get("link_id").and_then(Value::as_str)?;
            let from = row.get("from_agent_id").and_then(Value::as_str)?;
            let to = row.get("to_agent_id").and_then(Value::as_str)?;
            Some((id.to_string(), from.to_string(), to.to_string()))
        })
        .collect())
}

/// `POST /v1/routine-flows/links/update` `{linkId, instruction}` -> the
/// updated link.
pub async fn update_link(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let link_id = body_id(body, "linkId")?;
    let instruction = body_instruction(body)?;
    ensure_flows_tables(ctx).await?;
    let row = load_link_row(ctx, &link_id).await?;
    let routine_id = row
        .get("routine_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let owner = routine_owner(ctx, &routine_id).await;
    let script = format!(
        "UPDATE projection_routine_flow_links SET instruction = {instruction} \
         WHERE link_id = {link};",
        instruction = sql_lit(&instruction),
        link = sql_lit(&link_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine flow link update failed");
        return Err(RpcError::host_error("cannot update the link"));
    }
    let affected = flow_agents(ctx, &routine_id, owner.as_deref().unwrap_or_default()).await;
    emit_flows_changed(ctx, &affected).await;
    Ok(json!({
        "id": link_id,
        "routineId": routine_id,
        "fromAgentId": row.get("from_agent_id").and_then(Value::as_str).unwrap_or_default(),
        "toAgentId": row.get("to_agent_id").and_then(Value::as_str).unwrap_or_default(),
        "instruction": instruction,
        "createdAt": row.get("created_at").and_then(Value::as_str).unwrap_or_default(),
    }))
}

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

    /// One RPC round-trip with a fresh requestId (the idempotency cache
    /// is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("flows-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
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

    fn db_query(dir: &Path, sql: &str) -> String {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        let value: rusqlite::types::Value = conn
            .query_row(sql, [], |row| row.get(0))
            .expect("fixture query");
        match value {
            rusqlite::types::Value::Integer(i) => i.to_string(),
            rusqlite::types::Value::Real(f) => f.to_string(),
            rusqlite::types::Value::Text(s) => s,
            rusqlite::types::Value::Blob(b) => String::from_utf8_lossy(&b).into_owned(),
            rusqlite::types::Value::Null => String::new(),
        }
    }

    /// Three agents and one routine (owned by agent-1) with its schedule.
    /// The flow tables are intentionally absent: the first call must
    /// create them lazily.
    fn flows_fixture_db(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0),\
             ('agent-2','t-2','opencode/x','2026-01-03T00:00:00.000Z',1,\
             '{\"id\":\"agent-2\",\"threadId\":\"t-2\"}',0),\
             ('agent-3','t-3','opencode/x','2026-01-03T00:00:00.000Z',2,\
             '{\"id\":\"agent-3\",\"threadId\":\"t-3\"}',0);\
             CREATE TABLE projection_agent_routines (routine_id TEXT PRIMARY KEY, \
             agent_id TEXT NOT NULL, name TEXT NOT NULL, instruction TEXT NOT NULL, \
             active INTEGER NOT NULL, timezone TEXT NOT NULL, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, \
             limit_policy TEXT NOT NULL DEFAULT 'wait', \
             missed_policy TEXT NOT NULL DEFAULT 'skip', \
             run_in TEXT NOT NULL DEFAULT 'chat');\
             CREATE TABLE projection_routine_triggers (trigger_id TEXT PRIMARY KEY, \
             routine_id TEXT NOT NULL, schedule_json TEXT NOT NULL, next_run_at TEXT NOT NULL, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, UNIQUE(routine_id));\
             CREATE TABLE projection_routine_runs (run_id TEXT PRIMARY KEY, \
             routine_id TEXT NOT NULL, agent_id TEXT NOT NULL, trigger_id TEXT, \
             run_kind TEXT NOT NULL, scheduled_for TEXT NOT NULL, routine_name TEXT NOT NULL, \
             instruction TEXT NOT NULL, delivery_id TEXT, status TEXT NOT NULL, error TEXT, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, missed_count INTEGER, missed_until TEXT, \
             run_source TEXT);\
             INSERT INTO projection_agent_routines VALUES ('routine-1','agent-1','Briefing',\
             'Resuma as notícias',1,'UTC','2026-01-01T00:00:00.000Z',\
             '2026-01-01T00:00:00.000Z',1,'wait','skip','chat');\
             INSERT INTO projection_routine_triggers VALUES ('trigger-1','routine-1',\
             '{\"kind\":\"daily\",\"time\":\"09:00\"}','2026-01-02T09:00:00.000Z',\
             '2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z',1);",
        )
        .expect("flows fixture");
    }

    #[tokio::test]
    async fn save_position_shows_on_the_canvas_and_remove_drops_it() {
        let dir = scratch("flows-positions");
        flows_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/positions/save",
            json!({"agentId": "agent-1", "nodeKey": "agent:agent-2", "x": 12.5, "y": -30}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], json!({}), "{frame}");

        // The canvas answers the position and places the agent node.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/canvas",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["agentId"], "agent-1", "{frame}");
        assert_eq!(
            body["positions"],
            json!([{"nodeKey": "agent:agent-2", "x": 12.5, "y": -30.0}]),
            "{frame}"
        );
        assert_eq!(body["placedAgentIds"], json!(["agent-2"]), "{frame}");
        // Its own routine is projected with the schedule trigger.
        let routines = body["routines"].as_array().expect("routines array");
        assert_eq!(routines.len(), 1, "{frame}");
        assert_eq!(routines[0]["routine"]["id"], "routine-1", "{frame}");
        assert_eq!(
            routines[0]["routine"]["trigger"],
            json!({"kind": "schedule", "schedule": {"kind": "daily", "time": "09:00"}}),
            "{frame}"
        );
        assert_eq!(routines[0]["steps"], json!([]), "{frame}");
        assert!(
            body["links"].as_array().expect("links").is_empty(),
            "{frame}"
        );

        // A second save overwrites the same node instead of adding a row.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/positions/save",
            json!({"agentId": "agent-1", "nodeKey": "agent:agent-2", "x": 1, "y": 2}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) || '|' || x || '|' || y \
                 FROM projection_routine_flow_positions WHERE canvas_agent_id = 'agent-1';"
            ),
            "1|1.0|2.0"
        );

        // Remove drops it; the canvas comes back empty.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/positions/remove",
            json!({"agentId": "agent-1", "nodeKey": "agent:agent-2"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/canvas",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["body"]["positions"], json!([]), "{frame}");
        assert_eq!(
            frame["result"]["body"]["placedAgentIds"],
            json!([]),
            "{frame}"
        );
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM projection_routine_flow_positions;"
            ),
            "0"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn connect_creates_the_link_and_disconnect_removes_it() {
        let dir = scratch("flows-links");
        flows_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/links/connect",
            json!({
                "routineId": "routine-1",
                "fromAgentId": "agent-1",
                "toAgentId": "agent-2",
                "instruction": "  continue the briefing  ",
            }),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let link = frame["result"]["body"].clone();
        let link_id = link["id"].as_str().expect("link id").to_string();
        assert!(is_identifier(&link_id), "{frame}");
        assert_eq!(link["routineId"], "routine-1", "{frame}");
        assert_eq!(link["fromAgentId"], "agent-1", "{frame}");
        assert_eq!(link["toAgentId"], "agent-2", "{frame}");
        assert_eq!(link["instruction"], "continue the briefing", "{frame}");
        assert!(
            !link["createdAt"].as_str().unwrap_or("").is_empty(),
            "{frame}"
        );

        // It shows on the affected canvases, with the exact contract keys.
        for agent in ["agent-1", "agent-2"] {
            let frame = rpc_frame(
                &ctx,
                "POST",
                "/v1/routine-flows/canvas",
                json!({"agentId": agent}),
            )
            .await;
            assert_eq!(frame["result"]["status"], 200, "{frame}");
            let links = frame["result"]["body"]["links"].as_array().expect("links");
            assert_eq!(links.len(), 1, "{frame}");
            let mut keys: Vec<&str> = links[0]
                .as_object()
                .expect("link object")
                .keys()
                .map(String::as_str)
                .collect();
            keys.sort_unstable();
            assert_eq!(
                keys,
                [
                    "createdAt",
                    "fromAgentId",
                    "id",
                    "instruction",
                    "routineId",
                    "toAgentId"
                ],
                "{frame}"
            );
            assert_eq!(links[0]["id"], link_id, "{frame}");
        }

        // Update rewrites only the instruction.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/links/update",
            json!({"linkId": &link_id, "instruction": "now with sources"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"]["instruction"], "now with sources",
            "{frame}"
        );
        assert_eq!(frame["result"]["body"]["id"], link_id, "{frame}");

        // Disconnect removes it; the canvas lists no links.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/links/disconnect",
            json!({"linkId": &link_id}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], json!({}), "{frame}");
        assert_eq!(
            db_query(&dir, "SELECT COUNT(*) FROM projection_routine_flow_links;"),
            "0"
        );
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/canvas",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["body"]["links"], json!([]), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn invalid_bodies_are_refused_without_writing() {
        let dir = scratch("flows-invalid");
        flows_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Malformed node key and out-of-range coordinate.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/positions/save",
            json!({"agentId": "agent-1", "nodeKey": "bogus", "x": 0, "y": 0}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/positions/save",
            json!({"agentId": "agent-1", "nodeKey": "agent:agent-2", "x": 2_000_000, "y": 0}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        // Nothing was written, not even the (lazy) positions table.
        assert_eq!(
            db_query(
                &dir,
                "SELECT COUNT(*) FROM sqlite_master \
                 WHERE type = 'table' AND name = 'projection_routine_flow_positions';"
            ),
            "0"
        );

        // Unknown link and a missing instruction are refused.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/links/update",
            json!({"linkId": "nope", "instruction": "x"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/links/update",
            json!({"linkId": "nope"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        // A self-link is a 400 and creates nothing.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routine-flows/links/connect",
            json!({"routineId": "routine-1", "fromAgentId": "agent-1", "toAgentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(
            db_query(&dir, "SELECT COUNT(*) FROM projection_routine_flow_links;"),
            "0"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// All six routes exist, so `/v1/compatibility` announces
    /// `routine-flows-v1`.
    #[tokio::test]
    async fn compatibility_announces_routine_flows() {
        let dir = scratch("flows-compat");
        flows_fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc_frame(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            capabilities.iter().any(|cap| cap == "routine-flows-v1"),
            "{frame}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn upcoming_runs_only_lists_overdue_for_run_once() {
        // Daily 09:00 UTC, stored trigger three days overdue.
        let schedule = json!({"kind": "daily", "time": "09:00"});
        let due = (Utc::now() - chrono::Duration::days(3))
            .format("%Y-%m-%dT09:00:00.000Z")
            .to_string();
        let skipped = upcoming_runs(&schedule, "UTC", Some("skip"), Some(&due));
        assert!(
            skipped
                .iter()
                .all(|time| time.as_str().unwrap_or_default() > Utc::now().to_rfc3339().as_str()),
            "skip must not list a late firing: {skipped:?}"
        );
        let run_once = upcoming_runs(&schedule, "UTC", Some("run-once"), Some(&due));
        assert_eq!(run_once.len(), skipped.len() + 1, "{run_once:?}");
        assert!(
            run_once[0].as_str().unwrap_or_default() <= Utc::now().to_rfc3339().as_str(),
            "run-once lists the collapsed missed occurrence first: {run_once:?}"
        );
    }
}
