// Announce audit (lane announce_audit): the final decision point for
// the sixteen served-but-unannounced capabilities the parity
// inventory §10 lists (plus agent-import-v2, announced by Bun outside
// the 294). Entry point: WithAnnounceAuditCapabilities.
//
// Audit summary (fork pin 5221b9a222 contracts
// packages/contracts/src/team-protocol/*.ts; Go attaches cited per
// row). Every row HAS routes with handlers today; what differs is the
// producer behind them:
//
//   - agent-import-v1 (extras stage/apply/discard): stage/discard are
//     real (extras archive staging), apply needs extras.Creator.
//   - agent-import-v2 (agent_tail_caps spool open/chunk/stage):
//     the spool producer is real; apply rides the v1 route, so the
//     chain still needs extras.Creator (+ the shared staged store).
//   - agent-install-v1 (extras install-marketplace/install-template):
//     needs extras.Installer AND the Bun marketplace gate open
//     (Gate.Open: marketplaceAgents && agentTemplates). Neither
//     producer exists on this host yet (remote marketplace service),
//     so it stays gated by construction here.
//   - agent-publish-v1 (extras template-preview/publish/unpublish):
//     preview is real with extras.AgentSource (the daemon wires it);
//     publish/unpublish need extras.Publisher (remote marketplace).
//   - agent-update-v1 (agent_access_routes update-marketplace):
//     honest 400 until an AgentMarketplaceUpdater seam is supplied.
//   - agent-turn-retry-v1 (turn_retry.go): honest 400 until a
//     TurnRetryDriver is supplied (the daemon wires nil today; the
//     driver producer belongs to the turns lane).
//   - agent-usage-limit-v1 (agent_settings_routes list/switch):
//     honest-empty list + honest 400 switch until a switcher +
//     snapshot producer are supplied.
//   - hermes-import-v1 (extras hermes read/apply/discard): read/
//     discard are real (Hermes home scan + staged store); apply
//     needs extras.HermesCreator.
//   - usage-credits-v1 (usage_credits_routes list): REAL producer
//     exists and the daemon already announces through
//     WithUsageCredits (Credits = UsageCreditsFuncFromSnapshot over
//     the opencode usage reader). This attach re-decides it from the
//     same seam so the audit ruling does not depend on call order.
//   - sidebar-pins-v1 (extras pins read/set/seed): REAL producer
//     (the JSON PinsStore) and already announced by AddAdminRoutes
//     (extras.Capabilities). Re-decided here from the live store.
//   - host-admin-v1 (host_admin identity): REAL producer exists —
//     account.IdentityWriter — wired by the daemon only when the
//     account client is present. Announced only with that seam.
//   - host-appearance-v1 (identity_writer_host_appearance): same
//     IdentityWriter seam as host-admin-v1; same gate.
//   - agent-model-inputs-v1 (agent_access_routes list): honest
//     empty list until an AgentModelInputsFunc catalog producer is
//     supplied; no catalog is wired in the daemon today, so it
//     stays gated until the models lane supplies one.
//   - host-signal-home-v1 (signal_home.go): honest 400 until BOTH a
//     Reader and a Setter are wired; no producer exists (account
//     has no list-homes call, remote has no follow/current-home),
//     so it stays gated by construction here.
//
// Deliberately NEVER announced by this attach (parity, not gaps):
//
//   - focus-use-v1: Bun headless never announces it — only a hosted
//     server does (focusUse: hostedServer !== null,
//     application-services.ts; gated in team-api-server.ts). This
//     host is headless and has no lastClientUseAt consumer, so the
//     route stays declared (WithFocusUse, computer_activity_focus.go)
//     and unannounced. Activation condition: a hosted mode that
//     consumes FocusUseTracker.LastClientUseAt.
//   - agent-memory-source-v1: PARTIAL by design (see
//     agent_memories_routes.go). Reads and openbot/off updates are
//     real, but the external choices (hindsight/mem0) answer the Bun
//     account error because no MCP account/sign-in producer exists;
//     announcing would advertise choices that always refuse.
//     Activation condition: that MCP producer lands.
//
// Announce rule (repo invariant): a capability flips to announced
// here ONLY when (a) every route of its manifest def has a non-nil
// handler in the router, (b) its real producer seam is non-nil, and
// (c) the seam-bound handlers are (re)bound to that producer — the
// extras handlers read their service fields live, so injection into
// nil fields suffices there; the seam-captured handlers (update,
// retry, usage-limit, model-inputs, usage-credits, host identity/
// appearance, signal-home) are upserted bound to the supplied
// producers, mirroring WithAgentTailCapabilities. Fabricating a
// producer is never an option: nil seam = honest 400 route =
// unannounced capability.
//
// Call WithAnnounceAuditCapabilities ONCE at startup AFTER the
// attaches that register the extras routes (AddAdminRoutes) and the
// agent-import-v2 spool (WithAgentTailCapabilities), so the
// route-served check sees the real table. It is idempotent: a
// second call replaces the handlers it owns in place, announces
// nothing new, and duplicates neither routes nor defs. It returns
// the capability names THIS call newly announced (for logging).
package teamapi

