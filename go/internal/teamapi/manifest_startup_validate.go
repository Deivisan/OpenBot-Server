// Startup manifest validation (manifest_audit.md furo 1): Router.Validate
// only ever ran in tests, while Capabilities silently drops an announced
// capability whose routes lack a handler. A flip of Announced=true with no
// producer therefore vanished from /v1/compatibility with no alarm.
//
// StartupValidation is the startup gate for that hole. It is read-only: it
// announces nothing, flips nothing and mutates no route or def, so the
// Capabilities filtering keeps its current behaviour. It only reports,
// collecting EVERY problem (Validate stops at the first):
//
//   - an announced capability whose route exists but has no handler
//     ("has no handler", the Validate wording);
//   - an announced capability whose route ref matches no route in the
//     table at all ("is unknown");
//   - a route registered more than once (exact Method+Pattern): the
//     second entry is dead, dispatch is first-match-wins.
//
// Deliberately NOT reported, so gated manifest entries keep working:
//
//   - unannounced defs (deferred/gated capabilities in the
//     baseline_caps_ext.go sense): their pin route sets routinely point
//     at routes that do not exist yet or have no handler — that is the
//     honest "known but unserved" state, not a startup failure;
//   - announced zero-route defs (markers such as
//     capability-baseline-v1 or the attachment literals): vacuously
//     served, exactly as in Validate/Capabilities;
//   - overlapping-but-distinct patterns (a literal route shadowing a
//     {param} route is intentional: lookupLocked prefers exact).
//
// Route resolution reuses lookupLocked, so the verdict is identical to
// Validate's: a ref carrying a concrete id matches a {param} pattern,
// and an exact static pattern wins over a parameterized one.
package teamapi

import (
	"errors"
	"fmt"
)

// StartupValidation validates a fully attached router for startup: every
// announced capability must resolve each of its route refs to a served
// handler, and no route may be registered twice. It returns nil for a
// consistent manifest, or an error joining one line per problem (see the
// file header). A nil router is an error, never a panic, so a wiring bug
// that hands over a typed nil *Router fails loudly instead of crashing.
//
// The coordinator calls it once, at the very end of daemon.New, after
// AttachAdmin (the last attach), and treats a non-nil error as fatal:
//
//	if err := teamapi.StartupValidation(d.router); err != nil {
//		return nil, fmt.Errorf("daemon: %w", err)
//	}
func StartupValidation(router *Router) error {
	return router.ValidateAnnounced()
}

// ValidateAnnounced is StartupValidation as a method, for call sites that
// already hold the router. See StartupValidation for the rules; the
// receiver may be nil (typed-nil safe).
func (r *Router) ValidateAnnounced() error {
	if r == nil {
		return errors.New("teamapi: startup validation: nil router")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	var problems []error

	// Duplicate routes: exact Method+Pattern registered more than once.
	// lookupLocked returns the first exact match, so later entries can
	// never serve and usually mean a double attach (the upsert-style
	// attaches that replace in place are the correct shape).
	seen := make(map[RouteRef]int, len(r.routes))
	for _, route := range r.routes {
		key := RouteRef{Method: route.Method, Path: route.Pattern}
		seen[key]++
		if seen[key] == 2 {
			problems = append(problems, fmt.Errorf(
				"duplicate route %s %s (registered more than once)",
				route.Method, route.Pattern))
		}
	}

	// Announced capabilities must be fully served. Unannounced (gated)
	// defs are skipped entirely: unknown refs and handler-less routes
	// are their expected state until a producer lands.
	for _, def := range r.defs {
		if !def.Announced {
			continue
		}
		for _, ref := range def.Routes {
			route, _, _ := r.lookupLocked(ref.Method, ref.Path)
			switch {
			case route.Pattern == "":
				problems = append(problems, fmt.Errorf(
					"capability %q announced but route %s %s is unknown (no route in table)",
					def.Name, ref.Method, ref.Path))
			case route.Handler == nil:
				problems = append(problems, fmt.Errorf(
					"capability %q announced but route %s %s has no handler",
					def.Name, ref.Method, ref.Path))
			}
		}
	}

	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	return nil
}
