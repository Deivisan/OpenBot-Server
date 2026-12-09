// Misc-admin capability attach (lane misc_admin): registers the
// settings cluster still MISSING in the parity inventory (§misc and
// §admin/host) and the gated seams for the two surfaces with no
// honest producer on this host.
//
// What the Bun HEADLESS host actually does today (fork pin
// 5221b9a222, read-only evidence):
//
//   - packages/server-headless/src/main.ts builds the TeamApiServer
//     WITHOUT admin.promptCacheTtl, admin.cacheExpiryCompaction,
//     admin.contextCompactionSizes, admin.modelVisibility,
//     admin.agentHost steering inputs, admin.customAgents or a
//     nearWallet service. #servedCapabilities (team-api-server.ts)
//     therefore gates every capability below OFF: prompt-cache-ttl
//     (+pi) on promptCacheTtl (:3790), context-compaction-sizes on
//     contextCompactionSizes (:3795), cache-expiry-compaction on
//     cacheExpiryCompaction (:3797), model-visibility(+kept) on
//     modelVisibility (:3804), model-steering on agentHost (:3729),
//     custom-agents on customAgents (:3693), near-wallet on
//     nearWallet (:3659). The Bun route files then answer their
//     named 400 BEFORE requireAdmin: route-model-visibility.ts:25,37,
//     route-prompt-cache-ttl.ts:24-25, route-cache-expiry-
//     compaction.ts (cacheExpiryCompactionUnsupported),
//     route-context-compaction-sizes.ts:23-24, route-custom-
//     agents.ts (customAgentsUnavailable), route-near-wallet.ts
//     (vaultUnsupported).
//
// This lane lands the real producers for the four settings
// families (file stores in misc_admin_store.go, routes in
// misc_admin_routes.go) so Go serves them ahead of the Bun
// headless default, and keeps the Bun gated refusals for the two
// surfaces with no producer:
//
//   - custom-agents-v1: no spawner exists on this host (parity with
//     the Bun/Rust honest 400). The three routes are registered as
//     gated refusals and the capability is NEVER announced. When a
//     spawner lands, replace the refusals with handlers over it,
//     flip the routes Admin (their Bun requireAdmin) and announce.
//   - near-wallet-v1: no NEAR wallet service (passkey signing,
//     intents) exists on this host, so no route can be served
//     honestly — not even status: a fabricated "signed-out" would
//     advertise a create flow that always fails. All sixteen
//     routes are gated refusals carrying the Bun headless named
//     400, and the capability is NEVER announced. Activation: wire
//     a wallet service behind the same paths (see
//     route-near-wallet.ts for the seam shape), then announce.
//
// Admin flags: the gated refusal routes are registered WITHOUT
// Admin because the Bun gate precedes requireAdmin (the
// providers_gated.go precedent); the served settings routes carry
// Admin exactly where Bun requireAdmins (see misc_admin_routes.go).
//
// Announce policy (announce only with producer + store + test):
//   - prompt-cache-ttl-v1 AND prompt-cache-ttl-pi-v1: announced
//     together when Dir is wired (Bun gates both on the same
//     promptCacheTtl dependency, team-api-server.ts:3790; the pi
//     marker owns no HTTP routes of its own — it names the same
//     setting applying to the pi provider — so its manifest entry
//     carries no route refs).
//   - cache-expiry-compaction-v1, context-compaction-sizes-v1:
//     announced when Dir is wired (the preference stores are the
//     complete producers).
//   - model-visibility-v1, model-visibility-kept-v1: announced
//     only when the Models catalog seam is wired. Steering:
//     model-steering-v1 only when the SteeringModels seam is
//     wired. Without the seam the handlers answer the gated 400
//     and the capability stays off (misc_admin_routes.go).
//   - custom-agents-v1, near-wallet-v1: never announced here.
package teamapi

