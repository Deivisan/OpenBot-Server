//! Agent access levels — `agent-access-v1`
//! (`POST /v1/agent-access` and `/v1/agent-access/set`). Wire shapes follow
//! `packages/contracts/src/team-protocol/agent-access-v1.ts` and the Bun host
//! (`src/main/team-api/route-agent-access.ts` + `src/main/agent-access-store.ts`):
//! both routes are POST `adminRoute`s answering the same snapshot
//! `{revision, mine, everyone, roles}`.
//!
//! This host has no team membership and no hidden agents: the caller is the
//! paired owner, so `mine` is `manage` for every agent in the projection (the
//! same level Bun gives a non-member), and `everyone`/`roles` are reported and
//! saved without filtering agents out. `roles` and `everyone` are what the
//! owner sets; defaults are honest — a fresh install reads `revision: 0`, no
//! levels and no roles.
//!
//! Persistence is its own settings section
//! (`<userData>/settings/agent-access.json`, `{revision, everyone, roles}`)
//! written through `settings::mutate` so the read-modify-write is serialised
//! and a concurrent save cannot lose revision bumps. A corrupt file reads as
//! the defaults (never a 500).
//!
//! Error surface:
//! * malformed body (wrong shape, unknown keys in `set`, invalid level, id,
//!   name, count or list bound) -> 400 `invalid_request`;
//! * an agent named in `everyone` or `roles[].agents` that is not in the
//!   projection -> 404 `agent_not_found` (Bun silently drops unknown ids
//!   because its registry and the route disagree; here the projection is the
//!   registry, so a typo is reported instead of saved);
//! * `set` with a `revision` that is not the current one -> 409 `conflict`
//!   (`AgentAccessStale` in Bun), so two writers cannot blind-overwrite.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod agent_access` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`,
//! `sqlite_json_rows`).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const SECTION: &str = "agent-access";
/// Codec bounds: `list(role, 100)`, `levels` / `list(identifier, 1000)`.
const MAX_ROLES: usize = 100;
const MAX_AGENTS: usize = 1_000;
/// `string(100)` on the role name (JS string length: code units).
const MAX_NAME_UNITS: usize = 100;
/// Every level the codec accepts.
const LEVELS: [&str; 4] = ["none", "view", "chat", "manage"];
/// The level this host's single caller (the paired owner) holds everywhere.
const OWNER_LEVEL: &str = "manage";
const INVALID: &str = "invalid agent access request";

/// Codec `count`: a non-negative safe integer.
fn valid_count(value: &Value) -> Option<u64> {
    value.as_u64().filter(|n| *n <= 9_007_199_254_740_991)
}

/// Codec `levels`: an object of agent identifier -> `none|view|chat|manage`,
/// at most 1000 entries. Returned as a map so it serialises back verbatim.
fn levels(value: &Value) -> Result<serde_json::Map<String, Value>, RpcError> {
    let object = value.as_object().ok_or_else(|| invalid_request(INVALID))?;
    if object.len() > MAX_AGENTS {
        return Err(invalid_request(INVALID));
    }
    let mut levels = serde_json::Map::new();
    for (agent_id, level) in object {
        if !is_identifier(agent_id) {
            return Err(invalid_request(INVALID));
        }
        let level = level
            .as_str()
            .filter(|level| LEVELS.contains(level))
            .ok_or_else(|| invalid_request(INVALID))?;
        levels.insert(agent_id.clone(), json!(level));
    }
    Ok(levels)
}

/// Codec `list(identifier, 1000)`.
fn member_ids(value: &Value) -> Result<Vec<Value>, RpcError> {
    let list = value.as_array().ok_or_else(|| invalid_request(INVALID))?;
    if list.len() > MAX_AGENTS {
        return Err(invalid_request(INVALID));
    }
    let mut ids = Vec::with_capacity(list.len());
    for id in list {
        let id = id
            .as_str()
            .filter(|id| is_identifier(id))
            .ok_or_else(|| invalid_request(INVALID))?;
        ids.push(json!(id));
    }
    Ok(ids)
}

