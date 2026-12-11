# Code review (Claude) — index

> **Snapshot — not a living document.** Claude review index (2026-12-11). Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [docs index](../../README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


Reviewer: Claude (Anthropic). Branch reviewed: `rust` @ `6c1b243`. Date: 2026-12-11.
This folder is additive: no existing file was modified. Findings are machine-readable in
[`findings.json`](findings.json) so workers can pick them up, fix, and mark them validated.

## How to use (for fixer / validator agents)

1. Read `findings.json`. Each finding has `id`, `severity`, `status`, `files`, `evidence`, `fix`, `verify`.
2. Fix one finding per commit: `fix(<scope>): <summary> (CR-NNN)`.
3. Run the `verify` command. Only then set `status` to `fixed`; a second agent sets `validated`.
4. Do not delete findings. Add `resolution` text instead.

Status flow: `open` -> `fixed` (author ran verify) -> `validated` (a different agent re-ran verify).

## Waves

| Wave | File | Scope | State |
|------|------|-------|-------|
| 1 | [01-build-and-toolchain.md](01-build-and-toolchain.md) | toolchain, lockfile, per-crate compile check | done |
| 2 | [02-docs-consolidation.md](02-docs-consolidation.md) | docs state, drift, consolidation plan | done |
| 3 | [03-security.md](03-security.md) | targeted security read (partial) | partial |
| 4 | [04-queue-acp-concurrency.md](04-queue-acp-concurrency.md) | streaming path and the two known bugs | partial |
| 5 | [05-go-branch.md](05-go-branch.md) | `go` branch: structure only, code not reviewed | partial |

## What was and was not verified

Verified by `cargo check` (dev profile, cargo 1.100.1, sandbox 1 core / 3 GB RAM):
`openbot-core`, `openbot-signal`, `openbot-queue`, `openbot-features-a`, `openbot-features-b`, `openbot-features-c`.

NOT verified: `openbot-rpc` and `openbot-headlessd` (sandbox cannot hold rustc for the 12k-line
`rpc.rs`; the repo documents ~12.7 GiB peak RSS for it). No tests, release build, clippy or device
run. Everything else is reviewed by reading only.
