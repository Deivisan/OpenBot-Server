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
//! `default|a[0-9a-f]{16}`, effort at most 32 chars, order at most 8 items.
//! Anything outside -> 400 `invalid_request`, mirroring the TS decoder.
//!
//! This file is declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod backup_models` in rpc.rs) so it can reuse the dispatch helpers
//! (`agent_exists`, `invalid_request`, ...) without widening their visibility.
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
/// Codec `string(32)` cap on `reasoningEffort`.
const MAX_REASONING_EFFORT_CHARS: usize = 32;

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

/// Atomic save: write a 0600 temp file in the same directory, fsync, rename
/// (the same dance as the UI-state save). Creates `settings/` on demand.
fn save_backup_models(ctx: &Ctx, map: &serde_json::Map<String, Value>) -> Result<(), RpcError> {
    let path = backup_models_path(ctx);
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("backup models unavailable"))?;
    std::fs::create_dir_all(dir).map_err(|_| RpcError::host_error("backup models unavailable"))?;
    let tmp = path.with_extension("json.tmp");
    let text = serde_json::to_string(&Value::Object(map.clone()))
        .map_err(|_| RpcError::host_error("backup models unavailable"))?;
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
        eprintln!("rpc: backup models save failed");
        return Err(RpcError::host_error("backup models unavailable"));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
    }
    std::fs::rename(&tmp, &path).map_err(|_| {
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
            .filter(|effort| effort.chars().count() <= MAX_REASONING_EFFORT_CHARS)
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
    let stored = load_backup_models(ctx)
        .get(&agent_id)
        .cloned()
        .filter(|value| !value.is_null());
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

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::files::Store as FilesStore;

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
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
                 '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "agent fixture");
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
}
