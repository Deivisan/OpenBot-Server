//! MCP access (`mcp-access-v1`).
//!
//! Who may use each MCP server: `{revision, mine, servers}` in the
//! `mcp-access` settings section. `servers` maps a server id to its
//! access (`{agents, everyone, roles}`); `mine` is the caller's effective
//! level per server. The app connects to this host as the owner, so its
//! level is `manage` on every known server and the full `servers` map is
//! included (the Bun host only includes `servers` for admins).
//!
//! The known server ids come from the opencode config (`mcp` map — the
//! same source the MCP servers lane reads). A `set` for a server that is
//! not configured is a 400; a stale `revision` is a 409. The default
//! access for a server with no stored entry is `{agents: null, everyone:
//! "use", roles: {}}`, mirroring the fork's
//! `DEFAULT_MCP_SERVER_ACCESS`.

use openbot_core::*;
use openbot_features_b::opencode_config;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::collections::BTreeMap;

const SECTION: &str = "mcp-access";
const MAX_SERVERS: usize = 1_000;
const MAX_AGENTS: usize = 1_000;
const MAX_ROLES: usize = 100;
const LEVELS: [&str; 3] = ["none", "use", "manage"];

fn default_access() -> Value {
    json!({"agents": null, "everyone": "use", "roles": {}})
}

/// The stored document: `{revision, servers: {id: access}}`.
fn load_doc(ctx: &Ctx) -> (u64, BTreeMap<String, Value>) {
    let doc = settings::load(ctx, SECTION);
    let revision = doc.get("revision").and_then(Value::as_u64).unwrap_or(0);
    let servers = doc
        .get("servers")
        .and_then(Value::as_object)
        .map(|servers| {
            servers
                .iter()
                .filter(|(id, access)| is_identifier(id) && is_valid_access(access))
                .map(|(id, access)| (id.clone(), access.clone()))
                .collect()
        })
        .unwrap_or_default();
    (revision, servers)
}

fn is_level(value: &Value) -> bool {
    value
        .as_str()
        .map(|level| LEVELS.contains(&level))
        .unwrap_or(false)
}

fn is_valid_access(value: &Value) -> bool {
    let Some(object) = value.as_object() else {
        return false;
    };
    if object.len() != 3 {
        return false;
    }
    match object.get("agents") {
        Some(Value::Null) => {}
        Some(Value::Array(agents)) if agents.len() <= MAX_AGENTS => {
            if !agents
                .iter()
                .all(|a| a.as_str().map(is_identifier).unwrap_or(false))
            {
                return false;
            }
        }
        _ => return false,
    }
    if !object.get("everyone").map(is_level).unwrap_or(false) {
        return false;
    }
    match object.get("roles") {
        Some(Value::Object(roles)) if roles.len() <= MAX_ROLES => {
            if !roles
                .iter()
                .all(|(id, level)| is_identifier(id) && is_level(level))
            {
                return false;
            }
        }
        _ => return false,
    }
    true
}

fn parse_access(body: &Value) -> Result<Value, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("mcp access must be an object"));
    };
    if object
        .keys()
        .any(|key| !["agents", "everyone", "roles"].contains(&key.as_str()))
    {
        return Err(invalid_request("mcp access has unknown keys"));
    }
    if !is_valid_access(body) {
        return Err(invalid_request(
            "mcp access must be {agents, everyone, roles}",
        ));
    }
    Ok(body.clone())
}

/// The snapshot for the owner: `manage` on every known server, plus the
/// full access map. Known ids are the configured servers plus any id
/// with a stored entry (a server removed from the config keeps its
/// entry until the app clears it).
fn snapshot(ctx: &Ctx) -> Value {
    let (revision, stored) = load_doc(ctx);
    let mut ids: BTreeMap<String, Value> = BTreeMap::new();
    if let Ok(config) = opencode_config::OpencodeConfig::load_default() {
        for id in config.mcp_server_ids() {
            ids.insert(id.to_string(), default_access());
        }
    }
    for (id, access) in &stored {
        ids.insert(id.clone(), access.clone());
    }
    let mine: BTreeMap<String, Value> =
        ids.keys().map(|id| (id.clone(), json!("manage"))).collect();
    let servers: BTreeMap<String, Value> = ids
        .iter()
        .map(|(id, access)| {
            (
                id.clone(),
                stored.get(id).cloned().unwrap_or_else(|| access.clone()),
            )
        })
        .collect();
    json!({"revision": revision, "mine": mine, "servers": servers})
}

/// `POST /v1/mcp-access` `{}` -> `{revision, mine, servers}`.
pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request("mcp access read must be an object"));
    }
    Ok(snapshot(ctx))
}

