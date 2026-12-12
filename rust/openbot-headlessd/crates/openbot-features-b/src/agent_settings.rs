//! Agent admin settings (`agent-admin-v1`), host settings
//! (`agent-host-settings-v1`), agent defaults (`agent-defaults-v1`),
//! new chat (`agent-new-chat-v1`) and builtin memory
//! (`agent-builtin-memory-v1`).
//! Wire shapes follow the codecs in `packages/contracts/src/team-protocol/`
//! (`agent-admin-v1.ts`, `agent-host-settings-v1.ts`, `agent-defaults-v1.ts`,
//! `agent-new-chat-v1.ts`, `agent-builtin-memory-v1.ts`)
//! and the Bun services (`agent-admin-settings.ts`, `agent-host-settings.ts`,
//! `agent-defaults-settings.ts`): all routes are POST `adminRoute`s.
//!
//! One own file (`<userData>/settings/agent-settings.json`, written through
//! `settings.rs`) holds every block together:
//! `{"agents": {id: {admin, host, own}}, "defaults": {...}, "busyMessageMode": ...}`.
//! A corrupt file falls back to the defaults on reads; writes over it
//! fail loud and preserve it (`settings::mutate`); unknown agents
//! are accepted and stored (this host has no agent registry to check against).
//!
//! Semantics mirror the Bun host:
//! * `host-settings.allowAutomation` is the *effective* value
//!   (own ?? defaults); `computerUse` is enabled unless explicitly false
//!   (Bun `agentComputerUseEnabled`), and `busyMessageMode` is a per-agent
//!   own value (busy falls back to `null`, `defaultBusyMessageMode` is the
//!   host-wide default, `"queue"` on a fresh install). `allowAutomation`
//!   and `busyMessageMode` are mirrored into both the `own` and `host`
//!   blocks on write and read own-first, so the host-settings and
//!   defaults-choice routes cannot diverge.
//! * `defaults` overview lists agents with their *own* nullable values;
//!   `choice` writes them (`default` -> null, `on`/`off` -> bool, for busy
//!   `on` -> `steer`, `off` -> `queue`), per `agentDefaultChoiceValues`.
//! * numeric defaults are validated to the IPC ranges
//!   (`isPlanStartAfterMs` / `isAutomationRunsPerHour`).
//! * `new-chat` answers the *effective* `allowNewChat` (own ?? defaults,
//!   `false` on a fresh install), mirroring `agentNewChatAllowed`.
//! * `builtin-memory` is a per-agent host flag, not an ACP mode: absent or
//!   non-boolean means enabled (`memory !== false` in `agentMemoryEnabled`),
//!   so a fresh agent answers `{"memory": true}`.
//! * Those two app surfaces are per agent: an unknown `agentId` is a 404
//!   (`agent_exists`), unlike the defaults overview, which also stores ids
//!   it has never seen.
//!
//! Media approval choice (`media-approval-choice-v1`,
//! `POST /v1/agent-approvals/media/read|respond|hold|muted|muted/read`)
//! lives here too. The Bun host answers it from the credit-media engine
//! (`src/main/team-api/route-media-approval-choice.ts`): `read` returns
//! the pending offer (`{media, hold}`, both null when nothing is
//! pending), `respond`/`hold` answer it (409 `InactiveAttentionRequest`
//! when nothing is pending) and `muted`/`muted/read` are a per-member
//! preference. This host has no media engine — no turn can ever raise a
//! media offer — so `read` truthfully answers `{media: null,
//! hold: null}` for a known agent (404 otherwise) and `respond`/`hold`
//! always answer 409. `muted` is a real stored preference, but it has
//! no store of its own: it shares the single source of truth with the
//! media-approval-credits settings (`media_approval_credits.rs`),
//! mirroring the Bun `creditAsksControl` — on this single-user host the
//! only member is the owner, who is an admin, so `muted` writes
//! `askWhenBlocked = !muted` and `muted/read` reads `!askWhenBlocked`
//! (default `askWhenBlocked: true`, so `muted: false` on a fresh
//! install). The Bun's separate per-member mute list
//! (`CreditAsksMutedStore`) is irrelevant here and is not implemented.
//! Installs from before the unification may still carry the retired
//! `media-approval-muted` section (`{"muted": bool}`); it is migrated
//! lazily into `askWhenBlocked` and deleted on the first read that can
//! observe the flag — `muted/read` here, and the credits snapshot
//! read/update in `media_approval_credits.rs`, which call the same
//! `migrate_legacy_media_muted` — so no reader sees the pre-migration
//! default while a legacy value is still on disk.
//! The capability is **not** announced: the offer flow at its core can
//! never fire here.
//!
//! Routine check scripts (`routine-check-scripts-v1`,
//! `POST /v1/routine-check-scripts[/remove]`): the list is **always
//! empty** — `{routines: []}` for a known agent, 404 otherwise — because
//! there is **no setter** on this host. In the Bun the check script is a
//! file name in the agent workspace's check-script folder, set only by
//! the agent's routine tools and evaluated by the scheduler before
//! scheduled runs; the host exposes no agent tools via MCP (the ACP
//! `session/new` goes up with `mcpServers: []`), so no routine here can
//! ever carry one, and the empty list is the true state, not a query
//! over the routine store. `remove` answers `{routineId}` for a routine
//! that exists (404 otherwise), matching the Bun route, which succeeds
//! even when the routine has no check script set. The capability is
//! **not** announced: the check-script feature itself does not exist on
//! this host.
//!
//! Channel picture (`channel-picture-v1`, `ANY /v1/channels/image`) is
//! answered over the real channel store: an unknown `channelId` is a
//! 404, and a known channel has no picture — this host stores no
//! channel images (the Bun keeps them as files and serves the bytes) —
//! so GET is a 404 and PUT/DELETE are honest 400s. Not announced.
//!
//! History extent (`history-extent-v1`,
//! `GET /v1/direct/conversations/*/page`) is an honest 400: direct
//! messages between team members have no store on this host (the DM
//! routes are not served at all), so there is no page to read. Not
//! announced.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, ...).

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

const SECTION: &str = "agent-settings";
const MAX_AGENTS: usize = 1_000;

const DEFAULT_ACCESS: &str = "full";
const DEFAULT_BUSY_MODE: &str = "queue";
const FLAG_KEYS: [&str; 3] = ["allowAutomation", "allowNewChat", "quickAcknowledgement"];
const CHOICE_SETTINGS: [&str; 4] = [
    "allowAutomation",
    "allowNewChat",
    "quickAcknowledgement",
    "busyMessageMode",
];

// ---------------------------------------------------------------------------
// Store accessors (the section file is the source of truth)
// ---------------------------------------------------------------------------

fn store(ctx: &Ctx) -> Value {
    settings::load(ctx, SECTION)
}

/// Serialised read-modify-write over the section file (see `settings::mutate`).
async fn mutate_store<F>(ctx: &Ctx, f: F) -> Result<Value, RpcError>
where
    F: FnOnce(&mut Value) -> Result<(), RpcError>,
{
    settings::mutate(ctx, SECTION, f).await
}

/// One agent's settings block under `agents.<id>` (empty object when absent).
fn agent_block(doc: &Value, agent_id: &str, block: &str) -> Value {
    doc.get("agents")
        .and_then(|agents| agents.get(agent_id))
        .and_then(|agent| agent.get(block))
        .filter(|value| value.is_object())
        .cloned()
        .unwrap_or_else(|| json!({}))
}

fn defaults_block(doc: &Value) -> Value {
    json!({
        "allowAutomation": doc.get("defaults").and_then(|d| d.get("allowAutomation")).and_then(Value::as_bool).unwrap_or(false),
        "allowNewChat": doc.get("defaults").and_then(|d| d.get("allowNewChat")).and_then(Value::as_bool).unwrap_or(false),
        "quickAcknowledgement": doc.get("defaults").and_then(|d| d.get("quickAcknowledgement")).and_then(Value::as_bool).unwrap_or(false),
        // Numeric defaults are validated on read exactly like the Bun
        // preference store (`isPlanStartAfterMs` /
        // `isAutomationRunsPerHour`): a stored value outside the codec
        // range falls back to the Bun default instead of leaking through.
        "planStartAfterMs": match doc.get("defaults").and_then(|d| d.get("planStartAfterMs")) {
            Some(Value::Null) => Value::Null,
            Some(value) => match valid_count(value) {
                Some(ms) if (5_000..=2_147_483_647).contains(&ms) && ms % 1_000 == 0 => json!(ms),
                _ => json!(10_000),
            },
            None => json!(10_000),
        },
        "automationRunsPerHour": doc.get("defaults").and_then(|d| d.get("automationRunsPerHour")).and_then(valid_count).filter(|n| (1..=10_000).contains(n)).unwrap_or(30),
        "commitCoAuthor": doc.get("defaults").and_then(|d| d.get("commitCoAuthor")).and_then(Value::as_bool).unwrap_or(true),
    })
}

fn host_busy_mode(doc: &Value) -> String {
    match doc.get("busyMessageMode").and_then(Value::as_str) {
        Some("queue") | Some("steer") => doc["busyMessageMode"].as_str().unwrap().to_string(),
        _ => DEFAULT_BUSY_MODE.to_string(),
    }
}

