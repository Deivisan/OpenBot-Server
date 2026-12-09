// User-answer turn emitter (lane prompts2): the per-peer projection
// that turns a driver turn-completed event carrying answersUser into
// the dedicated user-answer-turn-completed event for peers that
// claimed user-answer-turn-v1 — the Bun broadcast rule of
// team-api-server.ts:2394-2406 at the fork pin 5221b9a222:
//
//	if event.type === "turn-completed" && event.answersUser &&
//	    !event.quiet && connection.capabilities.has(USER_ANSWER_TURN_CAPABILITY)
//	  optional = { type: "user-answer-turn-completed", agentId,
//	    threadId, turnId, status }
//
// The classification half — computing answersUser from the deliveries
// (completed, first delivery from an agent, no teammate awaited, the
// reply chain leads back to a user request; Bun #answersUser,
// turn-lifecycle.ts:1085-1092) — rides Event.AnswersUser, which the
// driver already emits on turn-completed (with Origin) whenever a
// caller marks the run; no production caller marks it yet because the
// teammate machinery that would compute it does not exist in this
// host. The producer shipped here is therefore the emitter seam: the
// projector below, applied per peer at fan-out, plus the Event-shaped
// builder for direct callers. Announcing (teamapi.WithPromptsExt) is
// gated on this projector being wired into the fan-out by the
// coordinator — see docs/lanes/prompts2.md.
package turns

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// PromptsExtUserAnswerTurnCapability is user-answer-turn-v1, the
// capability a peer must claim to receive the dedicated event.
const PromptsExtUserAnswerTurnCapability = teamapi.ConvExtUserAnswerTurnCapability

// PromptsExtUserAnswerTurnMap renders the user-answer-turn-completed
// wire event for one driver Event, or false when the event is not a
// non-quiet answersUser turn-completed. Identity fields must all be
// present (the contract event carries agentId/threadId/turnId/status
// as strings); the shape is exactly the Bun replacement — no botId,
// no origin/answersUser fields (user-answer-turn-v1.ts:5-11).
func PromptsExtUserAnswerTurnMap(ev Event) (map[string]any, bool) {
	if ev.Type != "turn-completed" || !ev.AnswersUser || ev.Quiet {
		return nil, false
	}
	if ev.AgentID == "" || ev.ThreadID == "" || ev.TurnID == "" || ev.Status == "" {
		return nil, false
	}
	return map[string]any{
		"type":     "user-answer-turn-completed",
		"agentId":  ev.AgentID,
		"threadId": ev.ThreadID,
		"turnId":   ev.TurnID,
		"status":   ev.Status,
	}, true
}

// PromptsExtProjectTurnEventForPeer projects one wire event payload
// for one peer (the remote.Glue EmitMapForPeers project signature):
// a turn-completed payload with answersUser:true, not quiet, for a
// peer that claimed user-answer-turn-v1 becomes the dedicated
// user-answer-turn-completed event; every other payload — other
// types, quiet runs, unmarked turns, peers without the capability,
// malformed identity fields — passes through untouched. The gate is
// teamapi.ConvExtShouldEmitUserAnswerTurn (the conv2 pure producer),
// so the wire predicate lives in exactly one place.
func PromptsExtProjectTurnEventForPeer(payload map[string]any, peer teamapi.PeerContext) map[string]any {
	if payload == nil {
		return payload
	}
	if !teamapi.ConvExtShouldEmitUserAnswerTurn(payload, teamapi.PromptsExtPeerHasCapability(peer, PromptsExtUserAnswerTurnCapability)) {
		return payload
	}
	agentID, ok1 := payload["agentId"].(string)
	threadID, ok2 := payload["threadId"].(string)
	turnID, ok3 := payload["turnId"].(string)
	status, ok4 := payload["status"].(string)
	if !ok1 || !ok2 || !ok3 || !ok4 || agentID == "" || threadID == "" || turnID == "" || status == "" {
		return payload
	}
	return map[string]any{
		"type":     "user-answer-turn-completed",
		"agentId":  agentID,
		"threadId": threadID,
		"turnId":   turnID,
		"status":   status,
	}
}
