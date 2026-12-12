//! Browser proxies (`browser-proxies-v1`).
//!
//! Wire contracts: `packages/contracts/src/team-protocol/` in the fork
//! (`browser-proxies-v1.ts`, `ipc-browser-proxies.ts`) and the desktop
//! service (`src/main/browser-profile-service.ts`, route module
//! `src/main/team-api/route-browser-proxies.ts`).
//!
//! Address proxies and profile assignments live in the `browser_proxies`
//! and `browser_profile_proxies` tables of the same `openbot.db` the other
//! projections use, with the exact schema of the desktop migration v56,
//! so the desktop reader sees the same rows. Passwords are NOT in the
//! table: this host has no OS secret storage, so they live in the 0600
//! `browser-proxy-passwords` settings section keyed by proxy id (like the
//! opencode keys), and a summary only ever carries `hasPassword`.
//! `failure` is always null: there is no browser engine here to fail a
//! proxy and no probe runs.
//!
//! The capability is NOT announced: the `computer` route is an honest
//! 400 (it saves the requesting member's own computer, and this host has
//! no member model to attribute one to), so not every route of the codec
//! works.

use openbot_core::settings;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::fmt::Write as _;

/// Exact DDL of the desktop migration v56
/// (`src/backend/migrations/0056-browser-proxies.ts`). Created lazily
/// with `IF NOT EXISTS`, like the queue mirror: no migration framework on
/// this host, and the desktop creates the same tables when it runs.
const SCHEMA_SQL: &str = "CREATE TABLE IF NOT EXISTS browser_proxies ( \
    proxy_id TEXT NOT NULL PRIMARY KEY CHECK(length(proxy_id) = 32), \
    kind TEXT NOT NULL DEFAULT 'address' CHECK(kind IN ('address', 'computer')), \
    scheme TEXT CHECK(scheme IN ('socks5', 'http', 'https')), \
    host TEXT CHECK(length(host) BETWEEN 1 AND 255), \
    port INTEGER CHECK(port BETWEEN 1 AND 65535), \
    username TEXT, \
    password BLOB, \
    member_id TEXT CHECK(length(member_id) BETWEEN 1 AND 255), \
    created_at TEXT NOT NULL, \
    updated_at TEXT NOT NULL, \
    CHECK(password IS NULL OR username IS NOT NULL), \
    CHECK( \
      (kind = 'address' AND scheme IS NOT NULL AND host IS NOT NULL AND port IS NOT NULL AND member_id IS NULL) \
      OR (kind = 'computer' AND member_id IS NOT NULL AND scheme IS NULL AND host IS NULL AND port IS NULL \
        AND username IS NULL AND password IS NULL) \
    ) \
  ); \
  CREATE UNIQUE INDEX IF NOT EXISTS browser_proxies_computer ON browser_proxies(member_id) WHERE kind = 'computer'; \
  CREATE TABLE IF NOT EXISTS browser_profile_proxies ( \
    profile_id TEXT NOT NULL PRIMARY KEY REFERENCES browser_profiles(profile_id) ON DELETE CASCADE, \
    proxy_id TEXT NOT NULL REFERENCES browser_proxies(proxy_id) ON DELETE CASCADE \
  ); \
  CREATE INDEX IF NOT EXISTS browser_profile_proxies_proxy ON browser_profile_proxies(proxy_id);";
/// Settings section holding proxy passwords by proxy id. 0600, like the
/// opencode keys; never returned, only counted as `hasPassword`.
const PASSWORD_SECTION: &str = "browser-proxy-passwords";
/// `BROWSER_PROXY_LIMIT` (`ipc-browser-proxies.ts`).
const PROXY_LIMIT: usize = 50;
/// `BROWSER_PROXY_ADDRESS_MAX` (`ipc-browser-proxies.ts`), in characters.
const ADDRESS_LIMIT: usize = 2048;
const SCHEMES: [&str; 3] = ["socks5", "http", "https"];

fn new_proxy_id() -> String {
    new_uuid().replace('-', "")
}

