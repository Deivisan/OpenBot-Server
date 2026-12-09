package connectors

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// Discord ingress seam — binding the relay socket to the registry
// (Bun: SignalIngress discord-session/discord-delivery dispatch
// in signal-ingress.ts #dispatch, fork pin e65d5921e7; the
// transport itself is discord-transport.ts DiscordTransport).
//
// The relay transport exists on both sides now: internal/ingress
// opens one Signal socket for Telegram, Slack and Discord (the
// hello carries the three route tickets, Bun #issueOpening),
// hands the session token to DiscordCall, and dispatches
// discord-delivery to OnDiscordDelivery. This file is only the
// narrow binding seam between that socket and this registry,
// mirroring how the daemon wires Telegram
// (ingress.OnDelivery in a goroutine,
// Registry.HandleTelegramDelivery): unlike Slack there is no
// result to send back, so the Discord handler runs in a goroutine
// off the read loop and never stalls the socket while a turn
// runs. HandleDiscordDelivery routes by kind (message → turn in a
// goroutine on the channel's link thread, interaction → approval
// or stop resolution, removed → invalid_token) and drops unknown
// or disabled guilds honestly.
//
// The callback carries no context (it is invoked from the socket
// read loop), so the handler starts the goroutine from
// context.Background() — the socket entry point is the top of
// this call chain, exactly like the daemon's Telegram wiring,
// and the turn deliberately outlives the callback that spawned
// it. A later cancellation seam belongs to the ingress, not to
// this binding.
//
// Self/bot loop prevention: Bun has no bot/self filter in
// DiscordTransport.deliver — discordInboundMessage takes every
// delivered message (the relay delivers only messages the bot can
// read, and the bot's own posts never come back as deliveries
// through this path). The Go transport mirrors that exactly; no
// filter is invented here. (Slack is different: SlackEventsTransport
// + slackInboundMessage drop bot_id messages and the bot's own
// user id, and the Go parser does the same.)
//
// Coordinator wiring (daemon.go, registry/ingress block): replace
// the inline closures with
//
//	svc.Messaging.AttachSlackIngress(ing)
//	svc.Messaging.AttachDiscordIngress(ing)
//
// AttachDiscordIngress also wires Registry.DiscordReady,
// Registry.DiscordCall and Registry.DiscordCallWithFile from the
// same socket, so the readiness gate, outbound calls and the
// delivery handler always belong to one session.

// DiscordIngressHandler returns the ingress OnDiscordDelivery
// handler for this registry: deliveries run in a goroutine off
// the socket read loop, like Telegram's. There is no answer to
// send back to the relay.
func (r *Registry) DiscordIngressHandler() func(ingress.DiscordDelivery) {
	if r == nil {
		// No registry, no transport: drop the delivery instead
		// of panicking in the socket read loop (Discord has no
		// result to answer with).
		return func(ingress.DiscordDelivery) {}
	}
	return func(d ingress.DiscordDelivery) {
		go r.HandleDiscordDelivery(context.Background(), d)
	}
}

// AttachDiscordIngress binds a relay ingress socket to this
// registry: DiscordReady/DiscordCall/DiscordCallWithFile come
// from the socket, and OnDiscordDelivery routes every
// discord-delivery through HandleDiscordDelivery. A nil socket
// is a no-op (signed-out or test hosts without an ingress keep
// the honest disconnected shapes).
func (r *Registry) AttachDiscordIngress(ing *ingress.Ingress) {
	if r == nil || ing == nil {
		return
	}
	r.DiscordReady = ing.DiscordAvailable
	r.DiscordCall = ing.DiscordCall
	r.DiscordCallWithFile = ing.DiscordCallWithFile
	ing.OnDiscordDelivery = r.DiscordIngressHandler()
}
