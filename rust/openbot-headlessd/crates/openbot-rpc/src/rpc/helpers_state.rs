//! Duplicate/session-settings/UI-state/snapshot helpers for the RPC dispatch (moved verbatim from `rpc.rs`; CR-004 module split).

use super::*;

pub(super) async fn duplicate_agent(
    ctx: &Ctx,
    agent_id: &str,
    body: &Value,
) -> Result<Value, RpcError> {
    // Exactly `{operationId}` with a UUID v4, like the frozen decoder.
    let operation_id = body
        .as_object()
        .filter(|obj| obj.len() == 1)
        .and_then(|obj| obj.get("operationId"))
        .and_then(Value::as_str)
        .filter(|id| is_uuid_v4(id))
        .ok_or_else(|| invalid_request("operationId must be a UUID v4"))?;
    let agents = load_agents(ctx).await?;
    // Idempotent replay: a retry with the same `operationId` returns
    // the committed copy instead of duplicating again (the Bun's
    // `committedAgentDuplication`, checked before any work).
    if let Some(committed) = committed_duplication(ctx, operation_id, agent_id, &agents)? {
        return Ok(committed);
    }
    let Some(source) = agents.iter().find(|row| row.id == agent_id) else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    // Duplication creates an agent, so the stored host-agent-limit
    // gates it exactly like `create_agent`.  Checked after the
    // idempotent replay (a retry creates nothing and must still
    // answer the committed copy) and after the source lookup (an
    // unknown source stays a 404), before any workspace copy work.
    check_host_agent_limit(ctx).await?;
    let source_bot = &source.bot;
    let name = duplicate_agent_name(
        source_bot
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("Agent"),
        &agents
            .iter()
            .filter_map(|row| {
                row.bot
                    .get("name")
                    .and_then(Value::as_str)
                    .map(str::to_string)
            })
            .collect::<Vec<String>>(),
    )?;
    let id = format!("agent-{}", new_uuid());
    let thread_id = format!("openbot-thread-{id}");
    let model = source_bot
        .get("model")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let provider = source_bot
        .get("provider")
        .and_then(Value::as_str)
        .unwrap_or("opencode")
        .to_string();
    let now = now_rfc3339_millis();
    let workspace = ctx.workdir.join("Agents").join(&id);
    // A workspace the host cannot create is a failed duplicate, not
    // a 201 with a copy pointing at a directory that does not exist.
    // With a source workspace, the copy validates `workspacePath`
    // against the protected host directories and propagates every
    // copy error the same way: no 201 on a partial copy.
    match source_bot
        .get("workspacePath")
        .and_then(Value::as_str)
        .filter(|path| !path.is_empty())
    {
        Some(source_workspace) => {
            let user_data_dir = if ctx.user_data.is_file() {
                ctx.user_data
                    .parent()
                    .map(Path::to_path_buf)
                    .unwrap_or_else(|| ctx.user_data.clone())
            } else {
                ctx.user_data.clone()
            };
            let mut protected = vec![user_data_dir];
            if let Some(home) = std::env::var_os("HOME").filter(|home| !home.is_empty()) {
                protected.push(PathBuf::from(home));
            }
            let skipped =
                copy_duplicate_workspace(Path::new(source_workspace), &workspace, &protected)?;
            for path in &skipped {
                eprintln!(
                    "rpc: duplicate agent workspace skipped symlink or non-regular entry: {}",
                    path.display()
                );
            }
        }
        None => {
            std::fs::create_dir_all(&workspace).map_err(|_| {
                eprintln!("rpc: duplicate agent workspace failed");
                RpcError::host_error("cannot duplicate the agent")
            })?;
        }
    }
    let avatar_url = duplicate_avatar_url(source_bot, agent_id, &id, &ctx.user_data);
    let mut agent = json!({
        "id": id,
        "name": name,
        "title": source_bot.get("title").and_then(Value::as_str).unwrap_or(""),
        "description": source_bot.get("description").and_then(Value::as_str).unwrap_or(""),
        "notifications": source_bot.get("notifications").and_then(Value::as_bool).unwrap_or(true),
        "provider": provider,
        "model": model,
        "reasoningEffort": source_bot.get("reasoningEffort").and_then(Value::as_str).unwrap_or("medium"),
        "threadId": thread_id,
        "workspacePath": workspace.to_string_lossy(),
        "preview": "",
        "updatedAt": now,
        "avatarSeed": source_bot.get("avatarSeed").cloned().unwrap_or(Value::Null),
        "avatarHue": source_bot.get("avatarHue").cloned().unwrap_or(Value::Null),
        "avatarColor": source_bot.get("avatarColor").cloned().unwrap_or(Value::Null),
        "avatarUrl": avatar_url,
        "access": source_bot.get("access").and_then(Value::as_str).unwrap_or("full"),
        "computerUse": source_bot.get("computerUse").and_then(Value::as_bool).unwrap_or(true),
        "backupModels": source_bot.get("backupModels").cloned().unwrap_or(json!({"automatic": true, "order": [{"provider": provider, "model": model}]})),
    });
    // Fields the Bun copies that live on this host's agent record
    // (`agent-store.ts:405-460`): a browser profile implies an own
    // browser session. The rest of that list has no home on the
    // record — see the route docs above — and is not copied.
    if let Some(profile_id) = source_bot
        .get("browserProfileId")
        .and_then(Value::as_str)
        .filter(|profile| !profile.is_empty())
    {
        agent["browserProfileId"] = json!(profile_id);
        agent["ownBrowserSession"] = json!(true);
    }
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
        eprintln!("rpc: duplicate agent failed");
        return Err(RpcError::host_error("cannot duplicate the agent"));
    }
    let previous_ui_state = load_ui_state(ctx);
    let layout = match place_duplicate_in_layout(ctx, agent_id, &id) {
        Ok(layout) => layout,
        Err(err) => {
            rollback_duplicate(ctx, &id, &thread_id, &previous_ui_state).await;
            return Err(err);
        }
    };
    // Commit the receipt last: only a fully duplicated agent (rows +
    // persisted layout) may be replayed. A failed commit rolls the
    // copy back, so the retry duplicates instead of replaying a
    // half-made copy.
    let result = json!({"agent": agent, "layout": layout});
    let operation = operation_id.to_string();
    let commit = settings::mutate(ctx, DUPLICATIONS_SECTION, |doc| {
        let Some(map) = doc.as_object_mut() else {
            return Err(RpcError::host_error("cannot duplicate the agent"));
        };
        map.insert(
            operation.clone(),
            json!({"sourceAgentId": agent_id, "agent": result["agent"], "layout": result["layout"]}),
        );
        Ok(())
    })
    .await;
    if let Err(err) = commit {
        rollback_duplicate(ctx, &id, &thread_id, &previous_ui_state).await;
        return Err(err);
    }
    Ok(result)
}

/// `PATCH /v1/agents/<id>` — profile and runtime edits (name, description,
/// notifications, model/provider/effort).

/// `model` field of one agent (`provider/model`), read from the projection.

/// Order key shared by the conversation/page queries (the Bun
/// `ORDER_KEY_COLUMNS`): group_start, group_first, group_id, turn_rank,
/// created_at, ordinal, message_id. Nullable group columns fall back to
/// the row's own created_at/ordinal so legacy rows still order sanely.
/// Same key with DESC per column (a trailing DESC alone would only
/// apply to `message_id`).
/// Visibility filter shared by `conversation` and `conversation-page`
/// (the pre-existing MVP projection): user/assistant/agent rows with
/// non-empty text, thought-step rows excluded.
/// Visibility filter shared by the thread read-state queries (the
/// `threads.rs` batch and `unread_from.rs`): agent-written messages with
/// non-empty text, thought rows and commentary excluded — the same
/// "unread" the Bun host counts for the sidebar badge.

