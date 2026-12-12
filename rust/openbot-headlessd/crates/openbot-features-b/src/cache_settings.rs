//! Prompt-cache TTL and context-compaction settings the app edits:
//!
//! * `prompt-cache-ttl-v1` (`prompt-cache-ttl-v1.ts`): one host-wide TTL
//!   (`"5m"` | `"1h"`). The Bun host also advertises `prompt-cache-ttl-pi-v1` as an
//!   alias of the same setting: the app derives `appliesToPi` from that
//!   capability (`ServerSettingsModal.tsx`), and the pi agent reads the same
//!   TTL — so both capabilities are announced here and backed by these routes.
//! * `context-compaction-sizes-v1` (`context-compaction-sizes-v1.ts`): one
//!   override per provider, `tokens: number | null` in `100_000..=1_000_000`.
//!   `claude` is NOT stored here: its size lives in the legacy
//!   `claude-compact-window-v1` setting and this snapshot mirrors it, exactly
//!   like the Bun `contextCompactionSizesControl` (`claude` delegates to
//!   `claude.set`, and `claude` is excluded from its saved sizes). An update
//!   for `claude` therefore writes the claude window, not this map.
//! * `claude-compact-window-v1` (`claude-compact-window-v1.ts`): one
//!   `tokens: number | null` in the same range; `null` means "default".
//! * `cache-expiry-compaction-v1` (`cache-expiry-compaction-v1.ts`):
//!   `{enabled: boolean}` — compact when the prompt cache expires.
//!
//! Defaults are the ones the contracts themselves declare
//! (`ipc-prompt-cache.ts` `DEFAULT_PROMPT_CACHE_TTL`, `ipc-claude-compact-window.ts`
//! `DEFAULT_CLAUDE_COMPACT_WINDOW` and `DEFAULT_CONTEXT_COMPACTION_SIZE`,
//! `ipc-cache-expiry-compaction.ts` `DEFAULT_CACHE_EXPIRY_COMPACTION`); nothing
//! is invented where the codec declares no default.
//!
//! All four blocks share one file, `<userData>/settings/cache-settings.json`
//! (the four settings, as separate keys), written atomically (`.tmp` + fsync +
//! rename, mode 0600) like the UI-state mirror in `rpc.rs`. A missing or
//! corrupt file yields the defaults field by field and never an error; a
//! corrupt field is dropped, never repaired into a guessed value.
//!
//! This module only stores and validates: the Rust host spawns its agent over
//! ACP and does not itself apply these preferences to a provider session yet.

use std::path::{Path, PathBuf};

use serde_json::{json, Map, Value};

use openbot_core::*;

/// Compaction size bounds (`CLAUDE_COMPACT_WINDOW_MIN_TOKENS`/`MAX_TOKENS` in
/// `ipc-claude-compact-window.ts`, also the `tokens` decoder of
/// `context-compaction-sizes-v1.ts`).
const MIN_TOKENS: i64 = 100_000;
const MAX_TOKENS: i64 = 1_000_000;
/// Default for `claude` (`DEFAULT_CLAUDE_COMPACT_WINDOW`) and for every other
/// provider without a saved override (`DEFAULT_CONTEXT_COMPACTION_SIZE`).
const DEFAULT_TOKENS: i64 = 200_000;
/// `list(size, 64)` cap of the sizes snapshot codec.
const MAX_SIZES: usize = 64;

/// Providers the sizes codec knows (`CONTEXT_COMPACTION_SIZE_PROVIDERS`).
/// `claude` is listed because the snapshot carries it (mirrored from the
/// claude-compact-window setting); it is never persisted in the sizes map.
const SIZE_PROVIDERS: [&str; 8] = [
    "claude",
    "codex",
    "opencode",
    "antigravity",
    "pi",
    "inception",
    "deepseek",
    "openrouter",
];

