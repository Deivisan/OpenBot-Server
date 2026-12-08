//! Provider admin (`providers-v1` / `providers-v2` / `providers-v4` /
//! `providers-v5` / `providers-v8` minus code-login): API-key state and
//! provider-runtime snapshots. Code-login and runtime downloads are
//! honestly unavailable on this host (a 400, never announced).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` —
//! `providers-v1.ts`, `providers-v2.ts`, `providers-v4.ts`,
//! `providers-v5.ts` and `providers-v8.ts`.
//!
//! API keys live in the opencode config (`provider.<id>.options.apiKey`,
//! via `opencode_config`); `state` reports `missing` / `saved` /
//! `unreadable` (a load failure — a missing file is just `missing`,
//! like a fresh install). The provider set depends on the version: v1
//! takes the four runtimes the host knows (`codex`, `claude`, `grok`,
//! `opencode`), v5 takes the nine runtimes, and v8 takes any id matching
//! `OPEN_PROVIDER_ID` (`/^[a-z][a-z0-9-]{0,63}$/`, the contract's
//! `openProviderId`).
//!
//! Runtime snapshots are built from the on-disk provider runtimes
//! (`/var/lib/openbot/.config/OpenBot/provider-runtimes/<provider>/linux-arm64/`):
//! `opencode` is `ready` with the newest installed version (the first
//! directory, sorted numerically descending, that contains
//! `bin/opencode`), every other provider is `not-downloaded` — this
//! host is a single Rust binary and never downloads a runtime, so
//! `download` is a 400 and `cancel` is a no-op that returns the same
//! snapshot (its `{provider}` body is still validated, like the
//! contract's).
//! `revision` is 1: nothing on this host changes a runtime, so the
//! snapshot never moves. `availableVersion` is the installed version
//! for `opencode` (no newer version is known) and null otherwise.
//! The v1/v2/v4/v5 snapshot is an object (`{revision, providers,
//! toolRuntimes}`); the v8 snapshot is the same object with both
//! maps as lists of runtimes carrying an `id` (the nine providers
//! plus `bun` in `toolRuntimes`).
//!
//! Nothing here is announced: `providers-v1..v8` all carry code-login,
//! which does not work headless, so the whole family stays hidden even
//! though the api-key and runtime routes are real.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod provider_admin` in rpc.rs).

use openbot_core::*;
use openbot_features_b::opencode_config;
use openbot_features_b::opencode_config::OpencodeConfig;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::path::Path;

/// The root of the on-disk provider runtimes (the fork's
/// `packages/server-headless/src/main.ts` resolves the same path).
const RUNTIMES_ROOT: &str = "/var/lib/openbot/.config/OpenBot/provider-runtimes";

/// The platform directory inside a provider's runtime folder.
const PLATFORM_DIR: &str = "linux-arm64";

/// The runtimes each version knows. v2 adds `antigravity` to v1; v4
/// adds `cursor` and `cline`; v5 adds `pi` and `muse`.
const RUNTIME_PROVIDERS_V1: &[&str] = &["codex", "claude", "grok", "opencode"];
const RUNTIME_PROVIDERS_V2: &[&str] = &["codex", "claude", "grok", "opencode", "antigravity"];
const RUNTIME_PROVIDERS_V4: &[&str] = &[
    "codex",
    "claude",
    "grok",
    "opencode",
    "antigravity",
    "cursor",
    "cline",
];
const RUNTIME_PROVIDERS_V5: &[&str] = &[
    "codex",
    "claude",
    "grok",
    "opencode",
    "antigravity",
    "cursor",
    "cline",
    "pi",
    "muse",
];

/// API-key contract bounds: a provider name is `string(64)` in v1/v5
/// and `openProviderId` in v8; a key is `string(512)`.
const PROVIDER_LIMIT: usize = 64;
const API_KEY_LIMIT: usize = 512;
const RUNTIME_VERSION_LIMIT: usize = 128;

/// Which api-key contract a route belongs to. The provider set (and
/// its validation) is the only difference.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum ApiKeyVersion {
    /// `providers-v1`: `codex`, `claude`, `grok`, `opencode`.
    V1,
    /// `providers-v5`: the nine runtimes.
    V5,
    /// `providers-v8`: any id matching `OPEN_PROVIDER_ID`.
    V8,
}

