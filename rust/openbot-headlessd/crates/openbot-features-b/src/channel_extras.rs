//! Channel extras: the attention queue, notification rules, agent voices
//! and channel compact availability.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/` in the fork:
//!
//! * Attention queue (`attention-queue-v1`) —
//!   `POST /v1/attention-queue/list` (`{}` -> `{items}`). The items are
//!   the things waiting on the user: held `session/request_permission`
//!   calls (approvals and questions) from the ACP registry in `acp.rs`.
//!   An approval maps to kind `approval`, a question to kind `question`;
//!   the other kinds (`failed`, `takeover`, `reply`) have no producer on
//!   this host, so they never appear. The route is announced: it returns
//!   real data.
//! * Notification rules (`notification-rules-v1`) —
//!   `POST /v1/notification-rules` (read),
//!   `POST /v1/notification-rules/defaults`,
//!   `POST /v1/notification-rules/exception` and
//!   `POST /v1/notification-rules/exception/remove` (each -> the full
//!   rules). The rules are a real settings surface in the
//!   `notification-rules` section (`{saved, defaults, exceptions}`);
//!   the defaults carry the notification kinds, `phoneOnlyWhenAway`,
//!   `awayAfterSeconds` (30/60/120/300/600) and `updatedAt`, and each
//!   exception carries `scope` (`server`/`agent`/`channel`), `id`,
//!   `level`, `kinds`, `devices` and `mute`. The capability is **not**
//!   announced: the rules only take effect through a push sender, and
//!   this host has none (see `push_notifications.rs`). The routes are
//!   served so a probe gets the stored rules instead of a 400.
//! * Agent voices (`agent-voices-v1`) — `POST /v1/agent-voices`
//!   (read) and `POST /v1/agent-voices/set` (`{agents}` -> the
//!   snapshot). Each entry assigns a live voice (one of the 25 names in
//!   `live-voice-v1.ts`) and a spoken voice (`F1`–`F5`, `M1`–`M5`) to an
//!   agent, or null to clear it. The assignment is the host's job —
//!   playback is client-side — so both routes genuinely work and the
//!   capability is announced. Stored in the `agent-voices` section.
//! * Channel compact availability (`channel-compact-availability-v1`)
//!   — `POST /v1/channels/context/compact-availability`
//!   (`{channelId}` -> `{available}`). Conscious divergence: the Bun
//!   headless host does not serve this route at all (400, capability
//!   not announced); here it answers 200 with the true value —
//!   `available` only when the single ACP session is live, no turn is
//!   running and some channel member is a known agent (the desktop
//!   "some member can compact" mapped onto this host's one session
//!   plus its turn mutex). Still **not** announced.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `truncate_utf16`,
//! `utf16_len_ok`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Codec bounds: attention item id/kind/title/summary limits, at most
/// 100 items; notification exception limit 1000; agent voices wire limit
/// 1000.
const ATTENTION_ITEM_LIMIT: usize = 100;
const ATTENTION_TITLE_LIMIT: usize = 200;
const ATTENTION_SUMMARY_LIMIT: usize = 500;
const NOTIFICATION_EXCEPTION_LIMIT: usize = 1000;
const AGENT_VOICES_LIMIT: usize = 1000;

const NOTIFICATION_KINDS: &[&str] = &[
    "input", "approval", "sign-in", "browser", "reply", "failed", "workflow", "channel", "thread",
];
const NOTIFICATION_LEVELS: &[&str] = &["default", "all", "needs-me", "nothing", "custom"];
const NOTIFICATION_SCOPES: &[&str] = &["server", "agent", "channel"];
const NOTIFICATION_AWAY_SECONDS: &[u64] = &[30, 60, 120, 300, 600];

const LIVE_VOICE_NAMES: &[&str] = &[
    "juniper", "maple", "spruce", "ember", "vale", "breeze", "arbor", "sol", "cove", "aube",
    "bubbie", "haetsal", "hanul", "himari", "leher", "miko", "neer", "porto", "rindo", "rio",
    "rivage", "selva", "sonna", "tinta", "viola",
];
const SPOKEN_VOICE_NAMES: &[&str] = &["F1", "F2", "F3", "F4", "F5", "M1", "M2", "M3", "M4", "M5"];

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn is_count(value: &Value) -> bool {
    value.as_u64().is_some()
}

