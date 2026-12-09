package teamapi

import (
	"context"
)

// FeedbackWiring is the hoisted admin wiring for the
// feedback_memories attach: it carries the single AdminDeps value
// the coordinator builds once (the literal daemon/admin.go passes
// to AddAdminRoutes today) together with the FeedbackMemoriesDeps
// derived from it, so the feedback attach reuses the SAME store,
// vault and skills configuration instead of a second literal that
// can drift.
//
// Derivation (NewFeedbackWiring):
//   - Store  ← Admin.Store (nil keeps feedback-withdraw-v1 off)
//   - Vault  ← Admin.Vault (nil keeps vault-member-save-v1 off;
//     Bun announces it iff the vault service is present)
//   - SkillsMarketplace ← wired ONLY when Admin.Skills is complete
//     under the same gate AddAdminRoutes uses for the skills
//     routes (admin.go: Store != nil && LibraryRoot != "" &&
//     GitHub != nil && Learning != nil && Suggestions != nil);
//     the factory rebuilds the marketplace per request over the
//     hoisted AdminDeps (FeedbackMemoriesSkillsListerForAdmin),
//     and a nil context is replaced with context.Background() so
//     a careless caller cannot panic the marketplace build.
//   - QuietTurnEmitted ← the caller's explicit certification
//     (see below); this helper never sets it on its own.
//
// QuietTurnEmitted is the one field the helper refuses to infer:
// announcing quiet-turn-v1 claims the wire carries
// quiet-turn-completed events, which is true only after the
// coordinator wires FeedbackWireProjectTurnEventForPeer (internal/
// remote/feedback_wire_quiet.go) into EmitTurnEvent. Pass true
// only together with that line; passing false keeps the capability
// ensured-but-unannounced (honest), whatever the other deps hold.
//
// The zero value is safe: Attach on FeedbackWiring{} announces
// nothing and attaches no route. Build the wiring from the final
// hoisted AdminDeps value — the marketplace factory captures the
// value passed to NewFeedbackWiring.
type FeedbackWiring struct {
	// Admin is the hoisted AdminDeps: pass this exact value to
	// AddAdminRoutes.
	Admin AdminDeps
	// Deps is the derived feedback/memories attach input: pass
	// it (or Attach) to WithFeedbackMemoriesCapabilities.
	Deps FeedbackMemoriesDeps
}

// NewFeedbackWiring derives the feedback/memories deps from a
// hoisted AdminDeps. quietTurnWired certifies that the emitter
// wiring (remote EmitTurnEvent composing the quiet projector) has
// landed; it is forwarded verbatim to Deps.QuietTurnEmitted.
func NewFeedbackWiring(admin AdminDeps, quietTurnWired bool) FeedbackWiring {
	wiring := FeedbackWiring{
		Admin: admin,
		Deps: FeedbackMemoriesDeps{
			Store:            admin.Store,
			Vault:            admin.Vault,
			QuietTurnEmitted: quietTurnWired,
		},
	}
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

// adminSkillsComplete mirrors the skills-route gate in
// AddAdminRoutes (admin.go): the marketplace factory is a real
// producer only when the admin skills surface is fully wired.
func adminSkillsComplete(admin AdminDeps) bool {
	return admin.Store != nil && admin.Skills.LibraryRoot != "" &&
		admin.Skills.GitHub != nil && admin.Skills.Learning != nil &&
		admin.Skills.Suggestions != nil
}

// Attach runs the feedback/memories capability attach with the
// derived deps and returns what it announced, for the daemon log.
func (w FeedbackWiring) Attach(r *Router) []string {
	if r == nil {
		return nil
	}
	return r.WithFeedbackMemoriesCapabilities(w.Deps)
}
