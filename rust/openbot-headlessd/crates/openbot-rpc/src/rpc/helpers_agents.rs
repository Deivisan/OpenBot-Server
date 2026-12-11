//! Queue/agent/routine helpers for the RPC dispatch (moved verbatim from `rpc.rs`; CR-004 module split).

use super::*;

pub(super) fn http_result(status: u64, body: Value) -> Value {
    json!({"status": status, "body": body})
}

/// Builds the queue entry for a busy `messages` post, validating like
/// `send_chat` does before its turn (text bound, attachment drafts must
/// resolve) so an invalid message is rejected here instead of failing
/// later inside the worker.

/// Queue snapshot with the provider-restart hold applied, when one is set
/// for the agent (`queue-hold-v1`). Every snapshot the app reads — the
/// queue route, the thread-queue list, the edit reply, the queue-changed
/// frames and the worker's post-turn event — goes through here so the hold
/// can never appear on one surface and be missing on another. `sign-in`
/// is not served, so its flag stays false.

/// `queue-changed` event frames for a dispatch response: broadcast live
/// when an events sink exists, otherwise returned inline like the
/// synchronous turn frames `send_chat` collects. The payload carries
/// `botId` (wire key) at the top and the full snapshot (which itself
/// carries `botId`/`agentId` plus both recipient keys per delivery).

/// Extracts a `turnId` from a v2 events-channel frame text, if any.
/// The turn itself reports its id in `turn-started` / `conversation-delta`
/// / `turn-completed` payloads (and the failure frame carries it under
/// `retry.turnId`); the worker harvests it so the `error` frame's retry
/// target is the turn the app actually saw, not an invented id.
/// Guard held for the whole drain loop: on ANY exit path (normal break,
/// early return, panic unwinding through the task) it releases the worker
/// slot and puts a `running` entry back to `queued`, so a dead worker can
/// never wedge the agent's queue with `worker_running` claimed and the head
/// stuck `running` forever (P0.6). Drop cannot await and must not build a
/// runtime, so it only records the cleanup (agent + claimed epoch +
/// delivery) in the queue's stale list; the next `claim_worker_epoch`
/// applies it under the queue lock — and only while the recorded epoch is
/// still the current one, so a dead worker never clears its replacement's
/// slot. The normal loop exit disarms the guard (`forget`) after releasing
/// through the async path; the guard only fires when the loop did not reach
/// that point.

/// Per-turn deadline for a queued turn: only an explicit body timeout
/// (`timeout_s`/`timeout`/`timeoutSec`, cap `MAX_TIMEOUT_S`) creates
/// one, doubled so the prompt's own timeout plus one transport retry
/// can unwind first. No explicit timeout means no deadline.

/// Drains already-buffered events-channel frames looking for the turn id
/// the turn reported itself (`turn-started` is emitted live before the
/// prompt). Non-blocking: whatever is in the buffer at failure time is
/// what the turn managed to say; an empty harvest falls back to the
/// entry's ids in `emit_queued_turn_failure`.

/// How long a cancelled queued turn gets to unwind before the agent child is
/// killed. Cancellation is a notification; the child still has to answer the
/// in-flight prompt, and killing it is the only hard guarantee.

/// Outcome of one queued turn under the worker deadline.

/// Runs one queued turn without ever dropping a live ACP prompt.
///
/// `tokio::time::timeout(.., send_chat(..))` looked simple but dropped the
/// future on expiry, which releases the turn lock (a `MutexGuard` owned by
/// `send_chat`) while the agent child is still answering the prompt: the next
/// turn then interleaves with it and the first answer lands on the new turn's
/// stream. Here the turn owns its own task; on expiry the agent is asked to
/// cancel and the task is awaited, so the lock is only ever released by the
/// prompt that actually holds it. If the child refuses to unwind, it is
/// killed — the next turn restarts it — because a wedged prompt must not be
/// allowed to answer into a later turn.

/// Spawns the per-agent drain worker when the queue has runnable work and
/// none is running yet. The worker replays each entry through `send_chat`
/// in FIFO order, forwards the collected event frames to the live channel
/// (streamed deltas already went there during the turn), announces
/// `queue-changed` after every step, and — when a queued turn fails —
/// emits the same `error` frame (with `retry`) the synchronous path
/// emits, so a failed queued turn is never dropped silently (P0.5). A
/// per-turn deadline plus a Drop guard keep a hung or panicking worker
/// from wedging the queue forever (P0.6).

/// Emits the same failure frame the synchronous turn path emits on a
/// prompt error (`rpc.rs` `turn_failed` + `retry`), so a queued turn
/// that fails reaches the app instead of vanishing from the queue
/// silently (P0.5). The retry turn id is `entry.turn_id` when recorded;
/// otherwise the caller passes the id the turn itself reported
/// (harvested from its event frames); the last resort is the entry's
/// receipt message id, which `send_chat` uses AS the turn uuid — never
/// an empty string, which the app rejects. Also emits the matching
/// `turn-completed` (failed) frame the sync path sends, when a turn id
/// is known to pair it with.

pub(super) fn queue_delivery_id(body: &Value) -> Result<String, RpcError> {
    body.get("deliveryId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("deliveryId is required"))
}

pub(super) fn queue_required_text(body: &Value) -> Result<String, RpcError> {
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|text| !text.is_empty() && text.chars().count() <= MAX_TEXT_CHARS)
        .ok_or_else(|| invalid_request("text is required"))?;
    Ok(text.to_string())
}

/// Identifier list from a queue request body (missing key = empty list),
/// capped at `cap` entries like the app's validators.
pub(super) fn queue_id_list(body: &Value, key: &str, cap: usize) -> Result<Vec<String>, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(Vec::new()),
        Some(Value::Array(items)) => {
            if items.len() > cap {
                return Err(invalid_request("list is too long"));
            }
            items
                .iter()
                .map(|item| {
                    item.as_str()
                        .filter(|id| is_identifier(id))
                        .map(str::to_string)
                        .ok_or_else(|| invalid_request("identifier list is invalid"))
                })
                .collect()
        }
        Some(_) => Err(invalid_request("identifier list is invalid")),
    }
}

/// Resolves attachment draft ids to summaries + ids, failing like
/// `send_chat` when a draft is unknown or unreadable.
pub(super) fn resolve_draft_summaries(
    ctx: &Ctx,
    ids: &[String],
) -> Result<(Vec<Value>, Vec<String>), RpcError> {
    let mut summaries = Vec::new();
    let mut draft_ids = Vec::new();
    for id in ids {
        if ctx.files.attachment(id).is_none() {
            return Err(invalid_request("attachment draft not found"));
        }
        match ctx.files.summary(id) {
            Some(summary) => {
                summaries.push(summary);
                draft_ids.push(id.clone());
            }
            None => return Err(invalid_request("attachment draft is unreadable")),
        }
    }
    Ok((summaries, draft_ids))
}

/// One chat turn through the existing ACP client — the same call the local
/// `POST /v1/chat` handler makes (`Acp::prompt(text, workdir, timeout)`),
/// serialised by a process-wide turn lock. A quiet turn (routine runs that
/// `routine_quiet::run_is_quiet` marks) still runs and persists its
/// answer, but emits no live notification event: no `turn-started`, no
/// streamed delta, no retry card — only one `quiet-turn-completed`
/// (`origin: "routine"`). User turns, retries, queued turns and task
/// messages always pass `false`.

/// Persistent `rusqlite` connections, one per database path, so a burst of
/// reads no longer spawns a `sqlite3` CLI per query. The CLI used to be the
/// bottleneck: ~30 requests spawned 100+ processes and individual requests
/// hit the client's 15 s deadline. A connection is reopened when the file
/// at the path is replaced (dev/ino change), so a scratch database in tests
/// is never read through a handle to a deleted file.

/// Open (or reuse) the persistent connection for `db`. A read refuses
/// instead of creating a missing database, matching the old `-readonly`
/// CLI invocation; a write creates it, matching `-bail`.

/// Convert one rusqlite cell to the JSON value the `sqlite3 -json` CLI
/// would have printed for the same cell.

/// A synthetic `std::process::Output` with an exit-code status, so the
/// callers keep parsing the exact shape they got from the CLI.

/// Run one SQL statement/script against the persistent `rusqlite`
/// connection for `db`, returning the same `std::process::Output` shape
/// the callers already parse. This replaces the per-query `sqlite3` CLI
/// spawn: a burst of reads no longer forks a process per query. The
/// `args` are the CLI flags the callers used to pass: `-json` runs the
/// SQL as a query and returns the rows as a JSON array (an empty result
/// set yields empty stdout, like the CLI), `-bail` runs the script and
/// reports failure via a non-zero status, `-readonly` fails instead of
/// creating a missing database, and `-cmd ".timeout 5000"` is a no-op
/// (the connection carries a 5 s busy timeout). `timeout` bounds the
/// wait for the connection lock; the SQLite lock wait itself is bounded
/// by the busy timeout, and the callers also abandon the blocking task
/// at the same `timeout`. Generic errors only — SQL text and paths are
/// never logged.

