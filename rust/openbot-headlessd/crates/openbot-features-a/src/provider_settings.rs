//! Provider settings the app edits (`provider-default-v1`,
//! `provider-use-v1`, `provider-environment-v1`,
//! `provider-detection-v1`, `provider-model-source-v1`).
//!
//! Sources, checked against the fork (`Deivisan/openbot`,
//! `headless-server-mode-0850`):
//! * `provider-default-v1.ts`, `provider-use-v1.ts`,
//!   `provider-environment-v1.ts`, `provider-detection-v1.ts`,
//!   `provider-model-source-v1.ts` (contracts) and the Bun routes
//!   `route-provider-default.ts`, `route-provider-use.ts`,
//!   `route-provider-environment.ts`, `route-provider-detection.ts`,
//!   `route-agents.ts` (model sources).
//!
//! All five capabilities are announced: every route of each file works.
//! State lives in `settings.rs` sections (one JSON file per section,
//! 0600, atomic save, serialised read-modify-write), exactly like the
//! other host settings. No `opencode_config` is created here.
//!
//! Defaults follow the contracts: default provider `{provider: null,
//! model: null}`; provider-use `{off: [every known provider except
//! opencode]}` (only opencode has a runtime on this device);
//! detection `{enabled: true, addresses: [], folders: [],
//! hiddenIds: []}`; model sources come from the live ACP catalog.
//!
//! Security posture (matches the host's current state, see the
//! `security` lane): environment variables marked `sensitive` are
//! stored in the 0600 section file — the Rust host has no encrypted
//! credential store yet, so this repeats the `opencode.json`
//! plaintext-in-0600 posture rather than inventing a cipher here; the
//! keystore migration is a documented follow-up. The read path never
//! returns a sensitive value (`value: ""`, `stored: true` when a
//! secret is stored), so no secret travels to the app. Values a
//! discover-models call receives are used for that one probe and
//! never persisted or logged.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Map, Value};
use std::path::{Path, PathBuf};

/// Known agent providers (`AGENT_PROVIDERS` in
/// `packages/contracts/src/agent-providers.ts`), in fork order.
const AGENT_PROVIDERS: [&str; 18] = [
    "codex",
    "claude",
    "grok",
    "opencode",
    "antigravity",
    "cursor",
    "cline",
    "pi",
    "muse",
    "inception",
    "deepseek",
    "openrouter",
    "hermes",
    "acp",
    "kimi",
    "devin",
    "copilot",
    "mistral",
];

/// Providers whose environment variables the contract serves
/// (`provider-environment-v1.ts`).
const ENV_PROVIDERS: [&str; 3] = ["claude", "codex", "antigravity"];

/// Reserved variable names per environment provider
/// (`PROVIDER_ENVIRONMENT_RESERVED_NAMES` in
/// `ipc-provider-environment.ts`).
const ENV_COMMON_RESERVED: [&str; 4] = ["PATH", "HOME", "NODE_OPTIONS", "OPENBOT_AGENT_PROCESS"];

fn env_reserved(provider: &str) -> &'static [&'static str] {
    match provider {
        "claude" => &[
            "PATH",
            "HOME",
            "NODE_OPTIONS",
            "OPENBOT_AGENT_PROCESS",
            "CLAUDE_CONFIG_DIR",
        ],
        "codex" => &[
            "PATH",
            "HOME",
            "NODE_OPTIONS",
            "OPENBOT_AGENT_PROCESS",
            "CODEX_HOME",
        ],
        "antigravity" => &[
            "PATH",
            "HOME",
            "NODE_OPTIONS",
            "OPENBOT_AGENT_PROCESS",
            "GEMINI_HOME",
            "WSL_DISTRO_NAME",
        ],
        _ => &ENV_COMMON_RESERVED,
    }
}

/// Wire limits (`provider-environment-v1.ts`, `provider-use-v1.ts`,
/// `provider-detection-v1.ts`, `ipc-provider-detection.ts`).
const MAX_ENV_VARIABLES: usize = 32;
const MAX_ENV_NAME: usize = 128;
const MAX_ENV_VALUE: usize = 8192;
const MAX_USE_OFF: usize = 64;
const MAX_MODEL_ID: usize = 160;
const MAX_DETECTION_ENTRIES: usize = 16;
const MAX_DETECTION_HIDDEN: usize = 64;
const MAX_DETECTION_ENTRY: usize = 2048;
const MAX_DETECTED_MODELS: usize = 256;
const MAX_DETECTED_SERVERS: usize = 64;
const MAX_DETECTED_AGENTS: usize = 64;
const MAX_DISCOVER_HEADERS: usize = 32;
const MAX_MODEL_LIST_BODY: usize = 1024 * 1024;
const SCAN_TIMEOUT_MS: u64 = 1500;
const DISCOVER_TIMEOUT_MS: u64 = 8000;

/// Default model servers (`DEFAULT_MODEL_SERVERS` in
/// `ipc-provider-detection.ts`).
const DEFAULT_MODEL_SERVERS: [(&str, &str, &str); 2] = [
    ("ollama", "Ollama", "http://127.0.0.1:11434/v1"),
    ("lmstudio", "LM Studio", "http://127.0.0.1:1234/v1"),
];

/// ACP agent presets (`ACP_AGENT_PRESETS` in
/// `acp-agent-presets.ts`): command + args to look for when scanning
/// folders for agent binaries.
const ACP_AGENT_PRESETS: [(&str, &str, &str, &[&str]); 3] = [
    ("goose", "Goose", "goose", &["acp"]),
    ("qwen", "Qwen Code", "qwen", &["--acp"]),
    ("omp", "Oh My Pi", "omp", &["acp"]),
];

const SECTION_DEFAULT: &str = "provider-default";
const SECTION_USE: &str = "provider-use";
const SECTION_ENVIRONMENT: &str = "provider-environment";
const SECTION_DETECTION: &str = "provider-detection";

/// `OPEN_PROVIDER_ID` (`PROVIDER_ID_PATTERN` in
/// `agent-providers.ts`): `^[a-z][a-z0-9-]{0,63}$`.
fn is_open_provider_id(value: &str) -> bool {
    let mut chars = value.chars();
    match chars.next() {
        Some(first) if first.is_ascii_lowercase() => {}
        _ => return false,
    }
    value.len() <= 64
        && value
            .chars()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-')
}

/// Known agent provider (`isAgentProvider`).
fn is_agent_provider(value: &str) -> bool {
    AGENT_PROVIDERS.contains(&value)
}

/// Environment variable name (`PROVIDER_ENVIRONMENT_NAME_PATTERN`):
/// `^[A-Za-z_][A-Za-z0-9_]*$`, at most 128 chars.
fn is_env_name(value: &str) -> bool {
    let mut chars = value.chars();
    match chars.next() {
        Some(first) if first.is_ascii_alphabetic() || first == '_' => {}
        _ => return false,
    }
    value.len() <= MAX_ENV_NAME && value.chars().all(|c| c.is_ascii_alphanumeric() || c == '_')
}

