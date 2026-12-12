//! Agent tasks surface — `agent-tasks-v1` (list, start, send, read,
//! stop, close, reopen). Wire shapes follow the codecs in
//! `packages/contracts/src/team-protocol/agent-tasks-v1.ts`
//! and `packages/contracts/src/ipc-agent-tasks.ts`.
//!
//! A task is a thread: the registry table `projection_agent_threads`
//! (created by the app/Bun host) carries the task metadata and the
//! public `taskId` is `COALESCE(legacy_task_id, thread_id)`.
//! `start` creates a thread + registry row and runs the first turn
//! through the same dispatch as `POST /v1/agents/<id>/messages`
//! (`send_chat` fast path, per-agent queue when busy); `send`
//! repoints the agent at the task thread and uses the same dispatch.
//! list/read project the registry (plus `projection_threads` for the
//! active turn); close/reopen flip `archived_at`/`outcome`.
//!
//! Module of the `openbot-features-a` crate; it reuses the dispatch helpers
//! (`sqlite_json_rows`, `sql_lit`, `load_thread_meta`, ...).

use openbot_core::*;
use openbot_queue::entry::build_queued_entry;
use openbot_queue::worker::{ensure_queue_worker, queue_changed_frames};
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use openbot_signal::text_frames::text_frames;
use serde_json::{json, Value};

/// Reads one required identifier field from a request body (400 when absent).
fn body_id(body: &Value, key: &str) -> Result<String, RpcError> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request(&format!("{key} is required")))
}

/// True when the in-memory queue of the agent has a pending delivery.
async fn has_pending_delivery(agent_id: &str) -> bool {
    let snapshot = openbot_queue::queue::snapshot(agent_id).await;
    snapshot
        .get("deliveries")
        .and_then(Value::as_array)
        .is_some_and(|deliveries| !deliveries.is_empty())
}

/// Projects one registry row (+ its thread meta, when known) to the wire
/// task shape of `agent-tasks-v1`. `pending` is the per-agent queue flag
/// computed once by the caller.
fn task_value(agent_id: &str, row: &Value, active_turn_id: Option<String>, pending: bool) -> Value {
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    // The public id is COALESCE(legacy_task_id, thread_id); the query
    // already selects it as `task_id`, this is only a defensive fallback.
    let task_id = row
        .get("task_id")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(str::to_string)
        .unwrap_or_else(|| thread_id.clone());
    let origin = match row.get("origin").and_then(Value::as_str) {
        Some("agent") => "agent",
        _ => "user",
    };
    let closed_at = row
        .get("archived_at")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .map(|value| truncate_utf16(value, 160));
    let state = if closed_at.is_some() {
        "closed"
    } else if active_turn_id.is_some() {
        "running"
    } else if pending {
        "queued"
    } else {
        "idle"
    };
    // Only the contract outcomes pass through; anything else is unknown.
    let outcome = match row.get("outcome").and_then(Value::as_str) {
        Some("completed") => Some("completed"),
        Some("failed") => Some("failed"),
        Some("interrupted") => Some("interrupted"),
        _ => None,
    };
    json!({
        "id": task_id,
        "agentId": agent_id,
        "threadId": thread_id,
        "origin": origin,
        "title": truncate_utf16(row.get("title").and_then(Value::as_str).unwrap_or(""), 120),
        "state": state,
        "outcome": outcome,
        "hold": Value::Null,
        "activeTurnId": active_turn_id,
        "progress": Value::Null,
        "error": row
            .get("error")
            .and_then(Value::as_str)
            .filter(|value| !value.is_empty())
            .map(|value| json!(truncate_utf16(value, 2_000))),
        "queuedMessages": [],
        "createdAt": truncate_utf16(row.get("created_at").and_then(Value::as_str).unwrap_or(""), 160),
        "updatedAt": truncate_utf16(row.get("updated_at").and_then(Value::as_str).unwrap_or(""), 160),
        "closedAt": closed_at,
    })
}

/// Registry row of one task of one agent, resolved by public `taskId`
/// (`legacy_task_id`, or the thread id itself when the legacy id is
/// null). Unknown agent is a 404 `agent_not_found`; unknown task is a
/// 404 `not_found`.
async fn load_task_row(ctx: &Ctx, agent_id: &str, task_id: &str) -> Result<Value, RpcError> {
    threads::require_agent(ctx, agent_id).await?;
    // `table_exists` belonged to the per-call probe that P0.2 replaced;
    // the registry is optional, so an older DB must list as empty.
    if threads::existing_tables(ctx, &["projection_agent_threads"])
        .await
        .is_empty()
    {
        return Err(RpcError::new("not_found", "task not found", 404));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, \
             origin, title, outcome, error, created_at, updated_at, archived_at \
             FROM projection_agent_threads \
             WHERE agent_id = {} \
             AND (legacy_task_id = {} OR (legacy_task_id IS NULL AND thread_id = {})) \
             LIMIT 1;",
            sql_lit(agent_id),
            sql_lit(task_id),
            sql_lit(task_id)
        ),
    )
    .await?;
    rows.into_iter()
        .next()
        .filter(|row| {
            row.get("thread_id")
                .and_then(Value::as_str)
                .is_some_and(|value| !value.is_empty())
        })
        .ok_or_else(|| RpcError::new("not_found", "task not found", 404))
}

