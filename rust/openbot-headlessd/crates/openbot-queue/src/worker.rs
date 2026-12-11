//! Per-agent queue worker: replays queued entries through `send_chat`.
//!
//! Moved from `rpc.rs` / `rpc_shared.rs` in the 2026-12-08 crate split.
//! The worker needs the queue, the signal payload type and the shared
//! `Ctx`, so it lives in `openbot-queue` (not `openbot-core`: core must
//! not depend on the queue, and not `openbot-rpc`: the feature crates
//! call `ensure_queue_worker` / `queue_changed_frames` and cannot depend
//! on the dispatcher crate).

use openbot_core::{
    emit_event, event_frame, frame_turn_id, resolve_thread, send_chat, Ctx, RpcError, SentChat,
    DEFAULT_TIMEOUT_S, MAX_TIMEOUT_S,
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

pub fn queued_turn_timeout_s(body: &Value) -> u64 {
    let per_turn = body
        .get("timeout_s")
        .or_else(|| body.get("timeout"))
        .or_else(|| body.get("timeoutSec"))
        .and_then(Value::as_u64)
        .filter(|value| *value > 0)
        .unwrap_or(DEFAULT_TIMEOUT_S)
        .min(MAX_TIMEOUT_S);
    per_turn.saturating_mul(2)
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
    /// The deadline expired and the turn did not unwind within the grace:
    /// the agent child was killed and the turn task aborted and awaited,
    /// so nothing of the turn runs after the caller sees this and the
    /// failure frame is still ours to emit.
    TimedOut,
}

pub async fn run_queued_turn(
    ctx: &Ctx,
    agent: &str,
    body: &Value,
    deadline_s: u64,
    grace_s: u64,
) -> QueuedTurn {
    let mut task = {
        let ctx = ctx.clone();
        let agent = agent.to_string();
        let body = body.clone();
        tokio::spawn(async move { send_chat(&ctx, "", &agent, &body, false).await })
    };
    let deadline = std::time::Duration::from_secs(deadline_s);
    match tokio::time::timeout(deadline, &mut task).await {
        // The join itself failed: the turn task panicked or was aborted, so
        // nothing else will report for it.
        Ok(Ok(Ok(sent))) => QueuedTurn::Finished(sent),
        Ok(Ok(Err(error))) => QueuedTurn::Failed(error),
        Ok(Err(_join)) => QueuedTurn::Failed(RpcError::host_error("agent turn task failed")),
        Err(_) => {
            eprintln!("rpc: queued turn timed out after {deadline_s}s; cancelling the agent turn");
            let _ = ctx.acp.cancel().await;
            let grace = std::time::Duration::from_secs(grace_s);
            match tokio::time::timeout(grace, &mut task).await {
                // The turn finished while cancelling: report what it did. An
                // error here already emitted its own frames, so it goes
                // through the deduping `Failed` arm.
                Ok(Ok(Ok(sent))) => QueuedTurn::Finished(sent),
                Ok(Ok(Err(error))) => QueuedTurn::Failed(error),
                Ok(Err(_)) | Err(_) => {
                    eprintln!("rpc: cancelled turn did not unwind; killing the agent child");
                    ctx.acp.shutdown_now();
                    // Never return with the turn task detached: dropping
                    // the handle would leave it holding (or queued for)
                    // the turn lock, and once `shutdown_now` clears the
                    // pending prompt, `send_chat`'s transport retry would
                    // restart the agent and re-run the prompt behind the
                    // caller's back. Awaiting the task unbounded is not
                    // an option either: it may be queued on the turn lock
                    // behind another turn, which `shutdown_now` does not
                    // release, so that wait could hang forever — and a
                    // task inside `prompt` would run that same retry
                    // first. Abort it and await the abort instead.
                    // Dropping the `send_chat` future at an await point
                    // is safe here: the agent child is already killed
                    // and its pending/held requests and turn context
                    // cleared above, every guard the future holds (the
                    // turn lock included) is released by the drop, and a
                    // SQLite write already handed to `spawn_blocking` is
                    // one bounded transaction that commits whole or
                    // rolls back. In the `Ok(Err(_))` case the task is
                    // already finished and both calls are no-ops.
                    task.abort();
                    let _ = task.await;
                    QueuedTurn::TimedOut
                }
            }
        }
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

pub async fn ensure_queue_worker(ctx: &Ctx, agent_id: &str) {
    let Some(epoch) = crate::queue::claim_worker_epoch(agent_id).await else {
        return;
    };
    let ctx = ctx.clone();
    let agent = agent_id.to_string();
    tokio::spawn(async move {
        // Armed from the first loop iteration: any exit that skips the
        // normal release (panic, future cancellation) drops the guard,
        // which records the cleanup for the next claim to apply.
        let mut guard = QueueWorkerGuard::new(&agent, epoch);
        loop {
            let Some(entry) = crate::queue::peek_head(&agent).await else {
                if crate::queue::release_worker(&agent).await {
                    continue;
                }
                // Normal exit: the slot is already released, so disarm
                // the guard instead of letting Drop replay the cleanup.
                guard.note_finished();
                std::mem::forget(guard);
                break;
            };
            // Wait for the turn lock before marking the entry running so
            // the snapshot never shows `running` for a turn still queued
            // behind another agent's. `send_chat` re-acquires the same
            // lock itself; the brief release here is safe because new
            // posts see the busy queue and enqueue behind this worker.
            {
                let _turn_guard = ctx.turn.lock().await;
            }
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
                    eprintln!("rpc: queued turn timed out after {}s", deadline_s);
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
            crate::queue::finish(&agent, &entry.id).await;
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
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;

    /// A turn that expires while queued on the turn lock must be gone
    /// when `run_queued_turn` returns `TimedOut`, not detached: the
    /// spawned task owns a clone of the `Ctx` (hence of the `acp` Arc),
    /// so a surviving task would keep the strong count above 1 and
    /// would start the prompt as soon as the lock is released.
    #[tokio::test]
    async fn timed_out_queued_turn_leaves_no_task_running() {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!(
            "openbot-queue-worker-timeout-{}-{nanos}",
            std::process::id()
        ));
        let _ = std::fs::create_dir_all(&dir);
        let ctx = Ctx {
            acp: Arc::new(openbot_core::acp::Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.clone(),
            user_data: dir.clone(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(&dir)),
        };
        // Hold the turn lock so the spawned turn can never start its
        // prompt; deadline and grace are both zero, so it expires while
        // still queued behind this guard.
        let held = ctx.turn.clone().lock_owned().await;
        let outcome = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            run_queued_turn(&ctx, "agent-timeout", &json!({ "text": "hi" }), 0, 0),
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
