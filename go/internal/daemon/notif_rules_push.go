// Daemon half of the notification-rules push hook: the member->key
// mapping and the gate builder the coordinator passes into the push
// service. The gate itself lives in teamapi (PushRulesGate); push
// only ever sees the push.RulesGate seam.
//
// Key mapping (Bun host-service.ts #notificationKey): the owner's
// real membership id maps onto the "owner" store key
// (teamapi.NotificationRulesOwnerKey); every other member id is its
// own key. The push gate falls back to the raw id, so entries the
// routes saved under a remote owner's real id still match.
//
// Coordinator wiring, exactly:
//
//  1. internal/daemon/daemon.go, inside New just before the
//     newPushWithAccount call (push block, ~line 288; add the
//     "path/filepath" import if missing):
//
//     rulesStore := &teamapi.NotificationRulesStore{
//     Path:   filepath.Join(userData, teamapi.NotificationRulesFile),
//     Levels: &teamapi.AgentNotificationLevelsStore{Path: filepath.Join(userData, teamapi.AgentNotificationLevelsFile)},
//     }
//     if svc, err := newPushWithAccount(userData, d.logf, cfg.Account, activityTracker.LastUseElsewhere, newPushNotificationRulesGate(rulesStore, cfg.Account)); err != nil {
//
//     (replace the existing newPushWithAccount call line; userData
//     is already in scope there.)
//
//  2. internal/daemon/push.go, newPushWithAccount: add a trailing
//     `rulesGate push.RulesGate` parameter and, in the push.Options
//     literal, `Rules: rulesGate,`. (This lands together with the
//     Options.Rules field in internal/push/push.go — see
//     internal/push/notif_rules_push.go header.)
//
//  3. internal/daemon/admin.go, right after the WithAgentSettings2
//     attach (~line 155), serve the routes off the same userData
//     files so route writes and push reads share one file:
//
//     attachedRules := d.router.WithNotificationRules(teamapi.NotificationRulesDeps{
//     Store:  d.sqlStore,
//     Dir:    d.userData,
//     Levels: &teamapi.AgentNotificationLevelsStore{Path: filepath.Join(d.userData, teamapi.AgentNotificationLevelsFile)},
//     })
//     d.logf("daemon: notification rules attached: %v", attachedRules != nil)
//
//  4. internal/teamapi/notification_rules_routes.go, in
//     WithNotificationRules after ensureCapabilityDefLocked:
//     `r.setAnnouncedLocked(NotificationRulesCapability)` — in the
//     SAME change as (1)-(3) and the push hook, never before:
//     announcing before push consults the rules advertises
//     filtering that never happens (repo invariant).
//
// No cache to invalidate: the gate re-reads the preference file per
// verdict (the store's existing read-on-demand design), so route
// writes apply to the very next send.
package daemon

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// pushNotificationRulesKeyFor is the Bun #notificationKey mapping
// for push registrations: the account owner's id maps onto the
// "owner" store key; anything else (including "" and a nil account)
// maps to itself.
func pushNotificationRulesKeyFor(acc remote.Account) func(memberID string) string {
	return func(memberID string) string {
		if acc != nil && memberID != "" && memberID == acc.OwnerID() {
			return teamapi.NotificationRulesOwnerKey
		}
		return memberID
	}
}

// newPushNotificationRulesGate builds the push.RulesGate over the
// saved-rules store. A nil store disables the hook (nil gate =
// legacy pass-through, the Bun memberRules option absent).
func newPushNotificationRulesGate(store *teamapi.NotificationRulesStore, acc remote.Account) push.RulesGate {
	if store == nil {
		return nil
	}
	return store.PushRulesGate(pushNotificationRulesKeyFor(acc))
}
