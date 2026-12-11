package teamapi

import (
	"context"
	"reflect"
)

// Feedback-final capability attach for feedback-withdraw-v1,
// phone-feedback-v1, memory-changes-v1 and media-approval-choice-v1
// (fork pin 5221b9a; see docs/lanes/feedback_final.md). One attach,
// four honest gates — each capability announces only with its real
// producer wired (and, for memory-changes, the coordinator's
// projection certification):
//
//   - feedback-withdraw-v1: a present Store builds
//     FeedbackFinalWithdrawSource (store card resolution; GitHub
//     half nil today -> "signedOut", Bun headless parity). Announced
//     with a Store. Idempotent with the earlier
//     WithFeedbackMemoriesCapabilities attach: when the feedback
//     routes are already registered, the handlers are swapped to
//     carry this lane's seams instead of duplicated.
//   - phone-feedback-v1: NO sender exists on this host, so the
//     Phone seam stays gated (FeedbackFinalPhoneGate): nil or
//     typed-nil -> route registered, honest 400 after the Bun gates,
//     capability NOT announced. A real sender (present, non-typed-
//     nil) announces and serves — the gate, not a hope, decides.
//   - memory-changes-v1: announced only with a present
//     FeedbackFinalMemoryChangesWriter AND
//     MemoryChangesProjectionWired — the coordinator's certification
//     that the stamp writer is called per turn/review pass AND the
//     snapshot projection (ConversationMessage.MemoryChanges +
//     projectFeedbackFinalMemoryChangesRow switch) landed. The
//     manifest entry is always ensured so the guard keeps checking
//     it; without both halves it stays unannounced.
//   - media-approval-choice-v1: announced only with a present
//     (non-typed-nil) RoutExtMediaApprovalSource (the real registry
//     is FeedbackFinalMediaRegistry), a Store, and the five rout_ext
//     routes already registered (WithRoutExt first — the handler
//     swap reuses rout_ext's own handlers, single-sourced decode /
//     gates / error mapping). Without a registry the rout_ext
//     handlers stand untouched (honest 400) and nothing announces.
//
// Call once at startup after WithRoutExt (and after the existing
// feedback wiring, if kept — both orders converge: the swap above).
// A second call re-decides the same announcements and replaces
// (never duplicates) the upgraded handlers. Returns the capability
// names announced by this call, for the daemon to log.

// FeedbackFinalDeps is everything WithFeedbackFinalCapabilities
// needs. Every nil (or typed-nil) producer keeps its capability
// off; nothing is announced without its producer.
type FeedbackFinalDeps struct {
	// Store feeds the withdraw producer and the media handlers'
	// agent-existence gate.
	Store Store
	// WithdrawRemoteWithdraw / WithdrawRewriteWithdrawnCards are
	// the optional GitHub half of the withdraw producer (nil
	// today: "signedOut" headless parity).
	WithdrawRemoteWithdraw        func(ctx context.Context, issueNumber int64) (string, error)
	WithdrawRewriteWithdrawnCards func(ctx context.Context, threadID string, issueNumber int64) (int, error)
	// Phone is the phone-feedback sender seam. Nil (today: no
	// sender exists on this host) keeps phone-feedback-v1 gated
	// off behind the honest 400, unannounced.
	Phone PhoneFeedbackSource
	// MemoryChangesWriter is the stamp writer hook
	// (*SQLStore in production).
	MemoryChangesWriter FeedbackFinalMemoryChangesWriter
	// MemoryChangesProjectionWired certifies the coordinator wired
	// the stamp call sites (turn lifecycle / memory review job)
	// and the snapshot projection. memory-changes-v1 announces
	// only with writer + this flag.
	MemoryChangesProjectionWired bool
	// MediaApproval is the media-approval registry
	// (*FeedbackFinalMediaRegistry in production).
	MediaApproval RoutExtMediaApprovalSource
}