// ---------------------------------------------------------------------------
// Attention queue
// ---------------------------------------------------------------------------

/// `POST /v1/attention-queue/list`: the held permission requests, as
/// attention items. Approvals and questions are the only kinds with a
/// producer here.
pub async fn attention_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "attention queue")?;
    let mut entries = ctx.acp.pending_requests();
    entries.sort_by_key(|entry| entry.seq);
    entries.truncate(ATTENTION_ITEM_LIMIT);
    let items: Vec<Value> = entries
        .iter()
        .map(|entry| {
            let kind = if entry.is_question() {
                "question"
            } else {
                "approval"
            };
            let fallback = if entry.is_question() {
                "Question"
            } else {
                "Approval"
            };
            let title = entry
                .title
                .as_deref()
                .filter(|text| !text.is_empty())
                .unwrap_or(fallback);
            json!({
                "id": entry.question_id,
                "kind": kind,
                "agentId": entry.agent_id,
                "taskId": null,
                "messageId": null,
                "title": truncate_utf16(title, ATTENTION_TITLE_LIMIT),
                "summary": truncate_utf16(title, ATTENTION_SUMMARY_LIMIT),
                "pictures": [],
                "updatedAt": null,
            })
        })
        .collect();
    Ok(json!({"items": items}))
}

// ---------------------------------------------------------------------------
// Notification rules
// ---------------------------------------------------------------------------

const NOTIFICATION_RULES_SECTION: &str = "notification-rules";

/// The default rules: never saved, every kind on, phone always notified,
/// away after 30 s.
fn default_rules() -> Value {
    json!({
        "saved": false,
        "defaults": {
            "kinds": NOTIFICATION_KINDS,
            "phoneOnlyWhenAway": false,
            "awayAfterSeconds": 30,
            "updatedAt": 0,
        },
        "exceptions": [],
    })
}

/// Well-formed stored rules only; a damaged section degrades to the
/// default (the store is only ever written by this module).
fn stored_rules(doc: &Value) -> Value {
    let Some(object) = doc.as_object() else {
        return default_rules();
    };
    let Some(defaults) = object.get("defaults").and_then(Value::as_object) else {
        return default_rules();
    };
    if !valid_kinds(defaults.get("kinds"))
        || !defaults
            .get("phoneOnlyWhenAway")
            .is_some_and(Value::is_boolean)
        || !defaults
            .get("awayAfterSeconds")
            .and_then(Value::as_u64)
            .is_some_and(|seconds| NOTIFICATION_AWAY_SECONDS.contains(&seconds))
        || !defaults.get("updatedAt").is_some_and(is_count)
    {
        return default_rules();
    }
    let Some(exceptions) = object.get("exceptions").and_then(Value::as_array) else {
        return default_rules();
    };
    if exceptions.len() > NOTIFICATION_EXCEPTION_LIMIT
        || exceptions
            .iter()
            .any(|item| decode_exception(item).is_err())
    {
        return default_rules();
    }
    json!({
        "saved": object.get("saved").and_then(Value::as_bool).unwrap_or(false),
        "defaults": defaults,
        "exceptions": exceptions,
    })
}

fn valid_kinds(value: Option<&Value>) -> bool {
    let Some(list) = value.and_then(Value::as_array) else {
        return false;
    };
    list.iter().all(|kind| {
        kind.as_str()
            .is_some_and(|kind| NOTIFICATION_KINDS.contains(&kind))
    })
}

