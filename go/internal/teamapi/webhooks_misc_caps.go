// Webhook misc attach surface (lane webhooks_misc): the Router entry
// point for webhook-domain-v1, webhook-sender-secret-v1,
// webhook-agent-secret-v1, webhook-tests-v1 and the announcement gate
// of media-approval-choice-v1 (inventory §6 misc, pin 5221b9a222).
// Entry point: WithWebhookMiscCapabilities. The wire handlers live in
// webhooks.go (WebhookRoutes) over the producers in
// internal/routines (WebhookStore, WebhookDomain); the media routes
// live in rout_ext.go (WithRoutExt) behind its approval seam. This
// file owns only the attach, the manifest entries and the
// announcement gates — it registers no handler of its own.
//
// Contracts (packages/contracts/src/team-protocol/):
//
//   - webhook-domain-v1.ts: POST /v1/admin/events/webhook-domain {}
//     -> {domain: string(253)|null}; POST .../webhook-domain/update
//     {domain} -> {domain}. Domain max 253.
//   - webhook-sender-secret-v1.ts: POST
//     /v1/admin/events/routines/set-secret {id, owner, secret(1024)}
//     -> {}.
//   - webhook-agent-secret-v1.ts: POST
//     /v1/admin/events/routines/give-secret-to-agent {id, owner} ->
//     {name: string(64)}.
//   - webhook-tests-v1.ts: POST /v1/admin/webhook-tests/send
//     {id, owner} -> {eventType(256), status: started|ignored,
//     reason: event-type|filter|inactive|null, runId: identifier|null}.
//   - media-approval-choice-v1.ts: POST /v1/agent-approvals/media/
//     {read, respond, hold, muted, muted/read} (handlers and shapes
//     in rout_ext.go; this lane only gates the announcement).
//
// Bun semantics (src/main/team-api/route-events.ts over
// host-events-service.ts + webhook-domain.ts):
//
//   - every webhook route is capability-gated, then admin; an input
//     failure is the honest 400 webhookSettingsInvalid.
//   - setSecret trims the sender secret and requires
//     /^[\x21-\x7e]{16,1024}$/ (SENDER_SECRET_PATTERN), else 400
//     webhookSenderSecretInvalid. The secret is sealed at rest
//     (cipher) and synced into the agent-key store when the routine
//     already handed its secret to the agent; it never appears in a
//     response or a log line.
//   - giveSecretToAgent rotates a fresh secret and saves it as the
//     agent key WEBHOOK_SECRET_<ROUTINEID> (dashes stripped); only
//     the key name returns. It refuses before rotating when the
//     owner is not an agent or no agent-key producer exists.
//   - sendTestEvent signs a synthetic event with the routine secret
//     and delivers it in-process: started (with run) or ignored
//     (event-type/filter/inactive); busy/refused/unavailable are
//     honest failures, never a fabricated run.
//   - the domain setting persists in the preference file
//     openbot-webhook-domain-v1.json ({version:1, domain}); a NEW
//     domain must pass the two-probe check (415 text/plain + 401
//     application/json) before it is saved; clearing always saves.
//
// Go producer audit (what already exists in this host):
//
//   - WebhookStore (internal/routines/webhook.go) seals secrets with
//     the userData cipher into the routines tables, enforces the
//     sender pattern in SetWebhookSecret, refuses give-to-agent
//     without an agent-key producer, and answers a test send without
//     an executor with ErrInvalid (the honest 400) — all covered by
//     webhooks_test.go. The daemon already builds this store
//     (daemon.go) but never attached the routes.
//   - WebhookDomain (internal/routines/webhook_domain.go) persists
//     the setting in the same Bun file shape, with a real HTTP
//     checker; WebhookMiscDomainInDir (webhooks_misc_store.go) binds
//     it to a userData directory.
//   - media-approval-choice-v1: the routes and PAM-like seam exist
//     (rout_ext.go), but this host has NO pending media-offer /
//     credits-hold producer (no credit-media gateway, no approval
//     registry holding media offers). So the capability announces
//     only when the coordinator wires a real RoutExtMediaApprovalSource
//     registry into BOTH WithRoutExt and this attach. The muted
//     preference half does have a real store now
//     (WebhookMiscMediaMuted, webhooks_misc_store.go).
//
// Announcement rule (repo invariant: route + real producer + test):
// a webhook capability announces only per WebhookCapabilities (the
// webhooks.go gates: store -> sender-secret; executor -> tests;
// agent keys -> agent-secret; domain service -> domain). Without an
// executor the test route still serves but answers the store's
// honest 400 and webhook-tests-v1 stays unannounced; without agent
// keys the give route refuses before rotating and
// webhook-agent-secret-v1 stays unannounced. media-approval-choice-v1
// announces only when deps.MediaApproval is non-nil AND the rout_ext
// media routes are already registered (i.e. WithRoutExt ran first);
// the routes themselves are never re-registered here.
//
// Coordinator wiring (shared files this lane must not edit) is
// listed in docs/lanes/webhooks_misc.md.
package teamapi

