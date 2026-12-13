# Draft — design issue: an opt-in headless host runtime for servers

Status: **draft, not posted.** The owner posts or authorizes it. Ask for the
`approved` label per `CONTRIBUTING.md` (new feature / large change / new
dependencies). Full method and raw values live in a separate local note
(`upstream-13808-measurements.md`); the tables below are self-contained and the
note can be published as a comment or gist if wanted.

Suggested title: **Server hosts: an opt-in headless runtime package (measured
against #24120)**

---

Thanks again for #24120 — it is merged, it is the right shape, and it should
stay. This issue is the focused follow-up you asked for: the architecture, the
cost/benefit against that small change, and a proposal to ship the runtime as
an **opt-in package**, not as a replacement for the desktop app's server mode.

**TL;DR:** keep #24120. On this phone, Electron server mode still costs
~537.5 MiB PSS / 6 processes / ~14% of one core at idle and ~9 s to the control
socket; a no-Electron host for the same protocol and database costs 6.6 MiB /
1 process / ~0.02% / 0.23 s and leaves the agent cost unchanged. I am asking
for `approved` to ship that host as an **opt-in package** plus a
host-agnostic conformance test — not to replace the default server mode and
not to merge the old branch.

## About this work

This runtime is my **personal adaptation/port** of the OpenBot host for this
phone: I ported the host to Rust (Bun and Go variants came along the way) to get
the most performance and the lowest RAM/CPU (and therefore battery) cost on a
device that is both the server and my daily phone. It is not a generic rewrite
proposal; it is a device-specific port that I maintain outside the desktop
release. The numbers below were collected on that working phone while several
agents of mine ran in parallel and the repo was being updated — realistic load,
not a clean lab. Host metrics are process-scoped; cold start and turn wall time
are upper bounds under that load.

## What #24120 changed, and what it did not

#24120 (10 files, +22/−3) stops a server from loading the desktop UI renderer
into a hidden window. Measured on the target phone (POCO X7 Pro, 12 GB,
Android 16; same `openbot.db` copy, same 60 s window, one host at a time):

| Host, server mode, idle | PSS | Processes | CPU, % of one core | Cold start |
| --- | --- | --- | --- | --- |
| Electron 0.88.0 + #24120 (renderer skipped) | 537.5 MiB | 6 | 14.4% | 9.1 s |
| Electron 0.88.0 with the renderer gate removed | 773.6 MiB | 7 | 14.7% | 9.1 s |

So the renderer skip is worth ~236 MiB PSS and one process on 0.88.0 (the
2026-11 numbers were 212 MB / ~1% of one core at 0.74→0.75; see the
reconciliation in the measurements doc — the CPU delta did not reproduce at
idle in today's state, the memory delta did).

What remains: Electron main + an empty page renderer + GPU + network utility +
zygotes, ~537.5 MiB PSS, 6 processes, ~14% of one core idle, ~9 s to the control
socket on this phone — before an agent or the app does anything. On a screenless
host that is the part worth removing.

## Proposal

Ship an **opt-in host runtime package** for server installs. Default stays
Electron server mode. An installation that wants a screenless host selects the
package at install/run time (`OPENBOT_HEADLESS_HOST_BIN`-style selection, one
host per control socket); nothing changes for desktop users.

The package implements the contract the app already speaks, and nothing else:

- control socket: `/v1/status`, `/v1/metrics`, `/v1/models`, `/v1/chat`,
  `/v1/logs` (and the error semantics already documented);
- the account/pairing + remote path the phone uses today (Signal/WebRTC,
  auth, RPC, events, files, queue persistence);
- the ACP client; the agent stays external (OpenCode), shared with Electron.

It does **not** include Chromium, a renderer, a GPU process or an Electron
stub. It is a single binary plus its own config; it reads the same `openbot.db`.

Measured idle cost of the candidates on the same device/database (full method
and raw values in the linked doc):

| Host | Idle PSS | Processes | Idle CPU | Cold start |
| --- | --- | --- | --- | --- |
| Electron 0.88.0 server mode (+#24120) | 537.5 MiB | 6 | 14.4% | 9.1 s |
| Bun `packages/server-headless` | 660.6 MiB tree (413.0 host + ACP) | 3 | 1.9% | 5.8 s |
| Go `openbot-go-hostd` 0.3 | 35.3 MiB | 1 | 0.03% | 1.9 s |
| Rust `openbot-headlessd` 0.0.5 | 6.6 MiB | 1 | 0.02% | 0.23 s |

The turn cost is the same ACP agent on every host (the real OpenCode Rodin
agent this device uses, `opencode v2.4.6`; ~281–284 MiB peak and ~0.8 s CPU for
a short turn); the runtime does not make the agent cheaper. The saving is
host-side: ~531 MiB, 5 processes, and seconds of cold start.

### What this means for battery and heat

CPU time is the battery-cost proxy. As a fraction of one core at idle:
Electron server mode ~14.4% ≈ 8.7 minutes of CPU per hour (~3.5 h/day); Rust
~0.02% ≈ 0.7 second per hour (~17 s/day). On a phone that is always on, that is
heat and drain before an agent even runs. Memory-wise, the runtime frees
~531 MiB; at measurement time only ~1.9 GiB of RAM was available, so that is
~28% of the free memory — room for another agent/session instead of swap/zram
churn. These numbers are arithmetic derived from the measured CPU/PSS columns;
I did not measure mAh per host.

## What the project can reuse

- **#24120 itself**: keep it — it is small, it removes a real renderer cost,
  and it is already merged.
- **A host-agnostic conformance test**: replay the control socket + app
  protocol against any host (status shape, RPC/events, files, queue restart).
  That is useful even if no second runtime is accepted; it documents the wire
  surface and catches regressions.
- **The host-selection hook** (only if you want it): one config/var that points
  a server install at another binary, one host per control socket, default
  unchanged.
- **The portable observation**: the agent dominates the turn in every design
  (~282 MiB peak); the host runtime is the part worth shrinking.

I am **not** asking to merge my branch (it is not based on `main`), to change
the default server mode, or to make the package a dependency of the desktop
app.

## Why an opt-in package, not a mainline replacement

- The target is a phone server: efficiency first, no Electron renderer tree on
  a screenless host. That is a device-specific trade-off; desktop users should
  keep the current server mode.
- The protocol surface is large (the Rust host advertises 135 capabilities /
  248 routes against the pinned contracts). A second host duplicates behavior;
  it should be isolated behind a selection, with its own versioning, so it can
  be dropped without touching the desktop release.
- The branch in #13808 is not based on upstream `main` (the 1.8M-line diff was
  a mistake on my side, not a proposal). Any runtime work would land as small
  changes based on `main`, or not at all.

## Dependencies and maintenance

- No new runtime dependency for the desktop app or the release pipeline.
  The package is self-contained (its own binary/artifact); mainline changes
  would be limited to the host-selection hook and, if maintainers want it, a
  shared conformance test for the app protocol.
- The host must stay wire-compatible with the app. Proposal: a conformance
  suite that replays the control socket + app protocol against a host
  (status shape, RPC/events, files, queue restart) and runs in CI for any host
  implementation; the package passes it per release. The existing fork
  contracts and the offline e2e already cover a large part of this.
- Maintenance of the runtime stays outside the desktop release cadence; if it
  rots, the default is unaffected. Deprecation = stop publishing the package.

## Risks and mitigations

- **Protocol drift** between the app and an opt-in host: mitigated by the
  conformance test above and by pinning the package to the contracts it was
  tested against; a host that fails the suite is not announced as compatible.
- **Maintenance burden**: the package is versioned and released separately; if
  it rots, the default Electron server mode is untouched. Deprecation is just
  stopping the package.
- **Support confusion**: default stays the same, the package is explicit at
  install time, and the docs state one host per control socket.
- **Security surface**: the package uses the same account/pairing/auth model
  and the same local control socket; it adds no new network-facing service
  beyond what the current host already exposes. Happy to have that reviewed
  before any package is published.

## What I am asking for

`approved` on this issue to build the runtime as an **opt-in package**, with
the host-selection hook and (optionally) the conformance test in mainline. If
you prefer a narrower first step — e.g. the conformance test only, or a
documented "bring your own host" contract — say so and I will scope it that
way. I will not push the 1.8M-line branch as a PR.

Measurements: the full methodology, raw artifact paths and the
350/212 MB + 11/1% CPU reconciliation are in a separate measurement note; I can
publish it in this thread or as a gist once you want it. The numbers in the
tables above are the same ones.
