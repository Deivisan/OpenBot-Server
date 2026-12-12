//! Round-3 real capabilities (decisions R3-A1–R3-A5, `decisions-round3.md`):
//! the five zero-served capabilities that port with a real implementation
//! instead of an honest 400.
//!
//! - `browsing-memory-v1` (`POST /v1/admin/host/browsing-memory[/update]`):
//!   the `{enabled}` preference, default `false`, in the `browsing-memory`
//!   settings section. Bun: `route-browsing-memory.ts` over
//!   `BrowsingMemoryPreferenceStore` (`openbot-browsing-memory-v1.json`,
//!   `{version: 1, enabled}`); the Rust host keeps the same flag in the
//!   settings-per-section store instead of a second file layout.
//! - `memory-review-v1` (`POST /v1/admin/host/memory-review[/update]`):
//!   `{interval, choices}`; the interval is one of `[0, 10, 20, 40]`
//!   (`MEMORY_REVIEW_INTERVALS` in `ipc-agent-memories.ts`), default `20`,
//!   and `choices` is always the fixed list. The scheduler that consumes
//!   the interval lives in the Bun `AgentService`, not in the route, so
//!   there is nothing else to port here.
//! - `claude-user-setup-v1` (`POST /v1/admin/host/claude-user-setup[/update]`):
//!   the `{enabled}` preference, default `false`, in the `claude-user-setup`
//!   settings section. Bun: `route-claude-user-setup.ts` over
//!   `createClaudeUserSetupPreferenceStore` + `claudeUserSetupControl`,
//!   whose change callback only re-emits the agent-service status
//!   (`notifyProviderSettingsChanged`); there is no wire event to emit,
//!   so the set only persists. The setup flow itself belongs to the
//!   desktop client, not to the route.
//! - `shared-tables-v1` (`POST /v1/admin/shared-tables/list|delete`):
//!   `list` answers the true empty (`[]`) and `delete` answers 409 —
//!   exactly what the Bun `AgentService` does with no tables producer
//!   (`listTables` succeeds `[]`; `deleteTable` fails with
//!   `error.backend.sharedDataUnavailable`, which the route maps to 409).
//!   No table is ever invented.
//! - `feedback-withdraw-v1` (`POST /v1/feedback/withdraw`): an unknown
//!   or hidden agent is 404 and a message with no feedback card answers
//!   `{status: "notFound"}` — the exact contract shape
//!   (`feedback-withdraw-v1.ts`). The host never archives feedback, so
//!   no message can carry a card here and `notFound` is the true answer.
//!   The `withdrawn` branch stays out: it needs a feedback sender the
//!   host does not have.
//!
//! All five capabilities are announced: every route of each codec is
//! served. Shapes confirmed against `packages/contracts` (fork pin):
//! `browsing-memory-v1.ts`, `memory-review-v1.ts`,
//! `claude-user-setup-v1.ts`, `shared-tables-v1.ts`,
//! `feedback-withdraw-v1.ts`.
//!
//! Declared in `openbot-features-c` (`lib.rs:35`) and imported into
//! `rpc` with `use openbot_features_c::round3_real_caps` (`rpc.rs:145`),
//! so it can reuse the dispatch helpers (`Ctx`, `RpcError`,
//! `invalid_request`, `agent_exists`).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const BROWSING_MEMORY_SECTION: &str = "browsing-memory";
const MEMORY_REVIEW_SECTION: &str = "memory-review";
const CLAUDE_USER_SETUP_SECTION: &str = "claude-user-setup";

/// The fixed review intervals (`MEMORY_REVIEW_INTERVALS` in the Bun
/// `ipc-agent-memories.ts`); the default is `20`.
const MEMORY_REVIEW_INTERVALS: [u64; 4] = [0, 10, 20, 40];
const DEFAULT_MEMORY_REVIEW_INTERVAL: u64 = 20;

/// A shared-table name is at most 64 UTF-16 units, like the Bun
/// `INPUT_LIMITS.sharedTableName`.
const SHARED_TABLE_NAME_LIMIT: usize = 64;

