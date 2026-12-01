# Bun vs Rust — would Rust save memory and resources?

Short answer: **yes for the transport, but not for the total.** The dominant cost
of this stack is the agent runtime (`opencode acp` + `opencode serve`), which is
TypeScript and would stay TypeScript. Below, the numbers we actually measured and
an honest delta.

## What we measured

```
host tree total .................. 700–880 MB RSS (3 processes)
  bun run server-headless ........ ~385 MB
  opencode serve --stdio ......... ~294 MB   ← agent runtime (TS)
  opencode acp ................... ~137 MB   ← agent bridge (TS)
idle CPU ......................... 0.1–0.5 % of 8 cores
cold start to control socket ..... 6–9 s (warm: 1–3 s)
```

So **~52 % of the footprint is the agent**, not the transport. The Bun process
itself carries: the Bun runtime, the host's JS heap (control API, config, state
machine, WebRTC signalling) and `werift` (pure-TS WebRTC).

## What Rust would change (estimates, clearly labelled)

These are engineering estimates based on comparable services, **not** measured
here — we did not port it.

| Part | Bun (measured) | Rust estimate | Notes |
|---|---|---|---|
| Runtime baseline | ~90–120 MB | ~8–15 MB | no JIT, no JS heap reserve |
| Control API + state | ~40–80 MB heap | ~5–10 MB | serde_json, small state |
| WebRTC (`werift` → `webrtc-rs`) | ~150–200 MB | ~15–35 MB | biggest single win |
| Cold start | 1–3 s | 50–150 ms | no JIT warmup, no module graph |
| Binary size | n/a | 12–25 MB | static-ish musl build |
| Idle CPU | 0.1–0.5 % | ~equal | TLS/network dominated |

**Expected total for our part: 25–60 MB instead of 350–420 MB → saves ~300–360 MB
(≈ 40 % of the tree), and start becomes ~10× faster.** The agent's 430 MB stays.

If the goal is "minimum RAM on the phone", the honest ranking is:

1. **Replace the agent runtime** (430 MB) — biggest win, biggest cost: you lose
   the OpenCode/ACP ecosystem, MCP servers and the model tooling.
2. **Port the transport to Rust** (works today, keeps the agent) — saves ~300 MB,
   keeps everything else identical because the contract is a unix socket with
   JSON; the KernelSU panel does not change at all.
3. **Trim the Bun process** (achieve ~150–200 MB with `--smol`, avoiding
   Base64 buffers, streaming instead of buffering, `Bun.serve` instead of HTTP
   servers, `jsc` flags) — cheap, no rewrite, maybe 30–40 % of the Bun process.

## Why Rust also helps on Android specifically

We measured the host being killed repeatedly while the device had 122 MB free and
4.8 GB of swap: a 400 MB RSS process with a GC heap that can grow is exactly the
first target of Android's reclaim. A 40 MB process with a stable working set would
not have been killed. That is a *reliability* argument, not just a footprint one.

## Why we did not do it (yet)

- `werift` is mature and pure TypeScript; `webrtc-rs` is good but a different
  maturity curve, and WebRTC interop bugs cost days.
- The control contract is already socket+JSON, so the port is contained — it is a
  *good* future project, not a rewrite of the product.
- The panel, the module, the watchdog and the container are runtime-agnostic: they
  talk to `openbot-headless`, not to Bun. Swapping the host for a Rust binary is a
  drop-in change of one config value (`OPENBOT_HEADLESS_BUN` → any executable that
  speaks the same CLI + socket contract).

## What a Rust port would look like

```
openbot-headlessd (Rust)
├── axum + hyper over unix socket   (same /v1/status, /v1/* routes)
├── tokio                            (lifecycle, cancellation)
├── webrtc-rs + sctp                 (data channels, ICE)
├── serde_json                       (same payloads)
└── spawn(agent)                     (opencode acp — unchanged, as today)
```

CLI compatibility matters more than the language: `start|stop|restart|status --json|
metrics|logs` and the `control.sock` contract are what the module, the watchdog and
the panel depend on. Anything that implements them can replace `bun run main.ts`
without touching a single line of the Android side.
