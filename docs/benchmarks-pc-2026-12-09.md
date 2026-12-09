# Benchmarks — headless host vs the Electron desktop (PC)

Measured on 2026-12-09 on the workstation (16 cores, 31.4 GB RAM, Linux), against
the **real OpenBot data directory** (`~/.config/OpenBot`, `openbot.db` = 252 MB with
11,097 messages / 646 turns / 10 agents / 16 threads). The Go host opened that exact
database and served it.

Method: `RSS` from `/proc/<pid>/smaps_rollup`, `PSS` (summed proportional set size —
the honest "real memory" figure that does not double-count shared pages), startup =
wall time from `exec` to the control socket answering, capabilities from
`openbot-go-hostd --dump-capabilities` and from a signed-in run.

## Idle memory

| Runtime | Processes | RSS | PSS (real) | Source |
|---|---:|---:|---:|---|
| Electron desktop (OpenBot 0.86.0) | 11 | 1,872 MB | **1,112 MB** | this PC, measured |
| Bun headless host (shipped) | 1 host proc (+ agent) | — | ~236 MB host / ~660 MB tree | device, `docs/measured.md` |
| Rust host (archived) | 1 host proc (+ agent) | — | ~5 MB host / ~518 MB tree | device, `v0.0.4-rust` notes |
| **Go host (branch `go`)** | **1** | **41.5 MB** | **39.7 MB** | this PC, real 252 MB DB loaded, stable at 2 / 5 / 12 s |

- **Go host vs Electron desktop:** ~28× less PSS, ~45× less RSS.
- **Go host vs Bun host process:** ~6× less.
- With a **signed-in account** (remote bridge enabled) a live run sat at ~49 MB RSS.

## Startup (exec → control socket answering)

| Runtime | Cold start |
|---|---|
| Go host (native x86_64) | **53 ms** |
| Go host (aarch64 under QEMU) | 0.56 s (emulation overhead only) |
| Rust host | ~1 s (device) |
| Bun host | 6–9 s (device) |
| Electron desktop | ~4 s (launch → DB open on this PC) |

## Capability coverage (server mode)

- **Denominator:** 287 server-mode codecs; the 7 desktop-Electron-only codecs are
  excluded and itemised in [`go-parity-inventory.md`](go-parity-inventory.md).
- **Dump without an account:** 256 capabilities announced (+1 bridge-only).
- **Signed-in:** 265–266 (account-gated capabilities light up).
- **Coverage ruler:** `p9` 124/135 (91.9%), `p10` 177/194 (91.2%).

## What the Go host covers from the Electron app

Server-mode surface: Team API over Signal/WebRTC (chat, threads, tasks, the turn
queue, steering/reorder), agents CRUD + publish/import/install, memories, routines,
search, attachments and files, settings, admin/host settings, MCP, providers, skills,
connectors, workflows, CRM/email, analytics and the presence/events stream, plus the
local control socket (`/v1/status`, `/v1/health`, `/v1/metrics`, `/v1/models`,
`/v1/logs`).

- **Account-gated (signed in):** `agent-publish/install/update`, `context-usage`,
  `conversation-delta-item-type`.
- **Gated behind env:** media generation (`video-generation`, `workflows-media-*`) only
  announces with `OPENBOT_MEDIA_GATEWAY_*` configured.
- **Out of scope by owner decision:** full browser/takeover, sites, wallet,
  phone-sender, `remote-desktop` (electron-only) and live voice.

## Caveats

- These are **idle** figures. A running chat spawns the agent (`opencode`/ACP) process,
  whose memory is the same for every host and is **not** part of the host figure.
- Electron includes UI, GPU and browser partition. The relevant target here is
  **server mode**, where the headless host is the runtime that stays up.

## Reproduce

```sh
cd go
GOMAXPROCS=8 CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags "-s -w" -o /tmp/opencode/openbot-go-hostd-arm64 ./cmd/openbot-go-hostd
GOMAXPROCS=8 go build -trimpath -ldflags "-s -w" -o /tmp/opencode/openbot-go-hostd ./cmd/openbot-go-hostd
D=$(mktemp -d); W=$(mktemp -d)
OPENBOT_HEADLESS_USER_DATA=$D OPENBOT_HEADLESS_WORKDIR=$W /tmp/opencode/openbot-go-hostd --dump-capabilities | wc -l
```