/// Detection folder (`isDetectionFolder`): absolute, home-relative,
/// bare `~`, or a Windows drive path.
fn is_detection_folder(value: &str) -> bool {
    if value.contains('\0') {
        return false;
    }
    value.starts_with('/')
        || value.starts_with("~/")
        || value == "~"
        || (value.len() >= 3
            && value.as_bytes()[0].is_ascii_alphabetic()
            && value.as_bytes()[1] == b':'
            && (value.as_bytes()[2] == b'\\' || value.as_bytes()[2] == b'/'))
}

/// Hidden id (`HIDDEN_ID_PATTERN`): `^(models|agent):`.
fn is_hidden_id(value: &str) -> bool {
    value.starts_with("models:") || value.starts_with("agent:")
}

/// Nullable model string (`nullable(string(160))` in the codec):
/// null, or a string within the 160 UTF-16-unit budget.
fn decode_model(value: &Value) -> Option<Option<String>> {
    match value {
        Value::Null => Some(None),
        Value::String(text) if utf16_len_ok(text, MAX_MODEL_ID) => Some(Some(text.clone())),
        _ => None,
    }
}

// ---------------------------------------------------------------------------
// provider-default-v1
// ---------------------------------------------------------------------------

#[derive(Clone, Debug, Default)]
struct DefaultProvider {
    provider: Option<String>,
    model: Option<String>,
}

fn load_default(ctx: &Ctx) -> DefaultProvider {
    let doc = settings::load(ctx, SECTION_DEFAULT);
    let provider = doc
        .get("provider")
        .and_then(Value::as_str)
        .filter(|p| is_agent_provider(p))
        .map(str::to_string);
    let model = doc
        .get("model")
        .and_then(Value::as_str)
        .filter(|m| utf16_len_ok(m, MAX_MODEL_ID))
        .map(str::to_string);
    DefaultProvider { provider, model }
}

fn default_snapshot(settings: &DefaultProvider) -> Value {
    json!({
        "provider": settings.provider,
        "model": settings.model,
    })
}

/// `POST /v1/admin/host/default-provider`: the stored default
/// provider and model (both null until set).
pub async fn default_provider(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(default_snapshot(&load_default(ctx)))
}

/// `POST /v1/admin/host/default-provider/update`: persist the
/// default provider (a known agent provider) and model (a model id
/// of at most 160 chars, or null). The Bun route additionally
/// requires a known model id; this host has no static model
/// registry — the live ACP catalog is the registry — so only the
/// codec-level shape is enforced here.
pub async fn update_default_provider(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|p| is_agent_provider(p))
        .ok_or_else(|| invalid_request("invalid default provider"))?;
    let model = body
        .get("model")
        .and_then(decode_model)
        .ok_or_else(|| invalid_request("invalid default model"))?;
    let provider = provider.to_string();
    let saved = settings::mutate(ctx, SECTION_DEFAULT, |doc| {
        let root = doc.as_object_mut().expect("settings doc is an object");
        root.insert("provider".to_string(), json!(provider));
        root.insert("model".to_string(), json!(model));
        Ok(())
    })
    .await?;
    Ok(default_snapshot(&DefaultProvider {
        provider: saved
            .get("provider")
            .and_then(Value::as_str)
            .map(str::to_string),
        model: saved
            .get("model")
            .and_then(Value::as_str)
            .map(str::to_string),
    }))
}

// ---------------------------------------------------------------------------
// provider-use-v1
// ---------------------------------------------------------------------------

/// The off list with its default: every known provider except
/// opencode, the only provider with a runtime on this device.
fn default_off() -> Vec<String> {
    AGENT_PROVIDERS
        .iter()
        .filter(|p| **p != "opencode")
        .map(|p| p.to_string())
        .collect()
}

fn load_off(ctx: &Ctx) -> Vec<String> {
    let doc = settings::load(ctx, SECTION_USE);
    match doc.get("off").and_then(Value::as_array) {
        Some(list) => list
            .iter()
            .filter_map(Value::as_str)
            .filter(|id| is_identifier(id))
            .take(MAX_USE_OFF)
            .map(str::to_string)
            .collect::<Vec<_>>(),
        None => default_off(),
    }
}

fn use_snapshot(off: &[String]) -> Value {
    json!({ "off": off })
}

/// `POST /v1/admin/provider-use/list`: providers switched off.
pub async fn provider_use_list(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(use_snapshot(&load_off(ctx)))
}

/// `POST /v1/admin/provider-use/set`: switch one provider on
/// (`{provider, on: true}` removes it from `off`) or off. Turning
/// a provider on does not make it usable — the host still only runs
/// opencode — it only persists the preference.
pub async fn provider_use_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|p| is_identifier(p))
        .ok_or_else(|| invalid_request("invalid provider"))?;
    let on = body
        .get("on")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("invalid provider use"))?;
    let provider = provider.to_string();
    let saved = settings::mutate(ctx, SECTION_USE, |doc| {
        let root = doc.as_object_mut().expect("settings doc is an object");
        let mut off: Vec<String> = root
            .get("off")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .filter_map(Value::as_str)
                    .filter(|id| is_identifier(id))
                    .map(str::to_string)
                    .collect()
            })
            .unwrap_or_else(default_off);
        if on {
            off.retain(|id| id != &provider);
        } else if !off.iter().any(|id| id == &provider) {
            if off.len() >= MAX_USE_OFF {
                return Err(invalid_request("too many providers off"));
            }
            off.push(provider.clone());
        }
        root.insert("off".to_string(), json!(off));
        Ok(())
    })
    .await?;
    let off: Vec<String> = saved
        .get("off")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(Value::as_str)
                .map(str::to_string)
                .collect()
        })
        .unwrap_or_default();
    Ok(use_snapshot(&off))
}

// ---------------------------------------------------------------------------
// provider-environment-v1
// ---------------------------------------------------------------------------

/// One stored variable. A sensitive variable keeps its secret in
/// the section file (0600, same posture as `opencode.json` today —
/// see the module header); the read path never returns it.
#[derive(Clone, Debug)]
struct StoredVariable {
    name: String,
    sensitive: bool,
    value: Option<String>,
}

fn load_env_stored(ctx: &Ctx, provider: &str) -> Vec<StoredVariable> {
    let doc = settings::load(ctx, SECTION_ENVIRONMENT);
    let Some(list) = doc
        .get("providers")
        .and_then(|p| p.get(provider))
        .and_then(Value::as_array)
    else {
        return Vec::new();
    };
    let mut out = Vec::new();
    for item in list.iter().take(MAX_ENV_VARIABLES) {
        let Some(name) = item.get("name").and_then(Value::as_str) else {
            continue;
        };
        if !is_env_name(name) {
            continue;
        }
        let sensitive = item
            .get("sensitive")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        let value = item
            .get("value")
            .and_then(Value::as_str)
            .map(str::to_string);
        out.push(StoredVariable {
            name: name.to_string(),
            sensitive,
            value,
        });
    }
    out
}

