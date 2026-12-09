// Package pushcheck is the hermetic check for the push surface (P3
// item 2, Push #17 + badge Server #24), the Go equivalent of
// packages/server-headless/scripts/push-check.ts (fork pin e65d5921e7).
//
// The Bun check boots the real host and drives HTTP routes. The Go host
// daemon does not wire the Team API yet, so this check exercises the
// real service layer in-process on scratch userData, with a fake relay
// sender and a fake clock: no network, no FCM keys, no real phones.
//
// What it proves:
//  1. Seal: round-trip with a fixed nonce, tamper and wrong-server
//     refusals, unknown-kind and missing-field refusals, key/secret
//     validation, and the fitted seal staying under the relay limit.
//  2. Badge (Server #24): a positive unreadCount seals and opens,
//     zero omits the field, a negative count clamps to zero, and old
//     payloads without the field decode with count zero.
//  3. Service: register + notify to an away phone (sealed payload
//     content, relay shape, sound, timestamp), held events while the
//     phone is connected (flush on disconnect, drop on reconnect),
//     the flush timer, ResolveRequest dropping the answered held
//     event, retry then success, retry exhaustion, gone removing the
//     registration, mute, voice-call quiet, held TTL and held limit,
//     duplicate-token eviction, thread-replies persistence, iOS
//     tokenless skip, and honest behaviour with no host credential
//     or before Start.
//  4. File store: missing file loads empty, round-trip with away
//     forced on reload, the 500-registration cap keeping the last
//     entries, corrupt JSON swallowed, wrong version dropped, invalid
//     entries dropped.
//  5. Central relay: the Android/iOS routes and merged machine-token
//     body against an httptest server, 410 mapping to gone, 5xx and
//     transport failures as errors, and honest refusals without a
//     base URL or machine token.
//
// Route-level behaviour (push registration routes, login, control
// socket) belongs to the wiring step: the registration routes need
// peer/session context from the bridge, which does not exist in Go
// yet. The service never computes the badge count itself — the daemon
// supplies the snapshot from teamapi read states; this check proves
// the sealed transport of that snapshot.
package pushcheck
