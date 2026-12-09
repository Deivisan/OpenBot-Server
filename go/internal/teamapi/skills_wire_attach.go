package teamapi

import (
	"context"
)

// SkillsTailWiring is the hoisted admin wiring for the skills-tail
// attach (lane skills_tail): it carries the single AdminDeps value
// the coordinator builds once (the literal daemon/admin.go passes
// to AddAdminRoutes) together with the SkillsTailDeps derived from
// it, so the skills-tail attach reuses the SAME store and skills
// configuration the admin list uses instead of a second literal
// that can drift. It exists so the daemon wiring is a one-liner
// after the misc-admin attach:
//
//	skillsWiring := teamapi.NewSkillsTailWiring(adminDeps)
//	// ... after WithMiscAdminCapabilities:
//	if attached := skillsWiring.Attach(d.router); len(attached) > 0 {
//		d.logf("daemon: skills tail attached: %v", attached)
//	}
//
// Derivation (NewSkillsTailWiring):
//
//   - SkillsMarketplace ← wired ONLY when Admin.Skills is complete
//     under the same gate AddAdminRoutes uses for the skills
//     routes (admin.go: Store != nil && LibraryRoot != "" &&
//     GitHub != nil && Learning != nil && Suggestions != nil,
//     shared via adminSkillsComplete); the factory rebuilds the
//     marketplace per request over the hoisted AdminDeps
//     (FeedbackMemoriesSkillsListerForAdmin — the same producer
//     skills.Marketplace.ListInstalledForChatTags backs the admin
//     list and the feedback_memories installed-skills route), and
//     a nil context is replaced with context.Background() so a
//     careless caller cannot panic the marketplace build.
//
// Nothing else is derived, on purpose:
//
//   - skill-problems-v1 / skills-events-v1 are NOT announced here.
//     AddAdminRoutes owns those announcements (same completeness
//     gate); this wiring only forwards them untouched via
//     WithSkillsTailCapabilities, which ensures their manifest
//     entries and never flips them.
//   - custom-agents-v1 is never announced (no spawner on this
//     host): the attach registers the gated 400 refusals only
//     where absent, preserving the misc-admin surface.
//
// The zero value is safe: Attach on SkillsTailWiring{} announces
// nothing by itself (no factory ⇒ installed-skills stays off
// unless a certified route already exists) and registers only
// the gated custom-agents refusals where absent. Build the
// wiring from the final hoisted AdminDeps value — the factory
// captures the value passed to NewSkillsTailWiring, exactly like
// FeedbackWiring.
type SkillsTailWiring struct {
	// Admin is the hoisted AdminDeps: pass this exact value to
	// AddAdminRoutes.
	Admin AdminDeps
	// Deps is the derived skills-tail attach input: pass it (or
	// Attach) to WithSkillsTailCapabilities.
	Deps SkillsTailDeps
}

// NewSkillsTailWiring derives the skills-tail deps from a hoisted
// AdminDeps. The marketplace factory is set only under the
// AddAdminRoutes completeness gate (adminSkillsComplete), so an
// incomplete admin value can never announce installed-skills
// without the real skills producer behind it.
func NewSkillsTailWiring(admin AdminDeps) SkillsTailWiring {
	wiring := SkillsTailWiring{Admin: admin}
	if adminSkillsComplete(admin) {
		captured := admin
		wiring.Deps.SkillsMarketplace = func(ctx context.Context) (FeedbackMemoriesSkillsLister, error) {
			if ctx == nil {
				ctx = context.Background()
			}
			return FeedbackMemoriesSkillsListerForAdmin(ctx, captured)
		}
	}
	return wiring
}

// Attach runs the skills-tail capability attach with the derived
// deps and returns what it announced, for the daemon log. It is
// idempotent because WithSkillsTailCapabilities is: a second call
// registers no duplicate route and simply re-evaluates the
// announcement (installed-skills is announced iff a factory is
// wired or a certified route already exists — e.g. from the
// feedback_memories attach over the same AdminDeps). A nil router
// attaches nothing.
func (w SkillsTailWiring) Attach(r *Router) []string {
	if r == nil {
		return nil
	}
	return r.WithSkillsTailCapabilities(w.Deps)
}
