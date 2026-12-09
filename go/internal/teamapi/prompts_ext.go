// Prompt/context extensions (lane prompts2): the ConvExtContextOps
// adapter the conv2 routes (context-compact-v1 / context-reset-v1) hang
// from, the busy/reserve store and Bun refusals behind it, a combined
// per-peer projector for the prompt-detail-v1 / prompt-multi-select-v1
// side projections, and the gated user-answer-turn-v1 announcement.
//
// Evidence (fork pin 5221b9a222):
//
//   - context-compact-v1.ts / context-reset-v1.ts: POST
//     /v1/agent-context/compact {agentId}, /compact-task {agentId,
//     taskId}, /clear {agentId} -> {}. The Bun routes
//     (route-context-compact.ts:34-36, route-context-reset.ts:28-30) map
//     ContextCompactRefusedError / ContextResetBusyError to 409.
//   - agent-service.ts:5647-5693: compactAgentContext/compactTaskContext
//     refuse busy state with waitBeforeCompactContext, refuse a missing
//     provider session or a failed reserve() with
//     compactContextUnavailable, then run #compaction.request.
//     clearAgentContext (5541-5588) refuses busy with
//     waitBeforeClearContext, appends the reset marker and ends the
//     thread context.
//   - context-compaction.ts:603-688 (ContextCompaction.request): the
//     "request" mode sends thread/compact/start; the "handoff" mode
//     rotates the provider session (#rotate -> rotateSession). The
//     opencode flavor is handoff (acp-flavor-opencode.ts:383,
//     contextCompaction: "handoff"), and rotateProviderSession
//     (agent/thread-lifecycle.ts:1632-1649) retires the active provider
//     session and starts a fresh provider thread on the long-lived ACP
//     client. There is no ACP compact method for opencode:
//     session/compact is the Muse client's own protocol
//     (muse-client.ts:733), not ACP.
//   - prompt-detail-v1.ts:70-81 / prompt-multi-select-v1.ts: the pure
//     transformers live in conv_ext.go (ConvExtWithPromptQuestion-
//     Details, ConvExtWithEventPromptMultiSelect, ...). Their Bun
//     producers are the ask_user tool fields (openbot-tools.ts:752,768)
//     normalized by agent/prompts.ts (promptQuestions:148-170,
//     elicitationFieldQuestions:192-218) onto questionPrompt messages
//     and runtime-snapshot pendingPrompts (compactRuntimeQuestion,
//     runtime-snapshot.ts:25-41). This host's ACP pending registry
//     carries none of it: acp.PendingRequest parses only toolCall +
//     options (pending.go), teamapi.WirePendingPrompt writes
//     multiSelect:false and omits detail (pending_inputs.go:272-299),
//     and teamapi.ConversationMessage has no questionPrompt field.
//   - user-answer-turn-v1.ts:13-36 + team-api-server.ts:2394-2406: a
//     turn-completed event with answersUser, not quiet, reaching a peer
//     that claimed user-answer-turn-v1 is re-emitted as
//     user-answer-turn-completed {agentId, threadId, turnId, status}.
//     The Go carrier exists (turns.Event AnswersUser/Origin, Map() in
//     turns.go; the per-peer projector is turns/prompts_ext.go).
//
// Announce policy (repo invariant: route + real producer + hermetic
// test, never a fabricated producer):
//
//   - context-compact-v1 / context-reset-v1: NOT announced by this lane.
//     The Go ACP client has no compaction method, opencode compaction in
//     the Bun host is session rotation over a long-lived client +
//     activeProviderSession store, and this host runs one ephemeral ACP
//     client per turn (spawned and shut down inside the turn), so there
//     is no live provider session to compact or rotate. This file ships
//     the adapter (PromptsExtContextOps) behind the PromptsExtSessionPort
//     seam with the Bun reserve/refusal semantics; NewPromptsExtContextOps
//     returns nil without a real port, and WithConvExt (conv_ext.go)
//     announces only when a non-nil ops is passed. Activation: a lane
//     that gives the host long-lived per-agent ACP sessions (or verifies
//     a real opencode ACP compaction request) implements the port —
//     CompactSession as provider compaction/rotation, ResetSession as
//     session drop (acp.Client.ResetSession shape) — and the coordinator
//     passes the adapter into WithConvExt.
//   - prompt-detail-v1 / prompt-multi-select-v1: NOT announced. The
//     combined projector below (PromptsExtWithPromptProjections*) is the
//     encode-path hook for when a producer lands; announcing today would
//     claim detail/multiSelect the wire never carries.
//     Activation: acp.PendingRequest (or the host ask_user tool path)
//     carries detail/multiSelect, WirePendingPrompt/ConversationMessage
//     project them, and the coordinator applies the projector at the
//     encode points (pending list, prompt events, conversation page,
//     channel/task reads), then flips the two announcements.
//   - user-answer-turn-v1: announced by WithPromptsExt only when the
//     coordinator confirms the turns projector is wired into the daemon
//     fan-out (deps.UserAnswerTurnProjector). The producer half that
//     already exists is turns.Event (AnswersUser + Origin on
//     turn-completed); the half that does not — computing answersUser
//     from teammate deliveries (Bun #answersUser, turn-lifecycle.ts:
//     1085-1092) — only gates how often the dedicated event fires, never
//     correctness for peers without the capability.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// ErrPromptsExtSessionUnavailable is the PromptsExtSessionPort sentinel
// for "no live provider session / the provider cannot compact now" —
// the Bun compactContextUnavailable condition (no activeProviderSession
// row, or reserve() refused because the provider session does not
// compact on request). The adapter maps it to the 409 refusals below;
// a port must not return it for a successful no-op (ResetSession of an
// absent session is a nil error, Bun endThreadContext parity).
var ErrPromptsExtSessionUnavailable = errors.New("prompts_ext: no live provider session")