/// The four settings as persisted. `sizes` holds only the non-claude overrides
/// that were explicitly saved (an absent provider reads as the default).
#[derive(Clone, Debug)]
struct CacheSettings {
    ttl: String,
    claude_tokens: Option<i64>,
    cache_expiry_enabled: bool,
    sizes: Vec<(String, Option<i64>)>,
}

impl Default for CacheSettings {
    fn default() -> Self {
        Self {
            ttl: "5m".to_string(),
            claude_tokens: Some(DEFAULT_TOKENS),
            cache_expiry_enabled: true,
            sizes: Vec::new(),
        }
    }
}

fn settings_path(ctx: &Ctx) -> PathBuf {
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join("settings").join("cache-settings.json")
}

/// Wire tokens decoder: a safe integer in `100_000..=1_000_000`, or `null`.
/// Anything else (float, out of range, wrong type) is invalid.
fn decode_tokens(value: &Value) -> Option<Option<i64>> {
    match value {
        Value::Null => Some(None),
        Value::Number(number) => {
            let tokens = number.as_i64()?;
            (MIN_TOKENS..=MAX_TOKENS)
                .contains(&tokens)
                .then_some(Some(tokens))
        }
        _ => None,
    }
}

/// One saved size from a stored/snapshot value: known provider + valid tokens.
/// Unknown providers are dropped (the Bun snapshot decoder does the same).
fn saved_size(value: &Value) -> Option<(String, Option<i64>)> {
    let provider = value.get("provider")?.as_str()?.to_string();
    if !SIZE_PROVIDERS.contains(&provider.as_str()) {
        return None;
    }
    Some((provider, decode_tokens(value.get("tokens")?)?))
}

/// Reads the shared settings file. Missing/corrupt file → defaults; a corrupt
/// field → that field's default (never a 500, never a guessed token count).
fn load_settings(ctx: &Ctx) -> CacheSettings {
    let path = settings_path(ctx);
    let text = match std::fs::read_to_string(&path) {
        Ok(text) => text,
        Err(_) => return CacheSettings::default(),
    };
    let parsed: Value = match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => value,
        _ => {
            eprintln!("cache-settings: settings file unreadable; using defaults");
            return CacheSettings::default();
        }
    };
    let mut settings = CacheSettings::default();
    if let Some(ttl) = parsed.get("promptCacheTtl").and_then(Value::as_str) {
        if matches!(ttl, "5m" | "1h") {
            settings.ttl = ttl.to_string();
        }
    }
    if let Some(tokens) = parsed.get("claudeCompactWindow").and_then(decode_tokens) {
        settings.claude_tokens = tokens;
    }
    if let Some(enabled) = parsed.get("cacheExpiryCompaction").and_then(Value::as_bool) {
        settings.cache_expiry_enabled = enabled;
    }
    if let Some(list) = parsed
        .get("contextCompactionSizes")
        .and_then(Value::as_array)
    {
        let mut sizes: Vec<(String, Option<i64>)> = Vec::new();
        // Cap valid entries, not raw ones: corrupt rows must not crowd a
        // valid saved size out of the snapshot.
        for item in list.iter() {
            if sizes.len() >= MAX_SIZES {
                break;
            }
            if let Some((provider, tokens)) = saved_size(item) {
                // `claude` is never persisted here (see module docs).
                if provider != "claude" && !sizes.iter().any(|(saved, _)| saved == &provider) {
                    sizes.push((provider, tokens));
                }
            }
        }
        settings.sizes = sizes;
    }
    settings
}

fn settings_value(settings: &CacheSettings) -> Value {
    let mut sizes = Map::new();
    sizes.insert(
        "promptCacheTtl".to_string(),
        Value::String(settings.ttl.clone()),
    );
    sizes.insert(
        "claudeCompactWindow".to_string(),
        value_or_null(settings.claude_tokens),
    );
    sizes.insert(
        "cacheExpiryCompaction".to_string(),
        Value::Bool(settings.cache_expiry_enabled),
    );
    let entries: Vec<Value> = settings
        .sizes
        .iter()
        .map(|(provider, tokens)| json!({"provider": provider, "tokens": value_or_null(*tokens)}))
        .collect();
    sizes.insert("contextCompactionSizes".to_string(), Value::Array(entries));
    Value::Object(sizes)
}

