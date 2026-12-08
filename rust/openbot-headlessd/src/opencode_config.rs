//! The opencode agent config (`opencode.json` / `opencode.jsonc` /
//! `config.json`) — the source of truth for provider API keys, custom
//! providers and MCP servers.
//!
//! The opencode agent reads this file; the Rust host needs to read and
//! write it so the providers/MCP/custom admin routes serve real data.
//! This module is the foundation for those lanes (providers-design.md
//! phase A): it owns the file format, the resolution order and the
//! write discipline, and exposes a small typed API over the parts the
//! lanes need.
//!
//! Resolution mirrors the fork (`src/backend/opencode-agent-defaults.ts`):
//! `OPENCODE_CONFIG` names the file outright; otherwise the config dir
//! is `OPENCODE_CONFIG_DIR`, else `XDG_CONFIG_HOME/opencode`, else
//! `$HOME/.config/opencode` (HOME defaults to `/var/lib/openbot`, like
//! `remote::user_data_dir`), and inside it the first existing of
//! `config.json`, `opencode.json`, `opencode.jsonc` wins (in that order).
//! A fresh install writes `<config_dir>/opencode.json`.
//!
//! Write discipline (the security rules from the providers design):
//! * Atomic: write a 0600 temp file in the same directory, fsync,
//!   rename over the target (same pattern as `settings::save`).
//! * Mode 0600 on the file: it holds provider API keys in plaintext
//!   (the `security` lane hardens the same file at boot; the writer
//!   guarantees it too).
//! * Unknown keys are preserved: the whole document is kept as one JSON
//!   value and callers mutate only the paths they own, so a save never
//!   drops a key it does not understand. There is no backup — a
//!   destructive write is irreversible.
//! * Never log content: errors carry no file text, no key and no value
//!   (`ConfigError` has no content-bearing variant), and this module
//!   logs nothing but a generic save failure. Callers must use
//!   `redact_secrets()` if they ever log file-derived text.
//! * Comments are NOT preserved: the reader tolerates JSONC (comments
//!   and trailing commas, like the fork's `stripJsonc`) but the writer
//!   emits plain pretty JSON. A `.jsonc` file stays valid (JSON is a
//!   subset of JSONC) but its comments are lost on the first save.
//!
//! After a write the agent must restart/reconnect for the change to
//! take effect — that is the caller's job (the `restart` field of the
//! save/delete responses), not this module's: the module only owns the
//! file.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod opencode_config` in rpc.rs) so it can reuse `RpcError` and the
//! dispatch helpers. The core functions take an explicit path (testable
//! with scratch dirs); `config_file()` resolves the production path
//! from the environment.

// Foundation API for the providers/MCP/custom lanes (providers-design.md
// phase A): nothing in production calls it yet, so it would read as dead
// code outside tests. Remove this allow when the first production caller
// (lane B) lands, so anything still unused warns again.
#![cfg_attr(not(test), allow(dead_code))]

use super::*;
use serde_json::Map;
use std::io::Write;

/// Config file names, in the fork's lookup order (`GLOBAL_CONFIG_FILES`
/// in `src/backend/opencode-agent-defaults.ts`).
const CONFIG_FILE_NAMES: [&str; 3] = ["config.json", "opencode.json", "opencode.jsonc"];

/// Content-free errors: no variant carries file text, a key or a value,
/// so these are safe to log and to surface to the app.
#[derive(Debug)]
pub(super) enum ConfigError {
    /// The file exists but cannot be read (permissions, directory).
    Unreadable,
    /// The file exists but is not valid JSON/JSONC.
    Parse,
    /// The parsed document is not a JSON object.
    NotAnObject,
    /// A write (create dir, temp file, fsync, rename, chmod) failed.
    Io,
}

impl ConfigError {
    fn message(&self) -> &'static str {
        match self {
            ConfigError::Unreadable => "opencode config unreadable",
            ConfigError::Parse => "opencode config is not valid JSON",
            ConfigError::NotAnObject => "opencode config is not an object",
            ConfigError::Io => "opencode config unavailable",
        }
    }
}

impl std::fmt::Display for ConfigError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.message())
    }
}

