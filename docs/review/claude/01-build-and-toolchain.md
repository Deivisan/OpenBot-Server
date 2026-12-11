# Wave 1 — build, toolchain, lockfile

Six of eight workspace crates pass `cargo check` with a current toolchain. One real build-gate
defect (stale `Cargo.lock`) and no toolchain pin.

## CR-001 — `Cargo.lock` is stale (`--locked` fails)
- Severity: medium (CI does not use `--locked`, so it is hidden).
- Evidence: `cargo fetch --locked` in `rust/openbot-headlessd` fails ("cannot update the lock file").
  `cargo fetch` rewrites it: the `openbot-features-b` lock entry lists `openbot-queue` and
  `openbot-signal`, but that crate's manifest declares neither and its source has no
  `openbot_queue` / `openbot_signal` use.
- Fix: regenerate and commit the lock, add `--locked` to CI cargo steps.
- Verify: `cargo fetch --locked` exits 0.

## CR-002 — no toolchain pin; lockfile v4 needs cargo >= 1.78
- Severity: medium.
- Evidence: `Cargo.lock` is `version = 4`; Ubuntu 24.04 packaged cargo is 1.75 and cannot read it.
  CI uses floating `dtolnay/rust-toolchain@stable`. No `rust-toolchain.toml`, no `rust-version`.
- Fix: add `rust-toolchain.toml` (channel, clippy, rustfmt, target `aarch64-unknown-linux-musl`) and
  `rust-version`; align CI.
- Verify: fresh checkout builds with the pinned toolchain only.

## CR-003 — unused dependencies
- Severity: low.
- Evidence (cargo 1.100.1 `unused_dependencies` lint): `openbot-core` unused `base64`, `serde`;
  `openbot-signal` unused `chrono`.
- Fix: remove after confirming with a full workspace build.

## CR-004 — `rpc.rs`: one 12.4k-line module dominates build memory
- Severity: high for dev/CI experience, low for runtime correctness.
- Evidence: 12,440 lines; repo comments record ~12.7 GiB rustc peak and OOM-killed runners; the
  release profile (`opt-level = 1`, `codegen-units = 2`, no LTO) is a workaround.
- Fix: split the dispatch function into smaller functions, then modules/crates; keep route behaviour
  identical (the e2e route table is the safety net).
- Verify: peak RSS of `cargo build -p openbot-rpc` drops.

## CR-005 — CI does not run on push to `rust`
- Severity: low.
- Evidence: `ci.yml` `on.push.branches` is `[master]`.
- Fix: add `rust` (and `go`) while the migration is in progress.

## Not run
clippy, rustfmt, tests, release build, aarch64-musl cross build, `openbot-rpc`, `openbot-headlessd`.
