//! Chat colors — `chat-colors-v1`. Wire shapes follow the codec in
//! `packages/contracts/src/team-protocol/chat-colors-v1.ts` and the Bun
//! route (`src/main/team-api/route-chat-colors.ts`): `ChatColorsSnapshot`
//! `{agents: [{agentId, color}], members: [{memberId, color}]}` with
//! `#rrggbb` lowercase hex colors.
//!
//! Both routes are POST `adminRoute`s in the codec
//! (`/v1/chat-colors` read, `/v1/chat-colors/set`), so the read also
//! answers to GET for plain clients.
//!
//! Persistence is one own section (`<userData>/settings/chat-colors.json`,
//! written through `settings.rs`):
//! `{"agents": {"<agentId>": "#rrggbb"}}`. The agent list itself stays in
//! the projection (`projection_agents`), so the snapshot is the stored
//! colors intersected with the agents this host actually lists — a color
//! left behind by a removed agent is never served again. Team members do
//! not exist on this headless host (no member registry), so `members` is
//! always the honest empty list.
//!
//! Semantics mirror the Bun route:
//! * the set body is exactly `{agentId, color}`; extra keys, a missing
//!   field, a malformed identifier or anything but `#rrggbb` / `null` is a
//!   400 `invalid_request`;
//! * `color: null` clears the agent's entry;
//! * an agent the host does not list is a 404 `agent_not_found`;
//! * a successful write emits the codec's `chat-colors-changed` event with
//!   the fresh snapshot (best-effort: no subscriber is fine).
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod chat_colors` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `emit_event`,
//! `load_agents`, ...).

use openbot_core::settings;
use openbot_core::threads::require_agent;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const SECTION: &str = "chat-colors";
/// `list(..., 1000)` limit of the codec's `agents` list.
const MAX_COLORS: usize = 1_000;

/// `#rrggbb` lowercase hex — exactly the codec's `COLOR_PATTERN`.
fn valid_color(value: &str) -> bool {
    match value.strip_prefix('#') {
        Some(hex) => {
            hex.len() == 6
                && hex
                    .bytes()
                    .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
        }
        None => false,
    }
}

fn store(ctx: &Ctx) -> Value {
    settings::load(ctx, SECTION)
}

/// The stored (and still valid) color of one agent.
fn stored_color<'a>(doc: &'a Value, agent_id: &str) -> Option<&'a str> {
    doc.get("agents")?
        .get(agent_id)?
        .as_str()
        .filter(|color| valid_color(color))
}

/// Snapshot over the agents the caller listed: their stored colors, in the
/// projection's order, capped at the codec limit.
fn snapshot(doc: &Value, agent_ids: &[String]) -> Value {
    let mut agents = Vec::new();
    for agent_id in agent_ids.iter().take(MAX_COLORS) {
        if let Some(color) = stored_color(doc, agent_id) {
            agents.push(json!({"agentId": agent_id, "color": color}));
        }
    }
    json!({"agents": agents, "members": []})
}

/// `POST|GET /v1/chat-colors`: the colors of the agents this host lists.
pub async fn read(ctx: &Ctx) -> Result<Value, RpcError> {
    let agent_ids: Vec<String> = load_agents(ctx)
        .await?
        .into_iter()
        .map(|row| row.id)
        .collect();
    Ok(snapshot(&store(ctx), &agent_ids))
}

/// Strict codec parse for the set body: exactly `agentId` (identifier) and
/// `color` (`#rrggbb` or `null` to clear). Mirrors `exact([...], fields(...))`,
/// so a missing key is as invalid as an unknown one.
fn parse_set_body(body: &Value) -> Result<(String, Option<String>), RpcError> {
    let object = body
        .as_object()
        .ok_or_else(|| invalid_request("invalid chat color request"))?;
    if object.keys().any(|key| key != "agentId" && key != "color") {
        return Err(invalid_request("invalid chat color request"));
    }
    let agent_id = object
        .get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("agentId is required"))?;
    let color = match object.get("color") {
        Some(Value::Null) => None,
        Some(Value::String(color)) if valid_color(color) => Some(color.clone()),
        _ => return Err(invalid_request("invalid chat color")),
    };
    Ok((agent_id.to_string(), color))
}

/// Emits `chat-colors-changed` with the fresh snapshot. Best-effort: no
/// events channel (tests, local CLI) simply skips the frame.
async fn emit_changed(ctx: &Ctx, snapshot: &Value) {
    if let Some(events) = ctx.events.as_ref() {
        let payload = json!({
            "type": "chat-colors-changed",
            "agents": snapshot["agents"],
            "members": snapshot["members"],
        });
        let _ = emit_event(events, payload).await;
    }
}

