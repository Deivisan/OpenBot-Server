package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// Per-turn agent identity for the bridge (agent-tables lane: the
// shared bridge's Tool.Call carried no caller identity, so the
// execute_data/delete_table resolver yielded "" and refused).
//
// Security posture, plainly: the agent process can NEVER mint or
// choose its identity. The host mints one random per-turn bearer
// token per turn (IdentityRegistry.Issue, 32 random bytes like the
// bridge token), stores only its SHA-256 in the host process, and
// hands the token to that turn's ACP client as the session/new
// Authorization header (ServersForAgent). identityHandler resolves
// the presented bearer token against the registry server-side and
// injects the mapped agent id into the request context; the agent id
// is never read from a header, the request body, or tool arguments,
// and a caller that guesses or invents a token gets the existing 401
// (unknown token falls through to the shared-token check and fails
// it). The shared bridge token is unchanged and carries NO identity:
// a caller presenting it can read (list/query) but execute_data and
// delete_table still refuse. Possession of a live per-turn token is
// the capability — 256 bits of entropy, known only to the turn it was
// issued to, revoked when the turn ends (TurnMCPIdentityHook's
// revoke, wired by the turns driver). Tokens are never logged.
//
// Coordinator wiring (all logic lives in this file; two one-line
// anchors in mcp.go):
//
//   - Server struct: add `identity *IdentityRegistry` (nil until
//     EnableAgentIdentity; ServersForAgent enables it lazily).
//   - Listen: `go http.Serve(ln, s)` becomes
//     `go http.Serve(ln, s.identityHandler())`. The handler checks
//     the registry per request, so enabling identity after Listen
//     still works; with no registry it delegates to the Server
//     unchanged (today's behavior byte for byte).
//
// Daemon wiring: pass AgentIdentityResolver as the
// resolveAgentID argument of AgentTablesMCPTools, and attach
// TurnMCPIdentityHook to the turns driver (see the daemon anchors in
// the lane report).

// ErrEmptyAgentID is returned when an identity is issued or resolved
// for the empty agent id: nobody owns writes for nobody.
var ErrEmptyAgentID = errors.New("mcp: agent id is empty")

// agentIdentityContextKey is the unexported context key for the
// calling agent's id. Unexported type: another package cannot forge
// or collide with the value.
type agentIdentityContextKey struct{}

// WithAgentIdentity returns ctx carrying agentID as the calling
// agent. An empty agentID is a no-op (it never clears an identity
// already present — a buggy caller cannot silently downgrade a
// resolved identity to anonymous or to someone else by passing "").
// A nil ctx falls back to context.Background so the helper never
// panics; production callers pass a real request/turn context.
func WithAgentIdentity(ctx context.Context, agentID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, agentIdentityContextKey{}, agentID)
}

// AgentIDFromContext returns the calling agent's id carried by ctx,
// or "" when none was resolved (the shared-token path, a direct
// Tool.Call in tests, or a nil context). "" refuses ownership acts.
func AgentIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	agentID, _ := ctx.Value(agentIdentityContextKey{}).(string)
	return agentID
}

// AgentIdentityResolver adapts AgentIDFromContext to the
// func(context.Context) string shape the daemon passes as
// resolveAgentID to teamapi's AgentTablesMCPTools. The identity it
// returns exists only when identityHandler injected it from the
// host-side registry; nothing the agent sends can place it there.
func AgentIdentityResolver(ctx context.Context) string {
	return AgentIDFromContext(ctx)
}

// IdentityRegistry issues and resolves host-minted per-turn bearer
// tokens. It stores SHA-256(token) -> agentID, never the token
// itself, so the map holds no usable credential. Safe for concurrent
// use; it spawns no goroutine (revocation is explicit, at turn end).
type IdentityRegistry struct {
	mu     sync.RWMutex
	tokens map[[32]byte]string
}

// NewIdentityRegistry builds an empty registry.
func NewIdentityRegistry() *IdentityRegistry {
	return &IdentityRegistry{tokens: make(map[[32]byte]string)}
}

// identityTokenKey is the at-rest key for a presented token.
func identityTokenKey(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

const identityTokenBytes = 32

// Issue mints a fresh per-turn token for agentID (32 random bytes,
// base64url — the bridge token scheme). An empty agentID is refused:
// there is no anonymous ownership. The random source failing is
// fatal for the issue, never a weaker token.
func (r *IdentityRegistry) Issue(agentID string) (string, error) {
	if r == nil {
		return "", errors.New("mcp: identity registry is nil")
	}
	if agentID == "" {
		return "", ErrEmptyAgentID
	}
	for attempt := 0; attempt < 4; attempt++ {
		raw := make([]byte, identityTokenBytes)
		if _, err := rand.Read(raw); err != nil {
			return "", fmt.Errorf("mcp: identity token: %w", err)
		}
		token := base64.RawURLEncoding.EncodeToString(raw)
		key := identityTokenKey(token)
		r.mu.Lock()
		if _, exists := r.tokens[key]; !exists {
			r.tokens[key] = agentID
			r.mu.Unlock()
			return token, nil
		}
		r.mu.Unlock()
	}
	return "", errors.New("mcp: identity token collision")
}

// Resolve returns the agent a token was issued to, or "" for an
// unknown, revoked, or empty token. The presented token is hashed
// before lookup, so no secret comparison short-circuits.
func (r *IdentityRegistry) Resolve(token string) string {
	if r == nil || token == "" {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.tokens[identityTokenKey(token)]
}

// Revoke forgets one token (the turn-end hook). Unknown or empty
// tokens are a no-op, so a double revoke is harmless.
func (r *IdentityRegistry) Revoke(token string) {
	if r == nil || token == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tokens, identityTokenKey(token))
}

// RevokeAll forgets every live token (bridge shutdown).
func (r *IdentityRegistry) RevokeAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokens = make(map[[32]byte]string)
}

