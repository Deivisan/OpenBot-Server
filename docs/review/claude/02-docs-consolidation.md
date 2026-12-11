# Wave 2 — docs: state, drift and consolidation plan

There is no `spec.md`. There is a lot of documentation (~270 KB in `docs/`), but living docs and
dated audit/snapshot docs sit side by side, and several facts have drifted.

## Findings

### CR-010 — "one branch, `master`" is stale
`AGENTS.md`, `docs/REPOS.md` (line 28), `docs/RELEASES.md` and `docs/prompt-migracao-openbot-server.md`
say the product repo has a single branch `master`. The repo has 11 branches (`rust`, `go`, `bun`,
`main`, `master`, several `chore/*`, `docs/*`, `feat/*`, `issue/*`, `ideias-zig`). `CHANGELOG.md`
itself calls `rust` a pre-release branch. Pick the real branching policy and state it once.

### CR-011 — version drift across files
| Where | Says |
|---|---|
| `module/module.prop` | 0.0.3 |
| all `Cargo.toml` crates, `OPENBOT_HEADLESS_VERSION` | 0.0.5 |
| `rust/openbot-headlessd/README.md` binary table | 0.0.4 artifacts |
| `docs/rodin-rust-deploy.md` | 0.0.4 |
| `CHANGELOG.md` top entry | 0.0.5-rust, 2026-12-07, "73 capabilities" |
| `ROADMAP.md` (2026-12-11) | 147 capabilities, rounds 2-3 landed |
`CHANGELOG.md` has no entry for rounds 2-3 (no `Unreleased` section). Decide what the release
version is, make one file the source (suggest the workspace version), and have the rest read from it
or be checked by a script.

### CR-012 — language policy is not followed
`AGENTS.md`: code, commits and `docs/*.md` in English; UI in PT-BR. Actual: `compile-handoff.md`,
`REPOS.md`, `prompt-migracao-openbot-server.md`, `rodin-rust-deploy.md`, `auditoria-acp-host-*.md`
are PT-BR. Either relax the rule (e.g. "docs may be PT-BR, mirrors required for README") or translate.

### CR-013 — dated snapshots mixed with living docs
`audit-2026-12-06.md` (40 KB), `audit-2026-12-06-verificacao.md`, `auditoria-acp-host-2026-12-07.md`,
`device-bugs-2026-12-08.md`, `upstream-sync-2026-12-07.md`, `decisions-round3.md` (36 KB) and
`rust-remote-protocol.md` (62 KB) are point-in-time records. Readers cannot tell which statements
are still true. Move snapshots to `docs/archive/` (keep them, add a one-line "superseded by" header).

### CR-014 — no entry point and no spec
No `docs/README.md` index. No document states the contract a release must meet: control socket
verbs, `status --json` fields (AGENTS.md says status/JSON is a contract), CLI exit codes,
capabilities. That content is scattered across `README.md`, `architecture.md`,
`access-and-control.md` and `rust-remote-protocol.md`.

## Proposed target layout (nothing moved yet)

```
docs/
  README.md              index + "which doc is true" rules (new)
  spec.md                the contract: control socket, CLI verbs, status JSON, capability rule (new, compiled from existing)
  architecture.md        keep
  build.md               from compile-handoff.md (toolchain pin, lld, memory notes, per-crate check order)
  operations/            access-and-control, rodin-rust-deploy, test-gates/, RELEASES, REPOS
  decisions/             decisions-round3.md split into one short ADR per decision
  reference/             rust-remote-protocol.md, acp-rust.md, measured.md, rust-vs-bun.md, limitations.md
  archive/               audits, device-bugs, upstream-sync, prompt-migracao (with "superseded by" headers)
  review/                these review files
```

Rules for the agent doing the consolidation: move with `git mv` (keep history), fix inbound links
with a link checker, change no sentence of substance except stale facts listed above, and never
merge two dated documents into a living one without the date.

## Not done in this wave
Reading every doc end to end. Only heads, sizes and cross-file facts (versions, branches, language) were checked.