fn value_or_null(tokens: Option<i64>) -> Value {
    tokens.map(Value::from).unwrap_or(Value::Null)
}

/// Atomic save via the shared `settings::atomic_write`
/// (unpredictable `O_EXCL|O_NOFOLLOW` temp, 0600, fsync, rename) into
/// the 0700 settings directory.
fn save_settings(ctx: &Ctx, value: &CacheSettings) -> Result<(), RpcError> {
    let path = settings_path(ctx);
    let text = serde_json::to_string(&settings_value(value))
        .map_err(|_| RpcError::host_error("cache settings unavailable"))?;
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("cache settings unavailable"))?;
    settings::ensure_private_dir(dir)
        .and_then(|()| settings::atomic_write(&path, text.as_bytes(), 0o600))
        .map_err(|_| {
            eprintln!("cache-settings: save failed");
            RpcError::host_error("cache settings unavailable")
        })
}

/// `{ttl}` snapshot (`prompt-cache-ttl-v1`).
pub fn prompt_cache_ttl(ctx: &Ctx) -> Value {
    json!({"ttl": load_settings(ctx).ttl})
}

/// Validates and stores a `{ttl}` update; returns the stored snapshot.
pub fn update_prompt_cache_ttl(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let ttl = body
        .get("ttl")
        .and_then(Value::as_str)
        .filter(|value| matches!(*value, "5m" | "1h"))
        .ok_or_else(|| invalid_request("ttl must be \"5m\" or \"1h\""))?;
    let mut settings = load_settings(ctx);
    settings.ttl = ttl.to_string();
    save_settings(ctx, &settings)?;
    Ok(json!({"ttl": settings.ttl}))
}

/// `{sizes: [{provider, tokens}]}` snapshot (`context-compaction-sizes-v1`):
/// one entry per known provider — `claude` mirrors the claude-compact-window
/// setting, every other provider reads its saved override or the default.
pub fn context_compaction_sizes(ctx: &Ctx) -> Value {
    let settings = load_settings(ctx);
    Value::Object(Map::from_iter([(
        "sizes".to_string(),
        Value::Array(
            SIZE_PROVIDERS
                .iter()
                .map(|provider| {
                    let tokens = if *provider == "claude" {
                        settings.claude_tokens
                    } else {
                        settings
                            .sizes
                            .iter()
                            .find(|(saved, _)| saved == provider)
                            .map(|(_, tokens)| *tokens)
                            .unwrap_or(Some(DEFAULT_TOKENS))
                    };
                    json!({"provider": provider, "tokens": value_or_null(tokens)})
                })
                .collect(),
        ),
    )]))
}

/// Validates and stores one `{provider, tokens}` update; returns the full
/// snapshot. A `claude` update writes the claude-compact-window setting (Bun
/// parity); any other provider writes the sizes map.
pub fn update_context_compaction_size(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|value| SIZE_PROVIDERS.contains(value))
        .ok_or_else(|| invalid_request("provider is invalid"))?;
    let tokens = body
        .get("tokens")
        .and_then(decode_tokens)
        .ok_or_else(|| invalid_request("tokens must be null or 100000-1000000"))?;
    let mut settings = load_settings(ctx);
    if provider == "claude" {
        settings.claude_tokens = tokens;
    } else if let Some(entry) = settings
        .sizes
        .iter_mut()
        .find(|(saved, _)| saved == provider)
    {
        entry.1 = tokens;
    } else {
        settings.sizes.push((provider.to_string(), tokens));
    }
    save_settings(ctx, &settings)?;
    Ok(context_compaction_sizes(ctx))
}

/// `{tokens}` snapshot (`claude-compact-window-v1`).
pub fn claude_compact_window(ctx: &Ctx) -> Value {
    json!({"tokens": value_or_null(load_settings(ctx).claude_tokens)})
}