/// A proxy/profile id is exactly 32 lowercase hex.
fn valid_hex_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
}

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

async fn ensure_schema(ctx: &Ctx) {
    // The assignment table references profiles even when the caller has
    // never visited a profile route. SQLite enforces the FK on deletes.
    let schema = format!("{}\n{SCHEMA_SQL}", crate::browser_profiles::SCHEMA_SQL);
    if sqlite_exec(ctx, &schema).await.is_err() {
        eprintln!("browser_proxies: cannot create browser proxy tables");
    }
}

struct AddressProxy {
    id: String,
    scheme: String,
    host: String,
    port: u64,
    username: Option<String>,
}

fn address_text(proxy: &AddressProxy) -> String {
    let user = match &proxy.username {
        Some(name) => format!("{}@", encode_uri_component(name)),
        None => String::new(),
    };
    format!("{}://{}{}:{}", proxy.scheme, user, proxy.host, proxy.port)
}

async fn list_address_proxies(ctx: &Ctx) -> Vec<AddressProxy> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT proxy_id, scheme, host, port, username FROM browser_proxies \
         WHERE kind = 'address' ORDER BY kind, host COLLATE NOCASE, port, created_at, proxy_id;",
    )
    .await
    .unwrap_or_default();
    rows.iter()
        .filter_map(|row| {
            Some(AddressProxy {
                id: row.get("proxy_id")?.as_str()?.to_string(),
                scheme: row.get("scheme")?.as_str()?.to_string(),
                host: row.get("host")?.as_str()?.to_string(),
                port: row.get("port")?.as_u64()?,
                username: row
                    .get("username")
                    .and_then(Value::as_str)
                    .map(str::to_string),
            })
        })
        .collect()
}

async fn get_address_proxy(ctx: &Ctx, proxy_id: &str) -> Option<AddressProxy> {
    list_address_proxies(ctx)
        .await
        .into_iter()
        .find(|proxy| proxy.id == proxy_id)
}

async fn proxy_exists(ctx: &Ctx, proxy_id: &str) -> bool {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT proxy_id FROM browser_proxies WHERE proxy_id = {} LIMIT 1;",
            sql_lit(proxy_id)
        ),
    )
    .await
    .unwrap_or_default();
    !rows.is_empty()
}

async fn profile_exists(ctx: &Ctx, profile_id: &str) -> bool {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT profile_id FROM browser_profiles WHERE profile_id = {} LIMIT 1;",
            sql_lit(profile_id)
        ),
    )
    .await
    .unwrap_or_default();
    !rows.is_empty()
}

/// `profile_id -> proxy_id` assignments.
async fn assignments(ctx: &Ctx) -> Vec<(String, String)> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT profile_id, proxy_id FROM browser_profile_proxies;",
    )
    .await
    .unwrap_or_default();
    rows.iter()
        .filter_map(|row| {
            Some((
                row.get("profile_id")?.as_str()?.to_string(),
                row.get("proxy_id")?.as_str()?.to_string(),
            ))
        })
        .collect()
}

fn profiles_of(proxy_id: &str, assignments: &[(String, String)]) -> Vec<String> {
    let mut ids: Vec<String> = assignments
        .iter()
        .filter(|(_, assigned)| assigned == proxy_id)
        .map(|(profile_id, _)| profile_id.clone())
        .collect();
    ids.sort();
    ids
}

fn has_password(ctx: &Ctx, proxy_id: &str) -> bool {
    settings::load(ctx, PASSWORD_SECTION)
        .get(proxy_id)
        .and_then(Value::as_str)
        .map(|password| !password.is_empty())
        .unwrap_or(false)
}

fn summary(ctx: &Ctx, proxy: &AddressProxy, assignments: &[(String, String)]) -> Value {
    json!({
        "id": proxy.id,
        "scheme": proxy.scheme,
        "host": proxy.host,
        "port": proxy.port,
        "username": proxy.username.clone(),
        "hasPassword": has_password(ctx, &proxy.id),
        "profileIds": profiles_of(&proxy.id, assignments),
        "failure": Value::Null,
    })
}

