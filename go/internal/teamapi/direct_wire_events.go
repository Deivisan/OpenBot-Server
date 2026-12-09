package teamapi

import (
	"encoding/json"
	"reflect"
	"time"
)

// Direct-message event wiring (lane direct_wire): the bridge between
// the channel_tail direct routes (which fire OnDirectMessage with the
// Bun-shaped event after a successful send) and the remote fan-out
// (remote.Glue.EmitMapForPeers, remote/events.go:53).
//
// Bun parity (team-api-server.ts at the fork pin 5221b9a222):
// #publishDirectMessage (l.3066) builds
// {type:"team-direct-message", message, memberIds:[sender,recipient]}
// and #sendToMembers (l.3092) delivers it only to event clients that
// claimed the "direct-messages" capability AND whose member id is in
// memberIds. The contract validator (ipc-team-host.ts:336-343)
// additionally requires memberIds[0]==message.senderMemberId and
// memberIds[1]==message.recipientMemberId. DirectWireProjectDirectMessageForPeer
// is that gate as an EmitMapForPeers projector; a malformed event
// (shapes the pinned decoder would reject) drops to nil for every
// peer instead of leaking a broken frame.
//
// Why an interface instead of *remote.Glue: remote imports this
// package, so teamapi cannot import remote back. *remote.Glue
// satisfies DirectWirePeerEmitter structurally; the coordinator
// passes it (or a resolver returning it) from daemon code. The
// resolver variants exist for the late-glue problem (daemon.New
// attaches routes before remoteGlue is built): the hook resolves the
// emitter per event, and events fired before the bridge exists have
// no authenticated peers to miss, so they only log — the same
// contract as emitPendingInput in daemon/events.go.

// DirectWireDirectMessageEventType is the wire event type
// (`team-direct-message`, ipc-team-host.ts:305).
const DirectWireDirectMessageEventType = "team-direct-message"

// directWireIdentifierValid is the Bun isIdentifier bound the
// contract applies to ids (INPUT_LIMITS.identifier, 128 UTF-16
// units; the channel_tail routes enforce the same bound).
func directWireIdentifierValid(id string) bool {
	return id != "" && utf16Len(id) <= channelTailDirectIdentifierUTF16
}

// directWireMessageValid is the contract isDirectMessage check
// (ipc-team-host.ts:380) over an already-decoded message: every
// identifier bounded, sender != recipient, text within the direct
// text limit, createdAt a parseable timestamp, sequence a
// non-negative safe integer (the int64 decode has already rejected
// non-integers; the safe-range bound is the JS one the store's own
// cursor code uses).
func directWireMessageValid(message ChannelTailDirectMessage) bool {
	if !directWireIdentifierValid(message.ID) ||
		!directWireIdentifierValid(message.ThreadID) ||
		!directWireIdentifierValid(message.SenderMemberID) ||
		!directWireIdentifierValid(message.RecipientMemberID) {
		return false
	}
	if message.SenderMemberID == message.RecipientMemberID {
		return false
	}
	if utf16Len(message.Text) > channelTailDirectTextUTF16 {
		return false
	}
	if message.CreatedAt == "" || utf16Len(message.CreatedAt) > 64 {
		return false
	}
	if _, err := time.Parse(time.RFC3339, message.CreatedAt); err != nil {
		return false
	}
	if message.Sequence < 0 || message.Sequence > 9007199254740991 {
		return false
	}
	return true
}

// DirectWireDirectMessageEvent is the pure projector for one
// team-direct-message event (#publishDirectMessage):
// {type, message, memberIds:[sender, recipient]}. The second return
// is false when the message cannot be the wire shape (empty or
// over-bound identifier, self-pair, bad timestamp/sequence, over-
// limit text) — no event is built, mirroring the Bun typed event
// which cannot exist in those states.
func DirectWireDirectMessageEvent(message ChannelTailDirectMessage) (map[string]any, bool) {
	if !directWireMessageValid(message) {
		return nil, false
	}
	return map[string]any{
		"type":      DirectWireDirectMessageEventType,
		"message":   message,
		"memberIds": []string{message.SenderMemberID, message.RecipientMemberID},
	}, true
}

// directWireDecodeEventMessage normalizes payload["message"] — a
// ChannelTailDirectMessage in-process, or a generic map after the
// EmitMapForPeers JSON round-trip — through the store's own strict
// field decode (channelTailDecodeDirectMessage).
func directWireDecodeEventMessage(raw any) (ChannelTailDirectMessage, bool) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return ChannelTailDirectMessage{}, false
	}
	message, err := channelTailDecodeDirectMessage(string(encoded))
	if err != nil {
		return ChannelTailDirectMessage{}, false
	}
	return message, true
}

// directWireEventMemberIDs extracts memberIds in either wire form:
// []string (built in-process by the routes/builder) or []any (after
// a JSON round-trip). Exactly two string entries are required.
func directWireEventMemberIDs(raw any) ([]string, bool) {
	switch ids := raw.(type) {
	case []string:
		if len(ids) != 2 {
			return nil, false
		}
		return ids, true
	case []any:
		if len(ids) != 2 {
			return nil, false
		}
		out := make([]string, 2)
		for i, entry := range ids {
			id, ok := entry.(string)
			if !ok {
				return nil, false
			}
			out[i] = id
		}
		return out, true
	default:
		return nil, false
	}
}

