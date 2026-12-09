package teamapi

import (
	"encoding/json"
)

// Quiet-turn per-peer projection (quiet-turn-v1): the emitter half
// of agent_quiet_turn.go (which owns the event type, constructor
// and decoder). Bun's broadcast (src/main/team-api-server.ts,
// team-api-server at the pin) maps a quiet completion onto the
// dedicated event for capable peers:
//
//	event.type === "turn-completed" && event.quiet &&
//	peer.capabilities.has(QUIET_TURN_CAPABILITY)
//	  → {type:"quiet-turn-completed", agentId, threadId, turnId,
//	     status, origin?}        (origin only when the event has one)
//
// The Go turn driver already ends every quiet run with a
// turn-completed event carrying quiet:true (turns.Event.Map), and
// remote.Glue.EmitTurnEvent currently drops quiet events for every
// peer. FeedbackMemoriesProjectQuietTurnForPeer is shaped for
// EmitMapForPeers (payload in, projected payload or nil-drop out):
//
//   - quiet turn-completed + peer claimed quiet-turn-v1 → the
//     quiet-turn-completed wire map (built through
//     NewQuietTurnCompleted, so an origin outside the codec enum
//     is omitted exactly like the Bun constructor);
//   - quiet turn-completed + peer without the capability → nil
//     (drop: preserves today's behavior for those peers);
//   - anything else → the payload unchanged.
//
// A quiet completion missing agentId/threadId/turnId/status (or
// with a non-string one) drops to nil instead of emitting an event
// the pinned decoder (DecodeQuietTurnEvent / quietTurnEvent in
// contracts) would reject — Bun encodes from a typed event where
// the fields always exist, and its encode-failure path drops the
// peer copy too. The capability is deliberately NOT announced by
// WithFeedbackMemoriesCapabilities until the coordinator wires
// this projector into EmitTurnEvent (see the lane report): the
// announcement claims the wire carries the dedicated type, and
// that claim becomes true only with that one line.
func FeedbackMemoriesProjectQuietTurnForPeer(payload map[string]any, peer PeerContext) map[string]any {
	if payload == nil {
		return nil
	}
	eventType, _ := payload["type"].(string)
	if eventType != "turn-completed" {
		return payload
	}
	quiet, _ := payload["quiet"].(bool)
	if !quiet {
		return payload
	}
	if !PromptsExtPeerHasCapability(peer, QuietTurnCapability) {
		return nil
	}
	field := func(key string) (string, bool) {
		value, ok := payload[key].(string)
		return value, ok && value != ""
	}
	agentID, okAgent := field("agentId")
	threadID, okThread := field("threadId")
	turnID, okTurn := field("turnId")
	status, okStatus := field("status")
	if !okAgent || !okThread || !okTurn || !okStatus {
		return nil
	}
	origin, _ := payload["origin"].(string)
	event := NewQuietTurnCompleted(agentID, threadID, turnID, status, origin)
	raw, err := json.Marshal(event)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}