import (
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// WebhookMiscDeps is everything WithWebhookMiscCapabilities needs.
// Store is the webhook secret/test store (a nil Store drops the
// three routine routes); Domain is the domain service (nil drops
// the two domain routes); MediaApproval is the pending media
// approval registry (nil keeps media-approval-choice-v1
// unannounced; today no Go producer exists — see the file header).
type WebhookMiscDeps struct {
	Store         WebhookRoutesStore
	Domain        WebhookDomainService
	MediaApproval RoutExtMediaApprovalSource
}

// webhookMiscRefs is the full contract route set of each capability
// this attach ensures in the manifest (the pinned *_ROUTES maps).
var webhookMiscRefs = map[string][]RouteRef{
	WebhookDomainCapability: {
		{Method: "POST", Path: "/v1/admin/events/webhook-domain"},
		{Method: "POST", Path: "/v1/admin/events/webhook-domain/update"},
	},
	WebhookSenderSecretCapability: {
		{Method: "POST", Path: "/v1/admin/events/routines/set-secret"},
	},
	WebhookAgentSecretCapability: {
		{Method: "POST", Path: "/v1/admin/events/routines/give-secret-to-agent"},
	},
	WebhookTestsCapability: {
		{Method: "POST", Path: "/v1/admin/webhook-tests/send"},
	},
	RoutExtMediaApprovalChoiceCapability: {
		{Method: "POST", Path: "/v1/agent-approvals/media/read"},
		{Method: "POST", Path: "/v1/agent-approvals/media/respond"},
		{Method: "POST", Path: "/v1/agent-approvals/media/hold"},
		{Method: "POST", Path: "/v1/agent-approvals/media/muted"},
		{Method: "POST", Path: "/v1/agent-approvals/media/muted/read"},
	},
}

// webhookMiscOrder fixes the announcement/return order.
var webhookMiscOrder = []string{
	WebhookSenderSecretCapability,
	WebhookTestsCapability,
	WebhookAgentSecretCapability,
	WebhookDomainCapability,
	RoutExtMediaApprovalChoiceCapability,
}

// WithWebhookMiscCapabilities attaches the webhook routes for the
// producers present, ensures the five manifest entries, and
// announces each capability only when its producer is real (see the
// file header). Call it once at startup, after WithRoutExt (the
// media routes and their announcement need that order) and after
// the daemon built the WebhookStore. Idempotent: a second call
// appends nothing and returns the names the first announcement set.
// It returns the capability names it announced, for the daemon to
// log.
func (r *Router) WithWebhookMiscCapabilities(deps WebhookMiscDeps) []string {
	webhookDeps := WebhookDeps{Store: deps.Store, Domain: deps.Domain}
	routes := WebhookRoutes(webhookDeps)

	r.mu.Lock()
	defer r.mu.Unlock()
	// Append each route only when its pattern is not already
	// serving: a second call (or a coordinator AddRoutes of the
	// same table) never duplicates a handler.
	for _, route := range routes {
		if existing, _, ok := r.lookupLocked(route.Method, route.Pattern); !ok || existing.Handler == nil {
			r.routes = append(r.routes, route)
		}
	}
	for _, name := range webhookMiscOrder {
		r.ensureCapabilityDefLocked(name, webhookMiscRefs[name])
	}

	announce := func(name string, on bool) {
		if on {
			r.setAnnouncedLocked(name)
		}
	}
	// The webhook gates live in WebhookCapabilities (webhooks.go):
	// sender-secret with a store, tests only with an executor,
	// agent-secret only with agent keys, domain with a domain
	// service.
	for _, name := range WebhookCapabilities(webhookDeps) {
		announce(name, true)
	}
	// media-approval-choice-v1: announce only with a real approval
	// registry AND the rout_ext routes already serving (a claimed
	// capability whose handlers are absent would fail Validate).
	mediaServed := true
	for _, ref := range webhookMiscRefs[RoutExtMediaApprovalChoiceCapability] {
		route, _, ok := r.lookupLocked(ref.Method, ref.Path)
		if !ok || route.Handler == nil {
			mediaServed = false
			break
		}
	}
	announce(RoutExtMediaApprovalChoiceCapability, deps.MediaApproval != nil && mediaServed)
	return webhookMiscAnnouncedLocked(r.defs)
}

// webhookMiscAnnouncedLocked returns the webhooks_misc capabilities
// the manifest currently announces (the caller holds the lock).
func webhookMiscAnnouncedLocked(defs []CapabilityDef) []string {
	known := map[string]bool{}
	for _, name := range webhookMiscOrder {
		known[name] = true
	}
	out := []string{}
	for _, def := range defs {
		if def.Announced && known[def.Name] {
			out = append(out, def.Name)
		}
	}
	return out
}

// WebhookMiscSenderSecretValid reports whether secret is an
// acceptable sender signing secret: after trimming surrounding
// whitespace, 16..1024 bytes, each in the printable ASCII range
// 0x21..0x7E (the Bun SENDER_SECRET_PATTERN, host-events-service.ts).
// It mirrors the store rule (routines.SetWebhookSecret remains the
// authority); the secret value itself is never logged or returned
// by this helper — it only answers valid/invalid.
func WebhookMiscSenderSecretValid(secret string) bool {
	trimmed := strings.TrimSpace(secret)
	if len(trimmed) < 16 || len(trimmed) > 1024 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x21 || trimmed[i] > 0x7e {
			return false
		}
	}
	return true
}

// WebhookMiscDomainChecker is an alias for the routines checker
// seam, kept so coordinator wiring reads in teamapi terms.
type WebhookMiscDomainChecker = routines.WebhookDomainChecker
