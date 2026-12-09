// Providers PARTIAL audit + announce gate (lane providers_partial):
// the decision point for the 22 provider modules the parity
// inventory (§6 providers: DONE 2 · PARTIAL 22 · MISSING 6) and the
// 3 MCP modules (§6 mcp: DONE 1 · PARTIAL 3) still list as
// served-but-unannounced. Entry point:
// WithProvidersPartialCapabilities.
//
// AUDIT (fork pin 5221b9a222; contracts in
// packages/contracts/src/team-protocol/, announcement switch in
// src/main/team-api-server.ts #servedCapabilities, headless options
// in packages/server-headless/src/main.ts:1088):
//
// Route + handler (this host): every route below is registered ONLY
// by WithProvidersGated (providers_gated.go) or, for MCP, by
// WithMCPAdmin / WithMCPTailCapabilities (mcp_admin.go,
// mcp_tail_caps.go) — a route-by-route grep over go/internal/ finds
// no other registration. The providers handler is
// gatedRefusalHandler: the named Bun 400, before any body or role
// check. The only providers producer seam in the host is
// ProvidersGatedDeps.ModelSources, owned by the already-DONE
// provider-model-source-v1. The MCP handlers become real only when
// MCPTailDeps producers are wired; the daemon wires empty deps
// (daemon.go, providers/MCP gated block), so today they are the
// identical gated 400.
//
// Producer (Bun headless): the headless host passes NONE of the
// options the switch gates on — no admin.providers, no
// providerAccounts, no providerHostSignIns, no providerUsageResets,
// no providerSignOut, no admin.defaultProvider /
// providerEnvironment / providerDetection / claudeUserSetup /
// claudeCompactWindow, and no mcpServers / mcpSignIns / mcpAccess /
// signInRelay (main.ts:1088-1167; grep over that block is empty).
// #servedCapabilities therefore announces none of the 26 capability
// strings below (mcpServers+mcpSignIns pairs :3619-3628, sign-in
// relay :3629-3630, provider-account relay
// mcpServers+signInRelay+providerAccounts :3637-3642, provider
// accounts group :3661-3679, admin.providers group :3750-3760,
// claude user-setup/compact :3792-3794, provider
// environment/detection/default :3801-3809), and the Bun route
// files answer their named 400 (route-providers.ts:103,
// route-mcp.ts:53). Under the opencode-only lock (inventory §12)
// this host has the same producer state, so announcing any of them
// here would advertise a surface that always refuses — a fabricated
// producer by announcement.
//
// Ruling: NONE of the 26 strings (22 provider modules —
// provider-account-keys-v1 carries two strings, keys + api-keys
// marker — plus the 3 MCP strings) has route + real producer +
// hermetic test today, so this attach announces NOTHING and says so
// in its return value. The MCP flip already exists and stays owned
// by WithMCPTailCapabilities (it builds the real handlers from the
// seams, mcp_tail_caps.go): this lane deliberately creates no second
// announce authority over MCP, and the MCP rows below keep
// Announce=false permanently here.
//
// Activation condition (per family): a producer lane lands the real
// store/spawner/sign-in machine for the family, replaces the gated
// handlers in place (the WithMCPTailCapabilities upsert pattern),
// adds hermetic producer tests, and only then flips the row's
// Announce flag in the same change. The gate below still refuses to
// announce a flipped row whose routes are not all served with a
// handler (the Validate rule, teamapi.go), so a premature flip on a
// router without the routes announces nothing instead of failing
// startup validation.
package teamapi

import (
	"slices"
)

// ProvidersPartialRow is one audited PARTIAL capability string: its
// routes, the handler serving them today, the producer behind that
// handler (or its absence), the hermetic test covering the row, the
// announce ruling, and the activation condition that would flip it.
type ProvidersPartialRow struct {
	Capability string
	// Family is the Bun #servedCapabilities gate: the option (or
	// option pair/triple) that must be present for Bun to announce.
	Family string
	Routes []RouteRef
	// Handler is the serving state today (no other router state is
	// claimed than what the cited attach registers).
	Handler string
	// Producer is the real data/action source behind Handler, or
	// the explicit absence that keeps the row gated.
	Producer string
	// Test is the existing hermetic test file covering this row's
	// current (gated) behavior in this host.
	Test     string
	Announce bool
	Reason   string
}