/// Decode one exception, or the reason it is invalid. Unknown keys are
/// discarded, like the codec.
fn decode_exception(value: &Value) -> Result<Value, RpcError> {
    let Some(object) = value.as_object() else {
        return Err(invalid_request("notification exception must be an object"));
    };
    let scope = object
        .get("scope")
        .and_then(Value::as_str)
        .filter(|scope| NOTIFICATION_SCOPES.contains(scope))
        .ok_or_else(|| invalid_request("notification exception scope is invalid"))?;
    let id = object
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("notification exception id is required"))?;
    let level = object
        .get("level")
        .and_then(Value::as_str)
        .filter(|level| NOTIFICATION_LEVELS.contains(level))
        .ok_or_else(|| invalid_request("notification exception level is invalid"))?;
    if !valid_kinds(object.get("kinds")) {
        return Err(invalid_request("notification exception kinds are invalid"));
    }
    let devices = object
        .get("devices")
        .and_then(Value::as_object)
        .filter(|devices| {
            devices.get("computer").is_some_and(Value::is_boolean)
                && devices.get("phone").is_some_and(Value::is_boolean)
        });
    let Some(devices) = devices else {
        return Err(invalid_request(
            "notification exception devices are invalid",
        ));
    };
    let mute = match object.get("mute") {
        None | Some(Value::Null) => Value::Null,
        Some(Value::Object(mute)) => {
            let until = mute.get("until");
            if until.is_none() || until.is_some_and(|value| value.is_null() || is_count(value)) {
                json!({"until": until.cloned().unwrap_or(Value::Null)})
            } else {
                return Err(invalid_request(
                    "notification exception mute.until is invalid",
                ));
            }
        }
        Some(_) => return Err(invalid_request("notification exception mute is invalid")),
    };
    Ok(json!({
        "scope": scope,
        "id": id,
        "level": level,
        "kinds": object["kinds"],
        "devices": devices,
        "mute": mute,
    }))
}

fn decode_defaults(value: &Value) -> Result<Value, RpcError> {
    let Some(object) = value.as_object() else {
        return Err(invalid_request("notification defaults must be an object"));
    };
    if !valid_kinds(object.get("kinds")) {
        return Err(invalid_request("notification defaults kinds are invalid"));
    }
    let Some(phone_only) = object.get("phoneOnlyWhenAway").and_then(Value::as_bool) else {
        return Err(invalid_request(
            "notification defaults phoneOnlyWhenAway is required",
        ));
    };
    let Some(away) = object
        .get("awayAfterSeconds")
        .and_then(Value::as_u64)
        .filter(|seconds| NOTIFICATION_AWAY_SECONDS.contains(seconds))
    else {
        return Err(invalid_request(
            "notification defaults awayAfterSeconds is invalid",
        ));
    };
    let Some(updated_at) = object.get("updatedAt").filter(|value| is_count(value)) else {
        return Err(invalid_request(
            "notification defaults updatedAt is required",
        ));
    };
    Ok(json!({
        "kinds": object["kinds"],
        "phoneOnlyWhenAway": phone_only,
        "awayAfterSeconds": away,
        "updatedAt": updated_at,
    }))
}

/// `POST /v1/notification-rules`: the stored rules, or the default.
pub async fn notification_rules_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "notification rules")?;
    Ok(stored_rules(&settings::load(
        ctx,
        NOTIFICATION_RULES_SECTION,
    )))
}

/// `POST /v1/notification-rules/defaults`: replace the defaults.
pub async fn notification_rules_defaults(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "notification rules defaults")?;
    let Some(object) = body.as_object() else {
        return Err(invalid_request(
            "notification rules defaults body must be an object",
        ));
    };
    if object.keys().any(|key| key != "defaults") {
        return Err(invalid_request(
            "notification rules defaults body must only carry defaults",
        ));
    }
    let defaults = decode_defaults(object.get("defaults").unwrap_or(&Value::Null))?;
    settings::mutate(ctx, NOTIFICATION_RULES_SECTION, |doc| {
        let mut rules = stored_rules(doc);
        rules["defaults"] = defaults;
        rules["saved"] = json!(true);
        *doc = rules;
        Ok(())
    })
    .await
}