// ---------------------------------------------------------------------------
// Address parsing: a Rust port of `parseBrowserProxyAddress`
// (`ipc-browser-proxies.ts`). The address is
// `scheme://[user[:pass]@]host[:port]`, or the colon form
// `host:port:user:pass`; without a scheme the port is required and the
// scheme defaults to http.
// ---------------------------------------------------------------------------

struct ParsedProxy {
    scheme: String,
    host: String,
    port: u64,
    username: Option<String>,
    password: Option<String>,
}

fn default_port(scheme: &str) -> u64 {
    match scheme {
        "socks5" => 1080,
        "https" => 443,
        _ => 80,
    }
}

/// `PROXY_HOST`: dotted hostname labels, or a bracketed IPv6 literal.
fn valid_proxy_host(host: &str) -> bool {
    if host.len() > 255 || host.is_empty() {
        return false;
    }
    if let Some(inner) = host.strip_prefix('[').and_then(|h| h.strip_suffix(']')) {
        return !inner.is_empty()
            && inner
                .bytes()
                .all(|b| b.is_ascii_hexdigit() || b == b':' || b == b'.');
    }
    host.split('.').all(|label| {
        !label.is_empty()
            && label.len() <= 63
            && label
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'-')
            && !label.starts_with('-')
            && !label.ends_with('-')
    })
}

fn valid_port_text(port: &str) -> bool {
    !port.is_empty() && port.len() <= 5 && port.bytes().all(|b| b.is_ascii_digit())
}

/// `decodeURIComponent`, falling back to the raw text when the escapes do
/// not form valid UTF-8.
fn sign_in_part(value: &str) -> Option<String> {
    if value.is_empty() {
        return None;
    }
    let bytes = value.as_bytes();
    let mut out: Vec<u8> = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        if bytes[index] == b'%' && index + 2 < bytes.len() {
            let hi = (bytes[index + 1] as char).to_digit(16);
            let lo = (bytes[index + 2] as char).to_digit(16);
            if let (Some(hi), Some(lo)) = (hi, lo) {
                out.push(((hi << 4) | lo) as u8);
                index += 3;
                continue;
            }
        }
        out.push(bytes[index]);
        index += 1;
    }
    match String::from_utf8(out) {
        Ok(decoded) => Some(decoded),
        Err(_) => Some(value.to_string()),
    }
}

fn encode_uri_component(value: &str) -> String {
    let mut out = String::new();
    for byte in value.bytes() {
        match byte {
            b'A'..=b'Z'
            | b'a'..=b'z'
            | b'0'..=b'9'
            | b'-'
            | b'_'
            | b'.'
            | b'!'
            | b'~'
            | b'*'
            | b'\''
            | b'('
            | b')' => out.push(byte as char),
            _ => {
                let _ = write!(out, "%{byte:02X}");
            }
        }
    }
    out
}

fn host_and_port(value: &str, port_required: bool) -> Option<(String, Option<String>)> {
    let text = value.strip_suffix('/').unwrap_or(value);
    let bracket = if text.starts_with('[') {
        text.find(']').map(|index| index as isize).unwrap_or(-1)
    } else {
        -1
    };
    let colon: Option<usize> = if bracket == -1 {
        text.rfind(':')
    } else {
        text[(bracket as usize)..]
            .find(':')
            .map(|index| index + bracket as usize)
    };
    if bracket == -1 {
        if let Some(first) = text.find(':') {
            if Some(first) != colon {
                return None;
            }
        }
    }
    let Some(colon) = colon else {
        if port_required {
            return None;
        }
        return Some((text.to_string(), None));
    };
    let port = &text[colon + 1..];
    if !valid_port_text(port) {
        return None;
    }
    Some((text[..colon].to_string(), Some(port.to_string())))
}

