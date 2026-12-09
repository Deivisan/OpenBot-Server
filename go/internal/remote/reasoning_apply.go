package remote

import "github.com/Deivisan/OpenBot-Server/go/internal/teamapi"

// Reasoning-efforts encode points for agent events (lane
// reasoning_apply): the remote-side compositors that put the
// teamapi.ReasoningApply wrapper behind the EmitMapForPeers
// projector signature.
//
// The HTTP encode point (Result.Body in DispatchQuery) lives in
// teamapi (applyReasoningApplyResult); this file owns the event
// fan-out side, because the turn-event chain already composes
// projectors here (FeedbackWireProjectTurnEventForPeer) and
// teamapi cannot import turns (cycle) while remote imports both.
//
// The compositor lives here, not in teamapi, for the same reason
// as feedback_wire_quiet.go. Nothing in this file announces
// anything: the coordinator wires these projectors and flips the
// daemon announcement (WithReasoningApply / LegacyReasoningProjector)
// in the same commit — see docs/lanes/reasoning_apply.md. Applying
// the projection before the announcement is wire-safe (capable
// peers keep the new-form values, incapable peers get the legacy
// enum they already understand); announcing before wiring is not.

// ReasoningApplyComposeProjector wraps an inner per-peer projector
// with the reasoning legacy projection: the inner projector runs
// first (its nil — a terminal drop, e.g. a quiet turn for a peer
// without the capability — stays nil and never falls through to
// the reasoning step), then apply projects the surviving payload
// for the peer. A nil payload projects to nil. A nil inner means
// "reasoning only". The signature is exactly what EmitMapForPeers
// expects, so the factory result can be passed directly.
func ReasoningApplyComposeProjector(apply teamapi.ReasoningApply, inner func(map[string]any, teamapi.PeerContext) map[string]any) func(map[string]any, teamapi.PeerContext) map[string]any {
	return func(payload map[string]any, peer teamapi.PeerContext) map[string]any {
		if payload == nil {
			return nil
		}
		projected := payload
		if inner != nil {
			projected = inner(payload, peer)
			if projected == nil {
				return nil
			}
		}
		return apply.ProjectEventMap(projected, peer)
	}
}

// ReasoningApplyProjectTurnEventForPeer is the EmitTurnEvent
// projector with reasoning applied: the feedback-wire chain
// (quiet-turn drop + user-answer projection) first, then the
// enabled ReasoningApply wrapper. It is the one-line swap for
// FeedbackWireProjectTurnEventForPeer in EmitTurnEvent, to be
// wired by the coordinator in the same commit that announces
// reasoning-efforts-v1; turn events carry no effort fields today,
// so the reasoning step is identity on today's payloads and
// future-proof for agent-carrying events on this channel.
func ReasoningApplyProjectTurnEventForPeer(payload map[string]any, peer teamapi.PeerContext) map[string]any {
	if payload == nil {
		return nil
	}
	projected := FeedbackWireProjectTurnEventForPeer(payload, peer)
	if projected == nil {
		return nil
	}
	return teamapi.NewReasoningApply(true).ProjectEventMap(projected, peer)
}
