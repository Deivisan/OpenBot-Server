#!/usr/bin/env bun
// CLI for the external-Chrome CDP bridge spike (issue #21). Bun builtins only.
//
//   bun run tools/browser-bridge/bridge.ts --selftest   # CDP reachability probe
//   bun run tools/browser-bridge/bridge.ts --demo       # open example.com, read title
//   bun run tools/browser-bridge/bridge.ts --probe-rpc  # print pinned RPC shapes + unknowns
//   bun run tools/browser-bridge/bridge.ts              # attach to Rodin (needs env, see --help)
//
// Exit codes (documented, stable):
//   0  success (selftest PASS / demo ok / probe printed / attach loop ended cleanly)
//   2  CDP_UNREACHABLE  (expected on the phone: no Chrome with --remote-debugging-port)
//   3  RPC_UNREACHABLE / RPC_CALL_FAILED (Rodin endpoint)
//   4  usage / missing config
//   1  anything else

import { CdpClient, CdpProtocolError, CdpTimeoutError, CdpUnreachableError, describeCause } from "./cdp.ts";
import { RodinBrowserBridge, RpcCallError, RpcUnreachableError } from "./rpc.ts";

const USAGE = `browser-bridge — external Chrome CDP attachment for OpenCode-Rodin browser.* tools (spike, issue #21)

Usage:
  bun run tools/browser-bridge/bridge.ts --selftest
  bun run tools/browser-bridge/bridge.ts --demo
  bun run tools/browser-bridge/bridge.ts --probe-rpc
  bun run tools/browser-bridge/bridge.ts            (attach loop; Ctrl-C detaches)

Environment:
  OPENBOT_CDP_URL          Chrome DevTools HTTP base (default http://127.0.0.1:9222)
  OPENBOT_RODIN_URL        Rodin/opencode server base for attach mode (default http://127.0.0.1:4096)
  OPENBOT_SESSION_ID       Rodin session to attach to (^ses…; required for attach mode)
  OPENBOT_RODIN_DIRECTORY  location[directory]; must equal the session's location (default: cwd)
  OPENBOT_RODIN_PASSWORD   optional Basic password (user "opencode"); omit if Rodin has no password
  OPENBOT_CONNECTION_ID    optional fixed connectionID (default: fresh UUID, like the desktop)

Exit codes: 0 ok · 2 CDP_UNREACHABLE · 3 RPC_UNREACHABLE/RPC_CALL_FAILED · 4 usage/config · 1 other

WARNING: CDP has no authentication. Bind Chrome --remote-debugging-address to loopback or a trusted LAN only.
`;

function envConfig() {
  return {
    cdpUrl: process.env.OPENBOT_CDP_URL ?? "http://127.0.0.1:9222",
    rodinUrl: process.env.OPENBOT_RODIN_URL ?? "http://127.0.0.1:4096",
    sessionID: process.env.OPENBOT_SESSION_ID ?? "",
    directory: process.env.OPENBOT_RODIN_DIRECTORY ?? process.cwd(),
    password: process.env.OPENBOT_RODIN_PASSWORD || undefined,
  };
}

async function selftest(cdpUrl: string): Promise<number> {
  const cdp = new CdpClient(cdpUrl);
  try {
    const v = await cdp.fetchVersion();
    console.log(`SELFTEST PASS cdp=${cdpUrl} browser=${JSON.stringify(v.browser)}`);
    return 0;
  } catch (cause) {
    if (cause instanceof CdpUnreachableError) {
      console.log(`SELFTEST FAIL CDP_UNREACHABLE cdp=${cdpUrl} ${cause.message}`);
      return 2;
    }
    console.log(`SELFTEST FAIL ${cause instanceof Error ? cause.name : "ERROR"} cdp=${cdpUrl} ${describeCause(cause)}`);
    return cause instanceof CdpProtocolError || cause instanceof CdpTimeoutError ? 2 : 1;
  }
}

