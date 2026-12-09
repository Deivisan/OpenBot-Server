// Capability manifest entries for whatsapp-status-reactions-v1 and
// whatsapp-working-message-v1 (lane whatsapp_status).
//
// Pinned contracts (fork Deivisan/openbot @ 5221b9a222):
//
//   - packages/contracts/src/team-protocol/whatsapp-status-reactions-v1.ts:
//     POST /v1/admin/connectors/whatsapp/status-reactions (empty ->
//     {numbers: [{workspaceId, flag}]}) and .../update
//     ({workspaceId, flag} -> {}).
//   - whatsapp-working-message-v1.ts: the same two routes under
//     .../working-message[/update].
//
// Producer state:
//   - status-reactions: the WhatsApp ingress already reacts to
//     messages (session.React); the lane added the preference read
//     and the gate in whatsapp_ingress.go, so an engine built by
//     wireWhatsAppEngine is a real producer. Announce when the
//     engine is present.
//   - working-message: the Go host has no status-post producer yet
//     (the Bun driver posts a "working" status and the Go engine
//     does not). Declare the defs+routes so the table is complete,
//     but keep it unannounced until a status-post producer exists.
package teamapi

// Capability names (pinned *-v1 contracts above). The connectors
// route table uses the same strings (CapabilityWhatsAppStatusReactions
// and CapabilityWhatsAppWorkingMessage).
const (
	WhatsAppStatusReactionsCapability = "whatsapp-status-reactions-v1"
	WhatsAppWorkingMessageCapability  = "whatsapp-working-message-v1"
)

var (
	whatsappStatusReactionsRouteRefs = []RouteRef{
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/status-reactions"},
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/status-reactions/update"},
	}
	whatsappWorkingMessageRouteRefs = []RouteRef{
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/working-message"},
		{Method: "POST", Path: "/v1/admin/connectors/whatsapp/working-message/update"},
	}
)

// WithWhatsAppStatusCapabilities declares both defs with their pinned
// route sets and announces each one only when its producer is live.
// It is idempotent and returns the announced names for the daemon log.
func (r *Router) WithWhatsAppStatusCapabilities(statusReactions, workingMessage bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(WhatsAppStatusReactionsCapability, whatsappStatusReactionsRouteRefs)
	r.ensureCapabilityDefLocked(WhatsAppWorkingMessageCapability, whatsappWorkingMessageRouteRefs)
	announced := make([]string, 0, 2)
	if statusReactions {
		r.setAnnouncedLocked(WhatsAppStatusReactionsCapability)
		announced = append(announced, WhatsAppStatusReactionsCapability)
	}
	if workingMessage {
		r.setAnnouncedLocked(WhatsAppWorkingMessageCapability)
		announced = append(announced, WhatsAppWorkingMessageCapability)
	}
	return announced
}