/// The read shape: a sensitive variable never carries its value
/// (`value: ""`); `stored` says whether a secret is stored for it.
/// A non-sensitive variable carries its value and `stored: false`.
fn environment_snapshot(provider: &str, stored: &[StoredVariable]) -> Value {
    let variables: Vec<Value> = stored
        .iter()
        .map(|var| {
            if var.sensitive {
                json!({
                    "name": var.name,
                    "value": "",
                    "sensitive": true,
                    "stored": var.value.is_some(),
                })
            } else {
                json!({
                    "name": var.name,
                    "value": var.value.clone().unwrap_or_default(),
                    "sensitive": false,
                    "stored": false,
                })
            }
        })
        .collect();
    json!({ "provider": provider, "variables": variables })
}

/// `POST /v1/admin/host/provider-environment`: the stored
/// variables of one provider (claude, codex or antigravity).
pub async fn provider_environment(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|p| ENV_PROVIDERS.contains(p))
        .ok_or_else(|| invalid_request("invalid provider environment"))?;
    let stored = load_env_stored(ctx, provider);
    Ok(environment_snapshot(provider, &stored))
}

/// One input variable after the malformed items are dropped: the
/// Bun route drops items whose name is not a string, whose
/// `sensitive` is not a boolean, or whose value is neither a string
/// nor null, then validates the rest.
struct EnvInput {
    name: String,
    value: Option<String>,
    sensitive: bool,
}

fn decode_env_input(body: &Value) -> Option<Vec<EnvInput>> {
    let list = body.get("variables").and_then(Value::as_array)?;
    if list.len() > MAX_ENV_VARIABLES {
        return None;
    }
    let mut out = Vec::new();
    for item in list {
        let Some(name) = item.get("name").and_then(Value::as_str) else {
            continue;
        };
        let Some(sensitive) = item.get("sensitive").and_then(Value::as_bool) else {
            continue;
        };
        let value = match item.get("value") {
            None | Some(Value::Null) => None,
            Some(Value::String(text)) => Some(text.clone()),
            Some(_) => continue,
        };
        out.push(EnvInput {
            name: name.to_string(),
            value,
            sensitive,
        });
    }
    Some(out)
}

/// `POST /v1/admin/host/provider-environment/update`: replace one
/// provider's variables. Names are trimmed; an invalid, reserved
/// or duplicate name, an over-long value, or a null value with no
/// previous secret to keep is rejected. A null value for a
/// sensitive variable keeps the stored secret.
pub async fn update_provider_environment(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|p| ENV_PROVIDERS.contains(p))
        .ok_or_else(|| invalid_request("invalid provider environment"))?;
    let inputs = decode_env_input(body).ok_or_else(|| invalid_request("invalid variables"))?;
    let provider = provider.to_string();
    let saved = settings::mutate(ctx, SECTION_ENVIRONMENT, |doc| {
        let previous = {
            let root = doc.as_object().expect("settings doc is an object");
            root.get("providers")
                .and_then(|p| p.get(&provider))
                .and_then(Value::as_array)
                .map(|list| {
                    list.iter()
                        .filter_map(|item| {
                            let name = item.get("name")?.as_str()?.to_string();
                            let sensitive = item
                                .get("sensitive")
                                .and_then(Value::as_bool)
                                .unwrap_or(false);
                            let value = item
                                .get("value")
                                .and_then(Value::as_str)
                                .map(str::to_string);
                            Some(StoredVariable {
                                name,
                                sensitive,
                                value,
                            })
                        })
                        .collect::<Vec<_>>()
                })
                .unwrap_or_default()
        };
        let mut names: Vec<String> = Vec::new();
        let mut next: Vec<StoredVariable> = Vec::new();
        for input in &inputs {
            let name = input.name.trim().to_string();
            if !is_env_name(&name) {
                return Err(invalid_request("invalid variable name"));
            }
            if env_reserved(&provider).contains(&name.as_str()) {
                return Err(invalid_request("reserved variable name"));
            }
            if names.iter().any(|n| n == &name) {
                return Err(invalid_request("duplicate variable name"));
            }
            if let Some(value) = &input.value {
                if !utf16_len_ok(value, MAX_ENV_VALUE) {
                    return Err(invalid_request("variable value too long"));
                }
            }
            names.push(name.clone());
            let value = match (&input.value, input.sensitive) {
                (Some(value), _) => Some(value.clone()),
                (None, true) => Some(
                    previous
                        .iter()
                        .find(|prev| prev.name == name && prev.sensitive)
                        .and_then(|prev| prev.value.clone())
                        .ok_or_else(|| invalid_request("missing variable value"))?,
                ),
                (None, false) => return Err(invalid_request("missing variable value")),
            };
            next.push(StoredVariable {
                name,
                sensitive: input.sensitive,
                value,
            });
        }
        let root = doc.as_object_mut().expect("settings doc is an object");
        let mut providers = root
            .get("providers")
            .and_then(Value::as_object)
            .cloned()
            .unwrap_or_default();
        let stored_list: Vec<Value> = next
            .iter()
            .map(|var| {
                let mut obj = Map::new();
                obj.insert("name".to_string(), json!(var.name));
                obj.insert("sensitive".to_string(), json!(var.sensitive));
                if let Some(value) = &var.value {
                    obj.insert("value".to_string(), json!(value));
                }
                Value::Object(obj)
            })
            .collect();
        providers.insert(provider.clone(), Value::Array(stored_list));
        root.insert("providers".to_string(), Value::Object(providers));
        Ok(())
    })
    .await?;
    let stored = {
        let list = saved
            .get("providers")
            .and_then(|p| p.get(&provider))
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let mut out = Vec::new();
        for item in &list {
            let Some(name) = item.get("name").and_then(Value::as_str) else {
                continue;
            };
            let sensitive = item
                .get("sensitive")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let value = item
                .get("value")
                .and_then(Value::as_str)
                .map(str::to_string);
            out.push(StoredVariable {
                name: name.to_string(),
                sensitive,
                value,
            });
        }
        out
    };
    Ok(environment_snapshot(&provider, &stored))
}

// ---------------------------------------------------------------------------
// provider-detection-v1: settings
// ---------------------------------------------------------------------------

#[derive(Clone, Debug)]
struct DetectionSettings {
    enabled: bool,
    addresses: Vec<String>,
    folders: Vec<String>,
    hidden_ids: Vec<String>,
}

impl Default for DetectionSettings {
    fn default() -> Self {
        Self {
            enabled: true,
            addresses: Vec::new(),
            folders: Vec::new(),
            hidden_ids: Vec::new(),
        }
    }
}

fn load_detection(ctx: &Ctx) -> DetectionSettings {
    let doc = settings::load(ctx, SECTION_DETECTION);
    let mut settings = DetectionSettings::default();
    if let Some(enabled) = doc.get("enabled").and_then(Value::as_bool) {
        settings.enabled = enabled;
    }
    for (key, limit) in [
        ("addresses", MAX_DETECTION_ENTRIES),
        ("folders", MAX_DETECTION_ENTRIES),
        ("hiddenIds", MAX_DETECTION_HIDDEN),
    ] {
        if let Some(list) = doc.get(key).and_then(Value::as_array) {
            let entries: Vec<String> = list
                .iter()
                .filter_map(Value::as_str)
                .filter(|entry| utf16_len_ok(entry, MAX_DETECTION_ENTRY))
                .take(limit)
                .map(str::to_string)
                .collect();
            match key {
                "addresses" => settings.addresses = entries,
                "folders" => settings.folders = entries,
                _ => settings.hidden_ids = entries,
            }
        }
    }
    settings
}

