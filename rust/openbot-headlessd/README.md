# openbot-headlessd — the host in Rust

The OpenBot headless host, rewritten in Rust, keeping the contract the rest of the
project depends on. The **agent stays TypeScript** (`opencode acp`): only the host
process changed.

```
openbot-headlessd 0.0.2  ·  1.2 MB binary  ·  5 MB RSS  ·  17 threads (16 cores)
```

Measured against the Bun host on the same machine and workload (see
`docs/measured.md`):

| | Bun host | Rust host |
|---|---|---|
| RSS, host process only | 237 MB | **5 MB** |
| Whole tree, with the TS agent | 670–677 MB | **~469 MB** |
| Time to control socket | 2 s | **1 s** |
| Stop (SIGTERM) | 1–3 s | **1 s** |
| Binary / runtime | Bun + 21.8 MB bundle | 1.2 MB static binary |

## What it implements

The contract is a unix socket with JSON, one line per status field:

| Route | Returns |
|---|---|
| `GET /v1/status` | `key=value` lines — what `openbot-headless status` and the panel read |
| `GET /v1/health` | `{"ok":true,"version":…,"uptime_s":…}` |
| `GET /v1/metrics` | pid, rss, threads, ram, load, cores |
| `GET /v1/models` | the agent's model list (`availableModels`, `currentModelId`) |
| `POST /v1/model` | `{"value":"provider/model"}` — switches the model for the session |
| `POST /v1/chat` | `{"text":"…","timeout_s":180}` → `{"reply","stop_reason","ms"}` |
| `GET /v1/logs?n=60` | tail of the host log |

`/v1/status` answers **without** the agent, without the chroot and without a
database: if the agent is dead or still starting, the socket still answers. That is
the same promise the Bun host makes.

## How to run it

Build:

```sh
cd rust/openbot-headlessd
cargo build --release          # or: cargo build --release --target aarch64-unknown-linux-musl
```

Use it with the **existing controller** — nothing else changes:

```sh
# /etc/openbot-headless.conf or environment
OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd
OPENBOT_HEADLESS_ACP_BIN=/usr/local/bin/opencode     # default: opencode
```

```sh
openbot-headless start
openbot-headless status --json
openbot-headless logs 40
openbot-headless stop
```

`openbot-headless` launches the binary instead of `bun run …/main.ts`, finds it by
cmdline (`OPENBOT_HEADLESS_HOST_MATCH`), and keeps the same pidfile, lock, log,
watchdog and panel. Going back is one empty variable.

Environment it reads:

| Variable | Default |
|---|---|
| `OPENBOT_HEADLESS_CONTROL_DIR` | `/run/openbot-headless` |
| `OPENBOT_HEADLESS_WORKDIR` | `/opt/openbot` (the ACP cwd) |
| `OPENBOT_HEADLESS_ACP_BIN` | `opencode` (spawned as `opencode acp`) |
| `OPENBOT_HEADLESS_LOG` | unset (enables `/v1/logs`) |
| `OPENBOT_HEADLESS_VERSION` | `0.0.4-headless` |

## What it does not do yet

- **WebRTC signalling and the team API** (the official app's transport). The panel,
  `openbotctl`, the watchdog and the module never touch them; the phone app does.
  This is the next milestone, and it is why `/v1/status` says
  `server_message=the remote host is not published`.
- **Central auth / login** — `account=signed_out` is reported, not negotiated.
- **SQLite stores** (agents, mailbox, teams) — chat works through the ACP session
  without them; persistence is a separate port.

Everything else the module needs is here and tested: `sh tests/smoke.sh` starts the
host with a nonexistent agent, checks the socket contract and asserts a fast
SIGTERM. CI runs it on every push.

## Design notes

- `tokio` + `axum` over `UnixListener`, no TLS, no HTTP/2 — the socket is local.
- One turn at a time (`tokio::sync::Mutex`) because the ACP agent is single-session
  here; concurrent chats queue instead of interleaving.
- The agent process is killed with `start_kill` (no await) so SIGTERM cannot get
  stuck behind a warm-up request.
- No polling: nothing wakes up on a timer. `/v1/status` reads `/proc` on demand.