/// Validates and stores a `{tokens}` update; returns the stored snapshot.
pub fn update_claude_compact_window(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let tokens = body
        .get("tokens")
        .and_then(decode_tokens)
        .ok_or_else(|| invalid_request("tokens must be null or 100000-1000000"))?;
    let mut settings = load_settings(ctx);
    settings.claude_tokens = tokens;
    save_settings(ctx, &settings)?;
    Ok(json!({"tokens": value_or_null(settings.claude_tokens)}))
}

/// `{enabled}` snapshot (`cache-expiry-compaction-v1`).
pub fn cache_expiry_compaction(ctx: &Ctx) -> Value {
    json!({"enabled": load_settings(ctx).cache_expiry_enabled})
}

/// Validates and stores an `{enabled}` update; returns the stored snapshot.
pub fn update_cache_expiry_compaction(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let enabled = body
        .get("enabled")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("enabled must be a boolean"))?;
    let mut settings = load_settings(ctx);
    settings.cache_expiry_enabled = enabled;
    save_settings(ctx, &settings)?;
    Ok(json!({"enabled": settings.cache_expiry_enabled}))
}

// ---------------------------------------------------------------------------
// Turn context (lane B4): effective TTL / compaction for one provider
// ---------------------------------------------------------------------------

/// Prompt-cache TTL in milliseconds (`"5m"` / `"1h"`, ipc-prompt-cache.ts);
/// anything else is `None`, never a guessed duration.
pub fn prompt_cache_ttl_ms(ttl: &str) -> Option<u64> {
    match ttl {
        "5m" => Some(5 * 60_000),
        "1h" => Some(60 * 60_000),
        _ => None,
    }
}

/// Pure cache-expiry compaction decision, mirroring Bun
/// `CacheExpiryCompaction` (cache-expiry-compaction.ts): it only arms when
/// enabled and the observed TTL is at least one hour, fires at 90% of the
/// TTL, is skipped when more than 60s late, and only compacts a thread
/// using at least 100_000 tokens. `idle_ms` is time since the thread went
/// idle; the caller owns the timer, this owns the arithmetic.
pub fn cache_expiry_decision(
    enabled: bool,
    ttl_ms: Option<u64>,
    idle_ms: u64,
    used_tokens: u64,
) -> Value {
    const MIN_TTL_MS: u64 = 60 * 60_000;
    const MIN_TOKENS: u64 = 100_000;
    const LATE_LIMIT_MS: u64 = 60_000;
    let armed = enabled && ttl_ms.is_some_and(|ttl| ttl >= MIN_TTL_MS);
    let fire_after_ms = ttl_ms.map(|ttl| (ttl * 9 + 5) / 10);
    let due = armed && fire_after_ms.is_some_and(|fire| idle_ms >= fire);
    let late = due && fire_after_ms.is_some_and(|fire| idle_ms - fire > LATE_LIMIT_MS);
    let should_compact = due && !late && used_tokens >= MIN_TOKENS;
    let reason = if !enabled {
        "disabled"
    } else if ttl_ms.is_none() {
        "no-ttl-observed"
    } else if !armed {
        "ttl-under-one-hour"
    } else if !due {
        "not-due"
    } else if late {
        "too-late"
    } else if used_tokens < MIN_TOKENS {
        "under-token-floor"
    } else {
        "compact"
    };
    json!({
        "supported": true,
        "enabled": enabled,
        "ttlMs": ttl_ms,
        "armed": armed,
        "fireAfterMs": if armed { json!(fire_after_ms) } else { Value::Null },
        "due": due,
        "shouldCompact": should_compact,
        "reason": reason,
    })
}

