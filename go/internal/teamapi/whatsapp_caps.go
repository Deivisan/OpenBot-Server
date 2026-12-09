// Capability manifest entries for whatsapp-read-only-v1 and
// whatsapp-every-message-v1: the two WhatsApp connector settings
// capabilities whose four routes connectors.Routes already serves
// (connectors/whatsapp_wiring.go, whatsappWiringExtraRoutes).
//
// Pinned contracts (fork Deivisan/openbot @ 5221b9a222):
//
//   - packages/contracts/src/team-protocol/whatsapp-read-only-v1.ts:3-16
//     WHATSAPP_READ_ONLY_CAPABILITY = "whatsapp-read-only-v1"; list
//     POST /v1/admin/connectors/whatsapp/read-only (request `empty`,
//     response {numbers: [{workspaceId, readOnly: string[]}]}) and
//     update POST .../read-only/update ({workspaceId, senderId,
//     readOnly} -> {}).
//   - packages/contracts/src/team-protocol/whatsapp-every-message-v1.ts:3-16
//     the every-message twins ({workspaceId, groupId, everyMessage}).
//
// Bun producers mirror the codecs exactly
// (src/main/team-api/route-whatsapp-read-only.ts:15-41 and
// route-whatsapp-every-message.ts:15-43): both list routes ignore the
// body and answer {numbers} over every account of whatsappOverview;
// both update routes parse the canonical input and answer {}.
//
// Announcement gate: the defs are declared here (unannounced) so the
// guard knows the full route set, and announced only when the daemon
// passes enginePresent=true — i.e. wireWhatsAppEngine actually built
// the real engine (transport included) instead of leaving the honest
// nil-engine adapter. Without an engine the routes still answer the
// honest empty shapes but the capabilities stay unannounced: the app
// must not be told a linked-number feature exists when no number can
// ever link. This is stricter than the Bun connectors gate
// (announce-on-service-object, connectors.go) by design of this lane.
//
// Shape dependency (coordinator, same batch): the routes currently
// served by whatsappWiringExtraRoutes use shapes inferred before the
// contracts were on this host (workspaceId-scoped list answers). The
// codec-faithful handlers live in connectors/whatsapp_caps.go
// (whatsappCapsExtraRoutes); the coordinator swaps the one call in
// connectors/routes.go and adds the WithWhatsAppExtraCapabilities
// call after wireWhatsAppEngine in daemon.go as one atomic batch.
// Announcing before the swap would pass Router.Validate (it proves
// handler existence, not shape fidelity) while breaking the app's
// list decode, so the two changes must land together.
package teamapi

// Capability names (the pinned *-v1 contracts above). The route
// table labels in the connectors package use the same strings
// (connectors.CapabilityWhatsAppReadOnly /
// CapabilityWhatsAppEveryMessage).
const (
	WhatsAppReadOnlyCapability     = "whatsapp-read-only-v1"
	WhatsAppEveryMessageCapability = "whatsapp-every-message-v1"
)

// whatsappCapsContractPresent records that both contracts exist at
// the pin (file:line evidence in the header). It is a var, not a
// const, only so the hermetic tests can prove the no-contract no-op
// branch; production code never mutates it.
var whatsappCapsContractPresent = true

// Route sets owned by the two capabilities (WHATSAPP_*_ROUTES in the
// contracts). All POST, mirroring the codecs.
var (
	whatsappReadOnlyRouteRefs = []RouteRef{
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/read-only"},
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/read-only/update"},
	}
	whatsappEveryMessageRouteRefs = []RouteRef{
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/every-message"},
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/every-message/update"},
	}
)

// WithWhatsAppExtraCapabilities declares the manifest defs for
// whatsapp-read-only-v1 and whatsapp-every-message-v1 with their
// exact pinned route sets and announces both only when the
// contracts are present at the pin AND enginePresent is true (the
// daemon passes whether wireWhatsAppEngine built the real engine).
//
//   - No contract at the pin: total no-op (no defs declared), nil.
//   - Contract but no engine: defs declared unannounced, routes keep
//     answering their honest shapes, nil.
//   - Contract and engine: both announced; returns the two names
//     for the daemon to log.
//
// The four routes themselves are appended by the connectors package
// (connectors.Routes -> whatsappCapsExtraRoutes after the
// coordinator's swap); this attach only owns the manifest side, so
// Router.Validate still fails the startup if an announced capability
// somehow has no served route. Idempotent: a second call merges no
// duplicate defs or refs (ensureCapabilityDefLocked).
func (r *Router) WithWhatsAppExtraCapabilities(enginePresent bool) []string {
	if !whatsappCapsContractPresent {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(WhatsAppReadOnlyCapability, whatsappReadOnlyRouteRefs)
	r.ensureCapabilityDefLocked(WhatsAppEveryMessageCapability, whatsappEveryMessageRouteRefs)
	if !enginePresent {
		return nil
	}
	r.setAnnouncedLocked(WhatsAppReadOnlyCapability)
	r.setAnnouncedLocked(WhatsAppEveryMessageCapability)
	return []string{WhatsAppReadOnlyCapability, WhatsAppEveryMessageCapability}
}