/// `POST /v1/notification-rules/exception`: upsert one exception,
/// matched by scope + id.
pub async fn notification_rules_exception(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "notification rules exception")?;
    let Some(object) = body.as_object() else {
        return Err(invalid_request(
            "notification rules exception body must be an object",
        ));
    };
    if object.keys().any(|key| key != "exception") {
        return Err(invalid_request(
            "notification rules exception body must only carry exception",
        ));
    }
    let exception = decode_exception(object.get("exception").unwrap_or(&Value::Null))?;
    settings::mutate(ctx, NOTIFICATION_RULES_SECTION, |doc| {
        let mut rules = stored_rules(doc);
        let exceptions = rules["exceptions"]
            .as_array_mut()
            .expect("stored rules carry an exceptions array");
        let position = exceptions.iter().position(|item| {
            item.get("scope") == exception.get("scope") && item.get("id") == exception.get("id")
        });
        match position {
            Some(index) => exceptions[index] = exception,
            None => {
                if exceptions.len() >= NOTIFICATION_EXCEPTION_LIMIT {
                    return Err(RpcError::new(
                        "invalid_request",
                        "notification exception limit reached",
                        400,
                    ));
                }
                exceptions.push(exception);
            }
        }
        rules["saved"] = json!(true);
        *doc = rules;
        Ok(())
    })
    .await
}

/// `POST /v1/notification-rules/exception/remove`: drop one exception.
pub async fn notification_rules_remove_exception(
    ctx: &Ctx,
    body: &Value,
) -> Result<Value, RpcError> {
    require_object(body, "notification rules exception remove")?;
    let Some(object) = body.as_object() else {
        return Err(invalid_request(
            "notification rules exception remove body must be an object",
        ));
    };
    if object.keys().any(|key| key != "scope" && key != "id") {
        return Err(invalid_request(
            "notification rules exception remove body must only carry scope and id",
        ));
    }
    let scope = object
        .get("scope")
        .and_then(Value::as_str)
        .filter(|scope| NOTIFICATION_SCOPES.contains(scope))
        .ok_or_else(|| invalid_request("notification exception scope is invalid"))?;
    let id = object
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("notification exception id is required"))?;
    settings::mutate(ctx, NOTIFICATION_RULES_SECTION, |doc| {
        let mut rules = stored_rules(doc);
        let exceptions = rules["exceptions"]
            .as_array_mut()
            .expect("stored rules carry an exceptions array");
        let before = exceptions.len();
        exceptions.retain(|item| {
            !(item.get("scope").and_then(Value::as_str) == Some(scope)
                && item.get("id").and_then(Value::as_str) == Some(id))
        });
        if exceptions.len() != before {
            rules["saved"] = json!(true);
        }
        *doc = rules;
        Ok(())
    })
    .await
}

// ---------------------------------------------------------------------------
// Agent voices
// ---------------------------------------------------------------------------

const AGENT_VOICES_SECTION: &str = "agent-voices";

/// Well-formed stored voices only; a damaged section degrades to empty.
fn stored_voices(doc: &Value) -> Vec<Value> {
    let Some(list) = doc.get("agents").and_then(Value::as_array) else {
        return Vec::new();
    };
    list.iter()
        .filter_map(|item| decode_voice_entry(item).ok())
        .collect()
}

fn decode_voice_name(
    value: &Value,
    names: &[&str],
    what: &str,
) -> Result<Option<String>, RpcError> {
    match value {
        Value::Null => Ok(None),
        Value::String(name) if names.contains(&name.as_str()) => Ok(Some(name.clone())),
        Value::String(_) => Err(invalid_request(&format!("agent voice {what} is invalid"))),
        _ => Err(invalid_request(&format!(
            "agent voice {what} must be null or a string"
        ))),
    }
}

