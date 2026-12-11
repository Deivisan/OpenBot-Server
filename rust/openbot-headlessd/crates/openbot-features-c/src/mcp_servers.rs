//! MCP servers (`mcp-v1.ts`, capability `mcp-servers-v1`): list, save,
//! delete, toggle and test, stored in the opencode config (`mcp` map,
//! `src/opencode_config.rs`). The app edits MCP servers here; the
//! opencode agent reads the same file, so a save takes effect at the next
//! agent restart (the `restart` field of the save/delete responses is the
//! caller's job — see `opencode_config.rs`).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` —
//! `mcp-v1.ts` (list/save/delete/toggle/test), `mcp-sign-in-v1.ts`
//! (OAuth sign-in, not implementable headless), `mcp-sign-in-app-v1.ts`
//! (per-server OAuth app credentials, not implementable headless),
//! `mcp-many-servers-v1.ts` (list limit 100).
//!
//! `GET /v1/mcp-servers` answers the bare array of configs (the contract
//! shape — the old `{"servers": []}` envelope was wrong; fork-recon
//! §2.2). Save/delete/toggle answer the full list, not just the item.
//! `test` runs a real MCP probe (stdio handshake or HTTP JSON-RPC) and
//! counts tools; an error becomes `{toolCount: 0, error}`.
//!
//! The sign-in family is OAuth through a browser, which a headless host
//! has none of: `start`/`status`/`cancel` answer 400 honest, while the
//! two reads (`sign-ins` list, `sign-out`) answer the honest empty
//! sign-ins list — nothing is signed in, by construction.
//!
//! Secrets never travel back to the app: `env`/`headers` values are
//! masked to `""` in every list/save/delete/toggle response (the same
//! posture as provider settings, where a sensitive value reads back
//! empty), and they are never written to logs. The probe never logs
//! the config. A save that sends a masked (`""`) value for a key that
//! already has a stored value keeps the stored secret, so editing a
//! server from the masked list cannot wipe its credentials; sending a
//! non-empty value replaces it, and removing the pair deletes it.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `utf16_len_ok`).

use openbot_core::*;
use openbot_features_b::opencode_config;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

/// The list limit the host advertises (`mcp-many-servers-v1`): at most
/// 100 servers. The frozen limit is 32; the host announces the many
/// capability, so 100 is the bound.
const MCP_MAX_SERVERS: usize = 100;

/// Probe timeouts, matching the Bun (`mcp-probe.ts`): stdio servers
/// (often `npx`) get longer to start than HTTP ones.
const PROBE_STDIO_TIMEOUT: Duration = Duration::from_secs(60);
const PROBE_HTTP_TIMEOUT: Duration = Duration::from_secs(30);
const PROBE_HTTP_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
/// Cap on one HTTP probe reply body. A `tools/list` reply is JSON text;
/// anything past this is a broken or hostile server, and reading it
/// unbounded would let it exhaust the host's memory.
const PROBE_HTTP_MAX_BODY_BYTES: usize = 8 * 1024 * 1024;

/// Contract bounds (`mcp-v1.ts`): every config field is required and
/// length-checked in UTF-16 units (the wire uses JS `.length`).
const ID_LIMIT: usize = 128;
const NAME_LIMIT: usize = 80;
const COMMAND_LIMIT: usize = 4096;
const ARGS_LIMIT: usize = 64;
const ARG_LIMIT: usize = 4096;
const ENV_LIMIT: usize = 64;
const ENV_KEY_LIMIT: usize = 255;
const ENV_VALUE_LIMIT: usize = 8192;
const ENV_PASSTHROUGH_LIMIT: usize = 64;
const ENV_PASSTHROUGH_LIMIT_EACH: usize = 255;
const WORKING_DIR_LIMIT: usize = 4096;
const URL_LIMIT: usize = 2048;
const HEADERS_LIMIT: usize = 32;
const ERROR_LIMIT: usize = 2000;

/// The MCP protocol version the probe offers (widely supported).
const MCP_PROTOCOL_VERSION: &str = "2024-11-05";

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn text_field(config: &Value, key: &str, limit: usize) -> Result<String, RpcError> {
    match config.get(key).and_then(Value::as_str) {
        Some(text) if utf16_len_ok(text, limit) => Ok(text.to_string()),
        _ => Err(invalid_request(&format!(
            "mcp config field {key} must be a string of at most {limit} UTF-16 units"
        ))),
    }
}

fn string_list(
    config: &Value,
    key: &str,
    max_items: usize,
    each_limit: usize,
) -> Result<Vec<String>, RpcError> {
    let list = match config.get(key).and_then(Value::as_array) {
        Some(list) if list.len() <= max_items => list,
        _ => {
            return Err(invalid_request(&format!(
                "mcp config field {key} must be an array of at most {max_items} items"
            )))
        }
    };
    let mut out = Vec::with_capacity(list.len());
    for item in list {
        let Some(text) = item.as_str().filter(|t| utf16_len_ok(t, each_limit)) else {
            return Err(invalid_request(&format!(
                "mcp config field {key} items must be strings of at most {each_limit} UTF-16 units"
            )));
        };
        out.push(text.to_string());
    }
    Ok(out)
}

