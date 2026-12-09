// Context/prompt capability decisions (lane context_prompts): the
// ACP-seam audit for context-compact-v1, context-reset-v1,
// prompt-detail-v1, prompt-multi-select-v1, user-answer-turn-v1,
// reasoning-efforts-v1, context-usage-v1 and openbot-credits-events-v1,
// the pure legacy reasoning-effort projection, and the
// WithContextPromptCapabilities attach that announces only what has a
// real producer today.
//
// ACP seam audit (Go client, internal/acp):
//
//   - Compaction: there is no compaction method on acp.Client.
//     ResetSession (client.go:750) only clears the local session id
//     so the next prompt starts fresh; SetConfigOption
//     (session/set_config_option, client.go:720) exists, but the
//     turn driver spawns one ephemeral ACP client per turn
//     (daemon.go NewClient) and the long-lived client never runs
//     turns, so no (agent, thread) has a live provider session to
//     compact or rotate between turns. In Bun, opencode compaction
//     is a handoff rotation over a long-lived client
//     (context-compaction.ts #rotate -> rotateSession;
//     acp-flavor-opencode.ts contextCompaction: "handoff"), which
//     this host cannot reproduce until a lane gives it long-lived
//     per-agent sessions. Token usage is likewise never reported:
//     acp.Client parses no usage/token fields from session/update.
//   - Prompt detail / multi-select: acp.PendingRequest parses only
//     toolCall {kind, title, rawInput, locations} and options
//     {optionId, name, kind} (pending.go registerPending), and
//     promptReply answers with the first selected label only. The
//     Bun producers are the ask_user tool fields detail/multiSelect
//     (openbot-tools.ts:752,768) normalized by agent/prompts.ts
//     (promptQuestionDetail:148-150, multiSelect:168,
//     elicitationFieldQuestions:192-218). This host's turns ui-block
//     producer never sets AgentPromptQuestion.Detail/MultiSelect
//     (the wire type carries them, uiblocks.go:370,373, but no
//     producer populates them), and WirePendingPrompt hardcodes
//     multiSelect:false with detail omitted (pending_inputs.go:294).
//   - Reasoning efforts: the ACP thought_level config option is
//     filtered out of the session-settings surface (settings.go
//     isEffortOption); effort lives host-side in the agent runtime
//     (reasoningEffort fields validated against the full
//     AgentReasoningEfforts enum, agent_settings2.go:87). The host
//     therefore already produces the new values (none, minimal,
//     ultra) on agent payloads; what it lacks is the per-peer legacy
//     projection for peers that did not claim reasoning-efforts-v1
//     (Bun withLegacyReasoningEfforts, reasoning-efforts-v1.ts:20).
//   - User-answer turns: the per-peer projector exists
//     (turns/prompts_ext.go PromptsExtProjectTurnEventForPeer) and
//     turns.Event carries AnswersUser/Origin, but the daemon fan-out
//     (remote Glue.EmitTurnEvent -> EmitMap) does not apply it and
//     WithPromptsExt is never called by the daemon, so the dedicated
//     event never fires today.
//   - Context usage / openbot credits: the usage lane's Emitter is
//     wired in the daemon (Snapshot + Sink only); with no
//     ContextStatesFunc producer (the ACP driver reports no token
//     counts) and no credits producer, Poll stays silent on both
//     halves. Their announcement stays with the usage lane.
//
// Per-capability decisions (announce only with route/projection +
// real producer + hermetic test; inventory §usage/credits and
// §misc/context at the pin):
//
//   - reasoning-efforts-v1: ANNOUNCED by WithContextPromptCapabilities
//     only when deps.LegacyReasoningProjector confirms the
//     coordinator applies ContextPromptsWithLegacyReasoningEfforts-
//     ForPeer at the per-peer encode points (agent payloads carrying
//     reasoningEffort/defaultReasoningEffort/supportedReasoning-
//     Efforts). The producer half shipped here is the exact legacy
//     port below plus the enum the routes already validate/emit.
//   - context-compact-v1 / context-reset-v1: NOT announced here. The
//     routes and the Bun reserve/refusal adapter already exist
//     (conv_ext.go, prompts_ext.go PromptsExtContextOps over the
//     PromptsExtSessionPort seam, unannounced while unwired in the
//     daemon); activation needs a long-lived per-(agent,thread)
//     session registry whose port performs Bun's handoff rotation
//     (CompactSession) / session drop (ResetSession), then the
//     coordinator passes NewPromptsExtContextOps(port) into
//     WithConvExt, which owns these two announcements.
//   - prompt-detail-v1 / prompt-multi-select-v1: NOT announced. The
//     pure transformers and the combined per-peer projector exist
//     (conv_ext.go, prompts_ext.go PromptsExtWithPromptProjections*)
//     but no producer carries detail/multiSelect (see the audit
//     above). Activation: acp.PendingRequest (or the host tool path)
//     parses both fields, the turns producer populates them,
//     WirePendingPrompt projects them, promptReply accepts multiple
//     labels, and the coordinator applies the projector at the
//     encode points prompts_ext.go lists.
//   - user-answer-turn-v1: NOT announced here. WithPromptsExt owns
//     the announcement; it flips only when the coordinator wires
//     turns.PromptsExtProjectTurnEventForPeer into the daemon
//     fan-out (remote Glue.EmitTurnEvent via EmitMapForPeers) and
//     passes UserAnswerTurnProjector: true.
//   - context-usage-v1 / openbot-credits-events-v1: NOT announced
//     here; the usage lane owns both (projections in usage_ext.go,
//     emitter in internal/usage/context_usage.go). Activation:
//     turn-driver context accounting feeds the emitter's
//     ContextStatesFunc + a real runtime-snapshot base, and a real
//     credits producer calls EmitOpenBotCreditsChanged.
//
// This attach ensures the eight manifest entries idempotently (so
// the family decision is recorded in one place regardless of attach
// order) and announces reasoning-efforts-v1 alone, behind its gate.
package teamapi