fn parse_proxy_address(text: &str) -> Option<ParsedProxy> {
    let value = text.trim();
    if value.is_empty()
        || value.encode_utf16().count() > ADDRESS_LIMIT
        || value.chars().any(char::is_whitespace)
    {
        return None;
    }
    // `^([A-Za-z][A-Za-z0-9+.-]*):\/\/`: a scheme prefix, else http with a
    // required port.
    let (scheme, rest, port_required) = match value.find("://") {
        Some(at) if at > 0 => {
            let candidate = &value[..at];
            let is_scheme = candidate.bytes().enumerate().all(|(index, b)| {
                b.is_ascii_alphanumeric() || b == b'+' || b == b'-' || b == b'.' || index == 0
            }) && candidate
                .bytes()
                .next()
                .is_some_and(|b| b.is_ascii_alphabetic());
            if !is_scheme {
                return None;
            }
            let scheme = candidate.to_lowercase();
            if !SCHEMES.contains(&scheme.as_str()) {
                return None;
            }
            (scheme, &value[at + 3..], false)
        }
        _ => ("http".to_string(), value, true),
    };
    // `addressParts`: the `host:port:user:pass` colon form first, then the
    // `user[:pass]@host[:port]` form.
    let (host, port_text, username, password) = if !rest.starts_with('[') {
        let fields: Vec<&str> = rest.split(':').collect();
        let (host, port, username, tail) = (
            fields.first().copied().unwrap_or(""),
            fields.get(1).copied().unwrap_or(""),
            fields.get(2).copied().unwrap_or(""),
            &fields[3.min(fields.len())..],
        );
        if !tail.is_empty()
            && valid_proxy_host(host)
            && valid_port_text(port)
            && !username.contains('@')
        {
            (
                host.to_string(),
                Some(port.to_string()),
                username.to_string(),
                tail.join(":"),
            )
        } else {
            let at = rest.rfind('@');
            let (target, sign_in) = match at {
                Some(at) => (&rest[at + 1..], &rest[..at]),
                None => (rest, ""),
            };
            let (host, port) = host_and_port(target, port_required)?;
            let (username, password) = match sign_in.find(':') {
                Some(colon) => (&sign_in[..colon], &sign_in[colon + 1..]),
                None => (sign_in, ""),
            };
            (host, port, username.to_string(), password.to_string())
        }
    } else {
        let (host, port) = host_and_port(rest, port_required)?;
        (host, port, String::new(), String::new())
    };
    let host = host.to_lowercase();
    if !valid_proxy_host(&host) {
        return None;
    }
    let port = match port_text {
        Some(text) => text.parse::<u64>().ok()?,
        None => default_port(&scheme),
    };
    if !(1..=65_535).contains(&port) {
        return None;
    }
    let username = sign_in_part(&username);
    let password = sign_in_part(&password);
    if username.is_none() && password.is_some() {
        return None;
    }
    if scheme == "socks5"
        && (username.as_ref().map(|value| value.len()).unwrap_or(0) > 255
            || password.as_ref().map(|value| value.len()).unwrap_or(0) > 255)
    {
        return None;
    }
    Some(ParsedProxy {
        scheme,
        host,
        port,
        username,
        password,
    })
}

async fn set_password(ctx: &Ctx, proxy_id: &str, password: Option<&str>) -> Result<(), RpcError> {
    let proxy_id = proxy_id.to_string();
    let password = password.map(str::to_string);
    settings::mutate(ctx, PASSWORD_SECTION, |doc| {
        let Some(map) = doc.as_object_mut() else {
            return Err(RpcError::host_error("settings unavailable"));
        };
        match password {
            Some(password) => {
                map.insert(proxy_id.clone(), json!(password));
            }
            None => {
                map.remove(&proxy_id);
            }
        }
        Ok(())
    })
    .await?;
    Ok(())
}

/// `POST /v1/admin/browser-proxies`: `{proxies: [summary <=50],
/// computers: []}`. No member model exists on this host, so there are no
/// computer proxies to list.
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser proxies list")?;
    ensure_schema(ctx).await;
    let proxies = list_address_proxies(ctx).await;
    let assignments = assignments(ctx).await;
    let summaries: Vec<Value> = proxies
        .iter()
        .take(PROXY_LIMIT)
        .map(|proxy| summary(ctx, proxy, &assignments))
        .collect();
    Ok(json!({"proxies": summaries, "computers": []}))
}

