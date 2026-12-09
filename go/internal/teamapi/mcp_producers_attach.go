// MCP producers (lane mcp_producers): injected seams and the
// attach that turns the persistent store into the producers the
// mcp_tail attach (WithMCPTailCapabilities, mcp_tail_caps.go)
// consumes. The store and producer implementations live in
// mcp_producers_store.go / mcp_producers_impl.go.
//
// Activation conditions, stated plainly (no fabricated producer):
//
//   - Servers + access (mcp-servers-v1, mcp-access-v1) are fully
//     real once a store is loaded: CRUD, Bun validation,
//     masking/restore, owners, revision-checked access sets.
//     The only delegation is the test route's probe: with a nil
//     launcher it answers an honest {toolCount:0,error:...},
//     never a fake success. Wiring a real launcher (an MCP
//     client probe over stdio/http) is the coordinator's seam to
//     fill; until then the capability is announced on the strength
//     of the four CRUD routes plus access, exactly like the Bun
//     gate (presence of the mcpServers option), and the test
//     degradation is visible per call.
//   - Sign-in + sign-in-app (mcp-sign-in-v1, mcp-sign-in-app-v1)
//     announce ONLY with a real OAuth seam (the browser flow +
//     token store behind Bun's McpHostSignIns). This host has no
//     browser host or OAuth authority yet, so the coordinator
//     wires OAuth=nil today and those two capabilities stay in
//     the gated 400 state. The seam interface below is the exact
//     surface the coordinator's implementation must cover;
//     tests substitute a fake.
//   - The client-secret vault is the store's obk1 cipher
//     (LoadMCPProducersStore's second argument): with a nil
//     cipher, secret-bearing sign-in-app saves are refused
//     instead of falling back to plaintext.
//
// Announce rule: WithMCPProducers builds producers only from a
// loaded store (constructors return nil otherwise) and hands
// them to WithMCPTailCapabilities, which owns the route upserts
// and the Bun pair gates (access/sign-in only announce together
// with servers). It returns the capability names the tail attach
// newly announced, for the daemon to log.
package teamapi

import (
	"context"
)

// MCPProducersLauncher is the test-route probe seam (Bun
// AgentService.testMcpServer over McpGateway.test: connect to the
// configured server, initialize, count tools; connection failures
// come back as {toolCount:0, error:<text>}, not as Go errors).
// Implementations receive the caller-resolved config (masked
// secrets already restored host-side) and must honor ctx. A nil
// launcher keeps the test route honest-degraded (see header).
type MCPProducersLauncher interface {
	TestMCPProducersServer(ctx context.Context, config MCPTailServerConfig) (MCPTailTestResult, error)
}

// MCPProducersOAuth is the browser sign-in seam behind Bun's
// McpHostSignIns + McpOAuthAuthority: Start opens the private
// browser tab and drives the OAuth flow for the config (5-minute
// Bun timeout), Status polls the in-flight/just-finished flow
// for a URL, SignedIn reports whether a valid token record
// exists for the server's resource, SignOut drops it, and the
// redirect URL feeds the sign-in-app state. Token storage (the
// encrypted record) stays behind this seam; this lane's store
// only persists the signed-in flag the flow completes with.
type MCPProducersOAuth interface {
	StartMCPProducersSignIn(ctx context.Context, config MCPTailServerConfig) error
	MCPProducersSignInStatus(ctx context.Context, url string) (MCPTailSignInStatus, error)
	CancelMCPProducersSignIn(ctx context.Context, url string) error
	SignOutMCPProducersServer(ctx context.Context, config MCPTailServerConfig) error
	MCPProducersSignedIn(ctx context.Context, config MCPTailServerConfig) (bool, error)
	// MCPProducersSignInRedirectURL returns the loopback redirect
	// the sign-in app must register, or nil when the flow has no
	// fixed redirect. Pure lookup, no IO (called under the store
	// lock for the app projection).
	MCPProducersSignInRedirectURL(config MCPTailServerConfig) *string
}

// MCPProducersDeps is everything WithMCPProducers needs. Store
// is required for any producer to exist; Launcher and OAuth are
// the injectable seams above; Roles resolves the agent-access
// roles (daemon: AgentAccessStore.Load().Roles) for member level
// computation — nil means levels come from everyone + ownership.
type MCPProducersDeps struct {
	Store    *MCPProducersStore
	Launcher MCPProducersLauncher
	OAuth    MCPProducersOAuth
	Roles    func() []AgentAccessRole
}

// NewMCPProducersServersProducer builds the servers producer over
// a loaded store; a nil store builds nil (no producer fabricated).
func NewMCPProducersServersProducer(s *MCPProducersStore, launcher MCPProducersLauncher, roles func() []AgentAccessRole) MCPTailServersProducer {
	if s == nil {
		return nil
	}
	return &MCPProducersServersProducer{store: s, launcher: launcher, roles: mcpProducersRolesFunc(roles)}
}

// NewMCPProducersAccessProducer builds the access producer over
// a loaded store; a nil store builds nil.
func NewMCPProducersAccessProducer(s *MCPProducersStore, roles func() []AgentAccessRole) MCPTailAccessProducer {
	if s == nil {
		return nil
	}
	return &MCPProducersAccessProducer{store: s, roles: mcpProducersRolesFunc(roles)}
}

// NewMCPProducersSignInsProducer builds the sign-ins producer;
// a nil store or a nil OAuth seam builds nil, keeping
// mcp-sign-in-v1 / mcp-sign-in-app-v1 gated (the flow's producer
// does not exist without a browser OAuth authority).
func NewMCPProducersSignInsProducer(s *MCPProducersStore, oauth MCPProducersOAuth, roles func() []AgentAccessRole) MCPTailSignInsProducer {
	if s == nil || oauth == nil {
		return nil
	}
	return &MCPProducersSignInsProducer{store: s, oauth: oauth, roles: mcpProducersRolesFunc(roles)}
}

// WithMCPProducers is the coordinator attach: call it once at
// startup AFTER WithMCPAdmin (it upserts through
// WithMCPTailCapabilities, which must run after the gated rows
// exist), replacing the empty-deps tail attach. With a nil store
// it re-asserts the gated state and announces nothing new. It
// returns the capability names newly announced by this call.
func (r *Router) WithMCPProducers(deps MCPProducersDeps) []string {
	return r.WithMCPTailCapabilities(MCPTailDeps{
		Servers: NewMCPProducersServersProducer(deps.Store, deps.Launcher, deps.Roles),
		Access:  NewMCPProducersAccessProducer(deps.Store, deps.Roles),
		SignIns: NewMCPProducersSignInsProducer(deps.Store, deps.OAuth, deps.Roles),
	})
}