import (
	"encoding/json"
	"slices"
)

// ContextPromptsReasoningEffortsCapability is reasoning-efforts-v1
// (reasoning-efforts-v1.ts: TEAM_REASONING_EFFORTS_CAPABILITY): a peer
// claiming it understands the full effort enum (none..ultra); peers
// without it receive the legacy projection below.
const ContextPromptsReasoningEffortsCapability = "reasoning-efforts-v1"

// ContextPromptsTeamReasoningEfforts returns TEAM_REASONING_EFFORTS
// (reasoning-efforts-v1.ts:5-14), the full enum in wire order. It is a
// defensive copy of AgentReasoningEfforts (agent_settings2.go), so
// callers may mutate the result without touching the shared table.
func ContextPromptsTeamReasoningEfforts() []string {
	return slices.Clone(AgentReasoningEfforts)
}

// ContextPromptsLegacyReasoningEffort maps one effort to the legacy
// five-value enum (legacyReasoningEffort, ipc-agent-identity.ts:21-24):
// none and minimal collapse to low, ultra collapses to max, every
// legacy value (and any unknown string, defensively) passes through.
func ContextPromptsLegacyReasoningEffort(effort string) string {
	switch effort {
	case "none", "minimal":
		return "low"
	case "ultra":
		return "max"
	default:
		return effort
	}
}

// contextPromptsEffortFields is EFFORT_FIELDS (reasoning-efforts-v1.ts):
// the payload keys whose values are reasoning efforts.
var contextPromptsEffortFields = map[string]bool{
	"reasoningEffort":           true,
	"defaultReasoningEffort":    true,
	"supportedReasoningEfforts": true,
}

// contextPromptsHasNewReasoningEffort is hasNewReasoningEffort: does
// the subtree rooted at value (under key) carry any effort field with
// a value that is a current effort but not its own legacy form?
func contextPromptsHasNewReasoningEffort(value any, key string) bool {
	if contextPromptsEffortFields[key] {
		levels, isList := value.([]any)
		if !isList {
			levels = []any{value}
		}
		for _, level := range levels {
			text, ok := level.(string)
			if ok && IsAgentReasoningEffort(text) &&
				ContextPromptsLegacyReasoningEffort(text) != text {
				return true
			}
		}
		return false
	}
	switch node := value.(type) {
	case []any:
		for _, item := range node {
			if contextPromptsHasNewReasoningEffort(item, "") {
				return true
			}
		}
	case map[string]any:
		for field, child := range node {
			if contextPromptsHasNewReasoningEffort(child, field) {
				return true
			}
		}
	}
	return false
}

