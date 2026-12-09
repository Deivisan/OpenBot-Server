package remote

import (
	"net/url"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Channel-picture dispatch entry + file-request-id stamp
// (lane chat_final): the two bridge-side bindings the previous
// lanes left as coordinator snippets, consolidated behind
// exported helpers so the shared-file batch is mechanical and
// both behaviors are hermetically testable today.
//
// Coordinator wiring (exact lines in docs/lanes/chat_final.md):
//
//  1. rpc.go dispatch — thread req.Payload.ContentType through
//     (handleRequest reads it, dispatch gains the parameter)
//     and, after the attachments REF block, insert:
//
//         if status, body, file, after, handled := g.ChatFinalDispatchChannelImage(peerID, peer, method, path, query, contentType, bodyTransferID); handled {
//             return status, body, file, after
//         }
//
//  2. webrtc/frames.go FileMeta gains
//     RequestID string `json:"requestId,omitempty"`, and
//     rpc.go handleRequest stamps right after dispatch:
//
//         if file != nil {
//             if id := ChatFinalStampFileRequestID(file, requestID, peerCtx); id != "" {
//                 file.RequestID = id
//             }
//         }
//
//     Only in that same batch may the daemon pass
//     FileRequestID: true to WithChatHistoryCapabilities.

// ChatFinalDispatchChannelImage serves the three binary
// channel-picture routes (GET/PUT/DELETE /v1/channels/image)
// through the chat_wire REF handlers. handled=false means the
// method+path is not a picture route and the caller falls
// through to the Router untouched. A nil glue never handles.
func (g *Glue) ChatFinalDispatchChannelImage(peerID string, peer teamapi.PeerContext, method, path string, query url.Values, contentType, bodyTransferID string) (int, any, *webrtc.FileMeta, func(), bool) {
	if g == nil || !ChatWireIsChannelImageDispatch(method, path) {
		return 0, nil, nil, nil, false
	}
	switch method {
	case "GET":
		status, body, file, after := g.refChatWireChannelImageGet(peerID, peer, query)
		return status, body, file, after, true
	case "PUT":
		status, body, file, after := g.refChatWireChannelImagePut(peerID, peer, query, contentType, bodyTransferID)
		return status, body, file, after, true
	case "DELETE":
		status, body, file, after := g.refChatWireChannelImageDelete(peerID, peer, query)
		return status, body, file, after, true
	}
	return 0, nil, nil, nil, false
}

// ChatFinalStampFileRequestID returns the RPC request id to
// stamp on a file result, or "" when the Bun gate refuses
// (inline body, protocol < 10, peer did not claim
// file-request-id-v1, or the id is not a framing identifier).
// It is the exported binding of chatWireFileRequestIDToStamp;
// the coordinator assigns the returned id to FileMeta.RequestID
// in the frames.go batch (see the file header).
func ChatFinalStampFileRequestID(file *webrtc.FileMeta, requestID string, peer teamapi.PeerContext) string {
	if file == nil {
		return ""
	}
	id, ok := chatWireFileRequestIDToStamp(requestID, peer, file.IsInline())
	if !ok {
		return ""
	}
	return id
}

// ChatFinalFileMetaWireMap renders one FileMeta as its JSON
// wire map with the requestId stamp applied. It is today's
// executable spec of the frames.go field (the struct cannot
// carry the id until the coordinator lands the field) and
// delegates to the chat_wire projector.
func ChatFinalFileMetaWireMap(meta webrtc.FileMeta, requestID string, peer teamapi.PeerContext) map[string]any {
	return chatWireFileMetaWireMap(meta, requestID, peer)
}
