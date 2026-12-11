# Wave 4 — streaming path and the two known bugs

You reported: (a) a session shows as down when it is not, (b) streaming of actions seems to lose packets.
Both have a concrete candidate in the code. These are **hypotheses backed by code evidence, not
reproduced** — nothing was run against a device or a peer.

## CR-030 — live events can be dropped by a lossy broadcast after sequence numbers are assigned
- Severity: high (candidate for bug b).
- Where: `crates/openbot-headlessd/src/remote.rs` ~359 and ~405-415; `openbot-core/src/rpc_shared.rs` ~3250-3270.
- Evidence:
  1. `event_frame()` assigns a contiguous `sequence` at emission time; the comment says "the client errors
     on any gap, so sequences are never skipped".
  2. The frames then go through `tokio::sync::broadcast::channel(256)`. When a subscriber falls behind,
     `recv()` returns `Lagged(skipped)` and the code only logs `live events lagged skipped=N` and continues.
     The skipped frames are gone and nothing triggers the `event-reset` mechanism that `signal.rs` uses for its own drops.
  3. A slow phone link plus a fast model stream (many small deltas) is exactly when 256 queued frames overflow.
- Expected effect: a sequence gap on the events channel -> client error/reconnect or missing text.
- Fix options (pick one): allocate the sequence per connection at forward time; or on `Lagged` mark
  `reset_pending` so the next frame is preceded by `event-reset{nextSequence}`; or replace the broadcast
  with a bounded per-connection queue that coalesces consecutive text deltas instead of dropping them.
- Verify: a test that publishes > 256 events with a stalled consumer and asserts the client-visible
  stream has no unsignalled gap (either all frames, or an `event-reset` first).

## CR-031 — "session down" state is derived from the first app message, not from authentication
- Severity: medium (candidate for bug a).
- Where: `remote.rs` ~443-480.
- Evidence: `signal_connected = true` is set only when the first message arrives from the app
  (`announced`), although `signal.rs` already raises `InternalEvent::Authenticated`. Until the phone sends
  something the state says "waiting for the app". After the peer leaves but the signal task is still alive,
  `signal_connected` stays `true` (it is only cleared when the whole signal task ends). So the flag is wrong in both directions.
- Fix: expose authenticated/peer-closed events from `openbot-signal` to `remote.rs` and derive the state from them;
  keep a last-activity timestamp for the panel.
- Verify: test with the fake signal server (`examples/fake_account_signal.rs`): connect+auth without messages -> connected; peer closes -> not connected, without the signal task ending.

## CR-032 — unbounded channels on the streaming path
- Severity: low-medium.
- Where: `signal.rs` ~2001-2026 (`signal_tx`, `reader_tx`, `internal_tx`), `acp.rs` chunk channels, `main.rs` ~240.
- Why: only `app_tx`/`rpc_tx` are bounded (64). A stalled peer grows memory without limit on an Android device.
- Fix: bound them (or cap bytes) and define the overflow policy explicitly, together with CR-030.

## CR-033 — reconnect loop has fixed sleeps and no backoff
- Severity: low. `remote.rs`: 5 s after a signal end, 10 s after a ticket failure, no jitter or growth, and each retry fetches a bearer and a ticket.
- Fix: exponential backoff with jitter and a cap; reset on a successful authentication.

## Not reviewed
`openbot-queue` internals (`queue.rs`, `worker.rs`), `acp.rs` process lifecycle, interrupt/retry paths. The CHANGELOG
lists recent queue timeout fixes; they deserve an independent read with the tests.
