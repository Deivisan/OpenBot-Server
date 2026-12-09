// Capability def for whatsapp-agent-connector-v1 (lane
// whatsapp_agent_transport). Routes/service/gate live in
// internal/connectors; this manifest entry is announced only when the
// Cloud API polling transport is live with a real probe.
//
// Contract (fork pin, packages/contracts/src/team-protocol/
// whatsapp-agent-connector-v1.ts): overview/connect/disconnect POST
// under /v1/admin/connectors/whatsapp-agent/.
package teamapi

const WhatsAppAgentCapability = "whatsapp-agent-connector-v1"

var whatsAppAgentRouteRefs = []RouteRef{
	{Method: "POST", Path: "/v1/admin/connectors/whatsapp-agent/overview"},
	{Method: "POST", Path: "/v1/admin/connectors/whatsapp-agent/connect"},
	{Method: "POST", Path: "/v1/admin/connectors/whatsapp-agent/disconnect"},
}

// WithWhatsAppAgentCapabilities declares the def and announces it only
// when the polling transport is live (the daemon passes
// len(announced)>0 from connectors.WithWhatsAppAgentTransport).
func (r *Router) WithWhatsAppAgentCapabilities(announce bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(WhatsAppAgentCapability, whatsAppAgentRouteRefs)
	if !announce {
		return nil
	}
	r.setAnnouncedLocked(WhatsAppAgentCapability)
	return []string{WhatsAppAgentCapability}
}