/// `POST /v1/agent-tasks/list` `{agentId}` ->
/// `{agentId, tasks, limit}` with `limit` = 1. Only live (unarchived)
/// tasks, newest first, capped at 50 (the contract snapshot limit).
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    threads::require_agent(ctx, &agent_id).await?;
    // `table_exists` belonged to the per-call probe that P0.2 replaced;
    // the registry is optional, so an older DB must list as empty.
    if threads::existing_tables(ctx, &["projection_agent_threads"])
        .await
        .is_empty()
    {
        return Ok(json!({"agentId": agent_id, "tasks": [], "limit": 1}));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, \
             origin, title, outcome, error, created_at, updated_at, archived_at \
             FROM projection_agent_threads \
             WHERE agent_id = {} AND archived_at IS NULL \
             ORDER BY updated_at DESC, thread_id ASC LIMIT 50;",
            sql_lit(&agent_id)
        ),
    )
    .await?;
    let pending = has_pending_delivery(&agent_id).await;
    let mut tasks = Vec::with_capacity(rows.len());
    for row in &rows {
        let thread_id = row
            .get("thread_id")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if thread_id.is_empty() {
            continue;
        }
        let meta = load_thread_meta(ctx, &agent_id, thread_id).await;
        tasks.push(task_value(&agent_id, row, meta.active_turn_id, pending));
    }
    Ok(json!({"agentId": agent_id, "tasks": tasks, "limit": 1}))
}

/// Emits `agent-tasks-changed` with the fresh snapshot after a
/// close/reopen. Best-effort: no events channel (tests, local CLI)
/// simply skips the frame.
async fn emit_tasks_changed(ctx: &Ctx, agent_id: &str) {
    if let (Some(events), Ok(snapshot)) = (
        ctx.events.as_ref(),
        list(ctx, &json!({"agentId": agent_id})).await,
    ) {
        let _ = emit_event(
            events,
            json!({"type": "agent-tasks-changed", "snapshot": snapshot}),
        )
        .await;
    }
}

/// `POST /v1/agent-tasks/close` `{agentId, taskId}` -> `{}`. Archives
/// the task (`archived_at` = now, `outcome` = `completed` when still
/// unset) and emits `agent-tasks-changed`.
pub async fn close(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agent_threads \
         SET archived_at = {now}, outcome = COALESCE(outcome, 'completed'), updated_at = {now} \
         WHERE thread_id = {thread} AND agent_id = {agent};\n\
         COMMIT;\n",
        now = sql_lit(&now),
        thread = sql_lit(&thread_id),
        agent = sql_lit(&agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: task close failed");
        return Err(RpcError::host_error("cannot close the task"));
    }
    emit_tasks_changed(ctx, &agent_id).await;
    Ok(json!({}))
}

/// `POST /v1/agent-tasks/reopen` `{agentId, taskId}` -> `{}`. Clears
/// `archived_at`/`outcome` and emits `agent-tasks-changed`.
pub async fn reopen(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agent_threads \
         SET archived_at = NULL, outcome = NULL, updated_at = {now} \
         WHERE thread_id = {thread} AND agent_id = {agent};\n\
         COMMIT;\n",
        now = sql_lit(&now),
        thread = sql_lit(&thread_id),
        agent = sql_lit(&agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: task reopen failed");
        return Err(RpcError::host_error("cannot reopen the task"));
    }
    emit_tasks_changed(ctx, &agent_id).await;
    Ok(json!({}))
}

/// `POST /v1/agent-tasks/stop` `{agentId, taskId}` -> `{}`. When the
/// task's thread has an active turn, cancels the agent session through
/// the same `session/cancel` path the `agents/<id>/interrupt` route
/// uses.
pub async fn stop(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default();
    let meta = load_thread_meta(ctx, &agent_id, thread_id).await;
    if meta.active_turn_id.is_some() {
        let cancelled = ctx.acp.cancel_scope(&agent_id, Some(thread_id)).await;
        eprintln!("rpc: task stop cancelled={cancelled}");
    }
    Ok(json!({}))
}

/// Task text (the contract `string(100_000)` bound): trimmed, non-empty.
/// sent through `send_chat`, which re-checks the same bound.
fn body_text(body: &Value) -> Result<String, RpcError> {
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|text| !text.is_empty() && utf16_len_ok(text, MAX_TEXT_CHARS))
        .ok_or_else(|| invalid_request("text is required"))?;
    Ok(text.to_string())
}

/// Text for a task message that may carry attachments only: the trimmed
/// `text` when present, otherwise the name of the first attachment draft
/// (the app sends files with an empty text and expects the first file name
/// as the title, the same rule the Bun host applies).
fn body_text_or_draft_title(ctx: &Ctx, body: &Value) -> Result<String, RpcError> {
    let has_text = body
        .get("text")
        .and_then(Value::as_str)
        .map(str::trim)
        .is_some_and(|text| !text.is_empty());
    if has_text {
        return body_text(body);
    }
    let ids = body.get("attachmentDraftIds").and_then(Value::as_array);
    for id in ids.into_iter().flatten().filter_map(Value::as_str) {
        let name = ctx.files.summary(id).and_then(|summary| {
            summary
                .get("name")
                .and_then(Value::as_str)
                .map(str::to_string)
        });
        if let Some(name) = name {
            let name = name.trim();
            if !name.is_empty() {
                return Ok(truncate_utf16(name, MAX_TEXT_CHARS));
            }
        }
    }
    Err(invalid_request("text is required"))
}

