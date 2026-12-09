package teamapi

// Context-usage producer announce gate (lane
// context_usage_producer): the router half of the producer in
// internal/usage/context_usage_producer.go. WithUsageExt already
// ensures both manifest entries (unannounced); this attach flips
// Announced only on complete producer claims:
//
//   - context-usage-v1: ContextReady — a real ContextStatesFunc
//     (turn-driver/ACP token facts) AND a real SnapshotBaseFunc
//     (the runtime-snapshot builder) are wired into the usage
//     emitter. Without both, the runtime-snapshot projection has
//     no producer and the capability stays unannounced, exactly
//     as WithUsageExt left it.
//   - openbot-credits-events-v1: CreditsReady — additionally, a
//     real producer of openbot-credits-changed (media credit
//     spender / account live socket in Bun; neither exists in
//     this headless host today) is declared. Snapshot+base alone
//     never announce it: an announced capability whose event can
//     never fire would violate the no-announce-without-producer
//     rule. The seam (usage.Emitter.EmitOpenBotCreditsChanged,
//     forwarded by the producer) is ready for that lane.
//
// Idempotent: re-attaching re-decides the same set (the defs are
// ensured, Announced is only ever set, never cleared here).

// ContextUsageProducerDeps is the producer claim for
// WithContextUsageProducer. Both fields are producer facts, not
// wishes: the caller (usage.ContextUsageProducer.Attach) computes
// them from actually-wired seams.
type ContextUsageProducerDeps struct {
	// ContextReady: real ContextStatesFunc + SnapshotBaseFunc
	// wired into the emitter.
	ContextReady bool
	// CreditsReady: a real openbot-credits-changed producer
	// will call the emitter seam (implies ContextReady at the
	// call site; honored independently here).
	CreditsReady bool
}

// WithContextUsageProducer ensures the context-usage-v1 and
// openbot-credits-events-v1 manifest entries and announces each
// whose producer claim is complete (see the file doc). It returns
// the capability names this call (re)decided to announce, in
// context-usage then credits order.
func (r *Router) WithContextUsageProducer(deps ContextUsageProducerDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(ContextUsageCapability, nil)
	r.ensureCapabilityDefLocked(OpenBotCreditsEventsCapability, nil)
	announced := []string{}
	if deps.ContextReady {
		r.setAnnouncedLocked(ContextUsageCapability)
		announced = append(announced, ContextUsageCapability)
	}
	if deps.CreditsReady {
		r.setAnnouncedLocked(OpenBotCreditsEventsCapability)
		announced = append(announced, OpenBotCreditsEventsCapability)
	}
	return announced
}