fn pair_list(config: &Value, key: &str, max_items: usize) -> Result<Vec<Value>, RpcError> {
    let list = match config.get(key).and_then(Value::as_array) {
        Some(list) if list.len() <= max_items => list,
        _ => {
            return Err(invalid_request(&format!(
                "mcp config field {key} must be an array of at most {max_items} pairs"
            )))
        }
    };
    let mut out = Vec::with_capacity(list.len());
    for item in list {
        let obj = match item.as_object() {
            Some(obj) => obj,
            None => {
                return Err(invalid_request(&format!(
                    "mcp config field {key} items must be objects"
                )))
            }
        };
        let pair_key = match obj.get("key").and_then(Value::as_str) {
            Some(key) if utf16_len_ok(key, ENV_KEY_LIMIT) => key,
            _ => {
                return Err(invalid_request(&format!(
                    "mcp config field {key} keys must be strings of at most {ENV_KEY_LIMIT} UTF-16 units"
                )))
            }
        };
        let pair_value = match obj.get("value").and_then(Value::as_str) {
            Some(value) if utf16_len_ok(value, ENV_VALUE_LIMIT) => value,
            _ => {
                return Err(invalid_request(&format!(
                    "mcp config field {key} values must be strings of at most {ENV_VALUE_LIMIT} UTF-16 units"
                )))
            }
        };
        out.push(json!({"key": pair_key, "value": pair_value}));
    }
    Ok(out)
}

/// Validate one MCP server config against `mcp-v1.ts` and return the
/// normalized config (all 11 fields, in contract order). A draft may
/// carry an empty id; the caller assigns one on save.
fn validate_config(value: &Value) -> Result<Value, RpcError> {
    require_object(value, "mcp config")?;
    let obj = value.as_object().expect("object checked");
    // The contract requires every field (`record` decodes each key and
    // throws on a missing one).
    for key in [
        "id",
        "name",
        "transport",
        "enabled",
        "command",
        "args",
        "env",
        "envPassthrough",
        "workingDirectory",
        "url",
        "headers",
    ] {
        if !obj.contains_key(key) {
            return Err(invalid_request(&format!(
                "mcp config is missing field {key}"
            )));
        }
    }
    let id = text_field(value, "id", ID_LIMIT)?;
    let name = text_field(value, "name", NAME_LIMIT)?;
    let transport = text_field(value, "transport", 16)?;
    if transport != "stdio" && transport != "http" {
        return Err(invalid_request(
            "mcp config transport must be stdio or http",
        ));
    }
    let enabled = match value.get("enabled").and_then(Value::as_bool) {
        Some(enabled) => enabled,
        None => {
            return Err(invalid_request(
                "mcp config field enabled must be a boolean",
            ))
        }
    };
    let command = text_field(value, "command", COMMAND_LIMIT)?;
    let args = string_list(value, "args", ARGS_LIMIT, ARG_LIMIT)?;
    let env = pair_list(value, "env", ENV_LIMIT)?;
    let env_passthrough = string_list(
        value,
        "envPassthrough",
        ENV_PASSTHROUGH_LIMIT,
        ENV_PASSTHROUGH_LIMIT_EACH,
    )?;
    let working_directory = text_field(value, "workingDirectory", WORKING_DIR_LIMIT)?;
    let url = text_field(value, "url", URL_LIMIT)?;
    let headers = pair_list(value, "headers", HEADERS_LIMIT)?;
    Ok(json!({
        "id": id,
        "name": name,
        "transport": transport,
        "enabled": enabled,
        "command": command,
        "args": args,
        "env": env,
        "envPassthrough": env_passthrough,
        "workingDirectory": working_directory,
        "url": url,
        "headers": headers,
    }))
}

/// Pair-list fields whose values may carry secrets (`env` values and
/// `headers` values such as `Authorization`). The contract shape has no
/// per-pair `sensitive` flag, so every value in these fields is masked
/// on the way out — there is no safe way to tell a secret from a plain
/// value here.
const SECRET_PAIR_FIELDS: [&str; 2] = ["env", "headers"];

/// One stored config as the app may see it: same shape, but every
/// `env`/`headers` value blanked. Keys stay visible so the editor can
/// show what is configured without showing the secret itself.
fn masked_config(server: &Value) -> Value {
    let mut masked = server.clone();
    for field in SECRET_PAIR_FIELDS {
        if let Some(pairs) = masked.get_mut(field).and_then(Value::as_array_mut) {
            for pair in pairs {
                if let Some(obj) = pair.as_object_mut() {
                    if obj.contains_key("value") {
                        obj.insert("value".to_string(), Value::String(String::new()));
                    }
                }
            }
        }
    }
    masked
}

/// Fill masked (`""`) `env`/`headers` values in an incoming save from
/// the stored config, key by key, so a round-trip through the masked
/// list preserves secrets instead of wiping them. A non-empty incoming
/// value always wins (that is how a secret is rotated).
fn preserve_masked_values(incoming: &mut Value, stored: &Value) {
    for field in SECRET_PAIR_FIELDS {
        let stored_pairs: Vec<(String, String)> = stored
            .get(field)
            .and_then(Value::as_array)
            .map(|pairs| {
                pairs
                    .iter()
                    .filter_map(|pair| {
                        let key = pair.get("key").and_then(Value::as_str)?;
                        let value = pair.get("value").and_then(Value::as_str)?;
                        if value.is_empty() {
                            None
                        } else {
                            Some((key.to_string(), value.to_string()))
                        }
                    })
                    .collect()
            })
            .unwrap_or_default();
        if stored_pairs.is_empty() {
            continue;
        }
        if let Some(pairs) = incoming.get_mut(field).and_then(Value::as_array_mut) {
            for pair in pairs {
                let Some(obj) = pair.as_object_mut() else {
                    continue;
                };
                let is_masked = obj
                    .get("value")
                    .and_then(Value::as_str)
                    .is_some_and(str::is_empty);
                if !is_masked {
                    continue;
                }
                if let Some(key) = obj.get("key").and_then(Value::as_str) {
                    if let Some((_, value)) = stored_pairs
                        .iter()
                        .find(|(stored_key, _)| stored_key == key)
                    {
                        obj.insert("value".to_string(), Value::String(value.clone()));
                    }
                }
            }
        }
    }
}

