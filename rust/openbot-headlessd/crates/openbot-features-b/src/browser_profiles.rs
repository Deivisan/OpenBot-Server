//! Browser profiles (`browser-profiles-v1`,
//! `browser-profiles-events-v1`).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` in the fork
//! (`browser-profiles-v1.ts`, `ipc-browser-profiles.ts`) and the desktop
//! service (`src/main/browser-profile-service.ts`, route module
//! `src/main/team-api/route-browser-profiles.ts`).
//!
//! The profiles live in the `browser_profiles` table of the same
//! `openbot.db` the other projections use, with the exact schema of the
//! desktop migration v45 (`profile_id, name, hue, created_at,
//! updated_at`), so the desktop reader sees the same rows. The agent's
//! choice lives on the agent record (`agent_json`: `browserProfileId` /
//! `ownBrowserSession`, derived by `agentBrowserProfile` in
//! `ipc-browser-profiles.ts`), not in a side table. There are no real
//! tabs on this host, so every summary carries `tabCount: 0`,
//! `POST /v1/browser/tab-profiles` answers `{tabs: []}`, and `clear`
//! only validates its input: there are no tab sessions to close.
//!
//! Both capabilities are announced: every route of both codecs is served
//! for real. Mutations emit `browser-profiles-changed` on the events
//! channel (the `browser-profiles-events-v1` event).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Exact DDL of the desktop migration v45
/// (`src/backend/migrations/0045-browser-profiles.ts`). Created lazily
/// with `IF NOT EXISTS`, like the queue mirror: no migration framework on
/// this host, and the desktop creates the same table when it runs.
pub(crate) const SCHEMA_SQL: &str = "CREATE TABLE IF NOT EXISTS browser_profiles ( \
    profile_id TEXT NOT NULL PRIMARY KEY CHECK(length(profile_id) = 32), \
    name TEXT NOT NULL, \
    hue INTEGER NOT NULL CHECK(hue IN (0, 30, 55, 100, 150, 185, 215, 245, 280, 320)), \
    created_at TEXT NOT NULL, \
    updated_at TEXT NOT NULL \
);";
/// `BROWSER_PROFILE_LIMIT` (`browser-profiles-v1.ts`).
const PROFILE_LIMIT: usize = 100;
/// `BROWSER_PROFILE_NAME_MAX` (`ipc-browser-profiles.ts`), UTF-16 units.
const NAME_LIMIT: usize = 60;
/// `BROWSER_PROFILE_HUES`, in least-used pick order
/// (`ipc-browser-profiles.ts`).
const HUES: [u64; 8] = [215, 30, 150, 320, 55, 185, 245, 0];
/// Every hue the codec accepts (`ipc-browser-profiles.ts`).
const VALID_HUES: [u64; 10] = [0, 30, 55, 100, 150, 185, 215, 245, 280, 320];

fn new_profile_id() -> String {
    new_uuid().replace('-', "")
}

/// A profile id is exactly 32 lowercase hex (`BROWSER_PROFILE_ID`).
fn valid_profile_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
}

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn require_profile_id(body: &Value) -> Result<String, RpcError> {
    body.get("profileId")
        .and_then(Value::as_str)
        .filter(|value| valid_profile_id(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("browser profile profileId must be 32 hex characters"))
}

fn require_agent_id(body: &Value) -> Result<String, RpcError> {
    body.get("agentId")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty() && utf16_len_ok(value, 128))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("browser profile agentId is required"))
}

fn require_name(body: &Value) -> Result<String, RpcError> {
    body.get("name")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|name| !name.is_empty() && utf16_len_ok(name, NAME_LIMIT))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("browser profile name is required (<=60 characters)"))
}

async fn ensure_schema(ctx: &Ctx) {
    if sqlite_exec(ctx, SCHEMA_SQL).await.is_err() {
        eprintln!("browser_profiles: cannot create browser_profiles table");
    }
}

struct Profile {
    id: String,
    name: String,
    hue: u64,
}