/// Codec `role`: `{id, name, agents, memberIds}` (extra keys are ignored,
/// like `fields(...)`).
fn role(value: &Value) -> Result<Value, RpcError> {
    let object = value.as_object().ok_or_else(|| invalid_request(INVALID))?;
    let id = object
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request(INVALID))?;
    let name = object
        .get("name")
        .and_then(Value::as_str)
        .filter(|name| name.len() <= MAX_NAME_UNITS)
        .ok_or_else(|| invalid_request(INVALID))?;
    let agents = levels(
        object
            .get("agents")
            .ok_or_else(|| invalid_request(INVALID))?,
    )?;
    let member_ids = member_ids(
        object
            .get("memberIds")
            .ok_or_else(|| invalid_request(INVALID))?,
    )?;
    Ok(json!({
        "id": id,
        "name": name,
        "agents": agents,
        "memberIds": member_ids,
    }))
}

/// Codec `list(role, 100)`.
fn roles(value: &Value) -> Result<Vec<Value>, RpcError> {
    let list = value.as_array().ok_or_else(|| invalid_request(INVALID))?;
    if list.len() > MAX_ROLES {
        return Err(invalid_request(INVALID));
    }
    list.iter().map(role).collect()
}

/// The agent ids the projection actually holds (`[]` when the host has no
/// database yet). The route answers only for listed agents, like the Bun
/// snapshot's `shown` set.
async fn listed_agents(ctx: &Ctx) -> Result<Vec<String>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT agent_id FROM projection_agents ORDER BY sort_order, agent_id;",
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| row.get("agent_id").and_then(Value::as_str))
        .map(str::to_string)
        .collect())
}

/// Stored revision (0 on a fresh or corrupt section file).
fn stored_revision(doc: &Value) -> u64 {
    doc.get("revision").and_then(valid_count).unwrap_or(0)
}

/// Stored `everyone` restricted to agents that still exist, with invalid
/// entries dropped (defensive: the file is ours, but it can be hand-edited).
fn stored_levels(doc: &Value, key: &str, listed: &[String]) -> serde_json::Map<String, Value> {
    let mut levels = serde_json::Map::new();
    let Some(object) = doc.get(key).and_then(Value::as_object) else {
        return levels;
    };
    for (agent_id, level) in object {
        if !listed.iter().any(|id| id == agent_id) {
            continue;
        }
        let Some(level) = level.as_str().filter(|level| LEVELS.contains(level)) else {
            continue;
        };
        levels.insert(agent_id.clone(), json!(level));
    }
    levels
}

/// Stored roles with each `agents` map restricted to agents that still exist
/// (a role whose own shape no longer parses is skipped, not mirrored).
fn stored_roles(doc: &Value, listed: &[String]) -> Vec<Value> {
    let Some(stored) = doc.get("roles").and_then(Value::as_array) else {
        return Vec::new();
    };
    stored
        .iter()
        .filter_map(|value| role(value).ok())
        .map(|decoded| {
            let mut decoded = decoded;
            let visible = {
                let agents = decoded["agents"].as_object().cloned().unwrap_or_default();
                agents
                    .into_iter()
                    .filter(|(agent_id, _)| listed.iter().any(|id| id == agent_id))
                    .collect::<serde_json::Map<String, Value>>()
            };
            decoded["agents"] = Value::Object(visible);
            decoded
        })
        .collect()
}

/// Stored `everyone` as saved (validated levels only, no listed filter):
/// the audit diff compares what was saved, not what is visible.
fn saved_levels(doc: &Value) -> serde_json::Map<String, Value> {
    let mut levels = serde_json::Map::new();
    let Some(object) = doc.get("everyone").and_then(Value::as_object) else {
        return levels;
    };
    for (agent_id, level) in object {
        let Some(level) = level.as_str().filter(|level| LEVELS.contains(level)) else {
            continue;
        };
        levels.insert(agent_id.clone(), json!(level));
    }
    levels
}

/// Stored roles as saved (a role whose shape no longer parses is skipped).
fn saved_roles(doc: &Value) -> Vec<Value> {
    let Some(stored) = doc.get("roles").and_then(Value::as_array) else {
        return Vec::new();
    };
    stored.iter().filter_map(|value| role(value).ok()).collect()
}

/// Display names for agents in the projection (`name` from `agent_json`,
/// falling back to the id); a failed query yields an empty map.
async fn agent_names(ctx: &Ctx) -> std::collections::HashMap<String, String> {
    let Ok(rows) = sqlite_json_rows(
        ctx,
        "SELECT agent_id, json_extract(agent_json, '$.name') AS name FROM projection_agents;",
    )
    .await
    else {
        return std::collections::HashMap::new();
    };
    rows.iter()
        .filter_map(|row| {
            let id = row.get("agent_id")?.as_str()?;
            let name = row
                .get("name")
                .and_then(Value::as_str)
                .filter(|name| !name.is_empty())
                .unwrap_or(id);
            Some((id.to_string(), name.to_string()))
        })
        .collect()
}

