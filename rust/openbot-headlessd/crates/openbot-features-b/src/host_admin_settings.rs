//! Host admin settings B — `host-turn-limits-v1` (+ `host-turn-limits-events-v1`),
//! `host-agent-limit-v1`, `host-signal-home-v1`, `host-update-early-access-v1`.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/` in the fork
//! (`host-turn-limits-v1.ts`, `host-turn-limits-events-v1.ts`,
//! `host-agent-limit-v1.ts`, `host-signal-home-v1.ts`,
//! `host-update-early-access-v1.ts`) and the IPC codecs
//! (`ipc-host-turn-limits.ts`, `ipc-host-agent-limit.ts`,
//! `ipc-host-signal-home.ts`, `ipc-host-update.ts`):
//!
//! * Turn limits — `POST /v1/admin/host/turn-limits` (`{}`) and
//!   `POST /v1/admin/host/turn-limits/update`
//!   (`{turnLimit, agentTaskLimit}`, both required) answer the snapshot
//!   `{turnLimit: 1..128 | "unlimited" | null, automaticTurnLimit: 1..1024 | null,
//!   agentTaskLimit: 1..64 | null, defaultAgentTaskLimit: 1..64}`.
//!   Only `turnLimit` and `agentTaskLimit` are updatable; `automaticTurnLimit`
//!   is always `null` here (this host has no automatic turn limit) and
//!   `defaultAgentTaskLimit` is always `4` (`AGENT_TASK_LIMIT_DEFAULT`).
//!   A successful update emits the `host-turn-limits-changed` event.
//!   This is NOT `monitor::turn_limit`: that is a memory guard, not the
//!   configurable per-turn limit the app edits.
//! * Agent limit — `POST /v1/admin/host/agent-limit` (`{}`) and
//!   `POST /v1/admin/host/agent-limit/update` (`{limit}`, required) answer
//!   the snapshot `{limit: 1..500 | null, defaultLimit: 1..500, agentCount}`.
//!   `defaultLimit` is always `100` (`HOST_AGENT_LIMIT_DEFAULT`);
//!   `agentCount` is the number of agents the host lists (0 when the
//!   projection cannot be read).
//! * Signal home — `POST /v1/admin/host/signal-home` (`{}`) and
//!   `POST /v1/admin/host/signal-home/update` (`{home}`, required) answer
//!   the snapshot `{preferred: homeId | null, current: homeId | null,
//!   homes: [{id, latencyMs: number | null}]}`. A home id matches
//!   `^[a-z0-9-]{1,32}$`. This host knows no Signal homes (it has no home
//!   directory listing), so `current` is always `null` and `homes` is always
//!   `[]`; an update naming a home therefore answers 400
//!   (`signalHomeUnknown`, like the Bun route when the home is not listed).
//!   An update with `home: null` clears the stored preference.
//! * Early access — `POST /v1/admin/host/update/early-access` (`{}`) and
//!   `POST /v1/admin/host/update/early-access/set` (`{earlyAccess}`, required)
//!   answer `{earlyAccess: bool, stagedRollout: bool}`. `stagedRollout` is
//!   always `false`: this host does not follow a staged rollout (updates
//!   arrive through the KernelSU module updater or a CI artifact).
//!
//! Persistence is one settings section per capability
//! (`<userData>/settings/<section>.json`, written through `settings::mutate`
//! so the read-modify-write is serialised), the same store the other host
//! settings routes use. A malformed body is a 400 `invalid_request`.
//!
//! All five capabilities are announced: every route of each file works.
//!
//! Event routines (`events-v1`) and webhook tests (`webhook-tests-v1`)
//! live here too, as honest 400s: the Bun host serves them from its
//! `HostEventsApi` (`src/main/team-api/route-events.ts`) — a store of
//! webhook-triggered routines with per-routine secrets, a webhook
//! receiver and a test-event sender. This host has none of those: its
//! routines are the recurring scheduler (`projection_agent_routines`,
//! no secret, no webhook trigger) and there is no webhook ingress at
//! all, so no event routine can exist to list, save, test or rotate.
//! The seven `events-v1` routes and the one `webhook-tests-v1` route
//! therefore answer 400 before the body is read (the same refusal the
//! Bun makes when its events service is absent), and neither
//! capability is announced.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `emit_event`, `load_agents`).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const SECTION_TURN_LIMITS: &str = "host-turn-limits";
const SECTION_AGENT_LIMIT: &str = "host-agent-limit";
const SECTION_SIGNAL_HOME: &str = "host-signal-home";
const SECTION_EARLY_ACCESS: &str = "host-update-early-access";