/// Persists the model/provider/effort picked in the app on the agent row.

/// Marks the conversation read up to `through` (latest message when absent)
/// or clears the read state. Single-user host: any member id in the row works
/// for our own `conversation-reads` projection. The answer is always the
/// resulting state recomputed from the stored cursor
/// (`threads::conversation_read_state`): after marking unread the cursor is
/// gone, so every visible agent message of the thread counts as unread —
/// the old code answered `unreadCount: 0` here, which contradicted the badge
/// the app shows from the same state.

/// Thread revision/active turn from `projection_threads` — the same
/// source the Bun API uses (`readConversationRevision` =
/// `last_event_sequence`, conversation-queries.ts:294-302). Missing
/// thread row or DB failure degrades to revision 0 / no active turn.

/// Project one `projection_thread_messages` row to the wire message keys
/// (`id`, `text`, `createdAt`, `author`, `status`, optional `turnId`) —
/// the exact projection the pre-existing `conversation` route used, now
/// shared with `conversation-page`. Returns the message plus its
/// `replyToMessageId` (for `references` resolution), if any.

/// `GET /v1/agents/<id>/conversation` (SS4.2): the newest messages of the
/// agent thread. `revision`/`activeTurnId` now come from
/// `projection_threads` (Bun semantics) instead of the returned count, so
/// delta revisions compare coherently against the loaded snapshot.
pub(super) async fn load_conversation(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    let Some(thread_id) = resolve_thread(ctx, agent_id).await? else {
        return Ok(json!({
            "botId": agent_id,
            "threadId": Value::Null,
            "activeTurnId": Value::Null,
            "revision": 0,
            "messages": [],
            "readState": empty_read_state(Value::Null),
        }));
    };
    load_conversation_for_thread(ctx, agent_id, &thread_id).await
}

/// Conversation snapshot of one specific thread of an agent (the body
/// of `load_conversation` once the thread is resolved).

/// SQL tuple literal of a row's effective order key, for row-value
/// comparisons `(keys) < (values)` in anchor queries.

/// `GET /v1/agents/<id>/conversation-page` (Bun
/// `route-agent-conversation.ts:56-79`): anchored page over the same
/// projection as `conversation`, plus `references` (reply targets outside
/// the page) and `pageInfo {hasOlder, olderCursor}`. The cursor issued
/// here is the oldest message id of the page; `before=<id>` returns the
/// `limit` visible messages strictly older than it. Wire keys are the
/// provider-aware conversation-page set (`botId`, `threadId`,
/// `activeTurnId`, `revision`, `messages`, `references`, `pageInfo`,
/// `readState`).

// ---------------------------------------------------------------------------
// UI-state routes (sidebar folders, hidden agents, colours, pins and
// notification levels). The Bun host keeps these in separate userData JSON
// stores (`openbot-sidebar-layout-v1.json`, `openbot-agent-notification-
// levels-v1.json`, `openbot-sidebar-pins-v1.json` — application-services.ts
// :606-628, wired at :1479/:1669/:1675) and colours/hidden flags on the
// agent record. Writing SQLite projection rows from here could corrupt the
// Bun-owned projections, so this host mirrors the same snapshots in one own
// file (`openbot-rust-ui-state.json` in the Ctx user_data dir, atomic
// tmp+rename write, mode 600) with lazy load/save. Wire shapes follow the
// optional-route codecs in `packages/contracts/src/team-protocol/`
// (sidebar-folders-v1.ts, agent-hidden-v1.ts, agent-colors-v1.ts,
// sidebar-pins-v1.ts, agent-notification-levels-v1.ts) and the Bun route
// modules under `src/main/team-api/route-*.ts` (POST reads, /set mutations).

/// Cap shared by the hidden/colours/pins/levels codecs (1000 entries).
pub(super) const UI_STATE_LIST_CAP: usize = 1000;

pub(super) fn epoch_secs() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|dur| dur.as_secs())
        .unwrap_or(0)
}

/// Lazy load: missing/corrupt file yields defaults (never an error, so a
/// damaged mirror cannot wedge the polling routes). Unknown keys are kept.

/// Atomic save: write a 0600 temp file in the same directory, fsync, rename.

// ---- agent session settings (agent-session-settings-v1) --------------------
//
// The Bun host reads the ACP `configOptions` of the live session, persists a
// per-agent override on `set`, applies it with `session/set_config_option`
// and drops the override on `reset` (backend/agent/session-settings.ts). This
// host keeps the same contract: options come from the cached ACP snapshot
// (`Acp::config_options`), overrides live in
// `<userData>/settings/session-settings.json` (atomic tmp+rename, 0600;
// corrupt/missing yields `{}`), and `set` applies through
// `Acp::set_config_option`. The codec (`agent-session-settings-v1.ts`) caps
// overrides at 64 entries and option lists at 64.

pub(super) fn session_settings_path(ctx: &Ctx) -> PathBuf {
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join("settings").join("session-settings.json")
}

/// All persisted overrides: `{agentId: {settingId: bool|string}}`. A missing
/// or corrupt file reads as empty (never an error, mirroring `load_ui_state`).
pub(super) fn load_session_setting_overrides(ctx: &Ctx) -> serde_json::Map<String, Value> {
    let text = match std::fs::read_to_string(session_settings_path(ctx)) {
        Ok(text) => text,
        Err(_) => return serde_json::Map::new(),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(Value::Object(map)) => map,
        _ => serde_json::Map::new(),
    }
}

/// Atomic save (tmp+rename in the same dir, 0600), like `save_ui_state`.
pub(super) fn save_session_setting_overrides(
    ctx: &Ctx,
    overrides: &serde_json::Map<String, Value>,
) -> Result<(), RpcError> {
    let path = session_settings_path(ctx);
    if let Some(parent) = path.parent() {
        let _ = std::fs::create_dir_all(parent);
    }
    let tmp = path.with_extension("json.tmp");
    let text = serde_json::to_string(&Value::Object(overrides.clone()))
        .map_err(|_| RpcError::host_error("session settings unavailable"))?;
    let _ = std::fs::remove_file(&tmp);
    let write_result = (|| -> std::io::Result<()> {
        let mut opts = std::fs::OpenOptions::new();
        opts.write(true).create(true).truncate(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let mut file = opts.open(&tmp)?;
        use std::io::Write;
        file.write_all(text.as_bytes())?;
        file.sync_all()?;
        Ok(())
    })();
    if write_result.is_err() {
        eprintln!("rpc: session settings save failed");
        return Err(RpcError::host_error("session settings unavailable"));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
    }
    std::fs::rename(&tmp, &path).map_err(|_| {
        eprintln!("rpc: session settings save failed");
        RpcError::host_error("session settings unavailable")
    })
}

/// The persisted overrides of one agent (empty object when none).
pub(super) fn agent_session_setting_overrides(ctx: &Ctx, agent_id: &str) -> Value {
    load_session_setting_overrides(ctx)
        .get(agent_id)
        .cloned()
        .filter(|value| value.is_object())
        .unwrap_or_else(|| json!({}))
}

/// The `agentId` of a session-settings request: required codec identifier,
/// and the agent must exist in the projection (404 otherwise, Bun parity).
pub(super) async fn session_settings_agent_id(ctx: &Ctx, body: &Value) -> Result<String, RpcError> {
    let agent_id = body
        .get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("agentId is required"))?
        .to_string();
    if !agent_exists(ctx, &agent_id).await? {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    }
    Ok(agent_id)
}

/// The `settingId` of a set/reset request (codec: non-empty, <= 256 chars).
pub(super) fn session_setting_id(body: &Value) -> Result<String, RpcError> {
    body.get("settingId")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty() && id.chars().count() <= 256)
        .map(str::to_string)
        .ok_or_else(|| invalid_request("settingId is invalid"))
}