/// Effective cache context from the real store for one provider: the TTL
/// the turn should request, whether cache-expiry compaction is enabled,
/// and the compaction size (`tokens` as stored/snapshotted, where `null`
/// means "provider default"; `effectiveTokens` resolves that default to
/// the Bun 200_000). Unknown providers report `supported: false` instead
/// of inventing a size.
pub fn effective_cache_context(ctx: &Ctx, provider: &str) -> Value {
    let settings = load_settings(ctx);
    let known = SIZE_PROVIDERS.contains(&provider);
    let tokens = if provider == "claude" {
        settings.claude_tokens
    } else {
        settings
            .sizes
            .iter()
            .find(|(saved, _)| saved == provider)
            .map(|(_, tokens)| *tokens)
            .unwrap_or(Some(DEFAULT_TOKENS))
    };
    let ttl_ms = prompt_cache_ttl_ms(&settings.ttl);
    json!({
        "supported": known,
        "provider": provider,
        "ttl": settings.ttl,
        "ttlMs": ttl_ms,
        "cacheExpiryCompactionEnabled": settings.cache_expiry_enabled,
        "compaction": {
            "tokens": if known { value_or_null(tokens) } else { Value::Null },
            "effectiveTokens": if known {
                json!(tokens.unwrap_or(DEFAULT_TOKENS))
            } else {
                Value::Null
            },
            "defaultTokens": DEFAULT_TOKENS,
            "minTokens": MIN_TOKENS,
            "maxTokens": MAX_TOKENS,
        },
        "unsupported": if known { json!([]) } else { json!(["unknownProvider"]) },
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::sync::Arc;

    fn test_ctx(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "{prefix}-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_nanos())
                .unwrap_or(0)
        ));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    // `RpcError` has no `Debug`, so `unwrap`/`unwrap_err` are unavailable here.
    fn ok(result: Result<Value, RpcError>) -> Value {
        match result {
            Ok(value) => value,
            Err(error) => panic!(
                "expected Ok, got {} ({}): {}",
                error.status, error.code, error.message
            ),
        }
    }

    fn err(result: Result<Value, RpcError>) -> (String, u16) {
        match result {
            Ok(value) => panic!("expected Err, got {value}"),
            Err(error) => (error.code, error.status),
        }
    }

    fn size_of(snapshot: &Value, provider: &str) -> Value {
        snapshot["sizes"]
            .as_array()
            .expect("sizes is an array")
            .iter()
            .find(|entry| entry["provider"] == provider)
            .expect("provider present")["tokens"]
            .clone()
    }

    #[test]
    fn cache_settings_round_trip_all_four_blocks() {
        let dir = scratch("cache-roundtrip");
        let ctx = test_ctx(&dir);

        // Defaults before anything is stored.
        assert_eq!(prompt_cache_ttl(&ctx), json!({"ttl": "5m"}));
        assert_eq!(claude_compact_window(&ctx), json!({"tokens": 200_000}));
        assert_eq!(cache_expiry_compaction(&ctx), json!({"enabled": true}));
        let sizes = context_compaction_sizes(&ctx);
        assert_eq!(sizes["sizes"].as_array().map(Vec::len), Some(8));
        assert_eq!(size_of(&sizes, "claude"), json!(200_000));
        assert_eq!(size_of(&sizes, "codex"), json!(200_000));

        // Update each block and read it back.
        assert_eq!(
            ok(update_prompt_cache_ttl(&ctx, &json!({"ttl": "1h"}))),
            json!({"ttl": "1h"})
        );
        assert_eq!(prompt_cache_ttl(&ctx), json!({"ttl": "1h"}));

        assert_eq!(
            ok(update_claude_compact_window(
                &ctx,
                &json!({"tokens": 400_000})
            )),
            json!({"tokens": 400_000})
        );
        assert_eq!(claude_compact_window(&ctx), json!({"tokens": 400_000}));
        // The sizes snapshot mirrors the claude window.
        assert_eq!(
            size_of(&context_compaction_sizes(&ctx), "claude"),
            json!(400_000)
        );

        assert_eq!(
            ok(update_cache_expiry_compaction(
                &ctx,
                &json!({"enabled": false})
            )),
            json!({"enabled": false})
        );
        assert_eq!(cache_expiry_compaction(&ctx), json!({"enabled": false}));

        let updated = ok(update_context_compaction_size(
            &ctx,
            &json!({"provider": "codex", "tokens": 300_000}),
        ));
        assert_eq!(size_of(&updated, "codex"), json!(300_000));
        assert_eq!(
            size_of(&context_compaction_sizes(&ctx), "codex"),
            json!(300_000)
        );
        // Untouched providers keep the declared default.
        assert_eq!(
            size_of(&context_compaction_sizes(&ctx), "pi"),
            json!(200_000)
        );

        // A claude size update writes the claude window, not the sizes map.
        let updated = ok(update_context_compaction_size(
            &ctx,
            &json!({"provider": "claude", "tokens": null}),
        ));
        assert_eq!(size_of(&updated, "claude"), Value::Null);
        assert_eq!(claude_compact_window(&ctx), json!({"tokens": null}));

        // Everything survived in the shared file, in one document.
        let raw = std::fs::read_to_string(settings_path(&ctx)).expect("settings file");
        let parsed: Value = serde_json::from_str(&raw).expect("settings JSON");
        assert_eq!(parsed["promptCacheTtl"], "1h");
        assert_eq!(parsed["claudeCompactWindow"], Value::Null);
        assert_eq!(parsed["cacheExpiryCompaction"], false);
        assert!(parsed["contextCompactionSizes"]
            .as_array()
            .unwrap()
            .iter()
            .all(|entry| entry["provider"] != "claude"));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn cache_settings_reject_values_outside_the_codec() {
        let dir = scratch("cache-invalid");
        let ctx = test_ctx(&dir);

        for body in [
            json!({"ttl": "30m"}),
            json!({"ttl": 5}),
            json!({"ttl": null}),
            json!({}),
            Value::Null,
        ] {
            let error = err(update_prompt_cache_ttl(&ctx, &body));
            assert_eq!(error, ("invalid_request".to_string(), 400), "{body}");
        }
        for body in [
            json!({"tokens": 99_999}),
            json!({"tokens": 1_000_001}),
            json!({"tokens": 200_000.5}),
            json!({"tokens": "200000"}),
            json!({}),
        ] {
            let error = err(update_claude_compact_window(&ctx, &body));
            assert_eq!(error, ("invalid_request".to_string(), 400), "{body}");
        }
        for body in [
            json!({"provider": "bogus", "tokens": 200_000}),
            json!({"provider": "codex", "tokens": 50_000}),
            json!({"provider": "codex"}),
            json!({"tokens": 200_000}),
        ] {
            let error = err(update_context_compaction_size(&ctx, &body));
            assert_eq!(error, ("invalid_request".to_string(), 400), "{body}");
        }
        for body in [json!({"enabled": "true"}), json!({"enabled": 1}), json!({})] {
            let error = err(update_cache_expiry_compaction(&ctx, &body));
            assert_eq!(error, ("invalid_request".to_string(), 400), "{body}");
        }

        // Rejected updates must not have created or changed any settings.
        assert!(!settings_path(&ctx).exists());
        assert_eq!(prompt_cache_ttl(&ctx), json!({"ttl": "5m"}));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn cache_settings_default_when_the_file_is_corrupt() {
        let dir = scratch("cache-corrupt");
        let ctx = test_ctx(&dir);
        let path = settings_path(&ctx);
        std::fs::create_dir_all(path.parent().expect("settings dir")).unwrap();

        // Not JSON at all.
        std::fs::write(&path, "{not json").unwrap();
        assert_eq!(prompt_cache_ttl(&ctx), json!({"ttl": "5m"}));
        assert_eq!(claude_compact_window(&ctx), json!({"tokens": 200_000}));
        assert_eq!(cache_expiry_compaction(&ctx), json!({"enabled": true}));
        assert_eq!(
            size_of(&context_compaction_sizes(&ctx), "deepseek"),
            json!(200_000)
        );

        // JSON, but every field is outside its codec -> field defaults.
        std::fs::write(
            &path,
            json!({
                "promptCacheTtl": "30m",
                "claudeCompactWindow": 50_000,
                "cacheExpiryCompaction": "yes",
                "contextCompactionSizes": [
                    {"provider": "bogus", "tokens": 200_000},
                    {"provider": "codex", "tokens": 10},
                ],
            })
            .to_string(),
        )
        .unwrap();
        assert_eq!(prompt_cache_ttl(&ctx), json!({"ttl": "5m"}));
        assert_eq!(claude_compact_window(&ctx), json!({"tokens": 200_000}));
        assert_eq!(cache_expiry_compaction(&ctx), json!({"enabled": true}));
        assert_eq!(
            size_of(&context_compaction_sizes(&ctx), "codex"),
            json!(200_000)
        );

        // A later valid write recovers from the corrupt file.
        assert_eq!(
            ok(update_prompt_cache_ttl(&ctx, &json!({"ttl": "1h"}))),
            json!({"ttl": "1h"})
        );
        assert_eq!(prompt_cache_ttl(&ctx), json!({"ttl": "1h"}));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn cache_settings_file_is_private() {
        let dir = scratch("cache-perms");
        let ctx = test_ctx(&dir);
        let _ = ok(update_cache_expiry_compaction(
            &ctx,
            &json!({"enabled": false}),
        ));
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(settings_path(&ctx))
                .expect("settings metadata")
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o600);
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn ttl_ms_and_expiry_decision_match_bun() {
        assert_eq!(prompt_cache_ttl_ms("5m"), Some(300_000));
        assert_eq!(prompt_cache_ttl_ms("1h"), Some(3_600_000));
        assert_eq!(prompt_cache_ttl_ms("2h"), None);
        // 5m never arms cache-expiry compaction.
        let short = cache_expiry_decision(true, Some(300_000), 300_000, 500_000);
        assert_eq!(short["armed"], false);
        assert_eq!(short["reason"], "ttl-under-one-hour");
        // 1h fires at 90% = 54min, needs >= 100k tokens.
        let early = cache_expiry_decision(true, Some(3_600_000), 3_000_000, 500_000);
        assert_eq!(early["fireAfterMs"], 3_240_000);
        assert_eq!(early["shouldCompact"], false);
        let due = cache_expiry_decision(true, Some(3_600_000), 3_240_000, 100_000);
        assert_eq!(due["shouldCompact"], true);
        assert_eq!(due["reason"], "compact");
        let small = cache_expiry_decision(true, Some(3_600_000), 3_240_000, 99_999);
        assert_eq!(small["reason"], "under-token-floor");
        let late = cache_expiry_decision(true, Some(3_600_000), 3_240_000 + 60_001, 500_000);
        assert_eq!(late["reason"], "too-late");
        let off = cache_expiry_decision(false, Some(3_600_000), 3_240_000, 500_000);
        assert_eq!(off["reason"], "disabled");
        let none = cache_expiry_decision(true, None, 3_240_000, 500_000);
        assert_eq!(none["reason"], "no-ttl-observed");
    }

    #[test]
    fn effective_cache_context_defaults_and_unknown_provider() {
        let dir = scratch("cache-context");
        let ctx = test_ctx(&dir);
        let value = effective_cache_context(&ctx, "codex");
        assert_eq!(value["supported"], true);
        assert_eq!(value["ttl"], "5m");
        assert_eq!(value["ttlMs"], 300_000);
        assert_eq!(value["cacheExpiryCompactionEnabled"], true);
        assert_eq!(value["compaction"]["effectiveTokens"], 200_000);
        // Explicit null = provider default, still resolves to 200k.
        ok(update_context_compaction_size(
            &ctx,
            &json!({"provider": "codex", "tokens": null}),
        ));
        let value = effective_cache_context(&ctx, "codex");
        assert!(value["compaction"]["tokens"].is_null());
        assert_eq!(value["compaction"]["effectiveTokens"], 200_000);
        let unknown = effective_cache_context(&ctx, "nope");
        assert_eq!(unknown["supported"], false);
        assert_eq!(unknown["unsupported"], json!(["unknownProvider"]));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