import "github.com/Deivisan/OpenBot-Server/go/internal/extras"

// Capability names of this audit that no other file in the package
// declares as a constant (the rest reuse their owner constants:
// AgentTailImportV2Capability, AgentTailHermesCapability,
// AgentUpdateCapability, TurnRetryCapability,
// AgentUsageLimitCapability, UsageCreditsCapability,
// HostAdminCapability, HostAppearanceCapability,
// HostSignalHomeCapability, AgentModelInputsCapability,
// AgentMemorySourceCapability, FocusUseCapability).
const (
	// AnnounceAuditImportV1Capability is agent-import-v1.
	AnnounceAuditImportV1Capability = "agent-import-v1"
	// AnnounceAuditInstallCapability is agent-install-v1.
	AnnounceAuditInstallCapability = "agent-install-v1"
	// AnnounceAuditPublishCapability is agent-publish-v1.
	AnnounceAuditPublishCapability = "agent-publish-v1"
	// AnnounceAuditSidebarPinsCapability is sidebar-pins-v1.
	AnnounceAuditSidebarPinsCapability = "sidebar-pins-v1"
)

// AnnounceAuditCapabilityNames returns the sixteen capabilities this
// audit owns, in audit order (the last two are the deliberately
// gated pair that is declared but never announced here).
func AnnounceAuditCapabilityNames() []string {
	return []string{
		AnnounceAuditImportV1Capability,
		AgentTailImportV2Capability,
		AnnounceAuditInstallCapability,
		AnnounceAuditPublishCapability,
		AgentUpdateCapability,
		TurnRetryCapability,
		AgentUsageLimitCapability,
		AgentTailHermesCapability,
		UsageCreditsCapability,
		AnnounceAuditSidebarPinsCapability,
		HostAdminCapability,
		HostAppearanceCapability,
		HostSignalHomeCapability,
		AgentModelInputsCapability,
		FocusUseCapability,
		AgentMemorySourceCapability,
	}
}

// announceAuditRefs is the full route set of each audited capability
// (pinned contracts; identical to the owner attaches' defs).
func announceAuditRefs() map[string][]RouteRef {
	return map[string][]RouteRef{
		AnnounceAuditImportV1Capability: {
			{Method: "POST", Path: "/v1/agent-import/stage"},
			{Method: "POST", Path: "/v1/agent-import/apply"},
			{Method: "POST", Path: "/v1/agent-import/discard"},
		},
		AgentTailImportV2Capability: {
			{Method: "POST", Path: AgentTailImportV2OpenRoute},
			{Method: "POST", Path: AgentTailImportV2ChunkRoute},
			{Method: "POST", Path: AgentTailImportV2StageRoute},
		},
		AnnounceAuditInstallCapability: {
			{Method: "POST", Path: "/v1/admin/agents/install-marketplace"},
			{Method: "POST", Path: "/v1/admin/agents/install-template"},
		},
		AnnounceAuditPublishCapability: {
			{Method: "POST", Path: "/v1/admin/agents/template-preview"},
			{Method: "POST", Path: "/v1/admin/agents/template-publish"},
			{Method: "POST", Path: "/v1/admin/agents/template-unpublish"},
		},
		AgentUpdateCapability: {
			{Method: "POST", Path: "/v1/admin/agents/update-marketplace"},
		},
		TurnRetryCapability: {
			{Method: "POST", Path: "/v1/agents/{id}/retry-turn"},
			{Method: "POST", Path: "/v1/agents/{id}/retry-turn/model"},
		},
		AgentUsageLimitCapability: {
			{Method: "POST", Path: "/v1/agent-usage-limit/list"},
			{Method: "POST", Path: "/v1/agent-usage-limit/switch"},
		},
		AgentTailHermesCapability: {
			{Method: "POST", Path: "/v1/hermes-import/read"},
			{Method: "POST", Path: "/v1/hermes-import/apply"},
			{Method: "POST", Path: "/v1/hermes-import/discard"},
		},
		UsageCreditsCapability: {
			{Method: "POST", Path: "/v1/usage-credits/list"},
		},
		AnnounceAuditSidebarPinsCapability: {
			{Method: "POST", Path: "/v1/sidebar-pins"},
			{Method: "POST", Path: "/v1/sidebar-pins/set"},
			{Method: "POST", Path: "/v1/sidebar-pins/seed"},
		},
		HostAdminCapability: {
			{Method: "POST", Path: "/v1/admin/host/identity"},
		},
		HostAppearanceCapability: {
			{Method: "POST", Path: HostAppearanceRoute},
		},
		HostSignalHomeCapability: {
			{Method: "POST", Path: HostSignalHomeSettingsRoute},
			{Method: "POST", Path: HostSignalHomeUpdateRoute},
		},
		AgentModelInputsCapability: {
			{Method: "POST", Path: "/v1/agent-model-inputs/list"},
		},
		FocusUseCapability: {
			{Method: "POST", Path: FocusUseRoute},
		},
		AgentMemorySourceCapability: {
			{Method: "POST", Path: "/v1/admin/agents/memory-source"},
			{Method: "POST", Path: "/v1/admin/agents/memory-source/update"},
		},
	}
}