impl std::error::Error for ConfigError {}

impl From<ConfigError> for RpcError {
    fn from(error: ConfigError) -> Self {
        RpcError::host_error(error.message())
    }
}

/// The agent's home directory (`HOME`, default `/var/lib/openbot`).
fn home_dir() -> PathBuf {
    match std::env::var("HOME") {
        Ok(home) if !home.trim().is_empty() => PathBuf::from(home),
        _ => PathBuf::from("/var/lib/openbot"),
    }
}

/// The opencode config directory: `OPENCODE_CONFIG_DIR` if set, else
/// `XDG_CONFIG_HOME/opencode`, else `$HOME/.config/opencode`. Mirrors
/// the fork's `globalConfigFolders`.
pub(super) fn config_dir() -> PathBuf {
    if let Ok(dir) = std::env::var("OPENCODE_CONFIG_DIR") {
        if !dir.trim().is_empty() {
            return PathBuf::from(dir);
        }
    }
    if let Ok(xdg) = std::env::var("XDG_CONFIG_HOME") {
        if !xdg.trim().is_empty() {
            return PathBuf::from(xdg).join("opencode");
        }
    }
    home_dir().join(".config").join("opencode")
}

/// The config file to read/write: `OPENCODE_CONFIG` if set, else the
/// first of `config.json`, `opencode.json`, `opencode.jsonc` that exists
/// in the config dir, else `<config_dir>/opencode.json` (the canonical
/// name — a fresh install writes there).
pub(super) fn config_file() -> PathBuf {
    if let Ok(file) = std::env::var("OPENCODE_CONFIG") {
        if !file.trim().is_empty() {
            return PathBuf::from(file);
        }
    }
    config_file_in(&config_dir())
}

/// The config file inside a given directory (same lookup order as
/// `config_file`, without the env overrides). Pure and testable.
pub(super) fn config_file_in(dir: &Path) -> PathBuf {
    for name in CONFIG_FILE_NAMES {
        let candidate = dir.join(name);
        if candidate.is_file() {
            return candidate;
        }
    }
    dir.join("opencode.json")
}

/// The opencode agent config document. The doc is always a JSON object
/// (enforced by every constructor); unknown keys round-trip untouched
/// because callers mutate only the paths they own.
pub(super) struct OpencodeConfig {
    doc: Value,
}

impl OpencodeConfig {
    /// An empty document (`{}`).
    pub(super) fn empty() -> Self {
        Self { doc: json!({}) }
    }

    /// Build a config from an in-memory document. A non-object document
    /// becomes empty (the struct invariant is "the doc is an object").
    pub(super) fn from_value(value: Value) -> Self {
        match value {
            Value::Object(_) => Self { doc: value },
            _ => Self::empty(),
        }
    }

    /// The whole document (escape hatch for shapes this module has no
    /// typed accessor for). Unknown keys are in here.
    pub(super) fn as_value(&self) -> &Value {
        &self.doc
    }

    /// The document root, which is always an object (enforced by every
    /// constructor).
    fn root_mut(&mut self) -> &mut Map<String, Value> {
        self.doc
            .as_object_mut()
            .expect("opencode config doc is an object")
    }

    /// A named top-level object, creating it if absent. A present but
    /// non-object value is replaced with an empty object: the schema
    /// says these are objects, so a scalar there is corrupt input, not
    /// data to preserve.
    fn object_mut(&mut self, key: &str) -> &mut Map<String, Value> {
        let doc = self.root_mut();
        let entry = doc.entry(key.to_string()).or_insert_with(|| json!({}));
        if !entry.is_object() {
            *entry = json!({});
        }
        entry.as_object_mut().expect("entry is an object")
    }

    /// The `provider.<id>` object, creating `provider` and the entry as
    /// needed (same repair rule as `object_mut`).
    fn provider_entry_mut(&mut self, provider: &str) -> &mut Map<String, Value> {
        let providers = self.object_mut("provider");
        let entry = providers
            .entry(provider.to_string())
            .or_insert_with(|| json!({}));
        if !entry.is_object() {
            *entry = json!({});
        }
        entry.as_object_mut().expect("provider entry is an object")
    }

