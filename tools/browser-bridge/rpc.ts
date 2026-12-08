// Rodin `experimental.browser` attachment client (issue #21 spike).
//
// Shapes below are PINNED from the two source trees (see README.md "RPC shapes"):
//   - ~/Projetos/opencode/packages/plugin-browser/src/rpc.ts  (Browser.Definition, version 4)
//   - ~/Projetos/opencode-rust-lts/assets/browser/schemas.json (rpc.* inputs)
//   - ~/Projetos/opencode-rust-lts/crates/oc-backend/tests/browser.rs (wire examples)
//   - ~/Projetos/opencode/packages/gui-plugins/src/browser/pane.ts (desktop loop)
//
// Transport (pinned):
//   POST {RODIN_URL}/api/rpc/experimental.browser/{attach|state|command|result}
//        body {"input": {...}}, query ?location[directory]=… (+ x-opencode-directory header)
//        success {"output": …} (absent for void), errors {_tag,type,message,data?} (HTTP 400)
//   GET  {RODIN_URL}/api/event?types=rpc.experimental.browser.control  (SSE, `data: <json>` lines)
//        event envelope {id, created, type, location, data:{type,connectionID,requestID?,version?,capabilities?}}
//
// Nothing here is invented: where the desktop does something this spike cannot
// do honestly (workspace-file previews, accessibility-tree refs, tunnel proxying),
// the bridge replies a `failure` outcome with code "unsupported" — the same
// pattern the desktop uses for operations it cannot decode (pane.ts `run`).

import { CdpClient, CdpProtocolError, type CdpTargetInfo } from "./cdp.ts";

export const RPC_ID = "experimental.browser";
export const PROTOCOL_VERSION = 4 as const;
export const CONTROL_EVENT = "rpc.experimental.browser.control";

/** Named error: Rodin HTTP endpoint unreachable or answered a non-RPC error. */
export class RpcUnreachableError extends Error {
  readonly code = "RPC_UNREACHABLE" as const;
  constructor(message: string) {
    super(message);
    this.name = "RpcUnreachableError";
  }
}

/** Named error: Rodin answered with a declared/system RPC failure. */
export class RpcCallError extends Error {
  readonly code = "RPC_CALL_FAILED" as const;
  constructor(
    readonly type: string,
    message: string,
  ) {
    super(message);
    this.name = "RpcCallError";
  }
}

export type BrowserTab = {
  id: string;
  url: string;
  title: string;
  loading: boolean;
  loadError?: string;
  canGoBack: boolean;
  canGoForward: boolean;
  generation: number;
};

export type BrowserState = { tabs: BrowserTab[]; focusedTabID: string | null };

type TabEntry = {
  tabID: string; // tab_<uuid> (Browser.TabID: /^tab_[a-f0-9-]{36}$/)
  targetId: string; // CDP targetId
  generation: number;
  loading: boolean;
  loadError?: string;
};

const MAX_URL = 16_384;
const MAX_TITLE = 2_048;
const MAX_TEXT = 100_000;
const srvText = (s: string, max: number) => (s.length <= max ? s : s.slice(0, max));

function mintTabID(): string {
  return `tab_${crypto.randomUUID()}`;
}
function mintFileID(): string {
  return `file_${crypto.randomUUID()}`;
}

export type BridgeConfig = {
  rodinUrl: string; // e.g. http://127.0.0.1:4096 (operator-supplied; see README unknowns)
  directory: string; // location[directory]; MUST equal the session's location directory
  sessionID: string; // ^ses…
  password?: string; // optional Basic password (user "opencode"); see README
  connectionID?: string; // default: fresh UUID (what the desktop does)
};

export class RodinBrowserBridge {
  readonly #cfg: BridgeConfig;
  readonly #cdp: CdpClient;
  readonly #connectionID: string;
  readonly #tabs = new Map<string, TabEntry>(); // tabID -> entry
  readonly #byTarget = new Map<string, TabEntry>(); // CDP targetId -> entry
  #focusedTabID: string | null = null;
  #aborts = new Map<string, AbortController>();
  #stopped = false;
  #abortAttach: AbortController | undefined;

