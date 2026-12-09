// conversation-delta-item-type-v1 attach gate + projector (lane
// conversation_delta).
//
// chat_final shipped the fan-out projector and the Glue emitter, and
// documented why they must stay dormant: WithChatFinalConversationDelta
// announces from the emitter's Ready() alone, which proves only that a
// bridge exists — not that anything feeds it a real streaming source.
// This file is the stronger gate the activation batch should use:
//
//   - ConversationDeltaProjectForPeer: the EmitMapForPeers-shaped
//     projector, re-exporting chat_final's ChatFinalProjectDeltaForPeer
//     under the lane name (claimed peers keep the source itemType,
//     everyone else loses it; invalid itemType is stripped, never
//     fatal; non-delta payloads pass through).
//   - WithConversationDeltaSource: announces
//     conversation-delta-item-type-v1 ONLY when the emitter is ready
//     AND the streaming source reports ready (turns.ConversationDelta-
//     Tracker.Ready: sink ready + a real revision source attached).
//     The coordinator calls it in the same batch that feeds the
//     tracker from the turn driver; until then the manifest entry
//     stays declared and unannounced.
package teamapi

// ConversationDeltaReadySource is the streaming-source half of the
// announce gate (turns.ConversationDeltaTracker satisfies it).
type ConversationDeltaReadySource interface {
	Ready() bool
}

// ConversationDeltaProjectForPeer projects one delta fan-out payload
// for one peer (EmitMapForPeers signature). It delegates to
// ChatFinalProjectDeltaForPeer — one implementation, two names, so the
// tracker lane and the chat_final lane share the contract behavior.
func ConversationDeltaProjectForPeer(payload map[string]any, peer PeerContext) map[string]any {
	return ChatFinalProjectDeltaForPeer(payload, peer)
}

// WithConversationDeltaSource ensures the
// conversation-delta-item-type-v1 manifest entry and announces it only
// when BOTH halves of the producer are real: emitter (the per-peer
// fan-out, remote.Glue) ready and source (the turns tracker with its
// database revision source) ready. Either missing leaves the
// capability declared and unannounced. Returns the announced names for
// the daemon log. Call in the activation batch only (see the file
// header); WithChatFinalConversationDelta remains the older, weaker
// helper and must not be called for the live driver path.
func (r *Router) WithConversationDeltaSource(emitter ChatFinalDeltaEmitter, source ConversationDeltaReadySource) []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(ChatHistoryConversationDeltaCap, nil)
	if emitter == nil || !emitter.Ready() || source == nil || !source.Ready() {
		return nil
	}
	r.setAnnouncedLocked(ChatHistoryConversationDeltaCap)
	return []string{ChatHistoryConversationDeltaCap}
}