async fn list_profiles(ctx: &Ctx) -> Vec<Profile> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT profile_id, name, hue FROM browser_profiles \
         ORDER BY name COLLATE NOCASE, created_at, profile_id;",
    )
    .await
    .unwrap_or_default();
    rows.iter()
        .filter_map(|row| {
            Some(Profile {
                id: row.get("profile_id")?.as_str()?.to_string(),
                name: row.get("name")?.as_str()?.to_string(),
                hue: row.get("hue")?.as_u64()?,
            })
        })
        .collect()
}

async fn get_profile(ctx: &Ctx, profile_id: &str) -> Option<Profile> {
    list_profiles(ctx)
        .await
        .into_iter()
        .find(|profile| profile.id == profile_id)
}

/// The desktop compares names with `localeCompare` at `accent`
/// sensitivity: case-insensitive, accent-sensitive. Lowercasing both
/// sides matches that closely enough for a host store.
fn name_taken(profiles: &[Profile], name: &str, except: Option<&str>) -> bool {
    let wanted = name.to_lowercase();
    profiles
        .iter()
        .any(|profile| Some(profile.id.as_str()) != except && profile.name.to_lowercase() == wanted)
}

fn pick_least_used_hue(profiles: &[Profile]) -> u64 {
    let mut best = HUES[0];
    let mut best_count = usize::MAX;
    for hue in HUES {
        let count = profiles.iter().filter(|profile| profile.hue == hue).count();
        if count < best_count {
            best = hue;
            best_count = count;
        }
    }
    best
}

/// One agent's browser choice, derived exactly like
/// `agentBrowserProfile` (`ipc-browser-profiles.ts`): a profile id wins,
/// then the agent's own session, else shared.
fn choice_of(agent_json: &Value) -> Value {
    if let Some(profile_id) = agent_json.get("browserProfileId").and_then(Value::as_str) {
        if !profile_id.is_empty() {
            return json!({"kind": "profile", "profileId": profile_id});
        }
    }
    if agent_json.get("ownBrowserSession").and_then(Value::as_bool) == Some(true) {
        json!({"kind": "agent"})
    } else {
        json!({"kind": "shared"})
    }
}

/// `(agent_id, choice)` for every agent in the projection. An unreadable
/// projection degrades to empty: no agent can be shown as assigned.
async fn agent_choices(ctx: &Ctx) -> Vec<(String, Value)> {
    let rows = sqlite_json_rows(ctx, "SELECT agent_id, agent_json FROM projection_agents;")
        .await
        .unwrap_or_default();
    rows.iter()
        .filter_map(|row| {
            let id = row.get("agent_id")?.as_str()?.to_string();
            let agent_json = row
                .get("agent_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .unwrap_or(Value::Null);
            Some((id, choice_of(&agent_json)))
        })
        .collect()
}

fn summary(profile: &Profile, agents: &[(String, Value)]) -> Value {
    let mut agent_ids: Vec<String> = agents
        .iter()
        .filter(|(_, choice)| {
            choice.get("kind").and_then(Value::as_str) == Some("profile")
                && choice.get("profileId").and_then(Value::as_str) == Some(profile.id.as_str())
        })
        .map(|(id, _)| id.clone())
        .collect();
    agent_ids.sort();
    json!({
        "id": profile.id,
        "name": profile.name,
        "hue": profile.hue,
        "agentIds": agent_ids,
        "tabCount": 0,
    })
}

async fn snapshot(ctx: &Ctx) -> Value {
    let profiles = list_profiles(ctx).await;
    let agents = agent_choices(ctx).await;
    let summaries: Vec<Value> = profiles
        .iter()
        .map(|profile| summary(profile, &agents))
        .collect();
    let mut shared: Vec<String> = agents
        .iter()
        .filter(|(_, choice)| choice.get("kind").and_then(Value::as_str) == Some("shared"))
        .map(|(id, _)| id.clone())
        .collect();
    shared.sort();
    json!({"profiles": summaries, "sharedAgentIds": shared})
}

async fn emit_profiles_changed(ctx: &Ctx) {
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(events, json!({"type": "browser-profiles-changed"})).await;
    }
}