/// Run one read-only query through the persistent `rusqlite` connection
/// (`-json` output shape) on a blocking thread with a timeout. On any
/// failure the caller gets a generic host error.

/// SQL string literal with single quotes doubled (the only escape SQLite
/// string literals need; JSON payloads are already \-escaped by serde).

/// Run a write script (BEGIN IMMEDIATE ... COMMIT) through the persistent
/// `rusqlite` connection on a blocking thread with a timeout. Returns
/// stdout on success.

// ---- message pins -----------------------------------------------------------

/// True when the agent exists in the projection (checked before queueing work,
/// so a post for an unknown agent is a 404 instead of a doomed queued turn).

/// The agent's current thread id, or `None` when the agent has no thread yet.
pub(super) async fn agent_thread_id(ctx: &Ctx, agent_id: &str) -> Option<String> {
    sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id FROM projection_agents WHERE agent_id = {agent} LIMIT 1;",
            agent = sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default()
    .first()
    .and_then(|row| row.get("thread_id"))
    .and_then(Value::as_str)
    .filter(|id| !id.is_empty())
    .map(str::to_string)
}

// ---- scoped sessions, queued messages, agent status (B2/B5) -----------------
//
// The dispatcher never touches a global ACP session: interrupt/reset go
// through `cancel_scope`/`reset_scope(agent_id, thread)`, model/config
// through `set_model_scoped`/`set_config_option_scoped(&SessionScope, ..)`
// and status reads `active_scopes()`. `agent_scope` below is the one
// place that builds a `SessionScope` for a dispatcher route.

/// The optional `threadId` of a request body: absent/null -> `None`, a
/// valid identifier -> `Some`, anything else is a 400 (a malformed scope
/// must never silently widen to "every thread of the agent").
pub(super) fn body_thread_id(body: &Value) -> Result<Option<String>, RpcError> {
    match body.get("threadId") {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(thread_id)) if is_identifier(thread_id) => Ok(Some(thread_id.clone())),
        Some(_) => Err(invalid_request("threadId is invalid")),
    }
}

/// Stable dispatcher-side context fingerprint for a scope with no live
/// session yet: FNV-1a (64-bit, same hash family as `payload_hash`) over
/// the identity inputs the dispatcher can see — agent, thread, workspace
/// cwd and persisted model — hex-encoded. It is deterministic across
/// restarts for the same inputs and changes when any of them changes.
///
/// When a live session already exists for the agent/thread, `agent_scope`
/// reuses that scope verbatim (including the turn path's own fingerprint,
/// which may fold in memories/instructions the dispatcher does not read),
/// so a model/config apply always lands on the session the turn is
/// actually using. The synthesised fingerprint only seeds a scope that
/// has no session yet; the persisted agent row remains the source of
/// truth the next turn reads.
pub(super) fn scope_fingerprint(agent_id: &str, thread_id: &str, cwd: &str, model: &str) -> String {
    let mut hash: u64 = 0xcbf2_9ce4_8422_2325;
    for part in [agent_id, thread_id, cwd, model] {
        for byte in part.as_bytes() {
            hash ^= u64::from(*byte);
            hash = hash.wrapping_mul(0x0000_0100_0000_01b3);
        }
        // Field separator so ("ab", "c") and ("a", "bc") differ.
        hash ^= 0x1f;
        hash = hash.wrapping_mul(0x0000_0100_0000_01b3);
    }
    format!("{hash:016x}")
}

/// The `SessionScope` for one agent (and thread, when the caller names
/// one): the live scope from `active_scopes()` when a session exists for
/// that agent/thread, otherwise a scope synthesised from the persisted
/// agent row — its current thread, its `workspacePath` as cwd (the host
/// workdir when the row carries none) and `scope_fingerprint` over the
/// row's model. Unknown agents still get a well-formed scope (callers
/// that must 404 check `agent_exists` first); nothing here spawns or
/// touches a session.
pub(crate) async fn agent_scope(
    ctx: &Ctx,
    agent_id: &str,
    thread_override: Option<&str>,
) -> openbot_core::acp::SessionScope {
    let rows = load_agents(ctx).await.unwrap_or_default();
    let row = rows.iter().find(|row| row.id == agent_id);
    let thread_id = thread_override
        .map(str::to_string)
        .or_else(|| row.and_then(|row| row.thread_id.clone()))
        .filter(|thread_id| !thread_id.is_empty())
        .unwrap_or_else(|| agent_id.to_string());
    // A live session wins verbatim: its fingerprint/cwd are the turn
    // path's, and applying model/config to a look-alike scope would
    // miss the session that is actually running.
    if let Some(live) = ctx
        .acp
        .active_scopes()
        .into_iter()
        .find(|scope| scope.agent_id == agent_id && scope.thread_id == thread_id)
    {
        return openbot_core::acp::SessionScope {
            agent_id: live.agent_id,
            thread_id: live.thread_id,
            cwd: live.cwd,
            context_fingerprint: live.context_fingerprint,
        };
    }
    let workspace = row
        .and_then(|row| row.bot.get("workspacePath"))
        .and_then(Value::as_str)
        .filter(|path| !path.is_empty());
    let cwd = workspace
        .map(str::to_string)
        .unwrap_or_else(|| ctx.workdir.to_string_lossy().to_string());
    let model = row
        .and_then(|row| row.bot.get("model"))
        .and_then(Value::as_str)
        .unwrap_or("");
    openbot_core::acp::SessionScope {
        context_fingerprint: scope_fingerprint(agent_id, &thread_id, &cwd, model),
        agent_id: agent_id.to_string(),
        thread_id,
        cwd,
    }
}

/// Synchronous payload validation for a queued message post, before the
/// 202: the parts `build_queued_entry` would otherwise silently drop
/// (non-string attachment ids, an over-cap attachment list, malformed
/// reply/client ids) are a 400 here, exactly like the Bun codecs
/// (`stringArray` + `INPUT_LIMITS.attachments = 10`). Text bounds and
/// attachment-draft resolution stay in `build_queued_entry`.
pub(super) fn validate_message_body(body: &Value) -> Result<(), RpcError> {
    if !body.is_object() {
        return Err(invalid_request("message body must be an object"));
    }
    match body.get("attachmentDraftIds") {
        None | Some(Value::Null) => {}
        Some(Value::Array(ids)) => {
            if ids.len() > 10 {
                return Err(invalid_request("too many attachments"));
            }
            if ids
                .iter()
                .any(|id| id.as_str().filter(|id| is_identifier(id)).is_none())
            {
                return Err(invalid_request("attachmentDraftIds is invalid"));
            }
        }
        Some(_) => return Err(invalid_request("attachmentDraftIds is invalid")),
    }
    // Bun `isIdentifier` is a bounded string (<= 128 UTF-16 units, no
    // charset restriction) — mirror that, not the stricter wire
    // identifier, so a client id the Bun host accepts is not a 400 here.
    for key in ["replyToMessageId", "clientMessageId"] {
        match body.get(key) {
            None | Some(Value::Null) => {}
            Some(Value::String(id)) if is_wire_identifier(id) => {}
            Some(_) => return Err(invalid_request("message id is invalid")),
        }
    }
    Ok(())
}

/// Queue one chat message for an agent and build its 202 receipt (B5).
///
/// Order is the contract: validate synchronously (unknown agent 404,
/// payload/attachments 400) so nothing invalid is ever receipted, then
/// enqueue (a mirror failure is a 500, not a receipt for a delivery a
/// restart would drop), start the per-agent worker if needed, and
/// answer `queued` at once. The worker owns the turn from there —
/// persistence, streamed/final events, and the failure frames when the
/// turn dies — so a posterior error surfaces as an event/state, never
/// as a vanished message.
///
/// Idempotency: the RPC layer already replays a same-`requestId` retry
/// from its cache; a retry under a new request id but the same
/// `clientMessageId` finds the still-queued/running delivery here and
/// returns its existing receipt instead of enqueueing a second turn.
pub(super) async fn queue_message(
    ctx: &Ctx,
    agent_id: &str,
    body: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    validate_message_body(body)?;
    if !agent_exists(ctx, agent_id).await? {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    }
    if let Some(client_message_id) = body
        .get("clientMessageId")
        .and_then(Value::as_str)
        .filter(|id| is_wire_identifier(id))
    {
        let snapshot = queue_snapshot(agent_id).await;
        if let Some(delivery) = snapshot
            .get("deliveries")
            .and_then(Value::as_array)
            .and_then(|deliveries| {
                deliveries.iter().find(|delivery| {
                    delivery.get("clientMessageId").and_then(Value::as_str)
                        == Some(client_message_id)
                })
            })
        {
            let receipt = json!({
                "messageId": delivery.get("messageId").cloned().unwrap_or(Value::Null),
                "deliveries": [{
                    "id": delivery.get("id").cloned().unwrap_or(Value::Null),
                    "recipientBotId": agent_id,
                    "recipientAgentId": agent_id,
                    "status": delivery.get("status").cloned().unwrap_or_else(|| json!("queued")),
                    "position": delivery.get("position").cloned().unwrap_or(Value::Null),
                }],
            });
            return Ok((receipt, Vec::new()));
        }
    }
    let entry = build_queued_entry(ctx, agent_id, body)?;
    let position = openbot_queue::queue::enqueue(agent_id, entry.clone())
        .await
        .map_err(|_| RpcError::host_error("cannot queue the message"))?;
    ensure_queue_worker(ctx, agent_id).await;
    let frames = queue_changed_frames(ctx, agent_id).await;
    // Bun `QueuedMessageReceipt`: `{messageId, deliveries:[{id,
    // recipientAgentId, status, position}]}` (`recipientBotId` rides
    // along as the wire key the client converts, like every other
    // delivery object this host emits).
    let receipt = json!({
        "messageId": entry.message_id,
        "deliveries": [{
            "id": entry.id,
            "recipientBotId": agent_id,
            "recipientAgentId": agent_id,
            "status": "queued",
            "position": position,
        }],
    });
    Ok((receipt, frames))
}