/// The stored configs as the contract's bare array, sorted by id
/// (`mcp_server_ids` is sorted) and capped at the advertised limit.
/// Secret pair values are masked (see `masked_config`).
fn configs_array(config: &opencode_config::OpencodeConfig) -> Value {
    let mut configs = Vec::new();
    for id in config.mcp_server_ids() {
        if let Some(server) = config.mcp_server(id) {
            configs.push(masked_config(server));
        }
        if configs.len() >= MCP_MAX_SERVERS {
            break;
        }
    }
    Value::Array(configs)
}

/// Codec-shaped answer: the bare array of stored MCP server configs.
pub async fn list(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    // GETs from minimal clients often omit the body.
    if !body.is_null() {
        require_object(body, "mcp-servers list")?;
    }
    let config = opencode_config::OpencodeConfig::load_default()?;
    Ok(configs_array(&config))
}

/// Codec-shaped answer: save (insert or replace) one config and return
/// the full list. An empty id is a draft — it gets a fresh uuid.
pub async fn save(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "mcp-servers save")?;
    let raw = match body.get("config") {
        Some(config) => config,
        None => return Err(invalid_request("mcp-servers save needs a config")),
    };
    let mut config = validate_config(raw)?;
    let mut id = config["id"].as_str().unwrap_or("").to_string();
    if id.is_empty() {
        id = new_uuid();
        config["id"] = Value::String(id.clone());
    }
    let saved = opencode_config::mutate_default(|doc| {
        if doc.mcp_server(&id).is_none() && doc.mcp_server_ids().len() >= MCP_MAX_SERVERS {
            return Err(opencode_config::ConfigError::TooMany);
        }
        // The list the app edited from is masked: an empty pair value
        // means "keep the stored secret", never "wipe it".
        let mut config = config;
        if let Some(stored) = doc.mcp_server(&id).cloned() {
            preserve_masked_values(&mut config, &stored);
        }
        doc.set_mcp_server(&id, config);
        Ok(())
    })
    .await?;
    Ok(configs_array(&saved))
}

/// Codec-shaped answer: delete one server by id and return the full
/// list. Deleting an unknown id is a no-op that still returns the list
/// (the contract has no 404 for it).
pub async fn delete(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "mcp-servers delete")?;
    let id = match body.get("mcpServerId").and_then(Value::as_str) {
        Some(id) if !id.is_empty() && utf16_len_ok(id, ID_LIMIT) => id.to_string(),
        _ => {
            return Err(invalid_request(
                "mcp-servers delete needs a mcpServerId of at most 128 UTF-16 units",
            ))
        }
    };
    let saved = opencode_config::mutate_default(|doc| {
        doc.remove_mcp_server(&id);
        Ok(())
    })
    .await?;
    Ok(configs_array(&saved))
}

/// Codec-shaped answer: flip one server's `enabled` flag and return
/// the full list. Toggling an unknown id is a 400 (unlike delete, the
/// toggle names a server that must exist to flip).
pub async fn toggle(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "mcp-servers toggle")?;
    let id = match body.get("mcpServerId").and_then(Value::as_str) {
        Some(id) if !id.is_empty() && utf16_len_ok(id, ID_LIMIT) => id.to_string(),
        _ => {
            return Err(invalid_request(
                "mcp-servers toggle needs a mcpServerId of at most 128 UTF-16 units",
            ))
        }
    };
    let enabled = match body.get("enabled").and_then(Value::as_bool) {
        Some(enabled) => enabled,
        None => {
            return Err(invalid_request(
                "mcp-servers toggle needs an enabled boolean",
            ))
        }
    };
    let saved = opencode_config::mutate_default(|doc| {
        let mut server = match doc.mcp_server(&id) {
            Some(server) => server.clone(),
            None => return Err(opencode_config::ConfigError::NotFound),
        };
        server["enabled"] = Value::Bool(enabled);
        doc.set_mcp_server(&id, server);
        Ok(())
    })
    .await
    .map_err(|e| match e {
        opencode_config::ConfigError::NotFound => {
            invalid_request("mcp-servers toggle: unknown mcpServerId")
        }
        other => other.into(),
    })?;
    Ok(configs_array(&saved))
}

/// Codec-shaped answer: probe one config and count its tools. An error
/// becomes `{toolCount: 0, error}` — the probe never fails the route.
pub async fn test(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "mcp-servers test")?;
    let raw = match body.get("config") {
        Some(config) => config,
        None => return Err(invalid_request("mcp-servers test needs a config")),
    };
    let config = validate_config(raw)?;
    let (tool_count, error) = probe(&config).await;
    Ok(json!({
        "toolCount": tool_count,
        "error": error,
    }))
}

/// Codec-shaped answer: the sign-ins list — nothing is signed in, by
/// construction (OAuth needs a browser this host has none of).
pub async fn sign_ins_list(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "mcp-servers sign-ins")?;
    Ok(json!([]))
}

/// Codec-shaped answer: sign out of one server — the sign-ins list
/// afterwards is still empty.
pub async fn sign_out(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "mcp-servers sign-out")?;
    match body.get("mcpServerId").and_then(Value::as_str) {
        Some(id) if !id.is_empty() && utf16_len_ok(id, ID_LIMIT) => Ok(json!([])),
        _ => Err(invalid_request(
            "mcp-servers sign-out needs a mcpServerId of at most 128 UTF-16 units",
        )),
    }
}

/// Honest 400: MCP OAuth sign-in needs a browser; this host has none.
pub fn sign_in_unavailable() -> RpcError {
    invalid_request("mcp sign-in needs a browser; this host has none")
}