/// `POST /v1/admin/browser-proxies/save`: `{address, proxyId?,
/// previousAddress?, keepPassword?}` -> summary. An update needs the
/// proxy to exist and `previousAddress` to match the stored address text
/// (optimistic concurrency, both 409); a new proxy is refused past the
/// 50-proxy limit, and an address already saved under the same
/// scheme/host/port/username is a 409.
pub async fn save(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser proxy save")?;
    let address = body
        .get("address")
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty() && value.encode_utf16().count() <= ADDRESS_LIMIT)
        .ok_or_else(|| invalid_request("browser proxy address is required (<=2048 characters)"))?;
    let parsed = parse_proxy_address(address)
        .ok_or_else(|| invalid_request("browser proxy address is invalid"))?;
    let proxy_id = body
        .get("proxyId")
        .and_then(Value::as_str)
        .filter(|value| valid_hex_id(value))
        .map(str::to_string);
    if body.get("proxyId").is_some() && proxy_id.is_none() {
        return Err(invalid_request(
            "browser proxy proxyId must be 32 hex characters",
        ));
    }
    let previous_address = body.get("previousAddress").and_then(Value::as_str);
    let keep_password = body
        .get("keepPassword")
        .and_then(Value::as_bool)
        .unwrap_or(false);
    ensure_schema(ctx).await;
    let existing = match &proxy_id {
        Some(proxy_id) => Some(
            get_address_proxy(ctx, proxy_id)
                .await
                .ok_or_else(|| RpcError::new("conflict", "browser proxy not found", 409))?,
        ),
        None => None,
    };
    if let Some(existing) = &existing {
        if address_text(existing) != previous_address.unwrap_or("") {
            return Err(RpcError::new("conflict", "browser proxy changed", 409));
        }
    }
    let all = list_address_proxies(ctx).await;
    if existing.is_none() && all.len() >= PROXY_LIMIT {
        return Err(RpcError::new(
            "conflict",
            "browser proxy limit reached",
            409,
        ));
    }
    let taken = all.iter().any(|proxy| {
        Some(proxy.id.as_str()) != proxy_id.as_deref()
            && proxy.scheme == parsed.scheme
            && proxy.host == parsed.host
            && proxy.port == parsed.port
            && proxy.username == parsed.username
    });
    if taken {
        return Err(RpcError::new(
            "conflict",
            "browser proxy is already saved",
            409,
        ));
    }
    // `keepPassword` only keeps the stored password of the proxy being
    // updated, and only when the new address still has a username.
    let kept = existing.is_some() && keep_password && parsed.username.is_some();
    let new_password = if kept { None } else { parsed.password.clone() };
    let now = now_rfc3339_millis();
    let id = match &existing {
        Some(existing) => existing.id.clone(),
        None => new_proxy_id(),
    };
    let username_lit = match &parsed.username {
        Some(username) => sql_lit(username),
        None => "NULL".to_string(),
    };
    let script = match &existing {
        Some(_) => format!(
            "BEGIN IMMEDIATE;\n\
             UPDATE browser_proxies SET scheme = {scheme}, host = {host}, port = {port}, \
             username = {username}, password = NULL, updated_at = {now} \
             WHERE proxy_id = {id} AND kind = 'address';\n\
             COMMIT;\n",
            scheme = sql_lit(&parsed.scheme),
            host = sql_lit(&parsed.host),
            port = parsed.port,
            username = username_lit,
            now = sql_lit(&now),
            id = sql_lit(&id),
        ),
        None => format!(
            "BEGIN IMMEDIATE;\n\
             INSERT INTO browser_proxies (proxy_id, kind, scheme, host, port, username, password, created_at, updated_at) \
             VALUES ({id}, 'address', {scheme}, {host}, {port}, {username}, NULL, {now}, {now});\n\
             COMMIT;\n",
            id = sql_lit(&id),
            scheme = sql_lit(&parsed.scheme),
            host = sql_lit(&parsed.host),
            port = parsed.port,
            username = username_lit,
            now = sql_lit(&now),
        ),
    };
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("browser_proxies: cannot save the proxy");
        return Err(RpcError::host_error("cannot save the browser proxy"));
    }
    if !kept {
        match &new_password {
            Some(password) => set_password(ctx, &id, Some(password)).await?,
            None => set_password(ctx, &id, None).await?,
        }
    }
    let saved = get_address_proxy(ctx, &id)
        .await
        .ok_or_else(|| RpcError::host_error("cannot read the saved browser proxy"))?;
    Ok(summary(ctx, &saved, &assignments(ctx).await))
}

