//! Per-agent message queue for the remote RPC surface.
//!
//! While a chat turn is running, further `POST /v1/agents/<id>/messages`
//! calls are enqueued here instead of blocking on the turn lock: the caller
//! gets the usual 202 queued receipt at once and a worker (spawned from
//! `rpc.rs`, which owns the turn executor) drains the queue in order.
//! Entries live in memory, keyed by agent id in a process-wide store so
//! `rpc::Ctx` does not change shape, and are mirrored to
//! `projection_queue_deliveries` (`queue_store.rs`) so a host restart
//! resumes the pending line instead of dropping it. A mirror *write*
//! failure is reported to the caller (the route answers 500) and the
//! in-memory mutation is rolled back, so the app is never told a queued
//! message or an edit is durable when it is not; a mirror *read*
//! (hydration) failure is still logged and memory stays authoritative
//! for reads. While a queue hold exists (`hold.rs`, queue-hold-v1) no
//! worker may claim or drain the line: the entries wait until the hold
//! is cleared and the caller re-triggers the worker.
//!
//! Wire shapes follow the app contract (`QueueSnapshot` / `QueueDelivery`
//! in `ipc-queue.ts`, projected to v1 wire keys by the client adapters):
//! both `agentId`/`botId` and `recipientAgentId`/`recipientBotId` keys are
//! emitted because this host serves the current shapes while its events and
//! receipts already use the wire keys.

use std::collections::HashMap;
use std::sync::Arc;

use serde_json::{json, Value};
use tokio::sync::{Mutex, OwnedMutexGuard};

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
    /// The persisted deliveries of this agent were already read in this
    /// process. Set before the read so a broken mirror is not retried on
    /// every queue operation.
    pub hydrated: bool,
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

/// Locks the stale-note list, recovering from poison. A panic while
/// holding this lock (e.g. inside a worker `Drop` during unwinding)
/// must not wedge every later note/reclaim: the list is plain data
/// with no invariant a panic can break, and discarding a note would
/// leave `worker_running` stuck true forever. Every access goes
/// through here so one poisoned lock heals on first use.
fn lock_stale() -> std::sync::MutexGuard<'static, Vec<StaleWorker>> {
    stale_workers()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
}

/// Records that a worker died without running its async cleanup. Safe to
/// call from `Drop` during panic unwinding: it only pushes onto a std
/// mutex (no runtime, no await, no allocation panic path beyond the Vec).
pub fn note_stale_worker(agent_id: &str, epoch: u64, delivery_id: Option<&str>) {
    lock_stale().push(StaleWorker {
        agent_id: scoped_key(agent_id).into_owned(),
        epoch,
        delivery_id: delivery_id.map(str::to_string),
    });
}

/// Applies pending stale notes for one agent's queue. Called with that
/// agent's lock already taken, so the reset is one critical section and
/// cannot race a live worker of the same epoch. Notes for other agents
/// stay pending until their own queue is next touched (the only moment
/// their state is observable anyway).
fn reclaim_stale_for(key: &str, state: &mut QueueState) {
    let mut pending = lock_stale();
    let notes: Vec<StaleWorker> = pending.drain(..).collect();
    for note in notes {
        if note.agent_id != key {
            pending.push(note);
            continue;
        }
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

/// Namespaces whose persisted agent list was already scanned by
/// `active_agents` in this process (production: the single `None`
/// namespace; tests: one entry per `TestQueue`). The scan hydrates
/// agents with persisted deliveries that this process has not touched
/// yet — after a restart they would otherwise be invisible to the
/// active-queues listing until some per-agent access hydrated them.
/// Once per namespace is enough: rows only appear later through
/// `enqueue`, which creates the in-memory state itself.
static ACTIVE_SCAN_DONE: std::sync::OnceLock<
    std::sync::Mutex<std::collections::HashSet<Option<String>>>,
> = std::sync::OnceLock::new();

fn active_scan_done() -> &'static std::sync::Mutex<std::collections::HashSet<Option<String>>> {
    ACTIVE_SCAN_DONE.get_or_init(|| std::sync::Mutex::new(std::collections::HashSet::new()))
}

/// One lock per agent queue. The process-wide map lock is a plain std
/// mutex held only long enough to clone a handle — never across an
/// `await`, and in particular never across SQLite: a slow mirror write
/// for one agent blocks only that agent's queue operations, not every
/// agent's snapshot/enqueue/claim.
type QueueHandle = Arc<Mutex<QueueState>>;

static QUEUES: std::sync::OnceLock<std::sync::Mutex<HashMap<String, QueueHandle>>> =
    std::sync::OnceLock::new();

fn lock_queues() -> std::sync::MutexGuard<'static, HashMap<String, QueueHandle>> {
    QUEUES
        .get_or_init(|| std::sync::Mutex::new(HashMap::new()))
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
}

/// Handle for `key`, creating the (empty, unhydrated) queue on first use.
fn queue_handle(key: &str) -> QueueHandle {
    lock_queues()
        .entry(key.to_string())
        .or_insert_with(|| Arc::new(Mutex::new(QueueState::default())))
        .clone()
}

/// Handle for `key` only if the queue already exists (operations that
/// must not conjure a queue for an unknown agent).
fn existing_handle(key: &str) -> Option<QueueHandle> {
    lock_queues().get(key).cloned()
}

/// Locks one agent's queue, returning its store key alongside the guard
/// (the key is what stale-worker notes are addressed by).
async fn agent_state(agent_id: &str) -> (String, OwnedMutexGuard<QueueState>) {
    let key = scoped_key(agent_id).into_owned();
    let guard = queue_handle(&key).lock_owned().await;
    (key, guard)
}