async function demo(cdpUrl: string): Promise<number> {
  const cdp = new CdpClient(cdpUrl);
  let targetId: string | undefined;
  try {
    await cdp.connect();
    targetId = await cdp.openTarget("https://example.com/");
    await cdp.navigate(targetId, "https://example.com/");
    const title = await cdp.evaluate(targetId, "document.title");
    console.log(`DEMO PASS title=${JSON.stringify(title)}`);
    return 0;
  } catch (cause) {
    if (cause instanceof CdpUnreachableError) {
      console.log(`DEMO FAIL CDP_UNREACHABLE cdp=${cdpUrl} ${cause.message}`);
      return 2;
    }
    console.log(`DEMO FAIL ${cause instanceof Error ? cause.name : "ERROR"} cdp=${cdpUrl} ${describeCause(cause)}`);
    return 1;
  } finally {
    if (targetId) await cdp.closeTarget(targetId).catch(() => undefined);
    cdp.close();
  }
}

const PROBE = `experimental.browser RPC — pinned shapes vs unknowns (source-cited; nothing invented)

PINNED (verified in both trees)
  RPC id "experimental.browser", protocol version 4.
    plugin-browser/src/rpc.ts: Definition = Rpc.define({ id: "experimental.browser", … })
    Rodin crates/oc-core/src/browser/mod.rs: RPC_ID, VERSION=4, CONTROL="rpc.experimental.browser.control"

  Transport (HTTP, upstream protocol + Rodin server):
    POST /api/rpc/experimental.browser/{method}?location[directory]=<enc(directory)>
         (+ header x-opencode-directory: <encodeURIComponent(directory)>; omit both = server cwd)
         body    {"input": {…}}
         success {"output": …}        (void methods: {})
         failure HTTP 400 {"_tag":"RpcError","type":…,"message":…,"data":…}
    GET  /api/event?types=rpc.experimental.browser.control     (SSE: "data: <json>\\n\\n")
         envelope {id, created, type:"rpc.experimental.browser.control", location, data:{…Control}}
    Auth: HTTP Basic user "opencode" ONLY when the server has a non-empty password
          (Rodin oc-server/src/auth.rs USERNAME="opencode"; no password configured = no auth).

  Methods (plugin-browser/src/rpc.ts Definition; Rodin assets/browser/schemas.json rpc.*):
    attach        in  {sessionID:^ses…, connectionID:string, version:4}
                  out "closed" | "replaced"   (long-lived: pends for the attachment's lifetime;
                                               grant is written before the \`attached\` control fires)
    state         in  {sessionID, connectionID, state:Browser.State}   out void
    command       in  {sessionID, connectionID, requestID}              out Browser.Command
    result        in  {sessionID, connectionID, requestID, outcome:Browser.Outcome}  out void
    tunnel.ticket in  {sessionID, connectionID, protocol:1}            out {ticket,expiresIn,protocol:1,path:"/api/experimental/browser/tunnel"}
    tunnel.grant  in  {sessionID, connectionID, target:{host,port}, ports?}  out void
    tunnel.open   in  {sessionID, connectionID, target:{host,port}}     out tunnelID:string
    tunnel.read   in  {sessionID, connectionID, tunnelID}               out {data:base64(≤64KiB), eof:boolean}
    tunnel.write  in  {sessionID, connectionID, tunnelID, data:base64, end?}  out void
    tunnel.close  in  {sessionID, connectionID, tunnelID}               out void
    errors: only "unavailable" declared; system failures use rpc.unavailable |
            rpc.method_not_found | rpc.invalid_input | rpc.invalid_output | rpc.internal.

  Control events (Browser.Control, union on \`type\`):
    {type:"attached", connectionID, version:4, capabilities?:string[]}   capabilities ["tunnel.ws.v1"] iff stream tunnel on
    {type:"command",  connectionID, requestID}
    {type:"cancel",   connectionID, requestID}

  Wire types (rpc.ts):
    Browser.Tab     {id:/^tab_[a-f0-9-]{36}$/, url:≤16384, title:≤2048, loading:bool,
                     loadError?:≤2048, canGoBack:bool, canGoForward:bool, generation:int≥0}
    Browser.State   {tabs:Tab[], focusedTabID:TabID|null}
    Browser.Command {action:{type:<op>, …fields}, generation?:int, files:Browser.File[], inspect?:bool, target?:{resources:string[],key:string}}
    Browser.Result  {value:JSON, files:Browser.File[]}
    Browser.File    {id:/^file_[a-f0-9-]{36}$/, name:≤2048, mime:≤2048, data:base64 ≤5MiB}
    Browser.Outcome {type:"success",result} | {type:"failure",code:≤2048,message:≤2048}
    Failure codes server acts on: condition_unmet, document_changed, stale_ref,
      preview_unavailable, sign_in_required (+ general operation_failed, navigation_failed, unsupported).

  Desktop loop (gui-plugins/src/browser/pane.ts; Rodin crates/oc-backend/tests/browser.rs):
    subscribe events → attach({…,version:4}) → on \`attached\` publish state →
    on \`command\` fetch rpc.command, execute, reply rpc.result → on \`cancel\` abort (no reply).
    Undecodable op → failure {code:"unsupported", message:"This desktop cannot decode …"}.
    Server request timeout 60s (REQUEST_TIMEOUT[_MS]); attach outcome "closed"|"replaced".

UNKNOWNS (do not guess these; spike leaves TODOs)
  U1 Rodin base URL/port on the phone. Bridge default http://127.0.0.1:4096 is an
     ASSUMPTION (upstream serve default) — must be confirmed against the live Rodin serve config.
  U2 Rodin server-password env/config name. Bridge sends Basic opencode:<OPENBOT_RODIN_PASSWORD>
     only if set; if Rodin runs passwordless, no header is sent. Confirm how the ACP-spawned
     Rodin is launched on the phone (the Bun host spawns it; password may not exist at all).
  U3 sessionID discovery. Attach needs an explicit sessionID (^ses…). GET /api/session exists
     (session.list) but its pagination/location filtering was not pinned for the spike;
     bridge takes OPENBOT_SESSION_ID from the operator/host.
  U4 Location directory must canonically equal the session's location directory, else attach
     fails "Session belongs to another location." OPENBOT_RODIN_DIRECTORY must match the
     ACP session cwd on the phone. (Rodin test harness used ?directory=…. — the live server
     reads ?location[directory]=… / x-opencode-directory / cwd; publishState path untested live.)
  U5 Tab \`generation\` semantics. Desktop bumps it per document change; spike bumps per
     navigate/reload/history call. Tools use it to detect stale pages — parity unverified.
  U6 evaluate script wrapping. Upstream: expression OR statements with top-level return/await;
     element form is a function taking the element. Spike wraps only when /await|^return/ matches
     (cdp.ts evaluate). Desktop chromium executeJS (gui-plugins) not yet diffed.
  U7 snapshot format. Desktop content = accessibility-tree text with @e<digits> refs
     (Ref /^@?e[1-9][0-9]*$/, MAX_TEXT 100000). Spike sends outerHTML (schema-valid:
     {tab,content,truncated}) — click/fill/drag/check/etc. therefore stay "unsupported".
     Honest fix needs Accessibility.getFullAXTree → ref mapping (future work, not guessed here).
  U8 screenshot FileInfo.path. \`saved\` = {tab, files:FileInfo[]} and FileInfo.path is required;
     server exports Result.files and rewrites paths (connection.ts/files.ts). Spike sends the
     bare file name as path — confirm Rodin accepts/rewrites it live.
  U9 loading/loadError/focusedTabID derivation from CDP events (Page.frameNavigated,
     Target.targetInfoChanged, visibility/focus) vs desktop pane events.
  U10 tunnel.* : stream tunnel (capabilities ["tunnel.ws.v1"], WS ticket at
      /api/experimental/browser/tunnel) is OFF in release Rodin (mod.rs: browser_stream_tunnel
      off in release builds). Legacy relay exists so the DESKTOP proxy can serve phone-localhost
      previews; PC Chrome loads URLs directly, so spike omits tunnel.*. Confirm a tunnel-less
      attachment still grants browser tools (Rodin tests attach without capabilities — pinned OK).
  U11 preview / navigate.path / files.upload / files.drop need files from the PHONE workspace
      disk; a PC-side Chrome bridge cannot serve them honestly → "unsupported" failures.
  U12 workspaceID: HTTP LocationQuery carries only directory (protocol groups/location.ts),
      while pane.ts plugin options also carry workspace. Confirm multi-workspace sessions
      attach correctly with directory alone on Rodin.
  U13 attach lifecycle edges: desktop retries attach on "unavailable" while connecting and a
      prewarmed stream WS may own liveness past an idle-timed-out attach HTTP request (pane.ts).
      Spike: single attempt; aborting the fetch detaches. Confirm no reconnect dance is required.
`;

