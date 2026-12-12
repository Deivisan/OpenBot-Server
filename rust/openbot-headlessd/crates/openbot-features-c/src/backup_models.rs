//! Per-agent backup model order — `agent-backup-models-v1`.
//!
//! Wire shapes follow the codec in
//! `packages/contracts/src/team-protocol/agent-backup-models-v1.ts`:
//!
//! * `POST /v1/admin/agents/backup-models` body `{agentId}` -> the settings
//!   shape `{backupModels, usageLimitReturn}`; `backupModels` is `null` when
//!   nothing was ever configured (the contract marks it `nullable` — never
//!   invent a default order).
//! * `POST /v1/admin/agents/backup-models/update` body
//!   `{agentId, backupModels}` -> the saved settings shape. `backupModels:
//!   null` clears the configuration.
//!
//! `choice` is `{provider, model, providerAccountId?, reasoningEffort?}` with
//! the codec limits: provider against `OPEN_PROVIDER_ID`
//! (`PROVIDER_ID_PATTERN`), model against the codec regex, account id
//! `default|a[0-9a-f]{16}`, effort at most 32 UTF-16 units, order at most 8 items.
//! Anything outside -> 400 `invalid_request`, mirroring the TS decoder.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers
//! (`agent_exists`, `invalid_request`, ...).
//!
//! `usageLimitReturn` has no route or field of its own in this codec (the
//! update codec only carries `backupModels`, and the response field decodes
//! as `nullable`): this host has no usage-limit fallback state, so it
//! always answers `null`. The `agent-backup-model-effort-v1` capability is
//! the same field-level signal (effort inside `choice`) and is advertised
//! together with `agent-backup-models-v1`.
//!
//! Persistence: `<userData>/settings/backup-models.json`, keyed by agent id,
//! written atomically (0600 `.tmp` + rename, like the UI-state save).
//! `settings/` does not exist yet on a fresh install — it is created on
//! demand. A missing, unreadable or corrupt file reads as "not configured"
//! (`null`), never a 500, so a damaged mirror cannot wedge the routes.

use openbot_core::*;
use serde_json::{json, Value};
use std::path::{Path, PathBuf};

const BACKUP_MODELS_FILE: &str = "backup-models.json";
/// Codec `list(choice, 8)` cap.
const MAX_BACKUP_MODELS: usize = 8;
/// Codec `string(32)` cap on `reasoningEffort`, in UTF-16 units
/// (JS `.length`), like every codec string limit.
const MAX_REASONING_EFFORT_UTF16: usize = 32;

/// `OPEN_PROVIDER_ID` = `PROVIDER_ID_PATTERN = /^[a-z][a-z0-9-]{0,63}$/u`.
fn provider_ok(value: &str) -> bool {
    let mut chars = value.chars();
    match chars.next() {
        Some(c) if c.is_ascii_lowercase() => {}
        _ => return false,
    }
    value.len() <= 64 && chars.all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-')
}

/// Codec `MODEL = /^[A-Za-z0-9][A-Za-z0-9._:/[\],=-]{0,159}$/u`.
fn model_ok(value: &str) -> bool {
    let mut chars = value.chars();
    match chars.next() {
        Some(c) if c.is_ascii_alphanumeric() => {}
        _ => return false,
    }
    value.len() <= 160
        && chars.all(|c| {
            c.is_ascii_alphanumeric()
                || matches!(c, '.' | '_' | ':' | '/' | '[' | ']' | ',' | '=' | '-')
        })
}

