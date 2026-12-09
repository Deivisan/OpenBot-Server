// Notification-rules hook for the push service (notification-rules-v1):
// the push-side half of the seam the teamapi lane shipped
// (teamapi/notification_rules.go: SavedRules, NotificationRulesAllow,
// NotificationRulesAwayAfterMS, TargetForNotice, ThreadNoticeExempt).
//
// Bun semantics (fork pin e65d5921e7, src/main/push-notifications.ts):
//
//   - memberRules(memberId) returns the member's SAVED rules or null
//     (host-service.ts binds it to savedRules(notificationKey(id))).
//     Null means the legacy levels path runs untouched everywhere
//     below; every helper here mirrors that: a nil gate or a verdict
//     with Present=false is a pure pass-through.
//   - Thread gate (#deliver target filter, lines 337-348): a
//     non-routine thread notice with threadReplies=false is dropped
//     unless the registration announced notification-rules-v1 AND the
//     member has saved rules. The exception only admits the notice
//     to #reaches; the rules still decide per kind at send time.
//   - Away window (#reaches, lines 551-553): with saved rules the
//     window is notificationRulesAwayAfterMs(rules); null (phoneOnly
//     WhenAway=false) reaches immediately, bypassing last-use-elsewhere
//     and at-host-computer. The hold check above it (connected and
//     not away -> held) is unaffected by rules.
//   - Send suppression (#deliver per-registration loop, line 370;
//     #deliverSignInWait line 444; #deliverWorkflowNotice line 507):
//     after #reaches admits a registration, a rules-blocked notice
//     is skipped for that registration only (`continue` — dropped,
//     no send, no retry, registration kept, nothing logged). An
//     unknown kind blocks too (!kind branch; the Go TargetForNotice
//     maps it to "", which no kind list contains).
//   - Held events: #reaches holds BEFORE the allow check, and #flush
//     re-delivers through #deliver(event, registration) (line 695),
//     so the verdict that counts for a held notice is the flush-time
//     one. The Go service funnels Notify and Flush through the same
//     sendWithRetry, so one check at the head of sendWithRetry
//     covers triggered and held notices alike, re-evaluated fresh at
//     actual send time. (This corrects the teamapi lane's sketch
//     "dropped, never held": Bun holds first, then re-decides.)
//
// Why a verdict gate and not a rules mirror: push cannot import
// teamapi (teamapi imports push), and duplicating the evaluator here
// would fork the semantics. The gate is push-owned; the daemon-side
// adapter (teamapi.NotificationRulesStore.PushRulesGate) derives the
// whole verdict from ONE SavedRules snapshot, so Present/Allowed/
// Away fields never straddle a mid-evaluation rules write.
//
// Coordinator wiring, exactly (shared files this lane must not edit):
//
//  1. internal/push/push.go, Options struct (after the Logger field):
//
//     Rules RulesGate
//
//  2. internal/push/push.go, reachesLocked thread gate: replace
//     `if stored.ThreadReplies != nil && !*stored.ThreadReplies {`
//     with
//
//     if stored.ThreadReplies != nil && !*stored.ThreadReplies &&
//     !RulesThreadExempt(s.opts.Rules, reg.capabilities, stored.MemberID, n, now) {
//
//  3. internal/push/push.go, reachesLocked away window: replace the
//     `awayAfter := s.opts.AwayAfterMs` + zero-default block with
//
//     awayAfter := s.opts.AwayAfterMs
//     if rulesMS, gated, present := RulesAwayAfter(s.opts.Rules, stored.MemberID, n, now, false); present {
//     if !gated {
//     return true // Bun null: reaches immediately
//     }
//     awayAfter = rulesMS
//     } else if awayAfter == 0 {
//     awayAfter = DefaultAwayAfter.Milliseconds()
//     }
//
//     (hidden=false is exact here: the HiddenAgentIDs check above
//     already returned false for a hidden agent.) Delete the old
//     `if awayAfter == 0` lines the replacement absorbs.
//
//  4. internal/push/push.go, sendWithRetry head (before the HostID
//     block):
//
//     if !s.rulesAllowForSend(s.opts.Rules, reg, n, s.now()) {
//     return // rules-suppressed: drop silently, Bun `continue`
//     }
//
//  5. Daemon construction + announcement: see
//     internal/daemon/notif_rules_push.go header and the lane report
//     (store build, gate pass into push.Options, WithNotificationRules
//     attach, setAnnouncedLocked in the same change — never announce
//     before the hook lands).
//
// Concurrency: a RulesGate must be safe for concurrent use. It is
// called under Service.mu from reachesLocked (thread/away) and from
// send goroutines outside the lock (rulesAllowForSend). The store
// adapter satisfies this (its own mutex, fresh file read per call,
// no caching — so no invalidation on rules writes is needed).
// HiddenAgentIDs gets the same concurrent-call caveat at send time.
package push

