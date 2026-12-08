# Bun host idle RAM sampling — 2026-12-08

Measured on the POCO X7 Pro (rodin) with the **Bun host as the only host**
(branch `bun`, module 0.0.4, controller version `0.0.4-headless`, fork tree
`headless-server-mode-0850 @ 9ce6248` in `OPENBOT_HEADLESS_WORKDIR`), account
signed in (`DeiviCel`), remote online. Method: `openbot-headless status --json`
every 20 s for 2 min with no agent turn running (`agent_state` empty), plus a
one-shot descendant-RSS walk of the host process tree. RSS sums double-count
shared pages slightly; treat them as upper bounds.

## Where the ~800 MB goes (one instant, descendant walk)

| Process | RSS |
|---|---:|
| Bun host (`bun run packages/server-headless/src/main.ts`) | 344 MB |
| `opencode acp` (ACP wrapper) | 123 MB |
| `opencode … serve --stdio` (TS agent server, grandchild) | 286 MB |
| `opencode-pty daemon` | 4 MB |
| **Tree total** | **758 MB** |

So yes — "about 800 MB in Bun" is right for the **tree**, and it splits as
~350 MB of Bun host (the whole upstream server stack: Team API, WebRTC/Signal,
SQLite, ACP client) plus ~410 MB of ACP agent pair. The agent pair is not host
code: every host implementation (Bun, Rust archived, future Go) spawns the same
`opencode acp` → `serve --stdio` pair and pays the same ~410–440 MB once an
agent has run (see `docs/acp-rust.md` §5 for the isolated measurement).

## Idle samples (7 × 20 s, no turn running)

| t+ | uptime | host RSS | tree RSS | total | CPU |
|---:|---:|---:|---:|---:|---:|
| 0 s | 371 s | 375 MB | 836 MB | 851 MB | 0.4% |
| 20 s | 392 s | 373 MB | 820 MB | 835 MB | 0.3% |
| 40 s | 412 s | 358 MB | 762 MB | 774 MB | 0.1% |
| 60 s | 433 s | 358 MB | 761 MB | 772 MB | 0.1% |
| 80 s | 453 s | 315 MB | 709 MB | 719 MB | 0.2% |
| 100 s | 473 s | 341 MB | 735 MB | 745 MB | 1.1% |
| 120 s | 494 s | 352 MB | 778 MB | 788 MB | 2.6% |

Host RSS mean ≈ **353 MB** (range 315–375, GC drift); tree mean ≈ **771 MB**
(range 709–836). CPU is ~0.1–0.4% in true idle (last sample caught app
traffic).

For contrast, the archived Rust host measured on this same device/controller
earlier the same day: `host_rss_mb=14` — the Bun host is ~25× the compiled
host at idle. (Tree totals are not directly comparable across hosts because
the ACP pair spawns lazily on first turn; host-to-host is the fair axis.)

## Error scan at sampling time

- Host log (`openbot-headless.log`): **zero** `error|failed|exception` lines
  since the Bun host start; ACP provider reached `agents=ready`.
- App support log (`support-log-v2.jsonl`), DeiviCel host id only: recent
  calls all `200` (`agent-usage-limit/list`, `messages/delete`,
  `message-pins/list`, `conversation-page`, `conversation/read`). The only
  warnings in the tail belong to the *other* registered server
  (`d619c241…`, a PC host that is offline) — not this device.
- Leak check before sampling (candidate tree): quality gates 3× PASS,
  WebRTC bridge check 5× PASS, remote-host check 2× PASS, no residual
  host processes or sockets between runs.
- Virtual-display tour was attempted via NetHunTech `virtual-display-mcp`;
  the app task was already live on the main display (owner session), so the
  virtual display only showed the secondary launcher. The main display was
  not touched and the virtual display was stopped. UI evidence therefore
  rests on the support log + controller status above, plus the owner's own
  bot messages answered during the session.

## Update (same day): ACP agent swapped to OpenCode-Rodin (Rust)