/// Copies the message extras the thread files/replies routes accept
/// (`attachmentDraftIds`, `replyToMessageId`) onto the delegated body.
fn forward_message_extras(body: &Value, message_body: &mut Value) {
    for key in ["attachmentDraftIds", "replyToMessageId"] {
        if let Some(value) = body.get(key) {
            message_body[key] = value.clone();
        }
    }
}

/// Optional client message id (the contract identifier); an absent or
/// malformed value simply drops the key, like the Bun route does.
fn body_client_message_id(body: &Value) -> Option<String> {
    body.get("clientMessageId")
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string)
}

/// Runs the turn through the exact dispatch of
/// `POST /v1/agents/<id>/messages`: an idle agent with a free turn lock
/// runs `send_chat` now, otherwise the message joins the agent queue
/// (202 at once, drained by the per-agent worker). Returns the wire
/// receipt `{messageId, deliveries:[{id, recipientAgentId, status,
/// position}]}` plus the event frames to carry in the rpc response.
/// The caller must already point the agent at the target thread
/// (`projection_agents.thread_id`), which `send_chat` resolves.
async fn dispatch_task_message(
    ctx: &Ctx,
    agent_id: &str,
    message_body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    // Idle means nothing queued for this agent and no turn running on
    // its current thread lane; other agents' turns never block this
    // one (scoped sessions + gates in `send_chat`).
    let thread_id = resolve_thread(ctx, agent_id)
        .await
        .ok()
        .flatten()
        .unwrap_or_else(|| agent_id.to_string());
    let idle =
        !openbot_queue::queue::is_busy(agent_id).await && !thread_lane_busy(agent_id, &thread_id);
    if idle {
        let sent = send_chat(ctx, "", agent_id, message_body, false).await?;
        let receipt = json!({
            "messageId": sent.message_id,
            "deliveries": [{
                "id": sent.delivery_id,
                "recipientAgentId": sent.agent_id.clone(),
                "status": "completed",
                "position": 1,
            }],
        });
        Ok((receipt, text_frames(sent.event_frames)))
    } else {
        // A queued post for an agent that does not exist would 202 and
        // then die inside the worker; reject it here (same guard as the
        // messages route).
        if !agent_exists(ctx, agent_id).await? {
            return Err(RpcError::new("not_found", "agent not found", 404));
        }
        let entry = build_queued_entry(ctx, agent_id, message_body)?;
        // Mirror failure: 500, not a queued receipt (enqueue rolled back).
        let position = openbot_queue::queue::enqueue(agent_id, entry.clone())
            .await
            .map_err(|_| RpcError::host_error("cannot queue the message"))?;
        ensure_queue_worker(ctx, agent_id).await;
        let frames = queue_changed_frames(ctx, agent_id).await;
        let receipt = json!({
            "messageId": entry.message_id,
            "deliveries": [{
                "id": entry.id,
                "recipientAgentId": agent_id,
                "status": "queued",
                "position": position,
            }],
        });
        Ok((receipt, frames))
    }
}

/// `POST /v1/agent-tasks/start` `{agentId, text, clientMessageId?}` ->
/// the new task object. Creates a thread + registry row, points the
/// agent at it and runs the first turn through the messages dispatch;
/// the returned snapshot is re-read from the registry so `state`
/// reflects the turn (running right after a completed turn the thread
/// is idle again, Bun parity; queued while the message waits).
pub async fn start(
    ctx: &Ctx,
    body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let text = body_text_or_draft_title(ctx, body)?;
    threads::require_agent(ctx, &agent_id).await?;
    // Strict probe: without the registry the start cannot be recorded, so a
    // failed read must not be read as "no such table".
    if threads::existing_tables_checked(ctx, &["projection_agent_threads"])
        .await?
        .is_empty()
    {
        return Err(RpcError::host_error("cannot start the task"));
    }
    let thread_id = format!("openbot-thread-{}", new_uuid());
    let task_id = new_uuid();
    let now = now_rfc3339_millis();
    let title = truncate_utf16(text.lines().next().unwrap_or(""), 120);
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_threads \
           (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence) \
         VALUES ({thread}, {agent}, {title}, NULL, {now}, {now}, 0);\n\
         INSERT INTO projection_agent_threads \
           (thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, \
            created_at, updated_at, archived_at, last_event_sequence, branch_source_thread_id, \
            branch_source_message_id, branch_through_message_id, routine_id) \
         VALUES ({thread}, {agent}, {task}, 'user', {title}, 'user', NULL, NULL, \
            {now}, {now}, NULL, 0, NULL, NULL, NULL, NULL);\n\
         COMMIT;\n",
        thread = sql_lit(&thread_id),
        agent = sql_lit(&agent_id),
        task = sql_lit(&task_id),
        title = sql_lit(&title),
        now = sql_lit(&now),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: task start failed");
        return Err(RpcError::host_error("cannot start the task"));
    }
    threads::repoint_agent_thread(ctx, &agent_id, &thread_id).await?;
    let mut message_body = json!({"text": text});
    if let Some(client_id) = body_client_message_id(body) {
        message_body["clientMessageId"] = json!(client_id);
    }
    forward_message_extras(body, &mut message_body);
    // A failed turn (host error) still leaves a created, idle task
    // behind; the frame is whatever the registry says now.
    let frames = match dispatch_task_message(ctx, &agent_id, &message_body).await {
        Ok((_, frames)) => frames,
        Err(error) => {
            eprintln!(
                "rpc: task start turn failed code={} status={}",
                error.code, error.status
            );
            emit_tasks_changed(ctx, &agent_id).await;
            let task = load_task_value(ctx, &agent_id, &task_id, &thread_id).await;
            return Ok((task, Vec::new()));
        }
    };
    emit_tasks_changed(ctx, &agent_id).await;
    let task = load_task_value(ctx, &agent_id, &task_id, &thread_id).await;
    Ok((task, frames))
}

