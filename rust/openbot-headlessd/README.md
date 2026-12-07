# openbot-headlessd — the host in Rust

The OpenBot headless host, rewritten in Rust, keeping the contract the rest of the
project depends on. The **agent stays TypeScript** (`opencode acp`): only the host
process changed.

```
openbot-headlessd 0.0.4  ·  1.2 MB binary  ·  5 MB RSS idle  ·  17 threads (16 cores)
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

### Local control socket

| Route | Returns |
|---|---|
| `GET /v1/status` | `key=value` lines — what `openbot-headless status` and the panel read |
| `GET /v1/health` | `{"ok":true,"version":…,"uptime_s":…}` |
| `GET /v1/metrics` | pid, rss, threads, ram, load, cores |
| `GET /v1/models` | the agent's model list (`availableModels`, `currentModelId`) |
| `POST /v1/model` | `{"value":"provider/model"}` — switches the model for the session |
| `POST /v1/chat` | `{"text":"…","timeout_s":180}` → `{"reply","stop_reason","ms"}` |
| `POST /v1/cancel` | `{"cancelled":bool}` — `session/cancel` to the running turn |
| `GET /v1/logs?n=60` | tail of the host log |

### Remote transport (the phone)

`OPENBOT_HEADLESS_PUBLISH=1` publishes the host and serves the app over the same
protocol the Bun host does, implemented in `remote.rs`, `signal.rs` and `rpc.rs`:

- account session decrypt + host register + Signal ticket + Signal websocket;
- WebRTC answerer (the phone always offers), ICE trickle with pre-answer buffering;
- Ed25519 auth handshake on the `rpc` channel (ticket verified against the
  account's JWKS, claims cross-checked with `peer-ready`, `auth-ready` signed by
  the host key in `openbot-team-server-v2.json`);
- `http.request` RPC — compatibility, agents, conversation/page, messages,
  interrupt, retry-turn, sidebar/hidden/colors/pins/notification state, model
  lists, `runtime-snapshot`;
- `events` channel with contiguous sequencing, live `turn-started` +
  `conversation-delta` streaming while the ACP agent produces text;
- request idempotency for non-GET calls (replayed within 1000 entries / 4 Mi chars
  instead of re-running a turn).

`docs/rust-remote-protocol.md` is the wire specification this follows.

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

## Requirements (measured, not assumed)

- **The controller passes these for you.** Since the 0.0.4 release, `start` forwards
  `OPENBOT_HEADLESS_ACP_BIN`, `OPENBOT_HEADLESS_WORKDIR` and `OPENBOT_HEADLESS_LOG`
  to the host (both the root and the unprivileged path). Older controllers set only
  `HOME`, `XDG_RUNTIME_DIR`, the user data dir and the model, so the daemon fell back
  to `opencode` on `PATH` and to `/opt/openbot` as the agent cwd — `agent_state=failed`
  and `LocationNotFoundError`. Update `/usr/local/bin/openbot-headless` with the one
  from the release.
- **`OPENBOT_HEADLESS_ACP_BIN`** — point it at the absolute path of the agent
  (`…/provider-runtimes/opencode/linux-arm64/2.4.3/bin/opencode`). Without it the
  daemon resolves `opencode` from its own PATH, which the module's `service.sh` does
  not guarantee. Both paths work; the absolute one is the deterministic one.
- **`OPENBOT_HEADLESS_WORKDIR`** — must be an **existing** directory: it is the
  `cwd` sent in `session/new`. It does **not** need `packages/server-headless`, a
  clone of the repo, or anything else. With a missing directory `/v1/status` keeps
  answering, but `session/new` fails with `LocationNotFoundError` and chat returns
  502 with that message.
- **The host itself needs nothing else** — the binary is static (no glibc, no Bun,
  no Node): it ran with `PATH=/nonexistent` and still answered a turn.
- **Real turns need the agent's own config** (credentials, provider). The host
  writes nothing; the agent writes its session in its userData, exactly as it does
  under the Bun host. For a read-only check, validate `/v1/status`, `/v1/health` and
  `/v1/models` and leave chat for the real switch-over.

## The agent is pluggable (tested)

`OPENBOT_HEADLESS_ACP_BIN` accepts any ACP agent; nothing in the host assumes Bun.
Tested with [ocd](https://github.com/sphinxid/ocd) 0.5.4 (`ocd acp`, opencode
rewritten in Rust): `agent_state=ready`, 490 models, a real turn in 3.8 s, no code
change. Memory is the reason to care: with an empty config the whole tree is 399 MB
against 436 MB for `opencode acp`; with this project's plugin/MCP config ocd is
heavier (1004 MB vs 845 MB) because it runs plugins in its own Bun helper. Numbers
and method in `docs/rust-vs-bun.md`.

## Install from the release

The release on the `rust` branch ships two static binaries, the updated controller
and `install.sh`:

| Asset | Target | Size | sha256 |
|---|---|---|---|
| `openbot-headlessd-0.0.4-aarch64-linux` | aarch64-unknown-linux-musl | 1 157 832 B | `50c0aea1…b0dfcc2` |
| `openbot-headlessd-0.0.4-x86_64-linux` | x86_64-unknown-linux-gnu | 1 212 288 B | `7289f858…0fed56d` |
| `openbot-headless` | controller (not a binary) | — | in `sha256sums.txt` |
| `sha256sums.txt` | — | — | verify with `sha256sum -c` |

The aarch64 build is **statically linked** (`rust-lld`, self-contained musl crt): it
runs in the Arch ARM chroot with no glibc, no Bun and no shared libraries. The
`aarch64` smoke test runs under `qemu-aarch64-static` in CI on every push.

## Safety and lifecycle

- `openbot-headlessd --version` and `--help` print and exit; **any argument is
  handled before binding**, so a typo can never start a second daemon. An unknown
  argument exits 2.
- It **refuses to take a socket from a live host**: if the pidfile points at a live
  process, or if something already answers on `control.sock`, it exits with
  `another host is running (pid …)` instead of replacing it. A stale socket (nobody
  listening) is removed and replaced.
- It writes **`openbot.pid`** in the control dir with its
  own pid and removes it on SIGTERM. That is what makes `openbot-headless stop` find
  it; the updated controller also recognises the `openbot-headles` comm (the 15-char
  `/proc` truncation) so a wrapper that rewrites `argv[0]` cannot hide it.
- `openbot-headless stop` no longer deletes `control.sock`/`openbot.pid` when it does
  not find its own host — that was the path that killed a live Bun host's socket.
- If you start the daemon by hand, use `setsid`: `stop` signals the process group,
  and without `setsid` that group is your shell.
- `/v1/status` also carries `rss_mb` (the whole tree, its historical meaning),
  `host_rss_mb` (the daemon alone) and `tree_rss_mb` (same as `rss_mb`), so the panel
  can show 5 MB for the host while the agent tree is 500 MB.
- `config_loaded=0|1` and `agent_state=starting|ready|failed` are in `/v1/status`.
  The agent session is warmed at start (3 attempts, 5 s/10 s/15 s apart), so the
  panel gets the model list without waiting for someone to chat.

## Persistence: what it touches

Nothing. The daemon keeps no database and no state directory of its own:

| Path | Read | Written |
|---|---|---|
| `$OPENBOT_HEADLESS_CONTROL_DIR/control.sock` | — | yes (removed on stop) |
| `$OPENBOT_HEADLESS_WORKDIR` | passed to the agent as cwd | no |
| `/var/lib/openbot/.config/OpenBot`, `/var/lib/openbot/OpenBot`, `/data/adb/openbot` | no | no |

That is deliberate: **the SQLite state (agents, threads, messages, memories) and the
agent workspaces are not migrated or touched**. The ACP agent keeps using its own
userData exactly as it does today. The catch is the mirror image: the host does not
serve that state either — it is the WebRTC/team API milestone that reads it.

## Testing on a phone without replacing the working host

Run it beside the current host, on its own control dir, so nothing collides:

```sh
OPENBOT_HEADLESS_CONTROL_DIR=/run/openbot-headlessd-test \
OPENBOT_HEADLESS_WORKDIR=/opt/openbot \
OPENBOT_HEADLESS_ACP_BIN=/usr/local/bin/opencode \
/usr/local/bin/openbot-headlessd &

