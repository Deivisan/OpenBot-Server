// Pending-prompt detail/multi-select wire (lane prompts_final):
// projects the questions acp.PromptsFinalParseQuestions derives from
// a held request's RawInput (see acp/prompts_final_pending.go for the
// producer evidence) onto the pending-prompt wire shapes, per peer,
// and gates the prompt-detail-v1 / prompt-multi-select-v1
// announcement behind the coordinator actually wiring the projector.
//
// Where this sits in the existing stack (none of it edited here):
//
//   - acp.PendingRequest already stores toolCall.rawInput; the new
//     acp parser (PromptsFinalPrimary) reads the ask_user /
//     elicitation question shape out of it. No producer is
//     fabricated: a hold whose rawInput carries no question shape
//     parses to nothing and the wire is byte-identical to today
//     (WirePendingPrompt: multiSelect:false, no detail).
//   - WirePendingPrompt (pending_inputs.go) stays the stripped base
//     projection. PromptsFinalWirePendingPromptForPeer layers the
//     parsed detail/multiSelect onto its single question for peers
//     that claimed the matching capability — the same source→
//     projected copy the Bun transformers do (prompt-detail-v1.ts
//     addPromptQuestionDetails; prompt-multi-select-v1.ts
//     withQuestionsMultiSelect: only multiSelect:true is copied).
//   - For encode points that already hold a source tree, the conv2 /
//     prompts2 pure projectors remain the mechanism
//     (PromptsExtWithPromptProjectionsForPeer and friends).
//     PromptsFinalPromptSource builds the source record those
//     projectors key on (prompt prefix = requestId/agentId/threadId/
//     turnId + question id), so the coordinator can feed the parsed
//     questions through them instead of this direct wire helper.
//   - Conversation surfaces (persisted questionPrompt messages) keep
//     using the conv2 projectors over the stored source; this lane
//     does not add detail/multiSelect to that producer — the turns
//     ui-block fallback questions still never set them (documented
//     in docs/lanes/prompts_final.md).
//
// Announce policy: WithPromptsFinalCapabilities announces each of
// prompt-detail-v1 / prompt-multi-select-v1 only when its deps flag
// confirms the coordinator wired the matching projector at the
// pending encode points (list route + prompt event). Until then the
// manifest entries exist unannounced, exactly like the prompts2
// attach that ensures them.
package teamapi

