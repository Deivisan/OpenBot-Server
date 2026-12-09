// ReasoningApply: the applicable wrapper that closes
// reasoning-efforts-v1 at the encode points this host actually
// marshals through (lane reasoning_apply).
//
// Two lanes built the pieces this file glues together:
//
//   - context_prompts_caps.go (context_prompts): the pure legacy
//     port (ContextPromptsWithLegacyReasoningEffortsForPeer) over
//     decoded JSON trees, plus WithContextPromptCapabilities, which
//     announces reasoning-efforts-v1 only behind its
//     LegacyReasoningProjector flag. That flag has stayed false
//     because nothing applied the projection at the encode points.
//   - prompts_final_reasoning.go (prompts_final): the encode-point
//     helpers (PromptsFinalReasoningForPeer for any value — typed
//     structs/slices included — and PromptsFinalProjectReasoningMapForPeer
//     with the EmitMapForPeers signature) with identity guarantees
//     for capable peers and payloads without new-form efforts.
//
// What was still missing is one wrapper an encode point can apply
// in a single call, over a Result or an event map, with the gates
// in one place. That is ReasoningApply:
//
//   - ApplyResult(result, peer) projects result.Body and returns
//     the Result (Status untouched). The DispatchQuery success
//     path is the HTTP encode point; the package-private
//     applyReasoningApplyResult gates it to 2xx like
//     applyAttachmentFactsEnrichment (bridge_binary_facts.go).
//   - ProjectEventMap(payload, peer) has the exact
//     remote.Glue.EmitMapForPeers projector signature, for agent
//     events (agents-changed, turn events via the remote
//     compositor in internal/remote/reasoning_apply.go).
//   - ApplyValue(value, peer) is the value form both delegate to.
//
// Gates, evaluated in order (each is an identity pass-through):
//
//  1. Disabled wrapper (Enabled=false — the zero value): the value
//     is returned untouched, whatever the peer or payload.
//  2. Capable peer: a peer that claimed reasoning-efforts-v1 gets
//     the value untouched (typed identity preserved byte-for-byte).
//  3. Typed nil: a nil interface, or an interface holding a typed
//     nil (nil pointer/map/slice/chan/func), is returned untouched
//     — handlers can stash a (*T)(nil) body in Result.Body, and the
//     (type, nil) interface is neither == nil nor safe to round-trip
//     through the legacy port's JSON copy.
//
// Everything past the gates delegates to the prompts_final helpers;
// this file does not reimplement the legacy mapping (none/minimal
// -> low, ultra -> max, supported-list dedupe — see
// context_prompts_caps.go). Reapplying the wrapper over an already
// projected body is identity (legacy values are not new-form), so
// HTTP and event encode points may both apply it in the same
// commit.
//
// Announcement: WithReasoningApply announces reasoning-efforts-v1
// only when handed an enabled wrapper. The wrapper is stateless —
// Enabled is the caller's attestation that the encode points above
// are wired in the same commit, exactly the semantics of
// ContextPromptsDeps.LegacyReasoningProjector. The producer half
// is real and pre-existing: the agent routes already emit the full
// AgentReasoningEfforts enum (none..ultra); this wrapper only
// projects it per peer. Nothing here fabricates a producer.
//
// Coordinator wiring (exact anchors in docs/lanes/reasoning_apply.md):
// DispatchQuery success path, remote EmitTurnEvent projector,
// daemon agents-changed EmitMapForPeers, daemon attach +
// LegacyReasoningProjector flip. Until those land, this file
// announces nothing by itself and the daemon keeps the capability
// unannounced.
package teamapi

import "reflect"

// ContextPromptsReasoningEffortsCapability (reasoning-efforts-v1)
// is reused as the announcement and peer-gate name; see
// context_prompts_caps.go.

// ReasoningApply is the per-peer legacy-projection wrapper for
// reasoning-effort payloads. The zero value is the disabled
// wrapper (identity for every peer and payload), so encode points
// may hold one uninitialized without a constructor.
type ReasoningApply struct {
	Enabled bool
}

// NewReasoningApply builds the wrapper with the given wiring state.
func NewReasoningApply(enabled bool) ReasoningApply {
	return ReasoningApply{Enabled: enabled}
}