fn detection_snapshot(settings: &DetectionSettings) -> Value {
    json!({
        "enabled": settings.enabled,
        "addresses": settings.addresses,
        "folders": settings.folders,
        "hiddenIds": settings.hidden_ids,
    })
}

/// One settings list, parsed like the Bun
/// `parseProviderDetectionSettings`: entries must be strings within
/// the entry budget, are trimmed, empty ones are skipped,
/// duplicates are dropped, and each must pass `check`.
fn parse_detection_list(
    value: &Value,
    limit: usize,
    check: fn(&str) -> bool,
) -> Option<Vec<String>> {
    let list = value.as_array()?;
    if list.len() > limit {
        return None;
    }
    let mut out: Vec<String> = Vec::new();
    for entry in list {
        let text = entry.as_str()?;
        if !utf16_len_ok(text, MAX_DETECTION_ENTRY) {
            return None;
        }
        let trimmed = text.trim();
        if trimmed.is_empty() {
            continue;
        }
        if !check(trimmed) {
            return None;
        }
        if !out.iter().any(|item| item == trimmed) {
            out.push(trimmed.to_string());
        }
    }
    Some(out)
}

/// Endpoint key (`customProviderEndpointKey` in
/// `ipc-provider-detection.ts`): scheme, loopback-normalised host,
/// non-default port, path without trailing slashes. None when the
/// address is not an http(s) URL.
fn endpoint_key(address: &str) -> Option<String> {
    let url = reqwest::Url::parse(address.trim()).ok()?;
    if url.scheme() != "http" && url.scheme() != "https" {
        return None;
    }
    if !url.username().is_empty() || url.password().is_some() {
        return None;
    }
    let host = url.host_str()?.to_ascii_lowercase();
    let host = match host.as_str() {
        "localhost" | "127.0.0.1" | "::1" => "127.0.0.1".to_string(),
        other => other.to_string(),
    };
    let port = match url.port() {
        Some(port) => format!(":{port}"),
        None => String::new(),
    };
    let path = url.path().trim_end_matches('/');
    Some(format!("{}://{}{}{}", url.scheme(), host, port, path))
}

fn is_scan_address(value: &str) -> bool {
    endpoint_key(value).is_some()
}

fn decode_detection_settings(body: &Value) -> Option<DetectionSettings> {
    let enabled = body.get("enabled").and_then(Value::as_bool)?;
    let addresses = parse_detection_list(
        body.get("addresses")?,
        MAX_DETECTION_ENTRIES,
        is_scan_address,
    )?;
    let folders = parse_detection_list(
        body.get("folders")?,
        MAX_DETECTION_ENTRIES,
        is_detection_folder,
    )?;
    let hidden_ids =
        parse_detection_list(body.get("hiddenIds")?, MAX_DETECTION_HIDDEN, is_hidden_id)?;
    Some(DetectionSettings {
        enabled,
        addresses,
        folders,
        hidden_ids,
    })
}

/// `POST /v1/admin/provider-detection/settings`: the stored
/// detection settings.
pub async fn detection_settings(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Ok(detection_snapshot(&load_detection(ctx)))
}

/// `POST /v1/admin/provider-detection/settings/update`: persist
/// the detection settings (validated like the Bun parse: http(s)
/// addresses without credentials, detection folders, `models:` /
/// `agent:` hidden ids).
pub async fn update_detection_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let next = decode_detection_settings(body)
        .ok_or_else(|| invalid_request("invalid detection settings"))?;
    let saved = settings::mutate(ctx, SECTION_DETECTION, |doc| {
        let root = doc.as_object_mut().expect("settings doc is an object");
        root.insert("enabled".to_string(), json!(next.enabled));
        root.insert("addresses".to_string(), json!(next.addresses));
        root.insert("folders".to_string(), json!(next.folders));
        root.insert("hiddenIds".to_string(), json!(next.hidden_ids));
        Ok(())
    })
    .await?;
    Ok(detection_snapshot(&DetectionSettings {
        enabled: saved
            .get("enabled")
            .and_then(Value::as_bool)
            .unwrap_or(true),
        addresses: saved
            .get("addresses")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .filter_map(Value::as_str)
                    .map(str::to_string)
                    .collect()
            })
            .unwrap_or_default(),
        folders: saved
            .get("folders")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .filter_map(Value::as_str)
                    .map(str::to_string)
                    .collect()
            })
            .unwrap_or_default(),
        hidden_ids: saved
            .get("hiddenIds")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .filter_map(Value::as_str)
                    .map(str::to_string)
                    .collect()
            })
            .unwrap_or_default(),
    }))
}

// ---------------------------------------------------------------------------
// provider-detection-v1: scans
// ---------------------------------------------------------------------------

/// One detected model (`DetectedModel` in
/// `ipc-provider-detection.ts`): the id plus whatever optional
/// detail the server's model entry carries.
fn model_details(entry: &Map<String, Value>) -> Map<String, Value> {
    let mut out = Map::new();
    let limit = entry
        .get("limit")
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    let top_provider = entry
        .get("top_provider")
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    let context_window = [
        limit.get("context"),
        entry.get("context_length"),
        entry.get("max_model_len"),
    ]
    .into_iter()
    .flatten()
    .find_map(|value| {
        let n = value.as_i64()?;
        (1024..=100_000_000).contains(&n).then_some(n)
    });
    if let Some(n) = context_window {
        out.insert("contextWindow".to_string(), json!(n));
    }
    let max_output = [
        limit.get("output"),
        top_provider.get("max_completion_tokens"),
    ]
    .into_iter()
    .flatten()
    .find_map(|value| {
        let n = value.as_i64()?;
        (256..=1_000_000).contains(&n).then_some(n)
    });
    if let (Some(window), Some(max)) = (context_window, max_output) {
        if max < window {
            out.insert("maxOutput".to_string(), json!(max));
        }
    }
    let listed_inputs = [
        entry.get("modalities").and_then(|m| m.get("input")),
        entry
            .get("architecture")
            .and_then(|a| a.get("input_modalities")),
    ]
    .into_iter()
    .flatten()
    .find(|value| value.is_array());
    if let Some(Value::Array(names)) = listed_inputs {
        let mut inputs: Vec<&str> = Vec::new();
        for name in names.iter().filter_map(Value::as_str) {
            let kind = match name {
                "image" => "image",
                "pdf" | "file" => "pdf",
                _ => continue,
            };
            if !inputs.contains(&kind) {
                inputs.push(kind);
            }
        }
        if !inputs.is_empty() {
            // Contract order: image, then pdf.
            inputs.sort_by_key(|kind| match *kind {
                "image" => 0,
                _ => 1,
            });
            out.insert("inputs".to_string(), json!(inputs));
        }
    }
    let listed_efforts = [
        entry
            .get("reasoning")
            .and_then(|r| r.get("supported_efforts")),
        entry.get("reasoning_efforts"),
    ]
    .into_iter()
    .flatten()
    .find(|value| value.is_array());
    if let Some(Value::Array(names)) = listed_efforts {
        const EFFORTS: [&str; 7] = ["none", "minimal", "low", "medium", "high", "xhigh", "max"];
        let efforts: Vec<&str> = EFFORTS
            .iter()
            .copied()
            .filter(|effort| names.iter().any(|name| name.as_str() == Some(*effort)))
            .collect();
        if !efforts.is_empty() {
            out.insert("reasoningEfforts".to_string(), json!(efforts));
        }
    }
    out
}

