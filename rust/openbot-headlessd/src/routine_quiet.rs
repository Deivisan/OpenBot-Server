//! Quiet routine answers (`routine-quiet-answers-v1`).
//!
//! The contract (`packages/contracts/src/team-protocol/routine-quiet-answers-v1.ts`)
//! carries only the capability name: no routes, no per-routine setting.
//! Whether a run is quiet is decided **per run**, from the run record
//! itself, exactly like the Bun reference host
//! (`src/backend/agent/routine-quiet-runs.ts`, `quietRoutineRun`): a run is
//! quiet when it was scheduled, or when it came from a script or a webhook.
//! A manual run (including a manual test) is not quiet. There is no
//! per-routine `quiet` flag anywhere in the contract, so none is stored.
//!
//! A quiet run still runs its turn and still persists the answer in the
//! thread; what changes is the wire behaviour: no live `turn-started`,
//! no streamed `conversation-delta`, no retry card on failure — the only
//! event is one `quiet-turn-completed` (`quiet-turn-v1.ts`, `origin:
//! "routine"`), which the app decodes as a `turn-completed` with
//! `quiet: true`. The run row still records `succeeded`/`failed`, so a
//! failed quiet run stays visible in the routine's run history.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod routine_quiet` in rpc.rs) so the runner can reuse the dispatch
//! helpers (`Ctx`, `RpcError`, ...).

use super::*;

/// Mirrors Bun `quietRoutineRun`: scheduled runs are quiet, and so are
/// runs from a script or a webhook. Anything else (manual, test) is not.
pub(crate) fn run_is_quiet(kind: &str, source: Option<&str>) -> bool {
    kind == "scheduled" || matches!(source, Some("script") | Some("webhook"))
}

/// The `quiet-turn-completed` event for a routine turn
/// (`quiet-turn-v1.ts`): `{type, agentId, threadId, turnId, status,
/// origin: "routine"}`.
pub(crate) fn quiet_turn_completed(
    agent_id: &str,
    thread_id: &str,
    turn_id: &str,
    status: &str,
) -> Value {
    json!({
        "type": "quiet-turn-completed",
        "agentId": agent_id,
        "threadId": thread_id,
        "turnId": turn_id,
        "status": status,
        "origin": "routine",
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn scheduled_runs_are_quiet_whatever_the_source() {
        for source in [None, Some("script"), Some("webhook"), Some("test")] {
            assert!(run_is_quiet("scheduled", source), "{source:?}");
        }
    }

    #[test]
    fn manual_runs_are_quiet_only_from_script_or_webhook() {
        assert!(!run_is_quiet("manual", None));
        assert!(!run_is_quiet("manual", Some("test")));
        assert!(run_is_quiet("manual", Some("script")));
        assert!(run_is_quiet("manual", Some("webhook")));
        assert!(!run_is_quiet("queued", None));
        // A script/webhook source is quiet whatever the kind says.
        assert!(run_is_quiet("", Some("script")));
    }

    #[test]
    fn quiet_turn_completed_matches_the_codec_event() {
        let event = quiet_turn_completed("agent-1", "thread-1", "turn-1", "completed");
        assert_eq!(
            event,
            json!({
                "type": "quiet-turn-completed",
                "agentId": "agent-1",
                "threadId": "thread-1",
                "turnId": "turn-1",
                "status": "completed",
                "origin": "routine",
            })
        );
    }
}
