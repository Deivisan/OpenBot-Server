// Reasoning-efforts encode-point helpers (lane prompts_final): make
// the legacy projection of context_prompts_caps.go applicable at the
// encode points this host actually marshals through.
//
// The pure port (ContextPromptsWithLegacyReasoningEffortsForPeer)
// only sees decoded JSON trees (map[string]any / []any): a typed
// struct body (agent payloads, model listings) or a []struct slice
// has no effort fields in that view and used to pass through with
// new-form values (none/minimal/ultra) even for peers that never
// claimed reasoning-efforts-v1. The helpers below close that gap
// without touching the port:
//
//   - PromptsFinalReasoningForPeer(value, peer): a capable peer gets
//     the value untouched (identity). Any other peer gets the legacy
//     projection; typed values are JSON round-tripped ONLY when the
//     round-tripped tree actually carries a new-form effort
//     (otherwise the typed value is returned untouched, so numbers,
//     json.RawMessage fields and concrete types survive byte-for-
//     byte). When the legacy rewrite fires the result is the
//     decoded tree (map/[]any) — the Bun withLegacyReasoningEfforts
//     does the same JSON copy internally (reasoning-efforts-v1.ts:
//     20-24).
//   - PromptsFinalProjectReasoningMapForPeer(payload, peer): the
//     remote.Glue EmitMapForPeers signature, for event payloads.
//   - PromptsFinalWithLegacyReasoningEffortsEncoded(encoded, peer):
//     the already-marshaled string form, for encode points that
//     serialize before projecting. Unchanged payloads return the
//     input string byte-identical (capable peer, or no new-form
//     effort anywhere in the tree).
//
// Announcement stays with WithContextPromptCapabilities
// (context_prompts_caps.go): the coordinator flips
// LegacyReasoningProjector to true only after applying these helpers
// at the encode points (see docs/lanes/prompts_final.md).
package teamapi

import "encoding/json"

// PromptsFinalReasoningForPeer applies the legacy reasoning-effort
// projection for one peer over any encode-point value: decoded
// trees, typed structs/slices, or scalars. See the file header for
// the identity guarantees.
func PromptsFinalReasoningForPeer(value any, peer PeerContext) any {
	if PromptsExtPeerHasCapability(peer, ContextPromptsReasoningEffortsCapability) {
		return value
	}
	switch value.(type) {
	case map[string]any, []any, string, bool, float64, float32, int, int32, int64,
		uint, uint32, uint64, json.Number, nil:
		return ContextPromptsWithLegacyReasoningEfforts(value)
	}
	// Typed value (struct, []struct, ...): only pay the JSON
	// round-trip when a new-form effort is actually present.
	raw, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return value
	}
	if !contextPromptsHasNewReasoningEffort(decoded, "") {
		return value
	}
	return ContextPromptsWithLegacyReasoningEfforts(decoded)
}

// PromptsFinalProjectReasoningMapForPeer is the EmitMapForPeers
// projector form of PromptsFinalReasoningForPeer for event payloads:
// a capable peer (or a payload without new-form efforts) keeps the
// payload map as-is; otherwise the legacy-projected tree is
// returned. A nil payload stays nil. The input map is never mutated
// when a rewrite fires (the legacy port rebuilds the tree).
func PromptsFinalProjectReasoningMapForPeer(payload map[string]any, peer PeerContext) map[string]any {
	if payload == nil {
		return nil
	}
	projected := PromptsFinalReasoningForPeer(payload, peer)
	if record, ok := projected.(map[string]any); ok {
		return record
	}
	return payload
}

// PromptsFinalWithLegacyReasoningEffortsEncoded applies the legacy
// projection to one already-encoded JSON document for one peer. A
// capable peer, an empty document, or a document without any
// new-form effort returns the input byte-identical; otherwise the
// document is decoded, rewritten and re-encoded. Malformed JSON is
// the caller's error to surface (returned wrapped).
func PromptsFinalWithLegacyReasoningEffortsEncoded(encoded string, peer PeerContext) (string, error) {
	if encoded == "" || PromptsExtPeerHasCapability(peer, ContextPromptsReasoningEffortsCapability) {
		return encoded, nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		return "", err
	}
	if !contextPromptsHasNewReasoningEffort(decoded, "") {
		return encoded, nil
	}
	raw, err := json.Marshal(ContextPromptsWithLegacyReasoningEfforts(decoded))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