/// The agent's current choice, or a 404 when the agent does not exist.
async fn agent_choice(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_json FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    let agent_json = row
        .get("agent_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok())
        .unwrap_or(Value::Null);
    Ok(choice_of(&agent_json))
}

/// Write one agent's browser choice into its `agent_json`, following the
/// `update_agent` read-modify-write in `rpc.rs`.
async fn set_agent_choice(ctx: &Ctx, agent_id: &str, choice: &Value) -> Result<(), RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_json, model FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    let mut agent: Value = row
        .get("agent_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or_else(|| json!({"id": agent_id}));
    let model = row
        .get("model")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let now = now_rfc3339_millis();
    if let Some(map) = agent.as_object_mut() {
        match choice.get("kind").and_then(Value::as_str) {
            Some("profile") => {
                map.insert(
                    "browserProfileId".to_string(),
                    choice.get("profileId").cloned().unwrap_or(Value::Null),
                );
                map.remove("ownBrowserSession");
            }
            Some("agent") => {
                map.remove("browserProfileId");
                map.insert("ownBrowserSession".to_string(), json!(true));
            }
            _ => {
                map.remove("browserProfileId");
                map.insert("ownBrowserSession".to_string(), json!(false));
            }
        }
        map.insert("updatedAt".to_string(), json!(now));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agents SET model = {model}, updated_at = {now}, agent_json = {json} \n\
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        model = sql_lit(&model),
        now = sql_lit(&now),
        json = sql_lit(&agent.to_string()),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("browser_profiles: cannot update the agent choice");
        return Err(RpcError::host_error("cannot update the agent"));
    }
    Ok(())
}

/// `POST /v1/admin/browser-profiles`: `{profiles: [summary <=100],
/// sharedAgentIds}`.
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser profiles list")?;
    ensure_schema(ctx).await;
    Ok(snapshot(ctx).await)
}

/// `POST /v1/admin/browser-profiles/create`: `{name}` -> summary. The
/// hue cycles least-used; a duplicate name or the 100-profile limit is a
/// 409.
pub async fn create(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser profile create")?;
    let name = require_name(body)?;
    ensure_schema(ctx).await;
    let profiles = list_profiles(ctx).await;
    if profiles.len() >= PROFILE_LIMIT {
        return Err(RpcError::new(
            "conflict",
            "browser profile limit reached",
            409,
        ));
    }
    if name_taken(&profiles, &name, None) {
        return Err(RpcError::new(
            "conflict",
            "browser profile name is already in use",
            409,
        ));
    }
    let id = new_profile_id();
    let hue = pick_least_used_hue(&profiles);
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO browser_profiles (profile_id, name, hue, created_at, updated_at) \
         VALUES ({id}, {name}, {hue}, {now}, {now});\n\
         COMMIT;\n",
        id = sql_lit(&id),
        name = sql_lit(&name),
        hue = hue,
        now = sql_lit(&now),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("browser_profiles: cannot create the profile");
        return Err(RpcError::host_error("cannot create the browser profile"));
    }
    emit_profiles_changed(ctx).await;
    let profile = Profile { id, name, hue };
    Ok(summary(&profile, &agent_choices(ctx).await))
}

/// `POST /v1/admin/browser-profiles/update`: `{profileId, name?, hue?}`
/// -> summary. At least one of name/hue is required; an unknown profile,
/// a duplicate name, or a hue outside the codec's ten is refused.
pub async fn update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser profile update")?;
    let profile_id = require_profile_id(body)?;
    let name = body.get("name").map(|_| require_name(body)).transpose()?;
    let hue = body
        .get("hue")
        .map(|value| {
            value
                .as_u64()
                .filter(|hue| VALID_HUES.contains(hue))
                .ok_or_else(|| invalid_request("browser profile hue is not allowed"))
        })
        .transpose()?;
    if name.is_none() && hue.is_none() {
        return Err(invalid_request(
            "browser profile update needs a name or a hue",
        ));
    }
    ensure_schema(ctx).await;
    let profiles = list_profiles(ctx).await;
    let Some(profile) = profiles.iter().find(|profile| profile.id == profile_id) else {
        return Err(RpcError::new("conflict", "browser profile not found", 409));
    };
    if let Some(name) = &name {
        if name_taken(&profiles, name, Some(&profile_id)) {
            return Err(RpcError::new(
                "conflict",
                "browser profile name is already in use",
                409,
            ));
        }
    }
    let new_name = name.clone().unwrap_or_else(|| profile.name.clone());
    let new_hue = hue.unwrap_or(profile.hue);
    let now = now_rfc3339_millis();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE browser_profiles SET name = {name}, hue = {hue}, updated_at = {now} \
         WHERE profile_id = {id};\n\
         COMMIT;\n",
        name = sql_lit(&new_name),
        hue = new_hue,
        now = sql_lit(&now),
        id = sql_lit(&profile_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("browser_profiles: cannot update the profile");
        return Err(RpcError::host_error("cannot update the browser profile"));
    }
    emit_profiles_changed(ctx).await;
    let updated = Profile {
        id: profile_id,
        name: new_name,
        hue: new_hue,
    };
    Ok(summary(&updated, &agent_choices(ctx).await))
}

