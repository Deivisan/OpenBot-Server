// Skills-tail capability attach (lane skills_tail): closes
// installed-skills, revalidates skill-problems-v1 / skills-events-v1
// and keeps custom-agents-v1 on its honest gated refusal. Fork pin
// 5221b9a222; audit summary:
//
//   - installed-skills: semantic-tags marker
//     (TEAM_SEMANTIC_TAGS_CAPABILITY, current.ts:357) with HTTP face
//     GET /v1/agents/{id}/skills (route-agents.ts:289-292 ->
//     skills.listInstalledForChatTags(agentId, {problems:
//     capabilities.has(SKILL_PROBLEMS_CAPABILITY)})). The Bun
//     #servedCapabilities switch has no case for the marker
//     (default-true) and the headless host passes the real
//     SkillMarketplaceService (main.ts:1160), so Bun announces it
//     with a live producer. The Go producer
//     (skills.Marketplace.ListInstalledForChatTags) and the route
//     (feedback_memories_caps.go, lane feedback_memories) already
//     exist, but daemon AttachAdmin never calls that attach, so
//     the capability stays off in the shipped host. This attach is
//     the skills-owned wiring point: it registers the same route
//     (reusing the feedback_memories handler -- one handler, no
//     duplicate surface) and announces installed-skills ONLY when
//     a marketplace factory is wired (route + producer + test).
//   - skill-problems-v1: no HTTP route of its own; problems ride
//     in the installed-skill `problem` field (skills-admin-v1.ts)
//     of the admin list and of the installed-skills route above
//     (included only for peers claiming the capability, Bun
//     route-agents.ts:290). Producer is real; announcement stays
//     owned by AddAdminRoutes (admin.go), which flips it together
//     with the other skills capabilities once the full skills deps
//     are attached. This attach only ensures the manifest entry
//     exists and never flips it, so it cannot announce problems
//     without the admin list behind them -- and never un-announces
//     what AddAdminRoutes already claimed.
//   - skills-events-v1: event-only (skills-changed {agentId},
//     skills-events-v1.ts). Bun gates it on options.skills
//     (team-api-server.ts:3743); the Go producer is real
//     (AdminDeps.OnSkillsChanged -> daemon.emitSkillsChanged ->
//     remoteGlue.EmitMap, wired in daemon/admin.go). Same policy
//     as problems: ensured here, announced only by AddAdminRoutes.
//   - custom-agents-v1: no spawner on this host. Bun headless
//     never passes admin.customAgents, so #servedCapabilities
//     gates it off (team-api-server.ts:3693) and the route answers
//     the named 400 before requireAdmin (route-custom-agents.ts).
//     The Go host already registers exactly that refusal via
//     WithMiscAdminCapabilities (lane misc_admin, wired in the
//     daemon). This attach never announces it and registers the
//     gated refusals only when they are absent, so a router wired
//     without misc_admin still answers the honest 400 instead of
//     404. Activation (when a spawner lands): replace the refusal
//     routes with handlers over the spawner, flip them Admin (the
//     Bun requireAdmin), and announce there -- not here.
//
// Ordering: call AFTER AddAdminRoutes and WITHMiscAdminCapabilities
// (the daemon order in AttachAdmin). WithMiscAdminCapabilities
// appends its gated routes unconditionally; this attach checks
// hasRouteLocked before adding any route, so in that order nothing
// duplicates. Both attaches are otherwise idempotent: a second
// WithSkillsTailCapabilities call re-evaluates the announcement
// without duplicating routes or defs.
package teamapi

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

// SkillsTailInstalledSkillsRoute is the installed-skills HTTP face
// (route-agents.ts GET skills action). It is the same route the
// feedback_memories attach serves; the alias keeps the skills tail
// self-describing without a second path constant in the contract.
const SkillsTailInstalledSkillsRoute = FeedbackMemoriesInstalledSkillsRoute

