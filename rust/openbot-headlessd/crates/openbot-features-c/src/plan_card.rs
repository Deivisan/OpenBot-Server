//! Agent plan card settings — `agent-plan-card-v1`
//! (`/v1/admin/agents/plan-card[/update]`). Wire shapes follow
//! `packages/contracts/src/team-protocol/agent-plan-card-v1.ts` and the IPC
//! codec (`packages/contracts/src/ipc-agent-admin.ts`): both routes are POST
//! `adminRoute`s answering the same `{quickAcknowledgement}` snapshot — the
//! *effective* value, i.e. the agent's own setting when it has one, otherwise
//! the host default (`defaults.quickAcknowledgement`, `false` on a fresh
//! install), mirroring `agentQuickAcknowledgementEnabled` in `ipc-agents.ts`.
//!
//! Persistence is the `agents.<id>.own.quickAcknowledgement` key of the agent
//! settings section (`<userData>/settings/agent-settings.json`, written through
//! `settings::mutate` so the read-modify-write is serialised), the same store
//! the `agent-defaults-v1` overview/choice routes (`agent_settings.rs`) edit —
//! so a host-wide default change is visible here and vice versa.
//!
//! Unknown agents are a 404 on both routes (Bun `requireAgent`); a malformed
//! body is a 400 `invalid_request`.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `agent_exists`).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const SECTION: &str = "agent-settings";
const DEFAULT_QUICK_ACKNOWLEDGEMENT: bool = false;
const INVALID: &str = "invalid plan card setting";

/// The `agentId` of a plan card request: required codec identifier (400).
fn required_agent_id(body: &Value) -> Result<String, RpcError> {
    body.get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("agentId is required"))
}

/// Unknown agent is a 404 (the codec route answers only for a listed agent).
async fn require_known_agent(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    if agent_exists(ctx, agent_id).await? {
        Ok(())
    } else {
        Err(RpcError::new("agent_not_found", "agent not found", 404))
    }
}

/// The agent's own `quickAcknowledgement` under `agents.<id>.own` (absent,
/// null or non-boolean values fall through to the host default).
fn own_quick_acknowledgement(doc: &Value, agent_id: &str) -> Option<bool> {
    doc.get("agents")
        .and_then(|agents| agents.get(agent_id))
        .and_then(|agent| agent.get("own"))
        .and_then(|own| own.get("quickAcknowledgement"))
        .and_then(Value::as_bool)
}

fn host_quick_acknowledgement(doc: &Value) -> bool {
    doc.get("defaults")
        .and_then(|defaults| defaults.get("quickAcknowledgement"))
        .and_then(Value::as_bool)
        .unwrap_or(DEFAULT_QUICK_ACKNOWLEDGEMENT)
}

fn snapshot(doc: &Value, agent_id: &str) -> Value {
    json!({
        "quickAcknowledgement": own_quick_acknowledgement(doc, agent_id)
            .unwrap_or_else(|| host_quick_acknowledgement(doc)),
    })
}

/// Set `agents.<id>.own.quickAcknowledgement`, creating the path in place.
fn set_own_quick_acknowledgement(doc: &mut Value, agent_id: &str, value: bool) {
    // Every level is ensured an object before descending; a level that
    // still is not one (impossible after the ensure) stops the write
    // instead of panicking the daemon.
    let Some(root) = doc.as_object_mut() else {
        return;
    };
    let agents = root
        .entry("agents".to_string())
        .or_insert_with(|| json!({}));
    if !agents.is_object() {
        *agents = json!({});
    }
    let Some(agents) = agents.as_object_mut() else {
        return;
    };
    let agent = agents
        .entry(agent_id.to_string())
        .or_insert_with(|| json!({}));
    if !agent.is_object() {
        *agent = json!({});
    }
    let Some(agent) = agent.as_object_mut() else {
        return;
    };
    let own = agent.entry("own".to_string()).or_insert_with(|| json!({}));
    if !own.is_object() {
        *own = json!({});
    }
    if let Some(own) = own.as_object_mut() {
        own.insert("quickAcknowledgement".to_string(), json!(value));
    }
}

// ---------------------------------------------------------------------------
// agent-plan-card-v1: /v1/admin/agents/plan-card[/update]
// ---------------------------------------------------------------------------

pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    require_known_agent(ctx, &agent_id).await?;
    Ok(snapshot(&settings::load(ctx, SECTION), &agent_id))
}

pub async fn update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    // The codec requires the boolean (no default, no omission): 400 first,
    // like Bun parsing the input before `requireAgent`.
    let quick_acknowledgement = body
        .get("quickAcknowledgement")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request(INVALID))?;
    require_known_agent(ctx, &agent_id).await?;
    let doc = settings::mutate(ctx, SECTION, |doc| {
        set_own_quick_acknowledgement(doc, &agent_id, quick_acknowledgement);
        Ok(())
    })
    .await?;
    Ok(snapshot(&doc, &agent_id))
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

    /// One listed agent (`agent-1`) so the 404 path has a known counterpart.
    fn fixture_db(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
             '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);",
        )
        .expect("plan card fixture");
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
            "requestId": format!("plan-card-{}", new_uuid()),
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
    async fn plan_card_reads_default_and_round_trips_update() {
        let dir = scratch("plan-card");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Nothing saved yet: the contract default (false) and nothing else.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/plan-card",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"quickAcknowledgement": false})
        );

        // Update true -> the response and the next read both say true.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/plan-card/update",
            json!({"agentId": "agent-1", "quickAcknowledgement": true}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"quickAcknowledgement": true})
        );
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/plan-card",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"quickAcknowledgement": true})
        );

        // And it lands in the shared agent settings section (own value).
        let stored = settings::load(&ctx, SECTION);
        assert_eq!(
            stored["agents"]["agent-1"]["own"]["quickAcknowledgement"],
            true
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn plan_card_unknown_agent_is_404() {
        let dir = scratch("plan-card-404");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/plan-card",
            json!({"agentId": "ghost"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/plan-card/update",
            json!({"agentId": "ghost", "quickAcknowledgement": true}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn plan_card_rejects_malformed_bodies() {
        let dir = scratch("plan-card-400");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            // Missing/invalid agentId on both routes.
            ("/v1/admin/agents/plan-card", json!({})),
            ("/v1/admin/agents/plan-card", json!({"agentId": ""})),
            (
                "/v1/admin/agents/plan-card/update",
                json!({"agentId": "agent-1"}),
            ),
            // The boolean is required, not coercible.
            (
                "/v1/admin/agents/plan-card/update",
                json!({"agentId": "agent-1", "quickAcknowledgement": "yes"}),
            ),
            (
                "/v1/admin/agents/plan-card/update",
                json!({"agentId": "agent-1", "quickAcknowledgement": null}),
            ),
        ] {
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{path}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
        }

        // Nothing was written by the rejected updates.
        assert_eq!(settings::load(&ctx, SECTION), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
