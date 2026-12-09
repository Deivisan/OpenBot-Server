// Hosted-sites capability attach and routes (lane hosted_sites;
// fork pin 5221b9a222). Decides the four surfaces the parity
// inventory still lists MISSING: hosted-sites-v1 (§admin/host),
// hosted-site-event-markers, near-payment-v1 and near-wallet-v1
// (§misc).
//
// What the Bun HEADLESS host actually does today:
//
//   - packages/server-headless/src/main.ts builds the TeamApiServer
//     WITHOUT a hostedSites service and WITHOUT a nearWallet
//     service. route-hosted-sites.ts:17-18 and route-near-wallet.ts:
//     72-73 therefore answer their named 400 (hostedSitesUnsupported
//     / vaultUnsupported) BEFORE any admin or body check. The
//     inventory's "gated-off" column for both is this fact.
//   - The desktop producer behind hosted-sites-v1 is
//     HostedSiteDesktopService (src/main/hosted-site-service.ts):
//     listServerSites GETs the central-auth /v1/sites/ with the
//     OpenBot-Host-Id / OpenBot-Host-Token server headers and
//     refuses any row whose serverId is not this host;
//     deleteServerSite re-lists, refuses unknown ids, then DELETEs
//     /v1/sites/{id} with an Idempotency-Key. Producer failures
//     surface as 409 (route-hosted-sites.ts:26).
//
// Decision for this host (announce only with route + real producer
// + hermetic test):
//
//   - hosted-sites-v1: this lane lands the exact routes and the
//     producer seam (HostedSitesDeps). The Go CentralAuth client
//     (internal/account) already exposes HostID() and
//     MachineToken(ctx) but no authorized-request/sites method, so
//     no producer can be built inside teamapi today. While the seam
//     is nil the handlers answer the Bun gated 400 (exact text
//     below) and the capability is NOT announced — announcing it
//     would advertise a list/delete flow that always fails. When
//     the daemon wires a Sites/List+Delete seam over the account
//     client (activation condition), the capability announces
//     automatically. Call WithHostedSitesCapabilities once.
//   - hosted-site-event-markers: the pure builders/parser/member
//     gate already live in routines_markers.go. The producer — the
//     hosted-site coordinator appending
//     `hosted-site-event:<publish|replace|delete>:<status>:<opId>`
//     system messages (hosted-site-coordinator.ts) — does not exist
//     in this host (no publish tool producer at all). Declared in
//     the manifest, NEVER announced here. Activation: the publish
//     producer lands and the conversation projection gates the
//     marker via RoutinesMarkersMarkerSupported.
//   - near-payment-v1: the pure projection already lives in
//     routines_markers.go (RoutinesMarkersWithNearPayments). The
//     producer — a wallet stamping ConversationNearPayment values
//     into conversation messages — does not exist here. Declared,
//     NEVER announced. Activation: near-wallet service + encoders
//     applying the projection for claiming peers.
//   - near-wallet-v1: all sixteen routes are already registered as
//     gated refusals by WithMiscAdminCapabilities (misc_admin_caps.go,
//     never announced): with no wallet service even a fabricated
//     `signed-out` status would advertise a create flow that always
//     fails. This attach only ensures the manifest def (idempotent
//     merge with the misc-admin refs) and announces nothing.
//     Activation: a real wallet service behind the same paths
//     (see route-near-wallet.ts for the seam shape: status/refresh/
//     createAndWait/setBudget/... over passkey signing), then the
//     misc-admin refusals are replaced and the capability announced.
//
// Member gating mirrors Bun route-hosted-sites.ts exactly: the list
// route is a member route; the delete route requireAdmins — but the
// unsupported gate precedes requireAdmin in Bun, so the delete route
// is registered WITHOUT the Admin flag and the handler applies the
// gate itself after the seam check (the instance_transfer.go
// manual-gate precedent). Producer errors answer 409 like Bun; the
// not-found text is Bun's ("Site not found."), other producer errors
// are redacted to a generic 409 (the acp_registry lane precedent —
// the seam's error may wrap upstream central-auth detail).
package teamapi

import (
	"context"
	"errors"
	"net/http"
)

// HostedSitesCapability is HOSTED_SITES_CAPABILITY
// (team-protocol/hosted-sites-v1.ts). The other three surfaces reuse
// their existing constants: HostedSiteEventMarkersCapability
// (baseline_caps_ext.go), RoutinesMarkersNearPaymentCapability
// (routines_markers.go) and NearWalletCapability
// (misc_admin_routes.go) — declared there, not redeclared here.
const HostedSitesCapability = "hosted-sites-v1"

// Hosted-sites route paths (HOSTED_SITES_ROUTES).
const (
	HostedSitesListRoute   = "/v1/hosted-sites/list"
	HostedSitesDeleteRoute = "/v1/hosted-sites/delete"
)

