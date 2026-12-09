// Push adapter for notification rules: turns the saved-rules store
// into the push service's RulesGate (see internal/push/
// notif_rules_push.go for the verdict contract and the Bun
// semantics). This file is the read-only snapshot seam: every
// verdict is derived from ONE SavedRules snapshot (Present /
// Allowed / away window), never from separate reads that a
// concurrent rules write could straddle.
//
// Key mapping: the store is keyed by the routes' notification key
// (notificationLevelsKey: the authenticated member id, or "owner"
// for the local socket). Push registrations carry the peer's real
// member id, and Bun maps the owner's real id onto "owner" via
// #notificationKey (host-service.ts). PushRulesGate therefore tries
// keyFor(memberID) first (the daemon supplies the owner mapping,
// internal/daemon/notif_rules_push.go) and falls back to the raw
// member id, which covers entries the Go routes saved under a
// remote owner's real id. No match on either key = zero verdict =
// the legacy path, untouched.
package teamapi

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// NotificationRulesOwnerKey is the store key of the local-socket
// owner (agentNotificationLevelsOwnerKey, the Bun
// OWNER_NOTIFICATION_KEY), exported for the daemon's member->key
// mapping. It is the same constant the routes save under.
const NotificationRulesOwnerKey = agentNotificationLevelsOwnerKey

// notificationRulesPushVerdict derives the push verdict from one
// rules snapshot. A nil snapshot (member never saved — the Bun
// memberRules null) is the zero verdict: pass-through everywhere.
func notificationRulesPushVerdict(rules *NotificationRules, n push.Notice, nowMS int64, hiddenAgent bool) push.RulesVerdict {
	if rules == nil {
		return push.RulesVerdict{}
	}
	awayMS, gated := NotificationRulesAwayAfterMS(*rules)
	return push.RulesVerdict{
		Present:     true,
		Allowed:     NotificationRulesAllow(*rules, TargetForNotice(n), "phone", nowMS, hiddenAgent),
		AwayAfterMS: awayMS,
		AwayGated:   gated,
	}
}

// PushRulesVerdict is the verdict for a notice under the rules
// saved under key (a store key, already mapped — see the file
// header). A nil store answers the zero verdict, so a daemon
// built without the rules store disables the hook cleanly.
func (s *NotificationRulesStore) PushRulesVerdict(key string, n push.Notice, nowMS int64, hiddenAgent bool) push.RulesVerdict {
	if s == nil {
		return push.RulesVerdict{}
	}
	return notificationRulesPushVerdict(s.SavedRules(key), n, nowMS, hiddenAgent)
}

// PushRulesGate adapts the store to push.RulesGate for the push
// service's Options.Rules hook. keyFor maps a registration member
// id to its store key (nil = identity); the raw id is always tried
// as fallback (see the file header). A nil store returns a nil
// gate (hook disabled, Bun option absent).
func (s *NotificationRulesStore) PushRulesGate(keyFor func(memberID string) string) push.RulesGate {
	if s == nil {
		return nil
	}
	return push.RulesGateFunc(func(memberID string, n push.Notice, nowMS int64, hiddenAgent bool) push.RulesVerdict {
		if keyFor != nil {
			if key := keyFor(memberID); key != "" && key != memberID {
				if verdict := s.PushRulesVerdict(key, n, nowMS, hiddenAgent); verdict.Present {
					return verdict
				}
			}
		}
		return s.PushRulesVerdict(memberID, n, nowMS, hiddenAgent)
	})
}