/// Codec `count`: safe-integer semantics (non-negative, no fraction).
fn valid_count(value: &Value) -> Option<u64> {
    value.as_u64().filter(|n| *n <= (u64::MAX >> 10))
}

fn valid_mode(value: &Value) -> Option<String> {
    match value.as_str() {
        Some("queue") | Some("steer") => value.as_str().map(str::to_string),
        _ => None,
    }
}

fn required_agent_id(body: &Value) -> Result<String, RpcError> {
    body.get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("agentId is required"))
}

fn opt_bool(body: &Value, key: &str) -> Result<Option<bool>, RpcError> {
    match body.get(key) {
        None => Ok(None),
        Some(value) => value
            .as_bool()
            .map(Some)
            .ok_or_else(|| invalid_request("invalid agent settings update")),
    }
}

fn opt_access(body: &Value) -> Result<Option<String>, RpcError> {
    match body.get("access") {
        None => Ok(None),
        Some(value) => match value.as_str() {
            Some("full") | Some("workspace") => Ok(value.as_str().map(str::to_string)),
            _ => Err(invalid_request("invalid agent settings update")),
        },
    }
}

/// Optional nullable-mode field: `None` = absent, `Some(null)` = clear,
/// `Some("queue"|"steer")` = set (anything else is invalid).
fn opt_busy_mode(body: &Value, key: &str) -> Result<Option<Value>, RpcError> {
    match body.get(key) {
        None => Ok(None),
        Some(Value::Null) => Ok(Some(Value::Null)),
        Some(value) => valid_mode(value)
            .map(|mode| Some(json!(mode)))
            .ok_or_else(|| invalid_request("invalid agent settings update")),
    }
}

/// Set `agents.<id>.<block>.<key>` (creating the path in a clone of `doc`).
fn set_agent_key(doc: &mut Value, agent_id: &str, block: &str, key: &str, value: Value) {
    let root = doc.as_object_mut().expect("settings doc is an object");
    let agents = root
        .entry("agents".to_string())
        .or_insert_with(|| json!({}));
    if !agents.is_object() {
        *agents = json!({});
    }
    let agent = agents
        .as_object_mut()
        .expect("agents is an object")
        .entry(agent_id.to_string())
        .or_insert_with(|| json!({}));
    if !agent.is_object() {
        *agent = json!({});
    }
    let section = agent
        .as_object_mut()
        .expect("agent entry is an object")
        .entry(block.to_string())
        .or_insert_with(|| json!({}));
    if !section.is_object() {
        *section = json!({});
    }
    section
        .as_object_mut()
        .expect("settings block is an object")
        .insert(key.to_string(), value);
}

// ---------------------------------------------------------------------------
// agent-admin-v1: /v1/admin/agents/settings[/update]
// ---------------------------------------------------------------------------

fn admin_snapshot(doc: &Value, agent_id: &str) -> Value {
    let block = agent_block(doc, agent_id, "admin");
    json!({
        "access": block.get("access").and_then(Value::as_str).filter(|v| *v == "full" || *v == "workspace").unwrap_or(DEFAULT_ACCESS),
        "autoApprove": block.get("autoApprove").and_then(Value::as_bool).unwrap_or(false),
        "autoApproveLocked": false,
    })
}

pub fn agent_settings_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    Ok(admin_snapshot(&store(ctx), &agent_id))
}

pub async fn agent_settings_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let access = opt_access(body)?;
    let auto_approve = opt_bool(body, "autoApprove")?;
    if access.is_none() && auto_approve.is_none() {
        return Err(invalid_request("invalid agent settings update"));
    }
    let doc = mutate_store(ctx, |doc| {
        if let Some(access) = &access {
            set_agent_key(doc, &agent_id, "admin", "access", json!(access));
        }
        if let Some(auto_approve) = auto_approve {
            set_agent_key(doc, &agent_id, "admin", "autoApprove", json!(auto_approve));
        }
        Ok(())
    })
    .await?;
    Ok(admin_snapshot(&doc, &agent_id))
}

// ---------------------------------------------------------------------------
// agent-host-settings-v1: /v1/admin/agents/host-settings[/update]
// ---------------------------------------------------------------------------

/// One per-agent flag that two route families write: `allowAutomation` and
/// `busyMessageMode` historically landed in the `host` block (host-settings
/// update) or the `own` block (defaults choice), so a value saved through
/// one route read back as unset through the other. The Bun host keeps one
/// agent record field; here reads consult `own` first (the block the
/// defaults/new-chat/plan-card routes use) and fall back to `host`, and
/// every write mirrors both blocks, so the routes can no longer diverge.
fn own_or_host_flag(doc: &Value, agent_id: &str, key: &str) -> Option<bool> {
    agent_block(doc, agent_id, "own")
        .get(key)
        .and_then(Value::as_bool)
        .or_else(|| {
            agent_block(doc, agent_id, "host")
                .get(key)
                .and_then(Value::as_bool)
        })
}

fn own_or_host_busy(doc: &Value, agent_id: &str) -> Value {
    let own = own_busy(doc, agent_id);
    if !own.is_null() {
        return own;
    }
    agent_block(doc, agent_id, "host")
        .get("busyMessageMode")
        .cloned()
        .filter(|v| valid_mode(v).is_some())
        .unwrap_or(Value::Null)
}

fn host_settings_snapshot(doc: &Value, agent_id: &str) -> Value {
    let host = agent_block(doc, agent_id, "host");
    let defaults = defaults_block(doc);
    let allow_automation = own_or_host_flag(doc, agent_id, "allowAutomation")
        .unwrap_or_else(|| defaults["allowAutomation"].as_bool().unwrap_or(false));
    json!({
        // Bun `agentComputerUseEnabled`: enabled unless explicitly false,
        // so a fresh agent reads `true` here.
        "computerUse": host.get("computerUse").and_then(Value::as_bool).unwrap_or(true),
        "allowAutomation": allow_automation,
        "busyMessageMode": own_or_host_busy(doc, agent_id),
        "defaultBusyMessageMode": host_busy_mode(doc),
    })
}

pub fn host_settings_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    Ok(host_settings_snapshot(&store(ctx), &agent_id))
}

pub async fn host_settings_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let computer_use = opt_bool(body, "computerUse")?;
    let allow_automation = opt_bool(body, "allowAutomation")?;
    let busy_mode = opt_busy_mode(body, "busyMessageMode")?;
    if computer_use.is_none() && allow_automation.is_none() && busy_mode.is_none() {
        return Err(invalid_request("invalid agent settings update"));
    }
    let doc = mutate_store(ctx, |doc| {
        if let Some(value) = computer_use {
            set_agent_key(doc, &agent_id, "host", "computerUse", json!(value));
        }
        if let Some(value) = allow_automation {
            set_agent_key(doc, &agent_id, "host", "allowAutomation", json!(value));
            set_agent_key(doc, &agent_id, "own", "allowAutomation", json!(value));
        }
        if let Some(value) = busy_mode {
            set_agent_key(doc, &agent_id, "host", "busyMessageMode", value.clone());
            set_agent_key(doc, &agent_id, "own", "busyMessageMode", value);
        }
        Ok(())
    })
    .await?;
    Ok(host_settings_snapshot(&doc, &agent_id))
}

// ---------------------------------------------------------------------------
// agent-defaults-v1: /v1/admin/agents/defaults[/update|/choice]
// ---------------------------------------------------------------------------

fn own_flag(doc: &Value, agent_id: &str, key: &str) -> Value {
    agent_block(doc, agent_id, "own")
        .get(key)
        .cloned()
        .filter(|v| v.is_null() || v.is_boolean())
        .unwrap_or(Value::Null)
}

fn own_busy(doc: &Value, agent_id: &str) -> Value {
    agent_block(doc, agent_id, "own")
        .get("busyMessageMode")
        .cloned()
        .filter(|v| v.is_null() || valid_mode(v).is_some())
        .unwrap_or(Value::Null)
}

fn defaults_overview(doc: &Value) -> Value {
    let mut agents = Vec::new();
    if let Some(map) = doc.get("agents").and_then(Value::as_object) {
        let mut ids: Vec<&str> = map
            .keys()
            .map(String::as_str)
            .filter(|id| is_identifier(id))
            .collect();
        ids.sort_unstable();
        ids.truncate(MAX_AGENTS);
        for agent_id in ids {
            agents.push(json!({
                "agentId": agent_id,
                "allowAutomation": own_or_host_flag(doc, agent_id, "allowAutomation")
                    .map(Value::Bool)
                    .unwrap_or(Value::Null),
                "allowNewChat": own_flag(doc, agent_id, "allowNewChat"),
                "quickAcknowledgement": own_flag(doc, agent_id, "quickAcknowledgement"),
                "busyMessageMode": own_or_host_busy(doc, agent_id),
            }));
        }
    }
    json!({
        "defaults": defaults_block(doc),
        "busyMessageMode": host_busy_mode(doc),
        "agents": agents,
    })
}

pub fn agent_defaults_read(ctx: &Ctx) -> Value {
    defaults_overview(&store(ctx))
}

