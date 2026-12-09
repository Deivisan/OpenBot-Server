---
lane: providers_partial
status: in_progress
model: muse-ember-1.1-free
session: ses_da3fab0b6ffeHZOWkmGVKu4oba
host: pc
updated: 2026-12-09T15:16:39-03:00
---

# Lane providers_partial — audit of 22 providers PARTIAL + 3 MCP PARTIAL

## Start (2026-12-09)

- Host: PC (`deivihome`, x86_64, 16 cores, 30 GiB) at the PC worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
  Note: `/sys/class/thermal` exists on this PC too, so the brief's
  `test -d /sys/class/thermal -> phone` heuristic would misfire; the
  explicit brief host (PC) + 16 cores win. Compile/test locally allowed.
- Read: `AGENTS.md`, `docs/go-parity-inventory.md` §providers (30 modules:
  DONE 2 · PARTIAL 22 · MISSING 6) and §mcp (4 modules: DONE 1 · PARTIAL 3),
  `go/internal/teamapi/providers_gated.go`, `providers_tail_caps.go`,
  `mcp_admin.go`, `mcp_tail_caps.go`, `go/internal/daemon/daemon.go`
  wiring (lines 714-720) and `daemon/admin.go` (no provider/MCP matches).
  Skills loaded: `golang-how-to`, `golang-testing`, `golang-safety`.
- Scope: ONLY new files `go/internal/teamapi/providers_partial_*.go`.
  No edits to `providers_gated.go`, `mcp_admin.go`, `teamapi.go`,
  `daemon/*.go`, `go.mod`. No fabricated producer.

## Working hypothesis (to verify route by route)

- The 22 providers PARTIAL routes are registered by
  `WithProvidersGated` with `gatedRefusalHandler` (named Bun 400) and
  no producer seam (only `ModelSources` exists, for the already-DONE
  `provider-model-source-v1`). Under the opencode-only lock the Bun
  headless host passes no `admin.providers`/`providerAccounts` options,
  so Bun also gates+does not announce them.
- The 3 MCP PARTIAL already have a producer-gated attach:
  `WithMCPTailCapabilities` announces each only when its producer pair
  is wired (servers; servers+access; servers+sign-ins). The daemon
  wires it with empty deps today, so none of the 3 is announced.
- If verified, the honest deliverable is: a per-capability audit table
  (route + handler + producer + test) as data, plus
  `WithProvidersPartialCapabilities` that ensures the defs, announces
  ONLY capabilities whose producer is actually wired (none today for
  providers; MCP decided by the tail attach, here re-checked — never
  announced over a gated handler), and is idempotent. Everything else
  stays declared/gated.

## Audit (verified during the lane)

- Go: every route of the 25 PARTIAL rows is registered ONLY by
  `WithProvidersGated` (`gatedRefusalHandler`, named Bun 400) or, for
  MCP, by `WithMCPAdmin`/`WithMCPTailCapabilities` with empty deps in
  the daemon (`go/internal/daemon/daemon.go:714-720`). A route-by-route
  grep over `go/internal/` found no other registration and no producer
  seam for providers (only `ModelSources`, for the DONE
  `provider-model-source-v1`).
- Fork `@5221b9a`: headless `main.ts:1088` passes none of
  `admin.providers`, `providerAccounts`, `providerHostSignIns`,
  `providerUsageResets`, `providerSignOut`, `admin.defaultProvider`,
  `admin.providerEnvironment`, `admin.providerDetection`,
  `admin.claudeUserSetup`, `admin.claudeCompactWindow`, `mcpServers`,
  `mcpSignIns`, `mcpAccess`, `signInRelay`; `#servedCapabilities`
  (`src/main/team-api-server.ts:3595+`) gates each capability on its
  option (`:3619-3630`, `:3637-3642`, `:3661-3679`, `:3750-3760`,
  `:3792-3809`), so Bun headless announces NONE of the 25 and its
  routes answer the named 400 (`route-providers.ts:103`,
  `route-mcp.ts:53`).
- Ruling: **0 of 26 capability strings** (22 provider modules = 23
  strings, `provider-account-keys-v1` carries two; + 3 MCP) have
  route + real producer + test today. Announcing them now would
  advertise gated 400s and break Bun parity under the opencode-only
  lock. The MCP flip already exists and is owned by
  `WithMCPTailCapabilities` (producer-seam upsert); this lane must not
  create a second announce authority over gated handlers.

## Deliverable shape

- `providers_partial_caps.go`: the audit as data
  (`ProvidersPartialAudit`, defensive copies) + the gate attach
  `WithProvidersPartialCapabilities` (ensures defs idempotently,
  registers no routes, announces a row only when `Announce` is set in
  the same change that replaces its gated handlers AND every route is
  served — mirroring `Validate`). MCP rows stay `Announce=false`
  here forever (tail attach owns that flip).
- `providers_partial_caps_test.go`: completeness, gate-closed,
  gate-open-only-with-served-routes, idempotency, order independence,
  routes-stay-gated.

## Milestones

- [x] Start: env detected, AGENTS/inventory/existing code read.
- [x] Audit table (26 strings / 25 modules) verified against Go registrations + fork pin.
- [ ] `providers_partial_caps.go` created.
- [ ] `providers_partial_caps_test.go` created.
- [ ] gofmt + build + vet + focused test executed on PC.
- [ ] Final report + coordinator lines.
