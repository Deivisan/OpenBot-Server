//! Per-agent queue worker: replays queued entries through `send_chat`.
//!
//! Moved from `rpc.rs` / `rpc_shared.rs` in the 2026-12-08 crate split.
//! The worker needs the queue, the signal payload type and the shared
//! `Ctx`, so it lives in `openbot-queue` (not `openbot-core`: core must
//! not depend on the queue, and not `openbot-rpc`: the feature crates
//! call `ensure_queue_worker` / `queue_changed_frames` and cannot depend
//! on the dispatcher crate).
//!
//! Deadline semantics (`run_queued_turn`): there is no host-side turn
//! ceiling. Only an explicit per-turn timeout in the queued body
//! creates a worker deadline (doubled, so the prompt's own timeout
//! and one transport retry can unwind first); without one the turn
//! runs to completion however long it takes. On expiry the cancel is
//! scoped to this agent/thread (`cancel_scope`) and the agent process
//! is never killed — other scopes share it. A turn that expires
//! before acquiring its gates is aborted without touching the ACP,
//! and a task already finished at expiry is harvested as-is.
//!
//! `spawn_blocking` resurrection, precisely: abort+await bounds the
//! async turn task, but work already handed to `spawn_blocking`
//! cannot be cancelled and runs to completion (bounded by the SQLite
//! busy/lock timeouts). For the queue mirror that is safe: every
//! `queue_store` write is awaited by its caller, and the worker
//! awaits `finish` (the row delete) after a `TimedOut`, so no
//! delivery row reappears behind the failure frame. Inside
//! `send_chat`, however, the user-message persist is a
//! `spawn_blocking` SQLite write: if the abort lands while it is in
//! flight, the message row can still commit after `TimedOut` was
//! reported, so the app may show the user message of a turn it was
//! told failed. That write lives in `openbot-core`; suppressing it
//! needs a generation check there, outside this crate.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

use openbot_core::{
    emit_event, event_frame, frame_turn_id, resolve_thread, send_chat_marking_turn_acquired,
    wait_thread_lane, Ctx, RpcError, SentChat, MAX_TIMEOUT_S,
};
use openbot_signal::signal::Payload;
use openbot_signal::text_frames::text_frames;
use serde_json::{json, Value};

pub struct QueueWorkerGuard {
    agent: String,
    /// Epoch claimed by this loop; identifies the slot it owns.
    epoch: u64,
    /// Delivery currently marked running by this loop, if any. Cleared
    /// once the entry is finished, so Drop never resurrects a done row.
    running_delivery: Option<String>,
}

impl QueueWorkerGuard {
    fn new(agent: &str, epoch: u64) -> Self {
        Self {
            agent: agent.to_string(),
            epoch,
            running_delivery: None,
        }
    }

    fn note_running(&mut self, delivery_id: &str) {
        self.running_delivery = Some(delivery_id.to_string());
    }

    fn note_finished(&mut self) {
        self.running_delivery = None;
    }
}

impl Drop for QueueWorkerGuard {
    fn drop(&mut self) {
        crate::queue::note_stale_worker(
            &self.agent,
            self.epoch,
            self.running_delivery.take().as_deref(),
        );
    }
}

/// Worker deadline for one queued turn: only an explicit per-turn
/// timeout in the body creates one (doubled, so the prompt's own
/// timeout plus a transport retry can unwind first). Without an
/// explicit timeout there is no deadline at all — a long or queued
/// turn is never killed by a host-side ceiling.
pub fn queued_turn_timeout_s(body: &Value) -> Option<u64> {
    body.get("timeout_s")
        .or_else(|| body.get("timeout"))
        .or_else(|| body.get("timeoutSec"))
        .and_then(Value::as_u64)
        .filter(|value| *value > 0)
        .map(|value| value.min(MAX_TIMEOUT_S).saturating_mul(2))
}