// AnnounceAuditDeps is everything WithAnnounceAuditCapabilities
// needs. Every field is optional; a nil producer keeps its
// capability unannounced (routes that exist answer their honest
// 400s). Extras is the shared extras service the daemon already
// built (its routes ride AddAdminRoutes); Publisher/Creator/
// HermesCreator/Installer, when set, are injected into its nil
// fields only (an already-wired producer wins), exactly like
// WithAgentTailCapabilities. Store answers agent existence for the
// retry handler this attach rebinds. There is deliberately NO
// focus-use or memory-source field: both stay unannounced here by
// parity/partiality (see the file header).
type AnnounceAuditDeps struct {
	Store  Store
	Extras *extras.Service

	Publisher     extras.Publisher
	Creator       extras.AgentCreator
	HermesCreator extras.HermesCreator
	Installer     extras.Installer

	Retry              TurnRetryDriver
	MarketplaceUpdater AgentMarketplaceUpdater
	UsageSnapshot      AgentUsageLimitSnapshotFunc
	UsageSwitcher      AgentUsageLimitSwitcher
	ModelInputs        AgentModelInputsFunc
	UsageCredits       UsageCreditsFunc

	HostIdentity            HostIdentityUpdater
	HostAppearance          HostAppearanceUpdater
	OnHostAppearanceChanged func(appearance *ServerAppearance)

	SignalHomeReader HostSignalHomeReader
	SignalHomeSetter HostSignalHomeSetter
}

