//! Dispatch slice 3 of 4 (moved verbatim from `rpc.rs`; CR-004 module split).

use super::*;

/// Dispatch slice 3 of 4: tried in order by `dispatch_http`, first
/// match wins. Split from the single ~3,300-line match so rustc checks
/// each slice separately (the monolith OOM-killed local and CI rustc
/// processes, measured 17+ GiB RSS in one process).
pub(super) async fn dispatch_part3(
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
        ("POST", ["v1", "admin", "host", "default-provider"]) => Ok((
            http_result(200, provider_settings::default_provider(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "default-provider", "update"]) => Ok((
            http_result(
                200,
                provider_settings::update_default_provider(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-use", "list"]) => Ok((
            http_result(200, provider_settings::provider_use_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-use", "set"]) => Ok((
            http_result(200, provider_settings::provider_use_set(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "provider-environment"]) => Ok((
            http_result(
                200,
                provider_settings::provider_environment(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "provider-environment", "update"]) => Ok((
            http_result(
                200,
                provider_settings::update_provider_environment(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "settings"]) => Ok((
            http_result(
                200,
                provider_settings::detection_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "settings", "update"]) => Ok((
            http_result(
                200,
                provider_settings::update_detection_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "scan-model-servers"]) => Ok((
            http_result(
                200,
                provider_settings::scan_model_servers(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "scan-agents"]) => Ok((
            http_result(200, provider_settings::scan_agents(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "discover-models"]) => Ok((
            http_result(200, provider_settings::discover_models(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "providers", "model-sources"]) => Ok((
            http_result(200, provider_settings::model_sources(ctx, &body).await?),
            Vec::new(),
        )),
        // Account usage (`isV1AccountUsage` in v1.ts): this host has no
        // subscription plan, so the limits list is legitimately empty.
        // The scoped per-agent route exists in the current contract
        // (`scopedUsageRoute`) with the same shape.
        ("GET", ["v1", "agents", "usage"]) | ("GET", ["v1", "agents", _, "usage"]) => Ok((
            http_result(200, openbot_core::hostinfo::account_usage()),
            Vec::new(),
        )),
        // Machine metrics (machine-resources-v1): the app reads with POST;
        // GET is accepted like the other admin reads.
        ("GET" | "POST", ["v1", "admin", "host", "machine", "metrics"]) => {
            let disk_path = if ctx.user_data.exists() {
                ctx.user_data.clone()
            } else {
                ctx.workdir.clone()
            };
            Ok((
                http_result(
                    200,
                    openbot_core::hostinfo::machine_metrics(&disk_path).await,
                ),
                Vec::new(),
            ))
        }
        // Machine alert thresholds (machine-resources-v1). The host stores the
        // settings the app edits; it does not run an alert engine yet, so no
        // `machine-alert` events are emitted.
        ("GET" | "POST", ["v1", "admin", "host", "machine", "alerts"]) => Ok((
            http_result(200, openbot_core::hostinfo::alerts()),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "machine", "alerts", "update"]) => {
            let snapshot = openbot_core::hostinfo::update_alerts(&body)
                .map_err(|error| RpcError::new(&error.code, &error.message, error.status))?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        // Agent admin/host settings + agent defaults (agent-admin-v1,
        // agent-host-settings-v1, agent-defaults-v1): POST admin reads and
        // updates over one own settings file (`agent_settings.rs`).
        ("POST", ["v1", "admin", "agents", "settings"]) => Ok((
            http_result(200, agent_settings::agent_settings_read(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "settings", "update"]) => Ok((
            http_result(
                200,
                agent_settings::agent_settings_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "host-settings"]) => Ok((
            http_result(200, agent_settings::host_settings_read(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "host-settings", "update"]) => Ok((
            http_result(200, agent_settings::host_settings_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "defaults"]) => Ok((
            http_result(200, agent_settings::agent_defaults_read(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "defaults", "update"]) => Ok((
            http_result(
                200,
                agent_settings::agent_defaults_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "defaults", "choice"]) => Ok((
            http_result(
                200,
                agent_settings::agent_defaults_choice(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        // agent-new-chat-v1 / agent-builtin-memory-v1: per-agent app settings
        // on the same section file. The new-chat flag is the effective
        // own ?? host default; builtin memory is a host flag defaulting to
        // true. Unknown agents 404, a missing non-boolean 400s.
        ("POST", ["v1", "admin", "agents", "new-chat"]) => Ok((
            http_result(200, agent_settings::new_chat_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "new-chat", "update"]) => Ok((
            http_result(200, agent_settings::new_chat_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "builtin-memory"]) => Ok((
            http_result(200, agent_settings::memory_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "builtin-memory", "update"]) => Ok((
            http_result(200, agent_settings::memory_update(ctx, &body).await?),
            Vec::new(),
        )),
        // Host timezone (host-timezone-v1): POST read in the app, GET
        // accepted as well; updates rewrite /etc/localtime only when the
        // host opted in with OPENBOT_HEADLESS_ALLOW_HOST_WRITES=1.
        ("GET" | "POST", ["v1", "admin", "host", "timezone"]) => Ok((
            http_result(200, openbot_core::hostinfo::host_timezone()),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "timezone", "update"]) => {
            let snapshot = openbot_core::hostinfo::update_host_timezone(&body)
                .map_err(|error| RpcError::new(&error.code, &error.message, error.status))?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        // Host admin settings B (host-turn-limits-v1 +
        // host-turn-limits-events-v1, host-agent-limit-v1,
        // host-signal-home-v1, host-update-early-access-v1): host state in
        // `settings.rs` sections; the turn-limits update emits
        // `host-turn-limits-changed`.
        ("POST", ["v1", "admin", "host", "turn-limits"]) => Ok((
            http_result(
                200,
                host_admin_settings::turn_limits_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "turn-limits", "update"]) => Ok((
            http_result(
                200,
                host_admin_settings::update_turn_limits(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "agent-limit"]) => Ok((
            http_result(
                200,
                host_admin_settings::agent_limit_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "agent-limit", "update"]) => Ok((
            http_result(
                200,
                host_admin_settings::update_agent_limit(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "signal-home"]) => Ok((
            http_result(
                200,
                host_admin_settings::signal_home_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "signal-home", "update"]) => Ok((
            http_result(
                200,
                host_admin_settings::update_signal_home(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "update", "early-access"]) => Ok((
            http_result(
                200,
                host_admin_settings::early_access_read(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "update", "early-access", "set"]) => Ok((
            http_result(
                200,
                host_admin_settings::set_early_access(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        // Storage (storage-v1 + storage-disk-v1): usage/clear/delete-file
        // live in `storage.rs`; only host-created staging/drafts/logs are
        // ever removed there, never the database.
        ("POST", ["v1", "storage", "usage"]) => {
            let usage = openbot_core::storage::usage(ctx, &body)
                .await
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, usage), Vec::new()))
        }
        ("POST", ["v1", "storage", "delete-file"]) => {
            openbot_core::storage::delete_file(ctx, &body)
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        ("POST", ["v1", "storage", "clear"]) => {
            openbot_core::storage::clear(ctx, &body)
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        ("GET" | "POST", ["v1", "storage", "channel-files"]) => {
            let files = openbot_core::storage_quotas::channel_files_route(ctx, &body)
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, files), Vec::new()))
        }
        ("GET" | "POST", ["v1", "storage", "disk"]) => Ok((
            http_result(200, openbot_core::storage::disk(ctx).await),
            Vec::new(),
        )),
        // Message queue (queue-edit-v1 + agent-thread-queue-v1): the
        // per-agent queue filled by busy `messages` posts. Mutations answer
        // the shapes the app decodes (ignoreResponse for cancel/steer/
        // update/reorder, the snapshot for queue/edit) and announce the new
        // snapshot on the events channel as `queue-changed`.
        ("GET", ["v1", "agents", agent_id, "queue"]) => {
            let snapshot = queue_snapshot(agent_id).await;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "cancel"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            let cancelled = openbot_queue::queue::cancel(agent_id, &delivery_id)
                .await
                .map_err(|_| RpcError::host_error("cannot cancel the queued message"))?;
            if !cancelled {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            // Cancelling the head can unblock the line; the worker may have
            // exited while that entry was held.
            ensure_queue_worker(ctx, agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "steer"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            let _expected_turn = body
                .get("expectedTurnId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("expectedTurnId is required"))?;
            // The running turn id is generated inside `send_chat`, so the
            // expected turn cannot be matched here; steer accepts the
            // delivery and moves it to the front of the queued line.
            let steered = openbot_queue::queue::steer(agent_id, &delivery_id)
                .await
                .map_err(|_| RpcError::host_error("cannot steer the queued message"))?;
            if !steered {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            ensure_queue_worker(ctx, agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "update"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            let text = queue_required_text(&body)?;
            let keep = queue_id_list(&body, "keepAttachmentIds", 10)?;
            let drafts = queue_id_list(&body, "attachmentDraftIds", 10)?;
            let (summaries, draft_ids) = resolve_draft_summaries(ctx, &drafts)?;
            let updated = openbot_queue::queue::update(
                agent_id,
                &delivery_id,
                Some(&text),
                Some(&keep),
                summaries,
                draft_ids,
            )
            .await
            .map_err(|_| RpcError::host_error("cannot update the queued message"))?;
            if !updated {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "edit"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            let edit_id = body
                .get("editId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("editId is required"))?;
            let action = body.get("action").and_then(Value::as_str).unwrap_or("");
            let applied = match action {
                "begin" => openbot_queue::queue::edit_begin(agent_id, &delivery_id, edit_id).await,
                "cancel" => {
                    openbot_queue::queue::edit_cancel(agent_id, &delivery_id, edit_id).await
                }
                "retain-attachments" => {
                    let drafts = queue_id_list(&body, "attachmentDraftIds", 10)?;
                    let (summaries, draft_ids) = resolve_draft_summaries(ctx, &drafts)?;
                    openbot_queue::queue::edit_retain(
                        agent_id,
                        &delivery_id,
                        edit_id,
                        summaries,
                        draft_ids,
                    )
                    .await
                }
                "save" => {
                    let text = queue_required_text(&body)?;
                    let keep = queue_id_list(&body, "keepAttachmentIds", 10)?;
                    let drafts = queue_id_list(&body, "attachmentDraftIds", 10)?;
                    let (summaries, draft_ids) = resolve_draft_summaries(ctx, &drafts)?;
                    openbot_queue::queue::edit_save(
                        agent_id,
                        &delivery_id,
                        edit_id,
                        &text,
                        &keep,
                        summaries,
                        draft_ids,
                    )
                    .await
                }
                _ => return Err(invalid_request("action is invalid")),
            }
            .map_err(|_| RpcError::host_error("cannot edit the queued message"))?;
            if !applied {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            // Saving/cancelling an edit can unblock a held head entry.
            ensure_queue_worker(ctx, agent_id).await;
            let snapshot = queue_snapshot(agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, snapshot), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "reorder"]) => {
            let delivery_ids = queue_id_list(&body, "deliveryIds", 100)?;
            openbot_queue::queue::reorder(agent_id, &delivery_ids)
                .await
                .map_err(|_| RpcError::host_error("cannot reorder the queue"))?;
            ensure_queue_worker(ctx, agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        // Provider restart hold (queue-hold-v1): the app announces a
        // provider CLI restart and the queue snapshot carries the hold
        // until the app cancels it; while it exists the queue worker
        // does not claim or drain the line. This host has no
        // provider-swap lifecycle of its own, so the hold lives until
        // `cancel-restart`; there is no automatic expiry.
        ("POST", ["v1", "agents", agent_id, "providers", "restart"]) => {
            let provider = body
                .get("provider")
                .and_then(Value::as_str)
                .filter(|provider| queue_hold::is_provider_id(provider))
                .ok_or_else(|| invalid_request("provider is required"))?;
            queue_hold::set_restart(agent_id, provider);
            let snapshot = queue_snapshot(agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, snapshot), frames))
        }
        ("POST", ["v1", "agents", agent_id, "providers", "cancel-restart"]) => {
            queue_hold::clear(agent_id);
            // The hold really stopped the worker (no claim/drain while
            // it existed), so clearing it must re-trigger the drain or
            // the held line would wait for the next enqueue.
            ensure_queue_worker(ctx, agent_id).await;
            let snapshot = queue_snapshot(agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, snapshot), frames))
        }
        // Thread queue projection (`agent-thread-queue-v1`): this host has
        // one conversation thread per agent, so the agent's queue is the
        // single thread entry (taskId = its thread id when known).
        ("POST", ["v1", "agent-thread-queue", "list"]) => {
            let list_agent = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let snapshot = queue_snapshot(list_agent).await;
            let deliveries = snapshot
                .get("deliveries")
                .cloned()
                .unwrap_or_else(|| json!([]));
            let task_id = agent_thread_id(ctx, list_agent)
                .await
                .unwrap_or_else(|| list_agent.to_string());
            Ok((
                http_result(
                    200,
                    json!({
                        "agentId": list_agent,
                        "threads": [{"taskId": task_id, "deliveries": deliveries}],
                    }),
                ),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "agent-thread-queue", "reorder"]) => {
            let list_agent = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let delivery_ids = queue_id_list(&body, "deliveryIds", 100)?;
            openbot_queue::queue::reorder(list_agent, &delivery_ids)
                .await
                .map_err(|_| RpcError::host_error("cannot reorder the queue"))?;
            let frames = queue_changed_frames(ctx, list_agent).await;
            Ok((http_result(200, json!({})), frames))
        }
        // Push notifications (`push-notifications/*`): the app probes these
        // every sync burst (android-registration 124x in the 2026-12-08
        // measurement). All answer the codec's empty shape because this
        // host has no push sender or registration store; none is an
        // announced capability. See src/push_notifications.rs.
        ("POST", ["v1", "push-notifications", "android-registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "android-registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "threads"]) => Ok((
            http_result(200, push_notifications::threads(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "voice-call"]) => Ok((
            http_result(200, push_notifications::voice_call(ctx, &body).await?),
            Vec::new(),
        )),
        // Live-activity registrations (`live-activity-push-v1`,
        // `live-activity-push-android-v1`): same honest empty shape as
        // push registrations — no sender, no store. Not announced.
        // See src/push_notifications.rs.
        ("POST", ["v1", "live-activity", "android-registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-activity", "android-registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-activity", "registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-activity", "registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        // Live voice (`live-voice-v1`, `live-voice-account-v1`) and voice
        // transcription (`voice-transcription-v1`): no voice engine and no
        // audio path, so start/stop/transcribe are honest 400s; the live
        // voice account is always null (no provider accounts). None is an
        // announced capability. See src/live_voice.rs.
        ("POST", ["v1", "live-voice", "start"]) => Ok((
            http_result(200, live_voice::start(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-voice", "stop"]) => Ok((
            http_result(200, live_voice::stop(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "live-voice"]) => Ok((
            http_result(200, live_voice::account_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "live-voice", "update"]) => Ok((
            http_result(200, live_voice::account_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "voice", "transcribe"]) => Ok((
            http_result(200, live_voice::transcribe(ctx, &body).await?),
            Vec::new(),
        )),
        // Side question (`side-question-v1` +
        // `side-question-threads-v1`, announced): real tool-less
        // generation on a disposable agent process; `taskId` selects
        // that task's thread. See src/side_question.rs.
        ("POST", ["v1", "side-questions", "ask"]) => Ok((
            http_result(200, side_question::ask(ctx, &body).await?),
            Vec::new(),
        )),
        // Channel folders (`channel-folders-v1`): read/add/remove/browse;
        // announced. See src/channel_folders.rs.
        ("POST", ["v1", "admin", "channels", "folders"]) => Ok((
            http_result(200, channel_folders::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "channels", "folders", "add"]) => Ok((
            http_result(200, channel_folders::add(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "channels", "folders", "remove"]) => Ok((
            http_result(200, channel_folders::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "channels", "folders", "browse"]) => Ok((
            http_result(200, channel_folders::browse(ctx, &body).await?),
            Vec::new(),
        )),
        // Channel extras: the attention queue (`attention-queue-v1`,
        // announced — real items from the held permission registry),
        // notification rules (`notification-rules-v1`, served but not
        // announced — no push sender), agent voices
        // (`agent-voices-v1`, announced) and channel compact
        // availability (always false, not announced; the compact
        // route itself 404s in `chat_history.rs`).
        // See src/channel_extras.rs.
        ("POST", ["v1", "attention-queue", "list"]) => Ok((
            http_result(200, channel_extras::attention_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_read(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules", "defaults"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_defaults(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules", "exception"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_exception(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules", "exception", "remove"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_remove_exception(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-voices"]) => Ok((
            http_result(200, channel_extras::agent_voices_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-voices", "set"]) => Ok((
            http_result(200, channel_extras::agent_voices_set(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "context", "compact-availability"]) => Ok((
            http_result(200, channel_extras::compact_availability(ctx, &body).await?),
            Vec::new(),
        )),

        // Workflows (`workflows-v1`, 66 probes on list): the graph store
        // lives in the `workflows` settings section — list/get/create/
        // rename/delete/save-graph/versions/version-graph/restore-version
        // are real, runs is the empty page, run is a 404 and the run
        // lifecycle is an honest 400 (no engine). `workflows-v1` is not
        // an announced capability (execution does not work); the
        // step-settings/portable/pause routes below are announced, the
        // media/github/media-catalog/media-credit ones are not. See
        // src/workflows.rs.
        ("POST", ["v1", "workflows", "list"]) => Ok((
            http_result(200, workflows::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "get"]) => Ok((
            http_result(200, workflows::get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "create"]) => Ok((
            http_result(200, workflows::create(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "rename"]) => Ok((
            http_result(200, workflows::rename(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "delete"]) => Ok((
            http_result(200, workflows::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "save-graph"]) => Ok((
            http_result(200, workflows::save_graph(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "versions"]) => Ok((
            http_result(200, workflows::versions(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "version-graph"]) => Ok((
            http_result(200, workflows::version_graph(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "restore-version"]) => Ok((
            http_result(200, workflows::restore_version(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "runs"]) => Ok((
            http_result(200, workflows::runs(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "run"]) => Ok((
            http_result(200, workflows::run(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "start-run"]) => Ok((
            http_result(200, workflows::start_run(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "run-step"]) => Ok((
            http_result(200, workflows::run_step(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "stop-step"]) => Ok((
            http_result(200, workflows::stop_step(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "stop-run"]) => Ok((
            http_result(200, workflows::stop_run(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "retry-step"]) => Ok((
            http_result(200, workflows::retry_step(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "decide"]) => Ok((
            http_result(200, workflows::decide(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "rotate-webhook-secret"]) => Ok((
            http_result(200, workflows::rotate_webhook_secret(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow step settings (`workflows-step-settings-v1`): the
        // step's stored node fields (or null). Announced.
        ("POST", ["v1", "workflows", "step-settings"]) => Ok((
            http_result(200, workflows::step_settings(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow portable export (`workflows-portable-v1`): the stored
        // workflow serialized as text. Announced.
        ("POST", ["v1", "workflows", "export"]) => Ok((
            http_result(200, workflows::export(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow pause (`workflows-pause-v1`): flips the stored paused
        // flag. Announced.
        ("POST", ["v1", "workflows", "pause"]) => Ok((
            http_result(200, workflows::pause(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow media (`workflows-media-v1`): honest 400, no media
        // generation on this host. Not announced.
        ("POST", ["v1", "workflows", "media", "keep-picture"]) => Ok((
            http_result(200, workflows::keep_picture(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow GitHub (`workflows-github-v1`): honest 400s, no GitHub
        // integration and no runs on this host. Not announced.
        ("POST", ["v1", "workflows", "github", "catalog"]) => Ok((
            http_result(200, workflows::github_catalog(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "github", "options"]) => Ok((
            http_result(200, workflows::github_options(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "github", "history"]) => Ok((
            http_result(200, workflows::github_history(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "github", "run-last-event"]) => Ok((
            http_result(200, workflows::github_run_last_event(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow media catalogs and credits: empty shapes, no provider
        // signed in (catalogs `{models: []}`, prices `{credits: null}`,
        // providers `false`, balances `null`, accounts `[]`). None of the
        // seven capabilities is announced. See src/workflows.rs.
        ("POST", ["v1", "workflows", "media", "catalog"]) => Ok((
            http_result(200, workflows::media_catalog(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "v2", "catalog"]) => Ok((
            http_result(200, workflows::media_catalog_v2(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "price"]) => Ok((
            http_result(200, workflows::media_price(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "v2", "price"]) => Ok((
            http_result(200, workflows::media_price_v2(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "credit", "catalog"]) => Ok((
            http_result(200, workflows::credit_media_catalog(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "credit", "credits"]) => Ok((
            http_result(200, workflows::credit_media_credits(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "credit", "unavailable"]) => Ok((
            http_result(200, workflows::credit_media_unavailable(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "providers"]) => Ok((
            http_result(200, workflows::sunra_providers(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "credits"]) => Ok((
            http_result(200, workflows::sunra_credits(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "higgsfield", "providers"]) => Ok((
            http_result(200, workflows::higgsfield_providers(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "higgsfield", "credits"]) => Ok((
            http_result(200, workflows::higgsfield_credits(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "service-accounts"]) => Ok((
            http_result(200, workflows::media_service_accounts(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "media", "service-credits"]) => Ok((
            http_result(200, workflows::media_service_credits(ctx, &body).await?),
            Vec::new(),
        )),
        // Admin list routes: the app probes these every sync burst
        // (local-servers 63x, usage-credits and provider accounts 7x
        // each, messaging overview 2-3x, password managers 1x in the
        // 2026-12-08 measurement). Each answers the codec's empty shape
        // because this host has no source for it — and provider accounts
        // must never travel to the app. None is an announced capability
        // except `usage-credits-v1` (the empty `{"accounts": []}` decodes).
        // See src/admin_lists.rs. (`POST /v1/admin/skills/list` used to
        // live here too; it is now served by src/skills.rs.)
        // Local servers (`local-servers-v1`, 63 probes): the list answers
        // the stored snapshot from the registry, and create/delete write
        // it. Announced — all three routes work (the registry only
        // records names; see src/host_files.rs).
        ("POST", ["v1", "admin", "host", "local-servers"]) => Ok((
            http_result(200, host_files::local_servers(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "local-servers", "create"]) => Ok((
            http_result(200, host_files::local_servers_create(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "local-servers", "delete"]) => Ok((
            http_result(200, host_files::local_servers_delete(ctx, &body).await?),
            Vec::new(),
        )),
        // Browser profiles (`browser-profiles-v1`,
        // `browser-profiles-events-v1`): real store over the
        // `browser_profiles` table. Announced — every route works.
        // See src/browser_profiles.rs.
        ("POST", ["v1", "admin", "browser-profiles"]) => Ok((
            http_result(200, browser_profiles::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "create"]) => Ok((
            http_result(200, browser_profiles::create(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "update"]) => Ok((
            http_result(200, browser_profiles::update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "clear"]) => Ok((
            http_result(200, browser_profiles::clear(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "delete"]) => Ok((
            http_result(200, browser_profiles::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "browser-profile"]) => Ok((
            http_result(200, browser_profiles::agent(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "browser-profile", "update"]) => Ok((
            http_result(200, browser_profiles::update_agent(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "browser", "tab-profiles"]) => Ok((
            http_result(200, browser_profiles::tabs(ctx, &body).await?),
            Vec::new(),
        )),
        // Browser proxies (`browser-proxies-v1`): real store over the
        // `browser_proxies` tables, passwords in the 0600 settings
        // section. Not announced — the `computer` route refuses (no
        // member model). See src/browser_proxies.rs.
        ("POST", ["v1", "admin", "browser-proxies"]) => Ok((
            http_result(200, browser_proxies::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-proxies", "save"]) => Ok((
            http_result(200, browser_proxies::save(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-proxies", "delete"]) => Ok((
            http_result(200, browser_proxies::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "proxy"]) => Ok((
            http_result(200, browser_proxies::set_profile_proxy(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-proxies", "computer"]) => Ok((
            http_result(200, browser_proxies::computer(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "list"]) => Ok((
            http_result(200, skills::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "install"]) => Ok((
            http_result(200, skills::install(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "uninstall"]) => Ok((
            http_result(200, skills::uninstall(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "set-enabled"]) => Ok((
            http_result(200, skills::set_enabled(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "library", "list"]) => Ok((
            http_result(200, skills::library_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "library", "delete"]) => Ok((
            http_result(200, skills::library_delete(ctx, &body).await?),
            Vec::new(),
        )),
        _ => return Ok(None),
    };
    __r.map(Some)
}