// PromptsExtSessionPort is the narrow provider-session seam behind
// PromptsExtContextOps. A real implementation owns live ACP sessions
// (per agent/thread) and performs the actual compaction or rotation:
//
//   - CompactSession runs the provider's real compaction for the live
//     session of (agentID, threadID) — for opencode that is the Bun
//     handoff (retire the provider session, start a fresh one), not an
//     ACP method call. ErrPromptsExtSessionUnavailable means there is
//     no live session or the provider cannot compact on request.
//   - ResetSession drops/rotates the live session so the next prompt
//     starts a fresh context (acp.Client.ResetSession semantics); an
//     absent session is already reset and returns nil.
//
// The busy half of the Bun refusals (active turn / queued deliveries)
// is checked by the conv_ext routes before the seam is called
// (ConvExtThreadBusy); this port owns only session liveness.
type PromptsExtSessionPort interface {
	CompactSession(ctx context.Context, agentID, threadID string) error
	ResetSession(ctx context.Context, agentID, threadID string) error
}

// PromptsExtContextOps adapts a PromptsExtSessionPort to the
// ConvExtContextOps seam of conv_ext.go, adding the Bun manual-compact
// reserve store: at most one compaction hold per (agent, thread) —
// reserve() false answers compactContextUnavailable (409), a clear
// during a hold answers waitBeforeClearContext (409). The hold is
// released when the port call returns (the Bun release after the
// compaction request completes/starts).
//
// The zero value is not usable; build it with NewPromptsExtContextOps,
// which returns nil for a nil port so the coordinator can pass the
// result straight into WithConvExt deps (nil = honest 400 routes,
// unannounced capabilities).
type PromptsExtContextOps struct {
	port PromptsExtSessionPort
	mu   sync.Mutex
	held map[string]struct{}
}

// Compile-time seam check: the adapter must satisfy conv_ext's seam.
var _ ConvExtContextOps = (*PromptsExtContextOps)(nil)

// NewPromptsExtContextOps wraps a real session port, or returns nil
// when port is nil (no producer: compact/reset stay unwired).
func NewPromptsExtContextOps(port PromptsExtSessionPort) *PromptsExtContextOps {
	if port == nil {
		return nil
	}
	return &PromptsExtContextOps{port: port, held: map[string]struct{}{}}
}

// Ready reports whether the adapter carries a real port.
func (o *PromptsExtContextOps) Ready() bool {
	return o != nil && o.port != nil
}

func promptsExtContextKey(agentID, threadID string) string {
	return agentID + "\x00" + threadID
}

// reserve takes the manual-compaction hold for one (agent, thread);
// false means a hold already exists (Bun reserve()).
func (o *PromptsExtContextOps) reserve(agentID, threadID string) bool {
	key := promptsExtContextKey(agentID, threadID)
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, taken := o.held[key]; taken {
		return false
	}
	o.held[key] = struct{}{}
	return true
}