/// The response body shared by read/set/reset:
/// `{agentId, providerIdentity, pending, overrides, options}`.
pub(super) async fn session_settings_body(ctx: &Ctx, agent_id: &str) -> Value {
    let overrides = agent_session_setting_overrides(ctx, agent_id);
    let mut options = openbot_core::acp::session_settings_snapshot(&ctx.acp.config_options());
    if options.is_empty() {
        // No live ACP session yet (agent not started): return the persisted
        // overrides as a boolean-free empty surface instead of erroring, so
        // the settings screen renders with whatever was saved locally.
        options = Vec::new();
    }
    let pending = overrides.as_object().map(|map| {
        map.iter().any(|(id, value)| {
            options
                .iter()
                .find(|option| option.get("id").and_then(Value::as_str) == Some(id.as_str()))
                .and_then(|option| option.get("currentValue"))
                .map(|current| current != value)
                .unwrap_or(true)
        })
    });
    json!({
        "agentId": agent_id,
        "providerIdentity": session_settings_provider_identity(ctx, agent_id).await,
        "pending": pending.unwrap_or(false),
        "overrides": overrides,
        "options": options,
    })
}

/// `acp:<customAgentId>` for acp-provider agents, else the provider — the
/// same identity the Bun `sessionSettingsIdentity` derives. This host runs a
/// single ACP agent, so anything not explicitly another provider is `acp:`.
pub(super) async fn session_settings_provider_identity(ctx: &Ctx, agent_id: &str) -> String {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT model FROM projection_agents WHERE agent_id = {agent} LIMIT 1;",
            agent = sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let model = rows
        .first()
        .and_then(|row| row.get("model"))
        .and_then(Value::as_str)
        .unwrap_or("");
    let provider = model.split('/').next().unwrap_or("");
    if provider.is_empty() || provider == "acp" {
        let custom = model.split('/').nth(1).unwrap_or("");
        format!("acp:{custom}")
    } else {
        provider.to_string()
    }
}

/// Validate + persist + apply one override. Unknown setting → 400 (Bun
/// `sessionSettingUnavailable`); wrong-typed/out-of-list value → 400 (Bun
/// `sessionSettingInvalid`). Applying goes through the ACP
/// `session/set_config_option`; a transport failure keeps the persisted
/// override (it re-applies on the next session, `pending` stays true).
pub(super) async fn set_session_setting(
    ctx: &Ctx,
    agent_id: &str,
    setting_id: &str,
    value: &Value,
) -> Result<(), RpcError> {
    let options = openbot_core::acp::session_settings_snapshot(&ctx.acp.config_options());
    let option = options
        .iter()
        .find(|candidate| candidate.get("id").and_then(Value::as_str) == Some(setting_id));
    let Some(option) = option else {
        return Err(invalid_request("session setting is unavailable"));
    };
    let valid = match option.get("type").and_then(Value::as_str) {
        Some("boolean") => value.is_boolean(),
        Some("select") => value
            .as_str()
            .map(|text| {
                option
                    .get("options")
                    .and_then(Value::as_array)
                    .map(|choices| {
                        choices
                            .iter()
                            .any(|c| c.get("value").and_then(Value::as_str) == Some(text))
                    })
                    .unwrap_or(false)
            })
            .unwrap_or(false),
        _ => false,
    };
    if !valid {
        return Err(invalid_request("session setting value is invalid"));
    }
    let mut all = load_session_setting_overrides(ctx);
    let mut mine = all
        .get(agent_id)
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    if mine.len() >= 64 && !mine.contains_key(setting_id) {
        return Err(invalid_request("session setting overrides are full"));
    }
    mine.insert(setting_id.to_string(), value.clone());
    all.insert(agent_id.to_string(), Value::Object(mine));
    save_session_setting_overrides(ctx, &all)?;
    // Apply to this agent/thread's session only (scoped config), never
    // to whatever session another agent is using.
    let scope = agent_scope(ctx, agent_id, None).await;
    if let Err(error) = ctx
        .acp
        .set_config_option_scoped(&scope, setting_id, value)
        .await
    {
        eprintln!("rpc: session setting {setting_id} not applied live: {error}");
    }
    Ok(())
}

/// Drop one override. Unknown setting ids are a no-op success (Bun deletes
/// unconditionally); the response re-reads the snapshot so `currentValue`
/// falls back to the session default on the next `read`.
pub(super) async fn reset_session_setting(
    ctx: &Ctx,
    agent_id: &str,
    setting_id: &str,
) -> Result<(), RpcError> {
    let mut all = load_session_setting_overrides(ctx);
    let mut mine = all
        .get(agent_id)
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    mine.remove(setting_id);
    if mine.is_empty() {
        all.remove(agent_id);
    } else {
        all.insert(agent_id.to_string(), Value::Object(mine));
    }
    save_session_setting_overrides(ctx, &all)
}

/// Codec identifier: non-empty, <= 128 chars, no whitespace/control chars.

/// Nullable identifier field: missing or null -> `Some(None)`.
pub(super) fn body_nullable_id(body: &Value, key: &str) -> Option<Option<String>> {
    match body.get(key) {
        None | Some(Value::Null) => Some(None),
        Some(Value::String(value)) if valid_state_id(value) => Some(Some(value.clone())),
        _ => None,
    }
}

/// `#rrggbb` lowercase hex (agent-colors-v1.ts COLOR_PATTERN).

pub(super) fn valid_level(value: &str) -> bool {
    NOTIFICATION_LEVELS.contains(&value)
}

pub(super) fn state_array_mut<'a>(state: &'a mut Value, key: &str) -> Option<&'a mut Vec<Value>> {
    let map = state.as_object_mut()?;
    let entry = map
        .entry(key.to_string())
        .or_insert_with(|| Value::Array(Vec::new()));
    if !entry.is_array() {
        *entry = Value::Array(Vec::new());
    }
    entry.as_array_mut()
}

pub(super) fn state_hidden_snapshot(state: &Value) -> Value {
    let agents = state
        .get("hiddenAgents")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .take(UI_STATE_LIST_CAP)
                .filter_map(|entry| {
                    let agent_id = entry
                        .get("agentId")
                        .and_then(Value::as_str)
                        .filter(|s| valid_state_id(s))?;
                    let hidden_at = entry
                        .get("hiddenAt")
                        .and_then(Value::as_str)
                        .filter(|s| !s.is_empty() && s.chars().count() <= 64)?;
                    Some(json!({
                        "agentId": agent_id,
                        "hiddenAt": truncate_chars(hidden_at, 64),
                    }))
                })
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    json!({"agents": agents})
}

pub(super) fn state_colors_snapshot(state: &Value) -> Value {
    let agents = state
        .get("agentColors")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .take(UI_STATE_LIST_CAP)
                .filter_map(|entry| {
                    let agent_id = entry
                        .get("agentId")
                        .and_then(Value::as_str)
                        .filter(|s| valid_state_id(s))?;
                    let color = entry
                        .get("color")
                        .and_then(Value::as_str)
                        .filter(|s| valid_color(s))?;
                    Some(json!({"agentId": agent_id, "color": color}))
                })
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    json!({"agents": agents})
}

pub(super) fn state_levels_snapshot(state: &Value) -> Value {
    let levels = state.get("notificationLevels");
    let server: Value = match levels.and_then(|l| l.get("server")) {
        Some(Value::String(s)) if valid_level(s) => json!(s),
        _ => Value::Null,
    };
    let agents = levels
        .and_then(|l| l.get("agents"))
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .take(UI_STATE_LIST_CAP)
                .filter_map(|entry| {
                    let agent_id = entry
                        .get("agentId")
                        .and_then(Value::as_str)
                        .filter(|s| valid_state_id(s))?;
                    let level = entry
                        .get("level")
                        .and_then(Value::as_str)
                        .filter(|s| valid_level(s))?;
                    Some(json!({"agentId": agent_id, "level": level}))
                })
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    json!({"server": server, "agents": agents})
}