/// `AGENT_TASK_LIMIT_DEFAULT` (`packages/contracts/src/ipc-agent-tasks.ts`).
const AGENT_TASK_LIMIT_DEFAULT: u64 = 4;
/// `HOST_AGENT_LIMIT_DEFAULT` (`packages/contracts/src/ipc-host-agent-limit.ts`).
const HOST_AGENT_LIMIT_DEFAULT: u64 = 100;

const TURN_LIMIT_MAX: u64 = 128;
const AGENT_TASK_LIMIT_MAX: u64 = 64;
const AGENT_LIMIT_MAX: u64 = 500;
const SIGNAL_HOME_ID_MAX: usize = 32;

/// A turn limit: an integer bound, or explicitly unlimited. `None` (at the
/// call site) means the JSON `null` — no limit stored.
#[derive(Clone, Debug, PartialEq)]
enum TurnLimit {
    Unlimited,
    Limited(u64),
}

fn turn_limit_value(limit: &Option<TurnLimit>) -> Value {
    match limit {
        None => Value::Null,
        Some(TurnLimit::Unlimited) => json!("unlimited"),
        Some(TurnLimit::Limited(n)) => json!(n),
    }
}

/// Decodes a turn-limit value: `null`, `"unlimited"`, or an integer 1..128.
/// Returns `None` when the value is not a valid turn limit.
fn decode_turn_limit(value: &Value) -> Option<Option<TurnLimit>> {
    match value {
        Value::Null => Some(None),
        Value::String(text) if text == "unlimited" => Some(Some(TurnLimit::Unlimited)),
        Value::Number(n) => n
            .as_u64()
            .filter(|v| (1..=TURN_LIMIT_MAX).contains(v))
            .map(|v| Some(TurnLimit::Limited(v))),
        _ => None,
    }
}

/// Decodes an agent task limit: `null`, or an integer 1..64.
fn decode_agent_task_limit(value: &Value) -> Option<Option<u64>> {
    match value {
        Value::Null => Some(None),
        Value::Number(n) => n
            .as_u64()
            .filter(|v| (1..=AGENT_TASK_LIMIT_MAX).contains(v))
            .map(Some),
        _ => None,
    }
}

/// Decodes an agent limit: `null`, or an integer 1..500.
fn decode_agent_limit(value: &Value) -> Option<Option<u64>> {
    match value {
        Value::Null => Some(None),
        Value::Number(n) => n
            .as_u64()
            .filter(|v| (1..=AGENT_LIMIT_MAX).contains(v))
            .map(Some),
        _ => None,
    }
}

/// A Signal home id (`isSignalHomeId`): `^[a-z0-9-]{1,32}$`.
fn is_signal_home_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= SIGNAL_HOME_ID_MAX
        && value
            .chars()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-')
}

/// Decodes a Signal home choice: `null`, or a valid home id.
fn decode_signal_home(value: &Value) -> Option<Option<String>> {
    match value {
        Value::Null => Some(None),
        Value::String(text) if is_signal_home_id(text) => Some(Some(text.clone())),
        _ => None,
    }
}

// ---------------------------------------------------------------------------
// host-turn-limits-v1
// ---------------------------------------------------------------------------

#[derive(Clone, Debug, Default)]
struct TurnLimits {
    turn_limit: Option<TurnLimit>,
    agent_task_limit: Option<u64>,
}

fn load_turn_limits(ctx: &Ctx) -> TurnLimits {
    let doc = settings::load(ctx, SECTION_TURN_LIMITS);
    TurnLimits {
        turn_limit: doc
            .get("turnLimit")
            .and_then(decode_turn_limit)
            .unwrap_or(None),
        agent_task_limit: doc
            .get("agentTaskLimit")
            .and_then(decode_agent_task_limit)
            .unwrap_or(None),
    }
}

