//! Queue hold projection (`queue-hold-v1` / `queue-hold-sign-in-v1`).
//!
//! Mirrors `withQueueHold` in
//! `packages/contracts/src/team-protocol/queue-hold-v1.ts`. The `hold`
//! field is additive on a delivery snapshot
//! (`{agentId, deliveries, hold?}`) while the agent is paused. Only
//! `provider-restart` (and `sign-in` when that capability is served)
//! survives projection; `provider` is kept only when it is a valid agent
//! provider ref; the sending side drops a hold that carries no provider;
//! an unknown reason is dropped rather than invented.
//!
//! # Hold source
//!
//! The `provider-restart` hold comes from the host itself: the app calls
//! `POST /v1/agents/{id}/providers/restart` when it restarts a provider
//! CLI and `POST /v1/agents/{id}/providers/cancel-restart` when the swap
//! ends. That is the host-side analogue of the Bun host's
//! `providers.isReplacingCli` — this host has no provider-swap lifecycle
//! of its own, so the hold is set and cleared by those routes and lives
//! in memory only (a host restart drops it, like the Bun flag). The
//! snapshot builders in `rpc.rs` call [`apply`] through `queue_snapshot`
//! with the stored hold, and the capability is announced.
//!
//! `sign-in` is not served: in the Bun host it comes from the provider
//! runtime's live status (`ProviderRuntime.signInRequired`: a provider
//! whose `state === "sign-in-required"`), gated on a queued delivery
//! waiting for sign-in (`#heldBy` in `drain-scheduler.ts`). This host
//! runs no provider CLIs and tracks no provider auth state — every
//! provider sign-in flow is an honest 400 (code-login, sign-in relay,
//! MCP OAuth all need a browser) — so there is no producer for the
//! hold. Detecting it needs ACP auth-failure capture from a real
//! device turn (Class A producer work). It is still reached through
//! the `sign_in` flag so the rule is tested ahead of that capability.
//! Agent tasks carry `"hold": null` on this host, so there is no
//! `agentTaskWire`-style masking of a `sign-in` task hold to do either.
//! The capability stays unannounced until a producer exists.

use std::collections::HashMap;

use serde_json::{json, Value};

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

fn is_provider_ref(value: &Value) -> bool {
    value.as_str().is_some_and(is_provider_id)
}

// Provider-restart holds, one per agent, set by the `restart-provider`
// route and cleared by `cancel-provider-restart` (or a host restart).
// In-memory only: the hold is lifecycle state, like the Bun host's
// `providers.isReplacingCli`, not a persisted delivery.
// The hold store lives in `openbot_queue::hold`; the functions are
// re-exported here so the dispatcher keeps using `queue_hold::*`.

/// Records that `agent_id`'s provider `provider` is restarting. The
/// provider was validated by the route; the projection still drops it on
/// read when it is not a valid ref, so a stale value can never surface.
pub use openbot_queue::hold::set_restart;

/// Clears the agent's restart hold, if any. Idempotent: clearing an
/// agent with no hold is a no-op.
pub use openbot_queue::hold::clear;

/// The agent's stored hold source value, if one is set.
pub use openbot_queue::hold::current;

/// The projected hold for one source value (`v1Hold` in the contract).
///
/// `sending` is part of `v1Hold`'s signature: the contract answers null
/// there and throws on the read side when a known reason has no valid
/// provider. A host never fails a read over a stale field, so both collapse
/// to "no hold" and this helper does not branch on it.
pub use openbot_queue::hold::project;

/// Projects `source_hold` (`hold` from the source snapshot) onto a delivery
/// snapshot, mutating it in place. Snapshots without a `deliveries` array
/// and sources without a hold are left untouched, exactly like
/// `withQueueHold`; otherwise the projected hold is inserted, or removed
/// when the source does not project to one.
pub use openbot_queue::hold::apply;

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_queue::hold::{apply, clear, current, set_restart};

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

    #[test]
    fn provider_ids_follow_the_wire_pattern() {
        assert!(is_provider_id("opencode"));
        assert!(is_provider_id("my-cli"));
        assert!(is_provider_id("a"));
        assert!(is_provider_id(&"a".repeat(64)));
        assert!(!is_provider_id(""));
        assert!(!is_provider_id("Opencode"));
        assert!(!is_provider_id("NOT A REF"));
        assert!(!is_provider_id(&"a".repeat(65)));
    }

    #[test]
    fn restart_hold_is_stored_per_agent_and_cleared() {
        let agent = "hold-store-agent";
        let other = "hold-store-other";
        assert_eq!(current(agent), None);
        set_restart(agent, "opencode");
        assert_eq!(
            current(agent),
            Some(json!({"reason": "provider-restart", "provider": "opencode"}))
        );
        // Another agent is untouched.
        assert_eq!(current(other), None);
        set_restart(other, "claude");
        assert_eq!(current(other).as_ref().unwrap()["provider"], "claude");
        // Clearing one leaves the other; clearing twice is a no-op.
        clear(agent);
        assert_eq!(current(agent), None);
        assert_eq!(current(other).as_ref().unwrap()["provider"], "claude");
        clear(other);
        clear(other);
        assert_eq!(current(other), None);
    }
}