// Bun refusal/failure texts (packages/i18n/src/messages/en/error/
// team.ts), answered by the gated Bun route before any admin/body
// check (unsupported) or by the desktop producer (not found).
const (
	hostedSitesUnsupportedMessage = "Sites are not supported by this connection."
	hostedSiteNotFoundMessage     = "Site not found."
	hostedSiteOperationFailed     = "The hosted sites operation failed."
)

// HostedSite is one row of the hosted-sites-v1 list codec
// (team-protocol/hosted-sites-v1.ts `site` fields).
type HostedSite struct {
	ID          string  `json:"id"`
	Hostname    string  `json:"hostname"`
	URL         string  `json:"url"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Framework   string  `json:"framework"` // "vanilla" | "astro"
	Status      string  `json:"status"`    // "active" | "deleted" | "expired" | "blocked"
	FileCount   int64   `json:"fileCount"`
	Size        int64   `json:"size"`
	ExpiresAt   *string `json:"expiresAt"`
	UpdatedAt   string  `json:"updatedAt"`
	ServerID    *string `json:"serverId"`
}

// HostedSitesList is the list codec result: {sites, limit, used}.
type HostedSitesList struct {
	Sites []HostedSite
	Limit int64
	Used  int64
}

// ErrHostedSiteNotFound marks a delete of a site the producer does
// not hold for this host (Bun hostedSiteNotFound). The handler maps
// it to the Bun 409 text; any other producer error maps to the
// redacted generic 409.
var ErrHostedSiteNotFound = errors.New("hosted site not found")

// HostedSitesListFunc is the list producer seam (Bun
// listServerSites: the central-auth server-scoped list). Nil
// disables hosted-sites-v1: handlers answer the Bun gated 400 and
// the capability stays unannounced.
type HostedSitesListFunc func(ctx context.Context) (HostedSitesList, error)

// HostedSiteDeleteFunc is the delete producer seam (Bun
// deleteServerSite). Return ErrHostedSiteNotFound for a site this
// host does not hold.
type HostedSiteDeleteFunc func(ctx context.Context, siteID string) error

// HostedSitesDeps is everything the hosted-sites routes need. Both
// seams must be wired for the capability to announce; a half-wired
// deps value (only one seam) still serves the other route's gated
// 400 and announces nothing.
type HostedSitesDeps struct {
	Sites  HostedSitesListFunc
	Delete HostedSiteDeleteFunc
}

type hostedSitesService struct {
	deps HostedSitesDeps
}

// hostedSitesNearWalletRefs is the near-wallet-v1 route set
// (NEAR_WALLET_ROUTES): the def ensure below merges these refs
// idempotently with the ones WithMiscAdminCapabilities registers
// the gated handlers for. This attach never registers those routes.
var hostedSitesNearWalletRefs = []RouteRef{
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/status"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/create"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/set-budget"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/set-agents"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/renew-grant"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/freeze"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/unfreeze"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/deposit"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/save-rule"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/remove-rule"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/allow-payment"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/cancel-signing"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/check-backup"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/disconnect"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/signing-page"},
	{Method: "POST", Path: "/v1/admin/near-wallet/v1/signature"},
}

// WithHostedSitesCapabilities appends the hosted-sites-v1 routes and
// ensures the manifest entries of all four surfaces this lane
// decides. It announces hosted-sites-v1 ONLY when both producer
// seams are wired; hosted-site-event-markers, near-payment-v1 and
// near-wallet-v1 are declared and never announced (see the file
// header). Call it once at startup — a second call would duplicate
// the routes (same contract as WithMiscAdminCapabilities). It
// returns the capability names it announced, for the daemon to log.
func (r *Router) WithHostedSitesCapabilities(deps HostedSitesDeps) []string {
	svc := &hostedSitesService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: HostedSitesListRoute, Capability: HostedSitesCapability, Handler: svc.list},
		{Method: "POST", Pattern: HostedSitesDeleteRoute, Capability: HostedSitesCapability, Handler: svc.remove},
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(HostedSitesCapability, routeRefsOf(routes))
	// Declared-never-announced surfaces decided by this lane: the
	// marker and the payment projection own no routes here (their
	// defs merge as no-ops with baseline_caps_ext/routines_markers);
	// near-wallet's handlers live in the misc-admin attach.
	r.ensureCapabilityDefLocked(HostedSiteEventMarkersCapability, nil)
	r.ensureCapabilityDefLocked(RoutinesMarkersNearPaymentCapability, nil)
	r.ensureCapabilityDefLocked(NearWalletCapability, hostedSitesNearWalletRefs)

	attached := []string{}
	if deps.Sites != nil && deps.Delete != nil {
		r.setAnnouncedLocked(HostedSitesCapability)
		attached = append(attached, HostedSitesCapability)
	}
	return attached
}

// --- sanitizers ---------------------------------------------------------------

// Wire bounds from the hosted-sites-v1 codec (admin-wire string(n)
// counters are UTF-16 units, JS .length semantics).
const (
	hostedSitesHostnameMaxUTF16    = 253
	hostedSitesURLMaxUTF16         = 2048
	hostedSitesTitleMaxUTF16       = 1024
	hostedSitesDescriptionMaxUTF16 = 4096
	hostedSitesTimestampMaxUTF16   = 64
	hostedSitesIdentifierMaxUTF16  = 128
	hostedSitesListCap             = 1000
)

// sanitizeHostedSites projects seam rows onto the codec: enum/shape
// violations and negative counts drop the row, ids dedupe (first
// wins), the list is capped at the codec bound. Entries outside the
// codec are dropped, never repaired.
func sanitizeHostedSites(sites []HostedSite) []HostedSite {
	out := make([]HostedSite, 0, len(sites))
	seen := make(map[string]bool, len(sites))
	for _, site := range sites {
		if !hostedSitesIdentifierValid(site.ID) || seen[site.ID] {
			continue
		}
		if utf16Len(site.Hostname) > hostedSitesHostnameMaxUTF16 ||
			utf16Len(site.URL) > hostedSitesURLMaxUTF16 ||
			utf16Len(site.Title) > hostedSitesTitleMaxUTF16 ||
			utf16Len(site.Description) > hostedSitesDescriptionMaxUTF16 ||
			utf16Len(site.UpdatedAt) > hostedSitesTimestampMaxUTF16 {
			continue
		}
		switch site.Framework {
		case "vanilla", "astro":
		default:
			continue
		}
		switch site.Status {
		case "active", "deleted", "expired", "blocked":
		default:
			continue
		}
		if site.FileCount < 0 || site.Size < 0 {
			continue
		}
		if site.ExpiresAt != nil && utf16Len(*site.ExpiresAt) > hostedSitesTimestampMaxUTF16 {
			continue
		}
		if site.ServerID != nil && !hostedSitesIdentifierValid(*site.ServerID) {
			continue
		}
		seen[site.ID] = true
		out = append(out, site)
		if len(out) >= hostedSitesListCap {
			break
		}
	}
	return out
}

// hostedSitesIdentifierValid mirrors the admin-wire `identifier`
// decoder: a non-empty string of at most 128 UTF-16 units.
func hostedSitesIdentifierValid(value string) bool {
	return value != "" && utf16Len(value) <= hostedSitesIdentifierMaxUTF16
}

// hostedSitesCount clamps a seam count onto the codec `count`
// decoder domain (safe non-negative integers): negatives read as 0.
func hostedSitesCount(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

// errHostedSiteConflict is the Bun route's 409 for producer
// failures (route-hosted-sites.ts:26), with the message redacted.
func errHostedSiteConflict(message string) *Error {
	return &Error{Code: "hosted_site_error", Message: message, Status: 409}
}

// --- hosted-sites-v1 handlers ---------------------------------------------------

// list serves POST /v1/hosted-sites/list {} -> {sites, limit, used}.
// A nil Sites seam answers the Bun gated 400 before any body check.
func (s *hostedSitesService) list(ctx context.Context, req Request) (Result, error) {
	if s.deps.Sites == nil {
		return Result{}, errUnsupported(hostedSitesUnsupportedMessage)
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	raw, err := s.deps.Sites(ctx)
	if err != nil {
		return Result{}, errHostedSiteConflict(hostedSiteOperationFailed)
	}
	sites := sanitizeHostedSites(raw.Sites)
	wire := make([]any, 0, len(sites))
	for _, site := range sites {
		wire = append(wire, site)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"sites": wire,
		"limit": hostedSitesCount(raw.Limit),
		"used":  hostedSitesCount(raw.Used),
	}}, nil
}

// remove serves POST /v1/hosted-sites/delete {siteId} -> {}. Bun
// order: gated 400 (no producer) before requireAdmin, admin before
// body parse. ErrHostedSiteNotFound answers the Bun 409 text; any
// other producer error answers the redacted generic 409.
func (s *hostedSitesService) remove(ctx context.Context, req Request) (Result, error) {
	if s.deps.Delete == nil {
		return Result{}, errUnsupported(hostedSitesUnsupportedMessage)
	}
	if req.Peer.IsRemote() && !req.Peer.IsAdmin() {
		return Result{}, errAdminRequired()
	}
	raw, err := decodeExactBody(req.Body, "siteId")
	if err != nil {
		return Result{}, err
	}
	siteID, err := decodeRawString(raw, "siteId")
	if err != nil || !hostedSitesIdentifierValid(siteID) {
		return Result{}, errInvalid("Site id is required.")
	}
	if err := s.deps.Delete(ctx, siteID); err != nil {
		if errors.Is(err, ErrHostedSiteNotFound) {
			return Result{}, errHostedSiteConflict(hostedSiteNotFoundMessage)
		}
		return Result{}, errHostedSiteConflict(hostedSiteOperationFailed)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}
