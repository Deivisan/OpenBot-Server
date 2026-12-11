# Architecture

> Living document. Hosts today: Rust (`rust` branch, host of record), Bun
> (pinned fork, reference/rollback), Go (diverged `go` branch, paused
> 2026-12-09, not merged). Index: [`README.md`](README.md); contract:
> [`spec.md`](spec.md).

This is not a monolith: it is a set of small pieces with narrow contracts, so any part can be
replaced — another runtime, another host implementation, another control surface, another root
solution.

```
                      ┌──────────────── control surfaces (any of them) ───────────────┐
                      │ KernelSU WebUI panel · KernelSU "Action" button · shell ·     │
                      │ your own client · container healthcheck · CI                   │
                      └───────────────────────────────┬───────────────────────────────┘
                                                      │  openbotctl <verb> [--json] [--bg]
                                                      ▼
                                      ┌───────────────────────────────┐
                                      │  openbotctl (POSIX sh)        │  never needs the chroot
                                      │  status · on · off · restart  │  to answer
                                      │  logs · autostart · action    │
                                      └───────────────┬───────────────┘
                                                      │ chroot/sh/exec
                                                      ▼
                                      ┌───────────────────────────────┐
                                      │  openbot-headless (bash)      │  lifecycle only
                                      │  pidfile · start lock · log   │
                                      └───────────────┬───────────────┘
                                                      │ spawns
                                                      ▼
                                      ┌───────────────────────────────┐
                                      │  the host (Rust on `rust`;    │  agnostic by contract:
                                      │  Bun in fork, Go on `go`)     │  CLI + unix socket + JSON
                                      └───┬───────────┬───────────┬───┘
                                          │           │           │
                              ┌───────────▼──┐  ┌─────▼─────┐  ┌──▼──────────────┐
                              │ control.sock │  │  agent    │  │ WebRTC (werift) │
                              │ /v1/status   │  │ runtime   │  │ ⇄ app/desktop   │
                              └──────────────┘  └───────────┘  └─────────────────┘

   watchdog (60 s) ──► openbotctl status ──► respawn        boot ──► start + watchdog
```

## Contracts

| Boundary | Contract | Why it matters |
|---|---|---|
| control surface → `openbotctl` | argv verbs + **one line of JSON** | the KernelSU WebUI bridge only reliably returns single-line output; a shell or CI can read the same |
| `openbotctl` → `openbot-headless` | `start\|stop\|restart\|status --json\|logs` | a chroot, Termux or a desktop run the same controller |
| `openbot-headless` → host | spawn a command, watch the control socket | any host executable that speaks the socket can replace the current host (Rust on this branch; Bun in the pinned fork is reference/rollback; Go on the diverged `go` branch is paused, not merged) |
| host → clients | unix socket + WebRTC | clients (official app, desktop, another phone) do not care where the host runs |
| panel → device | `ksu.exec(cmd, '{}', cb)` only | the 1-arg overload is synchronous and truncates output |

## Design decisions

**The panel is an adapter.** It exists because it is convenient on a phone; it is not the
product. Everything the panel does is a CLI call you can run by hand — and the same verbs are
what a container healthcheck or a CI job would use.

**Actions are fire-and-forget.** `on|off|restart --bg` detach the work, answer in ~30 ms and
write the result to `last-action.json`. The panel then polls `status` and renders the stages it
observes. This keeps the WebView responsive no matter how slow the host is to start.

**`status` never depends on the runtime.** If the chroot is unmounted, `openbotctl` still reads
`/proc`, `meminfo`, `power_supply` and `thermal_zone`. The panel stays alive, just with less
detail.

**Root is a configuration, not a requirement.** The module uses one; Termux uses none; a
container uses an unprivileged user. See `docs/access-and-control.md`.

**No version pinning.** Nothing checks for a specific KernelSU (or Magisk, or APatch) version,
model provider, Bun version or distro. If a piece is missing, the feature that needs it is
missing — not the whole thing.

**CPU is 0–100 % of all cores.** Per-core percentages look like a rendering bug; the controller
divides by the real core count and clamps.

**The host log is append-only (with rotation)** and records `host saiu rc=N`, because the one
thing you need after a crash is why it happened.

**Watchdog double-checks.** A start can take tens of seconds before the socket answers; the
watchdog waits and re-reads instead of starting a second host on top of the first. The
controller's `flock` is the second barrier.

## Multiple instances

Every path that matters is configurable (`OPENBOT_HEADLESS_CONFIG`, `_RUNTIME`, `_USER_DATA`,
`_WORKDIR`, `OPENBOT_PERSIST_DIR`). Two hosts = two configs, two runtime dirs, two userData
trees; the contracts are identical, so any surface can drive any instance.

## Extending

- **New runtime**: implement the four CLI verbs and write the socket file — done.
- **New control surface**: call `openbotctl`; parse one JSON line.
- **New host implementation**: keep `control.sock` + `/v1/status` shape; point
  `OPENBOT_HEADLESS_HOST_BIN` at the new binary (that is how the Rust host is
  selected today; `openbot-host-mode rust|bun` manages the configs).
- **New access level**: change the uid the host runs as; nothing else in the stack cares.