/// `AgentStatus.phase` from the live facts (Bun `AGENT_PHASES`):
/// a live scope or a running delivery is `ready`; queued work with no
/// session yet is `starting` (the worker is about to cold-start it); a
/// failed cold start with nothing live is `blocked`; otherwise the ACP
/// lifecycle state speaks (`ready`/`starting`/`idle`).
pub(super) fn status_phase(
    agent_state: &str,
    live_scopes: usize,
    running: usize,
    queued: usize,
) -> &'static str {
    if live_scopes > 0 || running > 0 {
        return "ready";
    }
    if queued > 0 {
        return "starting";
    }
    match agent_state {
        "ready" => "ready",
        "starting" => "starting",
        "failed" => "blocked",
        _ => "idle",
    }
}

/// `GET /v1/agents/status` body (Bun `AgentStatus`, ipc-agent-status.ts),
/// derived — never hardcoded — from three real sources: the live ACP
/// scopes (`active_scopes`), the per-agent queues (queued/running
/// deliveries) and the persisted agent rows (the provider roster).
/// `auth` stays `{kind: "unknown"}` and `cliVersion` null because this
/// host has no provider-auth state or CLI version to report — inventing
/// either would be the hardcoded status this replaces. `fullAccess` is
/// the contract literal `true` (the ACP agent runs with the host's full
/// local privileges); browser/computer use do not exist headless.
pub(super) async fn agents_status(ctx: &Ctx) -> Value {
    let scopes = ctx.acp.active_scopes();
    let rows = load_agents(ctx).await.unwrap_or_default();
    let mut running = 0usize;
    let mut queued = 0usize;
    // Only roster agents count: a queue left behind by a deleted agent
    // must not flip the host phase.
    for agent_id in openbot_queue::queue::active_agents()
        .await
        .into_iter()
        .filter(|agent_id| rows.iter().any(|row| &row.id == agent_id))
    {
        let snapshot = queue_snapshot(&agent_id).await;
        if let Some(deliveries) = snapshot.get("deliveries").and_then(Value::as_array) {
            for delivery in deliveries {
                match delivery.get("status").and_then(Value::as_str) {
                    Some("running") => running += 1,
                    Some("queued") => queued += 1,
                    _ => {}
                }
            }
        }
    }
    let agent_state = ctx.acp.agent_state();
    let phase = status_phase(agent_state, scopes.len(), running, queued);
    // Provider roster from the persisted rows, first-seen order; a
    // provider is `available` when one of its agents holds a live
    // scope (or the ACP session is ready), `error` after a failed cold
    // start, `checking` while starting, else `not-started` — the Bun
    // `AgentProviderState` vocabulary.
    let mut providers: Vec<Value> = Vec::new();
    for row in &rows {
        let provider = row
            .bot
            .get("provider")
            .and_then(Value::as_str)
            .filter(|provider| !provider.is_empty())
            .unwrap_or("opencode");
        if providers
            .iter()
            .any(|entry| entry.get("id").and_then(Value::as_str) == Some(provider))
        {
            continue;
        }
        let provider_live = scopes.iter().any(|scope| {
            rows.iter().any(|candidate| {
                candidate.id == scope.agent_id
                    && candidate.bot.get("provider").and_then(Value::as_str) == Some(provider)
            })
        });
        let state = if provider_live || agent_state == "ready" {
            "available"
        } else if agent_state == "failed" {
            "error"
        } else if agent_state == "starting" || queued > 0 {
            "checking"
        } else {
            "not-started"
        };
        providers.push(json!({
            "id": truncate_chars(provider, 64),
            "state": state,
            "version": Value::Null,
            "message": Value::Null,
        }));
    }
    json!({
        "phase": phase,
        "cliVersion": Value::Null,
        "auth": {"kind": "unknown"},
        "providers": providers,
        "capabilities": {
            // Chat is available whenever a turn can run or cold-start;
            // only a blocked (failed) agent needs setup first.
            "chat": if phase == "blocked" { "setup-required" } else { "ready" },
            "browser": "unavailable",
            "computerUse": "unavailable",
        },
        "message": if phase == "blocked" {
            json!("agent failed to start")
        } else {
            Value::Null
        },
        "fullAccess": true,
    })
}

/// `{agentId, pins}` — the shape of `PinnedMessagesSnapshot`.
pub(super) async fn pinned_snapshot(ctx: &Ctx, agent_id: &str) -> Value {
    let mut pins = Vec::new();
    if let Some(thread_id) = agent_thread_id(ctx, agent_id).await {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT p.message_id, p.pinned_at, p.pinned_by_kind, p.pinned_by_id, \
                        m.author, m.message_json, m.created_at, t.title \
                 FROM projection_pinned_thread_messages p \
                 LEFT JOIN projection_thread_messages m \
                   ON m.message_id = p.message_id AND m.thread_id = p.thread_id \
                 LEFT JOIN projection_threads t ON t.thread_id = p.thread_id \
                 WHERE p.thread_id = {thread} \
                 ORDER BY p.pinned_at DESC, p.message_id DESC LIMIT 200;",
                thread = sql_lit(&thread_id)
            ),
        )
        .await
        .unwrap_or_default();
        for row in rows {
            let Some(message_id) = row.get("message_id").and_then(Value::as_str) else {
                continue;
            };
            let text = row
                .get("message_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .and_then(|message| {
                    message
                        .get("text")
                        .and_then(Value::as_str)
                        .map(str::to_string)
                })
                .unwrap_or_default();
            if text.is_empty() {
                continue;
            }
            let author = match row.get("author").and_then(Value::as_str) {
                Some("user") => "user",
                _ => "agent",
            };
            let pinned_by = match row.get("pinned_by_kind").and_then(Value::as_str) {
                Some("agent") => json!({
                    "kind": "agent",
                    "agentId": row.get("pinned_by_id").cloned().unwrap_or(Value::Null),
                }),
                _ => json!({"kind": "person", "sender": Value::Null}),
            };
            pins.push(json!({
                "messageId": message_id,
                "taskId": Value::Null,
                "threadTitle": row.get("title").cloned().filter(|v| !v.is_null()),
                "pinnedAt": row.get("pinned_at").cloned().unwrap_or(Value::Null),
                "pinnedBy": pinned_by,
                "author": author,
                "sender": Value::Null,
                "senderAgentId": Value::Null,
                "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
                "text": text.chars().take(1_000).collect::<String>(),
            }));
        }
    }
    json!({"agentId": agent_id, "pins": pins})
}