pub fn drain_reported_turn_id(
    rx: &mut tokio::sync::broadcast::Receiver<(String, String)>,
) -> (Option<String>, bool) {
    let mut found: Option<String> = None;
    // True once the turn itself reported the failure on the events channel.
    // The synchronous path emits `error`/`turn_failed` when a prompt fails,
    // and the worker used to emit the same pair again — the app then showed
    // two retry cards for one failed turn.
    let mut saw_error = false;
    loop {
        match rx.try_recv() {
            Ok((kind, text)) => {
                if kind != "events" {
                    continue;
                }
                if !saw_error {
                    saw_error =
                        serde_json::from_str::<Value>(&text).is_ok_and(|value| {
                            value.get("type").and_then(Value::as_str) == Some("error")
                                || (value.get("payload").and_then(Value::as_object).is_some_and(
                                    |p| p.get("type").and_then(Value::as_str) == Some("error"),
                                ))
                        });
                }
                if found.is_none() {
                    found = frame_turn_id(&text);
                }
            }
            Err(tokio::sync::broadcast::error::TryRecvError::Empty) => break,
            Err(tokio::sync::broadcast::error::TryRecvError::Lagged(_)) => {
                // Buffer overflowed past us: keep draining what remains.
                continue;
            }
            Err(tokio::sync::broadcast::error::TryRecvError::Closed) => break,
        }
    }
    (found, saw_error)
}

pub const QUEUED_TURN_CANCEL_GRACE_S: u64 = 10;

pub enum QueuedTurn {
    /// The turn ran to completion.
    Finished(SentChat),
    /// The turn ran and failed; `send_chat` already emitted its own frames.
    Failed(RpcError),
    /// The deadline expired and the turn task had to be stopped: if it
    /// owned the turn lock it was cancelled and, when it did not
    /// unwind within the grace, the agent child was killed; if it
    /// never acquired the lock it was aborted without touching the
    /// shared ACP session. Either way the turn task was aborted and
    /// awaited, so nothing of the turn runs after the caller sees
    /// this and the failure frame is still ours to emit. A task that
    /// finished on its own at/after expiry (including a panic inside
    /// the grace) is NOT reported this way — it is harvested as
    /// `Finished`/`Failed` and the ACP is left alone.
    TimedOut,
}

/// What an expired deadline may do to the shared ACP session. Only a
/// turn that acquired the turn lock owns the session; a turn still
/// queued behind another agent's must never cancel or kill it, and a
/// turn that already finished no longer owns anything to cancel.
#[derive(Debug, PartialEq, Eq)]
enum ExpiryAction {
    /// Task already finished (returned or panicked): harvest its
    /// result, touch no ACP — the lock is already released, so a
    /// global cancel/kill could only hit the next turn.
    HarvestFinished,
    /// Never acquired the lock: abort+await the task, touch no ACP.
    AbortOnly,
    /// Owns the lock/session: cancel, grace, then kill + abort+await.
    CancelThenKill,
}

fn expiry_action(turn_acquired: bool, task_finished: bool) -> ExpiryAction {
    if task_finished {
        ExpiryAction::HarvestFinished
    } else if turn_acquired {
        ExpiryAction::CancelThenKill
    } else {
        ExpiryAction::AbortOnly
    }
}

/// What an expired cancel grace may do. The grace timeout firing only
/// proves the task was unfinished at that instant; it may have
/// finished (releasing the lock to the next turn) before the kill.
#[derive(Debug, PartialEq, Eq)]
enum GraceExpiredAction {
    /// Finished after the grace fired: harvest, do not kill.
    HarvestFinished,
    /// Still running past the grace: kill + abort+await.
    Kill,
}

fn grace_expired_action(task_finished: bool) -> GraceExpiredAction {
    if task_finished {
        GraceExpiredAction::HarvestFinished
    } else {
        GraceExpiredAction::Kill
    }
}

/// Map a completed turn task to its outcome. A join error means the
/// task panicked or was aborted, so nothing else will report for it.
fn harvest(join: Result<Result<SentChat, RpcError>, tokio::task::JoinError>) -> QueuedTurn {
    match join {
        Ok(Ok(sent)) => QueuedTurn::Finished(sent),
        Ok(Err(error)) => QueuedTurn::Failed(error),
        Err(_join) => QueuedTurn::Failed(RpcError::host_error("agent turn task failed")),
    }
}

