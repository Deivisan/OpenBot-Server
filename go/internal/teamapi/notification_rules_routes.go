package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
)

// Notification rules routes (notification-rules-v1.ts over
// ipc-notification-rules.ts; Bun route-notification-rules.ts):
//   - POST /v1/notification-rules {} -> the member's rules
//   - POST /v1/notification-rules/defaults {defaults} -> the rules
//   - POST /v1/notification-rules/exception {exception} -> the rules
//   - POST /v1/notification-rules/exception/remove {scope, id} -> the rules
//
// Every answer is the full rules value ({saved, defaults,
// exceptions}), visibility-filtered like Bun's visibleNotificationRules:
// exceptions for user-hidden agents and for channels the member
// cannot see are dropped from the response (the stored entry stays).
// Setting an exception requires a visible target — an agent-scoped
// write to a hidden or unknown agent answers 404 agent_not_found, a
// channel-scoped write to an invisible channel 404; removal checks
// hidden/invisible the same way but does not require the agent to
// exist (Bun parity). Rules are member routes keyed by
// notificationLevelsKey (the authenticated member, or "owner" for the
// local socket — the Bun #notificationKey mapping); no route is Admin.
//
// Announce policy (the repo invariant: announce only with route +
// producer + test): the routes are SERVED but
// notification-rules-v1 is NOT announced in this lane. The producer
// that makes the rules bite — push consulting SavedRules per
// registration — needs a push.Options hook in internal/push (a shared
// file this lane must not edit); the exact wiring is documented in
// notification_rules.go ("Push seam"). The coordinator flips the
// capability to announced in the same change that lands that hook
// (setAnnouncedLocked after ensureCapabilityDefLocked), never before:
// announcing first would tell the app that per-member rules filter
// pushes on a host where they do not yet.
//
// Unattached honesty: WithNotificationRules always appends the routes
// and the unannounced manifest entry; without a storage path the
// handlers answer an honest 400 unsupported (the Bun
// notificationRulesUnsupported shape) and the returned store is nil.

// NotificationRulesDeps is everything the notification-rules routes
// need.
//
//   - Store answers agent existence for agent-scope visibility
//     (Bun listAgents); nil makes agent-scope writes answer 404
//     (existence cannot be verified).
//   - Dir is userData (the preference file lives there under its Bun
//     name); Path overrides it (tests).
//   - Levels, when set, is the legacy notification-levels store: the
//     unsaved view derives from it and every rules mutation projects
//     back into it (the Bun replace sync).
//   - VisibleChannels returns the channel ids visible to a member
//     (Bun visiblePeerChannels); nil means no channel is visible.
//   - OnChanged, when set, fires after a successful rules mutation
//     with the member key and the visibility-filtered rules (the
//     coordinator wires it to the bridge `notification-rules-changed`
//     broadcast). A dropped stale-defaults write does not fire.
type NotificationRulesDeps struct {
	Store           Store
	Dir             string
	Path            string
	Levels          *AgentNotificationLevelsStore
	VisibleChannels func(memberID string) map[string]bool
	OnChanged       func(memberID string, rules NotificationRules)
}

// WithNotificationRules appends the four notification-rules routes
// and the unannounced manifest entry, and returns the store (nil
// when no storage path is configured, or when already attached —
// call it once at startup). The returned store is the push seam
// source: the coordinator hands SavedRules/MemberRules to the push
// service once its Options hook exists (see notification_rules.go).
func (r *Router) WithNotificationRules(deps NotificationRulesDeps) *NotificationRulesStore {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == NotificationRulesCapability {
			return nil
		}
	}
	path := deps.Path
	if path == "" && deps.Dir != "" {
		path = filepath.Join(deps.Dir, NotificationRulesFile)
	}
	var store *NotificationRulesStore
	if path != "" {
		store = &NotificationRulesStore{Path: path, Levels: deps.Levels}
	}
	svc := &notificationRulesService{deps: deps, store: store}
	routes := []Route{
		{Method: "POST", Pattern: NotificationRulesRoute, Capability: NotificationRulesCapability, Handler: svc.read},
		{Method: "POST", Pattern: NotificationRulesDefaultsRoute, Capability: NotificationRulesCapability, Handler: svc.setDefaults},
		{Method: "POST", Pattern: NotificationRulesExceptionRoute, Capability: NotificationRulesCapability, Handler: svc.setException},
		{Method: "POST", Pattern: NotificationRulesRemoveRoute, Capability: NotificationRulesCapability, Handler: svc.removeException},
	}
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(NotificationRulesCapability, routeRefsOf(routes))
	if store != nil {
		r.setAnnouncedLocked(NotificationRulesCapability)
	}
	return store
}

type notificationRulesService struct {
	deps  NotificationRulesDeps
	store *NotificationRulesStore
}

func (s *notificationRulesService) requireStore() error {
	if s.store == nil {
		return errUnsupported("This server cannot save your notification rules. Update OpenBot on the computer that runs it.")
	}
	return nil
}

func (s *notificationRulesService) visibleChannels(memberID string) map[string]bool {
	if s.deps.VisibleChannels == nil {
		return nil
	}
	return s.deps.VisibleChannels(memberID)
}