/// Pins or unpins one message of the agent's current thread.
pub(super) async fn set_message_pin(
    ctx: &Ctx,
    agent_id: &str,
    message_id: &str,
    pinned: bool,
) -> Result<(), RpcError> {
    let thread_id = agent_thread_id(ctx, agent_id)
        .await
        .ok_or_else(|| RpcError::new("not_found", "the agent has no conversation yet", 404))?;
    if pinned {
        let exists = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COUNT(*) AS found FROM projection_thread_messages \
                 WHERE message_id = {message} AND thread_id = {thread};",
                message = sql_lit(message_id),
                thread = sql_lit(&thread_id)
            ),
        )
        .await
        .unwrap_or_default()
        .first()
        .and_then(|row| row.get("found"))
        .and_then(Value::as_i64)
        .unwrap_or(0);
        if exists == 0 {
            return Err(RpcError::new("not_found", "message not found", 404));
        }
        let count = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COUNT(*) AS pinned FROM projection_pinned_thread_messages \
                 WHERE thread_id = {thread};",
                thread = sql_lit(&thread_id)
            ),
        )
        .await
        .unwrap_or_default()
        .first()
        .and_then(|row| row.get("pinned"))
        .and_then(Value::as_i64)
        .unwrap_or(0);
        if count >= 50 {
            return Err(invalid_request("too many pinned messages"));
        }
        let script = format!(
            "INSERT OR REPLACE INTO projection_pinned_thread_messages \
               (thread_id, message_id, pinned_at, pinned_by_kind, pinned_by_id, pinned_by_name) \
             VALUES ({thread}, {message}, {now}, 'person', NULL, NULL);",
            thread = sql_lit(&thread_id),
            message = sql_lit(message_id),
            now = sql_lit(&now_rfc3339()),
        );
        if sqlite_exec(ctx, &script).await.is_err() {
            eprintln!("rpc: pin write failed");
            return Err(RpcError::host_error("cannot pin the message"));
        }
    } else {
        let script = format!(
            "DELETE FROM projection_pinned_thread_messages \
             WHERE thread_id = {thread} AND message_id = {message};",
            thread = sql_lit(&thread_id),
            message = sql_lit(message_id),
        );
        if sqlite_exec(ctx, &script).await.is_err() {
            eprintln!("rpc: pin delete failed");
            return Err(RpcError::host_error("cannot unpin the message"));
        }
    }
    Ok(())
}

// ---- routines ---------------------------------------------------------------

/// `Routine[]` for one agent, joined with its trigger row.
pub(super) async fn load_routines(ctx: &Ctx, agent_id: &str) -> Vec<Value> {
    let query = format!(
        "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in, \
                t.trigger_id, t.schedule_json, t.next_run_at, \
                t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at \
         FROM projection_agent_routines r \
         LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
         WHERE r.agent_id = {agent} \
           AND COALESCE(json_extract(t.schedule_json, '$.kind'), '') <> 'once' \
         ORDER BY r.created_at DESC, r.routine_id DESC LIMIT 200;",
        agent = sql_lit(agent_id)
    );
    sqlite_json_rows(ctx, &query)
        .await
        .unwrap_or_default()
        .iter()
        .filter_map(routine_wire)
        .collect()
}

/// One `Routine` from the joined projection row (`isRoutine` in the app).

/// Creates (`routine_id: None`) or updates one routine, recomputing
/// `nextRunAt` from the schedule in the routine's own timezone.

pub(super) async fn insert_routine_run(
    ctx: &Ctx,
    routine: &Value,
    kind: &str,
    source: Option<&str>,
    scheduled_for: &str,
) -> Result<String, RpcError> {
    let run_id = new_uuid();
    let now = now_rfc3339();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_routine_runs \
           (run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, routine_name, \
            instruction, delivery_id, status, error, created_at, updated_at, last_event_sequence, \
            missed_count, missed_until, run_source) \
         VALUES ({run}, {routine}, {agent}, {trigger}, {kind}, {scheduled}, {name}, {instruction}, \
           NULL, 'queued', NULL, {now}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_runs), 0) + 1, \
           NULL, NULL, {source});\n\
         COMMIT;\n",
        run = sql_lit(&run_id),
        routine = sql_lit(
            routine
                .get("id")
                .and_then(Value::as_str)
                .unwrap_or_default()
        ),
        agent = sql_lit(
            routine
                .get("agentId")
                .and_then(Value::as_str)
                .unwrap_or_default()
        ),
        trigger = match routine
            .get("trigger")
            .and_then(|trigger| trigger.get("id"))
            .and_then(Value::as_str)
            .filter(|id| !id.is_empty())
        {
            Some(id) => sql_lit(id),
            None => "NULL".to_string(),
        },
        kind = sql_lit(kind),
        scheduled = sql_lit(scheduled_for),
        name = sql_lit(
            routine
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or("Routine")
        ),
        instruction = sql_lit(
            routine
                .get("instruction")
                .and_then(Value::as_str)
                .unwrap_or_default()
        ),
        now = sql_lit(&now),
        source = match source {
            Some(source) => sql_lit(source),
            None => "NULL".to_string(),
        },
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine run insert failed");
        return Err(RpcError::host_error("cannot record the routine run"));
    }
    Ok(run_id)
}

pub(super) async fn load_routine_run(ctx: &Ctx, run_id: &str) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, \
                    routine_name, instruction, delivery_id, status, error, created_at, \
                    updated_at, missed_count, missed_until, run_source \
             FROM projection_routine_runs WHERE run_id = {run} LIMIT 1;",
            run = sql_lit(run_id)
        ),
    )
    .await
    .unwrap_or_default();
    rows.first()
        .and_then(routine_run_wire)
        .ok_or_else(|| RpcError::new("not_found", "routine run not found", 404))
}

/// Runs the routine's instruction as a normal agent turn, then records the
/// outcome on the run row. Whether the run is quiet comes from the stored
/// run record (`routine_quiet::run_is_quiet`): a scheduled run is quiet,
/// a manual test is not. A quiet run still persists its answer; it just
/// emits no live notification event (see `send_chat`).
pub(super) async fn execute_routine_run(ctx: &Ctx, routine: &Value, run_id: &str) {
    finish_routine_run(ctx, run_id, "running", None).await;
    let agent_id = routine
        .get("agentId")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let instruction = routine
        .get("instruction")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let quiet = load_routine_run(ctx, run_id)
        .await
        .map(|run| {
            routine_quiet::run_is_quiet(
                run.get("kind").and_then(Value::as_str).unwrap_or(""),
                run.get("source").and_then(Value::as_str),
            )
        })
        .unwrap_or(false);
    let result = send_chat(ctx, "", &agent_id, &json!({"text": instruction}), quiet).await;
    match result {
        Ok(_) => finish_routine_run(ctx, run_id, "succeeded", None).await,
        Err(error) => {
            let message = error.message.clone();
            finish_routine_run(ctx, run_id, "failed", Some(&message)).await;
        }
    }
}

pub(super) fn scheduler_lock() -> &'static tokio::sync::Mutex<()> {
    SCHEDULER_LOCK.get_or_init(|| tokio::sync::Mutex::new(()))
}

/// The live (queued/running) run of one routine, if any.
pub(super) async fn live_routine_run(ctx: &Ctx, routine_id: &str) -> Option<String> {
    sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id FROM projection_routine_runs \
             WHERE routine_id = {routine} AND status IN ('queued', 'running') \
             ORDER BY created_at DESC LIMIT 1;",
            routine = sql_lit(routine_id)
        ),
    )
    .await
    .unwrap_or_default()
    .first()
    .and_then(|row| row.get("run_id"))
    .and_then(Value::as_str)
    .map(str::to_string)
}

pub(super) async fn run_routine_now(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: &str,
    source: Option<&str>,
) -> Result<Value, RpcError> {
    // Claim under the scheduler lock, execute outside it: a manual
    // run never races a tick's claim and never duplicates a live run
    // (it answers with the live run instead of starting a second).
    let (routine, run_id) = {
        let _guard = scheduler_lock().lock().await;
        let routine = load_routine_row(ctx, agent_id, routine_id).await?;
        if let Some(live) = live_routine_run(ctx, routine_id).await {
            return load_routine_run(ctx, &live).await;
        }
        let run_id = insert_routine_run(ctx, &routine, "manual", source, &now_rfc3339()).await?;
        (routine, run_id)
    };
    execute_routine_run(ctx, &routine, &run_id).await;
    load_routine_run(ctx, &run_id).await
}