/// Test-only namespace prefix for the process-wide stores above, set by
/// `TestQueue`. Production always sees `None` and keys both stores by
/// the bare agent id, exactly as before.
#[cfg(not(test))]
fn test_namespace() -> Option<String> {
    None
}

#[cfg(test)]
fn test_namespace() -> Option<String> {
    TEST_QUEUE_NAMESPACE.with(|slot| slot.borrow().clone())
}

/// Key under which an agent lives in `QUEUES` and `STALE_WORKERS`: the
/// bare agent id in production, namespaced per test under `cfg(test)`
/// so parallel tests may reuse the same agent id without observing each
/// other's queue, worker slot or stale notes. Only the in-memory keys
/// are scoped — the disk mirror keeps the bare id (each test already
/// injects its own scratch database) and wire shapes keep emitting it.
#[cfg(not(test))]
fn scoped_key(agent_id: &str) -> std::borrow::Cow<'_, str> {
    std::borrow::Cow::Borrowed(agent_id)
}

#[cfg(test)]
fn scoped_key(agent_id: &str) -> std::borrow::Cow<'_, str> {
    match test_namespace() {
        Some(namespace) => std::borrow::Cow::Owned(format!("{namespace}{agent_id}")),
        None => std::borrow::Cow::Borrowed(agent_id),
    }
}

/// Agent id a store key stands for, for listings that report ids back:
/// `None` for another test's namespaced key, which this caller must
/// never observe. Production keys are bare ids and always report.
#[cfg(not(test))]
fn visible_agent_id(key: &str) -> Option<String> {
    Some(key.to_string())
}

#[cfg(test)]
fn visible_agent_id(key: &str) -> Option<String> {
    match test_namespace() {
        Some(namespace) => key.strip_prefix(&namespace).map(str::to_string),
        // No namespace of our own (e.g. the worker test): namespaced
        // keys belong to parallel queue tests, not to this caller.
        None if key.starts_with('\u{1f}') => None,
        None => Some(key.to_string()),
    }
}

#[cfg(test)]
thread_local! {
    /// Namespace of the test running on this thread. Same assumption
    /// as `queue_store::ScratchDb`: each `#[tokio::test]` runs on its
    /// own thread with a current-thread runtime, so the slot never
    /// crosses between tests.
    static TEST_QUEUE_NAMESPACE: std::cell::RefCell<Option<String>> =
        const { std::cell::RefCell::new(None) };
}

/// RAII guard giving one test its own slice of the process-wide queue
/// map and stale-note list: every queue operation the test makes keys
/// by a namespace unique to this guard, so tests can reuse the same
/// agent (and delivery) ids in parallel. On drop the guard removes
/// only its own namespace — never another test's state — and restores
/// the previous namespace, so guards may nest.
#[cfg(test)]
struct TestQueue {
    namespace: String,
    previous: Option<String>,
}

#[cfg(test)]
impl TestQueue {
    fn new() -> Self {
        use std::sync::atomic::{AtomicU64, Ordering};
        static SEQ: AtomicU64 = AtomicU64::new(0);
        // The unit-separator framing cannot appear in a real agent id,
        // so a namespaced key is always recognizable as one.
        let namespace = format!(
            "\u{1f}openbot-queue-test-{}\u{1f}",
            SEQ.fetch_add(1, Ordering::Relaxed)
        );
        let previous =
            TEST_QUEUE_NAMESPACE.with(|slot| slot.borrow_mut().replace(namespace.clone()));
        Self {
            namespace,
            previous,
        }
    }
}

#[cfg(test)]
impl Drop for TestQueue {
    fn drop(&mut self) {
        TEST_QUEUE_NAMESPACE.with(|slot| *slot.borrow_mut() = self.previous.take());
        lock_stale().retain(|note| !note.agent_id.starts_with(&self.namespace));
        // The map lock is a plain std mutex never held across an await,
        // so cleanup here is exact: only this guard's namespace goes.
        // (A handle cloned by an in-flight operation keeps its state
        // alive until that operation ends; the namespace is never
        // reused, so no later test can observe it either way.)
        lock_queues().retain(|key, _| !key.starts_with(&self.namespace));
    }
}

/// Returns the agent's queue, reading the persisted deliveries the first
/// time this process touches it. Rows found on disk go in front, in stored
/// order, and anything already queued in memory follows. A failed read is
/// logged once and leaves memory authoritative, so the queue never breaks
/// a turn because of the disk.
async fn hydrated_state<'a>(state: &'a mut QueueState, agent_id: &str) -> &'a mut QueueState {
    if !state.hydrated {
        state.hydrated = true;
        match crate::queue_store::load(agent_id).await {
            Ok(entries) => {
                let mut loaded: Vec<QueuedMessage> = entries
                    .into_iter()
                    .filter(|entry| !state.entries.iter().any(|known| known.id == entry.id))
                    .collect();
                if !loaded.is_empty() {
                    loaded.append(&mut state.entries);
                    state.entries = loaded;
                }
            }
            Err(_) => eprintln!("queue: hydration failed; keeping memory only"),
        }
    }
    state
}

