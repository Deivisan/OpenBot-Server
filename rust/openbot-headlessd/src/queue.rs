//! Per-agent message queue for the remote RPC surface.
//!
//! While a chat turn is running, further `POST /v1/agents/<id>/messages`
//! calls are enqueued here instead of blocking on the turn lock: the caller
//! gets the usual 202 queued receipt at once and a worker (spawned from
//! `rpc.rs`, which owns the turn executor) drains the queue in order.
//! Entries are in-memory only, keyed by agent id in a process-wide store so
//! `rpc::Ctx` does not change shape.
//!
//! Wire shapes follow the app contract (`QueueSnapshot` / `QueueDelivery`
//! in `ipc-queue.ts`, projected to v1 wire keys by the client adapters):
//! both `agentId`/`botId` and `recipientAgentId`/`recipientBotId` keys are
//! emitted because this host serves the current shapes while its events and
//! receipts already use the wire keys.

use std::collections::HashMap;

use serde_json::{json, Value};
use tokio::sync::Mutex;

/// One queued user message awaiting (or undergoing) its turn.
#[derive(Clone)]
pub struct QueuedMessage {
    /// Delivery id (the id queue mutations address).
    pub id: String,
    /// User message id returned in the 202 receipt.
    pub message_id: String,
    /// Client-supplied `clientMessageId`, when the app sent one.
    pub client_message_id: Option<String>,
    pub text: String,
    /// Attachment summaries (`AttachmentSummary[]` wire objects).
    pub attachments: Vec<Value>,
    /// Attachment draft ids the worker resolves again at turn time.
    pub attachment_draft_ids: Vec<String>,
    pub reply_to_message_id: Option<String>,
    /// `"queued"` or `"running"` (see `QUEUE_DELIVERY_STATUSES`).
    pub status: String,
    /// An edit session (`queue/edit` begin) is holding this entry.
    pub editing: bool,
    pub edit_id: Option<String>,
    pub turn_id: Option<String>,
    pub created_at: String,
    /// Original `POST .../messages` body; the worker replays it through
    /// the normal turn path so persistence/streaming stay identical.
    pub body: Value,
}

#[derive(Default)]
pub struct QueueState {
    pub entries: Vec<QueuedMessage>,
    pub worker_running: bool,
}

static QUEUES: std::sync::OnceLock<Mutex<HashMap<String, QueueState>>> =
    std::sync::OnceLock::new();

fn queues() -> &'static Mutex<HashMap<String, QueueState>> {
    QUEUES.get_or_init(|| Mutex::new(HashMap::new()))
}

/// `QueueDelivery` wire object for one entry (`position` is 1-based for
/// queued entries and null while running).
pub fn delivery_value(agent_id: &str, entry: &QueuedMessage, position: Option<usize>) -> Value {
    let mut delivery = json!({
        "id": entry.id,
        "messageId": entry.message_id,
        "recipientAgentId": agent_id,
        "recipientBotId": agent_id,
        "sender": {"kind": "user"},
        "text": entry.text,
        "attachments": entry.attachments,
        "replyToMessageId": entry.reply_to_message_id,
        "status": entry.status,
        "position": position,
        "turnId": entry.turn_id,
        "error": Value::Null,
        "createdAt": entry.created_at,
    });
    if entry.editing {
        if let Some(map) = delivery.as_object_mut() {
            map.insert("editing".to_string(), json!(true));
        }
    }
    if let Some(client_message_id) = entry.client_message_id.as_deref() {
        if let Some(map) = delivery.as_object_mut() {
            map.insert("clientMessageId".to_string(), json!(client_message_id));
        }
    }
    delivery
}

/// `QueueSnapshot` wire object for one agent's entries, in queue order.
pub fn snapshot_value(agent_id: &str, entries: &[QueuedMessage]) -> Value {
    // Positions number the waiting line only: the running entry has no
    // position and does not consume a slot (Bun `mailbox-store` does the same).
    let mut position = 0usize;
    let mut deliveries = Vec::with_capacity(entries.len());
    for entry in entries {
        let slot = if entry.status == "running" {
            None
        } else {
            position += 1;
            Some(position)
        };
        deliveries.push(delivery_value(agent_id, entry, slot));
    }
    json!({
        "agentId": agent_id,
        "botId": agent_id,
        "deliveries": deliveries,
    })
}

/// Current snapshot for one agent (empty deliveries for an unknown agent).
pub async fn snapshot(agent_id: &str) -> Value {
    let guard = queues().lock().await;
    match guard.get(agent_id) {
        Some(state) => snapshot_value(agent_id, &state.entries),
        None => snapshot_value(agent_id, &[]),
    }
}

/// Appends an entry and returns its 1-based position.
pub async fn enqueue(agent_id: &str, entry: QueuedMessage) -> usize {
    let mut guard = queues().lock().await;
    let state = guard.entry(agent_id.to_string()).or_default();
    state.entries.push(entry);
    state.entries.len()
}