/// One scheduler pass: claim every due trigger under
/// [`SCHEDULER_LOCK`] (collapse missed occurrences into the newest,
/// advance the trigger guarded on its stored `next_run_at`, insert
/// the run row), then execute the claimed runs outside the lock, in
/// parallel — the scoped turn gates bound real concurrency, so one
/// long routine never blocks the tick or the other routines.
pub async fn scheduler_tick(ctx: &Ctx) {
    let claimed: Vec<(Value, String)> = {
        let _guard = scheduler_lock().lock().await;
        let now = Utc::now();
        let due = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                        r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in, \
                        t.trigger_id, t.schedule_json, t.next_run_at, \
                        t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at \
                 FROM projection_routine_triggers t \
                 JOIN projection_agent_routines r ON r.routine_id = t.routine_id \
                 WHERE r.active = 1 AND t.next_run_at <= {now} \
                 ORDER BY t.next_run_at LIMIT 8;",
                now = sql_lit(&rfc3339_millis(now)),
            ),
        )
        .await
        .unwrap_or_default();
        let mut claimed = Vec::new();
        for row in due {
            // `routine_wire` hides one-shot schedules from the
            // recurring list contract; the scheduler still fires them.
            let routine = match routine_wire(&row) {
                Some(routine) => routine,
                None => {
                    let schedule: Value = row
                        .get("schedule_json")
                        .and_then(Value::as_str)
                        .and_then(|text| serde_json::from_str(text).ok())
                        .unwrap_or(Value::Null);
                    if schedule.get("kind").and_then(Value::as_str) != Some("once") {
                        continue;
                    }
                    json!({
                        "id": row.get("routine_id").cloned().unwrap_or(Value::Null),
                        "agentId": row.get("agent_id").cloned().unwrap_or(Value::Null),
                        "name": row.get("name").cloned().unwrap_or(Value::Null),
                        "instruction": row.get("instruction").cloned().unwrap_or(Value::Null),
                        "timezone": row.get("timezone").cloned().unwrap_or(Value::Null),
                        "limitPolicy": row.get("limit_policy").cloned().unwrap_or(Value::Null),
                        "trigger": {
                            "id": row.get("trigger_id").cloned().unwrap_or(Value::Null),
                            "schedule": schedule,
                            "nextRunAt": row.get("next_run_at").cloned().unwrap_or(Value::Null),
                        },
                    })
                }
            };
            let routine_id = routine
                .get("id")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string();
            let stored_next = routine
                .get("trigger")
                .and_then(|trigger| trigger.get("nextRunAt"))
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string();
            let schedule = routine
                .get("trigger")
                .and_then(|trigger| trigger.get("schedule"))
                .cloned()
                .unwrap_or(Value::Null);
            let timezone = routine
                .get("timezone")
                .and_then(Value::as_str)
                .unwrap_or("UTC");
            let from = DateTime::parse_from_rfc3339(&stored_next)
                .map(|value| value.with_timezone(&Utc))
                .unwrap_or(now);
            // Collapse + atomic claim: advance only while the trigger
            // still holds the stored instant, so overlapping ticks or
            // a manual run cannot fire the same occurrence twice. A
            // one-off (or unresolvable schedule) retires instead.
            let (scheduled_for, advance) =
                if schedule.get("kind").and_then(Value::as_str) == Some("once") {
                    (
                        stored_next.clone(),
                        format!(
                            "UPDATE projection_agent_routines SET active = 0, updated_at = {now} \
                             WHERE routine_id = {routine} AND active = 1;",
                            now = sql_lit(&now_rfc3339()),
                            routine = sql_lit(&routine_id),
                        ),
                    )
                } else {
                    match openbot_core::routines::collapse_missed_occurrences(
                        &schedule, timezone, from, now,
                    ) {
                        Ok((scheduled_for, next)) => (
                            rfc3339_millis(scheduled_for),
                            format!(
                                "UPDATE projection_routine_triggers \
                                 SET next_run_at = {next}, updated_at = {now} \
                                 WHERE routine_id = {routine} AND next_run_at = {stored};",
                                next = sql_lit(&rfc3339_millis(next)),
                                now = sql_lit(&now_rfc3339()),
                                routine = sql_lit(&routine_id),
                                stored = sql_lit(&stored_next),
                            ),
                        ),
                        Err(_) => (
                            stored_next.clone(),
                            format!(
                            "UPDATE projection_agent_routines SET active = 0, updated_at = {now} \
                                 WHERE routine_id = {routine} AND active = 1;",
                            now = sql_lit(&now_rfc3339()),
                            routine = sql_lit(&routine_id),
                        ),
                        ),
                    }
                };
            let script = format!("BEGIN IMMEDIATE;\n{advance}\nCOMMIT;\n");
            if sqlite_exec(ctx, &script).await.is_err() {
                continue;
            }
            // "skip" means: drop this occurrence when a run is still going.
            if routine.get("limitPolicy").and_then(Value::as_str) == Some("skip")
                && live_routine_run(ctx, &routine_id).await.is_some()
            {
                if let Ok(run_id) =
                    insert_routine_run(ctx, &routine, "scheduled", None, &scheduled_for).await
                {
                    finish_routine_run(
                        ctx,
                        &run_id,
                        "cancelled",
                        Some("the previous run was still going"),
                    )
                    .await;
                }
                continue;
            }
            if let Ok(run_id) =
                insert_routine_run(ctx, &routine, "scheduled", None, &scheduled_for).await
            {
                claimed.push((routine, run_id));
            }
        }
        claimed
    };
    // Execute outside the lock, in parallel; channel work runs
    // alongside, not behind, the agent routines.
    let mut handles = Vec::new();
    for (routine, run_id) in claimed {
        let ctx = ctx.clone();
        handles.push(tokio::spawn(async move {
            execute_routine_run(&ctx, &routine, &run_id).await;
        }));
    }
    channels::wake_channel_work(ctx).await;
    for handle in handles {
        let _ = handle.await;
    }
}

pub(super) static SCHEDULER_LOCK: std::sync::OnceLock<tokio::sync::Mutex<()>> =
    std::sync::OnceLock::new();

/// Background loop: settle missed occurrences once at startup (under
/// the scheduler lock, before the first tick, so a `skip` routine
/// never fires late and a `run-once` routine fires exactly once),
/// then one tick every 30 s. Runs until the process exits.
pub async fn scheduler_loop(ctx: Arc<Ctx>) {
    {
        let _guard = scheduler_lock().lock().await;
        let summary = routine_recovery::settle_missed_routines(&ctx, Utc::now(), None).await;
        if summary.recorded + summary.advanced + summary.completed + summary.failed > 0 {
            eprintln!(
                "rpc: missed routine settlement recorded={} advanced={} completed={} left_due={} failed={}",
                summary.recorded, summary.advanced, summary.completed, summary.left_due,
                summary.failed
            );
        }
    }
    // Align to the next half minute so a restart does not shift the cadence.
    tokio::time::sleep(std::time::Duration::from_secs(20)).await;
    loop {
        scheduler_tick(&ctx).await;
        tokio::time::sleep(std::time::Duration::from_secs(30)).await;
    }
}

/// `agents-changed` carries the whole list, which is what the app's decoder
/// expects (`{type:"agents-changed", agents: ClientAgentSummary[]}`).
pub(super) async fn notify_agents_changed(ctx: &Ctx) {
    let Some(events) = ctx.events.as_ref() else {
        return;
    };
    let agents = load_agents(ctx)
        .await
        .map(|rows| {
            rows.iter()
                .map(|row| row.bot.clone())
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    let _ = emit_event(events, json!({"type": "agents-changed", "agents": agents})).await;
}

/// Emits one of the app's per-agent change events (`routines-changed`,
/// `memories-changed`, `agents-changed`).

/// `AgentMemory[]` for one agent (wire keys match `isAgentMemory`). Shared
/// with `agent_memories.rs` (page listing and the essential-bytes budget);
/// the cap sits above the largest configured agent memory limit (512), so a
/// page never silently loses rows.

/// Creates (no `memory_id`) or updates one manual memory and returns the row.
pub(super) async fn save_memory(
    ctx: &Ctx,
    agent_id: &str,
    memory_id: Option<&str>,
    text: &str,
) -> Result<Value, RpcError> {
    let now = now_rfc3339();
    let normalized: String = text
        .to_lowercase()
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    let (id, created_at) = match memory_id {
        Some(id) => {
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT created_at FROM projection_agent_memories WHERE memory_id = {} LIMIT 1;",
                    sql_lit(id)
                ),
            )
            .await
            .unwrap_or_default();
            let created = rows
                .first()
                .and_then(|row| row.get("created_at"))
                .and_then(Value::as_str)
                .unwrap_or(&now)
                .to_string();
            (id.to_string(), created)
        }
        None => (new_uuid(), now.clone()),
    };
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_agent_memories \n\
           (memory_id, agent_id, text, normalized_text, origin, source_turn_id, created_at, updated_at, last_event_sequence) \n\
         VALUES ({id}, {agent}, {text}, {normalized}, 'manual', NULL, {created}, {now}, \n\
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_agent_memories), 0) + 1) \n\
         ON CONFLICT(memory_id) DO UPDATE SET text = excluded.text, \n\
           normalized_text = excluded.normalized_text, updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        id = sql_lit(&id),
        agent = sql_lit(agent_id),
        text = sql_lit(text),
        normalized = sql_lit(&normalized),
        created = sql_lit(&created_at),
        now = sql_lit(&now),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: memory save failed");
        return Err(RpcError::host_error("cannot save the memory"));
    }
    Ok(json!({
        "id": id,
        "agentId": agent_id,
        "text": text,
        "origin": "manual",
        "sourceTurnId": Value::Null,
        "createdAt": created_at,
        "updatedAt": now,
    }))
}

/// Starts a new thread for the agent and points the agent row at it. History
/// stays in the old thread rows; the app reads the new (empty) thread.