impl ApiKeyVersion {
    /// The providers this version accepts. `None` means "any id that
    /// matches `OPEN_PROVIDER_ID`" (v8).
    fn providers(self) -> Option<&'static [&'static str]> {
        match self {
            ApiKeyVersion::V1 => Some(RUNTIME_PROVIDERS_V1),
            ApiKeyVersion::V5 => Some(RUNTIME_PROVIDERS_V5),
            ApiKeyVersion::V8 => None,
        }
    }
}

/// Which runtime snapshot a route returns. The provider list is the
/// only difference between the object forms; v8 is the list form.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum RuntimesVersion {
    /// `providers-v1`: the four runtimes.
    V1,
    /// `providers-v2`: v1 plus `antigravity`.
    V2,
    /// `providers-v4`: v2 plus `cursor` and `cline`.
    V4,
    /// `providers-v5`: v4 plus `pi` and `muse`.
    V5,
    /// `providers-v8`: the nine providers plus `bun`, as a list.
    V8,
}

impl RuntimesVersion {
    /// The providers of the object-form snapshot. `None` means the
    /// list form (v8).
    fn providers(self) -> Option<&'static [&'static str]> {
        match self {
            RuntimesVersion::V1 => Some(RUNTIME_PROVIDERS_V1),
            RuntimesVersion::V2 => Some(RUNTIME_PROVIDERS_V2),
            RuntimesVersion::V4 => Some(RUNTIME_PROVIDERS_V4),
            RuntimesVersion::V5 => Some(RUNTIME_PROVIDERS_V5),
            RuntimesVersion::V8 => None,
        }
    }

    /// Whether a provider id is a runtime this version knows (v8
    /// takes any open provider id).
    fn valid_runtime(self, provider: &str) -> bool {
        match self.providers() {
            Some(providers) => providers.contains(&provider),
            None => is_open_provider_id(provider),
        }
    }
}

/// The validated `{provider}` of a runtime download/cancel body.
fn parse_runtime_provider(body: &Value, version: RuntimesVersion) -> Result<String, RpcError> {
    let provider = body
        .get("provider")
        .map(|provider| require_string(provider, PROVIDER_LIMIT, "provider"))
        .transpose()?
        .ok_or_else(|| invalid_request("provider is required"))?;
    if !version.valid_runtime(&provider) {
        return Err(invalid_request("unknown provider"));
    }
    Ok(provider)
}

/// The contract's `openProviderId`: `/^[a-z][a-z0-9-]{0,63}$/`
/// (`OPEN_PROVIDER_ID` in `packages/contracts/src/team-protocol/agent-providers.ts`).
fn is_open_provider_id(value: &str) -> bool {
    let mut chars = value.chars();
    match chars.next() {
        Some(first) if first.is_ascii_lowercase() => {}
        _ => return false,
    }
    value.len() <= 64 && chars.all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-')
}

/// Whether a provider id is valid for one api-key version.
fn valid_api_key_provider(version: ApiKeyVersion, provider: &str) -> bool {
    match version.providers() {
        Some(providers) => providers.contains(&provider),
        None => is_open_provider_id(provider),
    }
}

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn require_string(value: &Value, maximum: usize, what: &str) -> Result<String, RpcError> {
    let text = value
        .as_str()
        .filter(|text| utf16_len_ok(text, maximum))
        .ok_or_else(|| {
            invalid_request(&format!(
                "{what} must be a string of at most {maximum} characters"
            ))
        })?;
    Ok(text.to_string())
}

/// The validated provider id from an api-key request body.
fn parse_provider(body: &Value, version: ApiKeyVersion) -> Result<String, RpcError> {
    let provider = body
        .get("provider")
        .map(|provider| require_string(provider, PROVIDER_LIMIT, "provider"))
        .transpose()?
        .ok_or_else(|| invalid_request("provider is required"))?;
    if !valid_api_key_provider(version, &provider) {
        return Err(invalid_request("unknown provider"));
    }
    Ok(provider)
}