/// Looks up one delivery by id in an agent's queue. Used by the
/// `agent-queue-task-v1` route to turn a queued message into a task
/// (unknown ids are a 404).
pub async fn get(agent_id: &str, delivery_id: &str) -> Option<QueuedMessage> {
    let guard = queues().lock().await;
    guard.get(agent_id)?.entries.iter().find(|entry| entry.id == delivery_id).cloned()
}

/// True while a worker is draining or any entry is waiting for the agent.
pub async fn is_busy(agent_id: &str) -> bool {
    let guard = queues().lock().await;
    match guard.get(agent_id) {
        Some(state) => state.worker_running || !state.entries.is_empty(),
        None => false,
    }
}

/// The head entry when it can run now: queued and not held by an edit
/// session (strict FIFO — an entry being edited blocks the line).
fn runnable_head(state: &QueueState) -> Option<&QueuedMessage> {
    let head = state.entries.first()?;
    if head.status == "queued" && !head.editing {
        Some(head)
    } else {
        None
    }
}

/// Claims the worker slot for an agent with runnable work. Returns false
/// when a worker is already running or nothing can run yet; the caller
/// spawns the drain loop only on true.
pub async fn claim_worker(agent_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    if state.worker_running || runnable_head(state).is_none() {
        return false;
    }
    state.worker_running = true;
    true
}

/// Releases the worker slot after the drain loop found no runnable head.
/// Returns true when work appeared meanwhile and the loop should continue
/// (the slot stays claimed), so an enqueue racing loop exit is never lost.
pub async fn release_worker(agent_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    if runnable_head(state).is_some() {
        return true;
    }
    state.worker_running = false;
    false
}

/// Clones the runnable head without marking it. The worker marks it
/// running only once the turn lock is actually acquired, so the snapshot
/// never claims `running` for a turn still waiting behind another one.
pub async fn peek_head(agent_id: &str) -> Option<QueuedMessage> {
    let guard = queues().lock().await;
    guard.get(agent_id).and_then(runnable_head).cloned()
}

/// Marks a queued entry running (after the turn lock was taken).
pub async fn mark_running(agent_id: &str, delivery_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    match state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    {
        Some(entry) => {
            entry.status = "running".to_string();
            true
        }
        None => false,
    }
}

/// Removes a finished entry (idempotent: cancel may have beaten it).
pub async fn finish(agent_id: &str, delivery_id: &str) {
    let mut guard = queues().lock().await;
    if let Some(state) = guard.get_mut(agent_id) {
        state.entries.retain(|entry| entry.id != delivery_id);
    }
}

/// Drops a `running` head back to `queued` without removing it, so a
/// worker that died mid-turn (panic, cancelled task) leaves the entry
/// runnable again instead of wedging the line forever. Returns true when
/// an entry was actually reset; unknown agents/ids and already-queued
/// entries are a plain false.
pub async fn reset_running(agent_id: &str, delivery_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    match state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "running")
    {
        Some(entry) => {
            entry.status = "queued".to_string();
            true
        }
        None => false,
    }
}

/// Unconditionally releases the worker slot (unlike `release_worker`,
/// which keeps it claimed while runnable work remains). This is the
/// escape hatch for a worker task that is exiting for a bad reason
/// (panic, abort): the slot must be freed even when the head still looks
/// runnable, or no later `ensure_queue_worker` call can ever claim it.
/// Returns true when anything was reset — the slot was held, or a
/// `running` entry was put back to `queued` (via `reset_running` in the
/// same critical section).
pub async fn force_release_worker(agent_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    let mut reset = false;
    for entry in state.entries.iter_mut() {
        if entry.status == "running" {
            entry.status = "queued".to_string();
            reset = true;
        }
    }
    let was_running = state.worker_running;
    state.worker_running = false;
    was_running || reset
}

/// Cancels one queued (not running) entry.
pub async fn cancel(agent_id: &str, delivery_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    let before = state.entries.len();
    state
        .entries
        .retain(|entry| !(entry.id == delivery_id && entry.status == "queued"));
    state.entries.len() != before
}

/// Moves one queued entry to the front of the queued line (right after
/// any running head), which is what the app's steer action asks for.
pub async fn steer(agent_id: &str, delivery_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    let Some(index) = state
        .entries
        .iter()
        .position(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return false;
    };
    let entry = state.entries.remove(index);
    let insert_at = state
        .entries
        .iter()
        .position(|existing| existing.status == "queued")
        .unwrap_or(state.entries.len());
    state.entries.insert(insert_at, entry);
    true
}