/// IPC `isPlanStartAfterMs`: null, or a whole-ms count in 5000..=2147483647.
fn valid_plan_start(value: &Value) -> Result<Option<Value>, RpcError> {
    match value {
        Value::Null => Ok(Some(Value::Null)),
        Value::Number(_) => match valid_count(value) {
            Some(ms) if (5_000..=2_147_483_647).contains(&ms) && ms % 1_000 == 0 => {
                Ok(Some(json!(ms)))
            }
            _ => Err(invalid_request("invalid agent defaults")),
        },
        _ => Err(invalid_request("invalid agent defaults")),
    }
}

/// IPC `isAutomationRunsPerHour`: whole count in 1..=10000.
fn valid_runs_per_hour(value: &Value) -> Result<u64, RpcError> {
    match valid_count(value) {
        Some(n) if (1..=10_000).contains(&n) => Ok(n),
        _ => Err(invalid_request("invalid agent defaults")),
    }
}

pub async fn agent_defaults_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    if !body.is_object() {
        return Err(invalid_request("invalid agent defaults"));
    }
    // Validate everything before touching the store.
    let mut flag_updates: Vec<(&str, bool)> = Vec::new();
    for key in FLAG_KEYS {
        if let Some(value) = body.get(key) {
            flag_updates.push((
                key,
                value
                    .as_bool()
                    .ok_or_else(|| invalid_request("invalid agent defaults"))?,
            ));
        }
    }
    let plan_start = match body.get("planStartAfterMs") {
        Some(value) => Some(valid_plan_start(value)?),
        None => None,
    };
    let runs = match body.get("automationRunsPerHour") {
        Some(value) => Some(valid_runs_per_hour(value)?),
        None => None,
    };
    let commit = opt_bool(body, "commitCoAuthor")?;
    let busy = match body.get("busyMessageMode") {
        Some(value) => {
            Some(valid_mode(value).ok_or_else(|| invalid_request("invalid agent defaults"))?)
        }
        None => None,
    };

    let doc = mutate_store(ctx, |doc| {
        let root = doc
            .as_object_mut()
            .ok_or_else(|| invalid_request("invalid agent defaults"))?;
        let defaults = root
            .entry("defaults".to_string())
            .or_insert_with(|| json!({}));
        if !defaults.is_object() {
            *defaults = json!({});
        }
        let defaults = defaults.as_object_mut().expect("defaults is an object");
        for (key, value) in flag_updates {
            defaults.insert(key.to_string(), json!(value));
        }
        if let Some(value) = plan_start.flatten() {
            defaults.insert("planStartAfterMs".to_string(), value);
        }
        if let Some(runs) = runs {
            defaults.insert("automationRunsPerHour".to_string(), json!(runs));
        }
        if let Some(commit) = commit {
            defaults.insert("commitCoAuthor".to_string(), json!(commit));
        }
        if let Some(mode) = busy {
            root.insert("busyMessageMode".to_string(), json!(mode));
        }
        Ok(())
    })
    .await?;
    Ok(defaults_overview(&doc))
}

pub async fn agent_defaults_choice(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let ids = body
        .get("agentIds")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("invalid agent default choice"))?;
    if ids.len() > MAX_AGENTS {
        return Err(invalid_request("invalid agent default choice"));
    }
    let mut agent_ids: Vec<String> = Vec::with_capacity(ids.len());
    for id in ids {
        let id = id
            .as_str()
            .filter(|value| is_identifier(value))
            .ok_or_else(|| invalid_request("invalid agent default choice"))?;
        agent_ids.push(id.to_string());
    }
    let setting = body
        .get("setting")
        .and_then(Value::as_str)
        .filter(|value| CHOICE_SETTINGS.contains(value))
        .ok_or_else(|| invalid_request("invalid agent default choice"))?
        .to_string();
    let choice = body
        .get("choice")
        .and_then(Value::as_str)
        .filter(|value| matches!(*value, "default" | "on" | "off"))
        .ok_or_else(|| invalid_request("invalid agent default choice"))?
        .to_string();

    let value: Value = if setting == "busyMessageMode" {
        match choice.as_str() {
            "default" => Value::Null,
            "on" => json!("steer"),
            _ => json!("queue"),
        }
    } else {
        match choice.as_str() {
            "default" => Value::Null,
            _ => json!(choice == "on"),
        }
    };

    let doc = mutate_store(ctx, |doc| {
        for agent_id in &agent_ids {
            set_agent_key(doc, agent_id, "own", &setting, value.clone());
            // Mirror the two settings the host-settings routes also own.
            if setting == "allowAutomation" || setting == "busyMessageMode" {
                set_agent_key(doc, agent_id, "host", &setting, value.clone());
            }
        }
        Ok(())
    })
    .await?;
    Ok(defaults_overview(&doc))
}

// ---------------------------------------------------------------------------
// agent-new-chat-v1: /v1/admin/agents/new-chat[/update]
// agent-builtin-memory-v1: /v1/admin/agents/builtin-memory[/update]
// ---------------------------------------------------------------------------

/// Unknown agent is a 404 on the per-agent app routes (Bun `requireAgent`).
async fn require_known_agent(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    if agent_exists(ctx, agent_id).await? {
        Ok(())
    } else {
        Err(RpcError::new("agent_not_found", "agent not found", 404))
    }
}

/// Effective `allowNewChat`: the agent's own flag when set, else the host
/// default (`own ?? defaults.allowNewChat`, `false` on a fresh install).
fn new_chat_snapshot(doc: &Value, agent_id: &str) -> Value {
    let allow_new_chat = own_flag(doc, agent_id, "allowNewChat")
        .as_bool()
        .unwrap_or_else(|| {
            defaults_block(doc)["allowNewChat"]
                .as_bool()
                .unwrap_or(false)
        });
    json!({ "allowNewChat": allow_new_chat })
}

pub async fn new_chat_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    require_known_agent(ctx, &agent_id).await?;
    Ok(new_chat_snapshot(&store(ctx), &agent_id))
}

pub async fn new_chat_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    // The codec requires the boolean (no omission, no coercion): 400 first.
    let allow_new_chat = body
        .get("allowNewChat")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("invalid new chat setting"))?;
    require_known_agent(ctx, &agent_id).await?;
    let doc = mutate_store(ctx, |doc| {
        set_agent_key(doc, &agent_id, "own", "allowNewChat", json!(allow_new_chat));
        Ok(())
    })
    .await?;
    Ok(new_chat_snapshot(&doc, &agent_id))
}

/// Builtin memory is a host flag with a truthful default of enabled
/// (`memory !== false`); an absent or non-boolean own value means `true`.
fn memory_snapshot(doc: &Value, agent_id: &str) -> Value {
    let memory = agent_block(doc, agent_id, "own")
        .get("memory")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    json!({ "memory": memory })
}

pub async fn memory_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    require_known_agent(ctx, &agent_id).await?;
    Ok(memory_snapshot(&store(ctx), &agent_id))
}

pub async fn memory_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let memory = body
        .get("memory")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("invalid memory setting"))?;
    require_known_agent(ctx, &agent_id).await?;
    let doc = mutate_store(ctx, |doc| {
        set_agent_key(doc, &agent_id, "own", "memory", json!(memory));
        Ok(())
    })
    .await?;
    Ok(memory_snapshot(&doc, &agent_id))
}

// ---------------------------------------------------------------------------
// media-approval-choice-v1: /v1/agent-approvals/media/*
// ---------------------------------------------------------------------------

/// The `muted` preference has no store of its own: it is the negation
/// of `askWhenBlocked` in the `media-approval-credits` section (the
/// same section `media_approval_credits.rs` reads and writes — one
/// source of truth, mirroring the Bun `creditAsksControl`, where an
/// admin's mute writes `askWhenBlocked = !muted`). This host is
/// single-user, so the only member is the owner, who is an admin; the
/// Bun's separate per-member mute list is not implemented.
const MEDIA_APPROVAL_CREDITS_SECTION: &str = "media-approval-credits";

/// The retired pre-unification home of the `muted` preference:
/// `{"muted": bool}`, one flag for the single user. Nothing writes it
/// any more; `migrate_legacy_media_muted` folds a leftover file into
/// `MEDIA_APPROVAL_CREDITS_SECTION` and deletes it.
const MEDIA_APPROVAL_MUTED_LEGACY_SECTION: &str = "media-approval-muted";

/// The four credits-hold actions (`CREDITS_HOLD_ACTIONS` in
/// `packages/contracts/src/ipc-media-approval.ts`).
const MEDIA_HOLD_ACTIONS: [&str; 4] = ["continue", "enable", "skip", "mute"];

/// No media approval is ever pending on this host (no media engine),
/// so answering one is always a 409 — the Bun `InactiveAttentionRequest`.
fn media_approval_inactive() -> RpcError {
    RpcError::new(
        "media_approval_inactive",
        "no media approval is pending for this request",
        409,
    )
}

