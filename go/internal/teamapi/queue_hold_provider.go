package teamapi

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Split announcer for queue-hold-v1 / queue-hold-sign-in-v1 backed by
// a real provider-lifecycle source (lane queue_hold_provider; the
// source itself lives in internal/turns as QueueHoldProviderSource).
//
// The two capabilities have DIFFERENT producers on this host, so they
// announce independently here:
//
//   - queue-hold-v1 (provider-restart): the turns source classifies
//     transport-death turn failures (the ACP process died and the
//     client's internal restart-retry also failed, or spawn failed)
//     and raises the hold through queue.LifecycleFinal. Real,
//     event-fed producer — announces when the source reports wired.
//   - queue-hold-sign-in-v1: the ACP client exposes no auth signal
//     at all (no method, code, or stopReason), so sign-in announces
//     ONLY when the source carries a configured seam behind real
//     provider wording/state (captured needles or an auth probe).
//     Default wiring never announces it.
//
// WithQueueLookupFinal's pull path flips both names together
// whenever LifecycleFinalDeps.Providers is non-nil. The coordinator
// therefore picks ONE announcer per wiring:
//
//   - Push (default): Providers stays nil in LifecycleFinalDeps, the
//     turns source pushes transitions into the final's
//     Restart/SignInRequired/Recover, and the coordinator calls
//     WithQueueHoldProvider(source) to flip per-arm. Calling
//     WithQueueLifecycleFinal too is harmless (it flips nothing for
//     holds when Providers is nil).
//   - Pull: Providers is the turns source and WithQueueLifecycleFinal
//     flips both — honest ONLY when the sign-in seam is configured.
//     Do not also expect WithQueueHoldProvider to hold sign-in back;
//     it cannot un-flip. In pull wiring with no sign-in seam, keep
//     Providers nil and use push.
//
// Capability strings are compared against the queue package's
// Lifecycle* constants before flipping (the queue_lifecycle_final
// precedent): a drifted string skips the flip instead of announcing
// a name this router does not own.
//
// QueueHoldProviderSource is the teamapi-side seam (turns imports
// teamapi, so the dependency points this way; *turns.
// QueueHoldProviderSource satisfies it structurally).

// QueueHoldProviderSource is the producer contract the hold announcer
// gates on: whether the source is actually fed with turn outcomes,
// and whether a real sign-in seam is configured behind it.
type QueueHoldProviderSource interface {
	// QueueHoldProviderWired reports the event feed / Refresh
	// driving is attached (restart arm complete).
	QueueHoldProviderWired() bool
	// QueueHoldProviderSignInWired reports a real sign-in producer
	// seam is configured (sign-in arm complete).
	QueueHoldProviderSignInWired() bool
}

// WithQueueHoldProvider ensures the two route-less hold defs and
// flips each capability to announced only when the source reports
// the matching arm wired (see the file header). A nil source (or a
// typed-nil behind the interface is the caller's bug to avoid —
// pass a constructed source) ensures the defs unannounced and flips
// nothing. Returns the capability names this call flipped, for the
// daemon to log. Call once at startup after WithQueueHoldGate and
// WithQueueLifecycleFinal.
func (r *Router) WithQueueHoldProvider(source QueueHoldProviderSource) []string {
	announced := []string{}
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Ensured, never announced by the ensure itself.
	r.ensureCapabilityDefLocked(QueueHoldCapability, nil)
	r.ensureCapabilityDefLocked(QueueHoldSignInCapability, nil)
	if source == nil {
		return announced
	}
	wired := source.QueueHoldProviderWired()
	if wired && queue.LifecycleQueueHoldCapability == QueueHoldCapability {
		r.setAnnouncedLocked(QueueHoldCapability)
		announced = append(announced, QueueHoldCapability)
	}
	if wired && source.QueueHoldProviderSignInWired() && queue.LifecycleQueueHoldSignInCapability == QueueHoldSignInCapability {
		r.setAnnouncedLocked(QueueHoldSignInCapability)
		announced = append(announced, QueueHoldSignInCapability)
	}
	return announced
}