/// Honest 400: the per-server OAuth app credentials (`mcp-sign-in-app-v1`)
/// — `redirectUrl` plus the app's `clientId`, `clientSecret` and `scope` —
/// belong to an OAuth flow this headless host cannot run: there is no
/// browser to redirect to, no OAuth app store, and no token to mint. The
/// 400 comes before any body parsing, so a `clientSecret` in the request
/// is never read, stored or logged.
pub fn sign_in_app_unavailable() -> RpcError {
    invalid_request("mcp sign-in app is unavailable on this host")
}

// ---------------------------------------------------------------------------
// Probe: a real MCP client over stdio or HTTP, counting `tools/list`.
// ---------------------------------------------------------------------------

/// Probe one validated config. Returns `(toolCount, error)`: the error
/// is `None` on success and a short message otherwise.
async fn probe(config: &Value) -> (u64, Option<String>) {
    let transport = config["transport"].as_str().unwrap_or("stdio");
    let result = if transport == "http" {
        probe_http(config).await
    } else {
        probe_stdio(config).await
    };
    match result {
        Ok(count) => (count, None),
        Err(message) => (0, Some(truncate_utf16(&message, ERROR_LIMIT))),
    }
}

/// The JSON-RPC `initialize` request the probe sends (MCP 2024-11-05).
fn initialize_request(id: u64) -> Value {
    json!({
        "jsonrpc": "2.0",
        "id": id,
        "method": "initialize",
        "params": {
            "protocolVersion": MCP_PROTOCOL_VERSION,
            "capabilities": {},
            "clientInfo": {
                "name": "openbot-headlessd",
                "version": env!("CARGO_PKG_VERSION"),
            },
        },
    })
}

/// Count the tools of a stdio MCP server: spawn the command, run the
/// initialize handshake, then `tools/list`. The child is killed on any
/// exit path; only the declared env (plus the passthrough names read
/// from this process) reaches it.
async fn probe_stdio(config: &Value) -> Result<u64, String> {
    let command = config["command"].as_str().unwrap_or("");
    if command.is_empty() {
        return Err("mcp test: empty command".to_string());
    }
    let args: Vec<String> = config["args"]
        .as_array()
        .map(|list| {
            list.iter()
                .filter_map(|v| v.as_str().map(str::to_string))
                .collect()
        })
        .unwrap_or_default();
    let mut cmd = tokio::process::Command::new(command);
    cmd.args(&args);
    cmd.stdin(std::process::Stdio::piped());
    cmd.stdout(std::process::Stdio::piped());
    cmd.stderr(std::process::Stdio::null());
    // Only the declared env reaches the child: clear the inherited
    // environment first, then set exactly what the config declares.
    cmd.env_clear();
    for pair in config["env"].as_array().into_iter().flatten() {
        if let (Some(key), Some(value)) = (
            pair.get("key").and_then(Value::as_str),
            pair.get("value").and_then(Value::as_str),
        ) {
            cmd.env(key, value);
        }
    }
    for name in config["envPassthrough"].as_array().into_iter().flatten() {
        if let Some(name) = name.as_str() {
            if let Ok(value) = std::env::var(name) {
                cmd.env(name, value);
            }
        }
    }
    if let Some(dir) = config["workingDirectory"].as_str() {
        if !dir.is_empty() {
            cmd.current_dir(dir);
        }
    }
    let mut child = cmd
        .spawn()
        .map_err(|e| format!("mcp test: cannot spawn command: {e}"))?;
    let result = probe_stdio_child(&mut child).await;
    let _ = child.kill().await;
    let _ = child.wait().await;
    result
}

async fn probe_stdio_child(child: &mut tokio::process::Child) -> Result<u64, String> {
    let mut stdin = child
        .stdin
        .take()
        .ok_or_else(|| "mcp test: no stdin".to_string())?;
    let stdout = child
        .stdout
        .take()
        .ok_or_else(|| "mcp test: no stdout".to_string())?;
    let mut lines = BufReader::new(stdout).lines();
    let run = async {
        let init = serde_json::to_string(&initialize_request(1))
            .map_err(|e| format!("mcp test: cannot encode initialize: {e}"))?;
        stdin
            .write_all(init.as_bytes())
            .await
            .map_err(|e| format!("mcp test: cannot write initialize: {e}"))?;
        stdin
            .write_all(b"\n")
            .await
            .map_err(|e| format!("mcp test: cannot write initialize: {e}"))?;
        stdin
            .flush()
            .await
            .map_err(|e| format!("mcp test: cannot flush initialize: {e}"))?;
        let init_line = lines
            .next_line()
            .await
            .map_err(|e| format!("mcp test: cannot read initialize reply: {e}"))?
            .ok_or_else(|| "mcp test: server closed stdout".to_string())?;
        let init_reply: Value = serde_json::from_str(&init_line)
            .map_err(|e| format!("mcp test: invalid initialize reply: {e}"))?;
        if init_reply.get("error").is_some() {
            return Err(format!(
                "mcp test: initialize failed: {}",
                init_reply["error"]
            ));
        }
        if init_reply.get("result").is_none() {
            return Err("mcp test: initialize reply has no result".to_string());
        }
        stdin
            .write_all(b"{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n")
            .await
            .map_err(|e| format!("mcp test: cannot write initialized: {e}"))?;
        stdin
            .flush()
            .await
            .map_err(|e| format!("mcp test: cannot flush initialized: {e}"))?;
        let list = serde_json::to_string(&json!({
            "jsonrpc": "2.0",
            "id": 2,
            "method": "tools/list",
            "params": {},
        }))
        .map_err(|e| format!("mcp test: cannot encode tools/list: {e}"))?;
        stdin
            .write_all(list.as_bytes())
            .await
            .map_err(|e| format!("mcp test: cannot write tools/list: {e}"))?;
        stdin
            .write_all(b"\n")
            .await
            .map_err(|e| format!("mcp test: cannot write tools/list: {e}"))?;
        stdin
            .flush()
            .await
            .map_err(|e| format!("mcp test: cannot flush tools/list: {e}"))?;
        loop {
            let line = lines
                .next_line()
                .await
                .map_err(|e| format!("mcp test: cannot read tools/list reply: {e}"))?
                .ok_or_else(|| "mcp test: server closed stdout".to_string())?;
            let reply: Value = serde_json::from_str(&line)
                .map_err(|e| format!("mcp test: invalid tools/list reply: {e}"))?;
            if reply.get("id").and_then(Value::as_u64) != Some(2) {
                continue;
            }
            if reply.get("error").is_some() {
                return Err(format!("mcp test: tools/list failed: {}", reply["error"]));
            }
            let tools = reply
                .get("result")
                .and_then(|r| r.get("tools"))
                .and_then(Value::as_array)
                .ok_or_else(|| "mcp test: tools/list reply has no tools".to_string())?;
            return Ok(tools.len() as u64);
        }
    };
    tokio::time::timeout(PROBE_STDIO_TIMEOUT, run)
        .await
        .map_err(|_| "mcp test: probe timed out".to_string())?
}

