package connectors

import (
	"context"
	"fmt"
	"sync"
)

// Channel is one pass-through route: a named channel the app addresses
// that forwards to one platform driver. Channels hold no secret: only
// routing (platform, workspace, target).
type Channel struct {
	// ID is the channel id the app addresses.
	ID string `json:"id"`
	// Name is the display name.
	Name string `json:"name"`
	// Platform is the driver platform (slack, discord, telegram,
	// whatsapp).
	Platform string `json:"platform"`
	// WorkspaceID is the platform workspace the channel belongs to.
	WorkspaceID string `json:"workspaceId"`
	// Target is the destination on the platform: a channel, chat, or
	// group id, depending on the driver.
	Target string `json:"target"`
	// Enabled gates routing: a disabled channel refuses to send.
	Enabled bool `json:"enabled"`
}

// ChannelRouter is the channels pass-through: it resolves a channel id
// to its platform driver and forwards the message. Ingress from the
// central relay resolves the same way in reverse: FindChannel locates
// the channel an inbound message belongs to, and the host decides
// delivery to an agent.
type ChannelRouter struct {
	registry *Registry
	whatsapp WhatsAppMessageSender

	mu       sync.Mutex
	channels map[string]*Channel
}

// NewChannelRouter builds a router over a messaging registry and the
// WhatsApp service. Either may be nil when that surface is unused;
// routing to it then answers an honest error.
func NewChannelRouter(registry *Registry, whatsapp WhatsAppMessageSender) *ChannelRouter {
	return &ChannelRouter{
		registry: registry,
		whatsapp: whatsapp,
		channels: map[string]*Channel{},
	}
}

// AddChannel registers a channel. The platform must be one the router
// knows (slack, discord, telegram, whatsapp).
func (r *ChannelRouter) AddChannel(ch Channel) error {
	if ch.ID == "" {
		return errInvalid("channel id must not be empty")
	}
	switch ch.Platform {
	case "slack", "discord", "telegram", "whatsapp":
	default:
		return errInvalid("unknown channel platform")
	}
	if ch.Target == "" {
		return errInvalid("channel target must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := ch
	r.channels[ch.ID] = &cp
	return nil
}

// RemoveChannel drops a channel. Unknown ids answer 404.
func (r *ChannelRouter) RemoveChannel(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.channels[id]; !ok {
		return errNotFound("channel not found")
	}
	delete(r.channels, id)
	return nil
}

// ListChannels returns the registered channels (an empty list, never
// null, when there are none).
func (r *ChannelRouter) ListChannels() []Channel {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Channel, 0, len(r.channels))
	for _, ch := range r.channels {
		out = append(out, *ch)
	}
	return out
}

// FindChannel locates the channel an inbound message belongs to, by
// platform, workspace, and target. The host uses it to route relay
// ingress to an agent.
func (r *ChannelRouter) FindChannel(platform, workspaceID, target string) (*Channel, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ch := range r.channels {
		if ch.Platform == platform && ch.WorkspaceID == workspaceID && ch.Target == target {
			cp := *ch
			return &cp, nil
		}
	}
	return nil, errNotFound("no channel for this target")
}

// Route forwards a message through a channel's driver. Unknown
// channels answer 404; disabled channels and unconfigured drivers
// answer an honest 400.
func (r *ChannelRouter) Route(ctx context.Context, channelID string, msg OutgoingMessage) (string, error) {
	r.mu.Lock()
	ch, ok := r.channels[channelID]
	r.mu.Unlock()
	if !ok {
		return "", errNotFound("channel not found")
	}
	if !ch.Enabled {
		return "", errUnsupported(fmt.Sprintf("channel %s is disabled", channelID))
	}
	msg.To = ch.Target
	if ch.Platform == "whatsapp" {
		if r.whatsapp == nil {
			return "", errUnsupported("whatsapp is not configured on this host")
		}
		return r.whatsapp.Send(ctx, ch.WorkspaceID, msg)
	}
	if r.registry == nil {
		return "", errUnsupported("messaging is not configured on this host")
	}
	return r.registry.Send(ctx, Platform(ch.Platform), ch.WorkspaceID, msg)
}
