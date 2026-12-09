// MCP wire (lane mcp_wire): the coordinator-facing mount that turns
// a userData dir (or a pre-loaded store) into the producer deps the
// mcp_tail attach consumes, and injects them through
// WithMCPTailCapabilities. The producers themselves live in
// mcp_producers_store.go / mcp_producers_impl.go (CRUD, masking,
// access revisions, sealed sign-in-app secrets) and their injected
// seams in mcp_producers_attach.go; this file only DERIVES and
// ATTACHES — it adds no route, no producer and no announcement of its
// own. Announcing stays WithMCPTailCapabilities' job (the Bun pair
// gates), so this lane cannot announce a capability without route +
// real producer; it can only feed it a complete or incomplete deps
// value and let the gates fall where they fall.
//
// Why this layer exists: WithMCPProducers (mcp_producers_attach.go)
// takes an already-loaded *MCPProducersStore, so the coordinator
// would otherwise hand-roll three mounts in the daemon — load the
// store from userData, derive the obk1 cipher for the sign-in-app
// secrets, and close the agent-access roles func over the access
// store. WithMCPWire bundles exactly those mounts:
//
//   - Store source, in precedence order: a pre-loaded deps.Store
//     (tests, or a coordinator that already loaded one), else
//     LoadMCPProducersStore(deps.UserData, cipher) with the cipher
//     taken from deps.Cipher or derived via
//     store.EnsureCipher(store.KeyPath(userData)) (the daemon's
//     existing pattern: the key file is created 0600 on first use).
//     A nil cipher inside a pre-loaded store refuses secret-bearing
//     sign-in-app saves instead of falling back to plaintext (the
//     producers' rule, not re-decided here).
//   - Roles: MCPWireRolesFunc(userData) builds the AgentAccessStore
//     the agent-access routes already use
//     (filepath.Join(dir, AgentAccessFileName)) and returns
//     Load().Roles per call, so producer masking/level computation
//     sees the live matrix. nil Roles = everyone + ownership only.
//   - Seams: Launcher and OAuth pass through untouched. A nil
//     launcher keeps the test route honest-degraded per call; a nil
//     OAuth keeps mcp-sign-in-v1 / mcp-sign-in-app-v1 gated.
//
// Failure posture — attach gated, never half-announced: when no
// store source is given, the cipher cannot be derived, or the store
// file fails to load, WithMCPWire still attaches through
// WithMCPTailCapabilities with EMPTY deps (the identical gated 400
// state the daemon ships today, mcp-many-servers-v1 aside) and
// returns the mount error for the daemon to log. Callers must check
// the error: a nil error with capabilities in the returned list is
// the only path that announces. The internal/mcp agent bridge is
// deliberately NOT a source here: it is the token-bearing ACP tool
// bridge, not the user-servers store (see mcp_admin.go's header).
package teamapi

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// MCPWireDeps is everything WithMCPWire needs to mount the MCP
// producers. Exactly one store source must be set: Store (already
// loaded; wins over UserData and keeps its own cipher) or UserData
// (the store is loaded from it, deriving the cipher when Cipher is
// nil). Launcher, OAuth and Roles are the producers' injectable
// seams; nil keeps their honest gated/degraded states.
type MCPWireDeps struct {
	UserData string
	Store    *MCPProducersStore
	Cipher   *store.Cipher

	Launcher MCPProducersLauncher
	OAuth    MCPProducersOAuth
	Roles    func() []AgentAccessRole
}

// LoadMCPWireStore loads (or initializes empty) the producers store
// in dir — a thin, named mount over LoadMCPProducersStore so the
// coordinator's wiring reads as this lane's surface. A corrupt or
// foreign file is an error; the caller attaches gated instead of
// silently discarding saved servers.
func LoadMCPWireStore(dir string, cipher *store.Cipher) (*MCPProducersStore, error) {
	st, err := LoadMCPProducersStore(dir, cipher)
	if err != nil {
		return nil, fmt.Errorf("mcp_wire: %w", err)
	}
	return st, nil
}