import (
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// PromptsFinalPromptDetailCapability is prompt-detail-v1
// (prompt-detail-v1.ts TEAM_PROMPT_DETAIL_CAPABILITY).
const PromptsFinalPromptDetailCapability = ConvExtPromptDetailCapability

// PromptsFinalPromptMultiSelectCapability is prompt-multi-select-v1
// (prompt-multi-select-v1.ts TEAM_PROMPT_MULTI_SELECT_CAPABILITY).
const PromptsFinalPromptMultiSelectCapability = ConvExtPromptMultiSelectCapability

// PromptsFinalPromptSource builds the source prompt record the
// detail/multi-select projectors (conv_ext.go, prompts_ext.go) copy
// from: {requestId, agentId, threadId, turnId, questions:[{id,
// detail?, multiSelect?}]}. The question id is remapped to the
// hold's wire question id (hold.QuestionID, the id WirePendingPrompt
// emits) because a pending hold projects exactly one question and
// the detail transformer keys on that id; multiSelect is index
// aligned. The second return reports whether the hold's rawInput
// parsed to any question at all (the producer half); a hold without
// a question shape yields (nil, false) — nothing is invented.
func PromptsFinalPromptSource(hold *acp.PendingRequest) (map[string]any, bool) {
	if hold == nil {
		return nil, false
	}
	primary, ok := hold.PromptsFinalPrimary()
	if !ok {
		return nil, false
	}
	questionID := hold.QuestionID
	if questionID == "" {
		questionID = primary.ID
	}
	question := map[string]any{"id": questionID}
	if detail, valid := promptsFinalValidDetail(primary); valid {
		question["detail"] = detail
	}
	if primary.MultiSelect {
		question["multiSelect"] = true
	}
	source := map[string]any{
		"agentId":   hold.AgentID,
		"threadId":  hold.ThreadID,
		"turnId":    hold.TurnID,
		"questions": []any{question},
	}
	if len(hold.ID) > 0 {
		var requestID any
		if err := json.Unmarshal(hold.ID, &requestID); err == nil && requestID != nil {
			source["requestId"] = requestID
		}
	}
	return source, true
}

// promptsFinalValidDetail re-checks a parsed detail against the
// prompt-detail-v1 bound (non-empty, <= 2000 UTF-16 units) — the
// parser already slices to it, so this is the belt-and-suspenders
// gate the detail transformer itself uses (convExtPromptDetailValid).
func promptsFinalValidDetail(question acp.PromptsFinalQuestion) (string, bool) {
	if question.Detail == nil {
		return "", false
	}
	return convExtPromptDetailValid(*question.Detail)
}

// PromptsFinalWirePendingPromptForPeer renders one question hold the
// way the pending-prompts list and the prompt event carry it, for
// one peer: WirePendingPrompt's stripped shape, plus the parsed
// detail when the peer claimed prompt-detail-v1 and the hold's
// rawInput carried a valid one, plus multiSelect:true when the peer
// claimed prompt-multi-select-v1 and the parsed question is
// multi-select (everyone else keeps the stripped false/absent — the
// legacy projected shape). A nil hold yields nil; a hold with no
// parsed question yields the untouched WirePendingPrompt output for
// every peer.
func PromptsFinalWirePendingPromptForPeer(hold *acp.PendingRequest, peer PeerContext) map[string]any {
	if hold == nil {
		return nil
	}
	wire := WirePendingPrompt(hold)
	primary, ok := hold.PromptsFinalPrimary()
	if !ok {
		return wire
	}
	questions, ok := wire["questions"].([]map[string]any)
	if !ok || len(questions) == 0 {
		return wire
	}
	question := questions[0]
	if PromptsExtPeerHasCapability(peer, PromptsFinalPromptDetailCapability) {
		if detail, valid := promptsFinalValidDetail(primary); valid {
			question["detail"] = detail
		}
	}
	if PromptsExtPeerHasCapability(peer, PromptsFinalPromptMultiSelectCapability) && primary.MultiSelect {
		question["multiSelect"] = true
	}
	return wire
}

// PromptsFinalProjectPendingPromptEventForPeer returns the
// EmitMapForPeers projector for the prompt event of one hold (the
// daemon's emitPendingInput fan-out): the payload is expected in
// the stripped WirePendingPrompt shape with type "prompt" (the
// coordinator builds it once, then projects per peer). A peer that
// claimed prompt-detail-v1 gains the parsed detail; a peer that
// claimed prompt-multi-select-v1 gains multiSelect:true when the
// parsed question is multi-select. Peers without the capabilities
// get the normalized stripped question (no detail key,
// multiSelect:false) even if the payload arrived carrying them.
// The input payload is never mutated (the projector copies the
// payload record, the questions slice and the first question); a
// nil payload stays nil and a payload without a questions array
// passes through untouched.
func PromptsFinalProjectPendingPromptEventForPeer(hold *acp.PendingRequest) func(map[string]any, PeerContext) map[string]any {
	return func(payload map[string]any, peer PeerContext) map[string]any {
		if payload == nil {
			return nil
		}
		rawQuestions, ok := payload["questions"].([]any)
		if !ok || len(rawQuestions) == 0 {
			return payload
		}
		first, ok := rawQuestions[0].(map[string]any)
		if !ok {
			return payload
		}
		out := make(map[string]any, len(payload))
		for key, value := range payload {
			out[key] = value
		}
		questions := make([]any, len(rawQuestions))
		copy(questions, rawQuestions)
		question := make(map[string]any, len(first)+1)
		for key, value := range first {
			question[key] = value
		}
		questions[0] = question
		out["questions"] = questions

		delete(question, "detail")
		question["multiSelect"] = false
		if hold == nil {
			return out
		}
		primary, parsed := hold.PromptsFinalPrimary()
		if !parsed {
			return out
		}
		if PromptsExtPeerHasCapability(peer, PromptsFinalPromptDetailCapability) {
			if detail, valid := promptsFinalValidDetail(primary); valid {
				question["detail"] = detail
			}
		}
		if PromptsExtPeerHasCapability(peer, PromptsFinalPromptMultiSelectCapability) && primary.MultiSelect {
			question["multiSelect"] = true
		}
		return out
	}
}

// PromptsFinalDeps is the attach surface for
// WithPromptsFinalCapabilities. Each flag must be true only when the
// coordinator wired the matching per-peer projector at the pending
// encode points (prompts_final_pending.go's helpers at the list
// route and the prompt event fan-out); they are the producer half
// that makes the announcements true.
type PromptsFinalDeps struct {
	DetailProjector      bool
	MultiSelectProjector bool
}

// WithPromptsFinalCapabilities ensures the prompt-detail-v1 and
// prompt-multi-select-v1 manifest entries and announces each one
// whose projector the coordinator confirmed wired. It announces
// nothing else (reasoning-efforts-v1 stays with
// WithContextPromptCapabilities). Ensuring is idempotent and merges
// with the conv2/prompts2 attaches in any order. It returns the
// capability names this call announced (for the daemon log); a
// capability already announced by an earlier call is reported
// again, matching the context_prompts precedent.
func (r *Router) WithPromptsFinalCapabilities(deps PromptsFinalDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range []string{
		PromptsFinalPromptDetailCapability,
		PromptsFinalPromptMultiSelectCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	announced := []string{}
	if deps.DetailProjector {
		r.setAnnouncedLocked(PromptsFinalPromptDetailCapability)
		announced = append(announced, PromptsFinalPromptDetailCapability)
	}
	if deps.MultiSelectProjector {
		r.setAnnouncedLocked(PromptsFinalPromptMultiSelectCapability)
		announced = append(announced, PromptsFinalPromptMultiSelectCapability)
	}
	return announced
}