/// `POST /v1/admin/browser-proxies/delete`: `{proxyId, profileIds}` ->
/// `{}`. The seen `profileIds` must exactly match the profiles currently
/// using the proxy, else the proxy changed under the caller (409).
pub async fn delete(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser proxy delete")?;
    let proxy_id = body
        .get("proxyId")
        .and_then(Value::as_str)
        .filter(|value| valid_hex_id(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("browser proxy proxyId must be 32 hex characters"))?;
    let mut seen: Vec<String> = body
        .get("profileIds")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .filter_map(|value| value.as_str().map(str::to_string))
                .collect()
        })
        .ok_or_else(|| invalid_request("browser proxy delete needs profileIds"))?;
    seen.sort();
    ensure_schema(ctx).await;
    if !proxy_exists(ctx, &proxy_id).await {
        return Err(RpcError::new("conflict", "browser proxy not found", 409));
    }
    let users = profiles_of(&proxy_id, &assignments(ctx).await);
    if users != seen {
        return Err(RpcError::new("conflict", "browser proxy changed", 409));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM browser_profile_proxies WHERE proxy_id = {id};\n\
         DELETE FROM browser_proxies WHERE proxy_id = {id};\n\
         COMMIT;\n",
        id = sql_lit(&proxy_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("browser_proxies: cannot delete the proxy");
        return Err(RpcError::host_error("cannot delete the browser proxy"));
    }
    set_password(ctx, &proxy_id, None).await?;
    Ok(json!({}))
}

/// `POST /v1/admin/browser-profiles/proxy`: `{profileId, proxyId|null}`
/// -> `{}`. Assigns the profile to a proxy, or back to the computer's own
/// proxy settings when `proxyId` is null.
pub async fn set_profile_proxy(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "browser profile proxy")?;
    let profile_id = body
        .get("profileId")
        .and_then(Value::as_str)
        .filter(|value| valid_hex_id(value))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("browser profile profileId must be 32 hex characters"))?;
    let proxy_id = match body.get("proxyId") {
        None => {
            return Err(invalid_request("browser profile proxy needs a proxyId"));
        }
        Some(Value::Null) => None,
        Some(Value::String(value)) if valid_hex_id(value) => Some(value.clone()),
        Some(_) => {
            return Err(invalid_request(
                "browser proxy proxyId must be 32 hex characters or null",
            ));
        }
    };
    ensure_schema(ctx).await;
    if !profile_exists(ctx, &profile_id).await {
        return Err(RpcError::new("conflict", "browser profile not found", 409));
    }
    if let Some(proxy_id) = &proxy_id {
        if !proxy_exists(ctx, proxy_id).await {
            return Err(RpcError::new("conflict", "browser proxy not found", 409));
        }
    }
    let script = match &proxy_id {
        Some(proxy_id) => format!(
            "BEGIN IMMEDIATE;\n\
             INSERT INTO browser_profile_proxies (profile_id, proxy_id) VALUES ({profile}, {proxy}) \
             ON CONFLICT(profile_id) DO UPDATE SET proxy_id = excluded.proxy_id;\n\
             COMMIT;\n",
            profile = sql_lit(&profile_id),
            proxy = sql_lit(proxy_id),
        ),
        None => format!(
            "BEGIN IMMEDIATE;\n\
             DELETE FROM browser_profile_proxies WHERE profile_id = {profile};\n\
             COMMIT;\n",
            profile = sql_lit(&profile_id),
        ),
    };
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("browser_proxies: cannot set the profile proxy");
        return Err(RpcError::host_error("cannot set the browser profile proxy"));
    }
    Ok(json!({}))
}

