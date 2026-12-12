//! Dispatch slice 2 of 4 (moved verbatim from `rpc.rs`; CR-004 module split).

use super::*;

/// Dispatch slice 2 of 4: tried in order by `dispatch_http`, first
/// match wins. Split from the single ~3,300-line match so rustc checks
/// each slice separately (the monolith OOM-killed local and CI rustc
/// processes, measured 17+ GiB RSS in one process).
pub(super) async fn dispatch_part2(
    ctx: &Ctx,
    request: DispatchRequest<'_>,
) -> Result<Option<(Value, Vec<(String, openbot_signal::signal::Payload)>)>, RpcError> {
    let DispatchRequest {
        method,
        seg,
        body,
        query,
        request_id,
        ..
    } = request;
    let result = route_groups! { (method, seg); return Ok(None);
    {
        // Non-JSON responses are streamed over `files` and referenced from
        // the RPC result (`{status, body: null, file}`), per spec §4.1.
        ("GET", ["v1", "attachments", attachment_id])
        | ("GET", ["v1", "attachments", attachment_id, "preview"]) => {
            let Some(staged) = ctx.files.attachment(attachment_id) else {
                return Err(RpcError::new("not_found", "attachment not found", 404));
            };
            let transfer_id = new_uuid();
            let (open, chunks, complete) = openbot_core::files::Store::download_frames(
                &staged,
                &transfer_id,
                Some(request_id),
            );
            let mut frames = Vec::with_capacity(chunks.len() + 2);
            frames.push((
                "files".to_string(),
                openbot_signal::signal::Payload::Text(open.to_string()),
            ));
            for chunk in chunks {
                frames.push((
                    "files".to_string(),
                    openbot_signal::signal::Payload::Binary(chunk),
                ));
            }
            frames.push((
                "files".to_string(),
                openbot_signal::signal::Payload::Text(complete.to_string()),
            ));
            Ok((
                json!({
                    "status": 200,
                    "body": Value::Null,
                    "file": {
                        "transferId": transfer_id,
                        "name": staged.name,
                        "mimeType": staged.mime,
                        "size": staged.size,
                    },
                }),
                frames,
            ))
        }
        ("DELETE", ["v1", "attachments", attachment_id]) => {
            if ctx.files.delete_attachment(attachment_id) {
                Ok((http_result(204, json!({})), Vec::new()))
            } else {
                Err(RpcError::new("not_found", "attachment not found", 404))
            }
        }
        // UI-state routes. The Bun handlers are POST-only reads (empty body);
        // GET is accepted too so a method variance cannot re-open the polling
        // loop. Mutations live on the /set, /actions, /seed and /server
        // subroutes, exactly as in the Bun route modules.
        // Sidebar layout (`GET /v1/sidebar-layout`, the frozen v5–v8
        // route): the same UI-state snapshot the sidebar-folders read
        // returns. Announced through `local-providers`,
        // `local-providers-v2`, `local-providers-v3` and
        // `open-providers-v1`.
        ("GET" | "POST", ["v1", "sidebar-layout"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_layout_snapshot(&state)), Vec::new()))
        }
        ("GET" | "POST", ["v1", "sidebar-folders"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_layout_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "sidebar-folders", "actions"]) => Ok((
            http_result(200, route_sidebar_action(ctx, body)?),
            Vec::new(),
        )),
        ("GET" | "POST", ["v1", "hidden-agents"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_hidden_snapshot(&state)), Vec::new()))
        }
        // Agent folders (agent-folders-v1): per-agent extra folders and
        // folder exclusions, browsing included (`agent_folders.rs`).
        ("POST", ["v1", "admin", "agents", "folders"]) => Ok((
            http_result(200, agent_folders::agent_folders_list(ctx, body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "add"]) => Ok((
            http_result(200, agent_folders::agent_folders_add(ctx, body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "remove"]) => Ok((
            http_result(200, agent_folders::agent_folders_remove(ctx, body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "exclude"]) => Ok((
            http_result(200, agent_folders::agent_folders_exclude(ctx, body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "include"]) => Ok((
            http_result(200, agent_folders::agent_folders_include(ctx, body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "browse"]) => Ok((
            http_result(200, agent_folders::agent_folders_browse(ctx, body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "hidden-agents", "set"]) => {
            Ok((http_result(200, route_hidden_set(ctx, body)?), Vec::new()))
        }
        ("GET" | "POST", ["v1", "agent-colors"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_colors_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "agent-colors", "set"]) => {
            Ok((http_result(200, route_color_set(ctx, body)?), Vec::new()))
        }
    } {
        ("GET" | "POST", ["v1", "sidebar-pins"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_pins_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "sidebar-pins", "set"]) | ("POST", ["v1", "sidebar-pins", "seed"]) => {
            Ok((http_result(200, route_pins_set(ctx, body)?), Vec::new()))
        }
        ("GET" | "POST", ["v1", "agent-notification-levels"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_levels_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "agent-notification-levels", "set"]) => {
            Ok((http_result(200, route_level_set(ctx, body)?), Vec::new()))
        }
        ("POST", ["v1", "agent-notification-levels", "server"]) => Ok((
            http_result(200, route_level_server(ctx, body)?),
            Vec::new(),
        )),
        ("GET", ["v1", "agents", "conversation-reads"]) => Ok((
            http_result(200, load_conversation_reads(ctx).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "background-processes", "list"]) => {
            // Walks /proc: filesystem work that must not run on a worker.
            let processes = tokio::task::spawn_blocking(crate::procs::list_processes)
                .await
                .unwrap_or_default();
            Ok((
                http_result(200, json!({"processes": processes})),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "background-processes", "stop"]) => {
            let id = body
                .get("id")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            // SIGTERM plus up to 3 s of waiting: blocking work, off the
            // async runtime so a stubborn child cannot stall other requests.
            let stopped =
                tokio::task::spawn_blocking(move || crate::procs::stop_process(&id)).await;
            let outcome = match stopped {
                Ok(result) => result,
                Err(_) => Err(crate::procs::ProcsError::Host(
                    "stop task failed".to_string(),
                )),
            };
            match outcome {
                Ok(()) => Ok((http_result(200, json!({})), Vec::new())),
                Err(crate::procs::ProcsError::NotFound) => Err(RpcError::new(
                    "not_found",
                    "background process not found",
                    404,
                )),
                Err(crate::procs::ProcsError::Forbidden) => Err(RpcError::new(
                    "forbidden",
                    "process was not started by this host",
                    403,
                )),
                Err(crate::procs::ProcsError::Host(message)) => Err(RpcError::host_error(&message)),
            }
        }
        ("GET", ["v1", "browser", "tabs"]) => Ok((http_result(200, json!([])), Vec::new())),
        // Browser (`browser-navigation`, `browser-user-control`,
        // `browser-teach-v1`, `browser-page-state-v1`,
        // `browser-permissions-v1`, `browser-http-sign-in-v1`,
        // `browser-element-notes-v1`, `browser-sign-in-v1`,
        // `browser-sign-in-storage-v1`, `browser-view`,
        // `client-browser-v1`): the reads
        // answer the empty shapes and every action refuses — this host has
        // no browser engine, mirroring the Bun headless host. None is
        // announced. See src/browser.rs.
        ("GET", ["v1", "browser", "display"]) => Ok((
            http_result(200, browser::display(ctx, body).await?),
            Vec::new(),
        )),
        ("GET", ["v1", "browser", "control"]) => Ok((
            http_result(200, browser::control(ctx, body).await?),
            Vec::new(),
        )),
    } {
        ("POST", ["v1", "browser", "open"])
        | ("POST", ["v1", "browser", "activate"])
        | ("POST", ["v1", "browser", "navigate"])
        | ("POST", ["v1", "browser", "load"])
        | ("POST", ["v1", "browser", "reload"])
        | ("POST", ["v1", "browser", "close"])
        | ("POST", ["v1", "browser", "preview"])
        | ("POST", ["v1", "browser", "visible"])
        | ("POST", ["v1", "browser", "user-control"])
        | ("POST", ["v1", "browser", "user-control", "take"])
        | ("POST", ["v1", "browser", "user-control", "release"])
        | ("POST", ["v1", "browser", "teach", "start"])
        | ("POST", ["v1", "browser", "teach", "stop"])
        | ("POST", ["v1", "browser", "page-state"])
        | ("POST", ["v1", "browser", "stop"])
        | ("POST", ["v1", "browser", "permissions"])
        | ("POST", ["v1", "browser", "permissions", "answer"])
        | ("POST", ["v1", "browser", "http-sign-in"])
        | ("POST", ["v1", "browser", "http-sign-in", "answer"])
        | ("POST", ["v1", "browser", "element-notes"])
        | ("POST", ["v1", "browser", "element-notes", "take"])
        | ("POST", ["v1", "browser", "element-notes", "change"])
        | ("POST", ["v1", "browser", "sign-in"])
        | ("POST", ["v1", "browser", "sign-in", "storage"])
        | ("POST", ["v1", "browser", "view", "sessions"])
        | ("DELETE", ["v1", "browser", "view", "sessions", _])
        | ("POST", ["v1", "client-browser", "presence"])
        | ("POST", ["v1", "client-browser", "result"]) => Err(browser::unavailable()),
    } {
        // `computer-activity-v1`: no push service to notify, so no phone
        // is ever woken. See src/browser.rs.
        ("POST", ["v1", "client", "activity"]) => Ok((
            http_result(200, browser::activity(ctx, body).await?),
            Vec::new(),
        )),
        ("GET", ["v1", "channels"]) => {
            Ok((http_result(200, load_channels(ctx).await?), Vec::new()))
        }
        // Full channel page (see src/channels.rs): read, command, delete,
        // memories, routines — the other 14 routes of the channel page,
        // next to the list route above. Announced as `channel-chats-v1`
        // (list/read/command), `channel-delete-v1` and
        // `channel-task-cancel-v1` (the fork's `ipc-chat-channels.ts`
        // names; the settings routes ride with the page, ungated).
        ("POST", ["v1", "channels", "read"]) => Ok((
            http_result(200, channels::read_channel(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "commands"]) => Ok((
            http_result(200, channels::command(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "delete"]) => Ok((
            http_result(204, channels::delete_channel(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories"]) => Ok((
            http_result(200, channels::list_memories(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "create"]) => Ok((
            http_result(201, channels::create_memory(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "update"]) => Ok((
            http_result(200, channels::update_memory(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "delete"]) => Ok((
            http_result(204, channels::delete_memory(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "clear"]) => Ok((
            http_result(204, channels::clear_memories(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines"]) => Ok((
            http_result(200, channels::list_routines(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "create"]) => Ok((
            http_result(201, channels::create_routine(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "update"]) => Ok((
            http_result(200, channels::update_routine(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "delete"]) => Ok((
            http_result(204, channels::delete_routine(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "test"]) => Ok((
            http_result(201, channels::test_routine(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "runs"]) => Ok((
            http_result(200, channels::list_routine_runs(ctx, body).await?),
            Vec::new(),
        )),
    } {
        ("GET", ["v1", "remote-screen", "capabilities"]) => {
            Ok((http_result(200, remote_capabilities()), Vec::new()))
        }
        // Remote screen (`remote-desktop-setup-v1`): `setup` answers the
        // real unavailable status of this machine; the session actions
        // refuse — no screen runtime on this host. Nothing announced.
        // See src/remote_screen.rs.
        ("POST", ["v1", "remote-screen", "setup"]) => Ok((
            http_result(200, remote_screen::setup(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "remote-screen", "test"])
        | ("POST", ["v1", "remote-screen", "sessions"])
        | ("PUT", ["v1", "remote-screen", "display"])
        | ("DELETE", ["v1", "remote-screen", "sessions", _]) => Err(remote_screen::unavailable()),
        ("GET" | "POST", ["v1", "admin", "host", "update", "status"]) => Ok((
            http_result(200, host_update::status_snapshot(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "update", "check"]) => Ok((
            http_result(200, host_update::check_now(ctx).await),
            Vec::new(),
        )),
        // `host-update-v1` start/cancel: this host never downloads or
        // installs a release (remote updates are disabled), so there is
        // never anything to start or cancel. See src/host_update.rs.
        ("POST", ["v1", "admin", "host", "update", "start"]) => {
            Err(host_update::remote_updates_disabled())
        }
        ("POST", ["v1", "admin", "host", "update", "cancel"]) => {
            Err(host_update::remote_updates_disabled())
        }
        ("POST", ["v1", "admin", "host", "update", "settings"]) => Ok((
            http_result(200, host_update::update_settings(ctx, body).await?),
            Vec::new(),
        )),
        // `host-member-update-v1`: the same poller and snapshot as the
        // admin routes, without the `/admin/` prefix (member start takes
        // an empty request per the codec, and is disabled like admin
        // start). See src/host_update.rs.
        ("GET" | "POST", ["v1", "host", "update", "status"]) => Ok((
            http_result(200, host_update::status_snapshot(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "host", "update", "check"]) => Ok((
            http_result(200, host_update::check_now(ctx).await),
            Vec::new(),
        )),
        ("POST", ["v1", "host", "update", "start"]) => Err(host_update::remote_updates_disabled()),
        // `host-release-v1`: the same poller as the update snapshot, with
        // `method: "host-manager"`. See src/host_update.rs.
        ("GET" | "POST", ["v1", "host", "release", "status"]) => Ok((
            http_result(200, host_update::release_snapshot()),
            Vec::new(),
        )),
        ("POST", ["v1", "host", "release", "check"]) => Ok((
            http_result(200, host_update::release_check_now().await),
            Vec::new(),
        )),
    } {
        ("GET", ["v1", "agents", "models"]) => {
            Ok((http_result(200, agent_models(ctx).await), Vec::new()))
        }
        ("GET" | "POST", ["v1", "agent-speed", "models"]) => {
            Ok((http_result(200, agent_speed_models(ctx).await), Vec::new()))
        }
        // `agent-fast-mode-v1` models. The Rust host reads models from the
        // ACP cache, which does not carry `fastServiceTier`; the Bun host
        // lists only models with a fast tier, and inventing `"standard"`
        // here would be a lie. An empty list is valid per the codec
        // (`{models: list(fastModel, 1000)}`).
        ("GET" | "POST", ["v1", "agent-fast-mode", "models"]) => {
            Ok((http_result(200, json!({"models": []})), Vec::new()))
        }
        ("POST", ["v1", "agent-model-inputs", "list"]) => Ok((
            http_result(200, models::route_model_inputs_list(ctx).await),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "model-visibility"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(
                    200,
                    models::route_visibility_settings(ctx, &catalog, body)?,
                ),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "host", "model-visibility", "update"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(200, models::route_visibility_update(ctx, &catalog, body)?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "model-visibility", "listing"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(200, models::visibility_listing_from(ctx, &catalog)),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "model-visibility", "kept"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(200, models::visibility_kept_from(ctx, &catalog)),
                Vec::new(),
            ))
        }
        ("GET" | "POST", ["v1", "model-steering", "list"]) => {
            Ok((http_result(200, model_steering(ctx).await), Vec::new()))
        }
        // Message pins (message-pins-v1): list + set for the agent's thread.
        ("POST", ["v1", "message-pins", "list"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            Ok((
                http_result(200, pinned_snapshot(ctx, agent_id).await),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "message-pins", "set"]) => {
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
            let pinned = body
                .get("pinned")
                .and_then(Value::as_bool)
                .ok_or_else(|| invalid_request("pinned is required"))?;
            set_message_pin(ctx, agent_id, message_id, pinned).await?;
            notify_agent(ctx, "message-pins-changed", agent_id).await;
            Ok((
                http_result(200, pinned_snapshot(ctx, agent_id).await),
                Vec::new(),
            ))
        }
        // Agent routines: CRUD, manual test and run history. The scheduler in
        // `scheduler_loop` fires the due ones even with no app connected.
        ("GET", ["v1", "agents", agent_id, "routines"]) => Ok((
            http_result(200, Value::Array(load_routines(ctx, agent_id).await)),
            Vec::new(),
        )),
        ("POST", ["v1", "agents", agent_id, "routines"]) => {
            let routine = save_routine(ctx, agent_id, None, body).await?;
            notify_agent(ctx, "routines-changed", agent_id).await;
            Ok((http_result(200, routine), Vec::new()))
        }
        ("PATCH", ["v1", "agents", agent_id, "routines", routine_id]) => {
            let routine = save_routine(ctx, agent_id, Some(routine_id), body).await?;
            notify_agent(ctx, "routines-changed", agent_id).await;
            Ok((http_result(200, routine), Vec::new()))
        }
        ("DELETE", ["v1", "agents", agent_id, "routines", routine_id]) => {
            delete_routine(ctx, agent_id, routine_id).await?;
            notify_agent(ctx, "routines-changed", agent_id).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        ("POST", ["v1", "agents", agent_id, "routines", routine_id, "test"]) => {
            let run = run_routine_now(ctx, agent_id, routine_id, Some("test")).await?;
            Ok((http_result(200, run), Vec::new()))
        }
    } {
        ("GET", ["v1", "agents", agent_id, "routines", routine_id, "runs"]) => {
            let limit = query_get(query, "limit")
                .and_then(|value| value.parse::<usize>().ok())
                .unwrap_or(50);
            let runs = list_routine_runs(ctx, agent_id, routine_id, limit).await;
            Ok((http_result(200, Value::Array(runs)), Vec::new()))
        }
        // Agent threads (agent-threads-v1 / agent-thread-reads-v1 /
        // agent-thread-pages-v1): rename/delete, read state, older pages.
        ("POST", ["v1", "agent-threads", "list-archived"]) => Ok((
            http_result(
                200,
                thread_archive::list_archived_threads(ctx, body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "branches"]) => Ok((
            http_result(200, thread_archive::list_thread_branches(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "branch"]) => Ok((
            http_result(200, thread_archive::branch_thread(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "rename"]) => Ok((
            http_result(200, threads::rename_thread(ctx, body).await?),
            Vec::new(),
        )),
        // No handoff forget here: a parked packet is bound to its
        // origin thread, so deleting any other thread leaves it
        // deliverable and deleting the origin thread leaves it inert
        // (never prefixed to a turn on another thread) until the next
        // compact, clear or agent delete supersedes it.
        ("POST", ["v1", "agent-threads", "delete"]) => Ok((
            http_result(200, threads::delete_thread(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "reads"]) => Ok((
            http_result(200, threads::list_thread_reads(ctx, body).await?),
            Vec::new(),
        )),
        // agent-thread-unread-v1: every agent's badges in one request, so
        // the app stops asking once per agent (state comes from the same
        // projection `agent-threads/reads` already serves).
        ("POST", ["v1", "agent-threads", "unread"]) => Ok((
            http_result(200, threads::list_agents_unread(ctx).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "read"]) => Ok((
            http_result(200, threads::mark_thread_read(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "read-older"]) => Ok((
            http_result(200, threads::read_older(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-thread-requests", "list"]) => Ok((
            http_result(200, thread_requests::list(ctx, body).await?),
            Vec::new(),
        )),
        // Agent waits (agent-waits-v1, served but not announced): open
        // waits of an agent. No producer lands waits yet — opening one
        // is the agent's `openbot.await_event` tool, which this host
        // does not expose — so the listing is honestly empty; cancel
        // stamps woken_at (unknown/already woken waits 404).
        ("POST", ["v1", "agent-waits", "list"]) => {
            Ok((http_result(200, waits::list(ctx, body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-waits", "cancel"]) => Ok((
            http_result(200, waits::cancel(ctx, body).await?),
            Vec::new(),
        )),
        // agent-thread-replies-v1 / agent-thread-files-v1: send into a
        // thread with attachment drafts and an optional reply target.
        // They validate and delegate to the one task turn (`tasks::start`
        // / `tasks::send`), so the receipt matches agent-tasks-v1.
        ("POST", ["v1", "agent-threads", "send-reply"]) => {
            let (receipt, frames) = thread_send::send_reply(ctx, body).await?;
            Ok((http_result(202, receipt), frames))
        }
        ("POST", ["v1", "agent-threads", "start-with-files"]) => {
            let (task, frames) = thread_send::start_with_files(ctx, body).await?;
            Ok((http_result(200, task), frames))
        }
        ("POST", ["v1", "agent-threads", "send-with-files"]) => {
            let (receipt, frames) = thread_send::send_with_files(ctx, body).await?;
            Ok((http_result(202, receipt), frames))
        }
        // agent-plan-card-v1: the agent's plan-card preference (effective
        // value: own setting, else the host default). Unknown agent 404s,
        // a missing non-boolean 400s; both routes answer the same snapshot.
        ("POST", ["v1", "admin", "agents", "plan-card"]) => Ok((
            http_result(200, plan_card::read(ctx, body).await?),
            Vec::new(),
        )),
    } {
        ("POST", ["v1", "admin", "agents", "plan-card", "update"]) => Ok((
            http_result(200, plan_card::update(ctx, body).await?),
            Vec::new(),
        )),
        // Routine recovery (routine-recovery-v1): the missed-run-aware
        // routine list/save and the run history, over the same projections
        // the scheduler uses (src/routine_recovery.rs).
        ("POST", ["v1", "admin", "routine-recovery", "routines", "list"]) => Ok((
            http_result(200, routine_recovery::list_routines(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "routine-recovery", "routines", "save"]) => Ok((
            http_result(200, routine_recovery::save_routine(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "routine-recovery", "runs"]) => Ok((
            http_result(200, routine_recovery::list_runs(ctx, body).await?),
            Vec::new(),
        )),
        // Routine run surfaces (routine-flow-stop-v1,
        // routine-run-command-v1, routine-pause-reasons-v1,
        // routine-run-place-v1): stop a run in flight, the automation run
        // command, the deferred-run pause reasons and the per-routine run
        // place. The list routes answer POST with a JSON body (Bun's shape)
        // and GET with `?agentId=` so a plain shell reader gets the same
        // snapshot.
        ("POST", ["v1", "routine-flows", "runs", "stop"]) => Ok((
            http_result(200, routine_actions::stop(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "routines", "run-command"]) => Ok((
            http_result(200, routine_actions::run_command(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-pause-reasons"]) | ("GET", ["v1", "routine-pause-reasons"]) => {
            let agent_id = routine_actions::request_agent_id(body, query)?;
            Ok((
                http_result(200, routine_actions::pause_reasons(ctx, &agent_id).await?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "routine-run-places"]) | ("GET", ["v1", "routine-run-places"]) => {
            let agent_id = routine_actions::request_agent_id(body, query)?;
            Ok((
                http_result(200, routine_actions::list_run_places(ctx, &agent_id).await?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "routine-run-places", "set"]) => Ok((
            http_result(200, routine_actions::set_run_place(ctx, body).await?),
            Vec::new(),
        )),
        // One-shot routines (routines-once-v1): own lazy table
        // `projection_routine_once`. Create/update validate the instant and
        // the codec caps, the list stops at ROUTINES_ONCE_LIST_LIMIT.
        ("POST", ["v1", "routines-once", "list"]) => Ok((
            http_result(200, routines_once::list(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routines-once", "create"]) => Ok((
            http_result(200, routines_once::create(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routines-once", "update"]) => Ok((
            http_result(200, routines_once::update(ctx, body).await?),
            Vec::new(),
        )),
        // Routine flows (routine-flows-v1): the canvas snapshot, its node
        // positions and the handoff links between agents. Positions and
        // links persist in the lazily created `projection_routine_flow_*`
        // tables; the canvas also projects the routine runners.
        ("POST", ["v1", "routine-flows", "canvas"]) => Ok((
            http_result(200, routine_flows::canvas(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "positions", "save"]) => Ok((
            http_result(200, routine_flows::save_position(ctx, body).await?),
            Vec::new(),
        )),
    } {
        ("POST", ["v1", "routine-flows", "positions", "remove"]) => Ok((
            http_result(200, routine_flows::remove_position(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "links", "connect"]) => Ok((
            http_result(200, routine_flows::connect(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "links", "disconnect"]) => Ok((
            http_result(200, routine_flows::disconnect(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "links", "update"]) => Ok((
            http_result(200, routine_flows::update_link(ctx, body).await?),
            Vec::new(),
        )),
        // Agent active queues (agent-active-queues-v1): the real in-memory
        // queue per agent, only for agents that hold deliveries.
        ("POST", ["v1", "agent-active-queues", "list"]) => Ok((
            http_result(200, active_queues::list(ctx, body).await?),
            Vec::new(),
        )),
        // Routine results (routine-results-v1): the destinations this host can
        // post a routine answer into (none: no messaging connector ships here)
        // and the per-routine destination preference under
        // <userData>/settings/; all three are admin POSTs in the codec and in
        // `packages/team-client`, and an update for a connection this host does
        // not have is a 400 (`invalid_request`). The two reads also answer to
        // GET for plain clients (routine refs from the query string).
        ("GET", ["v1", "admin", "routine-results", "options"])
        | ("POST", ["v1", "admin", "routine-results", "options"]) => {
            Ok((http_result(200, routine_results::options()), Vec::new()))
        }
        ("POST", ["v1", "admin", "routine-results", "destination"]) => Ok((
            http_result(200, routine_results::destination(ctx, body)?),
            Vec::new(),
        )),
        ("GET", ["v1", "admin", "routine-results", "destination"]) => {
            let query_body = json!({
                "agentId": query_get(query, "agentId"),
                "routineId": query_get(query, "routineId"),
            });
            Ok((
                http_result(200, routine_results::destination(ctx, &query_body)?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "routine-results", "destination", "update"]) => Ok((
            http_result(200, routine_results::update_destination(ctx, body).await?),
            Vec::new(),
        )),
        // pending-approval-v1 / pending-prompts-v1: one registry of held
        // `session/request_permission` calls, read as approvals or
        // question cards. See src/pending_registry.rs and
        // src/pending_prompts.rs.
        ("POST", ["v1", "agent-approvals", "read"]) => Ok((
            http_result(200, pending_registry::read_approval(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "approvals", "respond"]) => Ok((
            http_result(204, pending_registry::respond_approval(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "prompts", "respond"]) => Ok((
            http_result(204, pending_registry::respond_prompt(ctx, body).await?),
            Vec::new(),
        )),
        // `phone-feedback-v1`: the phone's accept of a held approval
        // with its diagnostics attached. Served but deliberately not
        // announced: the phone diagnostics have no consumer on this host
        // (no feedback sender). See src/pending_registry.rs.
        ("POST", ["v1", "agent-approvals", "send-phone-feedback"]) => Ok((
            http_result(
                204,
                pending_registry::send_phone_feedback(ctx, body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-prompts", "list"]) => Ok((
            http_result(200, pending_prompts::list(ctx, body).await?),
            Vec::new(),
        )),
        // Chat colors (chat-colors-v1): per-chat (agent) colors the app
        // edits, stored under <userData>/settings/; both routes are POST
        // adminRoutes in the codec (GET accepted for the read), and a
        // write for an agent this host does not list is a 404.
        ("GET" | "POST", ["v1", "chat-colors"]) => {
            Ok((http_result(200, chat_colors::read(ctx).await?), Vec::new()))
        }
    } {
        ("POST", ["v1", "chat-colors", "set"]) => Ok((
            http_result(200, chat_colors::set(ctx, body).await?),
            Vec::new(),
        )),
        // agent-access-v1: the per-agent access levels and the roles that
        // grant them. The snapshot reports the paired owner's `mine` for
        // every listed agent; `set` is revision-guarded (409 conflict when
        // stale), an agent missing from the projection is a 404 and a
        // malformed body a 400 (src/agent_access.rs).
        ("POST", ["v1", "agent-access"]) => Ok((
            http_result(200, agent_access::read(ctx, body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-access", "set"]) => Ok((
            http_result(200, agent_access::set(ctx, body).await?),
            Vec::new(),
        )),
        // Conversation file search (conversation-file-search-v1): files of
        // the agent chat messages whose name contains the query, newest
        // first, from the real attachment projection.
        ("POST", ["v1", "conversation-files", "search"]) => Ok((
            http_result(200, file_search::search(ctx, body).await?),
            Vec::new(),
        )),
        // User files (storage-user-files-v1): free/total disk plus the real
        // bytes held by the attachment drafts; the scan never leaves
        // `<userData>/attachment-drafts` (see `user_files.rs`).
        ("GET" | "POST", ["v1", "storage", "user-files"]) => Ok((
            http_result(200, user_files::user_files(ctx).await),
            Vec::new(),
        )),
        // conversation-unread-from-v1: the read state a chat would have with
        // its cursor at `fromMessageId` — unread count strictly after it,
        // first unread id and the through cursor, over the same projections
        // and predicate `agent-thread-reads-v1` uses. No request cursor
        // falls back to the stored read state; a vanished cursor answers the
        // honest zero state (src/unread_from.rs).
        ("POST", ["v1", "conversations", "unread-from"]) => Ok((
            http_result(200, unread_from::unread_from(ctx, body).await?),
            Vec::new(),
        )),
        // chat-history-v1: the agent delete is real and runs over the thread
        // projections (src/chat_history.rs, reusing `threads::delete_thread`);
        // the channel routes 404 because this host keeps no per-agent
        // channel context threads to clear/compact (see chat_history.rs),
        // and a 200 would claim work that never happened.
        ("POST", ["v1", "agent-history", "delete"]) => {
            let result = chat_history::delete_agent_history(ctx, body).await?;
            // An agent-wide history delete (no `taskId`) discards the
            // conversation a parked packet excerpts, so the packet goes
            // with it. A task-scoped delete leaves it alone: the packet
            // is bound to its origin thread and stays inert if that
            // thread is the one deleted.
            if body.get("taskId").is_none() {
                if let Some(agent_id) = body.get("agentId").and_then(Value::as_str) {
                    forget_pending_handoff(ctx, agent_id);
                }
            }
            Ok((http_result(200, result), Vec::new()))
        }
        ("POST", ["v1", "channels", "context", "clear"])
        | ("POST", ["v1", "channels", "context", "compact"])
        | ("POST", ["v1", "channels", "history", "delete"]) => {
            Err(chat_history::channel_history_unsupported(body))
        }
        // Cache/compaction settings the app edits (prompt-cache-ttl-v1 +
        // prompt-cache-ttl-pi-v1 alias, context-compaction-sizes-v1,
        // claude-compact-window-v1, cache-expiry-compaction-v1): shared file
        // under <userData>/settings/; reads are POST like the Bun admin
        // routes, updates validate against the codecs (400 invalid_request).
        ("POST", ["v1", "admin", "host", "prompt-cache-ttl"]) => Ok((
            http_result(200, cache_settings::prompt_cache_ttl(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "prompt-cache-ttl", "update"]) => Ok((
            http_result(200, cache_settings::update_prompt_cache_ttl(ctx, body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "context-compaction-sizes"]) => Ok((
            http_result(200, cache_settings::context_compaction_sizes(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "context-compaction-sizes", "update"]) => Ok((
            http_result(
                200,
                cache_settings::update_context_compaction_size(ctx, body)?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "claude-compact-window"]) => Ok((
            http_result(200, cache_settings::claude_compact_window(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "claude-compact-window", "update"]) => Ok((
            http_result(
                200,
                cache_settings::update_claude_compact_window(ctx, body)?,
            ),
            Vec::new(),
        )),
    } {
        ("POST", ["v1", "admin", "host", "cache-expiry-compaction"]) => Ok((
            http_result(200, cache_settings::cache_expiry_compaction(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "cache-expiry-compaction", "update"]) => Ok((
            http_result(
                200,
                cache_settings::update_cache_expiry_compaction(ctx, body)?,
            ),
            Vec::new(),
        )),
        // Provider settings (provider-default-v1, provider-use-v1,
        // provider-environment-v1, provider-detection-v1,
        // provider-model-source-v1): host state in `settings.rs`
        // sections; the detection scans probe the configured
        // addresses/folders. See src/provider_settings.rs.
    }
    };
    result.map(Some)
}
