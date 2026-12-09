// Channel-picture hidden-agents repair (lane chat_final).
//
// The binary REF handlers in internal/remote build the
// producer Request by hand (chatWirePictureRequest) and cannot
// fill Request.HiddenAgents: the router's hidden set is
// unexported teamapi state, and Router.Dispatch — which fills
// it for JSON routes — is bypassed by the REF dispatch. The
// producer's visibility gate (channelVisibleTo, channels.go)
// therefore saw an empty hidden set on the REF path and treated
// every channel as visible (fail-open, registered in
// docs/lanes/chat_wire.md).
//
// ChatFinalHiddenPicture is the decorator the coordinator hands
// to Glue.SetChatWireChannelPicture instead of the raw
// producer: it snapshots the router's current hidden set into
// each request (the same per-request snapshot DispatchQuery
// takes) and delegates to the real ChatHistoryChannelPicture.
// The Router announce attach (WithChatWireChannelPicture) still
// takes the raw picture — its gate reads the producer fields —
// so both call sites share the one Inner instance.
package teamapi

import (
	"context"
)

// ChatFinalHiddenPicture decorates a ChatHistoryChannelPicture
// with the Router's hidden-agents snapshot. The zero value (nil
// Inner) delegates to a nil producer, which answers the
// producer's honest unsupported error.
type ChatFinalHiddenPicture struct {
	Inner  *ChatHistoryChannelPicture
	Router *Router
}

// ChatFinalHiddenPictureFor wraps picture with router's hidden
// snapshot source (either may be nil; a nil Router leaves each
// request untouched).
func ChatFinalHiddenPictureFor(picture *ChatHistoryChannelPicture, router *Router) ChatFinalHiddenPicture {
	return ChatFinalHiddenPicture{Inner: picture, Router: router}
}

// withHiddenSnapshot returns req carrying the router's current
// hidden set (a caller-provided snapshot is kept when the
// router has no hidden store).
func (p ChatFinalHiddenPicture) withHiddenSnapshot(req Request) Request {
	if p.Router == nil {
		return req
	}
	if set := p.Router.hiddenSet(); set != nil {
		req.HiddenAgents = set
	}
	return req
}

// GetImage delegates with the hidden snapshot injected.
func (p ChatFinalHiddenPicture) GetImage(ctx context.Context, req Request, channelID, version string) ([]byte, string, error) {
	return p.Inner.GetImage(ctx, p.withHiddenSnapshot(req), channelID, version)
}

// PutImage delegates with the hidden snapshot injected.
func (p ChatFinalHiddenPicture) PutImage(ctx context.Context, req Request, channelID, contentType string, data []byte) (map[string]any, error) {
	return p.Inner.PutImage(ctx, p.withHiddenSnapshot(req), channelID, contentType, data)
}

// DeleteImage delegates with the hidden snapshot injected.
func (p ChatFinalHiddenPicture) DeleteImage(ctx context.Context, req Request, channelID string) (map[string]any, error) {
	return p.Inner.DeleteImage(ctx, p.withHiddenSnapshot(req), channelID)
}