/// `POST /v1/mcp-access/set` `{revision, mcpServerId, access}` -> the
/// new snapshot. The server must be configured (400); the revision must
/// match the stored one (409 when stale).
pub async fn set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("mcp access set must be an object"));
    };
    if object
        .keys()
        .any(|key| !["revision", "mcpServerId", "access"].contains(&key.as_str()))
    {
        return Err(invalid_request("mcp access set has unknown keys"));
    }
    let revision = match body.get("revision").and_then(Value::as_u64) {
        Some(revision) => revision,
        None => return Err(invalid_request("revision must be a count")),
    };
    let server_id = match body.get("mcpServerId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => id.to_string(),
        _ => return Err(invalid_request("mcpServerId must be an identifier")),
    };
    let access = parse_access(body.get("access").unwrap_or(&Value::Null))?;
    let configured = opencode_config::OpencodeConfig::load_default()
        .map(|config| config.mcp_server_ids().iter().any(|id| *id == server_id))
        .unwrap_or(false);
    if !configured {
        return Err(invalid_request("mcp server not configured"));
    }
    // The revision check runs inside the section lock, so a concurrent
    // set cannot slip between the read and the write.
    let saved = settings::mutate(ctx, SECTION, |doc| {
        let (current_revision, mut servers) = load_doc(ctx);
        if revision != current_revision {
            return Err(RpcError::new(
                "conflict",
                "mcp access changed; re-read before setting",
                409,
            ));
        }
        if servers.len() >= MAX_SERVERS && !servers.contains_key(&server_id) {
            return Err(invalid_request("too many mcp access entries"));
        }
        servers.insert(server_id.clone(), access.clone());
        doc["revision"] = json!(current_revision + 1);
        doc["servers"] = json!(servers);
        Ok(())
    })
    .await?;
    let _ = saved;
    Ok(snapshot(ctx))
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> std::path::PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &std::path::Path) -> Ctx {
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

    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("mcp-access-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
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

    fn error_code(frame: &Value) -> (&str, u64) {
        (
            frame["error"]["code"].as_str().unwrap_or(""),
            frame["error"]["status"].as_u64().unwrap_or(0),
        )
    }

    /// One test owns the `OPENCODE_CONFIG` env var for its whole run (no
    /// other test in this crate reads it), so the config is a scratch
    /// file with one MCP server instead of the machine's real config.
    #[tokio::test]
    async fn read_and_set_round_trip() {
        let dir = scratch("mcp-access");
        let ctx = ctx_for(&dir);
        let config_path = dir.join("opencode.json");
        std::fs::write(
            &config_path,
            r#"{"mcp": {"srv-1": {"type": "local", "command": "x"}}, "agent": "opencode"}"#,
        )
        .expect("write scratch config");
        // SAFETY: no other test reads OPENCODE_CONFIG; this test sets it
        // for its whole duration and restores it after.
        let previous = std::env::var("OPENCODE_CONFIG").ok();
        std::env::set_var("OPENCODE_CONFIG", &config_path);
        let outcome = read_and_set_round_trip_inner(&ctx).await;
        match previous {
            Some(value) => std::env::set_var("OPENCODE_CONFIG", value),
            None => std::env::remove_var("OPENCODE_CONFIG"),
        }
        outcome.expect("round trip");
    }

    async fn read_and_set_round_trip_inner(ctx: &Ctx) -> Result<(), String> {
        let frame = rpc(ctx, "POST", "/v1/mcp-access", json!({})).await;
        let body = result_body(&frame);
        if body["revision"] != 0 {
            return Err(format!("fresh revision is 0: {body}"));
        }
        if body["mine"] != json!({"srv-1": "manage"}) {
            return Err(format!("owner manages the configured server: {body}"));
        }
        if body["servers"]["srv-1"] != default_access() {
            return Err(format!(
                "unconfigured server has the default access: {body}"
            ));
        }
        // A server that is not configured is a 400; a bad level is a 400.
        let frame = rpc(
            ctx,
            "POST",
            "/v1/mcp-access/set",
            json!({"revision": 0, "mcpServerId": "ghost", "access": default_access()}),
        )
        .await;
        if error_code(&frame) != ("invalid_request", 400) {
            return Err(format!("unknown server is a 400: {frame}"));
        }
        let bad = json!({"agents": null, "everyone": "all", "roles": {}});
        let frame = rpc(
            ctx,
            "POST",
            "/v1/mcp-access/set",
            json!({"revision": 0, "mcpServerId": "srv-1", "access": bad}),
        )
        .await;
        if error_code(&frame) != ("invalid_request", 400) {
            return Err(format!("bad level is a 400: {frame}"));
        }
        // A stale revision is a 409.
        let frame = rpc(
            ctx,
            "POST",
            "/v1/mcp-access/set",
            json!({"revision": 7, "mcpServerId": "srv-1", "access": default_access()}),
        )
        .await;
        if error_code(&frame) != ("conflict", 409) {
            return Err(format!("stale revision is a 409: {frame}"));
        }
        // A valid set bumps the revision and stores the access.
        let access =
            json!({"agents": ["agent-1"], "everyone": "use", "roles": {"role-1": "manage"}});
        let frame = rpc(
            ctx,
            "POST",
            "/v1/mcp-access/set",
            json!({"revision": 0, "mcpServerId": "srv-1", "access": access}),
        )
        .await;
        let body = result_body(&frame);
        if body["revision"] != 1 {
            return Err(format!("set bumps the revision: {body}"));
        }
        if body["servers"]["srv-1"] != access {
            return Err(format!("set stores the access: {body}"));
        }
        if body["mine"]["srv-1"] != "manage" {
            return Err(format!("mine stays manage for the owner: {body}"));
        }
        // The read reflects the stored access.
        let frame = rpc(ctx, "POST", "/v1/mcp-access", json!({})).await;
        if result_body(&frame)["servers"]["srv-1"] != access {
            return Err("read reflects the stored access".to_string());
        }
        Ok(())
    }

    #[test]
    fn access_validation() {
        assert!(is_valid_access(&default_access()));
        assert!(!is_valid_access(
            &json!({"agents": null, "everyone": "use"})
        ));
        assert!(!is_valid_access(
            &json!({"agents": null, "everyone": "use", "roles": {}, "extra": 1})
        ));
        assert!(!is_valid_access(
            &json!({"agents": "agent-1", "everyone": "use", "roles": {}})
        ));
        assert!(!is_valid_access(
            &json!({"agents": null, "everyone": "admin", "roles": {}})
        ));
    }
}
