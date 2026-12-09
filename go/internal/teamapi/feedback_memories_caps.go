package teamapi

import (
	"context"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Feedback/memories/skills capability attach for the seven
// dispositions of docs/lanes/feedback_memories.md (fork pin
// 5221b9a). Summary of the audit this file encodes:
//
//   - feedback-withdraw-v1: route+seam in feedback_routes.go; the
//     producer is FeedbackMemoriesWithdrawSource (store card
//     resolution; GitHub half absent ⇒ signedOut, Bun headless
//     parity). Announced when a Store is wired.
//   - phone-feedback-v1: route registered by WithFeedbackRoutes,
//     but no sender exists on this host (no feedback approval
//     holds carry a phone slot), so the Phone seam stays nil, the
//     route answers the honest 400 `unsupported` after its gates,
//     and the capability is NOT announced.
//   - memory-changes-v1: the pure projection exists
//     (RoutExtWithConversationMemoryChanges, rout_ext.go) but no
//     Go writer stamps per-message memoryChanges (the turn driver
//     never collects staged memory outcomes; the memory review job
//     writes none). No producer ⇒ manifest entry ensured,
//     unannounced. Activation: a per-turn memory-outcome stamp in
//     the driver, then wire the projection into the snapshot path.
//   - vault-member-save-v1: marker with no routes of its own. Bun
//     announces it iff the vault service is present
//     (team-api-server.ts #servedCapabilities); the producer
//     (SaveVaultTypedLoginForMember + VaultMemberSaveAllowed,
//     vault_import_member_save.go) and its wire route
//     (POST /v1/browser-secrets/respond-and-save, browser_empty.go
//     — honest 409 inactive while no pending-secret registry
//     exists, exactly like the Bun headless host whose browser
//     host never produces a secret request) both exist and are
//     tested. Announced when a vault is wired.
//   - installed-skills: semantic-tags marker whose HTTP face is
//     GET /v1/agents/{id}/skills (route-agents.ts →
//     listInstalledForChatTags). The Go producer
//     (skills.Marketplace.ListInstalledForChatTags) exists; this
//     file adds the route. Announced when a marketplace factory
//     is wired.
//   - quiet-turn-v1: emitter projector in
//     feedback_memories_quiet.go; announced only when
//     QuietTurnEmitted certifies the coordinator wired it into
//     remote.EmitTurnEvent (the announcement claims the wire
//     carries the dedicated event). Manifest entry ensured here.
//   - hermes-import-v1: already owned by agent_tail_caps.go
//     (announced only with a HermesCreator; no agent-create
//     producer exists on this host, so it stays off). Untouched.

// FeedbackMemoriesSkillsLister is the installed-skills producer
// seam: *skills.Marketplace satisfies it.
type FeedbackMemoriesSkillsLister interface {
	ListInstalledForChatTags(agentID string, includeProblems bool) ([]skills.InstalledSkill, error)
}

// FeedbackMemoriesSkillsListerForAdmin builds the production
// lister over an AdminDeps (the same marketplace the admin skills
// routes use, rebuilt per call so roster changes are visible).
// Coordinator wiring:
//
//	SkillsMarketplace: func(ctx context.Context) (teamapi.FeedbackMemoriesSkillsLister, error) {
//	    return teamapi.FeedbackMemoriesSkillsListerForAdmin(ctx, adminDeps)
//	}
func FeedbackMemoriesSkillsListerForAdmin(ctx context.Context, deps AdminDeps) (FeedbackMemoriesSkillsLister, error) {
	return deps.marketplace(ctx)
}

// FeedbackMemoriesDeps is everything WithFeedbackMemoriesCapabilities
// needs. Each nil field keeps its capability off (route absent or
// manifest-only, per the header audit); nothing is announced
// without its producer.
type FeedbackMemoriesDeps struct {
	// Store feeds the feedback-withdraw producer (and the
	// feedback routes' agent-existence gate).
	Store Store
	// Vault gates the vault-member-save-v1 announcement (Bun:
	// announced iff the vault service is present).
	Vault *vault.Vault
	// SkillsMarketplace builds the installed-skills lister per
	// request. Nil ⇒ no route, capability unannounced.
	SkillsMarketplace func(ctx context.Context) (FeedbackMemoriesSkillsLister, error)
	// QuietTurnEmitted certifies that the coordinator wired
	// FeedbackMemoriesProjectQuietTurnForPeer into the turn-event
	// emitter (remote.Glue.EmitTurnEvent). The capability is
	// announced only with this flag: announcing it claims the wire
	// carries quiet-turn-completed events, which is true only
	// once that one emitter line lands.
	QuietTurnEmitted bool
}

// WithFeedbackMemoriesCapabilities attaches the lane's surfaces:
// the feedback routes (withdraw announced with a Store; phone
// route registered but never announced here), the installed-skills
// route (announced with a marketplace factory), and the
// vault-member-save-v1 announcement (vault present). It ensures
// the memory-changes-v1 and quiet-turn-v1 manifest entries exist
// unannounced so the guard keeps checking them. Call it once at
// startup; a second call is a no-op for the routes and simply
// re-evaluates the announcements. It returns the capability names
// it announced, for the daemon to log.
func (r *Router) WithFeedbackMemoriesCapabilities(deps FeedbackMemoriesDeps) []string {
	announced := []string{}

	if deps.Store != nil {
		announced = append(announced, r.WithFeedbackRoutes(FeedbackRoutesDeps{
			Store: deps.Store,
			Withdraw: &FeedbackMemoriesWithdrawSource{
				Store: deps.Store,
			},
			// Phone stays nil on purpose: no sender exists on
			// this host, so phone-feedback-v1 is not announced
			// and the route answers the honest 400.
		})...)
	}

	r.mu.Lock()
	r.ensureCapabilityDefLocked(MemoryChangesCapability, nil)
	r.ensureCapabilityDefLocked(QuietTurnCapability, nil)
	if deps.QuietTurnEmitted {
		r.setAnnouncedLocked(QuietTurnCapability)
		announced = append(announced, QuietTurnCapability)
	}
	r.ensureCapabilityDefLocked(VaultMemberSaveCapability, nil)
	installedRefs := []RouteRef{{Method: "GET", Path: FeedbackMemoriesInstalledSkillsRoute}}
	r.ensureCapabilityDefLocked(InstalledSkillsCapability, installedRefs)
	if deps.Vault != nil {
		r.setAnnouncedLocked(VaultMemberSaveCapability)
		announced = append(announced, VaultMemberSaveCapability)
	}
	if deps.SkillsMarketplace != nil {
		if !r.hasRouteLocked("GET", FeedbackMemoriesInstalledSkillsRoute) {
			r.routes = append(r.routes, Route{
				Method:     "GET",
				Pattern:    FeedbackMemoriesInstalledSkillsRoute,
				Capability: InstalledSkillsCapability,
				Handler:    feedbackMemoriesInstalledSkillsHandler(deps.SkillsMarketplace),
			})
		}
		r.setAnnouncedLocked(InstalledSkillsCapability)
		announced = append(announced, InstalledSkillsCapability)
	}
	r.mu.Unlock()

	return announced
}

// FeedbackMemoriesInstalledSkillsRoute is the installed-skills HTTP
// face (route-agents.ts GET skills action).
const FeedbackMemoriesInstalledSkillsRoute = "/v1/agents/{id}/skills"

// hasRouteLocked reports whether method+pattern is already
// registered. Caller holds r.mu.
func (r *Router) hasRouteLocked(method, pattern string) bool {
	for _, route := range r.routes {
		if route.Method == method && route.Pattern == pattern {
			return true
		}
	}
	return false
}

// feedbackMemoriesInstalledSkillsHandler serves
// GET /v1/agents/{id}/skills -> [InstalledSkill], mirroring Bun
// route-agents.ts: the problems field rides only when the peer
// claimed skill-problems-v1 (Bun: capabilities.has(
// SKILL_PROBLEMS_CAPABILITY)); a hidden agent answers 404 (the
// peer must not learn it exists); an unknown agent answers the
// marketplace's 404. The marker capability itself is not gated
// here — Bun serves the route regardless and the app only calls
// it when the host announces installed-skills.
func feedbackMemoriesInstalledSkillsHandler(factory func(ctx context.Context) (FeedbackMemoriesSkillsLister, error)) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		if agentID == "" || req.HiddenAgents[agentID] {
			return Result{}, errAgentNotFound()
		}
		lister, err := factory(ctx)
		if err != nil {
			return Result{}, err
		}
		if lister == nil {
			return Result{Status: http.StatusOK, Body: []skills.InstalledSkill{}}, nil
		}
		problems := PromptsExtPeerHasCapability(req.Peer, skills.CapabilityProblems)
		list, err := lister.ListInstalledForChatTags(agentID, problems)
		if err != nil {
			return Result{}, skillsErr(err)
		}
		if list == nil {
			list = []skills.InstalledSkill{}
		}
		return Result{Status: http.StatusOK, Body: list}, nil
	}
}
