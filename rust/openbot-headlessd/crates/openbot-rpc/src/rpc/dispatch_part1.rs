//! Dispatch slice 1 of 4 (moved verbatim from `rpc.rs`; CR-004 module split).

use super::*;

/// Dispatch slice 1 of 4: tried in order by `dispatch_http`, first
/// match wins. Split from the single ~3,300-line match so rustc checks
/// each slice separately (the monolith OOM-killed local and CI rustc
/// processes, measured 17+ GiB RSS in one process).
pub(super) async fn dispatch_part1(
    ctx: &Ctx,
    method: &str,
    seg: &[&str],
    body: &Value,
    query: &Vec<(String, String)>,
    request_id: &str,
    normalized: &str,
    body_transfer: &Option<String>,
    object: &serde_json::Map<String, Value>,
    caps: &[&str],
) -> Result<Option<(Value, Vec<(String, openbot_signal::signal::Payload)>)>, RpcError> {
    let _ = (request_id, normalized, body_transfer, object, caps);
    let __r = match (method, seg) {
        ("GET", ["v1", "compatibility"]) => Ok((
            http_result(
                200,
                json!({
                    "appVersion": env!("CARGO_PKG_VERSION"),
                    "protocol": {"minimum": 9, "maximum": 10},
                    // Only what this host actually serves: attachments go
                    // through the files channel, turn retry through the
                    // retry-turn route. Announcing a capability that has no
                    // handler is worse than omitting it (the app shows a
                    // button that fails).
                    //
                    // Rule (round-2 announce audit): every entry here must
                    // have a producer — a dispatch route (checked by
                    // `scripts/check-capability-routes.py`), a live event,
                    // or a host-side store the routes read — or a
                    // justification comment next to it. A capability with
                    // no route at all is a marker only when the comment
                    // says why (protocol floor, contract marker); anything
                    // else is unannounced until a producer exists. The
                    // `compatibility_announces_audited_capabilities` test
                    // pins the audited set below.
                    "capabilities": [
                        // Protocol-floor markers (SS4.4), not routes: the
                        // host itself requires them from peers
                        // (`protocol_supported`) and advertises
                        // `protocol.minimum = 9`. No handler exists by
                        // design; the guard passes no-route capabilities
                        // as markers.
                        "capability-baseline-v1",
                        "long-capability-lists-v1",
                        "media-attachments",
                        "eml-attachments",
                        "zip-attachments",
                        "mp4-attachments",
                        "svg-attachments",
                        "any-file-attachments",
                        "agent-turn-retry-v1",
                        "agent-pending-runtime-v1",
                        "conversation-pagination",
                        "agent-runtime-snapshots",
                        "attachment-preview-v1",
                        "sidebar-folders-v1",
                        // sidebar-pins-v1: `GET/POST /v1/sidebar-pins` +
                        // `/set`/`/seed` over the persisted UI-state mirror
                        // (`openbot-rust-ui-state.json`).
                        "sidebar-pins-v1",
                        "agent-colors-v1",
                        "agent-hidden-v1",
                        "agent-notification-levels-v1",
                        "context-reset-v1",
                        // agent-memories-v1 stays announced (B4 audit):
                        // the CRUD/selection surface is real and rendered
                        // by the app, and the turn path consumes the
                        // selected memories as agent context.
                        "agent-memories-v1",
                        // agent-routines-v1: host-only marker coined by
                        // the Rust host — no such capability exists in the
                        // Bun `TEAM_CAPABILITY_REGISTRY` (verified against
                        // pin 7ca17a9b41; no `routines-v1` either). The Bun
                        // serves the routine CRUD routes (`GET/POST
                        // /v1/agents/{id}/routines`, `PATCH/DELETE
                        // .../routines/{id}`, `POST .../routines/{id}/test`,
                        // `GET .../routines/{id}/runs`) with no capability
                        // gate at all (`route-agent-routines.ts`,
                        // dispatched unconditionally from
                        // `route-agents.ts`), and the app does not gate the
                        // routines UI on any capability. The Bun's routine
                        // surface is instead split into granular
                        // `routine-*-v1` / `routines-once-v1` capabilities.
                        // The name follows the `agent-*-v1` convention so
                        // `/v1/compatibility` advertises the real producer
                        // (routine CRUD over `projection_agent_routines`
                        // plus the 30 s scheduler tick that fires due
                        // triggers). The app ships no codec for it; the
                        // guard (`scripts/check-capability-routes.py`)
                        // treats it as a host-only marker with no contract
                        // routes to check.
                        "agent-routines-v1",
                        // storage-v1: usage/clear/delete-file routes over
                        // real disk state (`storage.rs`).
                        "storage-v1",
                        "storage-disk-v1",
                        "storage-channel-v1",
                        "queue-edit-v1",
                        "agent-thread-queue-v1",
                        // queue-hold-v1: the `restart-provider` /
                        // `cancel-provider-restart` routes are the hold
                        // source (in-memory store in `openbot_queue::hold`);
                        // `queue_snapshot` projects it onto every queue
                        // snapshot and the queue really stops draining
                        // while it exists (no worker claim/peek/mark;
                        // `cancel-restart` re-triggers the worker).
                        // Proven by `provider_restart_hold_round_trip`
                        // and `a_queue_hold_blocks_the_worker_until_cleared`.
                        // The `sign-in`
                        // reason has no producer here (no provider auth
                        // state) and stays unannounced.
                        "queue-hold-v1",
                        "model-steering-v1",
                        "agent-threads-v1",
                        "agent-thread-reads-v1",
                        "agent-thread-pages-v1",
                        "message-delete-v1",
                        "message-pins-v1",
                        "agent-model-inputs-v1",
                        "model-visibility-v1",
                        "model-visibility-kept-v1",
                        "agent-archived-threads-v1",
                        "agent-thread-branches-v1",
                        "agent-tasks-v1",
                        "agent-queue-task-v1",
                        "machine-resources-v1",
                        "host-timezone-v1",
                        // agent-instructions-v1 stays announced (B4
                        // audit): saves write the real AGENTS.md/CLAUDE.md
                        // in the agent's workspace, which the agent
                        // process reads from its scoped cwd.
                        "agent-instructions-v1",
                        "background-processes-v1",
                        // agent-background-work-v1: `backgroundWork` is
                        // aggregated from live queue snapshots by
                        // `snapshot_activity` and served in the runtime
                        // snapshot (`runtime-snapshot-request`).
                        "agent-background-work-v1",
                        // `agent-usage-limit-v1` stays announced: its
                        // switch route really moves the agent's model
                        // (scoped, see limits.rs) and clears the stored
                        // hold. Memory/task limits are announced again
                        // (fix-2 integration): the memory limit bounds
                        // the essential memories entering the prompt
                        // and the task limit is the per-agent turn
                        // gate. Fast-mode/speed stay NOT announced: no
                        // fast service tier exists in the ACP model
                        // list, so the toggle would do nothing. Routes
                        // stay served (limits.rs).
                        "agent-usage-limit-v1",
                        "agent-memory-limit-v1",
                        "agent-task-limit-v1",
                        "agent-admin-v1",
                        "agent-host-settings-v1",
                        "agent-defaults-v1",
                        // Backup models announced again (fix-2
                        // integration): on a provider usage-limit
                        // failure the turn fails over in stored order,
                        // applying each choice's reasoning effort.
                        "agent-backup-models-v1",
                        "agent-backup-model-effort-v1",
                        // `prompt-cache-ttl-v1`/`-pi`, the compaction-size
                        // trio (`context-compaction-sizes-v1`,
                        // `claude-compact-window-v1`,
                        // `cache-expiry-compaction-v1`) likewise NOT
                        // announced (B4 audit): host settings in
                        // `cache-settings.json` that neither the ACP
                        // session nor the compact path reads. Routes stay
                        // served (cache_settings.rs).
                        "agent-session-settings-v1",
                        // `agent-folders-v1` deliberately NOT announced
                        // (fix-1 audit): the routes stay served, but the
                        // capability is not advertised until it is
                        // verified end to end.
                        "agent-thread-requests-v1",
                        "agent-thread-replies-v1",
                        "agent-thread-files-v1",
                        "thread-message-search-v1",
                        "chat-colors-v1",
                        "agent-access-v1",
                        "conversation-file-search-v1",
                        "storage-user-files-v1",
                        "conversation-unread-from-v1",
                        "conversation-unread",
                        "chat-history-v1",
                        "agent-active-queues-v1",
                        "agent-activity",
                        // `agent-plan-card-v1` deliberately NOT announced
                        // (B4 audit): quick-acknowledgement now reaches
                        // the prompt as an instruction, but no turn
                        // emits a plan card for the capability to gate.
                        // Routes stay served (plan_card.rs).
                        "agent-new-chat-v1",
                        // Builtin memory announced again (fix-2
                        // integration): the flag gates the essential
                        // memories entering the prompt.
                        "agent-builtin-memory-v1",
                        "routine-recovery-v1",
                        "routine-flow-stop-v1",
                        "routine-run-command-v1",
                        "routine-pause-reasons-v1",
                        "routine-run-place-v1",
                        "routines-once-v1",
                        "routine-flows-v1",
                        "routine-results-v1",
                        // routine-quiet-answers-v1: quiet is decided per
                        // run from the run record (`run_is_quiet`:
                        // scheduled/script/webhook); a quiet run still
                        // persists its answer but emits only
                        // `quiet-turn-completed` (`send_chat`, quiet path).
                        "routine-quiet-answers-v1",
                        "pending-approval-v1",
                        "pending-prompts-v1",
                        "provider-default-v1",
                        "provider-use-v1",
                        "provider-environment-v1",
                        "provider-detection-v1",
                        "provider-model-source-v1",
                        "host-appearance-v1",
                        "host-personality-v1",
                        "host-admin-v1",
                        // mcp-servers-v1 + mcp-many-servers-v1: list/save/
                        // delete/toggle/test over the opencode config
                        // (`mcp` map) plus a real MCP probe; `-many` is the
                        // list limit (100), not a second store.
                        "mcp-servers-v1",
                        "mcp-many-servers-v1",
                        "host-turn-limits-v1",
                        // host-turn-limits-events-v1: the
                        // `host-turn-limits-changed` event, emitted by the
                        // update route (`host_admin_settings.rs`).
                        "host-turn-limits-events-v1",
                        // Host agent limit announced again (fix-2
                        // integration): agent creation consults the
                        // stored cap and refuses past it.
                        "host-agent-limit-v1",
                        "host-signal-home-v1",
                        "host-update-early-access-v1",
                        "host-release-v1",
                        "server-audit-v1",
                        "custom-provider-harness-choice-v1",
                        "custom-provider-edit-v1",
                        "custom-provider-harness-v1",
                        "skills-admin-v1",
                        "skill-library-v1",
                        "skill-learning-v1",
                        // Folder capabilities that stay announced (B4
                        // audit) are the app's own organisation surfaces
                        // (sidebar/library/channel/workflow folders): the
                        // persisted tree IS the feature the app renders.
                        // `agent-folders-v1` stays un-announced (fix-1).
                        "library-folders-v1",
                        "github-skills-v1",
                        "mcp-access-v1",
                        // `local-servers-v1` deliberately NOT announced
                        // (fix-1 audit; routes stay served, see
                        // `agent-folders-v1` above).
                        "workspace-directory-v1",
                        "attention-queue-v1",
                        "channel-folders-v1",
                        "agent-voices-v1",
                        "browser-profiles-v1",
                        // browser-profiles-events-v1: the
                        // `browser-profiles-changed` event, emitted on every
                        // profile mutation (`browser_profiles.rs`).
                        "browser-profiles-events-v1",
                        "usage-credits-v1",
                        "email-drafts-v1",
                        // email-templates-v1: real local store
                        // (`email-templates` settings section).
                        "email-templates-v1",
                        // email-signature-cards-v1: real local store
                        // (`email-signature-cards` settings section;
                        // see src/crm_email.rs).
                        "email-signature-cards-v1",
                        "workflow-folders-v1",
                        "workflows-step-settings-v1",
                        "workflows-portable-v1",
                        "workflows-pause-v1",
                        "media-approval-credits-v1",
                        // channel-chats-v1 / channel-delete-v1 /
                        // channel-task-cancel-v1: the full channel page
                        // (read/command/delete/memories/routines over the
                        // projection tables) plus the scheduler wake that
                        // runs queued channel tasks (`channels.rs`).
                        "channel-chats-v1",
                        "channel-delete-v1",
                        "channel-task-cancel-v1",
                        // Deliberately NOT announced (no producer yet):
                        // `ui-blocks-v1` (needs agent tool calls, which
                        // the ACP client does not capture),
                        // `queue-window-v1` (no window trim; see the
                        // test below) and `agent-waits-v1` (list/cancel
                        // are served, but a wait is opened only by the
                        // agent's `openbot.await_event` tool and this
                        // host exposes no agent tools — no MCP tool
                        // surface reaches the agent; see waits.rs).
                        // Do not announce any of them without a
                        // producer and a test.
                        // Remote chat content (`remote-chat-content-v1`)
                        // deliberately NOT announced (fix-1 audit): the
                        // `{enabled}` snapshot routes stay served
                        // (src/host_admin.rs), but the capability is
                        // not advertised until verified end to end.
                        // Round-3 real capabilities (R3-A1–R3-A5): the
                        // `{interval, choices}` snapshot is a real
                        // settings section, `shared-tables` list is the
                        // true empty with delete always 409, and
                        // `feedback-withdraw` answers the exact notFound
                        // contract shape for a known agent. See
                        // src/round3_real_caps.rs. `browsing-memory-v1`
                        // and `memory-review-v1` were un-announced by the
                        // B4 audit: `{enabled}` settings sections with no
                        // browsing/memory-review consumer on this host
                        // (routes stay served).
                        "claude-user-setup-v1",
                        "shared-tables-v1",
                        "feedback-withdraw-v1",
                        // Context compaction (`context-compact-v1`):
                        // host-side handoff rotation over the shared
                        // ACP session — `compact` parks a deterministic
                        // history packet and drops the session, the
                        // next turn carries the packet as a prefix;
                        // `compact-task` refuses 409 unavailable, the
                        // Bun/opencode parity. See `rpc_shared.rs`.
                        "context-compact-v1",
                        // Provider bootstrap (`local-providers`,
                        // `local-providers-v2`, `local-providers-v3`,
                        // `open-providers-v1`): the frozen v5–v8 protocol
                        // files (`team-protocol/v5.ts`–`v8.ts`) attribute
                        // three routes to each — `GET /v1/agents` (long
                        // served), `GET /v1/sidebar-layout` (the UI-state
                        // layout snapshot) and `POST
                        // /v1/agents/*/duplicate` (a real copy plus its
                        // layout placement). All three are served, so all
                        // four are announced.
                        "local-providers",
                        "local-providers-v2",
                        "local-providers-v3",
                        "open-providers-v1",
                        // Side question (`side-question-v1` +
                        // `side-question-threads-v1`): the one ask
                        // route is real — a disposable tool-less
                        // agent process answers out-of-band from the
                        // agent thread's transcript, and `taskId`
                        // selects that task's thread instead (the
                        // `-threads` half). See src/side_question.rs.
                        "side-question-v1",
                        "side-question-threads-v1",
                    ],
                    // V10 `absent`: baseline capabilities this host never
                    // serves (host-admin design §5; Bun
                    // `team-api-server.ts:3669-3670`). `mac-apps-limit-v1`
                    // is absent off macOS and `workspace-only-process-
                    // limit-v1` is absent where processes cannot be
                    // confined; this host is a Linux chroot on Android, so
                    // both hold permanently. Deferred/blocked capabilities
                    // (key rotation, notification rules, instance transfer)
                    // are NOT absent: they are pending decisions, not
                    // confirmed never-servable.
                    "absent": [
                        "mac-apps-limit-v1",
                        "workspace-only-process-limit-v1",
                    ],
                }),
            ),
            Vec::new(),
        )),
        ("GET", ["v1", "health"]) | ("GET", ["v1", "status"]) => Ok((
            http_result(200, json!({"ok": true, "status": "ok"})),
            Vec::new(),
        )),
        ("POST", ["v1", "agents"]) => {
            let created = create_agent(ctx, &body).await?;
            Ok((http_result(201, created), Vec::new()))
        }
        ("PATCH", ["v1", "agents", agent_id]) => {
            let updated = update_agent(ctx, agent_id, &body).await?;
            Ok((http_result(200, updated), Vec::new()))
        }
        ("GET", ["v1", "agents"]) => {
            let agents = load_agents(ctx).await.map(|rows| {
                rows.iter()
                    .map(|row| row.bot.clone())
                    .collect::<Vec<Value>>()
            })?;
            Ok((http_result(200, Value::Array(agents)), Vec::new()))
        }
        ("DELETE", ["v1", "agents", agent_id]) => {
            // One transaction that also removes every child row of the
            // agent's threads (see `threads::delete_agent`); the old
            // two-statement script orphaned those rows.
            threads::delete_agent(ctx, agent_id).await?;
            // A packet parked by an earlier compact excerpts the
            // deleted agent's history; it must not outlive the agent
            // (registry + disk mirror), or a re-created agent with the
            // same id would inherit it.
            forget_pending_handoff(ctx, agent_id);
            notify_agents_changed(ctx).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        // Agent duplication (`POST /v1/agents/<id>/duplicate`, the frozen
        // v5–v8 route): a real copy of the agent record — same provider,
        // model, effort, title, description, access and avatar, new id
        // and thread, `" copy"` name — placed right after the source in
        // the sidebar layout. 201 `{agent, layout}` (Bun
        // `route-agents.ts` + `duplication-gate.ts`). Announced through
        // `local-providers`, `local-providers-v2`,
        // `local-providers-v3` and `open-providers-v1`.
        ("POST", ["v1", "agents", agent_id, "duplicate"]) => {
            let duplicated = duplicate_agent(ctx, agent_id, &body).await?;
            Ok((http_result(201, duplicated), Vec::new()))
        }
        // Agent instruction files (agent-instructions-v1): read/save the
        // AGENTS.md / CLAUDE.md of the agent's working directory; saves
        // carry optimistic-concurrency `expected` (409 on mismatch).
        ("POST", ["v1", "admin", "agents", "instructions"]) => {
            let snapshot = instructions::read_instructions(ctx, &body)?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        ("POST", ["v1", "admin", "agents", "instructions", "save"]) => {
            let snapshot = instructions::save_instructions(ctx, &body)?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        // Custom agents (custom-agents-v1): no spawner on this host, so all
        // three admin routes answer 400 before the body is read — the same
        // refusal Bun makes when its custom-agent service is absent.
        ("POST", ["v1", "admin", "custom-agents", "list"])
        | ("POST", ["v1", "admin", "custom-agents", "save"])
        | ("POST", ["v1", "admin", "custom-agents", "delete"]) => Err(custom_agents::unavailable()),
        // Agent transfer (agent-import-v1/v2, hermes-import-v1,
        // agent-install-v1, agent-publish-v1, agent-update-v1): no import,
        // install or publish producer on this host, so all fifteen routes
        // answer 400 before the body is read — the same refusal Bun makes
        // when the service or capability is absent. Marketplace
        // install/publish is a refused family (ROADMAP P1.5). See
        // `agent_transfer`; none of the six capabilities is announced.
        ("POST", ["v1", "agent-import", "stage"])
        | ("POST", ["v1", "agent-import", "apply"])
        | ("POST", ["v1", "agent-import", "discard"])
        | ("POST", ["v1", "agent-import", "v2", "open"])
        | ("POST", ["v1", "agent-import", "v2", "chunk"])
        | ("POST", ["v1", "agent-import", "v2", "stage"]) => {
            Err(agent_transfer::unavailable_import())
        }
        ("POST", ["v1", "hermes-import", "read"])
        | ("POST", ["v1", "hermes-import", "apply"])
        | ("POST", ["v1", "hermes-import", "discard"]) => Err(agent_transfer::unavailable_hermes()),
        ("POST", ["v1", "admin", "agents", "install-marketplace"])
        | ("POST", ["v1", "admin", "agents", "install-template"]) => {
            Err(agent_transfer::unavailable_install())
        }
        ("POST", ["v1", "admin", "agents", "template-preview"])
        | ("POST", ["v1", "admin", "agents", "template-publish"])
        | ("POST", ["v1", "admin", "agents", "template-unpublish"]) => {
            Err(agent_transfer::unavailable_publish())
        }
        ("POST", ["v1", "admin", "agents", "update-marketplace"]) => {
            Err(agent_transfer::unavailable_update())
        }
        ("GET", ["v1", "agents", "status"]) => {
            // Real v1 agent-status (Bun `AgentStatus` shape,
            // ipc-agent-status.ts): phase/providers/chat are derived
            // from the live ACP scopes, the per-agent queues and the
            // persisted agent rows — see `agents_status`.
            Ok((http_result(200, agents_status(ctx).await), Vec::new()))
        }
        ("GET", ["v1", "agents", agent_id, "conversation"]) => {
            let snapshot = load_conversation(ctx, agent_id).await?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        ("GET", ["v1", "agents", agent_id, "conversation-page"]) => {
            let page = load_conversation_page(ctx, agent_id, &query).await?;
            Ok((http_result(200, page), Vec::new()))
        }
        // thread-message-search-v1: conversation messages whose text holds
        // the query, over the same projection and exclusions as the fork
        // (`src/thread_search.rs`).
        ("POST", ["v1", "messages", "search-threads"]) => Ok((
            http_result(200, thread_search::search(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agents", agent_id, "messages"]) => {
            // B5: always the queued Bun API. Validation (agent exists,
            // text bound, attachment drafts resolve, attachment cap)
            // happens synchronously in `queue_message`; the 202 receipt
            // answers at once and the per-agent queue worker owns the
            // turn in the background (persist, streamed/final events,
            // failure as `error` + `turn-completed` frames). No
            // synchronous fast-path turn, so a slow agent never holds
            // the RPC response hostage.
            let (receipt, frames) = queue_message(ctx, agent_id, &body).await?;
            Ok((http_result(202, receipt), frames))
        }
        ("POST", ["v1", "agents", agent_id, "interrupt"]) => {
            // Scoped cancel (B2): only this agent's session — and, when
            // the body names a `threadId`, only that thread's — is
            // cancelled; another agent's turn is never touched. The Bun
            // body is `{turnId}` (route-agent-queue.ts) and an unknown
            // agent is a 404 (`requireListedAgent`); `turnId` is accepted
            // and ignored, `threadId` selects the scope. The client
            // ignores this body (`ignoreResponse`), so the historical
            // `{ok, cancelled}` shape stays (`cancelled=false` = no live
            // session in that scope, nothing to stop).
            if !agent_exists(ctx, agent_id).await? {
                return Err(RpcError::new("agent_not_found", "agent not found", 404));
            }
            let thread_id = body_thread_id(&body)?;
            let cancelled = ctx.acp.cancel_scope(agent_id, thread_id.as_deref()).await;
            eprintln!("rpc: interrupt agent={agent_id} cancelled={cancelled}");
            Ok((
                http_result(200, json!({"ok": true, "cancelled": cancelled})),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "agents", agent_id, "retry-turn"])
        | ("POST", ["v1", "agents", agent_id, "retry-turn", "model"]) => {
            // Re-run the failed turn's original user prompt, never the
            // agent's reply (`chat_history::retry_prompt` selects only
            // user messages, keyed by the body's turnId when given).
            // The reply reaches the client through the events channel,
            // not the response. No retryable prompt is the Bun
            // `error.agent.retryUnavailable`.
            let snapshot = load_conversation(ctx, agent_id).await?;
            let turn_id = body
                .get("turnId")
                .and_then(Value::as_str)
                .filter(|id| !id.is_empty());
            let prompt = snapshot
                .get("messages")
                .and_then(Value::as_array)
                .and_then(|messages| chat_history::retry_prompt(messages, turn_id));
            let retry_unavailable =
                || RpcError::new("retry_unavailable", "This turn cannot be retried now.", 409);
            match prompt {
                Some(prompt) => {
                    // Claim once per failed turn: a duplicate retry
                    // (double tap, lost response) must not re-run it.
                    let claim_key = turn_id
                        .map(str::to_string)
                        .or_else(|| {
                            prompt
                                .get("turnId")
                                .and_then(Value::as_str)
                                .map(str::to_string)
                        })
                        .or_else(|| {
                            prompt
                                .get("messageId")
                                .and_then(Value::as_str)
                                .map(str::to_string)
                        })
                        .unwrap_or_default();
                    if !claim_key.is_empty() && !chat_history::claim_retry(agent_id, &claim_key) {
                        return Err(retry_unavailable());
                    }
                    let text = prompt
                        .get("text")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_string();
                    // `retry-turn/model` carries the model to retry on; apply
                    // it to the agent row first so send_chat picks it up.
                    if normalized.ends_with("/model") {
                        if let Some(model) = body.get("model").and_then(Value::as_str) {
                            let provider = model.split('/').next().unwrap_or("");
                            if !provider.is_empty() && model.len() <= 160 {
                                let _ = update_agent_runtime(
                                    ctx,
                                    agent_id,
                                    provider,
                                    model,
                                    body.get("reasoningEffort").and_then(Value::as_str),
                                )
                                .await;
                                // Apply to this agent/thread's session only;
                                // the persisted row above is the fallback the
                                // retry turn itself reads.
                                let scope = agent_scope(ctx, agent_id, None).await;
                                let _ = ctx.acp.set_model_scoped(&scope, model).await;
                            }
                        }
                    }
                    let sent =
                        send_chat(ctx, request_id, agent_id, &json!({"text": text}), false).await?;
                    Ok((
                        http_result(200, json!({"ok": true})),
                        text_frames(sent.event_frames),
                    ))
                }
                None => Err(retry_unavailable()),
            }
        }
        // Model picker: the app persists provider/model/reasoningEffort per
        // agent while the agent keeps running (`agent-pending-runtime-v1`).
        ("POST", ["v1", "agent-pending-runtime", "update"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let provider = body
                .get("provider")
                .and_then(Value::as_str)
                .filter(|p| !p.is_empty() && p.len() <= 128)
                .ok_or_else(|| invalid_request("provider is required"))?;
            let model = body
                .get("model")
                .and_then(Value::as_str)
                .filter(|m| !m.is_empty() && m.len() <= 160)
                .ok_or_else(|| invalid_request("model is required"))?;
            let effort = body
                .get("reasoningEffort")
                .and_then(Value::as_str)
                .filter(|e| !e.is_empty() && e.len() <= 32);
            let combined = if model.contains('/') {
                model.to_string()
            } else {
                format!("{provider}/{model}")
            };
            update_agent_runtime(ctx, agent_id, provider, &combined, effort).await?;
            // Keep this agent/thread's live ACP session in step with the
            // picker — scoped, so another agent's session keeps its own
            // model. Best-effort: the persisted row is what the next
            // turn reads, a live-apply failure must not fail the picker.
            let scope = agent_scope(ctx, agent_id, body_thread_id(&body)?.as_deref()).await;
            if let Err(error) = ctx.acp.set_model_scoped(&scope, &combined).await {
                eprintln!("rpc: pending-runtime model not applied live: {error}");
            }
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Read state: the app marks a conversation read/unread and expects the
        // resulting state back (badges). Failures (unknown agent, unreadable
        // DB) surface as errors instead of a zero state: a zero state after
        // marking unread would clear the badge the app just asked to raise.
        ("POST", ["v1", "agents", agent_id, "conversation", "read"])
        | ("POST", ["v1", "agents", agent_id, "conversation", "unread"]) => {
            let read = normalized.ends_with("/read");
            let through = body
                .get("throughMessageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .map(str::to_string);
            let state = mark_conversation_read(
                ctx,
                agent_id,
                if read { through.as_deref() } else { None },
                read,
            )
            .await?;
            Ok((http_result(200, state), Vec::new()))
        }
        // Agent memories: list/create/update/delete (agent-memories-v1).
        ("GET", ["v1", "agents", agent_id, "memories"]) => {
            let memories = load_memories(ctx, agent_id).await;
            Ok((http_result(200, Value::Array(memories)), Vec::new()))
        }
        ("POST", ["v1", "agents", agent_id, "memories"]) => {
            let text = body
                .get("text")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|text| !text.is_empty() && text.chars().count() <= 4_000)
                .ok_or_else(|| invalid_request("text is required"))?;
            let memory = save_memory(ctx, agent_id, None, text).await?;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(200, memory), Vec::new()))
        }
        ("PATCH", ["v1", "agents", agent_id, "memories", memory_id]) => {
            let text = body
                .get("text")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|text| !text.is_empty() && text.chars().count() <= 4_000)
                .ok_or_else(|| invalid_request("text is required"))?;
            let memory = save_memory(ctx, agent_id, Some(memory_id), text).await?;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(200, memory), Vec::new()))
        }
        ("DELETE", ["v1", "agents", agent_id, "memories", memory_id]) => {
            let _ = agent_id;
            let _ = sqlite_exec(
                ctx,
                &format!(
                    "DELETE FROM projection_agent_memories WHERE memory_id = {};",
                    sql_lit(memory_id)
                ),
            )
            .await;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        // Clear every memory of one agent (same codec, no `memoryId`). The
        // orphan selection rows go with them; `memories-changed` refreshes
        // the app like the per-id delete.
        ("DELETE", ["v1", "agents", agent_id, "memories"]) => {
            agent_memories::clear_memories(ctx, agent_id).await?;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        // Paged review and the essential/searchable selection of the agent's
        // memories (agent-memories-v1). The listing is id-ordered and strips
        // `site`; the selection state is backed by
        // `agent_memory_selections`; `inclusion` is the revision-checked
        // toggle.
        ("POST", ["v1", "agent-memories", "page"]) => Ok((
            http_result(200, agent_memories::memory_page(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-memories", "selection"]) => Ok((
            http_result(200, agent_memories::memory_selection(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-memories", "inclusion"]) => Ok((
            http_result(200, agent_memories::memory_inclusion(ctx, &body).await?),
            Vec::new(),
        )),
        // Per-agent backup model order (agent-backup-models-v1): read the
        // configured fallback chain, or replace/clear it. The settings
        // shape is `{backupModels, usageLimitReturn}`; `backupModels` is
        // `null` until configured (the codec marks it nullable).
        ("POST", ["v1", "admin", "agents", "backup-models"]) => Ok((
            http_result(
                200,
                backup_models::backup_models_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "backup-models", "update"]) => Ok((
            http_result(200, backup_models::backup_models_update(ctx, &body).await?),
            Vec::new(),
        )),
        // Agent session settings (agent-session-settings-v1): the ACP
        // `configOptions` snapshot plus this agent's persisted overrides.
        ("POST", ["v1", "admin", "agents", "session-settings"]) => {
            let agent_id = session_settings_agent_id(ctx, &body).await?;
            Ok((
                http_result(200, session_settings_body(ctx, &agent_id).await),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "agents", "session-settings", "set"]) => {
            let agent_id = session_settings_agent_id(ctx, &body).await?;
            let setting_id = session_setting_id(&body)?;
            let value = match body.get("value") {
                Some(Value::Bool(flag)) => Value::Bool(*flag),
                Some(Value::String(text)) if text.chars().count() <= 4096 => {
                    Value::String(text.clone())
                }
                _ => return Err(invalid_request("value is invalid")),
            };
            set_session_setting(ctx, &agent_id, &setting_id, &value).await?;
            Ok((
                http_result(200, session_settings_body(ctx, &agent_id).await),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "agents", "session-settings", "reset"]) => {
            let agent_id = session_settings_agent_id(ctx, &body).await?;
            let setting_id = session_setting_id(&body)?;
            reset_session_setting(ctx, &agent_id, &setting_id).await?;
            Ok((
                http_result(200, session_settings_body(ctx, &agent_id).await),
                Vec::new(),
            ))
        }
        // New chat: rotate the agent's thread and drop the ACP session so the
        // next turn starts with an empty context (context-reset-v1).
        ("POST", ["v1", "agent-context", "clear"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            // Scoped guard (B2): only THIS agent's queued/running work
            // blocks the clear — another agent's turn no longer does
            // (the old global turn lock refused for everyone). A queued
            // delivery must not land in the fresh thread, so refuse at
            // once (409, like compact), never queue behind it.
            if openbot_queue::queue::is_busy(agent_id).await {
                return Err(RpcError::new(
                    "conflict",
                    "Wait for the active turn and queue to finish before starting a new chat.",
                    409,
                ));
            }
            // The scope being discarded: the body's `threadId` when it
            // names one, else the agent's current thread (captured
            // before the rotation repoints the agent).
            let thread_id = match body_thread_id(&body)? {
                Some(thread_id) => Some(thread_id),
                None => agent_thread_id(ctx, agent_id).await,
            };
            rotate_thread(ctx, agent_id).await?;
            // A packet parked by an earlier compact belongs to the
            // discarded thread; it must not leak into the new chat.
            forget_pending_handoff(ctx, agent_id);
            // Drop only this agent/thread's ACP session; every other
            // agent keeps its context (B1/B2).
            let _ = ctx.acp.reset_scope(agent_id, thread_id.as_deref()).await;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Reactions: one emoji per message (`emoji: null` clears it).
        ("POST", ["v1", "agents", _agent_id, "reactions"]) => {
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            let emoji = match body.get("emoji") {
                None | Some(Value::Null) => None,
                Some(Value::String(text)) if !text.is_empty() && text.chars().count() <= 32 => {
                    Some(text.clone())
                }
                _ => return Err(invalid_request("emoji is invalid")),
            };
            set_reaction(ctx, message_id, emoji.as_deref()).await?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Per-agent limits the app edits (agent-usage-limit-v1,
        // agent-memory-limit-v1, agent-task-limit-v1, agent-fast-mode-v1,
        // agent-speed-v1 settings): handlers and the shared
        // `<userData>/settings/limits.json` store live in `limits.rs`. The
        // speed models list above stays on the ACP cache.
        ("POST", ["v1", "admin", "host", "agent-memory-limit"]) => Ok((
            http_result(200, crate::limits::memory_limit_get(&ctx.user_data)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "agent-memory-limit", "update"]) => Ok((
            http_result(
                200,
                crate::limits::memory_limit_update(&ctx.user_data, &body)?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "task-limit"]) => Ok((
            http_result(200, crate::limits::task_limit_get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "task-limit", "update"]) => Ok((
            http_result(200, crate::limits::task_limit_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-fast-mode"]) => Ok((
            http_result(200, crate::limits::fast_mode_get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-fast-mode", "update"]) => Ok((
            http_result(200, crate::limits::fast_mode_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-speed"]) => Ok((
            http_result(200, crate::limits::speed_get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-speed", "update"]) => Ok((
            http_result(200, crate::limits::speed_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-usage-limit", "list"]) => Ok((
            http_result(200, crate::limits::usage_limit_snapshot(&ctx.user_data)),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-usage-limit", "switch"]) => Ok((
            http_result(200, crate::limits::usage_limit_switch(ctx, &body).await?),
            Vec::new(),
        )),
        // Delete one message (the app gates this on message-delete-v1).
        ("POST", ["v1", "messages", "delete"]) => {
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            delete_message(ctx, message_id).await?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Task-scoped delete (message-delete-v1 `task`): the same delete, but
        // the message must belong to the task's thread, so a stale taskId
        // cannot remove a message from another conversation.
        ("POST", ["v1", "messages", "delete-task"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let task_id = body
                .get("taskId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("taskId is required"))?;
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            let thread_id = threads::resolve_task_thread(ctx, agent_id, task_id, None).await?;
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT 1 AS found FROM projection_thread_messages \
                     WHERE thread_id = {thread} AND message_id = {message} LIMIT 1;",
                    thread = sql_lit(&thread_id),
                    message = sql_lit(message_id)
                ),
            )
            .await?;
            if rows.is_empty() {
                return Err(RpcError::new("not_found", "message not found", 404));
            }
            delete_message(ctx, message_id).await?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Channel-scoped delete (message-delete-v1 `channel`). This host
        // serves no channel message store, so the only honest answer is 404:
        // the channel is unknown here, and returning 200 would claim a delete
        // that never happened.
        ("POST", ["v1", "channels", "messages", "delete"]) => {
            let channel_id = body
                .get("channelId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("channelId is required"))?;
            let known = threads::existing_tables(ctx, &["projection_channels"])
                .await
                .into_iter()
                .any(|table| table == "projection_channels");
            if known {
                let rows = sqlite_json_rows(
                    ctx,
                    &format!(
                        "SELECT 1 AS found FROM projection_channels WHERE channel_id = {} LIMIT 1;",
                        sql_lit(channel_id)
                    ),
                )
                .await
                .unwrap_or_default();
                if rows.is_empty() {
                    return Err(RpcError::new("not_found", "channel not found", 404));
                }
            }
            Err(RpcError::new("not_found", "channel message not found", 404))
        }
        // Thread window around one message (message-pins-v1 `readThread`):
        // the conversation slice the app shows when a pinned message is
        // opened, plus whether older/newer messages exist.
        ("POST", ["v1", "message-pins", "read-thread"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            let limit = body
                .get("limit")
                .and_then(Value::as_u64)
                .unwrap_or(50)
                .clamp(1, 200);
            let query = vec![
                ("around".to_string(), message_id.to_string()),
                ("limit".to_string(), limit.to_string()),
            ];
            let page = load_conversation_page(ctx, agent_id, &query).await?;
            let has_older = page
                .pointer("/pageInfo/hasOlder")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            // The page IS the conversation snapshot plus a `pageInfo` tail;
            // the codec wants the snapshot without the paging metadata.
            let mut conversation = page.clone();
            if let Some(map) = conversation.as_object_mut() {
                map.remove("pageInfo");
            }
            // Newer messages exist when the newest message of the thread is
            // not the anchor itself.
            let has_newer = match resolve_thread(ctx, agent_id).await? {
                Some(thread_id) => threads::latest_message_id(ctx, &thread_id)
                    .await
                    .is_some_and(|latest| latest != message_id),
                None => false,
            };
            Ok((
                http_result(
                    200,
                    json!({
                        "conversation": conversation,
                        "hasOlder": has_older,
                        "hasNewer": has_newer,
                    }),
                ),
                Vec::new(),
            ))
        }
        // Message search: the app's search screen (no capability gate).
        ("GET", ["v1", "messages", "search"]) => {
            let query_text = query_get(&query, "q").unwrap_or_default();
            let limit = query_get(&query, "limit")
                .and_then(|value| value.parse::<usize>().ok())
                .unwrap_or(50)
                .clamp(1, 100);
            let offset = query_get(&query, "cursor")
                .and_then(|cursor| cursor.strip_prefix("offset:").map(str::to_string))
                .and_then(|value| value.parse::<usize>().ok())
                .unwrap_or(0);
            let page = search_messages(ctx, &query_text, limit, offset).await?;
            Ok((http_result(200, page), Vec::new()))
        }
        // Agent tasks (agent-tasks-v1): list/read/stop/close/reopen
        // over the thread registry; start/send run the turn through
        // the same dispatch as the messages route.
        ("POST", ["v1", "agent-tasks", "list"]) => {
            Ok((http_result(200, tasks::list(ctx, &body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-tasks", "read"]) => {
            Ok((http_result(200, tasks::read(ctx, &body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-tasks", "stop"]) => {
            Ok((http_result(200, tasks::stop(ctx, &body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-tasks", "close"]) => Ok((
            http_result(200, tasks::close(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-tasks", "reopen"]) => Ok((
            http_result(200, tasks::reopen(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-tasks", "start"]) => {
            let (task, frames) = tasks::start(ctx, &body).await?;
            Ok((http_result(200, task), frames))
        }
        ("POST", ["v1", "agent-tasks", "send"]) => {
            let (receipt, frames) = tasks::send(ctx, &body).await?;
            Ok((http_result(202, receipt), frames))
        }
        // agent-queue-task-v1: turn a queued delivery into a task (the
        // `start` shape). The task is created before the delivery is
        // cancelled so a turn can never be run twice.
        ("POST", ["v1", "agent-tasks", "from-queued-message"]) => {
            let (task, frames) = tasks::from_queued_message(ctx, &body).await?;
            Ok((http_result(200, task), frames))
        }
        // Attachments. The app streams the bytes over the `files` channel
        // first and then calls this route with `bodyTransferId`.
        ("POST", ["v1", "attachments"]) => {
            let Some(transfer_id) = body_transfer.as_deref() else {
                return Err(RpcError::new(
                    "invalid_request",
                    "bodyTransferId is required",
                    400,
                ));
            };
            let Some(staged) = ctx.files.take_staged(transfer_id) else {
                return Err(RpcError::new(
                    "invalid_request",
                    "upload not found or incomplete",
                    400,
                ));
            };
            let name = query_get(&query, "name");
            let mime = object.get("contentType").and_then(Value::as_str);
            match ctx.files.save_attachment(&staged, name.as_deref(), mime) {
                Ok(summary) => Ok((http_result(201, summary), Vec::new())),
                Err(fault) => {
                    eprintln!("rpc: attachment save failed code={}", fault.code);
                    Err(RpcError::new("invalid_attachment", &fault.message, 400))
                }
            }
        }
        // A non-JSON response is streamed over `files` and referenced from the
        // RPC result (`{status, body: null, file}`), per spec §4.1.
        _ => return Ok(None),
    };
    __r.map(Some)
}