pub(super) fn sanitize_pins(list: &[Value]) -> Vec<Value> {
    list.iter()
        .take(UI_STATE_LIST_CAP)
        .filter_map(|entry| {
            let kind = entry
                .get("kind")
                .and_then(Value::as_str)
                .filter(|k| *k == "agent" || *k == "channel")?;
            let id = entry
                .get("id")
                .and_then(Value::as_str)
                .filter(|s| valid_state_id(s))?;
            Some(json!({"kind": kind, "id": id}))
        })
        .collect()
}

/// Strict pin-list parse for requests: every entry must be valid.
pub(super) fn parse_pins_value(value: &Value) -> Option<Vec<Value>> {
    let list = value.as_array()?;
    if list.len() > UI_STATE_LIST_CAP {
        return None;
    }
    let mut out = Vec::with_capacity(list.len());
    for entry in list {
        let kind = entry.get("kind").and_then(Value::as_str)?;
        if kind != "agent" && kind != "channel" {
            return None;
        }
        let id = entry
            .get("id")
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))?;
        out.push(json!({"kind": kind, "id": id}));
    }
    Some(out)
}

pub(super) fn state_pins_snapshot(state: &Value) -> Value {
    let pins = state.get("sidebarPins");
    let items = pins
        .and_then(|p| p.get("items"))
        .and_then(Value::as_array)
        .map(|list| sanitize_pins(list))
        .unwrap_or_default();
    let folder_items = pins
        .and_then(|p| p.get("folderItems"))
        .and_then(Value::as_array)
        .map(|list| sanitize_pins(list))
        .unwrap_or_default();
    let updated_at: Value = match pins.and_then(|p| p.get("updatedAt")) {
        Some(Value::String(s)) if !s.is_empty() && s.chars().count() <= 64 => {
            json!(truncate_chars(s, 64))
        }
        _ => Value::Null,
    };
    json!({"items": items, "folderItems": folder_items, "updatedAt": updated_at})
}

/// Sanitized sidebar layout parts: (sections, order, assignments, agentOrder, revision).
// Tuple mirrors the sidebar wire shape; naming it would add indirection.
#[allow(clippy::type_complexity)]
pub(super) fn layout_parts(
    layout: Option<&Value>,
) -> (
    Vec<Value>,
    Vec<String>,
    serde_json::Map<String, Value>,
    Vec<String>,
    u64,
) {
    let fallback = Value::Null;
    let layout = layout.unwrap_or(&fallback);
    let mut sections = Vec::new();
    if let Some(list) = layout.get("sections").and_then(Value::as_array) {
        for section in list.iter().take(100) {
            let Some(id) = section
                .get("id")
                .and_then(Value::as_str)
                .filter(|s| valid_state_id(s))
            else {
                continue;
            };
            let Some(name) = section
                .get("name")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty() && s.chars().count() <= 40)
            else {
                continue;
            };
            if sections
                .iter()
                .any(|s: &Value| s.get("id").and_then(Value::as_str) == Some(id))
            {
                continue;
            }
            let mut cleaned = json!({"id": id, "name": truncate_chars(name, 40)});
            if let Some(parent) = section
                .get("parentId")
                .and_then(Value::as_str)
                .filter(|s| valid_state_id(s))
            {
                cleaned["parentId"] = json!(parent);
            }
            sections.push(cleaned);
        }
    }
    let read_ids = |key: &str| -> Vec<String> {
        layout
            .get(key)
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .take(10_000)
                    .filter_map(|v| v.as_str().filter(|s| valid_state_id(s)).map(str::to_string))
                    .collect()
            })
            .unwrap_or_default()
    };
    let mut assignments = serde_json::Map::new();
    if let Some(map) = layout.get("agentAssignments").and_then(Value::as_object) {
        for (agent_id, section_id) in map.iter().take(10_000) {
            if valid_state_id(agent_id) {
                if let Some(sec) = section_id.as_str().filter(|s| valid_state_id(s)) {
                    assignments.insert(agent_id.clone(), json!(sec));
                }
            }
        }
    }
    let revision = layout.get("revision").and_then(Value::as_u64).unwrap_or(0);
    // The app validator requires a complete section order: the built-in
    // people/unassigned plus every section id, exactly once.
    let raw_order = read_ids("order");
    let mut order: Vec<String> = Vec::new();
    let push_complete = |id: &String, out: &mut Vec<String>| {
        let known = id == "people"
            || id == "unassigned"
            || sections
                .iter()
                .any(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()));
        if known && !out.contains(id) {
            out.push(id.clone());
        }
    };
    for id in raw_order.iter() {
        push_complete(id, &mut order);
    }
    for id in ["people".to_string(), "unassigned".to_string()] {
        push_complete(&id, &mut order);
    }
    for section in &sections {
        if let Some(id) = section
            .get("id")
            .and_then(Value::as_str)
            .map(str::to_string)
        {
            push_complete(&id, &mut order);
        }
    }
    let mut agent_order: Vec<String> = Vec::new();
    for id in read_ids("agentOrder") {
        if !agent_order.contains(&id) {
            agent_order.push(id);
        }
    }
    (sections, order, assignments, agent_order, revision)
}

pub(super) fn build_layout_value(
    revision: u64,
    sections: &[Value],
    order: &[String],
    assignments: &serde_json::Map<String, Value>,
    agent_order: &[String],
) -> Value {
    json!({
        "revision": revision,
        "sections": sections,
        "order": order,
        "agentAssignments": Value::Object(assignments.clone()),
        "agentOrder": agent_order,
    })
}

pub(super) fn state_layout_snapshot(state: &Value) -> Value {
    let (sections, order, assignments, agent_order, revision) =
        layout_parts(state.get("sidebarLayout"));
    build_layout_value(revision, &sections, &order, &assignments, &agent_order)
}

pub(super) fn route_hidden_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(agent_id) = body_id(body, "agentId") else {
        return Err(invalid_request("agentId is required"));
    };
    let Some(hidden) = body.get("hidden").and_then(Value::as_bool) else {
        return Err(invalid_request("hidden is required"));
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(list) = state_array_mut(&mut state, "hiddenAgents") else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        if hidden {
            let known = list
                .iter()
                .any(|e| e.get("agentId").and_then(Value::as_str) == Some(agent_id.as_str()));
            if !known {
                if list.len() >= UI_STATE_LIST_CAP {
                    return Err(invalid_request("hidden agents limit reached"));
                }
                list.push(json!({"agentId": agent_id, "hiddenAt": now_rfc3339()}));
            }
        } else {
            list.retain(|e| e.get("agentId").and_then(Value::as_str) != Some(agent_id.as_str()));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_hidden_snapshot(&state))
}

pub(super) fn route_color_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(agent_id) = body_id(body, "agentId") else {
        return Err(invalid_request("agentId is required"));
    };
    let color: Option<String> = match body.get("color") {
        None | Some(Value::Null) => None,
        Some(Value::String(s)) if valid_color(s) => Some(s.clone()),
        _ => return Err(invalid_request("color is invalid")),
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(list) = state_array_mut(&mut state, "agentColors") else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        list.retain(|e| e.get("agentId").and_then(Value::as_str) != Some(agent_id.as_str()));
        if let Some(color) = color {
            if list.len() >= UI_STATE_LIST_CAP {
                return Err(invalid_request("agent colors limit reached"));
            }
            list.push(json!({"agentId": agent_id, "color": color}));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_colors_snapshot(&state))
}