func (o *PromptsExtContextOps) release(agentID, threadID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.held, promptsExtContextKey(agentID, threadID))
}

// heldNow reports whether a compaction hold is active (the clear path
// refuses while one is, Bun mainContextBusy over the hold half).
func (o *PromptsExtContextOps) heldNow(agentID, threadID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, taken := o.held[promptsExtContextKey(agentID, threadID)]
	return taken
}

// promptsExtPortErr maps a port failure: the unavailable sentinel and
// *Error refusals become the Bun 409s / pass through; anything else is
// wrapped (the conv_ext handler renders it as a plain 500, errors.Is
// still finds a cancelled context).
func promptsExtPortErr(err error, unavailable *Error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrPromptsExtSessionUnavailable) {
		return unavailable
	}
	if rpcErr, ok := err.(*Error); ok {
		return rpcErr
	}
	return fmt.Errorf("prompts_ext: provider session operation: %w", err)
}

// compact is the shared core of the three compact entry points: no
// session or a refused reserve answers compactContextUnavailable
// (ErrConvExtCompactUnavail, 409) exactly like agent-service.ts.
func (o *PromptsExtContextOps) compact(ctx context.Context, agentID, threadID string) error {
	if !o.Ready() || threadID == "" {
		return ErrConvExtCompactUnavail
	}
	if !o.reserve(agentID, threadID) {
		return ErrConvExtCompactUnavail
	}
	defer o.release(agentID, threadID)
	return promptsExtPortErr(o.port.CompactSession(ctx, agentID, threadID), ErrConvExtCompactUnavail)
}

// CompactAgentContext implements ConvExtContextOps (agent main chat).
func (o *PromptsExtContextOps) CompactAgentContext(ctx context.Context, agentID, threadID string) error {
	return o.compact(ctx, agentID, threadID)
}

// CompactTaskContext implements ConvExtContextOps (one task thread).
// The task-id half of Bun's busy check (taskBusy, requireOpen) stays
// with the conv_ext route/store; the reserve key is the same
// (agent, thread) hold the agent form takes.
func (o *PromptsExtContextOps) CompactTaskContext(ctx context.Context, agentID, taskID, threadID string) error {
	return o.compact(ctx, agentID, threadID)
}

// CompactChannelContext implements ConvExtContextOps (one member
// session of a channel). The channel id does not scope the hold: the
// Bun reserve is per provider session, keyed here by the member's
// (agent, thread).
func (o *PromptsExtContextOps) CompactChannelContext(ctx context.Context, channelID, agentID, threadID string) error {
	return o.compact(ctx, agentID, threadID)
}

// ClearAgentContext implements ConvExtContextOps (context reset):
// refused while a compaction hold is active (waitBeforeClearContext,
// 409), otherwise the port drops/rotates the session. An absent
// session (ErrPromptsExtSessionUnavailable) is already clear — Bun
// endThreadContext is a no-op then — so it answers nil.
func (o *PromptsExtContextOps) ClearAgentContext(ctx context.Context, agentID, threadID string) error {
	if !o.Ready() {
		return ErrConvExtContextRefused
	}
	if o.heldNow(agentID, threadID) {
		return ErrConvExtWaitClearContext
	}
	err := o.port.ResetSession(ctx, agentID, threadID)
	if errors.Is(err, ErrPromptsExtSessionUnavailable) {
		return nil
	}
	return promptsExtPortErr(err, ErrConvExtContextRefused)
}

// PromptsExtPeerHasCapability reports whether a peer claimed a
// capability (the per-peer gate of the Bun encode pipeline).
func PromptsExtPeerHasCapability(peer PeerContext, capability string) bool {
	for _, claimed := range peer.Capabilities {
		if claimed == capability {
			return true
		}
	}
	return false
}

