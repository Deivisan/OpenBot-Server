package teamapi

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// Attach helper for the live-activity registration routes and
// the push-notification-workflows-v1 announcement (the routes,
// store and producer landed in the push_live_activity lane;
// WithLiveActivityCapabilities is their attach surface). This
// file adds only the wiring policy the coordinator needs at the
// daemon site, with honest flags:
//
//   - live-activity-push-v1 / live-activity-push-android-v1 are
//     NEVER announced here: the native producer (Dynamic Island
//     coordinator + live-activity relay sender) does not exist
//     in this host, and Bun headless likewise announces neither
//     (liveActivityPush unwired, liveActivityShows false). The
//     routes serve and persist registrations regardless — the
//     per-request capability gate is unchanged.
//   - push-notification-workflows-v1 is announced only when a
//     WorkflowFinishedHook is actually wired (non-nil): route
//     presence is not a producer, and announcing without the
//     workflow-finish call site would advertise notices that
//     never arrive. A nil hook (no push service, no producer)
//     keeps the marker off.
//
// The route table entries and capability defs themselves live
// in shared files (tasks.go / teamapi.go) and are listed as
// coordinator lines in the lane report; without them this
// attach is a harmless no-op over absent routes.

// PushWireAttachDeps is the attach surface for WithPushWire.
// Store is the loaded live-activity registration store (nil
// disables the attach entirely, mirroring
// WithLiveActivityCapabilities). WorkflowHook is the hook from
// NewPushWireWorkflowHook; nil keeps
// push-notification-workflows-v1 unannounced.
type PushWireAttachDeps struct {
	Store        *push.LiveActivityStore
	WorkflowHook WorkflowFinishedHook
}

// PushWireAttachResult reports what the attach actually did, so
// the daemon log line is evidence, not hope. Attached is true
// when a store was attached (routes present or not — the same
// honesty boundary as WithLiveActivityCapabilities).
// AnnouncedWorkflows mirrors the def after the attach (false
// when the def is absent: the coordinator def line has not
// landed). LiveActivityAnnounced is always false by policy
// (see the file header); it exists so a future producer flip
// is a one-line, greppable change.
type PushWireAttachResult struct {
	Attached              bool
	AnnouncedWorkflows    bool
	LiveActivityAnnounced bool
}

// WithPushWire attaches the live-activity routes and applies
// the announcement policy above. Call once at startup, after
// the push service exists and the workflow hook is built, and
// after (or independent of) the coordinator route/def lines.
func (r *Router) WithPushWire(deps PushWireAttachDeps) PushWireAttachResult {
	if deps.Store == nil {
		return PushWireAttachResult{}
	}
	r.WithLiveActivityCapabilities(LiveActivityDeps{
		Store:             deps.Store,
		AnnounceWorkflows: deps.WorkflowHook.Ready(),
	})
	return PushWireAttachResult{
		Attached:              true,
		AnnouncedWorkflows:    deps.WorkflowHook.Ready() && r.pushWireAnnounced(PushNotificationWorkflowsCapability),
		LiveActivityAnnounced: false,
	}
}

// pushWireAnnounced reports whether the named capability def
// exists and is announced right now.
func (r *Router) pushWireAnnounced(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, def := range r.defs {
		if def.Name == name {
			return def.Announced
		}
	}
	return false
}

// HiddenSetSnapshot returns a fresh copy of the router's
// user-hidden agent set (nil when no hidden store is attached).
// It is the read seam PushWireWorkflowDeps.HiddenSet needs at
// the daemon site, where the hidden store itself is a local of
// AttachAdmin: the hook re-reads it per finished step, so a
// hide/unhide reflects on the next notice. The returned map is
// a copy the caller may mutate freely.
func (r *Router) HiddenSetSnapshot() map[string]bool {
	set := r.hiddenSet()
	if set == nil {
		return nil
	}
	out := make(map[string]bool, len(set))
	for id, hidden := range set {
		out[id] = hidden
	}
	return out
}

// NewPushWireLiveActivityStore builds the live-activity store
// for path and Loads it (a missing file yields an empty loaded
// store, the FileStore semantics). A load error is returned
// for the caller to log — the daemon serves without the routes
// rather than failing boot, matching its other store loads.
func NewPushWireLiveActivityStore(path string) (*push.LiveActivityStore, error) {
	store := push.NewLiveActivityStore(path)
	if err := store.Load(); err != nil {
		return nil, err
	}
	return store, nil
}