// ---------------------------------------------------------------------------
// API keys
// ---------------------------------------------------------------------------

/// Codec-shaped answer: `{status: missing|saved|unreadable}` for one
/// provider. A load failure is `unreadable`; a missing file is just
/// `missing` (the config loads empty, like a fresh install).
pub async fn api_key_state(
    ctx: &Ctx,
    body: &Value,
    version: ApiKeyVersion,
) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "api-key state")?;
    let provider = parse_provider(body, version)?;
    let status = match OpencodeConfig::load_default() {
        Ok(config) => {
            if config.provider_has_api_key(&provider) {
                "saved"
            } else {
                "missing"
            }
        }
        Err(_) => "unreadable",
    };
    Ok(json!({ "status": status }))
}

/// Codec-shaped answer: store a provider's API key. An empty key is a
/// 400 (the fork stores it verbatim and the caller must not store an
/// empty key and expect `state` to see it).
pub async fn api_key_set(
    ctx: &Ctx,
    body: &Value,
    version: ApiKeyVersion,
) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "api-key set")?;
    let provider = parse_provider(body, version)?;
    let key = body
        .get("key")
        .map(|key| require_string(key, API_KEY_LIMIT, "key"))
        .transpose()?
        .ok_or_else(|| invalid_request("key is required"))?;
    if key.trim().is_empty() {
        return Err(invalid_request("key must not be empty"));
    }
    opencode_config::mutate_default(|config| {
        config.set_provider_api_key(&provider, &key);
        Ok(())
    })
    .await?;
    Ok(json!({}))
}

/// Codec-shaped answer: clear a provider's API key. Clearing a key
/// that was never stored is still a success (an empty answer).
pub async fn api_key_clear(
    ctx: &Ctx,
    body: &Value,
    version: ApiKeyVersion,
) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "api-key clear")?;
    let provider = parse_provider(body, version)?;
    opencode_config::mutate_default(|config| {
        config.clear_provider_api_key(&provider);
        Ok(())
    })
    .await?;
    Ok(json!({}))
}

// ---------------------------------------------------------------------------
// Provider runtimes
// ---------------------------------------------------------------------------

/// The newest installed opencode version under
/// `<root>/opencode/linux-arm64/`: version directories sorted
/// numerically descending, the first one that contains `bin/opencode`.
/// Non-version directory names are ignored.
fn opencode_runtime_version(root: &Path) -> Option<String> {
    let dir = root.join("opencode").join(PLATFORM_DIR);
    let entries = std::fs::read_dir(&dir).ok()?;
    let mut versions: Vec<(Vec<u64>, String)> = Vec::new();
    for entry in entries.flatten() {
        let name = entry.file_name().to_string_lossy().into_owned();
        let Some(parts) = parse_version(&name) else {
            continue;
        };
        if !entry.path().join("bin").join("opencode").is_file() {
            continue;
        }
        versions.push((parts, name));
    }
    versions.sort_by(|a, b| b.0.cmp(&a.0));
    versions.into_iter().next().map(|(_, name)| name)
}

/// Parse a version directory name (`2.4.5`) into numeric parts. `None`
/// for anything that is not all-numeric dot-separated parts.
fn parse_version(name: &str) -> Option<Vec<u64>> {
    if name.is_empty() {
        return None;
    }
    let mut parts = Vec::new();
    for part in name.split('.') {
        if part.is_empty() || !part.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        parts.push(part.parse::<u64>().ok()?);
    }
    Some(parts)
}

/// One runtime record. `version` is the installed version (null when
/// not downloaded); `availableVersion` is the installed version for
/// `opencode` (no newer version is known) and null otherwise.
fn runtime_record(phase: &str, version: Option<&str>) -> Value {
    let version = version.filter(|version| utf16_len_ok(version, RUNTIME_VERSION_LIMIT));
    json!({
        "phase": phase,
        "progress": Value::Null,
        "message": Value::Null,
        "version": version,
        "availableVersion": version,
    })
}

