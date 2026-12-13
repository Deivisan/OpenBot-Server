# Documentation index — which document is true

Living documents describe the current state and are updated when it changes.
Snapshots are dated records: true (or believed) at their date/commit, kept
for history, and **not** updated — every snapshot carries a header saying so.
When a living doc and a snapshot disagree, the living doc wins. When two
living docs disagree, that is a bug: fix it, do not pick one silently.

## Current state in one paragraph (2026-12-12, branch `rust`, code `3555fa3`/`7a85c5c` + docs)

Hosts: **Rust** on this branch is the host of record
(`rust/openbot-headlessd`, version **0.0.5** — the Cargo workspace version,
`module/module.prop`, and the local AArch64 bundle; published binaries are
still 0.0.4). **Bun** lives in the pinned fork `Deivisan/openbot` @
`7ca17a9b41` as protocol reference and rollback (`openbot-host-mode bun`).
**Go** exists on the diverged `go` branch — not in this tree, not merged,
development paused by the owner on 2026-12-09, and no merge/archival decision
is recorded yet. The repository has several branches (`master`, `rust`, `go`,
`bun`, `main`, topic branches); no doc should claim a single `master` branch.
Capabilities advertised: **135** (guard PASS 135 capabilities / 248 routes in
the 2026-12-12 review; history: 134/217 after fix phase 2 at `4b9822a`).
**38** contract routes of official `v0.88.0` (**41** of `main`) have no
matching Rust dispatch arm; all stay unadvertised. The 2026-12-12 local review
ran the full workspace suite (**723 tests**), Clippy, the remote e2e
(**463 extras**) and AArch64 musl/GNU smoke + ACP under QEMU on this PC.
Remote GitHub Actions was not re-run; no remote gate is claimed green.
Binary: **14,401,880 B** AArch64 musl static; host PSS with a fake idle ACP
**9.5 MiB** (16.9 MiB during a turn, 9.9 MiB after the 900 s reaper). The real
agent is heavier and is started on demand. The exact final binary already ran
**on the phone** in an isolated runtime with the Go host untouched (4,836 KiB
PSS, 10 threads, 10 fds); the remaining gate is app pairing, radio, Doze and
reboot — procedure and a ready-to-run prompt:
[`android-astra-handoff.md`](android-astra-handoff.md).

## Living documents

| Document | What it owns |
|---|---|
| [`../README.md`](../README.md) / [`../README.pt-BR.md`](../README.pt-BR.md) | product, install (Rust host), completion numbers |
| [`spec.md`](spec.md) | the contract index: control socket, CLI verbs, status JSON, capability rule — pointing at each source |
| [`architecture.md`](architecture.md) | pieces and boundaries |
| [`access-and-control.md`](access-and-control.md) | access levels / capability matrix |
| [`measured.md`](measured.md) | measurements (each figure dated; not a claim about HEAD) |
| [`rust-vs-bun.md`](rust-vs-bun.md) | Bun-vs-Rust measurements and projections (dated figures) |
| [`limitations.md`](limitations.md) | honest shapes vs absent surfaces |
| [`rust-remote-protocol.md`](rust-remote-protocol.md) | wire specification the Rust host follows |
| [`android-arm64-validation.md`](android-arm64-validation.md) | KernelSU/chroot packaging, transport, and verification |
| [`android-astra-handoff.md`](android-astra-handoff.md) | single-prompt phone validation handoff (hashes, commands, gates, rollback) |
| [`acp-rust.md`](acp-rust.md) | ACP-in-Rust decision study |
| [`tear.md`](tear.md) | Tear (PBT/MBT): CLI, browser click vs mobile state, daily recipes, queue pilot (PT-BR) |
| [`REPOS.md`](REPOS.md) | product vs fork, branch/host roles, fork pin (PT-BR, internal) |
| [`RELEASES.md`](RELEASES.md) | release rules and current release state (PT-BR, internal) |
| [`compile-handoff.md`](compile-handoff.md) | build/validation order on the owner's PC, commit pin (PT-BR, internal) |
| [`../ROADMAP.md`](../ROADMAP.md) | prioritised queue of what is left |
| [`../CHANGELOG.md`](../CHANGELOG.md) | releases + Unreleased (rounds 2–3, fix phases) |
| [`../AGENTS.md`](../AGENTS.md) | repo context for agents (PT-BR, internal) |
| [`test-gates/`](test-gates/) | device test procedures |
| [`../rust/openbot-headlessd/README.md`](../rust/openbot-headlessd/README.md) | the Rust host: routes, env, lifecycle |