fn turn_limits_snapshot(limits: &TurnLimits) -> Value {
    json!({
        "turnLimit": turn_limit_value(&limits.turn_limit),
        "automaticTurnLimit": Value::Null,
        "agentTaskLimit": limits.agent_task_limit,
        "defaultAgentTaskLimit": AGENT_TASK_LIMIT_DEFAULT,
    })
}

/// `POST /v1/admin/host/turn-limits` `{}` -> the snapshot.
pub async fn turn_limits_settings(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(turn_limits_snapshot(&load_turn_limits(ctx)))
}

/// `POST /v1/admin/host/turn-limits/update` `{turnLimit, agentTaskLimit}`
/// (both required) -> the snapshot, and emits `host-turn-limits-changed`.
pub async fn update_turn_limits(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let turn_limit = body
        .get("turnLimit")
        .and_then(decode_turn_limit)
        .ok_or_else(|| invalid_request("invalid turn limit"))?;
    let agent_task_limit = body
        .get("agentTaskLimit")
        .and_then(decode_agent_task_limit)
        .ok_or_else(|| invalid_request("invalid agent task limit"))?;
    let saved = settings::mutate(ctx, SECTION_TURN_LIMITS, |doc| {
        let root = doc.as_object_mut().expect("settings doc is an object");
        root.insert("turnLimit".to_string(), turn_limit_value(&turn_limit));
        root.insert("agentTaskLimit".to_string(), json!(agent_task_limit));
        Ok(())
    })
    .await?;
    let limits = TurnLimits {
        turn_limit: saved
            .get("turnLimit")
            .and_then(decode_turn_limit)
            .unwrap_or(None),
        agent_task_limit: saved
            .get("agentTaskLimit")
            .and_then(decode_agent_task_limit)
            .unwrap_or(None),
    };
    emit_turn_limits_changed(ctx).await;
    Ok(turn_limits_snapshot(&limits))
}

/// Emits `host-turn-limits-changed`. Best-effort: no events channel (tests,
/// local CLI) simply skips the frame.
async fn emit_turn_limits_changed(ctx: &Ctx) {
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(events, json!({"type": "host-turn-limits-changed"})).await;
    }
}

// ---------------------------------------------------------------------------
// host-agent-limit-v1
// ---------------------------------------------------------------------------

fn load_agent_limit(ctx: &Ctx) -> Option<u64> {
    settings::load(ctx, SECTION_AGENT_LIMIT)
        .get("limit")
        .and_then(decode_agent_limit)
        .unwrap_or(None)
}

fn agent_limit_snapshot(limit: Option<u64>, agent_count: usize) -> Value {
    json!({
        "limit": limit,
        "defaultLimit": HOST_AGENT_LIMIT_DEFAULT,
        "agentCount": agent_count,
    })
}

async fn agent_count(ctx: &Ctx) -> usize {
    load_agents(ctx).await.map(|rows| rows.len()).unwrap_or(0)
}

/// `POST /v1/admin/host/agent-limit` `{}` -> the snapshot.
pub async fn agent_limit_settings(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(agent_limit_snapshot(
        load_agent_limit(ctx),
        agent_count(ctx).await,
    ))
}

/// `POST /v1/admin/host/agent-limit/update` `{limit}` (required) -> the snapshot.
pub async fn update_agent_limit(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let limit = body
        .get("limit")
        .and_then(decode_agent_limit)
        .ok_or_else(|| invalid_request("invalid agent limit"))?;
    let saved = settings::mutate(ctx, SECTION_AGENT_LIMIT, |doc| {
        let root = doc.as_object_mut().expect("settings doc is an object");
        root.insert("limit".to_string(), json!(limit));
        Ok(())
    })
    .await?;
    let limit = saved
        .get("limit")
        .and_then(decode_agent_limit)
        .unwrap_or(None);
    Ok(agent_limit_snapshot(limit, agent_count(ctx).await))
}

// ---------------------------------------------------------------------------
// host-signal-home-v1
// ---------------------------------------------------------------------------

fn load_signal_home(ctx: &Ctx) -> Option<String> {
    settings::load(ctx, SECTION_SIGNAL_HOME)
        .get("home")
        .and_then(decode_signal_home)
        .unwrap_or(None)
}

fn signal_home_snapshot(preferred: Option<String>) -> Value {
    json!({
        "preferred": preferred,
        "current": Value::Null,
        "homes": [],
    })
}