// directWireValidateDirectMessageEvent checks one candidate
// team-direct-message event the way the pinned contract does: type,
// a valid message, and memberIds exactly [sender, recipient]. It
// returns the decoded message for callers that need the pair.
func directWireValidateDirectMessageEvent(event map[string]any) (ChannelTailDirectMessage, bool) {
	if event == nil {
		return ChannelTailDirectMessage{}, false
	}
	eventType, _ := event["type"].(string)
	if eventType != DirectWireDirectMessageEventType {
		return ChannelTailDirectMessage{}, false
	}
	message, ok := directWireDecodeEventMessage(event["message"])
	if !ok || !directWireMessageValid(message) {
		return ChannelTailDirectMessage{}, false
	}
	memberIDs, ok := directWireEventMemberIDs(event["memberIds"])
	if !ok || memberIDs[0] != message.SenderMemberID || memberIDs[1] != message.RecipientMemberID {
		return ChannelTailDirectMessage{}, false
	}
	return message, true
}

// DirectWireProjectDirectMessageForPeer is the per-peer fan-out
// projection for team-direct-message events (#sendToMembers): a peer
// receives the event only when it claimed direct-messages AND its
// member id is the sender or the recipient. Every other peer drops
// to nil. A malformed direct event (a shape the pinned decoder
// would reject) drops for every peer. Non-direct payloads pass
// through unchanged, so the projector is safe to install in a shared
// EmitMapForPeers chain. The payload is never mutated.
func DirectWireProjectDirectMessageForPeer(payload map[string]any, peer PeerContext) map[string]any {
	if payload == nil {
		return nil
	}
	eventType, _ := payload["type"].(string)
	if eventType != DirectWireDirectMessageEventType {
		return payload
	}
	message, ok := directWireValidateDirectMessageEvent(payload)
	if !ok {
		return nil
	}
	if peer.MemberID == "" {
		return nil
	}
	if peer.MemberID != message.SenderMemberID && peer.MemberID != message.RecipientMemberID {
		return nil
	}
	if !directWirePeerHas(peer, DirectMessagesCapability) {
		return nil
	}
	return payload
}

// directWirePeerHas reports whether peer claimed capability.
func directWirePeerHas(peer PeerContext, capability string) bool {
	for _, claimed := range peer.Capabilities {
		if claimed == capability {
			return true
		}
	}
	return false
}

// DirectWirePeerEmitter is the remote fan-out surface the
// direct-message hook needs. *remote.Glue satisfies it.
type DirectWirePeerEmitter interface {
	EmitMapForPeers(payload map[string]any, project func(map[string]any, PeerContext) map[string]any)
}

// directWireEmitterIsNil reports whether emitter is nil — including
// a typed nil (e.g. a (*remote.Glue)(nil) wrapped in the interface,
// which compares != nil but panics on method call).
func directWireEmitterIsNil(emitter DirectWirePeerEmitter) bool {
	if emitter == nil {
		return true
	}
	v := reflect.ValueOf(emitter)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func directWireLogDirectMessage(logf func(format string, args ...any), format string, args ...any) {
	if logf != nil {
		logf(format, args...)
	}
}

// DirectWireEmitDirectMessage broadcasts one team-direct-message
// event through emitter, projecting per peer with
// DirectWireProjectDirectMessageForPeer (#sendToMembers routing). It
// reports false — and emits nothing — when the emitter is
// nil/typed-nil or the event is not a valid direct-message event.
// The nil-emitter path logs like the daemon's no-bridge emitters; a
// nil logf is accepted (logging becomes a no-op). The log lines name
// only the event type, never message text or member ids beyond the
// pair the daemon emitters already log for other events.
func DirectWireEmitDirectMessage(emitter DirectWirePeerEmitter, event map[string]any, logf func(format string, args ...any)) bool {
	message, ok := directWireValidateDirectMessageEvent(event)
	if !ok {
		directWireLogDirectMessage(logf, "daemon: direct message event invalid: dropped")
		return false
	}
	if directWireEmitterIsNil(emitter) {
		directWireLogDirectMessage(logf, "daemon: team-direct-message (no bridge): sender=%s recipient=%s", message.SenderMemberID, message.RecipientMemberID)
		return false
	}
	emitter.EmitMapForPeers(event, DirectWireProjectDirectMessageForPeer)
	return true
}

// DirectWireEmitDirectMessageFromResolver is
// DirectWireEmitDirectMessage with the emitter resolved once per
// event (the daemon's late-built glue: resolve returns nil until
// the bridge exists). A nil resolver behaves like a nil emitter
// (log-only).
func DirectWireEmitDirectMessageFromResolver(resolve func() DirectWirePeerEmitter, event map[string]any, logf func(format string, args ...any)) bool {
	if resolve == nil {
		return DirectWireEmitDirectMessage(nil, event, logf)
	}
	return DirectWireEmitDirectMessage(resolve(), event, logf)
}

// DirectWireOnDirectMessage builds the OnDirectMessage hook for
// ChannelTailDeps from an emitter captured now — the
// func(event map[string]any) the direct routes fire after a
// successful send.
func DirectWireOnDirectMessage(emitter DirectWirePeerEmitter, logf func(format string, args ...any)) func(map[string]any) {
	return func(event map[string]any) {
		DirectWireEmitDirectMessage(emitter, event, logf)
	}
}

// DirectWireOnDirectMessageFromResolver is DirectWireOnDirectMessage
// with a per-event resolver (the late-glue pattern): pass it as
// OnDirectMessage when the attach runs before the bridge exists.
// The hook is always non-nil (a nil resolver logs only), so the
// routes keep their emit point; announcement never depended on the
// hook — it gates on the store (see direct_wire_attach.go).
func DirectWireOnDirectMessageFromResolver(resolve func() DirectWirePeerEmitter, logf func(format string, args ...any)) func(map[string]any) {
	return func(event map[string]any) {
		DirectWireEmitDirectMessageFromResolver(resolve, event, logf)
	}
}
