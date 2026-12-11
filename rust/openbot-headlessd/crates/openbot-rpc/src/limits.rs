//! Per-agent limit routes the app edits (`agent-usage-limit-v1`,
//! `agent-memory-limit-v1`, `agent-task-limit-v1`, `agent-fast-mode-v1` and
//! the `agent-speed-v1` settings subroutes) — the codecs live in
//! `packages/contracts/src/team-protocol/{agent-usage-limit,agent-memory-limit,
//! agent-task-limit,agent-fast-mode,agent-speed}-v1.ts`, and the Bun host
//! handlers in `src/main/team-api/route-agent-usage-limit.ts`,
//! `route-agent-memory-limit.ts` and `route-agent-admin.ts`.
//!
//! Everything this module owns is persisted in one file,
//! `<userData>/settings/limits.json`, keyed by `agentId` (the host-level
//! memory limit under the empty key). Writes are atomic (0600 `.tmp` +
//! `rename`); a missing or corrupt file yields defaults, never a 500, exactly
//! like the UI-state mirror in `rpc.rs`.
//!
//! Shapes follow the codecs exactly, including their validators: a value the
//! codec would reject is a 400 `invalid_request` here too, and an unknown
//! agent is a 404 (`agent_exists` in `rpc.rs`, the same check the Bun host
//! backs with `requireListedAgent`). The usage-limit list is the one
//! exception to "stored": this host has no usage gate, so it serves the empty
//! snapshot and the switch route only moves the agent's model (clearing any
//! stored hold), mirroring the Bun `leaveUsageLimit` move.
//!
//! `agent-speed-v1`'s `/v1/agent-speed/models` route already lived in
//! `rpc.rs` before this module; only its settings pair is added here, reusing
//! the same stored `fastMode`/`ultrafast` pair the fast-mode routes edit
//! (the Bun host derives speed from those two fields as well).

use std::path::{Path, PathBuf};

use serde_json::{json, Value};

use openbot_core::{
    agent_exists, invalid_request, is_identifier, update_agent_runtime, Ctx, RpcError,
};

/// `<userData>/settings/limits.json` — one store for every limit below.
const LIMITS_FILE: &str = "limits.json";

/// Host-level key for the memory limit (the codec carries no `agentId`).
const HOST_KEY: &str = "";

/// `AGENT_MEMORY_LIMITS` in `ipc-agent-memories.ts`: the Bun host accepts only
/// these memory counts on update; the codec's response validator accepts any
/// positive count, so serving the fixed choice list keeps both ends honest.
pub const AGENT_MEMORY_LIMIT_CHOICES: [u64; 4] = [64, 128, 256, 512];

/// `DEFAULT_AGENT_MEMORY_LIMIT` in `ipc-agent-memories.ts`.
const DEFAULT_AGENT_MEMORY_LIMIT: u64 = 256;

/// `AGENT_USAGE_LIMIT_LIST_LIMIT` in `agent-usage-limit-v1.ts`.
const USAGE_LIMIT_LIST_CAP: usize = 500;

/// `agent-task-limit-v1.ts`: the only integer range this codec accepts.
const TASK_LIMIT_MIN: i64 = 1;
const TASK_LIMIT_MAX: i64 = 4;

/// `string(32)` bound for `reasoningEffort` in `agent-usage-limit-v1.ts`.
const MAX_REASONING_EFFORT_CHARS: usize = 32;

/// `["standard", "fast", "ultrafast"]` in `agent-speed-v1.ts`.
const SPEEDS: [&str; 3] = ["standard", "fast", "ultrafast"];

fn limits_path(user_data: &Path) -> PathBuf {
    let dir = if user_data.is_file() {
        user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| user_data.to_path_buf())
    } else {
        user_data.to_path_buf()
    };
    dir.join("settings").join(LIMITS_FILE)
}

fn default_limits() -> Value {
    json!({"version": 1, "agents": {}})
}