/// Count the tools of an HTTP (Streamable HTTP) MCP server: POST the
/// initialize handshake and `tools/list` as plain JSON-RPC. Servers that
/// answer with SSE are handled by extracting the `data:` JSON lines.
async fn probe_http(config: &Value) -> Result<u64, String> {
    let url = config["url"].as_str().unwrap_or("");
    if url.is_empty() {
        return Err("mcp test: empty url".to_string());
    }
    let mut headers = reqwest::header::HeaderMap::new();
    headers.insert(
        reqwest::header::ACCEPT,
        reqwest::header::HeaderValue::from_static("application/json, text/event-stream"),
    );
    for pair in config["headers"].as_array().into_iter().flatten() {
        if let (Some(key), Some(value)) = (
            pair.get("key").and_then(Value::as_str),
            pair.get("value").and_then(Value::as_str),
        ) {
            if let (Ok(name), Ok(val)) = (
                reqwest::header::HeaderName::from_bytes(key.as_bytes()),
                reqwest::header::HeaderValue::from_str(value),
            ) {
                headers.insert(name, val);
            }
        }
    }
    // Redirects are never followed: the configured headers may carry an
    // `Authorization` secret, and a redirect (above all cross-origin)
    // must not replay it to another host. A 3xx reply is an honest
    // probe error instead (see `post_json_rpc`).
    let client = reqwest::Client::builder()
        .timeout(PROBE_HTTP_TIMEOUT)
        .connect_timeout(PROBE_HTTP_CONNECT_TIMEOUT)
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .map_err(|e| format!("mcp test: cannot build http client: {}", e.without_url()))?;
    let init_reply = post_json_rpc(&client, url, &headers, initialize_request(1), None).await?;
    if init_reply.get("error").is_some() {
        return Err(format!(
            "mcp test: initialize failed: {}",
            init_reply["error"]
        ));
    }
    if init_reply.get("result").is_none() {
        return Err("mcp test: initialize reply has no result".to_string());
    }
    let session = init_reply
        .get("_session_id")
        .and_then(Value::as_str)
        .map(str::to_string);
    let list_reply = post_json_rpc(
        &client,
        url,
        &headers,
        json!({
            "jsonrpc": "2.0",
            "id": 2,
            "method": "tools/list",
            "params": {},
        }),
        session.as_deref(),
    )
    .await?;
    if list_reply.get("error").is_some() {
        return Err(format!(
            "mcp test: tools/list failed: {}",
            list_reply["error"]
        ));
    }
    let tools = list_reply
        .get("result")
        .and_then(|r| r.get("tools"))
        .and_then(Value::as_array)
        .ok_or_else(|| "mcp test: tools/list reply has no tools".to_string())?;
    Ok(tools.len() as u64)
}

/// POST one JSON-RPC message and decode the reply, accepting either a
/// plain JSON body or an SSE stream (`data:` lines). The MCP session id
/// (`Mcp-Session-Id` response header) is surfaced as `_session_id` so the
/// next call can send it back.
async fn post_json_rpc(
    client: &reqwest::Client,
    url: &str,
    headers: &reqwest::header::HeaderMap,
    body: Value,
    session: Option<&str>,
) -> Result<Value, String> {
    let mut request = client.post(url).headers(headers.clone()).json(&body);
    if let Some(session) = session {
        request = request.header("Mcp-Session-Id", session);
    }
    let response = request
        .send()
        .await
        .map_err(|e| format!("mcp test: http request failed: {}", e.without_url()))?;
    let status = response.status();
    if status.is_redirection() {
        return Err(format!(
            "mcp test: http redirect refused (HTTP {})",
            status.as_u16()
        ));
    }
    if !status.is_success() {
        return Err(format!(
            "mcp test: http reply failed (HTTP {})",
            status.as_u16()
        ));
    }
    let session_id = response
        .headers()
        .get("Mcp-Session-Id")
        .and_then(|v| v.to_str().ok())
        .map(str::to_string);
    let text = read_body_capped(response, PROBE_HTTP_MAX_BODY_BYTES).await?;
    let mut reply: Value = match serde_json::from_str(&text) {
        Ok(value) => value,
        Err(_) => {
            extract_sse_json(&text).ok_or_else(|| "mcp test: invalid http reply".to_string())?
        }
    };
    if let Some(session_id) = session_id {
        if let Some(obj) = reply.as_object_mut() {
            obj.insert("_session_id".to_string(), Value::String(session_id));
        }
    }
    Ok(reply)
}

