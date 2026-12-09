// File-request-id stamp gate (lane chat_wire): the pure per-peer
// projector behind file-request-id-v1's bridge half.
//
// Bun evidence at the fork pin (5221b9a222):
//
//   - webrtc-framing.ts:5 FILE_REQUEST_ID_CAPABILITY and its
//     identifier() rule (line 367-369): /^[A-Za-z0-9:_-]{1,128}$/.
//     decodeTeamProtocolV2FileControlFrame only carries requestId
//     when the fileRequestId flag is on, and only as an identifier.
//   - team-webrtc-host-peer.ts:951-974: the RPC requestId is passed
//     to files.sendStream ONLY for a STREAMED file answer, and only
//     when protocol >= 10 and the peer claimed file-request-id-v1.
//     The inline answer (lines 958-963: {name, mimeType, size,
//     inline}) never carries it.
//
// Go state this lane builds on: webrtc.FileMeta (frames.go) has no
// RequestID field yet, and the previous lane's
// ChatHistoryWithFileRequestID (chat_history_caps.go) stamps any
// meta map with the looser validIdentifier rule and no inline
// distinction. This file is the stricter, Bun-ordered gate:
//
//   - streamed only (an inline meta is never stamped),
//   - protocol >= 10 (PeerContext.Protocol; note the remote glue
//     currently always sends the host maximum 10, peer.go — the
//     gate is still evaluated faithfully here),
//   - the peer claimed file-request-id-v1 on this request,
//   - the request id is a framing identifier.
//
// The map projector below is the testable form today; the
// coordinator's one-line field addition to webrtc.FileMeta
// (frames.go) plus the stamp call in remote handleRequest
// (docs/lanes/chat_wire.md, "Linhas do coordenador") activate it on
// the wire. Nothing here announces the capability by itself.
package teamapi

// ChatWireFileRequestIDCapability aliases the pinned capability name
// (baseline_caps_ext.go owns the constant).
const ChatWireFileRequestIDCapability = FileRequestIDCapability

// ChatWireFileRequestIDValid reports whether id is a framing
// identifier (webrtc-framing.ts identifier()): 1-128 chars from
// [A-Za-z0-9:_-]. Byte-wise scan: every allowed char is ASCII, so a
// multi-byte rune simply fails the charset arm.
func ChatWireFileRequestIDValid(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == ':' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// ChatWireShouldStampFileRequestID is the Bun stamp gate: a
// protocol >= 10 peer that claimed file-request-id-v1, a streamed
// (non-inline) answer, and a framing-valid request id.
func ChatWireShouldStampFileRequestID(peer PeerContext, requestID string, inline bool) bool {
	if inline || peer.Protocol < 10 {
		return false
	}
	if !PromptsExtPeerHasCapability(peer, ChatWireFileRequestIDCapability) {
		return false
	}
	return ChatWireFileRequestIDValid(requestID)
}

// ChatWireStampFileMetaMap returns a copy of one file-result meta
// map with requestId stamped when the gate passes (streamed meta, no
// non-empty inline body). The input is never mutated; a nil meta
// reads as an empty record.
func ChatWireStampFileMetaMap(meta map[string]any, requestID string, peer PeerContext) map[string]any {
	out := make(map[string]any, len(meta)+1)
	for key, value := range meta {
		out[key] = value
	}
	inlineText, _ := meta["inline"].(string)
	if ChatWireShouldStampFileRequestID(peer, requestID, inlineText != "") {
		out["requestId"] = requestID
	}
	return out
}
