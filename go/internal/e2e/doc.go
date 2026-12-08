// Package e2e is the offline remote end-to-end harness for the Go host.
//
// It mirrors the Rust remote-e2e (branch `rust`,
// `rust/openbot-headlessd/tests/remote-e2e.sh`, with the fake account/Signal
// in `examples/fake_account_signal.rs` and the phone simulator in
// `examples/app_sim.rs`): a fake account + Signal gateway (FakeSignal) issues
// ES256 tickets and relays WebRTC signalling, while the Phone plays the app
// (pair -> auth -> rpc -> streaming chat -> attachment -> interrupt) against
// a Host assembled in-process from the merged Go packages (webrtc bridge +
// teamapi dispatcher + store + ACP client).
//
// The Host glue (host.go) is test harness code, not production: it wires the
// bridge to the dispatcher and fills the routes the Router does not serve
// yet with reference handlers (compatibility, conversation-page, messages,
// interrupt, attachments). Each reference handler is marked and is the
// contract the production route table / daemon wiring must adopt. The live
// test (TestRemoteE2E) is the P2 gate; it skips in the sandbox (UDP sendto
// is blocked there, pion has no ICE over TCP) and runs in CI, where UDP
// works. The Signal/state logic is covered by hermetic tests that run
// without UDP (fake Signal relay, ES256 tickets, auth crypto, RPC dispatch,
// file chunk codec).
//
// Nothing here talks to the internet or to a real account. Tickets are
// ES256 JWTs signed with a P-256 key generated at startup (never
// committed); the Ed25519 host/client identities are generated per run.
package e2e