// WithMiscAdminCapabilities appends the misc-admin routes and
// announces the capabilities whose producers are wired (see the
// file header). Call it once at startup with Dir set to userData;
// a second call would duplicate the routes. The gated
// custom-agents/near-wallet refusals are appended even with an
// empty Dir (honest 400 instead of 404); the settings families
// need Dir. It returns the capability names it announced, for the
// daemon to log.
func (r *Router) WithMiscAdminCapabilities(deps MiscAdminDeps) []string {
	svc := newMiscAdminService(deps)

	customAgentsRoutes := gatedPostRoutes(CustomAgentsCapability, customAgentsUnavailableMessage,
		"/v1/admin/custom-agents/list",
		"/v1/admin/custom-agents/save",
		"/v1/admin/custom-agents/delete",
	)
	nearWalletRoutes := gatedPostRoutes(NearWalletCapability, nearWalletUnsupportedMessage,
		"/v1/admin/near-wallet/v1/status",
		"/v1/admin/near-wallet/v1/create",
		"/v1/admin/near-wallet/v1/set-budget",
		"/v1/admin/near-wallet/v1/set-agents",
		"/v1/admin/near-wallet/v1/renew-grant",
		"/v1/admin/near-wallet/v1/freeze",
		"/v1/admin/near-wallet/v1/unfreeze",
		"/v1/admin/near-wallet/v1/deposit",
		"/v1/admin/near-wallet/v1/save-rule",
		"/v1/admin/near-wallet/v1/remove-rule",
		"/v1/admin/near-wallet/v1/allow-payment",
		"/v1/admin/near-wallet/v1/cancel-signing",
		"/v1/admin/near-wallet/v1/check-backup",
		"/v1/admin/near-wallet/v1/disconnect",
		"/v1/admin/near-wallet/v1/signing-page",
		"/v1/admin/near-wallet/v1/signature",
	)

	var promptTtlRoutes, cacheExpiryRoutes, compactionSizesRoutes []Route
	var visibilityRoutes, keptRoutes, steeringRoutes []Route
	if deps.Dir != "" {
		promptTtlRoutes = []Route{
			{Method: "POST", Pattern: "/v1/admin/host/prompt-cache-ttl", Capability: PromptCacheTtlCapability, Handler: svc.promptCacheTtlGet, Admin: true},
			{Method: "POST", Pattern: "/v1/admin/host/prompt-cache-ttl/update", Capability: PromptCacheTtlCapability, Handler: svc.promptCacheTtlUpdate, Admin: true},
		}
		cacheExpiryRoutes = []Route{
			{Method: "POST", Pattern: "/v1/admin/host/cache-expiry-compaction", Capability: CacheExpiryCompactionCapability, Handler: svc.cacheExpiryGet, Admin: true},
			{Method: "POST", Pattern: "/v1/admin/host/cache-expiry-compaction/update", Capability: CacheExpiryCompactionCapability, Handler: svc.cacheExpiryUpdate, Admin: true},
		}
		compactionSizesRoutes = []Route{
			{Method: "POST", Pattern: "/v1/admin/host/context-compaction-sizes", Capability: ContextCompactionSizesCapability, Handler: svc.contextCompactionSizesGet, Admin: true},
			{Method: "POST", Pattern: "/v1/admin/host/context-compaction-sizes/update", Capability: ContextCompactionSizesCapability, Handler: svc.contextCompactionSizesUpdate, Admin: true},
		}
		visibilityRoutes = []Route{
			{Method: "POST", Pattern: "/v1/admin/host/model-visibility", Capability: ModelVisibilityCapability, Handler: svc.modelVisibilitySettings, Admin: true},
			{Method: "POST", Pattern: "/v1/admin/host/model-visibility/update", Capability: ModelVisibilityCapability, Handler: svc.modelVisibilityUpdate, Admin: true},
			{Method: "POST", Pattern: "/v1/model-visibility/listing", Capability: ModelVisibilityCapability, Handler: svc.modelVisibilityListing},
		}
		keptRoutes = []Route{
			{Method: "POST", Pattern: "/v1/model-visibility/kept", Capability: ModelVisibilityKeptCapability, Handler: svc.modelVisibilityKept},
		}
		steeringRoutes = []Route{
			{Method: "POST", Pattern: "/v1/model-steering/list", Capability: ModelSteeringCapability, Handler: svc.modelSteeringList},
		}
	}

	groups := []struct {
		capability string
		routes     []Route
	}{
		{CustomAgentsCapability, customAgentsRoutes},
		{NearWalletCapability, nearWalletRoutes},
		{PromptCacheTtlCapability, promptTtlRoutes},
		{CacheExpiryCompactionCapability, cacheExpiryRoutes},
		{ContextCompactionSizesCapability, compactionSizesRoutes},
		{ModelVisibilityCapability, visibilityRoutes},
		{ModelVisibilityKeptCapability, keptRoutes},
		{ModelSteeringCapability, steeringRoutes},
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, group := range groups {
		if len(group.routes) > 0 {
			r.routes = append(r.routes, group.routes...)
		}
		r.ensureCapabilityDefLocked(group.capability, routeRefsOf(group.routes))
	}
	// prompt-cache-ttl-pi-v1 owns no HTTP routes (same setting,
	// pi-applies marker); manifest entry only.
	r.ensureCapabilityDefLocked(PromptCacheTtlPICapability, nil)

	attached := []string{}
	if deps.Dir != "" {
		for _, name := range []string{
			PromptCacheTtlCapability,
			PromptCacheTtlPICapability,
			CacheExpiryCompactionCapability,
			ContextCompactionSizesCapability,
		} {
			r.setAnnouncedLocked(name)
			attached = append(attached, name)
		}
		if deps.Models != nil {
			for _, name := range []string{ModelVisibilityCapability, ModelVisibilityKeptCapability} {
				r.setAnnouncedLocked(name)
				attached = append(attached, name)
			}
		}
		if deps.SteeringModels != nil {
			r.setAnnouncedLocked(ModelSteeringCapability)
			attached = append(attached, ModelSteeringCapability)
		}
	}
	return attached
}
