// model-scoped-usage announcement (lane usage3): the baseline
// literal ModelScopedUsageCapability gates per-agent usage
// (GET /v1/agents/{id}/usage; without it the client answers
// {limits: []} locally, ipc agent-handlers.ts:561 — see
// baseline_caps_ext.go). Lane baseline left it as an ensured but
// unannounced def because neither usage route had a producer;
// lane usage2 added the routes behind the UsageExtSnapshotFunc
// seam, and lane usage3 delivered the real producer
// (internal/usage Reader.Snapshot, the OpenCode Go reader).
//
// WithModelScopedUsage announces the literal only when a snapshot
// seam is wired AND both usage routes are served, so the
// announced ⇒ routes-served invariant (Router.Validate) holds by
// construction. Call it once at startup, immediately after
// WithUsageExt, with the same seams WithUsageExt received. It is
// idempotent and order-independent against WithBaselineCapsExt
// (ensureCapabilityDefLocked merges refs without duplicating and
// never clears Announced).
package teamapi

// usage3ModelScopedUsageRefs is the pin route set of
// model-scoped-usage, identical to the deferred baseline def
// (baseline_caps_ext.go): the global and per-agent usage reads.
var usage3ModelScopedUsageRefs = []RouteRef{
	{Method: "GET", Path: "/v1/agents/usage"},
	{Method: "GET", Path: "/v1/agents/{id}/usage"},
}

// WithModelScopedUsage ensures the model-scoped-usage manifest
// entry and announces it when a snapshot producer is wired
// (snapshot or scoped seam non-nil, mirroring WithUsageExt's own
// announcement condition) and both usage routes carry handlers.
// It returns the capability names it announced (nil or
// ["model-scoped-usage"]) for the daemon to log.
func (r *Router) WithModelScopedUsage(snapshot UsageExtSnapshotFunc, scoped UsageExtScopedSnapshotFunc) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(ModelScopedUsageCapability, usage3ModelScopedUsageRefs)
	if snapshot == nil && scoped == nil {
		return nil
	}
	if !r.baselineRouteServedLocked("GET", "/v1/agents/usage") ||
		!r.baselineRouteServedLocked("GET", "/v1/agents/{id}/usage") {
		return nil
	}
	r.setAnnouncedLocked(ModelScopedUsageCapability)
	return []string{ModelScopedUsageCapability}
}