pub async fn run_queued_turn(
    ctx: &Ctx,
    agent: &str,
    body: &Value,
    deadline_s: Option<u64>,
    grace_s: u64,
) -> QueuedTurn {
    // Set inside `send_chat` the moment this turn acquires the shared
    // turn lock; read at expiry to decide whether the ACP session is
    // ours to cancel/kill (see the module header).
    let turn_acquired = Arc::new(AtomicBool::new(false));
    let task = {
        let ctx = ctx.clone();
        let agent = agent.to_string();
        let body = body.clone();
        let turn_acquired = turn_acquired.clone();
        tokio::spawn(async move {
            send_chat_marking_turn_acquired(&ctx, "", &agent, &body, false, Some(turn_acquired))
                .await
        })
    };
    let Some(deadline_s) = deadline_s else {
        // No explicit timeout: no deadline, the turn runs to its own
        // completion however long it takes.
        return harvest(task.await);
    };
    // Expiry cancels only this agent/thread scope, never another
    // agent's turn on the shared process.
    let thread_id = resolve_thread(ctx, agent)
        .await
        .ok()
        .flatten()
        .filter(|thread| !thread.is_empty())
        .unwrap_or_else(|| agent.to_string());
    let acp_cancel = ctx.acp.clone();
    let agent_owned = agent.to_string();
    run_turn_task(
        task,
        &turn_acquired,
        std::time::Duration::from_secs(deadline_s),
        std::time::Duration::from_secs(grace_s),
        move || {
            let acp = acp_cancel.clone();
            let agent = agent_owned.clone();
            let thread = thread_id.clone();
            async move {
                let _ = acp.cancel_scope(&agent, Some(&thread)).await;
            }
        },
        // No process kill: other scopes share the agent process. The
        // scoped cancel above plus aborting this turn task is the
        // whole teardown; dropping the prompt future cancels its
        // session turn in the ACP pool.
        || {},
    )
    .await
}

/// Deadline/grace state machine over a spawned turn task, with the
/// global ACP actions injected so tests can prove a finished task is
/// never cancelled/killed over. `cancel`/`shutdown` hit whoever owns
/// the shared session, so each is gated on the task still running
/// (see the module header for the residual check-then-act window).
async fn run_turn_task<C, CFut, S>(
    mut task: tokio::task::JoinHandle<Result<SentChat, RpcError>>,
    turn_acquired: &AtomicBool,
    deadline: std::time::Duration,
    grace: std::time::Duration,
    cancel: C,
    shutdown: S,
) -> QueuedTurn
where
    C: FnOnce() -> CFut,
    CFut: std::future::Future<Output = ()>,
    S: FnOnce(),
{
    let deadline_s = deadline.as_secs();
    match tokio::time::timeout(deadline, &mut task).await {
        Ok(join) => harvest(join),
        Err(_) => match expiry_action(turn_acquired.load(Ordering::SeqCst), task.is_finished()) {
            ExpiryAction::HarvestFinished => {
                // Finished (or panicked) at expiry, before the cancel:
                // the lock is already released and may belong to the
                // next turn, so touching the ACP could only sabotage
                // that turn. Awaiting a finished task cannot hang.
                harvest(task.await)
            }
            ExpiryAction::AbortOnly => {
                // Expired while still queued on the turn lock (or in
                // pre-lock work): the shared ACP session belongs to
                // another agent's turn, so cancel()/shutdown_now()
                // would sabotage that turn, not this one. Abort and
                // await directly — dropping the future releases
                // nothing it never held, and awaiting proves the task
                // cannot start the prompt once the lock frees. No
                // await between the flag read above and this abort.
                eprintln!(
                    "rpc: queued turn timed out after {deadline_s}s before acquiring \
                     the turn lock; aborting without touching the agent session"
                );
                task.abort();
                let _ = task.await;
                QueuedTurn::TimedOut
            }
            ExpiryAction::CancelThenKill => {
                eprintln!(
                    "rpc: queued turn timed out after {deadline_s}s; cancelling the agent turn"
                );
                cancel().await;
                match tokio::time::timeout(grace, &mut task).await {
                    // The turn finished while cancelling: report what
                    // it did. An error here already emitted its own
                    // frames, so it goes through the deduping
                    // `Failed` arm; a panic (join error) is likewise
                    // harvested — the task is done and its lock
                    // released, so killing now could only hit the
                    // next turn's child.
                    Ok(join) => harvest(join),
                    Err(_) => match grace_expired_action(task.is_finished()) {
                        GraceExpiredAction::HarvestFinished => {
                            // Finished after the grace fired but before
                            // the kill: same reasoning as above, do
                            // not touch the ACP.
                            harvest(task.await)
                        }
                        GraceExpiredAction::Kill => {
                            eprintln!(
                                "rpc: cancelled turn did not unwind; killing the agent child"
                            );
                            // No await between the `is_finished`
                            // recheck above and this synchronous kill.
                            shutdown();
                            // Never return with the turn task detached:
                            // dropping the handle would leave it
                            // holding (or queued for) the turn lock,
                            // and once `shutdown_now` clears the
                            // pending prompt, `send_chat`'s transport
                            // retry would restart the agent and re-run
                            // the prompt behind the caller's back.
                            // Awaiting the task unbounded is not an
                            // option either: it may be queued on the
                            // turn lock behind another turn, which
                            // `shutdown_now` does not release, so that
                            // wait could hang forever — and a task
                            // inside `prompt` would run that same retry
                            // first. Abort it and await the abort
                            // instead. Dropping the `send_chat` future
                            // at an await point is safe here: the agent
                            // child is already killed and its
                            // pending/held requests and turn context
                            // cleared above, every guard the future
                            // holds (the turn lock included) is released
                            // by the drop, and a SQLite write already
                            // handed to `spawn_blocking` is one bounded
                            // transaction that commits whole or rolls
                            // back.
                            task.abort();
                            let _ = task.await;
                            QueuedTurn::TimedOut
                        }
                    },
                }
            }
        },
    }
}