/// A media-approval request id: a number or a non-empty identifier
/// string (`isRequestId` in `packages/contracts/src/ipc-bounded-values.ts`).
fn parse_media_request_id(body: &Value) -> Result<Value, RpcError> {
    match body.get("requestId") {
        Some(Value::Number(_)) => Ok(body["requestId"].clone()),
        Some(Value::String(id)) if !id.is_empty() && utf16_len_ok(id, 256) => Ok(json!(id)),
        _ => Err(invalid_request("media approval requestId is invalid")),
    }
}

/// `POST /v1/agent-approvals/media/read` `{agentId, requestId}`:
/// `{media: null, hold: null}` — no media offer can be pending on this
/// host, so the empty answer is the true one. Unknown agent is 404.
pub async fn media_approval_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let _request_id = parse_media_request_id(body)?;
    require_known_agent(ctx, &agent_id).await?;
    Ok(json!({"media": null, "hold": null}))
}

/// The media choice the codec requires: a model id, nullable
/// aspect/resolution, a nullable duration in seconds (1..600) and the
/// audio flag (`media-approval-choice-v1.ts`). The model id is only
/// shape-checked: the credit-media model registry does not exist on
/// this host, so no offer can name a model this host would accept.
fn parse_media_choice(body: &Value) -> Result<(), RpcError> {
    let choice = body
        .get("choice")
        .and_then(Value::as_object)
        .ok_or_else(|| invalid_request("media approval choice is invalid"))?;
    match choice.get("model").and_then(Value::as_str) {
        Some(model) if !model.is_empty() && utf16_len_ok(model, 128) => {}
        _ => return Err(invalid_request("media approval model is invalid")),
    }
    for key in ["aspect", "resolution"] {
        match choice.get(key) {
            None | Some(Value::Null) => {}
            Some(Value::String(value)) if !value.is_empty() && utf16_len_ok(value, 128) => {}
            _ => return Err(invalid_request("media approval choice is invalid")),
        }
    }
    match choice.get("duration") {
        None | Some(Value::Null) => {}
        Some(Value::Number(n)) if n.as_u64().is_some_and(|n| (1..=600).contains(&n)) => {}
        _ => return Err(invalid_request("media approval duration is invalid")),
    }
    if !matches!(choice.get("audio"), Some(Value::Bool(_))) {
        return Err(invalid_request("media approval audio is invalid"));
    }
    Ok(())
}

/// `POST /v1/agent-approvals/media/respond`: the body is validated like
/// the Bun (`parseRespondToMediaApprovalInput`, 400 on malformed input)
/// and the agent must exist (404), but there is never a pending offer
/// to answer, so the answer is always 409.
pub async fn media_approval_respond(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let _request_id = parse_media_request_id(body)?;
    parse_media_choice(body)?;
    require_known_agent(ctx, &agent_id).await?;
    Err(media_approval_inactive())
}

/// `POST /v1/agent-approvals/media/hold`: same shape as `respond` —
/// validated body, known agent, then 409 because no credits hold can
/// be pending on this host.
pub async fn media_approval_hold(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let _request_id = parse_media_request_id(body)?;
    let action = body
        .get("action")
        .and_then(Value::as_str)
        .filter(|action| MEDIA_HOLD_ACTIONS.contains(action))
        .ok_or_else(|| invalid_request("media approval hold action is invalid"))?;
    let _ = action;
    require_known_agent(ctx, &agent_id).await?;
    Err(media_approval_inactive())
}

/// `POST /v1/agent-approvals/media/muted` `{muted: bool}`: store the
/// preference as `askWhenBlocked = !muted` in the
/// `media-approval-credits` section (read-modify-write, so the other
/// credits fields are preserved). The Bun answers 204 empty; this
/// handler returns `{}` and the dispatch arm maps it to 204.
pub async fn media_muted(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let muted = body
        .get("muted")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("media approval muted is invalid"))?;
    settings::mutate(ctx, MEDIA_APPROVAL_CREDITS_SECTION, move |doc| {
        doc.as_object_mut()
            .expect("settings doc is an object")
            .insert("askWhenBlocked".to_string(), json!(!muted));
        Ok(())
    })
    .await?;
    Ok(json!({}))
}

/// Lazily migrate a leftover `media-approval-muted` section
/// (`{"muted": bool}`) into `askWhenBlocked` in the credits section,
/// then delete the legacy file. Idempotent and safe to run on every
/// read: with no legacy section (missing, empty or corrupt file, all
/// of which `settings::load` reports as `{}`) it returns without
/// writing anything. An explicit boolean `askWhenBlocked` already in
/// the credits section wins over the legacy value; the legacy file is
/// still removed. A legacy section without a boolean `muted` carries
/// no preference to translate and is only removed. The new value is
/// written before the legacy file is deleted, so a crash in between
/// just re-runs the cleanup on the next read. Any write failure is
/// logged and swallowed — the caller degrades to reading the credits
/// section as-is and the next read retries.
/// Public because the credits snapshot (`media_approval_credits.rs`,
/// in `openbot-features-c`, which already depends on this crate) reads
/// the same `askWhenBlocked` flag and must migrate before answering,
/// not only `muted/read`.
pub async fn migrate_legacy_media_muted(ctx: &Ctx) {
    let legacy = settings::load(ctx, MEDIA_APPROVAL_MUTED_LEGACY_SECTION);
    let Some(legacy) = legacy.as_object().filter(|doc| !doc.is_empty()) else {
        return;
    };
    if let Some(muted) = legacy.get("muted").and_then(Value::as_bool) {
        // Skip the write entirely when the credits section already
        // holds an explicit value; the re-check inside `mutate` (under
        // the section lock) closes the race with a concurrent writer.
        let explicit = settings::load(ctx, MEDIA_APPROVAL_CREDITS_SECTION)
            .get("askWhenBlocked")
            .and_then(Value::as_bool)
            .is_some();
        if !explicit {
            let migrated = settings::mutate(ctx, MEDIA_APPROVAL_CREDITS_SECTION, move |doc| {
                let root = doc.as_object_mut().expect("settings doc is an object");
                if root
                    .get("askWhenBlocked")
                    .and_then(Value::as_bool)
                    .is_none()
                {
                    root.insert("askWhenBlocked".to_string(), json!(!muted));
                }
                Ok(())
            })
            .await;
            if migrated.is_err() {
                // Keep the legacy file so the next read retries.
                eprintln!("rpc: legacy media muted migration failed");
                return;
            }
        }
    }
    if settings::remove(ctx, MEDIA_APPROVAL_MUTED_LEGACY_SECTION).is_err() {
        eprintln!("rpc: legacy media muted migration failed");
    }
}

/// `POST /v1/agent-approvals/media/muted/read`: `{muted}`; `false` on a
/// fresh install (the Bun default: `askWhenBlocked` is `true`, so asks
/// are not muted). A leftover legacy `media-approval-muted` section is
/// migrated into `askWhenBlocked` first (see
/// `migrate_legacy_media_muted`).
pub async fn media_muted_read(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    migrate_legacy_media_muted(ctx).await;
    let ask_when_blocked = settings::load(ctx, MEDIA_APPROVAL_CREDITS_SECTION)
        .get("askWhenBlocked")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    Ok(json!({"muted": !ask_when_blocked}))
}

// ---------------------------------------------------------------------------
// routine-check-scripts-v1: /v1/routine-check-scripts[/remove]
// ---------------------------------------------------------------------------

/// `POST /v1/routine-check-scripts` `{agentId}`: `{routines: []}` —
/// always empty, because there is no setter for a check script on this
/// host (see the module header). The agent must exist (404, Bun
/// `requireListedAgent`).
pub async fn routine_check_scripts(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    require_known_agent(ctx, &agent_id).await?;
    Ok(json!({"routines": []}))
}

/// `POST /v1/routine-check-scripts/remove` `{agentId, routineId}`:
/// `{routineId}` when the routine exists, 404 when it does not (Bun
/// `routineGone`). The check script itself is never stored here, so
/// there is nothing to clear — the route succeeds exactly like the Bun
/// when the routine has no script set.
pub async fn routine_check_script_remove(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = required_agent_id(body)?;
    let routine_id =
        body_id(body, "routineId").ok_or_else(|| invalid_request("routineId is required"))?;
    require_known_agent(ctx, &agent_id).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT routine_id FROM projection_agent_routines \
             WHERE routine_id = {routine} AND agent_id = {agent} LIMIT 1;",
            routine = sql_lit(&routine_id),
            agent = sql_lit(&agent_id),
        ),
    )
    .await?;
    if rows.is_empty() {
        return Err(RpcError::new("not_found", "routine not found", 404));
    }
    Ok(json!({"routineId": routine_id}))
}

// ---------------------------------------------------------------------------
// channel-picture-v1: ANY /v1/channels/image
// ---------------------------------------------------------------------------