/// Drops one agent's in-memory queue, simulating a host restart. The disk
/// mirror is left untouched, so the next queue access rehydrates it.
#[cfg(test)]
pub async fn forget_agent_for_test(agent_id: &str) {
    let key = scoped_key(agent_id);
    lock_stale().retain(|note| note.agent_id != *key);
    // A simulated restart also forgets the active-agents scan, so the
    // next listing re-discovers persisted agents from the mirror.
    if let Ok(mut done) = active_scan_done().lock() {
        done.remove(&test_namespace());
    }
    lock_queues().remove(&*key);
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
/// Applies any pending stale-worker reclaim first, so a dead worker's
/// `running` entry does not keep reporting `running` until the next
/// claim happens to run.
pub async fn snapshot(agent_id: &str) -> Value {
    let (key, mut guard) = agent_state(agent_id).await;
    reclaim_stale_for(&key, &mut guard);
    let state = hydrated_state(&mut guard, agent_id).await;
    snapshot_value(agent_id, &state.entries)
}

/// Agent ids whose queue currently holds deliveries, in sorted order.
/// Used by the `agent-active-queues-v1` listing when the request names
/// no agents; empty queues are never returned. The first listing in a
/// process also hydrates every agent with persisted deliveries (see
/// `ACTIVE_SCAN_DONE`), so a restart does not report `[]` while the
/// mirror still holds pending work; a failed scan is retried on the
/// next listing instead of being marked done.
pub async fn active_agents() -> Vec<String> {
    let namespace = test_namespace();
    let scan_needed = active_scan_done()
        .lock()
        .map(|done| !done.contains(&namespace))
        .unwrap_or(true);
    let persisted = if scan_needed {
        match crate::queue_store::agent_ids().await {
            Ok(ids) => Some(ids),
            Err(_) => {
                eprintln!("queue: active-agents scan failed; listing memory only");
                None
            }
        }
    } else {
        None
    };
    if let Some(ids) = &persisted {
        for agent_id in ids {
            // Create handles now; hydration below runs under each
            // agent's own lock, never under a global one.
            let _ = queue_handle(&scoped_key(agent_id));
        }
        if let Ok(mut done) = active_scan_done().lock() {
            done.insert(namespace);
        }
    }
    // Snapshot the handles under the map lock, then lock one agent at a
    // time: hydration SQLite for one agent never blocks another agent.
    let handles: Vec<(String, QueueHandle)> = lock_queues()
        .iter()
        .map(|(key, handle)| (key.clone(), handle.clone()))
        .collect();
    let mut ids: Vec<String> = Vec::new();
    for (key, handle) in handles {
        let Some(agent_id) = visible_agent_id(&key) else {
            continue;
        };
        let mut state = handle.lock_owned().await;
        reclaim_stale_for(&key, &mut state);
        let state = hydrated_state(&mut state, &agent_id).await;
        if !state.entries.is_empty() {
            ids.push(agent_id);
        }
    }
    ids.sort();
    ids
}

/// Appends an entry and returns its 1-based position. When the mirror
/// insert fails the entry is removed from memory again and the error is
/// returned: the caller must not answer a queued receipt for a delivery
/// a restart would silently drop.
pub async fn enqueue(
    agent_id: &str,
    entry: QueuedMessage,
) -> Result<usize, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    state.entries.push(entry.clone());
    let position = state.entries.len();
    if let Err(error) = crate::queue_store::insert(agent_id, &entry).await {
        eprintln!("queue: persist failed; entry rolled back");
        state.entries.retain(|known| known.id != entry.id);
        return Err(error);
    }
    Ok(position)
}

/// Looks up one delivery by id in an agent's queue. Used by the
/// `agent-queue-task-v1` route to turn a queued message into a task
/// (unknown ids are a 404).
pub async fn get(agent_id: &str, delivery_id: &str) -> Option<QueuedMessage> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    state
        .entries
        .iter()
        .find(|entry| entry.id == delivery_id)
        .cloned()
}

