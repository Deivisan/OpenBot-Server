package remote

import (
	"net/url"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Channel-image apply wrappers (lane channel_image_apply): the
// Lote B bridge bindings under apply-phase names, delegating to
// the chat_final entries so the coordinator batch is one
// mechanical insertion in rpc.go + daemon.go (exact lines in
// docs/lanes/channel_image_apply.md) and both behaviors stay
// hermetically testable before the batch lands:
//
//  1. rpc.go dispatch — thread req.Payload.ContentType through
//     (handleRequest reads it, dispatch gains the parameter) and,
//     after the attachments REF block, insert:
//
//         if status, body, file, after, handled := g.ChannelImageApplyDispatchChannelImage(peerID, peer, method, path, query, contentType, bodyTransferID); handled {
//             return status, body, file, after
//         }
//
//  2. webrtc/frames.go FileMeta gains
//     RequestID string `json:"requestId,omitempty"`, and rpc.go
//     handleRequest stamps right after dispatch:
//
//         if file != nil {
//             if id := ChannelImageApplyStampFileRequestID(file, requestID, peerCtx); id != "" {
//                 file.RequestID = id
//             }
//         }
//
//     Only in that same batch may the daemon pass
//     FileRequestIDStampWired: true to WithChannelImageApply.
//
//  3. daemon.go — mount the producer once (teamapi
//     NewChannelImageApplyPicture) and wire the Glue twin:
//
//         channelPicture, _ := teamapi.NewChannelImageApplyPicture(channelStore, teamapi.NewChanExtChannelImages(filepath.Join(userData, "avatars", "channels")), d.emitChannelsChanged, d.router)
//         if announced := d.router.WithChannelImageApply(teamapi.ChannelImageApplyDeps{Picture: channelPicture, FileRequestIDStampWired: true}); len(announced) > 0 {
//             d.logf("daemon: channel image attached: %v", announced)
//         }
//         // ...and inside the remoteGlue block, before Start():
//         d.remoteGlue.ChannelImageApplyWirePicture(channelPicture, d.router)

// ChannelImageApplyDispatchChannelImage serves the three binary
// channel-picture routes (GET/PUT/DELETE /v1/channels/image)
// through the chat_wire REF handlers. handled=false means the
// method+path is not a picture route and the caller falls through
// to the Router untouched. A nil glue never handles.
func (g *Glue) ChannelImageApplyDispatchChannelImage(peerID string, peer teamapi.PeerContext, method, path string, query url.Values, contentType, bodyTransferID string) (int, any, *webrtc.FileMeta, func(), bool) {
	return g.ChatFinalDispatchChannelImage(peerID, peer, method, path, query, contentType, bodyTransferID)
}

// ChannelImageApplyStampFileRequestID returns the RPC request id
// to stamp on a file result, or "" when the Bun gate refuses
// (inline body, protocol < 10, peer did not claim
// file-request-id-v1, or the id is not a framing identifier). The
// coordinator assigns the returned id to FileMeta.RequestID once
// the frames.go field lands (see the file header).
func ChannelImageApplyStampFileRequestID(file *webrtc.FileMeta, requestID string, peer teamapi.PeerContext) string {
	return ChatFinalStampFileRequestID(file, requestID, peer)
}

// ChannelImageApplyFileMetaWireMap renders one FileMeta as its
// JSON wire map with the requestId stamp applied. It is the
// executable spec of the frames.go field until the coordinator
// lands it (the struct cannot carry the id yet).
func ChannelImageApplyFileMetaWireMap(meta webrtc.FileMeta, requestID string, peer teamapi.PeerContext) map[string]any {
	return ChatFinalFileMetaWireMap(meta, requestID, peer)
}

// ChannelImageApplyWirePicture wires the hidden-filtered picture
// producer into the glue: the decorator snapshots the router's
// hidden-agents set into every REF request (the Router path is
// bypassed by the REF dispatch, so without it the producer's
// visibility gate fail-opens — chat_final). It reports whether a
// producer is wired: a nil glue or a nil picture wires nothing
// (a nil picture unwires any previous producer, so the REF
// handlers answer the honest channels-unsupported 400) and
// returns false. Call once at startup with the SAME raw instance
// given to Router.WithChannelImageApply.
func (g *Glue) ChannelImageApplyWirePicture(picture *teamapi.ChatHistoryChannelPicture, router *teamapi.Router) bool {
	if g == nil {
		return false
	}
	if picture == nil {
		g.SetChatWireChannelPicture(nil)
		return false
	}
	g.SetChatWireChannelPicture(teamapi.ChatFinalHiddenPictureFor(picture, router))
	return true
}

// Compile-time check: the hidden-filtered decorator satisfies the
// REF service seam the Glue setter consumes.
var _ ChatWireChannelPictureService = teamapi.ChatFinalHiddenPicture{}