/// Decode one voice entry. Unknown keys are rejected (the codec's
/// `onlyEntryKeys`); `live`/`spoken` default to null.
fn decode_voice_entry(value: &Value) -> Result<Value, RpcError> {
    let Some(object) = value.as_object() else {
        return Err(invalid_request("agent voice entry must be an object"));
    };
    if object
        .keys()
        .any(|key| key != "agentId" && key != "live" && key != "spoken")
    {
        return Err(invalid_request(
            "agent voice entry must only carry agentId, live and spoken",
        ));
    }
    let agent_id = object
        .get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("agent voice agentId is required"))?;
    let live = match object.get("live") {
        None => None,
        Some(value) => decode_voice_name(value, LIVE_VOICE_NAMES, "live")?,
    };
    let spoken = match object.get("spoken") {
        None => None,
        Some(value) => decode_voice_name(value, SPOKEN_VOICE_NAMES, "spoken")?,
    };
    Ok(json!({
        "agentId": agent_id,
        "live": live,
        "spoken": spoken,
    }))
}

/// `POST /v1/agent-voices`: the stored snapshot, or empty.
pub async fn agent_voices_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "agent voices")?;
    Ok(json!({"agents": stored_voices(&settings::load(ctx, AGENT_VOICES_SECTION))}))
}

/// `POST /v1/agent-voices/set`: replace the snapshot. Agent ids must be
/// unique (the codec's `uniqueAgents`).
pub async fn agent_voices_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "agent voices set")?;
    let Some(object) = body.as_object() else {
        return Err(invalid_request("agent voices set body must be an object"));
    };
    if object.keys().any(|key| key != "agents") {
        return Err(invalid_request(
            "agent voices set body must only carry agents",
        ));
    }
    let Some(list) = object.get("agents").and_then(Value::as_array) else {
        return Err(invalid_request("agent voices agents is required"));
    };
    if list.len() > AGENT_VOICES_LIMIT {
        return Err(invalid_request("agent voices agents exceeds the limit"));
    }
    let mut agents: Vec<Value> = Vec::new();
    for entry in list {
        let decoded = decode_voice_entry(entry)?;
        if agents
            .iter()
            .any(|item| item["agentId"] == decoded["agentId"])
        {
            return Err(invalid_request("agent voices agentIds must be unique"));
        }
        agents.push(decoded);
    }
    settings::mutate(ctx, AGENT_VOICES_SECTION, |doc| {
        *doc = json!({"agents": agents});
        Ok(())
    })
    .await
}

// ---------------------------------------------------------------------------
// Channel compact availability
// ---------------------------------------------------------------------------

/// `POST /v1/channels/context/compact-availability`: whether this
/// channel could be compacted right now.
///
/// Conscious divergence: the Bun headless host does not serve this
/// route (400, `channel-compact-availability-v1` not announced); here
/// it answers 200 with the true value, and the capability stays
/// unannounced. The desktop semantics — "some member can compact" —
/// map onto this host's single ACP session plus its turn mutex:
/// `available` only when the session is live, no turn is running and
/// some `members[].agentId` of the channel is a known agent. An
/// unknown channel (or unknown members, or any DB failure) is
/// `{available: false}` with 200, never a 404.
pub async fn compact_availability(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "channel compact availability")?;
    let channel_id = body
        .get("channelId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("channel compact availability channelId is required"))?;
    Ok(json!({"available": compact_available(ctx, channel_id).await}))
}

