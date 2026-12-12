# Go host parity inventory — codec by codec

Date: 2026-12-09 (original read-only audit; per-row statuses and counts re-audited 2026-12-09 from commit `d79126b`, then re-measured over the wave-4 working tree on top of `221cf93` (193-capability dump), re-measured 2026-12-09 15:56 -03:00 over the waves 6/7 working tree (249-capability dump; waves committed as `57e9dcc` during that pass), re-measured 2026-12-09 15:58 -03:00 over the post-`57e9dcc` tree — gate `--full` green (`/tmp/opencode/gate-wave7c.log`), 250-capability dump (`/tmp/opencode/caps.txt`; diff vs the 249 dump = +`queue-hold-v1` only), and finally re-measured 2026-12-09 16:00 -03:00 over the wave-8 working tree — gate `--full` green (`docs/lanes/gate_verify.md`), 253-capability dump (+`agent-runtime-snapshots`, +`agent-background-work-v1`, +`agent-plan-steps-v1` vs the 250 dump), see §4 and the §6 re-audit notes). Contract pin: fork `Deivisan/openbot` clone `~/Projetos/openbot-0850` @ `5bf596b5ad` (v0.88.0, **promoted 2026-12-12**; the previous pin was `5221b9a222`/v0.87.0). The v0.88 contracts add **7 codecs** to the universe (294 → 301): `agent-thread-unread-v1` and `credits-hold-own-v1` are ported and announced; `google-apps-usage-v1` is ported and announced here (an extra beyond the Bun headless proposed set); `usage-limit-event-v1` stays blocked (the Bun host gets it from the `src/backend/agent/usage-limit-gate.ts` subsystem); `gemini-live-voice-v1`, `host-shared-instructions-v1` and `workflow-builder-v1` live in the Bun/Electron host (`src/main/…`) and are not proposed by the headless set. Go worktree: `~/Projetos/OpenBot-Server-worktrees/go` (`go/` tree, branch `go`). Measurement: capability dump + `scripts/go-capability-coverage.py` ruler; full-gate status recorded in §4.

Scope decisions applied (both recorded at the tail of `docs/go-migration-prompt.md`, server-go worktree):

- 2026-12-09 owner decision: the Go finish line is **full parity with the 294 v1 codecs** of the pin (301 at v0.88), not the brief's P0–P4 (~96%). The Rust-era cut of admin/host + providers/MCP/skills admin is revoked for Go.

- 2026-12-09 owner correction: parity is **server-mode parity**. Codecs whose only possible producer is the desktop Electron app / desktop OS facilities are `ELECTRON-ONLY`, excluded from the denominator and never counted as missing. The test is what the **Bun headless host** (`packages/server-headless`) does today: if it registers an honest handler (even empty/refusing), the codec is server-mode scope; if no headless producer is possible, it is Electron-only.

## 0. Current measurement (2026-12-12, HEAD `ee2d611`)

Re-measured with the gate ruler at this HEAD (dump built from the tree, temp userData, no account) and the signed-in daemon proof:

| Ruler | Value |
|---|---|
| Announced offline (dump) | **256** (+1 bridge-only `sync-v1`, +2 absent markers; +`storage-v1` on 2026-12-12) |
| Announced signed-in (live shape) | **264** (`TestAccountCapsProofSignedInDaemonAnnouncesFive`, run at this HEAD) |
| p9 coverage (Bun-proposed 135) | **124/135 = 91.9%**, missing 11 |
| p10 coverage offline (196) | **179/196 = 91.3%**, missing **17** |
| p10 coverage signed-in | **182/196 = 92.9%**, missing **14** (`agent-publish-v1`, `context-usage-v1`, `conversation-delta-item-type-v1` announce signed-in) |

**2026-12-12 — storage-v1 implemented (the last interesting server-mode gap).** A device screen audit found the main screens healthy (Home, Agenda, Workflows, Store, Usage, Members: all loaded with real data, zero failed requests), while the Storage settings screen and the Library drawer entry were absent because the app gates both on `storage-v1` and the Go host served only the storage extras (`storage-disk-v1`, `storage-user-files-v1`, `storage-channel-v1`). The baseline is now implemented (`go/internal/teamapi/storage_baseline.go`): `POST /v1/storage/usage` scans agent workspaces, projection attachments/generated files, the database (chats), downloads, caches and logs, with real per-agent/per-conversation rows and a file list; `delete-file` and `clear` are admin-only and restricted to the contract's clearable categories (logs/caches; the active host log is truncated, rotated files removed). The response was validated against the fork's `decodeStorageUsage` before shipping. On the virtual display the Storage screen loads (1.0 GB used across 8 agents, 332.9 GB free) and the Library entry reappears. The p10 missing list is unchanged (storage-v1 is baseline, not one of the Bun-proposed 196); extras grew to 80. Remaining gaps are the same 14: 3 blocked without a producer, 5 owner-declined, 1 ELECTRON-ONLY, 5 media gated by vendor/env; `agent-publish-v1` stays PARTIAL (publish/unpublish need a remote Publisher).

The 14 remaining strings, grouped by cause (none announced without a source):

- **Blocked, producer absent in this host (3):** `agent-error-link-v1` (Codex/Antigravity-only error link), `openbot-credits-events-v1` (no wallet/credits accounting), `usage-limit-event-v1` (requires the usage-limit-gate subsystem; the ACP exposes no gate).
- **Owner-declined / out of scope (5):** `browser-secret-vault-v1`, `browser-vault-skip-v1` (browser surfaces), `hosted-site-event-markers` (sites), `near-payment-v1` (wallet), `phone-feedback-v1` (phone feedback).
- **ELECTRON-ONLY (1):** `remote-desktop` (desktop capture; outside the server-mode denominator).
- **Implemented seams, gated by vendor/env (5):** `video-generation-v1` and `workflows-media-{account,clips,size,transparent}-v1` — the media-gateway adapter exists; announcement needs `OPENBOT_MEDIA_GATEWAY_*` plus a healthy vendor (owner: no generator now).

Announced-signed-in but still PARTIAL (served route, producer behind part of the surface absent): `agent-publish-v1` (preview works; publish/unpublish answer honest 400 because no remote Publisher is wired), and the policy-withheld CRM/email core strings (`crm-v1`, `email-v1`, `email-drafts-v1` — outside the p10 proposed set).

## 1. The two totals

| Total | Count | Meaning |
|---|---|---|
| **(a) Contract universe** | **301 codecs** (294 at the 5221b9a222 pin; +7 at v0.88) | `*-v1.ts` modules in `packages/contracts/src/team-protocol/` exporting a `*_CAPABILITY` constant at the pin (counting method in §2). |
| **(b) Server-mode parity denominator** | **294 codecs** (287 at the old pin) | (a) minus the 7 `ELECTRON-ONLY` modules itemized in §7 (still 7 at v0.88 — no new electron-only modules). Go status below is measured **only** against (b). |

**Go status against the denominator (294): DONE 196 · PARTIAL 51 · MISSING 47** (re-measured 2026-12-12 over the v0.88 contracts: DONE +`agent-thread-unread-v1` +`credits-hold-own-v1` +`queue-hold-sign-in-v1` +`google-apps-usage-v1`; MISSING includes the 4 gated-off/blocked new modules (`gemini-live-voice-v1`, `host-shared-instructions-v1`, `usage-limit-event-v1`, `workflow-builder-v1`) −1 sign-in flip) (=294; final re-measure 2026-12-09 16:00 -03:00 over the wave-8 working tree on top of pushed HEAD `a794947`, `./scripts/go-gate.sh --full` EXIT 0 (`docs/lanes/gate_verify.md`), 253-capability gate dump — superseding the 15:58 post-close snapshot at 250 (190/51/46), the 15:56 waves-6/7 snapshot at 249 (189/51/47), the wave-4 audit at 155/58/74 over the 193 dump and the intermediate mechanical snapshots at 228 (175/50/62) and 243 (184/47/56); the wave-8 delta vs 250 is two §6 modules flipping MISSING→DONE (`agent-background-work-v1`, `agent-plan-steps-v1` — agent-events apply wiring, §6 note) plus the baseline literal `agent-runtime-snapshots` announcing (outside the 294, §2 — dump +3 strings, denominator DONE +2); `queue-hold-v1` remains DONE from the 250 post-close (sibling `queue-hold-sign-in-v1` still unannounced); the mechanical snapshots did not apply the §3 served-but-unannounced definition to the six modules whose attaches landed in waves 6/7 (routines ×3, push ×3), which this pass classifies PARTIAL with file:line evidence — DONE is identical under both rulers). DONE = handler served **and** capability announced in the measured dump (or announced absent-marker / event producer). PARTIAL = handler served but capability not announced, or announced with a missing producer behind part of the surface, or declared honest-400 at parity with the Bun headless default. MISSING = no reachable route in the daemon as wired (404, declared nil-handler honest 400, or producer-ready code whose attach the daemon does not call yet), capability not announced. `attachment-preview-v1` counts DONE because its handler rides the remote REF dispatch (`remote/bridge_binary.go:172`), outside the Router table.

Outside the 294 (addenda, §8–§9, not in either total): 14 versioned (`-v2`…`-v8`) codec modules — of which the Go host already serves `vault-v2/v3/v4` (DONE) — plus the baseline (uncapabilitied) route surface of `v1.ts` / `channels-v1.ts` / `mcp-v1.ts` / `storage-v1.ts` and `TEAM_API_ROUTES`.

## 1.1 Owner scope decision (2026-12-09): Bun-proposed capabilities

Parity scope = the capabilities the Bun host **proposes** in its compatibility answer (`#servedCapabilities` + the headless options in `packages/server-headless/src/main.ts:1088`), not the 294/287 contract universe. **100% = every capability Bun proposes is served/announced by Go with a real producer and a hermetic test.** Capabilities Bun gates off do not count against the denominator (Go may still serve them, recorded as ahead).

Snapshot measured at the old pin (`5221b9a222`); the current ruler (257 announced, p9 124/135, p10 179/196, extras 81) is in `docs/bun-proposed-capabilities.md` and in the gate output:

| Metric | Protocol 9 | Protocol 10 |
|---|---|---|
| Bun headless proposes | **135** | **196** (v0.88: +`credits-hold-own-v1`, +`usage-limit-event-v1`) |
| Go announces (dump, no account) | **255** | **255** |
| Covered by Go (announced + bridge `sync-v1` + absent markers) | **121 (89.6%)** | **176 (89.8%)** |
| Covered if served-but-unannounced (PARTIAL rows) also counts | 123 (91.1%) | 178 (90.9%) |
| Missing (Bun proposes, Go neither announces nor marks absent) | **14** | **20** |
| Go extras (Bun gates off) | 132 | 83 (incl. `agent-thread-unread-v1`, gated off in Bun headless) |

**Current (2026-12-12 gate):** 257 announced; p9 **124/135 (91.9%)** missing 11;
p10 **179/196 (91.3%)** missing 17; extras **81**. The table above is the
2026-12-11 snapshot at the old pin; the current ruler lives in the gate output
and in `docs/bun-proposed-capabilities.md`.

Script ruler (announced ∩ proposed, `go-capability-coverage.py` over the
2026-12-12 dump): p9 **124/135 (91.9%)** missing 11; p10 **179/196 (91.3%)**
missing 17, extras 81. The script counts announced PARTIAL rows as covered;
the table above counts only producer-verified DONE rows.

The 98–99% figure used before this decision was route/surface coverage under a different ruler; it is **not** capability coverage of the Bun-proposed set. Covered-if-PARTIAL and p9 extras are arithmetic derivations from the published covered counts (same method as the 250 pass), not ruler output. The phone WebRTC client ceiling is protocol 9; protocol 10 is kept because the code path is explicit and several wave2 capabilities are V10.

## 2. Counting method — how 294 reconciles

The 294 is a count of **codec modules (files)**, enumerated as follows at pin `5221b9a222` in `packages/contracts/src/team-protocol/`:

- 304 files match `*-v1.ts`.

- 10 of them export no `*_CAPABILITY` constant and are infrastructure/base modules, not capability codecs: `analytics-v1.ts`, `browser-secret-v1.ts`, `channels-v1.ts`, `client-kind-v1.ts`, `host-analytics-v1.ts`, `mcp-v1.ts`, `remote-desktop-setup-v1.ts`, `remote-stream-v1.ts`, `storage-v1.ts`, `profile-v1.ts`.

- **304 − 10 = 294 capability-codec modules.** This is the orchestrator's ruler and the denominator's starting point.

Related counts (different units — the source of most confusion):

| Count | Value | Unit |
|---|---|---|
| Capability strings inside the 294 modules | 316 | 8 modules export more than one capability: `browser-view-v1` (9), `email-v1` (9), `agent-backup-models-v1` (2), `prompt-cache-ttl-v1` (2), `provider-account-keys-v1` (2), `queue-hold-v1` (2), `side-question-v1` (2), `sidebar-pins-v1` (2). |
| HTTP route paths in the modules' `*_CODECS` maps (`optional-routes.ts` registry) | 551 distinct paths across 205 modules | The `CODECS` map in `optional-routes.ts` (217 spreads incl. non-v1 modules) is keyed by **path only**; methods come from the host registrations. |
| Modules with no `*_CODECS` map | 89 | Side-projection (`withX` transformers on other routes), event-only, or capability-marker codecs. Routes column shows `—` or associated paths where the module declares them. |
| All capability-exporting modules (any suffix) | 316 files | 294 (`*-v1`) + 14 versioned (`vault-v2/v3/v4`, `providers-v2/v3/v4/v5/v8`, `agent-import-v2`, `channel-task-waits-v2`, `provider-account-relay-v2`, `provider-many-accounts-v2`, `provider-sign-in-relay-v2`, `workflows-media-catalog-v2`) + 8 baseline-marker files (`current.ts`, `v5.ts`–`v10.ts`, `webrtc-framing.ts`). The 14 versioned modules are inventoried in §8. |
| `TEAM_CAPABILITY_REGISTRY` entries (`current.ts`) | 374 | Registry of capability **strings** (355 consts + 19 literals), incl. capabilities defined outside `team-protocol/` (e.g. `ipc-browser-secret`, `ipc-chat-channels`, `ipc-mcp-servers`, `ipc-storage`) and baseline literals (`opencode`, `local-providers`, `agent-runtime-snapshots`, …). Not the 294 ruler; delta explained, not an error. |

## 3. Method and status definitions

Sources joined per module: contract file(s) in the fork clone (capability strings, `*_ROUTES`, `*_CODECS` paths) × Go registration sites (`go/internal/teamapi/` route table + `With*` attaches, `connectors.Routes()`, `extras.Service.Routes()`, skills/vault admin routes, `remote` REFs) × Go capability manifest (`capabilityDefs()` in `teamapi/teamapi.go`, `extras.Capabilities()`) × Bun headless wiring (`packages/server-headless/src/main.ts` `TeamApiServer` options at `main.ts:1088`; announcement switch `#servedCapabilities`, `src/main/team-api-server.ts:3595-3894`).

- **DONE** — every contract path of the module is served by a Go handler reachable in the daemon as wired today, and every capability string is announced in `/v1/compatibility` (or is an `absent` marker, or an event-only capability with a live producer).

- **PARTIAL** — some paths served but capability not announced (or a sibling capability string of a multi-capability module not announced); or announced while a producer behind part of the surface is absent (honest-empty/400 inside a served route); or declared honest-400 in exact parity with the Bun headless default (live voice).

- **MISSING** — no served route for the module's paths in the Go host today (404, or declared nil-handler honest 400). Counted in the denominator.

- **ELECTRON-ONLY** — no headless producer is possible: the only producer is an Electron/Chromium facility, vendored desktop capture/remote-screen software, native window/display/tray management, or a renderer-IPC-bound surface, **and** the Bun headless host registers no honest handler for it. Excluded from the denominator (§7). Judge case applied throughout: the Bun headless `HeadlessBrowserHost` (`packages/server-headless/src/headless-browser-host.ts:1-11,46-74`) answers browser queries honestly-empty (`listTabs() []`, control/display empty states) and refuses actions — so browser *query* codecs are server-mode scope (Go MISSING today), not Electron-only.

