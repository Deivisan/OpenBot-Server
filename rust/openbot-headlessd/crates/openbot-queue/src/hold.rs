//! Queue-hold state (in-memory only).
//!
//! Moved from `queue_hold.rs` (features-c) in the 2026-12-08 crate split:
//! the hold is lifecycle state for the queue snapshot, so it lives with
//! the queue. The HTTP routes stay in `openbot-features-c::queue_hold`.

use std::collections::HashMap;

use serde_json::{json, Value};

pub static HOLDS: std::sync::OnceLock<std::sync::Mutex<HashMap<String, Value>>> =
    std::sync::OnceLock::new();

pub fn holds() -> &'static std::sync::Mutex<HashMap<String, Value>> {
    HOLDS.get_or_init(|| std::sync::Mutex::new(HashMap::new()))
}

pub fn set_restart(agent_id: &str, provider: &str) {
    if let Ok(mut holds) = holds().lock() {
        holds.insert(
            agent_id.to_string(),
            json!({"reason": "provider-restart", "provider": provider}),
        );
    }
}

pub fn clear(agent_id: &str) {
    if let Ok(mut holds) = holds().lock() {
        holds.remove(agent_id);
    }
}

pub fn current(agent_id: &str) -> Option<Value> {
    holds().lock().ok()?.get(agent_id).cloned()
}

/// `AgentProviderRef` (`agent-providers.ts`) is a known id or a foreign id.
/// Every known id matches `PROVIDER_ID_PATTERN` (`^[a-z][a-z0-9-]{0,63}$`),
/// so the union is exactly that pattern.
pub fn is_provider_id(text: &str) -> bool {
    let bytes = text.as_bytes();
    matches!(bytes.first(), Some(b) if b.is_ascii_lowercase())
        && bytes.len() <= 64
        && bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || *b == b'-')
}

pub fn is_provider_ref(value: &Value) -> bool {
    value.as_str().is_some_and(is_provider_id)
}

pub fn project(source: &Value, _sending: bool, sign_in: bool) -> Option<Value> {
    let reason = source.get("reason").and_then(Value::as_str)?;
    let known = match reason {
        "provider-restart" => true,
        "sign-in" => sign_in,
        _ => false,
    };
    if !known {
        return None;
    }
    // `v1Hold` returns the pair only for a valid provider ref and drops the
    // hold on the sending side otherwise; the contract throws on the read
    // side, but a host must never fail a read over a stale field, so an
    // invalid provider is dropped there too (never invented).
    source
        .get("provider")
        .filter(|provider| is_provider_ref(provider))
        .map(|provider| json!({"reason": reason, "provider": provider}))
}

pub fn apply(projected: &mut Value, source_hold: Option<&Value>, sending: bool, sign_in: bool) {
    let Some(map) = projected.as_object_mut() else {
        return;
    };
    if !map.get("deliveries").is_some_and(Value::is_array) {
        return;
    }
    let Some(source) = source_hold else {
        return;
    };
    match project(source, sending, sign_in) {
        Some(hold) => {
            map.insert("hold".to_string(), hold);
        }
        None => {
            map.remove("hold");
        }
    }
}