/// Lazy load: a missing/corrupt/non-object file yields defaults (never an
/// error), so a damaged mirror cannot wedge the polling routes. Unknown keys
/// are kept, mirroring `load_ui_state` in `rpc.rs`.
fn load_limits(user_data: &Path) -> Value {
    let path = limits_path(user_data);
    let text = match std::fs::read_to_string(&path) {
        Ok(text) => text,
        Err(_) => return default_limits(),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => {
            let mut state = default_limits();
            let stored = value.get("agents").and_then(Value::as_object);
            if let Some(agents) = stored {
                if let Some(dst) = state.pointer_mut("/agents").and_then(Value::as_object_mut) {
                    for (key, val) in agents {
                        dst.insert(key.clone(), val.clone());
                    }
                }
            }
            state
        }
        _ => {
            eprintln!("limits: store unreadable; using defaults");
            default_limits()
        }
    }
}

/// Atomic save: write a 0600 temp file in the same directory, fsync, rename.
fn save_limits(user_data: &Path, limits: &Value) -> Result<(), RpcError> {
    let path = limits_path(user_data);
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("limits unavailable"))?;
    std::fs::create_dir_all(dir).map_err(|_| RpcError::host_error("limits unavailable"))?;
    let tmp = path.with_extension("json.tmp");
    let text =
        serde_json::to_string(limits).map_err(|_| RpcError::host_error("limits unavailable"))?;
    let _ = std::fs::remove_file(&tmp);
    let write_result = (|| -> std::io::Result<()> {
        let mut opts = std::fs::OpenOptions::new();
        opts.write(true).create(true).truncate(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let mut file = opts.open(&tmp)?;
        use std::io::Write;
        file.write_all(text.as_bytes())?;
        file.sync_all()?;
        Ok(())
    })();
    if write_result.is_err() {
        eprintln!("limits: save failed");
        return Err(RpcError::host_error("limits unavailable"));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
    }
    std::fs::rename(&tmp, &path).map_err(|_| {
        eprintln!("limits: save failed");
        RpcError::host_error("limits unavailable")
    })
}

fn agent_entry_mut<'a>(limits: &'a mut Value, agent_id: &str) -> &'a mut Value {
    let agents = limits
        .pointer_mut("/agents")
        .and_then(Value::as_object_mut)
        .expect("default_limits shape");
    let entry = agents
        .entry(agent_id.to_string())
        .or_insert_with(|| json!({}));
    if !entry.is_object() {
        *entry = json!({});
    }
    entry
}

fn agent_entry<'a>(limits: &'a Value, agent_id: &str) -> Option<&'a Value> {
    limits.pointer(&format!("/agents/{agent_id}"))
}

/// Codec `identifier`: non-empty string of at most 128 chars — here further
/// restricted to the wire identifier charset `is_identifier` already uses.
fn required_agent_id(body: &Value) -> Result<String, RpcError> {
    body.get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("agentId is required"))
}

async fn require_agent_exists(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    if agent_exists(ctx, agent_id).await? {
        Ok(())
    } else {
        Err(RpcError::new("not_found", "agent not found", 404))
    }
}

/// `count` from `admin-wire.ts`: a safe non-negative integer.
fn as_count(value: Option<&Value>) -> Option<u64> {
    value.and_then(Value::as_u64)
}

/// `pattern(OPEN_PROVIDER_ID)` (`/^[a-z][a-z0-9-]{0,63}$/`).
fn is_provider_id(value: &str) -> bool {
    let mut chars = value.chars();
    matches!(chars.next(), Some(c) if c.is_ascii_lowercase())
        && value.len() <= 64
        && value
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

/// The codec's `MODEL` regex (`agent-usage-limit-v1.ts`): 1–160 chars of
/// `[A-Za-z0-9][A-Za-z0-9._:/[\],=-]*`.
fn is_usage_model(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 160
        && value.as_bytes()[0].is_ascii_alphanumeric()
        && value.bytes().all(|b| {
            b.is_ascii_alphanumeric()
                || matches!(
                    b,
                    b'.' | b'_' | b':' | b'/' | b'[' | b']' | b',' | b'=' | b'-'
                )
        })
}

/// `/^(?:default|a[0-9a-f]{16})$/` (`ACCOUNT_ID` in `agent-usage-limit-v1.ts`).
fn is_provider_account_id(value: &str) -> bool {
    value == "default"
        || (value.len() == 17
            && value.starts_with('a')
            && value[1..]
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase()))
}

