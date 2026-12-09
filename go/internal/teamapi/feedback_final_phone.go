package teamapi

// Phone feedback is GATED on this host (phone-feedback-v1,
// POST /v1/agent-approvals/send-phone-feedback): answering a waiting
// feedback approval with the phone facts requires a feedback sender
// (the Bun AgentService feedback/feedbackSender pair) minting holds
// that carry a phone slot. Neither exists here — there is no
// send_feedback tool, no GitHub feedback service, and the ACP holds
// behind PendingInputSource are tool-permission holds with no phone
// slot (feedback_routes.go header; Bun headless parity: the headless
// host builds AgentService without a sender, so no feedback hold is
// ever produced). Fabricating a sender would invent reports upstream,
// so this lane delivers only the gate:
//
//   - FeedbackFinalPhoneGate sanitizes a candidate
//     PhoneFeedbackSource: nil and typed-nil sources are gated off
//     (returned as a nil interface, present=false), so the attach can
//     never announce phone-feedback-v1 on a hollow producer or panic
//     on first use (the typed-nil trap the plain != nil check in
//     WithFeedbackRoutes cannot see).
//   - WithFeedbackFinalCapabilities passes the gate result into the
//     feedback routes: gated off, the route is registered but answers
//     the honest 400 "unsupported" after its Bun gates and the
//     capability stays unannounced; with a real sender it announces
//     and serves 204.
//
// Activation condition: a real feedback sender exists (a
// PhoneFeedbackSource that answers only live feedback approval holds,
// refusing non-feedback holds, mirroring Bun respondToApproval with
// responder.phone). Until then Phone stays nil at every wiring site.

// FeedbackFinalPhoneGate reports whether src is a real phone-feedback
// sender. Gated-off sources come back as (nil, false) — a true nil
// interface, safe to hand to FeedbackRoutesDeps.
func FeedbackFinalPhoneGate(src PhoneFeedbackSource) (PhoneFeedbackSource, bool) {
	if !feedbackFinalPresent(src) {
		return nil, false
	}
	return src, true
}