    /// The `options` object of a provider entry, creating it as needed.
    fn provider_options_mut(&mut self, provider: &str) -> &mut Map<String, Value> {
        let entry = self.provider_entry_mut(provider);
        let options = entry
            .entry("options".to_string())
            .or_insert_with(|| json!({}));
        if !options.is_object() {
            *options = json!({});
        }
        options
            .as_object_mut()
            .expect("provider options is an object")
    }

    /// The API key for a provider (`provider.<id>.options.apiKey`), if
    /// one is stored. An empty or whitespace-only key counts as absent
    /// — the fork treats it the same way (`Boolean(apiKey?.trim())`).
    pub(super) fn provider_api_key(&self, provider: &str) -> Option<&str> {
        let key = self
            .doc
            .get("provider")?
            .get(provider)?
            .get("options")?
            .get("apiKey")?
            .as_str()?;
        if key.trim().is_empty() {
            None
        } else {
            Some(key)
        }
    }

    /// Whether a (non-empty) API key is stored for the provider.
    pub(super) fn provider_has_api_key(&self, provider: &str) -> bool {
        self.provider_api_key(provider).is_some()
    }

    /// Store (or replace) the API key for a provider. The key is stored
    /// verbatim; the caller validates it (never store an empty key and
    /// expect `provider_has_api_key` to see it).
    pub(super) fn set_provider_api_key(&mut self, provider: &str, key: &str) {
        let _ = self
            .provider_options_mut(provider)
            .insert("apiKey".to_string(), json!(key));
    }

    /// Remove the stored API key for a provider. Returns true if a key
    /// was present. The (possibly now empty) `options` object is left
    /// in place.
    pub(super) fn clear_provider_api_key(&mut self, provider: &str) -> bool {
        let Some(providers) = self.doc.get_mut("provider").and_then(|v| v.as_object_mut()) else {
            return false;
        };
        let Some(entry) = providers.get_mut(provider).and_then(|v| v.as_object_mut()) else {
            return false;
        };
        let Some(options) = entry.get_mut("options").and_then(|v| v.as_object_mut()) else {
            return false;
        };
        options.remove("apiKey").is_some()
    }

    /// The whole `provider.<id>` entry, if present. This is the shape
    /// custom providers use (`baseURL`, `apiKey`, `models`, `headers`).
    pub(super) fn provider_entry(&self, provider: &str) -> Option<&Value> {
        self.doc.get("provider")?.get(provider)
    }

    /// The ids that have a `provider` entry (custom providers and
    /// providers with a stored key alike). Sorted, so list responses
    /// are deterministic regardless of the document's key order.
    pub(super) fn provider_ids(&self) -> Vec<&str> {
        let mut ids: Vec<&str> = match self.doc.get("provider").and_then(|v| v.as_object()) {
            Some(map) => map.keys().map(|key| key.as_str()).collect(),
            None => Vec::new(),
        };
        ids.sort_unstable();
        ids
    }

    /// Store (or replace) a whole `provider.<id>` entry verbatim (the
    /// custom-provider shape). The caller validates the entry.
    pub(super) fn set_provider_entry(&mut self, provider: &str, entry: Value) {
        let _ = self
            .object_mut("provider")
            .insert(provider.to_string(), entry);
    }

    /// Remove a whole `provider.<id>` entry. Returns true if one was
    /// present.
    pub(super) fn remove_provider_entry(&mut self, provider: &str) -> bool {
        self.doc
            .get_mut("provider")
            .and_then(|v| v.as_object_mut())
            .and_then(|m| m.remove(provider))
            .is_some()
    }

    /// The whole `mcp` object, if present and an object. Absent (or a
    /// wrong shape) means no MCP servers are configured.
    pub(super) fn mcp_servers(&self) -> Option<&Map<String, Value>> {
        self.doc.get("mcp").and_then(|v| v.as_object())
    }

    /// One MCP server config (`mcp.<id>`), if present.
    pub(super) fn mcp_server(&self, id: &str) -> Option<&Value> {
        self.doc.get("mcp")?.get(id)
    }