// contextPromptsLegacyEfforts is legacyEfforts: the recursive rewrite.
// Arrays under supportedReasoningEfforts map each effort and dedupe
// preserving first occurrence; strings under reasoningEffort /
// defaultReasoningEffort map; records recurse per field; everything
// else (including arrays under other keys, whose items lose the key)
// passes through. The input tree is never mutated: records and arrays
// are rebuilt.
func contextPromptsLegacyEfforts(value any, key string) any {
	switch node := value.(type) {
	case []any:
		if key == "supportedReasoningEfforts" {
			levels := make([]any, 0, len(node))
			seen := make(map[string]struct{}, len(node))
			for _, item := range node {
				mapped := item
				if text, ok := item.(string); ok && IsAgentReasoningEffort(text) {
					mapped = ContextPromptsLegacyReasoningEffort(text)
				}
				encoded, err := json.Marshal(mapped)
				if err != nil {
					encoded = []byte("?")
				}
				marker := string(encoded)
				if _, dup := seen[marker]; dup {
					continue
				}
				seen[marker] = struct{}{}
				levels = append(levels, mapped)
			}
			return levels
		}
		out := make([]any, len(node))
		for i, item := range node {
			out[i] = contextPromptsLegacyEfforts(item, "")
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(node))
		for field, child := range node {
			out[field] = contextPromptsLegacyEfforts(child, field)
		}
		return out
	case string:
		if (key == "reasoningEffort" || key == "defaultReasoningEffort") &&
			IsAgentReasoningEffort(node) {
			return ContextPromptsLegacyReasoningEffort(node)
		}
		return node
	default:
		return value
	}
}

// ContextPromptsWithLegacyReasoningEfforts is withLegacyReasoningEfforts
// (reasoning-efforts-v1.ts:20-24): value is a decoded JSON tree. When
// the tree carries no new-form effort value it is returned untouched
// (same value); otherwise it round-trips through JSON (the TS copy)
// and every effort field is rewritten to its legacy form, so peers
// pinned to the legacy enum never see none/minimal/ultra. A value
// that cannot round-trip (non-JSON input) is returned untouched —
// encoding failures belong to the caller's marshal step, not here.
func ContextPromptsWithLegacyReasoningEfforts(value any) any {
	if !contextPromptsHasNewReasoningEffort(value, "") {
		return value
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return value
	}
	return contextPromptsLegacyEfforts(decoded, "")
}

// ContextPromptsWithLegacyReasoningEffortsForPeer applies the legacy
// projection for one peer: a peer that claimed reasoning-efforts-v1
// gets the value untouched; every other peer gets
// ContextPromptsWithLegacyReasoningEfforts. This is the per-peer
// encode hook for payloads carrying reasoningEffort,
// defaultReasoningEffort or supportedReasoningEfforts.
func ContextPromptsWithLegacyReasoningEffortsForPeer(value any, peer PeerContext) any {
	if PromptsExtPeerHasCapability(peer, ContextPromptsReasoningEffortsCapability) {
		return value
	}
	return ContextPromptsWithLegacyReasoningEfforts(value)
}

// ContextPromptsDeps is the attach surface for
// WithContextPromptCapabilities.
//
// LegacyReasoningProjector must be true only when the coordinator
// applies ContextPromptsWithLegacyReasoningEffortsForPeer at the
// per-peer encode points (agent reads/runtime payloads/model
// listings carrying effort fields); it is the producer half that
// makes the reasoning-efforts-v1 announcement true. It never gates
// the other seven family capabilities: their announcements stay with
// their owning attaches (WithConvExt, WithPromptsExt, the usage
// lane) and their own producer conditions, documented in the file
// header.
type ContextPromptsDeps struct {
	LegacyReasoningProjector bool
}

// WithContextPromptCapabilities ensures the manifest entries of the
// eight context/prompt capabilities this lane audited and announces
// reasoning-efforts-v1 when deps.LegacyReasoningProjector confirms
// the legacy projection is wired at the encode points. The other
// seven entries are ensured unannounced — their producers do not
// exist yet (see the file header for each activation condition) and
// their announcements belong to WithConvExt (context-compact-v1,
// context-reset-v1), WithPromptsExt (user-answer-turn-v1) and the
// usage lane (context-usage-v1, openbot-credits-events-v1). Ensuring
// is idempotent and merges with those attaches in any order. It
// returns the capability names this call announced (for the daemon
// log); a capability already announced by an earlier call is
// reported again, matching the usage-ext precedent.
func (r *Router) WithContextPromptCapabilities(deps ContextPromptsDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range []string{
		ConvExtContextCompactCapability,
		ConvExtContextResetCapability,
		ConvExtPromptDetailCapability,
		ConvExtPromptMultiSelectCapability,
		ConvExtUserAnswerTurnCapability,
		ContextPromptsReasoningEffortsCapability,
		ContextUsageCapability,
		OpenBotCreditsEventsCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	announced := []string{}
	if deps.LegacyReasoningProjector {
		r.setAnnouncedLocked(ContextPromptsReasoningEffortsCapability)
		announced = append(announced, ContextPromptsReasoningEffortsCapability)
	}
	return announced
}