/// `ANY /v1/channels/image?channelId=&v=`: the channel picture. The
/// channel must exist (404 `channel not found`, Bun parity); a known
/// channel has no picture on this host — images are stored as files by
/// the Bun and this host keeps no image store — so GET is a 404, and
/// PUT (upload) / DELETE (clear) are honest 400s. The `v` query param
/// is accepted and ignored: there is no version to match.
pub async fn channel_picture(
    ctx: &Ctx,
    method: &str,
    query: &[(String, String)],
) -> Result<Value, RpcError> {
    let channel_id = query_get(query, "channelId")
        .filter(|id| !id.is_empty() && utf16_len_ok(id, 128))
        .ok_or_else(|| invalid_request("channelId is required"))?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT channel_id FROM projection_channels WHERE channel_id = {id} LIMIT 1;",
            id = sql_lit(&channel_id),
        ),
    )
    .await?;
    if rows.is_empty() {
        return Err(RpcError::new("not_found", "channel not found", 404));
    }
    if method == "GET" {
        return Err(RpcError::new("not_found", "channel has no picture", 404));
    }
    Err(invalid_request(
        "channel pictures are unavailable on this host",
    ))
}

// ---------------------------------------------------------------------------
// history-extent-v1: GET /v1/direct/conversations/*/page
// ---------------------------------------------------------------------------