async function attachMode(): Promise<number> {
  const cfg = envConfig();
  if (!cfg.sessionID) {
    console.error("FAIL CONFIG OPENBOT_SESSION_ID is required for attach mode (see --probe-rpc U3)");
    return 4;
  }
  if (!/^ses/.test(cfg.sessionID)) {
    console.error(`FAIL CONFIG OPENBOT_SESSION_ID must match ^ses… (Browser $defs Session.ID), got ${cfg.sessionID}`);
    return 4;
  }
  const cdp = new CdpClient(cfg.cdpUrl);
  try {
    await cdp.connect();
  } catch (cause) {
    if (cause instanceof CdpUnreachableError) {
      console.log(`ATTACH FAIL CDP_UNREACHABLE cdp=${cfg.cdpUrl} ${cause.message}`);
      return 2;
    }
    console.log(`ATTACH FAIL ${cause instanceof Error ? cause.name : "ERROR"} ${describeCause(cause)}`);
    return 1;
  }
  const bridge = new RodinBrowserBridge(
    {
      rodinUrl: cfg.rodinUrl,
      directory: cfg.directory,
      sessionID: cfg.sessionID,
      password: cfg.password,
      connectionID: process.env.OPENBOT_CONNECTION_ID || undefined,
    },
    cdp,
  );
  const onLine = (line: string) => console.log(`[browser-bridge] ${line}`);
  const stop = () => bridge.stop();
  process.on("SIGINT", stop);
  process.on("SIGTERM", stop);
  console.log(
    `[browser-bridge] attaching session=${cfg.sessionID} connection=${bridge.connectionID} ` +
      `rodin=${cfg.rodinUrl} dir=${cfg.directory} cdp=${cfg.cdpUrl}`,
  );
  try {
    const outcome = await bridge.run(onLine);
    console.log(`ATTACH END outcome=${outcome}`);
    return 0;
  } catch (cause) {
    if (cause instanceof RpcUnreachableError || cause instanceof RpcCallError) {
      console.log(`ATTACH FAIL ${cause.code} ${describeCause(cause)}`);
      return 3;
    }
    console.log(`ATTACH FAIL ${cause instanceof Error ? cause.name : "ERROR"} ${describeCause(cause)}`);
    return 1;
  } finally {
    cdp.close();
  }
}

async function main(argv: string[]): Promise<number> {
  const cfg = envConfig();
  const flags = new Set(argv.filter((a) => a.startsWith("--")));
  const unknown = [...flags].filter((f) => !["--selftest", "--demo", "--probe-rpc", "--help", "-h"].includes(f));
  if (unknown.length > 0) {
    console.error(`unknown flag(s): ${unknown.join(", ")}\n\n${USAGE}`);
    return 4;
  }
  if (flags.has("--help") || flags.has("-h")) {
    console.log(USAGE);
    return 0;
  }
  if (flags.has("--probe-rpc")) {
    console.log(PROBE);
    return 0;
  }
  if (flags.has("--selftest")) return selftest(cfg.cdpUrl);
  if (flags.has("--demo")) return demo(cfg.cdpUrl);
  if (flags.size === 0) return attachMode();
  console.error(USAGE);
  return 4;
}

process.exit(await main(process.argv.slice(2)));