/// Codec `ACCOUNT_ID = /^(?:default|a[0-9a-f]{16})$/u`.
fn account_ok(value: &str) -> bool {
    if value == "default" {
        return true;
    }
    value.len() == 17
        && value.starts_with('a')
        && value[1..]
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

// ---- persistence ------------------------------------------------------------

fn backup_models_path(ctx: &Ctx) -> PathBuf {
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join("settings").join(BACKUP_MODELS_FILE)
}

/// Loads the whole file as a JSON object; missing/unreadable/corrupt -> an
/// empty map (every agent reads as "not configured").
fn load_backup_models(ctx: &Ctx) -> serde_json::Map<String, Value> {
    let path = backup_models_path(ctx);
    let text = match std::fs::read_to_string(&path) {
        Ok(text) => text,
        Err(_) => return serde_json::Map::new(),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(Value::Object(map)) => map,
        _ => {
            eprintln!("rpc: backup models file unreadable; treating as empty");
            serde_json::Map::new()
        }
    }
}

/// Serializes the load -> modify -> save of `backup-models.json`:
/// the file is keyed by agent, so two concurrent updates for
/// different agents would otherwise each save a map missing the
/// other's change. One lock for the one file (the same shape as
/// `settings::mutate`, which this store predates and cannot use
/// without changing its on-disk layout).
static BACKUP_MODELS_LOCK: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());

/// Atomic save via the shared `settings::atomic_write`
/// (unpredictable `O_EXCL|O_NOFOLLOW` temp, 0600, fsync, rename) into
/// the 0700 settings directory, created on demand.
fn save_backup_models(ctx: &Ctx, map: &serde_json::Map<String, Value>) -> Result<(), RpcError> {
    let path = backup_models_path(ctx);
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("backup models unavailable"))?;
    let text = serde_json::to_string(&Value::Object(map.clone()))
        .map_err(|_| RpcError::host_error("backup models unavailable"))?;
    settings::ensure_private_dir(dir)
        .and_then(|()| settings::atomic_write(&path, text.as_bytes(), 0o600))
        .map_err(|_| {
            eprintln!("rpc: backup models save failed");
            RpcError::host_error("backup models unavailable")
        })
}

// ---- codec validation ---------------------------------------------------------

fn required_text<'a>(object: &'a Value, key: &str) -> Result<&'a str, RpcError> {
    object
        .get(key)
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("Invalid backup model."))
}

/// Decodes one `choice` entry exactly like the TS `fields` codec: the two
/// required pattern fields, then the optional ones when present (a present
/// but malformed optional is a 400, never silently dropped).
fn decode_choice(value: &Value) -> Result<Value, RpcError> {
    if !value.is_object() {
        return Err(invalid_request("Invalid backup model."));
    }
    let provider = required_text(value, "provider")?;
    if !provider_ok(provider) {
        return Err(invalid_request("Invalid backup model."));
    }
    let model = required_text(value, "model")?;
    if !model_ok(model) {
        return Err(invalid_request("Invalid backup model."));
    }
    let mut choice = json!({"provider": provider, "model": model});
    if let Some(account) = value.get("providerAccountId") {
        let account = account
            .as_str()
            .filter(|account| account_ok(account))
            .ok_or_else(|| invalid_request("Invalid backup model."))?;
        choice["providerAccountId"] = Value::String(account.to_string());
    }
    if let Some(effort) = value.get("reasoningEffort") {
        let effort = effort
            .as_str()
            .filter(|effort| utf16_len_ok(effort, MAX_REASONING_EFFORT_UTF16))
            .ok_or_else(|| invalid_request("Invalid backup model."))?;
        choice["reasoningEffort"] = Value::String(effort.to_string());
    }
    Ok(choice)
}

/// Decodes the request `backupModels` field: `null` (clear) or
/// `{automatic: bool, order: [choice, ...]}` with at most 8 choices — the
/// codec `nullable(fields({automatic: boolean, order: list(choice, 8)}))`.
fn decode_backup_models(value: &Value) -> Result<Option<Value>, RpcError> {
    if value.is_null() {
        return Ok(None);
    }
    if !value.is_object() {
        return Err(invalid_request("Invalid backup models."));
    }
    let automatic = value
        .get("automatic")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("Invalid backup models."))?;
    let order = value
        .get("order")
        .and_then(Value::as_array)
        .ok_or_else(|| invalid_request("Invalid backup models."))?;
    if order.len() > MAX_BACKUP_MODELS {
        return Err(invalid_request("Invalid backup models."));
    }
    let mut choices = Vec::with_capacity(order.len());
    for item in order {
        choices.push(decode_choice(item)?);
    }
    Ok(Some(json!({"automatic": automatic, "order": choices})))
}