- **Bun headless** column: `announced` = the `#servedCapabilities` switch (default-true for unlisted capabilities) admits the capability with the options the headless `main.ts` actually passes; `gated-off` = the switch requires an option the headless host does not pass (route module exists in the shared server, desktop serves it, headless answers gated/honest shapes). It is a wiring fact, not a quality judgment — §12 notes the clusters where Go is already ahead of Bun headless.

- **Lane** column: suggested delivery order (§11). `L2 (finish)` = PARTIAL, complete the producer/announcement.

## 4. Announced-capability counts from code

**Go measured: 253 announced without an account, 254 with the remote bridge** — gate-generated dump taken 2026-12-09 16:00 -03:00 over the wave-8 working tree on top of pushed HEAD `a794947` (`./scripts/go-gate.sh --full` EXIT 0 at measurement time: gofmt clean, `go mod verify` ok, vet clean, 30 test packages `ok` / 0 `FAIL` under `go test ./... -count=1`, hostd build ok, dump 253 lines, ruler `scripts/go-capability-coverage.py` — `docs/lanes/gate_verify.md`; superseding the 15:58 gate-wave7c 250 dump and the 15:56 waves-6/7 dump committed as `57e9dcc`). The bridge flips `sync-v1`, so a signed-in host announces 254. Progression: 127 at `d79126b` → 151 after wave b → 166 after wave c → 170 at HEAD `221cf93` → 193 wave-4 working tree → 211 at committed wave-5 HEAD `943ae44` → 228/243 intermediate manual snapshots (waves 6/7 in flight, gate red on sister-lane WIP at the time) → 249 at the waves 6/7 close (15:56 dump, gate green end-to-end) → 250 post-close (15:58 gate-wave7c dump, `queue-hold-v1` attach) → **253 wave-8 (16:00 `gate_verify` dump, agent-events apply wiring: +`agent-runtime-snapshots`, +`agent-background-work-v1`, +`agent-plan-steps-v1` vs the 250 dump), gate green end-to-end**. Against the Bun-proposed ruler: **p9 121/135 = 89.6% (missing 14), p10 174/194 = 89.7% (missing 20), extras 82**. The exact 20 p10-missing strings (gate ruler output): `agent-analytics`, `agent-error-link-v1`, `agent-publish-v1`, `browser-secret-vault-v1`, `browser-vault-skip-v1`, `context-usage-v1`, `conversation-delta-item-type-v1`, `host-analytics`, `hosted-site-event-markers`, `near-payment-v1`, `openbot-credits-events-v1`, `phone-feedback-v1`, `queue-hold-sign-in-v1`, `remote-desktop`, `setting-link-markers-v1`, `video-generation-v1`, `workflows-media-account-v1`, `workflows-media-clips-v1`, `workflows-media-size-v1`, `workflows-media-transparent-v1`. `remote-desktop` is ELECTRON-ONLY per §7, so the server-mode missing count against the p10 proposed set is 19 strings. Caveat, stated once (from `gate_verify`): the 253 dump was measured over the wave-8 WIP tree with sister lanes writing in parallel (committed HEAD `a794947` is the 249-green commit) — the orchestrator re-runs the `--full` gate over the final tree before committing; the numbers above are the `gate_verify` snapshot as measured.

**The 20 p10-missing strings are honest gaps — grouped by cause (none announced without a producer):**

- **Producer/source absent (14):** `agent-analytics`, `host-analytics` (v15 schema not met under dump conditions); `agent-error-link-v1` (`ErrorLinkSource` absent, Codex-only); `context-usage-v1` (ACP reports no token usage); `openbot-credits-events-v1` (no ACP accounting); `queue-hold-sign-in-v1` (ACP exposes no auth signal — sibling `queue-hold-v1` is DONE, §6 tasks & queue); `agent-publish-v1` (Publisher seam absent — §6 PARTIAL: route served, string unannounced); `browser-secret-vault-v1` (no pending-secret registry — §6 PARTIAL likewise); `browser-vault-skip-v1` (no takeover producer); `conversation-delta-item-type-v1` (turns streaming source / Lote C absent — emitter ready, announcing now would invent message identity, §6); `setting-link-markers-v1`, `hosted-site-event-markers` (no desktop marker producer / CentralAuth sites method); `phone-feedback-v1` (no feedback sender); `near-payment-v1` (no NEAR wallet/payment producer).
- **Media generator absent (5):** `video-generation-v1`, `workflows-media-account-v1`, `workflows-media-clips-v1`, `workflows-media-size-v1`, `workflows-media-transparent-v1` (`wf_media` seams nil, no generator wired, §6 workflows).
- **ELECTRON-ONLY (1):** `remote-desktop` (Sunshine desktop capture; Bun headless never passes `remoteScreen`, §7) — excluded from the server-mode count above, not a Go gap.
- **Owner decision: none of the 20.** The recorded owner decisions (host destructive/lifecycle, §10 item 2; live-voice PARTIAL, §12) are not in the p10 missing list.

Wave 6/7 + post-close + wave-8 announcement delta vs the wave-4 193 dump: **+60 capability strings** (56 at the 249 waves-6/7 close, +1 `queue-hold-v1` post-close, +3 wave-8 agent-events) — 34 §6 modules flipped to DONE in waves 6/7 plus the `queue-hold-v1` module post-close plus wave-8 `agent-background-work-v1`/`agent-plan-steps-v1` modules DONE and the baseline literal `agent-runtime-snapshots` announced (outside the 294, §2) (see the §6 re-audit notes for the per-module lists), the `email-v1` module reached 8/9 strings announced (core `email-v1` still withheld, §6 crm/email), and baseline/registry markers arrived (`agent-create-model`, `agent-duplication`, `agent-profile-generation`, `browser-control`, `direct-messages`, `file-request-id-v1`, `local-providers`/`-v2`/`-v3`, `mcp-servers-v1`, `member-leave-v1`, `opencode`, `open-providers-v1`, `routine-event-markers`, `routine-run-event-markers`). Router `Validate()` still enforces announced ⇒ declared routes carry handlers; several wave-6/7 attaches announce event/marker capabilities whose producers are wired but not device-smoked (§10 item 12).

**Conditional announcements (in the dump only when their producer condition holds):** `sync-v1` (signed-in bridge only; never in the no-account dump); `whatsapp-agent-connector-v1` (Cloud-API polling transport live); `whatsapp-status-reactions-v1` (WhatsApp engine built); `whatsapp-working-message-v1` (announces only when the whatsmeow status-post producer is Live, `connectors/whatsapp_working_apply.go:161`); `discord-access-v1` (access gate attached to the Discord ingress); misc-admin settings (userData Dir wired; `model-visibility-v1`/`model-steering-v1` additionally need Models/SteeringModels seams that are still off, so both stay out); `agent-analytics`/`host-analytics` (v15 schema not met under dump conditions, both stay out); `push-notification-workflows-v1` (announces only with a Ready workflow-finished hook behind a configured push service — out of this dump, §6 push). **Served but not announced (PARTIAL in §6):** CRM/email core strings (`crm-v1`, `email-v1`, `email-drafts-v1` — the other 8 email strings announce), provider gated surfaces (opencode-only lock), `agent-publish-v1` (Publisher seam absent), `routine-flow-stop-v1`/`routine-run-command-v1`/`routine-results-whatsapp-v1` (routes attached, announcement gates unmet), the live-activity pair (served, never announced by policy — native producer absent), `browser-secret-vault-v1`, `webhook-agent-secret-v1`, and the host gated partials (appearance/signal-home/key-rotation/status shapes).

**Bun headless: ≈193–194 announced by the same code method** (protocol ≥ 7): 56 capability strings pass the switch with the headless options, 137 registry capabilities have no switch case and default to announced, plus `skill-library-v1` (admin.skills present). **Discrepancy flagged:** the brief/decision cites "Bun 82 announced on device". 82 is the **Rust** host's manifest count (`AGENTS.md` in OpenBot-Server: "82 capabilities anunciadas … array em `src/rpc.rs`"), not a number the Bun switch produces today. This inventory uses the code-derived ≈193–194 for the Bun column and records the 82 figure as unverified for Bun (see §12). No device measurement was taken (read-only lane).

## 5. Summary by area (denominator = 287)

| Area | DONE | PARTIAL | MISSING | ELECTRON-ONLY | Total |
|---|---|---|---|---|---|
| agents | 21 | 4 | 1 | 0 | 26 |
| memories | 6 | 1 | 0 | 0 | 7 |
| instructions | 1 | 0 | 0 | 0 | 1 |
| folders & library | 3 | 0 | 2 | 0 | 5 |
| sidebar & dashboard | 2 | 0 | 0 | 0 | 2 |
| pins & sidebar | 1 | 0 | 0 | 0 | 1 |
| conversations & messages | 7 | 0 | 1 | 0 | 8 |
| channels | 9 | 0 | 0 | 0 | 9 |
| threads | 9 | 0 | 1 | 0 | 10 |
| tasks & queue | 10 | 0 | 0 | 0 | 10 |
| routines | 9 | 3 | 0 | 0 | 12 |
| admin/host | 10 | 5 | 9 | 0 | 24 |
| storage | 3 | 0 | 1 | 0 | 4 |
| files & attachments | 5 | 3 | 0 | 0 | 8 |
| vault | 3 | 0 | 0 | 0 | 3 |
| providers | 2 | 22 | 6 | 0 | 30 |
| mcp | 4 | 0 | 0 | 0 | 4 |
| skills | 6 | 0 | 0 | 0 | 6 |
| connectors | 9 | 2 | 0 | 0 | 11 |
| workflows | 11 | 0 | 11 | 0 | 22 |
| crm/email | 0 | 3 | 0 | 0 | 3 |
| usage/credits | 7 | 0 | 2 | 0 | 9 |
| push | 5 | 3 | 0 | 0 | 8 |
| voice | 3 | 2 | 0 | 0 | 5 |
| browser | 9 | 2 | 1 | 4 | 16 |
| remote-screen | 1 | 0 | 0 | 0 | 1 |
| misc (turns/context/webhooks) | 36 | 1 | 9 | 3 | 49 |

## 6. Codec-by-codec table (the 294)

Evidence = Go registration site (file:line) for served paths; `—` = no Go route found. Contract evidence for every row is its module file in `packages/contracts/src/team-protocol/<module>`. Bun evidence for every row: `src/main/team-api-server.ts:3595-3894` (switch) evaluated against `packages/server-headless/src/main.ts:1088` (options).

Re-audit note (2026-12-09, commit `d79126b`): the Go column below was re-derived from the production wiring dump (127 announced capabilities, 422 routes, temp userData, no account) instead of the original hand citations. The Evidence column keeps the original audit references; `—` on a row that is now DONE/PARTIAL means the status came from the dump (served route and/or announced capability), not from a hand-cited registration site. Per-row statuses use the §3 definitions, with these manual overrides: `connectors-v1` and `whatsapp-connector-v1` stay PARTIAL (transport/smoke pending), `live-voice-v1`/`live-voice-account-v1` stay PARTIAL (declared honest-400), `quiet-turn-v1` stays PARTIAL (event producer exists, capability deliberately unannounced), and `attachment-preview-v1` counts DONE because its handler rides the remote REF dispatch (`remote/bridge_binary.go:172`), outside the Router table.

Wave-4 re-audit note (2026-12-09, working tree over `221cf93`, 193-capability dump at 15:13 -03:00): DONE below requires the capability in that dump (route + producer + test); wave-4 rows served but unannounced or behind an off seam are PARTIAL, and producer-ready rows whose attach the daemon does not call yet stay MISSING with the seam file as evidence. Overrides carried forward: `connectors-v1` / `whatsapp-connector-v1` stay PARTIAL (announced and routes served; on-device transport/link smoke still pending), `browser-view-v1` stays PARTIAL (all 9 strings announced; stream producer answers unavailable), live-voice pair PARTIAL (owner-declined honest-400), `quiet-turn-v1` is DONE (announced in the 193 dump; projector wired via `feedbackWiring` in `daemon/admin.go:308`).
**Waves 6/7 final re-audit note (2026-12-09, gate `--full` green, 249 dump at 15:56 -03:00):** DONE below requires the capability in that dump (route + producer + test); zero removals vs the 193 dump. 34 modules flipped to DONE since wave-4: agents (`agent-create-operation-v1`, `agent-welcome-v1`, `agent-import-v1`, `agent-turn-retry-v1`), memories (`memory-changes-v1`), conversations (`chat-history-v1`, `message-client-id-v1`), channels (`channel-picture-v1`), tasks (`queue-welcome-v1`), routines (`routine-flows-v1`, `routine-recovery-v1`, `routine-results-v1`), mcp (`mcp-access-v1`, `mcp-sign-in-v1`, `mcp-sign-in-app-v1`), connectors (`whatsapp-working-message-v1`), workflows (`workflows-chats-v1`, `workflows-github-v1`, `workflows-portable-v1`), usage (`agent-usage-limit-v1`), misc (`acp-registry-v1`, `context-compact-v1`, `context-reset-v1`, `feedback-withdraw-v1`, `hermes-import-v1`, `media-approval-choice-v1`, `prompt-detail-v1`, `prompt-multi-select-v1`, `reasoning-efforts-v1`, `ui-block-auto-answer-v1`, `ui-block-health-v1`, `ui-block-location-v1`, `ui-block-preview-edit-v1`, `ui-block-vault-v1`). Six more modules moved MISSING→PARTIAL under the §3 served-but-unannounced definition because their attaches landed without meeting the announcement gate: `routine-flow-stop-v1`, `routine-run-command-v1`, `routine-results-whatsapp-v1`, `live-activity-push-v1`, `live-activity-push-android-v1`, `push-notification-workflows-v1` (evidence per row). Overrides carried forward: `connectors-v1`/`whatsapp-connector-v1` PARTIAL (announced; on-device transport/link smoke pending), `browser-view-v1` PARTIAL (9/9 strings announced; stream producer unavailable), live-voice pair PARTIAL (owner-declined honest-400). §8 flips in the same dump: `agent-import-v2`, `provider-many-accounts-v2` DONE (outside the 294). `email-v1` stays PARTIAL at 8/9 strings (core `email-v1` withheld).
**Post-249 delta (2026-12-09, gate-wave7c dump 250 at 15:58 -03:00; caps diff vs the 249 dump = +`queue-hold-v1` only, zero removals):** the `queue-hold-v1` module flips MISSING→**DONE** per coordinator brief — provider-restart producer (`turns/queue_hold_provider.go` QueueHoldProviderSource, push-wired via `WithQueueHoldProvider`; gate log `queue hold provider attached: [queue-hold-v1]`). Residual, stated once: sibling `queue-hold-sign-in-v1` stays unannounced (the ACP client exposes no auth signal) and remains in the p10 missing-23 ruler list (§4) — under the strict §3 sibling rule the module would read PARTIAL (cf. `email-v1` 8/9); the DONE ruling and this caveat are recorded for the coordinator in `docs/lanes/inventory_250.md`. All other per-row statuses unchanged from the waves 6/7 note above.
**Post-250 delta (2026-12-09, wave-8 dump 253 at 16:00 -03:00, `gate_verify`):** agent-events apply wiring announces `agent-runtime-snapshots` (baseline/registry literal outside the 294, §2), `agent-background-work-v1` and `agent-plan-steps-v1` (dump lines 7/28/31 per `docs/lanes/agent_events_wire_final.md`; feeds supplied by the `AgentEventsApplyWiring` attach in the daemon) — the latter two modules flip MISSING→**DONE** (agents rows below), taking p10 missing 23→20 (§4). `agent-error-link-v1` remains **MISSING**/unannounced (no `ErrorLinkSource` producer in this host). Caveat as in §4: 253 was measured over the wave-8 WIP tree — flips follow membership in that dump; the orchestrator's pre-commit gate re-run is authoritative. `queue-hold-v1` (tasks & queue) stays **DONE** from the 250 post-close above; sibling `queue-hold-sign-in-v1` remains in the missing-20 list (§4).