pub(super) fn notification_agents_mut(state: &mut Value) -> Option<&mut Vec<Value>> {
    let map = state.as_object_mut()?;
    let entry = map
        .entry("notificationLevels".to_string())
        .or_insert_with(|| json!({"server": null, "agents": []}));
    if !entry.is_object() {
        *entry = json!({"server": null, "agents": []});
    }
    let levels = entry.as_object_mut()?;
    let agents = levels
        .entry("agents".to_string())
        .or_insert_with(|| Value::Array(Vec::new()));
    if !agents.is_array() {
        *agents = Value::Array(Vec::new());
    }
    agents.as_array_mut()
}

/// Nullable level field: missing/null -> `Some(None)`.
pub(super) fn body_nullable_level(body: &Value, key: &str) -> Option<Option<String>> {
    match body.get(key) {
        None | Some(Value::Null) => Some(None),
        Some(Value::String(s)) if valid_level(s) => Some(Some(s.clone())),
        _ => None,
    }
}

pub(super) fn route_level_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(agent_id) = body_id(body, "agentId") else {
        return Err(invalid_request("agentId is required"));
    };
    let Some(level) = body_nullable_level(body, "level") else {
        return Err(invalid_request("level is invalid"));
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(list) = notification_agents_mut(&mut state) else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        list.retain(|e| e.get("agentId").and_then(Value::as_str) != Some(agent_id.as_str()));
        if let Some(level) = level {
            if list.len() >= UI_STATE_LIST_CAP {
                return Err(invalid_request("notification levels limit reached"));
            }
            list.push(json!({"agentId": agent_id, "level": level}));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_levels_snapshot(&state))
}

pub(super) fn route_level_server(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(level) = body_nullable_level(body, "level") else {
        return Err(invalid_request("level is invalid"));
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(map) = state.as_object_mut() else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        let entry = map
            .entry("notificationLevels".to_string())
            .or_insert_with(|| json!({"server": null, "agents": []}));
        if !entry.is_object() {
            *entry = json!({"server": null, "agents": []});
        }
        if let Some(levels) = entry.as_object_mut() {
            levels.insert(
                "server".to_string(),
                match level {
                    Some(level) => json!(level),
                    None => Value::Null,
                },
            );
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_levels_snapshot(&state))
}

pub(super) fn route_pins_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(items) = body.get("items").and_then(parse_pins_value) else {
        return Err(invalid_request("items is invalid"));
    };
    let folder_items: Option<Vec<Value>> = match body.get("folderItems") {
        None => None,
        Some(value) => {
            Some(parse_pins_value(value).ok_or_else(|| invalid_request("folderItems is invalid"))?)
        }
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(map) = state.as_object_mut() else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        let entry = map
            .entry("sidebarPins".to_string())
            .or_insert_with(|| json!({"items": [], "folderItems": [], "updatedAt": null}));
        if !entry.is_object() {
            *entry = json!({"items": [], "folderItems": [], "updatedAt": null});
        }
        if let Some(pins) = entry.as_object_mut() {
            pins.insert("items".to_string(), Value::Array(items));
            if let Some(folder_items) = folder_items {
                pins.insert("folderItems".to_string(), Value::Array(folder_items));
            }
            pins.insert("updatedAt".to_string(), json!(now_rfc3339()));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_pins_snapshot(&state))
}

/// Sidebar folder actions (`sidebar-folders/actions`). Minimal semantics:
/// sections/order/assignments/agentOrder are maintained as plain lists;
/// `revision` increments once per successful action.
pub(super) fn route_sidebar_action(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(kind) = body.get("type").and_then(Value::as_str) else {
        return Err(invalid_request("type is required"));
    };
    let kind = kind.to_string();
    let mut state = load_ui_state(ctx);
    let layout_in = state.get("sidebarLayout").cloned().unwrap_or(Value::Null);
    let (mut sections, mut order, mut assignments, mut agent_order, revision) =
        layout_parts(Some(&layout_in));
    let next_revision = revision.saturating_add(1);
    let folder_name = |b: &Value| -> Option<String> {
        b.get("name")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty() && s.chars().count() <= 40)
            .map(|s| truncate_chars(s, 40))
    };
    let section_index = |sections: &[Value], id: &str| -> Option<usize> {
        sections
            .iter()
            .position(|s| s.get("id").and_then(Value::as_str) == Some(id))
    };

    match kind.as_str() {
        "create" => {
            let Some(name) = folder_name(body) else {
                return Err(invalid_request("name is invalid"));
            };
            if sections.len() >= 100 {
                return Err(invalid_request("sidebar sections limit reached"));
            }
            let parent = body_nullable_id(body, "parentId")
                .ok_or_else(|| invalid_request("parentId is invalid"))?;
            if let Some(parent_id) = &parent {
                if section_index(&sections, parent_id).is_none() {
                    return Err(invalid_request("parent section not found"));
                }
            }
            let agent = body_nullable_id(body, "agentId")
                .ok_or_else(|| invalid_request("agentId is invalid"))?;
            let base = format!("folder-{}-{}", epoch_secs(), next_revision);
            let mut id = base.clone();
            let mut suffix = 2u64;
            while section_index(&sections, &id).is_some() {
                id = format!("{base}-{suffix}");
                suffix = suffix.saturating_add(1);
            }
            let mut section = json!({"id": id, "name": name});
            if let Some(parent_id) = parent {
                section["parentId"] = json!(parent_id);
            }
            sections.push(section);
            order.push(id.clone());
            if let Some(agent_id) = agent {
                assignments.insert(agent_id.clone(), json!(id));
                if !agent_order.contains(&agent_id) {
                    agent_order.push(agent_id);
                }
            }
        }
        "rename" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            let Some(name) = folder_name(body) else {
                return Err(invalid_request("name is invalid"));
            };
            let Some(section) = sections
                .iter_mut()
                .find(|s| s.get("id").and_then(Value::as_str) == Some(section_id.as_str()))
            else {
                return Err(invalid_request("section not found"));
            };
            section["name"] = json!(name);
        }
        "delete" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            if section_index(&sections, &section_id).is_none() {
                return Err(invalid_request("section not found"));
            }
            sections.retain(|s| s.get("id").and_then(Value::as_str) != Some(section_id.as_str()));
            for section in sections.iter_mut() {
                if section.get("parentId").and_then(Value::as_str) == Some(section_id.as_str()) {
                    if let Some(map) = section.as_object_mut() {
                        map.remove("parentId");
                    }
                }
            }
            order.retain(|id| id != &section_id);
            let stale: Vec<String> = assignments
                .iter()
                .filter(|(_, v)| v.as_str() == Some(section_id.as_str()))
                .map(|(k, _)| k.clone())
                .collect();
            for key in stale {
                assignments.remove(&key);
            }
        }
        "move" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            let direction = body
                .get("direction")
                .and_then(Value::as_str)
                .filter(|d| *d == "up" || *d == "down")
                .ok_or_else(|| invalid_request("direction is invalid"))?;
            let steps = body.get("steps").and_then(Value::as_u64).unwrap_or(1);
            if !(1..=102).contains(&steps) {
                return Err(invalid_request("steps is invalid"));
            }
            let Some(pos) = order.iter().position(|id| id == &section_id) else {
                return Err(invalid_request("section not found"));
            };
            let last = order.len() - 1;
            let target = if direction == "up" {
                pos.saturating_sub(steps as usize)
            } else {
                pos.saturating_add(steps as usize).min(last)
            };
            let id = order.remove(pos);
            order.insert(target, id);
        }
        "assign" => {
            let Some(agent_id) = body_id(body, "agentId") else {
                return Err(invalid_request("agentId is required"));
            };
            let section = body_nullable_id(body, "sectionId")
                .ok_or_else(|| invalid_request("sectionId is invalid"))?;
            match section {
                Some(section_id) => {
                    if section_index(&sections, &section_id).is_none() {
                        return Err(invalid_request("section not found"));
                    }
                    assignments.insert(agent_id.clone(), json!(section_id));
                }
                None => {
                    assignments.remove(&agent_id);
                }
            }
            if !agent_order.contains(&agent_id) {
                agent_order.push(agent_id);
            }
        }
        "move-agent" => {
            let Some(agent_id) = body_id(body, "agentId") else {
                return Err(invalid_request("agentId is required"));
            };
            let section = body_nullable_id(body, "sectionId")
                .ok_or_else(|| invalid_request("sectionId is invalid"))?;
            let before = body_nullable_id(body, "beforeAgentId")
                .ok_or_else(|| invalid_request("beforeAgentId is invalid"))?;
            match section {
                Some(section_id) => {
                    if section_index(&sections, &section_id).is_none() {
                        return Err(invalid_request("section not found"));
                    }
                    assignments.insert(agent_id.clone(), json!(section_id));
                }
                None => {
                    assignments.remove(&agent_id);
                }
            }
            if let Some(pos) = agent_order.iter().position(|id| id == &agent_id) {
                agent_order.remove(pos);
            }
            let insert_at = before
                .as_ref()
                .and_then(|b| agent_order.iter().position(|id| id == b))
                .unwrap_or(agent_order.len());
            agent_order.insert(insert_at, agent_id);
        }
        "nest" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            let parent = body_nullable_id(body, "parentId")
                .ok_or_else(|| invalid_request("parentId is invalid"))?;
            let before = body_nullable_id(body, "beforeSectionId")
                .ok_or_else(|| invalid_request("beforeSectionId is invalid"))?;
            if let Some(parent_id) = &parent {
                if parent_id == &section_id || section_index(&sections, parent_id).is_none() {
                    return Err(invalid_request("parent section not found"));
                }
            }
            let Some(section) = sections
                .iter_mut()
                .find(|s| s.get("id").and_then(Value::as_str) == Some(section_id.as_str()))
            else {
                return Err(invalid_request("section not found"));
            };
            match parent {
                Some(parent_id) => {
                    section["parentId"] = json!(parent_id);
                }
                None => {
                    if let Some(map) = section.as_object_mut() {
                        map.remove("parentId");
                    }
                }
            }
            if let Some(before_id) = before {
                if let Some(pos) = order.iter().position(|id| id == &section_id) {
                    let id = order.remove(pos);
                    let at = order
                        .iter()
                        .position(|x| x == &before_id)
                        .unwrap_or(order.len());
                    order.insert(at, id);
                }
            }
        }
        _ => return Err(invalid_request("unknown sidebar action")),
    }

    let layout = build_layout_value(next_revision, &sections, &order, &assignments, &agent_order);
    if let Some(map) = state.as_object_mut() {
        map.insert("sidebarLayout".to_string(), layout.clone());
    }
    save_ui_state(ctx, &state)?;
    Ok(layout)
}