// Shared audit texts (the per-family producer absence differs; the
// handler and activation phrasing does not).
const (
	providersPartialGatedHandler = "gatedRefusalHandler: named Bun 400 before body/role checks (providers_gated.go)"
	providersPartialMCPHandler   = "gatedRefusalHandler until MCPTailDeps producer wired; tail attach upserts real handlers (mcp_tail_caps.go)"
	providersPartialGatedTest    = "providers_gated_test.go (gated route table)"
	providersPartialMCPTest      = "mcp_admin_test.go + mcp_tail_test.go"
	providersPartialReason       = "activation: land the family producer, replace the gated handlers in place, add hermetic producer tests, then flip Announce in the same change"
	providersPartialMCPReason    = "flip owned by WithMCPTailCapabilities when MCPTailDeps seams are wired; this lane never announces MCP"
)

// providersPartialPostRefs builds the POST RouteRefs of one row
// (every audited route is POST).
func providersPartialPostRefs(paths ...string) []RouteRef {
	refs := make([]RouteRef, 0, len(paths))
	for _, path := range paths {
		refs = append(refs, RouteRef{Method: "POST", Path: path})
	}
	return refs
}

// providersPartialRows is the audit table, in inventory §6 order
// (providers, then mcp). Every Announce=false is the ruling above;
// the gate attach reads this table and nothing else.
var providersPartialRows = []ProvidersPartialRow{
	// --- providers (22 modules, 23 capability strings) --------------
	{
		Capability: ProvidersAdminCapability, // providers-v1
		Family:     "admin.providers",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/code-login/start",
			"/v1/admin/providers/code-login/cancel",
			"/v1/admin/providers/api-key/state",
			"/v1/admin/providers/api-key/set",
			"/v1/admin/providers/api-key/clear",
			"/v1/admin/providers/runtimes/status",
			"/v1/admin/providers/runtimes/download",
			"/v1/admin/providers/runtimes/cancel",
			"/v1/admin/providers/runtimes/check-updates",
			"/v1/admin/providers/custom/list",
			"/v1/admin/providers/custom/save",
			"/v1/admin/providers/custom/delete",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.providers producer under the opencode-only lock",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: CustomProviderEditCapability,
		Family:     "admin.providers",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/custom-edit/list",
			"/v1/admin/providers/custom-edit/save",
			"/v1/admin/providers/custom-edit/update",
			"/v1/admin/providers/custom-edit/delete",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.providers custom-provider store",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: CustomProviderHarnessCapability,
		Family:     "admin.providers",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/custom-harness/list",
			"/v1/admin/providers/custom-harness/save",
			"/v1/admin/providers/custom-harness/delete",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.providers harness store",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: CustomProviderHarnessChoiceCapability,
		Family:     "admin.providers",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/custom-harness-choice/list",
			"/v1/admin/providers/custom-harness-choice/save",
			"/v1/admin/providers/custom-harness-choice/update",
			"/v1/admin/providers/custom-harness-choice/delete",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.providers harness-choice store",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderAccountsCapability,
		Family:     "providerAccounts",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/accounts/list",
			"/v1/admin/providers/accounts/usage",
			"/v1/admin/providers/accounts/sign-in/start",
			"/v1/admin/providers/accounts/sign-in/status",
			"/v1/admin/providers/accounts/sign-in/cancel",
			"/v1/admin/providers/accounts/rename",
			"/v1/admin/providers/accounts/remove",
			"/v1/admin/providers/accounts/agent",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no providerAccounts host/store (accounts, usage, sign-in state machine)",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderAccountModelsCapability,
		Family:     "providerAccounts",
		Routes:     providersPartialPostRefs("/v1/admin/providers/accounts/models"),
		Handler:    providersPartialGatedHandler,
		Producer:   "none: no providerAccounts per-account models projection",
		Test:       providersPartialGatedTest,
		Reason:     providersPartialReason,
	},
	{
		Capability: ProviderAccountPoolCapability,
		Family:     "providerAccounts",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/accounts/pool",
			"/v1/admin/providers/accounts/pool/update",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no providerAccounts pool store",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderAccountPoolStrategyCapability,
		Family:     "providerAccounts",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/accounts/pool/strategy",
			"/v1/admin/providers/accounts/pool/strategy/update",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no providerAccounts pool-strategy store",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderAccountCodeCapability,
		Family:     "providerAccounts",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/accounts/code/start",
			"/v1/admin/providers/accounts/code/submit",
			"/v1/admin/providers/accounts/code/status",
			"/v1/admin/providers/accounts/code/cancel",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no providerAccounts code-login state machine",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderAccountKeysCapability,
		Family:     "providerAccounts",
		Routes:     providersPartialPostRefs("/v1/admin/providers/accounts/key/connect"),
		Handler:    providersPartialGatedHandler,
		Producer:   "none: no providerAccounts API-key connect producer",
		Test:       providersPartialGatedTest,
		Reason:     providersPartialReason,
	},
	{
		// Side-projection marker of the same module: no routes of
		// its own; the manifest refs are the shared connect route
		// (providers_gated.go ensures exactly this).
		Capability: ProviderAccountAPIKeysCapability,
		Family:     "providerAccounts",
		Routes:     providersPartialPostRefs("/v1/admin/providers/accounts/key/connect"),
		Handler:    providersPartialGatedHandler,
		Producer:   "none: side marker over the gated key/connect route; no producer of its own",
		Test:       providersPartialGatedTest,
		Reason:     providersPartialReason,
	},
	{
		Capability: ProviderAccountRelayCapability,
		Family:     "mcpServers+signInRelay+providerAccounts",
		Routes:     providersPartialPostRefs("/v1/admin/sign-in-relay/provider-account/start"),
		Handler:    providersPartialGatedHandler,
		Producer:   "none: no sign-in relay host, no mcpServers, no providerAccounts",
		Test:       providersPartialGatedTest,
		Reason:     providersPartialReason,
	},
	{
		Capability: ProviderHostSignInCapability,
		Family:     "providerHostSignIns",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/host-sign-in/start",
			"/v1/admin/providers/host-sign-in/status",
			"/v1/admin/providers/host-sign-in/cancel",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no providerHostSignIns browser sign-in state machine",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderSignOutCapability,
		Family:     "providerSignOut",
		Routes:     providersPartialPostRefs("/v1/admin/providers/sign-out"),
		Handler:    providersPartialGatedHandler,
		Producer:   "none: no providerSignOut producer (no signed-in accounts to sign out)",
		Test:       providersPartialGatedTest,
		Reason:     providersPartialReason,
	},
	{
		Capability: ProviderUsageResetCapability,
		Family:     "providerUsageResets",
		Routes: providersPartialPostRefs(
			"/v1/admin/providers/usage-reset/list",
			"/v1/admin/providers/usage-reset/consume",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no providerUsageResets producer",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderUseCapability,
		Family:     "admin.providers",
		Routes: providersPartialPostRefs(
			"/v1/admin/provider-use/list",
			"/v1/admin/provider-use/set",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.providers on/off producer (opencode-only lock)",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderDefaultCapability,
		Family:     "admin.defaultProvider",
		Routes: providersPartialPostRefs(
			"/v1/admin/host/default-provider",
			"/v1/admin/host/default-provider/update",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.defaultProvider producer (single opencode provider)",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderEnvironmentCapability,
		Family:     "admin.providerEnvironment",
		Routes: providersPartialPostRefs(
			"/v1/admin/host/provider-environment",
			"/v1/admin/host/provider-environment/update",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.providerEnvironment producer",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ProviderDetectionCapability,
		Family:     "admin.providerDetection",
		Routes: providersPartialPostRefs(
			"/v1/admin/provider-detection/settings",
			"/v1/admin/provider-detection/settings/update",
			"/v1/admin/provider-detection/scan-model-servers",
			"/v1/admin/provider-detection/scan-agents",
			"/v1/admin/provider-detection/discover-models",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.providerDetection scanner producer",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ClaudeCompactWindowCapability,
		Family:     "admin.claudeCompactWindow",
		Routes: providersPartialPostRefs(
			"/v1/admin/host/claude-compact-window",
			"/v1/admin/host/claude-compact-window/update",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.claudeCompactWindow producer (no Claude runtime on this host)",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: ClaudeUserSetupCapability,
		Family:     "admin.claudeUserSetup",
		Routes: providersPartialPostRefs(
			"/v1/admin/host/claude-user-setup",
			"/v1/admin/host/claude-user-setup/update",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no admin.claudeUserSetup producer (no Claude runtime on this host)",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: SignInRelayCapability,
		Family:     "mcpServers+signInRelay",
		Routes: providersPartialPostRefs(
			"/v1/admin/sign-in-relay/mcp/start",
			"/v1/admin/sign-in-relay/provider/start",
			"/v1/admin/sign-in-relay/link/start",
			"/v1/admin/sign-in-relay/status",
			"/v1/admin/sign-in-relay/complete",
			"/v1/admin/sign-in-relay/cancel",
		),
		Handler:  providersPartialGatedHandler,
		Producer: "none: no signInRelay relay host and no mcpServers",
		Test:     providersPartialGatedTest,
		Reason:   providersPartialReason,
	},
	{
		Capability: SignInRelayDeepLinkCapability,
		Family:     "mcpServers+signInRelay",
		Routes:     providersPartialPostRefs("/v1/admin/sign-in-relay/mcp/start-deep-link"),
		Handler:    providersPartialGatedHandler,
		Producer:   "none: no signInRelay deep-link producer",
		Test:       providersPartialGatedTest,
		Reason:     providersPartialReason,
	},

	// --- mcp (3 PARTIAL modules; flip owned by the tail attach) ----------
	{
		Capability: MCPAccessCapability,
		Family:     "mcpServers+mcpAccess",
		Routes: providersPartialPostRefs(
			"/v1/mcp-access",
			"/v1/mcp-access/set",
		),
		Handler:  providersPartialMCPHandler,
		Producer: "seam exists (MCPTailDeps.Servers+Access) but the daemon wires empty deps; no access store here",
		Test:     providersPartialMCPTest,
		Reason:   providersPartialMCPReason,
	},
	{
		Capability: MCPSignInCapability,
		Family:     "mcpServers+mcpSignIns",
		Routes: providersPartialPostRefs(
			"/v1/admin/mcp-servers/sign-in/start",
			"/v1/admin/mcp-servers/sign-in/status",
			"/v1/admin/mcp-servers/sign-in/cancel",
			"/v1/admin/mcp-servers/sign-out",
			"/v1/admin/mcp-servers/sign-ins",
		),
		Handler:  providersPartialMCPHandler,
		Producer: "seam exists (MCPTailDeps.Servers+SignIns) but the daemon wires empty deps; no sign-in state machine here",
		Test:     providersPartialMCPTest,
		Reason:   providersPartialMCPReason,
	},
	{
		Capability: MCPSignInAppCapability,
		Family:     "mcpServers+mcpSignIns",
		Routes: providersPartialPostRefs(
			"/v1/admin/mcp-servers/sign-in-app",
			"/v1/admin/mcp-servers/sign-in-app/save",
			"/v1/admin/mcp-servers/sign-in-app/remove",
		),
		Handler:  providersPartialMCPHandler,
		Producer: "seam exists (MCPTailDeps.Servers+SignIns) but the daemon wires empty deps; no OAuth app store here",
		Test:     providersPartialMCPTest,
		Reason:   providersPartialMCPReason,
	},
}

// ProvidersPartialAudit returns the audit table of the 26 PARTIAL
// capability strings (22 provider modules + 3 MCP modules; the
// provider-account-keys module carries two strings). The result is
// a defensive copy: mutating it (including a row's Routes) never
// changes the gate table the attach reads.
func ProvidersPartialAudit() []ProvidersPartialRow {
	out := make([]ProvidersPartialRow, len(providersPartialRows))
	for i, row := range providersPartialRows {
		row.Routes = slices.Clone(row.Routes)
		out[i] = row
	}
	return out
}

// providersPartialServedLocked reports whether every route of the
// row is registered with a handler — the same rule Validate
// enforces for announced capabilities. The caller holds r.mu.
func providersPartialServedLocked(r *Router, routes []RouteRef) bool {
	for _, ref := range routes {
		route, _, _ := r.lookupLocked(ref.Method, ref.Path)
		if route.Pattern == "" || route.Handler == nil {
			return false
		}
	}
	return true
}

// providersPartialIsAnnouncedLocked reports whether the manifest
// already claims the capability. The caller holds r.mu.
func providersPartialIsAnnouncedLocked(r *Router, name string) bool {
	for _, def := range r.defs {
		if def.Name == name && def.Announced {
			return true
		}
	}
	return false
}

// WithProvidersPartialCapabilities ensures the manifest entries of
// the 26 audited PARTIAL capability strings (merging route refs
// idempotently) and announces each row the audit marks announceable
// whose routes are all served. Today the audit marks none: every
// row lacks a real producer behind its handler (see the file
// header), so this attach announces nothing and every capability
// stays declared-but-gated, exactly as in Bun headless.
//
// It registers NO routes (WithProvidersGated / WithMCPAdmin own
// them, and the MCP flip stays with WithMCPTailCapabilities), so it
// is safe to call once at startup before or after those attaches,
// and safe to call twice: the second call newly announces nothing.
// It returns the capability names THIS call newly announced —
// always empty today, kept for symmetry with the other With*
// attaches (and so the producer lane's flip is visible in logs).
func (r *Router) WithProvidersPartialCapabilities() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	announced := []string{}
	for i := range providersPartialRows {
		row := &providersPartialRows[i]
		r.ensureCapabilityDefLocked(row.Capability, row.Routes)
		if !row.Announce {
			continue
		}
		if providersPartialIsAnnouncedLocked(r, row.Capability) {
			continue
		}
		if !providersPartialServedLocked(r, row.Routes) {
			continue
		}
		r.setAnnouncedLocked(row.Capability)
		announced = append(announced, row.Capability)
	}
	return announced
}