/// The `{enabled}` snapshot of a boolean settings section, falling back
/// to `default` when nothing (or nothing valid) is stored.
fn enabled_snapshot(ctx: &Ctx, section: &str, default: bool) -> Value {
    let enabled = settings::load(ctx, section)
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or(default);
    json!({"enabled": enabled})
}

/// Store `{enabled: bool}` in a section and echo the snapshot. A
/// non-boolean `enabled` is a 400, like the other settings updates.
async fn set_enabled(
    ctx: &Ctx,
    section: &str,
    body: &Value,
    what: &str,
) -> Result<Value, RpcError> {
    let enabled = body
        .get("enabled")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request(&format!("{what} enabled is invalid")))?;
    let saved = settings::mutate(ctx, section, move |doc| {
        doc.as_object_mut()
            .ok_or_else(|| RpcError::host_error("settings unavailable"))?
            .insert("enabled".to_string(), json!(enabled));
        Ok(())
    })
    .await?;
    let enabled = saved
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or(false);
    Ok(json!({"enabled": enabled}))
}

// ---------------------------------------------------------------------------
// browsing-memory-v1
// ---------------------------------------------------------------------------

/// `POST /v1/admin/host/browsing-memory`: the `{enabled}` snapshot,
/// default `false` (the Bun `DEFAULT_BROWSING_MEMORY_PREFERENCE`).
pub async fn browsing_memory(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(enabled_snapshot(ctx, BROWSING_MEMORY_SECTION, false))
}

/// `POST /v1/admin/host/browsing-memory/update`: store `{enabled: bool}`
/// and echo the snapshot.
pub async fn browsing_memory_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    set_enabled(ctx, BROWSING_MEMORY_SECTION, body, "browsing memory").await
}

// ---------------------------------------------------------------------------
// memory-review-v1
// ---------------------------------------------------------------------------

/// The `{interval, choices}` snapshot, defaulting to interval `20`.
fn memory_review_snapshot(ctx: &Ctx) -> Value {
    let interval = settings::load(ctx, MEMORY_REVIEW_SECTION)
        .get("interval")
        .and_then(Value::as_u64)
        .filter(|interval| MEMORY_REVIEW_INTERVALS.contains(interval))
        .unwrap_or(DEFAULT_MEMORY_REVIEW_INTERVAL);
    json!({"interval": interval, "choices": MEMORY_REVIEW_INTERVALS})
}

/// `POST /v1/admin/host/memory-review`: the `{interval, choices}`
/// snapshot.
pub async fn memory_review(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(memory_review_snapshot(ctx))
}

/// A JSON number that is a safe integer in the Bun sense
/// (`Number.isSafeInteger`), including integral floats such as `20.0` —
/// `Value::as_u64` rejects those, the Bun codec accepts them.
fn as_safe_u64(value: &Value) -> Option<u64> {
    if let Some(n) = value.as_u64() {
        return Some(n);
    }
    let f = value.as_f64()?;
    if f.is_finite() && f.fract() == 0.0 && (0.0..=9_007_199_254_740_991.0).contains(&f) {
        Some(f as u64)
    } else {
        None
    }
}

/// `POST /v1/admin/host/memory-review/update`: store a valid interval
/// (one of `[0, 10, 20, 40]`, anything else is a 400 like the Bun
/// `isMemoryReviewInterval` check) and echo the snapshot. Integral
/// floats (`20.0`) count as their integer, like the Bun codec.
pub async fn memory_review_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let interval = body
        .get("interval")
        .and_then(as_safe_u64)
        .filter(|interval| MEMORY_REVIEW_INTERVALS.contains(interval))
        .ok_or_else(|| invalid_request("memory review interval is invalid"))?;
    let saved = settings::mutate(ctx, MEMORY_REVIEW_SECTION, move |doc| {
        doc.as_object_mut()
            .ok_or_else(|| RpcError::host_error("settings unavailable"))?
            .insert("interval".to_string(), json!(interval));
        Ok(())
    })
    .await?;
    let interval = saved
        .get("interval")
        .and_then(Value::as_u64)
        .filter(|interval| MEMORY_REVIEW_INTERVALS.contains(interval))
        .unwrap_or(DEFAULT_MEMORY_REVIEW_INTERVAL);
    Ok(json!({"interval": interval, "choices": MEMORY_REVIEW_INTERVALS}))
}

