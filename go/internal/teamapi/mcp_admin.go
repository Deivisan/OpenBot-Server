// MCP admin surfaces, honest gated first step (inventory §6 mcp,
// 4 modules, plus the mcp-v1 base routes §9 / L4 "mcp-v1 base").
//
// What the Bun HEADLESS host actually does today (fork pin, read-only
// evidence):
//
//   - packages/server-headless/src/main.ts passes no mcpServers, no
//     mcpSignIns, no mcpAccess and no signInRelay to TeamApiServer
//     (main.ts:1088-1167), so #servedCapabilities gates mcp-servers-v1,
//     mcp-accounts-v1, mcp-sign-in-v1, mcp-member-access-v1,
//     mcp-access-v1 and mcp-sign-in-app-v1 OFF (team-api-server.ts:
//     3612, 3619-3628). mcp-many-servers-v1 has no gate case and is
//     announced by the fallthrough `return true` (:3891).
//   - The Bun route files answer 400 mcpUnsupported ("MCP servers are
//     not supported by this connection.", en/error/team.ts:175)
//     before any member-access check: route-mcp.ts:52-53 (base
//     list/save/remove/toggle/test), route-mcp-access.ts:22-23,
//     route-mcp-sign-in.ts:30-31, route-mcp-sign-in-app.ts:24-25.
//     The sign-in relay routes (in providers_gated.go) answer their
//     own named refusal the same way (route-sign-in-relay.ts:49-50).
//
// The internal MCP bridge is NOT a producer for these routes, so it
// is deliberately not wired here: go/internal/mcp.Server is the
// agent-tool bridge (one loopback namespace server whose
// session/new entry — internal/mcp/mcp.go Servers() — carries a
// bearer token). Its shape is acp.MCPServer, not the user-config
// wire of mcp-v1.ts (mcpServerConfigWire: id/name/transport/command/
// args/env/...), and listing it would leak the bridge token to the
// app. Bun headless makes the same cut from the other side: the
// AgentService credential callback mcpServers: () => [] exists
// (main.ts:662) but TeamApiServer still gates the routes off. No
// user-MCP-servers store exists in this host; when one lands, its
// seam replaces the gate (and mcp-servers-v1 announces then, like
// Bun with the option passed).
//
// Admin flag: the gated routes carry no Admin flag because the Bun
// gate precedes requireMcpAccess / requireAdmin — every peer gets
// the same named 400 in the gated state (providers_gated.go header).
//
// Announce policy: mcp-many-servers-v1 ANNOUNCED (Bun fallthrough,
// side projection raising the servers list limit 32 -> 100;
// team-api-server.ts:3193 wires the response transform on the peer
// claim). mcp-servers-v1 (base), mcp-access-v1, mcp-sign-in-v1 and
// mcp-sign-in-app-v1 stay unannounced, matching Bun headless.
package teamapi

// Capability names (the pinned *-v1 contracts, §6 mcp + base mcp-v1).
const (
	MCPServersCapability      = "mcp-servers-v1"
	MCPManyServersCapability  = "mcp-many-servers-v1"
	MCPMemberAccessCapability = "mcp-member-access-v1"
	MCPAccountsCapability     = "mcp-accounts-v1"
	MCPSignInCapability       = "mcp-sign-in-v1"
	MCPSignInAppCapability    = "mcp-sign-in-app-v1"
	MCPAccessCapability       = "mcp-access-v1"
)

// mcpUnsupportedMessage is the Bun gated refusal text
// (en/error/team.ts:175), answered 400 by every route here.
const mcpUnsupportedMessage = "MCP servers are not supported by this connection."

// MCPAdminDeps is everything the gated MCP admin routes need. It is
// intentionally empty today: no user-MCP-servers producer exists in
// this host (see file header). The seam lands here when one does.
type MCPAdminDeps struct{}

// WithMCPAdmin appends the MCP admin routes in their Bun-headless
// gated state and announces only mcp-many-servers-v1. Call it once
// at startup. It returns the capability names it announced, for the
// daemon to log.
func (r *Router) WithMCPAdmin(deps MCPAdminDeps) []string {
	// Base mcp-v1 routes (MCP_ROUTES): list is the only GET.
	baseRoutes := []Route{
		{Method: "GET", Pattern: "/v1/mcp-servers", Capability: MCPServersCapability, Handler: gatedRefusalHandler(mcpUnsupportedMessage)},
		{Method: "POST", Pattern: "/v1/mcp-servers/save", Capability: MCPServersCapability, Handler: gatedRefusalHandler(mcpUnsupportedMessage)},
		{Method: "POST", Pattern: "/v1/mcp-servers/delete", Capability: MCPServersCapability, Handler: gatedRefusalHandler(mcpUnsupportedMessage)},
		{Method: "POST", Pattern: "/v1/mcp-servers/toggle", Capability: MCPServersCapability, Handler: gatedRefusalHandler(mcpUnsupportedMessage)},
		{Method: "POST", Pattern: "/v1/mcp-servers/test", Capability: MCPServersCapability, Handler: gatedRefusalHandler(mcpUnsupportedMessage)},
	}
	accessRoutes := gatedPostRoutes(MCPAccessCapability, mcpUnsupportedMessage,
		"/v1/mcp-access",
		"/v1/mcp-access/set",
	)
	signInRoutes := gatedPostRoutes(MCPSignInCapability, mcpUnsupportedMessage,
		"/v1/admin/mcp-servers/sign-in/start",
		"/v1/admin/mcp-servers/sign-in/status",
		"/v1/admin/mcp-servers/sign-in/cancel",
		"/v1/admin/mcp-servers/sign-out",
		"/v1/admin/mcp-servers/sign-ins",
	)
	signInAppRoutes := gatedPostRoutes(MCPSignInAppCapability, mcpUnsupportedMessage,
		"/v1/admin/mcp-servers/sign-in-app",
		"/v1/admin/mcp-servers/sign-in-app/save",
		"/v1/admin/mcp-servers/sign-in-app/remove",
	)

	groups := []struct {
		capability string
		routes     []Route
	}{
		{MCPServersCapability, baseRoutes},
		{MCPAccessCapability, accessRoutes},
		{MCPSignInCapability, signInRoutes},
		{MCPSignInAppCapability, signInAppRoutes},
	}
	// Side-projection markers Bun gates on pairs of options
	// (mcpServers+mcpSignIns, mcpServers+mcpServerOwners): manifest
	// entries only, unannounced. mcp-many-servers-v1 is announced
	// below (Bun fallthrough).
	sideCapabilities := []string{MCPAccountsCapability, MCPMemberAccessCapability, MCPManyServersCapability}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, group := range groups {
		r.routes = append(r.routes, group.routes...)
		r.ensureCapabilityDefLocked(group.capability, routeRefsOf(group.routes))
	}
	for _, name := range sideCapabilities {
		r.ensureCapabilityDefLocked(name, nil)
	}
	r.setAnnouncedLocked(MCPManyServersCapability)
	return []string{MCPManyServersCapability}
}
