// Channel-picture apply adapters (lane channel_image_apply): the
// producer-mounting half of chat_final's Lote B. chat_wire shipped
// the binary REF handlers and the Router stub attach, chat_history
// shipped the producer, and chat_final shipped the hidden-agents
// decorator plus the dispatch/stamp entries — but no single place
// mounts the producer the way the daemon batch needs it:
//
//   - the Router attach (WithChatWireChannelPicture) takes the RAW
//     *ChatHistoryChannelPicture (its announcement gate reads the
//     producer fields), while
//   - the Glue REF setter must take the hidden-filtered decorator
//     (ChatFinalHiddenPictureFor), because the REF handlers build
//     the producer Request by hand and cannot fill HiddenAgents
//     (the fail-open chat_final repaired).
//
// NewChannelImageApplyPicture builds both views over ONE producer
// instance so the coordinator batch cannot accidentally wire two
// different producers (or the raw one into the Glue). This file
// announces nothing by itself; WithChannelImageApply
// (channel_image_apply_attach.go) is the announcing attach.
package teamapi

// Lane-prefixed aliases for the two capability names this lane
// closes (the string constants live with their owning attaches:
// chan_ext.go and baseline_caps_ext.go).
const (
	ChannelImageApplyPictureCapability       = ChannelPictureCapability
	ChannelImageApplyFileRequestIDCapability = FileRequestIDCapability
)

// ChannelImageApplyUsable reports whether picture is a usable
// producer: non-nil with both stores wired. It is the exact gate
// WithChatWireChannelPicture applies before announcing
// channel-picture-v1, exported so the apply attach and the tests
// share one ruling.
func ChannelImageApplyUsable(picture *ChatHistoryChannelPicture) bool {
	return picture != nil && picture.Channels != nil && picture.Images != nil
}

// NewChannelImageApplyPicture mounts the channel-picture producer
// over the shared channel store and its picture file store and
// returns the two views the Lote B batch wires:
//
//   - raw: the *ChatHistoryChannelPicture for
//     Router.WithChannelImageApply (route registration + announce
//     gate), and
//   - filtered: the hidden-agents decorator over the SAME raw
//     instance for Glue.SetChatWireChannelPicture (the REF path).
//
// Either store may be nil only to build the deliberately unwired
// producer (every call then answers the honest unsupported 400 and
// nothing announces). A nil router leaves the decorator a
// passthrough, exactly as ChatFinalHiddenPictureFor documents.
func NewChannelImageApplyPicture(channels *ChannelStore, images *ChanExtChannelImages, onChanged func(channelID string, revision int64), router *Router) (*ChatHistoryChannelPicture, ChatFinalHiddenPicture) {
	raw := NewChatHistoryChannelPicture(channels, images, onChanged)
	return raw, ChatFinalHiddenPictureFor(raw, router)
}

// ChannelImageApplyStampFileMetaMap is the apply-batch stamp for
// one file-result meta map: the strict chat_wire projector
// (streamed only, protocol >= 10, peer claimed file-request-id-v1,
// framing-valid request id — Bun team-webrtc-host-peer.ts order).
// The input is never mutated. It delegates to
// ChatWireStampFileMetaMap so the looser ChatHistoryWithFileRequestID
// projector is never stacked on the same meta (chat_final warning).
func ChannelImageApplyStampFileMetaMap(meta map[string]any, requestID string, peer PeerContext) map[string]any {
	return ChatWireStampFileMetaMap(meta, requestID, peer)
}
