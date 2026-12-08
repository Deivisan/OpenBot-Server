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
| ACP agent pair (unchanged, measured above) | ~410 MB |
| **Go tree total (estimated)** | **~470–530 MB** |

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
