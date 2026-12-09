// Package ingress is the Go host's Signal ingress socket for
// Telegram, Slack and Discord (P3 item 4, Conectores #14
// follow-up): the minimal SignalIngress of the Bun host.
//
// Sources of truth (see docs/go-migration-prompt.md):
//   - Bun: src/main/signal-ingress.ts (fork pin e65d5921e7) — socket
//     lifecycle, hello with the route tickets, ready/capabilities,
//     telegram-delivery, telegram-call, ingress-routes retry,
//     slack-delivery (+ result), discord-session/discord-delivery
//     and the relay Discord API call.
//   - Server: remote/api/src/signal-service.ts (same pin) — the
//     server grants the "telegram" capability to any ingress peer
//     when Telegram is configured server-side, so Available() is
//     online + capability, not route-dependent; the route ticket only
//     decides whether telegram updates are delivered to this socket.
//     There is no server capability for Slack or Discord:
//     SlackAvailable/DiscordAvailable are route-based (hello
//     carried the ticket) — Discord also needs a live session,
//     whose token authenticates relay API calls.
//   - Contracts: packages/contracts/src/signal-protocol/messages.ts
//     and decode.ts (same pin) — hello, telegram-call,
//     ingress-routes, telegram-delivery, telegram-call-result,
//     ingress-routes-result, ingress-resume, slack-delivery,
//     discord-session, discord-delivery; discord-route.ts
//     (DISCORD_API_PATH, DISCORD_ROUTE_GUILDS_LIMIT) and
//     discord-api.ts (decodeDiscordDelivery).
//
// One socket serves all three platforms, like Bun: the hello
// carries the slack, discord and telegram route tickets. Slack
// and Discord routes are required at opening (Bun #issueOpening
// fails the whole opening when a required route cannot be
// issued); only the telegram route is optional, with a background
// retry. The Bun ingress also serves webhooks, GitHub and the
// watch relay over the same socket. This host does not: the phone
// bridge (internal/remote + internal/webrtc) already owns the host
// peer, and this ingress exists to receive messaging updates and
// to unlock the links (Registry.TelegramReady/SlackReady/
// DiscordReady).
//
// Resume grants are not implemented: every reconnect re-issues the
// bootstrap ticket and the routes (the hello omits
// ingressResume), so reconnects cost extra CentralAuth calls
// and lose nothing else. The ingress never logs a ticket, a token,
// a link code or a delivery body: delivery logs carry only the
// team/guild/chat id and the kind.
package ingress
