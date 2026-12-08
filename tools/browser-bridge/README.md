# browser-bridge (spike, issue #21)

External Chrome **CDP** attachment bridge for OpenCode-Rodin's `browser.*` tools.

OpenCode-Rodin (opencode 2.4.6) implements 44 `browser.*` tools, but they stay
hidden until a desktop "attachment" registers over the `experimental.browser`
RPC for a session. On the phone there is no desktop browser pane, and Android
Chrome exposes **no localhost CDP** — so this spike attaches a real Chrome
running on a **PC** instead: the bridge speaks CDP to that Chrome and plays
the desktop attachment role toward Rodin over HTTP.

Status: **spike skeleton**. The CDP client and the core attachment loop are
implemented against shapes pinned from source (see "RPC shapes found" below).
Everything the sources do not pin is listed as an explicit unknown — nothing
here guesses protocol fields. No installs, no npm dependencies: Bun builtins
(`fetch`, `WebSocket`) only.

## ⚠️ Security warning: CDP has NO authentication

Chrome's remote-debugging endpoint (`--remote-debugging-port`) has **no auth
at all**: anyone who can reach it can read every page, evaluate arbitrary
JavaScript in any tab, and drive the browser. Therefore:

- Bind loopback only by default (`--remote-debugging-address=127.0.0.1`), or
  a trusted LAN/VPN — never the public internet, never a shared network.
- Use a dedicated Chrome profile (a separate `--user-data-dir`) for bridge
  sessions; do not attach the bridge to your daily-driver profile.
- The Rodin side is separate: if Rodin is started with a server password,
  the bridge sends HTTP Basic `opencode:<password>` (see env vars). If Rodin
  runs passwordless, anyone who can reach its HTTP port can call the attach
  RPC — keep that port loopback/LAN-only too.

## Launch Chrome on the PC

```sh
google-chrome \
  --remote-debugging-port=9222 \
  --remote-debugging-address=127.0.0.1 \
  --user-data-dir="$HOME/.local/share/openbot-chrome-profile" \
  about:blank
```

(Chromium/Edge/Brave accept the same flags. Chrome ≥ 136 refuses
`--remote-debugging-port` with the default profile directory — hence the
dedicated `--user-data-dir` above.)

Verify from the machine running the bridge:

```sh
curl -s http://127.0.0.1:9222/json/version
```

## Run

```sh
# Reachability only (expected FAIL on the phone — no Chrome there):
bun run tools/browser-bridge/bridge.ts --selftest

# Open example.com in Chrome, evaluate document.title, close the tab:
bun run tools/browser-bridge/bridge.ts --demo

# Print the pinned RPC shapes + the unknowns list (offline, no network):
bun run tools/browser-bridge/bridge.ts --probe-rpc

# Real attach loop (needs Rodin + a live session; Ctrl-C detaches):
OPENBOT_SESSION_ID=ses_… \
OPENBOT_RODIN_URL=http://127.0.0.1:4096 \
OPENBOT_RODIN_DIRECTORY=/path/to/session/location \
  bun run tools/browser-bridge/bridge.ts
```

Exit codes: `0` ok · `2` `CDP_UNREACHABLE` · `3` `RPC_UNREACHABLE` /
`RPC_CALL_FAILED` · `4` usage/config · `1` other.
`--selftest` therefore exits `2` with a clean named line on this phone —
that is the expected result, not a crash.

## Environment variables

| Variable | Default | Meaning |
|---|---|---|
| `OPENBOT_CDP_URL` | `http://127.0.0.1:9222` | Chrome DevTools HTTP base. |
| `OPENBOT_RODIN_URL` | `http://127.0.0.1:4096` | Rodin/opencode server base (attach mode). **Assumption — see U1.** |
| `OPENBOT_SESSION_ID` | *(required for attach)* | Session to attach to; must match `^ses…`. |
| `OPENBOT_RODIN_DIRECTORY` | cwd | `location[directory]`; must equal the session's location directory (U4). |
| `OPENBOT_RODIN_PASSWORD` | *(unset)* | Basic password (user `opencode`); sent only if set (U2). |
| `OPENBOT_CONNECTION_ID` | fresh UUID | Attachment `connectionID`; the desktop mints a UUID per attachment. |

## Files