/// One reaction per message, stored in the message JSON (`reaction` key) the
/// same way the desktop projection does.
pub(super) async fn set_reaction(
    ctx: &Ctx,
    message_id: &str,
    emoji: Option<&str>,
) -> Result<(), RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT message_json FROM projection_thread_messages WHERE message_id = {} LIMIT 1;",
            sql_lit(message_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("not_found", "message not found", 404));
    };
    let mut message: Value = row
        .get("message_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or(Value::Null);
    let Some(map) = message.as_object_mut() else {
        return Err(RpcError::new("not_found", "message not found", 404));
    };
    map.insert(
        "reaction".to_string(),
        match emoji {
            Some(emoji) => json!({"emoji": emoji}),
            None => Value::Null,
        },
    );
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_thread_messages SET message_json = {json} WHERE message_id = {id};\n\
         COMMIT;\n",
        json = sql_lit(&message.to_string()),
        id = sql_lit(message_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: reaction write failed");
        return Err(RpcError::host_error("cannot store the reaction"));
    }
    Ok(())
}

/// Removes one message and its attachment rows.
pub(super) async fn delete_message(ctx: &Ctx, message_id: &str) -> Result<(), RpcError> {
    // Attachment rows first, best-effort: an older DB may not have the table
    // and that must not block deleting the message itself.
    let _ = sqlite_exec(
        ctx,
        &format!(
            "DELETE FROM projection_attachments WHERE owner_kind = 'thread-message' AND owner_id = {id};",
            id = sql_lit(message_id)
        ),
    )
    .await;
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM projection_thread_messages WHERE message_id = {id};\n\
         COMMIT;\n",
        id = sql_lit(message_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: delete message failed");
        return Err(RpcError::host_error("cannot delete the message"));
    }
    Ok(())
}

/// `GET /v1/messages/search?q=&limit=&cursor=` — `{results, total, nextCursor}`.
/// Cursor is a plain offset (`offset:<n>`), enough for the app's paging.
pub(super) async fn search_messages(
    ctx: &Ctx,
    query_text: &str,
    limit: usize,
    offset: usize,
) -> Result<Value, RpcError> {
    let needle = query_text.trim();
    if needle.is_empty() {
        return Ok(json!({"results": [], "total": 0, "nextCursor": null}));
    }
    let escaped = needle
        .replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_");
    let sql = format!(
        "SELECT m.thread_id, m.message_id, m.author, m.status, m.created_at, m.ordinal, \
                m.message_json, a.agent_id \
         FROM projection_thread_messages m \
         JOIN projection_agents a ON a.thread_id = m.thread_id \
         WHERE json_extract(m.message_json, '$.text') LIKE {like} ESCAPE '\\' \
         ORDER BY m.created_at DESC, m.ordinal DESC LIMIT {fetch} OFFSET {offset};",
        like = sql_lit(&format!("%{escaped}%")),
        fetch = limit + 1,
        offset = offset,
    );
    let rows = sqlite_json_rows(ctx, &sql).await.unwrap_or_default();
    let mut results = Vec::new();
    for row in rows.iter().take(limit) {
        let Some((message, _)) = project_message_row(row) else {
            continue;
        };
        let agent_id = row.get("agent_id").and_then(Value::as_str).unwrap_or("");
        results.push(json!({"agentId": agent_id, "message": message}));
    }
    let next_cursor = if rows.len() > limit {
        Some(format!("offset:{}", offset + limit))
    } else {
        None
    };
    Ok(json!({
        "results": results,
        "total": offset + results.len(),
        "nextCursor": next_cursor,
    }))
}

/// Default model for a new agent: the most recently touched agent's model,
/// else whatever the ACP session already loaded.
pub(super) async fn default_agent_model(ctx: &Ctx) -> String {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT model FROM projection_agents WHERE model <> '' \
         ORDER BY updated_at DESC LIMIT 1;",
    )
    .await
    .unwrap_or_default();
    rows.first()
        .and_then(|row| row.get("model"))
        .and_then(Value::as_str)
        .map(str::to_string)
        .or_else(|| {
            ctx.acp
                .models()
                .get("currentModelId")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .unwrap_or_else(|| "opencode/default".to_string())
}

/// `POST /v1/agents` — the app's "new agent" flow. Writes the thread row and
/// the agent row (projection tables only, never the mailbox store) and
/// returns the same `AgentSummary` shape the list route serves.
/// Stored host agent limit (`host-agent-limit-v1`): `None` means no
/// cap stored. Creation (and duplication) consult it, so the setting
/// is a real gate, not just a persisted number.
pub(super) async fn check_host_agent_limit(ctx: &Ctx) -> Result<(), RpcError> {
    let limit = settings::load(ctx, "host-agent-limit")
        .get("limit")
        .and_then(Value::as_u64)
        .filter(|limit| (1..=500).contains(limit));
    if let Some(limit) = limit {
        let count = load_agents(ctx).await.map(|rows| rows.len()).unwrap_or(0);
        if count as u64 >= limit {
            return Err(RpcError::new(
                "agent_limit_reached",
                "host agent limit reached",
                409,
            ));
        }
    }
    Ok(())
}

pub(super) async fn create_agent(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    check_host_agent_limit(ctx).await?;
    let name = body
        .get("name")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|name| !name.is_empty() && name.chars().count() <= 80)
        .ok_or_else(|| invalid_request("name is required"))?
        .to_string();
    let description: String = body
        .get("description")
        .and_then(Value::as_str)
        .unwrap_or("")
        .chars()
        .take(2_000)
        .collect();
    let id = format!("agent-{}", new_uuid());
    let thread_id = format!("openbot-thread-{id}");
    let model = body
        .get("model")
        .and_then(Value::as_str)
        .filter(|model| !model.is_empty() && model.len() <= 160)
        .map(str::to_string)
        .unwrap_or_default();
    let model = if model.is_empty() {
        default_agent_model(ctx).await
    } else {
        model
    };
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|provider| !provider.is_empty() && provider.len() <= 128)
        .map(str::to_string)
        .unwrap_or_else(|| model.split('/').next().unwrap_or("opencode").to_string());
    let effort = body
        .get("reasoningEffort")
        .and_then(Value::as_str)
        .filter(|effort| !effort.is_empty() && effort.len() <= 32)
        .unwrap_or("medium")
        .to_string();
    let seed = body
        .get("avatarSeed")
        .and_then(Value::as_str)
        .map(|seed| snapshot_avatar_seed(seed, &id))
        .unwrap_or_else(|| snapshot_avatar_seed("", &id));
    let hue = body
        .get("avatarHue")
        .map(snapshot_avatar_hue)
        .unwrap_or(Value::Null);
    let now = now_rfc3339_millis();
    let workspace = ctx.workdir.join("Agents").join(&id);
    let _ = std::fs::create_dir_all(&workspace);
    let agent = json!({
        "id": id,
        "name": name,
        "title": "",
        "description": description,
        "notifications": true,
        "provider": provider,
        "model": model,
        "reasoningEffort": effort,
        "threadId": thread_id,
        "workspacePath": workspace.to_string_lossy(),
        "preview": "",
        "updatedAt": now,
        "avatarSeed": seed,
        "avatarHue": hue,
        "avatarColor": Value::Null,
        "avatarUrl": Value::Null,
        "access": "full",
        "computerUse": true,
        "backupModels": {"automatic": true, "order": [{"provider": provider, "model": model}]},
    });
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_threads \n\
           (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence) \n\
         VALUES ({thread}, {agent}, {title}, NULL, {now}, {now}, 0);\n\
         INSERT INTO projection_agents \n\
           (agent_id, thread_id, model, updated_at, sort_order, agent_json, last_event_sequence) \n\
         SELECT {agent}, {thread}, {model}, {now}, \n\
           COALESCE((SELECT MAX(sort_order) FROM projection_agents), -1) + 1, {json}, 0;\n\
         COMMIT;\n",
        thread = sql_lit(&thread_id),
        agent = sql_lit(&id),
        title = sql_lit(&name),
        now = sql_lit(&now),
        model = sql_lit(&model),
        json = sql_lit(&agent.to_string()),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: create agent failed");
        return Err(RpcError::host_error("cannot create the agent"));
    }
    Ok(agent)
}