/// True while a worker is draining or any entry is waiting for the agent.
pub async fn is_busy(agent_id: &str) -> bool {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    state.worker_running || !state.entries.is_empty()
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
/// the caller now owns, or `None` when a worker is already running, nothing
/// can run yet, or a queue hold (queue-hold-v1, `hold::current`) is in
/// effect — the hold is the real stop, not just a snapshot projection, so
/// no new worker starts while it exists. The caller spawns the drain loop
/// only on `Some`, and re-triggers it when the hold is cleared
/// (`cancel-restart`). Also applies cleanup left behind by workers that
/// died without awaiting (see `note_stale_worker`).
pub async fn claim_worker_epoch(agent_id: &str) -> Option<u64> {
    if crate::hold::current(agent_id).is_some() {
        return None;
    }
    let (key, mut guard) = agent_state(agent_id).await;
    reclaim_stale_for(&key, &mut guard);
    let state = hydrated_state(&mut guard, agent_id).await;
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
    release_worker_epoch(agent_id, None).await
}

/// [`release_worker`] for the worker that claimed `epoch`: a stale loop
/// exiting late must never free the slot of the live worker that
/// replaced it (same ownership rule as stale-worker reclaim). Returns
/// false without touching the slot when the epoch no longer matches.
pub async fn release_worker_epoch(agent_id: &str, epoch: Option<u64>) -> bool {
    let key = scoped_key(agent_id);
    let Some(handle) = existing_handle(&key) else {
        return false;
    };
    let mut state = handle.lock_owned().await;
    if epoch.is_some_and(|epoch| epoch != state.worker_epoch) {
        return false;
    }
    // A hold set while this worker was already claimed stops the drain
    // here instead of letting the loop spin on a held head: the slot is
    // freed and the loop exits; clearing the hold re-triggers a worker.
    if crate::hold::current(agent_id).is_some() {
        state.worker_running = false;
        return false;
    }
    if runnable_head(&state).is_some() {
        return true;
    }
    state.worker_running = false;
    false
}

/// Clones the runnable head without marking it. The worker marks it
/// running only once the turn lock is actually acquired, so the snapshot
/// never claims `running` for a turn still waiting behind another one.
pub async fn peek_head(agent_id: &str) -> Option<QueuedMessage> {
    // Held line (queue-hold-v1): nothing is runnable until the hold
    // clears, even for a worker claimed before the hold was set. The
    // loop then exits through `release_worker`, which frees the slot.
    if crate::hold::current(agent_id).is_some() {
        return None;
    }
    let (_key, mut guard) = agent_state(agent_id).await;
    runnable_head(hydrated_state(&mut guard, agent_id).await).cloned()
}

/// Marks the runnable head running (after the turn lock was taken).
/// Only the head may be marked: if a steer/reorder/cancel moved another
/// entry in front between `peek_head` and here, this entry must wait
/// its turn instead of jumping the line. An entry held by an open
/// `queue/edit` session is likewise refused: the app owns it until the
/// session ends, and flipping it to `running` would make `edit_save`
/// answer 404 for an edit the user already made.
pub async fn mark_running(agent_id: &str, delivery_id: &str) -> bool {
    // A hold set between `peek_head` and here still wins: the entry
    // stays queued and the worker loop exits via `peek_head`/`release`.
    if crate::hold::current(agent_id).is_some() {
        return false;
    }
    let key = scoped_key(agent_id);
    let Some(handle) = existing_handle(&key) else {
        return false;
    };
    let mut state = handle.lock_owned().await;
    let is_head = runnable_head(&state).is_some_and(|head| head.id == delivery_id);
    if !is_head {
        return false;
    }
    state.entries[0].status = "running".to_string();
    true
}

/// Removes a finished entry (idempotent: cancel may have beaten it). The
/// mirrored row goes with it, so a restart does not run the turn again.
/// The entry leaves memory first and is never put back — the turn
/// already ran, and resurrecting it would run it twice — but a mirror
/// delete that still fails after bounded retries is returned as `Err`,
/// not swallowed: the caller logs it knowing the row may reappear (and
/// re-run) after a restart, instead of success being reported silently.
pub async fn finish(agent_id: &str, delivery_id: &str) -> Result<(), openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    guard.entries.retain(|entry| entry.id != delivery_id);
    // The per-agent lock stays held across the delete so a same-id
    // re-enqueue cannot slip in and have its row deleted by this call;
    // other agents are unaffected.
    let mut last_error = None;
    for attempt in 0..3 {
        if attempt > 0 {
            tokio::time::sleep(std::time::Duration::from_millis(100 * attempt)).await;
        }
        match crate::queue_store::delete(agent_id, delivery_id).await {
            Ok(()) => return Ok(()),
            Err(error) => last_error = Some(error),
        }
    }
    eprintln!("queue: mirror delete failed after retries; the row may survive a restart");
    Err(last_error.expect("three failed attempts record an error"))
}

/// Cancels one queued (not running) entry. `Ok(false)` is the unknown /
/// no-longer-queued case (404); a mirror delete failure is `Err` and the
/// entry is restored in memory, so the route answers 500 instead of a
/// success a restart would undo.
pub async fn cancel(agent_id: &str, delivery_id: &str) -> Result<bool, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    let Some(index) = state
        .entries
        .iter()
        .position(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return Ok(false);
    };
    let removed = state.entries.remove(index);
    if let Err(error) = crate::queue_store::delete(agent_id, delivery_id).await {
        eprintln!("queue: mirror delete failed; cancel rolled back");
        state.entries.insert(index, removed);
        return Err(error);
    }
    Ok(true)
}

/// Moves one queued entry to the front of the queued line (right after
/// any running head), which is what the app's steer action asks for.
pub async fn steer(agent_id: &str, delivery_id: &str) -> Result<bool, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    let Some(index) = state
        .entries
        .iter()
        .position(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return Ok(false);
    };
    let before = state.entries.clone();
    let entry = state.entries.remove(index);
    let insert_at = state
        .entries
        .iter()
        .position(|existing| existing.status == "queued")
        .unwrap_or(state.entries.len());
    state.entries.insert(insert_at, entry);
    if let Err(error) = crate::queue_store::save_positions(agent_id, &state.entries).await {
        eprintln!("queue: mirror reorder failed; steer rolled back");
        state.entries = before;
        return Err(error);
    }
    Ok(true)
}

/// Reorders the queued entries: ids named in `delivery_ids` come first in
/// that order, the rest keep their relative order. A running head stays.
pub async fn reorder(
    agent_id: &str,
    delivery_ids: &[String],
) -> Result<(), openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    let before = state.entries.clone();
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
    if let Err(error) = crate::queue_store::save_positions(agent_id, &state.entries).await {
        eprintln!("queue: mirror reorder failed; reorder rolled back");
        state.entries = before;
        return Err(error);
    }
    Ok(())
}