// ---------------------------------------------------------------------------
// claude-user-setup-v1
// ---------------------------------------------------------------------------

/// `POST /v1/admin/host/claude-user-setup`: the `{enabled}` snapshot,
/// default `false` (the Bun `DEFAULT_CLAUDE_USER_SETUP`).
pub async fn claude_user_setup(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(enabled_snapshot(ctx, CLAUDE_USER_SETUP_SECTION, false))
}

/// `POST /v1/admin/host/claude-user-setup/update`: store `{enabled: bool}`
/// and echo the snapshot. The Bun update coerces any non-`true` body to
/// `false` (`body.enabled === true`); this host rejects a non-boolean
/// instead, like every other settings update — the codec requires a
/// boolean, so a coercion would only hide a broken client.
pub async fn claude_user_setup_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    set_enabled(ctx, CLAUDE_USER_SETUP_SECTION, body, "claude user setup").await
}

// ---------------------------------------------------------------------------
// shared-tables-v1
// ---------------------------------------------------------------------------

/// `POST /v1/admin/shared-tables/list`: the true empty — this host has
/// no tables producer, so there are no shared tables to list. The body
/// is the codec's `empty`; any JSON is accepted, like the Bun route
/// (which reads the body and lists regardless).
pub async fn shared_tables_list(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(json!([]))
}

/// No shared table can ever exist on this host, so a delete can never
/// succeed — the Bun `deleteTable` failure (`Shared data is
/// unavailable.`) mapped to 409 by `route-shared-tables.ts`.
fn shared_tables_unavailable() -> RpcError {
    RpcError::new("shared_data_unavailable", "shared data is unavailable", 409)
}

/// `POST /v1/admin/shared-tables/delete`: the name is validated like the
/// Bun (`isDeleteSharedTableInput`, 400 on a malformed name) and the
/// delete itself is always a 409 — there is no table to delete.
pub async fn shared_tables_delete(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    match body.get("name").and_then(Value::as_str) {
        Some(name) if !name.is_empty() && utf16_len_ok(name, SHARED_TABLE_NAME_LIMIT) => {}
        _ => return Err(invalid_request("shared table name is invalid")),
    }
    Err(shared_tables_unavailable())
}

// ---------------------------------------------------------------------------
// feedback-withdraw-v1
// ---------------------------------------------------------------------------

/// A codec identifier for feedback-withdraw: the Bun codec accepts any
/// non-empty string up to 128 UTF-16 units, with no charset restriction
/// — so this deliberately does NOT use the global `is_identifier`. That
/// helper guards path construction in `files.rs`, where widening it
/// would be a traversal risk.
const CODEC_ID_LIMIT: usize = 128;

fn is_codec_id(id: &str) -> bool {
    !id.is_empty() && utf16_len_ok(id, CODEC_ID_LIMIT)
}

/// The `agentId` of a feedback-withdraw request: required codec
/// identifier (400), like the Bun `parseWithdrawFeedback`.
fn required_agent_id(body: &Value) -> Result<String, RpcError> {
    body.get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_codec_id(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("agentId is required"))
}

/// The `messageId` of a feedback-withdraw request: required codec
/// identifier (400).
fn required_message_id(body: &Value) -> Result<String, RpcError> {
    body.get("messageId")
        .and_then(Value::as_str)
        .filter(|id| is_codec_id(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("messageId is required"))
}

/// A hidden or unknown agent answers the same 404: the Bun route treats
/// both the same way (`hiddenAgentIds.has(input.agentId) ||
/// !listAgents()…` before `requireOwner`).
fn agent_not_found() -> RpcError {
    RpcError::new("agent_not_found", "agent not found", 404)
}

/// Whether the agent is hidden: `hiddenAgents` in the UI state file,
/// the same source `route_hidden_set` / `agent-hidden-v1` writes. A
/// missing or corrupt file reads as no hidden agent, like everywhere
/// else the UI state is loaded.
fn is_hidden_agent(ctx: &Ctx, agent_id: &str) -> bool {
    load_ui_state(ctx)
        .get("hiddenAgents")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .any(|entry| entry.get("agentId").and_then(Value::as_str) == Some(agent_id))
        })
        .unwrap_or(false)
}