/// `POST /v1/agents/<id>/duplicate` — a real copy of an agent (Bun
/// `route-agents.ts` + `agent-store.ts#duplicateAgent`, gated by
/// `duplication-gate.ts#duplicateAgentIntoLayout`).
///
/// The copy takes the source's provider, model, reasoning effort,
/// title, description, notifications, access, computer-use flag,
/// backup models, browser profile (`browserProfileId` +
/// `ownBrowserSession`, Bun rule: a profile implies an own session)
/// and avatar (seed/hue/color verbatim; a `openbot-avatar://` URL is
/// remapped to the new id and its file copied under
/// `<userData>/avatars/agents/<new-id>/`, like the Bun — an external
/// URL is copied verbatim, it names no per-agent file). The name
/// follows `duplicateAgentName`: the trailing `" copy"` /
/// `" copy N"` is stripped, then `" copy"`, `" copy 2"`, … is appended
/// until the name is unused (80 chars max); exhausting all 501
/// candidates is a 409, like the Bun, which throws instead of
/// inventing a name. The copy gets a new id, a new thread and its own
/// workspace dir; the source workspace files are copied best-effort
/// (a failure leaves an empty workspace rather than failing the
/// duplicate).
///
/// The request body is exactly `{operationId}` with a UUID v4
/// (the frozen v5–v8 decoder rejects anything else). The response is
/// 201 `{agent, layout}` where `layout` is the sidebar snapshot with
/// the copy placed right after the source (`placeDuplicateAfter`:
/// same section as the source, inserted before the next agent of that
/// section, else directly after the source; revision +1), re-read
/// from disk after the save, so a 201 always names the persisted
/// layout. A layout-save failure, a workspace-creation failure or a
/// receipt-commit failure is a `host_error` (no 201) and the
/// half-made copy (projection rows, layout entry) is rolled back,
/// so a retry with the same `operationId` can succeed cleanly.
///
/// Idempotency: the committed result is persisted per `operationId`
/// in the `agent-duplications` settings section
/// (`{operationId: {sourceAgentId, agent, layout}}`, the Bun's
/// `committedAgentDuplication` receipt — the Bun keeps it in its
/// command store, this host in a settings section), and a retry with
/// the same `operationId` replays the recorded `{agent, layout}`
/// (201, no second copy). A receipt for another source agent is a
/// 409; a receipt whose agent is gone is a `host_error`, like the
/// Bun's `duplicatedAgentGone`. Only sequential retries are deduped:
/// two concurrent duplicates with the same `operationId` can still
/// race (no creation queue on this host), and the receipt store
/// grows by one entry per duplication, like the Bun's command log.
///
/// Divergences from the Bun, documented, not hidden: memories and
/// routines are NOT duplicated (the Bun copies both); the copy starts
/// with no memories and no routines. Fields the Bun copies that have
/// no home on this host's agent record are NOT copied (copying them
/// onto `agent_json` would be inert — nothing here reads them):
/// `sessionSettingOverrides`, `additionalFolders`,
/// `excludedFolders` (no such field anywhere in this host),
/// `chatColor`, `liveVoice`, `spokenVoice` (same), `taskLimit`
/// (lives in the limits settings section, `limits.rs`, not on the
/// record), `busyMessageMode` and `memory` (per-agent `own` values
/// in the agent-settings section, `agent_settings.rs`, not on the
/// record — so a source with `memory: false` still yields a copy
/// with memory enabled, the host default). The avatar file copy is
/// best-effort: this host owns no avatar files (it never writes
/// `<userData>/avatars/`), so when the source file is not under this
/// host's `userData` the URL is still remapped to the new id but no
/// file is copied — the file copy stays pending on a host-owned
/// avatar store.

/// A UUID v4: 8-4-4-4-12 hex, version nibble `4`, variant `8`/`9`/`a`/`b`.
pub(super) fn is_uuid_v4(value: &str) -> bool {
    let bytes = value.as_bytes();
    if bytes.len() != 36 {
        return false;
    }
    for (index, byte) in bytes.iter().enumerate() {
        match index {
            8 | 13 | 18 | 23 => {
                if *byte != b'-' {
                    return false;
                }
            }
            14 => {
                if *byte != b'4' {
                    return false;
                }
            }
            19 => {
                if !matches!(byte, b'8' | b'9' | b'a' | b'b' | b'A' | b'B') {
                    return false;
                }
            }
            _ => {
                if !byte.is_ascii_hexdigit() {
                    return false;
                }
            }
        }
    }
    true
}

/// The Bun `duplicateAgentName`: strip a trailing `" copy"` /
/// `" copy N"` (case-insensitive), then append the first free suffix.
/// Suffix detection runs on the lowercased string but cuts chars from
/// the original, so a non-ASCII name cannot panic on a byte boundary.
/// Exhausting all 501 candidates is a 409: the Bun throws instead of
/// inventing a fallback name, so this host does the same.
pub(super) fn duplicate_agent_name(
    source_name: &str,
    existing: &[String],
) -> Result<String, RpcError> {
    let trimmed = source_name.trim().to_string();
    let lower = trimmed.to_lowercase();
    let mut base = trimmed.clone();
    if lower.ends_with(" copy") {
        let keep = trimmed.chars().count().saturating_sub(5);
        base = trimmed.chars().take(keep).collect::<String>();
        base = base.trim_end().to_string();
    } else if let Some(byte_pos) = lower.rfind(" copy ") {
        let suffix = &lower[byte_pos + 6..];
        if !suffix.is_empty() && suffix.chars().all(|c| c.is_ascii_digit()) {
            let char_pos = lower[..byte_pos].chars().count();
            base = trimmed.chars().take(char_pos).collect::<String>();
            base = base.trim_end().to_string();
        }
    }
    if base.is_empty() {
        base = trimmed;
    }
    let taken: std::collections::HashSet<String> =
        existing.iter().map(|name| name.to_lowercase()).collect();
    for index in 1..=501usize {
        let suffix = if index == 1 {
            " copy".to_string()
        } else {
            format!(" copy {index}")
        };
        let keep = 80usize.saturating_sub(suffix.chars().count()).max(1);
        let candidate = format!(
            "{}{}",
            base.chars().take(keep).collect::<String>().trim_end(),
            suffix
        );
        if !taken.contains(&candidate.to_lowercase()) {
            return Ok(candidate);
        }
    }
    // All 501 candidates taken: the Bun throws here instead of
    // inventing a name (`"copy <uuid>"` used to be the fallback).
    Err(RpcError::new(
        "duplicate_name_exhausted",
        "no free duplicate name for this agent",
        409,
    ))
}

/// Recursive copy of a directory tree for a duplicated agent.
/// Every I/O error propagates: a partial copy must fail the
/// duplicate, never pass as a successful one. Symlinks and
/// non-regular entries (fifos, sockets, devices) are not followed
/// or copied; each one is recorded in `skipped` so the caller can
/// log exactly what was left behind.
pub(super) fn copy_dir_strict(
    from: &Path,
    to: &Path,
    skipped: &mut Vec<PathBuf>,
) -> std::io::Result<()> {
    std::fs::create_dir_all(to)?;
    for entry in std::fs::read_dir(from)? {
        let entry = entry?;
        let path = entry.path();
        let target = to.join(entry.file_name());
        let kind = entry.file_type()?;
        if kind.is_symlink() {
            skipped.push(path);
        } else if kind.is_dir() {
            copy_dir_strict(&path, &target, skipped)?;
        } else if kind.is_file() {
            std::fs::copy(&path, &target)?;
        } else {
            skipped.push(path);
        }
    }
    Ok(())
}

/// Canonicalize as much of `path` as exists, keeping the missing
/// tail lexical. A protected directory that does not exist yet
/// (a fresh `userData`) still has to compare correctly against a
/// canonicalized source, or copying its parent would slip through.
pub(super) fn canonicalize_lenient(path: &Path) -> Option<PathBuf> {
    let absolute = if path.is_absolute() {
        path.to_path_buf()
    } else {
        std::env::current_dir().ok()?.join(path)
    };
    for ancestor in absolute.ancestors() {
        if let Ok(canonical) = std::fs::canonicalize(ancestor) {
            let tail = absolute.strip_prefix(ancestor).ok()?;
            return Some(canonical.join(tail));
        }
    }
    None
}

/// Copy the source agent's workspace into the duplicate's, refusing
/// a source that is, or contains, a protected directory (the host
/// `userData`, the host home): `workspacePath` comes from the agent
/// record, so an unvalidated copy could clone the whole host data
/// tree into an agent workspace. A source *inside* a protected
/// directory stays allowed — the normal workspace lives under
/// `userData`/`Agents`, and a project folder lives under home.
/// A source containing the destination is refused too: the copy
/// would recurse into itself. On any failure the partial
/// destination is removed, so no half-copied tree is left behind.
/// Returns the entries skipped by the copy (symlinks and
/// non-regular files) for the caller to record.
pub(super) fn copy_duplicate_workspace(
    source: &Path,
    destination: &Path,
    protected: &[PathBuf],
) -> Result<Vec<PathBuf>, RpcError> {
    let refused = || {
        RpcError::new(
            "duplicate_workspace_refused",
            "o workspace de origem não pode ser copiado",
            403,
        )
    };
    // A source that cannot be canonicalized (missing, unreadable)
    // is a failed copy, not an empty one.
    let canonical_source = std::fs::canonicalize(source).map_err(|_| {
        eprintln!("rpc: duplicate agent workspace source unreadable");
        RpcError::host_error("não foi possível copiar o workspace do agente")
    })?;
    for dir in protected {
        if let Some(canonical_dir) = canonicalize_lenient(dir) {
            if canonical_dir.starts_with(&canonical_source) {
                eprintln!("rpc: duplicate agent workspace source refused");
                return Err(refused());
            }
        }
    }
    // The destination is the duplicate's fresh workspace; if it
    // already exists it is not ours to copy into or clean up.
    if std::fs::symlink_metadata(destination).is_ok() {
        eprintln!("rpc: duplicate agent workspace already exists");
        return Err(RpcError::host_error("cannot duplicate the agent"));
    }
    std::fs::create_dir_all(destination).map_err(|_| {
        eprintln!("rpc: duplicate agent workspace failed");
        RpcError::host_error("cannot duplicate the agent")
    })?;
    let contains_destination = std::fs::canonicalize(destination)
        .map(|canonical_destination| canonical_destination.starts_with(&canonical_source))
        .unwrap_or(false);
    if contains_destination {
        let _ = std::fs::remove_dir_all(destination);
        eprintln!("rpc: duplicate agent workspace source refused");
        return Err(refused());
    }
    let mut skipped = Vec::new();
    if copy_dir_strict(&canonical_source, destination, &mut skipped).is_err() {
        let _ = std::fs::remove_dir_all(destination);
        eprintln!("rpc: duplicate agent workspace copy failed");
        return Err(RpcError::host_error(
            "não foi possível copiar o workspace do agente",
        ));
    }
    Ok(skipped)
}

