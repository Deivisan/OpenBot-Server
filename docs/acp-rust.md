# ACP in Rust — feasibility, cost and verdict

Research note, 2026-12-07. Read-only: no code, `Cargo.toml` or test was touched.
Question: the host is already Rust (`rust/openbot-headlessd`), the agent is still
TypeScript (`opencode acp`, pinned at 2.4.5) and costs ~430–460 MB. Can the ACP side
move to Rust, and what is the real price?

Short answer: **the ACP wire already has a mature Rust SDK and the agent side has
already been written in Rust twice — but neither removes the TypeScript runtime that
actually owns the memory.** Details and numbers below.

## Verdict in one table

| Path | Effort | RAM on the phone | Risk |
|---|---|---|---|
| (a) Rust host + TS agent (today) | 0 | 0 (current ~439 MB tree) | none |
| (b) Rust ACP **client**, TS agent | already done (`src/acp.rs`, 733 lines); adopting the official crate is ~2 days of cleanup | **0** — the client lives in the host and is already tiny | low, but buys nothing in RAM |
| (c) Full agent port to Rust | in-house: months and permanent tracking; reuse: 1–2 days to test `ocd` | 0 to **−160 MB** (could get worse) with this config; −37 MB on an empty config | high: plugins, MCP, data migrations, ACP extensions drift |

Recommendation: **(a)** — keep the Rust host and the TypeScript agent, and do not
write an ACP/agent port of our own. The only remaining question worth a time-boxed
experiment is swapping the agent binary for `ocd` on a phone-like config (§6).

## 1. Is there an ACP implementation in Rust?

Yes, and it is the reference SDK, maintained by the protocol's own organisation
(formerly Zed Industries).

| Item | Fact |
|---|---|
| Crate | `agent-client-protocol` **5.7.0**, published **2026-12-07**, Apache-2.0, MSRV 1.88.0 |
| Downloads | 7.27 M total, 3.01 M recent (crates.io, 2026-12-07) |
| Repos | `agentclientprotocol/rust-sdk` (SDK), `agentclientprotocol/agent-client-protocol` (schema/spec, 4,835 stars) |
| Roles | **Client, Agent, Proxy, Conductor** — both sides of the protocol, not just types |
| Versions | stable **v1** (`Client.v1()`, `Agent.v1()`, `Proxy.v1()`); draft **v2** behind `unstable_protocol_v2` |
| Siblings | `-schema` 1.23.1, `-http` 5.7.0 (HTTP/SSE + WebSocket transport), `-rmcp` 5.7.0, `-conductor` 5.7.0, `-cookbook`, `-test`, example client `yopo` |

docs.rs for 5.7.0 describes exactly our use case: *"Clients that talk to ACP agents
(like building your own Claude Code interface) … Agents that respond to prompts."*
The SDK is proven by real agents published on crates.io (`vtcode-acp`, `zerostack`,
`dirge-agent`, `octomind`, `rho-coding-agent`, `codewhale-app-server`,
`brokk-mj-*`), including several "small footprint" Rust harnesses.

Maturity caveat, relevant to §2: the crate has **18 feature flags, none enabled by
default**, and a large part of the non-basic session surface is still `unstable_*`
(`unstable_session_fork`, `unstable_session_cursors`, `unstable_session_options`,
`unstable_session_archive`, `unstable_session_status`, `unstable_session_set_title`,
`unstable_agent_skills`, `unstable_prompt_suggestions`, `unstable_quota`).

## 2. Compatibility with OpenCode 2.4.5

**2.4.5 speaks ACP protocol version 1.** Verified against the installed binary
(`@opencode/cli` 2.4.5, `/home/deivi/.bun/install/global/.../opencode.exe`), whose
`initialize` handler returns:

```js
{ protocolVersion: 1,
  agentCapabilities: { loadSession: true,
    mcpCapabilities: { http: true, sse: false },
    promptCapabilities: { embeddedContext: true, image: true },
    sessionCapabilities: { additionalDirectories: {}, close: {}, delete: {},
                           fork: {}, list: {}, resume: {} },
    _meta: { … } },
  authMethods: [ … terminal auth … ],
  _meta: { steering: { supported: true } },
  agentInfo: { name: "OpenCode", version: <2.4.5> } }
```

