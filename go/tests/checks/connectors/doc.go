// Package connectorscheck is the hermetic check for the connectors
// surface (P3 item 4, Conectores #14), the Go equivalent of
// packages/server-headless/scripts/connectors-check.ts (fork pin
// e65d5921e7).
//
// The Bun check boots the real host and drives HTTP routes. The Go host
// daemon does not wire the Team API yet, so this check exercises the
// real service layer in-process on scratch userData, with httptest
// servers standing in for GitHub and the central relay: no network, no
// real accounts, no credentials.
//
// What it proves:
//  1. GitHub status answers the honest disconnected shape (available,
//     state=disconnected, no login, install/revoke URLs derived from
//     the app slug) with no token and no network.
//  2. The device flow mints a user code + verification URI (the
//     device code itself is never exposed), is idempotent while a
//     grant is pending, and cancels back to disconnected.
//  3. Polling authorizes, stores the token, and the status becomes
//     connected with the login; repositories list through the token,
//     and a 401 drops the token back to an honest refusal.
//  4. Messaging overviews are empty (never null) on a fresh registry;
//     the webhook driver sends through a mock endpoint and refuses
//     honestly with no endpoint; connect pages mint a URL + nonce
//     only with a relay configured, and a grant completes once.
//  5. Channels list empty on a fresh router and route through the
//     registered driver, rewriting the destination to the channel
//     target; unknown/disabled channels refuse honestly.
//  6. WhatsApp answers the honest idle shape with no runtime: empty
//     overview, link idle, link/send/reconnect refused.
//
// Route-level behaviour (400 without capability, login, control
// socket) belongs to the wiring step: the routes are not in the Go
// daemon yet. The capability definitions are added to the teamapi
// manifest by the coordinator at merge time (see the connectors
// package doc.go); this check proves the services never claim a
// capability they cannot serve.
package connectorscheck