/// The availability probe behind [`compact_availability`]: cheap gates
/// first (live session, free turn), then the channel's members against
/// the known agents. Every failure degrades to `false`.
async fn compact_available(ctx: &Ctx, channel_id: &str) -> bool {
    if !ctx.acp.session_ready() {
        return false;
    }
    // Check-and-release: the guard is dropped at the end of this
    // statement, never held across the DB reads below. The residual
    // race (a turn starting right after the probe) is absorbed by the
    // compact route's own 409.
    if ctx.turn.try_lock().is_err() {
        return false;
    }
    let existing = threads::existing_tables(ctx, &["projection_channels"]).await;
    if !threads::has_table(&existing, "projection_channels") {
        return false;
    }
    let Ok(rows) = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT channel_json FROM projection_channels WHERE channel_id = {} LIMIT 1;",
            sql_lit(channel_id)
        ),
    )
    .await
    else {
        return false;
    };
    let Some(channel) = rows
        .first()
        .and_then(|row| row.get("channel_json"))
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok())
    else {
        return false;
    };
    let Some(members) = channel.get("members").and_then(Value::as_array) else {
        return false;
    };
    if members.is_empty() {
        return false;
    }
    let Ok(agents) = load_agents(ctx).await else {
        return false;
    };
    members
        .iter()
        .filter_map(|member| member.get("agentId").and_then(Value::as_str))
        .any(|agent_id| agents.iter().any(|agent| agent.id == agent_id))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("channel-extras-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        only_rpc_frame(&handle_text(ctx, "rpc", &request.to_string()).await)
    }

    fn result_body(frame: &Value) -> &Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    #[tokio::test]
    async fn attention_queue_is_empty_without_held_requests() {
        let dir = scratch("attention-queue");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/attention-queue/list", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"items": []}), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn notification_rules_default_then_upsert_then_remove() {
        let dir = scratch("notification-rules");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/notification-rules", json!({})).await;
        let body = result_body(&frame);
        assert_eq!(body["saved"], false, "{frame}");
        assert_eq!(body["defaults"]["awayAfterSeconds"], 30, "{frame}");
        assert_eq!(body["exceptions"], json!([]), "{frame}");

        // Replace the defaults.
        let frame = rpc(
            &ctx,
            "/v1/notification-rules/defaults",
            json!({"defaults": {
                "kinds": ["approval"],
                "phoneOnlyWhenAway": true,
                "awayAfterSeconds": 120,
                "updatedAt": 42,
            }}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["saved"], true, "{frame}");
        assert_eq!(body["defaults"]["kinds"], json!(["approval"]), "{frame}");
        assert_eq!(body["defaults"]["awayAfterSeconds"], 120, "{frame}");

        // Upsert one exception, then replace it by scope+id.
        let exception = json!({
            "scope": "agent",
            "id": "agent-1",
            "level": "nothing",
            "kinds": ["reply"],
            "devices": {"computer": true, "phone": false},
            "mute": null,
        });
        let frame = rpc(
            &ctx,
            "/v1/notification-rules/exception",
            json!({"exception": exception}),
        )
        .await;
        assert_eq!(
            result_body(&frame)["exceptions"].as_array().map(Vec::len),
            Some(1),
            "{frame}"
        );
        let frame = rpc(
            &ctx,
            "/v1/notification-rules/exception",
            json!({"exception": {
                "scope": "agent",
                "id": "agent-1",
                "level": "all",
                "kinds": ["reply", "failed"],
                "devices": {"computer": false, "phone": true},
                "mute": {"until": null},
            }}),
        )
        .await;
        let exceptions = result_body(&frame)["exceptions"].clone();
        assert_eq!(exceptions.as_array().map(Vec::len), Some(1), "{frame}");
        assert_eq!(exceptions[0]["level"], "all", "{frame}");

        // Remove it; a second remove is a no-op.
        let frame = rpc(
            &ctx,
            "/v1/notification-rules/exception/remove",
            json!({"scope": "agent", "id": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["exceptions"], json!([]), "{frame}");

        // Invalid kinds / away seconds / scope are 400.
        for (path, body) in [
            (
                "/v1/notification-rules/defaults",
                json!({"defaults": {
                    "kinds": ["nope"],
                    "phoneOnlyWhenAway": false,
                    "awayAfterSeconds": 30,
                    "updatedAt": 0,
                }}),
            ),
            (
                "/v1/notification-rules/defaults",
                json!({"defaults": {
                    "kinds": ["approval"],
                    "phoneOnlyWhenAway": false,
                    "awayAfterSeconds": 45,
                    "updatedAt": 0,
                }}),
            ),
            (
                "/v1/notification-rules/exception",
                json!({"exception": {
                    "scope": "planet",
                    "id": "agent-1",
                    "level": "all",
                    "kinds": [],
                    "devices": {"computer": true, "phone": true},
                    "mute": null,
                }}),
            ),
        ] {
            let frame = rpc(&ctx, path, body.clone()).await;
            assert_eq!(
                frame["error"]["code"], "invalid_request",
                "{path} {body}: {frame}"
            );
            assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_voices_read_set_round_trip() {
        let dir = scratch("agent-voices");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/agent-voices", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"agents": []}), "{frame}");

        let frame = rpc(
            &ctx,
            "/v1/agent-voices/set",
            json!({"agents": [
                {"agentId": "agent-1", "live": "juniper", "spoken": "F1"},
                {"agentId": "agent-2"},
            ]}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(
            body,
            &json!({"agents": [
                {"agentId": "agent-1", "live": "juniper", "spoken": "F1"},
                {"agentId": "agent-2", "live": null, "spoken": null},
            ]}),
            "{frame}"
        );

        // Duplicate agent ids and unknown voice names are 400.
        for body in [
            json!({"agents": [
                {"agentId": "agent-1", "live": null, "spoken": null},
                {"agentId": "agent-1", "live": null, "spoken": null},
            ]}),
            json!({"agents": [{"agentId": "agent-1", "live": "nope", "spoken": null}]}),
            json!({"agents": [{"agentId": "agent-1", "spoken": "X9"}]}),
        ] {
            let frame = rpc(&ctx, "/v1/agent-voices/set", body.clone()).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// One known agent (`agent-1`) and three channels: no members, the
    /// known agent as member, and only an unknown member.
    fn compact_fixture(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT, updated_at TEXT, sort_order INTEGER, agent_json TEXT NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-05T10:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}');\
             CREATE TABLE projection_channels (channel_id TEXT PRIMARY KEY, \
             channel_json TEXT NOT NULL);\
             INSERT INTO projection_channels VALUES \
             ('ch-empty','{\"id\":\"ch-empty\",\"members\":[]}'),\
             ('ch-agent','{\"id\":\"ch-agent\",\"members\":[{\"agentId\":\"agent-1\"}]}'),\
             ('ch-ghost','{\"id\":\"ch-ghost\",\"members\":[{\"agentId\":\"ghost\"}]}');",
        )
        .expect("seed compact availability fixture");
    }

    async fn compact_probe(ctx: &Ctx, channel_id: &str) -> Value {
        rpc(
            ctx,
            "/v1/channels/context/compact-availability",
            json!({"channelId": channel_id}),
        )
        .await
    }

    #[tokio::test]
    async fn compact_availability_unknown_channel_is_false_and_empty_id_is_400() {
        let dir = scratch("compact-availability-unknown");
        compact_fixture(&dir);
        let ctx = ctx_for(&dir);
        ctx.acp.set_session_id_for_test("sess-1").await;

        // Unknown channel: 200/false, never a 404.
        let frame = compact_probe(&ctx, "ch-nope").await;
        assert_eq!(result_body(&frame), &json!({"available": false}), "{frame}");

        let frame = compact_probe(&ctx, "").await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn compact_availability_true_only_with_live_session_free_turn_and_member_agent() {
        let dir = scratch("compact-availability-value");
        compact_fixture(&dir);
        let ctx = ctx_for(&dir);

        // No live session yet: even the member channel is unavailable.
        let frame = compact_probe(&ctx, "ch-agent").await;
        assert_eq!(result_body(&frame), &json!({"available": false}), "{frame}");

        ctx.acp.set_session_id_for_test("sess-1").await;

        // Session live, turn free, member is a known agent: available.
        let frame = compact_probe(&ctx, "ch-agent").await;
        assert_eq!(result_body(&frame), &json!({"available": true}), "{frame}");

        // No members, or only unknown members: unavailable.
        for channel_id in ["ch-empty", "ch-ghost"] {
            let frame = compact_probe(&ctx, channel_id).await;
            assert_eq!(
                result_body(&frame),
                &json!({"available": false}),
                "{channel_id}: {frame}"
            );
        }

        // A running turn (the mutex held) closes the gate again.
        let held_turn = ctx.turn.lock().await;
        let frame = compact_probe(&ctx, "ch-agent").await;
        assert_eq!(result_body(&frame), &json!({"available": false}), "{frame}");
        drop(held_turn);

        let frame = compact_probe(&ctx, "ch-agent").await;
        assert_eq!(result_body(&frame), &json!({"available": true}), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