Corroboration: the 2.4.5 install ships `@agentclientprotocol/sdk` **1.4.0** and the
fork pins `@agentclientprotocol/sdk` **1.9.0`; both export `PROTOCOL_VERSION = 1`.

The Rust crate's stable v1 is therefore wire-compatible with 2.4.5. The gaps are:

1. **OpenCode-specific extensions live in `_meta`**, not in the schema:
   `opencode/retry` and `opencode/compaction` on `session_info_update`, a global
   `steering.supported`, `terminal-auth` on the auth method, and out-of-spec methods
   such as `opencode/session/child_update` for subagents. The crate keeps
   `meta: Option<Map<String, Value>>` on every protocol struct, so the payloads pass
   through unchanged, but there is no typed support — a Rust agent (or client) must
   fold them itself, exactly as upstream's own Rust port does.
2. **Session surface**: `fork`, `list`, `resume`, `close`, `delete` are stable
   capabilities in 2.4.5, while the crate gates most of them behind `unstable_*`
   features (or raw routing via `Builder::new`).
3. Nothing in the host needs those today: `src/acp.rs` uses only `initialize`,
   `session/new`, `session/prompt`, `session/cancel`, `session/set_config_option`
   and `session/request_permission`. So the version question is **not** a blocker for
   us as a client; it only matters if we wrote an agent.

## 3. Has anyone ported it before? (the "earlier version" hypothesis)

Yes — twice, and both are current, not historical:

1. **Upstream OpenCode itself ships a Rust ACP agent.** In the pinned tree
   (`anomalyco/opencode` tag `v2.4.5`, commit `891bb1b`),
   `packages/cli-rs/crates/acp/` is the crate **`opencode-acp`**, "The ACP agent
   (C.11)": 26 source files, **7,758 lines** of Rust, plus ~6,000 lines of parity
   tests and recorded fixtures against the TypeScript implementation. `opencode-native acp`
   exists as a command. But the crate's own doc says it *"serves the Agent Client
   Protocol over stdio and starts a private HTTP server for the session"* — it is a
   client of the TypeScript server, and `packages/cli-rs/README.md` states the binary
   **"does not ship yet"**. So the ACP layer at exactly 2.4.5 is already Rust; the
   memory-heavy runtime behind it is not.
2. **`sphinxid/ocd` is a full OpenCode v2 rewrite in Rust**, MIT, 13 stars, v0.5.5,
   including ACP (`crates/ocd/src/acp.rs`, **3,909 lines**, per its header a port of
   `cli/src/acp/*.ts` with retries, compaction, child sessions, permissions,
   elicitation, MCP and error mapping). It **tracks 2.4.5** (tag `v2.4.5`,
   commit `891bb1b`) and its `docs/COMPATIBILITY.md` records that it was *"first
   ported from branch `v2` at commit `4617210` (2.0.26)"* and then caught up through
   2.1.4, 2.2.x, 2.3.x, 2.4.1, 2.4.3 and 2.4.5. This repo already ran it:
   `docs/rust-vs-bun.md` measured `ocd 0.5.4` against `openbot-headlessd` with no
   code change (`agent_state=ready`, 490 models, one turn in 3.76 s).

So the memory is right about *"they did it for an earlier version"* — the port
started at 2.0.26 — but it is stale: that port now claims parity with the exact
version we pin. A third data point is `cola-io/codex-acp` (Rust, Apache-2.0), which
shows the same pattern of a Rust ACP facade over a non-Rust agent core.

## 4. How much would have to be ported

| Layer | Where it lives | Size |
|---|---|---|
| ACP **client** (what the phone runs) | fork `src/backend/acp-*.ts` | **9,755 lines** TS (+1,101 adjacent: `agent-client.ts`, `custom-acp-agents-client.ts`) |
| …already in Rust | `rust/openbot-headlessd/src/acp.rs` | **733 lines** (13× smaller; drops Electron-only flavors/sign-in) |
| ACP **agent** (server side) | opencode 2.4.5 `packages/cli/src/acp/*.ts` | **3,756 lines** TS in 20 files (+~4,800 lines of tests) |
| …already in Rust upstream | `packages/cli-rs/crates/acp/` | **7,758 lines** Rust (+~5,400 lines of tests) |
| Agent core behind ACP | opencode `packages/core`, `packages/ai`, `packages/server`, `packages/cli` | **11.8 MB + 3.8 MB + 1.0 MB + 1.1 MB** of TS (bytes; too many files to line-count honestly) |
| Reference full port | `sphinxid/ocd` | **833** Rust files, **20.3 MB** of `.rs` (no tests), 20 crates |

Hard blockers, in the order they hurt:

- **Effect TS is the architecture, not a dependency.** 16 of the 20 ACP files import
  `effect`; `packages/core/src/tool.ts`, `packages/ai/src/ai.ts`, the CLI entry point
  and the database layer are all Effect programs. A port is a re-architecture in
  `tokio`, not a translation.
- **Data layer**: Drizzle ORM over `effect-sqlite`/`bun:sqlite`, with generated
  migrations. Production `opencode.db` is 190 MB with 20k messages / 15k parts.
- **Bun runtime APIs**: `Bun.file`, `Bun.spawn`, `bun:ffi`, `bun:sqlite` are present
  throughout the 2.4.5 binary (string census: `bun:sqlite` 20, `bun:ffi` 30,
  `Bun.spawn` 8).
- **Node APIs**: `node:child_process` (shell tool, LSP, MCP stdio), `node:http`,
  `undici`, `ws` (private server, providers, MCP HTTP/WebSocket).
- **Plugins and MCP stay Node regardless.** JS plugins run in-process or in a Bun
  helper, and every MCP server is a separate Node/Bun process. This is precisely why
  `ocd` measured **heavier** than opencode on this project's config (§5).
- **Provider stack**: the AI SDK-based providers, OAuth/device flows and token
  refresh in `packages/ai` are a product of their own.

## 5. Where the 430–460 MB actually is

Two measurements of the same phone, same agent version:

| Process | Audit 2026-12-07 (`docs/auditoria-acp-host-2026-12-07.md`) | `docs/measured.md` |
|---|---:|---:|
| `opencode acp` (the ACP wrapper) | 85 MiB | 137 MB |
| `opencode … serve --stdio` (private TS server) | 354 MiB | 294 MB |
| **agent pair** | **~439 MiB** | **~431 MB** |
| `opencode-pty` daemon | 10 MiB | — |
| Rust host, idle | ~1 MB (see `AGENTS.md`) | — |

The ACP layer is the **wrapper**; the 294–354 MB is the TypeScript server doing
sessions, providers, tools and SQLite. Porting the wrapper is worth ~85–100 MB at
best — consistent with the `ocd` measurement in this repo, where the wrapper shrank
121 MB → 37 MB and the whole tree went 436 MB → 399 MB on an **empty** config. On the
**real** config (plugins + 6 MCPs, after one turn) the same swap went 845 MB → **1,004
MB**, because plugins then run in a Bun helper of their own.

## 6. Verdict per path

**(a) Keep the Rust host + TypeScript agent (today).** Effort 0, RAM delta 0, risk
none. This is the status quo and it is not leaving performance on the table at the
ACP boundary.

**(b) Rust ACP client, TypeScript agent.** Already implemented: `src/acp.rs` is a
733-line ACP client that speaks the same framing and methods as the Bun host.
Replacing it with the official crate is plausible cleanup (retry/backoff, typed
schema, `_meta` helpers) at ~2 days, **but it cannot save RAM** — it runs inside the
1 MB host, not in the 439 MB agent pair. It also would not remove `acp-client.ts`
from the Electron app fork, which is a different product (desktop) and has no bearing
on the phone.

**(c) Full port of the agent to Rust.** Three variants:

- *Port the ACP agent only, keep the TS server* (what upstream's `opencode-acp`
  crate is): saves the wrapper only, ~85–100 MB ceiling, and still leaves a TS server
  plus plugins/MCP. Not worth it for us, and the crate does not ship.
- *Write our own full agent*: ≥6 months to reach the parity `ocd` reached in ~8 weeks
  with a dedicated rewrite (first commit 2026-10-13, parity at 2.4.5 on 2026-12-07),
  then permanent tracking of every upstream release, ACP `_meta` drift, Drizzle
  migrations and plugin ABI. RAM gain on our config: **0 to negative**.
- *Swap in `ocd`*: 1–2 days, no code; measured −37 MB on an empty config but **+159
  MB** on the real one. Only interesting on a phone with a minimal config.

**Recommendation: (a).** The 440 MB is the TypeScript core, not ACP; the only Rust
ACP that exists at 2.4.5 still talks to that core; and the only full port in
existence is heavier on our actual workload because of the Bun plugin host. The
question should be closed unless a phone-like config (no desktop MCP set, plugins
off) shows a real ≥100 MB win.

**Bounded next step, if someone wants the number:** one spike, time-boxed to two
days — run `OPENBOT_HEADLESS_ACP_BIN=ocd` on a reserved device with the phone config,
one turn, then measure tree RSS after the turn and after 5 idle minutes; keep only if
the tree is ≥100 MB smaller *and* the ACP behaviors we rely on (streaming, interrupt,
config options, subagent child updates) still pass `tests/remote-e2e.sh`.

## Sources

| # | Source | Version / commit | Date | Used for |
|---|---|---|---|---|
| 1 | https://crates.io/crates/agent-client-protocol | 5.7.0 | 2026-12-07 | version, license, downloads, MSRV, roles |
| 2 | https://docs.rs/agent-client-protocol/5.7.0/agent_client_protocol/ | 5.7.0 | 2026-12-07 | Client/Agent/Proxy API, v1 stable / v2 draft, `meta: Option<Map<String, Value>>` |
| 3 | https://docs.rs/crate/agent-client-protocol/5.7.0/features | 5.7.0 | 2026-12-07 | 18 feature flags, `unstable_session_*` list |
| 4 | https://crates.io/crates/agent-client-protocol-schema | 1.23.1 | 2026-12-07 | schema crate version/date |
| 5 | https://crates.io/crates/agent-client-protocol-http | 5.7.0 | 2026-12-07 | HTTP/WS transport exists |
| 6 | https://github.com/agentclientprotocol/rust-sdk | main @ 2026-12-07 | 2026-12-07 | crates, roles, v1/v2 statement |
| 7 | https://github.com/agentclientprotocol/agent-client-protocol | 4,835 stars | 2026-12-07 | reference implementation, Apache-2.0 |
| 8 | https://agentclientprotocol.com/protocol/overview | docs "Protocol v1 — Latest", "Schema v2 — Preview" | 2026-12-07 | protocol version status |
| 9 | https://github.com/anomalyco/opencode/tree/v2.4.5/packages/cli-rs/crates/acp | tag `v2.4.5`, commit `891bb1b` | 2026-12-07 | Rust ACP agent (7,758 lines), "does not ship yet" |
| 10 | https://github.com/anomalyco/opencode/tree/v2.4.5/packages/cli/src/acp | tag `v2.4.5`, commit `891bb1b` | 2026-12-07 | TS ACP agent (3,756 lines, 20 files) |
| 11 | https://github.com/sphinxid/ocd | v0.5.5, tracks 2.4.5 (`891bb1b`) | 2026-12-07 | full Rust rewrite incl. ACP (3,909 lines), MIT |
| 12 | https://github.com/sphinxid/ocd/blob/main/docs/COMPATIBILITY.md | main | 2026-12-07 | ported from 2.0.26 → 2.4.5, parity scenarios |
| 13 | https://github.com/cola-io/codex-acp | Apache-2.0, 142 stars | 2026-12-07 | Rust ACP facade over a non-Rust core (pattern) |
| 14 | `docs/rust-vs-bun.md` (this repo) | HEAD `a5bbf5e` | 2026-12-07 | ocd 0.5.4 measurement: 436/399 MB empty, 845/1,004 MB real, 2.3/3.8 s turn |
| 15 | `docs/auditoria-acp-host-2026-12-07.md` (this repo) | HEAD `a5bbf5e` | 2026-12-07 | RSS split: `acp` 85 MiB + `serve --stdio` 354 MiB |
| 16 | `rust/openbot-headlessd/src/acp.rs` (this repo) | HEAD `a5bbf5e` | 2026-12-07 | existing Rust ACP client: 733 lines, methods used |
| 17 | `~/Projetos/openbot` @ `headless-server-mode-0850` | commit `7ca17a9b` | 2026-12-07 | fork: `@agentclientprotocol/sdk` 1.9.0, `acp-*.ts` 9,755 lines, node imports |
| 18 | `~/.bun/install/global/node_modules/@opencode/cli` | 2.4.5, `@agentclientprotocol/sdk` 1.4.0 | installed 2026-12-05 | `protocolVersion: 1`, capabilities, `_meta` extensions, Bun/Node string census |
