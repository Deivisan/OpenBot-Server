// Channel-picture Router attach (lane chat_wire): registers the
// three /v1/channels/image routes on the JSON Router and announces
// channel-picture-v1 when the picture producer is wired.
//
// Why stub handlers: the binary route itself is served by the
// remote REF handlers (internal/remote chat_wire_image_routes.go,
// the bridge_binary.go / instance_binary.go precedent — GET bytes
// ride result.file, PUT bytes arrive over the files channel), which
// dispatch intercepts BEFORE the Router. The Router registrations
// here are what the local control socket and any non-REF caller
// reach, and they answer the honest unsupported 400: this host's
// JSON Router cannot carry image bytes or a Content-Type. They also
// make the manifest gate in WithChatHistoryCapabilities
// (baselineRouteServedLocked) truthful exactly when the REF batch
// lands.
//
// Announcement contract (same discipline as WithAttachmentBinaryREF
// and the instance-transfer REF seam): call
// WithChatWireChannelPicture ONLY in the same wiring batch that
// (1) adds the REF dispatch block in remote rpc.go and (2) calls
// Glue.SetChatWireChannelPicture with the SAME producer instance.
// Calling it earlier would announce a route that answers 400.
package teamapi

import (
	"context"
)

// chatWireChannelImageREFBody is the honest Router answer for the
// binary picture route (the REF handlers in internal/remote serve
// the WebRTC peers; nothing binary can ride the JSON Router).
func chatWireChannelImageREFBody(ctx context.Context, req Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return Result{}, errUnsupported("channel images are served over the binary bridge")
}

// WithChatWireChannelPicture registers GET/PUT/DELETE
// /v1/channels/image (ChannelImageRoute) with honest-400 handlers
// and announces channel-picture-v1 when picture is a usable
// producer. A nil picture registers the defs/routes but announces
// nothing. Idempotent. It returns the capability names this call
// announced, for the daemon to log.
func (r *Router) WithChatWireChannelPicture(picture *ChatHistoryChannelPicture) []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	routes := []Route{
		{Method: "GET", Pattern: ChannelImageRoute, Capability: ChannelPictureCapability, Handler: chatWireChannelImageREFBody},
		{Method: "PUT", Pattern: ChannelImageRoute, Capability: ChannelPictureCapability, Handler: chatWireChannelImageREFBody},
		{Method: "DELETE", Pattern: ChannelImageRoute, Capability: ChannelPictureCapability, Handler: chatWireChannelImageREFBody},
	}
	for _, route := range routes {
		upserted := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				upserted = true
				break
			}
		}
		if !upserted {
			r.routes = append(r.routes, route)
		}
	}
	r.ensureCapabilityDefLocked(ChannelPictureCapability, routeRefsOf(routes))

	if picture == nil || picture.Channels == nil || picture.Images == nil {
		return nil
	}
	r.setAnnouncedLocked(ChannelPictureCapability)
	return []string{ChannelPictureCapability}
}