/// `POST /v1/admin/browser-profiles/clear`: exactly one of `{profileId}`
/// or `{agentId}` -> `{}`. There are no tab sessions on this host, so
/// after validating the profile or agent exists there is nothing to
/// close; the desktop closes the tabs of that session and clears it.
pub async fn clear(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser profile clear")?;
    let by_profile = body.get("profileId").and_then(Value::as_str);
    let by_agent = body.get("agentId").and_then(Value::as_str);
    match (by_profile, by_agent) {
        (Some(_), Some(_)) | (None, None) => {
            return Err(invalid_request(
                "browser profile clear needs exactly one of profileId or agentId",
            ));
        }
        _ => {}
    }
    ensure_schema(ctx).await;
    if let Some(profile_id) = by_profile {
        if !valid_profile_id(profile_id) {
            return Err(invalid_request(
                "browser profile profileId must be 32 hex characters",
            ));
        }
        if get_profile(ctx, profile_id).await.is_none() {
            return Err(RpcError::new("conflict", "browser profile not found", 409));
        }
    } else if let Some(agent_id) = by_agent {
        agent_choice(ctx, agent_id).await?;
    }
    Ok(json!({}))
}

/// `POST /v1/admin/browser-profiles/delete`: `{profileId}` -> `{}`.
/// Agents using the profile fall back to the shared session first.
pub async fn delete(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser profile delete")?;
    let profile_id = require_profile_id(body)?;
    ensure_schema(ctx).await;
    if get_profile(ctx, &profile_id).await.is_none() {
        return Err(RpcError::new("conflict", "browser profile not found", 409));
    }
    for (agent_id, choice) in agent_choices(ctx).await {
        if choice.get("kind").and_then(Value::as_str) == Some("profile")
            && choice.get("profileId").and_then(Value::as_str) == Some(profile_id.as_str())
        {
            set_agent_choice(ctx, &agent_id, &json!({"kind": "shared"})).await?;
        }
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM browser_profiles WHERE profile_id = {id};\n\
         COMMIT;\n",
        id = sql_lit(&profile_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("browser_profiles: cannot delete the profile");
        return Err(RpcError::host_error("cannot delete the browser profile"));
    }
    emit_profiles_changed(ctx).await;
    Ok(json!({}))
}

/// `POST /v1/admin/agents/browser-profile`: `{agentId}` -> the agent's
/// choice, defaulting to `{kind: "shared"}`.
pub async fn agent(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "agent browser profile")?;
    let agent_id = require_agent_id(body)?;
    agent_choice(ctx, &agent_id).await
}

fn decode_choice(body: &Value) -> Result<Value, RpcError> {
    let choice = body
        .get("profile")
        .ok_or_else(|| invalid_request("agent browser profile update needs a profile choice"))?;
    if !choice.is_object() {
        return Err(invalid_request("browser profile choice must be an object"));
    }
    match choice.get("kind").and_then(Value::as_str) {
        Some("shared") => Ok(json!({"kind": "shared"})),
        Some("agent") => Ok(json!({"kind": "agent"})),
        Some("profile") => {
            let profile_id = choice
                .get("profileId")
                .and_then(Value::as_str)
                .filter(|value| valid_profile_id(value))
                .ok_or_else(|| {
                    invalid_request("browser profile choice profileId must be 32 hex characters")
                })?;
            Ok(json!({"kind": "profile", "profileId": profile_id}))
        }
        _ => Err(invalid_request(
            "browser profile choice kind must be shared, agent or profile",
        )),
    }
}

