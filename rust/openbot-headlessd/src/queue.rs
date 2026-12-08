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
    /// Bumped every time a worker claims the slot. A worker records the
    /// epoch it claimed and hands it back when it dies; the reclaim path
    /// only touches the slot when the epoch still matches, so a dead
    /// worker can never clear the slot of the live worker that replaced it.
    pub worker_epoch: u64,
}

/// A dead worker's pending cleanup: which agent, which epoch it owned, and
/// the delivery it had marked running. Recorded by `QueueWorkerGuard::drop`
/// (which cannot await) and applied by the next `claim_worker_epoch` —
/// lazy reclaim instead of spawning a runtime from inside `Drop`.
struct StaleWorker {
    agent_id: String,
    epoch: u64,
    delivery_id: Option<String>,
}

static STALE_WORKERS: std::sync::OnceLock<std::sync::Mutex<Vec<StaleWorker>>> =
    std::sync::OnceLock::new();

fn stale_workers() -> &'static std::sync::Mutex<Vec<StaleWorker>> {
    STALE_WORKERS.get_or_init(|| std::sync::Mutex::new(Vec::new()))
}

/// Records that a worker died without running its async cleanup. Safe to
/// call from `Drop` during panic unwinding: it only pushes onto a std
/// mutex (no runtime, no await, no allocation panic path beyond the Vec).
pub fn note_stale_worker(agent_id: &str, epoch: u64, delivery_id: Option<&str>) {
    if let Ok(mut pending) = stale_workers().lock() {
        pending.push(StaleWorker {
            agent_id: agent_id.to_string(),
            epoch,
            delivery_id: delivery_id.map(str::to_string),
        });
    }
}

/// Applies every pending stale note for the queues currently held. Called
/// with the queue lock already taken, so the reset is one critical section
/// and cannot race a live worker of the same epoch.
fn reclaim_stale(guard: &mut HashMap<String, QueueState>) {
    let Ok(mut pending) = stale_workers().lock() else {
        return;
    };
    for note in pending.drain(..) {
        let Some(state) = guard.get_mut(&note.agent_id) else {
            continue;
        };
        // A newer worker already owns the slot: its cleanup is not ours.
        if state.worker_epoch != note.epoch {
            continue;
        }
        if let Some(delivery_id) = note.delivery_id.as_deref() {
            if let Some(entry) = state
                .entries
                .iter_mut()
                .find(|entry| entry.id == delivery_id && entry.status == "running")
            {
                entry.status = "queued".to_string();
            }
        }
        state.worker_running = false;
        // Invalidate the dead epoch so a duplicated note is a no-op.
        state.worker_epoch = state.worker_epoch.wrapping_add(1);
    }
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

/// Agent ids whose queue currently holds deliveries, in sorted order.
/// Used by the `agent-active-queues-v1` listing when the request names
/// no agents; empty queues are never returned.
pub async fn active_agents() -> Vec<String> {
    let guard = queues().lock().await;
    let mut ids: Vec<String> = guard
        .iter()
        .filter(|(_, state)| !state.entries.is_empty())
        .map(|(agent_id, _)| agent_id.clone())
        .collect();
    ids.sort();
    ids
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

/// Claims the worker slot for an agent with runnable work. Returns the epoch
/// the caller now owns, or `None` when a worker is already running or
/// nothing can run yet; the caller spawns the drain loop only on `Some`.
/// Also applies cleanup left behind by workers that died without awaiting
/// (see `note_stale_worker`).
pub async fn claim_worker_epoch(agent_id: &str) -> Option<u64> {
    let mut guard = queues().lock().await;
    reclaim_stale(&mut guard);
    let Some(state) = guard.get_mut(agent_id) else {
        return None;
    };
    if state.worker_running || runnable_head(state).is_none() {
        return None;
    }
    state.worker_running = true;
    state.worker_epoch = state.worker_epoch.wrapping_add(1);
    Some(state.worker_epoch)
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

/// Marks a queued entry running (after the turn lock was taken). An entry
/// held by an open `queue/edit` session is refused: the app owns it until
/// the session ends, and flipping it to `running` would make `edit_save`
/// answer 404 for an edit the user already made.
pub async fn mark_running(agent_id: &str, delivery_id: &str) -> bool {
    let mut guard = queues().lock().await;
    let Some(state) = guard.get_mut(agent_id) else {
        return false;
    };
    match state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued" && !entry.editing)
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

#[cfg(test)]
mod tests {
    use super::*;

    /// Fresh agent id per test: the queue store is process-wide, so tests
    /// must never share an agent or they would observe each other's slot.
    fn unique(tag: &str) -> String {
        use std::sync::atomic::{AtomicU64, Ordering};
        static SEQ: AtomicU64 = AtomicU64::new(0);
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        format!("{tag}-{nanos}-{}", SEQ.fetch_add(1, Ordering::Relaxed))
    }

    fn entry(id: &str) -> QueuedMessage {
        QueuedMessage {
            id: id.to_string(),
            message_id: format!("m-{id}"),
            client_message_id: None,
            text: "hi".to_string(),
            attachments: Vec::new(),
            attachment_draft_ids: Vec::new(),
            reply_to_message_id: None,
            status: "queued".to_string(),
            editing: false,
            edit_id: None,
            turn_id: None,
            created_at: "2026-01-01T00:00:00.000Z".to_string(),
            body: json!({ "text": "hi" }),
        }
    }

    /// The worker peeks the head, then the app opens an edit session before
    /// the worker marks it running. `mark_running` must refuse, otherwise the
    /// entry turns `running` under the app's edit and `edit_save` answers 404
    /// for an edit the user already made.
    #[tokio::test]
    async fn an_open_edit_session_blocks_marking_the_entry_running() {
        let agent = unique("q-edit");
        enqueue(&agent, entry("d1")).await;
        assert!(edit_begin(&agent, "d1", "e1").await);

        assert!(!mark_running(&agent, "d1").await, "edited entry must not run");
        assert_eq!(snapshot(&agent).await["deliveries"][0]["status"], "queued");

        // The edit completes, then the entry is runnable again.
        assert!(edit_save(&agent, "d1", "e1", "edited", &[], Vec::new(), Vec::new()).await);
        assert!(mark_running(&agent, "d1").await);
        finish(&agent, "d1").await;
        release_worker(&agent).await;
    }

    /// A worker that died without awaiting leaves a stale note. Only the note
    /// carrying the epoch that still owns the slot may reset it; an older
    /// epoch must not clear the slot of the worker that replaced it.
    #[tokio::test]
    async fn a_dead_worker_is_reclaimed_only_for_its_own_epoch() {
        let agent = unique("q-stale");
        enqueue(&agent, entry("d1")).await;
        let epoch = claim_worker_epoch(&agent).await.expect("first claim");
        assert!(mark_running(&agent, "d1").await);

        // Stale note from a *previous* worker: the slot stays with us.
        note_stale_worker(&agent, epoch.wrapping_sub(1), Some("d1"));
        assert!(claim_worker_epoch(&agent).await.is_none(), "slot still held");
        assert_eq!(snapshot(&agent).await["deliveries"][0]["status"], "running");

        // Our own note: the running entry goes back to queued and the next
        // claim gets a new epoch.
        note_stale_worker(&agent, epoch, Some("d1"));
        let next = claim_worker_epoch(&agent).await.expect("reclaimed slot");
        assert_ne!(next, epoch, "a reclaim must mint a new epoch");
        assert_eq!(snapshot(&agent).await["deliveries"][0]["status"], "queued");

        finish(&agent, "d1").await;
        release_worker(&agent).await;
    }
}