/// Applies a text/attachment update to one queued entry and mirrors it
/// into the stored request body the worker will replay. `keep_attachment_ids`
/// filters the entry's current attachments (draft ids and summaries);
/// newly resolved drafts are appended. `Ok(false)` when the entry is
/// unknown or no longer queued; a mirror failure is `Err` with the entry
/// restored, so the route answers 500 instead of a phantom save.
pub async fn update(
    agent_id: &str,
    delivery_id: &str,
    text: Option<&str>,
    keep_attachment_ids: Option<&[String]>,
    new_summaries: Vec<Value>,
    new_draft_ids: Vec<String>,
) -> Result<bool, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    let Some(index) = state
        .entries
        .iter()
        .position(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return Ok(false);
    };
    let before = state.entries[index].clone();
    if !apply_update(
        &mut state.entries[index],
        text,
        keep_attachment_ids,
        new_summaries,
        new_draft_ids,
    ) {
        state.entries[index] = before;
        return Ok(false);
    }
    if let Err(error) = persist_entry(agent_id, state, index).await {
        eprintln!("queue: mirror write failed; update rolled back");
        state.entries[index] = before;
        return Err(error);
    }
    Ok(true)
}

/// `queue/edit` begin: marks the entry as being edited under `edit_id`.
/// In-memory only (an open edit session never survives a restart), so it
/// cannot fail on the mirror; the `Result` keeps the route uniform.
pub async fn edit_begin(
    agent_id: &str,
    delivery_id: &str,
    edit_id: &str,
) -> Result<bool, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    match state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    {
        Some(entry) => {
            entry.editing = true;
            entry.edit_id = Some(edit_id.to_string());
            Ok(true)
        }
        None => Ok(false),
    }
}

/// `queue/edit` cancel: clears the edit mark when `edit_id` matches.
/// In-memory only, like `edit_begin`.
pub async fn edit_cancel(
    agent_id: &str,
    delivery_id: &str,
    edit_id: &str,
) -> Result<bool, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    match state
        .entries
        .iter_mut()
        .find(|entry| entry.id == delivery_id && entry.status == "queued")
    {
        Some(entry) if entry.edit_id.as_deref() == Some(edit_id) => {
            entry.editing = false;
            entry.edit_id = None;
            Ok(true)
        }
        _ => Ok(false),
    }
}

/// `queue/edit` retain-attachments: swaps the entry's attachment drafts
/// while an edit session is open. `Ok(false)` on unknown entry or a
/// stale `edit_id`; a mirror failure is `Err` with the entry restored.
pub async fn edit_retain(
    agent_id: &str,
    delivery_id: &str,
    edit_id: &str,
    new_summaries: Vec<Value>,
    new_draft_ids: Vec<String>,
) -> Result<bool, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    let Some(index) = state
        .entries
        .iter()
        .position(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return Ok(false);
    };
    let before = state.entries[index].clone();
    let entry = &mut state.entries[index];
    if entry.edit_id.as_deref() != Some(edit_id) {
        return Ok(false);
    }
    entry.attachments = new_summaries;
    entry.attachment_draft_ids = new_draft_ids;
    if let Some(map) = entry.body.as_object_mut() {
        map.insert(
            "attachmentDraftIds".to_string(),
            json!(entry.attachment_draft_ids),
        );
    }
    if let Err(error) = persist_entry(agent_id, state, index).await {
        eprintln!("queue: mirror write failed; edit retain rolled back");
        state.entries[index] = before;
        return Err(error);
    }
    Ok(true)
}

/// `queue/edit` save: applies text/attachments and closes the session.
/// `Ok(false)` on unknown entry or a stale `edit_id`; a mirror failure
/// is `Err` with the entry (edit session included) restored.
#[allow(clippy::too_many_arguments)]
pub async fn edit_save(
    agent_id: &str,
    delivery_id: &str,
    edit_id: &str,
    text: &str,
    keep_attachment_ids: &[String],
    new_summaries: Vec<Value>,
    new_draft_ids: Vec<String>,
) -> Result<bool, openbot_core::SqliteError> {
    let (_key, mut guard) = agent_state(agent_id).await;
    let state = hydrated_state(&mut guard, agent_id).await;
    let Some(index) = state
        .entries
        .iter()
        .position(|entry| entry.id == delivery_id && entry.status == "queued")
    else {
        return Ok(false);
    };
    let before = state.entries[index].clone();
    let entry = &mut state.entries[index];
    if entry.edit_id.as_deref() != Some(edit_id) {
        return Ok(false);
    }
    entry.editing = false;
    entry.edit_id = None;
    if !apply_update(
        entry,
        Some(text),
        Some(keep_attachment_ids),
        new_summaries,
        new_draft_ids,
    ) {
        state.entries[index] = before;
        return Ok(false);
    }
    if let Err(error) = persist_entry(agent_id, state, index).await {
        eprintln!("queue: mirror write failed; edit save rolled back");
        state.entries[index] = before;
        return Err(error);
    }
    Ok(true)
}