    /// The ids that have an `mcp` entry. Sorted, like `provider_ids`.
    pub(super) fn mcp_server_ids(&self) -> Vec<&str> {
        let mut ids: Vec<&str> = match self.doc.get("mcp").and_then(|v| v.as_object()) {
            Some(map) => map.keys().map(|key| key.as_str()).collect(),
            None => Vec::new(),
        };
        ids.sort_unstable();
        ids
    }

    /// Store (or replace) one MCP server config verbatim. The caller
    /// validates the config (lane B owns the contract shape).
    pub(super) fn set_mcp_server(&mut self, id: &str, config: Value) {
        let _ = self.object_mut("mcp").insert(id.to_string(), config);
    }

    /// Remove one MCP server. Returns true if one was present.
    pub(super) fn remove_mcp_server(&mut self, id: &str) -> bool {
        self.doc
            .get_mut("mcp")
            .and_then(|v| v.as_object_mut())
            .and_then(|m| m.remove(id))
            .is_some()
    }

    /// Load the config from a file. A missing file yields an empty
    /// config (a fresh install has no file yet); an unreadable or
    /// malformed file is an error, and so is a document that is not a
    /// JSON object. The text is parsed as JSONC (comments and trailing
    /// commas are tolerated, like the fork's `stripJsonc`).
    pub(super) fn load(path: &Path) -> Result<Self, ConfigError> {
        let text = match std::fs::read_to_string(path) {
            Ok(text) => text,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(Self::empty()),
            Err(_) => return Err(ConfigError::Unreadable),
        };
        let value = parse(&text)?;
        if !value.is_object() {
            return Err(ConfigError::NotAnObject);
        }
        Ok(Self { doc: value })
    }

    /// Load the config from the resolved default file (`config_file()`).
    pub(super) fn load_default() -> Result<Self, ConfigError> {
        Self::load(&config_file())
    }

    /// Atomic save: write a 0600 temp file in the same directory,
    /// fsync, rename over the target (same pattern as `settings::save`).
    /// The document is written as pretty JSON; comments in a `.jsonc`
    /// source are not preserved. Unknown keys are preserved (the whole
    /// document is written back). Logs nothing but a generic failure.
    pub(super) fn save(&self, path: &Path) -> Result<(), ConfigError> {
        let text = serde_json::to_string_pretty(&self.doc).map_err(|_| ConfigError::Io)?;
        let dir = path.parent().ok_or(ConfigError::Io)?;
        std::fs::create_dir_all(dir).map_err(|_| ConfigError::Io)?;
        let tmp = tmp_path(path);
        let _ = std::fs::remove_file(&tmp);
        let written = (|| -> std::io::Result<()> {
            let mut opts = std::fs::OpenOptions::new();
            opts.write(true).create(true).truncate(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::OpenOptionsExt;
                opts.mode(0o600);
            }
            let mut file = opts.open(&tmp)?;
            file.write_all(text.as_bytes())?;
            file.sync_all()?;
            Ok(())
        })();
        if written.is_err() {
            let _ = std::fs::remove_file(&tmp);
            eprintln!("rpc: opencode config save failed");
            return Err(ConfigError::Io);
        }
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
        }
        std::fs::rename(&tmp, path).map_err(|_| {
            let _ = std::fs::remove_file(&tmp);
            eprintln!("rpc: opencode config save failed");
            ConfigError::Io
        })
    }
}

/// Sibling temp file for an atomic write (`<name>.tmp` in the same
/// directory, so the rename never crosses filesystems).
fn tmp_path(path: &Path) -> PathBuf {
    let name = path
        .file_name()
        .map(|n| n.to_string_lossy().into_owned())
        .unwrap_or_else(|| "opencode.json".to_string());
    path.with_file_name(format!("{name}.tmp"))
}

/// Process-wide lock for the opencode config file: every
/// read-modify-write goes through it, so two concurrent saves cannot
/// lose each other's changes (the load -> modify -> save sequence is
/// not atomic on its own). One lock for the one file.
fn config_lock() -> Arc<tokio::sync::Mutex<()>> {
    static LOCK: std::sync::OnceLock<Arc<tokio::sync::Mutex<()>>> = std::sync::OnceLock::new();
    LOCK.get_or_init(|| Arc::new(tokio::sync::Mutex::new(())))
        .clone()
}