// ---- agent-memory-limit-v1 --------------------------------------------------

fn memory_limit_snapshot(limits: &Value) -> Value {
    let stored = agent_entry(limits, HOST_KEY)
        .and_then(|entry| entry.get("memoryLimit"))
        .and_then(Value::as_u64)
        .filter(|limit| AGENT_MEMORY_LIMIT_CHOICES.contains(limit));
    json!({
        "limit": stored.unwrap_or(DEFAULT_AGENT_MEMORY_LIMIT),
        "choices": AGENT_MEMORY_LIMIT_CHOICES,
    })
}

/// `POST /v1/admin/host/agent-memory-limit` (empty body) ->
/// `{limit, choices}` response snapshot.
pub fn memory_limit_get(user_data: &Path) -> Value {
    memory_limit_snapshot(&load_limits(user_data))
}

/// `POST /v1/admin/host/agent-memory-limit/update` `{limit}` -> snapshot.
/// The Bun handler validates with `isAgentMemoryLimit`, so anything outside
/// the choice list (or not a safe count) is a 400 `invalid_request`.
pub fn memory_limit_update(user_data: &Path, body: &Value) -> Result<Value, RpcError> {
    let limit = as_count(body.get("limit"))
        .filter(|limit| AGENT_MEMORY_LIMIT_CHOICES.contains(limit))
        .ok_or_else(|| invalid_request("limit is invalid"))?;
    let mut limits = load_limits(user_data);
    agent_entry_mut(&mut limits, HOST_KEY)["memoryLimit"] = json!(limit);
    save_limits(user_data, &limits)?;
    Ok(memory_limit_snapshot(&limits))
}

// ---- agent-task-limit-v1 ----------------------------------------------------

fn task_limit_of(entry: Option<&Value>) -> Value {
    match entry.and_then(|e| e.get("taskLimit")) {
        Some(Value::Null) | None => Value::Null,
        Some(value) => match value.as_i64() {
            Some(n) if (TASK_LIMIT_MIN..=TASK_LIMIT_MAX).contains(&n) => json!(n),
            _ => Value::Null,
        },
    }
}

/// `POST /v1/admin/agents/task-limit` `{agentId}` -> `{taskLimit}`.
pub async fn task_limit_get(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    require_agent_exists(ctx, &agent_id).await?;
    let limits = load_limits(&ctx.user_data);
    Ok(json!({"taskLimit": task_limit_of(agent_entry(&limits, &agent_id))}))
}

/// `POST /v1/admin/agents/task-limit/update` `{agentId, taskLimit}` ->
/// `{taskLimit}`. `taskLimit` is `nullable(limit)`: `null` clears it.
pub async fn task_limit_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let next = match body.get("taskLimit") {
        Some(Value::Null) => None,
        Some(value) => match value.as_i64() {
            Some(n) if (TASK_LIMIT_MIN..=TASK_LIMIT_MAX).contains(&n) => Some(n),
            _ => return Err(invalid_request("taskLimit is invalid")),
        },
        None => return Err(invalid_request("taskLimit is required")),
    };
    require_agent_exists(ctx, &agent_id).await?;
    let mut limits = load_limits(&ctx.user_data);
    agent_entry_mut(&mut limits, &agent_id)["taskLimit"] = match next {
        Some(n) => json!(n),
        None => Value::Null,
    };
    save_limits(&ctx.user_data, &limits)?;
    Ok(json!({"taskLimit": task_limit_of(agent_entry(&limits, &agent_id))}))
}

