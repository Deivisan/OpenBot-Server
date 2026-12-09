// conversation-delta-item-type-v1 emitter seam + fan-out
// projector (lane chat_final).
//
// What exists already: the pure transformers (conv_ext.go
// ConvExtWithConversationDeltaItemType /
// ConvExtWithAgentTaskDeltaItemType, contracts
// conversation-delta-item-type-v1.ts) and the event builders
// (chat_history_caps.go ChatHistoryBuildConversationDelta /
// ChatHistoryBuildAgentTaskDelta, mirroring Bun delta-buffer
// #send over the stored/streaming source record).
//
// What was missing: any emitter. The Go turn driver streams
// agent_message_chunk (turns/turns.go:644) carrying agent/thread/
// turn/text only — no streaming messageId, createdAt,
// itemType or revision — and remote.EmitTurnEvent broadcasts
// that shape. Deriving a conversation-delta from a chunk would
// invent the message identity the app reconciles against, i.e.
// a fabricated producer. This file therefore ships the two
// honest halves that need no source invention:
//
//   - ChatFinalProjectDeltaForPeer: the EmitMapForPeers-shaped
//     projector. Delta events keep a bounded source itemType
//     for peers that claimed conversation-delta-item-type-v1
//     (or carry no capability list, the local-socket rule the
//     chat_history projectors already use) and lose it for
//     every other peer; an invalid itemType is stripped
//     (sending-drop), never fatal to the fan-out. Non-delta
//     payloads pass through untouched, so the projector can
//     compose after the turn-event projectors.
//
//   - ChatFinalDeltaEmitter: the emitter seam the remote Glue
//     implements (remote/chat_final_delta.go — builders plus
//     the per-peer fan-out). WithChatFinalConversationDelta
//     announces ONLY from a Ready() emitter, and Ready() is the
//     coordinator's claim that a real source caller in turns
//     supplies streaming records (messageId/createdAt/itemType/
//     revision). Until that caller exists this helper must NOT
//     be called with a live emitter — same discipline as
//     chat_wire's ChatWireContextOps (see docs/lanes/
//     chat_final.md).
package teamapi

// ChatFinalDeltaEmitter is the conversation-delta fan-out seam
// (remote.Glue implements it). Emit* build the event from a
// complete source record — {agentId, threadId, turnId,
// messageId, createdAt, itemType?} plus the delta text and the
// conversation revision — and broadcast it per peer through
// ChatFinalProjectDeltaForPeer. A source missing any required
// field errors instead of inventing it. Ready reports whether
// the emitter is wired to a live bridge (a nil/unstarted glue
// is not ready).
type ChatFinalDeltaEmitter interface {
	Ready() bool
	EmitConversationDelta(source map[string]any, delta string, revision int64) error
	EmitAgentTaskConversationDelta(source map[string]any, delta string, revision int64, taskID string) error
}

// ChatFinalProjectDeltaForPeer projects one fan-out payload for
// one peer (the EmitMapForPeers signature): conversation-delta
// and agent-task-conversation-delta events carry their source
// itemType only to peers that claimed
// conversation-delta-item-type-v1; everyone else sees the event
// without it. The payload is never mutated; a nil payload drops
// (nil), matching EmitMapForPeers' drop contract, and any other
// payload type passes through unchanged.
func ChatFinalProjectDeltaForPeer(payload map[string]any, peer PeerContext) map[string]any {
	if payload == nil {
		return nil
	}
	var projected any
	var err error
	switch payload["type"] {
	case "conversation-delta":
		projected, err = ChatHistoryProjectConversationDeltaForPeer(payload, payload, peer)
	case "agent-task-conversation-delta":
		projected, err = ChatHistoryProjectAgentTaskDeltaForPeer(payload, payload, peer)
	default:
		return payload
	}
	if err != nil {
		// Sending-side drop (contract sending=true parity): an
		// invalid itemType never reaches the wire and never
		// kills the event for this peer.
		return chatFinalStripItemType(payload)
	}
	record, ok := projected.(map[string]any)
	if !ok {
		return payload
	}
	return record
}

// chatFinalStripItemType copies payload without itemType.
func chatFinalStripItemType(payload map[string]any) map[string]any {
	out := make(map[string]any, len(payload))
	for key, value := range payload {
		if key != "itemType" {
			out[key] = value
		}
	}
	return out
}

// WithChatFinalConversationDelta ensures the
// conversation-delta-item-type-v1 manifest entry and announces
// it only from a Ready() emitter. A nil or not-ready emitter
// leaves the capability declared and unannounced. Call ONLY in
// the batch that wires a real streaming-source caller in turns
// (see the file header) — Ready() alone proves the fan-out
// exists, not that anything feeds it.
func (r *Router) WithChatFinalConversationDelta(emitter ChatFinalDeltaEmitter) []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(ChatHistoryConversationDeltaCap, nil)
	if emitter == nil || !emitter.Ready() {
		return nil
	}
	r.setAnnouncedLocked(ChatHistoryConversationDeltaCap)
	return []string{ChatHistoryConversationDeltaCap}
}