  constructor(cfg: BridgeConfig, cdp: CdpClient) {
    this.#cfg = { ...cfg, rodinUrl: cfg.rodinUrl.replace(/\/+$/, "") };
    this.#cdp = cdp;
    this.#connectionID = cfg.connectionID ?? crypto.randomUUID();
  }

  get connectionID(): string {
    return this.#connectionID;
  }

  get sessionID(): string {
    return this.#cfg.sessionID;
  }

  #headers(): Record<string, string> {
    const h: Record<string, string> = {
      "content-type": "application/json",
      "x-opencode-directory": encodeURIComponent(this.#cfg.directory),
    };
    if (this.#cfg.password) {
      h.authorization = `Basic ${Buffer.from(`opencode:${this.#cfg.password}`).toString("base64")}`;
    }
    return h;
  }

  /** POST /api/rpc/experimental.browser/<method>. Returns `output` (undefined for void). */
  async rpcCall(method: string, input: Record<string, unknown>, opts: { signal?: AbortSignal; timeoutMs?: number } = {}): Promise<unknown> {
    const url =
      `${this.#cfg.rodinUrl}/api/rpc/${RPC_ID}/${method}` +
      `?location[directory]=${encodeURIComponent(this.#cfg.directory)}`;
    let res: Response;
    try {
      res = await fetch(url, {
        method: "POST",
        headers: this.#headers(),
        body: JSON.stringify({ input }),
        signal: opts.signal ?? AbortSignal.timeout(opts.timeoutMs ?? 15_000),
      });
    } catch (cause) {
      if (opts.signal?.aborted) throw cause;
      throw new RpcUnreachableError(
        `POST ${url} failed (${cause instanceof Error ? cause.message : String(cause)}). ` +
          `Is Rodin serving at ${this.#cfg.rodinUrl}? See README.md.`,
      );
    }
    const body = (await res.json().catch(() => null)) as Record<string, unknown> | null;
    if (!res.ok || body?.type || body?._tag === "RpcError") {
      const type = typeof body?.type === "string" ? body.type : `http_${res.status}`;
      const message = typeof body?.message === "string" ? body.message : `HTTP ${res.status} from Rodin`;
      throw new RpcCallError(type, message);
    }
    return body?.output;
  }

  #attachment(extra: Record<string, unknown> = {}): Record<string, unknown> {
    return { sessionID: this.#cfg.sessionID, connectionID: this.#connectionID, ...extra };
  }

  /** Publish Browser.State (tabs.list's output shape). Best-effort during shutdown. */
  async publishState(): Promise<void> {
    const state = await this.state();
    await this.rpcCall("state", this.#attachment({ state })).catch((e) => {
      console.error(`[browser-bridge] state publish failed: ${e instanceof Error ? e.message : String(e)}`);
    });
  }

