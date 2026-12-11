# Wave 3 — security (targeted read)

Scope actually read: control-socket setup (`openbot-headlessd/src/main.rs`), ticket/JWT verification and
nonce generation (`openbot-signal`), upload name handling (`openbot-core/src/files.rs`), process
stopping (`openbot-rpc/src/procs.rs`), provider probing (`provider_settings.rs`), plus workspace-wide greps
for `unsafe`, `Command::new`, listeners and certificate-check bypasses.

## Checked, no issue found
- The only listener in production code is a Unix socket; no TCP bind outside tests/examples.
- No `danger_accept_invalid_*` anywhere. TLS is rustls with webpki roots.
- `unsafe` appears once, in a test helper (`side_question.rs`, `extern "C" kill(pid, 0)`).
- JWT: algorithm pinned to ES256, `aud` required (`signal.rs`), header `alg` checked before key lookup.
- Nonces come from `/dev/urandom` (`random_b64url_32`).
- Upload names: `sanitize_name` keeps the basename and strips control chars; has a test for `../../etc/passwd`.
- `stop_process`: only SIGTERM, only verified descendants of the host, start-time re-check against pid reuse, runs in `spawn_blocking`.
- Provider probe: redirects refused, 1 MB body cap, timeout.

## CR-020 — control socket is created, then chmod'ed (race) and the chmod error is ignored
- Severity: medium.
- Where: `crates/openbot-headlessd/src/main.rs` ~457-458: `UnixListener::bind(&socket)?;` then
  `let _ = std::fs::set_permissions(&socket, 0o600)`.
- Why: between `bind` and `chmod` the socket has umask-derived permissions; if `set_permissions`
  fails it is silently ignored and the socket stays as created. The control directory is made with
  `create_dir_all` (default permissions), so it does not protect the socket either. These `/v1/*` routes
  (`chat`, `cancel`, `model`, `logs`) have no auth of their own; the file mode is the only gate.
- Fix: create the control dir `0700`; set `umask(0o077)` around `bind`; check the `chmod` result and
  refuse to start on failure.
- Verify: start the daemon under `umask 000` and check the socket is never observable with mode above `0600`; a test that forces chmod failure must abort startup.

## CR-021 — ticket verification refetches JWKS every time; no https or issuer enforcement
- Severity: low-medium.
- Where: `crates/openbot-signal/src/signal.rs` ~436-461.
- Why: each verification does a fresh HTTP GET of `/.well-known/jwks.json` (10 s timeout) — no cache, so
  latency and an external dependency on the hot path. `auth_api_url` is not required to be `https` (the
  e2e uses plain http on loopback), so a misconfigured production URL would trust keys fetched in clear.
  `Validation` sets `aud` but not `iss`.
- Fix: cache JWKS by `kid` with a short TTL and refresh-on-miss; require `https` unless the host is loopback; set the expected issuer.
- Verify: unit test with a counting fake JWKS server (one fetch for N verifications); test that a non-loopback `http://` URL is rejected.

## CR-022 — duplicated non-cryptographic `new_uuid`
- Severity: low.
- Where: `openbot-core/src/files.rs` `new_uuid` and `openbot-core/src/rpc_shared.rs` `new_uuid` (same xorshift/time/pid scheme, comment says "uniqueness, not secrecy").
- Why: two copies can drift; IDs are guessable. Fine as long as no ID is ever used as a bearer secret (none found in the places grep'd), but nothing prevents that later.
- Fix: one implementation using the OS RNG (`getrandom` crate), used by both.
- Verify: `grep -rn "fn new_uuid"` returns one definition.

## Not reviewed (highest value next)
`instance_transfer.rs` (2.9k lines: archive import/export, symlinks, secret filtering — recent commits
touched it), `mcp_servers.rs` (spawns user-configured commands), `crm_email.rs`, `secrets.rs`, pairing and
session-token storage permissions in `remote.rs`, `channels.rs`, `agent_transfer.rs`, `host_files.rs`.