// ---- agent-fast-mode-v1 / agent-speed-v1 (shared stored pair) ---------------

fn fast_mode_snapshot(entry: Option<&Value>) -> Value {
    match entry.and_then(|e| e.get("fastMode")) {
        Some(Value::Bool(enabled)) => json!({"fastMode": *enabled}),
        _ => json!({"fastMode": Value::Null}),
    }
}

fn speed_of(entry: Option<&Value>) -> Value {
    // Mirrors `agentSpeed` in `ipc-agent-admin.ts` over the stored pair.
    match entry.and_then(|e| e.get("fastMode")) {
        Some(Value::Bool(false)) => json!("standard"),
        Some(Value::Bool(true)) => {
            let ultrafast = entry
                .and_then(|e| e.get("ultrafast"))
                .and_then(Value::as_bool)
                .unwrap_or(false);
            json!(if ultrafast { "ultrafast" } else { "fast" })
        }
        _ => Value::Null,
    }
}

/// `POST /v1/agent-fast-mode` `{agentId}` -> `{fastMode}`.
pub async fn fast_mode_get(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    require_agent_exists(ctx, &agent_id).await?;
    let limits = load_limits(&ctx.user_data);
    Ok(fast_mode_snapshot(agent_entry(&limits, &agent_id)))
}

/// `POST /v1/agent-fast-mode/update` `{agentId, fastMode}` -> `{fastMode}`.
/// `fastMode: false` also clears `ultrafast` (the Bun host only persists the
/// flag when fast mode is on).
pub async fn fast_mode_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let next = body
        .get("fastMode")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("fastMode is required"))?;
    require_agent_exists(ctx, &agent_id).await?;
    let mut limits = load_limits(&ctx.user_data);
    let entry = agent_entry_mut(&mut limits, &agent_id);
    entry["fastMode"] = json!(next);
    if !next {
        entry["ultrafast"] = json!(false);
    }
    save_limits(&ctx.user_data, &limits)?;
    Ok(fast_mode_snapshot(agent_entry(&limits, &agent_id)))
}

/// `POST /v1/agent-speed` `{agentId}` -> `{speed}`.
pub async fn speed_get(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    require_agent_exists(ctx, &agent_id).await?;
    let limits = load_limits(&ctx.user_data);
    Ok(json!({"speed": speed_of(agent_entry(&limits, &agent_id))}))
}

/// `POST /v1/agent-speed/update` `{agentId, speed}` -> `{speed}`. Mirrors
/// `agentFastModeSettings` in `ipc-agent-admin.ts` over the stored pair.
pub async fn speed_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let speed = body
        .get("speed")
        .and_then(Value::as_str)
        .filter(|speed| SPEEDS.contains(speed))
        .ok_or_else(|| invalid_request("speed is invalid"))?;
    require_agent_exists(ctx, &agent_id).await?;
    let mut limits = load_limits(&ctx.user_data);
    let entry = agent_entry_mut(&mut limits, &agent_id);
    entry["fastMode"] = json!(speed != "standard");
    entry["ultrafast"] = json!(speed == "ultrafast");
    save_limits(&ctx.user_data, &limits)?;
    Ok(json!({"speed": speed_of(agent_entry(&limits, &agent_id))}))
}

// ---- agent-usage-limit-v1 ---------------------------------------------------