  async state(): Promise<BrowserState> {
    await this.#adoptExistingPageTargets();
    const tabs: BrowserTab[] = [];
    for (const entry of this.#tabs.values()) {
      tabs.push(await this.#tabWire(entry));
    }
    return { tabs, focusedTabID: this.#focusedTabID };
  }

  /** Adopt page targets that already exist in Chrome (desktop lists all its tabs). */
  async #adoptExistingPageTargets(): Promise<void> {
    let targets: CdpTargetInfo[];
    try {
      targets = await this.#cdp.targets();
    } catch {
      return;
    }
    for (const t of targets) {
      if (t.type !== "page" || this.#byTarget.has(t.targetId)) continue;
      const entry: TabEntry = { tabID: mintTabID(), targetId: t.targetId, generation: 0, loading: false };
      this.#tabs.set(entry.tabID, entry);
      this.#byTarget.set(t.targetId, entry);
    }
    // Drop entries whose CDP target vanished.
    const alive = new Set(targets.map((t) => t.targetId));
    for (const entry of [...this.#tabs.values()]) {
      if (!alive.has(entry.targetId)) {
        this.#tabs.delete(entry.tabID);
        this.#byTarget.delete(entry.targetId);
        if (this.#focusedTabID === entry.tabID) this.#focusedTabID = null;
      }
    }
  }

  async #tabWire(entry: TabEntry): Promise<BrowserTab> {
    let url = "about:blank";
    let title = "";
    try {
      const targets = await this.#cdp.targets();
      const info = targets.find((t) => t.targetId === entry.targetId);
      if (info) {
        url = info.url || url;
        title = info.title || "";
      }
    } catch {
      // keep last-known fallbacks below
    }
    if (!title) {
      try {
        const t = await this.#cdp.evaluate(entry.targetId, "document.title", { timeoutMs: 2000 });
        if (typeof t === "string") title = t;
      } catch {
        // title stays empty; Rodin only bounds its length
      }
    }
    const hist = await this.#cdp.navigationHistory(entry.targetId).catch(() => ({ currentIndex: 0, entries: [] }));
    const wire: BrowserTab = {
      id: entry.tabID,
      url: srvText(url || "about:blank", MAX_URL),
      title: srvText(title, MAX_TITLE),
      loading: entry.loading,
      canGoBack: hist.currentIndex > 0,
      canGoForward: hist.currentIndex < hist.entries.length - 1,
      generation: entry.generation,
    };
    if (entry.loadError) wire.loadError = srvText(entry.loadError, MAX_TITLE);
    return wire;
  }

  #entryFor(tabID: unknown): TabEntry {
    if (typeof tabID !== "string" || !this.#tabs.has(tabID)) {
      throw new Error(`unknown tabID ${JSON.stringify(tabID)} (call browser.tabs.list for current IDs)`);
    }
    return this.#tabs.get(tabID)!;
  }

  /** Execute one Browser.Action against CDP. Returns {value, files} for a success outcome. */
  async execute(action: Record<string, unknown>): Promise<{ value: unknown; files: unknown[] }> {
    const type = typeof action.type === "string" ? action.type : "";
    switch (type) {
      case "tabs.list":
        return { value: await this.state(), files: [] };
      case "tabs.open":
        return { value: await this.#tabsOpen(action), files: [] };
      case "tabs.focus": {
        const entry = this.#entryFor(action.tabID);
        await this.#cdp.activateTarget(entry.targetId);
        this.#focusedTabID = entry.tabID;
        await this.publishState();
        return { value: await this.#tabWire(entry), files: [] };
      }
      case "tabs.close": {
        const entry = this.#entryFor(action.tabID);
        await this.#cdp.closeTarget(entry.targetId);
        this.#tabs.delete(entry.tabID);
        this.#byTarget.delete(entry.targetId);
        if (this.#focusedTabID === entry.tabID) this.#focusedTabID = null;
        const state = await this.state();
        await this.publishState();
        return { value: state, files: [] };
      }
      case "navigate":
        return { value: await this.#navigate(action), files: [] };
      case "evaluate":
        return { value: await this.#evaluate(action), files: [] };
      case "snapshot":
        return { value: await this.#snapshot(action), files: [] };
      case "screenshot":
        return this.#screenshot(action);
      case "reload": {
        const entry = this.#entryFor(action.tabID);
        entry.loading = true;
        entry.generation++;
        await this.#cdp.call("Page.reload", action.ignoreCache ? { ignoreCache: true } : {}, { targetId: entry.targetId });
        entry.loading = false;
        await this.publishState();
        return { value: await this.#tabWire(entry), files: [] };
      }
      case "stop": {
        const entry = this.#entryFor(action.tabID);
        await this.#cdp.call("Page.stopLoading", {}, { targetId: entry.targetId });
        entry.loading = false;
        return { value: await this.#tabWire(entry), files: [] };
      }
      case "back":
      case "forward":
        return { value: await this.#historyNav(action, type === "back" ? -1 : 1), files: [] };
      case "wait":
        return { value: await this.#wait(action), files: [] };
      default:
        // preview / navigate.path (workspace files on the phone — the PC Chrome
        // cannot see them) and every op this spike does not implement honestly.
        throw unsupported(
          type,
          action.path !== undefined
            ? "workspace-file actions need the phone's disk; the external-Chrome bridge cannot serve them"
            : "not implemented by the external-Chrome CDP bridge spike (see README.md)",
        );
    }
  }

  async #tabsOpen(action: Record<string, unknown>): Promise<BrowserTab> {
    if (action.path !== undefined) throw unsupported("tabs.open(path)", "workspace files are not reachable from the PC Chrome");
    const url = typeof action.url === "string" && action.url.trim() !== "" ? action.url : "about:blank";
    const targetId = await this.#cdp.openTarget(url);
    const entry: TabEntry = { tabID: mintTabID(), targetId, generation: 0, loading: url !== "about:blank" };
    this.#tabs.set(entry.tabID, entry);
    this.#byTarget.set(targetId, entry);
    if (action.focus !== false) {
      this.#focusedTabID = entry.tabID;
      await this.#cdp.activateTarget(targetId).catch(() => undefined);
    }
    entry.loading = false;
    await this.publishState();
    return this.#tabWire(entry);
  }

  async #navigate(action: Record<string, unknown>): Promise<BrowserTab> {
    if (action.path !== undefined) throw unsupported("navigate(path)", "workspace files are not reachable from the PC Chrome");
    const entry = this.#entryFor(action.tabID);
    const url = typeof action.url === "string" ? action.url : "";
    if (!url) throw new Error("navigate requires a url");
    entry.loading = true;
    entry.generation++;
    delete entry.loadError;
    try {
      const { errorText } = await this.#cdp.navigate(entry.targetId, url);
      if (errorText) entry.loadError = errorText;
    } finally {
      entry.loading = false;
    }
    await this.publishState();
    return this.#tabWire(entry);
  }

  async #evaluate(action: Record<string, unknown>): Promise<unknown> {
    const entry = this.#entryFor(action.tabID);
    if (action.ref !== undefined) {
      throw unsupported("evaluate(ref)", "element refs need the desktop accessibility tree; CDP bridge has none");
    }
    if (action.frameID !== undefined) {
      throw unsupported("evaluate(frameID)", "cross-frame evaluation is not implemented by the spike");
    }
    const script = action.script;
    if (typeof script !== "string") throw new Error("evaluate requires a script string");
    const value = await this.#cdp.evaluate(entry.targetId, script);
    // Browser.Result.value must be JSON (Browser.Outcome.result.value: Schema.Json).
    return { tab: await this.#tabWire(entry), value: jsonable(value) };
  }

  async #snapshot(action: Record<string, unknown>): Promise<unknown> {
    const entry = this.#entryFor(action.tabID);
    if (action.ref !== undefined || action.frameID !== undefined) {
      throw unsupported("snapshot(ref/frameID)", "scoped snapshots need desktop refs; only whole-page HTML is available");
    }
    const maxChars = clampInt(action.maxChars, 1000, MAX_TEXT, 20_000);
    const html = await this.#cdp.outerHtml(entry.targetId);
    const truncated = html.length > maxChars;
    return {
      tab: await this.#tabWire(entry),
      content: srvText(truncated ? html.slice(0, maxChars) + "\n…[truncated by browser-bridge spike: outerHTML snapshot, no element refs]" : html, MAX_TEXT),
      truncated,
    };
  }

  async #screenshot(action: Record<string, unknown>): Promise<{ value: unknown; files: unknown[] }> {
    if (action.ref !== undefined) throw unsupported("screenshot(ref)", "element screenshots need desktop refs");
    const entry = this.#entryFor(action.tabID);
    const data = await this.#cdp.screenshotPngBase64(entry.targetId);
    const bytes = Math.floor((data.length * 3) / 4);
    const fileID = mintFileID();
    const name = "screenshot.png";
    const file = { id: fileID, name, mime: "image/png", data };
    // TODO(verify): FileInfo.path semantics — rpc.ts `saved` requires a string
    // path (server-local, filled by the server after export in connection.ts).
    // The spike sends the bare name; Rodin rewrites exported files server-side.
    const info = { id: fileID, name, mime: "image/png", bytes, path: name };
    return { value: { tab: await this.#tabWire(entry), files: [info] }, files: [file] };
  }

  async #historyNav(action: Record<string, unknown>, delta: -1 | 1): Promise<BrowserTab> {
    const entry = this.#entryFor(action.tabID);
    const hist = await this.#cdp.navigationHistory(entry.targetId);
    const dest = hist.entries[hist.currentIndex + delta];
    if (!dest) return this.#tabWire(entry);
    entry.loading = true;
    entry.generation++;
    await this.#cdp
      .call("Page.navigateToHistoryEntry", { entryId: dest.id ?? 0 }, { targetId: entry.targetId })
      .catch(async () => {
        // Fallback: navigate directly (loses history position; spike-grade).
        await this.#cdp.navigate(entry.targetId, dest.url);
      });
    entry.loading = false;
    await this.publishState();
    return this.#tabWire(entry);
  }

  async #wait(action: Record<string, unknown>): Promise<unknown> {
    const entry = this.#entryFor(action.tabID);
    const timeoutMs = clampInt(action.timeoutMs, 1, 30_000, 10_000);
    const started = Date.now();
    const condition = typeof action.condition === "string" ? action.condition : action.text !== undefined ? "text" : action.url !== undefined ? "url" : "load";
    let met = false;
    let waited = condition;
    const deadline = started + timeoutMs;
    while (Date.now() <= deadline) {
      if (condition === "delay") {
        const delay = clampInt(action.delayMs ?? action.time ?? timeoutMs, 0, Number.MAX_SAFE_INTEGER, timeoutMs);
        await new Promise((r) => setTimeout(r, Math.min(delay, Math.max(0, deadline - Date.now()))));
        met = true;
        waited = "delay";
        break;
      }
      if (condition === "url" && typeof action.url === "string") {
        const tab = await this.#tabWire(entry);
        met = tab.url.includes(action.url);
      } else if (condition === "text" && typeof action.text === "string") {
        const body = await this.#cdp.evaluate(entry.targetId, "document.body ? document.body.innerText : ''", { timeoutMs: 2000 }).catch(() => "");
        met = typeof body === "string" && body.includes(action.text);
      } else {
        // load (and default): poll readyState.
        const rs = await this.#cdp.evaluate(entry.targetId, "document.readyState", { timeoutMs: 2000 }).catch(() => "");
        met = rs === "complete" || rs === "interactive";
        waited = "load";
      }
      if (met) break;
      await new Promise((r) => setTimeout(r, 200));
    }
    const tab = await this.#tabWire(entry);
    return { ...tab, met, waited, elapsedMs: Date.now() - started };
  }

  /**
   * The attach loop (pane.ts mirror):
   *  1. subscribe SSE /api/event FIRST (desktop derives `connected` from server.connected),
   *  2. start the long-lived `attach` call (answers "closed"|"replaced" at the end),
   *  3. on control `attached` -> publish state; on `command` -> rpc.command + execute + rpc.result;
   *     on `cancel` -> abort that request's controller and do NOT reply (server already settled it).
   */
  async run(onEvent: (line: string) => void = () => undefined): Promise<"closed" | "replaced"> {
    this.#abortAttach = new AbortController();
    const signal = this.#abortAttach.signal;

    const events = this.#subscribeEvents(signal, onEvent);
    const attachPromise = this.rpcCall(
      "attach",
      this.#attachment({ version: PROTOCOL_VERSION }),
      { signal },
    ).then(
      (output) => (output === "replaced" ? "replaced" : "closed") as "closed" | "replaced",
      (cause) => {
        if (signal.aborted) return "closed" as const;
        throw cause;
      },
    );

    try {
      const outcome = await Promise.race([attachPromise, events.then(() => attachPromise)]);
      onEvent(`attach ended: ${outcome}`);
      return outcome;
    } finally {
      this.#stopped = true;
      this.#abortAttach?.abort();
    }
  }

  stop(): void {
    this.#stopped = true;
    this.#abortAttach?.abort();
  }

  async #subscribeEvents(signal: AbortSignal, onEvent: (line: string) => void): Promise<void> {
    const url = `${this.#cfg.rodinUrl}/api/event?types=${encodeURIComponent(CONTROL_EVENT)}`;
    let res: Response;
    try {
      res = await fetch(url, { headers: this.#headers(), signal });
    } catch (cause) {
      if (signal.aborted) return;
      throw new RpcUnreachableError(
        `GET ${url} failed (${cause instanceof Error ? cause.message : String(cause)}). Is Rodin serving at ${this.#cfg.rodinUrl}?`,
      );
    }
    if (!res.ok || !res.body) {
      throw new RpcUnreachableError(`GET ${url} answered HTTP ${res.status} (expected the SSE event feed)`);
    }
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    for (;;) {
      const { done, value } = await reader.read().catch(() => ({ done: true, value: undefined }));
      if (done || this.#stopped) break;
      buffer += decoder.decode(value, { stream: true });
      let idx: number;
      while ((idx = buffer.indexOf("\n\n")) >= 0) {
        const frame = buffer.slice(0, idx);
        buffer = buffer.slice(idx + 2);
        const line = frame.split("\n").find((l) => l.startsWith("data:"));
        if (!line) continue;
        let ev: { type?: string; data?: Record<string, unknown> };
        try {
          ev = JSON.parse(line.slice(5).trim()) as typeof ev;
        } catch {
          continue;
        }
        if (ev.type !== CONTROL_EVENT) continue; // includes server.connected
        const data = ev.data ?? {};
        if (data.connectionID !== this.#connectionID) continue; // foreign attachment
        void this.#onControl(data, onEvent);
      }
    }
  }

  async #onControl(data: Record<string, unknown>, onEvent: (line: string) => void): Promise<void> {
    const kind = data.type;
    if (kind === "attached") {
      onEvent(
        `attached version=${String(data.version)} capabilities=${JSON.stringify(data.capabilities ?? [])}`,
      );
      await this.publishState().catch(() => undefined);
      return;
    }
    if (kind === "cancel" && typeof data.requestID === "string") {
      this.#aborts.get(data.requestID)?.abort();
      this.#aborts.delete(data.requestID);
      onEvent(`cancel requestID=${data.requestID}`);
      return;
    }
    if (kind !== "command" || typeof data.requestID !== "string") return;
    const requestID = data.requestID;
    const abort = new AbortController();
    this.#aborts.set(requestID, abort);
    try {
      const command = (await this.rpcCall("command", this.#attachment({ requestID }))) as
        | { action: Record<string, unknown> }
        | undefined;
      if (!command?.action || abort.signal.aborted) return;
      onEvent(`command ${requestID} ${String(command.action.type)}`);
      let outcome: Record<string, unknown>;
      try {
        const { value, files } = await this.execute(command.action);
        if (abort.signal.aborted) return;
        outcome = { type: "success", result: { value, files } };
      } catch (cause) {
        if (abort.signal.aborted) return;
        outcome = failureOutcome(cause);
      }
      await this.rpcCall("result", this.#attachment({ requestID, outcome })).catch((e) => {
        onEvent(`result ${requestID} failed: ${e instanceof Error ? e.message : String(e)}`);
      });
    } catch (cause) {
      // command fetch failed (e.g. request already gone): nothing to reply to.
      onEvent(`command ${requestID} fetch failed: ${cause instanceof Error ? cause.message : String(cause)}`);
    } finally {
      this.#aborts.delete(requestID);
    }
  }
}

export function unsupported(op: string, why: string): Error & { browserCode: string } {
  const e = new Error(`browser.${op} is not supported by the external-Chrome CDP bridge spike: ${why}`) as Error & {
    browserCode: string;
  };
  e.name = "BrowserUnsupportedError";
  e.browserCode = "unsupported";
  return e;
}

/** Map a thrown error to a Browser.Outcome failure (rpc.ts FailureCode values only). */
export function failureOutcome(cause: unknown): Record<string, unknown> {
  const code =
    cause instanceof Error && "browserCode" in cause && typeof (cause as { browserCode: unknown }).browserCode === "string"
      ? (cause as { browserCode: string }).browserCode
      : cause instanceof CdpProtocolError
        ? "operation_failed"
        : "operation_failed";
  const message = cause instanceof Error ? cause.message : String(cause);
  return { type: "failure", code, message: srvText(message, MAX_TITLE) };
}

function jsonable(value: unknown): unknown {
  if (value === undefined) return null;
  try {
    JSON.stringify(value);
    return value;
  } catch {
    return String(value);
  }
}

function clampInt(v: unknown, min: number, max: number, fallback: number): number {
  const n = typeof v === "number" && Number.isFinite(v) ? Math.floor(v) : fallback;
  return Math.min(max, Math.max(min, n));
}