/// The object-form snapshot (`providers-v1/v2/v4/v5`): `{revision,
/// providers, toolRuntimes}`. `opencode` is `ready` when a version is
/// installed; every other provider (and `bun`) is `not-downloaded`.
fn runtimes_snapshot(root: &Path, providers: &[&str]) -> Value {
    let installed = opencode_runtime_version(root);
    let mut map = serde_json::Map::with_capacity(providers.len());
    for provider in providers {
        let record = if *provider == "opencode" {
            match installed.as_deref() {
                Some(version) => runtime_record("ready", Some(version)),
                None => runtime_record("not-downloaded", None),
            }
        } else {
            runtime_record("not-downloaded", None)
        };
        map.insert((*provider).to_string(), record);
    }
    json!({
        "revision": 1,
        "providers": map,
        "toolRuntimes": {
            "bun": runtime_record("not-downloaded", None),
        },
    })
}

/// The list-form snapshot (`providers-v8`): `{revision, providers,
/// toolRuntimes}`, where both lists hold runtimes with an `id` — the
/// nine providers plus `bun` in `toolRuntimes`.
fn runtimes_snapshot_list(root: &Path) -> Value {
    let installed = opencode_runtime_version(root);
    let mut providers: Vec<Value> = Vec::with_capacity(RUNTIME_PROVIDERS_V5.len());
    for provider in RUNTIME_PROVIDERS_V5 {
        let mut record = if *provider == "opencode" {
            match installed.as_deref() {
                Some(version) => runtime_record("ready", Some(version)),
                None => runtime_record("not-downloaded", None),
            }
        } else {
            runtime_record("not-downloaded", None)
        };
        record["id"] = json!(provider);
        providers.push(record);
    }
    let mut bun = runtime_record("not-downloaded", None);
    bun["id"] = json!("bun");
    json!({
        "revision": 1,
        "providers": providers,
        "toolRuntimes": [bun],
    })
}

/// Codec-shaped answer: the runtime snapshot for one version — the
/// object form (`providers-v1/v2/v4/v5`) or the list form (`providers-v8`).
pub async fn runtimes_status(
    ctx: &Ctx,
    body: &Value,
    version: RuntimesVersion,
) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "provider runtimes status")?;
    let root = Path::new(RUNTIMES_ROOT);
    Ok(match version.providers() {
        Some(providers) => runtimes_snapshot(root, providers),
        None => runtimes_snapshot_list(root),
    })
}

/// Codec-shaped answer: `check-updates` returns the same snapshot —
/// this host never downloads a runtime, so there is nothing newer to
/// report (the installed opencode version is the available one).
pub async fn runtimes_check(
    ctx: &Ctx,
    body: &Value,
    version: RuntimesVersion,
) -> Result<Value, RpcError> {
    runtimes_status(ctx, body, version).await
}

/// The single answer of every runtime-download route: 400
/// `invalid_request`. This host never downloads a provider runtime,
/// so the request cannot be honoured. The body is never inspected,
/// matching `provider_accounts::unavailable`.
pub fn download_unavailable() -> RpcError {
    invalid_request("provider runtime downloads are unavailable on this host")
}

/// Codec-shaped answer: `cancel` is a no-op (nothing is ever
/// downloading) that returns the current snapshot. The `{provider}`
/// body is validated like the contract's, so an unknown runtime is a
/// 400 rather than a snapshot.
pub async fn runtimes_cancel(
    ctx: &Ctx,
    body: &Value,
    version: RuntimesVersion,
) -> Result<Value, RpcError> {
    require_object(body, "provider runtimes cancel")?;
    let _ = parse_runtime_provider(body, version)?;
    runtimes_status(ctx, body, version).await
}

// ---------------------------------------------------------------------------
// Code-login (honestly unavailable)
// ---------------------------------------------------------------------------