/// `POST /v1/agent-usage-limit/list` (empty body) -> the usage snapshot.
/// This host runs no usage gate, so the snapshot is empty unless a stored
/// hold says otherwise; holds are only ever cleared by the switch route.
pub fn usage_limit_snapshot(user_data: &Path) -> Value {
    let limits = load_limits(user_data);
    let mut holds: Vec<Value> = Vec::new();
    if let Some(agents) = limits.pointer("/agents").and_then(Value::as_object) {
        for (agent_id, entry) in agents {
            if agent_id.is_empty() {
                continue;
            }
            match entry.get("usageResetsAt") {
                Some(Value::Null) => {
                    holds.push(json!({"agentId": agent_id, "resetsAt": Value::Null}))
                }
                Some(value) if value.as_f64().is_some_and(f64::is_finite) => {
                    holds.push(json!({"agentId": agent_id, "resetsAt": value}));
                }
                _ => {}
            }
        }
    }
    holds.truncate(USAGE_LIMIT_LIST_CAP);
    let models = |key: &str| -> Value {
        let mut out: Vec<Value> = Vec::new();
        if let Some(agents) = limits.pointer("/agents").and_then(Value::as_object) {
            for entry in agents.values() {
                if let Some(list) = entry.get(key).and_then(Value::as_array) {
                    for choice in list {
                        let valid = choice
                            .get("provider")
                            .and_then(Value::as_str)
                            .is_some_and(is_provider_id)
                            && choice
                                .get("model")
                                .and_then(Value::as_str)
                                .is_some_and(is_usage_model)
                            && choice.get("providerAccountId").is_none_or(|account| {
                                account.as_str().is_some_and(is_provider_account_id)
                            });
                        if valid {
                            out.push(choice.clone());
                        }
                    }
                }
            }
        }
        out.truncate(USAGE_LIMIT_LIST_CAP);
        Value::Array(out)
    };
    json!({
        "usageLimits": holds,
        "usageLimitedModels": models("usageLimitedModels"),
        "failedModels": models("failedModels"),
    })
}

