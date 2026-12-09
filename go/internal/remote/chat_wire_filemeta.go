package remote

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// File-request-id bridge stamp (lane chat_wire): decides whether
// the current RPC requestId rides a file result, per the Bun
// host-peer gate (team-webrtc-host-peer.ts:970-973 — streamed file
// answers only, protocol >= 10, peer claimed file-request-id-v1;
// the inline answer never carries it). The gate itself lives in
// teamapi (ChatWireShouldStampFileRequestID, framing-identifier
// rule); this file is its bridge-side binding.
//
// Wiring state: webrtc.FileMeta has no RequestID field yet
// (frames.go — coordinator-owned). The coordinator lands, in one
// batch (exact lines in docs/lanes/chat_wire.md):
//
//  1. the field: RequestID string `json:"requestId,omitempty"`
//     on webrtc.FileMeta;
//  2. the stamp in rpc.go handleRequest, right after dispatch
//     returns file (peer and requestID are both in scope there):
//
//         if file != nil {
//             if id, ok := chatWireFileRequestIDToStamp(requestID, peerCtx, file.IsInline()); ok {
//                 file.RequestID = id
//             }
//         }
//
//     and only then passes FileRequestID: true to
//     WithChatHistoryCapabilities in the daemon (the capability
//     announces file-request-id-v1).
//
// chatWireFileMetaWireMap is today's testable wire shape of that
// stamp (the map the field will produce once landed); it builds
// the meta map the way encoding/json renders webrtc.FileMeta and
// runs the teamapi projector over it.

// chatWireFileRequestIDToStamp returns the request id to stamp on
// one file result, or ok=false when the Bun gate refuses (inline
// body, protocol < 10, no file-request-id-v1 claim, or a request id
// that is not a framing identifier).
func chatWireFileRequestIDToStamp(requestID string, peer teamapi.PeerContext, inline bool) (string, bool) {
	if !teamapi.ChatWireShouldStampFileRequestID(peer, requestID, inline) {
		return "", false
	}
	return requestID, true
}

// chatWireFileMetaWireMap renders one FileMeta the way its JSON
// tags do (size always; name/mimeType/inline omitempty) and stamps
// requestId through the teamapi projector. Used by the lane tests
// as the executable spec of the coordinator's field+stamp lines.
func chatWireFileMetaWireMap(meta webrtc.FileMeta, requestID string, peer teamapi.PeerContext) map[string]any {
	wire := map[string]any{"size": meta.Size}
	if meta.Name != "" {
		wire["name"] = meta.Name
	}
	if meta.MimeType != "" {
		wire["mimeType"] = meta.MimeType
	}
	if meta.Inline != "" {
		wire["inline"] = meta.Inline
	}
	return teamapi.ChatWireStampFileMetaMap(wire, requestID, peer)
}