/// `POST /v1/chat-colors/set` `{agentId, color}` -> fresh snapshot. An agent
/// the host does not list is a 404 `agent_not_found`; `color: null` clears
/// the entry.
pub async fn set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let (agent_id, color) = parse_set_body(body)?;
    require_agent(ctx, &agent_id).await?;
    settings::mutate(ctx, SECTION, |doc| {
        let root = doc
            .as_object_mut()
            .ok_or_else(|| invalid_request("invalid chat color request"))?;
        let colors = root
            .entry("agents".to_string())
            .or_insert_with(|| json!({}));
        if !colors.is_object() {
            *colors = json!({});
        }
        let colors = colors.as_object_mut().expect("chat colors is an object");
        match color {
            Some(color) => {
                if !colors.contains_key(&agent_id) && colors.len() >= MAX_COLORS {
                    return Err(invalid_request("chat colors limit reached"));
                }
                colors.insert(agent_id.clone(), json!(color));
            }
            None => {
                colors.remove(&agent_id);
            }
        }
        Ok(())
    })
    .await?;
    let snapshot = read(ctx).await?;
    emit_changed(ctx, &snapshot).await;
    Ok(snapshot)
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

    /// The agent projection `require_agent`/`load_agents` read, with two
    /// known chats.
    fn agent_fixture_db(dir: &Path) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
                 '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);\
                 INSERT INTO projection_agents VALUES ('agent-2','t-2','opencode/x',\
                 '2026-01-03T00:00:01.000Z',1,'{\"id\":\"agent-2\",\"threadId\":\"t-2\"}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "agent fixture");
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("chat-colors-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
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

    fn assert_invalid(frame: &Value) {
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
    }

    #[tokio::test]
    async fn read_is_empty_by_default() {
        let dir = scratch("chat-colors-empty");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "POST", "/v1/chat-colors", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"agents": [], "members": []})
        );
        // The read also answers to GET.
        let frame = rpc(&ctx, "GET", "/v1/chat-colors", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"agents": [], "members": []})
        );
        // Nothing was written by a read.
        assert!(!dir.join("settings/chat-colors.json").exists());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn set_then_read_round_trips_and_null_clears() {
        let dir = scratch("chat-colors-set");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "POST",
            "/v1/chat-colors/set",
            json!({"agentId": "agent-1", "color": "#a1b2c3"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"agents": [{"agentId": "agent-1", "color": "#a1b2c3"}], "members": []})
        );

        // Another chat keeps its own color.
        rpc(
            &ctx,
            "POST",
            "/v1/chat-colors/set",
            json!({"agentId": "agent-2", "color": "#00ff10"}),
        )
        .await;
        let frame = rpc(&ctx, "POST", "/v1/chat-colors", json!({})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["agents"].as_array().map(Vec::len), Some(2), "{frame}");
        assert_eq!(
            body["agents"][0],
            json!({"agentId": "agent-1", "color": "#a1b2c3"})
        );
        assert_eq!(
            body["agents"][1],
            json!({"agentId": "agent-2", "color": "#00ff10"})
        );

        // Null clears just that chat.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/chat-colors/set",
            json!({"agentId": "agent-1", "color": null}),
        )
        .await;
        assert_eq!(
            result_body(&frame)["agents"],
            json!([{"agentId": "agent-2", "color": "#00ff10"}])
        );
        let frame = rpc(&ctx, "POST", "/v1/chat-colors", json!({})).await;
        assert_eq!(
            result_body(&frame)["agents"],
            json!([{"agentId": "agent-2", "color": "#00ff10"}])
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn unknown_chat_is_404_and_validation_is_400() {
        let dir = scratch("chat-colors-errors");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Unknown chat: honest 404, nothing stored.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/chat-colors/set",
            json!({"agentId": "agent-missing", "color": "#a1b2c3"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert!(!dir.join("settings/chat-colors.json").exists());

        // Bad bodies: 400 invalid_request.
        for body in [
            json!({"agentId": "agent-1"}),
            json!({"color": "#a1b2c3"}),
            json!({"agentId": "agent-1", "color": "#A1B2C3"}),
            json!({"agentId": "agent-1", "color": "a1b2c3"}),
            json!({"agentId": "agent-1", "color": "#a1b2c"}),
            json!({"agentId": "agent-1", "color": "#a1b2c3d"}),
            json!({"agentId": "agent-1", "color": "#gggggg"}),
            json!({"agentId": "agent-1", "color": 12}),
            json!({"agentId": "", "color": "#a1b2c3"}),
            json!({"agentId": "agent-1", "color": "#a1b2c3", "threadId": "t-1"}),
            json!([]),
        ] {
            assert_invalid(&rpc(&ctx, "POST", "/v1/chat-colors/set", body.clone()).await);
        }
        let _ = std::fs::remove_dir_all(&dir);
    }
}
