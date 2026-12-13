# Draft — design issue: an opt-in headless host runtime for servers

Status: **draft, not posted.** The owner posts or authorizes it. Ask for the
`approved` label per `CONTRIBUTING.md` (new feature / large change / new
dependencies). Measurements behind it:
[`upstream-13808-measurements.md`](upstream-13808-measurements.md).

Suggested title: **Server hosts: an opt-in headless runtime package (measured
against #24120)**

---

Thanks again for #24120 — it is merged, it is the right shape, and it should
stay. This issue is the focused follow-up you asked for: the architecture, the
cost/benefit against that small change, and a proposal to ship the runtime as
an **opt-in package**, not as a replacement for the desktop app's server mode.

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

The turn cost is the same ACP agent on every host (OpenCode `serve`, ~281–284
MiB peak and ~0.8 s CPU for a short turn); the runtime does not make the agent
cheaper. The saving is host-side: ~530 MiB and 5 processes, plus seconds of
cold start.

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

## What I am asking for

`approved` on this issue to build the runtime as an **opt-in package**, with
the host-selection hook and (optionally) the conformance test in mainline. If
you prefer a narrower first step — e.g. the conformance test only, or a
documented "bring your own host" contract — say so and I will scope it that
way. I will not push the 1.8M-line branch as a PR.

Measurements: methodology, raw artifact paths, and the 350/212 MB + 11/1% CPU
reconciliation are in `upstream-13808-measurements.md` in this repo draft
(published separately once approved).
