# Handoff for Claude — continue the Rust port

> **Snapshot — not a living document.** Written 2026-12-11; the work it
> requested was completed by the 2026-12-12 local validation (723 tests,
> Clippy, e2e 463 extras, ARM64 musl/GNU smoke + ACP). Current state:
> [`README.md`](README.md), root `README.md`, and
> [`android-astra-handoff.md`](android-astra-handoff.md) for the only pending
> phone gate.

Written by Deivinho (Deivi's cloud agent) on 2026-12-11, at Deivi's request.
Deivi will ask you to continue from here because **you can compile** and our VM cannot
(6 GiB RAM / 1.5 CPU; the big crates OOM here). Your job: compile what is left, run the
tests, fix what breaks, and validate the fixes below.

## Where things stand

- Branch: `rust` @ `bda5f6d` (everything pushed; local == remote, tree clean).
- Only commit/push on `rust`. Do not touch `bun`, `go` or `main`. No PR without Deivi asking.
- Numbers (measured, reproducible — see `docs/measured.md`):
  - 570/587 contract routes served (97.1%), 191/195 v1 codecs (97.9%)
  - **134 capabilities announced** (was 147; we un-announced what did not actually work)
  - Capability guard PASS: 134 capabilities, 247 routes (re-run by us after the split)
  - Compile-verified: **6/8 crates** (`openbot-core`, `openbot-queue`, `openbot-signal`,
    `openbot-features-a/b/c` — your `cargo check` evidence). Not yet verified anywhere:
    `openbot-rpc` and `openbot-headlessd`.
- Reviews on file: ours in `docs/REVIEW-COMPLETO.md` (7 angles, whole project),
  yours in `docs/review/claude/` (`findings.json`, 19 findings).

## What we did after your review (3 fix phases, all pushed)

Deivi ordered "fix everything". We fixed in 3 phases, writers in parallel lanes +
sequential integrator, no local compilation (write-only + `cargo fmt` + guard):

1. **Security** — the 3 serious holes from our review closed: ACP no longer auto-approves
   tool permissions without a capable client (now `cancelled`); Signal no longer delivers
   files/desktop to unauthenticated peers (channels quarantined until auth); instance
   transfer can no longer export host state (workspace guard, wider denylist, content
   secret scan). Plus: corrupted settings no longer silently wiped, private atomic state
   writes (~10 files), planted-path download, symlink-following cleanup, MCP secret leak,
   duplicate-agent silent partial copy. 3 no-op capabilities un-announced, queue-hold now
   actually holds, skills-disable honest.
2. **Turn semantics (the core)** — per-agent/per-thread ACP sessions (own cwd, memories,
   instructions, skills, model; reset no longer wipes everyone); concurrent turns with
   Bun-matching limits; 180s turn timeout gone; message POST answers "queued" immediately;
   backup-models/limits/core-memory/agent-limit wired for real; images actually seen by
   the agent (10-attachment cap enforced); turn activity visible; retry never resends the
   agent's reply as a prompt; scheduler missedPolicy honored; skill uninstall removes
   files (symlink-safe); channels have ordered mailbox + own context, stop/resume without
   duplication; agent status real, not hardcoded. Workflows still honestly unexecuted.
3. **Structure** — `rpc.rs` split 13,763 → 985 lines + 10 modules (largest 1,930), no
   behavior change; concurrency leftovers (leaks, shutdown kills children and exits,
   background tasks supervised with restart); UTF-16 limits faithful to codecs; advanced
   schedule errors honestly instead of silently truncating; headlessd tests 9 → 29;
   a test-compile bug fixed; docs consolidated (install actually installs the Rust host,
   living vs dated docs indexed, honest numbers).

Your 19 findings: **19/19 marked `fixed`** in `findings.json` with resolutions.
Per your own status flow, they still need a second agent to re-run `verify` and mark
`validated` — that can be you now that you can compile.

## What is left for you

1. **Compile the remaining 2 crates** and then the whole workspace:
   `cargo check -p openbot-rpc`, `cargo check -p openbot-headlessd`, then per
   `docs/compile-handoff.md` (exact commands, order smallest→largest, prerequisites).
   The `rpc.rs` split should have cut the ~12.7 GiB rustc peak a lot — measure and
   record the new peak.
2. **Run the tests**: `cargo test` per crate, smallest first. Watch for the env-var race
   in features-c and anything the split broke. Fix compile/test errors with atomic
   commits `fix(<scope>): <summary>` on `rust` only.
3. **fmt + clippy**: `cargo fmt --all -- --check`, `cargo clippy --release --bins
   --examples -- -D warnings`. We formatted by hand/tooling without compiling; expect
   some churn. Fix, don't silence, unless a lint is genuinely wrong (document why).
4. **Validate the findings**: re-run each `verify` in `docs/review/claude/findings.json`;
   flip `fixed` → `validated` where it passes, reopen with evidence where it does not.
   Same for the blockers in `docs/REVIEW-COMPLETO.md` (marked resolved by phases 1–3).
5. **Release build + smoke**: `cargo build --release --bins --examples`, then the
   smoke/ACP checks and `verify-headless.sh` gate from the compile handoff.
6. **Report back to Deivi in simple pt-BR** with percentages and emojis
   (✅ 🟡 🔴): compile %, tests passing/total, what you fixed, what remains.
   He is a vibe coder and delegates programming; no jargon without a one-line explanation.
   For long work, ping him at 1/3, 2/3 and 3/3 so he knows you are not stuck.

## Decisions that are Deivi's (do not decide for him)

- PR `rust` → `main`
- NEAR wallet (needs SDK + partner key + passkey the host does not have — honest 400 today)
- Host key rotation (no keystore; rotation invalidates Signal pairing)
- Instance-transfer import/apply (irreversible settings/shared merge)
- Telegram/watch producers, agent tools via MCP (unlocks routine-check/agent-waits)

## Rules of the house

- Fidelity to the Bun host is the target when behavior is in doubt (fork pin `7ca17a9b41`).
- Honesty over numbers: never announce a capability that does not work; honest 400 beats
  a fake success. That is why capabilities went 147 → 134.
- Atomic commits, English, `type(scope): summary` (your CR-* keep `(CR-NNN)`).
- Panel/user-facing strings in pt-BR. Never read or commit secrets; no `.env`/keys in
  this repo's history. Private repos are never mentioned in public ones.
- Sync before editing (`git pull`): Deivi also commits from home and from his phone.
- Deivi compiles/deploys on his PC and phone himself; never deploy or restart his device.

Good luck — the code is written and reviewed twice; it needs a compiler's verdict now.