// visibleRules is visibleNotificationRules: hidden-agent and
// invisible-channel exceptions drop out of the response.
func (s *notificationRulesService) visibleRules(req Request, memberID string, rules NotificationRules) NotificationRules {
	out := cloneNotificationRules(rules)
	kept := out.Exceptions[:0]
	var channels map[string]bool
	channelsLoaded := false
	for _, exception := range out.Exceptions {
		switch exception.Scope {
		case "agent":
			if req.HiddenAgents[exception.ID] {
				continue
			}
		case "channel":
			if !channelsLoaded {
				channels = s.visibleChannels(memberID)
				channelsLoaded = true
			}
			if !channels[exception.ID] {
				continue
			}
		}
		kept = append(kept, exception)
	}
	out.Exceptions = kept
	return out
}

// requireVisibleTarget is Bun's requireVisibleTarget plus the
// existence check: a hidden agent answers 404 even when it exists,
// an unknown agent answers 404 on set, an invisible channel 404.
func (s *notificationRulesService) requireVisibleTarget(ctx context.Context, req Request, memberID, scope, id string, checkExists bool) error {
	switch scope {
	case "agent":
		if req.HiddenAgents[id] {
			return errAgentNotFound()
		}
		if checkExists {
			if s.deps.Store == nil {
				return errAgentNotFound()
			}
			_, found, err := s.deps.Store.Agent(ctx, id)
			if err != nil {
				return err
			}
			if !found {
				return errAgentNotFound()
			}
		}
	case "channel":
		if !s.visibleChannels(memberID)[id] {
			return errNotFound("Channel not found.")
		}
	}
	return nil
}

// answer renders the visibility-filtered rules and fires the change
// hook when a mutation actually wrote.
func (s *notificationRulesService) answer(req Request, memberID string, rules NotificationRules, changed bool) Result {
	visible := s.visibleRules(req, memberID, rules)
	if changed && s.deps.OnChanged != nil {
		s.deps.OnChanged(memberID, visible)
	}
	return Result{Status: http.StatusOK, Body: visible}
}

// read serves POST /v1/notification-rules {} -> the rules.
func (s *notificationRulesService) read(ctx context.Context, req Request) (Result, error) {
	if err := s.requireStore(); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	memberID := notificationLevelsKey(req)
	return s.answer(req, memberID, s.store.Rules(memberID), false), nil
}

// setDefaults serves POST /v1/notification-rules/defaults
// {defaults} -> the rules. A stale updatedAt is dropped by the
// store (current rules back, no change hook).
func (s *notificationRulesService) setDefaults(ctx context.Context, req Request) (Result, error) {
	if err := s.requireStore(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "defaults")
	if err != nil {
		return Result{}, err
	}
	defaults, ok := decodeNotificationDefaultsValue(raw["defaults"])
	if !ok {
		return Result{}, errInvalid("Invalid notification defaults request.")
	}
	memberID := notificationLevelsKey(req)
	rules, changed, err := s.store.SetDefaults(memberID, defaults)
	if err != nil {
		return Result{}, err
	}
	return s.answer(req, memberID, rules, changed), nil
}

// setException serves POST /v1/notification-rules/exception
// {exception} -> the rules.
func (s *notificationRulesService) setException(ctx context.Context, req Request) (Result, error) {
	if err := s.requireStore(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "exception")
	if err != nil {
		return Result{}, err
	}
	exception, ok := decodeNotificationExceptionValue(raw["exception"])
	if !ok {
		return Result{}, errInvalid("Invalid notification exception request.")
	}
	memberID := notificationLevelsKey(req)
	if err := s.requireVisibleTarget(ctx, req, memberID, exception.Scope, exception.ID, true); err != nil {
		return Result{}, err
	}
	rules, changed, err := s.store.SetException(memberID, exception)
	if err != nil {
		return Result{}, err
	}
	return s.answer(req, memberID, rules, changed), nil
}

// removeException serves POST /v1/notification-rules/exception/remove
// {scope, id} -> the rules.
func (s *notificationRulesService) removeException(ctx context.Context, req Request) (Result, error) {
	if err := s.requireStore(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "scope", "id")
	if err != nil {
		return Result{}, err
	}
	var scope, id string
	if err := json.Unmarshal(raw["scope"], &scope); err != nil || !containsKind(NotificationScopes, scope) {
		return Result{}, errInvalid("Invalid notification exception request.")
	}
	if err := json.Unmarshal(raw["id"], &id); err != nil {
		return Result{}, errInvalid("Invalid notification exception request.")
	}
	if scope == "server" {
		if id != NotificationServerScopeID {
			return Result{}, errInvalid("Invalid notification exception request.")
		}
	} else if !isNotificationIdentifier(id) {
		return Result{}, errInvalid("Invalid notification exception request.")
	}
	memberID := notificationLevelsKey(req)
	if err := s.requireVisibleTarget(ctx, req, memberID, scope, id, false); err != nil {
		return Result{}, err
	}
	rules, changed, err := s.store.RemoveException(memberID, scope, id)
	if err != nil {
		return Result{}, err
	}
	return s.answer(req, memberID, rules, changed), nil
}