### agents — 26 modules (DONE 21 · PARTIAL 4 · MISSING 1 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-access-v1.ts` (`agent-access-v1`) | `/v1/agent-access`, `/v1/agent-access/set` | **DONE** | gated-off | — | L1 |
| `agent-admin-v1.ts` (`agent-admin-v1`) | `/v1/admin/agents/settings`, `/v1/admin/agents/settings/update` | **DONE** | gated-off | — | L1 |
| `agent-background-work-v1.ts` (`agent-background-work-v1`) | — (no own HTTP routes) | **DONE** | announced | `turns/agent_events.go` tracker + agent-events apply wiring (`AgentEventsApplyWiring` attach in daemon; dump 253, `docs/lanes/agent_events_wire_final.md`) | — |
| `agent-backup-models-v1.ts` (`agent-backup-models-v1`, `agent-backup-model-effort-v1`) | `/v1/admin/agents/backup-models`, `/v1/admin/agents/backup-models/update` | **DONE** | gated-off | — | L1 |
| `agent-colors-v1.ts` (`agent-colors-v1`) | `/v1/agent-colors`, `/v1/agent-colors/set` | **DONE** | announced | — | L1 |
| `agent-create-operation-v1.ts` (`agent-create-operation-v1`) | — (no own HTTP routes) | **DONE** | announced | `daemon/admin.go:286` NewAgentCreateWiring (create producer wired; dump 249) | — |
| `agent-defaults-v1.ts` (`agent-defaults-v1`) | `/v1/admin/agents/defaults`, `/v1/admin/agents/defaults/update`, `/v1/admin/agents/defaults/choice` | **DONE** | gated-off | — | L1 |
| `agent-error-link-v1.ts` (`agent-error-link-v1`) | — (no own HTTP routes) | **MISSING** | announced | — | L1 |
| `agent-fast-mode-v1.ts` (`agent-fast-mode-v1`) | `/v1/agent-fast-mode/models`, `/v1/agent-fast-mode`, `/v1/agent-fast-mode/update` | **DONE** | gated-off | — | L1 |
| `agent-hidden-v1.ts` (`agent-hidden-v1`) | `/v1/hidden-agents`, `/v1/hidden-agents/set` | **DONE** | gated-off | `teamapi/hidden.go:60` | — |
| `agent-host-settings-v1.ts` (`agent-host-settings-v1`) | `/v1/admin/agents/host-settings`, `/v1/admin/agents/host-settings/update` | **DONE** | gated-off | — | L1 |
| `agent-import-v1.ts` (`agent-import-v1`) | `/v1/agent-import/stage`, `/v1/agent-import/apply`, `/v1/agent-import/discard` | **DONE** | announced | `teamapi/agent_tail_caps.go:761-768`, `extras/service.go` (dump 249) | — |
| `agent-install-v1.ts` (`agent-install-v1`) | `/v1/admin/agents/install-marketplace`, `/v1/admin/agents/install-template` | **PARTIAL** | gated-off | `extras/service.go:112`, … | L1 (finish) |
| `agent-model-inputs-v1.ts` (`agent-model-inputs-v1`) | `/v1/agent-model-inputs/list` | **PARTIAL** | gated-off | — | L1 |
| `agent-new-chat-v1.ts` (`agent-new-chat-v1`) | `/v1/admin/agents/new-chat`, `/v1/admin/agents/new-chat/update` | **DONE** | gated-off | — | L1 |
| `agent-notification-levels-v1.ts` (`agent-notification-levels-v1`) | `/v1/agent-notification-levels`, `/v1/agent-notification-levels/set`, `/v1/agent-notification-levels/server` | **DONE** | gated-off | — | L1 |
| `agent-pending-runtime-v1.ts` (`agent-pending-runtime-v1`) | `/v1/agent-pending-runtime/update` | **DONE** | announced | — | L1 |
| `agent-plan-card-v1.ts` (`agent-plan-card-v1`) | `/v1/admin/agents/plan-card`, `/v1/admin/agents/plan-card/update` | **DONE** | gated-off | — | L1 |
| `agent-plan-steps-v1.ts` (`agent-plan-steps-v1`) | — (no own HTTP routes) | **DONE** | announced | agent-events apply wiring (plan feed via composer sink; daemon attach; dump 253) | — |
| `agent-publish-v1.ts` (`agent-publish-v1`) | `/v1/admin/agents/template-preview`, `/v1/admin/agents/template-publish`, `/v1/admin/agents/template-unpublish` | **PARTIAL** | announced | `extras/service.go:109`, … | L1 (finish) |
| `agent-session-settings-v1.ts` (`agent-session-settings-v1`) | `/v1/admin/agents/session-settings`, `/v1/admin/agents/session-settings/set`, `/v1/admin/agents/session-settings/reset` | **DONE** | gated-off | `teamapi/settings.go:404`, … | — |
| `agent-speed-v1.ts` (`agent-speed-v1`) | `/v1/agent-speed/models`, `/v1/agent-speed`, `/v1/agent-speed/update` | **DONE** | gated-off | — | L1 |
| `agent-turn-retry-v1.ts` (`agent-turn-retry-v1`) | `/v1/agents/{}/retry-turn`, `/v1/agents/{}/retry-turn/model` | **DONE** | announced | `teamapi/turn_retry.go` (daemon.go:576 WithTurnRetry; dump 249) | — |
| `agent-update-v1.ts` (`agent-update-v1`) | `/v1/admin/agents/update-marketplace` | **PARTIAL** | gated-off | — | L1 |
| `agent-waits-v1.ts` (`agent-waits-v1`) | `/v1/agent-waits/list`, `/v1/agent-waits/cancel` | **DONE** | announced | — | L1 |
| `agent-welcome-v1.ts` (`agent-welcome-v1`) | — (no own HTTP routes) | **DONE** | announced | `turns/welcome_naming.go` (daemon/admin.go:286 create wiring; dump 249) | — |

### memories — 7 modules (DONE 6 · PARTIAL 1 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-builtin-memory-v1.ts` (`agent-builtin-memory-v1`) | `/v1/admin/agents/builtin-memory`, `/v1/admin/agents/builtin-memory/update` | **DONE** | gated-off | — | L1 |
| `agent-memories-v1.ts` (`agent-memories-v1`) | `/v1/agent-memories/selection`, `/v1/agent-memories/inclusion`, `/v1/agent-memories/page` | **DONE** | announced | — | L1 |
| `agent-memory-limit-v1.ts` (`agent-memory-limit-v1`) | `/v1/admin/host/agent-memory-limit`, `/v1/admin/host/agent-memory-limit/update` | **DONE** | gated-off | — | L1 |
| `agent-memory-source-v1.ts` (`agent-memory-source-v1`) | `/v1/admin/agents/memory-source`, `/v1/admin/agents/memory-source/update` | **PARTIAL** | gated-off | — | L1 |
| `browsing-memory-v1.ts` (`browsing-memory-v1`) | `/v1/admin/host/browsing-memory`, `/v1/admin/host/browsing-memory/update` | **DONE** | gated-off | — | L1 |
| `memory-changes-v1.ts` (`memory-changes-v1`) | — (no own HTTP routes) | **DONE** | announced | `turns/memory_changes_apply.go` (daemon.go:875 MemoryChangesWriter + ProjectionWired, WithFeedbackFinalCapabilities; dump 249) | — |
| `memory-review-v1.ts` (`memory-review-v1`) | `/v1/admin/host/memory-review`, `/v1/admin/host/memory-review/update` | **DONE** | gated-off | — | L1 |

### instructions — 1 modules (DONE 1 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-instructions-v1.ts` (`agent-instructions-v1`) | `/v1/admin/agents/instructions`, `/v1/admin/agents/instructions/save` | **DONE** | gated-off | — | L1 |