// PromptsExtWithPromptProjectionsForPeer applies the prompt-detail-v1
// and prompt-multi-select-v1 projections to one encoded payload for a
// peer, in the Bun order (details first: withPromptQuestionDetails on
// the encoded text, then multi-select on the decoded tree). A peer
// without a capability gets the payload untouched — byte-identical,
// and never parsed. The source tree is read-only; invalid source
// multiSelect flags error exactly like ConvExtWithEventPromptMulti-
// Select. This is the encode-path hook for the surfaces the contracts
// name (prompt events, runtime-snapshot pendingPrompts, conversation
// and page snapshots, channel reads, agent-task reads/events); it does
// not announce anything by itself.
func PromptsExtWithPromptProjectionsForPeer(encoded string, source any, peer PeerContext) (string, error) {
	hasDetail := PromptsExtPeerHasCapability(peer, ConvExtPromptDetailCapability)
	hasMulti := PromptsExtPeerHasCapability(peer, ConvExtPromptMultiSelectCapability)
	if !hasDetail && !hasMulti {
		return encoded, nil
	}
	out := encoded
	if hasDetail {
		var err error
		out, err = ConvExtWithPromptQuestionDetails(out, source)
		if err != nil {
			return "", err
		}
	}
	if hasMulti {
		var value any
		if err := json.Unmarshal([]byte(out), &value); err != nil {
			return "", err
		}
		updated, err := ConvExtWithEventPromptMultiSelect(value, source)
		if err != nil {
			return "", err
		}
		encodedUpdated, err := json.Marshal(updated)
		if err != nil {
			return "", err
		}
		out = string(encodedUpdated)
	}
	return out, nil
}

// PromptsExtWithPromptProjectionsTreeForPeer is the decoded-tree form
// of PromptsExtWithPromptProjectionsForPeer, for callers that already
// hold JSON values (map[string]any / []any trees). A capability-less
// peer gets the input back untouched (same value); otherwise the tree
// is deep-copied through a JSON round-trip first, because the detail
// projection mutates its target in place (ConvExtAddPromptQuestion-
// Details) — the caller's tree is never modified.
func PromptsExtWithPromptProjectionsTreeForPeer(projected, source any, peer PeerContext) (any, error) {
	hasDetail := PromptsExtPeerHasCapability(peer, ConvExtPromptDetailCapability)
	hasMulti := PromptsExtPeerHasCapability(peer, ConvExtPromptMultiSelectCapability)
	if !hasDetail && !hasMulti {
		return projected, nil
	}
	encoded, err := json.Marshal(projected)
	if err != nil {
		return nil, err
	}
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, err
	}
	if hasDetail {
		ConvExtAddPromptQuestionDetails(value, source)
	}
	if hasMulti {
		updated, err := ConvExtWithEventPromptMultiSelect(value, source)
		if err != nil {
			return nil, err
		}
		value = updated
	}
	return value, nil
}

// PromptsExtDeps is the attach surface for WithPromptsExt.
//
// ContextPort is the real provider-session port (nil = no context ops:
// compact/reset stay unwired and unannounced). UserAnswerTurnProjector
// must be true only when the coordinator has wired
// turns.PromptsExtProjectTurnEventForPeer into the daemon event
// fan-out (see docs/lanes/prompts2.md); it is the producer half that
// makes the user-answer-turn-v1 announcement true.
type PromptsExtDeps struct {
	ContextPort             PromptsExtSessionPort
	UserAnswerTurnProjector bool
}

// PromptsExtAttachment is what WithPromptsExt hands back: the context
// adapter for WithConvExt (pass it BEFORE WithConvExt, and only when
// non-nil — it is nil without a real port) and the capabilities this
// attach announced (for the daemon log).
type PromptsExtAttachment struct {
	ContextOps *PromptsExtContextOps
	Announced  []string
}

// WithPromptsExt ensures the three prompts2 manifest entries and
// announces user-answer-turn-v1 when the projector is wired. It
// announces nothing else: prompt-detail-v1 / prompt-multi-select-v1
// stay unannounced until a producer carries detail/multiSelect (see
// the file header), and context-compact-v1 / context-reset-v1 announce
// through WithConvExt when the returned ops is passed there. It is
// idempotent: a second call re-ensures the same defs and returns the
// same announcement state. Call it once at startup; the returned
// ContextOps belongs to the WithConvExt call.
func (r *Router) WithPromptsExt(deps PromptsExtDeps) PromptsExtAttachment {
	attachment := PromptsExtAttachment{ContextOps: NewPromptsExtContextOps(deps.ContextPort)}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range []string{
		ConvExtPromptDetailCapability,
		ConvExtPromptMultiSelectCapability,
		ConvExtUserAnswerTurnCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	if deps.UserAnswerTurnProjector {
		r.setAnnouncedLocked(ConvExtUserAnswerTurnCapability)
		attachment.Announced = append(attachment.Announced, ConvExtUserAnswerTurnCapability)
	}
	return attachment
}