## Snapshots (dated — do not update, do not quote as current)

| Document | Date / subject |
|---|---|
| [`audit-2026-12-06.md`](audit-2026-12-06.md), [`audit-2026-12-06-verificacao.md`](audit-2026-12-06-verificacao.md) | 2026-12-06 audit and its verification |
| [`auditoria-acp-host-2026-12-07.md`](auditoria-acp-host-2026-12-07.md) | 2026-12-07 ACP host audit |
| [`upstream-sync-2026-12-07.md`](upstream-sync-2026-12-07.md) | 2026-12-07 upstream sync |
| [`prompt-migracao-openbot-server.md`](prompt-migracao-openbot-server.md) | 2026-12-07 migration prompt (facts of that day) |
| [`device-bugs-2026-12-08.md`](device-bugs-2026-12-08.md) | 2026-12-08 device bugs |
| [`device-bugs-2026-12-12.md`](device-bugs-2026-12-12.md) | 2026-12-12 peer event-gap fix and deploy |
| [`upstream-13808-reply.md`](upstream-13808-reply.md) | upstream #13808 reply draft + Electron/Bun/Go/Rust measurement plan |
| [`handoff-13808.md`](handoff-13808.md) | upstream #13808 measurement/issue handoff for a fresh session |
| [`upstream-13808-measurements.md`](upstream-13808-measurements.md) | 2026-12-13 on-device Electron(0.88.0 ± #24120)/Bun/Go/Rust measurements + 350/212 MB and 11/1% reconciliation |
| [`upstream-13808-issue-draft.md`](upstream-13808-issue-draft.md) | design issue body, posted as #30269: opt-in headless runtime package |
| [`upstream-13808-drafts.md`](upstream-13808-drafts.md) | posted #13807/#13808 comments; #13807 closed completed; #13808 closed superseded; #30269 open; reply comment edited |
| [`upstream-issue-form-policy.md`](upstream-issue-form-policy.md) | how to open an upstream issue without the contribution-policy bot closing it (#30266 vs #30269) |
| [`rodin-rust-deploy.md`](rodin-rust-deploy.md) | 2026-12-06 device deploy record (0.0.4 then) |
| [`decisions-round3.md`](decisions-round3.md) | round-3 decisions, 2026-12-11 |
| [`REVIEW-COMPLETO.md`](REVIEW-COMPLETO.md) | full review, 2026-12-11 at `6c1b243`, before fix phases 1–3 |
| [`HANDOFF-CLAUDE.md`](HANDOFF-CLAUDE.md) | 2026-12-11 cloud handoff; closed by the 2026-12-12 local validation |
| [`review/claude/`](review/claude/) | Claude review waves + `findings.json` (statuses updated as fixes land) |

Snapshots stay where they are (inbound links keep working) and carry a
"Snapshot — not a living document" header instead of being moved.

## Language policy

Published for users = English: code, comments, commits, issues, PRs, release
notes, `CHANGELOG.md`, READMEs and the living reference docs above. Internal
operations/handoff/audit documents may be PT-BR — they are written for the
owner (`compile-handoff.md`, `REPOS.md`, `RELEASES.md`, `AGENTS.md`, dated
audits). The panel/interface is PT-BR with an EN switch. Mirrored documents
(`README.md` ↔ `README.pt-BR.md`, landing pages, module READMEs) move together.
