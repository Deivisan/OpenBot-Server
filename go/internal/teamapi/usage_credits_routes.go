// Routes for the usage/credits surface with an HTTP face
// (usage-credits-v1, media-approval-credits-v1), appended by
// WithUsageCredits (the With* pattern: append routes, ensure each
// manifest entry idempotently, announce only with a complete
// producer). See usage_credits.go for the per-module producer
// analysis and the deferred modules.
//
//   - usage-credits-v1: POST /v1/usage-credits/list {} ->
//     {accounts:[{provider, accountId, available}]} (ADMIN-WIRE
//     empty request, list capped at 640). Member route (Bun has no
//     requireAdmin here; the admin-only account rows are the
//     producer seam's job — see UsageCreditsFunc). Announced only
//     when a seam is wired; unwired it serves honest empty accounts.
//   - media-approval-credits-v1: POST /v1/admin/host/media-approval-credits
//     {} -> setting and .../update {agents?, askWhenBlocked?,
//     credits?, imageModel?, videoModel?} -> setting. Admin routes
//     (Bun requireAdmin). Announced when Dir is wired (the preference
//     store is the complete producer).
//
// Deferred (declared unannounced, no routes — see usage_credits.go):
// context-usage-v1, openbot-credits-events-v1 (and the
// usage-credits-changed event half of usage-credits-v1),
// usage-groups-v1, usage-read-failed-v1, usage-read-failed-reason-v1,
// usage-tertiary-v1. Coordinator follow-ups when their producers
// land: usage-snapshot producer behind UsageCreditsFunc + the
// baseline GET /v1/agents/usage (providers lane) carrying the four
// limits[] projections; account-credits watcher emitting
// openbot-credits-changed; turn-driver context accounting emitting
// runtime-snapshot contextStates. A media-approval onChange hook
// (Bun creditAsksControl enableAgents/mute side effects on update)
// is likewise a coordinator line: this host has no credit-ask
// consumer for the setting yet, so updates persist honestly without
// firing anything.
package teamapi

import (
	"context"
	"net/http"
	"path/filepath"
)

// UsageCreditsDeps is everything the usage-credits routes need. Dir
// is userData (the media-approval preference file lives there under
// its Bun name); with an empty Dir the media-approval surface is not
// attached. Credits is the usage-credits producer seam (nil = honest
// empty accounts, capability unannounced).
type UsageCreditsDeps struct {
	Dir     string
	Credits UsageCreditsFunc
}

// WithUsageCredits appends the usage-credits routes and announces
// each capability whose producer is complete (see the file header).
// The usage-credits list route is always appended (honest empty
// while unwired, like the agent-usage-limit list); the
// media-approval routes attach only with a Dir. The six producer-
// less modules get unannounced empty manifest entries so the
// deferral is explicit in code. Call it once at startup. It returns
// the capability names it announced, for the daemon to log.
func (r *Router) WithUsageCredits(deps UsageCreditsDeps) []string {
	svc := &usageCreditsService{deps: deps}
	creditsRoutes := []Route{
		{Method: "POST", Pattern: "/v1/usage-credits/list", Capability: UsageCreditsCapability, Handler: svc.listAccounts},
	}
	var mediaRoutes []Route
	if deps.Dir != "" {
		svc.media = &MediaApprovalCreditsStore{
			Path: filepath.Join(deps.Dir, mediaApprovalCreditsPreferenceFile),
		}
		mediaRoutes = []Route{
			{Method: "POST", Pattern: "/v1/admin/host/media-approval-credits", Capability: MediaApprovalCreditsCapability, Handler: svc.mediaApprovalGet, Admin: true},
			{Method: "POST", Pattern: "/v1/admin/host/media-approval-credits/update", Capability: MediaApprovalCreditsCapability, Handler: svc.mediaApprovalUpdate, Admin: true},
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, creditsRoutes...)
	r.routes = append(r.routes, mediaRoutes...)
	r.ensureCapabilityDefLocked(UsageCreditsCapability, routeRefsOf(creditsRoutes))
	r.ensureCapabilityDefLocked(MediaApprovalCreditsCapability, routeRefsOf(mediaRoutes))
	for _, name := range deferredUsageCreditsCapabilities() {
		r.ensureCapabilityDefLocked(name, nil)
	}
	attached := []string{}
	if deps.Credits != nil {
		r.setAnnouncedLocked(UsageCreditsCapability)
		attached = append(attached, UsageCreditsCapability)
	}
	if deps.Dir != "" {
		r.setAnnouncedLocked(MediaApprovalCreditsCapability)
		attached = append(attached, MediaApprovalCreditsCapability)
	}
	return attached
}

// deferredUsageCreditsCapabilities lists the section-6 modules with
// no producer in this host yet (see usage_credits.go). They stay
// unannounced with no HTTP routes; the entries exist so the
// manifest records the deferral instead of silently omitting them.
func deferredUsageCreditsCapabilities() []string {
	return []string{
		ContextUsageCapability,
		OpenBotCreditsEventsCapability,
		UsageGroupsCapability,
		UsageReadFailedCapability,
		UsageReadFailedReasonCapability,
		UsageTertiaryCapability,
	}
}

type usageCreditsService struct {
	deps  UsageCreditsDeps
	media *MediaApprovalCreditsStore
}

// usageCreditsListWire is the usage-credits-v1 list answer.
type usageCreditsListWire struct {
	Accounts []UsageCreditAccount `json:"accounts"`
}

// listAccounts serves POST /v1/usage-credits/list {} -> {accounts}.
// With no producer seam it serves the honest empty list ([]).
func (s *usageCreditsService) listAccounts(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	accounts := []UsageCreditAccount{}
	if s.deps.Credits != nil {
		rows, err := s.deps.Credits(ctx)
		if err != nil {
			return Result{}, err
		}
		accounts = sanitizeUsageCreditAccounts(rows)
	}
	return Result{Status: http.StatusOK, Body: usageCreditsListWire{Accounts: accounts}}, nil
}

// mediaApprovalGet serves POST /v1/admin/host/media-approval-credits
// {} -> the setting.
func (s *usageCreditsService) mediaApprovalGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.media.Load()}, nil
}

// mediaApprovalUpdate serves POST
// /v1/admin/host/media-approval-credits/update
// {agents?, askWhenBlocked?, credits?, imageModel?, videoModel?} ->
// the new setting. Present fields replace, absent fields keep the
// stored value; a present model null clears the model.
func (s *usageCreditsService) mediaApprovalUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeAdminBody(req.Body,
		nil,
		[]string{"agents", "askWhenBlocked", "credits", "imageModel", "videoModel"})
	if err != nil {
		return Result{}, err
	}
	update, err := decodeMediaApprovalCreditsUpdate(raw)
	if err != nil {
		return Result{}, err
	}
	setting, err := s.media.Apply(update)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: setting}, nil
}
