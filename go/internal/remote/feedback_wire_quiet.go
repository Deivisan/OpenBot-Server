package remote

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// FeedbackWireProjectTurnEventForPeer is the per-peer turn-event
// fan-out adapter for the feedback_memories lane (L2): it composes
// the quiet-turn projector (teamapi.FeedbackMemoriesProjectQuietTurnForPeer)
// with the pre-existing user-answer projector
// (turns.PromptsExtProjectTurnEventForPeer) behind the exact
// signature EmitMapForPeers expects.
//
// Order — quiet first, user-answer second — mirrors the Bun
// broadcast at the fork pin (src/main/team-api-server.ts):
//
//	2359: event.type === "turn-completed" && event.quiet &&
//	      connection.capabilities.has(QUIET_TURN_CAPABILITY)
//	        → {type:"quiet-turn-completed", ...}   // first ternary arm
//	2394: event.type === "turn-completed" && event.answersUser &&
//	      !event.quiet && connection.capabilities.has(USER_ANSWER_TURN_CAPABILITY)
//	        → {type:"user-answer-turn-completed", ...}
//
// The two arms are mutually exclusive by construction (the second
// requires !quiet), so quiet-first is also the only safe order in
// Go: nil from the quiet projector (peer without quiet-turn-v1, or
// a quiet completion missing identity fields) is a TERMINAL drop
// and must never fall through to the user-answer projector, whose
// passthrough would leak the original turn-completed{quiet:true}
// to a peer that must not see it (today's EmitTurnEvent drops quiet
// for every peer; the drop preserves that for incapable peers).
// A projected quiet-turn-completed then passes the user-answer
// projector untouched (its gate needs type turn-completed).
//
// Fallback passthrough: every payload neither projector claims —
// non-turn-completed types, loud completions without answersUser,
// answersUser completions for peers without user-answer-turn-v1 —
// reaches the peer unchanged, exactly as today's
// PromptsExtProjectTurnEventForPeer behaved alone. A nil payload
// projects to nil (drop).
//
// The compositor lives here, not in teamapi, because turns imports
// teamapi (prompts_ext.go): teamapi importing turns would be a
// cycle, while remote already imports both. Coordinator wiring
// (events.go EmitTurnEvent) is documented in
// docs/lanes/feedback_wire.md; nothing is announced by this file.
func FeedbackWireProjectTurnEventForPeer(payload map[string]any, peer teamapi.PeerContext) map[string]any {
	if payload == nil {
		return nil
	}
	projected := teamapi.FeedbackMemoriesProjectQuietTurnForPeer(payload, peer)
	if projected == nil {
		return nil
	}
	return turns.PromptsExtProjectTurnEventForPeer(projected, peer)
}