// NotificationRulesCapability is the capability a registration must
// announce for the thread-gate exception to apply
// (notification-rules-v1.ts; teamapi.NotificationRulesCapability).
const NotificationRulesCapability = "notification-rules-v1"

// RulesVerdict is one member's saved-rules answer for one notice,
// derived from a single rules snapshot by the gate adapter.
// The zero value is the Bun null memberRules: no saved rules, every
// decision falls back to the legacy path.
type RulesVerdict struct {
	// Present reports the member has a saved rules entry (Bun
	// memberRules != null). False = legacy levels path untouched.
	Present bool
	// Allowed is notificationRulesAllow(rules, target, "phone",
	// now, hidden) for this notice. Meaningful only when Present.
	Allowed bool
	// AwayAfterMS is notificationRulesAwayAfterMs(rules) in
	// milliseconds. Meaningful only when Present && AwayGated.
	AwayAfterMS int64
	// AwayGated is false when the rules say the phone is notified
	// regardless of away state (phoneOnlyWhenAway=false; the Bun
	// null that makes #reaches return true immediately).
	AwayGated bool
}

// RulesGate consults saved notification rules (the Bun memberRules
// option). Implementations must be safe for concurrent use and must
// derive every field of the verdict from one snapshot (see the file
// header). A nil RulesGate disables the hook entirely: pass-through
// everywhere, exactly as a host without the option behaves.
type RulesGate interface {
	RulesVerdictFor(memberID string, n Notice, nowMS int64, hiddenAgent bool) RulesVerdict
}

// RulesGateFunc adapts a plain function to RulesGate. A nil func
// value answers the zero verdict (pass-through), so a typed-nil
// RulesGateFunc stored in the interface is still safe.
type RulesGateFunc func(memberID string, n Notice, nowMS int64, hiddenAgent bool) RulesVerdict

// RulesVerdictFor implements RulesGate.
func (f RulesGateFunc) RulesVerdictFor(memberID string, n Notice, nowMS int64, hiddenAgent bool) RulesVerdict {
	if f == nil {
		return RulesVerdict{}
	}
	return f(memberID, n, nowMS, hiddenAgent)
}

func rulesVerdictOf(gate RulesGate, memberID string, n Notice, nowMS int64, hiddenAgent bool) RulesVerdict {
	if gate == nil {
		return RulesVerdict{}
	}
	return gate.RulesVerdictFor(memberID, n, nowMS, hiddenAgent)
}

// RulesAllowSend is the send-time suppression decision (Bun deliver
// loop `continue`): true when the notice may be sealed and sent to
// this member's registration. No saved rules (or no gate) allows;
// saved rules allow only when the verdict allows. Suppression is a
// drop, never a retry and never a registration removal.
func RulesAllowSend(gate RulesGate, memberID string, n Notice, nowMS int64, hiddenAgent bool) bool {
	verdict := rulesVerdictOf(gate, memberID, n, nowMS, hiddenAgent)
	return !verdict.Present || verdict.Allowed
}

// RulesThreadExempt reports the Bun thread-gate exception for one
// registration: it announced notification-rules-v1 AND the member
// has saved rules. The exception admits the notice past the
// threadReplies=false gate only; RulesAllowSend still decides.
func RulesThreadExempt(gate RulesGate, capabilities map[string]bool, memberID string, n Notice, nowMS int64) bool {
	if !capabilities[NotificationRulesCapability] {
		return false
	}
	// Only Present is consumed; the verdict's Allowed is computed
	// with hidden=false and discarded (single-snapshot adapter
	// keeps the fields consistent for the away/send reads).
	return rulesVerdictOf(gate, memberID, n, nowMS, false).Present
}

// RulesAwayAfter is the away window the saved rules impose:
// present=false means no saved rules (caller keeps its configured
// window); present && !gated means the phone is notified regardless
// of away state (Bun null — the caller reaches immediately);
// present && gated means use awayAfterMS.
func RulesAwayAfter(gate RulesGate, memberID string, n Notice, nowMS int64, hiddenAgent bool) (awayAfterMS int64, gated bool, present bool) {
	verdict := rulesVerdictOf(gate, memberID, n, nowMS, hiddenAgent)
	if !verdict.Present {
		return 0, false, false
	}
	return verdict.AwayAfterMS, verdict.AwayGated, true
}

// rulesAllowForSend is the sendWithRetry-head decision for one
// registration: the hidden-agent flag is recomputed the same way
// reachesLocked computes it (the registration may be a held event
// flushing long after reaches ran), then RulesAllowSend decides.
func (s *Service) rulesAllowForSend(gate RulesGate, reg *registration, n Notice, nowMS int64) bool {
	if reg == nil {
		return true
	}
	hidden := false
	if s != nil && s.opts.HiddenAgentIDs != nil {
		hidden = s.opts.HiddenAgentIDs(reg.stored.Protocol, reg.capabilities, reg.stored.MemberID)[n.AgentID]
	}
	return RulesAllowSend(gate, reg.stored.MemberID, n, nowMS, hidden)
}