pub async fn emit_queued_turn_failure(
    ctx: &Ctx,
    agent: &str,
    entry: &crate::queue::QueuedMessage,
    reported_turn_id: Option<&str>,
) {
    let Some(events) = ctx.events.as_ref() else {
        return;
    };
    let turn_id = entry
        .turn_id
        .as_deref()
        .filter(|id| !id.is_empty())
        .or_else(|| reported_turn_id.filter(|id| !id.is_empty()))
        .unwrap_or(&entry.message_id);
    // The sync path reports the real thread id in `turn-completed`; using
    // the agent id here would make the app close the wrong conversation.
    let thread_id = resolve_thread(ctx, agent)
        .await
        .ok()
        .flatten()
        .unwrap_or_default();
    let _ = emit_event(
        events,
        json!({
            "type": "error",
            "botId": agent,
            "code": "turn_failed",
            "message": "O agente não conseguiu concluir este turno.",
            "retry": {
                "turnId": turn_id,
                "attempts": 1,
                "models": [],
            },
        }),
    )
    .await;
    let _ = emit_event(
        events,
        json!({
            "type": "turn-completed",
            "botId": agent,
            "threadId": thread_id,
            "turnId": turn_id,
            "status": "failed",
        }),
    )
    .await;
}

pub async fn queue_snapshot(agent_id: &str) -> Value {
    let mut snapshot = crate::queue::snapshot(agent_id).await;
    let hold = crate::hold::current(agent_id);
    crate::hold::apply(&mut snapshot, hold.as_ref(), false, false);
    snapshot
}

pub async fn queue_changed_frames(ctx: &Ctx, agent_id: &str) -> Vec<(String, Payload)> {
    let snapshot = queue_snapshot(agent_id).await;
    let payload = json!({
        "type": "queue-changed",
        "botId": agent_id,
        "agentId": agent_id,
        "snapshot": snapshot,
    });
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(events, payload).await;
        Vec::new()
    } else {
        match event_frame(payload) {
            Some(frame) => vec![("events".to_string(), Payload::Text(frame))],
            None => Vec::new(),
        }
    }
}

/// Starts the drain worker for an agent when (and only when) this call
/// claims the worker slot: at most one worker per agent, however many
/// messages arrive — extra calls return at the claim instead of
/// spawning. The spawned supervisor owns the worker task: if the drain
/// loop panics, it re-claims the slot (applying the dead worker's stale
/// cleanup, entry back to `queued` in place) and respawns, bounded, so
/// a panic cannot silently strand the line until the next message.
pub async fn ensure_queue_worker(ctx: &Ctx, agent_id: &str) {
    let Some(mut epoch) = crate::queue::claim_worker_epoch(agent_id).await else {
        return;
    };
    let ctx = ctx.clone();
    let agent = agent_id.to_string();
    tokio::spawn(async move {
        const MAX_RESPAWNS: u32 = 3;
        let mut respawns = 0u32;
        loop {
            let task = tokio::spawn(drain_queue(ctx.clone(), agent.clone(), epoch));
            match task.await {
                Ok(()) => break,
                Err(join_error) => {
                    eprintln!(
                        "rpc: queue worker died (panic={}); respawn {respawns}/{MAX_RESPAWNS}",
                        join_error.is_panic()
                    );
                    if respawns >= MAX_RESPAWNS {
                        break;
                    }
                    respawns += 1;
                    tokio::time::sleep(std::time::Duration::from_millis(250 * u64::from(respawns)))
                        .await;
                    match crate::queue::claim_worker_epoch(&agent).await {
                        Some(next_epoch) => epoch = next_epoch,
                        // Nothing runnable (or a hold): the next enqueue /
                        // hold-clear re-triggers through ensure_queue_worker.
                        None => break,
                    }
                }
            }
        }
    });
}