/// `GET /v1/agents/conversation-reads`: map agentId -> read state (v1
/// `isV1ConversationReadStates` shape). `throughMessageId` comes from
/// `projection_thread_reads` (latest row per thread wins); unread counts are
/// not recomputed by this host, so they are reported as 0/null.
pub(super) async fn load_conversation_reads(ctx: &Ctx) -> Result<Value, RpcError> {
    let agents = load_agents(ctx).await?;
    let rows = sqlite_json_rows(
        ctx,
        "SELECT thread_id, through_message_id, updated_at \
         FROM projection_thread_reads ORDER BY updated_at DESC LIMIT 5000;",
    )
    .await?;
    let mut through_by_thread: Vec<(String, String)> = Vec::new();
    for row in &rows {
        let Some(thread_id) = row
            .get("thread_id")
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))
        else {
            continue;
        };
        if through_by_thread.iter().any(|(t, _)| t == thread_id) {
            continue;
        }
        let through = row
            .get("through_message_id")
            .and_then(Value::as_str)
            .unwrap_or("");
        through_by_thread.push((thread_id.to_string(), truncate_chars(through, 128)));
    }
    let mut out = serde_json::Map::new();
    for agent in &agents {
        let through: Value = agent
            .thread_id
            .as_ref()
            .and_then(|tid| {
                through_by_thread
                    .iter()
                    .find(|(t, _)| t == tid)
                    .map(|(_, v)| v.clone())
            })
            .filter(|v| !v.is_empty())
            .map(|v| json!(v))
            .unwrap_or(Value::Null);
        out.insert(
            agent.id.clone(),
            json!({
                "unreadCount": 0,
                "firstUnreadMessageId": Value::Null,
                "throughMessageId": through,
            }),
        );
    }
    Ok(Value::Object(out))
}

/// `GET /v1/channels`: one item per `projection_channels` row, shaped per
/// channels-v1.ts `channelResponse` list decoder. The counters come from
/// the channel projections the Bun host writes into the same database
/// (migration 0018): unread messages after the read cursor in
/// `projection_channel_reads`, running tasks in `projection_channel_tasks`,
/// and the latest listed message in `projection_channel_messages`. A table
/// this host never saw (old database, no channel traffic yet) degrades to
/// the honest empty value — 0 counters, no preview, an empty list when the
/// channels table itself is missing — never an error for a missing
/// projection. The Bun host additionally strips markdown from the preview
/// text; this host reports the raw text, truncated to the same 200
/// UTF-16-unit budget.

/// `GET /v1/remote-screen/capabilities` (v1 `isV1RemoteCapabilities`):
/// valid object with the screen off — not ready, no displays.

// `POST /v1/admin/host/update/status` + `/check` live in `host_update`:
// the status is the cached release check (see the module header), and
// `check` polls GitHub releases on demand.

/// ACP model entries as `(id, name)`, tolerating both cached shapes
/// (`Acp::models`: `{availableModels:[{modelId,name}], currentModelId}` or a
/// raw list). Empty until the ACP session has reported its model option.

/// Provider label for model lists: the first agent's provider when the DB is
/// readable, else `opencode` (this host's ACP provider).

/// `GET /v1/agents/models`: array of model options (v1 `isV1AgentModelOption`
/// keys). The ACP cache carries no descriptions/efforts, so description is
/// empty and the only advertised effort is the host default `medium`.

/// `POST /v1/agent-speed/models`: `{models:[{provider,id,fastServiceTier}]}`.
/// The ACP cache has no service-tier metadata; every model is listed with
/// the plain `standard` tier so the picker mirrors the model list.
pub(super) async fn agent_speed_models(ctx: &Ctx) -> Value {
    let provider = models_provider(ctx).await;
    json!({
        "models": acp_model_entries(ctx)
            .iter()
            .map(|(id, _)| json!({
                "provider": provider,
                "id": id,
                "fastServiceTier": "standard",
            }))
            .collect::<Vec<Value>>(),
    })
}

/// `POST /v1/model-steering/list`: `{models:[{provider,id}]}` from the same
/// ACP cache (the Bun host filters to models that can steer turns, which
/// the ACP cache does not record).
pub(super) async fn model_steering(ctx: &Ctx) -> Value {
    let provider = models_provider(ctx).await;
    json!({
        "models": acp_model_entries(ctx)
            .iter()
            .map(|(id, _)| json!({"provider": provider, "id": id}))
            .collect::<Vec<Value>>(),
    })
}