/// Unknown agent is a 404 (the Bun `route-feedback-withdraw.ts` checks
/// the agent list before anything else).
async fn require_known_agent(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    if agent_exists(ctx, agent_id).await? {
        Ok(())
    } else {
        Err(agent_not_found())
    }
}

/// `POST /v1/feedback/withdraw` `{agentId, messageId}`: the host never
/// archives feedback, so no message carries a feedback card and the
/// true answer is always `{status: "notFound"}` — the Bun
/// `FeedbackWithdrawal.withdrawCard` returns exactly this when the
/// target message has no `feedbackSentIssue`.
pub async fn feedback_withdraw(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let _message_id = required_message_id(body)?;
    // A hidden agent is indistinguishable from an unknown one here.
    if is_hidden_agent(ctx, &agent_id) {
        return Err(agent_not_found());
    }
    require_known_agent(ctx, &agent_id).await?;
    Ok(json!({"status": "notFound"}))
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
            "requestId": format!("round3-real-caps-{}", new_uuid()),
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

    fn assert_invalid(frame: &Value) {
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
    }

    fn sqlite(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        if let Err(err) = conn.execute_batch(sql) {
            panic!("fixture seed failed for {sql}: {err}");
        }
    }

    /// One known agent, so the store-backed routes have something real to
    /// resolve against.
    fn store_fixture(dir: &Path) {
        sqlite(
            dir,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT, updated_at TEXT, agent_json TEXT, sort_order INTEGER); \
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-05T10:00:00.000Z','{\\\"id\\\":\\\"agent-1\\\",\\\"threadId\\\":\\\"t-1\\\"}',1);",
        );
    }

    #[tokio::test]
    async fn browsing_memory_defaults_to_disabled_and_round_trips() {
        let dir = scratch("round3-browsing-memory");
        let ctx = ctx_for(&dir);

        // Fresh install: disabled (the Bun default).
        let frame = rpc(&ctx, "/v1/admin/host/browsing-memory", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"enabled": false}));

        // Enable; the update echoes the snapshot and the read follows.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/browsing-memory/update",
            json!({"enabled": true}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"enabled": true}));
        let frame = rpc(&ctx, "/v1/admin/host/browsing-memory", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"enabled": true}));
        assert_eq!(
            settings::load(&ctx, BROWSING_MEMORY_SECTION),
            json!({"enabled": true})
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn browsing_memory_update_rejects_bad_values() {
        let dir = scratch("round3-browsing-memory-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({}),
            json!({"enabled": "yes"}),
            json!({"enabled": 1}),
            json!({"enabled": null}),
        ] {
            let frame = rpc(&ctx, "/v1/admin/host/browsing-memory/update", body.clone()).await;
            assert_invalid(&frame);
        }
        // Nothing stored: the read still answers the default.
        let frame = rpc(&ctx, "/v1/admin/host/browsing-memory", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"enabled": false}));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn memory_review_defaults_to_20_with_fixed_choices_and_round_trips() {
        let dir = scratch("round3-memory-review");
        let ctx = ctx_for(&dir);

        // Fresh install: interval 20, choices always the fixed list.
        let frame = rpc(&ctx, "/v1/admin/host/memory-review", json!({})).await;
        assert_eq!(
            result_body(&frame),
            &json!({"interval": 20, "choices": [0, 10, 20, 40]})
        );

        // Set 10; the update echoes the snapshot and the read follows.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/memory-review/update",
            json!({"interval": 10}),
        )
        .await;
        assert_eq!(
            result_body(&frame),
            &json!({"interval": 10, "choices": [0, 10, 20, 40]})
        );
        let frame = rpc(&ctx, "/v1/admin/host/memory-review", json!({})).await;
        assert_eq!(
            result_body(&frame),
            &json!({"interval": 10, "choices": [0, 10, 20, 40]})
        );
        assert_eq!(
            settings::load(&ctx, MEMORY_REVIEW_SECTION),
            json!({"interval": 10})
        );

        // 0 disables the review; it is a valid interval too.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/memory-review/update",
            json!({"interval": 0}),
        )
        .await;
        assert_eq!(
            result_body(&frame),
            &json!({"interval": 0, "choices": [0, 10, 20, 40]})
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn memory_review_update_rejects_bad_intervals() {
        let dir = scratch("round3-memory-review-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({}),
            json!({"interval": 5}),
            json!({"interval": 15}),
            json!({"interval": 30}),
            json!({"interval": -10}),
            json!({"interval": 20.5}),
            json!({"interval": "20"}),
            json!({"interval": null}),
        ] {
            let frame = rpc(&ctx, "/v1/admin/host/memory-review/update", body.clone()).await;
            assert_invalid(&frame);
        }
        // Nothing stored: the read still answers the default.
        let frame = rpc(&ctx, "/v1/admin/host/memory-review", json!({})).await;
        assert_eq!(
            result_body(&frame),
            &json!({"interval": 20, "choices": [0, 10, 20, 40]})
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn memory_review_update_accepts_integral_floats() {
        let dir = scratch("round3-memory-review-float");
        let ctx = ctx_for(&dir);

        // `20.0` is a safe integer for the Bun codec, so it stores 20;
        // `10.0` likewise.
        for (input, expected) in [(20.0, 20), (10.0, 10)] {
            let frame = rpc(
                &ctx,
                "/v1/admin/host/memory-review/update",
                json!({"interval": input}),
            )
            .await;
            assert_eq!(
                result_body(&frame),
                &json!({"interval": expected, "choices": [0, 10, 20, 40]}),
                "interval {input} should store {expected}"
            );
        }
        assert_eq!(
            settings::load(&ctx, MEMORY_REVIEW_SECTION),
            json!({"interval": 10})
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn claude_user_setup_defaults_to_disabled_and_round_trips() {
        let dir = scratch("round3-claude-user-setup");
        let ctx = ctx_for(&dir);

        // Fresh install: disabled (the Bun default).
        let frame = rpc(&ctx, "/v1/admin/host/claude-user-setup", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"enabled": false}));

        // Enable; the update echoes the snapshot and the read follows.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/claude-user-setup/update",
            json!({"enabled": true}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"enabled": true}));
        let frame = rpc(&ctx, "/v1/admin/host/claude-user-setup", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"enabled": true}));
        assert_eq!(
            settings::load(&ctx, CLAUDE_USER_SETUP_SECTION),
            json!({"enabled": true})
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn claude_user_setup_update_rejects_bad_values() {
        let dir = scratch("round3-claude-user-setup-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({}),
            json!({"enabled": "yes"}),
            json!({"enabled": 1}),
            json!({"enabled": null}),
        ] {
            let frame = rpc(
                &ctx,
                "/v1/admin/host/claude-user-setup/update",
                body.clone(),
            )
            .await;
            assert_invalid(&frame);
        }
        // Nothing stored: the read still answers the default.
        let frame = rpc(&ctx, "/v1/admin/host/claude-user-setup", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"enabled": false}));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn shared_tables_list_is_empty_and_delete_is_409() {
        let dir = scratch("round3-shared-tables");
        let ctx = ctx_for(&dir);

        // No tables producer: the list is the true empty.
        let frame = rpc(&ctx, "/v1/admin/shared-tables/list", json!({})).await;
        assert_eq!(result_body(&frame), &json!([]));

        // And a delete can never succeed: 409, never a 200.
        let frame = rpc(
            &ctx,
            "/v1/admin/shared-tables/delete",
            json!({"name": "notes"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "shared_data_unavailable", "{frame}");
        assert_eq!(frame["error"]["status"], 409, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn shared_tables_delete_rejects_bad_names() {
        let dir = scratch("round3-shared-tables-400");
        let ctx = ctx_for(&dir);

        for body in [
            json!(null),
            json!([]),
            json!("x"),
            json!(7),
            json!({}),
            json!({"name": ""}),
            json!({"name": 7}),
            json!({"name": null}),
            json!({"name": "x".repeat(65)}),
        ] {
            let frame = rpc(&ctx, "/v1/admin/shared-tables/delete", body.clone()).await;
            assert_invalid(&frame);
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn shared_tables_delete_boundary_lengths() {
        let dir = scratch("round3-shared-tables-boundary");
        let ctx = ctx_for(&dir);

        // Exactly 64 UTF-16 units: a valid name, so the delete runs and
        // answers 409 (no table can exist).
        let frame = rpc(
            &ctx,
            "/v1/admin/shared-tables/delete",
            json!({"name": "x".repeat(64)}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "shared_data_unavailable", "{frame}");
        assert_eq!(frame["error"]["status"], 409, "{frame}");

        // 32 astral-plane chars are exactly 64 UTF-16 units too: valid.
        let frame = rpc(
            &ctx,
            "/v1/admin/shared-tables/delete",
            json!({"name": "😀".repeat(32)}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "shared_data_unavailable", "{frame}");
        assert_eq!(frame["error"]["status"], 409, "{frame}");

        // 40 astral-plane chars are 80 UTF-16 units: over the limit, 400
        // — a char count would have said 40 and let it through.
        let frame = rpc(
            &ctx,
            "/v1/admin/shared-tables/delete",
            json!({"name": "😀".repeat(40)}),
        )
        .await;
        assert_invalid(&frame);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn feedback_withdraw_not_found_for_known_agent_and_404_for_unknown() {
        let dir = scratch("round3-feedback-withdraw");
        store_fixture(&dir);
        let ctx = ctx_for(&dir);

        // A known agent with a message that carries no feedback card:
        // the exact contract shape, `{status: "notFound"}`.
        let frame = rpc(
            &ctx,
            "/v1/feedback/withdraw",
            json!({"agentId": "agent-1", "messageId": "msg-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"status": "notFound"}));

        // Unknown agent is 404; malformed bodies are 400 and never
        // reach the agent check.
        let frame = rpc(
            &ctx,
            "/v1/feedback/withdraw",
            json!({"agentId": "agent-nope", "messageId": "msg-1"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        for body in [
            json!({}),
            json!({"agentId": "agent-1"}),
            json!({"messageId": "msg-1"}),
            json!({"agentId": "", "messageId": "msg-1"}),
            json!({"agentId": "agent-1", "messageId": ""}),
            json!({"agentId": 7, "messageId": "msg-1"}),
        ] {
            let frame = rpc(&ctx, "/v1/feedback/withdraw", body.clone()).await;
            assert_invalid(&frame);
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn feedback_withdraw_404_for_hidden_agent() {
        let dir = scratch("round3-feedback-withdraw-hidden");
        store_fixture(&dir);
        // `agent-1` is a known agent, but hidden — the same UI state file
        // `route_hidden_set` writes.
        std::fs::write(
            dir.join("openbot-rust-ui-state.json"),
            json!({"hiddenAgents": [{"agentId": "agent-1", "hiddenAt": "2026-01-05T10:00:00.000Z"}]})
                .to_string(),
        )
        .expect("seed ui state");
        let ctx = ctx_for(&dir);

        // Hidden reads exactly like unknown: 404, never `notFound`.
        let frame = rpc(
            &ctx,
            "/v1/feedback/withdraw",
            json!({"agentId": "agent-1", "messageId": "msg-1"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn feedback_withdraw_accepts_any_non_empty_codec_id() {
        let dir = scratch("round3-feedback-withdraw-codec-id");
        store_fixture(&dir);
        // An agent id the old `is_identifier` check would have rejected:
        // dots, a slash and a non-ASCII char are all fine for the Bun
        // codec (any non-empty string up to 128 UTF-16 units).
        sqlite(
            &dir,
            "INSERT INTO projection_agents VALUES ('agent.1/x_ü','t-2','opencode/x',\
             '2026-01-05T10:00:00.000Z','{\\\"id\\\":\\\"agent.1/x_ü\\\",\\\"threadId\\\":\\\"t-2\\\"}',2);",
        );
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/feedback/withdraw",
            json!({"agentId": "agent.1/x_ü", "messageId": "msg.1/ü"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"status": "notFound"}));

        let _ = std::fs::remove_dir_all(&dir);
    }
}