/// Parse an OpenAI-compatible `/v1/models` `data` array into
/// detected models (dedup by id, at most 256, id trimmed and
/// non-empty within the 128-unit budget).
fn parse_model_list(data: &[Value]) -> Vec<Value> {
    let mut seen: Vec<String> = Vec::new();
    let mut models: Vec<Value> = Vec::new();
    for entry in data {
        if models.len() >= MAX_DETECTED_MODELS {
            break;
        }
        let Some(obj) = entry.as_object() else {
            continue;
        };
        let Some(raw_id) = obj.get("id").and_then(Value::as_str) else {
            continue;
        };
        let id = raw_id.trim();
        if id.is_empty() || !utf16_len_ok(id, 128) || seen.iter().any(|seen| seen == id) {
            continue;
        }
        seen.push(id.to_string());
        let mut model = model_details(obj);
        model.insert("id".to_string(), json!(id));
        models.push(Value::Object(model));
    }
    models
}

/// `{baseUrl}/models` for an OpenAI-compatible server.
fn models_url(base_url: &str) -> Option<reqwest::Url> {
    let mut url = reqwest::Url::parse(base_url.trim()).ok()?;
    if url.scheme() != "http" && url.scheme() != "https" {
        return None;
    }
    let path = url.path().trim_end_matches('/').to_string();
    url.set_path(&format!("{path}/models"));
    Some(url)
}

/// Probe one model server: `GET {baseUrl}/models` with an
/// optional bearer key and headers, a 1 MB body cap, redirects
/// refused. Any failure (unreachable, timeout, non-2xx, bad
/// envelope) is `Err(())` — the caller drops the server.
async fn probe_models(
    client: &reqwest::Client,
    base_url: &str,
    api_key: Option<&str>,
    headers: &[(String, String)],
) -> Result<Vec<Value>, ()> {
    let url = models_url(base_url).ok_or(())?;
    let mut request = client.get(url).header("accept", "application/json");
    if let Some(key) = api_key {
        request = request.header("authorization", format!("Bearer {key}"));
    }
    for (name, value) in headers {
        request = request.header(name.as_str(), value.as_str());
    }
    let response = request.send().await.map_err(|_| ())?;
    if !response.status().is_success() {
        return Err(());
    }
    if let Some(len) = response.content_length() {
        if len as usize > MAX_MODEL_LIST_BODY {
            return Err(());
        }
    }
    let bytes = response.bytes().await.map_err(|_| ())?;
    if bytes.len() > MAX_MODEL_LIST_BODY {
        return Err(());
    }
    let parsed: Value = serde_json::from_slice(&bytes).map_err(|_| ())?;
    let data = parsed.get("data").and_then(Value::as_array).ok_or(())?;
    Ok(parse_model_list(data))
}

fn probe_client(timeout_ms: u64) -> Result<reqwest::Client, ()> {
    reqwest::Client::builder()
        .timeout(std::time::Duration::from_millis(timeout_ms))
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .map_err(|_| ())
}

/// Server id suggestion (`suggestServerId` in
/// `provider-detection.ts`): slugify the base, dedup against the
/// ids already taken with a `-2`, `-3`, … suffix.
fn suggest_server_id(base: &str, taken: &[String]) -> String {
    let mut stem: String = base
        .to_ascii_lowercase()
        .chars()
        .map(|c| if c.is_ascii_alphanumeric() { c } else { '-' })
        .collect();
    while stem.starts_with('-') {
        stem.remove(0);
    }
    while stem.ends_with('-') {
        stem.pop();
    }
    if stem.len() > 124 {
        stem.truncate(124);
        while stem.ends_with('-') {
            stem.pop();
        }
    }
    if stem.is_empty() {
        stem = "server".to_string();
    }
    let mut candidate = stem.clone();
    let mut suffix = 2;
    while taken.iter().any(|taken| taken == &candidate)
        || !is_open_provider_id(&candidate) && !is_identifier(&candidate)
    {
        candidate = format!("{stem}-{suffix}");
        suffix += 1;
    }
    candidate
}

/// Scan targets: the two default servers plus the configured
/// addresses, deduplicated by endpoint key.
fn scan_targets(addresses: &[String]) -> Vec<(String, String, String)> {
    let mut targets: Vec<(String, String, String)> = Vec::new();
    let mut keys: Vec<String> = Vec::new();
    let mut add = |id: &str, name: &str, base_url: &str| {
        let Some(key) = endpoint_key(base_url) else {
            return;
        };
        if keys.iter().any(|seen| seen == &key) {
            return;
        }
        keys.push(key);
        targets.push((id.to_string(), name.to_string(), base_url.to_string()));
    };
    for (id, name, base_url) in DEFAULT_MODEL_SERVERS {
        add(id, name, base_url);
    }
    for address in addresses {
        let trimmed = address.trim();
        if trimmed.is_empty() {
            continue;
        }
        let Some(url) = reqwest::Url::parse(trimmed).ok() else {
            continue;
        };
        let port = match url.port() {
            Some(port) => port.to_string(),
            None => url.scheme().to_string(),
        };
        let host = url.host_str().unwrap_or_default();
        add(&format!("server-{host}-{port}"), host, trimmed);
    }
    targets
}

/// `POST /v1/admin/provider-detection/scan-model-servers`: probe
/// the default servers and the configured addresses (1.5 s each,
/// concurrently); unreachable servers are dropped silently.
pub async fn scan_model_servers(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let settings = load_detection(ctx);
    if !settings.enabled {
        return Ok(json!({ "servers": [] }));
    }
    let targets = scan_targets(&settings.addresses);
    let client =
        probe_client(SCAN_TIMEOUT_MS).map_err(|_| RpcError::host_error("probe unavailable"))?;
    let probes = targets.iter().map(|(_, _, base_url)| {
        let client = client.clone();
        let base_url = base_url.clone();
        async move { probe_models(&client, &base_url, None, &[]).await }
    });
    let results = futures_util::future::join_all(probes).await;
    let mut taken: Vec<String> = Vec::new();
    let mut servers: Vec<Value> = Vec::new();
    for ((base_id, name, base_url), result) in targets.into_iter().zip(results) {
        if servers.len() >= MAX_DETECTED_SERVERS {
            break;
        }
        let Ok(models) = result else {
            continue;
        };
        let id = suggest_server_id(&base_id, &taken);
        taken.push(id.clone());
        servers.push(json!({
            "id": id,
            "name": name,
            "baseUrl": base_url,
            "models": models,
        }));
    }
    Ok(json!({ "servers": servers }))
}