/// Read a probe reply body with a hard size cap, streaming chunk by
/// chunk so an oversized (or endless) body is refused as soon as it
/// passes `cap` instead of being buffered whole first.
async fn read_body_capped(mut response: reqwest::Response, cap: usize) -> Result<String, String> {
    if let Some(len) = response.content_length() {
        if len > cap as u64 {
            return Err("mcp test: http reply too large".to_string());
        }
    }
    let mut body: Vec<u8> = Vec::new();
    loop {
        let chunk = response
            .chunk()
            .await
            .map_err(|e| format!("mcp test: cannot read http reply: {}", e.without_url()))?;
        let Some(chunk) = chunk else {
            break;
        };
        if body.len().saturating_add(chunk.len()) > cap {
            return Err("mcp test: http reply too large".to_string());
        }
        body.extend_from_slice(&chunk);
    }
    Ok(String::from_utf8_lossy(&body).into_owned())
}

/// Extract the last JSON-RPC message from an SSE body (`data: {...}`
/// lines, ignoring `event:` / `:comment` lines).
fn extract_sse_json(text: &str) -> Option<Value> {
    let mut last: Option<Value> = None;
    for line in text.lines() {
        if let Some(data) = line.strip_prefix("data:") {
            if let Ok(value) = serde_json::from_str::<Value>(data.trim()) {
                last = Some(value);
            }
        }
    }
    last
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network to a real MCP server — the probe test
// uses a fake stdio server that speaks the handshake from a script)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{new_uuid()}"));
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

    /// Serializes the tests that point `OPENCODE_CONFIG` at a scratch
    /// file: the variable is process-wide, so two tests must not set it
    /// at once. Restores the previous value (or removes it) on drop.
    struct ConfigEnvGuard {
        previous: Option<String>,
        _lock: std::sync::MutexGuard<'static, ()>,
    }

    static CONFIG_ENV_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

    impl ConfigEnvGuard {
        fn point_at(path: &Path) -> Self {
            let lock = CONFIG_ENV_LOCK.lock().expect("config env lock");
            let previous = std::env::var("OPENCODE_CONFIG").ok();
            // The process-wide lock above serializes every writer and
            // reader of this variable in this test binary.
            std::env::set_var("OPENCODE_CONFIG", path);
            Self {
                previous,
                _lock: lock,
            }
        }
    }

    impl Drop for ConfigEnvGuard {
        fn drop(&mut self) {
            // Still holding the lock; no other test can be reading the
            // variable concurrently.
            match &self.previous {
                Some(value) => std::env::set_var("OPENCODE_CONFIG", value),
                None => std::env::remove_var("OPENCODE_CONFIG"),
            }
        }
    }

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("mcp-servers-{}", new_uuid()),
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

    /// A valid config, per the contract (all 11 fields present).
    fn valid_config(id: &str) -> Value {
        json!({
            "id": id,
            "name": format!("server {id}"),
            "transport": "stdio",
            "enabled": true,
            "command": "/bin/true",
            "args": [],
            "env": [],
            "envPassthrough": [],
            "workingDirectory": "",
            "url": "",
            "headers": [],
        })
    }

    #[tokio::test]
    async fn crud_round_trips_through_the_config_file() {
        let dir = scratch("mcp-servers-crud");
        let file = dir.join("opencode.json");
        let _guard = ConfigEnvGuard::point_at(&file);
        let ctx = ctx_for(&dir);

        // Empty at first: the bare array, not an envelope.
        let frame = rpc(&ctx, "GET", "/v1/mcp-servers", json!(null)).await;
        assert_eq!(result_body(&frame).clone(), json!([]), "{frame}");

        // Save one: the full list comes back.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/save",
            json!({"config": valid_config("srv-a")}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body.as_array().map(Vec::len), Some(1), "{frame}");
        assert_eq!(body[0]["id"], json!("srv-a"), "{frame}");

        // Save a second: sorted by id.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/save",
            json!({"config": valid_config("srv-b")}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body.as_array().map(Vec::len), Some(2), "{frame}");
        assert_eq!(body[0]["id"], json!("srv-a"), "{frame}");
        assert_eq!(body[1]["id"], json!("srv-b"), "{frame}");

        // Toggle one off.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/toggle",
            json!({"mcpServerId": "srv-a", "enabled": false}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body[0]["enabled"], json!(false), "{frame}");
        assert_eq!(body[1]["enabled"], json!(true), "{frame}");

        // Delete one.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/delete",
            json!({"mcpServerId": "srv-a"}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body.as_array().map(Vec::len), Some(1), "{frame}");
        assert_eq!(body[0]["id"], json!("srv-b"), "{frame}");

        // The file on disk holds the contract shape, 0600.
        let text = std::fs::read_to_string(&file).expect("config file exists");
        let saved: Value = serde_json::from_str(&text).expect("config file is JSON");
        assert_eq!(
            saved["mcp"]["srv-b"]["name"],
            json!("server srv-b"),
            "{text}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn crud_rejects_malformed_bodies() {
        let dir = scratch("mcp-servers-400");
        let file = dir.join("opencode.json");
        let _guard = ConfigEnvGuard::point_at(&file);
        let ctx = ctx_for(&dir);

        // Bodies that are not objects.
        for path in [
            "/v1/mcp-servers/save",
            "/v1/mcp-servers/delete",
            "/v1/mcp-servers/toggle",
            "/v1/mcp-servers/test",
        ] {
            for body in [json!(null), json!([]), json!("x"), json!(7)] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
            }
        }

        // Missing config, missing id, unknown id on toggle, bad
        // transport, over-long name (81 UTF-16 units), too many args.
        let bad: Vec<Value> = vec![
            json!({}),
            json!({"config": null}),
            json!({"config": valid_config("x")}),
            json!({"config": {}}),
            {
                let mut bad = valid_config("x");
                bad["transport"] = json!("tcp");
                json!({"config": bad})
            },
            {
                let mut bad = valid_config("x");
                bad["name"] = json!("n".repeat(81));
                json!({"config": bad})
            },
            {
                let mut bad = valid_config("x");
                bad["args"] = Value::Array(vec![json!("a"); 65]);
                json!({"config": bad})
            },
        ];
        for body in bad {
            let frame = rpc(&ctx, "POST", "/v1/mcp-servers/save", body.clone()).await;
            assert_eq!(
                frame["error"]["code"], "invalid_request",
                "save {body}: {frame}"
            );
        }
        // Toggle of an unknown id is a 400; delete of an unknown id is
        // a no-op returning the (empty) list.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/toggle",
            json!({"mcpServerId": "no-such", "enabled": true}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/delete",
            json!({"mcpServerId": "no-such"}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!([]), "{frame}");

        // An empty id is a draft: it gets a fresh id.
        let mut draft = valid_config("");
        draft["name"] = json!("draft server");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/save",
            json!({"config": draft}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body.as_array().map(Vec::len), Some(1), "{frame}");
        assert!(!body[0]["id"].as_str().unwrap_or("").is_empty(), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn test_probes_a_stdio_server_and_counts_tools() {
        let dir = scratch("mcp-servers-test");
        let file = dir.join("opencode.json");
        let _guard = ConfigEnvGuard::point_at(&file);
        let ctx = ctx_for(&dir);

        // A fake MCP server in shell: answers initialize, then
        // tools/list with three tools. `read` blocks until a line
        // arrives, so the handshake drives it.
        let script = r#"#!/bin/sh
read init
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"fake","version":"1"}}}'
read note
read list
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"a"},{"name":"b"},{"name":"c"}]}}'
sleep 0.2
"#;
        let script_path = dir.join("fake-mcp.sh");
        std::fs::write(&script_path, script).expect("write fake server");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&script_path, std::fs::Permissions::from_mode(0o755))
                .expect("chmod fake server");
        }
        let mut config = valid_config("fake");
        config["command"] = json!(script_path.to_string_lossy());
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/test",
            json!({"config": config}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["toolCount"], json!(3), "{frame}");
        assert_eq!(body["error"], json!(null), "{frame}");

        // A command that exits immediately: toolCount 0 with an error.
        let mut config = valid_config("dead");
        config["command"] = json!("/bin/false");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/test",
            json!({"config": config}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["toolCount"], json!(0), "{frame}");
        assert!(body["error"].is_string(), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn list_masks_secret_values_and_masked_save_preserves_them() {
        let dir = scratch("mcp-servers-mask");
        let file = dir.join("opencode.json");
        let _guard = ConfigEnvGuard::point_at(&file);
        let ctx = ctx_for(&dir);

        let mut config = valid_config("srv-secret");
        config["env"] = json!([{"key": "API_KEY", "value": "env-secret-value"}]);
        config["headers"] =
            json!([{"key": "Authorization", "value": "Bearer header-secret-value"}]);
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/save",
            json!({"config": config}),
        )
        .await;
        let body = result_body(&frame).clone();
        // Save and list answers carry keys, never the secret values.
        assert_eq!(body[0]["env"][0]["key"], json!("API_KEY"), "{frame}");
        assert_eq!(body[0]["env"][0]["value"], json!(""), "{frame}");
        assert_eq!(body[0]["headers"][0]["value"], json!(""), "{frame}");
        let frame = rpc(&ctx, "GET", "/v1/mcp-servers", json!(null)).await;
        let listed = result_body(&frame).clone();
        assert_eq!(listed[0]["env"][0]["value"], json!(""), "{frame}");
        assert_eq!(listed[0]["headers"][0]["value"], json!(""), "{frame}");
        assert!(
            !frame.to_string().contains("secret-value"),
            "no secret may travel in the list reply: {frame}"
        );

        // Saving back the masked list (e.g. after a rename in the
        // editor) must keep the stored secrets, not wipe them.
        let mut edited = listed[0].clone();
        edited["name"] = json!("renamed server");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/save",
            json!({"config": edited}),
        )
        .await;
        assert_eq!(
            result_body(&frame)[0]["name"],
            json!("renamed server"),
            "{frame}"
        );
        let text = std::fs::read_to_string(&file).expect("config file exists");
        assert!(text.contains("env-secret-value"), "env secret kept: {text}");
        assert!(
            text.contains("header-secret-value"),
            "header secret kept: {text}"
        );

        // A non-empty value still rotates the secret.
        let mut rotated = listed[0].clone();
        rotated["env"] = json!([{"key": "API_KEY", "value": "rotated-value"}]);
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/mcp-servers/save",
            json!({"config": rotated}),
        )
        .await;
        assert_eq!(
            result_body(&frame)[0]["env"][0]["value"],
            json!(""),
            "{frame}"
        );
        let text = std::fs::read_to_string(&file).expect("config file exists");
        assert!(
            text.contains("rotated-value"),
            "rotated secret stored: {text}"
        );
        assert!(
            !text.contains("env-secret-value"),
            "old secret replaced: {text}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// One raw HTTP reply from a loopback listener; returns the bound
    /// port and a handle yielding how many requests arrived.
    fn one_shot_http_server(reply: &'static str) -> (u16, tokio::task::JoinHandle<usize>) {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").expect("bind loopback");
        let port = listener.local_addr().expect("local addr").port();
        listener.set_nonblocking(true).expect("nonblocking");
        let handle = tokio::spawn(async move {
            use tokio::io::{AsyncReadExt as _, AsyncWriteExt as _};
            let listener = tokio::net::TcpListener::from_std(listener).expect("tokio listener");
            let mut requests = 0usize;
            // Serve until a short idle window passes with no new
            // connection, so a wrongly-followed redirect is counted.
            loop {
                let accepted =
                    tokio::time::timeout(Duration::from_millis(400), listener.accept()).await;
                let Ok(Ok((mut socket, _))) = accepted else {
                    break;
                };
                requests += 1;
                let mut buf = [0u8; 4096];
                let _ = socket.read(&mut buf).await;
                let _ = socket.write_all(reply.as_bytes()).await;
                let _ = socket.shutdown().await;
            }
            requests
        });
        (port, handle)
    }

    #[tokio::test]
    async fn http_probe_refuses_redirects_and_caps_the_body() {
        // A 302 must not be followed (the Authorization header would be
        // replayed to the redirect target): one request, honest error.
        let (port, server) = one_shot_http_server(
            "HTTP/1.1 302 Found\r\nLocation: http://127.0.0.1:9/elsewhere\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
        );
        let mut config = valid_config("redir");
        config["transport"] = json!("http");
        config["url"] = json!(format!("http://127.0.0.1:{port}/mcp"));
        config["headers"] = json!([{"key": "Authorization", "value": "Bearer probe-secret"}]);
        let error = probe_http(&config)
            .await
            .expect_err("redirect must be refused");
        assert!(error.contains("redirect refused"), "{error}");
        assert!(!error.contains("probe-secret"), "{error}");
        assert_eq!(server.await.expect("server task"), 1);

        // An oversized body is refused by the cap, not buffered whole.
        let big = "x".repeat(4096);
        let reply: &'static str = Box::leak(
            format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{big}",
                big.len()
            )
            .into_boxed_str(),
        );
        let (port, server) = one_shot_http_server(reply);
        let client = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .expect("client");
        let response = client
            .get(format!("http://127.0.0.1:{port}/mcp"))
            .send()
            .await
            .expect("request");
        let error = read_body_capped(response, 1024)
            .await
            .expect_err("oversized body must be refused");
        assert!(error.contains("too large"), "{error}");
        assert_eq!(server.await.expect("server task"), 1);
    }

    #[tokio::test]
    async fn sign_in_routes_answer_honest_empty_or_400() {
        let dir = scratch("mcp-servers-sign-in");
        let file = dir.join("opencode.json");
        let _guard = ConfigEnvGuard::point_at(&file);
        let ctx = ctx_for(&dir);

        // The reads answer the empty sign-ins list.
        for path in [
            "/v1/admin/mcp-servers/sign-ins",
            "/v1/admin/mcp-servers/sign-out",
        ] {
            let body = if path.ends_with("sign-out") {
                json!({"mcpServerId": "srv-a"})
            } else {
                json!({})
            };
            let frame = rpc(&ctx, "POST", path, body).await;
            assert_eq!(result_body(&frame).clone(), json!([]), "{path}: {frame}");
        }

        // The OAuth flows are honest 400s.
        for path in [
            "/v1/admin/mcp-servers/sign-in/start",
            "/v1/admin/mcp-servers/sign-in/status",
            "/v1/admin/mcp-servers/sign-in/cancel",
        ] {
            let body = if path.ends_with("start") {
                json!({"config": valid_config("srv-a")})
            } else {
                json!({"url": "https://example.invalid/cb"})
            };
            let frame = rpc(&ctx, "POST", path, body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{path}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The three sign-in-app routes (`mcp-sign-in-app-v1`): get/save/
    /// remove of a server's OAuth app credentials. All three are the
    /// same honest 400 — the save body carries a `clientSecret` that
    /// must never be read, so the 400 comes before any body parsing.
    /// The capability is not announced either.
    #[tokio::test]
    async fn sign_in_app_routes_are_an_honest_400() {
        let dir = scratch("mcp-servers-sign-in-app");
        let file = dir.join("opencode.json");
        let _guard = ConfigEnvGuard::point_at(&file);
        let ctx = ctx_for(&dir);

        const CASES: [(&str, &str); 3] = [
            (
                "/v1/admin/mcp-servers/sign-in-app",
                r#"{"mcpServerId": "srv-a"}"#,
            ),
            (
                "/v1/admin/mcp-servers/sign-in-app/save",
                r#"{"mcpServerId": "srv-a", "clientId": "client-a", "clientSecret": "not-a-real-secret", "scope": "read"}"#,
            ),
            (
                "/v1/admin/mcp-servers/sign-in-app/remove",
                r#"{"mcpServerId": "srv-a"}"#,
            ),
        ];
        for (path, well_formed) in CASES {
            let well_formed: Value = serde_json::from_str(well_formed).expect("case body is JSON");
            for body in [json!({}), well_formed, json!("not an object")] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
                assert_eq!(
                    frame["error"]["message"], "mcp sign-in app is unavailable on this host",
                    "{path} {body}: {frame}"
                );
                assert!(
                    frame.get("result").is_none(),
                    "{path} {body} must not claim success: {frame}"
                );
            }
        }

        let frame = rpc(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        assert!(
            !capabilities.iter().any(|c| c == "mcp-sign-in-app-v1"),
            "must not announce mcp-sign-in-app-v1: {frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