/// Mirrors one in-memory entry to disk after an edit. The error is the
/// caller's to report (500 + rollback): an edit the app saw saved must
/// survive a restart, not live in memory only.
async fn persist_entry(
    agent_id: &str,
    state: &QueueState,
    index: usize,
) -> Result<(), openbot_core::SqliteError> {
    let Some(entry) = state.entries.get(index) else {
        return Ok(());
    };
    crate::queue_store::update(agent_id, entry).await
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

    // Every test below deliberately reuses the same agent id (and
    // mostly the same delivery ids): `TestQueue` namespaces the
    // process-wide in-memory map and stale-note list per test, and
    // `ScratchDb` gives each test its own disk mirror, so parallel
    // tests observe only their own queue, worker slot and notes.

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
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        assert!(edit_begin(&agent, "d1", "e1").await.expect("edit begin"));

        assert!(
            !mark_running(&agent, "d1").await,
            "edited entry must not run"
        );
        assert_eq!(snapshot(&agent).await["deliveries"][0]["status"], "queued");

        // The edit completes, then the entry is runnable again.
        assert!(
            edit_save(&agent, "d1", "e1", "edited", &[], Vec::new(), Vec::new())
                .await
                .expect("edit save")
        );
        assert!(mark_running(&agent, "d1").await);
        finish(&agent, "d1").await.expect("finish");
        release_worker(&agent).await;
    }

    /// A worker that died without awaiting leaves a stale note. Only the note
    /// carrying the epoch that still owns the slot may reset it; an older
    /// epoch must not clear the slot of the worker that replaced it.
    #[tokio::test]
    async fn a_dead_worker_is_reclaimed_only_for_its_own_epoch() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        let epoch = claim_worker_epoch(&agent).await.expect("first claim");
        assert!(mark_running(&agent, "d1").await);

        // Stale note from a *previous* worker: the slot stays with us.
        note_stale_worker(&agent, epoch.wrapping_sub(1), Some("d1"));
        assert!(
            claim_worker_epoch(&agent).await.is_none(),
            "slot still held"
        );
        assert_eq!(snapshot(&agent).await["deliveries"][0]["status"], "running");

        // Our own note: the running entry goes back to queued and the next
        // claim gets a new epoch.
        note_stale_worker(&agent, epoch, Some("d1"));
        let next = claim_worker_epoch(&agent).await.expect("reclaimed slot");
        assert_ne!(next, epoch, "a reclaim must mint a new epoch");
        assert_eq!(snapshot(&agent).await["deliveries"][0]["status"], "queued");

        finish(&agent, "d1").await.expect("finish");
        release_worker(&agent).await;
    }

    /// A restart loses memory, not the pending line: the first access of an
    /// agent rehydrates the delivery it left queued, with the same id, text
    /// and position the app already saw.
    #[tokio::test]
    async fn a_restart_rehydrates_the_pending_delivery() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        let mut queued = entry("d-persist");
        queued.text = "persisted text".to_string();
        queued.client_message_id = Some("client-persist".to_string());
        queued.body = json!({"text": "persisted text", "clientMessageId": "client-persist"});
        enqueue(&agent, queued).await.expect("enqueue");

        forget_agent_for_test(&agent).await;
        let snapshot = snapshot(&agent).await;
        let deliveries = snapshot["deliveries"].as_array().expect("deliveries");
        assert_eq!(deliveries.len(), 1, "{snapshot}");
        assert_eq!(deliveries[0]["id"], "d-persist", "{snapshot}");
        assert_eq!(deliveries[0]["text"], "persisted text", "{snapshot}");
        assert_eq!(deliveries[0]["position"], 1, "{snapshot}");
        assert_eq!(deliveries[0]["status"], "queued", "{snapshot}");
        assert_eq!(
            deliveries[0]["clientMessageId"], "client-persist",
            "{snapshot}"
        );

        // The worker's replay body is rebuilt from the stored fields.
        let reloaded = get(&agent, "d-persist").await.expect("rehydrated entry");
        assert_eq!(reloaded.body["text"], "persisted text");
    }

    /// Finishing a turn removes its mirrored row, so a later restart does not
    /// replay a delivery the app already saw completed — and deliveries
    /// enqueued after that hole still reload in order.
    #[tokio::test]
    async fn finish_removes_the_persisted_row() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        enqueue(&agent, entry("d2")).await.expect("enqueue");
        finish(&agent, "d1").await.expect("finish");

        let rows = crate::queue_store::load(&agent).await.expect("load mirror");
        assert_eq!(rows.len(), 1, "finish must delete only the finished row");
        assert_eq!(rows[0].id, "d2");

        // The in-memory line lost only the finished entry.
        forget_agent_for_test(&agent).await;
        assert_eq!(snapshot(&agent).await["deliveries"][0]["id"], "d2");

        // A delivery enqueued after the stored hole still reloads last.
        enqueue(&agent, entry("d3")).await.expect("enqueue");
        forget_agent_for_test(&agent).await;
        let snapshot = snapshot(&agent).await;
        let deliveries = snapshot["deliveries"].as_array().expect("deliveries");
        let ids: Vec<&str> = deliveries.iter().filter_map(|d| d["id"].as_str()).collect();
        assert_eq!(ids, vec!["d2", "d3"], "{snapshot}");
        let positions: Vec<u64> = deliveries
            .iter()
            .filter_map(|delivery| delivery["position"].as_u64())
            .collect();
        assert_eq!(positions, vec![1, 2], "{snapshot}");
    }

    /// An entry the app sent without a `clientMessageId` comes back without
    /// one (null on the wire) and the reloaded line keeps its order.
    #[tokio::test]
    async fn an_entry_without_client_message_id_rehydrates_null_and_keeps_order() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        let mut first = entry("d1");
        first.client_message_id = None;
        enqueue(&agent, first).await.expect("enqueue");
        let mut second = entry("d2");
        second.text = "second".to_string();
        second.client_message_id = Some("client-2".to_string());
        second.body = json!({"text": "second", "clientMessageId": "client-2"});
        enqueue(&agent, second).await.expect("enqueue");

        forget_agent_for_test(&agent).await;
        let snapshot = snapshot(&agent).await;
        let deliveries = snapshot["deliveries"].as_array().expect("deliveries");
        assert_eq!(deliveries.len(), 2, "{snapshot}");
        assert_eq!(deliveries[0]["id"], "d1", "{snapshot}");
        assert_eq!(deliveries[0]["position"], 1, "{snapshot}");
        assert_eq!(deliveries[0]["clientMessageId"], Value::Null, "{snapshot}");
        assert_eq!(deliveries[1]["id"], "d2", "{snapshot}");
        assert_eq!(deliveries[1]["position"], 2, "{snapshot}");
        assert_eq!(deliveries[1]["clientMessageId"], "client-2", "{snapshot}");
        assert!(get(&agent, "d1")
            .await
            .expect("rehydrated entry")
            .client_message_id
            .is_none());
    }

    /// The same agent id under two namespaces is two queues: the inner
    /// guard sees neither the outer entry nor its worker slot, and
    /// dropping it restores the outer queue untouched. Each namespace
    /// gets its own scratch database too, as parallel tests do — the
    /// disk mirror is keyed by the bare agent id.
    #[tokio::test]
    async fn the_same_agent_id_is_isolated_between_test_namespaces() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        let _epoch = claim_worker_epoch(&agent).await.expect("outer claim");

        let inner_db = crate::queue_store::ScratchDb::new();
        let inner_queue = TestQueue::new();
        assert_eq!(
            snapshot(&agent).await["deliveries"]
                .as_array()
                .expect("deliveries")
                .len(),
            0,
            "inner namespace must not observe the outer queue"
        );
        enqueue(&agent, entry("d2")).await.expect("enqueue");
        let _inner_epoch = claim_worker_epoch(&agent)
            .await
            .expect("inner claim despite the outer worker slot");
        let inner = snapshot(&agent).await;
        assert_eq!(inner["deliveries"][0]["id"], "d2", "{inner}");
        assert_eq!(inner["agentId"], "agent-1", "{inner}");
        drop(inner_queue);
        drop(inner_db);

        let outer = snapshot(&agent).await;
        assert_eq!(outer["deliveries"].as_array().expect("deliveries").len(), 1);
        assert_eq!(outer["deliveries"][0]["id"], "d1", "{outer}");
    }

    /// After a restart, a listing that names no agents must still find
    /// the agents whose deliveries only exist in the mirror: the first
    /// `active_agents` hydrates them instead of reporting `[]` until
    /// some per-agent access happens to run.
    #[tokio::test]
    async fn active_agents_hydrates_persisted_agents_after_a_restart() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");

        forget_agent_for_test(&agent).await;
        assert_eq!(
            active_agents().await,
            vec![agent.clone()],
            "persisted agent must be listed without a per-agent access first"
        );
        // Hydrated, not just listed: the snapshot serves the delivery,
        // and a second listing keeps reporting the agent.
        assert_eq!(snapshot(&agent).await["deliveries"][0]["id"], "d1");
        assert_eq!(active_agents().await, vec![agent.clone()]);

        finish(&agent, "d1").await.expect("finish");
        assert!(active_agents().await.is_empty());
    }

    /// Reclaim is not claim-only: a snapshot taken after a worker died
    /// already reports its entry back as `queued` and frees the slot,
    /// instead of showing `running` until the next claim.
    #[tokio::test]
    async fn snapshot_reclaims_a_dead_worker_without_a_claim() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        let epoch = claim_worker_epoch(&agent).await.expect("first claim");
        assert!(mark_running(&agent, "d1").await);

        note_stale_worker(&agent, epoch, Some("d1"));
        assert_eq!(
            snapshot(&agent).await["deliveries"][0]["status"],
            "queued",
            "snapshot must apply the stale reclaim"
        );
        // The note was consumed by the snapshot, so this claim only
        // succeeds if the snapshot also freed the worker slot.
        assert!(
            claim_worker_epoch(&agent).await.is_some(),
            "snapshot reclaim must free the worker slot"
        );

        finish(&agent, "d1").await.expect("finish");
        release_worker(&agent).await;
    }

    /// A panic while holding the stale-note lock poisons it; notes and
    /// reclaims after that must recover the list instead of discarding
    /// the note and leaving `worker_running` stuck true.
    #[tokio::test]
    async fn a_poisoned_stale_lock_still_records_and_reclaims() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        let epoch = claim_worker_epoch(&agent).await.expect("first claim");
        assert!(mark_running(&agent, "d1").await);

        let poisoner = std::thread::spawn(|| {
            let _held = lock_stale();
            panic!("poison the stale-note lock");
        });
        assert!(poisoner.join().is_err(), "poisoner thread must panic");

        note_stale_worker(&agent, epoch, Some("d1"));
        assert_eq!(
            snapshot(&agent).await["deliveries"][0]["status"],
            "queued",
            "note recorded after poison must still reclaim"
        );
        assert!(
            claim_worker_epoch(&agent).await.is_some(),
            "worker slot must not stay stuck after poison"
        );

        finish(&agent, "d1").await.expect("finish");
        release_worker(&agent).await;
    }

    /// Queue-hold-v1 has a real effect, not just a snapshot projection:
    /// while the hold exists no worker claims the line (and a worker
    /// claimed before the hold cannot peek/mark/release into a drain);
    /// clearing it makes the line claimable again, which is what
    /// `cancel-restart` re-triggers.
    #[tokio::test]
    async fn a_queue_hold_blocks_the_worker_until_cleared() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        // The hold store is process-wide keyed by the bare agent id (no
        // test namespace), so this test needs an agent id of its own.
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let agent = format!("agent-hold-{}-{nanos}", std::process::id());
        enqueue(&agent, entry("d1")).await.expect("enqueue");

        crate::hold::set_restart(&agent, "opencode");
        assert!(
            claim_worker_epoch(&agent).await.is_none(),
            "no worker may claim a held queue"
        );
        assert!(
            peek_head(&agent).await.is_none(),
            "held head is not runnable"
        );
        assert!(!mark_running(&agent, "d1").await, "held entry must not run");
        assert_eq!(snapshot(&agent).await["deliveries"][0]["status"], "queued");

        crate::hold::clear(&agent);
        assert!(
            claim_worker_epoch(&agent).await.is_some(),
            "clearing the hold makes the line claimable again"
        );
        assert!(peek_head(&agent).await.is_some());
        finish(&agent, "d1").await.expect("finish");
        release_worker(&agent).await;
    }

    /// A mirror write failure is reported, never answered as success:
    /// enqueue rolls the entry back out of memory, and a cancel whose
    /// delete fails restores the entry. The store is broken by giving
    /// `projection_queue_deliveries` a schema the mirror cannot write.
    #[tokio::test]
    async fn a_store_failure_rolls_back_enqueue_and_cancel() {
        let db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        {
            let conn = rusqlite::Connection::open(db.path()).expect("open scratch db");
            conn.execute_batch(
                "PRAGMA busy_timeout = 5000;\
                 CREATE TABLE projection_queue_deliveries (bogus TEXT);",
            )
            .expect("break the mirror schema");
        }
        assert!(
            enqueue(&agent, entry("d1")).await.is_err(),
            "enqueue must report the mirror failure"
        );
        assert_eq!(
            snapshot(&agent).await["deliveries"]
                .as_array()
                .expect("deliveries")
                .len(),
            0,
            "the failed entry must not stay in memory"
        );

        // Repair the schema in a fresh scratch database, enqueue for
        // real, then break the mirror again under the queued entry.
        let db = crate::queue_store::ScratchDb::new();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        {
            let conn = rusqlite::Connection::open(db.path()).expect("open scratch db");
            conn.execute_batch(
                "PRAGMA busy_timeout = 5000;\
                 DROP TABLE projection_queue_deliveries;\
                 CREATE TABLE projection_queue_deliveries (bogus TEXT);",
            )
            .expect("break the mirror schema again");
        }
        assert!(
            cancel(&agent, "d1").await.is_err(),
            "cancel must report the mirror failure"
        );
        assert_eq!(
            snapshot(&agent).await["deliveries"][0]["id"],
            "d1",
            "the entry is restored when its delete fails"
        );
        // Unknown delivery is still the honest Ok(false) (404), even
        // with a broken mirror: nothing was mutated.
        assert_eq!(cancel(&agent, "nope").await.expect("cancel unknown"), false);
    }

    #[tokio::test]
    async fn only_the_head_may_be_marked_running() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue d1");
        enqueue(&agent, entry("d2")).await.expect("enqueue d2");
        assert!(
            !mark_running(&agent, "d2").await,
            "second in line must not jump the queue"
        );
        assert!(mark_running(&agent, "d1").await, "head runs first");
        finish(&agent, "d1").await.expect("finish");
        assert!(mark_running(&agent, "d2").await, "next head runs next");
    }

    #[tokio::test]
    async fn a_stale_epoch_cannot_release_the_live_worker_slot() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        let epoch = claim_worker_epoch(&agent).await.expect("claim");
        assert!(
            !release_worker_epoch(&agent, Some(epoch + 1)).await,
            "stale epoch releases nothing"
        );
        assert!(
            claim_worker_epoch(&agent).await.is_none(),
            "slot still owned by the live worker"
        );
        // Drain the line so the owning epoch can release.
        assert!(mark_running(&agent, "d1").await);
        finish(&agent, "d1").await.expect("finish");
        assert!(!release_worker_epoch(&agent, Some(epoch)).await);
        enqueue(&agent, entry("d2")).await.expect("enqueue d2");
        assert!(
            claim_worker_epoch(&agent).await.is_some(),
            "slot free after the owner released it"
        );
    }

    #[tokio::test]
    async fn one_agents_lock_never_blocks_another_agent() {
        let _db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        // Hold agent-1's queue lock (as a slow SQLite mirror write for
        // that agent would): agent-2 operations must still complete.
        let held = queue_handle(&scoped_key("agent-1")).lock_owned().await;
        let done = tokio::time::timeout(std::time::Duration::from_secs(5), async {
            enqueue("agent-2", entry("d1")).await.expect("enqueue");
            snapshot("agent-2").await
        })
        .await
        .expect("agent-2 blocked behind agent-1's lock");
        assert_eq!(done["deliveries"][0]["id"], "d1");
        drop(held);
    }

    #[tokio::test]
    async fn finish_reports_a_mirror_delete_failure() {
        let db = crate::queue_store::ScratchDb::new();
        let _queue = TestQueue::new();
        let agent = "agent-1".to_string();
        enqueue(&agent, entry("d1")).await.expect("enqueue");
        {
            let conn = rusqlite::Connection::open(db.path()).expect("open scratch db");
            conn.execute_batch(
                "PRAGMA busy_timeout = 5000;\
                 DROP TABLE projection_queue_deliveries;\
                 CREATE TABLE projection_queue_deliveries (bogus TEXT);",
            )
            .expect("break the mirror schema");
        }
        assert!(
            finish(&agent, "d1").await.is_err(),
            "finish must not swallow the delete failure"
        );
        assert_eq!(
            snapshot(&agent).await["deliveries"]
                .as_array()
                .expect("deliveries")
                .len(),
            0,
            "the finished entry is not resurrected in memory"
        );
    }
}
