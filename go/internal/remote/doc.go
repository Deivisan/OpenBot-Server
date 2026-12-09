// Package remote is the production glue between the WebRTC bridge
// (internal/webrtc) and the Team API router: peer authentication, RPC
// dispatch, event broadcast, file transfers and the Signal lifecycle.
//
// It ports the e2e harness glue (internal/e2e/host.go) to production:
// the same wire shapes (Team v2 auth transcript, http.request frames,
// event frames, file chunks) but against the real daemon pieces — the
// teamapi Router, the turns.Driver and the files.Store — instead of the
// stub ACP client and the in-memory attachments.
//
// Live voice is OUT of scope: the owner removed the Codex live-voice
// delegation from the mission on 2026-12-08 (commit 84d22ff; the Codex
// realtime endpoint answers 404 for ChatGPT Go, and the "only opencode"
// rule holds without exception). This package never references the
// Codex relay and emits no live-voice events.
//
// The glue owns one bridge host (peer id "host") and one Signal socket.
// The socket lifecycle follows the Rust remote loop: register when
// signed in, take a ticket, connect; a closed socket reconnects with a
// FRESH ticket (the bridge's internal reconnect reuses the same token,
// so the glue pre-empts it by calling Connect again, which closes the
// old host and cancels its reconnect timer). Terminal Signal errors
// become phase "error" and retry after 10s instead of stopping (a
// deviation from the fork, which stops; it matches the Rust retry loop).
package remote