/// `POST /v1/admin/agents/browser-profile/update`: `{agentId, profile}`
/// -> the saved choice. A `profile` choice for an unknown profile is a
/// 409.
pub async fn update_agent(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "agent browser profile update")?;
    let agent_id = require_agent_id(body)?;
    let choice = decode_choice(body)?;
    agent_choice(ctx, &agent_id).await?;
    if choice.get("kind").and_then(Value::as_str) == Some("profile") {
        let profile_id = choice
            .get("profileId")
            .and_then(Value::as_str)
            .unwrap_or("");
        ensure_schema(ctx).await;
        if get_profile(ctx, profile_id).await.is_none() {
            return Err(RpcError::new("conflict", "browser profile not found", 409));
        }
    }
    set_agent_choice(ctx, &agent_id, &choice).await?;
    emit_profiles_changed(ctx).await;
    Ok(choice)
}

/// `POST /v1/browser/tab-profiles`: no tabs on this host.
pub async fn tabs(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser tab profiles")?;
    Ok(json!({"tabs": []}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;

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

    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("browser-profiles-{}", new_uuid()),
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

    fn error_status(frame: &Value, status: u64) {
        assert_eq!(
            frame["error"]["status"], status,
            "expected error {status}: {frame}"
        );
    }

    fn sqlite(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        if let Err(err) = conn.execute_batch(sql) {
            panic!("fixture seed failed for {sql}: {err}");
        }
    }

    fn seed_agents(dir: &Path) {
        sqlite(
            dir,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, \
            thread_id TEXT, model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
            agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL); \
            INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
            '2026-01-03T00:00:00.000Z',0,'{\\\"id\\\":\\\"agent-1\\\"}',0);",
        );
    }

    #[tokio::test]
    async fn create_list_update_delete_round_trip() {
        let dir = scratch("browser-profiles");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/admin/browser-profiles", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"profiles": [], "sharedAgentIds": []}),
            "{frame}"
        );

        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/create",
            json!({"name": "  Work  "}),
        )
        .await;
        let created = result_body(&frame).clone();
        assert_eq!(created["name"], "Work", "name is trimmed: {frame}");
        assert_eq!(created["hue"], 215, "first hue in the cycle: {frame}");
        assert_eq!(created["agentIds"], json!([]), "{frame}");
        assert_eq!(created["tabCount"], 0, "{frame}");
        let profile_id = created["id"].as_str().expect("id").to_string();
        assert_eq!(profile_id.len(), 32, "32-hex id: {frame}");
        assert!(
            profile_id.bytes().all(|b| b.is_ascii_hexdigit()),
            "hex id: {frame}"
        );

        // Duplicate name (case-insensitive) is a 409, an empty name a 400.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/create",
            json!({"name": "work"}),
        )
        .await;
        error_status(&frame, 409);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/create",
            json!({"name": "   "}),
        )
        .await;
        error_status(&frame, 400);

        // Second profile takes the next least-used hue.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/create",
            json!({"name": "Home"}),
        )
        .await;
        assert_eq!(result_body(&frame)["hue"], 30, "{frame}");

        // Update renames; a hue outside the codec's ten is a 400 and an
        // unknown profile is a 409.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/update",
            json!({"profileId": profile_id, "name": "Office", "hue": 150}),
        )
        .await;
        assert_eq!(result_body(&frame)["name"], "Office", "{frame}");
        assert_eq!(result_body(&frame)["hue"], 150, "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/update",
            json!({"profileId": profile_id, "hue": 42}),
        )
        .await;
        error_status(&frame, 400);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/update",
            json!({"profileId": "00000000000000000000000000000000", "name": "Nope"}),
        )
        .await;
        error_status(&frame, 409);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/update",
            json!({"profileId": profile_id}),
        )
        .await;
        error_status(&frame, 400);

        // List shows both, ordered by name.
        let frame = rpc(&ctx, "/v1/admin/browser-profiles", json!({})).await;
        let names: Vec<&str> = result_body(&frame)["profiles"]
            .as_array()
            .unwrap()
            .iter()
            .map(|p| p["name"].as_str().unwrap())
            .collect();
        assert_eq!(names, vec!["Home", "Office"], "{frame}");

        // Delete drops it; a second delete is a 409.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/delete",
            json!({"profileId": profile_id}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(&ctx, "/v1/admin/browser-profiles", json!({})).await;
        assert_eq!(result_body(&frame)["profiles"].as_array().unwrap().len(), 1);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/delete",
            json!({"profileId": profile_id}),
        )
        .await;
        error_status(&frame, 409);

        let frame = rpc(&ctx, "/v1/browser/tab-profiles", json!({})).await;
        assert_eq!(result_body(&frame).clone(), json!({"tabs": []}), "{frame}");
    }

    #[tokio::test]
    async fn agent_choice_round_trip_and_clear() {
        let dir = scratch("browser-profiles-agent");
        let ctx = ctx_for(&dir);
        seed_agents(&dir);

        // Unknown agent is a 404 everywhere an agent is named.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile",
            json!({"agentId": "ghost"}),
        )
        .await;
        error_status(&frame, 404);

        // Default choice is shared.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"kind": "shared"}),
            "{frame}"
        );

        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/create",
            json!({"name": "Work"}),
        )
        .await;
        let profile_id = result_body(&frame)["id"].as_str().expect("id").to_string();

        // Pointing the agent at an unknown profile is a 409, and a
        // malformed profile id is a 400.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile/update",
            json!({"agentId": "agent-1", "profile": {"kind": "profile", "profileId": "00000000000000000000000000000000"}}),
        )
        .await;
        error_status(&frame, 409);
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile/update",
            json!({"agentId": "agent-1", "profile": {"kind": "profile", "profileId": "nope"}}),
        )
        .await;
        error_status(&frame, 400);

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile/update",
            json!({"agentId": "agent-1", "profile": {"kind": "profile", "profileId": profile_id}}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"kind": "profile", "profileId": profile_id}),
            "{frame}"
        );
        let frame = rpc(&ctx, "/v1/admin/browser-profiles", json!({})).await;
        assert_eq!(
            result_body(&frame)["profiles"][0]["agentIds"],
            json!(["agent-1"]),
            "{frame}"
        );
        assert_eq!(result_body(&frame)["sharedAgentIds"], json!([]), "{frame}");

        // The choice survives as `browserProfileId` on the agent record.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"kind": "profile", "profileId": profile_id}),
            "{frame}"
        );

        // Clearing the agent's session validates and answers {}; the
        // choice itself is untouched (there are no tabs to close).
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/clear",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"kind": "profile", "profileId": profile_id}),
            "{frame}"
        );

        // Clearing with both keys or with none is a 400; clearing an
        // unknown profile is a 409.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/clear",
            json!({"profileId": profile_id, "agentId": "agent-1"}),
        )
        .await;
        error_status(&frame, 400);
        let frame = rpc(&ctx, "/v1/admin/browser-profiles/clear", json!({})).await;
        error_status(&frame, 400);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/clear",
            json!({"profileId": "00000000000000000000000000000000"}),
        )
        .await;
        error_status(&frame, 409);

        // Switching to the agent's own session, then to shared.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile/update",
            json!({"agentId": "agent-1", "profile": {"kind": "agent"}}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"kind": "agent"}),
            "{frame}"
        );
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile/update",
            json!({"agentId": "agent-1", "profile": {"kind": "shared"}}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"kind": "shared"}),
            "{frame}"
        );

        // Deleting a profile in use resets its agents to shared.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile/update",
            json!({"agentId": "agent-1", "profile": {"kind": "profile", "profileId": profile_id}}),
        )
        .await;
        assert_eq!(result_body(&frame)["kind"], "profile", "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/delete",
            json!({"profileId": profile_id}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/browser-profile",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"kind": "shared"}),
            "{frame}"
        );
    }
}
