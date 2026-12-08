// CDP client for an external Chrome/Chromium on a PC (issue #21 spike).
//
// Bun builtins only (fetch + WebSocket). No npm dependencies.
//
// Chrome must be launched with --remote-debugging-port (see README.md).
// CDP has NO authentication: keep it on loopback or a trusted LAN only.

export const DEFAULT_CDP_URL = "http://127.0.0.1:9222";

/** Named error: Chrome's HTTP endpoint could not be reached at all. */
export class CdpUnreachableError extends Error {
  readonly code = "CDP_UNREACHABLE" as const;
  constructor(
    readonly url: string,
    message: string,
  ) {
    super(message);
    this.name = "CdpUnreachableError";
  }
}

/** Named error: a CDP call did not answer in time. */
export class CdpTimeoutError extends Error {
  readonly code = "CDP_TIMEOUT" as const;
  constructor(message: string) {
    super(message);
    this.name = "CdpTimeoutError";
  }
}

/** Named error: Chrome answered, but the CDP reply was an error / malformed. */
export class CdpProtocolError extends Error {
  readonly code = "CDP_PROTOCOL" as const;
  constructor(message: string) {
    super(message);
    this.name = "CdpProtocolError";
  }
}

export type CdpTargetInfo = {
  targetId: string;
  type: string;
  title: string;
  url: string;
  attached?: boolean;
};

type JsonRpcResponse = {
  id?: number;
  sessionId?: string;
  method?: string;
  params?: Record<string, unknown>;
  result?: Record<string, unknown>;
  error?: { code?: number; message?: string };
};

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

export class CdpClient {
  readonly #base: string;
  #ws: WebSocket | undefined;
  #nextId = 1;
  readonly #pending = new Map<
    number,
    { resolve: (v: Record<string, unknown>) => void; reject: (e: Error) => void; timer: ReturnType<typeof setTimeout> }
  >();
  // Flattened-mode sessions: CDP targetId -> sessionId.
  readonly #sessions = new Map<string, string>();
  #browserWsUrl = "";
  browserVersion = "";

  constructor(baseUrl: string = process.env.OPENBOT_CDP_URL ?? DEFAULT_CDP_URL) {
    this.#base = baseUrl.replace(/\/+$/, "");
  }

  get baseUrl(): string {
    return this.#base;
  }

  /** GET /json/version -> { webSocketDebuggerUrl }. Named error if unreachable. */
  async fetchVersion(timeoutMs = 3000): Promise<{ browser: string; webSocketDebuggerUrl: string }> {
    let res: Response;
    try {
      res = await fetch(`${this.#base}/json/version`, { signal: AbortSignal.timeout(timeoutMs) });
    } catch (cause) {
      throw new CdpUnreachableError(
        this.#base,
        `cannot reach Chrome at ${this.#base}/json/version (${describeCause(cause)}). ` +
          `Is Chrome running with --remote-debugging-port? See tools/browser-bridge/README.md.`,
      );
    }
    if (!res.ok) {
      throw new CdpProtocolError(`GET /json/version at ${this.#base} answered HTTP ${res.status}`);
    }
    const body = (await res.json().catch(() => null)) as { Browser?: string; webSocketDebuggerUrl?: string } | null;
    if (!body?.webSocketDebuggerUrl) {
      throw new CdpProtocolError(`GET /json/version at ${this.#base} returned no webSocketDebuggerUrl`);
    }
    this.browserVersion = body.Browser ?? "";
    this.#browserWsUrl = body.webSocketDebuggerUrl;
    return { browser: this.browserVersion, webSocketDebuggerUrl: body.webSocketDebuggerUrl };
  }