// MCPWireRolesFunc closes the agent-access roles lookup over one
// userData dir: each call re-loads the access matrix
// (AgentAccessStore.Load sanitizes and never errors) and returns
// its Roles. An empty dir yields nil (no custom roles).
func MCPWireRolesFunc(userData string) func() []AgentAccessRole {
	if userData == "" {
		return nil
	}
	access := &AgentAccessStore{Path: filepath.Join(userData, AgentAccessFileName)}
	return func() []AgentAccessRole {
		return access.Load().Roles
	}
}

// BuildMCPWireTailDeps derives the MCPTailDeps WithMCPTailCapabilities
// consumes from one store plus the injectable seams. It is the pure
// derivation behind WithMCPWire (and the exact value a coordinator
// that prefers calling WithMCPTailCapabilities itself should pass):
// a nil store derives all-nil deps (no producer fabricated), a nil
// OAuth derives a nil SignIns (sign-in capabilities stay gated).
func BuildMCPWireTailDeps(st *MCPProducersStore, launcher MCPProducersLauncher, oauth MCPProducersOAuth, roles func() []AgentAccessRole) MCPTailDeps {
	return MCPTailDeps{
		Servers: NewMCPProducersServersProducer(st, launcher, roles),
		Access:  NewMCPProducersAccessProducer(st, roles),
		SignIns: NewMCPProducersSignInsProducer(st, oauth, roles),
	}
}

// MCPWireDerivedCapabilities is the deterministic announcement mirror
// of WithMCPTailCapabilities' pair gates for a given deps value:
// servers alone; access with servers; sign-in and sign-in-app with
// servers+sign-ins; mcp-many-servers-v1 always (Bun fallthrough);
// mcp-accounts-v1 / mcp-member-access-v1 never. It exists so the
// wire tests can pin derivation and announcement against each other
// (any drift between this mirror and the real attach fails them);
// production code must not announce from it — WithMCPTailCapabilities
// owns the announcement. deps fields must come from
// BuildMCPWireTailDeps (a typed-nil producer would read as wired).
func MCPWireDerivedCapabilities(deps MCPTailDeps) []string {
	out := []string{}
	if deps.Servers != nil {
		out = append(out, MCPServersCapability)
		if deps.Access != nil {
			out = append(out, MCPAccessCapability)
		}
		if deps.SignIns != nil {
			out = append(out, MCPSignInCapability, MCPSignInAppCapability)
		}
	}
	out = append(out, MCPManyServersCapability)
	return out
}

// WithMCPWire mounts the MCP producers for this router and attaches
// them, gated-honest on any mount failure. Call it once at startup
// AFTER WithMCPAdmin (it upserts through WithMCPTailCapabilities,
// replacing the empty-deps tail attach — do not keep an empty-deps
// WithMCPTailCapabilities call after it, or the gated handlers would
// be re-upserted over the wired ones).
//
// On success it returns the capability names the tail attach newly
// announced. On failure it returns whatever the gated re-assert
// announced (nothing new once WithMCPAdmin ran) plus the mount
// error; the routes stay in the Bun-headless gated 400 state.
func (r *Router) WithMCPWire(deps MCPWireDeps) ([]string, error) {
	st := deps.Store
	if st == nil {
		if deps.UserData == "" {
			announced := r.WithMCPTailCapabilities(MCPTailDeps{})
			return announced, errors.New("mcp_wire: no store source (Store is nil and UserData is empty)")
		}
		cipher := deps.Cipher
		if cipher == nil {
			derived, err := store.EnsureCipher(store.KeyPath(deps.UserData))
			if err != nil {
				announced := r.WithMCPTailCapabilities(MCPTailDeps{})
				return announced, fmt.Errorf("mcp_wire: derive cipher: %w", err)
			}
			cipher = derived
		}
		loaded, err := LoadMCPWireStore(deps.UserData, cipher)
		if err != nil {
			announced := r.WithMCPTailCapabilities(MCPTailDeps{})
			return announced, err
		}
		st = loaded
	}
	tail := BuildMCPWireTailDeps(st, deps.Launcher, deps.OAuth, deps.Roles)
	return r.WithMCPTailCapabilities(tail), nil
}