/// The single answer of every code-login route: 400 `invalid_request`.
/// Code-login needs a browser sign-in flow, which does not work
/// headless, so no sign-in provider can ever start. The body is never
/// inspected, matching `provider_accounts::unavailable`.
pub fn code_login_unavailable() -> RpcError {
    invalid_request("code login is unavailable on this host")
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
            "requestId": format!("provider-admin-{}", new_uuid()),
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

    /// A config dir is resolved from the environment, so the tests point
    /// it at a scratch dir and restore the previous value afterwards.
    struct EnvGuard {
        key: &'static str,
        previous: Option<String>,
    }

    impl EnvGuard {
        fn set(key: &'static str, value: &str) -> Self {
            let previous = std::env::var(key).ok();
            std::env::set_var(key, value);
            Self { key, previous }
        }
    }

    impl Drop for EnvGuard {
        fn drop(&mut self) {
            match &self.previous {
                Some(previous) => std::env::set_var(self.key, previous),
                None => std::env::remove_var(self.key),
            }
        }
    }

    #[tokio::test]
    async fn api_key_state_set_clear_round_trip() {
        let dir = scratch("provider-admin-api-key");
        let _guard = EnvGuard::set(
            "OPENCODE_CONFIG_DIR",
            dir.join(".config").join("opencode").to_str().unwrap(),
        );
        let ctx = ctx_for(&dir);
        let state_path = "/v1/admin/providers/api-key/state";
        let set_path = "/v1/admin/providers/api-key/set";
        let clear_path = "/v1/admin/providers/api-key/clear";

        // No key stored yet (and no config file at all).
        let frame = rpc(&ctx, "POST", state_path, json!({"provider": "codex"})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"status": "missing"}),
            "{frame}"
        );

        // Set, then state reports saved; the answer is empty.
        let frame = rpc(
            &ctx,
            "POST",
            set_path,
            json!({"provider": "codex", "key": "sk-codex"}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(&ctx, "POST", state_path, json!({"provider": "codex"})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"status": "saved"}),
            "{frame}"
        );

        // Clear, then state reports missing again; a second clear is
        // still a success.
        let frame = rpc(&ctx, "POST", clear_path, json!({"provider": "codex"})).await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(&ctx, "POST", state_path, json!({"provider": "codex"})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"status": "missing"}),
            "{frame}"
        );
        let frame = rpc(&ctx, "POST", clear_path, json!({"provider": "codex"})).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn api_key_rejects_unknown_providers_and_empty_keys() {
        let dir = scratch("provider-admin-api-key-400");
        let _guard = EnvGuard::set(
            "OPENCODE_CONFIG_DIR",
            dir.join(".config").join("opencode").to_str().unwrap(),
        );
        let ctx = ctx_for(&dir);

        // v1 only knows four providers.
        for body in [
            json!({"provider": "cursor"}),
            json!({"provider": "pi"}),
            json!({"provider": "OPENAI"}),
            json!({}),
            json!({"provider": 7}),
        ] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/admin/providers/api-key/state",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
        }
        // v5 knows all nine.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/v5/api-key/state",
            json!({"provider": "muse"}),
        )
        .await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"status": "missing"}),
            "{frame}"
        );
        // v8 takes any open provider id, but not an uppercase one or a
        // name with a leading digit.
        for body in [
            json!({"provider": "my-provider-1"}),
            json!({"provider": "a"}),
        ] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/admin/providers/v8/api-key/state",
                body.clone(),
            )
            .await;
            assert_eq!(frame["result"]["status"], 200, "{body}: {frame}");
        }
        for body in [json!({"provider": "1abc"}), json!({"provider": "UPPER"})] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/admin/providers/v8/api-key/state",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }
        // An empty or whitespace-only key is a 400.
        for key in ["", "   "] {
            let frame = rpc(
                &ctx,
                "POST",
                "/v1/admin/providers/api-key/set",
                json!({"provider": "codex", "key": key}),
            )
            .await;
            assert_eq!(frame["error"]["status"], 400, "{key}: {frame}");
        }
        // A 513-character key is over the `string(512)` bound.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/api-key/set",
            json!({"provider": "codex", "key": "k".repeat(513)}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn opencode_version_picks_the_newest_with_a_binary() {
        let dir = scratch("provider-admin-runtimes");
        let base = dir.join("opencode").join("linux-arm64");
        for version in ["1.9.0", "2.4.5", "2.4.10", "10.0.0", "not-a-version"] {
            let bin = base.join(version).join("bin");
            std::fs::create_dir_all(&bin).expect("create version dir");
            std::fs::write(bin.join("opencode"), "#!/bin/sh\n").expect("write binary");
        }
        // 2.4.10 has no binary: it must be skipped even though it is
        // newer than 2.4.5.
        let _ = std::fs::remove_file(base.join("2.4.10").join("bin").join("opencode"));
        assert_eq!(
            opencode_runtime_version(&dir),
            Some("10.0.0".to_string()),
            "numeric sort, not lexicographic (10 > 2)"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn runtimes_snapshot_shape() {
        let dir = scratch("provider-admin-runtimes-shape");
        let ctx = ctx_for(&dir);

        // No runtimes installed in this scratch environment: opencode is
        // not-downloaded and the snapshot is still well-formed.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/runtimes/status",
            json!({}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["revision"], 1, "{frame}");
        assert_eq!(
            body["providers"]["codex"]["phase"], "not-downloaded",
            "{frame}"
        );
        assert_eq!(
            body["providers"]["opencode"]["phase"], "not-downloaded",
            "{frame}"
        );
        assert_eq!(
            body["providers"]["opencode"]["version"],
            Value::Null,
            "{frame}"
        );
        assert_eq!(
            body["toolRuntimes"]["bun"]["phase"], "not-downloaded",
            "{frame}"
        );
        assert_eq!(body["providers"].as_object().unwrap().len(), 4, "{frame}");

        // v5 has nine providers; v8 is the object form with both lists.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/v5/runtimes/status",
            json!({}),
        )
        .await;
        assert_eq!(
            result_body(&frame)["providers"].as_object().unwrap().len(),
            9,
            "{frame}"
        );
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/v8/runtimes/status",
            json!({}),
        )
        .await;
        let body = result_body(&frame);
        assert_eq!(body["revision"], 1, "{frame}");
        let providers = body["providers"]
            .as_array()
            .expect("v8 providers is a list");
        assert_eq!(providers.len(), 9, "{frame}");
        assert_eq!(providers[0]["id"], "codex", "{frame}");
        assert_eq!(providers[3]["id"], "opencode", "{frame}");
        let tool_runtimes = body["toolRuntimes"]
            .as_array()
            .expect("v8 toolRuntimes is a list");
        assert_eq!(tool_runtimes.len(), 1, "{frame}");
        assert_eq!(tool_runtimes[0]["id"], "bun", "{frame}");

        // check-updates and cancel return the same snapshot shape; cancel
        // takes the provider it cancels.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/runtimes/check-updates",
            json!({}),
        )
        .await;
        assert_eq!(result_body(&frame)["revision"], 1, "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/runtimes/cancel",
            json!({"provider": "codex"}),
        )
        .await;
        assert_eq!(result_body(&frame)["revision"], 1, "{frame}");
        // Cancel with an unknown provider is a 400.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/providers/runtimes/cancel",
            json!({"provider": "cursor"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn download_and_code_login_answer_400() {
        let dir = scratch("provider-admin-400");
        let ctx = ctx_for(&dir);

        // Download: honest 400, body never inspected (even garbage).
        for path in [
            "/v1/admin/providers/runtimes/download",
            "/v1/admin/providers/v5/runtimes/download",
            "/v1/admin/providers/v8/runtimes/download",
        ] {
            for body in [json!({"provider": "codex"}), json!(null), json!("x")] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
            }
        }
        // Code-login: honest 400 on every version and step, body never
        // inspected.
        for path in [
            "/v1/admin/providers/code-login/start",
            "/v1/admin/providers/v3/code-login/start",
            "/v1/admin/providers/v3/code-login/submit",
            "/v1/admin/providers/v3/code-login/cancel",
            "/v1/admin/providers/v4/code-login/start",
            "/v1/admin/providers/v5/code-login/submit",
            "/v1/admin/providers/v8/code-login/cancel",
        ] {
            for body in [json!({"provider": "codex"}), json!(null), json!(7)] {
                let frame = rpc(&ctx, "POST", path, body.clone()).await;
                assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
                assert_eq!(
                    frame["error"]["code"], "invalid_request",
                    "{path} {body}: {frame}"
                );
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