// SkillsTailCustomAgentsRoutes are the custom-agents-v1 paths
// (custom-agents-v1.ts CUSTOM_AGENTS_ROUTES), kept in contract
// order for the gated-refusal registration below.
var SkillsTailCustomAgentsRoutes = []string{
	"/v1/admin/custom-agents/list",
	"/v1/admin/custom-agents/save",
	"/v1/admin/custom-agents/delete",
}

// SkillsTailDeps is everything WithSkillsTailCapabilities needs.
// A nil SkillsMarketplace keeps installed-skills off (no route, no
// announcement) unless the feedback_memories attach already
// registered the route with a factory, in which case the producer
// exists and the announcement simply confirms it.
type SkillsTailDeps struct {
	// SkillsMarketplace builds the installed-skills lister per
	// request (*skills.Marketplace satisfies the seam). Production
	// wiring: teamapi.FeedbackMemoriesSkillsListerForAdmin over the
	// same AdminDeps values passed to AddAdminRoutes.
	SkillsMarketplace func(ctx context.Context) (FeedbackMemoriesSkillsLister, error)
}

// WithSkillsTailCapabilities ensures the manifest entries of the
// four tail capabilities, registers the installed-skills route and
// announces installed-skills when a producer is wired, and keeps
// custom-agents-v1 on its gated refusal (never announced). It
// returns the capability names it announced, for the daemon to
// log. skill-problems-v1 and skills-events-v1 are deliberately
// NOT announced here: AddAdminRoutes owns those announcements
// (see the file header).
func (r *Router) WithSkillsTailCapabilities(deps SkillsTailDeps) []string {
	announced := []string{}

	r.mu.Lock()
	defer r.mu.Unlock()

	// Manifest entries (idempotent; refs merge without duplicating).
	r.ensureCapabilityDefLocked(InstalledSkillsCapability, []RouteRef{
		{Method: "GET", Path: SkillsTailInstalledSkillsRoute},
	})
	r.ensureCapabilityDefLocked(skills.CapabilityProblems, nil)
	r.ensureCapabilityDefLocked(skills.CapabilityEvents, nil)
	customRefs := make([]RouteRef, 0, len(SkillsTailCustomAgentsRoutes))
	for _, path := range SkillsTailCustomAgentsRoutes {
		customRefs = append(customRefs, RouteRef{Method: "POST", Path: path})
	}
	r.ensureCapabilityDefLocked(CustomAgentsCapability, customRefs)

	// custom-agents-v1: gated refusals only where absent (the
	// misc_admin attach normally registers them first). The
	// capability is never announced here -- no spawner exists.
	for _, path := range SkillsTailCustomAgentsRoutes {
		if !r.hasRouteLocked("POST", path) {
			r.routes = append(r.routes, Route{
				Method:     "POST",
				Pattern:    path,
				Capability: CustomAgentsCapability,
				Handler:    gatedRefusalHandler(customAgentsUnavailableMessage),
			})
		}
	}

	// installed-skills: announce only with route + producer. A
	// pre-existing route can only come from the feedback_memories
	// attach, which registers it exclusively with a factory, so
	// its presence certifies the producer; otherwise a wired
	// factory registers the route now (first attach wins).
	hasRoute := r.hasRouteLocked("GET", SkillsTailInstalledSkillsRoute)
	switch {
	case deps.SkillsMarketplace != nil:
		if !hasRoute {
			r.routes = append(r.routes, Route{
				Method:     "GET",
				Pattern:    SkillsTailInstalledSkillsRoute,
				Capability: InstalledSkillsCapability,
				Handler:    feedbackMemoriesInstalledSkillsHandler(deps.SkillsMarketplace),
			})
		}
		r.setAnnouncedLocked(InstalledSkillsCapability)
		announced = append(announced, InstalledSkillsCapability)
	case hasRoute:
		r.setAnnouncedLocked(InstalledSkillsCapability)
		announced = append(announced, InstalledSkillsCapability)
	}

	return announced
}