/// Expand a detection folder: `~` and `~/…` resolve against
/// `$HOME`; anything else is used as-is.
fn expand_folder(folder: &str) -> Option<PathBuf> {
    if folder == "~" {
        let home = std::env::var("HOME").ok()?;
        if home.is_empty() {
            return None;
        }
        return Some(PathBuf::from(home));
    }
    if let Some(rest) = folder.strip_prefix("~/") {
        let home = std::env::var("HOME").ok()?;
        if home.is_empty() {
            return None;
        }
        return Some(PathBuf::from(home).join(rest));
    }
    Some(PathBuf::from(folder))
}

#[cfg(unix)]
fn is_executable_file(path: &Path) -> bool {
    use std::os::unix::fs::PermissionsExt;
    match std::fs::metadata(path) {
        Ok(meta) => meta.is_file() && meta.permissions().mode() & 0o111 != 0,
        Err(_) => false,
    }
}

#[cfg(not(unix))]
fn is_executable_file(path: &Path) -> bool {
    std::fs::metadata(path)
        .map(|meta| meta.is_file())
        .unwrap_or(false)
}

fn lookup_command(command: &str, folders: &[PathBuf]) -> Option<PathBuf> {
    for folder in folders {
        let candidate = folder.join(command);
        if is_executable_file(&candidate) {
            return Some(candidate);
        }
    }
    if let Ok(path_var) = std::env::var("PATH") {
        for dir in std::env::split_paths(&path_var) {
            let candidate = dir.join(command);
            if is_executable_file(&candidate) {
                return Some(candidate);
            }
        }
    }
    None
}

/// `POST /v1/admin/provider-detection/scan-agents`: look for the
/// known ACP agent binaries in the configured folders, then on
/// `PATH`. A binary found nowhere is simply absent from the list.
pub async fn scan_agents(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let settings = load_detection(ctx);
    if !settings.enabled {
        return Ok(json!({ "agents": [] }));
    }
    let folders: Vec<PathBuf> = settings
        .folders
        .iter()
        .filter_map(|folder| expand_folder(folder))
        .collect();
    let mut taken: Vec<String> = Vec::new();
    let mut seen: Vec<PathBuf> = Vec::new();
    let mut agents: Vec<Value> = Vec::new();
    for (id, name, command, args) in ACP_AGENT_PRESETS {
        if agents.len() >= MAX_DETECTED_AGENTS {
            break;
        }
        let Some(found) = lookup_command(command, &folders) else {
            continue;
        };
        if seen.iter().any(|seen| seen == &found) {
            continue;
        }
        seen.push(found.clone());
        let mut agent_id = id.to_string();
        let mut suffix = 2;
        while taken.iter().any(|taken| taken == &agent_id) {
            agent_id = format!("{id}-{suffix}");
            suffix += 1;
        }
        taken.push(agent_id.clone());
        agents.push(json!({
            "id": agent_id,
            "name": name,
            "command": found.to_string_lossy(),
            "args": args,
        }));
    }
    Ok(json!({ "agents": agents }))
}

/// Header name validation (HTTP token chars) for discover-models
/// headers: a name reqwest cannot send is rejected, not silently
/// dropped.
fn is_header_name(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value.bytes().all(|b| {
            b.is_ascii_alphanumeric()
                || matches!(
                    b,
                    b'!' | b'#'
                        | b'$'
                        | b'%'
                        | b'&'
                        | b'\''
                        | b'*'
                        | b'+'
                        | b'-'
                        | b'.'
                        | b'^'
                        | b'_'
                        | b'`'
                        | b'|'
                        | b'~'
                )
        })
}

/// `POST /v1/admin/provider-detection/discover-models`: probe one
/// base URL for its model list (8 s). The key and headers are used
/// for this one probe only — never persisted, never logged. A
/// failed probe is a 409, like the Bun route. `savedProviderId`
/// is accepted and ignored: there is no custom provider store yet
/// (lane C) to reuse credentials from.
pub async fn discover_models(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    let base_url = body
        .get("baseUrl")
        .and_then(Value::as_str)
        .filter(|url| utf16_len_ok(url, MAX_DETECTION_ENTRY))
        .filter(|url| endpoint_key(url).is_some())
        .ok_or_else(|| invalid_request("invalid base URL"))?;
    let api_key = match body.get("apiKey") {
        None | Some(Value::Null) => None,
        Some(Value::String(text)) if utf16_len_ok(text, 4096) => Some(text.as_str()),
        Some(_) => return Err(invalid_request("invalid API key")),
    };
    let headers_value = body.get("headers").and_then(Value::as_array);
    let mut headers: Vec<(String, String)> = Vec::new();
    if let Some(list) = headers_value {
        if list.len() > MAX_DISCOVER_HEADERS {
            return Err(invalid_request("too many headers"));
        }
        for item in list {
            let Some(name) = item.get("name").and_then(Value::as_str) else {
                return Err(invalid_request("invalid header"));
            };
            let Some(value) = item.get("value").and_then(Value::as_str) else {
                return Err(invalid_request("invalid header"));
            };
            if !is_header_name(name) || !utf16_len_ok(value, 4096) {
                return Err(invalid_request("invalid header"));
            }
            if !value.is_empty() {
                headers.push((name.to_string(), value.to_string()));
            }
        }
    }
    if let Some(saved) = body.get("savedProviderId") {
        if !saved.as_str().is_some_and(is_identifier) {
            return Err(invalid_request("invalid saved provider"));
        }
    }
    let client =
        probe_client(DISCOVER_TIMEOUT_MS).map_err(|_| RpcError::host_error("probe unavailable"))?;
    let models = probe_models(&client, base_url, api_key, &headers)
        .await
        .map_err(|_| RpcError::new("discovery_failed", "model discovery failed", 409))?;
    Ok(json!({ "models": models }))
}

// ---------------------------------------------------------------------------
// provider-model-source-v1
// ---------------------------------------------------------------------------