/// `POST /v1/admin/host/signal-home` `{}` -> the snapshot.
pub async fn signal_home_settings(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(signal_home_snapshot(load_signal_home(ctx)))
}

/// `POST /v1/admin/host/signal-home/update` `{home}` (required) -> the snapshot.
/// A named home is unknown on this host (it lists no homes), so only
/// `home: null` — clearing the preference — is accepted.
pub async fn update_signal_home(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let home = body
        .get("home")
        .and_then(decode_signal_home)
        .ok_or_else(|| invalid_request("invalid signal home"))?;
    if home.is_some() {
        return Err(RpcError::new(
            "signal_home_unknown",
            "signal home unknown",
            400,
        ));
    }
    let saved = settings::mutate(ctx, SECTION_SIGNAL_HOME, |doc| {
        let root = doc.as_object_mut().expect("settings doc is an object");
        root.insert("home".to_string(), Value::Null);
        Ok(())
    })
    .await?;
    let preferred = saved
        .get("home")
        .and_then(decode_signal_home)
        .unwrap_or(None);
    Ok(signal_home_snapshot(preferred))
}

// ---------------------------------------------------------------------------
// host-update-early-access-v1
// ---------------------------------------------------------------------------

fn load_early_access(ctx: &Ctx) -> bool {
    settings::load(ctx, SECTION_EARLY_ACCESS)
        .get("earlyAccess")
        .and_then(Value::as_bool)
        .unwrap_or(false)
}

fn early_access_snapshot(early_access: bool) -> Value {
    json!({
        "earlyAccess": early_access,
        "stagedRollout": false,
    })
}

/// `POST /v1/admin/host/update/early-access` `{}` -> the snapshot.
pub async fn early_access_read(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(early_access_snapshot(load_early_access(ctx)))
}

/// `POST /v1/admin/host/update/early-access/set` `{earlyAccess}` (required)
/// -> the snapshot.
pub async fn set_early_access(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let early_access = body
        .get("earlyAccess")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("invalid early access"))?;
    let saved = settings::mutate(ctx, SECTION_EARLY_ACCESS, |doc| {
        let root = doc.as_object_mut().expect("settings doc is an object");
        root.insert("earlyAccess".to_string(), json!(early_access));
        Ok(())
    })
    .await?;
    let early_access = saved
        .get("earlyAccess")
        .and_then(Value::as_bool)
        .unwrap_or(false);
    Ok(early_access_snapshot(early_access))
}

// ---------------------------------------------------------------------------
// Event routines (`events-v1`) and webhook tests (`webhook-tests-v1`)
// ---------------------------------------------------------------------------

/// The single answer of the seven `events-v1` routes
/// (`POST /v1/admin/events/status`, `/routines/list`, `/routines/save`,
/// `/routines/delete`, `/routines/test`, `/routines/rotate-secret`,
/// `/v1/admin/events/activity`): 400 `invalid_request`, with the Bun
/// `error.backend.eventsUnavailable` message. The body is never
/// inspected, matching `routeEvents` (the service check comes before
/// `readJson`). No event routine can exist on this host — see the module
/// header — so a 200 with an empty list would claim a store that does
/// not exist. The capability is **not** announced.
pub fn events_unavailable() -> RpcError {
    invalid_request("events are unavailable on this host")
}

