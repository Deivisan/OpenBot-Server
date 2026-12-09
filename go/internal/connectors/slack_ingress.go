package connectors

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// Slack ingress seam — binding the relay socket to the registry
// (Bun: SignalIngress slack-delivery dispatch in signal-ingress.ts
// #dispatch, fork pin e65d5921e7; the transport itself is
// slack-events-transport.ts SlackEventsTransport.deliver).
//
// The relay transport exists on both sides now: internal/ingress
// opens one Signal socket for Telegram, Slack and Discord (the
// hello carries the three route tickets, Bun #issueOpening) and
// dispatches slack-delivery to OnSlackDelivery, answering the
// relay with a slack-delivery-result built from the handler's
// SlackAnswer. This file is only the narrow binding seam between
// that socket and this registry, mirroring how the daemon wires
// Telegram (ingress.OnDelivery in a goroutine,
// Registry.HandleTelegramDelivery) with one Slack difference: the
// relay expects a result for every delivery (it retries
// otherwise), so the Slack handler runs synchronously in the
// ingress read loop. HandleSlackDelivery is built for that: it
// only parses, routes and records (the message turn and the stop
// tap run in goroutines inside it), so the read loop never waits
// on a turn or a Slack HTTP call.
//
// The callback carries no context (it is invoked from the socket
// read loop), so the handler starts from context.Background() —
// the socket entry point is the top of this call chain, exactly
// like the daemon's Telegram wiring. A later cancellation seam
// belongs to the ingress, not to this binding.
//
// Coordinator wiring (daemon.go, registry/ingress block): replace
// the inline closures with
//
//	svc.Messaging.AttachSlackIngress(ing)
//	svc.Messaging.AttachDiscordIngress(ing)
//
// AttachSlackIngress also wires Registry.SlackReady from
// ing.SlackAvailable, so the connect gate and the delivery
// handler always come from the same socket.

// SlackIngressHandler returns the ingress OnSlackDelivery handler
// for this registry: every delivery is answered synchronously
// with the status HandleSlackDelivery decides (200 delivered or
// ignored, 400 bad payload, 404 unknown team or wrong app). A nil
// handler on the ingress would answer 503 instead, like Bun when
// the messaging service has no transport for the workspace.
func (r *Registry) SlackIngressHandler() func(ingress.SlackDelivery) ingress.SlackAnswer {
	if r == nil {
		// No registry, no transport: answer 503 like Bun when the
		// messaging service has no transport for the workspace,
		// instead of panicking in the socket read loop.
		return func(ingress.SlackDelivery) ingress.SlackAnswer {
			return ingress.SlackAnswer{Status: 503}
		}
	}
	return func(d ingress.SlackDelivery) ingress.SlackAnswer {
		return r.HandleSlackDelivery(context.Background(), d)
	}
}

// AttachSlackIngress binds a relay ingress socket to this
// registry: SlackReady reports the socket's SlackAvailable check,
// and OnSlackDelivery answers every slack-delivery through
// HandleSlackDelivery. A nil socket is a no-op (signed-out or
// test hosts without an ingress keep the honest disconnected
// shapes).
func (r *Registry) AttachSlackIngress(ing *ingress.Ingress) {
	if r == nil || ing == nil {
		return
	}
	r.SlackReady = ing.SlackAvailable
	ing.OnSlackDelivery = r.SlackIngressHandler()
}
