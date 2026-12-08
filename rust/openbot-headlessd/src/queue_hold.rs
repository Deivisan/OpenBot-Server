// Compiling and testing the projection is the point of this module, but no
// route calls it yet (see the header): the host has no hold source.
#![allow(dead_code)]

//! Queue hold projection (`queue-hold-v1` / `queue-hold-sign-in-v1`).
//!
//! Mirrors `withQueueHold` in
//! `packages/contracts/src/team-protocol/queue-hold-v1.ts`. There is no
//! route behind the capability: the `hold` field is additive on a delivery
//! snapshot (`{agentId, deliveries, hold?}`) while the agent is paused.
//! Only `provider-restart` (and `sign-in` when that capability is served)
//! survives projection; `provider` is kept only when it is a valid agent
//! provider ref; the sending side drops a hold that carries no provider;
//! an unknown reason is dropped rather than invented.
//!
//! # Why this module is not wired and the capability is not announced
//!
//! The Bun host derives these holds from real lifecycle state
//! (`providers.isReplacingCli` for `provider-restart`, the drain scheduler's
//! `ownChatHold === "sign-in"` for the sign-in reason). This host has
//! neither: it has no provider-replacement tracking and no drain/sign-in
//! hold, and it exposes no `restart-provider` / `cancel-provider-restart`
//! route. Announcing `queue-hold-v1` with no source of `hold` would be a
//! capability the client can never observe, so the snapshot builders in
//! `rpc.rs` do not call [`apply`] and the compatibility array in `rpc.rs`
//! stays as it is. The projection is kept compiled and tested so that a
//! future hold source only needs the source plus the calls, not the rules.
//!
//! `sign-in` is not served either; it is still reached through the
//! `sign_in` flag so the rule is tested ahead of that capability.

use serde_json::{json, Value};

/// `AgentProviderRef` (`agent-providers.ts`) is a known id or a foreign id.
/// Every known id matches `PROVIDER_ID_PATTERN` (`^[a-z][a-z0-9-]{0,63}$`),
/// so the union is exactly that pattern.
fn is_provider_ref(value: &Value) -> bool {
    let Some(text) = value.as_str() else {
        return false;
    };
    let bytes = text.as_bytes();
    matches!(bytes.first(), Some(b) if b.is_ascii_lowercase())
        && bytes.len() <= 64
        && bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || *b == b'-')
}

/// The projected hold for one source value (`v1Hold` in the contract).
///
/// `sending` is part of `v1Hold`'s signature: the contract answers null
/// there and throws on the read side when a known reason has no valid
/// provider. A host never fails a read over a stale field, so both collapse
/// to "no hold" and this helper does not branch on it.
fn project(source: &Value, _sending: bool, sign_in: bool) -> Option<Value> {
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

/// Projects `source_hold` (`hold` from the source snapshot) onto a delivery
/// snapshot, mutating it in place. Snapshots without a `deliveries` array
/// and sources without a hold are left untouched, exactly like
/// `withQueueHold`; otherwise the projected hold is inserted, or removed
/// when the source does not project to one.
pub(super) fn apply(
    projected: &mut Value,
    source_hold: Option<&Value>,
    sending: bool,
    sign_in: bool,
) {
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

#[cfg(test)]
mod tests {
    use super::*;

    fn snapshot() -> Value {
        json!({
            "agentId": "a1",
            "botId": "a1",
            "deliveries": [{"id": "d1", "status": "queued", "position": 1}],
        })
    }

    #[test]
    fn provider_restart_with_valid_provider_enters() {
        let mut projected = snapshot();
        apply(
            &mut projected,
            Some(&json!({"reason": "provider-restart", "provider": "opencode"})),
            false,
            false,
        );
        assert_eq!(
            projected["hold"],
            json!({"reason": "provider-restart", "provider": "opencode"})
        );
        // A foreign provider id is a valid ref too.
        let mut foreign = snapshot();
        apply(
            &mut foreign,
            Some(&json!({"reason": "provider-restart", "provider": "my-cli"})),
            false,
            false,
        );
        assert_eq!(
            foreign["hold"],
            json!({"reason": "provider-restart", "provider": "my-cli"})
        );
    }

    #[test]
    fn unknown_reason_is_never_invented() {
        let mut projected = snapshot();
        apply(
            &mut projected,
            Some(&json!({"reason": "channel-task", "provider": "opencode"})),
            false,
            true,
        );
        assert_eq!(projected.get("hold"), None);
        // Non-object sources and a missing reason are dropped as well.
        let mut scalar = snapshot();
        apply(&mut scalar, Some(&json!("provider-restart")), false, true);
        assert_eq!(scalar.get("hold"), None);
        let mut missing = snapshot();
        apply(
            &mut missing,
            Some(&json!({"provider": "opencode"})),
            false,
            true,
        );
        assert_eq!(missing.get("hold"), None);
    }

    #[test]
    fn sending_without_provider_removes_the_hold() {
        let mut projected = json!({
            "agentId": "a1",
            "deliveries": [],
            "hold": {"reason": "provider-restart", "provider": "opencode"},
        });
        apply(
            &mut projected,
            Some(&json!({"reason": "provider-restart"})),
            true,
            false,
        );
        assert_eq!(projected.get("hold"), None);
        // A read keeps the same invalid provider out instead of failing.
        let mut read = snapshot();
        apply(
            &mut read,
            Some(&json!({"reason": "provider-restart", "provider": "NOT A REF"})),
            false,
            true,
        );
        assert_eq!(read.get("hold"), None);
    }

    #[test]
    fn sign_in_enters_only_when_the_flag_serves_it() {
        let source = json!({"reason": "sign-in", "provider": "claude"});
        let mut served = snapshot();
        apply(&mut served, Some(&source), false, true);
        assert_eq!(
            served["hold"],
            json!({"reason": "sign-in", "provider": "claude"})
        );
        let mut unserved = snapshot();
        apply(&mut unserved, Some(&source), false, false);
        assert_eq!(unserved.get("hold"), None);
        // `provider-restart` stays valid without the sign-in capability.
        let mut restart = snapshot();
        apply(
            &mut restart,
            Some(&json!({"reason": "provider-restart", "provider": "claude"})),
            false,
            false,
        );
        assert_eq!(restart["hold"]["reason"], "provider-restart");
    }

    #[test]
    fn snapshots_without_deliveries_or_source_are_untouched() {
        let mut receipt = json!({"messageId": "m1", "deliveries": [{"id": "d1"}]});
        apply(
            &mut receipt,
            Some(&json!({"reason": "provider-restart", "provider": "opencode"})),
            true,
            false,
        );
        assert_eq!(receipt["hold"]["provider"], "opencode");
        let mut no_deliveries = json!({"status": "queued"});
        apply(
            &mut no_deliveries,
            Some(&json!({"reason": "provider-restart", "provider": "opencode"})),
            false,
            true,
        );
        assert_eq!(no_deliveries.get("hold"), None);
        let mut bare = snapshot();
        bare.as_object_mut().unwrap().insert(
            "hold".to_string(),
            json!({"reason": "provider-restart", "provider": "opencode"}),
        );
        apply(&mut bare, None, false, true);
        assert_eq!(bare["hold"]["reason"], "provider-restart");
    }
}