/// The settings response shape: `{backupModels, usageLimitReturn}`. The
/// usage-limit return is always `null` here (no route writes it; see the
/// module docs).
fn settings_shape(backup_models: Option<Value>) -> Value {
    json!({
        "backupModels": backup_models.unwrap_or(Value::Null),
        "usageLimitReturn": Value::Null,
    })
}

fn body_agent_id(body: &Value) -> Result<String, RpcError> {
    body.get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("agentId is required"))
}

async fn agent_or_404(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    if agent_exists(ctx, agent_id).await? {
        Ok(())
    } else {
        Err(RpcError::new("not_found", "agent not found", 404))
    }
}

// ---- routes -------------------------------------------------------------------

/// `POST /v1/admin/agents/backup-models` — read the configured order.
pub async fn backup_models_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_agent_id(body)?;
    agent_or_404(ctx, &agent_id).await?;
    // Read back through the same decoder the update route writes with: a
    // stored value outside the codec (hand-edited, corrupt, from a newer
    // host) reads as "not configured" instead of leaking an invalid shape
    // the client decoder would reject.
    let stored = load_backup_models(ctx)
        .get(&agent_id)
        .and_then(|value| decode_backup_models(value).ok().flatten());
    Ok(settings_shape(stored))
}

/// `POST /v1/admin/agents/backup-models/update` — save (or, with
/// `backupModels: null`, clear) the configured order; answers what was saved.
pub async fn backup_models_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_agent_id(body)?;
    // The codec requires the field (`fields({agentId, backupModels})`):
    // a missing key decodes `undefined`, which `nullable` rejects.
    let incoming = body
        .get("backupModels")
        .ok_or_else(|| invalid_request("Invalid backup models."))?;
    let decoded = decode_backup_models(incoming)?;
    agent_or_404(ctx, &agent_id).await?;
    let _guard = BACKUP_MODELS_LOCK.lock().await;
    let mut map = load_backup_models(ctx);
    match &decoded {
        Some(value) => {
            map.insert(agent_id.clone(), value.clone());
        }
        None => {
            map.remove(&agent_id);
        }
    }
    save_backup_models(ctx, &map)?;
    Ok(settings_shape(decoded))
}

// ---------------------------------------------------------------------------
// Turn context (lane B4): deterministic backup fallback selection
// ---------------------------------------------------------------------------

/// Bun `sameAgentModelChoice`: provider + model + account, with a missing
/// account normalized to `"default"` on both sides.
pub fn same_model_choice(left: &Value, right: &Value) -> bool {
    let account = |choice: &Value| {
        choice
            .get("providerAccountId")
            .and_then(Value::as_str)
            .unwrap_or("default")
            .to_string()
    };
    left.get("provider").and_then(Value::as_str) == right.get("provider").and_then(Value::as_str)
        && left.get("model").and_then(Value::as_str) == right.get("model").and_then(Value::as_str)
        && account(left) == account(right)
}

/// Pure deterministic fallback selection, mirroring Bun `#usageLimitBackup`
/// / `#readyBackup` (agent-service.ts) minus the state this host does not
/// have: the configured order is walked in order, the current choice is
/// skipped, duplicates collapse to their first occurrence, and choices the
/// caller reports as `blocked` (usage-limited, failed, workspace-only
/// unavailable — readiness lives outside this store) are skipped. The gate
/// is Bun's: automatic failover needs `automatic: true`, unless work
/// already started (`started_work`), in which case a manual order may
/// still rescue the turn. An invalid stored config selects nothing and
/// says so; `next` is the first eligible choice or `null`.
pub fn backup_fallback_order(
    config: Option<&Value>,
    current: &Value,
    blocked: &[Value],
    started_work: bool,
) -> Value {
    let Some(config) = config else {
        return json!({
            "supported": true, "configured": false, "automatic": false,
            "eligible": [], "next": Value::Null, "reason": "not-configured",
        });
    };
    let decoded = match decode_backup_models(config) {
        Ok(Some(decoded)) => decoded,
        _ => {
            return json!({
                "supported": false, "configured": false, "automatic": false,
                "eligible": [], "next": Value::Null,
                "reason": "invalid-stored-config",
            })
        }
    };
    let automatic = decoded["automatic"].as_bool().unwrap_or(false);
    if !automatic && !started_work {
        return json!({
            "supported": true, "configured": true, "automatic": false,
            "eligible": [], "next": Value::Null, "reason": "manual-only",
        });
    }
    let mut eligible: Vec<Value> = Vec::new();
    if let Some(order) = decoded["order"].as_array() {
        for choice in order {
            if same_model_choice(choice, current)
                || blocked.iter().any(|held| same_model_choice(choice, held))
                || eligible.iter().any(|kept| same_model_choice(choice, kept))
            {
                continue;
            }
            eligible.push(choice.clone());
        }
    }
    let next = eligible.first().cloned().unwrap_or(Value::Null);
    let reason = if next.is_null() {
        "no-eligible-backup"
    } else {
        "ready"
    };
    json!({
        "supported": true,
        "configured": true,
        "automatic": automatic,
        "eligible": eligible,
        "next": next,
        "reason": reason,
    })
}