/// `POST /v1/providers/model-sources`: where the host's models come
/// from. Each upstream provider prefix of the live ACP catalog
/// reports `{kind: "provider", name}`; the host provider itself
/// (`opencode`) reports `{kind: "catalog"}` — its models come from
/// the opencode model catalog. No catalog, no sources.
pub async fn model_sources(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let entries = acp_model_entries(ctx);
    if entries.is_empty() {
        return Ok(json!({ "sources": [] }));
    }
    let mut providers: Vec<String> = Vec::new();
    for (id, _) in &entries {
        let Some((prefix, _)) = id.split_once('/') else {
            continue;
        };
        if prefix.is_empty() || prefix == "opencode" {
            continue;
        }
        if !providers.iter().any(|seen| seen == prefix) {
            providers.push(prefix.to_string());
        }
    }
    let mut sources: Vec<Value> = providers
        .iter()
        .take(64)
        .map(|provider| {
            json!({
                "provider": provider,
                "source": { "kind": "provider", "name": provider },
            })
        })
        .collect();
    sources.push(json!({
        "provider": "opencode",
        "source": { "kind": "catalog" },
    }));
    Ok(json!({ "sources": sources }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::io::{Read, Write};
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

    /// One RPC round-trip through the real dispatch, like the
    /// `agent_access` tests.
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("provider-settings-{}", new_uuid()),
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

    fn error_code(frame: &Value) -> &str {
        frame["error"]["code"].as_str().unwrap_or("")
    }

    fn error_status(frame: &Value) -> u64 {
        frame["error"]["status"].as_u64().unwrap_or(0)
    }

    /// A tiny HTTP server answering every request with one canned
    /// JSON body; returns the bound port. Serves until `deadline`.
    fn serve_canned(body: &'static str, requests: usize) -> u16 {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").expect("bind test server");
        let port = listener.local_addr().expect("local addr").port();
        listener.set_nonblocking(true).expect("nonblocking");
        std::thread::spawn(move || {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
            let mut served = 0;
            while served < requests && std::time::Instant::now() < deadline {
                match listener.accept() {
                    Ok((mut stream, _)) => {
                        let mut buf = [0u8; 4096];
                        let _ = stream.read(&mut buf);
                        let response = format!(
                            "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                            body.len(),
                            body
                        );
                        let _ = stream.write_all(response.as_bytes());
                        served += 1;
                    }
                    Err(_) => std::thread::sleep(std::time::Duration::from_millis(5)),
                }
            }
        });
        port
    }

    #[tokio::test]
    async fn default_provider_round_trip_and_validation() {
        let dir = scratch("provider-default");
        let ctx = ctx_for(&dir);
        let settings = rpc(&ctx, "/v1/admin/host/default-provider", json!({})).await;
        assert_eq!(
            result_body(&settings),
            &json!({"provider": null, "model": null})
        );
        let updated = rpc(
            &ctx,
            "/v1/admin/host/default-provider/update",
            json!({"provider": "opencode", "model": "anthropic/claude-sonnet-4-20250514"}),
        )
        .await;
        assert_eq!(
            result_body(&updated),
            &json!({"provider": "opencode", "model": "anthropic/claude-sonnet-4-20250514"})
        );
        let again = rpc(&ctx, "/v1/admin/host/default-provider", json!({})).await;
        assert_eq!(result_body(&again), result_body(&updated));
        let nulled = rpc(
            &ctx,
            "/v1/admin/host/default-provider/update",
            json!({"provider": "claude", "model": null}),
        )
        .await;
        assert_eq!(
            result_body(&nulled),
            &json!({"provider": "claude", "model": null})
        );
        let bad_provider = rpc(
            &ctx,
            "/v1/admin/host/default-provider/update",
            json!({"provider": "not-a-provider", "model": null}),
        )
        .await;
        assert_eq!(error_code(&bad_provider), "invalid_request");
        let long_model = "m".repeat(161);
        let bad_model = rpc(
            &ctx,
            "/v1/admin/host/default-provider/update",
            json!({"provider": "opencode", "model": long_model}),
        )
        .await;
        assert_eq!(error_code(&bad_model), "invalid_request");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn provider_use_round_trip_and_validation() {
        let dir = scratch("provider-use");
        let ctx = ctx_for(&dir);
        let listed = rpc(&ctx, "/v1/admin/provider-use/list", json!({})).await;
        let off = result_body(&listed)["off"]
            .as_array()
            .expect("off is an array")
            .iter()
            .filter_map(Value::as_str)
            .map(str::to_string)
            .collect::<Vec<_>>();
        assert_eq!(
            off.len(),
            17,
            "all providers except opencode are off: {off:?}"
        );
        assert!(!off.iter().any(|id| id == "opencode"));
        let switched_off = rpc(
            &ctx,
            "/v1/admin/provider-use/set",
            json!({"provider": "opencode", "on": false}),
        )
        .await;
        let off = result_body(&switched_off)["off"]
            .as_array()
            .expect("off array");
        assert_eq!(off.len(), 18);
        assert!(off.iter().any(|id| id.as_str() == Some("opencode")));
        let switched_on = rpc(
            &ctx,
            "/v1/admin/provider-use/set",
            json!({"provider": "opencode", "on": true}),
        )
        .await;
        assert_eq!(
            result_body(&switched_on)["off"].as_array().unwrap().len(),
            17
        );
        let bad_provider = rpc(
            &ctx,
            "/v1/admin/provider-use/set",
            json!({"provider": "", "on": true}),
        )
        .await;
        assert_eq!(error_code(&bad_provider), "invalid_request");
        let missing_on = rpc(
            &ctx,
            "/v1/admin/provider-use/set",
            json!({"provider": "opencode"}),
        )
        .await;
        assert_eq!(error_code(&missing_on), "invalid_request");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn provider_environment_round_trip_and_validation() {
        let dir = scratch("provider-environment");
        let ctx = ctx_for(&dir);
        let settings = rpc(
            &ctx,
            "/v1/admin/host/provider-environment",
            json!({"provider": "claude"}),
        )
        .await;
        assert_eq!(
            result_body(&settings),
            &json!({"provider": "claude", "variables": []})
        );
        let updated = rpc(
            &ctx,
            "/v1/admin/host/provider-environment/update",
            json!({"provider": "claude", "variables": [
                {"name": "ANTHROPIC_BASE_URL", "value": "https://api.example.test", "sensitive": false},
                {"name": "ANTHROPIC_API_KEY", "value": "sk-test-secret", "sensitive": true},
            ]}),
        )
        .await;
        let body = result_body(&updated);
        assert_eq!(body["provider"], "claude");
        // A sensitive value never travels back; `stored` says it is kept.
        assert_eq!(
            body["variables"],
            json!([
                {"name": "ANTHROPIC_BASE_URL", "value": "https://api.example.test", "sensitive": false, "stored": false},
                {"name": "ANTHROPIC_API_KEY", "value": "", "sensitive": true, "stored": true},
            ])
        );
        // A null value for a sensitive variable keeps the stored secret.
        let kept = rpc(
            &ctx,
            "/v1/admin/host/provider-environment/update",
            json!({"provider": "claude", "variables": [
                {"name": "ANTHROPIC_API_KEY", "value": null, "sensitive": true},
            ]}),
        )
        .await;
        assert_eq!(
            result_body(&kept)["variables"],
            json!([{"name": "ANTHROPIC_API_KEY", "value": "", "sensitive": true, "stored": true}])
        );
        // A null value with no previous secret is rejected.
        let missing = rpc(
            &ctx,
            "/v1/admin/host/provider-environment/update",
            json!({"provider": "codex", "variables": [
                {"name": "CODEX_API_KEY", "value": null, "sensitive": true},
            ]}),
        )
        .await;
        assert_eq!(error_code(&missing), "invalid_request");
        // Reserved names, duplicates and unknown providers are rejected.
        for payload in [
            json!({"provider": "claude", "variables": [
                {"name": "PATH", "value": "/x", "sensitive": false},
            ]}),
            json!({"provider": "claude", "variables": [
                {"name": "FOO", "value": "1", "sensitive": false},
                {"name": "FOO", "value": "2", "sensitive": false},
            ]}),
            json!({"provider": "opencode", "variables": []}),
            json!({"provider": "claude", "variables": [
                {"name": "9BAD", "value": "1", "sensitive": false},
            ]}),
        ] {
            let frame = rpc(&ctx, "/v1/admin/host/provider-environment/update", payload).await;
            assert_eq!(error_code(&frame), "invalid_request", "{frame}");
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn detection_settings_round_trip_and_validation() {
        let dir = scratch("provider-detection");
        let ctx = ctx_for(&dir);
        let settings = rpc(&ctx, "/v1/admin/provider-detection/settings", json!({})).await;
        assert_eq!(
            result_body(&settings),
            &json!({"enabled": true, "addresses": [], "folders": [], "hiddenIds": []})
        );
        let updated = rpc(
            &ctx,
            "/v1/admin/provider-detection/settings/update",
            json!({
                "enabled": true,
                "addresses": ["http://127.0.0.1:11434/v1"],
                "folders": ["/usr/local/bin"],
                "hiddenIds": ["models:ollama"],
            }),
        )
        .await;
        assert_eq!(
            result_body(&updated),
            &json!({
                "enabled": true,
                "addresses": ["http://127.0.0.1:11434/v1"],
                "folders": ["/usr/local/bin"],
                "hiddenIds": ["models:ollama"],
            })
        );
        for payload in [
            json!({"enabled": true, "addresses": ["ftp://127.0.0.1/v1"], "folders": [], "hiddenIds": []}),
            json!({"enabled": true, "addresses": [], "folders": ["relative/path"], "hiddenIds": []}),
            json!({"enabled": true, "addresses": [], "folders": [], "hiddenIds": ["ollama"]}),
            json!({"enabled": "yes", "addresses": [], "folders": [], "hiddenIds": []}),
        ] {
            let frame = rpc(
                &ctx,
                "/v1/admin/provider-detection/settings/update",
                payload,
            )
            .await;
            assert_eq!(error_code(&frame), "invalid_request", "{frame}");
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn scan_model_servers_disabled_and_empty() {
        let dir = scratch("provider-scan-empty");
        let ctx = ctx_for(&dir);
        let disabled = rpc(
            &ctx,
            "/v1/admin/provider-detection/settings/update",
            json!({"enabled": false, "addresses": [], "folders": [], "hiddenIds": []}),
        )
        .await;
        assert_eq!(result_body(&disabled)["enabled"], false);
        let scanned = rpc(
            &ctx,
            "/v1/admin/provider-detection/scan-model-servers",
            json!({}),
        )
        .await;
        assert_eq!(result_body(&scanned), &json!({"servers": []}));
        let enabled = rpc(
            &ctx,
            "/v1/admin/provider-detection/settings/update",
            json!({"enabled": true, "addresses": [], "folders": [], "hiddenIds": []}),
        )
        .await;
        assert_eq!(result_body(&enabled)["enabled"], true);
        // Nothing listens on the loopback defaults in a test run.
        let scanned = rpc(
            &ctx,
            "/v1/admin/provider-detection/scan-model-servers",
            json!({}),
        )
        .await;
        assert_eq!(result_body(&scanned), &json!({"servers": []}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn scan_model_servers_probes_a_local_server() {
        let dir = scratch("provider-scan-probe");
        let ctx = ctx_for(&dir);
        let port = serve_canned(
            r#"{"data": [{"id": "test-model", "context_length": 128000, "architecture": {"input_modalities": ["text", "image"]}}]}"#,
            4,
        );
        rpc(
            &ctx,
            "/v1/admin/provider-detection/settings/update",
            json!({
                "enabled": true,
                "addresses": [format!("http://127.0.0.1:{port}/v1")],
                "folders": [],
                "hiddenIds": [],
            }),
        )
        .await;
        let scanned = rpc(
            &ctx,
            "/v1/admin/provider-detection/scan-model-servers",
            json!({}),
        )
        .await;
        let servers = result_body(&scanned)["servers"]
            .as_array()
            .expect("servers array");
        let found = servers.iter().find(|server| {
            server["baseUrl"].as_str() == Some(&format!("http://127.0.0.1:{port}/v1"))
        });
        let found = found.expect("the local server is found");
        assert_eq!(found["models"][0]["id"], "test-model");
        assert_eq!(found["models"][0]["contextWindow"], 128000);
        assert_eq!(found["models"][0]["inputs"], json!(["image"]));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn scan_agents_finds_binary_in_folder() {
        let dir = scratch("provider-scan-agents");
        let ctx = ctx_for(&dir);
        let bin_dir = dir.join("bin");
        std::fs::create_dir_all(&bin_dir).expect("bin dir");
        let goose = bin_dir.join("goose");
        std::fs::write(&goose, "#!/bin/sh\nexec true\n").expect("fake goose");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&goose, std::fs::Permissions::from_mode(0o755))
                .expect("chmod goose");
        }
        rpc(
            &ctx,
            "/v1/admin/provider-detection/settings/update",
            json!({
                "enabled": true,
                "addresses": [],
                "folders": [bin_dir.to_string_lossy()],
                "hiddenIds": [],
            }),
        )
        .await;
        let scanned = rpc(&ctx, "/v1/admin/provider-detection/scan-agents", json!({})).await;
        let agents = result_body(&scanned)["agents"]
            .as_array()
            .expect("agents array");
        let found = agents
            .iter()
            .find(|agent| agent["id"].as_str() == Some("goose"))
            .expect("goose is found");
        assert_eq!(
            found["command"].as_str(),
            Some(goose.to_string_lossy().as_ref())
        );
        assert_eq!(found["args"], json!(["acp"]));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn discover_models_probe_and_failure() {
        let dir = scratch("provider-discover");
        let ctx = ctx_for(&dir);
        let port = serve_canned(r#"{"data": [{"id": "discovered-model"}]}"#, 2);
        let found = rpc(
            &ctx,
            "/v1/admin/provider-detection/discover-models",
            json!({"baseUrl": format!("http://127.0.0.1:{port}/v1"), "apiKey": null, "headers": []}),
        )
        .await;
        assert_eq!(
            result_body(&found),
            &json!({"models": [{"id": "discovered-model"}]})
        );
        // A closed port fails the probe with 409, like the Bun route.
        let failed = rpc(
            &ctx,
            "/v1/admin/provider-detection/discover-models",
            json!({"baseUrl": "http://127.0.0.1:1/v1", "apiKey": null, "headers": []}),
        )
        .await;
        assert_eq!(error_code(&failed), "discovery_failed");
        assert_eq!(error_status(&failed), 409);
        // Malformed input is a 400.
        let bad = rpc(
            &ctx,
            "/v1/admin/provider-detection/discover-models",
            json!({"baseUrl": "ftp://127.0.0.1/v1", "apiKey": null, "headers": []}),
        )
        .await;
        assert_eq!(error_code(&bad), "invalid_request");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn model_sources_empty_without_session() {
        let dir = scratch("provider-model-source");
        let ctx = ctx_for(&dir);
        let listed = rpc(&ctx, "/v1/providers/model-sources", json!({})).await;
        assert_eq!(result_body(&listed), &json!({"sources": []}));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