/// The single answer of `POST /v1/admin/webhook-tests/send`
/// (`webhook-tests-v1`): 400 `invalid_request`. Sending a test event
/// needs the same events service as `events-v1` (`sendTestEvent` in
/// `routeEvents`), which this host does not have. The capability is
/// **not** announced.
pub fn webhook_test_unavailable() -> RpcError {
    invalid_request("webhook tests are unavailable on this host")
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{
        path::{Path, PathBuf},
        sync::Arc,
    };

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

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("host-admin-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn result_body(frame: &Value) -> &Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    fn error_code(frame: &Value) -> (&Value, &Value) {
        (&frame["error"]["code"], &frame["error"]["status"])
    }

    #[tokio::test]
    async fn turn_limits_default_and_round_trip() {
        let dir = scratch("host-turn-limits");
        let ctx = ctx_for(&dir);

        // Nothing saved yet: null limits, automatic null, default 4.
        let frame = rpc(&ctx, "/v1/admin/host/turn-limits", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({
                "turnLimit": Value::Null,
                "automaticTurnLimit": Value::Null,
                "agentTaskLimit": Value::Null,
                "defaultAgentTaskLimit": 4,
            })
        );

        // Update both limits -> the response and the next read agree.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/turn-limits/update",
            json!({"turnLimit": 10, "agentTaskLimit": 4}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({
                "turnLimit": 10,
                "automaticTurnLimit": Value::Null,
                "agentTaskLimit": 4,
                "defaultAgentTaskLimit": 4,
            })
        );
        let frame = rpc(&ctx, "/v1/admin/host/turn-limits", json!({})).await;
        assert_eq!(result_body(&frame)["turnLimit"], 10);
        assert_eq!(result_body(&frame)["agentTaskLimit"], 4);

        // "unlimited" is a valid turn limit; null clears it again.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/turn-limits/update",
            json!({"turnLimit": "unlimited", "agentTaskLimit": Value::Null}),
        )
        .await;
        assert_eq!(result_body(&frame)["turnLimit"], "unlimited");
        assert_eq!(result_body(&frame)["agentTaskLimit"], Value::Null);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn turn_limits_rejects_malformed_bodies() {
        let dir = scratch("host-turn-limits-400");
        let ctx = ctx_for(&dir);

        for (path, body) in [
            // Missing field on update (both are required).
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": 10}),
            ),
            (
                "/v1/admin/host/turn-limits/update",
                json!({"agentTaskLimit": 4}),
            ),
            // Out of range.
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": 0, "agentTaskLimit": 4}),
            ),
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": 129, "agentTaskLimit": 4}),
            ),
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": 10, "agentTaskLimit": 0}),
            ),
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": 10, "agentTaskLimit": 65}),
            ),
            // Wrong types.
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": "many", "agentTaskLimit": 4}),
            ),
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": 10.5, "agentTaskLimit": 4}),
            ),
            (
                "/v1/admin/host/turn-limits/update",
                json!({"turnLimit": 10, "agentTaskLimit": "four"}),
            ),
        ] {
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{path}: {frame}"
            );
        }

        // Nothing was written by the rejected updates.
        assert_eq!(settings::load(&ctx, SECTION_TURN_LIMITS), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_limit_default_and_round_trip() {
        let dir = scratch("host-agent-limit");
        let ctx = ctx_for(&dir);

        // Nothing saved yet: no limit, default 100, no agents listed.
        let frame = rpc(&ctx, "/v1/admin/host/agent-limit", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"limit": Value::Null, "defaultLimit": 100, "agentCount": 0})
        );

        // Update -> the response and the next read agree.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/agent-limit/update",
            json!({"limit": 50}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"limit": 50, "defaultLimit": 100, "agentCount": 0})
        );
        let frame = rpc(&ctx, "/v1/admin/host/agent-limit", json!({})).await;
        assert_eq!(result_body(&frame)["limit"], 50);

        // Null clears the limit.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/agent-limit/update",
            json!({"limit": Value::Null}),
        )
        .await;
        assert_eq!(result_body(&frame)["limit"], Value::Null);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_limit_rejects_malformed_bodies() {
        let dir = scratch("host-agent-limit-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!({}),
            json!({"limit": 0}),
            json!({"limit": 501}),
            json!({"limit": "fifty"}),
            json!({"limit": 1.5}),
        ] {
            let frame = rpc(&ctx, "/v1/admin/host/agent-limit/update", body).await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{frame}"
            );
        }

        assert_eq!(settings::load(&ctx, SECTION_AGENT_LIMIT), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn signal_home_default_and_clear() {
        let dir = scratch("host-signal-home");
        let ctx = ctx_for(&dir);

        // Nothing saved yet: no preference, no current home, no homes.
        let frame = rpc(&ctx, "/v1/admin/host/signal-home", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"preferred": Value::Null, "current": Value::Null, "homes": []})
        );

        // Clearing an already-empty preference is a no-op 200.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/signal-home/update",
            json!({"home": Value::Null}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"preferred": Value::Null, "current": Value::Null, "homes": []})
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn signal_home_rejects_unknown_and_malformed() {
        let dir = scratch("host-signal-home-400");
        let ctx = ctx_for(&dir);

        for (body, code) in [
            // A named home is unknown: this host lists no homes.
            (json!({"home": "home-1"}), "signal_home_unknown"),
            // Missing home (required).
            (json!({}), "invalid_request"),
            // Bad id format.
            (json!({"home": "Home_1"}), "invalid_request"),
            (json!({"home": ""}), "invalid_request"),
            (json!({"home": 7}), "invalid_request"),
        ] {
            let frame = rpc(&ctx, "/v1/admin/host/signal-home/update", body).await;
            assert_eq!(error_code(&frame).0, &json!(code), "{frame}");
            assert_eq!(error_code(&frame).1, &json!(400), "{frame}");
        }

        assert_eq!(settings::load(&ctx, SECTION_SIGNAL_HOME), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn early_access_default_and_round_trip() {
        let dir = scratch("host-update-early-access");
        let ctx = ctx_for(&dir);

        // Nothing saved yet: off, and this host follows no staged rollout.
        let frame = rpc(&ctx, "/v1/admin/host/update/early-access", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"earlyAccess": false, "stagedRollout": false})
        );

        // Set true -> the response and the next read agree.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/update/early-access/set",
            json!({"earlyAccess": true}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"earlyAccess": true, "stagedRollout": false})
        );
        let frame = rpc(&ctx, "/v1/admin/host/update/early-access", json!({})).await;
        assert_eq!(result_body(&frame)["earlyAccess"], true);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn early_access_rejects_malformed_bodies() {
        let dir = scratch("host-early-access-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!({}),
            json!({"earlyAccess": "yes"}),
            json!({"earlyAccess": 1}),
        ] {
            let frame = rpc(&ctx, "/v1/admin/host/update/early-access/set", body).await;
            assert_eq!(
                error_code(&frame),
                (&json!("invalid_request"), &json!(400)),
                "{frame}"
            );
        }

        assert_eq!(settings::load(&ctx, SECTION_EARLY_ACCESS), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// One test per `events-v1` route: every one is an honest 400,
    /// whatever the body — empty, garbage or a well-formed routine.
    #[tokio::test]
    async fn events_status_is_an_honest_400() {
        let dir = scratch("host-events-status");
        let ctx = ctx_for(&dir);
        for body in [json!({}), json!({"owner": {"kind": "agent", "id": "a1"}})] {
            let frame = rpc(&ctx, "/v1/admin/events/status", body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400, "{frame}");
            assert_eq!(
                frame["error"]["message"], "events are unavailable on this host",
                "{frame}"
            );
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn events_list_routines_is_an_honest_400() {
        let dir = scratch("host-events-list");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/admin/events/routines/list",
            json!({"owner": {"kind": "agent", "id": "a1"}}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn events_save_routine_is_an_honest_400() {
        let dir = scratch("host-events-save");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/admin/events/routines/save",
            json!({
                "owner": {"kind": "agent", "id": "a1"},
                "name": "Ping",
                "instruction": "ping",
                "active": true,
                "timezone": "UTC",
                "trigger": {"kind": "webhook", "eventType": null, "filters": []},
            }),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn events_delete_routine_is_an_honest_400() {
        let dir = scratch("host-events-delete");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/admin/events/routines/delete",
            json!({"id": "r1", "owner": {"kind": "agent", "id": "a1"}}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn events_test_routine_is_an_honest_400() {
        let dir = scratch("host-events-test");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/admin/events/routines/test",
            json!({"id": "r1", "owner": {"kind": "agent", "id": "a1"}}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn events_rotate_secret_is_an_honest_400() {
        let dir = scratch("host-events-rotate");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/admin/events/routines/rotate-secret",
            json!({"id": "r1", "owner": {"kind": "agent", "id": "a1"}}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn events_activity_is_an_honest_400() {
        let dir = scratch("host-events-activity");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/admin/events/activity",
            json!({"owner": {"kind": "agent", "id": "a1"}, "routineId": "r1"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn webhook_test_send_is_an_honest_400() {
        let dir = scratch("host-webhook-test");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/admin/webhook-tests/send",
            json!({"id": "r1", "owner": {"kind": "agent", "id": "a1"}}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(
            frame["error"]["message"], "webhook tests are unavailable on this host",
            "{frame}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }
}