/// `POST /v1/agent-tasks/from-queued-message` `{agentId, deliveryId}`
/// (agent-queue-task-v1) -> the `start` task object. Looks up the
/// delivery in the per-agent in-memory queue, takes it out of the line
/// and creates the task through `start` (inheriting persistence,
/// streaming and `agent-tasks-changed`) so the turn cannot run twice.
/// A cancel that cannot persist is a 500 before `start`; a delivery
/// already gone is logged and does not fail the request.
pub async fn from_queued_message(
    ctx: &Ctx,
    body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let delivery_id = body_id(body, "deliveryId")?;
    let entry = openbot_queue::queue::get(&agent_id, &delivery_id)
        .await
        .ok_or_else(|| RpcError::new("not_found", "delivery not found", 404))?;
    let mut start_body = json!({
        "agentId": agent_id,
        "text": entry.text,
    });
    if let Some(client_message_id) = entry.client_message_id.as_deref() {
        start_body["clientMessageId"] = json!(client_message_id);
    }
    // `start` dispatches through the per-agent queue worker, which would
    // otherwise pick up this very delivery and run the turn twice. Take
    // it out of the line first, and put it back if the task cannot be
    // created. Once `start` returns the task exists, so a cancel that
    // no longer finds the delivery is not an error.
    // A mirror failure here is a 500 before `start` runs: the delivery
    // is still queued (cancel rolled back), so starting the task would
    // run the turn twice. `Ok(false)` (already gone) stays non-fatal.
    let cancelled = openbot_queue::queue::cancel(&agent_id, &delivery_id)
        .await
        .map_err(|_| RpcError::host_error("cannot cancel the queued message"))?;
    if !cancelled {
        eprintln!("rpc: queued delivery cancel failed agent={agent_id} delivery={delivery_id}");
    }
    let (task, frames) = match start(ctx, &start_body).await {
        Ok(result) => result,
        Err(error) => {
            // Put the delivery back; if even that cannot persist, say
            // so with a 500 instead of the start error — the message
            // would otherwise be lost silently.
            if openbot_queue::queue::enqueue(&agent_id, entry)
                .await
                .is_err()
            {
                eprintln!(
                    "rpc: queued delivery restore failed agent={agent_id} delivery={delivery_id}"
                );
                return Err(RpcError::host_error("cannot restore the queued message"));
            }
            return Err(error);
        }
    };
    Ok((task, frames))
}

/// Re-reads one task as the wire object (the `start` response): registry
/// row + thread meta + queue flag through the same projection `list`
/// uses. Falls back to a minimal idle object when the row vanished
/// between the turn and the read (deleted concurrently).
async fn load_task_value(ctx: &Ctx, agent_id: &str, task_id: &str, thread_id: &str) -> Value {
    match load_task_row(ctx, agent_id, task_id).await {
        Ok(row) => {
            let meta = load_thread_meta(ctx, agent_id, thread_id).await;
            let pending = has_pending_delivery(agent_id).await;
            task_value(agent_id, &row, meta.active_turn_id, pending)
        }
        Err(_) => {
            let now = now_rfc3339_millis();
            json!({
                "id": task_id,
                "agentId": agent_id,
                "threadId": thread_id,
                "origin": "user",
                "title": "",
                "state": "idle",
                "outcome": Value::Null,
                "hold": Value::Null,
                "activeTurnId": Value::Null,
                "progress": Value::Null,
                "error": Value::Null,
                "queuedMessages": [],
                "createdAt": now,
                "updatedAt": now,
                "closedAt": Value::Null,
            })
        }
    }
}

/// `POST /v1/agent-tasks/send` `{agentId, taskId, text, clientMessageId?}`
/// -> the queued receipt. Resolves the task thread (a taskId of
/// another agent is a 404), points the agent at it and runs the turn
/// through the messages dispatch; when the message is enqueued the
/// receipt mirrors the queue snapshot entry.
pub async fn send(
    ctx: &Ctx,
    body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let text = body_text_or_draft_title(ctx, body)?;
    let thread_id = threads::resolve_task_thread(ctx, &agent_id, &task_id, None).await?;
    threads::repoint_agent_thread(ctx, &agent_id, &thread_id).await?;
    let mut message_body = json!({"text": text});
    if let Some(client_id) = body_client_message_id(body) {
        message_body["clientMessageId"] = json!(client_id);
    }
    forward_message_extras(body, &mut message_body);
    let (receipt, frames) = dispatch_task_message(ctx, &agent_id, &message_body).await?;
    emit_tasks_changed(ctx, &agent_id).await;
    Ok((receipt, frames))
}