// WithFeedbackFinalCapabilities attaches the four surfaces per the
// file header and returns what it announced.
func (r *Router) WithFeedbackFinalCapabilities(deps FeedbackFinalDeps) []string {
	if r == nil {
		return nil
	}
	announced := []string{}
	addAnnounced := func(name string) {
		for _, existing := range announced {
			if existing == name {
				return
			}
		}
		announced = append(announced, name)
	}

	phone, phonePresent := FeedbackFinalPhoneGate(deps.Phone)
	storePresent := feedbackFinalPresent(deps.Store)
	var withdraw FeedbackWithdrawSource
	if storePresent {
		withdraw = NewFeedbackFinalWithdrawSource(deps.Store, deps.WithdrawRemoteWithdraw, deps.WithdrawRewriteWithdrawnCards)
	}

	// Feedback routes: keyed on ROUTE presence, not def presence —
	// WithRoutExt pre-ensures both feedback defs (rout_ext.go), which
	// makes WithFeedbackRoutes an early-return no-op, so this attach
	// registers/upgrades the two routes itself (the handlers are
	// feedback_routes.go's own, single-sourced). The gated phone seam
	// rides as a nil interface until a real sender exists; a nil
	// withdraw seam answers the honest 404/400 behind the gates.
	r.mu.Lock()
	svc := &feedbackRoutesService{deps: FeedbackRoutesDeps{
		Store:    deps.Store,
		Withdraw: withdraw,
		Phone:    phone,
	}}
	feedbackUpsert := func(route Route) {
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i] = route
				return
			}
		}
		r.routes = append(r.routes, route)
	}
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case FeedbackWithdrawRoute:
			if storePresent {
				r.routes[i].Handler = svc.withdraw
			}
		case PhoneFeedbackRoute:
			if phonePresent {
				r.routes[i].Handler = svc.sendPhoneFeedback
			}
		}
	}
	if storePresent || phonePresent {
		if !r.hasRouteLocked("POST", FeedbackWithdrawRoute) {
			feedbackUpsert(Route{Method: "POST", Pattern: FeedbackWithdrawRoute, Capability: FeedbackWithdrawCapability, Handler: svc.withdraw})
		}
		if !r.hasRouteLocked("POST", PhoneFeedbackRoute) {
			feedbackUpsert(Route{Method: "POST", Pattern: PhoneFeedbackRoute, Capability: PhoneFeedbackCapability, Handler: svc.sendPhoneFeedback})
		}
	}
	if storePresent {
		addAnnounced(FeedbackWithdrawCapability)
	}
	if phonePresent {
		addAnnounced(PhoneFeedbackCapability)
	}
	r.mu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	// Defs first, announcements second: setAnnouncedLocked on a def
	// that does not exist yet is a no-op, and ensureCapabilityDefLocked
	// would then create it unannounced.
	r.ensureCapabilityDefLocked(FeedbackWithdrawCapability, []RouteRef{{Method: "POST", Path: FeedbackWithdrawRoute}})
	r.ensureCapabilityDefLocked(PhoneFeedbackCapability, []RouteRef{{Method: "POST", Path: PhoneFeedbackRoute}})
	if storePresent {
		r.setAnnouncedLocked(FeedbackWithdrawCapability)
	}
	if phonePresent {
		r.setAnnouncedLocked(PhoneFeedbackCapability)
	}

	// memory-changes-v1: manifest entry ensured; announced only
	// with writer + projection certification.
	r.ensureCapabilityDefLocked(MemoryChangesCapability, nil)
	if feedbackFinalPresent(deps.MemoryChangesWriter) && deps.MemoryChangesProjectionWired {
		r.setAnnouncedLocked(MemoryChangesCapability)
		addAnnounced(MemoryChangesCapability)
	}

	// media-approval-choice-v1: def ensured with its five route
	// refs; handlers swapped onto the registry only when the
	// rout_ext routes are already serving.
	mediaRefs := make([]RouteRef, 0, len(mediaTailMediaApprovalRoutes))
	for _, path := range mediaTailMediaApprovalRoutes {
		mediaRefs = append(mediaRefs, RouteRef{Method: "POST", Path: path})
	}
	r.ensureCapabilityDefLocked(RoutExtMediaApprovalChoiceCapability, mediaRefs)
	if feedbackFinalPresent(deps.MediaApproval) && storePresent && r.feedbackFinalMediaRoutesPresentLocked() {
		svc := &routExtService{store: deps.Store, deps: RoutExtDeps{MediaApproval: deps.MediaApproval}}
		handlers := map[string]Handler{
			mediaTailMediaApprovalRoutes[0]: svc.routExtMediaRead,
			mediaTailMediaApprovalRoutes[1]: svc.routExtMediaRespond,
			mediaTailMediaApprovalRoutes[2]: svc.routExtMediaHold,
			mediaTailMediaApprovalRoutes[3]: svc.routExtMediaMutedSet,
			mediaTailMediaApprovalRoutes[4]: svc.routExtMediaMutedRead,
			// credits-hold-own-v1 (v0.88): same registry-backed
			// swap; the route itself is registered by WithRoutExt.
			"/v1/agent-approvals/media/hold/own": svc.routExtMediaHoldOwn,
		}
		for i := range r.routes {
			if handler, ok := handlers[r.routes[i].Pattern]; ok && r.routes[i].Method == "POST" {
				r.routes[i].Handler = handler
			}
		}
		r.setAnnouncedLocked(RoutExtMediaApprovalChoiceCapability)
		addAnnounced(RoutExtMediaApprovalChoiceCapability)
		r.ensureCapabilityDefLocked(RoutExtCreditsHoldOwnCapability, []RouteRef{
			{Method: "POST", Path: "/v1/agent-approvals/media/hold/own"},
		})
		r.setAnnouncedLocked(RoutExtCreditsHoldOwnCapability)
		addAnnounced(RoutExtCreditsHoldOwnCapability)
	}

	return announced
}

// feedbackFinalMediaRoutesPresentLocked reports whether all five
// media-approval routes are already registered. Caller holds r.mu.
func (r *Router) feedbackFinalMediaRoutesPresentLocked() bool {
	for _, path := range mediaTailMediaApprovalRoutes {
		if !r.hasRouteLocked("POST", path) {
			return false
		}
	}
	return true
}

// feedbackFinalPresent reports whether an injected producer is
// really there, including the typed-nil case (a nil *T stored in an
// interface is not == nil and must not announce or panic on first
// use).
func feedbackFinalPresent(v any) bool {
	if v == nil {
		return false
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return !value.IsNil()
	default:
		return true
	}
}