  /** Connect the browser-level WebSocket (Target.* lives here). */
  async connect(timeoutMs = 5000): Promise<void> {
    if (!this.#browserWsUrl) await this.fetchVersion(timeoutMs);
    const ws = new WebSocket(this.#browserWsUrl);
    this.#ws = ws;
    await new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => reject(new CdpTimeoutError(`WebSocket connect to Chrome timed out after ${timeoutMs} ms`)), timeoutMs);
      ws.addEventListener("open", () => {
        clearTimeout(timer);
        resolve();
      });
      ws.addEventListener("error", () => {
        clearTimeout(timer);
        reject(new CdpUnreachableError(this.#base, `WebSocket to Chrome at ${this.#base} failed (browser endpoint unreachable)`));
      });
      ws.addEventListener("message", (ev) => this.#onMessage(String(ev.data)));
    });
  }

  close(): void {
    try {
      this.#ws?.close();
    } catch {
      // already closed
    }
    this.#ws = undefined;
    for (const p of this.#pending.values()) {
      clearTimeout(p.timer);
      p.reject(new CdpProtocolError("CDP connection closed"));
    }
    this.#pending.clear();
    this.#sessions.clear();
  }

  #onMessage(data: string): void {
    let msg: JsonRpcResponse;
    try {
      msg = JSON.parse(data) as JsonRpcResponse;
    } catch {
      return;
    }
    if (typeof msg.id === "number") {
      const p = this.#pending.get(msg.id);
      if (!p) return;
      this.#pending.delete(msg.id);
      clearTimeout(p.timer);
      if (msg.error) p.reject(new CdpProtocolError(`CDP error ${msg.error.code ?? "?"}: ${msg.error.message ?? "unknown"}`));
      else p.resolve(msg.result ?? {});
      return;
    }
    // Events (loadEventFired etc.) are handled per-call by polling/session state in rpc.ts;
    // the client only tracks target destruction so stale sessions are dropped.
    if (msg.method === "Target.targetDestroyed" && typeof msg.params?.targetId === "string") {
      this.#sessions.delete(msg.params.targetId);
    }
  }

  /** One CDP call. `targetId` selects a flattened session (attach first). */
  async call(
    method: string,
    params: Record<string, unknown> = {},
    opts: { targetId?: string; timeoutMs?: number } = {},
  ): Promise<Record<string, unknown>> {
    if (!this.#ws || this.#ws.readyState !== WebSocket.OPEN) {
      throw new CdpUnreachableError(this.#base, `CDP WebSocket is not connected (Chrome at ${this.#base})`);
    }
    const timeoutMs = opts.timeoutMs ?? 15_000;
    let sessionId: string | undefined;
    if (opts.targetId) sessionId = await this.attach(opts.targetId);
    const id = this.#nextId++;
    const payload: Record<string, unknown> = { id, method, params };
    if (sessionId) payload.sessionId = sessionId;
    const result = new Promise<Record<string, unknown>>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.#pending.delete(id);
        reject(new CdpTimeoutError(`CDP ${method} timed out after ${timeoutMs} ms`));
      }, timeoutMs);
      this.#pending.set(id, { resolve, reject, timer });
    });
    this.#ws.send(JSON.stringify(payload));
    return result;
  }

  /** Target.attachToTarget (flatten) — idempotent per target. */
  async attach(targetId: string): Promise<string> {
    const existing = this.#sessions.get(targetId);
    if (existing) return existing;
    const res = await this.call("Target.attachToTarget", { targetId, flatten: true });
    const sessionId = res.sessionId;
    if (typeof sessionId !== "string") throw new CdpProtocolError(`Target.attachToTarget for ${targetId} returned no sessionId`);
    this.#sessions.set(targetId, sessionId);
    return sessionId;
  }

  async targets(): Promise<CdpTargetInfo[]> {
    const res = await this.call("Target.getTargets");
    const list = Array.isArray(res.targetInfos) ? (res.targetInfos as CdpTargetInfo[]) : [];
    return list;
  }

  /**
   * Open a tab. Primary: Target.createTarget {url}.
   * Fallback (documented): PUT /json/new?url=… (Chrome < 111 also answered GET);
   * newer Chrome requires PUT and may refuse without a browser-level session.
   */
  async openTarget(url: string): Promise<string> {
    try {
      const res = await this.call("Target.createTarget", { url });
      if (typeof res.targetId === "string") return res.targetId;
      throw new CdpProtocolError("Target.createTarget returned no targetId");
    } catch {
      // Fall through to the HTTP fallback below.
    }
    for (const method of ["PUT", "GET"] as const) {
      try {
        const res = await fetch(`${this.#base}/json/new?${encodeURIComponent(url)}`, {
          method,
          signal: AbortSignal.timeout(5000),
        });
        if (!res.ok) continue;
        const body = (await res.json().catch(() => null)) as { id?: string } | null;
        if (body?.id) return body.id;
      } catch {
        // try next form
      }
    }
    throw new CdpProtocolError(`could not open a tab at ${url} via Target.createTarget or /json/new`);
  }

  async closeTarget(targetId: string): Promise<void> {
    await this.call("Target.closeTarget", { targetId }).catch(() => undefined);
    this.#sessions.delete(targetId);
  }

  async activateTarget(targetId: string): Promise<void> {
    await this.call("Target.activateTarget", { targetId });
  }

  /** Page.enable + Page.navigate; waits (best-effort, bounded) for the load event. */
  async navigate(targetId: string, url: string, timeoutMs = 15_000): Promise<{ errorText?: string }> {
    await this.call("Page.enable", {}, { targetId });
    const res = await this.call("Page.navigate", { url }, { targetId, timeoutMs });
    const errorText = typeof res.errorText === "string" ? res.errorText : undefined;
    if (!errorText) await this.#waitForLoad(targetId, timeoutMs).catch(() => undefined);
    return { errorText };
  }

  async #waitForLoad(targetId: string, timeoutMs: number): Promise<void> {
    // Poll readyState instead of subscribing to Page.loadEventFired: the spike
    // client dispatches events only for RPC bookkeeping (see #onMessage).
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
      try {
        const state = await this.evaluate(targetId, "document.readyState", { timeoutMs: 2000 });
        if (state === "complete" || state === "interactive") return;
      } catch {
        // page may be navigating; keep polling until deadline
      }
      await sleep(150);
    }
  }

  /**
   * Runtime.evaluate with returnByValue + awaitPromise.
   * Upstream `browser.evaluate` scripts are "an expression or statements with
   * return and await" (rpc.ts `evaluate` description). A bare expression such
   * as `document.title` does not parse inside an async-function body without
   * `return`, so: wrap in an async IIFE only when the script uses top-level
   * `await`/`return`; otherwise evaluate it as an expression.
   * TODO(verify): confirm against packages/gui-plugins/src/browser (chromium executeJS).
   */
  async evaluate(
    targetId: string,
    script: string,
    opts: { timeoutMs?: number } = {},
  ): Promise<unknown> {
    await this.call("Runtime.enable", {}, { targetId }).catch(() => undefined);
    const wrapped = /^\s*return\b|\bawait\b/.test(script) ? `(async () => { ${script} })()` : script;
    const res = await this.call(
      "Runtime.evaluate",
      { expression: wrapped, returnByValue: true, awaitPromise: true },
      { targetId, timeoutMs: opts.timeoutMs ?? 15_000 },
    );
    const exception = res.exceptionDetails as { text?: string; exception?: { description?: string } } | undefined;
    if (exception) {
      throw new CdpProtocolError(
        `page script failed: ${exception.exception?.description ?? exception.text ?? "unknown exception"}`,
      );
    }
    const remote = res.result as { value?: unknown; type?: string; description?: string } | undefined;
    if (!remote) throw new CdpProtocolError("Runtime.evaluate returned no result");
    if (remote.type === "undefined") return undefined;
    return remote.value ?? null;
  }

  /** Outer HTML of the document element (degraded snapshot; see rpc.ts). */
  async outerHtml(targetId: string): Promise<string> {
    const html = await this.evaluate(targetId, "document.documentElement.outerHTML");
    if (typeof html !== "string") throw new CdpProtocolError("document.documentElement.outerHTML did not return a string");
    return html;
  }

  /** Page.captureScreenshot -> base64 PNG (no data: prefix). */
  async screenshotPngBase64(targetId: string): Promise<string> {
    const res = await this.call("Page.captureScreenshot", { format: "png" }, { targetId });
    if (typeof res.data !== "string" || res.data.length === 0) {
      throw new CdpProtocolError("Page.captureScreenshot returned no data");
    }
    return res.data;
  }

  /** {currentIndex, entries:[{id,url}]} for canGoBack/canGoForward + history nav. */
  async navigationHistory(targetId: string): Promise<{ currentIndex: number; entries: { id?: number; url: string }[] }> {
    const res = await this.call("Page.getNavigationHistory", {}, { targetId }).catch(() => null);
    if (!res) return { currentIndex: 0, entries: [] };
    const entries = Array.isArray(res.entries) ? (res.entries as { id?: number; url: string }[]) : [];
    return { currentIndex: typeof res.currentIndex === "number" ? res.currentIndex : 0, entries };
  }
}

export function describeCause(cause: unknown): string {
  if (cause instanceof Error) return cause.name === "TimeoutError" ? "request timed out" : cause.message;
  return String(cause);
}