/// Inbound events-channel frames: acks and controls. `event-ack` stays
/// ignored (advisory only). `event-control` with a
/// `runtime-snapshot-request` control is answered with a full
/// `runtime-snapshot` event frame built from the DB (agents roster +
/// latest persisted message per agent), mirroring the Bun
/// `#sendRuntimeSnapshot` path (team-api-server.ts:2788-2791, 2896-2940).
/// Wire snapshot keys are the provider-aware set (`bots`, `botId` in
/// `latestMessages`, ...; provider-aware-codec.ts:1859-1919, 791-821);
/// the client converts them to current `agents`/`agentId` keys.
pub(super) async fn handle_events(ctx: &Ctx, payload: &str) -> Vec<(String, String)> {
    let frame: Value = match serde_json::from_str(payload) {
        Ok(frame) => frame,
        Err(_) => {
            eprintln!("rpc: events invalid_json result=error");
            return Vec::new();
        }
    };
    let frame_type = frame.get("type").and_then(Value::as_str).unwrap_or("");
    let control_type: &str = if frame_type == "event-control" {
        frame
            .get("control")
            .and_then(|c| c.get("type"))
            .and_then(Value::as_str)
            .unwrap_or("")
    } else if frame_type == "runtime-snapshot-request" {
        frame_type
    } else {
        ""
    };
    if control_type != "runtime-snapshot-request" {
        eprintln!("rpc: events result=ignored");
        return Vec::new();
    }
    match build_runtime_snapshot(ctx).await {
        Some(frame_text) => vec![("events".to_string(), frame_text)],
        None => {
            eprintln!("rpc: events snapshot result=error");
            Vec::new()
        }
    }
}

/// `avatarSeed` must match `^[a-z0-9:-]{1,128}$` on the wire
/// (provider-aware runtime-bot validator); sanitize anything else.
pub(super) fn snapshot_avatar_seed(seed: &str, fallback_id: &str) -> String {
    let cleaned: String = seed
        .chars()
        .map(|c| {
            let lower = c.to_ascii_lowercase();
            if lower.is_ascii_lowercase() || lower.is_ascii_digit() || lower == ':' || lower == '-'
            {
                lower
            } else {
                '-'
            }
        })
        .collect();
    let cleaned = truncate_chars(cleaned.trim_matches('-'), 128);
    if cleaned.is_empty() {
        truncate_chars(
            &fallback_id
                .chars()
                .map(|c| {
                    let lower = c.to_ascii_lowercase();
                    if lower.is_ascii_lowercase()
                        || lower.is_ascii_digit()
                        || lower == ':'
                        || lower == '-'
                    {
                        lower
                    } else {
                        '-'
                    }
                })
                .collect::<String>(),
            128,
        )
    } else {
        cleaned
    }
}

pub(super) fn snapshot_avatar_hue(value: &Value) -> Value {
    match value.as_u64() {
        Some(hue) if [0, 30, 55, 100, 150, 185, 215, 245, 280, 320].contains(&hue) => json!(hue),
        _ => Value::Null,
    }
}

/// Build the `runtime-snapshot` event frame (wire shape) from the DB:
/// roster entries sanitized to the runtime-bot validator, and
/// `latestMessages` = latest visible persisted message per agent thread
/// (text truncated to the 240-char wire limit). The snapshot is trimmed
/// to the 256 KiB transport budget (AGENT_RUNTIME_SNAPSHOT_BYTES_LIMIT)
/// before a sequence number is allocated, so the frame sequence stream
/// never gains a gap from a dropped snapshot.
/// Queue-derived activity for the runtime snapshot: the host's only live
/// per-agent turn state is the in-memory queue (the `projection_turns` /
/// `projection_thread_activities` tables are not written by this host, and
/// `projection_threads.active_turn_id` is never set to a turn id), so the
/// snapshot's `activeTurns`, `work` and `backgroundWork` are aggregated
/// from the queue snapshots instead of the projections.
///
/// * `activeTurns`: one `{botId, threadId, turnId}` per running delivery
///   whose agent has a thread; the turn id is the delivery's `turnId` or,
///   when the worker has not recorded one yet, its `messageId` (the same
///   fallback the queue worker uses).
/// * `work`: one `{id, botId, turnId, status, text, error}` per delivery
///   (running or queued); queued work reports `status: "starting"` and a
///   null turn (no turn has started), running work `"running"`. `text` is
///   the delivery text truncated to 240 UTF-16 units, the runtime
///   snapshot's text budget.
/// * `backgroundWork`: one `{botId, taskId: null, since}` per agent with
///   pending work, `since` = the oldest delivery's creation time as epoch
///   milliseconds. `taskId` is null because queue deliveries are not tasks
///   (tasks live in `projection_agent_threads`); the entry exists so the
///   app can badge an agent that owes work while it is not the active one.
///
/// Pure over its inputs so the shape is unit-tested without a live queue.
pub(super) fn snapshot_activity(
    thread_by_agent: &[(String, String)],
    queue_snapshots: &[Value],
) -> (Vec<Value>, Vec<Value>, Vec<Value>) {
    let mut active_turns = Vec::new();
    let mut work = Vec::new();
    let mut background_work = Vec::new();
    for snap in queue_snapshots {
        let Some(agent_id) = snap.get("botId").and_then(Value::as_str) else {
            continue;
        };
        if agent_id.is_empty() || !is_identifier(agent_id) {
            continue;
        }
        let Some(deliveries) = snap.get("deliveries").and_then(Value::as_array) else {
            continue;
        };
        if deliveries.is_empty() {
            continue;
        }
        // `since` = when this agent's background work started (oldest
        // delivery). An agent whose deliveries carry no parseable creation
        // time gets no background-work entry.
        let mut since: Option<i64> = None;
        for delivery in deliveries {
            if let Some(created) = delivery.get("createdAt").and_then(Value::as_str) {
                if let Ok(ts) = DateTime::parse_from_rfc3339(created) {
                    let ms = ts.timestamp_millis();
                    since = Some(match since {
                        Some(prev) => prev.min(ms),
                        None => ms,
                    });
                }
            }
        }
        if let Some(ms) = since {
            background_work.push(json!({
                "botId": agent_id,
                "taskId": Value::Null,
                "since": ms,
            }));
        }
        for delivery in deliveries {
            let id = delivery.get("id").and_then(Value::as_str).unwrap_or("");
            if id.is_empty() || !is_identifier(id) {
                continue;
            }
            let status = delivery.get("status").and_then(Value::as_str).unwrap_or("");
            let text = delivery.get("text").and_then(Value::as_str).unwrap_or("");
            let turn_id = delivery
                .get("turnId")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .map(str::to_string)
                .or_else(|| {
                    if status == "running" {
                        delivery
                            .get("messageId")
                            .and_then(Value::as_str)
                            .filter(|s| !s.is_empty())
                            .map(str::to_string)
                    } else {
                        None
                    }
                });
            work.push(json!({
                "id": id,
                "botId": agent_id,
                "turnId": turn_id.clone().map(Value::String).unwrap_or(Value::Null),
                "status": if status == "running" { "running" } else { "starting" },
                "text": truncate_utf16(text, 240),
                "error": Value::Null,
            }));
            if status == "running" {
                if let (Some(thread_id), Some(turn)) = (
                    thread_by_agent
                        .iter()
                        .find(|(a, _)| a == agent_id)
                        .map(|(_, t)| t.as_str()),
                    turn_id.as_deref(),
                ) {
                    if is_identifier(thread_id) && is_identifier(turn) {
                        active_turns.push(json!({
                            "botId": agent_id,
                            "threadId": thread_id,
                            "turnId": turn,
                        }));
                    }
                }
            }
        }
    }
    (active_turns, work, background_work)
}