/// Serialised read-modify-write: loads the current document, hands it
/// to `f`, and saves it back — all while holding the lock. If `f`
/// returns an error the file is left untouched. Returns the saved
/// document. This is the write path handlers should use.
pub(super) async fn mutate<F>(path: &Path, f: F) -> Result<OpencodeConfig, ConfigError>
where
    F: FnOnce(&mut OpencodeConfig) -> Result<(), ConfigError>,
{
    let lock = config_lock();
    let _guard = lock.lock().await;
    let mut config = OpencodeConfig::load(path)?;
    f(&mut config)?;
    config.save(path)?;
    Ok(config)
}

/// Serialised read-modify-write on the resolved default file.
pub(super) async fn mutate_default<F>(f: F) -> Result<OpencodeConfig, ConfigError>
where
    F: FnOnce(&mut OpencodeConfig) -> Result<(), ConfigError>,
{
    mutate(&config_file(), f).await
}

/// Parse file text as JSON, tolerating JSONC (comments and trailing
/// commas). Returns the document as a `Value`.
fn parse(text: &str) -> Result<Value, ConfigError> {
    serde_json::from_str(&strip_jsonc(text)).map_err(|_| ConfigError::Parse)
}

/// Strip JSONC (JSON with comments) to plain JSON, mirroring the fork's
/// `stripJsonc` (`src/backend/opencode-agent-defaults.ts`): `//` and
/// `/* */` comments are removed and trailing commas before `}` or `]`
/// are dropped. Strings are copied verbatim (a `//` inside a URL or a
/// `}` inside a string is data, not syntax). An unterminated comment or
/// string runs to the end of the text, like the fork.
fn strip_jsonc(text: &str) -> String {
    strip_trailing_commas(&strip_jsonc_comments(text))
}

/// End index (just past the closing quote, or the end of the text for
/// an unterminated string) of the JSON string starting at `i` (which
/// must be a `"`). A backslash escapes the next byte, so `\"` does not
/// end the string.
fn string_end(bytes: &[u8], mut i: usize) -> usize {
    i += 1;
    while i < bytes.len() && bytes[i] != b'"' {
        if bytes[i] == b'\\' {
            i += 1;
        }
        i += 1;
    }
    if i < bytes.len() {
        i + 1
    } else {
        bytes.len()
    }
}

/// Remove `//` line comments and `/* */` block comments, copying
/// strings verbatim.
fn strip_jsonc_comments(text: &str) -> String {
    let bytes = text.as_bytes();
    let mut out = String::with_capacity(text.len());
    let mut i = 0;
    while i < bytes.len() {
        match bytes[i] {
            b'"' => {
                let end = string_end(bytes, i);
                out.push_str(&text[i..end]);
                i = end;
            }
            b'/' if i + 1 < bytes.len() && bytes[i + 1] == b'/' => {
                while i < bytes.len() && bytes[i] != b'\n' {
                    i += 1;
                }
            }
            b'/' if i + 1 < bytes.len() && bytes[i + 1] == b'*' => match text[i + 2..].find("*/") {
                Some(end) => i += end + 4,
                None => i = bytes.len(),
            },
            _ => {
                let ch = text[i..].chars().next().unwrap_or('\0');
                out.push(ch);
                i += ch.len_utf8();
            }
        }
    }
    out
}