/// Place the duplicate in the sidebar layout after its source, like
/// `placeDuplicateAfter`: the copy inherits the source's section, and
/// goes before the next agent of that section after the source (or
/// directly after the source when there is none). The layout revision
/// increments once, like every sidebar mutation.
///
/// A save failure is propagated (no 201 on a layout that never
/// reached disk) and the returned layout is re-read from disk after
/// the save, so the caller never answers with an in-memory layout
/// the disk does not have.
pub(super) fn place_duplicate_in_layout(
    ctx: &Ctx,
    source_id: &str,
    duplicate_id: &str,
) -> Result<Value, RpcError> {
    let mut state = load_ui_state(ctx);
    let (sections, order, mut assignments, mut agent_order, revision) =
        layout_parts(state.get("sidebarLayout"));
    let section = assignments.get(source_id).cloned();
    agent_order.retain(|id| id != duplicate_id);
    let insert_at = match agent_order.iter().position(|id| id == source_id) {
        Some(source_pos) => {
            let after = agent_order
                .iter()
                .skip(source_pos + 1)
                .position(|id| assignments.get(id) == section.as_ref())
                .map(|offset| source_pos + 1 + offset)
                .unwrap_or(source_pos + 1);
            after
        }
        None => agent_order.len(),
    };
    agent_order.insert(insert_at, duplicate_id.to_string());
    match section {
        Some(section) => {
            assignments.insert(duplicate_id.to_string(), section);
        }
        None => {
            assignments.remove(duplicate_id);
        }
    }
    let next_revision = revision.saturating_add(1);
    let layout = build_layout_value(next_revision, &sections, &order, &assignments, &agent_order);
    if let Some(map) = state.as_object_mut() {
        map.insert("sidebarLayout".to_string(), layout.clone());
    }
    save_ui_state(ctx, &state)?;
    // Re-read from disk: the 201 names the persisted layout, never an
    // in-memory one the save may have failed to write.
    Ok(state_layout_snapshot(&load_ui_state(ctx)))
}

/// Settings section holding the committed duplication receipts:
/// `{operationId: {sourceAgentId, agent, layout}}`.
pub(super) const DUPLICATIONS_SECTION: &str = "agent-duplications";

/// The committed result of an earlier duplicate with this
/// `operationId` (the Bun's `committedAgentDuplication` receipt), if
/// any. A receipt for another source agent is a 409 (the Bun fails
/// the same way); a receipt whose agent is gone is a `host_error`
/// (the Bun's `duplicatedAgentGone`).
pub(super) fn committed_duplication(
    ctx: &Ctx,
    operation_id: &str,
    source_id: &str,
    agents: &[AgentRow],
) -> Result<Option<Value>, RpcError> {
    let Some(receipt) = settings::load(ctx, DUPLICATIONS_SECTION)
        .get(operation_id)
        .cloned()
    else {
        return Ok(None);
    };
    let receipt_source = receipt.get("sourceAgentId").and_then(Value::as_str);
    if receipt_source != Some(source_id) {
        return Err(RpcError::new(
            "duplicate_operation_conflict",
            "this duplication operation belongs to another source agent",
            409,
        ));
    }
    let (Some(agent), Some(layout)) = (receipt.get("agent"), receipt.get("layout")) else {
        return Err(RpcError::host_error(
            "the agent duplication receipt is invalid",
        ));
    };
    let agent_id = agent.get("id").and_then(Value::as_str).unwrap_or("");
    if !agents.iter().any(|row| row.id == agent_id) {
        return Err(RpcError::host_error("the duplicated agent is gone"));
    }
    Ok(Some(json!({"agent": agent, "layout": layout})))
}

/// Best-effort rollback of a duplicate that failed after its rows
/// were inserted (layout-save or receipt-commit failure): drop the
/// projection rows and restore the sidebar state from before the
/// duplicate, so a retry with the same `operationId` starts clean —
/// the Bun's duplication gate deletes the abandoned agent the same
/// way. Failures here are swallowed: the caller already has the
/// real error to report.
pub(super) async fn rollback_duplicate(
    ctx: &Ctx,
    agent_id: &str,
    thread_id: &str,
    previous_ui_state: &Value,
) {
    let script = format!(
        "DELETE FROM projection_agents WHERE agent_id = {}; DELETE FROM projection_threads WHERE thread_id = {};",
        sql_lit(agent_id),
        sql_lit(thread_id),
    );
    let _ = sqlite_exec(ctx, &script).await;
    let _ = save_ui_state(ctx, previous_ui_state);
}

/// Extension for an avatar mime type, the Bun's `avatarFileExtension`
/// (`packages/contracts/src/avatar-images.ts`): only png/jpeg/webp
/// exist as avatar images.
pub(super) fn avatar_file_extension(mime_type: &str) -> Option<&'static str> {
    match mime_type {
        "image/png" => Some("png"),
        "image/jpeg" => Some("jpg"),
        "image/webp" => Some("webp"),
        _ => None,
    }
}

/// Parse a Bun avatar URL for the expected agent:
/// `openbot-avatar://agent/<id>?v=<uuid-v4>&type=<mime>` (the Bun's
/// `parseAgentAvatarUrl` in `agent-store.ts`). Anything else — null,
/// an external URL, a URL for another agent — is not a per-agent
/// avatar file and is left alone by the caller.
pub(super) fn parse_agent_avatar_url(
    url: &str,
    expected_agent_id: &str,
) -> Option<(String, String)> {
    let rest = url.strip_prefix("openbot-avatar://agent/")?;
    let (id_part, query) = rest.split_once('?')?;
    if id_part != expected_agent_id {
        return None;
    }
    let mut version = None;
    let mut mime_type = None;
    for pair in query.split('&') {
        let (key, value) = pair.split_once('=')?;
        match key {
            "v" => version = Some(value.to_string()),
            "type" => mime_type = Some(value.to_string()),
            _ => {}
        }
    }
    let (version, mime_type) = (version?, mime_type?);
    if !is_uuid_v4(&version) || avatar_file_extension(&mime_type).is_none() {
        return None;
    }
    Some((version, mime_type))
}

/// The copy's `openbot-avatar://` URL (`agentAvatarUrl` in the Bun's
/// `agent-store.ts`). The Bun copies the avatar file
/// `<userData>/avatars/agents/<source-id>/<version>.<ext>` to the new
/// id's directory and remaps the URL; this host does the same when
/// the file is under its `userData`, best-effort (a missing file
/// leaves the URL remapped but no file behind it — this host owns no
/// avatar files, so the file copy stays pending on a host-owned
/// avatar store). A URL in any other shape is copied verbatim: it
/// names no per-agent file to remap.
pub(super) fn duplicate_avatar_url(
    source_bot: &Value,
    source_id: &str,
    new_id: &str,
    user_data: &Path,
) -> Value {
    let source_url = source_bot
        .get("avatarUrl")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let Some((version, mime_type)) = parse_agent_avatar_url(&source_url, source_id) else {
        return source_bot.get("avatarUrl").cloned().unwrap_or(Value::Null);
    };
    let extension = avatar_file_extension(&mime_type).expect("mime checked by the parser");
    let dir = if user_data.is_file() {
        user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| user_data.to_path_buf())
    } else {
        user_data.to_path_buf()
    };
    let avatars_root = dir.join("avatars").join("agents");
    let from = avatars_root
        .join(source_id)
        .join(format!("{version}.{extension}"));
    if std::fs::metadata(&from).is_ok() {
        let to_dir = avatars_root.join(new_id);
        if std::fs::create_dir_all(&to_dir).is_ok() {
            let _ = std::fs::copy(&from, to_dir.join(format!("{version}.{extension}")));
        }
    }
    json!(format!(
        "openbot-avatar://agent/{new_id}?v={version}&type={mime_type}"
    ))
}