/// `POST /v1/agent-usage-limit/switch` `{agentId, provider, model,
/// reasoningEffort, providerAccountId?}`: the `leaveUsageLimit` move — the
/// agent adopts the new model and any stored usage hold is cleared. There is
/// no local gate to consult, so the move always applies (`empty` response).
pub async fn usage_limit_switch(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|value| is_provider_id(value))
        .ok_or_else(|| invalid_request("provider is invalid"))?;
    let model = body
        .get("model")
        .and_then(Value::as_str)
        .filter(|value| is_usage_model(value))
        .ok_or_else(|| invalid_request("model is invalid"))?;
    let effort = body
        .get("reasoningEffort")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty() && value.chars().count() <= MAX_REASONING_EFFORT_CHARS)
        .ok_or_else(|| invalid_request("reasoningEffort is invalid"))?;
    let account = match body.get("providerAccountId") {
        None | Some(Value::Null) => None,
        Some(value) => Some(
            value
                .as_str()
                .filter(|account| is_provider_account_id(account))
                .ok_or_else(|| invalid_request("providerAccountId is invalid"))?,
        ),
    };
    let _ = account; // validated per the codec; this host has one account
    require_agent_exists(ctx, &agent_id).await?;
    let combined = if model.contains('/') {
        model.to_string()
    } else {
        format!("{provider}/{model}")
    };
    update_agent_runtime(ctx, &agent_id, provider, &combined, Some(effort)).await?;
    let cwd = ctx.workdir.to_string_lossy().to_string();
    let _ = ctx.acp.set_model(&combined, &cwd).await;
    // Moving models leaves the usage limit behind (Bun: `leaveUsageLimit`).
    let mut limits = load_limits(&ctx.user_data);
    if let Some(entry) = agent_entry_mut(&mut limits, &agent_id).as_object_mut() {
        entry.remove("usageResetsAt");
    }
    save_limits(&ctx.user_data, &limits)?;
    Ok(json!({}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::Ctx;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn seed_agent(dir: &Path) {
        let db = dir.join("openbot.db");
        let status = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1',NULL,'opencode/x',\
                 '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"model\":\"opencode/x\"}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "seed agent fixture");
    }

    fn ctx_for(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(openbot_core::acp::Acp::new(
                "/nonexistent-acp-agent".to_string(),
            )),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    #[tokio::test]
    async fn task_limit_round_trips_and_validates() {
        let dir = scratch("limits-task");
        seed_agent(&dir);
        let ctx = ctx_for(&dir);

        let read = task_limit_get(&ctx, &json!({"agentId": "agent-1"}))
            .await
            .unwrap();
        assert_eq!(read, json!({"taskLimit": Value::Null}));

        let written = task_limit_update(&ctx, &json!({"agentId": "agent-1", "taskLimit": 3}))
            .await
            .unwrap();
        assert_eq!(written, json!({"taskLimit": 3}));
        let read = task_limit_get(&ctx, &json!({"agentId": "agent-1"}))
            .await
            .unwrap();
        assert_eq!(read, json!({"taskLimit": 3}));

        for invalid in [
            json!({"agentId": "agent-1", "taskLimit": 0}),
            json!({"agentId": "agent-1", "taskLimit": 5}),
            json!({"agentId": "agent-1", "taskLimit": "3"}),
        ] {
            let err = task_limit_update(&ctx, &invalid).await.unwrap_err();
            assert_eq!(err.status, 400, "{invalid}");
            assert_eq!(err.code, "invalid_request");
        }

        let cleared = task_limit_update(&ctx, &json!({"agentId": "agent-1", "taskLimit": null}))
            .await
            .unwrap();
        assert_eq!(cleared, json!({"taskLimit": Value::Null}));

        let missing = task_limit_get(&ctx, &json!({"agentId": "ghost"}))
            .await
            .unwrap_err();
        assert_eq!(missing.status, 404);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn memory_limit_round_trips_choices_and_defaults() {
        let dir = scratch("limits-memory");
        assert_eq!(
            memory_limit_get(&dir),
            json!({"limit": DEFAULT_AGENT_MEMORY_LIMIT, "choices": AGENT_MEMORY_LIMIT_CHOICES})
        );
        let written = memory_limit_update(&dir, &json!({"limit": 512})).unwrap();
        assert_eq!(written["limit"], 512);
        assert_eq!(memory_limit_get(&dir)["limit"], 512);

        for invalid in [
            json!({"limit": 100}),
            json!({"limit": -1}),
            json!({"limit": "256"}),
            json!({}),
        ] {
            let err = memory_limit_update(&dir, &invalid).unwrap_err();
            assert_eq!(err.status, 400, "{invalid}");
            assert_eq!(err.code, "invalid_request");
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn fast_mode_and_speed_share_the_stored_pair() {
        let dir = scratch("limits-speed");
        seed_agent(&dir);
        let ctx = ctx_for(&dir);

        assert_eq!(
            fast_mode_get(&ctx, &json!({"agentId": "agent-1"}))
                .await
                .unwrap(),
            json!({"fastMode": Value::Null})
        );
        assert_eq!(
            speed_get(&ctx, &json!({"agentId": "agent-1"}))
                .await
                .unwrap(),
            json!({"speed": Value::Null})
        );

        let on = speed_update(&ctx, &json!({"agentId": "agent-1", "speed": "ultrafast"}))
            .await
            .unwrap();
        assert_eq!(on, json!({"speed": "ultrafast"}));
        assert_eq!(
            fast_mode_get(&ctx, &json!({"agentId": "agent-1"}))
                .await
                .unwrap(),
            json!({"fastMode": true})
        );

        let off = fast_mode_update(&ctx, &json!({"agentId": "agent-1", "fastMode": false}))
            .await
            .unwrap();
        assert_eq!(off, json!({"fastMode": false}));
        assert_eq!(
            speed_get(&ctx, &json!({"agentId": "agent-1"}))
                .await
                .unwrap(),
            json!({"speed": "standard"})
        );

        let err = speed_update(&ctx, &json!({"agentId": "agent-1", "speed": "ludicrous"}))
            .await
            .unwrap_err();
        assert_eq!(err.status, 400);
        assert_eq!(err.code, "invalid_request");

        let missing = fast_mode_get(&ctx, &json!({"agentId": "ghost"}))
            .await
            .unwrap_err();
        assert_eq!(missing.status, 404);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn usage_limit_switch_moves_the_agent_and_clears_the_hold() {
        let dir = scratch("limits-usage");
        seed_agent(&dir);
        let ctx = ctx_for(&dir);

        let empty = usage_limit_snapshot(&dir);
        assert_eq!(empty["usageLimits"].as_array().unwrap().len(), 0);
        assert_eq!(empty["usageLimitedModels"].as_array().unwrap().len(), 0);
        assert_eq!(empty["failedModels"].as_array().unwrap().len(), 0);

        // A stored hold (seeded as a previous gate would have written it) is
        // cleared by the switch, and the agent row adopts the new model.
        let mut limits = load_limits(&dir);
        agent_entry_mut(&mut limits, "agent-1")["usageResetsAt"] = json!(1_900_000_000_000u64);
        save_limits(&dir, &limits).unwrap();
        assert_eq!(
            usage_limit_snapshot(&dir)["usageLimits"]
                .as_array()
                .unwrap()
                .len(),
            1
        );

        let body = json!({
            "agentId": "agent-1",
            "provider": "opencode",
            "model": "other/model",
            "reasoningEffort": "high",
            "providerAccountId": "default",
        });
        let done = usage_limit_switch(&ctx, &body).await.unwrap();
        assert_eq!(done, json!({}));
        assert_eq!(
            usage_limit_snapshot(&dir)["usageLimits"]
                .as_array()
                .unwrap()
                .len(),
            0
        );

        // Out-of-codec bodies are 400s; an unknown agent is a 404.
        for invalid in [
            json!({"agentId": "agent-1", "provider": "Bad Provider", "model": "m", "reasoningEffort": "high"}),
            json!({"agentId": "agent-1", "provider": "opencode", "model": "", "reasoningEffort": "high"}),
            json!({"agentId": "agent-1", "provider": "opencode", "model": "m", "reasoningEffort": ""}),
            json!({"agentId": "agent-1", "provider": "opencode", "model": "m", "reasoningEffort": "high", "providerAccountId": "nope"}),
        ] {
            let err = usage_limit_switch(&ctx, &invalid).await.unwrap_err();
            assert_eq!(err.status, 400, "{invalid}");
            assert_eq!(err.code, "invalid_request");
        }
        let ghost = usage_limit_switch(
            &ctx,
            &json!({"agentId": "ghost", "provider": "opencode", "model": "m", "reasoningEffort": "high"}),
        )
        .await
        .unwrap_err();
        assert_eq!(ghost.status, 404);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn corrupt_store_yields_defaults_without_error() {
        let dir = scratch("limits-corrupt");
        let path = limits_path(&dir);
        std::fs::create_dir_all(path.parent().expect("settings dir")).expect("mkdir settings");
        std::fs::write(&path, "{not json").expect("write corrupt store");

        assert_eq!(load_limits(&dir), default_limits());
        assert_eq!(memory_limit_get(&dir)["limit"], DEFAULT_AGENT_MEMORY_LIMIT);
        let snap = usage_limit_snapshot(&dir);
        assert_eq!(snap["usageLimits"].as_array().unwrap().len(), 0);

        // A valid write after corruption recovers the store.
        let written = memory_limit_update(&dir, &json!({"limit": 128})).unwrap();
        assert_eq!(written["limit"], 128);
        assert_eq!(memory_limit_get(&dir)["limit"], 128);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn writes_are_0600_and_atomic() {
        let dir = scratch("limits-atomic");
        let _ = memory_limit_update(&dir, &json!({"limit": 64})).unwrap();
        let path = limits_path(&dir);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path)
                .expect("limits file")
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o600, "{mode:o}");
        }
        assert!(
            !path.with_extension("json.tmp").exists(),
            "temp file renamed away"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }
}