/// Drop a trailing comma before `}` or `]` (JSONC allows them; plain
/// JSON does not). Strings are copied verbatim so a comma inside a
/// string, or a `}` inside a string, is data.
fn strip_trailing_commas(text: &str) -> String {
    let bytes = text.as_bytes();
    let mut out = String::with_capacity(text.len());
    let mut i = 0;
    while i < bytes.len() {
        match bytes[i] {
            b'"' => {
                let end = string_end(bytes, i);
                out.push_str(&text[i..end]);
                i = end;
            }
            b',' => {
                let mut j = i + 1;
                while j < bytes.len() && matches!(bytes[j], b' ' | b'\t' | b'\n' | b'\r') {
                    j += 1;
                }
                if j >= bytes.len() || !matches!(bytes[j], b'}' | b']') {
                    out.push(',');
                }
                i += 1;
            }
            _ => {
                let ch = text[i..].chars().next().unwrap_or('\0');
                out.push(ch);
                i += ch.len_utf8();
            }
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    #[test]
    fn strip_jsonc_removes_comments_and_trailing_commas() {
        let text = r#"{
            // a line comment
            "provider": {
                "openai": {
                    "options": { "apiKey": "sk-x" }, // trailing comment
                    "models": {}
                }, /* a block comment
                spanning lines */
            },
            "url": "https://example.com//path",
            "note": "a } brace, and a , comma",
            "arr": [1, 2,],
            "mcp": {},
        }"#;
        let value: Value =
            serde_json::from_str(&strip_jsonc(text)).expect("stripped text is valid JSON");
        assert_eq!(value["provider"]["openai"]["options"]["apiKey"], "sk-x");
        assert_eq!(value["url"], "https://example.com//path");
        assert_eq!(value["note"], "a } brace, and a , comma");
        assert_eq!(value["arr"], json!([1, 2]));
        assert_eq!(value["mcp"], json!({}));
    }

    #[test]
    fn load_missing_file_is_empty() {
        let dir = scratch("opencode-config-missing");
        let config = OpencodeConfig::load(&dir.join("opencode.json")).expect("missing is empty");
        assert_eq!(config.as_value(), &json!({}));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn load_jsonc_preserves_unknown_keys() {
        let dir = scratch("opencode-config-jsonc");
        let path = dir.join("opencode.jsonc");
        std::fs::write(
            &path,
            r#"{
                // the user's own key, which this module does not understand
                "unknownTopLevel": { "keep": true },
                "provider": {
                    "openai": { "options": { "apiKey": "sk-live" } }
                },
            }"#,
        )
        .unwrap();
        let config = OpencodeConfig::load(&path).expect("jsonc loads");
        assert_eq!(config.as_value()["unknownTopLevel"]["keep"], true);
        assert_eq!(config.provider_api_key("openai"), Some("sk-live"));
        assert!(config.provider_has_api_key("openai"));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn save_is_atomic_0600_and_preserves_unknown_keys() {
        let dir = scratch("opencode-config-save");
        let path = dir.join("opencode.json");
        let mut config = OpencodeConfig::from_value(json!({
            "unknownTopLevel": { "keep": true },
            "provider": { "openai": { "options": {} } },
            "mcp": { "old-server": { "type": "local", "command": "x" } },
        }));
        config.set_provider_api_key("openai", "sk-new");
        config.save(&path).expect("save succeeds");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path).unwrap().permissions().mode();
            assert_eq!(mode & 0o777, 0o600, "config file must be owner-only");
        }
        let reloaded = OpencodeConfig::load(&path).expect("reload succeeds");
        assert_eq!(reloaded.as_value()["unknownTopLevel"]["keep"], true);
        assert_eq!(reloaded.provider_api_key("openai"), Some("sk-new"));
        assert_eq!(reloaded.mcp_server("old-server").unwrap()["command"], "x");
        // No temp file left behind.
        assert!(!dir.join("opencode.json.tmp").exists());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn provider_api_key_state() {
        let mut config = OpencodeConfig::empty();
        assert!(!config.provider_has_api_key("openai"));
        assert_eq!(config.provider_api_key("openai"), None);
        config.set_provider_api_key("openai", "sk-1");
        assert!(config.provider_has_api_key("openai"));
        assert_eq!(config.provider_api_key("openai"), Some("sk-1"));
        // An empty key counts as absent, like the fork's trim check.
        config.set_provider_api_key("empty", "   ");
        assert!(!config.provider_has_api_key("empty"));
        assert_eq!(config.provider_api_key("empty"), None);
        assert!(config.clear_provider_api_key("openai"));
        assert!(!config.provider_has_api_key("openai"));
        assert!(!config.clear_provider_api_key("openai"));
        assert!(!config.clear_provider_api_key("never-existed"));
    }

    #[test]
    fn mcp_and_provider_entry_crud() {
        let mut config = OpencodeConfig::empty();
        assert!(config.mcp_server_ids().is_empty());
        assert!(config.provider_ids().is_empty());
        config.set_mcp_server(
            "srv",
            json!({"type": "local", "command": "npx", "enabled": true}),
        );
        config.set_mcp_server("other", json!({"type": "remote", "url": "https://x"}));
        assert_eq!(
            config.mcp_server_ids(),
            vec!["other", "srv"],
            "ids sort, so the order does not depend on the document"
        );
        assert_eq!(config.mcp_server("srv").unwrap()["command"], "npx");
        assert!(config.remove_mcp_server("srv"));
        assert!(!config.remove_mcp_server("srv"));
        assert_eq!(config.mcp_server_ids(), vec!["other"]);
        config.set_provider_entry(
            "custom-1",
            json!({"baseURL": "https://api.example.com", "apiKey": "k", "models": {}}),
        );
        assert_eq!(config.provider_ids(), vec!["custom-1"]);
        assert_eq!(
            config.provider_entry("custom-1").unwrap()["baseURL"],
            "https://api.example.com"
        );
        assert!(config.remove_provider_entry("custom-1"));
        assert!(config.provider_ids().is_empty());
    }

    #[test]
    fn config_file_in_resolution_order() {
        let dir = scratch("opencode-config-resolve");
        assert_eq!(config_file_in(&dir), dir.join("opencode.json"));
        std::fs::write(dir.join("opencode.jsonc"), b"{}").unwrap();
        assert_eq!(config_file_in(&dir), dir.join("opencode.jsonc"));
        std::fs::write(dir.join("opencode.json"), b"{}").unwrap();
        assert_eq!(config_file_in(&dir), dir.join("opencode.json"));
        std::fs::write(dir.join("config.json"), b"{}").unwrap();
        assert_eq!(config_file_in(&dir), dir.join("config.json"));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn corrupt_file_is_an_error() {
        let dir = scratch("opencode-config-corrupt");
        let path = dir.join("opencode.json");
        std::fs::write(&path, b"{ not json").unwrap();
        assert!(matches!(
            OpencodeConfig::load(&path),
            Err(ConfigError::Parse)
        ));
        std::fs::write(&path, b"[1, 2]").unwrap();
        assert!(matches!(
            OpencodeConfig::load(&path),
            Err(ConfigError::NotAnObject)
        ));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn comments_are_not_preserved_on_write() {
        let dir = scratch("opencode-config-comments");
        let path = dir.join("opencode.jsonc");
        std::fs::write(
            &path,
            "// a comment the user wrote\n{\"provider\": {\"openai\": {\"options\": {\"apiKey\": \"sk-1\"}}}}",
        )
        .unwrap();
        let config = OpencodeConfig::load(&path).expect("loads");
        config.save(&path).expect("saves");
        let raw = std::fs::read_to_string(&path).unwrap();
        assert!(
            !raw.contains("a comment the user wrote"),
            "comment is lost on write"
        );
        assert_eq!(
            OpencodeConfig::load(&path)
                .expect("reloads")
                .provider_api_key("openai"),
            Some("sk-1"),
            "data survives the rewrite"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn mutate_serialises_concurrent_increments() {
        let dir = scratch("opencode-config-mutate");
        let path = Arc::new(dir.join("opencode.json"));
        let mut handles = Vec::new();
        for _ in 0..50 {
            let path = Arc::clone(&path);
            handles.push(tokio::spawn(async move {
                mutate(&path, |config| {
                    let n = config
                        .doc
                        .get("count")
                        .and_then(|v| v.as_u64())
                        .unwrap_or(0);
                    config
                        .doc
                        .as_object_mut()
                        .expect("doc is an object")
                        .insert("count".to_string(), json!(n + 1));
                    Ok(())
                })
                .await
                .expect("mutate succeeds");
            }));
        }
        for handle in handles {
            handle.await.expect("task succeeds");
        }
        let loaded = OpencodeConfig::load(&path).expect("load succeeds");
        assert_eq!(
            loaded.doc.get("count").and_then(|v| v.as_u64()),
            Some(50),
            "no increment lost to a concurrent write"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }
}