// Len reports how many tokens are live (tests and diagnostics; it
// reveals no token or agent).
func (r *IdentityRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.tokens)
}

// EnableAgentIdentity attaches an identity registry to the bridge,
// creating it on first use, and returns it. Safe to call repeatedly
// and concurrently; the registry is checked per request, so it may
// be enabled before or after Listen.
func (s *Server) EnableAgentIdentity() *IdentityRegistry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity == nil {
		s.identity = NewIdentityRegistry()
	}
	return s.identity
}

// IdentityRegistry returns the attached registry, or nil when
// per-turn identity is not enabled on this bridge.
func (s *Server) IdentityRegistry() *IdentityRegistry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identity
}

// RevokeTurnToken forgets one per-turn token. No-op when identity is
// not enabled or the token is unknown.
func (s *Server) RevokeTurnToken(token string) {
	if registry := s.IdentityRegistry(); registry != nil {
		registry.Revoke(token)
	}
}

// RevokeAllTurnTokens forgets every live per-turn token (daemon
// shutdown, next to the bridge Close).
func (s *Server) RevokeAllTurnTokens() {
	if registry := s.IdentityRegistry(); registry != nil {
		registry.RevokeAll()
	}
}

// ServersForAgent is Servers for one turn: the same loopback entry,
// but the Authorization header is a fresh host-minted per-turn token
// bound to agentID — never the shared bridge token, which therefore
// never reaches this turn's agent process through this entry. The
// returned token is the caller's to revoke at turn end
// (RevokeTurnToken). An empty agentID, a closed bridge, or a listen /
// randomness failure returns an error and issues nothing usable (a
// token minted before a failed Listen is revoked immediately).
func (s *Server) ServersForAgent(agentID string) ([]acp.MCPServer, string, error) {
	if s == nil {
		return nil, "", errors.New("mcp: bridge is nil")
	}
	registry := s.EnableAgentIdentity()
	token, err := registry.Issue(agentID)
	if err != nil {
		return nil, "", err
	}
	if err := s.Listen(); err != nil {
		registry.Revoke(token)
		return nil, "", err
	}
	s.mu.Lock()
	addr := ""
	if s.listener != nil {
		addr = s.listener.Addr().String()
	}
	namespace := s.namespace
	s.mu.Unlock()
	if addr == "" {
		registry.Revoke(token)
		return nil, "", errors.New("mcp: bridge has no listener")
	}
	return []acp.MCPServer{{
		Type: "http",
		Name: namespace,
		URL:  "http://" + addr + "/mcp",
		Headers: []acp.MCPHeader{
			{Name: "Authorization", Value: "Bearer " + token},
		},
	}}, token, nil
}

// TurnMCPIdentityHook adapts the bridge to the turns driver's
// per-turn identity hook: for each turn it announces ServersForAgent
// on the turn's ACP client (replacing the shared-token entry the
// daemon's NewClient installed — before session/new, so the agent
// only ever sees the per-turn entry) and returns the revoke to run
// when the turn ends. On any failure it leaves the client's servers
// untouched: the shared entry carries no identity, so execute_data
// and delete_table keep refusing while reads work — degraded, never
// forged. The returned hook is nil-safe on a nil bridge or client;
// the token is never logged.
func (s *Server) TurnMCPIdentityHook() func(agentID string, client *acp.Client) func() {
	return func(agentID string, client *acp.Client) func() {
		if s == nil || client == nil {
			return nil
		}
		servers, token, err := s.ServersForAgent(agentID)
		if err != nil {
			if s.logf != nil {
				s.logf("mcp: per-turn identity servers unavailable: %v", err)
			}
			return nil
		}
		client.WithMCPServers(servers)
		return func() { s.RevokeTurnToken(token) }
	}
}

// identityHandler is the handler Listen should serve (coordinator
// anchor in mcp.go). It resolves the per-request registry state
// dynamically, so EnableAgentIdentity works before or after Listen.
func (s *Server) identityHandler() http.Handler {
	return http.HandlerFunc(s.serveWithAgentIdentity)
}

// serveWithAgentIdentity serves one request. A bearer token the
// registry resolves to an agent is rewritten (on a cloned request)
// to the shared bridge token the Server's own check expects, with
// the agent id injected into the context the tool Call receives.
// Every other request — no token, the shared token, an unknown or
// revoked per-turn token — delegates untouched, preserving the
// Server's exact path/method/auth behavior (401/404/405). The agent
// id comes only from the host-side registry: no header, body field,
// or tool argument the agent sends is ever consulted for identity.
func (s *Server) serveWithAgentIdentity(w http.ResponseWriter, r *http.Request) {
	if registry := s.IdentityRegistry(); registry != nil {
		if agentID := registry.Resolve(bearerTokenValue(r.Header.Get("Authorization"))); agentID != "" {
			forwarded := r.Clone(WithAgentIdentity(r.Context(), agentID))
			forwarded.Header.Set("Authorization", "Bearer "+s.sharedToken())
			s.ServeHTTP(w, forwarded)
			return
		}
	}
	s.ServeHTTP(w, r)
}

// sharedToken reads the bridge's own bearer token under the lock.
func (s *Server) sharedToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// bearerTokenValue extracts the token of a `Bearer <token>`
// Authorization value, exact-cased like the Server's own check;
// anything else (other scheme, missing token) yields "".
func bearerTokenValue(header string) string {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return ""
	}
	return strings.TrimPrefix(header, prefix)
}