### folders & library — 5 modules (DONE 3 · PARTIAL 0 · MISSING 2 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-folders-v1.ts` (`agent-folders-v1`) | `/v1/admin/agents/folders`, `/v1/admin/agents/folders/add`, `/v1/admin/agents/folders/remove`, `/v1/admin/agents/folders/exclude`, … (+2) | **MISSING** | gated-off | — | L1 |
| `channel-folders-v1.ts` (`channel-folders-v1`) | `/v1/admin/channels/folders`, `/v1/admin/channels/folders/add`, `/v1/admin/channels/folders/remove`, `/v1/admin/channels/folders/browse` | **MISSING** | gated-off | — | L1 |
| `library-folders-events-v1.ts` (`library-folders-events-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L1 |
| `library-folders-v1.ts` (`library-folders-v1`) | `/v1/library-folders`, `/v1/library-folders/actions` | **DONE** | announced | `extras/service.go:107`, … | — |
| `sidebar-folders-v1.ts` (`sidebar-folders-v1`) | `/v1/sidebar-folders`, `/v1/sidebar-folders/actions` | **DONE** | announced | `extras/service.go:105`, … | — |

### sidebar & dashboard — 2 modules (DONE 2 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `dashboard-v1.ts` (`dashboard-v1`) | `/v1/dashboard`, `/v1/dashboard/actions` | **DONE** | announced | `extras/service.go:100`, … | — |
| `sidebar-pins-v1.ts` (`sidebar-pins-v1`, `sidebar-folder-pins-v1`) | `/v1/sidebar-pins`, `/v1/sidebar-pins/set`, `/v1/sidebar-pins/seed` | **DONE** | announced | `extras/service.go:102`, … | — |

### pins & sidebar — 1 modules (DONE 1 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `message-pins-v1.ts` (`message-pins-v1`) | `/v1/message-pins/list`, `/v1/message-pins/set`, `/v1/message-pins/read-thread` | **DONE** | announced | `teamapi/tasks.go:180`, … | — |

### conversations & messages — 8 modules (DONE 7 · PARTIAL 0 · MISSING 1 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `chat-colors-v1.ts` (`chat-colors-v1`) | `/v1/chat-colors`, `/v1/chat-colors/set` | **DONE** | announced | — | L2 |
| `chat-history-v1.ts` (`chat-history-v1`) | `/v1/agent-history/delete`, `/v1/channels/context/clear`, `/v1/channels/context/compact`, `/v1/channels/history/delete` | **DONE** | announced | `turns/context_final_wiring.go:248` ApplyToChatHistoryDeps (daemon.go:545; ContextSessionWiring; dump 249) | — |
| `conversation-delta-item-type-v1.ts` (`conversation-delta-item-type-v1`) | — (no own HTTP routes) | **MISSING** | announced | `remote/chat_wire_*` emitter ready (chat_final lane); activation = Lote C turns streaming source — unannounced by design | L2 |
| `conversation-file-search-v1.ts` (`conversation-file-search-v1`) | `/v1/conversation-files/search` | **DONE** | announced | — | L2 |
| `conversation-unread-from-v1.ts` (`conversation-unread-from-v1`) | `/v1/conversations/unread-from` | **DONE** | announced | — | L2 |
| `message-client-id-v1.ts` (`message-client-id-v1`) | — (no own HTTP routes) | **DONE** | announced | `teamapi/chat_history_caps.go` + chat-final wrapper (daemon.go WithChatFinalMessageClientID; dump 249) | — |
| `message-delete-v1.ts` (`message-delete-v1`) | `/v1/messages/delete`, `/v1/messages/delete-task`, `/v1/channels/messages/delete` | **DONE** | announced | — | L2 |
| `thread-message-search-v1.ts` (`thread-message-search-v1`) | `/v1/messages/search-threads` | **DONE** | announced | `teamapi/tasks.go:179` | — |

### channels — 9 modules (DONE 9 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `channel-attention-v1.ts` (`channel-attention-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `channel-browser-v1.ts` (`channel-browser-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `channel-compact-availability-v1.ts` (`channel-compact-availability-v1`) | `/v1/channels/context/compact-availability` | **DONE** | announced | — | L2 |
| `channel-isolation-v1.ts` (`channel-isolation-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `channel-page-tasks-v1.ts` (`channel-page-tasks-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `channel-picture-v1.ts` (`channel-picture-v1`) | `/v1/channels/image` | **DONE** | announced | `remote/channel_image_apply_dispatch.go:85` (daemon.go:1120 ChannelImageApplyWirePicture; attach `teamapi/channel_image_apply_attach.go`; dump 249) | — |
| `channel-seen-subtasks-v1.ts` (`channel-seen-subtasks-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `channel-task-starts-v1.ts` (`channel-task-starts-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `channel-task-waits-v1.ts` (`channel-task-waits-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |

### threads — 10 modules (DONE 9 · PARTIAL 0 · MISSING 1 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-archived-threads-v1.ts` (`agent-archived-threads-v1`) | `/v1/agent-threads/list-archived` | **DONE** | gated-off | — | L2 |
| `agent-thread-branches-v1.ts` (`agent-thread-branches-v1`) | `/v1/agent-threads/branch`, `/v1/agent-threads/branches` | **DONE** | gated-off | — | L2 |
| `agent-thread-files-v1.ts` (`agent-thread-files-v1`) | `/v1/agent-threads/start-with-files`, `/v1/agent-threads/send-with-files` | **DONE** | gated-off | — | L2 |
| `agent-thread-naming-v1.ts` (`agent-thread-naming-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `agent-thread-pages-v1.ts` (`agent-thread-pages-v1`) | `/v1/agent-threads/read-older` | **DONE** | gated-off | `teamapi/tasks.go:178` | — |
| `agent-thread-reads-events-v1.ts` (`agent-thread-reads-events-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `agent-thread-reads-v1.ts` (`agent-thread-reads-v1`) | `/v1/agent-threads/reads`, `/v1/agent-threads/read` | **DONE** | gated-off | `teamapi/tasks.go:176`, … | — |
| `agent-thread-replies-v1.ts` (`agent-thread-replies-v1`) | `/v1/agent-threads/send-reply` | **DONE** | gated-off | — | L2 |
| `agent-thread-requests-v1.ts` (`agent-thread-requests-v1`) | `/v1/agent-thread-requests/list` | **MISSING** | gated-off | — | L2 |
| `agent-threads-v1.ts` (`agent-threads-v1`) | `/v1/agent-threads/rename`, `/v1/agent-threads/delete` | **DONE** | gated-off | `teamapi/tasks.go:174`, … | — |

### tasks & queue — 10 modules (DONE 10 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-active-queues-v1.ts` (`agent-active-queues-v1`) | `/v1/agent-active-queues/list` | **DONE** | announced | `teamapi/turns.go:120` | — |
| `agent-queue-task-v1.ts` (`agent-queue-task-v1`) | `/v1/agent-tasks/from-queued-message` | **DONE** | gated-off | `teamapi/turns.go:122` | — |
| `agent-task-limit-v1.ts` (`agent-task-limit-v1`) | `/v1/admin/agents/task-limit`, `/v1/admin/agents/task-limit/update` | **DONE** | gated-off | — | L1 |
| `agent-task-ui-blocks-v1.ts` (`agent-task-ui-blocks-v1`) | — (no own HTTP routes) | **DONE** | gated-off | — | L1 |
| `agent-tasks-v1.ts` (`agent-tasks-v1`) | `/v1/agent-tasks/list`, `/v1/agent-tasks/read`, `/v1/agent-tasks/start`, `/v1/agent-tasks/send`, … (+3) | **DONE** | gated-off | `teamapi/tasks.go:167`, … | — |
| `agent-thread-queue-v1.ts` (`agent-thread-queue-v1`) | `/v1/agent-thread-queue/list`, `/v1/agent-thread-queue/reorder` | **DONE** | gated-off | `teamapi/turns.go:112`, … | — |
| `attention-queue-v1.ts` (`attention-queue-v1`) | `/v1/attention-queue/list` | **DONE** | announced | — | L2 |
| `queue-edit-v1.ts` (`queue-edit-v1`) | `/v1/agents/{}/queue/edit` | **DONE** | announced | `teamapi/turns.go:118` | — |
| `queue-hold-v1.ts` (`queue-hold-v1`, `queue-hold-sign-in-v1`) | — (no own HTTP routes) | **DONE** | announced | `turns/queue_hold_provider.go` QueueHoldProviderSource (push wiring `WithQueueHoldProvider`; gate-wave7c log `queue hold provider attached: [queue-hold-v1]`; dump 250; sibling `queue-hold-sign-in-v1` unannounced — see §6 post-249 note) | — |
| `queue-welcome-v1.ts` (`queue-welcome-v1`) | — (no own HTTP routes) | **DONE** | announced | `queue/lifecycle.go:87` (daemon/admin.go:307 WithQueueLifecycleFinal; dump 249) | — |

### routines — 12 modules (DONE 9 · PARTIAL 3 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `routine-check-scripts-v1.ts` (`routine-check-scripts-v1`) | `/v1/routine-check-scripts`, `/v1/routine-check-scripts/remove` | **DONE** | announced | — | L2 |
| `routine-flow-stop-v1.ts` (`routine-flow-stop-v1`) | `/v1/routine-flows/runs/stop` | **PARTIAL** | gated-off | `teamapi/routines_rest_caps.go:155` route wired via RoutinesRestWiring (daemon.go:1029); announcement gates on the Stopper seam (not wired) — served, unannounced | L2 |
| `routine-flows-v1.ts` (`routine-flows-v1`) | `/v1/routine-flows/canvas`, `/v1/routine-flows/positions/save`, `/v1/routine-flows/positions/remove`, `/v1/routine-flows/links/connect`, … (+2) | **DONE** | gated-off | `teamapi/routines_rest_caps.go` (daemon.go:1029 RoutinesRestWiring.Attach; dump 249) | — |
| `routine-pause-reasons-v1.ts` (`routine-pause-reasons-v1`) | `/v1/routine-pause-reasons` | **DONE** | announced | — | L2 |
| `routine-quiet-answers-v1.ts` (`routine-quiet-answers-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `routine-recovery-v1.ts` (`routine-recovery-v1`) | `/v1/admin/routine-recovery/routines/list`, `/v1/admin/routine-recovery/routines/save`, `/v1/admin/routine-recovery/runs` | **DONE** | gated-off | `teamapi/routines_rest_caps.go` (daemon.go:1029 RoutinesRestWiring.Attach; dump 249) | — |
| `routine-results-v1.ts` (`routine-results-v1`) | `/v1/admin/routine-results/options`, `/v1/admin/routine-results/destination`, `/v1/admin/routine-results/destination/update` | **DONE** | gated-off | `teamapi/workflow_producers_routines.go` via RoutinesRestWiring (daemon.go:1029; dump 249) | — |
| `routine-results-whatsapp-v1.ts` (`routine-results-whatsapp-v1`) | — (no own HTTP routes) | **PARTIAL** | gated-off | `teamapi/routines_rest_caps.go:189` declared, never announced by this attach; projection rides the routine-results routes (DONE) | L2 |
| `routine-run-command-v1.ts` (`routine-run-command-v1`) | `/v1/admin/routines/run-command` | **PARTIAL** | gated-off | `teamapi/routines_rest_caps.go:163` route wired; announcement gates on AutomationRoot+AutomationServer (not wired) — served, unannounced | L2 |
| `routine-run-place-v1.ts` (`routine-run-place-v1`) | `/v1/routine-run-places`, `/v1/routine-run-places/set` | **DONE** | announced | — | L2 |
| `routine-thread-turn-v1.ts` (`routine-thread-turn-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L2 |
| `routines-once-v1.ts` (`routines-once-v1`) | `/v1/routines-once/list`, `/v1/routines-once/create`, `/v1/routines-once/update` | **DONE** | announced | `teamapi/routines_once.go:39`, … | — |

### admin/host — 24 modules (DONE 10 · PARTIAL 5 · MISSING 9 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `background-processes-v1.ts` (`background-processes-v1`) | `/v1/admin/background-processes/list`, `/v1/admin/background-processes/stop` | **DONE** | gated-off | — | L3 |
| `computer-activity-v1.ts` (`computer-activity-v1`) | `/v1/client/activity` | **DONE** | announced | — | L3 |
| `focus-use-v1.ts` (`focus-use-v1`) | `/v1/client/focus` | **PARTIAL** | gated-off | — | L3 |
| `host-admin-v1.ts` (`host-admin-v1`) | `/v1/admin/host/identity` | **PARTIAL** | gated-off | — | L3 |
| `host-agent-limit-v1.ts` (`host-agent-limit-v1`) | `/v1/admin/host/agent-limit`, `/v1/admin/host/agent-limit/update` | **DONE** | gated-off | — | L3 |
| `host-appearance-v1.ts` (`host-appearance-v1`) | `/v1/admin/host/appearance` | **PARTIAL** | gated-off | — | L3 |
| `host-key-rotation-v1.ts` (`host-key-rotation-v1`) | `/v1/admin/host/key/rotate` | **PARTIAL** | gated-off | — | L3 |
| `host-member-update-v1.ts` (`host-member-update-v1`) | `/v1/host/update/status`, `/v1/host/update/check`, `/v1/host/update/start` | **MISSING** | gated-off | — | L3 |
| `host-personality-v1.ts` (`host-personality-v1`) | `/v1/host/personality`, `/v1/admin/host/personality/update` | **DONE** | gated-off | — | L3 |
| `host-release-v1.ts` (`host-release-v1`) | `/v1/host/release/status`, `/v1/host/release/check` | **MISSING** | gated-off | — | L3 |
| `host-restart-v1.ts` (`host-restart-v1`) | `/v1/admin/host/restart` | **MISSING** | gated-off | — | L3 |
| `host-signal-home-v1.ts` (`host-signal-home-v1`) | `/v1/admin/host/signal-home`, `/v1/admin/host/signal-home/update` | **PARTIAL** | gated-off | — | L3 |
| `host-timezone-v1.ts` (`host-timezone-v1`) | `/v1/admin/host/timezone`, `/v1/admin/host/timezone/update` | **DONE** | gated-off | — | L3 |
| `host-turn-limits-events-v1.ts` (`host-turn-limits-events-v1`) | — (no own HTTP routes) | **DONE** | gated-off | — | L3 |
| `host-turn-limits-v1.ts` (`host-turn-limits-v1`) | `/v1/admin/host/turn-limits`, `/v1/admin/host/turn-limits/update` | **DONE** | gated-off | — | L3 |
| `host-update-early-access-v1.ts` (`host-update-early-access-v1`) | `/v1/admin/host/update/early-access`, `/v1/admin/host/update/early-access/set` | **MISSING** | gated-off | — | L3 |
| `host-update-v1.ts` (`host-update-v1`) | `/v1/admin/host/update/status`, `/v1/admin/host/update/check`, `/v1/admin/host/update/start`, `/v1/admin/host/update/cancel`, … (+1) | **MISSING** | gated-off | — | L3 |
| `hosted-sites-v1.ts` (`hosted-sites-v1`) | `/v1/hosted-sites/list`, `/v1/hosted-sites/delete` | **MISSING** | gated-off | `teamapi/hosted_sites_caps.go` (bloqueio: CentralAuth sem método de sites) | L3 |
| `local-servers-v1.ts` (`local-servers-v1`) | `/v1/admin/host/local-servers`, `/v1/admin/host/local-servers/create`, `/v1/admin/host/local-servers/delete` | **DONE** | gated-off | — | L3 |
| `machine-resources-v1.ts` (`machine-resources-v1`) | `/v1/admin/host/machine/metrics`, `/v1/admin/host/machine/alerts`, `/v1/admin/host/machine/alerts/update` | **DONE** | gated-off | — | L3 |
| `owner-transfer-v1.ts` (`owner-transfer-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | — | L3 |
| `server-audit-v1.ts` (`server-audit-v1`) | `/v1/admin/host/audit` | **MISSING** | gated-off | — | L3 |
| `server-recap-v1.ts` (`server-recap-v1`) | `/v1/recap` | **DONE** | announced | — | L3 |
| `server-safe-mode-v1.ts` (`server-safe-mode-v1`) | `/v1/server/safe-mode` | **MISSING** | gated-off | — | L3 |

### storage — 4 modules (DONE 3 · PARTIAL 0 · MISSING 1 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `storage-channel-v1.ts` (`storage-channel-v1`) | `/v1/storage/channel-files` | **DONE** | gated-off | — | L3 |
| `storage-disk-v1.ts` (`storage-disk-v1`) | `/v1/storage/disk` | **DONE** | gated-off | — | L3 |
| `storage-user-files-v1.ts` (`storage-user-files-v1`) | `/v1/storage/user-files` | **DONE** | gated-off | — | L3 |
| `storage-workflow-files-v1.ts` (`storage-workflow-files-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | — | L3 |

### files & attachments — 8 modules (DONE 5 · PARTIAL 3 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `attachment-dimensions-v1.ts` (`attachment-dimensions-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L3 |
| `attachment-preview-v1.ts` (`attachment-preview-v1`) | `/v1/attachments/{}/preview` | **DONE** | gated-off | `remote/bridge_binary.go:172` | L3 (finish) |
| `attachment-ranges-v1.ts` (`attachment-ranges-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L3 |
| `attachment-thumbhash-v1.ts` (`attachment-thumbhash-v1`) | — (no own HTTP routes) | **DONE** | gated-off | — | L3 |
| `inline-file-bodies-v1.ts` (`inline-file-bodies-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L3 |
| `instance-transfer-chunks-v1.ts` (`instance-transfer-chunks-v1`) | `/v1/instance-transfer-chunks/upload/begin`, `/v1/instance-transfer-chunks/upload/chunk`, `/v1/instance-transfer-chunks/upload/finish`, `/v1/instance-transfer-chunks/upload/abort`, … (+3) | **PARTIAL** | gated-off | — | L3 |
| `instance-transfer-full-copy-v1.ts` (`instance-transfer-full-copy-v1`) | `/v1/instance-transfer-full-copy/export/begin`, `/v1/instance-transfer-full-copy/apply` | **PARTIAL** | gated-off | — | L3 |
| `instance-transfer-v1.ts` (`instance-transfer-v1`) | `/v1/instance-transfer/summary`, `/v1/instance-transfer/export`, `/v1/instance-transfer/stage`, `/v1/instance-transfer/apply`, … (+1) | **PARTIAL** | gated-off | — | L3 |

### vault — 3 modules (DONE 3 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `vault-import-v1.ts` (`vault-import-v1`) | `/v1/admin/vault/import` | **DONE** | announced | — | L3 |
| `vault-member-save-v1.ts` (`vault-member-save-v1`) | — (no own HTTP routes) | **DONE** | announced | `teamapi/vault_import_member_save.go`, `teamapi/feedback_memories_caps.go:129` (anunciada no dump 193) | L3 |
| `vault-v1.ts` (`vault-v1`) | `/v1/admin/vault/list`, `/v1/admin/vault/save`, `/v1/admin/vault/delete`, `/v1/admin/vault/reveal`, … (+1) | **DONE** | announced | `teamapi/admin.go:640` | — |

### providers — 30 modules (DONE 2 · PARTIAL 22 · MISSING 6 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `antigravity-code-sign-in-v1.ts` (`antigravity-code-sign-in-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | `teamapi/providers_tail_caps.go` (marcador gated; sem produtor sob lock opencode) | L4 |
| `claude-api-key-v1.ts` (`claude-api-key-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | — | L4 |
| `claude-compact-window-v1.ts` (`claude-compact-window-v1`) | `/v1/admin/host/claude-compact-window`, `/v1/admin/host/claude-compact-window/update` | **PARTIAL** | gated-off | — | L4 |
| `claude-user-setup-v1.ts` (`claude-user-setup-v1`) | `/v1/admin/host/claude-user-setup`, `/v1/admin/host/claude-user-setup/update` | **PARTIAL** | gated-off | — | L4 |
| `codex-api-key-v1.ts` (`codex-api-key-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | — | L4 |
| `custom-provider-edit-v1.ts` (`custom-provider-edit-v1`) | `/v1/admin/providers/custom-edit/list`, `/v1/admin/providers/custom-edit/save`, `/v1/admin/providers/custom-edit/update`, `/v1/admin/providers/custom-edit/delete` | **PARTIAL** | gated-off | — | L4 |
| `custom-provider-harness-choice-v1.ts` (`custom-provider-harness-choice-v1`) | `/v1/admin/providers/custom-harness-choice/list`, `/v1/admin/providers/custom-harness-choice/save`, `/v1/admin/providers/custom-harness-choice/update`, `/v1/admin/providers/custom-harness-choice/delete` | **PARTIAL** | gated-off | — | L4 |
| `custom-provider-harness-v1.ts` (`custom-provider-harness-v1`) | `/v1/admin/providers/custom-harness/list`, `/v1/admin/providers/custom-harness/save`, `/v1/admin/providers/custom-harness/delete` | **PARTIAL** | gated-off | — | L4 |
| `mistral-code-sign-in-v1.ts` (`mistral-code-sign-in-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | — | L4 |
| `provider-account-code-v1.ts` (`provider-account-code-v1`) | `/v1/admin/providers/accounts/code/start`, `/v1/admin/providers/accounts/code/submit`, `/v1/admin/providers/accounts/code/status`, `/v1/admin/providers/accounts/code/cancel` | **PARTIAL** | gated-off | — | L4 |
| `provider-account-keys-v1.ts` (`provider-account-keys-v1`, `provider-account-api-keys-v1`) | `/v1/admin/providers/accounts/key/connect` | **PARTIAL** | gated-off | — | L4 |
| `provider-account-models-v1.ts` (`provider-account-models-v1`) | `/v1/admin/providers/accounts/models` | **PARTIAL** | gated-off | — | L4 |
| `provider-account-pool-models-v1.ts` (`provider-account-pool-models-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | — | L4 |
| `provider-account-pool-strategy-v1.ts` (`provider-account-pool-strategy-v1`) | `/v1/admin/providers/accounts/pool/strategy`, `/v1/admin/providers/accounts/pool/strategy/update` | **PARTIAL** | gated-off | — | L4 |
| `provider-account-pool-v1.ts` (`provider-account-pool-v1`) | `/v1/admin/providers/accounts/pool`, `/v1/admin/providers/accounts/pool/update` | **PARTIAL** | gated-off | — | L4 |
| `provider-account-relay-v1.ts` (`provider-account-relay-v1`) | `/v1/admin/sign-in-relay/provider-account/start` | **PARTIAL** | gated-off | — | L4 |
| `provider-accounts-events-v1.ts` (`provider-accounts-events-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | — | L4 |
| `provider-accounts-v1.ts` (`provider-accounts-v1`) | `/v1/admin/providers/accounts/list`, `/v1/admin/providers/accounts/usage`, `/v1/admin/providers/accounts/sign-in/start`, `/v1/admin/providers/accounts/sign-in/status`, … (+4) | **PARTIAL** | gated-off | — | L4 |
| `provider-default-v1.ts` (`provider-default-v1`) | `/v1/admin/host/default-provider`, `/v1/admin/host/default-provider/update` | **PARTIAL** | gated-off | — | L4 |
| `provider-detection-v1.ts` (`provider-detection-v1`) | `/v1/admin/provider-detection/settings`, `/v1/admin/provider-detection/settings/update`, `/v1/admin/provider-detection/scan-model-servers`, `/v1/admin/provider-detection/scan-agents`, … (+1) | **PARTIAL** | gated-off | — | L4 |
| `provider-environment-v1.ts` (`provider-environment-v1`) | `/v1/admin/host/provider-environment`, `/v1/admin/host/provider-environment/update` | **PARTIAL** | gated-off | — | L4 |
| `provider-host-sign-in-v1.ts` (`provider-host-sign-in-v1`) | `/v1/admin/providers/host-sign-in/start`, `/v1/admin/providers/host-sign-in/status`, `/v1/admin/providers/host-sign-in/cancel` | **PARTIAL** | gated-off | — | L4 |
| `provider-many-accounts-v1.ts` (`provider-many-accounts-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L4 |
| `provider-model-source-v1.ts` (`provider-model-source-v1`) | `/v1/providers/model-sources` | **DONE** | announced | — | L4 |
| `provider-sign-out-v1.ts` (`provider-sign-out-v1`) | `/v1/admin/providers/sign-out` | **PARTIAL** | gated-off | — | L4 |
| `provider-usage-reset-v1.ts` (`provider-usage-reset-v1`) | `/v1/admin/providers/usage-reset/list`, `/v1/admin/providers/usage-reset/consume` | **PARTIAL** | gated-off | — | L4 |
| `provider-use-v1.ts` (`provider-use-v1`) | `/v1/admin/provider-use/list`, `/v1/admin/provider-use/set` | **PARTIAL** | gated-off | — | L4 |
| `providers-v1.ts` (`providers-v1`) | `/v1/admin/providers/code-login/start`, `/v1/admin/providers/code-login/cancel`, `/v1/admin/providers/api-key/state`, `/v1/admin/providers/api-key/set`, … (+8) | **PARTIAL** | gated-off | — | L4 |
| `sign-in-relay-deep-link-v1.ts` (`sign-in-relay-deep-link-v1`) | `/v1/admin/sign-in-relay/mcp/start-deep-link` | **PARTIAL** | gated-off | — | L4 |
| `sign-in-relay-v1.ts` (`sign-in-relay-v1`) | `/v1/admin/sign-in-relay/mcp/start`, `/v1/admin/sign-in-relay/provider/start`, `/v1/admin/sign-in-relay/link/start`, `/v1/admin/sign-in-relay/status`, … (+2) | **PARTIAL** | gated-off | — | L4 |

### mcp — 4 modules (DONE 4 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `mcp-access-v1.ts` (`mcp-access-v1`) | `/v1/mcp-access`, `/v1/mcp-access/set` | **DONE** | gated-off | `teamapi/mcp_wire.go:152` WithMCPWire + `teamapi/mcp_producers_impl.go` AccessProducer (daemon.go:848; dump 249) | — |
| `mcp-many-servers-v1.ts` (`mcp-many-servers-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L4 |
| `mcp-sign-in-app-v1.ts` (`mcp-sign-in-app-v1`) | `/v1/admin/mcp-servers/sign-in-app`, `/v1/admin/mcp-servers/sign-in-app/save`, `/v1/admin/mcp-servers/sign-in-app/remove` | **DONE** | gated-off | `teamapi/mcp_producers_impl.go` sign-in-app (sealed obk1 secret) + OAuth attach (daemon.go:848; dump 249) | — |
| `mcp-sign-in-v1.ts` (`mcp-sign-in-v1`) | `/v1/admin/mcp-servers/sign-in/start`, `/v1/admin/mcp-servers/sign-in/status`, `/v1/admin/mcp-servers/sign-in/cancel`, `/v1/admin/mcp-servers/sign-out`, … (+1) | **DONE** | gated-off | `teamapi/mcp_producers_impl.go` SignInsProducer + OAuth attach (daemon.go:848 WithMCPSigninOAuth; dump 249) | — |

### skills — 6 modules (DONE 6 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `github-skills-v1.ts` (`github-skills-v1`) | `/v1/admin/skills/github/read` | **DONE** | announced | `teamapi/admin.go:295` | — |
| `skill-learning-v1.ts` (`skill-learning-v1`) | `/v1/admin/host/skill-learning`, `/v1/admin/host/skill-learning/update`, `/v1/skill-suggestions/save` | **DONE** | announced | `teamapi/admin.go:295` | — |
| `skill-library-v1.ts` (`skill-library-v1`) | `/v1/admin/skills/library/list`, `/v1/admin/skills/library/delete` | **DONE** | announced | `teamapi/admin.go:295` | — |
| `skill-problems-v1.ts` (`skill-problems-v1`) | — (no own HTTP routes) | **DONE** | announced | — | — |
| `skills-admin-v1.ts` (`skills-admin-v1`) | `/v1/admin/skills/list`, `/v1/admin/skills/install`, `/v1/admin/skills/uninstall`, `/v1/admin/skills/set-enabled` | **DONE** | announced | `teamapi/admin.go:295` | — |
| `skills-events-v1.ts` (`skills-events-v1`) | — (no own HTTP routes) | **DONE** | announced | — | — |

### connectors — 11 modules (DONE 9 · PARTIAL 2 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `bitwarden-connector-v1.ts` (`bitwarden-connector-v1`) | `/v1/admin/connectors/bitwarden/status`, `/v1/admin/connectors/bitwarden/connect`, `/v1/admin/connectors/bitwarden/disconnect` | **DONE** | announced | `connectors/bitwarden_connector.go` (announce `daemon/daemon.go:396`) | L6 |
| `connectors-v1.ts` (`connectors-v1`) | `/v1/admin/connectors/github/status`, `/v1/admin/connectors/github/connect`, `/v1/admin/connectors/github/cancel`, `/v1/admin/connectors/github/disconnect`, … (+8) | **PARTIAL** | announced | `connectors/routes.go:36`, ingress `daemon/daemon.go:336-340` | L6 (finish) |
| `discord-access-v1.ts` (`discord-access-v1`) | `/v1/admin/connectors/discord/access`, `/v1/admin/connectors/discord/roles`, `/v1/admin/connectors/discord/access/update` | **DONE** | announced | `connectors/discord_access.go`, `connectors/discord_access_finish.go` (daemon.go:365) | L6 |
| `onepassword-connector-v1.ts` (`onepassword-connector-v1`) | `/v1/admin/connectors/onepassword/status`, `/v1/admin/connectors/onepassword/connect`, `/v1/admin/connectors/onepassword/disconnect` | **DONE** | announced | `connectors/onepassword_connector.go` (daemon.go:385) | L6 |
| `password-managers-v1.ts` (`password-managers-v1`) | `/v1/admin/password-managers/list`, `/v1/admin/password-managers/connect`, `/v1/admin/password-managers/cancel`, `/v1/admin/password-managers/disconnect` | **DONE** | announced | `teamapi/password_managers.go` (daemon/admin.go:172) | L6 |
| `whatsapp-agent-connector-v1.ts` (`whatsapp-agent-connector-v1`) | `/v1/admin/connectors/whatsapp-agent/overview`, `/v1/admin/connectors/whatsapp-agent/connect`, `/v1/admin/connectors/whatsapp-agent/disconnect` | **DONE** | announced | `connectors/whatsapp_agent_connector.go`, `connectors/whatsapp_agent_transport.go` (daemon.go:816) | L6 |
| `whatsapp-connector-v1.ts` (`whatsapp-connector-v1`) | `/v1/admin/connectors/whatsapp/overview`, `/v1/admin/connectors/whatsapp/link/start`, `/v1/admin/connectors/whatsapp/link/state`, `/v1/admin/connectors/whatsapp/link/cancel`, … (+9) | **PARTIAL** | announced | `connectors/routes.go:50` | L6 (finish) |
| `whatsapp-every-message-v1.ts` (`whatsapp-every-message-v1`) | `/v1/admin/connectors/whatsapp/every-message`, `/v1/admin/connectors/whatsapp/every-message/update` | **DONE** | announced | — | L6 |
| `whatsapp-read-only-v1.ts` (`whatsapp-read-only-v1`) | `/v1/admin/connectors/whatsapp/read-only`, `/v1/admin/connectors/whatsapp/read-only/update` | **DONE** | announced | — | L6 |
| `whatsapp-status-reactions-v1.ts` (`whatsapp-status-reactions-v1`) | `/v1/admin/connectors/whatsapp/status-reactions`, `/v1/admin/connectors/whatsapp/status-reactions/update` | **DONE** | announced | `connectors/whatsapp_status_routes.go` (daemon.go:830) | L6 |
| `whatsapp-working-message-v1.ts` (`whatsapp-working-message-v1`) | `/v1/admin/connectors/whatsapp/working-message`, `/v1/admin/connectors/whatsapp/working-message/update` | **DONE** | announced | `connectors/whatsapp_working_apply.go:161` WithWhatsAppWorkingApply (daemon.go:976; WhatsAppWorkingProducer; dump 249) | — |

### workflows — 22 modules (DONE 11 · PARTIAL 0 · MISSING 11 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `workflow-folders-v1.ts` (`workflow-folders-v1`) | `/v1/workflow-folders`, `/v1/workflow-folders/actions` | **DONE** | gated-off | — | L5 |
| `workflow-presence-v1.ts` (`workflow-presence-v1`) | — (no own HTTP routes) | **MISSING** | gated-off | `teamapi/wf_misc_presence.go` (hub pronto; bridge hook ausente) | L5 |
| `workflows-agent-files-v1.ts` (`workflows-agent-files-v1`) | — (no own HTTP routes) | **DONE** | gated-off | `teamapi/wf_misc_caps.go` (daemon.go:543) | L5 |
| `workflows-answers-v1.ts` (`workflows-answers-v1`) | — (no own HTTP routes) | **DONE** | gated-off | `teamapi/wf_misc_caps.go` (daemon.go:543) | L5 |
| `workflows-channels-v1.ts` (`workflows-channels-v1`) | — (no own HTTP routes) | **DONE** | gated-off | `teamapi/wf_misc_caps.go` (daemon.go:543) | L5 |
| `workflows-chats-v1.ts` (`workflows-chats-v1`) | — (no own HTTP routes) | **DONE** | gated-off | `teamapi/wf_misc_caps.go` producers wired (daemon.go:721 WithWorkflowRuns; dump 249) | — |
| `workflows-credit-media-unavailable-v1.ts` (`workflows-credit-media-unavailable-v1`) | `/v1/workflows/media/credit/unavailable` | **MISSING** | gated-off | — | L5 |
| `workflows-credit-media-v1.ts` (`workflows-credit-media-v1`) | `/v1/workflows/media/credit/catalog`, `/v1/workflows/media/credit/credits` | **MISSING** | gated-off | — | L5 |
| `workflows-github-v1.ts` (`workflows-github-v1`) | `/v1/workflows/github/catalog`, `/v1/workflows/github/options`, `/v1/workflows/github/history`, `/v1/workflows/github/run-last-event` | **DONE** | gated-off | `teamapi/workflow_producers_caps.go` (daemon.go:721; GitHub token source daemon.go:749; dump 249) | — |
| `workflows-higgsfield-v1.ts` (`workflows-higgsfield-v1`) | `/v1/workflows/media/higgsfield/providers`, `/v1/workflows/media/higgsfield/credits` | **MISSING** | gated-off | — | L5 |
| `workflows-media-account-v1.ts` (`workflows-media-account-v1`) | — (no own HTTP routes) | **MISSING** | announced | `teamapi/media_tail_caps.go` (sem generator fiado) | L5 |
| `workflows-media-catalog-v1.ts` (`workflows-media-catalog-v1`) | `/v1/workflows/media/catalog`, `/v1/workflows/media/price` | **MISSING** | gated-off | `teamapi/wf_media_caps.go` (seams nil; só media-v1 anuncia) | L5 |
| `workflows-media-clips-v1.ts` (`workflows-media-clips-v1`) | — (no own HTTP routes) | **MISSING** | announced | `teamapi/media_tail_caps.go` (sem generator fiado) | L5 |
| `workflows-media-service-account-v1.ts` (`workflows-media-service-account-v1`) | `/v1/workflows/media/service-accounts`, `/v1/workflows/media/service-credits` | **MISSING** | gated-off | — | L5 |
| `workflows-media-size-v1.ts` (`workflows-media-size-v1`) | — (no own HTTP routes) | **MISSING** | announced | `teamapi/media_tail_caps.go` (sem generator fiado) | L5 |
| `workflows-media-transparent-v1.ts` (`workflows-media-transparent-v1`) | — (no own HTTP routes) | **MISSING** | announced | `teamapi/media_tail_caps.go` (sem generator fiado) | L5 |
| `workflows-media-v1.ts` (`workflows-media-v1`) | `/v1/workflows/media/keep-picture` | **DONE** | gated-off | `teamapi/wf_media_routes.go` (daemon.go:538) | L5 |
| `workflows-pause-v1.ts` (`workflows-pause-v1`) | `/v1/workflows/pause` | **DONE** | gated-off | — | L5 |
| `workflows-portable-v1.ts` (`workflows-portable-v1`) | `/v1/workflows/export` | **DONE** | gated-off | `teamapi/workflow_producers_caps.go` (daemon.go:721; dump 249) | — |
| `workflows-step-settings-v1.ts` (`workflows-step-settings-v1`) | `/v1/workflows/step-settings` | **DONE** | gated-off | `teamapi/wf_misc_caps.go` (daemon.go:543) | L5 |
| `workflows-sunra-v1.ts` (`workflows-sunra-v1`) | `/v1/workflows/media/providers`, `/v1/workflows/media/credits` | **MISSING** | gated-off | — | L5 |
| `workflows-v1.ts` (`workflows-v1`) | `/v1/workflows/list`, `/v1/workflows/get`, `/v1/workflows/create`, `/v1/workflows/rename`, … (+14) | **DONE** | gated-off | — | L5 |

### crm/email — 3 modules (DONE 0 · PARTIAL 3 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `crm-v1.ts` (`crm-v1`) | `/v1/crm/overview`, `/v1/crm/customers`, `/v1/crm/payments`, `/v1/crm/activity`, … (+6) | **PARTIAL** | gated-off | `teamapi/crm_email_routes.go` (daemon.go:202; `crm-v1` não anunciada) | L5 |
| `email-drafts-v1.ts` (`email-drafts-v1`) | `/v1/email/save-draft`, `/v1/email/delete-draft` | **PARTIAL** | gated-off | `teamapi/crm_email.go:215` (daemon.go:202; não anunciada) | L5 |
| `email-v1.ts` (`email-v1`, `email-order-v1`, `email-suggest-v1`, `email-files-v1`, `email-sync-v1`, `email-templates-v1`, `email-signature-cards-v1`, `email-domain-rules-v1`, `email-multi-account-v1`) | `/v1/email/settings`, `/v1/email/set-settings`, `/v1/email/overview`, `/v1/email/detect`, … (+20) | **PARTIAL** | gated-off | `teamapi/crm_email_routes.go` (daemon.go:213; dump 249 announces 8/9 strings — only core `email-v1` withheld) | L5 |

### usage/credits — 9 modules (DONE 7 · PARTIAL 0 · MISSING 2 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-usage-limit-v1.ts` (`agent-usage-limit-v1`) | `/v1/agent-usage-limit/list`, `/v1/agent-usage-limit/switch` | **DONE** | announced | `teamapi/agent_admin_final_producers.go:1522` switcher producer (dump 249) | — |
| `context-usage-v1.ts` (`context-usage-v1`) | — (no own HTTP routes) | **MISSING** | announced | `teamapi/usage_ext.go:44` (projeção pura; ACP não reporta usage) | L5 |
| `media-approval-credits-v1.ts` (`media-approval-credits-v1`) | `/v1/admin/host/media-approval-credits`, `/v1/admin/host/media-approval-credits/update` | **DONE** | gated-off | — | L5 |
| `openbot-credits-events-v1.ts` (`openbot-credits-events-v1`) | — (no own HTTP routes) | **MISSING** | announced | — | L5 |
| `usage-credits-v1.ts` (`usage-credits-v1`) | `/v1/usage-credits/list` | **DONE** | announced | — | L5 |
| `usage-groups-v1.ts` (`usage-groups-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `usage-read-failed-reason-v1.ts` (`usage-read-failed-reason-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `usage-read-failed-v1.ts` (`usage-read-failed-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `usage-tertiary-v1.ts` (`usage-tertiary-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |

### push — 8 modules (DONE 5 · PARTIAL 3 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `live-activity-push-android-v1.ts` (`live-activity-push-android-v1`) | `/v1/live-activity/android-registration`, `/v1/live-activity/android-registration/remove` | **PARTIAL** | gated-off | `teamapi/live_activity_routes.go:68` routes wired via FinishedWiring (daemon.go:741); never announced by policy — no native producer (`teamapi/push_wire_attach.go:14`) | L6 |
| `live-activity-push-v1.ts` (`live-activity-push-v1`) | `/v1/live-activity/registration`, `/v1/live-activity/registration/remove` | **PARTIAL** | gated-off | `teamapi/live_activity_routes.go:68` routes wired via FinishedWiring (daemon.go:741); never announced by policy — no native producer (`teamapi/push_wire_attach.go:14`) | L6 |
| `notification-rules-v1.ts` (`notification-rules-v1`) | `/v1/notification-rules`, `/v1/notification-rules/defaults`, `/v1/notification-rules/exception`, `/v1/notification-rules/exception/remove` | **DONE** | gated-off | — | L6 |
| `push-notification-threads-v1.ts` (`push-notification-threads-v1`) | `/v1/push-notifications/threads` | **DONE** | announced | `teamapi/push_threads.go:41` | — |
| `push-notification-voice-call-v1.ts` (`push-notification-voice-call-v1`) | `/v1/push-notifications/voice-call` | **DONE** | announced | `teamapi/push_threads.go:43` | — |
| `push-notification-workflows-v1.ts` (`push-notification-workflows-v1`) | — (no own HTTP routes) | **PARTIAL** | gated-off | hook wired in `teamapi/finished_attach_wiring.go` (daemon.go:741, OnWorkflowFinished); capability only with a Ready hook behind a configured push service — out of the 249 dump | L6 |
| `push-notifications-android-v1.ts` (`push-notifications-android-v1`) | `/v1/push-notifications/android-registration`, `/v1/push-notifications/android-registration/remove` | **DONE** | announced | `teamapi/push_registration.go:49`, … | — |
| `push-notifications-v1.ts` (`push-notifications-v1`) | `/v1/push-notifications/registration`, `/v1/push-notifications/registration/remove` | **DONE** | announced | `teamapi/push_registration.go:45`, … | — |

### voice — 5 modules (DONE 3 · PARTIAL 2 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `agent-voices-v1.ts` (`agent-voices-v1`) | `/v1/agent-voices`, `/v1/agent-voices/set` | **DONE** | announced | — | L6 |
| `host-voice-model-v1.ts` (`host-voice-model-v1`) | `/v1/admin/host/voice-model`, `/v1/admin/host/voice-model/change` | **DONE** | announced | — | L6 |
| `live-voice-account-v1.ts` (`live-voice-account-v1`) | `/v1/admin/providers/accounts/live-voice`, `/v1/admin/providers/accounts/live-voice/update` | **PARTIAL** | gated-off | — | L6 (finish) |
| `live-voice-v1.ts` (`live-voice-v1`) | `/v1/live-voice/start`, `/v1/live-voice/stop` | **PARTIAL** | gated-off | — | L6 (finish) |
| `voice-transcription-v1.ts` (`voice-transcription-v1`) | `/v1/voice/transcribe` | **DONE** | announced | — | L6 |

### browser — 16 modules (DONE 9 · PARTIAL 2 · MISSING 1 · ELECTRON-ONLY 4)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `browser-egress-v1.ts` (`browser-egress-v1`) | — (no own HTTP routes) | **ELECTRON-ONLY** | gated-off | — | excluded |
| `browser-element-notes-v1.ts` (`browser-element-notes`) | `/v1/browser/element-notes`, `/v1/browser/element-notes/change`, `/v1/browser/element-notes/take` | **DONE** | announced | — | L6 |
| `browser-http-sign-in-v1.ts` (`browser-http-sign-in`) | `/v1/browser/http-sign-in`, `/v1/browser/http-sign-in/answer` | **DONE** | announced | — | L6 |
| `browser-navigation-v1.ts` (`browser-navigation`) | `/v1/browser/display`, `/v1/browser/load`, `/v1/browser/tabs` | **DONE** | announced | — | L6 |
| `browser-page-state-v1.ts` (`browser-page-state`) | `/v1/browser/page-state`, `/v1/browser/stop` | **DONE** | announced | — | L6 |
| `browser-permissions-v1.ts` (`browser-permissions`) | `/v1/browser/permissions`, `/v1/browser/permissions/answer` | **DONE** | announced | — | L6 |
| `browser-profiles-events-v1.ts` (`browser-profiles-events-v1`) | — (no own HTTP routes) | **ELECTRON-ONLY** | gated-off | — | excluded |
| `browser-profiles-v1.ts` (`browser-profiles-v1`) | `/v1/admin/browser-profiles`, `/v1/admin/browser-profiles/create`, `/v1/admin/browser-profiles/update`, `/v1/admin/browser-profiles/clear`, … (+4) | **ELECTRON-ONLY** | gated-off | — | excluded |
| `browser-proxies-v1.ts` (`browser-proxies-v1`) | `/v1/admin/browser-proxies`, `/v1/admin/browser-proxies/save`, `/v1/admin/browser-proxies/delete`, `/v1/admin/browser-profiles/proxy`, … (+1) | **ELECTRON-ONLY** | gated-off | — | excluded |
| `browser-secret-vault-v1.ts` (`browser-secret-vault-v1`) | `/v1/browser-secrets/respond-and-save` | **PARTIAL** | announced | — | L6 |
| `browser-sign-in-storage-v1.ts` (`browser-sign-in-storage-v1`) | `/v1/browser/sign-in/storage` | **DONE** | announced | — | L6 |
| `browser-sign-in-v1.ts` (`browser-sign-in`) | `/v1/browser/sign-in` | **DONE** | announced | — | L6 |
| `browser-teach-v1.ts` (`browser-teach-v1`) | `/v1/browser/teach/start`, `/v1/browser/teach/stop` | **DONE** | announced | — | L6 |
| `browser-user-control-v1.ts` (`browser-user-control`) | `/v1/browser/user-control`, `/v1/browser/user-control/take`, `/v1/browser/user-control/release` | **DONE** | announced | — | L6 |
| `browser-vault-skip-v1.ts` (`browser-vault-skip-v1`) | — (no own HTTP routes) | **MISSING** | announced | `teamapi/vault_skip_browsing.go:167` declared unannounced; no takeover producer (activation note in file:65-74) | L6 |
| `browser-view-v1.ts` (`browser-view`, `browser-view-frame-point`, `browser-view-clipboard`, `browser-view-cursor`, `browser-view-viewport`, `browser-view-frame-size`, `browser-view-context-menu`, `browser-view-page-copy-v1`, `browser-view-dialog-v1`) | `/v1/browser`, `/v1/browser/view/sessions`, `/v1/browser/view/sessions/{}/stream` | **PARTIAL** | announced | — | L6 |

### remote-screen — 1 modules (DONE 1 · PARTIAL 0 · MISSING 0 · ELECTRON-ONLY 0)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `remote-chat-content-v1.ts` (`remote-chat-content-v1`) | `/v1/host/remote-chat-content`, `/v1/admin/host/remote-chat-content/update` | **DONE** | gated-off | `teamapi/browser_tail_caps.go` (daemon.go:759) | L6 |

### misc (turns/context/webhooks) — 49 modules (DONE 36 · PARTIAL 1 · MISSING 9 · ELECTRON-ONLY 3)

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) | Lane |
|---|---|---|---|---|---|
| `acp-registry-v1.ts` (`acp-registry-v1`) | `/v1/admin/acp-registry/search`, `/v1/admin/acp-registry/installed`, `/v1/admin/acp-registry/status`, `/v1/admin/acp-registry/install`, … (+2) | **DONE** | gated-off | `teamapi/acp_registry.go` (daemon/admin.go:355 ACPRegistryWiring; dump 249) | — |
| `cache-expiry-compaction-v1.ts` (`cache-expiry-compaction-v1`) | `/v1/admin/host/cache-expiry-compaction`, `/v1/admin/host/cache-expiry-compaction/update` | **DONE** | gated-off | `teamapi/misc_admin_caps.go` (daemon/admin.go:302) | L5 |
| `client-browser-v1.ts` (`client-browser-v1`) | `/v1/client-browser/presence`, `/v1/client-browser/result` | **ELECTRON-ONLY** | gated-off | — | excluded |
| `context-compact-v1.ts` (`context-compact-v1`) | `/v1/agent-context/compact`, `/v1/agent-context/compact-task` | **DONE** | announced | `turns/context_final_wiring.go` ApplyToConvExtDeps (daemon.go:539; ContextSessionWiring; dump 249) | — |
| `context-compaction-sizes-v1.ts` (`context-compaction-sizes-v1`) | `/v1/admin/host/context-compaction-sizes`, `/v1/admin/host/context-compaction-sizes/update` | **DONE** | gated-off | `teamapi/misc_admin_caps.go` (daemon/admin.go:302) | L5 |
| `context-reset-v1.ts` (`context-reset-v1`) | `/v1/agent-context/clear` | **DONE** | announced | `turns/context_final_wiring.go` ApplyToConvExtDeps (daemon.go:539; ContextSessionWiring; dump 249) | — |
| `custom-agents-v1.ts` (`custom-agents-v1`) | `/v1/admin/custom-agents/list`, `/v1/admin/custom-agents/save`, `/v1/admin/custom-agents/delete` | **MISSING** | gated-off | `teamapi/misc_admin_caps.go` (gated 400 `customAgentsUnavailable`) | L5 |
| `events-v1.ts` (`events-v1`) | `/v1/admin/events/status`, `/v1/admin/events/routines/list`, `/v1/admin/events/routines/save`, `/v1/admin/events/routines/delete`, … (+3) | **DONE** | gated-off | — | L5 (finish) |
| `feedback-withdraw-v1.ts` (`feedback-withdraw-v1`) | `/v1/feedback/withdraw` | **DONE** | announced | feedback-final attach (daemon.go:872 WithFeedbackFinalCapabilities; dump 249) | — |
| `hermes-import-v1.ts` (`hermes-import-v1`) | `/v1/hermes-import/read`, `/v1/hermes-import/apply`, `/v1/hermes-import/discard` | **DONE** | announced | `extras/service.go:117` (dump 249) | — |
| `history-extent-v1.ts` (`history-extent-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 (finish) |
| `large-agent-lists-v1.ts` (`large-agent-lists-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `mac-apps-limit-v1.ts` (`mac-apps-limit-v1`) | — (no own HTTP routes) | **DONE** | announced | — | — |
| `media-approval-choice-v1.ts` (`media-approval-choice-v1`) | `/v1/agent-approvals/media/read`, `/v1/agent-approvals/media/respond`, `/v1/agent-approvals/media/hold`, `/v1/agent-approvals/media/muted`, … (+1) | **DONE** | announced | feedback-final media registry (daemon.go:859-872; dump 249) | — |
| `model-steering-v1.ts` (`model-steering-v1`) | `/v1/model-steering/list` | **MISSING** | gated-off | `teamapi/misc_admin_caps.go` (gated 400; seam SteeringModels ausente) | L5 |
| `model-switch-error-v1.ts` (`model-switch-error-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `model-visibility-kept-v1.ts` (`model-visibility-kept-v1`) | `/v1/model-visibility/kept` | **MISSING** | gated-off | — | L5 |
| `model-visibility-v1.ts` (`model-visibility-v1`) | `/v1/admin/host/model-visibility`, `/v1/admin/host/model-visibility/update`, `/v1/model-visibility/listing` | **MISSING** | gated-off | `teamapi/misc_admin_caps.go` (gated 400; seam Models ausente) | L5 |
| `near-payment-v1.ts` (`near-payment-v1`) | — (no own HTTP routes) | **MISSING** | announced | — | L5 |
| `near-wallet-v1.ts` (`near-wallet-v1`) | `/v1/admin/near-wallet/v1/status`, `/v1/admin/near-wallet/v1/create`, `/v1/admin/near-wallet/v1/set-budget`, `/v1/admin/near-wallet/v1/set-agents`, … (+12) | **MISSING** | gated-off | `teamapi/misc_admin_caps.go` (gated 400 `vaultUnsupported`; sem wallet) | L5 |
| `pending-approval-v1.ts` (`pending-approval-v1`) | `/v1/agent-approvals/read` | **DONE** | announced | — | L5 |
| `pending-prompts-v1.ts` (`pending-prompts-v1`) | `/v1/agent-prompts/list` | **DONE** | announced | — | L5 |
| `phone-feedback-v1.ts` (`phone-feedback-v1`) | `/v1/agent-approvals/send-phone-feedback` | **MISSING** | announced | — | L5 |
| `plugin-catalog-v1.ts` (`plugin-catalog-v1`) | — (no own HTTP routes) | **ELECTRON-ONLY** | gated-off | — | excluded |
| `prompt-cache-ttl-v1.ts` (`prompt-cache-ttl-v1`, `prompt-cache-ttl-pi-v1`) | `/v1/admin/host/prompt-cache-ttl`, `/v1/admin/host/prompt-cache-ttl/update` | **DONE** | gated-off | `teamapi/misc_admin_caps.go` (daemon/admin.go:302) | L5 |
| `prompt-detail-v1.ts` (`prompt-detail-v1`) | — (no own HTTP routes) | **DONE** | announced | `acp/prompts_final_pending.go` (daemon.go:815 WithPromptsFinalCapabilities, DetailProjector; dump 249) | — |
| `prompt-multi-select-v1.ts` (`prompt-multi-select-v1`) | — (no own HTTP routes) | **DONE** | announced | `acp/prompts_final_pending.go` (daemon.go:815 WithPromptsFinalCapabilities, MultiSelectProjector; dump 249) | — |
| `quiet-turn-v1.ts` (`quiet-turn-v1`) | — (no own HTTP routes) | **DONE** | announced | `remote/feedback_wire_quiet.go`, `teamapi/feedback_memories_quiet.go` (daemon/admin.go:308) | L5 (finish) |
| `reasoning-efforts-v1.ts` (`reasoning-efforts-v1`) | — (no own HTTP routes) | **DONE** | announced | `teamapi/context_prompts_caps.go` (daemon.go:810 LegacyReasoningProjector:true + WithReasoningApply:813; dump 249) | — |
| `setting-link-markers-v1.ts` (`setting-link-markers-v1`) | — (no own HTTP routes) | **MISSING** | announced | — | L5 |
| `shared-tables-v1.ts` (`shared-tables-v1`) | `/v1/admin/shared-tables/list`, `/v1/admin/shared-tables/delete` | **DONE** | gated-off | — | L5 |
| `side-question-v1.ts` (`side-question-v1`, `side-question-threads-v1`) | `/v1/side-questions/ask` | **DONE** | announced | — | L5 |
| `subagents-v1.ts` (`subagents-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `sync-v1.ts` (`sync-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `ui-block-auto-answer-v1.ts` (`ui-block-auto-answer-v1`) | — (no own HTTP routes) | **DONE** | announced | UiBlockFinalWiring.Attach (daemon.go:698-701; `mcp/uiblock_final_token.go`; dump 249) | — |
| `ui-block-health-v1.ts` (`ui-block-health-v1`) | — (no own HTTP routes) | **DONE** | announced | UiBlockFinalWiring.Attach (daemon.go:698-701; `mcp/uiblock_final_token.go`; dump 249) | — |
| `ui-block-location-v1.ts` (`ui-block-location-v1`) | — (no own HTTP routes) | **DONE** | announced | UiBlockFinalWiring.Attach (daemon.go:698-701; `mcp/uiblock_final_token.go`; dump 249) | — |
| `ui-block-preview-edit-v1.ts` (`ui-block-preview-edit-v1`) | — (no own HTTP routes) | **DONE** | announced | UiBlockFinalWiring.Attach (daemon.go:698-701; `mcp/uiblock_final_token.go`; dump 249) | — |
| `ui-block-vault-v1.ts` (`ui-block-vault-v1`) | — (no own HTTP routes) | **DONE** | announced | UiBlockFinalWiring.Attach (daemon.go:698-701; `mcp/uiblock_final_token.go`; dump 249) | — |
| `ui-blocks-v1.ts` (`ui-blocks-v1`) | — (no own HTTP routes) | **DONE** | announced | — | L5 |
| `user-answer-turn-v1.ts` (`user-answer-turn-v1`) | — (no own HTTP routes) | **DONE** | announced | `teamapi/context_prompts_caps.go` (daemon.go:606) | L5 |
| `video-generation-v1.ts` (`video-generation-v1`) | — (no own HTTP routes) | **MISSING** | announced | — | L5 |
| `watch-relay-v1.ts` (`watch-relay-v1`) | `/v1/watch/setup` | **ELECTRON-ONLY** | gated-off | — | excluded |
| `webhook-agent-secret-v1.ts` (`webhook-agent-secret-v1`) | `/v1/admin/events/routines/give-secret-to-agent` | **PARTIAL** | gated-off | `teamapi/webhooks.go:117` (daemon.go:883; não anunciada) | L5 |
| `webhook-domain-v1.ts` (`webhook-domain-v1`) | `/v1/admin/events/webhook-domain`, `/v1/admin/events/webhook-domain/update` | **DONE** | gated-off | `teamapi/webhooks.go`, `teamapi/webhooks_misc_caps.go` (daemon.go:883) | L5 |
| `webhook-sender-secret-v1.ts` (`webhook-sender-secret-v1`) | `/v1/admin/events/routines/set-secret` | **DONE** | gated-off | `teamapi/webhooks.go`, `teamapi/webhooks_misc_caps.go` (daemon.go:883) | L5 |
| `webhook-tests-v1.ts` (`webhook-tests-v1`) | `/v1/admin/webhook-tests/send` | **DONE** | gated-off | `teamapi/webhooks.go`, `teamapi/webhooks_misc_caps.go` (daemon.go:883) | L5 |
| `workspace-directory-v1.ts` (`workspace-directory-v1`) | `/v1/workspace-directory` | **DONE** | announced | — | L5 |
| `workspace-only-process-limit-v1.ts` (`workspace-only-process-limit-v1`) | — (no own HTTP routes) | **DONE** | announced | — | — |

## 7. ELECTRON-ONLY — itemized exclusions (7 of the 294)

Excluded from the denominator. Each row: why no headless producer exists, and the Bun-headless fact that proves it.

| Codec module | Why Electron-only | Bun headless fact |
|---|---|---|
| `browser-profiles-v1.ts` | Chromium profile management (create/switch/delete browser profiles) — facility of the Electron-embedded Chromium. | Capability gated on `browserProfiles` option (`team-api-server.ts` switch, browserProfiles cases), which headless `main.ts` never passes; no handler registered headless. |
| `browser-profiles-events-v1.ts` | Profile-change events of the same Chromium facility. | Same `browserProfiles` gate; absent headless. |
| `browser-proxies-v1.ts` | Per-profile Chromium proxy configuration. | Same `browserProfiles` gate; absent headless. |
| `browser-egress-v1.ts` | Browser network-egress control of the embedded Chromium. | Same `browserProfiles` gate; absent headless. |
| `client-browser-v1.ts` | Asserts a browser facility on the *client* (the capability describes the client-side browser surface, a renderer/client IPC fact), not a host-producible service. | Gated on `clientBrowser` option; headless passes none and cannot produce the client's facility. |
| `watch-relay-v1.ts` | Companion-watch relay registration bound to the desktop host app's device pairing (judgment call — see §12). | Gated on `watchRelay?.available() === true`; no watch relay in the headless host. |
| `plugin-catalog-v1.ts` | Catalog of Electron desktop plugins loaded by the desktop app (judgment call — see §12). | Gated on `pluginCatalogLoaded?.() === true`; false in headless. |

Baseline (outside the 294, same treatment): `remote-desktop-setup-v1` and the base remote-desktop/remote-stream routes — Sunshine (KMS/X11/Wayland capture) vendored by the desktop app; Bun headless gates them on the `remoteScreen` option (`checkSetup`/`test`), which it never passes. Screen *streaming* to the phone is a desktop facility; it is not counted as Go-missing anywhere in this inventory.

Explicitly **not** Electron-only (common misclassifications): all other `browser-*` codecs — Bun headless registers `HeadlessBrowserHost` (`main.ts:646`) with honest-empty queries and refusing actions, so they are server-mode scope (Go: MISSING, §6 browser area). `computer-activity-v1` (announced in Bun headless via push options), `browser-secret-vault-v1`/`browser-vault-skip-v1` (vault-backed; Bun headless passes `vault`), and `live-voice-*` (owner-declined producer, §12) likewise stay in the denominator.

## 8. Addendum — 14 versioned modules outside the 294

These `-v2`…`-v8` modules export capabilities the 294 ruler does not count. They are listed so their status is not lost; they are **not** in either total above.

| Codec module (capability) | Routes | Go | Bun headless | Evidence (Go) |
|---|---|---|---|---|
| `agent-import-v2.ts` (`agent-import-v2`) | `/v1/agent-import/v2/open`, `/v1/agent-import/v2/chunk`, `/v1/agent-import/v2/stage` | **DONE** | announced | `teamapi/agent_tail_caps.go` spool v2 + extras apply (announced in the 249 dump) |
| `channel-task-waits-v2.ts` (`channel-task-waits-v2`) | — | **DONE** | announced | `teamapi/chan_ext.go` |
| `provider-account-relay-v2.ts` (`provider-account-relay-v2`) | `/v1/admin/sign-in-relay/provider-account/v2/start` | **MISSING** | gated-off | — |
| `provider-many-accounts-v2.ts` (`provider-many-accounts-v2`) | — | **DONE** | announced | marker announced in the 249 dump (`teamapi` provider markers, daemon.go:845 WithProviderMarkers) |
| `provider-sign-in-relay-v2.ts` (`provider-sign-in-relay-v2`) | `/v1/admin/sign-in-relay/provider/v2/start` | **MISSING** | gated-off | — |
| `providers-v2.ts` (`providers-v2`) | `/v1/admin/providers/v2/runtimes/status`, `/v1/admin/providers/v2/runtimes/download`, `/v1/admin/providers/v2/runtimes/cancel`, `/v1/admin/providers/v2/runtimes/check-updates` | **MISSING** | gated-off | — |
| `providers-v3.ts` (`providers-v3`) | `/v1/admin/providers/v3/code-login/start`, `/v1/admin/providers/v3/code-login/submit`, `/v1/admin/providers/v3/code-login/cancel` | **MISSING** | mixed | — |
| `providers-v4.ts` (`providers-v4`) | `/v1/admin/providers/v4/code-login/start`, `/v1/admin/providers/v4/code-login/submit`, `/v1/admin/providers/v4/code-login/cancel`, `/v1/admin/providers/v4/runtimes/status`, … (+3) | **MISSING** | gated-off | — |
| `providers-v5.ts` (`providers-v5`) | `/v1/admin/providers/v5/api-key/state`, `/v1/admin/providers/v5/api-key/set`, `/v1/admin/providers/v5/api-key/clear`, `/v1/admin/providers/v5/code-login/start`, … (+6) | **MISSING** | gated-off | — |
| `providers-v8.ts` (`providers-v8`) | `/v1/admin/providers/v8/api-key/state`, `/v1/admin/providers/v8/api-key/set`, `/v1/admin/providers/v8/api-key/clear`, `/v1/admin/providers/v8/code-login/start`, … (+6) | **MISSING** | gated-off | — |
| `vault-v2.ts` (`vault-v2`) | `/v1/admin/vault/v2/list`, `/v1/admin/vault/v2/save`, `/v1/admin/vault/v2/delete`, `/v1/admin/vault/v2/reveal`, … (+1) | **DONE** | announced | teamapi/admin.go:640 (vault loop) |
| `vault-v3.ts` (`vault-v3`) | `/v1/admin/vault/v3/list`, `/v1/admin/vault/v3/save`, `/v1/admin/vault/v3/delete`, `/v1/admin/vault/v3/reveal`, … (+2) | **DONE** | announced | teamapi/admin.go:640 (vault loop) |
| `vault-v4.ts` (`vault-v4`) | `/v1/admin/vault/v4/list`, `/v1/admin/vault/v4/save`, `/v1/admin/vault/v4/delete`, `/v1/admin/vault/v4/reveal`, … (+2) | **DONE** | announced | teamapi/admin.go:640 (vault loop) |
| `workflows-media-catalog-v2.ts` (`workflows-media-catalog-v2`) | `/v1/workflows/media/v2/catalog`, `/v1/workflows/media/v2/price` | **MISSING** | gated-off | — |

Note: `vault-v2/v3/v4` are DONE in Go and announced — the 294-denominator DONE count (29) understates Go's vault surface by these three. `agent-import-v2` paths overlap the v1 import surface Go serves via extras; classified by served-path overlap in the table. Final update (2026-12-09, 249 gate dump): `agent-import-v2` is DONE — spool routes (`agent_tail_caps.go`) plus the extras apply path, announced in the dump. `provider-many-accounts-v2` likewise flipped MISSING→DONE as an announced marker (WithProviderMarkers, daemon.go:845). Remaining §8 gaps: provider sign-in relay v2, providers-v2/v3/v4/v5/v8 runtime/code-login surfaces, workflows-media-catalog-v2.

## 9. Baseline routes outside the 294 (grouped)

The base protocol surface has no capability module of its own: `v1.ts` HTTP contracts (~68 named routes), `TEAM_API_ROUTES` (`packages/contracts/src/team-api-routes.ts`), and the side-route families (`channels-v1.ts`, `mcp-v1.ts`, `storage-v1.ts`, attachment preview, turn retry). Grouped here; statuses use the same definitions.

Wave-4 note (2026-12-09): several grouped rows below predate wave 2–4 wiring (browser honest-empty surface, MCP gated routes, analytics ext and routine markers now exist — the per-module rows in §6 are authoritative; this section was not re-audited row by row in this pass).

| Baseline group | Go | Bun headless | Evidence / note |
|---|---|---|---|
| Agents list/read (`GET /v1/agents`, `/{id}`) | **DONE** | announced (baseline) | `teamapi/tasks.go:151-152`. The `/{id}` read is a host convenience (app reads via list in Bun/Rust). |
| Conversation page (`GET /v1/agents/{id}/conversation-page`) | **DONE** | announced | `teamapi/tasks.go:153` + `pages.go` (contract codec in `agent-thread-pages-v1`, §6 DONE). |
| Conversation snapshot (`GET …/conversation`) | **PARTIAL** | announced | Go serves the page route; the full-snapshot GET is not registered as its own route. |
| Messages + interrupt (host-defined REF routes, no capability) | **DONE** | announced via baseline/agent routes | `teamapi/turns.go` attach (cases at `turns.go:124-127`); `/messages` consumes attachment drafts, `/interrupt` cancels. |
| Queue baseline (snapshot/cancel/steer/update/reorder v1 contracts) | **PARTIAL** | announced | Go serves the `agent-thread-queue-v1` POST surface (§6 DONE: list/reorder/update) + `queue-edit-v1`; the v1-contract GET snapshot and cancel/steer shapes are not registered. |
| Reactions (`POST …/reaction`) | **MISSING** | announced | No reaction route in Go teamapi. |
| Memories baseline (`GET/POST/PATCH /v1/memories`) | **MISSING** | announced | No memories routes in Go (see §6 memories area). |
| Recurring routines REST (list/create/update/delete/runs) | **PARTIAL** | announced | Only `…/routines/{id}/test` is attached (`teamapi/routines.go:31`, DONE); the other five declared routes answer honest 400. `routines-once-v1` is DONE (§6). |
| Agent status / models / usage | **PARTIAL** | announced | Models surface via control socket `/v1/models` + session-settings; no teamapi status/usage routes. |
| Sidebar layout baseline | **DONE** | announced | `GET /v1/sidebar-folders` + actions via extras (`extras/service.go:105-106`); bridge REF `POST /v1/sidebar-folders` reads the same layout (`remote/sidebar.go`). |
| Attachments upload/download (bridge REF) | **DONE** | announced | `remote/rpc.go` REF: staged upload 201, download stream on the files channel. Preview route is MISSING (§6). |
| Compatibility | **DONE** | announced | `Router.Compatibility()` (`teamapi/teamapi.go:402`) served as bridge REF. |
| Browser tabs/control baseline (`/v1/browser/*` base routes) | **MISSING** | honest-empty/refusing (HeadlessBrowserHost) | Bun headless registers the host (`main.ts:646`); Go has no browser routes. Server-mode scope per §3 — the empty-list behavior is the parity target. |
| Identity / me / team presence / members / invites / direct messages | **MISSING** | announced (teamStore) | Go has no team-store-backed routes. Server-mode scope (Bun headless serves them from its team store); single-owner device makes this low-impact today. |
| Analytics (`GET /v1/analytics`, `host-analytics-v1`/`analytics-v1` infra files) | **MISSING** | gated | No analytics route in Go. |
| Channel routes (`channels-v1.ts` CHANNEL_ROUTES + side transformers) | **MISSING** | announced (channels option passed headless) | No channel routes in Go teamapi (§6 channels area). |
| MCP servers (`mcp-v1.ts` base routes + sign-in list) | **MISSING** | gated-off (mcpServers absent headless) | Go has an MCP bridge for the agent (`internal/mcp`, daemon-wired) but no teamapi MCP routes. |
| Storage base routes (`storage-v1.ts`) | **MISSING** | gated-off (storage absent headless) | §6 storage area. |
| Remote desktop / remote-stream (base routes) | **ELECTRON-ONLY** | gated-off (`remoteScreen` absent) | Sunshine facility; see §7. Excluded, not missing. |
| Baseline capability markers (`local-providers*`, `open-providers-v1`, `file-request-id-v1`) | **PARTIAL** | announced (default-true in switch) | Go announces `capability-baseline-v1` + `long-capability-lists-v1` and lists `mac-apps-limit-v1`/`workspace-only-process-limit-v1` absent; the provider markers are not announced (opencode-only host). |

## 10. Top gaps after the wave-8 dump (MISSING 44 · PARTIAL 51)

Ordered by app-visible impact; §6 is authoritative per module. Statuses measured against the 253 `gate_verify` dump (§4, superseding the 250 gate-wave7c dump); "producer-ready" means handlers/store/tests exist in-tree but the daemon does not call the attach yet, so the row stays MISSING until wiring plus a fresh dump.

1. **Workflow media satellites (11 MISSING in §6, plus `workflows-media-catalog-v2` in §8).** Media catalog/clips/size/transparent/account/service-account, credit-media (+unavailable), sunra, higgsfield: no media generator/registry producer exists — the `wf_media` seams stay nil (only `workflows-media-v1` keep-picture announces) and `media_tail` declares without announcing. `storage-workflow-files-v1` likewise has no producer, and `workflow-presence-v1` still lacks its bridge hook. Closed this wave: chats/github/portable (producers wired, DONE).

2. **Host destructive/lifecycle (owner decision).** MISSING: `host-restart-v1`, `host-update-v1` (+early-access), `host-release-v1`, `owner-transfer-v1`, `host-member-update-v1`, `server-audit-v1`, `server-safe-mode-v1`, `hosted-sites-v1`. Hosted-sites is producer-blocked, not decision-blocked: routes + seam exist (`hosted_sites_caps.go`) but the Go CentralAuth client has no authorized sites method. Instance transfer stays PARTIAL (safe halves served; apply awaits the owner). `host-key-rotation-v1` PARTIAL (status/prepare/validate only).

3. **Providers under the opencode-only lock (2 DONE · 22 PARTIAL · 6 MISSING; §8 providers-v2/v3/v4/v5/v8 still MISSING).** Gated honest shapes by design (no account surfaces in this host). MCP closed this wave (4/4 DONE: persistent producers + OAuth attach via `WithMCPSigninOAuth`). `agent-publish-v1` stays PARTIAL in agents: the extras Publisher seam is absent and the capability is out of the dump.

4. **Chat/context residuals.** Closed this wave: `chat-history-v1`, `message-client-id-v1`, `context-compact-v1`, `context-reset-v1`, `prompt-detail-v1`, `prompt-multi-select-v1`, `reasoning-efforts-v1` (ContextSessionWiring live ACP sessions + prompts-final projectors + legacy reasoning projector, all wired in the daemon). Still open: `conversation-delta-item-type-v1` MISSING (emitter + projector ready and tested; activation is the Lote C turns streaming source carrying messageId/createdAt/itemType/revision — announcing before that would invent message identity), `context-usage-v1` MISSING (ACP sessions report no token usage to project).

5. **CRM/email core strings (PARTIAL ×3 modules).** The 250 dump announces 8 of the 9 `email-v1` module strings (order, suggest, files, sync, templates, signature-cards, domain-rules, multi-account — IMAP/SMTP producers wired, folder cache + files service attached). Withheld behind producer attestations in `crm_email_wire_caps.go`: `crm-v1` (no Stripe source producer), core `email-v1`, and `email-drafts-v1`. The 2 `email_wire` IMAP tests that kept the wave-4 gate red are green in this gate.

6. **Routines served-unannounced (PARTIAL ×3).** `routine-flows-v1`/`routine-recovery-v1`/`routine-results-v1` are DONE via `RoutinesRestWiring.Attach` (daemon.go:1029). Still gated at announcement: `routine-flow-stop-v1` (route `routines_rest_caps.go:155` serves; needs the Stopper seam), `routine-run-command-v1` (route `:163` serves; needs AutomationRoot+AutomationServer), `routine-results-whatsapp-v1` (declared, never announced by that attach; projection rides the DONE results routes).

7. **Push live-activity by policy (PARTIAL ×3).** Registration routes are wired and persist (`WithLiveActivityCapabilities` via FinishedWiring, daemon.go:741), but `live-activity-push-v1`/`live-activity-push-android-v1` are never announced by policy (`push_wire_attach.go:14`): the native producer (Dynamic Island coordinator + relay sender) does not exist in this host and Bun headless likewise announces neither. `push-notification-workflows-v1` announces only with a Ready workflow-finished hook behind a configured push service — out of this dump.

8. **Agent-event and browser-vault tails.** `agent-error-link-v1` MISSING: the ACP tracker is wired (`agent-activity` announced) but this cap gates on `ErrorLinkSource`, a dep nobody supplies (Codex-only). Closed in wave-8: `agent-background-work-v1`/`agent-plan-steps-v1`/`agent-runtime-snapshots` are announced via the agent-events apply wiring (SnapshotSink/BackgroundFeed/PlanFeed now supplied, §6 post-250 note). `agent-analytics`/`host-analytics` gated on the v15 schema under dump conditions. `browser-secret-vault-v1` PARTIAL (no pending-secret registry seam); `browser-vault-skip-v1` MISSING (projection ready and declared unannounced; activation needs the takeover producer, `vault_skip_browsing.go:65-74`).

9. **Misc producer-blocked markers (MISSING).** `custom-agents-v1`, `near-wallet-v1`, `model-visibility-v1` (+`model-visibility-kept-v1`), `model-steering-v1` (misc-admin gated 400s; Models catalog / SteeringModels / wallet seams absent), `near-payment-v1`, `setting-link-markers-v1`, `video-generation-v1`, `phone-feedback-v1` (no feedback sender), `hosted-site-event-markers`, `agent-thread-requests-v1` (no served route in the daemon), `agent-folders-v1`/`channel-folders-v1` (Bun-gated-off cluster, still unserved in Go). Closed post-close: `queue-hold-v1` module (provider-restart producer wired, DONE per §6 note); residual sibling `queue-hold-sign-in-v1` still unannounced (no ACP auth signal) and in the p10 missing-20 list.

10. **Overrides PARTIAL mantidos.** `connectors-v1` and `whatsapp-connector-v1`: announced, routes and ingress/engine wired, on-device link/transport smoke still pending. `browser-view-v1`: all 9 strings announced; stream producer answers unavailable. Live-voice pair: declared honest-400, parity with Bun headless (producer owner-declined).

11. **Served-unannounced PARTIALs restantes.** `agent-install-v1`/`agent-update-v1`/`agent-model-inputs-v1` (extras seams), `webhook-agent-secret-v1`, host gated shapes (`host-appearance-v1`, `host-signal-home-v1`, `host-key-rotation-v1`, `focus-use-v1`, `host-admin-v1`), instance-transfer trio (apply awaits the owner), `agent-memory-source-v1`, `browser-secret-vault-v1` (item 8).

12. **Fechamento — riscos honestos.** (a) Event/marker capabilities announced without on-device smoke: `agent-create-operation-v1`/`agent-welcome-v1`/`queue-welcome-v1` and the chat-history family (live ACP sessions wired via ContextSessionWiring, long-session behavior unproven on device). (b) Duplicate attaches in the dump log (`agent-welcome-v1`/`queue-welcome-v1` announced by both the create wiring and queue-lifecycle-final; announcement is idempotent, dedup recommended before the wave commit). (c) The dump was taken from the working tree at 15:58 -03:00 (gate-wave7c) with the gate green, superseding the 15:56/249 snapshot taken during the `57e9dcc` pass — counts can drift on later tree changes until the next dump. Superseded for current counts by the 16:00/253 wave-8 snapshot (§4 caveat — WIP tree, orchestrator gate re-run pre-commit). (d) Ruler delta, stated once: a purely mechanical announced∩dump recount (no §3 served-but-unannounced reclassification) yielded DONE 189 · PARTIAL 45 · MISSING 53 at the 249 dump; the 6-module delta is items 6–7 above, each evidenced file:line in §6. Post-close (250 dump), `queue-hold-v1` is additionally classified DONE per coordinator brief although sibling `queue-hold-sign-in-v1` remains missing (§6 post-249 note) — under the strict §3 sibling rule that one module would read PARTIAL (DONE 189 · PARTIAL 52 · MISSING 46 at 250; at 253 the same strict reading would be DONE 191 · PARTIAL 52 · MISSING 44).

## 11. Suggested lane order

> Historical plan from the original read-only audit. Most L1–L6 items are now served; §6 is the current status and §10 lists what remains.

Final update (2026-12-09, waves 6/7 close + post-close queue-hold attach + wave-8 agent-events wiring — gate `--full` green, 253 dump `gate_verify`, §4; superseding the 250 gate-wave7c dump): the wave-4 wiring queue is done — `routines_rest` (flows/recovery/results DONE; stop/run-command/results-whatsapp served-unannounced), `live_activity` routes (announcement policy-gated, §10 item 7), `acp_registry`, channel-picture REF dispatch, `email_imap` sync/files/suggest, `workflow_producers` (github/portable/chats), `skills_tail`, feedback-final, prompts-final, ContextSessionWiring (chat-history/compact/reset), UiBlockFinalWiring attach (5 facets), whatsapp-working producer, MCP producers + OAuth attach (mcp 4/4 DONE), marketplace account attach (import/hermes DONE), memory-changes writer, reasoning projector flip, queue-hold provider attach (provider-restart arm DONE; sign-in sibling residual — §6 note). Remaining work is producer-shaped, not wiring-shaped (§10 order): media generator/registry (workflow media ×11), CentralAuth sites method (hosted-sites), NEAR wallet service, Models/SteeringModels catalogs, Stopper/Automation seams, native live-activity producer, pending-secret/takeover registry (browser vault), turns streaming source (conversation-delta Lote C), error-link source, phone-feedback sender, ACP sign-in auth signal (`queue-hold-sign-in-v1`). Wave-8 update: agent-events apply wiring landed (`agent-background-work-v1`/`agent-plan-steps-v1`/`agent-runtime-snapshots` announced, §6 post-250 note). DONE promotions require membership in a green-gate dump (§4 caveat); the waves 6/7 tree was committed as `57e9dcc` during the 249 pass, the 250 dump was taken post-commit (gate-wave7c, gate green at measurement time), and the 253 dump was taken over the wave-8 WIP tree (`gate_verify` caveat, §4 — orchestrator gate re-run pre-commit pending); this §11 update follows all three.

- **L1 — Agent surface correctness** (decision order item 1: the 13 agent-surface audit bugs first, then width): memories cluster, instructions, folders, limits (task/usage/memory), host-settings, backup-models(+effort), speed/fast-mode, notification-levels, colors, new-chat, access, defaults. Finish the PARTIALs here: `agent-publish-v1`, `agent-install-v1`, `agent-import-v1`, `hermes-import-v1` (announce-or-gate ruling per marketplace producer).

- **L2 — Chat core completion**: recurring routines REST (5 nil routes), baseline snapshot/reaction routes, channels (9 modules + base routes), conversation extensions (`conversation-unread-from-v1`, `agent-thread-naming-v1`, `agent-welcome-v1`, message delete), `agent-thread-files-v1`, turn-retry, waits/requests/replies/branches/archived threads, pending-approval/prompts + prompt/approval response routes and their events.

- **L3 — Host/admin + storage/files**: `host-admin-v1` and `host-*` (timezone, personality, appearance, turn-limits(+events), agent-limit, key-rotation, restart, release/update(+early-access), signal-home, voice-model), `local-servers-v1`, `hosted-sites-v1`, `machine-resources-v1`, `background-processes-v1`, storage disk/user-files/channel, attachment preview/thumbhash/dimensions/ranges, instance transfer, `vault-import-v1`, `vault-member-save-v1`.

- **L4 — Providers/MCP/skills completion**: `acp-registry-v1`, provider accounts/keys/models/pools/relays/sign-ins (honest opencode-only gates first — §12), `mcp-v1` base + access/sign-in/many-servers, `custom-agents-v1`/`custom-provider-*` honest shapes. Skills are DONE; `skill-problems`/`skills-events` stay announced only while their producers (list field, changed event) remain wired.

- **L5 — Long tail**: workflows (22) + workflow files, CRM/email (9 capability strings in 2 modules + drafts), usage/credits (9), `sync-v1`, `shared-tables-v1`, webhooks (4), `ui-blocks*` family (needs ACP tool-call producer), `subagents-v1`, `side-question*`, `queue-hold*` (needs provider-restart producer — do not announce without it), `attention-queue-v1`, `notification-rules-v1`, `owner-transfer-v1`, rating/feedback surfaces.

- **L6 — Browser/voice/push/connectors completion**: browser honest-empty queries first (tabs/control/display/page-state — parity with `HeadlessBrowserHost`), then refusing actions (`browser-view-v1` sub-capabilities, navigation, user-control, teach, sign-in); voice transcription route + agent voices; WhatsApp linking runtime; Slack/Discord ingress drivers; push works — finish `push-notification-workflows-v1` with L5.

## 12. Unknowns and judgment calls

> The bullets below are the original audit's judgment calls. Re-audit deltas (2026-12-09): `events-v1` is now DONE (all route producers present); `attachment-preview-v1` is DONE via the remote REF dispatch (`remote/bridge_binary.go:172`); `agent-turn-retry-v1` is PARTIAL (served, unannounced); `quiet-turn-v1` stays PARTIAL (event producer exists, capability deliberately unannounced); `connectors-v1`/`whatsapp-connector-v1` stay PARTIAL pending transport/smoke.

- **Bun announced count.** The brief's "82 announced on device" does not reconcile with the Bun switch code (≈193–194 protocol ≥ 7 by the method in §4). 82 matches the archived Rust host's manifest (`src/rpc.rs` capability array; OpenBot-Server `AGENTS.md`). Either the device figure was measured on a protocol < 7 negotiation, or it conflates hosts. Not re-measured here (read-only lane, no device). The Bun column in §6 follows the code.

- **Go ahead of Bun headless (parity direction).** The `agentTasks`-gated cluster (`agent-tasks-v1`, `agent-thread-queue-v1`, `agent-queue-task-v1`, `agent-thread-requests-v1`, all `agent-thread-*` files) is gated-off in Bun headless (no `agentTasks` option passed at `main.ts:1088`; routes 400 `threadRemoteUnsupported`) yet DONE in Go. Likewise `agent-hidden-v1` (Bun gate `hiddenAgents` absent), `agent-session-settings-v1` and `agent-active-queues-v1` read gated-off in the switch evaluation while Go serves+announces them. "Parity" here means Go ≥ Bun headless; closing these in Bun is not a Go task.

- **Methods are not in the contract registry.** `*_CODECS` maps are path-keyed; GET/POST/PATCH/DELETE per path above comes from the Go/Bun registrations where they exist, and is unspecified where neither host serves the path. A future guard should pin methods from `TEAM_API_ROUTES` + route modules.

- **89 no-CODECS modules.** Classified by producer presence, not by routes: side-projection modules (`channel-*` transformers, `mcp-many-servers-v1`, `provider-many-accounts-v1`, `agent-task-ui-blocks-v1`, `history-extent-v1`, …) are MISSING because their base surfaces (channels/MCP) are absent in Go; event-only modules with live Go producers (`skills-events-v1` via `daemon/admin.go:73`, `skill-problems-v1` via the admin list) are DONE; `quiet-turn-v1` is PARTIAL (quiet flag exists on turn events, no dedicated producer audit); `events-v1` is PARTIAL (bridge event transport exists, most event producers do not). Two assoc-path extraction traps were caught and overridden by hand: `attachment-preview-v1` (regex route `/v1/attachments/{id}/preview`) and `agent-turn-retry-v1` (`/v1/agents/{id}/retry-turn[/model]`) — both MISSING, no Go route.

- **Electron-only judgment calls.** `watch-relay-v1` and `plugin-catalog-v1` are the two closest calls: both are gated in Bun by dynamic availability functions (`watchRelay?.available()`, `pluginCatalogLoaded?.()`) with no headless option. They are classified ELECTRON-ONLY because their producers are desktop-app registrations (watch companion pairing, Electron plugin host). If the orchestrator prefers, both can move to the denominator as MISSING without changing any other count (denominator 287 → 289). `client-browser-v1` is a client-facility marker (`clientBrowser` option) — excluded for the same reason.

- **Providers vs the opencode-only lock.** Locked decision #2 (only `opencode` provider, no provider accounts in the app) conflicts with serving `provider-account-*`/sign-in codecs as real surfaces. The 2026-12-09 decision revokes the Rust-era cut for "providers/MCP/skills admin", so this inventory keeps them in the denominator as MISSING (§6 providers/mcp). The honest first step per L4 is gated shapes (opencode-only account surface), not 30 real provider implementations; the exact gate shape needs an orchestrator ruling.

- **Live voice is PARTIAL, not MISSING.** `live-voice-v1`/`live-voice-account-v1`: routes declared honest-400 unannounced in Go, bit-identical in shape to Bun headless with `OPENBOT_HEADLESS_LIVE_VOICE` off (the on-device default). The producer is owner-declined (ChatGPT Go lacks Codex realtime entitlement, decision `84d22ff`, Server #23 closed) in both hosts. Counted PARTIAL (parity achieved, producer declined) rather than DONE because nothing is announced.

- **Unit deltas, stated once**: 294 modules = 316 capability strings = 551 codec paths (205 modules) ; all-module universe 316 files = 353 capability strings ; `TEAM_CAPABILITY_REGISTRY` 374 strings (adds ipc-defined capabilities outside `team-protocol/` and registry literals). Any future "% of 294" progress metric should use the module count from §6, not registry strings.

- **Wave-4 measurement caveat (2026-12-09).** The 193 dump (15:13 -03:00, superseding a 190 snapshot from 15:11 as attaches landed) was taken from a tree that compiles with gofmt/vet clean but with the full gate red on 2 `email_wire` tests (IMAP-client lane in flight); other lanes were editing the tree concurrently, so announced counts can drift by a few until the wave lands and the gate is green end-to-end. DONE promotions in §6 require membership in that dump — announcement flips landed after it read as PARTIAL until the next dump.

- **Not enumerated per-route**: baseline appendix (§9) groups the ~68 v1-contract routes and side-route families instead of 1:1 rows; `fixtures/` under `team-protocol/` and protocol versions 2–10 adapters are out of scope (the Go host speaks protocol 9–10 compatibility with the v1-shaped current surface, per `teamapi/teamapi.go:402`).