/// `POST /v1/agent-tasks/read` `{agentId, taskId}` -> the conversation
/// snapshot of the task's thread.
pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let task_id = body_id(body, "taskId")?;
    let row = load_task_row(ctx, &agent_id, &task_id).await?;
    let thread_id = row
        .get("thread_id")
        .and_then(Value::as_str)
        .unwrap_or_default();
    load_conversation_for_thread(ctx, &agent_id, thread_id).await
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
            "requestId": format!("tasks-{}", new_uuid()),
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
        // Also used to seed rows: an INSERT script printed nothing on
        // the old `sqlite3` CLI (callers assert `""`), so write scripts
        // go through `execute_batch` and only reads return a scalar.
        let head = sql.trim_start().to_ascii_lowercase();
        if !(head.starts_with("select") || head.starts_with("with")) {
            conn.execute_batch(sql).expect("fixture exec");
            return String::new();
        }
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

    /// Two tasks for agent-1: `t-1` live (legacy id `task-1`, with one
    /// message), `t-2` archived. Mirrors the real registry schema.
    fn task_fixture_db(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, message_id TEXT NOT NULL, \
             turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, item_type TEXT, \
             created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, message_json TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, group_start TEXT, group_first INTEGER, \
             group_id TEXT, turn_rank INTEGER, PRIMARY KEY(thread_id, message_id));\
             CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             legacy_task_id TEXT UNIQUE, origin TEXT NOT NULL, title TEXT NOT NULL, \
             title_source TEXT NOT NULL, outcome TEXT, error TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, archived_at TEXT, last_event_sequence INTEGER NOT NULL, \
             branch_source_thread_id TEXT, branch_source_message_id TEXT, \
             branch_through_message_id TEXT, routine_id TEXT);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);\
             INSERT INTO projection_threads VALUES ('t-1','agent-1','Viva',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',3);\
             INSERT INTO projection_threads VALUES ('t-2','agent-1','Arquivada',NULL,\
             '2025-12-01T00:00:00.000Z','2025-12-04T00:00:00.000Z',2);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-1','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{\"id\":\"m-1\",\"text\":\"oi\"}',1,NULL,NULL,NULL,NULL),\
             ('t-2','x-1',NULL,'user','completed',NULL,'2025-12-01T00:00:00.000Z',1,\
             '{\"id\":\"x-1\",\"text\":\"antes\"}',1,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_agent_threads VALUES \
             ('t-1','agent-1','task-1','user','Viva','user',NULL,NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,3,NULL,NULL,NULL,NULL),\
             ('t-2','agent-1',NULL,'user','Arquivada','user','completed',NULL,\
             '2025-12-01T00:00:00.000Z','2025-12-04T00:00:00.000Z','2025-12-05T00:00:00.000Z',2,NULL,NULL,NULL,NULL);",
        )
        .expect("task fixture");
    }

    #[tokio::test]
    async fn list_close_and_reopen_follow_the_registry() {
        let dir = scratch("tasks-lifecycle");
        task_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // List brings only the live task, idle, with the contract keys.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["agentId"], "agent-1", "{frame}");
        assert_eq!(body["limit"], 1, "{frame}");
        let tasks = body["tasks"].as_array().expect("tasks array");
        assert_eq!(tasks.len(), 1, "{frame}");
        let task = &tasks[0];
        assert_eq!(task["id"], "task-1", "{frame}");
        assert_eq!(task["agentId"], "agent-1", "{frame}");
        assert_eq!(task["threadId"], "t-1", "{frame}");
        assert_eq!(task["origin"], "user", "{frame}");
        assert_eq!(task["title"], "Viva", "{frame}");
        assert_eq!(task["state"], "idle", "{frame}");
        assert_eq!(task["outcome"], Value::Null, "{frame}");
        assert_eq!(task["hold"], Value::Null, "{frame}");
        assert_eq!(task["activeTurnId"], Value::Null, "{frame}");
        assert_eq!(task["progress"], Value::Null, "{frame}");
        assert_eq!(task["error"], Value::Null, "{frame}");
        assert_eq!(task["queuedMessages"], json!([]), "{frame}");
        assert_eq!(task["createdAt"], "2026-01-01T00:00:00.000Z", "{frame}");
        assert_eq!(task["updatedAt"], "2026-01-03T00:00:00.000Z", "{frame}");
        assert_eq!(task["closedAt"], Value::Null, "{frame}");

        // Read returns the conversation of the task thread.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/read",
            json!({"agentId": "agent-1", "taskId": "task-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let messages = frame["result"]["body"]["messages"]
            .as_array()
            .expect("messages");
        assert_eq!(messages.len(), 1, "{frame}");
        assert_eq!(messages[0]["text"], "oi", "{frame}");

        // Close archives the task: it leaves the live list and the
        // registry row gains archived_at + a completed outcome.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/close",
            json!({"agentId": "agent-1", "taskId": "task-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT outcome || '|' || (archived_at IS NOT NULL) \
                 FROM projection_agent_threads WHERE thread_id = 't-1';"
            ),
            "completed|1"
        );
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["body"]["tasks"], json!([]), "{frame}");

        // Reopen brings it back as idle with no outcome/closedAt.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/reopen",
            json!({"agentId": "agent-1", "taskId": "task-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                "SELECT (archived_at IS NULL) || '|' || (outcome IS NULL) \
                 FROM projection_agent_threads WHERE thread_id = 't-1';"
            ),
            "1|1"
        );
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        let tasks = frame["result"]["body"]["tasks"]
            .as_array()
            .expect("tasks array");
        assert_eq!(tasks.len(), 1, "{frame}");
        assert_eq!(tasks[0]["state"], "idle", "{frame}");
        assert_eq!(tasks[0]["closedAt"], Value::Null, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A Ctx whose ACP binary is the repo's fake agent (python), so a
    /// `send_chat` turn completes offline with a `REPLY-OK` answer.
    fn ctx_with_fake_agent(dir: &Path) -> Ctx {
        let script = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../openbot-headlessd/tests/fake-agent.py"
        );
        Ctx {
            acp: Arc::new(Acp::new(script.to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    /// `start` creates the thread + registry row, points the agent at
    /// it and answers the full 15-field task; empty text is a 400 and
    /// an unknown agent a 404 (both validated before any write). Each
    /// test uses its own agent id: the in-memory queue is process-wide
    /// keyed by agent, so sharing `agent-1` across parallel tests
    /// would leak queued entries between them.
    #[tokio::test]
    async fn start_creates_thread_and_registry_row() {
        let dir = scratch("tasks-start");
        task_fixture_db(&dir);
        let ctx = ctx_with_fake_agent(&dir);
        let agent = format!("agent-start-{}", new_uuid());
        std::fs::create_dir_all(dir.join(&agent)).expect("agent workspace");
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "INSERT INTO projection_agents VALUES \
                     ('{agent}',NULL,'opencode/x','2026-01-03T00:00:00.000Z',1,\
                     '{{\"id\":\"{agent}\"}}',0);"
                )
            ),
            ""
        );

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/start",
            json!({"agentId": &agent, "text": "Primeira linha do texto\nsegunda linha"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let task = &frame["result"]["body"];
        let mut keys: Vec<&str> = task
            .as_object()
            .expect("task object")
            .keys()
            .map(String::as_str)
            .collect();
        keys.sort_unstable();
        assert_eq!(
            keys,
            [
                "activeTurnId",
                "agentId",
                "closedAt",
                "createdAt",
                "error",
                "hold",
                "id",
                "origin",
                "outcome",
                "progress",
                "queuedMessages",
                "state",
                "threadId",
                "title",
                "updatedAt",
            ],
            "{frame}"
        );
        assert_eq!(task["agentId"], agent, "{frame}");
        let thread_id = task["threadId"].as_str().expect("thread id").to_string();
        let task_id = task["id"].as_str().expect("task id").to_string();
        assert!(thread_id.starts_with("openbot-thread-"), "{frame}");
        assert!(!task_id.is_empty() && task_id != thread_id, "{frame}");
        assert_eq!(task["origin"], "user", "{frame}");
        assert_eq!(task["title"], "Primeira linha do texto", "{frame}");
        // The fake turn completed inline, so the thread is idle again.
        assert_eq!(task["state"], "idle", "{frame}");
        assert_eq!(task["outcome"], Value::Null, "{frame}");
        assert_eq!(task["hold"], Value::Null, "{frame}");
        assert_eq!(task["activeTurnId"], Value::Null, "{frame}");
        assert_eq!(task["queuedMessages"], json!([]), "{frame}");
        assert_eq!(task["closedAt"], Value::Null, "{frame}");

        // Registry row: own legacy id, user origin, first-line title.
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "SELECT origin || '|' || title || '|' || title_source || '|' || \
                     (legacy_task_id IS NOT NULL) || '|' || (archived_at IS NULL) \
                     FROM projection_agent_threads \
                     WHERE thread_id = '{thread_id}';"
                )
            ),
            "user|Primeira linha do texto|user|1|1"
        );
        // The agent now points at the new thread, and the turn
        // persisted both messages there.
        assert_eq!(
            db_query(
                &dir,
                &format!("SELECT thread_id FROM projection_agents WHERE agent_id = '{agent}';")
            ),
            thread_id
        );
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "SELECT COUNT(*) FROM projection_thread_messages WHERE thread_id = '{thread_id}';"
                )
            ),
            "2"
        );
        // The thread is listed with the returned task id.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/list",
            json!({"agentId": &agent}),
        )
        .await;
        let listed = frame["result"]["body"]["tasks"]
            .as_array()
            .expect("tasks array")
            .iter()
            .find(|task| task["id"] == task_id)
            .expect("started task listed")
            .clone();
        assert_eq!(listed["threadId"], thread_id, "{frame}");

        // Empty text is a 400 before any thread is created; unknown
        // agents are a 404 agent_not_found.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/start",
            json!({"agentId": &agent, "text": "   "}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/start",
            json!({"agentId": "nope", "text": "oi"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "SELECT COUNT(*) FROM projection_agent_threads WHERE agent_id = '{agent}';"
                )
            ),
            "1"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `agent-queue-task-v1`: a queued delivery becomes a full task
    /// (15 `start` fields), leaves the queue and is listed; an unknown
    /// delivery id is a 404 and creates no task.
    #[tokio::test]
    async fn queue_task_from_queued_message() {
        let dir = scratch("tasks-queue-task");
        task_fixture_db(&dir);
        let ctx = ctx_with_fake_agent(&dir);
        let agent = format!("agent-queue-task-{}", new_uuid());
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "INSERT INTO projection_agents VALUES \
                     ('{agent}',NULL,'opencode/x','2026-01-03T00:00:00.000Z',1,\
                     '{{\"id\":\"{agent}\"}}',0);"
                )
            ),
            ""
        );
        let delivery_id = new_uuid();
        let entry = build_queued_entry(
            &ctx,
            &agent,
            &json!({"text": "Mensagem enfileirada", "clientMessageId": "client-1"}),
        )
        .expect("queued entry");
        let entry = openbot_queue::queue::QueuedMessage {
            id: delivery_id.clone(),
            client_message_id: Some("client-1".to_string()),
            ..entry
        };
        let position = openbot_queue::queue::enqueue(&agent, entry.clone())
            .await
            .expect("enqueue");
        assert_eq!(position, 1);
        assert_eq!(
            openbot_queue::queue::get(&agent, &delivery_id)
                .await
                .unwrap()
                .id,
            delivery_id
        );

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/from-queued-message",
            json!({"agentId": &agent, "deliveryId": &delivery_id}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let task = &frame["result"]["body"];
        let mut keys: Vec<&str> = task
            .as_object()
            .expect("task object")
            .keys()
            .map(String::as_str)
            .collect();
        keys.sort_unstable();
        assert_eq!(
            keys,
            [
                "activeTurnId",
                "agentId",
                "closedAt",
                "createdAt",
                "error",
                "hold",
                "id",
                "origin",
                "outcome",
                "progress",
                "queuedMessages",
                "state",
                "threadId",
                "title",
                "updatedAt",
            ],
            "{frame}"
        );
        assert_eq!(task["agentId"], agent, "{frame}");
        assert_eq!(task["title"], "Mensagem enfileirada", "{frame}");
        let task_id = task["id"].as_str().expect("task id").to_string();
        // The delivery is gone from the queue right after the task exists.
        assert!(openbot_queue::queue::get(&agent, &delivery_id)
            .await
            .is_none());
        let snapshot = openbot_queue::queue::snapshot(&agent).await;
        assert_eq!(snapshot["deliveries"], json!([]), "{snapshot}");

        // The new task is listed and its thread holds the queued text.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/list",
            json!({"agentId": &agent}),
        )
        .await;
        let listed = frame["result"]["body"]["tasks"]
            .as_array()
            .expect("tasks array")
            .iter()
            .find(|task| task["id"] == task_id)
            .expect("queued task listed")
            .clone();
        assert_eq!(listed["title"], "Mensagem enfileirada", "{frame}");

        // Unknown delivery: 404 and no extra registry row.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/from-queued-message",
            json!({"agentId": &agent, "deliveryId": new_uuid()}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "SELECT COUNT(*) FROM projection_agent_threads WHERE agent_id = '{agent}';"
                )
            ),
            "1"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// `send` to an existing task answers the receipt with a
    /// `messageId`, repoints the agent at the task thread and appends
    /// to its conversation; a taskId of another agent is a 404.
    #[tokio::test]
    async fn send_to_existing_task_returns_receipt() {
        let dir = scratch("tasks-send");
        task_fixture_db(&dir);
        let ctx = ctx_with_fake_agent(&dir);
        // Own agent id (see the start test): the queue is keyed by
        // agent process-wide, so sharing `agent-1` would leak entries
        // from parallel tests and force this send into the queue.
        let agent = format!("agent-send-{}", new_uuid());
        std::fs::create_dir_all(dir.join(&agent)).expect("agent workspace");

        // One task of its own (thread t-send, legacy id task-send),
        // pointed at t-2 so the send repoint is observable; plus a
        // task of another agent for the cross-agent 404 below.
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "INSERT INTO projection_agents VALUES \
                     ('{agent}','t-2','opencode/x','2026-01-03T00:00:00.000Z',1,\
                     '{{\"id\":\"{agent}\",\"threadId\":\"t-2\"}}',0); \
                     INSERT INTO projection_threads VALUES \
                     ('t-send','{agent}','Continua',NULL,\
                     '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',2); \
                     INSERT INTO projection_agent_threads VALUES \
                     ('t-send','{agent}','task-send','user','Continua','user',NULL,NULL,\
                     '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,2,NULL,NULL,NULL,NULL); \
                     INSERT INTO projection_agents VALUES \
                     ('agent-other','t-9','opencode/x','2026-01-03T00:00:00.000Z',2,\
                     '{{\"id\":\"agent-other\",\"threadId\":\"t-9\"}}',0); \
                     INSERT INTO projection_agent_threads VALUES \
                     ('t-9','agent-other','task-other','user','De outro agente','user',NULL,NULL,\
                     '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',NULL,1,NULL,NULL,NULL,NULL);"
                )
            ),
            ""
        );

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/send",
            json!({"agentId": &agent, "taskId": "task-send", "text": "continua a conversa"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 202, "{frame}");
        let receipt = &frame["result"]["body"];
        let message_id = receipt["messageId"]
            .as_str()
            .expect("messageId")
            .to_string();
        assert!(!message_id.is_empty(), "{frame}");
        let deliveries = receipt["deliveries"].as_array().expect("deliveries");
        assert_eq!(deliveries.len(), 1, "{frame}");
        assert_eq!(deliveries[0]["recipientAgentId"], agent, "{frame}");
        assert_eq!(deliveries[0]["status"], "completed", "{frame}");
        assert_eq!(deliveries[0]["position"], 1, "{frame}");
        assert!(
            !deliveries[0]["id"].as_str().unwrap_or("").is_empty(),
            "{frame}"
        );

        // Repointed at the task thread and the conversation grew.
        assert_eq!(
            db_query(
                &dir,
                &format!("SELECT thread_id FROM projection_agents WHERE agent_id = '{agent}';")
            ),
            "t-send"
        );
        assert_eq!(
            db_query(
                &dir,
                "SELECT json_extract(message_json, '$.text') FROM projection_thread_messages \
                 WHERE thread_id = 't-send' AND author = 'user' ORDER BY ordinal DESC LIMIT 1;"
            ),
            "continua a conversa"
        );

        // A taskId belonging to another agent is a 404, empty text a 400.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/send",
            json!({"agentId": &agent, "taskId": "task-other", "text": "invade"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/send",
            json!({"agentId": &agent, "taskId": "task-send", "text": ""}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// While a queued delivery is being edited and holds the FIFO head,
    /// `start` still creates the queued task and `send` returns the receipt
    /// mirrored from the queue snapshot. Starting a task changes lanes, so
    /// holding the old thread lane would not reliably block the worker.
    #[tokio::test]
    async fn start_and_send_queue_while_the_turn_is_busy() {
        let dir = scratch("tasks-queued");
        task_fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let agent = format!("agent-queued-{}", new_uuid());
        assert_eq!(
            db_query(
                &dir,
                &format!(
                    "INSERT INTO projection_agents VALUES \
                     ('{agent}',NULL,'opencode/x','2026-01-03T00:00:00.000Z',1,\
                     '{{\"id\":\"{agent}\"}}',0);"
                )
            ),
            ""
        );
        let parked =
            build_queued_entry(&ctx, &agent, &json!({"text": "na frente"})).expect("queued entry");
        let parked_id = parked.id.clone();
        openbot_queue::queue::enqueue(&agent, parked)
            .await
            .expect("enqueue parked entry");
        assert!(
            openbot_queue::queue::edit_begin(&agent, &parked_id, "test-edit")
                .await
                .expect("hold the FIFO head")
        );

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/start",
            json!({"agentId": &agent, "text": "começa enfileirado"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let task = frame["result"]["body"].clone();
        assert_eq!(task["state"], "queued", "{frame}");
        let task_id = task["id"].as_str().expect("task id").to_string();

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-tasks/send",
            json!({"agentId": &agent, "taskId": &task_id, "text": "segunda enfileirada"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 202, "{frame}");
        let receipt = &frame["result"]["body"];
        assert!(
            !receipt["messageId"].as_str().unwrap_or("").is_empty(),
            "{frame}"
        );
        let deliveries = receipt["deliveries"].as_array().expect("deliveries");
        assert_eq!(deliveries[0]["status"], "queued", "{frame}");
        assert_eq!(deliveries[0]["position"], 3, "{frame}");
        // The receipt mirrors the queue snapshot entry.
        let snapshot = openbot_queue::queue::snapshot(&agent).await;
        assert_eq!(
            snapshot["deliveries"][2]["id"], deliveries[0]["id"],
            "{frame}"
        );
        assert_eq!(
            snapshot["deliveries"][2]["messageId"], receipt["messageId"],
            "{frame}"
        );
        for delivery in snapshot["deliveries"]
            .as_array()
            .expect("deliveries")
            .iter()
            .rev()
        {
            let id = delivery["id"].as_str().expect("delivery id");
            assert!(openbot_queue::queue::cancel(&agent, id)
                .await
                .expect("remove fixture entry"));
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// All seven routes exist now, so `/v1/compatibility` announces
    /// `agent-tasks-v1`.
    #[tokio::test]
    async fn compatibility_announces_agent_tasks() {
        let dir = scratch("tasks-compat");
        task_fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc_frame(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            capabilities.iter().any(|cap| cap == "agent-tasks-v1"),
            "{frame}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn unknown_task_ids_are_refused_with_404() {
        let dir = scratch("tasks-404");
        task_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            (
                "/v1/agent-tasks/read",
                json!({"agentId": "agent-1", "taskId": "nope"}),
            ),
            (
                "/v1/agent-tasks/close",
                json!({"agentId": "agent-1", "taskId": "nope"}),
            ),
            (
                "/v1/agent-tasks/reopen",
                json!({"agentId": "agent-1", "taskId": "nope"}),
            ),
            (
                "/v1/agent-tasks/stop",
                json!({"agentId": "agent-1", "taskId": "nope"}),
            ),
            (
                "/v1/agent-tasks/read",
                json!({"agentId": "nope", "taskId": "task-1"}),
            ),
            ("/v1/agent-tasks/list", json!({"agentId": "nope"})),
        ] {
            let frame = rpc_frame(&ctx, "POST", path, body).await;
            assert_eq!(frame["error"]["status"], 404, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