/// The `agent-access-v1` snapshot: the caller manages every listed agent
/// (`mine`), plus the saved `everyone`/`roles` filtered to listed agents.
fn snapshot(doc: &Value, listed: &[String]) -> Value {
    let mine: serde_json::Map<String, Value> = listed
        .iter()
        .map(|agent_id| (agent_id.clone(), json!(OWNER_LEVEL)))
        .collect();
    json!({
        "revision": stored_revision(doc),
        "mine": mine,
        "everyone": stored_levels(doc, "everyone", listed),
        "roles": stored_roles(doc, listed),
    })
}

// ---------------------------------------------------------------------------
// agent-access-v1: /v1/agent-access and /v1/agent-access/set
// ---------------------------------------------------------------------------

pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    // Codec `empty`: any JSON object (unknown keys are tolerated).
    if !body.is_object() {
        return Err(invalid_request(INVALID));
    }
    let listed = listed_agents(ctx).await?;
    Ok(snapshot(&settings::load(ctx, SECTION), &listed))
}

pub async fn set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    // Codec `exact(["revision", "everyone", "roles"], ...)`: all three keys
    // required, no others.
    let object = body.as_object().ok_or_else(|| invalid_request(INVALID))?;
    if object
        .keys()
        .any(|key| !matches!(key.as_str(), "revision" | "everyone" | "roles"))
    {
        return Err(invalid_request(INVALID));
    }
    let revision = object
        .get("revision")
        .and_then(valid_count)
        .ok_or_else(|| invalid_request(INVALID))?;
    let everyone = levels(
        object
            .get("everyone")
            .ok_or_else(|| invalid_request(INVALID))?,
    )?;
    let roles = roles(
        object
            .get("roles")
            .ok_or_else(|| invalid_request(INVALID))?,
    )?;

    // Every named agent must exist in the projection (404, see the header).
    let listed = listed_agents(ctx).await?;
    let mut named: Vec<&str> = everyone.keys().map(String::as_str).collect();
    for role in &roles {
        if let Some(agents) = role["agents"].as_object() {
            named.extend(agents.keys().map(String::as_str));
        }
    }
    if named
        .iter()
        .any(|agent_id| !listed.iter().any(|known| known == agent_id))
    {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    }

    // The audit diff compares the saved state being replaced with the
    // state being written. The revision check inside `mutate` rejects a
    // stale write, so a matching revision means this loaded document is
    // exactly the one replaced.
    let before_doc = settings::load(ctx, SECTION);
    let before = super::server_audit::AgentAccessState {
        everyone: saved_levels(&before_doc),
        roles: saved_roles(&before_doc),
    };
    let after = super::server_audit::AgentAccessState {
        everyone: everyone.clone(),
        roles: roles.clone(),
    };

    let doc = settings::mutate(ctx, SECTION, |doc| {
        let current = stored_revision(doc);
        if revision != current {
            return Err(RpcError::new(
                "conflict",
                "agent access was changed since it was read",
                409,
            ));
        }
        *doc = json!({
            "revision": current + 1,
            "everyone": everyone,
            "roles": roles,
        });
        Ok(())
    })
    .await?;
    let names = agent_names(ctx).await;
    let changes = super::server_audit::agent_access_changes(&before, &after, &|id| {
        names.get(id).cloned().unwrap_or_else(|| id.to_string())
    });
    super::server_audit::record(ctx, &changes).await;
    Ok(snapshot(&doc, &listed))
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

    /// Two listed agents: the snapshot's `shown` counterpart, and the known
    /// ids of the 404 assertions.
    fn fixture_db(dir: &Path) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
                 '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);\
                 INSERT INTO projection_agents VALUES ('agent-2','t-2','opencode/x', \
                 '2026-01-01T00:00:00.000Z',1,'{\"id\":\"agent-2\"}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "agent access fixture");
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
            "requestId": format!("agent-access-{}", new_uuid()),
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
    async fn reads_honest_defaults_and_round_trips_a_set() {
        let dir = scratch("agent-access-default");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Fresh install: nothing saved, revision 0, the caller manages both
        // listed agents, no levels and no roles are invented.
        let frame = rpc(&ctx, "/v1/agent-access", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({
                "revision": 0,
                "mine": {"agent-1": "manage", "agent-2": "manage"},
                "everyone": {},
                "roles": [],
            })
        );
        assert_eq!(settings::load(&ctx, SECTION), json!({}));

        // Set: revision bumps and the snapshot echoes the saved levels/roles.
        let change = json!({
            "revision": 0,
            "everyone": {"agent-1": "view"},
            "roles": [{
                "id": "legal",
                "name": "Legal",
                "agents": {"agent-2": "chat"},
                "memberIds": ["member-1"],
            }],
        });
        let frame = rpc(&ctx, "/v1/agent-access/set", change.clone()).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({
                "revision": 1,
                "mine": {"agent-1": "manage", "agent-2": "manage"},
                "everyone": {"agent-1": "view"},
                "roles": [{
                    "id": "legal",
                    "name": "Legal",
                    "agents": {"agent-2": "chat"},
                    "memberIds": ["member-1"],
                }],
            })
        );

        // The next read serves the same snapshot from the section file.
        let frame = rpc(&ctx, "/v1/agent-access", json!({})).await;
        assert_eq!(result_body(&frame)["revision"], 1);
        assert_eq!(result_body(&frame)["everyone"], json!({"agent-1": "view"}));
        assert_eq!(settings::load(&ctx, SECTION)["revision"], 1);

        // A stale revision is a 409, and nothing is overwritten.
        let mut stale = change;
        stale["revision"] = json!(0);
        let frame = rpc(&ctx, "/v1/agent-access/set", stale).await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");
        assert_eq!(frame["error"]["code"], "conflict", "{frame}");
        let frame = rpc(&ctx, "/v1/agent-access", json!({})).await;
        assert_eq!(result_body(&frame)["revision"], 1);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn unknown_agent_is_404() {
        let dir = scratch("agent-access-404");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // A ghost in `everyone`.
        let frame = rpc(
            &ctx,
            "/v1/agent-access/set",
            json!({"revision": 0, "everyone": {"ghost": "view"}, "roles": []}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

        // A ghost inside a role's agents map.
        let frame = rpc(
            &ctx,
            "/v1/agent-access/set",
            json!({
                "revision": 0,
                "everyone": {},
                "roles": [{"id": "legal", "name": "Legal", "agents": {"ghost": "chat"}, "memberIds": []}],
            }),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

        // Rejected saves wrote nothing (still fresh).
        assert_eq!(settings::load(&ctx, SECTION), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn malformed_bodies_are_400() {
        let dir = scratch("agent-access-400");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            // The read route wants an object.
            ("/v1/agent-access", json!("nope")),
            ("/v1/agent-access", json!([])),
            // Missing every required key of the change.
            ("/v1/agent-access/set", json!({})),
            ("/v1/agent-access/set", json!({"everyone": {}, "roles": []})),
            ("/v1/agent-access/set", json!({"revision": 0, "roles": []})),
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {}}),
            ),
            // An unknown key is not part of `exact([...])`.
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {}, "roles": [], "extra": true}),
            ),
            // The revision is a non-negative safe integer.
            (
                "/v1/agent-access/set",
                json!({"revision": -1, "everyone": {}, "roles": []}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": 1.5, "everyone": {}, "roles": []}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": "0", "everyone": {}, "roles": []}),
            ),
            // Levels: object of identifiers -> known level.
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": [], "roles": []}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {"agent-1": "admin"}, "roles": []}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {"bad id": "view"}, "roles": []}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {"agent-1": 3}, "roles": []}),
            ),
            // Roles: list of `{id, name, agents, memberIds}`.
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {}, "roles": {}}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {}, "roles": [{"id": "legal"}]}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {}, "roles": [{
                    "id": "legal", "name": "x".repeat(101), "agents": {}, "memberIds": [],
                }]}),
            ),
            (
                "/v1/agent-access/set",
                json!({"revision": 0, "everyone": {}, "roles": [{
                    "id": "legal", "name": "Legal", "agents": {}, "memberIds": "member-1",
                }]}),
            ),
        ] {
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{path}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
        }

        // Nothing was written by the rejected bodies.
        assert_eq!(settings::load(&ctx, SECTION), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
