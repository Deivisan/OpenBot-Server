# Contract spec — index of sources

This file is the entry point for the contract a release must meet. It does
not duplicate the sources: each section names the authoritative document or
code, so there is exactly one place to update per fact. Current state
(hosts, branches, CI, version): [`README.md`](README.md) in this directory.

## Hosts and selection

- Rust host (this branch, host of record): `rust/openbot-headlessd`, version
  **0.0.5** (Cargo workspace version is the single source;
  `OPENBOT_HEADLESS_VERSION` defaults to `0.0.5-headless`).
  `module/module.prop` and the local AArch64 bundle are also 0.0.5;
  published binaries are still 0.0.4 until a release is tagged.
- Bun host: pinned fork `Deivisan/openbot` @ `7ca17a9b41`
  (`packages/server-headless`), protocol reference and rollback. Pin rules:
  [`REPOS.md`](REPOS.md).
- Go host: diverged `go` branch, paused 2026-12-09, not merged, no
  merge/archival decision recorded. It is not part of this contract until
  that decision exists.
- Selection: `openbot-host-mode rust|bun`; the controller launches the host
  named by `OPENBOT_HEADLESS_HOST_BIN` and finds it via
  `OPENBOT_HEADLESS_HOST_MATCH`. Never two hosts on one `control.sock`.

## Control socket (local)

Unix socket in the control dir (`OPENBOT_HEADLESS_CONTROL_DIR`, default
`/run/openbot-headless`), JSON/`key=value` over HTTP on the socket. Routes
(`GET /v1/status|health|metrics|models|logs`, `POST /v1/model|chat|cancel`)
and their shapes: [`../rust/openbot-headlessd/README.md`](../rust/openbot-headlessd/README.md)
§"Local control socket". `/v1/status` answers without the agent, the chroot
or a database — that promise is part of the contract.

## CLI verbs

- Controller: `openbot-headless start|stop|restart|status [--json]|metrics|logs`.
- Panel adapter: `openbotctl <verb> [--json] [--bg]` — one line of JSON out
  (the WebUI bridge only reliably returns single-line output); `--bg` answers
  immediately and writes `last-action.json`. Boundaries:
  [`architecture.md`](architecture.md) §Contracts.
- Host binary: `--version`/`--help` print and exit **before** binding; an
  unknown argument exits **2**; it refuses to take a socket from a live host
  and exits non-zero instead of replacing it. Details:
  `../rust/openbot-headlessd/README.md` §"Safety and lifecycle".

## Status JSON / status fields

Status is a contract: new fields are additive; never rename a field the
panel reads (`../AGENTS.md`). Fields the panel/controller rely on include
`version`, `host_impl` (`rust|bun`), `agent_state`
(`starting|ready|failed|idle`), `config_loaded`, `rss_mb` (whole tree,
historical meaning), `host_rss_mb`, `tree_rss_mb`, `stale`, `remote_signal`,
`remote_peers` and `loopback` (`remote` kept as a compatibility alias).
Free-text values split on the first `=` only. Device-side expectations:
[`test-gates/03-verify-on-device.md`](test-gates/03-verify-on-device.md).

## Remote protocol and capabilities

- Wire protocol (Signal/WebRTC, Ed25519 auth, `rpc`/`events`/`files`
  channels, sequencing, honest shapes): [`rust-remote-protocol.md`](rust-remote-protocol.md).
- **Capability rule:** a capability is advertised in
  `GET /v1/compatibility` only when every route behind it exists **and** it
  has a real producer/consumer — no announcing CRUD that does nothing in the
  turn. Enforced by `scripts/check-capability-routes.py` (guard PASS at
  `4b9822a`: 134 capabilities, 217 routes; 2026-12-12 local review: 135
  capabilities, 248 routes; 38 v0.88 contract routes without a dispatch arm,
  all unadvertised). The advertised array lives in
  `rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs` and is the source of
  truth; counts and method: [`../README.md`](../README.md#completion),
  [`measured.md`](measured.md).
- Peers below protocol 9 get `client_update_required` (426) by design; there
  is no down-conversion. Absent surfaces stay unannounced or answer an
  honest 400 — see [`limitations.md`](limitations.md).

## Verification contract

`scripts/verify-headless.sh` is the PC gate script (shell/panel/controller,
build, clippy `-D warnings`, capability guard, `cargo test`, fmt, smoke, ACP,
offline remote e2e; `--fork` adds the Bun-host gates, `--fast` skips the
remote e2e). A release needs that gate green **with the output recorded**
([`RELEASES.md`](RELEASES.md)) — and at the current HEAD it is not yet green:
3/8 crates confirmed in GitHub Actions, 6/8 `cargo check` in review, the
rest owed on the owner's PC per [`compile-handoff.md`](compile-handoff.md)
(pin `4b9822a`, C compiler required for the bundled SQLite).