| File | Contents |
|---|---|
| `cdp.ts` | CDP client: `/json/version` → browser WebSocket, flattened target sessions, `tabs.open/list/close`, `navigate`, `evaluate`, `snapshot` (outerHTML), `screenshot`. Named errors (`CdpUnreachableError`, `CdpTimeoutError`, `CdpProtocolError`) — never a stack blowup. |
| `rpc.ts` | Rodin `experimental.browser` client + action dispatch: SSE control loop mirroring the desktop (`attached` → publish state; `command` → fetch/execute/result; `cancel` → abort, no reply), honest subset of ops, `unsupported` failures for the rest. |
| `bridge.ts` | CLI: `--selftest`, `--demo`, `--probe-rpc`, default attach loop; exit-code contract above. |

Implemented ops (honest subset): `tabs.list`, `tabs.open` (url), `tabs.focus`,
`tabs.close`, `navigate` (url), `evaluate`, `snapshot` (**degraded**: page
outer HTML, no element refs — see U7), `screenshot`, `reload`, `stop`,
`back`, `forward`, `wait` (load/text/url/delay polling). Everything else —
including workspace-file actions (`preview`, `navigate.path`), element-ref
ops (`click`, `fill`, …), `files.upload/drop`, traces/heap/lighthouse and
`tunnel.*` — replies a pinned-shape failure
`{type:"failure", code:"unsupported", …}` instead of faking success.

## RPC shapes found

Sources read for this spike (nothing below is guessed):

- `~/Projetos/opencode/packages/plugin-browser/src/rpc.ts` — `Browser.Definition`
  (`id: "experimental.browser"`, `version: 4`), `Browser.Control` union,
  `Browser.Tab/State/Command/Result/Outcome/File` wire types and bounds,
  all 44+ operations with their action/output schemas.
- `~/Projetos/opencode/packages/plugin-browser/src/{connection,machine}.ts` —
  attachment lifecycle: grant before `attached`, one attachment per session,
  request timeout 60 s, `attached`/`command`/`cancel` control emission.
- `~/Projetos/opencode-rust-lts/assets/browser/schemas.json` — Rodin's encoded
  `rpc.*` input schemas (attach/state/command/result/tunnel.*).
- `~/Projetos/opencode-rust-lts/crates/oc-core/src/browser/mod.rs` —
  `RPC_ID`, `VERSION = 4`, control event `rpc.experimental.browser.control`.
- `~/Projetos/opencode-rust-lts/crates/oc-backend/tests/browser.rs` — wire-level
  examples: `attach` input/output, `state` publish, `command` fetch, `result`
  outcomes (incl. screenshot `File` shape), rejection messages.
- `~/Projetos/opencode/packages/gui-plugins/src/browser/pane.ts` (+ `wire.ts`,
  `pane-machine.ts`) — the desktop attachment loop this bridge mirrors.
- `~/Projetos/opencode/packages/protocol/src/groups/{rpc,event,location}.ts` —
  HTTP transport: `POST /api/rpc/:rpcID/:method` body `{input}` → `{output}`,
  `GET /api/event` SSE, `location[directory]` query.
- `~/Projetos/opencode-rust-lts/crates/oc-server/src/{location,sse,auth}.rs` —
  Rodin location resolution (`?location[directory]=…` →
  `x-opencode-directory` header → cwd), SSE framing (`data: <json>`), and
  Basic-auth user `"opencode"` (auth only when a password is configured).

Summary of the pinned handshake:

```
bridge → Rodin   POST /api/rpc/experimental.browser/attach
                 {sessionID, connectionID, version:4}     (pends until closed|replaced)
bridge → Rodin   GET  /api/event?types=rpc.experimental.browser.control   (SSE)
Rodin  → bridge  control {type:"attached", connectionID, version:4}
bridge → Rodin   POST …/state    {sessionID, connectionID, state:{tabs, focusedTabID}}
Rodin  → bridge  control {type:"command", connectionID, requestID}
bridge → Rodin   POST …/command  {sessionID, connectionID, requestID}  → {output: Command}
bridge → Rodin   POST …/result   {sessionID, connectionID, requestID, outcome}
Rodin  → bridge  control {type:"cancel", connectionID, requestID}      (when a tool call times out/is interrupted)
```

`bun run tools/browser-bridge/bridge.ts --probe-rpc` prints the full pinned
tables plus the numbered unknowns (U1–U13): Rodin URL/port on the phone,
server-password configuration, session discovery, location-directory
matching, `generation` semantics, evaluate wrapping, real snapshot refs,
screenshot `FileInfo.path`, tunnel scope, and more. Those are the open
questions to close against a live Rodin before this grows past a spike.