// IsEnabled reports whether the wrapper projects.
func (a ReasoningApply) IsEnabled() bool {
	return a.Enabled
}

// reasoningApplyIsNilValue reports whether value is an untyped nil
// or a typed nil (an interface holding a nil pointer/map/slice/
// chan/func/interface). It is the guard a Result.Body needs:
// handlers return `any` bodies, and a (*T)(nil) body is not
// == nil and must pass through untouched instead of being
// JSON-round-tripped into a lossy decoded null.
func reasoningApplyIsNilValue(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return v.IsNil()
	default:
		return false
	}
}

// ApplyValue projects one encode-point value for one peer: the
// identity gates (disabled wrapper, capable peer, typed nil) pass
// the value through untouched; otherwise the prompts_final helper
// applies the legacy projection (typed values round-trip only when
// a new-form effort is actually present, and the legacy port never
// mutates its input tree).
func (a ReasoningApply) ApplyValue(value any, peer PeerContext) any {
	if !a.Enabled || reasoningApplyIsNilValue(value) ||
		PromptsExtPeerHasCapability(peer, ContextPromptsReasoningEffortsCapability) {
		return value
	}
	return PromptsFinalReasoningForPeer(value, peer)
}

// ApplyResult projects a dispatch Result's Body for one peer and
// returns the Result with Status untouched. It is status-agnostic
// by design: error bodies carry no effort fields, so the identity
// guarantees make applying it there a no-op; the DispatchQuery
// call site uses applyReasoningApplyResult, which additionally
// gates to the 2xx success path.
func (a ReasoningApply) ApplyResult(result Result, peer PeerContext) Result {
	if !a.Enabled {
		return result
	}
	result.Body = a.ApplyValue(result.Body, peer)
	return result
}

// ProjectEventMap is the remote.Glue.EmitMapForPeers projector
// form: a nil payload stays nil (drop), a disabled wrapper or a
// capable peer keeps the payload map as-is, and any other peer
// gets the legacy-projected tree. The input map is never mutated
// when a rewrite fires (the legacy port rebuilds the tree).
func (a ReasoningApply) ProjectEventMap(payload map[string]any, peer PeerContext) map[string]any {
	if payload == nil || !a.Enabled ||
		PromptsExtPeerHasCapability(peer, ContextPromptsReasoningEffortsCapability) {
		return payload
	}
	return PromptsFinalProjectReasoningMapForPeer(payload, peer)
}

// applyReasoningApplyResult is the DispatchQuery encode point: the
// enabled wrapper over a successful (2xx) result, mirroring
// applyAttachmentFactsEnrichment's gates. A nil/typed-nil body, a
// non-2xx status, or a capable peer returns the result untouched.
// The coordinator calls it on the handler-success path right after
// applyAttachmentFactsEnrichment (exact anchor in the lane report);
// it stays inert until that call site and the daemon announcement
// land in the same commit.
func applyReasoningApplyResult(result Result, peer PeerContext) Result {
	if result.Body == nil || reasoningApplyIsNilValue(result.Body) ||
		result.Status < 200 || result.Status >= 300 {
		return result
	}
	return NewReasoningApply(true).ApplyResult(result, peer)
}

// WithReasoningApply ensures the reasoning-efforts-v1 manifest
// entry and announces it only when apply is enabled — the caller
// attests the wrapper is wired at the encode points (DispatchQuery
// via applyReasoningApplyResult, agent events via ProjectEventMap
// or the remote compositor) in the same commit. It returns the
// capability names this call announced (for the daemon log); a
// capability already announced by an earlier attach (e.g.
// WithContextPromptCapabilities with LegacyReasoningProjector) is
// reported again, matching the usage-ext precedent, and the
// announcement itself is idempotent. Called disabled, it ensures
// the def unannounced and stores nothing: applying the wrapper
// anywhere is the call site's explicit choice, never a side effect
// of attaching.
func (r *Router) WithReasoningApply(apply ReasoningApply) []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(ContextPromptsReasoningEffortsCapability, nil)
	if !apply.Enabled {
		return []string{}
	}
	r.setAnnouncedLocked(ContextPromptsReasoningEffortsCapability)
	return []string{ContextPromptsReasoningEffortsCapability}
}
