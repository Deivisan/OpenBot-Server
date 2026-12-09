// Channel-image apply attach (lane channel_image_apply):
// chat_final's Lote B as ONE Router call. The batch registers the
// three binary picture routes (GET/PUT/DELETE /v1/channels/image)
// through the existing chat_wire Router attach and announces BOTH
// channel-picture-v1 and file-request-id-v1, each only with its
// producer + routes:
//
//   - channel-picture-v1: a usable producer
//     (ChannelImageApplyUsable: channel store + picture file store)
//     AND the three REF routes actually served after registration
//     (baselineRouteServedLocked re-checked here, the same ruling
//     WithChatHistoryCapabilities makes). The Router registrations
//     are the honest-400 stubs the local socket reaches; the
//     WebRTC bytes ride the remote REF dispatch the coordinator
//     inserts in rpc.go (see docs/lanes/channel_image_apply.md).
//   - file-request-id-v1: deps.FileRequestIDStampWired — a claim
//     the coordinator may set ONLY in the same batch that lands
//     the webrtc.FileMeta RequestID field and stamps it in
//     handleRequest via the remote apply wrapper — AND the same
//     usable-producer + served-routes gate as the picture. The
//     joint gate is deliberate (Lote B is atomic): the pair never
//     announces half-wired, and a premature stamp claim with no
//     producer announces nothing. The claim mirrors
//     ChatHistoryDeps.FileRequestID; do not stack both announces
//     for the same capability in one boot (setAnnouncedLocked is
//     idempotent, so stacking is harmless but redundant).
//
// With an unusable producer the attach still registers the three
// REF stub routes and ensures both manifest defs, exactly like
// WithChatWireChannelPicture(nil), and announces nothing — the
// pre-existing honest state. Idempotent: a second call re-decides
// the same gates from the same deps and returns the same list.
package teamapi

// ChannelImageApplyDeps carries the producer wiring for
// WithChannelImageApply. Picture is the RAW producer (mount it
// with NewChannelImageApplyPicture so the Glue gets the filtered
// twin of the same instance). FileRequestIDStampWired is the
// Lote B claim described in the file header.
type ChannelImageApplyDeps struct {
	Picture                 *ChatHistoryChannelPicture
	FileRequestIDStampWired bool
}

// WithChannelImageApply registers GET/PUT/DELETE
// /v1/channels/image (ChannelImageRoute) with the honest REF stub
// handlers and announces channel-picture-v1 +
// file-request-id-v1 under the gates in the file header. It
// returns the capability names this call (re-)announced, for the
// daemon to log; a nil Router announces and registers nothing.
//
// Call order: once at startup, in the Lote B batch — after
// WithChannels (the channel store the producer reads), alongside
// the daemon's ChannelImageApplyWirePicture glue call and the
// rpc.go dispatch/stamp lines. Calling it before the REF dispatch
// lands would announce a route whose WebRTC bytes nobody serves
// (the Router stub answers the honest 400), so the batch is the
// activation condition, not this call alone.
func (r *Router) WithChannelImageApply(deps ChannelImageApplyDeps) []string {
	if r == nil {
		return nil
	}
	// Registers the three REF routes + announces the picture when
	// the producer is usable (locks internally).
	r.WithChatWireChannelPicture(deps.Picture)

	usable := ChannelImageApplyUsable(deps.Picture)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(ChannelImageApplyFileRequestIDCapability, nil)

	routesServed := usable &&
		r.baselineRouteServedLocked("GET", ChannelImageRoute) &&
		r.baselineRouteServedLocked("PUT", ChannelImageRoute) &&
		r.baselineRouteServedLocked("DELETE", ChannelImageRoute)
	if usable && !routesServed {
		// Defensive: WithChatWireChannelPicture just registered
		// the routes, so this is unreachable today — but an
		// announced capability with an unserved route fails
		// Validate, so enforce the gate in both directions
		// (the WithChatHistoryCapabilities precedent).
		for i := range r.defs {
			if r.defs[i].Name == ChannelImageApplyPictureCapability {
				r.defs[i].Announced = false
			}
		}
		return []string{}
	}
	if !routesServed {
		return []string{}
	}

	announced := []string{ChannelImageApplyPictureCapability}
	if deps.FileRequestIDStampWired {
		r.setAnnouncedLocked(ChannelImageApplyFileRequestIDCapability)
		announced = append(announced, ChannelImageApplyFileRequestIDCapability)
	}
	return announced
}
