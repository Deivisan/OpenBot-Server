// Capability defs for the vault connectors implemented by lanes
// onepassword and bitwarden: onepassword-connector-v1 and
// bitwarden-connector-v1. The routes live in internal/connectors
// (onepassword_connector.go / bitwarden_connector.go); this file owns
// only the manifest side, so the routers can announce them once the
// daemon builds the services.
//
// Contracts (fork pin, packages/contracts/src/team-protocol/):
//   - onepassword-connector-v1.ts: status/connect/disconnect, POST
//     under /v1/admin/connectors/onepassword/.
//   - bitwarden-connector-v1.ts: the same three routes under
//     /v1/admin/connectors/bitwarden/.
package teamapi

const (
	OnePasswordCapability = "onepassword-connector-v1"
	BitwardenCapability   = "bitwarden-connector-v1"
)

var (
	onePasswordRouteRefs = []RouteRef{
		{Method: "POST", Path: "/v1/admin/connectors/onepassword/status"},
		{Method: "POST", Path: "/v1/admin/connectors/onepassword/connect"},
		{Method: "POST", Path: "/v1/admin/connectors/onepassword/disconnect"},
	}
	bitwardenRouteRefs = []RouteRef{
		{Method: "POST", Path: "/v1/admin/connectors/bitwarden/status"},
		{Method: "POST", Path: "/v1/admin/connectors/bitwarden/connect"},
		{Method: "POST", Path: "/v1/admin/connectors/bitwarden/disconnect"},
	}
)

// WithOnePasswordCapability declares and announces
// onepassword-connector-v1 when present. Idempotent; returns the
// announced name for the daemon log.
func (r *Router) WithOnePasswordCapability(present bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(OnePasswordCapability, onePasswordRouteRefs)
	if !present {
		return nil
	}
	r.setAnnouncedLocked(OnePasswordCapability)
	return []string{OnePasswordCapability}
}

// WithBitwardenCapability declares and announces
// bitwarden-connector-v1 when present.
func (r *Router) WithBitwardenCapability(present bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(BitwardenCapability, bitwardenRouteRefs)
	if !present {
		return nil
	}
	r.setAnnouncedLocked(BitwardenCapability)
	return []string{BitwardenCapability}
}