// WithAnnounceAuditCapabilities ensures the manifest defs of the
// sixteen audited capabilities, (re)binds the seam-captured handlers
// of the capabilities whose producer was supplied, and announces
// each capability whose producer is real AND whose routes are all
// served (see the file header for the per-capability ruling). Call
// it once at startup AFTER AddAdminRoutes and
// WithAgentTailCapabilities. Idempotent. It returns the capability
// names this call newly announced, for the daemon to log.
func (r *Router) WithAnnounceAuditCapabilities(deps AnnounceAuditDeps) []string {
	// Producer injection into the shared extras service (nil fields
	// only — an already-wired producer wins), mirroring
	// WithAgentTailCapabilities. The extras handlers read these
	// fields live, so injection alone completes their producer.
	if deps.Extras != nil {
		if deps.Publisher != nil && deps.Extras.Publisher == nil {
			deps.Extras.Publisher = deps.Publisher
		}
		if deps.Creator != nil && deps.Extras.Creator == nil {
			deps.Extras.Creator = deps.Creator
		}
		if deps.HermesCreator != nil && deps.Extras.HermesCreator == nil {
			deps.Extras.HermesCreator = deps.HermesCreator
		}
		if deps.Installer != nil && deps.Extras.Installer == nil {
			deps.Extras.Installer = deps.Installer
		}
	}

	refsByCap := announceAuditRefs()

	r.mu.Lock()
	defer r.mu.Unlock()
	newlyAnnounced := []string{}
	// announce flips the def only when all of its routes are served
	// by a non-nil handler, and reports the flip once.
	announce := func(name string) {
		for _, ref := range refsByCap[name] {
			route, _, _ := r.lookupLocked(ref.Method, ref.Path)
			if route.Pattern == "" || route.Handler == nil {
				return
			}
		}
		for i := range r.defs {
			if r.defs[i].Name == name && !r.defs[i].Announced {
				r.defs[i].Announced = true
				newlyAnnounced = append(newlyAnnounced, name)
			}
		}
	}
	// upsertRoute replaces the handler of an existing route in place
	// or appends it (the agent_tail upgrade pattern).
	upsertRoute := func(route Route) {
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				r.routes[i].Admin = route.Admin
				return
			}
		}
		r.routes = append(r.routes, route)
	}

	// Declare every audited def up front (idempotent union), so the
	// gated pair is explicit in the manifest even while unannounced.
	for _, name := range AnnounceAuditCapabilityNames() {
		r.ensureCapabilityDefLocked(name, refsByCap[name])
	}

	// --- extras live-field producers -----------------------------------
	// (routes registered by AddAdminRoutes; announced only when the
	// producer field is real and every route is served)
	if deps.Extras != nil && deps.Extras.Creator != nil {
		announce(AnnounceAuditImportV1Capability)
	}
	if deps.Extras != nil && deps.Extras.Staged != nil && deps.Extras.Creator != nil {
		announce(AgentTailImportV2Capability)
	}
	if deps.Extras != nil && deps.Extras.Publisher != nil && deps.Extras.AgentSource != nil {
		announce(AnnounceAuditPublishCapability)
	}
	if deps.Extras != nil && deps.Extras.Installer != nil && deps.Extras.Gate.Open() {
		announce(AnnounceAuditInstallCapability)
	}
	if deps.Extras != nil && deps.Extras.HermesCreator != nil {
		announce(AgentTailHermesCapability)
	}
	if deps.Extras != nil && deps.Extras.Pins != nil {
		announce(AnnounceAuditSidebarPinsCapability)
	}

	// --- seam-captured handlers (rebind, then announce) -----------------
	if deps.MarketplaceUpdater != nil {
		svc := &agentAccessDefaultsService{deps: AgentAccessDefaultsDeps{MarketplaceUpdater: deps.MarketplaceUpdater}}
		upsertRoute(Route{Method: "POST", Pattern: "/v1/admin/agents/update-marketplace", Capability: AgentUpdateCapability, Handler: svc.marketplaceUpdate, Admin: true})
		announce(AgentUpdateCapability)
	}
	if deps.Retry != nil {
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn", Capability: TurnRetryCapability, Handler: retryTurn(deps.Store, deps.Retry, false)})
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn/model", Capability: TurnRetryCapability, Handler: retryTurn(deps.Store, deps.Retry, true)})
		announce(TurnRetryCapability)
	}
	if deps.UsageSwitcher != nil {
		svc := &agentUsageLimitService{deps: AgentUsageLimitDeps{
			Store: deps.Store, Snapshot: deps.UsageSnapshot, Switcher: deps.UsageSwitcher,
		}}
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agent-usage-limit/list", Capability: AgentUsageLimitCapability, Handler: svc.listHandler})
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agent-usage-limit/switch", Capability: AgentUsageLimitCapability, Handler: svc.switchHandler})
		announce(AgentUsageLimitCapability)
	}
	if deps.ModelInputs != nil {
		svc := &agentAccessDefaultsService{deps: AgentAccessDefaultsDeps{ModelInputs: deps.ModelInputs}}
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agent-model-inputs/list", Capability: AgentModelInputsCapability, Handler: svc.modelInputsList})
		announce(AgentModelInputsCapability)
	}
	if deps.UsageCredits != nil {
		svc := &usageCreditsService{deps: UsageCreditsDeps{Credits: deps.UsageCredits}}
		upsertRoute(Route{Method: "POST", Pattern: "/v1/usage-credits/list", Capability: UsageCreditsCapability, Handler: svc.listAccounts})
		announce(UsageCreditsCapability)
	}
	if deps.HostIdentity != nil {
		svc := &hostAdminService{deps: HostAdminDeps{Identity: deps.HostIdentity}}
		upsertRoute(Route{Method: "POST", Pattern: "/v1/admin/host/identity", Capability: HostAdminCapability, Handler: svc.identityUpdate, Admin: true})
		announce(HostAdminCapability)
	}
	if deps.HostAppearance != nil {
		svc := &hostAppearanceService{deps: HostAppearanceDeps{
			Updater: deps.HostAppearance, OnHostAppearanceChanged: deps.OnHostAppearanceChanged,
		}}
		upsertRoute(Route{Method: "POST", Pattern: HostAppearanceRoute, Capability: HostAppearanceCapability, Handler: svc.update, Admin: true})
		announce(HostAppearanceCapability)
	}
	if deps.SignalHomeReader != nil && deps.SignalHomeSetter != nil {
		svc := &hostSignalHomeService{deps: HostSignalHomeDeps{
			Reader: deps.SignalHomeReader, Setter: deps.SignalHomeSetter,
		}}
		upsertRoute(Route{Method: "POST", Pattern: HostSignalHomeSettingsRoute, Capability: HostSignalHomeCapability, Handler: svc.get})
		upsertRoute(Route{Method: "POST", Pattern: HostSignalHomeUpdateRoute, Capability: HostSignalHomeCapability, Handler: svc.update, Admin: true})
		announce(HostSignalHomeCapability)
	}

	// focus-use-v1 and agent-memory-source-v1: defs declared above,
	// deliberately never announced here (see the file header).
	return newlyAnnounced
}
