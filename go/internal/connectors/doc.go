// Package connectors is the Go host's connector surface (P3 item 4,
// Conectores #14): GitHub via device flow, messaging drivers
// (Slack/Discord/Telegram/WhatsApp), and channels pass-through.
//
// Sources of truth (see docs/go-migration-prompt.md):
//   - Contracts: packages/contracts/src/team-protocol/connectors-v1.ts
//     (capability `connectors-v1`, 12 routes) and
//     whatsapp-connector-v1.ts (capability `whatsapp-connector-v1`,
//     13 routes), fork pin e65d5921e7. WhatsApp has no `status` route;
//     the app probes `link/state` instead.
//   - Reference behavior: the Bun host (src/main/github-device-flow.ts,
//     github-connector-service.ts, github-connector-config.ts,
//     team-api/route-connectors.ts in the fork, same pin).
//   - Blueprint: the Rust host's honest-disconnected shapes
//     (branch `rust`, crates/openbot-features-c/src/connectors.rs).
//
// Announcement: both capabilities are announced when the daemon wires
// the service (Router.WithConnectors), following the Bun gate
// (team-api-server.ts:3643-3645, fork pin e65d5921e7): the Bun headless
// host announces connectors-v1 and whatsapp-connector-v1 whenever the
// connectors service object exists — with no stored token, no relay
// and no linked WhatsApp number. The routes answer honest shapes in
// that state (GitHub disconnected/available, empty messaging
// overview, idle WhatsApp link), so the service object itself is the
// producer. Credentials only change the answers, never the
// announcement. One follow-up stays open: WhatsApp linking needs a
// Baileys runtime this host does not have yet. Messaging connect pages
// ride CentralAuth since the authorize lane: Slack/Discord authorize
// (/v2/slack/authorize, /v2/discord/authorize) with a fresh P-256
// grant keypair, Telegram link creation, and complete opens the
// sealed grant and creates the connection. The Slack bot token is
// sealed in openbot-messaging-credentials-v1.json (Bun envelope
// shape) and restored on boot. The Telegram link is only issued
// when the telegram ingress is ready (Registry.TelegramReady);
// the ingress lives in internal/ingress and the daemon wires its
// Available() here and its OnDelivery to
// Registry.HandleTelegramDelivery, which records only a bounded
// delivery summary (no update body, no link code) and creates the
// connection from a /start update (LinkTelegramChat, telegram_link.go:
// ensure, getMe best-effort, sealed credentials, enabled + connected;
// the code is never matched against the pending lease — Bun does not
// match it either). Disconnect asks the bot to leave the chat through
// the ingress (leaveChat, best-effort). The Signal ingress now
// also consumes the Slack and Discord route tickets: one socket
// serves all three platforms (Bun #issueOpening), the hello
// carries the slack, discord and telegram tickets, and the
// ingress dispatches slack-delivery (answered with a
// slack-delivery-result — 404 unknown team, 200 disabled, 400 bad
// body, 404 wrong app, 200 delivered), discord-session (the relay
// session token + guilds, enabling DiscordCall) and
// discord-delivery to the registry, which records each delivery
// (bounded, last 10, no bodies) and routes it to the connection.
// The Discord transport is live: HandleDiscordDelivery parses the
// discord-delivery body (discord-events.ts), dedups message and
// interaction ids (cap 2_000), runs the turn in a goroutine off
// the read loop on the channel's link thread, and answers through
// DiscordCall with the guild's driver (discord-driver.ts:
// createMessage/editMessage/deleteMessage/react/interactionReply,
// markdown posted as-is, chunked at 1_960 units, rate-limit
// retries up to 3 times on the typed ingress.DiscordAPIError);
// approval and stop taps resolve against the shared pending
// registries, and `removed` marks the connection invalid_token.
// What the Discord transport still needs: the reply/history
// context text for turns (Bun adapter.history feeds the prompt
// context; the Go history lookup only feeds files so far).
// Inbound Discord files are downloaded first — a plain GET of the
// signed CDN URL (Bun DiscordAdapter.download, NOT through the
// Signal relay, with no Authorization header) into attachment
// drafts — including the files of earlier messages in the channel
// (Bun #receive: own files, then earlier files from the live
// channel history when the message has none of its own).
// HandleSlackDelivery parses the Events API / interactivity body
// (slack-events.ts), checks the app id, dedups by event_id, runs
// the turn in a goroutine off the read loop and answers through
// the Slack Web API with the sealed bot token; approval and stop
// taps resolve against the shared pending registries. Inbound
// Slack files are downloaded first — a direct GET of the
// url_private_download with the bot token (Bun
// SlackWebApi.download, NOT through the Signal relay) into
// attachment drafts — and ride the turn; a file that does not
// arrive stays a name in the text, with the Bun note saying why.
// The daemon wires SlackReady/DiscordAvailable/DiscordCall and
// the OnSlackDelivery/OnDiscordDelivery handlers here. The
// Telegram transport is live since the transport lane:
// HandleTelegramDelivery falls through to deliverTelegramUpdate
// (message → orchestrator turn → sendMessage reply, callback,
// removal, rename) and the driver is registered at link/load so
// Registry.Send delivers; Registry.TurnRunner is wired by the
// daemon to the turn driver (first task thread, the fallback when
// the threads store is not wired), and Registry.TurnRunnerToThread
// with Registry.MessagingThreads (per-chat threads in
// projection_messaging_threads) run the turn on the chat's own
// thread. Inbound files are downloaded first (getFile through the
// ingress call, then the relay download into attachment drafts,
// Bun #download) and ride the turn as drafts; a file that does
// not arrive stays a name in the text, with the Bun note saying
// why, and the turn still runs. Pending approvals ride the same
// transport: when a turn raises session/request_permission, the ACP
// client holds it (600s TTL) and calls Registry.HandlePendingApproval
// through acp.Client.OnPending; the registry posts an approval card
// with Approve/Deny buttons to the chat that started the turn (the
// origin is recorded when the turn starts) and resolves taps
// against the in-memory token registry (Bun #approvals), answering
// the held request through Registry.ApprovalResponder and editing
// the card with the outcome. A tap with no live token edits the
// card with the "no longer active" text; a tap by anyone but the
// user who started the turn is dropped. A turn also posts a
// working status message ("Working on it…") with a Stop button
// (Bun "started" activity): the tap interrupts the agent's running
// turn, and only the user who started the turn may tap it. When
// the turn ends, the working message is edited into the answer
// (posted as a new message, with the working message deleted, when
// the reply mentions a user or the edit fails), edited to
// "Stopped." on interrupt, or deleted on failure or an empty reply.
// The daemon wires TurnInterrupt to the turn driver. Progress
// updates during the turn (Bun replaces the status text) have no
// producer here: the turn runner does not stream progress to the
// transport. The daemon installs OnPending on every per-turn
// ACP client (turns.Options.NewClient); the tap answers through
// the request's own client (PendingRequest.Respond) — the
// daemon's long-lived ACP client never runs turns, so answering
// through it would never reach the held request. ApprovalResponder
// is the test seam for the same answer. Questions (non-permission
// prompts) never get a card.
//   - The GitHub verification URI is returned to the app so the user can
//     open it; the host never opens a browser and never logs the device
//     code (only the user code and the verification URI are loggable).
//   - No real credential appears in tests: the GitHub flow is tested
//     against an httptest server and the token store is in-memory or a
//     temp-dir file. Disconnect revokes the Slack bot token via
//     auth.revoke (best-effort, before the sealed credentials are
//     cleared), through Registry.SlackAPI; Discord has no token to
//     revoke on disconnect.
package connectors
