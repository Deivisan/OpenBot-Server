// Package ingress is the Go host's Signal ingress socket for Telegram
// (P3 item 4, Conectores #14 follow-up): the minimal SignalIngress of
// the Bun host, telegram-only.
//
// Sources of truth (see docs/go-migration-prompt.md):
//   - Bun: src/main/signal-ingress.ts (fork pin e65d5921e7) — socket
//     lifecycle, hello with the route ticket, ready/capabilities,
//     telegram-delivery, telegram-call, ingress-routes retry.
//   - Server: remote/api/src/signal-service.ts (same pin) — the
//     server grants the "telegram" capability to any ingress peer
//     when Telegram is configured server-side, so Available() is
//     online + capability, not route-dependent; the route ticket only
//     decides whether telegram updates are delivered to this socket.
//   - Contracts: packages/contracts/src/signal-protocol/messages.ts
//     and decode.ts (same pin) — hello, telegram-call,
//     ingress-routes, telegram-delivery, telegram-call-result,
//     ingress-routes-result, ingress-resume.
//
// The Bun ingress also serves Slack, Discord, webhooks, GitHub and
// the watch relay over the same socket. This host does not: the phone
// bridge (internal/remote + internal/webrtc) already owns the host
// peer, and this ingress exists only to receive Telegram updates and
// to unlock the Telegram link (Registry.TelegramReady). Slack and
// Discord route tickets (IssueSlackRoute/IssueDiscordRoute) still
// have no consumer; their ingress drivers are a later lane.
//
// Resume grants are not implemented: every reconnect re-issues the
// bootstrap ticket and the telegram route (the hello omits
// ingressResume), so reconnects cost two extra CentralAuth calls
// and lose nothing else. The ingress never logs a ticket, a token,
// a link code or an update body: delivery logs carry only the chat
// id, the bot id and the linked flag.
package ingress