/// Reorders the queued entries: ids named in `delivery_ids` come first in
/// that order, the rest keep their relative order. A running head stays.
pub async fn reorder(agent_id: &str, delivery_ids: &[String]) {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return;
    };
    let running: Vec<QueuedMessage> = state
        .entries
        .iter()
        .filter(|entry| entry.status == "running")
        .cloned()
        .collect();
    let mut queued: Vec<QueuedMessage> = state
        .entries
        .iter()
        .filter(|entry| entry.status != "running")
        .cloned()
        .collect();
    let mut ordered: Vec<QueuedMessage> = Vec::with_capacity(queued.len());
    for id in delivery_ids {
        if let Some(index) = queued.iter().position(|entry| entry.id == *id) {
            ordered.push(queued.remove(index));
        }
    }
    ordered.extend(queued);
    ordered.splice(0..0, running);
    state.entries = ordered;
}

/// Applies a text/attachment update to one queued entry and mirrors it
/// into the stored request body the worker will replay. `keep_attachment_ids`
/// filters the entry's current attachments (draft ids and summaries);
/// newly resolved drafts are appended. Returns false when the entry is
/// unknown or no longer queued.
pub async fn update(
    agent_id: &str,
    delivery_id: &str,
    text: Option<&str>,
    keep_attachment_ids: Option<&[String]>,
    new_summaries: Vec<Value>,
    new_draft_ids: Vec<String>,
) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    let Some(entry) = state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return false;
    };
    apply_update(
        entry,
        text,
        keep_attachment_ids,
        new_summaries,
        new_draft_ids,
    )
}

/// `queue/edit` begin: marks the entry as being edited under `edit_id`.
pub async fn edit_begin(agent_id: &str, delivery_id: &str, edit_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    match state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    {
        Some(entry) => {
            entry.editing = true;
            entry.edit_id = Some(edit_id.to_string());
            true
        }
        None => false,
    }
}

/// `queue/edit` cancel: clears the edit mark when `edit_id` matches.
pub async fn edit_cancel(agent_id: &str, delivery_id: &str, edit_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    match state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    {
        Some(entry) if entry.edit_id.as_deref() == Some(edit_id) => {
            entry.editing = false;
            entry.edit_id = None;
            true
        }
        _ => false,
    }
}

/// `queue/edit` retain-attachments: swaps the entry's attachment drafts
/// while an edit session is open. Returns false on unknown entry or a
/// stale `edit_id`.
pub async fn edit_retain(
    agent_id: &str,
    delivery_id: &str,
    edit_id: &str,
    new_summaries: Vec<Value>,
    new_draft_ids: Vec<String>,
) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    let Some(entry) = state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return false;
    };
    if entry.edit_id.as_deref() != Some(edit_id) {
        return false;
    }
    entry.attachments = new_summaries;
    entry.attachment_draft_ids = new_draft_ids;
    if let Some(map) = entry.body.as_object_mut() {
        map.insert(
            "attachmentDraftIds".to_string(),
            json!(entry.attachment_draft_ids),
        );
    }
    true
}

/// `queue/edit` save: applies text/attachments and closes the session.
/// Returns false on unknown entry or a stale `edit_id`.
#[allow(clippy::too_many_arguments)]
pub async fn edit_save(
    agent_id: &str,
    delivery_id: &str,
    edit_id: &str,
    text: &str,
    keep_attachment_ids: &[String],
    new_summaries: Vec<Value>,
    new_draft_ids: Vec<String>,
) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    let Some(entry) = state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return false;
    };
    if entry.edit_id.as_deref() != Some(edit_id) {
        return false;
    }
    entry.editing = false;
    entry.edit_id = None;
    apply_update(
        entry,
        Some(text),
        Some(keep_attachment_ids),
        new_summaries,
        new_draft_ids,
    )
}

/// Shared text/attachment application for `update` and edit-save. Split
/// from `update` so the edit-id check above can borrow the entry once.
fn apply_update(
    entry: &mut QueuedMessage,
    text: Option<&str>,
    keep_attachment_ids: Option<&[String]>,
    new_summaries: Vec<Value>,
    new_draft_ids: Vec<String>,
) -> bool {
    if let Some(text) = text {
        entry.text = text.to_string();
        if let Some(map) = entry.body.as_object_mut() {
            map.insert("text".to_string(), json!(text));
        }
    }
    if keep_attachment_ids.is_some() || !new_summaries.is_empty() {
        let keep = keep_attachment_ids.unwrap_or(&[]);
        let summary_id = |summary: &Value| {
            summary
                .get("id")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string()
        };
        let mut summaries: Vec<Value> = entry
            .attachments
            .iter()
            .filter(|summary| keep.iter().any(|id| *id == summary_id(summary)))
            .cloned()
            .collect();
        let mut draft_ids: Vec<String> = entry
            .attachment_draft_ids
            .iter()
            .filter(|id| keep.iter().any(|kept| kept == *id))
            .cloned()
            .collect();
        summaries.extend(new_summaries);
        draft_ids.extend(new_draft_ids);
        entry.attachments = summaries;
        entry.attachment_draft_ids = draft_ids;
        if let Some(map) = entry.body.as_object_mut() {
            map.insert(
                "attachmentDraftIds".to_string(),
                json!(entry.attachment_draft_ids),
            );
        }
    }
    true
}