curl --unix-socket /run/openbot-headlessd-test/control.sock http://x/v1/status
curl --unix-socket /run/openbot-headlessd-test/control.sock -X POST \
  -H 'content-type: application/json' -d '{"text":"responda apenas: ok"}' http://x/v1/chat
```

Do **not** point the controller at it while the Bun host owns `/run/openbot-headless`:
two hosts on one socket directory is the only way to break the module. Switching is
one variable (`OPENBOT_HEADLESS_HOST_BIN`) and switching back is removing it.

## What the app can do today (server mode)

Everything below is served by the host itself, no Bun process involved:

- pair over Signal/WebRTC and stream chat turns (deltas while the agent writes);
- interrupt a turn, retry it (also on a chosen model), send again on a new model;
- attach files (100 MiB each / 250 MiB per set, sha256 verified) and open or
  delete them later; images preview inline;
- create, rename, re-model and delete agents; "new chat" rotates the thread and
  drops the ACP context;
- read conversation pages, search messages, react to and delete messages,
  read/unread state, sidebar folders/pins, hidden agents, colours, notification
  levels, agent memories.

## What it does not do yet

- **`desktop` channel** (remote screen) and browser control: the capabilities are
  not advertised, so the app hides those screens.
- **`agent-tasks` / `agent-threads`** (the task-based surface) and queue controls
  (`queue/cancel`, `steer`, `reorder`); the per-agent conversation works.
- **Routines, providers/MCP admin, storage and host admin screens** — routes not
  implemented; capabilities are not advertised.
- **Wire adapters for protocol 4–8**: peers below protocol 9 get
  `client_update_required` (426) by design.
- **Home moves (`go-away`) and `resumeToken`** — a Signal blip reconnects with a
  fresh ticket and a fixed 5 s wait instead of the bridge's backoff/resume.
- **Mailbox store writes** — the host writes only the projection tables it owns
  (agents, threads, messages, reads, attachments, memories, UI state).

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