async fn drain_queue(ctx: Ctx, agent: String, epoch: u64) {
    // Armed from the first loop iteration: any exit that skips the
    // normal release (panic, future cancellation) drops the guard,
    // which records the cleanup for the next claim to apply.
    let mut guard = QueueWorkerGuard::new(&agent, epoch);
    loop {
        let Some(entry) = crate::queue::peek_head(&agent).await else {
            if crate::queue::release_worker_epoch(&agent, Some(epoch)).await {
                continue;
            }
            // Normal exit: the slot is already released, so disarm
            // the guard instead of letting Drop replay the cleanup.
            guard.note_finished();
            std::mem::forget(guard);
            break;
        };
        // Wait for this agent/thread's lane before marking the
        // entry running, so the snapshot never shows `running`
        // for a turn still queued behind another turn on the
        // same lane. `send_chat` re-acquires the lane in its
        // gates; the brief release is safe because new posts see
        // the busy queue and enqueue behind this worker.
        let thread_id = resolve_thread(&ctx, &agent)
            .await
            .ok()
            .flatten()
            .filter(|thread| !thread.is_empty())
            .unwrap_or_else(|| agent.clone());
        wait_thread_lane(&agent, &thread_id).await;
        if !crate::queue::mark_running(&agent, &entry.id).await {
            continue;
        }
        guard.note_running(&entry.id);
        // The retry target the app can act on: prefer the entry's own
        // turn id; when the turn never recorded one, harvest the id
        // the turn itself reports on the events channel. `turn-started`
        // goes out live BEFORE the prompt runs, so on failure the id
        // is already on the wire: subscribe before the turn and drain
        // the receiver on the failure path.
        let mut turn_id: Option<String> = entry.turn_id.clone().filter(|id| !id.is_empty());
        let mut events_rx = ctx.events.as_ref().map(|events| events.subscribe());
        let deadline_s = queued_turn_timeout_s(&entry.body);
        let outcome = run_queued_turn(
            &ctx,
            &agent,
            &entry.body,
            deadline_s,
            QUEUED_TURN_CANCEL_GRACE_S,
        )
        .await;
        match outcome {
            QueuedTurn::Finished(sent) => {
                // `SentChat::message_id` IS the turn uuid (the user
                // message id mirrors the turn id in send_chat).
                if turn_id.is_none() {
                    turn_id = Some(sent.message_id.clone());
                }
                if let Some(events) = ctx.events.as_ref() {
                    for (kind, payload) in text_frames(sent.event_frames) {
                        if kind != "events" {
                            continue;
                        }
                        let Some(text) = payload.text() else { continue };
                        // Re-allocate the sequence at send time. These
                        // frames were built during the turn, so their
                        // numbers are older than anything emitted since;
                        // forwarding them as-is can put N+1 on the wire
                        // before N, and the client treats a gap as fatal.
                        // Re-emitting the payload under the send lock keeps
                        // allocation and delivery ordered.
                        if let Ok(value) = serde_json::from_str::<Value>(text) {
                            if let Some(payload) = value.get("payload") {
                                let _ = emit_event(events, payload.clone()).await;
                            }
                        }
                    }
                }
            }
            QueuedTurn::Failed(error) => {
                eprintln!(
                    "rpc: queued turn failed code={} status={}",
                    error.code, error.status
                );
                let mut saw_error = false;
                if let Some(rx) = events_rx.as_mut() {
                    let (reported, already) = drain_reported_turn_id(rx);
                    saw_error = already;
                    if turn_id.is_none() {
                        turn_id = reported;
                    }
                }
                // The turn emits its own failure frame; only speak up when
                // it did not, or the app gets two retry cards.
                if !saw_error {
                    emit_queued_turn_failure(&ctx, &agent, &entry, turn_id.as_deref()).await;
                }
            }
            QueuedTurn::TimedOut => {
                match deadline_s {
                    Some(secs) => eprintln!("rpc: queued turn timed out after {secs}s"),
                    None => eprintln!("rpc: queued turn timed out"),
                }
                // The turn was cancelled before it could finish, so it
                // never emitted its own failure frame: report here.
                if let Some(rx) = events_rx.as_mut() {
                    let (reported, _) = drain_reported_turn_id(rx);
                    if turn_id.is_none() {
                        turn_id = reported;
                    }
                }
                emit_queued_turn_failure(&ctx, &agent, &entry, turn_id.as_deref()).await;
            }
        }
        if crate::queue::finish(&agent, &entry.id).await.is_err() {
            // Already logged with retries in finish: the entry is
            // gone from memory (the turn ran; never re-run it here),
            // but its mirror row may reappear after a restart.
            eprintln!("rpc: queue finish mirror delete failed; row may survive restart");
        }
        guard.note_finished();
        if let Some(events) = ctx.events.as_ref() {
            let snapshot = queue_snapshot(&agent).await;
            let _ = emit_event(
                events,
                json!({
                    "type": "queue-changed",
                    "botId": agent,
                    "agentId": agent,
                    "snapshot": snapshot,
                }),
            )
            .await;
        }
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::AtomicUsize;

    use super::*;

    fn test_ctx(dir: &std::path::Path) -> Ctx {
        let workdir = dir.join("work");
        std::fs::create_dir_all(&workdir).expect("agent workdir");
        Ctx {
            acp: Arc::new(openbot_core::acp::Acp::new(
                "/nonexistent-acp-agent".to_string(),
            )),
            workdir,
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    fn scratch_dir(tag: &str) -> std::path::PathBuf {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!(
            "openbot-queue-worker-{tag}-{}-{nanos}",
            std::process::id()
        ));
        let _ = std::fs::create_dir_all(&dir);
        dir
    }

    /// The deadline gate itself: only a still-running turn that
    /// acquired the shared turn lock may cancel/kill the shared ACP
    /// session. A turn still queued behind another agent's gets
    /// abort-only, and a turn that already finished at expiry is
    /// harvested — in both cases expiry cannot sabotage another turn.
    /// Same for the grace: finished after it fires means no kill.
    #[test]
    fn only_a_live_lock_owning_turn_may_cancel_the_shared_session() {
        assert_eq!(expiry_action(false, false), ExpiryAction::AbortOnly);
        assert_eq!(expiry_action(true, false), ExpiryAction::CancelThenKill);
        assert_eq!(expiry_action(true, true), ExpiryAction::HarvestFinished);
        assert_eq!(expiry_action(false, true), ExpiryAction::HarvestFinished);
        assert_eq!(
            grace_expired_action(true),
            GraceExpiredAction::HarvestFinished
        );
        assert_eq!(grace_expired_action(false), GraceExpiredAction::Kill);
    }

    fn sent_chat() -> SentChat {
        SentChat {
            message_id: "turn-1".to_string(),
            delivery_id: "delivery-1".to_string(),
            agent_id: "agent-1".to_string(),
            event_frames: Vec::new(),
        }
    }

    /// Run the deadline machine with spied ACP actions. `on_cancel`,
    /// when given, is notified from inside the fake cancel so a test
    /// task can finish/panic during the grace deterministically.
    async fn run_spied(
        task: tokio::task::JoinHandle<Result<SentChat, RpcError>>,
        turn_acquired: bool,
        deadline_ms: u64,
        grace_ms: u64,
        on_cancel: Option<Arc<tokio::sync::Notify>>,
    ) -> (QueuedTurn, usize, usize) {
        let cancels = Arc::new(AtomicUsize::new(0));
        let shutdowns = Arc::new(AtomicUsize::new(0));
        let flag = AtomicBool::new(turn_acquired);
        let outcome = run_turn_task(
            task,
            &flag,
            std::time::Duration::from_millis(deadline_ms),
            std::time::Duration::from_millis(grace_ms),
            {
                let cancels = cancels.clone();
                move || {
                    let cancels = cancels.clone();
                    async move {
                        cancels.fetch_add(1, Ordering::SeqCst);
                        if let Some(notify) = &on_cancel {
                            notify.notify_one();
                        }
                    }
                }
            },
            {
                let shutdowns = shutdowns.clone();
                move || {
                    shutdowns.fetch_add(1, Ordering::SeqCst);
                }
            },
        )
        .await;
        (
            outcome,
            cancels.load(Ordering::SeqCst),
            shutdowns.load(Ordering::SeqCst),
        )
    }

    async fn wait_finished<T>(task: &tokio::task::JoinHandle<T>) {
        while !task.is_finished() {
            tokio::task::yield_now().await;
        }
    }

    /// A lock-owning task that already finished when the deadline
    /// expires is harvested; the global cancel/kill never fire, so
    /// they cannot land on the next turn that took the lock.
    #[tokio::test]
    async fn task_finished_at_expiry_is_harvested_without_touching_acp() {
        let task = tokio::spawn(async { Ok(sent_chat()) });
        wait_finished(&task).await;
        let (outcome, cancels, shutdowns) = run_spied(task, true, 0, 0, None).await;
        assert!(matches!(outcome, QueuedTurn::Finished(_)));
        assert_eq!((cancels, shutdowns), (0, 0));
    }

    /// Same when the task panicked before expiry: harvested as a
    /// failure, ACP untouched.
    #[tokio::test]
    async fn task_panicked_at_expiry_is_harvested_without_touching_acp() {
        let task: tokio::task::JoinHandle<Result<SentChat, RpcError>> =
            tokio::spawn(async { panic!("turn blew up") });
        wait_finished(&task).await;
        let (outcome, cancels, shutdowns) = run_spied(task, true, 0, 0, None).await;
        match outcome {
            QueuedTurn::Failed(error) => assert_eq!(error.code, "host_error"),
            _ => panic!("a panicked task must be harvested as Failed"),
        }
        assert_eq!((cancels, shutdowns), (0, 0));
    }

    /// Grace with a turn error: the task unwinds with `Err` after the
    /// cancel, so it is harvested as `Failed` and never killed over.
    #[tokio::test]
    async fn grace_error_is_harvested_without_shutdown() {
        let release = Arc::new(tokio::sync::Notify::new());
        let task = {
            let release = release.clone();
            tokio::spawn(async move {
                release.notified().await;
                Err(RpcError::new("turn_failed", "cancelled", 500))
            })
        };
        let (outcome, cancels, shutdowns) = run_spied(task, true, 10, 5_000, Some(release)).await;
        match outcome {
            QueuedTurn::Failed(error) => assert_eq!(error.code, "turn_failed"),
            _ => panic!("a grace error must be harvested as Failed"),
        }
        assert_eq!((cancels, shutdowns), (1, 0));
    }

    /// Grace with a panic (join error): previously this fell into the
    /// unconditional `shutdown_now()` arm and could kill the next
    /// turn's child; now it is harvested and the ACP is left alone.
    #[tokio::test]
    async fn grace_panic_is_harvested_without_shutdown() {
        let release = Arc::new(tokio::sync::Notify::new());
        let task: tokio::task::JoinHandle<Result<SentChat, RpcError>> = {
            let release = release.clone();
            tokio::spawn(async move {
                release.notified().await;
                panic!("turn blew up while cancelling")
            })
        };
        let (outcome, cancels, shutdowns) = run_spied(task, true, 10, 5_000, Some(release)).await;
        match outcome {
            QueuedTurn::Failed(error) => assert_eq!(error.code, "host_error"),
            _ => panic!("a grace panic must be harvested as Failed"),
        }
        assert_eq!((cancels, shutdowns), (1, 0));
    }

    /// The kill still happens when the task genuinely does not unwind
    /// within the grace, and the task is aborted+awaited, not detached.
    #[tokio::test]
    async fn grace_timeout_still_kills_and_aborts_a_live_task() {
        struct DropFlag(Arc<AtomicBool>);
        impl Drop for DropFlag {
            fn drop(&mut self) {
                self.0.store(true, Ordering::SeqCst);
            }
        }
        let dropped = Arc::new(AtomicBool::new(false));
        let task = {
            let dropped = dropped.clone();
            tokio::spawn(async move {
                let _guard = DropFlag(dropped);
                std::future::pending::<()>().await;
                Ok(sent_chat())
            })
        };
        let (outcome, cancels, shutdowns) = run_spied(task, true, 10, 10, None).await;
        assert!(matches!(outcome, QueuedTurn::TimedOut));
        assert_eq!((cancels, shutdowns), (1, 1));
        assert!(
            dropped.load(Ordering::SeqCst),
            "the killed task must be aborted and awaited"
        );
    }

    /// A still-queued turn expiring stays abort-only under the spies:
    /// no cancel, no shutdown.
    #[tokio::test]
    async fn queued_expiry_touches_no_acp() {
        let task = tokio::spawn(async {
            std::future::pending::<()>().await;
            Ok(sent_chat())
        });
        let (outcome, cancels, shutdowns) = run_spied(task, false, 10, 10, None).await;
        assert!(matches!(outcome, QueuedTurn::TimedOut));
        assert_eq!((cancels, shutdowns), (0, 0));
    }

    /// Flag wiring, acquired case: with the lock free, `send_chat`
    /// sets the flag (then fails on the nonexistent agent), so a
    /// deadline expiring from here on would take the cancel/kill path.
    #[tokio::test]
    async fn acquiring_the_turn_lock_sets_the_flag() {
        let dir = scratch_dir("acquired");
        let ctx = test_ctx(&dir);
        let flag = Arc::new(AtomicBool::new(false));
        let result = send_chat_marking_turn_acquired(
            &ctx,
            "",
            "agent-acquired",
            &json!({ "text": "hi" }),
            false,
            Some(flag.clone()),
        )
        .await;
        assert!(result.is_err(), "nonexistent agent must fail the turn");
        assert!(
            flag.load(Ordering::SeqCst),
            "flag must be set once the lock was acquired"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Flag wiring, queued case: while another turn holds the lock the
    /// flag stays unset, so expiry takes the abort-only path and never
    /// touches the other turn's ACP session.
    #[tokio::test]
    async fn waiting_on_the_turn_lock_leaves_the_flag_unset() {
        let dir = scratch_dir("queued");
        let ctx = test_ctx(&dir);
        let held = openbot_core::try_acquire_thread_lane("agent-queued", "agent-queued")
            .expect("lane free");
        let flag = Arc::new(AtomicBool::new(false));
        let task = {
            let ctx = ctx.clone();
            let flag = flag.clone();
            tokio::spawn(async move {
                send_chat_marking_turn_acquired(
                    &ctx,
                    "",
                    "agent-queued",
                    &json!({ "text": "hi" }),
                    false,
                    Some(flag),
                )
                .await
            })
        };
        // Give the task time to reach the lock wait; wherever it is
        // (pre-lock work or queued), the flag must still be unset.
        tokio::time::sleep(std::time::Duration::from_millis(100)).await;
        assert!(
            !flag.load(Ordering::SeqCst),
            "flag must stay unset while queued behind another turn"
        );
        task.abort();
        let _ = task.await;
        drop(held);
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A turn that expires while queued on the turn lock must be gone
    /// when `run_queued_turn` returns `TimedOut`, not detached: the
    /// spawned task owns a clone of the `Ctx` (hence of the `acp` Arc),
    /// so a surviving task would keep the strong count above 1 and
    /// would start the prompt as soon as the lock is released.
    #[tokio::test]
    async fn timed_out_queued_turn_leaves_no_task_running() {
        let dir = scratch_dir("timeout");
        let ctx = test_ctx(&dir);
        // Hold the turn lock so the spawned turn can never start its
        // prompt; deadline and grace are both zero, so it expires while
        // still queued behind this guard.
        let held = openbot_core::try_acquire_thread_lane("agent-timeout", "agent-timeout")
            .expect("lane free");
        let outcome = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            run_queued_turn(&ctx, "agent-timeout", &json!({ "text": "hi" }), Some(0), 0),
        )
        .await
        .expect("the deadline path must not hang");
        assert!(
            matches!(outcome, QueuedTurn::TimedOut),
            "an expired deadline must be reported"
        );
        assert_eq!(
            Arc::strong_count(&ctx.acp),
            1,
            "the turn task must not outlive the TimedOut report"
        );
        drop(held);
        let _ = std::fs::remove_dir_all(&dir);
    }
}