/// `POST /v1/admin/browser-proxies/computer`: an honest 400. The desktop
/// saves the requesting member's own computer as a proxy, and this host
/// has no member model to attribute a computer to.
pub async fn computer(_ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    Err(invalid_request(
        "browser proxies cannot save a computer on this host",
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::path::{Path, PathBuf};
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

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("browser-proxies-{}", new_uuid()),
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

    fn error_status(frame: &Value, status: u64) {
        assert_eq!(
            frame["error"]["status"], status,
            "expected error {status}: {frame}"
        );
    }

    fn sqlite(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        if let Err(err) = conn.execute_batch(sql) {
            panic!("fixture seed failed for {sql}: {err}");
        }
    }

    fn seed_profiles(dir: &Path) {
        sqlite(
            dir,
            "CREATE TABLE IF NOT EXISTS browser_profiles (profile_id TEXT PRIMARY KEY, \
            name TEXT NOT NULL, hue INTEGER NOT NULL, created_at TEXT NOT NULL, \
            updated_at TEXT NOT NULL); \
            INSERT INTO browser_profiles VALUES \
            ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','Work',215,'2026-01-03T00:00:00.000Z','2026-01-03T00:00:00.000Z');",
        );
    }

    #[test]
    fn address_parsing_matches_the_contract() {
        // Scheme + userinfo + explicit port.
        let parsed = parse_proxy_address("socks5://user:pass@proxy.example:1080").unwrap();
        assert_eq!(parsed.scheme, "socks5");
        assert_eq!(parsed.host, "proxy.example");
        assert_eq!(parsed.port, 1080);
        assert_eq!(parsed.username.as_deref(), Some("user"));
        assert_eq!(parsed.password.as_deref(), Some("pass"));
        // No scheme: http with a required port.
        let parsed = parse_proxy_address("proxy.example:8080").unwrap();
        assert_eq!(parsed.scheme, "http");
        assert_eq!(parsed.port, 8080);
        assert_eq!(parsed.username, None);
        // No port with a scheme: the scheme default.
        let parsed = parse_proxy_address("https://proxy.example").unwrap();
        assert_eq!(parsed.port, 443);
        // Colon form: host:port:user:pass.
        let parsed = parse_proxy_address("http://proxy:3128:alice:s3cret").unwrap();
        assert_eq!(parsed.username.as_deref(), Some("alice"));
        assert_eq!(parsed.password.as_deref(), Some("s3cret"));
        // Host is lowercased; the address text drops the password.
        let parsed = parse_proxy_address("HTTP://PROXY.EXAMPLE:80").unwrap();
        assert_eq!(parsed.host, "proxy.example");
        assert_eq!(
            address_text(&AddressProxy {
                id: "x".to_string(),
                scheme: parsed.scheme,
                host: parsed.host,
                port: parsed.port,
                username: None,
            }),
            "http://proxy.example:80"
        );
        // Invalid: unknown scheme, no port without a scheme, bad port,
        // password without a username, whitespace.
        for bad in [
            "ftp://proxy:21",
            "proxy.example",
            "http://proxy:0",
            "http://proxy:65536",
            "http://:pass@proxy:80",
            "http://proxy:80 with space",
            "",
        ] {
            assert!(parse_proxy_address(bad).is_none(), "{bad}");
        }
    }

    #[tokio::test]
    async fn save_list_update_delete_round_trip() {
        let dir = scratch("browser-proxies");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/admin/browser-proxies", json!({})).await;
        assert_eq!(
            result_body(&frame).clone(),
            json!({"proxies": [], "computers": []}),
            "{frame}"
        );

        // Invalid addresses are 400.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/save",
            json!({"address": "ftp://proxy:21"}),
        )
        .await;
        error_status(&frame, 400);

        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/save",
            json!({"address": "socks5://user:pass@proxy.example:1080"}),
        )
        .await;
        let created = result_body(&frame).clone();
        assert_eq!(created["scheme"], "socks5", "{frame}");
        assert_eq!(created["host"], "proxy.example", "{frame}");
        assert_eq!(created["port"], 1080, "{frame}");
        assert_eq!(created["username"], "user", "{frame}");
        assert_eq!(created["hasPassword"], true, "password is stored: {frame}");
        assert_eq!(created["profileIds"], json!([]), "{frame}");
        assert_eq!(created["failure"], Value::Null, "{frame}");
        // The password never travels back out of the store.
        assert!(created.get("password").is_none(), "{frame}");
        let proxy_id = created["id"].as_str().expect("id").to_string();

        // The same address twice is a 409.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/save",
            json!({"address": "socks5://user:pass@proxy.example:1080"}),
        )
        .await;
        error_status(&frame, 409);

        // An update needs the stored address text as previousAddress.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/save",
            json!({"address": "socks5://user:pass@proxy.example:1080", "proxyId": proxy_id}),
        )
        .await;
        error_status(&frame, 409);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/save",
            json!({
                "address": "socks5://user@proxy.example:1080",
                "proxyId": proxy_id,
                "previousAddress": "socks5://user@proxy.example:1080",
                "keepPassword": true,
            }),
        )
        .await;
        assert_eq!(result_body(&frame)["hasPassword"], true, "kept: {frame}");

        // Without keepPassword the password is dropped.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/save",
            json!({
                "address": "socks5://user@proxy.example:1080",
                "proxyId": proxy_id,
                "previousAddress": "socks5://user@proxy.example:1080",
            }),
        )
        .await;
        assert_eq!(result_body(&frame)["hasPassword"], false, "{frame}");

        // Delete needs the exact profile list using the proxy.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/delete",
            json!({"proxyId": proxy_id, "profileIds": ["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}),
        )
        .await;
        error_status(&frame, 409);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/delete",
            json!({"proxyId": proxy_id, "profileIds": []}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(&ctx, "/v1/admin/browser-proxies", json!({})).await;
        assert_eq!(result_body(&frame)["proxies"], json!([]), "{frame}");

        // The computer route refuses: no member model on this host.
        let frame = rpc(&ctx, "/v1/admin/browser-proxies/computer", json!({})).await;
        error_status(&frame, 400);
    }

    #[tokio::test]
    async fn profile_proxy_assignment_round_trip() {
        let dir = scratch("browser-proxies-profile");
        let ctx = ctx_for(&dir);
        seed_profiles(&dir);
        let profile_id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";

        let frame = rpc(
            &ctx,
            "/v1/admin/browser-proxies/save",
            json!({"address": "http://proxy.example:8080"}),
        )
        .await;
        let proxy_id = result_body(&frame)["id"].as_str().expect("id").to_string();

        // Unknown profile or proxy is a 409.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/proxy",
            json!({"profileId": "00000000000000000000000000000000", "proxyId": proxy_id}),
        )
        .await;
        error_status(&frame, 409);
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/proxy",
            json!({"profileId": profile_id, "proxyId": "00000000000000000000000000000000"}),
        )
        .await;
        error_status(&frame, 409);

        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/proxy",
            json!({"profileId": profile_id, "proxyId": proxy_id}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(&ctx, "/v1/admin/browser-proxies", json!({})).await;
        assert_eq!(
            result_body(&frame)["proxies"][0]["profileIds"],
            json!([profile_id]),
            "{frame}"
        );

        // Clearing the assignment drops the profile from the summary.
        let frame = rpc(
            &ctx,
            "/v1/admin/browser-profiles/proxy",
            json!({"profileId": profile_id, "proxyId": Value::Null}),
        )
        .await;
        assert_eq!(result_body(&frame).clone(), json!({}), "{frame}");
        let frame = rpc(&ctx, "/v1/admin/browser-proxies", json!({})).await;
        assert_eq!(
            result_body(&frame)["proxies"][0]["profileIds"],
            json!([]),
            "{frame}"
        );
    }
}