/// The single answer of `GET /v1/direct/conversations/<member>/page`
/// (`history-extent-v1`): 400 `invalid_request`. Direct messages
/// between team members have no store on this host — the DM routes are
/// not served at all — so there is no conversation page to read. The
/// capability is **not** announced.
pub fn direct_page_unavailable() -> RpcError {
    invalid_request("direct messages are unavailable on this host")
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Turn context (lane B4): effective per-agent settings, limits, plan card
// ---------------------------------------------------------------------------

/// Bun task-limit constants (ipc-agent-tasks.ts). The per-agent task-limit
/// *store* does not live in this lane (no route here writes it), so the
/// effective value below is a pure computation over caller-supplied inputs
/// and `storeSupported` is explicitly `false`: the dispatcher must not
/// announce a stored task limit from this helper.
pub const TASK_LIMIT_DEFAULT: u64 = 4;
pub const TASK_LIMIT_AGENT_MAX: u64 = 4;
pub const TASK_LIMIT_HOST_MAX: u64 = 64;

/// Pure Bun `agentTaskLimit`: a provider without concurrent turns is
/// pinned to 1; otherwise the agent's own limit (1..=4) wins, then the
/// host default (1..=64), then 4. Out-of-range inputs are ignored, never
/// clamped into a value nobody configured.
pub fn effective_task_limit(
    own: Option<u64>,
    host_default: Option<u64>,
    concurrent_turns: bool,
) -> Value {
    if !concurrent_turns {
        return json!({"limit": 1, "source": "single-turn-provider", "storeSupported": false});
    }
    if let Some(limit) = own.filter(|n| (1..=TASK_LIMIT_AGENT_MAX).contains(n)) {
        return json!({"limit": limit, "source": "agent", "storeSupported": false});
    }
    if let Some(limit) = host_default.filter(|n| (1..=TASK_LIMIT_HOST_MAX).contains(n)) {
        return json!({"limit": limit, "source": "host-default", "storeSupported": false});
    }
    json!({"limit": TASK_LIMIT_DEFAULT, "source": "default", "storeSupported": false})
}

/// Pure effective settings for one agent from a settings document: every
/// value the turn lane needs, resolved own ?? host ?? defaults with the
/// Bun fresh-install defaults (access `full`, computerUse/memory/commit
/// co-author on, automation/new-chat/plan-card off, busy `queue`,
/// plan start 10s, 30 automation runs/hour). `planCard.autoStartAfterMs`
/// is the delay after which a surfaced plan card starts on its own (Bun
/// tool-router: `planStartAfterMs`, `null` = wait for the user); it is
/// `null` when the plan card itself is off, because no card is surfaced.
pub fn effective_agent_settings_context_from(doc: &Value, agent_id: &str) -> Value {
    let defaults = defaults_block(doc);
    let admin = admin_snapshot(doc, agent_id);
    let host = host_settings_snapshot(doc, agent_id);
    let quick_ack = own_flag(doc, agent_id, "quickAcknowledgement")
        .as_bool()
        .unwrap_or_else(|| defaults["quickAcknowledgement"].as_bool().unwrap_or(false));
    let plan_start = defaults["planStartAfterMs"].clone();
    let busy_own = own_or_host_busy(doc, agent_id);
    let busy_effective = if busy_own.is_null() {
        json!(host_busy_mode(doc))
    } else {
        busy_own.clone()
    };
    json!({
        "supported": true,
        "agentId": agent_id,
        "access": admin["access"],
        "workspaceOnly": admin["access"] == "workspace",
        "autoApprove": admin["autoApprove"],
        "computerUse": host["computerUse"],
        "allowAutomation": host["allowAutomation"],
        "allowNewChat": new_chat_snapshot(doc, agent_id)["allowNewChat"],
        "quickAcknowledgement": quick_ack,
        "busyMessageMode": busy_effective,
        "busyMessageModeOwn": busy_own,
        "defaultBusyMessageMode": host["defaultBusyMessageMode"],
        "memoryEnabled": memory_snapshot(doc, agent_id)["memory"],
        "commitCoAuthor": defaults["commitCoAuthor"],
        "limits": {
            "automationRunsPerHour": defaults["automationRunsPerHour"],
            "planStartAfterMs": plan_start.clone(),
            "taskLimit": {
                "supported": false,
                "reason": "no per-agent task-limit store in this lane; use effective_task_limit with caller-supplied values",
                "default": TASK_LIMIT_DEFAULT,
                "agentMax": TASK_LIMIT_AGENT_MAX,
                "hostMax": TASK_LIMIT_HOST_MAX,
            },
        },
        "planCard": {
            "supported": true,
            "quickAcknowledgement": quick_ack,
            "planStartAfterMs": plan_start,
            "autoStartAfterMs": if quick_ack { plan_start } else { Value::Null },
        },
        "unsupported": ["taskLimitStore"],
    })
}

/// Effective settings from the real store (unknown agents read the
/// fresh-install defaults, like the read routes).
pub fn effective_agent_settings_context(ctx: &Ctx, agent_id: &str) -> Value {
    effective_agent_settings_context_from(&store(ctx), agent_id)
}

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
            "requestId": format!("agent-settings-{}", new_uuid()),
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

    #[tokio::test]
    async fn agent_admin_settings_round_trip_and_validation() {
        let dir = scratch("agent-settings-admin");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/admin/agents/settings", json!({"agentId": "a1"})).await;
        let body = result_body(&frame).clone();
        assert_eq!(
            body,
            json!({"access": "full", "autoApprove": false, "autoApproveLocked": false})
        );

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/settings/update",
            json!({"agentId": "a1", "access": "workspace", "autoApprove": true}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"access": "workspace", "autoApprove": true, "autoApproveLocked": false})
        );

        let frame = rpc(&ctx, "/v1/admin/agents/settings", json!({"agentId": "a1"})).await;
        assert_eq!(result_body(&frame)["access"], "workspace");
        // A fresh read for another agent still gets the defaults.
        let frame = rpc(&ctx, "/v1/admin/agents/settings", json!({"agentId": "a2"})).await;
        assert_eq!(result_body(&frame)["access"], "full");

        // Invalid: missing agentId, bad access, empty update, wrong type.
        assert_invalid(&rpc(&ctx, "/v1/admin/agents/settings", json!({})).await);
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/settings/update",
                json!({"agentId": "a1", "access": "root"}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/settings/update",
                json!({"agentId": "a1"}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/settings/update",
                json!({"agentId": "a1", "autoApprove": "yes"}),
            )
            .await,
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_host_settings_round_trip_and_effective_automation() {
        let dir = scratch("agent-settings-host");
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/host-settings",
            json!({"agentId": "a1"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"computerUse": true, "allowAutomation": false, "busyMessageMode": null, "defaultBusyMessageMode": "queue"})
        );

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/host-settings/update",
            json!({"agentId": "a1", "computerUse": true, "busyMessageMode": "steer"}),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["computerUse"], true);
        assert_eq!(body["busyMessageMode"], "steer");

        // Clearing the busy mode with an explicit null round-trips.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/host-settings/update",
            json!({"agentId": "a1", "busyMessageMode": null}),
        )
        .await;
        assert!(result_body(&frame)["busyMessageMode"].is_null());

        // allowAutomation inherits the defaults block until set per agent.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/defaults/update",
            json!({"allowAutomation": true}),
        )
        .await;
        assert_eq!(result_body(&frame)["defaults"]["allowAutomation"], true);
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/host-settings",
            json!({"agentId": "a1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["allowAutomation"], true);

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/host-settings/update",
            json!({"agentId": "a1", "allowAutomation": false}),
        )
        .await;
        assert_eq!(result_body(&frame)["allowAutomation"], false);

        // Invalid: empty update and a bogus mode.
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/host-settings/update",
                json!({"agentId": "a1"}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/host-settings/update",
                json!({"agentId": "a1", "busyMessageMode": "pause"}),
            )
            .await,
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_defaults_overview_update_and_choice() {
        let dir = scratch("agent-settings-defaults");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/admin/agents/defaults", json!({})).await;
        let body = result_body(&frame).clone();
        assert_eq!(
            body["defaults"],
            json!({
                "allowAutomation": false,
                "allowNewChat": false,
                "quickAcknowledgement": false,
                "planStartAfterMs": 10_000,
                "automationRunsPerHour": 30,
                "commitCoAuthor": true,
            })
        );
        assert_eq!(body["busyMessageMode"], "queue");
        assert_eq!(body["agents"], json!([]));

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/defaults/update",
            json!({
                "allowAutomation": true,
                "planStartAfterMs": null,
                "automationRunsPerHour": 12,
                "commitCoAuthor": false,
                "busyMessageMode": "steer",
            }),
        )
        .await;
        let body = result_body(&frame).clone();
        assert_eq!(body["defaults"]["allowAutomation"], true);
        assert!(body["defaults"]["planStartAfterMs"].is_null());
        assert_eq!(body["defaults"]["automationRunsPerHour"], 12);
        assert_eq!(body["defaults"]["commitCoAuthor"], false);
        assert_eq!(body["busyMessageMode"], "steer");

        // The host-wide busy default now shows on host-settings reads.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/host-settings",
            json!({"agentId": "a1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["defaultBusyMessageMode"], "steer");

        // Choice: on -> true, default -> null, busy on -> steer.
        rpc(
            &ctx,
            "/v1/admin/agents/defaults/choice",
            json!({"agentIds": ["a1", "a2"], "setting": "allowAutomation", "choice": "on"}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/defaults/choice",
            json!({"agentIds": ["a1"], "setting": "busyMessageMode", "choice": "on"}),
        )
        .await;
        let agents = result_body(&frame)["agents"]
            .as_array()
            .expect("agents array")
            .clone();
        assert_eq!(agents.len(), 2);
        let a1 = agents
            .iter()
            .find(|a| a["agentId"] == "a1")
            .expect("a1 listed");
        assert_eq!(a1["allowAutomation"], true);
        assert!(a1["allowNewChat"].is_null());
        assert_eq!(a1["busyMessageMode"], "steer");

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/defaults/choice",
            json!({"agentIds": ["a1"], "setting": "allowAutomation", "choice": "default"}),
        )
        .await;
        let a1 = result_body(&frame)["agents"]
            .as_array()
            .unwrap()
            .iter()
            .find(|a| a["agentId"] == "a1")
            .expect("a1 listed")
            .clone();
        assert!(a1["allowAutomation"].is_null());

        // Read-back still returns what was set.
        let frame = rpc(&ctx, "/v1/admin/agents/defaults", json!({})).await;
        assert_eq!(result_body(&frame)["busyMessageMode"], "steer");

        // Invalid: out-of-range numbers, bad mode, bad choice shape.
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/defaults/update",
                json!({"planStartAfterMs": 4999}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/defaults/update",
                json!({"automationRunsPerHour": 0}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/defaults/update",
                json!({"busyMessageMode": "pause"}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/defaults/choice",
                json!({"agentIds": ["a1"], "setting": "nope", "choice": "on"}),
            )
            .await,
        );
        assert_invalid(
            &rpc(
                &ctx,
                "/v1/admin/agents/defaults/choice",
                json!({"agentIds": "a1", "setting": "allowAutomation", "choice": "on"}),
            )
            .await,
        );
        let _ = std::fs::remove_dir_all(&dir);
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
        .expect("seed agent settings fixture");
    }

    #[tokio::test]
    async fn new_chat_effective_flag_follows_own_then_defaults() {
        let dir = scratch("agent-settings-new-chat");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Nothing saved: the host default (false on a fresh install).
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/new-chat",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({"allowNewChat": false}));

        // A host-wide default change is visible while there is no own value.
        rpc(
            &ctx,
            "/v1/admin/agents/defaults/update",
            json!({"allowNewChat": true}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/new-chat",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["allowNewChat"], true);

        // Update -> response and next read agree, and own wins over defaults.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/new-chat/update",
            json!({"agentId": "agent-1", "allowNewChat": false}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({"allowNewChat": false}));
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/new-chat",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["allowNewChat"], false);

        // Clearing the own value makes the default effective again.
        rpc(
            &ctx,
            "/v1/admin/agents/defaults/choice",
            json!({"agentIds": ["agent-1"], "setting": "allowNewChat", "choice": "default"}),
        )
        .await;
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/new-chat",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["allowNewChat"], true);
        let stored = settings::load(&ctx, SECTION);
        assert!(stored["agents"]["agent-1"]["own"]["allowNewChat"].is_null());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn builtin_memory_defaults_true_and_round_trips_false() {
        let dir = scratch("agent-settings-memory");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Honest default: builtin memory is on until explicitly turned off.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/builtin-memory",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({"memory": true}));

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/builtin-memory/update",
            json!({"agentId": "agent-1", "memory": false}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({"memory": false}));
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/builtin-memory",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["memory"], false);

        let stored = settings::load(&ctx, SECTION);
        assert_eq!(stored["agents"]["agent-1"]["own"]["memory"], false);

        let frame = rpc(
            &ctx,
            "/v1/admin/agents/builtin-memory/update",
            json!({"agentId": "agent-1", "memory": true}),
        )
        .await;
        assert_eq!(result_body(&frame)["memory"], true);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn new_chat_and_memory_unknown_agent_is_404() {
        let dir = scratch("agent-settings-app-404");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            ("/v1/admin/agents/new-chat", json!({"agentId": "ghost"})),
            (
                "/v1/admin/agents/new-chat/update",
                json!({"agentId": "ghost", "allowNewChat": true}),
            ),
            (
                "/v1/admin/agents/builtin-memory",
                json!({"agentId": "ghost"}),
            ),
            (
                "/v1/admin/agents/builtin-memory/update",
                json!({"agentId": "ghost", "memory": true}),
            ),
        ] {
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(frame["error"]["status"], 404, "{path}: {frame}");
            assert_eq!(frame["error"]["code"], "agent_not_found", "{path}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn new_chat_and_memory_reject_malformed_bodies() {
        let dir = scratch("agent-settings-app-400");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for (path, body) in [
            // Missing/invalid agentId.
            ("/v1/admin/agents/new-chat", json!({})),
            ("/v1/admin/agents/new-chat", json!({"agentId": ""})),
            ("/v1/admin/agents/builtin-memory", json!({})),
            ("/v1/admin/agents/builtin-memory", json!({"agentId": 7})),
            // The boolean is required, not coercible or omittable.
            (
                "/v1/admin/agents/new-chat/update",
                json!({"agentId": "agent-1"}),
            ),
            (
                "/v1/admin/agents/new-chat/update",
                json!({"agentId": "agent-1", "allowNewChat": "yes"}),
            ),
            (
                "/v1/admin/agents/new-chat/update",
                json!({"agentId": "agent-1", "allowNewChat": null}),
            ),
            (
                "/v1/admin/agents/builtin-memory/update",
                json!({"agentId": "agent-1"}),
            ),
            (
                "/v1/admin/agents/builtin-memory/update",
                json!({"agentId": "agent-1", "memory": 1}),
            ),
        ] {
            let frame = rpc(&ctx, path, body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{path}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
        }

        // Rejected updates wrote nothing.
        assert_eq!(settings::load(&ctx, SECTION), json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn corrupt_settings_file_reads_defaults_and_refuses_writes() {
        let dir = scratch("agent-settings-corrupt");
        let ctx = ctx_for(&dir);
        let settings_dir = dir.join("settings");
        std::fs::create_dir_all(&settings_dir).unwrap();
        std::fs::write(settings_dir.join("agent-settings.json"), b"{ corrupt ]").unwrap();

        let frame = rpc(&ctx, "/v1/admin/agents/settings", json!({"agentId": "a1"})).await;
        assert_eq!(result_body(&frame)["access"], "full");
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/host-settings",
            json!({"agentId": "a1"}),
        )
        .await;
        assert_eq!(result_body(&frame)["computerUse"], true);
        let frame = rpc(&ctx, "/v1/admin/agents/defaults", json!({})).await;
        assert_eq!(result_body(&frame)["defaults"]["automationRunsPerHour"], 30);
        assert_eq!(result_body(&frame)["busyMessageMode"], "queue");

        // A write over the corrupt section fails loud instead of
        // silently discarding it (`settings::mutate` loads strict),
        // and the damaged bytes are preserved for manual recovery.
        let frame = rpc(
            &ctx,
            "/v1/admin/agents/settings/update",
            json!({"agentId": "a1", "autoApprove": true}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "host_error", "{frame}");
        assert_eq!(
            std::fs::read(settings_dir.join("agent-settings.json")).unwrap(),
            b"{ corrupt ]"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// One RPC round-trip with an explicit method (the `rpc` helper above
    /// is POST-only).
    async fn rpc_method(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("agent-settings-{}", new_uuid()),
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

    fn sqlite(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        if let Err(err) = conn.execute_batch(sql) {
            panic!("fixture seed failed for {sql}: {err}");
        }
    }

    /// One known agent, one of its routines and one channel, so the
    /// store-backed routes have something real to resolve against.
    fn store_fixture(dir: &Path) {
        sqlite(
            dir,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT, updated_at TEXT, agent_json TEXT, sort_order INTEGER); \
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-05T10:00:00.000Z','{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',1); \
             CREATE TABLE projection_agent_routines (routine_id TEXT PRIMARY KEY, \
             agent_id TEXT NOT NULL); \
             INSERT INTO projection_agent_routines VALUES ('routine-1','agent-1'); \
             CREATE TABLE projection_channels (channel_id TEXT PRIMARY KEY, channel_json TEXT); \
             INSERT INTO projection_channels VALUES ('c-1','{\"id\":\"c-1\"}');",
        );
    }

    fn media_choice() -> Value {
        json!({
            "model": "image-model-1",
            "aspect": null,
            "resolution": null,
            "duration": null,
            "audio": false,
        })
    }

    #[tokio::test]
    async fn media_approval_read_is_empty_for_a_known_agent() {
        let dir = scratch("agent-settings-media-read");
        store_fixture(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/read",
            json!({"agentId": "agent-1", "requestId": "req-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"media": null, "hold": null}));

        // Unknown agent is 404; a malformed body is 400.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/read",
            json!({"agentId": "agent-nope", "requestId": "req-1"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/read",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_invalid(&frame);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn media_approval_respond_is_409_with_no_pending_offer() {
        let dir = scratch("agent-settings-media-respond");
        store_fixture(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/respond",
            json!({"agentId": "agent-1", "requestId": "req-1", "choice": media_choice()}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "media_approval_inactive", "{frame}");
        assert_eq!(frame["error"]["status"], 409, "{frame}");

        // Malformed bodies are 400 and never reach the 409.
        for body in [
            json!({"agentId": "agent-1", "requestId": "req-1"}),
            json!({"agentId": "agent-1", "requestId": "req-1", "choice": {}}),
            json!({"agentId": "agent-1", "requestId": "req-1", "choice": {"model": "", "audio": false}}),
            json!({"agentId": "agent-1", "requestId": "req-1", "choice": {"model": "m", "duration": 0, "audio": false}}),
            json!({"agentId": "agent-1", "requestId": "req-1", "choice": {"model": "m", "duration": 601, "audio": false}}),
            json!({"agentId": "agent-1", "requestId": "req-1", "choice": {"model": "m", "audio": "yes"}}),
        ] {
            let frame = rpc(&ctx, "/v1/agent-approvals/media/respond", body).await;
            assert_invalid(&frame);
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn media_approval_hold_is_409_with_no_pending_hold() {
        let dir = scratch("agent-settings-media-hold");
        store_fixture(&dir);
        let ctx = ctx_for(&dir);
        for action in ["continue", "enable", "skip", "mute"] {
            let frame = rpc(
                &ctx,
                "/v1/agent-approvals/media/hold",
                json!({"agentId": "agent-1", "requestId": "req-1", "action": action}),
            )
            .await;
            assert_eq!(frame["error"]["code"], "media_approval_inactive", "{frame}");
            assert_eq!(frame["error"]["status"], 409, "{frame}");
        }
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/hold",
            json!({"agentId": "agent-1", "requestId": "req-1", "action": "explode"}),
        )
        .await;
        assert_invalid(&frame);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn media_muted_round_trips_with_204() {
        let dir = scratch("agent-settings-media-muted");
        let ctx = ctx_for(&dir);

        // Fresh install: not muted (`askWhenBlocked` defaults to true).
        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": false}));

        // Mute: the Bun answers 204 empty. The write lands in the
        // shared `media-approval-credits` section as
        // `askWhenBlocked: false` — and nowhere else (the old separate
        // `media-approval-muted` section is gone).
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/muted",
            json!({"muted": true}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "expected 204: {frame}");
        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": true}));
        assert_eq!(
            settings::load(&ctx, MEDIA_APPROVAL_CREDITS_SECTION)["askWhenBlocked"],
            json!(false)
        );
        assert_eq!(settings::load(&ctx, "media-approval-muted"), json!({}));
        // The credits snapshot sees the same flag.
        let frame = rpc(&ctx, "/v1/admin/host/media-approval-credits", json!({})).await;
        assert_eq!(result_body(&frame)["askWhenBlocked"], json!(false));

        // The shared flag works the other way too: unmuting through the
        // credits update route unmutes `muted/read`.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/media-approval-credits/update",
            json!({"askWhenBlocked": true}),
        )
        .await;
        assert_eq!(result_body(&frame)["askWhenBlocked"], json!(true));
        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": false}));

        // Unmute again through `muted`; the other credits fields are
        // preserved by the read-modify-write.
        let frame = rpc(
            &ctx,
            "/v1/admin/host/media-approval-credits/update",
            json!({"credits": 10, "imageModel": "flux-1.schnell", "agents": false}),
        )
        .await;
        assert_eq!(result_body(&frame)["credits"], json!(10));
        assert_eq!(result_body(&frame)["imageModel"], json!("flux-1.schnell"));
        assert_eq!(result_body(&frame)["agents"], json!(false));
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/muted",
            json!({"muted": false}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "expected 204: {frame}");
        let frame = rpc(&ctx, "/v1/admin/host/media-approval-credits", json!({})).await;
        let body = result_body(&frame).clone();
        assert_eq!(body["askWhenBlocked"], json!(true));
        assert_eq!(body["credits"], json!(10));
        assert_eq!(body["imageModel"], json!("flux-1.schnell"));
        assert_eq!(body["agents"], json!(false));
        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": false}));

        // A non-boolean is 400 and leaves the stored value alone.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/media/muted",
            json!({"muted": "yes"}),
        )
        .await;
        assert_invalid(&frame);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn media_muted_read_migrates_legacy_section() {
        // Legacy `muted: true` with no credits section: the read
        // answers muted, writes `askWhenBlocked: false` and deletes
        // the legacy file; a second read is a no-op.
        let dir = scratch("agent-settings-media-muted-legacy");
        let ctx = ctx_for(&dir);
        settings::save(
            &ctx,
            MEDIA_APPROVAL_MUTED_LEGACY_SECTION,
            &json!({"muted": true}),
        )
        .map_err(|e| e.code)
        .expect("seed legacy section");
        let legacy_path = dir.join("settings").join("media-approval-muted.json");
        assert!(legacy_path.exists(), "legacy file seeded");

        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": true}));
        assert_eq!(
            settings::load(&ctx, MEDIA_APPROVAL_CREDITS_SECTION),
            json!({"askWhenBlocked": false})
        );
        assert!(!legacy_path.exists(), "legacy file removed by migration");
        assert_eq!(
            settings::load(&ctx, MEDIA_APPROVAL_MUTED_LEGACY_SECTION),
            json!({})
        );

        // Repeated migration is a no-op: same answer, nothing changes.
        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": true}));
        assert_eq!(
            settings::load(&ctx, MEDIA_APPROVAL_CREDITS_SECTION),
            json!({"askWhenBlocked": false})
        );
        assert!(!legacy_path.exists(), "legacy file stays removed");
        let _ = std::fs::remove_dir_all(&dir);

        // Legacy `muted: false` translates the other way and preserves
        // the other credits fields.
        let dir = scratch("agent-settings-media-muted-legacy-false");
        let ctx = ctx_for(&dir);
        settings::save(
            &ctx,
            MEDIA_APPROVAL_MUTED_LEGACY_SECTION,
            &json!({"muted": false}),
        )
        .map_err(|e| e.code)
        .expect("seed legacy section");
        settings::save(
            &ctx,
            MEDIA_APPROVAL_CREDITS_SECTION,
            &json!({"credits": 10}),
        )
        .map_err(|e| e.code)
        .expect("seed credits section");

        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": false}));
        assert_eq!(
            settings::load(&ctx, MEDIA_APPROVAL_CREDITS_SECTION),
            json!({"credits": 10, "askWhenBlocked": true})
        );
        assert!(
            !dir.join("settings")
                .join("media-approval-muted.json")
                .exists(),
            "legacy file removed by migration"
        );
        let _ = std::fs::remove_dir_all(&dir);

        // An explicit `askWhenBlocked` wins over the legacy value; the
        // legacy file is still removed and the credits section is
        // left untouched.
        let dir = scratch("agent-settings-media-muted-legacy-loses");
        let ctx = ctx_for(&dir);
        settings::save(
            &ctx,
            MEDIA_APPROVAL_MUTED_LEGACY_SECTION,
            &json!({"muted": true}),
        )
        .map_err(|e| e.code)
        .expect("seed legacy section");
        settings::save(
            &ctx,
            MEDIA_APPROVAL_CREDITS_SECTION,
            &json!({"askWhenBlocked": true, "credits": 3}),
        )
        .map_err(|e| e.code)
        .expect("seed credits section");

        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": false}));
        assert_eq!(
            settings::load(&ctx, MEDIA_APPROVAL_CREDITS_SECTION),
            json!({"askWhenBlocked": true, "credits": 3})
        );
        assert!(
            !dir.join("settings")
                .join("media-approval-muted.json")
                .exists(),
            "legacy file removed even when the new value wins"
        );
        let _ = std::fs::remove_dir_all(&dir);

        // A legacy section without a boolean `muted` carries no
        // preference: it is only removed, the default applies and the
        // credits section is not created.
        let dir = scratch("agent-settings-media-muted-legacy-corrupt");
        let ctx = ctx_for(&dir);
        settings::save(
            &ctx,
            MEDIA_APPROVAL_MUTED_LEGACY_SECTION,
            &json!({"muted": "yes"}),
        )
        .map_err(|e| e.code)
        .expect("seed legacy section");

        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": false}));
        assert_eq!(
            settings::load(&ctx, MEDIA_APPROVAL_CREDITS_SECTION),
            json!({})
        );
        assert!(
            !dir.join("settings")
                .join("media-approval-muted.json")
                .exists(),
            "corrupt legacy file removed"
        );
        let _ = std::fs::remove_dir_all(&dir);

        // No legacy section: nothing changes and nothing is written.
        let dir = scratch("agent-settings-media-muted-no-legacy");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "/v1/agent-approvals/media/muted/read", json!({})).await;
        assert_eq!(result_body(&frame), &json!({"muted": false}));
        assert!(
            !dir.join("settings").exists(),
            "read without a legacy section writes nothing"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn routine_check_scripts_list_is_empty_and_remove_needs_a_routine() {
        let dir = scratch("agent-settings-check-scripts");
        store_fixture(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc(
            &ctx,
            "/v1/routine-check-scripts",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"routines": []}));

        // Unknown agent is 404.
        let frame = rpc(
            &ctx,
            "/v1/routine-check-scripts",
            json!({"agentId": "agent-nope"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");

        // Removing the existing routine succeeds (nothing to clear).
        let frame = rpc(
            &ctx,
            "/v1/routine-check-scripts/remove",
            json!({"agentId": "agent-1", "routineId": "routine-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"routineId": "routine-1"}));

        // An unknown routine is 404.
        let frame = rpc(
            &ctx,
            "/v1/routine-check-scripts/remove",
            json!({"agentId": "agent-1", "routineId": "routine-nope"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn channel_picture_needs_a_channel_and_has_no_image() {
        let dir = scratch("agent-settings-channel-picture");
        store_fixture(&dir);
        let ctx = ctx_for(&dir);

        // No channelId at all is 400.
        let frame = rpc_method(&ctx, "GET", "/v1/channels/image", json!({})).await;
        assert_invalid(&frame);

        // Unknown channel is 404.
        let frame = rpc_method(
            &ctx,
            "GET",
            "/v1/channels/image?channelId=c-nope",
            json!({}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["message"], "channel not found", "{frame}");

        // A known channel has no picture: GET is 404.
        let frame = rpc_method(&ctx, "GET", "/v1/channels/image?channelId=c-1", json!({})).await;
        assert_eq!(frame["error"]["code"], "not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(
            frame["error"]["message"], "channel has no picture",
            "{frame}"
        );

        // PUT/DELETE need an image store this host does not have: 400.
        for method in ["PUT", "DELETE"] {
            let frame =
                rpc_method(&ctx, method, "/v1/channels/image?channelId=c-1", json!({})).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400, "{frame}");
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn direct_conversation_page_is_an_honest_400() {
        let dir = scratch("agent-settings-direct-page");
        let ctx = ctx_for(&dir);
        let frame = rpc_method(
            &ctx,
            "GET",
            "/v1/direct/conversations/member-1/page",
            json!({}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(
            frame["error"]["message"], "direct messages are unavailable on this host",
            "{frame}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A missing database is a 500 `host_error`, never a 404: without
    /// `openbot.db` the read fails outright (`sqlite_json_rows` reports
    /// "database unavailable"), and no handler may translate that into
    /// "agent/routine/channel not found".
    #[tokio::test]
    async fn db_unavailable_is_host_error_not_404() {
        let dir = scratch("agent-settings-db-unavailable");
        // No fixture: there is no openbot.db at all in the scratch dir.
        let ctx = ctx_for(&dir);
        let assert_host_error = |frame: &Value| {
            assert_eq!(frame["error"]["code"], "host_error", "{frame}");
            assert_eq!(frame["error"]["status"], 500, "{frame}");
            assert_eq!(frame["error"]["message"], "database unavailable", "{frame}");
        };

        // Agent gate (`agent_exists`): new-chat and media read.
        assert_host_error(
            &rpc(
                &ctx,
                "/v1/admin/agents/new-chat",
                json!({"agentId": "agent-1"}),
            )
            .await,
        );
        assert_host_error(
            &rpc(
                &ctx,
                "/v1/agent-approvals/media/read",
                json!({"agentId": "agent-1", "requestId": "req-1"}),
            )
            .await,
        );

        // Routine lookup after the agent gate.
        assert_host_error(
            &rpc(
                &ctx,
                "/v1/routine-check-scripts/remove",
                json!({"agentId": "agent-1", "routineId": "routine-1"}),
            )
            .await,
        );

        // Channel lookup.
        assert_host_error(
            &rpc_method(&ctx, "GET", "/v1/channels/image?channelId=c-1", json!({})).await,
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The routine lookup itself must surface a DB failure: with the
    /// agent present but no `projection_agent_routines` table, the
    /// remove route answers 500 `host_error`, not 404 "routine not
    /// found" (the agent gate passes, so only the routine query can
    /// fail here).
    #[tokio::test]
    async fn routine_check_script_remove_db_error_after_agent_check() {
        let dir = scratch("agent-settings-routine-db-error");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "/v1/routine-check-scripts/remove",
            json!({"agentId": "agent-1", "routineId": "routine-1"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "host_error", "{frame}");
        assert_eq!(frame["error"]["status"], 500, "{frame}");
        assert_eq!(frame["error"]["message"], "database unavailable", "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn effective_context_fresh_install_defaults() {
        let ctx = effective_agent_settings_context_from(&json!({}), "a1");
        assert_eq!(ctx["access"], "full");
        assert_eq!(ctx["workspaceOnly"], false);
        assert_eq!(ctx["computerUse"], true);
        assert_eq!(ctx["memoryEnabled"], true);
        assert_eq!(ctx["allowAutomation"], false);
        assert_eq!(ctx["allowNewChat"], false);
        assert_eq!(ctx["quickAcknowledgement"], false);
        assert_eq!(ctx["busyMessageMode"], "queue");
        assert_eq!(ctx["commitCoAuthor"], true);
        assert_eq!(ctx["limits"]["automationRunsPerHour"], 30);
        assert_eq!(ctx["limits"]["planStartAfterMs"], 10_000);
        assert_eq!(ctx["limits"]["taskLimit"]["supported"], false);
        assert_eq!(ctx["planCard"]["autoStartAfterMs"], Value::Null);
    }

    #[test]
    fn effective_context_own_wins_and_plan_card_starts() {
        let doc = json!({
            "defaults": {"quickAcknowledgement": false, "planStartAfterMs": 15_000,
                         "automationRunsPerHour": 5, "allowAutomation": true},
            "busyMessageMode": "steer",
            "agents": {"a1": {
                "own": {"quickAcknowledgement": true, "allowNewChat": true},
                "host": {"allowAutomation": false, "computerUse": false},
                "admin": {"access": "workspace"}
            }}
        });
        let ctx = effective_agent_settings_context_from(&doc, "a1");
        assert_eq!(ctx["workspaceOnly"], true);
        assert_eq!(ctx["computerUse"], false);
        // Legacy host-block value still counts when own is unset.
        assert_eq!(ctx["allowAutomation"], false);
        assert_eq!(ctx["allowNewChat"], true);
        assert_eq!(ctx["busyMessageMode"], "steer");
        assert_eq!(ctx["limits"]["automationRunsPerHour"], 5);
        assert_eq!(ctx["planCard"]["quickAcknowledgement"], true);
        assert_eq!(ctx["planCard"]["autoStartAfterMs"], 15_000);
        // planStartAfterMs null = card waits for the user.
        let mut doc2 = doc.clone();
        doc2["defaults"]["planStartAfterMs"] = Value::Null;
        let ctx2 = effective_agent_settings_context_from(&doc2, "a1");
        assert_eq!(ctx2["planCard"]["autoStartAfterMs"], Value::Null);
    }

    #[test]
    fn defaults_block_rejects_out_of_range_numerics() {
        let doc = json!({"defaults": {"planStartAfterMs": 123,
                                      "automationRunsPerHour": 0}});
        let defaults = defaults_block(&doc);
        assert_eq!(defaults["planStartAfterMs"], 10_000);
        assert_eq!(defaults["automationRunsPerHour"], 30);
        let doc = json!({"defaults": {"planStartAfterMs": 20_000,
                                      "automationRunsPerHour": 10_001}});
        let defaults = defaults_block(&doc);
        assert_eq!(defaults["planStartAfterMs"], 20_000);
        assert_eq!(defaults["automationRunsPerHour"], 30);
    }

    #[test]
    fn task_limit_effective_values() {
        assert_eq!(effective_task_limit(Some(2), Some(8), true)["limit"], 2);
        assert_eq!(effective_task_limit(None, Some(8), true)["limit"], 8);
        assert_eq!(effective_task_limit(None, None, true)["limit"], 4);
        assert_eq!(effective_task_limit(Some(99), None, true)["limit"], 4);
        assert_eq!(effective_task_limit(Some(2), Some(8), false)["limit"], 1);
        assert_eq!(
            effective_task_limit(Some(2), None, true)["storeSupported"],
            false
        );
    }
}