The ACP agent pair above was the Bun-built opencode (`/var/lib/openbot/.bun/bin/opencode`,
user `openbot`'s global install). The same binary the owner already runs
interactively — **OpenCode-Rodin** (`ocd v0.5.8`, opencode 2.4.5, from
`Deivisan/opencode-rust-lts`) — speaks ACP v1 (`initialize` + `session/new`
probed OK with the openbot user's HOME/config, 522 models listed) and is now
the host's agent:

- Conf: `OPENBOT_OPENCODE_PATH` and `OPENBOT_HEADLESS_ACP_BIN` point at the
  shim `/var/lib/openbot/bin/opencode-rodin`.
- Gotcha: the host resolver's `parseOpencodeVersion` only accepts
  `opencode vX.Y.Z` output, and Rodin prints
  `ocd v0.5.8+2a87707 (opencode 2.4.5)` — the provider died at the `cli` stage
  until the shim answered `--version` (and `acp --version`) with
  `opencode v2.4.5` and exec'd Rodin for everything else. No upstream file
  was touched (overlay stays additive).
- The Bun-built opencode was then uninstalled from the `openbot` user
  (`/var/lib/openbot/.bun`, ~504 MB of disk). The owner's interactive CLI
  (`/home/deivi/.local/bin/opencode` → Rodin) was not touched.
- The Bun host does not run opencode through its own runtime: it execs the
  external binary, whose `acp` command spawns its own `serve --stdio` child
  (same binary re-exec'd — true for both the Bun build and Rodin).

New descendant walk after the swap: Bun host 322 MB, Rodin `acp` 52 MB,
Rodin `serve --stdio` 221 MB, wrappers ~12 MB — **tree ≈ 595–607 MB**. The
agent pair dropped 409 MB → **273 MB** (−136 MB). Recomputed Go estimate
below: host ~40–80 MB + Rodin pair ~273 MB ≈ **tree ~325–365 MB idle**.

### ACP lifecycle note (same day, later)

The ACP pair is **lazy**: it spawns for the provider check/session work and
exits again in idle (observed live: host-only idle ≈ 289–330 MB with no ACP
child; with the Rodin pair spawned ≈ 595–607 MB tree). So a single-sample
"total RAM" reading depends on whether an agent session is alive — the
panel now always shows host and OpenCode agent as separate values with the
tree total as their sum, instead of one blended number. The host-only
figures above (mean ≈353 MB, range 315–375 MB) are the Bun host process
alone and are unaffected by this lifecycle.

## Go host estimate (planning numbers, not measured)

Assumption: a **full Go host** in the Bun host's role (control socket, Team
API dispatch, Signal/WebRTC bridge, SQLite projections, ACP client +
spawn/lifecycle), replacing Bun the way Rust did — after the Bun front is
100% accepted on device. The `go` branch today is only a 24-line skeleton
(`go/cmd/openbot-go-hostd/main.go`, module wiring, no route families), so
this is an estimate anchored on measured compiled-host behaviour:

| Component | Idle RSS estimate |
|---|---:|
| Go runtime + HTTP/control server baseline | 15–25 MB |
| + WebRTC (pion) + Signal client + buffers | +10–25 MB |
| + SQLite (page cache + projection queue) | +5–25 MB |
| **Go host total (planning)** | **~40–80 MB** (upper bound ~120 MB untuned) |
| ACP agent pair (measured above) | ~410 MB (Bun agent) / ~273 MB (Rodin agent) |
| **Go tree total (estimated)** | **~470–530 MB** (Bun agent) / **~325–365 MB** (Rodin agent) |

Versus the measured Bun tree (~760–840 MB), a Go host should save roughly
**300 MB (~40%) at idle**, essentially all of it the host process
(350 MB → ~40–80 MB). The anchored floor is the Rust host's measured 14 MB
idle RSS on this device: a compiled Go host lands in the same class, with
the spread above covering GC headroom, the SQLite driver choice (pure-Go
drivers keep more heap; cgo drivers stay leaner), and WebRTC buffering
under load.

Verification plan for the Go front (same policy as this doc, per branch):
first a minimal Go host answering the control socket `/v1/status`, sampled
with this exact method (7 × 20 s idle + descendant walk); then re-sample
after each route family lands (Signal/WebRTC, SQLite, ACP spawn), publishing
the numbers on the `go` branch before moving on.