/// Effective backup context from the real store. `usageLimitReturn` is
/// explicitly unsupported: this host keeps no usage-limit return state, so
/// the dispatcher must not announce return-to-primary from this helper
/// (the wire field stays `null`, as the settings route answers).
pub fn effective_backup_context(
    ctx: &Ctx,
    agent_id: &str,
    current: &Value,
    blocked: &[Value],
    started_work: bool,
) -> Value {
    let map = load_backup_models(ctx);
    let stored = map.get(agent_id).filter(|value| !value.is_null());
    let mut value = backup_fallback_order(stored, current, blocked, started_work);
    if let Some(map) = value.as_object_mut() {
        map.insert(
            "usageLimitReturn".to_string(),
            json!({
                "supported": false,
                "value": Value::Null,
                "reason": "no usage-limit return state on this host",
            }),
        );
        map.insert(
            "unsupported".to_string(),
            json!(["usageLimitReturn", "usageLimitReadiness"]),
        );
    }
    value
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::files::Store as FilesStore;
    use std::sync::Arc;

    fn test_ctx(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(openbot_core::acp::Acp::new(
                "/nonexistent-acp-agent".to_string(),
            )),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(FilesStore::new(dir)),
        }
    }

    fn seed_agent(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
             '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);",
        )
        .expect("agent fixture");
    }

    fn scratch_dir(prefix: &str) -> PathBuf {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|dur| dur.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!("{prefix}-{nanos}"));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn two_choices() -> Value {
        json!({
            "automatic": false,
            "order": [
                {"provider": "opencode", "model": "opencode/gpt-5-codex", "providerAccountId": "default", "reasoningEffort": "high"},
                {"provider": "anthropic", "model": "claude-sonnet-4-5"},
            ],
        })
    }

    #[test]
    fn codec_patterns_match_the_ts_regexes() {
        assert!(provider_ok("opencode"));
        assert!(provider_ok(&"a".repeat(64)));
        assert!(!provider_ok(&"a".repeat(65)));
        assert!(!provider_ok("OpenCode"));
        assert!(!provider_ok("1opencode"));
        assert!(!provider_ok(""));
        assert!(!provider_ok("open_code"));

        assert!(model_ok("gpt-5-codex"));
        assert!(model_ok("dir/model:v1.[x,y]=z_w"));
        assert!(model_ok(&"m".repeat(160)));
        assert!(!model_ok(&"m".repeat(161)));
        assert!(!model_ok("/leading-slash"));
        assert!(!model_ok("has space"));
        assert!(!model_ok(""));

        assert!(account_ok("default"));
        assert!(account_ok("a0123456789abcdef"));
        assert!(!account_ok("a0123456789abcde"));
        assert!(!account_ok("A0123456789abcdef"));
        assert!(!account_ok("a0123456789abcdeg"));
        assert!(!account_ok("other"));
    }

    #[tokio::test]
    async fn backup_models_round_trip_through_disk() {
        let dir = scratch_dir("backup-roundtrip");
        seed_agent(&dir);
        let ctx = test_ctx(&dir);

        // Nothing configured yet: `null`, not an invented default.
        let fresh = backup_models_settings(&ctx, &json!({"agentId": "agent-1"}))
            .await
            .ok()
            .expect("settings");
        assert_eq!(
            fresh,
            json!({"backupModels": null, "usageLimitReturn": null})
        );

        // Update with a full order (incl. the optional account + effort).
        let want = two_choices();
        let saved =
            backup_models_update(&ctx, &json!({"agentId": "agent-1", "backupModels": want}))
                .await
                .ok()
                .expect("update");
        assert_eq!(saved["backupModels"], want);
        assert_eq!(saved["usageLimitReturn"], Value::Null);

        // The settings route reads back exactly what was saved.
        let read = backup_models_settings(&ctx, &json!({"agentId": "agent-1"}))
            .await
            .ok()
            .expect("settings after update");
        assert_eq!(read["backupModels"], want);

        // Cleared again with an explicit null.
        let cleared =
            backup_models_update(&ctx, &json!({"agentId": "agent-1", "backupModels": null}))
                .await
                .ok()
                .expect("clear");
        assert_eq!(cleared["backupModels"], Value::Null);
        let read_again = backup_models_settings(&ctx, &json!({"agentId": "agent-1"}))
            .await
            .ok()
            .expect("settings after clear");
        assert_eq!(read_again["backupModels"], Value::Null);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn backup_models_rejects_nine_choices() {
        let dir = scratch_dir("backup-nine");
        seed_agent(&dir);
        let ctx = test_ctx(&dir);
        let nine: Vec<Value> = (0..9)
            .map(|i| json!({"provider": "opencode", "model": format!("m{i}")}))
            .collect();
        let err = backup_models_update(
            &ctx,
            &json!({"agentId": "agent-1", "backupModels": {"automatic": true, "order": nine}}),
        )
        .await
        .err()
        .expect("9 choices must fail");
        assert_eq!(err.code, "invalid_request");
        assert_eq!(err.status, 400);
        // Nothing was persisted.
        let read = backup_models_settings(&ctx, &json!({"agentId": "agent-1"}))
            .await
            .ok()
            .expect("settings");
        assert_eq!(read["backupModels"], Value::Null);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn backup_models_rejects_model_outside_the_regex() {
        let dir = scratch_dir("backup-model");
        seed_agent(&dir);
        let ctx = test_ctx(&dir);
        for bad in ["has space", "/leading-slash", "", "m".repeat(161).as_str()] {
            let err = backup_models_update(
                &ctx,
                &json!({
                    "agentId": "agent-1",
                    "backupModels": {"automatic": true, "order": [{"provider": "opencode", "model": bad}]},
                }),
            )
            .await
            .err()
            .expect("bad model must fail");
            assert_eq!(err.code, "invalid_request", "model={bad:?}");
            assert_eq!(err.status, 400, "model={bad:?}");
        }
        // Provider/account/effort outside the codec fail the same way.
        for bad_choice in [
            json!({"provider": "OpenCode", "model": "m1"}),
            json!({"provider": "opencode", "model": "m1", "providerAccountId": "nope"}),
            json!({"provider": "opencode", "model": "m1", "reasoningEffort": "e".repeat(33)}),
            json!({"provider": "opencode"}),
        ] {
            let err = backup_models_update(
                &ctx,
                &json!({
                    "agentId": "agent-1",
                    "backupModels": {"automatic": true, "order": [bad_choice]},
                }),
            )
            .await
            .err()
            .expect("bad choice must fail");
            assert_eq!(err.status, 400, "choice={bad_choice}");
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn backup_models_unknown_agent_is_404() {
        let dir = scratch_dir("backup-404");
        seed_agent(&dir);
        let ctx = test_ctx(&dir);

        let settings_err = backup_models_settings(&ctx, &json!({"agentId": "ghost"}))
            .await
            .err()
            .expect("unknown agent must 404");
        assert_eq!(settings_err.code, "not_found");
        assert_eq!(settings_err.status, 404);

        let update_err = backup_models_update(
            &ctx,
            &json!({"agentId": "ghost", "backupModels": two_choices()}),
        )
        .await
        .err()
        .expect("unknown agent must 404");
        assert_eq!(update_err.code, "not_found");
        assert_eq!(update_err.status, 404);

        // A known agent id with invalid payload still gets the 400, not 404.
        let bad_err = backup_models_update(
            &ctx,
            &json!({
                "agentId": "agent-1",
                "backupModels": {"automatic": true, "order": [{"provider": "opencode", "model": "has space"}]},
            }),
        )
        .await
        .err()
        .expect("bad model must 400");
        assert_eq!(bad_err.status, 400);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn corrupt_backup_models_file_reads_as_null() {
        let dir = scratch_dir("backup-corrupt");
        seed_agent(&dir);
        let ctx = test_ctx(&dir);

        // Save a real config first, then corrupt the file on disk.
        backup_models_update(
            &ctx,
            &json!({"agentId": "agent-1", "backupModels": two_choices()}),
        )
        .await
        .ok()
        .expect("update");
        let path = dir.join("settings").join(BACKUP_MODELS_FILE);
        assert!(path.is_file(), "update wrote the settings file");
        std::fs::write(&path, "{not json").expect("corrupt the file");

        let read = backup_models_settings(&ctx, &json!({"agentId": "agent-1"}))
            .await
            .ok()
            .expect("corrupt file must not error");
        assert_eq!(read["backupModels"], Value::Null);

        // A fresh update still works (the corrupt map is treated as empty).
        let want = two_choices();
        let saved =
            backup_models_update(&ctx, &json!({"agentId": "agent-1", "backupModels": want}))
                .await
                .ok()
                .expect("update after corruption");
        assert_eq!(saved["backupModels"], want);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn fallback_order_is_deterministic_and_gated() {
        let config = json!({"automatic": true, "order": [
            {"provider": "claude", "model": "opus"},
            {"provider": "codex", "model": "gpt-x"},
            {"provider": "codex", "model": "gpt-x"},
            {"provider": "pi", "model": "mini", "providerAccountId": "default"}
        ]});
        let current = json!({"provider": "claude", "model": "opus"});
        // Current skipped, duplicate collapsed, order preserved.
        let value = backup_fallback_order(Some(&config), &current, &[], false);
        assert_eq!(value["reason"], "ready");
        assert_eq!(value["next"]["provider"], "codex");
        assert_eq!(value["eligible"].as_array().unwrap().len(), 2);
        // Blocked choices are skipped (account default-normalized).
        let blocked = vec![
            json!({"provider": "codex", "model": "gpt-x"}),
            json!({"provider": "pi", "model": "mini"}),
        ];
        let value = backup_fallback_order(Some(&config), &current, &blocked, false);
        assert_eq!(value["reason"], "no-eligible-backup");
        assert!(value["next"].is_null());
        // Manual order only rescues already-started work.
        let manual = json!({"automatic": false, "order": [
            {"provider": "codex", "model": "gpt-x"}
        ]});
        let gated = backup_fallback_order(Some(&manual), &current, &[], false);
        assert_eq!(gated["reason"], "manual-only");
        let rescued = backup_fallback_order(Some(&manual), &current, &[], true);
        assert_eq!(rescued["next"]["model"], "gpt-x");
        // Nothing configured / invalid stored config select nothing.
        assert_eq!(
            backup_fallback_order(None, &current, &[], true)["reason"],
            "not-configured"
        );
        let invalid = json!({"automatic": true, "order": [{"provider": "BAD!"}]});
        let value = backup_fallback_order(Some(&invalid), &current, &[], true);
        assert_eq!(value["supported"], false);
        assert_eq!(value["reason"], "invalid-stored-config");
    }

    #[test]
    fn same_choice_normalizes_default_account() {
        assert!(same_model_choice(
            &json!({"provider": "pi", "model": "mini"}),
            &json!({"provider": "pi", "model": "mini", "providerAccountId": "default"})
        ));
        assert!(!same_model_choice(
            &json!({"provider": "pi", "model": "mini"}),
            &json!({"provider": "pi", "model": "mini", "providerAccountId": "a0123456789abcdef"})
        ));
    }
}