pub(super) async fn build_runtime_snapshot(ctx: &Ctx) -> Option<String> {
    let agents = load_agents(ctx).await.unwrap_or_default();
    let mut bots: Vec<Value> = Vec::new();
    let mut thread_ids: Vec<String> = Vec::new();
    for agent in &agents {
        let updated_at: Value = match agent.bot.get("updatedAt") {
            Some(Value::String(s)) if !s.is_empty() && utf16_len_ok(s, 160) => json!(s),
            _ => Value::Null,
        };
        let avatar_url: Value = match agent.bot.get("avatarUrl") {
            Some(Value::String(s)) if !s.is_empty() && utf16_len_ok(s, 2_048) => json!(s),
            _ => Value::Null,
        };
        let avatar_hue = agent
            .bot
            .get("avatarHue")
            .map(snapshot_avatar_hue)
            .unwrap_or(Value::Null);
        bots.push(json!({
            "id": truncate_utf16(&agent.id, 128),
            "name": truncate_utf16(
                agent.bot.get("name").and_then(Value::as_str).unwrap_or(&agent.id),
                80,
            ),
            "notifications": agent.bot.get("notifications").and_then(Value::as_bool).unwrap_or(true),
            "preview": truncate_utf16(
                agent.bot.get("preview").and_then(Value::as_str).unwrap_or(""),
                240,
            ),
            "updatedAt": updated_at,
            "avatarSeed": snapshot_avatar_seed(
                agent.bot.get("avatarSeed").and_then(Value::as_str).unwrap_or(""),
                &agent.id,
            ),
            "avatarHue": avatar_hue,
            "avatarUrl": avatar_url,
        }));
        if let Some(thread_id) = &agent.thread_id {
            if !thread_id.is_empty() {
                thread_ids.push(thread_id.clone());
            }
        }
    }

    // Latest visible persisted message per agent thread, in one query.
    let mut latest_messages: Vec<Value> = Vec::new();
    if !thread_ids.is_empty() {
        let list = thread_ids
            .iter()
            .map(|id| sql_lit(id))
            .collect::<Vec<_>>()
            .join(", ");
        let query = format!(
            "SELECT thread_id, message_id, created_at, \
             substr(COALESCE(json_extract(message_json, '$.text'), ''), 1, 240) AS text \
             FROM (SELECT thread_id, message_id, created_at, message_json, ROW_NUMBER() OVER \
                   (PARTITION BY thread_id ORDER BY ordinal DESC) AS rn \
                   FROM projection_thread_messages \
                   WHERE thread_id IN ({list}) AND {PAGE_VISIBLE_FILTER}) \
             WHERE rn = 1;"
        );
        if let Ok(rows) = sqlite_json_rows(ctx, &query).await {
            let thread_to_agent: Vec<(String, String)> = agents
                .iter()
                .filter_map(|a| a.thread_id.as_ref().map(|t| (t.clone(), a.id.clone())))
                .collect();
            for row in &rows {
                let Some(thread_id) = row.get("thread_id").and_then(Value::as_str) else {
                    continue;
                };
                let Some((_, agent_id)) = thread_to_agent.iter().find(|(t, _)| t == thread_id)
                else {
                    continue;
                };
                let message_id = row.get("message_id").and_then(Value::as_str).unwrap_or("");
                if message_id.is_empty() || !is_identifier(agent_id) {
                    continue;
                }
                latest_messages.push(json!({
                    "botId": agent_id,
                    "id": truncate_utf16(message_id, 128),
                    "text": truncate_utf16(row.get("text").and_then(Value::as_str).unwrap_or(""), 240),
                    "createdAt": truncate_utf16(row.get("created_at").and_then(Value::as_str).unwrap_or(""), 160),
                }));
            }
        }
    }

    // Queue-derived activity: the only live per-agent turn state the host
    // has (see `snapshot_activity`). One snapshot read per agent with
    // pending work; agents with an empty queue contribute nothing.
    let mut queue_snapshots = Vec::new();
    for agent_id in openbot_queue::queue::active_agents().await {
        queue_snapshots.push(openbot_queue::queue::snapshot(&agent_id).await);
    }
    let thread_by_agent: Vec<(String, String)> = agents
        .iter()
        .filter_map(|a| a.thread_id.as_ref().map(|t| (a.id.clone(), t.clone())))
        .collect();
    let (active_turns, work, background_work) =
        snapshot_activity(&thread_by_agent, &queue_snapshots);

    let mut snapshot = json!({
        "bots": bots,
        "activeTurns": active_turns,
        "work": work,
        "backgroundWork": background_work,
        "latestMessages": latest_messages,
        "attentionComplete": true,
        "pendingPrompts": [],
        "pendingApprovals": [],
        "pendingBrowserTakeovers": [],
        "failedTurns": [],
    });
    // Trim to the snapshot transport budget before allocating a sequence.
    const SNAPSHOT_BUDGET: usize = 256 * 1024;
    loop {
        let size = serde_json::to_string(&snapshot)
            .map(|t| t.len())
            .unwrap_or(usize::MAX);
        if size <= SNAPSHOT_BUDGET {
            break;
        }
        let trimmed = snapshot
            .get_mut("latestMessages")
            .and_then(Value::as_array_mut)
            .and_then(|list| {
                if list.is_empty() {
                    None
                } else {
                    Some(list.pop())
                }
            })
            .is_some()
            || snapshot
                .get_mut("bots")
                .and_then(Value::as_array_mut)
                .and_then(|list| {
                    if list.is_empty() {
                        None
                    } else {
                        Some(list.pop())
                    }
                })
                .is_some();
        if !trimmed {
            break;
        }
    }
    let payload = json!({"type": "runtime-snapshot", "snapshot": snapshot});
    event_frame(payload)
}

/// Desktop channel: a stream proxy in the full protocol. MVP answers the
/// per-stream `error` control when a `streamId` is present, and an rpc-style
/// unsupported error when a request id is present.
pub(super) fn handle_desktop(payload: &str) -> Vec<(String, String)> {
    let Ok(frame) = serde_json::from_str::<Value>(payload) else {
        eprintln!("rpc: desktop invalid_json result=error");
        return Vec::new();
    };
    if let Some(stream_id) = frame.get("streamId").and_then(Value::as_str) {
        let reply = json!({
            "type": "error",
            "streamId": stream_id,
            "message": "unsupported",
        });
        if let Ok(text) = serde_json::to_string(&reply) {
            eprintln!("rpc: desktop unsupported result=error");
            return vec![("desktop".to_string(), text)];
        }
    }
    if let Some(request_id) = valid_request_id(&frame) {
        let error = RpcError::unsupported("desktop channel not supported yet");
        return vec![("desktop".to_string(), error_frame(&request_id, &error))];
    }
    eprintln!("rpc: desktop unsupported result=ignored");
    Vec::new()
}

/// Parse the query string of a `http.request` path (`?a=b&c=d`) into
/// decoded key/value pairs. `+` decodes to space (form encoding), `%XX`
/// percent-decoding applies to both keys and values.
pub(super) fn query_params(raw_path: &str) -> Vec<(String, String)> {
    let Some(query) = raw_path.split('?').nth(1) else {
        return Vec::new();
    };
    let mut out = Vec::new();
    for pair in query.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (key, value) = match pair.split_once('=') {
            Some((k, v)) => (k, v),
            None => (pair, ""),
        };
        out.push((
            percent_decode(&key.replace('+', " ")),
            percent_decode(&value.replace('+', " ")),
        ));
        if out.len() >= 64 {
            break;
        }
    }
    out
}

/// Random-looking uuid (v4 layout) from clock nanos + pid + a process
/// counter — uniqueness is what matters here (ids, not secrets). No
/// `rand` dependency; never panics.

pub(super) fn percent_decode(segment: &str) -> String {
    let bytes = segment.as_bytes();
    let mut out: Vec<u8> = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        if bytes[index] == b'%' && index + 2 < bytes.len() {
            let hi = hex_value(bytes[index + 1]);
            let lo = hex_value(bytes[index + 2]);
            if let (Some(hi), Some(lo)) = (hi, lo) {
                out.push((hi << 4) | lo);
                index += 3;
                continue;
            }
        }
        out.push(bytes[index]);
        index += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

pub(super) fn hex_value(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

// RFC 3339 UTC timestamp from the system clock (no chrono dependency).
// Falls back to the epoch on clock failure — never panics.

// Same as [`now_rfc3339`] plus milliseconds — the `created_at` format of
// existing `projection_thread_messages` rows (`2026-12-07T04:23:37.984Z`).
